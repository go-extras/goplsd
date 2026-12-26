package editor

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/lspwire"
	"github.com/go-extras/goplsd/internal/watch"
)

func refreshingProxy(t *testing.T) *proxyFixture {
	t.Helper()
	return refreshingProxyWith(t, nil)
}

func refreshingProxyWith(t *testing.T, prepare func(*session)) *proxyFixture {
	t.Helper()
	f := newProxyFixture(t, nil, prepare)
	s := f.session
	s.editorRoot = s.spec.Root
	s.watchOptions = watch.Options{Roots: []string{s.spec.Root}, MaxFiles: 100, MaxBytes: 1 << 20, MaxRegistrations: 8}
	s.registry.limits.PollInterval = time.Millisecond
	return f
}

func answerFence(t *testing.T, f *proxyFixture, request envelope) {
	t.Helper()
	qt.New(t).Assert(request.Method, qt.Equals, "gopls/sessions")
	send(t, f.backend, map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": map[string]any{"currentClientID": ""}})
}

type settlingUpstream struct {
	Upstream
	settled chan bool // whether the files were unchanged
	loaded  *atomic.Bool
}

func (u settlingUpstream) EndLoads() bool { return u.loaded.Load() }

func (u settlingUpstream) SettleLoad(_ context.Context, before, after watch.Snapshot) {
	u.settled <- before.Revision == after.Revision
}

// An editor session that loaded what another one has found learns that a file
// differs before it learns about the change itself, and only once.
func TestEditorSettlesItsLoadBeforeChanges(t *testing.T) {
	c := qt.New(t)
	settled := make(chan bool, 2)
	f := refreshingProxyWith(t, func(s *session) { s.upstream = settlingUpstream{s.upstream, settled, new(atomic.Bool)} })
	s := f.session
	path := filepath.Join(s.spec.Root, "source.go")
	for _, content := range []string{"package first\n", "package second\n"} {
		c.Assert(os.WriteFile(path, []byte(content), 0o600), qt.IsNil)
		refreshed := make(chan error, 1)
		go func() { refreshed <- s.refresh(t.Context()) }()
		c.Assert(receive(t, f.backend, f.backendReader).Method, qt.Equals, "workspace/didChangeWatchedFiles")
		c.Assert(settled, qt.HasLen, 1)
		answerFence(t, f, receive(t, f.backend, f.backendReader))
		c.Assert(<-refreshed, qt.IsNil)
	}
	c.Assert(<-settled, qt.IsFalse)
}

// Only a look at the files after the load can show that they are the ones that
// were loaded.
func TestEditorSettlesAnUnchangedLoadAfterItsEnd(t *testing.T) {
	c := qt.New(t)
	settled, loaded := make(chan bool, 2), new(atomic.Bool)
	f := refreshingProxyWith(t, func(s *session) { s.upstream = settlingUpstream{s.upstream, settled, loaded} })
	s := f.session
	early, err := s.observeRefresh(t.Context(), requestRefresh)
	c.Assert(err, qt.IsNil)
	loaded.Store(true)
	c.Assert(s.commitRefresh(t.Context(), early), qt.IsNil)
	c.Assert(settled, qt.HasLen, 0, qt.Commentf("the look at the files began before the end of the load"))
	for range 2 {
		c.Assert(s.refresh(t.Context()), qt.IsNil)
		c.Assert(settled, qt.HasLen, 1)
	}
	c.Assert(<-settled, qt.IsTrue)
}

func TestEditorRefreshInvalidatesDeliveryAfterConcurrentDiskWrite(t *testing.T) {
	c := qt.New(t)
	f := refreshingProxy(t)
	s := f.session
	path := filepath.Join(s.spec.Root, "source.go")
	binding, err := s.attach(t.Context(), "agent")
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(binding.Release(), qt.IsNil) })
	before := s.metadata("agent")
	delivery, release, err := binding.PinDelivery(t.Context(), before)
	c.Assert(err, qt.IsNil)
	defer release()
	refreshed := make(chan error, 1)
	c.Assert(os.WriteFile(path, []byte("package first\n"), 0o600), qt.IsNil)
	go func() { refreshed <- s.refresh(t.Context()) }()
	c.Assert(receive(t, f.backend, f.backendReader).Method, qt.Equals, "workspace/didChangeWatchedFiles")
	fence := receive(t, f.backend, f.backendReader)
	// The first scan has completed. Change the file while the real native
	// synchronization request is outstanding, before refresh's second scan.
	c.Assert(os.WriteFile(path, []byte("package changed\n"), 0o600), qt.IsNil)
	answerFence(t, f, fence)
	err = <-refreshed
	var failure *contract.Error
	c.Assert(err, qt.ErrorAs, &failure)
	c.Assert(failure.Data().Code, qt.Equals, contract.CodeNotReady)
	after := s.metadata("agent")
	c.Assert(after.Fresh, qt.IsFalse)
	c.Assert(after.Sequence, qt.Equals, before.Sequence)
	c.Assert(after.Revision, qt.Equals, before.Revision)
	c.Assert(s.ctx.Err(), qt.IsNil)
	select {
	case <-delivery.Done():
	case <-time.After(time.Second):
		t.Fatal("unstable disk observation left the previous delivery valid")
	}
	_, _, err = binding.PinDelivery(t.Context(), before)
	c.Assert(err, qt.IsNotNil)
	_, _, err = binding.PinDelivery(t.Context(), after)
	c.Assert(err, qt.IsNotNil)
}

