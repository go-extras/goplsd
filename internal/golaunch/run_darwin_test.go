package golaunch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"
)

func TestSpawnCommand(t *testing.T) {
	c := qt.New(t)
	dir := t.TempDir()
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", `test ! -e "$1" && ! read -r line && printf "%s|%s" "$PWD" "$NOTE"; printf 'msg' >&2`, "go", "missing")
	cmd.Dir = dir
	cmd.Env = []string{"PWD=" + dir, "NOTE=wrong", "NOTE=with spaces"}
	c.Assert(eligible(cmd), qt.IsTrue)
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	out, err := Output(t.Context(), cmd)
	c.Assert(err, qt.IsNil)
	c.Check(string(out), qt.Equals, dir+"|with spaces")
	c.Check(diagnostics.String(), qt.Equals, "msg")
	c.Assert(cmd.ProcessState.Success(), qt.IsTrue)
}

func TestSpawnSharedOutput(t *testing.T) {
	c := qt.New(t)
	cmd := exec.Command("/bin/sh", "-c", "i=0; while [ $i -lt 100 ]; do printf o; printf e >&2; i=$((i+1)); done; exit 7")
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	wait, err := Start(cmd)
	c.Assert(err, qt.IsNil)
	var exit *exec.ExitError
	c.Assert(wait(), qt.ErrorAs, &exit)
	c.Assert(exit.ProcessState, qt.Equals, cmd.ProcessState)
	c.Assert(exit.ExitCode(), qt.Equals, 7)
	c.Assert(buf.String(), qt.Equals, strings.Repeat("oe", 100))
}

func TestSpawnProcessGroup(t *testing.T) {
	c := qt.New(t)
	cmd := exec.Command("/bin/sleep", "10")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Assert(eligible(cmd), qt.IsTrue)
	wait, err := Start(cmd)
	c.Assert(err, qt.IsNil)
	pid := cmd.Process.Pid
	pgid, err := unix.Getpgid(pid)
	c.Check(err, qt.IsNil)
	c.Check(pgid, qt.Equals, pid)
	c.Check(cmd.Process.Kill(), qt.IsNil)
	var exit *exec.ExitError
	c.Assert(wait(), qt.ErrorAs, &exit)
	c.Check(exit.ExitCode(), qt.Equals, -1)
}

type onWrite func()

func (f onWrite) Write(p []byte) (int, error) { f(); return len(p), nil }

func TestSpawnCancellation(t *testing.T) {
	c := qt.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", "printf ready; exec /bin/sleep 15")
	cmd.Stdout = onWrite(cancel)
	var exit *exec.ExitError
	c.Assert(Run(ctx, cmd), qt.ErrorAs, &exit)
	c.Assert(ctx.Err(), qt.Equals, context.Canceled)
	c.Assert(exit.ExitCode(), qt.Equals, -1)
	canceled := exec.CommandContext(ctx, "/usr/bin/true")
	c.Assert(Run(ctx, canceled), qt.Equals, context.Canceled)
	c.Assert(canceled.Process, qt.IsNil)
}

func TestSpawnWaitDelay(t *testing.T) {
	c := qt.New(t)
	cmd := exec.Command("/bin/sh", "-c", "/bin/sleep 0.4 &")
	cmd.Stdout = io.Discard
	cmd.WaitDelay = 25 * time.Millisecond
	wait, err := Start(cmd)
	c.Assert(err, qt.IsNil)
	c.Assert(wait(), qt.Equals, exec.ErrWaitDelay)
}

