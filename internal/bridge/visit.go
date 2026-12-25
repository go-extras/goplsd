package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/sourceview"
	"github.com/go-extras/goplsd/internal/watch"
	"github.com/go-extras/goplsd/internal/workspace"
)

const (
	// Another project stays attached this long after its last call. An agent
	// that works there asks again soon.
	visitIdle = 5 * time.Minute
	maxVisits = 8
)

// dirTools can be called without a file. On a resilient connection they take a
// dir. The engine does not know it.
var dirTools = []string{queryTool, "go_search", "go_package_api", "go_diagnostics", "go_call_hierarchy", "go_symbol_references", "go_symbol_source"}

// TakesDir reports whether a tool can be asked about another project by a dir.
func TakesDir(tool string) bool { return slices.Contains(dirTools, tool) }

// fileTools take one file, and it must be a Go file.
var fileTools = []string{"go_file_context", "go_symbol_references", "go_symbol_source", "go_rename_symbol"}

// visit is another registered project or Git worktree that a call of this
// connection named by a path. It loads in the background, gives partial
// answers and recovers like the project of the connection itself.
// The fields are guarded by the mutex of the visiting connection.
type visit struct {
	*connection
	cancel context.CancelFunc
	calls  int // running, or with an answer that is not written yet
	last   time.Time
	idle   *time.Timer
}

// visitKey identifies a visit.
type visitKey struct{ root, profile string }

// place is what a call says about its project.
type place struct {
	File     string   `json:"file"`
	FromFile string   `json:"from_file"`
	Files    []string `json:"files"`
	Dir      string   `json:"dir"`
	Symbol   string   `json:"symbol"`
	Symbols  []string `json:"symbols"`
}

// places are the absolute paths in the arguments of a call.
type places struct {
	paths    []string // with dir
	dir      string
	relative bool // The call also has a path relative to the connection's own project.
}

// placesOf returns the places of a call, and the call without a dir that only
// this package understands.
func placesOf(params *mcp.CallToolParamsRaw) (places, *mcp.CallToolParamsRaw, error) {
	var named place
	if json.Unmarshal(params.Arguments, &named) != nil {
		return places{}, params, nil // The engine explains wrong arguments.
	}
	if slices.Contains(fileTools, params.Name) {
		// The project would load only to say the same.
		if info, err := os.Stat(absolutePath(named.File)); err == nil {
			wrong := filepath.Ext(named.File) != ".go"
			if info.IsDir() {
				wrong = !slices.Contains(packageTools, params.Name)
			}
			if wrong {
				return places{}, nil, contract.NewNotGoFileError(info.IsDir())
			}
		}
	}
	candidates := append(slices.Clone(named.Files), named.File, named.FromFile)
	for _, symbol := range append(strings.Split(named.Symbol, "|"), named.Symbols...) {
		if position, ok := sourceview.ParsePosition(symbol); ok {
			candidates = append(candidates, position.File)
		}
	}
	if slices.Contains(dirTools, params.Name) {
		var arguments map[string]json.RawMessage
		if err := json.Unmarshal(params.Arguments, &arguments); err != nil {
			return places{}, params, nil //nolint:nilerr // As above.
		}
		if _, ok := arguments["dir"]; ok {
			if named.Dir != "" && absolutePath(named.Dir) == "" {
				return places{}, nil, contract.NewContextPathError(false)
			}
			delete(arguments, "dir")
			data, err := json.Marshal(arguments)
			if err != nil {
				return places{}, nil, err
			}
			rest := *params
			rest.Arguments = data
			params = &rest
		}
	}
	var found places
	for _, candidate := range candidates {
		if path := absolutePath(candidate); path != "" {
			found.paths = append(found.paths, path)
		} else if candidate != "" {
			found.relative = true
		}
	}
	if dir := absolutePath(named.Dir); dir != "" {
		// The other paths can be relative to the project that dir selects.
		found.paths, found.dir, found.relative = append(found.paths, dir), dir, false
	}
	return found, params, nil
}

