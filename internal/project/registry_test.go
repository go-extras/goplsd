package project

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/filelock"
)

func registryFixture(t *testing.T) (*Registry, string) {
	t.Helper()
	if !platformSupported() {
		t.Skip("private registry ACL enforcement is not qualified on this platform")
	}
	c := qt.New(t)
	directory := filepath.Join(t.TempDir(), "configuration")
	r, err := Open(directory)
	c.Assert(err, qt.IsNil)
	return r, directory
}

func failureCode(t *testing.T, err error) contract.Code {
	t.Helper()
	c := qt.New(t)
	var failure *contract.Error
	c.Assert(err, qt.ErrorAs, &failure)
	return failure.Data().Code
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	c := qt.New(t)
	// #nosec G304 -- Every caller passes an owned temporary registry or source fixture path.
	data, err := os.ReadFile(path)
	c.Assert(err, qt.IsNil)
	return data
}

func writeRegistryFile(t *testing.T, directory string, data []byte) {
	t.Helper()
	c := qt.New(t)
	root, err := os.OpenRoot(directory)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(root.Close(), qt.IsNil) })
	file, err := openPrivate(root, "registry.json", os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	c.Assert(err, qt.IsNil)
	_, err = file.Write(data)
	c.Assert(err, qt.IsNil)
	c.Assert(file.Close(), qt.IsNil)
}

