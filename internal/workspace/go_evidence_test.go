package workspace

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
)

// goSession resolves projects with a default profile, in which the Go command
// itself decides about cgo and go.work.
type goSession struct {
	resolver *Resolver
	compiler string // the default C compiler, which does not exist yet
	goCalls  int
}

func newGoSession(t *testing.T) *goSession {
	t.Helper()
	c := qt.New(t)
	s := &goSession{resolver: testResolver(t)}
	_, program := testDirectSDK(t, s.resolver)
	bin := t.TempDir()
	environment := environmentMap(s.resolver.environment)
	delete(environment, "CGO_ENABLED")
	delete(environment, "CC")
	environment["PATH"] = bin
	s.resolver = NewResolver(program, environmentList(environment))
	name, err := s.resolver.command(t.Context(), program, bin, environmentList(environment), []string{"env", "CC"})
	c.Assert(err, qt.IsNil)
	s.compiler = filepath.Join(bin, string(name[:len(name)-1]))
	if runtime.GOOS == "windows" {
		s.compiler += ".exe"
	}
	run := s.resolver.Run
	s.resolver.Run = func(ctx context.Context, executable, directory string, environment, arguments []string) ([]byte, error) {
		if len(arguments) != 0 && arguments[0] == "env" {
			s.goCalls++
		}
		return run(ctx, executable, directory, environment, arguments)
	}
	return s
}

