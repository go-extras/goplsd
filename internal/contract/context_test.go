package contract_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

func identity(generation uint64) contract.Identity {
	return contract.Identity{ContextID: "context-1", BackendEpoch: 1, Generation: generation}
}

func coordinator(t *testing.T, limit int) *contract.Coordinator {
	t.Helper()
	c := qt.New(t)
	model, err := contract.New(identity(1), contract.Selection{Root: contract.RootGo}, contract.Limits{MaxPending: limit, RequestTimeout: 10 * time.Second})
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() {
		state := model.Status().State
		if state != contract.StateInactive && state != contract.StateRetiring {
			c.Assert(model.Apply(model.Status().Identity, contract.EventRetire, nil), qt.IsNil)
		}
	})
	return model
}

func advance(t *testing.T, model *contract.Coordinator, events ...contract.Event) {
	t.Helper()
	c := qt.New(t)
	for _, event := range events {
		c.Assert(model.Apply(model.Status().Identity, event, nil), qt.IsNil, qt.Commentf("event %s", event))
	}
}

func ready(t *testing.T, model *contract.Coordinator) {
	t.Helper()
	advance(t, model, contract.EventProcessStarted, contract.EventEndpointReady, contract.EventSessionReady, contract.EventWorkspaceLoaded, contract.EventFresh)
}

func failureCode(t *testing.T, err error) contract.Code {
	t.Helper()
	c := qt.New(t)
	var failure *contract.Error
	c.Assert(err, qt.ErrorAs, &failure)
	return failure.Data().Code
}

func jsonBytes(t *testing.T, value any) []byte {
	t.Helper()
	c := qt.New(t)
	data, err := json.Marshal(value)
	c.Assert(err, qt.IsNil)
	return data
}

func TestInactiveMCPInitialization(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	model, err := contract.New(contract.Identity{}, contract.Selection{Automatic: true, Root: contract.RootNonGo}, contract.Limits{MaxPending: 1, RequestTimeout: time.Second})
	c.Assert(err, qt.IsNil)
	initialization, tools, err := model.InactiveMCP("2025-11-25", "dev")
	c.Assert(err, qt.IsNil)
	response := jsonBytes(t, map[string]any{"jsonrpc": "2.0", "id": 1, "result": initialization})
	var decoded struct {
		Result contract.MCPInitialization `json:"result"`
	}
	c.Assert(json.Unmarshal(response, &decoded), qt.IsNil)
	c.Assert(decoded.Result.ServerInfo.Name, qt.Equals, "goplsd")
	c.Assert(decoded.Result.ProtocolVersion, qt.Equals, "2025-11-25")
	c.Assert(decoded.Result.Instructions, qt.Contains, "Inactive")
	c.Assert(string(response), qt.Contains, `"tools":{}`)
	c.Assert(string(response), qt.Contains, `"state":"inactive"`)
	c.Assert(string(response), qt.Contains, `"reason":"non_go_workspace"`)
	c.Assert(string(jsonBytes(t, map[string]any{"jsonrpc": "2.0", "id": 2, "result": tools})), qt.Equals, `{"id":2,"jsonrpc":"2.0","result":{"tools":[]}}`)
	c.Assert(model.Status().Readiness.ProcessStarted, qt.IsFalse)
	request, err := model.Admit(context.Background(), contract.Identity{})
	c.Assert(request, qt.IsNil)
	c.Assert(failureCode(t, err), qt.Equals, contract.CodeNotReady)
	c.Assert(failureCode(t, model.Apply(contract.Identity{}, contract.EventProcessStarted, nil)), qt.Equals, contract.CodeInvalidConfiguration)
	c.Assert(model.Status().State, qt.Equals, contract.StateInactive)
}

