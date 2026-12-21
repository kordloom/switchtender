package dispatch

import (
	"errors"
	"fmt"

	"github.com/kordloom/switchtender/internal/credential"
	"github.com/kordloom/switchtender/internal/policy"
	"github.com/kordloom/switchtender/internal/run"
)

var (
	// ErrNoPlaybook is returned when an Ansible run is submitted without a playbook path.
	ErrNoPlaybook = errors.New("no playbook")
	// ErrNoCommand is returned when a bash, terraform, or python run is submitted without a command.
	ErrNoCommand = errors.New("no command")
	// ErrUnknownTool is returned when a run names an execution tool the dispatcher does not support.
	ErrUnknownTool = errors.New("unknown execution tool")
	// ErrToolCredential is returned when a run attaches a credential whose kind only takes effect
	// under Ansible to a non-Ansible tool, so the mismatch fails at submit instead of the credential
	// being silently ignored at execution.
	ErrToolCredential = errors.New("credential kind does not apply to this tool")
	// ErrSecretAnswer is returned when a run carries secret survey answers this executor cannot
	// open: they never reached it, which is the case on a relay worker, or it holds no key.
	ErrSecretAnswer = errors.New("secret survey answer unavailable")
	// ErrNotDelivered is returned on a relay worker when a run needs a secret the control node did not
	// deliver with its claim, or delivered for another execution, so the run fails rather than
	// executing without it.
	ErrNotDelivered = errors.New("secret not delivered to this worker")
	// ErrInventorySnapshot is returned when a run cannot execute the inventory snapshot it was
	// submitted with: it carries none, the stored snapshot changed since it was bound, or it does not
	// open. The run is refused rather than executed against whatever the store holds now.
	ErrInventorySnapshot = errors.New("inventory snapshot refused")
	// ErrPlanFile is returned when a gated apply cannot carry out the plan file its approval bound:
	// the file is missing, changed since it was bound, or does not open. The apply is refused rather
	// than planned again.
	ErrPlanFile = errors.New("plan file refused")
	// ErrPublishedEnv is returned when a Terraform or OpenTofu workflow step would take a var another
	// step published that replaces an environment entry the step's credentials set.
	ErrPublishedEnv = errors.New("published var refused")
	// ErrImagePin is returned when a run's container image does not match what was pinned when it was
	// submitted, or when an image could not be pinned to the run at all.
	ErrImagePin = errors.New("image pin refused")
	// ErrImageUnpinned is returned when a run is submitted with an image tag that could not be pinned
	// to a digest and this server refuses unpinned images. An approval of a tag would cover whatever
	// the tag names when the run executes, not the image the approver saw.
	ErrImageUnpinned = errors.New("image not pinned to a digest")
	// ErrCommitUnpinned is returned when a run names a project whose commit could not be fetched for
	// the gate or pinned for a hold, or whose rules decide differently at the commit a hold pins than
	// at the commit the gate read. Its approval or its grade would describe a commit it may not
	// execute, so the run is not saved and the submitter tries again.
	ErrCommitUnpinned = errors.New("the project's commit could not be pinned, so the run was " +
		"not saved")
	// ErrHeldByPath is returned when a run an approval stands in front of names its playbook or its
	// Terraform configuration by a path on the server rather than from a project. An approval binds
	// a project's commit, and nothing binds what a path holds when the run is released.
	ErrHeldByPath = errors.New("a held run must come from a project")
	// ErrNoHostLister is returned when a split is requested but the runner cannot list hosts.
	ErrNoHostLister = errors.New("host listing unavailable")
	// ErrAgentPathSplit is returned when an agent's run asks for a split of an inventory named by a
	// path. The split lists that path before the run exists, so nothing could hold it first.
	ErrAgentPathSplit = errors.New("an agent cannot split an inventory named by path")
	// ErrImagePathBelowAdmin is returned when a run that names paths on this server would execute in
	// an execution image and no admin in person named them.
	ErrImagePathBelowAdmin = errors.New("a run in an execution image takes its paths from a project")
	// ErrNoSteps aliases the run-package error so callers matching dispatch.ErrNoSteps still match
	// what run.ValidatePipeline returns. The pipeline validators moved to the run package, which owns
	// the step type, so the dispatcher and the template layer validate through one definition.
	ErrNoSteps = run.ErrNoSteps
	// ErrTooManySteps and ErrStepInput alias the run-package pipeline errors for the same reason.
	ErrTooManySteps = run.ErrTooManySteps
	ErrStepInput    = run.ErrStepInput
	// ErrNotSplit is returned when a shard retry targets a run that is not a split parent.
	ErrNotSplit = errors.New("not a split run")
	// ErrNotFinished is returned when a shard retry targets a run that has not finished.
	ErrNotFinished = errors.New("run not finished")
	// ErrNoFailedShards is returned when a shard retry finds nothing to retry.
	ErrNoFailedShards = errors.New("no failed shards")
	// ErrIncompleteSplit is returned when a shard retry targets a split that stored fewer shards than
	// it counts, so no retry can tell which hosts never had one.
	ErrIncompleteSplit = errors.New("split is missing shards")
	// ErrSplitMoved is returned when a shard retry would wait for an approval while the project no
	// longer holds the commit the split ran. The retry keeps that commit, and the claim refuses an
	// approved run once the branch holds another, so a person would be asked to approve a run that
	// could never execute.
	ErrSplitMoved = errors.New("the project moved since the split ran")
	// ErrNoFailedHosts is returned when a failed-host relaunch finds no host that failed.
	ErrNoFailedHosts = errors.New("no failed hosts")
	// ErrNoHostSummary is returned when a relaunch targets a run that recorded no per-host results,
	// such as a non-Ansible run.
	ErrNoHostSummary = errors.New("run has no per-host results")
	// ErrUnnamedStep, ErrDuplicateStep, ErrUnknownDependency, and ErrDependencyCycle alias the
	// run-package pipeline graph errors, so existing dispatch.Err* matches keep working.
	ErrUnnamedStep       = run.ErrUnnamedStep
	ErrDuplicateStep     = run.ErrDuplicateStep
	ErrUnknownDependency = run.ErrUnknownDependency
	ErrDependencyCycle   = run.ErrDependencyCycle
	// ErrNotPendingApproval is returned when approve or reject targets a run not awaiting approval.
	ErrNotPendingApproval = errors.New("run is not awaiting approval")
)

