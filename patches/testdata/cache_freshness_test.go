//go:build goplsd_backend_qualification

package cache

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/tools/gopls/internal/file"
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
	path := filepath.Join(t.TempDir(), "source.go")
	if err := os.WriteFile(path, []byte("package fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// synctest starts in 2000. A 2020 mtime would exercise the uncached recent
	// write branch and let a missing epoch guard pass this regression.
	stamp := time.Unix(0, 0)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	for _, invalidate := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			fs := newMemoizedFS()
			resetter, ok := any(fs).(interface{ invalidate() })
			if invalidate && !ok {
				t.Skip("stock baseline has no invalidation primitive")
			}
			previousLimit := ioLimit
			ioLimit = make(chan struct{}, 128)
			defer func() { ioLimit = previousLimit }()
			for range cap(ioLimit) {
				ioLimit <- struct{}{}
			}
			done := make(chan error, 1)
			go func() { _, err := fs.ReadFile(context.Background(), protocol.URIFromPath(path)); done <- err }()
			synctest.Wait() // read captured its epoch and is blocked before I/O
			if invalidate {
				resetter.invalidate()
			}
			<-ioLimit
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			for range cap(ioLimit) - 1 {
				<-ioLimit
			}
			want := 1
			if invalidate {
				want = 0
			}
			if files, _, _ := fs.fileStats(); files != want {
				t.Fatalf("in-flight read: invalidate=%v cached=%d want=%d", invalidate, files, want)
			}
		})
	}
}

// This exercises the live editor session path. Rebuilding a saved-file keeper
// is not enough: both editor overlays must retain their versions while a third
// live session observes new bytes even if inode, size and mtime did not change.
func TestGoplsdLiveEditorDiskRefresh(t *testing.T) {
	t.Setenv("GOPLSD_MCP_TOKEN_FILE", "qualification-only")
	ctx := t.Context()
	shared := New(nil)
	path := filepath.Join(t.TempDir(), "source.go")
	uri := protocol.URIFromPath(path)
	stamp := time.Unix(1600000000, 0)
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	write("package fixture; const Disk = 1\n")
	disk := NewSession(ctx, shared)
	a := NewSession(ctx, shared)
	b := NewSession(ctx, shared)
	defer disk.Shutdown(ctx)
	defer a.Shutdown(ctx)
	defer b.Shutdown(ctx)
	for i, s := range []*Session{a, b} {
		text := []byte("package fixture; const EditorA = 3\n")
		if i == 1 {
			text = []byte("package fixture; const EditorB = 4\n")
		}
		if _, err := s.DidModifyFiles(ctx, []file.Modification{{URI: uri, Action: file.Open, Version: int32(10 + i), Text: text, LanguageID: "go"}}); err != nil {
			t.Fatal(err)
		}
	}
	handle, err := disk.ReadFile(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handle.Content(); err != nil {
		t.Fatal(err)
	}
	write("package fixture; const Disk = 2\n")
	for _, s := range []*Session{a, b, disk} {
		if _, err := s.DidModifyFiles(ctx, []file.Modification{{URI: uri, Action: file.Change, OnDisk: true}}); err != nil {
			t.Fatal(err)
		}
	}
	handle, err = disk.ReadFile(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	content, err := handle.Content()
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "package fixture; const Disk = 2\n" {
		t.Fatalf("live editor disk stale content: %q", content)
	}
	for i, s := range []*Session{a, b} {
		handle, err := s.ReadFile(ctx, uri)
		if err != nil {
			t.Fatal(err)
		}
		content, err := handle.Content()
		if err != nil {
			t.Fatal(err)
		}
		want := "package fixture; const EditorA = 3\n"
		if i == 1 {
			want = "package fixture; const EditorB = 4\n"
		}
		if string(content) != want || handle.Version() != int32(10+i) {
			t.Fatalf("editor %d overwritten: version=%d content=%q", i, handle.Version(), content)
		}
	}
}
