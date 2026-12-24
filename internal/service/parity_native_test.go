package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/editguard"
	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/lspwire"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/parity"
	"github.com/go-extras/goplsd/internal/project"
)

// The baseline workspace gives every frozen LSP method, command, fix, code
// action kind and inlay hint a position where the qualified backend answers.
// Each fragment that a case locates is unique in its file.
var baselineFiles = map[string]string{
	"go.mod": "module example.com/editorfixture\n\ngo 1.26.11\n",
	// A file of the nested module opens a second view, which changes the
	// backend's watch registration.
	"nested/go.mod":    "module example.com/nested\n\ngo 1.26.11\n",
	"nested/nested.go": "package nested\n\nfunc Nested() {}\n",
	"shapes.go": `package fixture

import (
	"fmt"
	"os"
	"strings"
)

// Shape has an area.
type Shape interface {
	Area() int
}

// Square is a Shape.
type Square struct {
	Side  int
	Label string ` + "`json:\"label\"`" + `
}

// Area returns the area of the square.
func (s Square) Area() int { return s.Side * s.Side }

// Perimeter returns the perimeter of the square.
func (s Square) Perimeter() int {
	p := s.Side * 4
	return p
}

// Color is a small enum.
type Color int

const (
	Red Color = iota
	Green
)

// Circle has no methods yet.
type Circle struct{}

// Describe formats a shape.
func Describe(shape Shape, name string, verbose bool) string {
	area := Measure(shape)
	if area > 10 {
		return fmt.Sprint(area)
	} else {
		area++
	}
	label := strings.ToUpper(name)
	return label + fmt.Sprint(area, verbose)
}

// Measure returns the area of a shape.
func Measure(m Shape) int { return m.Area() }

// Paint names a color.
func Paint(c Color) string {
	switch c {
	}
	return "unknown"
}

// NewSquare returns an empty square.
func NewSquare() Square {
	return Square{}
}

// Total sums some areas.
func Total() int {
	sum := 0
	for _, sq := range []Square{Square{Side: 1}, Square{Side: 2}} {
		sum += sq.Area()
	}
	return sum + (2 + 3) + (2 + 3)
}

// Greeting returns a greeting.
func Greeting() string { return "hello" }

// Sum adds two numbers.
func Sum(a, b int) int { return a + b }

var _ = Sum(1, 2)

var _ = Sum(
	3,
	4,
)

func ignore(x int, unusedParam string) int { return x }

var _ = ignore(1, "")

// Pair has two fields.
type Pair struct {
	Left, Right int
}

var pair = Pair{1, 2}

var pairs = []Pair{{3, 4}}

// Largest returns the larger value.
func Largest[T int | float64](a, b T) T {
	if a > b {
		return a
	}
	return b
}

var largest = Largest(1, 2)

// Cleanup discards an error.
func Cleanup() {
	os.Remove("baseline-missing-file")
}
`,
	"imports.go": "package fixture\n\nimport (\n\t\"strings\"\n\t\"fmt\"\n)\n\nvar _ = fmt.Sprint(strings.ToLower(\"X\"))\n",
	"dot.go":     "package fixture\n\nimport . \"errors\"\n\nvar errFixture = New(\"fixture\")\n",
	"format.go":  "package fixture\n\nfunc   Unformatted( )int{return 1}\n",
	"broken/broken.go": `package broken

type Speaker interface {
	Speak() string
}

type Dog struct{}

var _ Speaker = Dog{}

func Use(d Dog) int {
	d.Bark()
	return missingValue
}
`,
}

type baselinePosition struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

type baselineRange struct {
	Start baselinePosition `json:"start"`
	End   baselinePosition `json:"end"`
}

// at returns the position of fragment's first character plus offset in the
// baseline file. The fixture is ASCII, so bytes and UTF-16 units agree.
func at(t *testing.T, file, fragment string, offset int) baselinePosition {
	t.Helper()
	text := baselineFiles[file]
	index := strings.Index(text, fragment)
	if index < 0 || strings.Count(text, fragment) != 1 {
		t.Fatalf("fragment %q is not unique in %s", fragment, file)
	}
	index += offset
	line := strings.Count(text[:index], "\n")
	return baselinePosition{Line: line, Character: index - strings.LastIndex(text[:index], "\n") - 1}
}

func span(t *testing.T, file, fragment string) baselineRange {
	t.Helper()
	return baselineRange{Start: at(t, file, fragment, 0), End: at(t, file, fragment, len(fragment))}
}

func wholeFile(file string) baselineRange {
	return baselineRange{End: baselinePosition{Line: strings.Count(baselineFiles[file], "\n")}}
}

// baselineConnection records every frame that the editor reads, so the
// harness can inspect server requests and notifications that the keeper
// answers or drops.
type baselineConnection struct {
	net.Conn
	mu       sync.Mutex
	received bytes.Buffer
}

// Write answers workspace/applyEdit as an editor that accepts the proposal.
// The keeper declines every edit; this connection turns its reply into an
// acceptance without changing any buffer or file, so the backend proceeds
// as with a real editor (for example, add_test then shows the new test).
func (c *baselineConnection) Write(data []byte) (int, error) {
	if accepted, ok := acceptedEdit(data); ok {
		if _, err := c.Conn.Write(accepted); err != nil {
			return 0, err
		}
		return len(data), nil
	}
	return c.Conn.Write(data)
}

func acceptedEdit(frame []byte) ([]byte, bool) {
	header, body, ok := bytes.Cut(frame, []byte("\r\n\r\n"))
	if !ok || !bytes.HasPrefix(header, []byte("Content-Length: ")) {
		return nil, false
	}
	var reply struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  struct {
			Applied       *bool  `json:"applied"`
			FailureReason string `json:"failureReason"`
		} `json:"result"`
	}
	if json.Unmarshal(body, &reply) != nil || len(reply.ID) == 0 || reply.Result.Applied == nil ||
		*reply.Result.Applied || !strings.Contains(reply.Result.FailureReason, "does not apply edits") {
		return nil, false
	}
	accepted, err := json.Marshal(map[string]any{"jsonrpc": reply.JSONRPC, "id": reply.ID, "result": map[string]any{"applied": true}})
	if err != nil {
		return nil, false
	}
	return append(fmt.Appendf(nil, "Content-Length: %d\r\n\r\n", len(accepted)), accepted...), true
}

func (c *baselineConnection) Read(data []byte) (int, error) {
	n, err := c.Conn.Read(data)
	c.mu.Lock()
	c.received.Write(data[:n])
	c.mu.Unlock()
	return n, err
}

type baselineMessage struct {
	Method string          `json:"method"`
	ID     json.RawMessage `json:"id"`
	Params json.RawMessage `json:"params"`
}

func (c *baselineConnection) messages(t *testing.T) []baselineMessage {
	t.Helper()
	c.mu.Lock()
	reader := bufio.NewReader(bytes.NewReader(bytes.Clone(c.received.Bytes())))
	c.mu.Unlock()
	var messages []baselineMessage
	for {
		// The recorded stream may end inside a frame the keeper still reads.
		body, err := lspwire.Read(reader)
		if err != nil {
			return messages
		}
		var message baselineMessage
		qt.New(t).Assert(json.Unmarshal(body, &message), qt.IsNil)
		if message.Method != "" {
			messages = append(messages, message)
		}
	}
}

// awaitMessage waits up to a minute until the server has sent method and
// accept, if supplied, matches one of its messages.
func (c *baselineConnection) awaitMessage(t *testing.T, ctx context.Context, method string, accept func(json.RawMessage) bool) json.RawMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		for _, message := range c.messages(t) {
			if message.Method == method && (accept == nil || accept(message.Params)) {
				return message.Params
			}
		}
		select {
		case <-ctx.Done():
			counts := make(map[string]int)
			for _, message := range c.messages(t) {
				counts[message.Method]++
			}
			t.Fatalf("the server did not send %s; it sent %v", method, counts)
		case <-ticker.C:
		}
	}
}

// acceptingWatcher accepts every watch registration and watches nothing.
// The harness reports file changes itself.
type acceptingWatcher struct{}

func (acceptingWatcher) Register(string, json.RawMessage) error { return nil }
func (acceptingWatcher) Unregister(string) error                { return nil }

type baselineEditor struct {
	client     *keeper.Client
	connection *baselineConnection
	root       string
	initialize json.RawMessage
	recording  *baselineRecording
}

// baselineRecording keeps every harness result, keyed by subtest and
// request, with the fixture's root replaced, so that two backends' runs can
// be compared.
type baselineRecording struct {
	mu      sync.Mutex
	prefix  string
	root    []string
	entries map[string][]string
}

