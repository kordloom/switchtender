package audit

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"
)

// memStore is an in-memory audit Store guarded by a mutex.
type memStore struct {
	// mu guards entries, anchors, and attestations.
	mu sync.RWMutex
	// entries holds every appended entry in chain order.
	entries []*Entry
	// ids holds the id of every appended entry, so an id is appended once, as the database stores
	// refuse a second row under one primary key.
	ids map[string]bool
	// installID stamps every appended entry, empty when no identity is bound.
	installID string
	// anchors holds every recorded anchor.
	anchors []*Anchor
	// attestations holds every recorded witness attestation, at most one per seq, kind, and key id.
	attestations []*WitnessAttestation
}

// SaveAnchor records one anchor.
func (m *memStore) SaveAnchor(_ context.Context, a *Anchor) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *a
	m.anchors = append(m.anchors, &cp)
	return nil
}

// Anchors returns every anchor at or below seq, oldest first. A seq of zero or less returns all.
func (m *memStore) Anchors(_ context.Context, seq int64) ([]*Anchor, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Anchor, 0, len(m.anchors))
	for _, a := range m.anchors {
		if seq > 0 && a.Seq > seq {
			continue
		}
		cp := *a
		out = append(out, &cp)
	}
	// Ties break on id, matching both SQL stores, so all three return the same order.
	sort.Slice(out, func(i, j int) bool {
		if out[i].Seq == out[j].Seq {
			return out[i].ID < out[j].ID
		}
		return out[i].Seq < out[j].Seq
	})
	return out, nil
}

// DeleteAnchor removes the anchor with the given id, or reports ErrAnchorNotFound.
func (m *memStore) DeleteAnchor(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, a := range m.anchors {
		if a.ID == id {
			m.anchors = append(m.anchors[:i], m.anchors[i+1:]...)
			return nil
		}
	}
	return fmt.Errorf("delete anchor %s: %w", id, ErrAnchorNotFound)
}

// SaveAttestation records one witness attestation, first write wins. A record already held at the
// same seq, kind, and key id is settled by ResolveHeldAttestation and never changed.
func (m *memStore) SaveAttestation(_ context.Context, a *WitnessAttestation) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, held := range m.attestations {
		if held.Seq == a.Seq && held.Kind == a.Kind && held.KeyID == a.KeyID {
			return ResolveHeldAttestation(held, a)
		}
	}
	cp := *a
	m.attestations = append(m.attestations, &cp)
	return nil
}

// Attestations returns every witness attestation at or below seq, oldest first with ties broken on
// id. A seq of zero or less returns all.
func (m *memStore) Attestations(_ context.Context, seq int64) ([]*WitnessAttestation, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*WitnessAttestation, 0, len(m.attestations))
	for _, a := range m.attestations {
		if seq > 0 && a.Seq > seq {
			continue
		}
		cp := *a
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Seq == out[j].Seq {
			return out[i].ID < out[j].ID
		}
		return out[i].Seq < out[j].Seq
	})
	return out, nil
}

// DeleteAttestation removes the witness attestation with the given id, or reports
// ErrAttestationNotFound.
func (m *memStore) DeleteAttestation(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, a := range m.attestations {
		if a.ID == id {
			m.attestations = append(m.attestations[:i], m.attestations[i+1:]...)
			return nil
		}
	}
	return fmt.Errorf("delete attestation %s: %w", id, ErrAttestationNotFound)
}

// NewMemStore returns an empty in-memory audit Store.
func NewMemStore() Store {
	return &memStore{}
}

