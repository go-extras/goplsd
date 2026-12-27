package sourceview_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/sourceview"
)

type savedTree struct {
	t       *testing.T
	digests sourceview.Digests
	reads   []string
}

func (s *savedTree) scan(root string) {
	s.digests = make(sourceview.Digests)
	c := qt.New(s.t)
	c.Assert(filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		// #nosec G304 G122 -- the test owns this directory.
		content, err := os.ReadFile(path)
		s.digests[path] = sha256.Sum256(content)
		return err
	}), qt.IsNil)
}

func (s *savedTree) read(_ context.Context, paths []string, visit func(string, []byte)) error {
	s.reads = paths
	for _, path := range paths {
		// #nosec G304 -- the test owns this directory.
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		visit(path, content)
	}
	return nil
}

func builds(t *testing.T) (*sourceview.View, *savedTree, string) {
	t.Helper()
	view, root := newView(t, map[string]string{
		"go.mod":                 "module example.com/app\n",
		"watch/watch.go":         "package watch\n\n// Source is a source.\ntype Source struct{}\n\nfunc Open() *Source { return open() }\n",
		"watch/watch_linux.go":   "package watch\n\nfunc open() *Source { return nil }\n",
		"watch/watch_darwin.go":  "package watch\n\ntype darwinSource struct{ Source }\n\nfunc open() *Source { return &darwinSource{}.Source }\n",
		"watch/watch_windows.go": "package watch\n\nfunc open() *Source { return limit() }\n",
		"watch/limit.go":         "//go:build windows && !chosen\n\npackage watch\n\nfunc limit() *Source { return nil }\n",
		"watch/tools.go":         "//go:build ignore\n\npackage main\n",
		"cmd/main_test.go":       "//go:build integration\n\npackage main\n\nimport \"example.com/app/watch\"\n\nfunc TestOpen() { watch.Open() }\n\nfunc assist() {}\n",
		"cmd/user.go":            "package main\n\nimport \"example.com/app/watch\"\n\nvar source = watch.Open()\n",
		"cmd/other_darwin.go":    "package main\n\n// Open has the same name only.\nfunc Open() {}\n",
		"cmd/never.go":           "//go:build linux && !linux\n\npackage main\n",
		"nested/go.mod":          "module example.com/nested\n",
		"nested/a_darwin.go":     "package nested\n\ntype darwinNested int\n",
		"testdata/a_darwin.go":   "package testdata\n\ntype darwinTestdata int\n",
	})
	tree := &savedTree{t: t}
	tree.scan(root)
	return view, tree, root
}

