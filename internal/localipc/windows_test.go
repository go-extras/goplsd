//go:build windows

package localipc

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/go-extras/goplsd/internal/contract"
	"github.com/go-extras/goplsd/internal/ownerfs"
)

func windowsRuntime(t *testing.T) string {
	t.Helper()
	c := qt.New(t)
	// AF_UNIX has a 108-byte pathname budget on Windows, as on Linux.
	parent, err := os.MkdirTemp(os.TempDir(), "gpi-")
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(os.RemoveAll(parent), qt.IsNil) })
	directory := filepath.Join(parent, "r")
	c.Assert(Prepare(directory), qt.IsNil)
	return directory
}

func TestWindowsIPCPrivateRoundTripAndPersistentLock(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	directory := windowsRuntime(t)
	lock, err := Lock(directory, "service.lock")
	c.Assert(err, qt.IsNil)
	_, err = Lock(directory, "service.lock")
	var failure *contract.Error
	c.Assert(err, qt.ErrorAs, &failure)
	c.Assert(failure.Data().Code, qt.Equals, contract.CodeNotReady)
	c.Assert(lock.Close(), qt.IsNil)
	lock, err = Lock(directory, "service.lock")
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(lock.Close(), qt.IsNil) })
	listener, err := Listen(directory, "c.sock")
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(listener.Close(), qt.IsNil) })
	unixListener, ok := listener.Listener.(*net.UnixListener)
	c.Assert(ok, qt.IsTrue)
	c.Assert(unixListener.SetDeadline(time.Now().Add(5*time.Second)), qt.IsNil)
	path := filepath.Join(directory, "c.sock")
	c.Assert(ownerfs.Check(path, ownerfs.Socket), qt.IsNil)
	client, err := Dial(t.Context(), path)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(client.Close(), qt.IsNil) })
	c.Assert(client.SetDeadline(time.Now().Add(5*time.Second)), qt.IsNil)
	server, err := listener.Accept()
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { c.Check(server.Close(), qt.IsNil) })
	c.Assert(server.SetDeadline(time.Now().Add(5*time.Second)), qt.IsNil)
	_, err = client.Write([]byte("ping"))
	c.Assert(err, qt.IsNil)
	data := make([]byte, 4)
	_, err = io.ReadFull(server, data)
	c.Assert(err, qt.IsNil)
	c.Assert(string(data), qt.Equals, "ping")
}

func TestWindowsIPCStaleRecoveryAndReplacementPreservation(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	directory := windowsRuntime(t)
	path := filepath.Join(directory, "c.sock")
	listener, err := Listen(directory, "c.sock")
	c.Assert(err, qt.IsNil)
	// Simulate process death without cleanup: close the OS listener only.
	c.Assert(listener.Listener.Close(), qt.IsNil)
	recovered, err := Listen(directory, "c.sock")
	c.Assert(err, qt.IsNil)
	c.Assert(recovered.Listener.Close(), qt.IsNil)
	c.Assert(os.Remove(path), qt.IsNil)
	file, err := ownerfs.Open(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	c.Assert(err, qt.IsNil)
	_, err = file.Write([]byte("replacement"))
	c.Assert(err, qt.IsNil)
	c.Assert(file.Close(), qt.IsNil)
	// Closing an already-closed network listener may report net.ErrClosed;
	// identity-aware cleanup must still leave its replacement untouched.
	err = recovered.Close()
	c.Assert(err == nil || errors.Is(err, net.ErrClosed), qt.IsTrue)
	// #nosec G304 -- Inspect only the owned replacement fixture to prove cleanup did not remove or change it.
	data, err := os.ReadFile(path)
	c.Assert(err, qt.IsNil)
	c.Assert(string(data), qt.Equals, "replacement")
	_, err = Listen(directory, "c.sock")
	c.Assert(err, qt.ErrorAs, new(*contract.Error))
}

func TestWindowsIPCRefusesUnverifiedDirectoryAndNonlocalPath(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	c.Assert(Prepare(t.TempDir()), qt.IsNotNil)
	c.Assert(Prepare(`\\server\share\goplsd`), qt.IsNotNil)
	c.Assert(Prepare(`C:\`), qt.IsNotNil)
	directory := windowsRuntime(t)
	epoch, err := TempDir(directory, "epoch-")
	c.Assert(err, qt.IsNil)
	c.Assert(ownerfs.Check(epoch, ownerfs.Directory), qt.IsNil)
	c.Assert(Prepare(epoch), qt.IsNil)
}
