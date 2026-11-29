package supervisor

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/localipc"
)

// A new singleton owner never adopts old PIDs. The inherited owner pipe stops
// a previous child after broker death; its owner-only epoch files and abandoned
// upgrade copies are expendable. The caller holds the runtime singleton lock.
func removeStaleRuntime(options Options) error {
	protected, err := selectedRuntimePaths(options.Executable, options.Manifest)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(options.RuntimeDir)
	if err != nil {
		return err
	}
	if len(entries) > 1024 {
		return failure(contract.CodeResourceExhausted, contract.Identity{}, nil)
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "epoch-") && !strings.HasPrefix(entry.Name(), "candidate-") {
			continue
		}
		path := filepath.Join(options.RuntimeDir, entry.Name())
		// Validate the existing object before removing any names beneath it.
		if !entry.IsDir() {
			return failure(contract.CodePermissionDenied, contract.Identity{}, nil)
		}
		if err := localipc.Prepare(path); err != nil {
			return err
		}
		canonical, err := filepath.EvalSymlinks(path)
		if err != nil {
			return err
		}
		selected := false
		for _, keep := range protected {
			if withinRuntimePath(path, keep) || withinRuntimePath(canonical, keep) {
				selected = true
				break
			}
		}
		if selected {
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	return nil
}

// Keep both the selected names and resolved targets. A selected final symlink
// may itself live in one owned directory while its target lives in another.
func selectedRuntimePaths(paths ...string) ([]string, error) {
	result := make([]string, 0, 3*len(paths))
	for _, path := range paths {
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return nil, err
		}
		parent, err := filepath.EvalSymlinks(filepath.Dir(path))
		if err != nil {
			return nil, err
		}
		result = append(result, filepath.Clean(path), resolved, filepath.Join(parent, filepath.Base(path)))
	}
	return result, nil
}

func withinRuntimePath(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}
