//go:build linux || darwin

package watch

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"
)

// keepRacy dates files an hour ahead. Reuse accepts a file whose size and
// modification time match once that time is older than sourceModTimeCutoff,
// as Git does for racily clean index entries, so a same-size write that
// restores the time is caught only while the file is younger than that. A
// runner slower than the cutoff would otherwise age a fixture out of the
// window.
func keepRacy(t *testing.T, paths ...string) {
	t.Helper()
	future := time.Now().Add(time.Hour)
	for _, path := range paths {
		if err := os.Chtimes(path, future, future); err != nil {
			t.Fatal(err)
		}
	}
}

func parallelReuseTempDir(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestParallelReuseHashesFilesWithoutSafeIdentity(t *testing.T) {
	if !parallelReuseSupported() {
		t.Skip("parallel validation is unavailable")
	}
	c := qt.New(t)
	root := parallelReuseTempDir(t)
	const content = "package fixture\n"
	for i := range minimumParallelReuseEntries {
		c.Assert(os.WriteFile(filepath.Join(root, fmt.Sprintf("file-%03d.go", i)), []byte(content), 0o600), qt.IsNil)
	}
	selected := filepath.Join(root, "file-000.go")
	keepRacy(t, selected)
	options, err := Pin(Options{Roots: []string{root}, MaxFiles: minimumParallelReuseEntries + 8, MaxBytes: 1 << 20, MaxRegistrations: 1})
	c.Assert(err, qt.IsNil)
	baseline, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	baseline.Entries = maps.Clone(baseline.Entries)
	for path, entry := range baseline.Entries {
		if entry.Mode.IsRegular() {
			entry.ReuseIdentity = [reuseIdentitySize]byte{}
			baseline.Entries[path] = entry
		}
	}
	baseline.reuseTree = buildReuseManifest(options, baseline, slices.Sorted(maps.Keys(baseline.Entries)))
	c.Assert(baseline.reuseTree, qt.IsNotNil)

	current, reused, err := reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Assert(reused, qt.IsTrue)
	c.Check(current.HashedBytes, qt.Equals, baseline.Bytes)
	c.Check(current.ReusedBytes, qt.Equals, int64(0))

	info, err := os.Stat(selected)
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(selected, []byte("package changed\n"), info.Mode()), qt.IsNil)
	c.Assert(os.Chtimes(selected, time.Now(), info.ModTime()), qt.IsNil)
	_, reused, err = reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Check(reused, qt.IsFalse)
}