// Append records one entry, linking it to the current head so the chain stays intact. A span
// marker entry is refused: only AppendSpanBeat mints beats. A run's second outcome entry is refused
// with ErrOutcomeRecorded.
func (m *memStore) Append(_ context.Context, e *Entry) error {
	if IsSpanMarker(e) {
		return fmt.Errorf("append audit entry: %w", ErrReservedSpan)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ids[e.ID] {
		return fmt.Errorf("append audit entry %s: %w", e.ID, ErrDuplicateID)
	}
	if runID, ok := OutcomeRunID(e); ok {
		for _, held := range m.entries {
			if heldRun, isOutcome := OutcomeRunID(held); isOutcome && heldRun == runID {
				return fmt.Errorf("append audit entry: run %s: %w", runID, ErrOutcomeRecorded)
			}
		}
	}
	BindEntryInstall(e, m.installID)
	var prev *Entry
	if n := len(m.entries); n > 0 {
		prev = m.entries[n-1]
	}
	cp := *e
	// Same rule as the persistent stores: the recorded time is assigned under the lock that assigns
	// the sequence, so the trail cannot hold an entry whose time precedes the one before it.
	StampAppendTime(prev, &cp, time.Now())
	Link(prev, &cp)
	m.entries = append(m.entries, &cp)
	if m.ids == nil {
		m.ids = map[string]bool{}
	}
	m.ids[cp.ID] = true
	*e = cp
	return nil
}

// AppendSpanBeat mints and appends the next span beat under the append mutex, so the beat read and
// the append are one atomic step and concurrent callers cannot mint the same beat. A time that does
// not advance past the newest beat, or that falls behind the newest entry, is refused with
// ErrClockBehind and nothing is written: a beat's time is a signed claim, so writing a time the
// clock did not read would be a false statement in an attestation. The skipped beat surfaces as a
// reported gap, and its number waits for the next beat the chain accepts. A zero time is read from
// the clock under the mutex.
func (m *memStore) AppendSpanBeat(_ context.Context, at time.Time, cadenceS int) (*Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if at.IsZero() {
		at = time.Now()
	}
	var prev *Entry
	var headSeq int64
	if n := len(m.entries); n > 0 {
		prev = m.entries[n-1]
		headSeq = prev.Seq
	}
	var lastSpanSeq, lastSpanBeat int64
	var lastSpanAt time.Time
	for i := len(m.entries) - 1; i >= 0; i-- {
		e := m.entries[i]
		if e.Actor != SpanActor || e.Method != SpanMethod {
			continue
		}
		// A span-marked entry whose path does not round-trip is an ordinary entry that merely
		// wears the actor, so it is skipped rather than trusted for a beat number.
		if b, _, _, ok := ParseSpanPath(e.Path); ok {
			lastSpanSeq, lastSpanBeat, lastSpanAt = e.Seq, b, e.At
			break
		}
	}
	beat, count := NextSpanBeat(headSeq, lastSpanSeq, lastSpanBeat)
	// The time is checked against the same newest beat the numbering came from, under the same lock,
	// so a clock that stepped backward skips the beat instead of minting one that fails every bundle
	// covering the pair. See CheckBeatAdvance.
	if err := CheckBeatAdvance(at, lastSpanAt, beat); err != nil {
		return nil, fmt.Errorf("append span beat: %w", err)
	}
	if prev != nil {
		if err := CheckBeatAfterHead(at, prev.At, beat); err != nil {
			return nil, fmt.Errorf("append span beat: %w", err)
		}
	}
	e := NewSpanEntry(at, beat, count, cadenceS)
	BindEntryInstall(e, m.installID)
	Link(prev, e)
	m.entries = append(m.entries, e)
	if m.ids == nil {
		m.ids = map[string]bool{}
	}
	m.ids[e.ID] = true
	cp := *e
	return &cp, nil
}

// SpanBeats returns the newest limit span beat entries, oldest first. Near-miss entries that wear
// the span actor without a round-tripping path are ordinary entries and are excluded.
func (m *memStore) SpanBeats(_ context.Context, limit int) ([]*Entry, error) {
	if limit < 1 {
		limit = 1
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []*Entry{}
	for i := len(m.entries) - 1; i >= 0 && len(out) < limit; i-- {
		if !IsSpanMarker(m.entries[i]) {
			continue
		}
		cp := *m.entries[i]
		out = append(out, &cp)
	}
	slices.Reverse(out)
	return out, nil
}

// List returns up to limit entries, newest first.
func (m *memStore) List(_ context.Context, limit int) ([]*Entry, error) {
	if limit < 1 {
		limit = 1
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Entry, 0, len(m.entries))
	for _, e := range m.entries {
		cp := *e
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Seq == out[j].Seq {
			return out[i].ID > out[j].ID
		}
		return out[i].Seq > out[j].Seq
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ListWithoutBeats returns up to limit entries that are not span beats, newest first.
func (m *memStore) ListWithoutBeats(_ context.Context, limit int) ([]*Entry, error) {
	if limit < 1 {
		limit = 1
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []*Entry{}
	for _, e := range m.entries {
		if IsSpanMarker(e) {
			continue
		}
		cp := *e
		out = append(out, &cp)
	}
	return MergeWithoutBeats(out, nil, limit), nil
}

// Entry returns a copy of the entry with this id, or ErrEntryNotFound.
func (m *memStore) Entry(_ context.Context, id string) (*Entry, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, e := range m.entries {
		if e.ID == id {
			cp := *e
			return &cp, nil
		}
	}
	return nil, fmt.Errorf("audit entry %s: %w", id, ErrEntryNotFound)
}

// Chain returns every entry in chain order, oldest first, for verification.
func (m *memStore) Chain(_ context.Context) ([]*Entry, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Entry, 0, len(m.entries))
	for _, e := range m.entries {
		cp := *e
		out = append(out, &cp)
	}
	return out, nil
}

// ChainScan streams every entry above afterSeq in chain order, oldest first. Entries are copied
// before the scan so fn runs without the lock and may keep what it is handed.
func (m *memStore) ChainScan(ctx context.Context, afterSeq int64, fn func(*Entry) error) error {
	entries, err := m.Chain(ctx)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Seq <= afterSeq {
			continue
		}
		if err := fn(e); err != nil {
			return err
		}
	}
	return nil
}

// BindInstall sets the install every later append is stamped with.
func (m *memStore) BindInstall(installID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.installID = installID
}

// BoundInstall returns the install id of the newest entry that carries one.
func (m *memStore) BoundInstall(_ context.Context) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for i := len(m.entries) - 1; i >= 0; i-- {
		if m.entries[i].InstallID != "" {
			return m.entries[i].InstallID, nil
		}
	}
	return "", nil
}
