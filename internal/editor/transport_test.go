package editor

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/lspwire"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/supervisor"
	"github.com/go-extras/goplsd/internal/watch"
)

type proxyFixture struct {
	session                     *session
	editor, backend             net.Conn
	editorReader, backendReader *bufio.Reader
	failures                    chan error
}

func proxy(t *testing.T) *proxyFixture {
	t.Helper()
	return proxyWith(t, nil)
}

func proxyWith(t *testing.T, adjust func(*manager.Options)) *proxyFixture {
	t.Helper()
	return newProxyFixture(t, adjust, nil)
}

// newProxyFixture starts a session. The prepare function can change it before.
func newProxyFixture(t *testing.T, adjust func(*manager.Options), prepare func(*session)) *proxyFixture {
	t.Helper()
	c := qt.New(t)
	s := fixtureWith(t, adjust)
	down, client := net.Pipe()
	up, native := net.Pipe()
	c.Assert(s.down.Close(), qt.IsNil)
	s.down = down
	s.reader = bufio.NewReaderSize(down, lspwire.MaxHeader)
	s.upstream = poolUpstream{&supervisor.EditorSession{Conn: up, Reader: bufio.NewReaderSize(up, lspwire.MaxHeader)}}
	f := &proxyFixture{session: s, editor: client, backend: native, editorReader: bufio.NewReaderSize(client, lspwire.MaxHeader), backendReader: bufio.NewReaderSize(native, lspwire.MaxHeader), failures: make(chan error, 3)}

	if prepare != nil {
		prepare(s)
	}
	startup, stopStartup := context.WithTimeout(s.ctx, s.registry.limits.InitializationTimeout)
	t.Cleanup(stopStartup)
	var workers sync.WaitGroup
	for _, run := range []func() error{s.readDown, s.readUp, func() error { return s.dispatch(startup) }} {
		// As in session.run, the end of one loop ends the session.
		workers.Go(func() { f.failures <- run(); s.cancel() })
	}
	t.Cleanup(func() {
		s.cancel()
		c.Check(down.Close(), qt.IsNil)
		c.Check(client.Close(), qt.IsNil)
		c.Check(up.Close(), qt.IsNil)
		c.Check(native.Close(), qt.IsNil)
		workers.Wait()
	})
	return f
}
func send(t *testing.T, conn net.Conn, value any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	qt.New(t).Assert(lspwire.Write(ctx, conn, encoded(t, value)), qt.IsNil)
}
func receive(t *testing.T, conn net.Conn, reader *bufio.Reader) envelope {
	t.Helper()
	c := qt.New(t)
	c.Assert(conn.SetReadDeadline(time.Now().Add(2*time.Second)), qt.IsNil)
	raw, err := lspwire.Read(reader)
	c.Assert(err, qt.IsNil)
	message, err := parse(raw)
	c.Assert(err, qt.IsNil)
	return message
}
func TestTwoEditorsPreserveIndependentRequestAndCallbackIDs(t *testing.T) {
	c := qt.New(t)
	a, b := proxy(t), proxy(t)
	for _, test := range []struct {
		proxy *proxyFixture
		value string
	}{{a, "alpha"}, {b, "beta"}} {
		f := test.proxy
		send(t, f.editor, map[string]any{"jsonrpc": "2.0", "id": "same-id", "method": "workspace/symbol", "params": map[string]any{"query": test.value}})
		request := receive(t, f.backend, f.backendReader)
		c.Assert(string(request.ID), qt.Equals, `"same-id"`)
		c.Assert(string(request.Params), qt.Contains, test.value)
		send(t, f.backend, map[string]any{"jsonrpc": "2.0", "id": 17, "method": "window/showMessageRequest", "params": map[string]any{"message": test.value}})
		callback := receive(t, f.editor, f.editorReader)
		c.Assert(string(callback.ID), qt.Equals, "17")
		c.Assert(string(callback.Params), qt.Contains, test.value)
		send(t, f.editor, map[string]any{"jsonrpc": "2.0", "id": 17, "result": map[string]any{"title": "selected by " + test.value}})
		response := receive(t, f.backend, f.backendReader)
		c.Assert(string(response.Result), qt.Contains, test.value)
		send(t, f.backend, map[string]any{"jsonrpc": "2.0", "id": "same-id", "result": test.value})
		response = receive(t, f.editor, f.editorReader)
		c.Assert(string(response.Result), qt.Equals, `"`+test.value+`"`)
	}
}
func TestEditorAnswersCallbacksWhileOverlayFenceIsBlocked(t *testing.T) {
	c := qt.New(t)
	f := proxy(t)
	uri := watch.PathURI(filepath.Join(f.session.spec.Root, "source.go"))
	send(t, f.editor, map[string]any{"jsonrpc": "2.0", "method": "textDocument/didOpen", "params": map[string]any{"textDocument": map[string]any{"uri": uri, "version": 4, "text": "package unsaved\n"}}})
	opened := receive(t, f.backend, f.backendReader)
	c.Assert(opened.Method, qt.Equals, "textDocument/didOpen")
	fence := receive(t, f.backend, f.backendReader)
	c.Assert(fence.Method, qt.Equals, "gopls/sessions")
	send(t, f.backend, map[string]any{"jsonrpc": "2.0", "id": "config", "method": "workspace/configuration", "params": map[string]any{"items": []any{map[string]any{"section": "gopls"}}}})
	callback := receive(t, f.editor, f.editorReader)
	c.Assert(string(callback.ID), qt.Equals, `"config"`)
	send(t, f.editor, map[string]any{"jsonrpc": "2.0", "id": "config", "result": []any{map[string]any{"staticcheck": true}}})
	reply := receive(t, f.backend, f.backendReader)
	c.Assert(string(reply.Result), qt.Contains, "staticcheck")
	c.Assert(string(reply.Result), qt.Contains, "GOOS")
	send(t, f.backend, map[string]any{"jsonrpc": "2.0", "id": fence.ID, "result": map[string]any{"currentClientID": ""}})
	send(t, f.editor, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "workspace/symbol", "params": map[string]any{"query": "unsaved"}})
	query := receive(t, f.backend, f.backendReader)
	c.Assert(query.Method, qt.Equals, "workspace/symbol")
	metadata := f.session.metadata("agent")
	c.Assert(metadata.Documents[uri], qt.Equals, int32(4))
	c.Assert(metadata.DocumentSequence, qt.Equals, uint64(1))
}
func TestQueuedCancellationNeverForwardsCancelledRequest(t *testing.T) {
	c := qt.New(t)
	f := proxy(t)
	c.Assert(f.session.lock(t.Context()), qt.IsNil)
	var unlock sync.Once
	release := func() { unlock.Do(f.session.unlock) }
	defer release()
	send(t, f.editor, map[string]any{"jsonrpc": "2.0", "id": 8, "method": "workspace/symbol", "params": map[string]any{"query": "never"}})
	send(t, f.editor, map[string]any{"jsonrpc": "2.0", "method": "$/cancelRequest", "params": map[string]any{"id": 8}})
	// A server callback and its response travel through the same downstream reader
	// after cancellation, giving a deterministic processing fence without sleeps.
	send(t, f.backend, map[string]any{"jsonrpc": "2.0", "id": "callback", "method": "window/showMessageRequest", "params": map[string]any{"message": "fence"}})
	receive(t, f.editor, f.editorReader)
	send(t, f.editor, map[string]any{"jsonrpc": "2.0", "id": "callback", "result": nil})
	reply := receive(t, f.backend, f.backendReader)
	c.Assert(string(reply.ID), qt.Equals, `"callback"`)
	release()
	response := receive(t, f.editor, f.editorReader)
	c.Assert(string(response.ID), qt.Equals, "8")
	c.Assert(string(response.Error), qt.Contains, "-32800")
	f.session.mu.Lock()
	count := len(f.session.pending)
	f.session.mu.Unlock()
	c.Assert(count, qt.Equals, 0)
}
func TestForeignNativeReplyCannotReachEditor(t *testing.T) {
	c := qt.New(t)
	f := proxy(t)
	send(t, f.backend, map[string]any{"jsonrpc": "2.0", "id": "other-editor", "result": "secret"})
	select {
	case err := <-f.failures:
		c.Assert(err, qt.IsNotNil)
		c.Assert(err, qt.Not(qt.ErrorIs), io.EOF)
	case <-time.After(time.Second):
		t.Fatal("foreign reply was accepted")
	}
}

