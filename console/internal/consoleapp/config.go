package consoleapp

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io/fs"
	"log"
	"net"
	"os"
	"strings"

	"github.com/BurntSushi/toml"
)

// Config 对应 config.toml;缺省值在 loadConfig 里给出,配置文件可只覆盖部分字段。
type Config struct {
	Server   ServerConfig   `toml:"server"`
	Database DatabaseConfig `toml:"database"`
	Session  SessionConfig  `toml:"session"`
	Admin    AdminConfig    `toml:"admin"`
	Agent    AgentConfig    `toml:"agent"`
	Cabinet  CabinetConfig  `toml:"cabinet"`
	// LegacyArtifact 仅用于升级时定位并清理已下线的制品仓库存量；不再提供任何制品仓库功能。
	LegacyArtifact   LegacyArtifactConfig   `toml:"artifact"`
	AgentBin         AgentBinConfig         `toml:"agent_bin"`
	Demo             DemoConfig             `toml:"demo"`
	Deploy           DeployUpload           `toml:"deploy"`
	Audit            AuditConfig            `toml:"audit"`
	Monitor          MonitorConfig          `toml:"monitor"`
	Security         SecurityConfig         `toml:"security"`
	DataResource     DataResourceConfig     `toml:"data_resource"`
	ServerOperations ServerOperationsConfig `toml:"server_operations"`
	ETL              ETLConfig              `toml:"etl"`
	RemoteBrowser    RemoteBrowserConfig    `toml:"remote_browser"`
}

// RemoteBrowserConfig 对应 [remote_browser]：轻量远程浏览器模块（默认关闭）。
// 仅启用时校验 public_origin 与 sites_file；错误配置使本模块不可用并告警，不影响其他模块。
type RemoteBrowserConfig struct {
	Enabled               bool     `toml:"enabled"`
	PublicOrigin          string   `toml:"public_origin"`
	TrustedProxies        []string `toml:"trusted_proxies"`
	SitesFile             string   `toml:"sites_file"`
	MaxSessionsTotal      int      `toml:"max_sessions_total"`
	MaxSessionsPerUser    int      `toml:"max_sessions_per_user"`
	MaxTabs               int      `toml:"max_tabs"`
	StartupTimeoutSeconds int      `toml:"startup_timeout_seconds"`
	IdleTimeoutMinutes    int      `toml:"idle_timeout_minutes"`
	ReconnectSeconds      int      `toml:"reconnect_seconds"`
}

// ETLConfig 对应 [etl]：数据集成模块（转换 / 作业 / 调度）。仅管理员可见。
// 连接密码用独立密钥文件加密落库（默认与数据库同目录 mooncell-etl.key），须与数据库一起备份。
type ETLConfig struct {
	Enabled           bool   `toml:"enabled"`
	KeyFile           string `toml:"key_file"`
	MaxConcurrentRuns int    `toml:"max_concurrent_runs"`
	RunLogLimit       int    `toml:"run_log_limit"`
	RetentionDays     int    `toml:"retention_days"`
	KeepPerDefinition int    `toml:"keep_per_definition"`
	TempDir           string `toml:"temp_dir"`
	// FileRoot：csv_input/csv_output 的相对路径根目录（R1-B1），默认 <数据库目录>/etl-files。
	FileRoot string `toml:"file_root"`
	// HTTPAllowLoopback：HTTP 类步骤是否允许访问回环/链路本地地址（R1-m3），默认 false。
	HTTPAllowLoopback bool `toml:"http_allow_loopback"`
}

// ServerOperationsConfig 对应 [server_operations]：远程 Linux SSH/SFTP 运维。
// 默认 enabled=false，升级后须管理员确认 HTTPS/网络/授权后再开启。
type ServerOperationsConfig struct {
	Enabled bool `toml:"enabled"`

	ConnectTimeoutSeconds int `toml:"connect_timeout_seconds"`
	IdleTimeoutMinutes    int `toml:"idle_timeout_minutes"`
	MaxSessionHours       int `toml:"max_session_hours"`
	MaxSessionsPerUser    int `toml:"max_sessions_per_user"`
	MaxSessionsTotal      int `toml:"max_sessions_total"`

	SFTPMaxUploadMB         int `toml:"sftp_max_upload_mb"`
	SFTPMaxDownloadMB       int `toml:"sftp_max_download_mb"`
	SFTPMaxTransfersPerUser int `toml:"sftp_max_transfers_per_user"`
	SFTPMaxTransfersTotal   int `toml:"sftp_max_transfers_total"`
	TransferResumeHours     int `toml:"transfer_resume_hours"`

	ZmodemMaxTransferMB int `toml:"zmodem_max_transfer_mb"`
}

// LegacyArtifactConfig 兼容读取旧版 [artifact].dir，供一次性移除旧表与落盘字节。
// 保留这个窄配置映射可清理自定义目录，避免功能删除后永久遗留不可管理的大文件。
type LegacyArtifactConfig struct {
	Dir string `toml:"dir"`
}

