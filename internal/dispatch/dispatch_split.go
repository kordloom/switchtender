package dispatch

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/kordloom/switchtender/internal/audit"
	"github.com/kordloom/switchtender/internal/binding"
	"github.com/kordloom/switchtender/internal/outcome"
	"github.com/kordloom/switchtender/internal/run"
)

// parentMayStart claims the parent for this coordinator and reports whether it may begin.
//
// The claim is a compare-and-swap from the status the parent should still be in, which makes the
// check and the start one operation. Reading the stored state and then writing was two, and the
// write is an upsert, so a cancel landing between them was silently undone and the whole fan-out
// executed after the API had already answered "canceled". CancelPending terminalizes an unclaimed
// parent without setting the cancel flag, so nothing downstream would have caught it either.
//
// A swap that changes nothing means the parent is no longer where it was left: canceled, already
// coordinated, or swept. Either way this coordinator does not own it and settles its children
// instead of starting them.
//
// A split or workflow parent never reaches the executor, so it is held to its seal here, before the
// fence, the way execute holds a run: a parent rewritten after its decision fails with the reason
// and its children are settled rather than started.
func (d *Dispatcher) parentMayStart(parent *run.Run, childIDs []string) bool {
	ctx := context.Background()
	if reason := d.bindingRefusal(ctx, parent); reason != "" {
		d.cancelChildren(childIDs)
		d.finalize(parent, run.StatusFailed, nil, reason)
		d.publisher.CloseRun(parent.ID)
		return false
	}
	// Retried like every other store write in this file. It is the one write that decides whether a
	// whole fan-out lives, and under SQLite a single writer with a busy timeout means contention is
	// expected rather than exceptional, so one busy moment must not hard-fail a healthy split.
	var ok bool
	err := withRetries(func() error {
		var terr error
		ok, terr = d.store.TransitionStatusAndClaim(ctx, parent.ID, parent.Status,
			run.StatusRunning, d.owner, d.now())
		return terr
	})
	if err != nil {
		// The store is unreachable. Starting on an unknown state risks resurrecting a canceled
		// run, and the fence exists precisely for that uncertainty.
		d.log.Error("dispatch: could not claim parent to start it: "+err.Error(),
			zap.String("run_id", parent.ID))
		d.cancelChildren(childIDs)
		// The parent is settled too, not just its children. Leaving it running while its children
		// are canceled and its stream is closed is a half-state that only the lease sweep would
		// eventually resolve, and only for a parent that happened to hold a lease.
		d.finalize(parent, run.StatusFailed, nil, "could not start coordination: "+err.Error())
		d.publisher.CloseRun(parent.ID)
		return false
	}
	if !ok {
		current, gerr := d.store.Get(ctx, parent.ID)
		status := "unknown"
		if gerr == nil {
			status = string(current.Status)
		}
		d.log.Info("dispatch: parent moved on before its coordination started",
			zap.String("run_id", parent.ID), zap.String("status", status))
		d.cancelChildren(childIDs)
		if gerr == nil && !current.Status.Terminal() {
			d.finalize(parent, run.StatusCanceled, nil, "")
		}
		// A UI tailing this parent has to see the stream end, as it does on every other terminal
		// path.
		d.publisher.CloseRun(parent.ID)
		return false
	}
	return true
}

// idsOf returns the ids of a set of runs.
func idsOf(runs []*run.Run) []string {
	out := make([]string, len(runs))
	for i, r := range runs {
		out[i] = r.ID
	}
	return out
}

// startParentRow persists a coordinated parent's transition to running without erasing the lease the
// start fence just stamped. These parents never pass through Claim, so their in-memory ClaimedAt is
// nil, and the whole-row save writes every column: saving nil over the fence's stamp left a running,
// claimed row with no lease time, which no sweep clause reaches, so a coordinator that died before
// its first heartbeat stranded the parent as running and unkillable forever. The stamp is read back
// so the store's clock stays the lease's clock; when that read fails the local clock stands in,
// because a slightly skewed lease is sweepable and a missing one is not.
func (d *Dispatcher) startParentRow(parent *run.Run) {
	started := d.now()
	parent.Status = run.StatusRunning
	parent.StartedAt = &started
	parent.ClaimedBy = d.owner
	if current, err := d.store.Get(context.Background(), parent.ID); err == nil && current.ClaimedAt != nil {
		parent.ClaimedAt = current.ClaimedAt
	} else {
		parent.ClaimedAt = &started
	}
	_ = d.save(parent)
	d.notifyStarted(parent)
}

// coordinate waits for the parent's shards, which execute wherever a claim loop picks them up,
// and finalizes the parent from their stored results. The parent carries this process's lease so
// a dead coordinator is swept, and canceling the parent propagates through the store to every
// shard no matter which process holds it.
func (d *Dispatcher) coordinate(parent *run.Run, children []*run.Run) {
	defer d.wg.Done()

	parentCtx, cancelParent := context.WithCancelCause(d.ctx)
	d.register(parent.ID, cancelParent)
	defer d.unregister(parent.ID)
	defer cancelParent(nil)

	if !d.parentMayStart(parent, idsOf(children)) {
		return
	}
	d.startParentRow(parent)

	watchCtx, stopWatch := context.WithCancel(parentCtx)
	defer stopWatch()
	go d.watch(watchCtx, parent.ID)

	ids := make([]string, len(children))
	for i, c := range children {
		ids[i] = c.ID
	}
	statuses := d.waitChildren(parentCtx, ids)

	allSucceeded := true
	anyCanceled := false
	anyInterrupted := false
	for _, status := range statuses {
		if status != run.StatusSucceeded {
			allSucceeded = false
		}
		switch status {
		case run.StatusCanceled:
			anyCanceled = true
		case run.StatusInterrupted:
			anyInterrupted = true
		}
	}
	switch {
	case allSucceeded:
		code := 0
		d.finalize(parent, run.StatusSucceeded, &code, "")
	// A shard the server stopped explains the whole split, and it takes precedence over a failure:
	// nothing was learned about the shards that never finished, so calling the split failed would
	// state an outcome the run never reached. It is also the state a partial retry accepts.
	case anyInterrupted:
		d.finalize(parent, run.StatusInterrupted, nil, errShuttingDown.Error())
	case anyCanceled:
		d.finalize(parent, run.StatusCanceled, nil, "")
	default:
		code := 1
		d.finalize(parent, run.StatusFailed, &code, "")
	}
	d.publisher.CloseRun(parent.ID)
}

