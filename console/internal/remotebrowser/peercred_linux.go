//go:build linux

package remotebrowser

import (
	"errors"
	"fmt"
	"net"
	"os/user"
	"strconv"
	"syscall"
)

// VerifyPeerUID verifies the Unix domain socket peer's UID using Linux SO_PEERCRED (§2.1).
func VerifyPeerUID(conn *net.UnixConn, expectedUID uint32) error {
	if conn == nil {
		return errors.New("nil unix connection")
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return fmt.Errorf("syscall conn: %w", err)
	}
	var cred *syscall.Ucred
	var ctlErr error
	if err := raw.Control(func(fd uintptr) {
		cred, ctlErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return fmt.Errorf("control fd: %w", err)
	}
	if ctlErr != nil {
		return fmt.Errorf("SO_PEERCRED: %w", ctlErr)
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
