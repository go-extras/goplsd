package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/sourceview"
	"github.com/go-extras/goplsd/internal/watch"
)

// queryRouter has an answer from the source files for some tools. The others,
// such as go_symbol_references, have to wait for the project here. A position
// is about the function F of its file. In many.go, each line is a declaration, and
// those from line 20 on are types.
type queryRouter struct{ *checkoutRouter }

func (queryRouter) SourceTools() []string { return []string{"go_search", "go_symbol_source"} }

func (queryRouter) SourceAnswer(_ context.Context, selection Selection, tool string, arguments json.RawMessage) (SourceAnswer, error) {
	var named place
	if err := json.Unmarshal(arguments, &named); err != nil {
		return SourceAnswer{}, err
	}
	if tool == sourceview.PackageFile {
		if strings.HasSuffix(named.File, "absent") {
			return SourceAnswer{Text: "`absent` does not exist.\n", Failed: true}, nil
		}
		if strings.HasSuffix(named.File, "removed") {
			return SourceAnswer{Text: "`removed` does not exist.\n", Failed: true}, os.Remove(filepath.Join(selection.Root, "removed"))
		}
		var found SourceAnswer
		if len(named.Symbols) == 0 && !strings.HasSuffix(named.File, "above") {
			found.Declared = []sourceview.Declared{{File: named.File + "/a.go"}, {File: named.File + "/a_test.go"}}
		}
		for _, name := range named.Symbols {
			found.Declared = append(found.Declared, sourceview.Declared{File: "found.go", Name: "its." + name})
		}
		return found, nil
	}
	answer := SourceAnswer{Text: "Paths are relative to " + selection.Root + "\n\nfiles " + tool + " " + string(arguments) + "\n"}
	positions := sourceview.Positions(named.Symbols)
	for _, position := range positions {
		if strings.HasPrefix(filepath.Base(position.File), "absent") {
			return SourceAnswer{Text: "`absent.go` does not exist.\n", Failed: true}, nil
		}
		if position.File == "many.go" {
			for line := position.First; line <= position.Last; line++ {
				answer.Declared = append(answer.Declared, sourceview.Declared{File: position.File, Name: fmt.Sprintf("F%d", line), Function: line < 20})
			}
			continue
		}
		answer.Declared = append(answer.Declared, sourceview.Declared{File: position.File, Name: "F"})
	}
	if positions == nil && len(named.Symbols) != 0 {
		answer.CanMiss = "some things"
	}
	return answer, nil
}

func askedFor(texts ...string) string { return strings.Join(texts, "\n") + "\n" }

func TestQueryAnswersSeveralQuestions(t *testing.T) {
	t.Parallel()
	_, roots := checkouts(t, "main", "other")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := queryRouter{newCheckoutRouter(roots...)}
		client, closeClient := resilientClientOf(t, router, Selection{Root: roots[0]})
		there := filepath.Join(roots[1], "x.go")
		quoted, err := json.Marshal(there)
		c.Assert(err, qt.IsNil)
		place, err := json.Marshal(there + ":7")
		c.Assert(err, qt.IsNil)
		for _, test := range []struct{ name, arguments, want string }{
			{"names", `{"queries":[{"symbol":"T.M|G"}]}`, askedFor(`# 1. source of T.M|G`, `main {"symbols":["T.M","G"]}`)},
			{"names in a package", `{"queries":[{"symbol":"store:T.M|G"},{"symbol":"G","show":["callers"],"include_tests":true}]}`, askedFor(
				`# 1. source of store.T.M|store.G`, `main {"symbols":["store.T.M","store.G"]}`, ``,
				`# 2. callers of G`, `main {"direction":"callers","include_tests":true,"symbol":"G"}`)},
			{"without a list", `{"symbol":"G"}`, askedFor(`# 1. source of G`, `main {"symbols":["G"]}`)},
			{"everything about a name", `{"queries":[{"symbol":"G","file":"a.go","show":["callees","callers","references","source"]}]}`, askedFor(
				`# 1. source of G`, `main {"file":"a.go","symbols":["G"]}`, ``,
				`# 1. references of G`, `main {"file":"a.go","symbol":"G"}`, ``,
				`# 1. callers of G`, `main {"direction":"callers","file":"a.go","symbol":"G"}`, ``,
				`# 1. callees of G`, `main {"direction":"callees","file":"a.go","symbol":"G"}`)},
			{"position", `{"queries":[{"symbol":"G|a.go:7:3","show":["source","references"]}]}`, askedFor(
				`Paths are relative to `+roots[0], ``,
				`# 1. source of G`, `main {"symbols":["G"]}`, ``,
				`# 1. source of a.go:7:3`, `files go_symbol_source {"symbols":["a.go:7:3"]}`, ``,
				`# 1. references of G`, `main {"symbol":"G"}`, ``,
				`# 1. references of a.go:7:3`, `main {"file":"a.go","symbol":"F"}`)},
			{"several questions", `{"queries":[{"search":"Op|Cl"},{"search":"Op","include_tests":true},{"package":"errors"},{"file":"a.go","show":["diagnostics","outline"]}]}`, askedFor(
				`Paths are relative to `+roots[0], ``,
				`# 1. search Op|Cl`, `main {"include_tests":false,"query":"Op|Cl"}`, ``,
				`# 2. search Op`, `main {"include_tests":true,"query":"Op"}`, ``,
				`# 3. package errors`, `main {"packagePaths":["errors"]}`, ``,
				`# 4. diagnostics of a.go`, `main {"files":["a.go"]}`, ``,
				`# 4. declarations of a.go`, `files go_symbol_source {"file":"a.go"}`)},
			{"source of a file", `{"queries":[{"file":"a.go","show":["source"]}]}`, askedFor(
				`Paths are relative to `+roots[0], ``, `# 1. source of a.go`, `files go_symbol_source {"symbols":["a.go:1-999999999"]}`)},
			{"file in place of a symbol", `{"queries":[{"symbol":"a.go"},{"file":"a.go:3"}]}`, askedFor(
				`Paths are relative to `+roots[0], ``,
				`# 1. declarations of a.go`, `files go_symbol_source {"file":"a.go"}`, ``,
				`# 2. source of a.go:3`, `files go_symbol_source {"symbols":["a.go:3"]}`)},
			// A path selects its project, and dir is for the others.
			{"another project", `{"queries":[{"symbol":"G","file":` + string(quoted) + `},{"symbol":"G"},{"symbol":` + string(place) + `,"show":["references"]}]}`, askedFor(
				`# 1. source of G`, `other {"file":`+string(quoted)+`,"symbols":["G"]}`, ``,
				`# 2. source of G`, `main {"symbols":["G"]}`, ``,
				`# 3. references of `+there+`:7`, `other {"file":`+string(quoted)+`,"symbol":"F"}`)},
			{"dir", `{"queries":[{"symbol":"G"}],"dir":` + strings.TrimSuffix(string(quoted), filepathSuffix(c)) + `"}`, askedFor(`# 1. source of G`, `other {"symbols":["G"]}`)},
			// A problem of one question is its answer.
			{"wrong questions", `{"queries":[{"symbol":"absent.go:7|G","show":["references"]},{},{"symbol":"G","search":"G"},{"symbol":"G","show":["outline"]},{"file":"pkg","show":["source","callers"]}]}`, askedFor(
				`Paths are relative to `+roots[0], ``,
				`# 1. references of G`, `main {"symbol":"G"}`, ``,
				`# 1. references of absent.go:7 (failed)`, "`absent.go` does not exist.", ``,
				`# 2. not answered (failed)`, `This query is not clear. `+queryArguments, ``,
				`# 3. not answered (failed)`, `This query is not clear. `+queryArguments, ``,
				`# 4. not answered (failed)`, `For a symbol, show has source, references, callers and callees. For the declarations or the errors of a file, name only the file.`, ``,
				`# 5. declarations of pkg`, `For callers and source, name a symbol, such as one of these.`, `files go_symbol_source {"file":"pkg"}`)},
		} {
			var arguments map[string]any
			c.Assert(json.Unmarshal([]byte(test.arguments), &arguments), qt.IsNil, qt.Commentf(test.name))
			result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: queryTool, Arguments: arguments})
			c.Assert(err, qt.IsNil)
			c.Assert(result.Content, qt.HasLen, 1)
			text, ok := result.Content[0].(*mcp.TextContent)
			c.Assert(ok, qt.IsTrue)
			c.Check(text.Text, qt.Equals, test.want, qt.Commentf(test.name))
			c.Check(result.IsError, qt.IsFalse, qt.Commentf(test.name))
		}
		closeClient()
		c.Assert(router.released.Load(), qt.Equals, int32(2))
	})
}

