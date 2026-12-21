package cgotools

import (
	"bytes"
	"path/filepath"
	"regexp"
	"strings"
)

// Use the narrower test only for C actions with a single observed
// Clang frontend. Separate assemblers, plugins and other languages
// retain the original object comparison.
func (c compilerCall) clangC(compiler []string) bool {
	if !c.DriverPlan || len(c.DriverTools) != 1 || filepath.Base(c.DriverTools[0].Physical) != "clang" ||
		len(c.Args) == 0 || (c.source() != "-" && filepath.Ext(c.source()) != ".c") {
		return false
	}
	// command prepends options from CC to the individual action flags.
	return len(compiler) != 0 && plainClangOptions(compiler[1:]) && plainClangOptions(c.Args)
}

func plainClangOptions(args []string) bool {
	for _, arg := range args {
		if strings.HasPrefix(arg, "-Wa,") || strings.HasPrefix(arg, "-Xassembler") ||
			strings.HasPrefix(arg, "-Xclang") || strings.HasPrefix(arg, "-fplugin") ||
			strings.HasPrefix(arg, "-fpass-plugin") || strings.HasPrefix(arg, "-mllvm") ||
			strings.HasPrefix(arg, "--config") || strings.HasPrefix(arg, "@") ||
			(strings.HasPrefix(arg, "-x") && arg != "-xc") {
			return false
		}
	}
	return true
}

// A C declaration like Apple's __asm("_" "open" "$UNIX2003") only
// supplies a symbol name. An empty inline assembly template, as used
// for a compiler barrier, cannot select an assembler input file either.
// Require the entire template, including adjacent literal strings.
// Escapes, directives, line breaks and unrecognized forms keep the
// complete object comparison.
var plainAsm = regexp.MustCompile(`^(__)?[ \t]*(\([ \t]*("[a-zA-Z0-9_$]+"[ \t]*)+\)|((__)?volatile(__)?[ \t]*)?\([ \t]*""[ \t]*[:)])`)

const maxAsmSuffix = 256

// Some C diagnostics mention asm in plain text. Recognize only an
// unescaped string of words in an argument or initializer. The matching
// quote and delimiter have to fit in the existing lookahead. Neither a
// template's opening parenthesis nor an assembler directive can occur
// inside this spelling. Continue looking for markers after the message.
var messageEnd = regexp.MustCompile(`^[a-zA-Z0-9_ \t]*"[ \t]*[,);]`)

type messagePrefix uint8

const (
	outsideMessage messagePrefix = iota
	beforeMessage
	insideMessage
)

// Keep only the state of the bytes dropped between writes.
func (m *messagePrefix) consume(data []byte) {
	for _, b := range data {
		switch {
		case b == '(' || b == ',' || b == '=':
			*m = beforeMessage
		case b == ' ' || b == '\t':
			continue
		case *m == beforeMessage && b == '"':
			*m = insideMessage
		case *m == insideMessage && (b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_'):
			continue
		default:
			*m = outsideMessage
		}
	}
}

// The preprocessor writes arbitrary chunks. Keep a possible partial
// "asm" or an unfinished suffix until the next chunk or EOF.
type clangAssemblyProbe struct {
	possible bool
	pending  []byte
	prefix   messagePrefix
}

func (p *clangAssemblyProbe) Write(data []byte) (int, error) {
	if !p.possible {
		p.pending = append(p.pending, data...)
		p.scan(p.pending, false)
	}
	return len(data), nil
}

func (p *clangAssemblyProbe) needsObject() bool {
	if !p.possible {
		p.scan(p.pending, true)
	}
	return p.possible
}

func (p *clangAssemblyProbe) scan(buf []byte, final bool) {
	const marker = "asm"
	for {
		i := bytes.Index(buf, []byte(marker))
		if i < 0 {
			next := max(0, len(buf)-len(marker)+1)
			p.prefix.consume(buf[:next])
			p.pending = append(p.pending[:0], buf[next:]...)
			return
		}
		p.prefix.consume(buf[:i])
		rest := buf[i+len(marker):]
		if !final && len(rest) < maxAsmSuffix {
			p.pending = append(p.pending[:0], buf[i:]...)
			return
		}
		suffix := rest[:min(len(rest), maxAsmSuffix)]
		message := p.prefix == insideMessage && messageEnd.Match(suffix)
		if !message && !plainAsm.Match(suffix) {
			p.pending = nil
			p.possible = true
			return
		}
		p.prefix.consume(buf[i : i+len(marker)])
		buf = rest
	}
}
