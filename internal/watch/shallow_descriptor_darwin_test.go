package watch

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/go-extras/goplsd/internal/contract"
)

const descriptorTestRoot = "GOPLSD_TEST_SHALLOW_DESCRIPTOR_ROOT"

func TestShallowScanFitsDescriptorBudget(t *testing.T) {
	const count = 288
	root := os.Getenv(descriptorTestRoot)
	child := root != ""
	if !child {
		root = parallelReuseTempDir(t)
		for i := range count {
			dir := filepath.Join(root, fmt.Sprintf("package-%03d", i))
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(dir, "source.go"), "package fixture\n")
		}
		write(t, filepath.Join(root, "package-000", ".config"), "explicit input\n")
	}
	options := Options{
		// This root is also an anchor for an explicit input. Hidden inputs
		// still need their own scan even when they lie in a shallow root.
		Files:    []string{filepath.Join(root, "package-000", ".config")},
		MaxFiles: count + 1, MaxBytes: 1 << 20, MaxRegistrations: 1,
	}
	for i := range count {
		options.ShallowRoots = append(options.ShallowRoots, filepath.Join(root, fmt.Sprintf("package-%03d", i)))
	}
	options, err := Pin(options)
	if err != nil {
		t.Fatal(err)
	}
	first := options.ShallowRoots[0]
	if same, checked := sameDirectRoot(first, options.bindings[first].info); !checked || !same {
		t.Skip("direct root validation unavailable")
	}
	if options.bindings[first].incarnation == "" {
		t.Skip("directory incarnation unavailable")
	}
	if child {
		var limit unix.Rlimit
		if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
			t.Fatal(err)
		}
		limit.Cur = min(limit.Cur, 128)
		if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := Scan(t.Context(), options)
	if err != nil {
		t.Fatalf("scan %d shallow roots: %v", count, err)
	}
	if len(snapshot.Roots) != count || len(snapshot.Entries) != count+1 {
		t.Fatalf("incomplete inventory: %d roots, %d entries", len(snapshot.Roots), len(snapshot.Entries))
	}
	if child {
		fmt.Println("revision", snapshot.Revision)
		return
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// The lowered descriptor limit applies only to our test process.
	// #nosec G204 -- executable is the current owned test binary.
	command := exec.CommandContext(t.Context(), executable, "-test.run=^TestShallowScanFitsDescriptorBudget$")
	command.Env = append(os.Environ(), descriptorTestRoot+"="+root)
	output, err := command.CombinedOutput()
	if err != nil || !bytes.Contains(output, []byte("revision "+snapshot.Revision)) {
		t.Fatalf("limited scan must return the same revision: %v\n%s", err, output)
	}
}

func TestShallowScanRejectsMismatchedIncarnation(t *testing.T) {
	root := parallelReuseTempDir(t)
	write(t, filepath.Join(root, "source.go"), "package fixture\n")
	options, err := Pin(Options{
		ShallowRoots: []string{root}, MaxFiles: 2, MaxBytes: 1024, MaxRegistrations: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	binding := options.bindings[root]
	if binding.incarnation == "" {
		t.Skip("directory incarnation unavailable")
	}
	before, err := Scan(t.Context(), options)
	if err != nil || len(before.Entries) != 1 {
		t.Fatalf("initial shallow scan: %v", err)
	}
	// Keep the same path and file information to model an inode that the
	// filesystem reused for a directory with a different creation time.
	binding.incarnation += "-previous"
	options.bindings[root] = binding
	_, err = Scan(t.Context(), options)
	assertCode(t, err, contract.CodeUnavailableRoot)
}
