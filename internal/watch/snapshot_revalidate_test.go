package watch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
)

// revalidationFake verifies keys by opening a real file and drains one event
// per key verified since the previous drain, plus any injected events. Batch
// membership follows map iteration order, so injected events name keys by the
// batches recorded in members, never by a fixed key.
type revalidationFake struct {
	t        *testing.T
	path     string
	since    []int
	verified map[int]int
	batches  []int
	members  [][]int
	extra    func(batch int, members [][]int) map[int]int
	changed  int
	lost     bool
}

func newRevalidationFake(t *testing.T) *revalidationFake {
	path := filepath.Join(t.TempDir(), "source.go")
	write(t, path, "package source\n")
	return &revalidationFake{t: t, path: path, verified: make(map[int]int), changed: -1}
}

func (f *revalidationFake) proofs(count int) map[int]int {
	proofs := make(map[int]int, count)
	for key := range count {
		proofs[key] = key
	}
	return proofs
}

func (f *revalidationFake) verify(_ context.Context, key int) (*os.File, error) {
	f.since = append(f.since, key)
	f.verified[key]++
	return os.Open(f.path)
}

func (f *revalidationFake) drain() (map[int]int, bool, error) {
	batch := len(f.batches)
	f.batches = append(f.batches, len(f.since))
	f.members = append(f.members, f.since)
	opened := make(map[int]int, len(f.since))
	for _, key := range f.since {
		opened[key]++
	}
	f.since = nil
	if f.extra != nil {
		for key, count := range f.extra(batch, f.members) {
			opened[key] += count
		}
	}
	return opened, batch == f.changed, nil
}

func (f *revalidationFake) run(opens, proofs map[int]int) (bool, error) {
	return revalidateSnapshotOpenBatches(f.t.Context(), opens, proofs, f.verify,
		func(*os.File) bool { return !f.lost }, f.drain)
}

func openedKeys(keys ...int) map[int]int {
	opens := make(map[int]int, len(keys))
	for _, key := range keys {
		opens[key] = 1
	}
	return opens
}

func keyRange(count int) []int {
	keys := make([]int, count)
	for key := range keys {
		keys[key] = key
	}
	return keys
}

func TestSnapshotRevalidationBatchesManyOpens(t *testing.T) {
	c := qt.New(t)
	fake := newRevalidationFake(t)
	current, err := fake.run(openedKeys(keyRange(3*maxSimultaneousLeases+5)...), fake.proofs(400))
	c.Assert(err, qt.IsNil)
	c.Assert(current, qt.IsTrue)
	c.Assert(fake.batches, qt.DeepEquals, []int{maxSimultaneousLeases, maxSimultaneousLeases, maxSimultaneousLeases, 5})
	c.Assert(fake.verified, qt.HasLen, 3*maxSimultaneousLeases+5)
	for key, count := range fake.verified {
		c.Assert(count, qt.Equals, 1, qt.Commentf("key %d", key))
	}
}

func TestSnapshotRevalidationKeepsSmallOpenSetsInOneBatch(t *testing.T) {
	c := qt.New(t)
	fake := newRevalidationFake(t)
	current, err := fake.run(openedKeys(keyRange(maxSimultaneousLeases)...), fake.proofs(100))
	c.Assert(err, qt.IsNil)
	c.Assert(current, qt.IsTrue)
	c.Assert(fake.batches, qt.DeepEquals, []int{maxSimultaneousLeases})
}

func TestSnapshotRevalidationVerifiesFilesOpenedDuringABatchAgain(t *testing.T) {
	c := qt.New(t)
	fake := newRevalidationFake(t)
	// The second batch reports an open of a file that the first batch has
	// already released and of one that no batch has seen yet.
	released := -1
	fake.extra = func(batch int, members [][]int) map[int]int {
		if batch == 1 {
			released = members[0][0]
			return map[int]int{released: 1, 150: 1}
		}
		return nil
	}
	current, err := fake.run(openedKeys(keyRange(maxSimultaneousLeases+10)...), fake.proofs(200))
	c.Assert(err, qt.IsNil)
	c.Assert(current, qt.IsTrue)
	c.Assert(released >= 0, qt.IsTrue)
	c.Assert(fake.verified[released], qt.Equals, 2)
	c.Assert(fake.verified[150], qt.Equals, 1)
	c.Assert(fake.batches, qt.DeepEquals, []int{maxSimultaneousLeases, 10, 2})
}

