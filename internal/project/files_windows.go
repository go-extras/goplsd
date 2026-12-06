package project

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"

	"github.com/go-extras/goplsd/internal/ownerfs"
)

func platformSupported() bool { return true }

func mkdirPrivate(path string) error     { return ownerfs.Mkdir(path) }
func privateDirectory(path string) error { return ownerfs.Check(path, ownerfs.Directory) }
func privateOpenedFile(file *os.File) error {
	return ownerfs.CheckHandle(windows.Handle(file.Fd()), ownerfs.File)
}
func materializeInfo(root *os.Root, name string, _ fs.FileInfo) (fs.FileInfo, error) {
	// os.Stat resolves IDs lazily through a share-denying handle. A shared
	// native handle freezes the ID even while another process owns the lock.
	return ownerfs.Stat(filepath.Join(root.Name(), name), ownerfs.File)
}
func openFile(root *os.Root, name string, flags int) (*os.File, error) {
	return ownerfs.Open(filepath.Join(root.Name(), name), flags)
}
func replaceState(root *os.Root, name string) error {
	from, err := windows.UTF16PtrFromString(filepath.Join(root.Name(), name))
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(filepath.Join(root.Name(), "registry.json"))
	if err != nil {
		return err
	}
	return windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

func privateInfo(info fs.FileInfo, directory bool) error {
	if info.Mode()&os.ModeSymlink != 0 || directory != info.IsDir() || !directory && !info.Mode().IsRegular() {
		return errors.New("configuration path has an unexpected type")
	}
	return nil
}

func syncDirectory(*os.Root) error { return nil }