// ErrPolicyDenied is returned when a deny policy refuses a submission outright, so the run is
// never created. The refused request is still evidence: the gate records every mutation on the
// audit chain before its handler acts.
var ErrPolicyDenied = errors.New("submission denied by policy")

// ErrAgentWorkflowApply is returned, wrapped in ErrPolicyDenied, when an agent's workflow carries a
// Terraform or OpenTofu apply step no exemption covers. A workflow's approval does not show its
// steps' plans, so the apply would run a plan nobody approved.
var ErrAgentWorkflowApply = errors.New(policy.AgentWorkflowApplyName)

// ErrPolicyUnavailable is returned when the approval policies cannot be read, so the dispatcher
// cannot tell whether a run needs sign-off. The submission is refused rather than run: a gate that
// cannot be evaluated has not been passed.
var ErrPolicyUnavailable = errors.New("approval policies unavailable")

// ErrCommitMoved is returned when a run pinned to a commit finds the project on a different one. It
// is the plan gate's guarantee that the code an approver read is the code that runs.
var ErrCommitMoved = errors.New("the project moved to a different commit since this run was approved")

// ErrGradedCommitGone is returned when a run the rules graded by content finds the commit they
// graded no longer on its project's branch. Nobody approved such a run, so it does not say so.
var ErrGradedCommitGone = errors.New("the graded commit has left the project's branch")

// ErrApprovedCommitGone is returned when a step of an approved workflow finds the commit the workflow
// is pinned to no longer on the project's branch. The refusal names the branch after it.
var ErrApprovedCommitGone = errors.New("approved commit is no longer on")

// ErrApprovalTime is returned when a step of an approved workflow cannot be told how old its approval
// is, because the workflow's records or the decision's own entry could not be read. The step does not
// run, since nothing says the approval is still within the project's limit.
var ErrApprovalTime = errors.New("could not tell when this workflow was approved, so the approval's " +
	"age is unknown; start the workflow again")

