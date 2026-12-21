// Package outcome commits a finished run's outcome to the audit chain. It is the single definition
// both the in-process dispatcher and the relay control node call, so a run has exactly one outcome
// entry in the same shape however it executed, and a receipt drawn from either verifies the same way.
// It also defines the run's canonical spec record and the decision entry an approval commits, since
// those are the same kind of thing: a canonical body a chain entry commits and a verifier rebuilds.
package outcome

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/kordloom/switchtender/internal/audit"
	"github.com/kordloom/switchtender/internal/run"
)

// logDigestPage bounds how much log a single read pulls while the outcome digest is streamed, so a
// run with a large log is hashed in bounded memory rather than loaded whole.
const logDigestPage = 512

// Record is the canonical record of what a run did, the body an outcome entry commits a digest of.
// It holds the facts an auditor needs and none of the bulk: the raw log and events stay in the
// store, named here by their digest. The field set and its order are fixed, and the slices are
// sorted, so the same run reduces to the same bytes every time and a receipt holder can recompute
// the digest the chain committed.
//
// The digest is taken over the redacted canonical form, so no secret in any string leaf is ever
// committed to the chain. What a receipt discloses is this body as it is built, which is not the
// same guarantee: Error is the one field whose text a run supplies rather than the server, and it
// is disclosed exactly as the run row holds it, the same way the run API and the run dossier
// already show it.
type Record struct {
	// RunID is the run this outcome belongs to.
	RunID string `json:"run_id"`
	// Status is the terminal status the run reached.
	Status string `json:"status"`
	// ExitCode is the tool's exit code, null when the run never produced one.
	ExitCode *int `json:"exit_code"`
	// Error is the failure detail the run finished with, empty when it finished without one. It is
	// what stops the status and the exit code from being the whole of what the chain says about a
	// failure.
	//
	// Without it the record commits status failed beside exit code 0 and nothing that says why,
	// which is precisely the shape a zero-host Ansible run produces: ansible-playbook exits clean,
	// and the run is failed anyway because its recap named no host. An auditor reading that pair
	// with no reason holds a record of the verdict with the grounds withheld, and evidence that
	// cannot say why a change failed is not evidence anyone acts on.
	//
	// The value is the run's own stored failure text, written with the terminal record before the
	// outcome is committed and never rewritten afterwards, so a receipt rebuilt from the store
	// reproduces the bytes the chain committed. It is the same detail the run API and the run
	// dossier already show, so the chain commits nothing the evidence did not already disclose, and
	// it passes through the same string-leaf redaction every other field in this record does before
	// it is digested. A run that carried no failure text omits the key and reduces to the bytes it
	// always did.
	Error string `json:"error,omitempty"`
	// Tool is the engine the run executed with.
	Tool string `json:"tool,omitempty"`
	// Playbook is the playbook a run executed, empty for a command tool.
	Playbook string `json:"playbook,omitempty"`
	// Inventory is the inventory the run targeted.
	Inventory string `json:"inventory,omitempty"`
	// Image is the container image reference the run executed in, empty for a host run.
	Image string `json:"image,omitempty"`
	// ImageDigest is the digest of the image the container runtime pulled and ran, so the record
	// names the bytes that executed even when the reference was a tag. Absent for a host run, which
	// reduces to the bytes it always did.
	ImageDigest string `json:"image_digest,omitempty"`
	// StartedAt is when execution began.
	StartedAt *time.Time `json:"started_at,omitempty"`
	// EndedAt is when the run reached its terminal state.
	EndedAt *time.Time `json:"ended_at,omitempty"`
	// LogSHA256 is the SHA-256 of the run's captured log bytes in order, binding the output an
	// operator reads to this record.
	LogSHA256 string `json:"log_sha256"`
	// SpecDigest is the digest of the run's spec as it stood when the run finished. With the same
	// digest in the decision entry, the chain proves the spec an approver decided on is the spec
	// that executed, not merely that a run with the same id did.
	SpecDigest string `json:"spec_digest,omitempty"`
	// CommitSHA is the exact project commit the run executed, stamped after the project sync, so
	// the record names the content that ran rather than a branch that has since moved.
	CommitSHA string `json:"commit_sha,omitempty"`
	// DryRun reports the run executed in its tool's no-change mode, so a preview cannot later be
	// presented as the change itself.
	DryRun bool `json:"dry_run,omitempty"`
	// DryRunScans is what the gate read of the dry run before judging it, one entry per scan: the
	// scanner and its version, the files it examined, what it found running work for real, what it
	// could not read, and the classification that followed. Without it a dry run that changed hosts,
	// or ran a program while it planned, committed the same record as a preview that changed
	// nothing, so the one receipt meant to tell them apart said "dry run" over real work. Absent
	// for any run the gate did not scan, which reduces to the bytes it always did.
	DryRunScans []run.DryRunScan `json:"dry_run_scans,omitempty"`
	// PolicyNotes are the warnings a Rego policy set to warn: note recorded on the run instead of
	// holding it, each naming the policy, its messages, and its bundle. A run that went ahead past a
	// warning carries what it was warned about into the chain, so a receipt shows the warning beside
	// the rule set that let the run through. Absent for a run nothing noted, which reduces to the
	// bytes it always did.
	PolicyNotes []string `json:"policy_notes,omitempty"`
	// InventoryCheck is the cross-check an Ansible run against a natively resolved inventory made
	// before it executed: the ansible-core that read the inventory and the digests both engines
	// agreed on, or the differences that refused the run. Absent for every other run, which reduces
	// to the bytes it always did.
	InventoryCheck *run.InventoryCheck `json:"inventory_check,omitempty"`
	// ResolvedHosts are the hosts a dynamic inventory source resolved to when the run executed. A
	// dynamic source resolves against live systems by nature, so what it reached is recorded here
	// rather than bound at approval. Absent for every other run, which reduces to the bytes it always
	// did.
	ResolvedHosts []string `json:"resolved_hosts,omitempty"`
	// PolicySet is the approval rule set that was in force when this run was submitted: a digest, how
	// many rules it covers, and how those rules read. Without it the record could show what a gate
	// stopped and never that nothing should have stopped a run that went straight through, so a rule
	// deleted shortly beforehand left no trace. Absent on a run submitted before this was recorded.
	PolicySet *run.PolicySet `json:"policy_set,omitempty"`
	// Hosts are the per-host outcomes, sorted by host.
	Hosts []RecordHost `json:"hosts,omitempty"`
	// Tasks are the per-task durations, sorted by task.
	Tasks []RecordTask `json:"tasks,omitempty"`
	// Children are the shards or pipeline steps this run coordinated, empty for an ordinary run.
	//
	// A coordinator executes nothing itself, so its own log, hosts, and tasks are empty and the
	// record committed for a five-step pipeline said nothing whatever about the five executions. It
	// carried the approved graph through the spec digest and a terminal status, and log_sha256 of
	// nothing. The children never reached the chain either, because their own outcome commit is
	// skipped precisely so it can be rolled up here, so a step that failed under continue-on-failure
	// left no record anywhere. Each child's log digest is included, which is what lets a reader hold
	// the stored output of any one step against the receipt.
	Children []RecordChild `json:"children,omitempty"`
	// Initiator is the identity evidence of an agent-initiated run, committed with what it did:
	// which agent asked, the account it is bound to, and who provisioned its token. Who approved it
	// and how separation of duties was evaluated are committed by each decision entry. Absent on
	// every run an agent did not ask for, which reduces to the bytes it always did.
	Initiator *run.Initiator `json:"initiator,omitempty"`
	// Oversize is set only on a summary, the form a record too large to disclose whole is committed
	// and disclosed in, and names the full record it stands in for. Body never sets it.
	Oversize *Oversize `json:"oversize,omitempty"`
}

