package policy

import (
	"errors"

	"github.com/kordloom/switchtender/internal/license"
)

// licensedView returns the rule set as this install's license lets it be evaluated. Every engine
// call reads the rules through it, so what a rule does follows the license on every build, and not
// only whether the API would let someone write it.
//
// A rule whose paid criteria the license covers, or covered until its term lapsed, is returned as
// it is, so a lapse takes nothing that was holding runs. A rule the license does not cover is
// returned as the Community hold: it holds every run its free criteria cover, named with the
// license's own refusal, and it never refuses, never narrows to an actor or an account, never
// applies a floor, and never demands a second approver. A Rego policy the license does not cover
// is kept uncompiled, so it holds every run and decides nothing else.
//
// Before this view, the check stood only where a rule was written. A rule that reached the database
// another way, a restored backup or a direct edit, did everything it described on a build or a
// license that never paid for it.
//
// The stored rules are not touched: a restore keeps them, the in-force digest names them, and a run
// already held keeps the requirements sealed onto it when it was held.
func licensedView(set []*Policy) []*Policy {
	out := set
	copied := false
	for i, p := range set {
		if p == nil || p.Exempts() || !p.Advanced() {
			continue
		}
		err := AllowRules(p)
		if err == nil || errors.Is(err, license.ErrLapsed) {
			continue
		}
		if !copied {
			out = append([]*Policy(nil), set...)
			copied = true
		}
		out[i] = p.unlicensedHold(err)
	}
	return out
}

// unlicensedHold returns a copy of p reduced to the plain hold a license that does not cover it
// allows, named with the refusal so the run page says which license would evaluate the rule.
func (p *Policy) unlicensedHold(refusal error) *Policy {
	cp := *p
	why := "held, not evaluated: " + refusal.Error()
	if p.Rego != nil {
		// A Rego hold is labeled with its reason when it is decided, so the name stays as it is.
		cp.Rego = p.Rego.unlicensed(why)
		return &cp
	}
	cp.Name = p.Label() + " (" + why + ")"
	cp.Effect = EffectRequireApproval
	cp.Actor, cp.ActorKind, cp.Account = "", "", ""
	cp.MinRisk, cp.Reversibility = "", ""
	cp.RequireDistinctApprover = false
	return &cp
}