func (r *baselineRecording) add(t *testing.T, request string, result []byte) {
	if r == nil {
		return
	}
	text := string(result)
	for _, root := range r.root {
		text = strings.ReplaceAll(text, root, "$ROOT")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entries == nil {
		r.entries = make(map[string][]string)
	}
	key := strings.TrimPrefix(t.Name(), r.prefix) + " " + request
	r.entries[key] = append(r.entries[key], text)
}

// setRoot records the spellings of root that results may contain, and the
// test that runs the harness, whose name the keys omit.
func (r *baselineRecording) setRoot(t *testing.T, root string) {
	if r == nil {
		return
	}
	r.prefix = t.Name()
	spellings := []string{keeper.FileURI(root), root, filepath.ToSlash(root)}
	if canonical, err := project.CanonicalPath(root); err == nil {
		spellings = append(spellings, keeper.FileURI(canonical), canonical, filepath.ToSlash(canonical))
	}
	// Replace longer spellings first, so a URI is not half replaced.
	slices.SortFunc(spellings, func(a, b string) int { return len(b) - len(a) })
	r.mu.Lock()
	r.root = spellings
	r.mu.Unlock()
}

func (e *baselineEditor) uri(file string) string {
	return keeper.FileURI(filepath.Join(e.root, filepath.FromSlash(file)))
}

func (e *baselineEditor) document(file string) map[string]any {
	return map[string]any{"uri": e.uri(file)}
}

func (e *baselineEditor) call(t *testing.T, ctx context.Context, method string, params any) json.RawMessage {
	t.Helper()
	var result json.RawMessage
	err := e.client.Call(ctx, method, params, &result)
	qt.New(t).Assert(err, qt.IsNil, qt.Commentf("%s: %v", method, errors.Unwrap(err)))
	e.recording.add(t, method, result)
	return result
}

// poll is call without recording, for requests repeated until a state is
// observed.
func (e *baselineEditor) poll(t *testing.T, ctx context.Context, method string, params any) json.RawMessage {
	t.Helper()
	var result json.RawMessage
	err := e.client.Call(ctx, method, params, &result)
	qt.New(t).Assert(err, qt.IsNil, qt.Commentf("%s: %v", method, errors.Unwrap(err)))
	return result
}

func (e *baselineEditor) notify(t *testing.T, ctx context.Context, method string, params any) {
	t.Helper()
	qt.New(t).Assert(e.client.Notify(ctx, method, params), qt.IsNil)
}

// openBaselineEditor starts an editor session with the frozen client
// capabilities and initialization options of the baseline.
func openBaselineEditor(t *testing.T, ctx context.Context, f *editorFixture, initialize map[string]any, settings map[string]any) *baselineEditor {
	t.Helper()
	e, err := startBaselineEditor(t, ctx, f, initialize, settings)
	qt.New(t).Assert(err, qt.IsNil)
	return e
}

// startBaselineEditor initializes an editor session and returns the result
// of its initial workspace load.
func startBaselineEditor(t *testing.T, ctx context.Context, f *editorFixture, initialize map[string]any, settings map[string]any) (*baselineEditor, error) {
	t.Helper()
	c := qt.New(t)
	conn, err := Dial(ctx, f.runtimeDir)
	c.Assert(err, qt.IsNil)
	c.Assert(conn.SetDeadline(time.Now().Add(60*time.Second)), qt.IsNil)
	c.Assert(json.NewEncoder(conn).Encode(Request{Version: 1, Operation: "lsp", Selection: bridge.Selection{Root: f.root}, ClientName: "baseline editor"}), qt.IsNil)
	reader := bufio.NewReaderSize(conn, bridge.MaxFrame+1)
	line, err := reader.ReadBytes('\n')
	c.Assert(err, qt.IsNil)
	var ack Response
	c.Assert(json.Unmarshal(line, &ack), qt.IsNil)
	c.Assert(ack.Error, qt.IsNil)
	c.Assert(conn.SetDeadline(time.Time{}), qt.IsNil)
	recording := &baselineConnection{Conn: &bufferedConnection{Conn: conn, reader: reader}}
	// The keeper answers workspace/configuration with settings and accepts
	// watch registrations, as an editor does.
	client, err := keeper.New(recording, keeper.Options{Identity: contract.Identity{ContextID: "baseline-editor", BackendEpoch: 1}, Root: f.root,
		Settings: settings, Watcher: acceptingWatcher{}})
	c.Assert(err, qt.IsNil)
	ownFixtureCleanup(t, client.Abort)
	e := &baselineEditor{client: client, connection: recording, root: f.root}
	e.initialize = e.call(t, ctx, "initialize", map[string]any{
		"processId": os.Getpid(), "clientInfo": map[string]any{"name": "baseline editor"},
		"rootUri": keeper.FileURI(f.root), "workspaceFolders": []map[string]string{{"uri": keeper.FileURI(f.root), "name": "baseline"}},
		"capabilities": initialize["clientCapabilities"], "initializationOptions": initialize["initializationOptions"],
	})
	e.notify(t, ctx, "initialized", map[string]any{})
	return e, client.AwaitInitialLoad(ctx)
}

type baselineAction struct {
	Title   string          `json:"title"`
	Kind    string          `json:"kind"`
	Edit    json.RawMessage `json:"edit"`
	Data    json.RawMessage `json:"data"`
	Command *struct {
		Command   string            `json:"command"`
		Arguments []json.RawMessage `json:"arguments"`
	} `json:"command"`
	raw json.RawMessage
}

// command returns the command of an action, including one deferred to
// codeAction/resolve in its data.
func (a baselineAction) command() (string, []json.RawMessage) {
	if a.Command != nil {
		return a.Command.Command, a.Command.Arguments
	}
	var data struct {
		Command   string            `json:"command"`
		Arguments []json.RawMessage `json:"arguments"`
	}
	if json.Unmarshal(a.Data, &data) == nil {
		return data.Command, data.Arguments
	}
	return "", nil
}

func (a baselineAction) fix() string {
	command, arguments := a.command()
	if command != "gopls.apply_fix" || len(arguments) != 1 {
		return ""
	}
	var argument struct{ Fix string }
	if json.Unmarshal(arguments[0], &argument) != nil {
		return ""
	}
	return argument.Fix
}

func (e *baselineEditor) codeActions(t *testing.T, ctx context.Context, file string, rng baselineRange, only []string) []baselineAction {
	t.Helper()
	c := qt.New(t)
	diagnostics := e.diagnostics(t, file, rng)
	actionContext := map[string]any{"diagnostics": diagnostics}
	if only != nil {
		actionContext["only"] = only
	}
	request := map[string]any{"textDocument": e.document(file), "range": rng, "context": actionContext}
	result := e.call(t, ctx, "textDocument/codeAction", request)
	var raw []json.RawMessage
	c.Assert(json.Unmarshal(result, &raw), qt.IsNil)
	actions := make([]baselineAction, len(raw))
	for i, item := range raw {
		c.Assert(json.Unmarshal(item, &actions[i]), qt.IsNil)
		actions[i].raw = item
	}
	return actions
}

// diagnostics returns the last published diagnostics of file that overlap rng.
func (e *baselineEditor) diagnostics(t *testing.T, file string, rng baselineRange) []json.RawMessage {
	t.Helper()
	var last []json.RawMessage
	for _, message := range e.connection.messages(t) {
		if message.Method != "textDocument/publishDiagnostics" {
			continue
		}
		var params struct {
			URI         string            `json:"uri"`
			Diagnostics []json.RawMessage `json:"diagnostics"`
		}
		if json.Unmarshal(message.Params, &params) == nil && params.URI == e.uri(file) {
			last = params.Diagnostics
		}
	}
	var overlapping []json.RawMessage
	for _, diagnostic := range last {
		var d struct{ Range baselineRange }
		if json.Unmarshal(diagnostic, &d) != nil {
			continue
		}
		if !before(d.Range.End, rng.Start) && !before(rng.End, d.Range.Start) {
			overlapping = append(overlapping, diagnostic)
		}
	}
	return overlapping
}

func before(a, b baselinePosition) bool {
	return a.Line < b.Line || a.Line == b.Line && a.Character < b.Character
}

// resolve returns the edit of an action, resolving it when the backend
// deferred the edit.
func (e *baselineEditor) resolve(t *testing.T, ctx context.Context, action baselineAction) json.RawMessage {
	t.Helper()
	if len(action.Edit) > 0 {
		return action.Edit
	}
	var resolved struct {
		Edit json.RawMessage `json:"edit"`
	}
	qt.New(t).Assert(json.Unmarshal(e.call(t, ctx, "codeAction/resolve", action.raw), &resolved), qt.IsNil)
	return resolved.Edit
}

func (e *baselineEditor) applyEdits(t *testing.T) int {
	t.Helper()
	n := 0
	for _, message := range e.connection.messages(t) {
		if message.Method == "workspace/applyEdit" {
			n++
		}
	}
	return n
}

// awaitApplyEdit waits up to 30 seconds for a workspace/applyEdit request
// after the first before requests. The keeper declines it, so the workspace
// stays unchanged.
func (e *baselineEditor) awaitApplyEdit(t *testing.T, ctx context.Context, before int) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for e.applyEdits(t) == before {
		select {
		case <-wait.Done():
			t.Fatal("the backend proposed no edit through workspace/applyEdit")
		case <-ticker.C:
		}
	}
}

func emptyEdit(edit json.RawMessage) bool {
	var workspaceEdit struct {
		Changes         map[string][]json.RawMessage `json:"changes"`
		DocumentChanges []json.RawMessage            `json:"documentChanges"`
	}
	return json.Unmarshal(edit, &workspaceEdit) != nil || len(workspaceEdit.Changes)+len(workspaceEdit.DocumentChanges) == 0
}

type baselineFormField struct {
	ID       string `json:"id"`
	Required bool   `json:"required"`
	Default  any    `json:"default"`
	Type     struct {
		Kind    string `json:"kind"`
		Entries []struct {
			Value string `json:"value"`
		} `json:"entries"`
	} `json:"type"`
}

// answerForm answers every required field with its default, the first enum
// entry or a plain string, as a user accepting the proposal would.
func answerForm(t *testing.T, fields []baselineFormField) []map[string]any {
	t.Helper()
	var answers []map[string]any
	for _, field := range fields {
		var value any
		switch {
		case field.Default != nil:
			value = field.Default
		case field.Type.Kind == "enum" && len(field.Type.Entries) > 0:
			value = field.Type.Entries[0].Value
		case field.Type.Kind == "bool":
			value = true
		case field.Type.Kind == "string":
			value = "json"
		case field.Required:
			t.Fatalf("cannot answer required field %s of kind %s", field.ID, field.Type.Kind)
		default:
			continue
		}
		answers = append(answers, map[string]any{"id": field.ID, "value": value})
	}
	return answers
}

