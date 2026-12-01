package watch

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/safefs"
)

func (s *scanner) goProviders(roots map[string]scanRoot) ([]string, error) {
	var providers []string
	for _, path := range s.options.GoCandidates {
		if err := s.ctx.Err(); err != nil {
			return nil, failure(contextCode(err), err)
		}
		path = filepath.Clean(path)
		basePath := s.options.configurationBases[path]
		base := roots[basePath]
		name, err := filepath.Rel(basePath, path)
		if err != nil {
			return nil, failure(contract.CodeInvalidConfiguration, err)
		}
		if excludedRoot(s.options, path) || excludedRoot(s.options, filepath.Join(base.physical, name)) {
			return nil, failure(contract.CodePermissionDenied, nil)
		}
		if s.journal != nil {
			s.watchDirectoriesThrough(base, name)
		}
		found, err := hasGoSource(s.ctx, base.root, name, s.journal)
		if err != nil {
			if s.ctx.Err() != nil {
				return nil, failure(contextCode(s.ctx.Err()), err)
			}
			return nil, failure(contract.CodeUnavailableRoot, err)
		}
		if found {
			providers = append(providers, path)
		}
	}
	return providers, nil
}

// Every existing ancestor must be watched. A missing component is covered by
// its immediate parent's watch, starting with the already watched base.
func (s *scanner) watchDirectoriesThrough(base scanRoot, name string) {
	if name == "." {
		return
	}
	relative := ""
	for component := range strings.SplitSeq(name, string(filepath.Separator)) {
		relative = filepath.Join(relative, component)
		info, err := base.root.Lstat(relative)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return
		}
		if err != nil || info.Mode()&fs.ModeSymlink != 0 {
			s.journal.invalidate()
			return
		}
		if !info.IsDir() {
			return
		}
		s.journal.watchDirectory(filepath.Join(base.physical, relative))
	}
}

func hasGoSource(ctx context.Context, base *os.Root, name string, journal *platformSnapshotJournal) (_ bool, resultErr error) {
	info, err := base.Stat(name)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return false, nil
	}
	if err != nil || !info.IsDir() {
		return false, err
	}
	directory, opened, err := safefs.OpenDirectory(base, name)
	if err != nil {
		return false, err
	}
	defer func() { resultErr = errors.Join(resultErr, directory.Close()) }()
	if !os.SameFile(info, opened) {
		return false, failure(contract.CodeNotReady, nil)
	}
	found, err := findGoSource(ctx, base, name, directory, journal)
	if err != nil {
		return false, err
	}
	after, err := base.Stat(name)
	if err != nil || !os.SameFile(opened, after) {
		return false, failure(contract.CodeNotReady, err)
	}
	return found, nil
}

func findGoSource(ctx context.Context, base *os.Root, name string, directory *os.Root, journal *platformSnapshotJournal) (_ bool, resultErr error) {
	file, err := directory.Open(".")
	if err != nil {
		return false, err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	var statErr error
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		entries, readErr := file.ReadDir(128)
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
				continue
			}
			// Go checks for source files before applying build constraints.
			if entry.Type().IsRegular() {
				return true, nil
			}
			if journal != nil && entry.Type()&fs.ModeSymlink != 0 {
				journal.invalidate()
			}
			actual, err := base.Stat(filepath.Join(name, entry.Name()))
			if err == nil && actual.Mode().IsRegular() {
				return true, nil
			}
			if statErr == nil {
				statErr = err
			}
		}
		if errors.Is(readErr, io.EOF) {
			return false, statErr
		}
		if readErr != nil {
			return false, readErr
		}
	}
}
