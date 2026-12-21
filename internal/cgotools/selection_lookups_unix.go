//go:build darwin || linux

package cgotools

import (
	"context"
	"crypto/sha256"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/go-extras/goplsd/internal/safefs"
)

func (g *compilerSearch) readHeader(ctx context.Context, file compilerFile) *headerRequests {
	if requests, ok := g.sources[file]; ok {
		return requests
	}
	root, err := safefs.OpenRoot(filepath.Dir(file.Physical))
	if err != nil {
		return nil
	}
	data, _, err := safefs.ReadFile(ctx, root, filepath.Base(file.Physical), g.remaining)
	if root.Close() != nil || err != nil || sha256.Sum256(data) != file.Digest {
		return nil
	}
	g.remaining -= int64(len(data))
	requests := scanHeaderRequests(data)
	g.sources[file] = requests
	return requests
}

type translatedHeader struct {
	dir      string
	requests *headerRequests
}

func (g *compilerSearch) headerLookups(ctx context.Context, s *compilerSelection, c compilerCall, dirs []string) bool {
	dirs = append(dirs, g.includes...)
	var headers []translatedHeader
	for _, file := range c.Dependencies {
		if file.Physical == "" || file.Tool {
			return false
		}
		parent := filepath.Dir(file.Path)
		if file.Path != file.Physical {
			if !g.sdkHeaderAlias(file) {
				return false
			}
			// A quoted search might use the spelling or the target's
			// parent. Require a search independent of either directory.
			parent = ""
		}
		headers = append(headers, translatedHeader{parent, g.readHeader(ctx, file)})
	}
	for _, gen := range c.Generated {
		path := filepath.Join(s.work, gen.Name)
		if !gen.Present || !s.retired(path) {
			return false
		}
		headers = append(headers, translatedHeader{filepath.Dir(path), scanHeaderRequests(gen.Data)})
	}
	if !c.namedSource(s.work) {
		if filepath.Dir(c.source()) != compilerPreambleDir(s.work) || (!s.recording && !s.missingPath(c.source())) {
			return false
		}
		if c.Assembly != nil && !s.missingPath(filepath.Join(c.Dir, filepath.Base(c.source()))) {
			return false
		}
		headers = append(headers, translatedHeader{filepath.Dir(c.source()), scanHeaderRequests(c.Input)})
	}
	if len(headers) == 0 || ctx.Err() != nil {
		return false
	}
	defines := make(map[string][]string)
	aliases := map[string]bool{"__has_include": true, "__has_include_next": true, "__has_embed": true}
	for _, header := range headers {
		// In a framework Clang also looks for nested frameworks relative
		// to the including file, even for __has_include without -F.
		if runtime.GOOS == "darwin" && strings.Contains(header.dir+"/", ".framework/") {
			return false
		}
		h := header.requests
		if h == nil {
			return false
		}
		for alias := range h.aliases {
			aliases[alias] = true
		}
		for key, defs := range h.defines {
			defines[key] = append(defines[key], defs...)
		}
	}
	for _, arg := range c.Args {
		if value, ok := strings.CutPrefix(arg, "-D"); ok {
			key, _, _ := strings.Cut(value, "=")
			defines[key] = append(defines[key], value)
		}
	}
	// The driver can insert stdc-predef.h before reading the first file.
	if runtime.GOOS == "linux" && !s.pinHeader(headerName{name: "stdc-predef.h"}, "", dirs) {
		return false
	}
	visited := make(map[string]bool)
	for _, header := range headers {
		for _, request := range header.requests.names {
			if !request.macro {
				if !s.pinHeader(request, header.dir, dirs) {
					return false
				}
				continue
			}
			// A single identifier is safe only when every possible
			// definition spells a complete literal header name.
			key := request.name
			if len(defines[key]) == 0 || strings.HasPrefix(key, "__") {
				return false
			}
			for _, value := range defines[key] {
				literal, ok := parseHeaderName(value)
				if !ok || !s.pinHeader(literal, header.dir, dirs) {
					return false
				}
			}
		}
		for _, cond := range header.requests.conditions {
			if !s.pinCondition(cond, header.dir, dirs, aliases, defines, visited) {
				return false
			}
		}
	}
	return true
}

