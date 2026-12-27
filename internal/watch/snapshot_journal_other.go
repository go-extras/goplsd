//go:build !linux

package watch

import (
	"context"
	"io/fs"
	"os"
	"time"
)

type platformSnapshotJournal struct{}

type journalSetup struct{}

func (*journalSetup) open(Options) *platformSnapshotJournal               { return nil }
func (*journalSetup) fullScans() string                                   { return "" }
func (*journalSetup) allowDirectories()                                   {}
func (*platformSnapshotJournal) walkDue() bool                            { return false }
func (*platformSnapshotJournal) walkedSince(time.Time)                    {}
func (*platformSnapshotJournal) watchDirectory(string)                    {}
func (*platformSnapshotJournal) watchOpenedDirectory(string, fs.FileInfo) {}
func (*platformSnapshotJournal) watchDirectoryFor(string, string)         {}
func (*platformSnapshotJournal) invalidate()                              {}
func (*platformSnapshotJournal) settle()                                  {}
func (*platformSnapshotJournal) hasCoverage() bool                        { return false }
func (*platformSnapshotJournal) watchFile(context.Context, *os.Root, string, string, fs.FileInfo, fs.FileInfo, Fingerprint, []byte) error {
	return nil
}
func (*platformSnapshotJournal) readFile(context.Context, *os.Root, string, string, fs.FileInfo, [reuseIdentitySize]byte, []byte) (Fingerprint, fs.FileInfo, bool) {
	return Fingerprint{}, nil, false
}
func (*platformSnapshotJournal) current(context.Context) (bool, error) {
	return false, nil
}
func (*platformSnapshotJournal) observe(context.Context, Options, Snapshot) (Snapshot, bool, error) {
	return Snapshot{}, false, nil
}
func (*platformSnapshotJournal) close() error { return nil }
