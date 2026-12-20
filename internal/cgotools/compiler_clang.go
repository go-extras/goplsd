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

// The preprocessor writes arbitrary chunks. Keep a possible partial
// "asm" or an unfinished suffix until the next chunk or EOF.
type clangAssemblyProbe struct {
	possible bool
	pending  []byte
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
			p.pending = append(p.pending[:0], buf[max(0, len(buf)-2):]...)
			return
		}
		rest := buf[i+len(marker):]
		if !final && len(rest) < maxAsmSuffix {
			p.pending = append(p.pending[:0], buf[i:]...)
			return
		}
		if !plainAsm.Match(rest[:min(len(rest), maxAsmSuffix)]) {
			p.pending = nil
			p.possible = true
			return
		}
		buf = rest
	}
}
