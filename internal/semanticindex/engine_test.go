package semanticindex

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestMetadataOutputBudgetAppliesToStreamCopy(t *testing.T) {
	output := limitedOutput{max: 8}
	source := struct{ io.Reader }{strings.NewReader("larger than the budget")}
	if _, err := io.Copy(&output, source); !errors.Is(err, ErrInputBudget) || !output.exceeded || output.buffer.Len() > 8 {
		t.Fatalf("stream copy returned %v, exceeded = %t, buffered bytes = %d", err, output.exceeded, output.buffer.Len())
	}
}

func TestPublishedSnapshotsShareIdenticalPackagesAndKeepOwnPositions(t *testing.T) {
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	index := New(Config{
		GoExecutable: goExe, BuildKey: "fixture",
		Environment: append(os.Environ(), "GOTOOLCHAIN=local", "GOENV=off", "GO111MODULE=on", "GOWORK=off",
			"GOFLAGS=-mod=readonly", "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "GOPROXY=off", "GOSUMDB=off"),
		Reuse: true, Layout: "postings",
	})
	base := "package fixture\nfunc Lookup() int { return 1 }\nfunc Use() int { return Lookup() }\n"
	edited := strings.Replace(base, "func Lookup", "\nfunc Lookup", 1)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	create := func() string {
		t.Helper()
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.test/fixture\n\ngo 1.26.11\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		writeIndexedFile(t, dir, base)
		return dir
	}

	left, err := index.Attach(ctx, "left", create(), []string{"fixture"})
	if err != nil {
		t.Fatal(err)
	}
	rightDir := create()
	right, err := index.Attach(ctx, "right", rightDir, []string{"fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if left.Work.TypeChecks != 1 || right.Work.Hits != 1 || right.Work.TypeChecks != 0 || right.Work.Parses != 0 {
		t.Fatalf("identical checkout did not reuse its single package: left=%+v right=%+v", left.Work, right.Work)
	}
	right.Tags[0] = "caller-modified"
	lookup := func(checkout string, generation uint64, body string, historical bool, line int) {
		t.Helper()
		got, err := index.Lookup(ctx, Query{Checkout: checkout, Generation: generation, Historical: historical,
			File: "fixture.go", Offset: strings.LastIndex(body, "Lookup")}, false)
		if err != nil {
			t.Fatal(err)
		}
		if got.Checkout != checkout || got.Generation != generation || got.Historical != historical ||
			len(got.Tags) != 1 || got.Tags[0] != "fixture" ||
			len(got.Locations) != 1 || got.Locations[0].File != "fixture.go" || got.Locations[0].StartLine != line {
			t.Fatalf("unexpected answer for checkout %s, want line %d: %+v", checkout, line, got)
		}
	}
	lookup("left", left.Generation, base, false, 1)
	lookup("right", right.Generation, base, false, 1)

	writeIndexedFile(t, rightDir, edited)
	updated, err := index.Update(ctx, "right", right.Generation, nil)
	if err != nil {
		t.Fatal(err)
	}
	lookup("right", updated.Generation, edited, false, 2)
	lookup("right", right.Generation, base, true, 1)
	lookup("left", left.Generation, base, false, 1)
	if _, err := index.Lookup(ctx, Query{Checkout: "right", Generation: right.Generation}, false); !errors.Is(err, ErrStaleGeneration) {
		t.Fatalf("superseded generation error = %v, want stale generation", err)
	}
	for _, publication := range []Publication{left, right, updated} {
		if err := index.Release(ctx, publication.Checkout, publication.Generation); err != nil {
			t.Fatal(err)
		}
	}
	if len(index.artifacts) != 0 || len(index.checkouts) != 0 {
		t.Fatal("releasing both checkouts left live artifacts")
	}
}

func TestReconcilePreservesArtifactReuseAndRejectsUnstableSuccessor(t *testing.T) {
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	engine := New(Config{GoExecutable: goExe, BuildKey: "fixture", Reuse: true, Layout: "postings",
		Environment: append(os.Environ(), "GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "GOFLAGS=-mod=readonly",
			"GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "GOPROXY=off", "GOSUMDB=off")})
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/update\n\ngo 1.26.11\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stable := filepath.Join(root, "stable")
	if err := os.Mkdir(stable, 0o700); err != nil {
		t.Fatal(err)
	}
	writeIndexedFile(t, stable, "package stable\nfunc Value() int { return 2 }\n")
	base := "package fixture\nimport \"example.test/update/stable\"\nfunc Lookup() int { return stable.Value() }\nfunc Use() int { return Lookup() }\n"
	writeIndexedFile(t, root, base)
	initial, err := engine.Attach(t.Context(), "root", root, nil)
	if err != nil || initial.Work.TypeChecks != 2 {
		t.Fatalf("initial attach got %d type checks and %v", initial.Work.TypeChecks, err)
	}
	query := Query{Checkout: "root", Generation: initial.Generation, File: "fixture.go", Offset: strings.LastIndex(base, "Lookup")}
	options := watch.Options{Roots: []string{root}, MaxFiles: 30, MaxBytes: 1 << 20, MaxRegistrations: 1}
	oldInputs, err := watch.Scan(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(base, "func Lookup", "\nfunc Lookup", 1)
	writeIndexedFile(t, root, edited)
	_, err = engine.Reconcile(t.Context(), "root", initial.Generation, watch.Snapshot{}, oldInputs, ExternalObservation{}, nil, func(ctx context.Context) error {
		current, err := watch.Scan(ctx, options)
		if err != nil {
			return err
		}
		if current.Revision != oldInputs.Revision {
			return ErrInputsChanged
		}
		return nil
	})
	if !errors.Is(err, ErrInputsChanged) {
		t.Fatalf("unobserved source edit returned %v", err)
	}
	newInputs, err := watch.Scan(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	editedQuery := Query{Checkout: "root", File: "fixture.go", Offset: strings.LastIndex(edited, "Lookup")}
	var candidate Result
	inspect := func(ctx context.Context, lookup SnapshotLookup) {
		t.Helper()
		var err error
		candidate, err = lookup(ctx, editedQuery, false)
		if err != nil || candidate.Checkout != "root" || len(candidate.Locations) != 1 || candidate.Locations[0].StartLine != 3 {
			t.Fatalf("unexpected private candidate: result=%+v, error=%v", candidate, err)
		}
	}
	editedFile := filepath.Join(root, "fixture.go")
	fileInfo, err := os.Stat(editedFile)
	if err != nil {
		t.Fatal(err)
	}
	validateEdited := func(ctx context.Context) error {
		current, err := watch.Scan(ctx, options)
		if err != nil {
			return err
		}
		if current.Revision != newInputs.Revision {
			return ErrInputsChanged
		}
		return nil
	}
	_, err = engine.Reconcile(t.Context(), "root", initial.Generation, watch.Snapshot{}, newInputs, ExternalObservation{}, func(ctx context.Context, lookup SnapshotLookup) {
		inspect(ctx, lookup)
		writeIndexedFile(t, root, strings.Replace(edited, "func Use", "func Run", 1))
		restoreModTime(t, editedFile, fileInfo.ModTime())
	}, validateEdited)
	if !errors.Is(err, ErrInputsChanged) || engine.number != initial.Generation || len(engine.artifacts) != 2 {
		t.Fatalf("failed validation changed live index: generation=%d, artifacts=%d, error=%v", engine.number, len(engine.artifacts), err)
	}
	editedQuery.Generation = candidate.Generation
	if _, err := engine.Lookup(t.Context(), editedQuery, false); !errors.Is(err, ErrStaleGeneration) {
		t.Fatalf("failed candidate is publicly accessible: %v", err)
	}
	prior, err := engine.Lookup(t.Context(), query, false)
	if err != nil || len(prior.Locations) != 1 || prior.Locations[0].StartLine != 2 {
		t.Fatalf("failed validation did not retain the owned predecessor: result=%+v, error=%v", prior, err)
	}
	writeIndexedFile(t, root, edited)
	newInputs, err = watch.Scan(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	updated, err := engine.Reconcile(t.Context(), "root", initial.Generation, watch.Snapshot{}, newInputs, ExternalObservation{}, inspect, validateEdited)
	if err != nil || updated.Work.Hits != 1 || updated.Work.TypeChecks != 1 || updated.Work.Parses != 1 {
		t.Fatalf("successor got work %+v and error %v", updated.Work, err)
	}
	if candidate.Generation != updated.Generation {
		t.Fatalf("candidate generation = %d, published generation = %d", candidate.Generation, updated.Generation)
	}
	query.Historical = true
	if _, err := engine.Lookup(t.Context(), query, false); !errors.Is(err, ErrStaleGeneration) {
		t.Fatalf("predecessor retained after successful transition: %v", err)
	}
	query.Historical, query.Generation, query.Offset = false, updated.Generation, strings.LastIndex(edited, "Lookup")
	next, err := engine.Lookup(t.Context(), query, false)
	if err != nil || len(next.Locations) != 1 || next.Locations[0].StartLine != 3 || len(engine.artifacts) != 2 {
		t.Fatalf("unexpected successor: result=%+v, artifacts=%d, error=%v", next, len(engine.artifacts), err)
	}
}

func TestObservedAttachReadsMissesAndUsesDigestsForHits(t *testing.T) {
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	engine := New(Config{GoExecutable: goExe, BuildKey: "fixture", Reuse: true, Layout: "postings",
		Environment: append(os.Environ(), "GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "GOFLAGS=-mod=readonly",
			"GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "GOPROXY=off", "GOSUMDB=off")})
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const declaration = "module example.test/observed\n\ngo 1.26.11\n"
	writeDeclarationFixture(t, root, "go.mod", declaration)
	const source = "package fixture\nfunc Lookup() int { return 1 }\nfunc Use() int { return Lookup() }\n"
	writeIndexedFile(t, root, source)
	inputs, err := watch.Scan(t.Context(), watch.Options{Roots: []string{root}, MaxFiles: 5, MaxBytes: 1 << 20, MaxRegistrations: 1})
	if err != nil {
		t.Fatal(err)
	}
	writeIndexedFile(t, root, strings.Replace(source, "return 1", "return 2", 1))
	_, err = engine.AttachObserved(t.Context(), "changed-miss", root, nil, inputs, false, Workspace{})
	if !errors.Is(err, ErrInputsChanged) {
		t.Fatalf("cache miss parsed input that differed from the observation: %v", err)
	}
	writeIndexedFile(t, root, source)
	cold, err := engine.AttachObserved(t.Context(), "cold", root, nil, inputs, false, Workspace{})
	if err != nil || cold.Work.TypeChecks != 1 || cold.Work.LogicalBytesRead != int64(len(source)+len(declaration)) {
		t.Fatalf("cache miss did not read and verify source bytes: work=%+v, error=%v", cold.Work, err)
	}
	warm, err := engine.AttachObserved(t.Context(), "warm", root, nil, inputs, false, Workspace{})
	if err != nil || warm.Work.Hits != 1 || warm.Work.TypeChecks != 0 || warm.Work.ObservedKeyBytes != int64(len(source)) || warm.Work.LogicalBytesRead != int64(len(declaration)) {
		t.Fatalf("cache hit reread selected source bytes: work=%+v, error=%v", warm.Work, err)
	}
}

func TestObservedAttachAndReconcileReadWorkspaceAlias(t *testing.T) {
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	index := New(Config{GoExecutable: goExe, BuildKey: "fixture", Reuse: true, Layout: "postings", Tests: true,
		MaxInputBytes: 64 << 20, MaxInputFiles: 5000,
		Environment: append(os.Environ(), "GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "GOFLAGS=-mod=readonly",
			"GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "GOPROXY=off", "GOSUMDB=off")})
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeDeclarationFixture(t, root, "go.mod", "module example.test/alias\n\ngo 1.26.11\n")
	writeIndexedFile(t, root, "package fixture\nfunc Lookup() int { return 7 }\n")
	// The referenced bytes are selected solely through the linked test file.
	const linked = "package fixture\nfunc Link() int { return Lookup() }\n"
	writeDeclarationFixture(t, root, "example.txt", linked)
	alias := filepath.Join(root, "example_test.go")
	if err := os.Symlink("example.txt", alias); err != nil {
		if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
			t.Skip("Windows symlink privilege is unavailable")
		}
		t.Fatal(err)
	}
	options := watch.Options{Roots: []string{root}, Filters: []string{"-example.txt"}, MaxFiles: 20, MaxBytes: 1 << 20, MaxRegistrations: 1}
	before, err := watch.Scan(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	if _, present := before.Entries[filepath.Join(root, "example.txt")]; present {
		t.Fatal("the fixture target must be selected only through the saved alias")
	}
	publication, err := index.AttachObserved(t.Context(), "root", root, nil, before, false, Workspace{})
	if err != nil {
		t.Fatal(err)
	}
	assertDefinition := func(generation uint64, text string) {
		t.Helper()
		result, err := index.Lookup(t.Context(), Query{Checkout: "root", Generation: generation,
			File: "example_test.go", Offset: strings.Index(text, "Lookup")}, false)
		if err != nil || len(result.Locations) != 1 || result.Locations[0].File != "fixture.go" {
			t.Fatalf("linked test definition = %+v, %v; want fixture.go", result, err)
		}
	}
	assertDefinition(publication.Generation, linked)

	edited := strings.Replace(linked, "func Link()", "\nfunc Link()", 1)
	writeDeclarationFixture(t, root, "example.txt", edited)
	after, err := watch.ScanReuse(t.Context(), options, before)
	if err != nil {
		t.Fatal(err)
	}
	updated, err := index.Reconcile(t.Context(), "root", publication.Generation, before, after, ExternalObservation{}, nil, func(context.Context) error {
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	assertDefinition(updated.Generation, edited)
}

func TestObservedWorkspaceReadsDeclarationsBelowAnAliasedBase(t *testing.T) {
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	index := New(Config{GoExecutable: goExe, BuildKey: "fixture", Reuse: true, Layout: "postings",
		MaxInputBytes: 16 << 20, MaxInputFiles: 500,
		Environment: append(os.Environ(), "GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "GOFLAGS=-mod=readonly",
			"GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "GOPROXY=off", "GOSUMDB=off")})
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	physical := filepath.Join(base, "real")
	root := filepath.Join(physical, "checkout")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(physical, alias); err != nil {
		if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(1314)) {
			t.Skip("Windows symlink privilege is unavailable")
		}
		t.Fatal(err)
	}
	writeDeclarationFixture(t, root, "go.mod", "module example.test/alias-base\n\ngo 1.26.11\n")
	writeIndexedFile(t, root, "package fixture\nfunc Lookup() int { return 7 }\n")
	// Go keeps an absolute use path as written and compares it against
	// the cleaned package pattern. Use native separators on Windows.
	writeDeclarationFixture(t, physical, "go.work", "go 1.26.11\n\nuse "+strconv.Quote(root)+"\n")
	writeDeclarationFixture(t, physical, "go.work.sum", "")
	workspace := filepath.Join(alias, "go.work")
	options := watch.Options{Roots: []string{root}, Files: []string{workspace, workspace + ".sum"},
		MaxFiles: 20, MaxBytes: 1 << 20, MaxRegistrations: 1}
	inputs, err := watch.Scan(t.Context(), options)
	if err != nil {
		t.Fatal(err)
	}
	publication, err := index.AttachObserved(t.Context(), "root", root, nil, inputs, false,
		Workspace{File: workspace, Declaration: workspace, ModuleRoots: []string{root}})
	if err != nil || publication.Work.TypeChecks != 1 {
		t.Fatalf("workspace attach through aliased configuration parent = %+v, %v", publication.Work, err)
	}
}

func writeIndexedFile(t *testing.T, root, source string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "fixture.go"), []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCancelledAttachLeavesTheOwnedBuilderAlone(t *testing.T) {
	index := New(Config{})
	if err := index.ownBuild(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer func() { <-index.buildSlot }()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan error, 1)
	go func() {
		_, err := index.Attach(ctx, "checkout", "", nil)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("attach error = %v, want context canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled attach waited for the current builder")
	}
	if len(index.buildSlot) != 1 {
		t.Fatal("cancelled attach released another caller's builder slot")
	}
}
