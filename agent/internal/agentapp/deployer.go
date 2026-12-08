package agentapp

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	pathpkg "path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v3/cpu"
)

// nameRe 是 应用 id / releaseId 的合法字符集:字母数字打头,后续允许 . _ -,长度 1–64。
// 这些值会进入 systemd/pm2 unit 名与备份/记录路径,必须白名单拒绝非法值——
// 而非用 filepath.Base 归一化(归一化会把不同非法输入折叠成同名,反而制造碰撞)。
var nameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func validName(s string) bool { return nameRe.MatchString(s) }

// requireValidID 校验 URL 路径里的应用 id;非法即写 400 并返回 ok=false。
// 所有 /api/apps/{id}/... 入口统一调用——id 会进入 systemd/pm2 unit 名与备份/日志路径,
// 不能只在 deploy/restore 校验而让 status/启停/下线/日志/备份列表裸用。
func requireValidID(w http.ResponseWriter, id string) bool {
	if !validName(id) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "非法应用 id(仅允许字母数字 . _ -,1–64 位): " + id})
		return false
	}
	return true
}

// validIDAndRelease 校验应用 id(必填)与 releaseId(选填,非空则校验)是否合法。
func validIDAndRelease(id, rid string) (string, bool) {
	if !validName(id) {
		return "非法应用 id(仅允许字母数字 . _ -,1–64 位): " + id, false
	}
	if rid != "" && !validName(rid) {
		return "非法 releaseId(仅允许字母数字 . _ -,1–64 位): " + rid, false
	}
	return "", true
}

// DeployConfig 是 Console 随每次部署下发的应用配置。
// Agent 无状态:Console 持有期望状态,每次部署带全量配置,Agent 只负责执行。
type DeployConfig struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	Type           string            `json:"type"`    // native-binary | java-jar | static-nginx | tomcat-war | tongweb-war
	BinPath        string            `json:"binPath"` // 进程类:制品路径;static:对外软链;容器 WAR:完整 .war 路径
	Workdir        string            `json:"workdir"`
	Runner         string            `json:"runner"`      // systemd(默认)| pm2;决定进程托管方式
	Interpreter    string            `json:"interpreter"` // python:解释器路径(支持 venv,如 .../venv/bin/python);空则 python3
	Args           string            `json:"args"`        // 启动参数
	JvmArgs        string            `json:"jvmArgs"`     // java-jar:JVM 参数
	Env            map[string]string `json:"env"`
	User           string            `json:"user"`
	Health         string            `json:"health"` // HTTP 健康检查 URL,空则跳过
	Version        string            `json:"version"`
	ReleaseID      string            `json:"releaseId"`      // 幂等键:Agent 本地记录已成功的 releaseId,重复请求直接返回缓存结果
	ExpectedSha256 string            `json:"expectedSha256"` // 非空则部署前强校验制品 sha256,不匹配直接失败
	BackupKeep     int               `json:"backupKeep"`
	ReloadCmd      string            `json:"reloadCmd"` // static/tomcat:部署后 reload 钩子;TongWeb 自动部署不使用
	ReloadArg      string            `json:"reloadArg"` // 部分 reload 动作的受校验参数(如 docker 部署的 nginx 容器名);仅作为 argv 末位追加,不经 shell
	Pm2Name        string            `json:"pm2Name"`   // pm2 接管模式:非空则操作该已有进程(仅 restart,不写 ecosystem);空=Mooncell 托管(deploy-<id>)
	LogPath        string            `json:"logPath"`   // nohup runner:stdout/stderr 重定向目标日志文件(须在 log_roots 白名单内);空则退回 <binPath>.nohup.log
}

// Step 是流水线一步的执行记录;Result 为整体结果。
type Step struct {
	Name       string   `json:"name"`
	OK         bool     `json:"ok"`
	Logs       []string `json:"logs"`
	Timestamp  int64    `json:"ts,omitempty"`
	InProgress bool     `json:"-"`
}

type DeployResult struct {
	Result    string `json:"result"` // success | rolledback | failed
	Version   string `json:"version"`
	Steps     []Step `json:"steps"`
	Timestamp int64  `json:"ts,omitempty"`
}

// 健康检查启动宽限:JVM/Spring 等冷启动常需 20~30s 才 bind 端口,窗口过短会把"还在启动"
// 误判为失败并回滚(现场表现:健康检查不过,但手动起又正常)。retries×interval ≈ 30s 宽限。
const healthRetries = 15
const healthInterval = 2 * time.Second

// TongWeb 监听 deployment 目录后还需完成解包、类加载和应用初始化,比普通进程 bind 端口更慢。
// 默认给 180 秒窗口；变量仅用于把失败/回滚单测收敛到毫秒级。
var tongwebHealthRetries = 90
var tongwebHealthInterval = 2 * time.Second
var tongwebHealthInitialDelay = 5 * time.Second
var tongwebHealthTimeout = 180 * time.Second

// ---------- systemd Runner ----------

func unitName(id string) string { return "deploy-" + id }
func unitPath(id string) string { return "/etc/systemd/system/" + unitName(id) + ".service" }

