package sqlitestore

import "github.com/kordloom/switchtender/internal/audit"

// The conditions the trail's default view is read by are written out as literals, in the queries
// and in the partial indexes alike: SQLite matches a query to a partial index by its text, and a
// bound parameter matches nothing.
const (
	// spanMarked holds for a row wearing the actor and method of a span beat.
	spanMarked = `actor = '` + audit.SpanActor + `' AND method = '` + audit.SpanMethod + `'`
	// notSpanMarked holds for every other row, which is every ordinary entry.
	notSpanMarked = `NOT (` + spanMarked + `)`
	// doubtfulSpan holds for a marked row whose path is not certainly a beat's. Such a row is read
	// and judged by audit.IsSpanMarker, so a forged beat still shows in the trail.
	doubtfulSpan = spanMarked + ` AND NOT (` + exactBeatPath + `)`
	// doubtfulSpanRows is the table read for those rows, with the index named. Left to choose,
	// SQLite takes idx_audit_span for its equality on both columns and walks every beat.
	doubtfulSpanRows = `audit_entries INDEXED BY idx_audit_span_doubt`
)

// auditBeatIndexes serve ListWithoutBeats, part of schema. Beats outnumber every other entry on a
// quiet install, and without these the trail's default page read all of them.
const auditBeatIndexes = `
CREATE INDEX IF NOT EXISTS idx_audit_not_span ON audit_entries(seq) WHERE ` + notSpanMarked + `;
CREATE INDEX IF NOT EXISTS idx_audit_span_doubt ON audit_entries(seq) WHERE ` + doubtfulSpan + `;
`

// The path audit.SpanPath writes, /span/BEAT?count=COUNT&cadence_s=CADENCE, taken apart from the
// left. SQLite has no regular expressions of its own, so each number is found by trimming digits.
const (
	// pathDigits is the set of characters a number is made of.
	pathDigits = `'0123456789'`
	// fromBeat is the path from the beat number on.
	fromBeat = `substr(path, 7)`
	// afterBeat is the path after the beat number.
	afterBeat = `ltrim(` + fromBeat + `, ` + pathDigits + `)`
	// fromCount is the path from the count on.
	fromCount = `substr(` + afterBeat + `, 8)`
	// afterCount is the path after the count.
	afterCount = `ltrim(` + fromCount + `, ` + pathDigits + `)`
	// fromCadence is the path from the cadence on.
	fromCadence = `substr(` + afterCount + `, 12)`
)

// exactBeatPath holds only for a path that is certainly a beat's: plain decimal numbers with no
// leading zeros, a beat and a cadence above zero, and few enough digits to fit any integer. It may
// miss a real beat with longer numbers, which is then read and judged in Go, and it must never hold
// for anything audit.ParseSpanPath refuses. Its first line refuses a path with a NUL byte or any
// character outside ASCII, since the string functions stop reading at a NUL.
const exactBeatPath = `length(CAST(path AS BLOB)) = length(path)
	AND substr(path, 1, 6) = '/span/'
	AND length(` + fromBeat + `) - length(` + afterBeat + `) BETWEEN 1 AND 18
	AND substr(` + fromBeat + `, 1, 1) <> '0'
	AND substr(` + afterBeat + `, 1, 7) = '?count='
	AND length(` + fromCount + `) - length(` + afterCount + `) BETWEEN 1 AND 18
	AND (substr(` + fromCount + `, 1, 1) <> '0'
		OR length(` + fromCount + `) - length(` + afterCount + `) = 1)
	AND substr(` + afterCount + `, 1, 11) = '&cadence_s='
	AND length(` + fromCadence + `) BETWEEN 1 AND 9
	AND substr(` + fromCadence + `, 1, 1) <> '0'
	AND ltrim(` + fromCadence + `, ` + pathDigits + `) = ''`
