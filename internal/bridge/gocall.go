package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/sourceview"
)

// goAnswer is the answer of one Go tool on a resilient connection, with what
// has to stay until the client has it.
type goAnswer struct {
	result    *mcp.CallToolResult
	meta      manager.Metadata // empty for an answer from the source files
	binding   Binding          // of the project, or nil for an answer from the source files
	temporary Binding          // a lease of this call alone, or nil
	leave     func()           // ends the use of another project, or nil
	forget    func()           // takes back a note that the client did not get, or nil
}

// source returns the lease that the answer comes from.
func (a goAnswer) source() Binding {
	if a.temporary != nil {
		return a.temporary
	}
	return a.binding
}

func (c *connection) endAnswer(a goAnswer, sent bool) {
	if !sent && a.forget != nil {
		a.forget()
	}
	if a.temporary != nil {
		c.releaseTemporary(a.temporary)
	}
	if a.leave != nil {
		a.leave()
	}
}

// maxOutdatedAnswers is the number of answers in a row that a change of the
// project can spoil.
const maxOutdatedAnswers = 3

// callGo calls a Go tool in the project that the arguments name. The caller
// ends the answer after the client has it. With an error there is none. Another
// question can meet a saved file and update the project while this answer is
// being completed. Then callGo asks again.
func (c *connection) callGo(ctx context.Context, asked *mcp.CallToolParamsRaw, minimum uint64, short bool) (goAnswer, error) {
	ctx, end := withSourceReserve(ctx)
	defer end()
	for outdated := 1; ; outdated++ {
		answer, err := c.callGoOnce(ctx, asked, minimum, short)
		if err != nil {
			return answer, err
		}
		if err = answer.outdated(ctx); err == nil {
			return answer, nil
		}
		c.endAnswer(answer, false)
		failure, ok := errors.AsType[*contract.Error](err)
		if !ok || failure.Data().Code != contract.CodeNotReady || ctx.Err() != nil || outdated == maxOutdatedAnswers {
			return goAnswer{}, err
		}
	}
}

// outdated returns an error if the project has changed since the answer. The
// delivery of a single answer makes the same check.
func (a goAnswer) outdated(ctx context.Context) error {
	source := a.source()
	if source == nil || a.meta.Identity.ContextID == "" {
		return nil
	}
	_, release, err := source.PinDelivery(ctx, a.meta)
	if err == nil {
		release()
		return nil
	}
	if failure, ok := errors.AsType[*contract.Error](err); ok && failure.Data().Code == contract.CodeOverloaded {
		return nil // Other answers are on their way, which says nothing about this one.
	}
	return err
}

