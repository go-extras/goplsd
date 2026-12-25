//go:build windows

package localipc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/go-extras/goplsd/internal/ownerfs"
)

// This opt-in gate needs a disposable ordinary local account. The CI wrapper
// creates/removes that account and never exposes its temporary password. An
// enabled gate fails, rather than skips, if credentials or AF_UNIX are missing.
func TestWindowsForeignUserBoundary(t *testing.T) {
	if role := os.Getenv("GOPLSD_FOREIGN_HELPER"); role != "" {
		foreignWindowsHelper(t, role)
		return
	}
	if os.Getenv("GOPLSD_TEST_FOREIGN_USER") != "1" {
		t.Skip("dedicated Windows foreign-user gate not selected")
	}
	username, password := os.Getenv("GOPLSD_FOREIGN_USERNAME"), os.Getenv("GOPLSD_FOREIGN_PASSWORD")
	if username == "" || password == "" {
		t.Fatal("foreign-user gate requires the disposable local account")
	}
	foreign, _, _, err := windows.LookupSID("", username)
	if err != nil {
		t.Fatal("look up disposable account SID", err)
	}
	owner, err := ownerfs.CurrentSID()
	if err != nil {
		t.Fatal(err)
	}
	if foreign.Equals(owner) {
		t.Fatal("foreign account must have a different SID")
	}
	public, err := windows.KnownFolderPath(windows.FOLDERID_Public, 0)
	if err != nil || !filepath.IsAbs(public) {
		t.Fatal("Windows public fixture parent is unavailable", err)
	}
	dir, err := os.MkdirTemp(public, "gof-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	foreignWindowsACL(t, dir, owner, foreign)
	executable := copyForeignWindowsExecutable(t, dir, owner, foreign)
	t.Run("accept_rejects_foreign_and_preserves_owner", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()
		runtimeDir := filepath.Join(dir, "accept")
		listener, err := Listen(runtimeDir, "s")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := listener.Close(); err != nil {
				t.Error(err)
			}
		})
		accepted := make(chan error, 1)
		go func() {
			conn, err := listener.Accept()
			if err == nil {
				_, err = conn.Write([]byte{'O'})
				err = errors.Join(err, conn.Close())
			}
			accepted <- err
		}()
		path := filepath.Join(runtimeDir, "s")
		foreignWindowsACL(t, runtimeDir, owner, foreign)
		foreignWindowsACL(t, path, owner, foreign)
		process := startForeignWindowsProcess(t, executable, "dial", path, dir, username, password)
		process.wait(t, ctx)
		foreignWindowsACL(t, runtimeDir, owner, nil)
		foreignWindowsACL(t, path, owner, nil)
		conn, err := Dial(ctx, path)
		if err != nil {
			t.Fatal("same-owner control failed", err)
		}
		if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(errors.Join(err, conn.Close()))
		}
		var marker [1]byte
		_, readErr := io.ReadFull(conn, marker[:])
		if err := errors.Join(readErr, conn.Close()); err != nil || marker[0] != 'O' {
			t.Fatal("same-owner control was not admitted", err)
		}
		select {
		case err := <-accepted:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("owner Accept did not complete", ctx.Err())
		}
	})
	t.Run("dial_rejects_foreign_server_behind_owned_path", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()
		runtimeDir := filepath.Join(dir, "dial")
		if err := Prepare(runtimeDir); err != nil {
			t.Fatal(err)
		}
		foreignWindowsACL(t, runtimeDir, owner, foreign)
		path := filepath.Join(runtimeDir, "s")
		process := startForeignWindowsProcess(t, executable, "listen", path, dir, username, password)
		waitForeignWindowsFile(t, ctx, process.ready)
		// Restore owner-only pathname authority while the real listener remains
		// in the foreign account's process. Dial must still check the peer token.
		foreignWindowsACL(t, runtimeDir, owner, nil)
		foreignWindowsACL(t, path, owner, nil)
		for range foreignWindowsDials {
			conn, err := Dial(ctx, path)
			if conn != nil {
				if closeErr := conn.Close(); closeErr != nil {
					t.Error(closeErr)
				}
				t.Fatal("foreign listener was admitted")
			}
			if err == nil {
				t.Fatal("foreign listener must be rejected")
			}
		}
		process.wait(t, ctx)
	})
}

