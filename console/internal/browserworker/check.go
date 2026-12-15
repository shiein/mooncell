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
	Name    string `json:"name"`
	Status  string `json:"status"` // pass | fail | warn | pending
	Detail  string `json:"detail"`
	Hint    string `json:"hint,omitempty"`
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
// TODO(devin)[M0]:
//   - Implement live Chromium sandbox launch with private --remote-debugging-pipe and isolated temp dir.
//   - Implement protocol capability check (Target create, Page.startScreencast + ack, Emulation resize,
//     Input.insertText Chinese/English, tab switch, clean shutdown).
//   - Render bundled non-sensitive Chinese font test page ("审批金额 ¥1,234.50") and save artifact image.
//   - Verify zero lingering processes and temp directories after normal and forced exit.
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

	// 6. Live Chromium sandbox / CDP pipe / font / cleanup probe (M0 TODO).
	rep.add(CheckItem{
		Name:   "chromium_live_probe",
		Status: "pending",
		Detail: "TODO(devin)[M0]: 尚未实现真实 Chromium 沙箱启动、私有 CDP 管道、中文“审批金额 ¥1,234.50”渲染与进程回收自检",
		Hint:   "在 M0 完成后，该项须实测通过并输出 browserVersion 与脱敏测试图路径",
	})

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
