package watch

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func fileGeneration(path string) (uint32, bool) {
	attrs, ok := fileChangeAttributes(path)
	return attrs.Generation, ok
}

func TestFileGenerationTracksDataChanges(t *testing.T) {
	name := filepath.Join(t.TempDir(), "source.go")
	write(t, name, "package a\n")

	initial, ok := fileGeneration(name)
	if !ok {
		t.Skip("filesystem does not expose a valid data generation count")
	}
	unchanged, ok := fileGeneration(name)
	if !ok || unchanged != initial {
		t.Fatalf("unchanged generation = (%d, %t), want (%d, true)", unchanged, ok, initial)
	}
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	write(t, name, "package b\n")
	if err := os.Chtimes(name, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	changed, ok := fileGeneration(name)
	if !ok || changed == initial {
		t.Fatalf("changed generation = (%d, %t), want nonzero value other than %d", changed, ok, initial)
	}
}

func TestFileGenerationFailsClosedWhileMapped(t *testing.T) {
	name := filepath.Join(t.TempDir(), "source.go")
	write(t, name, "package a\n")
	if _, ok := fileGeneration(name); !ok {
		t.Skip("filesystem does not expose a valid data generation count")
	}
	// #nosec G304 -- the test owns this exact path beneath t.TempDir.
	file, err := os.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := file.Close(); err != nil {
			t.Error(err)
		}
	})
	mapped, err := unix.Mmap(int(file.Fd()), 0, len("package a\n"), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Munmap(mapped); err != nil {
			t.Error(err)
		}
	})
	if generation, ok := fileGeneration(name); ok || generation != 0 {
		t.Fatalf("mapped generation = (%d, %t), want (0, false)", generation, ok)
	}
}
