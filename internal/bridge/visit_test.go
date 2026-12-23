package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
)

// checkoutRouter knows the projects in some directories. The ID of a context
// is the directory's name. The engine answers with this ID and the arguments.
type checkoutRouter struct {
	*sourceRouter
	roots   []string // the registered projects, innermost first
	shared  map[string]string
	lookups []string
	loads   []string
	load    func(ctx context.Context, name string) error
}

func newCheckoutRouter(roots ...string) *checkoutRouter {
	r := &checkoutRouter{sourceRouter: &sourceRouter{testRouter: &testRouter{}}, roots: roots}
	r.onCall = func(_ context.Context, b *testBinding, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
		data, err := json.Marshal(params.Arguments)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: b.contextID + " " + string(data)}}}, err
	}
	return r
}

func (r *checkoutRouter) AttachInitialization(ctx context.Context, selection Selection, clientID string) (Binding, error) {
	name := filepath.Base(selection.Root)
	r.mu.Lock()
	r.loads = append(r.loads, name+selection.Profile)
	r.mu.Unlock()
	if r.load != nil {
		if err := r.load(ctx, name); err != nil {
			return nil, err
		}
	}
	return r.attach(Selection{ContextID: name}, clientID)
}

func (r *checkoutRouter) Choices(_ context.Context, path string) ([]Choice, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lookups = append(r.lookups, path)
	for _, root := range r.roots {
		if path == root || strings.HasPrefix(path, root+string(filepath.Separator)) {
			if owner := r.shared[root]; owner != "" {
				root = owner
			}
			name := filepath.Base(root)
			return []Choice{{ContextID: name, Root: root, Profile: "default"}, {ContextID: name + "-linux", Root: root, Profile: "linux"}}, nil
		}
	}
	return nil, contract.NewContextPathError(true)
}

// checkouts creates directories, each with a module and a checkout.
func checkouts(t *testing.T, names ...string) (string, []string) {
	t.Helper()
	c := qt.New(t)
	base, err := project.CanonicalPath(t.TempDir())
	c.Assert(err, qt.IsNil)
	roots := make([]string, len(names))
	for i, name := range names {
		roots[i] = filepath.Join(base, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(roots[i], 0o700), qt.IsNil)
		c.Assert(os.WriteFile(filepath.Join(roots[i], ".git"), nil, 0o600), qt.IsNil)
		c.Assert(os.WriteFile(filepath.Join(roots[i], "go.mod"), nil, 0o600), qt.IsNil)
	}
	return base, roots
}

func resilientClientOf(t *testing.T, router Router, selection Selection) (*mcp.ClientSession, func()) {
	t.Helper()
	selection.Multi, selection.Resilient = true, true
	return connectClientTestWithLookup(t, router, selection, nil,
		mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil), nil, 30*time.Second, 2*time.Minute)
}

func answer(t *testing.T, client *mcp.ClientSession, tool string, arguments map[string]any) string {
	t.Helper()
	c := qt.New(t)
	result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: arguments})
	c.Assert(err, qt.IsNil)
	var text strings.Builder
	for _, content := range result.Content {
		part, ok := content.(*mcp.TextContent)
		c.Assert(ok, qt.IsTrue)
		text.WriteString(part.Text)
	}
	return text.String()
}

