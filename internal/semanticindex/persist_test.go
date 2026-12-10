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
	"sync/atomic"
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
	owner := new(persistOwner)
	batch := []*artifact{goldenArtifact(t)}

	persister.save(owner, batch) // the writer takes it and waits in the store
	<-store.entered
	if got := persister.Stats().Pending; got != 1 {
		t.Fatalf("pending while the store write runs: %d", got)
	}
	persister.save(owner, batch) // fills the queue
	done := make(chan struct{})
	go func() {
		persister.save(owner, batch) // no room: dropped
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
	persister.save(owner, batch) // after Close: dropped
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
	owner := new(persistOwner)
	plain := goldenArtifact(t)
	plain.key = "plain"
	plain.facts = &plainFacts{}
	persister.save(owner, []*artifact{plain, goldenArtifact(t)})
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
	// refuseEvery, when set, refuses every commit whose number it divides.
	refuseEvery int
	// observe, when set, runs at the start and at the end of every commit.
	observe func()
}

func newQuotaStore(room int) *quotaStore {
	return &quotaStore{memoryStore: newMemoryStore(), room: room, entered: make(chan struct{}), release: make(chan struct{})}
}

func (s *quotaStore) SaveArtifacts(ctx context.Context, payloads map[string][]byte) error {
	if s.observe != nil {
		s.observe()
		defer s.observe()
	}
	s.mu.Lock()
	s.commits = append(s.commits, len(payloads))
	number := len(s.commits)
	block := number == s.blockAt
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
	if s.refuseEvery > 0 && number%s.refuseEvery == 0 {
		return errNoRoom
	}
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
			owner := new(persistOwner)
			persister.save(owner, batch)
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
		owner := new(persistOwner)

		// A batch larger than the room saves the chunks that fit.
		persister.save(owner, first)
		synctest.Wait()
		c.Assert(countsOf(persister.Stats()), qt.Equals, PersisterStats{Saved: 4, Failed: 3})
		c.Assert(store.commitSizes(), qt.DeepEquals, []int{2, 2, 2, 1})

		// Once there is room, the next successful commit retries the refused
		// artifacts.
		store.setRoom(unbounded)
		persister.save(owner, later)
		synctest.Wait()
		c.Assert(countsOf(persister.Stats()), qt.Equals, PersisterStats{Saved: 8, Failed: 3, Retried: 3})
		c.Assert(store.commitSizes(), qt.DeepEquals, []int{2, 2, 2, 1, 1, 2, 1})

		// They are retried once: nothing is left for the next save.
		persister.save(owner, last)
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
		owner := new(persistOwner)

		// A commit that succeeded before the refusals triggers no retry.
		persister.save(owner, first)
		synctest.Wait()
		c.Assert(countsOf(persister.Stats()), qt.Equals, PersisterStats{Saved: 2, Failed: 3})

		// Each refused chunk costs one commit, and none is repeated.
		persister.save(owner, second)
		persister.save(owner, third)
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
		owner := new(persistOwner)

		persister.save(owner, refused)
		synctest.Wait()
		c.Assert(countsOf(persister.Stats()), qt.Equals, PersisterStats{Failed: 5, RetryDropped: 3})

		store.setRoom(unbounded)
		persister.save(owner, later)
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
		owner := new(persistOwner)

		persister.save(owner, refused)
		synctest.Wait()
		store.setRoom(unbounded)
		persister.save(owner, later)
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

func TestPersisterReleasesOnlyTheArtifactsOfAClosedEngine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		dropped, _ := persistBatch(t, "a", 3)
		late, _ := persistBatch(t, "b", 4)
		staying, _ := persistBatch(t, "c", 2)
		next, _ := persistBatch(t, "d", 1)
		store := newQuotaStore(0)
		// The two engines' refusals fill the retry bound.
		persister := startPersister(t, store, persistLimits{chunkBytes: unbounded, chunkArtifacts: 2, retryArtifacts: 5})
		closed, open := New(Config{Persister: persister}), New(Config{Persister: persister})

		persister.save(closed.owner, dropped)
		persister.save(open.owner, staying)
		synctest.Wait()
		c.Assert(countsOf(persister.Stats()), qt.Equals, PersisterStats{Failed: 5})

		// The idle writer releases the closed engine's artifacts at once and
		// keeps none of its later refusals, which count as released rather
		// than as dropped by the bound even beyond the room left.
		closed.Close()
		synctest.Wait()
		c.Assert(countsOf(persister.Stats()), qt.Equals, PersisterStats{Failed: 5, RetryReleased: 3})
		persister.save(closed.owner, late)
		synctest.Wait()
		c.Assert(countsOf(persister.Stats()), qt.Equals, PersisterStats{Failed: 9, RetryReleased: 7})

		// The other engine's artifacts are retried after the next success.
		store.setRoom(unbounded)
		persister.save(open.owner, next)
		c.Assert(countsOf(closePersister(t, persister)), qt.Equals,
			PersisterStats{Saved: 3, Failed: 9, Retried: 2, RetryReleased: 7})
		c.Assert(store.commitSizes(), qt.DeepEquals, []int{2, 1, 2, 2, 2, 1, 2})
		c.Assert(store.keys(), qt.DeepEquals, []string{"c-000", "c-001", "d-000"})
	})
}

func TestPersisterReleasesWhileACommitRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		refused, _ := persistBatch(t, "a", 2)
		other, _ := persistBatch(t, "b", 1)
		store := newQuotaStore(0)
		// The two refused commits come first.
		store.blockAt = 3
		persister := startPersister(t, store, persistLimits{chunkBytes: unbounded, chunkArtifacts: 1, retryArtifacts: 100})
		closed, open := New(Config{Persister: persister}), New(Config{Persister: persister})

		persister.save(closed.owner, refused)
		synctest.Wait()
		store.setRoom(unbounded)
		persister.save(open.owner, other)
		<-store.entered
		c.Assert(persister.Stats().Pending, qt.Equals, int64(1))
		closed.Close()
		close(store.release)
		synctest.Wait()
		// The commit made the refused artifacts due, and the writer released
		// them before it took the retry.
		c.Assert(countsOf(persister.Stats()), qt.Equals, PersisterStats{Saved: 1, Failed: 2, RetryReleased: 2})
		c.Assert(store.commitSizes(), qt.DeepEquals, []int{1, 1, 1})
		c.Assert(store.keys(), qt.DeepEquals, []string{"b-000"})
	})
}

func TestPersisterFinishesARetryOfAClosedEngine(t *testing.T) {
	_, size := persistBatch(t, "a", 1)
	tests := []struct {
		name string
		// room is what the store accepts after the refusals: the later
		// save's payload alone, or everything.
		room int
		want PersisterStats
		keys []string
	}{
		{name: "retry saved", room: unbounded, want: PersisterStats{Saved: 3, Failed: 2, Retried: 2},
			keys: []string{"a-000", "a-001", "b-000"}},
		{name: "retry refused", room: size, want: PersisterStats{Saved: 1, Failed: 4, Retried: 2, RetryReleased: 2},
			keys: []string{"b-000"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := qt.New(t)
				refused, _ := persistBatch(t, "a", 2)
				later, _ := persistBatch(t, "b", 1)
				store := newQuotaStore(0)
				// Two refused commits and the later save come first; the
				// retry's first commit waits.
				store.blockAt = 4
				persister := startPersister(t, store,
					persistLimits{chunkBytes: unbounded, chunkArtifacts: 1, retryArtifacts: 100})
				closed, open := New(Config{Persister: persister}), New(Config{Persister: persister})

				persister.save(closed.owner, refused)
				synctest.Wait()
				store.setRoom(test.room)
				persister.save(open.owner, later)
				<-store.entered
				c.Assert(persister.Stats().Pending, qt.Equals, int64(2))
				closed.Close()
				close(store.release)
				synctest.Wait()
				// The retry runs to its end; what the store refuses again is
				// released rather than kept.
				c.Assert(countsOf(persister.Stats()), qt.Equals, test.want)
				c.Assert(store.commitSizes(), qt.DeepEquals, []int{1, 1, 1, 1, 1})
				c.Assert(store.keys(), qt.DeepEquals, test.keys)
			})
		})
	}
}

func TestPersisterReleasesWhenTheQueueIsFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		refused, _ := persistBatch(t, "a", 1)
		queued, _ := persistBatch(t, "b", 6)
		store := newQuotaStore(0)
		store.blockAt = 2
		persister := startPersister(t, store, persistLimits{chunkBytes: unbounded, chunkArtifacts: 1, retryArtifacts: 100})
		closed, open := New(Config{Persister: persister}), New(Config{Persister: persister})

		persister.save(closed.owner, refused)
		synctest.Wait()
		store.setRoom(unbounded)
		// The writer waits in the store with the first batch, four fill the
		// queue, and the last is dropped.
		for i := range queued {
			persister.save(open.owner, queued[i:i+1])
			if i == 0 {
				<-store.entered
			}
		}
		c.Assert(countsOf(persister.Stats()), qt.Equals, PersisterStats{Dropped: 1, Failed: 1, Pending: 5})

		done := make(chan struct{})
		go func() {
			closed.Close()
			close(done)
		}()
		synctest.Wait()
		select {
		case <-done:
		default:
			c.Fatal("Close waited for the writer or for room in the queue")
		}
		close(store.release)
		synctest.Wait()
		c.Assert(countsOf(persister.Stats()), qt.Equals, PersisterStats{Saved: 5, Dropped: 1, Failed: 1, RetryReleased: 1})
		c.Assert(store.keys(), qt.DeepEquals, []string{"b-000", "b-001", "b-002", "b-003", "b-004"})
	})
}

