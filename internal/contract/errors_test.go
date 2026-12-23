package contract_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
)

func TestBrokerFailuresHaveTransportSpecificEnvelopes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		code contract.Code
		lsp  int
	}{
		{name: "invalid configuration", code: contract.CodeInvalidConfiguration, lsp: -32602},
		{name: "configuration conflict", code: contract.CodeConflict, lsp: -32602},
		{name: "unsupported backend", code: contract.CodeUnsupportedBackend, lsp: -32803},
		{name: "unavailable root", code: contract.CodeUnavailableRoot, lsp: -32602},
		{name: "unknown context", code: contract.CodeUnknownContext, lsp: -32602},
		{name: "ambiguous context", code: contract.CodeAmbiguousContext, lsp: -32602},
		{name: "stale generation", code: contract.CodeStaleGeneration, lsp: -32803},
		{name: "semantic not ready", code: contract.CodeNotReady, lsp: -32803},
		{name: "workspace load failure", code: contract.CodeWorkspaceLoadFailed, lsp: -32803},
		{name: "cache unavailable", code: contract.CodeCacheUnavailable, lsp: -32803},
		{name: "module inputs unavailable", code: contract.CodeModuleInputsUnavailable, lsp: -32803},
		{name: "workspace checksum missing", code: contract.CodeWorkspaceChecksumMissing, lsp: -32803},
		{name: "toolchain unavailable", code: contract.CodeToolchainUnavailable, lsp: -32803},
		{name: "backend failure", code: contract.CodeBackendFailure, lsp: -32803},
		{name: "permission denied", code: contract.CodePermissionDenied, lsp: -32803},
		{name: "timeout", code: contract.CodeTimeout, lsp: -32803},
		{name: "cancellation", code: contract.CodeCancelled, lsp: -32800},
		{name: "resource exhausted", code: contract.CodeResourceExhausted, lsp: -32803},
		{name: "overloaded", code: contract.CodeOverloaded, lsp: -32803},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			failure := contract.NewError(test.code, identity(1), nil)
			wire := jsonBytes(t, map[string]any{"jsonrpc": "2.0", "id": "request-1", "error": failure.LSPError()})
			var lsp struct {
				Error contract.RPCError `json:"error"`
			}
			c.Assert(json.Unmarshal(wire, &lsp), qt.IsNil)
			c.Assert(lsp.Error.Code, qt.Equals, test.lsp)
			c.Assert(lsp.Error.Data.Code, qt.Equals, test.code)
			c.Assert(lsp.Error.Data.Identity, qt.Equals, identity(1))
			c.Assert(string(wire), qt.Not(qt.Contains), `"result":`)
			tool := failure.MCPToolError()
			if test.code == contract.CodeCancelled {
				c.Assert(tool, qt.IsNil) // Cancelled MCP requests suppress late responses.
				return
			}
			wire = jsonBytes(t, map[string]any{"jsonrpc": "2.0", "id": "request-1", "result": tool})
			var mcp struct {
				Result contract.MCPToolResult `json:"result"`
			}
			c.Assert(json.Unmarshal(wire, &mcp), qt.IsNil)
			c.Assert(mcp.Result.IsError, qt.IsTrue)
			c.Assert(mcp.Result.Meta[contract.ErrorMetadataKey].Code, qt.Equals, test.code)
			c.Assert(mcp.Result.Content, qt.HasLen, 1)
			c.Assert(mcp.Result.Content[0].Type, qt.Equals, "text")
			c.Assert(string(wire), qt.Not(qt.Contains), `"error":`)
		})
	}
}

func TestExpiredToolCallSaysWhatToDo(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	expired := contract.NewError(contract.CodeTimeout, identity(1), nil)
	result := expired.MCPToolError()
	c.Assert(result.Content[0].Text, qt.Contains, "Repeat it")
	c.Assert(result.Meta[contract.ErrorMetadataKey], qt.Equals, expired.Data())
	c.Assert(expired.Data().Message, qt.Equals, "end-to-end request deadline expired")
	// A more exact message stays.
	starting := contract.NewInitializationTimeout(identity(1), nil)
	c.Assert(starting.MCPToolError().Content[0].Text, qt.Equals, starting.Data().Message)
}

func TestProtocolErrorsAreNotToolResults(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		fault contract.ProtocolFault
		code  int
	}{
		{name: "malformed JSON", fault: contract.ProtocolMalformedJSON, code: -32700},
		{name: "invalid request", fault: contract.ProtocolInvalidRequest, code: -32600},
		{name: "unknown method", fault: contract.ProtocolUnknownMethod, code: -32601},
		{name: "unknown tool", fault: contract.ProtocolUnknownTool, code: -32602},
		{name: "LSP before initialize", fault: contract.ProtocolNotInitialized, code: -32002},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			wire := jsonBytes(t, map[string]any{"jsonrpc": "2.0", "id": nil, "error": contract.ProtocolError(test.fault)})
			var response struct {
				Error contract.RPCError `json:"error"`
			}
			c.Assert(json.Unmarshal(wire, &response), qt.IsNil)
			c.Assert(response.Error.Code, qt.Equals, test.code)
			c.Assert(response.Error.Data, qt.IsNil)
			c.Assert(string(wire), qt.Not(qt.Contains), `"isError":`)
			c.Assert(string(wire), qt.Not(qt.Contains), `"result":`)
		})
	}
}

func TestFailuresRetainCausesWithoutLeakingDetails(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	secret := "TOKEN=private-environment-value source-file-contents backend-transcript"
	cause := errors.New(strings.Repeat(secret, 1000))
	failure := contract.NewError(contract.CodeBackendFailure, identity(1), cause)
	c.Assert(failure, qt.ErrorIs, cause)
	c.Assert(failure.Error(), qt.Not(qt.Contains), secret)
	wire := jsonBytes(t, failure)
	c.Assert(len(wire) < 1024, qt.IsTrue)
	c.Assert(string(wire), qt.Not(qt.Contains), secret)
	c.Assert(string(jsonBytes(t, failure.LSPError())), qt.Not(qt.Contains), secret)
	c.Assert(string(jsonBytes(t, failure.MCPToolError())), qt.Not(qt.Contains), secret)
	invalidIdentity := contract.Identity{ContextID: "/private/project/path", BackendEpoch: 1, Generation: 1}
	c.Assert(contract.NewError(contract.CodeUnavailableRoot, invalidIdentity, cause).Data().Identity, qt.Equals, contract.Identity{})
	// The returned DTO can be changed without mutating the original error.
	data := failure.Data()
	data.Message = secret
	c.Assert(failure.Data().Message, qt.Not(qt.Equals), secret)
}
