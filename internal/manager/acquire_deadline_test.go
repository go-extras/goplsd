package manager

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

func TestAcquireUsesInitializationBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		m := newTestManager(t, delayedStartupFactory(), startupBudgets)
		start := time.Now()
		lease, err := m.Acquire(t.Context(), fixture(t, "slow-start"), "client", 0)
		c.Assert(err, qt.IsNil)
		c.Check(time.Since(start), qt.Equals, 2*time.Second)
		c.Check(lease.Release(), qt.IsNil)
		c.Check(m.Status().Pending, qt.Equals, 0)
	})
}

func TestAcquireRespectsEarlierCallerDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		m := newTestManager(t, delayedStartupFactory(), startupBudgets)
		spec := fixture(t, "short-caller")
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		start := time.Now()
		lease, err := m.Acquire(ctx, spec, "client", 0)
		c.Assert(lease, qt.IsNil)
		code(t, err, contract.CodeTimeout)
		c.Check(time.Since(start), qt.Equals, 500*time.Millisecond)
		c.Check(m.Status().Pending, qt.Equals, 0)
	})
}

func delayedStartupFactory() *fakeFactory {
	return &fakeFactory{onOpen: func(ctx context.Context) error {
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		select {
		case <-timer.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
}

func startupBudgets(options *Options) {
	options.RequestTimeout = time.Second
	options.InitializationTimeout = 5 * time.Second
}
