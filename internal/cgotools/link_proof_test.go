package cgotools

import (
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestLinkInfoSeparatesSelectedAndMissingInputs(t *testing.T) {
	dir := t.TempDir()
	work := filepath.Join(dir, "work")
	generated := filepath.Join(work, "go-build12", "b001", "_x002.o")
	selected := filepath.Join(dir, "library path", "libsample.a")
	missing := filepath.Join(dir, "first", "libsample.a")
	data := []byte("\x00linker version\x00\x10" + generated + "\x00\x10" + selected +
		"\x00\x11" + missing + "\x00\x40_cgo_.o\x00")
	got, err := parseLinkInfo(dir, work, data)
	want := map[string]bool{selected: true, missing: false}
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("parseLinkInfo = %v, %v, want %v", got, err, want)
	}
	for _, invalid := range [][]byte{
		data[:len(data)-1],
		append([]byte("\x00\x00"), data...),
		append(data, []byte("\x10"+missing+"\x00")...),
	} {
		if _, err := parseLinkInfo(dir, work, invalid); err == nil {
			t.Fatalf("accepted invalid linker dependency data %q", invalid)
		}
	}
}

// The two reports must name the same library before the link can be used.
func TestLinkRejectsDifferentActualDependencySelection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake linker uses a shell script")
	}
	dir := t.TempDir()
	journal := filepath.Join(dir, "compiler-CC")
	work := compilerWorkDir(journal)
	build := filepath.Join(work, "go-build12", "b001")
	if err := os.MkdirAll(build, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(journal, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"libfirst.a", "libsecond.a"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	compiler := filepath.Join(dir, "linker")
	const script = `
output="$2"
for info do :; done
case "$info" in
    */probe) input=libfirst.a ;;
    */actual) input=libsecond.a ;;
    *) exit 2 ;;
esac
printf '\000test linker\000\020%s\000\100%s\000' "$input" "$output" > "$info"
`
	if err := os.WriteFile(compiler, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	command := []string{"/bin/sh", compiler}
	ctx := t.Context()
	call := compilerCall{Dir: dir, Args: []string{"-o", filepath.Join(build, "_cgo_.o")}}
	config := compilerConfig{Directory: journal, Command: command, WorkDir: work}
	if status := call.runObservedLink(ctx, config, linkApple, 1, io.Discard, io.Discard); status != 1 {
		t.Fatalf("link status = %d, want failure", status)
	}
	if current, err := CompilerCurrent(ctx, journal, command); current || err != nil {
		t.Fatalf("CompilerCurrent = %v, %v, want invalidated observation", current, err)
	}
}

func TestLinkRejectsSuccessWithoutDependencyEvidence(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake linker uses a shell script")
	}
	dir := t.TempDir()
	journal := filepath.Join(dir, "compiler-CC")
	if err := os.Mkdir(journal, 0o700); err != nil {
		t.Fatal(err)
	}
	work := compilerWorkDir(journal)
	build := filepath.Join(work, "go-build12", "b001")
	if err := os.MkdirAll(build, 0o700); err != nil {
		t.Fatal(err)
	}
	command := []string{"/bin/sh", "-c", "exit 0", "linker"}
	call := compilerCall{Dir: dir, Args: []string{"-o", filepath.Join(build, "_cgo_.o")}}
	config := compilerConfig{Directory: journal, Command: command, WorkDir: work}
	if status := call.runObservedLink(t.Context(), config, linkGNU, 1, io.Discard, io.Discard); status != 1 {
		t.Fatalf("link status = %d, want failure without a dependency report", status)
	}
	if current, err := CompilerCurrent(t.Context(), journal, command); current || err != nil {
		t.Fatalf("CompilerCurrent = %v, %v, want invalidated observation", current, err)
	}
}

func TestLinkObservesAnEarlierLibrary(t *testing.T) {
	format := hostLinkFormat()
	if format == linkUnobserved {
		t.Skip("requires a supported linker dependency report")
	}
	cc, ccErr := exec.LookPath("cc")
	ar, arErr := exec.LookPath("ar")
	if ccErr != nil || arErr != nil {
		t.Skip("no C compiler or archiver")
	}
	dir := t.TempDir()
	write := func(name, contents string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(name string, args ...string) {
		t.Helper()
		// #nosec G204 -- owned fixture, fixed arguments and selected local tools.
		cmd := exec.CommandContext(t.Context(), name, args...)
		cmd.Dir = dir
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("fixture tool: %v: %s", err, output)
		}
	}
	write("main.c", "int value(void); int main(void) { return value(); }\n")
	write("value.c", "int value(void) { return 7; }\n")
	run(cc, "-c", "main.c", "-o", "main.o")
	run(cc, "-c", "value.c", "-o", "value.o")
	run(ar, "rcs", "libsample.a", "value.o")
	data, err := os.ReadFile(filepath.Join(dir, "libsample.a")) // #nosec G304 -- fixed name in the owned test directory.
	if err != nil {
		t.Fatal(err)
	}
	for _, createEarlierRoot := range []bool{false, true} {
		name := "absent directory"
		if createEarlierRoot {
			name = "absent file"
		}
		t.Run(name, func(t *testing.T) {
			cache := t.TempDir()
			earlier := filepath.Join(cache, "link search")
			if createEarlierRoot {
				if err := os.Mkdir(earlier, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			journal := filepath.Join(cache, "compiler-CC")
			work := compilerWorkDir(journal)
			build := filepath.Join(work, "go-build12", "b001")
			if err := os.MkdirAll(build, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(journal, 0o700); err != nil {
				t.Fatal(err)
			}
			call := compilerCall{Dir: dir, Args: []string{
				"-o", filepath.Join(build, "_cgo_.o"), "main.o", "-L", earlier, "-L", dir, "-lsample",
			}}
			config := compilerConfig{Directory: journal, Command: []string{cc}, WorkDir: work}
			ctx := t.Context()
			if status := call.runObservedLink(ctx, config, format, 1, io.Discard, os.Stderr); status != 0 {
				t.Fatalf("real link status = %d", status)
			}
			if current, err := CompilerCurrent(ctx, journal, config.Command); !current || err != nil {
				t.Fatalf("initial CompilerCurrent = %v, %v", current, err)
			}
			if err := os.MkdirAll(earlier, 0o700); err != nil {
				t.Fatal(err)
			}
			// #nosec G703 -- fixed name beneath the owned test directory.
			if err := os.WriteFile(filepath.Join(earlier, "libsample.a"), data, 0o600); err != nil {
				t.Fatal(err)
			}
			if current, err := CompilerCurrent(ctx, journal, config.Command); current || err != nil {
				t.Fatalf("CompilerCurrent after shadow = %v, %v", current, err)
			}
		})
	}
}

func TestGNULinkObservesAThinArchiveMember(t *testing.T) {
	if hostLinkFormat() != linkGNU {
		t.Skip("requires GNU linker dependency records")
	}
	cc, ccErr := exec.LookPath("cc")
	ar, arErr := exec.LookPath("ar")
	if ccErr != nil || arErr != nil {
		t.Skip("no C compiler or archiver")
	}
	dir := t.TempDir()
	journal := filepath.Join(dir, "compiler-CC")
	work := compilerWorkDir(journal)
	build := filepath.Join(work, "go-build12", "b001")
	for _, path := range []string{journal, build, filepath.Join(dir, "object root"), filepath.Join(dir, "library root")} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, contents string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(name string, args ...string) {
		t.Helper()
		// #nosec G204 -- owned fixture, fixed arguments and selected local tools.
		cmd := exec.CommandContext(t.Context(), name, args...)
		cmd.Dir = dir
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("fixture tool: %v: %s", err, output)
		}
	}
	write("main.c", "int value(void); int main(void) { return value(); }\n")
	write("value.c", "int value(void) { return 7; }\n")
	run(cc, "-c", "main.c", "-o", "main.o")
	run(cc, "-c", "value.c", "-o", "object root/value.o")
	run(ar, "rcsT", "library root/libsample.a", "object root/value.o")
	call := compilerCall{Dir: dir, Args: []string{
		"-o", filepath.Join(build, "_cgo_.o"), "main.o", "-L", "library root", "-lsample",
	}}
	config := compilerConfig{Directory: journal, Command: []string{cc}, WorkDir: work}
	ctx := t.Context()
	if status := call.runObservedLink(ctx, config, linkGNU, 1, io.Discard, os.Stderr); status != 0 {
		t.Fatalf("real link status = %d", status)
	}
	if current, err := CompilerCurrent(ctx, journal, config.Command); !current || err != nil {
		t.Fatalf("initial CompilerCurrent = %v, %v", current, err)
	}
	write("value.c", "int value(void) { return 9; }\n")
	run(cc, "-c", "value.c", "-o", "object root/value.o")
	if current, err := CompilerCurrent(ctx, journal, config.Command); current || err != nil {
		t.Fatalf("CompilerCurrent after replacing only the thin member = %v, %v", current, err)
	}
}

func TestGNULinkInfoPreservesUnescapedPaths(t *testing.T) {
	dir := t.TempDir()
	work := filepath.Join(dir, "work")
	output := filepath.Join(work, "go-build12", "b001", "output file")
	helper := filepath.Join(filepath.Dir(output), "main.o")
	selected := "lib # $ quote/libsample.a"
	dependency := "toolkit/sysroot/../crt.o"
	data := []byte(output + ": \\\n  " + helper + " \\\n  " + selected + " \\\n  " + dependency + "\n\n" + dependency + ":\n")
	got, err := parseGNULinkInfo(dir, work, output, data)
	want := map[string]bool{linkPath(dir, selected): true, linkPath(dir, dependency): true}
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("parseGNULinkInfo = %v, %v, want %v", got, err, want)
	}
	if _, err := parseGNULinkInfo(dir, work, output+"-other", data); err == nil {
		t.Fatal("accepted a dependency file for another output")
	}
}

func TestGNUSearchPathsIncludeFailedLinkInputs(t *testing.T) {
	dir := t.TempDir()
	data := []byte("driver output\nGNU ld (GNU Binutils for Debian) 2.44\n" +
		"attempt to open first root/libsample.a failed\n" +
		"attempt to open second root/libsample.a succeeded\n" +
		"attempt to open /usr/lib/libimplicit.so failed\n")
	paths, gnu, err := gnuSearchPaths(dir, "", data, true)
	if err != nil || !gnu || len(paths) != 3 || paths[1] != linkPath(dir, "second root/libsample.a") {
		t.Fatalf("failed link paths = %v, GNU %v, error %v", paths, gnu, err)
	}
	paths, gnu, err = gnuSearchPaths(dir, "", data, false)
	if err != nil || !gnu || len(paths) != 2 || paths[0] != linkPath(dir, "first root/libsample.a") {
		t.Fatalf("successful link paths = %v, GNU %v, error %v", paths, gnu, err)
	}
}
