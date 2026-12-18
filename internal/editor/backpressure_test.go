package editor

// These tests run the session's transport loops directly, like the other
// transport tests: the package has no exported entry point that starts them
// without a native backend.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/lspwire"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/watch"
)

// smallQueue makes a few hundred bytes of notifications exceed the queue.
const smallQueue = 16 << 10

// frame encodes one LSP message with its header, as an editor writes it.
func frame(t *testing.T, value any) []byte {
	t.Helper()
	body := encoded(t, value)
	return append(fmt.Appendf(nil, "Content-Length: %d\r\n\r\n", len(body)), body...)
}

// sourceEdits opens source.go and changes it, count notifications in all.
// The document version of each notification is its position, from 1.
func sourceEdits(t *testing.T, s *session, count, size int) [][]byte {
	t.Helper()
	uri := watch.PathURI(filepath.Join(s.spec.Root, "source.go"))
	text := func(version int) string {
		return fmt.Sprintf("package fixture\n\n// %d %s\n", version, strings.Repeat("x", size))
	}
	frames := [][]byte{frame(t, map[string]any{"jsonrpc": "2.0", "method": "textDocument/didOpen", "params": map[string]any{
		"textDocument": map[string]any{"uri": uri, "languageId": "go", "version": 1, "text": text(1)},
	}})}
	for version := 2; version <= count; version++ {
		frames = append(frames, frame(t, map[string]any{"jsonrpc": "2.0", "method": "textDocument/didChange", "params": map[string]any{
			"textDocument":   map[string]any{"uri": uri, "version": version},
			"contentChanges": []map[string]string{{"text": text(version)}},
		}}))
	}
	return frames
}

// editorBurst writes frames back to back without a deadline, as an editor
// sends notifications that get no reply. net.Pipe returns from a write only
// after the session has read the whole frame, so written counts the frames
// that the session holds.
type editorBurst struct {
	written atomic.Int32
	done    chan error
}

func startBurst(conn net.Conn, frames [][]byte) *editorBurst {
	b := &editorBurst{done: make(chan error, 1)}
	go func() {
		for _, raw := range frames {
			if _, err := conn.Write(raw); err != nil {
				b.done <- err
				return
			}
			b.written.Add(1)
		}
		b.done <- nil
	}()
	return b
}

// expectForwarded reads count notifications on the native side, checks that
// their versions run from first without a gap, and answers the fence that
// follows each one. beforeFence, if set, runs before each answer.
func expectForwarded(t *testing.T, f *proxyFixture, first, count int, beforeFence func(version int)) {
	t.Helper()
	c := qt.New(t)
	for version := first; version < first+count; version++ {
		notification := receive(t, f.backend, f.backendReader)
		var params struct {
			TextDocument struct {
				Version int `json:"version"`
			} `json:"textDocument"`
		}
		c.Assert(json.Unmarshal(notification.Params, &params), qt.IsNil)
		c.Assert(params.TextDocument.Version, qt.Equals, version, qt.Commentf("%s", notification.Method))
		fence := receive(t, f.backend, f.backendReader)
		if beforeFence != nil {
			beforeFence(version)
		}
		answerFence(t, f, fence)
	}
}

func queueState(s *session) (frames int, bytes int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queue), s.queuedBytes
}