func (s *compilerSelection) pinHeader(req headerName, parent string, dirs []string) bool {
	if !s.plan.frameworkLookup(s, req.name) {
		return false
	}
	if filepath.IsAbs(req.name) {
		return s.pinCandidate(req.name)
	}
	if req.quoted && (parent == "" || !s.pinCandidate(parent+"/"+req.name)) {
		return false
	}
	for _, dir := range dirs {
		if !s.pinCandidate(dir + "/" + req.name) {
			return false
		}
	}
	return true
}

// The replay recreates the retired tree from journaled regular files
// and directories only. Resolve ".." lexically only while inside it.
// An include that climbs out may still find an external header. Keep
// the remaining spelling verbatim so links outside the tree work.
func outsideBuild(path string) (string, bool) {
	depth := 1
	for {
		part, rest, more := strings.Cut(path, "/")
		switch part {
		case "..":
			depth--
			if depth == 0 {
				return rest, true
			}
		case ".", "":
		default:
			depth++
		}
		if !more {
			return "", false
		}
		path = rest
	}
}

func (s *compilerSelection) pinCandidate(path string) bool {
	if rel, ok := strings.CutPrefix(path, s.work+"/"); ok {
		base, tail, nested := strings.Cut(rel, "/")
		if nested && strings.HasPrefix(base, "go-build") {
			name := s.work + "/" + base
			if !s.recording && !s.missingPath(name) {
				return false
			}
			rest, escaped := outsideBuild(tail)
			if !escaped {
				return s.privateCandidate(path)
			}
			path = s.work + "/" + rest
		}
	}
	if !s.absent(path + ".gch") {
		return false
	}
	st, ok := s.lookup(path)
	if !ok || (st.inode != 0 && st.mode&unix.S_IFMT != unix.S_IFREG) {
		return false
	}
	// The compiler can cross a directory link before "..". The
	// dependency report stores cleaned paths. Only inspect the
	// contents of a candidate if both spellings agree on its location.
	// Absent names stay bound to the exact, uncleaned spelling.
	if st.inode != 0 && strings.Contains(path, "/../") {
		physical, err := filepath.EvalSymlinks(path)
		if err != nil || physical != filepath.Clean(path) {
			return false
		}
	}
	return true
}

// __has_include can influence the output without including any file.
// Enumerate its literal operand even when the containing branch was
// inactive. Refuse indirect expressions we cannot resolve to literals.
func (s *compilerSelection) pinCondition(line, parent string, dirs []string, operators map[string]bool, defines map[string][]string, visited map[string]bool) bool {
	// A standalone defined test never expands its operand. A function
	// macro with arbitrary token pasting is safe in this position only.
	if runtime.GOOS == "darwin" {
		if ppDefinedOnly.MatchString(line) {
			return true
		}
		if ppWidthTest.MatchString(line) {
			return clangWidthCheck(operators, defines, visited)
		}
	}
	last := ""
	for _, span := range ppTokens.FindAllStringIndex(line, -1) {
		key := line[span[0]:span[1]]
		if key == "##" || key == "__has_embed" {
			return false
		}
		if operators[key] && last != "defined" {
			expr := ppIncludeOp.FindStringSubmatch(trimCPP(line[span[1]:]))
			if len(expr) != 2 {
				return false
			}
			header, ok := parseHeaderName(expr[1])
			if !ok || !s.pinHeader(header, parent, dirs) {
				return false
			}
		} else if !operators[key] && !simpleConditional(key, operators, defines, visited) {
			return false
		}
		last = key
	}
	return true
}

// Follow names used in #if and #elif, regardless of branch. Pasting
// arbitrary tokens can synthesize another operator and must force replay.
func simpleConditional(name string, operators map[string]bool, defines map[string][]string, visited map[string]bool) bool {
	stack := []string{name}
	for len(stack) > 0 {
		key := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if operators[key] || key == "##" || key == "__has_embed" {
			return false
		}
		if visited[key] || len(defines[key]) == 0 {
			continue
		}
		visited[key] = true
		for _, definition := range defines[key] {
			if len(stack) > maxCompilerLookups {
				return false
			}
			if strings.Contains(definition, "##") {
				possible := pasteCandidates(definition)
				if possible == nil {
					return false
				}
				for op := range operators {
					if possible(op) {
						return false
					}
				}
				for id := range defines {
					if possible(id) {
						stack = append(stack, id)
					}
				}
				continue
			}
			stack = append(stack, ppTokens.FindAllString(definition, -1)...)
		}
	}
	return true
}
