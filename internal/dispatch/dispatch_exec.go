package dispatch

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/kordloom/switchtender/internal/audit"
	"github.com/kordloom/switchtender/internal/binding"
	"github.com/kordloom/switchtender/internal/event"
	"github.com/kordloom/switchtender/internal/outcome"
	"github.com/kordloom/switchtender/internal/roundhouse"
	"github.com/kordloom/switchtender/internal/run"
	"github.com/kordloom/switchtender/internal/runfiles"
	"github.com/kordloom/switchtender/internal/util"
)

// Close stops accepting new work, cancels in-flight runs, and waits for workers to drain. The
// cancellation carries its cause, so a run stopped by the shutdown is recorded as interrupted, which is
// what happened, rather than as the cancel a person asks for.
func (d *Dispatcher) Close() {
	d.cancel(errShuttingDown)
	d.wg.Wait()
	d.flushOutbox()
	d.notifyWG.Wait()
}

// executeLeased runs a claimed run on the worker slot the claim loop already holds.
func (d *Dispatcher) executeLeased(base context.Context, r *run.Run) run.Status {
	// Whatever the control node delivered with this claim is wiped when the execution ends, however
	// it ends. Deferred first, so it runs last, after every other step of the run has let go.
	defer d.discardDelivery(r.ID)
	// The lease was stamped when the claim was won, and a claim across the relay spends part of its
	// lifetime opening and sealing the run's secrets before the answer arrives. It is renewed now,
	// before anything else, so the fenced start has a whole lifetime to land in and a slow secret
	// source does not leave a healthy claim for the janitor to take back. The answer is not acted
	// on here: the fenced start decides whether this claim still holds the run.
	_ = d.store.Heartbeat(base, r.ID, d.owner)
	runCtx, cancel := context.WithCancelCause(base)
	d.register(r.ID, cancel)
	defer d.unregister(r.ID)
	defer cancel(nil)

	// A run timeout stops a hung tool from holding this worker slot forever. The cause lets the
	// outcome tell a timeout apart from a user cancel. A per-run timeout overrides the dispatcher
	// default, and either bound stays off when zero.
	timeout := d.runTimeout
	if r.Timeout > 0 {
		timeout = time.Duration(r.Timeout) * time.Second
	}
	if timeout > 0 {
		var stop context.CancelFunc
		runCtx, stop = context.WithTimeoutCause(runCtx, timeout, errRunTimeout)
		defer stop()
	}

	return d.execute(runCtx, r)
}

// execute runs r and returns its terminal status. A terraform or opentofu apply that a plan-content
// policy scopes, or that an approval rule would hold, is planned first and its apply proposed for
// approval; every other run executes in a single phase, unchanged. The run carries this process's
// lease while it executes: a watcher renews it and honors cancel requests written to the store by
// any process.
func (d *Dispatcher) execute(ctx context.Context, r *run.Run) run.Status {
	// Before anything reads the row, the row is held to the seal this process made over it and to
	// the chain entry the seal names. The checks below compare the row with stamps on the same
	// row, which a writer who rewrites both passes; the seal is keyed, so that writer cannot.
	if reason := d.bindingRefusal(ctx, r); reason != "" {
		d.finalize(r, run.StatusFailed, nil, reason)
		d.publisher.CloseRun(r.ID)
		return run.StatusFailed
	}
	// An approved run executes exactly the spec that was approved. The digest was committed to the
	// chain when the decision was made and stamped on the run; a mismatch here means the row
	// changed underneath the decision, so the run fails with that stated rather than executing
	// something nobody approved. The chain catches the same tampering at verify time; this refuses
	// to perform it in the first place.
	//
	// The binding is what this is judged on. It covers the spec as written, while the digest beside
	// it covers the redacted spec, and redaction is lossy: a masked secret reads the same whatever
	// it held, and one that opens a YAML entry or sits inside a quoted string is masked to the end
	// of that line or string, so a spec could be rewritten inside what the mask took and still
	// reduce to the same digest. Checking the digest as well costs nothing and still catches a run
	// stamped before the binding existed.
	if r.ApprovedSpecBinding != "" {
		got, serr := outcome.SpecBinding(r)
		if serr != nil {
			d.finalize(r, run.StatusFailed, nil, "could not recompute the approved spec: "+serr.Error())
			d.publisher.CloseRun(r.ID)
			return run.StatusFailed
		}
		if got != r.ApprovedSpecBinding {
			d.finalize(r, run.StatusFailed, nil,
				"refused: the spec changed after it was approved, so this is not the change the approver released")
			d.publisher.CloseRun(r.ID)
			return run.StatusFailed
		}
	}
	if r.ApprovedSpecDigest != "" {
		got, serr := outcome.SpecDigest(r)
		if serr != nil {
			d.finalize(r, run.StatusFailed, nil, "could not recompute the approved spec: "+serr.Error())
			d.publisher.CloseRun(r.ID)
			return run.StatusFailed
		}
		if got != r.ApprovedSpecDigest {
			d.finalize(r, run.StatusFailed, nil,
				"refused: the spec changed after it was approved, so this is not the change the approver released")
			d.publisher.CloseRun(r.ID)
			return run.StatusFailed
		}
	}
	policies, perr := d.planGatePolicies(ctx, r)
	if perr != nil {
		// The plan-content gate could not be evaluated, so applying now would apply past a gate
		// nobody checked. The run fails with the reason instead.
		d.finalize(r, run.StatusFailed, nil, perr.Error())
		// Every other terminal path closes the stream, so a UI tailing this run sees it end.
		d.publisher.CloseRun(r.ID)
		return run.StatusFailed
	}
	if policies != nil {
		return d.executePlanGate(ctx, r, policies)
	}
	return d.executeRun(ctx, r)
}

// bindingRefusal checks r against the seal this process made over it and the chain entries the
// seal names, and returns why r must not run, empty when it may. Every row is checked on a
// dispatcher with a binding key, so a row stripped of its decision, its stamps, and its seal is
// refused as carrying no seal. A dispatcher with no binding key checks nothing.
//
// The check reads under a context the run's own cancellation does not end, so a shutdown landing
// during it is never recorded as a failure to verify. Its reads are bounded, and a shutdown still
// stops the run at its fenced start.
func (d *Dispatcher) bindingRefusal(ctx context.Context, r *run.Run) string {
	if d.binder == nil {
		return ""
	}
	err := d.binder.Executable(context.WithoutCancel(ctx), r)
	if err == nil {
		return ""
	}
	d.log.Error("dispatch: "+err.Error(), zap.String("run_id", r.ID))
	return RefusalText(err)
}

// resultRefusal holds a finished step to the result seal its terminal write carried and returns why
// its status and outputs must not enter a walk, empty when they may. A step that did not succeed
// feeds nothing forward and is not held to a seal, and neither is any step on a dispatcher with no
// binding key.
func (d *Dispatcher) resultRefusal(ctx context.Context, child *run.Run) string {
	if d.binder == nil {
		return ""
	}
	err := d.binder.Result(context.WithoutCancel(ctx), child)
	if err == nil {
		return ""
	}
	d.log.Error("dispatch: "+err.Error(), zap.String("run_id", child.ID))
	return RefusalText(err)
}

