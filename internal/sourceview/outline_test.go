package sourceview_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/sourceview"
)

func outline(t *testing.T, view *sourceview.View, file string) sourceview.Answer {
	t.Helper()
	c := qt.New(t)
	arguments, err := json.Marshal(map[string]any{"file": file})
	c.Assert(err, qt.IsNil)
	answer, err := view.Call(t.Context(), "go_symbol_source", arguments)
	c.Assert(err, qt.IsNil)
	c.Assert(answer.CanMiss, qt.Equals, "")
	return answer
}

const outlined = `// Package shop sells things.
package shop

import "fmt"

// Limits of a shop.
const (
	MaxItems = 10
	maxNames = 5
)

var _ fmt.Stringer = Item{}

var ErrClosed = fmt.Errorf("closed")

type (
	// Item is for sale.
	Item struct {
		Name string
	}
	Seller interface{ Sell(Item) }
	names  = map[string]Item
)

type List[T any] []T

// String has a comment.
func (i Item) String() string {
	return i.Name
}

func Sell[T fmt.Stringer](
	seller Seller,
	items ...T,
) (sold int, err error) {
	return 0, nil
}

func external()
`

func TestOutlineOfAFile(t *testing.T) {
	c := qt.New(t)
	view, root := newView(t, map[string]string{"go.mod": "module example.com/app\n", "shop/shop.go": outlined, "shop/other.go": "package shop\n\nvar other int\n"})
	want := "Paths are relative to " + filepath.ToSlash(root) + `

shop/shop.go (package shop)
	6-10 const MaxItems, maxNames
	14 var ErrClosed = fmt.Errorf("closed")
	17-20 type Item struct
	21 type Seller interface
	22 type names = map[string]Item
	25 type List[T any] []T
	27-30 func (i Item) String() string
	32-37 func Sell[T fmt.Stringer](seller Seller, items ...T) (sold int, err error)
	39 func external()
`
	for _, file := range []string{filepath.Join(root, "shop", "shop.go"), "shop/shop.go"} {
		answer := outline(t, view, file)
		c.Check(answer.Failed, qt.IsFalse)
		c.Check(answer.Text, qt.Equals, want)
	}
}

// Files of other builds are part of a package, and its tests come last.
func TestOutlineOfAPackage(t *testing.T) {
	c := qt.New(t)
	view, root := newView(t, map[string]string{
		"go.mod":                 "module example.com/app\n",
		"shop/a_test.go":         "package shop_test\n\nfunc TestShop() {}\n",
		"shop/empty.go":          "package shop\n",
		"shop/shop.go":           "package shop\n\nfunc Open() {}\n",
		"shop/shop_windows.go":   "package shop\n\nfunc openWindow() {}\n",
		"shop/never.go":          "//go:build ignore\n\npackage main\n\nfunc main() {}\n",
		"shop/wrong.go":          "package shop\n\nfunc first() {}\n\nfunc second( {\n",
		"shop/nothing.go":        "// Later.\n",
		"shop/sub/sub.go":        "package sub\n\nfunc Below() {}\n",
		"shop/sub/deep/deep.go":  "package deep\n",
		"shop/notes.txt":         "func Text() {}\n",
		"shop/testdata/input.go": "package input\n",
		"private/hidden.go":      "package private\n",
		"nested/go.mod":          "module example.com/nested\n",
		"nested/nested.go":       "package nested\n",
	})
	view.Filters = []string{"-private"}
	relative := "Paths are relative to " + filepath.ToSlash(root) + "\n"
	answer := outline(t, view, "shop")
	c.Check(answer.Failed, qt.IsFalse)
	c.Check(answer.Text, qt.Equals, relative+`
shop/empty.go (package shop)

shop/never.go (package main), not in the build for linux/amd64, selected with -tags=chosen,ignore
	5 func main()

shop/nothing.go has no package clause
	The file has syntax errors, so declarations can be missing.

shop/shop.go (package shop)
	3 func Open()

shop/shop_windows.go (package shop), not in the build for linux/amd64, selected with GOOS=windows
	3 func openWindow()

shop/wrong.go (package shop)
	3 func first()
	5 func second({
	The file has syntax errors, so declarations can be missing.

shop/a_test.go (package shop_test)
	3 func TestShop()
`)

	c.Check(outline(t, view, ".").Text, qt.Equals, "`"+root+"` has no Go files itself. These directories below it have some. "+relative+"\tshop\n\tshop/sub\n\tshop/sub/deep\n")
	for _, name := range []string{"private", "private/hidden.go", "nested", "nested/nested.go", "shop/testdata/input.go"} {
		answer := outline(t, view, name)
		c.Check(answer.Failed, qt.IsTrue, qt.Commentf("%s", name))
		c.Check(answer.Text, qt.Contains, "belongs to no package of this project", qt.Commentf("%s", name))
	}
	answer = outline(t, view, "shop/notes.txt")
	c.Check(answer.Failed, qt.IsTrue)
	c.Check(answer.Text, qt.Contains, "is not a Go file")
	answer = outline(t, view, "shop/absent.go")
	c.Check(answer.Failed, qt.IsTrue)
	c.Check(answer.Text, qt.Equals, "`"+filepath.Join(root, "shop", "absent.go")+"` does not exist.\n")
}