// childPollInterval is how often a coordinator checks its children's stored states.
const childPollInterval = 500 * time.Millisecond

// waitChildren polls the store until every child reaches a terminal state and returns their
// statuses in order. Reads use ctx, so a shutdown or a canceled parent stops the poll promptly
// rather than spinning against a closing store. On cancellation the children are cancel-requested
// through the store, any that no executor has claimed yet are finalized canceled directly, and any
// child not yet terminal is reported canceled, the honest summary for an interrupted parent. A child
// that already reached a terminal state keeps its own result, because that result is what the store
// holds and what the parent's committed outcome has to agree with.
func (d *Dispatcher) waitChildren(ctx context.Context, ids []string) []run.Status {
	statuses := make([]run.Status, len(ids))
	canceled := false
	parent := ""
	for {
		byID := d.childStatuses(ctx, ids, &parent)
		done := 0
		for i, id := range ids {
			if statuses[i].Terminal() {
				done++
				continue
			}
			status, ok := byID[id]
			if !ok {
				continue
			}
			// A terminal status is recorded whatever the parent's context is doing. Skipping the
			// tick that first notices the cancellation dropped results that were already sitting
			// terminal in the store, and the stop path below then reported those shards stopped, so
			// a parent's committed outcome said a change which landed on every host did not happen.
			// Only a child that is genuinely not terminal is the coordinator's to summarize.
			if status.Terminal() {
				statuses[i] = status
				done++
			}
		}
		if done == len(ids) {
			return statuses
		}
		if ctx.Err() != nil && !canceled {
			canceled = true
			d.cancelChildren(ids)
		}
		select {
		case <-time.After(childPollInterval):
		case <-ctx.Done():
			// Shutting down or the parent was canceled: request cancellation once, then stop waiting
			// instead of polling a store that may be closing. Children still running are reported
			// stopped, so the parent finalizes the same way they did.
			if !canceled {
				d.cancelChildren(ids)
			}
			stopped := d.stoppedStatus()
			for i := range statuses {
				if !statuses[i].Terminal() {
					statuses[i] = stopped
				}
			}
			return statuses
		}
	}
}

// childStatuses reads the current status of the tracked children. A single child is a point read;
// a wider set resolves the shared parent once, then reads all children in one parent-scoped query
// per tick, so a 512-shard split does not issue hundreds of point reads every poll interval. When
// the parent-scoped read fails it falls back to point reads for that tick.
func (d *Dispatcher) childStatuses(ctx context.Context, ids []string, parent *string) map[string]run.Status {
	out := make(map[string]run.Status, len(ids))
	pointReads := func() {
		for _, id := range ids {
			if r, err := d.store.Get(ctx, id); err == nil {
				out[id] = r.Status
			}
		}
	}
	if len(ids) == 1 {
		pointReads()
		return out
	}
	if *parent == "" {
		r, err := d.store.Get(ctx, ids[0])
		if err != nil || r.ParentID == nil {
			pointReads()
			return out
		}
		*parent = *r.ParentID
	}
	children, err := d.store.Shards(ctx, *parent)
	if err != nil {
		pointReads()
		return out
	}
	for _, c := range children {
		out[c.ID] = c.Status
	}
	return out
}

// stoppedStatus reports the terminal status to record for a run this dispatcher is stopping: canceled
// when somebody asked for it, interrupted when the server itself is going down. The two read the same
// from inside a stop, and telling them apart is what keeps a restart from writing the record a person
// clicking cancel leaves, and what lets a partial retry recover afterward.
func (d *Dispatcher) stoppedStatus() run.Status {
	if errors.Is(context.Cause(d.ctx), errShuttingDown) {
		return run.StatusInterrupted
	}
	return run.StatusCanceled
}

// stoppedReason is the error text to store beside stoppedStatus, empty for a cancel because a cancel
// speaks for itself.
func (d *Dispatcher) stoppedReason() string {
	if errors.Is(context.Cause(d.ctx), errShuttingDown) {
		return errShuttingDown.Error()
	}
	return ""
}

// cancelChildren asks every non-terminal child to stop: claimed children through their executor's
// cancel watch, unclaimed ones finalized directly since no executor will ever run them.
func (d *Dispatcher) cancelChildren(ids []string) {
	for _, id := range ids {
		r, err := d.store.Get(context.Background(), id)
		if err != nil || r.Status.Terminal() {
			continue
		}
		if err := d.store.RequestCancel(context.Background(), id); err != nil {
			d.log.Warn("dispatch: request child cancel: "+err.Error(), zap.String("run_id", id))
		}
		d.Cancel(id)
		// A held shard is settled here too. Finalizing only an unclaimed pending child left a shard
		// in pending_approval carrying a cancel flag that nothing acts on: no executor holds it, so
		// nothing reads the flag, and orphan resolution covers only an interrupted parent. It sat
		// in the approval queue forever, and approving it ran it under a parent that is gone.
		if r.ClaimedBy == "" &&
			(r.Status == run.StatusPending || r.Status == run.StatusPendingApproval) {
			d.finalize(r, d.stoppedStatus(), nil, d.stoppedReason())
		}
	}
}

