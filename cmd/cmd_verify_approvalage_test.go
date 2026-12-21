package cmd

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kordloom/switchtender/internal/outcome"
)

// TestPrintOutcomeShowsWhatAnApprovedStepWasHeldTo pins what verify prints for the steps of an
// approved workflow: the commit each was pinned to beside what the branch held, and, on the step the
// approval released, when it was given, when the step started, and the limit between them. A step
// that recorded neither prints neither.
func TestPrintOutcomeShowsWhatAnApprovedStepWasHeldTo(t *testing.T) {
	t.Parallel()
	exit := 0
	approved := time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC)
	started := approved.Add(10 * time.Minute)
	body, err := json.Marshal(outcome.Record{RunID: "run_wf", Status: "succeeded", LogSHA256: "abc",
		Children: []outcome.RecordChild{
			{RunID: "run_build", Name: "build", Status: "succeeded", ExitCode: &exit},
			{RunID: "run_ship", Name: "ship", Status: "succeeded", ExitCode: &exit,
				PinnedCommit: "pinned1", BranchTip: "tip1", ApprovalAge: &outcome.RecordApprovalAge{
					ApprovedAt: approved, StartedAt: &started, LimitHours: 24}},
			{RunID: "run_late", Name: "late", Status: "failed", PinnedCommit: "pinned2",
				ApprovalAge: &outcome.RecordApprovalAge{ApprovedAt: approved, LimitHours: 8}},
		}})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	var out strings.Builder
	printOutcome(&out, body)

	for _, want := range []string{
		"    pinned to pinned1, branch at tip1\n",
		"    approved 2026-03-02T09:00:00Z, started 2026-03-02T09:10:00Z, limit 24h, pinned to pinned1\n",
		"    approved 2026-03-02T09:00:00Z, started unknown, limit 8h, pinned to pinned2\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the printed outcome is missing %q:\n%s", want, out.String())
		}
	}
	if got := strings.Count(out.String(), "    approved "); got != 2 {
		t.Errorf("%d steps print an approval age, want 2:\n%s", got, out.String())
	}
	if got := strings.Count(out.String(), "branch at"); got != 1 {
		t.Errorf("%d steps print where the branch was, want 1:\n%s", got, out.String())
	}
}