// RecordChild is one shard or pipeline step rolled into its coordinator's outcome.
type RecordChild struct {
	// RunID is the child's run id.
	RunID string `json:"run_id"`
	// Name is the step's name, empty for a shard, which is identified by its index instead.
	Name string `json:"name,omitempty"`
	// Index is the child's position: the step index for a pipeline, the shard index for a split.
	Index *int `json:"index,omitempty"`
	// Attempt is which try this run was, so a retried step is distinguishable from its predecessor.
	Attempt int `json:"attempt,omitempty"`
	// Status is the terminal status the child reached.
	Status string `json:"status"`
	// ExitCode is the child's exit code, null when it never produced one.
	ExitCode *int `json:"exit_code"`
	// LogSHA256 digests the child's captured output, so its stored log can be held against this.
	LogSHA256 string `json:"log_sha256,omitempty"`
	// SpecDigest is the child's spec digest, the value the RELEASE entry that released a step names,
	// so a reader holds the step that ran to the step a decision released. It is present only when
	// the child's row carries a spec seal, so a coordinator finished before seals existed rebuilds to
	// the bytes the chain committed for it.
	SpecDigest string `json:"spec_digest,omitempty"`
	// OutputsDigest is the digest of the values the child published for the steps after it, taken
	// over their redacted canonical form the way a spec digest is, so a value that looks like a
	// secret is never the input to a digest anybody is shown. It is present only when the child's
	// row carries a result seal, which only a process holding the binding key writes, so a
	// coordinator finished before seals existed rebuilds to the bytes the chain committed for it.
	OutputsDigest string `json:"outputs_digest,omitempty"`
	// PinnedCommit is the commit an approved workflow's step was held to, and BranchTip the commit the
	// project's branch held when the step synced, so a reader sees whether newer code was left out.
	// The tip is present only on a step that recorded one, and the pin only beside a tip or an
	// approval age, so a coordinator finished before either was recorded rebuilds to the bytes the
	// chain committed for it.
	PinnedCommit string `json:"pinned_commit,omitempty"`
	BranchTip    string `json:"branch_tip,omitempty"`
	// ApprovalAge is the approval age check the step made, present only on the first step an approval
	// released.
	ApprovalAge *RecordApprovalAge `json:"approval_age,omitempty"`
}

