package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
)

// rawSession drives one MCP session with raw lines, so a test can send
// frames that no SDK client would encode.
type rawSession struct {
	conn   net.Conn
	reader *bufio.Reader
}

func newRawSession(t *testing.T) *rawSession {
	t.Helper()
	c := qt.New(t)
	left, right := net.Pipe()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan error, 1)
	go func() { done <- Run(ctx, NewTransport(left, nil), &testRouter{}, Selection{}, nil) }()
	t.Cleanup(func() {
		cancel()
		c.Check(right.Close(), qt.IsNil)
		c.Check(left.Close(), qt.IsNil)
		c.Check(<-done, qt.IsNil)
	})
	session := &rawSession{conn: right, reader: bufio.NewReader(right)}
	reply := session.exchange(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","clientInfo":{"name":"raw-frame-test","version":"1"},"capabilities":{}}}`+"\n")
	c.Assert(reply["error"], qt.IsNil)
	return session
}

// exchange writes input and returns the next reply.
func (s *rawSession) exchange(t *testing.T, input string) map[string]any {
	t.Helper()
	c := qt.New(t)
	written := make(chan error, 1)
	go func() {
		_, err := io.WriteString(s.conn, input)
		written <- err
	}()
	line, err := s.reader.ReadBytes('\n')
	c.Assert(err, qt.IsNil)
	c.Assert(<-written, qt.IsNil)
	var reply map[string]any
	c.Assert(json.Unmarshal(line, &reply), qt.IsNil)
	return reply
}

func TestUndecodableFramesGetNullIDErrorsAndKeepTheSession(t *testing.T) {
	t.Parallel()
	session := newRawSession(t)
	for _, test := range []struct {
		name, frame string
		code        float64
	}{
		{"truncated object", `{"jsonrpc":"2.0","id":7,"method":`, -32700},
		{"not JSON", `not json`, -32700},
		{"blank line", ``, -32700},
		{"batch", `[{"jsonrpc":"2.0","id":8,"method":"tools/list"}]`, -32600},
		{"wrong version", `{"jsonrpc":"1.0","id":9,"method":"tools/list"}`, -32600},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			reply := session.exchange(t, test.frame+"\n")
			id, present := reply["id"]
			c.Assert(present, qt.IsTrue)
			c.Assert(id, qt.IsNil)
			failure, ok := reply["error"].(map[string]any)
			c.Assert(ok, qt.IsTrue, qt.Commentf("reply: %v", reply))
			c.Assert(failure["code"], qt.Equals, test.code)
			// The session still serves ordinary requests.
			listed := session.exchange(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`+"\n")
			c.Assert(listed["error"], qt.IsNil)
			c.Assert(listed["id"], qt.Equals, float64(2))
		})
	}
}

func TestUndecodableResponsesAreNotAnswered(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	session := newRawSession(t)
	// A null-ID error from a peer must not be answered, or two transports
	// would exchange errors forever. The next reply belongs to the request.
	reply := session.exchange(t, `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"parse error"}}`+"\n"+
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`+"\n")
	c.Assert(reply["error"], qt.IsNil)
	c.Assert(reply["id"], qt.Equals, float64(3))
}

func TestAnAnsweredRequestIDCanBeReusedAtOnce(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	session := newRawSession(t)
	// JSON-RPC lets a client reuse an ID as soon as its response arrives, so
	// the ID must be free before the response reaches the client.
	for range 500 {
		reply := session.exchange(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`+"\n")
		c.Assert(reply["error"], qt.IsNil)
		c.Assert(reply["id"], qt.Equals, float64(2))
	}
}