// CarriesSeal reports whether r carries a seal only a process holding a binding key makes: a spec
// seal, a result seal, or a decision claim holding a release seal or a claim seal. A binary with no
// binding key never writes one, so a row carrying one shows that keyed operation already began on
// its install. A claim that does not decode carries no seal this can read.
func CarriesSeal(r *run.Run) bool {
	if r.SpecSeal != "" || r.ResultSeal != "" {
		return true
	}
	if r.DecisionClaim == "" {
		return false
	}
	var c decisionClaim
	if err := json.Unmarshal([]byte(r.DecisionClaim), &c); err != nil {
		return false
	}
	return c.Seal != "" || c.ClaimSeal != ""
}

// RefusalText returns the reason a run or a workflow records for a binding check that failed. A
// drift is stated in its own words, which start "refused". A check that could not read what it
// depends on is stated as "could not verify" with the row and the read, without the store's own
// error: that text can carry words such as "connection refused", which on a run would read as
// tampering. The store's error goes to the log, where the caller writes the whole error. The
// dispatcher and the relay control node both record a refusal in these words.
func RefusalText(err error) string {
	if !errors.Is(err, binding.ErrUnverified) {
		return err.Error()
	}
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		if errs := joined.Unwrap(); len(errs) == 2 && errs[0] == binding.ErrUnverified {
			if text, ok := strings.CutSuffix(err.Error(), ": "+errs[1].Error()); ok {
				return text
			}
		}
	}
	return binding.ErrUnverified.Error() + ": a read the check depends on failed"
}

// chainEntry reads one chain entry by id from the dispatcher's chain, as chainEntryOf does.
func (d *Dispatcher) chainEntry(ctx context.Context, id string) (*audit.Entry, error) {
	return chainEntryOf(d.audits)(ctx, id)
}

// chainEntryOf returns a reader of one entry of audits by id. It answers a nil entry and no error
// when the chain holds none, which is how the binding verifier tells an entry that is gone from a
// read that failed.
func chainEntryOf(audits audit.Store) binding.EntryFunc {
	return func(ctx context.Context, id string) (*audit.Entry, error) {
		e, err := audits.Entry(ctx, id)
		if errors.Is(err, audit.ErrEntryNotFound) {
			return nil, nil
		}
		return e, err
	}
}

// executeRun runs r's spec once, streaming output to the store, and finalizes it from the runner
// outcome. It is the single-phase path taken by every run a plan-content policy does not gate.
func (d *Dispatcher) executeRun(ctx context.Context, r *run.Run) run.Status {
	// An apply carrying out a saved plan is watched for the tool refusing the plan as stale, so the
	// run says the proposal has to be made again rather than failing with only an exit code.
	var stale *staleWatch
	var tee io.Writer
	if isPlanTool(r.Tool) && !r.DryRun && r.PlanSHA256 != "" {
		stale = &staleWatch{}
		tee = stale
	}
	return d.streamSpec(ctx, r, r.DryRun, tee,
		func(res roundhouse.Result, runErr error, mask *masker, fold *run.SummaryFold, lost int64) run.Status {
			// A drift check's plan file and its rendering hold the plan's values in the clear, so they
			// are dropped here: the sealed copy kept for a reconcile is the only one left.
			defer clear(res.PlanFile)
			defer clear(res.PlanJSON)
			// Write the summaries and any drift while the run is still non-terminal. The store fences
			// auxiliary writes to a terminal run, so finalizing first would reject the run's own final
			// summaries; ordering the writes before finalize lets them land and drops only a
			// reclaimed-but-alive worker's late writes.
			d.summarize(r, fold, noHostFailure(r, res, runErr, fold))
			d.recordPlanCheck(r, res, runErr)
			d.keepDriftPlan(r, res, runErr, mask)
			if stale.refused(res, runErr) {
				noteLostOutput(r, lost)
				d.finalize(r, run.StatusFailed, &res.ExitCode, staleRefusal(r))
				return run.StatusFailed
			}
			return d.outcome(ctx, r, res, runErr, mask, fold, lost)
		})
}

