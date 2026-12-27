package watch

import (
	"context"
	"errors"
	"sync/atomic"
	"time"
)

const checkoutProofCohortWindow = 5 * time.Millisecond

// SnapshotJournal is a fail-closed kernel observation established around a
// complete inventory scan. Current only proves that no selected change has
// been reported. A private observation can also re-read a proven save.
type SnapshotJournal struct {
	platform *platformSnapshotJournal
}

// ScanTracked establishes platform watches before the inventory reads their
// directories and files. Unsupported roots still receive a complete scan and
// return a nil journal so callers retain their ordinary verification path.
func ScanTracked(ctx context.Context, options Options, previous Snapshot) (Snapshot, *SnapshotJournal, error) {
	return new(journalSetup).scanTracked(ctx, options, previous, reuseUnchangedSnapshot)
}

func (setup *journalSetup) scanTracked(ctx context.Context, options Options, previous Snapshot, reuse snapshotReuse) (Snapshot, *SnapshotJournal, error) {
	pinned, err := Pin(options)
	if err != nil {
		return Snapshot{}, nil, err
	}
	journal := setup.open(pinned)
	snapshot, err := scan(ctx, pinned, previous, journal, reuse)
	if err != nil {
		if journal != nil {
			err = errors.Join(err, journal.close())
		}
		return Snapshot{}, nil, err
	}
	if journal == nil {
		return snapshot, nil, nil
	}
	return finishTrackedScan(ctx, pinned, previous, snapshot, journal)
}

func finishTrackedScan(ctx context.Context, options Options, previous, snapshot Snapshot, journal *platformSnapshotJournal) (Snapshot, *SnapshotJournal, error) {
	if !journal.hasCoverage() {
		return snapshot, nil, journal.close()
	}
	current, err := journal.current(ctx)
	if current && err == nil {
		journal.settle()
		return snapshot, &SnapshotJournal{platform: journal}, nil
	}
	if err := errors.Join(err, journal.close()); err != nil {
		return Snapshot{}, nil, err
	}
	// The observation saw a change during the inventory. Start a new
	// portable proof from the previously published inputs, not this scan. A
	// first scan has none. Its files then need the same checks as any
	// inventory, but not another read.
	if previous.Revision == "" {
		previous = snapshot
	}
	snapshot, err = ScanReuse(ctx, options, previous)
	return snapshot, nil, err
}

// Current reports whether the journal has observed no change, overflow,
// invalidation, or watch loss. Once false, a journal never becomes current.
func (j *SnapshotJournal) Current(ctx context.Context) (bool, error) {
	if j == nil || j.platform == nil {
		return false, nil
	}
	return j.platform.current(ctx)
}

// Close releases platform watch resources. It is safe to call repeatedly.
func (j *SnapshotJournal) Close() error {
	if j == nil || j.platform == nil {
		return nil
	}
	return j.platform.close()
}

type snapshotObservationState struct {
	setup    journalSetup
	options  Options
	previous Snapshot
	journal  *SnapshotJournal
	onScan   func(Snapshot)
	closed   bool
	// keepsCursors keeps the directories of a large checkout with links open
	// between two walks.
	keepsCursors bool
	// fullScans holds the reason while there is no complete journal. Status
	// reads it.
	fullScans atomic.Pointer[string]
}

// NewSnapshotObservation batches concurrent callers like NewObservation and,
// where the platform can prove an unchanged tracked snapshot, reuses that
// proof for later callers. Unsupported or invalidated journals fail closed to
// a new complete tracked scan.
func NewSnapshotObservation(options Options, initial Snapshot, onScan func(Snapshot)) *Observation[Snapshot] {
	return observeSnapshot(&snapshotObservationState{options: options, previous: initial, onScan: onScan})
}

// NewNativeSnapshotObservation is NewSnapshotObservation for a checkout
// without an index. Like NewCheckoutSnapshotObservation, it can rely on the
// watches of the directories where the system reports no file events.
func NewNativeSnapshotObservation(options Options, initial Snapshot) *Observation[Snapshot] {
	state := &snapshotObservationState{options: options, previous: initial}
	state.setup.allowDirectories()
	return observeSnapshot(state)
}

