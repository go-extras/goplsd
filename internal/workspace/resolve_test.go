package workspace

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
)

func singleModule(t *testing.T, root, name string) {
	t.Helper()
	writeFixture(t, filepath.Join(root, "go.mod"), "module "+name+"\n\ngo 1.26.0\n")
	writeFixture(t, filepath.Join(root, "main.go"), "package example\nconst Value = 1\n")
}

func TestResolutionPreservesSourceAndSeparatesConfigurationRevision(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := canonical(t, t.TempDir())
	singleModule(t, root, "example.com/plain")
	p := registration(t, root)
	p.Discovery = "none"
	r := testResolver(t)
	// #nosec G304 -- Read this test's owned module fixture to prove that resolution never rewrites it.
	before, err := os.ReadFile(filepath.Join(root, "go.mod"))
	c.Assert(err, qt.IsNil)
	resolved, err := r.Resolve(t.Context(), p, "", "", "qualified-backend-one")
	c.Assert(err, qt.IsNil)
	c.Assert(resolved.Modules, qt.HasLen, 1)
	c.Assert(resolved.Modules[0].Path, qt.Equals, "example.com/plain")
	c.Assert(resolved.SourceRoots, qt.DeepEquals, []string{root})
	c.Assert(resolved.WorkspaceFile, qt.Equals, "")
	c.Assert(resolved.WorkspaceMode, qt.Equals, "automatic")
	c.Assert(resolved.EditRoots, qt.DeepEquals, []string{root})
	c.Assert(resolved.Profile.Downloads, qt.Equals, "disabled")
	selected, err := os.Stat(r.goPath)
	c.Assert(err, qt.IsNil)
	physical, err := os.Stat(resolved.Profile.GoPath)
	c.Assert(err, qt.IsNil)
	c.Assert(os.SameFile(selected, physical), qt.IsTrue)
	c.Assert(resolved.Profile.GoPath, qt.Equals, canonical(t, resolved.Profile.GoPath))
	c.Assert(resolved.Profile.GoDigest, qt.Not(qt.Equals), "")
	writeFixture(t, filepath.Join(root, "main.go"), "package example\nconst Changed = 2\n")
	again, err := r.Resolve(t.Context(), p, "", "", "qualified-backend-one")
	c.Assert(err, qt.IsNil)
	c.Assert(again.ID, qt.Equals, resolved.ID)
	c.Assert(again.Revision, qt.Equals, resolved.Revision)
	writeFixture(t, filepath.Join(root, "go.mod"), string(before)+"\n// changed declaration\n")
	changed, err := r.Resolve(t.Context(), p, "", "", "qualified-backend-one")
	c.Assert(err, qt.IsNil)
	c.Assert(changed.ID == resolved.ID || changed.Revision == resolved.Revision, qt.IsFalse)
	// #nosec G304 -- Inspect the same owned module fixture after resolution.
	contents, err := os.ReadFile(filepath.Join(root, "go.mod"))
	c.Assert(err, qt.IsNil)
	c.Assert(string(contents), qt.Equals, string(before)+"\n// changed declaration\n")
	_, err = os.Stat(filepath.Join(root, "go.work"))
	c.Assert(os.IsNotExist(err), qt.IsTrue)
	// A nested module is inferred by Go rather than folded into its ancestor.
	nested := filepath.Join(root, "nested")
	singleModule(t, nested, "example.com/nested")
	inner, err := r.Resolve(t.Context(), p, nested, "", "qualified-backend-one")
	c.Assert(err, qt.IsNil)
	c.Assert(inner.Modules[0].Path, qt.Equals, "example.com/nested")
	c.Assert(inner.SourceRoots, qt.DeepEquals, []string{nested})
	c.Assert(inner.Checkout.ID, qt.Equals, resolved.Checkout.ID)
}

