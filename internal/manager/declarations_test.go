package manager

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// A configuration file that a scan did not read has changed if its time has.
func TestConfigurationWithoutItsContent(t *testing.T) {
	c := qt.New(t)
	root := t.TempDir()
	file := filepath.Join(root, "env.conf")
	size := 2 << 20
	saved := time.Now().Add(-time.Hour).Truncate(time.Second)
	save := func(content string, at time.Time) watch.Snapshot {
		c.Assert(os.WriteFile(file, []byte(strings.Repeat(content, size)), 0o600), qt.IsNil)
		c.Assert(os.Chtimes(file, at, at), qt.IsNil)
		snapshot, err := watch.Scan(t.Context(), watch.Options{Roots: []string{root}, MaxFiles: 10, MaxBytes: 1 << 20, MaxRegistrations: 1})
		c.Assert(err, qt.IsNil)
		c.Assert(snapshot.Entries[file].NotRead(), qt.IsTrue)
		return snapshot
	}
	first := save("a", saved)
	c.Assert(configurationMatches([]string{file}, first, save("a", saved)), qt.IsTrue)
	c.Assert(configurationMatches([]string{file}, first, save("b", saved.Add(time.Minute))), qt.IsFalse)
}
