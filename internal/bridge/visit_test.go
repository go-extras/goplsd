package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/watch"
	"github.com/go-extras/goplsd/internal/workspace"
)

// checkoutRouter knows the projects in some directories. The ID of a context
// is the directory's name. The engine answers with this ID and the arguments.
type checkoutRouter struct {
	*sourceRouter
	roots   []string // the registered projects, innermost first
	shared  map[string]string
	choices []Choice // of every project, if set
	own     []Choice // of the first path that is a root, if set
	broken  string   // the root whose linux profile fails
	refused string   // a path that the service may not look up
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

// loadsAfter returns all loads as if that of the session's own project had been
// the first. It runs in the background, so a call can overtake it.
func (r *checkoutRouter) loadsAfter(t *testing.T, own string) []string {
	t.Helper()
	for range 500 {
		r.mu.Lock()
		loads := slices.Clone(r.loads)
		r.mu.Unlock()
		if i := slices.Index(loads, own); i >= 0 {
			return append([]string{own}, slices.Delete(loads, i, i+1)...)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s was not loaded", own)
	return nil
}

func (r *checkoutRouter) Choices(_ context.Context, path string) ([]Choice, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lookups = append(r.lookups, path)
	if path == r.refused {
		return nil, contract.NewError(contract.CodePermissionDenied, contract.Identity{}, nil)
	}
	for _, root := range r.roots {
		if path == root || strings.HasPrefix(path, root+string(filepath.Separator)) {
			if owner := r.shared[root]; owner != "" {
				root = owner
			}
			name := filepath.Base(root)
			if r.own != nil && path == root {
				return slices.Clone(r.own), nil
			}
			if r.choices != nil {
				return slices.Clone(r.choices), nil
			}
			choices := []Choice{{ContextID: name, Root: root, Profile: "default", Default: true}, {ContextID: name + "-linux", Root: root, Profile: "linux"}}
			if root == r.broken {
				choices[1].Failure = contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, nil)
			}
			return choices, nil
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
	return answerText(c, result)
}

func answerText(c *qt.C, result *mcp.CallToolResult) string {
	c.Helper()
	var text strings.Builder
	for _, content := range result.Content {
		part, ok := content.(*mcp.TextContent)
		c.Assert(ok, qt.IsTrue)
		text.WriteString(part.Text)
	}
	return text.String()
}

// enrollRouter can register the project in one directory.
type enrollRouter struct {
	*checkoutRouter
	free     string
	enrolled int
	failure  error
}

func (r *enrollRouter) Enroll(_ context.Context, path string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.enrolled++
	if r.failure != nil || !workspace.Contains(r.free, path) {
		return false, r.failure
	}
	r.roots = append(r.roots, r.free)
	return true, nil
}

// A launcher that registers the project of its directory also lets a call
// register another one. Without it, the user decides about each project.
func TestCallRegistersAnUnknownModule(t *testing.T) {
	t.Parallel()
	base, roots := checkouts(t, "main", "clone", "foreign")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		connect := func(automatic bool) (*enrollRouter, *mcp.ClientSession, func()) {
			t.Helper()
			router := &enrollRouter{checkoutRouter: newCheckoutRouter(roots[0]), free: roots[1]}
			var lookup chan Lookup
			selection := Selection{Multi: true, Resilient: true, Root: roots[0]}
			if automatic {
				lookup = make(chan Lookup, 1)
				lookup <- Lookup{Root: roots[0]}
				selection.Root = ""
			}
			client, closeClient := connectClientTestWithLookup(t, router, selection, lookup,
				mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil), nil, 30*time.Second, 2*time.Minute)
			return router, client, closeClient
		}
		search := func(client *mcp.ClientSession, dir string) string {
			t.Helper()
			return answer(t, client, "go_search", map[string]any{"query": "x", "dir": dir})
		}
		const unknown = "no registered Go project contains this path"

		router, client, closeClient := connect(true)
		for range 2 {
			c.Check(search(client, roots[1]), qt.Equals, `clone {"query":"x"}`)
		}
		c.Check(answer(t, client, "go_file_context", map[string]any{"file": filepath.Join(roots[1], "x.go")}), qt.Contains, "clone ")
		c.Check(router.enrolled, qt.Equals, 1)
		c.Check(search(client, roots[2]), qt.Contains, unknown)
		c.Check(search(client, base), qt.Contains, unknown)
		router.failure = contract.NewError(contract.CodePermissionDenied, contract.Identity{}, nil)
		c.Check(search(client, roots[2]), qt.Contains, "access to the requested operation is denied")
		closeClient()

		router, client, closeClient = connect(false)
		c.Check(search(client, roots[1]), qt.Contains, unknown)
		c.Check(router.enrolled, qt.Equals, 0)
		closeClient()
	})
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
			{"go_file_context", map[string]any{"file": watch.PathURI(filepath.Join(other, "x.go"))}, "other"},
			{"go_diagnostics", map[string]any{"files": []string{filepath.Join(tree, "a.go"), filepath.Join(tree, "b.go")}}, "tree"},
			{"go_call_hierarchy", map[string]any{"symbol": "F", "from_file": filepath.Join(other, "x.go")}, "other"},
			{"go_symbol_source", map[string]any{"file": filepath.Join(other, "x.go"), "symbols": []string{"F"}}, "other"},
			{"go_workspace", map[string]any{"dir": other}, "other"},
			{"go_search", map[string]any{"query": "x"}, "main"},
		} {
			data, err := json.Marshal(test.arguments)
			c.Assert(err, qt.IsNil)
			c.Check(answer(t, client, test.tool, test.arguments), qt.Equals, test.context+" "+string(data))
		}
		// Each directory and the session's profile need one lookup, and each
		// project one load.
		c.Assert(router.lookups, qt.HasLen, 5)
		c.Assert(router.loadsAfter(t, "main"), qt.DeepEquals, []string{"main", "treedefault", "otherdefault", "nesteddefault"})

		mixed := map[string]any{"files": []string{filepath.Join(tree, "a.go"), filepath.Join(mainRoot, "b.go")}}
		c.Check(answer(t, client, "go_diagnostics", mixed), qt.Contains, "Make one call for each of them")
		mixed = map[string]any{"files": []string{filepath.Join(tree, "a.go"), "b.go"}}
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
		c.Check(answer(t, client, "go_symbol_references", map[string]any{"symbol": "T.M", "dir": roots[1]}), qt.Equals, `other {"symbol":"T.M"}`)
		c.Check(answer(t, client, "go_search", map[string]any{"query": "x", "dir": ""}), qt.Equals, `main {"query":"x"}`)
		c.Check(answer(t, client, "go_search", map[string]any{"query": "x", "dir": "pkg"}), qt.Contains, "absolute path")
		// A relative path belongs to the project of dir.
		c.Check(answer(t, client, "go_diagnostics", map[string]any{"files": []string{"x.go"}, "dir": roots[1]}), qt.Equals, `other {"files":["x.go"]}`)
		// The other project uses the build profile of this session.
		c.Assert(router.loadsAfter(t, "mainlinux"), qt.DeepEquals, []string{"mainlinux", "otherlinux"})
	})
}

