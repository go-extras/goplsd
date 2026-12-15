package semanticindex

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/watch"
)

// retainedInputs identifies changes that do not alter Go package discovery.
// Publication still verifies the complete checkout, including these inputs.
// Files below a package that embeds data require fresh discovery.
type retainedInputs struct {
	embedRoots []string
}

func newRetainedInputs(order []packageInput) *retainedInputs {
	inputs := &retainedInputs{}
	for _, pkg := range order {
		if len(pkg.EmbedPatterns) != 0 {
			inputs.embedRoots = append(inputs.embedRoots, pkg.Dir)
		}
	}
	slices.Sort(inputs.embedRoots)
	inputs.embedRoots = slices.Compact(inputs.embedRoots)
	return inputs
}

func (p *retainedInputs) changedSources(before, after watch.Snapshot) (map[string]struct{}, bool) {
	if p == nil || before.Entries == nil || after.Entries == nil || before.GoAliases || after.GoAliases ||
		!before.SameFileLinks(after) || len(before.Roots) != len(after.Roots) {
		return nil, false
	}
	for path, root := range before.Roots {
		next, ok := after.Roots[path]
		if !ok || root.Physical != next.Physical || !os.SameFile(root.Info, next.Info) {
			return nil, false
		}
	}
	var changed map[string]struct{}
	linked := before.HasAliases || after.HasAliases
	for path, old := range before.Entries {
		current, present := after.Entries[path]
		if present && old.SameObservation(current) {
			continue
		}
		if present && old.Mode.IsRegular() && old.Mode == current.Mode &&
			old.HeaderBytes == 0 && current.HeaderBytes == 0 && strings.HasSuffix(path, ".go") {
			if changed == nil {
				changed = make(map[string]struct{})
			}
			changed[path] = struct{}{}
			continue
		}
		if linked || !p.ignorable(path, old, current, present) {
			return nil, false
		}
	}
	for path, current := range after.Entries {
		if _, present := before.Entries[path]; !present && (linked || !p.ignorable(path, current, watch.Fingerprint{}, false)) {
			return nil, false
		}
	}
	return changed, true
}

func (p *retainedInputs) ignorable(path string, old, next watch.Fingerprint, present bool) bool {
	if old.Mode.IsDir() {
		name := strings.ToLower(filepath.Base(path))
		if present || name == "vendor" || name == "testdata" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			return false
		}
	} else {
		if !old.Mode.IsRegular() || present && !next.Mode.IsRegular() {
			return false
		}
		switch filepath.Ext(path) {
		case ".css", ".json", ".md", ".scss", ".ts", ".tsx":
		default:
			return false
		}
	}
	// Match case-insensitively as well so this proof remains conservative on
	// a case-insensitive volume with differently spelled loader paths.
	path = strings.ToLower(path)
	return !slices.ContainsFunc(p.embedRoots, func(root string) bool {
		return watch.Within(strings.ToLower(root), path)
	})
}
