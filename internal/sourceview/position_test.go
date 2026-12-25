package sourceview_test

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/sourceview"
)

func TestParsePosition(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	for argument, want := range map[string]sourceview.Position{
		"cli.go:133":           {File: "cli.go", First: 133, Last: 133},
		"cli.go:133:":          {File: "cli.go", First: 133, Last: 133},
		"./cli.go:133:12":      {File: "./cli.go", First: 133, Last: 133},
		"a/cli.go:12-20":       {File: "a/cli.go", First: 12, Last: 20},
		"a/cli.go:12,20":       {File: "a/cli.go", First: 12, Last: 20},
		`C:\a b\cli.go:7:1`:    {File: `C:\a b\cli.go`, First: 7, Last: 7},
		"file:///a/cli.go:7":   {File: "file:///a/cli.go", First: 7, Last: 7},
		"cli.go:1-999999999":   {File: "cli.go", First: 1, Last: 999999999},
		"cli.go":               {},
		"cli.go:":              {},
		"cli.go:0":             {},
		"cli.go:20-12":         {},
		"cli.go:x":             {},
		"cli.mod:3":            {},
		".go:3":                {},
		"a/.go:3":              {},
		"Lease.Release":        {},
		"cli.go:9999999999999": {},
	} {
		got, ok := sourceview.ParsePosition(argument)
		c.Check(got, qt.Equals, want, qt.Commentf(argument))
		c.Check(ok, qt.Equals, want != sourceview.Position{}, qt.Commentf(argument))
	}
	c.Assert(sourceview.Positions([]string{"a.go:3", "F"}), qt.IsNil)
	c.Assert(sourceview.Positions(nil), qt.IsNil)
	c.Assert(sourceview.Positions([]string{"a.go:3", "b.go:4"}), qt.HasLen, 2)
}