func foreignWindowsACL(t *testing.T, path string, owner, foreign *windows.SID) {
	t.Helper()
	aces := "(A;OICI;FA;;;" + owner.String() + ")"
	if foreign != nil {
		aces += "(A;OICI;FA;;;" + foreign.String() + ")"
	}
	descriptor, err := windows.SecurityDescriptorFromString("O:" + owner.String() + "D:P" + aces)
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	// Open the AF_UNIX reparse object itself; do not resolve it as a link.
	handle, err := windows.CreateFile(name, windows.READ_CONTROL|windows.WRITE_DAC|windows.WRITE_OWNER, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	setErr := windows.SetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, owner, nil, dacl, nil)
	if err := errors.Join(setErr, windows.CloseHandle(handle)); err != nil {
		t.Fatal(err)
	}
}

func copyForeignWindowsExecutable(t *testing.T, dir string, owner, foreign *windows.SID) string {
	t.Helper()
	source, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G304 G703 -- Copies only this already-running test executable into
	// an exclusively created disposable fixture, never an arbitrary program.
	input, err := os.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(dir, "helper.exe")
	// #nosec G304 G703 -- Exclusive creation in the fixture's freshly owned directory.
	output, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(errors.Join(err, input.Close()))
	}
	_, copyErr := io.Copy(output, input)
	if err := errors.Join(copyErr, output.Close(), input.Close()); err != nil {
		t.Fatal(err)
	}
	foreignWindowsACL(t, destination, owner, foreign)
	return destination
}

type foreignWindowsProcess struct {
	process       windows.Handle
	ready, result string
}

func startForeignWindowsProcess(t *testing.T, executable, role, path, dir, username, password string) *foreignWindowsProcess {
	t.Helper()
	result := filepath.Join(dir, role+".result")
	ready := filepath.Join(dir, role+".ready")
	values := []string{"GOPLSD_FOREIGN_HELPER=" + role, "GOPLSD_FOREIGN_SOCKET=" + path, "GOPLSD_FOREIGN_RESULT=" + result, "GOPLSD_FOREIGN_READY=" + ready, "SYSTEMROOT=" + os.Getenv("SYSTEMROOT"), "WINDIR=" + os.Getenv("WINDIR"), "TEMP=" + dir, "TMP=" + dir}
	// Win32 environment blocks require case-insensitive Unicode key order.
	// All fixed keys here are uppercase ASCII, so ordinary lexical order agrees.
	slices.Sort(values)
	environment := utf16.Encode([]rune(strings.Join(values, "\x00") + "\x00\x00"))
	user16, err := windows.UTF16FromString(username)
	if err != nil {
		t.Fatal(err)
	}
	password16, err := windows.UTF16FromString(password)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(password16)
	domain16 := []uint16{'.', 0}
	executable16, err := windows.UTF16FromString(executable)
	if err != nil {
		t.Fatal(err)
	}
	command16, err := windows.UTF16FromString(syscall.EscapeArg(executable) + " -test.run=^TestWindowsForeignUserBoundary$ -test.count=1 -test.timeout=20s")
	if err != nil {
		t.Fatal(err)
	}
	directory16, err := windows.UTF16FromString(dir)
	if err != nil {
		t.Fatal(err)
	}
	startup := windows.StartupInfo{Cb: uint32(unsafe.Sizeof(windows.StartupInfo{}))}
	var info windows.ProcessInformation
	create := windows.NewLazySystemDLL("advapi32.dll").NewProc("CreateProcessWithLogonW")
	// #nosec G103 -- The synchronous documented Win32 call receives pointers to
	// live UTF-16 buffers and exact native structs; none is retained by Go code.
	ok, _, callErr := create.Call(uintptr(unsafe.Pointer(&user16[0])), uintptr(unsafe.Pointer(&domain16[0])), uintptr(unsafe.Pointer(&password16[0])), 0, uintptr(unsafe.Pointer(&executable16[0])), uintptr(unsafe.Pointer(&command16[0])), windows.CREATE_UNICODE_ENVIRONMENT|windows.CREATE_NO_WINDOW, uintptr(unsafe.Pointer(&environment[0])), uintptr(unsafe.Pointer(&directory16[0])), uintptr(unsafe.Pointer(&startup)), uintptr(unsafe.Pointer(&info)))
	if ok == 0 {
		t.Fatal("start disposable foreign-user helper", callErr)
	}
	if err := windows.CloseHandle(info.Thread); err != nil {
		t.Fatal(err)
	}
	process := &foreignWindowsProcess{process: info.Process, ready: ready, result: result}
	t.Cleanup(func() {
		state, err := windows.WaitForSingleObject(process.process, 0)
		if err != nil {
			t.Error(err)
		}
		if state == uint32(windows.WAIT_TIMEOUT) {
			// This handle was returned for this exact owned child; no saved PID
			// is looked up or trusted for fixture cancellation.
			if err := windows.TerminateProcess(process.process, 1); err != nil {
				t.Error(err)
			}
			if _, err := windows.WaitForSingleObject(process.process, 5000); err != nil {
				t.Error(err)
			}
		}
		if err := windows.CloseHandle(process.process); err != nil {
			t.Error(err)
		}
	})
	return process
}

