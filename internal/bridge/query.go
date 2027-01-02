package bridge

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
)

// queryTool answers several questions in one call. An agent would otherwise
// put them into one shell command with grep and sed, which looks cheaper to it
// than one call for each.
const queryTool = "go_query"

// ShellKey in the metadata of a call of go_query asks for an answer that the
// shell of an agent shows as a whole. In the result, it is the number of parts
// that are cut.
const ShellKey = "go-extras.github.io/goplsd/shell"

// IncompleteKey in the metadata of such a result says that there was no time to
// find all errors.
const IncompleteKey = "go-extras.github.io/goplsd/incomplete"

const (
	usesTool  = "go_symbol_references"
	callsTool = "go_call_hierarchy"
	errorTool = "go_diagnostics"

	maxQueries      = 20
	maxQueryParts   = 40 // calls of the single tools
	maxFunctions    = 10 // in the lines of one question about calls
	parallelParts   = 4  // of one client, and as many from the source files
	overloadPause   = 50 * time.Millisecond
	maxOverloads    = 40
	maxQueryText    = 60 << 10
	maxShellText    = 28 << 10        // Claude Code shows 30,000 characters.
	queryMargin     = 2 * time.Second // to write the answer if a part takes too long
	maxQueryRoot    = maxShellText / 4
	maxQueryTitle   = 300 // with the names or the path of a question
	maxQueryCall    = 160 // in the note about a part that is cut
	queryCutNote    = 300 // with the call
	allLines        = ":1-999999999"
	queryExample    = `{"queries":[{"symbol":"Lease.Release","show":["source","references"]},{"symbol":"internal/cli/cli.go:133"},{"file":"internal/bridge"},{"search":"Open|Close"}]}`
	queryArguments  = "Each query has one of symbol, file, package and search, as in " + queryExample
	partialNotice   = "PARTIAL ANSWER from the source files, without type information. It can miss "
	queryAboutTools = "Answers several questions about Go code in one call. Use it instead of grep, rg, sed or cat on Go files, and put all that you want to know next into one call:\n" + queryExample + `

Each query names one thing:
- symbol: a function, method, type, field, variable or constant, such as Foo, T.Method or lib.Foo, or several, such as Foo|T.Method. It can also be a place from an error message, such as internal/cli/cli.go:133 or cli.go:120-160. By default you get its source. show selects source, references (all uses, also through interfaces), callers and callees.
- file: a Go file or the directory of a package. You get its declarations with signatures and lines. show also selects the source of a file and diagnostics, the compiler errors in the whole module. {"show":["diagnostics"]} needs no file. Together with symbol, it is the file or the package in which the symbol means that.
- package: an import path, also of a dependency or the standard library. You get its API.
- search: a part of a name, if you do not know it exactly.

A query that fails does not affect the others.`
)

// asked is one question of a call.
type asked struct {
	Symbol  string   `json:"symbol"`
	File    string   `json:"file"`
	Package string   `json:"package"`
	Search  string   `json:"search"`
	Tests   bool     `json:"include_tests"`
	Show    []string `json:"show"`
}

// queryPart is one call of a single tool, and its answer.
type queryPart struct {
	title     string
	tool      string
	arguments map[string]any
	texts     []string
	canMiss   string // of a partial answer
	reason    string // for a partial answer
	note      string // before an answer that is not exactly what the question asks for
	advice    string // after a failure
	failed    bool
	loading   bool        // It failed because the project is not loaded yet.
	separate  []queryPart // the questions that this one joins
	split     bool        // They have their own answers.
	position  int         // among the questions
	pattern   string      // the directory of a pattern such as sub/...
	forget    func()
}

