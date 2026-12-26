package feasibility

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	stock "github.com/go-extras/goplsd/internal/backend"
	"github.com/go-extras/goplsd/internal/contract"
)

func TestStockGoplsWorktrees(t *testing.T) {
	executable := os.Getenv("GOPLSD_TEST_GOPLS")
	if executable == "" {
		t.Skip("opt in with GOPLSD_TEST_GOPLS=/absolute/path/to/pinned/gopls")
	}
	if runtime.GOOS != "linux" {
		t.Fatal("the S02 native runtime experiment currently supports Linux only")
	}
	if !filepath.IsAbs(executable) {
		t.Fatal("GOPLSD_TEST_GOPLS must be an absolute executable path")
	}
	var err error
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		t.Fatal(err)
	}
	// Keep room for bounded cleanup even when all three Makefile repetitions
	// exhaust their scenario deadlines.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// No live user service, Git configuration, module cache, or gopls cache is
	// used. All three listeners bind port zero in the same owned process.
	root, err := os.MkdirTemp("", "goplsd-s02-")
	if err != nil {
		t.Fatal(err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	e := newEvidence(root)
	logs := make(map[string]*boundedLog)
	var backend *backend
	var keepers []*keeper
	var peers []*nativePeer
	defer func() {
		for _, peer := range peers {
			if err := peer.close(); err != nil {
				t.Errorf("cleanup %s: %v", peer.name, err)
			}
		}
		for _, keeper := range keepers {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 7*time.Second)
			err := keeper.close(cleanupCtx)
			cleanupCancel()
			if err != nil {
				t.Errorf("cleanup keeper %s: %v", keeper.SessionID, err)
			}
		}
		if backend != nil {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
			err := backend.stop(cleanupCtx)
			cleanupCancel()
			if err != nil {
				t.Errorf("cleanup backend: %v", err)
			}
			lspClosed := assertListenerClosed(t, "tcp", backend.lsp)
			mcpClosed := assertListenerClosed(t, "tcp", strings.TrimPrefix(backend.mcp, "http://"))
			debugClosed := assertListenerClosed(t, "tcp", backend.debug)
			processes, err := ownedProcesses(backend.cmd.Process.Pid, "")
			if err != nil || len(processes) != 0 {
				t.Errorf("owned backend processes after Wait: %v (%v)", processes, err)
			}
			waited := false
			select {
			case <-backend.done:
				waited = true
			default:
			}
			e.record("cleanup", map[string]any{"backend_waited": waited, "remaining_owned_processes": processes, "lsp_listener_closed": lspClosed, "mcp_listener_closed": mcpClosed, "debug_listener_closed": debugClosed})
			if len(processes) != 0 {
				if err := killBackendProcess(backend.cmd); err != nil && !errors.Is(err, os.ErrProcessDone) {
					t.Errorf("kill remaining owned process group: %v", err)
				}
			}
		}
		if data, err := os.ReadFile(filepath.Join(root, "gopls.log")); err == nil {
			log := &boundedLog{}
			if _, err := log.Write(data); err != nil {
				t.Errorf("capture backend logfile: %v", err)
			}
			logs["gopls"] = log
		}
		if err := os.RemoveAll(root); err != nil {
			t.Errorf("remove owned fixture: %v", err)
		}
		e.save(t, logs)
	}()
	f := fixture(t, ctx, e)
	backend, err = startBackend(t, ctx, executable, f, e)
	if backend != nil {
		logs["backend-stderr"] = backend.log
	}
	if err != nil {
		e.record("backend.discovery.failed", map[string]any{"error": err.Error()})
		t.Fatal(err)
	}
	// Race the two actual keeper handshakes. Results remain associated with
	// the initiating root, never with numeric session-ID or enumeration order.
	type keeperResult struct {
		keeper *keeper
		err    error
	}
	results := make([]keeperResult, 2)
	start := make(chan struct{})
	var joined sync.WaitGroup
	for index, dir := range []string{f.a, f.b} {
		joined.Go(func() {
			<-start
			identity := contract.Identity{ContextID: fmt.Sprintf("fixture-%d", index), BackendEpoch: backend.epoch, Generation: 1}
			results[index].keeper, results[index].err = connectKeeper(ctx, backend.lsp, dir, backend.adapter, identity, f.goEnv, e.record)
		})
	}
	close(start)
	joined.Wait()
	for _, result := range results {
		if result.keeper != nil {
			keepers = append(keepers, result.keeper)
		}
	}
	for index, result := range results {
		if result.err != nil {
			t.Fatalf("connect concurrent keeper %d: %v", index, result.err)
		}
		if result.keeper.DebugAddr != backend.debug {
			t.Fatal("adapter accepted a different debug listener")
		}
		assertAdapterReadiness(t, backend.adapter, result.keeper.Handle, false, e)
	}
	a, b := keepers[0], keepers[1]
	if a.SessionID == b.SessionID {
		t.Fatal("two independent keeper connections received the same session ID")
	}
	e.record("keeper_identities", map[string]any{"epoch": e.epoch, "a": a.SessionID, "b": b.SessionID, "origin": "production adapter gopls/handshake on concurrent actual keeper connections", "concurrent_creation": true})
	assertSessions(t, ctx, a, []string{a.SessionID, b.SessionID})
	assertSessions(t, ctx, b, []string{a.SessionID, b.SessionID})
	assertBackendCount(t, backend, executable, "keepers initialized")
	attach := func(name string, keeper *keeper) *nativePeer {
		log := &boundedLog{}
		logs[name] = log
		peer, err := attachNative(ctx, name, backend.adapter, keeper.Handle, e, log)
		if err != nil {
			t.Fatalf("attach %s to its keeper: %v", name, err)
		}
		peers = append(peers, peer)
		peer.listTools(t, ctx)
		assertAdapterReadiness(t, backend.adapter, keeper.Handle, true, e)
		return peer
	}
	mcpA, mcpB := attach("mcp-a", a), attach("mcp-b", b)
	for _, keeper := range keepers {
		if err := keeper.awaitInitialLoad(ctx); err != nil {
			t.Fatalf("initial load attempt for %s: %v", keeper.Root, err)
		}
	}
	assertBackendCount(t, backend, executable, "both native MCP clients attached")
	for _, tree := range []struct {
		peer                 *nativePeer
		dir, other, sentinel string
	}{
		{mcpA, f.a, f.b, "Alpha"}, {mcpB, f.b, f.a, "Beta"},
	} {
		search := tree.peer.text(t, ctx, "go_search", map[string]any{"query": "Worktree"})
		assertScope(t, search, tree.dir, tree.other, "Worktree"+tree.sentinel+"Sentinel")
		api := tree.peer.text(t, ctx, "go_package_api", map[string]any{"packagePaths": []string{"example.com/feasibility"}})
		assertContent(t, api, "Worktree"+tree.sentinel+"Sentinel")
		assertAbsent(t, api, otherSentinel(tree.sentinel), tree.other)
		e.record("semantic_readiness", map[string]any{"peer": tree.peer.name, "initial_load_attempt_completed": true, "positive_search_sentinel": true, "positive_package_api_sentinel": true, "freshness_scope": "static saved fixture files present before initialize"})
		fileContext := tree.peer.text(t, ctx, "go_file_context", map[string]any{"file": filepath.Join(tree.dir, "use.go")})
		assertScope(t, fileContext, tree.dir, tree.other, "Worktree"+tree.sentinel+"Sentinel")
		references := tree.peer.text(t, ctx, "go_symbol_references", map[string]any{"file": filepath.Join(tree.dir, "api.go"), "symbol": "Shared"})
		assertScope(t, references, tree.dir, tree.other, filepath.Join(tree.dir, "api.go"), filepath.Join(tree.dir, "use.go"))
		rename := tree.peer.text(t, ctx, "go_rename_symbol", map[string]any{"file": filepath.Join(tree.dir, "api.go"), "symbol": "Shared", "new_name": "Renamed" + tree.sentinel + "Shared"})
		assertRename(t, rename, tree.dir, tree.other, "Renamed"+tree.sentinel+"Shared")
	}
	if !maps.Equal(f.before, fixtureContents(t, f)) {
		t.Fatal("native rename proposal modified fixture files")
	}
	e.record("rename_proposals", map[string]any{"file_hashes_unchanged": true, "applied": false})
	diagnosticsA := mcpA.text(t, ctx, "go_diagnostics", map[string]any{})
	assertScope(t, diagnosticsA, f.a, f.b, "missingAlphaSymbol", filepath.Join(f.a, "broken", "error.go"))
	diagnosticsB := mcpB.text(t, ctx, "go_diagnostics", map[string]any{})
	if strings.TrimSpace(diagnosticsB) != "No diagnostics." {
		t.Fatalf("unexpected clean B diagnostics after positive readiness: %s", diagnosticsB)
	}
	assertAbsent(t, diagnosticsB, f.a, "missingAlphaSymbol")
	assertBackendCount(t, backend, executable, "all semantic calls completed")
	if err := mcpA.close(); err != nil {
		t.Fatal(err)
	}
	assertSessions(t, ctx, a, []string{a.SessionID, b.SessionID})
	mcpA = attach("mcp-a-reconnected", a)
	assertScope(t, mcpA.text(t, ctx, "go_search", map[string]any{"query": "Worktree"}), f.a, f.b, "WorktreeAlphaSentinel")
	e.record("mcp_reconnect", map[string]any{"epoch": e.epoch, "keeper_session": a.SessionID, "keeper_connection_replaced": false})
	if err := mcpA.close(); err != nil {
		t.Fatal(err)
	}
	negativeLog := &boundedLog{}
	logs["mcp-retirement-control"] = negativeLog
	mcpA, err = attachRetirementControl(ctx, "mcp-retirement-control", mcpA.endpoint, e, negativeLog)
	if err != nil {
		t.Fatal(err)
	}
	peers = append(peers, mcpA)
	if err := a.close(ctx); err != nil {
		t.Fatalf("close A keeper while its MCP remains open: %v", err)
	}
	retireCtx, retireCancel := context.WithTimeout(ctx, 10*time.Second)
	err = awaitRetiredEndpoint(retireCtx, mcpA.endpoint)
	retireCancel()
	if err != nil {
		t.Fatalf("retired A endpoint did not become HTTP 404: %v", err)
	}
	e.record("retired_endpoint_http", map[string]any{"endpoint": mcpA.endpoint, "status": 404, "mcp_client_still_open": true})
	retiredResult, retiredErr := mcpA.call(ctx, "go_search", map[string]any{"query": "Worktree"})
	if errors.Is(retiredErr, context.Canceled) || errors.Is(retiredErr, context.DeadlineExceeded) {
		t.Fatalf("retired existing MCP call did not explicitly refuse before its deadline: %v", retiredErr)
	}
	if retiredErr == nil && (retiredResult == nil || !retiredResult.IsError) {
		t.Fatalf("already-attached MCP accepted a call after its keeper closed: %+v", retiredResult)
	}
	mcpA.retired = true
	e.record("retired_existing_client", map[string]any{"error": fmt.Sprint(retiredErr), "result": retiredResult, "fallback_to_b": false})
	retiredLog := &boundedLog{}
	logs["mcp-retired-attach"] = retiredLog
	retiredCtx, retiredCancel := context.WithTimeout(ctx, 10*time.Second)
	retiredPeer, retiredErr := attachRetirementControl(retiredCtx, "mcp-retired-attach", mcpA.endpoint, e, retiredLog)
	retiredCancel()
	if retiredPeer != nil {
		peers = append(peers, retiredPeer)
	}
	if retiredErr == nil {
		t.Fatal("a new native MCP connection attached to the closed A keeper")
	}
	if errors.Is(retiredErr, context.Canceled) || errors.Is(retiredErr, context.DeadlineExceeded) {
		t.Fatalf("new MCP attach to retired endpoint did not explicitly refuse before its deadline: %v", retiredErr)
	}
	retiredHandleErr := backend.adapter.Check(ctx, a.Handle)
	retiredFailure, ok := errors.AsType[*contract.Error](retiredHandleErr)
	if !ok || retiredFailure.Data().Code != contract.CodeStaleGeneration {
		t.Fatalf("production adapter did not explicitly reject the retired handle: %v", retiredHandleErr)
	}
	e.record("adapter.retired_handle_refused", map[string]any{"handle": a.Handle, "refused_before_dispatch": true})
	assertScope(t, mcpB.text(t, ctx, "go_search", map[string]any{"query": "Worktree"}), f.b, f.a, "WorktreeBetaSentinel")
	assertSessions(t, ctx, b, []string{b.SessionID})
	e.record("scenario_completed", map[string]any{"independent_worktrees": true, "shared_backend_processes": 1, "retired_session_refused": true, "other_session_remained_usable": true, "platform_scope": "Linux", "not_tested": []string{"filesystem changes", "editor overlays", "multi-view sessions", "private IPC authorization", "cross-platform service lifecycle", "memory sharing"}})
}

