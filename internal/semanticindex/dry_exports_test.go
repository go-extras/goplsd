package semanticindex

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestFirstAttachCancelsCompetingGraphWhenDryRunFails(t *testing.T) {
	root, _ := graphFixture(t)
	wrapper, log := recordingGo(t)
	script, err := os.ReadFile(wrapper) // #nosec G304 -- the recording helper creates the wrapper in t.TempDir.
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(wrapper)
	bootstrap, blocked := filepath.Join(dir, "bootstrap"), filepath.Join(dir, "blocked")
	control := fmt.Sprintf(`case " $* " in
  *" -n "*)
    for i in $(seq 1 200); do
      if test -f %q; then
        exit 41
      fi
      sleep .05
    done
    exit 42
    ;;
  *" ./... "*)
    if ! test -f %q; then
      touch %q
    elif ! test -f %q; then
      touch %q
      exec /bin/sleep 60
    fi
    ;;
esac
exec `, blocked, bootstrap, bootstrap, blocked, blocked)
	if err := os.WriteFile(wrapper, []byte(strings.Replace(string(script), "exec ", control, 1)), 0o600); err != nil { // #nosec G703 -- the recording helper creates the wrapper in t.TempDir.
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	inputs, err := watch.Scan(ctx, watch.Options{Roots: []string{root}, MaxFiles: 50, MaxBytes: 1 << 20, MaxRegistrations: 1})
	if err != nil {
		t.Fatal(err)
	}
	engine := New(Config{GoExecutable: wrapper, Environment: restartEnvironment(), BuildKey: "fallback",
		Reuse: true, Layout: "postings", MaxInputBytes: 16 << 20, MaxInputFiles: 20000})
	publication, err := engine.AttachObserved(ctx, "fallback", root, nil, inputs, true, Workspace{})
	if err != nil {
		t.Fatalf("the failed speculation exhausted the fallback's deadline: %v", err)
	}
	graphs, stale, exports := goCommands(t, log)
	// The provider's export is loaded. While the other check runs, its
	// imports are loaded before it, so the count depends on the schedule.
	if graphs != 3 || stale != 1 || exports != 2 || publication.Work.CompilerExportLoads == 0 {
		t.Fatalf("got %d graph listings, %d cache queries and %d export listings, work %+v", graphs, stale, exports, publication.Work)
	}
	locations := lookupFixtureValue(t, engine, publication, root)
	if len(locations) != 1 || !strings.HasSuffix(locations[0].File, "/provider.go") {
		t.Fatalf("fallback definition %+v", locations)
	}
}

func TestParallelDryExportLeavesTheStaleDependencyForSourceChecking(t *testing.T) {
	root, dependency := graphFixture(t)
	goPath, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	work := Work{StageNanos: make(map[string]int64)}
	order, err := packageOrder(t.Context(), goPath, root, restartEnvironment(), nil, false, 16<<20,
		&work, Workspace{}, nil, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(order, func(pkg packageInput) bool { return pkg.ImportPath == "example.test/provider" })
	if index < 0 || !filepath.IsAbs(order[index].Export) {
		t.Fatal("the provider must have a cached export before the edit")
	}
	writeGraphSources(t, root, dependency, "Value(n string)", `Value("new")`)
	work, _, locations := graphLifetime(t, nil, root)
	if work.MetadataJobs != 2 || work.ExportsUncached != 1 || work.TypeChecks != 3 ||
		len(locations) != 1 || !strings.HasSuffix(locations[0].File, "/provider.go") {
		t.Fatalf("stale-cache attach work %+v, definition %+v", work, locations)
	}
	if _, err := os.Stat(order[index].Export); err != nil {
		t.Fatalf("the old export must still exist: %v", err)
	}
}

func TestFirstAttachListsGraphAndCachedExportsInParallel(t *testing.T) {
	root, _ := graphFixture(t)
	wrapper, log := recordingGo(t)
	script, err := os.ReadFile(wrapper) // #nosec G304 -- the recording helper creates the wrapper in t.TempDir.
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(wrapper)
	barriers := fmt.Sprintf(`wait_for() {
  for i in $(seq 1 200); do
    test ! -f "$1" || return 0
    sleep .05
  done
  exit 1
}
case " $* " in
  *" -n "*)
    touch %q
    wait_for %q
    ;;
  *" ./... "*)
    if test -f %q; then
      touch %q
      wait_for %q
    else
      touch %q
    fi
    ;;
esac
exec `, filepath.Join(dir, "dry"), filepath.Join(dir, "graph"),
		filepath.Join(dir, "bootstrap"), filepath.Join(dir, "graph"), filepath.Join(dir, "dry"), filepath.Join(dir, "bootstrap"))
	if err := os.WriteFile(wrapper, []byte(strings.Replace(string(script), "exec ", barriers, 1)), 0o600); err != nil { // #nosec G703 -- the recording helper creates the wrapper in t.TempDir.
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	work, _, locations := graphLifetime(t, nil, root)
	// As above, the number of export loads depends on whether the two checks
	// overlap; at least the provider's is loaded.
	if work.MetadataJobs != 2 || work.CompilerExportLoads == 0 || len(locations) != 1 ||
		!strings.HasSuffix(locations[0].File, "/provider.go") {
		t.Fatalf("attach work %+v, definition %+v", work, locations)
	}
	commands, err := os.ReadFile(log) // #nosec G304 -- the recording helper creates this log in the test directory.
	if err != nil {
		t.Fatal(err)
	}
	dry, classic := 0, 0
	for line := range strings.Lines(string(commands)) {
		fields := strings.Fields(line)
		if !slices.Contains(fields, "-export") {
			continue
		}
		if slices.Contains(fields, "-n") {
			dry++
		} else {
			classic++
		}
	}
	if dry != 1 || classic != 0 {
		t.Fatalf("wanted one dry-run and no fallback, got %d dry-runs and %d ordinary exports", dry, classic)
	}
}
