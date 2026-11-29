//go:build goplsd_backend_qualification

package server

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"golang.org/x/tools/gopls/internal/cache"
	"golang.org/x/tools/gopls/internal/filewatcher"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/settings"
)

// This characterizes the pinned native ownership defect. Managed keepers reject
// server-side watching and use their client-owned registrations instead.
func TestGoplsdNativeWatcherLifetime(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	for iteration := range 3 {
		before := goplsdInotifyDescriptors()
		events := make(chan struct{}, 8)
		watcher, err := filewatcher.New(settings.FileWatcherFSNotify, nil, func([]protocol.FileEvent) {
			select {
			case events <- struct{}{}:
			default:
			}
		}, func(error) {})
		if err != nil {
			t.Fatal(err)
		}
		closed := false
		closeWatcher := func() error {
			if closed {
				return nil
			}
			closed = true
			return watcher.Close()
		}
		t.Cleanup(func() {
			if err := closeWatcher(); err != nil {
				t.Error(err)
			}
		})
		if err := watcher.WatchDir(dir); err != nil {
			t.Fatal(err)
		}
		s := New(cache.NewSession(ctx, cache.New(nil)), nil, settings.DefaultOptions()).(*server)
		s.state = serverInitialized
		s.fileWatcher = watcher
		if err := s.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		afterShutdown := goplsdInotifyDescriptors()
		if err := os.WriteFile(filepath.Join(dir, "event.go"), []byte("package fixture\n"), 0600); err != nil {
			t.Fatal(err)
		}
		select {
		case <-events:
		case <-time.After(3 * time.Second):
			t.Fatal("native watcher lifetime disposition changed; revisit patch ledger")
		}
		if err := closeWatcher(); err != nil {
			t.Fatal(err)
		}
		afterClose := goplsdInotifyDescriptors()
		if runtime.GOOS == "linux" && (afterShutdown != before+1 || afterClose != before) {
			t.Fatalf("unexpected watcher descriptor lifetime: %d %d %d", before, afterShutdown, afterClose)
		}
		t.Logf("iteration=%d nativeShutdownCallbackStillLive=true inotifyBefore=%d afterShutdown=%d afterExplicitClose=%d", iteration, before, afterShutdown, afterClose)
	}
}

func goplsdInotifyDescriptors() int {
	if runtime.GOOS != "linux" {
		return -1
	}
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return -1
	}
	count := 0
	for _, entry := range entries {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", entry.Name()))
		if err == nil && target == "anon_inode:inotify" {
			count++
		}
	}
	return count
}