func TestExplicitInvalidSelection(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		selection contract.Selection
	}{
		{name: "explicit non-Go root", selection: contract.Selection{Root: contract.RootNonGo}},
		{name: "explicit missing root", selection: contract.Selection{Root: contract.RootUnavailable}},
		{name: "automatic missing root is not a valid non-Go directory", selection: contract.Selection{Automatic: true, Root: contract.RootUnavailable}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			model, err := contract.New(identity(1), test.selection, contract.Limits{MaxPending: 1, RequestTimeout: time.Second})
			c.Assert(model, qt.IsNil)
			c.Assert(failureCode(t, err), qt.Equals, contract.CodeUnavailableRoot)
		})
	}
}

func TestReadinessRequiresDistinctEvidence(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	model := coordinator(t, 1)
	request, err := model.Admit(context.Background(), identity(1))
	c.Assert(err, qt.IsNil)
	c.Assert(failureCode(t, model.Apply(identity(1), contract.EventFresh, nil)), qt.Equals, contract.CodeInvalidConfiguration)
	advance(t, model, contract.EventProcessStarted)
	c.Assert(model.Status().Readiness.EndpointReady, qt.IsFalse)
	advance(t, model, contract.EventEndpointReady)
	c.Assert(model.Status().Readiness.SessionReady, qt.IsFalse)
	advance(t, model, contract.EventSessionReady)
	c.Assert(model.Status().State, qt.Equals, contract.StateLoading)
	c.Assert(failureCode(t, request.Dispatch(contract.CancellationSupported)), qt.Equals, contract.CodeNotReady)
	// Native progress end is intentionally not an accepted readiness event.
	c.Assert(failureCode(t, model.Apply(identity(1), contract.Event("native_progress_end"), nil)), qt.Equals, contract.CodeInvalidConfiguration)
	c.Assert(model.Status().Readiness.WorkspaceLoaded, qt.IsFalse)
	advance(t, model, contract.EventWorkspaceLoaded)
	c.Assert(model.Status().State, qt.Equals, contract.StateLoading)
	advance(t, model, contract.EventFresh)
	c.Assert(request.Dispatch(contract.CancellationSupported), qt.IsNil)
	c.Assert(request.AcceptReply(identity(1), nil), qt.IsNil)
	c.Assert(request.Delivered(), qt.IsNil)
	<-request.Done()
	c.Assert(request.Outcome().Failure, qt.IsNil)
	advance(t, model, contract.EventDirty)
	c.Assert(model.Status().State, qt.Equals, contract.StateDegraded)
	c.Assert(model.Status().Readiness.WorkspaceLoaded, qt.IsTrue)
	c.Assert(model.Status().Readiness.Fresh, qt.IsFalse)
	advance(t, model, contract.EventFresh)
	c.Assert(model.Status().State, qt.Equals, contract.StateReady)
}

func TestInitializationAndLoadFailure(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		events []contract.Event
		fail   contract.Event
		code   contract.Code
	}{
		{name: "session initialization", events: []contract.Event{contract.EventProcessStarted, contract.EventEndpointReady}, fail: contract.EventSessionFailed, code: contract.CodeBackendFailure},
		{name: "initial workspace load", events: []contract.Event{contract.EventProcessStarted, contract.EventEndpointReady, contract.EventSessionReady}, fail: contract.EventLoadFailed, code: contract.CodeWorkspaceLoadFailed},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			model := coordinator(t, 1)
			request, err := model.Admit(context.Background(), identity(1))
			c.Assert(err, qt.IsNil)
			advance(t, model, test.events...)
			c.Assert(model.Apply(identity(1), test.fail, errors.New("untrusted backend output")), qt.IsNil)
			<-request.Done()
			c.Assert(request.Outcome().Failure.Code, qt.Equals, test.code)
			c.Assert(model.Status().State, qt.Equals, contract.StateFailed)
			c.Assert(model.Status().Readiness.WorkspaceLoaded, qt.IsFalse)
			c.Assert(string(jsonBytes(t, model.Status())), qt.Not(qt.Contains), "untrusted backend output")
		})
	}
}

