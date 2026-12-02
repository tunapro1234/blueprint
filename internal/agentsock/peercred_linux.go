package agentsock

import (
	"errors"
	"net"
	"syscall"
)

func peerCredSupported() error { return nil }

// PeerOf reads the connecting process's pid and uid with SO_PEERCRED. The
// kernel records them at connect time; the caller cannot set them.
func PeerOf(conn net.Conn) (Peer, error) {
	unix, ok := conn.(*net.UnixConn)
	if !ok {
		return Peer{}, errors.New("not a unix socket")
	}
	raw, err := unix.SyscallConn()
	if err != nil {
		return Peer{}, err
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return Peer{}, err
	}
	if credErr != nil {
		return Peer{}, credErr
	}
	if cred == nil || cred.Pid <= 0 {
		return Peer{}, errors.New("no peer process")
	}
	return Peer{PID: int(cred.Pid), UID: int(cred.Uid)}, nil
}
