package agentapp

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func makeTestWAR(t *testing.T, path, version string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range map[string]string{
		"WEB-INF/web.xml": "<web-app/>",
		"version.txt":     version,
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func makeWARWithEntries(t *testing.T, warPath string, names ...string) {
	t.Helper()
	f, err := os.Create(warPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, name := range names {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, "x"); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func readTestWARVersion(path string) (string, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return "", err
	}
	defer zr.Close()
	for _, zf := range zr.File {
		if zf.Name != "version.txt" {
			continue
		}
		r, err := zf.Open()
		if err != nil {
			return "", err
		}
		b, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
	return "", fmt.Errorf("WAR 中缺少 version.txt")
}

func testWARVersion(t *testing.T, path string) string {
	t.Helper()
	v, err := readTestWARVersion(path)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// execStart:native-binary / python(venv 解释器)的命令生成。
func TestExecStart(t *testing.T) {
	// native-binary:直跑二进制 + 启动参数
	got, err := execStart(DeployConfig{Type: "native-binary", BinPath: "/srv/apps/x/app", Args: "--port 80"})
	if err != nil || got != "/srv/apps/x/app --port 80" {
		t.Fatalf("native-binary execStart = %q, err=%v", got, err)
	}
	// python:指定 venv 解释器时用之,不查 PATH
	got, err = execStart(DeployConfig{Type: "python", Interpreter: "/srv/apps/x/venv/bin/python", BinPath: "/srv/apps/x/app.py"})
	if err != nil || got != "/srv/apps/x/venv/bin/python /srv/apps/x/app.py" {
		t.Fatalf("python venv execStart = %q, err=%v", got, err)
	}
	// node:指定 node 路径时用之
	got, err = execStart(DeployConfig{Type: "node", Interpreter: "/usr/local/bin/node", BinPath: "/srv/apps/x/server.js"})
	if err != nil || got != "/usr/local/bin/node /srv/apps/x/server.js" {
		t.Fatalf("node execStart = %q, err=%v", got, err)
	}
}

func TestProcStatsAggregatesPM2Instances(t *testing.T) {
	dir := t.TempDir()
	fixture := `#!/bin/sh
[ "$*" = '-o %cpu=,rss= -p 41,42' ] || exit 1
printf '4.5 1024\n0.8 2048\n'
`
	if err := os.WriteFile(filepath.Join(dir, "ps"), []byte(fixture), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if cpu, _, mem := procStats("41\n0\n42\n"); cpu != "5.3%" || mem != "3 MB" {
		t.Fatalf("PM2 metrics: cpu=%q mem=%q", cpu, mem)
	}
	if cpu, _, mem := procStats("41, 42"); cpu != "5.3%" || mem != "3 MB" {
		t.Fatalf("normalized PM2 metrics: cpu=%q mem=%q", cpu, mem)
	}
}

func TestFormatHostCPU(t *testing.T) {
	for _, tc := range []struct {
		processPercent float64
		logicalCPUs    int
		want           string
	}{
		{200, 4, "50.0%"},
		{5.3, 4, "1.3%"},
		{450, 4, "100.0%"},
		{0, 8, "0.0%"},
		{150, 0, ""},
	} {
		if got := formatHostCPU(tc.processPercent, tc.logicalCPUs); got != tc.want {
			t.Errorf("CPU %.1f%% on %d logical CPUs: got %q, want %q", tc.processPercent, tc.logicalCPUs, got, tc.want)
		}
	}
}

func TestStablePM2PIDsRejectsChangingProcesses(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("PM2_FIXTURE_SEEN", filepath.Join(dir, "seen"))
	bin := filepath.Join(dir, "pm2")
	script := `#!/bin/sh
if [ -f "$PM2_FIXTURE_SEEN" ]; then
  printf '0\n'
else
  : > "$PM2_FIXTURE_SEEN"
  printf '41\n'
fi
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if pids := stablePM2PIDs("deploy-app", 3, time.Millisecond, time.Millisecond); pids != "" {
		t.Fatalf("a PID that disappears after one sample was accepted: %q", pids)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '42\\n0\\n41\\n42\\n'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if pids := stablePM2PIDs("deploy-app", 1, time.Millisecond, time.Millisecond); pids != "41, 42" {
		t.Fatalf("expected normalized stable PID set, got %q", pids)
	}
}

// writePm2Eco:各类型 interpreter 正确(python 吃 venv)。
func TestWritePm2Eco(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		cfg        DeployConfig
		wantInterp string
	}{
		{DeployConfig{Type: "native-binary", BinPath: filepath.Join(dir, "a")}, "none"},
		{DeployConfig{Type: "python", BinPath: filepath.Join(dir, "b"), Interpreter: "/venv/bin/python"}, "/venv/bin/python"},
		{DeployConfig{Type: "python", BinPath: filepath.Join(dir, "c")}, "python3"},
		{DeployConfig{Type: "java-jar", BinPath: filepath.Join(dir, "d")}, "java"},
		{DeployConfig{Type: "node", BinPath: filepath.Join(dir, "e"), Interpreter: "/usr/local/bin/node"}, "/usr/local/bin/node"},
		{DeployConfig{Type: "node", BinPath: filepath.Join(dir, "f")}, "node"},
	}
	for _, c := range cases {
		path, err := writePm2Eco(c.cfg)
		if err != nil {
			t.Fatalf("writePm2Eco err: %v", err)
		}
		var eco struct {
			Apps []map[string]any `json:"apps"`
		}
		b, _ := os.ReadFile(path)
		json.Unmarshal(b, &eco)
		if got := eco.Apps[0]["interpreter"]; got != c.wantInterp {
			t.Errorf("type=%s interpreter = %v, want %v", c.cfg.Type, got, c.wantInterp)
		}
	}
}

// pm2 接管模式:配置带 pm2Name 即接管,进程名用用户指定的已有名;留空则用 Mooncell 托管名 deploy-<id>。
func TestPm2ProcNameAndAdopt(t *testing.T) {
	managed := DeployConfig{ID: "app1"}
	if pm2Adopt(managed) {
		t.Error("无 pm2Name 不应判为接管模式")
	}
	if got := pm2ProcName(managed); got != unitName("app1") {
		t.Errorf("托管模式进程名应为 %q, got %q", unitName("app1"), got)
	}
	adopt := DeployConfig{ID: "app1", Pm2Name: "  my-proc  "}
	if !pm2Adopt(adopt) {
		t.Error("有 pm2Name 应判为接管模式")
	}
	if got := pm2ProcName(adopt); got != "my-proc" {
		t.Errorf("接管模式进程名应为用户指定(trim 后)my-proc, got %q", got)
	}
}

// 接管模式:从 pm2 jlist 按进程名/数字 id 解析部署目标。非 java 用 pm_exec_path;
// java-jar 必须解析出 .jar(pm_exec_path 是 java 解释器时从 args 取),绝不返回 java 二进制。
func TestParsePm2DeployTarget(t *testing.T) {
	jlist := `[
		{"name":"web","pm_id":0,"pm2_env":{"pm_exec_path":"/srv/apps/web/server.js"}},
		{"name":"gw","pm_id":3,"pm2_env":{"pm_exec_path":"/home/app/gateway"}},
		{"name":"noPath","pm_id":4,"pm2_env":{"pm_exec_path":""}}
	]`
	// 非 java:pm_exec_path 即目标(脚本/二进制)。
	if p, err := parsePm2DeployTarget(jlist, "gw", "native-binary"); err != nil || p != "/home/app/gateway" {
		t.Fatalf("native 按名取目标失败: %q err=%v", p, err)
	}
	if p, err := parsePm2DeployTarget(jlist, "0", "node"); err != nil || p != "/srv/apps/web/server.js" {
		t.Fatalf("node 按数字 id 取目标失败: %q err=%v", p, err)
	}
	if _, err := parsePm2DeployTarget(jlist, "ghost", "node"); err == nil {
		t.Fatal("找不到进程应报错")
	}
	if _, err := parsePm2DeployTarget(jlist, "noPath", "node"); err == nil {
		t.Fatal("无 pm_exec_path 应报错")
	}
	if _, err := parsePm2DeployTarget("not-json", "x", "node"); err == nil {
		t.Fatal("非法 JSON 应报错")
	}

	// java-jar 核心回归:`pm2 start <java> -- -jar nlq.jar` → pm_exec_path 是 java,目标必须是 args 里的 jar。
	javaList := `[
		{"name":"nlq","pm_id":1,"pm2_env":{"pm_exec_path":"/home/apps/jdk/bin/java","args":["-jar","/home/apps/nlq2/nlq.jar"]}},
		{"name":"nlq-i","pm_id":2,"pm2_env":{"pm_exec_path":"/home/apps/nlq2/nlq.jar","args":[]}},
		{"name":"nlq-bad","pm_id":3,"pm2_env":{"pm_exec_path":"/home/apps/jdk/bin/java","args":["-Xmx512m"]}},
		{"name":"nlq-str","pm_id":4,"pm2_env":{"pm_exec_path":"/home/apps/jdk/bin/java","args":"-jar /home/apps/nlq2/nlq.jar"}}
	]`
	if p, err := parsePm2DeployTarget(javaList, "nlq", "java-jar"); err != nil || p != "/home/apps/nlq2/nlq.jar" {
		t.Fatalf("java 接管:应取 args 里的 jar 而非 java 解释器,得 %q err=%v", p, err)
	}
	if p, err := parsePm2DeployTarget(javaList, "nlq-i", "java-jar"); err != nil || p != "/home/apps/nlq2/nlq.jar" {
		t.Fatalf("java(--interpreter java 启动):pm_exec_path 即 jar,得 %q err=%v", p, err)
	}
	if p, err := parsePm2DeployTarget(javaList, "nlq-str", "java-jar"); err != nil || p != "/home/apps/nlq2/nlq.jar" {
		t.Fatalf("java args 为字符串形态也应解析出 jar,得 %q err=%v", p, err)
	}
	// pm_exec_path 是 java 且 args 无 jar:必须报错而非返回 java(否则会覆盖 JDK)。
	if p, err := parsePm2DeployTarget(javaList, "nlq-bad", "java-jar"); err == nil {
		t.Fatalf("java 无法定位 jar 时必须报错,却返回了 %q", p)
	}
}

// java-jar 的 JVM 参数必须排在 -jar 之前(否则 pm2 下 `java -jar -Xmx app.jar` 起不来)。
func TestWritePm2EcoJavaArgsOrder(t *testing.T) {
	dir := t.TempDir()
	read := func(cfg DeployConfig) string {
		path, err := writePm2Eco(cfg)
		if err != nil {
			t.Fatalf("writePm2Eco err: %v", err)
		}
		var eco struct {
			Apps []map[string]any `json:"apps"`
		}
		b, _ := os.ReadFile(path)
		json.Unmarshal(b, &eco)
		s, _ := eco.Apps[0]["interpreter_args"].(string)
		return s
	}
	if got := read(DeployConfig{Type: "java-jar", BinPath: filepath.Join(dir, "a"), JvmArgs: "-Xmx512m -Dfoo=bar"}); got != "-Xmx512m -Dfoo=bar -jar" {
		t.Errorf("interpreter_args = %q, want JVM 参数在 -jar 之前", got)
	}
	if got := read(DeployConfig{Type: "java-jar", BinPath: filepath.Join(dir, "b")}); got != "-jar" {
		t.Errorf("无 JVM 参数时 interpreter_args = %q, want \"-jar\"", got)
	}
}

// runReload:白名单外动作必须被拒绝且不执行;空动作跳过;需参数动作必须严格校验容器名。
func TestRunReloadWhitelist(t *testing.T) {
	if ran, _, err := runReload("", ""); ran || err != nil {
		t.Fatalf("空动作应跳过: ran=%v err=%v", ran, err)
	}
	// 任意 shell 串(注入意图)必须被白名单拒绝,而不是当 sh -c 执行
	ran, _, err := runReload("rm -rf / ; curl evil", "")
	if !ran || err == nil || !strings.Contains(err.Error(), "disallowed") {
		t.Fatalf("白名单外动作应被拒绝: ran=%v err=%v", ran, err)
	}
	// 白名单内动作名应被识别(实际 exec 可能因环境无 nginx 失败,这里只验“被允许而非拒绝”)
	if _, _, err := runReload("nginx-reload", ""); err != nil && strings.Contains(err.Error(), "disallowed") {
		t.Fatalf("白名单内动作不应被判为 disallowed")
	}
	// nginx-docker-restart:容器名非法(含注入字符)必须被拒绝,不进入 exec
	for _, bad := range []string{"", "ng inx", "n;rm", "-evil", "a/b", "c$d"} {
		if _, _, err := runReload("nginx-docker-restart", bad); err == nil || !strings.Contains(err.Error(), "invalid container name") {
			t.Fatalf("非法容器名 %q 应被拒绝, got err=%v", bad, err)
		}
	}
	// 合法容器名应被允许(exec 可能因无 docker 失败,只验非 invalid/disallowed)
	if _, _, err := runReload("nginx-docker-restart", "nginx_proxy-1.0"); err != nil &&
		(strings.Contains(err.Error(), "invalid container name") || strings.Contains(err.Error(), "disallowed")) {
		t.Fatalf("合法容器名不应被判为非法: err=%v", err)
	}
}

// processHealthy:未配置 HTTP 健康检查时,进程未存活必须判失败(杜绝启动失败被判成功)。
func TestProcessHealthyGate(t *testing.T) {
	var logs []string
	if processHealthy("", false, stepOutput(&logs, "", nil)) {
		t.Fatal("无健康检查 + 进程未存活,应判失败")
	}
	logs = nil
	if !processHealthy("", true, stepOutput(&logs, "", nil)) {
		t.Fatal("无健康检查 + 进程存活,应判通过")
	}
}

func TestProcessHealthyRequiresManagedProcessEvenWithHealth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	var logs []string
	if processHealthy(srv.URL, false, stepOutput(&logs, "", nil)) {
		t.Fatal("HTTP health 通过但托管进程未运行,仍应判失败")
	}
	logs = nil
	if !processHealthy(srv.URL, true, stepOutput(&logs, "", nil)) {
		t.Fatal("托管进程运行且 HTTP health 通过,应判成功")
	}
}

func TestValidateWARRejectsInvalidAndTraversal(t *testing.T) {
	dir := t.TempDir()
	valid := filepath.Join(dir, "valid.war")
	makeTestWAR(t, valid, "v1")
	if err := validateWAR(valid); err != nil {
		t.Fatalf("合法 WAR 应通过: %v", err)
	}

	invalid := filepath.Join(dir, "invalid.war")
	os.WriteFile(invalid, []byte("not-a-zip"), 0644)
	if err := validateWAR(invalid); err == nil || !strings.Contains(err.Error(), "有效 ZIP") {
		t.Fatalf("非 ZIP 应被拒绝,got %v", err)
	}

	traversal := filepath.Join(dir, "traversal.war")
	f, err := os.Create(traversal)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("../evil.class")
	w.Write([]byte("x"))
	zw.Close()
	f.Close()
	if err := validateWAR(traversal); err == nil || (!strings.Contains(err.Error(), "穿越") && !strings.Contains(err.Error(), "非法分段")) {
		t.Fatalf("含穿越路径的 WAR 应被拒绝,got %v", err)
	}

	internalTraversal := filepath.Join(dir, "internal-traversal.war")
	makeWARWithEntries(t, internalTraversal, "WEB-INF/../evil.class")
	if err := validateWAR(internalTraversal); err == nil || !strings.Contains(err.Error(), "非法分段") {
		t.Fatalf("含内部 .. 分段的 WAR 应被拒绝,got %v", err)
	}

	duplicate := filepath.Join(dir, "duplicate.war")
	makeWARWithEntries(t, duplicate, "WEB-INF/web.xml", "WEB-INF/web.xml")
	if err := validateWAR(duplicate); err == nil || !strings.Contains(err.Error(), "重复条目") {
		t.Fatalf("含重复路径的 WAR 应被拒绝,got %v", err)
	}

	symlinkWAR := filepath.Join(dir, "symlink.war")
	f, err = os.Create(symlinkWAR)
	if err != nil {
		t.Fatal(err)
	}
	zw = zip.NewWriter(f)
	header := &zip.FileHeader{Name: "WEB-INF/link"}
	header.SetMode(os.ModeSymlink | 0777)
	w, err = zw.CreateHeader(header)
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte("../../outside"))
	zw.Close()
	f.Close()
	if err := validateWAR(symlinkWAR); err == nil || !strings.Contains(err.Error(), "符号链接") {
		t.Fatalf("含符号链接的 WAR 应被拒绝,got %v", err)
	}
}

func TestValidateTongWebConfigRejectsInvalidHealthURL(t *testing.T) {
	base := DeployConfig{Type: "tongweb-war", Runner: "tongweb", BinPath: "/opt/TongWeb/deployment/app.war", Health: "http://127.0.0.1/app"}
	if err := validateTongWebConfig(base); err != nil {
		t.Fatalf("合法 TongWeb 配置应通过: %v", err)
	}
	for _, health := range []string{"http:///health", "http://user:pass@127.0.0.1/app", "ftp://127.0.0.1/app"} {
		cfg := base
		cfg.Health = health
		if err := validateTongWebConfig(cfg); err == nil {
			t.Errorf("非法健康检查 URL 应拒绝: %q", health)
		}
	}
}

func TestValidateTongWebConfigRejectsUnsafeExistingTarget(t *testing.T) {
	dir := t.TempDir()
	realTarget := filepath.Join(dir, "real.war")
	makeTestWAR(t, realTarget, "old")
	linkTarget := filepath.Join(dir, "link.war")
	if err := os.Symlink(realTarget, linkTarget); err != nil {
		t.Fatal(err)
	}
	base := DeployConfig{Type: "tongweb-war", Runner: "tongweb", Health: "http://127.0.0.1/health"}
	base.BinPath = linkTarget
	if err := validateTongWebConfig(base); err == nil || !strings.Contains(err.Error(), "符号链接") {
		t.Fatalf("现有符号链接目标必须在备份前拒绝,got %v", err)
	}
	directoryTarget := filepath.Join(dir, "directory.war")
	if err := os.Mkdir(directoryTarget, 0755); err != nil {
		t.Fatal(err)
	}
	base.BinPath = directoryTarget
	if err := validateTongWebConfig(base); err == nil || !strings.Contains(err.Error(), "普通文件") {
		t.Fatalf("现有目录目标必须在备份前拒绝,got %v", err)
	}
}

func TestWriteVersionDoesNotFollowSymlink(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "app.war")
	outside := filepath.Join(dir, "outside-secret")
	if err := os.WriteFile(outside, []byte("do-not-touch"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, verSidecar(binPath)); err != nil {
		t.Fatal(err)
	}
	if got := currentVersion(binPath); got != "" {
		t.Fatalf("currentVersion 不得跟随旁车软链读取外部文件,got %q", got)
	}
	if err := writeVersion(binPath, "v1"); err != nil {
		t.Fatalf("原子替换版本旁车失败: %v", err)
	}
	if body, _ := os.ReadFile(outside); string(body) != "do-not-touch" {
		t.Fatalf("版本写入不得覆盖软链外部目标,got %q", body)
	}
	if fi, err := os.Lstat(verSidecar(binPath)); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("版本旁车应成为普通文件,fi=%v err=%v", fi, err)
	}
	if got := currentVersion(binPath); got != "v1" {
		t.Fatalf("版本旁车=%q,want v1", got)
	}
}

func TestBackupCurrentDoesNotTreatStatErrorsAsFirstDeploy(t *testing.T) {
	dir := t.TempDir()
	notDir := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(notDir, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	a := &agent{cfg: &Config{Paths: PathsConfig{BackupDir: filepath.Join(dir, "backups")}}}
	_, err := a.backupCurrent(DeployConfig{ID: "app", BinPath: filepath.Join(notDir, "app.war")}, false)
	if err == nil || !strings.Contains(err.Error(), "检查当前制品失败") {
		t.Fatalf("ENOTDIR 等 stat 错误不能当作首次部署,got %v", err)
	}
}

func TestTongWebTargetLockResolvesParentSymlinkAlias(t *testing.T) {
	dir := t.TempDir()
	realDir := filepath.Join(dir, "real-deployment")
	if err := os.MkdirAll(realDir, 0755); err != nil {
		t.Fatal(err)
	}
	aliasDir := filepath.Join(dir, "deployment-alias")
	if err := os.Symlink(realDir, aliasDir); err != nil {
		t.Fatal(err)
	}
	realPath := filepath.Join(realDir, "app.war")
	aliasPath := filepath.Join(aliasDir, "app.war")
	if got, want := deployTargetLockKey(aliasPath), deployTargetLockKey(realPath); got != want {
		t.Fatalf("同一目标的父目录软链别名必须共用锁: got %q want %q", got, want)
	}
}

func TestEnsureTongWebTargetStillMatchesBackup(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "app.war")
	backupDir := filepath.Join(dir, "backup")
	if err := os.MkdirAll(backupDir, 0755); err != nil {
		t.Fatal(err)
	}
	makeTestWAR(t, target, "old")
	original, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backupDir, "app"), original, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ensureTongWebTargetStillMatchesBackup(target, backupDir); err != nil {
		t.Fatalf("目标未变化时应通过复核: %v", err)
	}
	makeTestWAR(t, target, "external")
	if err := ensureTongWebTargetStillMatchesBackup(target, backupDir); err == nil || !strings.Contains(err.Error(), "外部改写") {
		t.Fatalf("备份后被外部改写的目标必须拒绝覆盖,got %v", err)
	}
	firstTarget := filepath.Join(dir, "first.war")
	if err := ensureTongWebTargetStillMatchesBackup(firstTarget, ""); err != nil {
		t.Fatalf("首次部署且目标仍不存在应通过: %v", err)
	}
	makeTestWAR(t, firstTarget, "external")
	if err := ensureTongWebTargetStillMatchesBackup(firstTarget, ""); err == nil || !strings.Contains(err.Error(), "外部创建") {
		t.Fatalf("首次部署备份后被外部创建的目标必须拒绝覆盖,got %v", err)
	}
}

func TestTongWebDeploySuccessPreservesMode(t *testing.T) {
	oldDelay := tongwebHealthInitialDelay
	tongwebHealthInitialDelay = 0
	defer func() { tongwebHealthInitialDelay = oldDelay }()
	dir := t.TempDir()
	target := filepath.Join(dir, "deployment", "frontend.war")
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		t.Fatal(err)
	}
	makeTestWAR(t, target, "old")
	if err := os.Chmod(target, 0640); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(verSidecar(target), []byte("v0"), 0644)
	artifact := filepath.Join(dir, "frontend-v1.war")
	makeTestWAR(t, artifact, "new")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer srv.Close()

	a := &agent{cfg: &Config{Paths: PathsConfig{BackupDir: filepath.Join(dir, "backups")}}}
	cfg := DeployConfig{ID: "frontend", Type: "tongweb-war", Runner: "tongweb", BinPath: target, Health: srv.URL, Version: "v1", BackupKeep: 10}
	res := a.runDeployTongWeb(cfg, artifact, func(Step) {})
	if res.Result != "success" {
		t.Fatalf("TongWeb 部署应成功,got %s steps=%+v", res.Result, res.Steps)
	}
	if got := testWARVersion(t, target); got != "new" {
		t.Fatalf("目标 WAR 版本=%q,want new", got)
	}
	if fi, err := os.Stat(target); err != nil || fi.Mode().Perm() != 0640 {
		t.Fatalf("目标 mode 应保留 0640,fi=%v err=%v", fi, err)
	}
	if b, _ := os.ReadFile(verSidecar(target)); string(b) != "v1" {
		t.Fatalf("版本旁车=%q,want v1", b)
	}
}

func TestAtomicReplacePreserveRejectsSymlinkTarget(t *testing.T) {
	dir := t.TempDir()
	realTarget := filepath.Join(dir, "real.war")
	makeTestWAR(t, realTarget, "old")
	link := filepath.Join(dir, "app.war")
	if err := os.Symlink(realTarget, link); err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(dir, "new.war")
	makeTestWAR(t, artifact, "new")
	if err := atomicReplacePreserve(artifact, link, 0644); err == nil || !strings.Contains(err.Error(), "符号链接") {
		t.Fatalf("TongWeb 目标符号链接应被拒绝,got %v", err)
	}
	if got := testWARVersion(t, realTarget); got != "old" {
		t.Fatalf("拒绝后真实目标不应改变,got %q", got)
	}
}

func TestTongWebDeployHealthFailureRollsBackWAR(t *testing.T) {
	oldRetries, oldInterval, oldDelay := tongwebHealthRetries, tongwebHealthInterval, tongwebHealthInitialDelay
	tongwebHealthRetries, tongwebHealthInterval, tongwebHealthInitialDelay = 1, time.Millisecond, 0
	defer func() {
		tongwebHealthRetries, tongwebHealthInterval, tongwebHealthInitialDelay = oldRetries, oldInterval, oldDelay
	}()

	dir := t.TempDir()
	target := filepath.Join(dir, "deployment", "backend.war")
	os.MkdirAll(filepath.Dir(target), 0755)
	makeTestWAR(t, target, "old")
	os.WriteFile(verSidecar(target), []byte("v0"), 0644)
	artifact := filepath.Join(dir, "backend-v1.war")
	makeTestWAR(t, artifact, "new")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		version, err := readTestWARVersion(target)
		if err == nil && version == "old" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	a := &agent{cfg: &Config{Paths: PathsConfig{BackupDir: filepath.Join(dir, "backups")}}}
	cfg := DeployConfig{ID: "backend", Type: "tongweb-war", Runner: "tongweb", BinPath: target, Health: srv.URL, Version: "v1", BackupKeep: 10}
	res := a.runDeployTongWeb(cfg, artifact, func(Step) {})
	if res.Result != "rolledback" {
		t.Fatalf("健康失败应回滚,got %s steps=%+v", res.Result, res.Steps)
	}
	if got := testWARVersion(t, target); got != "old" {
		t.Fatalf("回滚后目标 WAR=%q,want old", got)
	}
	if b, _ := os.ReadFile(verSidecar(target)); string(b) != "v0" {
		t.Fatalf("回滚后版本旁车=%q,want v0", b)
	}
}

func TestTongWebFailedHealthDoesNotOverwriteExternalWAR(t *testing.T) {
	oldRetries, oldInterval, oldDelay := tongwebHealthRetries, tongwebHealthInterval, tongwebHealthInitialDelay
	tongwebHealthRetries, tongwebHealthInterval, tongwebHealthInitialDelay = 1, time.Millisecond, 0
	defer func() {
		tongwebHealthRetries, tongwebHealthInterval, tongwebHealthInitialDelay = oldRetries, oldInterval, oldDelay
	}()

	dir := t.TempDir()
	target := filepath.Join(dir, "deployment", "backend.war")
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		t.Fatal(err)
	}
	makeTestWAR(t, target, "old")
	os.WriteFile(verSidecar(target), []byte("v0"), 0644)
	artifact := filepath.Join(dir, "backend-v1.war")
	makeTestWAR(t, artifact, "new")
	external := filepath.Join(dir, "operator-v2.war")
	makeTestWAR(t, external, "external")
	replaceErr := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		replaceErr <- os.Rename(external, target)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	a := &agent{cfg: &Config{Paths: PathsConfig{BackupDir: filepath.Join(dir, "backups")}}}
	cfg := DeployConfig{ID: "backend", Type: "tongweb-war", Runner: "tongweb", BinPath: target, Health: srv.URL, Version: "v1", BackupKeep: 10}
	res := a.runDeployTongWeb(cfg, artifact, func(Step) {})
	select {
	case err := <-replaceErr:
		if err != nil {
			t.Fatalf("模拟外部替换失败: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("健康检查未触发模拟外部替换")
	}
	if res.Result != "failed" {
		t.Fatalf("外部并发替换后应停止自动回滚,got %s steps=%+v", res.Result, res.Steps)
	}
	if got := testWARVersion(t, target); got != "external" {
		t.Fatalf("不得用旧备份覆盖外部版本,got %q", got)
	}
	foundGuard := false
	for _, step := range res.Steps {
		foundGuard = foundGuard || step.Name == "回滚 · 保护并发版本"
	}
	if !foundGuard {
		t.Fatalf("结果应明确记录并发版本保护,steps=%+v", res.Steps)
	}
}

func TestTongWebRollbackDoesNotClaimExternallyReplacedWAR(t *testing.T) {
	oldRetries, oldInterval, oldDelay := tongwebHealthRetries, tongwebHealthInterval, tongwebHealthInitialDelay
	tongwebHealthRetries, tongwebHealthInterval, tongwebHealthInitialDelay = 1, time.Millisecond, 0
	defer func() {
		tongwebHealthRetries, tongwebHealthInterval, tongwebHealthInitialDelay = oldRetries, oldInterval, oldDelay
	}()

	dir := t.TempDir()
	target := filepath.Join(dir, "deployment", "backend.war")
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		t.Fatal(err)
	}
	makeTestWAR(t, target, "old")
	os.WriteFile(verSidecar(target), []byte("v0"), 0644)
	artifact := filepath.Join(dir, "backend-v1.war")
	makeTestWAR(t, artifact, "new")
	external := filepath.Join(dir, "operator-v2.war")
	makeTestWAR(t, external, "external")
	replaceErr := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		version, _ := readTestWARVersion(target)
		if version == "old" {
			replaceErr <- os.Rename(external, target)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	a := &agent{cfg: &Config{Paths: PathsConfig{BackupDir: filepath.Join(dir, "backups")}}}
	cfg := DeployConfig{ID: "backend", Type: "tongweb-war", Runner: "tongweb", BinPath: target, Health: srv.URL, Version: "v1", BackupKeep: 10}
	res := a.runDeployTongWeb(cfg, artifact, func(Step) {})
	select {
	case err := <-replaceErr:
		if err != nil {
			t.Fatalf("模拟回滚期间外部替换失败: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("回滚健康检查未触发模拟外部替换")
	}
	if res.Result != "failed" {
		t.Fatalf("回滚探活期间被外部替换后不能声称 rolledback,got %s steps=%+v", res.Result, res.Steps)
	}
	if got := testWARVersion(t, target); got != "external" {
		t.Fatalf("不得覆盖回滚期间写入的外部版本,got %q", got)
	}
	if got := currentVersion(target); got != "v0" {
		t.Fatalf("不得把外部 WAR 标成旧回滚版本；原标记应保持 v0,got %q", got)
	}
}

func TestTongWebHealthRequiresDirect2xx(t *testing.T) {
	oldRetries, oldInterval, oldDelay := tongwebHealthRetries, tongwebHealthInterval, tongwebHealthInitialDelay
	tongwebHealthRetries, tongwebHealthInterval, tongwebHealthInitialDelay = 1, time.Millisecond, 0
	defer func() {
		tongwebHealthRetries, tongwebHealthInterval, tongwebHealthInitialDelay = oldRetries, oldInterval, oldDelay
	}()

	for _, tc := range []struct {
		code int
		want bool
	}{{http.StatusNoContent, true}, {http.StatusFound, false}, {http.StatusUnauthorized, false}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.code) }))
		var logs []string
		got := tongwebHealthCheck(srv.URL, stepOutput(&logs, "", nil))
		srv.Close()
		if got != tc.want {
			t.Errorf("TongWeb health 状态码 %d: got %v want %v logs=%v", tc.code, got, tc.want, logs)
		}
	}
}

func TestDeploymentProbeStreamsAttemptsBeforeStepResult(t *testing.T) {
	var attempts atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) < 7 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()

	w := httptest.NewRecorder()
	runSSE(w, func(emit func(Step)) DeployResult {
		step := Step{Name: "健康检查"}
		step.OK = healthCheckWithPolicy(target.URL, 8, time.Millisecond, stepOutput(&step.Logs, step.Name, emit))
		emit(step)
		return DeployResult{Result: "success", Steps: []Step{step}}
	})
	frames := strings.Split(strings.TrimSpace(w.Body.String()), "\n\n")
	if len(frames) != 10 || attempts.Load() != 7 {
		t.Fatalf("want 8 progress frames, a step and done after 7 attempts, got %d frames: %s", len(frames), w.Body)
	}
	var lastTS int64
	for i, frame := range frames[:8] {
		payload, ok := strings.CutPrefix(frame, "event: step_progress\ndata: ")
		var step Step
		if !ok || json.Unmarshal([]byte(payload), &step) != nil || len(step.Logs) != 1 || step.Timestamp <= 0 || step.Timestamp < lastTS {
			t.Fatalf("invalid progress frame %d: %s", i, frame)
		}
		lastTS = step.Timestamp
	}
	if !strings.Contains(frames[1], "(1/8)") || !strings.Contains(frames[7], "第 7 次") ||
		!strings.HasPrefix(frames[8], "event: step\n") || !strings.HasPrefix(frames[9], "event: done\n") {
		t.Fatalf("attempts must precede step and done: %s", w.Body)
	}
}

func TestTongWebFirstDeployFailureRemovesWAR(t *testing.T) {
	oldRetries, oldInterval, oldDelay := tongwebHealthRetries, tongwebHealthInterval, tongwebHealthInitialDelay
	tongwebHealthRetries, tongwebHealthInterval, tongwebHealthInitialDelay = 1, time.Millisecond, 0
	defer func() {
		tongwebHealthRetries, tongwebHealthInterval, tongwebHealthInitialDelay = oldRetries, oldInterval, oldDelay
	}()

	dir := t.TempDir()
	target := filepath.Join(dir, "deployment", "frontend.war")
	artifact := filepath.Join(dir, "frontend-v1.war")
	makeTestWAR(t, artifact, "new")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer srv.Close()
	a := &agent{cfg: &Config{Paths: PathsConfig{BackupDir: filepath.Join(dir, "backups")}}}
	cfg := DeployConfig{ID: "frontend", Type: "tongweb-war", Runner: "tongweb", BinPath: target, Health: srv.URL, Version: "v1", BackupKeep: 10}
	res := a.runDeployTongWeb(cfg, artifact, func(Step) {})
	if res.Result != "failed" {
		t.Fatalf("首次部署探活失败应 failed,got %s", res.Result)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("首次部署失败应移除新 WAR,err=%v", err)
	}
}

func TestTongWebManualRestoreUsesManagedWARPipeline(t *testing.T) {
	oldDelay := tongwebHealthInitialDelay
	tongwebHealthInitialDelay = 0
	defer func() { tongwebHealthInitialDelay = oldDelay }()

	dir := t.TempDir()
	backupRoot := filepath.Join(dir, "backups")
	target := filepath.Join(dir, "deployment", "backend.war")
	os.MkdirAll(filepath.Dir(target), 0755)
	makeTestWAR(t, target, "current")
	os.WriteFile(verSidecar(target), []byte("v1"), 0644)
	backupName := "20260804_120000.000000000"
	backupDir := filepath.Join(backupRoot, "backend", backupName)
	os.MkdirAll(backupDir, 0755)
	oldWAR := filepath.Join(backupDir, "app")
	makeTestWAR(t, oldWAR, "old")
	meta := fmt.Sprintf(`{"version":"v0","sha256":%q,"time":1,"operator":"console"}`, sha256File(oldWAR))
	os.WriteFile(filepath.Join(backupDir, "meta.json"), []byte(meta), 0644)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer srv.Close()

	a := &agent{cfg: &Config{Paths: PathsConfig{BackupDir: backupRoot}}}
	cfg := DeployConfig{ID: "backend", Type: "tongweb-war", Runner: "tongweb", BinPath: target, Health: srv.URL, Version: "v0", ReleaseID: "restore-v0", BackupKeep: 10}
	res := a.runRestore(cfg, backupName, func(Step) {})
	if res.Result != "success" || res.Version != "v0" {
		t.Fatalf("TongWeb 手工还原应成功,got result=%s version=%s steps=%+v", res.Result, res.Version, res.Steps)
	}
	if got := testWARVersion(t, target); got != "old" {
		t.Fatalf("还原后 WAR=%q,want old", got)
	}
}

// copyToTemp:还原源保护——拷贝独立副本,清理后删除。
func TestCopyToTemp(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	os.WriteFile(src, []byte("artifact-bytes"), 0644)

	tmp, cleanup, err := copyToTemp(src)
	if err != nil {
		t.Fatalf("copyToTemp err: %v", err)
	}
	if b, _ := os.ReadFile(tmp); string(b) != "artifact-bytes" {
		t.Fatalf("临时副本内容不符: %q", b)
	}
	// 删掉源后副本仍在(证明独立,免疫滚动清理)
	os.Remove(src)
	if _, err := os.Stat(tmp); err != nil {
		t.Fatalf("源删除后临时副本应仍存在")
	}
	cleanup()
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("cleanup 后临时副本应被删除")
	}
}

// validateUnitFields:换行/控制字符注入必须被拒绝。
func TestValidateUnitFields(t *testing.T) {
	if err := validateUnitFields(DeployConfig{Name: "ok", BinPath: "/srv/apps/x/app", User: "root"}); err != nil {
		t.Fatalf("正常字段不应报错: %v", err)
	}
	bad := []DeployConfig{
		{Name: "x\n[Service]\nExecStartPre=/evil", BinPath: "/srv/apps/x/app"},
		{Name: "x", BinPath: "/srv/apps/x/app", User: "root\nExecStartPre=evil"},
		{Name: "x", BinPath: "/srv/apps/x/app", Env: map[string]string{"K": "v\nEnvironment=INJECT=1"}},
	}
	for i, c := range bad {
		if err := validateUnitFields(c); err == nil {
			t.Errorf("用例 %d 含换行注入,应被拒绝", i)
		}
	}
}

// processHealthy + rollback:验证空健康检查 + 进程未存活判失败的逻辑(回滚路径同样适用)。

// Agent 侧 releaseId 幂等:记录成功后,同 releaseId + 同指纹命中缓存;失败不记录;指纹不一致不命中。
func TestReleaseIdempotency(t *testing.T) {
	a := &agent{cfg: &Config{Paths: PathsConfig{BackupDir: t.TempDir()}}}
	a.recordRelease("deploy", "app1", "R1", "fp-v1", DeployResult{Result: "success", Version: "v1"})
	if cached, fp, ok := a.releaseDone("deploy", "app1", "R1"); !ok || cached.Version != "v1" || fp != "fp-v1" {
		t.Fatalf("记录后应命中: ok=%v ver=%q fp=%q", ok, cached.Version, fp)
	}
	// 不同应用不应互相命中
	if _, _, ok := a.releaseDone("deploy", "app2", "R1"); ok {
		t.Error("不同应用同 releaseId 不应命中")
	}
	// 还原与部署独立命名空间,不应互相命中
	if _, _, ok := a.releaseDone("restore", "app1", "R1"); ok {
		t.Error("还原不应命中部署的幂等记录")
	}
	// 失败结果不记为命中
	a.recordRelease("deploy", "app1", "R2", "fp-x", DeployResult{Result: "failed"})
	if _, _, ok := a.releaseDone("deploy", "app1", "R2"); ok {
		t.Error("失败结果不应被当作幂等命中")
	}
}

// 同 releaseId 复用于不同制品/配置(指纹变化)必须被拒绝,不返回旧 success、不执行。
func TestIdempotencyFingerprintConflict(t *testing.T) {
	a := &agent{cfg: &Config{Paths: PathsConfig{BackupDir: t.TempDir()}}}
	cfg1 := DeployConfig{ID: "app1", ReleaseID: "R1", Type: "native-binary", BinPath: "/srv/apps/app1/app", Runner: "systemd", Version: "v1", ExpectedSha256: "aaa"}
	// 首次:执行并记录成功
	ran := 0
	res := a.runIdempotent("deploy", cfg1, "", nil, func(func(Step)) DeployResult { ran++; return DeployResult{Result: "success", Version: "v1"} })
	if res.Result != "success" || ran != 1 {
		t.Fatalf("首次应执行成功: %q ran=%d", res.Result, ran)
	}
	// 同 releaseId 同指纹:幂等跳过,不再执行
	a.runIdempotent("deploy", cfg1, "", nil, func(func(Step)) DeployResult { ran++; return DeployResult{Result: "success"} })
	if ran != 1 {
		t.Errorf("同指纹应幂等跳过,不应再执行,ran=%d", ran)
	}
	// 同 releaseId 不同制品(sha 变):拒绝,既不返回旧 success 也不执行
	cfg2 := cfg1
	cfg2.ExpectedSha256 = "bbb"
	res2 := a.runIdempotent("deploy", cfg2, "", nil, func(func(Step)) DeployResult { ran++; return DeployResult{Result: "success"} })
	if res2.Result == "success" || ran != 1 {
		t.Errorf("不同指纹复用 releaseId 应被拒绝(不执行不返回旧成功): result=%q ran=%d", res2.Result, ran)
	}

	// 同 releaseId 同制品但运行配置变化(env/args/venv 等)也必须被视为冲突。
	cfg3 := cfg1
	cfg3.ExpectedSha256 = cfg1.ExpectedSha256
	cfg3.Args = "--port 9090"
	cfg3.Env = map[string]string{"MODE": "prod"}
	res3 := a.runIdempotent("deploy", cfg3, "", nil, func(func(Step)) DeployResult { ran++; return DeployResult{Result: "success"} })
	if res3.Result == "success" || ran != 1 {
		t.Errorf("运行配置变化复用 releaseId 应被拒绝: result=%q ran=%d", res3.Result, ran)
	}
}

// 还原:同 releaseId 用不同恢复源(fpExtra)不应被误判为已成功跳过。
func TestRestoreFingerprintIncludesSource(t *testing.T) {
	a := &agent{cfg: &Config{Paths: PathsConfig{BackupDir: t.TempDir()}}}
	cfg := DeployConfig{ID: "app1", ReleaseID: "R1", Type: "static-nginx", BinPath: "/srv/apps/app1/site", Version: "v1"}
	ran := 0
	// 用备份 A 还原成功并记录
	r1 := a.runIdempotent("restore", cfg, "src=bakA", nil, func(func(Step)) DeployResult { ran++; return DeployResult{Result: "success"} })
	if r1.Result != "success" || ran != 1 {
		t.Fatalf("首次还原应成功: %q ran=%d", r1.Result, ran)
	}
	// 同 releaseId 同源:幂等跳过
	a.runIdempotent("restore", cfg, "src=bakA", nil, func(func(Step)) DeployResult { ran++; return DeployResult{Result: "success"} })
	if ran != 1 {
		t.Errorf("同源应幂等跳过,ran=%d", ran)
	}
	// 同 releaseId 不同源(备份 B):指纹不同 → 拒绝(不返回旧成功、不执行)
	r3 := a.runIdempotent("restore", cfg, "src=bakB", nil, func(func(Step)) DeployResult { ran++; return DeployResult{Result: "success"} })
	if r3.Result == "success" || ran != 1 {
		t.Errorf("不同恢复源复用 releaseId 应被拒绝: result=%q ran=%d", r3.Result, ran)
	}
}

// 解包总量/条目数/深度限制:超条目数即报错(防大量小文件炸弹)。
func TestExtractRejectsTooManyEntries(t *testing.T) {
	old := maxEntryCount
	maxEntryCount = 5
	defer func() { maxEntryCount = old }()
	dir := t.TempDir()
	arch := filepath.Join(dir, "many.tar.gz")
	makeTarGzCustom(t, arch, func(tw *tar.Writer) {
		for i := 0; i < 20; i++ {
			name := "f" + string(rune('a'+i)) + ".txt"
			tw.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: 1})
			tw.Write([]byte("x"))
		}
	})
	err := extractArchive(arch, filepath.Join(dir, "out"), "gzip")
	if err == nil || !strings.Contains(err.Error(), "条目数超出上限") {
		t.Fatalf("超条目数应报错,got err=%v", err)
	}
}

// 解包总字节限制:总量超上限即报错(单文件未超但累积超)。
func TestExtractRejectsTotalSize(t *testing.T) {
	oldT, oldE := maxTotalBytes, maxEntryBytes
	maxTotalBytes, maxEntryBytes = 100, 80
	defer func() { maxTotalBytes, maxEntryBytes = oldT, oldE }()
	dir := t.TempDir()
	arch := filepath.Join(dir, "big.tar.gz")
	makeTarGzCustom(t, arch, func(tw *tar.Writer) {
		for i := 0; i < 3; i++ { // 3 × 50B = 150B > 100B 总上限,单文件 50B < 80B
			data := strings.Repeat("y", 50)
			tw.WriteHeader(&tar.Header{Name: "f" + string(rune('a'+i)) + ".bin", Mode: 0644, Size: int64(len(data))})
			tw.Write([]byte(data))
		}
	})
	err := extractArchive(arch, filepath.Join(dir, "out"), "gzip")
	if err == nil || !strings.Contains(err.Error(), "总大小超出上限") {
		t.Fatalf("超总量应报错,got err=%v", err)
	}
}

// flattenSingleTopDir:单一顶层目录上提,散落文件 / 单文件不动。
func TestFlattenSingleTopDir(t *testing.T) {
	// 单一顶层目录 → 内容上提,去掉该层
	d := t.TempDir()
	os.MkdirAll(filepath.Join(d, "myapp-v1"), 0755)
	os.WriteFile(filepath.Join(d, "myapp-v1", "a.txt"), []byte("a"), 0644)
	os.WriteFile(filepath.Join(d, "myapp-v1", "b.txt"), []byte("b"), 0644)
	if err := flattenSingleTopDir(d); err != nil {
		t.Fatal(err)
	}
	if !fileExists(filepath.Join(d, "a.txt")) || fileExists(filepath.Join(d, "myapp-v1")) {
		t.Error("单一顶层目录应被去掉、内容上提")
	}

	// 散落文件 → 原样保留
	d2 := t.TempDir()
	os.WriteFile(filepath.Join(d2, "index.html"), []byte("x"), 0644)
	os.WriteFile(filepath.Join(d2, "app.js"), []byte("y"), 0644)
	flattenSingleTopDir(d2)
	if !fileExists(filepath.Join(d2, "index.html")) || !fileExists(filepath.Join(d2, "app.js")) {
		t.Error("散落文件应原样保留")
	}

	// 单个顶层文件(非目录)→ 不动
	d3 := t.TempDir()
	os.WriteFile(filepath.Join(d3, "only.py"), []byte("z"), 0644)
	flattenSingleTopDir(d3)
	if !fileExists(filepath.Join(d3, "only.py")) {
		t.Error("单个顶层文件应保留")
	}
}

// extractArchiveSmart:tar.gz 嗅探 + 解包 + 智能去顶层目录(端到端)。
func TestExtractArchiveSmart(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "pkg.tar.gz")
	// 造一个含单一顶层目录 release/ 的 tar.gz
	makeTarGz(t, archive, map[string]string{
		"release/main.py":     "print(1)",
		"release/lib/util.py": "x=1",
	})
	if sniffArchive(archive) != "gzip" {
		t.Fatalf("应嗅探为 gzip")
	}
	dest := filepath.Join(dir, "out")
	if err := extractArchiveSmart(archive, dest, "gzip"); err != nil {
		t.Fatal(err)
	}
	// 顶层 release/ 应被去掉,main.py 直接在 dest 下
	if !fileExists(filepath.Join(dest, "main.py")) || !fileExists(filepath.Join(dest, "lib", "util.py")) {
		t.Error("解包后应智能去掉顶层 release/,入口直达 dest")
	}
}

// T4:多文件包整目录替换的目标不得是部署根本身,否则会摧毁根下其它应用。
func TestPlaceArtifactRejectsRootDir(t *testing.T) {
	root := t.TempDir()
	a := &agent{cfg: &Config{Paths: PathsConfig{DeployRoots: []string{root}}}}
	archive := filepath.Join(t.TempDir(), "pkg.tar.gz")
	makeTarGz(t, archive, map[string]string{"main.py": "print(1)"})

	// 同时放一个"其它应用"的文件在根下,验证被拒绝时它不被摧毁。
	sibling := filepath.Join(root, "other-app")
	os.MkdirAll(sibling, 0755)
	os.WriteFile(filepath.Join(sibling, "keep.txt"), []byte("x"), 0644)

	// binPath 直接在根级 → appDir = root → 必须拒绝
	cfgBad := DeployConfig{Type: "python", BinPath: filepath.Join(root, "main.py")}
	if _, err := a.placeArtifact(cfgBad, archive); err == nil {
		t.Error("appDir 等于部署根时应拒绝整目录替换")
	}
	if !fileExists(filepath.Join(sibling, "keep.txt")) {
		t.Fatal("被拒绝时根目录下其它应用不应被摧毁")
	}

	// binPath 在独立子目录 → appDir = root/app → 应通过
	cfgOK := DeployConfig{Type: "python", BinPath: filepath.Join(root, "app", "main.py")}
	if _, err := a.placeArtifact(cfgOK, archive); err != nil {
		t.Errorf("独立子目录应通过: %v", err)
	}
	if !fileExists(filepath.Join(root, "app", "main.py")) {
		t.Error("独立子目录应正确落盘入口")
	}
}

// static-nginx 的 BinPath 是对外软链;不能直接等于 deploy_root,否则会写 <root>-releases 并尝试替换根。
func TestStaticDeployRejectsRootBinPath(t *testing.T) {
	root := t.TempDir()
	a := &agent{cfg: &Config{Paths: PathsConfig{DeployRoots: []string{root}}}}
	archive := filepath.Join(t.TempDir(), "site.tar.gz")
	makeTarGz(t, archive, map[string]string{"index.html": "ok"})

	res := a.runDeployStatic(DeployConfig{ID: "site", Type: "static-nginx", BinPath: root, Version: "v1"}, archive, func(Step) {})
	if res.Result != "failed" {
		t.Fatalf("BinPath 等于 deploy_root 应失败,got %q", res.Result)
	}
	if fileExists(root + "-releases") {
		t.Fatal("拒绝后不应创建 deploy_root 外侧的 releases 目录")
	}
}

// 软链部署:目标路径若已是真实目录(非软链),必须提前拒绝并给人话提示,
// 而不是在 switchSymlink 阶段甩出 "rename ... file exists"(EEXIST)。
func TestStaticDeployRejectsRealDirTarget(t *testing.T) {
	root := t.TempDir()
	binPath := filepath.Join(root, "site")
	if err := os.MkdirAll(filepath.Join(binPath, "old"), 0755); err != nil { // 预先存在的真实非空目录
		t.Fatal(err)
	}
	a := &agent{cfg: &Config{Paths: PathsConfig{DeployRoots: []string{root}}}}
	archive := filepath.Join(t.TempDir(), "site.tar.gz")
	makeTarGz(t, archive, map[string]string{"index.html": "ok"})

	var msgs []string
	res := a.runDeployStatic(DeployConfig{ID: "site", Type: "static-nginx", BinPath: binPath, Version: "v1"}, archive,
		func(s Step) { msgs = append(msgs, s.Logs...) })
	if res.Result != "failed" {
		t.Fatalf("目标为真实目录应失败,got %q", res.Result)
	}
	if !fileExists(filepath.Join(binPath, "old")) {
		t.Fatal("拒绝后不应破坏原目录内容")
	}
	if !strings.Contains(strings.Join(msgs, " "), "软链部署要求该路径为软链或尚不存在") {
		t.Fatalf("应给出软链用法提示, got logs=%v", msgs)
	}
}

// 软链部署:首次部署(目标不存在)与既有软链(后续重指)都应通过目标校验并成功切换。
func TestStaticDeployAcceptsSymlinkAndAbsent(t *testing.T) {
	root := t.TempDir()
	binPath := filepath.Join(root, "site")
	a := &agent{cfg: &Config{Paths: PathsConfig{DeployRoots: []string{root}}}}
	mk := func() string {
		p := filepath.Join(t.TempDir(), "site.tar.gz")
		makeTarGz(t, p, map[string]string{"index.html": "ok"})
		return p
	}
	// 首次:目标不存在 → 创建软链
	if res := a.runDeployStatic(DeployConfig{ID: "s", Type: "static-nginx", BinPath: binPath, Version: "v1", BackupKeep: 3}, mk(), func(Step) {}); res.Result != "success" {
		t.Fatalf("首次部署应成功,got %q (steps=%+v)", res.Result, res.Steps)
	}
	if fi, err := os.Lstat(binPath); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("首次部署后目标应为软链, err=%v", err)
	}
	// 软链须为相对路径(相对于 link 所在目录)——绝对软链在 Docker 容器内不存在该路径导致断链。
	target, err := os.Readlink(binPath)
	if err != nil {
		t.Fatalf("Readlink 失败: %v", err)
	}
	if filepath.IsAbs(target) {
		t.Fatalf("软链应为相对路径(容器透明),实际为绝对路径 %q", target)
	}
	// 相对软链在 host 上能正确解析到真实 release 目录
	if resolved, err := filepath.EvalSymlinks(binPath); err != nil || !fileExists(resolved) {
		t.Fatalf("相对软链应能解析到真实 release 目录, resolved=%q err=%v", resolved, err)
	}
	// 再次:目标已是软链 → 原子重指
	if res := a.runDeployStatic(DeployConfig{ID: "s", Type: "static-nginx", BinPath: binPath, Version: "v2", BackupKeep: 3}, mk(), func(Step) {}); res.Result != "success" {
		t.Fatalf("二次部署(重指软链)应成功,got %q", res.Result)
	}
	// 重指后软链仍须为相对路径
	if target, err := os.Readlink(binPath); err != nil || filepath.IsAbs(target) {
		t.Fatalf("重指后软链仍应为相对路径, got %q err=%v", target, err)
	}
}

// T7:HTTP 探活 2xx/3xx 通过(不再只认 200);连接失败判失败。
func TestHttpHealthyAcceptsNon200(t *testing.T) {
	for _, code := range []int{200, 204, 302, 401} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
		}))
		ok := httpHealthy(srv.URL)
		srv.Close()
		want := code < 400
		if ok != want {
			t.Errorf("状态码 %d:httpHealthy=%v, want %v", code, ok, want)
		}
	}
	// 500 应判失败
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	defer srv.Close()
	if httpHealthy(srv.URL) {
		t.Error("500 应判失败")
	}
	if httpHealthy("http://127.0.0.1:1") {
		t.Error("连接失败应判失败")
	}
}

// T7:TCP 端口探活——监听中能建连判存活,无监听判失败;probeOnce 按 tcp:// 前缀分发。
func TestTcpHealthyAndProbe(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	addr := ln.Addr().String()
	if !tcpHealthy(addr) {
		t.Error("监听中的端口应判存活")
	}
	if !probeOnce("tcp://" + addr) {
		t.Error("probeOnce tcp:// 应判存活")
	}
	ln.Close()
	if tcpHealthy(addr) {
		t.Error("关闭后端口应判失败")
	}
}

// 安全解包:拒绝路径穿越(zip-slip)与链接条目。
func TestExtractRejectsTraversalAndLinks(t *testing.T) {
	dir := t.TempDir()
	// 穿越条目
	slip := filepath.Join(dir, "slip.tar.gz")
	makeTarGz(t, slip, map[string]string{"../evil.txt": "pwned"})
	if err := extractArchive(slip, filepath.Join(dir, "out1"), "gzip"); err == nil {
		t.Error("含 ../ 穿越的压缩包应被拒绝")
	}
	if fileExists(filepath.Join(dir, "evil.txt")) {
		t.Fatal("穿越文件不应被写到 dest 外")
	}
	// 软链接条目
	link := filepath.Join(dir, "link.tar.gz")
	makeTarGzCustom(t, link, func(tw *tar.Writer) {
		tw.WriteHeader(&tar.Header{Name: "bad", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})
	})
	if err := extractArchive(link, filepath.Join(dir, "out2"), "gzip"); err == nil {
		t.Error("含符号链接的压缩包应被拒绝")
	}
}

// 失败安全:多文件部署解包失败(缺入口)时旧目录不被破坏。
func TestSwapDirFailureKeepsOld(t *testing.T) {
	dir := t.TempDir()
	appDir := filepath.Join(dir, "app")
	os.MkdirAll(appDir, 0755)
	os.WriteFile(filepath.Join(appDir, "main.py"), []byte("OLD"), 0644)
	os.WriteFile(filepath.Join(appDir, "keep.txt"), []byte("data"), 0644)
	// 包里没有入口 main.py
	pkg := filepath.Join(dir, "pkg.tar.gz")
	makeTarGz(t, pkg, map[string]string{"other.py": "x"})
	if err := swapDirFromArchive(appDir, pkg, "gzip", "main.py"); err == nil {
		t.Fatal("缺入口应失败")
	}
	// 旧目录与内容必须完好
	if b, _ := os.ReadFile(filepath.Join(appDir, "main.py")); string(b) != "OLD" {
		t.Error("解包失败后旧入口应保留")
	}
	if !fileExists(filepath.Join(appDir, "keep.txt")) {
		t.Error("解包失败后旧目录其它文件应保留")
	}
	// 不应残留 staging/.old
	if fileExists(appDir+".staging") || fileExists(appDir+".old") {
		t.Error("不应残留 staging/.old")
	}
}

func makeTarGzCustom(t *testing.T, path string, fn func(*tar.Writer)) {
	t.Helper()
	f, _ := os.Create(path)
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	fn(tw)
	tw.Close()
	gz.Close()
}

func makeTarGz(t *testing.T, path string, files map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(content))})
		tw.Write([]byte(content))
	}
	tw.Close()
	gz.Close()
}

// withinRoots:路径穿越防护。
func TestWithinRoots(t *testing.T) {
	roots := []string{"/srv/apps"}
	if !withinRoots("/srv/apps/x/app", roots) {
		t.Error("白名单内路径应通过")
	}
	if withinRoots("/srv/apps/../etc/passwd", roots) {
		t.Error("穿越路径应被拒绝")
	}
	if withinRoots("/etc/passwd", roots) {
		t.Error("白名单外路径应被拒绝")
	}
}

// withinRoots:白名单目录内的软链指向白名单外,必须被识破(EvalSymlinks 真实路径边界)。
func TestWithinRootsSymlinkEscape(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0755); err != nil {
		t.Fatal(err)
	}
	roots := []string{root}

	// 1. 白名单内的普通(尚不存在的)目标:通过
	if !withinRoots(filepath.Join(root, "app", "bin"), roots) {
		t.Error("白名单内普通路径应通过")
	}
	// 2. root 内有个软链 evil → 白名单外目录;经它的路径必须被拒
	link := filepath.Join(root, "evil")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatalf("建软链失败: %v", err)
	}
	if withinRoots(filepath.Join(link, "payload"), roots) {
		t.Error("经白名单内软链逃逸到白名单外的路径必须被拒绝")
	}
	// 3. 直接写到软链目标真实路径(白名单外):拒绝
	if withinRoots(filepath.Join(outside, "x"), roots) {
		t.Error("白名单外真实路径应被拒绝")
	}
}

// static 部署:reload 失败必须阻断部署(不报 success)。测试环境无 nginx,nginx-reload 必失败。
func TestStaticDeployReloadFailureBlocks(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "site")
	arch := filepath.Join(dir, "site.tar.gz")
	makeTarGz(t, arch, map[string]string{"index.html": "<h1>v1</h1>"})
	a := &agent{}
	cfg := DeployConfig{ID: "t-static", Type: "static-nginx", BinPath: binPath, Version: "v1", BackupKeep: 3, ReloadCmd: "nginx-reload"}
	res := a.runDeployStatic(cfg, arch, func(Step) {})
	if res.Result == "success" {
		t.Fatalf("reload 失败时部署不应报 success,got %q", res.Result)
	}
	// 首次部署失败时,web root 软链不得被「回滚」指回父目录——这会把整个部署根(含所有 release、上传包)
	// 对外目录遍历暴露。该症状源于 prevTarget 空串语义被破坏(resolveSymlinkTarget 把 "" 解析成 dir(link))。
	if t2, err := os.Readlink(binPath); err == nil {
		if resolveSymlinkTarget(binPath, t2) == filepath.Dir(binPath) {
			t.Fatalf("首次部署失败后 web root 不应指回父目录 %q(目录遍历暴露)", filepath.Dir(binPath))
		}
	}
}

// writeExtracted:单文件超出解包上限必须报错,不允许静默截断落一个残缺文件。
func TestExtractRejectsOversizeEntry(t *testing.T) {
	old := maxEntryBytes
	maxEntryBytes = 16 // 临时缩小上限便于测试
	defer func() { maxEntryBytes = old }()

	dir := t.TempDir()
	arch := filepath.Join(dir, "big.tar.gz")
	makeTarGzCustom(t, arch, func(tw *tar.Writer) {
		data := strings.Repeat("A", 64) // 64B > 16B 上限
		tw.WriteHeader(&tar.Header{Name: "huge.bin", Mode: 0644, Size: int64(len(data))})
		tw.Write([]byte(data))
	})
	err := extractArchive(arch, filepath.Join(dir, "out"), "gzip")
	if err == nil || !strings.Contains(err.Error(), "超出解包上限") {
		t.Fatalf("超限文件应报错,got err=%v", err)
	}
}

// installPyRequirements:非 python / 无 requirements.txt 跳过;有则尝试执行。
func TestInstallPyRequirements(t *testing.T) {
	// 非 python:跳过
	if ran, _, _ := installPyRequirements(DeployConfig{Type: "native-binary", BinPath: "/x/app"}); ran {
		t.Error("非 python 应跳过")
	}
	// python 但无 requirements.txt:跳过
	dir := t.TempDir()
	if ran, _, _ := installPyRequirements(DeployConfig{Type: "python", BinPath: filepath.Join(dir, "app.py")}); ran {
		t.Error("无 requirements.txt 应跳过")
	}
	// python + requirements.txt 存在:ran=true(用不存在的解释器使其确定性失败,只验证「会执行」)
	os.WriteFile(filepath.Join(dir, "requirements.txt"), []byte("nonexistent-pkg-xyz==0.0.0\n"), 0644)
	ran, log, err := installPyRequirements(DeployConfig{Type: "python", BinPath: filepath.Join(dir, "app.py"), Interpreter: "/nonexistent/python"})
	if !ran {
		t.Fatal("有 requirements.txt 应执行")
	}
	if err == nil {
		t.Log("注:本机有可用 pip 时可能成功;CI 无 /nonexistent/python 必失败")
	}
	_ = log
}

// fakePm2OnPath 在 PATH 前置一个假的 pm2:记录调用、pid 返回固定值、其余返回 ok。
// 用于把 pm2 部署路径从「stand-in」提升为「编排逻辑集成验证」,不依赖真机装 pm2。
func fakePm2OnPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls.log")
	script := "#!/bin/sh\necho \"$@\" >> " + calls + "\ncase \"$1\" in\n  pid) echo 12345 ;;\n  jlist) echo '[]' ;;\n  *) echo ok ;;\nesac\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "pm2"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return calls
}

// pm2 部署编排集成验证:用假 pm2 驱动 runDeployPm2 全流程,验证 stop/delete/start/pid 调用与成功判定。
func TestRunDeployPm2Orchestration(t *testing.T) {
	calls := fakePm2OnPath(t)
	work := t.TempDir()
	binPath := filepath.Join(work, "app")
	artifact := filepath.Join(work, "artifact.bin")
	os.WriteFile(artifact, []byte("#!/bin/true\n"), 0755)

	a := &agent{cfg: &Config{Paths: PathsConfig{BackupDir: filepath.Join(work, "backups")}}}
	cfg := DeployConfig{ID: "fakepm2", Type: "native-binary", Runner: "pm2", BinPath: binPath, Workdir: work, Version: "v1"}
	res := a.runDeployPm2(cfg, artifact, func(Step) {})
	if res.Result != "success" {
		t.Fatalf("假 pm2 在线应判 success,got %q · steps=%v", res.Result, res.Steps)
	}
	// 制品已落盘
	if !fileExists(binPath) {
		t.Error("制品应已落盘到 BinPath")
	}
	// 验证编排调用顺序里有 stop / start / pid
	logb, _ := os.ReadFile(calls)
	log := string(logb)
	for _, want := range []string{"stop deploy-fakepm2", "start", "pid deploy-fakepm2"} {
		if !strings.Contains(log, want) {
			t.Errorf("pm2 调用应包含 %q,实际:\n%s", want, log)
		}
	}
}

// pm2 进程态判定:慢启动/接管重启窗口下 pm2 pid 先返回 0 再转为真实 pid。
// 单次采样(pm2Online)会把好进程误判成未起;pm2OnlineWithin 应轮询容忍、等其稳定 online。
func TestPm2OnlineWithinToleratesRestartWindow(t *testing.T) {
	dir := t.TempDir()
	counter := filepath.Join(dir, "n")
	// pm2 pid:前两次返回 0(模拟 errored/重启窗口),第三次起返回真实 pid。
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = pid ]; then\n" +
		"  n=$(cat " + counter + " 2>/dev/null || echo 0); n=$((n+1)); echo $n > " + counter + "\n" +
		"  if [ $n -ge 3 ]; then echo 12345; else echo 0; fi; exit 0\n" +
		"fi\necho ok\n"
	if err := os.WriteFile(filepath.Join(dir, "pm2"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// 单次采样(第一次)进程显示未在线——这正是原 bug 误判的那一下。
	if pm2Online("app") {
		t.Fatal("首次采样进程应为未在线(模拟重启窗口),否则用例没覆盖到 bug 场景")
	}
	// 轮询应容忍前几次 0,等到进程转为 online。
	if !pm2OnlineWithin("app", 10, 5*time.Millisecond) {
		t.Fatal("进程在预算内转为 online,pm2OnlineWithin 应判在线")
	}
}

// pm2 进程态判定:进程始终未起,轮询耗尽预算必须如实返回 false(不能把真失败拖成成功)。
func TestPm2OnlineWithinFailsWhenNeverOnline(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pm2"), []byte("#!/bin/sh\n[ \"$1\" = pid ] && echo 0\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if pm2OnlineWithin("app", 3, 5*time.Millisecond) {
		t.Fatal("进程始终未在线,轮询耗尽预算应返回 false")
	}
}

// rotateReleases:当前软链指向的 release 永不被滚动删除(即便它是最老的)。
func TestRotateReleasesKeepsCurrent(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "site")
	releasesDir := binPath + "-releases"
	names := []string{"20260101_000000.000000001", "20260102_000000.000000001", "20260103_000000.000000001", "20260104_000000.000000001", "20260105_000000.000000001"}
	for _, n := range names {
		if err := os.MkdirAll(filepath.Join(releasesDir, n), 0755); err != nil {
			t.Fatal(err)
		}
	}
	// 软链指向最老的 release(模拟「还原到旧版本」后的状态);用 switchSymlink 走真实相对软链路径。
	if err := switchSymlink(filepath.Join(releasesDir, names[0]), binPath); err != nil {
		t.Fatalf("switchSymlink 失败: %v", err)
	}

	a := &agent{}
	a.rotateReleases(releasesDir, 2) // 只保留 2 份

	// 当前指向(最老)必须存活;最新的也应在
	if !fileExists(filepath.Join(releasesDir, names[0])) {
		t.Error("当前软链指向的 release 不应被删除")
	}
	if !fileExists(filepath.Join(releasesDir, names[4])) {
		t.Error("最新 release 应保留")
	}
	// 总数不超过 keep+1(keep 份 + 被保护的当前)
	left, _ := os.ReadDir(releasesDir)
	if len(left) > 3 {
		t.Errorf("滚动后剩余 %d 个,应 ≤ 3(2 份 + 受保护当前)", len(left))
	}
}

// 产品统一策略：静态站点 release 就是可还原备份，默认滚动后必须只剩最近 10 份。
func TestRotateReleasesDefaultKeepsTen(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "site")
	releasesDir := binPath + "-releases"
	for i := 1; i <= 12; i++ {
		name := fmt.Sprintf("202601%02d_000000.000000001", i)
		if err := os.MkdirAll(filepath.Join(releasesDir, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := switchSymlink(filepath.Join(releasesDir, "20260112_000000.000000001"), binPath); err != nil {
		t.Fatal(err)
	}

	(&agent{}).rotateReleases(releasesDir, releaseKeepDefault)
	left, err := os.ReadDir(releasesDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 10 {
		t.Fatalf("静态 release 默认应保留 10 份，got %d", len(left))
	}
	if fileExists(filepath.Join(releasesDir, "20260101_000000.000000001")) || fileExists(filepath.Join(releasesDir, "20260102_000000.000000001")) {
		t.Fatal("应淘汰最旧的两份 release")
	}
}

// checkNativeBinary:架构不匹配/跨平台可执行报错,脚本/正确 ELF 放行。
func TestCheckNativeBinary(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, b []byte) string { p := filepath.Join(dir, name); os.WriteFile(p, b, 0755); return p }
	// 本机架构对应的 e_machine
	mach := map[string]byte{"amd64": 0x3E, "arm64": 0xB7, "386": 0x03, "arm": 0x28}[runtime.GOARCH]
	elf := func(m byte) []byte {
		b := make([]byte, 20)
		copy(b, []byte{0x7f, 'E', 'L', 'F'})
		b[5] = 1 // 小端
		b[18] = m
		return b
	}
	macho := []byte{0xCF, 0xFA, 0xED, 0xFE, 0, 0, 0, 0}
	pe := []byte{'M', 'Z', 0, 0}

	// 按本机 GOOS 校验「原生格式」:linux 期望 ELF、darwin 期望 Mach-O。跨格式报错。
	switch runtime.GOOS {
	case "linux":
		if msg := checkNativeBinary(write("ok", elf(mach))); msg != "" {
			t.Errorf("本机架构 ELF 应放行,got %q", msg)
		}
		wrong := byte(0x3E)
		if mach == 0x3E {
			wrong = 0xB7
		}
		if msg := checkNativeBinary(write("wrong", elf(wrong))); msg == "" {
			t.Error("错误架构 ELF 应报错")
		}
		if msg := checkNativeBinary(write("macho", macho)); msg == "" {
			t.Error("linux 上 Mach-O 应报错")
		}
		if msg := checkNativeBinary(write("pe", pe)); msg == "" {
			t.Error("linux 上 PE 应报错")
		}
	case "darwin":
		if msg := checkNativeBinary(write("macho", macho)); msg != "" {
			t.Errorf("darwin 上 Mach-O 应放行,got %q", msg)
		}
		if msg := checkNativeBinary(write("elf", elf(mach))); msg == "" {
			t.Error("darwin 上 ELF 应报错")
		}
	}
	// 脚本 shebang → 任意 OS 放行
	if msg := checkNativeBinary(write("sh", []byte("#!/bin/sh\necho hi\n"))); msg != "" {
		t.Errorf("脚本应放行,got %q", msg)
	}
}
