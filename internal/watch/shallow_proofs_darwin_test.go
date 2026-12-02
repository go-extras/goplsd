package watch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestSharedShallowProofAdmission(t *testing.T) {
	var pool SharedShallowProofs
	directories := []reuseShallowRoot{
		{bulkID: [32]byte{1}, membership: shallowDirectoryState{1}},
		{bulkID: [32]byte{2}, membership: shallowDirectoryState{1}},
	}
	producer := pool.start(directories)
	defer producer.finish()
	consumer := pool.start(directories)
	defer consumer.finish()

	var late shallowProofScan
	if !producer.check(t.Context(), 0, func() bool {
		late = pool.start(directories)
		return true
	}) {
		t.Fatal("producer did not verify")
	}
	defer late.finish()

	unexpected := func() bool {
		t.Error("matching earlier participant should share the completed proof")
		return false
	}
	if !consumer.check(t.Context(), 0, unexpected) {
		t.Fatal("eligible participant did not reuse")
	}
	if late.check(t.Context(), 0, func() bool { return false }) {
		t.Fatal("late participant accepted a pre-admission proof")
	}
	if consumer.check(t.Context(), 1, func() bool { return false }) {
		t.Fatal("different selection accepted a proof")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if consumer.check(ctx, 0, unexpected) {
		t.Fatal("canceled participant received proof")
	}
}

func TestSharedShallowProofRetainsOnlySuccessfulOverlap(t *testing.T) {
	var pool SharedShallowProofs
	directories := []reuseShallowRoot{{bulkID: [32]byte{1}, membership: shallowDirectoryState{1}}}
	reader := pool.start(directories)
	writer := pool.start(directories)
	ctx, cancel := context.WithCancel(t.Context())
	if !writer.check(ctx, 0, func() bool {
		cancel()
		return true
	}) {
		t.Fatal("native result was lost")
	}
	if reader.check(t.Context(), 0, func() bool { return false }) {
		t.Fatal("another scan consumed the canceled producer's result")
	}
	if !writer.check(t.Context(), 0, func() bool { return true }) {
		t.Fatal("successful proof was lost")
	}
	writer.finish()
	if !reader.check(t.Context(), 0, func() bool { return false }) {
		t.Fatal("completed producer left while an eligible reader was active")
	}
	reader.finish()
	if pool.active != 0 || pool.ready != nil {
		t.Fatal("proofs must not survive the last scan in a cohort")
	}
}

func TestSharedShallowProofLateScanSeesEqualStatEdit(t *testing.T) {
	directory := parallelReuseTempDir(t)
	root, err := os.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	})
	if !shallowDirectoryFilesystem(root) {
		t.Skip("filesystem is not APFS")
	}
	for i := range minimumParallelReuseEntries {
		write(t, filepath.Join(directory, fmt.Sprintf("file-%03d.go", i)), "package a\n")
	}
	var pool SharedShallowProofs
	options, err := Pin((Options{
		ShallowRoots: []string{directory}, MaxFiles: 512, MaxBytes: 1 << 20, MaxRegistrations: 1,
	}).WithSharedShallowProofs(&pool))
	if err != nil {
		t.Fatal(err)
	}
	initial, err := Scan(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	seed, reused, err := reuseUnchangedSnapshot(t.Context(), options, initial)
	if err != nil || !reused {
		t.Fatalf("seed fast proof: reused=%v, err=%v", reused, err)
	}

	manifest := seed.reuseTree
	group := manifest.bulkShallow[directory]
	if manifest.shallow[group].membership == (shallowDirectoryState{}) {
		t.Fatal("test requires qualified shallow membership")
	}
	active := pool.start(manifest.shallow)
	defer active.finish()
	if _, ok, err := reuseUnchangedSnapshot(t.Context(), options, seed); err != nil || !ok {
		t.Fatalf("overlapping producer: reused=%v, err=%v", ok, err)
	}
	if len(pool.ready) != 1 {
		t.Fatalf("expected one successful APFS proof, got %d", len(pool.ready))
	}

	path := filepath.Join(directory, "file-000.go")
	modified := seed.Entries[path].Modified
	write(t, path, "package b\n")
	if err := os.Chtimes(path, modified, modified); err != nil {
		t.Fatal(err)
	}
	score, err := ScanReuse(t.Context(), options, seed)
	if err != nil || score.Revision == seed.Revision {
		t.Fatalf("late observation missed the equal-size, equal-mtime edit: err=%v", err)
	}
}

