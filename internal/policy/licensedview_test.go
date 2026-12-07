package policy

import (
	"strings"
	"testing"
	"time"

	"github.com/kordloom/switchtender/internal/license"
	"github.com/kordloom/switchtender/internal/paid"
	"github.com/kordloom/switchtender/internal/run"
)

// denyingRego is a compiled Rego program that refuses every run, holds it, and demands a second
// approver, so a test can see which of those survive the license view.
type denyingRego struct{}

func (denyingRego) Package() string   { return "data.switchtender" }
func (denyingRego) Reads(string) bool { return false }
func (denyingRego) Evaluate(*run.Run) paid.RegoDecision {
	return paid.RegoDecision{Deny: []string{"refused"}, Hold: []string{"held"},
		RequireDistinctApprover: true, PlanGate: true}
}

// compiledRego returns uncompiledRego with denyingRego behind it, as the paid build holds it.
func compiledRego() *RegoProgram {
	p := uncompiledRego()
	p.compiled = denyingRego{}
	return p
}

// withLicense installs l for the rest of the test and restores the license in force before it.
func withLicense(t *testing.T, l *license.License) {
	t.Helper()
	held := license.Current()
	t.Cleanup(func() { license.Set(held) })
	license.Set(l)
}

// TestTheLicenseDecidesWhatAStoredRuleDoes pins that a rule does only what the install's license
// covers, however the rule reached the database. A rule the license covers, live or lapsed, is
// evaluated as it is. A rule it never covered holds the runs its free criteria cover and does
// nothing else: no refusal, no scope, no floor, no second approver. Before this, the license was
// asked only where a rule was written, so a restored backup or a direct edit gave a Community or
// Pro install separation of duties and gave an unlicensed paid build the whole engine.
//
// Not parallel: the license is process state.
func TestTheLicenseDecidesWhatAStoredRuleDoes(t *testing.T) {
	deny := &Policy{ID: "pol_deny", Name: "no rm", Effect: EffectDeny, Tool: run.ToolBash,
		MaxDestroy: DisabledMaxDestroy}
	distinct := &Policy{ID: "pol_sod", Name: "two people", Tool: run.ToolBash,
		RequireDistinctApprover: true, MaxDestroy: DisabledMaxDestroy}
	scoped := &Policy{ID: "pol_svc", Name: "svc only", Tool: run.ToolBash, Account: "svc",
		MaxDestroy: DisabledMaxDestroy}
	floor := &Policy{ID: "pol_floor", Name: "high risk", Tool: run.ToolBash, MinRisk: run.RiskHigh,
		MaxDestroy: DisabledMaxDestroy}
	rego := &Policy{ID: "pol_rego", Name: "opa gate", Rego: compiledRego(),
		MaxDestroy: DisabledMaxDestroy}
	r := &run.Run{Actor: "dev-lead", ActorType: "session", ActorUserID: "usr_other",
		Account: "other", Tool: run.ToolBash, Command: "rm -f x"}

	tests := []struct {
		// Name says which license and build the case stands for.
		Name string
		// License is the license installed, nil for none.
		License *license.License
		// Absent drops the paid policy code from the build, as a Community binary is.
		Absent bool
		// WantPro is whether the license evaluates deny rules and floors.
		WantPro bool
		// WantTeam is whether the license evaluates scope, a second approver, and Rego.
		WantTeam bool
	}{{ // Test 0: A paid build with no license evaluates no paid rule.
		Name: "no license",
	}, { // Test 1: A live Pro license evaluates deny and floors, and none of Team.
		Name: "pro live", License: ladderLicense(license.TierPro, 24*time.Hour), WantPro: true,
	}, { // Test 2: A lapsed Pro license keeps what Pro evaluated, and still none of Team.
		Name: "pro lapsed", License: ladderLicense(license.TierPro, -time.Hour), WantPro: true,
	}, { // Test 3: A live Team license evaluates everything.
		Name: "team live", License: ladderLicense(license.TierTeam, 24*time.Hour), WantPro: true,
		WantTeam: true,
	}, { // Test 4: A lapsed Team license takes nothing that was holding runs.
		Name: "team lapsed", License: ladderLicense(license.TierTeam, -time.Hour), WantPro: true,
		WantTeam: true,
	}, { // Test 5: A Community build evaluates no paid rule, whatever license it holds.
		Name: "community build", License: ladderLicense(license.TierTeam, 24*time.Hour),
		Absent: true,
	}}
	for i, test := range tests {
		withLicense(t, test.License)
		if test.Absent {
			license.Uncarry(license.FeaturePolicyRules, license.FeaturePolicyFull)
		}
		set := []*Policy{deny, distinct, scoped, floor, rego}
		view := licensedView(set)
		for j, want := range []bool{test.WantPro, test.WantTeam, test.WantTeam, test.WantPro,
			test.WantTeam} {
			got := view[j]
			if want {
				if got != set[j] {
					t.Errorf("Test %d (%s): %s was rewritten under a license that covers it",
						i, test.Name, set[j].Name)
				}
				continue
			}
			if got == set[j] {
				t.Errorf("Test %d (%s): %s passed through under a license that does not cover it",
					i, test.Name, set[j].Name)
				continue
			}
			if got.Advanced() && got.Rego == nil {
				t.Errorf("Test %d (%s): %s kept a paid criterion: %+v", i, test.Name, got.Name, got)
			}
			if got.Rego == nil && !strings.Contains(got.Name, "held, not evaluated") {
				t.Errorf("Test %d (%s): hold named %q, want the license's refusal in it",
					i, test.Name, got.Name)
			}
		}

		// End to end, through the engine this build runs.
		if gotDistinct := RequireDistinct([]*Policy{distinct}, r); gotDistinct != test.WantTeam {
			t.Errorf("Test %d (%s): RequireDistinct() = %v, want %v",
				i, test.Name, gotDistinct, test.WantTeam)
		}
		if Requiring([]*Policy{distinct}, r) == nil {
			t.Errorf("Test %d (%s): the separation rule stopped holding its runs", i, test.Name)
		}
		gotDeny := Denying([]*Policy{rego}, r) != nil
		if gotDeny != test.WantTeam {
			t.Errorf("Test %d (%s): Rego refused = %v, want %v", i, test.Name, gotDeny, test.WantTeam)
		}
		if gotDistinct := RequireDistinct([]*Policy{rego}, r); gotDistinct != test.WantTeam {
			t.Errorf("Test %d (%s): Rego demanded a second approver = %v, want %v",
				i, test.Name, gotDistinct, test.WantTeam)
		}
		held := Requiring([]*Policy{rego}, r)
		switch {
		case held == nil:
			t.Errorf("Test %d (%s): the Rego policy stopped holding its runs", i, test.Name)
		case !test.WantTeam && !strings.Contains(held.Name, "held, not evaluated"):
			t.Errorf("Test %d (%s): Rego hold named %q, want the license's refusal in it",
				i, test.Name, held.Name)
		}

		if test.Absent {
			license.Carry(license.FeaturePolicyRules, license.FeaturePolicyFull)
		}
	}

	// The stored rules are never rewritten, so a restore and the in-force digest still see them.
	if deny.Effect != EffectDeny || !distinct.RequireDistinctApprover || scoped.Account != "svc" ||
		floor.MinRisk != run.RiskHigh || !rego.Rego.Evaluable() {
		t.Error("the license view changed a stored rule")
	}
}
