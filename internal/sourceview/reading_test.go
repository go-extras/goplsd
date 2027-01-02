package sourceview_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/sourceview"
)

// readingView returns a project and a function that asks for the source of a
// name there.
func readingView(t *testing.T) (root string, source func(ctx context.Context, name string) (string, error)) {
	t.Helper()
	view, root := newView(t, map[string]string{
		"go.mod":   "module example.com/app\n",
		"a/a.go":   "package a\n\nfunc First() {}\n",
		"a/b.go":   "package a\n\nfunc Second() {}\n",
		"b/b.go":   "package b\n\nfunc Third() {}\n",
		"b/bad.go": "package b\n\nfunc Bad( {\n",
	})
	return root, func(ctx context.Context, name string) (string, error) {
		data, err := json.Marshal(map[string]any{"symbols": []string{name}})
		if err != nil {
			return "", err
		}
		answer, err := view.Call(ctx, "go_symbol_source", data)
		return answer.Text, err
	}
}

// The questions of a request read each file once. The next request reads it
// again.
func TestQuestionsShareTheirFiles(t *testing.T) {
	c := qt.New(t)
	root, source := readingView(t)
	ctx, end := sourceview.WithReading(t.Context())
	t.Cleanup(end)
	text, err := source(ctx, "First")
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Contains, "func First() {}")

	c.Assert(os.WriteFile(filepath.Join(root, "a", "b.go"), []byte("package a\n\nfunc Changed() {}\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "a", "new.go"), []byte("package a\n\nfunc New() {}\n"), 0o600), qt.IsNil)
	c.Assert(os.Remove(filepath.Join(root, "b", "b.go")), qt.IsNil)
	inner, endInner := sourceview.WithReading(ctx) // the same one
	for _, name := range []string{"Second", "Third"} {
		text, err = source(inner, name)
		c.Assert(err, qt.IsNil)
		c.Assert(text, qt.Contains, "func "+name+"() {}")
	}
	endInner()
	text, err = source(ctx, "New")
	c.Assert(err, qt.IsNil)
	c.Assert(text, qt.Contains, "Not found")
	end()

	for _, ended := range []context.Context{ctx, t.Context()} { // An answer after the end does not share.
		text, err = source(ended, "Changed")
		c.Assert(err, qt.IsNil)
		c.Assert(text, qt.Contains, "func Changed() {}")
		text, err = source(ended, "Third")
		c.Assert(err, qt.IsNil)
		c.Assert(text, qt.Contains, "Not found")
	}
}

// One question without time must not take the files from the others.
func TestAQuestionWithoutTimeInAReading(t *testing.T) {
	c := qt.New(t)
	_, source := readingView(t)
	ctx, end := sourceview.WithReading(t.Context())
	defer end()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err := source(canceled, "First")
	c.Assert(err, qt.ErrorIs, context.Canceled)
	var group sync.WaitGroup
	for _, name := range []string{"First", "Second", "Third", "First"} {
		group.Go(func() {
			text, err := source(ctx, name)
			c.Check(err, qt.IsNil)
			c.Check(text, qt.Contains, "func "+name+"() {}")
		})
		group.Go(func() {
			_, err := source(canceled, name)
			c.Check(err, qt.IsNotNil)
		})
	}
	group.Wait()
}

// Keep directory filters and separate checkouts apart, even for the same
// module and the same request.
func TestReadingScopes(t *testing.T) {
	c := qt.New(t)
	makeView := func(name string) *sourceview.View {
		view, _ := newView(t, map[string]string{
			"go.mod":   "module example.com/app\n",
			"one/a.go": "package one\nfunc Visible" + name + "() {}\n",
			"two/b.go": "package two\nfunc VisibleToBoth() {}\n",
		})
		return view
	}
	first, second := makeView("Here"), makeView("There")
	ctx, end := sourceview.WithReading(t.Context())
	defer end()
	search := func(v *sourceview.View) string {
		answer, err := v.Call(ctx, "go_search", json.RawMessage(`{"query":"Visible"}`))
		c.Assert(err, qt.IsNil)
		return answer.Text
	}
	_, err := first.Call(ctx, sourceview.ReadAhead, nil)
	c.Assert(err, qt.IsNil)
	c.Assert(search(first), qt.Contains, "VisibleHere")
	text := search(second)
	c.Assert(text, qt.Contains, "VisibleThere")
	c.Assert(text, qt.Not(qt.Contains), "VisibleHere")
	filtered := *first
	filtered.Filters = []string{"-one"}
	text = search(&filtered)
	c.Assert(text, qt.Contains, "VisibleToBoth")
	c.Assert(text, qt.Not(qt.Contains), "VisibleHere")
}