func TestRegistryPersistsIntentAndRejectsConflicts(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	r, directory := registryFixture(t)
	root := filepath.Join(t.TempDir(), "repository")
	c.Assert(os.Mkdir(root, 0o700), qt.IsNil)
	sentinel := filepath.Join(root, "source.go")
	c.Assert(os.WriteFile(sentinel, []byte("package example\n"), 0o600), qt.IsNil)
	config := Config{Root: root}
	p, err := r.Add(t.Context(), config)
	c.Assert(err, qt.IsNil)
	c.Assert(p.Revision, qt.Equals, uint64(1))
	c.Assert(p.Available, qt.IsTrue)
	again, err := r.Add(t.Context(), config)
	c.Assert(err, qt.IsNil)
	c.Assert(again.ID, qt.Equals, p.ID)
	before := readFile(t, filepath.Join(directory, "registry.json"))
	conflict := config
	conflict.Name = "different"
	_, err = r.Add(t.Context(), conflict)
	c.Assert(failureCode(t, err), qt.Equals, contract.CodeConflict)
	c.Assert(readFile(t, filepath.Join(directory, "registry.json")), qt.DeepEquals, before)

	restarted, err := Open(directory)
	c.Assert(err, qt.IsNil)
	loaded, err := restarted.Get(t.Context(), p.ID)
	c.Assert(err, qt.IsNil)
	c.Assert(loaded, qt.DeepEquals, p)
	updated, err := restarted.Update(t.Context(), p.ID, p.Revision, conflict)
	c.Assert(err, qt.IsNil)
	c.Assert(updated.ID, qt.Equals, p.ID)
	c.Assert(updated.Revision, qt.Equals, uint64(2))
	_, err = r.Update(t.Context(), p.ID, p.Revision, config)
	c.Assert(failureCode(t, err), qt.Equals, contract.CodeConflict)
	var details *ConflictError
	c.Assert(err, qt.ErrorAs, &details)
	c.Assert(details.Details(), qt.DeepEquals, Conflict{ProjectID: p.ID, ExpectedRevision: 1, ActualRevision: 2, Reason: "revision"})
	_, err = r.Remove(t.Context(), p.ID, p.Revision)
	c.Assert(failureCode(t, err), qt.Equals, contract.CodeConflict)
	_, err = r.Remove(t.Context(), p.ID, updated.Revision)
	c.Assert(err, qt.IsNil)
	projects, err := r.List(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(projects, qt.HasLen, 0)
	c.Assert(string(readFile(t, sentinel)), qt.Equals, "package example\n")
}

func TestRegistryUnavailableAliasAndDetachedSnapshots(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	r, _ := registryFixture(t)
	parent := t.TempDir()
	root, alias := filepath.Join(parent, "actual"), filepath.Join(parent, "alias")
	c.Assert(os.Mkdir(root, 0o700), qt.IsNil)
	c.Assert(os.Symlink(root, alias), qt.IsNil)
	p, err := r.Add(t.Context(), Config{Root: root, Profiles: map[string]Profile{"default": {Tags: []string{"one"}}}})
	c.Assert(err, qt.IsNil)
	other, err := r.Add(t.Context(), Config{Root: alias, Profiles: map[string]Profile{"default": {Tags: []string{"one"}}}})
	c.Assert(err, qt.IsNil)
	c.Assert(other.ID, qt.Equals, p.ID)
	other.Profiles["default"].Tags[0] = "changed"
	delete(other.Profiles, "default")
	loaded, err := r.Get(t.Context(), p.ID)
	c.Assert(err, qt.IsNil)
	c.Assert(loaded.Profiles["default"].Tags, qt.DeepEquals, []string{"one"})
	c.Assert(os.Remove(root), qt.IsNil)
	missing, err := r.Get(t.Context(), p.ID)
	c.Assert(err, qt.IsNil)
	c.Assert(missing.ID, qt.Equals, p.ID)
	c.Assert(missing.Available, qt.IsFalse)
	c.Assert(os.Mkdir(root, 0o700), qt.IsNil)
	recovered, err := r.Get(t.Context(), p.ID)
	c.Assert(err, qt.IsNil)
	c.Assert(recovered.Available, qt.IsTrue)
	c.Assert(recovered.ID, qt.Equals, p.ID)
	c.Assert(recovered.Revision, qt.Equals, p.Revision)
}

func TestRegistryValidationIsTransactional(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	r, directory := registryFixture(t)
	p, err := r.Add(t.Context(), Config{Root: t.TempDir()})
	c.Assert(err, qt.IsNil)
	before := readFile(t, filepath.Join(directory, "registry.json"))
	tests := []struct {
		name   string
		change func(*Config)
	}{
		{name: "unknown discovery", change: func(c *Config) { c.Discovery = "scan-everything" }},
		{name: "unknown default profile", change: func(c *Config) { c.DefaultProfile = "missing" }},
		{name: "credential environment", change: func(c *Config) {
			c.Profiles = map[string]Profile{"default": {Env: map[string]string{"TOKEN": "sensitive"}}}
		}},
		{name: "proxy credential", change: func(c *Config) {
			// #nosec G101 -- This deliberately invalid fixture proves that proxy credentials are rejected before persistence.
			c.Profiles = map[string]Profile{"default": {Env: map[string]string{"GOPROXY": "https://user:secret@example.com"}}}
		}},
		{name: "relative toolchain", change: func(c *Config) { c.Profiles = map[string]Profile{"default": {Go: "bin/go"}} }},
		{name: "relative workspace", change: func(c *Config) { c.Profiles = map[string]Profile{"default": {GOWORK: "../go.work"}} }},
		{name: "mutable go environment", change: func(c *Config) {
			c.Profiles = map[string]Profile{"default": {Env: map[string]string{"GOENV": "/tmp/go-env"}}}
		}},
		{name: "auto toolchain", change: func(c *Config) {
			c.Profiles = map[string]Profile{"default": {Env: map[string]string{"GOTOOLCHAIN": "auto"}}}
		}},
		{name: "relative edit authority", change: func(c *Config) { c.PermittedEditRoots = []string{"../outside"} }},
		{name: "absolute filter", change: func(c *Config) { c.DirectoryFilters = []string{"-" + filepath.Join(t.TempDir(), "outside")} }},
		{name: "untyped profile filter", change: func(c *Config) {
			c.Profiles = map[string]Profile{"default": {Settings: map[string]json.RawMessage{"directoryFilters": json.RawMessage(`true`)}}}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			config := Config{Root: p.Root}
			test.change(&config)
			_, err := r.Update(t.Context(), p.ID, p.Revision, config)
			c.Assert(failureCode(t, err), qt.Equals, contract.CodeInvalidConfiguration)
			c.Assert(readFile(t, filepath.Join(directory, "registry.json")), qt.DeepEquals, before)
		})
	}
}

func TestRegistryMigrationAndCorruptionPreserveAcceptedBytes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		data string
	}{
		{name: "corrupt", data: `{"version":2,"projects":[`},
		{name: "future", data: `{"version":999,"projects":[]}`},
		{name: "trailing data", data: `{"version":2,"projects":[]} {}`},
		{name: "unknown field", data: `{"version":2,"projects":[],"unexpected":true}`},
		{name: "oversized", data: strings.Repeat(" ", registryLimit+1)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			r, directory := registryFixture(t)
			path := filepath.Join(directory, "registry.json")
			writeRegistryFile(t, directory, []byte(test.data))
			_, err := r.Add(t.Context(), Config{Root: t.TempDir()})
			c.Assert(failureCode(t, err), qt.Equals, contract.CodeInvalidConfiguration)
			c.Assert(string(readFile(t, path)), qt.Equals, test.data)
		})
	}
	t.Run("version one migration", func(t *testing.T) {
		t.Parallel()
		c := qt.New(t)
		r, directory := registryFixture(t)
		root := t.TempDir()
		data, err := json.Marshal(diskState{Version: 1, Projects: []diskProject{{ID: "p-existing", Root: root}}})
		c.Assert(err, qt.IsNil)
		path := filepath.Join(directory, "registry.json")
		writeRegistryFile(t, directory, data)
		// A failed mutation must not publish even a valid pending migration.
		_, err = r.Remove(t.Context(), "missing", 1)
		c.Assert(failureCode(t, err), qt.Equals, contract.CodeUnknownContext)
		c.Assert(readFile(t, path), qt.DeepEquals, data)
		// Neither does a read that must not look at the root.
		registered, err := r.Registrations(t.Context())
		c.Assert(err, qt.IsNil)
		c.Assert(registered, qt.HasLen, 1)
		c.Assert(registered[0].Root, qt.Equals, root)
		c.Assert(registered[0].ResolvedRoot, qt.Equals, "")
		c.Assert(readFile(t, path), qt.DeepEquals, data)
		projects, err := r.List(t.Context())
		c.Assert(err, qt.IsNil)
		c.Assert(projects, qt.HasLen, 1)
		c.Assert(projects[0].ID, qt.Equals, "p-existing")
		c.Assert(projects[0].Revision, qt.Equals, uint64(1))
		var migrated diskState
		c.Assert(json.Unmarshal(readFile(t, path), &migrated), qt.IsNil)
		c.Assert(migrated.Version, qt.Equals, SchemaVersion)
		canonical, err := CanonicalPath(root)
		c.Assert(err, qt.IsNil)
		c.Assert(migrated.Projects[0].ResolvedRoot, qt.Equals, canonical)
	})
}

