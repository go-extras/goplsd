package service

import (
	"bufio"
	"context"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"
	"weak"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/keeper"
)

// ownFixtureCleanup keeps emergency cleanup registered while allowing an
// explicitly closed client and its protocol buffers to become unreachable.
func ownFixtureCleanup(t *testing.T, cleanup func()) func() {
	t.Helper()
	// OnceFunc clears its captured cleanup after invocation. An outer closure
	// calling Once.Do would keep the closed client alive until test teardown.
	closeClient := sync.OnceFunc(cleanup)
	t.Cleanup(closeClient)
	return closeClient
}

func closedFixtureKeeper(t *testing.T, root string) weak.Pointer[keeper.Client] {
	t.Helper()
	c := qt.New(t)
	left, right := net.Pipe()
	defer func() { c.Check(right.Close(), qt.IsNil) }()
	client, err := keeper.New(&bufferedConnection{Conn: left, reader: bufio.NewReaderSize(left, bridge.MaxFrame+1)}, keeper.Options{Identity: contract.Identity{ContextID: "retention-fixture", BackendEpoch: 1}, Root: root})
	c.Assert(err, qt.IsNil)
	ref := weak.Make(client)
	abort := ownFixtureCleanup(t, client.Abort)
	abort()
	abort()
	<-client.Done()
	return ref
}

func closedFixtureMCP(t *testing.T) weak.Pointer[mcp.ClientSession] {
	t.Helper()
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	left, right := net.Pipe()
	defer func() { c.Check(left.Close(), qt.IsNil); c.Check(right.Close(), qt.IsNil) }()
	server := mcp.NewServer(&mcp.Implementation{Name: "retention-server", Version: "1"}, nil)
	serverSession, err := server.Connect(ctx, &mcp.IOTransport{Reader: right, Writer: right}, nil)
	c.Assert(err, qt.IsNil)
	client := mcp.NewClient(&mcp.Implementation{Name: "retention-client", Version: "1"}, nil)
	session, err := client.Connect(ctx, bridge.NewTransport(left, bufio.NewReaderSize(left, bridge.MaxFrame+1)), &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	c.Assert(err, qt.IsNil)
	ref := weak.Make(session)
	closeClient := ownFixtureCleanup(t, func() { c.Check(session.Close(), qt.IsNil) })
	closeClient()
	closeClient()
	c.Assert(serverSession.Wait(), qt.IsNil)
	return ref
}

func reachableClients[T any](references []weak.Pointer[T]) int {
	count := 0
	for _, reference := range references {
		if reference.Value() != nil {
			count++
		}
	}
	return count
}

func TestFixtureCleanupReleasesClosedClientsBeforeTestEnds(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	var keepers []weak.Pointer[keeper.Client]
	var agents []weak.Pointer[mcp.ClientSession]
	// Exercise the real clients and the same 1 MiB acknowledgement readers as
	// native helpers, with a bounded sample of the soak's reconnect pattern.
	for range 4 {
		for range 2 {
			keepers = append(keepers, closedFixtureKeeper(t, root))
		}
		for range 5 {
			agents = append(agents, closedFixtureMCP(t))
		}
	}
	// All protocol workers have joined. The parent test and its registered
	// emergency callbacks are still live, so retained client ownership fails
	// this reachability check independently of any platform RSS ceiling.
	runtime.GC()
	c.Check(reachableClients(keepers), qt.Equals, 0)
	c.Check(reachableClients(agents), qt.Equals, 0)
}

func TestFixtureCleanupRetainsEmergencyAbort(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	var reference weak.Pointer[keeper.Client]
	var stopped <-chan struct{}
	left, right := net.Pipe()
	t.Cleanup(func() { c.Check(left.Close(), qt.IsNil); c.Check(right.Close(), qt.IsNil) })
	t.Run("unclosed client", func(t *testing.T) {
		c := qt.New(t)
		client, err := keeper.New(&bufferedConnection{Conn: left, reader: bufio.NewReaderSize(left, bridge.MaxFrame+1)}, keeper.Options{Identity: contract.Identity{ContextID: "emergency-fixture", BackendEpoch: 1}, Root: root})
		c.Assert(err, qt.IsNil)
		reference = weak.Make(client)
		stopped = client.Done()
		ownFixtureCleanup(t, client.Abort)
	})
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("emergency cleanup did not stop the unclosed client")
	}
	runtime.GC()
	c.Assert(reachableClients([]weak.Pointer[keeper.Client]{reference}), qt.Equals, 0)
}
