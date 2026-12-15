package cgotools

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-extras/goplsd/internal/safefs"
)

func compilerPreambleDir(workDir string) string { return filepath.Join(workDir, "preambles") }

// Only a preamble in the session's private temporary directory can be
// restored at its original path. cmd/cgo reserves the stem before writing
// the source. Keep that reservation during replay as well.
func restoreCompilerPreamble(ctx context.Context, workDir, source string, input []byte, modTime time.Time) (func() error, error) {
	dir := compilerPreambleDir(workDir)
	name := filepath.Base(source)
	stem, hasExtension := strings.CutSuffix(name, ".c")
	if filepath.Dir(source) != dir || !hasExtension || !strings.HasPrefix(stem, "cgo-gcc-input-") {
		return nil, errors.New("invalid cgo preamble path")
	}
	root, err := safefs.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	verify := func() error {
		data, info, err := safefs.ReadFile(ctx, root, name, maxPreamble)
		if err == nil && (!bytes.Equal(data, input) || !modTime.IsZero() && !modTime.Equal(info.ModTime())) {
			err = safefs.ErrChanged
		}
		return err
	}
	reservation, err := root.OpenFile(stem, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		if err := verify(); err != nil {
			return nil, errors.Join(err, root.Close())
		}
		return func() error { return errors.Join(verify(), root.Close()) }, nil
	}
	if err != nil {
		return nil, errors.Join(err, root.Close())
	}
	if err := reservation.Close(); err != nil {
		return nil, errors.Join(err, root.Remove(stem), root.Close())
	}
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, errors.Join(err, root.Remove(stem), root.Close())
	}
	cleanup := func() error { return errors.Join(root.Remove(name), root.Remove(stem), root.Close()) }
	_, err = file.Write(input)
	if err := errors.Join(err, file.Close()); err != nil {
		return nil, errors.Join(err, cleanup())
	}
	if !modTime.IsZero() {
		if err := root.Chtimes(name, modTime, modTime); err != nil {
			return nil, errors.Join(err, cleanup())
		}
	}
	return func() error { return errors.Join(verify(), cleanup()) }, nil
}
