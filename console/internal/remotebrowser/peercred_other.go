//go:build !linux && !darwin

package remotebrowser

import (
	"fmt"
	"net"
	"os/user"
	"runtime"
	"strconv"
)

// VerifyPeerUID fails closed on unsupported non-Linux/Darwin hosts unless overridden in
// unit/dev tests. Linux uses SO_PEERCRED and Darwin uses LOCAL_PEERCRED (§2.1 / §4).
func VerifyPeerUID(_ *net.UnixConn, _ uint32) error {
	return fmt.Errorf("Unix-socket peer verification requires Linux or Darwin (current OS: %s)", runtime.GOOS)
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
