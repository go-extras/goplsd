package service

import (
	"bytes"
	"context"
	"errors"
	"go/scanner"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/safefs"
	"github.com/go-extras/goplsd/internal/watch"
)

// Line directive statuses. Only a mapped result names its target.
const (
	lineDirectiveMapped            = "mapped"
	lineDirectiveNoFilename        = "no_filename"
	lineDirectiveOutsideScope      = "outside_scope"
	lineDirectiveMissing           = "missing"
	lineDirectiveNotRegular        = "not_regular_file"
	lineDirectiveUnobserved        = "unobserved"
	lineDirectiveUnreadable        = "unreadable"
	lineDirectiveOutsideTarget     = "outside_target"
	lineDirectiveTargetChanged     = "target_changed"
	lineDirectiveSourceChanged     = "source_changed"
	lineDirectiveUnsupportedSource = "unsupported_source"

	// maxLineDirectiveRequestBytes bounds the file bytes that one request
	// reads and retains to resolve directives, across sources and targets.
	maxLineDirectiveRequestBytes = 16 << 20
)

var errLineDirectiveBudget = errors.New("line directive reads exceed the request budget")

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

// lineDirectiveInputs is the read authority of one indexed generation: the
// observed identities of its read roots and the inventory that the
// post-lookup checkout proof verifies. Every file a mapping reads must be an
// inventory entry, and its bytes must match that entry's fingerprint.
type lineDirectiveInputs struct {
	roots    []lineDirectiveRoot
	excluded []string
	entries  map[string]watch.Fingerprint
}

type lineDirectiveRoot struct {
	path     string
	identity watch.RootIdentity
}

func newLineDirectiveInputs(readRoots, excluded []string, inventory watch.Snapshot) *lineDirectiveInputs {
	inputs := &lineDirectiveInputs{excluded: slices.Clone(excluded), entries: inventory.Entries}
	// Resolved paths are compared with the physical spelling of each
	// excluded root as well.
	for _, root := range excluded {
		if physical, err := project.CanonicalPath(root); err == nil && physical != root {
			inputs.excluded = append(inputs.excluded, physical)
		}
	}
	for _, path := range readRoots {
		if identity, ok := inventory.Roots[path]; ok && identity.Info != nil {
			inputs.roots = append(inputs.roots, lineDirectiveRoot{path: path, identity: identity})
		}
	}
	return inputs
}

// lineDirectiveMapper resolves directive targets for one request.
type lineDirectiveMapper struct {
	ctx       context.Context
	inputs    *lineDirectiveInputs
	remaining int64
	sources   map[string]*directiveSource
	targets   map[string]*directiveTarget
	now       time.Time
}

type directiveSource struct {
	status string
	src    []byte
	file   *token.File
}

type directiveTarget struct {
	status string
	data   []byte
	starts []int
}

func newLineDirectiveMapper(ctx context.Context, inputs *lineDirectiveInputs) *lineDirectiveMapper {
	return &lineDirectiveMapper{ctx: ctx, inputs: inputs, remaining: maxLineDirectiveRequestBytes,
		sources: make(map[string]*directiveSource), targets: make(map[string]*directiveTarget), now: time.Now()}
}

// target returns nil when no directive applies to the physical range. A
// cancelled request or an exhausted read budget fails the whole request.
func (m *lineDirectiveMapper) target(physical string, location indexRange) (*indexLineDirective, error) {
	source, err := m.source(physical)
	if err != nil {
		return nil, err
	}
	if source.status != "" {
		return &indexLineDirective{Status: source.status}, nil
	}
	if source.file == nil {
		return nil, nil
	}
	start, ok := utf16Offset(source.src, location.Start)
	end, endOK := utf16Offset(source.src, location.End)
	if !ok || !endOK || !identifierAt(source.src, start, end) {
		return &indexLineDirective{Status: lineDirectiveSourceChanged}, nil
	}
	from := source.file.PositionFor(source.file.Pos(start), true)
	if from == source.file.PositionFor(source.file.Pos(start), false) {
		return nil, nil
	}
	to := source.file.PositionFor(source.file.Pos(end), true)
	if to.Filename != from.Filename || to.Line < from.Line {
		to = from
	}
	if from.Filename == "" {
		return &indexLineDirective{Status: lineDirectiveNoFilename}, nil
	}
	path := filepath.Clean(from.Filename)
	target, err := m.read(path)
	if err != nil {
		return nil, err
	}
	if target.status != "" {
		return &indexLineDirective{Status: target.status}, nil
	}
	columns := "utf-16"
	if from.Column == 0 || to.Column == 0 {
		columns = "unknown"
	}
	first, ok := target.point(from, columns)
	last, lastOK := target.point(to, columns)
	if !ok || !lastOK {
		return &indexLineDirective{Status: lineDirectiveOutsideTarget}, nil
	}
	return &indexLineDirective{Status: lineDirectiveMapped, URI: watch.PathURI(path),
		Range: &indexRange{Start: first, End: last}, Columns: columns}, nil
}

