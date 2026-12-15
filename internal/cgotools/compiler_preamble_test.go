package cgotools

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/safefs"
)

func TestRestoreCompilerPreambleChecksTheLiveInput(t *testing.T) {
	work := t.TempDir()
	dir := compilerPreambleDir(work)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stem := filepath.Join(dir, "cgo-gcc-input-1")
	source := stem + ".c"
	input := []byte("int value;\n")
	stamp := time.Unix(1600000000, 0)
	assertSource := func(want []byte) {
		t.Helper()
		root, err := safefs.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		data, info, err := safefs.ReadFile(t.Context(), root, filepath.Base(source), maxPreamble)
		if err := errors.Join(err, root.Close()); err != nil || !bytes.Equal(data, want) {
			t.Fatalf("preamble = %q, err = %v", data, err)
		}
		if !stamp.Equal(info.ModTime()) {
			t.Fatalf("preamble modification time = %v, want %v", info.ModTime(), stamp)
		}
	}
	finish, err := restoreCompilerPreamble(t.Context(), work, source, input, stamp)
	if err != nil {
		t.Fatal(err)
	}
	assertSource(input)
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{stem, source} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("owned temporary path survived replay: %v", err)
		}
	}

	if err := os.WriteFile(stem, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, input, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(source, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if _, err := restoreCompilerPreamble(t.Context(), work, source, []byte("int other;\n"), stamp); !errors.Is(err, safefs.ErrChanged) {
		t.Fatalf("different live preamble was accepted: %v", err)
	}
	finish, err = restoreCompilerPreamble(t.Context(), work, source, input, stamp)
	if err != nil {
		t.Fatal(err)
	}
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	assertSource(input)
	if _, err := os.Stat(stem); err != nil {
		t.Fatalf("live reservation was removed: %v", err)
	}
}
