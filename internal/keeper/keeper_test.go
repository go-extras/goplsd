package keeper

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
)

type fixtureWatcher struct {
	mu    sync.Mutex
	ids   map[string]bool
	added chan string
}

func (w *fixtureWatcher) Register(id string, _ json.RawMessage) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ids[id] = true
	w.added <- id
	return nil
}
func (w *fixtureWatcher) Unregister(id string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.ids, id)
	return nil
}

func fixtureClient(t *testing.T, watcher Watcher) (*Client, net.Conn) {
	t.Helper()
	conn, peer := net.Pipe()
	client, err := New(conn, Options{Identity: contract.Identity{ContextID: "fixture", Generation: 1, BackendEpoch: 9}, Root: t.TempDir(), Environment: map[string]string{"GOWORK": "off"}, Watcher: watcher})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		client.Abort()
		if err := peer.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Error(err)
		}
		select {
		case <-client.Done():
		case <-time.After(time.Second):
			t.Error("reader did not join")
		}
	})
	return client, peer
}

func readMessage(conn net.Conn, reader *bufio.Reader) (message, error) {
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return message{}, err
	}
	raw, err := readFrame(reader)
	if err != nil {
		return message{}, err
	}
	var result message
	err = json.Unmarshal(raw, &result)
	return result, err
}
func sendMessage(conn net.Conn, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if err := conn.SetWriteDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return err
	}
	_, err = fmt.Fprintf(conn, "Content-Length: %d\r\n\r\n%s", len(raw), raw)
	return err
}

func callback(conn net.Conn, reader *bufio.Reader, method string, params any) (message, error) {
	if err := sendMessage(conn, map[string]any{"jsonrpc": "2.0", "id": "callback-1", "method": method, "params": params}); err != nil {
		return message{}, err
	}
	response, err := readMessage(conn, reader)
	if err == nil && string(response.ID) != `"callback-1"` {
		err = errors.New("callback response ID changed")
	}
	return response, err
}

