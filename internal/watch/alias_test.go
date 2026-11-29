package watch

import (
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

func TestIntermediateExclusionsSurviveAncestorAliases(t *testing.T) {
	for _, test := range []struct {
		name                             string
		configuration, physicalExclusion bool
	}{
		{"source with logical exclusion", false, false},
		{"source with physical exclusion", false, true},
		{"configuration with logical exclusion", true, false},
		{"configuration with physical exclusion", true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			base, err := filepath.EvalSymlinks(t.TempDir())
			c.Assert(err, qt.IsNil)
			physical := filepath.Join(base, "physical")
			alias := filepath.Join(base, "alias")
			c.Assert(os.Mkdir(physical, 0o700), qt.IsNil)
			symlink(t, physical, alias)
			root := filepath.Join(alias, "checkout")
			target := filepath.Join(root, "nested")
			c.Assert(os.MkdirAll(target, 0o700), qt.IsNil)
			write(t, filepath.Join(target, "source.go"), "package private\n")
			symlink(t, target, filepath.Join(root, "redirect"))
			options := testOptions(root)
			options.Filters = []string{"-redirect"}
			excluded := target
			if test.physicalExclusion {
				excluded, err = filepath.EvalSymlinks(target)
				c.Assert(err, qt.IsNil)
			}
			options.ExcludedRoots = []string{excluded}
			selected := filepath.Join(root, "redirect", "source.go")
			if test.configuration {
				options.Files = []string{selected}
			} else {
				symlink(t, selected, filepath.Join(root, "selected.go"))
			}
			snapshot, err := Scan(t.Context(), options)
			c.Assert(err, qt.IsNotNil, qt.Commentf("a successful snapshot would expose %d entries", len(snapshot.Entries)))
			assertCode(t, err, contract.CodePermissionDenied)
		})
	}
}

func TestPinnedMissingExclusionKeepsPhysicalAlias(t *testing.T) {
	c := qt.New(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	physical, alias := filepath.Join(base, "physical"), filepath.Join(base, "alias")
	c.Assert(os.Mkdir(physical, 0o700), qt.IsNil)
	symlink(t, physical, alias)
	root := filepath.Join(alias, "checkout")
	c.Assert(os.Mkdir(root, 0o700), qt.IsNil)
	excluded := filepath.Join(root, "future", "nested")
	options := testOptions(root)
	options.ExcludedRoots = []string{excluded}
	options, err = Pin(options)
	c.Assert(err, qt.IsNil)
	c.Assert(os.MkdirAll(excluded, 0o700), qt.IsNil)
	write(t, filepath.Join(excluded, "private.go"), "package private\n")
	symlink(t, filepath.Join(excluded, "private.go"), filepath.Join(root, "selected.go"))
	_, err = Scan(t.Context(), options)
	assertCode(t, err, contract.CodePermissionDenied)
}
