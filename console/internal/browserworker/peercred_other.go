//go:build !linux && !darwin

package browserworker

import (
	"fmt"
	"net"
	"os/user"
	"runtime"
	"strconv"
)

// VerifyConsolePeerUID fails closed on unsupported non-Linux hosts; Linux uses SO_PEERCRED
// and Darwin uses LOCAL_PEERCRED (§2.1 / §4).
func VerifyConsolePeerUID(_ *net.UnixConn, _ uint32) error {
	return fmt.Errorf("Unix-socket peer verification requires Linux or Darwin (current OS: %s)", runtime.GOOS)
}

// LookupUID resolves an OS username to its numeric UID.
func LookupUID(username string) (uint32, error) {
	u, err := user.Lookup(username)
	if err != nil {
		return 0, fmt.Errorf("lookup user %q: %w", username, err)
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("parse uid %q: %w", u.Uid, err)
	}
	return uint32(uid), nil
}
