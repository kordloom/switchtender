package dispatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"go.uber.org/zap"

	"github.com/kordloom/switchtender/internal/audit"
	"github.com/kordloom/switchtender/internal/dispatchtest"
	"github.com/kordloom/switchtender/internal/project"
	"github.com/kordloom/switchtender/internal/roundhouse"
	"github.com/kordloom/switchtender/internal/run"
)

// approvedPlaybook and pushedPlaybook are the playbook as the approver was shown it and as a later
// push left it.
const (
	approvedPlaybook = "---\n- hosts: all\n  tasks: []\n"
	pushedPlaybook   = "---\n- hosts: all\n  tasks:\n    - ansible.builtin.ping:\n"
)

// playbookReader is a runner that records the text of every playbook it was handed, so a test can
// say which commit's code executed and not only that something did.
type playbookReader struct {
	// mu guards read.
	mu sync.Mutex
	// read holds the text of each playbook executed, in order.
	read []string
	// during, when set, is called while the nth playbook executes, counted from one, and returns the
	// exit code it ends with.
	during func(n int) int
}

// Run records the playbook's text and succeeds.
func (p *playbookReader) Run(_ context.Context, spec roundhouse.Spec, _ io.Writer) (roundhouse.Result, error) {
	body, err := os.ReadFile(spec.Playbook)
	if err != nil {
		return roundhouse.Result{ExitCode: 1}, err
	}
	p.mu.Lock()
	p.read = append(p.read, string(body))
	n, during := len(p.read), p.during
	p.mu.Unlock()
	if during != nil {
		return roundhouse.Result{ExitCode: during(n)}, nil
	}
	return roundhouse.Result{ExitCode: 0}, nil
}

// Hosts returns the two hosts a split is made across.
func (p *playbookReader) Hosts(context.Context, string, string) ([]string, error) {
	return []string{"web01", "web02"}, nil
}

// playbooks returns the text of each playbook executed so far.
func (p *playbookReader) playbooks() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.read...)
}

// approvalPinFixture is a dispatcher over a git project whose branch a test moves while an approval
// waits.
type approvalPinFixture struct {
	// D is the dispatcher, with the project store and syncer wired in.
	D *Dispatcher
	// Store is the run store behind D.
	Store run.Store
	// Projects is the project store behind D.
	Projects project.Store
	// Runner records the playbook text each execution was handed.
	Runner *playbookReader
	// Repo is the repository path.
	Repo string
	// Approved is the commit the branch held when the fixture was built.
	Approved string
}

// newApprovalPinFixture builds a repository two commits deep, so a test can take the newest commit
// off the branch, and a dispatcher that runs the project proj_pin from its branch, built with opts.
func newApprovalPinFixture(t *testing.T, branch string, opts ...Option) approvalPinFixture {
	t.Helper()
	repo := newTreeRepo(t, map[string]string{"README.md": "infra\n"})
	commitTree(t, repo, map[string]string{
		escapeRepoPlaybook: approvedPlaybook, escapeRepoInventory: "[web]\nweb01\nweb02\n",
	})
	syncer, err := project.NewSyncer(t.TempDir())
	if err != nil {
		t.Fatalf("NewSyncer() error = %v", err)
	}
	projects := project.NewMemStore()
	if err := projects.Save(context.Background(), &project.Project{ID: "proj_pin", Name: "infra",
		RepoURL: repo, Branch: branch}); err != nil {
		t.Fatalf("Save(project) error = %v", err)
	}
	store, runner := run.NewMemStore(), &playbookReader{}
	d := New(store, runner, zap.NewNop(), append([]Option{WithProjects(projects, syncer),
		WithNoJanitor()}, opts...)...)
	t.Cleanup(d.Close)
	return approvalPinFixture{D: d, Store: store, Projects: projects, Runner: runner, Repo: repo,
		Approved: gitHead(t, repo)}
}

// push moves the branch past the approved commit with a changed playbook, first dropping the
// approved commit when drop is set, the way a force push does. It returns the branch's new tip.
func (f approvalPinFixture) push(t *testing.T, drop bool) string {
	t.Helper()
	if drop {
		gitIn(t, f.Repo, "reset", "--hard", "HEAD~1")
	}
	commitTree(t, f.Repo, map[string]string{escapeRepoPlaybook: pushedPlaybook})
	return gitHead(t, f.Repo)
}