// assertBackendCount fails if a second gopls stays. When gopls starts the go
// command, its child still runs the program of gopls between fork and exec.
func assertBackendCount(t *testing.T, backend *backend, executable, stage string) {
	t.Helper()
	processes, err := ownedProcesses(backend.cmd.Process.Pid, executable)
	for deadline := time.Now().Add(5 * time.Second); err == nil && len(processes) > 1 && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
		processes, err = ownedProcesses(backend.cmd.Process.Pid, executable)
	}
	backend.evidence.record("backend_process_count", map[string]any{"stage": stage, "processes": processes, "count": len(processes), "method": "isolated owned Linux process group and /proc executable identity", "error": fmt.Sprint(err)})
	if err != nil || !slices.Equal(processes, []int{backend.cmd.Process.Pid}) {
		t.Fatalf("expected one owned gopls process at %s, got %v (%v)", stage, processes, err)
	}
}

func otherSentinel(marker string) string {
	if marker == "Alpha" {
		return "WorktreeBetaSentinel"
	}
	return "WorktreeAlphaSentinel"
}

func assertContent(t *testing.T, text string, required ...string) {
	t.Helper()
	for _, part := range required {
		if !strings.Contains(text, filepath.ToSlash(part)) {
			t.Fatalf("native result is missing %q:\n%s", part, text)
		}
	}
}