func TestConfigurationRepairRequiresNewGeneration(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	model := coordinator(t, 2)
	old, err := model.Admit(context.Background(), identity(1))
	c.Assert(err, qt.IsNil)
	advance(t, model, contract.EventConfigurationInvalid)
	<-old.Done()
	c.Assert(old.Outcome().Failure.Code, qt.Equals, contract.CodeInvalidConfiguration)
	c.Assert(failureCode(t, model.Restart(identity(1), contract.Selection{Root: contract.RootGo})), qt.Equals, contract.CodeStaleGeneration)
	c.Assert(model.Restart(identity(2), contract.Selection{Root: contract.RootGo}), qt.IsNil)
	ready(t, model)
	current, err := model.Admit(context.Background(), identity(2))
	c.Assert(err, qt.IsNil)
	c.Assert(current.Dispatch(contract.CancellationSupported), qt.IsNil)
	c.Assert(failureCode(t, current.AcceptReply(identity(1), nil)), qt.Equals, contract.CodeStaleGeneration)
	c.Assert(model.Status().Pending, qt.Equals, 1)
	c.Assert(current.AcceptReply(identity(2), nil), qt.IsNil)
	c.Assert(current.Delivered(), qt.IsNil)
	c.Assert(current.Outcome().Failure, qt.IsNil)
	c.Assert(old.Outcome().Failure.Code, qt.Equals, contract.CodeInvalidConfiguration)
}

func TestRetiredGenerationAndBackendDisconnect(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		event contract.Event
		code  contract.Code
	}{
		{name: "retirement", event: contract.EventRetire, code: contract.CodeStaleGeneration},
		{name: "backend disconnect", event: contract.EventBackendDisconnected, code: contract.CodeBackendFailure},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			model := coordinator(t, 1)
			ready(t, model)
			request, err := model.Admit(context.Background(), identity(1))
			c.Assert(err, qt.IsNil)
			c.Assert(request.Dispatch(contract.CancellationSupported), qt.IsNil)
			advance(t, model, test.event)
			<-request.Done()
			c.Assert(request.Outcome().Failure.Code, qt.Equals, test.code)
			c.Assert(failureCode(t, request.AcceptReply(identity(1), nil)), qt.Equals, test.code)
			c.Assert(model.Status().Pending, qt.Equals, 0)
		})
	}
}

func TestNonGoRebindDoesNotReuseAnOldGeneration(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	model := coordinator(t, 1)
	advance(t, model, contract.EventRetire, contract.EventStopped)
	c.Assert(model.Restart(identity(2), contract.Selection{Automatic: true, Root: contract.RootNonGo}), qt.IsNil)
	c.Assert(failureCode(t, model.Restart(identity(1), contract.Selection{Root: contract.RootGo})), qt.Equals, contract.CodeStaleGeneration)
	c.Assert(model.Restart(identity(3), contract.Selection{Root: contract.RootGo}), qt.IsNil)
}

func TestLateStateEvidenceCannotInitializeANewGeneration(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	model := coordinator(t, 1)
	advance(t, model, contract.EventConfigurationInvalid)
	c.Assert(model.Restart(identity(2), contract.Selection{Root: contract.RootGo}), qt.IsNil)
	advance(t, model, contract.EventProcessStarted, contract.EventEndpointReady, contract.EventSessionReady)
	c.Assert(failureCode(t, model.Apply(identity(1), contract.EventWorkspaceLoaded, nil)), qt.Equals, contract.CodeStaleGeneration)
	c.Assert(model.Status().Readiness.WorkspaceLoaded, qt.IsFalse)
	advance(t, model, contract.EventWorkspaceLoaded)
	c.Assert(failureCode(t, model.Apply(identity(1), contract.EventFresh, nil)), qt.Equals, contract.CodeStaleGeneration)
	c.Assert(model.Status().State, qt.Equals, contract.StateLoading)
	advance(t, model, contract.EventFresh)
	c.Assert(model.Status().State, qt.Equals, contract.StateReady)
}