func queryDefinition() *mcp.Tool {
	text := func(description string) map[string]any {
		return map[string]any{"type": "string", "description": description}
	}
	return &mcp.Tool{Name: queryTool, Description: queryAboutTools, InputSchema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"queries": map[string]any{
				"type": "array", "minItems": 1, "maxItems": maxQueries,
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"symbol":        text("a name, several with | between them, or a place such as cli.go:133"),
						"file":          text("a Go file or the directory of a package"),
						"package":       text("an import path"),
						"search":        text("a part of a name"),
						"include_tests": map[string]any{"type": "boolean", "description": "for search, callers and callees: also look in _test.go files"},
						"show": map[string]any{
							"type": "array", "description": "for a symbol: source (default), references, callers, callees; for a file: outline (default), source, diagnostics",
							"items": map[string]any{"type": "string", "enum": []string{showSource, showReferences, showCallers, showCallees, showOutline, showDiagnostics}},
						},
					},
					"additionalProperties": false,
				},
			},
		},
		"required": []string{"queries"}, "additionalProperties": false,
	}}
}

const (
	showSource      = "source"
	showReferences  = "references"
	showCallers     = "callers"
	showCallees     = "callees"
	showOutline     = "outline"
	showDiagnostics = "diagnostics"
)

// query answers all questions of a call. It uses the single tools, so an
// answer is the same as theirs.
func (c *connection) query(ctx context.Context, request mcp.Request, params *mcp.CallToolParamsRaw, minimum uint64, short bool) (*mcp.CallToolResult, error) {
	parts, wrong := partsOf(params.Arguments)
	if wrong != "" {
		return problem(wrong), nil
	}
	answering := ctx
	if end, ok := ctx.Deadline(); ok {
		var stop context.CancelFunc
		answering, stop = context.WithDeadline(ctx, end.Add(-min(queryMargin, time.Until(end)/4)))
		defer stop()
	}
	answering, end := withSourceReserve(answering)
	defer end()
	parts = separated(c.answerParts(answering, parts, func(part *queryPart) {
		c.answerPart(answering, part, params.Meta, minimum, short)
	}))
	forget := func(sent bool) {
		for _, part := range parts {
			if part.forget != nil && !sent {
				part.forget()
			}
		}
	}
	if err := ctx.Err(); err != nil {
		forget(false)
		return nil, err
	}
	delivery, stop := context.WithoutCancel(ctx), context.CancelFunc(func() {})
	if end, ok := ctx.Deadline(); ok {
		delivery, stop = context.WithDeadline(delivery, end)
	}
	if err := c.wire.pin(request, delivery, func(sent bool) { forget(sent); stop() }); err != nil {
		forget(false)
		stop()
		return nil, err
	}
	failed := !slices.ContainsFunc(parts, func(part queryPart) bool { return !part.failed })
	shell := params.Meta[ShellKey] == true
	text, cut := writeParts(parts, shell)
	result := &mcp.CallToolResult{IsError: failed, Content: []mcp.Content{&mcp.TextContent{Text: text}}}
	if shell {
		result.Meta = make(mcp.Meta)
		if cut != 0 {
			result.Meta[ShellKey] = cut
		}
		if slices.ContainsFunc(parts, queryPart.lacksErrors) {
			result.Meta[IncompleteKey] = true
		}
	}
	return result, nil
}