// The tool for the errors lists those of the whole module each time.
func TestQueryAboutErrors(t *testing.T) {
	t.Parallel()
	_, roots := checkouts(t, "main", "other", "main/nested")
	for _, name := range []string{"pkg", "above", "removed"} {
		qt.New(t).Assert(os.Mkdir(filepath.Join(roots[0], name), 0o700), qt.IsNil)
	}
	in := func(root int, name string) string { return filepath.ToSlash(filepath.Join(roots[root], name)) }
	errorsOf := func(file string) map[string]any {
		return map[string]any{"file": file, "show": []string{"diagnostics"}}
	}
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		client, closeClient := resilientClientOf(t, queryRouter{newCheckoutRouter(roots[2], roots[0], roots[1])}, Selection{Root: roots[0]})
		defer closeClient()
		for _, test := range []struct {
			name    string
			queries []map[string]any
			dir     string
			want    string
		}{
			{name: "files", queries: []map[string]any{errorsOf("a.go"), {"symbol": "G"}, {"file": "b.go", "show": []string{"diagnostics"}}, errorsOf("c.go")}, want: askedFor(
				`# 1, 3, 4. diagnostics of a.go, b.go, c.go`, `main {"files":["a.go","b.go","c.go"]}`, ``,
				`# 2. source of G`, `main {"symbols":["G"]}`)},
			{name: "module", queries: []map[string]any{{"show": []string{"diagnostics"}}}, want: askedFor(`# 1. diagnostics of the module`, `main {}`)},
			{name: "pattern of the go command", queries: []map[string]any{errorsOf("./...")}, want: askedFor(`# 1. diagnostics of the module`, `main {}`)},
			{name: "pattern for a part of the module", queries: []map[string]any{errorsOf("pkg/...")}, want: askedFor(`# 1. diagnostics of the module`, `main {}`)},
			{name: "pattern for a module below", queries: []map[string]any{errorsOf("nested/..."), errorsOf("a.go")}, want: askedFor(
				`# 1. diagnostics of the module`, `nested {}`, ``, `# 2. diagnostics of a.go`, `main {"files":["a.go"]}`)},
			{name: "pattern with a URI", queries: []map[string]any{errorsOf(watch.PathURI(roots[1]) + "/...")}, want: askedFor(`# 1. diagnostics of the module`, `other {}`)},
			{name: "pattern in another module", queries: []map[string]any{errorsOf("./...")}, dir: in(1, ""), want: askedFor(`# 1. diagnostics of the module`, `other {}`)},
			{name: "module and file", queries: []map[string]any{errorsOf("./..."), errorsOf("a.go")}, want: askedFor(`# 1, 2. diagnostics of the module, a.go`, `main {"files":["a.go"]}`)},
			{name: "another module", queries: []map[string]any{errorsOf(in(1, "..."))}, want: askedFor(`# 1. diagnostics of the module`, `other {}`)},
			{name: "dir", queries: []map[string]any{{"show": []string{"diagnostics"}}}, dir: in(1, ""), want: askedFor(`# 1. diagnostics of the module`, `other {}`)},
			{name: "package", queries: []map[string]any{errorsOf("pkg")}, want: askedFor(`# 1. diagnostics of pkg`, `main {"files":["pkg/a.go","pkg/a_test.go"]}`)},
			{name: "directory without a package", queries: []map[string]any{errorsOf("above")}, want: askedFor(`# 1. diagnostics of above`, `main {}`)},
			{name: "directory that somebody removes just then", queries: []map[string]any{errorsOf("removed")}, want: askedFor(
				`# 1. diagnostics of removed (failed)`, "`removed` does not exist.")},
			{name: "relative and absolute path", queries: []map[string]any{errorsOf("a.go"), errorsOf(in(0, "b.go")), {"show": []string{"diagnostics"}}}, want: askedFor(
				`# 1, 2, 3. diagnostics of a.go, `+in(0, "b.go")+`, the module`, `main {"files":["a.go","`+in(0, "b.go")+`"]}`)},
			{name: "relative path in another module", queries: []map[string]any{errorsOf(in(1, "a.go")), errorsOf("b.go")}, dir: in(1, ""), want: askedFor(
				`# 1, 2. diagnostics of `+in(1, "a.go")+`, b.go`, `other {"files":["`+in(1, "a.go")+`","b.go"]}`)},
			{name: "two modules", queries: []map[string]any{errorsOf(in(0, "a.go")), errorsOf(in(1, "b.go")), errorsOf(in(0, "c.go"))}, want: askedFor(
				`# 1, 3. diagnostics of `+in(0, "a.go")+`, `+in(0, "c.go"), `main {"files":["`+in(0, "a.go")+`","`+in(0, "c.go")+`"]}`, ``,
				`# 2. diagnostics of `+in(1, "b.go"), `other {"files":["`+in(1, "b.go")+`"]}`)},
		} {
			arguments := map[string]any{"queries": test.queries}
			if test.dir != "" {
				arguments["dir"] = test.dir
			}
			c.Check(answer(t, client, queryTool, arguments), qt.Equals, test.want, qt.Commentf(test.name))
		}
		// The tool itself takes a directory, too.
		c.Check(answer(t, client, errorTool, map[string]any{"files": []string{"b.go", "pkg"}}), qt.Equals, `main {"files":["b.go","pkg/a.go","pkg/a_test.go"]}`)
	})
}

