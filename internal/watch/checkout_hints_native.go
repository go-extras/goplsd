//go:build windows

package watch

import (
	"context"
	"errors"
	"os"

	"github.com/fswatcher/fswatcher"
)

type nativeCheckoutHints struct {
	watcher *fswatcher.Watcher
	scope   hintScope
}

func openCheckoutHints(ctx context.Context, scope hintScope, snapshot Snapshot, _ int) (CheckoutHints, error) {
	root := scope.root
	w, err := fswatcher.NewWatcher()
	if err != nil {
		return nil, err
	}
	// FSEvents and ReadDirectoryChangesW each use one recursive root.
	err = w.AddRecursive(root, fswatcher.All)
	if err == nil {
		info, statErr := os.Lstat(root)
		if statErr != nil || !os.SameFile(info, snapshot.Roots[root].Info) {
			err = errors.New("checkout root replaced during registration")
		}
	}
	if err = errors.Join(err, ctx.Err()); err != nil {
		return nil, errors.Join(err, w.Close())
	}
	return &nativeCheckoutHints{w, scope}, nil
}

// Run drains both native channels independently of any rebuild. wake must be
// nonblocking. Stream errors wake a complete check of the original scope.
func (h *nativeCheckoutHints) Run(ctx context.Context, wake func()) {
	for {
		select {
		case <-ctx.Done():
			return
		case event, open := <-h.watcher.Events:
			if !open {
				return
			}
			if h.scope.includes(event.Name) {
				wake()
				if event.Name == h.scope.root && event.Op.Has(fswatcher.Rename|fswatcher.Remove) {
					return
				}
			}
		case err, open := <-h.watcher.Errors:
			if !open {
				return
			}
			if err != nil {
				wake()
			}
		}
	}
}

func (h *nativeCheckoutHints) Close() error { return h.watcher.Close() }
