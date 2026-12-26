package engine

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/tools/gopls/goplsdengine"

	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/watch"
)

// listedSession opens sessions as the manager does.
type listedSession struct {
	*testing.T
	factory *Factory
	cgo     string
}

func newListedSession(t *testing.T, cgo string) *listedSession {
	t.Helper()
	if version := runtime.Version(); version != "go1.27.4" && version != "go1.27.5" {
		t.Skip("the core keeps lists of Go 1.27.4 and 1.27.5 only")
	}
	for name, value := range map[string]string{"GOTOOLCHAIN": "local", "GOWORK": "off", "GOENV": "off", "GOFLAGS": "-mod=readonly",
		"GOEXPERIMENT": "", "GOOS": runtime.GOOS, "CGO_ENABLED": cgo, "GOPROXY": "off", "GOPACKAGESDRIVER": "off"} {
		t.Setenv(name, value)
	}
	factory, err := NewFactory(Options{Log: io.Discard, Sharing: true}, t.TempDir(), 1)
	qt.New(t).Assert(err, qt.IsNil)
	return &listedSession{T: t, factory: factory, cgo: cgo}
}

type loadedSession struct {
	manager.Session
	set           *watch.Set
	options       watch.Options
	before        watch.Snapshot
	loads, reused int64
}

func (l *listedSession) open(root string) *loadedSession {
	l.Helper()
	c := qt.New(l)
	ctx, cancel := context.WithTimeout(l.Context(), time.Minute)
	defer cancel()
	spec := factorySpec(l.T, root)
	spec.GoVersion = runtime.Version()
	spec.Configuration = map[string]any{"buildFlags": []any{"-mod=readonly"}}
	spec.WorkspaceDisabled = true
	options, err := watch.Pin(watch.Options{Roots: []string{root}, MaxFiles: 1000, MaxBytes: 1 << 20, MaxRegistrations: 8})
	c.Assert(err, qt.IsNil)
	before, err := watch.Scan(ctx, options)
	c.Assert(err, qt.IsNil)
	set, err := watch.New(options)
	c.Assert(err, qt.IsNil)
	l.Cleanup(set.Close)
	defer set.SeedStartup(before)()
	stats := goplsdengine.ReadStats()
	opened, err := l.factory.Open(ctx, spec, 1, set)
	c.Assert(err, qt.IsNil, openFailure(err))
	l.Cleanup(func() { c.Check(opened.Close(context.Background()), qt.IsNil) })
	c.Assert(opened.Barrier(ctx), qt.IsNil)
	now := goplsdengine.ReadStats()
	return &loadedSession{Session: opened, set: set, options: options, before: before,
		loads: now.Loads - stats.Loads, reused: now.ReusedLists - stats.ReusedLists}
}

func (s *loadedSession) settle(t *testing.T) watch.Snapshot {
	t.Helper()
	c := qt.New(t)
	after, err := watch.ScanReuse(t.Context(), s.options, s.before)
	c.Assert(err, qt.IsNil)
	settler, ok := s.Session.(manager.LoadSettler)
	c.Assert(ok, qt.IsTrue)
	settler.SettleLoad(s.before, after)
	return after
}

// references returns the uses of a symbol that is declared in a file.
func references(t *testing.T, session manager.Session, file, symbol string) string {
	t.Helper()
	c := qt.New(t)
	client, err := session.Connect(t.Context())
	c.Assert(err, qt.IsNil)
	defer func() { c.Check(client.Close(), qt.IsNil) }()
	result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_symbol_references", Arguments: map[string]any{"file": file, "symbol": symbol}})
	c.Assert(err, qt.IsNil)
	text, err := json.Marshal(result.Content)
	c.Assert(err, qt.IsNil)
	c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s", text))
	return string(text)
}

