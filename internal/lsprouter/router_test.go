package lsprouter

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/lspwire"
	"github.com/go-extras/goplsd/internal/watch"
)

// engine is the service side of one editor session.
type engine struct {
	root string
	conn net.Conn
	mu   sync.Mutex
	got  []message
}

func (e *engine) serve(refusal *wireError) {
	reader := bufio.NewReader(e.conn)
	for {
		raw, err := lspwire.Read(reader)
		if err != nil {
			return
		}
		var m message
		if json.Unmarshal(raw, &m) != nil {
			return
		}
		e.mu.Lock()
		e.got = append(e.got, m)
		e.mu.Unlock()
		switch m.Method {
		case "initialize":
			if refusal != nil {
				e.write(message{ID: m.ID, Error: refusal})
				return
			}
			e.write(message{ID: m.ID, Result: json.RawMessage(`{"capabilities":{}}`)})
		case "textDocument/references":
			e.write(message{ID: m.ID, Result: json.RawMessage(`["` + filepath.Base(e.root) + `"]`)})
		case "textDocument/definition":
			e.write(message{ID: m.ID, Error: &wireError{Code: -32803, Message: "no definition"}})
		}
	}
}

func (e *engine) write(m message) {
	m.JSONRPC = "2.0"
	raw, err := json.Marshal(m)
	if err == nil {
		err = lspwire.Write(context.Background(), e.conn, raw)
	}
	if err != nil && !errors.Is(err, io.ErrClosedPipe) {
		panic(err)
	}
}

func (e *engine) publish(uri string, severities ...int) {
	list := make([]json.RawMessage, len(severities))
	for i, severity := range severities {
		list[i] = json.RawMessage(fmt.Sprintf(`{"severity":%d,"message":"m%d"}`, severity, severity))
	}
	params, err := json.Marshal(diagnostics{URI: uri, Diagnostics: list})
	if err == nil {
		e.write(message{Method: "textDocument/publishDiagnostics", Params: params})
	}
}

// methods lists the document traffic as "didOpen 1 text".
func (e *engine) documents() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var list []string
	for _, m := range e.got {
		name, ok := strings.CutPrefix(m.Method, "textDocument/did")
		if !ok {
			continue
		}
		var params struct {
			TextDocument struct {
				Version int    `json:"version"`
				Text    string `json:"text"`
			} `json:"textDocument"`
			ContentChanges []struct {
				Text string `json:"text"`
			} `json:"contentChanges"`
		}
		if json.Unmarshal(m.Params, &params) != nil {
			continue
		}
		text := params.TextDocument.Text
		if len(params.ContentChanges) > 0 {
			text = params.ContentChanges[0].Text
		}
		list = append(list, strings.TrimSpace(fmt.Sprintf("%s %d %s", name, params.TextDocument.Version, text)))
	}
	return list
}

// asked lists the IDs of the requests about code.
func (e *engine) asked() []json.RawMessage {
	e.mu.Lock()
	defer e.mu.Unlock()
	var ids []json.RawMessage
	for _, m := range e.got {
		if len(m.ID) > 0 && m.Method != "initialize" {
			ids = append(ids, m.ID)
		}
	}
	return ids
}

type fakeHost struct {
	mu      sync.Mutex
	roots   []string
	refuse  map[string]*wireError
	fail    map[string]error
	engines []*engine
	opens   int
	workers sync.WaitGroup

	unavailable bool          // Locate does not reach the service
	slow        time.Duration // that Open takes
}

func (h *fakeHost) Locate(_ context.Context, dir string) (string, error) {
	if h.unavailable {
		return "", ErrUnavailable
	}
	for _, root := range h.roots {
		if watch.Within(root, dir) {
			return root, nil
		}
	}
	return "", errors.New("the project is not registered")
}

func (h *fakeHost) Open(_ context.Context, root string) (net.Conn, *bufio.Reader, error) {
	time.Sleep(h.slow)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.opens++
	if err := h.fail[root]; err != nil {
		return nil, nil, err
	}
	ours, theirs := net.Pipe()
	e := &engine{root: root, conn: theirs}
	h.engines = append(h.engines, e)
	refusal := h.refuse[root]
	h.workers.Go(func() { e.serve(refusal) })
	return ours, bufio.NewReader(ours), nil
}