// absolutePath returns "" for any other value.
func absolutePath(value string) string {
	if strings.HasPrefix(value, "file://") {
		path, err := watch.URIPath(value)
		if err != nil {
			return ""
		}
		return path
	}
	if !filepath.IsAbs(value) {
		return ""
	}
	return filepath.Clean(value)
}

// projectOf returns the state of the project that a call is about: this
// connection, or a visit. The caller calls done after it has the answer.
func (c *connection) projectOf(ctx context.Context, params *mcp.CallToolParamsRaw) (serving *connection, call *mcp.CallToolParamsRaw, done func(), err error) {
	named, call, err := placesOf(params)
	if err != nil {
		return nil, nil, nil, err
	}
	var target visitKey
	for i, path := range named.paths {
		found, err := c.visitOf(ctx, path, path == named.dir)
		if err != nil {
			return nil, nil, nil, err
		}
		if i > 0 && found != target {
			return nil, nil, nil, contract.NewSeveralProjectsError()
		}
		target = found
	}
	if target.root == "" {
		return c, call, func() {}, nil
	}
	if named.relative {
		return nil, nil, nil, contract.NewSeveralProjectsError()
	}
	serving, done, err = c.enter(target)
	return serving, call, done, err
}

// projectAgain repeats projectOf for a call whose workspace the service has
// retired. The registration of a visited project can have changed, and with it
// the root and the profile that belong to the path.
func (c *connection) projectAgain(ctx context.Context, params *mcp.CallToolParamsRaw, serving *connection, done func()) (*connection, func(), error) {
	if serving == c {
		return serving, done, nil
	}
	c.mu.Lock()
	for target, v := range c.visits {
		if v.connection == serving {
			c.forgetLocked(target)
		}
	}
	c.mu.Unlock()
	again, _, left, err := c.projectOf(ctx, params)
	if err != nil {
		return serving, done, err
	}
	done()
	return again, left, nil
}

// forgetLocked makes the next call look up the paths of a visit again.
func (c *connection) forgetLocked(target visitKey) {
	maps.DeleteFunc(c.places, func(_ string, known visitKey) bool { return known == target })
}

// visitOf finds the project with a path. The empty key is the project of the
// connection. Its engine reports a file that it does not know. It never sees a
// dir, and would answer for the wrong project, so that is an error here.
func (c *connection) visitOf(ctx context.Context, path string, dir bool) (visitKey, error) {
	path, err := project.CanonicalPath(path)
	if err != nil {
		if dir {
			return visitKey{}, contract.NewDirError(err)
		}
		return visitKey{}, nil
	}
	if err := c.awaitTarget(ctx); err != nil {
		return visitKey{}, err
	}
	unit := moduleOf(path)
	c.mu.Lock()
	own := c.target
	known, ok := c.places[unit]
	c.mu.Unlock()
	if ok && unit != "" {
		return known, nil
	}
	root := ""
	if own.Root != "" {
		if root, err = project.CanonicalPath(own.Root); err != nil {
			root = own.Root
		}
	}
	inside := root != "" && workspace.Contains(root, path)
	if inside && (unit == "" || unit == root) {
		return visitKey{}, nil
	}
	choices, err := c.choicesAt(ctx, path)
	if err != nil {
		if inside && !dir && ctx.Err() == nil {
			return visitKey{}, nil
		}
		if dir && workspace.ModuleOf(path) == "" {
			if modules, unchecked := c.modulesInstead(ctx, own, path, err); len(modules) != 0 {
				err = contract.NewNoModuleError(modules, unchecked)
			}
		}
		return visitKey{}, err
	}
	chosen := c.choose(ctx, own, choices)
	if chosen.Failure != nil {
		// Another profile would answer for the wrong build.
		if inside && !dir {
			return visitKey{}, nil
		}
		return visitKey{}, chosen.Failure
	}
	found := visitKey{root: chosen.Root, profile: chosen.Profile}
	if chosen.Root == root || own.ContextID != "" && chosen.ContextID == own.ContextID {
		found = visitKey{}
	}
	c.mu.Lock()
	if c.places == nil {
		c.places = make(map[string]visitKey)
	}
	c.places[unit] = found
	c.mu.Unlock()
	return found, nil
}