// streamSpec runs one execution of r's spec, streaming combined output and structured events to the
// store, then calls finish with the runner outcome to finalize r while the run's temp files and lease
// watcher are still live. dryRun forces the tool's no-change mode regardless of r.DryRun, which the
// plan gate uses to plan before applying, and tee, when non-nil, also receives the combined output so
// the gate can inspect the plan. A setup failure finalizes r as failed, redacting the detail, and
// returns without calling finish. It always closes the run's output stream before returning, and
// returns finish's status on success or StatusFailed on a setup failure.
//
// finish also receives the summary fold the tailer filled from the run's events. The tailer has
// stopped by the time finish is called, so the fold is complete and safe to read. lost is how many
// bytes of output the store did not confirm it kept, and finish must not record a success over it.
func (d *Dispatcher) streamSpec(ctx context.Context, r *run.Run, dryRun bool, tee io.Writer,
	finish func(res roundhouse.Result, runErr error, mask *masker, fold *run.SummaryFold, lost int64) run.Status,
) run.Status {
	// The move from pending to running is the store's fenced transition, never a whole-row save.
	// A claimant that stalled past its lease wakes up holding a run the janitor requeued and
	// another worker may already be executing; the blind save it used to make wrote its own claim
	// over the live one and started a second tool against the same hosts. The fence matches only
	// a run still pending under this claim's own capability, so the woken worker learns it lost
	// and walks away without a write, without a tool, and without a finalize to stomp the real
	// owner's outcome, whether the run is running elsewhere, waiting requeued, or claimed again.
	// The lease time is stamped by the store's own clock inside the transition, for the same
	// reason heartbeats are.
	started := d.now()
	moved, terr := d.store.StartClaimed(ctx, r.ID, d.owner, r.ClaimSecret, started)
	if terr != nil || !moved {
		if terr != nil {
			d.log.Error("dispatch: transition to running: "+terr.Error(),
				zap.String("run_id", r.ID))
		} else {
			d.log.Warn("dispatch: run was no longer pending at start; abandoning without a write",
				zap.String("run_id", r.ID), zap.String("owner", d.owner))
		}
		if current, gerr := d.store.Get(ctx, r.ID); gerr == nil {
			return current.Status
		}
		return run.StatusPending
	}
	r.Status = run.StatusRunning
	r.StartedAt = &started
	r.ClaimedBy = d.owner
	d.notifyStarted(r)

	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	go d.watch(watchCtx, r.ID)

	// On a keyed install the attempt's start is fixed on the chain before anything runs, after the
	// lease watch is live so a slow chain cannot let the sweep take back a healthy start. A start
	// the chain already holds, or one it could not record, runs nothing.
	if refusal := d.startRefusal(ctx, r); refusal != "" {
		d.finalize(r, run.StatusFailed, nil, refusal)
		d.publisher.CloseRun(r.ID)
		return run.StatusFailed
	}

	eventsPath, cleanup, eventsErr := d.eventsFile(r.ID)
	defer cleanup()
	if eventsErr != nil {
		// Capture is off, so this run will finish with an empty matrix and no events however well
		// it goes. Record why on the run, rather than leaving a green run that shows nothing.
		r.Warning = "event capture unavailable, so this run records no events: " + eventsErr.Error()
		_ = d.save(r)
	}

	parent := ""
	if r.ParentID != nil {
		parent = *r.ParentID
	}
	stop := make(chan struct{})
	tailed := make(chan struct{})
	mask := &masker{}
	// The fold accumulates the run's summaries as its events go by, so finishing needs no second
	// read of them. Only the tail goroutine writes to it, and it has exited before finish reads it.
	// The fold is stamped with execution time, not creation time. A run can sit held or queued
	// long past its submission, and every summary this fold produces describes what execution
	// observed, which happened now.
	fold := run.NewSummaryFold(d.now())
	go func() {
		defer close(tailed)
		d.tailEvents(r.ID, parent, eventsPath, stop, mask, fold)
	}()

	// What the run stages under the run-files root is removed before its terminal record, on every
	// path below that writes one, and on the way out as well, which covers a panic.
	staged := &stagedFiles{}
	defer staged.removeAll()

	// fail finalizes r as failed and closes its output stream when a setup step cannot complete, so a
	// run that never reached the runner still records why and stops the tailer.
	fail := func(err error) run.Status {
		close(stop)
		<-tailed
		staged.removeAll()
		d.finalize(r, run.StatusFailed, nil, mask.redactString(err.Error()))
		d.publisher.CloseRun(r.ID)
		return run.StatusFailed
	}

	// A cancel requested between the claim and the running save is honored here, before any tool
	// starts. The store keeps the cancel flag sticky across saves, so this read observes it.
	//
	// A read that fails is not a run with no cancel on it. Treating an error as "carry on" started
	// the tool on the strength of a question nobody answered, which is the same fail-open shape
	// every other gate in this file was written to avoid.
	//
	// Refusing is not the same as failing it, though, and failing it was too blunt. This read sits
	// on the start path of every run on every executor, and a relay worker asking a control node
	// that is restarting gets a refused connection back in microseconds, so the whole retry budget
	// burns in well under a second. A rolling upgrade then terminally failed every run that
	// happened to start during it, and each one had to be found and replayed by hand.
	//
	// So the run is left alone instead: no tool starts, and the lease is simply not renewed. The
	// sweep that already exists for an executor that stopped without finishing takes it back and
	// marks it interrupted, which is retryable, and that is exactly what happened here.
	cur, cerr := d.storeGetWithRetries(ctx, r.ID)
	switch {
	case cerr != nil:
		d.log.Error("dispatch: could not check for a cancel before starting: "+cerr.Error(),
			zap.String("run_id", r.ID))
		// The run is left non-terminal for the sweep to reclaim and mark interrupted, then retry.
		// So the tailer is stopped but the run is not closed to viewers: CloseRun signals that a run
		// finished producing output, which would stop a co-located live viewer from watching a run
		// that is about to run again. Closing the socket without that end signal, the way the stream
		// handler's draining early-return does, lets the viewer reconnect and resume.
		close(stop)
		<-tailed
		return run.StatusRunning
	case cur.CancelRequested:
		close(stop)
		<-tailed
		d.finalize(r, run.StatusCanceled, nil, "")
		d.publisher.CloseRun(r.ID)
		return run.StatusCanceled
	}

	logs := &logSink{store: d.store, id: r.ID, log: d.log, publisher: d.publisher, mask: mask,
		health: &d.health, now: d.now}
	var sink io.Writer = logs
	if tee != nil {
		sink = io.MultiWriter(sink, tee)
	}
	spec := roundhouse.Spec{
		Playbook: r.Playbook, Inventory: r.Inventory, Tool: r.Tool, Command: r.Command,
		DryRun: dryRun, EventsPath: eventsPath, Limit: r.Limit, ExtraVars: r.ExtraVars,
		Tags: r.Tags, SkipTags: r.SkipTags, Verbosity: r.Verbosity, Forks: r.Forks,
		DiffMode: r.DiffMode, Image: r.Image, PathsByAdmin: r.PathsByAdmin,
	}
	// The run's secrets come from this executor's store, or on a relay worker from what the control
	// node sealed at claim. Whatever was opened is dropped on every return below.
	src := d.secretsFor(r)
	defer src.wipe()
	if r.Image != "" {
		pullCleanup, perr := d.resolvePullFrom(ctx, src, r, r.PullCredentialID, &spec)
		// Deferred here, beside the other execution credentials, so a minted login is live for the
		// pull and released once the run is over. It is deferred before the error is checked, so a
		// resolve that failed partway still hands back whatever it minted.
		defer pullCleanup()
		if err := perr; err != nil {
			return fail(err)
		}
	}
	invCleanup, invSecrets, invComposed, err := d.materializeInventory(ctx, src, r, &spec)
	if err != nil {
		return fail(err)
	}
	staged.add(invCleanup)
	// A gated apply's plan file is opened now, while src still holds what was delivered, and written
	// into the run's private directory once that exists. The bytes are dropped when the run ends.
	approvedPlan, err := d.openPlanForApply(ctx, src, r, dryRun)
	if err != nil {
		return fail(err)
	}
	defer clear(approvedPlan)
	// Secret survey answers are opened here, for this execution only, and reach the tool through
	// the spec's variables the way every other answer does. The run keeps only their sealed form.
	secretAnswers, err := src.answers(ctx, r)
	if err != nil {
		return fail(err)
	}
	spec.ExtraVars = varsWithSecrets(spec.ExtraVars, secretAnswers)
	spec.UntemplatedVars = secretNames(secretAnswers)
	// The run's own request can carry a secret the credential and inventory paths never see, so it is
	// registered here with them rather than only once credentials resolve: output written before that
	// point is masked too. Secret survey answers are masked unconditionally, whatever they are named.
	ownSecrets := append(runOwnSecrets(r.ExtraVars, r.Command), secretValues(secretAnswers)...)
	early := make([]string, 0, len(invSecrets)+len(ownSecrets))
	early = append(early, invSecrets...)
	early = append(early, ownSecrets...)
	mask.set(early)

	projectCleanup, err := d.resolveProject(ctx, r, &spec)
	defer projectCleanup()
	if err != nil {
		return fail(err)
	}
	// A stored inventory's secrets came back from materializeInventory. An inventory named by path,
	// on this host or inside the project checkout just resolved, holds the same kind of secret, so
	// it is read here, once its final path is known, and masked before anything else is written.
	var pathSecrets []string
	if r.InventoryID == "" {
		pathSecrets = pathInventorySecrets(spec.Inventory)
		if len(pathSecrets) > 0 {
			early = append(early, pathSecrets...)
			mask.set(early)
		}
	}
	d.applyDefaultImage(&spec)
	// An approved run executes in the image it was approved with or not at all. This executor's own
	// default image applies to a run that pinned none when it was submitted, which is the executor's
	// environment rather than a change anyone made to the run, and is refused for an approved run that
	// was approved to run without it.
	if run.IsBuiltinTool(r.Tool) {
		if err := checkImagePin(r, spec.Image); err != nil {
			return fail(err)
		}
	}
	// Record the image the run actually executed in. spec.Image was seeded from r.Image and is only
	// ever filled when it was empty, so a run that pinned its own image sees no change, a run that
	// took a project or server default now has that image on its record, and a host run stays empty.
	// The evidence a run leaves must show which environment ran it, not only the one it asked for.
	// Stamped only for a tool the container runner can actually execute. A plugin tool runs on the
	// host whatever the spec carries, so recording a server or project default image on one would
	// put an environment in the evidence that the run never entered, and that record is signed.
	if run.IsBuiltinTool(r.Tool) {
		r.Image = spec.Image
	}

	materialized, secrets, err := d.materializeFrom(ctx, src, r, &spec)
	// Every opened value now sits where the tool reads it, so the copy held for opening is dropped
	// before the tool starts rather than when the run ends.
	src.wipe()
	// The cleanup runs once whichever call reaches it first. It is called directly as soon as the
	// tool returns, so the run's credential files and minted secrets are gone before the run is
	// recorded as finished, and deferred as well so an early return or a panic still removes them.
	credCleanup := sync.OnceFunc(materialized)
	staged.add(credCleanup)
	if err != nil {
		credCleanup()
		return fail(err)
	}
	// SwitchTender configures known credential-bearing tool state into the run directory. A cloud
	// command line tool the run hands a credential writes what it keeps about that credential, a
	// token cache or a configuration aws configure or gcloud auth fills in, under the run's private
	// directory instead of the executing account's home, where it outlived the run. Inside a
	// container the same paths fall in the in-memory secrets mount.
	spec.Env = append(spec.Env, runfiles.ToolStateEnv(spec.RunDir, spec.Env)...)
	// The registry pull login reaches the spec through resolvePullCredential, not
	// materializeCredentials, so its values are not in secrets. Add them here, or a container
	// runner that echoes a failed registry login leaks the password into the run's output the way
	// every other credential is masked against. Both the run's and the project's pull credential
	// have resolved onto the spec by now, so masking the effective login covers both.
	allSecrets := make([]string, 0, len(secrets)+len(invSecrets)+len(pathSecrets)+len(ownSecrets)+4)
	allSecrets = append(allSecrets, secrets...)
	allSecrets = append(allSecrets, registrySecrets(&spec)...)
	allSecrets = append(allSecrets, invSecrets...)
	allSecrets = append(allSecrets, pathSecrets...)
	allSecrets = append(allSecrets, ownSecrets...)
	mask.set(allSecrets)

	// The run's Ansible is located once, here, so its inventory reads, its play, and its evidence all
	// name the same one, whatever an install or remove does while it runs.
	if spec.Image == "" && run.NormalizeTool(r.Tool) == run.ToolAnsible {
		ctx = d.bindAnsible(ctx)
	}
	// A dynamic inventory source is resolved here, once, with the run's environment, and the play is
	// handed exactly that resolution, so the hosts the outcome records are the hosts the play reached.
	dynSecrets, err := d.resolveDynamicSnapshot(ctx, r, &spec, mask.redactString)
	if err != nil {
		credCleanup()
		return fail(err)
	}
	if len(dynSecrets) > 0 {
		allSecrets = append(allSecrets, dynSecrets...)
		mask.set(allSecrets)
	}
	// A plan the gate makes saves its plan file in the run's private directory, and a gated apply
	// carries out the plan file its approval bound, written there for the tool and removed with it.
	if err := preparePlanFile(r, dryRun, approvedPlan, &spec); err != nil {
		credCleanup()
		return fail(err)
	}
	// Values the tool reveals as sensitive while it runs, such as those a saved plan carries, join the
	// masker before the tool prints anything that could quote them.
	var secretsMu sync.Mutex
	spec.AddSecrets = func(values []string) {
		secretsMu.Lock()
		defer secretsMu.Unlock()
		allSecrets = append(allSecrets, values...)
		mask.set(allSecrets)
	}

	// An Ansible run against an inventory the native engine resolved is held to Ansible's own reading
	// of it, made here with the run's environment, project configuration, and image, just before the
	// play would start. A disagreement refuses the run with the exact difference.
	if err := d.crossCheckInventory(ctx, r, spec, invComposed, mask.redactString); err != nil {
		credCleanup()
		return fail(err)
	}
	// A plan the gate read after downloading its modules executes exactly those modules or nothing.
	// They go in place now, with the run's credentials open in case they must be downloaded again,
	// and the tool is told init installs none, so a version constraint cannot resolve to a release
	// published while the plan waited for approval.
	if err := d.pinModules(ctx, r, &spec, mask, sink); err != nil {
		credCleanup()
		return fail(err)
	}

	// Written last, once the inventory path is final, and removed when the run is over: the cached
	// facts are as sensitive as anything else this run materializes.
	facts := d.prepareFactCache(ctx, r, &spec)
	staged.add(facts.remove)

	res, runErr := d.runner.Run(ctx, spec, sink)
	runErr = d.nameAnsibleInstall(spec, runErr)
	credCleanup()
	// The digest of the image the runtime pulled and ran, which the outcome commits, so the record
	// names the bytes that executed even when the run was bound to a tag.
	if res.ImageDigest != "" {
		r.ImageDigest = res.ImageDigest
	}
	// The masker holds back the end of each chunk so a secret split across two of them is caught
	// before either half is emitted. The process can write no more, so the withheld tail is released
	// now, while the run is still live: an append to a finalized run is fenced and would be dropped.
	logs.flush()
	// A store that answers an append before it lands, which is what a relay client does, is asked now
	// to deliver what it still holds and say what it could not, so the outcome below is decided over
	// the log the control node actually has. The sink's own count covers a store that answered with
	// its failure. Context.Background, as for the appends themselves: a canceled run's output is still
	// its evidence, and the settle is bounded by the transport's own window.
	lost := logs.lostBytes()
	if settler, ok := d.store.(logSettler); ok {
		lost += settler.SettleLog(context.Background(), r.ID)
	}

	close(stop)
	<-tailed
	// Read back after the tailer has stopped, so the fold's recap is complete, and before the run is
	// finalized, so a warning the collection raises lands on the run's terminal record.
	d.collectFactCache(r, facts, spec.Inventory, fold, mask)
	staged.removeAll()

	status := finish(res, runErr, mask, fold, lost)
	d.publisher.CloseRun(r.ID)
	return status
}

