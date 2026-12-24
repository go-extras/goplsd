// Package shortgo shortens Go declarations in a text for a coding agent. The
// text of a large package can fill the context of an agent, and most of it is
// comments.
package shortgo

import (
	"fmt"
	"go/ast"
	"go/doc"
	"go/parser"
	"go/scanner"
	"go/token"
	"slices"
	"strings"
)

const (
	// small is the size of texts that stay as they are.
	small = 16 << 10
	// outlined is the size of texts with shorter comments that keep the
	// fields of their types.
	outlined = 48 << 10
	// maximum bounds the text of the declarations. Claude Code, for example,
	// refuses larger answers.
	maximum = 64 << 10

	maxSentence = 200

	fenceStart = "```go\n"
	fenceEnd   = "```\n"
)

// Texts shortens the Go code blocks in the parts of an answer. Files of a
// package always lose what no other package can use. If the parts are still
// large together, a returned note says what else is missing. Blocks that do not
// parse stay as they are, unless the answer exceeds its limit.
func Texts(parts []string) (short []string, note string) {
	size := total(parts)
	parts = slices.Clone(parts)
	for i, part := range parts {
		parts[i] = exported(part)
	}
	if total(parts) <= small {
		return parts, ""
	}
	short = each(parts, shorterComments)
	missing := "Of the comments, it has only first sentences."
	if total(short) > outlined {
		short = each(short, outline)
		missing = "It has the first line of each declaration, without comments, fields and methods of interfaces."
	}
	short, left := cut(short)
	if slices.Equal(short, parts) {
		return parts, ""
	}
	note = fmt.Sprintf("This is a short form, because the complete text has %d KB. %s The source files have the rest.\n", size>>10, missing)
	if len(left) != 0 {
		note += "Left out: " + strings.Join(left, ", ") + ".\n"
	}
	return short, note
}

func total(parts []string) (size int) {
	for _, part := range parts {
		size += len(part)
	}
	return size
}

// each applies a function to every code block.
func each(parts []string, shorten func(code) string) []string {
	result := make([]string, len(parts))
	for i, part := range parts {
		var text strings.Builder
		for _, p := range pieces(part) {
			short, _ := parsed(p.block, shorten)
			text.WriteString(p.before + p.with(short))
		}
		result[i] = text.String()
	}
	return result
}

// A piece is a code block with the text before it. The last one of a text has
// no block.
type piece struct {
	before string
	block  string // the code
	raw    string // the code with its fences, as it was
}

// with returns the piece without the text before it, but with other code.
func (p piece) with(block string) string {
	if block == p.block {
		return p.raw
	}
	return fenceStart + block + fenceEnd
}

func pieces(part string) []piece {
	var result []piece
	for {
		before, rest, ok := strings.Cut(part, fenceStart)
		if !ok {
			return append(result, piece{before: before})
		}
		block, after := cutBlock(rest)
		result = append(result, piece{before, block, fenceStart + rest[:len(rest)-len(after)]})
		part = after
	}
}

// cutBlock finds the end of a code block. A fence in a comment does not stand
// at the start of a line.
func cutBlock(text string) (block, after string) {
	if strings.HasPrefix(text, fenceEnd) {
		return "", text[len(fenceEnd):]
	}
	block, after, _ = strings.Cut(text, "\n"+fenceEnd)
	return block + "\n", after
}

const clause = "package p\n"

type code struct {
	set    *token.FileSet
	file   *ast.File
	source string
	list   bool // The declarations have no package clause of their own.
}

// parsed shortens a block. A block that is not Go stays, and ok is false.
func parsed(block string, shorten func(code) string) (short string, ok bool) {
	set := token.NewFileSet()
	// A list of declarations has no package clause.
	source, added := block, false
	file, err := parser.ParseFile(set, "", source, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		source, added = clause+block, true
		if file, err = parser.ParseFile(set, "", source, parser.ParseComments|parser.SkipObjectResolution); err != nil {
			return block, false
		}
	}
	short = shorten(code{set, file, source, added})
	if added {
		short = strings.TrimPrefix(short, clause)
	}
	return strings.TrimLeft(short, "\n"), true
}

