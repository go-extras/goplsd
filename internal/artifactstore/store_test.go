package artifactstore

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"
)

func openStore(t *testing.T, dir, namespace string) *Store {
	t.Helper()
	store, err := Open(t.Context(), dir, namespace)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func closeStore(t *testing.T, store *Store) {
	t.Helper()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

func payloadFor(key string, size int) []byte {
	return bytes.Repeat([]byte(key+";"), size/(len(key)+1)+1)[:size]
}

func put(t *testing.T, store *Store, keys ...string) {
	t.Helper()
	payloads := make(map[string][]byte, len(keys))
	for _, key := range keys {
		payloads[key] = payloadFor(key, 64)
	}
	if err := store.PutArtifacts(t.Context(), payloads); err != nil {
		t.Fatal(err)
	}
}

func TestStorePublishesRootsAfterTheirArtifacts(t *testing.T) {
	store := openStore(t, privateDir(t), "build")
	defer closeStore(t, store)
	ctx := t.Context()
	put(t, store, "b", "a")
	generation, err := store.PublishRoot(ctx, "w01", []byte("manifest-1"), []string{"b", "a", "b"})
	if err != nil || generation != 1 {
		t.Fatalf("first publication = %d, %v", generation, err)
	}
	root, err := store.Root(ctx, "w01")
	if err != nil || !reflect.DeepEqual(root, Root{Generation: 1, Manifest: []byte("manifest-1"), Keys: []string{"a", "b"}}) {
		t.Fatalf("root = %+v, %v", root, err)
	}
	payload, err := store.Artifact(ctx, "a")
	if err != nil || !bytes.Equal(payload, payloadFor("a", 64)) {
		t.Fatalf("artifact = %q, %v", payload, err)
	}
	// A payload is immutable: the first one stored under a key stays.
	if err := store.PutArtifacts(ctx, map[string][]byte{"a": []byte("other")}); err != nil {
		t.Fatal(err)
	}
	if payload, err := store.Artifact(ctx, "a"); err != nil || !bytes.Equal(payload, payloadFor("a", 64)) {
		t.Fatalf("artifact after a second put = %q, %v", payload, err)
	}
	if generation, err := store.PublishRoot(ctx, "w01", []byte("manifest-2"), []string{"a"}); err != nil || generation != 2 {
		t.Fatalf("second publication = %d, %v", generation, err)
	}
	if root, err := store.Root(ctx, "w01"); err != nil || root.Generation != 2 || string(root.Manifest) != "manifest-2" ||
		!reflect.DeepEqual(root.Keys, []string{"a"}) {
		t.Fatalf("root after the second publication = %+v, %v", root, err)
	}
	if _, err := store.Artifact(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing artifact = %v", err)
	}
	if _, err := store.Root(ctx, "w02"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing root = %v", err)
	}
}

// A writer that stops after its payloads and before the root leaves the
// previous root, as a crash between the two transactions would.
func TestStoreKeepsThePreviousRootWhenAnArtifactIsMissing(t *testing.T) {
	store := openStore(t, privateDir(t), "build")
	defer closeStore(t, store)
	ctx := t.Context()
	put(t, store, "a")
	if _, err := store.PublishRoot(ctx, "w01", []byte("manifest-1"), []string{"a"}); err != nil {
		t.Fatal(err)
	}
	put(t, store, "b")
	if generation, err := store.PublishRoot(ctx, "w01", []byte("manifest-2"), []string{"a", "b", "c"}); generation != 0 ||
		!errors.Is(err, ErrMissingArtifact) {
		t.Fatalf("publication with a missing artifact = %d, %v", generation, err)
	}
	root, err := store.Root(ctx, "w01")
	if err != nil || root.Generation != 1 || string(root.Manifest) != "manifest-1" || !reflect.DeepEqual(root.Keys, []string{"a"}) {
		t.Fatalf("root after a refused publication = %+v, %v", root, err)
	}
}

func TestStoreHasOneOwner(t *testing.T) {
	dir := privateDir(t)
	first := openStore(t, dir, "build")
	if second, err := Open(t.Context(), dir, "build"); second != nil || !errors.Is(err, ErrOwned) {
		t.Fatalf("second Open = %v, %v", second != nil, err)
	}
	// Another namespace is another database with its own owner.
	other := openStore(t, dir, "other build")
	closeStore(t, other)
	closeStore(t, first)
	closeStore(t, openStore(t, dir, "build"))
}

func TestStoreReopensItsNamespaceOnly(t *testing.T) {
	dir := privateDir(t)
	store := openStore(t, dir, "build")
	put(t, store, "a")
	if _, err := store.PublishRoot(t.Context(), "w01", []byte("manifest"), []string{"a"}); err != nil {
		t.Fatal(err)
	}
	closeStore(t, store)

	store = openStore(t, dir, "build")
	if root, err := store.Root(t.Context(), "w01"); err != nil || root.Generation != 1 {
		t.Fatalf("reopened root = %+v, %v", root, err)
	}
	closeStore(t, store)
	other := openStore(t, dir, "other build")
	defer closeStore(t, other)
	if _, err := other.Artifact(t.Context(), "a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another namespace read a payload: %v", err)
	}
}

func databasePath(t *testing.T, dir string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "artifacts-*.db"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("databases = %v, %v", matches, err)
	}
	return matches[0]
}

