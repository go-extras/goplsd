//go:build darwin || linux

package workspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/testdir"
)

func sessionFixture(t testing.TB) (*Resolver, project.Project, string) {
	t.Helper()
	c := qt.New(t)
	testdir.UseHome(t, t.TempDir())
	root := repository(t)
	linked := filepath.Join(canonical(t, t.TempDir()), "linked")
	gitCommand(t, root, "worktree", "add", "--detach", linked, "HEAD")
	p := registration(t, root)
	p.Profiles["default"] = project.Profile{CGO: "0", GOWORK: "off"}
	goBin, err := exec.LookPath("go")
	c.Assert(err, qt.IsNil)
	t.Setenv("GO", goBin)
	t.Setenv("PATH", "/usr/bin:/bin")
	return testResolver(t), p, linked
}

func TestSessionRechecksInputsWithoutRepeatingCommands(t *testing.T) {
	c := qt.New(t)
	ctx := t.Context()
	r, p, linked := sessionFixture(t)
	primeSystemGit(t)
	sdk, program := testDirectSDK(t, r)
	p.Profiles["default"] = project.Profile{Go: program, CGO: "0", GOWORK: "off"}
	run := r.Run
	calls := 0
	r.Run = func(ctx context.Context, exe, dir string, env, args []string) ([]byte, error) {
		calls++
		return run(ctx, exe, dir, env, args)
	}
	session, err := r.ResolveSession(ctx, p, linked, "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(session.evidence, qt.IsNil)
	c.Assert(session.HasDirectGoSDK(), qt.IsFalse)
	c.Assert(calls > 0, qt.IsTrue)
	fresh, err := r.Resolve(ctx, p, linked, "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(session.ID, qt.Equals, fresh.ID)
	calls = 0
	for range 3 {
		c.Assert(r.Revalidate(ctx, p, session, "backend"), qt.IsNil)
	}
	c.Assert(calls, qt.Equals, 0)
	// A session cannot delegate declaration changes to an index manager.
	mod := filepath.Join(linked, "go.mod")
	rewriteEqualStat(t, mod, "example.com/shared", "example.com/edited")
	edited, err := r.ResolveSession(ctx, p, linked, "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(edited.Modules[0].Path, qt.Equals, "example.com/edited")
	writeFixture(t, mod, "module example.com/renamed\n\ngo 1.26.0\n")
	c.Assert(code(t, r.Revalidate(ctx, p, session, "backend")), qt.Equals, contract.CodeStaleGeneration)
	// The profile key must not hide a changed SDK or Git roster.
	fresh, err = r.ResolveSession(ctx, p, linked, "", "backend")
	c.Assert(err, qt.IsNil)
	gitCommand(t, linked, "worktree", "add", "--detach", filepath.Join(linked, "nested"), "HEAD")
	c.Assert(code(t, r.Revalidate(ctx, p, fresh, "backend")), qt.Equals, contract.CodeStaleGeneration)
	fresh, err = r.ResolveSession(ctx, p, linked, "", "backend")
	c.Assert(err, qt.IsNil)
	writeFixture(t, filepath.Join(sdk, "go.env"), "GOFLAGS=-mod=readonly\n")
	c.Assert(code(t, r.Revalidate(ctx, p, fresh, "backend")), qt.Equals, contract.CodeStaleGeneration)
	c.Assert(os.Remove(filepath.Join(sdk, "pkg", "tool")), qt.IsNil)
	r.Run = func(ctx context.Context, exe, dir string, env, args []string) ([]byte, error) {
		if exe == program {
			return nil, os.ErrInvalid
		}
		return run(ctx, exe, dir, env, args)
	}
	_, err = r.ResolveSession(ctx, p, linked, "", "backend")
	c.Assert(code(t, err), qt.Equals, contract.CodeInvalidConfiguration)
}

func TestRoutingRootsRetainsAllAncestors(t *testing.T) {
	c := qt.New(t)
	ctx := t.Context()
	r, p, linked := sessionFixture(t)
	primeSystemGit(t)
	roots, err := r.RoutingRoots(ctx, p, linked, "")
	c.Assert(err, qt.IsNil)
	c.Assert(roots, qt.DeepEquals, []string{linked})
	run := r.Run
	calls := 0
	r.Run = func(ctx context.Context, exe, dir string, env, args []string) ([]byte, error) {
		calls++
		return run(ctx, exe, dir, env, args)
	}
	again, err := r.RoutingRoots(ctx, p, linked, "")
	c.Assert(err, qt.IsNil)
	c.Assert(again, qt.DeepEquals, roots)
	c.Assert(calls, qt.Equals, 0)
	nested := filepath.Join(linked, "nested")
	gitCommand(t, linked, "worktree", "add", "--detach", nested, "HEAD")
	both, err := r.RoutingRoots(ctx, p, nested, "")
	c.Assert(err, qt.IsNil)
	c.Assert(both, qt.ContentEquals, []string{nested, linked})
	ancestors, err := r.RoutingRoots(ctx, p, linked, "")
	c.Assert(err, qt.IsNil)
	c.Assert(ancestors, qt.DeepEquals, roots)
	p.Discovery = "none"
	separate, err := r.RoutingRoots(ctx, p, nested, "")
	c.Assert(err, qt.IsNil)
	c.Assert(separate, qt.HasLen, 0)
	_, err = r.ResolveSession(ctx, p, linked, "", "backend")
	c.Assert(code(t, err), qt.Equals, contract.CodeUnavailableRoot)
}

func BenchmarkSessionAdmission(b *testing.B) {
	r, p, linked := sessionFixture(b)
	for _, name := range []string{"fresh", "session"} {
		b.Run(name, func(b *testing.B) {
			ctx := b.Context()
			resolver := NewResolver(r.goPath, r.environment)
			resolve := resolver.Resolve
			if name == "session" {
				resolve = resolver.ResolveSession
			}
			run := resolver.Run
			calls := 0
			resolver.Run = func(ctx context.Context, exe, dir string, env, args []string) ([]byte, error) {
				calls++
				return run(ctx, exe, dir, env, args)
			}
			for b.Loop() {
				for range 2 {
					var err error
					if name == "session" {
						_, err = resolver.RoutingRoots(ctx, p, linked, "")
					} else {
						_, err = resolver.DiscoverContaining(ctx, p, linked)
					}
					if err != nil {
						b.Fatal(err)
					}
				}
				session, err := resolve(ctx, p, linked, "", "backend")
				if err != nil {
					b.Fatal(err)
				}
				for range 3 {
					if err := resolver.Revalidate(ctx, p, session, "backend"); err != nil {
						b.Fatal(err)
					}
				}
			}
			b.ReportMetric(float64(calls)/float64(b.N), "commands/op")
		})
	}
}
