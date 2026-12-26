package watch_test

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/watch"
)

func listedModule() map[string]string {
	return map[string]string{
		"go.mod":                      "module example.com/m\n\ngo 1.26\n",
		"m.go":                        "// Package m has a comment.\npackage m\n\nimport \"net\"\n\nvar M net.Addr\n",
		"m_test.go":                   "package m\n\nimport \"testing\"\n\nfunc TestM(t *testing.T) {}\n",
		"assets/assets.go":            "package assets\n\nimport \"embed\"\n\n//go:embed static *.txt\nvar FS embed.FS\n",
		"assets/a.txt":                "a",
		"assets/static/index.html":    "<html>",
		"native/native.c":             "//go:build ignore\n",
		"testdata/fixture/fixture.go": "package fixture\n\nvar F = 1\n",
		"tools/go.mod":                "module example.com/tools\n",
		"tools/tools.go":              "package tools\n",
		"README.md":                   "readme\n",
	}
}

// physicalDir returns a temporary directory without links in its path. A linked
// root has no digest.
func physicalDir(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	qt.New(t).Assert(err, qt.IsNil)
	return root
}

func packageListDigest(t *testing.T, inputs *watch.PackageListInputs, root string) ([32]byte, bool) {
	t.Helper()
	options, err := watch.Pin(watch.Options{Roots: []string{root}, Filters: []string{"-**/node_modules"}, FilterRoot: root, MaxFiles: 1000, MaxBytes: 1 << 20, MaxRegistrations: 8})
	qt.New(t).Assert(err, qt.IsNil)
	snapshot, err := watch.Scan(t.Context(), options)
	qt.New(t).Assert(err, qt.IsNil)
	digest, ok := inputs.Digest(t.Context(), options, snapshot, root)
	return digest.Inputs, ok
}

