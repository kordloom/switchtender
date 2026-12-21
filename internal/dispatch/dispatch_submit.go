package dispatch

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kordloom/switchtender/internal/binding"
	"github.com/kordloom/switchtender/internal/license"
	"github.com/kordloom/switchtender/internal/project"
	"github.com/kordloom/switchtender/internal/roundhouse"
	"github.com/kordloom/switchtender/internal/run"
	"github.com/kordloom/switchtender/internal/util"
)

// validateRun checks that the text an approver reads is plain, that there is room to record a new
// run, then its credential and project references, before it is accepted. The run's own credentials are held to the tool-compatibility
// gate; credentials inherited from the target inventory are checked for existence and
// decryptability but not tool fit, since materializeCredentials resolves the inherited set too and
// an undecryptable one there would otherwise fail only at execution.
func (d *Dispatcher) validateRun(ctx context.Context, r *run.Run) error {
	if err := requirePlainText(r); err != nil {
		return err
	}
	if err := d.admit(); err != nil {
		return err
	}
	if err := d.validateCredentials(ctx, r.Tool, r.CredentialIDs, true); err != nil {
		return err
	}
	if err := d.validateInventory(ctx, r.InventoryID); err != nil {
		return err
	}
	if err := d.validateCredentials(ctx, r.Tool, d.inventoryCredentialIDs(ctx, r), false); err != nil {
		return err
	}
	if err := validateGitRef(r); err != nil {
		return err
	}
	if err := run.CheckLimitFile(r.Limit); err != nil {
		return err
	}
	return d.validateProject(ctx, r.ProjectID)
}

// textField is one piece of a run's text that an approver reads.
type textField struct {
	// name is how a refusal names the field, such as "command" or "label \"env\"".
	name string
	// text is the field's value.
	text string
}

// requirePlainText refuses a run whose command, playbook, labels, or intent, or a pipeline step's
// command or playbook, holds a character util.HiddenRuneName names. Those characters reorder or
// hide the text around them, so the run an approver is shown would not be the run that executes.
// The refusal names the field, the character, and its position, so the sender can find it.
func requirePlainText(r *run.Run) error {
	fields := []textField{{"command", r.Command}, {"playbook", r.Playbook}, {"intent", r.Intent}}
	for _, key := range slices.Sorted(maps.Keys(r.Labels)) {
		fields = append(fields, textField{"label key " + strconv.Quote(key), key},
			textField{"label " + strconv.Quote(key), r.Labels[key]})
	}
	for _, step := range r.Steps {
		prefix := "step " + strconv.Quote(step.Name) + " "
		fields = append(fields, textField{prefix + "command", step.Command},
			textField{prefix + "playbook", step.Playbook})
	}
	for _, f := range fields {
		if err := PlainText(f.name, f.text); err != nil {
			return err
		}
	}
	return nil
}

// PlainText returns ErrHiddenCharacter naming field, the first character in text that
// util.HiddenRuneName names, and its position counted in characters from one, or nil when text
// holds none. A run's text is held to it at submit, and a template or inventory name when saved.
func PlainText(field, text string) error {
	pos := 0
	for _, r := range text {
		pos++
		if name := util.HiddenRuneName(r); name != "" {
			return fmt.Errorf("%w: the %s holds %U %s at character %d", ErrHiddenCharacter, field, r,
				name, pos)
		}
	}
	return nil
}

// validateGitRef refuses a run naming a git ref it cannot honor. A ref is only meaningful inside a
// project, it must be a full reference the syncer will fetch, and it must travel with a pin: a ref
// is a moving pointer, so without the commit it was expected to hold the run would execute whatever
// the ref names at claim time, which nobody judged.
func validateGitRef(r *run.Run) error {
	if r.GitRef == "" {
		return nil
	}
	if r.ProjectID == "" || r.PinnedCommit == "" {
		return fmt.Errorf("%w: a git ref needs a project and the commit it is expected to hold",
			ErrBadGitRef)
	}
	if err := project.ValidateFetchRef(r.GitRef); err != nil {
		return fmt.Errorf("%w: %w", ErrBadGitRef, err)
	}
	return nil
}

// resolveQueue fills a run's queue from its stored inventory when neither the request nor its
// template pinned one, so an inventory can pin all of its work to a worker group. The precedence
// is run, then template (already applied as the run's queue by launch), then inventory. A lookup
// failure leaves the queue empty rather than failing the submit, since validateRun has already
// confirmed the inventory exists.
func (d *Dispatcher) resolveQueue(ctx context.Context, r *run.Run) {
	if r.Queue != "" || r.InventoryID == "" || d.inventories == nil {
		return
	}
	inv, err := d.inventories.Get(ctx, r.InventoryID)
	if err != nil {
		return
	}
	r.Queue = inv.Queue
}