// The engine never sees a dir, so nothing else would report a wrong one.
func TestUnusableDirIsNotIgnored(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	base, roots := checkouts(t, "main", "main/.claude/worktrees/tree", "main/nested")
	mainRoot, tree, nested := roots[0], roots[1], roots[2]
	router := newCheckoutRouter(tree, mainRoot)
	client, closeClient := resilientClientOf(t, router, Selection{Root: mainRoot})
	defer closeClient()
	loop := filepath.Join(base, "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Logf("no symbolic links here: %v", err)
	} else {
		c.Check(answer(t, client, "go_search", map[string]any{"query": "x", "dir": loop}), qt.Contains, "goplsd cannot find out which project")
		// The engine reports a file.
		c.Check(answer(t, client, "go_file_context", map[string]any{"file": filepath.Join(loop, "x.go")}), qt.Contains, "main ")
	}

	router.mu.Lock()
	router.roots = nil // The service does not know the nested checkouts any more.
	router.mu.Unlock()
	for _, dir := range []string{tree, nested} {
		c.Check(answer(t, client, "go_symbol_references", map[string]any{"symbol": "F", "dir": dir}), qt.Contains, "no registered Go project contains this path")
		c.Check(answer(t, client, "go_symbol_references", map[string]any{"symbol": "F", "file": filepath.Join(dir, "x.go")}), qt.Contains, "main ")
	}
	c.Check(answer(t, client, "go_search", map[string]any{"query": "x", "dir": filepath.Join(mainRoot, "pkg")}), qt.Equals, `main {"query":"x"}`)

	router.mu.Lock()
	router.roots = []string{nested}
	router.choices = []Choice{{Root: nested, Profile: "default", Default: true, Failure: contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, nil)}}
	router.mu.Unlock()
	c.Check(answer(t, client, "go_search", map[string]any{"query": "x", "dir": nested}), qt.Not(qt.Contains), "main ")
	c.Check(answer(t, client, "go_file_context", map[string]any{"file": filepath.Join(nested, "x.go")}), qt.Contains, "main ")
}

