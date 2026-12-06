package supervisor

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/backend"
	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/keeper"
	"github.com/go-extras/goplsd/internal/localipc"
)

const restartHelperEnv = "GOPLSD_SUPERVISOR_RESTART_HELPER"

// TestRestartHelperBackend is this test binary acting as a backend process.
// Its standard input is the supervisor lifetime pipe. It reports readiness on
// standard output, as a real backend is ready before a shard can restart.
func TestRestartHelperBackend(t *testing.T) {
	mode := os.Getenv(restartHelperEnv)
	if mode == "" {
		return
	}
	if _, err := os.Stdout.Write([]byte{'\n'}); err != nil {
		os.Exit(2)
	}
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		os.Exit(2)
	}
	if mode == "exit-on-eof" {
		// Like the pinned backend: exit as soon as the supervisor closes.
		os.Exit(0)
	}
	for {
		time.Sleep(time.Hour)
	}
}

// restartFixture is a ready shard whose backend process is the helper above
// and whose keeper never answers LSP shutdown, like a backend busy finishing
// work for that session.
func restartFixture(t *testing.T, mode string) (*Pool, *process, *Session) {
	t.Helper()
	p := lifecyclePool(t, 1)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G204 -- Runs this test binary as a stand-in backend.
	cmd := exec.Command(executable, "-test.run=^TestRestartHelperBackend$")
	// A race-enabled binary sleeps for a second at exit by default. The real
	// backend is not built with the race detector.
	cmd.Env = append(os.Environ(), restartHelperEnv+"="+mode, "GORACE="+os.Getenv("GORACE")+" atexit_sleep_ms=0")
	ready, readyWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdin, cmd.Stdout = reader, readyWriter
	startErr := cmd.Start()
	if err := errors.Join(startErr, reader.Close(), readyWriter.Close()); err != nil {
		t.Fatal(errors.Join(err, writer.Close(), ready.Close()))
	}
	// A new executable can take seconds to start on a loaded host. Only the
	// stop of a running backend is measured here.
	if _, err := ready.Read(make([]byte, 1)); err != nil {
		t.Fatal(errors.Join(err, cmd.Process.Kill(), cmd.Wait(), writer.Close(), ready.Close()))
	}
	dir, err := localipc.TempDir(p.options.RuntimeDir, "epoch-")
	if err != nil {
		t.Fatal(err)
	}
	proc := &process{adapter: &backend.Adapter{}, cmd: cmd, owner: writer, dir: dir, done: make(chan struct{}), stopped: make(chan struct{}), sessions: make(map[*Session]struct{})}
	conn, peer := net.Pipe()
	client, err := keeper.New(conn, keeper.Options{Root: t.TempDir(), Identity: contract.Identity{ContextID: "context", BackendEpoch: 1, Generation: 1}})
	if err != nil {
		t.Fatal(err)
	}
	session := &Session{process: proc, keeper: client, ready: true, done: make(chan struct{}), closed: make(chan struct{})}
	proc.sessions[session] = struct{}{}
	read := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, peer)
		read <- err
	}()
	var peerErr error
	go func() {
		defer close(proc.done)
		// The tests inspect the exit status. The backend's exit closes its
		// LSP connections.
		if err := cmd.Wait(); err != nil && !errors.As(err, new(*exec.ExitError)) {
			peerErr = err
		}
		peerErr = errors.Join(peerErr, peer.Close())
	}()
	t.Cleanup(func() {
		if !channelClosed(proc.done) {
			if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Error(err)
			}
			<-proc.done
		}
		if err := <-read; err != nil && !errors.Is(err, io.ErrClosedPipe) {
			t.Error(err)
		}
		if err := errors.Join(peerErr, closeFile(writer), ready.Close()); err != nil {
			t.Error(err)
		}
	})
	p.entries["shard"] = readyEntry(proc)
	return p, proc, session
}

func TestRestartLetsBackendExitAfterUnansweredShutdown(t *testing.T) {
	t.Parallel()
	p, proc, session := restartFixture(t, "exit-on-eof")
	ctx, cancel := context.WithTimeout(t.Context(), 3*stopTimeout)
	defer cancel()
	if err := p.Restart(ctx, "shard"); err != nil {
		t.Fatalf("restart failed although the backend exited on lifetime EOF: %v", err)
	}
	<-proc.done
	if state := proc.cmd.ProcessState; !state.Success() {
		t.Fatalf("backend was terminated instead of exiting on lifetime EOF: %v", state)
	}
	select {
	case <-session.Done():
	case <-time.After(time.Second):
		t.Fatal("keeper survived restart")
	}
	if _, err := os.Stat(proc.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("runtime credentials survived restart: %v", err)
	}
}

func TestRestartReportsBackendThatIgnoresLifetimeEOF(t *testing.T) {
	t.Parallel()
	p, proc, _ := restartFixture(t, "ignore-eof")
	ctx, cancel := context.WithTimeout(t.Context(), 3*stopTimeout)
	defer cancel()
	err := p.Restart(ctx, "shard")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("restart error %v, want the unanswered shutdown", err)
	}
	<-proc.done
	if state := proc.cmd.ProcessState; state.Success() {
		t.Fatalf("unresponsive backend was not terminated: %v", state)
	}
}
