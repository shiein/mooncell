//go:build !linux

package remotebrowser

import (
	"fmt"
	"net"
	"os/user"
	"runtime"
	"strconv"
)

// VerifyPeerUID fails closed on non-Linux hosts unless overridden in unit/dev tests.
// Production SO_PEERCRED enforcement is implemented in peercred_linux.go (§2.1 / §4).
func VerifyPeerUID(_ *net.UnixConn, _ uint32) error {
	return fmt.Errorf("SO_PEERCRED peer verification requires Linux (current OS: %s)", runtime.GOOS)
}

// LookupUID resolves a local OS username to its numeric UID.
func LookupUID(username string) (uint32, error) {
	u, err := user.Lookup(username)
	if err != nil {
		return 0, fmt.Errorf("lookup user %q: %w", username, err)
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("parse uid for %q: %w", username, err)
	}
	return uint32(uid), nil
}
