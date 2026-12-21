package dispatch

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"

	"github.com/kordloom/switchtender/internal/audit"
	"github.com/kordloom/switchtender/internal/outcome"
	"github.com/kordloom/switchtender/internal/project"
	"github.com/kordloom/switchtender/internal/run"
)

// ApprovalExpiredError is returned when the first step an approval releases starts later after it
// than the project allows. Its text is what the step's record shows, so it reads as a sentence.
type ApprovalExpiredError struct {
	// Age is how long before the step's start the approval was given.
	Age time.Duration
	// LimitHours is the project's limit in hours.
	LimitHours int
	// WaitedOnSteps is whether the step was late because steps ahead of it were still running after
	// the approval, rather than because it sat in the queue.
	WaitedOnSteps bool
}

// Error says how old the approval was, what the limit is, and what to do next.
func (e *ApprovalExpiredError) Error() string {
	if e.WaitedOnSteps {
		return fmt.Sprintf("Approval expired: approved %s ago, before earlier steps finished; this "+
			"project's limit is %dh. Start the workflow again, put the approval step after the long "+
			"step, or raise the project's limit.", ageText(e.Age), e.LimitHours)
	}
	return fmt.Sprintf("Approval expired: approved %s ago, this project's limit is %dh. "+
		"Start the workflow again.", ageText(e.Age), e.LimitHours)
}

// ageText renders an approval's age in hours and minutes. A part of a minute counts as a whole one,
// so an age past a limit never reads as the limit itself.
func ageText(age time.Duration) string {
	minutes := int64((age + time.Minute - 1) / time.Minute)
	if minutes%60 == 0 {
		return fmt.Sprintf("%dh", minutes/60)
	}
	return fmt.Sprintf("%dh %dm", minutes/60, minutes%60)
}

// releasingDecision is the decision that let a step run: the latest of those it waits behind.
type releasingDecision struct {
	// id is the decision's id, which is also the id of its chain entry.
	id string
	// at is when it was made.
	at time.Time
	// approved is whether it was a yes. A denial or a timeout releases the deny path.
	approved bool
}

// checkApprovalAge refuses r, a step of a workflow pinned for an approval, when the approval that
// released it is older than p allows. It is asked once per approval, of the first step the approval
// releases, and stamps what it compared on r whichever way it goes. A step behind one that already
// used the approval is not asked, so a long chain never dies halfway, and neither is a step no
// approval released: one ahead of the approval, or one on its deny path. Time in the queue counts,
// because the age runs to the step's own start.
func (d *Dispatcher) checkApprovalAge(ctx context.Context, p *project.Project, r *run.Run) error {
	limit := p.ApprovalAgeLimit()
	if limit == 0 || r.ParentID == nil {
		return nil
	}
	started := d.now()
	if r.StartedAt != nil {
		started = *r.StartedAt
	}
	unreadable := func(err error) error {
		d.log.Error("dispatch: read when a workflow was approved: "+err.Error(),
			zap.String("run_id", r.ID), zap.String("workflow_id", *r.ParentID))
		return ErrApprovalTime
	}
	// The reads outlive a cancellation, so a shutdown is never recorded as an approval whose time
	// could not be told.
	read := context.WithoutCancel(ctx)
	var parent *run.Run
	var steps []*run.Run
	if err := withRetries(func() (err error) {
		if parent, err = d.store.Get(read, *r.ParentID); err != nil {
			return err
		}
		steps, err = d.store.Steps(read, parent.ID)
		return err
	}); err != nil {
		return unreadable(err)
	}
	decidedAt := d.decisionTimes(read)
	released, err := releasedBy(parent, r, steps, decidedAt)
	if err != nil {
		return unreadable(err)
	}
	if released == nil || !released.approved {
		return nil
	}
	expires := released.at.Add(time.Duration(limit) * time.Hour)
	for _, u := range steps {
		if u.ID == r.ID || !usedApproval(u, r.ID, started, expires) {
			continue
		}
		other, err := releasedBy(parent, u, steps, decidedAt)
		if err != nil {
			return unreadable(err)
		}
		if other != nil && other.id == released.id {
			return nil
		}
	}
	r.ApprovalAge = &run.ApprovalAge{ApprovedAt: released.at, LimitHours: limit}
	if started.After(expires) {
		return &ApprovalExpiredError{Age: started.Sub(released.at), LimitHours: limit,
			WaitedOnSteps: waitedOnSteps(outcome.StepsAhead(parent, r, steps), released.at, started,
				time.Duration(limit)*time.Hour)}
	}
	return nil
}

