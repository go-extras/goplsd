package manager

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestConfigurationMatchesFilesAndTrees(t *testing.T) {
	c := qt.New(t)
	root := filepath.Clean(t.TempDir())
	goMod := filepath.Join(root, "go.mod")
	vendor := filepath.Join(root, "vendor")
	dependency := filepath.Join(vendor, "example.com", "dependency.go")
	source := filepath.Join(root, "main.go")
	digest := func(value string) [sha256.Size]byte { return sha256.Sum256([]byte(value)) }
	previous := watch.Snapshot{Entries: map[string]watch.Fingerprint{
		goMod:      {Mode: 0o600, Digest: digest("module example.com/fixture")},
		vendor:     {Mode: os.ModeDir | 0o700, DirectoryIdentity: "vendor"},
		dependency: {Mode: 0o600, Digest: digest("before")},
		source:     {Mode: 0o600, Digest: digest("source before")},
	}}
	current := watch.Snapshot{Entries: map[string]watch.Fingerprint{
		goMod:      previous.Entries[goMod],
		vendor:     previous.Entries[vendor],
		dependency: previous.Entries[dependency],
		source:     {Mode: 0o600, Digest: digest("source after")},
	}}
	c.Assert(configurationMatches([]string{goMod, vendor}, previous, current), qt.IsTrue)

	current.Entries[dependency] = watch.Fingerprint{Mode: 0o600, Digest: digest("after")}
	c.Assert(configurationMatches([]string{goMod, vendor}, previous, current), qt.IsFalse)
	current.Entries[dependency] = previous.Entries[dependency]
	current.Entries[goMod] = watch.Fingerprint{Mode: 0o600, Digest: digest("module example.com/changed")}
	c.Assert(configurationMatches([]string{goMod, vendor}, previous, current), qt.IsFalse)
	current.Entries[goMod] = previous.Entries[goMod]
	current.Entries[filepath.Join(vendor, "new.go")] = watch.Fingerprint{Mode: 0o600, Digest: digest("new")}
	c.Assert(configurationMatches([]string{goMod, vendor}, previous, current), qt.IsFalse)
}