// shorterComments keeps the first sentence of the comments that document
// declarations, and all comments behind code. Others disappear.
func shorterComments(c code) string {
	file, source := c.file, c.source
	documents := map[*ast.CommentGroup]bool{file.Doc: true}
	for _, decl := range file.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			documents[decl.Doc] = true
		case *ast.GenDecl:
			documents[decl.Doc] = true
			for _, spec := range decl.Specs {
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					documents[spec.Doc] = true
				case *ast.ValueSpec:
					documents[spec.Doc] = true
				}
			}
		}
	}
	base := c.set.File(file.FileStart)
	var text strings.Builder
	last := 0
	for _, group := range file.Comments {
		start, end := base.Offset(group.Pos()), base.Offset(group.End())
		line := strings.LastIndexByte(source[:start], '\n') + 1
		indent := source[line:start]
		if strings.TrimSpace(indent) != "" {
			continue // behind code
		}
		text.WriteString(source[last:line])
		if sentence := firstSentence(group.Text()); documents[group] && sentence != "" {
			text.WriteString(indent + "// " + sentence + "\n")
		}
		if next := strings.IndexByte(source[end:], '\n'); next >= 0 && strings.TrimSpace(source[end:end+next]) == "" {
			end += next + 1
		}
		last = end
	}
	text.WriteString(source[last:])
	return withoutBlankRuns(text.String())
}

func firstSentence(text string) string {
	sentence := new(doc.Package).Synopsis(text)
	if len(sentence) <= maxSentence {
		return sentence
	}
	return strings.ToValidUTF8(sentence[:maxSentence], "") + "..."
}

// withoutBlankRuns removes the empty lines that comments leave behind. Those in
// a raw string belong to its value.
func withoutBlankRuns(text string) string {
	var lines []string
	raw := rawStringLines(text)
	number := 0
	for line := range strings.Lines(text) {
		number++
		blank := strings.TrimSpace(line) == "" && !raw[number]
		if blank && len(lines) != 0 && (strings.TrimSpace(lines[len(lines)-1]) == "" || strings.HasSuffix(lines[len(lines)-1], "{\n")) {
			continue
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "")
}

// rawStringLines returns the numbers of the lines that start in a raw string.
func rawStringLines(text string) map[int]bool {
	lines := make(map[int]bool)
	if !strings.Contains(text, "`") {
		return lines
	}
	set := token.NewFileSet()
	file := set.AddFile("", -1, len(text))
	var s scanner.Scanner
	s.Init(file, []byte(text), nil, 0)
	for {
		pos, tok, literal := s.Scan()
		if tok == token.EOF {
			return lines
		}
		if tok != token.STRING {
			continue
		}
		first := file.Line(pos)
		for i := range strings.Count(literal, "\n") {
			lines[first+i+1] = true
		}
	}
}

// outline keeps one line of each declaration.
func outline(c code) string {
	file, source := c.file, c.source
	base := c.set.File(file.FileStart)
	line := func(from, to token.Pos) string {
		text := strings.Join(strings.Fields(source[base.Offset(from):base.Offset(to)]), " ")
		if len(text) > maxSentence {
			text = strings.ToValidUTF8(text[:maxSentence], "") + "..."
		}
		return text + "\n"
	}
	var text strings.Builder
	for _, decl := range file.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			text.WriteString(line(decl.Pos(), decl.Type.End()))
		case *ast.GenDecl:
			if decl.Tok == token.IMPORT {
				continue
			}
			for _, spec := range decl.Specs {
				if value, ok := spec.(*ast.ValueSpec); ok {
					text.WriteString(decl.Tok.String() + " " + firstLine(source[base.Offset(value.Pos()):base.Offset(value.End())]) + "\n")
					continue
				}
				end := spec.End()
				kind := ""
				if named, ok := spec.(*ast.TypeSpec); ok {
					switch typed := named.Type.(type) {
					case *ast.StructType:
						end, kind = typed.Fields.Opening, "{ ... }"
					case *ast.InterfaceType:
						end, kind = typed.Methods.Opening, "{ ... }"
					}
				}
				text.WriteString(decl.Tok.String() + " " + strings.TrimSuffix(line(spec.Pos(), end), "\n") + kind + "\n")
			}
		}
	}
	return text.String()
}

// firstLine keeps a value as it is written, as far as it goes.
func firstLine(text string) string {
	line, _, more := strings.Cut(text, "\n")
	if len(line) > maxSentence {
		line, more = strings.ToValidUTF8(line[:maxSentence], ""), true
	}
	if more {
		line += " ..."
	}
	return line
}

// cut drops the code at the end if the answer is still too large, and returns
// the lines that introduce it.
func cut(parts []string) (short, left []string) {
	room := maximum
	for _, part := range parts {
		var text strings.Builder
		for _, p := range pieces(part) {
			before, block := p.before, p.block
			if p.raw == "" {
				text.WriteString(before)
				break
			}
			lines := strings.Split(strings.TrimRight(before, "\n"), "\n")
			name := strings.TrimSuffix(lines[len(lines)-1], ":")
			if len(block) > room {
				kept := strings.LastIndexByte(block[:room], '\n') + 1
				if kept == 0 {
					left = append(left, name)
					room = 0
					continue
				}
				left = append(left, "the rest of "+name)
				block = block[:kept]
			}
			text.WriteString(before + p.with(block))
			room = max(0, room-len(before)-len(block))
		}
		short = append(short, text.String())
	}
	return short, left
}