// An editor gets no reply to a notification, so it cannot pace them. A burst
// larger than the queue must slow the editor down instead of ending its
// session (#443), and every notification must reach the native session once
// and in order.
func TestEditorNotificationBurstKeepsTheSession(t *testing.T) {
	for _, test := range []struct {
		name   string
		budget int64
		count  int
		size   int
		waits  bool
	}{
		// The queue used to hold MaxPending frames, whatever their size.
		{name: "more frames than the pending limit", count: 3 * manager.DefaultOptions().MaxPending, size: 64},
		// Past the byte budget the reader stops, and the editor waits.
		{name: "more bytes than the queue budget", budget: smallQueue, count: 64, size: 512, waits: true},
		// A frame always fits an empty queue, or the reader would wait for
		// space that never comes.
		{name: "a frame larger than the queue budget", budget: queuedFrameOverhead / 2, count: 8, size: 64, waits: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := qt.New(t)
				f := proxyWith(t, func(o *manager.Options) {
					if test.budget != 0 {
						o.MaxQueuedBytes = test.budget
					}
				})
				s := f.session
				// Nothing leaves the queue while the test holds the semantic lane.
				c.Assert(s.lock(t.Context()), qt.IsNil)
				burst := startBurst(f.editor, sourceEdits(t, s, test.count, test.size))
				synctest.Wait()
				c.Assert(f.failures, qt.HasLen, 0)
				queued, queuedBytes := queueState(s)
				c.Assert(queued == 1 || queuedBytes <= s.registry.limits.MaxQueuedBytes, qt.IsTrue, qt.Commentf("%d frames, %d bytes", queued, queuedBytes))
				if test.waits {
					// Dispatch holds the first frame while it waits for the lane,
					// and the reader holds the frame that does not fit. The editor
					// is blocked on the next one.
					c.Assert(int(burst.written.Load()), qt.Equals, queued+2)
					c.Assert(burst.done, qt.HasLen, 0)
				} else {
					c.Assert(burst.done, qt.HasLen, 1)
					c.Assert(queued, qt.Equals, test.count-1)
				}
				s.unlock()
				expectForwarded(t, f, 1, test.count, nil)
				c.Assert(<-burst.done, qt.IsNil)
				queued, queuedBytes = queueState(s)
				c.Assert(queued, qt.Equals, 0)
				c.Assert(queuedBytes, qt.Equals, int64(0))
				send(t, f.editor, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "workspace/symbol", "params": map[string]any{"query": "after"}})
				c.Assert(receive(t, f.backend, f.backendReader).Method, qt.Equals, "workspace/symbol")
				c.Assert(f.failures, qt.HasLen, 0)
			})
		})
	}
}

// A $/cancelRequest that the editor sends after a burst waits behind the
// burst like any frame, but it still cancels its request before the request
// leaves the queue.
func TestEditorCancellationBehindABlockedBurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		f := proxyWith(t, func(o *manager.Options) { o.MaxQueuedBytes = smallQueue })
		s := f.session
		c.Assert(s.lock(t.Context()), qt.IsNil)
		const notifications = 64
		frames := append(sourceEdits(t, s, notifications, 512),
			frame(t, map[string]any{"jsonrpc": "2.0", "id": "late", "method": "workspace/symbol", "params": map[string]any{"query": "late"}}),
			frame(t, map[string]any{"jsonrpc": "2.0", "method": "$/cancelRequest", "params": map[string]any{"id": "late"}}))
		burst := startBurst(f.editor, frames)
		synctest.Wait()
		c.Assert(burst.done, qt.HasLen, 0, qt.Commentf("the editor was not slowed down"))
		s.unlock()
		// Before the last notification completes, let the reader take the
		// request and its cancellation, which have no other frame to wait for.
		expectForwarded(t, f, 1, notifications, func(version int) {
			if version == notifications {
				synctest.Wait()
			}
		})
		c.Assert(<-burst.done, qt.IsNil)
		response := receive(t, f.editor, f.editorReader)
		c.Assert(string(response.ID), qt.Equals, `"late"`)
		c.Assert(string(response.Error), qt.Contains, "-32800")
		// The cancelled request never reached the native session.
		send(t, f.editor, map[string]any{"jsonrpc": "2.0", "id": "probe", "method": "workspace/symbol", "params": map[string]any{"query": "probe"}})
		c.Assert(string(receive(t, f.backend, f.backendReader).ID), qt.Equals, `"probe"`)
		c.Assert(f.failures, qt.HasLen, 0)
	})
}