func TestDeclarationsAtLines(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	var long strings.Builder
	long.WriteString("package shop\n\n// Long is long.\nfunc Long() {\n")
	for i := range 300 {
		fmt.Fprintf(&long, "\tprintln(%d)\n", i)
	}
	long.WriteString("}\n")
	view, root := newView(t, map[string]string{
		"go.mod":               "module example.com/app\n",
		"shop/shop.go":         outlined,
		"shop/long.go":         long.String(),
		"shop/shop_windows.go": "package shop\n\nfunc window() {}\n",
		"shop/empty.go":        "package shop\n",
		"shop/units.go":        "package shop\n\nconst (\n\tgram = 1\n\t// kilo is more.\n\tkilo = 1000 * gram\n)\n",
		"shop/doc.go":          "package shop\n\nfunc doc() {}\n",
		"store/doc.go":         "package store\n",
		"shop/broken.go":       "package shop\n\nfunc before() {}\n\nfunc broken() {\n\treturn (\n}\n",
	})
	declared := func(file string, names ...string) (all []sourceview.Declared) {
		for _, name := range names {
			function := slices.Contains([]string{"Item.String", "window", "before"}, name)
			all = append(all, sourceview.Declared{File: filepath.Join(root, "shop", file), Name: name, Function: function})
		}
		return all
	}
	const method = "// String has a comment.\nfunc (i Item) String() string {\n\treturn i.Name\n}\n"
	for _, test := range []struct {
		name      string
		positions []string
		want      string
		declared  []sourceview.Declared
	}{
		{"in a method", []string{"shop/shop.go:29:2"}, codeAt("shop/shop.go:27-30", method), declared("shop.go", "Item.String")},
		{"in its comment", []string{"shop/shop.go:27"}, codeAt("shop/shop.go:27-30", method), declared("shop.go", "Item.String")},
		{"without the directory", []string{"shop.go:28"}, codeAt("shop/shop.go:27-30", method), declared("shop.go", "Item.String")},
		{"absolute", []string{filepath.Join(root, "shop", "shop.go") + ":28"}, codeAt("shop/shop.go:27-30", method), declared("shop.go", "Item.String")},
		{"twice", []string{"shop.go:28", "shop/shop.go:29"}, codeAt("shop/shop.go:27-30", method), declared("shop.go", "Item.String", "Item.String")},
		{"constant of a group", []string{"shop.go:8"}, codeAt("shop/shop.go:6-10", "// Limits of a shop.\nconst (\n\tMaxItems = 10\n\tmaxNames = 5\n)\n"), declared("shop.go", "MaxItems")},
		{"second constant of a group", []string{"shop.go:9"}, codeAt("shop/shop.go:6-10", "// Limits of a shop.\nconst (\n\tMaxItems = 10\n\tmaxNames = 5\n)\n"), declared("shop.go", "maxNames")},
		{"two constants of a group", []string{"shop.go:8-9"}, codeAt("shop/shop.go:6-10", "// Limits of a shop.\nconst (\n\tMaxItems = 10\n\tmaxNames = 5\n)\n"), declared("shop.go", "MaxItems", "maxNames")},
		{"comment in a group", []string{"units.go:5"}, codeAt("shop/units.go:3-7", "const (\n\tgram = 1\n\t// kilo is more.\n\tkilo = 1000 * gram\n)\n"), declared("units.go", "kilo")},
		{"type of a group", []string{"shop.go:19"}, codeAt("shop/shop.go:17-20", "\t// Item is for sale.\n\tItem struct {\n\t\tName string\n\t}\n"), declared("shop.go", "Item.Name")},
		{"several", []string{"shop.go:14-21"},
			codeAt("shop/shop.go:14", "var ErrClosed = fmt.Errorf(\"closed\")\n") + "\n" +
				codeAt("shop/shop.go:17-20", "\t// Item is for sale.\n\tItem struct {\n\t\tName string\n\t}\n") + "\n" +
				codeAt("shop/shop.go:21", "\tSeller interface{ Sell(Item) }\n"),
			declared("shop.go", "ErrClosed", "Item", "Seller")},
		{"on one line", []string{"shop.go:21"}, codeAt("shop/shop.go:21", "\tSeller interface{ Sell(Item) }\n"), declared("shop.go", "Seller")},
		{"import", []string{"shop.go:4"}, codeAt("shop/shop.go:4", "import \"fmt\"\n"), nil},
		{"another build", []string{"shop_windows.go:3"}, codeAt("shop/shop_windows.go:3, not in the build for linux/amd64", "func window() {}\n"), declared("shop_windows.go", "window")},
		{"before a syntax error", []string{"broken.go:3"}, codeAt("shop/broken.go:3", "func before() {}\n"), declared("broken.go", "before")},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			answer := askAt(c, view, test.positions...)
			c.Assert(answer.Text, qt.Equals, "Paths are relative to "+filepath.ToSlash(root)+"\n\n"+test.want+"\n")
			c.Assert(answer.Failed, qt.IsFalse)
			c.Assert(answer.CanMiss, qt.Equals, "")
			c.Assert(answer.Declared, qt.DeepEquals, test.declared)
		})
	}

	answer := askAt(c, view, "long.go:200")
	c.Assert(answer.Text, qt.Contains, "shop/long.go:160-240, a part of the lines 3-305: func Long() {\n```go\n\tprintln(155)\n")
	c.Assert(strings.Count(answer.Text, "\n"), qt.Equals, 87)
	answer = askAt(c, view, "long.go:1-999999999")
	c.Assert(answer.Text, qt.Contains, "shop/long.go:3-305\n```go\n// Long is long.\n")

	for position, want := range map[string]string{
		"shop.go:13":     "shop/shop.go:13 has no declaration. The closest ones:\n\t12 var _ fmt.Stringer = Item{}\n\t14 var ErrClosed = fmt.Errorf(\"closed\")\n",
		"shop.go:1":      "shop/shop.go:1 has no declaration. The closest ones:\n\t4 import \"fmt\"\n",
		"shop.go:400":    "shop/shop.go:400 is after the end of the file, which has 40 lines.\n",
		"empty.go:1":     "shop/empty.go:1 has no declaration, and neither has the file.\n",
		"doc.go:3":       "2 files are named `doc.go`. Name one of them with its directory:\n\tshop/doc.go\n\tstore/doc.go\n",
		"absent.go:3":    "`" + filepath.Join(root, "absent.go") + "` does not exist.\n",
		"shop/no.go:3":   "`" + filepath.Join(root, "shop", "no.go") + "` does not exist.\n",
		"hop/shop.go:28": "`" + filepath.Join(root, "hop", "shop.go") + "` does not exist.\n",
	} {
		answer := askAt(c, view, position)
		c.Check(answer.Text, qt.Equals, "Paths are relative to "+filepath.ToSlash(root)+"\n\n"+want+"\n", qt.Commentf(position))
		c.Check(answer.Failed, qt.IsTrue, qt.Commentf(position))
		c.Check(answer.Declared, qt.HasLen, 0)
	}
	answer = askAt(c, view, "absent.go:3", "shop.go:28")
	c.Assert(answer.Text, qt.Contains, "does not exist")
	c.Assert(answer.Text, qt.Contains, method)
	c.Assert(answer.Failed, qt.IsFalse)
}

// The outline takes the name of a file without its directory, too.
func TestOutlineOfAFileByItsName(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	files := map[string]string{"go.mod": "module example.com/app\n", "shop/shop.go": "package shop\n\nfunc Open() {}\n"}
	for i := range 12 {
		files[fmt.Sprintf("p%02d/doc.go", i)] = fmt.Sprintf("package p%02d\n", i)
	}
	view, _ := newView(t, files)
	c.Assert(outline(t, view, "shop.go").Text, qt.Contains, "shop/shop.go (package shop)\n\t3 func Open()\n")
	answer := outline(t, view, "doc.go")
	c.Assert(answer.Failed, qt.IsTrue)
	c.Assert(answer.Text, qt.Matches, "(?s)12 files are named `doc.go`.*\tp09/doc.go\n\tand 2 more\n")
}

func askAt(c *qt.C, view *sourceview.View, positions ...string) sourceview.Answer {
	answer, err := view.Call(c.Context(), "go_symbol_source", symbolsOf(c, positions))
	c.Assert(err, qt.IsNil)
	return answer
}

func symbolsOf(c *qt.C, symbols []string) json.RawMessage {
	data, err := json.Marshal(map[string][]string{"symbols": symbols})
	c.Assert(err, qt.IsNil)
	return data
}