// A long answer has the first files, and tells how much is in the others.
func TestLongOutline(t *testing.T) {
	c := qt.New(t)
	functions := func(count int) string {
		var text strings.Builder
		text.WriteString("package big\n")
		for i := range count {
			fmt.Fprintf(&text, "func F%03d() {}\n", i)
		}
		return text.String()
	}
	names := make([]string, 12)
	for i := range names {
		names[i] = fmt.Sprintf("N%d", i)
	}
	// 250 lines of more than 170 bytes are too much.
	long := strings.ReplaceAll(functions(250), "()", "("+strings.Repeat("p int, ", 23)+")")
	files := map[string]string{
		"go.mod":    "module example.com/app\n",
		"big/a.go":  functions(399),
		"big/b.go":  functions(2),
		"big/c.go":  functions(1),
		"one/a.go":  functions(402),
		"long/a.go": long,
		"long/b.go": long,
		"half/a.go": long[:len(long)*4/5],
		"half/b.go": long[:len(long)*2/5],
		"wide/a.go": "package wide\n\nvar " + strings.Join(names, ", ") + " int\n\nfunc Long(" + strings.Repeat("parameter int, ", 20) + ") {}\n\nvar (\n\t" + strings.Join(names, " int\n\t") + " int\n)\n",
	}
	for i := range 1500 {
		files[fmt.Sprintf("empty/a%04d.go", i)] = "package empty\n"
	}
	view, _ := newView(t, files)
	view.MaxFiles = 2000
	answer := outline(t, view, "big")
	c.Check(answer.Text, qt.Contains, "\t400 func F398()\n\nThe answer is long, so these files are only counted. Ask for one of them:\n"+
		"\tbig/b.go (package big): 2 declarations\n\tbig/c.go (package big): 1 declaration\n")
	c.Check(outline(t, view, "one").Text, qt.Contains, "\t401 func F399()\n\t... and 2 more declarations from line 402 on\n")
	answer = outline(t, view, "long")
	c.Check(len(answer.Text) > 39<<10 && len(answer.Text) < 41<<10, qt.IsTrue, qt.Commentf("%d", len(answer.Text)))
	c.Check(answer.Text, qt.Matches, `(?s).*\n\t\.\.\. and \d+ more declarations from line \d+ on\n\nThe answer is long, .*\n\tlong/b\.go \(package big\): 250 declarations\n`)
	c.Check(outline(t, view, "long/b.go").Text, qt.Contains, "\t2 func F000(")
	c.Check(outline(t, view, "half").Text, qt.Matches, `(?s).*\n\nThe answer is long, .*\n\thalf/b\.go \(package big\): \d+ declarations\n`)
	answer = outline(t, view, "empty")
	c.Check(len(answer.Text) > 40<<10 && len(answer.Text) < 50<<10, qt.IsTrue, qt.Commentf("%d", len(answer.Text)))
	c.Check(answer.Text, qt.Matches, `(?s).*\n\nThe answer is long, .*\n\tempty/a\d+\.go \(package empty\): 0 declarations\n\t\.\.\. and \d+ more\n`)
	wide := outline(t, view, "wide").Text
	c.Check(wide, qt.Contains, "\t5 func Long(parameter int, parameter int,")
	c.Check(wide, qt.Contains, "...\n\t7-20 var N0, N1, N2, N3, N4, N5, N6, N7, N8, N9 and 2 more\n")
	for line := range strings.Lines(wide) {
		c.Check(len(line) < 300, qt.IsTrue)
	}
}

// A path through a link means the file that it leads to.
func TestPathsThroughLinks(t *testing.T) {
	c := qt.New(t)
	view, root := newView(t, map[string]string{
		"go.mod":               "module example.com/app\n",
		"shop/shop.go":         "package shop\n\nimport \"example.com/app/store\"\n\nfunc Open() { store.New() }\n",
		"shop/shop_windows.go": "package shop\n\nfunc window() {}\n",
		"store/store.go":       "package store\n\nfunc New() {}\n",
	})
	links := t.TempDir()
	link := filepath.Join(links, "checkout")
	if err := os.Symlink(root, link); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	file := filepath.Join(link, "shop", "shop.go")
	c.Check(outline(t, view, file).Text, qt.Contains, "\t5 func Open()\n")
	c.Check(outline(t, view, filepath.Dir(file)).Text, qt.Contains, "\t3 func window()\n")
	text, err := ask(t, view, "go_file_context", map[string]any{"file": file})
	c.Assert(err, qt.IsNil)
	c.Check(text, qt.Contains, "func New()")
	text, err = ask(t, view, "go_symbol_source", map[string]any{"symbols": []string{"store.New"}, "file": file})
	c.Assert(err, qt.IsNil)
	c.Check(text, qt.Contains, "store/store.go:3")
	text, err = ask(t, view, "go_workspace", map[string]any{"dir": link})
	c.Assert(err, qt.IsNil)
	c.Check(text, qt.Contains, "example.com/app")

	tree := &savedTree{t: t}
	tree.scan(root)
	files, err := view.LeftOut(t.Context(), tree.digests, tree.read, nil)
	c.Assert(err, qt.IsNil)
	other := filepath.Join(link, "shop", "shop_windows.go")
	got, err := files.Supplement(t.Context(), tree.read, "go_file_context", json.RawMessage(fmt.Sprintf(`{"file":%q}`, other)), sourceview.Outcome{Failed: true, Texts: []string{"no package metadata for file"}})
	c.Assert(err, qt.IsNil)
	c.Assert(got.Partial, qt.IsNotNil)
	c.Check(got.Partial.Text, qt.Contains, "GOOS=windows")

	// A link in the project to a file outside of it selects nothing.
	c.Assert(os.WriteFile(filepath.Join(links, "secret.go"), []byte("package secret\n\nfunc Secret() {}\n"), 0o600), qt.IsNil)
	c.Assert(os.Symlink(filepath.Join(links, "secret.go"), filepath.Join(root, "shop", "inside.go")), qt.IsNil)
	answer := outline(t, view, "shop/inside.go")
	c.Check(answer.Failed, qt.IsTrue)
	c.Check(answer.Text, qt.Not(qt.Contains), "Secret")
}