// watch renews the executing run's lease and cancels it when another process requests a stop or
// the lease is convincingly lost. It exits when the run's context ends.
//
// An unreachable store is not a lost lease. The lease in the store lives leaseTTL from its last
// renewal, and no sweep can reclaim a lease that has not expired, so while it is still valid nothing
// else can touch this run and stopping early only kills a tool partway through its changes for
// nothing. Counting a fixed three failures instead gave up after about nine seconds of a thirty second
// lease, and a refused connection comes back in microseconds, so every control node restart and every
// brief store outage killed the runs on every healthy worker mid-change and recorded each as canceled
// with no error, indistinguishable from a cancel somebody asked for. The executor now works on while
// the lease could still be its own and stops when it has actually expired, which is the first moment
// another process could claim the run.
//
// A store that reports the run is not this owner's is different: somebody else holds it, and carrying
// on would mean two executors changing the same hosts. That stops at once.
func (d *Dispatcher) watch(ctx context.Context, id string) {
	ticker := time.NewTicker(watchInterval)
	defer ticker.Stop()
	// The lease was stamped by the claim that led here, so it is live as of now.
	lastRenewed := time.Now()
	// Renewed once before the first tick, which is what makes the store's clock the one that owns this
	// lease.
	//
	// The save that set the run running rewrites the whole row, lease time included, from this process's
	// clock. Postgres stamps a lease from the database clock and ages leases against that same clock, so
	// on a worker whose clock trails the database by more than the lease lifetime that save recorded a
	// lease already expired, and the next sweep interrupted a run that had just started. Renewing here
	// puts the database's own time back on the row immediately rather than up to a tick later, so the
	// window in which a sweep could read a fresh lease as an old one closes at once.
	_ = d.store.Heartbeat(context.Background(), id, d.owner)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		switch err := d.store.Heartbeat(context.Background(), id, d.owner); {
		case err == nil:
			lastRenewed = time.Now()
		case errors.Is(err, run.ErrNotFound):
			d.log.Warn("dispatch: lease is no longer ours: "+err.Error(), zap.String("run_id", id))
			d.cancelWithCause(id, errLeaseLost)
			return
		default:
			d.health.noteFailure(d.now(), err)
			if expired := time.Since(lastRenewed); expired < leaseTTL {
				d.log.Warn("dispatch: heartbeat failed, lease still valid: "+err.Error(),
					zap.String("run_id", id), zap.Duration("unrenewed_for", expired))
				continue
			}
			d.log.Warn("dispatch: lease expired unrenewed: "+err.Error(), zap.String("run_id", id))
			d.cancelWithCause(id, errLeaseLost)
			return
		}
		r, err := d.store.Get(context.Background(), id)
		if err != nil {
			continue
		}
		if r.CancelRequested {
			d.Cancel(id)
			return
		}
	}
}

