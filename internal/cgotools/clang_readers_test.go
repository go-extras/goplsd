package cgotools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/go-extras/goplsd/internal/safefs"
)

func TestClangReadersIndependentFiles(t *testing.T) {
	work := t.TempDir()
	compiler := []string{"/usr/bin/clang"}
	dir := compilerPreambleDir(work)
	input := func(name string) compilerCall {
		return compilerCall{
			DriverPlan: true, DriverTools: []compilerFile{{Physical: compiler[0]}},
			Args:         []string{"-E", "-dM", "-xc", filepath.Join(dir, name)},
			Preprocessed: &preprocessorObservation{},
		}
	}
	one := input("cgo-gcc-input-1.c")
	next := input("cgo-gcc-input-2.c")
	active := clangReaders{one}
	if active.independent(one, compiler, work) || !active.independent(next, compiler, work) {
		t.Fatal("only a distinct preamble can reserve its own stem")
	}
	if active.canAdd(next, compiler, work) != (runtime.GOOS == "darwin") {
		t.Fatal("unexpected host selection")
	}
	if active.canAdd(next, []string{"clang", "-Os"}, work) || active.canAdd(next, []string{"other"}, work) {
		t.Fatal("unexpected compiler selection")
	}
	for _, name := range []string{"cgo-gcc-input-.c", "cgo-gcc-input-1.C", "cgo-gcc-input-name.c", "../cgo-gcc-input-2.c", "other.c"} {
		if active.independent(input(name), compiler, work) {
			t.Errorf("accepted %q", name)
		}
	}
	for _, alter := range []func(*compilerCall){
		func(c *compilerCall) { c.Link = true },
		func(c *compilerCall) { c.Generated = []compilerWorkFile{{Name: "go-build1/b001/file.h"}} },
		func(c *compilerCall) { c.Fortran = &fortranObservation{} },
		func(c *compilerCall) { c.Assembly = &objectObservation{} },
		func(c *compilerCall) { c.Preprocessed = nil },
		func(c *compilerCall) { c.Preprocessed = &preprocessorObservation{Status: 1} },
		func(c *compilerCall) { c.DriverPlan = false },
		func(c *compilerCall) { c.Args = append([]string{"-fpass-plugin=test.dylib"}, c.Args...) },
	} {
		c := next
		alter(&c)
		if active.independent(c, compiler, work) {
			t.Error("accepted a serial-only action")
		}
	}
	named := next
	named.Args = []string{"-o", filepath.Join(work, "go-build1", "file.o"), "-c", "test.c"}
	if !active.independent(named, compiler, work) {
		t.Fatal("rejected named input")
	}
	stdin := next
	stdin.Args = []string{"-E", "-dM", "-xc", "-"}
	if !active.independent(stdin, compiler, work) {
		t.Fatal("rejected standard input")
	}
}

func TestClangReadersTakeTheNextRecord(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const n = maxClangQueue
		first, later := errors.New("first"), errors.New("later")
		slow, rest := make(chan struct{}), make(chan struct{})
		started := make(chan int, n)
		done := make(chan struct{})
		var ok bool
		var err error
		go func() {
			defer close(done)
			ok, err = runClangChecks(t.Context(), n, func(i int) (bool, error) {
				started <- i
				if i == 0 {
					<-slow
					return false, first
				}
				if i == 1 {
					<-rest
					return false, later
				}
				<-rest
				return true, nil
			})
		}()
		synctest.Wait()
		if got := len(started); got != maxClangReaders {
			t.Errorf("started with %d busy readers, want %d", got, maxClangReaders)
		}
		close(rest)
		synctest.Wait()
		if got := len(started); got != n {
			t.Errorf("slow first action held up the queue after %d records", got)
		}
		select {
		case <-done:
			t.Error("verification returned before the slow reader finished")
		default:
		}
		close(slow)
		<-done
		if ok || !errors.Is(err, first) {
			t.Errorf("out-of-order completion returned %t, %v", ok, err)
		}
		close(started)
		var seen [n]bool
		for i := range started {
			if seen[i] {
				t.Errorf("record %d replayed twice", i)
			}
			seen[i] = true
		}
	})
}

