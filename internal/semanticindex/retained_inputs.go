package semanticindex

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/watch"
)

// retainedInputs identifies changes that do not alter Go package discovery.
// Request and publication proofs still observe the complete checkout.
// Paths that could match an embed rule require fresh discovery.
type retainedInputs struct {
	embeds []retainedEmbedPath
}

type retainedEmbedPath struct {
	root, literal string
}

func (p *retainedInputs) sameInputs(before, after watch.Snapshot) bool {
	changed, ok := p.changedSources(before, after)
	return ok && len(changed) == 0
}

func newRetainedInputs(order []packageInput) *retainedInputs {
	inputs := &retainedInputs{}
	seen := make(map[retainedEmbedPath]bool)
	for _, pkg := range order {
		root := strings.ToLower(pkg.Dir)
		if len(pkg.EmbedPatterns) == 0 && len(pkg.EmbedFiles) != 0 {
			seen[retainedEmbedPath{root: root}] = true
		}
		for _, raw := range pkg.EmbedPatterns {
			pattern, _ := strings.CutPrefix(raw, "all:")
			scope := retainedEmbedPath{root: root}
			// A wildcard or non-ASCII spelling keeps the whole package
			// directory conservative. A valid literal can name a directory
			// or a file, and can match on case-insensitive filesystems.
			if fs.ValidPath(pattern) && !strings.ContainsAny(pattern, "*?[]\\") &&
				strings.IndexFunc(pattern, func(r rune) bool { return r > 127 }) == -1 {
				scope.literal = filepath.Join(root, filepath.FromSlash(strings.ToLower(pattern)))
			}
			seen[scope] = true
		}
	}
	for scope := range seen {
		inputs.embeds = append(inputs.embeds, scope)
	}
	return inputs
}

func (p *retainedInputs) changedSources(before, after watch.Snapshot) (map[string]struct{}, bool) {
	if p == nil || before.Entries == nil || after.Entries == nil || len(before.Roots) != len(after.Roots) {
		return nil, false
	}
	for path, root := range before.Roots {
		next, ok := after.Roots[path]
		if !ok || root.Physical != next.Physical || !os.SameFile(root.Info, next.Info) {
			return nil, false
		}
	}
	var changed map[string]struct{}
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
		if before.GoAliases || !p.ignorable(path, old, current, present) {
			return nil, false
		}
	}
	for path, current := range after.Entries {
		if _, present := before.Entries[path]; !present && (before.GoAliases || !p.ignorable(path, current, watch.Fingerprint{}, false)) {
			return nil, false
		}
	}
	if !before.SameGoLinks(after, changed) {
		return nil, false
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
	return !slices.ContainsFunc(p.embeds, func(scope retainedEmbedPath) bool {
		return watch.Within(scope.root, path) && (scope.literal == "" ||
			watch.Within(scope.literal, path) || watch.Within(path, scope.literal))
	})
}
