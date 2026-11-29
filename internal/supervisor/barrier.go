package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
)

// Barrier validates a newly initialized keeper. The manager reconstructs the
// keeper after an observed disk revision change, so this never pretends that a
// generic LSP notification acknowledgement is a cache-flush primitive.
// Ordinary compiler/type diagnostics may exist in a successfully loaded build.
func (s *Session) Barrier(ctx context.Context) (resultErr error) {
	if err := s.keeper.AwaitInitialLoad(ctx); err != nil {
		return failure(contract.CodeWorkspaceLoadFailed, s.Identity(), err)
	}
	if !filepath.IsAbs(s.spec.GoExecutable) {
		return failure(contract.CodeInvalidConfiguration, s.Identity(), nil)
	}
	overlay, cleanup, err := workspaceChecksumOverlay(ctx, s.process.dir, s.spec.Environment)
	if err != nil {
		return failure(contract.CodeWorkspaceLoadFailed, s.Identity(), err)
	}
	defer func() { resultErr = errors.Join(resultErr, cleanup()) }()
	roots := append([]string(nil), s.spec.ModuleRoots...)
	if len(roots) == 0 {
		roots = []string{s.spec.Root}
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
	if value, ok := s.spec.Settings["buildFlags"]; ok {
		switch value := value.(type) {
		case []string:
			flags = slices.Clone(value)
		case []any:
			for _, flag := range value {
				str, ok := flag.(string)
				if !ok {
					return failure(contract.CodeInvalidConfiguration, s.Identity(), nil)
				}
				flags = append(flags, str)
			}
		default:
			return failure(contract.CodeInvalidConfiguration, s.Identity(), nil)
		}
	}
	packages := 0
	for _, root := range modules {
		count, err := validatePackages(ctx, s.spec.GoExecutable, root, s.spec.Environment, flags, overlay)
		if err != nil {
			return failure(contract.CodeWorkspaceLoadFailed, s.Identity(), err)
		}
		packages += count
	}
	if packages == 0 {
		return failure(contract.CodeWorkspaceLoadFailed, s.Identity(), errors.New("workspace has no loaded packages"))
	}
	select {
	case <-s.done:
		return failure(contract.CodeBackendFailure, s.Identity(), nil)
	default:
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

func validatePackages(parent context.Context, goExecutable, root string, environment, flags []string, overlay string) (int, error) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	args := []string{"list", "-e", "-json=ImportPath,Error,DepsErrors,Incomplete"}
	args = append(args, flags...)
	if overlay != "" {
		args = append(args, "-overlay="+overlay)
	}
	args = append(args, "./...")
	// #nosec G204 G702 -- The resolved profile selects an absolute Go executable;
	// arguments are passed directly, with no shell or automatic dependency fetch.
	cmd := exec.CommandContext(ctx, goExecutable, args...)
	cmd.Dir, cmd.Env = root, slices.Clone(environment)
	output := &boundedOutput{maximum: 16 << 20, cancel: cancel}
	diagnostics := &boundedOutput{maximum: 64 << 10, cancel: cancel}
	cmd.Stdout, cmd.Stderr = output, diagnostics
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		return 0, errors.Join(err, packageDiagnostic("package command failed", diagnostics.buffer.String()))
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if output.exceeded || diagnostics.exceeded {
		return 0, errors.New("package loading output limit exceeded")
	}
	decoder := json.NewDecoder(bytes.NewReader(output.buffer.Bytes()))
	count := 0
	for {
		var pkg struct {
			ImportPath string
			Error      *struct{ Err string }
			DepsErrors []struct{ Err string }
			Incomplete bool
		}
		if err := decoder.Decode(&pkg); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return 0, err
		}
		if pkg.Error != nil || len(pkg.DepsErrors) > 0 || pkg.Incomplete || pkg.ImportPath == "" {
			detail := ""
			if pkg.Error != nil {
				detail = pkg.Error.Err
			} else if len(pkg.DepsErrors) > 0 {
				detail = pkg.DepsErrors[0].Err
			}
			return 0, packageDiagnostic("package metadata load failed", detail)
		}
		count++
		if count > 100000 {
			return 0, errors.New("package loading count limit exceeded")
		}
	}
	return count, nil
}

// Diagnostics remain a private cause of CodeWorkspaceLoadFailed; public contract
// serialization does not expose repository paths or native stderr.
func packageDiagnostic(prefix, detail string) error {
	detail = strings.TrimSpace(detail)
	if len(detail) > 4096 {
		detail = detail[:4096]
	}
	if detail == "" {
		return errors.New(prefix)
	}
	return errors.New(prefix + ": " + detail)
}