func TestEditorPollKeepsOverlayAfterConcurrentDiskWrite(t *testing.T) {
	c := qt.New(t)
	f := refreshingProxy(t)
	s := f.session
	path := filepath.Join(s.spec.Root, "source.go")
	uri := watch.PathURI(path)
	c.Assert(change(t, s, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": uri, "version": 7, "text": "package unsaved\n"}}), qt.IsNil)
	before := s.metadata("agent")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	polled := make(chan error, 1)
	stopped := make(chan struct{})
	c.Assert(os.WriteFile(path, []byte("package first\n"), 0o600), qt.IsNil)
	go func() { defer close(stopped); polled <- s.poll(ctx) }()
	t.Cleanup(func() { cancel(); <-stopped })
	c.Assert(receive(t, f.backend, f.backendReader).Method, qt.Equals, "workspace/didChangeWatchedFiles")
	fence := receive(t, f.backend, f.backendReader)
	c.Assert(os.WriteFile(path, []byte("package changed\n"), 0o600), qt.IsNil)
	answerFence(t, f, fence)
	// The next native frame must be the retrying poll's disk invalidation.
	// Keep the terminal error observable so the original bug fails directly,
	// rather than timing out waiting for a request that will never arrive.
	type frameResult struct {
		message envelope
		err     error
	}
	frames := make(chan frameResult, 1)
	go func() {
		raw, err := lspwire.Read(f.backendReader)
		var message envelope
		if err == nil {
			message, err = parse(raw)
		}
		frames <- frameResult{message, err}
	}()
	var changed envelope
	select {
	case err := <-polled:
		c.Assert(err, qt.IsNil, qt.Commentf("a concurrent disk write must not stop the editor poller"))
	case frame := <-frames:
		c.Assert(frame.err, qt.IsNil)
		changed = frame.message
	}
	c.Assert(changed.Method, qt.Equals, "workspace/didChangeWatchedFiles")
	answerFence(t, f, receive(t, f.backend, f.backendReader))
	// An unchanged stable poll no longer sends a redundant native fence. Wait
	// for the successful retry to publish its already-fenced observation.
	deadline := time.Now().Add(time.Second)
	after := s.metadata("agent")
	for !after.Fresh && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
		after = s.metadata("agent")
	}
	c.Assert(after.Fresh, qt.IsTrue)
	c.Assert(after.Sequence, qt.Equals, before.Sequence+1)
	c.Assert(after.Revision, qt.Not(qt.Equals), before.Revision)
	c.Assert(after.Documents[uri], qt.Equals, int32(7))
	c.Assert(string(s.documents[uri].Content), qt.Equals, "package unsaved\n")
}

func TestEditorRefreshInvalidatesIntermediateNativeStateAfterDiskReverts(t *testing.T) {
	c := qt.New(t)
	f := refreshingProxy(t)
	s := f.session
	path := filepath.Join(s.spec.Root, "source.go")
	stat, err := os.Stat(path)
	c.Assert(err, qt.IsNil)
	before := s.metadata("agent")
	binding, err := s.attach(t.Context(), "agent")
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(binding.Release(), qt.IsNil) })
	c.Assert(os.WriteFile(path, []byte("package intermediate\n"), 0o600), qt.IsNil)
	refreshed := make(chan error, 1)
	go func() { refreshed <- s.refresh(t.Context()) }()
	c.Assert(receive(t, f.backend, f.backendReader).Method, qt.Equals, "workspace/didChangeWatchedFiles")
	fence := receive(t, f.backend, f.backendReader)
	c.Assert(s.metadata("agent").Fresh, qt.IsFalse)
	// Native has observed the intermediate contents. Restore the exact last
	// published bytes before the second scan, which must still invalidate it.
	c.Assert(os.WriteFile(path, []byte("package fixture\n"), 0o600), qt.IsNil)
	c.Assert(os.Chtimes(path, stat.ModTime(), stat.ModTime()), qt.IsNil)
	answerFence(t, f, fence)
	var failure *contract.Error
	c.Assert(<-refreshed, qt.ErrorAs, &failure)
	c.Assert(failure.Data().Code, qt.Equals, contract.CodeNotReady)
	go func() { refreshed <- s.refresh(t.Context()) }()
	c.Assert(receive(t, f.backend, f.backendReader).Method, qt.Equals, "workspace/didChangeWatchedFiles")
	answerFence(t, f, receive(t, f.backend, f.backendReader))
	c.Assert(<-refreshed, qt.IsNil)
	after := s.metadata("agent")
	c.Assert(after.Fresh, qt.IsTrue)
	c.Assert(after.Revision, qt.Equals, before.Revision)
	c.Assert(after.Sequence, qt.Equals, before.Sequence+1)
	_, _, err = binding.PinDelivery(t.Context(), before)
	c.Assert(err, qt.IsNotNil)
	_, release, err := binding.PinDelivery(t.Context(), after)
	c.Assert(err, qt.IsNil)
	release()
}

