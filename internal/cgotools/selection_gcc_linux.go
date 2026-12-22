package cgotools

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// compilerSearch describes a native Linux C driver using its default search
// rules. New options, languages or environment overrides require replay.
type compilerSearch struct {
	path      string
	includes  []string
	sources   map[compilerFile]*headerRequests
	remaining int64
}

const lookupOpenFlag = unix.O_PATH

func selectionTarget(compiler []string) string { return gccTarget(compiler) }

// Linux pins each path printed by the driver in the shared lookup set.
func (*compilerSearch) current(context.Context, string) bool { return true }

func searchEnvironment(env []string) (string, bool) {
	var path string
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		// Even an empty search variable can change the lookup. For
		// instance, LIBRARY_PATH="" enables paths relative to the cwd.
		switch key {
		case "PATH":
			path = value
		case "COMPILER_PATH", "GCC_EXEC_PREFIX", "LIBRARY_PATH", "LD_LIBRARY_PATH", "LD_PRELOAD", "LD_AUDIT",
			"CPATH", "C_INCLUDE_PATH", "CPLUS_INCLUDE_PATH", "OBJC_INCLUDE_PATH", "GCC_COMPARE_DEBUG",
			"DEPENDENCIES_OUTPUT", "SUNPRO_DEPENDENCIES", "GCC_EXTRA_DIAGNOSTIC_OUTPUT", "GCC_COLORS",
			"GCC_SPECS", "COLLECT_GCC", "COLLECT_GCC_OPTIONS", "LDEMULATION", "GNUTARGET", "GCC_ROOT":
			return "", false
		}
	}
	return path, path != ""
}

func (c compilerCall) gccInfo(ctx context.Context, driver string, verbose bool) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	args := []string{"-print-search-dirs"}
	if verbose {
		args = []string{"-v", "-E", "-xc", "-"}
	}
	cmd := c.command(ctx, []string{driver}, args)
	// Search directories here are absolute. The original command may
	// have run in a private directory which Go has already removed.
	cmd.Dir = "/"
	cmd.Env = append(cmd.Environ(), "LC_ALL=C")
	out := &limitedOutput{cancel: cancel, limit: maxDependencies}
	cmd.Stdin = bytes.NewReader(nil)
	cmd.Stdout, cmd.Stderr = out, io.Discard
	if verbose {
		cmd.Stdout, cmd.Stderr = io.Discard, out
	}
	if err := cmd.Run(); err != nil || ctx.Err() != nil {
		return "", false
	}
	return out.buffer.String(), true
}

func newCompilerSearch(ctx context.Context, s *compilerSelection, c compilerCall) *compilerSearch {
	path, ok := searchEnvironment(c.Environment)
	if !ok {
		return nil
	}
	search := &compilerSearch{path: path, sources: make(map[compilerFile]*headerRequests), remaining: maxCompilerSources}
	dirs, ok := c.gccInfo(ctx, s.driver, false)
	if !ok || !s.pinGCCPrograms(path, dirs) {
		return nil
	}
	trace, ok := c.gccInfo(ctx, s.driver, true)
	if !ok {
		return nil
	}
	search.includes, ok = s.pinGCCIncludes(trace)
	if !ok {
		return nil
	}
	return search
}

// The driver may find helpers through its installation prefixes or PATH.
// Compare all candidate names, including non-executable or missing names.
func (s *compilerSelection) pinGCCPrograms(path, dirs string) bool {
	var programs, libraries string
	for line := range strings.SplitSeq(dirs, "\n") {
		if paths, ok := strings.CutPrefix(line, "programs: ="); ok {
			programs = paths
		}
		if paths, ok := strings.CutPrefix(line, "libraries: ="); ok {
			libraries = paths
		}
	}
	if programs == "" || libraries == "" {
		return false
	}
	for _, dir := range filepath.SplitList(programs + ":" + path + ":" + libraries) {
		if !filepath.IsAbs(dir) {
			return false
		}
		for _, name := range []string{"cc1", "as", "collect2", "ld", "ld.bfd", "lto-wrapper", "liblto_plugin.so",
			s.target + "-as", s.target + "-ld", "real-ld", "collect-ld", "specs"} {
			st, ok := s.lookup(dir + "/" + name)
			if !ok || name == "specs" && st.inode != 0 {
				return false
			}
		}
	}
	return true
}

// GCC prints skipped standard directories as well as the active list.
// A previously nonexistent include-fixed or multiarch directory can
// precede an unchanged winner.
func (s *compilerSelection) pinGCCIncludes(trace string) ([]string, bool) {
	var dirs []string
	var active, complete, builtin bool
	for line := range strings.SplitSeq(trace, "\n") {
		switch {
		case line == "Using built-in specs.":
			builtin = true
		case line == "#include <...> search starts here:":
			active = true
		case line == "End of search list." && active:
			complete = true
			active = false
		case strings.HasPrefix(line, "ignoring nonexistent directory "):
			dir, _, err := driverWord(strings.TrimPrefix(line, "ignoring nonexistent directory "))
			if err != nil || !s.absent(dir) {
				return nil, false
			}
		case strings.HasPrefix(line, "ignoring duplicate directory "):
			dir, _, err := driverWord(strings.TrimPrefix(line, "ignoring duplicate directory "))
			if err != nil {
				return nil, false
			}
			dirs = append(dirs, dir)
		case active:
			dirs = append(dirs, strings.TrimSpace(line))
		}
	}
	if !complete || !builtin || !slices.Contains(dirs, "/usr/include") {
		return nil, false
	}
	for _, dir := range dirs {
		st, ok := s.lookup(dir)
		if !ok || st.mode&unix.S_IFMT != unix.S_IFDIR {
			return nil, false
		}
	}
	return dirs, true
}

func (*compilerSearch) frameworkLookup(*compilerSelection, string) bool { return true }

func (*compilerSearch) headerParent(f compilerFile) (string, bool) {
	return filepath.Dir(f.Path), f.Path == f.Physical
}
