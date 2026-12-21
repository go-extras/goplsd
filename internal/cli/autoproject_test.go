package cli

import (
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/project"
)

func TestLaunchRoot(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, cwd string
		markers   []string
		want      string
	}{
		{name: "module from package", cwd: "one/pkg", markers: []string{"one/go.mod"}, want: "one"},
		{name: "nearest module", cwd: "one/sub", markers: []string{"one/go.mod", "one/sub/go.mod"}, want: "one/sub"},
		{name: "workspace owns nested module", cwd: "one/pkg/internal", markers: []string{"one/.git", "one/go.work", "one/pkg/go.mod"}, want: "one"},
		{name: "workspace excludes nested module", cwd: "one/other/internal", markers: []string{"one/.git", "one/go.work", "one/pkg/go.mod", "one/other/go.mod"}},
		{name: "linked checkout", cwd: "one/w1/dir", markers: []string{"one/go.work", "one/w1/.git", "one/w1/go.mod"}, want: "one/w1"},
		{name: "no parent checkout leak", cwd: "one/w1/dir", markers: []string{"one/go.mod", "one/w1/.git"}},
		{name: "single child module", cwd: "one", markers: []string{"one/.git", "one/backend/go.mod", "one/node_modules/go.mod", "one/vendor/go.mod"}, want: "one/backend"},
		{name: "never pick a sibling", cwd: "one/web", markers: []string{"one/.git", "one/backend/go.mod"}},
		{name: "ambiguous children", cwd: "one", markers: []string{"one/.git", "one/a/go.mod", "one/b/go.mod"}},
		{name: "nested checkout is separate", cwd: "one", markers: []string{"one/.git", "one/sub/.git", "one/sub/go.mod"}},
		{name: "no recursive discovery", cwd: "one", markers: []string{"one/.git", "one/sub/app/go.mod"}},
		{name: "no home scan", cwd: ".", markers: []string{"go.mod", "one/go.mod"}},
		{name: "stop before home", cwd: "one", markers: []string{"go.work"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			home, err := filepath.EvalSymlinks(t.TempDir())
			c.Assert(err, qt.IsNil)
			cwd := filepath.Join(home, tc.cwd)
			c.Assert(os.MkdirAll(cwd, 0o700), qt.IsNil)
			for _, name := range tc.markers {
				target := filepath.Join(home, name)
				c.Assert(os.MkdirAll(filepath.Dir(target), 0o700), qt.IsNil)
				var data []byte
				if filepath.Base(target) == "go.work" {
					data = []byte("go 1.26.11\nuse ./pkg\n")
				}
				c.Assert(os.WriteFile(target, data, 0o600), qt.IsNil)
			}
			got, err := launchRoot(t.Context(), cwd, home)
			c.Assert(err, qt.IsNil)
			want := tc.want
			if want != "" {
				want = filepath.Join(home, want)
			}
			c.Assert(got, qt.Equals, want)
		})
	}
}

func TestAutoProjectOptIn(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	opt, err := parse("mcp", []string{"--auto-project", "--multi", "--prepare-public"})
	c.Assert(err, qt.IsNil)
	c.Assert(opt.autoProject && opt.multi && opt.preparePublic, qt.IsTrue)
	_, err = parse("lsp", []string{"--auto-project"})
	c.Assert(err, qt.IsNotNil)
	_, err = parse("mcp", []string{"--prepare-public"})
	c.Assert(err, qt.IsNotNil)
	for _, flag := range []string{"--root", "--context", "--editor-session", "--profile"} {
		_, err = parse("mcp", []string{"--auto-project", flag, "explicit"})
		c.Check(err, qt.IsNotNil, qt.Commentf("%s", flag))
	}
	target := launchTarget{profile: project.Profile{Env: map[string]string{"GOPRIVATE": "<redacted>"}}}
	c.Check(target.allowPreparation(), qt.IsFalse)
	target.profile = project.Profile{GOWORK: "off"}
	c.Check(target.allowPreparation(), qt.IsFalse)
	target.profile = project.Profile{}
	c.Check(target.allowPreparation(), qt.IsTrue)
}
