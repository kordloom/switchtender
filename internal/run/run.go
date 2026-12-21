// Package run holds the SwitchTender run domain model and its persistence interface.
// A run records one execution of an engine (playbook) against a manifest (inventory).
package run

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kordloom/switchtender/internal/idgen"
)

// Status is the lifecycle state of a run.
type Status string

const (
	// StatusPending means the run is accepted but not yet started.
	StatusPending Status = "pending"
	// StatusRunning means the run is executing.
	StatusRunning Status = "running"
	// StatusSucceeded means the run finished with a zero exit code and did the work it claimed.
	StatusSucceeded Status = "succeeded"
	// StatusFailed means the run finished with a non-zero exit code, could not start, or exited
	// zero without doing anything. Ansible exits zero when a host pattern matches nothing, so a
	// clean exit alone is not a success.
	StatusFailed Status = "failed"
	// StatusCanceled means the run was stopped before completion.
	StatusCanceled Status = "canceled"
	// StatusInterrupted means the run was abandoned when the server stopped and cannot resume.
	StatusInterrupted Status = "interrupted"
	// StatusPendingApproval means the run is held and cannot be claimed until an approver releases it.
	StatusPendingApproval Status = "pending_approval"
	// StatusRejected means an approver denied the run, so it never executed.
	StatusRejected Status = "rejected"
)

// Stored statuses are how a database keeps two states that read as pending_approval. A release
// that predates them reads each as a status it does not know, so it neither approves nor sweeps
// the run, and the state waits for a release that understands it.
const (
	// StoredParked is a workflow parked at an approval step: started, holding no lease, waiting
	// for a person. A release from before approval steps reads pending_approval on a workflow as
	// one held before it started, and approving it there would start it again from its first step.
	StoredParked = "parked"
	// StoredDeciding is a held run or an approval step that a decision has claimed and not yet
	// settled. An earlier release would decide it again, or cancel it under the decision.
	StoredDeciding = "deciding"
)

// StatusFromStored returns the status a stored value reads as: pending_approval for a parked
// workflow and for a claimed decision, and the value itself for everything else.
func StatusFromStored(stored string) Status {
	switch stored {
	case StoredParked, StoredDeciding:
		return StatusPendingApproval
	}
	return Status(stored)
}

const (
	// KindSplit marks a parent run whose children are inventory shards.
	KindSplit = "split"
	// KindPipeline marks a parent run whose children are pipeline steps.
	KindPipeline = "pipeline"
	// KindApproval marks the child of a pipeline that records one approval step: the request, then
	// the decision. It executes nothing, so no claim ever takes it, and it waits in pending_approval
	// until an approver decides it or its timeout passes.
	KindApproval = "approval"
	// KindSkippedFire marks the run-shaped notice of a schedule fire that started nothing because its
	// inventory matched no hosts. It exists only to be announced to notification targets and is never
	// stored, so no run in a store carries it.
	KindSkippedFire = "skipped_fire"
)

const (
	// ToolAnsible runs an Ansible playbook against an inventory. It is the default when Tool is empty.
	ToolAnsible = "ansible"
	// ToolBash runs a shell script with bash. The script text is carried in Command.
	ToolBash = "bash"
	// ToolTerraform runs Terraform in a working directory. The directory is carried in Command.
	ToolTerraform = "terraform"
	// ToolOpenTofu runs OpenTofu in a working directory, exactly like the Terraform tool but with
	// the tofu binary. The directory is carried in Command.
	ToolOpenTofu = "opentofu"
	// ToolPython runs a Python script. The script text is carried in Command.
	ToolPython = "python"
	// ToolPowerShell runs a PowerShell script with pwsh. The script text is carried in Command.
	ToolPowerShell = "powershell"
	// ToolGo runs a Go program. The source text is carried in Command.
	ToolGo = "go"
)

// NormalizeTool maps an empty tool to the Ansible default and otherwise returns tool unchanged.
func NormalizeTool(tool string) string {
	if tool == "" {
		return ToolAnsible
	}
	return tool
}

// BuiltinTools returns every compiled-in execution tool, in declaration order. It is the one
// statement of the set: validation gates on it here, and roundhouse classifies and dispatches from
// it, so a tool added to the product cannot pass submission while the executor has never heard of
// it. A guard test in roundhouse walks this set against the dispatcher.
func BuiltinTools() []string {
	return []string{ToolAnsible, ToolBash, ToolTerraform, ToolOpenTofu, ToolPython,
		ToolPowerShell, ToolGo}
}

// IsBuiltinTool reports whether tool names a compiled-in execution tool, after normalization.
func IsBuiltinTool(tool string) bool {
	return builtinTool(tool)
}

// builtinTool reports whether tool is one of the compiled-in execution tools.
func builtinTool(tool string) bool {
	normalized := NormalizeTool(tool)
	for _, t := range BuiltinTools() {
		if normalized == t {
			return true
		}
	}
	return false
}

// extraTools holds tool names added by an extension so ValidTool accepts them alongside the
// built-ins. Registration happens at startup, before runs are accepted, so reads during serving
// need no lock, matching how secretsource registers a new engine. A registered tool takes its
// input from Command, like every non-Ansible built-in.
var extraTools = map[string]bool{}

// RegisterTool records an execution tool name added by an extension so ValidTool accepts it. Pair it
// with a runner in the execution layer. It panics on an empty, duplicate, or built-in name, which is
// a programming error caught at startup.
func RegisterTool(name string) {
	if name == "" {
		panic("run: cannot register an empty tool name")
	}
	if builtinTool(name) || extraTools[NormalizeTool(name)] {
		panic("run: duplicate tool " + name)
	}
	extraTools[NormalizeTool(name)] = true
}

// ValidTool reports whether tool names a supported execution tool, built-in or registered. Empty is
// valid and means Ansible.
func ValidTool(tool string) bool {
	return builtinTool(tool) || extraTools[NormalizeTool(tool)]
}

