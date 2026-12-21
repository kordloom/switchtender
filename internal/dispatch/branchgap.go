package dispatch

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/kordloom/switchtender/internal/project"
	"github.com/kordloom/switchtender/internal/run"
)

const (
	// gapFresh is how long a project's branch, once read for an approver, is not fetched again.
	// The approval panels poll, and every reader of one asks about the same branches.
	gapFresh = 30 * time.Second
	// gapKeep is how old an answer may be and still be shown while a slow fetch is under way.
	gapKeep = 5 * time.Minute
	// gapWait is how long one question waits for the fetches it started.
	gapWait = 2 * time.Second
)

// branchGaps remembers how far each project's branch had moved past the commits approvals wait on.
type branchGaps struct {
	// mu guards projects and everything in them.
	mu sync.Mutex
	// projects holds what is known about each project by id.
	projects map[string]*projectGaps
}

// projectGaps is what is known about one project's branch.
type projectGaps struct {
	// asked holds the commits asked about since the last fetch started, which is what the next one
	// counts to, so a commit nobody waits on any longer is dropped.
	asked map[string]bool
	// gaps is what the last fetch found by commit, nil when it failed.
	gaps map[string]project.BranchGap
	// readAt is when the last fetch ended, zero before the first.
	readAt time.Time
	// done is closed when the fetch under way ends, nil when there is none.
	done chan struct{}
}

// BranchGaps returns, by run id, how far each run's branch has moved past the commit the run is
// pinned to, so an approver sees what the approval covers and what it leaves out. A run with no
// project or no pin has no gap and is left out, and so is a run that names a ref, since its commit
// comes from there and not from the branch.
//
// The branch is fetched at most once in gapFresh for each project, however many people are looking.
// The answer never waits longer than gapWait on a remote: a branch not read by then, or one that
// could not be read at all, is reported as unread, so a git host that is down cannot keep an
// approval from being shown or decided. This is what an approver reads and nothing more. The commit
// is checked against the branch again when it is about to run.
func (d *Dispatcher) BranchGaps(ctx context.Context, runs ...*run.Run) map[string]project.BranchGap {
	out := map[string]project.BranchGap{}
	if d.projects == nil || d.syncer == nil {
		return out
	}
	pins := map[string][]string{}
	for _, r := range runs {
		if hasBranchGap(r) {
			pins[r.ProjectID] = append(pins[r.ProjectID], r.PinnedCommit)
		}
	}
	var waits []<-chan struct{}
	for id, shas := range pins {
		if done := d.readBranch(id, shas); done != nil {
			waits = append(waits, done)
		}
	}
	timer := time.NewTimer(gapWait)
	defer timer.Stop()
wait:
	for _, done := range waits {
		select {
		case <-done:
		case <-timer.C:
			break wait
		case <-ctx.Done():
			break wait
		}
	}
	for _, r := range runs {
		if hasBranchGap(r) {
			out[r.ID] = d.knownGap(r.ProjectID, r.PinnedCommit)
		}
	}
	return out
}

// hasBranchGap reports whether r is pinned to a commit of its project's branch.
func hasBranchGap(r *run.Run) bool {
	return r != nil && r.ProjectID != "" && r.PinnedCommit != "" && r.GitRef == ""
}

// readBranch starts a fetch of the project with id when what is known about shas is missing or old,
// and returns a channel closed when the fetch under way ends, or nil when there is none.
func (d *Dispatcher) readBranch(id string, shas []string) <-chan struct{} {
	d.gaps.mu.Lock()
	defer d.gaps.mu.Unlock()
	if d.gaps.projects == nil {
		d.gaps.projects = map[string]*projectGaps{}
	}
	known := d.gaps.projects[id]
	if known == nil {
		known = &projectGaps{asked: map[string]bool{}}
		d.gaps.projects[id] = known
	}
	missing := false
	for _, sha := range shas {
		known.asked[sha] = true
		if _, ok := known.gaps[sha]; !ok && known.gaps != nil {
			missing = true
		}
	}
	if known.done != nil {
		return known.done
	}
	if !missing && !known.readAt.IsZero() && d.now().Sub(known.readAt) < gapFresh || d.ctx.Err() != nil {
		return nil
	}
	known.done = make(chan struct{})
	asked := slices.Sorted(maps.Keys(known.asked))
	known.asked = map[string]bool{}
	d.wg.Add(1)
	go d.fetchGaps(id, known, asked)
	return known.done
}

// fetchGaps fetches the branch of the project with id, counts how far it is past each of shas, and
// keeps the answer in known. A failure is kept as well, so a remote that is down is not asked again
// by every poll.
func (d *Dispatcher) fetchGaps(id string, known *projectGaps, shas []string) {
	defer d.wg.Done()
	gaps, err := d.gapsOf(d.ctx, id, shas)
	if err != nil {
		d.log.Warn("dispatch: read how far a branch moved past a pinned commit: "+err.Error(),
			zap.String("project", id))
	}
	d.gaps.mu.Lock()
	defer d.gaps.mu.Unlock()
	known.gaps, known.readAt = gaps, d.now()
	close(known.done)
	known.done = nil
}

// gapsOf counts how far the branch of the project with id is past each of shas.
func (d *Dispatcher) gapsOf(ctx context.Context, id string, shas []string) (map[string]project.BranchGap, error) {
	p, err := d.projects.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	sshKey, release, err := d.projectKey(ctx, p)
	defer release()
	if err != nil {
		return nil, err
	}
	return d.syncer.BranchGaps(p, sshKey, shas...)
}

// knownGap returns what is known about the commit sha of the project with id, unread when nothing
// is or when it is too old to show.
func (d *Dispatcher) knownGap(id, sha string) project.BranchGap {
	d.gaps.mu.Lock()
	defer d.gaps.mu.Unlock()
	if known := d.gaps.projects[id]; known != nil && d.now().Sub(known.readAt) < gapKeep {
		if gap, ok := known.gaps[sha]; ok {
			return gap
		}
	}
	return project.BranchGap{State: project.GapUnread}
}