// TestWorkflowStepsRunTheApprovedCommit covers a branch that moves while a workflow waits for its
// approval. The approval covers one commit, so every step after it runs that commit however far the
// branch has moved, and none runs once a force push took the commit off the branch. A run approved on
// its own and an approved split still refuse a branch that moved at all.
func TestWorkflowStepsRunTheApprovedCommit(t *testing.T) {
	t.Parallel()

	deploy := run.PipelineStep{Name: "deploy", Playbook: escapeRepoPlaybook}
	held := []run.SubmitOption{run.WithProject("proj_pin"), run.WithRequireApproval(true)}
	approve := func(ctx context.Context, t *testing.T, f approvalPinFixture, id string) {
		t.Helper()
		if _, err := f.D.Approve(ctx, id, decider("reviewer", "session")); err != nil {
			t.Fatalf("Approve() error = %v", err)
		}
	}
	decide := func(yes bool) func(context.Context, *testing.T, approvalPinFixture, string) {
		return func(ctx context.Context, t *testing.T, f approvalPinFixture, id string) {
			t.Helper()
			node := waitParked(t, f.Store, id)
			if _, err := f.D.DecideStep(ctx, node.ID, StepDecision{Approve: yes,
				By: decider("reviewer", "session")}); err != nil {
				t.Fatalf("DecideStep() error = %v", err)
			}
		}
	}
	atStep := func(ctx context.Context, d *Dispatcher) (*run.Run, error) {
		after := deploy
		after.DependsOn = []string{"gate"}
		denied := run.PipelineStep{Name: "denied", Playbook: escapeRepoPlaybook,
			IfDenied: []string{"gate"}}
		return d.SubmitPipeline(ctx, "release", "", []run.PipelineStep{
			{Name: "gate", Type: run.StepApproval, Description: "Ship it?"}, after, denied,
		}, run.WithProject("proj_pin"))
	}
	beforeStart := func(ctx context.Context, d *Dispatcher) (*run.Run, error) {
		return d.SubmitPipeline(ctx, "release", "", []run.PipelineStep{deploy}, held...)
	}
	single := func(ctx context.Context, d *Dispatcher) (*run.Run, error) {
		return d.Submit(ctx, escapeRepoPlaybook, "", held...)
	}
	split := func(ctx context.Context, d *Dispatcher) (*run.Run, error) {
		return d.SubmitSplit(ctx, escapeRepoPlaybook, escapeRepoInventory, 2, held...)
	}
	const (
		stay = iota
		move
		drop
	)
	const gone = "approved commit is no longer on main; start the workflow again"

	tests := []struct {
		// Name says what waits and what the push does.
		Name string
		// Submit holds a run over proj_pin.
		Submit func(ctx context.Context, d *Dispatcher) (*run.Run, error)
		// Decide answers the approval.
		Decide func(ctx context.Context, t *testing.T, f approvalPinFixture, id string)
		// Push is what happens to the branch while the approval waits.
		Push int
		// WantRan is the text of each playbook that executed.
		WantRan []string
		// WantError is what the refused execution says, empty when nothing is refused.
		WantError string
		// WantTip is whether the execution records the branch's tip.
		WantTip bool
		// WantStatus is how the run finishes.
		WantStatus run.Status
	}{{ // Test 0: Nothing is pushed while an approval step waits.
		Name: "step, no push", Submit: atStep, Decide: decide(true), Push: stay,
		WantRan: []string{approvedPlaybook}, WantTip: true, WantStatus: run.StatusSucceeded,
	}, { // Test 1: A push while an approval step waits, and the step runs what was approved.
		Name: "step, push", Submit: atStep, Decide: decide(true), Push: move,
		WantRan: []string{approvedPlaybook}, WantTip: true, WantStatus: run.StatusSucceeded,
	}, { // Test 2: A force push drops the approved commit, and the step refuses.
		Name: "step, force push", Submit: atStep, Decide: decide(true), Push: drop,
		WantError: gone, WantTip: true, WantStatus: run.StatusFailed,
	}, { // Test 3: The deny path runs the commit the workflow was pinned to as well.
		Name: "deny path, push", Submit: atStep, Decide: decide(false), Push: move,
		WantRan: []string{approvedPlaybook}, WantTip: true, WantStatus: run.StatusSucceeded,
	}, { // Test 4: A workflow held before it starts, with a push while it waits.
		Name: "held workflow, push", Submit: beforeStart, Decide: approve, Push: move,
		WantRan: []string{approvedPlaybook}, WantTip: true, WantStatus: run.StatusSucceeded,
	}, { // Test 5: A workflow held before it starts whose commit a force push dropped.
		Name: "held workflow, force push", Submit: beforeStart, Decide: approve, Push: drop,
		WantError: gone, WantTip: true, WantStatus: run.StatusFailed,
	}, { // Test 6: A run approved on its own still refuses a branch that moved.
		Name: "single run, push", Submit: single, Decide: approve, Push: move,
		WantError: "approved against commit", WantStatus: run.StatusFailed,
	}, { // Test 7: An approved split counts as a run approved on its own.
		Name: "split, push", Submit: split, Decide: approve, Push: move,
		WantError: "approved against commit", WantStatus: run.StatusFailed,
	}}

	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d %s", testNum, test.Name), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newApprovalPinFixture(t, "main")
			r, err := test.Submit(ctx, f.D)
			if err != nil {
				t.Fatalf("submit error = %v", err)
			}
			tip := f.Approved
			if test.Push != stay {
				tip = f.push(t, test.Push == drop)
			}
			test.Decide(ctx, t, f, r.ID)
			dispatchtest.WaitForStatus(t, f.Store, r.ID, test.WantStatus)

			if diff := cmp.Diff(test.WantRan, f.Runner.playbooks(), cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("playbooks executed mismatch (-want +got):\n%s", diff)
			}
			for _, u := range executed(t, f.Store, r.ID) {
				if test.WantError != "" && !strings.Contains(u.Error, test.WantError) {
					t.Errorf("%s error = %q, want it to say %q", u.ID, u.Error, test.WantError)
				}
				if test.WantError == "" && u.CommitSHA != f.Approved {
					t.Errorf("%s CommitSHA = %q, want the approved commit %q", u.ID, u.CommitSHA,
						f.Approved)
				}
				wantTip := ""
				if test.WantTip {
					wantTip = tip
				}
				if u.BranchTip != wantTip {
					t.Errorf("%s BranchTip = %q, want %q", u.ID, u.BranchTip, wantTip)
				}
			}
		})
	}
}

