//go:build goplsd_backend_qualification

package mcp

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/tools/gopls/internal/cache"
)

type goplsdAuthenticatedTransport struct{ token string }

func (t goplsdAuthenticatedTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.Header.Set("Authorization", "Bearer "+t.token)
	return http.DefaultTransport.RoundTrip(request)
}

func TestGoplsdPrivateHeaderDeadlineKeepsAuthenticatedSSE(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	session := cache.NewSession(ctx, cache.New(nil))
	t.Cleanup(func() { session.Shutdown(context.Background()) })
	sessions := &goplsdLifetimeSessions{session: session}
	address, token := goplsdPrivateServer(t, sessions)
	client := sdk.NewClient(&sdk.Implementation{Name: "bounded-private-fixture", Version: "1"}, nil)
	connection, err := client.Connect(ctx, &sdk.SSEClientTransport{Endpoint: "http://" + address + "/sessions/" + session.ID(), HTTPClient: &http.Client{Transport: goplsdAuthenticatedTransport{token}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := connection.Close(); err != nil {
			t.Error(err)
		}
	})
	stalled, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stalled.Close() })
	if _, err := io.WriteString(stalled, "GET / HTTP/1.1\r\nHost: localhost\r\n"); err != nil {
		t.Fatal(err)
	}
	if err := stalled.SetReadDeadline(time.Now().Add(7 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var one [1]byte
	if _, err := stalled.Read(one[:]); err == nil {
		t.Fatal("incomplete headers unexpectedly produced data")
	} else if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatal("server retained unauthenticated incomplete headers past deadline")
	}
	// The authenticated SSE predates the stalled header and remains usable
	// after the private header deadline, without a response-lifetime deadline.
	if _, err := connection.ListTools(ctx, &sdk.ListToolsParams{}); err != nil {
		t.Fatal("header deadline terminated authenticated SSE", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("X-Oversized", strings.Repeat("x", 32<<10))
	response, err := (&http.Client{Timeout: time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatal("oversized unauthenticated headers not refused", response.StatusCode)
	}
}

func TestGoplsdPrivatePendingConnectionBudget(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	limited := &privateListener{Listener: listener, pending: make(chan struct{}, 1)}
	first, err := net.DialTimeout("tcp", listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = first.Close() })
	accepted, err := limited.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = accepted.Close() })
	next := make(chan net.Conn, 1)
	acceptErr := make(chan error, 1)
	go func() {
		conn, err := limited.Accept()
		if err != nil {
			acceptErr <- err
		} else {
			next <- conn
		}
	}()
	overflow, err := net.DialTimeout("tcp", listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = overflow.Close() })
	if err := overflow.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var one [1]byte
	if _, err := overflow.Read(one[:]); err == nil {
		t.Fatal("overflow connection accepted")
	} else if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatal("overflow connection retained")
	}
	accepted.(*privateConnection).authenticated()
	third, err := net.DialTimeout("tcp", listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = third.Close() })
	select {
	case conn := <-next:
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
	case err := <-acceptErr:
		t.Fatal(err)
	case <-time.After(time.Second):
		t.Fatal("authentication did not release pending budget")
	}
}
