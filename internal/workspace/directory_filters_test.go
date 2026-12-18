package workspace

import (
	"encoding/json"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/project"
)

// gopls excludes node_modules while no client sets directoryFilters, and a
// set list replaces that default. Resolution writes the effective list, so
// the checkout inventory, which reads it from the settings, filters the same
// directories as gopls.
func TestDirectoryFiltersDefaultUntilConfigured(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name         string
		registration []string
		profile      json.RawMessage
		want         string
	}{
		{name: "nothing configured", want: `["-**/node_modules"]`},
		{name: "registration list", registration: []string{"-generated"}, want: `["-generated"]`},
		{name: "profile list", profile: json.RawMessage(`["-docs"]`), want: `["-docs"]`},
		{name: "both lists", registration: []string{"-generated"}, profile: json.RawMessage(`["+generated/keep"]`), want: `["-generated","+generated/keep"]`},
		// An empty profile list opts out of the default, as an empty
		// client setting does in gopls.
		{name: "empty profile list", profile: json.RawMessage(`[]`), want: `[]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			root := canonical(t, t.TempDir())
			singleModule(t, root, "example.com/filters")
			p := registration(t, root)
			p.Discovery = "none"
			p.DirectoryFilters = test.registration
			if test.profile != nil {
				p.Profiles["default"] = project.Profile{Settings: map[string]json.RawMessage{"directoryFilters": test.profile}}
			}
			resolved, err := testResolver(t).Resolve(t.Context(), p, "", "", "backend")
			c.Assert(err, qt.IsNil)
			c.Assert(string(resolved.Profile.Settings["directoryFilters"]), qt.Equals, test.want)
		})
	}
}

// A nested checkout boundary is appended to the effective list. Before the
// default was written explicitly, the boundary alone replaced it in gopls.
func TestDirectoryFiltersDefaultSurvivesCheckoutBoundaries(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := repository(t)
	child := filepath.Join(root, ".worktrees", "feature")
	gitCommand(t, root, "worktree", "add", "--detach", child, "HEAD")
	resolved, err := testResolver(t).Resolve(t.Context(), registration(t, root), root, "", "backend")
	c.Assert(err, qt.IsNil)
	c.Assert(resolved.ExcludedRoots, qt.DeepEquals, []string{child})
	c.Assert(string(resolved.Profile.Settings["directoryFilters"]), qt.Equals, `["-**/node_modules","-.worktrees/feature"]`)
}
