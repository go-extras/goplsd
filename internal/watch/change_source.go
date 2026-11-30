package watch

import (
	"errors"
	"slices"
	"strings"
	"sync"
)

// ErrChangeSourceUnavailable reports that this platform or filesystem cannot
// provide a bounded change signal. Callers must retain their polling fallback.
var ErrChangeSourceUnavailable = errors.New("filesystem change source unavailable")

// ChangeMask records the filesystem operations observed for one path. More
// than one bit may be set when operations are coalesced while a caller is
// reconciling.
type ChangeMask uint8

const (
	ChangeCreated ChangeMask = 1 << iota
	ChangeModified
	ChangeDeleted
)

type PathChange struct {
	Path      string
	Mask      ChangeMask
	Directory bool
}

// ChangeBatch is one bounded, ordered portion of a change source's journal.
// Sequence numbers are local to the source. Reconcile means the exact changed
// path set is incomplete, so a consumer must perform a complete observation
// before making a latest-input claim.
type ChangeBatch struct {
	First     uint64
	Through   uint64
	Changes   []PathChange
	Reconcile bool
}

// ChangeSource reports that a pinned inventory may have changed. Changes is a
// coalesced wakeup; Drain returns every path retained since the previous drain.
// Cursor lets a request detect an intervening observed write without consuming
// the journal. A batch remains advisory until a consumer establishes the
// freshness required by its product contract.
type ChangeSource interface {
	Changes() <-chan struct{}
	Cursor() uint64
	Drain() ChangeBatch
	Err() error
	Close() error
}

func NewChangeSource(options Options) (ChangeSource, error) {
	pinned, err := Pin(options)
	if err != nil {
		return nil, err
	}
	return newChangeSource(pinned)
}

type changeSourceState struct {
	mu  sync.Mutex
	err error
}

type changeJournal struct {
	mu        sync.Mutex
	wake      chan struct{}
	sequence  uint64
	first     uint64
	changes   map[string]PathChange
	reconcile bool
	maxPaths  int
}

func newChangeJournal(maxPaths int) *changeJournal {
	return &changeJournal{wake: make(chan struct{}, 1), changes: make(map[string]PathChange), maxPaths: max(1, maxPaths)}
}

func (j *changeJournal) cursor() uint64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.sequence
}

func (j *changeJournal) record(change PathChange, reconcile bool) {
	j.mu.Lock()
	j.sequence++
	if j.first == 0 {
		j.first = j.sequence
	}
	if reconcile {
		j.reconcile = true
		clear(j.changes)
	} else if !j.reconcile && change.Path != "" && change.Mask != 0 {
		change.Path = strings.Clone(change.Path)
		if old, exists := j.changes[change.Path]; exists {
			old.Mask |= change.Mask
			old.Directory = old.Directory || change.Directory
			j.changes[change.Path] = old
		} else if len(j.changes) < j.maxPaths {
			j.changes[change.Path] = change
		} else {
			j.reconcile = true
			clear(j.changes)
		}
	}
	j.mu.Unlock()
	select {
	case j.wake <- struct{}{}:
	default:
	}
}

func (j *changeJournal) drain() ChangeBatch {
	j.mu.Lock()
	batch := ChangeBatch{First: j.first, Through: j.sequence, Reconcile: j.reconcile}
	if !j.reconcile {
		batch.Changes = make([]PathChange, 0, len(j.changes))
		for _, change := range j.changes {
			batch.Changes = append(batch.Changes, change)
		}
	}
	j.first = 0
	j.reconcile = false
	clear(j.changes)
	j.mu.Unlock()
	slices.SortFunc(batch.Changes, func(a, b PathChange) int { return strings.Compare(a.Path, b.Path) })
	return batch
}

func (s *changeSourceState) setError(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.mu.Unlock()
}

func (s *changeSourceState) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}
