package cgotools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/go-extras/goplsd/internal/watch"
)

func TestCompilerSearchProof(t *testing.T) {
	cc, err := exec.LookPath("gcc")
	if err != nil || gccTarget([]string{cc}) == "" {
		t.Skip("requires native GNU GCC")
	}
	ctx := t.Context()
	root := t.TempDir()
	t.Chdir(root)
	journal := filepath.Join(root, "compiler-CC")
	work := compilerWorkDir(journal)
	out := filepath.Join(work, "go-build18", "b000", "main.o")
	for _, dir := range []string{"early/sub", "late/sub", journal, filepath.Dir(out), compilerPreambleDir(work)} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("late/sub/leaf.h", "#define VAL 1\n")
	write("late/lib.h", "#include <sub/leaf.h>\n")
	write("input.c", "#include <lib.h>\n#if __has_include(\"sub/optional.h\")\n#define EXTRA 1\n#else\n#define EXTRA 2\n#endif\nint f(void) {return VAL+EXTRA;}\n")
	if record, err := observeCompilerFile(ctx, filepath.Join(root, "input.c")); err != nil || record.Proof == (watch.FileDigestProof{}) {
		t.Skip("requires a local filesystem with change generations")
	}
	command := []string{cc}
	conf, err := json.Marshal(compilerConfig{Command: command, Directory: journal, WorkDir: work})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(compilerKey+"_CC", string(conf))
	t.Setenv("PATH", "/usr/bin:/bin")
	// An empty LIBRARY_PATH adds the current directory to the GCC
	// search. Use the actual default environment, restoring it on exit.
	for _, key := range []string{"CPATH", "C_INCLUDE_PATH", "CPLUS_INCLUDE_PATH", "LIBRARY_PATH", "LD_LIBRARY_PATH", "GCC_COLORS"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	compile := func(input string) {
		t.Helper()
		var stderr bytes.Buffer
		if code, ok := runCompiler(ctx, []string{compilerAdapter, "CC", "-g", "-Iearly", "-I", "late", "-o", out, "-c", input}, bytes.NewReader(nil), io.Discard, &stderr); code != 0 || !ok {
			t.Fatalf("compiler status %d, selected %t: %s", code, ok, stderr.String())
		}
	}
	compile("input.c")
	files, err := filepath.Glob(filepath.Join(journal, "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("journal records %q, err=%v", files, err)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var saved compilerCall
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Search == ([32]byte{}) || saved.Preprocessed != nil || saved.Assembly == nil || !saved.Assembly.NoAssemblyInputs {
		t.Fatal("expected a complete lookup record, an assembly report and no second expanded translation unit")
	}
	// The uncached verifier must still be able to reconstruct the object
	// when there is no expanded source digest.
	if ok, err := CompilerCurrent(ctx, journal, command); !ok || err != nil {
		t.Fatalf("cold replay of the exact object: %t, %v", ok, err)
	}
	var v CompilerVerifier
	verify := func(want bool) {
		t.Helper()
		if current, err := v.Current(ctx, journal, command); current != want || err != nil {
			t.Fatalf("current=%t, want %t; err=%v", current, want, err)
		}
	}
	// The compiler did not select this header. Merely replaying -M
	// would miss the new result of __has_include at first use.
	write("early/sub/optional.h", "")
	verify(false)
	if err := os.Remove("early/sub/optional.h"); err != nil {
		t.Fatal(err)
	}
	write("early/sub/leaf.h", "#define VAL 9\n")
	verify(false)
	if err := os.Remove("early/sub/leaf.h"); err != nil {
		t.Fatal(err)
	}
	verify(true)
	first := v.proof
	if first != nil && !first.usedStamp {
		t.Fatal("did not validate the initial lookup record")
	}
	if first == nil {
		t.Fatal("did not retain a fully replayed default GNU C action")
	}
	verify(true)
	if v.proof != first {
		t.Fatal("replayed an unchanged compiler action")
	}
	write("early/sub/leaf.h", "#define VAL 9\n")
	verify(false)
	if err := os.Remove("early/sub/leaf.h"); err != nil {
		t.Fatal(err)
	}
	verify(true)
	write("early/sub/optional.h", "")
	verify(false)
	if err := os.Remove("early/sub/optional.h"); err != nil {
		t.Fatal(err)
	}
	verify(true)
	// The driver can choose a precompiled header even if there is
	// no corresponding text header in an earlier search directory.
	precompiled := "early/sub/leaf.h.gch"
	write(precompiled, "invalid precompiled header")
	if v.proof == nil {
		t.Fatal("proof vanished before the new candidate appeared")
	}
	dr, err := os.OpenRoot(journal)
	if err != nil {
		t.Fatal(err)
	}
	if v.proof.matches(ctx, dr, v.proof.names, command) {
		t.Error("missed a new precompiled header")
	}
	if err := dr.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(precompiled); err != nil {
		t.Fatal(err)
	}
	verify(true)
	write("input2.c", "int y;\n")
	compile("input2.c")
	verify(true)
	if v.proof == nil || len(v.proof.names) != 2 {
		t.Fatal("did not extend proof after a new command")
	}
	// Add a failing preamble to the two successful object actions.
	// Only the failing command should need another compiler invocation.
	checkMixedJournal(t, journal, command)
	verify(true)
	old, err := os.Stat("late/sub/leaf.h")
	if err != nil {
		t.Fatal(err)
	}
	write("late/sub/leaf.h", "#define VAL 8\n")
	if err := os.Chtimes("late/sub/leaf.h", old.ModTime(), old.ModTime()); err != nil {
		t.Fatal(err)
	}
	verify(false)
}

func checkMixedJournal(t *testing.T, journal string, command []string) {
	t.Helper()
	ctx := t.Context()
	preamble := "#if __has_include(\"change.h\")\n#error present\n#else\n#error absent\n#endif\n"
	var stderr bytes.Buffer
	status, ok := runCompiler(ctx, []string{compilerAdapter, "CC", "-E", "-dM", "-xc", "-"},
		strings.NewReader(preamble), io.Discard, &stderr)
	if !ok || status != 1 || !strings.Contains(stderr.String(), "#error absent") {
		t.Fatalf("preprocessing status %d, handled %t, diagnostic %q", status, ok, stderr.String())
	}
	var v CompilerVerifier
	verify := func(want bool) {
		t.Helper()
		if got, err := v.Current(ctx, journal, command); got != want || err != nil {
			t.Fatalf("mixed journal current=%t, want %t, err=%v", got, want, err)
		}
	}
	verify(true)
	first := v.proof
	if first == nil || !first.usedStamp || len(first.names) != 3 || len(v.replay) != 1 {
		t.Fatalf("expected two retained objects and one replay, got %v", v.replay)
	}
	verify(true)
	if v.proof != first {
		t.Fatal("a failing preprocessor discarded the two unrelated actions")
	}
	// The output, exit code and dependency list are unchanged. Only the
	// diagnostic text can distinguish the new answer.
	if err := os.WriteFile("change.h", nil, 0600); err != nil {
		t.Fatal(err)
	}
	verify(false)
	if err := os.Remove("change.h"); err != nil {
		t.Fatal(err)
	}
	verify(true)

	// A successful stdin macro probe has no named source to pin. It
	// must be replayed as well, even with no preprocessor diagnostic.
	stderr.Reset()
	probe := "#if __has_include(\"define.h\")\n#define FLAG 1\n#endif\n"
	status, ok = runCompiler(ctx, []string{compilerAdapter, "CC", "-E", "-dM", "-xc", "-"},
		strings.NewReader(probe), io.Discard, &stderr)
	if !ok || status != 0 {
		t.Fatalf("macro status %d, handled %t, diagnostic %q", status, ok, stderr.String())
	}
	verify(true)
	if v.proof == nil || len(v.proof.names) != 4 || len(v.replay) != 2 {
		t.Fatalf("expected two retained objects and two replays, got %v", v.replay)
	}
	if err := os.WriteFile("define.h", nil, 0600); err != nil {
		t.Fatal(err)
	}
	verify(false)
	if err := os.Remove("define.h"); err != nil {
		t.Fatal(err)
	}
	verify(true)
}

func TestHeaderProofNames(t *testing.T) {
	for name, source := range map[string]string{
		"splice":            "#inc\\\nlude \"value.h\"\n",
		"multiline comment": " # /*\n*/ include /*ok*/ \"value.h\"\n",
		"quoted comment":    "const char* p=\"/*\";\n# include_next \"value.h\"\n",
		"CRLF":              "\xef\xbb\xbf#inc\\\r\nlude \"value.h\"\r\n",
		"macro stack":       "#pragma push_macro(\"bool\")\n#include \"value.h\"\n#pragma pop_macro(\"bool\")",
		"conditional":       "#if 0\n#include \"value.h\"\n#endif\n",
	} {
		t.Run(name, func(t *testing.T) {
			h := scanHeaderRequests([]byte(source))
			if h == nil || len(h.names) != 1 || !h.names[0].quoted || h.names[0].name != "value.h" {
				t.Fatalf("requests = %+v", h)
			}
		})
	}
	for name, source := range map[string]string{
		"digraph":    "%:include \"x.h\"",
		"trigraph":   "??=include \"x.h\"",
		"macro call": "#include MAKE(file)\n",
		"embed":      "#embed \"bytes\"",
		"pragma":     "#pragma GCC dependency \"version.h\"",
		"operator":   "#define OPT(x) __has_include(x)\n",
		"comment":    " /*",
		"nul":        "#include \"x\x00y\"",
		"raw string": "R\"xxx(\n",
	} {
		t.Run(name, func(t *testing.T) {
			if scanHeaderRequests([]byte(source)) != nil {
				t.Fatal("accepted uncertain C input")
			}
		})
	}
}

func TestHeaderProofOperators(t *testing.T) {
	ops := map[string]bool{"__has_include": true}
	defs := map[string][]string{
		"FEATURE": {"(K) LIB_##K"},
		"LIB_OK":  {"1"},
		"PASTE":   {"(a,b) a ## b"},
		"INVOKE":  {"PASTE"},
		"CREATE":  {"(x) __has_ ## x"},
	}
	for cond, want := range map[string]bool{
		"defined(__has_include) && __has_include(<absent.h>)": true,
		"FEATURE(OK)":                          true,
		"__has_include(FILE)":                  false,
		"INVOKE(__has_,include)(\"absent.h\")": false,
		"CREATE(include)(\"absent.h\")":        false,
	} {
		s := &compilerSelection{work: t.TempDir(), lookups: map[string]lookupState{}}
		dir := t.TempDir()
		if s.pinCondition(cond, dir, []string{dir}, ops, defs, map[string]bool{}) != want {
			t.Errorf("condition %q, want %v", cond, want)
		}
		if strings.Contains(cond, "defined(") {
			if _, ok := s.lookups[dir+"/absent.h"]; !ok {
				t.Error("missing the absent header binding")
			}
			if _, err := os.Stat(dir + "/absent.h"); !errors.Is(err, os.ErrNotExist) {
				t.Error(err)
			}
		}
	}
}

func TestCompilerSearchBeyondPrivateBuild(t *testing.T) {
	work := t.TempDir()
	loc := work + "/go-build1"
	journal, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := journal.Close(); err != nil {
			t.Error(err)
		}
	})
	command := []string{"/usr/bin/gcc"}
	proof := func() *compilerSelection {
		// Model the search retained after capture. GCC keeps its driver
		// requirements in the lookup set, so this test needs no tool probe.
		s := &compilerSelection{
			work: work, driver: command[0], journal: journal.Name(),
			plan: &compilerSearch{}, lookups: map[string]lookupState{},
		}
		for _, header := range []string{"b001/x.h", "b001/../../optional.h", "b001/../../link/../included.h", "b001/../b002/other.h"} {
			if !s.pinCandidate(loc + "/" + header) {
				t.Fatalf("pinning %s failed", header)
			}
		}
		return s
	}
	match := func(s *compilerSelection) bool { return s.matches(t.Context(), journal, nil, command) }
	first := proof()
	if !match(first) {
		t.Fatal("unmodified proof failed")
	}
	if err := os.WriteFile(work+"/optional.h", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if match(first) {
		t.Fatal("missed include outside generated tree")
	}
	target := t.TempDir()
	if err := os.Mkdir(target+"/child", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target+"/child", work+"/link"); err != nil {
		t.Fatal(err)
	}
	second := proof()
	if err := os.WriteFile(target+"/included.h", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if match(second) {
		t.Fatal("cleaned away a directory link in an external path")
	}
	// The raw spelling names a real file at a different location.
	// Do not read the file at the cleaned path for its directives.
	probe := &compilerSelection{work: work, lookups: make(map[string]lookupState)}
	if probe.pinCandidate(work + "/link/../included.h") {
		t.Fatal("used the cleaned spelling for a different file")
	}
	if err := os.Remove(target + "/included.h"); err != nil {
		t.Fatal(err)
	}
	third := proof()
	if err := os.Symlink(work+"/missing", loc); err != nil {
		t.Fatal(err)
	}
	if match(third) {
		t.Fatal("accepted a dangling link at the retired Go work tree")
	}
}

func TestVerifyProofItems(t *testing.T) {
	for _, n := range []int{0, 1, 63, 64, 127, 129, 513} {
		hits := make([]atomic.Int32, n)
		if !verifyProofItems(n, func(i int) bool { return hits[i].Add(1) == 1 }) {
			t.Fatalf("checked an item twice at n=%d", n)
		}
		for i := range hits {
			if hits[i].Load() != 1 {
				t.Fatalf("did not check item %d at n=%d", i, n)
			}
		}
		if n > 0 && verifyProofItems(n, func(i int) bool { return i != n-1 }) {
			t.Fatal("missed the last failure")
		}
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var active atomic.Int32
		done := make(chan bool, 1)
		go func() {
			done <- verifyProofItems(513, func(i int) bool {
				active.Add(1)
				defer active.Add(-1)
				<-ctx.Done()
				return false
			})
		}()
		synctest.Wait()
		if got, want := int(active.Load()), min(4, runtime.GOMAXPROCS(0)); got != want {
			t.Errorf("workers=%d, want %d", got, want)
		}
		cancel()
		if <-done || active.Load() != 0 {
			t.Fatal("canceled verification succeeded or returned with active workers")
		}
	})
}
