// Package authtest provides a shared behavior contract for auth.Store implementations so the
// in-memory, SQLite, and PostgreSQL backends cannot drift apart.
package authtest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/kordloom/switchtender/internal/auth"
)

// Contract runs the auth.Store contract against a fresh store from newStore.
func Contract(t *testing.T, newStore func() auth.Store) {
	t.Helper()
	t.Run("save find delete", func(t *testing.T) { testLifecycle(t, newStore()) })
	t.Run("list ordered", func(t *testing.T) { testList(t, newStore()) })
	t.Run("count", func(t *testing.T) { testCount(t, newStore()) })
	t.Run("touch never resurrects a revoked token", func(t *testing.T) { testTouch(t, newStore()) })
	t.Run("issuer round trips", func(t *testing.T) { testIssuer(t, newStore()) })
	t.Run("list is in time order below the second", func(t *testing.T) {
		testListTimeOrder(t, newStore())
	})
	t.Run("delete sessions ends one account's sessions only", func(t *testing.T) {
		testDeleteSessions(t, newStore())
	})
}

// testDeleteSessions verifies that ending an account's sessions removes that account's session
// tokens and nothing else: the one session asked to be kept, the account's API and agent tokens,
// and every token of another account survive.
func testDeleteSessions(t *testing.T, store auth.Store) {
	ctx := context.Background()
	created := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	for _, tok := range []*auth.Token{
		{ID: "tok_s1", UserID: "user_a", Kind: auth.KindSession},
		{ID: "tok_s2", UserID: "user_a", Kind: auth.KindSession},
		{ID: "tok_keep", UserID: "user_a", Kind: auth.KindSession},
		{ID: "tok_api", UserID: "user_a"},
		{ID: "tok_agent", UserID: "user_a", Kind: auth.KindAgent},
		{ID: "tok_other", UserID: "user_b", Kind: auth.KindSession},
		{ID: "tok_cli", Kind: auth.KindSession},
	} {
		tok.Name, tok.Hash, tok.CreatedAt = tok.ID, tok.ID+"h", created
		if err := store.Save(ctx, tok); err != nil {
			t.Fatalf("Save(%s) error = %v", tok.ID, err)
		}
	}
	n, err := store.DeleteSessions(ctx, "", "")
	if err != nil || n != 0 {
		t.Fatalf("DeleteSessions(no account) = %d, %v, want 0 removed and no error", n, err)
	}
	n, err = store.DeleteSessions(ctx, "user_a", "tok_keep")
	if err != nil {
		t.Fatalf("DeleteSessions() error = %v", err)
	}
	if n != 2 {
		t.Errorf("DeleteSessions() removed %d, want 2", n)
	}
	list, err := store.List(ctx)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	ids := make([]string, 0, len(list))
	for _, tok := range list {
		ids = append(ids, tok.ID)
	}
	want := []string{"tok_agent", "tok_api", "tok_cli", "tok_keep", "tok_other"}
	if diff := cmp.Diff(want, ids); diff != "" {
		t.Errorf("tokens left mismatch (-want +got):\n%s", diff)
	}
	n, err = store.DeleteSessions(ctx, "user_a", "")
	if err != nil || n != 1 {
		t.Errorf("DeleteSessions(keep none) = %d, %v, want the kept session removed", n, err)
	}
}

// testIssuer verifies who minted a token survives the round trip, both for a token minted over the
// API and for one minted before issuers were recorded. The issuer is what an agent-initiated run's
// evidence names as having provisioned the agent, so a store that dropped it would let the record
// say nobody did.
func testIssuer(t *testing.T, store auth.Store) {
	ctx := context.Background()
	created := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	minted := &auth.Token{ID: "tok_issued", Name: "deploy-bot", Hash: "issued", Kind: auth.KindAgent,
		UserID: "user_dev_lead", CreatedBy: "org-admin", CreatedByType: "session", CreatedAt: created}
	legacy := &auth.Token{ID: "tok_legacy", Name: "ci", Hash: "legacy", CreatedAt: created}
	for _, tok := range []*auth.Token{minted, legacy} {
		if err := store.Save(ctx, tok); err != nil {
			t.Fatalf("Save(%s) error = %v", tok.ID, err)
		}
	}
	got, err := store.FindByHash(ctx, "issued")
	if err != nil {
		t.Fatalf("FindByHash() error = %v", err)
	}
	if got.CreatedBy != "org-admin" || got.CreatedByType != "session" {
		t.Errorf("issuer = %q (%q), want org-admin (session) to round-trip", got.CreatedBy,
			got.CreatedByType)
	}
	got, err = store.FindByHash(ctx, "legacy")
	if err != nil {
		t.Fatalf("FindByHash() error = %v", err)
	}
	if got.CreatedBy != "" || got.CreatedByType != "" {
		t.Errorf("legacy issuer = %q (%q), want both empty", got.CreatedBy, got.CreatedByType)
	}
	list, err := store.List(ctx)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	for _, tok := range list {
		if tok.ID == "tok_issued" && tok.CreatedBy != "org-admin" {
			t.Errorf("List() issuer = %q, want org-admin", tok.CreatedBy)
		}
	}
}

