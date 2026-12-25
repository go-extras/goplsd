package manager

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/watch"
)

// plainFactory opens keeper sessions that do not depend on unrelated files.
type plainFactory struct {
	keeperFactory
	during func() error // runs while a session is reconciled
}

func (f *plainFactory) Open(ctx context.Context, spec Spec, generation uint64, subscriptions *watch.Set) (Session, error) {
	session, err := f.keeperFactory.Open(ctx, spec, generation, subscriptions)
	if err != nil {
		return nil, err
	}
	keeper, ok := session.(*keeperSession)
	if !ok {
		return nil, os.ErrInvalid
	}
	return &plainSession{keeperSession: keeper, plain: f}, nil
}

type plainSession struct {
	*keeperSession
	plain *plainFactory
}

func (*plainSession) SameSnapshotInputs(watch.Snapshot, watch.Snapshot) bool { return true }

func (s *plainSession) ReconcileSnapshot(ctx context.Context, generation uint64, previous, inputs watch.Snapshot, inspect func(context.Context, SnapshotLookup), validate watch.SnapshotValidation) error {
	if s.plain.during != nil {
		if err := s.plain.during(); err != nil {
			return err
		}
	}
	return s.keeperSession.ReconcileSnapshot(ctx, generation, previous, inputs, inspect, validate)
}

// A program can write a log or a database all the time. Without a pause between
// its writes, a comparison of all files never finds two equal states.
func TestAnswersWhileAFileChanges(t *testing.T) {
	for _, test := range []struct {
		name string
		file string
		busy bool // The change delays the answer.
	}{
		{name: "log", file: "run.log"},
		{name: "Go source", file: "work.go", busy: true},
		{name: "module file", file: "go.mod", busy: true},
		{name: "configuration file", file: "env.conf", busy: true},
		{name: "embedded file", file: "page.html", busy: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			spec := fixture(t, "busy")
			spec.ConfigurationFiles = []string{filepath.Join(spec.Root, "env.conf")}
			c.Assert(os.WriteFile(filepath.Join(spec.Root, "page.go"), []byte("package fixture\n\nimport _ \"embed\"\n\n//go:embed page.html\nvar page string\n"), 0o600), qt.IsNil)
			writes := 0
			write := func() error {
				writes++
				return os.WriteFile(filepath.Join(spec.Root, test.file), []byte("// "+strconv.Itoa(writes)+"\n"), 0o600)
			}
			c.Assert(write(), qt.IsNil)
			f := &plainFactory{fakeFactory: &fakeFactory{register: true}}
			m := newTestManager(t, f, nil)
			lease := acquire(t, m, spec, "agent")
			_, first, err := search(t, lease)
			c.Assert(err, qt.IsNil)

			// Before the call, during the call, and in the next one again.
			f.onCall = func(_ context.Context, session *fakeSession, _ *mcp.CallToolParams) (*mcp.CallToolResult, error) {
				return nativeResult(session.loaded), write()
			}
			for range 3 {
				c.Assert(write(), qt.IsNil)
				_, metadata, err := search(t, lease)
				if test.busy {
					code(t, err, contract.CodeNotReady)
					return
				}
				c.Assert(err, qt.IsNil)
				c.Assert(metadata.Fresh, qt.IsTrue)
				c.Assert(metadata.Identity, qt.Equals, first.Identity)
			}
			c.Assert(f.snapshot().opens, qt.Equals, 1)
			c.Assert(f.reconciled(), qt.Equals, 0)

			// The log also changes while the session takes an edit.
			f.during = write
			c.Assert(os.WriteFile(filepath.Join(spec.Root, "new.go"), []byte("package fixture\n"), 0o600), qt.IsNil)
			_, metadata, err := search(t, lease)
			c.Assert(err, qt.IsNil)
			c.Assert(metadata.Fresh, qt.IsTrue)
			c.Assert(f.snapshot().opens, qt.Equals, 1)
			c.Assert(f.reconciled(), qt.Equals, 1)
		})
	}
}