// The broker refuses a native initialize result outside its contract. The
// editor still gets a response to its initialize request before the close.
func TestRefusedNativeInitializeResultAnswersEditor(t *testing.T) {
	c := qt.New(t)
	f := proxy(t)
	f.session.mu.Lock()
	f.session.initID = "s:init"
	f.session.pending["s:init"] = requestState{id: json.RawMessage(`"init"`), method: "initialize"}
	f.session.mu.Unlock()
	send(t, f.backend, map[string]any{"jsonrpc": "2.0", "id": "init", "result": map[string]any{"capabilities": map[string]any{"positionEncoding": "utf-8"}}})
	response := receive(t, f.editor, f.editorReader)
	c.Assert(string(response.ID), qt.Equals, `"init"`)
	c.Assert(response.Result, qt.IsNil)
	var failure struct {
		Code int              `json:"code"`
		Data contract.Failure `json:"data"`
	}
	c.Assert(json.Unmarshal(response.Error, &failure), qt.IsNil)
	c.Assert(failure.Code, qt.Equals, -32803)
	c.Assert(failure.Data.Code, qt.Equals, contract.CodeUnsupportedBackend)
	select {
	case err := <-f.failures:
		typed, ok := errors.AsType[*contract.Error](err)
		c.Assert(ok, qt.IsTrue, qt.Commentf("%v", err))
		c.Assert(typed.Data().Code, qt.Equals, contract.CodeUnsupportedBackend)
	case <-time.After(time.Second):
		t.Fatal("refused native initialize result did not end the session")
	}
}
func TestCancelledLSPRequestPreservesOriginalID(t *testing.T) {
	c := qt.New(t)
	f := proxy(t)
	send(t, f.editor, map[string]any{"jsonrpc": "2.0", "id": "native-id", "method": "workspace/symbol", "params": map[string]any{"query": "slow"}})
	receive(t, f.backend, f.backendReader)
	send(t, f.editor, map[string]any{"jsonrpc": "2.0", "method": "$/cancelRequest", "params": map[string]any{"id": "native-id"}})
	cancel := receive(t, f.backend, f.backendReader)
	c.Assert(cancel.Method, qt.Equals, "$/cancelRequest")
	var params struct {
		ID json.RawMessage `json:"id"`
	}
	c.Assert(json.Unmarshal(cancel.Params, &params), qt.IsNil)
	c.Assert(string(params.ID), qt.Equals, `"native-id"`)
	send(t, f.backend, map[string]any{"jsonrpc": "2.0", "id": "native-id", "error": map[string]any{"code": -32800, "message": "cancelled"}})
	response := receive(t, f.editor, f.editorReader)
	c.Assert(string(response.ID), qt.Equals, `"native-id"`)
	c.Assert(string(response.Error), qt.Contains, "-32800")
}

