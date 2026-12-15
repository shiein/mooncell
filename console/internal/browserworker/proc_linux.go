//go:build linux

package browserworker

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// ApplyProcessGroup places the launched Chromium process into its own process group
// so teardown terminates only that session's process tree (§3.3).
func ApplyProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// KillProcessGroup sends SIGKILL to the session's dedicated process group (-pid).
func KillProcessGroup(pid int) error {
	if pid <= 0 {
		return nil
	}
	err := syscall.Kill(-pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

// VerifyConsolePeerUID enforces SO_PEERCRED on accepted Console Unix-socket connections (§2.1).
func VerifyConsolePeerUID(conn *net.UnixConn, expectedUID uint32) error {
	if conn == nil {
		return errors.New("nil unix conn")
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

// HostDiagnostics captures Linux-specific runtime health indicators (§3.2 / §3.3).
type HostDiagnostics struct {
	UID                     int    `json:"uid"`
	IsRoot                  bool   `json:"isRoot"`
	ShmTotalBytes           uint64 `json:"shmTotalBytes"`
	ShmAvailBytes           uint64 `json:"shmAvailBytes"`
	UnprivilegedUsernsClone string `json:"unprivilegedUsernsClone,omitempty"`
}

// InspectHostDiagnostics gathers Linux UID, /dev/shm capacity, and userns sysctl value.
func InspectHostDiagnostics() HostDiagnostics {
	uid := os.Geteuid()
	d := HostDiagnostics{
		UID:    uid,
		IsRoot: uid == 0,
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs("/dev/shm", &st); err == nil && st.Bsize > 0 {
		d.ShmTotalBytes = st.Blocks * uint64(st.Bsize)
		d.ShmAvailBytes = st.Bavail * uint64(st.Bsize)
	}
	if raw, err := os.ReadFile("/proc/sys/kernel/unprivileged_userns_clone"); err == nil {
		d.UnprivilegedUsernsClone = strings.TrimSpace(string(raw))
	}
	return d
}

// ProcessGroupAlive reports whether any process still belongs to the session's process group.
// Linux prefers /proc scanning so a reused PID cannot hide surviving descendants (§3.3).
func ProcessGroupAlive(pgid int) bool {
	if pgid <= 0 {
		return false
	}
	entries, err := os.ReadDir("/proc")
	if err == nil {
		for _, ent := range entries {
			if !ent.IsDir() {
				continue
			}
			if _, convErr := strconv.Atoi(ent.Name()); convErr != nil {
				continue
			}
			raw, readErr := os.ReadFile(filepath.Join("/proc", ent.Name(), "stat"))
			if readErr != nil {
				continue
			}
			text := string(raw)
			endComm := strings.LastIndexByte(text, ')')
			if endComm < 0 || endComm+2 >= len(text) {
				continue
			}
			fields := strings.Fields(text[endComm+1:])
			// After comm: field3=state, field4=ppid, field5=pgrp.
			if len(fields) < 3 {
				continue
			}
			if fields[2] == strconv.Itoa(pgid) {
				return true
			}
		}
		return false
	}
	if err := syscall.Kill(-pgid, 0); err == nil {
		return true
	}
	return false
}
