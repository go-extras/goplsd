package watch

import (
	"errors"
	"sync"
)

// ErrChangeSourceUnavailable reports that this platform or filesystem cannot
// provide a bounded change signal. Callers must retain their polling fallback.
var ErrChangeSourceUnavailable = errors.New("filesystem change source unavailable")

// ChangeSource reports that a pinned inventory may have changed. A signal is
// only a hint: callers must still establish freshness with a complete bounded
// observation before publishing semantic state. Signals are coalesced while a
// caller is already reconciling.
type ChangeSource interface {
	Changes() <-chan struct{}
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
