package cgotools

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/safefs"
)

const maxGeneratedInputs = 512 << 10

var errCompilerWorkRetired = errors.New("compiler work directory was retired")

type compilerWorkFile struct {
	Name    string // relative to the session's GOTMPDIR
	Data    []byte
	Present bool
	ModTime time.Time `json:",omitzero"`
}

func compilerWorkDir(journal string) string { return filepath.Join(filepath.Dir(journal), "work") }

func goWorkPath(name string) (string, bool) {
	if !filepath.IsLocal(name) || filepath.Clean(name) != name {
		return "", false
	}
	base, _, nested := strings.Cut(name, string(filepath.Separator))
	number, prefix := strings.CutPrefix(base, "go-build")
	_, err := strconv.ParseUint(number, 10, 32)
	return base, nested && prefix && err == nil
}

func readCompilerWorkFile(ctx context.Context, root *os.Root, name string) (compilerWorkFile, error) {
	data, info, err := safefs.ReadFile(ctx, root, name, maxGeneratedInputs)
	if errors.Is(err, os.ErrNotExist) {
		return compilerWorkFile{Name: name}, nil
	}
	if err != nil {
		return compilerWorkFile{}, err
	}
	return compilerWorkFile{Name: name, Data: data, Present: true, ModTime: info.ModTime()}, nil
}

func (c *compilerCall) observeDependencies(ctx context.Context, workDir string, selected []string) (resultErr error) {
	var work *os.Root
	defer func() {
		if work != nil {
			resultErr = errors.Join(resultErr, work.Close())
		}
	}()
	var generatedBytes int
	for _, path := range selected {
		name, relErr := filepath.Rel(workDir, path)
		if _, generated := goWorkPath(name); generated && relErr == nil && workDir != "" {
			if work == nil {
				var err error
				work, err = safefs.OpenRoot(workDir)
				if err != nil {
					return err
				}
			}
			file, err := readCompilerWorkFile(ctx, work, name)
			if err != nil {
				return err
			}
			generatedBytes += len(file.Data)
			if generatedBytes > maxGeneratedInputs {
				return errors.New("generated cgo inputs exceed their limit")
			}
			c.Generated = append(c.Generated, file)
			continue
		}
		file, err := observeCompilerFile(ctx, path)
		if err != nil {
			return err
		}
		c.Dependencies = append(c.Dependencies, file)
	}
	return nil
}

func workFilesCurrent(ctx context.Context, workDir string, files []compilerWorkFile) (current bool) {
	if len(files) == 0 {
		return true
	}
	root, err := safefs.OpenRoot(workDir)
	if err != nil {
		return false
	}
	defer func() { current = root.Close() == nil && current }()
	for _, file := range files {
		if _, ok := goWorkPath(file.Name); !ok {
			return false
		}
		actual, err := readCompilerWorkFile(ctx, root, file.Name)
		if err != nil || actual.Present != file.Present || !bytes.Equal(actual.Data, file.Data) ||
			!file.ModTime.IsZero() && !file.ModTime.Equal(actual.ModTime) {
			return false
		}
	}
	return true
}

// restoreCompilerWork recreates recorded inputs at the exact paths seen by
// the compiler, under the session's private GOTMPDIR. Existing directories
// still belong to Go. The replay verifies their contents without writing to
// them, and cleans up only directories that it created itself.
func restoreCompilerWork(workDir string, files []compilerWorkFile, directories ...string) (_ func() error, resultErr error) {
	root, err := safefs.OpenRoot(workDir)
	if err != nil {
		return nil, err
	}
	// A nil identity means the replay created this directory.
	builds := make(map[string]os.FileInfo)
	cleanup := func() (err error) {
		for dir, live := range builds {
			if live == nil {
				err = errors.Join(err, root.RemoveAll(dir))
				continue
			}
			current, statErr := root.Stat(dir)
			switch {
			case errors.Is(statErr, os.ErrNotExist):
				err = errors.Join(err, errCompilerWorkRetired)
			case statErr != nil:
				err = errors.Join(err, statErr)
			case !os.SameFile(live, current):
				err = errors.Join(err, safefs.ErrChanged)
			}
		}
		return errors.Join(err, root.Close())
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, cleanup())
		}
	}()
	ensure := func(name string) (bool, error) {
		dir, ok := goWorkPath(name)
		if !ok {
			return false, errors.New("invalid generated cgo input path")
		}
		if live, seen := builds[dir]; seen {
			return live == nil, nil
		}
		if err := root.Mkdir(dir, 0o700); err == nil {
			builds[dir] = nil
			return true, nil
		} else if !errors.Is(err, os.ErrExist) {
			return false, err
		}
		live, err := root.Stat(dir)
		if errors.Is(err, os.ErrNotExist) {
			return false, errCompilerWorkRetired
		}
		if err != nil {
			return false, err
		}
		if !live.IsDir() {
			return false, safefs.ErrChanged
		}
		builds[dir] = live
		return false, nil
	}
	for _, directory := range directories {
		own, err := ensure(directory)
		if err != nil {
			return nil, err
		}
		if own {
			if err := root.MkdirAll(directory, 0o700); err != nil {
				return nil, err
			}
		}
	}
	for _, file := range files {
		own, err := ensure(file.Name)
		if err != nil {
			return nil, err
		}
		if own && file.Present {
			if err := writeCompilerWorkFile(root, file); err != nil {
				return nil, err
			}
		}
	}
	return cleanup, nil
}

func writeCompilerWorkFile(root *os.Root, file compilerWorkFile) error {
	if err := root.MkdirAll(filepath.Dir(file.Name), 0o700); err != nil {
		return err
	}
	output, err := root.OpenFile(file.Name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = output.Write(file.Data)
	if err := errors.Join(err, output.Close()); err != nil {
		return err
	}
	if !file.ModTime.IsZero() {
		return root.Chtimes(file.Name, file.ModTime, file.ModTime)
	}
	return nil
}
