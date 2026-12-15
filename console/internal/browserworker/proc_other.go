//go:build !linux

package browserworker

import (
	"os"
	"os/exec"
	"runtime"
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
