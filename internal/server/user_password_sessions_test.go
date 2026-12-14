package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"go.uber.org/zap"

	"github.com/kordloom/switchtender/internal/auth"
	"github.com/kordloom/switchtender/internal/user"
)

// TestAPasswordChangeEndsTheAccountsSessions covers a password change that left every session
// signed in with the old password working for the rest of its thirty days, so whoever knew the old
// password kept the account after it was rotated. A new password ends the account's sessions, keeps
// the session of a caller changing their own password, and leaves the account's API and agent
// tokens and every other account's sessions alone. An update that sets no password ends nothing.
func TestAPasswordChangeEndsTheAccountsSessions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		// Password is the new password sent, empty to keep the current one.
		Password string
		// Caller is who sends the change: "admin" for another account's session, "self" for one of
		// the target account's own sessions.
		Caller string
		// WantLeft is the token ids that must remain, sorted.
		WantLeft []string
	}{{ // Test 0: An admin changes another account's password, and all its sessions end.
		Password: "a-new-long-password", Caller: "admin",
		WantLeft: []string{"tok_admin", "tok_ops_agent", "tok_ops_api", "tok_other"},
	}, { // Test 1: A person changes their own password, and keeps the session they sent it from.
		Password: "a-new-long-password", Caller: "self",
		WantLeft: []string{"tok_admin", "tok_ops_agent", "tok_ops_api", "tok_ops_s1", "tok_other"},
	}, { // Test 2: An update with no new password ends nothing.
		Password: "", Caller: "admin",
		WantLeft: []string{"tok_admin", "tok_ops_agent", "tok_ops_api", "tok_ops_s1",
			"tok_ops_s2", "tok_other"},
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			users := user.NewMemStore()
			ops, err := user.New("ops", "a-long-enough-password", user.RoleAdmin)
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			admin, err := user.New("root", "a-long-enough-password", user.RoleAdmin)
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			for _, u := range []*user.User{ops, admin} {
				if err := users.Save(ctx, u); err != nil {
					t.Fatalf("Save(%s) error = %v", u.Username, err)
				}
			}
			tokens := auth.NewMemStore()
			for _, tok := range []*auth.Token{
				{ID: "tok_ops_s1", UserID: ops.ID, Kind: auth.KindSession},
				{ID: "tok_ops_s2", UserID: ops.ID, Kind: auth.KindSession},
				{ID: "tok_ops_api", UserID: ops.ID},
				{ID: "tok_ops_agent", UserID: ops.ID, Kind: auth.KindAgent},
				{ID: "tok_admin", UserID: admin.ID, Kind: auth.KindSession},
				{ID: "tok_other", UserID: admin.ID, Kind: auth.KindSession},
			} {
				tok.Name, tok.Hash, tok.CreatedAt = tok.ID, tok.ID+"h", time.Now()
				if err := tokens.Save(ctx, tok); err != nil {
					t.Fatalf("Save(%s) error = %v", tok.ID, err)
				}
			}
			actor := Actor{UserID: admin.ID, Role: user.RoleAdmin, Name: "root",
				Type: actorTypeSession, TokenID: "tok_admin"}
			if test.Caller == "self" {
				actor = Actor{UserID: ops.ID, Role: user.RoleAdmin, Name: "ops",
					Type: actorTypeSession, TokenID: "tok_ops_s1"}
			}
			body := fmt.Sprintf(`{"username": "ops", "password": %q, "role": "admin"}`,
				test.Password)
			req := httptest.NewRequest(http.MethodPut, "/v1/users/"+ops.ID, strings.NewReader(body))
			req.SetPathValue("id", ops.ID)
			req = req.WithContext(context.WithValue(req.Context(), actorKey{}, actor))
			rec := httptest.NewRecorder()
			updateUserHandler(users, tokens, zap.NewNop())(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
			}
			list, err := tokens.List(ctx)
			if err != nil {
				t.Fatalf("List() error = %v", err)
			}
			left := make([]string, 0, len(list))
			for _, tok := range list {
				left = append(left, tok.ID)
			}
			sort.Strings(left)
			if diff := cmp.Diff(test.WantLeft, left); diff != "" {
				t.Errorf("tokens left mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestAPasswordChangeSaysWhenSessionsCouldNotBeEnded covers a token store that fails while ending
// the sessions. The password is already saved, so a success would tell the caller the old sessions
// were ended when they were not, and an error must say the password did change.
func TestAPasswordChangeSaysWhenSessionsCouldNotBeEnded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	users := user.NewMemStore()
	ops, err := user.New("ops", "a-long-enough-password", user.RoleViewer)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if err := users.Save(ctx, ops); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	body := `{"username": "ops", "password": "a-new-long-password", "role": "viewer"}`
	req := httptest.NewRequest(http.MethodPut, "/v1/users/"+ops.ID, strings.NewReader(body))
	req.SetPathValue("id", ops.ID)
	rec := httptest.NewRecorder()
	updateUserHandler(users, &stubTokens{deleteErr: errors.New("disk full")}, zap.NewNop())(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "the password was changed") {
		t.Errorf("body = %s, want it to say the password was changed", rec.Body.String())
	}
	got, err := users.Get(ctx, ops.ID)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if got.PasswordHash == ops.PasswordHash {
		t.Error("the new password was not saved")
	}
}