// RecordApprovalAge is the approval age check of a workflow step as an outcome discloses it: the
// time the approval was given, the time the step started, and the limit between them.
type RecordApprovalAge struct {
	// ApprovedAt is when the approval that released the step was given.
	ApprovedAt time.Time `json:"approved_at"`
	// StartedAt is when the step started, which is what the approval's age was counted to.
	StartedAt *time.Time `json:"started_at,omitempty"`
	// LimitHours is the project's limit when the step started, in hours.
	LimitHours int `json:"limit_hours"`
}

// RecordHost is one host's result in a run, the counts an auditor reads.
type RecordHost struct {
	// Host is the target host.
	Host string `json:"host"`
	// Worst is the most severe outcome the host reached.
	Worst string `json:"worst"`
	// OK, Changed, Failures, Unreachable, and Skipped are the per-outcome task counts.
	OK          int `json:"ok"`
	Changed     int `json:"changed"`
	Failures    int `json:"failures"`
	Unreachable int `json:"unreachable"`
	Skipped     int `json:"skipped"`
}

// RecordTask is one task's wall-clock cost in a run.
type RecordTask struct {
	// Task is the task name.
	Task string `json:"task"`
	// Milliseconds is the task's summed wall-clock time across its occurrences. The record keeps
	// integer milliseconds because the LoomSeal JCS profile refuses fractional numbers, so a float
	// here would make the record unsignable.
	Milliseconds int64 `json:"ms"`
}

// Commit records a finished run's outcome as a tamper-evident chain entry, so the chain commits not
// only what was asked of the run but what it did. committer names the process that observed the run
// finish, a system actor acting on behalf of whoever fired the run. now reads the time the entry
// claims for the outcome; a nil function falls back to time.Now. The dispatcher passes its own clock
// so a seeded demo run's outcome entry carries the same past instant its record does. The caller
// decides when to call this; Commit assumes the run is terminal and its evidence is in store.
func Commit(ctx context.Context, audits audit.Store, store run.Store, r *run.Run, committer string, now func() time.Time) error {
	body, err := Body(ctx, store, r)
	if err != nil {
		return err
	}
	// Committed under the exact form, over the bytes a receipt will disclose, so any LoomSeal
	// verifier checks the outcome without this product's redaction rules.
	committed, err := Committed(body)
	if err != nil {
		return err
	}
	digest, nonce, err := audit.ExactDigestOf(committed)
	if err != nil {
		return err
	}
	if now == nil {
		now = time.Now
	}
	entry := &audit.Entry{
		ID: audit.NewID(), At: now(),
		Actor: committer, ActorType: "system", OnBehalfOf: r.Actor,
		Method: audit.MethodRun, Path: "/runs/" + r.ID + "/outcome/" + string(r.Status),
		ContentDigest: digest, Nonce: nonce,
	}
	return audits.Append(ctx, entry)
}

