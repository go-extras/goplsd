package lsprouter

import (
	"bufio"
	"context"
	"crypto/sha256"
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
	// holdTime is how long the router waits for a service that cannot be
	// reached. An update takes a few seconds.
	holdTime = 20 * time.Second
	// maxLosses limits the connections that end soon after each other.
	maxLosses = 3
	lossTime  = time.Minute
	// stopGrace is the time between a request that a stopping service cancels
	// and the end of the connection.
	stopGrace = 2 * time.Second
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
	uri      string
	language string
	version  int
	text     string
	// follow is set once the client has saved the file. From then on the disk
	// has the newer text: agents also edit files with other tools.
	follow bool
	size   int64
	time   time.Time
	used   time.Time
}

// A session keeps the editor session of one project. It connects again if the
// service restarts.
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
	_, err := os.Lstat(s.root)
	removed := errors.Is(err, fs.ErrNotExist)
	if cause != nil && !removed {
		edited := make([]string, 0, len(queue)+1)
		for _, e := range queue {
			if e.call == nil && !e.closed {
				edited = append(edited, e.path)
			}
		}
		if path := s.latest(); path != "" {
			edited = append(edited, path)
		}
		for _, path := range edited {
			if s.router.warn(s.root, path, cause) != nil {
				return
			}
		}
	}
	if removed {
		if err := s.forget(); err != nil {
			return
		}
	}
}

// latest is the document that the client used last.
func (s *session) latest() string {
	var latest string
	for path, d := range s.documents {
		if latest == "" || d.used.After(s.documents[latest].used) {
			latest = path
		}
	}
	return latest
}

// serve returns why the project cannot be checked. A session that ends for
// another reason returns nil, and the next event starts a new one.
func (s *session) serve() error {
	var losses int
	for {
		reader, err := s.connect()
		connected := time.Now()
		if err == nil {
			s.work(reader)
		}
		if s.ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		if time.Since(connected) >= lossTime {
			losses = 0
		}
		if losses++; losses >= maxLosses {
			return errLost
		}
		// A project that nobody works in is loaded again with its next event.
		if !s.askAgain() && time.Since(s.lastUse()) >= lossTime {
			select {
			case <-s.ctx.Done():
				return nil
			case <-s.wake:
			}
		}
	}
}

var errLost = errors.New("the connection to the goplsd service ended several times in a row. Run goplsd doctor")

// forget takes back the errors in other files. A new editor session reports
// the ones that are left.
func (s *session) forget() error {
	for path, visible := range s.shown {
		if !visible {
			continue
		}
		if err := s.router.publish(watch.PathURI(path), nil); err != nil {
			return err
		}
	}
	clear(s.shown)
	return nil
}

// resume opens the client's files in a new editor session. The service may
// have stopped before it checked them.
func (s *session) resume() error {
	for path, d := range s.documents {
		if d.follow {
			text, state := d.disk(path)
			if state != diskSame {
				s.bind(path, d.text)
			}
			switch state {
			case diskGone:
				delete(s.documents, path)
				continue
			case diskChanged:
				d.text = text
			}
		}
		d.version = 1
		if err := s.open(d); err != nil {
			return err
		}
		if d.follow {
			if err := s.notify("textDocument/didSave", named(d.uri)); err != nil {
				return err
			}
		}
	}
	return nil
}

// bind ties the queued requests about a file to the text that the client had
// when it sent them. The next event for the file brings another text.
func (s *session) bind(path, text string) {
	known := revisionOf(text)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.queue {
		switch {
		case e.call == nil && e.path == path:
			return
		case e.call != nil && e.call.path == path && e.call.revision == nil:
			e.call.revision = &known
		}
	}
}

// askAgain queues the requests that the lost connection did not answer. They
// only read, so the service may see them twice. It reports whether any event
// waits for the next connection.
func (s *session) askAgain() bool {
	var again []event
	s.router.mu.Lock()
	for _, c := range s.router.calls {
		if c.session == s && c.sent != "" {
			c.sent, c.givenUp = "", time.Time{}
			again = append(again, event{call: c})
		}
	}
	s.router.mu.Unlock()
	return s.putBack(again) > 0
}

// putBack queues events before all others. It returns the length of the queue.
func (s *session) putBack(events []event) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range events {
		s.queued += e.size()
	}
	s.queue = append(events, s.queue...)
	return len(s.queue)
}

