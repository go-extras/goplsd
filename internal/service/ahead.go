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
	running map[string]context.CancelFunc
	asked   map[string]time.Time
}

// begin returns false if a directory had its turn a short time ago, or if limit
// others are loading.
func (l *loadsAhead) begin(parent context.Context, directory string, limit int, now time.Time) (ctx context.Context, done func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for other, last := range l.asked {
		if now.Sub(last) >= loadAheadPause {
			delete(l.asked, other)
		}
	}
	_, recent := l.asked[directory]
	if recent || l.running[directory] != nil || len(l.running) >= limit {
		return nil, nil, false
	}
	if l.running == nil {
		l.running, l.asked = make(map[string]context.CancelFunc), make(map[string]time.Time)
	}
	ctx, cancel := context.WithCancel(parent)
	l.running[directory], l.asked[directory] = cancel, now
	return ctx, func() {
		cancel()
		l.mu.Lock()
		delete(l.running, directory)
		l.mu.Unlock()
	}, true
}

func (l *loadsAhead) cancel() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, cancel := range l.running {
		cancel()
	}
}

// LoadAhead loads the project around a directory in which an agent works, so
// that the first question about it does not have to wait. An agent makes a new
// worktree for each task, and a large module needs half a minute.
//
// It is only a guess that a question follows. So the load takes no place of
// another project and registers nothing except a worktree of a registered one.
// Without a client, the project becomes idle as usual.
func (s *Service) LoadAhead(ctx context.Context, directory string) error {
	if !filepath.IsAbs(directory) {
		return nil
	}
	// Most of the builds that can run at the same time are for clients. The
	// limit comes first: macOS can hold the first access to a volume until the
	// user has answered a question.
	ctx, done, ok := s.ahead.begin(ctx, filepath.Clean(directory), max(1, s.config.Limits.MaxInitializations/3), time.Now())
	if !ok {
		return nil
	}
	defer done()
	module := workspace.ModuleOf(directory)
	if module == "" || s.isDependency(module) {
		return nil
	}
	choices, err := s.Choices(ctx, module)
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
