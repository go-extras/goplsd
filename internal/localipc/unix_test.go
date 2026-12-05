//go:build linux || darwin

package localipc

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func privateDirectory(t *testing.T) string {
	t.Helper()
	// testing.TempDir includes the test name, which can exceed the pathname
	// socket limit under macOS's already long canonical temporary directory.
	temporary, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parent, err := os.MkdirTemp(temporary, "gi-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(parent); err != nil {
			t.Error(err)
		}
	})
	dir := filepath.Join(parent, "private")
	if err := Prepare(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestPrepareAndCredentialProtection(t *testing.T) {
	t.Parallel()
	dir := privateDirectory(t)
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatal("runtime mode", info.Mode())
	}
	credential := filepath.Join(dir, "credential")
	// #nosec G306 -- Intentionally permissive owned fixture verifies tightening.
	if err := os.WriteFile(credential, []byte("test"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SecureFile(credential); err != nil {
		t.Fatal(err)
	}
	info, err = os.Stat(credential)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatal("credential mode", info.Mode())
	}
	// #nosec G302 -- Intentionally unsafe owned runtime verifies refusal.
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Prepare(dir); err == nil {
		t.Fatal("permissive runtime accepted")
	}
	// #nosec G302 -- Restores owner-only directory traversal, not a regular file.
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(filepath.Dir(dir), "alias")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if err := Prepare(link); err == nil {
		t.Fatal("runtime symlink accepted")
	}
	if err := os.Symlink(credential, filepath.Join(dir, "linked.lock")); err != nil {
		t.Fatal(err)
	}
	if lock, err := Lock(dir, "linked.lock"); err == nil {
		if closeErr := lock.Close(); closeErr != nil {
			t.Error(closeErr)
		}
		t.Fatal("lock symlink accepted")
	}
}

func TestSingletonLockAndReacquisition(t *testing.T) {
	t.Parallel()
	dir := privateDirectory(t)
	owner, err := Lock(dir, "service.lock")
	if err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	for range 16 {
		group.Go(func() {
			contender, err := Lock(dir, "service.lock")
			if err == nil {
				if closeErr := contender.Close(); closeErr != nil {
					t.Error(closeErr)
				}
				t.Error("second owner acquired live lock")
			}
		})
	}
	group.Wait()
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := Lock(dir, "service.lock")
	if err != nil {
		t.Fatal(err)
	}
	if err := next.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestLockCloseReleasesWhileDuplicateRemainsOpen(t *testing.T) {
	t.Parallel()
	dir := privateDirectory(t)
	const name = "installation.lock"
	owner, err := Lock(dir, name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := owner.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			t.Error(err)
		}
	}()
	// Like a forked child before exec, a duplicate keeps the same open
	// file description alive even when it is marked close-on-exec.
	duplicate, err := unix.FcntlInt(owner.file.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Close(duplicate); err != nil {
			t.Error(err)
		}
	})
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := Lock(dir, name)
	if err != nil {
		t.Fatalf("lock remained held after its owner closed: %v", err)
	}
	if err := next.Close(); err != nil {
		t.Fatal(err)
	}
}

func requireUnixSocket(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		return
	}
	if (errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EAFNOSUPPORT)) && os.Getenv("GOPLSD_REQUIRE_PRIVATE_IPC") != "1" {
		t.Skip("executor forbids native AF_UNIX; native CI gate must execute this test")
	}
	t.Fatal(err)
}

func TestSocketOwnerAndIdentitySafeCleanup(t *testing.T) {
	dir := privateDirectory(t)
	owner, err := Lock(dir, "service.lock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := owner.Close(); err != nil {
			t.Error(err)
		}
	})
	listener, err := Listen(dir, "service.sock")
	requireUnixSocket(t, err)
	t.Cleanup(func() {
		if err := listener.Close(); err != nil {
			t.Error(err)
		}
	})
	unixListener, ok := listener.Listener.(*net.UnixListener)
	if !ok {
		t.Fatal("unexpected listener transport")
	}
	if err := unixListener.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	accepted := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			err = conn.Close()
		}
		accepted <- err
	}()
	conn, err := Dial(ctx, filepath.Join(dir, "service.sock"))
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-accepted:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("peer admission did not complete", ctx.Err())
	}
	if second, err := Listen(dir, "service.sock"); err == nil {
		if closeErr := second.Close(); closeErr != nil {
			t.Error(closeErr)
		}
		t.Fatal("active endpoint replaced")
	}
	path := filepath.Join(dir, "service.sock")
	if err := os.Rename(path, path+".owned"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if err := listener.Close(); err != nil {
		t.Fatalf("repeated listener close: %v", err)
	}
	// #nosec G304 -- Reads only this test's owned replacement marker.
	if data, err := os.ReadFile(path); err != nil || string(data) != "replacement" {
		t.Fatalf("cleanup removed a replacement: %q %v", data, err)
	}
}

func TestVerifiedStaleSocketRecovery(t *testing.T) {
	dir := privateDirectory(t)
	path := filepath.Join(dir, "stale.sock")
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: path})
	requireUnixSocket(t, err)
	stale.SetUnlinkOnClose(false)
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := stale.Close(); err != nil {
		t.Fatal(err)
	}
	listener, err := Listen(dir, "stale.sock")
	if err != nil {
		t.Fatal(err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
}

type ancestorMetadata struct {
	os.FileInfo
	mode os.FileMode
	stat syscall.Stat_t
}

func (m ancestorMetadata) Mode() os.FileMode { return m.mode }
func (m ancestorMetadata) Sys() any          { return &m.stat }

func TestRuntimeAncestorTrustRequiresOwnerAndSafePermissions(t *testing.T) {
	info, err := os.Stat(privateDirectory(t))
	if err != nil {
		t.Fatal(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("missing Unix ownership metadata")
	}
	current := stat.Uid
	foreign := uint32(65534)
	if current == foreign {
		foreign--
	}
	for _, test := range []struct {
		name string
		uid  uint32
		mode os.FileMode
		want bool
	}{
		{"system temporary directory", 0, os.ModeDir | os.ModeSticky | 0o777, true},
		{"own private directory", current, os.ModeDir | 0o700, true},
		{"own sticky directory", current, os.ModeDir | os.ModeSticky | 0o777, true},
		{"foreign sticky directory", foreign, os.ModeDir | os.ModeSticky | 0o777, false},
		{"foreign readonly directory", foreign, os.ModeDir | 0o755, false},
		{"writable without sticky bit", 0, os.ModeDir | 0o777, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			metadata := ancestorMetadata{FileInfo: info, mode: test.mode, stat: syscall.Stat_t{Uid: test.uid}}
			if got := trustedAncestor(metadata); got != test.want {
				t.Fatalf("ancestor trust=%v, want %v", got, test.want)
			}
		})
	}
}