func TestRegistryConcurrentWritersUseAnInterprocessLock(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	r, directory := registryFixture(t)
	executable, err := os.Executable()
	c.Assert(err, qt.IsNil)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	const writers = 4
	errorsByWriter := make([]error, writers)
	outputs := make([][]byte, writers)
	root := t.TempDir()
	var group sync.WaitGroup
	for i := range writers {
		group.Go(func() {
			// #nosec G204 -- Execute this test binary only, with fixed helper selection and owned fixture paths.
			command := exec.CommandContext(ctx, executable, "-test.run=^TestRegistryProcessHelper$", "-test.count=1")
			command.Env = append(os.Environ(), "GOPLSD_REGISTRY_HELPER=1", "GOPLSD_REGISTRY_DIRECTORY="+directory, "GOPLSD_REGISTRY_ROOT="+filepath.Join(root, fmt.Sprint(i)))
			outputs[i], errorsByWriter[i] = command.CombinedOutput()
		})
	}
	group.Wait()
	for i := range writers {
		c.Assert(errorsByWriter[i], qt.IsNil, qt.Commentf("helper %d: %s", i, outputs[i]))
	}
	projects, err := r.List(t.Context())
	c.Assert(err, qt.IsNil)
	c.Assert(projects, qt.HasLen, writers)
	for _, p := range projects {
		c.Assert(p.Revision, qt.Equals, uint64(2))
		c.Assert(p.Name, qt.Equals, "updated")
	}
}

func TestRegistryProcessHelper(t *testing.T) {
	if os.Getenv("GOPLSD_REGISTRY_HELPER") != "1" {
		t.Skip("subprocess helper")
	}
	c := qt.New(t)
	r, err := Open(os.Getenv("GOPLSD_REGISTRY_DIRECTORY"))
	c.Assert(err, qt.IsNil)
	p, err := r.Add(t.Context(), Config{Root: os.Getenv("GOPLSD_REGISTRY_ROOT")})
	c.Assert(err, qt.IsNil)
	p.Name = "updated"
	_, err = r.Update(t.Context(), p.ID, p.Revision, p.Config)
	c.Assert(err, qt.IsNil)
}