// allowResolvedQueue refuses a run pinned to a named queue on an install that cannot run a worker
// to serve it. The default queue is the server's own pool and needs no worker, so it is always
// allowed.
//
// The server gates the queue a request names, which is every door it can see. It is not every
// door: a queue also arrives from the launched template and, after that, from the run's stored
// inventory, and that last one is filled in here, after the handler has already looked at an empty
// request field and waved it through. So a Community install with a queue on an inventory, or a
// Team install that let its term lapse, accepted every run against that inventory and pinned each
// one to a worker group that does not exist. Nothing could claim them and they sat pending
// forever, which is the silently stranded run the request-side gate was written to stop.
//
// Refusing is the only safe answer of the three available. Dropping the queue and running the work
// on the control node's own pool would quietly cross the boundary the queue was drawn for, and a
// queue is usually drawn around a network somebody meant to keep separate.
func (d *Dispatcher) allowResolvedQueue(r *run.Run) error {
	if r.Queue == "" {
		return nil
	}
	if err := license.Allow(license.FeatureWorkers); err != nil {
		return fmt.Errorf("%w: %w", ErrQueueUnlicensed, err)
	}
	return nil
}

// requireToolInput checks that a run carries the input its tool needs: a playbook for Ansible, a
// command for bash, terraform, and python. It also rejects a run naming an unsupported tool.
func requireToolInput(r *run.Run) error {
	if !run.ValidTool(r.Tool) {
		return ErrUnknownTool
	}
	// An image is only honored for a tool the container runner can execute. A tool registered
	// through the SDK or a plugin is run on the host by design, so accepting an image for one
	// produced a run whose record, signed outcome and dossier all named a container it never
	// entered. Refusing here says so at submit, where an operator can act on it, rather than
	// leaving a false environment in the evidence.
	if r.Image != "" && !run.IsBuiltinTool(r.Tool) {
		return fmt.Errorf("%w: the %s tool is provided by a plugin and runs on the host, so it "+
			"cannot execute in the image %q", ErrToolImage, run.NormalizeTool(r.Tool), r.Image)
	}
	if run.NormalizeTool(r.Tool) == run.ToolAnsible {
		if r.Playbook == "" {
			return ErrNoPlaybook
		}
		return nil
	}
	if r.Command == "" {
		return ErrNoCommand
	}
	return nil
}