func sysctl(args ...string) (string, error) {
	out, err := exec.Command("systemctl", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// execStart 按类型拼 systemd ExecStart。systemd 要求绝对路径,
// java-jar 需用 exec.LookPath 把 "java" 解析为绝对路径。
func execStart(cfg DeployConfig) (string, error) {
	switch cfg.Type {
	case "java-jar":
		java, err := exec.LookPath("java")
		if err != nil {
			return "", fmt.Errorf("未找到 java(请先安装 JRE): %w", err)
		}
		parts := []string{java}
		if j := strings.TrimSpace(cfg.JvmArgs); j != "" {
			parts = append(parts, j)
		}
		parts = append(parts, "-jar", cfg.BinPath)
		if a := strings.TrimSpace(cfg.Args); a != "" {
			parts = append(parts, a)
		}
		return strings.Join(parts, " "), nil
	case "python", "node":
		// 入口脚本经运行时执行(python3 / node)。Interpreter 指定时用之(venv / 自定义 node 路径)。
		rt, err := runtimeBin(cfg, map[string]string{"python": "python3", "node": "node"}[cfg.Type])
		if err != nil {
			return "", err
		}
		parts := []string{rt, cfg.BinPath}
		if a := strings.TrimSpace(cfg.Args); a != "" {
			parts = append(parts, a)
		}
		return strings.Join(parts, " "), nil
	default: // native-binary
		es := cfg.BinPath
		if a := strings.TrimSpace(cfg.Args); a != "" {
			es += " " + a
		}
		return es, nil
	}
}

// runtimeBin 解析运行时可执行(解释器):Interpreter 显式指定则用之(支持 venv / 自定义 node 路径),
// 否则在 PATH 查找 defaultName。python / node 共用。
func runtimeBin(cfg DeployConfig, defaultName string) (string, error) {
	if ip := strings.TrimSpace(cfg.Interpreter); ip != "" {
		return ip, nil
	}
	bin, err := exec.LookPath(defaultName)
	if err != nil {
		return "", fmt.Errorf("未找到 %s(或在配置里指定运行时路径): %w", defaultName, err)
	}
	return bin, nil
}

// validateUnitFields 拒绝会破坏 systemd unit 格式 / 注入额外指令的值(换行、回车、控制字符)。
// 配置虽已由 Console 据已存应用生成,但 unit 渲染仍做硬校验,纵深防御。
func validateUnitFields(cfg DeployConfig) error {
	bad := func(name, v string) error {
		if strings.ContainsAny(v, "\n\r\x00") || strings.HasSuffix(v, `\`) {
			return fmt.Errorf("配置字段 %s 含非法字符(换行/控制字符/行末反斜杠),拒绝写入 unit", name)
		}
		return nil
	}
	for _, f := range []struct{ name, v string }{
		{"name", cfg.Name}, {"user", cfg.User}, {"workdir", cfg.Workdir},
		{"binPath", cfg.BinPath}, {"args", cfg.Args}, {"jvmArgs", cfg.JvmArgs}, {"interpreter", cfg.Interpreter},
	} {
		if err := bad(f.name, f.v); err != nil {
			return err
		}
	}
	for k, v := range cfg.Env {
		if err := bad("env key", k); err != nil {
			return err
		}
		if err := bad("env["+k+"]", v); err != nil {
			return err
		}
	}
	return nil
}

func systemdQuoteEnv(k, v string) string {
	esc := func(s string) string {
		s = strings.ReplaceAll(s, `\`, `\\`)
		s = strings.ReplaceAll(s, `"`, `\"`)
		s = strings.ReplaceAll(s, `%`, `%%`)
		return s
	}
	return fmt.Sprintf(`Environment="%s=%s"`, esc(k), esc(v))
}

func writeUnit(cfg DeployConfig) error {
	if err := validateUnitFields(cfg); err != nil {
		return err
	}
	var env strings.Builder
	for k, v := range cfg.Env {
		env.WriteString(systemdQuoteEnv(k, v))
		env.WriteByte('\n')
	}
	es, err := execStart(cfg)
	if err != nil {
		return err
	}
	user := cfg.User
	if user == "" {
		user = "root"
	}
	wd := cfg.Workdir
	if wd == "" {
		wd = filepath.Dir(cfg.BinPath)
	}
	unit := fmt.Sprintf(`[Unit]
Description=Mooncell deploy %s
After=network.target

[Service]
Type=simple
WorkingDirectory=%s
ExecStart=%s
%sRestart=on-failure
RestartSec=2
User=%s

[Install]
WantedBy=multi-user.target
`, cfg.Name, wd, es, env.String(), user)
	return atomicWrite(unitPath(cfg.ID), []byte(unit), 0o600)
}

func mainPID(id string) string {
	out, _ := sysctl("show", "-p", "MainPID", "--value", unitName(id))
	return out
}

func isActive(id string) bool {
	out, _ := sysctl("is-active", unitName(id))
	return out == "active"
}

// installPyRequirements 对 python 应用:若部署目录(入口脚本同级)含 requirements.txt,
// 用配置的解释器(venv 优先,否则 python3)的 pip 安装依赖。返回 ran/日志/错误;失败由调用方回滚。
// 仅 python 生效;无 requirements.txt 时 ran=false(跳过)。
func installPyRequirements(cfg DeployConfig) (bool, string, error) {
	if cfg.Type != "python" {
		return false, "", nil
	}
	dir := filepath.Dir(cfg.BinPath)
	req := filepath.Join(dir, "requirements.txt")
	if !fileExists(req) {
		return false, "", nil
	}
	py := strings.TrimSpace(cfg.Interpreter)
	if py == "" {
		py = "python3"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, py, "-m", "pip", "install", "-r", req)
	cmd.Dir = dir
	if err := setPipCommandCredentials(cmd, cfg.User); err != nil {
		return true, "", err
	}
	out, err := cmd.CombinedOutput()
	tail := strings.TrimSpace(string(out))
	if i := strings.LastIndex(tail, "\n"); i >= 0 {
		tail = tail[i+1:] // 只取末行,避免日志爆量
	}
	return true, py + " -m pip install -r requirements.txt → " + tail, err
}

// procStats 用一次 ps 采样合计受管进程的 CPU 和 RSS，同时给出整机 CPU 占比。
func procStats(pid string) (processCPU, hostCPU, mem string) {
	pids := processPIDs(pid)
	if len(pids) == 0 {
		return "—", "", "—"
	}
	out, err := exec.Command("ps", "-o", "%cpu=,rss=", "-p", strings.Join(pids, ",")).Output()
	if err != nil {
		return "—", "", "—"
	}
	var cpuTotal, kbTotal float64
	var hasCPU, hasMem bool
	processCPU, mem = "—", "—"
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		if percent, err := strconv.ParseFloat(fields[0], 64); err == nil &&
			percent >= 0 && !math.IsInf(percent, 0) {
			cpuTotal += percent
			hasCPU = true
		}
		if kb, err := strconv.ParseFloat(fields[1], 64); err == nil {
			kbTotal += kb
			hasMem = true
		}
	}
	if hasCPU {
		processCPU = fmt.Sprintf("%.1f%%", cpuTotal)
		if logicalCPUs, err := cpu.Counts(true); err == nil {
			hostCPU = formatHostCPU(cpuTotal, logicalCPUs)
		}
	}
	if hasMem {
		mem = fmtKB(kbTotal)
	}
	return processCPU, hostCPU, mem
}

func formatHostCPU(processPercent float64, logicalCPUs int) string {
	if logicalCPUs <= 0 {
		return ""
	}
	return fmt.Sprintf("%.1f%%", min(100, processPercent/float64(logicalCPUs)))
}

func processPIDs(pid string) []string {
	var pids []string
	for _, field := range strings.FieldsFunc(pid, func(r rune) bool { return r == '\n' || r == ',' }) {
		n, err := strconv.Atoi(strings.TrimSpace(field))
		if err == nil && n > 0 {
			pids = append(pids, strconv.Itoa(n))
		}
	}
	return pids
}

// fmtKB 把 KB 数格式化为人类可读(MB/GB)。
func fmtKB(kb float64) string {
	if kb < 1024 {
		return fmt.Sprintf("%.0f KB", kb)
	}
	if kb < 1024*1024 {
		return fmt.Sprintf("%.0f MB", kb/1024)
	}
	return fmt.Sprintf("%.1f GB", kb/1024/1024)
}

// ---------- 文件与校验 ----------

func sha256File(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// atomicReplace 先落到 tmp、校验后 rename,避免半成品状态。进程制品历史上按 0755 落盘。
func atomicReplace(src, dst string) error {
	if fi, err := os.Lstat(dst); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("目标文件不能是符号链接: %s", dst)
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(dst)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	defer os.Remove(tmpPath)
	if err := copyFile(src, tmpPath, 0o755); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o755); err != nil {
		return err
	}
	return os.Rename(tmpPath, dst)
}

// atomicReplacePreserve 供容器读取型制品使用:首次部署用 defaultMode；覆盖既有文件时保留
// 原 mode 和 owner/group,再在同目录 rename 原子替换。无法保留既有所有权时拒绝替换，
// 避免表面部署成功但 TongWeb 因权限变化读不到 WAR。
func atomicReplacePreserve(src, dst string, defaultMode os.FileMode) error {
	mode := defaultMode.Perm()
	var old os.FileInfo
	if fi, err := os.Lstat(dst); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("目标文件不能是符号链接: %s", dst)
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	if fi, err := os.Stat(dst); err == nil {
		old = fi
		mode = fi.Mode().Perm()
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	defer os.Remove(tmpPath)
	if err := copyFile(src, tmpPath, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, mode); err != nil {
		return err
	}
	if old != nil {
		if err := preserveFileOwner(tmpPath, old); err != nil {
			return err
		}
	}
	return os.Rename(tmpPath, dst)
}

// withinRoots 是安全边界:目标路径解析真实路径(EvalSymlinks)后必须落在某个白名单根目录内。
// 仅 Abs+Clean 不够——白名单目录内的软链可指向白名单外;必须解析符号链接的真实落点再比对。
// 目标可能尚不存在(部署会创建),故解析「最长存在祖先」的真实路径再拼接剩余不存在部分。
func withinRoots(p string, roots []string) bool {
	ap, err := filepath.Abs(p)
	if err != nil {
		return false
	}
	real := resolveExisting(ap)
	for _, r := range roots {
		ar, err := filepath.Abs(r)
		if err != nil {
			continue
		}
		rr, err := filepath.EvalSymlinks(ar)
		if err != nil {
			rr = filepath.Clean(ar) // 根目录通常存在;解析失败退回 Clean
		}
		if real == rr || strings.HasPrefix(real, rr+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

// resolveExisting 解析 p 的真实路径:对「最长已存在祖先」做 EvalSymlinks(消解路径中的所有软链),
// 再拼上尚不存在的剩余段并 Clean。不存在的剩余段本身不可能是软链,故无穿越风险。
func resolveExisting(p string) string {
	p = filepath.Clean(p)
	rest := ""
	for {
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			if rest == "" {
				return resolved
			}
			return filepath.Clean(filepath.Join(resolved, rest))
		}
		parent := filepath.Dir(p)
		if parent == p { // 到根仍无存在祖先(理论不至于),退回 Clean
			return filepath.Clean(filepath.Join(p, rest))
		}
		rest = filepath.Join(filepath.Base(p), rest)
		p = parent
	}
}

// ---------- 备份 ----------

// verSidecar 是记录"当前落盘制品版本"的旁车文件,紧邻制品。Agent 无状态,靠它在备份时
// 得知被备份的(旧)制品版本——而非正在部署的新版本,避免备份版本标签错位。
func verSidecar(binPath string) string { return binPath + ".ver" }

// currentVersion 读取制品旁车记录的版本;无旁车(早期部署/首次)返回空。
func currentVersion(binPath string) string {
	p := verSidecar(binPath)
	fi, err := os.Lstat(p)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return ""
	}
	f, err := os.Open(p)
	if err != nil {
		return ""
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(fi, opened) {
		return "" // Lstat 与 Open 之间被替换,拒绝跟随竞态目标
	}
	b, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(b) > 4096 {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// writeVersion 通过同目录临时文件 + rename 原子更新版本旁车。即便旁车路径被预先放成软链，
// rename 也只会替换软链本身，不会跟随它覆盖白名单外文件。
func writeVersion(binPath, version string) error {
	dst := verSidecar(binPath)
	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0644); err != nil {
		tmp.Close()
		return err
	}
	if _, err := io.WriteString(tmp, version); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, dst)
}

// scriptArchived 判断本次 python/node 部署是否为多文件压缩包(决定解包到目录还是单文件替换)。
func scriptArchived(cfg DeployConfig, artifact string) bool {
	return (cfg.Type == "python" || cfg.Type == "node") && sniffArchive(artifact) != ""
}

// tarDir 把目录打成 tar.gz(用系统 tar)。
func tarDir(src, dest string) error {
	out, err := exec.Command("tar", "-czf", dest, "-C", src, ".").CombinedOutput()
	if err != nil {
		return fmt.Errorf("打包失败: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

// swapDirWithExtractor 失败安全地用自定义解包函数替换应用目录:先解到独立 staging 目录(同父),
// 校验入口存在后才原子替换旧目录(旧目录始终保留到切换成功前);解包/校验失败旧目录不动。
func swapDirWithExtractor(appDir, entry string, extractor func(staging string) error) error {
	staging := appDir + ".staging"
	os.RemoveAll(staging)
	if err := extractor(staging); err != nil {
		os.RemoveAll(staging)
		return err
	}
	if entry != "" {
		if _, err := os.Stat(filepath.Join(staging, entry)); err != nil {
			os.RemoveAll(staging)
			return fmt.Errorf("解包后未找到入口 %s(检查包内路径)", entry)
		}
	}
	old := appDir + ".old"
	os.RemoveAll(old)
	hadOld := false
	if _, err := os.Stat(appDir); err == nil {
		if err := os.Rename(appDir, old); err != nil {
			os.RemoveAll(staging)
			return err
		}
		hadOld = true
	}
	if err := os.Rename(staging, appDir); err != nil {
		if hadOld {
			os.Rename(old, appDir) // 尽量恢复旧目录
		}
		os.RemoveAll(staging)
		return err
	}
	os.RemoveAll(old)
	return nil
}

// swapDirFromArchive 失败安全地把用户上传压缩包解到应用目录(拒绝所有符号链接)。
func swapDirFromArchive(appDir, archive, format, entry string) error {
	return swapDirWithExtractor(appDir, entry, func(staging string) error {
		return extractArchiveSmart(archive, staging, format)
	})
}

// dirEqualsRoot 判断 dir 解析真实路径后是否恰好等于某个部署根。多文件包部署/还原会整体替换
// appDir(=Dir(binPath)),若 appDir 就是部署根,replace 会摧毁根下所有其它应用——必须拦截。
func dirEqualsRoot(p string, roots []string) bool {
	ap, err := filepath.Abs(p)
	if err != nil {
		return false
	}
	real := resolveExisting(ap)
	for _, r := range roots {
		ar, err := filepath.Abs(r)
		if err != nil {
			continue
		}
		rr, err := filepath.EvalSymlinks(ar)
		if err != nil {
			rr = filepath.Clean(ar)
		}
		if real == rr {
			return true
		}
	}
	return false
}

// placeArtifact 落盘制品:python/node 压缩包 → 解到 staging 校验后原子切换(失败旧目录不动);否则单文件原子替换。
func (a *agent) placeArtifact(cfg DeployConfig, artifact string) (string, error) {
	if scriptArchived(cfg, artifact) {
		appDir := filepath.Dir(cfg.BinPath)
		// 护栏:整目录替换的目标不得是部署根本身,否则会连带摧毁根下其它应用。
		if dirEqualsRoot(appDir, a.cfg.Paths.DeployRoots) {
			return "", fmt.Errorf("多文件包目标目录 %s 即部署根,拒绝整目录替换(会摧毁根下其它应用);请把入口脚本放到独立子目录", appDir)
		}
		format := sniffArchive(artifact)
		if err := swapDirFromArchive(appDir, artifact, format, filepath.Base(cfg.BinPath)); err != nil {
			return "", err
		}
		return "多文件包(" + format + ")安全解包 + 原子切换 → " + appDir, nil
	}
	os.MkdirAll(filepath.Dir(cfg.BinPath), 0755)
	if err := atomicReplace(artifact, cfg.BinPath); err != nil {
		return "", err
	}
	return "tmp 落盘 → rename 原子替换 " + cfg.BinPath, nil
}

// restoreArtifactFrom 从备份还原制品:含 app.tar.gz → 解到 staging 后原子切换(可信备份允许根内相对符号链接);否则单文件原子替换。
func (a *agent) restoreArtifactFrom(cfg DeployConfig, bkDir string) error {
	if tarPath := filepath.Join(bkDir, "app.tar.gz"); fileExists(tarPath) {
		appDir := filepath.Dir(cfg.BinPath)
		if dirEqualsRoot(appDir, a.cfg.Paths.DeployRoots) {
			return fmt.Errorf("还原目标目录 %s 即部署根,拒绝整目录替换(会摧毁根下其它应用)", appDir)
		}
		return swapDirWithExtractor(appDir, "", func(staging string) error {
			if err := os.MkdirAll(staging, 0o755); err != nil {
				return err
			}
			if err := extractTarSafe(tarPath, staging, true, &extractLimits{}, true); err != nil {
				return err
			}
			return flattenSingleTopDir(staging)
		})
	}
	return atomicReplace(filepath.Join(bkDir, "app"), cfg.BinPath)
}

// backupCurrent 把当前制品复制到 backups/<id>/<ts>/,附 meta.json;首次部署(无当前制品)返回空。
// archived=true 时整应用目录打包为 app.tar.gz(多文件),否则单文件存为 app。
// meta.version 取旧制品旁车记录的版本(被备份的就是这个版本),不是正在部署的新版本。
func (a *agent) backupCurrent(cfg DeployConfig, archived bool) (string, error) {
	if _, err := os.Stat(cfg.BinPath); err != nil {
		if os.IsNotExist(err) {
			return "", nil // 首次部署
		}
		return "", fmt.Errorf("检查当前制品失败 %s: %w", cfg.BinPath, err)
	}
	if err := os.MkdirAll(filepath.Join(a.cfg.Paths.BackupDir, cfg.ID), 0o700); err != nil {
		return "", err
	}
	// 纳秒精度:避免同秒内连续部署/还原撞同一目录名而互相覆盖,丢失备份。字典序仍 = 时间序。
	ts := time.Now().Format("20060102_150405.000000000")
	dir := filepath.Join(a.cfg.Paths.BackupDir, cfg.ID, ts)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	complete := false
	defer func() {
		if !complete {
			_ = os.RemoveAll(dir) // 仅清理由本次调用新建、尚未完成的备份目录
		}
	}()
	if archived {
		if err := tarDir(filepath.Dir(cfg.BinPath), filepath.Join(dir, "app.tar.gz")); err != nil {
			return "", err
		}
		_ = os.Chmod(filepath.Join(dir, "app.tar.gz"), 0o600)
	} else if err := copyFile(cfg.BinPath, filepath.Join(dir, "app"), 0755); err != nil {
		return "", err
	}
	// 一并备份当前运行期配置(systemd unit 或 pm2 ecosystem):回滚要连配置一起还原,
	// 否则旧制品会跑在新部署改过的配置下(如 env 变更),回滚后行为仍是错的。
	if up := unitPath(cfg.ID); fileExists(up) {
		if err := copyFile(up, filepath.Join(dir, "unit.service"), 0o600); err != nil {
			return "", fmt.Errorf("备份 systemd unit 失败: %w", err)
		}
	}
	if eco := pm2EcoPath(cfg.BinPath); fileExists(eco) {
		if err := copyFile(eco, filepath.Join(dir, "ecosystem.json"), 0o600); err != nil {
			return "", fmt.Errorf("备份 pm2 配置失败: %w", err)
		}
	}
	if sp := nohupSpecPath(cfg.BinPath); fileExists(sp) {
		if err := copyFile(sp, filepath.Join(dir, "nohup.json"), 0o600); err != nil {
			return "", fmt.Errorf("备份 nohup 配置失败: %w", err)
		}
	}
	meta := fmt.Sprintf(`{"version":%q,"sha256":%q,"time":%d,"operator":"console"}`,
		currentVersion(cfg.BinPath), sha256File(cfg.BinPath), time.Now().UnixMilli())
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte(meta), 0o600); err != nil {
		return "", fmt.Errorf("写备份元数据失败: %w", err)
	}
	complete = true
	a.rotateBackups(cfg.ID, cfg.BackupKeep)
	return dir, nil
}

// backupKeepDefault 备份滚动保留默认份数(与 Console backupKeepFixed 对齐)。
const backupKeepDefault = 10

// releaseKeepDefault 静态站点 release 即其可还原备份，按产品统一策略滚动保留 10 份。
const releaseKeepDefault = 10

// rotateBackups 按份数滚动保留(时间戳命名,字典序即时间序)。
func (a *agent) rotateBackups(id string, keep int) {
	if keep <= 0 {
		keep = backupKeepDefault
	}
	dir := filepath.Join(a.cfg.Paths.BackupDir, id)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		}
	}
	sort.Strings(dirs)
	for len(dirs) > keep {
		os.RemoveAll(filepath.Join(dir, dirs[0]))
		dirs = dirs[1:]
	}
}

// ---------- 健康检查 ----------

// httpHealthyStatusWithTimeout 发起一次 HTTP 探活并按状态码上界判定。不跟随重定向，
// 避免跳到统一登录页后把代理层可用误认为目标应用可用。
func httpHealthyStatusWithTimeout(rawURL string, timeout time.Duration, statusUpperBound int) bool {
	c := &http.Client{
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := c.Get(rawURL)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < statusUpperBound
}

// 普通进程沿用既有语义:2xx/3xx 通过；TongWeb 使用严格的 2xx 健康端点。
func httpHealthyWithTimeout(rawURL string, timeout time.Duration) bool {
	return httpHealthyStatusWithTimeout(rawURL, timeout, 400)
}

func httpHealthy2xxWithTimeout(rawURL string, timeout time.Duration) bool {
	return httpHealthyStatusWithTimeout(rawURL, timeout, 300)
}

func httpHealthy(url string) bool { return httpHealthyWithTimeout(url, 3*time.Second) }

// tcpHealthy:TCP 端口探活,能建连即视为存活(UI 的"端口探活"由此真正落地)。
func tcpHealthyWithTimeout(addr string, timeout time.Duration) bool {
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

func tcpHealthy(addr string) bool { return tcpHealthyWithTimeout(addr, 3*time.Second) }

// probeOnce 按 spec 探活一次:tcp://host:port 走 TCP 连接,其余按 HTTP(s) URL。
func probeOnce(spec string) bool {
	return probeOnceWithTimeout(spec, 3*time.Second)
}

func probeOnceWithTimeout(spec string, timeout time.Duration) bool {
	if strings.HasPrefix(spec, "tcp://") {
		return tcpHealthyWithTimeout(strings.TrimPrefix(spec, "tcp://"), timeout)
	}
	return httpHealthyWithTimeout(spec, timeout)
}

// healthCheckWithPolicy 按指定窗口探活。容器自动部署可使用更长窗口,普通进程保留原 30 秒。
// stepOutput 保存结果日志，并在每条日志产生时推送进度，供探活等长步骤使用。
func stepOutput(logs *[]string, name string, emit func(Step)) func(string) {
	return func(line string) {
		*logs = append(*logs, line)
		if emit != nil {
			emit(Step{Name: name, Logs: []string{line}, InProgress: true})
		}
	}
}

func healthCheckWithPolicy(spec string, retries int, interval time.Duration, logLine func(string)) bool {
	if strings.TrimSpace(spec) == "" {
		logLine("未配置健康检查，跳过")
		return true
	}
	if retries <= 0 {
		retries = 1
	}
	kind := "HTTP"
	if strings.HasPrefix(spec, "tcp://") {
		kind = "TCP"
	}
	logLine(fmt.Sprintf("开始 %s 探活 %s", kind, spec))
	for i := 1; i <= retries; i++ {
		if probeOnce(spec) {
			logLine(fmt.Sprintf("%s %s → 通过(第 %d 次)", kind, spec, i))
			return true
		}
		if i == retries {
			logLine(fmt.Sprintf("%s %s → 未通过，探活结束(%d/%d)", kind, spec, i, retries))
			break
		}
		logLine(fmt.Sprintf("%s %s → 未通过，%s 后重试(%d/%d)", kind, spec, interval, i, retries))
		time.Sleep(interval)
	}
	return false
}

// healthCheck 按健康检查规格探活(带重试):空跳过;tcp:// 端口探活;http(s) HTTP 探活(2xx/3xx 通过)。
func healthCheck(spec string, logLine func(string)) bool {
	return healthCheckWithPolicy(spec, healthRetries, healthInterval, logLine)
}

func tongwebHealthCheck(spec string, logLine func(string)) bool {
	deadline := time.Now().Add(tongwebHealthTimeout)
	if tongwebHealthInitialDelay > 0 {
		delay := tongwebHealthInitialDelay
		if delay > tongwebHealthTimeout {
			delay = tongwebHealthTimeout
		}
		logLine(fmt.Sprintf("等待 %s 让 TongWeb 发现 WAR 并开始自动部署", delay))
		time.Sleep(delay)
	}
	kind := "HTTP"
	logLine(fmt.Sprintf("开始 %s 探活 %s", kind, spec))
	for i := 1; i <= tongwebHealthRetries; i++ {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			logLine(fmt.Sprintf("%s %s → 探活窗口 %s 已耗尽", kind, spec, tongwebHealthTimeout))
			return false
		}
		probeTimeout := 3 * time.Second
		if remaining < probeTimeout {
			probeTimeout = remaining
		}
		if httpHealthy2xxWithTimeout(spec, probeTimeout) {
			logLine(fmt.Sprintf("%s %s → 通过(第 %d 次)", kind, spec, i))
			return true
		}
		if i == tongwebHealthRetries {
			break
		}
		remaining = time.Until(deadline)
		if remaining <= 0 {
			break
		}
		wait := tongwebHealthInterval
		if remaining < wait {
			wait = remaining
		}
		logLine(fmt.Sprintf("%s %s → 未通过，%s 后重试(%d/%d)", kind, spec, wait, i, tongwebHealthRetries))
		time.Sleep(wait)
	}
	logLine(fmt.Sprintf("%s %s → 未通过，探活结束", kind, spec))
	return false
}

// processHealthy 进程类健康判定:必须先确认托管进程 active/online,再做可选 HTTP/TCP 探活。
// 杜绝「systemctl/pm2 启动失败,但 health URL 被旧进程/其它服务打通」被误判为成功。
func processHealthy(healthURL string, alive bool, logLine func(string)) bool {
	if !alive {
		logLine("进程未处于托管运行态(active/online)，判定失败")
		return false
	}
	if strings.TrimSpace(healthURL) != "" {
		return healthCheck(healthURL, logLine)
	}
	logLine("未配置 TCP 或 HTTP 探活 · 进程托管状态正常(active/online)")
	return true
}

// reloadAction 是一条 reload 白名单项:固定 argv 前缀 + 是否需要追加一个受校验参数。
type reloadAction struct {
	argv    []string // 固定命令前缀(不经 shell)
	needArg bool     // true 时把校验过的 ReloadArg 作为 argv 末位追加(如容器名)
}

// reloadActions 是 static/tomcat 部署后可选 reload 钩子的白名单:动作名 → 固定 argv(不经 shell)。
// 杜绝把前端/Console 下发的字符串当 shell 执行(任意命令执行)。needArg 项仅允许追加一个
// 严格校验过的参数(容器名),仍是 exec argv 直传,不拼 shell、无注入面。
var reloadActions = map[string]reloadAction{
	"nginx-reload":         {argv: []string{"nginx", "-s", "reload"}},
	"nginx-restart":        {argv: []string{"systemctl", "reload", "nginx"}},
	"tomcat-restart":       {argv: []string{"systemctl", "restart", "tomcat"}},
	"nginx-docker-restart": {argv: []string{"docker", "restart"}, needArg: true}, // + 校验过的容器名
}

// containerNameRe 限定 Docker 容器名/ID:首字符字母数字,其余允许字母数字与 _ . -(与 Docker 命名规则一致)。
// 守住「needArg 动作只追加合法标识符」的红线——杜绝把 "; rm -rf /" 这类当参数(虽不经 shell,仍拒绝越界值)。
var containerNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

// runReload 执行白名单内的 reload 动作。空动作跳过(ran=false);白名单外动作拒绝执行并报错。
// 需参数的动作(如 nginx-docker-restart)在追加前严格校验 arg,非法即拒绝执行。
func runReload(action, arg string) (ran bool, log string, err error) {
	action = strings.TrimSpace(action)
	if action == "" {
		return false, "", nil
	}
	spec, ok := reloadActions[action]
	if !ok {
		return true, "拒绝执行白名单外的 reload 动作: " + action, fmt.Errorf("disallowed reload action %q", action)
	}
	argv := spec.argv
	if spec.needArg {
		arg = strings.TrimSpace(arg)
		if !containerNameRe.MatchString(arg) {
			return true, "非法容器名,拒绝执行 reload: " + arg, fmt.Errorf("invalid container name %q for action %q", arg, action)
		}
		argv = append(append([]string{}, argv...), arg) // 拷贝后追加,不污染白名单切片
	}
	out, e := exec.Command(argv[0], argv[1:]...).CombinedOutput()
	return true, strings.Join(argv, " ") + " → " + strings.TrimSpace(string(out)), e
}

// copyToTemp 把 src 复制到独立临时文件,返回路径与清理函数。
// 还原时用它保护「被还原的备份制品」:流水线里 backupCurrent 会滚动清理备份,
// 若直接拿最老备份当源,可能在 atomicReplace 前被清掉——先拷出来就不受影响。
func copyToTemp(src string) (string, func(), error) {
	f, err := os.CreateTemp("", "mc-restore-*")
	if err != nil {
		return "", nil, err
	}
	f.Close()
	if err := copyFile(src, f.Name(), 0755); err != nil {
		os.Remove(f.Name())
		return "", nil, err
	}
	return f.Name(), func() { os.Remove(f.Name()) }, nil
}

// ---------- 部署流水线 ----------

// releaseRecPath 是某 (操作, 应用, releaseId) 的本地成功记录路径——按 op/appId 隔离,
// 避免不同应用或部署/还原互相命中;各段 filepath.Base 防穿越。
func (a *agent) releaseRecPath(op, appID, rid string) string {
	return filepath.Join(a.cfg.Paths.BackupDir, "_deploys", filepath.Base(op), filepath.Base(appID), filepath.Base(rid))
}

// releaseRecord 是一条幂等记录:除结果外还存「本次请求指纹」,
// 用于命中时核对——同 releaseId 复用于不同制品/配置时拒绝返回旧结果,防碰撞。
type releaseRecord struct {
	Fingerprint string       `json:"fp"`
	Result      DeployResult `json:"result"`
}

// releaseFingerprint 用足以区分一次部署/还原意图的字段构成稳定指纹。
// 除制品 sha / 目标路径 / 类型外,还必须包含会影响 unit/ecosystem/reload/health 的运行配置;
// 否则同 releaseId 下改 env/args/venv/reload 等会被误判为已成功并跳过。
// fpExtra 用于还原:把恢复源(static 的 releaseTS、进程类的备份目录名)纳入指纹。
func releaseFingerprint(cfg DeployConfig, fpExtra string) string {
	payload := struct {
		Name           string            `json:"name"`
		Type           string            `json:"type"`
		BinPath        string            `json:"binPath"`
		Workdir        string            `json:"workdir"`
		Runner         string            `json:"runner"`
		Interpreter    string            `json:"interpreter"`
		Args           string            `json:"args"`
		JvmArgs        string            `json:"jvmArgs"`
		Env            map[string]string `json:"env,omitempty"`
		User           string            `json:"user"`
		Health         string            `json:"health"`
		Version        string            `json:"version"`
		ExpectedSha256 string            `json:"expectedSha256"`
		BackupKeep     int               `json:"backupKeep"`
		ReloadCmd      string            `json:"reloadCmd"`
		ReloadArg      string            `json:"reloadArg"`
		Pm2Name        string            `json:"pm2Name"`
		LogPath        string            `json:"logPath"`
		Extra          string            `json:"extra"`
	}{
		Name: cfg.Name, Type: cfg.Type, BinPath: cfg.BinPath, Workdir: cfg.Workdir, Runner: cfg.Runner,
		Interpreter: cfg.Interpreter, Args: cfg.Args, JvmArgs: cfg.JvmArgs, Env: cfg.Env, User: cfg.User,
		Health: cfg.Health, Version: cfg.Version, ExpectedSha256: cfg.ExpectedSha256,
		BackupKeep: cfg.BackupKeep, ReloadCmd: cfg.ReloadCmd, ReloadArg: cfg.ReloadArg, Pm2Name: cfg.Pm2Name, LogPath: cfg.LogPath, Extra: fpExtra,
	}
	b, _ := json.Marshal(payload)
	return "v2:" + string(b)
}

// releaseDone 读取该 (op,app,releaseId) 的已成功记录(仅 success 才算幂等命中),返回结果与记录指纹。
func (a *agent) releaseDone(op, appID, rid string) (DeployResult, string, bool) {
	b, err := os.ReadFile(a.releaseRecPath(op, appID, rid))
	if err != nil {
		return DeployResult{}, "", false
	}
	var rec releaseRecord
	if json.Unmarshal(b, &rec) != nil || rec.Result.Result != "success" {
		return DeployResult{}, "", false
	}
	return rec.Result, rec.Fingerprint, true
}

func (a *agent) recordRelease(op, appID, rid, fp string, res DeployResult) {
	p := a.releaseRecPath(op, appID, rid)
	os.MkdirAll(filepath.Dir(p), 0o700)
	b, _ := json.Marshal(releaseRecord{Fingerprint: fp, Result: res})
	_ = atomicWrite(p, b, 0o600)
}

func (a *agent) lockOperation(key string) func() {
	mu, _ := a.locks.LoadOrStore(key, &sync.Mutex{})
	m := mu.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

// lockApp 串行化对同一应用的部署/还原/生命周期操作。
func (a *agent) lockApp(id string) func() { return a.lockOperation("app:" + id) }

// lockDeployTarget 额外串行化不同应用 ID 对同一落盘目标的操作。Console 会拒绝重复配置，
// Agent 仍需守住并发请求、旧配置或多个 Console 实例直接调用造成的同 WAR 竞争。
func deployTargetLockKey(target string) string {
	key := filepath.Clean(target)
	if abs, err := filepath.Abs(target); err == nil {
		key = resolveExisting(abs)
	}
	return "target:" + key
}

func (a *agent) lockDeployTarget(target string) func() {
	return a.lockOperation(deployTargetLockKey(target))
}

// runIdempotent 是幂等执行骨架:按 op/appId 隔离的 releaseId 幂等 + 同应用串行锁。
// 命中已成功记录时核对指纹——指纹一致才返回缓存;不一致(同 releaseId 复用于不同制品/配置)
// 直接拒绝,既不返回旧结果也不执行,杜绝「换了制品却复用 releaseId 拿到旧成功」。
// run 是实际流水线(部署/还原),由调用方注入。fpExtra 混入指纹(还原源标识,部署传空)。
func (a *agent) runIdempotent(op string, cfg DeployConfig, fpExtra string, emit func(Step), run func(func(Step)) DeployResult) DeployResult {
	return a.runIdempotentPrepared(op, cfg, fpExtra, emit, nil, func(_ DeployConfig, e func(Step)) DeployResult {
		return run(e)
	})
}

func (a *agent) runIdempotentPrepared(
	op string,
	cfg DeployConfig,
	fpExtra string,
	emit func(Step),
	prepare func(DeployConfig) (DeployConfig, func(), []Step, error),
	run func(DeployConfig, func(Step)) DeployResult,
) DeployResult {
	if emit == nil {
		emit = func(Step) {}
	}
	// 自更新 drain 门禁:draining 时拒绝新部署/还原。beginOp 在 lockApp 之前——排队等锁的操作
	// 也已计入在飞,自更新会等它完成再替换二进制,不会半途 self-exec 打断。
	if !a.beginOp() {
		s := Step{Name: "Agent 自更新中", OK: false, Logs: []string{"Agent 正在自更新,已暂停部署/还原,请稍后重试"}}
		emit(s)
		return DeployResult{Result: "failed", Version: cfg.Version, Steps: []Step{s}}
	}
	defer a.endOp()
	defer a.lockApp(cfg.ID)() // 同应用串行,临界区内做准备 + 幂等检查 + 执行 + 记录
	if cfg.Type == "tongweb-war" {
		defer a.lockDeployTarget(cfg.BinPath)()
	}
	if prepare != nil {
		nextCfg, cleanup, prepSteps, err := prepare(cfg)
		if cleanup != nil {
			defer cleanup()
		}
		cfg = nextCfg
		if err != nil {
			return DeployResult{Result: "failed", Version: cfg.Version, Steps: prepSteps}
		}
	}
	fp := releaseFingerprint(cfg, fpExtra)
	if cfg.ReleaseID != "" {
		if cached, cfp, ok := a.releaseDone(op, cfg.ID, cfg.ReleaseID); ok {
			if cfp != fp {
				s := Step{Name: "幂等冲突", OK: false, Logs: []string{"同 releaseId 被复用于不同制品/配置,拒绝执行(防碰撞): " + cfg.ReleaseID}}
				emit(s)
				return DeployResult{Result: "failed", Version: cfg.Version, Steps: []Step{s}}
			}
			emit(Step{Name: "幂等跳过", OK: true, Logs: []string{"releaseId 已成功" + op + ",跳过重复执行"}})
			return cached
		}
	}
	res := run(cfg, emit)
	if cfg.ReleaseID != "" && res.Result == "success" {
		a.recordRelease(op, cfg.ID, cfg.ReleaseID, fp, res)
	}
	return res
}

// runDeployIdempotent 包裹进程类部署流水线(runDeploy)。部署无还原源,指纹额外标识为空。
func (a *agent) runDeployIdempotent(op string, cfg DeployConfig, artifact string, emit func(Step)) DeployResult {
	return a.runIdempotent(op, cfg, "", emit, func(e func(Step)) DeployResult { return a.runDeploy(cfg, artifact, e) })
}

// runDeploy 按应用类型分发:static-nginx 走软链切换,tomcat-war/TongWeb 走各自容器 WAR 替换,
// 其余(native-binary/java-jar/python)复用 systemd 进程流水线。
// emit 在每步完成时回调(用于 SSE 实时流);同步 JSON 端点传 nil 即可。
func (a *agent) runDeploy(cfg DeployConfig, artifact string, emit func(Step)) DeployResult {
	if emit == nil {
		emit = func(Step) {}
	}
	// 制品完整性:期望 sha256 非空则强校验——格式非法(非 64 位 hex)或不匹配都直接失败,不进部署路径。
	if exp := strings.TrimSpace(cfg.ExpectedSha256); exp != "" {
		fail := func(msg string) DeployResult {
			s := Step{Name: "校验制品", OK: false, Logs: []string{msg}}
			emit(s)
			return DeployResult{Result: "failed", Version: cfg.Version, Steps: []Step{s}}
		}
		if !isHex64(exp) {
			return fail("expectedSha256 格式非法(需 64 位十六进制)")
		}
		if actual := sha256File(artifact); !strings.EqualFold(exp, actual) {
			return fail("sha256 不匹配 · 期望 " + short(exp) + " 实得 " + short(actual))
		}
	}
	// "native-binary" 实为「为目标机编译的原生可执行文件」——Go/Rust/C++/Zig 等皆可。
	// 校验"符合条件":ELF 架构须与本机一致;明显的他平台可执行(Mach-O/PE)给清晰错误;脚本/未知放行。
	if cfg.Type == "native-binary" {
		if msg := checkNativeBinary(artifact); msg != "" {
			s := Step{Name: "校验制品", OK: false, Logs: []string{msg}}
			emit(s)
			return DeployResult{Result: "failed", Version: cfg.Version, Steps: []Step{s}}
		}
	}
	switch cfg.Type {
	case "static-nginx":
		return a.runDeployStatic(cfg, artifact, emit)
	case "tomcat-war":
		return a.runDeployTomcat(cfg, artifact, emit)
	case "tongweb-war":
		return a.runDeployTongWeb(cfg, artifact, emit)
	default:
		switch cfg.Runner {
		case "pm2":
			return a.runDeployPm2(cfg, artifact, emit)
		case "nohup":
			return a.runDeployNohup(cfg, artifact, emit)
		default:
			return a.runDeployProcess(cfg, artifact, emit)
		}
	}
}

// runDeployProcess 执行已验证的进程类部署闭环:备份 → 停 → 原子替换 → 生成 unit + 启动 → 健康检查;失败自动回滚。
// native-binary 与 java-jar 共用此流水线,差异只在 execStart 与制品落盘(jar 同样按文件原子替换)。
func (a *agent) runDeployProcess(cfg DeployConfig, artifact string, emit func(Step)) DeployResult {
	res := DeployResult{Version: cfg.Version}
	add := func(name string, ok bool, logs ...string) {
		s := Step{Name: name, OK: ok, Logs: logs}
		res.Steps = append(res.Steps, s)
		emit(s) // 每步完成即推送,供 SSE 实时呈现
	}

	archived := scriptArchived(cfg, artifact) // python/node 多文件压缩包 → 解包到目录

	// 1. 校验制品
	add("校验制品", true, "sha256 "+short(sha256File(artifact)), "目标 "+cfg.BinPath)

	// 2. 备份当前版本(多文件整目录打包)
	bkDir, err := a.backupCurrent(cfg, archived)
	if err != nil {
		add("备份当前版本", false, err.Error())
		res.Result = "failed"
		return res
	}
	if bkDir == "" {
		add("备份当前版本", true, "首次部署,无当前制品需备份")
	} else {
		add("备份当前版本", true, "备份 → "+bkDir+" · 滚动保留 "+fmt.Sprint(cfg.BackupKeep)+" 份")
	}

	// 3. 停止服务
	sysctl("stop", unitName(cfg.ID))
	add("停止服务", true, "systemctl stop "+unitName(cfg.ID))

	// 4. 落盘制品(单文件原子替换 / 多文件智能解包)
	plog, err := a.placeArtifact(cfg, artifact)
	if err != nil {
		add("替换制品", false, err.Error())
		rlog, ok := a.rollbackSystemd(cfg, bkDir, emit)
		res.Result = rollbackResult(rlog, ok, add)
		return res
	}
	add("替换制品", true, plog)

	// 4.5 python 多文件包:部署目录含 requirements.txt 则用解释器的 pip 安装依赖;失败回滚。
	if ran, ilog, ierr := installPyRequirements(cfg); ran {
		if ierr != nil {
			add("安装依赖", false, ilog)
			rlog, ok := a.rollbackSystemd(cfg, bkDir, emit)
			res.Result = rollbackResult(rlog, ok, add)
			return res
		}
		add("安装依赖", true, ilog)
	}

	// 5. 生成 unit + 启动
	if err := writeUnit(cfg); err != nil {
		add("启动服务", false, "写 unit 失败: "+err.Error())
		rlog, ok := a.rollbackSystemd(cfg, bkDir, emit)
		res.Result = rollbackResult(rlog, ok, add)
		return res
	}
	sysctl("daemon-reload")
	sysctl("enable", unitName(cfg.ID))
	if out, err := sysctl("start", unitName(cfg.ID)); err != nil {
		add("启动服务", false, "systemctl start 失败: "+out)
	} else {
		add("启动服务", true, "systemd 托管 · "+unitName(cfg.ID)+" · pid "+mainPID(cfg.ID))
	}
	time.Sleep(time.Second)

	// 6. 健康检查:HTTP 探活;未配置 HTTP 时退化为查 systemd 进程状态,避免启动失败被判成功。
	var hlog []string
	if processHealthy(cfg.Health, isActive(cfg.ID), stepOutput(&hlog, "健康检查", emit)) {
		add("健康检查", true, hlog...)
		// 记录当前落盘版本到旁车,供下次部署/还原备份时正确标注被备份的版本。
		_ = writeVersion(cfg.BinPath, cfg.Version)
		res.Result = "success"
		return res
	}
	add("健康检查", false, hlog...)

	// 7. 失败 → 自动回滚
	if bkDir == "" {
		sysctl("stop", unitName(cfg.ID))
		add("回滚", false, "首次部署无备份可回滚,已停止服务")
		res.Result = "failed"
		return res
	}
	rlog, ok := a.rollbackSystemd(cfg, bkDir, emit)
	res.Result = rollbackResult(rlog, ok, add)
	return res
}

func rollbackResult(logs []string, ok bool, add func(string, bool, ...string)) string {
	add("回滚 · 还原备份", ok, logs...)
	if ok {
		return "rolledback"
	}
	return "failed"
}

// rollbackSystemd 在服务已停止或部署失败后恢复旧制品与旧 unit,并尝试拉起旧服务。
func (a *agent) rollbackSystemd(cfg DeployConfig, bkDir string, emit func(Step)) ([]string, bool) {
	if bkDir == "" {
		sysctl("stop", unitName(cfg.ID))
		return []string{"首次部署无备份可回滚,已停止服务"}, false
	}
	rlog := []string{"读取 " + bkDir, "还原备份制品"}
	sysctl("stop", unitName(cfg.ID))
	if err := a.restoreArtifactFrom(cfg, bkDir); err != nil {
		return append(rlog, "还原失败: "+err.Error()), false
	}
	// 连同 unit 一起还原(env/args 等),否则旧制品会跑在本次失败部署改过的配置下。
	if bu := filepath.Join(bkDir, "unit.service"); fileExists(bu) {
		if err := copyFile(bu, unitPath(cfg.ID), 0o600); err != nil {
			return append(rlog, "还原 unit 失败: "+err.Error()), false
		}
		sysctl("daemon-reload")
		rlog = append(rlog, "还原 unit + daemon-reload")
	}
	sysctl("start", unitName(cfg.ID))
	time.Sleep(time.Second)
	var rh []string
	ok := processHealthy(cfg.Health, isActive(cfg.ID), stepOutput(&rh, "回滚 · 还原备份", emit)) // 回滚同样要确认进程真的起来,不能空健康检查直接判成功
	rlog = append(rlog, rh...)
	return rlog, ok
}

// ---------- 静态站点(软链切换)----------

// sniffArchive 按魔数(非扩展名)判断压缩格式:gzip(.tar.gz)/ zip / tar;非压缩单文件返回空。
func sniffArchive(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	head := make([]byte, 264)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	switch {
	case len(head) >= 2 && head[0] == 0x1f && head[1] == 0x8b:
		return "gzip"
	case len(head) >= 4 && head[0] == 0x50 && head[1] == 0x4b && (head[2] == 3 || head[2] == 5 || head[2] == 7):
		return "zip"
	case len(head) >= 262 && string(head[257:262]) == "ustar":
		return "tar"
	default:
		return ""
	}
}

var (
	maxEntryBytes int64 = 4 << 30 // 单文件解包上限 4GB,防 zip/tar 炸弹(var 便于测试覆写)
	maxTotalBytes int64 = 8 << 30 // 解包总字节上限 8GB,防大量小文件累积撑爆磁盘
	maxEntryCount       = 50000   // 解包条目数上限,防大量小文件撑爆 inode
	maxPathDepth        = 32      // 条目相对 dest 的路径深度上限,防超深目录树
)

// extractLimits 在一次解包过程中累积条目数/总字节,供逐条校验总量。
type extractLimits struct {
	count int
	bytes int64
}

// check 对一个待写条目做总量/数量/深度校验;超限返回错误。
func (l *extractLimits) check(rel string) error {
	l.count++
	if l.count > maxEntryCount {
		return fmt.Errorf("压缩包条目数超出上限 %d(疑似炸弹)", maxEntryCount)
	}
	if depth := strings.Count(filepath.Clean(rel), string(os.PathSeparator)) + 1; depth > maxPathDepth {
		return fmt.Errorf("压缩包路径深度超出上限 %d: %s", maxPathDepth, rel)
	}
	return nil
}

// addBytes 累加已写字节并校验总量上限。
func (l *extractLimits) addBytes(n int64) error {
	l.bytes += n
	if l.bytes > maxTotalBytes {
		return fmt.Errorf("解包总大小超出上限 %d 字节(疑似炸弹)", maxTotalBytes)
	}
	return nil
}

// safeJoin 校验压缩包条目名安全:拒绝绝对路径与 ../ 穿越,确保解析后落在 dest 内。
func safeJoin(dest, name string) (string, error) {
	if name == "" || filepath.IsAbs(name) || strings.HasPrefix(name, "/") || strings.HasPrefix(name, "\\") {
		return "", fmt.Errorf("压缩包含绝对路径: %q", name)
	}
	clean := filepath.Clean(name)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("压缩包含穿越路径: %q", name)
	}
	target := filepath.Join(dest, clean)
	if target != dest && !strings.HasPrefix(target, dest+string(os.PathSeparator)) {
		return "", fmt.Errorf("压缩包含非法路径: %q", name)
	}
	return target, nil
}

// extractArchive 用 Go 标准库安全解包到 dest:逐条校验路径在 dest 内,
// 拒绝软链接/硬链接/设备等(防 zip-slip / symlink 穿越),只接受普通文件与目录。
func extractArchive(archive, dest, format string) error {
	if err := os.MkdirAll(dest, 0755); err != nil {
		return err
	}
	lim := &extractLimits{}
	switch format {
	case "zip":
		return extractZipSafe(archive, dest, lim)
	case "gzip", "tar":
		return extractTarSafe(archive, dest, format == "gzip", lim, false)
	default:
		return fmt.Errorf("不支持的压缩格式")
	}
}

func extractTarSafe(archive, dest string, gzipped bool, lim *extractLimits, allowIntraRootSymlinks bool) error {
	cleanDest := filepath.Clean(dest)
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	var r io.Reader = f
	if gzipped {
		gz, gerr := gzip.NewReader(f)
		if gerr != nil {
			return gerr
		}
		defer gz.Close()
		r = gz
	}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("解包失败: %w", err)
		}
		target, err := safeJoin(cleanDest, h.Name)
		if err != nil {
			return err
		}
		if err := lim.check(h.Name); err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0755); err != nil {
				return err
			}
		case tar.TypeReg:
			n, werr := writeExtracted(target, tr)
			if werr != nil {
				return werr
			}
			if err := lim.addBytes(n); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if !allowIntraRootSymlinks {
				return fmt.Errorf("拒绝压缩包内的链接条目(防穿越): %s", h.Name)
			}
			if h.Linkname == "" || filepath.IsAbs(h.Linkname) || strings.HasPrefix(h.Linkname, "/") || strings.HasPrefix(h.Linkname, "\\") {
				return fmt.Errorf("拒绝越界或绝对符号链接: %s -> %s", h.Name, h.Linkname)
			}
			resolved := filepath.Clean(filepath.Join(filepath.Dir(target), h.Linkname))
			if resolved != cleanDest && !strings.HasPrefix(resolved, cleanDest+string(os.PathSeparator)) {
				return fmt.Errorf("拒绝越界符号链接: %s -> %s", h.Name, h.Linkname)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Symlink(h.Linkname, target); err != nil {
				return err
			}
		case tar.TypeLink:
			return fmt.Errorf("拒绝压缩包内的链接条目(防穿越): %s", h.Name)
		default:
			// 跳过 fifo/设备等非常规条目
		}
	}
	return nil
}

func extractZipSafe(archive, dest string, lim *extractLimits) error {
	zr, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer zr.Close()
	for _, zf := range zr.File {
		if zf.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("拒绝 zip 内的符号链接(防穿越): %s", zf.Name)
		}
		target, err := safeJoin(dest, zf.Name)
		if err != nil {
			return err
		}
		if err := lim.check(zf.Name); err != nil {
			return err
		}
		if zf.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0755); err != nil {
				return err
			}
			continue
		}
		rc, err := zf.Open()
		if err != nil {
			return err
		}
		n, werr := writeExtracted(target, rc)
		rc.Close()
		if werr != nil {
			return werr
		}
		if err := lim.addBytes(n); err != nil {
			return err
		}
	}
	return nil
}