// executed returns the records the run with id executed as: its steps that ran something, its
// shards, or itself.
func executed(t *testing.T, store run.Store, id string) []*run.Run {
	t.Helper()
	ctx := context.Background()
	steps, err := store.Steps(ctx, id)
	if err != nil {
		t.Fatalf("Steps() error = %v", err)
	}
	shards, err := store.Shards(ctx, id)
	if err != nil {
		t.Fatalf("Shards() error = %v", err)
	}
	var out []*run.Run
	if len(steps) == 0 {
		steps = shards
	}
	for _, u := range steps {
		if u.Kind != run.KindApproval {
			out = append(out, u)
		}
	}
	if len(out) > 0 {
		return out
	}
	r, err := store.Get(ctx, id)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	return []*run.Run{r}
}

// TestAForcePushOnTheDefaultBranchIsNamed covers a project that names no branch, whose refusal has
// to say which branch it means.
func TestAForcePushOnTheDefaultBranchIsNamed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newApprovalPinFixture(t, "")
	idx, parent := 0, "run_flow"
	if err := f.Store.Save(ctx, &run.Run{ID: parent, Kind: run.KindPipeline,
		Status: run.StatusRunning}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	r := &run.Run{ID: "run_step", ParentID: &parent, StepIndex: &idx, Playbook: escapeRepoPlaybook,
		ProjectID: "proj_pin", PinnedCommit: f.Approved}
	f.push(t, true)
	spec := roundhouse.Spec{Playbook: r.Playbook}
	cleanup, err := f.D.resolveProject(ctx, r, &spec)
	defer cleanup()
	if !errors.Is(err, ErrApprovedCommitGone) {
		t.Fatalf("resolveProject() error = %v, want %v", err, ErrApprovedCommitGone)
	}
	const want = "approved commit is no longer on the project's default branch; start the workflow again"
	if err.Error() != want {
		t.Errorf("error = %q, want %q", err, want)
	}
}

// approvalAgeFixture is an approvalPinFixture whose clock a test moves, and whose steps wait in the
// queue until the test lets them be claimed.
type approvalAgeFixture struct {
	approvalPinFixture
	// Clock is the clock runs start and decisions are recorded by.
	Clock *schClock
	// Queued holds every step in the queue while it is set.
	Queued *atomic.Bool
	// Chain is the audit chain, nil on a dispatcher that keeps none.
	Chain *bndChain
}

