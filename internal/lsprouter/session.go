package lsprouter

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/lspwire"
	"github.com/go-extras/goplsd/internal/watch"
)

const (
	maxDocuments    = 64
	maxQueue        = 1024
	maxQueuedBytes  = 64 << 20
	maxFile         = 4 << 20
	maxOpenAttempts = 5
	openTime        = 3 * time.Minute
	retryDelay      = time.Second
	diskInterval    = time.Second
)

// An event changes one document or asks one question. A session handles its
// events in the order of the client.
type event struct {
	path, language string
	text           *string
	saved, closed  bool
	call           *call
}

func (e event) size() int {
	size := 0
	if e.text != nil {
		size += len(*e.text)
	}
	if e.call != nil {
		size += len(e.call.params)
	}
	return size
}

type document struct {
	uri     string
	version int
	text    string
	// follow is set once the client has saved the file. From then on the disk
	// has the newer text: agents also edit files with other tools.
	follow bool
	size   int64
	time   time.Time
	used   time.Time
}

// A session is one connection to the editor session of one project.
type session struct {
	router *Router
	root   string
	ctx    context.Context
	cancel context.CancelFunc
	wake   chan struct{}

	mu     sync.Mutex
	queue  []event
	queued int
	over   bool
	used   time.Time

	writeMu sync.Mutex
	conn    net.Conn

	nextID    int
	documents map[string]*document
	shown     map[string]bool // files outside the client's own set with a visible error
}

func newSession(ctx context.Context, router *Router, root string) *session {
	ctx, cancel := context.WithCancel(ctx)
	return &session{
		router: router, root: root, ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1), used: time.Now(),
		documents: make(map[string]*document), shown: make(map[string]bool),
	}
}

// use reports whether the session still takes events.
func (s *session) use() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.over || s.ctx.Err() != nil {
		return false
	}
	s.used = time.Now()
	return true
}

func (s *session) lastUse() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used
}

// add queues an event. It returns false if the session has ended.
func (s *session) add(e event) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.over {
		return false
	}
	if len(s.queue) >= maxQueue || s.queued+e.size() > maxQueuedBytes {
		// The next event starts a new session.
		s.cancel()
		return false
	}
	s.queue = append(s.queue, e)
	s.queued += e.size()
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return true
}

func (s *session) take() []event {
	s.mu.Lock()
	defer s.mu.Unlock()
	queue := s.queue
	s.queue, s.queued = nil, 0
	return queue
}

func (s *session) run() {
	cause := s.serve()
	s.router.drop(s, cause)
	s.cancel()
	s.mu.Lock()
	s.over = true
	queue := s.queue
	s.queue, s.queued = nil, 0
	s.mu.Unlock()
	s.router.abandon(s, cause)
	if cause != nil {
		for _, e := range queue {
			if e.call == nil && !e.closed && s.router.warn(s.root, e.path, cause) != nil {
				return
			}
		}
	}
	if _, err := os.Lstat(s.root); errors.Is(err, fs.ErrNotExist) {
		for path := range s.shown {
			if s.router.publish(watch.PathURI(path), nil) != nil {
				return
			}
		}
	}
}

// serve returns why the project cannot be checked. A session that ends for
// another reason returns nil, and the next event starts a new one.
func (s *session) serve() error {
	reader, err := s.connect()
	if err != nil {
		if s.ctx.Err() != nil {
			return nil
		}
		return err
	}
	read := make(chan struct{})
	go func() {
		defer close(read)
		s.read(reader)
	}()
	defer func() {
		s.disconnect()
		<-read
	}()
	if s.router.ready(s.root) != nil {
		return nil
	}
	disk := time.NewTicker(diskInterval)
	defer disk.Stop()
	for {
		for _, e := range s.take() {
			if s.apply(e) != nil {
				return nil
			}
		}
		select {
		case <-s.ctx.Done():
			return nil
		case <-read:
			return nil
		case <-s.wake:
		case <-disk.C:
			if s.followDisk() != nil {
				return nil
			}
		}
	}
}

func (s *session) disconnect() {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.conn != nil {
		s.router.closed(s.conn.Close())
	}
}

// connect opens the editor session. The service gives one load two minutes.
// The next attempt continues from its caches.
func (s *session) connect() (*bufio.Reader, error) {
	for attempt := 1; ; attempt++ {
		reader, err := s.open()
		if err == nil || s.ctx.Err() != nil || attempt == maxOpenAttempts || !transient(err) {
			return reader, err
		}
		select {
		case <-s.ctx.Done():
			return nil, s.ctx.Err()
		case <-time.After(retryDelay):
		}
	}
}

