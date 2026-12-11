package semanticindex

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/watch"
)

// With an empty build cache every dependency is checked from observed source,
// so the checks must not wait for the listing that confirms the graph. The go
// wrapper holds that listing back until the build has looked up every package
// in the store. The last of them has a key only after its imports are checked.
func TestFirstAttachChecksUncachedPackagesBesideTheConfirmation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the go wrapper is a shell script")
	}
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	for name, selection := range map[string]Workspace{"all directories": {}, "selected directories": {FilterDirectories: true}} {
		t.Run(name, func(t *testing.T) {
			root, _ := restartFixture(t, "Value(n int)", "Value(1)")
			dir := t.TempDir()
			log, hold, looked := filepath.Join(dir, "commands.log"), filepath.Join(dir, "hold"), filepath.Join(dir, "looked-up")
			wrapper := filepath.Join(dir, "go")
			script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
GOCACHE=%q
export GOCACHE
case "$*" in
*Stale*) ;;
list*)
  if [ -d %[3]q ] && ! mkdir %[3]q/first 2>/dev/null; then
    tries=0
    until [ -e %[4]q ]; do
      tries=$((tries+1))
      [ $tries -lt 300 ] || exit 1
      sleep 0.1
    done
  fi ;;
esac
exec %[5]q "$@"
`, log, filepath.Join(dir, "cache"), hold, looked, goExe)
			if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil { // #nosec G306 -- the test runs its own wrapper.
				t.Fatal(err)
			}
			attach := func(store *memoryStore) Work {
				t.Helper()
				persister := NewPersister(store, 4)
				defer closePersister(t, persister)
				engine := New(Config{GoExecutable: wrapper, BuildKey: "restart-fixture", Reuse: true, Layout: "postings", Persister: persister,
					Environment: restartEnvironment()})
				engine.maxBytes, engine.maxFiles = 128<<20, 20000
				inputs, err := watch.Scan(t.Context(), watch.Options{Roots: []string{root}, MaxFiles: 50, MaxBytes: 1 << 20, MaxRegistrations: 1})
				if err != nil {
					t.Fatal(err)
				}
				published, err := engine.AttachObserved(t.Context(), "restart", root, nil, inputs, true, selection)
				if err != nil {
					t.Fatal(err)
				}
				if graphs, stale, exports := goCommands(t, log); graphs != 2 || stale != 1 || exports != 0 {
					t.Fatalf("go ran %d graph listings, %d build cache queries, and %d export listings; want 2, 1, and 0", graphs, stale, exports)
				}
				return published.Work
			}
			want := attach(newMemoryStore())
			// One more lookup asks for the stored graph.
			lookups := want.StoreMisses + 1
			if want.ExportsDeferred != 1 || want.ExportsListed != 1 || want.ExportsUncached == 0 || want.CompilerExportLoads != 0 || want.StoreMisses < 3 {
				t.Fatalf("attach with an empty build cache: %+v", want)
			}

			if err := os.Mkdir(hold, 0o700); err != nil {
				t.Fatal(err)
			}
			held := newMemoryStore()
			ctx, cancel := context.WithCancel(t.Context())
			watching := make(chan error, 1)
			go func() {
				for ctx.Err() == nil {
					held.mu.Lock()
					done := held.lookups >= lookups
					held.mu.Unlock()
					if done {
						watching <- os.WriteFile(looked, nil, 0o600)
						return
					}
					time.Sleep(5 * time.Millisecond)
				}
				watching <- ctx.Err()
			}()
			got := attach(held)
			cancel()
			if err := <-watching; err != nil {
				t.Fatal(err)
			}
			if got.TypeChecks != want.TypeChecks || got.ExportsUncached != want.ExportsUncached {
				t.Fatalf("checks beside the confirmation: %+v, want %+v", got, want)
			}
		})
	}
}

// The answer of the early query is only a shortcut. Without it the attach
// waits for the authoritative listing, which asks the build cache itself.
func TestFirstAttachSurvivesAFailedCacheQuery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the go wrapper is a shell script")
	}
	goExe, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	root, _ := restartFixture(t, "Value(n int)", "Value(1)")
	buildDependencies(t, restartEnvironment(), root)
	dir := t.TempDir()
	wrapper, log := filepath.Join(dir, "go"), filepath.Join(dir, "commands.log")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\ncase \"$*\" in\n*ImportPath,Stale*) mkdir %q 2>/dev/null && exit 1 ;;\nesac\nexec %q \"$@\"\n",
		log, filepath.Join(dir, "failed"), goExe)
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil { // #nosec G306 -- the test runs its own wrapper.
		t.Fatal(err)
	}
	published, _, err := observedLifetime(t, wrapper, newMemoryStore(), root)
	if err != nil {
		t.Fatal(err)
	}
	if graphs, stale, exports := goCommands(t, log); graphs != 2 || stale != 2 || exports != 1 {
		t.Fatalf("go ran %d graph listings, %d build cache queries, and %d export listings; want 2, 2, and 1", graphs, stale, exports)
	}
	if published.Work.ExportsUncached != 0 || published.Work.CompilerExportLoads == 0 {
		t.Fatalf("attach after a failed query: %+v", published.Work)
	}
}

// The index keeps no facts of a package outside the workspace, so it checks
// only the declarations of one, as gopls does. An error in a function body
// there does not refuse the attach, and one in a workspace package still does.
func TestOutsidePackageIsCheckedWithoutFunctionBodies(t *testing.T) {
	const body = "\n\nfunc broken() { var number int = \"text\"; _ = number }\n"
	for name, test := range map[string]struct {
		outside, inside string
		refused         bool
	}{
		"outside the workspace": {outside: body},
		"in the workspace":      {inside: body, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			wrapper, _ := coldGo(t)
			root, dependency := restartFixture(t, "Value(n int)", "Value(1)")
			writeDeclarationFixture(t, dependency, "body.go", "package provider"+test.outside+"\n")
			writeDeclarationFixture(t, root, "body.go", "package fixture"+test.inside+"\n")
			published, engine, err := observedLifetime(t, wrapper, newMemoryStore(), root)
			if test.refused {
				if err == nil {
					t.Fatal("a type error in the workspace was accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if published.Work.ExportsUncached == 0 || published.Work.CompilerExportLoads != 0 {
				t.Fatalf("the dependency was not checked from source: %+v", published.Work)
			}
			if spans := lookupFixtureValue(t, engine, published, root); len(spans) != 1 {
				t.Fatalf("definition of provider.Value: %+v", spans)
			}
		})
	}
}
