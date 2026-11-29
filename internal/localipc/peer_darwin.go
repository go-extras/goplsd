package localipc

import (
	"net"
	"os"

	"golang.org/x/sys/unix"
)

func checkPeer(conn net.Conn) error {
	u, ok := conn.(*net.UnixConn)
	if !ok {
		return pathError(nil)
	}
	raw, err := u.SyscallConn()
	if err != nil {
		return pathError(err)
	}
	var peerErr error
	err = raw.Control(func(fd uintptr) {
		credential, err := unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
		if err != nil {
			peerErr = err
			return
		}
		if int64(credential.Uid) != int64(os.Geteuid()) {
			peerErr = os.ErrPermission
		}
	})
	if err != nil {
		return pathError(err)
	}
	if peerErr != nil {
		return pathError(peerErr)
	}
	return nil
}