func assertEdit(t *testing.T, edit json.RawMessage) {
	t.Helper()
	var workspaceEdit struct {
		Changes         map[string][]json.RawMessage `json:"changes"`
		DocumentChanges []json.RawMessage            `json:"documentChanges"`
	}
	c := qt.New(t)
	c.Assert(json.Unmarshal(edit, &workspaceEdit), qt.IsNil, qt.Commentf("edit %s", edit))
	c.Assert(len(workspaceEdit.Changes)+len(workspaceEdit.DocumentChanges) > 0, qt.IsTrue, qt.Commentf("edit %s", edit))
}

func nonEmpty(t *testing.T, method string, result json.RawMessage) {
	t.Helper()
	trimmed := strings.TrimSpace(string(result))
	qt.New(t).Assert(trimmed != "" && trimmed != "null" && trimmed != "[]" && trimmed != "{}", qt.IsTrue, qt.Commentf("%s returned %s", method, result))
}

// baselineCodeAction says where a code action kind is offered.
type baselineCodeAction struct {
	file     string
	fragment string
	// offset and length select a range inside fragment; a zero length
	// selects the whole fragment.
	offset, length int
	whole          bool
}

var baselineCodeActions = map[string]baselineCodeAction{
	"quickfix":                            {file: "broken/broken.go", fragment: "missingValue"},
	"source.fixAll":                       {file: "shapes.go", whole: true},
	"source.organizeImports":              {file: "imports.go", whole: true},
	"source.addTest":                      {file: "shapes.go", fragment: "func Describe(", offset: 5, length: 8},
	"refactor.extract.function":           {file: "shapes.go", fragment: "p := s.Side * 4"},
	"refactor.extract.method":             {file: "shapes.go", fragment: "p := s.Side * 4"},
	"refactor.extract.toNewFile":          {file: "shapes.go", fragment: "func Greeting() string { return \"hello\" }"},
	"refactor.extract.constant":           {file: "shapes.go", fragment: "sum + (2 + 3)", offset: 7, length: 5},
	"refactor.extract.constant-all":       {file: "shapes.go", fragment: "sum + (2 + 3)", offset: 7, length: 5},
	"refactor.extract.variable":           {file: "shapes.go", fragment: "return s.Side * s.Side", offset: 7, length: 6},
	"refactor.extract.variable-all":       {file: "shapes.go", fragment: "return s.Side * s.Side", offset: 7, length: 6},
	"refactor.inline.call":                {file: "shapes.go", fragment: "Measure(shape)", length: 7},
	"refactor.inline.variable":            {file: "shapes.go", fragment: "return label +", offset: 7, length: 5},
	"refactor.rewrite.changeQuote":        {file: "shapes.go", fragment: "\"hello\"", offset: 1, length: 1},
	"refactor.rewrite.fillStruct":         {file: "shapes.go", fragment: "return Square{}", offset: 7, length: 6},
	"refactor.rewrite.fillSwitch":         {file: "shapes.go", fragment: "switch c {", length: 6},
	"refactor.rewrite.implementInterface": {file: "shapes.go", fragment: "type Circle struct{}", offset: 5, length: 6},
	"refactor.rewrite.invertIf":           {file: "shapes.go", fragment: "if area > 10", length: 2},
	"refactor.rewrite.joinLines":          {file: "shapes.go", fragment: "Sum(\n\t3,", offset: 6, length: 1},
	"refactor.rewrite.splitLines":         {file: "shapes.go", fragment: "Sum(1, 2)", offset: 4, length: 1},
	"refactor.rewrite.removeUnusedParam":  {file: "shapes.go", fragment: "unusedParam string", length: 11},
	"refactor.rewrite.moveParamLeft":      {file: "shapes.go", fragment: "Sum(a, b int)", offset: 7, length: 1},
	"refactor.rewrite.moveParamRight":     {file: "shapes.go", fragment: "Sum(a, b int)", offset: 4, length: 1},
	"refactor.rewrite.eliminateDotImport": {file: "dot.go", fragment: "import . \"errors\"", offset: 7, length: 1},
	"refactor.rewrite.addTags":            {file: "shapes.go", fragment: "Side  int", length: 4},
	"refactor.rewrite.removeTags":         {file: "shapes.go", fragment: "Label string", length: 5},
}

func (a baselineCodeAction) rng(t *testing.T) baselineRange {
	t.Helper()
	if a.whole {
		return wholeFile(a.file)
	}
	length := a.length
	if length == 0 {
		length = len(a.fragment) - a.offset
	}
	return baselineRange{Start: at(t, a.file, a.fragment, a.offset), End: at(t, a.file, a.fragment, a.offset+length)}
}

// baselineFixes names the code action kind and location that produce each
// apply_fix fix.
var baselineFixes = map[string]struct {
	kind string
	at   baselineCodeAction
}{
	"extract_function":              {"refactor.extract.function", baselineCodeActions["refactor.extract.function"]},
	"extract_method":                {"refactor.extract.method", baselineCodeActions["refactor.extract.method"]},
	"extract_variable":              {"refactor.extract.variable", baselineCodeActions["refactor.extract.variable"]},
	"extract_variable_all":          {"refactor.extract.variable-all", baselineCodeActions["refactor.extract.variable-all"]},
	"inline_call":                   {"refactor.inline.call", baselineCodeActions["refactor.inline.call"]},
	"inline_variable":               {"refactor.inline.variable", baselineCodeActions["refactor.inline.variable"]},
	"invert_if_condition":           {"refactor.rewrite.invertIf", baselineCodeActions["refactor.rewrite.invertIf"]},
	"split_lines":                   {"refactor.rewrite.splitLines", baselineCodeActions["refactor.rewrite.splitLines"]},
	"join_lines":                    {"refactor.rewrite.joinLines", baselineCodeActions["refactor.rewrite.joinLines"]},
	"fillstruct":                    {"refactor.rewrite.fillStruct", baselineCodeActions["refactor.rewrite.fillStruct"]},
	"create_undeclared":             {"quickfix", baselineCodeAction{file: "broken/broken.go", fragment: "missingValue"}},
	"stub_missing_interface_method": {"quickfix", baselineCodeAction{file: "broken/broken.go", fragment: "Dog{}"}},
	"stub_missing_called_function":  {"quickfix", baselineCodeAction{file: "broken/broken.go", fragment: "Bark"}},
	"unusedparams":                  {"quickfix", baselineCodeAction{file: "shapes.go", fragment: "unusedParam string", length: 11}},
}

// The harness cases cover every entry whose conformance names this test,
// and nothing else. TestSharedEngineBaselineHarnessCoversTheContract checks
// that without a backend. The embedded engine also has cases of its own.
func baselineHarnessCases(frozen *parity.Contract, embedded bool) []string {
	var cases []string
	frozen.Each(func(_, _ string, r parity.Requirement) {
		for _, test := range r.Conformance {
			name, ok := strings.CutPrefix(test, "TestNativeSharedEngineBaseline/")
			if !ok && embedded {
				name, ok = strings.CutPrefix(test, "TestEngineSharedEngineBaseline/")
			}
			if ok && !slices.Contains(cases, name) {
				cases = append(cases, name)
			}
		}
	})
	slices.Sort(cases)
	return cases
}

func TestNativeSharedEngineBaseline(t *testing.T) {
	runSharedEngineBaseline(t, editorFixtureSetup{})
}

// The embedded engine meets the same contract in this process, without a
// backend executable, with and without package sharing.
func TestEngineSharedEngineBaseline(t *testing.T) {
	runSharedEngineBaseline(t, editorFixtureSetup{embedded: true})
}

func TestEngineSharedEngineBaselineWithSharing(t *testing.T) {
	runSharedEngineBaseline(t, editorFixtureSetup{embedded: true, sharing: true})
}

func runSharedEngineBaseline(t *testing.T, setup editorFixtureSetup) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	frozen, err := parity.Load()
	c.Assert(err, qt.IsNil)
	data, err := parity.Fixture(frozen.Baseline.LSPInitialize)
	c.Assert(err, qt.IsNil)
	var initialize map[string]any
	c.Assert(json.Unmarshal(data, &initialize), qt.IsNil)

	tools := make(map[string]bool)
	for tool := range editguard.NativeAudit() {
		tools[tool] = true
	}
	mcpTools, err := json.Marshal(tools)
	c.Assert(err, qt.IsNil)
	setup.profiles = map[string]project.Profile{
		"default": {GOWORK: "off"},
		"all":     {GOWORK: "off", Settings: map[string]json.RawMessage{"mcpTools": mcpTools}},
	}
	f := newEditorFixtureWith(t, ctx, manager.DefaultOptions(), setup)
	setup.recording.setRoot(t, f.root)
	for _, dir := range []string{"broken", "nested"} {
		c.Assert(os.MkdirAll(filepath.Join(f.root, dir), 0o700), qt.IsNil)
	}
	c.Assert(os.Remove(filepath.Join(f.root, "api.go")), qt.IsNil)
	c.Assert(os.Remove(filepath.Join(f.root, "external.go")), qt.IsNil)
	for name, text := range baselineFiles {
		c.Assert(os.WriteFile(filepath.Join(f.root, filepath.FromSlash(name)), []byte(text), 0o600), qt.IsNil)
	}

	seen := make(map[string]bool)
	run := func(name string, test func(t *testing.T)) {
		t.Helper()
		seen[name] = true
		t.Run(name, test)
	}

	runBaselineMCP(t, ctx, f, setup.recording, run)
	if setup.embedded {
		run("mcp/go_call_hierarchy", func(t *testing.T) { checkCallHierarchy(t, ctx, f) })
		run("mcp/go_symbol_source", func(t *testing.T) { checkSymbolSource(t, ctx, f) })
	}
	options, ok := initialize["initializationOptions"].(map[string]any)
	c.Assert(ok, qt.IsTrue)
	e := openBaselineEditor(t, ctx, f, initialize, options)
	e.recording = setup.recording
	runBaselineInitialize(t, frozen, initialize, e, setup.embedded)
	runBaselineCodeActions(t, ctx, frozen, e, run)
	runBaselineCommands(t, ctx, frozen, e, run)
	runBaselineLSP(t, ctx, f, e, initialize, run)
	runBaselineHints(t, ctx, frozen, e, run)
	runBaselineServer(t, ctx, f, frozen, e, initialize, run)
	run("settings", func(t *testing.T) {
		e.connection.awaitMessage(t, ctx, "workspace/configuration", nil)
		checkMoveSettings(t, ctx, f, frozen, initialize, setup.embedded)
	})
	runBaselineShutdown(t, ctx, f, e, initialize, run)

	c.Assert(slices.Sorted(maps.Keys(seen)), qt.DeepEquals, baselineHarnessCases(frozen, setup.embedded))
}