// A backlog that takes longer than the request timeout to drain is not a
// stuck native session, and every notification in it goes through. A
// request behind it has waited too long for its reply: it gets a timeout
// error, and the session goes on.
func TestEditorBacklogLongerThanTheRequestTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		f := proxy(t)
		s := f.session
		const count = 400
		timeout := s.registry.limits.RequestTimeout
		frames := append(sourceEdits(t, s, count, 64),
			frame(t, map[string]any{"jsonrpc": "2.0", "id": "late", "method": "workspace/symbol", "params": map[string]any{"query": "late"}}))
		burst := startBurst(f.editor, frames)
		synctest.Wait()
		c.Assert(burst.done, qt.HasLen, 1, qt.Commentf("the backlog must fit the queue"))
		started := time.Now()
		// The native session takes twice the request timeout for the backlog.
		expectForwarded(t, f, 1, count, func(int) { time.Sleep(2 * timeout / count) })
		c.Assert(time.Since(started) > timeout, qt.IsTrue)
		c.Assert(<-burst.done, qt.IsNil)
		expectTimeout(t, f, "late")
	})
}

// expectTimeout reads the refusal of request id, then checks that the session
// still forwards the next request.
func expectTimeout(t *testing.T, f *proxyFixture, id string) {
	t.Helper()
	c := qt.New(t)
	refusal := receive(t, f.editor, f.editorReader)
	c.Assert(string(refusal.ID), qt.Equals, `"`+id+`"`)
	var failure struct {
		Data contract.Failure `json:"data"`
	}
	c.Assert(json.Unmarshal(refusal.Error, &failure), qt.IsNil)
	c.Assert(failure.Data.Code, qt.Equals, contract.CodeTimeout)
	c.Assert(failure.Data.Retryable, qt.IsTrue)
	send(t, f.editor, map[string]any{"jsonrpc": "2.0", "id": "probe", "method": "workspace/symbol", "params": map[string]any{"query": "probe"}})
	c.Assert(string(receive(t, f.backend, f.backendReader).ID), qt.Equals, `"probe"`)
	c.Assert(f.failures, qt.HasLen, 0)
}

// The editor's wait starts when the session has read its request, not when
// the request gets a place in the queue.
func TestEditorRequestDeadlineIncludesTheWaitForQueueSpace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		// The queue holds one frame, whatever its size.
		f := proxyWith(t, func(o *manager.Options) { o.MaxQueuedBytes = queuedFrameOverhead / 2 })
		s := f.session
		timeout := s.registry.limits.RequestTimeout
		c.Assert(s.lock(t.Context()), qt.IsNil)
		frames := append(sourceEdits(t, s, 2, 64),
			frame(t, map[string]any{"jsonrpc": "2.0", "id": "late", "method": "workspace/symbol", "params": map[string]any{"query": "late"}}))
		burst := startBurst(f.editor, frames)
		synctest.Wait()
		// Dispatch holds the first edit, the queue the second, and the reader
		// the request.
		c.Assert(burst.done, qt.HasLen, 1)
		queued, _ := queueState(s)
		c.Assert(queued, qt.Equals, 1)
		// Neither wait reaches the timeout, but together they exceed it. The
		// request enters the queue between them.
		time.Sleep(timeout * 6 / 10)
		s.unlock()
		expectForwarded(t, f, 1, 2, func(version int) {
			if version == 2 {
				time.Sleep(timeout * 6 / 10)
			}
		})
		c.Assert(<-burst.done, qt.IsNil)
		expectTimeout(t, f, "late")
	})
}

// A write to the native session, such as the editor's answer to a callback,
// can hold the gate past a request's deadline. The native session has seen
// nothing of the request, so only the request fails.
func TestEditorRequestExpiresAtTheNativeWriteGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		f := proxy(t)
		s := f.session
		s.upWrite <- struct{}{}
		send(t, f.editor, map[string]any{"jsonrpc": "2.0", "id": "late", "method": "workspace/symbol", "params": map[string]any{"query": "late"}})
		synctest.Wait()
		time.Sleep(s.registry.limits.RequestTimeout)
		synctest.Wait()
		c.Assert(f.failures, qt.HasLen, 0)
		<-s.upWrite
		expectTimeout(t, f, "late")
	})
}

