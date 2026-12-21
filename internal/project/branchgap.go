package project

import (
	"errors"
	"fmt"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// GapState says where a commit stands against its project's branch.
type GapState string

const (
	// GapCurrent means the branch points at the commit.
	GapCurrent GapState = "current"
	// GapAhead means the branch holds the commit and newer ones past it.
	GapAhead GapState = "ahead"
	// GapGone means the branch no longer holds the commit, as after a force push.
	GapGone GapState = "gone"
	// GapUnread means the branch could not be read, so nothing is known about it.
	GapUnread GapState = "unread"
)

// BranchGap says how far a project's branch has moved past one commit.
type BranchGap struct {
	// State says where the commit stands against the branch.
	State GapState `json:"state"`
	// Branch is the branch's name, empty for the repository's default branch.
	Branch string `json:"branch,omitempty"`
	// Tip is the commit the branch points at, empty when it was not read.
	Tip string `json:"tip,omitempty"`
	// Ahead is how many commits the branch holds that the commit does not, set only when State is
	// GapAhead. There is no distance to a commit the branch dropped.
	Ahead int `json:"ahead,omitempty"`
}

// BranchGaps fetches the project's branch once and returns how far it has moved past each commit in
// shas, by commit. It asks what SyncCommit asks before a run executes a pinned commit, so what an
// approver is shown and what happens after the approval agree. Like Fetch it writes no run directory
// and installs no dependencies. A branch that cannot be read is an error, never a gap of zero.
func (s *Syncer) BranchGaps(p *Project, sshKey string, shas ...string) (map[string]BranchGap, error) {
	if err := ValidateRepoURL(p.RepoURL); err != nil {
		return nil, err
	}
	l := s.lock(p.ID)
	l.Lock()
	defer l.Unlock()
	canonical, tip, err := s.update(p, sshKey, false)
	if err != nil {
		return nil, err
	}
	repo, err := git.PlainOpen(canonical)
	if err != nil {
		return nil, fmt.Errorf("open checkout: %w", err)
	}
	head, err := repo.CommitObject(plumbing.NewHash(tip))
	if err != nil {
		return nil, fmt.Errorf("read commit %s: %w", tip, err)
	}
	gaps := make(map[string]BranchGap, len(shas))
	for _, sha := range shas {
		gap := BranchGap{Branch: p.Branch, Tip: tip}
		if gap.State, gap.Ahead, err = gapTo(repo, head, sha); err != nil {
			return nil, err
		}
		gaps[sha] = gap
	}
	return gaps, nil
}

// gapTo returns where the commit sha stands against head, and how many commits head is past it.
func gapTo(repo *git.Repository, head *object.Commit, sha string) (GapState, int, error) {
	if head.Hash.String() == sha {
		return GapCurrent, 0, nil
	}
	commit, err := repo.CommitObject(plumbing.NewHash(sha))
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return GapGone, 0, nil
	}
	if err != nil {
		return "", 0, fmt.Errorf("read commit %s: %w", sha, err)
	}
	onBranch, err := commit.IsAncestor(head)
	if err != nil {
		return "", 0, fmt.Errorf("find commit %s on the branch: %w", sha, err)
	}
	if !onBranch {
		return GapGone, 0, nil
	}
	ahead, err := commitsBetween(commit, head)
	if err != nil {
		return "", 0, fmt.Errorf("count commits past %s: %w", sha, err)
	}
	return GapAhead, ahead, nil
}

// commitsBetween counts the commits reachable from head and not from base, which is what git
// rev-list --count base..head counts, merged branches included.
func commitsBetween(base, head *object.Commit) (int, error) {
	held := map[plumbing.Hash]bool{}
	mark := func(c *object.Commit) error {
		held[c.Hash] = true
		return nil
	}
	if err := object.NewCommitPreorderIter(base, nil, nil).ForEach(mark); err != nil {
		return 0, err
	}
	n := 0
	err := object.NewCommitPreorderIter(head, held, nil).ForEach(func(*object.Commit) error {
		n++
		return nil
	})
	return n, err
}
