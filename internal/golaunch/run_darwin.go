package golaunch

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"reflect"
	"time"

	"golang.org/x/sys/unix"
)

// Output collects standard output from a new SDK command. Its callers only
// need the exit status on failure. As with Run, retain an explicit Stderr.
func Output(ctx context.Context, cmd *exec.Cmd) ([]byte, error) {
	if cmd.Stdout != nil || !eligible(cmd) {
		return cmd.Output()
	}
	var output bytes.Buffer
	cmd.Stdout = &output
	err := run(ctx, cmd)
	return output.Bytes(), err
}

func run(ctx context.Context, cmd *exec.Cmd) error {
	if !eligible(cmd) || cmd.Cancel == nil {
		return cmd.Run()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	wait, err := spawn(ctx, cmd)
	if err != nil {
		return err
	}
	canceled := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() {
		canceled <- cmd.Cancel()
	})
	err = wait()
	if !stop() {
		if cancelErr := <-canceled; err == nil && !errors.Is(cancelErr, os.ErrProcessDone) {
			if cancelErr != nil {
				return cancelErr
			}
			return ctx.Err()
		}
	}
	return err
}

// Start is the hook for the embedded gocommand runner, which controls
// cancellation and signals its own process group. It supplies exec.Command
// without a context. The caller must call wait exactly once on success.
func Start(cmd *exec.Cmd) (wait func() error, err error) {
	if eligible(cmd) && cmd.Cancel == nil {
		return spawn(context.Background(), cmd)
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd.Wait, nil
}

type outputPipe struct {
	read *os.File
	dst  io.Writer
}

type streams struct {
	owned []*os.File // descriptors to drop in the parent immediately after spawn
	pipes []outputPipe
}

func (s *streams) writer(w io.Writer) (*os.File, error) {
	if w == nil {
		return s.owned[0], nil
	}
	if file, ok := w.(*os.File); ok {
		return file, nil
	}
	r, p, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	s.owned = append(s.owned, p)
	s.pipes = append(s.pipes, outputPipe{r, w})
	return p, nil
}

func (s *streams) closeReaders() {
	for _, p := range s.pipes {
		//nolint:errcheck // No output is read after this point.
		_ = p.read.Close()
	}
}

// A concurrent posix_spawn can copy our pipe writers before either
// child executes. Even CLOEXEC_DEFAULT drops those copies only after
// processing the descriptor table, which can include thousands of open
// checkout directories. Until then an unrelated reader cannot see EOF.
//
// Keep pipe creation, spawn, and the parent's close together. The children
// run concurrently. Neither output copying nor Wait holds the slot.
var starting = make(chan struct{}, 1)

func spawn(ctx context.Context, cmd *exec.Cmd) (func() error, error) {
	select {
	case starting <- struct{}{}:
		defer func() { <-starting }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	devnull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	s := &streams{owned: []*os.File{devnull}}
	defer func() {
		for _, f := range s.owned {
			//nolint:errcheck // The child has its own copies of these descriptors.
			_ = f.Close()
		}
		if cmd.Process == nil {
			s.closeReaders()
		}
	}()
	stdout, err := s.writer(cmd.Stdout)
	if err != nil {
		return nil, err
	}
	stderr := stdout
	// A single pipe preserves ordering and prevents concurrent writes.
	if cmd.Stdout == nil || !reflect.ValueOf(cmd.Stdout).Comparable() || cmd.Stdout != cmd.Stderr {
		stderr, err = s.writer(cmd.Stderr)
		if err != nil {
			return nil, err
		}
	}
	process, err := system().start(cmd, [3]*os.File{devnull, stdout, stderr})
	if err != nil {
		return nil, err
	}
	cmd.Process = process
	done := make(chan error, len(s.pipes))
	for _, pipe := range s.pipes {
		go func() {
			_, err := io.Copy(pipe.dst, pipe.read)
			//nolint:errcheck // The copy result decides, and a timeout may have closed the pipe.
			_ = pipe.read.Close()
			done <- err
		}()
	}
	return func() error {
		state, err := process.Wait()
		cmd.ProcessState = state
		if err == nil && !state.Success() {
			err = &exec.ExitError{ProcessState: state}
		}
		if copyErr := s.finish(cmd.WaitDelay, done); err == nil {
			err = copyErr
		}
		return err
	}, nil
}

// After the process exits, a descendant may still hold the pipe open.
// Close our readers on timeout and join the copies before returning.
func (s *streams) finish(delay time.Duration, done <-chan error) error {
	var timeout <-chan time.Time
	if delay > 0 && len(s.pipes) > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		timeout = timer.C
	}
	var first error
	for n := len(s.pipes); n > 0; {
		select {
		case err := <-done:
			n--
			if first == nil {
				first = err
			}
		case <-timeout:
			timeout = nil
			// A scheduled-out copier can outlive the timer even when
			// every child has closed its end. Let it drain the finite
			// tail and deliver its own result. Interrupt only pipes
			// that may still have a writer.
			for _, pipe := range s.pipes {
				if !pipe.finishedWriting() {
					//nolint:errcheck // The copier may have closed the pipe.
					_ = pipe.read.Close()
					first = exec.ErrWaitDelay
				}
			}
		}
	}
	return first
}

// finishedWriting never consumes data or changes the pipe's blocking
// mode. Control pins the descriptor against close and reuse by another
// concurrent SDK command. An inconclusive poll keeps the normal timeout.
func (p outputPipe) finishedWriting() bool {
	raw, err := p.read.SyscallConn()
	if err != nil {
		return errors.Is(err, os.ErrClosed)
	}
	var closed bool
	err = raw.Control(func(fd uintptr) {
		// #nosec G115 -- Descriptors are C ints.
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		n, pollErr := unix.Poll(fds, 0)
		closed = pollErr == nil && n == 1 && fds[0].Revents&unix.POLLHUP != 0 &&
			fds[0].Revents&(unix.POLLERR|unix.POLLNVAL) == 0
	})
	if err != nil {
		// RawConn returns the poller's internal close error. File.Stat
		// maps it to os.ErrClosed when the copier has already exited.
		_, statErr := p.read.Stat()
		return errors.Is(statErr, os.ErrClosed)
	}
	return closed
}
