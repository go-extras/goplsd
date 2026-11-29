package supervisor

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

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

// Keep every component visited while resolving the selected files, including
// intermediate symlinks and directories traversed before a later "..". Keeping
// only the original name and final target can delete a link between them.
func selectedRuntimePaths(paths ...string) ([]string, error) {
	trace := runtimePathTrace{seen: make(map[string]bool)}
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			return nil, failure(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
		}
		if err := trace.walk(path); err != nil {
			return nil, err
		}
		if runtime.GOOS == "windows" && filepath.Clean(path) != path {
			// Executable qualification uses Go's component-wise EvalSymlinks;
			// Windows pathname syscalls clean the input first. Protect both
			// traversals so cleanup cannot break either selected spelling.
			if err := trace.walk(filepath.Clean(path)); err != nil {
				return nil, err
			}
		}
	}
	return trace.paths, nil
}

type runtimePathTrace struct {
	paths []string
	seen  map[string]bool
	steps int
	links int
}

func (t *runtimePathTrace) keep(path string) error {
	path, err := runtimeComparisonPath(path)
	if err != nil {
		return err
	}
	if !t.seen[path] {
		t.seen[path] = true
		t.paths = append(t.paths, path)
	}
	return nil
}

func runtimeComparisonPath(path string) (string, error) {
	if runtime.GOOS != "windows" {
		return path, nil
	}
	path = strings.ReplaceAll(path, "/", `\`)
	if strings.HasPrefix(path, `\\?\`) {
		dos := path[4:]
		if len(dos) >= 3 && dos[1] == ':' && dos[2] == '\\' &&
			(dos[0] >= 'A' && dos[0] <= 'Z' || dos[0] >= 'a' && dos[0] <= 'z') {
			// This alternate spelling addresses the same local DOS volume.
			// Keep it comparable with the ordinary runtime directory path.
			return dos, nil
		}
	}
	if strings.HasPrefix(path, `\\`) {
		// Remote shares and other device namespaces are outside the owned
		// local runtime. Never infer a cleanup relationship through them.
		return "", failure(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
	}
	return path, nil
}

func (t *runtimePathTrace) walk(path string) error {
	const maxPathBytes = 32 << 10
	current := ""
	for {
		if len(path) > maxPathBytes {
			return failure(contract.CodeResourceExhausted, contract.Identity{}, nil)
		}
		if _, err := runtimeComparisonPath(path); err != nil {
			return err
		}
		volume := filepath.VolumeName(path)
		switch {
		case filepath.IsAbs(path):
			current = volume + string(filepath.Separator)
			path = path[len(volume):]
		case volume != "":
			// Drive-relative links depend on external per-drive working
			// directories. Refuse cleanup rather than infer their ownership.
			return failure(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
		case len(path) > 0 && os.IsPathSeparator(path[0]):
			current = filepath.VolumeName(current) + string(filepath.Separator)
		}
		parts := strings.FieldsFunc(path, func(r rune) bool {
			return r == rune(filepath.Separator) || runtime.GOOS == "windows" && r == '/'
		})
		followLink := false
		for i, part := range parts {
			t.steps++
			if t.steps > 4096 {
				return failure(contract.CodeResourceExhausted, contract.Identity{}, nil)
			}
			switch part {
			case ".":
				continue
			case "..":
				// current has already resolved the previous component; never
				// clean an unresolved link/.. pair on Unix.
				current = filepath.Dir(current)
				continue
			}
			next := filepath.Join(current, part)
			if len(next) > maxPathBytes {
				return failure(contract.CodeResourceExhausted, contract.Identity{}, nil)
			}
			info, err := os.Lstat(next)
			if err != nil {
				return err
			}
			if err := t.keep(next); err != nil {
				return err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				t.links++
				if t.links > 255 {
					return failure(contract.CodeResourceExhausted, contract.Identity{}, nil)
				}
				target, err := os.Readlink(next)
				if err != nil {
					return err
				}
				// Preserve target components verbatim. A relative target is
				// interpreted from current, the resolved containing directory.
				path = target
				if i+1 < len(parts) {
					path += string(filepath.Separator) + strings.Join(parts[i+1:], string(filepath.Separator))
				}
				followLink = true
				break
			}
			if i+1 < len(parts) && !info.IsDir() {
				return &os.PathError{Op: "lstat", Path: next, Err: syscall.ENOTDIR}
			}
			current = next
			if runtime.GOOS == "windows" && info.IsDir() {
				// Normalize case and short DOS names before recording children.
				current, err = filepath.EvalSymlinks(current)
				if err != nil {
					return err
				}
				if err := t.keep(current); err != nil {
					return err
				}
			}
		}
		if !followLink {
			return nil
		}
	}
}

func withinRuntimePath(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}