func TestSupplementForFilesOutsideTheBuild(t *testing.T) {
	c := qt.New(t)
	view, tree, root := builds(t)
	files, err := view.LeftOut(t.Context(), tree.digests, tree.read, nil)
	c.Assert(err, qt.IsNil)
	in := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	paths := "Paths are relative to " + filepath.ToSlash(root) + "\n"
	nested := "The project does not include these modules of the checkout. Set dir to ask about one of them:\n\t" + in("nested") + "\n"
	refused := sourceview.Outcome{Failed: true}
	const noTests = "Of the files outside this build, _test.go files with matches are left out. Set include_tests to search them.\n"
	nothing := sourceview.Outcome{Texts: []string{"No symbols found.\n"}}
	for _, test := range []struct {
		name      string
		tool      string
		arguments map[string]any
		outcome   sourceview.Outcome
		want      string
	}{{
		name: "workspace", tool: "go_workspace",
		want: "The project is loaded for linux/amd64. This build leaves out 7 Go files:\n" +
			"\t2 selected with GOOS=darwin\n\t1 that no known platform or tag selects\n\t1 selected with -tags=chosen,ignore\n" +
			"\t1 selected with -tags=chosen,integration\n\t1 selected with GOOS=windows\n\t1 selected with GOOS=windows -tags=\n" +
			"go_search also finds declarations in these files.\n" + nested,
	}, {
		name: "match", tool: "go_search", arguments: map[string]any{"query": "darwin"}, outcome: nothing,
		want: "Matches in files that the build for linux/amd64 leaves out, found by name only. " + paths +
			"\tdarwinSource (struct) watch/watch_darwin.go:3, selected with GOOS=darwin\n",
	}, {
		name: "match for the only name", tool: "go_search", arguments: map[string]any{"query": "darwinSource|"}, outcome: nothing,
		want: "Matches in files that the build for linux/amd64 leaves out, found by name only. " + paths +
			"\tdarwinSource (struct) watch/watch_darwin.go:3, selected with GOOS=darwin\n",
	}, {
		name: "match for one of two names", tool: "go_search", arguments: map[string]any{"query": "darwinSource|absent"},
		outcome: sourceview.Outcome{Texts: []string{"darwinSource: No symbols found.\nabsent: No symbols found.\n"}},
		want: "darwinSource: Matches in files that the build for linux/amd64 leaves out, found by name only. " + paths +
			"\tdarwinSource (struct) watch/watch_darwin.go:3, selected with GOOS=darwin\n" +
			"absent: The 7 Go files that the build for linux/amd64 leaves out have no match either.\n" + "No other module of the checkout has absent.\n",
	}, {
		name: "match for the only missing name", tool: "go_search", arguments: map[string]any{"query": "darwinSource|absent"},
		outcome: sourceview.Outcome{Texts: []string{"darwinSource: No symbols found.\nabsent: Symbols that contain the query\n"}},
		want: "darwinSource: Matches in files that the build for linux/amd64 leaves out, found by name only. " + paths +
			"\tdarwinSource (struct) watch/watch_darwin.go:3, selected with GOOS=darwin\n",
	}, {
		name: "references of a symbol that only another build has", tool: "go_symbol_references", arguments: map[string]any{"symbol": "watch.darwinSource"},
		outcome: sourceview.Outcome{Failed: true, Texts: []string{"no symbol watch.darwinSource in the workspace"}},
		want: "The build for linux/amd64 leaves out `" + in("watch/watch_darwin.go") + "`. It is selected with GOOS=darwin.\n" +
			"These files mention `darwinSource`, found by name only. " + paths + "\twatch/watch_darwin.go: lines 3, 5 (selected with GOOS=darwin)\n",
	}, {
		name: "callers of a symbol that only other builds have", tool: "go_call_hierarchy", arguments: map[string]any{"symbol": "limit"},
		outcome: sourceview.Outcome{Failed: true, Texts: []string{"no symbol limit in the workspace"}},
		want: "The build for linux/amd64 leaves out `" + in("watch/limit.go") + "`. It is selected with GOOS=windows -tags=.\n" +
			"These files mention `limit`, found by name only. " + paths + "\twatch/limit.go: line 5 (selected with GOOS=windows -tags=)\n" +
			"\twatch/watch_windows.go: line 3 (selected with GOOS=windows)\n",
	}, {
		name: "symbol in several files outside the build", tool: "go_symbol_references", arguments: map[string]any{"symbol": "watch.open"},
		outcome: sourceview.Outcome{Failed: true, Texts: []string{"no symbol watch.open in the workspace"}},
		want: "The build for linux/amd64 leaves out `" + in("watch/watch_darwin.go") + "`. It is selected with GOOS=darwin.\n" +
			"These files mention `open`, found by name only. " + paths + "\twatch/watch.go: line 6\n" +
			"\twatch/watch_darwin.go: line 5 (selected with GOOS=darwin)\n\twatch/watch_linux.go: line 3\n" +
			"\twatch/watch_windows.go: line 3 (selected with GOOS=windows)\n",
	}, {
		name: "references of several symbols", tool: "go_symbol_references", arguments: map[string]any{"symbol": `watch.darwinSource\|watch.Open|watch.absent`},
		outcome: sourceview.Outcome{Texts: []string{"watch.darwinSource: no symbol watch.darwinSource in the workspace\nwatch.Open: References: 1 in 1 files\nwatch.absent: no symbol watch.absent in the workspace\n"}},
		want: "watch.darwinSource: The build for linux/amd64 leaves out `" + in("watch/watch_darwin.go") + "`. It is selected with GOOS=darwin.\n" +
			"These files mention `darwinSource`, found by name only. " + paths + "\twatch/watch_darwin.go: lines 3, 5 (selected with GOOS=darwin)\n" +
			"watch.Open: The build for linux/amd64 also leaves out these files. They mention `Open`, found by name only. " + paths +
			"\tcmd/main_test.go: line 7 (selected with -tags=chosen,integration)\n" + "watch.absent: The package \"example.com/app/watch\" declares no symbol \"absent\".\nIt declares: Open, Source, open.\nNo other module of the checkout has watch.absent.\n",
	}, {
		name: "references of several symbols that the engine knows", tool: "go_symbol_references", arguments: map[string]any{"symbol": "watch.Open|user"},
		outcome: sourceview.Outcome{Texts: []string{"watch.Open: The object has 1 references.\nReference 1", "user: The object has 1 references.\nReference 1\n"}},
		want: "watch.Open: The build for linux/amd64 also leaves out these files. They mention `Open`, found by name only. " + paths +
			"\tcmd/main_test.go: line 7 (selected with -tags=chosen,integration)\n",
	}, {
		name: "references of a known and an unknown symbol", tool: "go_symbol_references", arguments: map[string]any{"symbol": "watch.open|watch.absent"},
		outcome: sourceview.Outcome{Texts: []string{"watch.open: References: 1 in 1 files", "watch.absent: no symbol watch.absent in the workspace\n"}},
		want: "watch.open: The build for linux/amd64 also leaves out these files. They mention `open`, found by name only. " + paths +
			"\twatch/watch_darwin.go: line 5 (selected with GOOS=darwin)\n" +
			"\twatch/watch_windows.go: line 3 (selected with GOOS=windows)\n" + "watch.absent: The package \"example.com/app/watch\" declares no symbol \"absent\".\nIt declares: Open, Source, open.\nNo other module of the checkout has watch.absent.\n",
	}, {
		name: "references that failed for another reason", tool: "go_symbol_references", arguments: map[string]any{"symbol": "watch.darwinSource"},
		outcome: sourceview.Outcome{Failed: true, Texts: []string{"context canceled"}},
	}, {
		name: "references of a symbol in no build", tool: "go_symbol_references", arguments: map[string]any{"symbol": "watch.absent"},
		outcome: sourceview.Outcome{Failed: true, Texts: []string{"no symbol watch.absent in the workspace"}},
		want:    "The package \"example.com/app/watch\" declares no symbol \"absent\".\nIt declares: Open, Source, open.\nNo other module of the checkout has watch.absent.\n",
	}, {
		name: "no match at all", tool: "go_search", arguments: map[string]any{"query": "absent"}, outcome: nothing,
		want: "The 7 Go files that the build for linux/amd64 leaves out have no match either.\n" + "No other module of the checkout has absent.\n",
	}, {
		name: "no other match", tool: "go_search", arguments: map[string]any{"query": "absent"},
	}, {
		name: "match in a test only", tool: "go_search", arguments: map[string]any{"query": "assist"}, want: noTests,
	}, {
		name: "match in a test and elsewhere", tool: "go_search", arguments: map[string]any{"query": "open"},
		want: "Matches in files that the build for linux/amd64 leaves out, found by name only. " + paths +
			"\tOpen (function) cmd/other_darwin.go:4, selected with GOOS=darwin\n" +
			"\topen (function) watch/watch_darwin.go:5, selected with GOOS=darwin\n" +
			"\topen (function) watch/watch_windows.go:3, selected with GOOS=windows\n" + noTests,
	}, {
		name: "only match", tool: "go_search", arguments: map[string]any{"query": "assist"}, outcome: nothing,
		want: "Matches in files that the build for linux/amd64 leaves out, found by name only. " + paths +
			"\tassist (function) cmd/main_test.go:9, selected with -tags=chosen,integration\n",
	}, {
		name: "test on request", tool: "go_search", arguments: map[string]any{"query": "assist", "include_tests": true},
		want: "Matches in files that the build for linux/amd64 leaves out, found by name only. " + paths +
			"\tassist (function) cmd/main_test.go:9, selected with -tags=chosen,integration\n",
	}, {
		name: "package", tool: "go_package_api", arguments: map[string]any{"packagePaths": []string{"example.com/app/watch", "fmt"}},
		outcome: sourceview.Outcome{Texts: []string{"\"example.com/app/watch\" (package watch)\n", "\"fmt\" (package fmt)\n"}},
		want: "The build for linux/amd64 leaves out these files of the package. " + paths +
			"\twatch/limit.go, selected with GOOS=windows -tags=\n\twatch/tools.go, selected with -tags=chosen,ignore\n" +
			"\twatch/watch_darwin.go, selected with GOOS=darwin\n\twatch/watch_windows.go, selected with GOOS=windows\n",
	}, {
		name: "references", tool: "go_symbol_references", arguments: map[string]any{"file": in("watch/watch.go"), "symbol": "Open"},
		want: "The build for linux/amd64 also leaves out these files. They mention `Open`, found by name only. " + paths +
			"\tcmd/main_test.go: line 7 (selected with -tags=chosen,integration)\n",
	}, {
		name: "references of a symbol of another package", tool: "go_symbol_references", arguments: map[string]any{"file": in("cmd/user.go"), "symbol": "watch.Open"},
		want: "The build for linux/amd64 also leaves out these files. They mention `Open`, found by name only. " + paths +
			"\tcmd/main_test.go: line 7 (selected with -tags=chosen,integration)\n",
	}, {
		name: "references without a file", tool: "go_symbol_references", arguments: map[string]any{"symbol": "watch.Open"},
		want: "The build for linux/amd64 also leaves out these files. They mention `Open`, found by name only. " + paths +
			"\tcmd/main_test.go: line 7 (selected with -tags=chosen,integration)\n",
	}, {
		name: "callers without a file", tool: "go_call_hierarchy", arguments: map[string]any{"symbol": "open"},
		want: "The build for linux/amd64 also leaves out these files. They mention `open`, found by name only. " + paths +
			"\twatch/watch_darwin.go: line 5 (selected with GOOS=darwin)\n" +
			"\twatch/watch_windows.go: line 3 (selected with GOOS=windows)\n",
	}, {
		name: "callers in tests", tool: "go_call_hierarchy", arguments: map[string]any{"symbol": "watch.Open", "include_tests": true},
		want: "The build for linux/amd64 also leaves out these files. They mention `Open`, found by name only. " + paths +
			"\tcmd/main_test.go: line 7 (selected with -tags=chosen,integration)\n",
	}, {
		name: "callers without tests", tool: "go_call_hierarchy", arguments: map[string]any{"symbol": "example.com/app/watch.Open"},
	}, {
		name: "callees", tool: "go_call_hierarchy", arguments: map[string]any{"symbol": "open", "direction": "callees"},
	}, {
		name: "call path", tool: "go_call_hierarchy", arguments: map[string]any{"symbol": "open", "from": "watch.Open"},
	}, {
		name: "callees in a left out file", tool: "go_call_hierarchy", outcome: refused,
		arguments: map[string]any{"file": in("watch/limit.go"), "symbol": "limit", "direction": "callees"},
		want: "The build for linux/amd64 leaves out `" + in("watch/limit.go") + "`. It is selected with GOOS=windows -tags=.\n" +
			"These files mention `limit`, found by name only. " + paths +
			"\twatch/limit.go: line 5 (selected with GOOS=windows -tags=)\n\twatch/watch_windows.go: line 3 (selected with GOOS=windows)\n",
	}, {
		name: "callees without tests", tool: "go_call_hierarchy", outcome: refused,
		arguments: map[string]any{"file": in("cmd/other_darwin.go"), "symbol": "Open", "direction": "callees"},
		want: "The build for linux/amd64 leaves out `" + in("cmd/other_darwin.go") + "`. It is selected with GOOS=darwin.\n" +
			"These files mention `Open`, found by name only. " + paths +
			"\tcmd/other_darwin.go: line 4 (selected with GOOS=darwin)\n\tcmd/user.go: line 5\n",
	}, {
		name: "call path from a left out file", tool: "go_call_hierarchy", outcome: refused,
		arguments: map[string]any{"symbol": "watch.Open", "from": "TestOpen", "from_file": in("cmd/main_test.go")},
		want: "The build for linux/amd64 leaves out `" + in("cmd/main_test.go") + "`. It is selected with -tags=chosen,integration.\n" +
			"These files mention `TestOpen`, found by name only. " + paths + "\tcmd/main_test.go: line 7 (selected with -tags=chosen,integration)\n",
	}, {
		name: "references of a left out symbol", tool: "go_symbol_references", outcome: refused,
		arguments: map[string]any{"file": in("watch/watch_windows.go"), "symbol": "open"},
		want: "The build for linux/amd64 leaves out `" + in("watch/watch_windows.go") + "`. It is selected with GOOS=windows.\n" +
			"These files mention `open`, found by name only. " + paths + "\twatch/watch.go: line 6\n" +
			"\twatch/watch_darwin.go: line 5 (selected with GOOS=darwin)\n\twatch/watch_linux.go: line 3\n" +
			"\twatch/watch_windows.go: line 3 (selected with GOOS=windows)\n",
	}, {
		name: "references of left out symbols", tool: "go_symbol_references", outcome: refused,
		arguments: map[string]any{"file": in("watch/watch_darwin.go"), "symbol": "darwinSource|open"},
		want: "The build for linux/amd64 leaves out `" + in("watch/watch_darwin.go") + "`. It is selected with GOOS=darwin.\n" +
			"darwinSource: These files mention `darwinSource`, found by name only. " + paths + "\twatch/watch_darwin.go: lines 3, 5 (selected with GOOS=darwin)\n" +
			"open: These files mention `open`, found by name only. " + paths + "\twatch/watch.go: line 6\n" +
			"\twatch/watch_darwin.go: line 5 (selected with GOOS=darwin)\n\twatch/watch_linux.go: line 3\n" +
			"\twatch/watch_windows.go: line 3 (selected with GOOS=windows)\n",
	}, {
		name: "references of one symbol in the form for several", tool: "go_symbol_references", arguments: map[string]any{"symbol": "watch.Open| watch.Open|"},
		outcome: sourceview.Outcome{Texts: []string{"References: 1 in 1 files"}},
		want: "The build for linux/amd64 also leaves out these files. They mention `Open`, found by name only. " + paths +
			"\tcmd/main_test.go: line 7 (selected with -tags=chosen,integration)\n",
	}, {
		name: "references of more symbols than the engine takes", tool: "go_symbol_references", outcome: refused,
		arguments: map[string]any{"file": in("watch/watch_darwin.go"), "symbol": "^|a1|a2|a3|a4|a5|a6|a7|a8|a9|darwinSource"},
		want:      "The build for linux/amd64 leaves out `" + in("watch/watch_darwin.go") + "`. It is selected with GOOS=darwin.\n",
	}, {
		name: "rename", tool: "go_rename_symbol", arguments: map[string]any{"file": in("watch/watch.go"), "symbol": "Source", "new_name": "Origin"},
		want: "INCOMPLETE: the build for linux/amd64 leaves out these files, so the edits do not cover them. They mention `Source`, found by name only. " + paths +
			"\twatch/limit.go: line 5 (selected with GOOS=windows -tags=)\n" +
			"\twatch/watch_darwin.go: lines 3, 5 (selected with GOOS=darwin)\n" +
			"\twatch/watch_windows.go: line 3 (selected with GOOS=windows)\n",
	}, {
		name: "diagnostics", tool: "go_diagnostics", outcome: refused, arguments: map[string]any{"files": []string{in("watch/watch.go"), in("cmd/main_test.go"), in("watch/watch_darwin.go")}},
		want: "The build for linux/amd64 leaves out `" + in("cmd/main_test.go") + "`. It is selected with -tags=chosen,integration.\n" +
			"To check it, run `go vet -tags=chosen,integration .` in `" + in("cmd") + "`.\n" +
			"The build for linux/amd64 leaves out `" + in("watch/watch_darwin.go") + "`. It is selected with GOOS=darwin.\n" +
			"To check it, run `GOOS=darwin go vet .` in `" + in("watch") + "`.\n" +
			"Repeat the call without such files for the diagnostics of the others.\n",
	}, {
		name: "diagnostics of the workspace", tool: "go_diagnostics",
	}, {
		name: "context of a file in the build", tool: "go_file_context", outcome: refused, arguments: map[string]any{"file": in("watch/watch.go")},
	}} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			arguments, err := json.Marshal(test.arguments)
			c.Assert(err, qt.IsNil)
			got, err := files.Supplement(t.Context(), tree.read, test.tool, arguments, test.outcome)
			c.Assert(err, qt.IsNil)
			c.Assert(got.Text, qt.Equals, test.want)
			c.Assert(got.Partial, qt.IsNil)
		})
	}

	arguments, err := json.Marshal(map[string]any{"file": in("watch/watch_windows.go")})
	c.Assert(err, qt.IsNil)
	got, err := files.Supplement(t.Context(), tree.read, "go_file_context", arguments, sourceview.Outcome{Failed: true})
	c.Assert(err, qt.IsNil)
	c.Assert(got.Text, qt.Equals, "")
	c.Assert(got.Partial.Text, qt.Contains, "It is selected with GOOS=windows.\nThe answer below is for that build.\n")
	c.Assert(got.Partial.Text, qt.Contains, "type Source struct{}")
	c.Assert(got.Partial.CanMiss, qt.Not(qt.Equals), "")
}

