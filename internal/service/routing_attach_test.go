package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/project"
)

func TestAttachResolvesGoAfterScopeGate(t *testing.T) {
	for _, changeDefault := range []bool{false, true} {
		name := "module contents change"
		if changeDefault {
			name = "default profile changes"
		}
		t.Run(name, func(t *testing.T) {
			testAttachResolvesGoAfterScopeGate(t, changeDefault)
		})
	}
}

func testAttachResolvesGoAfterScopeGate(t *testing.T, changeDefault bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	s, factory := testService(t)
	root, err := project.CanonicalPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	module := filepath.Join(root, "go.mod")
	if err := os.WriteFile(module, []byte("module example.test/before\n\ngo 1.26.11\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := project.Config{Root: root, Discovery: "none", DefaultProfile: "default",
		Profiles: map[string]project.Profile{"default": {GOWORK: "off"}, "other": {GOWORK: "off"}}}
	registered, err := s.registry.Add(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	key := registered.ID + "\x00" + root + "\x00default"
	unlock, err := s.lockScope(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	var goCommands atomic.Int32
	run := s.resolver.Run
	s.resolver.Run = func(ctx context.Context, exe, dir string, env, args []string) ([]byte, error) {
		if filepath.Base(exe) == "go" || filepath.Base(exe) == "go.exe" {
			goCommands.Add(1)
		}
		return run(ctx, exe, dir, env, args)
	}
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, err := s.Attach(ctx, bridge.Selection{Root: root}, "waiting")
		done <- err
	}()
	defer func() {
		cancel()
		unlock()
		<-finished
	}()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		s.mu.Lock()
		waiting := s.scopeGates[key].users == 2
		s.mu.Unlock()
		if waiting {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("attach returned before waiting for its scope: %v", err)
		case <-ctx.Done():
			t.Fatal("attach did not reach the scope gate")
		case <-tick.C:
		}
	}
	if got := goCommands.Load(); got != 0 {
		t.Errorf("Go commands before the scope gate: %d", got)
	}
	if changeDefault {
		config.DefaultProfile = "other"
		if _, err := s.registry.Update(ctx, registered.ID, registered.Revision, config); err != nil {
			t.Fatal(err)
		}
	} else if err := os.WriteFile(module, []byte("module example.test/after\n\ngo 1.26.11\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unlock()
	select {
	case err = <-done:
	case <-ctx.Done():
		t.Fatal("attach did not finish")
	}
	failure, _ := errors.AsType[*contract.Error](err)
	if changeDefault {
		if failure == nil || failure.Data().Code != contract.CodeStaleGeneration ||
			goCommands.Load() != 0 || factory.opens.Load() != 0 {
			t.Fatalf("changed default while waiting: %v, Go commands %d, backend attempts %d",
				err, goCommands.Load(), factory.opens.Load())
		}
		return
	}
	if err == nil || goCommands.Load() == 0 || factory.opens.Load() == 0 {
		t.Fatalf("attach did not resolve and open the current target: %v, Go commands %d, backend attempts %d",
			err, goCommands.Load(), factory.opens.Load())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.contexts) != 1 {
		t.Fatalf("expected only the resolution under the gate, got %d records", len(s.contexts))
	}
	for _, record := range s.contexts {
		if modules := record.Context.Modules; len(modules) != 1 || modules[0].Path != "example.test/after" {
			t.Fatalf("attach used the stale module: %+v", record.Context.Modules)
		}
	}
}

func TestAttachRejectsStaleContextIDBeforeScopeGate(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	s, factory := testService(t)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.test/context\n\ngo 1.26.11\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := project.Config{Name: "before", Root: root, Discovery: "none"}
	registered, err := s.registry.Add(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	current, err := s.resolve(ctx, bridge.Selection{Root: root})
	if err != nil || current == nil {
		t.Fatalf("initial context: %v", err)
	}
	config.Name = "after"
	if _, err := s.registry.Update(ctx, registered.ID, registered.Revision, config); err != nil {
		t.Fatal(err)
	}
	key := current.ProjectID + "\x00" + current.Root + "\x00" + current.Profile.Name
	unlock, err := s.lockScope(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, err := s.Attach(ctx, bridge.Selection{ContextID: current.ID}, "stale")
		done <- err
	}()
	defer func() {
		cancel()
		unlock()
		<-finished
	}()

	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			failure, _ := errors.AsType[*contract.Error](err)
			if failure == nil || failure.Data().Code != contract.CodeStaleGeneration || factory.opens.Load() != 0 {
				t.Fatalf("initially stale context ID reached admission: %v", err)
			}
			return
		case <-ctx.Done():
			t.Fatal("attach did not reject the stale context ID")
		case <-tick.C:
			s.mu.Lock()
			waiting := s.scopeGates[key].users == 2
			s.mu.Unlock()
			if !waiting {
				continue
			}
			// A root-based resolution can refresh the cached record without
			// changing the ID. It must not resurrect an already stale request.
			refreshed, err := s.resolve(ctx, bridge.Selection{Root: root})
			if err != nil || refreshed == nil || refreshed.ID != current.ID || refreshed.ProjectRevision == current.ProjectRevision {
				t.Fatalf("refresh did not preserve the ID across revision changes: %v", err)
			}
			unlock()
			select {
			case err := <-done:
				t.Fatalf("stale context ID waited for a possible refresh: %v (backend attempts: %d)", err, factory.opens.Load())
			case <-ctx.Done():
				t.Fatal("attach did not finish after releasing the scope gate")
			}
		}
	}
}
