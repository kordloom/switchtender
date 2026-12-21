package pgstore

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/kordloom/switchtender/internal/audittest"
)

// openAudits opens a fresh database and returns its audit store.
func openAudits(t *testing.T) *auditStore {
	t.Helper()
	shared := os.Getenv("SWITCHTENDER_TEST_POSTGRES_DSN")
	if shared == "" {
		skipOrFail(t, "SWITCHTENDER_TEST_POSTGRES_DSN not set")
	}
	db, err := Open(freshDatabase(t, shared))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db.audits
}

// TestBeatPageReads pins that the trail's default page shows every forged beat and reads no real
// one. See audittest.BeatPageReads.
func TestBeatPageReads(t *testing.T) {
	t.Parallel()
	s := openAudits(t)
	audittest.BeatPageReads(t, s, func(ctx context.Context, limit int) (int, error) {
		_, read, err := s.nearMissBeats(ctx, 0, limit)
		return read, err
	})
}

// TestBeatPagePlans pins that both reads behind the trail's default page walk their own partial
// index in order, on a chain that is nearly all beats. Without one the page still comes back right,
// by reading every beat in the chain. The planner is left with every kind of scan it has.
func TestBeatPagePlans(t *testing.T) {
	t.Parallel()
	s := openAudits(t)
	if _, err := s.db.ExecContext(t.Context(), `
INSERT INTO audit_entries (id, at, actor, method, path, seq)
SELECT 'e' || i, '2026-07-06T00:00:00Z', CASE WHEN i % 100 = 0 THEN 'root' ELSE 'span' END,
	CASE WHEN i % 100 = 0 THEN 'POST' ELSE 'SPAN' END,
	CASE WHEN i % 100 = 0 THEN '/runs' ELSE '/span/' || i || '?count=0&cadence_s=60' END, i
FROM generate_series(1, 20000) AS i`); err != nil {
		t.Fatalf("seed audit entries: %v", err)
	}
	if _, err := s.db.ExecContext(t.Context(), "ANALYZE audit_entries"); err != nil {
		t.Fatalf("analyze audit entries: %v", err)
	}
	tests := []struct {
		// Query is the shape the store issues, with its bind value inlined.
		Query string
		// WantIndex is the index the plan must name.
		WantIndex string
	}{{ // Test 0: The entries that wear no span marker.
		Query:     `SELECT id FROM audit_entries WHERE ` + notSpanMarked + ` ORDER BY seq DESC LIMIT 100`,
		WantIndex: "idx_audit_not_span",
	}, { // Test 1: The marked entries that are not certainly beats.
		Query: `SELECT id FROM audit_entries WHERE ` + doubtfulSpan +
			` AND seq > 0 ORDER BY seq DESC`,
		WantIndex: "idx_audit_span_doubt",
	}}
	for testNum, test := range tests {
		t.Run(fmt.Sprintf("test %d", testNum), func(t *testing.T) {
			rows, err := s.db.QueryContext(t.Context(), "EXPLAIN "+test.Query)
			if err != nil {
				t.Fatalf("explain error = %v", err)
			}
			defer func() { _ = rows.Close() }()
			var steps []string
			for rows.Next() {
				var line string
				if err := rows.Scan(&line); err != nil {
					t.Fatalf("scan plan error = %v", err)
				}
				steps = append(steps, strings.TrimSpace(line))
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("read plan error = %v", err)
			}
			plan := strings.Join(steps, "; ")
			if !strings.Contains(plan, test.WantIndex) || strings.Contains(plan, "Sort") {
				t.Errorf("plan = %q, want %s and no sort", plan, test.WantIndex)
			}
		})
	}
}
