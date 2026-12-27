package sourceview_test

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/sourceview"
)

func usesView(t *testing.T) (*sourceview.View, string) {
	t.Helper()
	var many strings.Builder
	for i := range 9 {
		fmt.Fprintf(&many, "type T%d struct{ Name string }\n", i)
	}
	return newView(t, map[string]string{
		"go.mod": "module example.com/app\n",
		"store/store.go": `package store

type Store struct{ Size int }

// Open opens a store.
func Open() *Store { return &Store{Size: 1} }

func (s *Store) Close() error { return nil }

type Other struct{ Open bool }

func (o Other) Close() error { return nil }

func reopen(o Other) *Store {
	Open := Open
	_ = o.Open
	return Open()
}
`,
		"store/store_test.go": "package store_test\n\nimport \"example.com/app/store\"\n\nfunc check() { store.Open().Close() }\n",
		"store/windows.go":    "//go:build windows\n\npackage store\n\nvar _ = Open()\n",
		"cmd/main.go": `package main

import (
	files "example.com/app/files"
	"example.com/app/store"
	"os"
)

var first = store.Open()

func main() {
	s := store.Open()
	defer s.Close()
	files.Open()
	os.Open("x")
	_ = s.Size
	Close()
}

func Close() {}
`,
		"cmd/other.go":   "package main\n\nimport st \"example.com/app/store\"\n\nfunc (t *tool) run() { st.Open(); st.Open() }\n\ntype tool struct{}\n",
		"files/files.go": "package files\n\nfunc Open() {}\n",
		"dot/dot.go":     "package dot\n\nimport . \"example.com/app/store\"\n\nfunc use() { Open() }\n",
		"plain/plain.go": "package plain\n\nfunc Open() {}\n\nfunc use() { Open() }\n",
		"many/many.go":   "package many\n\n" + many.String(),
	})
}

