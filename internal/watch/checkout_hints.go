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
	// Names excluded at any depth below the root are dropped from events.
	if !options.unfilteredProofs() || len(options.Filters) != 0 && filepath.Clean(options.FilterRoot) != filepath.Clean(root) {
		return nil, errors.New("filtered checkout observation is unavailable")
	}
	return openCheckoutHints(ctx, hintScope{root: root, excluded: options.excludedNames(), hidden: snapshot.hiddenNames(),
		notListed: slices.Concat(snapshot.notListed, options.ExcludedRoots, options.excludedPhysical)}, snapshot, options.MaxRegistrations)
}

// hintScope selects the events below a checkout root that can change its
// inventory.
type hintScope struct {
	root     string
	excluded []string // Names that the directory filters exclude.
	hidden   []string // Names of listed files and directories that begin with a dot.
	// Directories that the inventory leaves out, and excluded roots.
	notListed []string
}

func (h hintScope) includes(path string) bool {
	rel, err := filepath.Rel(h.root, path)
	if err != nil || !filepath.IsLocal(rel) ||
		slices.ContainsFunc(h.notListed, func(directory string) bool { return Within(directory, path) }) {
		return false
	}
	return rel == "." || !slices.ContainsFunc(strings.Split(rel, string(filepath.Separator)), h.ignores)
}

// ignores reports whether a path component leaves the inventory. A name that
// begins with a dot does unless the snapshot lists it, so that a new hidden
// directory wakes no scan. Every request checks the inventory itself.
func (h hintScope) ignores(name string) bool {
	return strings.HasPrefix(name, ".") && !slices.Contains(h.hidden, name) || slices.Contains(h.excluded, name)
}

// hiddenNames returns the names of the listed files and directories that begin
// with a dot.
func (s Snapshot) hiddenNames() (names []string) {
	for path, entry := range s.Entries {
		if name := filepath.Base(path); strings.HasPrefix(name, ".") && !entry.NotListed() {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}
