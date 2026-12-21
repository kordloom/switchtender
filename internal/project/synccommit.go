package project

import (
	"errors"
	"fmt"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
)

// SyncCommit brings the project's canonical checkout up to date with its remote as Sync does, and
// returns a private per-run Worktree holding the commit sha, along with the commit the branch now
// points at. It is how a run executes the commit its rules graded after the branch has moved on.
//
// When the branch still points at sha, the worktree is the copy Sync returns. Otherwise the commit
// is written from the object store into the run's own directory, with the dependencies that commit
// declares, and the canonical checkout stays on the branch.
//
// The commit must be reachable from the branch as it was just fetched, or ErrCommitNotOnBranch is
// returned. A force push is often how bad code is taken off a branch, and the commit it dropped can
// still sit in this machine's object store and not in another's, so reading it from there would
// run removed code and give each worker a different answer. The same check covers a project since
// pointed at another repository or branch.
func (s *Syncer) SyncCommit(p *Project, sshKey, sha string) (wt *Worktree, tip string, err error) {
	if err := ValidateRepoURL(p.RepoURL); err != nil {
		return nil, "", err
	}
	l := s.lock(p.ID)
	l.Lock()
	defer l.Unlock()

	// The branch's own dependencies are installed only once it is known to be what runs.
	canonical, tip, err := s.update(p, sshKey, false)
	if err != nil {
		return nil, "", err
	}
	if tip == sha {
		wt, err := s.canonicalWorktree(p, canonical, tip)
		return wt, tip, err
	}
	repo, err := git.PlainOpen(canonical)
	if err != nil {
		return nil, tip, fmt.Errorf("open checkout: %w", err)
	}
	commit, err := repo.CommitObject(plumbing.NewHash(sha))
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return nil, tip, fmt.Errorf("%w: %s", ErrCommitNotOnBranch, sha)
	}
	if err != nil {
		return nil, tip, fmt.Errorf("read commit %s: %w", sha, err)
	}
	head, err := repo.CommitObject(plumbing.NewHash(tip))
	if err != nil {
		return nil, tip, fmt.Errorf("read commit %s: %w", tip, err)
	}
	onBranch, err := commit.IsAncestor(head)
	if err != nil {
		return nil, tip, fmt.Errorf("find commit %s on the branch: %w", sha, err)
	}
	if !onBranch {
		return nil, tip, fmt.Errorf("%w: %s", ErrCommitNotOnBranch, sha)
	}
	wt, err = s.commitWorktree(p, commit)
	return wt, tip, err
}