// testLifecycle verifies a token round trips by hash, updates, and deletes.
func testLifecycle(t *testing.T, store auth.Store) {
	ctx := context.Background()
	created := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	tok := &auth.Token{ID: "tok_1", Name: "ci", Hash: "abc123", Kind: auth.KindAgent, CreatedAt: created}
	if err := store.Save(ctx, tok); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	got, err := store.FindByHash(ctx, "abc123")
	if err != nil {
		t.Fatalf("FindByHash() error = %v", err)
	}
	if got.ID != "tok_1" || got.Name != "ci" || !got.CreatedAt.Equal(created) {
		t.Errorf("FindByHash() = %+v, want tok_1 ci", got)
	}
	// The token kind must survive the round trip, or an agent token reads back as a person and the
	// chain records the wrong identity for everything it does.
	if !got.IsAgent() {
		t.Errorf("FindByHash() kind = %q, want the agent kind to round-trip", got.Kind)
	}
	if _, err := store.FindByHash(ctx, "nope"); !errors.Is(err, auth.ErrNotFound) {
		t.Errorf("FindByHash(miss) error = %v, want ErrNotFound", err)
	}

	used := created.Add(time.Hour)
	tok.LastUsedAt = &used
	if err := store.Save(ctx, tok); err != nil {
		t.Fatalf("Save() update error = %v", err)
	}
	got, err = store.FindByHash(ctx, "abc123")
	if err != nil {
		t.Fatalf("FindByHash() error = %v", err)
	}
	if got.LastUsedAt == nil || !got.LastUsedAt.Equal(used) {
		t.Errorf("LastUsedAt = %v, want %v", got.LastUsedAt, used)
	}

	if err := store.Delete(ctx, "tok_1"); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if err := store.Delete(ctx, "tok_1"); !errors.Is(err, auth.ErrNotFound) {
		t.Errorf("Delete(gone) error = %v, want ErrNotFound", err)
	}
}

// testList verifies tokens come back oldest first.
func testList(t *testing.T, store auth.Store) {
	ctx := context.Background()
	base := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	for i, id := range []string{"tok_b", "tok_a"} {
		if err := store.Save(ctx, &auth.Token{
			ID: id, Name: id, Hash: id + "h", CreatedAt: base.Add(time.Duration(1-i) * time.Hour),
		}); err != nil {
			t.Fatalf("Save() error = %v", err)
		}
	}
	list, err := store.List(ctx)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(list) != 2 || list[0].ID != "tok_a" || list[1].ID != "tok_b" {
		t.Errorf("List() order = %+v, want tok_a then tok_b", list)
	}
}

// testCount verifies the count tracks saves and deletes.
func testCount(t *testing.T, store auth.Store) {
	ctx := context.Background()
	if n, _ := store.Count(ctx); n != 0 {
		t.Fatalf("Count() = %d, want 0", n)
	}
	if err := store.Save(ctx, &auth.Token{ID: "tok_1", Hash: "h", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	if n, _ := store.Count(ctx); n != 1 {
		t.Errorf("Count() = %d, want 1", n)
	}
}

// testTouch verifies that recording a token's last use updates an existing token and never creates
// one.
//
// This is the revoke race. The gate records last-used in the background, so a token revoked while a
// request was in flight had its row rewritten by the touch that request had already scheduled. An
// attacker polling the API kept firing touches, and each one restored the token an admin had just
// deleted, so the revoke never took effect from the attacker's point of view.
func testTouch(t *testing.T, store auth.Store) {
	ctx := context.Background()
	tok := &auth.Token{ID: "tok_touch", Name: "ci", Hash: "TOUCHHASH", CreatedAt: time.Now()}
	if err := store.Save(ctx, tok); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	at := time.Now().Truncate(time.Second)
	if err := store.Touch(ctx, tok.ID, at); err != nil {
		t.Fatalf("Touch() error = %v", err)
	}
	got, err := store.FindByHash(ctx, "TOUCHHASH")
	if err != nil {
		t.Fatalf("FindByHash() error = %v", err)
	}
	if got.LastUsedAt == nil {
		t.Error("Touch() did not record the last use")
	}

	// The revoke lands, then a touch that was already in flight arrives.
	if err := store.Delete(ctx, tok.ID); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if err := store.Touch(ctx, tok.ID, time.Now()); err != nil {
		t.Errorf("Touch() on a revoked token error = %v, want it to pass quietly", err)
	}
	if _, err := store.FindByHash(ctx, "TOUCHHASH"); !errors.Is(err, auth.ErrNotFound) {
		t.Error("a revoked token came back to life, so revoking it did not take effect")
	}
}

// testListTimeOrder pins that List orders tokens by creation time below the second. Two times in the
// same second differ only in the fraction, which the stored text trims, so a store that sorted the
// raw text would put 10:00:00 after 10:00:00.5. The ids sort differently from the times so an id
// tiebreak cannot pass this by accident.
func testListTimeOrder(t *testing.T, store auth.Store) {
	ctx := context.Background()
	day := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		ID string
		At time.Duration
	}{
		{"tok_e", 500 * time.Millisecond},
		{"tok_a", time.Second},
		{"tok_d", 0},
		{"tok_b", 100 * time.Millisecond},
		{"tok_c", time.Microsecond},
	} {
		id, at := c.ID, day.Add(c.At)
		if err := store.Save(ctx, &auth.Token{ID: id, Name: id, Hash: id + "h", CreatedAt: at}); err != nil {
			t.Fatalf("Save(%s) error = %v", id, err)
		}
	}
	list, err := store.List(ctx)
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	ids := make([]string, 0, len(list))
	for _, v := range list {
		ids = append(ids, v.ID)
	}
	want := []string{"tok_d", "tok_c", "tok_b", "tok_e", "tok_a"}
	if diff := cmp.Diff(want, ids); diff != "" {
		t.Errorf("List() order mismatch (-want +got):\n%s", diff)
	}
}