// callbackEditor writes frames in one ordered stream, as an editor does. It
// answers each request from the session at once, but the answer joins the
// end of that stream, behind the frames that the editor has not written yet.
func callbackEditor(conn net.Conn, reader *bufio.Reader, frames [][]byte) (stop func() error) {
	out := make(chan []byte, 2*len(frames))
	for _, raw := range frames {
		out <- raw
	}
	done := make(chan struct{})
	go func() {
		for {
			select {
			case raw := <-out:
				if _, err := conn.Write(raw); err != nil {
					return
				}
			case <-done:
				return
			}
		}
	}()
	go func() {
		for {
			raw, err := lspwire.Read(reader)
			if err != nil {
				return
			}
			message, err := parse(raw)
			if err != nil || message.Method == "" || len(message.ID) == 0 {
				continue
			}
			answer, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": message.ID, "result": nil})
			if err != nil {
				return
			}
			select {
			case out <- append(fmt.Appendf(nil, "Content-Length: %d\r\n\r\n", len(answer)), answer...):
			case <-done:
				return
			}
		}
	}()
	return func() error {
		close(done)
		return conn.Close()
	}
}

type nativeResult struct {
	forwarded int
	err       error
}

// callbackNative acts like gopls with verboseWorkDoneProgress: inside every
// notification it asks the editor for a progress token, and it handles the
// next message, the fence included, only after the editor's answer. When its
// connection closes, it reports how many notifications arrived in version
// order.
func callbackNative(conn net.Conn, reader *bufio.Reader) <-chan nativeResult {
	result := make(chan nativeResult, 1)
	go func() {
		var (
			forwarded int
			awaiting  bool
			fence     json.RawMessage
		)
		write := func(value any) error {
			raw, err := json.Marshal(value)
			if err != nil {
				return err
			}
			return lspwire.Write(context.Background(), conn, raw)
		}
		answerFence := func() error {
			id := fence
			fence = nil
			return write(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"currentClientID": ""}})
		}
		for {
			raw, err := lspwire.Read(reader)
			if err != nil {
				result <- nativeResult{forwarded: forwarded}
				return
			}
			message, err := parse(raw)
			if err != nil {
				result <- nativeResult{forwarded: forwarded, err: err}
				return
			}
			switch message.Method {
			case "gopls/sessions":
				fence = message.ID
				if !awaiting {
					err = answerFence()
				}
			case "":
				awaiting = false
				if fence != nil {
					err = answerFence()
				}
			default:
				var params struct {
					TextDocument struct {
						Version int `json:"version"`
					} `json:"textDocument"`
				}
				if err = json.Unmarshal(message.Params, &params); err == nil && params.TextDocument.Version != forwarded+1 {
					err = fmt.Errorf("notification %d has version %d", forwarded+1, params.TextDocument.Version)
				}
				if err == nil {
					forwarded++
					awaiting = true
					err = write(map[string]any{"jsonrpc": "2.0", "id": fmt.Sprintf("progress-%d", forwarded), "method": "window/workDoneProgress/create", "params": map[string]any{"token": forwarded}})
				}
			}
			if err != nil {
				result <- nativeResult{forwarded: forwarded, err: err}
				return
			}
		}
	}()
	return result
}

// gopls can ask the editor something before it finishes a notification: with
// verboseWorkDoneProgress it asks for a progress token inside every didOpen
// and didChange. The editor's answer arrives behind the frames it sent
// earlier, so the reader must reach it. While the burst fits the queue
// budget, it does; that is why the budget counts bytes and not frames. A
// burst beyond the budget stops the reader in front of the answer, and only
// an unbounded queue could avoid that. The session then ends at the stalled
// frame's deadline instead of hanging.
func TestEditorCallbackInsideANotification(t *testing.T) {
	pending := manager.DefaultOptions().MaxPending
	for _, test := range []struct {
		name      string
		budget    int64
		count     int
		forwarded int
	}{
		{name: "burst within the queue budget", count: 3 * pending, forwarded: 3 * pending},
		{name: "burst beyond the queue budget", budget: smallQueue, count: 64, forwarded: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := qt.New(t)
				f := proxyWith(t, func(o *manager.Options) {
					if test.budget != 0 {
						o.MaxQueuedBytes = test.budget
					}
				})
				native := callbackNative(f.backend, f.backendReader)
				stop := callbackEditor(f.editor, f.editorReader, sourceEdits(t, f.session, test.count, 512))
				started := time.Now()
				synctest.Wait()
				if test.forwarded == test.count {
					c.Assert(f.failures, qt.HasLen, 0)
				} else {
					var expired bool
					for _, err := range stopped(t, f) {
						if errors.Is(err, context.DeadlineExceeded) {
							expired = true
							continue
						}
						c.Assert(interrupted(err), qt.IsTrue, qt.Commentf("%v", err))
					}
					c.Assert(expired, qt.IsTrue)
					c.Assert(time.Since(started) <= f.session.registry.limits.RequestTimeout, qt.IsTrue)
				}
				c.Assert(stop(), qt.IsNil)
				c.Assert(f.backend.Close(), qt.IsNil)
				result := <-native
				c.Assert(result.err, qt.IsNil)
				c.Assert(result.forwarded, qt.Equals, test.forwarded)
			})
		})
	}
}

