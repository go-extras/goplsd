package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
)

func TestPrivateDiscoveryRequiresAuthenticatedRecord(t *testing.T) {
	release, err := LookupRelease("v0.24.0")
	if err != nil {
		t.Fatal(err)
	}
	discovery, err := NewDiscovery(release)
	if err != nil {
		t.Fatal(err)
	}
	discovery.private = true
	if _, err := io.WriteString(discovery, "mcp.go:80: Gopls MCP daemon: listening on 127.0.0.1:4242\n"); err != nil {
		t.Fatal(err)
	}
	if _, ready, err := discovery.Snapshot(); err != nil || ready {
		t.Fatal("unauthenticated listening log published readiness", ready, err)
	}
	if _, err := io.WriteString(discovery, "mcp.go:104: GOPLSD_PRIVATE_MCP_V1 {\"address\":\"127.0.0.1:4242\",\"authentication\":\"bearer-file-v1\"}\n"); err != nil {
		t.Fatal(err)
	}
	endpoints, ready, err := discovery.Snapshot()
	if err != nil || !ready || endpoints.Debug != "" {
		t.Fatal(endpoints, ready, err)
	}
	for range 300 {
		if _, err := io.WriteString(discovery, strings.Repeat("x", 4096)+"\n"); err != nil {
			t.Fatal("ready log retained cumulative startup limit", err)
		}
	}
	if _, err := io.WriteString(discovery, "serve.go:1: debug server listening at http://localhost:1234\n"); err == nil {
		t.Fatal("private debug listener accepted")
	}
}

func TestPrivateMCPAuthorizationOnEverySDKRequest(t *testing.T) {
	token := strings.Repeat("ab", 32)
	fixture := &mcpWireFixture{initialize: mcpFixtureBytes(t, "v0.24.0", "mcp-initialize.json"), tools: mcpFixtureBytes(t, "v0.24.0", "mcp-tools.json"), sessions: make(map[string]*mcpWireSession)}
	var authorized, refused atomic.Int64
	fixture.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer "+token {
			refused.Add(1)
			http.Error(writer, "unauthorized", http.StatusUnauthorized)
			return
		}
		authorized.Add(1)
		fixture.serve(writer, request)
	}))
	t.Cleanup(fixture.server.Close)
	adapter, handle := mcpFixtureAdapter(t, fixture.server.URL, "v0.24.0")
	adapter.credential = token
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var transcript bytes.Buffer
	client, err := adapter.ConnectMCP(ctx, handle, &transcript)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.ListTools(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if refused.Load() != 0 || authorized.Load() < 3 {
		t.Fatal("private SDK requests escaped authentication", authorized.Load(), refused.Load())
	}
	if strings.Contains(transcript.String(), token) {
		t.Fatal("bearer leaked into protocol transcript")
	}
}

func TestManagedExecutableQualification(t *testing.T) {
	path := os.Getenv("GOPLSD_TEST_PRIVATE_GOPLS")
	if path == "" {
		t.Skip("explicit private backend required")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	executable, err := InspectManagedExecutable(ctx, path, path+".manifest.json", []string{"GOTELEMETRY=off"})
	if err != nil {
		t.Fatal(err)
	}
	if !executable.Private() || executable.SHA256() == "" {
		t.Fatal("private identity not retained")
	}
	expired, stop := context.WithDeadline(t.Context(), time.Time{})
	defer stop()
	_, err = InspectManagedExecutable(expired, path, path+".manifest.json", nil)
	assertExecutableCode(t, err, contract.CodeTimeout)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "read private backend executable") {
		t.Fatalf("expected the read phase and the original deadline, got %v", err)
	}
	if _, err := New(1, executable); err == nil {
		t.Fatal("private binary accepted as stock backend")
	}
	if _, err := NewPrivate(1, executable, "short"); err == nil {
		t.Fatal("malformed authentication material accepted")
	}
	// #nosec G304 G703 -- Explicit test backend's bounded, non-secret provenance.
	data, err := os.ReadFile(path + ".manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	manifest.BinarySHA256 = strings.Repeat("0", 64)
	data, err = json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	altered := filepath.Join(t.TempDir(), "altered.json")
	if err := os.WriteFile(altered, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectManagedExecutable(ctx, path, altered, []string{"GOTELEMETRY=off"}); err == nil {
		t.Fatal("wrong manifest digest accepted")
	}
}
