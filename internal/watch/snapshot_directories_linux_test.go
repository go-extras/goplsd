//go:build linux

package watch

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"
)

// sharedAndOwn returns a directory tree that stands for the SDK and module
// cache, and options for checkouts that all read it.
func sharedAndOwn(t *testing.T, checkouts int) (shared string, options []Options) {
	t.Helper()
	c := qt.New(t)
	shared = t.TempDir()
	for i := range 8 {
		dir := filepath.Join(shared, fmt.Sprintf("module%d", i))
		c.Assert(os.Mkdir(dir, 0o700), qt.IsNil)
		write(t, filepath.Join(dir, "source.go"), "package module\n")
	}
	for range checkouts {
		root := t.TempDir()
		c.Assert(os.Mkdir(filepath.Join(root, "nested"), 0o700), qt.IsNil)
		write(t, filepath.Join(root, "nested", "source.go"), "package nested\n")
		o := testOptions(root)
		o.Roots = append(o.Roots, shared)
		options = append(options, o)
	}
	return shared, options
}

func trackDirectories(t *testing.T, options Options) *SnapshotJournal {
	t.Helper()
	journal := trackFanotifyWith(t, options)
	qt.New(t).Assert(journal.platform.directories, qt.IsNotNil)
	return journal
}

// kernelWatches counts the watches of an inotify instance as the kernel
// reports them.
func kernelWatches(t *testing.T, fd int) int {
	t.Helper()
	data, err := os.ReadFile("/proc/self/fdinfo/" + strconv.Itoa(fd))
	qt.New(t).Assert(err, qt.IsNil)
	return bytes.Count(data, []byte("inotify wd:"))
}

func requireCurrent(t *testing.T, journal *SnapshotJournal, want bool, name string) {
	t.Helper()
	current, err := journal.Current(t.Context())
	c := qt.New(t)
	c.Assert(err, qt.IsNil)
	c.Assert(current, qt.Equals, want, qt.Commentf("%s", name))
}

// Ten checkouts that use the same modules must not pay for the module
// directories ten times. The kernel limits watches per user.
func TestJournalsShareDirectoryWatches(t *testing.T) {
	c := qt.New(t)
	const checkouts, sharedDirectories, ownDirectories = 10, 9, 2
	_, options := sharedAndOwn(t, checkouts)
	journals := make([]*SnapshotJournal, 0, checkouts)
	for _, o := range options {
		journals = append(journals, trackDirectories(t, o))
	}
	group := journals[0].platform.directories.group
	c.Assert(kernelWatches(t, group.fd), qt.Equals, sharedDirectories+checkouts*ownDirectories)

	// A closed journal gives back only what nobody else watches.
	c.Assert(journals[0].Close(), qt.IsNil)
	c.Assert(kernelWatches(t, group.fd), qt.Equals, sharedDirectories+(checkouts-1)*ownDirectories)
	for i, journal := range journals[1:] {
		requireCurrent(t, journal, true, fmt.Sprintf("journal %d after another closed", i+1))
	}
	for _, journal := range journals[1:] {
		c.Assert(journal.Close(), qt.IsNil)
	}
	_, err := unix.FcntlInt(uintptr(group.fd), unix.F_GETFD, 0)
	c.Assert(err, qt.ErrorIs, unix.EBADF)
}

func TestDirectoryEventsReachTheJournalsThatTrackThem(t *testing.T) {
	shared, options := sharedAndOwn(t, 3)
	first, second, third := trackDirectories(t, options[0]), trackDirectories(t, options[1]), trackDirectories(t, options[2])
	write(t, filepath.Join(options[0].Roots[0], "added.go"), "package added\n")
	requireCurrent(t, first, false, "the changed checkout")
	requireCurrent(t, second, true, "a sibling")
	requireCurrent(t, third, true, "another sibling")

	write(t, filepath.Join(shared, "module3", "added.go"), "package module\n")
	requireCurrent(t, second, false, "a sibling after a shared change")
	requireCurrent(t, third, false, "another sibling after a shared change")
}

// A new journal reads the directories after it joins, so it already sees an
// earlier change. The journals that were there before still have to report it.
func TestNewJournalIgnoresEarlierDirectoryEvents(t *testing.T) {
	shared, options := sharedAndOwn(t, 2)
	before := trackDirectories(t, options[0])
	write(t, filepath.Join(shared, "module1", "added.go"), "package module\n")
	after := trackDirectories(t, options[1])
	requireCurrent(t, after, true, "the new journal")
	requireCurrent(t, before, false, "the earlier journal")
}