func (p *foreignWindowsProcess) wait(t *testing.T, ctx context.Context) {
	t.Helper()
	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("foreign helper requires deadline")
	}
	milliseconds := max(1, time.Until(deadline).Milliseconds())
	// #nosec G115 -- Each caller supplies a 25-second context, bounded below the
	// Win32 timeout's uint32 maximum; negative durations are clamped to one.
	result, err := windows.WaitForSingleObject(p.process, uint32(milliseconds))
	if err != nil || result != windows.WAIT_OBJECT_0 {
		t.Fatal("foreign helper did not exit", result, err)
	}
	var code uint32
	if err := windows.GetExitCodeProcess(p.process, &code); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(p.result)
	if err != nil || code != 0 || string(data) != "pass" {
		t.Fatalf("foreign helper outcome: exit=%d evidence=%q error=%v", code, data, err)
	}
}

func waitForeignWindowsFile(t *testing.T, ctx context.Context, path string) {
	t.Helper()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("foreign listener did not become ready", ctx.Err())
		case <-ticker.C:
		}
	}
}

func foreignWindowsHelper(t *testing.T, role string) {
	var outcome error
	socket := os.Getenv("GOPLSD_FOREIGN_SOCKET")
	switch role {
	case "dial":
		// #nosec G704 -- The owned helper receives an AF_UNIX fixture pathname;
		// no IP, hostname, or network request is accepted by this test transport.
		conn, err := net.DialTimeout("unix", socket, 5*time.Second)
		if err != nil {
			outcome = fmt.Errorf("foreign helper could not reach intentionally exposed socket: %w", err)
		} else {
			if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				outcome = err
			} else {
				var data [1]byte
				n, readErr := conn.Read(data[:])
				if n != 0 || readErr == nil {
					outcome = errors.New("foreign client received application data")
				}
				if timeout, ok := readErr.(net.Error); ok && timeout.Timeout() {
					outcome = errors.New("foreign client was not promptly rejected")
				}
			}
			outcome = errors.Join(outcome, conn.Close())
		}
	case "listen":
		listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
		if err != nil {
			outcome = err
		} else {
			listener.SetUnlinkOnClose(false)
			if err := listener.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
				outcome = err
			} else if err := writeForeignWindowsEvidence("GOPLSD_FOREIGN_READY", "ready"); err != nil {
				outcome = err
			} else {
				outcome = foreignWindowsRefusals(listener)
			}
			outcome = errors.Join(outcome, listener.Close())
		}
	default:
		outcome = errors.New("unknown helper role")
	}
	text := "pass"
	if outcome != nil {
		text = outcome.Error()
	}
	if err := writeForeignWindowsEvidence("GOPLSD_FOREIGN_RESULT", text); err != nil {
		t.Fatal(err)
	}
	if outcome != nil {
		t.Fatal(outcome)
	}
}

// foreignWindowsDials is the number of connections to the foreign server.
// Windows rarely loses the close of a connection that ends while the server
// accepts it: 2 of 5,000 connections of a program with only package net.
const foreignWindowsDials = 3

// foreignWindowsRefusals reports whether the owner sent nothing over all the
// connections and closed them. Windows can lose one of the closes.
func foreignWindowsRefusals(listener net.Listener) error {
	closed := 0
	for range foreignWindowsDials {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		var data [1]byte
		n, readErr := 0, conn.SetDeadline(time.Now().Add(2*time.Second))
		if readErr == nil {
			n, readErr = conn.Read(data[:])
		}
		if err := conn.Close(); err != nil {
			return err
		}
		if n != 0 || readErr == nil {
			return errors.New("owner sent application data to foreign server")
		}
		if timeout, ok := readErr.(net.Error); !ok || !timeout.Timeout() {
			closed++
		}
	}
	if closed < foreignWindowsDials-1 {
		return errors.New("owner did not promptly close the foreign server connections")
	}
	return nil
}

func writeForeignWindowsEvidence(key, value string) error {
	// #nosec G703 -- The dedicated helper's parent supplies only paths inside its
	// disposable shared fixture; this is never used by production service code.
	return os.WriteFile(os.Getenv(key), []byte(value), 0o600)
}
