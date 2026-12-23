package sourceview_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/sourceview"
)

// The view is linux/amd64 with the tag "chosen".
func TestSettingOfALeftOutFile(t *testing.T) {
	for _, test := range []struct {
		name, file, constraint, want string
	}{
		{name: "tag", file: "a.go", constraint: "integration", want: "selected with -tags=chosen,integration"},
		{name: "without a tag", file: "a.go", constraint: "!chosen", want: "selected with -tags="},
		{name: "system by name", file: "a_darwin.go", constraint: "chosen", want: "selected with GOOS=darwin"},
		{name: "architecture and tag", file: "a.go", constraint: "arm64 && integration", want: "selected with GOARCH=arm64 -tags=chosen,integration"},
		{name: "architecture by name and tag", file: "a_arm64.go", constraint: "integration", want: "selected with GOARCH=arm64 -tags=chosen,integration"},
		{name: "system and tag", file: "a.go", constraint: "windows && !chosen", want: "selected with GOOS=windows -tags="},
		{name: "system, architecture and tag", file: "a_windows.go", constraint: "arm64 && integration", want: "selected with GOOS=windows GOARCH=arm64 -tags=chosen,integration"},
		{name: "not unix", file: "a.go", constraint: "!unix", want: "selected with GOOS=windows"},
		{name: "never", file: "a.go", constraint: "integration && !integration", want: "not selected by any known platform or tag"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			view, root := newView(t, map[string]string{
				"go.mod": "module example.com/app\n", "p.go": "package app\n",
				test.file: "//go:build " + test.constraint + "\n\npackage app\n\nfunc Hidden() {}\n",
			})
			tree := &savedTree{t: t}
			tree.scan(root)
			files, err := view.LeftOut(t.Context(), tree.digests, tree.read, nil)
			c.Assert(err, qt.IsNil)
			c.Assert(files.Complete(), qt.IsTrue)
			got, err := files.Supplement(t.Context(), tree.read, "go_search", json.RawMessage(`{"query":"Hidden"}`), sourceview.Outcome{})
			c.Assert(err, qt.IsNil)
			c.Assert(got.Text, qt.Contains, "\tHidden (function) "+test.file+":5, "+test.want+"\n")
		})
	}
}

// The advice has to work if GOFLAGS sets the tag that the file does not want.
func TestCheckOfALeftOutFileClearsTheTags(t *testing.T) {
	c := qt.New(t)
	_, tree, root := builds(t)
	view, _ := newView(t, nil)
	view.Root, view.Modules[0].Directory = root, root
	files, err := view.LeftOut(t.Context(), tree.digests, tree.read, nil)
	c.Assert(err, qt.IsNil)
	got, err := files.Supplement(t.Context(), tree.read, "go_diagnostics", json.RawMessage(`{"files":["watch/limit.go"]}`), sourceview.Outcome{Failed: true})
	c.Assert(err, qt.IsNil)
	c.Assert(got.Text, qt.Contains, "`GOOS=windows go vet -tags= .`")
}

// A search for the setting stops with the call, and the next call continues.
func TestInterruptedClassificationContinues(t *testing.T) {
	c := qt.New(t)
	view, tree, root := builds(t)
	ctx, cancel := context.WithCancel(t.Context())
	stopped := filepath.Join(root, "watch", "limit.go")
	files, err := view.LeftOut(ctx, tree.digests, func(ctx context.Context, paths []string, visit func(string, []byte)) error {
		if err := tree.read(ctx, paths, func(path string, content []byte) {
			if path == stopped {
				cancel()
			}
			if path <= stopped {
				visit(path, content)
			}
		}); err != nil {
			return err
		}
		return ctx.Err()
	}, nil)
	c.Assert(err, qt.ErrorIs, context.Canceled)
	c.Assert(files.Complete(), qt.IsFalse)
	all := len(tree.reads)
	files, err = view.LeftOut(t.Context(), tree.digests, tree.read, files)
	c.Assert(err, qt.IsNil)
	c.Assert(files.Complete(), qt.IsTrue)
	c.Assert(tree.reads[0], qt.Equals, stopped)
	c.Assert(len(tree.reads) < all, qt.IsTrue)
}

// A file that could not be read is no proof that a name does not exist.
func TestUnreadFileIsReadAgain(t *testing.T) {
	c := qt.New(t)
	view, root := newView(t, map[string]string{
		"go.mod": "module example.com/app\n", "store/a.go": "package store\n", "store/b.go": "package store\n\nfunc Existing() {}\n",
	})
	tree := &savedTree{t: t}
	tree.scan(root)
	skipped := filepath.Join(root, "store", "b.go")
	skip := func(ctx context.Context, paths []string, visit func(string, []byte)) error {
		return tree.read(ctx, paths, func(path string, content []byte) {
			if path != skipped {
				visit(path, content)
			}
		})
	}
	ask := func(files *sourceview.LeftOut, read sourceview.Read) string {
		got, err := files.Supplement(t.Context(), read, "go_symbol_references", json.RawMessage(`{"file":"store/a.go","symbol":"Missing"}`), sourceview.Outcome{Failed: true})
		c.Assert(err, qt.IsNil)
		return got.Text
	}
	files, err := view.LeftOut(t.Context(), tree.digests, skip, nil)
	c.Assert(err, qt.IsNil)
	c.Assert(files.Complete(), qt.IsFalse)
	c.Assert(ask(files, tree.read), qt.Equals, "")
	files, err = view.LeftOut(t.Context(), tree.digests, tree.read, files)
	c.Assert(err, qt.IsNil)
	c.Assert(tree.reads, qt.DeepEquals, []string{skipped})
	c.Assert(files.Complete(), qt.IsTrue)
	c.Assert(ask(files, skip), qt.Equals, "")
	c.Assert(strings.HasPrefix(ask(files, tree.read), "The package \"example.com/app/store\" declares no symbol \"Missing\"."), qt.IsTrue)
}
