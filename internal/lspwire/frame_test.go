package lspwire

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
)

func TestReadRejectsMalformedOrOversizedFrame(t *testing.T) {
	for _, test := range []struct{ name, input string }{
		{"no length", "\r\n{}"},
		{"duplicate length", "Content-Length: 2\r\nContent-Length: 2\r\n\r\n{}"},
		{"oversized body", fmt.Sprintf("Content-Length: %d\r\n\r\n", MaxFrame+1)},
		{"negative length", "Content-Length: -1\r\n\r\n"},
		{"bare newline", "Content-Length: 2\n\n{}"},
		{"truncated body", "Content-Length: 3\r\n\r\n{}"},
		{"oversized header", "Other: " + strings.Repeat("a", MaxHeader) + "\r\n\r\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := Read(bufio.NewReaderSize(strings.NewReader(test.input), MaxHeader))
			qt.New(t).Assert(err, qt.IsNotNil)
		})
	}
}
func TestFrameRoundTripPreservesBytes(t *testing.T) {
	c := qt.New(t)
	left, right := net.Pipe()
	t.Cleanup(func() { c.Check(left.Close(), qt.IsNil); c.Check(right.Close(), qt.IsNil) })
	input := []byte(`{ "jsonrpc": "2.0", "id": "α", "result": { "text": "a\\b" } }`)
	done := make(chan error, 1)
	go func() { done <- Write(t.Context(), left, input) }()
	output, err := Read(bufio.NewReader(right))
	c.Assert(err, qt.IsNil)
	c.Assert(output, qt.DeepEquals, input)
	c.Assert(<-done, qt.IsNil)
}
func TestSlowReaderWriteExpires(t *testing.T) {
	c := qt.New(t)
	left, right := net.Pipe()
	t.Cleanup(func() { c.Check(left.Close(), qt.IsNil); c.Check(right.Close(), qt.IsNil) })
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	c.Assert(Write(ctx, left, []byte(`{"jsonrpc":"2.0","method":"notification"}`)), qt.IsNotNil)
}
