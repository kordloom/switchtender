package dispatch

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/kordloom/switchtender/internal/policy"
	"github.com/kordloom/switchtender/internal/roundhouse"
	"github.com/kordloom/switchtender/internal/run"
)

// TestAGradedRunExecutesTheCommitItWasGradedOn covers a run nobody holds whose grade read its
// playbook. The gate fetched the branch to grade it and threw the commit away, so the run was saved
// unpinned and the claim synced the branch again: a push landing in between ran code no rule read,
// here a role that forces real work under check mode past a rule that excludes only change-free dry
// runs. A run no rule grades by content is not pinned and still runs whatever the branch holds.
func TestAGradedRunExecutesTheCommitItWasGradedOn(t *testing.T) {
	t.Parallel()
	tests := []struct {
		Rules      func(t *testing.T) policy.Store
		Submit     submitter
		WantPinned bool
		Want       error
	}{{ // Test 0: A change-free dry run graded under a dry-run exclusion is refused once moved.
		Rules: excludeDryRuns, Submit: submitSingle, WantPinned: true, Want: ErrCommitMoved,
	}, { // Test 1: The same, for a workflow whose step runs the playbook.
		Rules: excludeDryRuns, Submit: submitWorkflow, WantPinned: true, Want: ErrCommitMoved,
	}, { // Test 2: A run under no rule that reads what it executes follows the branch.
		Rules:  func(t *testing.T) policy.Store { t.Helper(); return ruleStore(t) },
		Submit: submitSingle, WantPinned: false, Want: nil,
	}, { // Test 3: The same, for a workflow.
		Rules:  func(t *testing.T) policy.Store { t.Helper(); return ruleStore(t) },
		Submit: submitWorkflow, WantPinned: false, Want: nil,
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newRegradeFixture(t, restartProject, test.Rules(t), nil)
			graded := gitHead(t, f.Repo)
			r, err := test.Submit(ctx, f.D, f.Project.ID, run.WithActor("alice"),
				run.WithDryRun(true))
			if err != nil {
				t.Fatalf("submit error = %v", err)
			}
			if r.Status != run.StatusPending {
				t.Fatalf("status = %q, want the run saved to run unheld", r.Status)
			}
			wantPin := ""
			if test.WantPinned {
				wantPin = graded
			}
			if r.PinnedCommit != wantPin {
				t.Fatalf("PinnedCommit = %q, want %q", r.PinnedCommit, wantPin)
			}

			commitTree(t, f.Repo, forcedRole)
			moved := gitHead(t, f.Repo)

			unit := r
			if r.Kind == run.KindPipeline {
				units, _ := policyUnits(r, r.Steps)
				if len(units) != 1 {
					t.Fatalf("workflow has %d steps, want 1", len(units))
				}
				unit = units[0]
			}
			spec := roundhouse.Spec{Playbook: unit.Playbook}
			cleanup, err := f.D.resolveProject(ctx, unit, &spec)
			defer cleanup()
			if !errors.Is(err, test.Want) {
				t.Fatalf("resolveProject() error = %v, want %v", err, test.Want)
			}
			if test.Want == nil && unit.CommitSHA != moved {
				t.Errorf("CommitSHA = %q, want the branch head %q", unit.CommitSHA, moved)
			}
		})
	}
}

