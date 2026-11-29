package project

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
)

const registryCrashMarker = "goplsd-registry-publication-barrier"

// TestRegistryProcessCrashRecovery kills a real child holding the production
// registry lock immediately before atomic replacement or after replacement but
// before directory durability. No deferred cleanup runs in the killed process.
// The same transaction path is used by the daemon; no production test hook is
// added, because Registry already owns injectable replacement/sync boundaries.
func TestRegistryProcessCrashRecovery(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		operation string
		phase     string
	}{
		{name: "update before publication", operation: "update", phase: "before"},
		{name: "update after publication", operation: "update", phase: "after"},
		{name: "migration before publication", operation: "migration", phase: "before"},
		{name: "migration after publication", operation: "migration", phase: "after"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			r, directory := registryFixture(t)
			root := t.TempDir()
			id := "p-existing"
			if test.operation == "migration" {
				prior, err := json.Marshal(diskState{Version: 1, Projects: []diskProject{{ID: id, Config: Config{Root: root, Name: "accepted"}}}})
				c.Assert(err, qt.IsNil)
				writeRegistryFile(t, directory, prior)
			} else {
				p, err := r.Add(t.Context(), Config{Root: root, Name: "accepted"})
				c.Assert(err, qt.IsNil)
				id = p.ID
			}
			path := filepath.Join(directory, "registry.json")
			before := readFile(t, path)
			killRegistryAtBoundary(t, directory, id, test.operation, test.phase)
			after := readFile(t, path)
			if test.phase == "before" {
				c.Assert(after, qt.DeepEquals, before)
			} else {
				c.Assert(bytes.Equal(after, before), qt.IsFalse)
				var published diskState
				c.Assert(json.Unmarshal(after, &published), qt.IsNil)
				c.Assert(published.Version, qt.Equals, SchemaVersion)
				c.Assert(published.Projects, qt.HasLen, 1)
			}
			// Open a fresh registry after child death: its OS lock must have
			// been released, and an orphan staged file must never be adopted.
			reopened, err := Open(directory)
			c.Assert(err, qt.IsNil)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			current, err := reopened.Get(ctx, id)
			c.Assert(err, qt.IsNil)
			expectedName, expectedRevision := "accepted", uint64(1)
			if test.operation == "update" && test.phase == "after" {
				expectedName, expectedRevision = "published update", 2
			}
			c.Assert(current.Name, qt.Equals, expectedName)
			c.Assert(current.Revision, qt.Equals, expectedRevision)
			canonical, err := CanonicalPath(root)
			c.Assert(err, qt.IsNil)
			c.Assert(current.ResolvedRoot, qt.Equals, canonical)
			current.Name = "subsequent accepted write"
			updated, err := reopened.Update(ctx, id, current.Revision, current.Config)
			c.Assert(err, qt.IsNil)
			c.Assert(updated.Revision, qt.Equals, expectedRevision+1)
			var recovered diskState
			c.Assert(json.Unmarshal(readFile(t, path), &recovered), qt.IsNil)
			c.Assert(recovered.Version, qt.Equals, SchemaVersion)
			c.Assert(recovered.Projects, qt.HasLen, 1)
			c.Assert(recovered.Projects[0].Name, qt.Equals, updated.Name)
		})
	}
}

func killRegistryAtBoundary(t *testing.T, directory, id, operation, phase string) {
	t.Helper()
	c := qt.New(t)
	executable, err := os.Executable()
	c.Assert(err, qt.IsNil)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	// #nosec G204 -- Executes only this test binary with a fixed helper selector
	// and test-owned paths; no user service, project or persisted PID is involved.
	command := exec.CommandContext(ctx, executable, "-test.run=^TestRegistryCrashProcessHelper$", "-test.count=1", "-test.timeout=30s")
	command.Env = append(os.Environ(), "GOPLSD_CRASH_HELPER=1", "GOPLSD_CRASH_DIRECTORY="+directory,
		"GOPLSD_CRASH_ID="+id, "GOPLSD_CRASH_OPERATION="+operation, "GOPLSD_CRASH_PHASE="+phase)
	stdout, err := command.StdoutPipe()
	c.Assert(err, qt.IsNil)
	stdin, err := command.StdinPipe()
	c.Assert(err, qt.IsNil)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	c.Assert(command.Start(), qt.IsNil)
	t.Cleanup(func() {
		if command.ProcessState == nil {
			if err := command.Process.Kill(); !errors.Is(err, os.ErrProcessDone) {
				c.Check(err, qt.IsNil)
			}
			var interrupted *exec.ExitError
			c.Check(command.Wait(), qt.ErrorAs, &interrupted)
		}
		if err := stdin.Close(); !errors.Is(err, os.ErrClosed) {
			c.Check(err, qt.IsNil)
		}
	})
	ready := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			if scanner.Text() == registryCrashMarker {
				ready <- nil
				return
			}
		}
		ready <- errors.Join(errors.New("child did not reach the requested publication barrier"), scanner.Err())
	}()
	select {
	case err := <-ready:
		c.Assert(err, qt.IsNil)
	case <-ctx.Done():
		t.Fatal("registry child did not reach the bounded publication barrier")
	}
	c.Assert(command.Process.Kill(), qt.IsNil)
	err = command.Wait()
	var killed *exec.ExitError
	c.Assert(err, qt.ErrorAs, &killed, qt.Commentf("child stderr: %s", stderr.String()))
}

func TestRegistryCrashProcessHelper(t *testing.T) {
	if os.Getenv("GOPLSD_CRASH_HELPER") != "1" {
		t.Skip("controlled subprocess publication helper")
	}
	c := qt.New(t)
	r, err := Open(os.Getenv("GOPLSD_CRASH_DIRECTORY"))
	c.Assert(err, qt.IsNil)
	barrier := func() error {
		if _, err := fmt.Fprintln(os.Stdout, registryCrashMarker); err != nil {
			return err
		}
		// The parent owns this pipe and kills the process without sending a
		// byte. This is synchronization at the actual publication boundary,
		// not a timing guess about when the filesystem operation might run.
		var unexpected [1]byte
		_, err := os.Stdin.Read(unexpected[:])
		return errors.Join(errors.New("publication barrier released without process termination"), err)
	}
	switch os.Getenv("GOPLSD_CRASH_PHASE") {
	case "before":
		r.replace = func(*os.Root, string) error { return barrier() }
	case "after":
		r.sync = func(*os.Root) error { return barrier() }
	default:
		t.Fatal("invalid publication boundary")
	}
	switch os.Getenv("GOPLSD_CRASH_OPERATION") {
	case "migration":
		_, err = r.List(t.Context())
	case "update":
		var p Project
		p, err = r.Get(t.Context(), os.Getenv("GOPLSD_CRASH_ID"))
		c.Assert(err, qt.IsNil)
		p.Name = "published update"
		_, err = r.Update(t.Context(), p.ID, p.Revision, p.Config)
	default:
		t.Fatal("invalid publication operation")
	}
	t.Fatalf("registry operation returned instead of being killed: %v", err)
}
