package artifactstore

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"
)

// smallFilesystem returns a new directory on the file system that
// GOPLSD_TEST_SMALL_FILESYSTEM names, which the test may fill. A tmpfs of a
// few MiB is enough, for example a container started with
// --tmpfs /small:size=4m. The test skips without it.
func smallFilesystem(t *testing.T) string {
	t.Helper()
	root := os.Getenv("GOPLSD_TEST_SMALL_FILESYSTEM")
	if root == "" {
		t.Skip("set GOPLSD_TEST_SMALL_FILESYSTEM to a directory on a small file system that the test may fill")
	}
	dir, err := os.MkdirTemp(root, "store-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil { // #nosec G703 -- dir is the test's own temporary directory.
			t.Error(err)
		}
	})
	if err := makePrivateStoreTestDir(filepath.Join(dir, "store")); err != nil {
		t.Fatal(err)
	}
	return dir
}

// fill writes a file in dir until the file system has no space left and
// returns a function that removes it.
func fill(t *testing.T, dir string) func() {
	t.Helper()
	path := filepath.Join(dir, "filler")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600) // #nosec G304 -- the test owns dir.
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{1 << 16, 1 << 12, 1} {
		chunk := make([]byte, size)
		for err == nil {
			_, err = file.Write(chunk)
		}
		if !StorageFailure(err) {
			t.Fatalf("filling the file system: %v", err)
		}
		t.Logf("filler write (%d bytes): %v", size, err)
		err = nil
	}
	if err := file.Close(); err != nil && !StorageFailure(err) {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

func checkRoot(t *testing.T, store *Store) {
	t.Helper()
	want := Root{Generation: 1, Manifest: []byte("manifest"), Keys: []string{"base"}}
	if root, err := store.Root(t.Context(), "w01"); err != nil || !reflect.DeepEqual(root, want) {
		t.Fatalf("root = %+v, %v", root, err)
	}
	if payload, err := store.Artifact(t.Context(), "base"); err != nil || !bytes.Equal(payload, payloadFor("base", 64)) {
		t.Fatalf("artifact = %q, %v", payload, err)
	}
}

func storageFailure(t *testing.T, what string, err error) {
	t.Helper()
	if !StorageFailure(err) {
		t.Fatalf("%s = %v, want a storage failure", what, err)
	}
}

func TestStorageFailureSeparatesTheFileSystemFromRefusals(t *testing.T) {
	cases := map[error]bool{
		ErrOwned:            false,
		ErrIncompatible:     false,
		errNotPrivate:       false,
		errors.New("other"): false,
	}
	for errno, want := range platformStorageErrors {
		cases[&os.PathError{Op: "write", Path: "store.db", Err: errno}] = want
	}
	for err, want := range cases {
		if got := StorageFailure(err); got != want {
			t.Errorf("StorageFailure(%v) = %v, want %v", err, got, want)
		}
	}
	if StorageFailure(nil) {
		t.Error("StorageFailure(nil) = true")
	}
}

// An open store on a file system that runs out of space keeps what it
// committed: writes fail whole, reads go on, Close releases the database,
// and once there is space again the store accepts writes.
func TestStoreKeepsItsStateWhenTheFileSystemIsFull(t *testing.T) {
	root := smallFilesystem(t)
	dir := filepath.Join(root, "store")
	ctx := t.Context()
	store := openStore(t, dir, "build")
	defer func() {
		if store != nil {
			if err := store.Close(); err != nil {
				t.Error(err)
			}
		}
	}()
	put(t, store, "base")
	if _, err := store.PublishRoot(ctx, "w01", []byte("manifest"), []string{"base"}); err != nil {
		t.Fatal(err)
	}
	free := fill(t, root)

	const largeKey, smallKey = "failed-large", "small"
	err := store.PutArtifacts(ctx, map[string][]byte{largeKey: payloadFor(largeKey, 1<<20)})
	storageFailure(t, "a 1 MiB write on a full file system", err)
	// A small write may still fit in pages the file system already allocated.
	smallPayload := payloadFor(smallKey, 64)
	smallErr := store.PutArtifacts(ctx, map[string][]byte{smallKey: smallPayload})
	if smallErr != nil {
		storageFailure(t, "a failed small write on a full file system", smallErr)
	}
	checkRoot(t, store)
	closeErr := store.Close()
	store = nil
	if closeErr != nil {
		storageFailure(t, "Close on a full file system", closeErr)
	}

	// Linux and Windows can reopen the existing WAL while full. APFS can
	// still refuse to open the WAL index until its volume has space.
	reopened, err := Open(ctx, dir, "build")
	if err != nil {
		if runtime.GOOS != "darwin" {
			t.Fatal(err)
		}
		storageFailure(t, "open with an existing WAL on a full file system", err)
	} else {
		checkRoot(t, reopened)
		_, pruneErr := reopened.PrunePayloads(ctx, 14*24*time.Hour, 1<<30)
		closeErr := reopened.Close()
		if pruneErr != nil {
			storageFailure(t, "prune on a full file system", pruneErr)
		}
		if closeErr != nil {
			storageFailure(t, "Close on a full file system", closeErr)
		}
	}

	// A namespace without a database cannot be created.
	if other, err := Open(ctx, dir, "other build"); other != nil || !StorageFailure(err) {
		t.Fatalf("Open(new namespace) on a full file system = %v, %v", other != nil, err)
	}

	free()
	after := openStore(t, dir, "build")
	defer closeStore(t, after)
	checkRoot(t, after)
	if _, err := after.Artifact(ctx, largeKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("payload of a failed write = %v, want ErrNotFound", err)
	}
	got, err := after.Artifact(ctx, smallKey)
	if smallErr == nil {
		if err != nil || !bytes.Equal(got, smallPayload) {
			t.Fatalf("committed small payload = %q, %v", got, err)
		}
	} else if !errors.Is(err, ErrNotFound) {
		t.Fatalf("payload of a failed small write = %v, want ErrNotFound", err)
	}

	put(t, after, "later")
	closeStore(t, openStore(t, dir, "other build"))
}

// After a clean close SQLite removes the WAL and its index, and it cannot
// create them again on a full file system, so Open fails. The database is
// intact once there is space again.
func TestStoreOpenFailsWhenTheFileSystemIsFull(t *testing.T) {
	root := smallFilesystem(t)
	dir := filepath.Join(root, "store")
	store := openStore(t, dir, "build")
	put(t, store, "base")
	if _, err := store.PublishRoot(t.Context(), "w01", []byte("manifest"), []string{"base"}); err != nil {
		t.Fatal(err)
	}
	closeStore(t, store)
	free := fill(t, root)
	if reopened, err := Open(t.Context(), dir, "build"); reopened != nil || !StorageFailure(err) {
		t.Fatalf("Open on a full file system = %v, %v", reopened != nil, err)
	}
	free()
	after := openStore(t, dir, "build")
	defer closeStore(t, after)
	checkRoot(t, after)
}
