package watch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// CheckoutHints wakes a scheduled scan. An event or its absence never supplies
// a file digest or authorizes a result. Only the pinned inventory can do that.
type CheckoutHints interface {
	Run(context.Context, func())
	Close() error
}

func OpenCheckoutHints(ctx context.Context, root string, snapshot Snapshot, options Options) (CheckoutHints, error) {
	bound, ok := snapshot.Roots[root]
	if !ok || bound.Physical != root || options.MaxRegistrations < 1 || snapshot.HasAliases {
		return nil, errors.New("checkout change source requires a pinned physical root")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, err := os.Lstat(root)
	if err != nil || !os.SameFile(info, bound.Info) {
		return nil, errors.New("checkout root changed before observer registration")
	}
	// The index currently excludes configured filters. If the supported scope
	// broadens, keep paths outside that scope out of the eager work budget.
	if len(options.Filters) != 0 || len(options.ExcludedRoots) != 0 {
		return nil, errors.New("filtered checkout observation is unavailable")
	}
	return openCheckoutHints(ctx, root, snapshot, options.MaxRegistrations)
}

func checkoutHintPath(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel) && !slices.Contains(strings.Split(rel, string(filepath.Separator)), ".git")
}