func TestPackageListDigest(t *testing.T) {
	for _, test := range []struct {
		name   string
		write  map[string]string
		remove string
		same   bool
	}{
		{name: "another directory", same: true},
		{name: "function body", write: map[string]string{"m.go": "// Package m has a comment.\npackage m\n\nimport \"net\"\n\nvar M net.Addr\n\nfunc New() {}\n"}, same: true},
		{name: "test body", write: map[string]string{"m_test.go": "package m\n\nimport \"testing\"\n\nfunc TestM(t *testing.T) { t.Log() }\n\nfunc Testing() int { return 1 }\n"}, same: true},
		{name: "embedded content", write: map[string]string{"assets/static/index.html": "<body>", "assets/a.txt": "b"}, same: true},
		{name: "other files", write: map[string]string{"README.md": "changed", "docs/new.md": "new", "assets/a.md": "new"}, same: true},
		{name: "nested module", write: map[string]string{"tools/tools.go": "package tools\n\nimport \"os\"\n\nvar _ = os.Args\n", "other/go.mod": "module other\n", "other/x.go": "package other\n"}, same: true},
		{name: "hidden directory", write: map[string]string{".claude/x.go": "package x\n"}, same: true},
		{name: "filtered directory", write: map[string]string{"node_modules/x/x.go": "package x\n"}, same: true},
		{name: "ignored name", write: map[string]string{"_x.go": "package x\n"}, same: true},
		{name: "import", write: map[string]string{"m.go": "// Package m has a comment.\npackage m\n\nimport \"net/url\"\n\nvar M url.URL\n"}},
		{name: "build constraint", write: map[string]string{"m.go": "//go:build linux\n\npackage m\n\nimport \"net\"\n\nvar M net.Addr\n"}},
		{name: "package name", write: map[string]string{"m.go": "// Package m has a comment.\npackage n\n\nimport \"net\"\n\nvar M net.Addr\n"}},
		{name: "new file", write: map[string]string{"n.go": "package m\n"}},
		{name: "removed file", remove: "m_test.go"},
		{name: "renamed for a target", remove: "m.go", write: map[string]string{"m_linux.go": listedModule()["m.go"]}},
		{name: "go.mod", write: map[string]string{"go.mod": "module example.com/m\n\ngo 1.27\n"}},
		{name: "go.sum", write: map[string]string{"go.sum": "example.com/x v1.0.0/go.mod h1:x=\n"}},
		{name: "native source", write: map[string]string{"native/native.c": "int x;\n"}},
		{name: "import in testdata", write: map[string]string{"testdata/fixture/fixture.go": "package fixture\n\nimport \"os\"\n\nvar F = os.Args\n"}},
		{name: "end of a nested module", remove: "tools/go.mod"},
		{name: "embedded file", write: map[string]string{"assets/static/new.css": "a {}"}},
		{name: "embedded file by its name", write: map[string]string{"assets/b.txt": "b"}},
		{name: "embedded file in a filtered directory", write: map[string]string{"assets/static/node_modules/x.js": "x"}},
		{name: "embedded file in another module", write: map[string]string{"assets/static/go.mod": "module other\n"}},
		{name: "embed pattern", write: map[string]string{"assets/assets.go": "package assets\n\nimport \"embed\"\n\n//go:embed static a.txt\nvar FS embed.FS\n"}},
		{name: "TestMain", write: map[string]string{"m_test.go": "package m\n\nimport \"testing\"\n\nfunc TestM(t *testing.T) {}\n\nfunc TestMain(m *testing.M) {}\n"}},
		{name: "second TestMain", write: map[string]string{"n_test.go": "package m\n\nimport \"testing\"\n\nfunc TestMain(m *testing.M) {}\n\nfunc TestMain(m *testing.M) {}\n"}},
		{name: "test with a wrong signature", write: map[string]string{"m_test.go": "package m\n\nimport \"testing\"\n\nfunc TestM(t testing.T) {}\n"}},
		{name: "generic test", write: map[string]string{"m_test.go": "package m\n\nimport \"testing\"\n\nfunc TestM[T any](t *testing.T) {}\n"}},
		{name: "syntax error in a test", write: map[string]string{"m_test.go": "package m\n\nimport \"testing\"\n\nfunc TestM(t *testing.T) {\n"}},
		{name: "cgo", write: map[string]string{"m.go": "// Package m has a comment.\npackage m\n\nimport \"C\"\nimport \"net\"\n\nvar M net.Addr\n"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			var inputs watch.PackageListInputs
			first, second := physicalDir(t), physicalDir(t)
			writeTree(t, first, listedModule())
			writeTree(t, second, listedModule())
			writeTree(t, second, test.write)
			if test.remove != "" {
				c.Assert(os.Remove(filepath.Join(second, filepath.FromSlash(test.remove))), qt.IsNil)
			}
			before, ok := packageListDigest(t, &inputs, first)
			c.Assert(ok, qt.IsTrue)
			after, ok := packageListDigest(t, &inputs, second)
			c.Assert(ok, qt.IsTrue)
			c.Assert(before == after, qt.Equals, test.same)
			again, ok := packageListDigest(t, new(watch.PackageListInputs), second)
			c.Assert(ok, qt.IsTrue)
			c.Assert(again, qt.Equals, after)
		})
	}
}

func TestPackageListDigestNeedsACompleteInventory(t *testing.T) {
	t.Run("link", func(t *testing.T) {
		c := qt.New(t)
		root := physicalDir(t)
		writeTree(t, root, listedModule())
		err := os.Symlink("m.go", filepath.Join(root, "link.go"))
		if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
			t.Skip("Windows symlink privilege is unavailable")
		}
		c.Assert(err, qt.IsNil)
		_, ok := packageListDigest(t, new(watch.PackageListInputs), root)
		c.Assert(ok, qt.IsFalse)
	})

	// Only another checkout with its own module is outside of this one.
	c := qt.New(t)
	root := physicalDir(t)
	writeTree(t, root, listedModule())
	_, ok := packageListDigest(t, new(watch.PackageListInputs), root)
	c.Assert(ok, qt.IsTrue)
	writeTree(t, root, map[string]string{"clone/go.mod": "module clone\n", "clone/.git/HEAD": "ref: refs/heads/main\n"})
	_, ok = packageListDigest(t, new(watch.PackageListInputs), root)
	c.Assert(ok, qt.IsTrue)
	writeTree(t, root, map[string]string{"worktree/.git": "gitdir: /repository/.git/worktrees/x\n", "worktree/x.go": "package x\n"})
	_, ok = packageListDigest(t, new(watch.PackageListInputs), root)
	c.Assert(ok, qt.IsFalse)
}