// An agent can only choose a module that it knows.
func TestDirOutsideModulesNamesThem(t *testing.T) {
	c := qt.New(t)
	base, err := project.CanonicalPath(t.TempDir())
	c.Assert(err, qt.IsNil)
	in := func(name string) string { return filepath.Join(base, filepath.FromSlash(name)) }
	for _, name := range []string{"repo/.git", "repo/app/go.mod", "repo/sdk/go/go.mod", "repo/web/a.js", "plain/a.js"} {
		c.Assert(os.MkdirAll(filepath.Dir(in(name)), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(in(name), nil, 0o600), qt.IsNil)
	}
	router := &moduleRouter{newCheckoutRouter(in("repo/app"))}
	client, closeClient := resilientClientOf(t, router, Selection{CWD: in("repo/web")})
	defer closeClient()
	const noProject = "no registered Go project contains this path"
	app, sdk := "\n\t"+in("repo/app"), "\n\t"+in("repo/sdk/go")
	const start = "This session did not start in a Go module, but its checkout has some."
	const refused = "The directory in dir belongs to no Go module. Set dir to one of these modules of the checkout:"
	search := func(dir string) string {
		return answer(t, client, "go_search", map[string]any{"query": "x", "dir": dir})
	}
	// The service knows only one of the modules.
	c.Check(search(""), qt.Equals, start+" Set dir to one of them, or give the absolute path of a file:"+app)
	c.Check(search(in("repo")), qt.Equals, refused+app)
	c.Check(search(in("repo/sdk")), qt.Contains, noProject)
	c.Check(search(in("repo/sdk/go")), qt.Contains, noProject)

	router.mu.Lock()
	router.roots = append(router.roots, in("repo"))
	router.mu.Unlock()
	c.Check(search(""), qt.Equals, start+" Set dir to one of them, or give the absolute path of a file:"+app+sdk)
	c.Check(search(in("repo")), qt.Equals, refused+app+sdk)
	c.Check(search(in("repo/sdk")), qt.Equals, refused+sdk)
	c.Check(search(in("repo/web")), qt.Equals, refused+app+sdk)
	c.Check(search(in("repo/app")), qt.Equals, `app {"query":"x"}`)
	c.Check(search(in("plain")), qt.Contains, noProject)

	// A session with a profile cannot use a module whose build for it fails.
	router.mu.Lock()
	router.roots = []string{in("repo/app"), in("repo/sdk/go")}
	router.broken = in("repo/app")
	router.mu.Unlock()
	linux, closeLinux := resilientClientOf(t, router, Selection{CWD: in("repo/web"), Profile: "linux"})
	defer closeLinux()
	c.Check(answer(t, linux, "go_search", map[string]any{"query": "x", "dir": in("repo")}), qt.Equals, refused+sdk)
	c.Check(search(in("repo")), qt.Equals, refused+app+sdk)
	router.mu.Lock()
	router.roots = append(router.roots, in("repo"))
	router.mu.Unlock()
	c.Check(answer(t, linux, "go_search", map[string]any{"query": "x", "dir": in("repo")}), qt.Equals, refused+sdk)

	// The list of modules must not hide another reason.
	router.mu.Lock()
	router.refused = in("repo")
	router.mu.Unlock()
	c.Check(search(in("repo")), qt.Contains, "denied")
	c.Check(search(in("repo")), qt.Not(qt.Contains), refused)

	// The reason is another one inside a module.
	router.mu.Lock()
	router.roots = nil
	router.mu.Unlock()
	c.Check(search(in("repo/sdk/go")), qt.Contains, noProject)
	c.Check(search(""), qt.Contains, "goplsd_contexts lists the projects")
}

// moduleRouter refuses a registered directory outside of all modules, like the
// service.
type moduleRouter struct{ *checkoutRouter }

func (r *moduleRouter) Choices(ctx context.Context, path string) ([]Choice, error) {
	choices, err := r.checkoutRouter.Choices(ctx, path)
	if err == nil && workspace.ModuleOf(path) == "" {
		return nil, contract.NewError(contract.CodeUnavailableRoot, contract.Identity{}, nil)
	}
	return choices, err
}

func TestLongListOfModulesTellsItsRest(t *testing.T) {
	c := qt.New(t)
	base, err := project.CanonicalPath(t.TempDir())
	c.Assert(err, qt.IsNil)
	c.Assert(os.Mkdir(filepath.Join(base, ".git"), 0o700), qt.IsNil)
	var modules strings.Builder
	for i := range 12 {
		module := filepath.Join(base, fmt.Sprintf("m%02d", i))
		c.Assert(os.Mkdir(module, 0o700), qt.IsNil)
		c.Assert(os.WriteFile(filepath.Join(module, "go.mod"), nil, 0o600), qt.IsNil)
		if i < 10 {
			modules.WriteString("\n\t" + module)
		}
	}
	modules.WriteString("\n\t... and 2 more, not checked")
	client, closeClient := resilientClientOf(t, &moduleRouter{newCheckoutRouter(base)}, Selection{CWD: base})
	defer closeClient()
	for _, arguments := range []map[string]any{{"query": "x"}, {"query": "x", "dir": base}} {
		_, list, _ := strings.Cut(answer(t, client, "go_search", arguments), ":")
		c.Check(list, qt.Equals, modules.String())
	}
}

func TestContextsNameModulesBelowARoot(t *testing.T) {
	c := qt.New(t)
	base, err := project.CanonicalPath(t.TempDir())
	c.Assert(err, qt.IsNil)
	var want strings.Builder
	want.WriteString("\n" + base)
	for i := range 12 {
		module := filepath.Join(base, fmt.Sprintf("m%02d", i))
		c.Assert(os.Mkdir(module, 0o700), qt.IsNil)
		c.Assert(os.WriteFile(filepath.Join(module, "go.mod"), nil, 0o600), qt.IsNil)
		if i < 10 {
			want.WriteString("\n\t" + module)
		}
	}
	want.WriteString("\n\t... and 2 more")
	router := &listRouter{checkoutRouter: newCheckoutRouter(), projects: []Project{{Root: base}, {Root: filepath.Join(base, "m03")}}}
	client, closeClient := resilientClientOf(t, router, Selection{})
	defer closeClient()
	text := answer(t, client, "goplsd_contexts", nil)
	_, list, found := strings.Cut(text, "need a context ID.\n")
	c.Assert(found, qt.IsTrue)
	c.Check(list, qt.Equals, want.String()+"\n"+filepath.Join(base, "m03"))
}

// Two profiles of a project can put one directory into different roots.
func TestProfileSelectsTheRoot(t *testing.T) {
	t.Parallel()
	_, roots := checkouts(t, "main", "main/sub", "other", "other/sub")
	mainRoot, mainSub, other, otherSub := roots[0], roots[1], roots[2], roots[3]
	for _, test := range []struct {
		name, profile, dir string
		choices            []Choice
		load               string // of the other project
	}{
		{"same profile", "off", otherSub, []Choice{{Root: other, Profile: "default", Default: true}, {Root: otherSub, Profile: "off"}}, "suboff"},
		{"default profile", "", otherSub, []Choice{{Root: other, Profile: "a"}, {Root: otherSub, Profile: "b", Default: true}}, "subb"},
		{"no such profile", "x", otherSub, []Choice{{Root: other, Profile: "a"}, {Root: otherSub, Profile: "b", Default: true}}, "subb"},
		{"own root with another profile", "off", mainSub, []Choice{{Root: mainRoot, Profile: "default", Default: true}, {Root: mainSub, Profile: "off"}}, "suboff"},
		{"default profile of the session", "session", otherSub, []Choice{{Root: other, Profile: "default", Default: true}, {Root: otherSub, Profile: "session"}}, "subsession"},
		{"own root", "off", mainSub, []Choice{{Root: mainRoot, Profile: "off"}, {Root: mainSub, Profile: "default", Default: true}}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			router := newCheckoutRouter(mainSub, mainRoot, other)
			router.choices = test.choices
			selected := test.profile
			if selected == "session" {
				// The project of the session has this default.
				router.own, selected = []Choice{{Root: mainRoot, Profile: "other"}, {Root: mainRoot, Profile: "session", Default: true}}, ""
			}
			client, closeClient := resilientClientOf(t, router, Selection{Root: mainRoot, Profile: selected})
			defer closeClient()
			// The two projects load independently of each other.
			answer(t, client, "go_search", map[string]any{"query": "x"})
			answer(t, client, "go_search", map[string]any{"query": "x", "dir": test.dir})
			want := []string{"main" + selected}
			if test.load != "" {
				want = append(want, test.load)
			}
			c.Assert(router.loadsAfter(t, want[0]), qt.DeepEquals, want)
		})
	}
}