// clockedChain is an audit chain dated by the test's clock. A store dates what it appends by its own
// clock, which a test cannot move, so an entry read by id carries the time clock read when it was
// appended.
type clockedChain struct {
	audit.Store
	// clock is the test's clock.
	clock *schClock
	// mu guards at.
	mu sync.Mutex
	// at holds when each entry was appended, by id.
	at map[string]time.Time
}

// Append appends e and remembers when.
func (c *clockedChain) Append(ctx context.Context, e *audit.Entry) error {
	if err := c.Store.Append(ctx, e); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at[e.ID] = c.clock.now()
	return nil
}

// Entry returns a copy of the entry dated by the test's clock.
func (c *clockedChain) Entry(ctx context.Context, id string) (*audit.Entry, error) {
	e, err := c.Store.Entry(ctx, id)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	dated := *e
	dated.At = c.at[id]
	return &dated, nil
}

// newApprovalAgeFixture builds an approval age fixture whose project sets limit, nil for none set.
// chained gives the dispatcher an audit chain.
func newApprovalAgeFixture(t *testing.T, limit *int, chained bool) approvalAgeFixture {
	t.Helper()
	f := approvalAgeFixture{Clock: &schClock{at: time.Now()}, Queued: &atomic.Bool{}}
	opts := []Option{WithClock(f.Clock.now), WithClaimInterval(5 * time.Millisecond),
		WithClaimGate(func() error {
			if f.Queued.Load() {
				return errors.New("the test holds the queue")
			}
			return nil
		})}
	if chained {
		f.Chain = &bndChain{Store: &clockedChain{Store: audit.NewMemStore(), clock: f.Clock,
			at: map[string]time.Time{}}}
		opts = append(opts, WithAudits(f.Chain))
	}
	f.approvalPinFixture = newApprovalPinFixture(t, "main", opts...)
	f.setLimit(t, limit)
	return f
}

// setLimit stores limit as the project's approval age limit.
func (f approvalAgeFixture) setLimit(t *testing.T, limit *int) {
	t.Helper()
	p, err := f.Projects.Get(context.Background(), "proj_pin")
	if err != nil {
		t.Fatalf("Get(project) error = %v", err)
	}
	p.ApprovalMaxAgeHours = limit
	if err := f.Projects.Update(context.Background(), p); err != nil {
		t.Fatalf("Update(project) error = %v", err)
	}
}