func (c *connection) callGoOnce(ctx context.Context, asked *mcp.CallToolParamsRaw, minimum uint64, short bool) (answer goAnswer, err error) {
	defer func() {
		if err != nil {
			c.endAnswer(answer, false)
			answer = goAnswer{}
		}
	}()
	var serving *connection
	var params *mcp.CallToolParamsRaw
	if serving, params, answer.leave, err = c.projectOf(ctx, asked); err != nil {
		return answer, err
	}
	if params, answer.result, err = serving.withPackage(ctx, params); err != nil || answer.result != nil {
		return answer, err
	}
	if params, answer.result, err = serving.withDirectories(ctx, params); err != nil || answer.result != nil {
		return answer, err
	}
	if params, answer.result, err = serving.withFiles(ctx, params); err != nil || answer.result != nil {
		return answer, err
	}
	if params, answer.result, err = serving.withNames(ctx, params); err != nil || answer.result != nil {
		return answer, err
	}
	if answer.binding, answer.result, err = serving.workspaceOrSource(ctx, params, minimum); err != nil {
		return answer, err
	}
	if answer.result == nil {
		if answer.binding == nil {
			return answer, &jsonrpc.Error{Code: -32602, Message: "unknown tool in inactive workspace"}
		}
		call := &mcp.CallToolParams{Name: params.Name, Arguments: params.Arguments, Meta: c.callMeta(ctx, params.Name, params.Meta), InputResponses: params.InputResponses, RequestState: params.RequestState}
		engine, stop := ctx, context.CancelFunc(func() {})
		if minimum == 0 && slices.Contains(c.sourceTools(), params.Name) {
			engine, stop = serving.beforeSourceReserve(ctx, params.Name)
		}
		defer stop()
		answer.result, answer.meta, answer.temporary, err = callNative(engine, answer.binding, call, minimum)
		if isStale(err) {
			if answer.temporary != nil {
				c.releaseTemporary(answer.temporary)
				answer.temporary = nil
			}
			if serving, answer.leave, err = c.projectAgain(ctx, asked, serving, answer.leave); err != nil {
				return answer, err
			}
			stale := answer.binding
			if answer.binding, answer.result, err = serving.reattach(ctx, stale, params, minimum); err != nil {
				return answer, err
			}
			answer.meta = manager.Metadata{}
			if answer.result == nil {
				answer.result, answer.meta, answer.temporary, err = callNative(engine, answer.binding, call, minimum)
			}
		}
		if err != nil {
			if engine.Err() == nil || ctx.Err() != nil {
				return answer, err
			}
			late := serving.lateResult(ctx, params)
			if late == nil {
				return answer, err
			}
			if answer.temporary != nil {
				c.releaseTemporary(answer.temporary)
			}
			answer.result, answer.meta, answer.binding, answer.temporary, err = late, manager.Metadata{}, nil, nil, nil
		}
		if answer.binding != nil {
			// A complete answer no longer needs a speculative read, even
			// if looking up other builds takes the rest of the call.
			stop()
			answer.result = addOtherBuilds(ctx, answer.source(), answer.meta, params, answer.result)
		}
	}
	if short {
		answer.result = shortDeclarations(params.Name, answer.result)
		if params.Name == errorTool {
			answer.result = serving.shortErrors(answer.result)
		}
	}
	answer.forget = c.noteIncomplete(answer.result, answer.source(), params.Name, answer.meta.Identity.ContextID)
	return answer, nil
}

// packageTools take the directory of a package in place of a file.
var packageTools = []string{outlineTool, usesTool, callsTool}

// withPackage replaces such a directory by a file of the package that declares
// the names. The engine takes only a file there. The result tells what is wrong
// with the directory.
func (c *connection) withPackage(ctx context.Context, params *mcp.CallToolParamsRaw) (*mcp.CallToolParamsRaw, *mcp.CallToolResult, error) {
	if !slices.Contains(packageTools, params.Name) || asksForOutline(params) {
		return params, nil, nil
	}
	var named place
	arguments := make(map[string]any)
	if json.Unmarshal(params.Arguments, &named) != nil || json.Unmarshal(params.Arguments, &arguments) != nil || named.File == "" || filepath.Ext(named.File) == ".go" && !c.isDirectory(ctx, named.File) {
		return params, nil, nil // The engine explains wrong arguments.
	}
	var names []string
	for _, name := range append(strings.Split(named.Symbol, "|"), named.Symbols...) {
		if name = strings.TrimSpace(name); name != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return params, nil, nil
	}
	question, err := json.Marshal(map[string]any{"file": named.File, "symbols": names})
	if err != nil {
		return nil, nil, err
	}
	found, err := c.sourceAnswer(ctx, &mcp.CallToolParamsRaw{Name: sourceview.PackageFile, Arguments: question})
	switch {
	case err != nil:
		return nil, nil, err
	case found == nil && c.expectsSource():
		return nil, nil, contract.NewError(contract.CodeNotReady, contract.Identity{}, errors.New("the project is not known yet"))
	case found == nil:
		return params, nil, nil // The caller explains that there is no project.
	case found.Failed || len(found.Declared) != len(names):
		return nil, problem(found.Text), nil
	}
	for i, declared := range found.Declared {
		names[i], arguments["file"] = declared.Name, declared.File
	}
	if named.Symbol != "" {
		arguments["symbol"] = strings.Join(names, "|")
	} else {
		arguments["symbols"] = names
	}
	data, err := json.Marshal(arguments)
	if err != nil {
		return nil, nil, err
	}
	next := *params
	next.Arguments = data
	return &next, nil, nil
}

