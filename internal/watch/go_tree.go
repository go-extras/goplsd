package watch

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/safefs"
)

// maxGoFileBytes bounds one file of a GoTree. Generated sources stay below it.
const maxGoFileBytes = 16 << 20

// GoTree is a list of the Go files of a workspace, for a look at its source
// without a complete inventory. It is no proof of anything: files can change
// at any time after the listing.
type GoTree struct {
	Files []GoFile // Sorted by path.
	roots []*os.Root
}

// GoFile reads through the directory that ListGoFiles opened, so a link cannot
// lead a read out of the module.
type GoFile struct {
	Path string
	root *os.Root
	name string
}

// ListGoFiles lists the files that "./..." selects by name in every module.
// Each root of options is the directory of one module. Filters and excluded
// roots apply as in a Scan. Symbolic links are not followed.
func ListGoFiles(ctx context.Context, options Options) (*GoTree, error) {
	return listGoFiles(ctx, options, "")
}

// ListPackageFiles lists those of the files from ListGoFiles that are in one
// directory. It reads no other directories except the parents of this one. If the
// directory belongs to a vendored package, it lists its files, too.
func ListPackageFiles(ctx context.Context, options Options, directory string) (*GoTree, error) {
	return listGoFiles(ctx, options, filepath.Clean(directory))
}

func listGoFiles(ctx context.Context, options Options, only string) (_ *GoTree, resultErr error) {
	filters, err := parseFilters(options.Filters)
	if err != nil {
		return nil, err
	}
	tree := &GoTree{}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, tree.Close())
		}
	}()
	for _, root := range options.Roots {
		if only != "" && !Within(root, only) {
			continue
		}
		opened, err := safefs.OpenRoot(root)
		if err != nil {
			return nil, failure(contract.CodeUnavailableRoot, err)
		}
		tree.roots = append(tree.roots, opened)
		if err := tree.list(ctx, options, filters, opened, filepath.Clean(root), ".", only); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(tree.Files, func(left, right GoFile) int { return strings.Compare(left.Path, right.Path) })
	return tree, nil
}

func (t *GoTree) list(ctx context.Context, options Options, filters directoryFilters, root *os.Root, base, directory, only string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(directory))
	if directory != "." && errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return failure(contract.CodeNotReady, err)
	}
	if directory != "." && slices.ContainsFunc(entries, func(entry fs.DirEntry) bool { return entry.Name() == "go.mod" || entry.Name() == ".git" }) {
		// Another module or checkout. A module of the workspace is a root.
		return nil
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		relative := filepath.Join(directory, name)
		logical := filepath.Join(base, relative)
		include, descend := filters.selects(options, logical)
		switch {
		case entry.IsDir():
			if !descend || name == "testdata" || name == "vendor" && only == "" || slices.Contains(options.ExcludedRoots, logical) || only != "" && !Within(logical, only) {
				continue
			}
			if err := t.list(ctx, options, filters, root, base, relative, only); err != nil {
				return err
			}
		case include && entry.Type().IsRegular() && strings.HasSuffix(name, ".go") && (only == "" || filepath.Dir(logical) == only):
			if len(t.Files) >= options.MaxFiles {
				return failure(contract.CodeResourceExhausted, nil)
			}
			t.Files = append(t.Files, GoFile{Path: logical, root: root, name: relative})
		}
	}
	return nil
}

// Read returns the current content of the file.
func (f GoFile) Read(ctx context.Context) ([]byte, error) {
	data, _, err := safefs.ReadFile(ctx, f.root, f.name, maxGoFileBytes)
	return data, err
}

// Close releases the directories. The files cannot be read afterwards.
func (t *GoTree) Close() error {
	var errs []error
	for _, root := range t.roots {
		errs = append(errs, root.Close())
	}
	t.roots = nil
	return errors.Join(errs...)
}