// writeExtracted 写出一个条目并返回写入字节数;单文件超 maxEntryBytes 即报错(不静默截断)。
func writeExtracted(target string, src io.Reader) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return 0, err
	}
	out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0755)
	if err != nil {
		return 0, err
	}
	defer out.Close()
	// 多读 1 字节探测是否超限:若写满上限仍有数据,说明被截断/疑似炸弹,报错而非静默落一个残缺文件。
	n, err := io.Copy(out, io.LimitReader(src, maxEntryBytes+1))
	if err != nil {
		return n, err
	}
	if n > maxEntryBytes {
		return n, fmt.Errorf("单文件超出解包上限 %d 字节(疑似压缩炸弹或截断): %s", maxEntryBytes, filepath.Base(target))
	}
	return n, nil
}

// nonHiddenEntries 过滤掉点文件与 __MACOSX(zip 元数据),用于判断压缩包真实顶层结构。
func nonHiddenEntries(dir string) []os.DirEntry {
	all, _ := os.ReadDir(dir)
	out := all[:0]
	for _, e := range all {
		if n := e.Name(); strings.HasPrefix(n, ".") || n == "__MACOSX" {
			continue
		}
		out = append(out, e)
	}
	return out
}

// flattenSingleTopDir 智能去多余顶层目录:压缩包若只含一个顶层目录(如 myapp-v1/ 整包包裹),
// 把其内容上提一层、去掉它;若是散落文件(index.html、app.js…)则原样保留。
func flattenSingleTopDir(dir string) error {
	entries := nonHiddenEntries(dir)
	if len(entries) != 1 || !entries[0].IsDir() {
		return nil
	}
	top := filepath.Join(dir, entries[0].Name())
	children, err := os.ReadDir(top)
	if err != nil {
		return err
	}
	for _, c := range children {
		if err := os.Rename(filepath.Join(top, c.Name()), filepath.Join(dir, c.Name())); err != nil {
			return err
		}
	}
	return os.Remove(top)
}