// SubmitPipeline runs playbook steps as one pipeline and returns the parent run in pending state.
// Each step is a child run, so it gets the full matrix, events, and cross run treatment. Steps run
// in order, or as a dependency graph when any step declares depends_on. A step that fails stops
// what follows or depends on it unless the step is marked continue on failure.
func (d *Dispatcher) SubmitPipeline(ctx context.Context, name, inventory string, steps []run.PipelineStep, opts ...run.SubmitOption) (*run.Run, error) {
	// The parent keeps a copy of the steps, never the caller's slice. Saving cleans each step's text
	// in place, so a parent holding the caller's slice rewrote it under them: two submissions of one
	// definition raced, and a definition held in memory changed as a side effect of being run.
	steps = run.ClonePipelineSteps(steps)
	if err := run.ValidatePipeline(steps); err != nil {
		return nil, err
	}

	parent := &run.Run{
		ID: run.NewID(), Playbook: name, Inventory: inventory, Kind: run.KindPipeline,
		Status: run.StatusPending, CreatedAt: d.now(),
	}
	run.ApplyOptions(parent, opts)
	stampReceipt(ctx, parent)
	stampOrg(ctx, parent)
	stampInitiator(ctx, parent)
	stampAccount(ctx, parent)
	// The graph is stored on the parent so a pipeline held for approval can still be executed after
	// a restart, and so a finished pipeline can show the shape it ran.
	parent.Steps = steps
	// A retried pipeline returns the original parent instead of running its steps a second time.
	if existing, err := d.idempotentLookup(ctx, parent.IdempotencyKey); err != nil {
		return nil, err
	} else if existing != nil {
		return existing, nil
	}
	if err := d.validateRun(ctx, parent); err != nil {
		return nil, err
	}
	if err := d.resolveComposed(ctx, parent); err != nil {
		return nil, err
	}
	if err := d.snapshotInventory(ctx, parent); err != nil {
		return nil, err
	}
	if err := d.pinImage(ctx, parent); err != nil {
		return nil, err
	}
	d.resolveQueue(ctx, parent)
	if err := d.allowResolvedQueue(parent); err != nil {
		return nil, err
	}
	if err := d.pipelineDenied(ctx, parent, steps); err != nil {
		return nil, err
	}
	if err := d.refuseAgentWorkflowApply(ctx, parent, steps); err != nil {
		return nil, err
	}
	// Consulted even when the parent arrives held, so the rule governing it binds its approval.
	gate, perr := d.pipelineRequiresApproval(ctx, parent, steps)
	if perr != nil {
		return nil, perr
	}
	// Bound while it is held, like every other submit path, and so is a workflow with an approval
	// step, which nothing holds at its start. Each step copies the parent's pin, so without it an
	// approved pipeline ran whatever the branch held when its steps started, which is code the
	// approver never read, and a workflow naming a playbook by path is refused here.
	if err := d.bindHeldRun(parent, gate); err != nil {
		return nil, err
	}
	created, dup, err := d.idempotentSave(ctx, parent)
	if err != nil {
		return nil, err
	}
	if dup {
		// A concurrent submission won the key; return its parent and start no steps here.
		return created, nil
	}
	if parent.Status == run.StatusPendingApproval {
		// Held for an approver. Approve starts it, since no claim loop picks up a pipeline parent.
		d.notifyHeld(parent)
		return parent, nil
	}

	d.wg.Add(1)
	go d.runPipeline(parent.Clone())

	return parent, nil
}

// runPipeline executes pipeline steps, in order or as a dependency graph, and finalizes the
// parent. The parent registers its own cancel so stopping the parent stops the running steps and
// halts everything that has not started.
func (d *Dispatcher) runPipeline(parent *run.Run) {
	defer d.wg.Done()
	if d.coordinatePipeline(parent, false) {
		d.afterPark(parent.ID)
	}
}

