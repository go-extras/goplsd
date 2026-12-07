package semanticindex

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/pprof"
	"slices"
	"strings"
	"testing"
	"time"
)

// Go lists the dependencies of a main package with a profile once more, as
// "lib [example.test/chain/cmd]", when it builds more than one main package.
// Indexing those variants checked unsafe as an ordinary package and keyed
// the profiled program's references to the variant's objects.
func TestProfiledMainPackageDoesNotSplitItsDependencies(t *testing.T) {
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	const libSource = "package lib\n\nimport \"unsafe\"\n\nfunc Size() uintptr { var x int; _ = (*int)(unsafe.Pointer(&x)); return unsafe.Sizeof(x) }\n"
	// Go reads the profile when it compiles the profiled program's
	// dependencies for their export data, so it must be a valid one.
	var profile bytes.Buffer
	if err := pprof.StartCPUProfile(&profile); err != nil {
		t.Fatal(err)
	}
	pprof.StopCPUProfile()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"go.mod":          "module example.test/chain\n\ngo 1.26.11\n",
		"lib/lib.go":      libSource,
		"cmd/main.go":     "package main\n\nimport \"example.test/chain/lib\"\n\nfunc main() { _ = lib.Size() }\n",
		"cmd/default.pgo": profile.String(),
		"other/main.go":   "package main\n\nimport \"example.test/chain/lib\"\n\nfunc main() { _ = lib.Size() }\n",
	} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	engine := New(Config{GoExecutable: goExe, BuildKey: "fixture", Reuse: true, Layout: "postings",
		Environment: append(os.Environ(), "GOTOOLCHAIN=local", "GOENV=off", "GO111MODULE=on", "GOWORK=off",
			"GOFLAGS=-mod=readonly", "CGO_ENABLED=0", "GOPROXY=off", "GOSUMDB=off")})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	published, err := engine.Attach(ctx, "chain", dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if published.Work.TypeChecks != 3 {
		t.Fatalf("attach checked %d packages, want lib and the two programs", published.Work.TypeChecks)
	}
	offset := strings.Index(libSource, "func Size") + len("func ")
	result, err := engine.Lookup(ctx, Query{Checkout: "chain", Generation: published.Generation,
		File: "lib/lib.go", Offset: offset, IncludeDeclaration: true}, true)
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, location := range result.Locations {
		files = append(files, location.File)
	}
	if !slices.Equal(files, []string{"cmd/main.go", "lib/lib.go", "other/main.go"}) {
		t.Fatalf("references of lib.Size in %v", files)
	}
}