// extractArchiveSmart 解包 + 智能去多余顶层目录。
func extractArchiveSmart(archive, dest, format string) error {
	if err := extractArchive(archive, dest, format); err != nil {
		return err
	}
	return flattenSingleTopDir(dest)
}

// switchSymlink 原子切换软链 link → target:先建临时软链再 rename 覆盖,避免出现 link 短暂消失的窗口。
// target 须为绝对路径;软链存储为相对路径(相对于 link 所在目录),而非宿主机绝对路径——
// 绝对软链在 Docker 容器内不存在该路径导致断链;相对软链在 host 与容器内都能解析
// (release 按设计就在 <BinPath>-releases 下、与软链同一被挂载目录里)。
func switchSymlink(target, link string) error {
	rel, err := filepath.Rel(filepath.Dir(link), target)
	if err != nil {
		return err
	}
	tmp := link + ".tmp"
	os.Remove(tmp)
	if err := os.Symlink(rel, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, link)
}

// resolveSymlinkTarget 将 os.Readlink 的结果(相对或绝对)解析为绝对路径。
// 空串(首次部署 BinPath 不存在,Readlink 失败)原样返回,保持「prevTarget=="" 表示无旧版本」语义;
// 相对路径相对于 link 所在目录(与 switchSymlink 写入时的 filepath.Rel 对称);
// 绝对路径(历史遗留的绝对软链)原样返回。
func resolveSymlinkTarget(link, target string) string {
	if target == "" {
		return "" // 不能落到下面的 Join:filepath.Join(dir(link), "")==dir(link),会把首次部署误判成有旧版本→回滚指回父目录
	}
	if filepath.IsAbs(target) {
		return filepath.Clean(target)
	}
	return filepath.Join(filepath.Dir(link), target)
}

