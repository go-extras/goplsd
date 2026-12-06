package userdaemon

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

const downloadQuarantine = "com.apple.quarantine"

func copyDownloadQuarantine(source, destination *os.File) error {
	// This attribute is normally a short flags/time/agent record. Bound the
	// read and refuse errors rather than silently dropping downloaded-code
	// policy. Other attributes, including unrelated Finder data, are not copied.
	value := make([]byte, 64<<10)
	size, err := unix.Fgetxattr(int(source.Fd()), downloadQuarantine, value)
	if errors.Is(err, unix.ENOATTR) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read source download quarantine: %w", err)
	}
	if err := unix.Fsetxattr(int(destination.Fd()), downloadQuarantine, value[:size], 0); err != nil {
		return fmt.Errorf("preserve installed download quarantine: %w", err)
	}
	return nil
}
