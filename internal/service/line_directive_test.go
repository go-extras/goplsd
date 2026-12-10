package service

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/semanticindex"
	"github.com/go-extras/goplsd/internal/watch"
)

type directiveFixture struct {
	root, sibling, gen string
	excluded, filters  []string
}

// newDirectiveFixture writes the native line directive sources into a
// checkout and gives the generated file targets with multi-byte runes.
func newDirectiveFixture(t *testing.T) directiveFixture {
	t.Helper()
	c := qt.New(t)
	parent, err := project.CanonicalPath(t.TempDir())
	c.Assert(err, qt.IsNil)
	f := directiveFixture{root: filepath.Join(parent, "main"), sibling: filepath.Join(parent, "sibling")}
	f.gen = filepath.Join(f.root, "mapped", "gen.go")
	// The shared fixture's /nonexistent path is relative on Windows. Use a
	// missing path that is absolute on every platform and outside the checkout.
	missing := filepath.Join(parent, "nonexistent", "elsewhere.go")
	gen := strings.Replace(lineDirectiveSource("", filepath.Join(f.sibling, "mapped", "plain.go")), "/nonexistent/elsewhere.go", missing, 1)
	writeLineDirectiveSources(t, f.root, gen)
	writeLineDirectiveSources(t, f.sibling, lineDirectiveSource("", filepath.Join(f.root, "mapped", "plain.go")))
	writeDirectiveTargets(t, f.root)
	return f
}

// inputs scans the checkout as the manager does and returns the read
// authority of a generation built from that inventory.
func (f directiveFixture) inputs(t *testing.T) *lineDirectiveInputs {
	t.Helper()
	inventory, err := watch.Scan(t.Context(), watch.Options{Roots: []string{f.root}, ExcludedRoots: f.excluded,
		Filters: f.filters, FilterRoot: f.root, MaxFiles: 1000, MaxBytes: 64 << 20, MaxRegistrations: 1000})
	qt.New(t).Assert(err, qt.IsNil)
	return newLineDirectiveInputs(watch.Options{Roots: []string{f.root}, ExcludedRoots: f.excluded,
		Filters: f.filters, FilterRoot: f.root}, inventory)
}

// mapper returns a request mapper for a generation observed now.
func (f directiveFixture) mapper(t *testing.T) *lineDirectiveMapper {
	t.Helper()
	return newLineDirectiveMapper(t.Context(), f.inputs(t))
}

func mapTarget(t *testing.T, m *lineDirectiveMapper, path string, location indexRange) *indexLineDirective {
	t.Helper()
	got, err := m.target(path, location)
	qt.New(t).Assert(err, qt.IsNil)
	return got
}

// writeDirectiveTargets gives the line directive sources existing targets
// with multi-byte runes before the mapped columns.
func writeDirectiveTargets(t *testing.T, root string) {
	t.Helper()
	c := qt.New(t)
	var template strings.Builder
	for line := 1; line <= 45; line++ {
		template.WriteString("{{/* é line */}} \U0001F600 template line text\n")
	}
	for name, text := range map[string]string{
		"template.tmpl": template.String(),
		"utf.tmpl":      "\U0001F600é" + strings.Repeat("-", 60) + "\n",
	} {
		c.Assert(os.WriteFile(filepath.Join(root, "mapped", name), []byte(text), 0o600), qt.IsNil)
	}
}

func (f directiveFixture) write(t *testing.T, name, text string) {
	t.Helper()
	c := qt.New(t)
	path := filepath.Join(f.root, filepath.FromSlash(name))
	c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
	// #nosec G703 -- The test writes a fixed fixture name inside its own temporary checkout.
	c.Assert(os.WriteFile(path, []byte(text), 0o600), qt.IsNil)
}