func TestEditorRefreshRetriesReversionAfterFenceCancellation(t *testing.T) {
	c := qt.New(t)
	f := refreshingProxy(t)
	s := f.session
	path := filepath.Join(s.spec.Root, "source.go")
	stat, err := os.Stat(path)
	c.Assert(err, qt.IsNil)

	c.Assert(os.WriteFile(path, []byte("package intermediate\n"), 0o600), qt.IsNil)
	ctx, cancel := context.WithCancel(t.Context())
	refreshed := make(chan error, 1)
	go func() { refreshed <- s.refresh(ctx) }()
	c.Assert(receive(t, f.backend, f.backendReader).Method, qt.Equals, "workspace/didChangeWatchedFiles")
	c.Assert(receive(t, f.backend, f.backendReader).Method, qt.Equals, "gopls/sessions")
	cancel()
	c.Assert(<-refreshed, qt.ErrorIs, context.Canceled)

	// Native received the intermediate notification before the fence was
	// canceled. Reverting to the last published bytes must therefore produce
	// another notification instead of comparing the published snapshot with
	// itself and leaving native on the intermediate contents.
	c.Assert(os.WriteFile(path, []byte("package fixture\n"), 0o600), qt.IsNil)
	c.Assert(os.Chtimes(path, stat.ModTime(), stat.ModTime()), qt.IsNil)
	refreshed = make(chan error, 1)
	go func() { refreshed <- s.refresh(t.Context()) }()
	c.Assert(receive(t, f.backend, f.backendReader).Method, qt.Equals, "workspace/didChangeWatchedFiles")
	answerFence(t, f, receive(t, f.backend, f.backendReader))
	c.Assert(<-refreshed, qt.IsNil)
}

func TestEditorPollKeepsPermanentFailuresTerminal(t *testing.T) {
	for _, test := range []struct {
		name        string
		declaration bool
		code        contract.Code
	}{
		{name: "native synchronization failure", code: contract.CodeBackendFailure},
		{name: "workspace declaration changed", declaration: true, code: contract.CodeStaleGeneration},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			f := refreshingProxy(t)
			s := f.session
			if test.declaration {
				path := filepath.Join(s.spec.Root, "source.go")
				s.spec.DeclarationFiles = []string{path}
				c.Assert(os.WriteFile(path, []byte("package changed\n"), 0o600), qt.IsNil)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			polled := make(chan error, 1)
			if !test.declaration {
				path := filepath.Join(s.spec.Root, "source.go")
				c.Assert(os.WriteFile(path, []byte("package changed\n"), 0o600), qt.IsNil)
			}
			go func() { polled <- s.poll(ctx) }()
			if !test.declaration {
				c.Assert(receive(t, f.backend, f.backendReader).Method, qt.Equals, "workspace/didChangeWatchedFiles")
				fence := receive(t, f.backend, f.backendReader)
				c.Assert(fence.Method, qt.Equals, "gopls/sessions")
				send(t, f.backend, map[string]any{"jsonrpc": "2.0", "id": fence.ID, "error": map[string]any{"code": -32603, "message": "native failure"}})
			}
			var failure *contract.Error
			c.Assert(<-polled, qt.ErrorAs, &failure)
			c.Assert(failure.Data().Code, qt.Equals, test.code)
		})
	}
}

