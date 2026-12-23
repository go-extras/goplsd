package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-extras/goplsd/internal/cgocompiler"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/gocommandguard"
	"github.com/go-extras/goplsd/internal/golaunch"
	"github.com/go-extras/goplsd/internal/keeper"
)

// Barrier validates a newly initialized keeper. The manager reconstructs the
// keeper after an observed disk revision change, so this never pretends that a
// generic LSP notification acknowledgement is a cache-flush primitive.
// Ordinary compiler/type diagnostics may exist in a successfully loaded build.
func (s *Session) Barrier(ctx context.Context) error {
	if err := s.keeper.AwaitInitialLoad(ctx); err != nil {
		// A backend that exits during its initial load says nothing about the
		// workspace. The manager restarts a backend failure, but it keeps a load
		// failure for every later caller until the inputs change.
		code := contract.CodeWorkspaceLoadFailed
		if errors.Is(err, keeper.ErrInitialLoadInterrupted) {
			code = contract.CodeBackendFailure
		}
		return failure(code, s.Identity(), err)
	}
	if err := DiagnoseWorkspace(ctx, s.process.dir, s.spec); err != nil {
		code := contract.CodeWorkspaceLoadFailed
		if typed, ok := errors.AsType[*contract.Error](err); ok {
			code = typed.Data().Code
		}
		return failure(code, s.Identity(), err)
	}
	select {
	case <-s.done:
		return failure(contract.CodeBackendFailure, s.Identity(), nil)
	default:
	}
	return nil
}

// DiagnoseWorkspace refuses a workspace with any package that does not load.
func DiagnoseWorkspace(ctx context.Context, runtimeDir string, spec SessionSpec) error {
	gaps, err := InspectWorkspace(ctx, runtimeDir, spec)
	if err == nil && gaps != nil {
		return failure(gocommandguard.PackageLoadCode(gaps.first), contract.Identity{}, gaps.first)
	}
	return err
}

