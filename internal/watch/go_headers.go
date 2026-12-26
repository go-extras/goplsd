package watch

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"go/ast"
	"go/parser"
	goscan "go/scanner"
	"go/token"
	"maps"
	"strings"
)

const goHeaderProbeSize = 4096

// Selected source files are already in memory. Give long package comments
// room here without increasing the disk probe for unselected files.
const maxSourceHeaderBytes = 64 << 10

// GoHeader identifies what the Go loader reads from a regular source file:
// every byte through the line of the package clause, which holds the build
// constraints and directives, and then the import declarations. Comments and
// blank lines after that line do not change it.
type GoHeader [sha256.Size]byte

// ProveGoHeader checks the header of a complete source file. If the first
// declaration is beyond the bound or later bytes can affect the loader,
// the caller must use ordinary metadata discovery.
func ProveGoHeader(data []byte) (GoHeader, bool) {
	return proveGoHeader(data, false)
}

// proveGoHeader also accepts a file that imports embed if the caller looks for
// the embed directives itself.
func proveGoHeader(data []byte, embed bool) (GoHeader, bool) {
	data = data[:min(len(data), maxSourceHeaderBytes)]
	file, end := parseGoHeader(data, embed)
	if end == 0 {
		return GoHeader{}, false
	}
	// The first declaration follows on a later line, so the clause ends in one.
	clause := int(file.Name.End() - file.FileStart)
	clause += bytes.IndexByte(data[clause:], '\n')
	record := fmt.Appendf(nil, "%d\n%s\n", clause, data[:clause])
	for _, spec := range file.Imports {
		name := ""
		if spec.Name != nil {
			name = spec.Name.Name
		}
		record = fmt.Appendf(record, "%q %s\n", name, spec.Path.Value)
	}
	return sha256.Sum256(record), true
}

type goHeaderPlan struct {
	full   map[string]bool
	prefix map[string]int
}

// WithUnselectedGoHeaders enables header proofs for regular Go files observed
// directly in shallow roots. The caller supplies all paths selected by Go,
// including declarations and inputs selected through other package roles.
func (o Options) WithUnselectedGoHeaders(full []string) Options {
	plan := &goHeaderPlan{full: make(map[string]bool, len(full))}
	for _, path := range full {
		plan.full[path] = true
	}
	o.goHeaders = plan
	return o
}

// FixGoHeaders records the exact header boundaries from the inventory. When
// the inventory was taken with these options, its reuse manifest can prove
// the same inputs using the fixed plan.
func (o Options) FixGoHeaders(snapshot Snapshot) (Options, Snapshot) {
	if o.goHeaders == nil {
		return o, snapshot
	}
	manifest := snapshot.reuseTree
	sameScope := manifest != nil && o.SamePinnedScope(manifest.scope)
	o.goHeaders = &goHeaderPlan{prefix: make(map[string]int)}
	ready := sameScope
	for path, entry := range snapshot.Entries {
		if entry.HeaderBytes > 0 && entry.HeaderBytes <= goHeaderProbeSize {
			o.goHeaders.prefix[path] = entry.HeaderBytes
		}
		// A fixed plan defaults to full content. Each nonzero boundary
		// must belong to a shallow Go file, even on a restored snapshot.
		if ready && entry.HeaderBytes != 0 && !entry.Mode.IsDir() {
			ready = o.compactGoHeaderLimit(path, snapshot.Entries) == entry.HeaderBytes
		}
	}
	if sameScope {
		updated := *manifest
		updated.scope = o
		updated.headersReady = ready
		snapshot.reuseTree = &updated
	}
	return o, snapshot
}

func sameGoHeaders(left, right *goHeaderPlan) bool {
	if left == right {
		return true
	}
	if left == nil || right == nil {
		return false
	}
	return (left.prefix == nil) == (right.prefix == nil) && maps.Equal(left.full, right.full) && maps.Equal(left.prefix, right.prefix)
}

func (o Options) goHeaderLimit(path string) int {
	plan := o.goHeaders
	if plan == nil || !strings.HasSuffix(path, ".go") {
		return 0
	}
	if plan.prefix != nil {
		return plan.prefix[path]
	}
	if plan.full[path] {
		return 0
	}
	return -1 // Discover a boundary within the probe.
}

func goHeaderLength(data []byte) int {
	_, length := parseGoHeader(data, false)
	return length
}

// parseGoHeader proves a complete package/import header and the first token
// after it, and returns the length of both. Qualified Go loaders look past the
// header for embed directives only when embed is imported. Ambiguous syntax
// has no proof, and the length is zero. An embed has one only if allowed.
func parseGoHeader(data []byte, embed bool) (*ast.File, int) {
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, "", data, parser.ImportsOnly|parser.SkipObjectResolution)
	if err != nil || importsSpecialPackage(file.Imports, embed) {
		return nil, 0
	}
	offset := set.File(file.End()).Offset(file.End())
	rest := data[offset:]
	var lexer goscan.Scanner
	input := token.NewFileSet().AddFile("", -1, len(rest))
	lexer.Init(input, rest, nil, 0)
	pos, kind, _ := lexer.Scan()
	start := input.Offset(pos)
	if lexer.ErrorCount != 0 || !bytes.ContainsRune(rest[:start], '\n') {
		return nil, 0
	}
	switch kind {
	case token.CONST, token.VAR, token.TYPE, token.FUNC:
		end := start + len(kind.String())
		if end < len(rest) && (rest[end] == ' ' || rest[end] == '\t' || rest[end] == '\r' || rest[end] == '\n') {
			return file, offset + end + 1
		}
	}
	return nil, 0
}

func importsSpecialPackage(imports []*ast.ImportSpec, embed bool) bool {
	for _, spec := range imports {
		// Unusual string escapes fall back so the import's decoded form cannot
		// conceal a package that changes how much input the Go loader reads.
		literal := spec.Path.Value
		if !strings.HasPrefix(literal, "\"") || literal == `"embed"` && !embed || literal == `"C"` || strings.ContainsAny(literal, "\\\r") {
			return true
		}
	}
	return false
}
