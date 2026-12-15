package cgotools

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCurrentRevalidatesExitStatus(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the pkg-config fixture is a shell script")
	}
	workspace, journal := t.TempDir(), t.TempDir()
	launcher, status := filepath.Join(workspace, "pkg-config"), filepath.Join(workspace, "status")
	const script = "#!/bin/sh\nIFS= read -r status < status\nprintf '%s\\n' -DFLAG\nexit \"$status\"\n"
	if err := os.WriteFile(launcher, []byte(script), 0o700); err != nil { // #nosec G306 -- owned, executable test fixture.
		t.Fatal(err)
	}
	if err := os.WriteFile(status, []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	call := pkgConfigCall{Dir: workspace, Args: []string{"--cflags", "--", "fixture"}, Environment: []string{}}
	output, code, err := call.run(t.Context(), launcher)
	if string(output) != "-DFLAG\n" || code != 0 || err != nil {
		t.Fatalf("initial call: output=%q code=%d err=%v", output, code, err)
	}
	call.Exit, call.Result = code, sha256.Sum256(output)
	if err := recordObservation(journal, call, maxRecord); err != nil {
		t.Fatal(err)
	}
	if current, err := PkgConfigCurrent(t.Context(), journal, launcher); !current || err != nil {
		t.Fatalf("unchanged call: current=%t err=%v", current, err)
	}
	if err := os.WriteFile(status, []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if current, err := PkgConfigCurrent(t.Context(), journal, launcher); current || err != nil {
		t.Fatalf("changed exit status: current=%t err=%v", current, err)
	}
}
