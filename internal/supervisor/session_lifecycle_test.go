package supervisor

import (
	"context"
	"errors"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/backend"
	"github.com/go-extras/goplsd/internal/contract"
)

func TestEditorOnlyIdleExpiryReclaimsCapacityAndPinsActiveEditors(t *testing.T) {
	c := qt.New(t)
	p := lifecyclePool(t, 1)
	p.options.IdleTTL = time.Second
	proc := gatedProcess(t)
	proc.editors = map[*EditorSession]struct{}{{ready: true}: {}}
	proc.idleAt = time.Now().Add(-time.Hour)
	e := readyEntry(proc)
	p.entries["editor-only"] = e
	c.Assert(p.Status()[0].State, qt.Equals, "ready")
	p.expireIdle(time.Now())
	c.Assert(e.draining, qt.IsFalse)
	proc.mu.Lock()
	clear(proc.editors)
	proc.idleAt = time.Time{}
	proc.markIdleLocked(time.Now())
	proc.mu.Unlock()
	p.expireIdle(time.Now())
	c.Assert(e.draining, qt.IsFalse)
	p.expireIdle(time.Now().Add(2 * time.Second))
	c.Assert(e.draining, qt.IsTrue)
	close(proc.done)
	close(proc.stopped)
	select {
	case <-e.drained:
	case <-time.After(time.Second):
		t.Fatal("editor-only idle drain was not joined")
	}
	attempted := errors.New("next profile launch reached")
	p.launchBackend = func(context.Context, Options, SessionSpec, *backend.Executable, uint64) (*process, error) {
		return nil, attempted
	}
	_, err := p.Open(t.Context(), lifecycleSpec(p, "next-profile"))
	c.Assert(err, qt.ErrorIs, attempted)
}

func TestNativeSessionBudgetCountsEditorAndKeeperReservations(t *testing.T) {
	c := qt.New(t)
	p := lifecyclePool(t, 1)
	p.options.MaxSessionsPerShard = 2
	proc := gatedProcess(t)
	p.entries["shared"] = readyEntry(proc)
	_, editorRelease, err := p.reserveProcess(t.Context(), lifecycleSpec(p, "shared"))
	c.Assert(err, qt.IsNil)
	_, keeperRelease, err := p.reserveProcess(t.Context(), lifecycleSpec(p, "shared"))
	c.Assert(err, qt.IsNil)
	_, _, err = p.reserveProcess(t.Context(), lifecycleSpec(p, "shared"))
	requireCode(t, err, contract.CodeResourceExhausted)
	editorRelease()
	editorRelease() // The cleanup paths may race; reservation release is once-only.
	keeperRelease()
	c.Assert(proc.uses, qt.Equals, 2)
	c.Assert(proc.pending, qt.Equals, 0)
	attempted := errors.New("budget caused a fresh process")
	p.launchBackend = func(context.Context, Options, SessionSpec, *backend.Executable, uint64) (*process, error) {
		return nil, attempted
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := p.reserveProcess(t.Context(), lifecycleSpec(p, "shared"))
		done <- err
	}()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	for {
		p.mu.Lock()
		draining := p.entries["shared"].draining
		p.mu.Unlock()
		if draining {
			break
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatal("exhausted idle process was not drained")
		}
	}
	// The slot remains owned while the exhausted process is draining. Only
	// observed process completion permits the replacement launch.
	close(proc.done)
	close(proc.stopped)
	c.Assert(<-done, qt.ErrorIs, attempted)
}

func TestPendingEditorOpenPinsIdleAndAutomaticDiskDrain(t *testing.T) {
	c := qt.New(t)
	p := lifecyclePool(t, 1)
	p.options.IdleTTL = time.Nanosecond
	proc := gatedProcess(t)
	proc.idleAt = time.Now().Add(-time.Hour)
	e := readyEntry(proc)
	p.entries["pending"] = e
	_, release, err := p.reserveProcess(t.Context(), lifecycleSpec(p, "pending"))
	c.Assert(err, qt.IsNil)
	p.expireIdle(time.Now().Add(time.Hour))
	c.Assert(e.draining, qt.IsFalse)
	drained, err := p.TryDrainIdleShard(t.Context(), "pending")
	c.Assert(err, qt.IsNil)
	c.Assert(drained, qt.IsFalse)
	release()
	close(proc.done)
	close(proc.stopped)
}
