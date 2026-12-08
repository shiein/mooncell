package agentapp

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// agentVersion 由根 package main 的构建版本传入，供版本接口和自更新审计使用。
var agentVersion = "v0.1.0"
var agentInstanceID = rand.Text()

// agent 持有配置与运行期状态,挂载各 HTTP handler。
type agent struct {
	cfg          *Config
	caps         []Capability
	started      time.Time
	systemInfo   atomic.Pointer[SystemInfo]
	locks        sync.Map     // namespaced key → *sync.Mutex,同应用及同部署目标操作串行
	selfUpdateMu sync.Mutex   // 自更新全局串行:固定临时路径 <exe>.new 不能被并发推送互相踩
	logStreams   atomic.Int64 // 活跃日志 SSE 流计数:限并发,防 viewer 大量长连接耗尽 fd/子进程
	logHistory   logHistorySnapshots
	opMu         sync.Mutex // 保护 opsInFlight/draining:自更新 drain 门禁与部署/还原/启停/下线协调
	opsInFlight  int        // 在飞状态变更操作数;自更新前置 draining 并等其清零,避免 self-exec 打断在飞部署
	draining     bool       // 自更新 draining:置位后 beginOp 拒绝新操作
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// Run 启动 Agent 应用。根 package main 只保留稳定的可执行入口和构建版本注入点。
func Run(version string, args []string) {
	agentVersion = version
	// 轻量 flag:--version 打印版本;--selftest 仅证明本二进制能在本机执行(供自更新前置自检,
	// 不绑端口以免与运行中的实例冲突)。两者都不启动服务。
	for _, arg := range args {
		switch arg {
		case "--version", "-v":
			fmt.Println(agentVersion)
			return
		case "--selftest":
			// 深度自检:加载并校验当前 config.toml——loadConfig 对解析失败/不安全配置会 log.Fatal 非零退出,
			// 从而挡住"能跑起来但无法接受当前运行配置"的坏包(纯 nohup 无监管,自检是升级前唯一前置闸)。
			// 仍不绑端口,避免与运行中的实例冲突。
			loadConfig("config.toml")
			fmt.Println("ok " + agentVersion + " " + runtime.GOOS + "/" + runtime.GOARCH)
			return
		}
	}

	cfg := loadConfig("config.toml")

	a := &agent{cfg: cfg, started: time.Now()}
	// 启动自检:探测目标机能力,缓存上报(能力不会在进程生命周期内变化)。
	a.caps = detectCapabilities()
	a.logCaps()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/ping", a.tokenAuth(a.ping))
	mux.HandleFunc("GET /api/capabilities", a.tokenAuth(a.capabilities))
	mux.HandleFunc("GET /api/system", a.tokenAuth(a.system))
	mux.HandleFunc("GET /api/precheck", a.tokenAuth(a.precheck)) // 新建应用前真实预检

	// 部署(native-binary / systemd Runner):上传制品 + 配置 → 备份→替换→起停→健康检查→失败回滚
	mux.HandleFunc("POST /api/apps/{id}/deploy", a.tokenAuth(a.deploy))
	mux.HandleFunc("POST /api/apps/{id}/deploy/stream", a.tokenAuth(a.deployStream)) // SSE 实时日志流
	mux.HandleFunc("GET /api/apps/{id}/status", a.tokenAuth(a.appStatus))
	mux.HandleFunc("POST /api/apps/{id}/lifecycle", a.tokenAuth(a.appLifecycle))
	mux.HandleFunc("POST /api/apps/{id}/start-java", a.tokenAuth(a.startConfiguredJava))
	mux.HandleFunc("POST /api/apps/{id}/restart-java", a.tokenAuth(a.restartConfiguredJava))
	mux.HandleFunc("DELETE /api/apps/{id}", a.tokenAuth(a.undeploy))

	// 一键还原:列出历史备份,用指定备份制品重跑部署流水线(还原前自动备份当前版本,失败自动回滚)
	mux.HandleFunc("GET /api/apps/{id}/backups", a.tokenAuth(a.listBackups))
	mux.HandleFunc("GET /api/apps/{id}/releases", a.tokenAuth(a.listReleases)) // static 历史 release
	mux.HandleFunc("GET /api/apps/{id}/release", a.tokenAuth(a.releaseStatus)) // 权威幂等记录(SSE 断流对账)
	mux.HandleFunc("POST /api/apps/{id}/restore", a.tokenAuth(a.restore))
	mux.HandleFunc("POST /api/apps/{id}/restore/stream", a.tokenAuth(a.restoreStream)) // SSE 实时日志流

	// 应用运行时日志:跟随 systemd journal 实时流(SSE)
	mux.HandleFunc("GET /api/apps/{id}/logs/stream", a.tokenAuth(a.logStream))
	mux.HandleFunc("GET /api/apps/{id}/logs/download", a.tokenAuth(a.logDownload))      // 时间范围导出 gzip
	mux.HandleFunc("GET /api/apps/{id}/logs/file/stream", a.tokenAuth(a.logFileStream)) // 文件日志 tail(log_roots 白名单)
	mux.HandleFunc("GET /api/apps/{id}/logs/history/files", a.tokenAuth(a.logHistoryFiles))
	mux.HandleFunc("GET /api/apps/{id}/logs/history", a.tokenAuth(a.searchLogHistory))

	// Agent 自更新:Console 推送新二进制 → 校验架构/sha/自检 → 原子替换自身 → self-exec 就地重启
	mux.HandleFunc("POST /api/self-update", a.tokenAuth(a.selfUpdate))

	addr := fmt.Sprintf("%s:%d", cfg.Server.Addr, cfg.Server.Port)
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	a.startSystemSampler(sigCtx, func() SystemInfo {
		return readSystem(a.diskProbePath())
	})
	go func() {
		<-sigCtx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutCtx); err != nil {
			log.Printf("[server] 优雅退出超时/失败: %v", err)
		}
	}()
	if cfg.Security.tlsEnabled() {
		// HTTPS:加密传输中的 Bearer token。cert/key 由运维签发(自签或内网 CA),Console 侧登记 https://。
		log.Printf("Mooncell Agent %s 运行于 https://%s (TLS)", agentVersion, addr)
		if err := srv.ListenAndServeTLS(cfg.Security.TLSCert, cfg.Security.TLSKey); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("[server] %v", err)
		}
		return
	}
	log.Printf("Mooncell Agent %s 运行于 http://%s", agentVersion, addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("[server] %v", err)
	}
}

