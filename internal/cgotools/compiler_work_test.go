package cgotools

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestRestoreCompilerWorkLeavesLiveDirectoriesAlone(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join("go-build1", "b001", "_cgo_export.h")
	restored := filepath.Join("go-build2", "b002", "_cgo_export.h")
	if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(live)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, live), []byte("actual"), 0o600); err != nil {
		t.Fatal(err)
	}
	files := []compilerWorkFile{
		{Name: live, Data: []byte("recorded"), Present: true},
		{Name: restored, Data: []byte("generated"), Present: true},
	}
	cleanup, err := restoreCompilerWork(dir, files)
	if err != nil {
		t.Fatal(err)
	}
	if workFilesCurrent(t.Context(), dir, files) {
		t.Error("accepted changed contents from a live Go work directory")
	}
	if !workFilesCurrent(t.Context(), dir, files[1:]) {
		t.Error("did not restore the generated input")
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	// #nosec G304 -- This input is in the test's own temporary build directory.
	data, err := os.ReadFile(filepath.Join(dir, live))
	if err != nil || string(data) != "actual" {
		t.Fatalf("live input was changed: data=%q, err=%v", data, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "go-build2")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary replay directory survived cleanup: %v", err)
	}
}

func TestRestoreCompilerWorkRejectsPathsOutsideTemporaryGoBuilds(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{filepath.Join("go-build1", "..", "..", "outside.h"), filepath.Join("unrelated", "header.h")} {
		cleanup, err := restoreCompilerWork(dir, []compilerWorkFile{{Name: name, Present: true}})
		if err == nil {
			t.Errorf("unexpectedly restored %q", name)
			if err := cleanup(); err != nil {
				t.Error(err)
			}
		}
	}
}

func TestRestoreCompilerWorkCanRecoverAfterGoRetiresItsDirectory(t *testing.T) {
	work := t.TempDir()
	path := filepath.Join("go-build1", "b001", "_cgo_export.h")
	name := filepath.Join(work, path)
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	content := []byte("generated")
	if err := os.WriteFile(name, content, 0o600); err != nil {
		t.Fatal(err)
	}
	files := []compilerWorkFile{{Name: path, Data: content, Present: true}}
	cleanup, err := restoreCompilerWork(work, files)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(work, "go-build1")); err != nil {
		t.Fatal(err)
	}
	if err := cleanup(); !errors.Is(err, errCompilerWorkRetired) {
		t.Fatalf("cleanup of retired Go directory: %v", err)
	}

	cleanup, err = restoreCompilerWork(work, files)
	if err != nil {
		t.Fatal(err)
	}
	if !workFilesCurrent(t.Context(), work, files) {
		t.Error("did not restore inputs after Go removed its directory")
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("restored input survived cleanup: %v", err)
	}
}
