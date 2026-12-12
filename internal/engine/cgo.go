package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/watch"
)

// The go command keys generated cgo files on the package directory's files,
// the compiler's reported version and the flags, but not on headers outside
// the package directory or on a compiler replaced at the same path
// (docs/indexed-cgo-feasibility.md). A warm build cache then hands the core
// stale generated files. A session whose profile enables cgo and whose read
// roots hold C-family inputs therefore runs its go commands with a private
// build cache, and asks for a new session, with a new cache, when one of
// those inputs or the compiler changes. Headers outside the read roots count
// as part of the SDK and are revalidated only with the compiler.

// cgoInputs records what an engine session's cgo results depend on beyond
// the files that the core watches.
type cgoInputs struct {
	compiler string // the resolved compiler launcher, empty if not found
	launcher launcherFingerprint
	cache    string // the session's private build cache
}

type launcherFingerprint struct {
	size     int64
	mode     fs.FileMode
	modified time.Time
}

// cgoInput reports whether path names a file that cgo compiles or includes.
// It follows the C-family names that the checkout inventory treats as Go
// inputs.
func cgoInput(path string) bool {
	name := filepath.Base(path)
	if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
		return false
	}
	switch filepath.Ext(name) {
	case ".c", ".cc", ".cpp", ".cxx", ".m", ".h", ".hh", ".hpp", ".hxx", ".f", ".F", ".for", ".f90",
		".s", ".S", ".sx", ".swig", ".swigcxx", ".syso":
		return true
	}
	return false
}

// observeCgo returns the cgo inputs of a session for spec, or nil if its
// results cannot depend on C-family inputs: cgo is disabled, or the read
// roots hold no such file. The private build cache is created under
// runtimeDir.
func observeCgo(ctx context.Context, spec manager.Spec, runtimeDir string) (*cgoInputs, error) {
	command := exec.CommandContext(ctx, spec.GoExecutable, "env", "-json", "CGO_ENABLED", "CC") // #nosec G204 -- the profile selects an absolute Go executable.
	command.Dir = spec.Root
	command.Env = spec.Environment
	output, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("reading the cgo environment: %w", err)
	}
	var environment struct {
		CGOEnabled string `json:"CGO_ENABLED"`
		CC         string `json:"CC"`
	}
	if err := json.Unmarshal(output, &environment); err != nil {
		return nil, fmt.Errorf("reading the cgo environment: %w", err)
	}
	if environment.CGOEnabled != "1" {
		return nil, nil
	}
	roots := spec.ReadRoots
	if len(roots) == 0 {
		roots = []string{spec.Root}
	}
	found, err := hasCgoInputs(ctx, roots, spec.ExcludedRoots)
	if err != nil || !found {
		return nil, err
	}
	inputs := &cgoInputs{}
	if fields := strings.Fields(environment.CC); len(fields) > 0 {
		inputs.compiler = lookPath(fields[0], spec.Environment)
		inputs.launcher = fingerprintLauncher(inputs.compiler)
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

// hasCgoInputs reports whether a C-family file exists under roots, outside
// the excluded roots.
func hasCgoInputs(ctx context.Context, roots, excluded []string) (bool, error) {
	errFound := errors.New("found")
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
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
			if entry.Type().IsRegular() && cgoInput(path) {
				return errFound
			}
			return nil
		})
		if errors.Is(err, errFound) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
	return false, nil
}

// lookPath resolves name on the PATH of environment, as the go command
// resolves CC. It returns "" if name is not found.
func lookPath(name string, environment []string) string {
	if filepath.IsAbs(name) {
		return name
	}
	var path string
	for _, item := range environment {
		if key, value, ok := strings.Cut(item, "="); ok && (key == "PATH" || runtime.GOOS == "windows" && strings.EqualFold(key, "PATH")) {
			path = value
		}
	}
	names := []string{name}
	if runtime.GOOS == "windows" && filepath.Ext(name) == "" {
		names = []string{name + ".exe", name + ".bat", name + ".cmd"}
	}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		for _, candidate := range names {
			candidate = filepath.Join(dir, candidate)
			if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
				return candidate
			}
		}
	}
	return ""
}

func fingerprintLauncher(path string) launcherFingerprint {
	if path == "" {
		return launcherFingerprint{}
	}
	info, err := os.Stat(path)
	if err != nil {
		return launcherFingerprint{}
	}
	return launcherFingerprint{size: info.Size(), mode: info.Mode(), modified: info.ModTime()}
}

// compilerChanged reports whether the compiler launcher differs from the one
// the session started with.
func (c *cgoInputs) compilerChanged() bool {
	return fingerprintLauncher(c.compiler) != c.launcher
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