// The engine answers every case of the contract harness as the private
// backend does once the fixture root is replaced. Differences between
// upstream versions must not change the results of admitted operations.
func TestDifferentialSharedEngineBaseline(t *testing.T) {
	if os.Getenv("GOPLSD_TEST_PRIVATE_GOPLS") == "" {
		t.Skip("native private backend not selected")
	}
	c := qt.New(t)
	native, engine := &baselineRecording{}, &baselineRecording{}
	if !t.Run("native", func(t *testing.T) { runSharedEngineBaseline(t, editorFixtureSetup{recording: native}) }) {
		return
	}
	if !t.Run("engine", func(t *testing.T) {
		runSharedEngineBaseline(t, editorFixtureSetup{embedded: true, sharing: true, recording: engine})
	}) {
		return
	}
	c.Assert(slices.Sorted(maps.Keys(engine.entries)), qt.DeepEquals, slices.Sorted(maps.Keys(native.entries)))
	for key, want := range native.entries {
		got := engine.entries[key]
		c.Assert(got, qt.HasLen, len(want), qt.Commentf("%s", key))
		for i := range want {
			expected := want[i]
			if strings.HasSuffix(key, "go_diagnostics") || strings.HasSuffix(key, "go_file_diagnostics") {
				expected = countedFromOne(t, expected)
			}
			c.Check(normalizeBaselineResult(t, key, got[i]), qt.Equals, normalizeBaselineResult(t, key, expected), qt.Commentf("%s", key))
		}
	}
	t.Logf("compared %d recorded results", len(native.entries))
}

// baselineViewIDs match gopls view IDs, which count views per process: in
// gopls.views results and as the first argument of view commands such as
// gopls.assembly.
var baselineViewIDs = regexp.MustCompile(`("ID":|"arguments":\[)"[0-9]+"`)

var diagnosticPosition = regexp.MustCompile(`^([0-9]+):([0-9]+)-([0-9]+):([0-9]+): \[`)

// countedFromOne derives the diagnostics of the embedded core from those of
// the private backend, which counts lines and columns from zero and can
// repeat a diagnostic of one file.
func countedFromOne(t *testing.T, result string) string {
	t.Helper()
	c := qt.New(t)
	var lines []string
	seen := make(map[string]bool)
	for line := range strings.SplitSeq(result, "\n") {
		if position := diagnosticPosition.FindStringSubmatch(line); position != nil {
			var numbers [4]int
			for i := range numbers {
				number, err := strconv.Atoi(position[i+1])
				c.Assert(err, qt.IsNil)
				numbers[i] = number
			}
			line = fmt.Sprintf("%d:%d-%d:%d: [%s", numbers[0]+1, numbers[1]+1, numbers[2]+1, numbers[3]+1, line[len(position[0]):])
			if seen[line] {
				continue
			}
			seen[line] = true
		} else if strings.HasPrefix(line, "File `") {
			clear(seen)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func TestCountedFromOne(t *testing.T) {
	c := qt.New(t)
	const private = "File `/a.go` has the following diagnostics:\n6:12-6:36: [Error] x\n6:12-6:36: [Error] x\n\nFile `/b.go` has the following diagnostics:\n6:12-6:36: [Error] x\n"
	const embedded = "File `/a.go` has the following diagnostics:\n7:13-7:37: [Error] x\n\nFile `/b.go` has the following diagnostics:\n7:13-7:37: [Error] x\n"
	c.Assert(countedFromOne(t, private), qt.Equals, embedded)
	c.Assert(countedFromOne(t, "No diagnostics"), qt.Equals, "No diagnostics")
}

// normalizeBaselineResult removes what may differ between two correct runs:
// the order of elements that gopls returns in no defined order (inlay
// hints, highlights, the sections of a file context), view IDs, semantic
// token result IDs, and process statistics. Everything else must be equal.
func normalizeBaselineResult(t *testing.T, key, result string) string {
	t.Helper()
	result = baselineViewIDs.ReplaceAllString(result, `$1"view"`)
	switch {
	case strings.HasSuffix(key, " textDocument/semanticTokens/full"), strings.HasSuffix(key, " textDocument/semanticTokens/range"):
		// The optional resultId identifies this response for a later delta.
		// gopls uses the current time. Compare all token data in order.
		c := qt.New(t)
		var tokens map[string]json.RawMessage
		c.Assert(json.Unmarshal([]byte(result), &tokens), qt.IsNil)
		if id, ok := tokens["resultId"]; ok {
			var value string
			c.Assert(json.Unmarshal(id, &value), qt.IsNil)
			c.Assert(value, qt.Not(qt.Equals), "")
			delete(tokens, "resultId")
		}
		data, err := json.Marshal(tokens)
		c.Assert(err, qt.IsNil)
		return string(data)
	case strings.Contains(key, "gopls.mem_stats"):
		var stats map[string]json.RawMessage
		qt.New(t).Assert(json.Unmarshal([]byte(result), &stats), qt.IsNil)
		return strings.Join(slices.Sorted(maps.Keys(stats)), ",")
	case strings.Contains(key, "gopls.workspace_stats"):
		var stats map[string]json.RawMessage
		qt.New(t).Assert(json.Unmarshal([]byte(result), &stats), qt.IsNil)
		delete(stats, "Files") // counts every file of the process's cache
		data, err := json.Marshal(stats)
		qt.New(t).Assert(err, qt.IsNil)
		return string(data)
	}
	var elements []json.RawMessage
	if json.Unmarshal([]byte(result), &elements) == nil {
		sorted := make([]string, len(elements))
		for i, element := range elements {
			sorted[i] = string(element)
		}
		slices.Sort(sorted)
		return "[" + strings.Join(sorted, ",") + "]"
	}
	if json.Valid([]byte(result)) {
		return result
	}
	lines := strings.Split(result, "\n")
	if strings.HasSuffix(key, "go_references") || strings.HasSuffix(key, "go_symbol_references") {
		// The embedded core also names the declaration around a reference.
		lines = slices.DeleteFunc(lines, func(line string) bool {
			return strings.HasPrefix(line, "The reference is ") && !strings.HasPrefix(line, "The reference is located on line ")
		})
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

func TestBaselineSemanticTokensCompareAllData(t *testing.T) {
	c := qt.New(t)
	const key = "/lsp/textDocument/semanticTokens/full textDocument/semanticTokens/full"
	const base = `{"data":[0,1,3,2,0]}`
	const tagged = `{"resultId":"session-2","data":[0,1,3,2,0]}`
	const changed = `{"resultId":"session-2","data":[0,1,2,3,0]}`
	c.Assert(normalizeBaselineResult(t, key, tagged), qt.Equals, normalizeBaselineResult(t, key, base))
	c.Assert(normalizeBaselineResult(t, key, changed), qt.Not(qt.Equals), normalizeBaselineResult(t, key, base))
	c.Assert(normalizeBaselineResult(t, "other", tagged), qt.Equals, tagged)
}

// The capabilities that the editor receives through goplsd are the frozen
// baseline with the admitted command list and the core's advertised actions.
func runBaselineInitialize(t *testing.T, frozen *parity.Contract, initialize map[string]any, e *baselineEditor, embedded bool) {
	t.Helper()
	c := qt.New(t)
	var got, want struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	}
	c.Assert(json.Unmarshal(e.initialize, &got), qt.IsNil)
	raw, err := json.Marshal(initialize["initializeResult"])
	c.Assert(err, qt.IsNil)
	c.Assert(json.Unmarshal(raw, &want), qt.IsNil)
	if embedded {
		// Upstream 5d7abf099 removed Move Type in v0.25. Require the exact
		// remaining action list and confirm the removed action was excluded.
		const removed = "refactor.move.moveType"
		action := slices.IndexFunc(frozen.CodeActions, func(a parity.CodeAction) bool { return a.Kind == removed })
		c.Assert(action >= 0, qt.IsTrue)
		c.Assert(frozen.CodeActions[action].Status, qt.Equals, parity.Excluded)
		var provider map[string]json.RawMessage
		c.Assert(json.Unmarshal(want.Capabilities["codeActionProvider"], &provider), qt.IsNil)
		var kinds []string
		c.Assert(json.Unmarshal(provider["codeActionKinds"], &kinds), qt.IsNil)
		index := slices.Index(kinds, removed)
		c.Assert(index >= 0, qt.IsTrue)
		provider["codeActionKinds"], err = json.Marshal(slices.Delete(kinds, index, index+1))
		c.Assert(err, qt.IsNil)
		want.Capabilities["codeActionProvider"], err = json.Marshal(provider)
		c.Assert(err, qt.IsNil)
	}
	var execute struct{ Commands []string }
	c.Assert(json.Unmarshal(got.Capabilities["executeCommandProvider"], &execute), qt.IsNil)
	var admitted []string
	for _, command := range frozen.Commands {
		if command.Admitted {
			admitted = append(admitted, command.Command)
		}
	}
	c.Assert(slices.Sorted(slices.Values(execute.Commands)), qt.DeepEquals, admitted)
	delete(got.Capabilities, "executeCommandProvider")
	delete(want.Capabilities, "executeCommandProvider")
	for key := range want.Capabilities {
		c.Check(string(got.Capabilities[key]), qt.JSONEquals, want.Capabilities[key], qt.Commentf("capability %s", key))
	}
	c.Assert(slices.Sorted(maps.Keys(got.Capabilities)), qt.DeepEquals, slices.Sorted(maps.Keys(want.Capabilities)))
}

// checkCallHierarchy covers the tool that only the embedded core has. The
// baseline comparison has nothing to compare it with, so it is not recorded.
func checkCallHierarchy(t *testing.T, ctx context.Context, f *editorFixture) {
	t.Helper()
	c := qt.New(t)
	session, closeSession := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root})
	defer closeSession()
	call := func(arguments map[string]any) (*mcp.CallToolResult, error) {
		return session.CallTool(ctx, &mcp.CallToolParams{Name: "go_call_hierarchy", Arguments: arguments})
	}
	shapes := filepath.Join(f.root, "shapes.go")
	for _, test := range []struct {
		arguments map[string]any
		contains  string
	}{
		{map[string]any{"file": shapes, "symbol": "Measure"}, "- fixture.Describe shapes.go:"},
		{map[string]any{"symbol": "fixture.Describe", "direction": "callees"}, "- fixture.Measure shapes.go:"},
		{map[string]any{"from": "fixture.Describe", "symbol": "fixture.Square.Area", "file": shapes, "from_file": shapes}, "through interface fixture.Shape.Area"},
	} {
		result, err := call(test.arguments)
		c.Assert(err, qt.IsNil)
		c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s", toolText(result)))
		c.Assert(toolText(result), qt.Contains, test.contains)
	}
	outside := filepath.Join(t.TempDir(), "outside.go")
	for _, selector := range []string{"file", "from_file"} {
		result, err := call(map[string]any{"from": "fixture.Describe", "symbol": "fixture.Measure", selector: outside})
		c.Assert(err != nil || result.IsError, qt.IsTrue, qt.Commentf("%s", selector))
	}
}

// checkSymbolSource covers another tool that only the embedded core has.
func checkSymbolSource(t *testing.T, ctx context.Context, f *editorFixture) {
	t.Helper()
	c := qt.New(t)
	session, closeSession := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root})
	defer closeSession()
	call := func(arguments map[string]any) (*mcp.CallToolResult, error) {
		return session.CallTool(ctx, &mcp.CallToolParams{Name: "go_symbol_source", Arguments: arguments})
	}
	for _, arguments := range []map[string]any{
		{"symbols": []string{"fixture.Measure", "Square.Area"}},
		{"symbols": []string{"Measure", "(Square).Area"}, "file": filepath.Join(f.root, "shapes.go")},
	} {
		result, err := call(arguments)
		c.Assert(err, qt.IsNil)
		c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s", toolText(result)))
		c.Assert(toolText(result), qt.Contains, "\nshapes.go:")
		c.Assert(toolText(result), qt.Contains, "\nfunc Measure(m Shape)")
		c.Assert(toolText(result), qt.Matches, `(?s).*\nfunc \(.*Square\) Area\(.*`)
	}
	outside := filepath.Join(t.TempDir(), "outside.go")
	result, err := call(map[string]any{"symbols": []string{"fixture.Measure"}, "file": outside})
	c.Assert(err != nil || result.IsError, qt.IsTrue)
}