// A file without an answer must not take it from the others.
func TestErrorsWithoutAnAnswerForAllFiles(t *testing.T) {
	t.Parallel()
	_, roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := queryRouter{newCheckoutRouter(roots...)}
		next := router.onCall
		router.onCall = func(ctx context.Context, b *testBinding, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			result, err := next(ctx, b, params)
			if text, ok := result.Content[0].(*mcp.TextContent); ok && strings.Contains(text.Text, "gone.go") {
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "no package metadata for gone.go"}}}, nil
			}
			return result, err
		}
		client, closeClient := resilientClientOf(t, router, Selection{Root: roots[0]})
		defer closeClient()
		errorsOf := func(file string) map[string]any { return map[string]any{"file": file, "show": []string{"diagnostics"}} }
		// The answers keep the order of the questions.
		queries := []map[string]any{errorsOf("a.go"), {"symbol": "G"}, errorsOf("gone.go"), errorsOf("b.go")}
		c.Assert(answer(t, client, queryTool, map[string]any{"queries": queries}), qt.Equals, askedFor(
			`# 1. diagnostics of a.go`, `main {"files":["a.go"]}`, ``,
			`# 2. source of G`, `main {"symbols":["G"]}`, ``,
			`# 3. diagnostics of gone.go (failed)`, `no package metadata for gone.go`, ``,
			`# 4. diagnostics of b.go`, `main {"files":["b.go"]}`))
		c.Assert(router.calls.Load(), qt.Equals, int32(5)) // G only once

		// The second try does not wait for a question that needs all the time.
		withoutGone := router.onCall
		router.onCall = func(ctx context.Context, b *testBinding, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			if params.Name == callsTool {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return withoutGone(ctx, b, params)
		}
		queries = []map[string]any{{"symbol": "G", "show": []string{"callers"}}, errorsOf("a.go"), errorsOf("gone.go")}
		text := answer(t, client, queryTool, map[string]any{"queries": queries})
		c.Assert(text, qt.Contains, "# 1. callers of G (failed)\n")
		c.Assert(text, qt.Contains, "# 2. diagnostics of a.go\nmain {")
		// And no file waits for the answer about another one.
		others := make(chan struct{})
		router.onCall = func(ctx context.Context, b *testBinding, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			data, err := json.Marshal(params.Arguments)
			c.Check(err, qt.IsNil)
			switch string(data) {
			case `{"files":["slow.go"]}`:
				select {
				case <-others:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			case `{"files":["a.go"]}`:
				close(others)
			}
			return withoutGone(ctx, b, params)
		}
		text = answer(t, client, queryTool, map[string]any{"queries": []map[string]any{errorsOf("slow.go"), errorsOf("gone.go"), errorsOf("a.go")}})
		c.Assert(text, qt.Contains, "# 1. diagnostics of slow.go\nmain {")
		c.Assert(text, qt.Contains, "# 3. diagnostics of a.go\nmain {")
		// A directory that does not exist is no question about the own module.
		absent := filepath.ToSlash(filepath.Join(roots[0], "absent"))
		for _, pattern := range []string{"absent/...", absent + "/..."} {
			c.Assert(answer(t, client, queryTool, map[string]any{"queries": []map[string]any{errorsOf(pattern), {"symbol": "G"}}}), qt.Contains,
				"# 1. diagnostics of the module (failed)\n`"+absent+"` is no directory.\n")
		}
	})
}

// Diagnostics have no partial answer and can need all the time of a call.
func TestSlowErrorsLeaveTimeForTheOthers(t *testing.T) {
	t.Parallel()
	_, roots := checkouts(t, "main", "one", "two", "three", "four")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := queryRouter{newCheckoutRouter(roots...)}
		next := router.onCall
		slow := make(chan struct{}, parallelParts)
		router.onCall = func(ctx context.Context, b *testBinding, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			switch params.Name {
			case errorTool:
				slow <- struct{}{}
				<-ctx.Done()
				return nil, ctx.Err()
			case "go_search":
				for range parallelParts { // All slow questions have begun, whichever came first.
					select {
					case <-slow:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
			}
			return next(ctx, b, params)
		}
		client, closeClient := resilientClientOf(t, router, Selection{Root: roots[0]})
		defer closeClient()
		answer(t, client, queryTool, map[string]any{"queries": []map[string]any{{"symbol": "G"}}}) // The project is loaded then.
		var queries []map[string]any
		for _, root := range roots[1:] {
			queries = append(queries, map[string]any{"file": filepath.Join(root, "a.go"), "show": []string{"diagnostics"}})
		}
		c.Assert(queries, qt.HasLen, parallelParts)
		text := answer(t, client, queryTool, map[string]any{"queries": append(queries, map[string]any{"search": "Op"})})
		c.Assert(strings.Count(text, " (failed)"), qt.Equals, parallelParts)
		c.Assert(text, qt.Contains, "# 5. search Op\nmain {")
	})
}

