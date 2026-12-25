package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/watch"
)

func TestCheckoutOnlyExcludesEvenIdleCgo(t *testing.T) {
	c := qt.New(t)
	c.Assert((&engineSession{}).CheckoutOnly(), qt.IsTrue)
	c.Assert((&engineSession{cgo: &cgoInputs{}}).CheckoutOnly(), qt.IsFalse)
}

func TestSavedKeeperDefersOnlyPushDiagnostics(t *testing.T) {
	c := qt.New(t)
	t.Setenv("GOWORK", "off")
	t.Setenv("GOTOOLCHAIN", "local")
	t.Setenv("CGO_ENABLED", "0")
	t.Setenv("GOFLAGS", "-mod=readonly")
	t.Setenv("GOPROXY", "off")
	t.Cleanup(func() { New(Options{Log: io.Discard}) })
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	root := writeWorktree(t, uniqueModule(with(with(sharedModule, "lint/lint.go", lintSource),
		"broken/broken.go", "package broken\nvar _ = MissingFromDisk\n")))
	factory, err := NewFactory(Options{Log: io.Discard, Sharing: true}, t.TempDir(), 1)
	c.Assert(err, qt.IsNil)
	if _, ok := any(factory.engine.core).(keeperServer); !ok {
		t.Skip("core lacks saved-file sessions")
	}
	spec := factorySpec(t, root)
	spec.WorkspaceDisabled = true
	spec.GoVersion = runtime.Version()
	spec.Configuration = map[string]any{"buildFlags": []any{"-mod=readonly"}}
	set, err := watch.New(watch.Options{Roots: []string{root}, MaxFiles: 1000, MaxBytes: 1 << 20, MaxRegistrations: 8})
	c.Assert(err, qt.IsNil)
	defer set.Close()
	query := func(subscriptions *watch.Set) string {
		t.Helper()
		before := ReadStats()
		opened, err := factory.Open(ctx, spec, 1, subscriptions)
		c.Assert(err, qt.IsNil, openFailure(err))
		defer func() { c.Check(opened.Close(context.Background()), qt.IsNil) }()
		c.Assert(opened.Barrier(ctx), qt.IsNil)
		if subscriptions != nil {
			c.Assert(ReadStats().SyntaxChecks, qt.Equals, before.SyntaxChecks)
		}
		client, err := opened.Connect(ctx)
		c.Assert(err, qt.IsNil)
		defer func() { c.Check(client.Close(), qt.IsNil) }()
		files := []string{filepath.Join(root, "lint", "lint.go"), filepath.Join(root, "broken", "broken.go")}
		result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "go_diagnostics", Arguments: map[string]any{"files": files}})
		c.Assert(err, qt.IsNil)
		c.Assert(result.IsError, qt.IsFalse)
		var text strings.Builder
		for _, content := range result.Content {
			if part, ok := content.(*mcp.TextContent); ok {
				text.WriteString(part.Text)
			}
		}
		return text.String()
	}
	deferred := query(set)
	c.Assert(deferred, qt.Contains, "MissingFromDisk")
	c.Assert(deferred, qt.Contains, "len(s)")
	c.Assert(deferred, qt.Equals, query(nil))
}

// openFailure shows the cause of a failed Open. A contract error's message
// names only its code, which leaves a test failure without a reason. Open
// can join the contract error with a cleanup error, so search the tree.
func openFailure(err error) qt.Comment {
	if failure, ok := errors.AsType[*contract.Error](err); ok {
		return qt.Commentf("cause: %v", failure.Unwrap())
	}
	return qt.Commentf("cause: %v", err)
}

func factorySpec(t *testing.T, root string) manager.Spec {
	t.Helper()
	goExecutable, err := resolveExecutable("go")
	qt.New(t).Assert(err, qt.IsNil)
	return manager.Spec{ContextID: "embedded", Root: root, ModuleRoots: []string{root}, Environment: os.Environ(), GoExecutable: goExecutable}
}

