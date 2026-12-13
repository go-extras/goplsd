package watch

import (
	"bytes"
	"context"
	"errors"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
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

var errEmbedDirective = errors.New("invalid //go:embed arguments")

// embedPatterns returns the arguments of every line that begins with a
// //go:embed directive. It does not check that the file imports embed or
// that the directive precedes a variable; a pattern the go command ignores
// can only cause an unnecessary reload. ok is false when an argument list
// cannot be parsed; patterns then holds the ones parsed before it.
func embedPatterns(data []byte) (patterns []string, ok bool) {
	const directive = "//go:embed"
	if !bytes.Contains(data, []byte(directive)) {
		return nil, true
	}
	for line := range bytes.Lines(data) {
		arguments, found := bytes.CutPrefix(bytes.TrimLeft(line, " \t"), []byte(directive))
		if !found {
			continue
		}
		if r, _ := utf8.DecodeRune(arguments); len(arguments) > 0 && !unicode.IsSpace(r) {
			continue // Another directive, such as //go:embedded.
		}
		parsed, err := parseEmbedArguments(string(bytes.TrimSpace(arguments)))
		if err != nil {
			return patterns, false
		}
		patterns = append(patterns, parsed...)
	}
	return patterns, true
}

// parseEmbedArguments splits a directive's arguments as go/build does: plain
// words separated by spaces, or Go string literals.
func parseEmbedArguments(arguments string) ([]string, error) {
	var patterns []string
	for arguments = strings.TrimLeftFunc(arguments, unicode.IsSpace); arguments != ""; arguments = strings.TrimLeftFunc(arguments, unicode.IsSpace) {
		var pattern string
		switch arguments[0] {
		case '`':
			end := strings.IndexByte(arguments[1:], '`')
			if end < 0 {
				return nil, errEmbedDirective
			}
			pattern, arguments = arguments[1:end+1], arguments[end+2:]
		case '"':
			end := 1
			for ; end < len(arguments) && arguments[end] != '"'; end++ {
				if arguments[end] == '\\' {
					end++
				}
			}
			if end >= len(arguments) {
				return nil, errEmbedDirective
			}
			unquoted, err := strconv.Unquote(arguments[:end+1])
			if err != nil {
				return nil, errEmbedDirective
			}
			pattern, arguments = unquoted, arguments[end+1:]
		default:
			end := strings.IndexFunc(arguments, unicode.IsSpace)
			if end < 0 {
				end = len(arguments)
			}
			pattern, arguments = arguments[:end], arguments[end:]
		}
		if r, _ := utf8.DecodeRuneInString(arguments); arguments != "" && !unicode.IsSpace(r) {
			return nil, errEmbedDirective
		}
		patterns = append(patterns, pattern)
	}
	return patterns, nil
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