func TestReferencesByName(t *testing.T) {
	view, root := usesView(t)
	const heading = "Found by name only, so a line can also mean another symbol with the same name. Paths are relative to "
	const open = `cmd/main.go
	9: var first = store.Open()
	12 in main: s := store.Open()
cmd/other.go
	5 in (*tool).run: func (t *tool) run() { st.Open(); st.Open() }
dot/dot.go
	5 in use: func use() { Open() }
store/store.go
	6 declaration: func Open() *Store { return &Store{Size: 1} }
	15 in reopen: Open := Open
	17 in reopen: return Open()
store/store_test.go
	5 in check: func check() { store.Open().Close() }
`
	const closing = `cmd/main.go
	13 in main: defer s.Close()
store/store.go
	8 declaration: func (s *Store) Close() error { return nil }
store/store_test.go
	5 in check: func check() { store.Open().Close() }
`
	const anyOpen = `cmd/main.go
	9: var first = store.Open()
	12 in main: s := store.Open()
	14 in main: files.Open()
cmd/other.go
	5 in (*tool).run: func (t *tool) run() { st.Open(); st.Open() }
dot/dot.go
	5 in use: func use() { Open() }
files/files.go
	3 declaration: func Open() {}
plain/plain.go
	3 declaration: func Open() {}
	5 in use: func use() { Open() }
store/store.go
	6 declaration: func Open() *Store { return &Store{Size: 1} }
	10 declaration: type Other struct{ Open bool }
	15 in reopen: Open := Open
	16 in reopen: _ = o.Open
	17 in reopen: return Open()
store/store_test.go
	5 in check: func check() { store.Open().Close() }
`
	var manyNames string
	for i := range 9 {
		manyNames += fmt.Sprintf("\tmany.T%d.Name (field) many/many.go:%d\n", i, i+3)
	}
	for _, test := range []struct{ name, symbol, file, want string }{
		{"function", "store.Open", "", "store.Open: 8 lines in 5 Go files, with the declaration.\n" + open},
		{"function in its file", "Open", "store/store.go", "Open: 8 lines in 5 Go files, with the declaration.\n" + open},
		{"method", "Store.Close", "", "Store.Close: 3 lines in 3 Go files, with the declaration.\n" + closing},
		{"printed method", "(*Store).Close", "", "Store.Close: 3 lines in 3 Go files, with the declaration.\n" + closing},
		{"field", "Store.Size", "", "Store.Size: 3 lines in 2 Go files, with the declaration.\ncmd/main.go\n\t16 in main: _ = s.Size\nstore/store.go\n\t3 declaration: type Store struct{ Size int }\n\t6 in Open: func Open() *Store { return &Store{Size: 1} }\n"},
		{"field with the name of functions", "Other.Open", "", "Other.Open: 2 lines in 1 Go file, with the declaration.\nstore/store.go\n\t10 declaration: type Other struct{ Open bool }\n\t16 in reopen: _ = o.Open\n"},
		{"type", "Other", "", "Other: 3 lines in 1 Go file, with the declaration.\nstore/store.go\n\t10 declaration: type Other struct{ Open bool }\n\t12 in Other.Close: func (o Other) Close() error { return nil }\n\t14 in reopen: func reopen(o Other) *Store {\n"},
		{"several declarations", "Open", "", "Open: 14 lines in 7 Go files, with 4 declarations.\n" + anyOpen},
		{"many declarations", "Name", "", "Name is ambiguous. Qualify it with the package path and the type:\n" + manyNames},
		{"several", "files.Open|Println", "", "files.Open: 2 lines in 2 Go files, with the declaration.\ncmd/main.go\n\t14 in main: files.Open()\nfiles/files.go\n\t3 declaration: func Open() {}\nNot found in the source files of the workspace: Println.\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			text, err := ask(t, view, "go_symbol_references", map[string]any{"symbol": test.symbol, "file": test.file})
			c.Assert(err, qt.IsNil)
			c.Assert(text, qt.Equals, heading+filepath.ToSlash(root)+"\n"+test.want)
		})
	}
	// The symbol of a dependency needs the loaded project.
	for _, symbol := range []string{"os.Open", "Println|os.Open", "", " "} {
		_, err := ask(t, view, "go_symbol_references", map[string]any{"symbol": symbol})
		qt.New(t).Assert(err, qt.ErrorIs, sourceview.ErrNoAnswer, qt.Commentf(symbol))
	}
}

func TestCallersByName(t *testing.T) {
	c := qt.New(t)
	view, root := usesView(t)
	const callers = `Store.Close: 1 line in 1 Go file.
cmd/main.go
	13 in main: defer s.Close()
`
	text, err := ask(t, view, "go_call_hierarchy", map[string]any{"symbol": "Store.Close"})
	c.Assert(err, qt.IsNil)
	c.Assert(strings.HasSuffix(text, "\n"+callers), qt.IsTrue, qt.Commentf(text))
	text, err = ask(t, view, "go_call_hierarchy", map[string]any{"symbol": "Store.Close", "direction": "callers", "include_tests": true, "depth": 3})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Contains, "Store.Close: 2 lines in 2 Go files.\n")
	text, err = ask(t, view, "go_call_hierarchy", map[string]any{"symbol": "main.main"})
	c.Assert(err, qt.IsNil)
	c.Assert(strings.HasSuffix(text, "\nmain.main: no uses.\n"), qt.IsTrue, qt.Commentf(text))
	text, err = ask(t, view, "go_call_hierarchy", map[string]any{"symbol": "main.main", "direction": "callees"})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Equals, "Paths are relative to "+filepath.ToSlash(root)+`
main.main: calls in 5 lines of cmd/main.go:11.
	12: s := store.Open()
	13: defer s.Close()
	14: files.Open()
	15: os.Open("x")
	17: Close()
`)
	// Callers of different functions in one list would mislead.
	text, err = ask(t, view, "go_call_hierarchy", map[string]any{"symbol": "Open"})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Contains, "\nOpen is ambiguous. ")
	for _, arguments := range []map[string]any{{"symbol": "Store.Close", "direction": "up"}, {"symbol": "Store.Close", "from": "main.main"}} {
		_, err := ask(t, view, "go_call_hierarchy", arguments)
		c.Assert(err, qt.ErrorIs, sourceview.ErrNoAnswer)
	}
}

