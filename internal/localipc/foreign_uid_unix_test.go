//go:build linux || darwin

package localipc

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/go-extras/goplsd/internal/contract"
)

const foreignFixtureUID = 65534

// The ordinary suite explicitly skips this privileged fixture. The dedicated
// native CI step sets the opt-in and runs the precompiled test binary as root;
// missing root, setuid, AF_UNIX support, or helper completion then fails.
func TestUnixForeignUIDBoundary(t *testing.T) {
	if role := os.Getenv("GOPLSD_FOREIGN_UID_HELPER"); role != "" {
		runForeignUIDHelper(t, role)
		return
	}
	if os.Getenv("GOPLSD_TEST_FOREIGN_UID") != "1" {
		t.Skip("privileged foreign-UID fixture; dedicated Unix CI runs with GOPLSD_TEST_FOREIGN_UID=1")
	}
	if os.Geteuid() != 0 {
		t.Fatal("foreign-UID gate requires root to launch a real different-UID helper")
	}
	// A short, canonical system temporary path avoids macOS socket limits and
	// runner-owned private ancestors that root's production Prepare must reject.
	base, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(base, "gu-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	if err := Prepare(dir); err != nil {
		t.Fatal(err)
	}
	executable := copyForeignUIDExecutable(t, dir)
	// #nosec G302 -- Only this owned fixture permits foreign-UID traversal.
	if err := os.Chmod(dir, 0o711); err != nil {
		t.Fatal(err)
	}
	t.Run("accept_rejects_foreign_and_preserves_owner", func(t *testing.T) {
		testForeignUIDAccept(t, dir, executable)
	})
	t.Run("dial_rejects_foreign_despite_owned_path", func(t *testing.T) {
		testForeignUIDDial(t, dir, executable)
	})
}

func copyForeignUIDExecutable(t *testing.T, dir string) string {
	t.Helper()
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G304 -- Copies this running test binary, never an external program.
	source, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(dir, "helper")
	// #nosec G304 -- Exclusive creation inside this test's owned directory.
	destination, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(errors.Join(err, source.Close()))
	}
	_, copyErr := io.Copy(destination, source)
	if err := errors.Join(copyErr, destination.Close(), source.Close()); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- The foreign helper needs execute access to its immutable test binary.
	if err := os.Chmod(path, 0o555); err != nil {
		t.Fatal(err)
	}
	return path
}

type foreignUIDProcess struct {
	done chan struct{}
	err  error
}

func startForeignUIDProcess(t *testing.T, ctx context.Context, executable, role, path string) *foreignUIDProcess {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	childContext, cancel := context.WithTimeout(ctx, 10*time.Second)
	// #nosec G204 -- Runs only the copied test binary with a fixed helper selector.
	command := exec.CommandContext(childContext, executable, "-test.run=^TestUnixForeignUIDBoundary$", "-test.count=1", "-test.timeout=12s")
	command.Dir = filepath.Dir(executable)
	command.Env = []string{"GOPLSD_FOREIGN_UID_HELPER=" + role, "GOPLSD_FOREIGN_UID_SOCKET=" + path}
	command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: foreignFixtureUID, Gid: foreignFixtureUID, Groups: []uint32{}}}
	command.ExtraFiles = []*os.File{writer}
	command.Stdout, command.Stderr = os.Stderr, os.Stderr
	command.WaitDelay = time.Second
	if err := command.Start(); err != nil {
		cancel()
		t.Fatal(errors.Join(err, reader.Close(), writer.Close()))
	}
	process := &foreignUIDProcess{done: make(chan struct{})}
	go func() {
		process.err = command.Wait()
		close(process.done)
	}()
	t.Cleanup(func() {
		cancel()
		if err := reader.Close(); err != nil {
			t.Error(err)
		}
		select {
		case <-process.done:
		case <-time.After(3 * time.Second):
			t.Error("foreign-UID helper was not reaped after cancellation")
		}
	})
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := reader.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var ready [1]byte
	if _, err := io.ReadFull(reader, ready[:]); err != nil || ready[0] != 'R' {
		t.Fatalf("foreign-UID helper did not establish its socket: marker=%q error=%v", ready, err)
	}
	return process
}

func (p *foreignUIDProcess) wait(t *testing.T, ctx context.Context) {
	t.Helper()
	select {
	case <-p.done:
		if p.err != nil {
			t.Fatal("foreign-UID helper failed", p.err)
		}
	case <-ctx.Done():
		t.Fatal("foreign-UID helper did not complete", ctx.Err())
	}
}