func TestStoreRefusesAnotherSchema(t *testing.T) {
	dir := privateDir(t)
	store := openStore(t, dir, "build")
	if _, err := store.db.ExecContext(t.Context(), `UPDATE meta SET value = '0' WHERE name = 'schema'`); err != nil {
		t.Fatal(err)
	}
	closeStore(t, store)
	if store, err := Open(t.Context(), dir, "build"); store != nil || !errors.Is(err, ErrIncompatible) {
		t.Fatalf("Open(another schema) = %v, %v", store != nil, err)
	}
	// The refusal released ownership.
	if _, err := Open(t.Context(), dir, "build"); !errors.Is(err, ErrIncompatible) {
		t.Fatalf("second Open(another schema) = %v", err)
	}
}

func TestStoreReportsACorruptDatabase(t *testing.T) {
	dir := privateDir(t)
	closeStore(t, openStore(t, dir, "build"))
	path := databasePath(t, dir)
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte("not a database "), 512), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if store, err := Open(t.Context(), dir, "build"); store != nil || err == nil || errors.Is(err, ErrOwned) {
			t.Fatalf("Open(corrupt database) = %v, %v", store != nil, err)
		}
	}
}

func TestStoreLeavesNothingAfterCancellation(t *testing.T) {
	store := openStore(t, privateDir(t), "build")
	defer closeStore(t, store)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := store.PutArtifacts(ctx, map[string][]byte{"a": []byte("payload")}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled PutArtifacts = %v", err)
	}
	if _, err := store.PublishRoot(ctx, "w01", nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled PublishRoot = %v", err)
	}
	if _, err := store.Artifact(t.Context(), "a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("canceled write left a payload: %v", err)
	}
	if _, err := store.Root(t.Context(), "w01"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("canceled write left a root: %v", err)
	}
}

func TestStoreReadsWhileWriting(t *testing.T) {
	store := openStore(t, privateDir(t), "build")
	defer closeStore(t, store)
	ctx := t.Context()
	put(t, store, "base")
	if _, err := store.PublishRoot(ctx, "w01", []byte("0"), []string{"base"}); err != nil {
		t.Fatal(err)
	}
	const writes = 40
	stop := make(chan struct{})
	errs := make(chan error, 8)
	var readers sync.WaitGroup
	for range 8 {
		readers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				root, err := store.Root(ctx, "w01")
				if err != nil {
					errs <- err
					return
				}
				// Every key of a published root is readable.
				for _, key := range root.Keys {
					payload, err := store.Artifact(ctx, key)
					if err != nil || !bytes.Equal(payload, payloadFor(key, 64)) {
						errs <- fmt.Errorf("artifact %s of generation %d: %w", key, root.Generation, err)
						return
					}
				}
			}
		})
	}
	for i := range writes {
		key := "k" + strconv.Itoa(i)
		put(t, store, key)
		if _, err := store.PublishRoot(ctx, "w01", []byte(key), []string{"base", key}); err != nil {
			t.Error(err)
			break
		}
	}
	close(stop)
	readers.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// A write waits for another connection's write lock. A transaction that reads
