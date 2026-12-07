package service

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/artifactstore"
	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/semanticindex"
	"github.com/go-extras/goplsd/internal/watch"
)

const restartFixture = "package fixture\n\nfunc Lookup() int { return 1 }\n\nfunc Use() int { return Lookup() }\n"

const restartInner = "package inner\n\nimport \"example.test/restart\"\n\nfunc Call() int { return fixture.Lookup() + fixture.Use() }\n"

func TestConfiguredArtifactStore(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("the artifact store defaults on for Linux and macOS")
	}
	for _, test := range []struct {
		name        string
		disabled    bool
		env         []string
		explicit    bool
		blockedPath bool
		wantStore   bool
	}{
		{name: "default", wantStore: true},
		{name: "disabled option", disabled: true},
		{name: "disabled environment", env: []string{ArtifactStoreEnv + "=off"}},
		{name: "explicit path overrides environment", env: []string{ArtifactStoreEnv + "=off"}, explicit: true, wantStore: true},
		{name: "unavailable default", blockedPath: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			dir, err := filepath.EvalSymlinks(t.TempDir())
			c.Assert(err, qt.IsNil)
			storePath := filepath.Join(dir, "artifacts")
			if test.blockedPath {
				c.Assert(os.WriteFile(storePath, []byte("other file"), 0o600), qt.IsNil)
			}
			var logs bytes.Buffer
			config := Config{RuntimeDir: dir, DisableArtifactStore: test.disabled, Environment: test.env,
				Logger: slog.New(slog.NewJSONHandler(&logs, nil))}
			if test.explicit {
				c.Assert(os.Mkdir(storePath, 0o700), qt.IsNil)
				config.ArtifactStore = storePath
			}
			persister, closeStore, unavailable, err := configuredPersister(t.Context(), config)
			c.Assert(err, qt.IsNil)
			c.Assert(persister != nil, qt.Equals, test.wantStore)
			if closeStore != nil {
				t.Cleanup(func() { c.Check(closeStore(), qt.IsNil) })
			}
			switch {
			case test.wantStore:
				files, err := filepath.Glob(filepath.Join(storePath, "artifacts-*.db"))
				c.Check(err, qt.IsNil)
				c.Check(files, qt.HasLen, 1)
			case test.blockedPath:
				c.Check(unavailable, qt.Not(qt.Equals), "")
				c.Check(logs.String(), qt.Contains, "running without the artifact store")
				data, err := os.ReadFile(storePath)
				c.Check(err, qt.IsNil)
				c.Check(string(data), qt.Equals, "other file")
			default:
				_, err := os.Lstat(storePath)
				c.Check(err, qt.ErrorIs, os.ErrNotExist)
				c.Check(unavailable, qt.Equals, "")
			}
		})
	}
}

// Opening the store removes the databases of older builds beyond the ones
// it retains, and says so in the log.
func TestOpeningTheArtifactStoreRemovesOtherBuilds(t *testing.T) {
	c := qt.New(t)
	ctx := t.Context()
	dir := artifactStoreDir(t)
	for _, namespace := range []string{"build-1", "build-2", "build-3"} {
		store, err := artifactstore.Open(ctx, dir, namespace)
		c.Assert(err, qt.IsNil)
		c.Assert(store.Close(), qt.IsNil)
	}
	var log bytes.Buffer
	_, closeStore, err := openPersisterIn(ctx, dir, "test-build", slog.New(slog.NewJSONHandler(&log, nil)))
	c.Assert(err, qt.IsNil)
	c.Assert(closeStore(), qt.IsNil)
	databases, err := filepath.Glob(filepath.Join(dir, "artifacts-*.db"))
	c.Assert(err, qt.IsNil)
	c.Assert(databases, qt.HasLen, 1+retainedNamespaces)
	c.Assert(log.String(), qt.Contains, "removed artifact databases of other builds")
}

// Opening the store also bounds this build's own database.
func TestOpeningTheArtifactStoreRemovesUnusedArtifacts(t *testing.T) {
	c := qt.New(t)
	ctx := t.Context()
	dir := artifactStoreDir(t)
	store, err := artifactstore.Open(ctx, dir, "test-build")
	c.Assert(err, qt.IsNil)
	c.Assert(store.PutArtifacts(ctx, map[string][]byte{"old": make([]byte, 64)}), qt.IsNil)
	c.Assert(store.Close(), qt.IsNil)
	maxBytes := artifactMaxBytes
	artifactMaxBytes = 1
	t.Cleanup(func() { artifactMaxBytes = maxBytes })

	var log bytes.Buffer
	persister, closeStore, err := openPersisterIn(ctx, dir, "test-build", slog.New(slog.NewJSONHandler(&log, nil)))
	c.Assert(err, qt.IsNil)
	defer func() { c.Assert(closeStore(), qt.IsNil) }()
	c.Assert(log.String(), qt.Contains, "removed unused artifacts")
	c.Assert(persister.Stats().Saved, qt.Equals, int64(0))
}

