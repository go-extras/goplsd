package feasibility

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	stock "github.com/go-extras/goplsd/internal/backend"
)

const nativeCallTimeout = 20 * time.Second

type nativeSession interface {
	ListTools(context.Context, *mcp.ListToolsParams) (*mcp.ListToolsResult, error)
	CallTool(context.Context, *mcp.CallToolParams) (*mcp.CallToolResult, error)
	InitializeResult() *mcp.InitializeResult
	Close() error
	Wait() error
}

// nativePeer uses the production adapter and native tool schemas. It does not adapt
// LSP results or add a tool namespace, and never applies the returned rename.
type nativePeer struct {
	name      string
	endpoint  string
	session   nativeSession
	transport *http.Transport
	cancel    context.CancelFunc
	abort     context.CancelFunc
	evidence  *evidence
	retired   bool
	closeOnce sync.Once
	closed    chan struct{}
	closeErr  error
}

func nativeHTTPTransport() *http.Transport {
	return &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		ResponseHeaderTimeout: 5 * time.Second,
		IdleConnTimeout:       5 * time.Second,
		MaxConnsPerHost:       8,
	}
}

func attachNative(ctx context.Context, name string, adapter *stock.Adapter, handle stock.Handle, e *evidence, log *boundedLog) (*nativePeer, error) {
	endpoint, err := adapter.Endpoint(ctx, handle)
	if err != nil {
		return nil, err
	}
	started := time.Now()
	session, err := adapter.ConnectMCP(ctx, handle, log)
	if err != nil {
		e.record("mcp.attach.failed", map[string]any{"peer": name, "endpoint": endpoint, "error": err.Error(), "duration_ms": time.Since(started).Milliseconds(), "production_adapter": true})
		return nil, err
	}
	p := &nativePeer{name: name, endpoint: endpoint, session: session, cancel: func() {}, abort: func() { adapter.RetireSession(handle) }, evidence: e, closed: make(chan struct{})}
	e.record("mcp.attach", map[string]any{"peer": name, "endpoint": endpoint, "initialize": session.InitializeResult(), "duration_ms": time.Since(started).Milliseconds(), "production_adapter": true, "handle": handle})
	return p, nil
}

// attachRetirementControl bypasses the adapter only to verify that stock itself
// refuses an already-retired endpoint. It is never used for successful semantic
// queries or as an alternate route after the production adapter refuses work.
func attachRetirementControl(ctx context.Context, name, endpoint string, e *evidence, log *boundedLog) (*nativePeer, error) {
	release, err := stock.LookupRelease(e.version)
	if err != nil {
		return nil, err
	}
	connectionCtx, cancel := context.WithCancel(ctx)
	transport := nativeHTTPTransport()
	client := mcp.NewClient(&mcp.Implementation{Name: "goplsd-feasibility", Version: "s02"}, nil)
	started := time.Now()
	session, err := client.Connect(connectionCtx, &mcp.LoggingTransport{
		Transport: &mcp.SSEClientTransport{Endpoint: endpoint, HTTPClient: &http.Client{Transport: transport}, MaxEventSize: evidenceLimit},
		Writer:    log,
	}, &mcp.ClientSessionOptions{ProtocolVersion: release.MCPProtocolVersion})
	if err != nil {
		cancel()
		transport.CloseIdleConnections()
		e.record("mcp.attach.failed", map[string]any{"peer": name, "endpoint": endpoint, "error": err.Error(), "duration_ms": time.Since(started).Milliseconds()})
		return nil, err
	}
	p := &nativePeer{name: name, endpoint: endpoint, session: session, transport: transport, cancel: cancel, abort: cancel, evidence: e, closed: make(chan struct{})}
	e.record("mcp.attach", map[string]any{"peer": name, "endpoint": endpoint, "initialize": session.InitializeResult(), "duration_ms": time.Since(started).Milliseconds()})
	return p, nil
}