func TestClangReadersRecheckLinkPlans(t *testing.T) {
	work := t.TempDir()
	compiler := []string{"/usr/bin/clang"}
	output := filepath.Join(work, "go-build143", "b002", "_cgo_.o")
	link := compilerCall{Link: true, DriverPlan: true, Args: []string{"-o", output, "other.o"}}
	batch := clangReaders{}
	if !batch.independent(link, compiler, work) {
		t.Fatal("link plan with its own placeholder was serialized")
	}
	for _, alter := range []func(*compilerCall){
		func(c *compilerCall) { c.DriverPlan = false },
		func(c *compilerCall) { c.Args = []string{"-o", filepath.Join(work, "_cgo_.o")} },
		func(c *compilerCall) { c.Assembly = &objectObservation{} },
		func(c *compilerCall) { c.Generated = []compilerWorkFile{{Name: "go-build1/x"}} },
	} {
		other := link
		alter(&other)
		if batch.independent(other, compiler, work) {
			t.Fatal("queued link plan requiring serial work")
		}
	}
}

func TestClangReadersCancelQueuedWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		started := make(chan struct{}, maxClangQueue)
		done := make(chan error, 1)
		go func() {
			_, err := runClangChecks(ctx, maxClangQueue, func(_ int) (bool, error) {
				started <- struct{}{}
				<-ctx.Done()
				return false, ctx.Err()
			})
			done <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("verification error %v", err)
		}
		if got := len(started); got != maxClangReaders {
			t.Errorf("started %d actions, want only the %d already running", got, maxClangReaders)
		}
	})
}

func TestClangReadersRecheckPreambles(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("requires Apple Clang")
	}
	clang, err := exec.LookPath("/usr/bin/clang")
	if err != nil {
		t.Skip("Apple Clang unavailable")
	}
	root := t.TempDir()
	t.Chdir(root)
	journal := filepath.Join(root, "journal")
	work := compilerWorkDir(journal)
	dir := compilerPreambleDir(work)
	for _, path := range []string{journal, dir} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TMPDIR", dir)
	compiler := []string{clang}
	encoded, err := json.Marshal(compilerConfig{Command: compiler, Directory: journal, WorkDir: work})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(compilerKey+"_CC", string(encoded))
	const count = maxClangReaders + 1
	for i := range count {
		path := filepath.Join(dir, fmt.Sprintf("cgo-gcc-input-%d.c", i))
		src := fmt.Sprintf("#if __has_include(\"new%d.h\")\n#define ANSWER 10\n#else\n#define ANSWER 11\n#endif\n", i)
		if err := os.WriteFile(path, []byte(src), 0600); err != nil {
			t.Fatal(err)
		}
		args := []string{compilerAdapter, "CC", "-E", "-dM", "-xc", path}
		var stderr bytes.Buffer
		if status, ok := runCompiler(t.Context(), args, strings.NewReader(""), io.Discard, &stderr); status != 0 || !ok {
			t.Fatalf("compiler status %d, selected %t: %s", status, ok, stderr.String())
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	paths, err := filepath.Glob(filepath.Join(journal, "*.json"))
	if err != nil || len(paths) != count {
		t.Fatalf("records %v, %v", paths, err)
	}
	records, err := safefs.OpenRoot(journal)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := records.Close(); err != nil {
			t.Error(err)
		}
	}()
	var batch clangReaders
	for _, path := range paths {
		raw, _, err := safefs.ReadFile(t.Context(), records, filepath.Base(path), maxCompilerRecord)
		if err != nil {
			t.Fatal(err)
		}
		var c compilerCall
		if err := json.Unmarshal(raw, &c); err != nil {
			t.Fatal(err)
		}
		if !batch.canAdd(c, compiler, work) {
			t.Fatalf("expected a batch for %s", c.source())
		}
		if len(batch) < maxClangReaders {
			batch = append(batch, c)
		}
	}
	clean := func() {
		t.Helper()
		names, err := filepath.Glob(filepath.Join(dir, "cgo-gcc-input-*"))
		if err != nil || len(names) != 0 {
			t.Fatalf("remaining inputs %v, %v", names, err)
		}
	}
	canceled, stop := context.WithCancel(t.Context())
	stop()
	if ok, err := batch.run(canceled, compiler, work); ok || err == nil || len(batch) != 0 {
		t.Fatalf("canceled batch: %t, %v, %d pending", ok, err, len(batch))
	}
	clean()
	if ok, err := CompilerCurrent(t.Context(), journal, compiler); !ok || err != nil {
		t.Fatalf("unchanged replay: %t, %v", ok, err)
	}
	clean()
	// Journal record order follows content hashes. Change each input
	// separately so both the full batch and its final partial batch fail.
	for i := range count {
		header := filepath.Join(dir, fmt.Sprintf("new%d.h", i))
		if err := os.WriteFile(header, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if ok, err := CompilerCurrent(t.Context(), journal, compiler); ok || err != nil {
			t.Fatalf("changed header %d: %t, %v", i, ok, err)
		}
		if err := os.Remove(header); err != nil {
			t.Fatal(err)
		}
		clean()
	}
}
