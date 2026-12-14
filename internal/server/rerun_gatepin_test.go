package server

import (
	"fmt"
	"testing"

	"github.com/kordloom/switchtender/internal/run"
)

// TestARerunDropsOnlyAGatePin covers a rerun of a run the gate pinned and nobody approved. The
// rerun carried the pin, so once the branch moved it was refused as though an approval bound the
// old commit. A pin only the gate set is now dropped, so the rerun is graded and pinned again at the
// commit the branch holds, and a pin an approval, a plan, or a review binds is carried as before.
func TestARerunDropsOnlyAGatePin(t *testing.T) {
	t.Parallel()
	tests := []struct {
		// ByGate is whether only the gate set the source run's pin.
		ByGate bool
		// WantPin is the pin the rerun carries.
		WantPin string
	}{{ // Test 0: A pin only the gate set is dropped.
		ByGate: true, WantPin: "",
	}, { // Test 1: A pin an approval binds is carried.
		ByGate: false, WantPin: "abc123",
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			src := &run.Run{ID: "run_src", Playbook: "site.yml", ProjectID: "proj_a",
				PinnedCommit: "abc123", PinnedByGate: test.ByGate}
			rerun := &run.Run{}
			for _, opt := range rerunOptions(src) {
				opt(rerun)
			}
			if rerun.PinnedCommit != test.WantPin {
				t.Errorf("rerun PinnedCommit = %q, want %q", rerun.PinnedCommit, test.WantPin)
			}
			if rerun.PinnedByGate {
				t.Errorf("rerun PinnedByGate = true, want a gate pin dropped and an approval's kept")
			}
		})
	}
}
