package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/contract"
)

// A failed check of the files loses nothing, so the project stays loaded. The
// next check finds the same changes.
func TestSessionSurvivesAFailedCheck(t *testing.T) {
	c := qt.New(t)
	spec := fixture(t, "failed-check")
	f := &plainFactory{fakeFactory: &fakeFactory{register: true}}
	m := newTestManager(t, f, func(o *Options) { o.MaxFiles = 3 })
	lease := acquire(t, m, spec, "agent")
	_, first, err := search(t, lease)
	c.Assert(err, qt.IsNil)

	c.Assert(os.WriteFile(filepath.Join(spec.Root, "new.go"), []byte("package fixture\n"), 0o600), qt.IsNil)
	var many []string
	for _, name := range []string{"a.go", "b.go", "c.go"} {
		many = append(many, filepath.Join(spec.Root, name))
		c.Assert(os.WriteFile(many[len(many)-1], []byte("package fixture\n"), 0o600), qt.IsNil)
	}
	m.sweep()
	status := m.Status()
	c.Assert(status.WatcherFailures, qt.Equals, uint64(1))
	c.Assert(status.Contexts[0].State, qt.Equals, "degraded")
	_, _, err = search(t, lease)
	code(t, err, contract.CodeResourceExhausted)

	for _, name := range many {
		c.Assert(os.Remove(name), qt.IsNil)
	}
	_, metadata, err := search(t, lease)
	c.Assert(err, qt.IsNil)
	c.Assert(metadata.Fresh, qt.IsTrue)
	c.Assert(metadata.Identity.BackendEpoch, qt.Equals, first.Identity.BackendEpoch)
	c.Assert(f.snapshot().opens, qt.Equals, 1)
	c.Assert(f.reconciled(), qt.Equals, 1)
}

// The caller can give up while the session takes the changes. The next request
// delivers them. Only a session that refuses them needs a new load.
func TestSessionSurvivesACanceledRequest(t *testing.T) {
	for _, test := range []struct {
		name   string
		cancel bool
		opens  int
	}{
		{name: "canceled", cancel: true, opens: 1},
		{name: "refused", opens: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := qt.New(t)
			spec := fixture(t, "canceled-check")
			f := &plainFactory{fakeFactory: &fakeFactory{register: true}}
			m := newTestManager(t, f, nil)
			lease := acquire(t, m, spec, "agent")
			_, _, err := search(t, lease)
			c.Assert(err, qt.IsNil)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			deliveries := 0
			f.onNotify = func(ctx context.Context) error {
				deliveries++
				if deliveries > 1 {
					return nil
				}
				if test.cancel {
					cancel()
					<-ctx.Done()
					return ctx.Err()
				}
				return errors.New("too many events")
			}
			c.Assert(os.WriteFile(filepath.Join(spec.Root, "new.go"), []byte("package fixture\n"), 0o600), qt.IsNil)
			_, _, err = lease.CallTool(ctx, &mcp.CallToolParams{Name: "go_search"}, 0)
			if test.cancel {
				code(t, err, contract.CodeCancelled)
				_, _, err = search(t, lease)
				c.Assert(deliveries, qt.Equals, 2)
			}
			c.Assert(err, qt.IsNil)
			c.Assert(f.snapshot().opens, qt.Equals, test.opens)
		})
	}
}