// down makes the next attempts to open a session fail.
func (h *fakeHost) down(root string, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fail = map[string]error{root: err}
}

func (h *fakeHost) engine(i int) *engine {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.engines[i]
}

func (h *fakeHost) opened() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.opens
}

type client struct {
	t      *testing.T
	in     *io.PipeWriter
	mu     sync.Mutex
	got    []message
	closed func()
}

func start(t *testing.T, h *fakeHost, cwd string) *client {
	t.Helper()
	input, in := io.Pipe()
	output, out := io.Pipe()
	c := &client{t: t, in: in}
	ended := make(chan error, 1)
	go func() {
		err := New(h, cwd).Run(context.Background(), input, out)
		ended <- errors.Join(err, out.Close())
	}()
	read := make(chan struct{})
	go func() {
		defer close(read)
		reader := bufio.NewReader(output)
		for {
			raw, err := lspwire.Read(reader)
			if err != nil {
				return
			}
			var m message
			if json.Unmarshal(raw, &m) == nil {
				c.mu.Lock()
				c.got = append(c.got, m)
				c.mu.Unlock()
			}
		}
	}()
	c.closed = func() {
		q := qt.New(t)
		q.Assert(in.Close(), qt.IsNil)
		q.Assert(<-ended, qt.IsNil)
		<-read
		h.workers.Wait()
	}
	c.request(1, "initialize", `{"rootUri":"file:///client","rootPath":"/client","workspaceFolders":[],"initializationOptions":{"staticcheck":true},`+
		`"capabilities":{"workspace":{"configuration":true},"window":{"workDoneProgress":true},"textDocument":{"hover":{}}}}`)
	c.notify("initialized", `{}`)
	synctest.Wait()
	return c
}

func (c *client) write(m message) {
	c.t.Helper()
	q := qt.New(c.t)
	m.JSONRPC = "2.0"
	raw, err := json.Marshal(m)
	q.Assert(err, qt.IsNil)
	_, err = fmt.Fprintf(c.in, "Content-Length: %d\r\n\r\n%s", len(raw), raw)
	q.Assert(err, qt.IsNil)
}

func (c *client) request(id int, method, params string) {
	c.t.Helper()
	c.write(message{ID: json.RawMessage(fmt.Sprint(id)), Method: method, Params: json.RawMessage(params)})
}

func (c *client) notify(method, params string) {
	c.t.Helper()
	c.write(message{Method: method, Params: json.RawMessage(params)})
}

func (c *client) edit(method, path, text string) {
	c.t.Helper()
	uri := watch.PathURI(path)
	if method == "didOpen" {
		c.notify("textDocument/didOpen", fmt.Sprintf(`{"textDocument":{"uri":%q,"languageId":"go","version":1,"text":%q}}`, uri, text))
	} else {
		c.notify("textDocument/didChange", fmt.Sprintf(`{"textDocument":{"uri":%q,"version":7},"contentChanges":[{"text":%q}]}`, uri, text))
	}
	c.notify("textDocument/didSave", fmt.Sprintf(`{"textDocument":{"uri":%q}}`, uri))
	synctest.Wait()
}

// answer returns the reply to a request as "result" or "error: text".
func (c *client) answer(id int) string {
	synctest.Wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	answer := "none"
	for _, m := range c.got {
		if string(m.ID) != fmt.Sprint(id) {
			continue
		}
		if answer != "none" {
			return "two answers"
		}
		answer = string(m.Result)
		if m.Error != nil {
			answer = "error: " + m.Error.Message
		}
	}
	return answer
}

// diagnosed lists what the client was shown, as "file: message, message".
func (c *client) diagnosed() []string {
	synctest.Wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	var list []string
	for _, m := range c.got {
		if m.Method != "textDocument/publishDiagnostics" {
			continue
		}
		var params struct {
			URI         string `json:"uri"`
			Diagnostics []struct {
				Message string `json:"message"`
			} `json:"diagnostics"`
		}
		if json.Unmarshal(m.Params, &params) != nil {
			continue
		}
		texts := make([]string, len(params.Diagnostics))
		for i, d := range params.Diagnostics {
			texts[i] = d.Message
		}
		list = append(list, filepath.Base(params.URI)+": "+strings.Join(texts, ", "))
	}
	return list
}