func (a *agent) logCaps() {
	for _, c := range a.caps {
		state := "未检测到"
		if c.OK {
			state = c.Ver
		}
		log.Printf("[cap] %-8s %s", c.Label, state)
	}
}

// ping 连通性测试 + token 校验,Console「连通性测试」按钮调用。
func (a *agent) ping(w http.ResponseWriter, r *http.Request) {
	host, _ := os.Hostname()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"agent":      host,
		"version":    agentVersion,
		"instanceId": agentInstanceID,
		"os":         runtime.GOOS + "/" + runtime.GOARCH,
		"uptime":     int(time.Since(a.started).Seconds()),
		"time":       time.Now().UnixMilli(),
	})
}

func (a *agent) capabilities(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"capabilities": a.caps})
}

func (a *agent) system(w http.ResponseWriter, r *http.Request) {
	sample := a.systemInfo.Load()
	if sample == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"code": "SYSTEM_SAMPLE_PENDING", "error": "系统指标采样尚未完成",
		})
		return
	}
	writeJSON(w, http.StatusOK, sample)
}

// diskProbePath 选磁盘水位探测点:优先备份目录所在分区,不存在则退回根分区。
func (a *agent) diskProbePath() string {
	if d := a.cfg.Paths.BackupDir; d != "" {
		if _, err := os.Stat(d); err == nil {
			return d
		}
	}
	return "/"
}
