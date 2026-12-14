package workspace

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/project"
)

// Resolution reads no C input, so a profile that fixes CGO_ENABLED keeps the
// evidence that lets a warm check skip the Go commands. An automatic setting
// follows the Go command's search for a C compiler and is resolved again.
// Profile directory filters are bound by the registration digest; other
// settings are not.
func TestExplicitCgoSettingKeepsResolutionEvidence(t *testing.T) {
	filters := map[string]json.RawMessage{"directoryFilters": json.RawMessage(`["-docs"]`)}
	for _, tc := range []struct {
		name, cgo string
		flags     []string
		settings  map[string]json.RawMessage
		evidence  bool
	}{
		{name: "off", cgo: "0", evidence: true},
		{name: "on", cgo: "1", evidence: true},
		{name: "on with profile filters", cgo: "1", settings: filters, evidence: true},
		{name: "on with other settings", cgo: "1", settings: map[string]json.RawMessage{"staticcheck": json.RawMessage(`true`)}, evidence: false},
		{name: "on with asan", cgo: "1", flags: []string{"-asan"}, evidence: false},
		{name: "automatic", cgo: "", evidence: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := qt.New(t)
			r := testResolver(t)
			_, program := testDirectSDK(t, r)
			root := repository(t)
			p := registration(t, root)
			p.Profiles["default"] = project.Profile{Go: program, CGO: tc.cgo, GOWORK: "off", BuildFlags: tc.flags, Settings: tc.settings,
				Env: map[string]string{"CC": "/nonexistent/goplsd-test/cc"}}
			goCalls := 0
			run := r.Run
			r.Run = func(ctx context.Context, executable, directory string, environment, arguments []string) ([]byte, error) {
				if executable == program {
					goCalls++
				}
				return run(ctx, executable, directory, environment, arguments)
			}
			// Hybrid and indexed bindings resolve this way and check the
			// resolution again before and after every native request.
			bound, err := r.ResolveIndexed(t.Context(), p, root, "", "backend")
			c.Assert(err, qt.IsNil)
			c.Assert(bound.evidence != nil, qt.Equals, tc.evidence)
			if tc.evidence {
				// A second binding takes the profile from the cache.
				goCalls = 0
				again, err := r.ResolveIndexed(t.Context(), p, root, "", "backend")
				c.Assert(err, qt.IsNil)
				c.Assert(again.ID, qt.Equals, bound.ID)
				c.Assert(goCalls, qt.Equals, 0)
			}
			for range 3 {
				goCalls = 0
				c.Assert(r.Revalidate(t.Context(), p, bound, "backend"), qt.IsNil)
				if tc.evidence {
					c.Assert(goCalls, qt.Equals, 0)
				} else {
					c.Assert(goCalls > 0, qt.IsTrue)
				}
			}
			if tc.settings != nil {
				// The evidence binds the settings: other ones stale the context.
				changed := p
				changed.Profiles = maps.Clone(p.Profiles)
				profile := changed.Profiles["default"]
				profile.Settings = map[string]json.RawMessage{"directoryFilters": json.RawMessage(`["-other"]`)}
				changed.Profiles["default"] = profile
				c.Assert(r.Revalidate(t.Context(), changed, bound, "backend"), qt.ErrorMatches, ".*stale.*")
			}
		})
	}
}

// The profile cache leaves out the root. A root without its own go.mod, such
// as a session opened on a package directory, must still find the module
// above it after another session cached the profile at the module root.
func TestCachedProfileLeavesAModuleSubdirectoryToGo(t *testing.T) {
	for _, cgo := range []string{"0", "1"} {
		t.Run("cgo "+cgo, func(t *testing.T) {
			c := qt.New(t)
			r := testResolver(t)
			_, program := testDirectSDK(t, r)
			root := repository(t)
			p := registration(t, root)
			p.Profiles["default"] = project.Profile{Go: program, CGO: cgo, GOWORK: "off"}
			module, err := r.ResolveIndexed(t.Context(), p, root, "", "backend")
			c.Assert(err, qt.IsNil)
			c.Assert(module.evidence, qt.IsNotNil)
			sub := filepath.Join(root, "sub")
			c.Assert(os.MkdirAll(sub, 0o700), qt.IsNil)
			c.Assert(os.WriteFile(filepath.Join(sub, "sub.go"), []byte("package sub\n"), 0o600), qt.IsNil)
			nested, err := r.ResolveIndexed(t.Context(), p, sub, "", "backend")
			c.Assert(err, qt.IsNil)
			c.Assert(nested.Modules, qt.HasLen, 1)
			c.Assert(nested.Modules[0].Directory, qt.Equals, module.Modules[0].Directory)
		})
	}
}