// checkouts creates module directories and returns their canonical paths.
func checkouts(t *testing.T, names ...string) []string {
	t.Helper()
	c := qt.New(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	roots := make([]string, len(names))
	for i, name := range names {
		roots[i] = filepath.Join(base, name)
		c.Assert(os.Mkdir(roots[i], 0o700), qt.IsNil)
		c.Assert(os.WriteFile(filepath.Join(roots[i], "go.mod"), []byte("module "+name+"\n"), 0o600), qt.IsNil)
	}
	return roots
}

func save(t *testing.T, path, text string) {
	t.Helper()
	qt.New(t).Assert(os.WriteFile(path, []byte(text), 0o600), qt.IsNil)
}

func TestEachCheckoutHasItsOwnSession(t *testing.T) {
	t.Parallel()
	roots := checkouts(t, "main", "worktree")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		h := &fakeHost{roots: roots}
		client := start(t, h, roots[0])
		c.Assert(client.answer(1), qt.Contains, `"callHierarchyProvider":true`)
		c.Assert(h.opened(), qt.Equals, 0)

		first, second := filepath.Join(roots[0], "a.go"), filepath.Join(roots[1], "a.go")
		save(t, first, "one")
		save(t, second, "two")
		client.edit("didOpen", second, "two")
		client.edit("didOpen", first, "one")
		c.Assert(h.opened(), qt.Equals, 2)
		c.Assert(h.engine(0).documents(), qt.DeepEquals, []string{"Open 1 two", "Save 0"})
		c.Assert(h.engine(1).documents(), qt.DeepEquals, []string{"Open 1 one", "Save 0"})

		client.request(2, "textDocument/references", fmt.Sprintf(`{"textDocument":{"uri":%q}}`, watch.PathURI(second)))
		client.request(3, "textDocument/references", fmt.Sprintf(`{"textDocument":{"uri":%q}}`, watch.PathURI(first)))
		client.request(4, "textDocument/definition", fmt.Sprintf(`{"textDocument":{"uri":%q}}`, watch.PathURI(first)))
		client.request(5, "textDocument/rename", `{}`)
		client.request(6, "shutdown", `null`)
		c.Assert(client.answer(2), qt.Equals, `["worktree"]`)
		c.Assert(client.answer(3), qt.Equals, `["main"]`)
		c.Assert(client.answer(4), qt.Equals, "error: no definition")
		c.Assert(client.answer(5), qt.Contains, "error: goplsd does not route textDocument/rename")
		c.Assert(client.answer(6), qt.Equals, "null")

		var params struct {
			RootURI          string           `json:"rootUri"`
			RootPath         *string          `json:"rootPath"`
			WorkspaceFolders []map[string]any `json:"workspaceFolders"`
			Options          map[string]any   `json:"initializationOptions"`
			Capabilities     map[string]any   `json:"capabilities"`
		}
		c.Assert(json.Unmarshal(h.engine(0).got[0].Params, &params), qt.IsNil)
		c.Assert(params.RootURI, qt.Equals, watch.PathURI(roots[1]))
		c.Assert(params.RootPath, qt.IsNil)
		c.Assert(params.WorkspaceFolders, qt.HasLen, 1)
		c.Assert(params.Options, qt.DeepEquals, map[string]any{"staticcheck": true})
		c.Assert(params.Capabilities, qt.DeepEquals, map[string]any{"textDocument": map[string]any{"hover": map[string]any{}}})
		client.closed()
	})
}

func TestDocumentsStayInStepWithTheClientAndTheDisk(t *testing.T) {
	t.Parallel()
	roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		h := &fakeHost{roots: roots}
		client := start(t, h, roots[0])
		file := filepath.Join(roots[0], "a.go")
		save(t, file, "one")
		client.edit("didOpen", file, "one")
		// Some clients open a file again for the next edit.
		save(t, file, "two")
		client.edit("didOpen", file, "two")
		// Another tool changes the file.
		save(t, file, "three")
		time.Sleep(diskInterval)
		synctest.Wait()
		c.Assert(os.Remove(file), qt.IsNil)
		time.Sleep(diskInterval)
		synctest.Wait()
		// The client still believes that the file is open.
		save(t, file, "four")
		client.edit("didChange", file, "four")
		c.Assert(h.engine(0).documents(), qt.DeepEquals, []string{
			"Open 1 one", "Save 0", "Change 2 two", "Save 0", "Change 3 three", "Save 0", "Close 0", "Open 1 four", "Save 0",
		})
		client.notify("textDocument/didClose", fmt.Sprintf(`{"textDocument":{"uri":%q}}`, watch.PathURI(file)))
		synctest.Wait()
		c.Assert(h.engine(0).documents()[9:], qt.DeepEquals, []string{"Close 0"})
		client.closed()
	})
}

