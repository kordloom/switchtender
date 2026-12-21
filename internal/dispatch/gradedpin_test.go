package dispatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/kordloom/switchtender/internal/policy"
	"github.com/kordloom/switchtender/internal/project"
	"github.com/kordloom/switchtender/internal/roundhouse"
	"github.com/kordloom/switchtender/internal/run"
)

// TestAGradedRunExecutesTheCommitItWasGradedOn covers a run nobody holds whose grade read its
// playbook. The gate fetched the branch to grade it and threw the commit away, so the run was saved
// unpinned and the claim synced the branch again: a push landing in between ran code no rule read,
// here a role that forces real work under check mode past a rule that excludes only change-free dry
// runs. Pinned, it was then refused after any push at all. It now runs the commit that was graded. A
// run no rule grades by content is not pinned and still runs whatever the branch holds.
func TestAGradedRunExecutesTheCommitItWasGradedOn(t *testing.T) {
	t.Parallel()
	tests := []struct {
		Rules      func(t *testing.T) policy.Store
		Submit     submitter
		WantPinned bool
	}{{ // Test 0: A change-free dry run graded under a dry-run exclusion runs what was graded.
		Rules: excludeDryRuns, Submit: submitSingle, WantPinned: true,
	}, { // Test 1: The same, for a workflow whose step runs the playbook.
		Rules: excludeDryRuns, Submit: submitWorkflow, WantPinned: true,
	}, { // Test 2: A run under no rule that reads what it executes follows the branch.
		Rules:  func(t *testing.T) policy.Store { t.Helper(); return ruleStore(t) },
		Submit: submitSingle, WantPinned: false,
	}, { // Test 3: The same, for a workflow.
		Rules:  func(t *testing.T) policy.Store { t.Helper(); return ruleStore(t) },
		Submit: submitWorkflow, WantPinned: false,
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
			if err != nil {
				t.Fatalf("resolveProject() error = %v", err)
			}
			wantSHA, wantRole := moved, forcedRole
			if test.WantPinned {
				wantSHA, wantRole = graded, restartRole
			}
			if unit.CommitSHA != wantSHA {
				t.Errorf("CommitSHA = %q, want %q", unit.CommitSHA, wantSHA)
			}
			checkRole(t, spec, wantRole)
		})
	}
}

// checkRole fails the test unless the checkout spec executes in holds the web role as role has it.
func checkRole(t *testing.T, spec roundhouse.Spec, role map[string]string) {
	t.Helper()
	const file = "roles/web/tasks/main.yml"
	got, err := os.ReadFile(filepath.Join(spec.Dir, filepath.FromSlash(file)))
	if err != nil {
		t.Fatalf("read the role on disk: %v", err)
	}
	if diff := cmp.Diff(role[file], string(got)); diff != "" {
		t.Errorf("role on disk mismatch (-want +got):\n%s", diff)
	}
}

// secondWorker returns a dispatcher over f's project with a cache of its own, the way another worker
// that never fetched the project before claims its runs.
func secondWorker(t *testing.T, f regradeFixture) *Dispatcher {
	t.Helper()
	syncer, err := project.NewSyncer(t.TempDir())
	if err != nil {
		t.Fatalf("NewSyncer() error = %v", err)
	}
	projects := project.NewMemStore()
	if err := projects.Save(context.Background(), f.Project); err != nil {
		t.Fatalf("Save(project) error = %v", err)
	}
	d := New(run.NewMemStore(), &countingRunnerLister{}, zap.NewNop(), WithProjects(projects, syncer),
		WithNoJanitor())
	t.Cleanup(d.Close)
	return d
}