func TestCallbacksDuringPendingRequestAndCleanup(t *testing.T) {
	t.Parallel()
	watcher := &fixtureWatcher{ids: make(map[string]bool), added: make(chan string, 2)}
	k, peer := fixtureClient(t, watcher)
	server := make(chan error, 1)
	go func() {
		server <- func() error {
			reader := bufio.NewReaderSize(peer, maxHeader)
			request, err := readMessage(peer, reader)
			if err != nil {
				return err
			}
			configuration, err := callback(peer, reader, "workspace/configuration", map[string]any{"items": []any{map[string]any{"section": "gopls"}, map[string]any{"section": "unsupported"}}})
			if err != nil {
				return err
			}
			var values []map[string]any
			if err := json.Unmarshal(configuration.Result, &values); err != nil {
				return err
			}
			if len(values) != 2 || values[0]["telemetryPrompt"] != false || values[1] != nil {
				return errors.New("incorrect configuration callback")
			}
			registered, err := callback(peer, reader, "client/registerCapability", map[string]any{"registrations": []any{map[string]any{"id": "watch-1", "method": "workspace/didChangeWatchedFiles", "registerOptions": map[string]any{"watchers": []any{map[string]any{"globPattern": "**/*.go"}}}}}})
			if err != nil {
				return err
			}
			if registered.Error != nil {
				return registered.Error
			}
			progress, err := callback(peer, reader, "window/workDoneProgress/create", map[string]any{"token": 7})
			if err != nil {
				return err
			}
			if progress.Error != nil {
				return progress.Error
			}
			for _, value := range []any{map[string]any{"kind": "begin", "title": initialTitle}, map[string]any{"kind": "end"}} {
				if err := sendMessage(peer, map[string]any{"jsonrpc": "2.0", "method": "$/progress", "params": map[string]any{"token": 7, "value": value}}); err != nil {
					return err
				}
			}
			edit, err := callback(peer, reader, "workspace/applyEdit", map[string]any{"edit": map[string]any{}})
			if err != nil {
				return err
			}
			if !strings.Contains(string(edit.Result), `"applied":false`) {
				return errors.New("edit implicitly accepted")
			}
			unknown, err := callback(peer, reader, "unsupported/callback", nil)
			if err != nil {
				return err
			}
			if unknown.Error == nil || unknown.Error.Code != -32601 {
				return errors.New("unknown callback did not receive method-not-found")
			}
			return sendMessage(peer, map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": map[string]any{"ok": true}})
		}()
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var result struct{ OK bool }
	if err := k.Call(ctx, "fixture/query", nil, &result); err != nil || !result.OK {
		t.Fatalf("pending request: result=%+v err=%v", result, err)
	}
	if err := k.AwaitInitialLoad(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-server; err != nil {
		t.Fatal(err)
	}
	k.Abort()
	<-k.Done()
	watcher.mu.Lock()
	defer watcher.mu.Unlock()
	if len(watcher.ids) != 0 {
		t.Fatal("watch registrations outlived connection")
	}
}

func TestCancellationIsConnectionScoped(t *testing.T) {
	t.Parallel()
	first, firstPeer := fixtureClient(t, nil)
	second, secondPeer := fixtureClient(t, nil)
	firstCtx, cancelFirst := context.WithCancel(t.Context())
	firstResult := make(chan error, 1)
	go func() { firstResult <- first.Call(firstCtx, "wait", nil, nil) }()
	reader := bufio.NewReaderSize(firstPeer, maxHeader)
	request, err := readMessage(firstPeer, reader)
	if err != nil {
		t.Fatal(err)
	}
	if string(request.ID) != "1" {
		t.Fatalf("first ID %s", request.ID)
	}
	secondResult := make(chan error, 1)
	go func() { secondResult <- second.Call(t.Context(), "same-id", nil, nil) }()
	secondReader := bufio.NewReaderSize(secondPeer, maxHeader)
	other, err := readMessage(secondPeer, secondReader)
	if err != nil {
		t.Fatal(err)
	}
	if string(other.ID) != string(request.ID) {
		t.Fatal("fixture did not reuse numeric IDs")
	}
	cancelFirst()
	cancellation, err := readMessage(firstPeer, reader)
	if err != nil {
		t.Fatal(err)
	}
	if cancellation.Method != "$/cancelRequest" || !strings.Contains(string(cancellation.Params), `"id":1`) {
		t.Fatalf("incorrect cancellation %+v", cancellation)
	}
	if err := <-firstResult; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation lost: %v", err)
	}
	if err := sendMessage(secondPeer, map[string]any{"jsonrpc": "2.0", "id": other.ID, "result": nil}); err != nil {
		t.Fatal(err)
	}
	if err := <-secondResult; err != nil {
		t.Fatal("other connection cancelled", err)
	}
	if err := sendMessage(firstPeer, map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": nil}); err != nil {
		t.Fatal(err)
	}
}

func TestShutdownAnswersCallbackBeforeExit(t *testing.T) {
	t.Parallel()
	k, peer := fixtureClient(t, nil)
	server := make(chan error, 1)
	go func() {
		server <- func() error {
			reader := bufio.NewReaderSize(peer, maxHeader)
			shutdown, err := readMessage(peer, reader)
			if err != nil {
				return err
			}
			if shutdown.Method != "shutdown" {
				return errors.New("expected shutdown")
			}
			folders, err := callback(peer, reader, "workspace/workspaceFolders", nil)
			if err != nil {
				return err
			}
			if folders.Error != nil {
				return folders.Error
			}
			if err := sendMessage(peer, map[string]any{"jsonrpc": "2.0", "id": shutdown.ID, "result": nil}); err != nil {
				return err
			}
			exit, err := readMessage(peer, reader)
			if err != nil {
				return err
			}
			if exit.Method != "exit" || len(exit.ID) > 0 {
				return errors.New("expected exit notification")
			}
			return nil
		}()
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := k.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-server; err != nil {
		t.Fatal(err)
	}
	select {
	case <-k.Done():
	default:
		t.Fatal("shutdown returned before reader joined")
	}
}

func TestMalformedFrameFailsOnlyOwnedPendingCalls(t *testing.T) {
	t.Parallel()
	k, peer := fixtureClient(t, nil)
	result := make(chan error, 1)
	go func() { result <- k.Call(t.Context(), "wait", nil, nil) }()
	if _, err := readMessage(peer, bufio.NewReaderSize(peer, maxHeader)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(peer, "Content-Length: 4194305\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	err := <-result
	var failure *contract.Error
	if !errors.As(err, &failure) || failure.Data().Identity.BackendEpoch != 9 {
		t.Fatalf("unbound transport error: %v", err)
	}
	select {
	case <-k.Done():
	case <-time.After(time.Second):
		t.Fatal("malformed frame did not close transport")
	}
}

func TestInitialLoadAtProgressCapacityKeepsCompletedResult(t *testing.T) {
	for _, failedBeforeEnd := range []bool{false, true} {
		t.Run(fmt.Sprint(failedBeforeEnd), func(t *testing.T) {
			k := &Client{progress: make(map[string]string), initialDone: make(chan struct{}), done: make(chan struct{})}
			for i := range 1024 {
				k.progress[fmt.Sprint(i)] = ""
			}
			notify := func(method, params string) { k.notification(message{Method: method, Params: json.RawMessage(params)}) }
			notify("$/progress", `{"token":1024,"value":{"kind":"begin","title":"overflow"}}`)
			if len(k.progress) != 1024 {
				t.Fatal("new progress token bypassed limit")
			}
			notify("$/progress", `{"token":1023,"value":{"kind":"begin","title":"diagnosing initial workspace load"}}`)
			if failedBeforeEnd {
				notify("window/showMessage", `{"type":1,"message":"initial error"}`)
			}
			notify("$/progress", `{"token":1023,"value":{"kind":"end"}}`)
			select {
			case <-k.initialDone:
			default:
				t.Fatal("existing token did not complete at capacity")
			}
			before := k.AwaitInitialLoad(t.Context())
			notify("window/showMessage", `{"type":1,"message":"unrelated later error"}`)
			after := k.AwaitInitialLoad(t.Context())
			if (before != nil) != failedBeforeEnd || after != before {
				t.Fatalf("initial result changed after completion: before=%v after=%v", before, after)
			}
		})
	}
}

func TestInitialLoadInterruptedByConnectionEnd(t *testing.T) {
	for _, completed := range []bool{false, true} {
		t.Run(fmt.Sprint(completed), func(t *testing.T) {
			k := &Client{progress: make(map[string]string), initialDone: make(chan struct{}), done: make(chan struct{})}
			notify := func(method, params string) { k.notification(message{Method: method, Params: json.RawMessage(params)}) }
			notify("$/progress", `{"token":1,"value":{"kind":"begin","title":"diagnosing initial workspace load"}}`)
			if completed {
				notify("$/progress", `{"token":1,"value":{"kind":"end"}}`)
			}
			close(k.done)
			// Both channels may be closed; the select must not pick the interruption at random.
			for range 64 {
				err := k.AwaitInitialLoad(t.Context())
				if completed && err != nil {
					t.Fatalf("a load that completed before the connection ended lost its result: %v", err)
				}
				if !completed && !errors.Is(err, ErrInitialLoadInterrupted) {
					t.Fatalf("an unfinished load ended by the connection is %v, want ErrInitialLoadInterrupted", err)
				}
			}
		})
	}
}