// An answer for another build would be wrong without a sign of it.
func TestFailingProfileIsNotReplaced(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	_, roots := checkouts(t, "main", "other")
	router := newCheckoutRouter(roots...)
	router.choices = []Choice{
		{Root: roots[1], Profile: "default", Default: true},
		{Root: roots[1], Profile: "linux", Failure: contract.NewError(contract.CodeInvalidConfiguration, contract.Identity{}, nil)},
	}
	client, closeClient := resilientClientOf(t, router, Selection{Root: roots[0], Profile: "linux"})
	defer closeClient()
	result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "go_search", Arguments: map[string]any{"query": "x", "dir": roots[1]}})
	c.Assert(err, qt.IsNil)
	c.Assert(result.IsError, qt.IsTrue)
	data, err := json.Marshal(result.Meta[contract.ErrorMetadataKey])
	c.Assert(err, qt.IsNil)
	c.Assert(string(data), qt.Contains, string(contract.CodeInvalidConfiguration))
	c.Assert(router.loadsAfter(t, "mainlinux"), qt.DeepEquals, []string{"mainlinux"})
	// The list shows only what works.
	text := answer(t, client, "goplsd_contexts", map[string]any{"path": roots[1]})
	c.Assert(text, qt.Not(qt.Contains), "linux")
}

