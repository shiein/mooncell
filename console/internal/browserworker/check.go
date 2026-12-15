package browserworker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// CheckItem reports one diagnostic item from `mooncell-browser --check` (§3.2).
type CheckItem struct {
	Name   string `json:"name"`
	Status string `json:"status"` // pass | fail | warn | pending
	Detail string `json:"detail"`
	Hint   string `json:"hint,omitempty"`
}

// CheckReport is the structured output of `mooncell-browser --check` (§3.2).
type CheckReport struct {
	OK             bool            `json:"ok"`
	SiteID         string          `json:"siteId"`
	PolicyDigest   string          `json:"policyDigest"`
	OSArch         string          `json:"osArch"`
	CheckedAt      int64           `json:"checkedAt"`
	BrowserVersion string          `json:"browserVersion,omitempty"`
	Host           HostDiagnostics `json:"host"`
	Items          []CheckItem     `json:"items"`
}

// RunCheck executes the §3.2 self-check suite using the actual service identity.
// Any required item with status "fail" or unimplemented "pending" marks OK=false (fail-closed).
//
// The live probe starts real Chromium twice (normal and forced-exit paths) and verifies
// private-pipe CDP, viewport resize, tab operations, Chinese text input/rendering, no external
// TCP debug listener on Linux, and zero process/directory residue.
func RunCheck(ctx context.Context, loaded *LoadedConfig) CheckReport {
	_ = ctx
	host := InspectHostDiagnostics()
	rep := CheckReport{
		OK:           true,
		SiteID:       loaded.Site.Policy.ID,
		PolicyDigest: loaded.Site.PolicyDigest,
		OSArch:       runtime.GOOS + "/" + runtime.GOARCH,
		CheckedAt:    time.Now().UnixMilli(),
		Host:         host,
	}

	// 1. Non-root account check (§2 / §3.2).
	if host.IsRoot {
		rep.add(CheckItem{
			Name:   "non_root_identity",
			Status: "fail",
			Detail: "当前以 root 身份运行；浏览器服务必须使用独立非 root 账号",
			Hint:   "请使用部署配置中的 worker_user 身份执行 --check",
		})
	} else {
		rep.add(CheckItem{
			Name:   "non_root_identity",
			Status: "pass",
			Detail: fmt.Sprintf("uid=%d（非 root）", host.UID),
		})
	}

	// 2. Browser binary presence & executable bit.
	info, err := os.Stat(loaded.Worker.BrowserBin)
	if err != nil {
		rep.add(CheckItem{
			Name:   "browser_binary",
			Status: "fail",
			Detail: fmt.Sprintf("浏览器可执行文件不可访问: %v", err),
			Hint:   "检查 browser_bin 路径及服务账号读取/执行权限",
		})
	} else if info.IsDir() || info.Mode()&0o111 == 0 {
		rep.add(CheckItem{
			Name:   "browser_binary",
			Status: "fail",
			Detail: "browser_bin 不是可执行文件",
			Hint:   "确认指向受维护的 Chromium/Chrome 可执行文件路径",
		})
	} else {
		rep.add(CheckItem{
			Name:   "browser_binary",
			Status: "pass",
			Detail: loaded.Worker.BrowserBin,
		})
	}

	// 3. Work directory writable check.
	if err := checkWorkDirWritable(loaded.Worker.WorkDir); err != nil {
		rep.add(CheckItem{
			Name:   "work_dir",
			Status: "fail",
			Detail: fmt.Sprintf("工作目录不可写: %v", err),
			Hint:   "确认 work_dir 属主与权限（建议 0750）及剩余磁盘空间",
		})
	} else {
		rep.add(CheckItem{
			Name:   "work_dir",
			Status: "pass",
			Detail: loaded.Worker.WorkDir,
		})
	}

	// 4. Shared memory diagnostics (/dev/shm on Linux).
	if runtime.GOOS == "linux" {
		rep.add(CheckItem{
			Name:   "shared_memory",
			Status: "pass",
			Detail: fmt.Sprintf("/dev/shm total=%d MiB avail=%d MiB userns=%s",
				host.ShmTotalBytes>>20, host.ShmAvailBytes>>20, host.UnprivilegedUsernsClone),
		})
	} else {
		rep.add(CheckItem{
			Name:   "shared_memory",
			Status: "warn",
			Detail: "非 Linux 开发宿主机，跳过 /dev/shm 检查",
		})
	}

	// 5. Console user UID lookup check.
	if uid, err := LookupUID(loaded.Worker.ConsoleUser); err != nil {
		rep.add(CheckItem{
			Name:   "console_user",
			Status: "fail",
			Detail: fmt.Sprintf("无法解析 console_user=%q: %v", loaded.Worker.ConsoleUser, err),
			Hint:   "确认 console_user 为本机已存在的操作系统账号",
		})
	} else {
		rep.add(CheckItem{
			Name:   "console_user",
			Status: "pass",
			Detail: fmt.Sprintf("%s (uid=%d)", loaded.Worker.ConsoleUser, uid),
		})
	}

	// 6. Live Chromium sandbox / CDP pipe / font / cleanup probe (§3.2).
	if live, err := runLiveChromiumProbe(ctx, loaded); err != nil {
		detail := fmt.Sprintf("真实 Chromium 自检失败: %v", err)
		if live != nil && live.BrowserVersion != "" {
			rep.BrowserVersion = live.BrowserVersion
			detail += "；browserVersion=" + live.BrowserVersion
		}
		rep.add(CheckItem{
			Name:   "chromium_live_probe",
			Status: "fail",
			Detail: detail,
			Hint:   "检查浏览器依赖、沙箱/命名空间、字体、/dev/shm、工作目录权限及是否存在残留进程",
		})
	} else {
		rep.BrowserVersion = live.BrowserVersion
		listenerDetail := "Linux /proc 已确认进程组无 TCP 监听"
		if !live.NoTCPListener {
			listenerDetail = "非 Linux 开发机未完成 /proc 监听关联检查；生产 Linux 为强制项"
		}
		rep.add(CheckItem{
			Name:   "chromium_live_probe",
			Status: "pass",
			Detail: fmt.Sprintf("browserVersion=%s；私有管道/视口/标签/中英文输入已通过；中文测试图=%s（%d bytes）；%s",
				live.BrowserVersion, live.ArtifactPath, live.FrameBytes, listenerDetail),
		})
		rep.add(CheckItem{
			Name:   "process_cleanup",
			Status: "pass",
			Detail: fmt.Sprintf("正常关闭耗时 %s、异常关闭耗时 %s；进程组与会话目录零残留", live.NormalCleanup, live.ForcedCleanup),
		})
	}

	return rep
}

