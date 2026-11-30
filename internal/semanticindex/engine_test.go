package semanticindex

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
