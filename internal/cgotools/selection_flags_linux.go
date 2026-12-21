package cgotools

import (
	"context"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var (
	simpleLib = regexp.MustCompile("^-l[A-Za-z0-9_+.-]+$")
)

func (g *compilerSearch) selectCall(ctx context.Context, s *compilerSelection, c compilerCall) bool {
	path, ok := searchEnvironment(c.Environment)
	if !ok || path != g.path || !c.DriverPlan || len(c.DriverTools) == 0 || len(c.Args) == 0 ||
		!filepath.IsAbs(c.Dir) || c.Fortran != nil {
		return false
	}
	if c.Link {
		out := cgoLinkOutput(c.Args, s.work)
		if out < 0 || len(c.Dependencies) == 0 {
			return false
		}
		// The link proof already binds the opened inputs and every
		// earlier library candidate. Only the driver plan is replayed.
		for i := out + 1; i < len(c.Args); i++ {
			arg := c.Args[i]
			if simpleLib.MatchString(arg) || strings.HasPrefix(arg, "-L/") || safeCFlag(arg) {
				continue
			}
			if !strings.HasSuffix(arg, ".o") || !s.retired(arg) {
				return false
			}
		}
		_, ok = g.includeRoots(s, c, c.Args[:out-1])
		return ok
	}
	if c.Preprocessed == nil {
		// During recording the compiler has yet to run. The same
		// search is usable later only with an object record and a
		// complete assembler input report from that action.
		if (!s.recording && (c.Assembly == nil || c.Search == ([32]byte{}))) ||
			!c.dependencyProbe(compilerConfig{Command: []string{s.driver}, WorkDir: s.work}) ||
			!c.systemAssembler([]string{s.driver}, s.work) {
			return false
		}
	}
	if (c.Preprocessed != nil && c.Preprocessed.Status != 0) ||
		(c.Assembly != nil && !c.Assembly.NoAssemblyInputs) {
		return false
	}
	if !slices.Contains([]string{".c", ".S"}, filepath.Ext(c.source())) {
		return false
	}
	flags, ok := dependencyFlags(c.Args, s.work)
	if !ok {
		return false
	}
	dirs, ok := g.includeRoots(s, c, flags)
	if !ok {
		return false
	}
	return g.headerLookups(ctx, s, c, dirs)
}

func safeCFlag(arg string) bool {
	switch arg {
	case "-w", "-g", "-gno-record-gcc-switches", "-gdwarf-2", "-pthread", "-fPIC", "-fpic",
		"-Werror", "-Wno-error", "-Wall", "-Wdeclaration-after-statement", "-Wl,--no-gc-sections",
		"-fmessage-length=0", "-fno-stack-protector", "-fno-lto", "-fdiagnostics-color=never",
		"-fno-builtin-memcpy", "-fno-builtin-memset", "-std=gnu90", "-mno-avx", "-O0", "-O1", "-O2", "-O3", "-m64":
		return true
	}
	return strings.HasPrefix(arg, "-ffile-prefix-map=") || strings.HasPrefix(arg, "-frandom-seed=")
}
