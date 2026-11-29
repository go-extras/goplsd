package gocommandguard

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"

	"github.com/go-extras/goplsd/internal/ownerfs"
)

func privateTempDir() (string, error) {
	parent, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		return "", err
	}
	for range 32 {
		path := filepath.Join(parent, "gpc-"+rand.Text())
		if err := ownerfs.Mkdir(path); errors.Is(err, os.ErrExist) {
			continue
		} else if err != nil {
			return "", err
		}
		return path, nil
	}
	return "", errors.New("cannot allocate private checksum directory")
}
