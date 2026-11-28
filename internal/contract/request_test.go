package contract_test

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

// scriptedBackend enters the same dispatch/reply boundary that a future adapter
// must use. It does not interpret gopls progress or simulate protocol readiness.
type scriptedBackend struct {
	started int
}

func (b *scriptedBackend) start(request *contract.Request, capability contract.CancellationCapability) error {
	if err := request.Dispatch(capability); err != nil {
		return err
	}
	b.started++
	return nil
}

func TestCancelledBeforeAdmissionAndDispatch(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	model := coordinator(t, 1)
	ready(t, model)
	peer := new(scriptedBackend)
	before, cancelBefore := context.WithCancel(context.Background())
	cancelBefore()
	request, err := model.Admit(before, identity(1))
	c.Assert(request, qt.IsNil)
	c.Assert(failureCode(t, err), qt.Equals, contract.CodeCancelled)
	queued, cancelQueued := context.WithCancel(context.Background())
	defer cancelQueued()
	request, err = model.Admit(queued, identity(1))
	c.Assert(err, qt.IsNil)
	cancelQueued()
	// Admission itself reaps cancellation even if its callback has not run.
	replacement, err := model.Admit(context.Background(), identity(1))
	c.Assert(err, qt.IsNil)
	<-request.Done()
	c.Assert(failureCode(t, peer.start(request, contract.CancellationSupported)), qt.Equals, contract.CodeCancelled)
	c.Assert(peer.started, qt.Equals, 0)
	c.Assert(request.Outcome().Cancellation.Requested, qt.IsFalse)
	c.Assert(peer.start(replacement, contract.CancellationSupported), qt.IsNil)
	c.Assert(peer.started, qt.Equals, 1)
	c.Assert(replacement.AcceptReply(identity(1), nil), qt.IsNil)
	c.Assert(replacement.Delivered(), qt.IsNil)
}

func TestCancellationCapabilityAndLateReply(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		capability contract.CancellationCapability
	}{
		{name: "supported", capability: contract.CancellationSupported},
		{name: "unsupported", capability: contract.CancellationUnsupported},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			model := coordinator(t, 1)
			ready(t, model)
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			request, err := model.Admit(parent, identity(1))
			c.Assert(err, qt.IsNil)
			peer := new(scriptedBackend)
			c.Assert(peer.start(request, test.capability), qt.IsNil)
			cancel()
			<-request.Done()
			<-request.CancellationRequested()
			c.Assert(request.Outcome().Failure.Code, qt.Equals, contract.CodeCancelled)
			c.Assert(request.Outcome().Cancellation.Requested, qt.IsTrue)
			c.Assert(request.Outcome().Cancellation.Capability, qt.Equals, test.capability)
			c.Assert(request.Outcome().Cancellation.Forwarded, qt.IsFalse)
			c.Assert(request.Outcome().Cancellation.Acknowledged, qt.IsFalse)
			if test.capability == contract.CancellationSupported {
				c.Assert(request.MarkCancellationForwarded(), qt.IsNil)
				c.Assert(request.Outcome().Cancellation.Forwarded, qt.IsTrue)
				c.Assert(request.Outcome().Cancellation.Acknowledged, qt.IsFalse)
				c.Assert(request.MarkCancellationAcknowledged(), qt.IsNil)
				c.Assert(request.Outcome().Cancellation.Acknowledged, qt.IsTrue)
			} else {
				c.Assert(failureCode(t, request.MarkCancellationForwarded()), qt.Equals, contract.CodeUnsupportedBackend)
				c.Assert(request.Outcome().Cancellation.Forwarded, qt.IsFalse)
			}
			c.Assert(failureCode(t, request.AcceptReply(identity(1), nil)), qt.Equals, contract.CodeCancelled)
			c.Assert(peer.started, qt.Equals, 1)
		})
	}
}

func TestOverloadDoesNotWait(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	model := coordinator(t, 1)
	_, err := model.Admit(context.Background(), identity(1))
	c.Assert(err, qt.IsNil)
	request, err := model.Admit(context.Background(), identity(1))
	c.Assert(request, qt.IsNil)
	c.Assert(failureCode(t, err), qt.Equals, contract.CodeOverloaded)
	failure, ok := err.(*contract.Error)
	c.Assert(ok, qt.IsTrue)
	c.Assert(failure.Data().Retryable, qt.IsTrue)
	c.Assert(failure.Data().RetryAfterMillis > 0 && failure.Data().RetryAfterMillis <= 1000, qt.IsTrue)
	c.Assert(model.Status().Pending, qt.Equals, 1)
}

func TestDeadlineCoversEveryStage(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		stage   contract.Stage
		prepare func(*testing.T, *contract.Coordinator)
	}{
		{name: "queue", stage: contract.StageQueued, prepare: ready},
		{name: "initial load", stage: contract.StageInitializing, prepare: func(t *testing.T, model *contract.Coordinator) {
			advance(t, model, contract.EventProcessStarted, contract.EventEndpointReady, contract.EventSessionReady)
		}},
		{name: "refresh", stage: contract.StageRefreshing, prepare: func(t *testing.T, model *contract.Coordinator) {
			ready(t, model)
			advance(t, model, contract.EventDirty)
		}},
		{name: "backend", stage: contract.StageBackend, prepare: ready},
		{name: "delivery", stage: contract.StageDelivery, prepare: ready},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				c := qt.New(t)
				model := coordinator(t, 1)
				test.prepare(t, model)
				request, err := model.Admit(context.Background(), identity(1))
				c.Assert(err, qt.IsNil)
				if test.stage == contract.StageBackend || test.stage == contract.StageDelivery {
					c.Assert(request.Dispatch(contract.CancellationSupported), qt.IsNil)
				}
				if test.stage == contract.StageDelivery {
					c.Assert(request.AcceptReply(identity(1), nil), qt.IsNil)
				}
				<-request.Done() // The synctest clock advances to the one deadline.
				c.Assert(request.Outcome().Failure.Code, qt.Equals, contract.CodeTimeout)
				c.Assert(request.Outcome().Failure.Stage, qt.Equals, test.stage)
				c.Assert(model.Status().Pending, qt.Equals, 0)
			})
		})
	}
}