func searchText(t *testing.T, ctx context.Context, client manager.Client, query string) string {
	t.Helper()
	c := qt.New(t)
	result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "go_search", Arguments: map[string]any{"query": query}})
	c.Assert(err, qt.IsNil)
	c.Assert(result.IsError, qt.IsFalse)
	var text strings.Builder
	for _, content := range result.Content {
		if content, ok := content.(*mcp.TextContent); ok {
			text.WriteString(content.Text)
		}
	}
	return text.String()
}

// A manager session opened by the factory loads the workspace, serves the
// native MCP tools, follows file changes and moves to a new generation,
// all in this process.
func TestFactorySessionServesNativeMCPInProcess(t *testing.T) {
	c := qt.New(t)
	t.Setenv("GOTOOLCHAIN", "local")
	t.Setenv("GOWORK", "off")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	root := writeWorktree(t, uniqueModule(sharedModule))
	factory, err := NewFactory(Options{Log: io.Discard}, t.TempDir(), 7)
	c.Assert(err, qt.IsNil)

	opened, err := factory.Open(ctx, factorySpec(t, root), 1, nil)
	c.Assert(err, qt.IsNil, openFailure(err))
	defer func() { c.Check(opened.Close(context.Background()), qt.IsNil) }()
	c.Assert(opened.Identity(), qt.Equals, contract.Identity{ContextID: "embedded", Generation: 1, BackendEpoch: 7})
	c.Assert(opened.Barrier(ctx), qt.IsNil)

	client, err := opened.Connect(ctx)
	c.Assert(err, qt.IsNil)
	defer func() { c.Check(client.Close(), qt.IsNil) }()
	c.Assert(client.InitializeResult().ServerInfo.Name, qt.Equals, "gopls")
	tools, err := client.ListTools(ctx, nil)
	c.Assert(err, qt.IsNil)
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	c.Assert(names, qt.Contains, "go_search")
	c.Assert(searchText(t, ctx, client, "Answer"), qt.Contains, "api.go")

	// Status reports the work counters of the process.
	status, ok := factory.Status().(map[string]any)
	c.Assert(ok, qt.IsTrue)
	work, ok := status["work"].(Stats)
	c.Assert(ok, qt.IsTrue, qt.Commentf("%#v", status))
	c.Assert(work.Loads > 0 && work.Parses > 0 && work.SyntaxChecks > 0, qt.IsTrue, qt.Commentf("%+v", work))

	// A saved change reaches the session through NotifyChanges.
	path := filepath.Join(root, "api", "added.go")
	c.Assert(os.WriteFile(path, []byte("package api\n\nfunc AddedLater() {}\n"), 0o600), qt.IsNil)
	c.Assert(opened.NotifyChanges(ctx, []watch.Event{{URI: keeper.FileURI(path), Type: 1}}), qt.IsNil)
	reconciler, ok := opened.(manager.SnapshotReconciler)
	c.Assert(ok, qt.IsTrue)
	c.Assert(reconciler.ReconcileSnapshot(ctx, 2, watch.Snapshot{}, watch.Snapshot{}, nil, func(context.Context, watch.SnapshotInputProof) error { return nil }), qt.IsNil)
	c.Assert(opened.Identity().Generation, qt.Equals, uint64(2))
	c.Assert(searchText(t, ctx, client, "AddedLater"), qt.Contains, "added.go")
}

