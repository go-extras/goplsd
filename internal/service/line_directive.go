package service

import (
	"bytes"
	"errors"
	"go/scanner"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"unicode"
	"unicode/utf8"

	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/semanticindex"
	"github.com/go-extras/goplsd/internal/watch"
)

// Line directive statuses. Only a mapped result names its target.
const (
	lineDirectiveMapped        = "mapped"
	lineDirectiveNoFilename    = "no_filename"
	lineDirectiveOutsideScope  = "outside_scope"
	lineDirectiveMissing       = "missing"
	lineDirectiveNotRegular    = "not_regular_file"
	lineDirectiveUnreadable    = "unreadable"
	lineDirectiveOutsideTarget = "outside_target"
	lineDirectiveSourceChanged = "source_changed"

	// maxLineDirectiveFileBytes bounds each file read to resolve directives.
	maxLineDirectiveFileBytes = 16 << 20
)

// indexLineDirective reports where a //line or /*line*/ directive places an
// indexed location. The location itself stays physical, as in native gopls.
type indexLineDirective struct {
	Status string      `json:"status"`
	URI    string      `json:"uri,omitempty"`
	Range  *indexRange `json:"range,omitempty"`
	// Columns is "utf-16" when the directive sets a column, or "unknown" when
	// it names only a line. An unknown column is reported as character zero.
	Columns string `json:"columns,omitempty"`
}

// lineDirectiveMapper resolves directive targets for one request. It reads
// files at query time and only inside the selected checkout or selected
// external source directories. A directive never extends that scope.
type lineDirectiveMapper struct {
	root      string
	selection semanticindex.Workspace
	sources   map[string]*directiveSource
	targets   map[string]*directiveTarget
}

type directiveSource struct {
	src  []byte
	file *token.File
	err  error
}

type directiveTarget struct {
	status string
	lines  [][]byte
}

func newLineDirectiveMapper(root string, selection semanticindex.Workspace) *lineDirectiveMapper {
	return &lineDirectiveMapper{root: root, selection: selection,
		sources: make(map[string]*directiveSource), targets: make(map[string]*directiveTarget)}
}

// target returns nil when no directive applies to the physical range.
func (m *lineDirectiveMapper) target(physical string, location indexRange) *indexLineDirective {
	source := m.source(physical)
	if source.err != nil {
		return &indexLineDirective{Status: lineDirectiveSourceChanged}
	}
	if source.file == nil {
		return nil
	}
	start, ok := utf16Offset(source.src, location.Start)
	end, endOK := utf16Offset(source.src, location.End)
	if !ok || !endOK || !identifierAt(source.src, start, end) {
		return &indexLineDirective{Status: lineDirectiveSourceChanged}
	}
	from := source.file.PositionFor(source.file.Pos(start), true)
	if from == source.file.PositionFor(source.file.Pos(start), false) {
		return nil
	}
	to := source.file.PositionFor(source.file.Pos(end), true)
	if to.Filename != from.Filename || to.Line < from.Line {
		to = from
	}
	if from.Filename == "" {
		return &indexLineDirective{Status: lineDirectiveNoFilename}
	}
	path, status := m.resolve(from.Filename)
	if status != "" {
		return &indexLineDirective{Status: status}
	}
	target := m.read(path)
	if target.status != "" {
		return &indexLineDirective{Status: target.status}
	}
	columns := "utf-16"
	if from.Column == 0 || to.Column == 0 {
		columns = "unknown"
	}
	first, ok := target.point(from, columns)
	last, lastOK := target.point(to, columns)
	if !ok || !lastOK {
		return &indexLineDirective{Status: lineDirectiveOutsideTarget}
	}
	return &indexLineDirective{Status: lineDirectiveMapped, URI: watch.PathURI(path),
		Range: &indexRange{Start: first, End: last}, Columns: columns}
}

// source scans a physical file once per request. The scanner records the
// file's line directives exactly as go/token reports adjusted positions.
func (m *lineDirectiveMapper) source(path string) *directiveSource {
	if source, ok := m.sources[path]; ok {
		return source
	}
	source := &directiveSource{}
	m.sources[path] = source
	source.src, source.err = readBounded(path)
	if source.err != nil || !bytes.Contains(source.src, []byte("//line ")) && !bytes.Contains(source.src, []byte("/*line ")) {
		return source
	}
	file := token.NewFileSet().AddFile(path, -1, len(source.src))
	var s scanner.Scanner
	s.Init(file, source.src, nil, 0)
	for {
		if _, tok, _ := s.Scan(); tok == token.EOF {
			break
		}
	}
	source.file = file
	return source
}

