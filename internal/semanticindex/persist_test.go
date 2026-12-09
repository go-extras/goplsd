package semanticindex

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"
)

// memoryStore keeps the first payload of every key, as the SQLite store does.
type memoryStore struct {
	mu       sync.Mutex
	payloads map[string][]byte
	loadErr  error
	lookups  int
	// delay makes every save take at least this long.
	delay time.Duration
	// entered, when set, is closed by the first save, which then waits for
	// release or for its context.
	entered, release chan struct{}
	once             sync.Once
}

func newMemoryStore() *memoryStore {
	return &memoryStore{payloads: make(map[string][]byte)}
}

func (s *memoryStore) LoadArtifact(ctx context.Context, key string) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lookups++
	if s.loadErr != nil {
		return nil, false, s.loadErr
	}
	payload, found := s.payloads[key]
	return bytes.Clone(payload), found, nil
}

func (s *memoryStore) SaveArtifacts(ctx context.Context, payloads map[string][]byte) error {
	time.Sleep(s.delay)
	if s.entered != nil {
		s.once.Do(func() { close(s.entered) })
		select {
		case <-s.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, payload := range payloads {
		if _, found := s.payloads[key]; !found {
			s.payloads[key] = bytes.Clone(payload)
		}
	}
	return nil
}

func (s *memoryStore) DiscardArtifact(ctx context.Context, key string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, found := s.payloads[key]
	delete(s.payloads, key)
	return found, nil
}

func (s *memoryStore) keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.payloads))
}

const persistFixture = `package fixture

import "strings"

type Item struct{ Value string }

func (item Item) Read() string { return strings.ToUpper(item.Value) }

func Lookup() int { return 1 }

func Use() int { return Lookup() }
`

const persistInner = `package inner

import "example.test/fixture"

func Call(item fixture.Item) (string, int) { return item.Read(), fixture.Lookup() + fixture.Use() }
`

func writePersistFixture(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"go.mod":         "module example.test/fixture\n\ngo 1.26.11\n",
		"fixture.go":     persistFixture,
		"inner/inner.go": persistInner,
		"other/other.go": "package other\n\nfunc Other() int { return 2 }\n",
	} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func persistEngine(t *testing.T, persister *Persister) *Engine {
	t.Helper()
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	return New(Config{
		GoExecutable: goExe, BuildKey: "fixture",
		Environment: append(os.Environ(), "GOTOOLCHAIN=local", "GOENV=off", "GO111MODULE=on", "GOWORK=off",
			"GOFLAGS=-mod=readonly", "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "GOPROXY=off", "GOSUMDB=off"),
		Reuse: true, Layout: "postings", Persister: persister,
	})
}

// countsOf drops the timings, which vary from run to run.
func countsOf(stats PersisterStats) PersisterStats {
	stats.EncodeNanos, stats.WriteNanos = 0, 0
	return stats
}

func closePersister(t *testing.T, persister *Persister) PersisterStats {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := persister.Close(ctx); err != nil {
		t.Fatal(err)
	}
	return persister.Stats()
}

// lifetime attaches dir to a new engine, answers the fixture's queries, and
// closes its persister, as one daemon lifetime would.
func lifetime(t *testing.T, store ArtifactStore, dir string) (Work, PersisterStats, [][]Span) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	persister := NewPersister(store, 4)
	engine := persistEngine(t, persister)
	published, err := engine.Attach(ctx, "fixture", dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	var answers [][]Span
	for _, query := range []struct {
		file, text, symbol string
		references         bool
	}{
		{"fixture.go", persistFixture, "func Lookup", true},
		{"inner/inner.go", persistInner, "Read()", false},
		{"inner/inner.go", persistInner, "fixture.Use", false},
	} {
		source, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(query.file))) // #nosec G304 -- the test owns the fixture directory.
		if err != nil {
			t.Fatal(err)
		}
		offset := strings.Index(string(source), query.symbol)
		if offset < 0 {
			t.Fatalf("%s has no %q", query.file, query.symbol)
		}
		offset += strings.LastIndexAny(query.symbol, " .") + 1
		result, err := engine.Lookup(ctx, Query{Checkout: "fixture", Generation: published.Generation,
			File: query.file, Offset: offset, IncludeDeclaration: true}, query.references)
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Locations) == 0 {
			t.Fatalf("no locations for %s in %s", query.symbol, query.file)
		}
		answers = append(answers, result.Locations)
	}
	return published.Work, closePersister(t, persister), answers
}