func TestEditorPollRetriesFirstObservationWithoutLosingOverlay(t *testing.T) {
	c := qt.New(t)
	s := refreshingProxy(t).session
	uri := watch.PathURI(filepath.Join(s.spec.Root, "source.go"))
	c.Assert(change(t, s, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": uri, "version": 7, "text": "package unsaved\n"}}), qt.IsNil)
	before := s.metadata("agent")
	observe := func(context.Context) (refreshObservation, error) {
		return refreshObservation{}, s.failure(contract.CodeNotReady, nil)
	}
	c.Assert(s.pollRefresh(t.Context(), observe), qt.IsNil)
	after := s.metadata("agent")
	c.Check(after.Sequence, qt.Equals, before.Sequence)
	c.Check(after.Documents[uri], qt.Equals, int32(7))
	c.Check(string(s.documents[uri].Content), qt.Equals, "package unsaved\n")
	c.Check(s.ctx.Err(), qt.IsNil)
}

func TestEditorPollRetriesTimedOutObservationWithoutLosingOverlay(t *testing.T) {
	c := qt.New(t)
	s := refreshingProxy(t).session
	var logs bytes.Buffer
	s.registry.logger = slog.New(slog.NewJSONHandler(&logs, nil))
	uri := watch.PathURI(filepath.Join(s.spec.Root, "source.go"))
	c.Assert(change(t, s, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{
		"uri": uri, "version": 7, "text": "package unsaved\n",
	}}), qt.IsNil)
	before := s.metadata("agent")
	observe := func(context.Context) (refreshObservation, error) {
		return refreshObservation{}, context.DeadlineExceeded
	}
	c.Assert(s.pollRefresh(t.Context(), observe), qt.IsNil)
	after := s.metadata("agent")
	c.Check(after.Sequence, qt.Equals, before.Sequence)
	c.Check(after.Documents[uri], qt.Equals, int32(7))
	c.Check(string(s.documents[uri].Content), qt.Equals, "package unsaved\n")
	c.Check(s.ctx.Err(), qt.IsNil)
	c.Check(logs.String(), qt.Contains, `"msg":"editor_reconciliation_timeout"`)
	c.Check(logs.String(), qt.Contains, `"contextId":"context"`)
	c.Check(logs.String(), qt.Contains, `"stage":"worktree_observation"`)
	c.Check(logs.String(), qt.Contains, `"dominantStage":"worktree_observation"`)
	c.Check(logs.String(), qt.Contains, `"observationMillis":`)
	s.cancel()
	c.Check(s.pollRefresh(t.Context(), observe), qt.ErrorIs, context.DeadlineExceeded)
}

func TestEditorPollAttributesNativeFenceTimeoutWithoutLosingOverlay(t *testing.T) {
	c := qt.New(t)
	f := refreshingProxy(t)
	s := f.session
	// The poll's whole deadline also covers worktree observation. A deadline
	// well above a slow runner's observation time keeps the unanswered fence
	// the dominant stage.
	s.registry.limits.RequestTimeout = 500 * time.Millisecond
	var logs bytes.Buffer
	s.registry.logger = slog.New(slog.NewJSONHandler(&logs, nil))
	path := filepath.Join(s.spec.Root, "source.go")
	uri := watch.PathURI(path)
	c.Assert(change(t, s, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{
		"uri": uri, "version": 7, "text": "package unsaved\n",
	}}), qt.IsNil)
	c.Assert(os.WriteFile(path, []byte("package changed\n"), 0o600), qt.IsNil)

	polled := make(chan error, 1)
	go func() { polled <- s.pollOnce(t.Context(), periodicRefresh) }()
	c.Assert(receive(t, f.backend, f.backendReader).Method, qt.Equals, "workspace/didChangeWatchedFiles")
	fence := receive(t, f.backend, f.backendReader)
	c.Assert(fence.Method, qt.Equals, "gopls/sessions")
	// Do not answer the synchronization request. The bounded poll must report
	// that exact stage without terminating the editor or losing its overlay.
	select {
	case err := <-polled:
		c.Assert(err, qt.IsNil)
	case <-time.After(5 * time.Second):
		t.Fatal("timed-out native fence did not release the eager poll")
	}
	c.Check(logs.String(), qt.Contains, `"msg":"editor_reconciliation_timeout"`)
	c.Check(logs.String(), qt.Contains, `"stage":"native_fence"`)
	c.Check(logs.String(), qt.Contains, `"dominantStage":"native_fence"`)
	c.Check(logs.String(), qt.Contains, `"events":1`)
	c.Check(s.ctx.Err(), qt.IsNil)
	c.Check(s.metadata("agent").Documents[uri], qt.Equals, int32(7))
	c.Check(string(s.documents[uri].Content), qt.Equals, "package unsaved\n")
}