// answerParts answers all parts and joins those about the errors of a module.
// While a project loads, the tools with a partial answer do not wait for it. If
// another part has to wait, the complete answers usually come at the same time,
// so these tools wait, too. But they begin early enough for a partial answer. In
// a loaded project, nothing waits.
func (c *connection) answerParts(ctx context.Context, parts []queryPart, answer func(*queryPart)) []queryPart {
	// The service admits only a few calls of one client at a time.
	within := func(slots chan struct{}, part *queryPart) {
		slots <- struct{}{}
		defer func() { <-slots }()
		answer(part)
	}
	run := func(group *sync.WaitGroup, slots chan struct{}, part *queryPart) {
		group.Go(func() {
			within(slots, part)
			if !part.failed || part.loading || ctx.Err() != nil {
				return
			}
			// A file that does not exist, or one of another project, must not
			// take the answer from the others, and neither must a slow one.
			part.split = len(part.separate) != 0
			for i := range part.separate {
				group.Go(func() { within(slots, &part.separate[i]) })
			}
		})
	}
	c.mu.Lock()
	attached := c.workspace.State == stateAttached
	c.mu.Unlock()
	var all, waiting sync.WaitGroup
	loaded := make(chan struct{})
	start := func(part *queryPart) {
		switch {
		case part.failed:
		case part.needsNoProject():
			run(&all, c.sourceParts, part)
		case attached && part.arguments["dir"] == nil && !part.selectsProject():
			slots := c.parts
			if slices.Contains(c.sourceTools(), part.tool) {
				slots = c.sourceParts // Slow questions without a partial answer must not take their time.
			}
			run(&all, slots, part)
		case slices.Contains(c.sourceTools(), part.tool):
			all.Go(func() {
				early := time.NewTimer(patience(ctx))
				defer early.Stop()
				select {
				case <-loaded:
				case <-early.C:
				}
				within(c.sourceParts, part)
			})
		default:
			run(&waiting, c.parts, part)
		}
	}
	var errorParts, joined []queryPart
	parts = slices.DeleteFunc(slices.Clone(parts), func(part queryPart) bool {
		if part.tool != errorTool {
			return false
		}
		errorParts = append(errorParts, part)
		return true
	})
	for i := range parts {
		start(&parts[i])
	}
	// This looks for modules on the disk, and no other question waits for it.
	waiting.Go(func() {
		joined = c.joinErrors(c.locatePatterns(ctx, errorParts))
		for i := range joined {
			start(&joined[i])
		}
	})
	waiting.Wait()
	close(loaded)
	all.Wait()
	return append(parts, joined...)
}

// needsNoProject reports whether the saved files always have the complete
// answer.
func (p *queryPart) needsNoProject() bool {
	data, err := json.Marshal(p.arguments)
	return err == nil && asksForOutline(&mcp.CallToolParamsRaw{Name: p.tool, Arguments: data})
}

// answerPart calls one tool. If the project changes just then, it repeats the
// call once. If other calls of the client are in the way, it waits for them.
func (c *connection) answerPart(ctx context.Context, part *queryPart, meta mcp.Meta, minimum uint64, short bool) {
	if part.failed {
		return
	}
	data, err := json.Marshal(part.arguments)
	for overloads, repeated := 0, false; err == nil; {
		if err = c.tryPart(ctx, part, &mcp.CallToolParamsRaw{Name: part.tool, Arguments: data, Meta: meta}, minimum, short); err == nil {
			return
		}
		if several, ok := errors.AsType[*severalFunctions](err); ok && len(several.names) != 0 {
			c.answerFunctions(ctx, part, several, meta, minimum, short)
			return
		}
		switch failure, ok := errors.AsType[*contract.Error](err); {
		case !ok || ctx.Err() != nil:
		case failure.Data().Code == contract.CodeOverloaded && overloads < maxOverloads:
			overloads++
			timer := time.NewTimer(overloadPause)
			select {
			case <-timer.C:
				err = nil
			case <-ctx.Done():
				timer.Stop()
			}
		case !repeated && failure.Data().Code == contract.CodeStaleGeneration:
			repeated, err = true, nil
		}
	}
	if reason, ok := errors.AsType[*contract.Error](err); ok {
		part.loading = reason.Data().Code == contract.CodeNotReady
	}
	failure, err := toolFailure("tools/call", err)
	if err != nil {
		part.fail(err.Error())
		return
	}
	if result, ok := failure.(*mcp.CallToolResult); ok {
		part.take(result)
	}
}

// answerFunctions answers one question about calls for each function in its
// lines. The tool itself takes only one function.
func (c *connection) answerFunctions(ctx context.Context, part *queryPart, several *severalFunctions, meta mcp.Meta, minimum uint64, short bool) {
	names := several.names[:min(maxFunctions, len(several.names))]
	var forget []func()
	part.failed = true
	for i, name := range names {
		one := queryPart{tool: part.tool, arguments: maps.Clone(part.arguments)}
		one.arguments["symbol"], one.arguments["file"] = name, several.file
		c.answerPart(ctx, &one, meta, minimum, short)
		if one.failed && one.loading {
			// The others would wait for the same load.
			part.loading = part.failed
			part.texts = append(part.texts, one.texts...)
			names = names[:i]
			break
		}
		part.failed = part.failed && one.failed
		if part.canMiss == "" {
			part.canMiss, part.reason = one.canMiss, one.reason
		}
		if one.forget != nil {
			forget = append(forget, one.forget)
		}
		part.texts = append(part.texts, strings.Trim(strings.Join(one.texts, "\n"), "\n")+"\n")
	}
	if rest := several.names[len(names):]; len(rest) != 0 && !part.loading {
		part.texts = append(part.texts, "Not answered for the other functions in these lines: "+strings.Join(rest, ", "))
	}
	part.forget = func() {
		for _, undo := range forget {
			undo()
		}
	}
}

