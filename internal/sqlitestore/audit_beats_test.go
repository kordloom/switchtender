package sqlitestore

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kordloom/switchtender/internal/audit"
	"github.com/kordloom/switchtender/internal/audittest"
)

// openAudits opens a fresh database and returns its audit store.
func openAudits(t *testing.T) *auditStore {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "beats.db"))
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

// TestBeatPageShowsAPathPastANULByte pins that a path that reads as a beat up to a NUL byte still
// shows. SQLite's string functions stop at one, so a test built on them alone would hide the entry.
func TestBeatPageShowsAPathPastANULByte(t *testing.T) {
	t.Parallel()
	s := openAudits(t)
	path := audit.SpanPath(1, 0, 60) + "\x00 hidden"
	if err := s.Append(t.Context(), &audit.Entry{ID: audit.NewID(), At: time.Now(),
		Actor: audit.SpanActor, Method: audit.SpanMethod, Path: path}); err != nil {
		t.Fatalf("Append() error = %v", err)
	}
	page, err := s.ListWithoutBeats(t.Context(), 10)
	if err != nil {
		t.Fatalf("ListWithoutBeats() error = %v", err)
	}
	if len(page) != 1 || page[0].Path != path {
		t.Errorf("ListWithoutBeats() = %d entries, want the forged one", len(page))
	}
}

// TestBeatPagePlans pins that both reads behind the trail's default page walk their own partial
// index in order. Without one the page still comes back right, by reading every beat in the chain.
func TestBeatPagePlans(t *testing.T) {
	t.Parallel()
	s := openAudits(t)
	tests := []struct {
		// Query is the shape the store issues.
		Query string
		// WantIndex is the index the plan must name.
		WantIndex string
	}{{ // Test 0: The entries that wear no span marker.
		Query:     `SELECT id FROM audit_entries WHERE ` + notSpanMarked + ` ORDER BY seq DESC LIMIT ?`,
		WantIndex: "idx_audit_not_span",
	}, { // Test 1: The marked entries that are not certainly beats.
		Query: `SELECT id FROM ` + doubtfulSpanRows + ` WHERE ` + doubtfulSpan +
			` AND seq > ? ORDER BY seq DESC`,
		WantIndex: "idx_audit_span_doubt",
	}}
	for testNum, test := range tests {
		rows, err := s.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+test.Query, 0)
		if err != nil {
			t.Fatalf("test %d: explain error = %v", testNum, err)
		}
		var steps []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatalf("test %d: scan plan error = %v", testNum, err)
			}
			steps = append(steps, detail)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("test %d: read plan error = %v", testNum, err)
		}
		_ = rows.Close()
		plan := strings.Join(steps, "; ")
		if !strings.Contains(plan, test.WantIndex) || strings.Contains(plan, "TEMP B-TREE") {
			t.Errorf("test %d: plan = %q, want %s and no sort", testNum, plan, test.WantIndex)
		}
	}
}
