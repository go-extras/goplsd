//go:build goplsd_backend_qualification && !windows

package cache

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestGoplsdChecksumFIFORefusedWithoutWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "go.work.sum")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := privateWorkspaceChecksum(path); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("FIFO checksum accepted")
		}
	case <-time.After(time.Second):
		t.Fatal("checksum open blocked on FIFO without writer")
	}
}
