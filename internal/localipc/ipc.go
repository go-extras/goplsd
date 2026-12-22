// Package localipc owns private local runtime paths, singleton locks and sockets.
// The supported boundary is the current OS user; it does not isolate mutually
// hostile processes already running as that user.
package localipc

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/go-extras/goplsd/internal/contract"
)

func pathError(err error) error {
	return contract.NewError(contract.CodePermissionDenied, contract.Identity{}, err)
}

func endpointPath(dir, name string) (string, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\\`) {
		return "", pathError(nil)
	}
	if err := Prepare(dir); err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

// Listener removes its socket only while it still refers to the inode created
// by this listener. Callers hold the directory's singleton LockFile first.
type Listener struct {
	net.Listener
	path      string
	file      os.FileInfo
	closeOnce sync.Once
	closeErr  error
}

// Accept refuses peers outside the owner boundary without terminating the
// listener. No application bytes are read before this check.
func (l *Listener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if err := checkPeer(conn); err != nil {
			if closeErr := conn.Close(); closeErr != nil {
				return nil, errors.Join(err, closeErr)
			}
			continue
		}
		return conn, nil
	}
}

func (l *Listener) Close() error {
	l.closeOnce.Do(func() {
		l.closeErr = l.Listener.Close()
		current, statErr := os.Lstat(l.path)
		if statErr == nil && os.SameFile(l.file, current) {
			l.closeErr = errors.Join(l.closeErr, os.Remove(l.path))
		}
	})
	return l.closeErr
}

// Dial verifies owner-only path access before connecting and checks peer UID on
// platforms that expose it. The application must still perform its handshake.
// A missing directory stays missing: only its owner creates it.
func Dial(ctx context.Context, path string) (net.Conn, error) {
	if !filepath.IsAbs(path) {
		return nil, pathError(nil)
	}
	if err := verify(filepath.Dir(path)); err != nil {
		return nil, err
	}
	if err := checkSocket(path); err != nil {
		return nil, err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	if err := checkPeer(conn); err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	return conn, nil
}
