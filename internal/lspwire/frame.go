// Package lspwire implements bounded LSP framing without changing JSON payloads.
package lspwire

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

const MaxFrame = 4 << 20
const MaxHeader = 8 << 10

// Read bounds headers and the declared body before allocating. Each connection
// has one reader; callers preserve it across protocol handoffs.
func Read(reader *bufio.Reader) ([]byte, error) {
	length, total := -1, 0
	for {
		line, err := reader.ReadSlice('\n')
		total += len(line)
		if total > MaxHeader || errors.Is(err, bufio.ErrBufferFull) {
			return nil, errors.New("LSP header exceeds limit")
		}
		if err != nil {
			return nil, err
		}
		if !bytes.HasSuffix(line, []byte("\r\n")) {
			return nil, errors.New("LSP header requires CRLF")
		}
		if len(line) == 2 {
			break
		}
		name, value, ok := strings.Cut(strings.TrimSuffix(string(line), "\r\n"), ":")
		if !ok {
			return nil, errors.New("malformed LSP header")
		}
		if strings.EqualFold(name, "Content-Length") {
			if length >= 0 {
				return nil, errors.New("duplicate LSP Content-Length")
			}
			length, err = strconv.Atoi(strings.TrimSpace(value))
			if err != nil || length < 0 || length > MaxFrame {
				return nil, errors.New("invalid LSP Content-Length")
			}
		}
	}
	if length < 0 {
		return nil, errors.New("missing LSP Content-Length")
	}
	body := make([]byte, length)
	_, err := io.ReadFull(reader, body)
	return body, err
}

// Write requires external serialization and disconnects on a partial frame.
// Blocking consumers have a finite deadline even without a request deadline.
func Write(ctx context.Context, conn net.Conn, body []byte) error {
	if len(body) > MaxFrame {
		return errors.New("LSP body exceeds limit")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline := time.Now().Add(10 * time.Second)
	if requested, ok := ctx.Deadline(); ok && requested.Before(deadline) {
		deadline = requested
	}
	if err := conn.SetWriteDeadline(deadline); err != nil {
		return err
	}
	frame := append(fmt.Appendf(nil, "Content-Length: %d\r\n\r\n", len(body)), body...)
	for len(frame) > 0 {
		n, err := conn.Write(frame)
		if err != nil || n == 0 {
			if err == nil {
				err = io.ErrNoProgress
			}
			return errors.Join(err, conn.Close())
		}
		frame = frame[n:]
	}
	return nil
}
