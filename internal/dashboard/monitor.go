package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"
)

var errOldService = errors.New("the running service is an older build that does not report this data")

// Timing sets how often the service is read and how long an unwatched
// dashboard lives.
type Timing struct {
	// Watched and Hidden are the sampling periods while a page is visible
	// and while it is open in the background.
	Watched, Hidden time.Duration
	// Release is how long after the last contact from a page sampling stops
	// and the history is freed. Exit is when the command ends.
	Release, Exit time.Duration
	// Request limits one read of the service.
	Request time.Duration
}

func DefaultTiming() Timing {
	// Browsers may slow the timers of a hidden page down to one a minute.
	return Timing{Watched: time.Second, Hidden: 5 * time.Second, Release: 90 * time.Second, Exit: 5 * time.Minute, Request: 5 * time.Second}
}

// Connection states.
const (
	connectionStarting = "connecting"
	connectionLive     = "live"
	connectionLost     = "disconnected"
	connectionOld      = "unsupported"
)

// Update is what one page needs to catch up from a sequence number.
type Update struct {
	Connection string    `json:"connection"`
	Now        time.Time `json:"now"`
	// Since is when the connection entered this state.
	Since time.Time `json:"since,omitzero"`
	Seq   uint64    `json:"seq"`
	// Restarted tells the page to drop the history it holds.
	Restarted     bool     `json:"restarted,omitempty"`
	WatchedMillis int64    `json:"watchedMillis"`
	HiddenMillis  int64    `json:"hiddenMillis"`
	View          *View    `json:"view"`
	Samples       []Sample `json:"samples"`
	Events        []Event  `json:"events"`
}

// monitor reads the service only while a page asks for it.
type monitor struct {
	read   func(context.Context) (json.RawMessage, error)
	paths  bool
	timing Timing
	now    func() time.Time

	mu         sync.Mutex
	history    history
	connection string
	since      time.Time
	contact    time.Time
	visible    time.Time
	sampled    time.Time
	epoch      uint64
	wake       chan struct{}
}

func newMonitor(read func(context.Context) (json.RawMessage, error), paths bool, timing Timing) *monitor {
	now := time.Now()
	return &monitor{read: read, paths: paths, timing: timing, now: time.Now, connection: connectionStarting, since: now, contact: now, wake: make(chan struct{}, 1)}
}

// run samples until ctx ends or no page has been in contact for a while.
func (m *monitor) run(ctx context.Context) {
	for {
		wait, exit := m.next()
		if exit {
			return
		}
		if wait <= 0 {
			m.sample(ctx)
			continue
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-m.wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// next returns the time until the next sample or the next change of the
// monitor's own state. Zero means that a sample is due.
func (m *monitor) next() (wait time.Duration, exit bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	quiet := now.Sub(m.contact)
	if quiet >= m.timing.Exit {
		return 0, true
	}
	if m.visible.IsZero() || quiet >= m.timing.Release {
		// The page that comes back starts with an empty history.
		m.releaseLocked()
		return m.timing.Exit - quiet, false
	}
	return m.periodLocked(now) - now.Sub(m.sampled), false
}

func (m *monitor) periodLocked(now time.Time) time.Duration {
	if now.Sub(m.visible) <= 3*m.timing.Watched {
		return m.timing.Watched
	}
	return m.timing.Hidden
}

func (m *monitor) releaseLocked() {
	// The next contact wakes the monitor, also from a page in the background.
	m.visible = time.Time{}
	if m.history.last == nil && len(m.history.samples) == 0 && len(m.history.events) == 0 {
		return
	}
	m.history = history{seq: m.history.seq + 1}
	m.epoch = m.history.seq
	m.connection, m.since, m.sampled = connectionStarting, m.now(), time.Time{}
}

func (m *monitor) sample(ctx context.Context) {
	m.mu.Lock()
	m.sampled = m.now()
	m.mu.Unlock()
	readCtx, cancel := context.WithTimeout(ctx, m.timing.Request)
	raw, err := m.read(readCtx)
	cancel()
	if ctx.Err() != nil {
		return
	}
	var view *View
	if err == nil {
		view, err = buildView(raw, m.paths)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	switch {
	case errors.Is(err, errOldService):
		m.connectLocked(connectionOld, now)
	case err != nil:
		if m.history.last == nil || m.connection == connectionLost {
			m.connectLocked(connectionLost, now)
			return
		}
		m.connectLocked(connectionLost, now)
		m.history.disconnect(now, "The service stopped answering.")
	default:
		m.connectLocked(connectionLive, now)
		m.history.add(view, 3*m.timing.Hidden)
	}
}

func (m *monitor) connectLocked(state string, now time.Time) {
	if m.connection != state {
		m.connection, m.since = state, now
	}
}

// update records contact from a page and returns what it has not seen yet.
func (m *monitor) update(after uint64, visible bool) Update {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.contact = now
	due := false
	if visible || m.visible.IsZero() {
		due = now.Sub(m.visible) > m.timing.Watched
		m.visible = now
	}
	if due {
		select {
		case m.wake <- struct{}{}:
		default:
		}
	}
	u := Update{Connection: m.connection, Now: now, Since: m.since, Seq: m.history.seq, View: m.history.last,
		WatchedMillis: m.timing.Watched.Milliseconds(), HiddenMillis: m.timing.Hidden.Milliseconds(), Samples: []Sample{}, Events: []Event{}}
	if after < m.epoch || after > m.history.seq {
		u.Restarted, after = after != 0, 0
	}
	// Views are replaced and never changed, so they can be shared. The rings
	// move their elements and have to be copied.
	first, _ := slices.BinarySearchFunc(m.history.samples, after+1, func(s Sample, seq uint64) int { return compareSeq(s.Seq, seq) })
	u.Samples = append(u.Samples, m.history.samples[first:]...)
	first, _ = slices.BinarySearchFunc(m.history.events, after+1, func(e Event, seq uint64) int { return compareSeq(e.Seq, seq) })
	u.Events = append(u.Events, m.history.events[first:]...)
	return u
}

func compareSeq(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}