func testForeignUIDAccept(t *testing.T, parent, executable string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	dir := filepath.Join(parent, "a")
	listener, err := Listen(dir, "s")
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan struct{})
	var acceptErr error
	t.Cleanup(func() {
		if err := listener.Close(); err != nil {
			t.Error(err)
		}
		select {
		case <-accepted:
		case <-time.After(3 * time.Second):
			t.Error("owner listener did not stop")
		}
	})
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			err = conn.SetDeadline(time.Now().Add(10 * time.Second))
			if err == nil {
				_, err = conn.Write([]byte{'O'})
			}
			err = errors.Join(err, conn.Close())
		}
		acceptErr = err
		close(accepted)
	}()
	path := filepath.Join(dir, "s")
	// #nosec G302 -- Deliberately bypass pathname access controls in the owned fixture.
	if err := os.Chmod(dir, 0o711); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- The test must reach production peer admission, not fail at filesystem access.
	if err := os.Chmod(path, 0o666); err != nil {
		t.Fatal(err)
	}
	foreign := startForeignUIDProcess(t, ctx, executable, "dial", path)
	foreign.wait(t, ctx)
	// Restore the endpoint permissions so the same-owner control also exercises
	// the production Dial path, using the listener that rejected the foreign UID.
	// #nosec G302 -- Restores the production directory mode on an owned fixture.
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	conn, err := Dial(ctx, path)
	if err != nil {
		t.Fatal("same-owner control could not connect", err)
	}
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(errors.Join(err, conn.Close()))
	}
	var admitted [1]byte
	_, readErr := io.ReadFull(conn, admitted[:])
	if err := errors.Join(readErr, conn.Close()); err != nil || admitted[0] != 'O' {
		t.Fatalf("same-owner control was not admitted: marker=%q error=%v", admitted, err)
	}
	select {
	case <-accepted:
		if acceptErr != nil {
			t.Fatal(acceptErr)
		}
	case <-ctx.Done():
		t.Fatal("same-owner admission did not complete", ctx.Err())
	}
}

func testForeignUIDDial(t *testing.T, parent, executable string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	dir := filepath.Join(parent, "d")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(dir, foreignFixtureUID, foreignFixtureUID); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "s")
	foreign := startForeignUIDProcess(t, ctx, executable, "listen", path)
	// Changing the pathname owner does not change the credentials of the live
	// listener. All production path checks must pass before Dial rejects its UID.
	for _, path := range []string{dir, path} {
		if err := os.Chown(path, os.Geteuid(), os.Getegid()); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Prepare(dir); err != nil {
		t.Fatal("owner runtime validation", err)
	}
	if err := checkSocket(path); err != nil {
		t.Fatal("owner socket validation", err)
	}
	conn, err := Dial(ctx, path)
	if conn != nil {
		if closeErr := conn.Close(); closeErr != nil {
			t.Error(closeErr)
		}
		t.Fatal("Dial admitted a foreign-UID listener behind an owned path")
	}
	var denied *contract.Error
	if !errors.As(err, &denied) || denied.Data().Code != contract.CodePermissionDenied || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("Dial did not reject the actual peer UID: %v", err)
	}
	foreign.wait(t, ctx)
}

func runForeignUIDHelper(t *testing.T, role string) {
	t.Helper()
	if os.Getuid() != foreignFixtureUID || os.Geteuid() != foreignFixtureUID || os.Getegid() != foreignFixtureUID {
		t.Fatal("helper did not enter the required foreign OS identity")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	path := os.Getenv("GOPLSD_FOREIGN_UID_SOCKET")
	var conn net.Conn
	switch role {
	case "dial":
		var err error
		conn, err = (&net.Dialer{}).DialContext(ctx, "unix", path)
		if err != nil {
			t.Fatal("foreign peer could not reach the deliberately accessible socket", err)
		}
		foreignUIDReady(t)
	case "listen":
		listener, err := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: path})
		if err != nil {
			t.Fatal(err)
		}
		listener.SetUnlinkOnClose(false)
		t.Cleanup(func() {
			if err := listener.Close(); err != nil {
				t.Error(err)
			}
		})
		if err := listener.SetDeadline(time.Now().Add(8 * time.Second)); err != nil {
			t.Fatal(err)
		}
		foreignUIDReady(t)
		conn, err = listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("unknown foreign-UID helper role")
	}
	t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := conn.SetDeadline(time.Now().Add(8 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var applicationByte [1]byte
	n, err := conn.Read(applicationByte[:])
	if n != 0 || (!errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET)) {
		t.Fatalf("foreign peer was not disconnected before application traffic: bytes=%d error=%v", n, err)
	}
}

func foreignUIDReady(t *testing.T) {
	t.Helper()
	ready := os.NewFile(3, "foreign-uid-ready")
	if ready == nil {
		t.Fatal("missing owned readiness pipe")
	}
	_, writeErr := ready.Write([]byte{'R'})
	if err := errors.Join(writeErr, ready.Close()); err != nil {
		t.Fatal(err)
	}
}