func (a *agent) staticBinPathIsDeployRoot(binPath string) bool {
	return a != nil && a.cfg != nil && dirEqualsRoot(binPath, a.cfg.Paths.DeployRoots)
}

// runDeployStatic 静态站点部署:解包到带时间戳的 release 目录,原子切换软链对外暴露,失败回滚到旧 release。
// cfg.BinPath 是对外 web root 软链路径(如 /srv/apps/site/current);releases 存于 <BinPath>-releases/<ts>/。
func (a *agent) runDeployStatic(cfg DeployConfig, artifact string, emit func(Step)) DeployResult {
	res := DeployResult{Version: cfg.Version}
	add := func(name string, ok bool, logs ...string) {
		s := Step{Name: name, OK: ok, Logs: logs}
		res.Steps = append(res.Steps, s)
		emit(s)
	}

	// 1. 校验制品
	add("校验制品", true, "sha256 "+short(sha256File(artifact)), "软链 "+cfg.BinPath)
	if a.staticBinPathIsDeployRoot(cfg.BinPath) {
		add("校验目标", false, "static-nginx BinPath 不能等于 deploy_root: "+cfg.BinPath)
		res.Result = "failed"
		return res
	}
	// 软链部署要求对外路径是 Mooncell 托管的软链,或尚不存在(首次部署创建为软链)。
	// 若它已是真实目录/普通文件,原子切换(rename 软链覆盖)会被内核以 EEXIST 拒绝,报错晦涩。
	// 提前拦截给人话提示——Lstat 不跟随软链:已是软链→放行(后续重指),真实目录/文件→拒绝,不存在→放行。
	if fi, err := os.Lstat(cfg.BinPath); err == nil && fi.Mode()&os.ModeSymlink == 0 {
		kind := "普通文件"
		if fi.IsDir() {
			kind = "目录"
		}
		add("校验目标", false, fmt.Sprintf(
			"目标路径已是真实%s,软链部署要求该路径为软链或尚不存在:请改用一个不存在的新路径,或先移走/删除 %s 后再部署",
			kind, cfg.BinPath))
		res.Result = "failed"
		return res
	}

	// 2. 记录当前软链指向(用于回滚);首次部署无旧目标
	prevTarget, _ := os.Readlink(cfg.BinPath)
	prevTarget = resolveSymlinkTarget(cfg.BinPath, prevTarget) // 相对软链→绝对,供回滚 switchSymlink 使用
	if prevTarget == "" {
		add("备份当前版本", true, "首次部署,无旧 release 需记录")
	} else {
		add("备份当前版本", true, "当前指向 "+prevTarget)
	}

	// 3. 解包到新 release 目录(纳秒精度,避免同秒连续部署撞目录)
	ts := time.Now().Format("20060102_150405.000000000")
	releasesDir := cfg.BinPath + "-releases"
	newRelease := filepath.Join(releasesDir, ts)
	if err := os.MkdirAll(newRelease, 0755); err != nil {
		add("解包制品", false, err.Error())
		res.Result = "failed"
		return res
	}
	format := sniffArchive(artifact)
	if format == "" {
		os.RemoveAll(newRelease)
		add("解包制品", false, "静态站点制品须为压缩包(tar.gz / zip),收到非压缩文件")
		res.Result = "failed"
		return res
	}
	if err := extractArchiveSmart(artifact, newRelease, format); err != nil {
		os.RemoveAll(newRelease)
		add("解包制品", false, err.Error())
		res.Result = "failed"
		return res
	}
	add("解包制品", true, format+" 解包 + 智能去顶层目录 → "+newRelease)

	// 4. 原子切换软链
	if err := switchSymlink(newRelease, cfg.BinPath); err != nil {
		add("切换软链", false, err.Error())
		res.Result = "failed"
		return res
	}
	add("切换软链", true, cfg.BinPath+" → "+newRelease)

	// 5. 可选 reload 钩子(白名单动作,如 nginx-reload):失败即视为部署失败,触发回滚——
	//    reload 没成功就意味着新版本没真正生效,不能报成功。
	reloadOK := true
	if ran, log, err := runReload(cfg.ReloadCmd, cfg.ReloadArg); ran {
		reloadOK = err == nil
		add("reload", reloadOK, log)
	}

	// 6. 健康检查(reload 失败则直接进回滚,不再探活)
	var hlog []string
	if reloadOK && healthCheck(cfg.Health, stepOutput(&hlog, "健康检查", emit)) {
		add("健康检查", true, hlog...)
		// 静态站点以 release 目录作为可还原备份，同样固定滚动保留 10 份。
		a.rotateReleases(releasesDir, releaseKeepDefault)
		res.Result = "success"
		return res
	}
	if !reloadOK {
		hlog = append(hlog, "reload 失败,跳过健康检查直接回滚")
	}
	add("健康检查", false, hlog...)

	// 7. 失败 → 回滚软链
	if prevTarget == "" {
		add("回滚", false, "首次部署无旧 release 可回滚")
		res.Result = "failed"
		return res
	}
	rlog := []string{"切回 " + prevTarget}
	if err := switchSymlink(prevTarget, cfg.BinPath); err != nil {
		rlog = append(rlog, "回滚失败: "+err.Error())
		add("回滚 · 软链", false, rlog...)
		res.Result = "failed"
		return res
	}
	// 回滚的 reload 同样可能失败——失败则旧版本未确认重新生效,回滚不算成功。
	_, rloadLog, rerr := runReload(cfg.ReloadCmd, cfg.ReloadArg)
	if rloadLog != "" {
		rlog = append(rlog, rloadLog)
	}
	var rh []string
	ok := rerr == nil && healthCheck(cfg.Health, stepOutput(&rh, "回滚 · 软链", emit))
	rlog = append(rlog, rh...)
	add("回滚 · 软链", ok, rlog...)
	os.RemoveAll(newRelease) // 失效 release 清理
	if ok {
		res.Result = "rolledback"
	} else {
		res.Result = "failed"
	}
	return res
}

