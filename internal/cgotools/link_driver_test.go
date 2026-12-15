package cgotools

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The linker's dependency report names libraries and object files. Replacing
// the executable that produced the report also invalidates the cached link.
func TestLinkRechecksTheDriverSelectedLinker(t *testing.T) {
	format := hostLinkFormat()
	if format == linkUnobserved {
		t.Skip("requires a supported linker")
	}
	compiler := "clang"
	if format == linkGNU {
		compiler = "gcc"
	}
	ccPath, err := exec.LookPath(compiler)
	if err != nil {
		t.Skipf("no local %s compiler", compiler)
	}
	cache := t.TempDir()
	command := []string{ccPath}
	// #nosec G204 -- owned fixture, fixed local compiler and arguments.
	cc := exec.CommandContext(t.Context(), command[0], "-c", "-x", "c", "-", "-o", "main.o")
	cc.Dir = cache
	cc.Stdin = bytes.NewBufferString("int main(void) { return 0; }\n")
	if log, err := cc.CombinedOutput(); err != nil {
		t.Fatalf("compile fixture object: %v: %s", err, log)
	}
	object, err := os.ReadFile(filepath.Join(cache, "main.o")) // #nosec G304 -- fixed file in the owned fixture.
	if err != nil {
		t.Fatal(err)
	}
	const workingLinker = "#!/bin/sh\ntest A = A || exit 17\nexec /usr/bin/ld \"$@\"\n"
	const brokenLinker = "#!/bin/sh\ntest B = A || exit 17\nexec /usr/bin/ld \"$@\"\n"
	changes := []string{"rewrite", "earlier candidate"}
	if format == linkGNU {
		changes = append(changes, "earlier real-ld", "rewrite plugin", "earlier plugin")
	}
	for _, change := range changes {
		t.Run(change, func(t *testing.T) {
			dir := t.TempDir()
			journal := filepath.Join(dir, "compiler-CC")
			work := compilerWorkDir(journal)
			build := filepath.Join(work, "go-build12")
			pkg := filepath.Join(build, "b001")
			first, second := filepath.Join(dir, "earlier tools"), filepath.Join(dir, "chosen tools")
			for _, path := range []string{journal, first, second, pkg} {
				if err := os.MkdirAll(path, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			write := func(name string, data []byte, mode os.FileMode) {
				t.Helper()
				// #nosec G703 -- all destinations are inside the owned test directory.
				if err := os.WriteFile(name, data, mode); err != nil {
					t.Fatal(err)
				}
			}
			name := "ld"
			good, bad := []byte(workingLinker), []byte(brokenLinker)
			if strings.HasSuffix(change, " plugin") {
				name = "liblto_plugin.so"
				good = gccLinkPlugin(t, ccPath)
				bad = make([]byte, len(good))
			}
			selected := filepath.Join(second, name)
			earlier := filepath.Join(first, name)
			if change == "earlier real-ld" {
				earlier = filepath.Join(first, "real-ld")
			}
			write(selected, good, 0o700)
			generated := filepath.Join(pkg, "_cgo_main.o")
			write(generated, object, 0o600)
			call := compilerCall{Dir: dir, Environment: os.Environ(), Args: []string{
				"-B", first + "/", "-B", second + "/", "-o", filepath.Join(pkg, "_cgo_.o"), generated,
			}}
			config := compilerConfig{Directory: journal, Command: command, WorkDir: work}
			var log bytes.Buffer
			if status := call.runObservedLink(t.Context(), config, format, 5, io.Discard, &log); status != 0 {
				t.Fatalf("initial link status = %d: %s", status, log.String())
			}
			if err := os.RemoveAll(build); err != nil {
				t.Fatal(err)
			}
			if current, err := CompilerCurrent(t.Context(), journal, command); !current || err != nil {
				t.Fatalf("CompilerCurrent after removing Go's scratch directory = %v, %v", current, err)
			}

			if strings.HasPrefix(change, "rewrite") {
				info, err := os.Stat(selected)
				if err != nil {
					t.Fatal(err)
				}
				write(selected, bad, 0o700)
				if err := os.Chtimes(selected, info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
			} else {
				write(earlier, bad, 0o700)
			}
			// A regular link against a retained object now fails. Use that
			// control to establish that the driver really used the changed tool.
			control := slices.Clone(call.Args)
			control[5], control[6] = filepath.Join(dir, "control"), filepath.Join(cache, "main.o")
			if status := compilerExit(call.command(t.Context(), command, control), nil, io.Discard, io.Discard); status == 0 {
				t.Fatal("real compiler still links after changing the selected linker")
			}
			if current, err := CompilerCurrent(t.Context(), journal, command); current || err != nil {
				t.Fatalf("CompilerCurrent after %s = %v, %v, want invalidation", change, current, err)
			}
			if strings.HasPrefix(change, "rewrite") {
				write(selected, good, 0o700)
			} else if err := os.Remove(earlier); err != nil {
				t.Fatal(err)
			}
			// Restoring the original selection and bytes allows a new
			// link to publish its observation again.
			if err := os.MkdirAll(pkg, 0o700); err != nil {
				t.Fatal(err)
			}
			write(generated, object, 0o600)
			log.Reset()
			newJournal := filepath.Join(dir, "restored-CC")
			if err := os.Mkdir(newJournal, 0o700); err != nil {
				t.Fatal(err)
			}
			config.Directory = newJournal
			if status := call.runObservedLink(t.Context(), config, format, 5, io.Discard, &log); status != 0 {
				t.Fatalf("restored link status = %d: %s", status, log.String())
			}
			if current, err := CompilerCurrent(t.Context(), newJournal, command); !current || err != nil {
				t.Fatalf("CompilerCurrent after restoring selected linker = %v, %v", current, err)
			}
		})
	}
}

// GNU ld omits GCC's plugin from its dependency file even when the driver
// selects the plugin through the same -B search as the linker.
func gccLinkPlugin(t *testing.T, compiler string) []byte {
	t.Helper()
	// #nosec G204 -- Same GCC driver as the fixture link.
	out, err := exec.CommandContext(t.Context(), compiler, "-print-file-name=liblto_plugin.so").Output()
	if err != nil {
		t.Fatal(err)
	}
	name := strings.TrimSpace(string(out))
	if !filepath.IsAbs(name) {
		t.Skip("GCC has no LTO plugin")
	}
	// #nosec G304 -- Copy the installed GCC plugin into the private -B fixture.
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestLinkDriverPlugins(t *testing.T) {
	dir := t.TempDir()
	plugin := filepath.Join(dir, "space dir", "libLTO.dylib")
	wrapper := filepath.Join(dir, "bin", "lto-wrapper")
	for _, tc := range []struct {
		args string
		want []string
	}{
		{fmt.Sprintf(`"-demangle" "-lto_library" %q "-o" "binary"`, plugin), []string{plugin}},
		{fmt.Sprintf(`-plugin %q "-plugin-opt=-fresolution=tmp.res" %q`, plugin, "-plugin-opt="+wrapper), []string{plugin, wrapper}},
		{fmt.Sprintf(`%q "-plugin-opt=-pass-through=-lgcc"`, "--plugin="+plugin), []string{plugin}},
		{`"-plugin-opt=-fresolution=/tmp/fixed.res" -o main`, nil},
	} {
		got, err := linkDriverPlugins(dir, tc.args)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("plugins in %q = %q, %v, want %q", tc.args, got, err, tc.want)
		}
	}
	if _, err := linkDriverPlugins(dir, `-plugin "truncated`); err == nil {
		t.Error("accepted a truncated plugin path")
	}
}
