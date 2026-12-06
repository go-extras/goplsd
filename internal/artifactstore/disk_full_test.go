package artifactstore

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func TestStoreRollsBackFullSQLiteWrite(t *testing.T) {
	dir := privateDir(t)
	ctx := t.Context()
	firstUse := time.Unix(1_800_000_000, 0)
	now := firstUse
	setClock(t, &now)
	checkLedger := func(store *Store, wantCount int, wantUsed time.Time) {
		t.Helper()
		var count, size int
		if err := store.db.QueryRowContext(ctx, `SELECT count(*), sum(size) FROM artifact_use`).Scan(&count, &size); err != nil || count != wantCount || size != 64*wantCount {
			t.Fatalf("usage rows/bytes = %d/%d, %v, want %d/%d", count, size, err, wantCount, 64*wantCount)
		}
		var used int64
		if err := store.db.QueryRowContext(ctx, `SELECT used FROM artifact_use WHERE key = 'victim'`).Scan(&used); err != nil || used != wantUsed.Unix() {
			t.Fatalf("victim use = %d, %v, want %d", used, err, wantUsed.Unix())
		}
	}
	wantRoot := Root{Generation: 1, Manifest: []byte("first manifest"), Keys: []string{"base"}}
	checkPreviousState := func(store *Store) {
		t.Helper()
		if root, err := store.Root(ctx, "w01"); err != nil || !reflect.DeepEqual(root, wantRoot) {
			t.Fatalf("previous root = %+v, %v", root, err)
		}
		if payload, err := store.Artifact(ctx, "base"); err != nil || !bytes.Equal(payload, payloadFor("base", 64)) {
			t.Fatalf("previous artifact = %q, %v", payload, err)
		}
		for _, key := range []string{"a-small", "z-large"} {
			if _, err := store.Artifact(ctx, key); !errors.Is(err, ErrNotFound) {
				t.Fatalf("artifact %q from failed batch = %v, want ErrNotFound", key, err)
			}
		}
	}

	func() {
		store := openStore(t, dir, "build")
		defer closeStore(t, store)
		put(t, store, "base", "victim")
		if _, err := store.PublishRoot(ctx, "w01", wantRoot.Manifest, wantRoot.Keys); err != nil {
			t.Fatal(err)
		}

		// SQLite applies this limit to a database on the current connection.
		// Keep one connection and set a small, deterministic page limit.
		store.db.SetMaxOpenConns(1)
		var pageCount, pageSize int
		if err := store.db.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pageCount); err != nil {
			t.Fatal(err)
		}
		if err := store.db.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
			t.Fatal(err)
		}
		const sparePages = 8
		limit := pageCount + sparePages
		var applied int
		if err := store.db.QueryRowContext(ctx, fmt.Sprintf("PRAGMA max_page_count = %d", limit)).Scan(&applied); err != nil || applied != limit {
			t.Fatalf("page limit = %d, %v, want %d", applied, err, limit)
		}
		// Only the pinned base fits alongside the incoming batch.
		store.SetMaxBytes(int64((limit+1)*pageSize + 128))
		now = firstUse.Add(24 * time.Hour)
		if _, err := store.Artifact(ctx, "victim"); err != nil {
			t.Fatal(err)
		}
		err := store.PutArtifacts(ctx, map[string][]byte{
			"a-small": payloadFor("a-small", 64),
			"z-large": make([]byte, (limit+1)*pageSize),
		})
		if failure, ok := errors.AsType[*sqlite.Error](err); !ok || failure.Code() != sqlite3.SQLITE_FULL || !StorageFailure(err) {
			t.Fatalf("oversized batch = %v, want SQLITE_FULL", err)
		}
		if _, err := store.PublishRoot(ctx, "w01", []byte("failed batch"), []string{"base", "a-small"}); !errors.Is(err, ErrMissingArtifact) {
			t.Fatalf("publication of failed batch = %v, want ErrMissingArtifact", err)
		}
		checkPreviousState(store)
		checkLedger(store, 2, firstUse)
		if _, err := store.Artifact(ctx, "victim"); err != nil {
			t.Fatalf("victim of an uncommitted eviction: %v", err)
		}
		// A similarly sized artifact still fits under the same page limit.
		put(t, store, "control")
	}()

	store := openStore(t, dir, "build")
	defer closeStore(t, store)
	checkPreviousState(store)
	checkLedger(store, 3, now)
	if payload, err := store.Artifact(ctx, "control"); err != nil || !bytes.Equal(payload, payloadFor("control", 64)) {
		t.Fatalf("reopened control artifact = %q, %v", payload, err)
	}
}