// coordinatePipeline walks a pipeline and settles its parent, reporting whether the walk instead
// parked the workflow at an approval step. A resumed workflow was already claimed by the resume and
// continues from its stored step records rather than from the top.
func (d *Dispatcher) coordinatePipeline(parent *run.Run, resumed bool) bool {
	leave := d.enterCoordinator(parent.ID)
	defer leave()

	pipeCtx, cancelPipe := context.WithCancelCause(d.ctx)
	d.register(parent.ID, cancelPipe)
	defer d.unregister(parent.ID)
	defer cancelPipe(nil)

	// A pipeline's steps do not exist yet, so there are no children to settle here.
	if !resumed {
		if !d.parentMayStart(parent, nil) {
			return false
		}
		d.startParentRow(parent)
	}
	// A resumed workflow was claimed by the resume rather than started through the fence, so it is
	// held to its seal here, before anything is restored from its step records. A refused workflow
	// takes its waiting steps out of the approval queue and fails with the reason.
	if resumed {
		if reason := d.bindingRefusal(pipeCtx, parent); reason != "" {
			d.withdrawSteps(parent.ID)
			d.finalize(parent, run.StatusFailed, nil, reason)
			d.publisher.CloseRun(parent.ID)
			return false
		}
	}

	watchCtx, stopWatch := context.WithCancel(pipeCtx)
	defer stopWatch()
	go d.watch(watchCtx, parent.ID)

	steps := parent.Steps
	var res stepsResult
	switch {
	case hasDependencies(steps) || run.HasApproval(steps):
		// A sequence holding an approval step is walked as the chain it is, because only the graph
		// walk can stop at a step, park, and later continue from what the store says happened.
		w := d.newDAGWalk(parent.Clone(), run.GraphSteps(steps))
		if resumed {
			children, err := d.store.Steps(pipeCtx, parent.ID)
			if err != nil {
				d.log.Error("dispatch: read a resumed workflow's steps: "+err.Error(),
					zap.String("run_id", parent.ID))
				d.finalize(parent, run.StatusFailed, nil,
					"could not read the steps to resume from: "+err.Error())
				d.publisher.CloseRun(parent.ID)
				return false
			}
			w.restore(pipeCtx, children)
		}
		res = w.run(pipeCtx)
	default:
		res = d.runStepsLinear(pipeCtx, parent.Clone(), steps)
	}

	if res.parked {
		// The lease watch stops first: once parked the parent is no longer running, and a heartbeat
		// against it would read as a lost lease and cancel what has just been handed over.
		stopWatch()
		if d.parkHook != nil {
			d.parkHook(parent.ID)
		}
		if d.park(parent) {
			return true
		}
		res.parked = false
		res.canceled = true
	}
	status, reason, code := d.pipelineOutcome(res)
	d.finalize(parent, status, code, reason)
	d.publisher.CloseRun(parent.ID)
	return false
}

// pipelineOutcome maps how a pipeline's steps ended onto the parent's terminal record.
//
// The interrupted case is the whole reason this is a function rather than an inline switch: a
// step's own executor dying leaves the coordinator healthy, so stoppedStatus, which reads the
// coordinator's context, would call the crash a cancel and lose the interrupted state a rerun
// resumes from. An interrupt is finalized as one on the step's word, not the coordinator's.
func (d *Dispatcher) pipelineOutcome(res stepsResult) (run.Status, string, *int) {
	switch {
	case res.interrupted:
		return run.StatusInterrupted, errShuttingDown.Error(), nil
	case res.canceled:
		return d.stoppedStatus(), d.stoppedReason(), nil
	case res.failed:
		code := 1
		return run.StatusFailed, res.reason, &code
	default:
		code := 0
		return run.StatusSucceeded, "", &code
	}
}

// stepsResult is how a pipeline's steps ended: failed, canceled by the coordinator, or interrupted
// because a step's own executor died. Interrupted is distinct from canceled on purpose. A cancel is
// somebody withdrawing the work; an interrupt is a crash, and only an interrupt is the state a
// rerun resumes from. Collapsing the two recorded a crashed pipeline as canceled and dropped that
// recovery signal.
type stepsResult struct {
	// failed is set when a step failed and its failure was not continued past.
	failed bool
	// canceled is set when the coordinator's own context ended the run.
	canceled bool
	// interrupted is set when a step ended interrupted, meaning its executor died under it.
	interrupted bool
	// parked is set when nothing is left to do but wait for a person at an approval step, so the
	// coordinator hands the workflow to the store instead of settling it.
	parked bool
	// reason explains a failure the steps' own records do not, such as an approval refused because
	// the workflow changed after it was given.
	reason string
}

// runStepsLinear executes the steps one after another, stopping at a failure unless the failing
// step continues on failure. It returns whether any step failed and whether execution was
// canceled. A sequence holds no approval step, so every step is released by the workflow's own
// decision alone, read once here.
func (d *Dispatcher) runStepsLinear(ctx context.Context, parent *run.Run, steps []run.PipelineStep) stepsResult {
	var res stepsResult
	roots, err := d.workflowRoots(ctx, parent)
	if err != nil {
		d.log.Error("dispatch: "+err.Error(), zap.String("run_id", parent.ID))
		res.failed, res.reason = true, RefusalText(err)
		return res
	}
	vars := baseStepVars(parent)
	from := map[string]string{}
	for i, step := range steps {
		if ctx.Err() != nil {
			res.canceled = true
			return res
		}
		if reason := d.stepRefusal(ctx, step, parent, vars, from); reason != "" {
			res.failed, res.reason = true, reason
			return res
		}

		status, outputs, reason := d.runStepAttempts(ctx, parent, step, i, cloneVars(vars), roots)
		if reason != "" {
			// A step whose release was refused never ran, so continuing past it is not a choice the
			// author's continue on failure made.
			res.failed, res.reason = true, reason
			return res
		}
		// A step whose executor died is an interrupt, and one the coordinator stopped is a cancel.
		// The two look alike here and are not: only the interrupt is the state a rerun resumes
		// from, so the parent has to be told which happened rather than folding both into stopped.
		switch status {
		case run.StatusInterrupted:
			res.interrupted = true
			return res
		case run.StatusCanceled:
			res.canceled = true
			return res
		}
		if status != run.StatusSucceeded {
			res.failed = true
			if !step.ContinueOnFailure {
				return res
			}
			continue
		}
		layerOutputs(vars, from, step.Name, outputs)
	}
	return res
}

// cloneVars copies a variable map, returning nil for an empty one so runs without inputs stay
// clean.
func cloneVars(vars map[string]any) map[string]any {
	if len(vars) == 0 {
		return nil
	}
	return maps.Clone(vars)
}