// summarize records the run's per-host, per-task, and facts summaries and the values it published,
// from the fold the tailer filled as the run's events streamed past. It runs while the run is still
// non-terminal, so the writes are not fenced, and it must run before the run's terminal save, which
// is what commits its outcome.
//
// The fold is filled while the events go by rather than read back afterwards. Reading them back
// asked the store for a run's own events, which the control node can serve and a relay worker's
// store cannot: every run executed across the relay recorded no host at all, emptying fleet health,
// drift, host history, task trends, host costs, run comparison, and the failed-host relaunch for it,
// while the outcome committed on the control node said the run had no hosts. Folding as the events
// stream also keeps the state proportional to hosts and tasks rather than to a page of events, and
// spends no second pass over a run that can carry hundreds of thousands of them.
//
// The caller must have stopped the tailer before calling this, which is what makes reading the
// fold safe: the tail goroutine is the only writer, and its completion happens before this read.
//
// noHostFailed reports that the outcome about to be decided is the zero-host failure, which is the
// one case whose record already states that nothing ran.
func (d *Dispatcher) summarize(r *run.Run, fold *run.SummaryFold, noHostFailed bool) {
	summaries := fold.HostSummaries()
	if len(summaries) > 0 {
		if err := withRetries(func() error {
			return d.store.SaveHostSummary(context.Background(), r.ID, summaries)
		}); err != nil {
			d.log.Error("dispatch: save host summary: "+err.Error(), zap.String("run_id", r.ID))
		}
	} else if run.NormalizeTool(r.Tool) == run.ToolAnsible && !noHostFailed {
		// A playbook run with no per-host result leaves nothing behind for fleet health, drift, host
		// history, or a failed-host relaunch. Recording zero hosts silently is what made that
		// invisible, so the run says so on its own record.
		//
		// The zero-host failure is the one case this stays quiet for, because that record already
		// states in its failure reason that nothing ran. Warning as well put a second, softer
		// account of the same fact beside the failure: one line saying no host was touched, another
		// saying the run merely went unreported, and no way for a reader to tell which is the
		// finding. Every other empty case still warrants it. A run that reported no recap at all is
		// unproven rather than proven empty and finishes green, so this is the only thing that says
		// it shows nothing. A run that failed on its own, by a nonzero exit or a runner error, is
		// exactly the run an operator reaches for a failed-host relaunch on, and there are no hosts
		// there to relaunch.
		addWarning(r, "this run recorded no per-host result, so it is absent from fleet health, "+
			"drift, and host history")
	}
	if facts := fold.HostFacts(); len(facts) > 0 {
		if err := withRetries(func() error {
			return d.store.SaveHostFacts(context.Background(), r.ID, facts)
		}); err != nil {
			d.log.Error("dispatch: save host facts: "+err.Error(), zap.String("run_id", r.ID))
		}
	}
	if tasks := fold.TaskSummaries(); len(tasks) > 0 {
		if err := withRetries(func() error {
			return d.store.SaveTaskSummary(context.Background(), r.ID, tasks)
		}); err != nil {
			d.log.Error("dispatch: save task summary: "+err.Error(), zap.String("run_id", r.ID))
		}
	}
	// The values a playbook published belong on the run, so a pipeline step's dependents read them
	// from the step's record instead of re-reading its events from a store that may not hold them.
	// The terminal save that follows carries them, across the relay as well as in process.
	if outputs := fold.Outputs(); len(outputs) > 0 {
		r.Outputs = outputs
	}
}

// addWarning records a degradation on r, keeping any warning already there. A run can be degraded
// more than once, and the later note must not erase the earlier one.
func addWarning(r *run.Run, warning string) {
	if r.Warning == "" {
		r.Warning = warning
		return
	}
	r.Warning += "; " + warning
}

// outcome finalizes r from the run result and returns the terminal status. Failure text passes
// through the run's masker so a runner error cannot leak a resolved secret into the stored run.
//
// A clean exit is not on its own a success. An Ansible run whose recap named no host touched
// nothing, and fold carries that answer, so the zero-host check sits ahead of the clean-exit case.
// Nor is a clean exit whose output the store did not keep in full, since the record can no longer
// show what the run did. lost is that byte count, and a run that ends otherwise says it in a warning.
func (d *Dispatcher) outcome(
	ctx context.Context, r *run.Run, res roundhouse.Result, err error, mask *masker,
	fold *run.SummaryFold, lost int64,
) run.Status {
	if err != nil || res.ExitCode != 0 || noHostFailure(r, res, err, fold) {
		noteLostOutput(r, lost)
	}
	switch {
	case err != nil && errors.Is(context.Cause(ctx), errRunTimeout):
		d.finalize(r, run.StatusFailed, nil, "run canceled: exceeded its timeout")
		return run.StatusFailed
	case err != nil && errors.Is(context.Cause(ctx), errLeaseLost):
		// The executor lost its lease mid-run. Recording that as a cancel wrote a decision nobody
		// made over what is an interruption: the state a person or a rerun resumes from, and the
		// same status the janitor's reclaim records for the same event seen from the other side.
		d.finalize(r, run.StatusInterrupted, nil, errLeaseLost.Error())
		return run.StatusInterrupted
	case err != nil && errors.Is(context.Cause(ctx), errShuttingDown):
		// The server stopped mid-run. That is interrupted, the status whose meaning is exactly this and
		// which a partial retry accepts, not the cancel a person asks for.
		d.finalize(r, run.StatusInterrupted, nil, errShuttingDown.Error())
		return run.StatusInterrupted
	case err != nil && ctx.Err() != nil:
		d.finalize(r, run.StatusCanceled, nil, "")
		return run.StatusCanceled
	case err != nil:
		d.finalize(r, run.StatusFailed, nil, mask.redactString(err.Error()))
		return run.StatusFailed
	case noHostFailure(r, res, err, fold):
		// The tool's own exit code is kept beside the failure. It is zero, which is the whole reason
		// this run was recorded as a success before, so the record has to show both what the tool
		// reported and why it was not believed.
		d.finalize(r, run.StatusFailed, &res.ExitCode, errNoHostTouched)
		return run.StatusFailed
	case lost > 0 && res.ExitCode == 0:
		// The tool's clean exit is kept beside the failure, as for the zero-host case, so the record
		// shows both what the tool reported and why it was not believed.
		d.finalize(r, run.StatusFailed, &res.ExitCode, logIncomplete(lost))
		return run.StatusFailed
	case res.ExitCode == 0:
		d.finalize(r, run.StatusSucceeded, &res.ExitCode, "")
		return run.StatusSucceeded
	default:
		d.finalize(r, run.StatusFailed, &res.ExitCode, "")
		return run.StatusFailed
	}
}

// errNoHostTouched is recorded on an Ansible run that finished cleanly without touching a host. It
// names the cause rather than the symptom, so a reader of the run's error learns why the clean exit
// was not believed. It reaches the run record, the API, and the signed outcome the chain commits,
// which carries the run's failure text beside its status and exit code, and it stays under the
// 200-character cut notifications apply, so the whole reason survives into a channel message.
//
// All three causes are named because all three produce the same empty recap, measured against
// ansible core 2.21.1. Naming only the inventory and the host pattern stated two causes that are
// both false for a run whose --tags matched no task, which is a supported run control here.
const errNoHostTouched = "no host was touched: the playbook recap named no host, so nothing ran. " +
	"The inventory may be empty or missing, the play's host pattern may match none of it, or a " +
	"tag filter may have left no task."

