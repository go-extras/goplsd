package semanticindex

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestObservedExportsRejectDependencyChange(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Go wrapper is a shell script")
	}
	t.Run("filtered attach", func(t *testing.T) {
		checkObservedExportOrder(t, Workspace{FilterDirectories: true}, false)
	})
	t.Run("first deferred attach", func(t *testing.T) {
		checkObservedExportOrder(t, Workspace{}, false)
	})
	t.Run("stored graph restart", func(t *testing.T) {
		checkObservedExportOrder(t, Workspace{}, true)
	})
}

func checkObservedExportOrder(t *testing.T, workspace Workspace, seed bool) {
	t.Helper()
	root, engine := declarationTestIndex(t)
	toolchain, err := toolchainEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	engine.environment = append(engine.environment, toolchain...)
	dependency, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const path = "example.test/provider"
	writeDeclarationFixture(t, root, "go.mod", fmt.Sprintf("module example.test/fixture\n\ngo 1.26.11\nrequire %s v0.0.0\nreplace %s => %q\n", path, path, dependency))
	writeDeclarationFixture(t, root, "fixture.go", "package fixture\nimport \""+path+"\"\nvar _ int = provider.New().M()\n")
	writeDeclarationFixture(t, dependency, "go.mod", "module "+path+"\n\ngo 1.26.11\n")
	const provider = "package provider\ntype T struct{}\ntype U struct{}\nfunc (T) M() int { return 1 }\nfunc (U) M() string { return \"other\" }\n"
	writeDeclarationFixture(t, dependency, "provider.go", provider+"func New() T { return T{} }\n")
	buildDependencies(t, engine.environment, root)

	goExe := engine.goPath
	wrapperDir := t.TempDir()
	writeDeclarationFixture(t, wrapperDir, "new.txt", provider+"func New() U { return U{} }\n")
	wrapper := filepath.Join(wrapperDir, "go")
	// Complete the real export command, then change the source before the
	// index can consume the export. The file names and imports stay the same.
	script := fmt.Sprintf("#!/bin/sh\nset -e\nfor argument in \"$@\"; do\n  if [ \"$argument\" = -export ] && [ -f %q ]; then\n    %q \"$@\" > %q\n    mv %q %q\n    cat %q\n    exit 0\n  fi\ndone\nexec %q \"$@\"\n", filepath.Join(wrapperDir, "new.txt"), goExe,
		filepath.Join(wrapperDir, "old-export.json"), filepath.Join(wrapperDir, "new.txt"), filepath.Join(dependency, "provider.go"),
		filepath.Join(wrapperDir, "old-export.json"), goExe)
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil { // #nosec G306 -- The test executes its own Go wrapper.
		t.Fatal(err)
	}
	engine.maxBytes, engine.maxFiles = 128<<20, 20000
	inputs, err := watch.Scan(t.Context(), watch.Options{Roots: []string{root}, MaxFiles: 50, MaxBytes: 1 << 20, MaxRegistrations: 1})
	if err != nil {
		t.Fatal(err)
	}
	store := newMemoryStore()
	if seed {
		engine.persister = NewPersister(store, 4)
		if _, err := engine.AttachObserved(t.Context(), "seed", root, nil, inputs, true, workspace); err != nil {
			t.Fatal(err)
		}
		closePersister(t, engine.persister)
		if keys := storedGraphKeys(store); len(keys) != 1 {
			t.Fatalf("seed graph not retained: %v", keys)
		}
		engine = New(Config{GoExecutable: goExe, BuildKey: "declaration-fixture", Reuse: true, Layout: "postings",
			Environment: engine.environment, MaxInputBytes: 128 << 20, MaxInputFiles: 20000})
	}
	savedBefore := store.keys()
	engine.goPath = wrapper
	engine.persister = NewPersister(store, 4)
	_, firstErr := engine.AttachObserved(t.Context(), "raced", root, nil, inputs, true, workspace)
	if _, err := os.Stat(filepath.Join(wrapperDir, "old-export.json")); err != nil {
		t.Fatal("export command did not run: ", err)
	}
	_, fresh := declarationTestIndex(t)
	fresh.maxBytes, fresh.maxFiles = 128<<20, 20000
	_, freshErr := fresh.AttachObserved(t.Context(), "fresh", root, nil, inputs, true, workspace)
	if freshErr == nil || !strings.Contains(freshErr.Error(), "value of type string") {
		t.Fatalf("fresh control did not reject the changed API: %v", freshErr)
	}
	if err := engine.persister.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(firstErr, ErrInputsChanged) || !slices.Equal(store.keys(), savedBefore) {
		t.Fatalf("raced attach got %v and changed store from %v to %v, want ErrInputsChanged and unchanged store", firstErr, savedBefore, store.keys())
	}
	writeDeclarationFixture(t, dependency, "provider.go", provider+"func New() T { return T{} }\n")
	_, stable := declarationTestIndex(t)
	stable.maxBytes, stable.maxFiles = 128<<20, 20000
	control, err := stable.AttachObserved(t.Context(), "stable", root, nil, inputs, true, workspace)
	if err != nil || control.Work.CompilerExportLoads != 1 {
		t.Fatalf("stable control got %v and %d compiler export loads", err, control.Work.CompilerExportLoads)
	}
}
