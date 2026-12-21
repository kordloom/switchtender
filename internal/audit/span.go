package audit

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

// SpanClaimType is the spec-owned claim type a span beat entry becomes in a bundle, per the
// LoomSpan profile in loomseal FORMAT.md.
const SpanClaimType = "loomseal.span/1"

// SpanActor and SpanMethod mark a chain entry as a span beat. The chain profile hashes actor,
// method, and path, so the beat's payload rides in those fields and is committed by the chain
// link like any other entry.
const (
	SpanActor  = "span"
	SpanMethod = "SPAN"
)

// MethodCLI is the method recorded for a mutation made from the command line, so the trail reads
// the change apart from an HTTP one. It is a state change, counted with the HTTP write methods.
const MethodCLI = "CLI"

// MethodRun is the method recorded for the entry a run's outcome commits when it finishes, so the
// trail reads the record of what a run did apart from the request that asked for it. It is a state
// change, counted with the HTTP write methods.
const MethodRun = "RUN"

// MethodDecision is the method recorded for the entry an approval decision commits, binding the
// deciding actor to a digest of the exact spec decided on, not just to a run id.
const MethodDecision = "DECISION"

// MethodRelease is the method recorded for the entry a workflow step's launch commits before the
// step's record is saved, when a decision released it: the step, the decisions it derives from,
// and digests of its spec and its inputs, under an id fixed by those decisions and the attempt, so
// a second launch of the same attempt finds the first.
const MethodRelease = "RELEASE"

// MethodStart is the method recorded for the entry a run's start commits on a keyed install, after
// the run moved to running and before any tool runs, under an id fixed by the run and its attempt,
// so a run a writer reset to pending after it ran finds the first start and runs nothing.
const MethodStart = "START"

// MethodSchedule is the method recorded for the entry a schedule's fire commits before the run it
// launches exists, so a scheduled run carries creation evidence like any other, for the entry a fire
// the schedule refused commits in its place, and for the entry a fire commits when it is skipped
// because its inventory matched no hosts.
const MethodSchedule = "SCHEDULE"

// MethodToken is the method recorded for the entry a federated identity token's issuance commits,
// naming the run it was minted for and the id of the key that signed it, before the token leaves
// the process.
const MethodToken = "TOKEN"

// SpanPath encodes one beat's payload into the entry path. The encoding is part of what the
// chain hash commits to, so it is fixed: beat in the path, count and cadence as ordered query
// parameters, no escaping needed because every value is a decimal integer.
func SpanPath(beat, count int64, cadenceS int) string {
	return fmt.Sprintf("/span/%d?count=%d&cadence_s=%d", beat, count, cadenceS)
}

// ParseSpanPath decodes a beat path written by SpanPath. It reports ok=false for anything that
// does not round-trip exactly, so a hand-crafted near-miss stays an ordinary entry rather than
// becoming a malformed span claim.
func ParseSpanPath(path string) (beat, count int64, cadenceS int, ok bool) {
	var b, c int64
	var s int
	n, err := fmt.Sscanf(path, "/span/%d?count=%d&cadence_s=%d", &b, &c, &s)
	if err != nil || n != 3 {
		return 0, 0, 0, false
	}
	if SpanPath(b, c, s) != path || b < 1 || c < 0 || s < 1 {
		return 0, 0, 0, false
	}
	return b, c, s, true
}

// IsSpanMarker reports whether the entry is a well-formed span beat: the span actor, the span
// method, and a path that round-trips through ParseSpanPath. The combination is reserved. Every
// reader of the chain, from the beat numbering in AppendSpanBeat to the bundle builder and the
// public feed, treats such an entry as a beat the server minted, so a store must refuse it on any
// path other than AppendSpanBeat or a caller could inject a beat that renumbers the real ones and
// fails every bundle built over the chain. An entry that wears the marker but whose path does not
// round-trip is not a span marker; it stays an ordinary entry everywhere.
func IsSpanMarker(e *Entry) bool {
	if e.Actor != SpanActor || e.Method != SpanMethod {
		return false
	}
	_, _, _, ok := ParseSpanPath(e.Path)
	return ok
}

// NextSpanBeat computes the next beat number and its count from the chain head sequence and the
// newest well-formed span entry's sequence and beat. A lastSpanBeat below one means the chain
// holds no span entry: the first beat is one and its count is every prior entry, which is headSeq
// itself. Otherwise the beat increases by exactly one and the count is the number of entries
// appended after the last span entry.
func NextSpanBeat(headSeq, lastSpanSeq, lastSpanBeat int64) (beat, count int64) {
	if lastSpanBeat < 1 {
		return 1, headSeq
	}
	return lastSpanBeat + 1, headSeq - lastSpanSeq
}

// BeatGranularity is the smallest gap the chain can hold between two beats. A recorded time is
// truncated to microseconds before anything hashes it, so two beats closer together than this land
// on the same stored instant. See Link.
const BeatGranularity = time.Microsecond

