//go:build darwin

package remotebrowser

import (
	"errors"
	"fmt"
	"net"
	"os/user"
	"strconv"

	"golang.org/x/sys/unix"
)

// VerifyPeerUID verifies the Unix domain socket peer's UID using Darwin LOCAL_PEERCRED.
// This is the same fail-closed identity boundary as Linux SO_PEERCRED; it exists so
// development machines exercise the real credential check rather than a bypass.
func VerifyPeerUID(conn *net.UnixConn, expectedUID uint32) error {
	if conn == nil {
		return errors.New("nil unix connection")
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return fmt.Errorf("syscall conn: %w", err)
	}
	var cred *unix.Xucred
	var ctlErr error
	if err := raw.Control(func(fd uintptr) {
		cred, ctlErr = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	}); err != nil {
		return fmt.Errorf("control fd: %w", err)
	}
	if ctlErr != nil {
		return fmt.Errorf("LOCAL_PEERCRED: %w", ctlErr)
	}
	if cred == nil || cred.Uid != expectedUID {
		got := uint32(0)
		if cred != nil {
			got = cred.Uid
		}
		return fmt.Errorf("peer UID mismatch: got %d want %d", got, expectedUID)
	}
	return nil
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
