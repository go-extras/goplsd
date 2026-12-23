// Package lsprouter lets one language client work in several checkouts.
//
// An agent keeps one language server for its whole session and edits files in
// any worktree. The router answers the client itself, finds the project of
// each file and opens one editor session per project.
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
	"strings"
	"sync"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/lspwire"
	"github.com/go-extras/goplsd/internal/watch"
)

const (
	maxSessions = 8
	maxEvents   = 256
	idleTime    = 15 * time.Minute
	upkeep      = 5 * time.Second
	// failureMemory stops a broken project from being loaded for every edit.
	failureMemory = 10 * time.Second
	locateTime    = 30 * time.Second
)

const (
	codeMethodNotFound   = -32601
	codeInvalidParams    = -32602
	codeInternal         = -32603
	codeNotInitialized   = -32002
	codeRequestCancelled = -32800
	codeContentModified  = -32801
)

// ErrUnavailable marks an error of a host that could not reach the service. The
// router tries again for a while, because a service that is updated comes back.
var ErrUnavailable = errors.New("the goplsd service is restarting or stopped. If this lasts, run goplsd status --json or goplsd daemon start")

// Host finds projects and connects to their editor sessions. Its errors are
// shown to the client.
type Host interface {
	// Locate returns the root of the project that owns a directory.
	Locate(ctx context.Context, dir string) (string, error)
	// Open starts an editor session for a root.
	Open(ctx context.Context, root string) (net.Conn, *bufio.Reader, error)
}

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *wireError      `json:"error,omitempty"`

	number uint64 // of a request of the client, see Router.queued
}

type wireError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *wireError) Error() string { return e.Message }

// A call is a request of the client that has no answer yet.
type call struct {
	key     string
	id      json.RawMessage
	method  string
	params  json.RawMessage
	path    string // the file in the parameters, if they name one
	session *session
	sent    string // the request ID in the session, once it is sent
	// revision is the text of the file that the positions belong to.
	revision *revision
	// givenUp is when the service canceled the request on its own, as it does
	// when it stops.
	givenUp time.Time
}

type failure struct {
	err error
	at  time.Time
}

// Router serves one client.
type Router struct {
	host Host
	cwd  string

	outMu sync.Mutex
	out   io.Writer

	workers sync.WaitGroup

	mu       sync.Mutex
	client   map[string]json.RawMessage // parameters of initialize
	sessions map[string]*session
	recent   *session
	failures map[string]failure
	warned   map[string][]string // files that show why a project is not checked
	opened   map[string]string   // path of each file that the client opened, and its URI there
	calls    map[string]*call
	queued   map[string]uint64 // number of each request that is not in calls yet, by its ID
	roots    map[string]string // project root by the nearest directory with a marker
	problem  error             // the first connection that did not close cleanly

	// lookups ends when the client leaves. The search for a project can wait
	// for the service and would hold up the end.
	lookups context.Context
	leave   context.CancelFunc
}

// New returns a router for a client that was started in cwd.
func New(host Host, cwd string) *Router {
	return &Router{
		host: host, cwd: cwd, sessions: make(map[string]*session), failures: make(map[string]failure),
		warned: make(map[string][]string), opened: make(map[string]string), calls: make(map[string]*call), queued: make(map[string]uint64),
		roots: make(map[string]string),
	}
}

// Run serves the client until it exits, its input ends or ctx is done.
func (r *Router) Run(ctx context.Context, in io.Reader, out io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r.out = out
	err := r.serve(ctx, in)
	cancel()
	r.workers.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	return errors.Join(err, r.problem)
}

// closed notes the result of closing a connection. Both sides may close it.
func (r *Router) closed(err error) {
	if err == nil || errors.Is(err, net.ErrClosed) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.problem == nil {
		r.problem = err
	}
}