func TestErrorsNameTheFilesBelowTheProject(t *testing.T) {
	t.Parallel()
	_, roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := queryRouter{newCheckoutRouter(roots...)}
		inside, outside := filepath.Join(roots[0], "pkg", "a.go"), roots[0]+"-other"+string(filepath.Separator)+"b.go"
		const errorText = "` has the following diagnostics:\n5:31-5:32: [Error] undefined: x\n\n"
		router.onCall = func(context.Context, *testBinding, *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "File `" + inside + errorText + "File `" + outside + errorText}}}, nil
		}
		client, closeClient := resilientClientOf(t, router, Selection{Root: roots[0]})
		defer closeClient()
		want := "File `" + filepath.Join("pkg", "a.go") + errorText + "File `" + outside + errorText
		c.Assert(answer(t, client, errorTool, map[string]any{}), qt.Equals, "Paths are relative to "+filepath.ToSlash(roots[0])+"\n\n"+want)
		c.Assert(answer(t, client, queryTool, map[string]any{"show": []string{"diagnostics"}}), qt.Equals,
			"Paths are relative to "+filepath.ToSlash(roots[0])+"\n\n# 1. diagnostics of the module\n"+strings.TrimRight(want, "\n")+"\n")
	})
}

// The errors in the edited files are better than no answer, but an agent has to
// know that there can be more.
func TestErrorsThatAreFoundInTime(t *testing.T) {
	t.Parallel()
	_, roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := queryRouter{newCheckoutRouter(roots...)}
		const none = time.Duration(-1)
		left, text := none, ""
		next := router.onCall
		router.onCall = func(ctx context.Context, b *testBinding, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			left = none
			if at, ok := params.Meta[deadlineKey].(float64); ok {
				left = time.Until(time.UnixMilli(int64(at))).Round(time.Second)
			}
			if params.Name != errorTool {
				return next(ctx, b, params)
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil
		}
		client, closeClient := resilientClientOf(t, router, Selection{Root: roots[0]})
		defer closeClient()
		const incomplete = "INCOMPLETE: there was time for 1 of 9 packages."
		errorText := "File `" + filepath.Join("pkg", "a.go") + "` has the following diagnostics:\n5:31-5:32: [Error] undefined: x\n"
		text = incomplete + "\n\n" + strings.Replace(errorText, "pkg", filepath.Join(roots[0], "pkg"), 1)
		c.Assert(answer(t, client, errorTool, map[string]any{}), qt.Contains, incomplete+"\n\n"+errorText)
		c.Assert(left, qt.Equals, 30*time.Second-maxErrorReserve)

		inShell := func(queries ...map[string]any) *mcp.CallToolResult {
			t.Helper()
			result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: queryTool, Meta: mcp.Meta{ShellKey: true}, Arguments: map[string]any{"queries": queries}})
			c.Assert(err, qt.IsNil)
			return result
		}
		errors := map[string]any{"show": []string{"diagnostics"}}
		result := inShell(errors)
		c.Assert(left, qt.Equals, 30*time.Second-queryMargin-maxErrorReserve)
		c.Assert(answerText(c, result), qt.Contains, "# 1. diagnostics of the module\n"+incomplete+"\n\n"+errorText)
		c.Assert(result.Meta[IncompleteKey], qt.IsTrue)
		c.Assert(result.Meta[ShellKey], qt.IsNil)

		// Other answers can have such a line, too.
		text = "No diagnostics."
		result = inShell(errors)
		c.Assert(result.Meta[IncompleteKey], qt.IsNil)
		result = inShell(map[string]any{"symbol": incomplete})
		c.Assert(answerText(c, result), qt.Contains, incomplete)
		c.Assert(result.Meta[IncompleteKey], qt.IsNil)
		c.Assert(left, qt.Equals, none)
	})
	c := qt.New(t)
	c.Assert((&connection{}).callMeta(t.Context(), errorTool, nil), qt.IsNil) // no connection for an agent
	// A client can need the answer earlier.
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	agent := &connection{selection: Selection{Resilient: true}}
	c.Assert(agent.callMeta(ctx, errorTool, mcp.Meta{deadlineKey: 1.0})[deadlineKey], qt.Equals, 1.0)
	c.Assert(agent.callMeta(ctx, errorTool, mcp.Meta{deadlineKey: math.MaxFloat64})[deadlineKey], qt.Not(qt.Equals), math.MaxFloat64)
}

// The engine takes a file, and an agent often knows only the directory.
func TestQueryAboutNamesInAPackage(t *testing.T) {
	t.Parallel()
	_, roots := checkouts(t, "main", "other")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		client, closeClient := resilientClientOf(t, queryRouter{newCheckoutRouter(roots...)}, Selection{Root: roots[0]})
		for _, test := range []struct {
			name, symbol, file string
			show               []string
			want               string
		}{
			{"all answers", "T.M | G", "lib/store", []string{"source", "references", "callers"}, askedFor(
				`# 1. source of T.M|G`, `main {"file":"found.go","symbols":["its.T.M","its.G"]}`, ``,
				`# 1. references of T.M|G`, `main {"file":"found.go","symbol":"its.T.M|its.G"}`, ``,
				`# 1. callers of T.M`, `main {"direction":"callers","file":"found.go","symbol":"its.T.M"}`, ``,
				`# 1. callers of G`, `main {"direction":"callers","file":"found.go","symbol":"its.G"}`)},
			{"in one text", "lib/store:G|F", "", nil, askedFor(`# 1. source of G|F`, `main {"file":"found.go","symbols":["its.G","its.F"]}`)},
			{"directory above", "..:G", "", nil, askedFor(`# 1. source of G`, `main {"file":"found.go","symbols":["its.G"]}`)},
			{"file in one text", "a.go:G", "", nil, askedFor(`# 1. source of G`, `main {"file":"a.go","symbols":["G"]}`)},
			{"another project", "G", roots[1], nil, askedFor(`# 1. source of G`, `other {"file":"found.go","symbols":["its.G"]}`)},
			{"absent directory", "G", "lib/absent", nil, askedFor(`# 1. source of G (failed)`, "`absent` does not exist.")},
		} {
			question := map[string]any{"symbol": test.symbol, "show": test.show}
			if test.file != "" {
				question["file"] = test.file
			}
			c.Check(answer(t, client, queryTool, map[string]any{"queries": []any{question}}), qt.Equals, test.want, qt.Commentf(test.name))
		}
		closeClient()
	})
}

