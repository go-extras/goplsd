package watch

import (
	"bytes"
	"crypto/sha256"
	"go/ast"
	"go/parser"
	goscan "go/scanner"
	"go/token"
	"maps"
	"strings"
)

const goHeaderProbeSize = 4096

// GoHeader identifies the loader-visible prefix of a regular Go source file.
// A zero value means that the file requires ordinary metadata discovery.
type GoHeader struct {
	Bytes  int
	Digest [sha256.Size]byte
}

// ProveGoHeader returns a bounded proof of the package clause, build
// constraints, imports, and the first declaration token. Files whose loader
// behavior can depend on later bytes do not produce a proof.
func ProveGoHeader(data []byte) GoHeader {
	length := goHeaderLength(data[:min(len(data), goHeaderProbeSize)])
	if length == 0 {
		return GoHeader{}
	}
	return GoHeader{Bytes: length, Digest: sha256.Sum256(data[:length])}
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
	plan := &goHeaderPlan{prefix: make(map[string]int)}
	for path, entry := range snapshot.Entries {
		if entry.HeaderBytes > 0 && entry.HeaderBytes <= goHeaderProbeSize {
			plan.prefix[path] = entry.HeaderBytes
		}
	}
	manifest := snapshot.reuseTree
	sameScope := manifest != nil && o.SamePinnedScope(manifest.scope)
	o.goHeaders = plan
	if sameScope {
		updated := *manifest
		updated.scope = o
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

// goHeaderLength proves a complete package/import header and the first token
// after it. Qualified Go loaders look past the header for embed directives
// only when embed is imported. Ambiguous syntax and embeds use full hashes.
func goHeaderLength(data []byte) int {
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, "", data, parser.ImportsOnly|parser.SkipObjectResolution)
	if err != nil || importsSpecialPackage(file.Imports) {
		return 0
	}
	offset := set.File(file.End()).Offset(file.End())
	rest := data[offset:]
	var lexer goscan.Scanner
	input := token.NewFileSet().AddFile("", -1, len(rest))
	lexer.Init(input, rest, nil, 0)
	pos, kind, _ := lexer.Scan()
	start := input.Offset(pos)
	if lexer.ErrorCount != 0 || !bytes.ContainsRune(rest[:start], '\n') {
		return 0
	}
	switch kind {
	case token.CONST, token.VAR, token.TYPE, token.FUNC:
		end := start + len(kind.String())
		if end < len(rest) && (rest[end] == ' ' || rest[end] == '\t' || rest[end] == '\r' || rest[end] == '\n') {
			return offset + end + 1
		}
	}
	return 0
}

func importsSpecialPackage(imports []*ast.ImportSpec) bool {
	for _, spec := range imports {
		// Unusual string escapes fall back so the import's decoded form cannot
		// conceal a package that changes how much input the Go loader reads.
		literal := spec.Path.Value
		if !strings.HasPrefix(literal, "\"") || literal == `"embed"` || literal == `"C"` || strings.ContainsAny(literal, "\\\r") {
			return true
		}
	}
	return false
}
