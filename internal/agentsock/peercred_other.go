//go:build !linux

package agentsock

import (
	"errors"
	"net"
)

var errUnsupported = errors.New("the agent socket needs Linux peer credentials")

func peerCredSupported() error { return errUnsupported }

// PeerOf is unavailable off Linux.
func PeerOf(net.Conn) (Peer, error) { return Peer{}, errUnsupported }