// rotateReleases 按份数滚动保留 release 目录;当前软链指向的目录永不删除。
func (a *agent) rotateReleases(releasesDir string, keep int) {
	if keep <= 0 {
		keep = releaseKeepDefault
	}
	entries, err := os.ReadDir(releasesDir)
	if err != nil {
		return
	}
	// 当前软链指向的 release 永不删除——即便它不是最新(如还原到旧版本后再滚动),也不能删掉正在对外服务的目录。
	binPath := strings.TrimSuffix(releasesDir, "-releases")
	current := ""
	if t, err := os.Readlink(binPath); err == nil {
		current = filepath.Base(t)
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		}
	}
	sort.Strings(dirs)
	for len(dirs) > keep {
		if dirs[0] == current {
			// 最老的恰是当前指向:跳过它,删次老的,避免误删在役 release。
			if len(dirs) == 1 {
				break
			}
			os.RemoveAll(filepath.Join(releasesDir, dirs[1]))
			dirs = append(dirs[:1], dirs[2:]...)
			continue
		}
		os.RemoveAll(filepath.Join(releasesDir, dirs[0]))
		dirs = dirs[1:]
	}
}

// ---------- Tomcat WAR(容器托管)----------

// runDeployTomcat 部署 WAR 到 Tomcat webapps:容器由运维长驻,平台只负责原子替换 WAR、
// 清旧展开目录(令容器重新展开)、可选 reload 钩子、健康检查;失败回滚 WAR。
// cfg.BinPath 是 webapps 下的 WAR 路径(如 /opt/tomcat/webapps/app.war);展开目录为同名去 .war。
// 不停容器进程(同容器内可能跑着别的应用),与进程类的 systemctl stop 不同。
func (a *agent) runDeployTomcat(cfg DeployConfig, artifact string, emit func(Step)) DeployResult {
	res := DeployResult{Version: cfg.Version}
	add := func(name string, ok bool, logs ...string) {
		s := Step{Name: name, OK: ok, Logs: logs}
		res.Steps = append(res.Steps, s)
		emit(s)
	}
	if !strings.HasSuffix(cfg.BinPath, ".war") {
		add("校验目标", false, "tomcat-war BinPath 必须以 .war 结尾: "+cfg.BinPath)
		res.Result = "failed"
		return res
	}
	exploded := strings.TrimSuffix(cfg.BinPath, ".war") // 容器展开目录
	if exploded == cfg.BinPath || dirEqualsRoot(exploded, a.cfg.Paths.DeployRoots) || !withinRoots(exploded, a.cfg.Paths.DeployRoots) {
		add("校验目标", false, "tomcat-war 展开目录非法(越界或等于 deploy_root): "+exploded)
		res.Result = "failed"
		return res
	}

	// 1. 校验制品
	add("校验制品", true, "sha256 "+short(sha256File(artifact)), "WAR "+cfg.BinPath)

	// 2. 备份当前 WAR(单文件)
	bkDir, err := a.backupCurrent(cfg, false)
	if err != nil {
		add("备份当前版本", false, err.Error())
		res.Result = "failed"
		return res
	}
	if bkDir == "" {
		add("备份当前版本", true, "首次部署,无当前 WAR 需备份")
	} else {
		add("备份当前版本", true, "备份 → "+bkDir+" · 滚动保留 "+fmt.Sprint(cfg.BackupKeep)+" 份")
	}

	// 3. 原子替换 WAR + 清旧展开目录(令容器重新展开为新版本)
	os.MkdirAll(filepath.Dir(cfg.BinPath), 0755)
	if err := atomicReplace(artifact, cfg.BinPath); err != nil {
		add("替换 WAR", false, err.Error())
		res.Result = "failed"
		return res
	}
	if exploded != cfg.BinPath {
		os.RemoveAll(exploded)
	}
	add("替换 WAR", true, "原子替换 "+cfg.BinPath, "清理展开目录 "+exploded)

	// 4. 可选 reload 钩子(白名单动作,如 tomcat-restart / nginx-reload):失败即视为部署失败,回滚 WAR。
	reloadOK := true
	if ran, log, err := runReload(cfg.ReloadCmd, cfg.ReloadArg); ran {
		reloadOK = err == nil
		add("reload", reloadOK, log)
	}

	// 5. 健康检查(容器重部署需时间,沿用重试;reload 失败则直接进回滚)
	var hlog []string
	if reloadOK && healthCheck(cfg.Health, stepOutput(&hlog, "健康检查", emit)) {
		add("健康检查", true, hlog...)
		_ = writeVersion(cfg.BinPath, cfg.Version)
		res.Result = "success"
		return res
	}
	if !reloadOK {
		hlog = append(hlog, "reload 失败,跳过健康检查直接回滚")
	}
	add("健康检查", false, hlog...)

	// 6. 失败 → 回滚 WAR
	if bkDir == "" {
		add("回滚", false, "首次部署无备份可回滚")
		res.Result = "failed"
		return res
	}
	rlog := []string{"读取 " + bkDir, "还原备份 WAR(原子替换)"}
	if err := atomicReplace(filepath.Join(bkDir, "app"), cfg.BinPath); err != nil {
		rlog = append(rlog, "还原失败: "+err.Error())
		add("回滚 · 还原 WAR", false, rlog...)
		res.Result = "failed"
		return res
	}
	if exploded != cfg.BinPath {
		os.RemoveAll(exploded)
	}
	_, rloadLog, rerr := runReload(cfg.ReloadCmd, cfg.ReloadArg)
	if rloadLog != "" {
		rlog = append(rlog, rloadLog)
	}
	var rh []string
	ok := rerr == nil && healthCheck(cfg.Health, stepOutput(&rh, "回滚 · 还原 WAR", emit))
	rlog = append(rlog, rh...)
	add("回滚 · 还原 WAR", ok, rlog...)
	if ok {
		res.Result = "rolledback"
	} else {
		res.Result = "failed"
	}
	return res
}