// before it writes could not: SQLite does not call the busy handler when a
// reader upgrades, and in WAL mode a reader may briefly hold the write lock.
func TestStoreWritesWaitForTheWriteLock(t *testing.T) {
	store := openStore(t, privateDir(t), "build")
	defer closeStore(t, store)
	ctx := t.Context()
	put(t, store, "base")
	other, err := store.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := other.Close(); err != nil {
			t.Error(err)
		}
	}()
	if _, err := other.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	published := make(chan error, 1)
	go func() {
		_, err := store.PublishRoot(ctx, "w01", []byte("0"), []string{"base"})
		published <- err
	}()
	select {
	case err := <-published:
		t.Fatalf("publication did not wait for the write lock: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if _, err := other.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	if err := <-published; err != nil {
		t.Fatal(err)
	}
	if root, err := store.Root(ctx, "w01"); err != nil || root.Generation != 1 {
		t.Fatalf("root after waiting: %+v, %v", root, err)
	}
}

const killedWriterDir = "GOPLSD_ARTIFACTSTORE_KILLED_WRITER_DIR"
const killedWriterBeforeRoot = "GOPLSD_ARTIFACTSTORE_KILLED_WRITER_BEFORE_ROOT"

// TestKilledWriterHelper is the child process used to interrupt a store writer.
func TestKilledWriterHelper(t *testing.T) {
	dir := os.Getenv(killedWriterDir)
	if dir == "" {
		t.Skip("runs only as the child of a store crash test")
	}
	store, err := Open(context.Background(), dir, "build")
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv(killedWriterBeforeRoot) == "1" {
		put(t, store, "pending")
		fmt.Println("payload committed")
		// The parent keeps the pipe open until it has killed the child. No
		// root publication or graceful close can occur beyond this barrier.
		_, err := io.Copy(io.Discard, os.Stdin)
		t.Fatalf("writer resumed before it was killed: %v", err)
	}
	for i := 0; ; i++ {
		payloads := make(map[string][]byte)
		keys := []string{"base"}
		for j := range 64 {
			key := fmt.Sprintf("g%d-%d", i, j)
			payloads[key] = payloadFor(key, 16<<10)
			keys = append(keys, key)
		}
		if err := store.PutArtifacts(context.Background(), payloads); err != nil {
			t.Fatal(err)
		}
		if _, err := store.PublishRoot(context.Background(), "w01", []byte(strconv.Itoa(i)), keys); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			fmt.Println("writing")
		}
	}
}

func TestStorePreservesRootWhenWriterDiesBeforePublishing(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a child process")
	}
	dir := privateDir(t)
	store := openStore(t, dir, "build")
	put(t, store, "base")
	if _, err := store.PublishRoot(t.Context(), "w01", []byte("manifest"), []string{"base"}); err != nil {
		t.Fatal(err)
	}
	closeStore(t, store)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestKilledWriterHelper$") // #nosec G204 G702 -- the test binary runs itself.
	child.Env = append(os.Environ(), killedWriterDir+"="+dir, killedWriterBeforeRoot+"=1")
	closePipe := func(pipe io.Closer) {
		t.Helper()
		if err := pipe.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			t.Error(err)
		}
	}
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer closePipe(stdin)
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer closePipe(stdout)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	joined := false
	defer func() {
		if !joined {
			if err := child.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Error(err)
			}
			if err := child.Wait(); err != nil {
				if _, ok := errors.AsType[*exec.ExitError](err); !ok {
					t.Error(err)
				}
			}
		}
	}()
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "payload committed\n" {
		t.Fatalf("writer did not commit the unpublished payload: %q, %v", line, err)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	waitErr := child.Wait()
	joined = true
	if _, ok := errors.AsType[*exec.ExitError](waitErr); !ok {
		t.Fatalf("writer did not exit after being killed: %v", waitErr)
	}

	store = openStore(t, dir, "build")
	defer closeStore(t, store)
	checkRoot(t, store)
	if payload, err := store.Artifact(t.Context(), "pending"); err != nil || !bytes.Equal(payload, payloadFor("pending", 64)) {
		t.Fatalf("unpublished payload not recovered: %q, %v", payload, err)
	}
	const maxAge = 24 * time.Hour
	now := time.Now().Add(2 * maxAge)
	setClock(t, &now)
	prune(t, store, maxAge, 1<<20, PruneResult{Removed: 1, RemovedBytes: 64, KeptBytes: 64})
	if _, err := store.Artifact(t.Context(), "pending"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unpublished payload after pruning: %v, want ErrNotFound", err)
	}
	checkRoot(t, store)
}