func TestRegistryHandsOffToLocalReadersWithoutPolling(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		r, _ := registryFixture(t)
		p, err := r.Add(t.Context(), Config{Root: t.TempDir()})
		c.Assert(err, qt.IsNil)

		type lookup struct {
			project Project
			err     error
		}
		const readers = 8
		results := make(chan lookup, readers)
		replace := r.replace
		r.replace = func(root *os.Root, name string) error {
			// Park a burst of readers behind a real, unpublished update.
			ctx, cancel := context.WithCancel(t.Context())
			canceled := make(chan error, 1)
			go func() {
				_, err := r.List(ctx)
				canceled <- err
			}()
			for range readers {
				go func() {
					current, err := r.Get(t.Context(), p.ID)
					results <- lookup{current, err}
				}()
			}
			synctest.Wait()
			cancel()
			synctest.Wait()
			select {
			case err := <-canceled:
				c.Check(failureCode(t, err), qt.Equals, contract.CodeCancelled)
			default:
				t.Error("canceled reader still waiting for the writer")
			}
			c.Check(results, qt.HasLen, 0)
			return replace(root, name)
		}

		p.Name = "updated"
		start := time.Now()
		updated, err := r.Update(t.Context(), p.ID, p.Revision, p.Config)
		c.Assert(err, qt.IsNil)
		for range readers {
			got := <-results
			c.Assert(got.err, qt.IsNil)
			c.Assert(got.project, qt.DeepEquals, updated)
		}
		// In the test bubble only an actual timer wait advances the clock.
		c.Assert(time.Since(start), qt.Equals, time.Duration(0))
	})
}

func TestRegistryHeldLockHonorsDeadlineAndLeavesPriorState(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	r, directory := registryFixture(t)
	p, err := r.Add(t.Context(), Config{Root: t.TempDir()})
	c.Assert(err, qt.IsNil)
	before := readFile(t, filepath.Join(directory, "registry.json"))
	// #nosec G304 -- Open only this test's persistent lock to exercise contention through the production registry API.
	file, err := os.OpenFile(filepath.Join(directory, "registry.lock"), os.O_RDWR, 0)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(file.Close(), qt.IsNil) })
	locked, err := filelock.TryLock(file)
	c.Assert(err, qt.IsNil)
	c.Assert(locked, qt.IsTrue)
	t.Cleanup(func() { c.Check(filelock.Unlock(file), qt.IsNil) })
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	_, err = r.Remove(ctx, p.ID, p.Revision)
	c.Assert(failureCode(t, err), qt.Equals, contract.CodeTimeout)
	c.Assert(readFile(t, filepath.Join(directory, "registry.json")), qt.DeepEquals, before)
}

func TestRegistryRejectsPublicOrSymlinkedState(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	r, directory := registryFixture(t)
	public := filepath.Join(t.TempDir(), "public")
	c.Assert(os.Mkdir(public, 0o700), qt.IsNil)
	makePublicDirectory(t, public)
	_, err := Open(public)
	c.Assert(failureCode(t, err), qt.Equals, contract.CodePermissionDenied)
	alias := filepath.Join(t.TempDir(), "alias")
	c.Assert(os.Symlink(directory, alias), qt.IsNil)
	_, err = Open(alias)
	c.Assert(failureCode(t, err), qt.Equals, contract.CodePermissionDenied)
	outside := filepath.Join(t.TempDir(), "outside.json")
	c.Assert(os.WriteFile(outside, []byte(`{"version":2,"projects":[]}`), 0o600), qt.IsNil)
	c.Assert(os.Symlink(outside, filepath.Join(directory, "registry.json")), qt.IsNil)
	_, err = r.Add(t.Context(), Config{Root: t.TempDir()})
	c.Assert(failureCode(t, err), qt.Equals, contract.CodePermissionDenied)
	c.Assert(string(readFile(t, outside)), qt.Equals, `{"version":2,"projects":[]}`)
}

func TestProjectInspectionRedactsPrivateBuildInputs(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	p := Project{Root: "/configured", Profiles: map[string]Profile{"default": {Env: map[string]string{"GOFLAGS": "private-value"}, BuildFlags: []string{"private-value"}, Settings: map[string]json.RawMessage{"analysis": json.RawMessage(`"private-value"`)}}}}
	redacted := p.Redacted()
	data, err := json.Marshal(redacted)
	c.Assert(err, qt.IsNil)
	c.Assert(string(data), qt.Not(qt.Contains), "private-value")
	c.Assert(redacted.Profiles["default"].Env["GOFLAGS"], qt.Equals, "<redacted>")
	c.Assert(p.Profiles["default"].Env["GOFLAGS"], qt.Equals, "private-value")
}