// idempotentLookup returns the run already recorded under key, or nil when the key is empty or
// unused. A retried submission carrying a key a prior submission already used resolves to that
// original run, so the retry never fires a second run.
func (d *Dispatcher) idempotentLookup(ctx context.Context, key string) (*run.Run, error) {
	if key == "" {
		return nil, nil
	}
	existing, err := d.store.ByIdempotencyKey(ctx, key)
	if errors.Is(err, run.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return existing, nil
}

// idempotentSave persists a newly built run and settles the concurrent-retry race the pre-check
// cannot. When another submission claimed the same key between the lookup and this save, the store's
// unique index rejects r with run.ErrDuplicateKey; the winning run is fetched and returned with dup
// true so the caller returns it and skips any follow-on work such as spawning children. Without a
// key it is an ordinary save.
func (d *Dispatcher) idempotentSave(ctx context.Context, r *run.Run) (result *run.Run, dup bool, err error) {
	submitted := func() (binding.Record, error) { return binding.SubmitRecord(r) }
	if err := d.sealNew(r, submitted); err != nil {
		return nil, false, err
	}
	saveErr := d.store.Save(ctx, r)
	if errors.Is(saveErr, run.ErrDuplicateKey) {
		winner, ferr := d.store.ByIdempotencyKey(ctx, r.IdempotencyKey)
		if ferr != nil {
			return nil, false, ferr
		}
		return winner, true, nil
	}
	if saveErr != nil {
		return nil, false, saveErr
	}
	return r, false, nil
}

// sealNew seals a row this process is about to create, as sealWith does under the dispatcher's
// binding key. A dispatcher with no binding key seals nothing.
func (d *Dispatcher) sealNew(r *run.Run, record func() (binding.Record, error)) error {
	if d.binder == nil {
		return nil
	}
	return sealWith(d.binder.Key, r, record)
}

// sealWith seals a row about to be created under key, so the executor can later hold the row to
// what this process built. The row is cleaned first, the way every store's save cleans it, because
// the seal has to cover what the store will hold; record then builds what the seal covers. A nil
// key seals nothing.
func sealWith(key *binding.Key, r *run.Run, record func() (binding.Record, error)) error {
	if key == nil {
		return nil
	}
	r.Sanitize()
	rec, err := record()
	if err != nil {
		return fmt.Errorf("seal run %s: %w", r.ID, err)
	}
	r.SpecSeal = key.Seal(rec)
	return nil
}

// Submit accepts a run for a tool against inventory and returns the created run in pending state.
// Execution proceeds asynchronously; callers observe progress through the store. A submission
// carrying an idempotency key that a prior submit already used returns that original run untouched.
func (d *Dispatcher) Submit(ctx context.Context, playbook, inventory string, opts ...run.SubmitOption) (*run.Run, error) {
	r := &run.Run{
		ID:        run.NewID(),
		Playbook:  playbook,
		Inventory: inventory,
		Status:    run.StatusPending,
		CreatedAt: d.now(),
	}
	run.ApplyOptions(r, opts)
	stampReceipt(ctx, r)
	stampOrg(ctx, r)
	stampInitiator(ctx, r)
	stampAccount(ctx, r)
	if err := requireToolInput(r); err != nil {
		return nil, err
	}
	if existing, err := d.idempotentLookup(ctx, r.IdempotencyKey); err != nil {
		return nil, err
	} else if existing != nil {
		return existing, nil
	}
	if err := d.validateRun(ctx, r); err != nil {
		return nil, err
	}
	if err := d.resolveComposed(ctx, r); err != nil {
		return nil, err
	}
	if err := d.snapshotInventory(ctx, r); err != nil {
		return nil, err
	}
	if err := d.pinImage(ctx, r); err != nil {
		return nil, err
	}
	d.resolveQueue(ctx, r)
	if err := d.allowResolvedQueue(r); err != nil {
		return nil, err
	}
	planFirstOnRequest(r)
	// Deny is checked before the hold, and even for a run born held: a rule that refuses a
	// submission outright must not be satisfied by parking the run in front of an approver.
	if err := d.denied(ctx, r); err != nil {
		return nil, err
	}
	// The policy pass runs even for a run that arrives held, for the same reason denied does. A run
	// born held skipped it, so the rule that governs it was never consulted and its
	// require_distinct_approver was never copied onto the run. The run was still held, so it looked
	// governed, but whoever asked for it could approve it themselves. Every path that submits with
	// approval already requested reaches this, including the AI proposal and the drift reconcile,
	// which is exactly where a second pair of eyes is the point.
	gate, perr := d.requiresApproval(ctx, r)
	if perr != nil {
		return nil, perr
	}
	if err := d.bindHeldRun(r, gate); err != nil {
		return nil, err
	}
	created, dup, err := d.idempotentSave(ctx, r)
	if err != nil {
		return nil, err
	}
	// A retry that resolved to the original run was announced when the original was held.
	if !dup {
		d.notifyHeld(created)
	}
	// Execution happens through the claim loop, here or in any worker sharing the store, so the
	// local loop is nudged rather than left to finish an idle backoff a user would wait out.
	d.wake()
	return created, nil
}

// SubmitSplit shards a run across the inventory and returns the parent run in pending state. Each
// shard runs the same playbook limited to its slice of hosts, and the parent rolls up their result.
// Hosts are packed into shards by their average duration in recent runs so each shard carries a
// similar amount of work; hosts without history balance by count. When shards is below two or the
// inventory has fewer than two hosts, it falls back to a single run.
func (d *Dispatcher) SubmitSplit(ctx context.Context, playbook, inventory string, shards int, opts ...run.SubmitOption) (*run.Run, error) {
	// Sharding fans a playbook across inventory hosts, which only Ansible does; other tools run once.
	probe := &run.Run{}
	run.ApplyOptions(probe, opts)
	stampReceipt(ctx, probe)
	// A retried split returns the original parent without re-listing hosts or resharding.
	if existing, err := d.idempotentLookup(ctx, probe.IdempotencyKey); err != nil {
		return nil, err
	} else if existing != nil {
		return existing, nil
	}
	if run.NormalizeTool(probe.Tool) != run.ToolAnsible {
		return d.Submit(ctx, playbook, inventory, opts...)
	}
	if playbook == "" {
		return nil, ErrNoPlaybook
	}
	if shards < 2 {
		return d.Submit(ctx, playbook, inventory, opts...)
	}
	// The listing below runs before the run is validated, graded, or held, and with no stored
	// inventory it opens the path the caller typed. Who may hand in such a path is decided where the
	// caller's role is known. This refuses the one case the run itself shows: an agent's.
	if probe.ActorType == agentActorType &&
		run.RawPathSplit(probe.Tool, inventory, probe.InventoryID, shards) {
		return nil, fmt.Errorf("%w: store the inventory and name it by its id", ErrAgentPathSplit)
	}
	if err := run.CheckLimitFile(probe.Limit); err != nil {
		return nil, err
	}
	if d.hostLister == nil {
		return nil, ErrNoHostLister
	}

	// A composed inventory is resolved once, here, for the actor asking, and the parent and every
	// shard carry that one resolution. Resolving again for the parent could draw a different set
	// from the one the shards were cut from.
	if err := d.resolveComposed(ctx, probe); err != nil {
		return nil, err
	}
	// So is a plain stored inventory's snapshot: the shards are cut from the content they execute.
	if err := d.snapshotInventory(ctx, probe); err != nil {
		return nil, err
	}
	// A stored inventory must exist as a file before its hosts can be enumerated for sharding.
	listPath := inventory
	if probe.InventoryID != "" {
		path, cleanup, err := d.splitInventoryFile(ctx, probe)
		if err != nil {
			return nil, err
		}
		defer cleanup()
		listPath = path
	}
	// The caller's host limit narrows the enumeration, not just the runs. Listing the whole
	// inventory and sharding that meant a limited submit fanned out across every host it excluded,
	// and answered 202, so the first sign was the run touching hosts nobody asked for.
	hosts, err := d.hostLister.Hosts(ctx, listPath, probe.Limit)
	if err != nil {
		return nil, fmt.Errorf("list hosts: %w", err)
	}
	if len(hosts) < 2 {
		return d.Submit(ctx, playbook, inventory, opts...)
	}

	costs, err := d.store.HostCosts(ctx, costWindow)
	if err != nil {
		d.log.Warn("dispatch: host costs unavailable: balancing by host count: " + err.Error())
		costs = nil
	}

	groups := partition(hosts, min(shards, d.maxShards), costs)
	count := len(groups)
	parent := &run.Run{
		ID: run.NewID(), Playbook: playbook, Inventory: inventory, Kind: run.KindSplit,
		Status: run.StatusPending, CreatedAt: d.now(), ShardCount: &count,
	}
	run.ApplyOptions(parent, opts)
	stampReceipt(ctx, parent)
	stampOrg(ctx, parent)
	stampInitiator(ctx, parent)
	stampAccount(ctx, parent)
	if err := d.validateRun(ctx, parent); err != nil {
		return nil, err
	}
	parent.InventoryResolution = probe.InventoryResolution.Clone()
	parent.InventorySnapshot = probe.InventorySnapshot.Clone()
	parent.InventorySealed = probe.InventorySealed
	if err := d.pinImage(ctx, parent); err != nil {
		return nil, err
	}
	d.resolveQueue(ctx, parent)
	if err := d.allowResolvedQueue(parent); err != nil {
		return nil, err
	}
	// A split is submitted through a different path than a single run, so without this the same
	// command an operator gated ran freely by being sharded: the identical playbook that Submit
	// held for an approver executed on every host the moment it was split in two. A shard matches
	// exactly what its parent matches, since it inherits everything but its host group, so the
	// parent is the only thing worth testing.
	if err := d.denied(ctx, parent); err != nil {
		return nil, err
	}
	// Consulted even when the parent arrives held, so the rule governing it binds its approval.
	gate, perr := d.requiresApproval(ctx, parent)
	if perr != nil {
		return nil, perr
	}
	if err := d.bindHeldRun(parent, gate); err != nil {
		return nil, err
	}
	created, dup, err := d.idempotentSave(ctx, parent)
	if err != nil {
		return nil, err
	}
	if dup {
		// A concurrent submission won the key; return its parent and create no children here.
		return created, nil
	}

	// Shards of a held split are stored held too. Nothing can claim them in that state, and they
	// have to exist before the approval so the decision covers the shards an approver was shown and
	// so the split survives a restart while it waits.
	childStatus := run.StatusPending
	if parent.Status == run.StatusPendingApproval {
		childStatus = run.StatusPendingApproval
	}
	parentID := parent.ID
	children := make([]*run.Run, 0, count)
	for i, group := range groups {
		idx, shardCount := i, count
		child := &run.Run{
			ID: run.NewID(), Playbook: playbook, Inventory: inventory,
			Status: childStatus, CreatedAt: d.now(),
			ParentID: &parentID, ShardIndex: &idx, ShardCount: &shardCount,
			Limit: strings.Join(group, ","),
		}
		// A shard is the parent run over a subset of its hosts, so it executes the same way. Copying
		// a chosen few fields meant a split silently dropped the rest: extra vars vanished, shards
		// ran outside the execution image the parent pinned, and the run timeout did not apply.
		inheritExecution(child, parent)
		// A held child was held by whatever held its parent, so it says the same thing rather than
		// reading as a change nothing stopped.
		child.HeldByPolicy = parent.HeldByPolicy
		// A shard executes the inventory snapshot its parent was submitted with.
		child.InventorySnapshot = parent.InventorySnapshot.Clone()
		child.InventorySealed = parent.InventorySealed
		// A shard runs the parent's playbook, so the gate's scan of it is the shard's too, and so is
		// any note on why the hold the shard inherits happened.
		child.DryRunScans = parent.DryRunScans
		child.HoldNote = parent.HoldNote
		// And it is the run a policy noted, so it says what the parent's record says.
		child.PolicyNotes = parent.PolicyNotes
		// A child belongs to its parent's authorization, whether it is built inside the request or
		// after it returned. Inheriting is the one rule; re-deriving from context would make an
		// in-request shard and a later step disagree about which receipt is truthful.
		child.AuditReceipt = parent.AuditReceipt
		// A shard owns the same tenant as its parent. A shard names no stored object of its own, so
		// without the parent's org it would be an objectless run readable across every tenant.
		child.OrgID = parent.OrgID
		// And it was asked for under the same account, which a policy's account criterion reads.
		child.Account = parent.Account
		// Sealed to the split as it stands now, so a shard or a split changed after this is refused.
		// A shard that cannot be sealed is a shard that cannot be stored.
		err := d.sealNew(child, func() (binding.Record, error) {
			return binding.ShardRecord(parent, child)
		})
		if err == nil {
			err = d.store.Save(ctx, child)
		}
		if err != nil {
			return nil, d.abandonSplit(ctx, parent, children, count, err)
		}
		children = append(children, child)
	}

	if parent.Status == run.StatusPendingApproval {
		// Held for an approver. Approve starts the coordinator, since no claim loop takes a parent.
		d.notifyHeld(parent)
		return parent, nil
	}

	d.wake()
	d.wg.Add(1)
	go d.coordinate(parent.Clone(), children)

	return parent, nil
}

// abandonSplit settles a split whose shards could not all be stored and returns the error to
// report.
//
// A split is its whole set of shards. Returning on the first shard that failed to store left the
// parent stored with only the shards saved before it: held, it could be approved and run a subset
// of the hosts the approver released, and a retry of the request under the same key resolved to it
// as though it had been accepted. The stored shards are canceled and the parent ends failed with
// the reason, through finalize, so its end is recorded and announced like any other.
func (d *Dispatcher) abandonSplit(ctx context.Context, parent *run.Run, stored []*run.Run, count int,
	cause error) error {
	for _, s := range stored {
		if _, err := d.store.CancelPending(ctx, s.ID); err != nil {
			d.log.Error("dispatch: cancel shard " + s.ID + " of an abandoned split: " + err.Error())
		}
	}
	// The status moves first, in one guarded write, so an approval racing this cannot start the
	// parent. finalize then records the reason on the terminal status, as it does for a rejection.
	_, err := d.store.TransitionStatus(ctx, parent.ID, parent.Status, run.StatusFailed)
	if err != nil {
		d.log.Error("dispatch: fail abandoned split " + parent.ID + ": " + err.Error())
	}
	d.finalize(parent, run.StatusFailed, nil, fmt.Sprintf("only %d of %d shards could be stored, so "+
		"the split was stopped before any of it ran: %v", len(stored), count, cause))
	return fmt.Errorf("store shard %d of %d: %w", len(stored)+1, count, cause)
}

// stampReceipt records which chain entry authorized this run's creation, defaulting it to the
// request in flight.
//
// The receipt is not an execution option, so rerun, reconcile, and shard retry do not replay it:
// each is a new request with its own authorization, and carrying the source run's receipt through
// them made a rerun's evidence name whoever launched the original, weeks earlier, which is worse
// than naming nobody. With that inheritance gone, an explicit WithAuditReceiptOf is a deliberate
// statement about which request set this run in motion, so it wins over the ambient context; the
// plan gate uses it to attribute a proposed apply to the request that submitted the plan. A run
// created outside a recorded request, by the scheduler or the seeder, carries none.
func stampReceipt(ctx context.Context, r *run.Run) {
	if r.AuditReceipt == "" {
		r.AuditReceipt = run.AuditReceiptFrom(ctx)
	}
}

// stampOrg records the submitting actor's owning organization on the run, defaulting it to the org
// carried on the request context. It is what scopes an objectless run to a tenant: a run that names
// no stored project, inventory, or credential has nothing for the per-object grant check to filter
// on, so without an owning org it is readable, cancelable, and approvable across every tenant. An
// explicit WithOrgID, such as a child inheriting its parent's org, wins over the ambient context.
func stampOrg(ctx context.Context, r *run.Run) {
	if r.OrgID == "" {
		r.OrgID = run.SubmitterOrgFrom(ctx)
	}
}

// stampInitiator records the identity evidence of the agent that asked for the run, taken from the
// agent identity the request in flight carries. It is recorded only on a run whose actor is that
// agent, so work a person sets in motion during the same process, or a run that names its actor
// explicitly as somebody else, never borrows an agent's identity. An explicit WithInitiator, as a
// proposed apply inheriting its plan's, wins over the ambient context.
func stampInitiator(ctx context.Context, r *run.Run) {
	if r.Initiator != nil || r.ActorType != agentActorType {
		return
	}
	if i := run.InitiatorFrom(ctx); i != nil && i.InitiatedBy == r.Actor {
		r.Initiator = i
	}
}

// stampAccount records the username of the account behind the request in flight on r, the name a
// policy's account criterion matches. It is recorded only on a run whose actor is that account, so
// a run that names its actor explicitly as somebody else never borrows the requester's account,
// and one that already carries an account, such as a run derived from another, keeps it.
func stampAccount(ctx context.Context, r *run.Run) {
	if r.Account != "" || r.ActorUserID == "" {
		return
	}
	if id, name := run.AccountFrom(ctx); id == r.ActorUserID {
		r.Account = name
	}
}

// inheritExecution copies onto child every field that decides how a run executes, so a shard of a
// split, or a retry of one, runs exactly the way its parent would have.
//
// The fields come from run.Run.ExecutionOptions rather than a list kept here. They were copied by
// hand in several places and every list fell behind the run model: a split lost its extra vars, ran
// outside the execution image its parent pinned, and ignored the parent's timeout, while a rerun
// lost the timeout and the notifications. Anything added to run.Run that changes how a run executes
// belongs in ExecutionOptions, where every path derived from a run reads it.
func inheritExecution(child, parent *run.Run) {
	for _, opt := range parent.ExecutionOptions() {
		opt(child)
	}
	// The resolved target set too. A shard, a step, or a retry of failed shards is the same launch
	// over part of its hosts, so it is held to the set the parent resolved and recorded. It is not
	// an execution option, because a rerun or a relaunch is a new launch and resolves afresh.
	child.InventoryResolution = parent.InventoryResolution.Clone()
	// Labels as well, which ExecutionOptions leaves out on purpose: it carries how a run executes,
	// and a label is what the run is. A derived run is still the same work, so it belongs to the
	// same change, the same ticket, and the same environment as the one it came from.
	//
	// Without this the change label was dropped by exactly the paths that produce a fix. A split
	// fails, its failed shards are retried, and the retry is not part of the change it fixes: the
	// change reports failed rather than mixed, which is the one shape it exists to show. The rerun
	// path added labels by hand and the other two did not, which is the same loss a comment two
	// functions away already records costing a rerun its timeout and its notifications.
	if len(parent.Labels) > 0 {
		run.WithLabels(parent.Labels)(child)
	}
}

// refuseMovedRetry refuses a retry of failed shards an approval stands in front of when its project
// no longer holds the commit the split ran.
//
// A retry keeps the split's commit, so every shard of one split runs the same code. A retry nobody
// has to approve runs that commit wherever the branch has moved to. A held one is bound by its
// approval instead, and an approved run is refused once the branch holds another commit, which used
// to be found out only after somebody had approved it.
func (d *Dispatcher) refuseMovedRetry(ctx context.Context, retry *run.Run) error {
	if !awaitsApproval(retry) || retry.ProjectID == "" || retry.PinnedCommit == "" ||
		retry.GitRef != "" || d.projects == nil || d.syncer == nil {
		return nil
	}
	tip, err := d.fetchForGate(ctx, retry.ProjectID)
	if err != nil {
		return fmt.Errorf("%w: try again: project %s could not be fetched to read what it holds: %w",
			ErrCommitUnpinned, retry.ProjectID, err)
	}
	if tip != retry.PinnedCommit {
		return fmt.Errorf("%w: this split ran commit %s and the project now holds %s: submit the "+
			"split again", ErrSplitMoved, retry.PinnedCommit, tip)
	}
	return nil
}

// RetryFailedShards creates and starts a new split run that re-runs only the failed shards of a
// finished split parent, keeping each failed shard's host group. Shards that succeeded do not run
// again. The new parent links back to the run it retries through RetryOf. Retrying the same parent
// twice inside the dedupe window returns the first retry, so a double click cannot fire two.
//
// The options carry who asked for the retry. Without them the new run had no actor at all, so a
// policy scoped to an actor could not match it and a rule written to hold a named agent's runs let
// the retry of exactly such a run straight through.
func (d *Dispatcher) RetryFailedShards(ctx context.Context, parentID string, opts ...run.SubmitOption) (*run.Run, error) {
	existing, key, err := run.ResolveDedupe(ctx, d.store, dedupeRetryShards, parentID, time.Now())
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return existing, nil
	}
	// A retry stores a new split and a run per shard, each writing logs, so it faces the floor the
	// other submit paths face. A retry already made is returned above, since it stores nothing.
	if err := d.admit(); err != nil {
		return nil, err
	}
	parent, err := d.store.Get(ctx, parentID)
	if err != nil {
		return nil, err
	}
	if parent.Kind != run.KindSplit {
		return nil, ErrNotSplit
	}
	if !parent.Status.Terminal() {
		return nil, ErrNotFinished
	}

	shards, err := d.store.Shards(ctx, parentID)
	if err != nil {
		return nil, fmt.Errorf("list shards: %w", err)
	}
	// A split that stored fewer shards than it counts has hosts no shard ever covered, and nothing
	// stored says which. Retrying what is there would run part of the split and report it complete.
	if parent.ShardCount != nil && len(shards) < *parent.ShardCount {
		return nil, fmt.Errorf("%w: only %d of %d shards were stored, so submit the split again",
			ErrIncompleteSplit, len(shards), *parent.ShardCount)
	}
	var failed []*run.Run
	// A shard is worth running again when it ran and failed, or when it was canceled because its
	// parent's coordinator died.
	//
	// Treating every non-succeeded shard as failed is what turned a rejection into a retryable set,
	// since rejecting a split cancels the shards held with it. Excluding every canceled shard went
	// too far the other way: the orphan sweep also cancels shards when a control node dies, and
	// retrying those is the whole recovery path after a crash. The orphan reason is what separates
	// the two on a healthy parent, and it is already recorded on a shard the sweep canceled before it
	// started.
	//
	// A shard that was still running when the coordinator died is different: the sweep only sets its
	// cancel flag, and its own executor finalizes it canceled with no error, indistinguishable by
	// error text from a user cancel. When the parent itself is interrupted the whole split crashed,
	// so every shard that did not succeed is an orphan of that crash and must be retried, including
	// the mid-flight ones most likely to have partially applied. A user cancel leaves the parent
	// failed or canceled, not interrupted, so this does not sweep up a shard a person stopped on a
	// healthy run.
	parentInterrupted := parent.Status == run.StatusInterrupted
	for _, s := range shards {
		switch {
		case s.Status == run.StatusSucceeded:
			// A shard that already finished green is never rerun.
		case parentInterrupted:
			failed = append(failed, s)
		case s.Status == run.StatusFailed, s.Status == run.StatusInterrupted:
			failed = append(failed, s)
		case s.Status == run.StatusCanceled && s.Error == run.OrphanError():
			failed = append(failed, s)
		}
	}
	if len(failed) == 0 {
		return nil, ErrNoFailedShards
	}

	count := len(failed)
	retry := &run.Run{
		ID: run.NewID(), Playbook: parent.Playbook, Inventory: parent.Inventory,
		Kind: run.KindSplit, Status: run.StatusPending, CreatedAt: d.now(),
		ShardCount: &count, RetryOf: &parent.ID, IdempotencyKey: key,
	}
	inheritExecution(retry, parent)
	retry.OrgID = parent.OrgID
	// The caller's options are applied before the gate below, not after it, because the actor they
	// carry is part of what the policy is deciding about.
	for _, opt := range opts {
		opt(retry)
	}
	// The parent's queue comes down with the rest of the spec, so the retry faces the same gate
	// Submit, SubmitSplit and SubmitPipeline face. Skipping it here let a retry do what a fresh
	// submission could not: pin work to a queue no worker on this install can serve, and sit
	// pending forever with nothing to explain it.
	if err := d.allowResolvedQueue(retry); err != nil {
		return nil, err
	}
	// A retry is authorized by the retry request, not by whatever authorized the parent weeks ago.
	stampReceipt(ctx, retry)
	stampInitiator(ctx, retry)
	stampAccount(ctx, retry)
	// It is a submission of its own, so it executes the inventory as the store holds it now, read
	// once here, rather than the snapshot its parent ran, which was wiped when the parent ended.
	if err := d.snapshotInventory(ctx, retry); err != nil {
		return nil, err
	}
	if err := d.pinImage(ctx, retry); err != nil {
		return nil, err
	}
	// A retry is a fourth way to submit a run, and it inherits the parent's entire execution spec,
	// so it has to face the same gate as the other three. Submit, SubmitSplit, and SubmitPipeline
	// each consult the policy; this path did not, which made retrying a way to run a spec an
	// approver would have held.
	if err := d.denied(ctx, retry); err != nil {
		return nil, err
	}
	gate, perr := d.requiresApproval(ctx, retry)
	if perr != nil {
		return nil, perr
	}
	// Asked before anyone is asked to approve it. See refuseMovedRetry.
	if err := d.refuseMovedRetry(ctx, retry); err != nil {
		return nil, err
	}
	// Pinned while it is held, the same as the other submit paths. Without the pin, approving a
	// retry released whatever the branch happened to hold when a claim finally picked it up, so
	// the approver signed off on one change and a later one executed. A retry is exactly where
	// that gap stays open longest, since it sits in front of an approver by the same rules that
	// held the run it retries.
	if err := d.bindHeldRun(retry, gate); err != nil {
		return nil, err
	}
	saved, dup, err := d.idempotentSave(ctx, retry)
	if err != nil {
		return nil, err
	}
	if dup {
		// A concurrent click won the key; return its retry and create no second set of shards.
		return saved, nil
	}

	retryChildStatus := run.StatusPending
	if retry.Status == run.StatusPendingApproval {
		retryChildStatus = run.StatusPendingApproval
	}
	retryID := retry.ID
	children := make([]*run.Run, 0, count)
	for i, shard := range failed {
		idx, shardCount := i, count
		child := &run.Run{
			ID: run.NewID(), Playbook: retry.Playbook, Inventory: retry.Inventory,
			Status: retryChildStatus, CreatedAt: d.now(),
			ParentID: &retryID, ShardIndex: &idx, ShardCount: &shardCount,
			// The host group is the one thing a shard owns; everything about how it executes comes
			// from the run it is a shard of.
			Limit: shard.Limit,
		}
		inheritExecution(child, retry)
		// A held child was held by whatever held its parent, so it says the same thing rather than
		// reading as a change nothing stopped. The split path already does this; leaving it out
		// here stored every shard of a held retry at pending_approval naming no rule, so the
		// register showed them held by nothing.
		child.HeldByPolicy = retry.HeldByPolicy
		child.InventorySnapshot = retry.InventorySnapshot.Clone()
		child.InventorySealed = retry.InventorySealed
		child.DryRunScans = retry.DryRunScans
		child.HoldNote = retry.HoldNote
		child.PolicyNotes = retry.PolicyNotes
		child.AuditReceipt = retry.AuditReceipt
		child.OrgID = retry.OrgID
		child.Account = retry.Account
		err := d.sealNew(child, func() (binding.Record, error) {
			return binding.ShardRecord(retry, child)
		})
		if err == nil {
			err = d.store.Save(ctx, child)
		}
		if err != nil {
			return nil, d.abandonSplit(ctx, retry, children, count, err)
		}
		children = append(children, child)
	}

	if retry.Status == run.StatusPendingApproval {
		// Held for an approver. Approve starts the coordinator, since no claim loop takes a parent.
		d.notifyHeld(retry)
		return retry, nil
	}
	d.wake()
	d.wg.Add(1)
	go d.coordinate(retry.Clone(), children)

	return retry, nil
}

