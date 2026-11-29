package watch

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

func TestGlobRangeSyntaxDoesNotRejectCharacterClassLiterals(t *testing.T) {
	for _, test := range []struct {
		name, pattern, path string
		valid               bool
	}{
		{"literal range inside class", "part.[{1..5}]", "part.1", true},
		{"numeric brace range", "{1..5}.go", "1.go", false},
		{"signed numeric brace range", "{-1..5}.go", "1.go", false},
		{"brace alternatives", "part.{one,two}", "part.one", true},
		{"parent component", "../part.go", "../part.go", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			expression, err := compileGlob(test.pattern)
			if !test.valid {
				c.Assert(err, qt.IsNotNil)
				return
			}
			c.Assert(err, qt.IsNil)
			c.Assert(expression.MatchString(test.path), qt.IsTrue)
		})
	}
}

func TestUTF8GlobsAndInventoryFiltersPreserveLiterals(t *testing.T) {
	c := qt.New(t)
	expression, err := compileGlob("café/日本?.go")
	c.Assert(err, qt.IsNil)
	c.Assert(expression.MatchString("café/日本語.go"), qt.IsTrue)
	c.Assert(expression.MatchString("cafe/日本語.go"), qt.IsFalse)
	root := t.TempDir()
	c.Assert(os.Mkdir(filepath.Join(root, "café"), 0o700), qt.IsNil)
	write(t, filepath.Join(root, "café", "ignored.go"), "package ignored\n")
	options := testOptions(root)
	options.Filters = []string{"-café"}
	snapshot, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(snapshot.Entries, qt.HasLen, 1)
}

func TestEmptyDirectoryReplacementChangesRevisionAndNotifies(t *testing.T) {
	c := qt.New(t)
	parent := t.TempDir()
	root := filepath.Join(parent, "root")
	directory := filepath.Join(root, "watched")
	c.Assert(os.MkdirAll(directory, 0o700), qt.IsNil)
	options := testOptions(root)
	before, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	unchanged, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(unchanged.Revision, qt.Equals, before.Revision)
	c.Assert(Diff(before, unchanged), qt.HasLen, 0)
	set, err := New(options)
	c.Assert(err, qt.IsNil)
	defer set.Close()
	c.Assert(set.Register("directory", json.RawMessage(`{"watchers":[{"globPattern":"watched"}]}`)), qt.IsNil)
	c.Assert(os.Rename(directory, filepath.Join(parent, "retired")), qt.IsNil)
	c.Assert(os.Mkdir(directory, 0o700), qt.IsNil)
	after, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(after.Revision, qt.Not(qt.Equals), before.Revision)
	want := []Event{{URI: PathURI(directory), Type: Changed}}
	c.Assert(Diff(before, after), qt.DeepEquals, want)
	var events []Event
	c.Assert(set.Poll(t.Context(), func(_ context.Context, changes []Event) error {
		events = append(events, changes...)
		return nil
	}), qt.IsNil)
	c.Assert(events, qt.DeepEquals, want)
	events = nil
	c.Assert(set.Poll(t.Context(), func(_ context.Context, changes []Event) error {
		events = append(events, changes...)
		return nil
	}), qt.IsNil)
	c.Assert(events, qt.HasLen, 0)
}

func TestIntermediateLinksRespectNestedCheckoutExclusions(t *testing.T) {
	for _, test := range []struct {
		name                    string
		configuration, excluded bool
	}{
		{"source alias excluded", false, true},
		{"configuration scope excluded", true, true},
		{"source alias allowed", false, false},
		{"configuration scope allowed", true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			root := t.TempDir()
			target := filepath.Join(root, "nested")
			c.Assert(os.Mkdir(target, 0o700), qt.IsNil)
			write(t, filepath.Join(target, "source.go"), "package target\n")
			// A relative intermediate link can be followed by os.Root while
			// remaining inside its broad authority, which must not bypass the
			// narrower nested-checkout exclusion.
			symlink(t, "nested", filepath.Join(root, "redirect"))
			selected := filepath.Join(root, "redirect", "source.go")
			options := testOptions(root)
			options.Filters = []string{"-redirect"}
			if test.excluded {
				options.ExcludedRoots = []string{target}
			}
			if test.configuration {
				options.Files = []string{selected}
			} else {
				alias := filepath.Join(root, "selected.go")
				symlink(t, selected, alias)
				selected = alias
			}
			snapshot, err := Scan(t.Context(), options)
			if test.excluded {
				_, leaked := snapshot.Entries[selected]
				c.Assert(err, qt.IsNotNil, qt.Commentf("excluded fingerprint present in successful snapshot: %v", leaked))
				assertCode(t, err, contract.CodePermissionDenied)
				return
			}
			c.Assert(err, qt.IsNil)
			_, found := snapshot.Entries[selected]
			c.Assert(found, qt.IsTrue)
		})
	}
}

func TestDirectoryIdentityIsStableAcrossChildAndTimestampChanges(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	directory := filepath.Join(root, "watched")
	c.Assert(os.Mkdir(directory, 0o700), qt.IsNil)
	options := testOptions(root)
	before, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	write(t, filepath.Join(directory, "new.go"), "package current\n")
	info, err := os.Stat(directory)
	c.Assert(err, qt.IsNil)
	modified := time.Now().Add(time.Hour)
	if !modified.After(info.ModTime()) {
		modified = info.ModTime().Add(time.Hour)
	}
	// Some filesystems lower birth time when atime/mtime predates creation.
	// Change ordinary timestamps after creation without requesting that change.
	c.Assert(os.Chtimes(directory, modified, modified), qt.IsNil)
	updated, err := os.Stat(directory)
	c.Assert(err, qt.IsNil)
	c.Assert(updated.ModTime().After(info.ModTime()), qt.IsTrue)
	after, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(after.Entries[directory].DirectoryIdentity, qt.Equals, before.Entries[directory].DirectoryIdentity)
}
