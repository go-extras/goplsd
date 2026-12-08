package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"

	"github.com/go-extras/goplsd/internal/contract"
)

// The native test client repeats only an initialize that the daemon refused
// with not_ready; every other failure must still fail the test.
func TestNativeClientRetriesOnlyNotReady(t *testing.T) {
	c := qt.New(t)
	initializeFailure := func(code contract.Code) error {
		wire := contract.NewError(code, contract.Identity{}, nil).LSPError()
		data, err := json.Marshal(wire.Data)
		c.Assert(err, qt.IsNil)
		// The MCP SDK wraps the initialize reply this way.
		return fmt.Errorf("calling %q: %w", "initialize", &jsonrpc.Error{Code: int64(wire.Code), Message: wire.Message, Data: data})
	}
	c.Check(notReadyFailure(initializeFailure(contract.CodeNotReady)), qt.IsTrue)
	c.Check(notReadyFailure(initializeFailure(contract.CodeTimeout)), qt.IsFalse)
	c.Check(notReadyFailure(initializeFailure(contract.CodeWorkspaceLoadFailed)), qt.IsFalse)
	c.Check(notReadyFailure(&jsonrpc.Error{Code: -32803, Message: "no data"}), qt.IsFalse)
	c.Check(notReadyFailure(errors.New("connection closed")), qt.IsFalse)
}