// CheckBeatAdvance reports whether a beat carrying at may be appended after the newest beat in the
// chain, which was recorded at prev. It returns a ClockBehindError naming beat and both times when
// the time does not strictly advance. A zero prev means the chain holds no beat yet, so there is
// nothing to advance past.
//
// A verifier fails a bundle outright when a beat's time does not strictly advance past the beat
// before it, unlike a cadence gap, which is only reported with its bounds and duration. Clocks do
// move backward in practice, from an NTP step on a running server, a virtual machine resuming from
// a snapshot, or a restart after an offline correction. The beat is skipped rather than moved
// forward to fit, because a beat's time is a signed claim about when the population was counted:
// writing a time the clock did not read would make the attestation say something false, which is
// the one thing this chain exists to rule out. A skipped beat costs a longer unattested window,
// which the record reports honestly.
func CheckBeatAdvance(at, prev time.Time, beat int64) error {
	if prev.IsZero() {
		return nil
	}
	// Both sides are compared at the granularity the chain stores, since a beat leading the last one
	// by nanoseconds alone is written as the same instant and does not advance.
	at, prev = at.Truncate(BeatGranularity), prev.Truncate(BeatGranularity)
	if at.After(prev) {
		return nil
	}
	return &ClockBehindError{Prev: prev, At: at, Beat: beat}
}

// CheckBeatAfterHead reports whether a beat carrying at may be appended after the chain's newest
// entry, recorded at head. It returns a ClockBehindError naming beat, the head's time, and at when
// the beat would be written behind that entry. A zero head means the chain is empty.
//
// CheckBeatAdvance holds a beat against the newest beat only, and the newest entry is often not a
// beat: a request that took the append lock between the beat's clock reading and the beat reaching
// the store, or a replica whose clock is a few seconds ahead, leaves an ordinary entry dated after
// the beat's time. Written there, the beat makes the chain's recorded times run backward on an
// install where nothing was tampered with, and every bundle over the pair reports a time problem.
// The beat cannot be moved forward to fit, for the same reason a beat behind the last beat cannot,
// so it is refused and its number waits for the next beat. Equal times are fine, as they are
// between any two entries.
func CheckBeatAfterHead(at, head time.Time, beat int64) error {
	if head.IsZero() {
		return nil
	}
	at, head = at.Truncate(BeatGranularity), head.Truncate(BeatGranularity)
	if !at.Before(head) {
		return nil
	}
	return &ClockBehindError{Prev: head, At: at, Beat: beat}
}

// SpanScanLimit returns how many span-marked rows a store may read to answer a request for limit
// well-formed beats.
//
// The well-formedness test stays on the client side: a near-miss row wears the span actor and
// method without a round-tripping path, and it must be skipped without consuming a result slot,
// which the query cannot express. The scan still has to be bounded, or a chain holding fewer beats
// than the caller asked for reads every span-marked row it has, which is the whole table for a
// chain that beats. Four times the limit plus a floor reaches past any realistic run of near-miss
// rows while keeping the read proportional to what was asked for.
func SpanScanLimit(limit int) int {
	const factor, floor = 4, 64
	if limit < 1 {
		limit = 1
	}
	if limit > (math.MaxInt-floor)/factor {
		return math.MaxInt
	}
	return limit*factor + floor
}

// MergeWithoutBeats builds the newest-first page of at most limit entries that ListWithoutBeats
// returns, from two reads a store can make cheaply. others is the newest limit entries that do not
// wear the span actor and method together, newest first. marked is the entries that do wear them, in
// any order: at least the newest limit that are not beats, or every one of those down to the oldest
// entry in others when others is a full page. Beats among them are dropped here.
//
// The split exists because the database can match the marker pair but not the round-trip test that
// makes an entry a beat. Filtering on the pair alone would let anyone who can append an entry as
// actor "span" with method "SPAN" hide it from the default view of the trail, so the marked entries
// are judged here and a near-miss is merged back in its place.
func MergeWithoutBeats(others, marked []*Entry, limit int) []*Entry {
	if limit < 1 {
		limit = 1
	}
	out := slices.Clone(others)
	for _, e := range marked {
		if !IsSpanMarker(e) {
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(a, b *Entry) int {
		if a.Seq != b.Seq {
			return cmp.Compare(b.Seq, a.Seq)
		}
		return strings.Compare(b.ID, a.ID)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// NewSpanEntry builds the chain entry for one beat. It is appended like any mutation, so the
// chain commits to the beat the same way it commits to a change.
func NewSpanEntry(at time.Time, beat, count int64, cadenceS int) *Entry {
	return &Entry{
		ID: NewID(), At: at,
		Actor: SpanActor, Method: SpanMethod, Path: SpanPath(beat, count, cadenceS),
	}
}
