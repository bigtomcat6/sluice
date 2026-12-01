//go:build unix && !darwin && !linux

package supervisor

import (
	"errors"
	"net"
)

// peerUID is intentionally unsupported on other Unix platforms. Linux-only
// socket APIs are not presented as portable Unix support.
func peerUID(*net.UnixConn) (uint32, error) {
	return 0, errors.New("peer_uid_unsupported")
}