// baseStepVars is the variable map a step starts from before any dependency outputs are layered on.
//
// It is the pipeline parent's own extra vars, so a workflow's survey answers and extra vars reach its
// steps. A saved workflow template applies its survey answers to the pipeline parent, and without
// this seed those answers reached no step and were silently dropped. A fresh map is returned each
// call so a step mutating its inputs cannot reach the parent or another step. Dependency outputs are
// copied on top of this, and outputRefusal judges every published key before a step takes it: a key
// that names a parent var stops the workflow, so a published value never replaces an approved one.
func baseStepVars(parent *run.Run) map[string]any {
	vars := make(map[string]any, len(parent.ExtraVars))
	maps.Copy(vars, parent.ExtraVars)
	return vars
}

// stepRun builds the run a pipeline step executes as. The approval gate and the executor both go
// through this, so a policy is always evaluated against exactly what would run rather than against a
// separately assembled approximation that could drift from it.
func stepRun(parent *run.Run, step run.PipelineStep, idx, attempt int, vars map[string]any) *run.Run {
	inventory := step.Inventory
	if inventory == "" {
		inventory = parent.Inventory
	}
	i := idx
	child := &run.Run{
		ID: run.NewID(), Playbook: step.Playbook, Inventory: inventory,
		Tool: step.Tool, Command: step.Command,
		Status: run.StatusPending, CreatedAt: time.Now(),
		ParentID: &parent.ID, StepIndex: &i, StepName: step.Name, Attempt: attempt,
		ExtraVars: vars,
		// A step is part of the pipeline its parent was authorized by, not a new request, and it
		// may be built after that request returned, so the parent's receipt is the truthful one.
		AuditReceipt: parent.AuditReceipt,
	}
	// A step names its own tool, command, playbook, and inventory, so those are not inherited. How
	// the run is executed still comes from the pipeline: the environment it runs in, the credentials
	// it may use, the project it reads from, the queue it lands on, and how long it may take.
	//
	// Which side of that line each field falls on is stated once, in the table the guard test beside
	// this reads, and the guard fails the build for a field of run.Run that is on neither side. It was
	// a hand-kept list under a comment before, so every field added to a run since defaulted to not
	// carrying, silently: Tags and SkipTags were dropped, which ran the plays an operator had excluded,
	// and the policy gate graded each step off this same value and so decided on a run whose scope did
	// not match the one that would execute.
	child.CredentialIDs = parent.CredentialIDs
	// A workflow's secret survey answers reach its steps the way its plain answers do, still sealed.
	// Each step opens them only inside its own execution, held to the digests the workflow was
	// approved with.
	child.SealedNames = parent.SealedNames
	child.SealedVars = parent.SealedVars
	child.SealedDigests = parent.SealedDigests
	child.ProjectID = parent.ProjectID
	child.InventoryID = parent.InventoryID
	// A step that targets the pipeline's composed inventory is held to the hosts it resolved to
	// when the pipeline launched, the same set the approver was shown.
	child.InventoryResolution = parent.InventoryResolution.Clone()
	// A step that targets the pipeline's plain stored inventory executes the snapshot the pipeline
	// was submitted with, for the same reason.
	child.InventorySnapshot = parent.InventorySnapshot.Clone()
	child.InventorySealed = parent.InventorySealed
	child.Queue = parent.Queue
	child.Timeout = parent.Timeout
	child.Image = parent.Image
	child.PullCredentialID = parent.PullCredentialID
	child.Labels = parent.Labels
	child.Actor = parent.Actor
	child.ActorType = parent.ActorType
	// The account behind the credential, beside the credential's name. A person's token and their
	// browser session record different names, so anything asking who caused a step to run gets a
	// half-answer from the name alone.
	child.ActorUserID = parent.ActorUserID
	// And by name, which a policy's account criterion matches: a step of an agent's workflow is
	// covered by the exemption written for that agent's account and by no other.
	child.Account = parent.Account
	// What Ansible was told to run and how much of it. These are the fields that decide which plays
	// and tasks execute, so dropping them does not narrow a step, it widens it: a pipeline submitted
	// with --skip-tags destructive ran every step with nothing skipped.
	child.Tags = parent.Tags
	child.SkipTags = parent.SkipTags
	child.Verbosity = parent.Verbosity
	child.Forks = parent.Forks
	child.DiffMode = parent.DiffMode
	// A pipeline that asked for the fact cache asked for it on every Ansible step it runs.
	child.UseFactCache = parent.UseFactCache
	child.FactCacheTimeout = parent.FactCacheTimeout
	// A step's paths are the workflow's, saved by whoever saved the workflow, so the fact that an
	// admin in person named them is the workflow's too.
	child.PathsByAdmin = parent.PathsByAdmin
	// The rules that were in force when the pipeline was submitted. Recorded on every run precisely so
	// that "no rule applied" and "there were no rules" do not leave the same trace, which they did for
	// every step of every pipeline.
	child.PolicySet = parent.PolicySet
	// A commit the pipeline is held to is a commit every step is held to. The executor refuses a run
	// whose sync produced anything else, and a pinned pipeline whose steps were unpinned would run
	// approved-at-a-revision work against whatever the branch holds now.
	child.PinnedCommit = parent.PinnedCommit
	child.PinnedByGate = parent.PinnedByGate
	// A step runs as part of the template its pipeline was launched from, so the identity token a
	// step mints names that template the same as the pipeline's would.
	child.TemplateID = parent.TemplateID
	// The ref travels with the pin, since a pin to a commit no branch holds can only be met by
	// fetching the ref that holds it.
	child.GitRef = parent.GitRef
	// A step is scoped to the pipeline's tenant. A step may name no stored object, so without the
	// parent's org it would be an objectless run readable across every tenant.
	child.OrgID = parent.OrgID
	// A launch-time host limit constrains every step, matching how a workflow limit applies to each
	// job. A step names its own inventory but never its own host limit, so the parent's is the only
	// one, and dropping it would run a limited launch against the whole fleet.
	child.Limit = parent.Limit
	// A dry-run pipeline is dry all the way down. A step cannot opt out of a parent that was
	// submitted to make no changes: check mode is a promise about the whole run, and a step running
	// for real underneath it would break that promise silently.
	child.DryRun = step.DryRun || parent.DryRun
	// The gate recorded on the pipeline what its scan of each step read, named by its step, so the
	// step run carries its own share of that record.
	child.DryRunScans = parent.StepDryRunScans(step.Name)
	// What a policy noted about the step is recorded the same way, so the step run carries its own
	// notes and not its siblings'.
	prefix := run.StepPrefix(step.Name)
	for _, note := range parent.PolicyNotes {
		if rest, ok := strings.CutPrefix(note, prefix); ok {
			child.PolicyNotes = append(child.PolicyNotes, rest)
		}
	}
	// Notifications stay on the parent. The pipeline is the thing that finished, and copying its
	// targets onto every step would page once per step instead of once per run.
	return child
}

