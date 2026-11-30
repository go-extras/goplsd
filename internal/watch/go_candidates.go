package watch

import (
	"errors"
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
		found, err := hasGoSource(base.root, name)
		if err != nil {
			return nil, failure(contract.CodeUnavailableRoot, err)
		}
		if found {
			providers = append(providers, path)
		}
	}
	return providers, nil
}

func hasGoSource(base *os.Root, name string) (_ bool, resultErr error) {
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
	found := false
	if err := readDirectory(directory, func(entry fs.DirEntry) error {
		if found || entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
			return nil
		}
		// Go checks the presence of source before it applies build constraints.
		if entry.Type().IsRegular() {
			found = true
			return nil
		}
		actual, err := base.Stat(filepath.Join(name, entry.Name()))
		if err == nil {
			found = actual.Mode().IsRegular()
		}
		return err
	}); err != nil {
		return false, err
	}
	after, err := base.Stat(name)
	if err != nil || !os.SameFile(opened, after) {
		return false, failure(contract.CodeNotReady, err)
	}
	return found, nil
}