func TestDiagnosticsOfOtherFilesAreErrorsOnly(t *testing.T) {
	t.Parallel()
	roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		h := &fakeHost{roots: roots}
		client := start(t, h, roots[0])
		file := filepath.Join(roots[0], "a.go")
		save(t, file, "one")
		client.edit("didOpen", file, "one")
		e := h.engine(0)
		e.publish(watch.PathURI(file), 1, 4)
		other := watch.PathURI(filepath.Join(roots[0], "b.go"))
		e.publish(other, 3)
		e.publish(other, 1, 3)
		e.publish(other, 3)
		e.publish(other)
		c.Assert(client.diagnosed(), qt.DeepEquals, []string{"a.go: m1, m4", "b.go: m1", "b.go: "})
		client.closed()
	})
}

func TestUncheckedProjectSaysSo(t *testing.T) {
	t.Parallel()
	roots := checkouts(t, "main", "foreign")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		broken := contract.NewError(contract.CodeModuleInputsUnavailable, contract.Identity{}, errors.New("secret path"))
		h := &fakeHost{roots: roots[:1], fail: map[string]error{roots[0]: broken}}
		client := start(t, h, roots[0])
		file, foreign := filepath.Join(roots[0], "a.go"), filepath.Join(roots[1], "f.go")
		save(t, file, "one")
		client.edit("didOpen", foreign, "x")
		client.edit("didOpen", foreign, "y")
		client.edit("didOpen", file, "one")
		client.edit("didOpen", file, "two")
		shown := client.diagnosed()
		c.Assert(shown, qt.HasLen, 2)
		c.Assert(shown[0], qt.Equals, "f.go: goplsd does not check this project: the project is not registered")
		c.Assert(shown[1], qt.Contains, "a.go: goplsd does not check this project: required module inputs")
		c.Assert(shown[1], qt.Contains, "GOMODCACHE")
		c.Assert(shown[1], qt.Not(qt.Contains), "secret")
		client.request(2, "workspace/symbol", `{"query":"x"}`)
		c.Assert(client.answer(2), qt.Contains, "error: required module inputs")
		// Several edits in a row do not load a broken project again.
		c.Assert(h.opened(), qt.Equals, 1)

		h.mu.Lock()
		h.fail = nil
		h.mu.Unlock()
		time.Sleep(failureMemory)
		save(t, file, "three")
		client.edit("didOpen", file, "three")
		c.Assert(client.diagnosed()[2:], qt.DeepEquals, []string{"a.go: "})
		c.Assert(h.engine(0).documents(), qt.DeepEquals, []string{"Open 1 three", "Save 0"})
		client.closed()
	})
}

func TestTemporaryRefusalIsRepeated(t *testing.T) {
	t.Parallel()
	roots := checkouts(t, "main")
	for _, row := range []struct {
		name  string
		code  contract.Code
		slow  time.Duration
		opens int
	}{
		{name: "timeout", code: contract.CodeTimeout, opens: int(holdTime/retryDelay) + 1},
		{name: "slow timeout", code: contract.CodeTimeout, slow: 2 * time.Minute, opens: maxOpenAttempts},
		{name: "checksum", code: contract.CodeWorkspaceChecksumMissing, opens: 1},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				c := qt.New(t)
				data, err := json.Marshal(contract.NewError(row.code, contract.Identity{}, nil).Data())
				c.Assert(err, qt.IsNil)
				h := &fakeHost{roots: roots, slow: row.slow, refuse: map[string]*wireError{roots[0]: {Code: -32803, Message: "refused", Data: data}}}
				client := start(t, h, roots[0])
				client.request(2, "workspace/symbol", `{"query":"x"}`)
				time.Sleep(time.Minute + maxOpenAttempts*row.slow)
				c.Assert(client.answer(2), qt.Contains, "error: ")
				c.Assert(h.opened(), qt.Equals, row.opens)
				client.closed()
			})
		})
	}
}