func TestFileSelectsItsProject(t *testing.T) {
	t.Parallel()
	base, roots := checkouts(t, "main", "main/.claude/worktrees/tree", "other", "main/tools", "main/nested")
	mainRoot, tree, other, tools, nested := roots[0], roots[1], roots[2], roots[3], roots[4]
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		// The go.work of the main project uses the module in tools. The one
		// in nested has a context of its own.
		router := newCheckoutRouter(tree, tools, nested, mainRoot, other)
		router.shared = map[string]string{tools: mainRoot}
		client, closeClient := resilientClientOf(t, router, Selection{Root: mainRoot})
		file := func(elements ...string) map[string]any {
			return map[string]any{"file": filepath.Join(append(elements, "x.go")...)}
		}
		for _, test := range []struct {
			tool      string
			arguments map[string]any
			context   string
		}{
			{"go_file_context", file(mainRoot, "pkg"), "main"},
			{"go_file_context", map[string]any{"file": "pkg/x.go"}, "main"},
			{"go_file_context", file(tree, "pkg"), "tree"},
			{"go_file_context", file(tree, "other"), "tree"},
			{"go_file_context", file(other), "other"},
			{"go_file_context", file(tools), "main"},
			{"go_file_context", file(tools, "pkg"), "main"},
			{"go_file_context", file(nested, "pkg"), "nested"},
			{"go_file_context", map[string]any{"file": "file://" + filepath.ToSlash(filepath.Join(other, "x.go"))}, "other"},
			{"go_diagnostics", map[string]any{"files": []string{filepath.Join(tree, "a.go"), filepath.Join(tree, "b.go")}}, "tree"},
			{"go_call_hierarchy", map[string]any{"symbol": "F", "from_file": filepath.Join(other, "x.go")}, "other"},
			{"go_workspace", map[string]any{"dir": other}, "other"},
			{"go_search", map[string]any{"query": "x"}, "main"},
		} {
			data, err := json.Marshal(test.arguments)
			c.Assert(err, qt.IsNil)
			c.Check(answer(t, client, test.tool, test.arguments), qt.Equals, test.context+" "+string(data))
		}
		// Each directory needs one lookup, and each project one load.
		c.Assert(router.lookups, qt.HasLen, 4)
		c.Assert(router.loads, qt.DeepEquals, []string{"main", "tree", "other", "nested"})

		mixed := map[string]any{"files": []string{filepath.Join(tree, "a.go"), filepath.Join(mainRoot, "b.go")}}
		c.Check(answer(t, client, "go_diagnostics", mixed), qt.Contains, "Make one call for each of them")
		c.Check(answer(t, client, "go_file_context", file(base)), qt.Contains, "no registered Go project contains this path")
		closeClient()
		c.Assert(router.released.Load(), qt.Equals, int32(4))
	})
}

func TestDirSelectsAProject(t *testing.T) {
	t.Parallel()
	_, roots := checkouts(t, "main", "other")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := newCheckoutRouter(roots...)
		client, closeClient := resilientClientOf(t, router, Selection{Root: roots[0], Profile: "linux"})
		defer closeClient()
		// The engine never sees this argument.
		c.Check(answer(t, client, "go_search", map[string]any{"query": "x", "dir": roots[1]}), qt.Equals, `other {"query":"x"}`)
		c.Check(answer(t, client, "go_search", map[string]any{"query": "x", "dir": roots[0]}), qt.Equals, `main {"query":"x"}`)
		c.Check(answer(t, client, "go_search", map[string]any{"query": "x", "dir": ""}), qt.Equals, `main {"query":"x"}`)
		c.Check(answer(t, client, "go_search", map[string]any{"query": "x", "dir": "pkg"}), qt.Contains, "absolute path")
		// The other project uses the build profile of this session.
		c.Assert(router.loads, qt.DeepEquals, []string{"mainlinux", "otherlinux"})
	})
}

// Such a call must not load the project first.
func TestFileThatIsNoGoFileIsRefusedAtOnce(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	_, roots := checkouts(t, "main", "other")
	router := newCheckoutRouter(roots...)
	client, closeAll := resilientClientOf(t, router, Selection{})
	defer closeAll()
	for _, tool := range fileTools {
		c.Assert(answer(t, client, tool, map[string]any{"file": filepath.Join(roots[1], "go.mod")}), qt.Contains, "is not one")
		c.Assert(answer(t, client, tool, map[string]any{"file": roots[1]}), qt.Contains, "is a directory")
	}
	c.Assert(router.loads, qt.HasLen, 0)
	c.Assert(router.lookups, qt.HasLen, 0)
	c.Assert(answer(t, client, "go_search", map[string]any{"query": "x"}), qt.Contains, "set dir to a directory of a registered project")
}

func TestToolsTakeADir(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	for _, tool := range withDir(nativeTools(), "/main") {
		data, err := json.Marshal(tool.InputSchema)
		c.Assert(err, qt.IsNil)
		switch tool.Name {
		case "go_search", "go_package_api", "go_diagnostics", "go_call_hierarchy":
			c.Check(string(data), qt.Contains, "(default: /main)", qt.Commentf("%s", tool.Name))
		default:
			c.Check(string(data), qt.Not(qt.Contains), "/main", qt.Commentf("%s", tool.Name))
		}
	}
	// The catalog itself is shared by all connections.
	data, err := json.Marshal(nativeTools())
	c.Assert(err, qt.IsNil)
	c.Assert(string(data), qt.Not(qt.Contains), "/main")
}

