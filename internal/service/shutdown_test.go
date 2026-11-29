package service

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/bridge"
)

type controlledListener struct {
	connections chan net.Conn
	done        chan struct{}
	once        sync.Once
}

func (l *controlledListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.connections:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *controlledListener) Close() error { l.once.Do(func() { close(l.done) }); return nil }
func (*controlledListener) Addr() net.Addr { return nil }

func TestAuthenticatedShutdownAcknowledgesAndJoins(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	s, _ := testService(t)
	listener := &controlledListener{connections: make(chan net.Conn, 1), done: make(chan struct{})}
	server, client := net.Pipe()
	listener.connections <- server
	t.Cleanup(func() { c.Check(client.Close(), qt.IsNil) })
	done := make(chan error, 1)
	go func() { done <- s.serveConnections(t.Context(), listener) }()
	c.Assert(client.SetDeadline(time.Now().Add(3*time.Second)), qt.IsNil)
	_, err := io.WriteString(client, "{\"version\":1,\"operation\":\"shutdown\"}\n")
	c.Assert(err, qt.IsNil)
	line, err := bufio.NewReader(client).ReadBytes('\n')
	c.Assert(err, qt.IsNil)
	var response Response
	c.Assert(json.Unmarshal(line, &response), qt.IsNil)
	c.Assert(response.Error, qt.IsNil)
	c.Assert(response.Version, qt.Equals, 1)
	select {
	case err := <-done:
		c.Assert(err, qt.IsNil)
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown did not join service workers")
	}
	c.Assert(s.connections, qt.HasLen, 0)
	_, err = s.Attach(t.Context(), bridge.Selection{}, "late")
	c.Assert(err, qt.IsNotNil)
}

func TestShutdownAdmissionTimeoutPreservesRunningService(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	s, _ := testService(t)
	finish, err := s.admitOperation(t.Context())
	c.Assert(err, qt.IsNil)
	defer finish()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	response := s.Control(ctx, Request{Version: 1, Operation: "shutdown"})
	c.Assert(response.Error, qt.IsNotNil)
	c.Assert(s.shutdownStarted, qt.IsFalse)
	resume, err := s.admitOperation(t.Context())
	c.Assert(err, qt.IsNil)
	resume()
}