// runStepAttempts executes one pipeline step, re-running it until it succeeds or its retry budget
// is spent. Every attempt is its own child run with an attempt number, so each try keeps a full
// matrix, events, and history. The step receives vars as its extra vars, and on success the
// values it published with set_stats come back for its dependents.
//
// roots are the chain entries that released the step, in the order the walk names them, empty for
// a step nothing decided on. An attempt with roots is released on the chain before its record is
// stored. The reason is empty unless an attempt was refused, before anything of it was stored or
// once it succeeded because its stored result no longer held to its seal, and then it says why, for
// the workflow to fail with.
func (d *Dispatcher) runStepAttempts(ctx context.Context, parent *run.Run, step run.PipelineStep,
	idx int, vars map[string]any, roots []binding.Root) (run.Status, map[string]any, string) {
	status := run.StatusFailed
	for attempt := 0; attempt <= step.Retries; attempt++ {
		if ctx.Err() != nil {
			return run.StatusCanceled, nil, ""
		}
		child, ended, reason := d.startAttempt(ctx, parent, step, idx, attempt, vars, roots)
		if child == nil {
			return ended, nil, reason
		}
		d.wake()
		status = d.waitChildren(ctx, []string{child.ID})[0]
		if status == run.StatusSucceeded {
			outputs, reason := d.stepOutputs(child)
			return status, outputs, reason
		}
		if status == run.StatusCanceled {
			return status, nil, ""
		}
	}
	return status, nil, ""
}

// startAttempt stores one attempt of a workflow step for a claim loop to execute and returns its
// record. A second launcher of an attempt already released returns the record the first one stored.
// When nothing was stored for the attempt it returns no record, the status the attempt ends as, and
// for an attempt refused before anything of it was stored, the reason.
func (d *Dispatcher) startAttempt(ctx context.Context, parent *run.Run, step run.PipelineStep, idx,
	attempt int, vars map[string]any, roots []binding.Root) (*run.Run, run.Status, string) {
	child := stepRun(parent, step, idx, attempt, vars)
	child.CreatedAt = d.now()
	child, adopted, reason := d.releaseAttempt(ctx, parent, child, roots)
	switch {
	case reason != "":
		return nil, run.StatusFailed, reason
	case child == nil:
		return nil, run.StatusCanceled, ""
	case adopted:
		return child, "", ""
	}
	if err := d.store.Save(context.Background(), child); err != nil {
		d.log.Error("dispatch: save pipeline step: "+err.Error(), zap.String("run_id", parent.ID))
		return nil, run.StatusFailed, ""
	}
	return child, "", ""
}

// adoptPolls bounds how many times a launcher that lost the release of an attempt reads the
// workflow's steps for the record the winner released, one poll interval apart. The winner appends
// before it saves, so the record can lag the entry; a winner that died between the two never saves
// it, and the attempt then fails rather than waiting forever.
const adoptPolls = 10

// releaseAttempt readies one attempt of a workflow step to be stored on a dispatcher with a binding
// key: the record is cleaned the way a store's save cleans it and sealed to its workflow and to the
// entries that released it. An attempt with roots is first released on the chain under the id
// audit.ReleaseID fixes, with each root named by the content digest its entry committed, so its
// seal can name that entry, and a second launcher of the same attempt gets the record the first one
// released, with adopted set, to wait on rather than store. A reason means the attempt must not run
// and nothing of it was stored. A nil record with no reason means the walk stopped while waiting on
// another launcher's record.
func (d *Dispatcher) releaseAttempt(ctx context.Context, parent, child *run.Run,
	roots []binding.Root) (*run.Run, bool, string) {
	if d.binder == nil {
		return child, false, ""
	}
	child.Sanitize()
	released := releaseRootsOf(roots)
	seal := slices.Clone(roots)
	var entry *audit.Entry
	var err error
	if len(roots) > 0 {
		by := outcome.Decider{Name: requestDecider, Type: "system", OnBehalfOf: parent.Actor}
		entry, err = outcome.ReleaseEntry(child, released, by, d.now)
		if entry != nil {
			seal = append(seal, binding.PreparedRootOf(entry))
		}
	}
	if err == nil {
		err = d.sealNew(child, func() (binding.Record, error) {
			return binding.StepRecord(parent, child, seal)
		})
	}
	if err != nil {
		d.log.Error("dispatch: seal pipeline step: "+err.Error(), zap.String("run_id", parent.ID))
		return nil, false, fmt.Sprintf("step %q was not started: its record could not be sealed",
			child.StepName)
	}
	if entry == nil {
		return child, false, ""
	}
	return d.release(ctx, parent, child, released, entry)
}