func failureOf(err error) contract.Failure {
	if typed, ok := errors.AsType[*contract.Error](err); ok {
		return typed.Data()
	}
	var data contract.Failure
	if wire, ok := errors.AsType[*wireError](err); ok && json.Unmarshal(wire.Data, &data) == nil {
		return data
	}
	return contract.Failure{}
}

func transient(err error) bool {
	code := failureOf(err).Code
	return code == contract.CodeTimeout || code == contract.CodeOverloaded || code == contract.CodeNotReady
}

func (s *session) open() (*bufio.Reader, error) {
	ctx, cancel := context.WithTimeout(s.ctx, openTime)
	defer cancel()
	conn, reader, err := s.router.host.Open(ctx, s.root)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { s.router.closed(conn.Close()) })
	defer stop()
	s.writeMu.Lock()
	s.conn = conn
	s.writeMu.Unlock()
	if err := s.initialize(ctx, reader); err != nil {
		s.disconnect()
		return nil, err
	}
	if !stop() {
		return nil, ctx.Err()
	}
	context.AfterFunc(s.ctx, func() { s.router.closed(conn.Close()) })
	return reader, nil
}

func (s *session) initialize(ctx context.Context, reader *bufio.Reader) error {
	params, err := s.initializeParams()
	if err != nil {
		return err
	}
	s.nextID++
	id := strconv.Itoa(s.nextID)
	if err := s.write(ctx, message{ID: json.RawMessage(id), Method: "initialize", Params: params}); err != nil {
		return err
	}
	for {
		raw, err := lspwire.Read(reader)
		if err != nil {
			return errors.Join(ctx.Err(), err)
		}
		var m message
		if err := json.Unmarshal(raw, &m); err != nil {
			return err
		}
		if m.Method != "" || string(m.ID) != id {
			continue
		}
		if m.Error != nil {
			return m.Error
		}
		return s.write(ctx, message{Method: "initialized", Params: json.RawMessage("{}")})
	}
}

// initializeParams repeats the client's request for this root. The router
// answers for the client, so the engine may not use features that need it.
func (s *session) initializeParams() (json.RawMessage, error) {
	params := make(map[string]any)
	s.router.mu.Lock()
	for name, raw := range s.router.client {
		params[name] = raw
	}
	s.router.mu.Unlock()
	uri := watch.PathURI(s.root)
	delete(params, "rootPath")
	delete(params, "workDoneToken")
	params["rootUri"] = uri
	params["workspaceFolders"] = []map[string]string{{"uri": uri, "name": filepath.Base(s.root)}}
	capabilities := make(map[string]any)
	if raw, ok := params["capabilities"].(json.RawMessage); ok {
		if err := json.Unmarshal(raw, &capabilities); err != nil || capabilities == nil {
			capabilities = make(map[string]any)
		}
	}
	delete(capabilities, "window")
	delete(capabilities, "workspace")
	params["capabilities"] = capabilities
	return json.Marshal(params)
}

func (s *session) write(ctx context.Context, m message) error {
	m.JSONRPC = "2.0"
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return lspwire.Write(ctx, s.conn, raw)
}

func (s *session) notify(method string, params any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return s.write(s.ctx, message{Method: method, Params: raw})
}

func (s *session) apply(e event) error {
	switch {
	case e.call != nil:
		return s.ask(e.call)
	case e.closed:
		return s.closeDocument(e.path)
	case e.text != nil:
		return s.setText(e.path, e.language, *e.text)
	case e.saved:
		d := s.documents[e.path]
		if d == nil {
			// The text went to an earlier session.
			text, _, err := readFile(e.path)
			if err != nil {
				return nil
			}
			if err := s.setText(e.path, e.language, text); err != nil {
				return err
			}
			d = s.documents[e.path]
		}
		d.follow, d.time = true, time.Time{}
		return s.notify("textDocument/didSave", named(d.uri))
	default:
		return nil
	}
}

func named(uri string) any {
	return map[string]any{"textDocument": map[string]string{"uri": uri}}
}