// buildGoWrapper builds a go command that records its arguments in log and
// runs the go command that the tests use.
func buildGoWrapper(t *testing.T, log string) string {
	t.Helper()
	c := qt.New(t)
	goCommand, err := resolveExecutable("go")
	c.Assert(err, qt.IsNil)
	source := t.TempDir()
	c.Assert(os.WriteFile(filepath.Join(source, "go.mod"), []byte("module wrapper\n\ngo 1.26\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(source, "main.go"), []byte(`package main

import (
	"errors"
	"os"
	"os/exec"
	"strings"
)

func main() {
	f, err := os.OpenFile(`+"`"+log+"`"+`, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		os.Exit(3)
	}
	_, _ = f.WriteString(strings.Join(os.Args[1:], " ") + "\n")
	_ = f.Close()
	if path := os.Getenv("GOPLSD_TEST_FIRST_PREFLIGHT"); path != "" && len(os.Args) > 3 && os.Args[3] == "-json=ImportPath,Dir,Error,DepsErrors,Incomplete,CgoFiles" {
		if reply, err := os.ReadFile(path); err == nil && os.Remove(path) == nil {
			_, _ = os.Stdout.Write(reply)
			return
		}
	}
	cmd := exec.Command(`+"`"+goCommand+"`"+`, os.Args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			os.Exit(exit.ExitCode())
		}
		os.Exit(1)
	}
}
`), 0o600), qt.IsNil)
	name := "go"
	if runtime.GOOS == "windows" {
		name = "go.exe"
	}
	wrapper := filepath.Join(t.TempDir(), name)
	build := exec.CommandContext(t.Context(), goCommand, "build", "-o", wrapper, ".") // #nosec G204 -- the test builds its own wrapper with the go command it runs.
	build.Dir = source
	build.Env = append(os.Environ(), "GOFLAGS=", "GOWORK=off")
	output, err := build.CombinedOutput()
	c.Assert(err, qt.IsNil, qt.Commentf("%s", output))
	return wrapper
}

// withPath returns environment with directory first on its PATH.
func withPath(environment []string, directory string) []string {
	result := make([]string, 0, len(environment)+1)
	path := ""
	for _, item := range environment {
		if key, value, ok := strings.Cut(item, "="); ok && strings.EqualFold(key, "PATH") {
			path = value
			continue
		}
		result = append(result, item)
	}
	return append(result, "PATH="+directory+string(os.PathListSeparator)+path)
}

// A session runs the go command of its profile, not the one on the
// broker's PATH: the core's package loads go through the profile's
// executable.
func TestFactoryRunsTheProfileGoCommand(t *testing.T) {
	c := qt.New(t)
	t.Setenv("GOTOOLCHAIN", "local")
	t.Setenv("GOWORK", "off")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	log := filepath.Join(t.TempDir(), "go.log")
	wrapper := buildGoWrapper(t, log)
	factory, err := NewFactory(Options{Log: io.Discard}, t.TempDir(), 1)
	c.Assert(err, qt.IsNil)
	root := writeWorktree(t, uniqueModule(sharedModule))
	spec := factorySpec(t, root)
	spec.GoExecutable = wrapper
	spec.Environment = withPath(spec.Environment, filepath.Dir(wrapper))

	opened, err := factory.Open(ctx, spec, 1, nil)
	c.Assert(err, qt.IsNil, openFailure(err))
	defer func() { c.Check(opened.Close(context.Background()), qt.IsNil) }()
	c.Assert(opened.Barrier(ctx), qt.IsNil)
	client, err := opened.Connect(ctx)
	c.Assert(err, qt.IsNil)
	defer func() { c.Check(client.Close(), qt.IsNil) }()
	c.Assert(searchText(t, ctx, client, "Answer"), qt.Contains, "api.go")

	// go/packages passes -compiled to go list; the barrier's check does not.
	data, err := os.ReadFile(log) // #nosec G304 -- the test reads the log its wrapper wrote.
	c.Assert(err, qt.IsNil)
	c.Assert(string(data), qt.Contains, "-compiled=")
}

func TestChecksumFlags(t *testing.T) {
	c := qt.New(t)
	flags, err := checksumFlags("", "private/overlay.json")
	c.Assert(err, qt.IsNil)
	c.Assert(flags, qt.Equals, "-overlay=private/overlay.json")
	flags, err = checksumFlags("-mod=readonly", "owner's private/overlay.json")
	c.Assert(err, qt.IsNil)
	c.Assert(flags, qt.Equals, `-mod=readonly "-overlay=owner's private/overlay.json"`)
	flags, err = checksumFlags("-mod=vendor", `private "data"/overlay.json`)
	c.Assert(err, qt.IsNil)
	c.Assert(flags, qt.Equals, `-mod=vendor '-overlay=private "data"/overlay.json'`)
	_, err = checksumFlags("", `owner's "data"/overlay.json`)
	c.Assert(err, qt.IsNotNil)
}

func TestCanProbeMainModule(t *testing.T) {
	c := qt.New(t)
	env := map[string]string{"GOENV": "off", "GOTOOLCHAIN": "local", "GOWORK": "off",
		"CGO_ENABLED": "0", "GOFLAGS": "-mod=readonly"}
	spec := manager.Spec{GoVersion: "go1.27.5", Configuration: map[string]any{"buildFlags": []string{"-mod=readonly"}}}
	c.Assert(canProbeMainModule(spec, env), qt.IsTrue)
	for key, value := range map[string]string{"GOWORK": "auto", "GOFLAGS": "-mod=vendor", "GOTOOLCHAIN": "auto",
		"GOENV": "", "CGO_ENABLED": "1", "GO111MODULE": "off", "GOEXPERIMENT": "simd"} {
		before := env[key]
		env[key] = value
		c.Check(canProbeMainModule(spec, env), qt.IsFalse, qt.Commentf("%s=%s", key, value))
		env[key] = before
	}
	spec.GoVersion = "go1.26.11"
	c.Check(canProbeMainModule(spec, env), qt.IsFalse)
	spec.GoVersion = "go1.27.4"
	spec.Configuration["buildFlags"] = []any{"-mod=readonly"}
	c.Check(canProbeMainModule(spec, env), qt.IsTrue)
	for _, flags := range []any{nil, []any{"-mod=vendor"}, []string{"-mod=readonly", "-tags=custom"}} {
		spec.Configuration["buildFlags"] = flags
		c.Check(canProbeMainModule(spec, env), qt.IsFalse)
	}
}

// The first preflight can finish before the engine sees a missing import.
// The actual package load must decide whether that early result is usable.
func TestSharedKeeperPreflight(t *testing.T) {
	c := qt.New(t)
	t.Setenv("GOTOOLCHAIN", "local")
	t.Setenv("GOWORK", "off")
	t.Setenv("GOENV", "off")
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOEXPERIMENT", "")
	t.Setenv("CGO_ENABLED", "0")
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOPACKAGESDRIVER", "off")
	factory, err := NewFactory(Options{Log: io.Discard, Sharing: true}, t.TempDir(), 1)
	c.Assert(err, qt.IsNil)
	checker, supported := any(factory.engine.core).(initialLoadChecker)
	log := filepath.Join(t.TempDir(), "go.log")
	wrapper := buildGoWrapper(t, log)
	for _, test := range []struct {
		name      string
		broken    bool
		readonly  bool
		malformed bool
		reply     string
	}{
		{name: "clean"},
		{name: "read-only module", readonly: true},
		{name: "work omits a malformed constraint", readonly: true, malformed: true},
		{name: "load loses dependency", broken: true, reply: `{"ImportPath":"example.com/shared/api"}`},
		{name: "early check fails", reply: `{"ImportPath":"example.com/shared/api","Incomplete":true}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			if test.readonly {
				if runtime.Version() != "go1.27.4" && runtime.Version() != "go1.27.5" {
					t.Skip("work probe requires a qualified Go 1.27 SDK")
				}
				t.Setenv("GOFLAGS", "-mod=readonly")
			}
			c.Assert(os.WriteFile(log, nil, 0o600), qt.IsNil)
			files := uniqueModule(sharedModule)
			if test.malformed {
				files["broken/bad.go"] = "//go:build invalid &&\n\npackage broken\n"
			}
			if test.broken {
				files["api/bad.go"] = "package api\nimport _ \"example.com/shared/missing\"\n"
			}
			root := writeWorktree(t, files)
			spec := factorySpec(t, root)
			if test.readonly {
				spec.GoVersion = runtime.Version()
				spec.Configuration = map[string]any{"buildFlags": []any{"-mod=readonly"}}
			}
			spec.GoExecutable = wrapper
			spec.WorkspaceDisabled = true
			spec.Environment = withPath(spec.Environment, filepath.Dir(wrapper))
			if supported && test.reply != "" {
				path := filepath.Join(t.TempDir(), "reply")
				c.Assert(os.WriteFile(path, []byte(test.reply), 0o600), qt.IsNil)
				spec.Environment = append(spec.Environment, "GOPLSD_TEST_FIRST_PREFLIGHT="+path)
			}
			set, err := watch.New(watch.Options{Roots: []string{root}, MaxFiles: 1000, MaxBytes: 1 << 20, MaxRegistrations: 8})
			c.Assert(err, qt.IsNil)
			defer set.Close()
			opened, err := factory.Open(ctx, spec, 1, set)
			c.Assert(err, qt.IsNil, openFailure(err))
			defer func() { c.Check(opened.Close(context.Background()), qt.IsNil) }()
			checks := func() int {
				data, err := os.ReadFile(log) // #nosec G304 -- the wrapper log belongs to this test.
				c.Assert(err, qt.IsNil)
				return strings.Count(string(data), "-json=ImportPath,Dir,Error,DepsErrors,Incomplete,CgoFiles")
			}
			want := 0
			if supported {
				want++
			}
			c.Assert(checks(), qt.Equals, want)
			if test.readonly && supported {
				data, err := os.ReadFile(log) // #nosec G304 -- this test owns the wrapper log.
				c.Assert(err, qt.IsNil)
				c.Assert(string(data), qt.Contains, "-json=ImportPath,Dir,Error,DepsErrors,Incomplete,CgoFiles -mod=readonly work\n")
			}
			err = opened.Barrier(ctx)
			partial, ok := opened.(manager.PartialSession)
			c.Assert(ok, qt.IsTrue)
			if test.malformed {
				c.Assert(err, qt.IsNil)
				c.Assert(partial.Incomplete(), qt.IsNotNil)
				c.Assert(partial.Incomplete().AffectedPackages, qt.DeepEquals, []string{"example.com/shared/broken"})
				c.Assert(checks(), qt.Equals, want+1)
				return
			}
			c.Assert(partial.Incomplete(), qt.IsNil)
			if test.broken {
				// Every package of this module needs the missing one.
				typed, ok := errors.AsType[*contract.Error](err)
				c.Assert(ok, qt.IsTrue, qt.Commentf("%v", err))
				c.Check(typed.Data().Code, qt.Equals, contract.CodeModuleInputsUnavailable)
			} else {
				c.Assert(err, qt.IsNil)
			}
			if !supported || test.reply != "" {
				want++
			}
			c.Assert(checks(), qt.Equals, want)
			if !test.broken {
				c.Assert(opened.Barrier(ctx), qt.IsNil)
				c.Assert(checks(), qt.Equals, want+1)
			}
			if supported && test.reply == "" {
				s, ok := opened.(*engineSession)
				c.Assert(ok, qt.IsTrue)
				c.Assert(checker.CleanInitialLoad(s.sessionID, root), qt.IsTrue)
				c.Assert(checker.CleanInitialLoad(s.sessionID, filepath.Dir(root)), qt.IsFalse)
				c.Assert(checker.CleanInitialLoad("missing", root), qt.IsFalse)
				path := filepath.Join(root, "api", "api.go")
				c.Assert(os.WriteFile(path, []byte(files["api/api.go"]+"\n// Changed on disk.\n"), 0o600), qt.IsNil)
				c.Assert(opened.NotifyChanges(ctx, []watch.Event{{URI: keeper.FileURI(path), Type: watch.Changed}}), qt.IsNil)
				// Synchronize with the notification before inspecting the live view.
				var state json.RawMessage
				c.Assert(s.keeper.Call(ctx, "gopls/sessions", nil, &state), qt.IsNil)
				c.Assert(checker.CleanInitialLoad(s.sessionID, root), qt.IsFalse)
			}
		})
	}
}

// A request can end while the session looks at a package with a problem again.
// The session stays usable, and the error tells why the request ended.
func TestRequestEndsDuringTheLookAtGaps(t *testing.T) {
	c := qt.New(t)
	t.Setenv("GOTOOLCHAIN", "local")
	t.Setenv("GOWORK", "off")
	t.Setenv("CGO_ENABLED", "0")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	root := writeWorktree(t, uniqueModule(with(sharedModule, "broken/bad.go", "//go:build invalid &&\n\npackage broken\n")))
	factory, err := NewFactory(Options{Log: io.Discard}, t.TempDir(), 1)
	c.Assert(err, qt.IsNil)
	opened, err := factory.Open(ctx, factorySpec(t, root), 1, nil)
	c.Assert(err, qt.IsNil, openFailure(err))
	defer func() { c.Check(opened.Close(context.Background()), qt.IsNil) }()
	c.Assert(opened.Barrier(ctx), qt.IsNil)
	session, ok := opened.(*engineSession)
	c.Assert(ok, qt.IsTrue)
	c.Assert(session.Incomplete(), qt.IsNotNil)

	options := watch.Options{Roots: []string{root}, MaxFiles: 1000, MaxBytes: 1 << 20, MaxRegistrations: 8}
	before, err := watch.Scan(ctx, options)
	c.Assert(err, qt.IsNil)
	path := filepath.Join(root, "broken", "bad.go")
	c.Assert(os.WriteFile(path, []byte("package broken\n"), 0o600), qt.IsNil)
	after, err := watch.Scan(ctx, options)
	c.Assert(err, qt.IsNil)
	c.Assert(session.NotifyChanges(ctx, watch.Diff(before, after)), qt.IsNil)

	for _, test := range []struct {
		cause error
		want  contract.Code
	}{
		{context.Canceled, contract.CodeCancelled},
		{context.DeadlineExceeded, contract.CodeTimeout},
	} {
		request, end := context.WithCancel(ctx)
		if errors.Is(test.cause, context.DeadlineExceeded) {
			request, end = context.WithTimeout(ctx, 5*time.Second)
		}
		err = session.ReconcileSnapshot(request, 2, before, after, nil, func(context.Context, watch.SnapshotInputProof) error {
			if errors.Is(test.cause, context.Canceled) {
				end()
			}
			<-request.Done()
			return nil
		})
		end()
		failure, ok := errors.AsType[*contract.Error](err)
		c.Assert(ok, qt.IsTrue, qt.Commentf("%v", err))
		c.Assert(failure.Data().Code, qt.Equals, test.want)
		c.Assert(session.Identity().Generation, qt.Equals, uint64(1))
	}
	valid := func(context.Context, watch.SnapshotInputProof) error { return nil }
	c.Assert(session.ReconcileSnapshot(ctx, 2, before, after, nil, valid), qt.IsNil)
	c.Assert(session.Incomplete(), qt.IsNil)
}

// A profile whose Go executable is not the go command that the session's
// PATH finds first is refused, since the session would use another SDK.
func TestFactoryRefusesAGoCommandTheSessionWouldNotRun(t *testing.T) {
	c := qt.New(t)
	factory, err := NewFactory(Options{Log: io.Discard}, t.TempDir(), 1)
	c.Assert(err, qt.IsNil)
	other := filepath.Join(t.TempDir(), "go")
	c.Assert(os.WriteFile(other, []byte("#!/bin/sh\n"), 0o700), qt.IsNil) // #nosec G306 -- the fake go command must be executable.
	spec := factorySpec(t, t.TempDir())
	spec.GoExecutable = other
	_, err = factory.Open(t.Context(), spec, 1, nil)
	failure, ok := errors.AsType[*contract.Error](err)
	c.Assert(ok, qt.IsTrue, qt.Commentf("%v", err))
	c.Assert(failure.Data().Code, qt.Equals, contract.CodeInvalidConfiguration)
}

// MCP tools and LSP requests of one session reuse the type-checked packages
// and analysis of the first diagnostics pass: once it has settled, a mix of
// operations on unchanged code type-checks nothing from syntax and runs no
// analyzers.
func TestMixedOperationsReuseOneAnalysis(t *testing.T) {
	c := qt.New(t)
	t.Setenv("GOTOOLCHAIN", "local")
	t.Setenv("GOWORK", "off")
	t.Cleanup(func() { New(Options{Log: io.Discard}) }) // restore the process default
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	root := writeWorktree(t, uniqueModule(with(sharedModule, "lint/lint.go", lintSource)))
	factory, err := NewFactory(Options{Log: io.Discard, Sharing: true}, t.TempDir(), 1)
	c.Assert(err, qt.IsNil)
	opened, err := factory.Open(ctx, factorySpec(t, root), 1, nil)
	c.Assert(err, qt.IsNil, openFailure(err))
	defer func() { c.Check(opened.Close(context.Background()), qt.IsNil) }()
	c.Assert(opened.Barrier(ctx), qt.IsNil)
	client, err := opened.Connect(ctx)
	c.Assert(err, qt.IsNil)
	defer func() { c.Check(client.Close(), qt.IsNil) }()
	session, ok := opened.(*engineSession)
	c.Assert(ok, qt.IsTrue)

	file := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	tool := func(name string, arguments map[string]any) string {
		t.Helper()
		result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: arguments})
		c.Assert(err, qt.IsNil)
		var text strings.Builder
		for _, content := range result.Content {
			if content, ok := content.(*mcp.TextContent); ok {
				text.WriteString(content.Text)
			}
		}
		c.Assert(result.IsError, qt.IsFalse, qt.Commentf("%s: %s", name, text.String()))
		return text.String()
	}
	lsp := func(method string, params map[string]any) string {
		t.Helper()
		var result json.RawMessage
		c.Assert(session.keeper.Call(ctx, method, params, &result), qt.IsNil, qt.Commentf("%s", method))
		return string(result)
	}
	files := []string{file("api/api.go"), file("model/model.go"), file("use/use.go"), file("lint/lint.go")}
	c.Assert(tool("go_diagnostics", map[string]any{"files": files}), qt.Contains, "len(s)")
	settled := settle(t)

	use := sharedModule["use/use.go"]
	position := at(use, "api.Answer()", len("api."))
	useDocument := map[string]any{"uri": keeper.FileURI(file("use/use.go"))}
	c.Assert(tool("go_search", map[string]any{"query": "Answer"}), qt.Contains, "api.go")
	c.Assert(tool("go_file_context", map[string]any{"file": file("use/use.go")}), qt.Contains, "Answer")
	c.Assert(tool("go_package_api", map[string]any{"packagePaths": []string{"example.com/shared/api"}}), qt.Contains, "Answer")
	c.Assert(tool("go_symbol_references", map[string]any{"file": file("api/api.go"), "symbol": "Answer"}), qt.Contains, "use.go")
	c.Assert(tool("go_rename_symbol", map[string]any{"file": file("api/api.go"), "symbol": "Answer", "new_name": "Result"}), qt.Contains, "Result")
	c.Assert(tool("go_workspace", map[string]any{}), qt.Contains, "example.com/shared")
	c.Assert(tool("go_diagnostics", map[string]any{"files": files}), qt.Contains, "len(s)")
	c.Assert(lsp("textDocument/definition", map[string]any{"textDocument": useDocument, "position": position}), qt.Contains, "api.go")
	c.Assert(lsp("textDocument/references", map[string]any{"textDocument": useDocument, "position": position,
		"context": map[string]bool{"includeDeclaration": true}}), qt.Contains, "use.go")
	c.Assert(lsp("textDocument/hover", map[string]any{"textDocument": useDocument, "position": position}), qt.Contains, "Answer")
	c.Assert(lsp("textDocument/documentSymbol", map[string]any{"textDocument": useDocument}), qt.Contains, "Twice")
	after := settle(t)

	t.Logf("after the first diagnostics: %+v; mixed operations: %d syntax checks, %d import checks, %d binds, %d analysis runs, %d analysis hits",
		settled, after.SyntaxChecks-settled.SyntaxChecks, after.ImportChecks-settled.ImportChecks, after.SharedBinds-settled.SharedBinds,
		after.AnalysisRuns-settled.AnalysisRuns, after.AnalysisHits-settled.AnalysisHits)
	c.Assert(after.SyntaxChecks, qt.Equals, settled.SyntaxChecks)
	c.Assert(after.ImportChecks, qt.Equals, settled.ImportChecks)
	c.Assert(after.AnalysisRuns, qt.Equals, settled.AnalysisRuns)
}
