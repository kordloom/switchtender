package dispatch

import (
	"fmt"
	"io/fs"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/kordloom/switchtender/internal/license"
	"github.com/kordloom/switchtender/internal/policy"
	"github.com/kordloom/switchtender/internal/policytest"
	"github.com/kordloom/switchtender/internal/run"
)

// TestARuleTheLicenseDoesNotCoverPinsNothing pins that a run is fetched for and pinned only on
// account of rules this install evaluates. A stored rule the license never covered is a plain hold
// that weighs no content, and it still fetched the project and pinned every run its hold did not
// reach, so those runs were refused once the branch moved. A lapsed license keeps its rules in
// force, so it keeps fetching and pinning.
func TestARuleTheLicenseDoesNotCoverPinsNothing(t *testing.T) {
	// Not parallel: the license is process state.
	lic := func(tier string, expires time.Duration) *license.License {
		return &license.License{Claims: license.Claims{
			V: 1, ID: "lic_pin", Org: "Example", Tier: tier, Hosts: "500",
			Issued:  time.Now().Add(-72 * time.Hour).Format(time.RFC3339),
			Expires: time.Now().Add(expires).Format(time.RFC3339),
		}}
	}
	// Each rule is scoped to another tool, so the hold an uncovered one becomes does not reach the
	// run, which is the run that was pinned for nothing.
	floor := func(t *testing.T) *policy.Policy {
		t.Helper()
		return &policy.Policy{ID: "pol_floor", Name: "permanent changes", Tool: run.ToolBash,
			Reversibility: run.Irreversible, MaxDestroy: policy.DisabledMaxDestroy}
	}
	rego := func(t *testing.T) *policy.Policy {
		t.Helper()
		return &policy.Policy{ID: "pol_rego", Name: "opa gate", Rego: policytest.StoredRego(t),
			MaxDestroy: policy.DisabledMaxDestroy}
	}
	tests := []struct {
		License  *license.License
		Rule     func(t *testing.T) *policy.Policy
		DryRun   bool
		WantRead bool
	}{{ // Test 0: No license covers no reversibility floor.
		Rule: floor,
	}, { // Test 1: A live Pro license covers the floor.
		License: lic(license.TierPro, time.Hour), Rule: floor, WantRead: true,
	}, { // Test 2: A lapsed one keeps it in force.
		License: lic(license.TierPro, -time.Hour), Rule: floor, WantRead: true,
	}, { // Test 3: No license covers no Rego policy.
		Rule: rego,
	}, { // Test 4: Nor does Pro.
		License: lic(license.TierPro, time.Hour), Rule: rego,
	}, { // Test 5: Nor for a dry run, which a Rego policy in force always reads.
		License: lic(license.TierPro, time.Hour), Rule: rego, DryRun: true,
	}, { // Test 6: A live Team license covers it.
		License: lic(license.TierTeam, time.Hour), Rule: rego, WantRead: true,
	}, { // Test 7: A lapsed one keeps it in force.
		License: lic(license.TierTeam, -time.Hour), Rule: rego, DryRun: true, WantRead: true,
	}}
	held := license.Current()
	t.Cleanup(func() { license.Set(held) })
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			f := newRegradeFixture(t, restartProject, nil, nil)
			license.Set(test.License)
			r := &run.Run{Tool: run.ToolAnsible, Playbook: "site.yml", ProjectID: f.Project.ID,
				DryRun: test.DryRun}
			rules := []*policy.Policy{test.Rule(t)}
			if diff := cmp.Diff(test.WantRead, policy.ReadsSource(rules, r)); diff != "" {
				t.Errorf("ReadsSource() mismatch (-want +got):\n%s", diff)
			}
			if err := f.D.refreshForGate(rules, r); err != nil {
				t.Fatalf("refreshForGate() error = %v", err)
			}
			want := ""
			if test.WantRead {
				want = gitHead(t, f.Repo)
			}
			if r.PinnedCommit != want || r.PinnedByGate != test.WantRead {
				t.Errorf("pin = %q (by gate %v), want %q", r.PinnedCommit, r.PinnedByGate, want)
			}
			// A checkout exists only once something fetched the project.
			err := f.Syncer.ReadCommit(f.Project.ID, gitHead(t, f.Repo),
				func(fs.FS, string) error { return nil })
			if diff := cmp.Diff(test.WantRead, err == nil); diff != "" {
				t.Errorf("project fetched mismatch (-want +got):\n%s\n%v", diff, err)
			}
		})
	}
}