func TestEscapedStringIDsKeepTypedIdentityAndOriginalRepresentation(t *testing.T) {
	c := qt.New(t)
	f := proxy(t)
	original := json.RawMessage(`"request\u0031\u000a"`)
	send(t, f.editor, map[string]any{"jsonrpc": "2.0", "id": original, "method": "workspace/symbol", "params": map[string]any{"query": "value"}})
	request := receive(t, f.backend, f.backendReader)
	c.Assert(string(request.ID), qt.Equals, string(original))
	send(t, f.editor, map[string]any{"jsonrpc": "2.0", "method": "$/cancelRequest", "params": map[string]any{"id": "request1\n"}})
	cancellation := receive(t, f.backend, f.backendReader)
	c.Assert(cancellation.Method, qt.Equals, "$/cancelRequest")
	send(t, f.backend, map[string]any{"jsonrpc": "2.0", "id": "request1\n", "result": []any{}})
	response := receive(t, f.editor, f.editorReader)
	c.Assert(string(response.ID), qt.Equals, string(original))
	callbackID := json.RawMessage(`"server\u0031"`)
	send(t, f.backend, map[string]any{"jsonrpc": "2.0", "id": callbackID, "method": "window/showMessageRequest", "params": map[string]any{"message": "choose"}})
	callback := receive(t, f.editor, f.editorReader)
	c.Assert(string(callback.ID), qt.Equals, string(callbackID))
	send(t, f.editor, map[string]any{"jsonrpc": "2.0", "id": "server1", "result": nil})
	response = receive(t, f.backend, f.backendReader)
	c.Assert(string(response.ID), qt.Equals, string(callbackID))
	for _, id := range []any{1, "1"} {
		send(t, f.editor, map[string]any{"jsonrpc": "2.0", "id": id, "method": "workspace/symbol", "params": map[string]any{}})
		receive(t, f.backend, f.backendReader)
	}
	for _, id := range []any{"1", 1} {
		send(t, f.backend, map[string]any{"jsonrpc": "2.0", "id": id, "result": id})
		reply := receive(t, f.editor, f.editorReader)
		c.Assert(string(reply.ID), qt.Equals, string(encoded(t, id)))
	}
}

