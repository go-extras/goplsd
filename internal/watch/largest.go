package watch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
)

// The count of an oversized checkout stops at either bound. A partial count
// still finds the directories that matter.
const (
	largestDirectoriesTime    = 2 * time.Second
	largestDirectoriesEntries = 500_000
	largestDirectoriesNames   = 3
)

type directorySize struct {
	name    string
	entries int // Files and directories.
	bytes   int64
}

// share is the part of the exceeded limit that a directory uses.
func (d directorySize) share(options Options) float64 {
	return max(float64(d.entries)/float64(options.MaxFiles), float64(d.bytes)/float64(options.MaxBytes))
}

// largestDirectories describes the directories that fill the inventory, for the
// message of a refused scan. It runs only after a refusal and reads no content.
// The scan has listed the embedded directories although their names are hidden.
func largestDirectories(ctx context.Context, options Options, embedded []string) (described []string) {
	base := options.FilterRoot
	if base == "" && len(options.Roots) == 1 {
		base = options.Roots[0]
	}
	filters, err := parseFilters(options.Filters)
	if base == "" || err != nil {
		// The names of directories in many modules would not say which module.
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, largestDirectoriesTime)
	defer cancel()
	s := &scanner{ctx: ctx, options: options, filters: filters, embedded: embedded}
	// One level is too coarse for a checkout with all code in one directory.
	sizes := make(map[string]*directorySize)
	entries := 0
	for _, root := range options.Roots {
		root = filepath.Clean(root)
		// A directory that has replaced the root is not the one that was refused.
		opened, err := openScanRoot(root, options.bindings[root])
		if err != nil {
			return nil
		}
		// What cannot be read is not counted.
		err = fs.WalkDir(opened.root.FS(), ".", func(file string, entry fs.DirEntry, err error) error {
			if ctx.Err() != nil || entries >= largestDirectoriesEntries {
				return fs.SkipAll
			}
			if err != nil || file == "." {
				return nil
			}
			logical := filepath.Join(root, filepath.FromSlash(file))
			include, _ := s.selects(logical)
			relative, relErr := filepath.Rel(base, logical)
			if relErr != nil || !printable(relative) {
				return nil
			}
			parent, size := relative, int64(0)
			switch {
			case entry.IsDir():
				if s.skipped(opened, file, logical) {
					return fs.SkipDir
				}
			case entry.Type().IsRegular():
				info, err := entry.Info()
				if err != nil {
					return nil
				}
				if size = info.Size(); irrelevantContent(entry.Name(), size) {
					size = 0
				}
				parent = filepath.Dir(relative)
			default:
				return nil
			}
			if !include {
				return nil
			}
			entries++
			names := strings.Split(filepath.ToSlash(parent), "/")
			for depth := 1; depth <= min(2, len(names)); depth++ {
				name := path.Join(names[:depth]...)
				if name == "." || strings.HasSuffix(name, "..") {
					continue
				}
				if sizes[name] == nil {
					sizes[name] = &directorySize{name: name}
				}
				sizes[name].entries++
				sizes[name].bytes += size
			}
			return nil
		})
		if errors.Join(err, opened.root.Close()) != nil {
			return nil
		}
	}
	return describeLargest(options, sizes)
}

func describeLargest(options Options, sizes map[string]*directorySize) (described []string) {
	var largest []directorySize
	for name, size := range sizes {
		parent, nested := sizes[path.Dir(name)]
		switch {
		case size.share(options) < 0.05:
			// It would not change the outcome.
		case nested && size.share(options) < 0.8*parent.share(options):
			// The parent names all of it.
		case !nested && slices.ContainsFunc(subdirectories(sizes, name), func(child directorySize) bool {
			return child.share(options) >= 0.8*size.share(options)
		}):
			// One child holds nearly everything.
		default:
			largest = append(largest, *size)
		}
	}
	slices.SortFunc(largest, func(a, b directorySize) int {
		if a.share(options) > b.share(options) {
			return -1
		}
		if a.share(options) < b.share(options) {
			return 1
		}
		return strings.Compare(a.name, b.name)
	})
	for _, size := range largest[:min(largestDirectoriesNames, len(largest))] {
		described = append(described, fmt.Sprintf("%s (%d entries, %d MiB)", size.name, size.entries, size.bytes>>20))
	}
	return described
}

func subdirectories(sizes map[string]*directorySize, name string) (children []directorySize) {
	for child, size := range sizes {
		if path.Dir(child) == name {
			children = append(children, *size)
		}
	}
	return children
}

// skipped reports whether the count leaves out a directory below a root: a scan
// would not list it, or it is a root that is counted on its own.
func (s *scanner) skipped(root scanRoot, name, logical string) bool {
	if excludedRoot(s.options, logical) || excludedRoot(s.options, filepath.Join(root.physical, filepath.FromSlash(name))) || filepath.Base(logical) == ".git" ||
		slices.ContainsFunc(s.options.Roots, func(other string) bool { return filepath.Clean(other) == logical }) {
		return true
	}
	if _, descend := s.selects(logical); !descend {
		return true
	}
	if s.namedByFilter(logical) || slices.Contains(s.embedded, logical) {
		return false
	}
	if hiddenDirectory(logical) {
		return true
	}
	opened, err := root.root.OpenRoot(name)
	if err != nil {
		return true
	}
	nested, err := nestedCheckout(opened)
	return opened.Close() != nil || err != nil || nested
}

func printable(name string) bool {
	return len(name) <= 4096 && !strings.ContainsFunc(name, func(r rune) bool {
		return r == unicode.ReplacementChar || !unicode.IsPrint(r)
	})
}