// A service that stops refuses new sessions at once until it has ended.
func TestSlowStopOfTheServiceIsNotReported(t *testing.T) {
	t.Parallel()
	roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		h := &fakeHost{roots: roots}
		h.down(roots[0], contract.NewError(contract.CodeNotReady, contract.Identity{}, nil))
		client := start(t, h, roots[0])
		file := filepath.Join(roots[0], "a.go")
		save(t, file, "one")
		client.edit("didOpen", file, "one")
		time.Sleep(holdTime - time.Second)
		c.Assert(client.diagnosed(), qt.HasLen, 0)
		h.down(roots[0], ErrUnavailable)
		time.Sleep(holdTime - 2*time.Second)
		c.Assert(client.diagnosed(), qt.HasLen, 0)
		h.down(roots[0], nil)
		time.Sleep(retryDelay)
		synctest.Wait()
		c.Assert(h.engine(0).documents(), qt.DeepEquals, []string{"Open 1 one", "Save 0"})
		client.closed()
	})
}

// The service closes its sessions when it is updated or restarted.
func TestLostSessionIsReplaced(t *testing.T) {
	t.Parallel()
	roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		h := &fakeHost{roots: roots}
		client := start(t, h, roots[0])
		file, other := filepath.Join(roots[0], "a.go"), filepath.Join(roots[0], "b.go")
		save(t, file, "one")
		client.edit("didOpen", file, "one")
		client.edit("didChange", file, "two")
		save(t, file, "two")
		h.engine(0).publish(watch.PathURI(other), 1)
		hover := fmt.Sprintf(`{"textDocument":{"uri":%q}}`, watch.PathURI(file))
		client.request(2, "textDocument/hover", hover)
		client.request(3, "textDocument/hover", hover)
		client.request(4, "textDocument/hover", hover)
		synctest.Wait()
		// A service that stops cancels what is under way.
		h.engine(0).write(message{ID: h.engine(0).asked()[1], Error: &wireError{Code: codeRequestCancelled, Message: "stopping"}})
		client.notify("$/cancelRequest", `{"id":4}`)
		synctest.Wait()

		h.down(roots[0], ErrUnavailable)
		c.Assert(h.engine(0).conn.Close(), qt.IsNil)
		synctest.Wait()
		client.edit("didOpen", other, "three")
		time.Sleep(5 * time.Second)
		c.Assert(client.diagnosed(), qt.DeepEquals, []string{"b.go: m1"})
		h.down(roots[0], nil)
		time.Sleep(retryDelay)
		synctest.Wait()
		// The error in b.go is taken back, the new session tells what is left.
		c.Assert(client.diagnosed(), qt.DeepEquals, []string{"b.go: m1", "b.go: "})
		e := h.engine(1)
		c.Assert(e.documents(), qt.DeepEquals, []string{"Open 1 two", "Save 0", "Open 1 three", "Save 0"})
		c.Assert(client.answer(2)+client.answer(3), qt.Equals, "nonenone")
		c.Assert(e.asked(), qt.HasLen, 2)
		for _, id := range e.asked() {
			e.write(message{ID: id, Result: json.RawMessage(`"text"`)})
		}
		c.Assert(client.answer(2)+client.answer(3), qt.Equals, `"text""text"`)
		c.Assert(client.answer(4), qt.Equals, "error: the client canceled the request")
		client.closed()
	})
}

func TestUnreachableServiceIsReported(t *testing.T) {
	t.Parallel()
	roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		h := &fakeHost{roots: roots}
		h.down(roots[0], errors.Join(ErrUnavailable, errors.New("dial")))
		client := start(t, h, roots[0])
		file := filepath.Join(roots[0], "a.go")
		save(t, file, "one")
		client.edit("didOpen", file, "one")
		time.Sleep(holdTime - time.Second)
		c.Assert(client.diagnosed(), qt.HasLen, 0)
		time.Sleep(2 * time.Second)
		c.Assert(client.diagnosed(), qt.DeepEquals, []string{"a.go: goplsd does not check this project: " + ErrUnavailable.Error()})
		client.closed()
	})
}

