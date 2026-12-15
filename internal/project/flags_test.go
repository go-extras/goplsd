package project

import (
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

func TestPkgConfigLauncherSelection(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	validate := func(value string) error {
		return ValidateProfile(Profile{Env: map[string]string{"PKG_CONFIG": value}})
	}
	c.Assert(validate(""), qt.IsNil)
	c.Assert(validate("target-pkg-config"), qt.IsNil)
	c.Assert(validate(`"`+filepath.Join(t.TempDir(), "tools dir", "pkg-config")+`"`), qt.IsNil)
	for _, invalid := range []string{" ", "''", `"bad`, "./pkg-config", "../tools/pkg-config", "pkg-config --static"} {
		c.Assert(failureCode(t, validate(invalid)), qt.Equals, contract.CodeInvalidConfiguration, qt.Commentf("%q", invalid))
	}
}

func TestBuildFlagsCannotEnableWritesOrAlternateSourceViews(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		flags []string
		env   string
	}{
		{name: "write-enabled modules", flags: []string{"-mod=mod"}},
		{name: "separate flag value", flags: []string{"-mod", "mod"}},
		{name: "double hyphen", flags: []string{"--mod=mod"}},
		{name: "environment", env: "-mod=mod"},
		{name: "quoted environment", env: `'-mod=mod'`},
		{name: "overlay", flags: []string{"-overlay=elsewhere.json"}},
		{name: "alternate declaration", flags: []string{"-modfile=elsewhere.mod"}},
		{name: "external compiler", flags: []string{"-toolexec=arbitrary-command"}},
		{name: "replacement cwd", flags: []string{"-C=elsewhere"}},
		{name: "output file", flags: []string{"-o=source.go"}},
		{name: "action graph output", flags: []string{"-debug-actiongraph=go.mod"}},
		{name: "runtime trace output", flags: []string{"-debug-runtime-trace", "go.sum"}},
		{name: "trace output in environment", env: "-debug-trace=go.mod"},
		{name: "boolean flag cannot hide replacement tool", flags: []string{"-buildvcs", "-toolexec=/untrusted/wrapper"}},
		{name: "boolean flag cannot hide output", env: "-buildvcs -debug-actiongraph=go.mod"},
		{name: "compiler CPU profile output", flags: []string{"-gcflags=all=-cpuprofile=go.mod"}},
		{name: "compiler benchmark append output", flags: []string{"-export", "-gcflags=all=-bench=go.mod"}},
		{name: "compiler benchmark separate output", flags: []string{"-gcflags", "all=-bench go.mod"}},
		{name: "compiler benchmark without pattern", flags: []string{"-gcflags=-bench=go.mod"}},
		{name: "compiler benchmark double hyphen", flags: []string{"-gcflags=all=--bench=go.mod"}},
		{name: "compiler benchmark environment", env: `'-gcflags=all=-bench go.mod'`},
		{name: "compiler assembly header output", flags: []string{"-gcflags", "all=-asmhdr go.mod"}},
		{name: "compiler optimization log output", flags: []string{"-gcflags=all=-json=0,/tmp/output"}},
		{name: "compiler SSA dump output", flags: []string{"-gcflags=-d=ssa/all/dump=main"}},
		{name: "linker profile output", flags: []string{"-ldflags=-memprofile=go.mod"}},
		{name: "assembler output", flags: []string{"-asmflags=-o=go.mod"}},
		{name: "extra package", flags: []string{"elsewhere/..."}},
		{name: "unterminated environment", env: `"-tags=broken`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			err := ValidateProfile(Profile{BuildFlags: test.flags, Env: map[string]string{"GOFLAGS": test.env}})
			c.Assert(failureCode(t, err), qt.Equals, contract.CodeInvalidConfiguration)
		})
	}
	t.Run("precedence and legitimate compiler flags", func(t *testing.T) {
		t.Parallel()
		c := qt.New(t)
		mode, err := ModuleMode([]string{"-mod=vendor", "-buildvcs", "-tags", "one,two", "-gcflags", "all=-N -l"}, `-mod=readonly '-ldflags=-X example.Value=one two'`)
		c.Assert(err, qt.IsNil)
		c.Assert(mode, qt.Equals, "vendor")
		c.Assert(ValidateProfile(Profile{BuildFlags: []string{"-mod=readonly"}}), qt.IsNil)
	})
}

func TestFiltersAcceptEmptyPrefixAndCanonicalPathsTrackDanglingAliases(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	config, err := Validate(Config{Root: t.TempDir(), DirectoryFilters: []string{"-", "+src"}})
	c.Assert(err, qt.IsNil)
	c.Assert(config.DirectoryFilters, qt.DeepEquals, []string{"-", "+src"})
	r, _ := registryFixture(t)
	parent := t.TempDir()
	root, alias := filepath.Join(parent, "missing"), filepath.Join(parent, "alias")
	c.Assert(os.Symlink(root, alias), qt.IsNil)
	first, err := r.Add(t.Context(), Config{Root: alias})
	c.Assert(err, qt.IsNil)
	c.Assert(first.Available, qt.IsFalse)
	canonical, err := CanonicalPath(root)
	c.Assert(err, qt.IsNil)
	c.Assert(first.ResolvedRoot, qt.Equals, canonical)
	c.Assert(os.Mkdir(root, 0o700), qt.IsNil)
	again, err := r.Add(t.Context(), Config{Root: alias})
	c.Assert(err, qt.IsNil)
	c.Assert(again.ID, qt.Equals, first.ID)
	c.Assert(again.Available, qt.IsTrue)
}
