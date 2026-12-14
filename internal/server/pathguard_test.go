package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"go.uber.org/zap"

	"github.com/kordloom/switchtender/internal/run"
)

// TestRequestPathGuard pins that an encoded separator or dot segment is refused before routing,
// everywhere except the host segment of the routes that address a host by name, and that a plain
// path is untouched.
func TestRequestPathGuard(t *testing.T) {
	t.Parallel()
	handler := New(run.NewMemStore(), &fakeSubmitter{run: &run.Run{ID: "run_x"}}, zap.NewNop()).Handler()
	tests := []struct {
		Path        string
		WantRefused bool
		WantStatus  int
	}{{ // Test 0: An encoded slash in a project id.
		Path: "/v1/projects/a%2Fb", WantRefused: true,
	}, { // Test 1: An encoded slash in a template id, lowercase escape.
		Path: "/v1/templates/a%2fb/launch", WantRefused: true,
	}, { // Test 2: An encoded parent segment.
		Path: "/v1/projects/%2e%2e/runs", WantRefused: true,
	}, { // Test 3: A parent segment with one dot encoded.
		Path: "/v1/runs/.%2E", WantRefused: true,
	}, { // Test 4: An encoded current segment.
		Path: "/v1/runs/%2E", WantRefused: true,
	}, { // Test 5: An encoded backslash.
		Path: "/v1/projects/a%5cb", WantRefused: true,
	}, { // Test 6: A traversal hidden inside a host segment.
		Path: "/v1/hosts/a%2F..%2Fb/runs", WantRefused: true,
	}, { // Test 7: A host name that starts with a slash.
		Path: "/v1/hosts/%2Fetc/facts", WantRefused: true,
	}, { // Test 8: A host name with an empty part.
		Path: "/ui/hosts/a%2F%2Fb", WantRefused: true,
	}, { // Test 9: A host route with an extra segment is not a host route.
		Path: "/v1/hosts/a%2Fb/runs/x", WantRefused: true,
	}, { // Test 10: The inventory fact route takes no encoded slash.
		Path: "/v1/inventories/inv_1/facts/a%2Fb", WantRefused: true,
	}, { // Test 11: The UI host page for a host whose name holds a slash.
		Path: "/ui/hosts/infra%2Fnetwork", WantStatus: http.StatusOK,
	}, { // Test 12: The host history for a host whose name holds a slash.
		Path: "/v1/hosts/infra%2Fnetwork/runs", WantStatus: http.StatusOK,
	}, { // Test 13: The plain host history, as a control.
		Path: "/v1/hosts/web1/runs", WantStatus: http.StatusOK,
	}, { // Test 14: A plain listing, as a control.
		Path: "/v1/runs", WantStatus: http.StatusOK,
	}, { // Test 15: An escape that decodes to an ordinary character is not refused.
		Path: "/v1/hosts/web%201/runs", WantStatus: http.StatusOK,
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, test.Path, nil))
			var body errorResponse
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			refused := rec.Code == http.StatusBadRequest &&
				strings.HasPrefix(body.Error, "the request path")
			if diff := cmp.Diff(test.WantRefused, refused); diff != "" {
				t.Fatalf("%s refused mismatch (-want +got):\n%s\nstatus %d body %s",
					test.Path, diff, rec.Code, rec.Body.String())
			}
			if test.WantRefused {
				return
			}
			if diff := cmp.Diff(test.WantStatus, rec.Code); diff != "" {
				t.Errorf("%s status mismatch (-want +got):\n%s\nbody %s", test.Path, diff,
					rec.Body.String())
			}
		})
	}
}

// TestRequestPathGuardKeepsSecurityHeaders pins that a refusal still carries the security headers,
// since the guard sits inside the layer that sets them.
func TestRequestPathGuardKeepsSecurityHeaders(t *testing.T) {
	t.Parallel()
	handler := New(run.NewMemStore(), &fakeSubmitter{run: &run.Run{ID: "run_x"}}, zap.NewNop()).Handler()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/projects/a%2Fb", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("refusal is missing X-Content-Type-Options: %v", rec.Header())
	}
}
