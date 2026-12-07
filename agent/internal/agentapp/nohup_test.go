package agentapp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestNohupLifecycle 真跑 nohup 托管闭环:启动→存活+pidfile(JSON 状态)+spec→停止→从规格重启→再停。
func TestNohupLifecycle(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "app")
	// 可执行脚本:exec sleep 使 nohup 捕获的 $! 与最终运行进程同 pid。
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := &agent{cfg: &Config{Paths: PathsConfig{LogRoots: []string{dir}, DeployRoots: []string{dir}}}}
	cfg := DeployConfig{ID: "t", BinPath: bin, Type: "native-binary", Workdir: dir}

	pid, err := a.nohupStart(cfg)
	if err != nil {
		t.Fatalf("nohupStart: %v", err)
	}
	pidN, _ := strconv.Atoi(pid)
	if pidN <= 0 || !pidRunning(pidN) {
		t.Fatalf("启动后进程应存活, pid=%q", pid)
	}
	if !nohupAlive(cfg) {
		t.Fatal("nohupAlive 应为 true")
	}
	if st, ok := readNohupState(cfg); !ok || st.Pid != pidN {
		t.Fatalf("pidfile 应记录 pid=%d, got %+v ok=%v", pidN, st, ok)
	}
	if _, err := os.Stat(nohupSpecPath(bin)); err != nil {
		t.Fatalf("启动规格 sidecar 应存在: %v", err)
	}

	nohupStop(cfg)
	if pidRunning(pidN) {
		t.Fatalf("stop 后进程应已退出, pid=%d", pidN)
	}
	if _, err := os.Stat(nohupPidFile(cfg)); !os.IsNotExist(err) {
		t.Fatal("stop 后 pidfile 应被清理")
	}

	// 仅凭落盘规格重启(模拟 lifecycle「启动」只带 binPath 的无状态请求)。
	pid2, err := nohupStartFromSpec(bin, false)
	if err != nil {
		t.Fatalf("nohupStartFromSpec: %v", err)
	}
	pid2N, _ := strconv.Atoi(pid2)
	if pid2N <= 0 || !pidRunning(pid2N) {
		t.Fatalf("从规格重启后应存活, pid=%q", pid2)
	}
	t.Cleanup(func() { nohupStop(cfg) })
	r := httptest.NewRequest(http.MethodPost, "/?action=restart&runner=nohup&binPath="+url.QueryEscape(bin), nil)
	r.SetPathValue("id", cfg.ID)
	w := httptest.NewRecorder()
	a.appLifecycle(w, r)
	restarted, ok := readNohupState(cfg)
	if w.Code != http.StatusOK || !ok || restarted.Pid == pid2N || !stateAlive(restarted) || pidRunning(pid2N) {
		t.Fatalf("restart did not replace the old process: %d %s", w.Code, w.Body)
	}
	nohupStop(cfg)
	time.Sleep(100 * time.Millisecond)
	if pidRunning(pid2N) {
		t.Fatal("收尾 stop 后应已退出")
	}
}

func TestNohupJavaStartAppliesSavedArgs(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "fixture.jar")
	fakeJava := filepath.Join(dir, "java")
	if err := os.WriteFile(bin, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeJava, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\nexec /bin/sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	a := &agent{cfg: &Config{Paths: PathsConfig{DeployRoots: []string{dir}}}}
	cfg := DeployConfig{ID: "java-fixture", Type: "java-jar", Runner: "nohup", BinPath: bin, JvmArgs: "-Xmx256m", Args: "--profile=old"}
	t.Cleanup(func() { nohupStop(cfg) })
	if _, err := a.nohupStart(cfg); err != nil {
		t.Fatal(err)
	}
	changedRunner := cfg
	changedRunner.Runner = "systemd"
	if err := a.launchConfiguredJava(changedRunner, false); err == nil || !strings.Contains(err.Error(), "仍由 nohup 运行") {
		t.Fatalf("new runner should refuse to start while nohup is still running: %v", err)
	}
	nohupStop(cfg)

	cfg.JvmArgs = "-Xmx512m"
	cfg.Args = `--spring.config.location="/tmp/with space/application.yml"`
	payload, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/apps/java-fixture/start-java", strings.NewReader(string(payload)))
	req.SetPathValue("id", cfg.ID)
	w := httptest.NewRecorder()
	a.startConfiguredJava(w, req)
	if w.Code != http.StatusOK || !nohupAlive(cfg) {
		t.Fatalf("restart failed: %d %s", w.Code, w.Body)
	}
	output, err := os.ReadFile(bin + ".nohup.log")
	if err != nil || !strings.Contains(string(output), "-Xmx512m\n-jar\n"+bin+"\n--spring.config.location=/tmp/with space/application.yml\n") {
		t.Fatalf("restarted process did not receive current arguments: %q (%v)", output, err)
	}
	previous, _ := readNohupState(cfg)
	cfg.JvmArgs = "-Xmx1g"
	badConfig := cfg
	badConfig.Workdir = filepath.Join(dir, "missing-workdir")
	if err := a.launchConfiguredJava(badConfig, true); err == nil || !strings.Contains(err.Error(), "工作目录") ||
		!stateAlive(previous) {
		t.Fatalf("invalid workdir must leave the old process running: %v", err)
	}
	badConfig = cfg
	badConfig.LogPath = filepath.Join(t.TempDir(), "not-authorized.log")
	if err := a.launchConfiguredJava(badConfig, true); err == nil || !strings.Contains(err.Error(), "日志路径") ||
		!stateAlive(previous) {
		t.Fatalf("invalid log path must leave the old process running: %v", err)
	}
	payload, err = json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodPost, "/api/apps/java-fixture/restart-java", strings.NewReader(string(payload)))
	req.SetPathValue("id", cfg.ID)
	w = httptest.NewRecorder()
	a.restartConfiguredJava(w, req)
	current, ok := readNohupState(cfg)
	output, err = os.ReadFile(bin + ".nohup.log")
	if w.Code != http.StatusOK || !ok || current.Pid == previous.Pid || stateAlive(previous) ||
		err != nil || !strings.Contains(string(output), "-Xmx1g\n-jar\n") {
		t.Fatalf("restart did not use the saved Java configuration: %d %s, logs %q (%v)", w.Code, w.Body, output, err)
	}
}