func (c *connection) tryPart(ctx context.Context, part *queryPart, call *mcp.CallToolParamsRaw, minimum uint64, short bool) error {
	started := time.Now()
	answer, err := c.callGo(ctx, call, minimum, short)
	if err == nil {
		part.take(answer.result)
		part.forget, answer.forget = answer.forget, nil
		c.endAnswer(answer, false)
	}
	if c.observer != nil {
		c.observer.Request(opaqueID(), c.clientID, "tools/call", answer.meta, time.Since(started), err)
	}
	return err
}

// lacksErrors reports whether the engine had no time to find all errors.
func (p queryPart) lacksErrors() bool {
	return p.tool == errorTool && !p.failed && slices.ContainsFunc(p.texts, func(text string) bool { return strings.Contains("\n"+text, "\n"+incompleteErrors) })
}

func (p *queryPart) fail(text string) { p.failed, p.texts = true, []string{text} }

func (p *queryPart) take(result *mcp.CallToolResult) {
	p.failed = result.IsError
	if !p.failed && p.note != "" {
		p.texts = append(p.texts, p.note)
	}
	details, isPartial := result.Meta[PartialMetadataKey].(partial)
	for i, content := range result.Content {
		text, ok := content.(*mcp.TextContent)
		if !ok {
			continue
		}
		if i == 0 && isPartial {
			p.canMiss = details.CanMiss
			p.reason = strings.TrimSpace(strings.TrimPrefix(text.Text, partialNotice+details.CanMiss+"."))
			continue
		}
		p.texts = append(p.texts, text.Text)
	}
	if p.failed && p.advice != "" {
		p.texts = append(p.texts, p.advice)
	}
}

// partsOf returns the calls that answer the questions, or what is wrong with
// all of them. A problem of one question is its answer.
func partsOf(arguments json.RawMessage) (parts []queryPart, wrong string) {
	var call struct {
		asked           // Without queries, the call is one itself.
		Queries []asked `json:"queries"`
		Dir     string  `json:"dir"`
	}
	decoder := json.NewDecoder(bytes.NewReader(arguments))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&call); err != nil {
		return nil, "goplsd does not understand the arguments. " + queryArguments
	}
	if len(call.Queries) == 0 {
		call.Queries = []asked{call.asked}
	}
	if len(call.Queries) > maxQueries {
		return nil, fmt.Sprintf("A call can have up to %d queries, and this one has %d.", maxQueries, len(call.Queries))
	}
	for i, question := range call.Queries {
		next := question.clear().parts()
		for j := range next {
			next[j].title = fmt.Sprintf("%d. %s", i+1, next[j].title)
			if call.Dir != "" && !next[j].selectsProject() {
				next[j].arguments["dir"] = call.Dir
			}
		}
		parts = append(parts, next...)
	}
	for i := range parts {
		parts[i].position = i
	}
	if len(parts) > maxQueryParts {
		return nil, fmt.Sprintf("This call asks for %d answers, and the limit is %d. Make several calls.", len(parts), maxQueryParts)
	}
	return parts, ""
}

// joinErrors makes one question of those for the errors in a module. The tool
// lists the errors of all packages each time.
func (c *connection) joinErrors(parts []queryPart) []queryPart {
	first := make(map[string]int) // of each module
	joined := make([]queryPart, 0, len(parts))
	for _, part := range parts {
		if part.failed {
			joined = append(joined, part)
			continue
		}
		module := c.moduleOfErrors(part)
		at, known := first[module]
		if !known {
			first[module] = len(joined)
			joined = append(joined, part)
			continue
		}
		joined[at] = joined[at].join(part)
	}
	return joined
}