func TestParallelReuseRejectsFilesystemChanges(t *testing.T) {
	if !parallelReuseSupported() {
		t.Skip("parallel validation is unavailable")
	}
	c := qt.New(t)
	root := parallelReuseTempDir(t)
	if !contentReuseFilesystem(root) {
		t.Skip("temporary filesystem does not expose safe change identities")
	}
	const files = minimumParallelReuseEntries
	for i := range files {
		path := filepath.Join(root, fmt.Sprintf("file-%03d.go", i))
		c.Assert(os.WriteFile(path, []byte("package fixture\n"), 0o600), qt.IsNil)
	}
	c.Assert(os.Mkdir(filepath.Join(root, "nested"), 0o700), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "nested", "child.go"), []byte("package nested\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "nested.go"), []byte("package fixture\n"), 0o600), qt.IsNil)
	options, err := Pin(Options{Roots: []string{root}, MaxFiles: files + 8, MaxBytes: 1 << 20, MaxRegistrations: 1})
	c.Assert(err, qt.IsNil)
	baseline, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)

	current, reused, err := reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Assert(reused, qt.IsTrue)
	c.Check(current.Revision, qt.Equals, baseline.Revision)
	c.Check(current.HashedBytes, qt.Equals, int64(0))
	c.Check(current.ReusedBytes, qt.Equals, baseline.Bytes)
	// #nosec G304 -- Opens a fixed file in this test's owned temporary tree.
	file, err := os.Open(filepath.Join(root, "file-002.go"))
	c.Assert(err, qt.IsNil)
	c.Assert(file.Close(), qt.IsNil)
	_, reused, err = reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Check(reused, qt.IsTrue)

	selected := filepath.Join(root, "file-000.go")
	keepRacy(t, selected)
	baseline, err = Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	info, err := os.Stat(selected)
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(selected, []byte("package changed\n"), info.Mode()), qt.IsNil)
	c.Assert(os.Chtimes(selected, time.Now(), info.ModTime()), qt.IsNil)
	_, reused, err = reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Check(reused, qt.IsFalse)

	c.Assert(os.WriteFile(selected, []byte("package fixture\n"), info.Mode()), qt.IsNil)
	keepRacy(t, selected)
	baseline, err = Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	temporary := filepath.Join(root, "replacement.go")
	c.Assert(os.WriteFile(temporary, []byte("package changed\n"), info.Mode()), qt.IsNil)
	c.Assert(os.Chtimes(temporary, time.Now(), baseline.Entries[selected].Modified), qt.IsNil)
	c.Assert(os.Rename(temporary, selected), qt.IsNil)
	_, reused, err = reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Check(reused, qt.IsFalse)

	c.Assert(os.WriteFile(selected, []byte("package fixture\n"), info.Mode()), qt.IsNil)
	baseline, err = Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	// #nosec G302 -- The broader mode is the mutation this owned fixture must detect.
	c.Assert(os.Chmod(selected, 0o640), qt.IsNil)
	_, reused, err = reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Check(reused, qt.IsFalse)
	c.Assert(os.Chmod(selected, info.Mode()), qt.IsNil)

	baseline, err = Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(os.Remove(filepath.Join(root, "file-003.go")), qt.IsNil)
	_, reused, err = reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Check(reused, qt.IsFalse)
	c.Assert(os.WriteFile(filepath.Join(root, "file-003.go"), []byte("package fixture\n"), 0o600), qt.IsNil)

	baseline, err = Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "added.go"), []byte("package fixture\n"), 0o600), qt.IsNil)
	_, reused, err = reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Check(reused, qt.IsFalse)
	c.Assert(os.Remove(filepath.Join(root, "added.go")), qt.IsNil)

	baseline, err = Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	external := t.TempDir()
	linked := filepath.Join(external, "linked.go")
	c.Assert(os.Link(filepath.Join(root, "file-004.go"), linked), qt.IsNil)
	keepRacy(t, linked)
	baseline, err = Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	linkedInfo, err := os.Stat(linked)
	c.Assert(err, qt.IsNil)
	c.Assert(os.WriteFile(linked, []byte("package changed\n"), linkedInfo.Mode()), qt.IsNil)
	c.Assert(os.Chtimes(linked, time.Now(), linkedInfo.ModTime()), qt.IsNil)
	_, reused, err = reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Check(reused, qt.IsFalse)

	mappedPath := filepath.Join(root, "file-005.go")
	keepRacy(t, mappedPath)
	baseline, err = Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	mappedInfo, err := os.Stat(mappedPath)
	c.Assert(err, qt.IsNil)
	// #nosec G304 -- Opens a fixed file in this test's owned temporary tree.
	mappedFile, err := os.OpenFile(mappedPath, os.O_RDWR, 0)
	c.Assert(err, qt.IsNil)
	mapped, err := unix.Mmap(int(mappedFile.Fd()), 0, int(mappedInfo.Size()), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	c.Assert(err, qt.IsNil)
	copy(mapped, []byte("package changed\n"))
	c.Assert(unix.Msync(mapped, unix.MS_SYNC), qt.IsNil)
	c.Assert(unix.Munmap(mapped), qt.IsNil)
	c.Assert(mappedFile.Close(), qt.IsNil)
	c.Assert(os.Chtimes(mappedPath, time.Now(), mappedInfo.ModTime()), qt.IsNil)
	_, reused, err = reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Check(reused, qt.IsFalse)

	baseline, err = Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	c.Assert(os.Rename(filepath.Join(root, "file-001.go"), filepath.Join(root, "renamed.go")), qt.IsNil)
	_, reused, err = reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Check(reused, qt.IsFalse)

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	_, reused, err = reuseUnchangedSnapshot(cancelled, options, baseline)
	c.Assert(err, qt.IsNotNil)
	c.Check(reused, qt.IsFalse)
}