// EnrollingRouter can register the module around a path that no project has.
type EnrollingRouter interface {
	Enroll(ctx context.Context, path string) (added bool, err error)
}

// choicesAt returns the contexts for a path. If the user lets the launcher
// register projects, a module without a project becomes one.
func (c *connection) choicesAt(ctx context.Context, path string) ([]Choice, error) {
	choices, err := c.router.Choices(ctx, path)
	if err == nil && len(choices) == 0 {
		err = contract.NewContextPathError(true)
	}
	router, ok := c.router.(EnrollingRouter)
	if !ok || !c.enrolls || !isUnknown(err) {
		return choices, err
	}
	added, failed := router.Enroll(ctx, path)
	if failed != nil {
		return nil, failed
	}
	if !added {
		return nil, err
	}
	return c.router.Choices(ctx, path)
}

func isUnknown(err error) bool {
	failure, ok := errors.AsType[*contract.Error](err)
	return ok && failure.Data().Code == contract.CodeUnknownContext
}

// modulesInstead returns the modules that a call can select after it named a
// directory without one. Any other failure needs its own reason.
func (c *connection) modulesInstead(ctx context.Context, own Selection, path string, err error) (modules []string, unchecked int) {
	failure, ok := errors.AsType[*contract.Error](err)
	if !ok {
		return nil, 0
	}
	code := failure.Data().Code
	if code != contract.CodeUnknownContext && code != contract.CodeAmbiguousContext && code != contract.CodeUnavailableRoot {
		return nil, 0
	}
	modules, _ = workspace.Modules(ctx, path)
	if len(modules) == 0 {
		modules = modulesAround(ctx, path)
	}
	return c.served(ctx, own, modules)
}

func (c *connection) choose(ctx context.Context, own Selection, choices []Choice) Choice {
	return bestChoice(choices, own.ContextID, c.ownProfile(ctx, own, choices))
}

// bestChoice returns the context of a path that is most like the connection's
// own: that context itself, the one with the same profile, or the one that the
// project uses by default. Profiles can put one module into different roots.
func bestChoice(choices []Choice, contextID, profile string) Choice {
	for _, fits := range []func(Choice) bool{
		func(choice Choice) bool { return contextID != "" && choice.ContextID == contextID },
		func(choice Choice) bool { return profile != "" && choice.Profile == profile },
		func(choice Choice) bool { return choice.Default },
	} {
		if i := slices.IndexFunc(choices, fits); i >= 0 {
			return choices[i]
		}
	}
	return choices[0]
}

// ownProfile returns the build profile of the session. Without a selected one,
// it is the default of the session's project. The name does not matter if there
// is only one choice.
func (c *connection) ownProfile(ctx context.Context, own Selection, choices []Choice) string {
	if own.Profile != "" || own.Root == "" || len(choices) < 2 {
		return own.Profile
	}
	c.mu.Lock()
	known := c.profile
	c.mu.Unlock()
	if known != "" {
		return known
	}
	mine, err := c.router.Choices(ctx, own.Root)
	if err != nil {
		return "" // The session's own project does not work.
	}
	for _, choice := range mine {
		if choice.Default {
			known = choice.Profile
		}
	}
	c.mu.Lock()
	c.profile = known
	c.mu.Unlock()
	return known
}

// working leaves out the profiles that fail.
func working(choices []Choice) []Choice {
	return slices.DeleteFunc(choices, func(choice Choice) bool { return choice.Failure != nil })
}