// moduleOfErrors returns the directory of the module that a question for errors
// is about. Files of the project can have a relative path.
func (c *connection) moduleOfErrors(part queryPart) string {
	files, _ := part.arguments["files"].([]string) //nolint:errcheck // Without files, it asks for the module.
	within, _ := part.arguments["dir"].(string)    //nolint:errcheck // Without it, this is the own project.
	if len(files) != 0 && absolutePath(files[0]) != "" {
		within = files[0]
	}
	if within = absolutePath(within); within == "" {
		within = c.inProject(".")
	}
	if within == "" {
		return "" // The project is not known yet.
	}
	directory := cmp.Or(moduleOf(within), within)
	if canonical, err := project.CanonicalPath(directory); err == nil {
		return canonical
	}
	return directory
}

// join adds a question for errors to another one about the same module. It keeps
// both, for the case that one of them has no answer.
func (p queryPart) join(other queryPart) queryPart {
	joined := p
	joined.separate = append(slices.Clip(p.separate), other)
	if len(p.separate) == 0 {
		joined.separate = []queryPart{p, other}
	}
	number, title, _ := strings.Cut(other.title, ". ")
	numbers, titles, _ := strings.Cut(p.title, ". ")
	joined.title = numbers + ", " + number + ". " + titles + ", " + strings.TrimPrefix(title, errorTitle)
	joined.arguments = maps.Clone(p.arguments)
	files, _ := p.arguments["files"].([]string)      //nolint:errcheck // Without files, it asks for the module.
	others, _ := other.arguments["files"].([]string) //nolint:errcheck // As above.
	if files = slices.Concat(files, others); len(files) != 0 {
		joined.arguments["files"] = files
	}
	if directory, ok := other.arguments["dir"]; ok {
		joined.arguments["dir"] = directory // for the relative paths
	}
	return joined
}

// separated replaces the joined questions without a common answer by those that
// they consist of. The answers keep the order of the questions.
func separated(parts []queryPart) []queryPart {
	var all []queryPart
	for _, part := range parts {
		if !part.split {
			all = append(all, part)
			continue
		}
		if part.forget != nil {
			part.forget()
		}
		all = append(all, part.separate...)
	}
	slices.SortStableFunc(all, func(a, b queryPart) int { return cmp.Compare(a.position, b.position) })
	return all
}

// locatePatterns selects the module of a pattern such as sub/... by its
// directory, which can have a module of its own.
func (c *connection) locatePatterns(ctx context.Context, parts []queryPart) []queryPart {
	for i := range parts {
		part := &parts[i]
		if part.pattern == "" {
			continue
		}
		directory := absolutePath(part.pattern)
		if directory == "" {
			root, _ := part.arguments["dir"].(string) //nolint:errcheck // Without it, this is the own project.
			if root = absolutePath(root); root != "" {
				root = cmp.Or(moduleOf(root), root)
			} else if err := c.awaitTarget(ctx); err == nil {
				root = c.inProject(".")
			}
			if root == "" {
				part.fail("The project is not known yet. Repeat the call.")
				continue
			}
			directory = filepath.Join(root, part.pattern)
		}
		if info, err := os.Stat(directory); err != nil || !info.IsDir() {
			part.fail(fmt.Sprintf("`%s` is no directory.", filepath.ToSlash(directory)))
			continue
		}
		part.arguments["dir"] = directory
	}
	return parts
}

// selectsProject reports whether the arguments have an absolute path. It can
// belong to another project than the dir of the call.
func (p *queryPart) selectsProject() bool {
	data, err := json.Marshal(p.arguments)
	if err != nil || p.arguments == nil {
		return true
	}
	named, _, err := placesOf(&mcp.CallToolParamsRaw{Name: p.tool, Arguments: data})
	return err != nil || len(named.paths) != 0
}

