package watch

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

func directoryIdentity(root *os.Root, _ fs.FileInfo) (_ string, err error) {
	file, err := root.Open(".")
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	raw, err := file.SyscallConn()
	if err != nil {
		return "", err
	}
	var info syscall.ByHandleFileInformation
	var statErr error
	err = raw.Control(func(handle uintptr) {
		statErr = syscall.GetFileInformationByHandle(syscall.Handle(handle), &info)
	})
	if err := errors.Join(err, statErr); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x:%x:%x:%x:%x", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow, info.CreationTime.HighDateTime, info.CreationTime.LowDateTime), nil
}