func TestSpawnDescriptors(t *testing.T) {
	c := qt.New(t)
	file, err := os.CreateTemp(t.TempDir(), "out")
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(file.Close(), qt.IsNil) })
	// Deliberately leave this extra descriptor inheritable.
	duplicate, err := unix.FcntlInt(file.Fd(), unix.F_DUPFD, 70)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(unix.Close(duplicate), qt.IsNil) })
	// #nosec G204 -- Fixed shell and the number of a descriptor that this test opened.
	cmd := exec.Command("/bin/sh", "-c", fmt.Sprintf("test ! -e /dev/fd/%d && printf child", duplicate))
	cmd.Stdout = file
	wait, err := Start(cmd)
	c.Assert(err, qt.IsNil)
	c.Assert(wait(), qt.IsNil)
	_, err = fmt.Fprint(file, " parent")
	c.Assert(err, qt.IsNil)
	contents, err := os.ReadFile(file.Name())
	c.Assert(err, qt.IsNil)
	c.Assert(string(contents), qt.Equals, "child parent")

	// Count after warming up the runtime poller.
	count := func() int {
		files, err := os.ReadDir("/dev/fd")
		c.Assert(err, qt.IsNil)
		return len(files)
	}
	before := count()
	for i := range 18 {
		cmd := exec.CommandContext(t.Context(), "/usr/bin/true")
		switch i % 3 {
		case 0:
			cmd.Dir = filepath.Join(t.TempDir(), "missing")
		case 1:
			cmd.Args = append(cmd.Args, "bad\x00word")
		}
		cmd.Stdout, cmd.Stderr = new(bytes.Buffer), new(bytes.Buffer)
		err = Run(t.Context(), cmd)
		if i%3 == 2 {
			c.Assert(err, qt.IsNil)
		} else {
			c.Assert(err, qt.IsNotNil)
			c.Assert(cmd.Process, qt.IsNil)
		}
	}
	c.Assert(count(), qt.Equals, before)
}

func TestSpawnFallback(t *testing.T) {
	c := qt.New(t)
	cmd := exec.CommandContext(t.Context(), "/bin/cat")
	cmd.Stdin = strings.NewReader("input")
	c.Assert(eligible(cmd), qt.IsFalse)
	data, err := Output(t.Context(), cmd)
	c.Assert(err, qt.IsNil)
	c.Assert(string(data), qt.Equals, "input")
}

// A busy broker can be scheduled before its output copier on both
// process exit and timer expiry. Drive these events in that order.
func TestSpawnTimeoutAfterWriterExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := qt.New(t)
		reader, writer, err := os.Pipe()
		c.Assert(err, qt.IsNil)
		defer func() {
			// The test closes both ends itself unless an assertion fails first.
			for _, end := range []*os.File{reader, writer} {
				if err := end.Close(); !errors.Is(err, os.ErrClosed) {
					c.Check(err, qt.IsNil)
				}
			}
		}()
		_, err = writer.WriteString("complete response")
		c.Assert(err, qt.IsNil)
		pipe := outputPipe{read: reader}
		c.Assert(pipe.finishedWriting(), qt.IsFalse)
		c.Assert(writer.Close(), qt.IsNil)
		c.Assert(pipe.finishedWriting(), qt.IsTrue)
		s := streams{pipes: []outputPipe{pipe}}
		done := make(chan error, 1)
		result := make(chan error, 1)
		go func() { result <- s.finish(time.Second, done) }()
		synctest.Wait()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		data, readErr := io.ReadAll(reader)
		c.Check(reader.Close(), qt.IsNil)
		done <- readErr
		c.Assert(<-result, qt.IsNil)
		c.Assert(readErr, qt.IsNil)
		c.Assert(string(data), qt.Equals, "complete response")
		c.Assert(pipe.finishedWriting(), qt.IsTrue)
	})
}

func TestSpawnWaitingForSlot(t *testing.T) {
	c := qt.New(t)
	starting <- struct{}{}
	defer func() { <-starting }()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/true")
	cmd.Stdout = new(bytes.Buffer)
	c.Assert(Run(ctx, cmd), qt.ErrorIs, context.DeadlineExceeded)
	c.Assert(cmd.Process, qt.IsNil)
}

func TestSpawnReleasesBeforeWait(t *testing.T) {
	c := qt.New(t)
	first := exec.Command("/usr/bin/true")
	first.Stdout = new(bytes.Buffer)
	wait, err := Start(first)
	c.Assert(err, qt.IsNil)
	defer func() { c.Assert(wait(), qt.IsNil) }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	second := exec.CommandContext(ctx, "/usr/bin/true")
	second.Stdout = new(bytes.Buffer)
	c.Assert(Run(ctx, second), qt.IsNil)
}
