package supervisor

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/keeper"
)

// A keeper whose backend connection ends before the initial load finishes
// must not be reported as a workspace load failure: the manager keeps that
// code for later callers, while it may restart a backend failure.
func TestBarrierReportsInterruptedInitialLoadAsBackendFailure(t *testing.T) {
	endpoint, backend := net.Pipe()
	identity := contract.Identity{ContextID: "fixture", Generation: 1, BackendEpoch: 1}
	client, err := keeper.New(endpoint, keeper.Options{Root: t.TempDir(), Identity: identity})
	if err != nil {
		t.Fatal(errors.Join(err, backend.Close()))
	}
	t.Cleanup(client.Abort)
	if err := backend.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-client.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("keeper did not observe the closed backend connection")
	}
	session := &Session{keeper: client, spec: SessionSpec{Identity: identity}}
	requireCode(t, session.Barrier(t.Context()), contract.CodeBackendFailure)
}