// blockedBurst holds the semantic lane and sends more notifications than the
// queue admits. It returns once the reader waits for queue space.
func blockedBurst(t *testing.T) (*proxyFixture, *editorBurst) {
	t.Helper()
	c := qt.New(t)
	f := proxyWith(t, func(o *manager.Options) { o.MaxQueuedBytes = smallQueue })
	c.Assert(f.session.lock(t.Context()), qt.IsNil)
	burst := startBurst(f.editor, sourceEdits(t, f.session, 64, 512))
	synctest.Wait()
	c.Assert(burst.done, qt.HasLen, 0, qt.Commentf("the editor was not slowed down"))
	c.Assert(f.failures, qt.HasLen, 0)
	return f, burst
}

// stopped collects the results of the two loops that the reader and dispatch
// run. readUp belongs to the native transport, which Registry.Open closes
// when the session ends; the fixture closes it at cleanup.
func stopped(t *testing.T, f *proxyFixture) []error {
	t.Helper()
	return []error{<-f.failures, <-f.failures}
}

func interrupted(err error) bool {
	if errors.Is(err, context.Canceled) {
		return true
	}
	typed, ok := errors.AsType[*contract.Error](err)
	return ok && typed.Data().Code == contract.CodeStaleGeneration
}

// The reader waits for queue space without holding anything that the rest
// of the session needs. Every way a session ends also ends that wait.
func TestEditorReaderWaitingForQueueSpaceEndsWithTheSession(t *testing.T) {
	t.Run("session closed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := qt.New(t)
			f, _ := blockedBurst(t)
			f.session.cancel()
			for _, err := range stopped(t, f) {
				c.Assert(interrupted(err), qt.IsTrue, qt.Commentf("%v", err))
			}
		})
	})
	t.Run("editor disconnected", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := qt.New(t)
			f, burst := blockedBurst(t)
			c.Assert(f.editor.Close(), qt.IsNil)
			c.Assert(<-burst.done, qt.ErrorIs, io.ErrClosedPipe)
			sent := int(burst.written.Load())
			// The reader sees the close when it reads again, after dispatch
			// makes room for the frame it holds. The native side answers
			// every fence until the session closes its transport.
			forwarded := make(chan int, 1)
			go func() {
				count := 0
				defer func() { forwarded <- count }()
				for {
					raw, err := lspwire.Read(f.backendReader)
					if err != nil {
						return
					}
					message, err := parse(raw)
					if err != nil {
						return
					}
					if message.Method != "gopls/sessions" {
						count++
						continue
					}
					reply, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": message.ID, "result": map[string]any{"currentClientID": ""}})
					if err != nil || lspwire.Write(context.Background(), f.backend, reply) != nil {
						return
					}
				}
			}()
			f.session.unlock()
			var ended bool
			for _, err := range stopped(t, f) {
				if errors.Is(err, io.EOF) {
					ended = true
					continue
				}
				c.Assert(interrupted(err), qt.IsTrue, qt.Commentf("%v", err))
			}
			c.Assert(ended, qt.IsTrue, qt.Commentf("the reader did not end at the editor's EOF"))
			c.Assert(f.backend.Close(), qt.IsNil)
			count := <-forwarded
			c.Assert(count > 0 && count <= sent, qt.IsTrue, qt.Commentf("%d of %d frames forwarded", count, sent))
		})
	})
	t.Run("native session stops answering", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := qt.New(t)
			f, _ := blockedBurst(t)
			go func() {
				for {
					if _, err := lspwire.Read(f.backendReader); err != nil {
						return
					}
				}
			}()
			started := time.Now()
			f.session.unlock()
			// The first frame waits for its fence until its request deadline.
			// The reader cannot keep the session alive beyond it.
			var expired bool
			for _, err := range stopped(t, f) {
				if errors.Is(err, context.DeadlineExceeded) {
					expired = true
					continue
				}
				c.Assert(interrupted(err), qt.IsTrue, qt.Commentf("%v", err))
			}
			c.Assert(expired, qt.IsTrue)
			c.Assert(time.Since(started) <= f.session.registry.limits.RequestTimeout, qt.IsTrue)
		})
	})
}