// TestAGradedCommitThatLeftTheBranchIsRefused covers a force push that drops the graded commit,
// which is often how bad code is taken off a branch. The worker that graded the run still holds the
// commit and another never had it, and both refuse. A run a person approved is refused as soon as
// the branch moves at all, and says who judged it.
func TestAGradedCommitThatLeftTheBranchIsRefused(t *testing.T) {
	t.Parallel()
	tests := []struct {
		// Dropped is whether the push takes the graded commit off the branch.
		Dropped bool
		// Approved marks the pin as one an approval binds.
		Approved bool
		// Fresh claims the run on a worker with an empty cache.
		Fresh bool
		// WantSays is text the refusal holds.
		WantSays string
		Want     error
	}{{ // Test 0: Dropped, on the worker that still holds a copy of the commit.
		Dropped: true, Want: ErrGradedCommitGone,
		WantSays: "no longer on the project's branch: submit it again to grade the current commit",
	}, { // Test 1: Dropped, on a worker that never fetched it.
		Dropped: true, Fresh: true, Want: ErrGradedCommitGone,
		WantSays: "no longer on the project's branch: submit it again to grade the current commit",
	}, { // Test 2: Still on the branch, on a worker that never fetched it.
		Fresh: true,
	}, { // Test 3: An approved run whose branch only moved on.
		Approved: true, Want: ErrCommitMoved, WantSays: "approved against commit",
	}, { // Test 4: An approved run whose commit was dropped.
		Approved: true, Dropped: true, Want: ErrCommitMoved, WantSays: "approved against commit",
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newRegradeFixture(t, restartProject, excludeDryRuns(t), nil)
			commitTree(t, f.Repo, readmeOnly)
			graded := gitHead(t, f.Repo)
			r, err := submitSingle(ctx, f.D, f.Project.ID, run.WithActor("alice"), run.WithDryRun(true))
			if err != nil {
				t.Fatalf("submit error = %v", err)
			}
			if r.PinnedCommit != graded || !r.PinnedByGate {
				t.Fatalf("pin = %q (by gate %v), want %q set by the gate", r.PinnedCommit,
					r.PinnedByGate, graded)
			}
			r.PinnedByGate = !test.Approved
			if test.Dropped {
				gitIn(t, f.Repo, "reset", "--hard", "HEAD~1")
			}
			commitTree(t, f.Repo, forcedRole)

			d := f.D
			if test.Fresh {
				d = secondWorker(t, f)
			}
			spec := roundhouse.Spec{Playbook: r.Playbook}
			cleanup, err := d.resolveProject(ctx, r, &spec)
			defer cleanup()
			if !errors.Is(err, test.Want) {
				t.Fatalf("resolveProject() error = %v, want %v", err, test.Want)
			}
			if test.Want == nil {
				if r.CommitSHA != graded {
					t.Errorf("CommitSHA = %q, want the graded commit %q", r.CommitSHA, graded)
				}
				checkRole(t, spec, restartRole)
				return
			}
			for _, want := range []string{graded, test.WantSays} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not say %q", err, want)
				}
			}
		})
	}
}

// TestALaterStepRunsTheGradedCommit covers a workflow whose branch moves between its steps. Every
// step takes the workflow's pin, so the second ran nothing after a push during the first.
func TestALaterStepRunsTheGradedCommit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newRegradeFixture(t, restartProject, excludeDryRuns(t), nil)
	graded := gitHead(t, f.Repo)
	step := run.PipelineStep{Name: "one", Tool: run.ToolAnsible, Playbook: "site.yml"}
	later := step
	later.Name = "two"
	flow, err := f.D.SubmitPipeline(ctx, "release", "hosts.ini", []run.PipelineStep{step, later},
		run.WithProject(f.Project.ID), run.WithActor("alice"), run.WithDryRun(true))
	if err != nil {
		t.Fatalf("SubmitPipeline() error = %v", err)
	}
	for i := range flow.Steps {
		child := stepRun(flow, flow.Steps[i], i, 0, nil)
		spec := roundhouse.Spec{Playbook: child.Playbook}
		cleanup, err := f.D.resolveProject(ctx, child, &spec)
		defer cleanup()
		if err != nil {
			t.Fatalf("step %d resolveProject() error = %v", i, err)
		}
		if child.CommitSHA != graded {
			t.Errorf("step %d CommitSHA = %q, want the graded commit %q", i, child.CommitSHA, graded)
		}
		checkRole(t, spec, restartRole)
		commitTree(t, f.Repo, map[string]string{
			"roles/web/tasks/main.yml": forcedRole["roles/web/tasks/main.yml"] + fmt.Sprintf("# %d\n", i),
		})
	}
}

// TestRunningBehindTheBranchIsLogged pins the one line that says a run executed a commit the branch
// has moved past, and that a run at the tip says nothing.
func TestRunningBehindTheBranchIsLogged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newRegradeFixture(t, restartProject, nil, nil)
	graded := gitHead(t, f.Repo)
	core, logs := observer.New(zap.InfoLevel)
	d := secondWorker(t, f)
	d.log = zap.New(core)
	resolve := func() {
		t.Helper()
		r := &run.Run{ID: "run_behind", Playbook: "site.yml", ProjectID: f.Project.ID,
			PinnedCommit: graded, PinnedByGate: true}
		spec := roundhouse.Spec{Playbook: r.Playbook}
		cleanup, err := d.resolveProject(ctx, r, &spec)
		defer cleanup()
		if err != nil {
			t.Fatalf("resolveProject() error = %v", err)
		}
	}
	resolve()
	if n := logs.FilterMessageSnippet("branch moved").Len(); n != 0 {
		t.Errorf("a run at the tip logged %d lines saying the branch moved", n)
	}
	commitTree(t, f.Repo, readmeOnly)
	resolve()
	lines := logs.FilterMessageSnippet("branch moved").All()
	if len(lines) != 1 {
		t.Fatalf("a run behind the tip logged %d lines, want 1", len(lines))
	}
	want := map[string]any{"run_id": "run_behind", "commit": graded, "tip": gitHead(t, f.Repo)}
	if diff := cmp.Diff(want, lines[0].ContextMap()); diff != "" {
		t.Errorf("log fields mismatch (-want +got):\n%s", diff)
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