// The engine shows two levels by default.
func TestMissingLevelsOfCalls(t *testing.T) {
	c := qt.New(t)
	view, _ := usesView(t)
	const others = "symbols of dependencies and the standard library"
	for _, test := range []struct {
		arguments map[string]any
		want      string
	}{
		{map[string]any{"symbol": "Store.Close"}, others + ", and the callers of the callers"},
		{map[string]any{"symbol": "Store.Close", "direction": "callees", "depth": 3}, others + ", and the calls of the called functions"},
		{map[string]any{"symbol": "Store.Close", "depth": 1}, others},
	} {
		arguments, err := json.Marshal(test.arguments)
		c.Assert(err, qt.IsNil)
		answer, err := view.Call(t.Context(), "go_call_hierarchy", arguments)
		c.Assert(err, qt.IsNil)
		c.Assert(answer.CanMiss, qt.Equals, test.want)
	}
}

// A variable can hold a function, but the calls in it are not found by its name.
func TestCalleesOfOtherSymbols(t *testing.T) {
	c := qt.New(t)
	view, _ := newView(t, map[string]string{"go.mod": "module example.com/app\n",
		"a/a.go": "package a\n\nvar Handle = func() { work() }\n\nfunc work() {}\n\ntype T interface{ Do() }\n"})
	for name, want := range map[string]string{
		"Handle": "Handle in a/a.go:3 is not a function with a body, so there are no calls to list.\n",
		"T.Do":   "T.Do in a/a.go:7 is not a function with a body, so there are no calls to list.\n",
		"work":   "work: calls in 0 lines of a/a.go:5.\n",
	} {
		text, err := ask(t, view, "go_call_hierarchy", map[string]any{"symbol": name, "direction": "callees"})
		c.Assert(err, qt.IsNil)
		c.Assert(text, qt.Contains, want)
	}
}

// The text of a common name must not fill the answer.
func TestManyReferences(t *testing.T) {
	c := qt.New(t)
	files := map[string]string{"go.mod": "module example.com/app\n", "a/a.go": "package a\n\nfunc F() {}\n\nvar _ = \"" + strings.Repeat("é", 300) + "\"; func g() { F() }\n"}
	for i := range 30 {
		files[fmt.Sprintf("a/b%02d.go", i)] = "package a\n\nfunc init() {\n" + strings.Repeat("\tF()\n", 20) + "}\n"
	}
	view, _ := newView(t, files)
	text, err := ask(t, view, "go_symbol_references", map[string]any{"symbol": "F"})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Contains, "F: 602 lines in 31 Go files, with the declaration.\n")
	c.Assert(text, qt.Contains, "\t5 in g: var _ = \""+strings.Repeat("é", 151)+"...\n")
	c.Assert(text, qt.Contains, "\na/b03.go\n\t4 in init: F()\n")
	c.Assert(text, qt.Contains, "\na/b04.go: 4, 5, 6, ")
	c.Assert(text, qt.Contains, "\na/b23.go: 4, 5, 6, ")
	c.Assert(text, qt.Contains, "\na/b24.go: 20 lines\n")
	c.Assert(len(text) < 8<<10, qt.IsTrue)

	for i := range 250 {
		files[fmt.Sprintf("a/c%03d.go", i)] = files["a/b00.go"]
	}
	view, _ = newView(t, files)
	text, err = ask(t, view, "go_symbol_references", map[string]any{"symbol": "F"})
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Contains, "F: 5602 lines in 281 Go files, with the declaration.\n")
	c.Assert(strings.HasSuffix(text, "\na/c193.go: 20 lines\n... and 56 Go files\n"), qt.IsTrue, qt.Commentf(text[len(text)-200:]))
}
