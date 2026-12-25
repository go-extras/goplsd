package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/cgocompiler"
	"github.com/go-extras/goplsd/internal/cgotools"
	"github.com/go-extras/goplsd/internal/golaunch"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
)

// The Go build cache can reuse generated files after an external C input
// changes. Give every cgo-enabled analysis its own build cache so it can
// observe compiler invocations even if only a dependency imports "C".

// cgoInputs records what an engine session's cgo results depend on beyond
// the files that the core watches.
type cgoInputs struct {
	search            []string
	launchers         []cgoLauncher
	files             []cgoFile
	cache             string
	compilers         []cgoCompiler
	compilerProof     chan struct{}
	pkgConfigLauncher string
	pkgConfigJournal  string
	recordsLinks      bool
}

type cgoCompiler struct {
	variable string
	command  []string
	journal  string
	verifier cgotools.CompilerVerifier
}

type cgoLauncher struct {
	program string
	cgoFile
}

func goEnv(ctx context.Context, spec manager.Spec, args ...string) ([]byte, error) {
	// #nosec G204 -- the profile selects an absolute Go executable and the caller supplies fixed names.
	command := exec.CommandContext(ctx, spec.GoExecutable, append([]string{"env"}, args...)...)
	command.Dir = spec.Root
	command.Env = spec.Environment
	output, err := golaunch.Output(ctx, command)
	if err != nil {
		return nil, fmt.Errorf("reading the cgo environment: %w", err)
	}
	return output, nil
}

// observeCgo returns nil when cgo is disabled and creates an observed
// private build cache when enabled.
func observeCgo(ctx context.Context, spec manager.Spec, runtimeDir string) (*cgoInputs, error) {
	// Asking for C flags makes go env probe the host compiler even for
	// pure-Go builds. Confirm the resolved setting with the selected SDK
	// before requesting any of those flags. A launcher may override it.
	if slices.Contains(spec.Environment, "CGO_ENABLED=0") {
		value, err := goEnv(ctx, spec, "CGO_ENABLED")
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(string(value)) == "0" {
			return nil, nil
		}
	}
	output, err := goEnv(ctx, spec, "-json", "CGO_ENABLED", "GOOS", "GOTOOLDIR", "CC", "CXX", "FC", "PKG_CONFIG",
		"CGO_CPPFLAGS", "CGO_CFLAGS", "CGO_CXXFLAGS", "CGO_FFLAGS", "CGO_LDFLAGS")
	if err != nil {
		return nil, err
	}
	var environment struct {
		CGOEnabled string `json:"CGO_ENABLED"`
		Target     string `json:"GOOS"`
		ToolDir    string `json:"GOTOOLDIR"`
		CC         string `json:"CC"`
		CXX        string `json:"CXX"`
		FC         string `json:"FC"`
		PkgConfig  string `json:"PKG_CONFIG"`
		CPPFlags   string `json:"CGO_CPPFLAGS"`
		CFlags     string `json:"CGO_CFLAGS"`
		CXXFlags   string `json:"CGO_CXXFLAGS"`
		FFlags     string `json:"CGO_FFLAGS"`
		LDFlags    string `json:"CGO_LDFLAGS"`
	}
	if err := json.Unmarshal(output, &environment); err != nil {
		return nil, fmt.Errorf("reading the cgo environment: %w", err)
	}
	if environment.CGOEnabled != "1" {
		return nil, nil
	}
	named, err := cgoFlagFiles(environment.LDFlags,
		environment.CPPFlags, environment.CFlags, environment.CXXFlags, environment.FFlags)
	if err != nil {
		return nil, fmt.Errorf("reading cgo flags: %w", err)
	}
	// The profile fixes the Go command, but its SDK tools can be updated
	// independently. Use the command's host tools even for a different target.
	if !filepath.IsAbs(environment.ToolDir) {
		return nil, fmt.Errorf("invalid Go tool directory for cgo")
	}
	named = append(named, spec.GoExecutable)
	for _, tool := range []string{"cgo", "compile", "asm", "link"} {
		if runtime.GOOS == "windows" {
			tool += ".exe"
		}
		named = append(named, filepath.Join(environment.ToolDir, tool))
	}
	inputs := &cgoInputs{recordsLinks: cgotools.RecordsLinks(environment.Target)}
	inputs.search = cgocompiler.SearchPath(spec.Environment)
	if environment.FC == "" {
		environment.FC = "gfortran" // the Go command supplies this default when compiling Fortran.
	}
	for _, tool := range []struct{ variable, command string }{
		{"CC", environment.CC}, {"CXX", environment.CXX}, {"FC", environment.FC}, {"PKG_CONFIG", environment.PkgConfig},
	} {
		// go env returns PKG_CONFIG as the already unquoted executable
		// name. Only compiler settings are still command lines here.
		program := tool.command
		if tool.variable != "PKG_CONFIG" {
			program = cgocompiler.Program(tool.command)
		}
		if program != "" {
			launcher, err := observeCgoLauncher(ctx, program, inputs.search)
			if err != nil {
				return nil, fmt.Errorf("reading a cgo tool: %w", err)
			}
			inputs.launchers = append(inputs.launchers, launcher)
			if tool.variable == "PKG_CONFIG" {
				inputs.pkgConfigLauncher = launcher.path
			}
			if tool.variable != "PKG_CONFIG" && launcher.path != "" {
				command, err := project.SplitGoFlags(tool.command)
				if err != nil {
					return nil, fmt.Errorf("reading the cgo compiler options: %w", err)
				}
				command[0] = launcher.path
				inputs.compilers = append(inputs.compilers, cgoCompiler{variable: tool.variable, command: command})
			}
		}
	}
	inputs.files, err = observeNamedCgoFiles(ctx, named)
	if err != nil {
		return nil, fmt.Errorf("reading a named cgo input: %w", err)
	}
	parent := filepath.Join(runtimeDir, "engine-gocache")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, err
	}
	if inputs.cache, err = os.MkdirTemp(parent, "session-"); err != nil {
		return nil, err
	}
	return inputs, nil
}