// ---------- TongWeb WAR(容器自动部署)----------

// validateTongWebConfig 固化 TongWeb 的边界:目标是 deployment 下的完整 WAR 路径，Runner 只表达
// 容器托管，不允许夹带 reload；部署成功必须由 HTTP 健康检查确认，不能仅凭复制成功判成功。
func validateTongWebConfig(cfg DeployConfig) error {
	if cfg.Runner != "tongweb" {
		return fmt.Errorf("TongWeb WAR 的 runner 必须为 tongweb")
	}
	if !filepath.IsAbs(cfg.BinPath) {
		return fmt.Errorf("TongWeb WAR 目标路径必须是绝对路径")
	}
	if !strings.EqualFold(filepath.Ext(cfg.BinPath), ".war") {
		return fmt.Errorf("TongWeb WAR 目标路径必须包含 .war 文件名")
	}
	if strings.TrimSpace(cfg.ReloadCmd) != "" || strings.TrimSpace(cfg.ReloadArg) != "" {
		return fmt.Errorf("TongWeb 自动部署不允许配置 reload/restart 动作")
	}
	if fi, err := os.Lstat(cfg.BinPath); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("TongWeb WAR 目标文件不能是符号链接")
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("TongWeb WAR 目标已存在但不是普通文件")
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("检查 TongWeb WAR 目标失败: %w", err)
	}
	h := strings.TrimSpace(cfg.Health)
	u, err := url.ParseRequestURI(h)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("TongWeb WAR 必须配置有效的 http(s) 健康检查 URL")
	}
	if u.User != nil {
		return fmt.Errorf("TongWeb 健康检查 URL 不允许包含用户名或密码")
	}
	return nil
}

// validateWAR 完整读取 ZIP/WAR 条目以校验结构、CRC、路径与展开规模。Mooncell 不自行展开 WAR，
// 但仍需在交给 TongWeb 前拦截损坏包、zip-slip、符号链接和明显压缩炸弹。
func validateWAR(path string) error {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return fmt.Errorf("WAR 不是有效 ZIP: %w", err)
	}
	defer zr.Close()
	lim := &extractLimits{}
	files := 0
	seen := make(map[string]struct{}, len(zr.File))
	for _, zf := range zr.File {
		name := zf.Name
		if name == "" {
			return fmt.Errorf("WAR 含空条目名")
		}
		if strings.Contains(zf.Name, "\\") {
			return fmt.Errorf("WAR 条目路径含反斜杠: %s", zf.Name)
		}
		trimmed := strings.TrimSuffix(name, "/")
		for _, component := range strings.Split(trimmed, "/") {
			if component == "" || component == "." || component == ".." {
				return fmt.Errorf("WAR 条目路径含非法分段: %s", name)
			}
		}
		cleanName := strings.TrimSuffix(pathpkg.Clean(name), "/")
		if _, ok := seen[cleanName]; ok {
			return fmt.Errorf("WAR 含重复条目路径: %s", name)
		}
		seen[cleanName] = struct{}{}
		if zf.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("WAR 内含符号链接: %s", zf.Name)
		}
		if !zf.FileInfo().IsDir() && !zf.Mode().IsRegular() {
			return fmt.Errorf("WAR 内含不支持的特殊文件: %s", zf.Name)
		}
		if _, err := safeJoin("/war", zf.Name); err != nil {
			return err
		}
		if err := lim.check(zf.Name); err != nil {
			return err
		}
		if zf.FileInfo().IsDir() {
			continue
		}
		files++
		if zf.UncompressedSize64 > uint64(maxEntryBytes) {
			return fmt.Errorf("WAR 单文件展开大小超出上限 %d 字节: %s", maxEntryBytes, zf.Name)
		}
		if err := lim.addBytes(int64(zf.UncompressedSize64)); err != nil {
			return err
		}
		rc, err := zf.Open()
		if err != nil {
			return fmt.Errorf("读取 WAR 条目失败 %s: %w", zf.Name, err)
		}
		n, readErr := io.Copy(io.Discard, io.LimitReader(rc, maxEntryBytes+1))
		closeErr := rc.Close()
		if readErr != nil {
			return fmt.Errorf("WAR 条目校验失败 %s: %w", zf.Name, readErr)
		}
		if closeErr != nil {
			return fmt.Errorf("关闭 WAR 条目失败 %s: %w", zf.Name, closeErr)
		}
		if n > maxEntryBytes || uint64(n) != zf.UncompressedSize64 {
			return fmt.Errorf("WAR 条目大小不一致: %s", zf.Name)
		}
	}
	if files == 0 {
		return fmt.Errorf("WAR 不含任何文件")
	}
	return nil
}