// work handles events until the connection ends.
func (s *session) work(reader *bufio.Reader) {
	defer s.disconnect()
	if s.router.ready(s.root) != nil || s.forget() != nil {
		return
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
	if s.resume() != nil {
		return
	}
	disk := time.NewTicker(diskInterval)
	defer disk.Stop()
	for {
		events := s.take()
		for i, e := range events {
			if s.apply(e) == nil {
				continue
			}
			if e.call != nil {
				i++ // askAgain finds it
			}
			s.putBack(events[i:])
			return
		}
		select {
		case <-s.ctx.Done():
			return
		case <-read:
			return
		case <-s.wake:
		case <-disk.C:
			if s.followDisk() != nil || s.settle() != nil {
				return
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
// The next attempt continues from its caches. A service that is about to stop
// refuses at once, so a number of refusals alone does not end the attempts.
func (s *session) connect() (*bufio.Reader, error) {
	first, refused := time.Now(), 0
	started := first
	for {
		reader, err := s.dial()
		switch {
		case err == nil || s.ctx.Err() != nil:
			return reader, err
		case errors.Is(err, ErrUnavailable):
			if time.Since(started) >= holdTime {
				return nil, err
			}
		case transient(err):
			if refused++; refused >= maxOpenAttempts && time.Since(first) >= holdTime {
				return nil, err
			}
			started = time.Now()
		default:
			return nil, err
		}
		if !pause(s.ctx, retryDelay) {
			return nil, s.ctx.Err()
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

// errStopped tells that the service ended while it loaded the project.
var errStopped = errors.New("the goplsd service ended while it loaded the project")

func transient(err error) bool {
	if errors.Is(err, errStopped) {
		return true
	}
	code := failureOf(err).Code
	return code == contract.CodeTimeout || code == contract.CodeOverloaded || code == contract.CodeNotReady
}

func (s *session) dial() (*bufio.Reader, error) {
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
			return errors.Join(ctx.Err(), errStopped, err)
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
	d := &document{uri: watch.PathURI(path), language: language, version: 1, text: text, used: now}
	s.documents[path] = d
	return s.open(d)
}

func (s *session) open(d *document) error {
	return s.notify("textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{"uri": d.uri, "languageId": d.language, "version": d.version, "text": d.text},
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
		text, state := d.disk(path)
		if state == diskGone {
			if err := s.closeDocument(path); err != nil {
				return err
			}
		}
		if state != diskChanged {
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

type diskState int

const (
	diskSame diskState = iota
	diskChanged
	diskGone
)

// disk compares a saved file with the text that the engine has. It returns the
// text of a changed file. A file that cannot be read counts as unchanged.
func (d *document) disk(path string) (string, diskState) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", diskGone
	}
	if err != nil || info.Size() == d.size && info.ModTime().Equal(d.time) {
		return "", diskSame
	}
	text, info, err := readFile(path)
	if err != nil {
		return "", diskSame
	}
	d.size, d.time = info.Size(), info.ModTime()
	if text == d.text {
		return "", diskSame
	}
	return text, diskChanged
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

// A revision identifies one text of a file. A request can wait for long, so it
// must not keep the text itself.
type revision struct {
	exists bool
	digest [sha256.Size]byte
}

func revisionOf(text string) revision {
	return revision{exists: true, digest: sha256.Sum256([]byte(text))}
}

// revision returns what the engine has for a file: the text of the open
// document, or the file on disk.
func (s *session) revision(path string) revision {
	if d := s.documents[path]; d != nil {
		return revisionOf(d.text)
	}
	text, _, err := readFile(path)
	if err != nil {
		return revision{}
	}
	return revisionOf(text)
}

// ask sends a request, or sends it again to a new connection. The positions in
// it belong to one text of the file, so a changed file ends the request.
func (s *session) ask(c *call) error {
	if c.path != "" {
		now := s.revision(c.path)
		if c.revision == nil {
			c.revision = &now
		}
		if *c.revision != now {
			return s.router.finish(c, nil, &wireError{Code: codeContentModified, Message: errChanged.Error()})
		}
	}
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

// cancelRequest closes a connection that does not take the cancellation. The
// session sees that and connects again.
func (s *session) cancelRequest(ctx context.Context, sent string) {
	raw := []byte(`{"jsonrpc":"2.0","method":"$/cancelRequest","params":{"id":` + sent + `}}`)
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if lspwire.Write(ctx, s.conn, raw) != nil {
		s.router.closed(s.conn.Close())
	}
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
	if asked != nil && m.Error != nil && m.Error.Code == codeRequestCancelled {
		// The client did not cancel it, or the call would be gone.
		asked.givenUp = time.Now()
		asked = nil
	}
	s.router.mu.Unlock()
	if asked == nil {
		return nil // canceled
	}
	return s.router.finish(asked, m.Result, m.Error)
}

// settle answers the requests that the service gave up without stopping.
func (s *session) settle() error {
	var left []*call
	s.router.mu.Lock()
	for _, c := range s.router.calls {
		if c.session == s && !c.givenUp.IsZero() && time.Since(c.givenUp) >= stopGrace {
			left = append(left, c)
		}
	}
	s.router.mu.Unlock()
	for _, c := range left {
		if err := s.router.finish(c, nil, &wireError{Code: codeInternal, Message: explain(errGivenUp)}); err != nil {
			return err
		}
	}
	return nil
}

var errChanged = errors.New("the file changed while the goplsd service restarted, repeat the request")

var errGivenUp = errors.New("the goplsd service gave up the request, repeat it")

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