// decide answers the approval step named name of the workflow id once it asks, and returns when.
func (f approvalAgeFixture) decide(t *testing.T, id, name string, yes bool) time.Time {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(dispatchtest.WaitBudget)
	for time.Now().Before(deadline) {
		pending, err := run.PendingApprovalSteps(ctx, f.Store, id)
		if err != nil {
			t.Fatalf("PendingApprovalSteps() error = %v", err)
		}
		for _, node := range pending {
			if node.StepName != name {
				continue
			}
			at := f.Clock.now()
			if _, err := f.D.DecideStep(ctx, node.ID, StepDecision{Approve: yes,
				By: decider("reviewer", "session")}); err != nil {
				t.Fatalf("DecideStep(%s) error = %v", name, err)
			}
			return at
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("workflow %s never asked for approval step %q", id, name)
	return time.Time{}
}

// approvalStep and deployStep build the two kinds of step an approval age test is made of, each
// waiting on the steps named by after.
func approvalStep(name string, after ...string) run.PipelineStep {
	return run.PipelineStep{Name: name, Type: run.StepApproval, Description: "Ship it?",
		DependsOn: after}
}

func deployStep(name string, after ...string) run.PipelineStep {
	return run.PipelineStep{Name: name, Playbook: escapeRepoPlaybook, DependsOn: after}
}

// TestAnApprovalExpires covers how long a yes stays good for. The first step an approval releases
// has to start within the project's limit of it, time in the queue included. Every step after that
// runs however long the chain takes, and the wait before the decision never counts.
func TestAnApprovalExpires(t *testing.T) {
	t.Parallel()
	const hour = time.Hour
	hours := func(n int) *int { return &n }
	expired := func(age, limit string) string {
		return "Approval expired: approved " + age + " ago, this project's limit is " + limit +
			". Start the workflow again."
	}
	gate := approvalStep("gate")
	chain := []run.PipelineStep{gate, deployStep("one", "gate"), deployStep("two", "one"),
		deployStep("three", "two")}
	denied := run.PipelineStep{Name: "denied", Playbook: escapeRepoPlaybook,
		IfDenied: []string{"gate"}}
	retried := deployStep("one", "gate")
	retried.Retries = 1

	tests := []struct {
		// Name says what the approval waits for.
		Name string
		// Limit is the project's limit in hours, nil for a project that sets none.
		Limit *int
		// Steps is the workflow. One with no approval step is held before it starts.
		Steps []run.PipelineStep
		// Deny answers the approval no.
		Deny bool
		// Wait is how long the approval waits for its answer.
		Wait time.Duration
		// Queue is how long the released steps wait to be claimed.
		Queue time.Duration
		// Each is how long every playbook takes.
		Each time.Duration
		// FailFirst makes the first playbook fail.
		FailFirst bool
		// WantRan is how many playbooks executed.
		WantRan int
		// WantErrors is what each executed step's record says, in order, empty for no error.
		WantErrors []string
		// WantStatus is how the workflow finishes.
		WantStatus run.Status
	}{{ // Test 0: Submitted on Friday, approved on Monday, run on Monday.
		Name: "long wait before the yes", Steps: chain[:2], Wait: 72 * hour,
		WantRan: 1, WantErrors: []string{""}, WantStatus: run.StatusSucceeded,
	}, { // Test 1: The first released step starts past the default limit.
		Name: "queued past the limit", Steps: chain[:2], Queue: 25 * hour,
		WantErrors: []string{expired("25h", "24h")}, WantStatus: run.StatusFailed,
	}, { // Test 2: A start exactly at the limit is within it.
		Name: "queued to the limit", Steps: chain[:2], Queue: 24 * hour,
		WantRan: 1, WantErrors: []string{""}, WantStatus: run.StatusSucceeded,
	}, { // Test 3: A start just past the limit never reads as the limit itself.
		Name: "just past the limit", Steps: chain[:2], Queue: 24*hour + time.Second,
		WantErrors: []string{expired("24h 1m", "24h")}, WantStatus: run.StatusFailed,
	}, { // Test 4: A chain that starts at once runs for days.
		Name: "long chain", Steps: chain, Each: 30 * hour,
		WantRan: 3, WantErrors: []string{"", "", ""}, WantStatus: run.StatusSucceeded,
	}, { // Test 5: Zero sets no limit.
		Name: "no limit", Limit: hours(0), Steps: chain[:2], Queue: 1000 * hour,
		WantRan: 1, WantErrors: []string{""}, WantStatus: run.StatusSucceeded,
	}, { // Test 6: A shorter limit than the default.
		Name: "short limit", Limit: hours(2), Steps: chain[:2], Queue: 3 * hour,
		WantErrors: []string{expired("3h", "2h")}, WantStatus: run.StatusFailed,
	}, { // Test 7: A longer limit than the default.
		Name: "long limit", Limit: hours(100), Steps: chain[:2], Queue: 72 * hour,
		WantRan: 1, WantErrors: []string{""}, WantStatus: run.StatusSucceeded,
	}, { // Test 8: A workflow held before it starts is released by its own approval.
		Name: "held, queued past the limit", Steps: []run.PipelineStep{deployStep("one")},
		Queue: 25 * hour, WantErrors: []string{expired("25h", "24h")}, WantStatus: run.StatusFailed,
	}, { // Test 9: A held workflow that starts at once runs for days.
		Name: "held, long chain", Steps: []run.PipelineStep{deployStep("one"),
			deployStep("two", "one")}, Wait: 72 * hour, Each: 30 * hour,
		WantRan: 2, WantErrors: []string{"", ""}, WantStatus: run.StatusSucceeded,
	}, { // Test 10: Two steps released together and both late are both refused.
		Name: "two late steps", Steps: []run.PipelineStep{gate, deployStep("one", "gate"),
			deployStep("two", "gate")}, Queue: 25 * hour,
		WantErrors: []string{expired("25h", "24h"), expired("25h", "24h")},
		WantStatus: run.StatusFailed,
	}, { // Test 11: The deny path has no limit.
		Name: "deny path", Steps: []run.PipelineStep{gate, denied}, Deny: true, Queue: 25 * hour,
		WantRan: 1, WantErrors: []string{""}, WantStatus: run.StatusSucceeded,
	}, { // Test 12: A retry past the limit follows an attempt that used the approval.
		Name: "retry", Steps: []run.PipelineStep{gate, retried}, Each: 30 * hour, FailFirst: true,
		WantRan: 2, WantErrors: []string{"", ""}, WantStatus: run.StatusSucceeded,
	}, { // Test 13: A retry of a step refused for age is refused as well.
		Name: "retry of a late step", Steps: []run.PipelineStep{gate, retried}, Queue: 25 * hour,
		WantErrors: []string{expired("25h", "24h"), expired("25h", "24h")},
		WantStatus: run.StatusFailed,
	}}

	for testNum, test := range tests {
		for _, chained := range []bool{false, true} {
			t.Run(fmt.Sprintf("test %d %s chained %t", testNum, test.Name, chained), func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				f := newApprovalAgeFixture(t, test.Limit, chained)
				f.Runner.during = func(n int) int {
					f.Clock.advance(test.Each)
					if n == 1 && test.FailFirst {
						return 2
					}
					return 0
				}
				f.Queued.Store(true)
				opts := []run.SubmitOption{run.WithProject("proj_pin")}
				asks := run.HasApproval(test.Steps)
				if !asks {
					opts = append(opts, run.WithRequireApproval(true))
				}
				flow, err := f.D.SubmitPipeline(ctx, "release", "", test.Steps, opts...)
				if err != nil {
					t.Fatalf("SubmitPipeline() error = %v", err)
				}
				f.Clock.advance(test.Wait)
				if asks {
					f.decide(t, flow.ID, "gate", !test.Deny)
				} else if _, err := f.D.Approve(ctx, flow.ID, decider("reviewer", "session")); err != nil {
					t.Fatalf("Approve() error = %v", err)
				}
				f.Clock.advance(test.Queue)
				f.Queued.Store(false)
				dispatchtest.WaitForStatus(t, f.Store, flow.ID, test.WantStatus)

				if n := len(f.Runner.playbooks()); n != test.WantRan {
					t.Errorf("playbooks executed = %d, want %d", n, test.WantRan)
				}
				var got []string
				for _, u := range executed(t, f.Store, flow.ID) {
					said := u.Error
					if test.FailFirst && u.Status == run.StatusFailed && u.CommitSHA != "" {
						said = ""
					}
					got = append(got, said)
				}
				if diff := cmp.Diff(test.WantErrors, got); diff != "" {
					t.Errorf("step errors mismatch (-want +got):\n%s", diff)
				}
			})
		}
	}
}

// TestWhichApprovalReleasesAStep covers a step that waits on more than one thing. The latest
// decision is the one that released it, and an approval that opened another approval was used by it.
func TestWhichApprovalReleasesAStep(t *testing.T) {
	t.Parallel()
	const waited = "Approval expired: approved 29h ago, before earlier steps finished; this " +
		"project's limit is 24h. Start the workflow again, put the approval step after the long " +
		"step, or raise the project's limit."
	const queued = "Approval expired: approved 26h ago, this project's limit is 24h. " +
		"Start the workflow again."
	tests := []struct {
		// Name says what the last step waits on.
		Name string
		// Steps is the workflow, whose playbook steps ahead of the last are named build.
		Steps []run.PipelineStep
		// Decide are the approval steps answered yes in order, 72 hours apart.
		Decide []string
		// Build is how long after the last yes the build ends.
		Build time.Duration
		// Queue is how long the steps behind the build wait to be claimed.
		Queue time.Duration
		// WantError is what the last step's record says.
		WantError string
		// WantStatus is how the workflow finishes.
		WantStatus run.Status
	}{{ // Test 0: Two approvals side by side, and the last yes is the one that counts.
		Name: "side by side",
		Steps: []run.PipelineStep{approvalStep("security"), approvalStep("ops"),
			deployStep("deploy", "security", "ops")},
		Decide: []string{"security", "ops"}, WantStatus: run.StatusSucceeded,
	}, { // Test 1: Two approvals in a row, and the second yes is the one that counts.
		Name: "in a row",
		Steps: []run.PipelineStep{approvalStep("manager"), approvalStep("director", "manager"),
			deployStep("deploy", "director")},
		Decide: []string{"manager", "director"}, WantStatus: run.StatusSucceeded,
	}, { // Test 2: A yes given while a build runs sits unused until the build ends.
		Name: "unused during a build",
		Steps: []run.PipelineStep{approvalStep("gate"), deployStep("build"),
			deployStep("deploy", "gate", "build")},
		Decide: []string{"gate"}, Build: 29 * time.Hour, WantError: waited,
		WantStatus: run.StatusFailed,
	}, { // Test 3: The same build, but the yes opened another approval at once.
		Name: "used by an approval",
		Steps: []run.PipelineStep{approvalStep("manager"), deployStep("build"),
			approvalStep("director", "manager"), deployStep("deploy", "manager", "build")},
		Decide: []string{"manager"}, Build: 30 * time.Hour, WantStatus: run.StatusPendingApproval,
	}, { // Test 4: The build ends soon after the yes, and it is the queue that makes the step late.
		Name: "queued after a build",
		Steps: []run.PipelineStep{approvalStep("gate"), deployStep("build"),
			deployStep("deploy", "gate", "build")},
		Decide: []string{"gate"}, Build: time.Hour, Queue: 25 * time.Hour, WantError: queued,
		WantStatus: run.StatusFailed,
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d %s", testNum, test.Name), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newApprovalAgeFixture(t, nil, true)
			building, built := make(chan struct{}), make(chan struct{})
			finish := sync.OnceFunc(func() { close(built) })
			t.Cleanup(finish)
			f.Runner.during = func(n int) int {
				if test.Build > 0 && n == 1 {
					close(building)
					<-built
				}
				return 0
			}
			flow, err := f.D.SubmitPipeline(ctx, "release", "", test.Steps, run.WithProject("proj_pin"))
			if err != nil {
				t.Fatalf("SubmitPipeline() error = %v", err)
			}
			for i, name := range test.Decide {
				if i > 0 {
					f.Clock.advance(72 * time.Hour)
				}
				f.decide(t, flow.ID, name, true)
			}
			if test.WantStatus == run.StatusPendingApproval {
				f.waitAsked(t, flow.ID, "director")
			}
			if test.Build > 0 {
				select {
				case <-building:
				case <-time.After(dispatchtest.WaitBudget):
					t.Fatal("the build never started")
				}
				f.Clock.advance(test.Build)
				f.Queued.Store(test.Queue > 0)
				finish()
				f.waitStep(t, flow.ID, "build")
				f.Clock.advance(test.Queue)
				f.Queued.Store(false)
			}
			deploy := f.waitStep(t, flow.ID, "deploy")
			if deploy.Error != test.WantError {
				t.Errorf("deploy error = %q, want %q", deploy.Error, test.WantError)
			}
			dispatchtest.WaitForStatus(t, f.Store, flow.ID, test.WantStatus)
		})
	}
}

