package dispatch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/kordloom/switchtender/internal/project"
	"github.com/kordloom/switchtender/internal/run"
)

// TestBranchGapsSaysHowFarTheBranchMoved covers what an approver is told about the commit a waiting
// run is pinned to, for each thing that can happen to the branch meanwhile, and which runs have
// nothing to be told.
func TestBranchGapsSaysHowFarTheBranchMoved(t *testing.T) {
	t.Parallel()
	pinned := func(f approvalPinFixture) *run.Run {
		return &run.Run{ID: "run_held", ProjectID: "proj_pin", PinnedCommit: f.Approved}
	}
	tests := []struct {
		// Change moves the branch, and returns the tip the answer names.
		Change func(t *testing.T, f approvalPinFixture) string
		// Edit changes the run asked about.
		Edit func(r *run.Run)
		// Want is the answer without its tip, and nil when the run has none.
		Want *project.BranchGap
	}{{ // Test 0: Nothing was pushed.
		Change: func(_ *testing.T, f approvalPinFixture) string { return f.Approved },
		Want:   &project.BranchGap{State: project.GapCurrent, Branch: "main"},
	}, { // Test 1: One push landed.
		Change: func(t *testing.T, f approvalPinFixture) string { return f.push(t, false) },
		Want:   &project.BranchGap{State: project.GapAhead, Branch: "main", Ahead: 1},
	}, { // Test 2: A force push dropped the commit.
		Change: func(t *testing.T, f approvalPinFixture) string { return f.push(t, true) },
		Want:   &project.BranchGap{State: project.GapGone, Branch: "main"},
	}, { // Test 3: The repository cannot be read.
		Change: func(t *testing.T, f approvalPinFixture) string {
			t.Helper()
			if err := os.Rename(filepath.Join(f.Repo, ".git"), filepath.Join(f.Repo, "gone")); err != nil {
				t.Fatalf("Rename() error = %v", err)
			}
			return ""
		},
		Want: &project.BranchGap{State: project.GapUnread},
	}, { // Test 4: The project was deleted.
		Edit: func(r *run.Run) { r.ProjectID = "proj_gone" },
		Want: &project.BranchGap{State: project.GapUnread},
	}, { // Test 5: A run no commit is pinned for.
		Edit: func(r *run.Run) { r.PinnedCommit = "" },
	}, { // Test 6: A run that draws from no project.
		Edit: func(r *run.Run) { r.ProjectID = "" },
	}, { // Test 7: A run whose commit comes from a ref and not from the branch.
		Edit: func(r *run.Run) { r.GitRef = "refs/pull/7/head" },
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			f := newApprovalPinFixture(t, "main")
			r := pinned(f)
			if test.Edit != nil {
				test.Edit(r)
			}
			tip := ""
			if test.Change != nil {
				tip = test.Change(t, f)
			}
			want := map[string]project.BranchGap{}
			if test.Want != nil {
				gap := *test.Want
				gap.Tip = tip
				want[r.ID] = gap
			}
			if diff := cmp.Diff(want, f.D.BranchGaps(context.Background(), r)); diff != "" {
				t.Errorf("BranchGaps() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestBranchGapsFetchesOnceForEveryReader pins that a page polling the panel does not fetch the
// project each time, that a commit nobody asked about before is still answered at once, and that an
// old answer is read again.
func TestBranchGapsFetchesOnceForEveryReader(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newApprovalPinFixture(t, "main")
	var skipped atomic.Int64
	start := time.Now()
	f.D.now = func() time.Time { return start.Add(time.Duration(skipped.Load())) }
	r := &run.Run{ID: "run_held", ProjectID: "proj_pin", PinnedCommit: f.Approved}
	ahead := func(r *run.Run) int { return f.D.BranchGaps(ctx, r)[r.ID].Ahead }

	f.push(t, false)
	if got := ahead(r); got != 1 {
		t.Fatalf("ahead = %d after one push, want 1", got)
	}
	commitTree(t, f.Repo, map[string]string{"notes.md": "second push\n"})
	if got := ahead(r); got != 1 {
		t.Errorf("ahead = %d inside the fresh window, want the kept answer 1", got)
	}
	later := &run.Run{ID: "run_later", ProjectID: "proj_pin", PinnedCommit: gitHead(t, f.Repo)}
	if got := f.D.BranchGaps(ctx, later)[later.ID].State; got != project.GapCurrent {
		t.Errorf("state = %q for a commit asked about for the first time, want %q", got,
			project.GapCurrent)
	}
	commitTree(t, f.Repo, map[string]string{"notes.md": "third push\n"})
	skipped.Store(int64(gapFresh))
	if got := ahead(r); got != 3 {
		t.Errorf("ahead = %d once the answer was old, want 3", got)
	}
}

// stuckProjects is a project store whose reads wait until they are let go, the way a git host that
// accepts a connection and says nothing holds a fetch.
type stuckProjects struct {
	project.Store
	// release lets the waiting reads go when it is closed.
	release chan struct{}
}

// Get waits for the release and then reads the project.
func (s stuckProjects) Get(ctx context.Context, id string) (*project.Project, error) {
	<-s.release
	return s.Store.Get(ctx, id)
}

// TestBranchGapsNeverWaitsOnAStuckRemote pins that a git host that does not answer holds an
// approver for gapWait at most, and that the branch is read once the host answers.
func TestBranchGapsNeverWaitsOnAStuckRemote(t *testing.T) {
	t.Parallel()
	f := newApprovalPinFixture(t, "main")
	stuck := stuckProjects{Store: f.D.projects, release: make(chan struct{})}
	f.D.projects = stuck
	r := &run.Run{ID: "run_held", ProjectID: "proj_pin", PinnedCommit: strings.Repeat("ab", 20)}

	began := time.Now()
	got := f.D.BranchGaps(context.Background(), r)
	if took := time.Since(began); took > gapWait+3*time.Second {
		t.Errorf("BranchGaps() took %s, want about %s", took, gapWait)
	}
	want := map[string]project.BranchGap{r.ID: {State: project.GapUnread}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("BranchGaps() mismatch (-want +got):\n%s", diff)
	}

	close(stuck.release)
	r.PinnedCommit = f.Approved
	if got := f.D.BranchGaps(context.Background(), r)[r.ID].State; got == project.GapUnread {
		// The fetch that was stuck did not cover this commit, so the next question starts one.
		got = f.D.BranchGaps(context.Background(), r)[r.ID].State
		if got != project.GapCurrent {
			t.Errorf("state = %q once the remote answered, want %q", got, project.GapCurrent)
		}
	}
}
