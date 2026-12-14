package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"go.uber.org/zap"
)

// TestRunsOnHost pins which settings leave runs on the executor's own host: every combination but
// container execution allowed with a fallback image.
func TestRunsOnHost(t *testing.T) {
	t.Parallel()
	tests := []struct {
		DefaultImage   string
		AllowContainer bool
		WantResult     bool
	}{{ // Test 0: Nothing set, the default install.
		WantResult: true,
	}, { // Test 1: Containers allowed, but an unpinned run has no image to run in.
		AllowContainer: true, WantResult: true,
	}, { // Test 2: A fallback image with containers off runs nothing in a container.
		DefaultImage: "ghcr.io/example/ee:1", WantResult: true,
	}, { // Test 3: Both set, every unpinned run executes in the fallback image.
		AllowContainer: true, DefaultImage: "ghcr.io/example/ee:1", WantResult: false,
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			got := RunsOnHost(test.AllowContainer, test.DefaultImage)
			if diff := cmp.Diff(test.WantResult, got); diff != "" {
				t.Errorf("RunsOnHost() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestDoctorWarnsWhenRunsExecuteOnHost pins the doctor's run execution finding: a warning naming
// the server's OS user and the two flags when runs execute on the host, and silence when every run
// executes in a container or the server was never told.
func TestDoctorWarnsWhenRunsExecuteOnHost(t *testing.T) {
	t.Parallel()
	tests := []struct {
		// State is how the server executes unpinned runs, nil for a server nobody told.
		State *runExecutionState
		// WantWords are what the one warning must say, empty for no finding.
		WantWords []string
	}{{ // Test 0: The default install runs every run on the host.
		State: &runExecutionState{},
		WantWords: []string{"server host", "OS user", "the database and keys", "bash", "playbooks",
			"--allow-container-ee", "--default-image", "docs/threat-model.md"},
	}, { // Test 1: Containers allowed with no fallback image leaves unpinned runs on the host.
		State:     &runExecutionState{allowContainer: true},
		WantWords: []string{"server host", "--default-image"},
	}, { // Test 2: Negative control: both set, every run in a container, no finding.
		State: &runExecutionState{allowContainer: true, defaultImage: "ghcr.io/example/ee:1"},
	}, { // Test 3: A server that was never told reports nothing rather than guessing.
		State: nil,
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			doctorHandler(nil, nil, nil, nil, nil, func() bool { return true }, nil, nil,
				zap.NewNop(), runExecutionCheck(test.State)).ServeHTTP(rec,
				httptest.NewRequest(http.MethodGet, "/v1/doctor", nil))
			var report doctorReport
			if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
				t.Fatalf("decode report: %v", err)
			}
			var got []doctorFinding
			for _, f := range report.Findings {
				if f.ObjectID == "run-execution" {
					got = append(got, f)
				}
			}
			if len(test.WantWords) == 0 {
				if diff := cmp.Diff([]doctorFinding(nil), got, cmpopts.EquateEmpty()); diff != "" {
					t.Errorf("findings (-want +got):\n%s", diff)
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("findings = %+v, want one run execution warning", got)
			}
			f := got[0]
			if f.Severity != "warning" || f.ObjectType != "install" ||
				f.FixPath != "/ui/docs/threat-model" {
				t.Errorf("finding = %+v, want an install warning pointing at the threat model", f)
			}
			for _, w := range test.WantWords {
				if !strings.Contains(f.Problem, w) {
					t.Errorf("finding %q does not say %q", f.Problem, w)
				}
			}
		})
	}
}