func TestPersisterClosesAfterAnEngineCloses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		refused, _ := persistBatch(t, "a", 2)
		store := newQuotaStore(0)
		persister := startPersister(t, store, persistLimits{chunkBytes: unbounded, chunkArtifacts: 2, retryArtifacts: 100})
		closed := New(Config{Persister: persister})

		persister.save(closed.owner, refused)
		synctest.Wait()
		// The writer may stop before it takes the wake signal; it releases
		// the artifacts either way.
		closed.Close()
		want := PersisterStats{Failed: 2, RetryReleased: 2}
		c.Assert(countsOf(closePersister(t, persister)), qt.Equals, want)

		// An engine that closes after its persister returns at once.
		closed.Close()
		New(Config{Persister: persister}).Close()
		c.Assert(countsOf(persister.Stats()), qt.Equals, want)
	})
}

// agreesWithPending reports whether stats can be one state of a persister
// given the artifacts. The artifacts it has not finished are pending, so its
// outcomes less its retries lie between given-Pending and given, and equal
// given whenever nothing is pending.
func agreesWithPending(stats PersisterStats, given int64) bool {
	accounted := stats.Saved + stats.Failed + stats.Dropped - stats.Retried
	return given-stats.Pending <= accounted && accounted <= given
}

func TestPersisterStatsAgreeWithPendingInEveryCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		store := newQuotaStore(unbounded)
		// Every second commit is refused, so successes make retries due; the
		// seventh waits while the queue fills.
		store.refuseEvery, store.blockAt = 2, 7
		persister := startPersister(t, store, persistLimits{chunkBytes: unbounded, chunkArtifacts: 1, retryArtifacts: 100})
		closed, open := New(Config{Persister: persister}), New(Config{Persister: persister})
		var given atomic.Int64
		var mu sync.Mutex
		var seen []PersisterStats
		snapshot := func() {
			stats := persister.Stats()
			mu.Lock()
			defer mu.Unlock()
			seen = append(seen, stats)
			if !agreesWithPending(stats, given.Load()) {
				t.Errorf("stats %+v do not agree with %d given artifacts", stats, given.Load())
			}
		}
		store.observe = snapshot
		save := func(owner *persistOwner, prefix string, n int) {
			batch, _ := persistBatch(t, prefix, n)
			given.Add(int64(n))
			persister.save(owner, batch)
		}

		// One refused artifact is retried and refused again, then released
		// with its engine.
		save(closed.owner, "a", 3)
		synctest.Wait()
		closed.Close()
		synctest.Wait()
		save(open.owner, "b", 2)
		synctest.Wait()
		snapshot()
		c.Assert(countsOf(persister.Stats()), qt.Equals, PersisterStats{Saved: 3, Failed: 3, Retried: 1, RetryReleased: 1})

		// While a commit waits, four batches fill the queue and one is
		// dropped. Each later success retries b-001, which is refused again.
		save(open.owner, "c", 1)
		<-store.entered
		for i := range 5 {
			save(open.owner, fmt.Sprintf("d%d", i), 1)
		}
		snapshot()
		close(store.release)
		synctest.Wait()
		open.Close()
		got := closePersister(t, persister)
		snapshot()
		c.Assert(countsOf(got), qt.Equals, PersisterStats{Saved: 8, Dropped: 1, Failed: 8, Retried: 6, RetryReleased: 2})
		// Every refusal ended in a retry or a release: nothing is kept.
		c.Assert(got.Failed, qt.Equals, got.Retried+got.RetryDropped+got.RetryReleased)
		c.Assert(store.commitSizes(), qt.HasLen, 16)
		mu.Lock()
		defer mu.Unlock()
		// Two snapshots in each commit and three between the steps.
		c.Assert(seen, qt.HasLen, 35)
	})
}

func TestPersisterStatsAreOneStateForAConcurrentReader(t *testing.T) {
	c := qt.New(t)
	const batches, size = 32, 3
	store := newQuotaStore(unbounded)
	store.refuseEvery, store.blockAt = 2, 1
	persister := newPersister(store, batches, persistLimits{chunkBytes: unbounded, chunkArtifacts: 1, retryArtifacts: 100})
	owner := new(persistOwner)
	for i := range batches {
		batch, _ := persistBatch(t, fmt.Sprintf("p%02d", i), size)
		persister.save(owner, batch)
	}
	// Every batch is queued before the writer goes on, so the reader knows
	// what the persister was given.
	<-store.entered
	stop, done := make(chan struct{}), make(chan []PersisterStats)
	go func() {
		var wrong []PersisterStats
		for {
			select {
			case <-stop:
				done <- wrong
				return
			default:
			}
			if stats := persister.Stats(); !agreesWithPending(stats, batches*size) {
				wrong = append(wrong, stats)
			}
		}
	}()
	close(store.release)
	got := closePersister(t, persister)
	close(stop)
	c.Assert(<-done, qt.HasLen, 0)
	c.Assert(got.Pending, qt.Equals, int64(0))
	c.Assert(got.Retried > 0, qt.IsTrue, qt.Commentf("%+v", got))
	c.Assert(agreesWithPending(got, batches*size), qt.IsTrue, qt.Commentf("%+v", got))
}