// SecurityConfig:传输安全硬化。RequireTLSAgents 开启后拒绝注册非 loopback 的明文(http)Agent——
// 共享 token 明文过网即近 root 暴露。默认 false(不破坏现有 http 远端 Agent);置 true 需先把远端 Agent
// 切到 https(见 agent 侧 security.tls_cert/tls_key)或反代 TLS 终端。
type SecurityConfig struct {
	RequireTLSAgents bool   `toml:"require_tls_agents"`
	AgentCAFile      string `toml:"agent_ca_file"`
	agentRoots       *x509.CertPool
}

// DataResourceConfig:数据资源模块配置。ImportMaxMB 是 CSV/XLSX 导入上限。
type DataResourceConfig struct {
	ImportMaxMB int `toml:"import_max_mb"`
}

// MonitorConfig:部署后持续健康巡检 + Agent 资源指标留存。
// IntervalSeconds<=0 关闭巡检(回滚开关);MetricsKeepHours 是指标时序保留窗口(小时)。
type MonitorConfig struct {
	IntervalSeconds  int `toml:"interval_seconds"`
	MetricsKeepHours int `toml:"metrics_keep_hours"`
}

// AuditConfig.Keep 是审计记录的保留条数:append-only 无限增长,每小时裁剪只留最近 Keep 条,
// 更早的记录被清理(<=0 表示不裁剪)。hydrate 仅下发最近一窗,更早记录经 GET /api/audit 分页查。
type AuditConfig struct {
	Keep int `toml:"keep"`
}

// AgentBinConfig:Agent 升级包(按架构)的存储目录,默认 agentbin。
type AgentBinConfig struct {
	Dir string `toml:"dir"`
}

// DeployUpload:部署制品上传的传输层硬上限(MB)。仅内存阈值不足以防 DoS——
// 必须在传输层用 MaxBytesReader 截断,否则超大制品会先落 Console 临时盘撑爆磁盘。
type DeployUpload struct {
	MaxUploadMB int `toml:"max_upload_mb"`
}

// DemoConfig:是否把前端 INITIAL_* 种子数据写库(演示用)。生产默认关,空库即全真实。
type DemoConfig struct {
	Seed bool `toml:"seed"`
}

// CabinetConfig 文件柜:二进制落盘目录 + 是否允许匿名(免登录)上传 + 单文件上限(MB)。
type CabinetConfig struct {
	Dir         string `toml:"dir"`
	AnonUpload  bool   `toml:"anon_upload"`
	MaxUploadMB int    `toml:"max_upload_mb"` // 单文件上限(MB),默认 300;部署大制品建议调高并提示上传方
}

// AgentConfig 是 Console 连接 Agent 的地址与共享 token(单机版默认指向本机 Agent)。
type AgentConfig struct {
	Addr       string `toml:"addr"`
	Token      string `toml:"token"`
	requireTLS bool
	roots      *x509.CertPool
}

type ServerConfig struct {
	Addr    string `toml:"addr"`
	Port    int    `toml:"port"`
	TLSCert string `toml:"tls_cert"`
	TLSKey  string `toml:"tls_key"`
}

type DatabaseConfig struct {
	Path string `toml:"path"`
}

// SessionConfig.TTLHours 是会话「闲置超时」窗口(小时):真实用户交互滑动续期,
// 闲置满该时长自动失效；另有固定 3 小时绝对上限。配合 session cookie(关浏览器即清),无需 redis。
type SessionConfig struct {
	TTLHours int `toml:"ttl_hours"`
}

type AdminConfig struct {
	Username string `toml:"username"`
	Password string `toml:"password"`
}

const (
	defaultAdminPassword = "1qaz@WSX"
	defaultAgentToken    = "mc_ag_change_me"
)

