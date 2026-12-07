package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/go-extras/goplsd/internal/artifactstore"
	"github.com/go-extras/goplsd/internal/localipc"
)

func TestFillWritesTheRequestedPayloadBytes(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	executable := filepath.Join(dir, "broker")
	if err := os.WriteFile(executable, []byte("broker"), 0o600); err != nil {
		t.Fatal(err)
	}
	namespace, err := executableNamespace(executable)
	if err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(dir, "artifacts")
	if err := localipc.Prepare(store); err != nil {
		t.Fatal(err)
	}
	// A total that is not a multiple of the payload size ends with a short one.
	const total, size = 300<<10 + 5, 64 << 10
	filled, err := fill(t.Context(), store, namespace, total, size)
	if err != nil {
		t.Fatal(err)
	}
	if filled.Payloads != 5 || filled.PayloadBytes != total || filled.FileBytes < total {
		t.Fatalf("filled = %+v", filled)
	}
	if _, err := os.Stat(filled.Database); err != nil {
		t.Fatalf("reported database: %v", err)
	}

	reopened, err := artifactstore.Open(t.Context(), store, namespace)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	}()
	last, err := reopened.Artifact(t.Context(), "storefill/000000004")
	if err != nil {
		t.Fatal(err)
	}
	if len(last) != total-4*size {
		t.Fatalf("last payload holds %d bytes", len(last))
	}
	// A store at its limit evicts the filler before a new payload.
	reopened.SetMaxBytes(total)
	if err := reopened.PutArtifacts(t.Context(), map[string][]byte{"engine/key": make([]byte, 10)}); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Artifact(t.Context(), "storefill/000000000"); err == nil {
		t.Fatal("the store kept every filler payload after a save at its limit")
	}
}