// resolve reports whether the Go command answered again. The result is always
// the one of a resolution without earlier answers.
func (s *goSession) resolve(t *testing.T, p project.Project, root string) (resolved Context, asked bool) {
	t.Helper()
	c := qt.New(t)
	s.goCalls = 0
	resolved, err := s.resolver.ResolveSession(t.Context(), p, root, "", "backend")
	c.Assert(err, qt.IsNil)
	asked = s.goCalls != 0
	fresh, err := s.resolver.Resolve(t.Context(), p, root, "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(resolved.ID, qt.Equals, fresh.ID)
	c.Assert(resolved.Profile, qt.DeepEquals, fresh.Profile)
	c.Assert(resolved.WorkspaceFile, qt.Equals, fresh.WorkspaceFile)
	return resolved, asked
}

func plainProject(t *testing.T, root string) project.Project {
	t.Helper()
	p := registration(t, root)
	p.Discovery = "none"
	return p
}

// An agent asks many questions with short commands. Each one resolves the
// project, so the Go command must not run each time.
func TestSessionReusesAnswersOfGoForADefaultProfile(t *testing.T) {
	c := qt.New(t)
	s := newGoSession(t)
	root := canonical(t, t.TempDir())
	singleModule(t, root, "example.com/plain")
	p := plainProject(t, root)
	_, asked := s.resolve(t, p, root)
	c.Assert(asked, qt.IsTrue)
	first, asked := s.resolve(t, p, root)
	c.Assert(asked, qt.IsFalse)
	s.goCalls = 0
	c.Assert(s.resolver.Revalidate(t.Context(), p, first, "backend"), qt.IsNil)
	c.Assert(s.goCalls, qt.Equals, 0)

	// Another module with the same profile has another go.mod file.
	other := canonical(t, t.TempDir())
	singleModule(t, other, "example.com/other")
	second, asked := s.resolve(t, plainProject(t, other), other)
	c.Assert(asked, qt.IsFalse)
	c.Assert(second.Modules[0].Path, qt.Equals, "example.com/other")
}

func TestAnswersOfGoFollowTheCompiler(t *testing.T) {
	c := qt.New(t)
	s := newGoSession(t)
	root := canonical(t, t.TempDir())
	singleModule(t, root, "example.com/plain")
	p := plainProject(t, root)
	without, _ := s.resolve(t, p, root)
	c.Assert(without.Profile.CGO, qt.Equals, "0")

	addCompiler(t, s.compiler)
	c.Assert(code(t, s.resolver.Revalidate(t.Context(), p, without, "backend")), qt.Equals, contract.CodeStaleGeneration)
	with, _ := s.resolve(t, p, root)
	c.Assert(with.Profile.CGO, qt.Equals, "1")
	_, asked := s.resolve(t, p, root)
	c.Assert(asked, qt.IsFalse)

	c.Assert(os.Remove(s.compiler), qt.IsNil)
	again, asked := s.resolve(t, p, root)
	c.Assert(asked, qt.IsTrue)
	c.Assert(again.ID, qt.Equals, without.ID)
}

// Go rejects a compiler from a relative directory in PATH and then has none. The
// same directory can have a compiler in one project and none in another.
func TestAnswersOfGoFollowARelativeDirectory(t *testing.T) {
	c := qt.New(t)
	s := newGoSession(t)
	root, other := canonical(t, t.TempDir()), canonical(t, t.TempDir())
	singleModule(t, root, "example.com/plain")
	singleModule(t, other, "example.com/other")
	p, second := plainProject(t, root), plainProject(t, other)
	addCompiler(t, s.compiler)
	cgo := func(p project.Project, root, want string, again bool) {
		t.Helper()
		resolved, asked := s.resolve(t, p, root)
		c.Assert(resolved.Profile.CGO, qt.Equals, want)
		c.Assert(asked, qt.Equals, again)
	}
	environment := environmentMap(s.resolver.environment)
	environment["PATH"] = "tools" + string(filepath.ListSeparator) + environment["PATH"]
	s.resolver.environment = environmentList(environment)

	cgo(p, root, "1", true)
	cgo(second, other, "1", false)
	relative := filepath.Join(root, "tools", filepath.Base(s.compiler))
	c.Assert(os.Mkdir(filepath.Dir(relative), 0o700), qt.IsNil)
	addCompiler(t, relative)
	cgo(p, root, "0", true)
	cgo(p, root, "0", false)
	cgo(second, other, "1", true)
	c.Assert(os.Remove(relative), qt.IsNil)
	cgo(p, root, "1", false)
}

func TestAnswersOfGoFollowTheUseOfTheCompiler(t *testing.T) {
	c := qt.New(t)
	s := newGoSession(t)
	root := canonical(t, t.TempDir())
	singleModule(t, root, "example.com/plain")
	p := plainProject(t, root)
	s.resolve(t, p, root)
	if runtime.GOOS != "windows" {
		addCompiler(t, s.compiler)
		s.resolve(t, p, root)
		// #nosec G302 -- Only the owner, which is this test, must not run it.
		c.Assert(os.Chmod(s.compiler, 0o611), qt.IsNil)
		s.resolve(t, p, root) // It compares the result with a new answer of Go.
		return
	}
	script := strings.TrimSuffix(s.compiler, ".exe") + ".cmd"
	addCompiler(t, script)
	resolved, _ := s.resolve(t, p, root)
	c.Assert(resolved.Profile.CGO, qt.Equals, "1")
	addCompiler(t, filepath.Join(root, filepath.Base(s.compiler))) // Windows searches here first.
	resolved, _ = s.resolve(t, p, root)
	c.Assert(resolved.Profile.CGO, qt.Equals, "0")
}

// addCompiler writes a file that Go takes for a compiler. Nothing runs it.
func addCompiler(t *testing.T, path string) {
	t.Helper()
	writeFixture(t, path, "")
	// #nosec G302 -- It must be executable.
	qt.New(t).Assert(os.Chmod(path, 0o700), qt.IsNil)
}

func TestAnswersOfGoFollowTheWorkspaceFile(t *testing.T) {
	c := qt.New(t)
	s := newGoSession(t)
	parent := canonical(t, t.TempDir())
	root := filepath.Join(parent, "a")
	singleModule(t, root, "example.com/a")
	p := plainProject(t, root)
	alone, _ := s.resolve(t, p, root)
	c.Assert(alone.WorkspaceFile, qt.Equals, "")

	file := filepath.Join(parent, "go.work")
	writeFixture(t, file, "go 1.26.0\n\nuse ./a\n")
	c.Assert(code(t, s.resolver.Revalidate(t.Context(), p, alone, "backend")), qt.Equals, contract.CodeStaleGeneration)
	inside, _ := s.resolve(t, p, root)
	c.Assert(inside.WorkspaceFile, qt.Equals, file)
	_, asked := s.resolve(t, p, root)
	c.Assert(asked, qt.IsFalse)

	// The root of the workspace has no go.mod file.
	above := plainProject(t, parent)
	_, _ = s.resolve(t, above, parent)
	whole, asked := s.resolve(t, above, parent)
	c.Assert(asked, qt.IsFalse)
	c.Assert(whole.Modules, qt.HasLen, 1)

	c.Assert(os.Remove(file), qt.IsNil)
	again, _ := s.resolve(t, p, root)
	c.Assert(again.ID, qt.Equals, alone.ID)
	// Without the file, the Go command finds no module there.
	_, err := s.resolver.ResolveSession(t.Context(), above, parent, "", "backend")
	c.Assert(err, qt.IsNotNil)
}

func TestAnswersOfGoNeedTheirCache(t *testing.T) {
	c := qt.New(t)
	s := newGoSession(t)
	root := canonical(t, t.TempDir())
	singleModule(t, root, "example.com/plain")
	volume, mount := filepath.Join(t.TempDir(), "volume"), filepath.Join(t.TempDir(), "mount")
	c.Assert(os.Mkdir(volume, 0o700), qt.IsNil)
	c.Assert(os.Symlink(volume, mount), qt.IsNil)
	p := plainProject(t, root)
	p.Profiles = map[string]project.Profile{"default": {Env: map[string]string{"GOCACHE": filepath.Join(mount, "build")}}}
	_, _ = s.resolve(t, p, root)
	_, asked := s.resolve(t, p, root)
	c.Assert(asked, qt.IsFalse)
	c.Assert(os.Remove(volume), qt.IsNil)
	_, err := s.resolver.ResolveSession(t.Context(), p, root, "", "backend")
	c.Assert(code(t, err), qt.Equals, contract.CodeCacheUnavailable)
}

// If the Go command decides in a way that the search for its inputs does not
// explain, each resolution asks it again.
func TestUnexplainedAnswersOfGoAreNotReused(t *testing.T) {
	for _, test := range []struct{ name, setting, value string }{
		{"workspace", "GOWORK", ""},
		{"compiler", "CGO_ENABLED", "1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			s := newGoSession(t)
			parent := canonical(t, t.TempDir())
			root := filepath.Join(parent, "a")
			singleModule(t, root, "example.com/a")
			writeFixture(t, filepath.Join(parent, "go.work"), "go 1.26.0\n\nuse ./a\n")
			run := s.resolver.Run
			s.resolver.Run = func(ctx context.Context, executable, directory string, environment, arguments []string) ([]byte, error) {
				data, err := run(ctx, executable, directory, environment, arguments)
				var answer map[string]string
				if err != nil || json.Unmarshal(data, &answer) != nil || len(arguments) < 2 || arguments[0] != "env" {
					return data, err
				}
				if _, known := answer[test.setting]; known {
					answer[test.setting] = test.value
				}
				return json.Marshal(answer)
			}
			p := plainProject(t, root)
			_, _ = s.resolve(t, p, root)
			_, asked := s.resolve(t, p, root)
			c.Assert(asked, qt.IsTrue)
		})
	}
}
