//go:build linux

package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// Background verification would race the tests that count queued opens, so
// it is off in this package's tests. The tests below turn it on themselves.
func TestMain(m *testing.M) {
	fanotifyIdleDelay.Store(0)
	os.Exit(m.Run())
}

func settleIdleAfter(t *testing.T, delay time.Duration) {
	t.Helper()
	previous := fanotifyIdleDelay.Swap(int64(delay))
	t.Cleanup(func() { fanotifyIdleDelay.Store(previous) })
}

func queuedOpens(t *testing.T, journal *SnapshotJournal) int {
	t.Helper()
	group := journal.platform.files.group
	group.mu.Lock()
	defer group.mu.Unlock()
	return len(journal.platform.files.opens)
}

func awaitQueuedOpens(t *testing.T, journal *SnapshotJournal, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for queuedOpens(t, journal) != want {
		if time.Now().After(deadline) {
			t.Fatalf("the journal still has %d queued opens, want %d", queuedOpens(t, journal), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func readTestFile(t *testing.T, path string) {
	t.Helper()
	// #nosec G304 -- The file is in the test's own temporary directory.
	if _, err := os.ReadFile(path); err != nil {
		t.Fatal(err)
	}
}

func TestFanotifyIdleJournalVerifiesQueuedOpensBeforeTheNextCheck(t *testing.T) {
	root, _ := fanotifySourceTree(t, 16)
	journal := trackFanotify(t, root)
	for _, name := range []string{"source_03.go", "source_05.go", "source_11.go"} {
		readTestFile(t, filepath.Join(root, name))
	}
	// The reader queues the opens on its own, so wait for them before
	// expecting them to go away.
	awaitQueuedOpens(t, journal, 3)
	settleIdleAfter(t, 20*time.Millisecond)
	readTestFile(t, filepath.Join(root, "source_12.go"))
	awaitQueuedOpens(t, journal, 0)
	// The verifier takes the opens before it checks them and holds the
	// journal until it is done.
	journal.platform.mu.Lock()
	dirty := journal.platform.dirty
	journal.platform.mu.Unlock()
	if dirty {
		t.Fatal("verifying unchanged files made the journal dirty")
	}
	if current, err := journal.Current(t.Context()); err != nil || !current {
		t.Fatalf("after the idle verification the journal is current=%v err=%v", current, err)
	}

	// A change found while idle must still fail the next check.
	path := filepath.Join(root, "source_05.go")
	if err := os.WriteFile(path, []byte("package changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if current, err := journal.Current(t.Context()); err != nil || current {
		t.Fatalf("after a write the journal is current=%v err=%v", current, err)
	}
}

func TestFanotifyIdleVerificationGivesWayToTheJournalOwner(t *testing.T) {
	settleIdleAfter(t, 20*time.Millisecond)
	root, _ := fanotifySourceTree(t, 16)
	journal := trackFanotify(t, root)
	journal.platform.mu.Lock()
	readTestFile(t, filepath.Join(root, "source_07.go"))
	awaitQueuedOpens(t, journal, 1)
	// Let several idle periods pass while the owner holds the journal.
	time.Sleep(200 * time.Millisecond)
	if opens := queuedOpens(t, journal); opens != 1 {
		journal.platform.mu.Unlock()
		t.Fatalf("the idle verification took %d opens from a journal in use", 1-opens)
	}
	journal.platform.mu.Unlock()
	// The next read starts another idle period, which the journal can use.
	readTestFile(t, filepath.Join(root, "source_08.go"))
	awaitQueuedOpens(t, journal, 0)
	if current, err := journal.Current(t.Context()); err != nil || !current {
		t.Fatalf("the journal is current=%v err=%v", current, err)
	}
}

func TestFanotifyIdleVerificationStaysOffWithoutADelay(t *testing.T) {
	settleIdleAfter(t, 0)
	root, _ := fanotifySourceTree(t, 4)
	journal := trackFanotify(t, root)
	readTestFile(t, filepath.Join(root, "source_02.go"))
	awaitQueuedOpens(t, journal, 1)
	time.Sleep(100 * time.Millisecond)
	if opens := queuedOpens(t, journal); opens != 1 {
		t.Fatalf("with the delay off, %d opens are queued, want 1", opens)
	}
}

// Each idle verification opens the files it checks, and those opens reach
// every journal that tracks the same files. They must settle there instead of
// starting another round, or idle journals would keep verifying each other.
func TestFanotifyIdleVerificationOfOverlappingJournalsComesToRest(t *testing.T) {
	settleIdleAfter(t, 20*time.Millisecond)
	root, _ := fanotifySourceTree(t, 64)
	journals := []*SnapshotJournal{trackFanotify(t, root), trackFanotify(t, root), trackFanotify(t, root)}
	var calls atomic.Int64
	group := journals[0].platform.files.group
	group.mu.Lock()
	for _, journal := range journals {
		verify := journal.platform.files.idle
		journal.platform.files.idle = func() {
			calls.Add(1)
			verify()
		}
	}
	group.mu.Unlock()
	for index := range 64 {
		readTestFile(t, filepath.Join(root, fmt.Sprintf("source_%02d.go", index)))
	}
	for _, journal := range journals {
		awaitQueuedOpens(t, journal, 0)
	}
	// Let any verification still in progress finish and its opens arrive.
	time.Sleep(300 * time.Millisecond)
	before := calls.Load()
	time.Sleep(500 * time.Millisecond)
	if after := calls.Load(); after != before {
		t.Fatalf("idle verifications kept running after the opens settled: %d more in 500 ms", after-before)
	}
	for index, journal := range journals {
		if opens := queuedOpens(t, journal); opens != 0 {
			t.Fatalf("journal %d has %d queued opens at rest", index, opens)
		}
		if current, err := journal.Current(t.Context()); err != nil || !current {
			t.Fatalf("journal %d is current=%v err=%v", index, current, err)
		}
	}
}
