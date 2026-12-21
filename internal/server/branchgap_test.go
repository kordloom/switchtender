package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"go.uber.org/zap"

	"github.com/kordloom/switchtender/internal/attention"
	"github.com/kordloom/switchtender/internal/grant"
	"github.com/kordloom/switchtender/internal/org"
	"github.com/kordloom/switchtender/internal/project"
	"github.com/kordloom/switchtender/internal/run"
	"github.com/kordloom/switchtender/internal/user"
)

// testGaps is a BranchGapReader that answers every pinned run with one gap and records which runs
// it was asked about.
type testGaps struct {
	// gap is the answer.
	gap project.BranchGap
	// asked holds the ids of the runs asked about since it was last cleared.
	asked []string
}

// BranchGaps answers each pinned run with the configured gap.
func (g *testGaps) BranchGaps(_ context.Context, runs ...*run.Run) map[string]project.BranchGap {
	out := map[string]project.BranchGap{}
	for _, r := range runs {
		g.asked = append(g.asked, r.ID)
		if r.PinnedCommit != "" {
			out[r.ID] = g.gap
		}
	}
	return out
}

// gapServer builds a server over a held run and a workflow waiting at an approval step, both owned
// by the reader's organization and pinned to the commit approved, and a held run another
// organization owns, and returns its handler and the reader. Each organization's work
// draws from a project of its own, whose approval age limit is limit.
func gapServer(t *testing.T, gaps BranchGapReader, limit *int) (http.Handler, *user.User) {
	t.Helper()
	ctx := context.Background()
	runs, users, orgs := run.NewMemStore(), user.NewMemStore(), org.NewMemStore()
	reader, err := user.New("reader", "pw", user.RoleViewer)
	if err != nil {
		t.Fatalf("user.New() error = %v", err)
	}
	if err := users.Save(ctx, reader); err != nil {
		t.Fatalf("Save(user) error = %v", err)
	}
	for _, id := range []string{"org_reader", "org_owner"} {
		if err := orgs.Save(ctx, &org.Org{ID: id, Name: id}); err != nil {
			t.Fatalf("Save(org) error = %v", err)
		}
	}
	if err := orgs.AddMember(ctx, "org_reader", reader.ID, org.RoleMember); err != nil {
		t.Fatalf("AddMember() error = %v", err)
	}
	projects := project.NewMemStore()
	for id, owner := range map[string]string{"proj_app": "org_reader", "proj_theirs": "org_owner"} {
		if err := projects.Save(ctx, &project.Project{ID: id, Name: id, OrgID: owner,
			RepoURL: "https://example.com/app.git", ApprovalMaxAgeHours: limit}); err != nil {
			t.Fatalf("Save(%s) error = %v", id, err)
		}
	}
	step, parent, now := 0, "run_flow", time.Now()
	for _, r := range []*run.Run{
		{ID: "run_held", Playbook: "site.yml", Status: run.StatusPendingApproval, CreatedAt: now,
			OrgID: "org_reader", ProjectID: "proj_app", PinnedCommit: "approved"},
		{ID: "run_theirs", Playbook: "theirs.yml", Status: run.StatusPendingApproval, CreatedAt: now,
			OrgID: "org_owner", ProjectID: "proj_theirs", PinnedCommit: "approved"},
		{ID: parent, Kind: run.KindPipeline, Playbook: "release", Status: run.StatusPendingApproval,
			CreatedAt: now, StartedAt: &now, OrgID: "org_reader", ProjectID: "proj_app",
			PinnedCommit: "approved", Steps: []run.PipelineStep{{Name: "gate", Type: run.StepApproval}}},
		{ID: "run_gate", Kind: run.KindApproval, ParentID: &parent, StepIndex: &step, StepName: "gate",
			Status: run.StatusPendingApproval, CreatedAt: now, OrgID: "org_reader"},
	} {
		if err := runs.Save(ctx, r); err != nil {
			t.Fatalf("Save(%s) error = %v", r.ID, err)
		}
	}
	return New(runs, &fakeSubmitter{run: &run.Run{ID: "run_x"}}, zap.NewNop(),
		WithGrants(grant.NewMemStore(), true), WithOrgs(orgs), WithUsers(users), WithBranchGaps(gaps),
		WithProjects(projects),
		WithAttention(&attention.Source{Runs: runs, Timing: attention.DefaultTiming(30*time.Second,
			3*time.Second, 10*time.Second, 10*time.Second)})).Handler(), reader
}