func TestIndexedSiblingResolutionReusesVerifiedSDKProfile(t *testing.T) {
	left, right := canonical(t, t.TempDir()), canonical(t, t.TempDir())
	singleModule(t, left, "example.com/sibling")
	singleModule(t, right, "example.com/sibling")
	profile := project.Profile{GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"}
	leftProject, rightProject := registration(t, left), registration(t, right)
	leftProject.Discovery, rightProject.Discovery = "none", "none"
	leftProject.Profiles["default"], rightProject.Profiles["default"] = profile, profile
	r := testResolver(t)
	original := r.Run
	commands := 0
	r.Run = func(ctx context.Context, executable, directory string, environment, arguments []string) ([]byte, error) {
		commands++
		return original(ctx, executable, directory, environment, arguments)
	}
	first, err := r.ResolveIndexed(t.Context(), leftProject, "", "", "backend")
	if err != nil {
		t.Fatal(err)
	}
	firstCommands := commands
	if firstCommands == 0 || first.evidence == nil {
		t.Fatalf("initial indexed resolution did not establish direct SDK evidence: commands=%d", firstCommands)
	}
	second, err := r.ResolveIndexed(t.Context(), rightProject, "", "", "backend")
	if err != nil {
		t.Fatal(err)
	}
	if commands != firstCommands {
		t.Fatalf("identical sibling resolution launched %d additional Go commands", commands-firstCommands)
	}
	if first.Profile.Fingerprint != second.Profile.Fingerprint || first.Profile.ShardKey != second.Profile.ShardKey {
		t.Fatalf("sibling profiles diverged: left=%+v right=%+v", first.Profile, second.Profile)
	}
	if first.Modules[0].Directory == second.Modules[0].Directory || second.Modules[0].Directory != right {
		t.Fatalf("cached profile replaced root-specific module selection: left=%+v right=%+v", first.Modules, second.Modules)
	}
}

func TestAncestorWorkspaceAndExternalReplacementsHaveExplicitAuthority(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	parent := canonical(t, t.TempDir())
	a, b, dependency := filepath.Join(parent, "a"), filepath.Join(parent, "b"), filepath.Join(parent, "dependency")
	singleModule(t, a, "example.com/a")
	singleModule(t, b, "example.com/b")
	singleModule(t, dependency, "example.com/dependency")
	// The workspace override makes this missing module-local replacement
	// irrelevant; its relative path must not be interpreted from go.work.
	writeFixture(t, filepath.Join(a, "go.mod"), "module example.com/a\n\ngo 1.26.0\nrequire example.com/dependency v1.0.0\nreplace example.com/dependency => ../missing\n")
	workFile := filepath.Join(parent, "go.work")
	workContent := "go 1.26.0\nuse (\n ./a\n ./b\n)\nreplace example.com/dependency => ./dependency\n"
	writeFixture(t, workFile, workContent)
	p := registration(t, a)
	p.Discovery = "none"
	r := testResolver(t)
	resolved, err := r.Resolve(t.Context(), p, "", "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(resolved.WorkspaceFile, qt.Equals, workFile)
	c.Assert(resolved.WorkspaceMode, qt.Equals, "automatic")
	c.Assert(resolved.SourceRoots, qt.DeepEquals, []string{a, b, dependency})
	c.Assert(resolved.ExternalRoots, qt.DeepEquals, []string{b, dependency})
	c.Assert(resolved.EditRoots, qt.DeepEquals, []string{a})
	c.Assert(resolved.ConfigurationFiles, qt.Contains, workFile)
	c.Assert(resolved.ConfigurationFiles, qt.Contains, workFile+".sum")
	c.Assert(resolved.ConfigurationFiles, qt.Contains, filepath.Join(a, "go.sum"))
	c.Assert(resolved.ConfigurationFiles, qt.Contains, filepath.Join(b, "go.sum"))
	c.Assert(resolved.ConfigurationFiles, qt.Contains, filepath.Join(dependency, "go.sum"))
	c.Assert(resolved.ConfigurationFiles, qt.Contains, filepath.Join(parent, "vendor"))
	p.PermittedEditRoots = []string{dependency}
	authorized, err := r.Resolve(t.Context(), p, "", "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(authorized.EditRoots, qt.DeepEquals, []string{a, dependency})
	c.Assert(authorized.ID, qt.Not(qt.Equals), resolved.ID)
	p.PermittedEditRoots = []string{parent}
	_, err = r.Resolve(t.Context(), p, "", "", "backend")
	c.Assert(code(t, err), qt.Equals, contract.CodePermissionDenied)
	// A repository inside the checkout needs the grant as well.
	inside := filepath.Join(a, "inside")
	c.Assert(os.Mkdir(inside, 0o700), qt.IsNil)
	p.PermittedEditRoots = []string{inside}
	authorized, err = r.Resolve(t.Context(), p, "", "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(authorized.EditRoots, qt.DeepEquals, []string{a, inside})
	p.PermittedEditRoots = nil
	// A selected explicit file preserves the same logical roots but reports
	// the user's selection mode separately from automatic discovery.
	p.Profiles["explicit"] = project.Profile{GOWORK: workFile}
	explicit, err := r.Resolve(t.Context(), p, "", "explicit", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(explicit.WorkspaceMode, qt.Equals, "explicit")
	c.Assert(explicit.SourceRoots, qt.DeepEquals, resolved.SourceRoots)
	// #nosec G304 -- The owned workspace fixture must retain its exact original declarations.
	contents, err := os.ReadFile(workFile)
	c.Assert(err, qt.IsNil)
	c.Assert(string(contents), qt.Equals, workContent)
}

func TestWorkspaceOffAndModuleLocalReplacementResolveFromModule(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	parent := canonical(t, t.TempDir())
	a, dependency := filepath.Join(parent, "a"), filepath.Join(parent, "dependency")
	singleModule(t, a, "example.com/a")
	singleModule(t, dependency, "example.com/dependency")
	writeFixture(t, filepath.Join(a, "go.mod"), "module example.com/a\n\ngo 1.26.0\nrequire example.com/dependency v1.0.0\nreplace example.com/dependency => ../dependency\n")
	writeFixture(t, filepath.Join(parent, "go.work"), "this workspace is malformed\n")
	p := registration(t, a)
	p.Discovery = "none"
	p.Profiles["off"] = project.Profile{GOWORK: "off"}
	r := testResolver(t)
	off, err := r.Resolve(t.Context(), p, "", "off", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(off.WorkspaceMode, qt.Equals, "off")
	c.Assert(off.WorkspaceFile, qt.Equals, "")
	c.Assert(off.Profile.GOWORK, qt.Equals, "off")
	c.Assert(off.SourceRoots, qt.DeepEquals, []string{a, dependency})
	_, err = r.Resolve(t.Context(), p, "", "default", "backend")
	c.Assert(code(t, err), qt.Equals, contract.CodeWorkspaceLoadFailed)
	p.Profiles["missing"] = project.Profile{GOWORK: filepath.Join(parent, "missing.work")}
	_, err = r.Resolve(t.Context(), p, "", "missing", "backend")
	c.Assert(code(t, err), qt.Equals, contract.CodeWorkspaceLoadFailed)
	other := filepath.Join(parent, "other")
	singleModule(t, other, "example.com/dependency")
	writeFixture(t, filepath.Join(a, "go.mod"), "module example.com/a\n\ngo 1.26.0\nrequire example.com/dependency v1.0.0\nreplace example.com/dependency => ../other\n")
	changed, err := r.Resolve(t.Context(), p, "", "off", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(changed.SourceRoots, qt.DeepEquals, []string{a, other})
	c.Assert(changed.ID, qt.Not(qt.Equals), off.ID)
}

func TestDuplicateModuleWorkspaceFailsAndRecovers(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := canonical(t, t.TempDir())
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	singleModule(t, a, "example.com/same")
	singleModule(t, b, "example.com/same")
	workFile := filepath.Join(root, "go.work")
	writeFixture(t, workFile, "go 1.26.0\nuse (\n ./a\n ./b\n)\n")
	p := registration(t, root)
	p.Discovery = "none"
	r := testResolver(t)
	_, err := r.Resolve(t.Context(), p, "", "", "backend")
	c.Assert(code(t, err), qt.Equals, contract.CodeWorkspaceLoadFailed)
	singleModule(t, b, "example.com/distinct")
	recovered, err := r.Resolve(t.Context(), p, "", "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(recovered.Modules, qt.HasLen, 2)
	writeFixture(t, workFile, "go 1.26.0\nuse (\n ./a\n ./a\n)\n")
	_, err = r.Resolve(t.Context(), p, "", "", "backend")
	c.Assert(code(t, err), qt.Equals, contract.CodeWorkspaceLoadFailed)
}

// The registration of a checkout also serves the repositories inside it. A
// session in one of them edits only that one.
func TestEditRootOfARepositoryInsideTheCheckout(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	checkout := canonical(t, t.TempDir())
	in := func(name string) string { return filepath.Join(checkout, filepath.FromSlash(name)) }
	for _, name := range []string{"lib", "app", "clone", "clone/tools"} {
		singleModule(t, in(name), "example.com/"+name)
	}
	writeFixture(t, in(".git/HEAD"), "")
	writeFixture(t, in("clone/.git/HEAD"), "")
	p := registration(t, checkout)
	p.Discovery = "none"
	r := testResolver(t)
	editRoots := func(root string) []string {
		t.Helper()
		resolved, err := r.Resolve(t.Context(), p, in(root), "", "backend")
		c.Assert(err, qt.IsNil)
		return resolved.EditRoots
	}
	c.Check(editRoots("app"), qt.DeepEquals, []string{checkout})
	c.Check(editRoots("clone"), qt.DeepEquals, []string{in("clone")})
	c.Check(editRoots("clone/tools"), qt.DeepEquals, []string{in("clone")})
	p.PermittedEditRoots = []string{in("lib")}
	c.Check(editRoots("clone"), qt.DeepEquals, []string{in("clone"), in("lib")})
	p.PermittedEditRoots = nil
	// The main modules are the subject of the project.
	writeFixture(t, in("clone/go.work"), "go 1.26.0\nuse (\n .\n ../lib\n)\n")
	c.Check(editRoots("clone"), qt.DeepEquals, []string{checkout})
}

func TestNestedWorktreeFiltersRemainRelativeAndIndependent(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := repository(t)
	child := filepath.Join(root, ".worktrees", "feature")
	gitCommand(t, root, "worktree", "add", "--detach", child, "HEAD")
	writeFixture(t, filepath.Join(child, "main.go"), "package shared\nfunc Child(value int) int { return value }\n")
	p := registration(t, root)
	p.DirectoryFilters = []string{"-.worktrees", "-generated"}
	p.Profiles["default"] = project.Profile{Settings: map[string]json.RawMessage{"directoryFilters": json.RawMessage(`["+generated/keep"]`)}}
	r := testResolver(t)
	// The child is requested first, with the same project-relative policy.
	inner, err := r.Resolve(t.Context(), p, child, "", "backend")
	c.Assert(err, qt.IsNil)
	outer, err := r.Resolve(t.Context(), p, root, "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(inner.Modules[0].Path, qt.Equals, outer.Modules[0].Path)
	c.Assert(inner.ID, qt.Not(qt.Equals), outer.ID)
	c.Assert(inner.Profile.ShardKey, qt.Equals, outer.Profile.ShardKey)
	c.Assert(outer.ExcludedRoots, qt.DeepEquals, []string{child})
	c.Assert(inner.ExcludedRoots, qt.HasLen, 0)
	c.Assert(inner.EditRoots, qt.DeepEquals, []string{child})
	var innerFilters, outerFilters []string
	c.Assert(json.Unmarshal(inner.Profile.Settings["directoryFilters"], &innerFilters), qt.IsNil)
	c.Assert(json.Unmarshal(outer.Profile.Settings["directoryFilters"], &outerFilters), qt.IsNil)
	c.Assert(innerFilters, qt.DeepEquals, []string{"-.worktrees", "-generated", "+generated/keep"})
	c.Assert(outerFilters, qt.DeepEquals, []string{"-.worktrees", "-generated", "+generated/keep", "-.worktrees/feature"})
	c.Assert(outer.SourceRoots, qt.DeepEquals, []string{root})
	c.Assert(inner.SourceRoots, qt.DeepEquals, []string{child})
	// A different module in the child would avoid duplicate-module rejection,
	// but explicitly including it conflicts with mandatory physical isolation.
	singleModule(t, child, "example.com/child")
	writeFixture(t, filepath.Join(root, "go.work"), "go 1.26.0\nuse (\n .\n ./.worktrees/feature\n)\n")
	_, err = r.Resolve(t.Context(), p, root, "", "backend")
	c.Assert(code(t, err), qt.Equals, contract.CodeInvalidConfiguration)
	c.Assert(os.Remove(filepath.Join(root, "go.work")), qt.IsNil)
	c.Assert(os.Remove(filepath.Join(child, "go.mod")), qt.IsNil)
	// With no module of its own, this checkout cannot fall through to the
	// parent's competing module merely because the physical paths are nested.
	_, err = r.Resolve(t.Context(), p, child, "", "backend")
	c.Assert(code(t, err), qt.Equals, contract.CodeUnavailableRoot)
}

func TestResolveChecksOnlySelectedGitMembership(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := repository(t)
	child := filepath.Join(root, "nested")
	gitCommand(t, root, "worktree", "add", "--detach", child, "HEAD")
	siblings := canonical(t, t.TempDir())
	for i := range 4 {
		gitCommand(t, root, "worktree", "add", "--detach", filepath.Join(siblings, strconv.Itoa(i)), "HEAD")
	}
	p, r := registration(t, root), testResolver(t)
	run := r.Run
	var gitCalls int
	r.Run = func(ctx context.Context, executable, directory string, environment, arguments []string) ([]byte, error) {
		if arguments[0] == "rev-parse" || arguments[0] == "worktree" {
			gitCalls++
		}
		return run(ctx, executable, directory, environment, arguments)
	}
	listed, err := r.Discover(t.Context(), p)
	c.Assert(err, qt.IsNil)
	c.Assert(listed, qt.HasLen, 6)
	c.Assert(gitCalls, qt.Equals, 2+len(listed))
	gitCalls = 0
	containing, err := r.DiscoverContaining(t.Context(), p, child)
	c.Assert(err, qt.IsNil)
	c.Check(containing, qt.ContentEquals, []Checkout{checkoutAt(t, listed, root), checkoutAt(t, listed, child)})
	c.Check(gitCalls, qt.Equals, 2+len(containing))
	for _, target := range []struct {
		root     string
		excluded []string
	}{
		{root: root, excluded: []string{child}},
		{root: child, excluded: []string{}},
		{root: filepath.Join(siblings, "0"), excluded: []string{}},
	} {
		gitCalls = 0
		resolved, err := r.Resolve(t.Context(), p, target.root, "", "backend")
		c.Assert(err, qt.IsNil)
		c.Check(resolved.Checkout, qt.DeepEquals, checkoutAt(t, listed, target.root))
		c.Check(resolved.ExcludedRoots, qt.ContentEquals, target.excluded)
		c.Check(gitCalls, qt.Equals, 3)
	}
	// An unavailable record still bounds the parent while Git lists it.
	c.Assert(os.Rename(child, filepath.Join(t.TempDir(), "moved")), qt.IsNil)
	outer, err := r.Resolve(t.Context(), p, root, "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(outer.ExcludedRoots, qt.DeepEquals, []string{child})
}

// Coding agents keep their worktrees in directories such as .claude/worktrees.
// Adding or removing one must not replace the context of the main checkout.
func TestWorktreesInHiddenDirectoriesKeepTheContext(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := repository(t)
	p, r := registration(t, root), testResolver(t)
	resolve := func(p project.Project) *Context {
		t.Helper()
		resolved, err := r.Resolve(t.Context(), p, root, "", "backend")
		c.Assert(err, qt.IsNil)
		return &resolved
	}
	before := resolve(p)
	hidden := filepath.Join(root, ".claude", "worktrees", "agent")
	gitCommand(t, root, "worktree", "add", "--detach", hidden, "HEAD")
	after := resolve(p)
	c.Assert(after.ID, qt.Equals, before.ID)
	c.Assert(after.ExcludedRoots, qt.HasLen, 0)
	c.Assert(string(after.Profile.Settings["directoryFilters"]), qt.Equals, `["-**/node_modules"]`)
	c.Assert(r.Revalidate(t.Context(), p, *before, "backend"), qt.IsNil)

	// An inclusion filter can bring the hidden directory back.
	including := p
	including.DirectoryFilters = []string{"+.claude"}
	c.Assert(resolve(including).ExcludedRoots, qt.DeepEquals, []string{hidden})

	visible := []string{filepath.Join(root, "two"), filepath.Join(root, "one")}
	for _, path := range visible {
		gitCommand(t, root, "worktree", "add", "--detach", path, "HEAD")
	}
	excluding := resolve(p)
	c.Assert(excluding.ID, qt.Not(qt.Equals), before.ID)
	c.Assert(excluding.ExcludedRoots, qt.DeepEquals, []string{visible[1], visible[0]})
	c.Assert(string(excluding.Profile.Settings["directoryFilters"]), qt.Equals, `["-**/node_modules","-one","-two"]`)
}

func TestPkgConfigEnvironmentSeparatesProfiles(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := canonical(t, t.TempDir())
	singleModule(t, root, "example.com/config")
	p := registration(t, root)
	p.Discovery = "none"
	r := testResolver(t)
	other := t.TempDir()
	env := map[string]string{
		"PKG_CONFIG": "profile-pkg-config", "PKG_CONFIG_PATH": other,
		"PKG_CONFIG_LIBDIR": filepath.Join(other, "lib"), "PKG_CONFIG_SYSROOT_DIR": other,
	}
	p.Profiles = map[string]project.Profile{"default": {}, "other": {Env: env}}
	_, err := project.Validate(p.Config)
	c.Assert(err, qt.IsNil)
	for key := range env {
		r.environment = append(r.environment, key+"=inherited")
	}
	r.environment = append(r.environment, "PKG_CONFIG_UNRELATED=hidden")
	base, err := r.Resolve(t.Context(), p, "", "default", "backend")
	c.Assert(err, qt.IsNil)
	override, err := r.Resolve(t.Context(), p, "", "other", "backend")
	c.Assert(err, qt.IsNil)
	for key, value := range env {
		c.Assert(environmentMap(base.Profile.Environment)[key], qt.Equals, "inherited", qt.Commentf("%s", key))
		c.Assert(environmentMap(override.Profile.Environment)[key], qt.Equals, value, qt.Commentf("%s", key))
		c.Assert(environmentMap(override.Profile.LaunchEnvironment)[key], qt.Equals, value, qt.Commentf("%s", key))
	}
	_, leaked := environmentMap(override.Profile.Environment)["PKG_CONFIG_UNRELATED"]
	c.Assert(leaked, qt.IsFalse)
	c.Assert(base.Profile.Fingerprint, qt.Not(qt.Equals), override.Profile.Fingerprint)
	c.Assert(base.Profile.ShardKey, qt.Not(qt.Equals), override.Profile.ShardKey)

	// A profile can replace a directory-relative command inherited by the service.
	r.environment = append(r.environment, "PKG_CONFIG=./pkg-config")
	_, err = r.Resolve(t.Context(), p, "", "default", "backend")
	c.Assert(code(t, err), qt.Equals, contract.CodeInvalidConfiguration)
	_, err = r.Resolve(t.Context(), p, "", "other", "backend")
	c.Assert(err, qt.IsNil)
}

func TestConcurrentProfilesUseExplicitEnvironmentAndStableCompatibility(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := canonical(t, t.TempDir())
	singleModule(t, root, "example.com/profiles")
	p := registration(t, root)
	p.Discovery = "none"
	p.Profiles = map[string]project.Profile{
		"default":   {GOOS: "linux", GOARCH: "amd64", CGO: "0", Tags: []string{"one", "two"}},
		"equal":     {GOOS: "linux", GOARCH: "amd64", CGO: "0", Tags: []string{"two", "one", "one"}},
		"alternate": {GOOS: "windows", GOARCH: "arm64", CGO: "0", Tags: []string{"alternate"}},
		"cache":     {GOOS: "linux", GOARCH: "amd64", CGO: "0", Env: map[string]string{"GOCACHE": canonical(t, t.TempDir())}},
		"tests":     {GOOS: "linux", GOARCH: "amd64", CGO: "0", IndexTests: true},
	}
	r := testResolver(t)
	r.environment = append(r.environment, "UNRELATED_SECRET=private-input", "GOTOOLCHAIN=auto")
	cwd, err := os.Getwd()
	c.Assert(err, qt.IsNil)
	environmentBefore := os.Environ()
	var mutex sync.Mutex
	var calls []map[string]string
	original := r.Run
	r.Run = func(ctx context.Context, executable, directory string, environment, arguments []string) ([]byte, error) {
		mutex.Lock()
		calls = append(calls, environmentMap(environment))
		mutex.Unlock()
		return original(ctx, executable, directory, environment, arguments)
	}
	names := []string{"default", "equal", "alternate", "cache", "tests"}
	contexts := make([]Context, len(names))
	errorsByProfile := make([]error, len(names))
	var group sync.WaitGroup
	for i, name := range names {
		group.Go(func() { contexts[i], errorsByProfile[i] = r.Resolve(t.Context(), p, "", name, "backend-one") })
	}
	group.Wait()
	for _, err := range errorsByProfile {
		c.Assert(err, qt.IsNil)
	}
	c.Assert(contexts[0].ID, qt.Not(qt.Equals), contexts[1].ID)
	c.Assert(contexts[0].Profile.Fingerprint, qt.Equals, contexts[1].Profile.Fingerprint)
	c.Assert(contexts[0].Profile.ShardKey, qt.Equals, contexts[2].Profile.ShardKey)
	c.Assert(contexts[0].Profile.Fingerprint, qt.Not(qt.Equals), contexts[2].Profile.Fingerprint)
	c.Assert(contexts[0].Profile.ShardKey, qt.Not(qt.Equals), contexts[3].Profile.ShardKey)
	c.Assert(environmentMap(contexts[3].Profile.Environment)["GOCACHE"], qt.Equals, p.Profiles["cache"].Env["GOCACHE"])
	c.Assert(contexts[0].Profile.Fingerprint, qt.Not(qt.Equals), contexts[4].Profile.Fingerprint)
	c.Assert(contexts[4].Profile.IndexTests, qt.IsTrue)
	c.Assert(contexts[4].Profile.Configured["indexTests"], qt.Equals, "true")
	c.Assert(contexts[2].Profile.GOOS, qt.Equals, "windows")
	c.Assert(contexts[2].Profile.GOARCH, qt.Equals, "arm64")
	c.Assert(contexts[2].Profile.BuildFlags, qt.DeepEquals, []string{"-tags=alternate", "-mod=readonly"})
	for _, environment := range calls {
		c.Assert(environment["GOTOOLCHAIN"], qt.Equals, "local")
		c.Assert(environment["GOENV"], qt.Equals, "off")
		c.Assert(environment["GOPROXY"], qt.Equals, "off")
		c.Assert(environment["GOSUMDB"], qt.Equals, "off")
		c.Assert(environment["GONOPROXY"], qt.Equals, "none")
		c.Assert(environment["GOVCS"], qt.Equals, "*:off")
		c.Assert(environment["UNRELATED_SECRET"], qt.Equals, "")
	}
	current, err := os.Getwd()
	c.Assert(err, qt.IsNil)
	c.Assert(current, qt.Equals, cwd)
	c.Assert(os.Environ(), qt.DeepEquals, environmentBefore)
	upgraded, err := r.Resolve(t.Context(), p, "", "default", "backend-two")
	c.Assert(err, qt.IsNil)
	c.Assert(upgraded.Profile.ShardKey, qt.Not(qt.Equals), contexts[0].Profile.ShardKey)
}

func TestExplicitToolchainAndInconsistentResolutionFailClosed(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := canonical(t, t.TempDir())
	singleModule(t, root, "example.com/checked")
	p := registration(t, root)
	p.Discovery = "none"
	p.Profiles["missing"] = project.Profile{Go: filepath.Join(t.TempDir(), "missing-go")}
	r := testResolver(t)
	_, err := r.Resolve(t.Context(), p, "", "missing", "backend")
	c.Assert(code(t, err), qt.Equals, contract.CodeInvalidConfiguration)
	_, err = r.Resolve(t.Context(), p, "", "unknown-profile", "backend")
	c.Assert(code(t, err), qt.Equals, contract.CodeInvalidConfiguration)
	p.Profiles["watcher"] = project.Profile{Settings: map[string]json.RawMessage{"fileWatcher": json.RawMessage(`"on"`)}}
	_, err = r.Resolve(t.Context(), p, "", "watcher", "backend")
	c.Assert(code(t, err), qt.Equals, contract.CodeInvalidConfiguration)
	delete(p.Profiles, "watcher")
	originalRead := r.ReadFile
	r.ReadFile = func(path string) ([]byte, error) {
		data, err := originalRead(path)
		if path == filepath.Join(root, "go.mod") {
			writeFixture(t, path, "module example.com/replaced\n\ngo 1.26.0\n")
		}
		return data, err
	}
	_, err = r.Resolve(t.Context(), p, "", "", "backend")
	c.Assert(code(t, err), qt.Equals, contract.CodeNotReady)
	r.ReadFile = originalRead
	writeFixture(t, filepath.Join(root, "go.mod"), "module example.com/future\n\ngo 1.99.0\n")
	_, err = r.Resolve(t.Context(), p, "", "", "backend")
	c.Assert(code(t, err), qt.Equals, contract.CodeToolchainUnavailable)
}

func TestUnavailableGoCacheSelectionHasItsOwnFailureCode(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := canonical(t, t.TempDir())
	singleModule(t, root, "example.com/cache-selection")
	blocked := filepath.Join(t.TempDir(), "not-a-directory")
	writeFixture(t, blocked, "file")
	mount := filepath.Join(t.TempDir(), "cache-volume")
	c.Assert(os.Symlink(filepath.Join(t.TempDir(), "disconnected"), mount), qt.IsNil)
	p := registration(t, root)
	p.Discovery = "none"
	for _, path := range []string{blocked, mount} {
		p.Profiles = map[string]project.Profile{
			"default": {Env: map[string]string{"GOCACHE": filepath.Join(path, "build")}},
		}
		_, err := testResolver(t).Resolve(t.Context(), p, "", "", "backend")
		c.Assert(code(t, err), qt.Equals, contract.CodeCacheUnavailable)
		c.Assert(err.Error(), qt.Not(qt.Contains), path)
	}
}

func TestCanonicalAliasesUseOneCheckoutAndExplicitGoPath(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := canonical(t, t.TempDir())
	singleModule(t, root, "example.com/alias")
	alias := filepath.Join(t.TempDir(), "alias")
	c.Assert(os.Symlink(root, alias), qt.IsNil)
	p := registration(t, root)
	p.Discovery = "none"
	r := testResolver(t)
	first, err := r.Resolve(t.Context(), p, root, "", "backend")
	c.Assert(err, qt.IsNil)
	second, err := r.Resolve(t.Context(), p, alias, "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(first.ID, qt.Equals, second.ID)
	// A bad executable at the front of PATH cannot replace the configured SDK.
	fakeBin := t.TempDir()
	fakeName := "go"
	if runtime.GOOS == "windows" {
		fakeName += ".exe"
	}
	writeFixture(t, filepath.Join(fakeBin, fakeName), "#!/bin/sh\nexit 71\n")
	// #nosec G302 -- This isolated fake tool must be executable to prove explicit Go lookup does not select PATH's first executable.
	c.Assert(os.Chmod(filepath.Join(fakeBin, fakeName), 0o700), qt.IsNil)
	environment := environmentMap(r.environment)
	environment["PATH"] = fakeBin + string(filepath.ListSeparator) + environment["PATH"]
	explicit := NewResolver(r.goPath, environmentList(environment))
	selected, err := explicit.Resolve(t.Context(), p, "", "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(strings.HasPrefix(environmentMap(selected.Profile.LaunchEnvironment)["PATH"], filepath.Dir(selected.Profile.GoPath)+string(filepath.ListSeparator)), qt.IsTrue)
	implicit := NewResolver("", environmentList(environment))
	_, err = implicit.Resolve(t.Context(), p, "", "", "backend")
	c.Assert(code(t, err), qt.Equals, contract.CodeInvalidConfiguration)
}

func TestOfflinePrivateModuleCannotTakeTheDirectVCSRoute(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := canonical(t, t.TempDir())
	singleModule(t, root, "example.com/offline")
	p := registration(t, root)
	p.Discovery = "none"
	p.Profiles["default"] = project.Profile{Env: map[string]string{"GOPRIVATE": "private.example/*", "GONOPROXY": "private.example/*"}}
	r := testResolver(t)
	resolved, err := r.Resolve(t.Context(), p, "", "", "backend")
	c.Assert(err, qt.IsNil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// #nosec G204 -- The verified SDK probes a deliberately uncached fake module using the production profile's offline environment.
	command := exec.CommandContext(ctx, resolved.Profile.GoPath, "list", "-m", "private.example/absent@v1.0.0")
	command.Dir, command.Env = root, resolved.Profile.Environment
	output, err := command.CombinedOutput()
	c.Assert(err, qt.IsNotNil)
	c.Assert(string(output), qt.Contains, "module lookup disabled by GOPROXY=off")
	c.Assert(ctx.Err(), qt.IsNil)
	_, err = os.Stat(filepath.Join(root, "go.sum"))
	c.Assert(os.IsNotExist(err), qt.IsTrue)
}

func TestOnlyANewerDeclaredGoVersionNamesTheToolchain(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, required, selected string
		want                     contract.Code
	}{
		{name: "older declaration", required: "1.26.0", selected: "go1.27.0"},
		{name: "same declaration", required: "1.27.0", selected: "go1.27.0"},
		{name: "newer declaration", required: "1.27.1", selected: "go1.27.0", want: contract.CodeToolchainUnavailable},
		{name: "invalid declaration", required: "1.x", selected: "go1.27.0", want: contract.CodeWorkspaceLoadFailed},
		{name: "invalid selection", required: "1.27.0", selected: "", want: contract.CodeWorkspaceLoadFailed},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			err := compatibleGo(test.required, test.selected)
			if test.want == "" {
				c.Assert(err, qt.IsNil)
				return
			}
			c.Assert(code(t, err), qt.Equals, test.want)
		})
	}
}