// physicalRange returns the LSP range of the identifier that follows anchor.
func physicalRange(t *testing.T, path, anchor, identifier string) (indexRange, int) {
	t.Helper()
	c := qt.New(t)
	src, err := os.ReadFile(path) // #nosec G304 -- The test reads its own fixture.
	c.Assert(err, qt.IsNil)
	at := strings.Index(string(src), anchor)
	c.Assert(at >= 0, qt.IsTrue, qt.Commentf("anchor %q", anchor))
	start := at + strings.Index(anchor, identifier)
	point := func(offset int) indexPoint {
		lineStart := strings.LastIndexByte(string(src[:offset]), '\n') + 1
		return indexPoint{Line: strings.Count(string(src[:offset]), "\n"), Character: len(utf16.Encode([]rune(string(src[lineStart:offset]))))}
	}
	return indexRange{Start: point(start), End: point(start + len(identifier))}, start
}

// expectedDirective is the oracle: go/parser positions adjusted by go/token,
// then checked against the target bytes.
func expectedDirective(t *testing.T, root, physical string, offset, length int) *indexLineDirective {
	t.Helper()
	c := qt.New(t)
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, physical, nil, parser.SkipObjectResolution)
	c.Assert(err, qt.IsNil)
	var ident *ast.Ident
	ast.Inspect(file, func(node ast.Node) bool {
		if id, ok := node.(*ast.Ident); ok && fset.Position(id.Pos()).Offset == offset {
			ident = id
		}
		return ident == nil
	})
	c.Assert(ident, qt.IsNotNil)
	c.Assert(ident.Name, qt.HasLen, length)
	from, to := fset.PositionFor(ident.Pos(), true), fset.PositionFor(ident.End(), true)
	if from == fset.PositionFor(ident.Pos(), false) {
		return nil
	}
	if from.Filename == "" {
		return &indexLineDirective{Status: lineDirectiveNoFilename}
	}
	target := filepath.Clean(from.Filename)
	if !watch.Within(root, target) {
		return &indexLineDirective{Status: lineDirectiveOutsideScope}
	}
	data, err := os.ReadFile(target) // #nosec G304 -- The oracle reads a fixture inside its checkout.
	if os.IsNotExist(err) {
		return &indexLineDirective{Status: lineDirectiveMissing}
	}
	c.Assert(err, qt.IsNil)
	lines := strings.Split(string(data), "\n")
	inside := true
	point := func(position token.Position) indexPoint {
		if position.Line > len(lines) {
			inside = false
			return indexPoint{}
		}
		if position.Column == 0 {
			return indexPoint{Line: position.Line - 1}
		}
		line := lines[position.Line-1]
		if position.Column-1 > len(line) || !utf8.ValidString(line[:position.Column-1]) {
			inside = false
			return indexPoint{}
		}
		return indexPoint{Line: position.Line - 1, Character: len(utf16.Encode([]rune(line[:position.Column-1])))}
	}
	columns := "utf-16"
	if from.Column == 0 {
		columns = "unknown"
	}
	start, end := point(from), point(to)
	if !inside {
		return &indexLineDirective{Status: lineDirectiveOutsideTarget}
	}
	return &indexLineDirective{Status: lineDirectiveMapped, URI: watch.PathURI(target),
		Range: &indexRange{Start: start, End: end}, Columns: columns}
}

func TestLineDirectiveTargetsMatchTheGoTokenOracle(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	f := newDirectiveFixture(t)
	f.write(t, "mapped/other.go", "package mapped\n\n\n\n\n\n// a line long enough for the inline directive column\n")
	statuses := map[string]int{}
	for _, probe := range []struct{ anchor, identifier string }{
		{"func Mapped()", "Mapped"},
		{"return Plain()", "Plain"},
		{"func Inline()", "Inline"},
		{"return Mapped()", "Mapped"},
		{"var Value", "Value"},
		{"func Shifted()", "Shifted"},
		{"func Restored()", "Restored"},
		{"func Foreign()", "Foreign"},
		{"func Invalid()", "Invalid"},
		{"var Wide", "Wide"},
		{"Target = Wide", "Wide"},
		{"var Target", "Target"},
	} {
		location, offset := physicalRange(t, f.gen, probe.anchor, probe.identifier)
		got := mapTarget(t, f.mapper(t), f.gen, location)
		want := expectedDirective(t, f.root, f.gen, offset, len(probe.identifier))
		c.Assert(got, qt.DeepEquals, want, qt.Commentf("%s", probe.anchor))
		if got != nil {
			statuses[got.Status]++
		}
	}
	// The fixture covers every status the oracle can produce here.
	for _, status := range []string{lineDirectiveMapped, lineDirectiveNoFilename, lineDirectiveOutsideScope} {
		c.Assert(statuses[status] > 0, qt.IsTrue, qt.Commentf("%s not covered: %v", status, statuses))
	}
	// A file without directives reports no target.
	plain := filepath.Join(f.root, "mapped", "plain.go")
	location, _ := physicalRange(t, plain, "func Plain()", "Plain")
	c.Assert(mapTarget(t, f.mapper(t), plain, location), qt.IsNil)
}