// logSettler is a store that holds a run's output before it reaches where it is kept. A relay client
// buffers appends and answers them before they land, so what it could not deliver is known only once
// the run has stopped writing and the client has been asked to deliver the rest.
type logSettler interface {
	// SettleLog delivers what is still held for the run's log and reports the bytes of it that were
	// not kept.
	SettleLog(ctx context.Context, id string) int64
}

// logIncomplete is the failure recorded on a run that would have succeeded but whose output the store
// did not keep in full. Like errNoHostTouched it reaches the signed outcome and stays under the
// 200-character cut notifications apply.
func logIncomplete(lost int64) string {
	return fmt.Sprintf("the run's output was not stored in full: %d %s could not be saved, so its log "+
		"cannot show everything the run did", lost, util.Plural(int(lost), "byte", "bytes"))
}

// noteLostOutput warns on a run that ends for its own reason that its log is incomplete, keeping the
// status that reason earned. It does nothing when no output was lost.
func noteLostOutput(r *run.Run, lost int64) {
	if lost > 0 {
		addWarning(r, fmt.Sprintf("%d %s of output could not be stored, so this run's log is incomplete",
			lost, util.Plural(int(lost), "byte", "bytes")))
	}
}

// noHostFailure reports whether this result becomes the zero-host failure: the tool finished on its
// own, exited clean, and its recap named no host. It is the single condition under which a run's
// record carries the reason that nothing ran, so the outcome decision and the warning in summarize
// both read it from here instead of restating it and drifting apart.
//
// A run that failed for a reason of its own, a runner error or a nonzero exit, is not this case
// even with an empty recap. Its record already carries a failure that is true, and inventing a
// second one over the top of it would describe a run the tool never reported.
func noHostFailure(r *run.Run, res roundhouse.Result, err error, fold *run.SummaryFold) bool {
	return err == nil && res.ExitCode == 0 && touchedNoHost(r, fold)
}

// touchedNoHost reports whether r is an Ansible run proven to have touched no host.
//
// The signal is the run's own recap, the machine-readable PLAY RECAP the callback plugin emits as
// the final stats event. ansible-playbook exits zero when a host pattern matches nothing: it warns,
// prints an empty recap, and stops. A recap naming no host is therefore proof no host was touched.
// A play that ran against three hosts and skipped every task still names those three hosts in its
// recap with their skipped counts, so it is not caught here and stays the success it is.
//
// The two alternatives were both weaker. Ansible's prose, "skipping: no hosts matched" or an empty
// PLAY RECAP block, comes from the stdout callback, so matching it means matching an English
// sentence a different callback, a verbosity level, or a release can change. Re-resolving the
// inventory here would answer a question ansible-playbook already answered, using a second
// implementation of host patterns and limits that can disagree with the one that ran, and
// disagreeing would fail runs that did touch hosts.
//
// A run that reported no recap at all is left alone. That is what event capture being unavailable
// looks like, and unproven is not the same as proven empty.
//
// Three shapes reach this, all measured against ansible core 2.21.1 with the callback plugin in
// internal/roundhouse/plugins: a host pattern that matched nothing, a play with no tasks at all,
// and a --tags or --skip-tags filter that left no task. The last one matched its hosts fine, so
// the recorded reason names the tag filter alongside the inventory and the host pattern rather than
// asserting a cause it cannot tell apart. All three touched no host and changed nothing.
//
// This is Ansible-scoped deliberately. A bash, Terraform, OpenTofu, Python, PowerShell, or Go run
// has no host pattern and emits no recap, so none of them can reach the failure.
func touchedNoHost(r *run.Run, fold *run.SummaryFold) bool {
	if fold == nil || run.NormalizeTool(r.Tool) != run.ToolAnsible {
		return false
	}
	hosts, reported := fold.Recap()
	return reported && hosts == 0
}

// register records a cancel func for a run so it can be stopped by id.
func (d *Dispatcher) register(id string, cancel context.CancelCauseFunc) {
	d.cmu.Lock()
	d.cancels[id] = cancel
	d.cmu.Unlock()
}

// unregister drops a run's cancel func once it is no longer cancelable.
func (d *Dispatcher) unregister(id string) {
	d.cmu.Lock()
	delete(d.cancels, id)
	d.cmu.Unlock()
}

// Cancel stops the pending or executing run with the given id, including a parent split and its
// shards. It reports whether a cancelable run was found.
func (d *Dispatcher) Cancel(id string) bool {
	d.cmu.Lock()
	cancel, ok := d.cancels[id]
	d.cmu.Unlock()
	if ok {
		cancel(nil)
	}
	return ok
}

// CancelWaiting cancels a run that is waiting unclaimed, pending or held for approval, and settles
// it the way every other end of a run is settled. It reports false, with no error, for a run that
// is not waiting unclaimed, which only the process executing it can stop.
//
// The store cancels the run in one statement, so no claim can land between the check and the write.
// Canceling through the store alone skipped the rest of a run's end: no outcome reached the chain
// and no channel heard about it, so a channel told that a run was waiting for approval never
// learned that it had stopped waiting.
func (d *Dispatcher) CancelWaiting(ctx context.Context, id string) (bool, error) {
	done, err := d.store.CancelPending(ctx, id)
	if err != nil || !done {
		return false, err
	}
	r, err := d.storeGetWithRetries(ctx, id)
	if err != nil {
		// The cancel landed, and that is what the caller asked for. Only the settling is lost, so it
		// is logged rather than reported as a cancel that failed.
		d.log.Error("dispatch: read a canceled run to settle it: "+err.Error(), zap.String("run_id", id))
		return true, nil
	}
	// A workflow parked at an approval step is held with its step waiting, and the step would
	// otherwise stay in the approval queue for a workflow that no longer exists.
	if r.Kind == run.KindPipeline {
		if pending, perr := run.PendingApprovalSteps(ctx, d.store, r.ID); perr == nil {
			for _, node := range pending {
				if _, cerr := d.store.CancelPending(ctx, node.ID); cerr != nil {
					d.log.Error("dispatch: withdraw approval step: "+cerr.Error(),
						zap.String("run_id", node.ID))
				}
			}
		}
		// A step a decision had already claimed is not withdrawn but finished, so its decision is
		// on the chain before the workflow's outcome rather than after it.
		d.finishClaimedSteps(ctx, r.ID)
	}
	d.commitOutcome(r)
	d.notify(r)
	return true, nil
}