// A process killed at an arbitrary point of its writes leaves a database
// that opens, passes SQLite's integrity check, and holds a complete root.
func TestStoreSurvivesAKilledWriter(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a child process")
	}
	dir := privateDir(t)
	store := openStore(t, dir, "build")
	put(t, store, "base")
	if _, err := store.PublishRoot(t.Context(), "w01", []byte("initial"), []string{"base"}); err != nil {
		t.Fatal(err)
	}
	closeStore(t, store)
	for round, delay := range []time.Duration{0, 7 * time.Millisecond, 31 * time.Millisecond} {
		child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestKilledWriterHelper$") // #nosec G204 G702 -- the test binary runs itself.
		child.Env = append(os.Environ(), killedWriterDir+"="+dir)
		stdout, err := child.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		line, err := bufio.NewReader(stdout).ReadString('\n')
		if err != nil || line != "writing\n" {
			t.Fatalf("round %d: child said %q, %v", round, line, err)
		}
		time.Sleep(delay)
		if err := child.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		if err := child.Wait(); err == nil {
			t.Fatalf("round %d: the child exited normally", round)
		}

		store := openStore(t, dir, "build")
		var check string
		if err := store.db.QueryRowContext(t.Context(), `PRAGMA integrity_check`).Scan(&check); err != nil || check != "ok" {
			t.Fatalf("round %d: integrity check = %q, %v", round, check, err)
		}
		root, err := store.Root(t.Context(), "w01")
		if err != nil || len(root.Keys) == 0 {
			t.Fatalf("round %d: root = %+v, %v", round, root, err)
		}
		for _, key := range root.Keys {
			size := 16 << 10
			if key == "base" {
				size = 64
			}
			if payload, err := store.Artifact(t.Context(), key); err != nil || !bytes.Equal(payload, payloadFor(key, size)) {
				t.Fatalf("round %d: artifact %s of generation %d: %v", round, key, root.Generation, err)
			}
		}
		closeStore(t, store)
	}
}