// A reader such as gopls may open a file while a batch verifies it. That open
// must not discard the whole revalidation; the file is verified again under a
// lease of its own, and the snapshot is current once it shows one open.
func TestSnapshotRevalidationVerifiesAFileOpenedTwiceInItsBatchAgain(t *testing.T) {
	c := qt.New(t)
	fake := newRevalidationFake(t)
	reopened := -1
	fake.extra = func(batch int, members [][]int) map[int]int {
		if batch == 1 {
			reopened = members[1][3]
			return map[int]int{reopened: 1}
		}
		return nil
	}
	current, err := fake.run(openedKeys(keyRange(2*maxSimultaneousLeases)...), fake.proofs(200))
	c.Assert(err, qt.IsNil)
	c.Assert(current, qt.IsTrue)
	c.Assert(reopened >= 0, qt.IsTrue)
	c.Assert(fake.verified[reopened], qt.Equals, 2)
	c.Assert(fake.batches, qt.DeepEquals, []int{maxSimultaneousLeases, maxSimultaneousLeases, 1})
}

// When almost every tracked file was opened since the last check, the first
// pass alone needs nearly one verification per proof. Files that a reader
// reopens meanwhile must still fit: the retries have their own bound.
func TestSnapshotRevalidationVerifiesReopenedFilesWhenEveryFileWasOpened(t *testing.T) {
	c := qt.New(t)
	fake := newRevalidationFake(t)
	files := 2 * maxSimultaneousLeases
	var reopened []int
	fake.extra = func(batch int, members [][]int) map[int]int {
		if batch != 1 {
			return nil
		}
		reopened = append([]int(nil), members[0][:40]...)
		extra := make(map[int]int, len(reopened))
		for _, key := range reopened {
			extra[key] = 1
		}
		return extra
	}
	current, err := fake.run(openedKeys(keyRange(files)...), fake.proofs(files))
	c.Assert(err, qt.IsNil)
	c.Assert(current, qt.IsTrue)
	c.Assert(reopened, qt.HasLen, 40)
	for _, key := range reopened {
		c.Assert(fake.verified[key], qt.Equals, 2, qt.Commentf("key %d", key))
	}
}

func TestSnapshotRevalidationFailsClosed(t *testing.T) {
	opens := openedKeys(keyRange(2 * maxSimultaneousLeases)...)
	for _, tc := range []struct {
		name   string
		proofs int
		setup  func(*revalidationFake)
	}{
		{name: "change event in a later batch", proofs: 200, setup: func(f *revalidationFake) { f.changed = 1 }},
		{name: "missing open of a batch file", proofs: 200, setup: func(f *revalidationFake) {
			f.extra = func(batch int, members [][]int) map[int]int {
				if batch == 1 {
					return map[int]int{members[1][3]: -1}
				}
				return nil
			}
		}},
		{name: "batch file opened again in every batch", proofs: 200, setup: func(f *revalidationFake) {
			f.extra = func(batch int, members [][]int) map[int]int { return map[int]int{members[batch][0]: 1} }
		}},
		{name: "missing proof", proofs: 2*maxSimultaneousLeases - 1},
		{name: "lost lease", proofs: 200, setup: func(f *revalidationFake) { f.lost = true }},
		{name: "opens without end", proofs: 2 * maxSimultaneousLeases, setup: func(f *revalidationFake) {
			f.extra = func(batch int, _ [][]int) map[int]int { return map[int]int{batch % (2 * maxSimultaneousLeases): 1} }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			fake := newRevalidationFake(t)
			if tc.setup != nil {
				tc.setup(fake)
			}
			current, err := fake.run(opens, fake.proofs(tc.proofs))
			c.Assert(err, qt.IsNil)
			c.Assert(current, qt.IsFalse)
			total := 0
			for _, count := range fake.verified {
				total += count
			}
			c.Assert(total <= max(len(opens)+tc.proofs, maxSimultaneousLeases), qt.IsTrue, qt.Commentf("verified %d files", total))
		})
	}
}

func TestSnapshotRevalidationReturnsVerificationErrors(t *testing.T) {
	c := qt.New(t)
	fake := newRevalidationFake(t)
	failure := errors.New("read failed")
	current, err := revalidateSnapshotOpenBatches(t.Context(), openedKeys(1), fake.proofs(2),
		func(context.Context, int) (*os.File, error) { return nil, failure }, func(*os.File) bool { return true }, fake.drain)
	c.Assert(err, qt.ErrorIs, failure)
	c.Assert(current, qt.IsFalse)
}
