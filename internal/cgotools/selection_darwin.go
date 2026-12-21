package cgotools

import (
	"context"
	"crypto/sha256"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// Restrict reuse to a direct native Apple driver. A shim, wrapper or
// custom toolchain still runs every action with its original arguments.
var systemClang = regexp.MustCompile("^(/Applications/[^/]+[.]app/Contents/Developer/Toolchains/XcodeDefault[.]xctoolchain|/Library/Developer/CommandLineTools)/usr/bin/clang$")

const lookupOpenFlag = unix.O_RDONLY

func selectionTarget(compiler []string) string {
	if len(compiler) != 1 || !systemClang.MatchString(compiler[0]) {
		return ""
	}
	return "apple-clang"
}

// One SDK and one native driver search per journal. The first verification
// runs all the original commands. Only later requests can use this proof.
type compilerSearch struct {
	sources              map[compilerFile]*headerRequests
	remaining            int64
	includes, frameworks []string
	profile              *clangProfile
	digest               [32]byte
}

func newCompilerSearch(context.Context, *compilerSelection, compilerCall) *compilerSearch {
	return &compilerSearch{sources: make(map[compilerFile]*headerRequests), remaining: maxCompilerSources}
}

type clangProfile struct {
	env       []string
	sdk, arch string
}

// Drop per-invocation bookkeeping from the driver probe, but never
// approximate an include path, config override or alternate tool.
func clangEnvironment(entries []string) ([]string, bool) {
	var env []string
	for _, entry := range entries {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "DYLD_") || strings.HasPrefix(key, "CCC_") || strings.HasPrefix(key, "CLANG_") {
			return nil, false
		}
		switch key {
		case "COMPILER_PATH", "GCC_EXEC_PREFIX", "LIBRARY_PATH", "CPATH", "C_INCLUDE_PATH", "CPLUS_INCLUDE_PATH", "OBJC_INCLUDE_PATH", "OBJCPLUS_INCLUDE_PATH", "DEPENDENCIES_OUTPUT", "SUNPRO_DEPENDENCIES", "RC_DEBUG_OPTIONS", "RC_XBS", "QA_OVERRIDE_GCC3_OPTIONS":
			return nil, false
		case "PATH", "HOME", "TMPDIR", "MACOSX_DEPLOYMENT_TARGET", "SDKROOT", "DEVELOPER_DIR", "XDG_CONFIG_HOME":
			env = append(env, entry)
		}
	}
	return append(env, "LC_ALL=C"), true
}

func safeCFlag(arg string) bool {
	switch arg {
	case "-Qunused-arguments", "-Wall", "-Wdeclaration-after-statement", "-Werror", "-Wno-error",
		"-Wno-unknown-warning-option", "-Wno-unneeded-internal-declaration", "-Wno-unused-function",
		"-fPIC", "-fdiagnostics-color=never", "-ferror-limit=0", "-fmessage-length=0", "-fno-builtin",
		"-fno-builtin-memcpy", "-fno-builtin-memset", "-fno-caret-diagnostics", "-fno-common",
		"-fno-lto", "-fno-stack-protector", "-g", "-gdwarf-2", "-gno-record-gcc-switches", "-pthread",
		"-std=gnu90", "-w", "-O0", "-O1", "-O2", "-O3":
		return true
	}
	return strings.HasPrefix(arg, "-ffile-prefix-map=") ||
		strings.HasPrefix(arg, "-fdebug-prefix-map=") || strings.HasPrefix(arg, "-frandom-seed=")
}

func (p *clangProfile) options(flags []string) ([]string, bool) {
	var common []string
	for i := 0; i < len(flags); i++ {
		f := flags[i]
		switch f {
		case "-arch", "-isysroot", "-I":
			i++
			if i >= len(flags) || strings.HasPrefix(flags[i], "@") {
				return nil, false
			}
			value := flags[i]
			switch f {
			case "-arch":
				if p.arch != "" || (value != "arm64" && value != "x86_64") {
					return nil, false
				}
				p.arch = value
			case "-isysroot":
				if p.sdk != "" || !filepath.IsAbs(value) || filepath.Clean(value) != value {
					return nil, false
				}
				p.sdk = value
			default:
				common = append(common, f, value)
			}
		default:
			common = append(common, f)
		}
	}
	return common, p.sdk != ""
}