// clear moves a place or a file to its argument. The meaning is the same in
// the other one.
func (q asked) clear() asked {
	switch next := q; {
	case q.Symbol == "" && isPosition(q.File):
		next.Symbol, next.File = q.File, ""
		return next
	case q.File == "" && filepath.Ext(q.Symbol) == ".go":
		next.Symbol, next.File = "", q.Symbol
		return next
	case q.File == "" && IsPath(q.Symbol):
		next.Symbol, next.File = "", q.Symbol
		return next
	case q.File == "":
		if place, name, ok := SymbolIn(q.Symbol); ok {
			next.File, next.Symbol = place, name
		} else if match := symbolIn.FindStringSubmatch(q.Symbol); match != nil {
			// Without a separator, store in store:Open|Close is the name of a package.
			next.Symbol = match[1] + "." + strings.ReplaceAll(match[2], "|", "|"+match[1]+".")
		}
		return next
	}
	return q
}

// IsPath reports whether a question can only mean a path, whether it exists or
// not. A symbol with an import path has a dot after the last separator.
func IsPath(question string) bool {
	if question == "." || question == ".." {
		return true
	}
	if _, _, ok := SymbolIn(question); ok || isPosition(question) || strings.Contains(question, "|") {
		return false
	}
	directory, last := filepath.Split(question)
	return directory != "" && (!strings.Contains(last, ".") || onlyPath(question))
}

// onlyPath reports whether a path cannot be an import path.
func onlyPath(path string) bool {
	return filepath.IsAbs(path) || strings.HasPrefix(path, ".")
}

func (q asked) parts() []queryPart {
	named := 0
	for _, value := range []string{q.Symbol, q.Package, q.Search} {
		if value != "" {
			named++
		}
	}
	if q.File != "" && q.Symbol == "" {
		named++
	}
	if named != 1 && (named != 0 || !slices.Equal(q.Show, []string{showDiagnostics})) {
		return wrongQuestion("This query is not clear. " + queryArguments)
	}
	show := slices.Compact(slices.Sorted(slices.Values(q.Show)))
	switch {
	case named == 0:
		return []queryPart{errorsOfModule("")}
	case q.Symbol != "":
		if len(show) == 0 {
			show = []string{showSource}
		}
		return q.aboutSymbol(show)
	case q.File != "":
		if len(show) == 0 {
			show = []string{showOutline}
		}
		return q.aboutFile(show)
	case q.Package != "":
		return []queryPart{{title: "package " + q.Package, tool: "go_package_api", arguments: map[string]any{"packagePaths": []string{q.Package}}}}
	default:
		return []queryPart{{title: "search " + q.Search, tool: "go_search", arguments: map[string]any{"query": q.Search, "include_tests": q.Tests}}}
	}
}

func wrongQuestion(text string) []queryPart {
	return []queryPart{{title: "not answered", failed: true, texts: []string{text}}}
}

// symbolIn is a name after a file or the directory of a package.
var symbolIn = regexp.MustCompile(`^([^|]+):([\pL_].*)$`)

// SymbolIn splits a name such as store.go:Open or internal/store:Open.
func SymbolIn(symbol string) (place, name string, ok bool) {
	match := symbolIn.FindStringSubmatch(symbol)
	if match == nil || filepath.Ext(match[1]) != ".go" && !strings.ContainsAny(match[1], "/"+string(filepath.Separator)) && match[1] != "." && match[1] != ".." {
		return "", "", false
	}
	return match[1], match[2], true
}