func TestLineDirectiveTargetStatuses(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	f := newDirectiveFixture(t)
	target := func(anchor, identifier string) *indexLineDirective {
		location, _ := physicalRange(t, f.gen, anchor, identifier)
		return mapTarget(t, f.mapper(t), f.gen, location)
	}
	c.Assert(target("func Inline()", "Inline").Status, qt.Equals, lineDirectiveMissing)
	c.Assert(target("var Value", "Value").Status, qt.Equals, lineDirectiveOutsideScope)
	c.Assert(target("func Shifted()", "Shifted").Status, qt.Equals, lineDirectiveNoFilename)
	// A target in the sibling checkout exists but stays outside this checkout.
	c.Assert(target("func Foreign()", "Foreign").Status, qt.Equals, lineDirectiveOutsideScope)
	// The mapped location keeps the physical range; only the target moves.
	mapped := target("func Mapped()", "Mapped")
	c.Assert(mapped.Status, qt.Equals, lineDirectiveMapped)
	c.Assert(mapped.URI, qt.Equals, watch.PathURI(filepath.Join(f.root, "mapped", "template.tmpl")))
	c.Assert(mapped.Range.Start.Line, qt.Equals, 39)

	// A directory is not a target.
	c.Assert(os.Mkdir(filepath.Join(f.root, "mapped", "other.go"), 0o700), qt.IsNil)
	c.Assert(target("func Inline()", "Inline").Status, qt.Equals, lineDirectiveNotRegular)

	// A target line beyond the end of the file is outside the target.
	f.write(t, "mapped/template.tmpl", "short\n")
	c.Assert(target("func Mapped()", "Mapped").Status, qt.Equals, lineDirectiveOutsideTarget)

	// A stale physical span is not mapped.
	location, _ := physicalRange(t, f.gen, "func Mapped()", "Mapped")
	location.Start.Character++
	c.Assert(mapTarget(t, f.mapper(t), f.gen, location).Status, qt.Equals, lineDirectiveSourceChanged)

	// A symlink that replaces an observed target is never followed.
	if runtime.GOOS != "windows" {
		stale := f.inputs(t)
		outside := filepath.Join(filepath.Dir(f.root), "outside.tmpl")
		c.Assert(os.WriteFile(outside, []byte(strings.Repeat("x\n", 50)), 0o600), qt.IsNil)
		c.Assert(os.Remove(filepath.Join(f.root, "mapped", "template.tmpl")), qt.IsNil)
		c.Assert(os.Symlink(outside, filepath.Join(f.root, "mapped", "template.tmpl")), qt.IsNil)
		location, _ := physicalRange(t, f.gen, "func Mapped()", "Mapped")
		c.Assert(mapTarget(t, newLineDirectiveMapper(t.Context(), stale), f.gen, location).Status, qt.Equals, lineDirectiveOutsideScope)
	}
}