func (c *cgoInputs) environment(base []string, adapter string) ([]string, error) {
	if c == nil {
		return base, nil
	}
	// A cache program would let the Go command read artifacts outside this
	// generation even with GOCACHE set to an owned directory.
	environment := append(slices.Clone(base), "GOCACHE="+c.cache, "GOCACHEPROG=")
	if len(c.compilers) != 0 {
		c.compilerProof = make(chan struct{}, 1)
	}
	for i := range c.compilers {
		compiler := &c.compilers[i]
		compiler.journal = filepath.Join(c.cache, "compiler-"+compiler.variable)
		var err error
		environment, err = cgotools.ConfigureCompiler(environment, compiler.journal, compiler.variable, compiler.command, adapter)
		if err != nil {
			return nil, err
		}
	}
	if c.pkgConfigLauncher == "" {
		return environment, nil
	}
	c.pkgConfigJournal = filepath.Join(c.cache, "pkg-config")
	return cgotools.ConfigurePkgConfig(environment, c.pkgConfigJournal, c.pkgConfigLauncher, adapter)
}

func (c *cgoInputs) current(ctx context.Context) (bool, error) {
	if c == nil {
		return ctx.Err() == nil, ctx.Err()
	}
	if c.launcherChanged(ctx) || ctx.Err() != nil {
		return false, ctx.Err()
	}
	for _, input := range c.files {
		if !input.current(ctx) {
			return false, ctx.Err()
		}
	}
	if c.compilerProof != nil {
		// The compiler replays temporarily restore files at the exact
		// paths in this session's private Go work directory.
		select {
		case c.compilerProof <- struct{}{}:
			defer func() { <-c.compilerProof }()
		case <-ctx.Done():
			return false, ctx.Err()
		}
		for i := range c.compilers {
			compiler := &c.compilers[i]
			current, err := compiler.verifier.Current(ctx, compiler.journal, compiler.command)
			if err != nil || !current {
				return false, err
			}
		}
	}
	if c.pkgConfigJournal != "" {
		return cgotools.PkgConfigCurrent(ctx, c.pkgConfigJournal, c.pkgConfigLauncher)
	}
	return true, nil
}