// The pending limit refuses a request with a reply that the editor can retry.
// The session goes on with the requests it admitted and with later frames.
func TestEditorRequestOverThePendingLimitGetsAnErrorReply(t *testing.T) {
	c := qt.New(t)
	f := proxyWith(t, func(o *manager.Options) { o.MaxPending = 2 })
	request := func(id int) map[string]any {
		return map[string]any{"jsonrpc": "2.0", "id": id, "method": "workspace/symbol", "params": map[string]any{"query": "pending"}}
	}
	for _, id := range []int{1, 2} {
		send(t, f.editor, request(id))
		c.Assert(string(receive(t, f.backend, f.backendReader).ID), qt.Equals, fmt.Sprint(id))
	}
	send(t, f.editor, request(3))
	refusal := receive(t, f.editor, f.editorReader)
	c.Assert(string(refusal.ID), qt.Equals, "3")
	var failure struct {
		Code int              `json:"code"`
		Data contract.Failure `json:"data"`
	}
	c.Assert(json.Unmarshal(refusal.Error, &failure), qt.IsNil)
	c.Assert(failure.Code, qt.Equals, -32803)
	c.Assert(failure.Data.Code, qt.Equals, contract.CodeOverloaded)
	c.Assert(failure.Data.Retryable, qt.IsTrue)
	// A notification after the refusal keeps its place.
	uri := watch.PathURI(filepath.Join(f.session.spec.Root, "source.go"))
	send(t, f.editor, map[string]any{"jsonrpc": "2.0", "method": "textDocument/didOpen", "params": map[string]any{"textDocument": map[string]any{"uri": uri, "version": 1, "text": "package fixture\n"}}})
	c.Assert(receive(t, f.backend, f.backendReader).Method, qt.Equals, "textDocument/didOpen")
	answerFence(t, f, receive(t, f.backend, f.backendReader))
	// A reply frees a slot for the next request.
	send(t, f.backend, map[string]any{"jsonrpc": "2.0", "id": 1, "result": nil})
	c.Assert(string(receive(t, f.editor, f.editorReader).ID), qt.Equals, "1")
	send(t, f.editor, request(3))
	c.Assert(string(receive(t, f.backend, f.backendReader).ID), qt.Equals, "3")
	c.Assert(f.failures, qt.HasLen, 0)
}

// A second request with an active ID breaks the protocol, and no retry can
// help. It ends the session as an invalid request, not as an overload.
func TestEditorDuplicateActiveRequestIDEndsTheSession(t *testing.T) {
	c := qt.New(t)
	f := proxy(t)
	request := map[string]any{"jsonrpc": "2.0", "id": 7, "method": "workspace/symbol", "params": map[string]any{"query": "twice"}}
	send(t, f.editor, request)
	receive(t, f.backend, f.backendReader)
	send(t, f.editor, request)
	select {
	case err := <-f.failures:
		typed, ok := errors.AsType[*contract.Error](err)
		c.Assert(ok, qt.IsTrue, qt.Commentf("%v", err))
		c.Assert(typed.Data().Code, qt.Equals, contract.CodeInvalidConfiguration)
	case <-time.After(2 * time.Second):
		t.Fatal("a duplicate request ID was accepted")
	}
}