// A directory can be replaced right after the kernel has accepted its watch.
// The journal then holds a watch on the old directory and must say so.
func TestReplacedDirectoryInvalidatesAJoiningJournal(t *testing.T) {
	c := qt.New(t)
	shared, options := sharedAndOwn(t, 2)
	before := trackDirectories(t, options[0])
	target := filepath.Join(shared, "module5")
	replaced := false
	pinned, err := Pin(options[1])
	c.Assert(err, qt.IsNil)
	setup := &journalSetup{install: func(fd int, path string, mask uint32) (int, error) {
		watch, err := unix.InotifyAddWatch(fd, path, mask)
		if err == nil && path == target && !replaced {
			replaced = true
			c.Check(os.Rename(target, target+".old"), qt.IsNil)
			c.Check(os.Mkdir(target, 0o700), qt.IsNil)
			c.Check(os.Rename(target+".old", filepath.Join(t.TempDir(), "old")), qt.IsNil)
		}
		return watch, err
	}}
	journal := setup.open(pinned)
	c.Assert(journal, qt.IsNotNil)
	defer func() { c.Check(journal.close(), qt.IsNil) }()
	for _, dir := range []string{shared, target} {
		journal.watchDirectory(dir)
	}
	c.Assert(replaced, qt.IsTrue)
	current, err := journal.current(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(current, qt.IsFalse)
	requireCurrent(t, before, false, "the journal that already watched the directory")
}

func TestLostDirectoryEventsInvalidateEveryJournal(t *testing.T) {
	overflow := make([]byte, unix.SizeofInotifyEvent)
	binary.NativeEndian.PutUint32(overflow[0:4], ^uint32(0))
	binary.NativeEndian.PutUint32(overflow[4:8], unix.IN_Q_OVERFLOW)
	truncated := make([]byte, unix.SizeofInotifyEvent)
	binary.NativeEndian.PutUint32(truncated[12:16], 16)
	for _, row := range []struct {
		name string
		data []byte
		fail bool
	}{
		{"overflow", overflow, false},
		{"truncated name", truncated, true},
		{"short event", overflow[:7], true},
	} {
		t.Run(row.name, func(t *testing.T) {
			c := qt.New(t)
			_, options := sharedAndOwn(t, 2)
			first, second := trackDirectories(t, options[0]), trackDirectories(t, options[1])
			group := first.platform.directories.group
			group.mu.Lock()
			err := group.deliver(row.data)
			group.mu.Unlock()
			c.Assert(err != nil, qt.Equals, row.fail)
			requireCurrent(t, first, false, "first")
			requireCurrent(t, second, false, "second")
		})
	}
}

// A journal that nobody checks keeps a bounded number of events.
func TestUncheckedJournalKeepsABoundedQueue(t *testing.T) {
	c := qt.New(t)
	watches := &directoryWatches{}
	for i := range directoryEventLimit {
		event := directoryEvent{watch: 1, mask: unix.IN_MODIFY, name: strconv.Itoa(i)}
		watches.queue(event)
		watches.queue(event)
	}
	c.Assert(watches.events, qt.HasLen, directoryEventLimit)
	c.Assert(watches.lost, qt.IsFalse)
	watches.queue(directoryEvent{watch: 1, mask: unix.IN_CREATE})
	c.Assert(watches.events, qt.HasLen, 0)
	c.Assert(watches.lost, qt.IsTrue)
}

// Every removed watch queues an event. A large checkout that closes must not
// overflow the queue and so invalidate the journals that remain.
func TestLargeCloseKeepsOtherJournalsCurrent(t *testing.T) {
	c := qt.New(t)
	data, err := os.ReadFile("/proc/sys/fs/inotify/max_queued_events")
	c.Assert(err, qt.IsNil)
	limit, err := strconv.Atoi(strings.TrimSpace(string(data)))
	c.Assert(err, qt.IsNil)
	if limit > 20000 {
		t.Skipf("the queue holds %d events", limit)
	}
	_, options := sharedAndOwn(t, 2)
	keep := trackDirectories(t, options[0])
	large := trackDirectories(t, options[1])
	root := t.TempDir()
	watches := large.platform.directories
	for i := range limit + 1000 {
		dir := filepath.Join(root, strconv.Itoa(i))
		c.Assert(os.Mkdir(dir, 0o700), qt.IsNil)
		if _, err := watches.add(unix.InotifyAddWatch, dir, snapshotDirectoryMask); errors.Is(err, unix.ENOSPC) {
			t.Skip("the watch limit of this user is too low")
		} else {
			c.Assert(err, qt.IsNil)
		}
	}
	c.Assert(large.Close(), qt.IsNil)
	requireCurrent(t, keep, true, "the remaining journal")
}

func TestCanceledCheckOfDirectoryEvents(t *testing.T) {
	c := qt.New(t)
	_, options := sharedAndOwn(t, 1)
	journal := trackDirectories(t, options[0])
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	current, err := journal.Current(ctx)
	c.Assert(err, qt.ErrorIs, context.Canceled)
	c.Assert(current, qt.IsFalse)
}
