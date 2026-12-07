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
	// Go reads the profile when it compiles the profiled program's
	// dependencies for their export data, so it must be a valid one.
	var profile bytes.Buffer
	if err := pprof.StartCPUProfile(&profile); err != nil {
		t.Fatal(err)
	}
	pprof.StopCPUProfile()
	const profiled = "package main\n\nimport \"example.test/chain/lib\"\n\nfunc main() { _ = lib.Size() }\n"
	// gopls answers references from both anchors with the same four
	// locations (zero-based).
	want := []Span{{File: "cmd/main.go", StartLine: 4, StartColumn: 22, EndLine: 4, EndColumn: 26},
		{File: "lib/lib.go", StartLine: 4, StartColumn: 5, EndLine: 4, EndColumn: 9},
		{File: "lib/lib.go", StartLine: 6, StartColumn: 34, EndLine: 6, EndColumn: 38},
		{File: "other/main.go", StartLine: 4, StartColumn: 22, EndLine: 4, EndColumn: 26}}
	for _, test := range []struct{ name, lib string }{
		{"unsafe conversion", "package lib\n\nimport \"unsafe\"\n\nfunc Size() uintptr { var x int; _ = (*int)(unsafe.Pointer(&x)); return unsafe.Sizeof(x) }\n\nfunc Twice() uintptr { return 2 * Size() }\n"},
		{"plain library", "package lib\n\n// Size needs no unsafe conversion.\n\nfunc Size() uintptr { return 8 }\n\nfunc Twice() uintptr { return 2 * Size() }\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			for name, text := range map[string]string{
				"go.mod":          "module example.test/chain\n\ngo 1.26.11\n",
				"lib/lib.go":      test.lib,
				"cmd/main.go":     profiled,
				"cmd/default.pgo": profile.String(),
				"other/main.go":   profiled,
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
			for _, anchor := range []struct{ file, source, after string }{
				{"lib/lib.go", test.lib, "func "},
				{"cmd/main.go", profiled, "lib."},
			} {
				offset := strings.Index(anchor.source, anchor.after) + len(anchor.after)
				result, err := engine.Lookup(ctx, Query{Checkout: "chain", Generation: published.Generation,
					File: anchor.file, Offset: offset, IncludeDeclaration: true}, true)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(result.Locations, want) {
					t.Fatalf("references of lib.Size from %s:\n got %+v\nwant %+v", anchor.file, result.Locations, want)
				}
			}
			if published.Work.TypeChecks != 3 {
				t.Fatalf("attach checked %d packages, want lib and the two programs", published.Work.TypeChecks)
			}
		})
	}
}