// The engine refuses a directory, so it must not get one while nobody knows the
// project that can resolve it.
func TestPackageOfAnUnknownProject(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		waiting := &connection{router: queryRouter{newCheckoutRouter()}, located: make(chan struct{})}
		call := &mcp.CallToolParamsRaw{Name: usesTool, Arguments: json.RawMessage(`{"file":"lib/store","symbol":"Open"}`)}
		_, result, err := waiting.withPackage(t.Context(), call)
		c.Assert(result, qt.IsNil)
		failure, ok := errors.AsType[*contract.Error](err)
		c.Assert(ok, qt.IsTrue)
		c.Assert(failure.Data().Code, qt.Equals, contract.CodeNotReady)

		close(waiting.located) // without a project
		same, result, err := waiting.withPackage(t.Context(), call)
		c.Assert(err, qt.IsNil)
		c.Assert(result, qt.IsNil)
		c.Assert(same, qt.Equals, call)

		// The launcher can also select it right after the look-up.
		waiting.target = Selection{Root: t.TempDir()}
		c.Assert(waiting.expectsSource(), qt.IsTrue)
		waiting.err = errors.New("closed")
		c.Assert(waiting.expectsSource(), qt.IsFalse)
	})
}

// The tool for calls takes one function, but lines can have several.
func TestQueryAboutTheCallsInLines(t *testing.T) {
	t.Parallel()
	_, roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := queryRouter{newCheckoutRouter(roots...)}
		next, broken := router.onCall, map[string]bool{}
		router.onCall = func(ctx context.Context, b *testBinding, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			result, err := next(ctx, b, params)
			for name := range broken {
				if err == nil && strings.Contains(answerText(c, result), name+`"`) {
					result.IsError = true
				}
			}
			return result, err
		}
		client, closeClient := resilientClientOf(t, router, Selection{Root: roots[0]})
		defer closeClient()
		ask := func(lines string) string {
			return answer(t, client, queryTool, map[string]any{"symbol": "many.go:" + lines, "show": []string{"callers"}})
		}
		of := func(names ...string) string {
			var lines []string
			for _, name := range names {
				lines = append(lines, `main {"direction":"callers","file":"many.go","symbol":"`+name+`"}`)
			}
			return askedFor(lines...)
		}
		all := []string{"F1", "F2", "F3", "F4", "F5", "F6", "F7", "F8", "F9", "F10"}
		c.Check(ask("3-4"), qt.Equals, "# 1. callers of many.go:3-4\n"+of("F3", "F4"))
		c.Check(ask("19-21"), qt.Equals, "# 1. callers of many.go:19-21\n"+of("F19"))
		c.Check(ask("20"), qt.Equals, "# 1. callers of many.go:20\n"+of("F20")) // The engine explains it.
		c.Check(ask("20-21"), qt.Equals, "# 1. callers of many.go:20-21 (failed)\nThere is no function in these lines.\n")
		c.Check(ask("1-10"), qt.Equals, "# 1. callers of many.go:1-10\n"+of(all...))
		c.Check(ask("1-12"), qt.Equals, "# 1. callers of many.go:1-12\n"+of(all...)+"Not answered for the other functions in these lines: F11, F12\n")
		c.Check(answer(t, client, queryTool, map[string]any{"symbol": "many.go:3-4", "show": []string{"references"}}), qt.Equals,
			"# 1. references of many.go:3-4\nmain {\"file\":\"many.go\",\"symbol\":\"F3|F4\"}\n")
		c.Check(answer(t, client, callsTool, map[string]any{"symbol": "many.go:3|many.go:3"}), qt.Equals, `main {"file":"many.go","symbol":"F3"}`)
		broken["F4"] = true
		c.Check(ask("3-4"), qt.Equals, "# 1. callers of many.go:3-4\n"+of("F3", "F4"))
		broken["F3"] = true
		c.Check(ask("3-4"), qt.Equals, "# 1. callers of many.go:3-4 (failed)\n"+of("F3", "F4"))

		result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: callsTool, Arguments: map[string]any{"symbol": "many.go:3-4"}})
		c.Assert(err, qt.IsNil)
		c.Assert(result.IsError, qt.IsTrue)
		c.Assert(answerText(c, result), qt.Equals, "These lines have several functions: F3, F4. Set symbol to one of them. go_query answers about all of them at once.")
	})
}

// filepathSuffix is the end of a quoted path of x.go.
func filepathSuffix(c *qt.C) string {
	data, err := json.Marshal(string(filepath.Separator) + "x.go")
	c.Assert(err, qt.IsNil)
	return string(data[1:])
}

func TestQuestionsThatArePaths(t *testing.T) {
	c := qt.New(t)
	for question, want := range map[string]bool{
		".": true, "..": true, "./store": true, "../store": true, "./store.v2": true, "internal/store": true, "internal/store/": true, "./store.go": true,
		"store": false, "Store.Open": false, "example.com/lib.Open": false, "example.com/lib.T.Open": false, "(*example.com/lib.T).Open": false,
		"./store:Open": false, "internal/store:Open": false, "./store/store.go:12": false, "./store|./lease": false, "": false,
	} {
		c.Check(IsPath(question), qt.Equals, want, qt.Commentf(question))
	}
	c.Check(IsPath(filepath.Join(t.TempDir(), "store")), qt.IsTrue)
	c.Check(IsPath(filepath.Join(t.TempDir(), "store.go")+":12"), qt.IsFalse)
}