func TestNohupRestartValidatesStoredSpecBeforeStopping(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "fixture")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec /bin/sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := &agent{cfg: &Config{Paths: PathsConfig{DeployRoots: []string{dir}}}}
	cfg := DeployConfig{ID: "fixture", Type: "native-binary", Runner: "nohup", BinPath: bin}
	if _, err := a.nohupStart(cfg); err != nil {
		t.Fatal(err)
	}
	defer nohupStop(cfg)
	previous, _ := readNohupState(cfg)
	spec := nohupSpec{Cmd: shQuote(filepath.Join(dir, "missing-program")), Workdir: dir, LogPath: bin + ".nohup.log", PidFile: bin + ".pid"}
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nohupSpecPath(bin), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := nohupStartFromSpec(bin, true); err == nil || !strings.Contains(err.Error(), "不可执行") || !stateAlive(previous) {
		t.Fatalf("invalid saved command must leave the old process running: %v", err)
	}
}

func TestConfiguredJavaSystemdStatusRejectsEarlyExit(t *testing.T) {
	dir := t.TempDir()
	fixture := `#!/bin/sh
case "$1" in
  show)
    if [ "$FIXTURE_UNIT_STATE" = failed ] && [ -f "$FIXTURE_STARTED" ]; then
      printf '0\n'
    else
      printf '42\n'
      : > "$FIXTURE_STARTED"
    fi
    ;;
  is-active) printf '%s\n' "$FIXTURE_UNIT_STATE";;
  *) exit 1;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte(fixture), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("FIXTURE_STARTED", filepath.Join(dir, "started"))
	t.Setenv("FIXTURE_UNIT_STATE", "failed")
	if active, state, _ := stableSystemdStatus("fixture"); active || state != "failed" {
		t.Fatalf("briefly started JVM should be reported as failed: %t %q", active, state)
	}
	t.Setenv("FIXTURE_UNIT_STATE", "active")
	if active, state, pid := stableSystemdStatus("fixture"); !active || state != "active" || pid != "42" {
		t.Fatalf("stable process should be active: %t %q %q", active, state, pid)
	}
}

func TestNohupLifecycleReportsStartupFailures(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "app")
	logPath := bin + ".nohup.log"
	missingDir := filepath.Join(dir, "missing")
	a := &agent{cfg: &Config{Paths: PathsConfig{DeployRoots: []string{dir}}}}
	baseSpec := nohupSpec{
		Cmd:     "/bin/sh -c " + shQuote("echo startup-failure >&2; exit 1"),
		Workdir: dir,
		LogPath: logPath,
		PidFile: bin + ".pid",
	}

	for _, tc := range []struct {
		name string
		spec *nohupSpec
		want []string
	}{
		{"缺少部署规格", nil, []string{nohupSpecPath(bin), "请先部署一次"}},
		{"工作目录不存在", &nohupSpec{Cmd: baseSpec.Cmd, Workdir: missingDir, LogPath: logPath, PidFile: baseSpec.PidFile}, []string{"工作目录", missingDir}},
		{"日志路径是目录", &nohupSpec{Cmd: baseSpec.Cmd, Workdir: dir, LogPath: dir, PidFile: baseSpec.PidFile}, []string{"打开 nohup 日志失败", dir}},
		{"进程立即退出", &baseSpec, []string{"启动后立即退出", logPath}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.spec != nil {
				b, err := json.Marshal(tc.spec)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(nohupSpecPath(bin), b, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			req := httptest.NewRequest(http.MethodPost, "/api/apps/app/lifecycle?action=start&runner=nohup&binPath="+url.QueryEscape(bin), nil)
			req.SetPathValue("id", "app")
			w := httptest.NewRecorder()
			a.appLifecycle(w, req)
			var result struct{ Error string }
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != http.StatusInternalServerError {
				t.Fatalf("status=%d body=%s err=%v", w.Code, w.Body, err)
			}
			for _, want := range tc.want {
				if !strings.Contains(result.Error, want) {
					t.Errorf("error=%q, want %q", result.Error, want)
				}
			}
			if _, err := os.Stat(baseSpec.PidFile); !os.IsNotExist(err) {
				t.Fatalf("失败后应无 PID 文件: %v", err)
			}
		})
	}
	b, err := os.ReadFile(logPath)
	if err != nil || !strings.Contains(string(b), "startup-failure") {
		t.Fatalf("stderr 未写入应用日志: %q, %v", b, err)
	}
}

// TestNohupCommand 校验各类型命令拼装:executable 与每个参数都经 shell 引用,分词按 shell 词法。
func TestNohupCommand(t *testing.T) {
	cmd, err := nohupCommand(DeployConfig{Type: "native-binary", BinPath: "/srv/apps/x/app", Args: "--port 9000"})
	if err != nil || cmd != `'/srv/apps/x/app' '--port' '9000'` {
		t.Fatalf("native-binary 命令拼装错误: %q err=%v", cmd, err)
	}
	// 注入防御:args 含 shell 元字符时,每个 token 被单引号包裹 → 元字符成字面参数,不被 sh -c 解释。
	cmd, err = nohupCommand(DeployConfig{Type: "native-binary", BinPath: "/app", Args: `-a 1 ; rm -rf /`})
	if err != nil || cmd != `'/app' '-a' '1' ';' 'rm' '-rf' '/'` {
		t.Fatalf("注入防御:元字符未被引用隔离: %q err=%v", cmd, err)
	}
	// 引号分组:带空格的值用引号包成单个参数,引号被剥离。
	cmd, err = nohupCommand(DeployConfig{Type: "java-jar", BinPath: "/x.jar", JvmArgs: `-Dname="a b"`, Args: ""})
	if err != nil {
		t.Skipf("java 不在 PATH,跳过 jvmArgs 引号分组用例: %v", err)
	}
	if !strings.Contains(cmd, `'-Dname=a b'`) || !strings.Contains(cmd, `-jar '/x.jar'`) {
		t.Fatalf("jvmArgs 引号分组错误: %q", cmd)
	}
}

// TestSplitArgs 校验 shell 词法分词:空白分隔、引号分组剥离、转义、空串。
func TestSplitArgs(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"   ", nil},
		{"--port 8080", []string{"--port", "8080"}},
		{`--msg "a b" c`, []string{"--msg", "a b", "c"}},
		{`'a b'c`, []string{"a bc"}},
		{`x\ y`, []string{"x y"}},
		{`a ; b`, []string{"a", ";", "b"}},
	}
	for _, c := range cases {
		got := splitArgs(c.in)
		if len(got) != len(c.want) {
			t.Fatalf("splitArgs(%q) = %q, want %q", c.in, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("splitArgs(%q)[%d] = %q, want %q", c.in, i, got[i], c.want[i])
			}
		}
	}
}

// TestNohupStaleIdentity 证伪 PID 复用误判:同 PID 但 starttime 不符 → 视为已死(stale),不发信号。
// 依赖 /proc(linux);本机无 /proc 跳过。
func TestNohupStaleIdentity(t *testing.T) {
	self := strconv.Itoa(os.Getpid())
	if procStartTime(self) == "" {
		t.Skip("无 /proc/<pid>/stat,跳过 PID 复用身份校验")
	}
	selfN := os.Getpid()
	// 当前进程确实存活,但记录一个错误的 starttime → 必须判为非存活,否则 stop 会误杀本进程。
	if stateAlive(nohupState{Pid: selfN, StartTime: "1"}) {
		t.Fatal("starttime 不匹配应判为 stale(非存活)")
	}
	// starttime 匹配则判存活。
	if !stateAlive(nohupState{Pid: selfN, StartTime: procStartTime(self)}) {
		t.Fatal("starttime 匹配应判为存活")
	}
}
