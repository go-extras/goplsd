package cgotools

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestAdaptersMarkUseBeforeCallingTheTool(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the tool fixture is a shell script")
	}
	for _, tool := range []string{"CC", "CXX", "FC", "pkg-config"} {
		t.Run(tool, func(t *testing.T) {
			root := t.TempDir()
			journal := filepath.Join(root, "journal")
			if JournalUnused(journal) {
				t.Fatal("a missing journal was accepted")
			}
			launcher := filepath.Join(root, "tool")
			const body = "#!/bin/sh\ntest -f \"$TEST_JOURNAL/used\" || exit 17\n"
			if err := os.WriteFile(launcher, []byte(body), 0o700); err != nil { // #nosec G306 -- owned, executable test tool.
				t.Fatal(err)
			}
			t.Setenv("TEST_JOURNAL", journal)
			var env, args []string
			var err error
			if tool == "pkg-config" {
				env, err = ConfigurePkgConfig(nil, journal, launcher, "")
				args = []string{"--cflags", "--", "fixture"}
			} else {
				env, err = ConfigureCompiler(nil, journal, tool, []string{launcher}, "")
				args = []string{compilerAdapter, tool, "--version"}
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range env {
				key, value, _ := strings.Cut(entry, "=")
				t.Setenv(key, value)
			}
			if !JournalUnused(journal) {
				t.Fatal("a newly configured journal was marked used")
			}
			for range 2 {
				var diagnostics bytes.Buffer
				code, selected := Run(t.Context(), args, bytes.NewReader(nil), io.Discard, &diagnostics)
				if !selected || code != 0 || JournalUnused(journal) {
					t.Fatalf("selected = %t, status = %d, unused = %t, diagnostics = %s", selected, code, JournalUnused(journal), diagnostics.String())
				}
			}
		})
	}
}

// The go-ethereum graph includes zstd, secp256k1, and the C parts of the
// standard library. The adapter needs to keep every action in one session.
func TestCompilerJournalRetainsManySmallActions(t *testing.T) {
	dir := t.TempDir()
	const count = 192
	for i := range count {
		if err := compilerJournal.record(dir, i); err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
	}
	var checked int
	ok, err := compilerJournal.verify(t.Context(), dir, func(_ *os.Root, names []string) (bool, error) {
		checked = len(names)
		return true, nil
	})
	if err != nil || !ok || checked != count {
		t.Fatalf("verified %d records, current=%t err=%v", checked, ok, err)
	}
}

func TestJournalCapacity(t *testing.T) {
	for _, tt := range []struct {
		name   string
		limits journalLimits
		count  int
	}{
		{"compiler byte limit", journalLimits{records: 10, recordBytes: 4, totalBytes: 8}, 2},
		{"compiler count limit", journalLimits{records: 2, recordBytes: 4, totalBytes: 12}, 2},
		{"pkg-config count limit", pkgConfigJournal, 128},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for i := range tt.count {
				if err := tt.limits.record(dir, 1000+i); err != nil {
					t.Fatal(err)
				}
			}
			if err := tt.limits.record(dir, 1000); err != nil {
				t.Fatalf("duplicate consumed capacity: %v", err)
			}
			if err := tt.limits.record(dir, 1000+tt.count); err == nil {
				t.Fatal("accepted an append beyond capacity")
			}
			ok, err := tt.limits.verify(t.Context(), dir, func(_ *os.Root, _ []string) (bool, error) {
				t.Fatal("verified a partial journal")
				return true, nil
			})
			if ok || err != nil {
				t.Fatalf("incomplete journal: current=%t err=%v", ok, err)
			}
		})
	}
}

func TestJournalSizeRecheckedAfterConcurrentAppend(t *testing.T) {
	dir := t.TempDir()
	limits := journalLimits{records: 10, recordBytes: 4, totalBytes: 8}
	if err := limits.record(dir, 1000); err != nil {
		t.Fatal(err)
	}
	verified := 0
	ok, err := limits.verify(t.Context(), dir, func(root *os.Root, _ []string) (bool, error) {
		verified++
		// Two isolated writers saw one free four-byte record each.
		for _, data := range [][]byte{[]byte("1001"), []byte("1002")} {
			if err := writeJournalRecord(root, recordName(data), data); err != nil {
				return false, err
			}
		}
		return true, nil
	})
	if ok || err == nil || verified != 1 {
		t.Fatalf("overfull journal: current=%t err=%v checks=%d", ok, err, verified)
	}
}
