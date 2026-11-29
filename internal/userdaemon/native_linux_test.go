package userdaemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"
)

func TestSystemdUnitFragmentOwnership(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	dir := t.TempDir()
	owned := filepath.Join(dir, "private definition ž.service")
	other := filepath.Join(dir, "unmanaged.service")
	link := filepath.Join(dir, "systemd-link.service")
	c.Assert(os.WriteFile(owned, []byte("owned"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(other, []byte("unmanaged"), 0o600), qt.IsNil)
	c.Assert(os.Symlink(owned, link), qt.IsNil)
	c.Assert(sameUnitDefinition(link, owned), qt.IsTrue)
	c.Assert(os.Remove(link), qt.IsNil)
	c.Assert(os.Symlink(other, link), qt.IsNil)
	c.Assert(sameUnitDefinition(link, owned), qt.IsFalse)
}

func TestSystemdLinkedUnitOwnership(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		target string
		owned  bool
	}{
		{name: "absolute link", target: "owned", owned: true},
		{name: "relative link", target: "relative", owned: true},
		{name: "foreign definition", target: "foreign"},
		{name: "dangling link", target: "missing"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			fixture := newFixtureManager(t)
			m := fixture.manager
			_, err := m.Install(t.Context())
			c.Assert(err, qt.IsNil)
			state, err := m.load()
			c.Assert(err, qt.IsNil)
			linkedDir := filepath.Join(filepath.Dir(m.options.InstallDir), "systemd", "user")
			c.Assert(prepareParent(linkedDir), qt.IsNil)
			fragment := filepath.Join(linkedDir, state.Label+".service")
			target := definitionPath(state)
			switch test.target {
			case "relative":
				target, err = filepath.Rel(linkedDir, target)
				c.Assert(err, qt.IsNil)
			case "foreign":
				target = filepath.Join(filepath.Dir(m.options.InstallDir), "foreign.service")
				// Even identical contents do not establish that a different unit
				// file belongs to this installation.
				c.Assert(atomicPrivate(target, m.render(state)), qt.IsNil)
			case "missing":
				target = filepath.Join(linkedDir, "missing.service")
			}
			c.Assert(os.Symlink(target, fragment), qt.IsNil)
			m.runner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
				data, err := fixture.run(ctx, name, args...)
				if name == "systemctl" && len(args) > 1 && args[1] == "show" && err == nil {
					data = []byte(strings.Replace(string(data), "FragmentPath="+definitionPath(state), "FragmentPath="+fragment, 1))
				}
				return data, err
			}
			status, err := m.Start(t.Context())
			if !test.owned {
				c.Assert(err, qt.ErrorMatches, "user manager has a conflicting unit definition")
				c.Assert(fixture.starts, qt.Equals, 0)
				c.Assert(status.ManagerError, qt.Equals, err.Error())
				fixture.running = true
				_, err = m.Stop(t.Context())
				c.Assert(err, qt.ErrorMatches, "user manager has a conflicting unit definition")
				c.Assert(fixture.running, qt.IsTrue)
				return
			}
			c.Assert(err, qt.IsNil)
			c.Assert(status.Loaded, qt.IsTrue)
			c.Assert(status.Ready, qt.IsTrue)
			c.Assert(status.ManagerError, qt.Equals, "")
			status, err = m.Stop(t.Context())
			c.Assert(err, qt.IsNil)
			c.Assert(status.Loaded, qt.IsFalse)
			c.Assert(status.Ready, qt.IsFalse)
		})
	}
}
