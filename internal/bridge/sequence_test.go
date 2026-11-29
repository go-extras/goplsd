package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestWireMinimumSequenceIsValidatedBeforeRounding(t *testing.T) {
	t.Parallel()
	for _, method := range []string{"tools/list", "tools/call"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			for _, test := range []struct {
				name  string
				raw   string
				valid bool
			}{
				{"integer", "4", true},
				{"safe maximum", "9007199254740991", true},
				{"fraction rounding down", "4.0000000000000001", false},
				{"fraction rounding up", "3.9999999999999999", false},
				{"fraction underflow", "1e-400", false},
				{"unsafe integer", "9007199254740992", false},
				{"null", "null", false},
				{"string", `"4"`, false},
			} {
				t.Run(test.name, func(t *testing.T) {
					t.Parallel()
					c := qt.New(t)
					router := &testRouter{}
					session, _ := connectTest(t, router, Selection{Root: "/selected"}, nil)
					// RawMessage preserves the original numeric token through the
					// client SDK and wire, including fractions that float64 rounds.
					meta := mcp.Meta{MinimumSequenceKey: json.RawMessage(test.raw)}
					var err error
					if method == "tools/list" {
						_, err = session.ListTools(t.Context(), &mcp.ListToolsParams{Meta: meta})
					} else {
						_, err = session.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_native", Meta: meta})
					}
					if test.valid {
						c.Assert(err, qt.IsNil)
					} else {
						failure, ok := errors.AsType[*jsonrpc.Error](err)
						c.Assert(ok, qt.IsTrue)
						c.Assert(failure.Code, qt.Equals, int64(-32602))
						c.Assert(router.calls.Load(), qt.Equals, int32(0))
					}
				})
			}
		})
	}
}

func TestWireMinimumSequenceMatchesSDKDuplicateMetadata(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, second string
		valid        bool
	}{
		{"empty object merges", `{}`, false},
		{"unrelated key merges", `{"other":true}`, false},
		{"null resets", `null`, true},
		{"explicit value replaces", `{"go-extras.github.io/goplsd/minSequence":4}`, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			left, right := net.Pipe()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			router := &testRouter{}
			done := make(chan error, 1)
			go func() { done <- Run(ctx, NewTransport(left, nil), router, Selection{Root: "/selected"}, nil) }()
			t.Cleanup(func() {
				cancel()
				c.Check(right.Close(), qt.IsNil)
				c.Check(left.Close(), qt.IsNil)
				c.Check(routingValue(t, done), qt.IsNil)
			})
			peer := NewTransport(right, nil)
			initialize, err := jsonrpc.DecodeMessage([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","clientInfo":{"name":"raw-sequence-test","version":"1"},"capabilities":{}}}`))
			c.Assert(err, qt.IsNil)
			c.Assert(peer.Write(ctx, initialize), qt.IsNil)
			_, err = peer.Read(ctx)
			c.Assert(err, qt.IsNil)
			request, err := jsonrpc.DecodeMessage([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"go_native","_meta":{"go-extras.github.io/goplsd/minSequence":4.0000000000000001},"_meta":` + test.second + `}}`))
			c.Assert(err, qt.IsNil)
			c.Assert(peer.Write(ctx, request), qt.IsNil)
			message, err := peer.Read(ctx)
			c.Assert(err, qt.IsNil)
			response, ok := message.(*jsonrpc.Response)
			c.Assert(ok, qt.IsTrue)
			if test.valid {
				c.Assert(response.Error, qt.IsNil)
				c.Assert(router.calls.Load(), qt.Equals, int32(1))
			} else {
				failure, ok := errors.AsType[*jsonrpc.Error](response.Error)
				c.Assert(ok, qt.IsTrue)
				c.Assert(failure.Code, qt.Equals, int64(-32602))
				c.Assert(router.calls.Load(), qt.Equals, int32(0))
			}
		})
	}
}