func TestOneBudgetIncludesFailedReplyDelivery(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		model := coordinator(t, 1)
		request, err := model.Admit(context.Background(), identity(1))
		c.Assert(err, qt.IsNil)
		deadline, ok := request.Context().Deadline()
		c.Assert(ok, qt.IsTrue)
		time.Sleep(4 * time.Second) // Fake setup time, not wall-clock synchronization.
		ready(t, model)
		c.Assert(request.Dispatch(contract.CancellationSupported), qt.IsNil)
		time.Sleep(4 * time.Second)
		c.Assert(request.AcceptReply(identity(1), contract.NewError(contract.CodeWorkspaceLoadFailed, identity(1), nil)), qt.IsNil)
		c.Assert(request.Context().Err(), qt.IsNil)
		remaining, ok := request.Context().Deadline()
		c.Assert(ok, qt.IsTrue)
		c.Assert(remaining.Equal(deadline), qt.IsTrue)
		<-request.Done()
		c.Assert(request.Outcome().Failure.Code, qt.Equals, contract.CodeTimeout)
		c.Assert(request.Outcome().Failure.Stage, qt.Equals, contract.StageDelivery)
		c.Assert(failureCode(t, request.Delivered()), qt.Equals, contract.CodeTimeout)
	})
}

func TestFailedReplyCanBeDeliveredAndRedispatchIsRejected(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	model := coordinator(t, 1)
	ready(t, model)
	request, err := model.Admit(context.Background(), identity(1))
	c.Assert(err, qt.IsNil)
	c.Assert(request.Dispatch(contract.CancellationSupported), qt.IsNil)
	failure := contract.NewError(contract.CodePermissionDenied, identity(1), nil)
	c.Assert(request.AcceptReply(identity(1), failure), qt.IsNil)
	c.Assert(request.Context().Err(), qt.IsNil)
	c.Assert(string(jsonBytes(t, failure.MCPToolError())), qt.Contains, `"isError":true`)
	c.Assert(request.Delivered(), qt.IsNil)
	<-request.Done()
	c.Assert(request.Outcome().Failure.Code, qt.Equals, contract.CodePermissionDenied)
	c.Assert(failureCode(t, request.Dispatch(contract.CancellationSupported)), qt.Equals, contract.CodePermissionDenied)
	second, err := model.Admit(context.Background(), identity(1))
	c.Assert(err, qt.IsNil)
	c.Assert(second.Dispatch(contract.CancellationSupported), qt.IsNil)
	c.Assert(second.AcceptReply(identity(1), nil), qt.IsNil)
	c.Assert(second.Delivered(), qt.IsNil)
	c.Assert(failureCode(t, second.Dispatch(contract.CancellationSupported)), qt.Equals, contract.CodeStaleGeneration)
}

func TestCancellationAndDeliveryHaveOneWinner(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	model := coordinator(t, 1)
	ready(t, model)
	for range 32 {
		parent, cancel := context.WithCancel(context.Background())
		request, err := model.Admit(parent, identity(1))
		c.Assert(err, qt.IsNil)
		c.Assert(request.Dispatch(contract.CancellationSupported), qt.IsNil)
		c.Assert(request.AcceptReply(identity(1), nil), qt.IsNil)
		var group sync.WaitGroup
		var deliveryError error
		group.Go(cancel)
		group.Go(func() { deliveryError = request.Delivered() })
		group.Wait()
		<-request.Done()
		if outcome := request.Outcome(); outcome.Failure == nil {
			c.Assert(deliveryError, qt.IsNil)
		} else {
			c.Assert(outcome.Failure.Code, qt.Equals, contract.CodeCancelled)
			c.Assert(failureCode(t, deliveryError), qt.Equals, contract.CodeCancelled)
		}
		c.Assert(model.Status().Pending, qt.Equals, 0)
	}
}

func TestEarlierCallerDeadlineAndDeliveryFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		model := coordinator(t, 1)
		ready(t, model)
		parent, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		request, err := model.Admit(parent, identity(1))
		c.Assert(err, qt.IsNil)
		c.Assert(request.Dispatch(contract.CancellationSupported), qt.IsNil)
		c.Assert(request.AcceptReply(identity(1), nil), qt.IsNil)
		<-request.Done()
		request.FailDelivery(context.Canceled)
		c.Assert(request.Outcome().Failure.Code, qt.Equals, contract.CodeTimeout)
		c.Assert(request.Outcome().Failure.Stage, qt.Equals, contract.StageDelivery)
	})
}

func TestBrokerReplyFailureUsesAdmittedIdentity(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	model := coordinator(t, 1)
	ready(t, model)
	request, err := model.Admit(context.Background(), identity(1))
	c.Assert(err, qt.IsNil)
	c.Assert(request.Dispatch(contract.CancellationSupported), qt.IsNil)
	failure := contract.NewError(contract.CodePermissionDenied, identity(99), nil)
	c.Assert(request.AcceptReply(identity(1), failure), qt.IsNil)
	c.Assert(request.Delivered(), qt.IsNil)
	c.Assert(request.Outcome().Identity, qt.Equals, identity(1))
	c.Assert(request.Outcome().Failure.Identity, qt.Equals, identity(1))
	c.Assert(failure.Data().Identity, qt.Equals, identity(99))
}
