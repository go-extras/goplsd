package watch_test

import (
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/watch"
)

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	c := qt.New(t)
	for name, text := range files {
		target := filepath.Join(root, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(target), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(target, []byte(text), 0o600), qt.IsNil)
	}
}

func embedOptions(t *testing.T, root string) watch.Options {
	t.Helper()
	options, err := watch.Pin(watch.Options{Roots: []string{root}, MaxFiles: 1000, MaxBytes: 1 << 20, MaxRegistrations: 8})
	qt.New(t).Assert(err, qt.IsNil)
	return options
}

func TestEmbeddedInputChangedFollowsEmbedPatterns(t *testing.T) {
	base := map[string]string{
		"pkg/pkg.go":          "package pkg\n\nimport \"embed\"\n\n//go:embed wasm/webp.wasm\nvar webp []byte\n\n//go:embed static \"my file.txt\" all:hidden\nvar assets embed.FS\n",
		"pkg/other.go":        "package pkg\n",
		"pkg/cr.go":           "package pkg\n\nimport _ \"embed\"\n\r//go:embed cr.txt\nvar cr string\n",
		"pkg/inline.go":       "package pkg\n\nimport _ \"embed\"\n\nvar inline = 1 //go:embed inline.txt\n",
		"pkg/block.go":        "package pkg\n\nimport _ \"embed\"\n\n/*\n//go:embed block.txt\n*/\nvar block string\n",
		"pkg/_ignored.go":     "package pkg\n\nimport _ \"embed\"\n\n//go:embed docs.txt\nvar docs string\n",
		"pkg/README.md":       "readme\n",
		"pkg/wasm/notes.txt":  "notes\n",
		"pkg/static/site.css": "body {}\n",
		"pkg/hidden/keep.txt": "keep\n",
		"docs/guide.md":       "guide\n",
	}
	for _, test := range []struct {
		name    string
		initial map[string]string
		write   map[string]string
		remove  []string
		want    bool
	}{
		{name: "selected file created", write: map[string]string{"pkg/wasm/webp.wasm": "asm"}, want: true},
		{name: "selected file deleted", initial: map[string]string{"pkg/wasm/webp.wasm": "asm"}, remove: []string{"pkg/wasm/webp.wasm"}, want: true},
		{name: "selected file changed", initial: map[string]string{"pkg/wasm/webp.wasm": "asm"}, write: map[string]string{"pkg/wasm/webp.wasm": "asm v2"}, want: true},
		{name: "quoted pattern", write: map[string]string{"pkg/my file.txt": "spaced"}, want: true},
		{name: "file below an embedded directory", write: map[string]string{"pkg/static/css/site.css": "a {}\n"}, want: true},
		{name: "hidden file below an all: directory", write: map[string]string{"pkg/hidden/.keep": ""}, want: true},
		{name: "directive after a carriage return", write: map[string]string{"pkg/cr.txt": "cr"}, want: true},
		{name: "directive after code on its line", write: map[string]string{"pkg/inline.txt": "inline"}, want: true},
		{name: "directive inside a block comment", write: map[string]string{"pkg/block.txt": "block"}, want: false},
		{name: "unselected sibling", write: map[string]string{"pkg/wasm/other.wasm": "asm"}, want: false},
		{name: "unselected package file", write: map[string]string{"pkg/README.md": "changed readme\n"}, want: false},
		{name: "hidden file below an embedded directory", write: map[string]string{"pkg/static/.DS_Store": "finder"}, want: false},
		{name: "pattern of an ignored Go file", write: map[string]string{"pkg/docs.txt": "docs"}, want: false},
		{name: "Go source", write: map[string]string{"pkg/other.go": "package pkg\n\nfunc Other() {}\n"}, want: false},
		{name: "file outside every package", write: map[string]string{"docs/guide.md": "changed guide\n"}, want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			root := t.TempDir()
			writeTree(t, root, base)
			writeTree(t, root, test.initial)
			options := embedOptions(t, root)
			before, err := watch.Scan(t.Context(), options)
			c.Assert(err, qt.IsNil)
			writeTree(t, root, test.write)
			for _, name := range test.remove {
				c.Assert(os.Remove(filepath.Join(root, filepath.FromSlash(name))), qt.IsNil)
			}
			after, err := watch.Scan(t.Context(), options)
			c.Assert(err, qt.IsNil)
			c.Assert(after.Revision, qt.Not(qt.Equals), before.Revision)
			c.Assert(watch.EmbeddedInputChanged(t.Context(), options, before, after), qt.Equals, test.want)
		})
	}
}

// When the patterns cannot be read with certainty, every changed path below
// the source's directory counts as selected.
func TestEmbeddedInputChangedIsConservative(t *testing.T) {
	for _, test := range []struct {
		name, source, write string
		// stale rewrites the source after the second observation.
		stale, want bool
	}{
		{name: "unparsable directive", source: "package pkg\n\nimport _ \"embed\"\n\n//go:embed \"unterminated\nvar data string\n", write: "pkg/any/file.txt", want: true},
		{name: "unparsable directive outside its directory", source: "package pkg\n\nimport _ \"embed\"\n\n//go:embed \"unterminated\nvar data string\n", write: "docs/file.txt", want: false},
		{name: "source changed after the observation", source: "package pkg\n\nimport _ \"embed\"\n\n//go:embed data.txt\nvar data string\n", stale: true, write: "pkg/notes.txt", want: true},
		{name: "source unchanged after the observation", source: "package pkg\n\nimport _ \"embed\"\n\n//go:embed data.txt\nvar data string\n", write: "pkg/notes.txt", want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			root := t.TempDir()
			writeTree(t, root, map[string]string{"pkg/pkg.go": test.source, "docs/index.md": "docs\n"})
			options := embedOptions(t, root)
			before, err := watch.Scan(t.Context(), options)
			c.Assert(err, qt.IsNil)
			writeTree(t, root, map[string]string{test.write: "new"})
			after, err := watch.Scan(t.Context(), options)
			c.Assert(err, qt.IsNil)
			if test.stale {
				writeTree(t, root, map[string]string{"pkg/pkg.go": test.source + "\n//go:embed notes.txt\nvar notes string\n"})
			}
			c.Assert(watch.EmbeddedInputChanged(t.Context(), options, before, after), qt.Equals, test.want)
		})
	}
}