// withDirectories replaces the directories in a question for errors by the files
// of their packages. The engine takes only files there. It lists the errors of
// the whole module in any case, and more findings for these files. So the
// question for a directory without a package is one for the module.
func (c *connection) withDirectories(ctx context.Context, params *mcp.CallToolParamsRaw) (*mcp.CallToolParamsRaw, *mcp.CallToolResult, error) {
	if params.Name != errorTool {
		return params, nil, nil
	}
	var named place
	arguments := make(map[string]any)
	if json.Unmarshal(params.Arguments, &named) != nil || json.Unmarshal(params.Arguments, &arguments) != nil {
		return params, nil, nil // The engine explains wrong arguments.
	}
	var files []string
	replaced := false
	for _, name := range named.Files {
		if !c.isDirectory(ctx, name) {
			files = append(files, name)
			continue
		}
		replaced = true
		question, err := json.Marshal(map[string]string{"file": name})
		if err != nil {
			return nil, nil, err
		}
		found, err := c.sourceAnswer(ctx, &mcp.CallToolParamsRaw{Name: sourceview.PackageFile, Arguments: question})
		if err != nil {
			return nil, nil, err
		}
		if found != nil && found.Failed && !c.isDirectory(ctx, name) {
			return nil, problem(found.Text), nil // Somebody has just removed it.
		}
		if found == nil || found.Failed {
			continue
		}
		for _, file := range found.Declared {
			files = append(files, file.File)
		}
	}
	if !replaced {
		return params, nil, nil
	}
	delete(arguments, "files")
	if len(files) != 0 {
		arguments["files"] = files
	}
	data, err := json.Marshal(arguments)
	if err != nil {
		return nil, nil, err
	}
	next := *params
	next.Arguments = data
	return &next, nil, nil
}

// shortErrors names the files below the project without its root, as the other
// answers for an agent do.
func (c *connection) shortErrors(result *mcp.CallToolResult) *mcp.CallToolResult {
	c.mu.Lock()
	root := c.target.Root
	c.mu.Unlock()
	if canonical, err := project.CanonicalPath(root); err == nil {
		root = canonical
	}
	if root == "" || result == nil || len(result.Content) != 1 {
		return result
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		return result
	}
	below := strings.TrimSuffix(root, string(filepath.Separator)) + string(filepath.Separator)
	header := regexp.MustCompile("(?m)^File `" + regexp.QuoteMeta(below) + "(.+)` has the following diagnostics:$")
	short := header.ReplaceAllString(text.Text, "File `$1` has the following diagnostics:")
	if short == text.Text {
		return result
	}
	shortened := *result
	shortened.Content = []mcp.Content{&mcp.TextContent{Text: "Paths are relative to " + filepath.ToSlash(root) + "\n\n" + short}}
	return &shortened
}

// withFiles replaces a file name without its directory, such as cli.go, by the
// path of the only file with this name. Tests and compilers print such names,
// and the engine does not find them. The result tells what is wrong with one.
func (c *connection) withFiles(ctx context.Context, params *mcp.CallToolParamsRaw) (*mcp.CallToolParamsRaw, *mcp.CallToolResult, error) {
	if asksForOutline(params) {
		return params, nil, nil // It finds the file itself.
	}
	var named place
	arguments := make(map[string]any)
	if json.Unmarshal(params.Arguments, &named) != nil || json.Unmarshal(params.Arguments, &arguments) != nil {
		return params, nil, nil // The engine explains wrong arguments.
	}
	replaced := false
	whole := func(name string) (string, *mcp.CallToolResult, error) {
		if filepath.Ext(name) != ".go" || !filepath.IsLocal(filepath.FromSlash(name)) || strings.HasPrefix(name, "file:") || c.hasFile(name) {
			return name, nil, nil
		}
		file, err := json.Marshal(map[string]string{"file": name})
		if err != nil {
			return "", nil, err
		}
		found, err := c.sourceAnswer(ctx, &mcp.CallToolParamsRaw{Name: outlineTool, Arguments: file})
		switch {
		case err != nil:
			return "", nil, err
		case found == nil:
			return name, nil, nil // The caller explains that there is no project.
		case found.Failed:
			return "", problem(found.Text), nil
		case found.File != "":
			name, replaced = found.File, true
		}
		return name, nil, nil
	}
	for argument, name := range map[string]string{"file": named.File, "from_file": named.FromFile} {
		found, wrong, err := whole(name)
		if wrong != nil || err != nil {
			return nil, wrong, err
		}
		if found != name {
			arguments[argument] = found
		}
	}
	for i, name := range named.Files {
		found, wrong, err := whole(name)
		if wrong != nil || err != nil {
			return nil, wrong, err
		}
		named.Files[i] = found
	}
	if !replaced {
		return params, nil, nil
	}
	if len(named.Files) != 0 {
		arguments["files"] = named.Files
	}
	data, err := json.Marshal(arguments)
	if err != nil {
		return nil, nil, err
	}
	next := *params
	next.Arguments = data
	return &next, nil, nil
}