// ExtraToolNames returns the registered extension tool names, sorted, so the UI can offer them
// beside the built-ins. Registration is startup-only, so reads while serving need no lock.
func ExtraToolNames() []string {
	names := make([]string, 0, len(extraTools))
	for name := range extraTools {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// AllStatuses returns every declared run status, in declaration order. It is the enumerator the
// guards derive from: the SQL predicates in the stores restate the terminal rule as text, and each
// guard walks this set so a status added to the type forces a decision at every restatement. A
// source-scan test pins this list to the const block above, so it cannot itself drift.
func AllStatuses() []Status {
	return []Status{StatusPending, StatusRunning, StatusSucceeded, StatusFailed, StatusCanceled,
		StatusInterrupted, StatusPendingApproval, StatusRejected}
}

// Terminal reports whether the status is a final state.
func (s Status) Terminal() bool {
	switch s {
	case StatusSucceeded, StatusFailed, StatusCanceled, StatusInterrupted, StatusRejected:
		return true
	default:
		return false
	}
}

// Run is a single execution of a playbook against an inventory.
type Run struct {
	// ID is the unique run identifier.
	ID string `json:"id"`
	// Playbook is the path to the Ansible playbook to execute. Used by the Ansible tool.
	Playbook string `json:"playbook"`
	// Inventory is the path to the Ansible inventory to target.
	Inventory string `json:"inventory"`
	// Tool selects the execution engine: ansible, bash, terraform, opentofu, python, powershell, or go. Empty means ansible.
	Tool string `json:"tool,omitempty"`
	// Command carries the tool's primary input for non-Ansible tools: the script for bash and python,
	// the working directory for terraform. Ignored by the Ansible tool.
	Command string `json:"command,omitempty"`
	// DryRun runs the tool in its no-change mode: ansible --check, terraform plan, a syntax check for
	// bash and python.
	DryRun bool `json:"dry_run,omitempty"`
	// DryRunScans records each read the gate made of what this run's dry run executes: an Ansible
	// playbook read for what sets check_mode to anything but true, or a Terraform or OpenTofu
	// configuration read for external data sources, with what the read examined, found, and could
	// not read. A dry run any scan found something in, or could not read in full, is not change
	// free: it is matched, graded, and shown as the real change it may be. A pipeline records its
	// steps' scans, each named by its step. Empty for a run the gate never scanned.
	DryRunScans []DryRunScan `json:"dry_run_scans,omitempty"`
	// HoldNote says why the gate held a dry run that the rule holding it would otherwise have let
	// through, and what would change that: the scan did not show it to be change free, and the rule
	// exempts only a dry run that is. Empty for every other run.
	HoldNote string `json:"hold_note,omitempty"`
	// Status is the current lifecycle state.
	Status Status `json:"status"`
	// ExitCode is the process exit code, set once the run reaches a terminal state.
	ExitCode *int `json:"exit_code,omitempty"`
	// Error holds a failure detail when the run could not start.
	Error string `json:"error,omitempty"`
	// Warning explains a degradation the run survived, such as event capture being unavailable, so
	// a run that finished green but has nothing to show says why instead of looking mysteriously
	// empty. It never changes the run's status.
	Warning string `json:"warning,omitempty"`
	// CreatedAt is when the run was accepted.
	CreatedAt time.Time `json:"created_at"`
	// StartedAt is when execution began.
	StartedAt *time.Time `json:"started_at,omitempty"`
	// EndedAt is when execution finished.
	EndedAt *time.Time `json:"ended_at,omitempty"`
	// ParentID links a shard run to its parent split run.
	ParentID *string `json:"parent_id,omitempty"`
	// ShardIndex is this shard's position within the split, zero based.
	ShardIndex *int `json:"shard_index,omitempty"`
	// ShardCount is the total number of shards in the split.
	ShardCount *int `json:"shard_count,omitempty"`
	// Limit restricts execution to a host pattern, used to target a shard's hosts.
	Limit string `json:"limit,omitempty"`
	// Tags runs only Ansible plays and tasks carrying one of these tags. Ignored by other tools.
	Tags []string `json:"tags,omitempty"`
	// SkipTags skips Ansible plays and tasks carrying one of these tags. Ignored by other tools.
	SkipTags []string `json:"skip_tags,omitempty"`
	// Verbosity raises Ansible logging from 0 to 4, for debugging a run without editing the playbook.
	Verbosity int `json:"verbosity,omitempty"`
	// Forks sets how many hosts Ansible addresses in parallel. Zero leaves Ansible's default.
	Forks int `json:"forks,omitempty"`
	// DiffMode shows the before-and-after of every Ansible file and template change.
	DiffMode bool `json:"diff_mode,omitempty"`
	// UseFactCache serves the facts earlier runs gathered for these hosts to this Ansible run through
	// Ansible's jsonfile fact cache, and keeps what this run gathers for the runs after it. Cached
	// facts are kept per stored inventory host, so it does nothing for a run with no InventoryID.
	UseFactCache bool `json:"use_fact_cache,omitempty"`
	// FactCacheTimeout is how many seconds a host's cached facts stay fresh enough to serve. Zero
	// serves them however old they are.
	FactCacheTimeout int `json:"fact_cache_timeout,omitempty"`
	// Kind distinguishes a plain run from a split or pipeline parent. Empty means a plain run.
	Kind string `json:"kind,omitempty"`
	// RetryOf links a split created by a failed shard retry back to the run it retries.
	RetryOf *string `json:"retry_of,omitempty"`
	// Steps is the step graph when this run is a pipeline parent. It is stored so a pipeline held
	// for approval can be executed after a restart, and so a finished pipeline can still show the
	// shape it ran, including the dependencies that the child runs alone do not record.
	Steps []PipelineStep `json:"steps,omitempty"`
	// StepName is the step name when this run is a pipeline step.
	StepName string `json:"step_name,omitempty"`
	// StepIndex is the step order when this run is a pipeline step.
	StepIndex *int `json:"step_index,omitempty"`
	// Attempt is the retry attempt number for a pipeline step run, zero for the first try.
	Attempt int `json:"attempt,omitempty"`
	// ExtraVars are the variables injected into the run, for a pipeline step the merged outputs
	// of the steps it depends on.
	ExtraVars map[string]any `json:"extra_vars,omitempty"`
	// SealedNames names the variables whose values were supplied as secret survey answers, sorted. It
	// records that an answer was supplied, never the answer, so it is safe in every read, receipt,
	// and export.
	SealedNames []string `json:"sealed_vars,omitempty"`
	// SealedVars maps each name in SealedNames to its answer sealed with the credential key. It is
	// opened only by the executor, inside the execution that uses it, and merged over ExtraVars there.
	// The json:"-" tag keeps the ciphertext out of every API response, bundle, SIEM forward, relay
	// read, and evidence document. A store writes it once and keeps it until the run is purged.
	SealedVars map[string]string `json:"-"`
	// SealedDigests binds each sealed answer by a digest of its ciphertext, sorted by variable. It is
	// fixed when the run is created and a store keeps it as written, so the run's spec, and with it
	// an approval, covers exactly which sealed answer will be opened, and the executor refuses one
	// whose ciphertext no longer matches. A digest of ciphertext says nothing about the answer, so it
	// is safe in every read. A run created before digests existed carries none, which leaves its
	// spec, and every receipt already issued for it, as it was.
	SealedDigests []SealedDigest `json:"sealed_var_digests,omitempty"`
	// Outputs are the values the playbook published with set_stats for downstream steps.
	Outputs map[string]any `json:"outputs,omitempty"`
	// ClaimedBy names the process that leased this run for execution, empty while queued.
	ClaimedBy string `json:"claimed_by,omitempty"`
	// ClaimedAt is when the lease was taken or last renewed.
	ClaimedAt *time.Time `json:"claimed_at,omitempty"`
	// ClaimSecret is the per-claim capability minted when a worker leases the run. It authorizes the
	// reports that worker makes back over the relay, where every worker presents the same shared
	// token and the lease name alone is not proof. The json:"-" tag is load-bearing: it keeps the
	// secret out of the relay's own run reads, every bundle, every SIEM forward, and every evidence
	// document, so a worker cannot read it back the way it can read the lease name. A fresh claim
	// mints a new one and a reclaim clears it, so a report minted against a stale claim no longer
	// verifies. It is not derived from anything a worker supplies.
	ClaimSecret string `json:"-"`
	// CancelRequested asks whichever process holds the run to stop it.
	CancelRequested bool `json:"cancel_requested,omitempty"`
	// CredentialIDs names the stored credentials materialized for this run.
	CredentialIDs []string `json:"credential_ids,omitempty"`
	// ProjectID names the git project the playbook and inventory paths resolve inside.
	ProjectID string `json:"project_id,omitempty"`
	// CommitSHA is the exact commit the run executed, stamped after the project sync.
	CommitSHA string `json:"commit_sha,omitempty"`
	// PolicySet describes the approval rules that were in force when this run was submitted. It is
	// recorded on every run, gated or not, because the boundary could otherwise only prove what it
	// stopped: for a run nothing stopped, "no rule applied" and "there were no rules" left the same
	// trace, so a gate deleted shortly before a change was invisible afterward. Nil on a run submitted
	// before this was recorded.
	PolicySet *PolicySet `json:"policy_set,omitempty"`
	// PinnedCommit is the commit this run is only allowed to execute. It is set when a run stands in
	// for work already judged at a known revision: the apply a plan gate proposes, whose plan the
	// approver read, any git-backed run held for approval, pinned when it is held, and any run a
	// rule graded by reading its playbook or configuration, pinned to the commit the gate read.
	// Releasing different code would be a substitution nothing in the record shows. The executor
	// compares it against what the project sync produced and refuses a mismatch. A run only a rule
	// graded, and a step of a workflow an approval covers, execute this commit even after the branch
	// moves on, and are refused once the commit has left the branch. Any other pinned run is refused
	// once the branch holds another commit. Empty on
	// a run no approval and no such rule judged, which runs whatever the branch holds.
	PinnedCommit string `json:"pinned_commit,omitempty"`
	// PinnedByGate reports that PinnedCommit was set only by the gate grading this run, and that no
	// approval, plan, or review binds it. A rerun or relaunch drops such a pin, so it is graded and
	// pinned again at the commit the branch holds then. A pin an approval binds is carried.
	PinnedByGate bool `json:"pinned_by_gate,omitempty"`
	// BranchTip is the commit the project's branch held when a step of an approved workflow synced,
	// stamped beside CommitSHA. The step runs PinnedCommit however far the branch has moved, so the
	// two together say whether newer code was left out, and a step refused because the branch no
	// longer holds its commit says what the branch held instead. Empty on every other run.
	BranchTip string `json:"branch_tip,omitempty"`
	// ApprovalAge records the approval age check made when this step was the first its approval
	// released, whether the step passed it or was refused. Nil on a step no approval released, on one
	// that followed a step that had already used the approval, and under a project with no limit.
	ApprovalAge *ApprovalAge `json:"approval_age,omitempty"`
	// GitRef is the git reference the project sync fetches this run's commit from instead of the
	// project's branch, such as refs/pull/12/head for a GitHub pull request or
	// refs/merge-requests/12/head for a GitLab merge request. It is how a review plan runs the
	// commit a pull request proposes, which is on no branch the project tracks. It is always paired
	// with PinnedCommit, so a ref that moved after the webhook named its head refuses to execute
	// rather than planning code nobody asked about. Empty on every ordinary run.
	GitRef string `json:"git_ref,omitempty"`
	// InventoryID names a stored inventory materialized for this run instead of a file path.
	InventoryID string `json:"inventory_id,omitempty"`
	// InventoryResolution records the hosts a smart or constructed inventory resolved to when this
	// run was launched, and the input inventories they came from. A composed inventory is evaluated
	// at launch rather than stored, so without this the evidence could name the inventory but never
	// the machines it stood for at that moment. Execution is held to this set, so a host added to an
	// input afterward is not reached by a run approved before it existed. Nil for every other run.
	InventoryResolution *InventoryResolution `json:"inventory_resolution,omitempty"`
	// InventoryCheck records the cross-check an Ansible run against a natively resolved inventory
	// made just before it executed: the ansible-core that read the inventory, the digests both
	// engines agreed on, or the differences that refused the run. It is stamped at execution and is
	// not part of the spec an approver decides on. Nil for every other run.
	InventoryCheck *InventoryCheck `json:"inventory_check,omitempty"`
	// InventorySnapshot records the stored inventory this run executes against, materialized when the
	// run was submitted: the digest of the sealed content, a digest of the content with its secrets
	// masked, and the hosts it names. It is part of the spec an approver decides on, and the run
	// executes that snapshot rather than whatever the store holds when it is claimed. A composed
	// inventory's snapshot holds the result it resolved to, its hosts with their variables, so the run
	// reads no input again. Nil for a run that targets no stored inventory.
	InventorySnapshot *InventorySnapshot `json:"inventory_snapshot,omitempty"`
	// InventorySealed is the materialized inventory content, sealed with the server's key, while the
	// run waits. It is never serialized, written once when the run is created, and wiped when the run
	// ends.
	InventorySealed string `json:"-"`
	// ResolvedHosts are the hosts a dynamic inventory source resolved to when this run executed. A
	// dynamic source resolves against live systems by nature, so its hosts are recorded with the
	// outcome rather than bound at approval. Empty for every other run.
	ResolvedHosts []string `json:"resolved_hosts,omitempty"`
	// OrgID is the owning organization stamped from the submitting actor at creation. It is what
	// scopes a run that references no stored object: an inline script, a proposed run, or a
	// terraform working directory names no project, inventory, or credential, so there is nothing
	// for the per-object grant check to filter on and the run would otherwise be readable, cancelable,
	// and approvable across every tenant. The run-scoped authorizer treats an objectless run as owned
	// by this org, so a caller outside it who holds no grant on any object the run references is
	// denied. Empty for a run created outside an actor's request, such as a seeded demo run.
	OrgID string `json:"org_id,omitempty"`
	// Queue restricts execution to workers serving this queue. Empty runs on the default pool.
	Queue string `json:"queue,omitempty"`
	// Image names a container image the run executes inside, its execution environment. The image in
	// force, the run's own, then its template's, then its project's, then the server default, is
	// resolved and pinned here when the run is submitted, so an approval covers the container the run
	// will execute in. When the registry answered at submission the reference carries the digest the
	// tag resolved to, and the run executes by that digest.
	Image string `json:"image,omitempty"`
	// PathsByAdmin records that an admin acting in person named this run's paths, the playbook and
	// inventory or the Terraform or OpenTofu directory of a run with no project. Below admin, a path a
	// run named is never mounted into an execution image, so the executor refuses such a mount on a
	// run without it. It is decided by the server from the caller, bound to the paths it was decided
	// for, and copied from the stored row by a relaunch, a split child, and a callback.
	PathsByAdmin bool `json:"paths_by_admin,omitempty"`
	// PullCredentialID names a registry credential for pulling a private Image. Empty for public.
	PullCredentialID string `json:"pull_credential_id,omitempty"`
	// ImageDigest is the digest of the image the container runtime actually pulled and ran, recorded
	// when the run executes. Empty for a run on the host.
	ImageDigest string `json:"image_digest,omitempty"`
	// ProposedFrom names the run this one was proposed from: the drift check a reconcile answers, or
	// the plan a gated terraform or opentofu apply carries out. A run carrying it was built by the
	// product rather than asked for directly, and it never passes through the plan gate again.
	ProposedFrom string `json:"proposed_from,omitempty"`
	// PlanDestroys is how many resources the plan behind a proposed apply said it would destroy, or
	// nil when no plan summary was read. It is evidence the grade reads: a plan is the one place a
	// terraform or opentofu change says what it removes, so the apply is graded from it rather than
	// from a command line that names only a directory.
	PlanDestroys *int `json:"plan_destroys,omitempty"`
	// PlanSHA256 is the hex SHA-256 of the sealed plan file a terraform or opentofu apply carries
	// out, as stored: the plan the plan gate saved for a gated apply, or the plan a drift check saved
	// for a reconcile. It is part of the spec an approver decides on, so an approval releases that
	// exact plan, and the apply runs the plan file rather than planning again. Empty for every other
	// run.
	PlanSHA256 string `json:"plan_sha256,omitempty"`
	// PlanSealed is the plan file the apply carries out, sealed with the server's key while the apply
	// waits. A plan file holds the values the configuration was planned with, sensitive ones
	// included, so it is never serialized, written once, and wiped when the run ends.
	PlanSealed string `json:"-"`
	// HeldByPolicy names the approval rule that held this run, as that rule was named when the hold
	// happened. It is recorded at the hold rather than looked up later, because a policy can be
	// renamed or deleted long before anyone reads the evidence, and "which rule stopped this
	// change" is the question a change-management review asks. Empty when nothing held the run.
	HeldByPolicy string `json:"held_by_policy,omitempty"`
	// ApprovalRequested records that this run's own submission asked for approval, through
	// require_approval or an AI proposal, on a Terraform or OpenTofu apply. Such a request is not held
	// itself, since approving it would release a plan made only when it ran. It is planned first, and
	// the apply its plan proposes is held carrying the saved plan, so the approver approves the plan
	// that applies. It is set when the run is submitted and never cleared. False for every other run.
	ApprovalRequested bool `json:"approval_requested,omitempty"`
	// RequireDistinctApprover refuses a decision on this run by the person who asked for it. It is
	// copied from the rule that held the run, at the moment of the hold, rather than read from the
	// rule when the decision is made: an admin who edits or deletes the rule afterward must not be
	// able to weaken a decision already pending, and an admin is who this control constrains.
	RequireDistinctApprover bool `json:"require_distinct_approver,omitempty"`
	// PolicyNotes are the warnings a Rego policy set to warn: note recorded on this run instead of
	// holding it, one entry per policy, each naming the policy, its messages, and its bundle the way
	// HeldByPolicy names a hold. They are recorded at submission whether or not anything holds the
	// run, and carried into its outcome record, so the evidence says what was flagged and that the
	// run went ahead. A pipeline records its steps' notes, each named by its step. Empty when no
	// policy noted anything.
	PolicyNotes []string `json:"policy_notes,omitempty"`
	// AuditReceipt is the seq:link of the chain entry that recorded the request which created this
	// run. The entry is written before the handler runs, at a path naming the template or the
	// collection rather than the run it goes on to create, so this is the only thing that ties a
	// run to the record of who asked for it. Empty for a run created outside a recorded request,
	// such as a seeded demo run.
	AuditReceipt string `json:"audit_receipt,omitempty"`
	// ApprovedSpecDigest is the digest of the run's spec at the moment an approver decided on it,
	// stamped when the decision chain entry commits the same value. It is taken over the redacted
	// spec, because the same value is disclosed in a receipt beside the spec it covers, so it is
	// the digest an auditor correlates against. Empty for a run that never needed a decision.
	ApprovedSpecDigest string `json:"approved_spec_digest,omitempty"`
	// ApprovedSpecBinding is what the executor actually holds an approved run to. It covers the
	// spec as written, with nothing redacted, so any change to what will execute moves it.
	//
	// It exists because the disclosed digest cannot do this job. Redaction is lossy by design: a
	// masked secret reads the same whatever it held, and a secret that opens a YAML entry or sits
	// inside a quoted string is masked to the end of that line or string, since a scalar there
	// needs no quotes to contain spaces and stopping at the first space left the rest of a
	// passphrase in the clear. That means two specs differing only inside what the mask took reduce
	// to the same bytes, so a run approved as one thing could be rewritten there and still match
	// the digest the approver released.
	//
	// It is never serialized. A hash over the unredacted spec is an offline guessing target for
	// anyone shown it: the redacted command tells them everything except the secret, so they can
	// grind candidates against this value. It reaches a relay worker on a header instead, the same
	// way the claim capability does.
	ApprovedSpecBinding string `json:"-"`
	// SpecSeal is the process's keyed seal over this row's spec binding, its governance fields, its
	// parent's binding, and the chain entries it derives from. The executor recomputes it before it
	// acts on the row and refuses on any difference, so a writer who can edit the database but does
	// not hold the key cannot mint one for a row it changed. Empty on a row written before sealing
	// or by a process without the key.
	//
	// It is never serialized, for the reason ApprovedSpecBinding is not: it is checked only inside
	// the process that minted it.
	SpecSeal string `json:"-"`
	// ResultSeal is the process's keyed seal over how a finished row ended, its status and the
	// digest of its outputs, written by the terminal write. A resumed workflow feeds forward only a
	// result whose seal verifies. Empty on a row that has not finished or was finished without the
	// key. It is never serialized, for the same reason as SpecSeal.
	ResultSeal string `json:"-"`
	// Intent is the plain-language request an AI turned into this proposed run. A run carrying it
	// was proposed from a description and is born held for approval, so an approver can judge the
	// generated run against what was asked before anything executes.
	Intent string `json:"intent,omitempty"`
	// Source names what fired the run: manual, api, template, schedule, rerun, reconcile, or
	// propose. Empty on runs recorded before provenance stamping.
	Source string `json:"source,omitempty"`
	// SourceID is the object behind Source: the template or schedule id, or the origin run for a
	// rerun.
	SourceID string `json:"source_id,omitempty"`
	// TemplateID is the job template this run executes, stamped by the server when a template is
	// launched directly, by a schedule, or by a trigger, and carried to every run derived from it:
	// shards, retries, reruns, pipeline steps, and a proposed apply. It is recorded at submit
	// rather than looked up from the schedule or trigger later, because a run identity token names
	// it and an edit to the schedule while the run waited would otherwise change which template the
	// token says ran. Empty for a run no template launched.
	TemplateID string `json:"template_id,omitempty"`
	// Actor is the authenticated user who fired the run, when the server knows one.
	Actor string `json:"actor,omitempty"`
	// ActorUserID is the account behind the credential that fired the run, empty for an unscoped
	// command-line token or an unattributed source. Actor is the credential's name, which differs
	// between a token and a browser session for the same person, so any rule about who a person is
	// compares this: separation of duties keyed on the name alone let the same person submit with a
	// token and approve in a browser.
	ActorUserID string `json:"actor_user_id,omitempty"`
	// Account is the username of the account the credential that requested the run is bound to: the
	// person behind a token or a browser session, or the account an agent's token acts for. A
	// policy's account criterion matches it, so it is carried to every run derived from the
	// request: a shard, a workflow step, and the apply a plan proposes copy it, and a retry, a
	// rerun, or a relaunch takes it from the request that asked for it. Empty when no account stands
	// behind the request, such as a schedule, a webhook, or a token bound to no account.
	Account string `json:"account,omitempty"`
	// ActorType is how the requesting actor authenticated, in the audit chain's vocabulary: agent
	// for an AI agent's token, session for a signed-in person, token for an owner-held API token,
	// cli for the command line, webhook for a trigger. Empty when the server does not know. It is
	// what lets a policy treat an agent's request differently from a person's.
	ActorType string `json:"actor_type,omitempty"`
	// RerunOf is the finished run whose spec this run replayed.
	RerunOf string `json:"rerun_of,omitempty"`
	// Labels are user-supplied key values for slicing runs: env, ticket, team.
	Labels map[string]string `json:"labels,omitempty"`
	// IdempotencyKey dedupes a submission. A retried submit carrying the same key returns the
	// original run instead of creating a second, so a dropped response or a client retry cannot
	// double-fire a run. Empty means no dedup. It is set from the Idempotency-Key request header and
	// is a server-side control field, not part of the run's public representation.
	IdempotencyKey string `json:"-"`
	// Timeout bounds how many seconds the run may execute before it is canceled and finalized failed.
	// It overrides the dispatcher's default cap. Zero uses the default, which may itself be off.
	Timeout int `json:"timeout,omitempty"`
	// Risk grades the run's blast radius for an approver. It is computed on read, never stored, so
	// it is nil unless a handler filled it in.
	Risk *Risk `json:"risk,omitempty"`
	// Reversibility grades whether the run can be taken back, beside the risk grade and for the
	// same reader. It is computed on read, never stored, so it is nil unless a handler filled it
	// in. An approver weighing a hold needs both: risk says how bad, this says whether there is a
	// second chance.
	Reversibility *Reversibility `json:"reversibility,omitempty"`
	// Notifications are per-run notification targets, copied from the launching template, that
	// receive this run's terminal state in addition to the server-wide channels.
	Notifications []NotifyTarget `json:"notifications,omitempty"`
	// Initiator is the identity evidence of an agent-initiated run: which agent asked, the account it
	// is bound to, and who provisioned its token. It is recorded from the agent's token when the run
	// is submitted and committed with the run's outcome. Nil for every run an agent did not ask for.
	Initiator *Initiator `json:"initiator,omitempty"`
	// RequireReason says a decision on this run must carry the approver's reason: "denials" for a
	// denial, "always" for an approval and a denial alike. It is copied from the rules that held the
	// run, at the hold, for the reason RequireDistinctApprover is: a rule edited while the run waits
	// must not loosen a decision already pending. Empty when no rule asks for one.
	RequireReason string `json:"require_reason,omitempty"`
	// DecisionID is the decision that won this held run, or this workflow approval step: the id of
	// its decision record and of the chain entry that records it. The compare-and-set that claims
	// the decision sets it, and nothing changes it afterward, so a reader credits this decision and
	// no other. Empty for a run nobody decided, and for one decided before decisions were claimed.
	DecisionID string `json:"decision_id,omitempty"`
	// DecisionClaim is the decision that claimed this run and has not settled it yet, as JSON: the
	// chain entry that records it and how it settles the run. Whoever finishes the decision, the
	// process that made it or a janitor after that process died, appends exactly that entry and
	// settles exactly that way. Empty once the decision settles, and for a run nothing claimed.
	DecisionClaim string `json:"-"`
	// AwaitingStep names the approval step a workflow is waiting at, on the copy of the workflow a
	// notification carries, so every channel says which step waits and what each answer runs next.
	// It is never stored, so it is nil on every run read back from a store.
	AwaitingStep *AwaitingStep `json:"awaiting_step,omitempty"`
	// Attention says why the run has needed attention past its threshold, on the copy an attention
	// alert carries. It is never stored, so it is nil on every run read back from a store.
	Attention *AttentionNote `json:"attention,omitempty"`
}

// NotifyTarget routes one run's terminal notification to a specific channel, so a template can page
// its own team instead of only the server-wide channels.
type NotifyTarget struct {
	// Kind selects the channel formatter: webhook, slack, mattermost, rocketchat, discord, teams,
	// ntfy, pagerduty, grafana, twilio, or email.
	Kind string `json:"kind"`
	// URL is the incoming webhook or topic URL a URL-configured channel posts to, or the annotation
	// endpoint for grafana. Unused by pagerduty, twilio, and email.
	URL string `json:"url,omitempty"`
	// Key is the per-service secret a channel needs beyond a URL: a PagerDuty routing key or a
	// Grafana API token. It is masked out of read responses the same way a channel URL is, and the
	// account secrets for twilio and email are never carried here, only server-side.
	Key string `json:"key,omitempty"`
	// To names the recipient for a channel whose transport is held server-side: a phone number for
	// twilio, or a comma-separated address list for email. It carries no secret.
	To string `json:"to,omitempty"`
	// OnFailure limits delivery to a failed or interrupted run when set, so a channel can page only
	// on trouble.
	OnFailure bool `json:"on_failure,omitempty"`
}

// Notification kinds a per-run target may name.
//
// The first group is fully configured by a URL. PagerDuty and Grafana each carry their own
// per-service key in the target, masked out of read responses. Twilio and email name only a
// recipient, because their account and transport secrets stay server-side and are never carried in a
// target a template stores.
const (
	NotifyWebhook    = "webhook"
	NotifySlack      = "slack"
	NotifyMattermost = "mattermost"
	NotifyRocketChat = "rocketchat"
	NotifyDiscord    = "discord"
	NotifyTeams      = "teams"
	NotifyNtfy       = "ntfy"
	NotifyPagerDuty  = "pagerduty"
	NotifyGrafana    = "grafana"
	NotifyTwilio     = "twilio"
	NotifyEmail      = "email"
)

// notifyNeedsURL is the set of kinds a bare URL configures.
func notifyNeedsURL(k string) bool {
	switch k {
	case NotifyWebhook, NotifySlack, NotifyMattermost, NotifyRocketChat, NotifyDiscord,
		NotifyTeams, NotifyNtfy:
		return true
	}
	return false
}

// MaxNotifyTargets bounds how many notification targets one run or template may carry.
//
// Each target becomes its own delivery when the run ends, with its own goroutine and its own outbound
// connection, so the list is a multiplier on work the server does unprompted. Unbounded, one modest
// request could name tens of thousands of them and every run it produced fanned out that wide at once,
// on a schedule's timer if it was a schedule. The limit is far above any real routing, which pages a
// team and posts to a channel or two, and far below a number that costs anything.
const MaxNotifyTargets = 32

// ValidateNotifyTargets reports why a run's notification list cannot be stored, or nil when it can. It
// bounds the list and checks each target, so both are answered where the list is written.
func ValidateNotifyTargets(targets []NotifyTarget) error {
	if len(targets) > MaxNotifyTargets {
		return fmt.Errorf("a run may carry at most %d notification targets, not %d",
			MaxNotifyTargets, len(targets))
	}
	for _, t := range targets {
		if err := ValidateNotifyTarget(t); err != nil {
			return err
		}
	}
	return nil
}

// ValidateNotifyTarget reports why a target is not deliverable, or nil when it is. It checks that
// each kind carries the field it needs, so a target that would silently reach no one is refused when
// it is saved rather than dropped at run time.
func ValidateNotifyTarget(t NotifyTarget) error {
	switch {
	case notifyNeedsURL(t.Kind):
		if t.URL == "" {
			return fmt.Errorf("%s target needs a url", t.Kind)
		}
	case t.Kind == NotifyPagerDuty:
		if t.Key == "" {
			return fmt.Errorf("pagerduty target needs a routing key")
		}
	case t.Kind == NotifyGrafana:
		if t.URL == "" || t.Key == "" {
			return fmt.Errorf("grafana target needs an annotation url and an api token")
		}
	case t.Kind == NotifyTwilio, t.Kind == NotifyEmail:
		if strings.TrimSpace(t.To) == "" || (t.Kind == NotifyEmail && emailRecipients(t.To) == 0) {
			return fmt.Errorf("%s target needs a recipient", t.Kind)
		}
		if n := emailRecipients(t.To); t.Kind == NotifyEmail && n > MaxEmailRecipients {
			return fmt.Errorf("an email target may list at most %d addresses, not %d",
				MaxEmailRecipients, n)
		}
	default:
		return fmt.Errorf("unknown notification kind %q", t.Kind)
	}
	return nil
}

// MaxEmailRecipients bounds the addresses one email target lists.
//
// The server mails every address through its own transport and sender, so a target's list is how
// many people one run reaches with nobody's approval. A team's routing names an on-call alias and a
// lead or two, and a list longer than this is a mailing, not a notice.
const MaxEmailRecipients = 10

// emailRecipients counts the addresses in a comma-separated list the way the sender splits it, so
// an empty entry between two commas is not counted.
func emailRecipients(to string) int {
	n := 0
	for _, addr := range strings.Split(to, ",") {
		if strings.TrimSpace(addr) != "" {
			n++
		}
	}
	return n
}

// ValidNotifyKind reports whether k names a supported per-run notification channel.
func ValidNotifyKind(k string) bool {
	switch k {
	case NotifyWebhook, NotifySlack, NotifyMattermost, NotifyRocketChat, NotifyDiscord,
		NotifyTeams, NotifyNtfy, NotifyPagerDuty, NotifyGrafana, NotifyTwilio, NotifyEmail:
		return true
	default:
		return false
	}
}

// Clone returns a deep copy so callers cannot mutate stored state through shared pointers.
//
// Every pointer, slice, and map field has to be copied here, without exception. The store hands
// Clone's output to every reader and keeps Clone's output itself, so a field left shared is a page
// handler, an export, or a plugin editing the run the executor will run, or the evidence a review
// reads, with no write path involved and nothing in the audit chain to show it.
func (r *Run) Clone() *Run {
	if r == nil {
		return nil
	}
	out := *r
	if r.ExitCode != nil {
		code := *r.ExitCode
		out.ExitCode = &code
	}
	if r.StartedAt != nil {
		t := *r.StartedAt
		out.StartedAt = &t
	}
	if r.EndedAt != nil {
		t := *r.EndedAt
		out.EndedAt = &t
	}
	if r.ParentID != nil {
		id := *r.ParentID
		out.ParentID = &id
	}
	if r.ShardIndex != nil {
		i := *r.ShardIndex
		out.ShardIndex = &i
	}
	if r.ShardCount != nil {
		c := *r.ShardCount
		out.ShardCount = &c
	}
	if r.PlanDestroys != nil {
		n := *r.PlanDestroys
		out.PlanDestroys = &n
	}
	if r.StepIndex != nil {
		i := *r.StepIndex
		out.StepIndex = &i
	}
	if r.RetryOf != nil {
		id := *r.RetryOf
		out.RetryOf = &id
	}
	out.ExtraVars = maps.Clone(r.ExtraVars)
	out.SealedNames = append([]string(nil), r.SealedNames...)
	out.SealedVars = maps.Clone(r.SealedVars)
	out.SealedDigests = slices.Clone(r.SealedDigests)
	out.Outputs = maps.Clone(r.Outputs)
	if r.ClaimedAt != nil {
		t := *r.ClaimedAt
		out.ClaimedAt = &t
	}
	out.CredentialIDs = append([]string(nil), r.CredentialIDs...)
	out.Notifications = append([]NotifyTarget(nil), r.Notifications...)
	out.Labels = maps.Clone(r.Labels)
	out.Tags = append([]string(nil), r.Tags...)
	out.SkipTags = append([]string(nil), r.SkipTags...)
	out.InventoryResolution = r.InventoryResolution.Clone()
	out.DryRunScans = cloneScans(r.DryRunScans)
	out.PolicyNotes = append([]string(nil), r.PolicyNotes...)
	out.InventoryCheck = r.InventoryCheck.Clone()
	out.ApprovalAge = r.ApprovalAge.Clone()
	out.InventorySnapshot = r.InventorySnapshot.Clone()
	out.ResolvedHosts = slices.Clone(r.ResolvedHosts)
	out.Initiator = r.Initiator.Clone()
	if r.PolicySet != nil {
		set := *r.PolicySet
		set.Rules = append([]string(nil), r.PolicySet.Rules...)
		out.PolicySet = &set
	}
	if r.Risk != nil {
		risk := *r.Risk
		risk.Reasons = append([]string(nil), r.Risk.Reasons...)
		out.Risk = &risk
	}
	if r.Steps != nil {
		out.Steps = make([]PipelineStep, len(r.Steps))
		for i, s := range r.Steps {
			s.DependsOn = append([]string(nil), s.DependsOn...)
			s.IfDenied = append([]string(nil), s.IfDenied...)
			out.Steps[i] = s
		}
	}
	out.AwaitingStep = r.AwaitingStep.Clone()
	out.Attention = r.Attention.Clone()
	return &out
}

// SubmitOption customizes a run at submission.
type SubmitOption func(*Run)

// WithHeldByPolicy records the approval rule that held the run, as it was named at the hold.
func WithHeldByPolicy(label string) SubmitOption {
	return func(r *Run) { r.HeldByPolicy = label }
}

// WithRequireDistinctApprover carries a rule's second-pair-of-eyes requirement onto a run held by
// that rule, so the requester cannot release their own change.
//
// It exists for the paths that hold a run themselves rather than through the dispatcher's policy
// pass. The plan gate is the one that matters: it holds an apply for exceeding a destroy limit and
// names the rule that stopped it, but the rule's requirement was not carried, so the highest
// consequence run in the product was the one where the control quietly did not apply.
func WithRequireDistinctApprover(require bool) SubmitOption {
	return func(r *Run) {
		if require {
			r.RequireDistinctApprover = true
		}
	}
}

// WithAuditReceiptOf records that this run was set in motion by the request behind receipt, for a
// run created after that request returned. It is deliberately not part of ExecutionOptions: rerun,
// shard retry, and reconcile replay those, and each is a new request with its own authorization.
func WithAuditReceiptOf(receipt string) SubmitOption {
	return func(r *Run) { r.AuditReceipt = receipt }
}

// WithCredentialIDs attaches stored credentials to the run.
func WithCredentialIDs(ids []string) SubmitOption {
	return func(r *Run) { r.CredentialIDs = append([]string(nil), ids...) }
}

// WithProject sources the run's playbook and inventory paths from a git project.
func WithProject(id string) SubmitOption {
	return func(r *Run) { r.ProjectID = id }
}

// WithTemplate records the job template the run executes. Empty is a no-op.
func WithTemplate(id string) SubmitOption {
	return func(r *Run) {
		if id != "" {
			r.TemplateID = id
		}
	}
}

// WithInventory targets a stored inventory instead of a file path.
func WithInventory(id string) SubmitOption {
	return func(r *Run) { r.InventoryID = id }
}

// WithOrgID stamps the owning organization on the run, the org of the submitting actor. It is what
// scopes an objectless run to a tenant. An empty id leaves the run unowned.
func WithOrgID(orgID string) SubmitOption {
	return func(r *Run) {
		if orgID != "" {
			r.OrgID = orgID
		}
	}
}

// WithQueue restricts the run to workers serving the named queue.
func WithQueue(queue string) SubmitOption {
	return func(r *Run) { r.Queue = queue }
}

// WithImage runs the playbook inside the named container image, pulled with the optional registry
// credential. It outranks the project's image.
func WithImage(image, pullCredentialID string) SubmitOption {
	return func(r *Run) {
		r.Image = image
		r.PullCredentialID = pullCredentialID
	}
}

// WithExtraVars injects variables into the run.
func WithExtraVars(vars map[string]any) SubmitOption {
	return func(r *Run) {
		if len(vars) == 0 {
			return
		}
		r.ExtraVars = maps.Clone(vars)
	}
}

// WithExactExtraVars sets the run's extra vars to exactly vars, replacing what an earlier option set,
// with nothing when vars is empty. WithExtraVars keeps an earlier value when handed an empty map,
// which suits a caller adding variables and not one that has already decided the whole set. A
// template launch is the second kind: it drops the template's own value for a variable a secret
// answer stands in for, and when that was the only variable, the empty set left the template's plain
// value on the run beside the sealed answer it was meant to give way to.
func WithExactExtraVars(vars map[string]any) SubmitOption {
	return func(r *Run) {
		r.ExtraVars = nil
		if len(vars) > 0 {
			r.ExtraVars = maps.Clone(vars)
		}
	}
}

// SealedVarNames returns the variable names of a sealed answer map, sorted.
func SealedVarNames(sealed map[string]string) []string {
	if len(sealed) == 0 {
		return nil
	}
	return slices.Sorted(maps.Keys(sealed))
}

// WithPathsByAdmin records whether an admin acting in person named the run's paths.
func WithPathsByAdmin(byAdmin bool) SubmitOption {
	return func(r *Run) { r.PathsByAdmin = byAdmin }
}

// WithSealedVars attaches secret survey answers, each already sealed with the credential key, keyed
// by variable name. SealedNames is set from the keys so a reader can see which answers were
// supplied, and SealedDigests from the ciphertexts so the run's spec binds each one. Empty is a
// no-op.
func WithSealedVars(sealed map[string]string) SubmitOption {
	return func(r *Run) {
		if len(sealed) == 0 {
			return
		}
		r.SealedVars = maps.Clone(sealed)
		r.SealedNames = SealedVarNames(sealed)
		r.SealedDigests = SealedDigestsOf(sealed)
	}
}

// WithTool selects the execution tool for the run. An empty tool leaves the Ansible default.
func WithTool(tool string) SubmitOption {
	return func(r *Run) { r.Tool = tool }
}

// WithCommand sets the tool's primary input: the script for bash and python, the working directory
// for terraform.
func WithCommand(command string) SubmitOption {
	return func(r *Run) { r.Command = command }
}

// WithDryRun runs the tool in its no-change mode.
func WithDryRun(dryRun bool) SubmitOption {
	return func(r *Run) { r.DryRun = dryRun }
}

// WithRequireApproval holds the run for approval before it can be claimed, when require is true. The
// run starts at StatusPendingApproval, which the claim loop never selects, until an approver releases
// it to pending or rejects it.
func WithRequireApproval(require bool) SubmitOption {
	return func(r *Run) {
		if require {
			r.Status = StatusPendingApproval
		}
	}
}

// WithSource stamps what fired the run and which object did it, so lineage survives.
func WithSource(source, sourceID string) SubmitOption {
	return func(r *Run) {
		r.Source = source
		r.SourceID = sourceID
	}
}

// WithActor stamps the authenticated user who fired the run.
func WithActor(actor string) SubmitOption {
	return func(r *Run) { r.Actor = actor }
}

// PolicySet is the approval rule set in force at one moment, as recorded on a run. The rules are
// rendered rather than referenced so the evidence reads without asking any server what a digest meant.
type PolicySet struct {
	// Digest is the hex SHA-256 over the canonical form of every rule in the set, order-independent.
	Digest string `json:"digest"`
	// Count is how many rules the digest covers.
	Count int `json:"count"`
	// Rules names each rule and what it does, sorted, capped by the producer.
	Rules []string `json:"rules,omitempty"`
}

// WithPolicySet records the rule set in force at submit. See Run.PolicySet.
func WithPolicySet(digest string, count int, rules []string) SubmitOption {
	return func(r *Run) { r.PolicySet = &PolicySet{Digest: digest, Count: count, Rules: rules} }
}

// LabelPullRequest is the run label holding the pull or merge request number a pull request review
// plans, which the review sets and the dispatcher names in a federated token.
const LabelPullRequest = "pull_request"

// WithPinnedCommit binds the run to one commit, refusing to execute any other. See Run.PinnedCommit.
// The pin is not the gate's, so a rerun carries it.
func WithPinnedCommit(sha string) SubmitOption {
	return func(r *Run) { r.PinnedCommit, r.PinnedByGate = sha, false }
}

// withGatePin binds the run to the commit the gate graded its source on. See Run.PinnedByGate.
func withGatePin(sha string) SubmitOption {
	return func(r *Run) { r.PinnedCommit, r.PinnedByGate = sha, true }
}

// WithoutGatePin drops a pin only the gate set, so a rerun or relaunch is graded and pinned again
// at the commit the branch holds when it is submitted. A pin an approval, a plan, or a review binds
// is kept. It goes after the run's execution options, which carry the source run's pin.
func WithoutGatePin() SubmitOption {
	return func(r *Run) {
		if r.PinnedByGate {
			r.PinnedCommit, r.PinnedByGate = "", false
		}
	}
}

// WithGitRef has the project sync fetch the run's commit from ref rather than the project's branch.
// See Run.GitRef.
func WithGitRef(ref string) SubmitOption {
	return func(r *Run) { r.GitRef = ref }
}

// WithActorAccount records the account behind the credential that fired the run. See Run.ActorUserID.
func WithActorAccount(userID string) SubmitOption {
	return func(r *Run) { r.ActorUserID = userID }
}

// WithAccount records the username of the account behind the credential that fired the run. See
// Run.Account.
func WithAccount(name string) SubmitOption {
	return func(r *Run) { r.Account = name }
}

// WithActorType stamps how the requesting actor authenticated, so a policy can tell an agent's
// request from a person's.
func WithActorType(kind string) SubmitOption {
	return func(r *Run) { r.ActorType = kind }
}

// WithRerunOf records the finished run whose spec this run replays.
func WithRerunOf(id string) SubmitOption {
	return func(r *Run) { r.RerunOf = id }
}

// WithLabels attaches user-supplied key values to the run.
func WithLabels(labels map[string]string) SubmitOption {
	return func(r *Run) {
		if len(labels) == 0 {
			return
		}
		r.Labels = maps.Clone(labels)
	}
}

// WithLimit restricts the run to a host pattern, so a reconcile can target exactly the hosts that
// drifted.
func WithLimit(pattern string) SubmitOption {
	return func(r *Run) {
		r.Limit = pattern
	}
}

// WithTags runs only the Ansible plays and tasks carrying one of these tags.
func WithTags(tags ...string) SubmitOption {
	return func(r *Run) { r.Tags = cloneNonEmpty(tags) }
}

// WithSkipTags skips the Ansible plays and tasks carrying one of these tags.
func WithSkipTags(tags ...string) SubmitOption {
	return func(r *Run) { r.SkipTags = cloneNonEmpty(tags) }
}

// WithVerbosity raises Ansible logging from 0 to 4, clamped to that range.
func WithVerbosity(level int) SubmitOption {
	return func(r *Run) {
		if level < 0 {
			level = 0
		}
		if level > 4 {
			level = 4
		}
		r.Verbosity = level
	}
}

// WithForks sets how many hosts Ansible addresses in parallel. A value below one leaves the default.
func WithForks(n int) SubmitOption {
	return func(r *Run) {
		if n > 0 {
			r.Forks = n
		}
	}
}

// WithDiffMode shows the before-and-after of every Ansible file and template change.
func WithDiffMode(diff bool) SubmitOption {
	return func(r *Run) { r.DiffMode = diff }
}

// WithFactCache turns the Ansible fact cache on or off for the run, with how many seconds cached
// facts stay fresh enough to serve. A timeout below zero is read as zero, which never expires them.
func WithFactCache(use bool, timeoutSeconds int) SubmitOption {
	return func(r *Run) {
		r.UseFactCache = use
		if timeoutSeconds < 0 || !use {
			timeoutSeconds = 0
		}
		r.FactCacheTimeout = timeoutSeconds
	}
}

// cloneNonEmpty returns a copy of in with blank entries dropped, or nil when nothing remains, so a
// stored tag list never carries an empty tag that would widen or narrow a run in a surprising way.
func cloneNonEmpty(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s != "" {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// WithProposedFrom records the run this one was proposed from: the drift check a reconcile answers,
// or the plan a gated apply carries out.
func WithProposedFrom(fromRunID string) SubmitOption {
	return func(r *Run) {
		r.ProposedFrom = fromRunID
	}
}

// WithPlanDestroys records how many resources the plan behind a proposed apply said it would
// destroy, which the grade reads.
func WithPlanDestroys(destroys int) SubmitOption {
	return func(r *Run) {
		r.PlanDestroys = &destroys
	}
}

// WithIntent records the plain-language request an AI turned into this proposed run, so an approver
// can judge the generated run against what was asked.
func WithIntent(intent string) SubmitOption {
	return func(r *Run) {
		r.Intent = intent
	}
}

// WithRetryOf links a run back to the run it was derived from, so a failed-host relaunch or a retry
// records its lineage in the chain rather than looking like an unrelated run.
func WithRetryOf(sourceID string) SubmitOption {
	return func(r *Run) {
		if sourceID != "" {
			r.RetryOf = &sourceID
		}
	}
}

// ExecutionOptions returns the options that carry how r executes onto another run: the tool and its
// command, the dry-run flag, the variables and the sealed secret answers, the credentials, the
// project, the inventory, the queue, the timeout, and the execution image with its pull credential.
//
// It is the one description of a run's execution spec. Every path that derives a run from another
// run used to write its own list, and every one of those lists lost a field over time: a shard
// dropped the parent's extra vars, image, and timeout, a pipeline step dropped its own set, and a
// rerun dropped the timeout and notifications. A dry-run-only spec that loses its flag makes real
// changes, so a dropped field here is not cosmetic.
//
// It deliberately excludes what belongs to one run rather than to the spec: Limit, which names a
// shard's own hosts and must not be overwritten by the parent's, along with the labels,
// notifications, and provenance a caller decides for itself.
func (r *Run) ExecutionOptions() []SubmitOption {
	opts := []SubmitOption{
		WithTool(r.Tool),
		WithCommand(r.Command),
		WithDryRun(r.DryRun),
		WithExtraVars(r.ExtraVars),
		WithSealedVars(r.SealedVars),
		withSealedDigests(r.SealedDigests),
		WithPathsByAdmin(r.PathsByAdmin),
		WithCredentialIDs(r.CredentialIDs),
		WithTags(r.Tags...),
		WithSkipTags(r.SkipTags...),
		WithVerbosity(r.Verbosity),
		WithForks(r.Forks),
		WithDiffMode(r.DiffMode),
		WithFactCache(r.UseFactCache, r.FactCacheTimeout),
	}
	if r.ProjectID != "" {
		opts = append(opts, WithProject(r.ProjectID))
	}
	if r.InventoryID != "" {
		opts = append(opts, WithInventory(r.InventoryID))
	}
	if r.Queue != "" {
		opts = append(opts, WithQueue(r.Queue))
	}
	if r.Timeout > 0 {
		opts = append(opts, WithTimeout(r.Timeout))
	}
	if r.Image != "" {
		opts = append(opts, WithImage(r.Image, r.PullCredentialID))
	}
	if r.TemplateID != "" {
		// A derived run executes the same template's spec, so it carries the same template
		// identity: a shard, a retry, a rerun, or a proposed apply of a template run is still that
		// template.
		opts = append(opts, WithTemplate(r.TemplateID))
	}
	if r.PinnedCommit != "" {
		// The pin decides what a run is allowed to execute, so a shard or retry of a pinned run
		// carries it: without this the parent was pinned to the judged commit while its children
		// executed whatever the branch had become. Where the pin came from travels with it, so a
		// rerun can tell a pin only the gate set from one an approval binds.
		if r.PinnedByGate {
			opts = append(opts, withGatePin(r.PinnedCommit))
		} else {
			opts = append(opts, WithPinnedCommit(r.PinnedCommit))
		}
	}
	if r.GitRef != "" {
		// The ref travels with the pin it serves. A rerun of a review plan carrying only the pin
		// synced the branch, which does not hold the pull request's commit, and failed as moved.
		opts = append(opts, WithGitRef(r.GitRef))
	}
	return opts
}

// WithIdempotencyKey dedupes the submission under key so a retried submit returns the original run
// rather than firing a second. An empty key is a no-op and never dedupes.
func WithIdempotencyKey(key string) SubmitOption {
	return func(r *Run) {
		r.IdempotencyKey = key
	}
}

// WithTimeout caps the run at seconds of execution, overriding the dispatcher default. Zero or less
// leaves it on the default.
func WithTimeout(seconds int) SubmitOption {
	return func(r *Run) {
		if seconds > 0 {
			r.Timeout = seconds
		}
	}
}

// WithNotifications attaches per-run notification targets, which receive the run's terminal state
// alongside the server-wide channels. Empty is a no-op.
func WithNotifications(targets []NotifyTarget) SubmitOption {
	return func(r *Run) {
		if len(targets) > 0 {
			r.Notifications = append([]NotifyTarget(nil), targets...)
		}
	}
}

// ApplyOptions applies opts to r.
func ApplyOptions(r *Run, opts []SubmitOption) {
	for _, opt := range opts {
		opt(r)
	}
}

// NewID returns a random run identifier prefixed with "run_".
func NewID() string {
	return idgen.New("run_", 8)
}

// NewClaimSecret returns a fresh 256-bit capability for a claim, hex encoded. It is minted by the
// control node when a worker leases a run and never derived from anything the worker supplies, so a
// worker cannot predict or reconstruct another claim's secret.
func NewClaimSecret() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		// The system random source failing is not a condition to paper over with a weak secret: a
		// predictable capability is worse than none, so this is a programming-time fault.
		panic("run: read claim secret: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// ChangeLabel is the reserved label key that groups runs into one change.
//
// A change is the unit a person means and an auditor asks about: one intent, however many runs it
// took, including the rollback and the fix-forward. Runs are the atom every tool in this category
// models, and they are the wrong size for that question.
//
// It is a label rather than a column so that a change costs no schema, no migration, and no change
// to what a run receipt commits to. Labels already travel with the run, already filter, and already
// appear in the evidence.
const ChangeLabel = "change"

// VarEnvPrefix prefixes the environment entry each scalar extra var arrives in for a script, beside
// the JSON of them all in SWITCHTENDER_VARS.
const VarEnvPrefix = "SWITCHTENDER_VAR_"