// A project that ends the service must not do it forever.
func TestRepeatedLossIsReported(t *testing.T) {
	t.Parallel()
	roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		h := &fakeHost{roots: roots}
		client := start(t, h, roots[0])
		file := filepath.Join(roots[0], "a.go")
		save(t, file, "one")
		client.edit("didOpen", file, "one")
		client.request(2, "textDocument/hover", fmt.Sprintf(`{"textDocument":{"uri":%q}}`, watch.PathURI(file)))
		for i := range maxLosses {
			synctest.Wait()
			c.Assert(h.engine(i).conn.Close(), qt.IsNil)
		}
		c.Assert(client.answer(2), qt.Equals, "error: "+errLost.Error())
		c.Assert(client.diagnosed(), qt.DeepEquals, []string{"a.go: goplsd does not check this project: " + errLost.Error()})
		c.Assert(h.opened(), qt.Equals, maxLosses)
		client.closed()
	})
}

func TestUnusedProjectWaitsForTheNextEvent(t *testing.T) {
	t.Parallel()
	roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		h := &fakeHost{roots: roots}
		client := start(t, h, roots[0])
		file := filepath.Join(roots[0], "a.go")
		save(t, file, "one")
		client.edit("didOpen", file, "one")
		time.Sleep(lossTime)
		c.Assert(h.engine(0).conn.Close(), qt.IsNil)
		time.Sleep(lossTime)
		c.Assert(h.opened(), qt.Equals, 1)
		save(t, file, "two")
		client.edit("didChange", file, "two")
		c.Assert(h.opened(), qt.Equals, 2)
		c.Assert(h.engine(1).documents(), qt.DeepEquals, []string{"Open 1 two", "Save 0", "Save 0"})
		client.closed()
	})
}

func TestRepeatedRequestNeedsTheSameText(t *testing.T) {
	t.Parallel()
	roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		h := &fakeHost{roots: roots}
		client := start(t, h, roots[0])
		names := []string{"same.go", "edited.go", "disk.go", "removed.go"}
		for i, name := range names {
			file := filepath.Join(roots[0], name)
			save(t, file, "one")
			client.edit("didOpen", file, "one")
			client.request(i+2, "textDocument/hover", fmt.Sprintf(`{"textDocument":{"uri":%q}}`, watch.PathURI(file)))
		}
		synctest.Wait()
		edited := filepath.Join(roots[0], "edited.go")
		save(t, edited, "two")
		client.edit("didChange", edited, "two")

		h.down(roots[0], ErrUnavailable)
		c.Assert(h.engine(0).conn.Close(), qt.IsNil)
		synctest.Wait()
		save(t, filepath.Join(roots[0], "disk.go"), "other")
		c.Assert(os.Remove(filepath.Join(roots[0], "removed.go")), qt.IsNil)
		h.down(roots[0], nil)
		time.Sleep(retryDelay)
		synctest.Wait()

		e := h.engine(1)
		documents := e.documents()
		slices.Sort(documents)
		c.Assert(documents, qt.DeepEquals, []string{"Open 1 one", "Open 1 other", "Open 1 two", "Save 0", "Save 0", "Save 0"})
		c.Assert(e.asked(), qt.HasLen, 1)
		e.write(message{ID: e.asked()[0], Result: json.RawMessage(`"text"`)})
		c.Assert(client.answer(2), qt.Equals, `"text"`)
		for i := range names[1:] {
			c.Assert(client.answer(i+3), qt.Equals, "error: "+errChanged.Error())
		}
		client.closed()
	})
}