func TestIndexedMCPRestoresArtifactsAfterRestart(t *testing.T) {
	c := qt.New(t)
	ctx, stop := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(stop)
	root, err := filepath.EvalSymlinks(t.TempDir())
	c.Assert(err, qt.IsNil)
	for name, text := range map[string]string{
		"go.mod":         "module example.test/restart\n\ngo 1.26.11\n",
		"fixture.go":     restartFixture,
		"inner/inner.go": restartInner,
	} {
		path := filepath.Join(root, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(path), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(path, []byte(text), 0o600), qt.IsNil)
	}
	dir := artifactStoreDir(t)
	// Both lifetimes use the same Go caches, as a restarted daemon does.
	base := t.TempDir()

	// lifetime serves one daemon run over the store and closes the store
	// when it is done, as Run does.
	lifetime := func() ([][]indexLocation, IndexStatus) {
		t.Helper()
		persister, closeStore := openTestPersister(t, ctx, dir)
		_, _, err := openPersisterIn(ctx, dir, "test-build", nil)
		c.Assert(err, qt.ErrorIs, artifactstore.ErrOwned)
		s, _ := testServiceWith(t, base, persister)
		runtimeDir := serveTestService(t, ctx, s)
		registration := s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{
			Root: root, Profiles: map[string]project.Profile{"default": {GOOS: "linux", GOARCH: "amd64", CGO: "0", GOWORK: "off"}},
		}})
		c.Assert(registration.Error, qt.IsNil)
		client, _ := selectedNativeClient(t, ctx, runtimeDir, bridge.Selection{Root: root, Indexed: true})
		inner := watch.PathURI(filepath.Join(root, "inner", "inner.go"))
		var answers [][]indexLocation
		for _, symbol := range []string{"Lookup", "Use"} {
			args := map[string]any{"uri": inner, "byteOffset": strings.Index(restartInner, "fixture."+symbol) + len("fixture.")}
			answers = append(answers, callIndexedTool(t, ctx, client, indexDefinition, args).Locations,
				callIndexedTool(t, ctx, client, indexReferences, args).Locations)
		}
		// The answers follow the publication that queued the saves, which
		// may still be running.
		var status Status
		deadline := time.Now().Add(time.Minute)
		for {
			response := s.Control(ctx, Request{Version: ProtocolVersion, Operation: "status"})
			c.Assert(response.Error, qt.IsNil)
			var ok bool
			status, ok = response.Result.(Status)
			c.Assert(ok, qt.IsTrue)
			saves := status.Index.ArtifactStore
			if saves == nil || saves.Pending == 0 {
				break
			}
			c.Assert(time.Now().Before(deadline), qt.IsTrue, qt.Commentf("saves still pending: %+v", *saves))
			time.Sleep(10 * time.Millisecond)
		}
		c.Assert(closeStore(), qt.IsNil)
		return answers, status.Index
	}

	want, cold := lifetime()
	c.Assert(cold.TypeChecks >= 2, qt.IsTrue, qt.Commentf("%+v", cold))
	c.Assert(cold.StoreHits, qt.Equals, 0)
	c.Assert(cold.StoreErrors, qt.Equals, 0)
	c.Assert(cold.ArtifactStore, qt.IsNotNil)
	c.Assert(cold.ArtifactStore.Saved, qt.Equals, int64(cold.TypeChecks))
	for _, answer := range want {
		c.Assert(answer, qt.Not(qt.HasLen), 0)
	}

	got, warm := lifetime()
	c.Assert(got, qt.DeepEquals, want)
	c.Assert(warm.TypeChecks, qt.Equals, 0, qt.Commentf("%+v", warm))
	c.Assert(warm.StoreHits >= 2, qt.IsTrue, qt.Commentf("%+v", warm))
	c.Assert(warm.StoreErrors, qt.Equals, 0)
	c.Assert(*warm.ArtifactStore, qt.DeepEquals, semanticindex.PersisterStats{})

	// A damaged payload fails its checksum: its package is checked again, the
	// answers stay the same, and its save replaces the payload, so the next
	// restart restores it.
	damageOnePayload(t, dir)
	got, damaged := lifetime()
	c.Assert(got, qt.DeepEquals, want)
	c.Assert(damaged.StoreErrors, qt.Equals, 1, qt.Commentf("%+v", damaged))
	c.Assert(damaged.TypeChecks, qt.Equals, 1, qt.Commentf("%+v", damaged))
	c.Assert(damaged.ArtifactStore.Discarded, qt.Equals, int64(1))
	got, repaired := lifetime()
	c.Assert(got, qt.DeepEquals, want)
	c.Assert(repaired.StoreErrors, qt.Equals, 0, qt.Commentf("%+v", repaired))
	c.Assert(repaired.TypeChecks, qt.Equals, 0, qt.Commentf("%+v", repaired))
}

// damageOnePayload appends a byte to one stored payload, through SQLite, as
// a damaged disk might leave it.
func damageOnePayload(t *testing.T, dir string) {
	t.Helper()
	databases, err := filepath.Glob(filepath.Join(dir, "artifacts-*.db"))
	if err != nil || len(databases) != 1 {
		t.Fatalf("artifact databases %q: %v", databases, err)
	}
	db, err := sql.Open("sqlite", databases[0])
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	result, err := db.ExecContext(t.Context(),
		`UPDATE artifacts SET payload = CAST(payload || x'00' AS BLOB) WHERE key = (SELECT min(key) FROM artifacts)`)
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := result.RowsAffected(); err != nil || changed != 1 {
		t.Fatalf("damaged %d payloads: %v", changed, err)
	}
}

// openTestPersister opens the store with a fixed namespace, which keeps the
// tests on platforms that refuse to identify the executable. The returned
// function closes the persister and the store once; cleanup calls it too, so
// a skip or failure still releases the database, which Windows cannot
// delete while it is open.
func openTestPersister(t *testing.T, ctx context.Context, dir string) (*semanticindex.Persister, func() error) {
	t.Helper()
	persister, closeStore, err := openPersisterIn(ctx, dir, "test-build", nil)
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	release := func() error {
		if closed {
			return nil
		}
		closed = true
		return closeStore()
	}
	t.Cleanup(func() {
		if err := release(); err != nil {
			t.Errorf("close the artifact store: %v", err)
		}
	})
	return persister, release
}