// release appends the RELEASE entry for an attempt and returns the record the attempt executes as.
// An append the chain refuses as a duplicate is read back: an entry that commits to child is an
// earlier try of this append whose answer was lost, and child stands. Any other entry is another
// launcher's release of the same attempt, and its record is adopted. The append and the reads are
// not ended by the walk's cancellation, so a shutdown landing between them never strands an attempt
// released and unrecorded.
func (d *Dispatcher) release(ctx context.Context, parent, child *run.Run,
	roots []outcome.ReleaseRoot, entry *audit.Entry) (*run.Run, bool, string) {
	unrecorded := fmt.Sprintf("step %q was not started: its release could not be recorded on the "+
		"chain", child.StepName)
	rec := context.WithoutCancel(ctx)
	dup := false
	err := withRetries(func() error {
		aerr := d.audits.Append(rec, entry)
		if errors.Is(aerr, audit.ErrDuplicateID) {
			dup = true
			return nil
		}
		return aerr
	})
	if err != nil {
		d.log.Error("dispatch: release pipeline step: "+err.Error(), zap.String("run_id", parent.ID))
		return nil, false, unrecorded
	}
	if !dup {
		return child, false, ""
	}
	var held *audit.Entry
	err = withRetries(func() error {
		var rerr error
		held, rerr = d.chainEntry(rec, entry.ID)
		return rerr
	})
	if err != nil || held == nil {
		d.log.Error("dispatch: read the release of a pipeline step", zap.String("run_id", parent.ID),
			zap.String("entry_id", entry.ID), zap.Error(err))
		return nil, false, unrecorded
	}
	if releases(held, child, roots) {
		return child, false, ""
	}
	return d.adoptRelease(ctx, parent, child, roots, held)
}

// adoptRelease finds the record another launcher released for child's attempt: the step of the
// workflow at the same index and attempt whose release body reproduces the entry's digest. It is a
// record found from a chain entry by the key the entry fixes, never by trusting a row's word. The
// record can lag the entry, so the steps are read again, adoptPolls times at most.
func (d *Dispatcher) adoptRelease(ctx context.Context, parent, child *run.Run,
	roots []outcome.ReleaseRoot, held *audit.Entry) (*run.Run, bool, string) {
	read := context.WithoutCancel(ctx)
	for range adoptPolls {
		steps, err := d.store.Steps(read, parent.ID)
		if err != nil {
			d.log.Warn("dispatch: read steps to adopt a release: "+err.Error(),
				zap.String("run_id", parent.ID))
		}
		for _, s := range steps {
			if s.StepIndex != nil && *s.StepIndex == *child.StepIndex && s.Attempt == child.Attempt &&
				s.Kind != run.KindApproval && releases(held, s, roots) {
				return s, true, ""
			}
		}
		select {
		case <-time.After(childPollInterval):
		case <-ctx.Done():
			return nil, false, ""
		}
	}
	return nil, false, fmt.Sprintf("step %q was not started: attempt %d was released by another "+
		"coordinator, and the record it released never appeared", child.StepName, child.Attempt)
}

// releases reports whether e is the RELEASE entry of step s under the decisions roots names: a
// RELEASE at s's path whose committed body is the one s rebuilds to.
func releases(e *audit.Entry, s *run.Run, roots []outcome.ReleaseRoot) bool {
	if e.Method != audit.MethodRelease || s.ParentID == nil ||
		e.Path != audit.ReleasePath(*s.ParentID, s.ID) {
		return false
	}
	body, err := outcome.ReleaseBody(s, roots)
	return err == nil && audit.VerifyContentDigest(e.ContentDigest, e.Nonce, body)
}

// workflowRoots returns the root naming the decision that won a workflow, read from the chain by
// the id the workflow records, or none for a workflow nobody decided on or a dispatcher with no
// binding key. The entry must record an approval of this workflow. The read is not ended by the
// walk's cancellation, so a shutdown is never recorded as a decision that could not be read.
func (d *Dispatcher) workflowRoots(ctx context.Context, parent *run.Run) ([]binding.Root, error) {
	if d.binder == nil || parent.DecisionID == "" {
		return nil, nil
	}
	subject := "workflow run " + parent.ID
	read := context.WithoutCancel(ctx)
	var e *audit.Entry
	err := withRetries(func() error {
		var rerr error
		e, rerr = d.chainEntry(read, parent.DecisionID)
		return rerr
	})
	switch {
	case err != nil:
		return nil, fmt.Errorf("%w: %s: read chain entry %s: %w", binding.ErrUnverified, subject,
			parent.DecisionID, err)
	case e == nil:
		return nil, fmt.Errorf("%w: %s: chain entry %s it names is not on the chain", binding.ErrDrift,
			subject, parent.DecisionID)
	case e.Method != audit.MethodDecision ||
		e.Path != "/runs/"+parent.ID+"/decision/"+outcome.StepApproved:
		return nil, fmt.Errorf("%w: %s: chain entry %s is not the decision it names", binding.ErrDrift,
			subject, parent.DecisionID)
	}
	return []binding.Root{binding.RootOf(e)}, nil
}

