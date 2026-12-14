//go:build !windows

package ansibleruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// TestInstallPythonRange pins the Python range an install holds a named interpreter to: the floor
// refuses, and the ceiling only warns, since ansible-core's newest classifier trails every Python
// release and Homebrew's plain python moved past it.
func TestInstallPythonRange(t *testing.T) {
	t.Parallel()
	const warning = "has not declared support for Python"
	tests := []struct {
		Want        error
		WantWarning bool
		WantPython  string
		Version     string
	}{{ // Test 0: A Python below the floor is refused.
		Version: "3.11.9", Want: ErrPython,
	}, { // Test 1: A Python at the floor installs with no warning.
		Version: "3.12.3", WantPython: "3.12.3",
	}, { // Test 2: A Python at the ceiling installs with no warning.
		Version: "3.14.0", WantPython: "3.14.0",
	}, { // Test 3: A Python past the ceiling installs, with a warning.
		Version: "3.15.2", WantPython: "3.15.2", WantWarning: true,
	}, { // Test 4: A Python 2 is refused, whatever its minor version.
		Version: "2.17.0", Want: ErrPython,
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			py, _ := fakePython(t, fakePythonOpts{Version: test.Version})
			var out bytes.Buffer
			res, err := Install(context.Background(), InstallOptions{Root: t.TempDir(),
				Version: "2.21", Python: py, Out: &out})
			if !errors.Is(err, test.Want) {
				t.Fatalf("Install() error = %v, want %v", err, test.Want)
			}
			if got := strings.Contains(out.String(), warning); got != test.WantWarning {
				t.Errorf("Install() warned = %v, want %v, output:\n%s", got, test.WantWarning, out.String())
			}
			if err != nil {
				return
			}
			if diff := cmp.Diff(test.WantPython, res.Runtime.Python); diff != "" {
				t.Errorf("Install() Python mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestFindPythonPrefersTheSupportedRange pins the automatic search: an interpreter inside the
// release's range wins over a newer one wherever each sits in the search order, and a newer one is
// taken only when nothing in range is there. It sets PATH, so it does not run in parallel.
func TestFindPythonPrefersTheSupportedRange(t *testing.T) {
	lock, err := LockFor("2.21")
	if err != nil {
		t.Fatalf("LockFor() error = %v", err)
	}
	tests := []struct {
		Want        error
		WantVersion string
		OnPath      map[string]string
	}{{ // Test 0: python3 is newer and python3.13 is in range, so python3.13 is taken.
		OnPath:      map[string]string{"python3": "3.15.2", "python3.13": "3.13.7"},
		WantVersion: "3.13.7",
	}, { // Test 1: python3 is in range, so it is taken over a newer versioned name.
		OnPath:      map[string]string{"python3": "3.12.3", "python3.15": "3.15.2"},
		WantVersion: "3.12.3",
	}, { // Test 2: Only a newer python3 is there, so it is taken.
		OnPath: map[string]string{"python3": "3.15.2"}, WantVersion: "3.15.2",
	}, { // Test 3: python3 is too old and python3.15 is newer, so python3.15 is taken.
		OnPath:      map[string]string{"python3": "3.9.6", "python3.15": "3.15.2"},
		WantVersion: "3.15.2",
	}, { // Test 4: Only a Python below the floor is there, so the search fails.
		OnPath: map[string]string{"python3": "3.9.6"}, Want: ErrPython,
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			dir := t.TempDir()
			for name, version := range test.OnPath {
				src, _ := fakePython(t, fakePythonOpts{Version: version})
				script, err := os.ReadFile(src)
				if err != nil {
					t.Fatalf("read fake python: %v", err)
				}
				if err := os.WriteFile(filepath.Join(dir, name), script, 0o755); err != nil {
					t.Fatalf("write %s: %v", name, err)
				}
			}
			t.Setenv("PATH", dir)
			got, err := findPython(context.Background(), "", lock)
			if !errors.Is(err, test.Want) {
				t.Fatalf("findPython() error = %v, want %v", err, test.Want)
			}
			if err != nil {
				return
			}
			if diff := cmp.Diff(test.WantVersion, got.Version); diff != "" {
				t.Errorf("findPython() version mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
