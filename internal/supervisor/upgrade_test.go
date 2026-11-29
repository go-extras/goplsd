package supervisor

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/backend"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/localipc"
)

func upgradeFixture(t *testing.T) (*Pool, string, string) {
	t.Helper()
	selected := os.Getenv("GOPLSD_TEST_PRIVATE_GOPLS")
	if selected == "" {
		t.Skip("qualified private backend not selected")
	}
	p := lifecyclePool(t, 1)
	p.identity = "previous qualified selection"
	installed := filepath.Join(p.options.RuntimeDir, "installed")
	if err := localipc.Prepare(installed); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(installed, filepath.Base(selected))
	manifest := binary + ".manifest.json"
	if err := copyCandidateFile(t.Context(), selected, binary, 256<<20, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := copyCandidateFile(t.Context(), selected+".manifest.json", manifest, 8192, 0o600); err != nil {
		t.Fatal(err)
	}
	return p, binary, manifest
}

func TestPreparedUpgradeOwnsBinaryAndManifestSnapshot(t *testing.T) {
	p, binary, manifest := upgradeFixture(t)
	candidate, err := p.PrepareUpgrade(t.Context(), binary, manifest)
	if err != nil {
		t.Fatal(err, unwrap(err))
	}
	t.Cleanup(func() {
		if err := candidate.Close(); err != nil {
			t.Error(err)
		}
	})
	if extra, err := p.PrepareUpgrade(t.Context(), binary, manifest); err == nil {
		if err := extra.Close(); err != nil {
			t.Error(err)
		}
		t.Fatal("pool admitted a second prepared snapshot")
	} else {
		requireCode(t, err, contract.CodeNotReady)
	}
	if err := os.Remove(binary); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(manifest); err != nil {
		t.Fatal(err)
	}
	if err := p.ApplyUpgrade(t.Context(), candidate); err != nil {
		t.Fatal("prepared pair depended on deleted installer paths", err, unwrap(err))
	}
	if err := candidate.Close(); err != nil {
		t.Fatal(err)
	}
	if err := p.executable.Verify(t.Context(), p.options.Executable); err != nil {
		t.Fatal("caller close removed adopted executable", err)
	}
	if err := p.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(candidate.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("adopted snapshot survived pool shutdown", err)
	}
}

func TestUpgradeRequalifiesManifestAfterDrain(t *testing.T) {
	p, binary, manifest := upgradeFixture(t)
	candidate, err := p.PrepareUpgrade(t.Context(), binary, manifest)
	if err != nil {
		t.Fatal(err, unwrap(err))
	}
	t.Cleanup(func() {
		if err := candidate.Close(); err != nil {
			t.Error(err)
		}
	})
	oldIdentity := p.Identity()
	blocked := &entry{ready: make(chan struct{})}
	p.entries["starting"] = blocked
	t.Cleanup(func() {
		if !channelClosed(blocked.ready) {
			close(blocked.ready)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- p.ApplyUpgrade(ctx, candidate) }()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		p.mu.Lock()
		draining := p.upgrading
		p.mu.Unlock()
		if draining {
			break
		}
		select {
		case err := <-result:
			t.Fatal("upgrade did not reach drain", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
	// Alter only the prepared sidecar while the drained entry is unfinished.
	if err := os.WriteFile(candidate.manifest, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	close(blocked.ready)
	select {
	case err := <-result:
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("cancellation masked final manifest qualification", err)
		}
		requireCode(t, err, contract.CodeUnsupportedBackend)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if p.Identity() != oldIdentity || candidate.adopted {
		t.Fatal("failed final qualification changed the selected backend")
	}
}

func TestPreparedUpgradeRejectsModifiedBinaryBeforeDrain(t *testing.T) {
	p, binary, manifest := upgradeFixture(t)
	candidate, err := p.PrepareUpgrade(t.Context(), binary, manifest)
	if err != nil {
		t.Fatal(err, unwrap(err))
	}
	t.Cleanup(func() {
		if err := candidate.Close(); err != nil {
			t.Error(err)
		}
	})
	// This live entry has observable stop completion. Moving qualification
	// after the drain would necessarily close stopped before returning.
	live := &process{adapter: &backend.Adapter{}, done: make(chan struct{}), stopped: make(chan struct{}), sessions: make(map[*Session]struct{})}
	live.dir, err = localipc.TempDir(p.options.RuntimeDir, "epoch-")
	if err != nil {
		t.Fatal(err)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	live.owner = writer
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), stopTimeout+time.Second)
		defer cancel()
		if err := errors.Join(live.stop(cleanup), reader.Close()); err != nil {
			t.Error(err)
		}
	})
	p.entries["live"] = readyEntry(live)
	// The stop worker receives process completion through its lifetime pipe.
	go func() {
		var one [1]byte
		if n, err := reader.Read(one[:]); n != 0 || !errors.Is(err, io.EOF) {
			t.Errorf("lifetime pipe completion: n=%d err=%v", n, err)
		}
		close(live.done)
	}()
	// #nosec G304 -- Mutates only the test-owned private candidate to verify identity rechecking.
	file, err := os.OpenFile(candidate.executable.Path(), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := file.WriteAt([]byte("not an executable"), 0)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		t.Fatal(err)
	}
	if err := p.ApplyUpgrade(t.Context(), candidate); err == nil {
		t.Fatal("modified candidate binary accepted")
	}
	select {
	case <-live.stopped:
		t.Fatal("modified candidate drained the live shard before rejection")
	default:
	}
	live.mu.Lock()
	closing := live.closing
	live.mu.Unlock()
	if closing {
		t.Fatal("modified candidate started live-shard shutdown before rejection")
	}
	if strings.HasPrefix(p.Identity(), "v0.24.0-goplsd") {
		t.Fatal("modified candidate was selected")
	}
}

func TestDiscardedCandidateCleanupIsRetriedBeforeNextPreparation(t *testing.T) {
	p := lifecyclePool(t, 1)
	dir, err := localipc.TempDir(p.options.RuntimeDir, "candidate-")
	if err != nil {
		t.Fatal(err)
	}
	candidate := &Candidate{pool: p, dir: dir}
	p.prepared = candidate
	p.candidates = map[*Candidate]struct{}{candidate: {}}
	cleanupFailure := errors.New("candidate removal is temporarily unavailable")
	failing := true
	p.removeCandidateDir = func(path string) error {
		if failing {
			return cleanupFailure
		}
		return os.RemoveAll(path)
	}
	t.Cleanup(func() { failing = false })
	if err := candidate.Close(); !errors.Is(err, cleanupFailure) {
		t.Fatal("cleanup error lost", err)
	}
	if !candidate.closed || candidate.removed || p.prepared != nil || len(p.candidates) != 1 {
		t.Fatal("discard did not release preparation while retaining cleanup ownership")
	}
	requireCode(t, p.ApplyUpgrade(t.Context(), candidate), contract.CodeInvalidConfiguration)
	binary, manifest := filepath.Join(p.options.RuntimeDir, "missing-backend"), filepath.Join(p.options.RuntimeDir, "missing-manifest")
	_, err = p.PrepareUpgrade(t.Context(), binary, manifest)
	requireCode(t, err, contract.CodeResourceExhausted)
	if !errors.Is(err, cleanupFailure) || len(p.candidates) != 1 {
		t.Fatal("failed cleanup did not bound later snapshot allocation", err)
	}
	failing = false
	_, err = p.PrepareUpgrade(t.Context(), binary, manifest)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatal("recovered cleanup did not reach the next candidate's qualification", err)
	}
	if !candidate.removed || len(p.candidates) != 0 || p.prepared != nil || p.preparing {
		t.Fatal("successful retry retained discarded state")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("successful retry retained discarded bytes", err)
	}
	if err := candidate.Close(); err != nil {
		t.Fatal("repeated discard was not idempotent", err)
	}
}