func TestSharedShallowProofMatchesAcrossIndependentManifests(t *testing.T) {
	root := parallelReuseTempDir(t)
	other := filepath.Join(root, "other")
	directory := filepath.Join(root, "target")
	for _, path := range []string{directory, other} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	dir, err := os.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := dir.Close(); err != nil {
			t.Error(err)
		}
	})
	if !shallowDirectoryFilesystem(dir) {
		t.Skip("filesystem is not APFS")
	}
	for i := range minimumParallelReuseEntries {
		write(t, filepath.Join(directory, fmt.Sprintf("file-%03d.go", i)), "package a\n")
	}
	write(t, filepath.Join(other, "extra.go"), "package b\n")
	var pool SharedShallowProofs
	options := (Options{MaxFiles: 512, MaxBytes: 1 << 20, MaxRegistrations: 1}).WithSharedShallowProofs(&pool)
	type witness struct {
		options  Options
		snapshot Snapshot
	}
	build := func(roots ...string) witness {
		opts := options
		opts.ShallowRoots = roots
		pinned, err := Pin(opts)
		if err != nil {
			t.Fatal(err)
		}
		initial, err := Scan(t.Context(), pinned)
		if err != nil {
			t.Fatal(err)
		}
		snapshot, reused, err := reuseUnchangedSnapshot(t.Context(), pinned, initial)
		if err != nil || !reused {
			t.Fatalf("seed fast proof: reused=%v, err=%v", reused, err)
		}
		return witness{pinned, snapshot}
	}
	first, second := build(directory), build(directory, other)
	if first.snapshot.Revision == second.snapshot.Revision {
		t.Fatal("test requires distinct observations")
	}
	manifest := second.snapshot.reuseTree
	reader := pool.start(manifest.shallow)
	defer reader.finish()
	if _, ok, err := reuseUnchangedSnapshot(t.Context(), first.options, first.snapshot); err != nil || !ok {
		t.Fatalf("validate real producer: reused=%v, err=%v", ok, err)
	}
	group := manifest.bulkShallow[directory]
	if !reader.check(t.Context(), group, func() bool { return false }) {
		t.Fatal("no proof shared between independently built shallow scopes")
	}
}

func TestSharedShallowProofRepairChangesSelectionID(t *testing.T) {
	root := parallelReuseTempDir(t)
	directory := filepath.Join(root, ".git", "generated")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	dir, err := os.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := dir.Close(); err != nil {
			t.Error(err)
		}
	})
	if !shallowDirectoryFilesystem(dir) {
		t.Skip("filesystem is not APFS")
	}
	for i := range minimumParallelReuseEntries {
		write(t, filepath.Join(directory, fmt.Sprintf("file-%03d.go", i)), "package a\n")
	}
	var pool SharedShallowProofs
	options, err := Pin((Options{
		Roots: []string{root}, ShallowRoots: []string{directory}, MaxFiles: 512, MaxBytes: 1 << 20, MaxRegistrations: 1,
	}).WithSharedShallowProofs(&pool))
	if err != nil {
		t.Fatal(err)
	}
	initial, err := Scan(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	seed, reused, err := reuseUnchangedSnapshot(t.Context(), options, initial)
	if err != nil || !reused {
		t.Fatalf("seed fast proof: reused=%v, err=%v", reused, err)
	}
	group, selected := seed.reuseTree.bulkShallow[directory]
	if !selected {
		t.Fatal("test requires a separately scanned bulk directory inside the checkout")
	}
	path := filepath.Join(directory, "file-000.go")
	modified := seed.Entries[path].Modified
	write(t, path, "package b\n")
	if err := os.Chtimes(path, modified, modified); err != nil {
		t.Fatal(err)
	}
	oldReader := pool.start(seed.reuseTree.shallow)
	defer oldReader.finish()
	next, repaired, err := reuseOneChangedSource(t.Context(), options, seed)
	if err != nil || !repaired {
		t.Fatalf("expected a compact source repair: repaired=%v, err=%v", repaired, err)
	}
	if next.Revision == seed.Revision || next.reuseTree.shallow[group].bulkID == seed.reuseTree.shallow[group].bulkID {
		t.Fatal("repair retained a fingerprint or selection identity for the old content")
	}
	if oldReader.check(t.Context(), group, func() bool { return false }) {
		t.Fatal("older evidence accepted the repaired scope's result")
	}
}
