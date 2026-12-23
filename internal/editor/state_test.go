package editor

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/watch"
)

func fixture(t *testing.T) *session {
	t.Helper()
	return fixtureWith(t, nil)
}

// fixtureWith lets adjust change the default limits before the session is
// created.
func fixtureWith(t *testing.T, adjust func(*manager.Options)) *session {
	t.Helper()
	c := qt.New(t)
	// Registry resolutions supply a physical root. Match that contract on
	// native platforms where the temporary directory itself is an alias.
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "source.go"), []byte("package fixture\n"), 0o600), qt.IsNil)
	options := manager.DefaultOptions()
	if adjust != nil {
		adjust(&options)
	}
	r := &Registry{limits: options, sessions: make(map[string]*session)}
	ctx, cancel := context.WithCancel(t.Context())
	left, right := net.Pipe()
	t.Cleanup(func() { cancel(); c.Check(left.Close(), qt.IsNil); c.Check(right.Close(), qt.IsNil) })
	spec := manager.Spec{Key: "key", ContextID: "context", Root: root, ReadRoots: []string{root}, EditRoots: []string{root}, ProfileKey: "profile", ShardKey: "shard", Environment: []string{"GOOS=linux"}, Configuration: map[string]any{"buildFlags": []string{"-tags=profile"}}}
	s := newSession(r, spec, "handle", "client", left, ctx, cancel)
	s.info.Identity = contract.Identity{ContextID: "context", BackendEpoch: 1, Generation: 1}
	s.info.State = "ready"
	snapshot, err := watch.Scan(ctx, watch.Options{Roots: []string{root}, MaxFiles: 100, MaxBytes: 1 << 20, MaxRegistrations: 8})
	c.Assert(err, qt.IsNil)
	s.inventory = snapshot
	s.info.DiskSequence = 1
	return s
}
func encoded(t *testing.T, value any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(value)
	qt.New(t).Assert(err, qt.IsNil)
	return raw
}
func change(t *testing.T, s *session, method string, params any) error {
	t.Helper()
	docs, err := s.updatedDocuments(envelope{Method: method, Params: encoded(t, params)})
	if err == nil {
		s.documents = docs
	}
	return err
}
func TestOverlayVersionsUnicodeAndIsolation(t *testing.T) {
	c := qt.New(t)
	a, b := fixture(t), fixture(t)
	b.spec = a.spec
	b.inventory = a.inventory
	uri := watch.PathURI(filepath.Join(a.spec.Root, "source.go"))
	c.Assert(change(t, a, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": uri, "version": 1, "text": "a😀b\r\nline\n"}}), qt.IsNil)
	c.Assert(change(t, b, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": uri, "version": 7, "text": "editor B"}}), qt.IsNil)
	params := map[string]any{"textDocument": map[string]any{"uri": uri, "version": 2}, "contentChanges": []any{map[string]any{"range": map[string]any{"start": point{0, 1}, "end": point{0, 3}}, "text": "X"}}}
	c.Assert(change(t, a, "textDocument/didChange", params), qt.IsNil)
	c.Assert(string(a.documents[uri].Content), qt.Equals, "aXb\r\nline\n")
	c.Assert(a.documents[uri].Version, qt.Equals, int32(2))
	c.Assert(string(b.documents[uri].Content), qt.Equals, "editor B")
	c.Assert(change(t, a, "textDocument/didChange", params), qt.IsNotNil)
	c.Assert(change(t, a, "textDocument/didSave", map[string]any{"textDocument": map[string]any{"uri": uri}, "text": "saved text does not overwrite the open version"}), qt.IsNil)
	c.Assert(string(a.documents[uri].Content), qt.Equals, "aXb\r\nline\n")
	c.Assert(change(t, a, "textDocument/didClose", map[string]any{"textDocument": map[string]any{"uri": uri}}), qt.IsNil)
	c.Assert(a.documents, qt.HasLen, 0)
	c.Assert(b.documents, qt.HasLen, 1)
}
func TestOverlayRefusesForeignPathsAndInvalidUTF16(t *testing.T) {
	c := qt.New(t)
	s := fixture(t)
	foreign := watch.PathURI(filepath.Join(t.TempDir(), "foreign.go"))
	c.Assert(change(t, s, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": foreign, "version": 1, "text": "foreign"}}), qt.IsNotNil)
	uri := watch.PathURI(filepath.Join(s.spec.Root, "source.go"))
	c.Assert(change(t, s, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": uri, "version": 1, "text": "😀"}}), qt.IsNil)
	c.Assert(change(t, s, "textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": uri, "version": 2}, "contentChanges": []any{map[string]any{"range": map[string]any{"start": point{0, 1}, "end": point{0, 2}}, "text": "x"}}}), qt.IsNotNil)
	c.Assert(string(s.documents[uri].Content), qt.Equals, "😀")
}
func TestInitializationPreservesCapabilitiesAndRejectsForeignRoots(t *testing.T) {
	c := qt.New(t)
	s := fixture(t)
	caps := map[string]any{"experimental": map[string]any{"clientOwns": "capabilities"}, "workspace": map[string]any{"applyEdit": true}}
	message := envelope{Params: encoded(t, map[string]any{"rootUri": watch.PathURI(s.spec.Root), "clientInfo": map[string]any{"name": "editor A"}, "capabilities": caps, "initializationOptions": map[string]any{"staticcheck": true}})}
	c.Assert(s.prepareInitialize(&message), qt.IsNil)
	var result map[string]json.RawMessage
	c.Assert(json.Unmarshal(message.Params, &result), qt.IsNil)
	c.Assert(string(result["capabilities"]), qt.JSONEquals, caps)
	c.Assert(s.info.Client, qt.Equals, "editor A")
	_, err := s.settings(map[string]any{"env": map[string]any{"GOOS": "windows"}})
	c.Assert(err, qt.IsNotNil)
	_, err = s.settings(map[string]any{"buildFlags": []string{"-tags=other"}})
	c.Assert(err, qt.IsNotNil)
	message.Params = encoded(t, map[string]any{"rootUri": watch.PathURI(t.TempDir())})
	c.Assert(s.prepareInitialize(&message), qt.IsNotNil)
}
func TestEditorDirectoryFiltersOmitDefaultAndPreserveExplicitEmpty(t *testing.T) {
	for _, test := range []struct {
		name    string
		filters []string
		input   map[string]any
		want    string
	}{
		{name: "unspecified preserves native defaults"},
		{name: "explicit empty editor filters", input: map[string]any{"directoryFilters": []string{}}, want: "[]"},
		{name: "explicit empty profile filters", filters: []string{}, want: "[]"},
		{name: "profile exclusions remain last", filters: []string{"-nested"}, input: map[string]any{"directoryFilters": []string{"+nested", "-generated", "-nested"}}, want: `["-nested","+nested","-generated","-nested"]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			s := fixture(t)
			s.spec.Filters = test.filters
			initialize := envelope{Params: encoded(t, map[string]any{"rootUri": watch.PathURI(s.spec.Root), "initializationOptions": test.input})}
			c.Assert(s.prepareInitialize(&initialize), qt.IsNil)
			var params struct {
				Options map[string]json.RawMessage `json:"initializationOptions"`
			}
			c.Assert(json.Unmarshal(initialize.Params, &params), qt.IsNil)
			c.Assert(string(params.Options["directoryFilters"]), qt.Equals, test.want)
			// The native configuration callback is independently serialized and
			// must also omit the default or carry a JSON array, never null.
			configuration := envelope{Result: encoded(t, []any{test.input})}
			c.Assert(s.prepareConfiguration(&configuration), qt.IsNil)
			var results []map[string]json.RawMessage
			c.Assert(json.Unmarshal(configuration.Result, &results), qt.IsNil)
			c.Assert(results, qt.HasLen, 1)
			c.Assert(string(results[0]["directoryFilters"]), qt.Equals, test.want)
		})
	}
}

func TestDeliveryPinInvalidatedByOverlayChange(t *testing.T) {
	c := qt.New(t)
	s := fixture(t)
	binding, err := s.attach(t.Context(), "agent")
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(binding.Release(), qt.IsNil) })
	metadata := s.metadata("agent")
	ctx, release, err := binding.PinDelivery(t.Context(), metadata)
	c.Assert(err, qt.IsNil)
	defer release()
	s.mu.Lock()
	s.info.DocumentSequence++
	s.replaceDeliveryLocked()
	s.mu.Unlock()
	<-ctx.Done()
	_, _, err = binding.PinDelivery(t.Context(), metadata)
	c.Assert(err, qt.IsNotNil)
}

func TestCommandCapabilitiesAndUnsafeSettingsAreExplicit(t *testing.T) {
	c := qt.New(t)
	raw, err := filterCommands(json.RawMessage(`{"serverInfo":{"name":"gopls"},"capabilities":{"hoverProvider":true,"executeCommandProvider":{"commands":["gopls.views","gopls.start_debugging","gopls.generate","gopls.mem_stats"]}}}`))
	c.Assert(err, qt.IsNil)
	c.Assert(string(raw), qt.Contains, "hoverProvider")
	c.Assert(string(raw), qt.Contains, "gopls.views")
	c.Assert(string(raw), qt.Contains, "gopls.mem_stats")
	c.Assert(string(raw), qt.Not(qt.Contains), "gopls.start_debugging")
	c.Assert(string(raw), qt.Not(qt.Contains), "gopls.generate")
	s := fixture(t)
	c.Assert(commandAllowed(envelope{Method: "shutdown"}), qt.IsTrue)
	for _, settings := range []map[string]any{{"linksInHover": "gopls"}, {"allowImplicitNetworkAccess": true}, {"vulncheck": "Imports"}} {
		_, err := s.settings(settings)
		c.Assert(err, qt.IsNotNil)
		s.spec.Configuration = settings
		_, err = s.settings(nil)
		c.Assert(err, qt.IsNotNil)
		s.spec.Configuration = nil
	}
}
func TestOverlayCannotEnterExcludedOrForeignRootThroughSymlink(t *testing.T) {
	for _, excluded := range []bool{false, true} {
		t.Run(map[bool]string{false: "foreign", true: "excluded checkout"}[excluded], func(t *testing.T) {
			c := qt.New(t)
			s := fixture(t)
			destination := t.TempDir()
			if excluded {
				destination = filepath.Join(s.spec.Root, "nested")
				c.Assert(os.Mkdir(destination, 0o700), qt.IsNil)
				s.spec.ExcludedRoots = []string{destination}
			}
			link := filepath.Join(s.spec.Root, "alias")
			if err := os.Symlink(destination, link); err != nil {
				t.Skipf("symlink unavailable: %v", err)
			}
			c.Assert(change(t, s, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": watch.PathURI(filepath.Join(link, "new.go")), "version": 1, "text": "package escaped\n"}}), qt.IsNotNil)
			c.Assert(change(t, s, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": watch.PathURI(filepath.Join(s.spec.Root, "new.go")), "version": 1, "text": "package allowed\n"}}), qt.IsNil)
		})
	}
}
func TestInitializeAcceptsPhysicalRootAliases(t *testing.T) {
	c := qt.New(t)
	s := fixture(t)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(s.spec.Root, alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	c.Assert(sameRoot(alias, s.spec.Root), qt.IsTrue)
	message := envelope{Params: encoded(t, map[string]any{"rootUri": watch.PathURI(alias)})}
	c.Assert(s.prepareInitialize(&message), qt.IsNil)
}

func TestInitializeAcceptsNativeCaseAliases(t *testing.T) {
	c := qt.New(t)
	s := fixture(t)
	s.spec.Root = filepath.Join(s.spec.Root, "MixedCaseWorkspace")
	c.Assert(os.Mkdir(s.spec.Root, 0o700), qt.IsNil)
	alias := filepath.Join(filepath.Dir(s.spec.Root), strings.ToLower(filepath.Base(s.spec.Root)))
	actual, err := os.Stat(s.spec.Root)
	c.Assert(err, qt.IsNil)
	other, err := os.Stat(alias)
	if err != nil || !os.SameFile(actual, other) {
		t.Skip("native filesystem is case-sensitive")
	}
	c.Assert(sameRoot(alias, s.spec.Root), qt.IsTrue)
	message := envelope{Params: encoded(t, map[string]any{"rootUri": watch.PathURI(alias)})}
	c.Assert(s.prepareInitialize(&message), qt.IsNil)
}

func TestOverlayAliasesRetainTheExactOpenedProtocolURI(t *testing.T) {
	c := qt.New(t)
	s := fixture(t)
	path := filepath.Join(s.spec.Root, "source.go")
	alias := filepath.Join(s.spec.Root, "alias.go")
	if err := os.Symlink(path, alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	uri, aliasURI := watch.PathURI(path), watch.PathURI(alias)
	c.Assert(change(t, s, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": aliasURI, "version": 4, "text": "package initial\n"}}), qt.IsNil)
	c.Assert(change(t, s, "textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": uri, "version": 5}, "contentChanges": []any{map[string]any{"text": "package wrong_identity\n"}}}), qt.IsNotNil)
	c.Assert(s.documents[uri].Version, qt.Equals, int32(4))
	c.Assert(change(t, s, "textDocument/didChange", map[string]any{"textDocument": map[string]any{"uri": aliasURI, "version": 5}, "contentChanges": []any{map[string]any{"text": "package same_identity\n"}}}), qt.IsNil)
	c.Assert(s.documents[uri].Version, qt.Equals, int32(5))
	c.Assert(string(s.documents[uri].Content), qt.Equals, "package same_identity\n")
	c.Assert(s.metadata("agent").Documents[aliasURI], qt.Equals, int32(5))
}

func TestMutationRequestKindsAreRefusedBeforeNativeDispatch(t *testing.T) {
	c := qt.New(t)
	s := fixture(t)
	for _, method := range []string{"textDocument/didOpen", "textDocument/didChange", "workspace/didChangeConfiguration", "workspace/didChangeWatchedFiles", "initialized", "exit", "$/cancelRequest"} {
		message := envelope{ID: json.RawMessage(`1`), Method: method, Params: encoded(t, map[string]any{"textDocument": map[string]any{"uri": watch.PathURI(filepath.Join(s.spec.Root, "source.go")), "version": 1, "text": "package invalid\n"}})}
		c.Assert(validClientKind(message), qt.IsFalse)
		c.Assert(s.dispatchOne(t.Context(), queuedFrame{message: message}), qt.IsNotNil)
	}
	for _, method := range []string{"initialize", "shutdown"} {
		c.Assert(validClientKind(envelope{Method: method}), qt.IsFalse)
	}
	c.Assert(s.documents, qt.HasLen, 0)
	c.Assert(s.info.DocumentSequence, qt.Equals, uint64(0))
}

func TestLastUseOfEditors(t *testing.T) {
	c := qt.New(t)
	early, late := time.Unix(100, 0), time.Unix(200, 0)
	ready := func(used time.Time) *session { return &session{info: Info{State: "ready"}, used: used} }
	busy := ready(early)
	r := &Registry{sessions: map[string]*session{"a": ready(late), "b": busy}}
	last, quiet := r.LastUse()
	c.Assert(quiet, qt.IsTrue)
	c.Assert(last, qt.Equals, late)
	busy.pendingCalls = 1
	_, quiet = r.LastUse()
	c.Assert(quiet, qt.IsFalse)
	busy.pendingCalls, busy.pending = 0, map[string]requestState{"1": {}}
	_, quiet = r.LastUse()
	c.Assert(quiet, qt.IsFalse)
	busy.pending, busy.info.State = nil, "initializing"
	_, quiet = r.LastUse()
	c.Assert(quiet, qt.IsFalse)
	_, quiet = (&Registry{}).LastUse()
	c.Assert(quiet, qt.IsFalse)
}

func TestIdleGenerationWaitsForEditorCleanup(t *testing.T) {
	c := qt.New(t)
	r := &Registry{generation: 7, sessions: map[string]*session{"closing": {}}}
	_, idle := r.IdleGeneration()
	c.Check(idle, qt.IsFalse)
	delete(r.sessions, "closing")
	generation, idle := r.IdleGeneration()
	c.Assert(idle, qt.IsTrue)
	c.Assert(generation, qt.Equals, uint64(7))
	r.closed = true
	_, idle = r.IdleGeneration()
	c.Assert(idle, qt.IsFalse)
}
