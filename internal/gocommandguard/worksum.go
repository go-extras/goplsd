// Package gocommandguard protects source files from Go command side effects.
package gocommandguard

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/go-extras/goplsd/internal/localipc"
	"github.com/go-extras/goplsd/internal/safefs"
)

const ChecksumLimit = 16 << 20

// WorkspaceChecksumOverlay prevents the workspace exception to -mod=readonly
// from modifying go.work.sum. A missing sum is represented by an empty overlay,
// so Go refuses a needed update instead of creating the source file. An empty
// runtimeDir creates an owned private temporary directory for resolver queries.
func WorkspaceChecksumOverlay(ctx context.Context, runtimeDir string, environment []string) (_ string, cleanup func() error, resultErr error) {
	work := ""
	for _, item := range environment {
		if key, value, ok := strings.Cut(item, "="); ok && (key == "GOWORK" || runtime.GOOS == "windows" && strings.EqualFold(key, "GOWORK")) {
			work = value
		}
	}
	if work == "" || work == "off" {
		return "", func() error { return nil }, nil
	}
	if !filepath.IsAbs(work) {
		return "", nil, errors.New("workspace selection must be absolute")
	}
	root, err := safefs.OpenRoot(filepath.Dir(work))
	if err != nil {
		return "", nil, err
	}
	content, _, readErr := safefs.ReadFile(ctx, root, filepath.Base(work)+".sum", ChecksumLimit)
	closeErr := root.Close()
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) || closeErr != nil {
		return "", nil, errors.Join(readErr, closeErr)
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	var dir string
	if runtimeDir == "" {
		dir, err = privateTempDir()
	} else {
		dir, err = localipc.TempDir(runtimeDir, "load-")
	}
	if err != nil {
		return "", nil, err
	}
	cleanup = func() error { return os.RemoveAll(dir) }
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, cleanup())
		}
	}()
	if err := localipc.Prepare(dir); err != nil {
		return "", cleanup, err
	}
	copyPath := filepath.Join(dir, "work.sum")
	if err := writePrivate(copyPath, content); err != nil {
		return "", cleanup, err
	}
	data, err := json.Marshal(struct{ Replace map[string]string }{map[string]string{work + ".sum": copyPath}})
	if err != nil {
		return "", cleanup, err
	}
	path := filepath.Join(dir, "overlay.json")
	if err := writePrivate(path, data); err != nil {
		return "", cleanup, err
	}
	return path, cleanup, nil
}

func writePrivate(path string, content []byte) error {
	// #nosec G703 -- Both files are children of this operation's fresh private
	// directory; no caller-supplied destination is used for a source write.
	if err := os.WriteFile(path, content, 0o600); err != nil {
		return err
	}
	return localipc.SecureFile(path)
}