func (q asked) aboutSymbol(show []string) []queryPart {
	var names, places []string
	for name := range strings.SplitSeq(q.Symbol, "|") {
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		if isPosition(name) {
			places = append(places, name)
		} else {
			names = append(names, name)
		}
	}
	if len(names)+len(places) == 0 {
		return wrongQuestion("This query is not clear. " + queryArguments)
	}
	var parts []queryPart
	add := func(tool, title, symbol string, arguments map[string]any) {
		if q.File != "" && !isPosition(symbol) {
			arguments["file"] = q.File
		}
		parts = append(parts, queryPart{title: title + " " + symbol, tool: tool, arguments: arguments})
	}
	// The source comes first, whatever the order of the call.
	for _, kind := range []string{showSource, showReferences, showCallers, showCallees} {
		if !slices.Contains(show, kind) {
			continue
		}
		switch kind {
		case showSource:
			for _, group := range [][]string{names, places} {
				if len(group) != 0 {
					add(outlineTool, kind+" of", strings.Join(group, "|"), map[string]any{"symbols": group})
				}
			}
		case showReferences:
			if len(names) != 0 {
				add(usesTool, kind+" of", strings.Join(names, "|"), map[string]any{"symbol": strings.Join(names, "|")})
			}
			for _, place := range places {
				add(usesTool, kind+" of", place, map[string]any{"symbol": place})
			}
		default:
			for _, name := range slices.Concat(names, places) {
				arguments := map[string]any{"symbol": name, "direction": kind}
				if q.Tests {
					arguments["include_tests"] = true
				}
				add(callsTool, kind+" of", name, arguments)
			}
		}
	}
	if slices.Contains(show, showOutline) || slices.Contains(show, showDiagnostics) {
		parts = append(parts, wrongQuestion("For a symbol, show has source, references, callers and callees. For the declarations or the errors of a file, name only the file.")...)
	}
	return parts
}

const errorTitle = "diagnostics of "

// errorsOfModule asks for the errors in the module with a directory, or in the
// one of the call.
func errorsOfModule(directory string) queryPart {
	part := queryPart{title: errorTitle + "the module", tool: errorTool, arguments: make(map[string]any)}
	if directory = cmp.Or(absolutePath(directory), filepath.Clean(directory)); directory != "." {
		part.pattern = directory
	}
	return part
}

func (q asked) aboutErrors() queryPart {
	if directory, all := strings.CutSuffix(filepath.ToSlash(q.File), "/..."); all {
		return errorsOfModule(directory)
	}
	return queryPart{title: errorTitle + q.File, tool: errorTool, arguments: map[string]any{"files": []string{q.File}}}
}

func (q asked) aboutFile(show []string) []queryPart {
	var parts []queryPart
	var unnamed []string // kinds of answers that need a symbol
	outline := -1
	for _, kind := range show {
		switch kind {
		case showOutline:
			outline = len(parts)
			parts = append(parts, queryPart{title: "declarations of " + q.File, tool: outlineTool, arguments: map[string]any{"file": q.File}})
		case showDiagnostics:
			parts = append(parts, q.aboutErrors())
		case showSource:
			if filepath.Ext(q.File) != ".go" {
				unnamed = append(unnamed, kind)
				continue
			}
			parts = append(parts, queryPart{title: "source of " + q.File, tool: outlineTool, arguments: map[string]any{"symbols": []string{q.File + allLines}}})
		default:
			unnamed = append(unnamed, kind)
		}
	}
	if len(unnamed) != 0 {
		// The declarations have the names for the next question.
		if outline < 0 {
			outline = len(parts)
			parts = append(parts, q.aboutFile([]string{showOutline})...)
		}
		parts[outline].note = "For " + strings.Join(unnamed, " and ") + ", name a symbol, such as one of these."
	}
	if outline >= 0 && filepath.Ext(q.File) != ".go" && !onlyPath(q.File) {
		parts[outline].advice = "If this is an import path, ask for it as a package."
	}
	return parts
}

// relativeRoot is the sentence with which the answers begin or which ends one
// of their headings.
var relativeRoot = regexp.MustCompile(`(?: ?Paths are|,) relative to (.+)$`)

// editHeadings edits the lines of an answer that are not code or results.
func editHeadings(text string, edit func(string) string) string {
	lines := strings.Split(text, "\n")
	code := false
	for i, line := range lines {
		if strings.HasPrefix(line, "```") {
			code = !code
		} else if !code && strings.TrimLeft(line, " \t") == line {
			lines[i] = edit(line)
		}
	}
	return strings.Join(lines, "\n")
}