func TestParallelReuseFailsClosedForAliasesAndFilters(t *testing.T) {
	if !parallelReuseSupported() {
		t.Skip("parallel validation is unavailable")
	}
	c := qt.New(t)
	root := parallelReuseTempDir(t)
	if !contentReuseFilesystem(root) {
		t.Skip("temporary filesystem does not expose safe change identities")
	}
	for i := range minimumParallelReuseEntries {
		c.Assert(os.WriteFile(filepath.Join(root, fmt.Sprintf("file-%03d.go", i)), []byte("package fixture\n"), 0o600), qt.IsNil)
	}
	options, err := Pin(Options{Roots: []string{root}, MaxFiles: minimumParallelReuseEntries + 8, MaxBytes: 1 << 20, MaxRegistrations: 1})
	c.Assert(err, qt.IsNil)
	baseline, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	limitedFiles := options
	limitedFiles.MaxFiles = len(baseline.Entries) - 1
	_, reused, err := reuseUnchangedSnapshot(t.Context(), limitedFiles, baseline)
	c.Assert(err, qt.IsNil)
	c.Check(reused, qt.IsFalse)
	limitedBytes := options
	limitedBytes.MaxBytes = baseline.Bytes - 1
	_, reused, err = reuseUnchangedSnapshot(t.Context(), limitedBytes, baseline)
	c.Assert(err, qt.IsNil)
	c.Check(reused, qt.IsFalse)

	filtered := options
	filtered.Filters = []string{"-file-000.go"}
	_, reused, err = reuseUnchangedSnapshot(t.Context(), filtered, baseline)
	c.Assert(err, qt.IsNil)
	c.Check(reused, qt.IsFalse)

	baseline.HasAliases = true
	_, reused, err = reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Check(reused, qt.IsFalse)
}

func TestParallelReuseSupportsExternalInputForest(t *testing.T) {
	if !parallelReuseSupported() {
		t.Skip("parallel validation is unavailable")
	}
	c := qt.New(t)
	base := parallelReuseTempDir(t)
	if !contentReuseFilesystem(base) {
		t.Skip("temporary filesystem does not expose safe change identities")
	}
	deep := filepath.Join(base, "deep")
	shallow := filepath.Join(base, "shallow")
	configuration := filepath.Join(base, "configuration")
	candidateWithGo := filepath.Join(base, "candidates", "with-go")
	candidateWithoutGo := filepath.Join(base, "candidates", "without-go")
	for _, directory := range []string{deep, shallow, configuration, candidateWithGo, candidateWithoutGo, filepath.Join(shallow, "ignored-directory")} {
		c.Assert(os.MkdirAll(directory, 0o700), qt.IsNil)
	}
	for i := range minimumParallelReuseEntries {
		c.Assert(os.WriteFile(filepath.Join(deep, fmt.Sprintf("file-%03d.go", i)), []byte("package deep\n"), 0o600), qt.IsNil)
	}
	c.Assert(os.WriteFile(filepath.Join(shallow, "selected.go"), []byte("package shallow\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(shallow, "data.txt"), []byte("data\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(shallow, "_ignored.go"), []byte("package ignored\n"), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(filepath.Join(candidateWithGo, "candidate.go"), []byte("package candidate\n"), 0o600), qt.IsNil)
	missingConfiguration := filepath.Join(configuration, "generated.cfg")
	options, err := Pin(Options{
		Roots: []string{deep}, ShallowRoots: []string{shallow}, Files: []string{missingConfiguration},
		GoCandidates: []string{candidateWithGo, candidateWithoutGo}, MaxFiles: 1024, MaxBytes: 4 << 20, MaxRegistrations: 1,
	})
	c.Assert(err, qt.IsNil)
	baseline, err := Scan(t.Context(), options)
	c.Assert(err, qt.IsNil)
	baseline.reuseTree = nil
	baseline = PrepareReuse(options, baseline)
	c.Assert(baseline.reuseTree, qt.IsNotNil)

	_, reused, err := reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Check(reused, qt.IsTrue)

	newDirectory := filepath.Join(shallow, "another-directory")
	c.Assert(os.Mkdir(newDirectory, 0o700), qt.IsNil)
	_, reused, err = reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Check(reused, qt.IsTrue)
	c.Assert(os.Remove(newDirectory), qt.IsNil)

	newShallowFile := filepath.Join(shallow, "new.go")
	c.Assert(os.WriteFile(newShallowFile, []byte("package shallow\n"), 0o600), qt.IsNil)
	_, reused, err = reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Check(reused, qt.IsFalse)
	c.Assert(os.Remove(newShallowFile), qt.IsNil)

	c.Assert(os.WriteFile(missingConfiguration, []byte("enabled=true\n"), 0o600), qt.IsNil)
	_, reused, err = reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Check(reused, qt.IsFalse)
	c.Assert(os.Remove(missingConfiguration), qt.IsNil)

	newCandidate := filepath.Join(candidateWithoutGo, "new.go")
	c.Assert(os.WriteFile(newCandidate, []byte("package candidate\n"), 0o600), qt.IsNil)
	_, reused, err = reuseUnchangedSnapshot(t.Context(), options, baseline)
	c.Assert(err, qt.IsNil)
	c.Check(reused, qt.IsFalse)
}
