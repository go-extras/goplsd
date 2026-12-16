package cgotools

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestDependencyPathsDecodeMakeEscapes(t *testing.T) {
	dir := t.TempDir()
	data := []byte("goplsd-cgo-headers: \\\r\n temp.c include/a\\ b.h \\\n include/a\\#b.h include/$$b.h include/a\\ b.h\n")
	got, err := dependencyPaths(dir, data)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		filepath.Join(dir, "include", "$b.h"),
		filepath.Join(dir, "include", "a b.h"),
		filepath.Join(dir, "include", "a#b.h"),
		filepath.Join(dir, "temp.c"),
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("dependency paths = %q, want %q", got, want)
	}
	if _, err := dependencyPaths(dir, []byte("wrong-target: include.h\n")); err == nil {
		t.Fatal("accepted output for another dependency target")
	}
}

func TestTypeProbeDependencyFlagsPreservePreprocessing(t *testing.T) {
	dir := t.TempDir()
	args := []string{"-w", "-Wno-error", "-o" + filepath.Join(dir, "_cgo_2.o"),
		"-gdwarf-2", "-c", "-fno-builtin", "-O0", "-I", dir, filepath.Join(dir, "cgo-gcc-input-original.c")}
	flags, ok := dependencyFlags(args, "")
	want := []string{"-w", "-Wno-error", "-gdwarf-2", "-fno-builtin", "-O0", "-I", dir}
	if !ok || !slices.Equal(flags, want) {
		t.Fatalf("type probe flags = %q, want %q", flags, want)
	}
	if _, ok := dependencyFlags([]string{"-c", "-o", "package.o", filepath.Join(dir, "package.c")}, ""); ok {
		t.Fatal("accepted an ordinary C build action as a cgo type probe")
	}
	replay := (compilerCall{Args: args}).forReplay("")
	if filepath.Dir(replay.source()) != dir || replay.source() == args[len(args)-1] || replay.Args[2] == args[2] {
		t.Fatalf("replay retained ephemeral filenames: %q", replay.Args)
	}
	if flags, ok := dependencyFlags(replay.Args, ""); !ok || !slices.Equal(flags, want) {
		t.Fatalf("replay flags = %q, want %q", flags, want)
	}
}

// A selection from the preliminary query must agree with the selection
// from the actual compiler invocation before the journal can be current.
func TestCompilerRejectsDifferentActualDependencySelection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the compiler fixture uses a shell script")
	}
	dir := t.TempDir()
	for _, name := range []string{"first.h", "second.h"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script := filepath.Join(dir, "compiler")
	const body = `
status=0
[ "$1" != -w ] || status=2
for arg do
    if [ "$arg" = -M ]; then
        printf 'goplsd-cgo-headers: first.h\n'
        exit
    fi
done
while [ "$#" -gt 1 ] && [ "$1" != -MF ]; do shift; done
[ "$1" = -MF ] || exit 2
printf 'goplsd-cgo-headers: second.h\n' > "$2"
exit "$status"
`
	if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	command := []string{"/bin/sh", script}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "successful macro discovery", args: []string{"-E", "-dM", "-xc", "-"}},
		{name: "intentional type probe error", args: []string{"-w", "-Wno-error", "-o_cgo_2.o", "-gdwarf-2", "-c", "-xc", "-O0", "-"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			journal := t.TempDir()
			call := compilerCall{Dir: dir, Args: tc.args}
			var stderr bytes.Buffer
			status := call.runObserved(t.Context(), compilerConfig{Directory: journal, Command: command}, io.Discard, &stderr)
			if status != 1 || stderr.Len() == 0 {
				t.Fatalf("compiler status = %d, stderr = %q", status, stderr.String())
			}
			if current, err := CompilerCurrent(t.Context(), journal, command); current || err != nil {
				t.Fatalf("mismatched paths: current=%t err=%v", current, err)
			}
		})
	}
}

func TestCompilerKeepsTheDiagnosticWhenItRemovesTheDependencyFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the compiler fixture uses a shell script")
	}
	dir := t.TempDir()
	journal := t.TempDir()
	script := filepath.Join(dir, "compiler")
	const body = `
for arg do
    if [ "$arg" = -M ]; then
        printf 'goplsd-cgo-headers: missing.h\n'
        exit
    fi
done
while [ "$#" -gt 1 ] && [ "$1" != -MF ]; do shift; done
[ "$1" = -MF ] || exit 1
rm "$2" || exit 1
printf 'missing.h: compiler diagnostic\n' >&2
exit 2
`
	if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	command := []string{"/bin/sh", script}
	call := compilerCall{Dir: dir, Args: []string{"-E", "-dM", "-xc", "-"}}
	var stderr bytes.Buffer
	status := call.runObserved(t.Context(), compilerConfig{Directory: journal, Command: command}, io.Discard, &stderr)
	if status != 2 || stderr.String() != "missing.h: compiler diagnostic\n" {
		t.Fatalf("compiler status = %d, stderr = %q", status, stderr.String())
	}
	if current, err := CompilerCurrent(t.Context(), journal, command); !current || err != nil {
		t.Fatalf("stable compiler diagnostic: current=%t err=%v", current, err)
	}
}

func TestCompilerJournalRejectsAnUnrecordedInvocation(t *testing.T) {
	journal := t.TempDir()
	if err := compilerJournal.record(journal, strings.Repeat("x", maxCompilerRecord)); err == nil {
		t.Fatal("oversized call was recorded")
	}
	if current, err := CompilerCurrent(t.Context(), journal, nil); current || err != nil {
		t.Fatalf("truncated journal: current=%t err=%v", current, err)
	}
}

func TestCompilerCurrentIncludesAnActionRecordedDuringReplay(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the compiler fixture uses a shell script")
	}
	for _, test := range []struct {
		name      string
		confirmed bool
	}{
		{"confirmed", true},
		{"unconfirmed", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir, journal := t.TempDir(), t.TempDir()
			original := compilerCall{Dir: dir, Args: []string{"-E", "-dM", "-xc", "-"}, Confirmed: true}
			if err := compilerJournal.record(journal, original); err != nil {
				t.Fatal(err)
			}
			appended := compilerCall{Dir: dir, Link: true, Confirmed: test.confirmed}
			data, err := json.Marshal(appended)
			if err != nil {
				t.Fatal(err)
			}
			pending := filepath.Join(dir, "pending")
			if err := os.WriteFile(pending, data, 0o600); err != nil {
				t.Fatal(err)
			}
			destination := filepath.Join(journal, recordName(data))
			script := filepath.Join(dir, "compiler")
			const body = `
set -eu
if [ -f "$1" ]; then
    /bin/mv "$1" "$2"
fi
printf 'goplsd-cgo-headers:\n'
`
			if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}

			current, err := CompilerCurrent(t.Context(), journal, []string{"/bin/sh", script, pending, destination})
			if err != nil || current != test.confirmed {
				t.Fatalf("journal with appended %s action: current=%t, err=%v", test.name, current, err)
			}
			if _, err := os.Stat(destination); err != nil {
				t.Fatalf("the compiler did not append the record: %v", err)
			}
		})
	}
}
