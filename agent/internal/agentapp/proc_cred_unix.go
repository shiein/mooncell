//go:build linux || darwin

package agentapp

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"strings"
	"syscall"
)

func setPipCommandCredentials(cmd *exec.Cmd, targetUser string) error {
	targetUser = strings.TrimSpace(targetUser)
	if os.Geteuid() != 0 || targetUser == "" || targetUser == "root" {
		return nil
	}
	u, err := user.Lookup(targetUser)
	if err != nil {
		return fmt.Errorf("查找运行用户 %q 失败(拒绝以 root 执行 pip): %w", targetUser, err)
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return fmt.Errorf("解析用户 %q uid 失败: %w", targetUser, err)
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return fmt.Errorf("解析用户 %q gid 失败: %w", targetUser, err)
	}
	var groups []uint32
	if gids, gerr := u.GroupIds(); gerr == nil {
		for _, gs := range gids {
			if gv, perr := strconv.ParseUint(gs, 10, 32); perr == nil {
				groups = append(groups, uint32(gv))
			}
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{
			Uid:    uint32(uid),
			Gid:    uint32(gid),
			Groups: groups,
		},
	}
	current := os.Environ()
	env := make([]string, 0, len(current)+3)
	for _, kv := range current {
		if strings.HasPrefix(kv, "HOME=") || strings.HasPrefix(kv, "USER=") || strings.HasPrefix(kv, "LOGNAME=") {
			continue
		}
		env = append(env, kv)
	}
	if u.HomeDir != "" {
		env = append(env, "HOME="+u.HomeDir)
	}
	env = append(env, "USER="+u.Username, "LOGNAME="+u.Username)
	cmd.Env = env
	return nil
}
