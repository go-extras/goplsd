//go:build !linux

package watch

import (
	"context"
	"io/fs"
	"os"
)

type platformSnapshotJournal struct{}

func newPlatformSnapshotJournal(Options) *platformSnapshotJournal { return nil }
func (*platformSnapshotJournal) watchDirectory(string)            {}
func (*platformSnapshotJournal) watchFile(*os.Root, string, string, fs.FileInfo, Fingerprint) {
}
func (*platformSnapshotJournal) invalidate() {}
func (*platformSnapshotJournal) current(context.Context) (bool, error) {
	return false, nil
}
func (*platformSnapshotJournal) close() error { return nil }