// waitedOnSteps reports whether a late step was made late by the steps ahead of it: the last of them
// ended after the approval, and the step started within limit of that end. One that sat in the queue
// past the limit after they ended would have been late wherever the approval stood.
func waitedOnSteps(ahead []*run.Run, approved, started time.Time, limit time.Duration) bool {
	var last time.Time
	for _, u := range ahead {
		if u.Kind != run.KindApproval && u.EndedAt != nil && u.EndedAt.After(last) {
			last = *u.EndedAt
		}
	}
	return last.After(approved) && started.Sub(last) <= limit
}

// usedApproval reports whether the step u used an approval expiring at expires before the step id,
// which started at started. A step uses the approval by starting in time. One that started late and
// still recorded a commit got past this check, under a limit the project has shortened since. A step
// refused for its age did neither, so two late steps are both refused. An approval step uses the
// approval ahead of it by asking. Two steps that started together are ordered by id, so exactly one
// of them is the first.
func usedApproval(u *run.Run, id string, started, expires time.Time) bool {
	if u.CommitSHA != "" {
		return true
	}
	at := u.StartedAt
	if u.Kind == run.KindApproval {
		at = &u.CreatedAt
	}
	if at == nil || at.After(expires) {
		return false
	}
	return at.Before(started) || at.Equal(started) && u.ID < id
}

// releasedBy returns the decision that released the step r of the workflow parent, nil for a step
// nothing decided on. Of the workflow's own approval and every approval step r waits behind, the
// latest is the one that let it go.
func releasedBy(parent, r *run.Run, steps []*run.Run,
	decidedAt func(*run.Run) (time.Time, error)) (*releasingDecision, error) {
	decided := outcome.DecidedAhead(parent, r, steps)
	if parent.DecisionID != "" {
		decided = append([]*run.Run{parent}, decided...)
	}
	var latest *releasingDecision
	for _, held := range decided {
		at, err := decidedAt(held)
		if err != nil {
			return nil, err
		}
		if latest == nil || !at.Before(latest.at) {
			latest = &releasingDecision{id: held.DecisionID, at: at,
				approved: held == parent || held.Status == run.StatusSucceeded}
		}
	}
	return latest, nil
}

// decisionTimes returns a reader of when the decision on a held workflow or an approval step was
// made, which reads each decision once. The chain entry says so when a chain is kept, since a row's
// own times can be rewritten. Without a chain an approval step ends as it is decided, and a held
// workflow's decision is dated by its record.
func (d *Dispatcher) decisionTimes(ctx context.Context) func(*run.Run) (time.Time, error) {
	known := map[string]time.Time{}
	return func(held *run.Run) (time.Time, error) {
		if at, ok := known[held.DecisionID]; ok {
			return at, nil
		}
		var at time.Time
		err := withRetries(func() error {
			switch {
			case d.audits != nil:
				e, err := d.chainEntry(ctx, held.DecisionID)
				if err != nil {
					return err
				}
				if e == nil {
					return fmt.Errorf("chain entry %s: %w", held.DecisionID, audit.ErrEntryNotFound)
				}
				at = e.At
			case held.Kind == run.KindApproval && held.EndedAt != nil:
				at = *held.EndedAt
			default:
				rec, err := d.decisions.Get(ctx, held.DecisionID)
				if err != nil {
					return err
				}
				at = rec.At
			}
			return nil
		})
		if err == nil && at.IsZero() {
			err = errors.New("the decision carries no time")
		}
		if err != nil {
			return time.Time{}, fmt.Errorf("decision %s: %w", held.DecisionID, err)
		}
		known[held.DecisionID] = at
		return at, nil
	}
}