// source reads and scans a physical file once per request. The scanner
// records the file's line directives exactly as go/token adjusts positions.
// Dependency declarations outside the read roots stay physical-only: their
// pinned sources are not reread here.
func (m *lineDirectiveMapper) source(path string) (*directiveSource, error) {
	if source, ok := m.sources[path]; ok {
		return source, nil
	}
	source := &directiveSource{}
	m.sources[path] = source
	data, status, err := m.observedRead(path)
	switch {
	case err != nil:
		return nil, err
	case status == lineDirectiveOutsideScope:
		source.status = lineDirectiveUnsupportedSource
		return source, nil
	case status == lineDirectiveUnreadable:
		source.status = status
		return source, nil
	case status != "":
		source.status = lineDirectiveSourceChanged
		return source, nil
	}
	source.src = data
	if !bytes.Contains(data, []byte("//line ")) && !bytes.Contains(data, []byte("/*line ")) {
		return source, nil
	}
	// token.File retains one offset per line. Charge it before scanning.
	if err := m.chargeLines(data); err != nil {
		return nil, err
	}
	file := token.NewFileSet().AddFile(path, -1, len(data))
	var s scanner.Scanner
	s.Init(file, data, nil, 0)
	for count := 0; ; count++ {
		if count%4096 == 0 {
			if err := m.ctx.Err(); err != nil {
				return nil, err
			}
		}
		if _, tok, _ := s.Scan(); tok == token.EOF {
			break
		}
	}
	source.file = file
	return source, nil
}

// read returns a target's bytes and line starts once per request.
func (m *lineDirectiveMapper) read(path string) (*directiveTarget, error) {
	if target, ok := m.targets[path]; ok {
		return target, nil
	}
	target := &directiveTarget{}
	m.targets[path] = target
	data, status, err := m.observedRead(path)
	if err != nil {
		return nil, err
	}
	if status != "" {
		if status == lineDirectiveSourceChanged {
			status = lineDirectiveTargetChanged
		}
		target.status = status
		return target, nil
	}
	if err := m.chargeLines(data); err != nil {
		return nil, err
	}
	target.data = data
	target.starts = make([]int, 1, bytes.Count(data, []byte("\n"))+1)
	for offset, b := range data {
		if b == '\n' {
			target.starts = append(target.starts, offset+1)
		}
	}
	return target, nil
}