// StepReleaseRoots returns the rule naming the chain entries a workflow step derives from, in the
// order its seal names them, reading the workflow's steps from runs: the decisions
// outcome.ReleaseRoots reads from the stored rows, then the RELEASE entry their launch appended
// under the id audit.ReleaseID fixes. A step nothing decided on derives from nothing. Every
// verifier that checks a step sets its StepRoots from this rule, so each one rebuilds the ids the
// seal named.
func StepReleaseRoots(runs run.Store) binding.RootsFunc {
	return func(ctx context.Context, parent, child *run.Run) ([]string, error) {
		if child.StepIndex == nil {
			return nil, nil
		}
		steps, err := runs.Steps(ctx, parent.ID)
		if err != nil {
			return nil, err
		}
		ids := outcome.ReleaseRoots(parent, child, steps)
		if len(ids) == 0 {
			return nil, nil
		}
		return append(ids, audit.ReleaseID(ids, parent.ID, *child.StepIndex, child.Attempt)), nil
	}
}

// stepOutputs returns what a step that finished succeeded published with set_stats, read from the
// step's own run record, and why the walk must not take the step's result, empty when it may.
//
// The values are folded and recorded by whichever process executed the step, before the step went
// terminal, so the coordinator reads the answer rather than recomputing it from events. Recomputing
// it here re-read the step's events through the coordinator's store, and a step executed across the
// relay leaves its events on the control node while the executor's store cannot read them back at
// all, so every relay-executed step silently published nothing to its dependents.
//
// On a dispatcher with a binding key the record is held to the result seal written with its terminal
// status before anything of it is returned: a step whose stored status or outputs a writer changed
// after it finished is refused, and so is one whose record cannot be read, since its success is then
// unverified. Without a key the read is best effort, and a failed read means no outputs flow
// downstream.
func (d *Dispatcher) stepOutputs(child *run.Run) (map[string]any, string) {
	fresh, err := d.storeGetWithRetries(context.Background(), child.ID)
	if err != nil {
		d.log.Error("dispatch: read run for outputs: "+err.Error(), zap.String("run_id", child.ID))
		if d.binder == nil {
			return nil, ""
		}
		return nil, RefusalText(fmt.Errorf("%w: run %s: read its record: %w", binding.ErrUnverified,
			child.ID, err))
	}
	if d.binder != nil && fresh.Status != run.StatusSucceeded {
		// The walk saw this step succeed, and a terminal record is never moved by this process, so a
		// record that now reads otherwise was changed by whoever wrote it.
		err := fmt.Errorf("%w: run %s: its status changed after it finished, from %s to %s",
			binding.ErrDrift, fresh.ID, run.StatusSucceeded, fresh.Status)
		d.log.Error("dispatch: "+err.Error(), zap.String("run_id", fresh.ID))
		return nil, err.Error()
	}
	if reason := d.resultRefusal(context.Background(), fresh); reason != "" {
		return nil, reason
	}
	if len(fresh.Outputs) == 0 {
		return nil, ""
	}
	return fresh.Outputs, ""
}

// DefaultMaxShards caps how many groups a split fans out into when an operator sets no override, so
// one submission cannot spawn thousands of child runs and overwhelm the coordinator's per-child
// polling and the single store writer. The --max-shards flag raises or lowers it; a split is always
// bounded below by the host count regardless.
const DefaultMaxShards = 512

// partition splits hosts into at most shards groups balanced by expected cost. Each host weighs
// its average duration from costs; a host without history weighs the average of the known costs,
// or one when nothing is known, which degrades to balancing by host count. Hosts are placed
// heaviest first into the group with the least total weight, breaking ties by fewer hosts and then
// lower group index so the result is deterministic.
func partition(hosts []string, shards int, costs map[string]float64) [][]string {
	n := min(shards, len(hosts))
	weights := hostWeights(hosts, costs)

	order := make([]string, len(hosts))
	copy(order, hosts)
	sort.SliceStable(order, func(i, j int) bool {
		if weights[order[i]] != weights[order[j]] {
			return weights[order[i]] > weights[order[j]]
		}
		return order[i] < order[j]
	})

	groups := make([][]string, n)
	totals := make([]float64, n)
	for _, host := range order {
		lightest := 0
		for i := 1; i < n; i++ {
			switch {
			case totals[i] < totals[lightest]:
				lightest = i
			case totals[i] == totals[lightest] && len(groups[i]) < len(groups[lightest]):
				lightest = i
			}
		}
		groups[lightest] = append(groups[lightest], host)
		totals[lightest] += weights[host]
	}
	return groups
}

// hostWeights maps each host to its expected cost. Hosts missing from costs get the average known
// cost so they neither dominate nor vanish, and a flat one when no host has a usable cost.
func hostWeights(hosts []string, costs map[string]float64) map[string]float64 {
	known := 0.0
	knownCount := 0
	for _, host := range hosts {
		if c, ok := costs[host]; ok && c > 0 {
			known += c
			knownCount++
		}
	}
	fallback := 1.0
	if knownCount > 0 {
		fallback = known / float64(knownCount)
	}

	out := make(map[string]float64, len(hosts))
	for _, host := range hosts {
		if c, ok := costs[host]; ok && c > 0 {
			out[host] = c
			continue
		}
		out[host] = fallback
	}
	return out
}

// releaseRootsOf names each decision root the way a release body does, by entry id and the content
// digest that entry committed.
func releaseRootsOf(roots []binding.Root) []outcome.ReleaseRoot {
	released := make([]outcome.ReleaseRoot, len(roots))
	for i, root := range roots {
		released[i] = outcome.ReleaseRoot{ID: root.EntryID, ContentDigest: root.ContentDigest}
	}
	return released
}