// Another project behaves like the first one while it loads or cannot load.
func TestOtherProjectLoadsInTheBackground(t *testing.T) {
	t.Parallel()
	_, roots := checkouts(t, "main", "slow", "broken")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := newCheckoutRouter(roots...)
		router.load = func(ctx context.Context, name string) error {
			switch name {
			case "slow":
				time.Sleep(time.Minute)
			case "broken":
				return refusal(contract.CodeInvalidConfiguration)
			}
			return ctx.Err()
		}
		client, closeClient := resilientClientOf(t, router, Selection{Root: roots[0]})
		defer closeClient()
		slow := map[string]any{"file": filepath.Join(roots[1], "x.go")}
		start := time.Now()
		c.Check(answer(t, client, "go_native", slow), qt.Contains, "PARTIAL ANSWER")
		c.Check(time.Since(start), qt.Equals, partialWait)
		c.Check(answer(t, client, "go_file_context", slow), qt.Contains, "still loading")
		wrong := map[string]any{"file": filepath.Join(roots[2], "x.go")}
		c.Check(answer(t, client, "go_file_context", wrong), qt.Contains, "could not be loaded")
		// The project of the session does not suffer.
		c.Check(answer(t, client, "go_search", map[string]any{"query": "x"}), qt.Equals, `main {"query":"x"}`)
		c.Check(attachmentStatus(t, client, false).Root, qt.Equals, roots[0])
		time.Sleep(time.Minute)
		c.Check(answer(t, client, "go_file_context", slow), qt.Contains, "slow {")
		// After a failure, the directory can belong to another registration.
		router.mu.Lock()
		router.shared = map[string]string{roots[2]: roots[0]}
		router.mu.Unlock()
		c.Check(answer(t, client, "go_file_context", wrong), qt.Contains, "main {")
	})
}

func TestIdleProjectIsReleased(t *testing.T) {
	t.Parallel()
	names := []string{"main"}
	for i := range maxVisits + 1 {
		names = append(names, fmt.Sprintf("p%d", i))
	}
	_, roots := checkouts(t, names...)
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := newCheckoutRouter(roots...)
		client, closeClient := resilientClientOf(t, router, Selection{Root: roots[0]})
		ask := func(root string) string {
			return answer(t, client, "go_file_context", map[string]any{"file": filepath.Join(root, "x.go")})
		}
		for _, root := range roots[1 : maxVisits+1] {
			c.Assert(ask(root), qt.Contains, filepath.Base(root)+" {")
			time.Sleep(time.Second)
		}
		c.Assert(router.released.Load(), qt.Equals, int32(0))
		// The oldest one makes room for another.
		c.Assert(ask(roots[maxVisits+1]), qt.Contains, "p8 {")
		synctest.Wait()
		c.Assert(router.released.Load(), qt.Equals, int32(1))
		time.Sleep(visitIdle)
		synctest.Wait()
		c.Assert(router.released.Load(), qt.Equals, int32(maxVisits+1))
		c.Assert(ask(roots[1]), qt.Contains, "p0 {")
		c.Assert(router.loads, qt.HasLen, maxVisits+3)
		closeClient()
		c.Assert(router.released.Load(), qt.Equals, int32(maxVisits+3))
	})
}

func TestProjectListIsShort(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	router := &listRouter{checkoutRouter: newCheckoutRouter("/main", "/other")}
	client, closeClient := resilientClientOf(t, router, Selection{Root: "/main"})
	defer closeClient()
	text := answer(t, client, "goplsd_contexts", nil)
	c.Assert(text, qt.Contains, "No Go project is registered")
	router.projects = []Project{
		{Root: "/broken"},
		{Root: "/main", Worktrees: 62, Contexts: []Choice{{ContextID: "c-1", Profile: "default"}}},
		{Root: "/other", Worktrees: 1, Contexts: []Choice{{ContextID: "c-2", Profile: "default"}, {ContextID: "c-3", Profile: "linux"}}},
	}
	text = answer(t, client, "goplsd_contexts", nil)
	c.Assert(text, qt.Matches, `The go_\* tools answer .*\n
/broken
/main and 62 worktrees: c-1
/other and 1 worktree: default c-2, linux c-3`)
	c.Assert(router.lookups, qt.HasLen, 0)
	text = answer(t, client, "goplsd_contexts", map[string]any{"path": "/other/x.go"})
	c.Assert(text, qt.Matches, `(?s).*\n/other: default other, linux other-linux`)
}

type listRouter struct {
	*checkoutRouter
	projects []Project
}

func (r *listRouter) Projects(context.Context) ([]Project, error) { return r.projects, nil }
