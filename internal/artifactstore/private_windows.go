package artifactstore

import (
	"os"

	"github.com/go-extras/goplsd/internal/ownerfs"
)

func checkPrivateDirectory(dir string) error {
	return ownerfs.Check(dir, ownerfs.Directory)
}

// openPrivateFile creates the file with an owner-only DACL, or opens an
// existing one whose owner and DACL are still private.
func openPrivateFile(path string) (*os.File, error) {
	return ownerfs.Open(path, os.O_RDWR|os.O_CREATE)
}
