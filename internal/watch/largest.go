package watch

import (
	"context"
	"fmt"
	"io/fs"
	"os"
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
	largestDirectoriesTime  = 2 * time.Second
	largestDirectoriesFiles = 500_000
	largestDirectoriesNames = 3
)

type directorySize struct {
	name  string
	files int
	bytes int64
}

// share is the part of the exceeded limit that a directory uses.
func (d directorySize) share(options Options) float64 {
	return max(float64(d.files)/float64(options.MaxFiles), float64(d.bytes)/float64(options.MaxBytes))
}

// largestDirectories describes the directories that fill the inventory, for the
// message of a refused scan. It runs only after a refusal and reads no content.
func largestDirectories(ctx context.Context, options Options) (described []string) {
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
	s := &scanner{ctx: ctx, options: options, filters: filters}
	// One level is too coarse for a checkout with all code in one directory.
	sizes := make(map[string]*directorySize)
	files := 0
	for _, root := range options.Roots {
		physical := options.bindings[filepath.Clean(root)].physical
		// What cannot be read is not counted.
		err := filepath.WalkDir(physical, func(file string, entry fs.DirEntry, err error) error {
			if ctx.Err() != nil || files >= largestDirectoriesFiles {
				return filepath.SkipAll
			}
			if err != nil {
				return nil
			}
			logical := filepath.Join(root, strings.TrimPrefix(file, physical))
			if entry.IsDir() {
				if file != physical && s.skipped(logical, file) {
					return filepath.SkipDir
				}
				return nil
			}
			info, err := entry.Info()
			relative, relErr := filepath.Rel(base, logical)
			if err != nil || relErr != nil || !entry.Type().IsRegular() || !printable(relative) {
				return nil
			}
			files++
			size := info.Size()
			if irrelevantContent(entry.Name(), size) {
				size = 0
			}
			names := strings.Split(filepath.ToSlash(filepath.Dir(relative)), "/")
			for depth := 1; depth <= min(2, len(names)); depth++ {
				name := path.Join(names[:depth]...)
				if name == "." || strings.HasSuffix(name, "..") {
					continue
				}
				if sizes[name] == nil {
					sizes[name] = &directorySize{name: name}
				}
				sizes[name].files++
				sizes[name].bytes += size
			}
			return nil
		})
		if err != nil {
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
		described = append(described, fmt.Sprintf("%s (%d files, %d MiB)", size.name, size.files, size.bytes>>20))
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

// skipped reports whether a scan would not list a directory below a root.
func (s *scanner) skipped(logical, physical string) bool {
	if excludedRoot(s.options, logical) || excludedRoot(s.options, physical) || filepath.Base(logical) == ".git" {
		return true
	}
	if _, descend := s.selects(logical); !descend {
		return true
	}
	if s.namedByFilter(logical) {
		return false
	}
	if hiddenDirectory(logical) {
		return true
	}
	opened, err := os.OpenRoot(physical)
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