func runBaselineMCP(t *testing.T, ctx context.Context, f *editorFixture, recording *baselineRecording, run func(string, func(*testing.T))) {
	t.Helper()
	session, closeSession := selectedNativeClient(t, ctx, f.runtimeDir, bridge.Selection{Root: f.root, Profile: "all"})
	defer closeSession()
	file := func(name string) string { return filepath.Join(f.root, name) }
	shapes := file("shapes.go")
	reference := span(t, "shapes.go", "Measure(m Shape)")
	reference.End = reference.Start
	reference.End.Character += len("Measure")
	cases := []struct {
		tool      string
		arguments map[string]any
		contains  string
	}{
		{"go_context", map[string]any{"file": shapes}, "fmt"},
		{"go_diagnostics", map[string]any{"files": []string{file("broken/broken.go")}}, "missingValue"},
		{"go_file_context", map[string]any{"file": shapes}, "fmt"},
		{"go_file_diagnostics", map[string]any{"file": file("broken/broken.go")}, "missingValue"},
		{"go_file_metadata", map[string]any{"file": shapes}, "example.com/editorfixture"},
		{"go_package_api", map[string]any{"packagePaths": []string{"example.com/editorfixture"}}, "Describe"},
		{"go_references", map[string]any{"location": map[string]any{"uri": keeper.FileURI(shapes), "range": reference}}, "shapes.go"},
		{"go_rename_symbol", map[string]any{"file": shapes, "symbol": "Greeting", "new_name": "Salutation"}, "Salutation"},
		{"go_search", map[string]any{"query": "Describe"}, "Describe"},
		{"go_symbol_references", map[string]any{"file": shapes, "symbol": "Measure"}, "shapes.go"},
		{"go_workspace", map[string]any{}, "example.com/editorfixture"},
	}
	for _, test := range cases {
		run("mcp/"+test.tool, func(t *testing.T) {
			c := qt.New(t)
			result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: test.tool, Arguments: test.arguments})
			c.Assert(err, qt.IsNil)
			c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s", toolText(result)))
			c.Assert(toolText(result), qt.Contains, test.contains)
			recording.add(t, test.tool, []byte(toolText(result)))
		})
	}
	run("mcp/go_vulncheck", func(t *testing.T) {
		c := qt.New(t)
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "go_vulncheck", Arguments: map[string]any{}})
		if err == nil {
			// The bridge reports the refusal as a tool error.
			c.Assert(result.IsError, qt.IsTrue)
			c.Assert(toolText(result), qt.Contains, "goplsd does not scan for vulnerabilities")
			return
		}
		c.Assert(err, qt.ErrorMatches, `(?si).*(denied|permission).*`)
	})
}

func toolText(result *mcp.CallToolResult) string {
	var text strings.Builder
	for _, content := range result.Content {
		if content, ok := content.(*mcp.TextContent); ok {
			text.WriteString(content.Text)
		}
	}
	return text.String()
}

func runBaselineCodeActions(t *testing.T, ctx context.Context, frozen *parity.Contract, e *baselineEditor, run func(string, func(*testing.T))) {
	t.Helper()
	// Quick fixes need published diagnostics. The backend analyzes open
	// files, so open shapes.go with its saved content as an editor would.
	e.notify(t, ctx, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{
		"uri": e.uri("shapes.go"), "languageId": "go", "version": 1, "text": baselineFiles["shapes.go"]}})
	e.connection.awaitMessage(t, ctx, "textDocument/publishDiagnostics", func(params json.RawMessage) bool {
		return strings.Contains(string(params), "missingValue")
	})
	e.connection.awaitMessage(t, ctx, "textDocument/publishDiagnostics", func(params json.RawMessage) bool {
		return strings.Contains(string(params), e.uri("shapes.go")) && strings.Contains(string(params), "unusedParam")
	})
	for _, action := range frozen.CodeActions {
		if action.Status == parity.Excluded {
			continue
		}
		run("codeAction/"+action.Kind, func(t *testing.T) {
			c := qt.New(t)
			where, ok := baselineCodeActions[action.Kind]
			c.Assert(ok, qt.IsTrue, qt.Commentf("no location for %s", action.Kind))
			actions := e.codeActions(t, ctx, where.file, where.rng(t), []string{action.Kind})
			matching := slices.DeleteFunc(actions, func(a baselineAction) bool { return a.Kind != action.Kind })
			c.Assert(matching, qt.Not(qt.HasLen), 0, qt.Commentf("%s offered %+v", action.Kind, actions))
			found := false
			for _, offered := range matching {
				command, _ := offered.command()
				switch {
				case action.Produces == "edit" && command == "":
					assertEdit(t, e.resolve(t, ctx, offered))
					found = true
				case action.Produces == "edit" && command == "gopls.apply_fix":
					// Quick fixes mix edits and lazily resolved fixes.
					assertEdit(t, e.resolve(t, ctx, offered))
					found = true
				case command == action.Produces:
					found = true
				}
			}
			c.Assert(found, qt.IsTrue, qt.Commentf("%s actions %+v", action.Kind, matching))
		})
	}
	for _, fix := range frozen.Fixes {
		run("fix/"+fix.Fix, func(t *testing.T) {
			c := qt.New(t)
			where, ok := baselineFixes[fix.Fix]
			c.Assert(ok, qt.IsTrue)
			actions := e.codeActions(t, ctx, where.at.file, where.at.rng(t), []string{where.kind})
			index := slices.IndexFunc(actions, func(a baselineAction) bool { return a.fix() == fix.Fix })
			if index < 0 && fix.Fix == "unusedparams" {
				// unusedparams runs through change_signature when the
				// client resolves edits.
				index = slices.IndexFunc(actions, func(a baselineAction) bool {
					command, _ := a.command()
					return command == "gopls.change_signature"
				})
			}
			c.Assert(index >= 0, qt.IsTrue, qt.Commentf("%s actions %+v", fix.Fix, actions))
			if edit := e.resolve(t, ctx, actions[index]); !emptyEdit(edit) {
				assertEdit(t, edit)
				return
			}
			// An action with an empty edit runs its command, which proposes
			// the edit through workspace/applyEdit.
			command, arguments := actions[index].command()
			c.Assert(actions[index].Command, qt.IsNotNil, qt.Commentf("%s has neither an edit nor a command", fix.Fix))
			before := e.applyEdits(t)
			err := e.client.Call(ctx, "workspace/executeCommand", map[string]any{"command": command, "arguments": arguments}, new(json.RawMessage))
			c.Assert(err, qt.IsNil, qt.Commentf("%v", errors.Unwrap(err)))
			e.awaitApplyEdit(t, ctx, before)
		})
	}
}