// ensureTongWebTargetStillMatchesBackup 关闭“备份完成 → 替换新 WAR”之间的外部写入窗口。
// 有备份时当前目标必须仍与备份字节一致；首次部署时目标必须仍不存在。
func ensureTongWebTargetStillMatchesBackup(target, backupDir string) error {
	if backupDir == "" {
		if _, err := os.Lstat(target); err == nil {
			return fmt.Errorf("首次部署备份后目标 WAR 被外部创建,拒绝覆盖")
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("复核首次部署目标失败: %w", err)
		}
		return nil
	}
	backupSHA := sha256File(filepath.Join(backupDir, "app"))
	actualSHA := sha256File(target)
	if backupSHA == "" || !strings.EqualFold(actualSHA, backupSHA) {
		return fmt.Errorf("备份后目标 WAR 已被外部改写(备份 %s 当前 %s),拒绝覆盖", short(backupSHA), short(actualSHA))
	}
	return nil
}

// runDeployTongWeb 把一个应用的 WAR 原子替换到 TongWeb deployment 目录。TongWeb 进程由运维
// 长驻并自动监听目录，Mooncell 不启停共享容器、不删除展开目录；复制后约等待 180 秒探活。
// 前端和后端作为两个独立应用分别调用本流水线，各自拥有版本、备份和回滚记录。
func (a *agent) runDeployTongWeb(cfg DeployConfig, artifact string, emit func(Step)) DeployResult {
	res := DeployResult{Version: cfg.Version}
	add := func(name string, ok bool, logs ...string) {
		s := Step{Name: name, OK: ok, Logs: logs}
		res.Steps = append(res.Steps, s)
		emit(s)
	}

	if err := validateTongWebConfig(cfg); err != nil {
		add("校验配置", false, err.Error())
		res.Result = "failed"
		return res
	}
	cfg.Health = strings.TrimSpace(cfg.Health)
	if err := validateWAR(artifact); err != nil {
		add("校验 WAR", false, err.Error())
		res.Result = "failed"
		return res
	}
	artifactSHA := sha256File(artifact)
	add("校验 WAR", true, "sha256 "+short(artifactSHA), "结构与 CRC 校验通过", "目标 "+cfg.BinPath)

	oldVersion := currentVersion(cfg.BinPath)
	bkDir, err := a.backupCurrent(cfg, false)
	if err != nil {
		add("备份当前版本", false, err.Error())
		res.Result = "failed"
		return res
	}
	if bkDir == "" {
		add("备份当前版本", true, "首次部署,无当前 WAR 需备份")
	} else {
		add("备份当前版本", true, "备份 → "+bkDir+" · 滚动保留 "+fmt.Sprint(cfg.BackupKeep)+" 份")
	}
	if err := ensureTongWebTargetStillMatchesBackup(cfg.BinPath, bkDir); err != nil {
		add("复核目标 WAR", false, err.Error())
		res.Result = "failed"
		return res
	}

	if err := atomicReplacePreserve(artifact, cfg.BinPath, 0644); err != nil {
		add("替换 WAR", false, err.Error())
		res.Result = "failed"
		return res
	}
	add("替换 WAR", true, "原子替换 "+cfg.BinPath, "等待 TongWeb 自动发现并部署(不重启共享容器)")

	var hlog []string
	if tongwebHealthCheck(cfg.Health, stepOutput(&hlog, "健康检查", emit)) {
		add("健康检查", true, hlog...)
		if actual := sha256File(cfg.BinPath); !strings.EqualFold(actual, artifactSHA) {
			add("确认目标 WAR", false, "健康检查后目标 WAR 已被并发改写(期望 "+short(artifactSHA)+" 实得 "+short(actual)+"),停止自动回滚以免覆盖外部版本")
			res.Result = "failed"
			return res
		}
		if err := writeVersion(cfg.BinPath, cfg.Version); err == nil {
			res.Result = "success"
			return res
		} else {
			add("记录版本", false, err.Error()+";将回滚,避免在役版本与平台记录不一致")
		}
	} else {
		add("健康检查", false, hlog...)
	}

	// 健康检查可能持续数分钟。期间若运维或另一个部署器替换/删除了目标 WAR，
	// Mooncell 不能再按自己的旧备份回滚，否则会覆盖不属于本次事务的外部版本。
	if actual := sha256File(cfg.BinPath); !strings.EqualFold(actual, artifactSHA) {
		add("回滚 · 保护并发版本", false, "目标 WAR 已被并发改写或移除(期望 "+short(artifactSHA)+" 实得 "+short(actual)+"),拒绝自动覆盖外部版本")
		res.Result = "failed"
		return res
	}

	if bkDir == "" {
		warErr := os.Remove(cfg.BinPath)
		verErr := os.Remove(verSidecar(cfg.BinPath))
		if warErr != nil && !os.IsNotExist(warErr) {
			add("回滚 · 移除首次部署 WAR", false, warErr.Error())
		} else if verErr != nil && !os.IsNotExist(verErr) {
			add("回滚 · 移除首次部署 WAR", false, "WAR 已移除,但清理版本标记失败: "+verErr.Error())
		} else {
			add("回滚 · 移除首次部署 WAR", true, "无旧版本可还原,已移除未通过探活的新 WAR")
		}
		res.Result = "failed"
		return res
	}

	backupWAR := filepath.Join(bkDir, "app")
	backupSHA := sha256File(backupWAR)
	rlogs := []string{"读取 " + bkDir, "原子还原备份 WAR", "等待 TongWeb 自动重新部署旧版本"}
	if err := atomicReplacePreserve(backupWAR, cfg.BinPath, 0644); err != nil {
		rlogs = append(rlogs, "还原失败: "+err.Error())
		add("回滚 · 还原 WAR", false, rlogs...)
		res.Result = "failed"
		return res
	}
	var rh []string
	ok := tongwebHealthCheck(cfg.Health, stepOutput(&rh, "回滚 · 还原 WAR", emit))
	rlogs = append(rlogs, rh...)
	if ok {
		if actual := sha256File(cfg.BinPath); !strings.EqualFold(actual, backupSHA) {
			ok = false
			rlogs = append(rlogs, "回滚探活期间目标 WAR 已被并发改写(期望 "+short(backupSHA)+" 实得 "+short(actual)+"),不覆盖外部版本标记")
		} else if err := writeVersion(cfg.BinPath, oldVersion); err != nil {
			ok = false
			rlogs = append(rlogs, "恢复旧版本标记失败: "+err.Error())
		}
	}
	add("回滚 · 还原 WAR", ok, rlogs...)
	if ok {
		res.Result = "rolledback"
	} else {
		res.Result = "failed"
	}
	return res
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// checkNativeBinary 对原生二进制制品做轻量"符合条件"校验:
//   - 若是 ELF:e_machine 须与本机架构一致(防"为别的架构/平台编译"——最常见的部署事故);
//   - 若是 Mach-O(macOS)/PE(Windows)可执行:给出清晰的跨平台错误;
//   - 脚本(shebang)/未知格式:放行,交给 systemd/pm2 启动 + 健康检查兜底。
//
// 返回错误信息(空串=通过)。不限定 Go——Rust/C++/Zig 等为目标机编译的静态/自包含二进制同样适用。
func checkNativeBinary(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return "" // 打不开交给后续步骤报错
	}
	defer f.Close()
	head := make([]byte, 20)
	n, _ := io.ReadFull(f, head)
	if n < 4 {
		return ""
	}
	isELF := head[0] == 0x7f && head[1] == 'E' && head[2] == 'L' && head[3] == 'F'
	be := uint32(head[0])<<24 | uint32(head[1])<<16 | uint32(head[2])<<8 | uint32(head[3])
	isMachO := be == 0xFEEDFACE || be == 0xFEEDFACF || be == 0xCFFAEDFE
	isPE := head[0] == 'M' && head[1] == 'Z'

	// 目标机(agent 本机)期望的原生可执行格式:linux=ELF、darwin=Mach-O、windows=PE。
	// 跨格式直接报错;ELF 额外校验 e_machine 与本机架构一致。Mooncell 生产即 linux,linux 分支与历史行为一致。
	switch runtime.GOOS {
	case "linux":
		if isMachO {
			return "这是 macOS 可执行文件(Mach-O),需为目标机(linux)编译"
		}
		if isPE {
			return "这是 Windows 可执行文件(PE),需为目标机(linux)编译"
		}
		if isELF {
			return checkELFArch(head, n)
		}
	case "darwin":
		if isELF {
			return "这是 Linux 可执行文件(ELF),需为目标机(macOS)编译"
		}
		if isPE {
			return "这是 Windows 可执行文件(PE),需为目标机(macOS)编译"
		}
	case "windows":
		if isELF {
			return "这是 Linux 可执行文件(ELF),需为目标机(windows)编译"
		}
		if isMachO {
			return "这是 macOS 可执行文件(Mach-O),需为目标机(windows)编译"
		}
	}
	return "" // 原生格式 / 脚本 / 未知:放行
}

// checkELFArch 校验 ELF 的 e_machine 与本机 GOARCH 一致(偏移 18,字节序由 EI_DATA 偏移5决定:1=小端 2=大端)。
func checkELFArch(head []byte, n int) string {
	if n < 20 {
		return ""
	}
	var machine uint16
	if head[5] == 2 {
		machine = uint16(head[18])<<8 | uint16(head[19])
	} else {
		machine = uint16(head[19])<<8 | uint16(head[18])
	}
	want := map[string]uint16{"amd64": 0x3E, "arm64": 0xB7, "386": 0x03, "arm": 0x28}[runtime.GOARCH]
	if want != 0 && machine != want {
		return fmt.Sprintf("二进制架构与目标机不匹配(目标机 %s/%s),请为目标机架构重新编译", runtime.GOOS, runtime.GOARCH)
	}
	return ""
}

// isHex64 校验是否为 64 位十六进制(sha256 文本形态)。
func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func short(s string) string {
	if len(s) > 12 {
		return s[:12] + "…"
	}
	return s
}