// A request that waits for the connection has the positions of the text that
// the client had then.
func TestQueuedRequestKeepsItsText(t *testing.T) {
	t.Parallel()
	roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		h := &fakeHost{roots: roots}
		client := start(t, h, roots[0])
		hover := func(id int, name string) {
			client.request(id, "textDocument/hover", fmt.Sprintf(`{"textDocument":{"uri":%q}}`, watch.PathURI(filepath.Join(roots[0], name))))
		}
		names := []string{"same.go", "disk.go", "edited.go", "closed.go", "replaced.go"}
		for _, name := range names {
			file := filepath.Join(roots[0], name)
			save(t, file, "one")
			client.edit("didOpen", file, "one")
		}
		hover(2, "closed.go")
		hover(3, "replaced.go")
		synctest.Wait()

		// The client closes a file that it did not change.
		client.notify("textDocument/didClose", fmt.Sprintf(`{"textDocument":{"uri":%q}}`, watch.PathURI(filepath.Join(roots[0], "closed.go"))))
		client.notify("textDocument/didClose", fmt.Sprintf(`{"textDocument":{"uri":%q}}`, watch.PathURI(filepath.Join(roots[0], "replaced.go"))))
		synctest.Wait()
		h.down(roots[0], ErrUnavailable)
		c.Assert(h.engine(0).conn.Close(), qt.IsNil)
		synctest.Wait()
		hover(4, "same.go")
		hover(5, "disk.go")
		hover(6, "edited.go")
		for _, name := range []string{"disk.go", "edited.go", "replaced.go"} {
			save(t, filepath.Join(roots[0], name), "two")
		}
		client.edit("didChange", filepath.Join(roots[0], "edited.go"), "two")
		hover(7, "edited.go")
		h.down(roots[0], nil)
		time.Sleep(retryDelay)
		synctest.Wait()

		e := h.engine(1)
		c.Assert(e.asked(), qt.HasLen, 3)
		for _, id := range e.asked() {
			e.write(message{ID: id, Result: json.RawMessage(`"text"`)})
		}
		for id, changed := range map[int]bool{2: false, 3: true, 4: false, 5: true, 6: true, 7: false} {
			want := `"text"`
			if changed {
				want = "error: " + errChanged.Error()
			}
			c.Check(client.answer(id), qt.Equals, want, qt.Commentf("request %d", id))
		}
		client.closed()
	})
}

// The search for the project of one file waits for the service. The client can
// still cancel its other requests and leave.
func TestLookupDoesNotHoldUpTheClient(t *testing.T) {
	t.Parallel()
	roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		h := &fakeHost{roots: roots, unavailable: true}
		client := start(t, h, roots[0])
		client.edit("didOpen", filepath.Join(roots[0], "a.go"), "one")
		client.request(2, "workspace/symbol", `{"query":"x"}`)
		c.Assert(client.answer(2), qt.Equals, "none")
		client.notify("$/cancelRequest", `{"id":2}`)
		c.Assert(client.answer(2), qt.Equals, "error: the client canceled the request")

		client.request(3, "shutdown", "null")
		c.Assert(client.answer(3), qt.Equals, "null")
		c.Assert(client.answer(2), qt.Equals, "error: the client canceled the request")
		c.Assert(client.diagnosed(), qt.HasLen, 0)
		client.closed()
	})
}

// The end of a lookup must not take a change away from a project that is open.
func TestShutdownKeepsQueuedChanges(t *testing.T) {
	t.Parallel()
	roots := checkouts(t, "main", "other")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		h := &fakeHost{roots: roots}
		client := start(t, h, roots[0])
		file := filepath.Join(roots[0], "a.go")
		save(t, file, "one")
		client.edit("didOpen", file, "one")
		h.unavailable = true
		client.edit("didOpen", filepath.Join(roots[1], "b.go"), "one")
		save(t, file, "two")
		client.edit("didChange", file, "two")
		client.request(2, "textDocument/hover", fmt.Sprintf(`{"textDocument":{"uri":%q}}`, watch.PathURI(file)))
		client.request(3, "shutdown", "null")
		c.Assert(client.answer(3), qt.Equals, "null")
		c.Assert(h.engine(0).documents(), qt.DeepEquals, []string{"Open 1 one", "Save 0", "Change 2 two", "Save 0"})
		c.Assert(h.engine(0).asked(), qt.HasLen, 1)
		client.closed()
	})
}

func TestCanceledRequestOfARunningServiceIsAnswered(t *testing.T) {
	t.Parallel()
	roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		h := &fakeHost{roots: roots}
		client := start(t, h, roots[0])
		client.request(2, "workspace/symbol", `{"query":"x"}`)
		synctest.Wait()
		h.engine(0).write(message{ID: h.engine(0).asked()[0], Error: &wireError{Code: codeRequestCancelled, Message: "busy"}})
		c.Assert(client.answer(2), qt.Equals, "none")
		time.Sleep(stopGrace + 2*diskInterval)
		c.Assert(client.answer(2), qt.Equals, "error: "+errGivenUp.Error())
		client.closed()
	})
}