func TestQueryRefusesAnUnclearCall(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	router := queryRouter{newCheckoutRouter("/a")}
	client, closeClient := partialClient(t, router)
	defer closeClient()
	many := make([]map[string]any, maxQueries+1)
	for i := range many {
		many[i] = map[string]any{"symbol": "F"}
	}
	for want, arguments := range map[string]map[string]any{
		"goplsd does not understand the arguments":               {"query": "F"},
		"This query is not clear":                                {},
		"A call can have up to 20 queries, and this one has 21.": {"queries": many},
		"This call asks for 42 answers, and the limit is 40":     {"queries": []map[string]any{{"symbol": strings.Repeat("F|", 21), "show": []string{"callers", "callees"}}}},
		"`absent.go` does not exist":                             {"symbol": "absent.go:3"},
	} {
		result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: queryTool, Arguments: arguments})
		c.Assert(err, qt.IsNil)
		c.Check(result.IsError, qt.IsTrue)
		text, ok := result.Content[0].(*mcp.TextContent)
		c.Assert(ok, qt.IsTrue)
		c.Check(text.Text, qt.Contains, want)
	}
}

func TestQueryDuringALoad(t *testing.T) {
	t.Parallel()
	_, roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := queryRouter{newCheckoutRouter(roots...)}
		router.load = func(context.Context, string) error {
			time.Sleep(12 * time.Second)
			return nil
		}
		client, closeClient := resilientClientOf(t, router, Selection{Root: roots[0]})
		defer closeClient()
		start := time.Now()
		both := map[string]any{"queries": []map[string]any{{"symbol": "F"}, {"symbol": "G"}}}
		c.Assert(answer(t, client, queryTool, both), qt.Equals, askedFor(
			`PARTIAL ANSWER in the parts that say so. They come from the source files, without type information. The Go project is still loading (analyzing the project, 5 seconds so far). Repeat the same call later for the complete answer.`,
			`Paths are relative to `+roots[0], ``,
			`# 1. source of F`, `PARTIAL ANSWER. It can miss some things.`, `files go_symbol_source {"symbols":["F"]}`, ``,
			`# 2. source of G`, `PARTIAL ANSWER. It can miss some things.`, `files go_symbol_source {"symbols":["G"]}`))
		c.Assert(time.Since(start), qt.Equals, partialWait)
		// The references wait for the load, so the source is complete, too.
		mixed := map[string]any{"queries": []map[string]any{{"symbol": "F", "show": []string{"source", "references"}}}}
		c.Assert(answer(t, client, queryTool, mixed), qt.Equals, askedFor(
			`# 1. source of F`, `main {"symbols":["F"]}`, ``, `# 1. references of F`, `main {"symbol":"F"}`))
		c.Assert(time.Since(start), qt.Equals, 12*time.Second)
	})
}

// If a load takes longer than a call, the agent still learns what the source
// files tell, also if other parts take all the slots.
func TestQueryDuringALongLoad(t *testing.T) {
	t.Parallel()
	_, roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := queryRouter{newCheckoutRouter(roots...)}
		router.load = func(ctx context.Context, _ string) error {
			<-ctx.Done()
			return ctx.Err()
		}
		client, closeClient := resilientClientOf(t, router, Selection{Root: roots[0]})
		defer closeClient()
		start := time.Now()
		text := answer(t, client, queryTool, map[string]any{"queries": []map[string]any{
			{"symbol": "A|B|C|D|E|F", "show": []string{"callers"}}, {"symbol": "G", "show": []string{"source", "references"}}, {"file": "a.go"},
		}})
		c.Assert(time.Since(start) < 30*time.Second, qt.IsTrue)
		c.Assert(text, qt.Contains, "\n# 2. source of G\nPARTIAL ANSWER. It can miss some things.\nfiles go_symbol_source")
		c.Assert(text, qt.Contains, "\n# 2. references of G (failed)\n")
		c.Assert(text, qt.Contains, "\n# 3. declarations of a.go\nfiles go_symbol_source")
		c.Assert(strings.Count(text, "(failed)"), qt.Equals, 7)
		c.Assert(strings.Count(text, "Repeat the same call, it waits for the project."), qt.Equals, 1)
	})
}

// Only a few questions can work at a time. If the loaded project is too slow for
// them, the others must not fail for that.
func TestQueryOfASlowProject(t *testing.T) {
	t.Parallel()
	_, roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := queryRouter{newCheckoutRouter(roots...)}
		router.onCall = func(ctx context.Context, _ *testBinding, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		client, closeClient := resilientClientOf(t, router, Selection{Root: roots[0]})
		defer closeClient()
		start := time.Now()
		queries := make([]map[string]any, 3*parallelParts)
		for i := range queries {
			queries[i] = map[string]any{"symbol": fmt.Sprintf("F%d", i)}
		}
		text := answer(t, client, queryTool, map[string]any{"queries": queries})
		c.Assert(time.Since(start), qt.Equals, (30*time.Second-queryMargin)*3/4)
		c.Assert(text, qt.Contains, "without type information. The complete answer took too long. Repeat the same call later for it")
		c.Assert(strings.Count(text, "\nPARTIAL ANSWER. It can miss some things.\nfiles go_symbol_source"), qt.Equals, len(queries))
		c.Assert(text, qt.Not(qt.Contains), "(failed)")
	})
}

// During a load, the source waits for the callers, because both are usually
// complete then. In a loaded project, it does not.
func TestQueryOfALoadedProjectWorksAtTheSameTime(t *testing.T) {
	t.Parallel()
	_, roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := queryRouter{newCheckoutRouter(roots...)}
		client, closeClient := resilientClientOf(t, router, Selection{Root: roots[0]})
		defer closeClient()
		answer(t, client, queryTool, map[string]any{"queries": []map[string]any{{"symbol": "F"}}})
		next := router.onCall
		router.onCall = func(ctx context.Context, b *testBinding, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			time.Sleep(3 * time.Second)
			return next(ctx, b, params)
		}
		start := time.Now()
		answer(t, client, queryTool, map[string]any{"queries": []map[string]any{{"symbol": "F", "show": []string{"source", "callers"}}}})
		c.Assert(time.Since(start), qt.Equals, 3*time.Second)
	})
}

