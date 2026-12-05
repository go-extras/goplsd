package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/go-extras/goplsd/internal/backend"
	"github.com/go-extras/goplsd/internal/bridge"
	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/manager"
	"github.com/go-extras/goplsd/internal/project"
	"github.com/go-extras/goplsd/internal/supervisor"
)

type soakSample struct {
	Seconds      float64                   `json:"seconds"`
	Manager      manager.Status            `json:"manager"`
	EditorCount  int                       `json:"editorCount"`
	ManagerUsage supervisor.ProcessUsage   `json:"managerUsage"`
	BackendUsage []supervisor.ProcessUsage `json:"backendUsage"`
	GoHeapBytes  uint64                    `json:"goHeapBytes"`
	Goroutines   int                       `json:"goroutines"`
}

type soakReport struct {
	Format          int             `json:"format"`
	DurationSeconds float64         `json:"durationSeconds"`
	Seed            int64           `json:"seed"`
	BackendVersion  string          `json:"backendVersion"`
	Platform        string          `json:"platform"`
	Failures        []string        `json:"failures"`
	Cleanup         bool            `json:"cleanup"`
	Samples         []soakSample    `json:"samples"`
	Workload        map[string]int  `json:"workload"`
	Policy          manager.Options `json:"policy"`
	ResourcePolicy  string          `json:"resourcePolicy"`
}