func (r *Router) serve(ctx context.Context, in io.Reader) error {
	events := make(chan message, maxEvents)
	ended := make(chan error, 1)
	r.lookups, r.leave = context.WithCancel(ctx)
	defer r.leave()
	// The reader may stay blocked in the client's pipe after Run returns. The
	// process ends then.
	go func() {
		err := r.read(ctx, bufio.NewReader(in), events)
		r.leave()
		ended <- err
	}()
	tick := time.NewTicker(upkeep)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-ended:
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		case m := <-events:
			if m.Method == "exit" {
				return nil
			}
			if err := r.handle(ctx, m); err != nil {
				return err
			}
		case <-tick.C:
			r.tidy()
		}
	}
}

func (r *Router) read(ctx context.Context, in *bufio.Reader, events chan<- message) error {
	for number := uint64(1); ; number++ {
		raw, err := lspwire.Read(in)
		if err != nil {
			return err
		}
		var m message
		if err := json.Unmarshal(raw, &m); err != nil {
			return fmt.Errorf("read a language client message: %w", err)
		}
		switch m.Method {
		case "":
			continue // the router sends no requests
		case "$/cancelRequest":
			// A cancellation must overtake the work that is still queued.
			if err := r.cancel(ctx, m.Params); err != nil {
				return err
			}
			continue
		case "shutdown":
			r.leave()
		}
		if len(m.ID) > 0 {
			m.number = number
			r.mu.Lock()
			r.queued[string(m.ID)] = number
			r.mu.Unlock()
		}
		select {
		case events <- m:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (r *Router) send(m message) error {
	m.JSONRPC = "2.0"
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	r.outMu.Lock()
	defer r.outMu.Unlock()
	_, err = fmt.Fprintf(r.out, "Content-Length: %d\r\n\r\n%s", len(raw), raw)
	return err
}

// claimLocked takes a request out of the queue. It returns false if the client
// canceled the request, which has its answer then.
func (r *Router) claimLocked(m message) bool {
	id := string(m.ID)
	if r.queued[id] != m.number {
		return false
	}
	delete(r.queued, id)
	return true
}

// reply answers a request that no session gets.
func (r *Router) reply(m message, result json.RawMessage, failed *wireError) error {
	r.mu.Lock()
	claimed := r.claimLocked(m)
	r.mu.Unlock()
	if !claimed {
		return nil
	}
	return r.send(message{ID: m.ID, Result: result, Error: failed})
}

func (r *Router) refuse(m message, code int, text string) error {
	return r.reply(m, nil, &wireError{Code: code, Message: text})
}

// capabilities lists what an agent uses to read code and to see its errors.
// Edits belong to the MCP tools, which check them against other checkouts.
const capabilities = `{"capabilities":{
"textDocumentSync":{"openClose":true,"change":1,"save":{"includeText":false}},
"hoverProvider":true,"definitionProvider":true,"typeDefinitionProvider":true,
"implementationProvider":true,"referencesProvider":true,"documentHighlightProvider":true,
"documentSymbolProvider":true,"workspaceSymbolProvider":true,"callHierarchyProvider":true},
"serverInfo":{"name":"goplsd"}}`

func (r *Router) handle(ctx context.Context, m message) error {
	r.mu.Lock()
	initialized := r.client != nil
	r.mu.Unlock()
	switch {
	case m.Method == "initialize" && len(m.ID) > 0 && !initialized:
		var params map[string]json.RawMessage
		if err := json.Unmarshal(m.Params, &params); err != nil || params == nil {
			return r.refuse(m, codeInvalidParams, "initialize needs parameters")
		}
		r.mu.Lock()
		r.client = params
		r.mu.Unlock()
		return r.reply(m, json.RawMessage(capabilities), nil)
	case !initialized:
		if len(m.ID) == 0 {
			return nil
		}
		return r.refuse(m, codeNotInitialized, "initialize the language server first")
	case m.Method == "shutdown":
		return r.reply(m, json.RawMessage("null"), nil)
	case len(m.ID) > 0:
		return r.request(ctx, m)
	case strings.HasPrefix(m.Method, "textDocument/did"):
		return r.document(ctx, m)
	default:
		// The service watches the files itself, and the other notifications
		// do not concern a project.
		return nil
	}
}

type documentParams struct {
	TextDocument struct {
		URI        string  `json:"uri"`
		LanguageID string  `json:"languageId"`
		Text       *string `json:"text"`
	} `json:"textDocument"`
	ContentChanges []struct {
		Range json.RawMessage `json:"range"`
		Text  string          `json:"text"`
	} `json:"contentChanges"`
}

func (r *Router) document(ctx context.Context, m message) error {
	var params documentParams
	if json.Unmarshal(m.Params, &params) != nil {
		return nil // a notification has no error reply
	}
	path, err := canonicalFile(params.TextDocument.URI)
	if err != nil {
		return nil
	}
	e := event{path: path, language: params.TextDocument.LanguageID}
	switch m.Method {
	case "textDocument/didOpen":
		e.text = params.TextDocument.Text
	case "textDocument/didChange":
		if n := len(params.ContentChanges); n > 0 && len(params.ContentChanges[n-1].Range) == 0 {
			e.text = &params.ContentChanges[n-1].Text
		}
	case "textDocument/didSave":
		e.saved = true
	case "textDocument/didClose":
		e.closed = true
	default:
		return nil
	}
	r.mu.Lock()
	r.opened[path] = params.TextDocument.URI
	r.mu.Unlock()
	for {
		s, root, err := r.sessionFor(ctx, filepath.Dir(path))
		if err != nil {
			if r.lookups.Err() != nil {
				return nil // The client leaves, and that stopped the search.
			}
			return r.warn(root, path, err)
		}
		if s.add(e) || ctx.Err() != nil {
			return nil
		}
	}
}

func (r *Router) request(ctx context.Context, m message) error {
	var params map[string]json.RawMessage
	if len(m.Params) > 0 && json.Unmarshal(m.Params, &params) != nil {
		return r.refuse(m, codeInvalidParams, "the parameters are not an object")
	}
	var target string
	switch m.Method {
	case "textDocument/hover", "textDocument/definition", "textDocument/typeDefinition", "textDocument/implementation", "textDocument/references",
		"textDocument/documentHighlight", "textDocument/documentSymbol", "textDocument/prepareCallHierarchy":
		target = "textDocument"
	case "callHierarchy/incomingCalls", "callHierarchy/outgoingCalls":
		target = "item"
	case "workspace/symbol":
	default:
		return r.refuse(m, codeMethodNotFound, "goplsd does not route "+m.Method+" between checkouts")
	}
	c := &call{key: string(m.ID), id: m.ID, method: m.Method, params: m.Params}
	var s *session
	var err error
	if target == "" {
		s, err = r.latest(ctx)
	} else {
		c.path, err = rewriteURI(params, target)
		if err != nil {
			return r.refuse(m, codeInvalidParams, err.Error())
		}
		if c.params, err = json.Marshal(params); err != nil {
			return err
		}
		s, _, err = r.sessionFor(ctx, filepath.Dir(c.path))
	}
	if err != nil {
		return r.refuse(m, codeInternal, explain(err))
	}
	r.mu.Lock()
	claimed := r.claimLocked(m)
	if claimed {
		c.session = s
		r.calls[c.key] = c
	}
	r.mu.Unlock()
	if claimed && !s.add(event{call: c}) {
		return r.finish(c, nil, &wireError{Code: codeInternal, Message: explain(errEnded)})
	}
	return nil
}

var errEnded = errors.New("the Go session ended, repeat the request")

// latest is the project that the client works in. workspace/symbol names none.
func (r *Router) latest(ctx context.Context) (*session, error) {
	r.mu.Lock()
	s := r.recent
	r.mu.Unlock()
	if s != nil && s.use() {
		return s, nil
	}
	s, _, err := r.sessionFor(ctx, r.cwd)
	return s, err
}

// rewriteURI replaces the client's name of a file with its canonical one. The
// engine knows a project only under its canonical root.
func rewriteURI(params map[string]json.RawMessage, key string) (string, error) {
	var object map[string]json.RawMessage
	var uri string
	if json.Unmarshal(params[key], &object) != nil || json.Unmarshal(object["uri"], &uri) != nil {
		return "", errors.New("the request names no file")
	}
	path, err := canonicalFile(uri)
	if err != nil {
		return "", errors.New("the request needs a file URI")
	}
	if object["uri"], err = json.Marshal(watch.PathURI(path)); err != nil {
		return "", err
	}
	params[key], err = json.Marshal(object)
	return path, err
}

func canonicalFile(uri string) (string, error) {
	path, err := watch.URIPath(uri)
	if err != nil {
		return "", err
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return path, nil // the directory is gone, so there is nothing to resolve
	}
	return filepath.Join(dir, filepath.Base(path)), nil
}

// sessionFor returns the session of the project that owns a directory. The
// root is empty if the project is unknown.
func (r *Router) sessionFor(ctx context.Context, dir string) (*session, string, error) {
	marker := markerDir(dir)
	r.mu.Lock()
	root := r.roots[marker]
	r.mu.Unlock()
	if root == "" {
		locate, cancel := context.WithTimeout(r.lookups, locateTime)
		defer cancel()
		var err error
		if root, err = r.locate(locate, dir); err != nil {
			return nil, "", err
		}
		r.mu.Lock()
		r.roots[marker] = root
		r.mu.Unlock()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.sessions[root]; s != nil && s.use() {
		r.recent = s
		return s, root, nil
	}
	if f, ok := r.failures[root]; ok && time.Since(f.at) < failureMemory {
		return nil, root, f.err
	}
	if len(r.sessions) >= maxSessions {
		r.closeOldestLocked()
	}
	s := newSession(ctx, r, root)
	r.sessions[root], r.recent = s, s
	r.workers.Go(s.run)
	return s, root, nil
}

func (r *Router) locate(ctx context.Context, dir string) (string, error) {
	for started := time.Now(); ; {
		root, err := r.host.Locate(ctx, dir)
		if !errors.Is(err, ErrUnavailable) || time.Since(started) >= holdTime || !pause(ctx, retryDelay) {
			return root, err
		}
	}
}

func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// markerDir is the nearest directory that can start another project. All
// directories below it belong to the same one.
func markerDir(dir string) string {
	for current := dir; ; current = filepath.Dir(current) {
		for _, name := range []string{"go.mod", "go.work", ".git"} {
			if _, err := os.Lstat(filepath.Join(current, name)); err == nil {
				return current
			}
		}
		if current == filepath.Dir(current) {
			return dir
		}
	}
}

func (r *Router) closeOldestLocked() {
	var oldest *session
	for _, s := range r.sessions {
		if oldest == nil || s.lastUse().Before(oldest.lastUse()) {
			oldest = s
		}
	}
	oldest.cancel()
	delete(r.sessions, oldest.root)
}

// tidy closes sessions that nobody uses and those of removed checkouts.
func (r *Router) tidy() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for root, s := range r.sessions {
		_, err := os.Lstat(root)
		removed := errors.Is(err, os.ErrNotExist)
		if !removed && time.Since(s.lastUse()) < idleTime {
			continue
		}
		s.cancel()
		delete(r.sessions, root)
		if removed {
			r.forgetLocked(root)
		}
	}
}

func (r *Router) forgetLocked(root string) {
	for marker, owner := range r.roots {
		if owner == root {
			delete(r.roots, marker)
		}
	}
	for path := range r.opened {
		if watch.Within(root, path) {
			delete(r.opened, path)
		}
	}
	delete(r.failures, root)
	delete(r.warned, root)
}

// drop takes a session out of use. It must come before the session refuses
// events, or the next event would load a broken project again.
func (r *Router) drop(s *session, cause error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sessions[s.root] == s {
		delete(r.sessions, s.root)
	}
	if r.recent == s {
		r.recent = nil
	}
	if cause != nil {
		r.failures[s.root] = failure{err: cause, at: time.Now()}
	}
}

// abandon answers the calls of a session that takes no more events.
func (r *Router) abandon(s *session, cause error) {
	r.mu.Lock()
	var open []*call
	for _, c := range r.calls {
		if c.session == s {
			open = append(open, c)
		}
	}
	r.mu.Unlock()
	if cause == nil {
		cause = errEnded
	}
	for _, c := range open {
		if r.finish(c, nil, &wireError{Code: codeInternal, Message: explain(cause)}) != nil {
			return // the client is gone
		}
	}
}

// finish answers a call unless it was answered already.
func (r *Router) finish(c *call, result json.RawMessage, failed *wireError) error {
	r.mu.Lock()
	waiting := r.calls[c.key] == c
	if waiting {
		delete(r.calls, c.key)
	}
	r.mu.Unlock()
	if !waiting {
		return nil
	}
	if failed != nil {
		return r.send(message{ID: c.id, Error: failed})
	}
	if len(result) == 0 {
		result = json.RawMessage("null")
	}
	return r.send(message{ID: c.id, Result: result})
}

func (r *Router) cancel(ctx context.Context, raw json.RawMessage) error {
	var params struct {
		ID json.RawMessage `json:"id"`
	}
	if json.Unmarshal(raw, &params) != nil {
		return nil
	}
	canceled := &wireError{Code: codeRequestCancelled, Message: "the client canceled the request"}
	r.mu.Lock()
	_, queued := r.queued[string(params.ID)]
	delete(r.queued, string(params.ID))
	c := r.calls[string(params.ID)]
	var sent string
	if c != nil {
		sent = c.sent
	}
	r.mu.Unlock()
	switch {
	case queued:
		return r.send(message{ID: params.ID, Error: canceled})
	case c == nil:
		return nil
	case sent != "":
		c.session.cancelRequest(ctx, sent)
	}
	return r.finish(c, nil, canceled)
}

const diagnosticSource = "goplsd"

type diagnostics struct {
	URI         string            `json:"uri"`
	Diagnostics []json.RawMessage `json:"diagnostics"`
}

func (r *Router) publish(uri string, list []json.RawMessage) error {
	if list == nil {
		list = []json.RawMessage{}
	}
	params, err := json.Marshal(diagnostics{URI: uri, Diagnostics: list})
	if err != nil {
		return err
	}
	return r.send(message{Method: "textDocument/publishDiagnostics", Params: params})
}

// warn shows on an edited file that nobody checks it. Without the warning an
// agent would take the silence for a clean build. One file per project is
// enough.
func (r *Router) warn(root, path string, cause error) error {
	key := root
	if key == "" {
		key = markerDir(filepath.Dir(path))
	}
	r.mu.Lock()
	uri := r.opened[path]
	shown := len(r.warned[key]) > 0
	if !shown {
		r.warned[key] = append(r.warned[key], uri)
	}
	r.mu.Unlock()
	if shown || uri == "" {
		return nil
	}
	text, err := json.Marshal("goplsd does not check this project: " + explain(cause))
	if err != nil {
		return err
	}
	return r.publish(uri, []json.RawMessage{json.RawMessage(
		`{"range":{"start":{"line":0,"character":0},"end":{"line":0,"character":1}},"severity":2,"source":"` + diagnosticSource + `","message":` + string(text) + `}`)})
}

// ready removes the warnings of a project that works again.
func (r *Router) ready(root string) error {
	r.mu.Lock()
	files := r.warned[root]
	delete(r.warned, root)
	delete(r.failures, root)
	r.mu.Unlock()
	for _, uri := range files {
		if err := r.publish(uri, nil); err != nil {
			return err
		}
	}
	return nil
}

func explain(err error) string {
	text := err.Error()
	if errors.Is(err, ErrUnavailable) {
		return ErrUnavailable.Error()
	}
	if known := failureOf(err); known.Code != "" {
		text = known.Message + ". " + contract.Remediation(known.Code)
	}
	if len(text) > 500 {
		text = strings.ToValidUTF8(text[:500], "") + "..."
	}
	return text
}
