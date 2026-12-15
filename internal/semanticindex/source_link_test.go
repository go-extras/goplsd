package semanticindex

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/watch"
)

// A package of a local replacement can hold a link to another file of the
// selected checkout. Its scan and both source readers must accept that file.
func TestLocalDependencySourceLinks(t *testing.T) {
	c := qt.New(t)
	outer, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	checkout := filepath.Join(outer, "checkout")
	root, dependency := filepath.Join(checkout, "app"), filepath.Join(checkout, "library")
	const source = "package library\n\nconst Shared = 1\n"
	for name, content := range map[string]string{
		"checkout/app/app.go":       "package app\n",
		"checkout/shared/shared.go": source,
		"checkout/shared/other.go":  "package unrelated\n",
		"foreign/foreign.go":        source,
	} {
		path := filepath.Join(outer, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte(content), 0o600), qt.IsNil)
	}
	c.Assert(os.Mkdir(dependency, 0o700), qt.IsNil)
	link := filepath.Join(dependency, "shared.go")
	err = os.Symlink(filepath.FromSlash("../shared/shared.go"), link)
	if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
		t.Skip("Windows symlink privilege is unavailable")
	}
	c.Assert(err, qt.IsNil)
	order := []packageInput{{Dir: dependency, ImportPath: "example.test/library", DepOnly: true, GoFiles: []string{"shared.go"}}}
	scan := func(selection Workspace, dir string) (*externalWitness, *keyBuilder, error) {
		selected := order
		if dir != dependency {
			selected = []packageInput{{Dir: dir, ImportPath: "example.test/foreign", DepOnly: true, GoFiles: []string{"foreign.go"}}}
		}
		witness, inputs, err := externalInputs(t.Context(), func(path string) bool { return watch.Within(root, path) }, selection, selected, 100, 1<<20, true, moduleInputScope{}, true, nil, nil)
		if err != nil {
			return nil, nil, err
		}
		t.Cleanup(witness.close)
		return witness, &keyBuilder{ctx: t.Context(), root: root, external: inputs.Entries, externalScope: witness.options,
			maxBytes: 1 << 20, stats: &Work{StageNanos: make(map[string]int64)}}, nil
	}
	refused := func(err error) {
		t.Helper()
		failure, ok := errors.AsType[*contract.Error](err)
		c.Assert(ok, qt.IsTrue, qt.Commentf("got %v", err))
		c.Assert(failure.Data().Code, qt.Equals, contract.CodePermissionDenied)
	}

	witness, builder, err := scan(Workspace{CheckoutRoot: checkout}, dependency)
	c.Assert(err, qt.IsNil)
	c.Assert(builder.external, qt.HasLen, 1)
	data, err := builder.readInput(link, 1<<20)
	c.Assert(err, qt.IsNil)
	c.Assert(string(data), qt.Equals, source)
	_, err = builder.readInput(link, int64(len(source))-1)
	c.Assert(err, qt.ErrorIs, ErrInputBudget)
	declarations := builder.dependencySource(order[0])
	remaining := int64(1 << 20)
	version, err := declarations.read(t.Context(), "example.test/library", witness.options, &remaining)
	c.Assert(err, qt.IsNil)
	c.Assert(string(version.sources[0].data), qt.Equals, source)
	_, err = declarations.read(t.Context(), "example.test/library", watch.Options{}, &remaining)
	c.Assert(err, qt.IsNotNil)

	// The checkout limits the link, and so do its excluded roots.
	_, _, err = scan(Workspace{}, dependency)
	refused(err)
	_, _, err = scan(Workspace{CheckoutRoot: checkout, ExcludedRoots: []string{filepath.Join(checkout, "shared")}}, dependency)
	refused(err)

	// Sibling checkouts can share a scope that has no local dependency.
	foreign := filepath.Join(outer, "foreign")
	witness, _, err = scan(Workspace{CheckoutRoot: checkout}, foreign)
	c.Assert(err, qt.IsNil)
	other, _, err := scan(Workspace{CheckoutRoot: foreign + "-checkout"}, foreign)
	c.Assert(err, qt.IsNil)
	c.Assert(witness.options.SamePinnedScope(other.options), qt.IsTrue)

	// A changed target no longer matches the inventory.
	c.Assert(os.WriteFile(filepath.Join(checkout, "shared", "shared.go"), []byte("package library\n"), 0o600), qt.IsNil)
	_, err = builder.readInput(link, 1<<20)
	c.Assert(err, qt.ErrorIs, ErrInputsChanged)
}
