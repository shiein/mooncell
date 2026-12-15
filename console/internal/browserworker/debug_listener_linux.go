//go:build linux

package browserworker

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// VerifyNoExternalDebugListener inspects /proc for TCP/TCP6 sockets in LISTEN
// state owned by any process in the launched browser process group (§3.2/§3.3).
// The private pipe must be the only control channel; a listening socket is a hard failure.
func VerifyNoExternalDebugListener(pgid int) error {
	inodes := make(map[string]struct{})
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return fmt.Errorf("读取 /proc 失败: %w", err)
	}
	inspectedMain := false
	mainPIDStr := strconv.Itoa(pgid)
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(ent.Name()); err != nil {
			continue
		}
		procPgrp, ok := readLinuxProcessGroup(ent.Name())
		if !ok || procPgrp != pgid {
			continue
		}
		if err := verifyLinuxProcCmdlineNoSandboxBypass(ent.Name()); err != nil {
			return err
		}
		fdDir := filepath.Join("/proc", ent.Name(), "fd")
		fds, err := os.ReadDir(fdDir)
		if err != nil {
			continue
		}
		if ent.Name() == mainPIDStr {
			inspectedMain = true
		}
		for _, fd := range fds {
			link, err := os.Readlink(filepath.Join(fdDir, fd.Name()))
			if err != nil {
				continue
			}
			if strings.HasPrefix(link, "socket:[") && strings.HasSuffix(link, "]") {
				inodes[strings.TrimSuffix(strings.TrimPrefix(link, "socket:["), "]")] = struct{}{}
			}
		}
	}
	if !inspectedMain {
		return fmt.Errorf("无法读取浏览器主进程 /proc/%d/fd，未能确认无外部调试监听", pgid)
	}
	if len(inodes) == 0 {
		return nil
	}
	for _, table := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		matches, err := listeningSocketMatches(table, inodes)
		if err != nil {
			return err
		}
		if len(matches) > 0 {
			return fmt.Errorf("浏览器进程组存在外部 TCP 监听: %s", strings.Join(matches, ","))
		}
	}
	return nil
}

func verifyLinuxProcCmdlineNoSandboxBypass(pid string) error {
	raw, err := os.ReadFile(filepath.Join("/proc", pid, "cmdline"))
	if err != nil || len(raw) == 0 {
		return nil
	}
	for _, arg := range strings.Split(string(raw), "\x00") {
		lower := strings.ToLower(strings.TrimSpace(arg))
		if lower == "--no-sandbox" || lower == "--disable-setuid-sandbox" ||
			strings.HasPrefix(lower, "--remote-debugging-port") {
			return fmt.Errorf("检测到浏览器进程 %s 携带禁止参数 %s（请检查包装脚本）", pid, arg)
		}
	}
	return nil
}

func readLinuxProcessGroup(pid string) (int, bool) {
	raw, err := os.ReadFile(filepath.Join("/proc", pid, "stat"))
	if err != nil {
		return 0, false
	}
	text := string(raw)
	endComm := strings.LastIndexByte(text, ')')
	if endComm < 0 || endComm+1 >= len(text) {
		return 0, false
	}
	fields := strings.Fields(text[endComm+1:])
	if len(fields) < 3 {
		return 0, false
	}
	pgrp, err := strconv.Atoi(fields[2])
	return pgrp, err == nil
}

func listeningSocketMatches(path string, inodes map[string]struct{}) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("读取 %s 失败: %w", path, err)
	}
	var matches []string
	lines := strings.Split(string(raw), "\n")
	for _, line := range lines[1:] {
		fields := strings.Fields(line)
		if len(fields) < 10 || fields[3] != "0A" { // 0A = LISTEN
			continue
		}
		inode := fields[9]
		if _, ok := inodes[inode]; !ok {
			continue
		}
		local := fields[1]
		port := ""
		if idx := strings.LastIndexByte(local, ':'); idx >= 0 {
			if v, err := strconv.ParseUint(local[idx+1:], 16, 32); err == nil {
				port = strconv.FormatUint(v, 10)
			}
		}
		matches = append(matches, filepath.Base(path)+":"+port)
	}
	return matches, nil
}