func assertAbsent(t *testing.T, text string, forbidden ...string) {
	t.Helper()
	for _, part := range forbidden {
		if strings.Contains(text, filepath.ToSlash(part)) {
			t.Fatalf("native result contains foreign context %q:\n%s", part, text)
		}
	}
}

func assertScope(t *testing.T, text, own, other string, required ...string) {
	t.Helper()
	assertContent(t, text, append([]string{own}, required...)...)
	assertAbsent(t, text, other)
}

func assertRename(t *testing.T, text, own, other, replacement string) {
	t.Helper()
	assertScope(t, text, own, other, replacement)
	paths := make(map[string]bool)
	for line := range strings.SplitSeq(text, "\n") {
		if path, ok := strings.CutPrefix(line, "--- "); ok {
			paths[path] = true
		}
		if path, ok := strings.CutPrefix(line, "+++ "); ok {
			paths[path] = true
		}
	}
	expected := map[string]bool{filepath.ToSlash(filepath.Join(own, "api.go")): true, filepath.ToSlash(filepath.Join(own, "use.go")): true}
	if !maps.Equal(paths, expected) {
		t.Fatalf("rename diff targets differ from the selected checkout files: got %v, want %v\n%s", paths, expected, text)
	}
}

func assertSessions(t *testing.T, ctx context.Context, keeper *keeper, expected []string) {
	t.Helper()
	var state struct {
		CurrentClientID string `json:"currentClientID"`
		Clients         []struct {
			SessionID string `json:"sessionID"`
		} `json:"clients"`
	}
	if err := keeper.call(ctx, "gopls/sessions", map[string]any{}, &state); err != nil {
		t.Fatal(err)
	}
	if state.CurrentClientID != keeper.SessionID {
		t.Fatalf("session listing current client %q differs from the actual keeper handshake %q", state.CurrentClientID, keeper.SessionID)
	}
	var ids []string
	for _, client := range state.Clients {
		ids = append(ids, client.SessionID)
	}
	slices.Sort(ids)
	want := slices.Clone(expected)
	slices.Sort(want)
	if !slices.Equal(ids, want) {
		t.Fatalf("unexpected keeper sessions: got %v, want %v", ids, want)
	}
}

func assertAdapterReadiness(t *testing.T, adapter *stock.Adapter, handle stock.Handle, mcpReady bool, e *evidence) {
	t.Helper()
	status, err := adapter.Status(handle)
	if err != nil {
		t.Fatal(err)
	}
	if !status.ProcessStarted || !status.LSPInitialized || status.MCPInitialized != mcpReady || status.WorkspaceLoaded || status.Fresh {
		t.Fatalf("incorrect adapter protocol readiness: %+v", status)
	}
	e.record("adapter.readiness", map[string]any{"handle": handle, "status": status, "semantic_freshness_claimed": false})
}