// The service refuses a call above its limit, and a project can change during
// one. An agent would only repeat its call.
func TestQueryRepeatsARefusedPart(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		code     contract.Code
		refusals int32
		calls    int32
		failed   bool
	}{
		{"busy", contract.CodeOverloaded, 3, 4, false},
		{"busy for long", contract.CodeOverloaded, 1000, maxOverloads + 1, true},
		{"changed once", contract.CodeStaleGeneration, 1, 2, false},
		{"changed again", contract.CodeStaleGeneration, 1000, 4, true}, // A single tool repeats its call, too.
		{"not ready", contract.CodeNotReady, 1, 1, true},
		{"another failure", contract.CodeInvalidConfiguration, 1, 1, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, roots := checkouts(t, "main")
			synctest.Test(t, func(t *testing.T) {
				c := qt.New(t)
				router := queryRouter{newCheckoutRouter(roots...)}
				next := router.onCall
				var calls atomic.Int32
				router.onCall = func(ctx context.Context, b *testBinding, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
					if calls.Add(1) <= test.refusals {
						return nil, refusal(test.code)
					}
					return next(ctx, b, params)
				}
				client, closeClient := resilientClientOf(t, router, Selection{Root: roots[0]})
				defer closeClient()
				result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: queryTool, Arguments: map[string]any{"symbol": "F"}})
				c.Assert(err, qt.IsNil)
				c.Assert(result.IsError, qt.Equals, test.failed)
				c.Assert(calls.Load(), qt.Equals, test.calls)
			})
		})
	}
}

// Another question can update the project before an answer is on its way.
func TestOutdatedAnswerIsRepeated(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		code     contract.Code
		outdated int32
		calls    int32
		failed   bool
	}{
		{"once", contract.CodeNotReady, 1, 2, false},
		{"twice", contract.CodeNotReady, 2, 3, false},
		{"always", contract.CodeNotReady, 1000, maxOutdatedAnswers, true},
		{"other deliveries", contract.CodeOverloaded, 1, 1, false},
		{"another failure", contract.CodeInvalidConfiguration, 1000, 1, true},
	} {
		for tool, arguments := range map[string]map[string]any{queryTool: {"symbol": "F"}, "go_symbol_source": {"symbols": []string{"F"}}} {
			t.Run(test.name+" "+tool, func(t *testing.T) {
				t.Parallel()
				_, roots := checkouts(t, "main")
				synctest.Test(t, func(t *testing.T) {
					c := qt.New(t)
					router := queryRouter{newCheckoutRouter(roots...)}
					var pins atomic.Int32
					router.onPin = func() error {
						if pins.Add(1) <= test.outdated {
							return refusal(test.code)
						}
						return nil
					}
					client, closeClient := resilientClientOf(t, router, Selection{Root: roots[0]})
					defer closeClient()
					before := router.calls.Load()
					result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: arguments})
					c.Assert(err, qt.IsNil)
					c.Assert(result.IsError, qt.Equals, test.failed)
					c.Assert(router.calls.Load()-before, qt.Equals, test.calls)
				})
			})
		}
	}
}

// All queries of a client together have a few places in the service.
func TestQueryLimitsItsParts(t *testing.T) {
	t.Parallel()
	_, roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := queryRouter{newCheckoutRouter(roots...)}
		var mu sync.Mutex
		running, most := 0, 0
		router.onCall = func(context.Context, *testBinding, *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			mu.Lock()
			running++
			most = max(most, running)
			mu.Unlock()
			time.Sleep(time.Second)
			mu.Lock()
			running--
			mu.Unlock()
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done"}}}, nil
		}
		client, closeClient := resilientClientOf(t, router, Selection{Root: roots[0]})
		defer closeClient()
		answers := make(chan string, 2)
		for range 2 {
			go func() {
				answers <- answer(t, client, queryTool, map[string]any{"symbol": "A|B|C|D|E|F", "show": []string{"callers"}})
			}()
		}
		for range 2 {
			c.Check(strings.Count(<-answers, "\ndone\n"), qt.Equals, 6)
		}
		c.Assert(most, qt.Equals, parallelParts)
	})
}

func TestQueryEndsBeforeTheRequest(t *testing.T) {
	t.Parallel()
	_, roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := queryRouter{newCheckoutRouter(roots...)}
		next := router.onCall
		router.onCall = func(ctx context.Context, b *testBinding, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			if params.Name == callsTool {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return next(ctx, b, params)
		}
		client, closeClient := resilientClientOf(t, router, Selection{Root: roots[0]})
		defer closeClient()
		text := answer(t, client, queryTool, map[string]any{"queries": []map[string]any{{"symbol": "F", "show": []string{"callers", "references"}}}})
		c.Assert(text, qt.Contains, "# 1. references of F\nmain {\"symbol\":\"F\"}\n")
		c.Assert(text, qt.Contains, "# 1. callers of F (failed)\n")
	})
}

func TestLongQueryAnswerSharesTheRoom(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	a, other := absolute(t, "/a"), absolute(t, "/b")
	long := func(lines int) string { return strings.Repeat("a line with some text in it\n", lines) }
	parts := []queryPart{
		{title: "1. short", texts: []string{"Paths are relative to " + a + "\n\nshort"}},
		{title: "2. long", tool: usesTool, arguments: map[string]any{"symbol": "F"}, texts: []string{"note", "Paths are relative to " + a + "\n" + long(3000)}},
		{title: "3. code", tool: outlineTool, arguments: map[string]any{"symbols": []string{"F"}}, texts: []string{"note", "Paths are relative to " + other + "\n```go\n" + long(3000) + "```"}},
	}
	text, cut := writeParts(parts, false)
	c.Assert(cut, qt.Equals, 2)
	c.Assert(len(text) <= maxQueryText, qt.IsTrue, qt.Commentf("%d", len(text)))
	c.Assert(len(text) > maxQueryText-2<<10, qt.IsTrue, qt.Commentf("%d", len(text)))
	c.Assert(strings.Count(text, "Paths are relative to "+a+"\n"), qt.Equals, 1)
	c.Assert(strings.Count(text, "Paths are relative to "+other+"\n"), qt.Equals, 1)
	c.Assert(strings.Count(text, "note\n"), qt.Equals, 1)
	c.Assert(text, qt.Contains, "# 1. short\nshort\n")
	c.Assert(text, qt.Matches, "(?s).*it\nCut, because the whole answer is long\\. [0-9]+ more lines are in the answer of go_symbol_references \\{\"symbol\":\"F\"\\}\n\n# 3.*")
	c.Assert(text, qt.Matches, "(?s).*it\n```\nCut, because the whole answer is long\\. [0-9]+ more lines are in the answer of go_symbol_source \\{\"symbols\":\\[\"F\"\\]\\}\n")

	text, cut = writeParts(parts, true)
	c.Assert(cut, qt.Equals, 2)
	c.Assert(len(text) <= maxShellText, qt.IsTrue, qt.Commentf("%d", len(text)))
	c.Assert(len(text) > maxShellText-2<<10, qt.IsTrue, qt.Commentf("%d", len(text)))
	c.Assert(text, qt.Matches, "(?s).*it\n```\nCut, because the whole answer is long\\. [0-9]+ more lines follow\\. Ask for a smaller part, .*\n")
	c.Assert(text, qt.Not(qt.Contains), usesTool) // The shell has no tools.
	_, cut = writeParts(parts[:1], true)
	c.Assert(cut, qt.Equals, 0)
}