// Body assembles the canonical outcome record for r and returns its JSON. The host and task
// summaries are read from the store, where they were written before the run finished, and the log is
// streamed to a digest so a large run is not held in memory. It is exported so a verifier can rebuild
// the same bytes and confirm they commit to the digest the chain holds.
func Body(ctx context.Context, store run.Store, r *run.Run) ([]byte, error) {
	logSHA, err := logDigest(ctx, store, r.ID)
	if err != nil {
		return nil, err
	}
	hosts, err := store.RunHostSummaries(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	tasks, err := store.RunTaskSummaries(ctx, r.ID)
	if err != nil {
		return nil, err
	}

	specDigest, err := SpecDigest(r)
	if err != nil {
		return nil, err
	}
	out := Record{
		RunID: r.ID, Status: string(r.Status), ExitCode: r.ExitCode, Error: r.Error,
		Tool: r.Tool, Playbook: r.Playbook, Inventory: r.Inventory, Image: r.Image,
		StartedAt: utcOrNil(r.StartedAt), EndedAt: utcOrNil(r.EndedAt), LogSHA256: logSHA,
		SpecDigest: specDigest, CommitSHA: r.CommitSHA, DryRun: r.DryRun, PolicySet: r.PolicySet,
		DryRunScans: r.DryRunScans, PolicyNotes: r.PolicyNotes, InventoryCheck: r.InventoryCheck,
		ImageDigest: r.ImageDigest, ResolvedHosts: r.ResolvedHosts,
		Initiator: r.Initiator,
	}
	for _, h := range hosts {
		out.Hosts = append(out.Hosts, RecordHost{
			Host: h.Host, Worst: h.Worst, OK: h.OK, Changed: h.Changed,
			Failures: h.Failures, Unreachable: h.Unreachable, Skipped: h.Skipped,
		})
	}
	sort.Slice(out.Hosts, func(i, j int) bool { return out.Hosts[i].Host < out.Hosts[j].Host })
	for _, t := range tasks {
		out.Tasks = append(out.Tasks, RecordTask{Task: t.Task, Milliseconds: int64(math.Round(t.Seconds * 1000))})
	}
	sort.Slice(out.Tasks, func(i, j int) bool { return out.Tasks[i].Task < out.Tasks[j].Task })

	children, err := childRecords(ctx, store, r)
	if err != nil {
		return nil, err
	}
	out.Children = children

	return json.Marshal(out)
}

// utcOrNil normalizes a timestamp to UTC, keeping nil as nil.
//
// The record has to reduce to the same bytes whichever copy of the run it is built from. A run in
// memory carries the server's local offset, and the store writes and reads every timestamp as UTC,
// so a record built at commit time and the same record rebuilt from the stored run differed by an
// offset on every install outside UTC. The digest is over these bytes, so the receipt that discloses
// the outcome reported it as not matching the chain: the flagship artifact failed to verify
// everywhere except one time zone, and every test built its timestamps in that zone.
func utcOrNil(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// logDigest streams a run's log in order and returns the hex SHA-256 of its bytes. Paging keeps the
// memory bounded for a run whose log is large, and the ordering is the store's own log sequence.
func logDigest(ctx context.Context, store run.Store, runID string) (string, error) {
	h := sha256.New()
	var after int64
	for {
		chunks, err := store.LogAfter(ctx, runID, after, logDigestPage)
		if err != nil {
			return "", err
		}
		if len(chunks) == 0 {
			break
		}
		for _, c := range chunks {
			h.Write(c.Data)
			after = c.Seq
		}
		if len(chunks) < logDigestPage {
			break
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// varsDigest returns the disclosed digest of a set of vars, a run's outputs or a step's inputs: the
// unkeyed digest of their redacted canonical form, the way a spec digest is taken. Nil and empty
// digest the same, since a store round trip does not keep that difference.
func varsDigest(vars map[string]any) (string, error) {
	if vars == nil {
		vars = map[string]any{}
	}
	raw, err := json.Marshal(vars)
	if err != nil {
		return "", err
	}
	body, err := audit.CanonicalRedacted(raw)
	if err != nil {
		return "", err
	}
	return audit.UnkeyedDigestOfReduced(body), nil
}

// Parse decodes a disclosed outcome body, the JSON Body produces, so a verifier can read what a run
// did after confirming the body matches the digest the chain committed.
//
// A member is read by its exact name. encoding/json matches a JSON member to a struct field
// case-insensitively, so a body carrying both status and Status would decode the case variant into
// the Status field a reader of the verdict summary never sees. The body is rejected when it carries
// two members that differ only in letter case, at any object level, so what the summary reads is what
// the body says.
func Parse(body []byte) (Record, error) {
	var tree any
	if err := json.Unmarshal(body, &tree); err != nil {
		return Record{}, err
	}
	if err := rejectCaseVariantKeys(tree); err != nil {
		return Record{}, err
	}
	var rec Record
	err := json.Unmarshal(body, &rec)
	return rec, err
}

// rejectCaseVariantKeys refuses an object that carries two members equal under ASCII case folding,
// at any level, since a case-insensitive struct decode would fold them onto one field and read the
// one that appears last rather than the exact member a reader sees.
func rejectCaseVariantKeys(v any) error {
	switch t := v.(type) {
	case map[string]any:
		folded := make(map[string]string, len(t))
		for k := range t {
			lower := strings.ToLower(k)
			if other, seen := folded[lower]; seen {
				return fmt.Errorf("outcome body carries members %q and %q, which differ only in case",
					other, k)
			}
			folded[lower] = k
		}
		for _, child := range t {
			if err := rejectCaseVariantKeys(child); err != nil {
				return err
			}
		}
	case []any:
		for _, child := range t {
			if err := rejectCaseVariantKeys(child); err != nil {
				return err
			}
		}
	}
	return nil
}

// childRecords assembles the shards or pipeline steps a coordinator ran, newest attempt included, so
// its outcome says what actually executed rather than only that the graph was approved.
//
// A run is either a split or a pipeline, never both, so one of the two reads comes back empty. Order
// is by index then attempt then id, fixed rather than incidental, because the record is hashed into
// the chain and two orderings of the same runs would produce two digests for one history.
func childRecords(ctx context.Context, store run.Store, r *run.Run) ([]RecordChild, error) {
	if r.ParentID != nil {
		return nil, nil
	}
	shards, err := store.Shards(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	steps, err := store.Steps(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	kids := append(append([]*run.Run(nil), shards...), steps...)
	if len(kids) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(kids))
	out := make([]RecordChild, 0, len(kids))
	for _, c := range kids {
		if c == nil || seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		logSHA, err := logDigest(ctx, store, c.ID)
		if err != nil {
			return nil, err
		}
		index := c.StepIndex
		if index == nil {
			index = c.ShardIndex
		}
		var specDigest, outputsDigest string
		if c.SpecSeal != "" {
			if specDigest, err = SpecDigest(c); err != nil {
				return nil, err
			}
		}
		if c.ResultSeal != "" {
			if outputsDigest, err = varsDigest(c.Outputs); err != nil {
				return nil, err
			}
		}
		var pinned string
		if c.BranchTip != "" || c.ApprovalAge != nil {
			pinned = c.PinnedCommit
		}
		var age *RecordApprovalAge
		if c.ApprovalAge != nil {
			age = &RecordApprovalAge{ApprovedAt: c.ApprovalAge.ApprovedAt.UTC(),
				StartedAt: utcOrNil(c.StartedAt), LimitHours: c.ApprovalAge.LimitHours}
		}
		out = append(out, RecordChild{
			RunID: c.ID, Name: c.StepName, Index: index, Attempt: c.Attempt,
			Status: string(c.Status), ExitCode: c.ExitCode, LogSHA256: logSHA,
			SpecDigest: specDigest, OutputsDigest: outputsDigest,
			PinnedCommit: pinned, BranchTip: c.BranchTip, ApprovalAge: age,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		ai, bi := -1, -1
		if a.Index != nil {
			ai = *a.Index
		}
		if b.Index != nil {
			bi = *b.Index
		}
		if ai != bi {
			return ai < bi
		}
		if a.Attempt != b.Attempt {
			return a.Attempt < b.Attempt
		}
		return a.RunID < b.RunID
	})
	return out, nil
}