func TestPackageListDigestReadsNoKnownContent(t *testing.T) {
	c := qt.New(t)
	var inputs watch.PackageListInputs
	first, second := physicalDir(t), physicalDir(t)
	writeTree(t, first, listedModule())
	writeTree(t, second, listedModule())
	want, ok := packageListDigest(t, &inputs, first)
	c.Assert(ok, qt.IsTrue)
	options, err := watch.Pin(watch.Options{Roots: []string{second}, MaxFiles: 1000, MaxBytes: 1 << 20, MaxRegistrations: 8})
	c.Assert(err, qt.IsNil)
	snapshot, err := watch.Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(second, "m.go"), []byte("package changed\n"), 0o600), qt.IsNil)

	// The digest belongs to the inventory, not to the files of this moment.
	digest, ok := inputs.Digest(t.Context(), options, snapshot, second)
	c.Assert(ok, qt.IsTrue)
	c.Assert(digest.Inputs, qt.Equals, want)
	_, ok = new(watch.PackageListInputs).Digest(t.Context(), options, snapshot, second)
	c.Assert(ok, qt.IsFalse)
}

// The rules of the digest follow the go command. Compare them with its list.
func TestPackageListDigestFollowsGoList(t *testing.T) {
	c := qt.New(t)
	list := func(root string) string {
		command := exec.CommandContext(t.Context(), "go", "list", "-e", "-test", "-deps",
			"-json=ImportPath,Name,GoFiles,IgnoredGoFiles,CFiles,IgnoredOtherFiles,TestGoFiles,Imports,EmbedPatterns,EmbedFiles,Error,Module", "./...")
		command.Dir = root
		command.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=readonly", "CGO_ENABLED=0")
		output, err := command.CombinedOutput()
		c.Assert(err, qt.IsNil, qt.Commentf("%s", output))
		quoted, err := json.Marshal(root)
		c.Assert(err, qt.IsNil)
		return strings.ReplaceAll(string(output), strings.Trim(string(quoted), `"`), "ROOT")
	}
	var inputs watch.PackageListInputs
	digest := func(root string) [32]byte {
		result, ok := packageListDigest(t, &inputs, root)
		c.Assert(ok, qt.IsTrue)
		return result
	}
	module := func(changes map[string]string) string {
		root := physicalDir(t)
		writeTree(t, root, listedModule())
		writeTree(t, root, changes)
		return root
	}
	base := module(nil)
	for name, changes := range map[string]map[string]string{
		"nothing":          nil,
		"body":             {"m.go": listedModule()["m.go"] + "\nfunc New() {}\n"},
		"hidden":           {".hidden/x.go": "package x\n", "_x.go": "package x\n"},
		"nested module":    {"other/go.mod": "module other\n", "other/x.go": "package other\n"},
		"embedded content": {"assets/static/index.html": "other"},
		"embedded file":    {"assets/static/x/y.css": "a {}"},
		"hidden in embed":  {"assets/static/.x": "a"},
		"embedded module":  {"assets/static/go.mod": "module other\n"},
		"TestMain":         {"m_test.go": listedModule()["m_test.go"] + "\nfunc TestMain(m *testing.M) {}\n"},
		"wrong test":       {"m_test.go": listedModule()["m_test.go"] + "\nfunc TestN() {}\n"},
		"import":           {"assets/more.go": "package assets\n\nimport _ \"net/url\"\n\nvar x = 1\n"},
		"constraint":       {"m.go": "//go:build !" + "ignore\n\n" + listedModule()["m.go"]},
	} {
		root := module(changes)
		if digest(root) == digest(base) {
			c.Check(list(root), qt.Equals, list(base), qt.Commentf("%s: equal digests, different lists", name))
		}
	}
}

