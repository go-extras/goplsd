//go:build linux

package watch

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"

	qt "github.com/frankban/quicktest"
	"golang.org/x/sys/unix"
)

// A journal leaves out the opens of its own process. The tests therefore run
// their test binary again to open a file as another program does.
const otherProcess = "GOPLSD_WATCH_TEST_PROCESS"

// Background verification would race the tests that count queued opens, so
// it is off in this package's tests. The tests of it turn it on themselves.
func TestMain(m *testing.M) {
	if action := os.Getenv(otherProcess); action != "" {
		if err := actAsOtherProcess(action); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	fanotifyIdleDelay.Store(0)
	os.Exit(m.Run())
}

func actAsOtherProcess(action string) (resultErr error) {
	if action == "read" {
		paths := bufio.NewScanner(os.Stdin)
		for paths.Scan() {
			file, err := os.Open(paths.Text())
			if err != nil {
				return err
			}
			if err := file.Close(); err != nil {
				return err
			}
		}
		return paths.Err()
	}
	file, err := os.OpenFile(os.Args[1], os.O_RDWR, 0) // #nosec G703 -- The test names its own file.
	if err != nil {
		return err
	}
	switch action {
	case "hold":
		defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	case "map":
		content := os.Args[2]
		mapping, err := unix.Mmap(int(file.Fd()), 0, len(content), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
		if err := errors.Join(err, file.Close()); err != nil {
			return err
		}
		defer func() { resultErr = errors.Join(resultErr, unix.Munmap(mapping)) }()
		copy(mapping, content)
		if err := unix.Msync(mapping, unix.MS_SYNC); err != nil {
			return err
		}
	default:
		return errors.New("unknown action " + action)
	}
	if _, err := fmt.Println("ready"); err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, os.Stdin) // Until the test ends.
	return err
}

func otherProcessCommand(t *testing.T, action string, args ...string) *exec.Cmd {
	t.Helper()
	// The context of the test ends before its cleanup functions run.
	ctx := context.WithoutCancel(t.Context())
	executable, err := os.Executable()
	qt.New(t).Assert(err, qt.IsNil)
	// #nosec G204 -- The test starts its own binary.
	command := exec.CommandContext(ctx, executable, args...)
	command.Env = append(os.Environ(), otherProcess+"="+action)
	command.Stderr = os.Stderr
	return command
}

// readElsewhere lets another process open and close the files.
func readElsewhere(t *testing.T, paths ...string) {
	t.Helper()
	command := otherProcessCommand(t, "read")
	command.Stdin = strings.NewReader(strings.Join(paths, "\n"))
	qt.New(t).Assert(command.Run(), qt.IsNil)
}

// holdElsewhere lets another process keep the file open for writing.
func holdElsewhere(t *testing.T, path string) {
	t.Helper()
	keepElsewhere(t, "hold", path)
}

// mapElsewhere lets another process write the content through a memory
// mapping, which it keeps.
func mapElsewhere(t *testing.T, path, content string) {
	t.Helper()
	keepElsewhere(t, "map", path, content)
}

func keepElsewhere(t *testing.T, action string, args ...string) {
	t.Helper()
	c := qt.New(t)
	command := otherProcessCommand(t, action, args...)
	input, err := command.StdinPipe()
	c.Assert(err, qt.IsNil)
	output, err := command.StdoutPipe()
	c.Assert(err, qt.IsNil)
	c.Assert(command.Start(), qt.IsNil)
	t.Cleanup(func() {
		c.Check(input.Close(), qt.IsNil)
		c.Check(command.Wait(), qt.IsNil)
	})
	line, err := bufio.NewReader(output).ReadString('\n')
	c.Assert(err, qt.IsNil)
	c.Assert(line, qt.Equals, "ready\n")
}