func runBaselineCommands(t *testing.T, ctx context.Context, frozen *parity.Contract, e *baselineEditor, run func(string, func(*testing.T))) {
	t.Helper()
	execute := func(t *testing.T, command string, arguments ...any) json.RawMessage {
		t.Helper()
		if arguments == nil {
			arguments = []any{}
		}
		return e.call(t, ctx, "workspace/executeCommand", map[string]any{"command": command, "arguments": arguments})
	}
	fromAction := func(t *testing.T, kind string) (string, []json.RawMessage) {
		t.Helper()
		where := baselineCodeActions[kind]
		for _, action := range e.codeActions(t, ctx, where.file, where.rng(t), []string{kind}) {
			if command, arguments := action.command(); command != "" {
				return command, arguments
			}
		}
		t.Fatalf("no command action of kind %s", kind)
		return "", nil
	}
	// proposes runs a command that proposes an edit. A command whose
	// arguments ask to resolve edits returns them; any other sends
	// workspace/applyEdit, which the keeper declines, so the workspace stays
	// unchanged.
	proposes := func(t *testing.T, command string, arguments []json.RawMessage) {
		t.Helper()
		before := e.applyEdits(t)
		values := make([]any, len(arguments))
		for i, argument := range arguments {
			values[i] = argument
		}
		var result json.RawMessage
		err := e.client.Call(ctx, "workspace/executeCommand", map[string]any{"command": command, "arguments": values}, &result)
		var returned struct {
			DocumentChanges []json.RawMessage `json:"documentChanges"`
		}
		if err == nil && json.Unmarshal(result, &returned) == nil && len(returned.DocumentChanges) > 0 {
			return
		}
		qt.New(t).Assert(err, qt.IsNil, qt.Commentf("%s: %v", command, errors.Unwrap(err)))
		e.awaitApplyEdit(t, ctx, before)
	}
	shapes := e.uri("shapes.go")
	cases := map[string]func(t *testing.T){
		"gopls.views":           func(t *testing.T) { nonEmpty(t, "gopls.views", execute(t, "gopls.views")) },
		"gopls.mem_stats":       func(t *testing.T) { nonEmpty(t, "gopls.mem_stats", execute(t, "gopls.mem_stats")) },
		"gopls.workspace_stats": func(t *testing.T) { nonEmpty(t, "gopls.workspace_stats", execute(t, "gopls.workspace_stats")) },
		"gopls.list_imports": func(t *testing.T) {
			qt.New(t).Assert(string(execute(t, "gopls.list_imports", map[string]any{"URI": shapes})), qt.Contains, `"strings"`)
		},
		"gopls.add_import": func(t *testing.T) {
			argument, err := json.Marshal(map[string]any{"ImportPath": "errors", "URI": shapes})
			qt.New(t).Assert(err, qt.IsNil)
			proposes(t, "gopls.add_import", []json.RawMessage{argument})
		},
		"gopls.modify_tags": func(t *testing.T) {
			c := qt.New(t)
			command, arguments := fromAction(t, "refactor.rewrite.addTags")
			c.Assert(command, qt.Equals, "gopls.modify_tags")
			// The command asks which tags to add and how to name them.
			var resolved struct {
				FormFields []baselineFormField `json:"formFields"`
			}
			c.Assert(json.Unmarshal(e.call(t, ctx, "command/resolve", map[string]any{"command": command, "arguments": arguments}), &resolved), qt.IsNil)
			c.Assert(resolved.FormFields, qt.Not(qt.HasLen), 0)
			before := e.applyEdits(t)
			var result json.RawMessage
			err := e.client.Call(ctx, "workspace/executeCommand", map[string]any{"command": command, "arguments": arguments,
				"formAnswers": answerForm(t, resolved.FormFields)}, &result)
			c.Assert(err, qt.IsNil, qt.Commentf("%v", errors.Unwrap(err)))
			if emptyEdit(result) {
				e.awaitApplyEdit(t, ctx, before)
			}
		},
		"gopls.implement_interface": func(t *testing.T) {
			command, arguments := fromAction(t, "refactor.rewrite.implementInterface")
			qt.New(t).Assert(command, qt.Equals, "gopls.implement_interface")
			// The command asks for the interface interactively.
			nonEmpty(t, "command/resolve", e.call(t, ctx, "command/resolve", map[string]any{"command": command, "arguments": arguments}))
		},
		"gopls.add_test": func(t *testing.T) {
			command, arguments := fromAction(t, "source.addTest")
			qt.New(t).Assert(command, qt.Equals, "gopls.add_test")
			proposes(t, command, arguments)
		},
		"gopls.apply_fix": func(t *testing.T) {
			where := baselineCodeActions["refactor.rewrite.fillStruct"]
			actions := e.codeActions(t, ctx, where.file, where.rng(t), []string{"refactor.rewrite.fillStruct"})
			index := slices.IndexFunc(actions, func(a baselineAction) bool { return a.fix() == "fillstruct" })
			qt.New(t).Assert(index >= 0, qt.IsTrue)
			command, arguments := actions[index].command()
			proposes(t, command, arguments)
		},
		"gopls.change_signature": func(t *testing.T) {
			command, arguments := fromAction(t, "refactor.rewrite.moveParamLeft")
			qt.New(t).Assert(command, qt.Equals, "gopls.change_signature")
			proposes(t, command, arguments)
		},
		"gopls.extract_to_new_file": func(t *testing.T) {
			command, arguments := fromAction(t, "refactor.extract.toNewFile")
			qt.New(t).Assert(command, qt.Equals, "gopls.extract_to_new_file")
			proposes(t, command, arguments)
		},
	}
	for _, command := range frozen.Commands {
		if !command.Admitted {
			continue
		}
		run("command/"+command.Command, func(t *testing.T) {
			test, ok := cases[command.Command]
			qt.New(t).Assert(ok, qt.IsTrue, qt.Commentf("no case for %s", command.Command))
			test(t)
		})
	}
	run("command/denied", func(t *testing.T) {
		c := qt.New(t)
		for _, command := range frozen.Commands {
			if command.Admitted {
				continue
			}
			err := e.client.Call(ctx, "workspace/executeCommand", map[string]any{"command": command.Command, "arguments": []any{}}, new(json.RawMessage))
			c.Assert(err, qt.IsNotNil, qt.Commentf("%s", command.Command))
			cause := errors.Unwrap(err)
			c.Assert(cause, qt.IsNotNil)
			c.Assert(cause.Error(), qt.Contains, "command is not permitted", qt.Commentf("%s", command.Command))
		}
	})
}