// writeParts joins the answers. What they have in common comes once. It also
// returns the number of answers that are cut.
func writeParts(parts []queryPart, shell bool) (answer string, cut int) {
	size := maxQueryText
	if shell {
		size = maxShellText
	}
	var head strings.Builder
	root, reason := "", ""
	for _, part := range parts {
		for _, text := range part.texts {
			editHeadings(text, func(line string) string {
				// The text of a question can look like the sentence, too.
				if match := relativeRoot.FindStringSubmatch(line); match != nil && root == "" &&
					len(match[1]) <= maxQueryRoot && filepath.IsAbs(filepath.FromSlash(match[1])) {
					root = match[1]
				}
				return line
			})
		}
		if part.canMiss != "" && reason == "" {
			reason = part.reason
			head.WriteString("PARTIAL ANSWER in the parts that say so. They come from the source files, without type information. " + reason + "\n")
		}
	}
	if root != "" {
		head.WriteString("Paths are relative to " + root + "\n")
	}
	said := make(map[string]bool)
	bodies := make([]string, len(parts))
	loading := false
	for i, part := range parts {
		var kept []string
		if part.loading && loading {
			bodies[i] = "The project is still loading, as above.\n"
			continue
		}
		loading = loading || part.loading
		if part.canMiss != "" {
			kept = append(kept, "PARTIAL ANSWER. It can miss "+part.canMiss+".")
		}
		for j, text := range part.texts {
			if root != "" {
				text = editHeadings(text, func(line string) string {
					if match := relativeRoot.FindStringSubmatchIndex(line); match != nil && line[match[2]:] == root {
						return line[:match[0]]
					}
					return line
				})
			}
			text = strings.Trim(text, "\n")
			if text == "" || j+1 < len(part.texts) && said[text] {
				continue // a note that an earlier part has, too
			}
			said[text] = true
			kept = append(kept, text)
		}
		bodies[i] = strings.Join(kept, "\n") + "\n"
	}
	titles := make([]string, len(parts))
	room := size - head.Len()
	// A title can have several paths, as in "source of /a/b.go:3|/a/c.go:4".
	below := regexp.MustCompile(`(^|[ |])` + regexp.QuoteMeta(strings.TrimSuffix(root, "/")+"/"))
	for i, part := range parts {
		title := part.title
		if root != "" {
			title = below.ReplaceAllString(title, "$1")
		}
		titles[i] = "\n# " + shortened(title, maxQueryTitle)
		if part.failed {
			titles[i] += " (failed)"
		}
		titles[i] += "\n"
		room -= len(titles[i])
	}
	limit := partLimit(bodies, room, size)
	var text strings.Builder
	text.WriteString(head.String())
	for i, part := range parts {
		if len(bodies[i]) > limit {
			cut++
			bodies[i] = part.cut(bodies[i], limit, shell)
		}
		text.WriteString(titles[i] + bodies[i])
	}
	return strings.TrimLeft(text.String(), "\n"), cut
}

// shortened cuts the middle of a text, because a path has its file at the end.
func shortened(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	const dots = "..."
	end := limit / 2
	return strings.ToValidUTF8(text[:limit-end-len(dots)], "") + dots + strings.ToValidUTF8(text[len(text)-end:], "")
}

// partLimit returns the length up to which each part is complete, so that the
// long ones share the room that the short ones leave.
func partLimit(bodies []string, left, size int) int {
	lengths := make([]int, len(bodies))
	for i, body := range bodies {
		lengths[i] = len(body)
	}
	slices.Sort(lengths)
	for i, length := range lengths {
		share := left / (len(lengths) - i)
		if length > share {
			return share
		}
		left -= length
	}
	return size
}

func (p queryPart) cut(body string, limit int, shell bool) string {
	end := strings.LastIndexByte(body[:max(0, limit-queryCutNote)], '\n') + 1
	kept := body[:end]
	if strings.Count(kept, "```")%2 != 0 {
		kept += "```\n"
	}
	const why = "Cut, because the whole answer is long. "
	more := strings.Count(body[end:], "\n")
	if shell {
		return kept + fmt.Sprintf(why+"%d more lines follow. Ask for a smaller part, such as the lines 400-600 of a file.\n", more)
	}
	call := p.tool
	if data, err := json.Marshal(p.arguments); err == nil && len(call)+len(data) < maxQueryCall {
		call += " " + string(data)
	}
	return kept + fmt.Sprintf(why+"%d more lines are in the answer of %s\n", more, call)
}
