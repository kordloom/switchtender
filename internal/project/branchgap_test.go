//go:build !windows

package project

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/google/go-cmp/cmp"
)

// resetOrigin moves the branch of the repository at dir back to sha, the way a force push does.
func resetOrigin(t *testing.T, dir, sha string) {
	t.Helper()
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatalf("PlainOpen() error = %v", err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("Worktree() error = %v", err)
	}
	if err := wt.Reset(&git.ResetOptions{Commit: plumbing.NewHash(sha), Mode: git.HardReset}); err != nil {
		t.Fatalf("Reset() error = %v", err)
	}
}

// mergeOrigin commits a merge of ours and theirs to the repository at dir and returns it.
func mergeOrigin(t *testing.T, dir, ours, theirs string) string {
	t.Helper()
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatalf("PlainOpen() error = %v", err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatalf("Worktree() error = %v", err)
	}
	h, err := wt.Commit("merge", &git.CommitOptions{
		Author:            &object.Signature{Name: "test", Email: "test@example.invalid", When: time.Now()},
		Parents:           []plumbing.Hash{plumbing.NewHash(ours), plumbing.NewHash(theirs)},
		AllowEmptyCommits: true,
	})
	if err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
	return h.String()
}

// TestBranchGaps covers how far a branch has moved past a commit, counted on the branch as it stands
// at the remote: no commits, several, and a commit a force push took off the branch, which is
// reported as gone and never as a distance.
func TestBranchGaps(t *testing.T) {
	t.Parallel()
	push := func(t *testing.T, origin string, n int) (tip string) {
		t.Helper()
		for i := range n {
			tip = commitOrigin(t, origin, map[string]string{"site.yml": fmt.Sprintf("# push %d\n", i)})
		}
		return tip
	}
	tests := []struct {
		Move      func(t *testing.T, origin, base, pin string) (tip string)
		SHA       string
		WantState GapState
		WantAhead int
	}{{ // Test 0: The branch still points at the commit.
		Move:      func(_ *testing.T, _, _, pin string) string { return pin },
		WantState: GapCurrent,
	}, { // Test 1: Three pushes landed since.
		Move:      func(t *testing.T, origin, _, _ string) string { return push(t, origin, 3) },
		WantState: GapAhead, WantAhead: 3,
	}, { // Test 2: A force push dropped the commit and two others took its place.
		Move: func(t *testing.T, origin, base, _ string) string {
			resetOrigin(t, origin, base)
			return push(t, origin, 2)
		},
		WantState: GapGone,
	}, { // Test 3: A force push took the branch back to before the commit.
		Move: func(t *testing.T, origin, base, _ string) string {
			resetOrigin(t, origin, base)
			return base
		},
		WantState: GapGone,
	}, { // Test 4: The repository has never held the commit.
		Move:      func(_ *testing.T, _, _, pin string) string { return pin },
		SHA:       strings.Repeat("ab", 20),
		WantState: GapGone,
	}, { // Test 5: A branch cut before the commit was merged, so its two commits and the merge count.
		Move: func(t *testing.T, origin, base, pin string) string {
			resetOrigin(t, origin, base)
			side := push(t, origin, 2)
			resetOrigin(t, origin, pin)
			return mergeOrigin(t, origin, pin, side)
		},
		WantState: GapAhead, WantAhead: 3,
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			origin := t.TempDir()
			base := commitOrigin(t, origin, map[string]string{"README.md": "infra\n"})
			pin := commitOrigin(t, origin, map[string]string{"site.yml": "# approved\n"})
			s, err := NewSyncer(t.TempDir())
			if err != nil {
				t.Fatalf("NewSyncer() error = %v", err)
			}
			p := &Project{ID: "proj_gap", RepoURL: origin, Branch: "main"}
			// The checkout exists before the branch moves, as it does for a run that was pinned.
			if _, err := s.Fetch(p, ""); err != nil {
				t.Fatalf("Fetch() error = %v", err)
			}
			tip := test.Move(t, origin, base, pin)
			sha := test.SHA
			if sha == "" {
				sha = pin
			}
			got, err := s.BranchGaps(p, "", sha, base)
			if err != nil {
				t.Fatalf("BranchGaps() error = %v", err)
			}
			want := BranchGap{State: test.WantState, Branch: "main", Tip: tip, Ahead: test.WantAhead}
			if diff := cmp.Diff(want, got[sha]); diff != "" {
				t.Errorf("BranchGaps() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestBranchGapsRefuseAnUnreachableRemote pins that a branch that cannot be fetched is an error and
// never a gap of zero, which would tell an approver the branch had not moved.
func TestBranchGapsRefuseAnUnreachableRemote(t *testing.T) {
	t.Parallel()
	origin := t.TempDir()
	pin := commitOrigin(t, origin, map[string]string{"site.yml": "# approved\n"})
	s, err := NewSyncer(t.TempDir())
	if err != nil {
		t.Fatalf("NewSyncer() error = %v", err)
	}
	p := &Project{ID: "proj_gap", RepoURL: origin, Branch: "main"}
	if _, err := s.Fetch(p, ""); err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if err := os.Rename(filepath.Join(origin, ".git"), filepath.Join(origin, "gone")); err != nil {
		t.Fatalf("Rename() error = %v", err)
	}
	if got, err := s.BranchGaps(p, "", pin); err == nil {
		t.Errorf("BranchGaps() = %+v, want an error", got)
	}
}
