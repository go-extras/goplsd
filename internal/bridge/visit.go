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
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
	"github.com/go-extras/goplsd/internal/workspace"
)

const (
	// Another project stays attached this long after its last call. An agent
	// that works there asks again soon.
	visitIdle = 5 * time.Minute
	maxVisits = 8
)

// dirTools have no argument that always names a file. On a resilient
// connection they take a dir. The engine does not know it.
var dirTools = []string{"go_search", "go_package_api", "go_diagnostics", "go_call_hierarchy"}

// fileTools answer only for a Go file.
var fileTools = []string{"go_file_context", "go_symbol_references", "go_rename_symbol"}

// visit is another registered project or Git worktree that a call of this
// connection named by a path. It loads in the background, gives partial
// answers and recovers like the project of the connection itself.
// The fields are guarded by the mutex of the visiting connection.
type visit struct {
	*connection
	cancel context.CancelFunc
	calls  int // running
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
}

// placesOf returns the absolute paths in the arguments of a call. It also
// returns the call without a dir that only this package understands.
func placesOf(params *mcp.CallToolParamsRaw) ([]string, *mcp.CallToolParamsRaw, error) {
	var named place
	if json.Unmarshal(params.Arguments, &named) != nil {
		return nil, params, nil // The engine explains wrong arguments.
	}
	if slices.Contains(fileTools, params.Name) {
		// The project would load only to say the same.
		if info, err := os.Stat(absolutePath(named.File)); err == nil && (info.IsDir() || filepath.Ext(named.File) != ".go") {
			return nil, nil, contract.NewNotGoFileError(info.IsDir())
		}
	}
	candidates := append(slices.Clone(named.Files), named.File, named.FromFile)
	if slices.Contains(dirTools, params.Name) {
		var arguments map[string]json.RawMessage
		if err := json.Unmarshal(params.Arguments, &arguments); err != nil {
			return nil, params, nil //nolint:nilerr // As above.
		}
		if _, ok := arguments["dir"]; ok {
			if named.Dir != "" && absolutePath(named.Dir) == "" {
				return nil, nil, contract.NewContextPathError(false)
			}
			delete(arguments, "dir")
			data, err := json.Marshal(arguments)
			if err != nil {
				return nil, nil, err
			}
			rest := *params
			rest.Arguments = data
			params = &rest
		}
	}
	var paths []string
	for _, candidate := range append(candidates, named.Dir) {
		// A relative path belongs to the project that serves the call.
		if path := absolutePath(candidate); path != "" {
			paths = append(paths, path)
		}
	}
	return paths, params, nil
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
	paths, call, err := placesOf(params)
	if err != nil {
		return nil, nil, nil, err
	}
	var target visitKey
	for i, path := range paths {
		found, err := c.visitOf(ctx, path)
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
	serving, done, err = c.enter(target)
	return serving, call, done, err
}

// visitOf finds the project with a path. The empty key is the project of the
// connection.
func (c *connection) visitOf(ctx context.Context, path string) (visitKey, error) {
	path, err := project.CanonicalPath(path)
	if err != nil {
		return visitKey{}, nil //nolint:nilerr // The engine reports the path.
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
	choices, err := c.router.Choices(ctx, path)
	if err == nil && len(choices) == 0 {
		err = contract.NewContextPathError(true)
	}
	if err != nil {
		if inside && ctx.Err() == nil {
			return visitKey{}, nil
		}
		return visitKey{}, err
	}
	found := visitKey{root: choices[0].Root}
	for _, choice := range choices {
		if choice.Root == root || own.ContextID != "" && choice.ContextID == own.ContextID {
			found = visitKey{}
			break
		}
		if own.Profile != "" && choice.Profile == own.Profile {
			found.profile = own.Profile
		}
	}
	c.mu.Lock()
	if c.places == nil {
		c.places = make(map[string]visitKey)
	}
	c.places[unit] = found
	c.mu.Unlock()
	return found, nil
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
		maps.DeleteFunc(c.places, func(_ string, known visitKey) bool { return known == target })
	}
	if broken {
		wait = 0 // The next call starts again.
	}
	v.idle = time.AfterFunc(wait, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if v.calls == 0 && c.visits[target] == v {
			c.endLocked(target, v)
		}
	})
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
// waits for that.
func (c *connection) endLocked(target visitKey, v *visit) {
	if c.changed {
		return // release owns all visits now
	}
	if v.idle != nil {
		v.idle.Stop()
	}
	delete(c.visits, target)
	c.ending.Go(func() {
		v.cancel()
		if err := v.release(); err != nil {
			c.leaseFailed(err)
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

// withDir adds the argument dir to the tools that have no file. A client that
// starts in one checkout learns here how to ask about another.
func withDir(tools []*mcp.Tool, root string) []*mcp.Tool {
	description := "absolute path of a directory in another registered project or Git worktree to ask about"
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
		extended.InputSchema = schema
		result[i] = &extended
	}
	return result
}
