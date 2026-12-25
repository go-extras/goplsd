package service

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/workspace"
)

// An agent runs many commands in a minute. One request in this time is enough
// to load its project and to keep it from becoming idle.
const loadAheadPause = time.Minute

// loadsAhead are the loads that no client waits for.
type loadsAhead struct {
	mu      sync.Mutex
	paused  bool
	running map[string]context.CancelFunc
	asked   map[string]time.Time
}

// begin returns false if a module had its turn a short time ago, if limit
// others are loading, or during a pause.
func (l *loadsAhead) begin(parent context.Context, module string, limit int, now time.Time) (ctx context.Context, done func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for other, last := range l.asked {
		if now.Sub(last) >= loadAheadPause {
			delete(l.asked, other)
		}
	}
	_, recent := l.asked[module]
	if l.paused || recent || l.running[module] != nil || len(l.running) >= limit {
		return nil, nil, false
	}
	if l.running == nil {
		l.running, l.asked = make(map[string]context.CancelFunc), make(map[string]time.Time)
	}
	ctx, cancel := context.WithCancel(parent)
	l.running[module], l.asked[module] = cancel, now
	return ctx, func() {
		cancel()
		l.mu.Lock()
		delete(l.running, module)
		l.mu.Unlock()
	}, true
}

// pause ends all loads and refuses new ones until resume.
func (l *loadsAhead) pause() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.paused = true
	for _, cancel := range l.running {
		cancel()
	}
}

func (l *loadsAhead) resume() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.paused = false
}

// loadsAheadLimit leaves at least half of the simultaneous builds to clients,
// and most of them if there are more than three.
func loadsAheadLimit(builds int) int {
	return max(builds/3, min(1, builds/2))
}

// LoadAhead loads the project with a module in which an agent works, so that
// the first question about it does not have to wait. An agent makes a new
// worktree for each task, and a large module needs half a minute. The module is
// the directory with its go.mod file. Other directories do nothing.
//
// It is only a guess that a question follows. So the load closes no other
// context and registers nothing except the worktree of a registered project.
// Without a client, the project becomes idle as usual.
func (s *Service) LoadAhead(ctx context.Context, module string) error {
	if !filepath.IsAbs(module) {
		return nil
	}
	module = filepath.Clean(module)
	// The limit comes first: macOS can hold the first access to a volume until
	// the user has answered a question.
	ctx, done, ok := s.ahead.begin(ctx, module, loadsAheadLimit(s.config.Limits.MaxInitializations), time.Now())
	if !ok {
		return nil
	}
	defer done()
	if workspace.ModuleOf(module) != module || s.isDependency(module) {
		return nil
	}
	choices, err := s.choices(ctx, module, false)
	if err != nil {
		return err
	}
	// Another profile is the choice of a client.
	i := slices.IndexFunc(choices, func(choice bridge.Choice) bool { return choice.Default && choice.Failure == nil })
	if i < 0 {
		return nil
	}
	binding, err := s.attach(ctx, bridge.Selection{Root: choices[i].Root, Profile: choices[i].Profile}, "ahead", attachAhead)
	if err != nil || binding == nil {
		return err
	}
	return binding.Release()
}
