//go:build darwin

package watch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/fswatcher/fswatcher"
)

var darwinHintGroups = struct {
	sync.Mutex
	groups map[string]*darwinHintGroup
}{groups: make(map[string]*darwinHintGroup)}

type darwinHintGroup struct {
	root    string
	watcher *fswatcher.Watcher
	done    chan struct{}
	mu      sync.Mutex
	members map[*darwinCheckoutHints]struct{}
}

type darwinCheckoutHints struct {
	group *darwinHintGroup
	scope hintScope
	wake  chan fswatcher.Event
	once  sync.Once
}

func openCheckoutHints(ctx context.Context, scope hintScope, snapshot Snapshot, _ int) (CheckoutHints, error) {
	root := scope.root
	groupRoot := darwinHintGroupRoot(root)
	darwinHintGroups.Lock()
	group := darwinHintGroups.groups[groupRoot]
	if group == nil {
		watcher, err := fswatcher.NewWatcher()
		if err != nil {
			darwinHintGroups.Unlock()
			return nil, err
		}
		if err := watcher.AddRecursive(groupRoot, fswatcher.All); err != nil {
			darwinHintGroups.Unlock()
			return nil, errors.Join(err, watcher.Close())
		}
		group = &darwinHintGroup{root: groupRoot, watcher: watcher, done: make(chan struct{}),
			members: make(map[*darwinCheckoutHints]struct{})}
		darwinHintGroups.groups[groupRoot] = group
		go group.run()
	}
	hints := &darwinCheckoutHints{group: group, scope: scope, wake: make(chan fswatcher.Event, 1)}
	group.mu.Lock()
	group.members[hints] = struct{}{}
	group.mu.Unlock()
	darwinHintGroups.Unlock()

	info, err := os.Lstat(root)
	if err != nil || !os.SameFile(info, snapshot.Roots[root].Info) || ctx.Err() != nil {
		return nil, errors.Join(err, ctx.Err(), hints.Close())
	}
	return hints, nil
}

func darwinHintGroupRoot(root string) string {
	parent := filepath.Dir(root)
	volume := filepath.VolumeName(parent)
	relative := strings.Trim(strings.TrimPrefix(parent, volume), string(filepath.Separator))
	// Avoid recursively observing a volume root or a broad system temporary
	// directory. Dedicated worktree parents have at least three components.
	if parent == root || len(strings.FieldsFunc(relative, func(r rune) bool { return r == filepath.Separator })) < 3 {
		return root
	}
	return parent
}

func (g *darwinHintGroup) run() {
	defer close(g.done)
	for {
		select {
		case event, open := <-g.watcher.Events:
			if !open {
				g.fail()
				return
			}
			g.notify(event)
		case err, open := <-g.watcher.Errors:
			if !open || err != nil {
				g.fail()
				return
			}
		}
	}
}

func (g *darwinHintGroup) fail() {
	darwinHintGroups.Lock()
	g.mu.Lock()
	members := make([]*darwinCheckoutHints, 0, len(g.members))
	for member := range g.members {
		members = append(members, member)
	}
	if darwinHintGroups.groups[g.root] == g {
		delete(darwinHintGroups.groups, g.root)
	}
	g.mu.Unlock()
	darwinHintGroups.Unlock()
	for _, member := range members {
		select {
		case member.wake <- fswatcher.Event{}:
		default:
		}
	}
}

func (g *darwinHintGroup) notify(event fswatcher.Event) {
	g.mu.Lock()
	members := make([]*darwinCheckoutHints, 0, len(g.members))
	for member := range g.members {
		if event.Name == "" || member.scope.includes(event.Name) {
			members = append(members, member)
		}
	}
	g.mu.Unlock()
	for _, member := range members {
		select {
		case member.wake <- event:
		default:
		}
	}
}

func (h *darwinCheckoutHints) Run(ctx context.Context, wake func()) {
	for {
		select {
		case <-ctx.Done():
			return
		case event := <-h.wake:
			wake()
			if event.Name == "" || event.Name == h.scope.root && event.Op.Has(fswatcher.Rename|fswatcher.Remove) {
				return
			}
		}
	}
}

func (h *darwinCheckoutHints) Close() (result error) {
	h.once.Do(func() {
		group := h.group
		darwinHintGroups.Lock()
		group.mu.Lock()
		delete(group.members, h)
		empty := len(group.members) == 0
		group.mu.Unlock()
		if empty && darwinHintGroups.groups[group.root] == group {
			delete(darwinHintGroups.groups, group.root)
		}
		darwinHintGroups.Unlock()
		if empty {
			result = group.watcher.Close()
			<-group.done
		}
	})
	return result
}