// TestNativeSoak is deliberately outside routine PR loops. Qualification runs
// it for at least fifteen minutes, recording the seed and immutable artifact
// association in the release collector. A short developer run is not v1 evidence.
func TestNativeSoak(t *testing.T) {
	configured := os.Getenv("GOPLSD_SOAK_DURATION")
	if configured == "" {
		t.Skip("sustained-use qualification not selected")
	}
	c := qt.New(t)
	duration, err := time.ParseDuration(configured)
	c.Assert(err, qt.IsNil)
	c.Assert(duration >= time.Second && duration <= 30*time.Minute, qt.IsTrue)
	seed, err := strconv.ParseInt(os.Getenv("GOPLSD_SOAK_SEED"), 10, 64)
	c.Assert(err, qt.IsNil)
	reportPath := os.Getenv("GOPLSD_SOAK_REPORT")
	c.Assert(filepath.IsAbs(reportPath), qt.IsTrue)
	ctx, cancel := context.WithTimeout(t.Context(), duration+2*time.Minute)
	defer cancel()
	limits := manager.DefaultOptions()
	limits.MaxContexts = 4
	limits.IdleTTL = 300 * time.Millisecond
	limits.PollInterval = 100 * time.Millisecond
	limits.RequestTimeout = 30 * time.Second
	f := newEditorFixture(t, ctx, limits)
	// Convert the fixture into a real same-module-path sibling worktree pair.
	gitRun(t, ctx, f.root, "init", "-q")
	gitRun(t, ctx, f.root, "add", ".")
	gitRun(t, ctx, f.root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "soak fixture")
	child := filepath.Join(t.TempDir(), "sibling")
	gitRun(t, ctx, f.root, "worktree", "add", "-q", "-b", "sibling", child)
	writeEditorSource(t, child, "Fork")
	registrations, err := f.s.registry.List(ctx)
	c.Assert(err, qt.IsNil)
	c.Assert(registrations, qt.HasLen, 1)
	registration := registrations[0]
	config := registration.Config
	config.Discovery = "git"
	c.Assert(f.s.Control(ctx, Request{Version: 1, Operation: "project.update", ID: registration.ID, Revision: registration.Revision, Config: &config}).Error, qt.IsNil)
	other := t.TempDir()
	c.Assert(os.WriteFile(filepath.Join(other, "go.mod"), []byte("module example.com/independent\n\ngo 1.26.11\n"), 0o600), qt.IsNil)
	writeEditorSource(t, other, "Other")
	c.Assert(f.s.Control(ctx, Request{Version: 1, Operation: "project.add", Config: &project.Config{Root: other, Discovery: "none"}}).Error, qt.IsNil)

	report := soakReport{Format: 1, Seed: seed, BackendVersion: backend.PrivateVariant, Platform: runtime.GOOS + "/" + runtime.GOARCH, Failures: []string{}, Workload: map[string]int{"projects": 2, "worktrees": 2, "simultaneousEditors": 2, "simultaneousAgents": 5}, Policy: limits,
		ResourcePolicy: "Counts and queued bytes must remain within the configured limits; idle contexts must be evicted and every owned process/session joined. managerUsage, goHeapBytes and goroutines describe the combined in-process service and scripted clients; backendUsage describes each child process. RSS and descriptors/handles are observations, compared by backend epoch; no universal RSS ceiling is claimed."}
	started := time.Now()
	var closeClients func()
	t.Cleanup(func() {
		if closeClients != nil {
			closeClients()
		}
		f.close(t)
		report.DurationSeconds = time.Since(started).Seconds()
		report.Cleanup = !t.Failed() && len(f.pool.Status()) == 0 && len(f.s.editors.List()) == 0
		if t.Failed() {
			report.Failures = append(report.Failures, "native workload or cleanup failed; inspect the accompanying Go JSON transcript")
		}
		data, err := json.MarshalIndent(report, "", "  ")
		if err == nil {
			// #nosec G703 -- The opt-in fixture explicitly selects its absolute report destination.
			err = os.MkdirAll(filepath.Dir(reportPath), 0o700)
		}
		if err == nil {
			// #nosec G703 -- Writes only the explicitly selected bounded qualification report.
			err = os.WriteFile(reportPath, append(data, '\n'), 0o600)
		}
		c.Check(err, qt.IsNil)
	})
	var alpha, beta *keeper.Client
	var agents []*mcp.ClientSession
	var closeAgents func()
	var shard string
	connect := func() {
		t.Helper()
		var alphaInfo, betaInfo struct{ handle string }
		var closeFunctions []func()
		editorA, info, abortA := openEditor(t, ctx, f, "soak editor A", "Alpha")
		alphaInfo.handle, shard = info.Handle, info.ShardKey
		editorB, info, abortB := openEditor(t, ctx, f, "soak editor B", "Beta")
		betaInfo.handle = info.Handle
		alpha, beta = editorA, editorB
		agents = nil
		for _, selection := range []bridge.Selection{{EditorSession: alphaInfo.handle}, {EditorSession: betaInfo.handle}, {Root: f.root}, {Root: child}, {Root: other}} {
			session, closeClient := selectedNativeClient(t, ctx, f.runtimeDir, selection)
			agents = append(agents, session)
			closeFunctions = append(closeFunctions, closeClient)
		}
		disconnectAgents := func() {
			for _, closeClient := range closeFunctions {
				closeClient()
			}
		}
		closeAgents = disconnectAgents
		closeClients = func() {
			disconnectAgents()
			abortA()
			abortB()
		}
		report.Workload["reconnects"]++
	}
	connect()
	collect := func() {
		t.Helper()
		status := f.s.manager.Status()
		c.Assert(len(status.Contexts)+status.Closing <= limits.MaxContexts, qt.IsTrue)
		c.Assert(status.Pending <= limits.MaxPending, qt.IsTrue)
		c.Assert(status.QueuedBytes <= limits.MaxQueuedBytes, qt.IsTrue)
		c.Assert(status.Active <= limits.MaxConcurrent, qt.IsTrue)
		var memory runtime.MemStats
		runtime.ReadMemStats(&memory)
		report.Samples = append(report.Samples, soakSample{Seconds: time.Since(started).Seconds(), Manager: status,
			EditorCount: len(f.s.editors.List()), ManagerUsage: supervisor.CurrentProcessUsage(ctx), BackendUsage: f.pool.ResourceUsage(ctx), GoHeapBytes: memory.HeapAlloc, Goroutines: runtime.NumGoroutine()})
	}
	collect()
	// #nosec G404 G115 -- Reinterpreting the recorded signed seed supplies deterministic workload order, not security randomness.
	random := rand.New(rand.NewPCG(uint64(seed), 0x9e3779b97f4a7c15))
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for iteration := 1; time.Since(started) < duration; iteration++ {
		report.Workload["iterations"]++
		path := filepath.Join(f.root, "external.go")
		signal := fmt.Sprintf("Signal%06d", iteration)
		// An ordinary save: every iteration keeps the file size and gets its own
		// modification time. A write that also restores the old modification
		// time is outside the freshness contract and is not part of this gate.
		c.Assert(os.WriteFile(path, []byte("package fixture\nfunc "+signal+"() {}\n"), 0o600), qt.IsNil)
		report.Workload["externalWrites"]++
		type query struct {
			name   string
			client *mcp.ClientSession
			want   string
			query  string
		}
		queries := []query{{"editor-a", agents[0], "AlphaMarker", "Marker"}, {"editor-b", agents[1], "BetaMarker", "Marker"}, {"disk", agents[2], "DiskMarker", "Marker"}, {"worktree", agents[3], "ForkMarker", "Marker"}, {"other-project", agents[4], "OtherMarker", "Marker"}, {"editor-a", agents[0], signal, "Signal"}, {"disk", agents[2], signal, "Signal"}}
		random.Shuffle(len(queries), func(i, j int) { queries[i], queries[j] = queries[j], queries[i] })
		results := make(chan error, len(queries)+2)
		var workers sync.WaitGroup
		for _, query := range queries {
			workers.Go(func() {
				result, err := query.client.CallTool(ctx, &mcp.CallToolParams{Name: "go_search", Arguments: map[string]any{"query": query.query}})
				if err == nil {
					if result.IsError {
						err = fmt.Errorf("semantic request failed: wanted %s", query.want)
					} else {
						err = isolatedSoakResult(contentText(result), query.want, query.query == "Marker")
					}
				}
				if err != nil {
					err = fmt.Errorf("iteration %d MCP %s go_search %q: %w; native cause: %v", iteration, query.name, query.query, err, errors.Unwrap(err))
				}
				results <- err
			})
		}
		for _, pair := range []struct {
			client *keeper.Client
			want   string
		}{{alpha, "AlphaMarker"}, {beta, "BetaMarker"}} {
			workers.Go(func() {
				var symbols json.RawMessage
				err := pair.client.Call(ctx, "workspace/symbol", map[string]any{"query": pair.want}, &symbols)
				if err == nil {
					err = isolatedSoakResult(string(symbols), pair.want, true)
				}
				if err != nil {
					err = fmt.Errorf("iteration %d LSP workspace/symbol %q: %w; native cause: %v", iteration, pair.want, err, errors.Unwrap(err))
				}
				results <- err
			})
		}
		workers.Wait()
		close(results)
		failed := false
		for err := range results {
			if err != nil {
				failed = true
				report.Failures = append(report.Failures, err.Error())
			}
			c.Check(err, qt.IsNil)
		}
		if failed {
			collect()
			t.FailNow()
		}
		report.Workload["semanticRequests"] += len(queries) + 2
		if iteration%5 == 0 {
			collect()
			if iteration%10 == 0 {
				// Restart while both editor sessions still pin a live backend.
				// Restarting an already-evicted shard would not exercise recovery.
				closeAgents()
				previous := f.s.editors.List()
				c.Assert(previous, qt.HasLen, 2)
				c.Assert(len(f.pool.Status()) > 0, qt.IsTrue)
				c.Assert(f.s.Control(ctx, Request{Version: 1, Operation: "backend.restart", ID: shard}).Error, qt.IsNil)
				for _, info := range previous {
					_, err := f.s.Attach(ctx, bridge.Selection{EditorSession: info.Handle}, "stale-soak-epoch")
					c.Assert(err, qt.IsNotNil)
				}
				report.Workload["backendRestarts"]++
			}
			// Drain an entire group of clients; keep the same daemon alive while
			// idle policy evicts saved-file contexts before reconnecting.
			closeClients()
			closeClients = nil
			idleCtx, idleCancel := context.WithTimeout(ctx, 20*time.Second)
			for {
				status := f.s.manager.Status()
				if len(status.Contexts) == 0 && status.Closing == 0 && len(f.pool.Status()) == 0 && len(f.s.editors.List()) == 0 {
					break
				}
				select {
				case <-idleCtx.Done():
					t.Fatal("idle contexts and owned processes did not evict within configured policy")
				case <-ticker.C:
				}
			}
			idleCancel()
			report.Workload["idleEvictions"]++
			connect()
		}
		select {
		case <-ctx.Done():
			t.Fatal("soak workload exceeded its bounded deadline")
		case <-ticker.C:
		}
	}
	collect()
}

func isolatedSoakResult(result, want string, markers bool) error {
	if !strings.Contains(result, want) {
		return fmt.Errorf("semantic isolation failed: wanted %s", want)
	}
	if markers {
		for _, other := range []string{"AlphaMarker", "BetaMarker", "DiskMarker", "ForkMarker", "OtherMarker"} {
			if other != want && strings.Contains(result, other) {
				return fmt.Errorf("semantic isolation failed: %s result contains foreign %s", want, other)
			}
		}
	}
	return nil
}