func TestExpiredVisitSelectsTheProfileAgain(t *testing.T) {
	t.Parallel()
	_, roots := checkouts(t, "main", "other")
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		router := newCheckoutRouter(roots...)
		router.choices = []Choice{{Root: roots[1], Profile: "default", Default: true}}
		client, closeClient := resilientClientOf(t, router, Selection{Root: roots[0], Profile: "linux"})
		defer closeClient()
		ask := map[string]any{"query": "x", "dir": roots[1]}
		answer(t, client, "go_search", ask)
		router.mu.Lock()
		router.choices = append(router.choices, Choice{Root: roots[1], Profile: "linux"})
		router.mu.Unlock()
		answer(t, client, "go_search", ask)
		time.Sleep(visitIdle)
		synctest.Wait()
		answer(t, client, "go_search", ask)
		c.Assert(router.loadsAfter(t, "mainlinux"), qt.DeepEquals, []string{"mainlinux", "otherdefault", "otherlinux"})
	})
}

// The service retires a context when its registration changes. The answer then
// comes from the profile that belongs to the path now.
func TestChangedRegistrationSelectsTheProfileAgain(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	_, roots := checkouts(t, "main", "other")
	router := newCheckoutRouter(roots...)
	router.choices = []Choice{{Root: roots[1], Profile: "default", Default: true}}
	client, closeClient := resilientClientOf(t, router, Selection{Root: roots[0], Profile: "linux"})
	defer closeClient()
	ask := map[string]any{"query": "x", "dir": roots[1]}
	c.Assert(answer(t, client, "go_search", ask), qt.Contains, "other {")

	router.mu.Lock()
	router.choices = append(router.choices, Choice{Root: roots[1], Profile: "linux"})
	router.mu.Unlock()
	call, retired := router.onCall, false
	router.onCall = func(ctx context.Context, b *testBinding, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
		if !retired {
			retired = true
			return nil, contract.NewError(contract.CodeStaleGeneration, b.metadata().Identity, nil)
		}
		return call(ctx, b, params)
	}
	c.Assert(answer(t, client, "go_search", ask), qt.Contains, "other {")
	c.Assert(router.loadsAfter(t, "mainlinux"), qt.DeepEquals, []string{"mainlinux", "otherdefault", "otherlinux"})
}

