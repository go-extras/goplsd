package service

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"unsafe"

	"golang.org/x/sys/windows"
)

var getMappedFileName = windows.NewLazySystemDLL("kernel32.dll").NewProc("K32GetMappedFileNameW")

// openRunningExecutable opens the image this process runs. Windows does not
// let an upgrade overwrite a running executable, only rename it, and
// os.Executable keeps reporting the old path, where the new build may now
// be. The name of the file that maps the program text follows the rename,
// so the image is opened through that name. os.Open does not share delete
// access, so the open file cannot be renamed again while it is digested;
// reading the name once more confirms that the file opened is the image.
func openRunningExecutable() (_ *os.File, err error) {
	name, err := mappedImageName()
	if err != nil {
		return nil, err
	}
	// The name is a device path, such as \Device\HarddiskVolume3\goplsd.exe,
	// which the GLOBALROOT prefix makes openable.
	file, err := os.Open(`\\?\GLOBALROOT` + name) // #nosec G304 -- the running program's own image.
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errUnidentifiedExecutable, err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, file.Close())
		}
	}()
	again, err := mappedImageName()
	if err != nil {
		return nil, err
	}
	if again != name {
		return nil, fmt.Errorf("%w: the running program was renamed while it was opened", errUnidentifiedExecutable)
	}
	return file, nil
}

// mappedImageName returns the device path of the file that maps the
// program text.
func mappedImageName() (string, error) {
	anchor := reflect.ValueOf(mappedImageName).Pointer()
	buffer := make([]uint16, windows.MAX_LONG_PATH)
	// #nosec G103 -- the call fills buffer, which outlives it.
	n, _, errno := getMappedFileName.Call(uintptr(windows.CurrentProcess()), anchor,
		uintptr(unsafe.Pointer(&buffer[0])), uintptr(len(buffer)))
	if n == 0 {
		return "", fmt.Errorf("%w: GetMappedFileName: %w", errUnidentifiedExecutable, errno)
	}
	if int(n) >= len(buffer) {
		return "", fmt.Errorf("%w: the image name is too long", errUnidentifiedExecutable)
	}
	return windows.UTF16ToString(buffer[:n]), nil
}