// TestApproversSeeHowFarTheBranchMoved pins that each answer an approver decides from carries the
// commit the approval covers and how far the branch has moved past it, and that a project is read
// only for a run the caller may see.
func TestApproversSeeHowFarTheBranchMoved(t *testing.T) {
	t.Parallel()
	gaps := &testGaps{gap: project.BranchGap{State: project.GapAhead, Branch: "main", Tip: "pushed", Ahead: 3}}
	handler, reader := gapServer(t, gaps, nil)
	get := func(path string, into any) {
		t.Helper()
		gaps.asked = nil
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req = req.WithContext(context.WithValue(req.Context(), actorKey{},
			Actor{UserID: reader.ID, Role: user.RoleViewer, Name: "reader"}))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s, want 200", path, rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		if slices.Contains(gaps.asked, "run_theirs") {
			t.Errorf("GET %s read the project of a run the caller may not see", path)
		}
	}
	check := func(what, commit string, gap *project.BranchGap) {
		t.Helper()
		if commit != "approved" {
			t.Errorf("%s names commit %q, want the approved one", what, commit)
		}
		if diff := cmp.Diff(&gaps.gap, gap); diff != "" {
			t.Errorf("%s gap mismatch (-want +got):\n%s", what, diff)
		}
	}

	var steps approvalsResponse
	get("/v1/approvals", &steps)
	if len(steps.Approvals) != 1 {
		t.Fatalf("GET /v1/approvals listed %d steps, want 1", len(steps.Approvals))
	}
	check("the waiting step", steps.Approvals[0].PinnedCommit, steps.Approvals[0].BranchGap)
	shown := steps.Approvals[0].StateDigest

	var held runDetail
	get("/v1/runs/run_held", &held)
	check("the held run", held.PinnedCommit, held.BranchGap)

	var needs attentionResponse
	get("/v1/attention", &needs)
	if len(needs.Items) != 2 {
		t.Fatalf("GET /v1/attention listed %d items, want 2", len(needs.Items))
	}
	for _, it := range needs.Items {
		if it.Main.Approval == nil {
			t.Fatalf("item %s carries no approval", it.Key)
		}
		check("item "+it.Key, it.Main.Approval.PinnedCommit, it.Main.Approval.BranchGap)
	}

	// Another push moves the branch and changes nothing the approval releases, so a decision made
	// against what was shown before it still stands.
	gaps.gap.Ahead = 4
	get("/v1/approvals", &steps)
	check("the waiting step after a push", steps.Approvals[0].PinnedCommit, steps.Approvals[0].BranchGap)
	if steps.Approvals[0].StateDigest != shown {
		t.Error("a push changed the digest a decision binds to")
	}
}

// TestApproversSeeHowLongTheApprovalLasts pins that each answer an approver decides a workflow from
// carries how many hours the approval lasts, the default when the project sets none and nothing when
// it sets no limit, and that a held run, which no such limit covers, never carries one.
func TestApproversSeeHowLongTheApprovalLasts(t *testing.T) {
	t.Parallel()
	hours := func(n int) *int { return &n }
	tests := []struct {
		// Limit is what the project sets.
		Limit *int
		// Want is the limit the workflow's answers carry.
		Want int
	}{{ // Test 0: A project that sets none has the default.
		Limit: nil, Want: project.DefaultApprovalMaxAgeHours,
	}, { // Test 1: A project's own limit is shown.
		Limit: hours(8), Want: 8,
	}, { // Test 2: No limit shows nothing.
		Limit: hours(0), Want: 0,
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			// A server that cannot read branches still says how long an approval lasts.
			handler, reader := gapServer(t, nil, test.Limit)
			get := func(path string, into any) {
				t.Helper()
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req = req.WithContext(context.WithValue(req.Context(), actorKey{},
					Actor{UserID: reader.ID, Role: user.RoleViewer, Name: "reader"}))
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("GET %s = %d %s, want 200", path, rec.Code, rec.Body.String())
				}
				if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
					t.Fatalf("decode %s: %v", path, err)
				}
			}
			got := map[string]int{}
			var steps approvalsResponse
			get("/v1/approvals", &steps)
			for _, s := range steps.Approvals {
				got["panel "+s.RunID] = s.ApprovalMaxAgeHours
			}
			for _, id := range []string{"run_flow", "run_held"} {
				var detail runDetail
				get("/v1/runs/"+id, &detail)
				got["page "+id] = detail.ApprovalMaxAgeHours
			}
			var needs attentionResponse
			get("/v1/attention", &needs)
			for _, it := range needs.Items {
				if it.Main.Approval == nil {
					t.Fatalf("item %s carries no approval", it.Key)
				}
				got["attention "+it.RunID] = it.Main.Approval.ApprovalMaxAgeHours
			}
			want := map[string]int{
				"panel run_flow": test.Want, "page run_flow": test.Want, "attention run_flow": test.Want,
				"page run_held": 0, "attention run_held": 0,
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("limits mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