// awaitTarget waits until the launcher has selected the project.
func (c *connection) awaitTarget(ctx context.Context) error {
	timer := time.NewTimer(patience(ctx))
	defer timer.Stop()
	select {
	case <-c.located:
	case <-timer.C:
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

// modulesAround returns the Go modules of the checkout around a directory.
func modulesAround(ctx context.Context, directory string) []string {
	if directory == "" {
		return nil
	}
	directory, err := project.CanonicalPath(directory)
	if err != nil {
		return nil
	}
	checkout := workspace.CheckoutOf(directory)
	if checkout == "" {
		return nil
	}
	modules, _ := workspace.Modules(ctx, checkout)
	return modules
}

// served returns those of the first modules that a call can select with dir,
// and the number of the modules after them. An agent would only get another
// error for a module that it leaves out.
func (c *connection) served(ctx context.Context, own Selection, modules []string) (served []string, unchecked int) {
	unchecked = max(0, len(modules)-maxListedModules)
	modules = modules[:len(modules)-unchecked]
	known := make([]bool, len(modules))
	var checks sync.WaitGroup
	for i, module := range modules {
		checks.Go(func() {
			choices, err := c.router.Choices(ctx, module)
			if c.enrolls && isUnknown(err) {
				known[i] = true // The call with this dir registers it.
				return
			}
			known[i] = err == nil && len(choices) != 0 && c.choose(ctx, own, choices).Failure == nil
		})
	}
	checks.Wait()
	for i, module := range modules {
		if known[i] {
			served = append(served, module)
		}
	}
	return served, unchecked
}

// moduleOf returns the innermost directory around a path that begins a module
// or a checkout. All files below it, up to the next such directory, belong to
// the same project.
func moduleOf(path string) string {
	for dir := path; ; dir = filepath.Dir(dir) {
		for _, marker := range []string{"go.mod", ".git"} {
			if _, err := os.Lstat(filepath.Join(dir, marker)); err == nil {
				return dir
			}
		}
		if dir == filepath.Dir(dir) {
			return ""
		}
	}
}

// enter returns the visit of a project and starts it if necessary.
func (c *connection) enter(target visitKey) (*connection, func(), error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.changed || c.lifetime.Err() != nil {
		return nil, nil, contract.NewError(contract.CodeStaleGeneration, contract.Identity{}, nil)
	}
	v := c.visits[target]
	if v == nil {
		if len(c.visits) >= maxVisits && !c.makeRoomLocked() {
			return nil, nil, contract.NewError(contract.CodeOverloaded, contract.Identity{}, nil)
		}
		lifetime, cancel := context.WithCancel(c.lifetime)
		v = &visit{cancel: cancel, connection: &connection{router: c.router, clientID: c.clientID,
			selection: Selection{Root: target.root, Profile: target.profile, Multi: true, Resilient: true},
			lifetime:  lifetime, wire: c.wire, initializationTimeout: c.initializationTimeout, located: make(chan struct{})}}
		v.startResilient()
		if c.visits == nil {
			c.visits = make(map[visitKey]*visit)
		}
		c.visits[target] = v
	}
	if v.idle != nil {
		v.idle.Stop()
		v.idle = nil // Its function can already wait for the lock.
	}
	v.calls++
	return v.connection, func() { c.leave(target, v) }, nil
}

func (c *connection) leave(target visitKey, v *visit) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v.calls--
	if v.calls != 0 || c.changed || c.visits[target] != v {
		return
	}
	v.last = time.Now()
	wait := visitIdle
	failed, broken := v.condition()
	if failed {
		// The next call looks for the project again. It can have moved.
		c.forgetLocked(target)
	}
	if broken {
		wait = 0 // The next call starts again.
	}
	var idle *time.Timer
	idle = time.AfterFunc(wait, func() { c.expire(target, v, &idle) })
	v.idle = idle
}

// expire ends a visit unless a call has used it after the timer started.
func (c *connection) expire(target visitKey, v *visit, idle **time.Timer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if v.idle == *idle && c.visits[target] == v {
		c.endLocked(target, v)
	}
}

// condition reports a failure, and whether a new load does not repair it.
func (v *visit) condition() (failed, broken bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.err != nil || v.workspace.State == stateDegraded, v.err != nil
}

// makeRoomLocked ends the visit that has been idle for the longest time.
func (c *connection) makeRoomLocked() bool {
	var oldest *visit
	var target visitKey
	for candidate, v := range c.visits {
		if v.calls == 0 && (oldest == nil || v.last.Before(oldest.last)) {
			oldest, target = v, candidate
		}
	}
	if oldest == nil {
		return false
	}
	c.endLocked(target, oldest)
	return true
}

// endLocked releases a visit in the background. The connection's release
// waits for that. The next visit looks for the project again, because its
// registration can change in the meantime.
func (c *connection) endLocked(target visitKey, v *visit) {
	if c.changed {
		return // release owns all visits now
	}
	if v.idle != nil {
		v.idle.Stop()
	}
	delete(c.visits, target)
	c.forgetLocked(target)
	c.ending.Go(func() {
		v.cancel()
		if err := v.release(); err != nil {
			// The other projects of the connection still work.
			c.reportAtRelease(err)
		}
	})
}

// releaseVisits runs after changed is set, so no visit starts or ends beside it.
func (c *connection) releaseVisits() error {
	c.mu.Lock()
	visits := slices.Collect(maps.Values(c.visits))
	c.visits = nil
	c.mu.Unlock()
	var failures []error
	for _, v := range visits {
		if v.idle != nil {
			v.idle.Stop()
		}
		v.cancel()
		failures = append(failures, v.release())
	}
	c.ending.Wait()
	return errors.Join(failures...)
}

// withPath returns the tools that can answer for a path.
func withPath(tools []*mcp.Tool) []*mcp.Tool {
	return slices.DeleteFunc(slices.Clone(tools), func(tool *mcp.Tool) bool {
		return !slices.Contains(dirTools, tool.Name) && !slices.Contains(fileTools, tool.Name)
	})
}

// The engine does not know the outline, so its schema does not have it.
const (
	outlineFile = "the absolute path to a file that declares or uses the symbols, or to the directory of their package. Omit it if you know only the names. " +
		"Without symbols, the file or the directory of the package to list"
	outlineDescription = "\n\nWithout symbols, it lists what a file or a package declares, with the signatures and lines: " +
		`{"file": "/path/to/file.go"} or {"file": "/path/to/package"}. This also works while the project is loading.` + "\n"
)

// withDir adds the argument dir to the tools that work without a file. A client that
// starts in one checkout learns here how to ask about another.
func withDir(tools []*mcp.Tool, root string) []*mcp.Tool {
	description := "absolute path of a directory in another Go project or Git worktree to ask about"
	if root != "" {
		description += fmt.Sprintf(" (default: %s)", root)
	}
	result := slices.Clone(tools)
	for i, tool := range result {
		if !slices.Contains(dirTools, tool.Name) {
			continue
		}
		var schema map[string]any
		data, err := json.Marshal(tool.InputSchema)
		if err != nil || json.Unmarshal(data, &schema) != nil {
			continue
		}
		properties, ok := schema["properties"].(map[string]any)
		if !ok {
			properties = map[string]any{}
		}
		properties["dir"] = map[string]any{"type": "string", "description": description}
		schema["properties"] = properties
		extended := *tool
		if tool.Name == outlineTool {
			delete(schema, "required")
			properties["file"] = map[string]any{"type": "string", "description": outlineFile}
			extended.Description = strings.TrimSpace(tool.Description) + outlineDescription
		}
		extended.InputSchema = schema
		result[i] = &extended
	}
	return result
}
