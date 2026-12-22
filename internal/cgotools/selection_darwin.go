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

// Restrict reuse to the native Apple driver. A wrapper or a custom
// toolchain still runs every action with its original arguments.
var systemClang = regexp.MustCompile("^(/Applications/[^/]+[.]app/Contents/Developer/Toolchains/XcodeDefault[.]xctoolchain|/Library/Developer/CommandLineTools)/usr/bin/clang$")

// xcodeShim starts the clang of the selected developer directory. Go uses it
// unless CC names another compiler. Its choice depends on the environment, the
// xcode-select link and the installed SDKs. The probe runs the shim itself, so
// its report covers all of them.
const xcodeShim = "/usr/bin/clang"

const lookupOpenFlag = unix.O_RDONLY

func selectionTarget(compiler []string) string {
	if len(compiler) != 1 || compiler[0] != xcodeShim && !systemClang.MatchString(compiler[0]) {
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
	driverSelection
	physicalSDK string // sdk without links
}

// driverSelection is what the driver chose for one profile.
type driverSelection struct {
	tool, sdk string
	link      []string // the linker and its plugins
}

func newCompilerSearch(context.Context, *compilerSelection, compilerCall) *compilerSearch {
	return &compilerSearch{sources: make(map[compilerFile]*headerRequests), remaining: maxCompilerSources}
}

type clangProfile struct {
	env  []string
	sdk  string // empty if the driver selects the SDK
	arch string
}

// Drop per-invocation bookkeeping from the driver probe, but never
// approximate an include path, config override or alternate tool.
func clangEnvironment(entries []string) ([]string, bool) {
	var env []string
	for _, entry := range entries {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "DYLD_") || strings.HasPrefix(key, "CCC_") || strings.HasPrefix(key, "CLANG_") || strings.HasPrefix(key, "xcrun_") {
			return nil, false
		}
		switch key {
		case "COMPILER_PATH", "GCC_EXEC_PREFIX", "LIBRARY_PATH", "CPATH", "C_INCLUDE_PATH", "CPLUS_INCLUDE_PATH", "OBJC_INCLUDE_PATH", "OBJCPLUS_INCLUDE_PATH", "DEPENDENCIES_OUTPUT", "SUNPRO_DEPENDENCIES", "RC_DEBUG_OPTIONS", "RC_XBS", "QA_OVERRIDE_GCC3_OPTIONS":
			return nil, false
		case "PATH", "HOME", "TMPDIR", "MACOSX_DEPLOYMENT_TARGET", "SDKROOT", "DEVELOPER_DIR", "TOOLCHAINS", "XCODE_DEVELOPER_USR_PATH", "XDG_CONFIG_HOME":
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
	return common, true
}

func (g *compilerSearch) selectCall(ctx context.Context, s *compilerSelection, c compilerCall) bool {
	if c.Link {
		return g.selectLink(ctx, s, c)
	}
	if c.Fortran != nil || c.Preprocessed == nil || c.Preprocessed.Status != 0 || !filepath.IsAbs(c.Dir) || c.source() == "-" {
		return false
	}
	plainC := c.Assembly == nil && c.clangC([]string{s.driver})
	if !plainC && !c.plainAppleAssembly(s.work) {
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
	if !g.accept(ctx, s, p) {
		return false
	}
	if c.DriverTools[0].Path != g.tool || c.DriverTools[0].Physical != g.tool {
		return false
	}
	return g.headerLookups(ctx, s, c, dirs)
}

// plainAppleAssembly accepts an assembled file whose preprocessed text could
// not read any other file. The object then depends only on the tool and on
// the files that the preprocessor reported.
func (c compilerCall) plainAppleAssembly(workDir string) bool {
	return c.Assembly != nil && c.Assembly.Status == 0 && c.Assembly.NoAssemblyInputs &&
		assemblyOutput(c.Args, workDir) >= 0 && filepath.Ext(c.source()) == ".S" &&
		len(c.DriverTools) == 1 && plainClangOptions(c.Args)
}

// accept starts the search with the first profile. Later actions must use
// the same one.
func (g *compilerSearch) accept(ctx context.Context, s *compilerSelection, p clangProfile) bool {
	if g.profile == nil {
		s.invalid = !g.start(ctx, s, p)
		return !s.invalid
	}
	return p.arch == g.profile.arch && p.sdk == g.profile.sdk && slices.Equal(p.env, g.profile.env)
}

// selectLink covers a link of Go's own objects. The record names every
// library that the linker opened or missed, and their checks are part of the
// proof. The driver adds only what plan reports for the same profile, unless
// an option selects another linker or runtime.
func (g *compilerSearch) selectLink(ctx context.Context, s *compilerSelection, c compilerCall) bool {
	output := cgoLinkOutput(c.Args, s.work)
	if output < 0 || !c.DriverPlan || !filepath.IsAbs(c.Dir) {
		return false
	}
	env, ok := clangEnvironment(c.Environment)
	if !ok {
		return false
	}
	p := clangProfile{env: env}
	common, ok := p.options(slices.Concat(c.Args[:output-1], c.Args[output+1:]))
	if !ok {
		return false
	}
	for i := 0; i < len(common); i++ {
		arg := common[i]
		switch {
		case arg == "-I" || arg == "-L" || arg == "-framework":
			i++
		case safeCFlag(arg), simpleDefine.MatchString(arg), strings.HasPrefix(arg, "-I"), strings.HasPrefix(arg, "-L"), strings.HasPrefix(arg, "-l"):
		default:
			relative, err := filepath.Rel(s.work, arg)
			if _, owned := goWorkPath(relative); err != nil || !owned || filepath.Ext(arg) != ".o" {
				return false
			}
		}
	}
	if !g.accept(ctx, s, p) || len(c.DriverTools) != len(g.link) {
		return false
	}
	for i, tool := range c.DriverTools {
		if tool.Path != g.link[i] {
			return false
		}
	}
	return true
}

func (p clangProfile) run(ctx context.Context, driver string, args ...string) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	if p.sdk != "" {
		args = append(args, "-isysroot", p.sdk)
	}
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
	text := out.buffer.String()
	return text, strings.HasPrefix(text, "Apple clang version ") && !strings.Contains(text, "Configuration file:")
}

// plan asks the driver how it would compile and link one file. It starts
// neither the compiler nor the linker. The report names the compiler, the
// linker, the SDK, every search directory and the runtime library. Repeat it
// on every use, so a new default, configuration file or Xcode selection
// cannot silently add inputs.
func (p clangProfile) plan(ctx context.Context, driver string) (string, driverSelection, bool) {
	text, ok := p.run(ctx, driver, "-###", "-o", "/goplsd-plan")
	if !ok {
		return "", driverSelection{}, false
	}
	var d driverSelection
	object := ""
	for line := range strings.SplitSeq(text, "\n") {
		if !strings.HasPrefix(line, " \"") {
			continue
		}
		words, err := driverWords(line)
		if err != nil {
			return "", driverSelection{}, false
		}
		if len(words) > 1 && words[1] == "-cc1" {
			if d.tool != "" || !d.readFrontend(words) {
				return "", driverSelection{}, false
			}
			object = wordAfter(words, "-o")
			continue
		}
		plugins, err := linkDriverPlugins("/", strings.TrimSpace(line))
		if err != nil || d.link != nil || !strings.HasSuffix(words[0], "/ld") || !slices.Contains(words, object) {
			return "", driverSelection{}, false
		}
		d.link = slices.Sorted(slices.Values(append(plugins, words[0])))
	}
	if d.tool == "" || d.link == nil || !filepath.IsAbs(object) {
		return "", driverSelection{}, false
	}
	// The object that connects the two steps has a random name.
	return strings.ReplaceAll(text, object, "<object>"), d, true
}

func (d *driverSelection) readFrontend(words []string) bool {
	d.tool, d.sdk = words[0], wordAfter(words, "-isysroot")
	return systemClang.MatchString(d.tool) && filepath.IsAbs(d.sdk) && filepath.Clean(d.sdk) == d.sdk
}

func wordAfter(words []string, option string) string {
	if i := slices.Index(words, option); i >= 0 && i+1 < len(words) {
		return words[i+1]
	}
	return ""
}

func (g *compilerSearch) start(ctx context.Context, s *compilerSelection, p clangProfile) bool {
	plan, selected, ok := p.plan(ctx, s.driver)
	if !ok || s.driver != xcodeShim && selected.tool != s.driver || p.sdk != "" && selected.sdk != p.sdk {
		return false
	}
	g.driverSelection = selected
	var err error
	if g.physicalSDK, err = filepath.EvalSymlinks(g.sdk); err != nil {
		return false
	}
	settings, err := observeCompilerFile(ctx, filepath.Join(g.sdk, "SDKSettings.json"))
	if err != nil || settings.Physical == "" {
		return false
	}
	s.files[settings] = struct{}{}
	// Apple Clang reports both built-in and ignored directories to -v.
	text, ok := p.run(ctx, s.driver, "-v", "-E")
	if !ok {
		return false
	}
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
	if !finished || !slices.Contains(g.includes, filepath.Join(g.sdk, "usr", "include")) {
		return false
	}
	g.digest = sha256.Sum256([]byte(plan))
	g.profile = &p
	return true
}

func driverWords(line string) ([]string, error) {
	var words []string
	for rest := strings.TrimSpace(line); rest != ""; {
		word, next, err := driverWord(rest)
		if err != nil {
			return nil, err
		}
		words, rest = append(words, word), next
	}
	return words, nil
}

func (g *compilerSearch) current(ctx context.Context, driver string) bool {
	if g.profile == nil {
		return false
	}
	plan, _, ok := g.profile.plan(ctx, driver)
	return ok && sha256.Sum256([]byte(plan)) == g.digest
}

// headerParent returns the directory in which a quoted include of the file
// looks first. It is empty for an SDK header that is a relative link, e.g.
// pthread.h -> pthread/pthread.h. compilerFile.current rechecks both the
// binding and the target. Neither name may enter a framework.
func (g *compilerSearch) headerParent(f compilerFile) (string, bool) {
	parent := filepath.Dir(f.Path)
	if f.Path == f.Physical {
		return parent, true
	}
	if g.profile == nil {
		return "", false
	}
	path, inSDK := strings.CutPrefix(f.Path, g.sdk+"/")
	physical, physicalInSDK := strings.CutPrefix(f.Physical, g.physicalSDK+"/")
	if !inSDK || !physicalInSDK || filepath.Clean(f.Path) != f.Path || strings.Contains(path+physical, ".framework/") {
		return "", false
	}
	// MacOSX.sdk is itself a link to the SDK of one version.
	if path == physical {
		return parent, true
	}
	return "", strings.HasPrefix(path, "usr/include/") && strings.HasPrefix(physical, "usr/include/")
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
