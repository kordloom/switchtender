package license

import (
	"fmt"
	"testing"
)

// TestPathForOnWindows checks that a Windows database path keeps its license beside it. Splitting
// only on "/" put the license in the working directory, so `license install --db C:\data\state.db`
// wrote a file serve never read.
func TestPathForOnWindows(t *testing.T) {
	tests := []struct {
		DB       string
		WantPath string
	}{{ // Test 0: A drive path keeps the license in its folder.
		DB: `C:\data\state.db`, WantPath: `C:\data\switchtender-license.json`,
	}, { // Test 1: Forward slashes work on Windows too.
		DB: `C:/data/state.db`, WantPath: `C:\data\switchtender-license.json`,
	}, { // Test 2: A bare filename uses the working directory.
		DB: `state.db`, WantPath: `.\switchtender-license.json`,
	}, { // Test 3: A DSN has no directory, so the working directory is used.
		DB: `postgres://user@host:5432/db`, WantPath: `.\switchtender-license.json`,
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Setenv("SWITCHTENDER_LICENSE", "")
			if got := PathFor(test.DB); got != test.WantPath {
				t.Errorf("PathFor(%q) = %q, want %q", test.DB, got, test.WantPath)
			}
		})
	}
}
