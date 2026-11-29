package supervisor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
		if err == nil {
			t.Fatal("changed prepared manifest was published")
		}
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
	if strings.HasPrefix(p.Identity(), "v0.24.0-goplsd") {
		t.Fatal("modified candidate was selected")
	}
}
