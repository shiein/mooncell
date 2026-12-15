//go:build darwin

package browserworker

import (
	"errors"
	"fmt"
	"net"
	"os/user"
	"strconv"

	"golang.org/x/sys/unix"
)

// VerifyConsolePeerUID enforces Darwin LOCAL_PEERCRED on accepted Console Unix-socket
// connections. It is intentionally a real platform credential check, not a development bypass.
func VerifyConsolePeerUID(conn *net.UnixConn, expectedUID uint32) error {
	if conn == nil {
		return errors.New("nil unix conn")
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
		return fmt.Errorf("console peer UID mismatch: got %d want %d", got, expectedUID)
	}
	return nil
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
