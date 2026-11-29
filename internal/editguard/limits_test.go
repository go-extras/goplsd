package editguard

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/watch"
)

func TestPreparedArgumentsRespectTheFinalByteLimit(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	root := reviewRoot(t)
	path := filepath.Join(root, "a.go")
	write(t, path, "package p\n")
	policy := policyFor(t, root)
	uri := watch.PathURI(path)
	input, err := json.Marshal(map[string]any{"location": map[string]string{"uri": strings.Replace(uri, "file:///", "file://", 1)}})
	c.Assert(err, qt.IsNil)
	want, err := json.Marshal(map[string]any{"location": map[string]string{"uri": uri}})
	c.Assert(err, qt.IsNil)
	// The native-compatible URI gains a slash during canonicalization on
	// every platform, without requiring Windows symlink privileges.
	c.Assert(input, qt.HasLen, len(want)-1)
	for _, test := range []struct {
		name  string
		limit int
		valid bool
	}{
		{"exact prepared size", len(want), true},
		{"one byte above limit", len(want) - 1, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			bounded := policy
			bounded.MaxBytes = test.limit
			prepared, err := PrepareArguments(bounded, "go_references", json.RawMessage(input))
			if test.valid {
				c.Assert(err, qt.IsNil)
				c.Assert(string(prepared), qt.Equals, string(want))
			} else {
				assertCode(t, err, contract.CodeResourceExhausted)
				c.Assert(prepared, qt.IsNil)
			}
		})
	}
}

func TestCapturedReplacementRootKeepsItsOwnPhysicalIdentity(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	base := reviewRoot(t)
	root, external := filepath.Join(base, "checkout"), filepath.Join(base, "dependency")
	for _, directory := range []string{root, external} {
		c.Assert(os.Mkdir(directory, 0o700), qt.IsNil)
		write(t, filepath.Join(directory, "a.go"), "package p\n")
	}
	linked := filepath.Join(root, "linked")
	requireSymlink(t, external, linked)
	policy := policyFor(t, root, linked)
	for _, test := range []struct {
		name, path, canonical string
	}{
		{"checkout read", filepath.Join(root, "a.go"), filepath.Join(root, "a.go")},
		{"replacement read", filepath.Join(linked, "a.go"), filepath.Join(external, "a.go")},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			// Exercise repeated map iteration: an exact captured root must
			// retain its identity regardless of ancestor iteration order.
			for range 64 {
				prepared, err := PrepareArguments(policy, "go_file_context", map[string]string{"file": test.path})
				c.Assert(err, qt.IsNil)
				var result map[string]string
				c.Assert(json.Unmarshal(prepared, &result), qt.IsNil)
				c.Assert(result["file"], qt.Equals, test.canonical)
			}
		})
	}
	_, err := PrepareArguments(policy, "go_rename_symbol", map[string]string{"file": filepath.Join(linked, "a.go")})
	assertCode(t, err, contract.CodePermissionDenied)
}
