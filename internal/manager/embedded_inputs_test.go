package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/watch"
)

// keeperFactory opens sessions that, like a native keeper, accept every
// source-only change through ReconcileSnapshot.
type keeperFactory struct {
	*fakeFactory
	mu         sync.Mutex
	reconciles int
}

func (f *keeperFactory) Open(ctx context.Context, spec Spec, generation uint64, subscriptions *watch.Set) (Session, error) {
	session, err := f.fakeFactory.Open(ctx, spec, generation, subscriptions)
	if err != nil {
		return nil, err
	}
	fake, ok := session.(*fakeSession)
	if !ok {
		return nil, errors.New("fake factory returned an unexpected session")
	}
	return &keeperSession{fakeSession: fake, factory: f, identity: fake.identity}, nil
}

func (f *keeperFactory) reconciled() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reconciles
}

type keeperSession struct {
	*fakeSession
	factory  *keeperFactory
	mu       sync.Mutex
	identity contract.Identity
}

func (s *keeperSession) Identity() contract.Identity {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.identity
}

func (s *keeperSession) ReconcileSnapshot(ctx context.Context, generation uint64, _, _ watch.Snapshot, _ func(context.Context, SnapshotLookup), validate watch.SnapshotValidation) error {
	if err := validate(ctx, nil); err != nil {
		return err
	}
	s.mu.Lock()
	s.identity.Generation = generation
	s.mu.Unlock()
	s.factory.mu.Lock()
	s.factory.reconciles++
	s.factory.mu.Unlock()
	return nil
}

// A keeper started while a go:embed pattern matched nothing keeps that load
// error after the file appears, because gopls reloads package metadata only
// for Go and module files (issue #395). A change to a file that a pattern
// selects must therefore rebuild the keeper, while Go sources and unselected
// files keep the cheap reconciliation.
func TestEmbeddedInputChangeRebuildsNativeKeeper(t *testing.T) {
	c := qt.New(t)
	f := &keeperFactory{fakeFactory: &fakeFactory{register: true}}
	m := newTestManager(t, f, nil)
	spec := fixture(t, "embed")
	write := func(name, text string) {
		t.Helper()
		target := filepath.Join(spec.Root, filepath.FromSlash(name))
		c.Assert(os.MkdirAll(filepath.Dir(target), 0o700), qt.IsNil)
		c.Assert(os.WriteFile(target, []byte(text), 0o600), qt.IsNil)
	}
	write("warpc/warpc.go", "package warpc\n\nimport _ \"embed\"\n\n//go:embed wasm/webp.wasm\nvar webp []byte\n")
	write("warpc/wasm/README.md", "unselected\n")
	lease := acquire(t, m, spec, "hybrid")
	_, _, err := search(t, lease)
	c.Assert(err, qt.IsNil)
	c.Assert(f.snapshot().opens, qt.Equals, 1)

	step := func(name string, change func(), opens, reconciles int) {
		t.Helper()
		change()
		_, metadata, err := search(t, lease)
		c.Assert(err, qt.IsNil, qt.Commentf("%s", name))
		c.Assert(metadata.Fresh, qt.IsTrue, qt.Commentf("%s", name))
		c.Assert(f.snapshot().opens, qt.Equals, opens, qt.Commentf("%s: keeper opens", name))
		c.Assert(f.reconciled(), qt.Equals, reconciles, qt.Commentf("%s: reconciliations", name))
	}
	step("Go source", func() { write("warpc/other.go", "package warpc\n\nfunc Other() {}\n") }, 1, 1)
	step("unselected sibling", func() { write("warpc/wasm/notes.txt", "unselected\n") }, 1, 2)
	step("selected file created", func() { write("warpc/wasm/webp.wasm", "\x00asm") }, 2, 2)
	step("selected file changed", func() { write("warpc/wasm/webp.wasm", "\x00asm\x01") }, 3, 2)
	step("selected file deleted", func() { c.Assert(os.Remove(filepath.Join(spec.Root, "warpc", "wasm", "webp.wasm")), qt.IsNil) }, 4, 2)
	for _, state := range m.Status().Contexts {
		c.Assert(state.State, qt.Equals, "ready")
	}
}