func TestLiteralHTMLRequestAndCallbackIDsKeepOriginalEncoding(t *testing.T) {
	c := qt.New(t)
	f := proxy(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	c.Assert(lspwire.Write(ctx, f.editor, []byte(`{"jsonrpc":"2.0","id":"request<>&","method":"workspace/symbol","params":{"query":"value"}}`)), qt.IsNil)
	request := receive(t, f.backend, f.backendReader)
	c.Assert(string(request.ID), qt.Equals, `"request<>&"`)
	// A native JSON encoder may escape HTML characters. The broker restores
	// the original token rather than changing the editor's chosen encoding.
	send(t, f.backend, map[string]any{"jsonrpc": "2.0", "id": "request<>&", "result": []any{}})
	response := receive(t, f.editor, f.editorReader)
	c.Assert(string(response.ID), qt.Equals, `"request<>&"`)
	c.Assert(lspwire.Write(ctx, f.backend, []byte(`{"jsonrpc":"2.0","id":"callback<>&","method":"window/showMessageRequest","params":{"message":"choose"}}`)), qt.IsNil)
	callback := receive(t, f.editor, f.editorReader)
	c.Assert(string(callback.ID), qt.Equals, `"callback<>&"`)
	send(t, f.editor, map[string]any{"jsonrpc": "2.0", "id": "callback<>&", "result": nil})
	response = receive(t, f.backend, f.backendReader)
	c.Assert(string(response.ID), qt.Equals, `"callback<>&"`)
	c.Assert(lspwire.Write(ctx, f.editor, []byte(`{"jsonrpc":"2.0","id":"refused<>&","method":"workspace/executeCommand","params":{"command":"gopls.start_debugging"}}`)), qt.IsNil)
	response = receive(t, f.editor, f.editorReader)
	c.Assert(string(response.ID), qt.Equals, `"refused<>&"`)
	c.Assert(string(response.Error), qt.Contains, "permission_denied")
}

func TestEffectfulCommandsRefusedBeforeNativeDispatch(t *testing.T) {
	for _, test := range []struct {
		name, method string
		params       any
	}{
		{"debug", "workspace/executeCommand", map[string]any{"command": "gopls.start_debugging", "arguments": []any{map[string]any{"Addr": "0.0.0.0:0"}}}},
		{"generate", "workspace/executeCommand", map[string]any{"command": "gopls.generate"}},
		{"test execution", "workspace/executeCommand", map[string]any{"command": "gopls.run_tests"}},
		{"nested dispatch", "workspace/executeCommand", map[string]any{"command": "gopls.lsp"}},
		{"extract to new file without its location", "workspace/executeCommand", map[string]any{"command": "gopls.extract_to_new_file"}},
		{"code action dispatch", "codeAction/resolve", map[string]any{"title": "forged action", "data": map[string]any{"command": "gopls.start_debugging"}}},
		{"interactive dispatch", "command/resolve", map[string]any{"command": "gopls.generate"}},
		{"unsafe fix subtype", "workspace/executeCommand", map[string]any{"command": "gopls.apply_fix", "arguments": []any{map[string]any{"Fix": "extract_to_new_file"}}}},
		{"unsafe resolved fix subtype", "codeAction/resolve", map[string]any{"title": "forged fix", "data": map[string]any{"command": "gopls.apply_fix", "arguments": []any{map[string]any{"Fix": "extract_to_new_file"}}}}},
		{"malformed signature change", "workspace/executeCommand", map[string]any{"command": "gopls.change_signature", "arguments": []any{map[string]any{}, map[string]any{}}}},
		{"malformed resolved signature change", "codeAction/resolve", map[string]any{"title": "forged change", "data": map[string]any{"command": "gopls.change_signature"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			f := proxy(t)
			send(t, f.editor, map[string]any{"jsonrpc": "2.0", "id": "blocked", "method": test.method, "params": test.params})
			result := receive(t, f.editor, f.editorReader)
			c.Assert(string(result.Error), qt.Contains, "permission_denied")
			// A subsequent permitted request is the first frame seen by native gopls.
			send(t, f.editor, map[string]any{"jsonrpc": "2.0", "id": "allowed", "method": "workspace/executeCommand", "params": map[string]any{"command": "gopls.views"}})
			first := receive(t, f.backend, f.backendReader)
			c.Assert(string(first.ID), qt.Equals, `"allowed"`)
		})
	}
}

func TestParameterlessShutdownAndExitKeepNativeLifecycle(t *testing.T) {
	c := qt.New(t)
	f := proxy(t)
	registry := f.session.registry
	registry.mu.Lock()
	registry.sessions[f.session.info.Handle] = f.session
	registry.mu.Unlock()
	binding, err := registry.Attach(t.Context(), f.session.info.Handle, "agent")
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(binding.Release(), qt.IsNil) })
	metadata := f.session.metadata("agent")
	send(t, f.editor, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "shutdown"})
	request := receive(t, f.backend, f.backendReader)
	c.Assert(request.Method, qt.Equals, "shutdown")
	send(t, f.backend, map[string]any{"jsonrpc": "2.0", "id": 1, "result": nil})
	response := receive(t, f.editor, f.editorReader)
	c.Assert(string(response.Result), qt.Equals, "null")
	// The editor may delay exit after a successful shutdown response.
	// Its existing and new MCP clients must already see a retired handle.
	var stale *contract.Error
	_, err = registry.Lookup(f.session.info.Handle)
	c.Assert(err, qt.ErrorAs, &stale)
	c.Assert(stale.Data().Code, qt.Equals, contract.CodeStaleGeneration)
	_, err = registry.Attach(t.Context(), f.session.info.Handle, "late agent")
	c.Assert(err, qt.ErrorAs, &stale)
	c.Assert(stale.Data().Code, qt.Equals, contract.CodeStaleGeneration)
	_, _, _, _, call, err := binding.begin(t.Context(), 0, 0)
	c.Assert(call, qt.IsNil)
	c.Assert(err, qt.ErrorAs, &stale)
	c.Assert(stale.Data().Code, qt.Equals, contract.CodeStaleGeneration)
	_, _, err = binding.PinDelivery(t.Context(), metadata)
	c.Assert(err, qt.ErrorAs, &stale)
	c.Assert(stale.Data().Code, qt.Equals, contract.CodeStaleGeneration)
	send(t, f.editor, map[string]any{"jsonrpc": "2.0", "method": "exit"})
	c.Assert(receive(t, f.backend, f.backendReader).Method, qt.Equals, "exit")
}

