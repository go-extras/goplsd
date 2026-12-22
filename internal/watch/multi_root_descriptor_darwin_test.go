package watch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/go-extras/goplsd/internal/contract"
)

// Reproduce the overlap between a new editor and the other editors' polls.
// Set the file limit only in the child running this test.
func TestConcurrentMultiRootScanFitsDescriptorBudget(t *testing.T) {
	const child = "GOPLSD_TEST_MULTI_ROOT_SCAN"
	if os.Getenv(child) != "1" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		// #nosec G204 -- only re-execute the current test binary.
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestConcurrentMultiRootScanFitsDescriptorBudget$")
		cmd.Env = append(os.Environ(), child+"=1", "GOMAXPROCS=4")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("limited scans: %v\n%s", err, output)
		}
		return
	}

	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	limit.Cur = min(limit.Cur, 128)
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}

	root := parallelReuseTempDir(t)
	opts := testOptions(root)
	for i := range 35 {
		dir := filepath.Join(root, fmt.Sprintf("module-%02d", i))
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, "go.mod"), "module example.com/m\n")
		opts.Roots = append(opts.Roots, dir)
	}
	pinned, err := Pin(opts)
	if err != nil {
		t.Fatal(err)
	}
	want, err := Scan(t.Context(), pinned)
	if err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	var failures [10]error
	start := make(chan struct{})
	for i := range failures {
		group.Go(func() {
			<-start
			got, err := Scan(t.Context(), pinned)
			if err != nil {
				failures[i] = fmt.Errorf("scan %d: %w", i, err)
			} else if got.Revision != want.Revision || len(got.Roots) != 36 {
				failures[i] = fmt.Errorf("scan %d: got revision %s with %d roots, want %s with 36", i, got.Revision, len(got.Roots), want.Revision)
			}
		})
	}
	close(start)
	group.Wait()
	if err := errors.Join(failures[:]...); err != nil {
		t.Fatal(err)
	}
}

// Waiting does not hold a partial reservation. A canceled or stale
// inventory must leave every slot available to the next caller.
func TestMultiRootScanReleasesBudget(t *testing.T) {
	dir := parallelReuseTempDir(t)
	nested := filepath.Join(dir, "nested")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	options := testOptions(dir)
	options.Roots = append(options.Roots, nested)
	options, err := Pin(options)
	if err != nil {
		t.Fatal(err)
	}

	slots, capacity := multiRootBudget()
	func() {
		if !slots.TryAcquire(capacity) {
			t.Fatal("previous scan retained a reservation")
		}
		defer slots.Release(capacity)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		release, err := reserveScanRoots(ctx, options)
		if release != nil {
			release()
			t.Fatal("canceled caller acquired a reservation")
		}
		assertCode(t, err, contract.CodeCancelled)
		// A single directory can still be scanned while a wide walk runs.
		independent, err := Pin(testOptions(dir))
		if err != nil {
			t.Fatal(err)
		}
		if release, err := reserveScanRoots(ctx, independent); err != nil || release != nil {
			t.Fatal("single-root scan depended on the multi-root budget")
		}
	}()
	if err := os.Rename(nested, nested+"-moved"); err != nil {
		t.Fatal(err)
	}
	_, err = Scan(t.Context(), options)
	assertCode(t, err, contract.CodeUnavailableRoot)
	if !slots.TryAcquire(capacity) {
		t.Fatal("failed scan retained a reservation")
	}
	slots.Release(capacity)
}
