package service

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/editor"
	"github.com/go-extras/goplsd/internal/lspwire"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/supervisor"
	"github.com/go-extras/goplsd/internal/watch"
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
			s.editors, err = editor.New(editor.PoolBackend(&supervisor.Pool{}), s.config.Limits, s.config.Logger)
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

// An editor whose initialize the broker refuses gets the typed failure as the
// response to that request before the stream closes. No case reaches native
// gopls. The last case passes the editor checks and fails backend admission
// because the zero pool has no capacity.
func TestEditorInitializeRefusalIsAnsweredBeforeClose(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	s, factory := testService(t)
	var err error
	s.editors, err = editor.New(editor.PoolBackend(&supervisor.Pool{}), s.config.Limits, s.config.Logger)
	c.Assert(err, qt.IsNil)
	root := t.TempDir()
	c.Assert(os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/refusal\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	added := s.Control(t.Context(), Request{Version: 1, Operation: "project.add", Config: &project.Config{Root: root, Discovery: "none"}})
	c.Assert(added.Error, qt.IsNil)
	other := t.TempDir()
	for _, test := range []struct {
		name    string
		id      string
		params  map[string]any
		code    int
		failure contract.Code
	}{{
		name: "two workspace folders", id: `7`,
		params: map[string]any{"rootUri": watch.PathURI(root), "workspaceFolders": []map[string]string{{"uri": watch.PathURI(root), "name": "first"}, {"uri": watch.PathURI(other), "name": "second"}}},
		code:   -32602, failure: contract.CodeAmbiguousContext,
	}, {
		name: "foreign root", id: `"initialize\u0031"`,
		params: map[string]any{"rootUri": watch.PathURI(other)},
		code:   -32602, failure: contract.CodeConflict,
	}, {
		name: "missing root", id: `8`,
		params: map[string]any{"rootUri": nil},
		code:   -32602, failure: contract.CodeConflict,
	}, {
		name: "malformed workspace folders", id: `9`,
		params: map[string]any{"rootUri": watch.PathURI(root), "workspaceFolders": "not a list"},
		code:   -32602, failure: contract.CodeInvalidConfiguration,
	}, {
		name: "unmanaged network setting", id: `10`,
		params: map[string]any{"rootUri": watch.PathURI(root), "initializationOptions": map[string]any{"allowImplicitNetworkAccess": true}},
		code:   -32803, failure: contract.CodePermissionDenied,
	}, {
		name: "no backend capacity", id: `11`,
		params: map[string]any{"rootUri": watch.PathURI(root)},
		code:   -32803, failure: contract.CodeResourceExhausted,
	}} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			server, client := net.Pipe()
			c.Cleanup(func() { c.Check(client.Close(), qt.IsNil) })
			c.Cleanup(func() { c.Check(server.Close(), qt.IsNil) })
			done := make(chan struct{})
			go func() {
				defer close(done)
				s.forwardEditor(ctx, server, bufio.NewReader(server), Request{Version: 1, Operation: "lsp", Selection: bridge.Selection{Root: root}})
			}()
			c.Assert(client.SetDeadline(time.Now().Add(5*time.Second)), qt.IsNil)
			reader := bufio.NewReaderSize(client, lspwire.MaxHeader)
			line, err := reader.ReadBytes('\n')
			c.Assert(err, qt.IsNil)
			var ack Response
			c.Assert(json.Unmarshal(line, &ack), qt.IsNil)
			c.Assert(ack.Error, qt.IsNil)
			body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(test.id), "method": "initialize", "params": test.params})
			c.Assert(err, qt.IsNil)
			c.Assert(lspwire.Write(ctx, client, body), qt.IsNil)
			raw, err := lspwire.Read(reader)
			c.Assert(err, qt.IsNil, qt.Commentf("the refused initialize got no response"))
			var response struct {
				ID     json.RawMessage `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  *struct {
					Code    int              `json:"code"`
					Message string           `json:"message"`
					Data    contract.Failure `json:"data"`
				} `json:"error"`
			}
			c.Assert(json.Unmarshal(raw, &response), qt.IsNil)
			c.Assert(string(response.ID), qt.Equals, test.id)
			c.Assert(response.Result, qt.IsNil)
			c.Assert(response.Error, qt.IsNotNil)
			c.Assert(response.Error.Code, qt.Equals, test.code)
			c.Assert(response.Error.Data.Code, qt.Equals, test.failure)
			c.Assert(response.Error.Message, qt.Equals, response.Error.Data.Message)
			for _, private := range []string{root, other} {
				c.Assert(string(raw), qt.Not(qt.Contains), private)
			}
			// The response is the last frame: the broker closes the session.
			_, err = lspwire.Read(reader)
			c.Assert(err, qt.ErrorIs, io.EOF)
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("refused editor session did not close")
			}
			if test.failure == contract.CodeInvalidConfiguration {
				// A malformed message says nothing about the project.
				c.Assert(s.manager.Status().Projects, qt.HasLen, 0)
			}
		})
	}
	projects := s.manager.Status().Projects
	c.Assert(projects, qt.HasLen, 1)
	c.Assert(projects[0].LastFailure.Code, qt.Equals, contract.CodeResourceExhausted)
	c.Assert(s.editors.List(), qt.HasLen, 0)
	c.Assert(factory.opens.Load(), qt.Equals, int32(0))
}

// gopls skips node_modules while no directoryFilters are set, and so does the
// checkout inventory: an installed frontend is never charged to the inventory
// limit. A list that the project sets replaces the default. A refused
// inventory then answers initialize with the limit and the settings that
// change it. In the default case the inventory passes and the zero pool
// refuses backend admission, with another message.
func TestEditorInventoryExcludesNodeModulesByDefault(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		configure func(*project.Config)
		refused   bool
	}{
		{name: "default filter"},
		{name: "registration list", configure: func(config *project.Config) { config.DirectoryFilters = []string{"-docs"} }, refused: true},
		{name: "empty profile list", configure: func(config *project.Config) {
			config.Profiles = map[string]project.Profile{"default": {Settings: map[string]json.RawMessage{"directoryFilters": json.RawMessage(`[]`)}}}
		}, refused: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			s, factory := testServiceConfigured(t, t.TempDir(), func(config *Config) { config.Limits.MaxFiles = 16 })
			var err error
			s.editors, err = editor.New(editor.PoolBackend(&supervisor.Pool{}), s.config.Limits, s.config.Logger)
			c.Assert(err, qt.IsNil)
			root := t.TempDir()
			files := map[string]string{"go.mod": "module example.com/frontend\n\ngo 1.26.11\n", "main.go": "package frontend\n", "web/package.json": "{}\n"}
			for _, dir := range []string{"node_modules/dep", "web/node_modules/dep"} {
				for i := range 20 {
					files[fmt.Sprintf("%s/file-%02d.js", dir, i)] = "export {}\n"
				}
			}
			for name, content := range files {
				path := filepath.Join(root, filepath.FromSlash(name))
				c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
				c.Assert(os.WriteFile(path, []byte(content), 0o600), qt.IsNil)
			}
			config := project.Config{Root: root, Discovery: "none"}
			if test.configure != nil {
				test.configure(&config)
			}
			added := s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &config})
			c.Assert(added.Error, qt.IsNil)
			server, client := net.Pipe()
			c.Cleanup(func() { c.Check(client.Close(), qt.IsNil) })
			c.Cleanup(func() { c.Check(server.Close(), qt.IsNil) })
			done := make(chan struct{})
			go func() {
				defer close(done)
				s.forwardEditor(ctx, server, bufio.NewReader(server), Request{Version: 1, Operation: "lsp", Selection: bridge.Selection{Root: root}})
			}()
			c.Assert(client.SetDeadline(time.Now().Add(5*time.Second)), qt.IsNil)
			reader := bufio.NewReaderSize(client, lspwire.MaxHeader)
			line, err := reader.ReadBytes('\n')
			c.Assert(err, qt.IsNil)
			var ack Response
			c.Assert(json.Unmarshal(line, &ack), qt.IsNil)
			c.Assert(ack.Error, qt.IsNil)
			body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"rootUri": watch.PathURI(root)}})
			c.Assert(err, qt.IsNil)
			c.Assert(lspwire.Write(ctx, client, body), qt.IsNil)
			raw, err := lspwire.Read(reader)
			c.Assert(err, qt.IsNil, qt.Commentf("the refused initialize got no response"))
			var response struct {
				ID    json.RawMessage `json:"id"`
				Error *struct {
					Code    int              `json:"code"`
					Message string           `json:"message"`
					Data    contract.Failure `json:"data"`
				} `json:"error"`
			}
			c.Assert(json.Unmarshal(raw, &response), qt.IsNil)
			c.Assert(string(response.ID), qt.Equals, "1")
			c.Assert(response.Error, qt.IsNotNil)
			c.Assert(response.Error.Code, qt.Equals, -32803)
			c.Assert(response.Error.Data.Code, qt.Equals, contract.CodeResourceExhausted)
			c.Assert(response.Error.Message, qt.Equals, response.Error.Data.Message)
			if test.refused {
				c.Assert(response.Error.Message, qt.Contains, "--max-files")
			} else {
				c.Assert(response.Error.Message, qt.Not(qt.Contains), "inventory")
			}
			c.Assert(string(raw), qt.Not(qt.Contains), root)
			_, err = lspwire.Read(reader)
			c.Assert(err, qt.ErrorIs, io.EOF)
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("refused editor session did not close")
			}
			c.Assert(s.editors.List(), qt.HasLen, 0)
			c.Assert(factory.opens.Load(), qt.Equals, int32(0))
		})
	}
}