// Reads stay inside the generation's inventory. A file is read only when it
// is an observed entry whose bytes still match that observation.
func TestLineDirectiveReadsFollowTheGenerationInventory(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	f := newDirectiveFixture(t)
	mapped, _ := physicalRange(t, f.gen, "func Mapped()", "Mapped")
	inline, _ := physicalRange(t, f.gen, "func Inline()", "Inline")

	// An edit after the inventory is not mapped from the new bytes.
	stale := f.inputs(t)
	f.write(t, "mapped/template.tmpl", strings.Repeat("edited\n", 45))
	c.Assert(mapTarget(t, newLineDirectiveMapper(t.Context(), stale), f.gen, mapped).Status, qt.Equals, lineDirectiveTargetChanged)
	gen, err := os.ReadFile(f.gen) // #nosec G304 -- The test edits its own fixture.
	c.Assert(err, qt.IsNil)
	f.write(t, "mapped/gen.go", string(gen)+"\n")
	c.Assert(mapTarget(t, newLineDirectiveMapper(t.Context(), stale), f.gen, mapped).Status, qt.Equals, lineDirectiveSourceChanged)

	// A file created after the inventory exists but is not observed.
	stale = f.inputs(t)
	f.write(t, "mapped/other.go", "package mapped\n\n\n\n\n\n// a line long enough for the inline directive column\n")
	c.Assert(mapTarget(t, newLineDirectiveMapper(t.Context(), stale), f.gen, inline).Status, qt.Equals, lineDirectiveUnobserved)
	c.Assert(mapTarget(t, f.mapper(t), f.gen, inline).Status, qt.Equals, lineDirectiveMapped)

	// A filtered directory is not observed.
	f.write(t, "skipped/gen.go", strings.Replace(string(gen), "//line template.tmpl:40:1\n", "//line ../mapped/template.tmpl:40:1\n", 1))
	f.write(t, "mapped/redirect.go", "package mapped\n\n//line ../skipped/other.tmpl:1\nvar Redirected = 1\n")
	f.write(t, "skipped/other.tmpl", "x\n")
	filtered := f
	filtered.filters = []string{"-skipped"}
	redirect := filepath.Join(f.root, "mapped", "redirect.go")
	redirected, _ := physicalRange(t, redirect, "var Redirected", "Redirected")
	c.Assert(mapTarget(t, filtered.mapper(t), redirect, redirected).Status, qt.Equals, lineDirectiveOutsideScope)
	skipped := filepath.Join(f.root, "skipped", "gen.go")
	location, _ := physicalRange(t, skipped, "func Mapped()", "Mapped")
	c.Assert(mapTarget(t, filtered.mapper(t), skipped, location).Status, qt.Equals, lineDirectiveUnsupportedSource)

	// A nested registered checkout is excluded even below the root.
	nested := f
	nested.excluded = []string{filepath.Join(f.root, "skipped")}
	c.Assert(mapTarget(t, nested.mapper(t), redirect, redirected).Status, qt.Equals, lineDirectiveOutsideScope)
	c.Assert(mapTarget(t, nested.mapper(t), skipped, location).Status, qt.Equals, lineDirectiveUnsupportedSource)
	if runtime.GOOS != "windows" {
		// A later link to the excluded checkout does not reveal its files.
		// The scan itself refuses such a link, so only a stale inventory
		// can meet it.
		f.write(t, "mapped/redirect.go", "package mapped\n\n//line link/other.tmpl:1\nvar Redirected = 1\n")
		stale := nested.inputs(t)
		c.Assert(os.Symlink(filepath.Join(f.root, "skipped"), filepath.Join(f.root, "mapped", "link")), qt.IsNil)
		c.Assert(mapTarget(t, newLineDirectiveMapper(t.Context(), stale), redirect, redirected).Status, qt.Equals, lineDirectiveOutsideScope)

		// An observed directory replaced by a link into the excluded
		// checkout is not read, even when the file there matches the
		// observed size, time and bytes.
		c.Assert(os.Remove(filepath.Join(f.root, "mapped", "link")), qt.IsNil)
		f.write(t, "alias/t.tmpl", "x\n")
		f.write(t, "skipped/t.tmpl", "x\n")
		observed, err := os.Stat(filepath.Join(f.root, "alias", "t.tmpl"))
		c.Assert(err, qt.IsNil)
		c.Assert(os.Chtimes(filepath.Join(f.root, "skipped", "t.tmpl"), observed.ModTime(), observed.ModTime()), qt.IsNil)
		f.write(t, "mapped/redirect.go", "package mapped\n\n//line ../alias/t.tmpl:1\nvar Redirected = 1\n")
		c.Assert(mapTarget(t, nested.mapper(t), redirect, redirected).Status, qt.Equals, lineDirectiveMapped)
		stale = nested.inputs(t)
		c.Assert(os.Rename(filepath.Join(f.root, "alias"), filepath.Join(f.root, "alias.old")), qt.IsNil)
		c.Assert(os.Symlink(filepath.Join(f.root, "skipped"), filepath.Join(f.root, "alias")), qt.IsNil)
		c.Assert(mapTarget(t, newLineDirectiveMapper(t.Context(), stale), redirect, redirected).Status, qt.Equals, lineDirectiveOutsideScope)
	}

	// A dependency declaration outside the read roots stays physical.
	dependency := filepath.Join(f.sibling, "mapped", "gen.go")
	location, _ = physicalRange(t, dependency, "func Mapped()", "Mapped")
	c.Assert(mapTarget(t, f.mapper(t), dependency, location).Status, qt.Equals, lineDirectiveUnsupportedSource)
}

