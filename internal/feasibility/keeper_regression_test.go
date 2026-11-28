package feasibility

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"sync"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
)

func TestKeeperBufferedReplyAfterCancellation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		reply map[string]any
	}{
		{name: "result", reply: map[string]any{"result": map[string]any{"ok": true}}},
		{name: "RPC error", reply: map[string]any{"error": keeperRPCError{Code: -32603, Message: "late error"}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			// Both select arms are ready. Repeating this controlled interleaving
			// exercises either selection; neither may accept the expired reply.
			for range 32 {
				var result json.RawMessage
				err := keeperCallWithBufferedCancelledReply(t, test.reply, &result)
				c.Assert(err, qt.ErrorIs, context.Canceled)
				c.Assert(result, qt.HasLen, 0)
			}
		})
	}
}

func keeperCallWithBufferedCancelledReply(t *testing.T, response map[string]any, result any) error {
	t.Helper()
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	callCtx, cancelCall := context.WithCancel(ctx)
	continueCall := make(chan struct{})
	releaseCall := sync.OnceFunc(func() { close(continueCall) })
	client, peer := net.Pipe()
	k := newKeeper(client, t.TempDir(), nil, func(label string, _ any) {
		if label == "lsp.send" {
			<-continueCall
		}
	})
	var callDone chan struct{}
	defer func() {
		cancelCall()
		releaseCall()
		c.Check(closeKeeperConnection(peer), qt.IsNil)
		c.Check(k.stopTransport(), qt.IsNil)
		if callDone != nil {
			select {
			case <-callDone:
			case <-time.After(keeperJoinTimeout):
				c.Error("cancelled keeper call did not terminate")
			}
		}
	}()
	c.Assert(peer.SetDeadline(time.Now().Add(5*time.Second)), qt.IsNil)
	callResult := make(chan error, 1)
	callDone = make(chan struct{})
	go func() {
		defer close(callDone)
		callResult <- k.call(callCtx, "fixture/query", nil, result)
	}()
	reader := bufio.NewReaderSize(peer, keeperMaxHeader)
	body, err := readKeeperFrame(reader)
	c.Assert(err, qt.IsNil)
	var request keeperMessage
	c.Assert(json.Unmarshal(body, &request), qt.IsNil)
	message := map[string]any{"jsonrpc": "2.0", "id": request.ID}
	maps.Copy(message, response)
	c.Assert(writeKeeperTestFrame(peer, message), qt.IsNil)
	k.mu.Lock()
	reply := k.pending[string(request.ID)]
	k.mu.Unlock()
	// The caller is held in its send trace. Read and replace the buffered
	// response to prove readLoop delivered it before cancellation and selection.
	select {
	case buffered := <-reply:
		reply <- buffered
	case <-ctx.Done():
		c.Fatal("reply was not buffered", ctx.Err())
	}
	cancelCall()
	releaseCall()
	select {
	case err := <-callResult:
		return err
	case <-ctx.Done():
		c.Fatal("cancelled keeper call did not finish", ctx.Err())
		return nil
	}
}

func TestKeeperCloseReportsPriorReaderFailure(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, peer := net.Pipe()
	k := newKeeper(client, t.TempDir(), nil, nil)
	t.Cleanup(func() {
		c.Check(closeKeeperConnection(peer), qt.IsNil)
		c.Check(k.stopTransport(), qt.IsNil)
	})
	c.Assert(peer.SetWriteDeadline(time.Now().Add(5*time.Second)), qt.IsNil)
	_, err := io.WriteString(peer, "Content-Length: 3\r\n\r\n{}")
	c.Assert(err, qt.IsNil)
	c.Assert(closeKeeperConnection(peer), qt.IsNil)
	select {
	case <-k.done:
	case <-ctx.Done():
		c.Fatal("reader did not report truncated frame", ctx.Err())
	}
	err = k.close(ctx)
	c.Assert(err, qt.ErrorIs, io.ErrUnexpectedEOF)
	c.Assert(k.close(ctx), qt.Equals, err)
}

func TestKeeperClosePreservesPriorSuccess(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, peer := net.Pipe()
	k := newKeeper(client, t.TempDir(), nil, nil)
	t.Cleanup(func() {
		c.Check(closeKeeperConnection(peer), qt.IsNil)
		c.Check(k.stopTransport(), qt.IsNil)
	})
	serverResult := make(chan error, 1)
	go func() {
		serverResult <- keeperSuccessfulShutdownPeer(peer)
	}()
	c.Assert(k.close(ctx), qt.IsNil)
	c.Assert(keeperDone(k.done), qt.IsTrue)
	c.Assert(k.close(ctx), qt.IsNil)
	select {
	case err := <-serverResult:
		c.Assert(err, qt.IsNil)
	case <-ctx.Done():
		c.Fatal("shutdown peer did not finish", ctx.Err())
	}
}

func keeperSuccessfulShutdownPeer(conn net.Conn) error {
	reader := bufio.NewReaderSize(conn, keeperMaxHeader)
	body, err := readKeeperFrame(reader)
	if err != nil {
		return err
	}
	var request keeperMessage
	if err := json.Unmarshal(body, &request); err != nil {
		return err
	}
	if request.Method != "shutdown" {
		return fmt.Errorf("unexpected shutdown method %q", request.Method)
	}
	if err := writeKeeperTestFrame(conn, map[string]any{
		"jsonrpc": "2.0", "id": request.ID, "result": nil,
	}); err != nil {
		return err
	}
	body, err = readKeeperFrame(reader)
	if err != nil {
		return err
	}
	var notification keeperMessage
	if err := json.Unmarshal(body, &notification); err != nil {
		return err
	}
	if notification.Method != "exit" || len(notification.ID) != 0 {
		return errors.New("successful shutdown did not send an exit notification")
	}
	return nil
}
