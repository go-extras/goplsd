package watch

import (
	"context"
	"sync"
)

// CheckoutObservations lets all users of one scope share its walks and
// watches. The indexed context of a checkout, the engine session beside it and
// each editor session look at the same files. The zero value is ready to use.
type CheckoutObservations struct {
	mu     sync.Mutex
	shared map[*sharedCheckout]struct{}
}

type sharedCheckout struct {
	options     Options
	observation *Observation[Snapshot]
	// users holds the scan function of each user. The mutex of
	// CheckoutObservations guards it.
	users map[*checkoutUser]struct{}
}

type checkoutUser struct{ onScan func(Snapshot) }

// Observe returns an observation of a pinned scope. The first user of the
// scope can give a verified inventory, so that the first scan only compares it.
// onScan, if any, gets each scan of the scope, whoever asked for it. The
// watches end when the last user closes its observation.
func (c *CheckoutObservations) Observe(options Options, first Snapshot, onScan func(Snapshot)) *Observation[Snapshot] {
	user := &checkoutUser{onScan: onScan}
	c.mu.Lock()
	shared := c.find(options)
	if shared == nil {
		shared = &sharedCheckout{options: options, users: make(map[*checkoutUser]struct{})}
		shared.observation = NewCheckoutSnapshotObservation(options, first, func(snapshot Snapshot) { c.report(shared, snapshot) })
		if c.shared == nil {
			c.shared = make(map[*sharedCheckout]struct{})
		}
		c.shared[shared] = struct{}{}
	}
	shared.users[user] = struct{}{}
	c.mu.Unlock()

	// The scan of this user begins after its callers have asked, and then
	// asks for a scan that begins later still. The callers have already waited
	// for each other, so the shared observation starts at once.
	atOnce := func(context.Context) error { return nil }
	observation := newObservationWithCleanup(func(ctx context.Context) (Snapshot, error) {
		return shared.observation.observe(ctx, atOnce, false)
	}, func() { c.leave(shared, user) })
	observation.pollScan = func(ctx context.Context) (Snapshot, error) {
		return shared.observation.observe(ctx, atOnce, true)
	}
	observation.fullScans = shared.observation.fullScans
	observation.startDelay = shared.observation.startDelay
	return observation
}

// Observed reports whether the scope has a user already.
func (c *CheckoutObservations) Observed(options Options) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.find(options) != nil
}

func (c *CheckoutObservations) find(options Options) *sharedCheckout {
	for shared := range c.shared {
		if shared.options.SamePinnedScope(options) {
			return shared
		}
	}
	return nil
}

func (c *CheckoutObservations) report(shared *sharedCheckout, snapshot Snapshot) {
	c.mu.Lock()
	var reports []func(Snapshot)
	for user := range shared.users {
		if user.onScan != nil {
			reports = append(reports, user.onScan)
		}
	}
	c.mu.Unlock()
	for _, report := range reports {
		report(snapshot)
	}
}

func (c *CheckoutObservations) leave(shared *sharedCheckout, user *checkoutUser) {
	c.mu.Lock()
	delete(shared.users, user)
	last := len(shared.users) == 0
	if last {
		delete(c.shared, shared)
	}
	c.mu.Unlock()
	if last {
		shared.observation.Close()
	}
}
