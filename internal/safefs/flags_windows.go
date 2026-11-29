package safefs

import (
	"errors"
	"os"
)

// Windows Root operations reject reserved device paths. Ordinary filesystem
// FIFOs do not exist there; descriptor type is still checked before any read.
const nonblockingReadFlag = 0

func retainRoot(original *os.Root) (*os.Root, error) {
	// Top-level os.OpenRoot uses a handle without FILE_SHARE_DELETE. A child
	// root is opened relative to that descriptor with read/write/delete sharing,
	// so retaining it cannot deny a worktree rename during an inventory scan.
	root, openErr := original.OpenRoot(".")
	closeErr := original.Close()
	if err := errors.Join(openErr, closeErr); err != nil {
		if root != nil {
			err = errors.Join(err, root.Close())
		}
		return nil, err
	}
	return root, nil
}