// visiting returns a connection without a client, and the peer of its wire.
func visiting(t *testing.T, router Router, root string) (*connection, net.Conn) {
	t.Helper()
	left, right := net.Pipe()
	wire := NewTransport(left, nil)
	lifetime, cancel := context.WithCancel(t.Context())
	c := &connection{router: router, wire: wire, lifetime: lifetime, ready: make(chan struct{}), located: make(chan struct{}),
		selection: Selection{Root: root, Multi: true, Resilient: true}, initializationTimeout: time.Minute}
	close(c.ready)
	c.startResilient()
	t.Cleanup(func() {
		cancel()
		qt.New(t).Check(wire.Close(), qt.IsNil)
		qt.New(t).Check(right.Close(), qt.IsNil)
	})
	return c, right
}

func TestVisitLastsUntilTheAnswerIsWritten(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	_, roots := checkouts(t, "main", "other")
	conn, peer := visiting(t, newCheckoutRouter(roots...), roots[0])
	arguments, err := json.Marshal(map[string]string{"file": filepath.Join(roots[1], "x.go")})
	c.Assert(err, qt.IsNil)
	params := &mcp.CallToolParamsRaw{Name: "go_file_context", Arguments: arguments}
	frame := readRequest(t, conn.wire, peer, `{"jsonrpc":"2.0","id":"1","method":"tools/call","params":{"name":"go_file_context"}}`)
	extra, ok := frame.Extra.(*mcp.RequestExtra)
	c.Assert(ok, qt.IsTrue)
	calls := func() int {
		conn.mu.Lock()
		defer conn.mu.Unlock()
		return conn.visits[visitKey{roots[1], "default"}].calls
	}
	_, err = conn.tools(t.Context(), "tools/call", &mcp.ServerRequest[*mcp.CallToolParamsRaw]{Extra: extra, Params: params})
	c.Assert(err, qt.IsNil)
	c.Assert(calls(), qt.Equals, 1)

	id, err := jsonrpc.MakeID("1")
	c.Assert(err, qt.IsNil)
	written := make(chan error, 1)
	go func() {
		written <- conn.wire.Write(t.Context(), &jsonrpc.Response{ID: id, Result: json.RawMessage(`{}`)})
	}()
	_, err = peer.Read(make([]byte, 1<<10))
	c.Assert(err, qt.IsNil)
	c.Assert(<-written, qt.IsNil)
	c.Assert(calls(), qt.Equals, 0)
	c.Assert(conn.release(), qt.IsNil)
}

func TestTimerOfAnEarlierCallDoesNotEndAVisit(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	_, roots := checkouts(t, "main", "other")
	conn, _ := visiting(t, newCheckoutRouter(roots...), roots[0])
	target := visitKey{root: roots[1]}
	call := func() (*visit, *time.Timer) {
		_, leave, err := conn.enter(target)
		c.Assert(err, qt.IsNil)
		leave()
		conn.mu.Lock()
		defer conn.mu.Unlock()
		return conn.visits[target], conn.visits[target].idle
	}
	v, first := call()
	same, second := call()
	c.Assert(same, qt.Equals, v)
	conn.expire(target, v, &first)
	c.Assert(conn.visits[target], qt.Equals, v)
	conn.expire(target, v, &second)
	c.Assert(conn.visits, qt.HasLen, 0)
	c.Assert(conn.release(), qt.IsNil)
}

type unreleasable struct {
	Binding
	err error
}