// A pattern can name a file below a directory that becomes another module. The
// go command then refuses the file, although its name is the same.
func TestPackageListDigestTellsAModuleAroundAnEmbeddedFile(t *testing.T) {
	c := qt.New(t)
	var digests [2][32]byte
	for i, module := range []map[string]string{nil, {"assets/static/go.mod": "module other\n"}} {
		root := physicalDir(t)
		writeTree(t, root, listedModule())
		writeTree(t, root, map[string]string{"assets/assets.go": "package assets\n\nimport \"embed\"\n\n//go:embed static/index.html\nvar FS embed.FS\n"})
		writeTree(t, root, module)
		digest, ok := packageListDigest(t, new(watch.PackageListInputs), root)
		c.Assert(ok, qt.IsTrue)
		digests[i] = digest
	}
	c.Assert(digests[0], qt.Not(qt.Equals), digests[1])
}

// The go command reports a second TestMain in one file, so the digest must not
// be that of the file with one.
func TestPackageListDigestTellsASecondTestMain(t *testing.T) {
	c := qt.New(t)
	var digests [2][32]byte
	for i, file := range []string{
		"package m\n\nimport \"testing\"\n\nfunc TestMain(m *testing.M) {}\n",
		"package m\n\nimport \"testing\"\n\nfunc TestMain(m *testing.M) {}\n\nfunc TestMain(m *testing.M) {}\n",
	} {
		root := physicalDir(t)
		writeTree(t, root, listedModule())
		writeTree(t, root, map[string]string{"m_test.go": file})
		digest, ok := packageListDigest(t, new(watch.PackageListInputs), root)
		c.Assert(ok, qt.IsTrue)
		digests[i] = digest
	}
	c.Assert(digests[0], qt.Not(qt.Equals), digests[1])
}

// An inventory can leave out a directory with embedded files. Embeds shows a
// change of the names there, even if the names are the same again.
func TestPackageListDigestShowsEmbeddedDirectories(t *testing.T) {
	c := qt.New(t)
	root := physicalDir(t)
	writeTree(t, root, listedModule())
	writeTree(t, root, map[string]string{"assets/static/node_modules/x.js": "x"})
	options, err := watch.Pin(watch.Options{Roots: []string{root}, Filters: []string{"-**/node_modules"}, FilterRoot: root, MaxFiles: 1000, MaxBytes: 1 << 20, MaxRegistrations: 8})
	c.Assert(err, qt.IsNil)
	snapshot, err := watch.Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	var inputs watch.PackageListInputs
	digest := func() watch.PackageListDigest {
		result, ok := inputs.Digest(t.Context(), options, snapshot, root)
		c.Assert(ok, qt.IsTrue)
		return result
	}
	before := digest()
	c.Assert(digest(), qt.Equals, before)
	c.Assert(before.Embeds, qt.Not(qt.Equals), [32]byte{})

	directory := filepath.Join(root, "assets", "static", "node_modules")
	c.Assert(os.Rename(filepath.Join(directory, "x.js"), filepath.Join(directory, "y.js")), qt.IsNil)
	c.Assert(digest().Inputs, qt.Not(qt.Equals), before.Inputs)
	c.Assert(os.Rename(filepath.Join(directory, "y.js"), filepath.Join(directory, "x.js")), qt.IsNil)
	c.Assert(os.Chtimes(directory, time.Now(), time.Now().Add(time.Minute)), qt.IsNil)
	after := digest()
	c.Assert(after.Inputs, qt.Equals, before.Inputs)
	c.Assert(after.Embeds, qt.Not(qt.Equals), before.Embeds)

	plain := physicalDir(t)
	writeTree(t, plain, map[string]string{"go.mod": "module example.com/p\n\ngo 1.26\n", "p.go": "package p\n"})
	options, err = watch.Pin(watch.Options{Roots: []string{plain}, MaxFiles: 1000, MaxBytes: 1 << 20, MaxRegistrations: 8})
	c.Assert(err, qt.IsNil)
	root = plain
	snapshot, err = watch.Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(digest().Embeds, qt.Equals, [32]byte{})
}