// RelaunchFailedHosts creates and starts a new run of the same spec restricted to only the hosts
// that failed or were unreachable in a finished run, links it back to that run, and records the
// derivation in the chain. Where AWX and Rundeck re-run the failed nodes, the new run here carries a
// receipt to the run it came from, so an auditor can see exactly which run's failures this one was
// built to fix rather than taking the operator's word.
//
// It targets a run that recorded per-host results, which is an Ansible run; a run with none, such as
// a single bash command, has no notion of a failed host and is refused. Relaunching the same run
// twice inside the dedupe window returns the first relaunch, so a double click cannot fire two.
//
// The actor is whoever asked for the relaunch, which is not necessarily whoever launched the run it
// is built from, and it arrives as options so the whole identity travels rather than part of it.
// Taking the name and the authentication type as two loose strings meant the account behind the
// credential was simply not passed, and the distinct-approver rule falls back to comparing names
// when a run carries no account. A person's token and their browser session record different names,
// so that fallback answers "is this the same person" wrongly in the direction that lets one of them
// approve the other's run.
func (d *Dispatcher) RelaunchFailedHosts(ctx context.Context, runID string, opts ...run.SubmitOption) (*run.Run, error) {
	existing, key, err := run.ResolveDedupe(ctx, d.store, dedupeRelaunchHosts, runID, time.Now())
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return existing, nil
	}
	src, err := d.store.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	if !src.Status.Terminal() {
		return nil, ErrNotFinished
	}
	summaries, err := d.store.RunHostSummaries(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("read host summaries: %w", err)
	}
	if len(summaries) == 0 {
		return nil, ErrNoHostSummary
	}
	var failed []string
	for _, s := range summaries {
		if s.Failures > 0 || s.Unreachable > 0 {
			failed = append(failed, s.Host)
		}
	}
	if len(failed) == 0 {
		return nil, ErrNoFailedHosts
	}
	// A pin only the gate set is dropped, so the relaunch is graded and pinned again at the commit
	// the branch holds now. A pin an approval binds is carried.
	launch := append(src.ExecutionOptions(), run.WithoutGatePin(),
		// The same work, so the same labels: a relaunch of the hosts a run left failed belongs to
		// the change that run belonged to. ExecutionOptions carries how a run executes and not what
		// it is, so without this the fix drops out of the change it is fixing.
		run.WithLabels(src.Labels),
		run.WithLimit(strings.Join(failed, ",")),
		run.WithSource("relaunch", runID),
		run.WithRetryOf(runID),
		run.WithIdempotencyKey(key),
		// The relaunch belongs to the same tenant as the run it fixes. A relaunch of an objectless
		// run names no stored object, so without the source run's org it would be readable across
		// every tenant.
		run.WithOrgID(src.OrgID),
	)
	// Last, so the caller's identity wins over anything inherited from the run being fixed. The
	// relaunch is a new launch by whoever asked for it, not by whoever ran the original: stamping
	// the source run's actor credited the relaunch to the wrong person, so asking what a given
	// operator started missed the runs they started this way.
	launch = append(launch, opts...)
	return d.Submit(ctx, src.Playbook, src.Inventory, launch...)
}

// splitInventoryFile writes the stored inventory a split targets to a private file for listing its
// hosts and returns its path and cleanup: the snapshot the split was submitted with, the composed
// result for a composed inventory, so the shards are cut from the content they execute.
func (d *Dispatcher) splitInventoryFile(ctx context.Context, probe *run.Run) (string, func(), error) {
	if probe.InventorySnapshot == nil {
		path, cleanup, _, _, err := d.inventoryFile(ctx, probe.InventoryID, probe.InventoryResolution)
		return path, cleanup, err
	}
	opened, err := d.openSnapshot(probe)
	if err != nil {
		return "", func() {}, err
	}
	content, err := snapshotPlay(probe, opened)
	if err != nil {
		return "", func() {}, err
	}
	var spec roundhouse.Spec
	named := &run.Run{ID: "split-" + run.NewID()}
	cleanup, _, err := d.materializeSnapshot(named, content, &spec)
	if err != nil {
		return "", func() {}, err
	}
	return spec.Inventory, cleanup, nil
}
