package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/safefs"
	"github.com/go-extras/goplsd/internal/watch"
)

// The go command keys generated cgo files on the package directory's files,
// the compiler's reported version and the flags, but not on headers outside
// the package directory or on a compiler replaced at the same path
// (docs/indexed-cgo-feasibility.md). A warm build cache then hands the core
// stale generated files. A session whose profile enables cgo and whose read
// roots hold C-family inputs or Go files importing C uses a private build
// cache. It asks for a new session and cache when a C-family input or the
// compiler changes. Headers outside the read roots count
// as part of the SDK and are revalidated only with the compiler.

// cgoInputs records what an engine session's cgo results depend on beyond
// the files that the core watches.
type cgoInputs struct {
	search    []string
	compilers []cgoCompiler
	cache     string // empty until a cgo input requires a private build cache
}

type cgoCompiler struct {
	program  string
	launcher string // empty if the command has no executable on the profile PATH
	info     fs.FileInfo
}

// cgoInput reports whether path names a file that cgo compiles or includes.
// It follows the C-family names that the checkout inventory treats as Go
// inputs.
func cgoInput(path string) bool {
	if !visibleGoInput(path) {
		return false
	}
	switch filepath.Ext(path) {
	case ".c", ".cc", ".cpp", ".cxx", ".m", ".h", ".hh", ".hpp", ".hxx", ".f", ".F", ".for", ".f90",
		".s", ".S", ".sx", ".swig", ".swigcxx", ".syso":
		return true
	}
	return false
}

func visibleGoInput(path string) bool {
	name := filepath.Base(path)
	return !strings.HasPrefix(name, ".") && !strings.HasPrefix(name, "_")
}

// observeCgo returns nil when cgo is disabled. A cgo-enabled session that
// finds no cgo inputs keeps the usual cache until the first such input appears.
func observeCgo(ctx context.Context, spec manager.Spec, runtimeDir string) (*cgoInputs, error) {
	command := exec.CommandContext(ctx, spec.GoExecutable, "env", "-json", "CGO_ENABLED", "CC", "CXX", "FC") // #nosec G204 -- the profile selects an absolute Go executable.
	command.Dir = spec.Root
	command.Env = spec.Environment
	output, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("reading the cgo environment: %w", err)
	}
	var environment struct {
		CGOEnabled string `json:"CGO_ENABLED"`
		CC         string `json:"CC"`
		CXX        string `json:"CXX"`
		FC         string `json:"FC"`
	}
	if err := json.Unmarshal(output, &environment); err != nil {
		return nil, fmt.Errorf("reading the cgo environment: %w", err)
	}
	if environment.CGOEnabled != "1" {
		return nil, nil
	}
	inputs := &cgoInputs{}
	// A directory filter can hide files from the engine's read scope. Avoid
	// scanning their contents for cgo and give the session a private cache.
	if len(spec.Filters) == 0 {
		found, err := hasCgoInputs(ctx, cgoReadRoots(spec), spec.ExcludedRoots)
		if err != nil || !found {
			return inputs, err
		}
	}
	inputs.search = compilerSearchPath(spec.Environment)
	if environment.FC == "" {
		environment.FC = "gfortran" // the Go command supplies this default when compiling Fortran.
	}
	for _, command := range []string{environment.CC, environment.CXX, environment.FC} {
		if program := compilerProgram(command); program != "" {
			launcher, info := compilerLauncher(program, inputs.search)
			inputs.compilers = append(inputs.compilers, cgoCompiler{program: program, launcher: launcher, info: info})
		}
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

func cgoReadRoots(spec manager.Spec) []string {
	if len(spec.ReadRoots) != 0 {
		return spec.ReadRoots
	}
	return []string{spec.Root}
}

// hasCgoInputs searches the read roots for a possible cgo input. Source
// reads use a bounded prefix and stay anchored beneath each read root.
func hasCgoInputs(ctx context.Context, roots, excluded []string) (bool, error) {
	errFound := errors.New("found")
	for _, root := range roots {
		base, err := safefs.OpenRoot(root)
		if err != nil {
			return false, err
		}
		err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				if path == root {
					return err
				}
				return nil // an unreadable subtree holds nothing the go command reads either
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if entry.IsDir() {
				name := entry.Name()
				if path != root && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata") ||
					slices.Contains(excluded, path) {
					return filepath.SkipDir
				}
				return nil
			}
			kind := entry.Type()
			// A link may name a cgo file. Its contents are unnecessary to
			// decide that the ordinary build cache isn't sufficient.
			if !kind.IsRegular() && kind&fs.ModeSymlink == 0 {
				return nil
			}
			if cgoInput(path) {
				return errFound
			}
			if filepath.Ext(path) == ".go" && visibleGoInput(path) {
				name, err := filepath.Rel(root, path)
				if err != nil || cgoSource(base, name) {
					return errFound
				}
			}
			return nil
		})
		if closeErr := base.Close(); closeErr != nil {
			return false, errors.Join(err, closeErr)
		}
		if errors.Is(err, errFound) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
	return false, nil
}

// cgoHeaderBytes is also the prefix used by the checkout's Go-header proof.
const cgoHeaderBytes = 4096