// hasFile reports whether a relative path names a file of the project.
func (c *connection) hasFile(name string) bool {
	path := c.inProject(name)
	if path == "" {
		return false
	}
	_, err := os.Lstat(path)
	return err == nil
}

// isDirectory reports whether a path names a directory. Its name can end with .go.
func (c *connection) isDirectory(ctx context.Context, name string) bool {
	path := absolutePath(name)
	if path == "" {
		if c.awaitTarget(ctx) != nil {
			return false
		}
		path = c.inProject(name)
	}
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// inProject returns "" as long as the project is not known.
func (c *connection) inProject(name string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.target.Root == "" {
		return ""
	}
	return filepath.Join(c.target.Root, filepath.FromSlash(name))
}

// withNames replaces a position such as cli.go:133 by the declaration there.
// The engine knows only names. The result tells what is wrong with a position.
func (c *connection) withNames(ctx context.Context, params *mcp.CallToolParamsRaw) (*mcp.CallToolParamsRaw, *mcp.CallToolResult, error) {
	if params.Name != usesTool && params.Name != callsTool && params.Name != outlineTool {
		return params, nil, nil
	}
	var named place
	if json.Unmarshal(params.Arguments, &named) != nil {
		return params, nil, nil // The engine explains wrong arguments.
	}
	wanted := named.Symbols
	if params.Name != outlineTool {
		wanted = strings.Split(named.Symbol, "|")
	}
	if !slices.ContainsFunc(wanted, isPosition) {
		return params, nil, nil
	}
	if sourceview.Positions(wanted) == nil {
		return nil, problem("Names and positions need calls of their own. " + queryTool + " takes both at once."), nil
	}
	if params.Name == outlineTool {
		return params, nil, nil // It takes positions.
	}
	symbols, err := json.Marshal(map[string][]string{"symbols": wanted})
	if err != nil {
		return nil, nil, err
	}
	found, err := c.sourceAnswer(ctx, &mcp.CallToolParamsRaw{Name: outlineTool, Arguments: symbols})
	if err != nil {
		return nil, nil, err
	}
	if found == nil {
		return params, nil, nil // The caller explains that there is no project.
	}
	if len(found.Declared) == 0 {
		return nil, problem(found.Text), nil
	}
	var names, functions []string
	for _, declaration := range found.Declared {
		if declaration.File != found.Declared[0].File {
			return nil, problem("Positions in several files need calls of their own. " + queryTool + " takes all of them at once."), nil
		}
		names = append(names, declaration.Name)
		if declaration.Function && !slices.Contains(functions, declaration.Name) {
			functions = append(functions, declaration.Name)
		}
	}
	if params.Name == callsTool && len(names) > 1 {
		if len(functions) != 1 {
			return nil, nil, &severalFunctions{file: found.Declared[0].File, names: functions}
		}
		names = functions
	}
	arguments := make(map[string]any)
	if err := json.Unmarshal(params.Arguments, &arguments); err != nil {
		return nil, nil, err
	}
	arguments["symbol"], arguments["file"] = strings.Join(names, "|"), found.Declared[0].File
	replaced := *params
	if replaced.Arguments, err = json.Marshal(arguments); err != nil {
		return nil, nil, err
	}
	return &replaced, nil, nil
}

// severalFunctions is the error of a call for one function if its position does
// not mean exactly one.
type severalFunctions struct {
	file  string
	names []string
}

func (e *severalFunctions) Error() string {
	if len(e.names) == 0 {
		return "There is no function in these lines."
	}
	return "These lines have several functions: " + strings.Join(e.names, ", ") + ". Set symbol to one of them. " + queryTool + " answers about all of them at once."
}

// problem is an answer that tells what is wrong with a call.
func problem(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

func isPosition(symbol string) bool {
	_, ok := sourceview.ParsePosition(symbol)
	return ok
}