// waitStep waits until the step named name of the workflow id has finished and returns its record.
func (f approvalAgeFixture) waitStep(t *testing.T, id, name string) *run.Run {
	t.Helper()
	deadline := time.Now().Add(dispatchtest.WaitBudget)
	for time.Now().Before(deadline) {
		for _, u := range executed(t, f.Store, id) {
			if u.StepName == name && u.Status.Terminal() {
				return u
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("step %q of workflow %s never finished", name, id)
	return nil
}

// waitAsked waits until the approval step named name of the workflow id is asking.
func (f approvalAgeFixture) waitAsked(t *testing.T, id, name string) {
	t.Helper()
	deadline := time.Now().Add(dispatchtest.WaitBudget)
	for time.Now().Before(deadline) {
		pending, err := run.PendingApprovalSteps(context.Background(), f.Store, id)
		if err != nil {
			t.Fatalf("PendingApprovalSteps() error = %v", err)
		}
		for _, node := range pending {
			if node.StepName == name {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("workflow %s never asked for approval step %q", id, name)
}

// TestTheApprovalAgeIsRecordedOnce covers what the record keeps of the check: the approval's time
// and the limit on the first step it released, passed or refused, and nothing on the steps after it.
// A limit shortened while the chain runs never refuses a step behind one that already ran.
func TestTheApprovalAgeIsRecordedOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	limit, shorter := 48, 1
	for _, queue := range []time.Duration{30 * time.Hour, 50 * time.Hour} {
		t.Run(queue.String(), func(t *testing.T) {
			t.Parallel()
			f := newApprovalAgeFixture(t, &limit, true)
			f.Runner.during = func(int) int {
				f.Clock.advance(30 * time.Hour)
				f.setLimit(t, &shorter)
				return 0
			}
			f.Queued.Store(true)
			flow, err := f.D.SubmitPipeline(ctx, "release", "", []run.PipelineStep{approvalStep("gate"),
				deployStep("one", "gate"), deployStep("two", "one")}, run.WithProject("proj_pin"))
			if err != nil {
				t.Fatalf("SubmitPipeline() error = %v", err)
			}
			at := f.decide(t, flow.ID, "gate", true)
			f.Clock.advance(queue)
			f.Queued.Store(false)
			want := []*run.ApprovalAge{{ApprovedAt: at, LimitHours: limit}, nil}
			status := run.StatusSucceeded
			if queue > 48*time.Hour {
				want, status = want[:1], run.StatusFailed
			}
			dispatchtest.WaitForStatus(t, f.Store, flow.ID, status)
			var got []*run.ApprovalAge
			for _, u := range executed(t, f.Store, flow.ID) {
				got = append(got, u.ApprovalAge)
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("approval age mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestAnApprovalWhoseTimeCannotBeReadRefuses covers a decision whose chain entry is unreadable or
// gone. Nothing says how old the approval is, so the step it released does not run.
func TestAnApprovalWhoseTimeCannotBeReadRefuses(t *testing.T) {
	t.Parallel()
	tests := []struct {
		// Name says what became of the entry.
		Name string
		// Edit and Fails are what reads of the chain by id see.
		Edit  func(e *audit.Entry) *audit.Entry
		Fails int
	}{{ // Test 0: The chain cannot be read.
		Name: "unreadable", Fails: -1,
	}, { // Test 1: The entry is gone.
		Name: "gone", Edit: func(*audit.Entry) *audit.Entry { return nil },
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d %s", testNum, test.Name), func(t *testing.T) {
			t.Parallel()
			f := newApprovalAgeFixture(t, nil, true)
			f.Queued.Store(true)
			flow, err := f.D.SubmitPipeline(context.Background(), "release", "",
				[]run.PipelineStep{approvalStep("gate"), deployStep("one", "gate")},
				run.WithProject("proj_pin"))
			if err != nil {
				t.Fatalf("SubmitPipeline() error = %v", err)
			}
			f.decide(t, flow.ID, "gate", true)
			f.Chain.set(test.Edit, test.Fails)
			f.Queued.Store(false)
			dispatchtest.WaitForStatus(t, f.Store, flow.ID, run.StatusFailed)
			if ran := f.Runner.playbooks(); len(ran) != 0 {
				t.Errorf("playbooks executed = %d, want none", len(ran))
			}
			for _, u := range executed(t, f.Store, flow.ID) {
				if !strings.Contains(u.Error, "could not tell when") ||
					strings.Contains(u.Error, "connection refused") {
					t.Errorf("error = %q, want it to say the approval's time could not be told and "+
						"nothing of the store's own words", u.Error)
				}
			}
		})
	}
}

// TestAForcePushMidChainRefusesTheNextStep covers a commit taken off the branch while the first
// step after an approval runs. The later step skips the age check and still refuses.
func TestAForcePushMidChainRefusesTheNextStep(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newApprovalAgeFixture(t, nil, true)
	started, pushed := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(pushed) })
	t.Cleanup(finish)
	f.Runner.during = func(int) int {
		close(started)
		<-pushed
		return 0
	}
	flow, err := f.D.SubmitPipeline(ctx, "release", "", []run.PipelineStep{approvalStep("gate"),
		deployStep("one", "gate"), deployStep("two", "one")}, run.WithProject("proj_pin"))
	if err != nil {
		t.Fatalf("SubmitPipeline() error = %v", err)
	}
	f.decide(t, flow.ID, "gate", true)
	select {
	case <-started:
	case <-time.After(dispatchtest.WaitBudget):
		t.Fatal("the first step never started")
	}
	f.push(t, true)
	finish()
	dispatchtest.WaitForStatus(t, f.Store, flow.ID, run.StatusFailed)
	var got []string
	for _, u := range executed(t, f.Store, flow.ID) {
		got = append(got, u.Error)
	}
	want := []string{"", "approved commit is no longer on main; start the workflow again"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("step errors mismatch (-want +got):\n%s", diff)
	}
}