func runBaselineLSP(t *testing.T, ctx context.Context, f *editorFixture, e *baselineEditor, initialize map[string]any, run func(string, func(*testing.T))) {
	t.Helper()
	shapes := e.document("shapes.go")
	position := func(fragment string, offset int) map[string]any {
		return map[string]any{"textDocument": shapes, "position": at(t, "shapes.go", fragment, offset)}
	}
	request := func(method string, params any) func(t *testing.T) {
		return func(t *testing.T) { nonEmpty(t, method, e.call(t, ctx, method, params)) }
	}
	item := func(t *testing.T, method string, params any) json.RawMessage {
		t.Helper()
		var items []json.RawMessage
		qt.New(t).Assert(json.Unmarshal(e.call(t, ctx, method, params), &items), qt.IsNil)
		qt.New(t).Assert(items, qt.Not(qt.HasLen), 0, qt.Commentf("%s", method))
		return items[0]
	}
	describe := position("func Describe(", 5)
	measure := position("func Measure(", 5)
	square := position("type Square struct", 5)
	shape := position("type Shape interface", 5)

	run("lsp/textDocument/hover", request("textDocument/hover", describe))
	run("lsp/textDocument/completion", request("textDocument/completion", position("strings.ToUpper(name)", len("strings."))))
	run("lsp/textDocument/signatureHelp", request("textDocument/signatureHelp", position("fmt.Sprint(area, verbose)", len("fmt.Sprint("))))
	run("lsp/textDocument/definition", request("textDocument/definition", position("Measure(shape)", 0)))
	run("lsp/textDocument/typeDefinition", request("textDocument/typeDefinition", position("m.Area()", 0)))
	run("lsp/textDocument/implementation", request("textDocument/implementation", shape))
	run("lsp/textDocument/references", request("textDocument/references", map[string]any{
		"textDocument": shapes, "position": at(t, "shapes.go", "func Measure(", 5), "context": map[string]any{"includeDeclaration": true}}))
	run("lsp/textDocument/documentHighlight", request("textDocument/documentHighlight", position("area := Measure", 0)))
	run("lsp/textDocument/documentSymbol", request("textDocument/documentSymbol", map[string]any{"textDocument": shapes}))
	run("lsp/workspace/symbol", request("workspace/symbol", map[string]any{"query": "Describe"}))
	run("lsp/textDocument/codeAction", request("textDocument/codeAction", map[string]any{
		"textDocument": shapes, "range": span(t, "shapes.go", "return Square{}"), "context": map[string]any{"diagnostics": []any{}}}))
	run("lsp/codeAction/resolve", func(t *testing.T) {
		where := baselineCodeActions["refactor.rewrite.fillStruct"]
		actions := e.codeActions(t, ctx, where.file, where.rng(t), []string{"refactor.rewrite.fillStruct"})
		qt.New(t).Assert(actions, qt.Not(qt.HasLen), 0)
		qt.New(t).Assert(actions[0].Edit, qt.HasLen, 0, qt.Commentf("the edit is deferred to codeAction/resolve"))
		assertEdit(t, e.resolve(t, ctx, actions[0]))
	})
	run("lsp/textDocument/codeLens", func(t *testing.T) {
		// Every baseline lens runs a denied command; the method must still
		// answer.
		var lenses []json.RawMessage
		qt.New(t).Assert(json.Unmarshal(e.call(t, ctx, "textDocument/codeLens", map[string]any{"textDocument": e.document("go.mod")}), &lenses), qt.IsNil)
	})
	run("lsp/textDocument/documentLink", request("textDocument/documentLink", map[string]any{"textDocument": shapes}))
	run("lsp/textDocument/formatting", request("textDocument/formatting", map[string]any{
		"textDocument": e.document("format.go"), "options": map[string]any{"tabSize": 4, "insertSpaces": false}}))
	run("lsp/textDocument/prepareRename", request("textDocument/prepareRename", position("func Greeting()", 5)))
	run("lsp/textDocument/rename", func(t *testing.T) {
		params := position("func Greeting()", 5)
		params["newName"] = "Salutation"
		assertEdit(t, e.call(t, ctx, "textDocument/rename", params))
	})
	run("lsp/textDocument/foldingRange", request("textDocument/foldingRange", map[string]any{"textDocument": shapes}))
	run("lsp/textDocument/selectionRange", request("textDocument/selectionRange", map[string]any{
		"textDocument": shapes, "positions": []baselinePosition{at(t, "shapes.go", "area > 10", 0)}}))
	run("lsp/textDocument/prepareCallHierarchy", request("textDocument/prepareCallHierarchy", measure))
	run("lsp/callHierarchy/incomingCalls", func(t *testing.T) {
		nonEmpty(t, "incomingCalls", e.call(t, ctx, "callHierarchy/incomingCalls", map[string]any{"item": item(t, "textDocument/prepareCallHierarchy", measure)}))
	})
	run("lsp/callHierarchy/outgoingCalls", func(t *testing.T) {
		nonEmpty(t, "outgoingCalls", e.call(t, ctx, "callHierarchy/outgoingCalls", map[string]any{"item": item(t, "textDocument/prepareCallHierarchy", describe)}))
	})
	run("lsp/textDocument/prepareTypeHierarchy", request("textDocument/prepareTypeHierarchy", square))
	run("lsp/typeHierarchy/supertypes", func(t *testing.T) {
		nonEmpty(t, "supertypes", e.call(t, ctx, "typeHierarchy/supertypes", map[string]any{"item": item(t, "textDocument/prepareTypeHierarchy", square)}))
	})
	run("lsp/typeHierarchy/subtypes", func(t *testing.T) {
		nonEmpty(t, "subtypes", e.call(t, ctx, "typeHierarchy/subtypes", map[string]any{"item": item(t, "textDocument/prepareTypeHierarchy", shape)}))
	})
	run("lsp/textDocument/semanticTokens/full", request("textDocument/semanticTokens/full", map[string]any{"textDocument": shapes}))
	run("lsp/textDocument/semanticTokens/range", request("textDocument/semanticTokens/range", map[string]any{"textDocument": shapes, "range": wholeFile("shapes.go")}))
	run("lsp/textDocument/inlayHint", request("textDocument/inlayHint", map[string]any{"textDocument": shapes, "range": wholeFile("shapes.go")}))
	run("lsp/textDocument/diagnostic", func(t *testing.T) {
		qt.New(t).Assert(string(e.call(t, ctx, "textDocument/diagnostic", map[string]any{"textDocument": e.document("broken/broken.go")})), qt.Contains, "missingValue")
	})
	run("lsp/workspace/executeCommand", request("workspace/executeCommand", map[string]any{"command": "gopls.views", "arguments": []any{}}))
	implement := func(t *testing.T) (string, []json.RawMessage) {
		t.Helper()
		where := baselineCodeActions["refactor.rewrite.implementInterface"]
		for _, action := range e.codeActions(t, ctx, where.file, where.rng(t), []string{"refactor.rewrite.implementInterface"}) {
			if command, arguments := action.command(); command == "gopls.implement_interface" {
				return command, arguments
			}
		}
		t.Fatal("no implement_interface action")
		return "", nil
	}
	run("lsp/command/resolve", func(t *testing.T) {
		command, arguments := implement(t)
		qt.New(t).Assert(string(e.call(t, ctx, "command/resolve", map[string]any{"command": command, "arguments": arguments})), qt.Contains, "formFields")
	})
	run("lsp/interactive/listEnum", func(t *testing.T) {
		c := qt.New(t)
		command, arguments := implement(t)
		var resolved struct {
			FormFields []struct {
				Type struct {
					Kind   string          `json:"kind"`
					Source string          `json:"source"`
					Config json.RawMessage `json:"config"`
				} `json:"type"`
			} `json:"formFields"`
		}
		c.Assert(json.Unmarshal(e.call(t, ctx, "command/resolve", map[string]any{"command": command, "arguments": arguments}), &resolved), qt.IsNil)
		index := slices.IndexFunc(resolved.FormFields, func(field struct {
			Type struct {
				Kind   string          `json:"kind"`
				Source string          `json:"source"`
				Config json.RawMessage `json:"config"`
			} `json:"type"`
		}) bool {
			return field.Type.Kind == "lazyEnum"
		})
		c.Assert(index >= 0, qt.IsTrue, qt.Commentf("no lazy enum field in %+v", resolved))
		field := resolved.FormFields[index].Type
		nonEmpty(t, "interactive/listEnum", e.call(t, ctx, "interactive/listEnum", map[string]any{"source": field.Source, "config": field.Config, "query": "Shape"}))
	})

	// Notifications: their effect is observed through later requests.
	// symbol polls; the number of polls depends on timing, so they are not
	// recorded. The cases assert the state that the polls wait for.
	symbol := func(t *testing.T, ctx context.Context, query string) string {
		t.Helper()
		return string(e.poll(t, ctx, "workspace/symbol", map[string]any{"query": query}))
	}
	// await waits up to a minute, so that one missing effect fails its own
	// case instead of the remaining ones.
	await := func(t *testing.T, query string, present bool) {
		t.Helper()
		wait, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for strings.Contains(symbol(t, wait, query), query) != present {
			select {
			case <-wait.Done():
				t.Fatalf("workspace/symbol %s present=%t was not observed", query, !present)
			case <-ticker.C:
			}
		}
	}
	overlay := e.document("overlay.go")
	run("lsp/textDocument/didOpen", func(t *testing.T) {
		overlay["languageId"], overlay["version"], overlay["text"] = "go", 1, "package fixture\n\nfunc OpenedOverlay() {}\n"
		e.notify(t, ctx, "textDocument/didOpen", map[string]any{"textDocument": overlay})
		await(t, "OpenedOverlay", true)
	})
	run("lsp/textDocument/didChange", func(t *testing.T) {
		e.notify(t, ctx, "textDocument/didChange", map[string]any{
			"textDocument":   map[string]any{"uri": overlay["uri"], "version": 2},
			"contentChanges": []any{map[string]any{"text": "package fixture\n\nfunc ChangedOverlay() {}\n"}},
		})
		await(t, "ChangedOverlay", true)
	})
	run("lsp/textDocument/didSave", func(t *testing.T) {
		c := qt.New(t)
		c.Assert(os.WriteFile(filepath.Join(f.root, "overlay.go"), []byte("package fixture\n\nfunc ChangedOverlay() {}\n"), 0o600), qt.IsNil)
		e.notify(t, ctx, "textDocument/didSave", map[string]any{"textDocument": map[string]any{"uri": overlay["uri"]}})
		await(t, "ChangedOverlay", true)
	})
	run("lsp/textDocument/didClose", func(t *testing.T) {
		c := qt.New(t)
		c.Assert(os.WriteFile(filepath.Join(f.root, "overlay.go"), []byte("package fixture\n\nfunc SavedOverlay() {}\n"), 0o600), qt.IsNil)
		e.notify(t, ctx, "textDocument/didClose", map[string]any{"textDocument": map[string]any{"uri": overlay["uri"]}})
		await(t, "SavedOverlay", true)
	})
	run("lsp/workspace/didChangeWatchedFiles", func(t *testing.T) {
		c := qt.New(t)
		c.Assert(os.WriteFile(filepath.Join(f.root, "watched.go"), []byte("package fixture\n\nfunc WatchedFile() {}\n"), 0o600), qt.IsNil)
		e.notify(t, ctx, "workspace/didChangeWatchedFiles", map[string]any{"changes": []any{map[string]any{"uri": e.uri("watched.go"), "type": 1}}})
		await(t, "WatchedFile", true)
	})
	run("lsp/workspace/didCreateFiles", func(t *testing.T) {
		// The baseline answers a new, empty Go file by proposing its package
		// clause; it does not reload the workspace for it.
		c := qt.New(t)
		created := filepath.Join(f.root, "created.go")
		c.Assert(os.WriteFile(created, nil, 0o600), qt.IsNil)
		t.Cleanup(func() {
			c.Check(os.Remove(created), qt.IsNil)
			e.notify(t, ctx, "workspace/didChangeWatchedFiles", map[string]any{"changes": []any{map[string]any{"uri": e.uri("created.go"), "type": 3}}})
		})
		// As an editor does, report the new file to the watcher first, so
		// the backend knows its package. goplsd checks proposed edits against
		// its own disk observation and declines an edit of an unseen file.
		e.notify(t, ctx, "workspace/didChangeWatchedFiles", map[string]any{"changes": []any{map[string]any{"uri": e.uri("created.go"), "type": 1}}})
		// Initializing an MCP attachment to this editor observes and commits
		// its disk inventory after the write. A prior watched.go scan cannot
		// satisfy this barrier, as it could a change of DiskSequence.
		wait, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		info := waitEditor(t, wait, f.s, "baseline editor")
		_, closeAgent := selectedNativeClient(t, wait, f.runtimeDir, bridge.Selection{EditorSession: info.Handle})
		closeAgent()
		before := e.applyEdits(t)
		e.notify(t, wait, "workspace/didCreateFiles", map[string]any{"files": []any{map[string]any{"uri": e.uri("created.go")}}})
		e.awaitApplyEdit(t, wait, before)
		var proposal json.RawMessage
		for _, message := range e.connection.messages(t) {
			if message.Method == "workspace/applyEdit" {
				proposal = message.Params
			}
		}
		c.Assert(string(proposal), qt.Contains, "created.go")
		c.Assert(string(proposal), qt.Contains, "package fixture")
	})
	run("lsp/workspace/didChangeConfiguration", func(t *testing.T) {
		e.notify(t, ctx, "workspace/didChangeConfiguration", map[string]any{"settings": map[string]any{"gopls": map[string]any{"hints": map[string]any{"parameterNames": true}}}})
		await(t, "Describe", true)
	})
	run("lsp/window/workDoneProgress/cancel", func(t *testing.T) {
		var token json.RawMessage
		for _, message := range e.connection.messages(t) {
			if message.Method == "window/workDoneProgress/create" {
				var params struct{ Token json.RawMessage }
				qt.New(t).Assert(json.Unmarshal(message.Params, &params), qt.IsNil)
				token = params.Token
			}
		}
		qt.New(t).Assert(token, qt.Not(qt.HasLen), 0)
		e.notify(t, ctx, "window/workDoneProgress/cancel", map[string]any{"token": token})
		await(t, "Describe", true)
	})
	run("lsp/$/cancelRequest", func(t *testing.T) {
		// keeper.Client sends $/cancelRequest when the call's context ends.
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		err := e.client.Call(canceled, "workspace/symbol", map[string]any{"query": "Describe"}, new(json.RawMessage))
		qt.New(t).Assert(err, qt.IsNotNil)
		await(t, "Describe", true)
	})
	run("lsp/initialize", func(t *testing.T) { nonEmpty(t, "initialize", e.initialize) })
	run("lsp/initialized", func(t *testing.T) { await(t, "Describe", true) })
}