// finalize records the terminal status, exit code, failure detail, and end time of r, commits the
// run's outcome to the audit chain, and sends webhook notifications for top-level runs. It refuses to
// resurrect a run another actor already moved to a different terminal state, such as the janitor
// interrupting an expired lease, so a slow but still alive worker that is reclaimed cannot overwrite
// the interrupt with a success.
//
// The chain is written only after the store confirms the terminal record landed. An outcome entry
// commits a digest of what the stored evidence says the run did, so committing one the store never
// accepted leaves the chain asserting an outcome the database contradicts and a receipt nobody can
// verify. When the write does not land, r keeps the status the store holds and the run is left for
// the sweep to reclaim and mark interrupted, which is retryable.
func (d *Dispatcher) finalize(r *run.Run, status run.Status, exitCode *int, failure string) {
	seal := d.resultSeal(r, status)
	fin := run.Finalization{
		Status: status, ExitCode: exitCode, Error: failure, Image: r.Image,
		CommitSHA: r.CommitSHA, PullCredentialID: r.PullCredentialID,
		Outputs: r.Outputs, Warning: r.Warning, InventoryCheck: r.InventoryCheck,
		ImageDigest: r.ImageDigest, ResolvedHosts: r.ResolvedHosts, ResultSeal: seal,
		BranchTip: r.BranchTip, ApprovalAge: r.ApprovalAge, EndedAt: d.now(),
	}
	stored, recorded, err := d.recordTerminal(r, fin)
	if err != nil {
		// The store refused the write, which a fence never does. The end is held and retried by the
		// janitor, so the run reads as running only until the store takes writes again, and readiness
		// says so meanwhile.
		d.health.noteFailure(d.now(), err)
		if dropped := d.health.owe(r, fin, err); dropped != "" {
			d.log.Error("dispatch: too many run ends owed to the store, dropping the oldest",
				zap.String("run_id", dropped))
		}
	}
	if !recorded {
		r.Status = stored
		return
	}
	d.afterTerminal(r)
}

// resultSeal returns the seal SealResult makes over how r ends with status, so a walk reading the
// step back later can hold its status and outputs to what this process wrote. A dispatcher with no
// binding key seals nothing.
func (d *Dispatcher) resultSeal(r *run.Run, status run.Status) string {
	if d.binder == nil {
		return ""
	}
	seal, err := SealResult(d.binder.Key, r, status)
	if err != nil {
		// A step with no seal is refused by the walk that reads it back, so the workflow fails
		// rather than feeding forward values this process could not seal.
		d.log.Error("dispatch: seal a step's result: "+err.Error(), zap.String("run_id", r.ID))
		return ""
	}
	return seal
}

// SealResult returns the result seal over how r ends with status, which the terminal write carries
// beside the status and outputs it covers. Only a shard or a workflow step that succeeded is
// sealed, since only a succeeded child's outputs feed a walk, so a nil key, a top-level run, or any
// other status gets none. The dispatcher and the relay control node both seal a result here.
//
// r.Outputs is cleaned here, once, the way a store's terminal write cleans it, and r keeps the
// cleaned map, so the values sealed and the values stored are the same values. Cleaning them on
// each side apart could keep different values for two keys that clean to the same key.
func SealResult(key *binding.Key, r *run.Run, status run.Status) (string, error) {
	if key == nil || r.ParentID == nil || status != run.StatusSucceeded {
		return "", nil
	}
	r.Outputs = util.SafeAnyMap(r.Outputs)
	ended := *r
	ended.Status = status
	rec, err := binding.ResultRecord(&ended)
	if err != nil {
		return "", fmt.Errorf("seal run %s result: %w", r.ID, err)
	}
	return key.Seal(rec), nil
}

// afterTerminal wipes, commits and announces a run whose terminal record the store has accepted.
func (d *Dispatcher) afterTerminal(r *run.Run) {
	// The run's sealed material is needed only while it waits and executes. The terminal write wipes
	// it when it moved the run from running, and this covers the ends that reach the store another
	// way, such as a rejection.
	d.wipeSealed(r)
	// Commit the outcome to the chain before notifying anyone. A notification is external and
	// after-the-fact; the tamper-evident record of what the run did comes first.
	d.commitOutcome(r)
	d.notify(r)
}

// recordTerminal writes r's terminal record to the store and reports the run's stored status,
// whether the write landed, and the store's error when the store itself refused, as opposed to a
// fence deciding the write was not this caller's to make. It applies fin to r only once the store has accepted it, so an in-memory
// run that says succeeded is a run the database says succeeded too.
//
// The first attempt is one conditional update from running, the state every executing run finalizes
// from: it claims the transition and records the facts that explain it together, so no failure can
// leave a run terminal with no exit code, where neither this dispatcher nor the janitor, which sweeps
// pending and running runs, would ever look at it again.
//
// A run that is not running falls back to reading the stored state and deciding from it. That covers
// a legitimate finalize from a non running state, such as a rejection, which is never fenced because
// its stored status already equals the target, and it covers a relay worker, whose client cannot
// compare and swap and reports through Save. When even a retried read cannot establish the stored
// state, nothing is written: skipping the write risks a janitor interrupt on a healthy run, but
// writing blind risks resurrecting a run another actor already terminalized, which is the failure the
// fence exists to stop.
func (d *Dispatcher) recordTerminal(r *run.Run, fin run.Finalization) (run.Status, bool, error) {
	ctx := context.Background()
	// This dispatcher is finalizing a run it executed, so the write is fenced on the lease it thinks
	// it holds as well as on the status. If the janitor requeued the run and another worker claimed
	// and started it, the status is running again and the status fence alone would let this write
	// terminalize the second worker's live run. The fallback below then reads the stored state and
	// decides from it, which is exactly the path a lost lease should take.
	fin.Owner = r.ClaimedBy
	if moved, err := d.store.FinalizeRunning(ctx, r.ID, fin); err == nil && moved {
		applyFinalization(r, fin)
		return fin.Status, true, nil
	}
	cur, err := d.storeGetWithRetries(ctx, r.ID)
	if err != nil {
		d.log.Warn("dispatch: cannot verify run state, skipping finalize: "+err.Error(),
			zap.String("run_id", r.ID))
		return r.Status, false, err
	}
	if cur.Status.Terminal() && (cur.Status != fin.Status || cur.EndedAt != nil) {
		// A terminal state refuses, including an equal one that is already complete. The old
		// equal-status carve-out was meant for writes completing fields on a status another step
		// pre-set, the reject flow's shape, and what it also permitted was a late executor
		// re-finalizing a run the overrun settle had closed and minting a second outcome entry.
		// EndedAt is the discriminator: a settle stamps it, so an equal status with an end time
		// is a finished record this caller must not touch, while an equal status with no end
		// time is the half-written rejection this fallback exists to complete, exactly once.
		d.log.Warn("dispatch: run already finalized, not overwriting",
			zap.String("run_id", r.ID), zap.String("stored", string(cur.Status)),
			zap.String("attempted", string(fin.Status)))
		return cur.Status, false, nil
	}
	// The stored run may be live under somebody else. The guard above only refused terminal
	// states, so a run the janitor requeued and another worker re-claimed, which reads as running
	// under the new owner, fell through to the unfenced save below: this worker's late cancel
	// clobbered the other worker's live run, the other worker's next heartbeat found itself
	// disowned and killed its own tool, and both executions died partway on real hosts while the
	// record said a person canceled it. A run held by a different owner is not this worker's to
	// finalize, live or otherwise.
	if fin.Owner != "" && cur.ClaimedBy != "" && cur.ClaimedBy != fin.Owner {
		d.log.Warn("dispatch: run is held by another owner, not overwriting",
			zap.String("run_id", r.ID), zap.String("holder", cur.ClaimedBy),
			zap.String("this", fin.Owner), zap.String("attempted", string(fin.Status)))
		return cur.Status, false, nil
	}
	// A requeued run belongs to nobody, and nobody's runs are not this worker's to finalize. The
	// owner guard above cannot catch this shape because the janitor cleared the claim: a worker
	// that lost its lease mid-run and finalized canceled late used to land that cancel on the
	// pending, unclaimed row and end the retry the requeue had already promised.
	if fin.Owner != "" && cur.ClaimedBy == "" && !cur.Status.Terminal() {
		d.log.Warn("dispatch: run was requeued and is unclaimed, not overwriting",
			zap.String("run_id", r.ID), zap.String("this", fin.Owner),
			zap.String("attempted", string(fin.Status)))
		return cur.Status, false, nil
	}
	// Save writes the whole run, so the terminal fields go on a copy: a save that fails must leave
	// the caller's run reading the way the store still does.
	next := *r
	applyFinalization(&next, fin)
	if err := d.save(&next); err != nil {
		return cur.Status, false, err
	}
	*r = next
	return fin.Status, true, nil
}

