package service

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
)

const executableNamespaceHelper = "GOPLSD_TEST_EXECUTABLE_NAMESPACE_HELPER"

// TestExecutableNamespaceHelper is the child process of
// TestExecutableNamespaceFollowsTheRunningImage. It reports the namespace
// once for every line on its standard input.
func TestExecutableNamespaceHelper(t *testing.T) {
	if os.Getenv(executableNamespaceHelper) == "" {
		t.Skip("runs only as the child of TestExecutableNamespaceFollowsTheRunningImage")
	}
	fmt.Println("ready")
	lines := bufio.NewScanner(os.Stdin)
	for lines.Scan() {
		namespace, err := executableNamespace()
		if err != nil {
			fmt.Println("refused:", err)
			continue
		}
		fmt.Println("namespace:", namespace)
	}
}

// An upgrade may replace the executable's path while an older daemon runs.
// That daemon must keep its own namespace or refuse to name one.
func TestExecutableNamespaceFollowsTheRunningImage(t *testing.T) {
	c := qt.New(t)
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		_, err := executableNamespace()
		c.Assert(err, qt.ErrorIs, errUnidentifiedExecutable)
		return
	}
	self, err := os.Executable()
	c.Assert(err, qt.IsNil)
	image, err := os.ReadFile(self) // #nosec G304 -- the test binary.
	c.Assert(err, qt.IsNil)
	dir := t.TempDir()
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	running := filepath.Join(dir, "goplsd"+suffix)
	// #nosec G306 G703 -- an executable copy in this test's own directory.
	c.Assert(os.WriteFile(running, image, 0o700), qt.IsNil)
	replacement := filepath.Join(dir, "goplsd-new"+suffix)
	// #nosec G306 G703 -- another build's file in this test's own directory.
	c.Assert(os.WriteFile(replacement, append(image, "another build"...), 0o700), qt.IsNil)
	sum := sha256.Sum256(image)
	want := "namespace: goplsd-executable-sha256:" + hex.EncodeToString(sum[:])

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, running, "-test.run=^TestExecutableNamespaceHelper$") // #nosec G204 -- the copied test binary.
	cmd.Env = append(os.Environ(), executableNamespaceHelper+"=1")
	stdin, err := cmd.StdinPipe()
	c.Assert(err, qt.IsNil)
	stdout, err := cmd.StdoutPipe()
	c.Assert(err, qt.IsNil)
	c.Assert(cmd.Start(), qt.IsNil)
	lines := bufio.NewScanner(stdout)
	next := func() string {
		t.Helper()
		c.Assert(lines.Scan(), qt.IsTrue, qt.Commentf("helper output ended: %v", lines.Err()))
		return lines.Text()
	}
	c.Assert(next(), qt.Equals, "ready")
	_, err = fmt.Fprintln(stdin)
	c.Assert(err, qt.IsNil)
	c.Assert(next(), qt.Equals, want)

	if runtime.GOOS == "windows" {
		// Windows does not let an upgrade replace a running executable, but
		// it may rename it first.
		c.Assert(renameExecutable(ctx, running, filepath.Join(dir, "goplsd-old"+suffix)), qt.IsNil)
	}
	c.Assert(renameExecutable(ctx, replacement, running), qt.IsNil)
	_, err = fmt.Fprintln(stdin)
	c.Assert(err, qt.IsNil)
	got := next()
	if runtime.GOOS == "linux" || runtime.GOOS == "windows" {
		c.Assert(got, qt.Equals, want)
	} else {
		c.Assert(strings.HasPrefix(got, "refused: "+errUnidentifiedExecutable.Error()), qt.IsTrue, qt.Commentf("%s", got))
	}
	c.Assert(stdin.Close(), qt.IsNil)
	c.Assert(cmd.Wait(), qt.IsNil)
}

// renameExecutable renames an executable that the test has just written. On
// Windows another process, such as a virus scanner, can hold a new executable
// open for a moment, and the rename fails until it lets go.
func renameExecutable(ctx context.Context, from, to string) error {
	const sharingViolation = syscall.Errno(32) // ERROR_SHARING_VIOLATION
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		err := os.Rename(from, to)
		if runtime.GOOS != "windows" || !errors.Is(err, sharingViolation) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(50 * time.Millisecond):
		}
	}
}