// Each inlay hint kind labels a fragment of shapes.go; the baseline client
// enables every kind.
var baselineHints = map[string]struct{ fragment, label string }{
	"assignVariableTypes":    {"area := Measure(shape)", "int"},
	"compositeLiteralFields": {"Pair{1, 2}", "Left:"},
	"compositeLiteralTypes":  {"[]Pair{{3, 4}}", "Pair"},
	"constantValues":         {"Red Color = iota\n\tGreen", "= 1"},
	"functionTypeParameters": {"Largest(1, 2)", "[int]"},
	"ignoredError":           {"os.Remove(\"baseline-missing-file\")", "ignore error"},
	"parameterNames":         {"Sum(1, 2)", "a:"},
	"rangeVariableTypes":     {"for _, sq := range", "Square"},
}

func runBaselineHints(t *testing.T, ctx context.Context, frozen *parity.Contract, e *baselineEditor, run func(string, func(*testing.T))) {
	t.Helper()
	for _, hint := range frozen.Hints {
		run("hint/"+hint.Hint, func(t *testing.T) {
			c := qt.New(t)
			where, ok := baselineHints[hint.Hint]
			c.Assert(ok, qt.IsTrue, qt.Commentf("no fragment for %s", hint.Hint))
			rng := span(t, "shapes.go", where.fragment)
			// A hint may follow the fragment on its last line.
			rng.End = baselinePosition{Line: rng.End.Line + 1}
			var hints []struct {
				Label json.RawMessage `json:"label"`
			}
			c.Assert(json.Unmarshal(e.call(t, ctx, "textDocument/inlayHint", map[string]any{"textDocument": e.document("shapes.go"), "range": rng}), &hints), qt.IsNil)
			var labels []string
			for _, h := range hints {
				var parts []struct{ Value string }
				var text string
				if json.Unmarshal(h.Label, &parts) == nil {
					for _, part := range parts {
						text += part.Value
					}
				} else {
					c.Assert(json.Unmarshal(h.Label, &text), qt.IsNil)
				}
				labels = append(labels, text)
			}
			c.Assert(slices.ContainsFunc(labels, func(label string) bool { return strings.Contains(label, where.label) }), qt.IsTrue,
				qt.Commentf("%s labels %q", hint.Hint, labels))
		})
	}
}

// runBaselineShutdown ends the sessions. It runs last.
func runBaselineShutdown(t *testing.T, ctx context.Context, f *editorFixture, e *baselineEditor, initialize map[string]any, run func(string, func(*testing.T))) {
	t.Helper()
	run("lsp/workspace/didChangeWorkspaceFolders", func(t *testing.T) {
		// A second editor observes the refusal, so this session stays usable
		// for the remaining cases.
		other := openBaselineEditor(t, ctx, f, initialize, nil)
		other.notify(t, ctx, "workspace/didChangeWorkspaceFolders", map[string]any{"event": map[string]any{
			"added": []any{map[string]any{"uri": keeper.FileURI(t.TempDir()), "name": "other"}}, "removed": []any{}}})
		err := other.client.Call(ctx, "workspace/symbol", map[string]any{"query": "Describe"}, new(json.RawMessage))
		qt.New(t).Assert(err, qt.IsNotNil)
	})
	run("lsp/shutdown", func(t *testing.T) {
		qt.New(t).Assert(string(e.call(t, ctx, "shutdown", nil)), qt.Equals, "null")
	})
	run("lsp/exit", func(t *testing.T) {
		e.notify(t, ctx, "exit", nil)
	})
}

func runBaselineServer(t *testing.T, ctx context.Context, f *editorFixture, frozen *parity.Contract, e *baselineEditor, initialize map[string]any, run func(string, func(*testing.T))) {
	t.Helper()
	// Some server messages need a trigger; the rest have been sent by now.
	triggers := map[string]func(t *testing.T) *baselineEditor{
		// Opening a file of the nested module adds a view. The backend
		// registers the new watch patterns and then unregisters the old ones.
		// A go.mod created while the session runs would instead start a new
		// native session, so the module exists from the start.
		"client/unregisterCapability": func(t *testing.T) *baselineEditor {
			e.notify(t, ctx, "textDocument/didOpen", map[string]any{"textDocument": map[string]any{
				"uri": e.uri("nested/nested.go"), "languageId": "go", "version": 1, "text": baselineFiles["nested/nested.go"]}})
			return e
		},
		// An unknown setting is reported once the session is initialized.
		// The keeper treats that report as a failed load.
		"window/showMessage": func(t *testing.T) *baselineEditor {
			options, ok := initialize["initializationOptions"].(map[string]any)
			qt.New(t).Assert(ok, qt.IsTrue)
			settings := maps.Clone(options)
			settings["noSuchSetting"] = true
			other, err := startBaselineEditor(t, ctx, f, initialize, settings)
			qt.New(t).Assert(err, qt.ErrorMatches, `(?s).*noSuchSetting.*`)
			return other
		},
	}
	for _, method := range frozen.Methods {
		if method.Direction != "server" || method.Status == parity.Excluded {
			continue
		}
		run("server/"+method.Method, func(t *testing.T) {
			editor := e
			if trigger, ok := triggers[method.Method]; ok {
				editor = trigger(t)
			}
			editor.connection.awaitMessage(t, ctx, method.Method, nil)
		})
	}
}

// Both v0.24 options control actions whose commands goplsd refuses.
// v0.25 reports an unknown option even when an editor sends false.
func checkMoveSettings(t *testing.T, ctx context.Context, f *editorFixture, frozen *parity.Contract, initialize map[string]any, embedded bool) {
	t.Helper()
	c := qt.New(t)
	options, ok := initialize["initializationOptions"].(map[string]any)
	c.Assert(ok, qt.IsTrue)
	for _, key := range []string{"moveType", "moveDeclaration"} {
		setting := slices.IndexFunc(frozen.Settings, func(s parity.Setting) bool { return s.Setting == key })
		c.Assert(setting >= 0, qt.IsTrue)
		c.Assert(frozen.Settings[setting].Status, qt.Equals, parity.Excluded)
		action := slices.IndexFunc(frozen.CodeActions, func(a parity.CodeAction) bool { return a.Kind == "refactor.move."+key })
		c.Assert(action >= 0, qt.IsTrue)
		c.Assert(frozen.CodeActions[action].Status, qt.Equals, parity.Excluded)
		for _, value := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s=%t", key, value), func(t *testing.T) {
				settings := maps.Clone(options)
				settings[key] = value
				other, err := startBaselineEditor(t, ctx, f, initialize, settings)
				if embedded {
					qt.New(t).Assert(err, qt.ErrorMatches, `(?s).*`+key+`.*unexpected setting.*`)
					other.connection.awaitMessage(t, ctx, "window/showMessage", nil)
				} else {
					qt.New(t).Assert(err, qt.IsNil)
				}
			})
		}
	}
}