// InspectWorkspace runs the same read-only package preflight used by a newly
// initialized keeper. Doctor calls it without creating a backend session so an
// offline cache or checksum failure has a stable, safe category before attach.
// It returns the packages that do not load completely, and an error if the Go
// command cannot list the packages or every package has a problem. In the last
// case both results are set.
func InspectWorkspace(ctx context.Context, runtimeDir string, spec SessionSpec) (_ *Gaps, resultErr error) {
	if !filepath.IsAbs(spec.GoExecutable) {
		return nil, failure(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
	}
	overlay, cleanup, err := workspaceChecksumOverlay(ctx, runtimeDir, spec.Environment)
	if err != nil {
		return nil, failure(contract.CodeWorkspaceLoadFailed, contract.Identity{}, err)
	}
	defer func() {
		if cleanupErr := cleanup(); cleanupErr != nil {
			resultErr = errors.Join(resultErr, failure(contract.CodeWorkspaceLoadFailed, contract.Identity{}, cleanupErr))
		}
	}()
	roots := append([]string(nil), spec.ModuleRoots...)
	if len(roots) == 0 {
		roots = []string{spec.Root}
	}
	// A go.work directory is not itself a module. Source module roots supplied
	// by workspace resolution are the units accepted by go list ./....
	var modules []string
	for _, root := range roots {
		if info, err := os.Stat(filepath.Join(root, "go.mod")); err == nil && info.Mode().IsRegular() && !slices.Contains(modules, root) {
			modules = append(modules, root)
		}
	}
	if len(modules) == 0 {
		modules = roots
	}
	var flags []string
	if value, ok := spec.Settings["buildFlags"]; ok {
		switch value := value.(type) {
		case []string:
			flags = slices.Clone(value)
		case []any:
			for _, flag := range value {
				str, ok := flag.(string)
				if !ok {
					return nil, failure(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
				}
				flags = append(flags, str)
			}
		default:
			return nil, failure(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
		}
	}
	cgoRoot := ""
	collected := newGapCollector(modules, spec.Environment)
	for _, root := range modules {
		cgo, err := listPackages(ctx, spec.GoExecutable, root, spec.Environment, flags, overlay, "./...", collected)
		if err != nil {
			return nil, failure(gocommandguard.PackageLoadCode(err), contract.Identity{}, err)
		}
		if cgo && cgoRoot == "" {
			cgoRoot = root
		}
	}
	gaps := &collected.gaps
	switch {
	case gaps.report.Packages == 0:
		return nil, failure(contract.CodeWorkspaceLoadFailed, contract.Identity{}, errors.New("workspace has no loaded packages"))
	case gaps.report.Affected == gaps.report.Packages:
		return gaps, failure(gocommandguard.PackageLoadCode(gaps.first), contract.Identity{}, gaps.first)
	}
	if cgoRoot != "" {
		if err := checkCompiler(ctx, spec.GoExecutable, cgoRoot, spec.Environment); err != nil {
			return nil, failure(contract.CodeWorkspaceLoadFailed, contract.Identity{}, err)
		}
	}
	if gaps.report.Affected == 0 {
		return nil, nil
	}
	return gaps, nil
}

// The compiler can be installed outside every watched directory. Keep the
// failed lookup in the private cause so a later caller can detect the repair.
type missingCompilerError struct {
	program string
	search  []string
}

func (e *missingCompilerError) Error() string {
	return fmt.Sprintf("cgo: C compiler %q not found", e.program)
}

func (e *missingCompilerError) StartupInputsChanged() bool {
	return !cgocompiler.Missing(e.program, e.search)
}

// checkCompiler fails when the C compiler that the Go command would run for
// cgo is not found. It is called only for a workspace with cgo files. The
// package preflight lists packages without compiling them, so it never runs
// cgo; gopls would then report the missing compiler only as package errors
// and keep answering from a partial analysis.
func checkCompiler(parent context.Context, goExecutable, root string, environment []string) error {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	// #nosec G204 -- The resolved profile selects an absolute Go executable;
	// arguments are passed directly, with no shell.
	cmd := exec.CommandContext(ctx, goExecutable, "env", "-json", "CC")
	cmd.Dir, cmd.Env = root, slices.Clone(environment)
	cmd.WaitDelay = time.Second
	output, err := golaunch.Output(ctx, cmd)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("reading the cgo environment: %w", err)
	}
	var settings struct {
		CC string `json:"CC"`
	}
	if err := json.Unmarshal(output, &settings); err != nil {
		return fmt.Errorf("reading the cgo environment: %w", err)
	}
	search := cgocompiler.SearchPath(environment)
	if program := cgocompiler.Program(settings.CC); cgocompiler.Missing(program, search) {
		return &missingCompilerError{program: program, search: search}
	}
	return nil
}

type boundedOutput struct {
	mu       sync.Mutex
	buffer   bytes.Buffer
	maximum  int
	exceeded bool
	cancel   context.CancelFunc
}

func (b *boundedOutput) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(data) > b.maximum-b.buffer.Len() {
		b.exceeded = true
		b.cancel()
		return 0, errors.New("package loading output limit exceeded")
	}
	return b.buffer.Write(data)
}

// ProbeMainModule runs the speculative check for a single pure-Go module
// with GOWORK=off. The work selector can omit malformed packages. Its result
// is usable only with independent confirmation of the entire local pattern
// by the engine on the same initial snapshot.
func ProbeMainModule(ctx context.Context, goExecutable, root string, environment []string) bool {
	collected := newGapCollector(nil, environment)
	cgo, err := listPackages(ctx, goExecutable, root, environment, []string{"-mod=readonly"}, "", "work", collected)
	return err == nil && collected.gaps.report.Packages > 0 && collected.gaps.report.Affected == 0 && !cgo
}

// listPackages adds the packages of a pattern to collected and reports whether
// one of them uses cgo.
func listPackages(parent context.Context, goExecutable, root string, environment, flags []string, overlay, pattern string, collected *gapCollector) (bool, error) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	args := []string{"list", "-e", "-json=ImportPath,Dir,Error,DepsErrors,Incomplete,CgoFiles"}
	args = append(args, flags...)
	if overlay != "" {
		args = append(args, "-overlay="+overlay)
	}
	args = append(args, pattern)
	// #nosec G204 G702 -- The resolved profile selects an absolute Go executable;
	// arguments are passed directly, with no shell or automatic dependency fetch.
	cmd := exec.CommandContext(ctx, goExecutable, args...)
	cmd.Dir, cmd.Env = root, slices.Clone(environment)
	output := &boundedOutput{maximum: 16 << 20, cancel: cancel}
	diagnostics := &boundedOutput{maximum: 64 << 10, cancel: cancel}
	cmd.Stdout, cmd.Stderr = output, diagnostics
	cmd.WaitDelay = time.Second
	err := golaunch.Run(ctx, cmd)
	if output.exceeded || diagnostics.exceeded {
		return false, errors.New("package loading output limit exceeded")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err != nil {
		return false, errors.Join(err, packageDiagnostic("package command failed", diagnostics.buffer.String()))
	}
	decoder := json.NewDecoder(bytes.NewReader(output.buffer.Bytes()))
	cgo := false
	for {
		var pkg listedPackage
		if err := decoder.Decode(&pkg); errors.Is(err, io.EOF) {
			return cgo, nil
		} else if err != nil {
			return false, err
		}
		collected.gaps.report.Packages++
		if collected.gaps.report.Packages > 100000 {
			return false, errors.New("package loading count limit exceeded")
		}
		if pkg.broken() {
			collected.add(root, pkg)
			continue
		}
		cgo = cgo || len(pkg.CgoFiles) > 0
	}
}

// Diagnostics remain a private cause of the selected failure; public contract
// serialization does not expose repository paths or native stderr.
func packageDiagnostic(prefix, detail string) error {
	detail = strings.TrimSpace(detail)
	if len(detail) > 4096 {
		detail = detail[:4096]
	}
	if detail == "" {
		return errors.New(prefix)
	}
	return gocommandguard.PackageLoadError(detail, errors.New(prefix+": "+detail))
}