func (s *session) setText(path, language, text string) error {
	now := time.Now()
	if d := s.documents[path]; d != nil {
		d.used = now
		if d.text == text {
			return nil
		}
		d.version++
		d.text = text
		return s.notify("textDocument/didChange", map[string]any{
			"textDocument":   map[string]any{"uri": d.uri, "version": d.version},
			"contentChanges": []map[string]string{{"text": text}},
		})
	}
	if len(s.documents) >= maxDocuments {
		var oldest string
		for name, d := range s.documents {
			if oldest == "" || d.used.Before(s.documents[oldest].used) {
				oldest = name
			}
		}
		if err := s.closeDocument(oldest); err != nil {
			return err
		}
	}
	if language == "" {
		language = "go"
	}
	d := &document{uri: watch.PathURI(path), version: 1, text: text, used: now}
	s.documents[path] = d
	return s.notify("textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{"uri": d.uri, "languageId": language, "version": d.version, "text": text},
	})
}

func (s *session) closeDocument(path string) error {
	d := s.documents[path]
	if d == nil {
		return nil
	}
	delete(s.documents, path)
	return s.notify("textDocument/didClose", named(d.uri))
}

// followDisk gives the engine the current text of saved files. An open
// document hides the file, and a shell command or another agent may have
// changed it since.
func (s *session) followDisk() error {
	for path, d := range s.documents {
		if !d.follow {
			continue
		}
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			if err := s.closeDocument(path); err != nil {
				return err
			}
			continue
		}
		if err != nil || info.Size() == d.size && info.ModTime().Equal(d.time) {
			continue
		}
		text, info, err := readFile(path)
		if err != nil {
			continue
		}
		d.size, d.time = info.Size(), info.ModTime()
		if text == d.text {
			continue
		}
		if err := s.setText(path, "", text); err != nil {
			return err
		}
		if err := s.notify("textDocument/didSave", named(d.uri)); err != nil {
			return err
		}
	}
	return nil
}

func readFile(path string) (string, fs.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxFile {
		return "", nil, errors.New("not a regular file of ordinary size")
	}
	// #nosec G304 G703 -- The client has already sent this file's text.
	data, err := os.ReadFile(path)
	return string(data), info, err
}

func (s *session) ask(c *call) error {
	s.nextID++
	id := strconv.Itoa(s.nextID)
	s.router.mu.Lock()
	waiting := s.router.calls[c.key] == c
	if waiting {
		c.sent = id
	}
	s.router.mu.Unlock()
	if !waiting {
		return nil
	}
	return s.write(s.ctx, message{ID: json.RawMessage(id), Method: c.method, Params: c.params})
}

func (s *session) cancelRequest(ctx context.Context, sent string) error {
	params, err := json.Marshal(map[string]json.RawMessage{"id": json.RawMessage(sent)})
	if err != nil {
		return err
	}
	return s.write(ctx, message{Method: "$/cancelRequest", Params: params})
}

// read handles what the engine sends until the connection ends.
func (s *session) read(reader *bufio.Reader) {
	for {
		raw, err := lspwire.Read(reader)
		if err != nil {
			return
		}
		var m message
		if json.Unmarshal(raw, &m) != nil {
			return
		}
		switch {
		case m.Method == "":
			err = s.answer(m)
		case len(m.ID) > 0:
			// The client was told about no such feature.
			err = s.write(s.ctx, message{ID: m.ID, Error: &wireError{Code: codeMethodNotFound, Message: "not supported by the router"}})
		case m.Method == "textDocument/publishDiagnostics":
			err = s.diagnose(m.Params)
		}
		if err != nil {
			return
		}
	}
}

func (s *session) answer(m message) error {
	var asked *call
	s.router.mu.Lock()
	for _, c := range s.router.calls {
		if c.session == s && c.sent == string(m.ID) {
			asked = c
		}
	}
	s.router.mu.Unlock()
	if asked == nil {
		return nil // canceled
	}
	return s.router.finish(asked, m.Result, m.Error)
}

// diagnose passes everything about the files that the client works on. From
// other files it passes errors only: an edit can break its callers, but an
// agent has not asked for the hints of a whole project.
func (s *session) diagnose(raw json.RawMessage) error {
	var params diagnostics
	if json.Unmarshal(raw, &params) != nil {
		return nil
	}
	path, err := watch.URIPath(params.URI)
	if err != nil {
		return nil
	}
	s.router.mu.Lock()
	uri := s.router.opened[path]
	s.router.mu.Unlock()
	if uri != "" {
		return s.router.publish(uri, params.Diagnostics)
	}
	var failed []json.RawMessage
	for _, item := range params.Diagnostics {
		var d struct {
			Severity int `json:"severity"`
		}
		if json.Unmarshal(item, &d) == nil && d.Severity == 1 {
			failed = append(failed, item)
		}
	}
	if len(failed) == 0 && !s.shown[path] {
		return nil
	}
	s.shown[path] = len(failed) > 0
	return s.router.publish(params.URI, failed)
}
