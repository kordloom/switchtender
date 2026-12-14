package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/kordloom/switchtender/internal/auth"
	"github.com/kordloom/switchtender/internal/user"
)

// TestAnOverlongPasswordIsABadRequest pins the answer to a password bcrypt cannot hash. It was a 500
// that logged a server fault for a client's input, on both creating an account and changing its
// password.
func TestAnOverlongPasswordIsABadRequest(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("p", user.MaxPasswordBytes+1)
	tests := []struct {
		Method     string
		Body       string
		WantStatus int
	}{{ // Test 0: Creating an account with an overlong password.
		Method: http.MethodPost, WantStatus: http.StatusBadRequest,
		Body: `{"username": "new", "password": "` + long + `", "role": "viewer"}`,
	}, { // Test 1: Changing a password to an overlong one.
		Method: http.MethodPut, WantStatus: http.StatusBadRequest,
		Body: `{"username": "ops", "password": "` + long + `", "role": "viewer"}`,
	}, { // Test 2: A password at the bound still creates the account.
		Method: http.MethodPost, WantStatus: http.StatusCreated,
		Body: `{"username": "new", "password": "` + long[1:] + `", "role": "viewer"}`,
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			users := user.NewMemStore()
			existing, err := user.New("ops", "a-long-enough-password", user.RoleViewer)
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			if err := users.Save(context.Background(), existing); err != nil {
				t.Fatalf("Save() error = %v", err)
			}
			var h http.HandlerFunc
			req := httptest.NewRequest(test.Method, "/v1/users", strings.NewReader(test.Body))
			if test.Method == http.MethodPut {
				h = updateUserHandler(users, auth.NewMemStore(), zap.NewNop())
				req.SetPathValue("id", existing.ID)
			} else {
				h = createUserHandler(users, zap.NewNop())
			}
			rec := httptest.NewRecorder()
			h(rec, req)
			if rec.Code != test.WantStatus {
				t.Errorf("status = %d, want %d: %s", rec.Code, test.WantStatus, rec.Body.String())
			}
		})
	}
}
