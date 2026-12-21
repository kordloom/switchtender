package pgstore

import "github.com/kordloom/switchtender/internal/audit"

// The conditions the trail's default view is read by are written out as literals, in the queries
// and in the partial indexes alike: the planner uses a partial index only for a query it can prove
// implies the index's condition, and it proves nothing about a bound parameter.
const (
	// spanMarked holds for a row wearing the actor and method of a span beat.
	spanMarked = `actor = '` + audit.SpanActor + `' AND method = '` + audit.SpanMethod + `'`
	// notSpanMarked holds for every other row, which is every ordinary entry.
	notSpanMarked = `NOT (` + spanMarked + `)`
	// doubtfulSpan holds for a marked row whose path is not certainly a beat's. Such a row is read
	// and judged by audit.IsSpanMarker, so a forged beat still shows in the trail.
	doubtfulSpan = spanMarked + ` AND path !~ '` + exactBeatPath + `'`
)

// exactBeatPath matches only a path that is certainly one audit.SpanPath wrote: plain decimal
// numbers with no leading zeros, a beat and a cadence above zero, and few enough digits to fit any
// integer. It may miss a real beat with longer numbers, which is then read and judged in Go, and it
// must never match anything audit.ParseSpanPath refuses.
const exactBeatPath = `^/span/[1-9][0-9]{0,17}[?]count=(0|[1-9][0-9]{0,17})&cadence_s=[1-9][0-9]{0,8}$`

// auditBeatIndexes serve ListWithoutBeats, part of schema. Beats outnumber every other entry on a
// quiet install, and without these the trail's default page read all of them.
const auditBeatIndexes = `
CREATE INDEX IF NOT EXISTS idx_audit_not_span ON audit_entries(seq) WHERE ` + notSpanMarked + `;
CREATE INDEX IF NOT EXISTS idx_audit_span_doubt ON audit_entries(seq) WHERE ` + doubtfulSpan + `;
`
