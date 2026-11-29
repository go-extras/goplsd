package supervisor

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/localipc"
)

// workspaceChecksumOverlay prevents Go's workspace-mode exception to
// -mod=readonly from updating go.work.sum during the validation query.
func workspaceChecksumOverlay(runtimeDir string, environment []string) (_ string, cleanup func() error, resultErr error) {
	work := ""
	for _, item := range environment {
		if key, value, ok := strings.Cut(item, "="); ok && key == "GOWORK" {
			work = value
		}
	}
	if work == "" || work == "off" {
		return "", func() error { return nil }, nil
	}
	if !filepath.IsAbs(work) {
		return "", nil, failure(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
	}
	sum := work + ".sum"
	var content []byte
	// #nosec G304 G703 -- The resolved effective GOWORK supplies this exact
	// checksum path. This bounded read is never an authority to write it.
	file, err := os.Open(sum)
	if err == nil {
		info, statErr := file.Stat()
		if statErr != nil || !info.Mode().IsRegular() || info.Size() > 16<<20 {
			return "", nil, errors.Join(statErr, file.Close(), errors.New("invalid workspace checksum file"))
		}
		var readErr error
		content, readErr = io.ReadAll(io.LimitReader(file, (16<<20)+1))
		if err := errors.Join(readErr, file.Close()); err != nil {
			return "", nil, err
		}
		if len(content) > 16<<20 {
			return "", nil, failure(contract.CodeResourceExhausted, contract.Identity{}, nil)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", nil, err
	}
	dir, err := localipc.TempDir(runtimeDir, "load-")
	if err != nil {
		return "", nil, err
	}
	cleanup = func() error { return os.RemoveAll(dir) }
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, cleanup())
		}
	}()
	copyPath := filepath.Join(dir, "work.sum")
	if err := os.WriteFile(copyPath, content, 0o600); err != nil {
		return "", cleanup, err
	}
	if err := localipc.SecureFile(copyPath); err != nil {
		return "", cleanup, err
	}
	data, err := json.Marshal(struct{ Replace map[string]string }{map[string]string{sum: copyPath}})
	if err != nil {
		return "", cleanup, err
	}
	path := filepath.Join(dir, "overlay.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", cleanup, err
	}
	if err := localipc.SecureFile(path); err != nil {
		return "", cleanup, err
	}
	return path, cleanup, nil
}