func TestLineDirectiveReadsDeclaredSourceRoot(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	f := newDirectiveFixture(t)
	external, err := project.CanonicalPath(t.TempDir())
	c.Assert(err, qt.IsNil)
	template := filepath.Join(external, "template.tmpl")
	c.Assert(os.WriteFile(template, []byte("named line\n"), 0o600), qt.IsNil)
	name := template
	if runtime.GOOS != "windows" {
		name = filepath.Join(f.root, "mapped", "alias.tmpl")
		c.Assert(os.Symlink(template, name), qt.IsNil)
	}
	f.write(t, "mapped/external.go", "package mapped\n\n//line "+name+":1\nvar External = 1\n")
	path := filepath.Join(f.root, "mapped", "external.go")
	location, _ := physicalRange(t, path, "var External", "External")
	options := watch.Options{Roots: []string{f.root, external}, MaxFiles: 1000, MaxBytes: 64 << 20, MaxRegistrations: 2}
	inventory, err := watch.Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	mapped := mapTarget(t, newLineDirectiveMapper(t.Context(), newLineDirectiveInputs(options, inventory)), path, location)
	c.Assert(mapped.Status, qt.Equals, lineDirectiveMapped)
	c.Assert(mapped.URI, qt.Equals, watch.PathURI(template))
}

func TestLineDirectiveReadsAreBounded(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	f := newDirectiveFixture(t)
	location, _ := physicalRange(t, f.gen, "func Mapped()", "Mapped")
	inputs := f.inputs(t)

	// Size the budget so the source can finish, but the target cannot be
	// cached. The mapper must share one budget across both reads.
	calibration := newLineDirectiveMapper(t.Context(), inputs)
	_, err := calibration.source(f.gen)
	c.Assert(err, qt.IsNil)
	sourceCharge := maxLineDirectiveRequestBytes - calibration.remaining
	m := newLineDirectiveMapper(t.Context(), inputs)
	m.remaining = sourceCharge + 64
	_, err = m.source(f.gen)
	c.Assert(err, qt.IsNil)
	_, err = m.target(f.gen, location)
	c.Assert(err, qt.ErrorIs, errLineDirectiveBudget)
	failure, ok := errors.AsType[*contract.Error](directiveError(contract.Identity{}, err))
	c.Assert(ok, qt.IsTrue)
	c.Assert(failure.Data().Code, qt.Equals, contract.CodeResourceExhausted)

	// The target bytes fit this budget, but a line-start table does not.
	template := filepath.Join(f.root, "mapped", "template.tmpl")
	info, err := os.Stat(template)
	c.Assert(err, qt.IsNil)
	m = newLineDirectiveMapper(t.Context(), inputs)
	m.remaining = 128 + 2*int64(len(template)) + info.Size()
	_, err = m.read(template)
	c.Assert(err, qt.ErrorIs, errLineDirectiveBudget)
	c.Assert(m.targets[template].starts, qt.IsNil)

	// Cancellation stops the request instead of reporting a status.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = newLineDirectiveMapper(ctx, inputs).target(f.gen, location)
	c.Assert(err, qt.ErrorIs, context.Canceled)
}