// The databases of other builds stay only while a store holds them open or
// while they are among the most recently opened of the rest.
func TestStorePrunesOtherNamespaces(t *testing.T) {
	dir := privateDir(t)
	order := []string{"oldest", "older", "held", "recent"}
	bases := map[string]string{}
	for _, namespace := range order {
		store := openStore(t, dir, namespace)
		put(t, store, namespace)
		bases[namespace] = store.base
		closeStore(t, store)
	}
	start := time.Now().Add(-time.Hour)
	for i, namespace := range order {
		opened := start.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(bases[namespace]+".lock", opened, opened); err != nil {
			t.Fatal(err)
		}
	}
	// Opening held makes it the most recent; it must not take the one slot.
	held := openStore(t, dir, "held")
	t.Cleanup(func() { closeStore(t, held) })
	for name, data := range map[string]string{bases["oldest"] + ".db-wal": "stale journal", filepath.Join(dir, "notes"): "other file"} {
		if err := os.WriteFile(name, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	current := openStore(t, dir, "current")
	t.Cleanup(func() { closeStore(t, current) })

	removed, err := current.PruneNamespaces(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{bases["older"] + ".db", bases["oldest"] + ".db"}; !reflect.DeepEqual(removed, want) {
		t.Fatalf("removed %q, want %q", removed, want)
	}
	for _, namespace := range []string{"oldest", "older"} {
		for _, suffix := range []string{".db", ".db-wal", ".db-shm"} {
			if _, err := os.Lstat(bases[namespace] + suffix); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("%s%s was not removed: %v", namespace, suffix, err)
			}
		}
		if _, err := os.Lstat(bases[namespace] + ".lock"); err != nil {
			t.Errorf("the %s lock file was removed: %v", namespace, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "notes")); err != nil {
		t.Errorf("an unrelated file was removed: %v", err)
	}
	if _, err := held.Artifact(t.Context(), "held"); err != nil {
		t.Errorf("the held namespace lost its payload: %v", err)
	}
	for namespace, want := range map[string]error{"recent": nil, "oldest": ErrNotFound} {
		store := openStore(t, dir, namespace)
		_, err := store.Artifact(t.Context(), namespace)
		closeStore(t, store)
		if !errors.Is(err, want) {
			t.Errorf("%s payload after pruning: %v, want %v", namespace, err, want)
		}
	}
}

// setClock makes the store see *now as the current time for the test.
func setClock(t *testing.T, now *time.Time) {
	clock = func() time.Time { return *now }
	t.Cleanup(func() { clock = time.Now })
}

func prune(t *testing.T, store *Store, maxAge time.Duration, maxBytes int64, want PruneResult) {
	t.Helper()
	got, err := store.PrunePayloads(t.Context(), maxAge, maxBytes)
	if err != nil {
		t.Fatal(err)
	}
	if got.FileBytes <= 0 {
		t.Errorf("file bytes %d, want the database size", got.FileBytes)
	}
	got.FileBytes = 0
	if got != want {
		t.Fatalf("pruned %+v, want %+v", got, want)
	}
}

func TestPendingArtifactKeys(t *testing.T) {
	prefix := string(bytes.Repeat([]byte{'a'}, 63))
	keys := []string{"", prefix, prefix + "0", prefix + "1", prefix + "10", string(make([]byte, 64))}
	seen := make(map[readKey]bool)
	for _, key := range keys {
		k := pendingKey(key)
		if k.name() != key || seen[k] {
			t.Errorf("pending key did not preserve %q", key)
		}
		seen[k] = true
		if len(key) == 64 && (!k.inline || k.other != "") {
			t.Error("a digest-sized read retained the source string")
		}
	}
}

func TestPendingArtifactReadsPreserveLastByteAndTime(t *testing.T) {
	dir := privateDir(t)
	now := time.Unix(1_800_000_000, 0)
	setClock(t, &now)
	prefix := string(bytes.Repeat([]byte{'b'}, 63))
	refresh, stale := prefix+"0", prefix+"1"
	store := openStore(t, dir, "read")
	put(t, store, refresh, stale, prefix)
	now = now.Add(24 * time.Hour)
	for _, key := range []string{refresh, prefix} {
		if _, err := store.Artifact(t.Context(), key); err != nil {
			t.Fatal(err)
		}
	}
	reads := store.takeReads()
	// A transaction that failed after another read must preserve the newer use.
	now = now.Add(24 * time.Hour)
	if _, err := store.Artifact(t.Context(), refresh); err != nil {
		t.Fatal(err)
	}
	store.returnReads(reads)
	closeStore(t, store)

	store = openStore(t, dir, "read")
	defer closeStore(t, store)
	prune(t, store, 12*time.Hour, 1<<20, PruneResult{Removed: 2, RemovedBytes: 128, KeptBytes: 64})
	if _, err := store.Artifact(t.Context(), refresh); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{stale, prefix} {
		if _, err := store.Artifact(t.Context(), key); !errors.Is(err, ErrNotFound) {
			t.Errorf("pruned key %q: %v", key, err)
		}
	}
}

// Payloads not saved or read within the age limit go first, then those used
// longest ago until the rest fit the byte limit; a root's payloads stay. A
// read counts from when it happened, even in a store open for weeks, and
// whether a later write or Close records it.
func TestStorePrunesUnusedPayloads(t *testing.T) {
	dir := privateDir(t)
	day := 24 * time.Hour
	now := time.Unix(1_800_000_000, 0)
	setClock(t, &now)
	store := openStore(t, dir, "build")
	put(t, store, "unused", "rooted", "read-then-write", "read-late")
	if _, err := store.PublishRoot(t.Context(), "checkout", []byte("manifest"), []string{"rooted"}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(10 * day)
	if _, err := store.Artifact(t.Context(), "read-then-write"); err != nil {
		t.Fatal(err)
	}
	put(t, store, "saved-later")
	now = now.Add(10 * day)
	if _, err := store.Artifact(t.Context(), "read-late"); err != nil {
		t.Fatal(err)
	}
	closeStore(t, store)

	now = now.Add(day)
	store = openStore(t, dir, "build")
	defer closeStore(t, store)
	prune(t, store, 14*day, 1<<20, PruneResult{Removed: 1, RemovedBytes: 64, KeptBytes: 4 * 64})
	// read-then-write and saved-later were last used together; the key
	// breaks the tie.
	prune(t, store, 14*day, 200, PruneResult{Removed: 1, RemovedBytes: 64, KeptBytes: 3 * 64})
	for key, want := range map[string]error{"rooted": nil, "saved-later": nil, "read-late": nil,
		"unused": ErrNotFound, "read-then-write": ErrNotFound} {
		if _, err := store.Artifact(t.Context(), key); !errors.Is(err, want) {
			t.Errorf("%s after pruning: %v, want %v", key, err, want)
		}
	}
}

// With a byte limit, a write first removes the payloads used longest ago.
// It fails without writing when a root's payloads leave no room.
func TestStoreKeepsPayloadsWithinTheByteLimit(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	setClock(t, &now)
	store := openStore(t, privateDir(t), "build")
	defer closeStore(t, store)
	store.SetMaxBytes(3 * 64)
	for _, key := range []string{"a", "b", "c"} {
		put(t, store, key)
		now = now.Add(time.Second)
	}
	if _, err := store.Artifact(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	put(t, store, "d")
	for key, want := range map[string]error{"a": nil, "b": ErrNotFound, "c": nil, "d": nil} {
		if _, err := store.Artifact(t.Context(), key); !errors.Is(err, want) {
			t.Errorf("%s after the write: %v, want %v", key, err, want)
		}
	}

	if _, err := store.PublishRoot(t.Context(), "checkout", []byte("manifest"), []string{"a", "c", "d"}); err != nil {
		t.Fatal(err)
	}
	for _, payloads := range []map[string][]byte{{"e": payloadFor("e", 64)}, {"big": payloadFor("big", 4*64)}} {
		if err := store.PutArtifacts(t.Context(), payloads); !errors.Is(err, ErrFull) {
			t.Fatalf("write past the limit: %v, want ErrFull", err)
		}
	}
	if _, err := store.Artifact(t.Context(), "e"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a refused write left a payload: %v", err)
	}
	// Writing a payload the store holds adds nothing.
	put(t, store, "a")
}

// A database left with committed transactions in its WAL, as a killed owner
// leaves it, is removed only after a checkpoint. If the checkpoint fails,
// the namespace stays whole.
func TestStoreKeepsANamespaceItCannotCheckpoint(t *testing.T) {
	live, dir := privateDir(t), privateDir(t)
	store := openStore(t, live, "old")
	put(t, store, "committed")
	// Copied while open, the database's last transaction is only in the WAL.
	name := filepath.Base(store.base)
	for _, suffix := range []string{".db", ".db-wal"} {
		data, err := os.ReadFile(store.base + suffix) // #nosec G304 -- the test's own store files.
		if err != nil {
			t.Fatal(err)
		}
		// #nosec G703 -- a copy into the test's own directory.
		if err := os.WriteFile(filepath.Join(dir, name+suffix), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	closeStore(t, store)
	lock, err := openPrivateFile(filepath.Join(dir, name+".lock"))
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	// SQLite cannot open the shared-memory file, so it cannot checkpoint.
	obstacle := filepath.Join(dir, name+".db-shm")
	if err := os.MkdirAll(filepath.Join(obstacle, "entry"), 0o700); err != nil {
		t.Fatal(err)
	}

	current := openStore(t, dir, "current")
	removed, err := current.PruneNamespaces(t.Context(), 0)
	closeStore(t, current)
	if err == nil || len(removed) != 0 {
		t.Fatalf("pruned %q with error %v, want the namespace kept with an error", removed, err)
	}
	if err := os.RemoveAll(obstacle); err != nil {
		t.Fatal(err)
	}
	store = openStore(t, dir, "old")
	defer closeStore(t, store)
	if _, err := store.Artifact(t.Context(), "committed"); err != nil {
		t.Fatalf("the WAL's transaction was lost: %v", err)
	}
}

// Under repeated churn and restarts the payloads stay within the limit, and
// so does the footprint on disk after each restart: freed pages are reused.
// This samples the files at opening, not their peak while a store is open.
func TestStoreFilesStayBoundedUnderChurn(t *testing.T) {
	const (
		payloadSize = 16 << 10
		perLife     = 32
		lives       = 24
		maxBytes    = 16 * payloadSize
	)
	dir := privateDir(t)
	now := time.Unix(1_800_000_000, 0)
	setClock(t, &now)
	var largest int64
	for life := range lives {
		store := openStore(t, dir, "build")
		store.SetMaxBytes(maxBytes)
		result, err := store.PrunePayloads(t.Context(), 14*24*time.Hour, maxBytes)
		if err != nil {
			t.Fatal(err)
		}
		if result.KeptBytes > maxBytes {
			t.Fatalf("life %d kept %d payload bytes, limit %d", life, result.KeptBytes, maxBytes)
		}
		// Each life saves new payloads one at a time, as packages change.
		for number := range perLife {
			key := fmt.Sprintf("life-%02d-%02d", life, number)
			if err := store.PutArtifacts(t.Context(), map[string][]byte{key: payloadFor(key, payloadSize)}); err != nil {
				t.Fatal(err)
			}
			now = now.Add(time.Second)
		}
		closeStore(t, store)
		if life >= lives/2 {
			// Measured after the previous store closed.
			largest = max(largest, result.FileBytes)
		}
	}
	// Twelve lives wrote 6 MiB past the 256 KiB limit, 512 KiB each; the
	// files stay below twice the limit only if saves keep to it too.
	if largest > 2*maxBytes {
		t.Fatalf("database and WAL reached %d bytes with a %d-byte limit", largest, maxBytes)
	}
}

// A database entry that is a symbolic link is not followed: the database it
// names, and its WAL, stay as they were.
func TestStoreDoesNotPruneThroughALink(t *testing.T) {
	outside, dir := privateDir(t), privateDir(t)
	store := openStore(t, outside, "old")
	put(t, store, "committed")
	name := filepath.Base(store.base)
	target := store.base + ".db"
	before, err := os.ReadFile(target) // #nosec G304 -- the test's own store file.
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, name+".db")); err != nil {
		t.Skipf("cannot create a symbolic link: %v", err)
	}
	lock, err := openPrivateFile(filepath.Join(dir, name+".lock"))
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	wal, err := os.Stat(target + "-wal")
	if err != nil {
		t.Fatal(err)
	}

	current := openStore(t, dir, "current")
	removed, err := current.PruneNamespaces(t.Context(), 0)
	closeStore(t, current)
	if err == nil || len(removed) != 0 {
		t.Fatalf("pruned %q with error %v, want the link refused", removed, err)
	}
	after, err := os.ReadFile(target) // #nosec G304 -- the test's own store file.
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("the linked database changed")
	}
	if info, err := os.Stat(target + "-wal"); err != nil || info.Size() != wal.Size() {
		t.Errorf("the linked database's WAL changed: %v", err)
	}
	closeStore(t, store)
}

// A removed payload can be stored again under its key; a root's payload is
// not removed.
func TestStoreRemovesAnArtifact(t *testing.T) {
	store := openStore(t, privateDir(t), "build")
	defer closeStore(t, store)
	put(t, store, "damaged", "rooted")
	if _, err := store.PublishRoot(t.Context(), "checkout", []byte("manifest"), []string{"rooted"}); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]bool{"damaged": true, "rooted": false, "absent": false} {
		removed, err := store.RemoveArtifact(t.Context(), key)
		if err != nil || removed != want {
			t.Fatalf("RemoveArtifact(%s) = %v, %v, want %v", key, removed, err, want)
		}
	}
	replacement := []byte("rebuilt payload")
	if err := store.PutArtifacts(t.Context(), map[string][]byte{"damaged": replacement}); err != nil {
		t.Fatal(err)
	}
	if payload, err := store.Artifact(t.Context(), "damaged"); err != nil || !bytes.Equal(payload, replacement) {
		t.Fatalf("payload after removal and save = %q, %v", payload, err)
	}
	if _, err := store.Artifact(t.Context(), "rooted"); err != nil {
		t.Fatalf("the root's payload was removed: %v", err)
	}
}
