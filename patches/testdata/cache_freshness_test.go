//go:build goplsd_backend_qualification

package cache

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/tools/gopls/internal/protocol"
)

func TestGoplsdCacheSameTimestamp(t *testing.T) {
	t.Setenv("GOPLSD_MCP_TOKEN_FILE", "qualification-only")
	ctx := t.Context()
	shared := New(nil)
	path := filepath.Join(t.TempDir(), "source.go")
	stamp := time.Unix(1600000000, 0)
	write := func(value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	read := func() string {
		t.Helper()
		handle, err := shared.memoizedFS.ReadFile(ctx, protocol.URIFromPath(path))
		if err != nil {
			t.Fatal(err)
		}
		content, err := handle.Content()
		if err != nil {
			t.Fatal(err)
		}
		return string(content)
	}
	write("package fixture; const Value = 1\n")
	first := NewSession(ctx, shared)
	if got := read(); got != "package fixture; const Value = 1\n" {
		t.Fatal(got)
	}
	first.Shutdown(ctx)
	write("package fixture; const Value = 2\n")
	second := NewSession(ctx, shared)
	defer second.Shutdown(ctx)
	if got := read(); got != "package fixture; const Value = 2\n" {
		t.Fatalf("same-mtime stale content: %q", got)
	}
	t.Log("same inode, same size, old identical mtime: new private session reads changed bytes")
}

func TestGoplsdCacheInflightReadDoesNotRepopulate(t *testing.T) {
	fs := newMemoizedFS()
	resetter, ok := any(fs).(interface{ invalidate() })
	if !ok {
		t.Skip("stock baseline has no invalidation primitive")
	}
	path := filepath.Join(t.TempDir(), "source.go")
	if err := os.WriteFile(path, []byte("package fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	stamp := time.Unix(1600000000, 0)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		previousLimit := ioLimit
		ioLimit = make(chan struct{}, 128)
		defer func() { ioLimit = previousLimit }()
		for range cap(ioLimit) {
			ioLimit <- struct{}{}
		}
		done := make(chan error, 1)
		go func() { _, err := fs.ReadFile(context.Background(), protocol.URIFromPath(path)); done <- err }()
		// The old read is now durably blocked at the I/O admission channel after
		// capturing its cache epoch. No timing assumption or production hook.
		synctest.Wait()
		resetter.invalidate()
		<-ioLimit
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		for range cap(ioLimit) - 1 {
			<-ioLimit
		}
		if files, _, _ := fs.fileStats(); files != 0 {
			t.Fatal("old in-flight read repopulated invalidated cache", files)
		}
	})
}
