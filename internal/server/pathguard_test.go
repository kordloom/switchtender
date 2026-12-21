package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"go.uber.org/zap"

	"github.com/kordloom/switchtender/internal/run"
	"github.com/kordloom/switchtender/internal/user"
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
	}, { // Test 7: A host name that starts with a parent segment.
		Path: "/v1/hosts/..%2Finfra/facts", WantRefused: true,
	}, { // Test 8: A host name that ends with a parent segment.
		Path: "/ui/hosts/a%2F..", WantRefused: true,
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
	}, { // Test 16: A parent segment inside a host name on the UI page.
		Path: "/ui/hosts/a%2F..%2Fb", WantRefused: true,
	}, { // Test 17: A parent segment that starts a host name on the UI page.
		Path: "/ui/hosts/..%2Finfra", WantRefused: true,
	}, { // Test 18: An empty part is still refused on a route that takes no host.
		Path: "/v1/projects/%2Fsrv", WantRefused: true,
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

// TestDirectoryHostNamesReachTheirRoutes pins that a host named by a working directory, which is how
// a Terraform or OpenTofu check records one, is served on every route that addresses a host, and
// that the gate classifies the decoded path and its cleaned form the same way. The guard refused
// every such name, so the Drift and Fleet pages linked to pages that answered 400.
func TestDirectoryHostNamesReachTheirRoutes(t *testing.T) {
	t.Parallel()
	hosts := []string{"/srv/tf/net", "./infra", "infra/", "a//b", "a/./b", "./"}
	store := run.NewMemStore()
	if err := store.Save(t.Context(), &run.Run{ID: "run_x", Status: run.StatusRunning}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	for _, host := range hosts {
		if err := store.SaveHostFacts(t.Context(), "run_x", []run.HostFacts{
			{Host: host, Facts: map[string]string{"kernel": "6.8.0"}}}); err != nil {
			t.Fatalf("SaveHostFacts(%q) error = %v", host, err)
		}
	}
	handler := New(store, &fakeSubmitter{run: &run.Run{ID: "run_x"}}, zap.NewNop()).Handler()
	routes := []struct {
		Before, After string
		// WantPublic is whether the route needs no sign-in.
		WantPublic bool
	}{
		{Before: "/ui/hosts/", WantPublic: true},
		{Before: "/v1/hosts/", After: "/runs"},
		{Before: "/v1/hosts/", After: "/facts"},
	}
	for _, route := range routes {
		for _, host := range hosts {
			t.Run(route.Before+host+route.After, func(t *testing.T) {
				t.Parallel()
				target := route.Before + url.PathEscape(host) + route.After
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
				if diff := cmp.Diff(http.StatusOK, rec.Code); diff != "" {
					t.Errorf("%s status mismatch (-want +got):\n%s\nbody %s", target, diff,
						rec.Body.String())
				}
				for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost,
					http.MethodDelete} {
					raw := httptest.NewRequest(method, target, nil)
					cleaned := httptest.NewRequest(method, target, nil)
					cleaned.URL.Path = path.Clean(raw.URL.Path)
					cleaned.URL.RawPath = ""
					if diff := cmp.Diff(classify(raw), classify(cleaned)); diff != "" {
						t.Errorf("%s %s is classified differently once cleaned (-raw +cleaned):\n%s",
							method, target, diff)
					}
				}
				get := httptest.NewRequest(http.MethodGet, target, nil)
				if got := !(&authGate{}).protects(get); got != route.WantPublic {
					t.Errorf("%s public = %v, want %v", target, got, route.WantPublic)
				}
			})
		}
	}
}

// gateReading is everything the auth gate decides about a request from its path.
type gateReading struct {
	Role                                             user.Role
	Object, Actor                                    string
	Protected, SignIn, Hook, Callback, CrossSitePost bool
}

// classify returns what the auth gate decides about r from its path.
func classify(r *http.Request) gateReading {
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	return gateReading{
		Role: requiredRole(r), Object: delegatedObject(r), Actor: unauthenticatedActor(r),
		Protected: (&authGate{}).protects(r), SignIn: isSignIn(r), Hook: isHook(r),
		Callback: isCallback(r), CrossSitePost: crossSiteWrite(r),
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