// ErrSelfApproval is returned when the person who asked for a run tries to approve it and the rule
// that held it requires a different approver. It is separation of duties: a gate the requester can
// release themselves records a signature but stops nothing.
var ErrSelfApproval = errors.New("the requester cannot approve their own run")

// ErrNotApprovalStep is returned when a step decision names a run that is not a workflow approval
// step.
var ErrNotApprovalStep = errors.New("not a workflow approval step")

// ErrAgentApproval is returned when an AI agent tries to approve a held run or a workflow approval
// step. An agent may propose work and see that it waits, never release it.
var ErrAgentApproval = errors.New("an agent cannot approve")

// ErrReasonRequired is returned when a decision carries no reason and the rule that held the run
// requires one for that decision.
var ErrReasonRequired = errors.New("a reason is required for this decision")

// ErrReasonTooLong is returned when an approver's reason or correction is over the length cap.
var ErrReasonTooLong = errors.New("the reason is too long")

// ErrDecisionNotFound is returned when a correction or a redaction names a decision record the run
// does not have.
var ErrDecisionNotFound = errors.New("no such decision on this run")

// ErrNoReasonText is returned when a correction carries no text.
var ErrNoReasonText = errors.New("a correction needs text")

// ErrRedactionCategory is returned when a redaction names no category this product recognizes.
var ErrRedactionCategory = errors.New("unknown redaction category")

// ErrStateMoved is returned when an approver decides on an approval step whose workflow no longer
// reduces to the state they were shown, so their decision would bind to something they never saw.
var ErrStateMoved = errors.New("the workflow changed since this approval step was shown")

// ErrStepPending is returned when a whole-run decision targets a workflow that already started and
// is paused at an approval step. Approving it as a run would walk the graph from the top and repeat
// every step that already changed something, so the step is decided instead.
var ErrStepPending = errors.New("this workflow is paused at an approval step: decide the step")

// ErrChildNotApprovable is returned when a shard or pipeline step is approved on its own. The
// parent carries the decision; a child released by itself would run outside it.
var ErrChildNotApprovable = errors.New("a shard or step is approved through its parent")

// errLeaseLost is the cause carried when an executor's own heartbeats discover its lease is gone:
// the run was requeued or settled elsewhere, and this process's job is to stop its tool and stand
// down. It maps to interrupted, never canceled, because nobody decided anything.
var errLeaseLost = errors.New("this executor lost its lease while the run executed")

// ErrQueueUnlicensed is returned when a run would be pinned to a named queue on an install that
// cannot run a worker to serve it. Nothing can ever claim such a run, so it is refused at submit
// rather than accepted and left pending forever with no error anywhere to explain it.
var ErrQueueUnlicensed = errors.New("named queues need a license this install does not have")

// ErrToolImage is returned when a run names an execution image for a tool that cannot run inside
// one. A tool registered through the SDK or a plugin executes on the host, so an image on such a run
// would be recorded as an environment the run never entered.
var ErrToolImage = errors.New("this tool cannot execute in an image")

// errFederatedCredential is openCredential's refusal of a federated credential, which has no stored
// value to open. Run materialization recognizes it and mints the run's token instead.
var errFederatedCredential = fmt.Errorf("%w: a federated credential has no stored secret",
	credential.ErrBadKind)

// ErrBadGitRef is returned when a run names a git ref to fetch its commit from that cannot be
// honored: one with no project, no pinned commit, or a malformed reference name.
var ErrBadGitRef = errors.New("invalid git ref for this run")

// ErrLowSpace is returned when a new run is refused because the disk its record is written to has
// less free space than the floor. Runs already admitted are not stopped.
var ErrLowSpace = errors.New("too little free space to record new runs")

// ErrHiddenCharacter is returned when a run's command, playbook, labels, or intent, or a template or
// inventory name, holds a character that changes how the text around it is displayed without being
// visible itself, such as a direction override, a zero-width space, or a control character other
// than a tab or a line feed. An approver reads that text to decide what they are allowing, so it
// must display as it is.
var ErrHiddenCharacter = errors.New("text holds a hidden or control character")