func TestPersisterRestoresCheckedPackagesAfterRestart(t *testing.T) {
	dir := writePersistFixture(t)
	store := newMemoryStore()
	cold, saved, want := lifetime(t, store, dir)
	stored := store.keys()
	// The fixture imports the standard library, whose packages the engine
	// loads from compiler export data and never looks up.
	if cold.TypeChecks < 2 || cold.StoreHits != 0 || cold.StoreMisses != len(stored) ||
		cold.StoreMisses >= cold.Misses || cold.StoreErrors != 0 || store.lookups != len(stored) {
		t.Fatalf("cold lifetime work: %+v after %d lookups; the store holds %d payloads", cold, store.lookups, len(stored))
	}
	if saved.Saved != int64(len(stored)) || len(stored) < cold.TypeChecks || saved.Dropped != 0 || saved.Failed != 0 {
		t.Fatalf("cold lifetime saved %+v; the store holds %d payloads after %d type checks", saved, len(stored), cold.TypeChecks)
	}

	store.lookups = 0
	warm, resaved, got := lifetime(t, store, dir)
	if warm.TypeChecks != 0 || warm.Parses != 0 || warm.StoreHits != len(stored) || warm.StoreMisses != 0 ||
		warm.StoreErrors != 0 || store.lookups != len(stored) {
		t.Fatalf("restarted lifetime did not restore exactly the checked packages: %+v after %d lookups", warm, store.lookups)
	}
	if resaved != (PersisterStats{}) {
		t.Fatalf("restarted lifetime saved again: %+v", resaved)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("restored answers differ:\n got %+v\nwant %+v", got, want)
	}
}

func TestPersisterChecksPackagesItCannotRestore(t *testing.T) {
	dir := writePersistFixture(t)
	store := newMemoryStore()
	cold, _, want := lifetime(t, store, dir)

	// A damaged payload fails its checksum; only its package is built again,
	// and its save replaces the damaged payload.
	stored := store.keys()
	damaged := stored[0]
	store.payloads[damaged][len(store.payloads[damaged])/2] ^= 0x40
	work, stats, got := lifetime(t, store, dir)
	if work.StoreErrors != 1 || work.TypeChecks > 1 || work.StoreHits != len(stored)-1 || stats.Discarded != 1 {
		t.Fatalf("damaged payload: %+v, %+v", work, stats)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("answers after a damaged payload differ:\n got %+v\nwant %+v", got, want)
	}
	work, _, got = lifetime(t, store, dir)
	if work.StoreErrors != 0 || work.TypeChecks != 0 || work.StoreHits != len(stored) {
		t.Fatalf("restart after the damaged payload was replaced: %+v", work)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("answers after the replacement differ:\n got %+v\nwant %+v", got, want)
	}

	// A failing store makes every memory miss a type check.
	store.loadErr = errors.New("disk failure")
	work, _, got = lifetime(t, store, dir)
	if work.StoreErrors != len(stored) || work.TypeChecks != cold.TypeChecks || work.StoreHits != 0 {
		t.Fatalf("failing store: %+v, cold %+v", work, cold)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("answers from a failing store differ:\n got %+v\nwant %+v", got, want)
	}
}