// cgoSource reports whether a source may import C. An unreadable or ambiguous
// header needs the private cache as well, so inspection cannot suppress cgo
// when a file changes concurrently or the imports exceed the prefix.
func cgoSource(root *os.Root, name string) bool {
	if dir, rest, nested := strings.Cut(name, string(os.PathSeparator)); nested {
		before, err := root.Lstat(dir)
		if err != nil || !before.IsDir() {
			return true
		}
		child, opened, err := safefs.OpenDirectory(root, dir)
		if err != nil {
			return true
		}
		// If a directory became a symlink, the opened target differs from
		// the directory observed before the open. Do not read through it.
		possible := !os.SameFile(before, opened) || cgoSource(child, rest)
		return child.Close() != nil || possible
	}
	file, _, err := safefs.OpenRegular(root, name)
	if err != nil {
		return true
	}
	var prefix [cgoHeaderBytes]byte
	n, readErr := io.ReadFull(file, prefix[:])
	if err := file.Close(); err != nil || readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
		return true
	}
	if n == len(prefix) {
		// A complete ordinary header proves both that imports have ended
		// and that none is C, including unusual spellings of that import.
		_, proved := watch.ProveGoHeader(prefix[:])
		return !proved
	}
	source, err := parser.ParseFile(token.NewFileSet(), "", prefix[:n], parser.ImportsOnly|parser.SkipObjectResolution)
	if err != nil {
		return true
	}
	for _, imported := range source.Imports {
		if name, err := strconv.Unquote(imported.Path.Value); err != nil || name == "C" {
			return true
		}
	}
	return false
}

// introducedCgoSource checks new and changed Go sources of a session that
// still uses the normal build cache. Other Go sources were already checked.
func introducedCgoSource(ctx context.Context, spec manager.Spec, previous, current watch.Snapshot) bool {
	roots := cgoReadRoots(spec)
	for path, entry := range current.Entries {
		if ctx.Err() != nil {
			// The caller passes cancellation through its generation proof.
			return false
		}
		before, existed := previous.Entries[path]
		if entry.Mode.IsDir() || existed && entry.Digest == before.Digest || filepath.Ext(path) != ".go" || !visibleGoInput(path) {
			continue
		}
		for _, pathRoot := range roots {
			if !watch.Within(pathRoot, path) {
				continue
			}
			binding := current.Roots[pathRoot]
			relative, err := filepath.Rel(pathRoot, path)
			if err != nil || !filepath.IsAbs(binding.Physical) {
				return true
			}
			base, err := safefs.OpenRoot(binding.Physical)
			if err != nil {
				return true
			}
			info, err := base.Stat(".")
			candidate := err != nil || binding.Info == nil || !os.SameFile(info, binding.Info) || cgoSource(base, relative)
			if closeErr := base.Close(); candidate || closeErr != nil {
				return true
			}
			break
		}
	}
	return false
}

// compilerProgram reads the first argument with the Go command's quoting
// rules: single and double quotes wrap a whole argument, with no escaping.
func compilerProgram(command string) string {
	const spaces = " \t\r\n"
	command = strings.TrimLeft(command, spaces)
	if command == "" {
		return ""
	}
	if quote := command[0]; quote == '\'' || quote == '"' {
		if end := strings.IndexByte(command[1:], quote); end >= 0 {
			return command[1 : end+1]
		}
		return ""
	}
	if end := strings.IndexAny(command, spaces); end >= 0 {
		return command[:end]
	}
	return command
}

func compilerSearchPath(environment []string) []string {
	var path string
	for _, item := range environment {
		if key, value, ok := strings.Cut(item, "="); ok && (key == "PATH" || runtime.GOOS == "windows" && strings.EqualFold(key, "PATH")) {
			path = value
		}
	}
	return filepath.SplitList(path)
}

// compilerLauncher resolves an explicit program using only the profile's
// absolute PATH directories, checking executability in the host's Go runtime.
func compilerLauncher(name string, search []string) (string, fs.FileInfo) {
	check := func(candidate string) (string, fs.FileInfo) {
		launcher, err := exec.LookPath(candidate)
		if err != nil {
			return "", nil
		}
		info, err := os.Stat(launcher)
		if err != nil || !info.Mode().IsRegular() {
			return "", nil
		}
		return launcher, info
	}
	if filepath.IsAbs(name) {
		return check(name)
	}
	if filepath.Base(name) != name {
		return "", nil
	}
	for _, dir := range search {
		if !filepath.IsAbs(dir) {
			continue
		}
		if launcher, info := check(filepath.Join(dir, name)); launcher != "" {
			return launcher, info
		}
	}
	return "", nil
}

// compilerChanged repeats lookup so an earlier executable appearing on PATH
// invalidates the session even when the previous launcher remains unchanged.
func (c *cgoInputs) compilerChanged() bool {
	for _, compiler := range c.compilers {
		launcher, info := compilerLauncher(compiler.program, c.search)
		if launcher != compiler.launcher || launcher != "" && (!os.SameFile(compiler.info, info) ||
			compiler.info.Size() != info.Size() || compiler.info.Mode() != info.Mode() ||
			!compiler.info.ModTime().Equal(info.ModTime())) {
			return true
		}
	}
	return false
}

// cgoInputsChanged reports whether a C-family file was added, removed or
// changed between two inventories.
func cgoInputsChanged(previous, current watch.Snapshot) bool {
	for path, before := range previous.Entries {
		if !cgoInput(path) {
			continue
		}
		after, ok := current.Entries[path]
		if !ok || after.Digest != before.Digest {
			return true
		}
	}
	for path := range current.Entries {
		if _, ok := previous.Entries[path]; !ok && cgoInput(path) {
			return true
		}
	}
	return false
}

// release removes the private build cache.
func (c *cgoInputs) release() error {
	if c == nil || c.cache == "" {
		return nil
	}
	return os.RemoveAll(c.cache)
}
