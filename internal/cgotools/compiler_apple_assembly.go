package cgotools

import (
	"bytes"
	"path/filepath"
	"regexp"
	"runtime"
)

// appleAssembly reports whether Apple Clang assembles c with its integrated
// assembler after preprocessing the source.
func (c compilerCall) appleAssembly(compiler []string) bool {
	return runtime.GOOS == "darwin" && len(compiler) == 1 && filepath.Ext(c.source()) == ".S" &&
		c.DriverPlan && len(c.DriverTools) == 1 && filepath.Base(c.DriverTools[0].Physical) == "clang" && plainClangOptions(c.Args)
}

const maxDirectiveText = 1 << 20

var (
	lineMarker = regexp.MustCompile(`(?m)^# [0-9]+ "[^\n]*$`)
	// .include and .incbin read files. .macro and .irp can spell them with
	// parameters, which start with a backslash.
	readingDirective = regexp.MustCompile(`(?i)\\|include|incbin|macro|irp|secure_log`)
)

// directiveProbe looks for assembler directives that can read a file. The
// preprocessor has already removed the comments. A string with an escape, for
// example, is refused too. The caller then compares the object on every use.
type directiveProbe struct {
	text bytes.Buffer
}

func (p *directiveProbe) Write(data []byte) (int, error) {
	if p.text.Len() <= maxDirectiveText {
		p.text.Write(data)
	}
	return len(data), nil
}

func (p *directiveProbe) needsObject() bool {
	return p.text.Len() > maxDirectiveText || readingDirective.Match(lineMarker.ReplaceAll(p.text.Bytes(), nil))
}