func loadConfig(path string) *Config {
	cfg := &Config{
		Server:         ServerConfig{Addr: "127.0.0.1", Port: 8787},
		Database:       DatabaseConfig{Path: "mooncell.db"},
		Session:        SessionConfig{TTLHours: 1}, // 闲置 1 小时无动作自动退出(滑动续期)
		Admin:          AdminConfig{Username: "admin", Password: defaultAdminPassword},
		Agent:          AgentConfig{Addr: "127.0.0.1:9100", Token: defaultAgentToken},
		Cabinet:        CabinetConfig{Dir: "cabinet", MaxUploadMB: 300},
		LegacyArtifact: LegacyArtifactConfig{Dir: "artifacts"},
		Deploy:         DeployUpload{MaxUploadMB: 1024}, // 1GB:容纳常见 war/dist,又有界(分块上传是更优的长期方案)
		Audit:          AuditConfig{Keep: 5000},         // 审计保留最近 5000 条,每小时裁剪
		Monitor:        MonitorConfig{IntervalSeconds: 30, MetricsKeepHours: 24},
		DataResource:   DataResourceConfig{ImportMaxMB: 100},
		ETL:            ETLConfig{Enabled: true, MaxConcurrentRuns: 4, RunLogLimit: 5000, RetentionDays: 30, KeepPerDefinition: 200},
		// 服务器运维默认关闭；开启后暴露任意远程 shell，须确认 HTTPS 与授权模型。
		ServerOperations: ServerOperationsConfig{
			Enabled:                 false,
			ConnectTimeoutSeconds:   15,
			IdleTimeoutMinutes:      30,
			MaxSessionHours:         8,
			MaxSessionsPerUser:      3,
			MaxSessionsTotal:        30,
			SFTPMaxUploadMB:         1024,
			SFTPMaxDownloadMB:       2048,
			SFTPMaxTransfersPerUser: 2,
			SFTPMaxTransfersTotal:   10,
			TransferResumeHours:     24,
			ZmodemMaxTransferMB:     512,
		},
		// 远程浏览器默认关闭；首批试点采用保守限额，开启须配置 HTTPS public_origin 与 sites.toml。
		RemoteBrowser: RemoteBrowserConfig{
			Enabled:               false,
			SitesFile:             "/etc/mooncell-browser/sites.toml",
			MaxSessionsTotal:      1,
			MaxSessionsPerUser:    1,
			MaxTabs:               3,
			StartupTimeoutSeconds: 15,
			IdleTimeoutMinutes:    15,
			ReconnectSeconds:      30,
		},
	}
	// 文件不存在 → 只允许本地回环默认配置;文件存在但解析失败(语法错误/权限等)→ 直接退出。
	// 显式对外监听时若仍使用周知默认密码/token,同样拒绝启动。
	if _, err := toml.DecodeFile(path, cfg); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			log.Printf("[config] 未找到 %s,使用仅本机可访问的内置默认配置", path)
		} else {
			log.Fatalf("[config] 解析 %s 失败(拒绝以默认凭据启动): %v", path, err)
		}
	}
	if reason := unsafeConsoleConfigReason(cfg); reason != "" {
		log.Fatalf("[config] 拒绝以不安全配置对外启动: %s", reason)
	}
	if cfg.Server.TLSCert != "" {
		if _, err := tls.LoadX509KeyPair(cfg.Server.TLSCert, cfg.Server.TLSKey); err != nil {
			log.Fatalf("[config] 加载 Console TLS 证书失败: %v", err)
		}
	}
	if cfg.Security.AgentCAFile != "" {
		pem, err := os.ReadFile(cfg.Security.AgentCAFile)
		if err != nil {
			log.Fatalf("[config] 读取 Agent CA 失败: %v", err)
		}
		roots, err := x509.SystemCertPool()
		if err != nil {
			log.Fatalf("[config] 读取系统 CA 失败: %v", err)
		}
		if !roots.AppendCertsFromPEM(pem) {
			log.Fatal("[config] security.agent_ca_file 没有可用的 PEM 证书")
		}
		cfg.Security.agentRoots = roots
	}
	return cfg
}

// externalBind 判定监听地址是否对外:只有 loopback 才视为本机安全。
// 反转旧逻辑(原仅认 ""/0.0.0.0/:: 为对外)——绑到 192.168.x.x/10.x.x.x 等内网具体 IP
// 同样是对外暴露,必须强制改凭据。主机名等无法证明是本机 → 保守判对外。
func externalBind(addr string) bool {
	s := strings.TrimSpace(addr)
	if s == "" {
		return true // 空 = 监听所有网卡
	}
	ip := net.ParseIP(s)
	if ip == nil {
		return true // 主机名等无法证明是本机 → 保守判对外
	}
	return !ip.IsLoopback()
}

func unsafeConsoleConfigReason(cfg *Config) string {
	if (cfg.Server.TLSCert == "") != (cfg.Server.TLSKey == "") {
		return "server.tls_cert 与 tls_key 必须同时配置"
	}
	if cfg.Security.RequireTLSAgents && isPlaintextNonLoopback(cfg.Agent.Addr) {
		return "security.require_tls_agents 开启时默认 Agent 地址不能是非 loopback 明文 http"
	}
	if !externalBind(cfg.Server.Addr) {
		return ""
	}
	if strings.TrimSpace(cfg.Admin.Password) == "" {
		return "server.addr 对外监听时管理员密码不能为空"
	}
	if cfg.Admin.Password == defaultAdminPassword {
		return "server.addr 对外监听时不能使用默认管理员密码"
	}
	if strings.TrimSpace(cfg.Agent.Token) == "" {
		return "server.addr 对外监听时 Agent token 不能为空(空 token 可被空 Bearer 绕过鉴权)"
	}
	if cfg.Agent.Token == defaultAgentToken {
		return "server.addr 对外监听时不能使用默认 Agent token"
	}
	return ""
}