type startingUpstream struct{ Upstream }

func (startingUpstream) Initialized(ctx context.Context, _ json.RawMessage) error {
	return ctx.Err()
}

// Slow cold builds can hold the initialized notification's synchronization
// request well past the time allowed for an ordinary tool call.
func TestEditorInitializedUsesRemainingStartupTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		f, fence := beginStartupFence(t)
		send(t, f.backend, map[string]any{"jsonrpc": "2.0", "id": fence.ID, "result": map[string]any{"currentClientID": ""}})
		synctest.Wait()
		select {
		case <-f.session.ready:
		default:
			t.Fatal("the initialization fence did not release the session")
		}
		c.Assert(f.session.info.State, qt.Equals, "ready")
	})
}

func TestEditorInitializedCannotRestartStartupClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		f, _ := beginStartupFence(t)
		// Five seconds have elapsed since the six-second budget began.
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case err := <-f.failures:
			c.Assert(err, qt.ErrorIs, context.DeadlineExceeded)
		default:
			t.Fatal("the initialized notification restarted the startup clock")
		}
	})
}

func beginStartupFence(t *testing.T) (*proxyFixture, envelope) {
	t.Helper()
	c := qt.New(t)
	f := newProxyFixture(t, func(limits *manager.Options) {
		limits.RequestTimeout = time.Second
		limits.InitializationTimeout = 6 * time.Second
	}, func(s *session) {
		s.info.State = "initializing"
		s.initResult = json.RawMessage(`{"capabilities":{}}`)
		s.upstream = startingUpstream{s.upstream}
	})
	time.Sleep(3 * time.Second)
	send(t, f.editor, map[string]any{"jsonrpc": "2.0", "method": "initialized", "params": map[string]any{}})
	notification := receive(t, f.backend, f.backendReader)
	c.Assert(notification.Method, qt.Equals, "initialized")
	fence := receive(t, f.backend, f.backendReader)
	c.Assert(fence.Method, qt.Equals, "gopls/sessions")
	time.Sleep(2 * time.Second)
	synctest.Wait()
	select {
	case err := <-f.failures:
		t.Fatalf("the cold load still had startup time left: %v", err)
	default:
	}
	return f, fence
}