func TestPersisterKeysFollowEditsBetweenLifetimes(t *testing.T) {
	dir := writePersistFixture(t)
	store := newMemoryStore()
	lifetime(t, store, dir)
	edited := strings.Replace(persistFixture, "func Lookup", "// Lookup moved down.\n\nfunc Lookup", 1)
	if err := os.WriteFile(filepath.Join(dir, "fixture.go"), []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}

	work, _, got := lifetime(t, store, dir)
	if work.TypeChecks == 0 || work.StoreHits == 0 {
		t.Fatalf("an edited package should be checked while the others are restored: %+v", work)
	}
	_, _, want := lifetime(t, newMemoryStore(), dir)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("answers after an edit differ from a cold build:\n got %+v\nwant %+v", got, want)
	}
	before, _, _ := strings.Cut(edited, "func Lookup")
	line := strings.Count(before, "\n") // spans count lines from 0
	if !slices.ContainsFunc(got[0], func(span Span) bool { return span.File == "fixture.go" && span.StartLine == line }) {
		t.Fatalf("the edited declaration is not on line %d: %+v", line, got[0])
	}
}

func TestPersisterNeverBlocksABuild(t *testing.T) {
	store := newMemoryStore()
	store.entered, store.release = make(chan struct{}), make(chan struct{})
	persister := NewPersister(store, 1)
	batch := []*artifact{goldenArtifact(t)}

	persister.save(batch) // the writer takes it and waits in the store
	<-store.entered
	if got := persister.Stats().Pending; got != 1 {
		t.Fatalf("pending while the store write runs: %d", got)
	}
	persister.save(batch) // fills the queue
	done := make(chan struct{})
	go func() {
		persister.save(batch) // no room: dropped
		done <- struct{}{}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("save waited for the store")
	}
	if got := persister.Stats().Pending; got != 2 {
		t.Fatalf("pending with one write running and one queued: %d", got)
	}

	expired, cancel := context.WithCancel(t.Context())
	cancel()
	if err := persister.Close(expired); !errors.Is(err, context.Canceled) {
		t.Fatalf("Close with an expired context returned %v", err)
	}
	persister.save(batch) // after Close: dropped
	if got := countsOf(persister.Stats()); got != (PersisterStats{Dropped: 2, Failed: 2}) {
		t.Fatalf("stats after a canceled close: %+v", got)
	}
	if len(store.keys()) != 0 {
		t.Fatalf("canceled saves reached the store: %v", store.keys())
	}
	close(store.release)
}

func TestPersisterCountsPayloadsItCannotEncode(t *testing.T) {
	store := newMemoryStore()
	store.delay = 20 * time.Millisecond
	persister := NewPersister(store, 1)
	plain := goldenArtifact(t)
	plain.key = "plain"
	plain.facts = &plainFacts{}
	persister.save([]*artifact{plain, goldenArtifact(t)})
	got := closePersister(t, persister)
	if counts := countsOf(got); counts != (PersisterStats{Saved: 1, Failed: 1}) {
		t.Fatalf("stats: %+v", got)
	}
	// Encoding one payload can take less than the clock's resolution on
	// Windows, so only the store's time is checked.
	if got.WriteNanos < int64(10*time.Millisecond) {
		t.Fatalf("the store's time was not counted: %+v", got)
	}
	if keys := store.keys(); len(keys) != 1 || keys[0] != goldenArtifact(t).key {
		t.Fatalf("stored keys: %v", keys)
	}
}

var errNoRoom = errors.New("no room left on the file system")

// quotaStore accepts a commit only while the payloads it does not hold yet
// fit the bytes left, as a small file system does, and records the payload
// count of every commit. The commit numbered blockAt, counting from one,
// waits for release or for its context.
type quotaStore struct {
	*memoryStore
	room             int
	commits          []int
	blockAt          int
	entered, release chan struct{}
}

func newQuotaStore(room int) *quotaStore {
	return &quotaStore{memoryStore: newMemoryStore(), room: room, entered: make(chan struct{}), release: make(chan struct{})}
}

