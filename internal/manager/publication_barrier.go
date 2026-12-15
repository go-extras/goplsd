package manager

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
)

const successorPublicationBarrier = "GOPLSD_TEST_SUCCESSOR_PUBLICATION_BARRIER"

// waitSuccessorPublication is a one-shot acceptance barrier. It is inactive
// unless the test harness explicitly supplies a private directory. The marker
// is published only after the reconciler validates the new generation, while
// the manager still exposes the predecessor. The harness kills the daemon at
// this point; release exists only to let a test finish without killing it.
func waitSuccessorPublication(ctx context.Context, identity contract.Identity) error {
	directory := os.Getenv(successorPublicationBarrier)
	if directory == "" {
		return nil
	}
	marker, err := os.CreateTemp(directory, ".reached-")
	if err != nil {
		return fmt.Errorf("create successor publication barrier: %w", err)
	}
	defer os.Remove(marker.Name())
	if _, err = fmt.Fprintf(marker, "%s %d %d\n", identity.ContextID, identity.Generation, identity.BackendEpoch); err != nil {
		marker.Close()
		return fmt.Errorf("write successor publication barrier: %w", err)
	}
	if err = marker.Close(); err != nil {
		return fmt.Errorf("close successor publication barrier: %w", err)
	}
	if err = os.Rename(marker.Name(), filepath.Join(directory, "reached")); err != nil {
		return fmt.Errorf("publish successor publication barrier: %w", err)
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(filepath.Join(directory, "release")); err == nil {
			return nil
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("check successor publication barrier: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