func (p *nativePeer) close() error {
	p.closeOnce.Do(func() {
		go func() {
			closeErr := p.session.Close()
			waitErr := p.session.Wait()
			p.cancel()
			if p.transport != nil {
				p.transport.CloseIdleConnections()
			}
			p.evidence.record("mcp.closed", map[string]any{"peer": p.name, "close_error": fmt.Sprint(closeErr), "wait_error": fmt.Sprint(waitErr), "joined": true, "retired": p.retired})
			if p.retired {
				closeErr, waitErr = retiredCloseError(closeErr), retiredCloseError(waitErr)
			}
			p.closeErr = errors.Join(closeErr, waitErr)
			close(p.closed)
		}()
	})
	select {
	case <-p.closed:
		return p.closeErr
	case <-time.After(5 * time.Second):
		p.abort()
		select {
		case <-p.closed:
			return errors.New("MCP close required cancellation after its cleanup deadline")
		case <-time.After(2 * time.Second):
			return errors.New("MCP close did not join after cancellation")
		}
	}
}

func retiredCloseError(err error) error {
	// The SDK may retain the already asserted retired-endpoint write failure in
	// Wait. Ordinary peers never use this exception; other errors remain failures.
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || strings.Contains(err.Error(), "failed to write: 404 Not Found") {
		return nil
	}
	return err
}

func (p *nativePeer) listTools(t *testing.T, ctx context.Context) {
	t.Helper()
	callCtx, cancel := context.WithTimeout(ctx, nativeCallTimeout)
	defer cancel()
	result, err := p.session.ListTools(callCtx, &mcp.ListToolsParams{})
	p.evidence.record("mcp.tools", map[string]any{"peer": p.name, "result": result, "error": fmt.Sprint(err)})
	if err != nil {
		t.Fatalf("%s native tools/list: %v", p.name, err)
	}
	tools := make(map[string]*mcp.Tool)
	for _, tool := range result.Tools {
		tools[tool.Name] = tool
	}
	for name, properties := range map[string][]string{
		"go_search": {"query"}, "go_package_api": {"packagePaths"}, "go_file_context": {"file"},
		"go_diagnostics": {"files"}, "go_symbol_references": {"file", "symbol"},
		"go_rename_symbol": {"file", "symbol", "new_name"},
	} {
		tool := tools[name]
		if tool == nil {
			t.Fatalf("%s native catalog is missing %s", p.name, name)
		}
		data, marshalErr := json.Marshal(tool.InputSchema)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(data, &schema); err != nil {
			t.Fatal(err)
		}
		for _, property := range properties {
			if _, ok := schema.Properties[property]; !ok {
				t.Fatalf("%s native %s schema is missing %q: %s", p.name, name, property, data)
			}
		}
	}
}

func (p *nativePeer) call(ctx context.Context, name string, arguments map[string]any) (*mcp.CallToolResult, error) {
	callCtx, cancel := context.WithTimeout(ctx, nativeCallTimeout)
	defer cancel()
	started := time.Now()
	result, err := p.session.CallTool(callCtx, &mcp.CallToolParams{Name: name, Arguments: arguments})
	p.evidence.record("mcp.call", map[string]any{"peer": p.name, "endpoint": p.endpoint, "tool": name, "arguments": arguments, "result": result, "error": fmt.Sprint(err), "duration_ms": time.Since(started).Milliseconds()})
	return result, err
}

func (p *nativePeer) text(t *testing.T, ctx context.Context, name string, arguments map[string]any) string {
	t.Helper()
	result, err := p.call(ctx, name, arguments)
	if err != nil {
		t.Fatalf("%s native %s transport/protocol error: %v", p.name, name, err)
	}
	if result.IsError {
		t.Fatalf("%s native %s tool error: %+v", p.name, name, result)
	}
	var text strings.Builder
	for _, content := range result.Content {
		item, ok := content.(*mcp.TextContent)
		if !ok {
			t.Fatalf("%s native %s returned non-text content %T", p.name, name, content)
		}
		text.WriteString(item.Text)
	}
	if text.Len() == 0 {
		t.Fatalf("%s native %s returned empty content", p.name, name)
	}
	return text.String()
}

func awaitRetiredEndpoint(ctx context.Context, endpoint string) error {
	transport := nativeHTTPTransport()
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return err
		}
		request.Header.Set("Accept", "text/event-stream")
		response, err := client.Do(request)
		if err != nil {
			return err
		}
		closeErr := response.Body.Close()
		if closeErr != nil && !errors.Is(closeErr, io.EOF) {
			return closeErr
		}
		if response.StatusCode == http.StatusNotFound {
			return nil
		}
		if response.StatusCode != http.StatusOK {
			return fmt.Errorf("unexpected retired-endpoint HTTP status: %s", response.Status)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