func (s *quotaStore) SaveArtifacts(ctx context.Context, payloads map[string][]byte) error {
	s.mu.Lock()
	s.commits = append(s.commits, len(payloads))
	block := len(s.commits) == s.blockAt
	s.mu.Unlock()
	if block {
		close(s.entered)
		select {
		case <-s.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	size := 0
	for key, payload := range payloads {
		if _, found := s.payloads[key]; !found {
			size += len(payload)
		}
	}
	if size > s.room {
		return errNoRoom
	}
	s.room -= size
	for key, payload := range payloads {
		if _, found := s.payloads[key]; !found {
			s.payloads[key] = bytes.Clone(payload)
		}
	}
	return nil
}

func (s *quotaStore) setRoom(room int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.room = room
}

func (s *quotaStore) commitSizes() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.commits)
}

// persistBatch returns n artifacts whose distinct keys have one length, so
// their payloads have one size, and that size.
func persistBatch(t *testing.T, prefix string, n int) ([]*artifact, int) {
	t.Helper()
	c := qt.New(t)
	batch := make([]*artifact, n)
	for i := range batch {
		batch[i] = goldenArtifact(t)
		batch[i].key = fmt.Sprintf("%s-%03d", prefix, i)
	}
	data, err := encodeArtifact(batch[0])
	c.Assert(err, qt.IsNil)
	return batch, len(data)
}

// unbounded is larger than any batch these tests write.
const unbounded = 1 << 30

// startPersister starts a persister with limits and stops it when the test
// ends, so a failed assertion inside a bubble leaves no writer behind.
func startPersister(t *testing.T, store ArtifactStore, limits persistLimits) *Persister {
	t.Helper()
	persister := newPersister(store, 4, limits)
	t.Cleanup(func() {
		expired, cancel := context.WithCancel(context.Background())
		cancel()
		if err := persister.Close(expired); err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	})
	return persister
}

func TestPersisterCommitsInBoundedChunks(t *testing.T) {
	_, size := persistBatch(t, "a", 1)
	tests := []struct {
		name                      string
		chunkBytes, chunkArtifact int
		artifacts                 int
		commits                   []int
	}{
		{name: "artifact bound", chunkBytes: unbounded, chunkArtifact: 3, artifacts: 7, commits: []int{3, 3, 1}},
		{name: "next payload exceeds the byte bound", chunkBytes: 2*size + size/2, chunkArtifact: 100, artifacts: 5,
			commits: []int{2, 2, 1}},
		{name: "byte bound reached exactly", chunkBytes: 2 * size, chunkArtifact: 100, artifacts: 5, commits: []int{2, 2, 1}},
		{name: "payload larger than the byte bound", chunkBytes: size / 2, chunkArtifact: 100, artifacts: 3,
			commits: []int{1, 1, 1}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			batch, _ := persistBatch(t, "a", test.artifacts)
			store := newQuotaStore(unbounded)
			persister := startPersister(t, store,
				persistLimits{chunkBytes: test.chunkBytes, chunkArtifacts: test.chunkArtifact, retryArtifacts: 10})
			persister.save(batch)
			c.Assert(countsOf(closePersister(t, persister)), qt.Equals, PersisterStats{Saved: int64(test.artifacts)})
			c.Assert(store.commitSizes(), qt.DeepEquals, test.commits)
			c.Assert(store.keys(), qt.HasLen, test.artifacts)
		})
	}
}