func TestCancellationReachesTheSession(t *testing.T) {
	t.Parallel()
	roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		h := &fakeHost{roots: roots}
		client := start(t, h, roots[0])
		client.request(2, "workspace/symbol", `{"query":"x"}`)
		c.Assert(client.answer(2), qt.Equals, "none")
		client.notify("$/cancelRequest", `{"id":2}`)
		c.Assert(client.answer(2), qt.Equals, "error: the client canceled the request")
		e := h.engine(0)
		e.mu.Lock()
		last := e.got[len(e.got)-1]
		asked := e.got[len(e.got)-2]
		e.mu.Unlock()
		c.Assert(last.Method, qt.Equals, "$/cancelRequest")
		c.Assert(string(last.Params), qt.Equals, `{"id":`+string(asked.ID)+`}`)
		// A late answer is not a second one.
		e.write(message{ID: asked.ID, Result: json.RawMessage("[]")})
		c.Assert(client.answer(2), qt.Equals, "error: the client canceled the request")
		client.closed()
	})
}

func TestUnusedSessionsClose(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name   string
		remove bool
		after  time.Duration
	}{
		{name: "idle", after: idleTime + 2*upkeep},
		{name: "removed worktree", remove: true, after: 2 * upkeep},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			roots := checkouts(t, "main")
			synctest.Test(t, func(t *testing.T) {
				c := qt.New(t)
				h := &fakeHost{roots: roots}
				client := start(t, h, roots[0])
				file := filepath.Join(roots[0], "a.go")
				save(t, file, "one")
				client.edit("didOpen", file, "one")
				h.engine(0).publish(watch.PathURI(filepath.Join(roots[0], "b.go")), 1)
				synctest.Wait()
				if row.remove {
					c.Assert(os.RemoveAll(roots[0]), qt.IsNil)
				}
				time.Sleep(row.after)
				synctest.Wait()
				h.workers.Wait() // the session has closed its connection
				want := []string{"b.go: m1"}
				if row.remove {
					want = append(want, "b.go: ")
				}
				c.Assert(client.diagnosed(), qt.DeepEquals, want)
				client.closed()
			})
		})
	}
}

func TestOldestSessionMakesRoom(t *testing.T) {
	t.Parallel()
	names := make([]string, maxSessions+1)
	for i := range names {
		names[i] = fmt.Sprintf("w%d", i)
	}
	roots := checkouts(t, names...)
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		h := &fakeHost{roots: roots}
		client := start(t, h, roots[0])
		for _, root := range roots {
			file := filepath.Join(root, "a.go")
			save(t, file, "one")
			client.edit("didOpen", file, "one")
			time.Sleep(time.Millisecond)
		}
		c.Assert(h.opened(), qt.Equals, len(roots))
		_, err := h.engine(0).conn.Write([]byte("x"))
		c.Assert(err, qt.IsNotNil)
		client.request(2, "textDocument/references", fmt.Sprintf(`{"textDocument":{"uri":%q}}`, watch.PathURI(filepath.Join(roots[1], "a.go"))))
		c.Assert(client.answer(2), qt.Equals, `["w1"]`)
		c.Assert(h.opened(), qt.Equals, len(roots))
		client.closed()
	})
}

// macOS has its temporary directory behind a link, and the engine knows only
// the physical path. The client gets its own name back.
func TestLinkedPathKeepsTheClientsName(t *testing.T) {
	t.Parallel()
	roots := checkouts(t, "main")
	link := filepath.Join(filepath.Dir(roots[0]), "link")
	if err := os.Symlink(roots[0], link); err != nil {
		t.Skip("no symbolic links here")
	}
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		h := &fakeHost{roots: roots}
		client := start(t, h, link)
		file := filepath.Join(link, "a.go")
		save(t, file, "one")
		client.edit("didOpen", file, "one")
		e := h.engine(0)
		e.mu.Lock()
		opened := string(e.got[2].Params)
		e.mu.Unlock()
		physical := watch.PathURI(filepath.Join(roots[0], "a.go"))
		c.Assert(opened, qt.Contains, physical)
		e.publish(physical, 1)
		synctest.Wait()
		client.mu.Lock()
		shown := string(client.got[len(client.got)-1].Params)
		client.mu.Unlock()
		c.Assert(shown, qt.Contains, watch.PathURI(file))
		client.closed()
	})
}
