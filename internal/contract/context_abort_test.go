package contract

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"
)

func TestCoordinatorAbortPreservesRequestExpiry(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name             string
		event            Event
		liveFailure      Code
		liveCancellation bool
	}{
		{name: "backend disconnect", event: EventBackendDisconnected, liveFailure: CodeBackendFailure},
		{name: "retirement", event: EventRetire, liveFailure: CodeStaleGeneration, liveCancellation: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				c := qt.New(t)
				identity := Identity{ContextID: "checkout-a", BackendEpoch: 1, Generation: 1}
				model, err := New(identity, Selection{Root: RootGo}, Limits{MaxPending: 3, RequestTimeout: 10 * time.Second})
				c.Assert(err, qt.IsNil)
				for _, event := range []Event{EventProcessStarted, EventEndpointReady, EventSessionReady, EventWorkspaceLoaded, EventFresh} {
					c.Assert(model.Apply(identity, event, nil), qt.IsNil)
				}

				cancelledParent, cancel := context.WithCancel(context.Background())
				defer cancel()
				deadlineParent, cancelDeadline := context.WithTimeout(context.Background(), time.Second)
				defer cancelDeadline()
				cancelled, err := model.Admit(cancelledParent, identity)
				c.Assert(err, qt.IsNil)
				expired, err := model.Admit(deadlineParent, identity)
				c.Assert(err, qt.IsNil)
				live, err := model.Admit(context.Background(), identity)
				c.Assert(err, qt.IsNil)
				for _, request := range []*Request{cancelled, expired, live} {
					c.Assert(request.Dispatch(CancellationSupported), qt.IsNil)
				}
				c.Assert(expired.AcceptReply(identity, nil), qt.IsNil)

				// Delay expiry handling without a scheduler race: the contexts still
				// expire, but their AfterFunc callbacks cannot win the coordinator lock.
				c.Assert(cancelled.stop(), qt.IsTrue)
				c.Assert(expired.stop(), qt.IsTrue)
				cancel()
				<-expired.Context().Done() // The synctest clock expires the delivery deadline.
				c.Assert(cancelled.Context().Err(), qt.Equals, context.Canceled)
				c.Assert(expired.Context().Err(), qt.Equals, context.DeadlineExceeded)
				c.Assert(live.Context().Err(), qt.IsNil)
				c.Assert(model.Status().Pending, qt.Equals, 3)

				c.Assert(model.Apply(identity, test.event, nil), qt.IsNil)
				<-cancelled.Done()
				<-expired.Done()
				<-live.Done()
				c.Assert(model.Status().Pending, qt.Equals, 0)

				cancelledOutcome := cancelled.Outcome()
				c.Assert(cancelledOutcome.Failure.Code, qt.Equals, CodeCancelled)
				c.Assert(cancelledOutcome.Failure.Stage, qt.Equals, StageBackend)
				c.Assert(cancelledOutcome.Cancellation.Requested, qt.IsTrue)
				c.Assert(cancelled.failure.MCPToolError(), qt.IsNil)

				expiredOutcome := expired.Outcome()
				c.Assert(expiredOutcome.Failure.Code, qt.Equals, CodeTimeout)
				c.Assert(expiredOutcome.Failure.Stage, qt.Equals, StageDelivery)
				c.Assert(expiredOutcome.Cancellation.Requested, qt.IsFalse)
				c.Assert(expired.failure.MCPToolError().IsError, qt.IsTrue)

				liveOutcome := live.Outcome()
				c.Assert(liveOutcome.Failure.Code, qt.Equals, test.liveFailure)
				c.Assert(liveOutcome.Failure.Stage, qt.Equals, StageBackend)
				c.Assert(liveOutcome.Cancellation.Requested, qt.Equals, test.liveCancellation)
			})
		})
	}
}
