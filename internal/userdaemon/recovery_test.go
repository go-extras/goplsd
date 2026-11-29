package userdaemon

import (
	"context"
	"os"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/localipc"
)

func TestInterruptedActivationRecoversLastValidInstallation(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"journal", "definition", "state", "registration"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			f := newFixtureManager(t)
			m := f.manager
			_, err := m.Install(t.Context())
			c.Assert(err, qt.IsNil)
			_, err = m.Start(t.Context())
			c.Assert(err, qt.IsNil)
			before, err := m.load()
			c.Assert(err, qt.IsNil)
			c.Assert(os.WriteFile(m.options.Executable, []byte("interrupted-candidate"), 0o600), qt.IsNil)
			candidate, err := m.qualify(t.Context(), m.options)
			c.Assert(err, qt.IsNil)
			c.Assert(m.stage(t.Context(), candidate, m.options), qt.IsNil)
			after := before
			after.Active, after.Previous = candidate, &before.Active
			after.Versions = append(after.Versions, candidate)
			c.Assert(m.writeJournal(activation{Before: before, After: after}), qt.IsNil)
			c.Assert(m.stop(t.Context(), before), qt.IsNil)
			if phase != "journal" {
				c.Assert(m.writeDefinition(after), qt.IsNil)
			}
			if phase == "state" || phase == "registration" {
				c.Assert(m.save(after), qt.IsNil)
			}
			if phase == "registration" {
				c.Assert(m.register(t.Context(), after, true), qt.IsNil)
			}
			_, err = m.Start(t.Context())
			c.Assert(err, qt.ErrorMatches, ".*interrupted activation.*")
			restored, err := m.Rollback(t.Context())
			c.Assert(err, qt.IsNil)
			c.Assert(restored.Version, qt.Equals, before.Active.Version)
			c.Assert(restored.Ready, qt.IsTrue)
			c.Assert(m.noPendingActivation(), qt.IsNil)
			c.Assert(m.checkDefinition(before), qt.IsNil)
		})
	}
}

func TestRuntimeCollisionDoesNotAdoptOrShutdownAnotherService(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	f := newFixtureManager(t)
	m := f.manager
	c.Assert(localipc.Prepare(m.options.RuntimeDir), qt.IsNil)
	foreign, err := localipc.Lock(m.options.RuntimeDir, "broker.lock")
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(foreign.Close(), qt.IsNil) })
	shutdownCalls := 0
	m.shutdown = func(context.Context, string) error { shutdownCalls++; return nil }
	_, err = m.Install(t.Context())
	c.Assert(err, qt.ErrorMatches, ".*runtime directory already belongs to an active service.*")
	c.Assert(shutdownCalls, qt.Equals, 0)
	status, err := m.Uninstall(t.Context(), false)
	c.Assert(err, qt.IsNil)
	c.Assert(status.Installed, qt.IsFalse)
	c.Assert(shutdownCalls, qt.Equals, 0)
}

func TestStopLatchRejectsLateStartupBeforeLoadingState(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	f := newFixtureManager(t)
	m := f.manager
	c.Assert(localipc.Prepare(m.options.InstallDir), qt.IsNil)
	c.Assert(m.requestStop(), qt.IsNil)
	// There is deliberately no manifest or executable: a late scheduled launch
	// must finish before loading either, including after uninstall removed state.
	c.Assert(m.Run(t.Context(), nil), qt.IsNil)
	lock, err := localipc.Lock(m.options.InstallDir, "run.lock")
	c.Assert(err, qt.IsNil)
	c.Assert(lock.Close(), qt.IsNil)
	c.Assert(m.allowStart(), qt.IsNil)
	_, err = m.load()
	c.Assert(err, qt.ErrorIs, os.ErrNotExist)
}