func TestLineDirectiveTargetsFollowEdits(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	f := newDirectiveFixture(t)
	target := func(anchor, identifier string) *indexLineDirective {
		location, offset := physicalRange(t, f.gen, anchor, identifier)
		got := mapTarget(t, f.mapper(t), f.gen, location)
		c.Assert(got, qt.DeepEquals, expectedDirective(t, f.root, f.gen, offset, len(identifier)))
		return got
	}
	before := target("var Target", "Target")
	c.Assert(before.Columns, qt.Equals, "utf-16")
	// Editing the target changes UTF-16 columns without touching the source.
	f.write(t, "mapped/utf.tmpl", "\U0001F600\U0001F600\U0001F600é"+strings.Repeat("-", 60)+"\n")
	after := target("var Target", "Target")
	c.Assert(after.Range.Start.Line, qt.Equals, before.Range.Start.Line)
	c.Assert(after.Range.Start.Character, qt.Not(qt.Equals), before.Range.Start.Character)
	// Editing the directive moves the target and drops a column.
	gen, err := os.ReadFile(f.gen) // #nosec G304 -- The test edits its own fixture.
	c.Assert(err, qt.IsNil)
	f.write(t, "mapped/gen.go", strings.Replace(string(gen), "//line template.tmpl:40:1\n", "//line template.tmpl:12\n", 1))
	moved := target("func Mapped()", "Mapped")
	c.Assert(moved.Range.Start, qt.Equals, indexPoint{Line: 11})
	c.Assert(moved.Columns, qt.Equals, "unknown")
}

// expectedLocationDirective applies the oracle to an indexed location.
func expectedLocationDirective(t *testing.T, root string, location indexLocation) *indexLineDirective {
	t.Helper()
	c := qt.New(t)
	path, err := watch.URIPath(location.URI)
	c.Assert(err, qt.IsNil)
	src, err := os.ReadFile(path) // #nosec G304 -- The location names a file in the test's checkout.
	c.Assert(err, qt.IsNil)
	offset := func(point indexPoint) int {
		lines := strings.SplitAfter(string(src), "\n")
		at := 0
		for _, line := range lines[:point.Line] {
			at += len(line)
		}
		units := 0
		for _, r := range lines[point.Line] {
			if units == point.Character {
				break
			}
			units += len(utf16.Encode([]rune{r}))
			at += utf8.RuneLen(r)
		}
		return at
	}
	start := offset(location.Range.Start)
	return expectedDirective(t, root, path, start, offset(location.Range.End)-start)
}

func TestLineDirectivesRequireLatestInputs(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	f := newDirectiveFixture(t)
	s := &indexedSession{root: f.root}
	zero := 0
	_, err := s.indexedLocations(t.Context(), contract.Identity{}, f.inputs(t), indexArguments{URI: watch.PathURI(f.gen), ByteOffset: &zero, LineDirectives: true},
		false, true, func(context.Context, semanticindex.Query, bool) (semanticindex.Result, error) {
			t.Fatal("a snapshot read with line directives reached the index")
			return semanticindex.Result{}, nil
		}, f.mapper(t))
	var failure *contract.Error
	c.Assert(err, qt.ErrorAs, &failure)
	c.Assert(failure.Data().Code, qt.Equals, contract.CodeInvalidConfiguration)
}

func TestHybridNavigationDoesNotOfferLineDirectives(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	offered := func(directives bool) bool {
		properties, ok := indexedQuerySchema("", true, directives)["properties"].(map[string]any)
		c.Assert(ok, qt.IsTrue)
		_, ok = properties["lineDirectives"]
		return ok
	}
	c.Assert(offered(false), qt.IsFalse)
	c.Assert(offered(true), qt.IsTrue)
	_, err := decodeHybridNavigation(&mcp.CallToolParams{Name: hybridDefinition, Arguments: map[string]any{
		"uri": watch.PathURI(filepath.Join(t.TempDir(), "file.go")), "byteOffset": 0, "lineDirectives": true,
	}})
	var failure *contract.Error
	c.Assert(err, qt.ErrorAs, &failure)
	c.Assert(failure.Data().Code, qt.Equals, contract.CodeInvalidConfiguration)
}