// The shell of an agent shows only the start of a long output.
func TestQueryAnswerForAShell(t *testing.T) {
	t.Parallel()
	_, roots := checkouts(t, "main")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := queryRouter{newCheckoutRouter(roots...)}
		text := strings.Repeat("a line\n", maxShellText)
		router.onCall = func(context.Context, *testBinding, *mcp.CallToolParams) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil
		}
		client, closeClient := resilientClientOf(t, router, Selection{Root: roots[0]})
		defer closeClient()
		ask := func(meta mcp.Meta) (size int, cut any) {
			result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: queryTool, Meta: meta,
				Arguments: map[string]any{"symbol": "F", "show": []string{"callers"}}})
			c.Assert(err, qt.IsNil)
			return len(answerText(c, result)), result.Meta[ShellKey]
		}
		size, cut := ask(mcp.Meta{ShellKey: true})
		c.Assert(size <= maxShellText && size > maxShellText-2<<10, qt.IsTrue, qt.Commentf("%d", size))
		c.Assert(cut, qt.Equals, 1.0)
		size, cut = ask(nil)
		c.Assert(size <= maxQueryText && size > maxQueryText-2<<10, qt.IsTrue, qt.Commentf("%d", size))
		c.Assert(cut, qt.IsNil)
		text = "a line\n"
		_, cut = ask(mcp.Meta{ShellKey: true})
		c.Assert(cut, qt.IsNil)
	})
}

// A question can have the whole path of a file, and the answer has it once.
func TestQueryTitlesAreBelowTheProject(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := absolute(t, "/a")
	text, _ := writeParts([]queryPart{
		{title: "1. source of " + root + "/lease/lease.go:1-20", texts: []string{"Paths are relative to " + root + "\n\ncode"}},
		{title: "2. declarations of " + root + "else/a.go", texts: []string{"others"}},
		{title: "3. source of " + root + "/b" + root + "/c.go:3|" + root + "/d.go:4", texts: []string{"more"}},
	}, false)
	c.Assert(text, qt.Equals, askedFor("Paths are relative to "+root, "", "# 1. source of lease/lease.go:1-20", "code", "", "# 2. declarations of "+root+"else/a.go", "others",
		"", "# 3. source of b"+root+"/c.go:3|d.go:4", "more"))
}

// Code can have the sentence about the paths, too.
func TestQueryAnswerKeepsTheCode(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root, other := absolute(t, "/a"), absolute(t, "/b")
	code := "```go\nconst text = `\nPaths are relative to " + other + "\nPaths are relative to " + root + "`\n\nPaths are relative to " + root + "\n```"
	uses := "  a.go:3 // Paths are relative to " + root
	text, _ := writeParts([]queryPart{
		{title: "1. first", texts: []string{code + "\nIt uses these declarations. Paths are relative to " + root + "\n" + uses}},
		{title: "2. second", texts: []string{"2 references, relative to " + root + "\n" + uses}},
	}, false)
	c.Assert(text, qt.Equals, askedFor("Paths are relative to "+root, "", "# 1. first", code, "It uses these declarations.", uses, "", "# 2. second", "2 references", uses))
}

// absolute returns the path on the volume of the test, with slashes.
func absolute(t *testing.T, path string) string {
	t.Helper()
	return filepath.ToSlash(filepath.VolumeName(t.TempDir())) + path
}

// Headings and notes count, too.
func TestQueryAnswerHasALimit(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	name := strings.Repeat("é", maxQueryText)
	root := absolute(t, "/"+strings.Repeat("a", maxQueryRoot-len(absolute(t, "/"))))
	parts := make([]queryPart, maxQueryParts)
	for i := range parts {
		parts[i] = queryPart{
			title: fmt.Sprintf("%d. source of %s", i+1, name), tool: outlineTool, arguments: map[string]any{"symbols": []string{name}},
			texts: []string{"Paths are relative to " + root, "```go\n" + strings.Repeat("a line\n", 5000) + "```"}, failed: i%2 == 0,
		}
	}
	parts[0].texts[0] = "No symbols match x, relative to " + absolute(t, "/"+name)
	text, _ := writeParts(parts, true)
	c.Assert(len(text) <= maxShellText, qt.IsTrue, qt.Commentf("%d", len(text)))
	text, _ = writeParts(parts, false)
	c.Assert(len(text) <= maxQueryText, qt.IsTrue, qt.Commentf("%d", len(text)))
	c.Assert(strings.HasPrefix(text, "Paths are relative to "+root+"\n\n# 1. "), qt.IsTrue, qt.Commentf(text[:100]))
	c.Assert(utf8.ValidString(text), qt.IsTrue)
	c.Assert(strings.Count(text, "é (failed)\n```go\na line\n"), qt.Equals, maxQueryParts/2-1)
	c.Assert(strings.Count(text, "more lines are in the answer of go_symbol_source\n"), qt.Equals, maxQueryParts)
}

func TestQueryToolIsListedFirst(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	client, closeClient := partialClient(t, &testRouter{})
	defer closeClient()
	names := toolNames(t, client)
	c.Assert(slices.Index(names, queryTool), qt.Equals, 0)
	listed, err := client.ListTools(t.Context(), nil)
	c.Assert(err, qt.IsNil)
	data, err := json.Marshal(listed.Tools[0].InputSchema)
	c.Assert(err, qt.IsNil)
	c.Assert(string(data), qt.Contains, "(default: /a)")
}
