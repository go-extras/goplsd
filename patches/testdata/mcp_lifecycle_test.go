//go:build goplsd_backend_qualification

package mcp

import (
	"context"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/tools/gopls/internal/cache"
	"golang.org/x/tools/gopls/internal/protocol"
)

type goplsdLifetimeSessions struct {
	mu      sync.Mutex
	session *cache.Session
	exit    func(string)
}

func (s *goplsdLifetimeSessions) Session(id string) (*cache.Session, protocol.Server) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.session != nil && s.session.ID() == id {
		return s.session, nil
	}
	return nil, nil
}
func (s *goplsdLifetimeSessions) FirstSession() (*cache.Session, protocol.Server) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.session, nil
}
func (s *goplsdLifetimeSessions) SetSessionExitFunc(exit func(string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.exit = exit
}
func (s *goplsdLifetimeSessions) retire(ctx context.Context) {
	s.mu.Lock()
	session, exit := s.session, s.exit
	s.session = nil
	s.mu.Unlock()
	session.Shutdown(ctx)
	exit(session.ID())
}

func TestGoplsdNativeSSELifetime(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for iteration := range 3 {
		before := goplsdSSEReaders()
		session := cache.NewSession(ctx, cache.New(nil))
		sessions := &goplsdLifetimeSessions{session: session}
		httpServer := httptest.NewServer(HTTPHandler(sessions, true, nil))
		t.Cleanup(func() { httpServer.CloseClientConnections(); httpServer.Close() })
		client := mcp.NewClient(&mcp.Implementation{Name: "goplsd-lifetime-fixture", Version: "1"}, nil)
		connection, err := client.Connect(ctx, &mcp.SSEClientTransport{Endpoint: httpServer.URL + "/sessions/" + session.ID()}, nil)
		if err != nil {
			httpServer.Close()
			t.Fatal(err)
		}
		done := make(chan struct{})
		var waitErr error
		go func() { waitErr = connection.Wait(); close(done) }()
		closeClient := sync.OnceValue(connection.Close)
		t.Cleanup(func() {
			if err := closeClient(); err != nil {
				t.Error(err)
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Error("SSE client did not join")
			}
		})
		sessions.retire(ctx)
		select {
		case <-done:
			t.Fatal("native SSE disposition changed; revisit ledger", waitErr)
		case <-time.After(200 * time.Millisecond):
		}
		afterRetire := goplsdSSEReaders()
		if afterRetire <= before {
			t.Fatal("expected retained native SSE reader not observed", before, afterRetire)
		}
		if err := closeClient(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		httpServer.Close()
		deadline := time.Now().Add(time.Second)
		for goplsdSSEReaders() > before && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		afterClose := goplsdSSEReaders()
		if afterClose > before {
			t.Fatal("explicit client close retained SSE reader", before, afterClose)
		}
		t.Logf("iteration=%d nativeSessionRetiredSSEStillLive=true readersBefore=%d afterRetire=%d afterClientClose=%d", iteration, before, afterRetire, afterClose)
	}
}

func goplsdSSEReaders() int {
	data := make([]byte, 1<<20)
	n := runtime.Stack(data, true)
	return strings.Count(string(data[:n]), "mcp.(*sseServerConn).Read(")
}