func observeSnapshot(state *snapshotObservationState) *Observation[Snapshot] {
	observation := newObservationWithCleanup(state.scanner(reuseUnchangedSnapshot), state.close)
	observation.fullScans = &state.fullScans
	return observation
}

// NewCheckoutSnapshotObservation uses the indexed checkout verifier when
// the platform has no authoritative event journal for this observation.
func NewCheckoutSnapshotObservation(options Options, initial Snapshot, onScan func(Snapshot)) *Observation[Snapshot] {
	state := &snapshotObservationState{options: options, previous: initial, onScan: onScan, keepsCursors: true}
	state.keepCursors()
	state.setup.allowDirectories()
	observation := newObservationWithCleanup(state.scanner(reuseCheckoutSnapshot), state.close)
	observation.pollScan = state.scanner(reusePolledCheckout)
	observation.fullScans = &state.fullScans
	observation.startDelay = checkoutProofCohortWindow
	return observation
}

func (s *snapshotObservationState) scanner(reuse snapshotReuse) func(context.Context) (Snapshot, error) {
	return func(ctx context.Context) (Snapshot, error) {
		return s.scan(ctx, reuse)
	}
}

// Observation serializes scan calls. The state therefore needs no second
// mutex; its cleanup runs only after Observation has joined active work.
func (s *snapshotObservationState) scan(ctx context.Context, reuse snapshotReuse) (Snapshot, error) {
	if s.closed {
		return Snapshot{}, context.Canceled
	}
	if s.journal != nil {
		updated, current, err := s.journal.platform.observe(ctx, s.options, s.previous)
		if err == nil && current && s.journal.platform.walkDue() {
			if current, err = s.walkAgain(ctx, reuse); err != nil {
				return Snapshot{}, err
			}
		}
		if err == nil && current {
			if updated.Entries != nil {
				s.previous = updated
				if s.onScan != nil {
					s.onScan(updated)
				}
			}
			return s.previous, nil
		}
		if closeErr := s.journal.Close(); closeErr != nil {
			return Snapshot{}, closeErr
		}
		s.journal = nil
		if err := ctx.Err(); err != nil {
			return Snapshot{}, err
		}
	}
	snapshot, journal, err := s.setup.scanTracked(ctx, s.options, s.previous, reuse)
	if err != nil {
		s.options.checkoutCursors.clear()
		return Snapshot{}, err
	}
	if snapshot.Revision != s.previous.Revision {
		s.options.checkoutCursors.clear()
	}
	s.previous, s.journal = snapshot, journal
	s.keepCursors()
	var missing *string
	if reason := s.setup.fullScans(); reason != "" {
		missing = &reason
	}
	s.fullScans.Store(missing)
	if s.onScan != nil {
		s.onScan(snapshot)
	}
	return snapshot, nil
}

// walkAgain compares the complete scope although its directories reported no
// change. It returns false if they missed one. The scope can then have
// directories without a watch, for example after a new embed directive, so the
// caller needs a new journal. An event during the walk is still queued, and the
// next check sees it.
func (s *snapshotObservationState) walkAgain(ctx context.Context, reuse snapshotReuse) (bool, error) {
	started := time.Now()
	snapshot, err := scan(ctx, s.options, s.previous, nil, reuse)
	if err != nil {
		s.options.checkoutCursors.clear()
		return false, err
	}
	if s.onScan != nil {
		s.onScan(snapshot)
	}
	if snapshot.Revision != s.previous.Revision {
		s.options.checkoutCursors.clear()
		return false, nil
	}
	s.journal.platform.walkedSince(started)
	s.previous = snapshot
	return true, nil
}

func (s *snapshotObservationState) keepCursors() {
	if s.keepsCursors && s.options.checkoutCursors == nil && s.previous.HasAliases && len(s.previous.Entries) >= 16384 {
		s.options.checkoutCursors = newCheckoutDirectoryCursors()
	}
}

func (s *snapshotObservationState) close() {
	s.closed = true
	s.options.checkoutCursors.clear()
	if s.journal != nil {
		_ = s.journal.Close() //nolint:errcheck // Observation.Close has no error channel after all active callers have joined.
		s.journal = nil
	}
}
