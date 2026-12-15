//go:build !linux

package browserworker

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"strconv"
	"syscall"
)

// ApplyProcessGroup places the child process in its own process group on Unix dev hosts.
func ApplyProcessGroup(cmd *exec.Cmd) {
	if runtime.GOOS == "windows" {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// KillProcessGroup terminates the session's dedicated process group on Unix dev hosts.
func KillProcessGroup(pid int) error {
	if pid <= 0 || runtime.GOOS == "windows" {
		return nil
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	return nil
}

// VerifyConsolePeerUID fails closed on non-Linux hosts; Linux implementation uses SO_PEERCRED (§2.1 / §4).
func VerifyConsolePeerUID(_ *net.UnixConn, _ uint32) error {
	return fmt.Errorf("SO_PEERCRED peer verification requires Linux (current OS: %s)", runtime.GOOS)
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

// HostDiagnostics captures basic non-Linux dev-host diagnostics.
type HostDiagnostics struct {
	UID                     int    `json:"uid"`
	IsRoot                  bool   `json:"isRoot"`
	ShmTotalBytes           uint64 `json:"shmTotalBytes"`
	ShmAvailBytes           uint64 `json:"shmAvailBytes"`
	UnprivilegedUsernsClone string `json:"unprivilegedUsernsClone,omitempty"`
}

// InspectHostDiagnostics gathers basic UID info on non-Linux dev hosts.
func InspectHostDiagnostics() HostDiagnostics {
	uid := os.Geteuid()
	return HostDiagnostics{
		UID:    uid,
		IsRoot: uid == 0,
	}
}

// ProcessGroupAlive reports whether the session process group still exists on Unix dev hosts.
func ProcessGroupAlive(pgid int) bool {
	if pgid <= 0 || runtime.GOOS == "windows" {
		return false
	}
	return syscall.Kill(-pgid, 0) == nil
}