func (r *CheckReport) add(item CheckItem) {
	r.Items = append(r.Items, item)
	if item.Status == "fail" || item.Status == "pending" {
		r.OK = false
	}
}

// FormatText returns a concise human-readable report for terminal output (§3.2).
func (r CheckReport) FormatText() string {
	var b strings.Builder
	fmt.Fprintf(&b, "mooncell-browser --check [%s] site=%s os=%s\n", map[bool]string{true: "PASS", false: "FAIL"}[r.OK], r.SiteID, r.OSArch)
	fmt.Fprintf(&b, "policy_digest=%s\n", r.PolicyDigest)
	for _, it := range r.Items {
		fmt.Fprintf(&b, "  [%s] %s: %s\n", strings.ToUpper(it.Status), it.Name, it.Detail)
		if it.Hint != "" && it.Status != "pass" {
			fmt.Fprintf(&b, "         hint: %s\n", it.Hint)
		}
	}
	return b.String()
}

// FormatJSON marshals CheckReport with indentation for `--check --json`.
func (r CheckReport) FormatJSON() ([]byte, error) {
	return json.MarshalIndent(r, "", "  ")
}

func checkWorkDirWritable(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s 不是目录", dir)
	}
	probe := filepath.Join(dir, fmt.Sprintf(".mc-check-%d", time.Now().UnixNano()))
	f, err := os.OpenFile(probe, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_ = f.Close()
	return os.Remove(probe)
}