func TestPersisterRetriesRefusedArtifactsAfterALaterSave(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		first, size := persistBatch(t, "a", 7)
		later, _ := persistBatch(t, "b", 1)
		last, _ := persistBatch(t, "c", 1)
		store := newQuotaStore(4 * size)
		persister := startPersister(t, store, persistLimits{chunkBytes: unbounded, chunkArtifacts: 2, retryArtifacts: 100})

		// A batch larger than the room saves the chunks that fit.
		persister.save(first)
		synctest.Wait()
		c.Assert(countsOf(persister.Stats()), qt.Equals, PersisterStats{Saved: 4, Failed: 3})
		c.Assert(store.commitSizes(), qt.DeepEquals, []int{2, 2, 2, 1})

		// Once there is room, the next successful commit retries the refused
		// artifacts.
		store.setRoom(unbounded)
		persister.save(later)
		synctest.Wait()
		c.Assert(countsOf(persister.Stats()), qt.Equals, PersisterStats{Saved: 8, Failed: 3, Retried: 3})
		c.Assert(store.commitSizes(), qt.DeepEquals, []int{2, 2, 2, 1, 1, 2, 1})

		// They are retried once: nothing is left for the next save.
		persister.save(last)
		c.Assert(countsOf(closePersister(t, persister)), qt.Equals, PersisterStats{Saved: 9, Failed: 3, Retried: 3})
		c.Assert(store.keys(), qt.HasLen, 9)
	})
}

func TestPersisterDoesNotRetryWhileTheStoreRefuses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		first, size := persistBatch(t, "a", 5)
		second, _ := persistBatch(t, "b", 3)
		third, _ := persistBatch(t, "c", 1)
		store := newQuotaStore(2 * size)
		persister := startPersister(t, store, persistLimits{chunkBytes: unbounded, chunkArtifacts: 2, retryArtifacts: 100})

		// A commit that succeeded before the refusals triggers no retry.
		persister.save(first)
		synctest.Wait()
		c.Assert(countsOf(persister.Stats()), qt.Equals, PersisterStats{Saved: 2, Failed: 3})

		// Each refused chunk costs one commit, and none is repeated.
		persister.save(second)
		persister.save(third)
		c.Assert(countsOf(closePersister(t, persister)), qt.Equals, PersisterStats{Saved: 2, Failed: 7})
		c.Assert(store.commitSizes(), qt.DeepEquals, []int{2, 2, 1, 2, 1, 1})
	})
}

func TestPersisterBoundsTheArtifactsKeptForARetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		refused, _ := persistBatch(t, "a", 5)
		later, _ := persistBatch(t, "b", 1)
		store := newQuotaStore(0)
		persister := startPersister(t, store, persistLimits{chunkBytes: unbounded, chunkArtifacts: 2, retryArtifacts: 2})

		persister.save(refused)
		synctest.Wait()
		c.Assert(countsOf(persister.Stats()), qt.Equals, PersisterStats{Failed: 5, RetryDropped: 3})

		store.setRoom(unbounded)
		persister.save(later)
		c.Assert(countsOf(closePersister(t, persister)), qt.Equals,
			PersisterStats{Saved: 3, Failed: 5, Retried: 2, RetryDropped: 3})
		c.Assert(store.keys(), qt.DeepEquals, []string{"a-000", "a-001", "b-000"})
	})
}

func TestPersisterCancelsARetryAtClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		refused, _ := persistBatch(t, "a", 2)
		later, _ := persistBatch(t, "b", 1)
		store := newQuotaStore(0)
		// Two refused commits and the later save come first.
		store.blockAt = 4
		persister := startPersister(t, store, persistLimits{chunkBytes: unbounded, chunkArtifacts: 1, retryArtifacts: 100})

		persister.save(refused)
		synctest.Wait()
		store.setRoom(unbounded)
		persister.save(later)
		<-store.entered
		// The retry is pending while it runs; the save before it is done.
		c.Assert(persister.Stats().Pending, qt.Equals, int64(2))

		expired, cancel := context.WithCancel(t.Context())
		cancel()
		c.Assert(persister.Close(expired), qt.ErrorIs, context.Canceled)
		// The canceled retry commit and the one it never started are failed,
		// and neither is kept for another retry.
		c.Assert(countsOf(persister.Stats()), qt.Equals, PersisterStats{Saved: 1, Failed: 4, Retried: 2})
		c.Assert(store.commitSizes(), qt.DeepEquals, []int{1, 1, 1, 1})
		c.Assert(store.keys(), qt.DeepEquals, []string{"b-000"})
	})
}
