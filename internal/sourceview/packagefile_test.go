package sourceview_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/sourceview"
)

func TestFileOfPackage(t *testing.T) {
	t.Parallel()
	view, root := newView(t, map[string]string{
		"go.mod":                      "module example.com/app\n",
		"lib/v2/a.go":                 "package lib\n\ntype T struct{ Field int }\n",
		"lib/v2/b.go":                 "package lib\n\nfunc (T) M() {}\n\nfunc Open() {}\n\nfunc both() {}\n",
		"lib/v2/b_darwin.go":          "package lib\n\nfunc Only() {}\n\nfunc both() {}\n",
		"lib/v2/a_test.go":            "package lib\n\nfunc helper() {}\n",
		"lib/v2/x_test.go":            "package lib_test\n\nfunc TestOpen() {}\n",
		"other/other.go":              "package other\n\nfunc Close() {}\n",
		"dir.go/a.go":                 "package dir\n\nfunc Open() {}\n",
		"vendor/example.com/dep/a.go": "package dep\n\nfunc Open() {}\n",
		"above/below/below.go":        "package below\n",
		"text/readme.txt":             "text",
	})
	lib := filepath.Join(root, "lib", "v2")
	type names []string
	for _, test := range []struct {
		name, directory string
		asked           names
		file            string
		want            names
	}{
		{"function", "lib/v2", names{"Open"}, "b.go", names{"Open"}},
		{"absolute directory", lib, names{"T"}, "a.go", names{"T"}},
		{"qualified", "./lib/v2/", names{"lib.Open", "(*T).M", "T.Field"}, "b.go", names{"lib.Open", "(*T).M", "T.Field"}},
		{"with the import path", "lib/v2", names{"example.com/app/lib/v2.Open"}, "b.go", names{"example.com/app/lib/v2.Open"}},
		{"selected by the build first", "lib/v2", names{"both"}, "b.go", names{"both"}},
		{"only in another build", "lib/v2", names{"Only"}, "b_darwin.go", names{"Only"}},
		{"test of the package", "lib/v2", names{"helper"}, "a_test.go", names{"helper"}},
		{"package for tests", "lib/v2", names{"TestOpen"}, "x_test.go", names{"TestOpen"}},
		{"both packages", "lib/v2", names{"Open", "M", "TestOpen"}, "b.go", names{"Open", "M", "example.com/app/lib/v2_test.TestOpen"}},
		// The engine must not find the name in another directory.
		{"declared elsewhere", "lib/v2", names{"Close"}, "a.go", names{"example.com/app/lib/v2.Close"}},
		{"declared nowhere, with the name of the package", "lib/v2", names{"lib.Missing"}, "a.go", names{"example.com/app/lib/v2.Missing"}},
		{"position", "lib/v2", names{"b.go:3", "Open"}, "b.go", names{"b.go:3", "Open"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			answer := fileOfPackage(t, view, test.directory, test.asked)
			c.Assert(answer.Failed, qt.IsFalse, qt.Commentf(answer.Text))
			var got names
			for _, declared := range answer.Declared {
				c.Check(declared.File, qt.Equals, filepath.Join(root, "lib", "v2", test.file))
				got = append(got, declared.Name)
			}
			c.Assert(got, qt.DeepEquals, test.want)
		})
	}
	t.Run("vendored package", func(t *testing.T) {
		c := qt.New(t)
		file := filepath.Join(root, "vendor", "example.com", "dep", "a.go")
		answer := fileOfPackage(t, view, "vendor/example.com/dep", []string{"Open", "Close"})
		c.Assert(answer.Declared, qt.DeepEquals, []sourceview.Declared{{File: file, Name: "Open"}, {File: file, Name: "example.com/dep.Close"}})
	})
	t.Run("directory with the end of a file", func(t *testing.T) {
		c := qt.New(t)
		answer := fileOfPackage(t, view, "dir.go", []string{"Open"})
		c.Assert(answer.Declared, qt.DeepEquals, []sourceview.Declared{{File: filepath.Join(root, "dir.go", "a.go"), Name: "Open"}})
	})
	for _, test := range []struct{ name, directory, want string }{
		{"absent", "lib/v3", "does not exist"},
		{"no directory", "go.mod", "is not a Go file"},
		{"directory above packages", "above", "above/below"},
		{"no package", "text", "belongs to no package"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			answer := fileOfPackage(t, view, test.directory, []string{"Open"})
			c.Assert(answer.Failed, qt.IsTrue)
			c.Assert(answer.Text, qt.Contains, test.want)
		})
	}
	t.Run("link", func(t *testing.T) {
		link := filepath.Join(t.TempDir(), "store")
		if err := os.Symlink(lib, link); err != nil {
			t.Skip(err)
		}
		c := qt.New(t)
		answer := fileOfPackage(t, view, link, []string{"Open"})
		c.Assert(answer.Declared, qt.DeepEquals, []sourceview.Declared{{File: filepath.Join(lib, "b.go"), Name: "Open"}})
	})
}

func fileOfPackage(t *testing.T, view *sourceview.View, directory string, names []string) sourceview.Answer {
	t.Helper()
	c := qt.New(t)
	arguments, err := json.Marshal(map[string]any{"file": directory, "symbols": names})
	c.Assert(err, qt.IsNil)
	answer, err := view.Call(t.Context(), sourceview.PackageFile, arguments)
	c.Assert(err, qt.IsNil)
	return answer
}