// wipeSealed removes r's sealed inventory snapshot and plan file from the store and from r, leaving
// the digests that bound them. A failure is logged: the janitor's sweep wipes any ended run that
// still carries sealed material.
func (d *Dispatcher) wipeSealed(r *run.Run) {
	if r.InventorySealed == "" && r.PlanSealed == "" {
		// Nothing sealed reached this copy of the run, which is always the case on a relay worker:
		// the control node keeps the sealed material and wipes it when the worker reports the end.
		return
	}
	r.InventorySealed, r.PlanSealed = "", ""
	if err := d.store.WipeSealed(context.Background(), r.ID); err != nil &&
		!errors.Is(err, run.ErrNotFound) {
		d.log.Warn("dispatch: wipe sealed run material: "+err.Error(), zap.String("run_id", r.ID))
	}
}

// applyFinalization copies a stored terminal record onto the run in memory. The result seal travels
// with the status it covers, which is also how the fallback in recordTerminal, a whole-run save,
// writes the seal beside the status.
func applyFinalization(r *run.Run, fin run.Finalization) {
	ended := fin.EndedAt
	r.Status = fin.Status
	r.ExitCode = fin.ExitCode
	r.Error = fin.Error
	r.ResultSeal = fin.ResultSeal
	r.EndedAt = &ended
}

// save persists r using a background context so terminal state is recorded even during shutdown.
// A failed save retries briefly, since losing a terminal status strands the run as running, and is
// logged here and returned for a caller whose next step depends on the write having landed.
func (d *Dispatcher) save(r *run.Run) error {
	err := withRetries(func() error {
		return d.store.Save(context.Background(), r)
	})
	if err != nil {
		d.log.Error("dispatch: save run: "+err.Error(), zap.String("run_id", r.ID))
	}
	return err
}

// withRetries runs a store write, retrying transient failures with a short backoff. Concurrent
// executors contend on a single writer under SQLite, so one busy moment must not lose state.
// storeGetWithRetries reads a run, retrying the way every other store call on this path does, so a
// single busy moment under a contended writer is not mistaken for an answer.
func (d *Dispatcher) storeGetWithRetries(ctx context.Context, id string) (*run.Run, error) {
	var out *run.Run
	err := withRetries(func() error {
		var gerr error
		out, gerr = d.store.Get(ctx, id)
		return gerr
	})
	return out, err
}

func withRetries(f func() error) error {
	var err error
	for attempt := 0; attempt < 4; attempt++ {
		if err = f(); err == nil {
			return nil
		}
		// A write that landed in part is not retried as a whole: what already arrived is recorded, and
		// sending it again would record it twice. The store that reports this has retried the part that
		// actually failed.
		if errors.Is(err, run.ErrPartlyDelivered) {
			return err
		}
		time.Sleep(time.Duration(attempt+1) * 75 * time.Millisecond)
	}
	return err
}

// eventsFile creates a temp file for the run's structured events and returns its path and a cleanup
// func. On failure it logs and returns an empty path with the error, which disables event capture:
// the run still executes, but it produces no events, so the caller records why on the run.
func (d *Dispatcher) eventsFile(id string) (string, func(), error) {
	f, err := os.CreateTemp("", "switchtender-events-*.ndjson")
	if err != nil {
		d.log.Error("dispatch: create events file: "+err.Error(), zap.String("run_id", id))
		return "", func() {}, err
	}
	path := f.Name()
	_ = f.Close()
	return path, func() { _ = os.Remove(path) }, nil
}

// tailEvents follows the run's event sidecar file, parsing, storing, and publishing complete lines
// as they appear, until stop is closed and a final drain has run. Each poll tick flushes every new
// line as one batch, so a chatty tool costs one store write per tick instead of one per line.
// Events from a child run are also published under its parent so a split or pipeline page streams
// live. The final drain keeps a trailing line missing its newline, since a killed tool can be cut
// off mid-write and what it managed to publish still belongs to the run. Every line it parses also
// goes into fold, which is how the run's summaries are built without reading its events back.
func (d *Dispatcher) tailEvents(id, parent, path string, stop <-chan struct{}, mask *masker,
	fold *run.SummaryFold) {
	if path == "" {
		<-stop
		return
	}
	f, err := os.Open(path)
	if err != nil {
		d.log.Error("dispatch: open events file: "+err.Error(), zap.String("run_id", id))
		<-stop
		return
	}
	defer func() { _ = f.Close() }()

	reader := bufio.NewReader(f)
	var partial []byte
	drain := func(final bool) {
		var lines [][]byte
		for {
			chunk, err := reader.ReadBytes('\n')
			if len(chunk) > 0 {
				partial = append(partial, chunk...)
				if partial[len(partial)-1] == '\n' {
					lines = append(lines, append([]byte(nil), partial...))
					partial = partial[:0]
				}
			}
			if err != nil {
				break
			}
		}
		if final && len(partial) > 0 {
			lines = append(lines, append([]byte(nil), partial...))
			partial = partial[:0]
		}
		d.flushEventLines(id, parent, lines, mask, fold)
	}

	ticker := time.NewTicker(tailPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			drain(true)
			return
		case <-ticker.C:
			drain(false)
		}
	}
}

// flushEventLines parses a batch of event lines, redacts known secrets from them, appends them to
// the run's own event log in one write, and publishes them to the run's topic. When the run is a
// child of a split or pipeline, it also publishes them to the parent's topic, where the parent's
// stream forwards them live, since a coordinator keeps no event log of its own to re-read. A single
// damaged line is logged and skipped so the rest of the batch lands.
//
// The batch is folded into the run's summaries here too, after redaction, so what a summary records
// is what the store holds. Folding as the batch passes is what lets a run be summarized without
// reading its events back out of a store, which a relay worker cannot do.
func (d *Dispatcher) flushEventLines(id, parent string, lines [][]byte, mask *masker,
	fold *run.SummaryFold) {
	var events []event.Event
	for _, raw := range lines {
		e, ok, err := event.ParseLine(raw)
		if err != nil {
			d.log.Error("dispatch: parse event line: "+err.Error(), zap.String("run_id", id))
			continue
		}
		if !ok {
			continue
		}
		events = append(events, e)
	}
	if len(events) == 0 {
		return
	}
	for i := range events {
		mask.redactEvent(&events[i])
	}
	fold.Add(events)
	if err := withRetries(func() error {
		return d.store.AppendEvents(context.Background(), id, events)
	}); err != nil {
		d.log.Error("dispatch: append events: "+err.Error(), zap.String("run_id", id))
	}
	d.publisher.PublishEvents(id, events)
	if parent != "" {
		d.publisher.PublishEvents(parent, events)
	}
}

// cancelWithCause ends a run's execution carrying why, so the finish path can record the truth of
// what stopped it instead of dressing every stop as a cancel somebody asked for.
func (d *Dispatcher) cancelWithCause(id string, cause error) {
	d.cmu.Lock()
	cancel, ok := d.cancels[id]
	d.cmu.Unlock()
	if ok {
		cancel(cause)
	}
}
