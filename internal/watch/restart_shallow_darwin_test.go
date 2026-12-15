package watch

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestRestartShallowDigestProof(t *testing.T) {
	root := parallelReuseTempDir(t)
	path := filepath.Join(root, "f.go")
	write(t, path, "package p\n")
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	options := Options{ShallowRoots: []string{root}, MaxFiles: 50, MaxBytes: 1 << 20, MaxRegistrations: 1}
	options, err := Pin(options)
	if err != nil {
		t.Fatal(err)
	}
	scope := options.RestartShallowScope()
	if scope == ([32]byte{}) {
		t.Skip("APFS boot and volume identities are required for this test")
	}
	original, err := Scan(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	if original.Entries[path].ReuseIdentity == ([reuseIdentitySize]byte{}) {
		t.Fatal("APFS generation is required for this diagnostic")
	}
	unchanged, err := ScanWithRestartShallowDigests(t.Context(), options, original.Entries, scope)
	if err != nil || unchanged.Revision != original.Revision || unchanged.HashedBytes != 0 || unchanged.ReusedBytes == 0 {
		t.Fatalf("stable input did not reuse its digest: %+v %v", unchanged, err)
	}
	differentScope := scope
	differentScope[0] ^= 0x80
	unseeded, err := ScanWithRestartShallowDigests(t.Context(), options, original.Entries, differentScope)
	if err != nil || unseeded.Revision != original.Revision || unseeded.HashedBytes == 0 || unseeded.ReusedBytes != 0 {
		t.Fatalf("another mount scope reused data: %+v %v", unseeded, err)
	}

	// #nosec G304 -- The test created path inside its temporary fixture.
	mappedFile, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := mappedFile.Close(); err != nil {
			t.Error(err)
		}
	})
	mapping, err := unix.Mmap(int(mappedFile.Fd()), 0, len("package p\n"), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	mapping[len("package ")] = 'm'
	mapped, err := ScanWithRestartShallowDigests(t.Context(), options, original.Entries, scope)
	unmapErr := unix.Munmap(mapping)
	if err != nil || unmapErr != nil || mapped.Entries[path].Digest != sha256.Sum256([]byte("package m\n")) || mapped.HashedBytes == 0 {
		t.Fatalf("a mapped write kept the old digest: %+v %v (unmap: %v)", mapped, err, unmapErr)
	}
	write(t, path, "package q\n")
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	changed, err := ScanWithRestartShallowDigests(t.Context(), options, original.Entries, scope)
	if err != nil || changed.Entries[path].Digest != sha256.Sum256([]byte("package q\n")) || changed.HashedBytes == 0 {
		t.Fatalf("same-stat edit kept the old digest: %+v %v", changed, err)
	}
}