// observedRead reads an inventory file through its observed read root. A
// path outside every read root, or inside an excluded root, is rejected
// lexically before the filesystem is queried, so a directive cannot reveal
// whether such a path exists. The root descriptor must still be the observed
// directory, and the bytes must match the inventory fingerprint that the
// post-lookup proof verifies.
func (m *lineDirectiveMapper) observedRead(path string) (_ []byte, _ string, resultErr error) {
	if err := m.ctx.Err(); err != nil {
		return nil, "", err
	}
	root, name, ok := m.inputs.within(path)
	if !ok {
		return nil, lineDirectiveOutsideScope, nil
	}
	expected, observed := m.inputs.entries[filepath.Join(root.path, name)]
	// os.Root keeps the read inside the read root, but an intermediate link
	// inside it may reach an excluded root, such as a nested registered
	// checkout. The resolved path is checked before and after the read.
	resolved, ok := m.inputs.resolve(root, path)
	if !ok {
		return nil, lineDirectiveOutsideScope, nil
	}
	directory, err := safefs.OpenRoot(root.identity.Physical)
	if err != nil {
		return nil, lineDirectiveUnreadable, nil
	}
	defer func() { resultErr = errors.Join(resultErr, directory.Close()) }()
	if info, err := directory.Stat("."); err != nil || !os.SameFile(info, root.identity.Info) {
		return nil, lineDirectiveUnreadable, nil
	}
	if !observed {
		info, err := directory.Lstat(name)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil, lineDirectiveMissing, nil
		case err != nil:
			return nil, lineDirectiveUnreadable, nil
		case !info.Mode().IsRegular():
			return nil, lineDirectiveNotRegular, nil
		}
		// Filtered and otherwise unobserved files are not fenced by the
		// checkout proof, so they are never read.
		return nil, lineDirectiveUnobserved, nil
	}
	if !expected.Mode.IsRegular() {
		return nil, lineDirectiveNotRegular, nil
	}
	if expected.Size > m.remaining {
		return nil, "", errLineDirectiveBudget
	}
	data, info, err := safefs.ReadFile(m.ctx, directory, name, m.remaining)
	switch {
	case m.ctx.Err() != nil:
		return nil, "", m.ctx.Err()
	case errors.Is(err, safefs.ErrTooLarge):
		return nil, "", errLineDirectiveBudget
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, safefs.ErrChanged):
		return nil, lineDirectiveSourceChanged, nil
	case errors.Is(err, safefs.ErrNotRegular):
		return nil, lineDirectiveNotRegular, nil
	case err != nil:
		return nil, lineDirectiveUnreadable, nil
	case !expected.MatchesSavedRead(info, data, m.now):
		return nil, lineDirectiveSourceChanged, nil
	}
	if again, ok := m.inputs.resolve(root, path); !ok || again != resolved {
		return nil, lineDirectiveSourceChanged, nil
	}
	if err := m.charge(int64(len(data))); err != nil {
		return nil, "", err
	}
	return data, "", nil
}

// chargeLines charges a line-offset table before it is allocated.
func (m *lineDirectiveMapper) chargeLines(data []byte) error {
	return m.charge(int64(bytes.Count(data, []byte("\n"))+1) * 8)
}

func (m *lineDirectiveMapper) charge(size int64) error {
	if size > m.remaining {
		return errLineDirectiveBudget
	}
	m.remaining -= size
	return nil
}

// within selects the read root that lexically contains path, under either
// its configured or its observed physical spelling. It returns the root and
// the path relative to it. Excluded roots never grant a read.
func (i *lineDirectiveInputs) within(path string) (lineDirectiveRoot, string, bool) {
	if i == nil || !filepath.IsAbs(path) {
		return lineDirectiveRoot{}, "", false
	}
	for _, root := range i.roots {
		for _, base := range []string{root.path, root.identity.Physical} {
			relative, err := filepath.Rel(base, path)
			if err != nil || !filepath.IsLocal(relative) {
				continue
			}
			if i.excludes(filepath.Join(root.path, relative)) || i.excludes(path) {
				return lineDirectiveRoot{}, "", false
			}
			return root, relative, true
		}
	}
	return lineDirectiveRoot{}, "", false
}

// resolve returns the canonical path when it stays inside the observed root
// and outside every excluded root.
func (i *lineDirectiveInputs) resolve(root lineDirectiveRoot, path string) (string, bool) {
	resolved, err := project.CanonicalPath(path)
	if err != nil || !watch.Within(root.identity.Physical, resolved) || i.excludes(resolved) {
		return "", false
	}
	return resolved, true
}

func (i *lineDirectiveInputs) excludes(path string) bool {
	return slices.ContainsFunc(i.excluded, func(excluded string) bool { return watch.Within(excluded, path) })
}

// point converts a 1-based line and byte column into an LSP position using
// the target file's bytes. An unknown column becomes character zero.
func (t *directiveTarget) point(position token.Position, columns string) (indexPoint, bool) {
	if position.Line < 1 || position.Line > len(t.starts) {
		return indexPoint{}, false
	}
	line := t.data[t.starts[position.Line-1]:]
	if next := bytes.IndexByte(line, '\n'); next >= 0 {
		line = line[:next]
	}
	line = bytes.TrimSuffix(line, []byte("\r"))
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

// identifierAt requires the span to cover one whole identifier. The bytes
// already match the generation's fingerprint; this rejects a span that does
// not belong to them.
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
