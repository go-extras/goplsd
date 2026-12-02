package watch

import (
	"context"
	"crypto/sha256"
	"math"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSDKProofRevalidatesContentAndAccess(t *testing.T) {
	file := filepath.Join(t.TempDir(), "tool")
	data := []byte("original bytes")
	put := func(p string, b []byte) {
		t.Helper()
		if err := os.WriteFile(p, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	put(file, data)
	ctx := t.Context()
	const limit = 1024
	digest, proof, err := ProveFileDigest(ctx, file, limit)
	if err != nil || digest != sha256.Sum256(data) {
		t.Fatalf("capture: %v", err)
	}
	if proof == (FileDigestProof{}) {
		t.Skip("no supported file generation")
	}
	if !proof.Matches(ctx, file, limit) {
		t.Fatal("unchanged readable file lost proof")
	}
	if proof.Matches(ctx, file, 1) || proof.Matches(ctx, file, math.MaxInt64) {
		t.Fatal("size limit ignored")
	}
	canceled, stop := context.WithCancel(ctx)
	stop()
	if proof.Matches(canceled, file, limit) {
		t.Fatal("canceled proof accepted")
	}
	stat, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0000); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 && proof.Matches(ctx, file, limit) {
		t.Fatal("unreadable file accepted")
	}
	if err := os.Chmod(file, 0600); err != nil {
		t.Fatal(err)
	}
	// #nosec G304 -- file belongs to this test under t.TempDir and is opened writable for mmap.
	handle, err := os.OpenFile(file, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	buf, err := unix.Mmap(int(handle.Fd()), 0, len(data), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	buf[0] = 'O'
	mapped := proof.Matches(ctx, file, limit)
	mappedDigest, underMap, hashErr := ProveFileDigest(ctx, file, limit)
	if err := unix.Munmap(buf); err != nil {
		t.Fatal(err)
	}
	if err := handle.Close(); err != nil {
		t.Fatal(err)
	}
	if mapped || underMap != (FileDigestProof{}) || hashErr != nil || mappedDigest != sha256.Sum256([]byte("Original bytes")) {
		t.Fatalf("writable mapping was trusted or content unreadable: %v", hashErr)
	}
	if err := os.Chtimes(file, stat.ModTime(), stat.ModTime()); err != nil {
		t.Fatal(err)
	}
	if proof.Matches(ctx, file, limit) {
		t.Fatal("equal-stat changed data accepted")
	}
	digest, _, err = ProveFileDigest(ctx, file, limit)
	if err != nil || digest == sha256.Sum256(data) {
		t.Fatalf("expected changed content digest: %v", err)
	}
	recapture := func() FileDigestProof {
		t.Helper()
		_, current, err := ProveFileDigest(ctx, file, limit)
		if err != nil || !current.Matches(ctx, file, limit) {
			t.Fatalf("expected a matching regular-file proof: %v", err)
		}
		return current
	}
	put(file, data)
	proof = recapture()
	other := file + ".other"
	put(other, data)
	if err := os.Rename(other, file); err != nil {
		t.Fatal(err)
	}
	if proof.Matches(ctx, file, limit) {
		t.Fatal("same-content replacement inode accepted")
	}
	proof = recapture()
	if err := os.Rename(file, other); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, file); err != nil {
		t.Fatal(err)
	}
	if proof.Matches(ctx, file, limit) {
		t.Fatal("symlink accepted")
	}
}
