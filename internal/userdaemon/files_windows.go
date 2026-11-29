package userdaemon

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"

	"github.com/go-extras/goplsd/internal/localipc"
	"github.com/go-extras/goplsd/internal/ownerfs"
)

func currentOwner() (string, error) {
	sid, err := ownerfs.CurrentSID()
	if err != nil {
		return "", err
	}
	return sid.String(), nil
}
func prepareParent(path string) error { return localipc.Prepare(path) }
func checkFile(path string) error {
	if err := prepareParent(filepath.Dir(path)); err != nil {
		return err
	}
	return ownerfs.Check(path, ownerfs.File)
}
func createPrivate(path string) (*os.File, error) {
	return ownerfs.Open(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
}
func replaceFile(source, destination string) error {
	from, err := windows.UTF16PtrFromString(source)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(destination)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}
func executableMode(path string) error { return ownerfs.Check(path, ownerfs.File) }
func syncParent(string) error          { return nil }