// TestPinWorkflowCarriesAStepPinToTheWorkflow covers a workflow whose step the gate pinned while
// the workflow itself was not graded by content. Steps are built from the workflow when they run,
// so a pin left on the graded step alone was dropped and the step ran whatever the branch held.
func TestPinWorkflowCarriesAStepPinToTheWorkflow(t *testing.T) {
	t.Parallel()
	tests := []struct {
		Parent    string
		Units     []string
		WantPin   string
		WantUnits []string
	}{{ // Test 0: Nothing is pinned, and nothing is.
		Parent: "", Units: []string{"", ""}, WantPin: "", WantUnits: []string{"", ""},
	}, { // Test 1: A graded step's pin goes to the workflow and every other step.
		Parent: "", Units: []string{"", "abc"}, WantPin: "abc", WantUnits: []string{"abc", "abc"},
	}, { // Test 2: A pinned workflow pins its steps.
		Parent: "abc", Units: []string{"", ""}, WantPin: "abc", WantUnits: []string{"abc", "abc"},
	}, { // Test 3: A workflow with no steps keeps what it has.
		Parent: "abc", Units: nil, WantPin: "abc", WantUnits: nil,
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			parent := &run.Run{PinnedCommit: test.Parent}
			var units []*run.Run
			for _, pin := range test.Units {
				units = append(units, &run.Run{PinnedCommit: pin})
			}
			pinWorkflow(parent, units)
			if parent.PinnedCommit != test.WantPin {
				t.Errorf("parent PinnedCommit = %q, want %q", parent.PinnedCommit, test.WantPin)
			}
			var got []string
			for _, u := range units {
				got = append(got, u.PinnedCommit)
			}
			if diff := cmp.Diff(test.WantUnits, got, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("unit pins mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestARelaunchOfAGradedRunIsGradedAgain covers a relaunch of a run the gate pinned and nobody
// approved. The relaunch carried the pin, so once the branch moved it was refused as though an
// approval bound the old commit. It now drops a pin only the gate set, and is graded and pinned
// again at the commit the branch holds. A pin an approval binds is still carried, and the relaunch
// is refused once the branch has moved.
func TestARelaunchOfAGradedRunIsGradedAgain(t *testing.T) {
	t.Parallel()
	tests := []struct {
		// Approved marks the source run's pin as one an approval binds.
		Approved bool
		// WantPinAtHead is whether the relaunch is pinned to the moved branch head, else to the
		// source run's pin.
		WantPinAtHead bool
		// Want is the error the relaunch's claim must return.
		Want error
	}{{ // Test 0: A pin only the gate set is dropped, and the relaunch runs the new head.
		Approved: false, WantPinAtHead: true, Want: nil,
	}, { // Test 1: A pin an approval binds is carried, and the moved branch is refused.
		Approved: true, WantPinAtHead: false, Want: ErrCommitMoved,
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newRegradeFixture(t, restartProject, excludeDryRuns(t), nil)
			graded := gitHead(t, f.Repo)
			src, err := submitSingle(ctx, f.D, f.Project.ID, run.WithActor("alice"),
				run.WithDryRun(true))
			if err != nil {
				t.Fatalf("submit error = %v", err)
			}
			if src.PinnedCommit != graded || !src.PinnedByGate {
				t.Fatalf("source pin = %q (by gate %v), want %q set by the gate", src.PinnedCommit,
					src.PinnedByGate, graded)
			}
			if test.Approved {
				src.PinnedByGate = false
			}
			// The run executes and fails on one host, the way a relaunch's source does.
			src.Status = run.StatusRunning
			if err := f.D.store.Save(ctx, src); err != nil {
				t.Fatalf("Save(running) error = %v", err)
			}
			if err := f.D.store.SaveHostSummary(ctx, src.ID, []run.HostSummary{
				{Host: "web01", OK: 3}, {Host: "web02", Failures: 1, Worst: "failed"},
			}); err != nil {
				t.Fatalf("SaveHostSummary() error = %v", err)
			}
			src.Status = run.StatusFailed
			if err := f.D.store.Save(ctx, src); err != nil {
				t.Fatalf("Save(finished) error = %v", err)
			}

			commitTree(t, f.Repo, readmeOnly)
			moved := gitHead(t, f.Repo)

			relaunch, err := f.D.RelaunchFailedHosts(ctx, src.ID, run.WithActor("alice"))
			if err != nil {
				t.Fatalf("RelaunchFailedHosts() error = %v", err)
			}
			if relaunch.Status != run.StatusPending {
				t.Fatalf("relaunch status = %q, want it saved to run unheld", relaunch.Status)
			}
			wantPin := graded
			if test.WantPinAtHead {
				wantPin = moved
			}
			if relaunch.PinnedCommit != wantPin {
				t.Errorf("relaunch PinnedCommit = %q, want %q", relaunch.PinnedCommit, wantPin)
			}
			if relaunch.PinnedByGate == test.Approved {
				t.Errorf("relaunch PinnedByGate = %v, want %v", relaunch.PinnedByGate, !test.Approved)
			}
			spec := roundhouse.Spec{Playbook: relaunch.Playbook}
			cleanup, err := f.D.resolveProject(ctx, relaunch, &spec)
			defer cleanup()
			if !errors.Is(err, test.Want) {
				t.Fatalf("resolveProject() error = %v, want %v", err, test.Want)
			}
		})
	}
}