// resolve canonicalizes a directive filename that go/scanner has already made
// absolute against the directive file's directory. The scope check precedes
// any query of the target's existence or type.
func (m *lineDirectiveMapper) resolve(name string) (string, string) {
	path, err := project.CanonicalPath(name)
	if err != nil {
		return "", lineDirectiveOutsideScope
	}
	if !m.inScope(path) {
		return "", lineDirectiveOutsideScope
	}
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", lineDirectiveMissing
	case err != nil:
		return "", lineDirectiveUnreadable
	case !info.Mode().IsRegular():
		return "", lineDirectiveNotRegular
	}
	return path, ""
}

func (m *lineDirectiveMapper) inScope(path string) bool {
	if relative, err := filepath.Rel(m.root, path); err == nil && filepath.IsLocal(relative) {
		return true
	}
	return m.selection.ContainsExternalSource(path)
}

func (m *lineDirectiveMapper) read(path string) *directiveTarget {
	if target, ok := m.targets[path]; ok {
		return target
	}
	target := &directiveTarget{}
	m.targets[path] = target
	data, err := readBounded(path)
	if err != nil {
		target.status = lineDirectiveUnreadable
		return target
	}
	target.lines = bytes.Split(data, []byte("\n"))
	return target
}

// point converts a 1-based line and byte column into an LSP position using
// the target file's bytes. An unknown column becomes character zero.
func (t *directiveTarget) point(position token.Position, columns string) (indexPoint, bool) {
	if position.Line < 1 || position.Line > len(t.lines) {
		return indexPoint{}, false
	}
	line := bytes.TrimSuffix(t.lines[position.Line-1], []byte("\r"))
	if columns == "unknown" {
		return indexPoint{Line: position.Line - 1}, true
	}
	// A byte column inside a multi-byte rune has no UTF-16 position.
	column := position.Column - 1
	if column > len(line) || column < len(line) && !utf8.RuneStart(line[column]) {
		return indexPoint{}, false
	}
	return indexPoint{Line: position.Line - 1, Character: utf16Length(line[:column])}, true
}

func readBounded(path string) (data []byte, err error) {
	// #nosec G304 -- Callers pass an indexed source location or a canonical target inside the selected scope.
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	data, err = io.ReadAll(io.LimitReader(file, maxLineDirectiveFileBytes+1))
	if err == nil && len(data) > maxLineDirectiveFileBytes {
		err = errors.New("file exceeds the line directive read limit")
	}
	return data, err
}

// utf16Offset converts an LSP position into a byte offset in src.
func utf16Offset(src []byte, point indexPoint) (int, bool) {
	offset := 0
	for range point.Line {
		next := bytes.IndexByte(src[offset:], '\n')
		if next < 0 {
			return 0, false
		}
		offset += next + 1
	}
	units := 0
	for units < point.Character {
		if offset >= len(src) || src[offset] == '\n' {
			return 0, false
		}
		r, size := utf8.DecodeRune(src[offset:])
		units += utf16Units(r)
		offset += size
	}
	return offset, units == point.Character
}

func utf16Length(text []byte) int {
	units := 0
	for len(text) > 0 {
		r, size := utf8.DecodeRune(text)
		units += utf16Units(r)
		text = text[size:]
	}
	return units
}

func utf16Units(r rune) int {
	if r >= 0x10000 {
		return 2
	}
	return 1
}

// identifierAt guards against a physical file that no longer matches the
// indexed generation: the span must cover one whole identifier. The
// post-lookup checkout proof rejects such a result for checkout files; this
// keeps a stale span from being mapped meanwhile.
func identifierAt(src []byte, start, end int) bool {
	if end <= start {
		return false
	}
	if r, _ := utf8.DecodeLastRune(src[:start]); start > 0 && identifierRune(r) {
		return false
	}
	if r, _ := utf8.DecodeRune(src[end:]); end < len(src) && identifierRune(r) {
		return false
	}
	for text := src[start:end]; len(text) > 0; {
		r, size := utf8.DecodeRune(text)
		if !identifierRune(r) {
			return false
		}
		text = text[size:]
	}
	return true
}

func identifierRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}
