package manager

import (
	"context"
	"errors"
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
func waitSuccessorPublication(ctx context.Context, identity contract.Identity) (resultErr error) {
	directory := os.Getenv(successorPublicationBarrier)
	if directory == "" {
		return nil
	}
	marker, err := os.CreateTemp(directory, ".reached-")
	if err != nil {
		return fmt.Errorf("create successor publication barrier: %w", err)
	}
	defer func() {
		// The original name is absent after the successful rename.
		if err := os.Remove(marker.Name()); err != nil && !errors.Is(err, os.ErrNotExist) { // #nosec G703 -- This name came from CreateTemp in the harness-selected directory.
			resultErr = errors.Join(resultErr, fmt.Errorf("remove successor barrier staging file: %w", err))
		}
	}()
	_, writeErr := fmt.Fprintf(marker, "%s %d %d\n", identity.ContextID, identity.Generation, identity.BackendEpoch)
	if err := errors.Join(writeErr, marker.Close()); err != nil {
		return fmt.Errorf("write successor publication barrier: %w", err)
	}
	if err = os.Rename(marker.Name(), filepath.Join(directory, "reached")); err != nil { // #nosec G703 -- The test harness explicitly selects its private barrier directory.
		return fmt.Errorf("publish successor publication barrier: %w", err)
	}
	defer func() {
		if err := os.Remove(filepath.Join(directory, "reached")); err != nil { // #nosec G703 -- The test harness explicitly selects its private barrier directory.
			resultErr = errors.Join(resultErr, fmt.Errorf("remove successor publication barrier: %w", err))
		}
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(filepath.Join(directory, "release")); err == nil { // #nosec G703 -- Read only the release marker in the harness-selected directory.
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