func observeCgoLauncher(ctx context.Context, program string, search []string) (cgoLauncher, error) {
	launcher, info := cgocompiler.Launcher(program, search)
	if launcher == "" {
		return cgoLauncher{program: program}, nil
	}
	file, err := captureCgoFile(ctx, launcher, info, cgotools.MaxToolBytes)
	return cgoLauncher{program: program, cgoFile: file}, err
}

// launcherChanged repeats lookup and verifies the selected executable's
// data generation, or hashes its bytes when no such proof is available.
func (c *cgoInputs) launcherChanged(ctx context.Context) bool {
	for _, observed := range c.launchers {
		launcher, info := cgocompiler.Launcher(observed.program, c.search)
		if launcher != observed.path {
			return true
		}
		if launcher != "" && (!observed.matchesInfo(info) || !observed.matchesBytes(ctx)) {
			return true
		}
	}
	return false
}

// A fresh private build cache cannot contain generated cgo files before
// the first tool invocation. Require an interposed CC even if go env
// enabled cgo, and check every adapter, including pkg-config.
func (c *cgoInputs) toolsUnused() bool {
	hasCC := false
	for i := range c.compilers {
		compiler := &c.compilers[i]
		if !cgotools.JournalUnused(compiler.journal) {
			return false
		}
		hasCC = hasCC || compiler.variable == "CC"
	}
	return hasCC && (c.pkgConfigLauncher == "" || cgotools.JournalUnused(c.pkgConfigJournal))
}

// changed reports whether a change in the checkout can make the generated files
// stale without a trace in the journals. They name each file that the compiler
// and pkg-config have read or looked for, also an include with an unusual name,
// and current compares these files. Only a link without a record, or SWIG, can
// have read any file.
func (c *cgoInputs) changed(previous, current watch.Snapshot) bool {
	if cgoInputsChanged(previous, current, false) {
		return true
	}
	return (!c.recordsLinks || usesSWIG(current)) && !c.toolsUnused() && cgoInputsChanged(previous, current, true)
}

func usesSWIG(snapshot watch.Snapshot) bool {
	for path := range snapshot.Entries {
		if extension := filepath.Ext(path); extension == ".swig" || extension == ".swigcxx" {
			return true
		}
	}
	return false
}

// cgoInputsChanged compares the direct build inputs or, with everyFile, all
// regular files. The keeper handles visible Go sources through watched-file
// events.
func cgoInputsChanged(previous, current watch.Snapshot, everyFile bool) bool {
	candidate := func(path string, entry watch.Fingerprint) bool {
		if !entry.Mode.IsRegular() {
			return false
		}
		name := filepath.Base(path)
		if watch.GoInputName(name) {
			return filepath.Ext(name) != ".go"
		}
		return everyFile
	}
	for path, before := range previous.Entries {
		if !candidate(path, before) {
			continue
		}
		after, ok := current.Entries[path]
		if !ok || after.Digest != before.Digest || after.Mode != before.Mode ||
			after.NotRead() && !after.Modified.Equal(before.Modified) {
			return true
		}
	}
	for path, after := range current.Entries {
		if before, ok := previous.Entries[path]; (!ok || !before.Mode.IsRegular()) && candidate(path, after) {
			return true
		}
	}
	return false
}

// release removes the private build cache.
func (c *cgoInputs) release() error {
	if c == nil {
		return nil
	}
	return os.RemoveAll(c.cache)
}