func TestSessionsReusePackageLists(t *testing.T) {
	for name, cgo := range map[string]string{"without cgo": "0", "with cgo": "1"} {
		t.Run(name, func(t *testing.T) {
			if cgo == "1" && runtime.GOOS != "darwin" {
				t.Skip("the core lists packages with cgo enabled on macOS only")
			}
			c := qt.New(t)
			sessions := newListedSession(t, cgo)
			files := uniqueModule(sharedModule)
			first := sessions.open(writeWorktree(t, files))
			c.Assert(first.loads, qt.Not(qt.Equals), int64(0))
			c.Assert(first.reused, qt.Equals, int64(0))
			first.settle(t)
			c.Assert(first.Close(t.Context()), qt.IsNil)

			// Another directory, after the end of the first session.
			root := writeWorktree(t, with(files, "use/use.go", files["use/use.go"]+"\nfunc More() int { return Twice() }\n"))
			second := sessions.open(root)
			c.Assert(second.loads, qt.Equals, int64(0))
			c.Assert(second.reused, qt.Equals, int64(1))
			second.settle(t)
			answer := references(t, second.Session, filepath.Join(root, "use", "use.go"), "Twice")
			c.Assert(answer, qt.Contains, filepath.Join("use", "use.go"))

			other := sessions.open(writeWorktree(t, with(files, "use/net.go", "package use\n\nimport \"net/url\"\n\nvar U url.URL\n")))
			c.Assert(other.loads, qt.Not(qt.Equals), int64(0))
			c.Assert(other.reused, qt.Equals, int64(0))
		})
	}
}

// The session takes the list for the files of the inventory. It has to learn
// about an edit between the inventory and its first look at the file.
func TestReusedPackageListAfterAnEdit(t *testing.T) {
	c := qt.New(t)
	sessions := newListedSession(t, "0")
	files := uniqueModule(sharedModule)
	first := sessions.open(writeWorktree(t, files))
	first.settle(t)
	root := writeWorktree(t, files)
	second := sessions.open(root)
	c.Assert(second.reused, qt.Equals, int64(1))
	path := filepath.Join(root, "use", "use.go")
	c.Assert(os.WriteFile(path, []byte("package use\n\nimport \"example.com/shared/model\"\n\nvar Side = model.Square{}.Side\n"), 0o600), qt.IsNil)
	after := second.settle(t)
	c.Assert(second.NotifyChanges(t.Context(), watch.Diff(second.before, after)), qt.IsNil)
	answer := references(t, second.Session, filepath.Join(root, "model", "model.go"), "Square")
	c.Assert(answer, qt.Contains, filepath.Join("use", "use.go"))
}

func TestPackageListsNeedASelfContainedModule(t *testing.T) {
	c := qt.New(t)
	for content, want := range map[string]bool{
		"module m\n": true,
		"module m\n\nrequire x.y/z v1.0.0\n\nreplace x.y/z => x.y/fork v1.0.1\n": true,
		"module m\n\nrequire x.y/z v1.0.0\n\nreplace x.y/z => ./z\n":             false,
		"module m\n\nreplace x.y/z => ../z\n":                                    false,
		"modul m\n":                                                              false,
		"":                                                                       false,
	} {
		root := writeWorktree(t, map[string]string{"go.mod": content})
		c.Check(selfContainedModule(t.Context(), root), qt.Equals, want, qt.Commentf("%s", content))
	}
	c.Check(selfContainedModule(t.Context(), t.TempDir()), qt.IsFalse)
}

func TestSDKDigest(t *testing.T) {
	c := qt.New(t)
	files := map[string]string{"VERSION": "go1.27.5\n", "src/net/net.go": "package net\n", "src/builtin/builtin.go": "package builtin\n",
		"src/cmd/go/main.go": "package main\n", "src/net/testdata/x": "x"}
	root := writeWorktree(t, files)
	digest := func(lists *packageLists) [32]byte {
		sum, err := lists.sdk(t.Context(), root)
		c.Assert(err, qt.IsNil)
		return sum
	}
	var lists packageLists
	first := digest(&lists)
	c.Assert(digest(&lists), qt.Equals, first)
	c.Assert(digest(new(packageLists)), qt.Equals, first)
	write := func(name, content string) {
		c.Assert(os.WriteFile(filepath.Join(root, filepath.FromSlash(name)), []byte(content), 0o600), qt.IsNil)
	}
	write("src/cmd/go/main.go", "package main // changed\n")
	write("src/net/testdata/x", "changed")
	c.Assert(digest(new(packageLists)), qt.Equals, first)

	write("src/net/net.go", "package net // changed\n")
	c.Assert(digest(new(packageLists)), qt.Not(qt.Equals), first)
	c.Assert(digest(&lists), qt.Equals, first, qt.Commentf("an edit inside of the SDK is noticed later"))
	lists.sdks[root].taken = time.Now().Add(-2 * sdkDigestAge)
	second := digest(&lists)
	c.Assert(second, qt.Not(qt.Equals), first)
	write("VERSION", "go1.27.6 \n")
	c.Assert(digest(&lists), qt.Not(qt.Equals), second)
	_, err := lists.sdk(t.Context(), filepath.Join(root, "missing"))
	c.Assert(err, qt.IsNotNil)
}
