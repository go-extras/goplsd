//go:build !linux && !darwin && !windows

package localipc

import (
	"net"

	"github.com/go-extras/goplsd/internal/contract"
)

// TempDirSuffixMax matches the longest supported platform; TempDir itself is
// unsupported here.
const TempDirSuffixMax = 16

type LockFile struct{}

func TempDir(string, string) (string, error) { return "", unsupported() }

func unsupported() error {
	return contract.NewError(contract.CodeUnsupportedBackend, contract.Identity{}, nil)
}
func Prepare(string) error                     { return unsupported() }
func Lock(string, string) (*LockFile, error)   { return nil, unsupported() }
func (*LockFile) Close() error                 { return nil }
func Listen(string, string) (*Listener, error) { return nil, unsupported() }
func checkSocket(string) error                 { return unsupported() }
func checkPeer(net.Conn) error                 { return unsupported() }
func SecureFile(string) error                  { return unsupported() }
func SecureSocket(string) error                { return unsupported() }