// linkedProxy selects a module whose linked.go is a link to source.go, which
// lies in the checkout but outside the module.
func linkedProxy(t *testing.T) (f *proxyFixture, link, target string) {
	t.Helper()
	c := qt.New(t)
	f = refreshingProxy(t)
	s := f.session
	checkout := s.spec.Root
	module := filepath.Join(checkout, "module")
	link, target = filepath.Join(module, "linked.go"), filepath.Join(checkout, "source.go")
	c.Assert(os.Mkdir(module, 0o700), qt.IsNil)
	if err := os.Symlink(filepath.FromSlash("../source.go"), link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	s.spec.Root, s.spec.CheckoutRoot, s.spec.ReadRoots, s.editorRoot = module, checkout, []string{module}, module
	options, err := watch.Pin(watch.Options{Roots: s.spec.ReadRoots, LinkRoot: checkout, MaxFiles: 100, MaxBytes: 1 << 20, MaxRegistrations: 8})
	c.Assert(err, qt.IsNil)
	s.watchOptions = options
	s.inventory, err = watch.Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	return f, link, target
}

func TestEditorPollReportsLinkedFilesUnderTheirLinkName(t *testing.T) {
	c := qt.New(t)
	f, link, target := linkedProxy(t)
	s := f.session
	open := func(path string) error {
		return change(t, s, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{"uri": watch.PathURI(path), "version": 1, "text": "package unsaved\n"}})
	}
	c.Assert(open(target), qt.IsNotNil)
	c.Assert(open(link), qt.IsNil)

	polled := make(chan error, 1)
	c.Assert(os.WriteFile(target, []byte("package edited\n"), 0o600), qt.IsNil)
	go func() { polled <- s.pollOnce(t.Context(), periodicRefresh) }()
	changed := receive(t, f.backend, f.backendReader)
	c.Assert(changed.Method, qt.Equals, "workspace/didChangeWatchedFiles")
	var params struct {
		Changes []watch.Event `json:"changes"`
	}
	c.Assert(json.Unmarshal(changed.Params, &params), qt.IsNil)
	c.Assert(params.Changes, qt.DeepEquals, []watch.Event{{URI: watch.PathURI(link), Type: watch.Changed}})
	answerFence(t, f, receive(t, f.backend, f.backendReader))
	c.Assert(<-polled, qt.IsNil)
}

func TestEditorPollRestsWhileTheEditorIsSilent(t *testing.T) {
	c := qt.New(t)
	f := proxy(t)
	s := f.session
	s.registry.limits.PollInterval = time.Second
	send(t, f.editor, map[string]any{"jsonrpc": "2.0", "method": "$/setTrace", "params": map[string]any{"value": "off"}})
	c.Assert(receive(t, f.backend, f.backendReader).Method, qt.Equals, "$/setTrace")
	s.mu.Lock()
	heard := s.used
	s.mu.Unlock()
	c.Assert(time.Since(heard) < time.Minute, qt.IsTrue)

	polls := func(from, seconds int) (n int) {
		for i := range seconds {
			if !s.resting(heard.Add(time.Duration(from+i) * time.Second)) {
				n++
			}
		}
		return n
	}
	// Requests to a separate gopls depend on the polls.
	c.Assert(polls(300, 300), qt.Equals, 300)
	s.buildInputs = &editorBuildInputs{}
	s.observed = time.Time{}
	c.Assert(polls(1, 10), qt.Equals, 10)
	polls(11, 289)
	c.Assert(polls(300, 300), qt.Equals, 10)

	s.mu.Lock()
	s.used = heard.Add(600 * time.Second)
	s.mu.Unlock()
	c.Assert(polls(600, 10), qt.Equals, 10)
}