func (g *compilerSearch) selectCall(ctx context.Context, s *compilerSelection, c compilerCall) bool {
	if c.Link || c.Assembly != nil || c.Fortran != nil || c.Preprocessed == nil || c.Preprocessed.Status != 0 ||
		!c.clangC([]string{s.driver}) || c.DriverTools[0].Physical != s.driver || c.DriverTools[0].Path != s.driver ||
		!filepath.IsAbs(c.Dir) || c.source() == "-" {
		return false
	}
	// restoreCompilerPreamble reserves the extensionless name too.
	// Another owner of that name must go through its content check.
	if !c.namedSource(s.work) && !s.missingPath(strings.TrimSuffix(c.source(), ".c")) {
		return false
	}
	flags, ok := dependencyFlags(c.Args, s.work)
	if !ok {
		return false
	}
	env, ok := clangEnvironment(c.Environment)
	if !ok {
		return false
	}
	p := clangProfile{env: env}
	common, ok := p.options(flags)
	if !ok {
		return false
	}
	// An unsupported flag must not choose the SDK and architecture for later actions.
	dirs, ok := s.includeRoots(c, common)
	if !ok {
		return false
	}
	if g.profile == nil {
		if !g.start(ctx, s, p) {
			s.invalid = true
			return false
		}
	} else if p.arch != g.profile.arch || p.sdk != g.profile.sdk || !slices.Equal(p.env, g.profile.env) {
		return false
	}
	return g.headerLookups(ctx, s, c, dirs)
}

// Apple Clang reports both built-in and ignored directories to -v.
// Probe the fixed C profile again on a hit, so a change in the tool's
// defaults or an implicit configuration file cannot silently add inputs.
func (p clangProfile) probe(ctx context.Context, driver string) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	args := []string{"-v", "-E", "-isysroot", p.sdk}
	if p.arch != "" {
		args = append(args, "-arch", p.arch)
	}
	args = append(args, "-xc", "-")
	c := compilerCall{Dir: "/", Environment: p.env}
	out := &limitedOutput{cancel: cancel, limit: maxDependencies}
	cmd := c.command(ctx, []string{driver}, args)
	cmd.Stdout, cmd.Stderr = io.Discard, out
	if cmd.Run() != nil || ctx.Err() != nil {
		return "", false
	}
	return out.buffer.String(), true
}

func (g *compilerSearch) start(ctx context.Context, s *compilerSelection, p clangProfile) bool {
	text, ok := p.probe(ctx, s.driver)
	if !ok || !strings.HasPrefix(text, "Apple clang version ") || strings.Contains(text, "Configuration file:") {
		return false
	}
	settings, err := observeCompilerFile(ctx, filepath.Join(p.sdk, "SDKSettings.json"))
	if err != nil || settings.Physical == "" {
		return false
	}
	s.files[settings] = struct{}{}
	var active, finished bool
	for line := range strings.SplitSeq(text, "\n") {
		switch {
		case line == "#include <...> search starts here:":
			active = true
		case line == "End of search list." && active:
			active, finished = false, true
		case strings.HasPrefix(line, "ignoring nonexistent directory "):
			dir, _, err := driverWord(strings.TrimPrefix(line, "ignoring nonexistent directory "))
			if err != nil || !s.absent(dir) {
				return false
			}
		case active:
			path, framework := strings.CutSuffix(strings.TrimSpace(line), " (framework directory)")
			st, ok := s.lookup(path)
			if !ok || st.mode&unix.S_IFMT != unix.S_IFDIR {
				return false
			}
			if framework {
				g.frameworks = append(g.frameworks, path)
			} else {
				g.includes = append(g.includes, path)
			}
		}
	}
	if !finished || !slices.Contains(g.includes, filepath.Join(p.sdk, "usr", "include")) {
		return false
	}
	g.digest = sha256.Sum256([]byte(text))
	g.profile = &p
	return true
}

func (g *compilerSearch) current(ctx context.Context, driver string) bool {
	if g.profile == nil {
		return false
	}
	text, ok := g.profile.probe(ctx, driver)
	return ok && sha256.Sum256([]byte(text)) == g.digest
}

// The SDK exposes some headers through relative links, e.g.
// pthread.h -> pthread/pthread.h. compilerFile.current rechecks both
// the binding and the target. Neither name may enter a framework.
func (g *compilerSearch) sdkHeaderAlias(f compilerFile) bool {
	if g.profile == nil {
		return false
	}
	base := filepath.Join(g.profile.sdk, "usr", "include") + "/"
	for _, path := range []string{f.Path, f.Physical} {
		if !strings.HasPrefix(path, base) || filepath.Clean(path) != path || strings.Contains(path, ".framework/") {
			return false
		}
	}
	return true
}

// A framework search can also reach private or nested frameworks. Only
// certify ordinary includes when no framework of that name exists.
func (g *compilerSearch) frameworkLookup(s *compilerSelection, name string) bool {
	first, _, ok := strings.Cut(name, "/")
	if !ok || first == "" {
		return true
	}
	for _, base := range g.frameworks {
		if !s.absent(base + "/" + first + ".framework") {
			return false
		}
	}
	return true
}
