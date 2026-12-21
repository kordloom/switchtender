package dispatch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/kordloom/switchtender/internal/policy"
	"github.com/kordloom/switchtender/internal/roundhouse"
	"github.com/kordloom/switchtender/internal/run"
)

// TestARetryOfFailedShardsKeepsTheSplitsCommit covers retrying a split after a push. The retry runs
// the commit the split ran, so every shard of one split runs the same code. One an approval stands
// in front of would be refused when it was claimed, after somebody had approved it, so it is refused
// before anyone is asked.
func TestARetryOfFailedShardsKeepsTheSplitsCommit(t *testing.T) {
	t.Parallel()
	tests := []struct {
		// Held is whether a rule holds the retry.
		Held bool
		// Moved is whether a push lands after the split ran.
		Moved bool
		Want  error
	}{{ // Test 0: Nobody has to approve it, and the branch moved: it runs the split's commit.
		Moved: true,
	}, { // Test 1: A person has to approve it, and the branch moved: it is refused at once.
		Held: true, Moved: true, Want: ErrSplitMoved,
	}, { // Test 2: A person has to approve it, and the branch stayed: it waits for them.
		Held: true,
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			rules := excludeDryRuns(t)
			f := newRegradeFixture(t, restartProject, rules, nil)
			graded := gitHead(t, f.Repo)
			count := 2
			parent := &run.Run{ID: "run_split", Kind: run.KindSplit, Status: run.StatusFailed,
				Tool: run.ToolAnsible, Playbook: "site.yml", Inventory: "hosts.ini", DryRun: true,
				ProjectID: f.Project.ID, PinnedCommit: graded, PinnedByGate: true, ShardCount: &count,
				CreatedAt: f.D.now()}
			if err := f.D.store.Save(ctx, parent); err != nil {
				t.Fatalf("Save(parent) error = %v", err)
			}
			for i, status := range []run.Status{run.StatusSucceeded, run.StatusFailed} {
				idx := i
				if err := f.D.store.Save(ctx, &run.Run{ID: fmt.Sprintf("run_split_%d", i),
					ParentID: &parent.ID, ShardIndex: &idx, ShardCount: &count, Status: status,
					Limit: fmt.Sprintf("web0%d", i+1), CreatedAt: f.D.now()}); err != nil {
					t.Fatalf("Save(shard) error = %v", err)
				}
			}
			if test.Held {
				if err := rules.Save(ctx, &policy.Policy{ID: "pol_all", Name: "hold everything",
					Effect: policy.EffectRequireApproval, MaxDestroy: policy.DisabledMaxDestroy}); err != nil {
					t.Fatalf("Save(policy) error = %v", err)
				}
			}
			if test.Moved {
				commitTree(t, f.Repo, readmeOnly)
			}
			moved := gitHead(t, f.Repo)

			retry, err := f.D.RetryFailedShards(ctx, parent.ID, run.WithActor("alice"))
			if !errors.Is(err, test.Want) {
				t.Fatalf("RetryFailedShards() error = %v, want %v", err, test.Want)
			}
			if test.Want != nil {
				want := fmt.Sprintf("this split ran commit %s and the project now holds %s: submit the "+
					"split again", graded, moved)
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not say %q", err, want)
				}
				runs, lerr := f.D.store.List(ctx)
				if lerr != nil {
					t.Fatalf("List() error = %v", lerr)
				}
				for _, r := range runs {
					if r.RetryOf != nil {
						t.Errorf("a refused retry was stored as %s, %s", r.ID, r.Status)
					}
				}
				return
			}
			wantStatus := run.StatusPending
			if test.Held {
				wantStatus = run.StatusPendingApproval
			}
			if retry.PinnedCommit != graded || retry.PinnedByGate == test.Held {
				t.Errorf("retry pin = %q (by gate %v), want the split's %q", retry.PinnedCommit,
					retry.PinnedByGate, graded)
			}
			shards, err := f.D.store.Shards(ctx, retry.ID)
			if err != nil || len(shards) != 1 {
				t.Fatalf("Shards() = %d shards, %v, want the one that failed", len(shards), err)
			}
			if test.Held && shards[0].Status != wantStatus {
				t.Errorf("shard status = %q, want %q", shards[0].Status, wantStatus)
			}
			shard := shards[0].Clone()
			spec := roundhouse.Spec{Playbook: shard.Playbook}
			cleanup, err := f.D.resolveProject(ctx, shard, &spec)
			defer cleanup()
			if err != nil {
				t.Fatalf("resolveProject() error = %v", err)
			}
			if shard.CommitSHA != graded {
				t.Errorf("shard CommitSHA = %q, want the split's commit %q", shard.CommitSHA, graded)
			}
			checkRole(t, spec, restartRole)
		})
	}
}
