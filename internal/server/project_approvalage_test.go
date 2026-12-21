package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"go.uber.org/zap"

	"github.com/kordloom/switchtender/internal/project"
	"github.com/kordloom/switchtender/internal/user"
)

// unreadableProjects is a project store whose reads of one project fail and whose writes work.
type unreadableProjects struct {
	project.Store
}

// Get fails.
func (unreadableProjects) Get(context.Context, string) (*project.Project, error) {
	return nil, errors.New("database is locked")
}

// TestProjectApprovalAgeLimit covers setting how long an approval lasts through the API. Leaving the
// field out keeps what the project holds, so a client that does not know the setting never lifts or
// tightens it, and zero is a value of its own.
func TestProjectApprovalAgeLimit(t *testing.T) {
	t.Parallel()
	hours := func(n int) *int { return &n }
	const start = `{"name":"site","repo_url":"https://example.com/site.git"`
	tests := []struct {
		// Create sends POST /v1/projects instead of a PUT on the stored project.
		Create bool
		// Stored is the limit the project holds before a PUT.
		Stored *int
		// Body is the request body.
		Body string
		// WantCode is the status the handler answers.
		WantCode int
		// WantStored is the limit the project holds afterward.
		WantStored *int
	}{{ // Test 0: A create that leaves it out stores no limit of its own.
		Create: true, Body: start + `}`, WantCode: http.StatusCreated,
	}, { // Test 1: A create sets one.
		Create: true, Body: start + `,"approval_max_age_hours":72}`,
		WantCode: http.StatusCreated, WantStored: hours(72),
	}, { // Test 2: Zero, which sets no limit, is stored rather than read as left out.
		Create: true, Body: start + `,"approval_max_age_hours":0}`,
		WantCode: http.StatusCreated, WantStored: hours(0),
	}, { // Test 3: The longest limit is taken.
		Create: true, Body: start + `,"approval_max_age_hours":87600}`,
		WantCode: http.StatusCreated, WantStored: hours(project.MaxApprovalMaxAgeHours),
	}, { // Test 4: One hour more is refused, and nothing is stored.
		Create: true, Body: start + `,"approval_max_age_hours":87601}`, WantCode: http.StatusBadRequest,
	}, { // Test 5: A negative limit is refused, and nothing is stored.
		Create: true, Body: start + `,"approval_max_age_hours":-1}`, WantCode: http.StatusBadRequest,
	}, { // Test 6: An update that leaves it out keeps the stored limit.
		Stored: hours(72), Body: start + `}`, WantCode: http.StatusOK, WantStored: hours(72),
	}, { // Test 7: An update that leaves it out keeps a stored zero.
		Stored: hours(0), Body: start + `}`, WantCode: http.StatusOK, WantStored: hours(0),
	}, { // Test 8: An update that leaves it out of a project that sets none still sets none.
		Body: start + `}`, WantCode: http.StatusOK,
	}, { // Test 9: An update changes it.
		Stored: hours(72), Body: start + `,"approval_max_age_hours":8}`,
		WantCode: http.StatusOK, WantStored: hours(8),
	}, { // Test 10: An update removes the limit.
		Stored: hours(72), Body: start + `,"approval_max_age_hours":0}`,
		WantCode: http.StatusOK, WantStored: hours(0),
	}, { // Test 11: An update out of range is refused and keeps the stored limit.
		Stored: hours(72), Body: start + `,"approval_max_age_hours":-1}`,
		WantCode: http.StatusBadRequest, WantStored: hours(72),
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			store := project.NewMemStore()
			handler := createProjectHandler(store, nil, &authorizer{}, zap.NewNop())
			req := httptest.NewRequest(http.MethodPost, "/v1/projects", strings.NewReader(test.Body))
			if !test.Create {
				if err := store.Save(ctx, &project.Project{ID: "prj_site", Name: "site",
					RepoURL: "https://example.com/site.git", ApprovalMaxAgeHours: test.Stored}); err != nil {
					t.Fatalf("Save() error = %v", err)
				}
				handler = updateProjectHandler(store, nil, &authorizer{}, zap.NewNop())
				req = httptest.NewRequest(http.MethodPut, "/v1/projects/prj_site", strings.NewReader(test.Body))
				req.SetPathValue("id", "prj_site")
			}
			req = req.WithContext(context.WithValue(req.Context(), actorKey{},
				Actor{UserID: "user_a", Role: user.RoleAdmin}))
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)

			if rec.Code != test.WantCode {
				t.Fatalf("status = %d %s, want %d", rec.Code, rec.Body.String(), test.WantCode)
			}
			if rec.Code == http.StatusBadRequest && !strings.Contains(rec.Body.String(), "approval_max_age_hours") {
				t.Errorf("refusal %q does not name the field", rec.Body.String())
			}
			if rec.Code < http.StatusBadRequest {
				var answered project.Project
				if err := json.Unmarshal(rec.Body.Bytes(), &answered); err != nil {
					t.Fatalf("decode answer: %v", err)
				}
				if diff := cmp.Diff(test.WantStored, answered.ApprovalMaxAgeHours); diff != "" {
					t.Errorf("answered limit mismatch (-want +got):\n%s", diff)
				}
			}
			list, err := store.List(ctx)
			if err != nil {
				t.Fatalf("List() error = %v", err)
			}
			if test.Create && test.WantCode != http.StatusCreated {
				if len(list) != 0 {
					t.Fatalf("a refused create stored %d projects", len(list))
				}
				return
			}
			if len(list) != 1 {
				t.Fatalf("%d projects are stored, want 1", len(list))
			}
			if diff := cmp.Diff(test.WantStored, list[0].ApprovalMaxAgeHours); diff != "" {
				t.Errorf("stored limit mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestProjectUpdateRefusesWhatItCannotRead pins that an update that cannot read the stored project
// changes nothing. It takes the limit and the organization a request leaves out from there, so going
// on without it would reset a one hour limit to the default and un-own the project.
func TestProjectUpdateRefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	limit := 1
	store := project.NewMemStore()
	if err := store.Save(ctx, &project.Project{ID: "prj_site", Name: "site", OrgID: "org_a",
		RepoURL: "https://example.com/site.git", ApprovalMaxAgeHours: &limit}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	req := httptest.NewRequest(http.MethodPut, "/v1/projects/prj_site",
		strings.NewReader(`{"name":"renamed","repo_url":"https://example.com/site.git"}`))
	req.SetPathValue("id", "prj_site")
	req = req.WithContext(context.WithValue(req.Context(), actorKey{},
		Actor{UserID: "user_a", Role: user.RoleAdmin}))
	rec := httptest.NewRecorder()

	updateProjectHandler(unreadableProjects{store}, nil, &authorizer{}, zap.NewNop()).ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rec.Code)
	}
	got, err := store.Get(ctx, "prj_site")
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if got.Name != "site" || got.OrgID != "org_a" || got.ApprovalAgeLimit() != 1 {
		t.Errorf("the project now reads %q in %q with a limit of %dh, want it unchanged",
			got.Name, got.OrgID, got.ApprovalAgeLimit())
	}
}