func (b unreleasable) Release() error { return errors.Join(b.err, b.Binding.Release()) }

type unreleasableRouter struct {
	*checkoutRouter
	err error
}

func (r unreleasableRouter) AttachInitialization(ctx context.Context, selection Selection, clientID string) (Binding, error) {
	b, err := r.checkoutRouter.AttachInitialization(ctx, selection, clientID)
	if err != nil || filepath.Base(selection.Root) == "main" {
		return b, err
	}
	return unreleasable{b, r.err}, nil
}

// The connection reports such a failure when it ends. Until then its other
// projects answer.
func TestFailedReleaseOfAVisitStaysThere(t *testing.T) {
	t.Parallel()
	for _, code := range []contract.Code{contract.CodeTimeout, contract.CodeBackendFailure} {
		t.Run(string(code), func(t *testing.T) {
			c := qt.New(t)
			_, roots := checkouts(t, "main", "other")
			failure := contract.NewError(code, contract.Identity{}, nil)
			conn, _ := visiting(t, unreleasableRouter{newCheckoutRouter(roots...), failure}, roots[0])
			target := visitKey{root: roots[1]}
			other, leave, err := conn.enter(target)
			c.Assert(err, qt.IsNil)
			_, _, err = other.workspaceOrSource(t.Context(), &mcp.CallToolParamsRaw{Name: "go_search"}, 0)
			c.Assert(err, qt.IsNil)
			leave()
			conn.mu.Lock()
			conn.endLocked(target, conn.visits[target])
			conn.mu.Unlock()
			// The visit can still be ending when the connection does.
			c.Assert(conn.release(), qt.ErrorIs, failure)
			c.Assert(conn.err, qt.IsNil)
		})
	}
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
		if !slices.Contains(packageTools, tool) {
			c.Assert(answer(t, client, tool, map[string]any{"file": roots[1], "symbols": []string{"F"}}), qt.Contains, "is a directory")
		}
	}
	c.Assert(router.loads, qt.HasLen, 0)
	c.Assert(router.lookups, qt.HasLen, 0)
	c.Assert(answer(t, client, "go_search", map[string]any{"query": "x"}), qt.Contains, "set dir to a directory of a registered project")
	// Without symbols, a directory stands for its package.
	c.Assert(answer(t, client, "go_symbol_source", map[string]any{"file": roots[1]}), qt.Not(qt.Contains), "is a directory")
	c.Assert(router.lookups, qt.HasLen, 1)
}

func TestToolsTakeADir(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	for _, tool := range withDir(nativeTools(), "/main") {
		data, err := json.Marshal(tool.InputSchema)
		c.Assert(err, qt.IsNil)
		switch tool.Name {
		case "go_search", "go_package_api", "go_diagnostics", "go_call_hierarchy", "go_symbol_references", "go_symbol_source":
			c.Check(string(data), qt.Contains, "(default: /main)", qt.Commentf("%s", tool.Name))
			c.Check(strings.Contains(string(data), `"required"`), qt.Equals, tool.Name != "go_diagnostics" && tool.Name != "go_symbol_source", qt.Commentf("%s", tool.Name))
			c.Check(strings.Contains(tool.Description, "Without symbols, it lists"), qt.Equals, tool.Name == "go_symbol_source")
		default:
			c.Check(string(data), qt.Not(qt.Contains), "/main", qt.Commentf("%s", tool.Name))
		}
	}
	// The catalog itself is shared by all connections.
	data, err := json.Marshal(nativeTools())
	c.Assert(err, qt.IsNil)
	c.Assert(string(data), qt.Not(qt.Contains), "/main")
	c.Assert(string(data), qt.Not(qt.Contains), "Without symbols")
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
	other := filepath.Join(t.TempDir(), "other")
	router := &listRouter{checkoutRouter: newCheckoutRouter("/main", other)}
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
	text = answer(t, client, "goplsd_contexts", map[string]any{"path": filepath.Join(other, "x.go")})
	c.Assert(text, qt.Contains, "\n"+other+": default other, linux other-linux")
}

type listRouter struct {
	*checkoutRouter
	projects []Project
}

func (r *listRouter) Projects(context.Context) ([]Project, error) { return r.projects, nil }
