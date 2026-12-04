package service

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/editor"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/supervisor"
)

type brokerAckConnection struct {
	net.Conn
	writing chan struct{}
	once    sync.Once
}

func (c *brokerAckConnection) Write(data []byte) (int, error) {
	c.once.Do(func() { close(c.writing) })
	return c.Conn.Write(data)
}

func TestEditorAdmissionRevalidatesPublishedReservation(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"project.update", "project.remove"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			s, factory := testService(t)
			// A stale reservation must return before any pool access. No native
			// backend or OS IPC capability is needed to exercise the race.
			var err error
			s.editors, err = editor.New(&supervisor.Pool{}, s.config.Limits, s.config.Logger)
			c.Assert(err, qt.IsNil)
			root := t.TempDir()
			c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/admission\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
			config := project.Config{Root: root, Discovery: "none"}
			added := s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &config})
			c.Assert(added.Error, qt.IsNil)
			p, ok := added.Result.(project.Project)
			c.Assert(ok, qt.IsTrue)
			server, client := net.Pipe()
			c.Cleanup(func() { c.Check(client.Close(), qt.IsNil) })
			c.Cleanup(func() { c.Check(server.Close(), qt.IsNil) })
			conn := &brokerAckConnection{Conn: server, writing: make(chan struct{})}
			done := make(chan struct{})
			go func() {
				defer close(done)
				s.forwardEditor(ctx, conn, bufio.NewReader(conn), Request{Version: 1, Operation: "lsp", Selection: bridge.Selection{Root: root}})
			}()
			select {
			case <-conn.writing:
			case <-ctx.Done():
				t.Fatal("editor did not reach its broker acknowledgement")
			}
			// Net.Pipe blocks the successful acknowledgement until the client
			// reads it. Mutate after resolution but before registry publication.
			config.Name = "replacement"
			changed := s.Control(ctx, Request{Version: 1, Operation: operation, ID: p.ID, Revision: p.Revision, Config: &config})
			c.Assert(changed.Error, qt.IsNil)
			c.Assert(client.SetReadDeadline(time.Now().Add(3*time.Second)), qt.IsNil)
			line, err := bufio.NewReader(client).ReadBytes('\n')
			c.Assert(err, qt.IsNil)
			var ack Response
			c.Assert(json.Unmarshal(line, &ack), qt.IsNil)
			c.Assert(ack.Error, qt.IsNil)
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("stale editor reservation survived project mutation")
			}
			c.Assert(s.editors.List(), qt.HasLen, 0)
			c.Assert(factory.opens.Load(), qt.Equals, int32(0))
		})
	}
}
