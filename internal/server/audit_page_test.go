package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"go.uber.org/zap"

	"github.com/kordloom/switchtender/internal/audit"
	"github.com/kordloom/switchtender/internal/run"
)

// seedAuditTrail appends n entries to a fresh memory trail and returns it. Entry i carries a path
// naming its position, so a test can tell which end of the trail it was handed.
func seedAuditTrail(t *testing.T, n int) audit.Store {
	t.Helper()
	audits := audit.NewMemStore()
	base := time.Date(2026, 8, 11, 9, 0, 0, 0, time.UTC)
	for i := range n {
		err := audits.Append(context.Background(), &audit.Entry{
			ID: audit.NewID(), At: base.Add(time.Duration(i) * time.Second),
			Actor: "root", Method: "POST", Path: fmt.Sprintf("/v1/runs/run_%d", i),
		})
		if err != nil {
			t.Fatalf("Append() error = %v", err)
		}
	}
	return audits
}

// TestAuditPageSaysWhenTheTrailIsCut pins that the audit read reports being a page.
//
// The handler took any positive limit, returned whatever the store gave back, and set count to the
// length of that same slice. A reader who asked for five hundred entries of a hundred thousand
// entry trail got five hundred entries and a count of five hundred, with nothing anywhere in the
// answer saying the trail went on. That is the failure mode that matters for an audit artifact:
// not a wrong number, but a complete-looking one.
func TestAuditPageSaysWhenTheTrailIsCut(t *testing.T) {
	t.Parallel()
	tests := []struct {
		Name        string
		Query       string
		Stored      int
		WantCount   int
		WantHasMore bool
	}{{ // Test 0: A trail shorter than the page is whole and says so.
		Name: "shorter than the page", Stored: 4, Query: "?limit=5", WantCount: 4,
	}, { // Test 1: Exactly one page is still whole. Reading one past the page is what proves it.
		Name: "exactly one page", Stored: 5, Query: "?limit=5", WantCount: 5,
	}, { // Test 2: The page the audit view asks for, with the trail one entry longer.
		Name: "cut by a single entry", Stored: 501, Query: "?limit=500", WantCount: 500,
		WantHasMore: true,
	}, { // Test 3: An unbounded ask is capped, and the cap is reported as the cut it is.
		Name: "capped ask", Stored: maxAuditPage + 1, Query: "?limit=100000",
		WantCount: maxAuditPage, WantHasMore: true,
	}, { // Test 4: No limit at all is the default page, cut the same way.
		Name: "default page", Stored: defaultAuditPage + 1, Query: "",
		WantCount: defaultAuditPage, WantHasMore: true,
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			handler := New(run.NewMemStore(), &fakeSubmitter{}, zap.NewNop(),
				WithAudit(seedAuditTrail(t, test.Stored))).Handler()
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/audit"+test.Query, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /v1/audit%s = %d, want 200", test.Query, rec.Code)
			}
			var got auditResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode audit response: %v", err)
			}
			if got.HasMore != test.WantHasMore {
				t.Errorf("has_more = %v, want %v with %d entries stored and query %q",
					got.HasMore, test.WantHasMore, test.Stored, test.Query)
			}
			if got.Count != test.WantCount {
				t.Errorf("count = %d, want %d", got.Count, test.WantCount)
			}
			// The count has to describe the page it came with, or a reader reconciling the two
			// learns nothing from either.
			if len(got.Entries) != got.Count {
				t.Errorf("count = %d but the answer carries %d entries", got.Count, len(got.Entries))
			}
			// The page has to be the newest entries, newest first. Reading one past the page and
			// trimming the wrong end would silently hand back the oldest window instead.
			var wantPaths []string
			for i := range test.WantCount {
				wantPaths = append(wantPaths, fmt.Sprintf("/v1/runs/run_%d", test.Stored-1-i))
			}
			var gotPaths []string
			for _, e := range got.Entries {
				gotPaths = append(gotPaths, e.Path)
			}
			if diff := cmp.Diff(wantPaths, gotPaths, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("page mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestAuditPageLeavesOutBeatsOnRequest pins exclude_beats. An install with span beats on writes one
// every cadence, and on the demo they filled the whole first page of the audit view, so the changes a
// reader came for sat below ninety heartbeats. The filter is the store's, so has_more still answers
// whether older changes remain rather than whether older rows of any kind do.
func TestAuditPageLeavesOutBeatsOnRequest(t *testing.T) {
	t.Parallel()
	// Three changes with two beats after each, so the newest rows are all beats.
	audits := audit.NewMemStore()
	base := time.Date(2026, 8, 11, 9, 0, 0, 0, time.UTC)
	at := base
	for i := range 3 {
		at = at.Add(time.Minute)
		if err := audits.Append(context.Background(), &audit.Entry{
			ID: audit.NewID(), At: at, Actor: "root", Method: "POST",
			Path: fmt.Sprintf("/v1/runs/run_%d", i),
		}); err != nil {
			t.Fatalf("Append() error = %v", err)
		}
		for range 2 {
			at = at.Add(time.Minute)
			if _, err := audits.AppendSpanBeat(context.Background(), at, 60); err != nil {
				t.Fatalf("AppendSpanBeat() error = %v", err)
			}
		}
	}
	handler := New(run.NewMemStore(), &fakeSubmitter{}, zap.NewNop(), WithAudit(audits)).Handler()

	tests := []struct {
		// Query is the request's query string.
		Query string
		// WantCode is the response status.
		WantCode int
		// WantPaths is the path of every entry on the page, in order.
		WantPaths []string
		// WantHasMore is the page's has_more.
		WantHasMore bool
	}{{ // Test 0: Beats are left out and the changes come first.
		Query: "?exclude_beats=true&limit=5", WantCode: http.StatusOK,
		WantPaths: []string{"/v1/runs/run_2", "/v1/runs/run_1", "/v1/runs/run_0"},
	}, { // Test 1: A page cut short of the changes says older ones remain.
		Query: "?exclude_beats=1&limit=2", WantCode: http.StatusOK,
		WantPaths: []string{"/v1/runs/run_2", "/v1/runs/run_1"}, WantHasMore: true,
	}, { // Test 2: false is the whole trail, beats included.
		Query: "?exclude_beats=false&limit=2", WantCode: http.StatusOK,
		WantPaths:   []string{"/span/6?count=0&cadence_s=60", "/span/5?count=1&cadence_s=60"},
		WantHasMore: true,
	}, { // Test 3: A value that is not a boolean is refused rather than guessed at.
		Query: "?exclude_beats=maybe", WantCode: http.StatusBadRequest,
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/audit"+test.Query, nil))
			if rec.Code != test.WantCode {
				t.Fatalf("GET /v1/audit%s = %d, want %d", test.Query, rec.Code, test.WantCode)
			}
			if test.WantCode != http.StatusOK {
				return
			}
			var got auditResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode audit response: %v", err)
			}
			var gotPaths []string
			for _, e := range got.Entries {
				gotPaths = append(gotPaths, e.Path)
			}
			if diff := cmp.Diff(test.WantPaths, gotPaths, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("page mismatch (-want +got):\n%s", diff)
			}
			if got.HasMore != test.WantHasMore {
				t.Errorf("has_more = %v, want %v", got.HasMore, test.WantHasMore)
			}
		})
	}
}
