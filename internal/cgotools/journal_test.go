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
