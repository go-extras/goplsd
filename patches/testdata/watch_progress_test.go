//go:build goplsd_backend_qualification

package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/tools/gopls/internal/cache"
	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/settings"
)

type goplsdDelayedProgress struct {
	protocol.ClientCloser
	entered  chan struct{}
	reply    chan struct{}
	finished chan struct{}
	aborted  chan error
	calls    atomic.Int32
}

func (c *goplsdDelayedProgress) WorkDoneProgressCreate(ctx context.Context, _ *protocol.WorkDoneProgressCreateParams) error {
	if c.calls.Add(1) == 1 {
		close(c.entered)
	}
	select {
	case <-c.reply:
		return nil
	case <-ctx.Done():
		c.aborted <- ctx.Err()
		return ctx.Err()
	}
}

func (c *goplsdDelayedProgress) Progress(_ context.Context, params *protocol.ProgressParams) error {
	if _, ok := params.Value.(*protocol.WorkDoneProgressEnd); ok {
		close(c.finished)
	}
	return nil
}

func (c *goplsdDelayedProgress) PublishDiagnostics(context.Context, *protocol.PublishDiagnosticsParams) error {
	return nil
}

func goplsdWatchProgressServer(t *testing.T, ctx context.Context) (*server, *goplsdDelayedProgress) {
	t.Helper()
	t.Setenv("GOPLSD_MCP_TOKEN_FILE", "managed-fixture")
	client := &goplsdDelayedProgress{
		entered: make(chan struct{}), reply: make(chan struct{}), finished: make(chan struct{}), aborted: make(chan error, 1),
	}
	options := settings.DefaultOptions()
	options.VerboseWorkDoneProgress = true
	options.DynamicWatchedFilesSupported = false
	options.Env = map[string]string{"GOENV": "off", "GOTOOLCHAIN": "local", "GOWORK": "off", "GOPROXY": "off", "GOPACKAGESDRIVER": "off"}
	s := New(cache.NewSession(ctx, cache.New(nil)), client, options).(*server)
	s.state = serverInitialized
	s.progress.SetSupportsWorkDoneProgress(true)
	t.Cleanup(func() {
		select {
		case <-client.reply:
		default:
			close(client.reply)
		}
		if err := s.Shutdown(t.Context()); err != nil {
			t.Error(err)
		}
	})
	return s, client
}

func TestGoplsdWatchProgressDoesNotBlockDiskUpdates(t *testing.T) {
	ctx := t.Context()
	s, client := goplsdWatchProgressServer(t, ctx)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, contents string) protocol.DocumentURI {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
		return protocol.URIFromPath(path)
	}
	write("go.mod", "module example.test/watchprogress\n\ngo 1.26.11\n")
	disk := write("source.go", "package fixture\nfunc Source() {}\n")
	overlay := write("editor.go", "package fixture\nvar _ = 0\n")
	folder, err := s.newFolder(ctx, protocol.URIFromPath(root), "watch-progress", s.Options())
	if err != nil {
		t.Fatal(err)
	}
	_, _, release, err := s.session.NewView(ctx, folder)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if _, err := s.session.DidModifyFiles(ctx, []file.Modification{{URI: overlay, Action: file.Open,
		Version: 1, LanguageID: "go", Text: []byte("package fixture\nvar _ = Source\n")}}); err != nil {
		t.Fatal(err)
	}
	definition := func(ctx context.Context, line uint32) {
		t.Helper()
		position := protocol.Position{Line: 1, Character: 8}
		locations, err := s.Definition(ctx, &protocol.DefinitionParams{TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: overlay}, Position: position,
			Range: protocol.Range{Start: position, End: position},
		}})
		if err != nil || len(locations) != 1 || locations[0].URI != disk || locations[0].Range.Start != (protocol.Position{Line: line, Character: 5}) {
			t.Fatalf("definition from unsaved overlay = %v, %v; want disk declaration at line %d", locations, err, line)
		}
	}
	definition(ctx, 1)
	write("source.go", "package fixture\n\n// Saved externally.\nfunc Source() {}\n")
	params := &protocol.DidChangeWatchedFilesParams{Changes: []protocol.FileEvent{{
		URI: disk, Type: protocol.Changed,
	}}}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	changed := make(chan error, 1)
	go func() { changed <- s.DidChangeWatchedFiles(ctx, params) }()
	select {
	case <-client.entered:
	case <-ctx.Done():
		t.Fatal("watched-file update did not request editor progress")
	}
	select {
	case err := <-changed:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("watched-file update waited for the editor progress callback")
	}
	definition(ctx, 3)
	for range 16 {
		if err := s.DidChangeWatchedFiles(ctx, params); err != nil {
			t.Fatal(err)
		}
	}
	if calls := client.calls.Load(); calls != 1 {
		t.Fatalf("got %d progress callbacks while the first was pending, want one", calls)
	}
	close(client.reply)
	select {
	case <-client.finished:
	case <-ctx.Done():
		t.Fatal("editor did not receive progress completion after replying")
	}
}

func TestGoplsdWatchProgressStopsOnShutdown(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s, client := goplsdWatchProgressServer(t, ctx)
	params := &protocol.DidChangeWatchedFilesParams{Changes: []protocol.FileEvent{{
		URI: protocol.URIFromPath(filepath.Join(t.TempDir(), "source.go")), Type: protocol.Changed,
	}}}
	if err := s.DidChangeWatchedFiles(ctx, params); err != nil {
		t.Fatal(err)
	}
	select {
	case <-client.entered:
	case <-ctx.Done():
		t.Fatal("watched-file update did not request editor progress")
	}
	if err := s.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-client.aborted:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("abandoned progress returned %v", err)
		}
	case <-ctx.Done():
		t.Fatal("shutdown did not cancel the pending progress callback")
	}
}
