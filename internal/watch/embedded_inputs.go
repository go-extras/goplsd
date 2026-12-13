package watch

import (
	"bytes"
	"context"
	"go/ast"
	goscanner "go/scanner"
	"go/token"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// EmbeddedInputChanged reports whether a file or directory that a //go:embed
// pattern of a Go source in current can select was created, deleted or
// changed between two inventories of the same pinned scope.
//
// Go sources themselves are not considered. A keeper receives their changes
// as watched-file events, and gopls reloads package metadata for them,
// including a changed //go:embed directive. It does not reload metadata for
// any other file, so the go command's embed result, such as "no matching files
// found", stays in the keeper until a new one loads the workspace.
//
// Patterns are read from the current saved content of every visible Go source
// in a directory that encloses a changed path. A source that cannot be proven
// against current, or a directive that cannot be parsed, selects every path
// below its directory, so an uncertain answer is true.
func EmbeddedInputChanged(ctx context.Context, options Options, previous, current Snapshot) (selected bool) {
	changed := changedNonGoPaths(previous, current)
	if len(changed) == 0 {
		return false
	}
	// A directory cannot embed itself, so start at the parent of each path.
	enclosing := make(map[string]bool)
	for _, changedPath := range changed {
		for dir := filepath.Dir(changedPath); !enclosing[dir] && slices.ContainsFunc(options.Roots, func(root string) bool {
			return Within(root, dir)
		}); dir = filepath.Dir(dir) {
			enclosing[dir] = true
		}
	}
	var sources []string
	for sourcePath, entry := range current.Entries {
		name := filepath.Base(sourcePath)
		// A header proof exists only for a file that does not import embed.
		if entry.Mode.IsRegular() && entry.HeaderBytes == 0 && filepath.Ext(name) == ".go" && !hiddenGoName(name) &&
			enclosing[filepath.Dir(sourcePath)] {
			sources = append(sources, sourcePath)
		}
	}
	if len(sources) == 0 {
		return false
	}
	slices.Sort(sources)
	reader, err := openSelectedSources(ctx, options, current)
	if err != nil {
		return true
	}
	defer func() {
		if reader.close() != nil {
			selected = true
		}
	}()
	for _, sourcePath := range sources {
		if ctx.Err() != nil {
			return true
		}
		var data []byte
		if _, linked := current.LinkedFile(sourcePath); linked {
			source, err := readLinkedSource(ctx, current, sourcePath, options.MaxBytes)
			if err != nil {
				return true
			}
			data = source.Data
		} else {
			source, err := reader.read(sourcePath, options.MaxBytes)
			if err != nil {
				return true
			}
			data = source.Data
		}
		patterns, ok := embedPatterns(data)
		if ok && len(patterns) == 0 {
			continue
		}
		dir := filepath.Dir(sourcePath)
		for _, changedPath := range changed {
			if !Within(dir, changedPath) {
				continue
			}
			relative, err := filepath.Rel(dir, changedPath)
			if err != nil || !ok {
				return true
			}
			relative = filepath.ToSlash(relative)
			if slices.ContainsFunc(patterns, func(pattern string) bool { return embedSelects(pattern, relative) }) {
				return true
			}
		}
	}
	return false
}

// changedNonGoPaths lists created, deleted and changed entries that are not
// Go sources, using the same fingerprint comparison as Diff.
func changedNonGoPaths(previous, current Snapshot) []string {
	var changed []string
	for entryPath, now := range current.Entries {
		if filepath.Ext(entryPath) == ".go" {
			continue
		}
		if before, exists := previous.Entries[entryPath]; !exists || !equalObservedFingerprint(before, now) {
			changed = append(changed, entryPath)
		}
	}
	for entryPath := range previous.Entries {
		if _, exists := current.Entries[entryPath]; !exists && filepath.Ext(entryPath) != ".go" {
			changed = append(changed, entryPath)
		}
	}
	return changed
}

// hiddenGoName reports a file name that the go command never loads.
func hiddenGoName(name string) bool {
	return strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")
}

// embedPatterns returns the arguments of every //go:embed comment, found
// and parsed as go/build does for go list: the comments of a Go scanner, then
// go/ast directive parsing. A carriage return or code before the comment on
// its line does not hide it. It does not check that the file imports embed or
// that the directive precedes a variable; a pattern the go command ignores
// can only cause an unnecessary reload. ok is false when an argument list
// cannot be parsed; patterns then holds the ones parsed before it.
func embedPatterns(data []byte) (patterns []string, ok bool) {
	if !bytes.Contains(data, []byte("//go:embed")) {
		return nil, true
	}
	fset := token.NewFileSet()
	file := fset.AddFile("", -1, len(data))
	var sc goscanner.Scanner
	// A scan error leaves the comments that follow it to be found.
	sc.Init(file, data, nil, goscanner.ScanComments)
	for {
		pos, tok, literal := sc.Scan()
		if tok == token.EOF {
			return patterns, true
		}
		if tok != token.COMMENT || !strings.HasPrefix(literal, "//go:embed") {
			continue
		}
		directive, found := ast.ParseDirective(pos, literal)
		if !found || directive.Tool != "go" || directive.Name != "embed" {
			continue // Another directive, such as //go:embedded.
		}
		arguments, err := directive.ParseArgs()
		if err != nil {
			return patterns, false
		}
		for _, argument := range arguments {
			patterns = append(patterns, argument.Arg)
		}
	}
}

// embedSelects reports whether a pattern, relative to its package directory,
// selects the slash-separated relative path. A pattern that matches a parent
// directory selects the files below it, except names beginning with '.' or
// '_', unless the pattern has the all: prefix. A malformed pattern selects
// everything, which keeps the answer conservative.
func embedSelects(pattern, relative string) bool {
	pattern, all := strings.CutPrefix(pattern, "all:")
	elements := strings.Split(relative, "/")
	for i := range elements {
		matched, err := path.Match(pattern, strings.Join(elements[:i+1], "/"))
		if err != nil {
			return true
		}
		if !matched {
			continue
		}
		if all || !slices.ContainsFunc(elements[i+1:], hiddenGoName) {
			return true
		}
	}
	return false
}
