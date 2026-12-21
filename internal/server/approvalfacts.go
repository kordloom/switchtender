package server

import (
	"context"

	"go.uber.org/zap"

	"github.com/kordloom/switchtender/internal/project"
	"github.com/kordloom/switchtender/internal/run"
)

// approvalFacts is what an approver is told about waiting work that its record does not hold.
type approvalFacts struct {
	// gap is how far the branch has moved past the commit the work is pinned to, nil when the work
	// has no such gap.
	gap *project.BranchGap
	// maxAgeHours is how many hours after an approval the first workflow step it releases may still
	// start, zero when no limit covers the work.
	maxAgeHours int
}

// approvalFactReader reads approvalFacts. Its zero value reads none.
type approvalFactReader struct {
	// gaps reads how far a branch has moved, nil when that is not shown.
	gaps BranchGapReader
	// projects holds each project's approval age limit, nil when projects are not enabled.
	projects project.Store
	// log takes a project that could not be read.
	log *zap.Logger
}

// approvalFacts returns the server's reader of what an approver is told.
func (s *Server) approvalFacts() approvalFactReader {
	return approvalFactReader{gaps: s.branchGaps, projects: s.projects, log: s.log}
}

// read returns the facts of each run by id.
func (f approvalFactReader) read(ctx context.Context, runs ...*run.Run) map[string]approvalFacts {
	out := make(map[string]approvalFacts, len(runs))
	if len(runs) == 0 {
		return out
	}
	if f.gaps != nil {
		for id, gap := range f.gaps.BranchGaps(ctx, runs...) {
			out[id] = approvalFacts{gap: &gap}
		}
	}
	limits := map[string]int{}
	for _, r := range runs {
		if !approvalExpires(r) {
			continue
		}
		hours, known := limits[r.ProjectID]
		if !known {
			hours = f.limitOf(ctx, r.ProjectID)
			limits[r.ProjectID] = hours
		}
		facts := out[r.ID]
		facts.maxAgeHours = hours
		out[r.ID] = facts
	}
	return out
}

// approvalExpires reports whether r is a workflow whose steps check how old their approval is, which
// is one pinned for an approval to a commit of its project's branch.
func approvalExpires(r *run.Run) bool {
	return r.Kind == run.KindPipeline && r.ProjectID != "" && r.PinnedCommit != "" &&
		!r.PinnedByGate && r.GitRef == ""
}

// limitOf returns the approval age limit of the project with id, zero for no limit. A project that
// cannot be read shows no limit rather than failing the answer, since the step reads the limit again
// before it starts.
func (f approvalFactReader) limitOf(ctx context.Context, id string) int {
	if f.projects == nil {
		return 0
	}
	p, err := f.projects.Get(ctx, id)
	if err != nil {
		f.log.Warn("server: read a project's approval age limit: "+err.Error(), zap.String("project", id))
		return 0
	}
	return p.ApprovalAgeLimit()
}
