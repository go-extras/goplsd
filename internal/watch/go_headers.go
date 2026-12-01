package watch

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"go/ast"
	"go/parser"
	goscan "go/scanner"
	"go/token"
	"io"
	"maps"
	"slices"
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
	full      map[string]bool
	prefix    map[string]int
	selection [sha256.Size]byte
}

// WithUnselectedGoHeaders enables header proofs for regular Go files observed
// directly in shallow roots. The caller supplies all paths selected by Go,
// including declarations and inputs selected through other package roles.
func (o Options) WithUnselectedGoHeaders(full []string) Options {
	plan := &goHeaderPlan{full: make(map[string]bool, len(full))}
	for _, path := range full {
		plan.full[path] = true
	}
	hash := sha256.New()
	var length [8]byte
	for _, path := range slices.Sorted(maps.Keys(plan.full)) {
		binary.LittleEndian.PutUint64(length[:], uint64(len(path)))
		hash.Write(length[:])
		_, _ = io.WriteString(hash, path)
	}
	hash.Sum(plan.selection[:0])
	o.goHeaders = plan
	return o
}

// SamePinnedDiscoveryScope compares a new selection with the exact requested
// scope that produced a retained observation. The retained prefix boundaries
// are reusable only with a fresh observation of that same scope and revision.
func (o Options) SamePinnedDiscoveryScope(retained Options) bool {
	if o.goHeaders == nil || retained.goHeaders == nil {
		return o.SamePinnedScope(retained)
	}
	if o.goHeaders.prefix != nil || retained.goHeaders.prefix == nil || o.goHeaders.selection != retained.goHeaders.selection {
		return false
	}
	o.goHeaders = retained.goHeaders
	return o.SamePinnedScope(retained)
}

// FixGoHeaders records each safe header boundary established on a successful
// scan. Subsequent scans compare the same bytes; a different prefix or file
// set requires discovery to make a new plan.
func (o Options) FixGoHeaders(snapshot Snapshot) Options {
	if o.goHeaders == nil {
		return o
	}
	plan := &goHeaderPlan{prefix: make(map[string]int), selection: o.goHeaders.selection}
	for path, entry := range snapshot.Entries {
		if entry.HeaderBytes > 0 && entry.HeaderBytes <= goHeaderProbeSize {
			plan.prefix[path] = entry.HeaderBytes
		}
	}
	o.goHeaders = plan
	return o
}

func sameGoHeaders(left, right *goHeaderPlan) bool {
	if left == nil || right == nil {
		return left == right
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