func TestSupplementKeepsWhatItHasAtTheDeadline(t *testing.T) {
	c := qt.New(t)
	view, tree, root := builds(t)
	files, err := view.LeftOut(t.Context(), tree.digests, tree.read, nil)
	c.Assert(err, qt.IsNil)
	outcome := sourceview.Outcome{Texts: []string{"watch.Open: References: 1 in 1 files\nwatch.Source: References: 1 in 1 files\nuser: References: 1 in 1 files\n"}}
	ask := func(reads int) (sourceview.Supplement, error) {
		read := func(ctx context.Context, paths []string, visit func(string, []byte)) error {
			if reads--; reads < 0 {
				return context.DeadlineExceeded
			}
			return tree.read(ctx, paths, visit)
		}
		return files.Supplement(t.Context(), read, "go_symbol_references", json.RawMessage(`{"symbol":"watch.Open|watch.Source|user"}`), outcome)
	}
	_, err = ask(0)
	c.Assert(err, qt.ErrorIs, context.DeadlineExceeded)
	reads := 1
	got, err := ask(reads)
	for ; err != nil; got, err = ask(reads) {
		c.Assert(err, qt.ErrorIs, context.DeadlineExceeded)
		reads++
	}
	c.Assert(got.Text, qt.Equals, "watch.Open: The build for linux/amd64 also leaves out these files. They mention `Open`, found by name only. Paths are relative to "+filepath.ToSlash(root)+
		"\n\tcmd/main_test.go: line 7 (selected with -tags=chosen,integration)\n"+
		"INCOMPLETE: the files outside the build were not checked for watch.Source, user.\n")
}

func TestLeftOutReadsOnlyChangedFiles(t *testing.T) {
	c := qt.New(t)
	view, tree, root := builds(t)
	files, err := view.LeftOut(t.Context(), tree.digests, tree.read, nil)
	c.Assert(err, qt.IsNil)
	c.Assert(tree.reads, qt.HasLen, 10)
	changed := filepath.Join(root, "watch", "limit.go")
	c.Assert(os.WriteFile(changed, []byte("package watch\n\nfunc limit() *Source { return nil }\n"), 0o600), qt.IsNil)
	tree.scan(root)
	files, err = view.LeftOut(t.Context(), tree.digests, tree.read, files)
	c.Assert(err, qt.IsNil)
	c.Assert(tree.reads, qt.DeepEquals, []string{changed})
	got, err := files.Supplement(t.Context(), tree.read, "go_search", json.RawMessage(`{"query":"limit"}`), sourceview.Outcome{})
	c.Assert(err, qt.IsNil)
	c.Assert(got.Text, qt.Equals, "")
}
