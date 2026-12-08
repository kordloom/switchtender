package user

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// TestPasswordsAreBounded pins the bound bcrypt puts on a password. Past it the hash refused the
// password and the refusal surfaced as a server error, so it is checked first and named.
func TestPasswordsAreBounded(t *testing.T) {
	t.Parallel()
	tests := []struct {
		Password string
		Want     error
	}{{ // Test 0: A password at the bound is hashed.
		Password: strings.Repeat("p", MaxPasswordBytes),
	}, { // Test 1: A password one byte past the bound is refused by name.
		Password: strings.Repeat("p", MaxPasswordBytes+1), Want: ErrPasswordTooLong,
	}, { // Test 2: Multibyte characters count in bytes, as bcrypt counts them.
		Password: strings.Repeat("é", MaxPasswordBytes/2+1), Want: ErrPasswordTooLong,
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			u, err := New("ops", test.Password, RoleViewer)
			if !errors.Is(err, test.Want) {
				t.Fatalf("New() error = %v, want %v", err, test.Want)
			}
			if u == nil {
				u = &User{}
			}
			if err := u.SetPassword(test.Password); !errors.Is(err, test.Want) {
				t.Errorf("SetPassword() error = %v, want %v", err, test.Want)
			}
		})
	}
}
