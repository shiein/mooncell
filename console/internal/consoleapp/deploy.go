package consoleapp

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
)

// nginxContainerRe 与 Agent 端 containerNameRe 保持一致:Docker 容器名/ID 形态校验,守住「reload 参数只追加合法标识符」。
var nginxContainerRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

var appIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func validAppID(id string) bool { return appIDRe.MatchString(id) }

// 部署/还原:前端只提交 制品 + version + releaseId,不再组装 Agent 配置。
// Console 据已保存的类型化应用配置(entity kind=app)在服务端生成 Agent 请求,
// 关闭「前端可注入任意 binPath/reloadCmd 等」的信任面;releaseId 提供幂等。

// appTypeRunners 是各部署类型允许的 Runner(服务端校验用,须与前端 DEPLOY_TYPES 对齐)。
var appTypeRunners = map[string][]string{
	"native-binary": {"systemd", "pm2", "nohup"},
	"java-jar":      {"systemd", "pm2", "nohup"},
	"python":        {"systemd", "pm2", "nohup"},
	"node":          {"pm2", "systemd", "nohup"},
	"static-nginx":  {"软链", "无进程"},
	"tomcat-war":    {"tomcat"},
	"tongweb-war":   {"tongweb"},
}

func strInSlice(s string, ss []string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// validateAppConfig 服务端校验应用配置:类型/Runner/路径形态/数值范围/agentId 可解析。
// 阻止经写入口写入坏配置(绕过配置页预检)。返回错误信息;ok=false 时拒绝落库。
func (a *api) validateAppConfig(raw json.RawMessage) (string, bool) {
	var app appConfig
	if err := json.Unmarshal(raw, &app); err != nil {
		return "配置 JSON 解析失败", false
	}
	if strings.TrimSpace(app.Name) == "" {
		return "应用名不能为空", false
	}
	runners, ok := appTypeRunners[app.Type]
	if !ok {
		return "未知部署类型: " + app.Type, false
	}
	if app.Runner == "" || !strInSlice(app.Runner, runners) {
		return "Runner 不属于该类型: " + app.Runner, false
	}
	if appBinPath(app) == "" {
		return "制品/目标路径不能为空", false
	}
	if app.Type == "tongweb-war" {
		warPath := appBinPath(app)
		if !filepath.IsAbs(warPath) {
			return "TongWeb WAR 目标路径必须是绝对路径", false
		}
		if !strings.EqualFold(filepath.Ext(warPath), ".war") {
			return "TongWeb WAR 目标路径必须包含 .war 文件名", false
		}
		if app.Reload {
			return "TongWeb 自动部署不允许配置 reload/restart", false
		}
	}
	if app.Port < 0 || app.Port > 65535 {
		return "端口越界(0–65535)", false
	}
	// backupKeep 已固定为 10(服务端部署时强制),不再校验用户传入值;兼容旧数据中的任意数。
	agent := a.resolveAgentByID(app.AgentID)
	if agent == nil {
		return "目标 Agent 不存在: " + app.AgentID, false
	}
	if app.AppLockID != "" && !usableLockAgent(agent) {
		return "已锁定应用的目标 Agent 必须配置连接密钥", false
	}
	if app.Stage != "" && !validStages[app.Stage] {
		return "未知环境分组(仅 dev/test/prod): " + app.Stage, false
	}
	// static-nginx 的 Docker 容器名(可选):非空则须为合法容器名,与 Agent 端 reload 校验一致(fail-closed)。
	if c := strings.TrimSpace(app.NginxContainer); c != "" && !nginxContainerRe.MatchString(c) {
		return "nginx 容器名非法(仅字母数字与 _ . -,首字符字母数字): " + c, false
	}
	// pm2 接管进程名(可选):只在 pm2 runner 下有意义,且须为合法名(与 Agent 端校验一致,fail-closed)。
	if n := strings.TrimSpace(app.Pm2Name); n != "" {
		if app.Runner != "pm2" {
			return "pm2 接管进程名仅在 Runner=pm2 时可用", false
		}
		if !nginxContainerRe.MatchString(n) {
			return "pm2 进程名非法(仅字母数字与 _ . -,首字符字母数字): " + n, false
		}
	}
	for _, p := range app.LogPaths {
		if strings.TrimSpace(p) == "" {
			return "日志路径含空项", false
		}
	}
	// envVars 校验:name 非空、不得重名(重名会在拍平时互相覆盖,与用户预期不符)。
	seen := map[string]bool{}
	for _, e := range app.EnvVars {
		if strings.TrimSpace(e.Name) == "" {
			return "环境变量名不能为空", false
		}
		if seen[e.Name] {
			return "环境变量名重复: " + e.Name, false
		}
		seen[e.Name] = true
	}
	// 健康检查方式 fail-closed:显式选了方式就必须给出可用目标,杜绝"选了 HTTP/端口却因空值/0
	// 被 healthSpec 静默降级为仅进程存活"——那样部署只看进程 active 即判成功,与用户预期不符。
	if app.Type == "tongweb-war" && app.HealthType != "HTTP 200" {
		return "TongWeb WAR 必须配置 HTTP 200 健康检查", false
	}
	switch app.HealthType {
	case "", "进程存活", "无": // 空(历史数据回退旧推断)或显式不探活:无需目标
	case "HTTP 200":
		h := strings.TrimSpace(app.Health)
		u, err := url.ParseRequestURI(h)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return "健康检查方式为 HTTP 200 时,目标须为有效的 http(s):// URL", false
		}
		if u.User != nil {
			return "健康检查 URL 不允许包含用户名或密码", false
		}
	case "端口探活":
		if app.Type == "static-nginx" || app.Port <= 0 {
			return "健康检查方式为端口探活时,须填写有效端口", false
		}
	default:
		return "未知健康检查方式: " + app.HealthType, false
	}
	return "", true
}

// putAppConfig 处理 PUT /api/apps/{id}/config:类型化应用配置写入口(校验后落库),
// 取代通用 PUT /api/data/app/{id}——杜绝绕过校验写脏配置。
func (a *api) putAppConfig(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	defer r.Body.Close()
	if !validAppID(id) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "应用 id 非法"})
		return
	}
	var m map[string]any
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&m); err != nil || m == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
		return
	}
	m["id"] = id                      // 实体 id 以路径为准,防 body 改 id
	m["backupKeep"] = backupKeepFixed // 滚动保留固定 10 份,忽略客户端传入
	delete(m, "javaLaunchDigest")
	delete(m, "javaLaunchApplied")
	delete(m, "cpuHost")
	delete(m, "agentName")
	delete(m, "tags")
	delete(m, "appLockID")
	delete(m, "operationLocked")
	delete(m, "operationUnlocked")
	delete(m, "operationLockUnavailable")
	confirmUnverifiedTarget, _ := m["confirmUnverifiedJavaTarget"].(bool)
	delete(m, "confirmUnverifiedJavaTarget")
	stripEnvHasValue(m) // hasValue 是读投影加的标记,不落库
	// 目标路径唯一性检查依赖“扫描全部应用 → 落库”的原子性；否则两个并发创建可同时看不到对方。
	var unlockEntity func()
	lockConfig := func() {
		a.appConfigMu.Lock()
		unlockEntity = a.lockAppEntity(id)
	}
	unlockConfig := func() {
		if unlockEntity != nil {
			unlockEntity()
			unlockEntity = nil
			a.appConfigMu.Unlock()
		}
	}
	lockConfig()
	defer unlockConfig()
	// 与部署/启停/巡检写回同锁。对已存在应用:①保留 secret 原值——读路径已抹掉 secret 明文,
	// 前端保存带回空值,空值语义为"保留原值"(要改则填新值);②保留服务端权威运行态字段——
	// 前端改配置会把整份 app(含 hydrate 来的 status/pid/version 等旧运行态)发来,整段覆盖会
	// 冲掉部署/巡检刚更新的运行态。新建应用无既有实体,按原样落库。
	old, hasOld := a.store.getEntity("app", id)
	if !hasOld {
		if _, err := a.store.trashedApp(id); err == nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "应用 ID 已在回收站，请从回收站还原"})
			return
		} else if err != sql.ErrNoRows {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "无法查询应用回收站"})
			return
		}
	}
	targetChanged, forcedMigration := false, false
	if hasOld {
		var lock appOperationLock
		if json.Unmarshal(old, &lock) != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "应用配置损坏"})
			return
		}
		if !a.checkAppUnlock(w, r, id, lock) {
			return
		}
		preserveSecretValues(old, m)
	}
	raw, err := json.Marshal(m)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "序列化失败"})
		return
	}
	if hasOld {
		merged, err := mergePreserveRuntime(old, m)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "合并配置失败"})
			return
		}
		raw = merged
	}
	if msg, ok := a.validateAppConfig(raw); !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "配置校验未通过:" + msg})
		return
	}
	if hasOld {
		var current, next appConfig
		if json.Unmarshal(old, &current) == nil && json.Unmarshal(raw, &next) == nil &&
			current.Type == "java-jar" && javaTargetChanged(current, next) {
			if !a.beginAppOp(id, true) {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "有应用操作正在执行，请稍后再修改 Java 启动目标"})
				return
			}
			defer a.unmarkBusy(id)
			origin := a.resolveAgentByID(current.AgentID)
			unlockConfig()
			message, unverified := verifyJavaTargetStopped(origin, id, current)
			lockConfig()
			fresh, exists := a.store.getEntity("app", id)
			if !exists || !bytes.Equal(fresh, old) || a.resolveAgentByID(current.AgentID) != origin {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "应用或原 Agent 配置已变更，请刷新后重试"})
				return
			}
			if !a.checkAppUnlock(w, r, id, appOperationLock{ID: current.AppLockID, AgentID: current.AgentID}) {
				return
			}
			if message != "" && (!unverified || !confirmUnverifiedTarget) {
				code := "JAVA_TARGET_RUNNING"
				if unverified {
					code = "JAVA_TARGET_UNVERIFIED"
				}
				writeJSON(w, http.StatusConflict, map[string]string{"error": message, "code": code})
				return
			}
			if message, ok := a.validateAppConfig(raw); !ok {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "配置校验未通过:" + message})
				return
			}
			targetChanged, forcedMigration = true, unverified
			var changed map[string]any
			if err := json.Unmarshal(raw, &changed); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "解析迁移配置失败"})
				return
			}
			for _, field := range []string{"pid", "lastCheck", "lastCheckActive", "cpuHost"} {
				delete(changed, field)
			}
			changed["status"], changed["cpu"], changed["mem"], changed["uptime"] = "stopped", "—", "—", "—"
			changed["javaLaunchDigest"] = ""
			raw, err = json.Marshal(changed)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "序列化迁移配置失败"})
				return
			}
		}
	}
	if msg, err := a.validateTongWebTargetUnique(id, raw); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "检查部署目标冲突失败"})
		return
	} else if msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
		return
	}
	if err := a.store.putEntity("app", id, raw); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "写入失败"})
		return
	}
	if forcedMigration {
		a.store.appendAudit(a.sessionUser(r), "迁移 Java 应用", id, "管理员确认原目标已停止或退役")
	}
	if targetChanged {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "app": redactAppSecrets(raw)})
		return
	}
	if m["type"] == "java-jar" {
		var projected struct {
			Applied *bool `json:"javaLaunchApplied,omitempty"`
		}
		_ = json.Unmarshal(redactAppSecrets(raw), &projected)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "javaLaunchApplied": projected.Applied})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// serverOwnedAppFields 是运行态、应用锁和独立入口维护的应用标签。
// 配置写入必须保留这些字段的既有值,不能被前端表单快照(整份 app)覆盖。
var serverOwnedAppFields = []string{
	"status", "pid", "cpu", "cpuHost", "mem", "uptime", "version",
	"lastDeploy", "lastCheck", "lastCheckActive", "javaLaunchDigest",
	"appLockID", "tags",
}

// mergePreserveRuntime 以新配置 m 为基底,把既有实体 old 里的运行态字段覆盖回去:配置字段取新值,
// 运行态字段以服务端既有为准。old 中不存在的运行态字段从结果删除,避免前端夹带的旧运行态值残留。
func mergePreserveRuntime(old json.RawMessage, m map[string]any) (json.RawMessage, error) {
	var oldM map[string]any
	if err := json.Unmarshal(old, &oldM); err != nil {
		return nil, err
	}
	for _, f := range serverOwnedAppFields {
		if v, ok := oldM[f]; ok {
			m[f] = v
		} else {
			delete(m, f)
		}
	}
	// 老记录没有部署指纹。比较实际下发的启动参数，保留明确的待生效状态。
	if _, recorded := m["javaLaunchDigest"]; !recorded && m["type"] == "java-jar" {
		candidate, err := json.Marshal(m)
		if err != nil {
			return nil, err
		}
		var before, after appConfig
		if json.Unmarshal(old, &before) == nil && json.Unmarshal(candidate, &after) == nil &&
			javaLaunchDigest(before) != javaLaunchDigest(after) {
			m["javaLaunchDigest"] = ""
		}
	}
	return json.Marshal(m)
}

// appConfig 是应用实体里部署相关的字段(前端 addApp 落库的形态)。
type appConfig struct {
	ID             string            `json:"id"`
	AppLockID      string            `json:"appLockID"`
	Name           string            `json:"name"`
	Type           string            `json:"type"`
	Runner         string            `json:"runner"`
	Path           string            `json:"path"`
	Workdir        string            `json:"workdir"`
	Health         string            `json:"health"`
	HealthType     string            `json:"healthType"` // HTTP 200 / 端口探活 / 进程存活 / 无;决定 healthSpec 生成何种探活
	Port           int               `json:"port"`       // 应用端口,用于"端口探活"健康检查
	Interp         string            `json:"interp"`
	Jvm            string            `json:"jvm"`
	AppArgs        string            `json:"appArgs"` // Java JAR 应用参数，位于 JAR 路径之后
	User           string            `json:"user"`
	AgentID        string            `json:"agentId"`
	BackupKeep     float64           `json:"backupKeep"`
	Reload         bool              `json:"reload"`         // static/tomcat:部署后是否触发 reload 钩子;TongWeb 不重启容器
	NginxContainer string            `json:"nginxContainer"` // static-nginx:nginx 为 Docker 部署时的容器名(空=宿主机 nginx,走 nginx -s reload)
	Pm2Name        string            `json:"pm2Name"`        // pm2 接管模式:填已有 pm2 进程名/ID 则部署只 pm2 restart 它、不写 ecosystem;空=Mooncell 托管
	LogPaths       []string          `json:"logPaths"`       // 该应用声明的日志文件路径(文件 tail 授权白名单)
	Env            map[string]string `json:"env"`            // 旧形态:平铺 env(历史数据兼容,下发 Agent 用)
	EnvVars        []EnvVar          `json:"envVars"`        // 新形态:带 secret 标记的结构化 env;下发时拍平到 Env,secret 值在前端掩码、不进审计明文
	Stage          string            `json:"stage"`          // 环境分组:dev/test/prod(空=prod);仅用于分组/筛选,不影响部署行为
}

// agentConfigKey 把空 agentId 与 default 归一，并优先按 Agent 地址识别同一节点，避免同一 Agent
// 被注册成两个别名后绕过目标冲突检查。
func (a *api) agentConfigKey(agentID string) string {
	id := strings.TrimSpace(agentID)
	if id == "" {
		id = "default"
	}
	if cl := a.resolveAgentByID(id); cl != nil && strings.TrimSpace(cl.base) != "" {
		return "addr:" + strings.TrimRight(cl.base, "/")
	}
	return "id:" + id
}

// validateTongWebTargetUnique 防止两个逻辑应用管理同一 Agent 上的同一 WAR。否则各自的备份、
// 版本和回滚链会互相覆盖。前后端应分别使用不同完整 WAR 路径。
func (a *api) validateTongWebTargetUnique(id string, raw json.RawMessage) (string, error) {
	var candidate appConfig
	if err := json.Unmarshal(raw, &candidate); err != nil {
		return "", err
	}
	raws, err := a.store.appsRaw()
	if err != nil {
		return "", err
	}
	target := filepath.Clean(appBinPath(candidate))
	agentKey := a.agentConfigKey(candidate.AgentID)
	for _, existingRaw := range raws {
		var existing appConfig
		if err := json.Unmarshal(existingRaw, &existing); err != nil {
			return "", err
		}
		if existing.ID == id || a.agentConfigKey(existing.AgentID) != agentKey {
			continue
		}
		if candidate.Type != "tongweb-war" && existing.Type != "tongweb-war" {
			continue
		}
		if filepath.Clean(appBinPath(existing)) == target {
			name := existing.Name
			if name == "" {
				name = existing.ID
			}
			return "TongWeb WAR 目标路径已由应用 " + name + " 管理，请为前后端配置不同 WAR 文件路径", nil
		}
	}
	return "", nil
}

// EnvVar 是单条环境变量:name 唯一,value 为明文(内网落盘可接受),secret=true 时前端掩码回显、
// 不进审计/日志明文。下发 Agent 时一律拍平为 name→value(Agent 侧无敏感概念,仅作进程环境)。
type EnvVar struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Secret bool   `json:"secret"`
}

// envVarItems 从 app 实体 map 取出 envVars 列表(每项仍是 map[string]any),非法形态返回 nil。
func envVarItems(m map[string]any) []any {
	ev, _ := m["envVars"].([]any)
	return ev
}

// evStr 从 envVar 项安全取字符串字段。
func evStr(e map[string]any, k string) string {
	s, _ := e[k].(string)
	return s
}

// redactAppSecrets 把 app 实体里 secret=true 的 envVar 值抹成空并标 hasValue,供读路径投影——
// secret 明文绝不经 /api/data 等读接口外泄给任何角色。非 app / 无 secret 时原样返回。
// 展示无需明文;编辑走"空值=保留原值"(见 preserveSecretValues),故所有角色一律抹除。
func redactAppSecrets(raw json.RawMessage) json.RawMessage {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return raw
	}
	changed := false
	if id, ok := m["appLockID"].(string); ok && id != "" {
		m["operationLocked"] = true
	}
	if _, ok := m["appLockID"]; ok {
		delete(m, "appLockID")
		changed = true
	}
	if digest, ok := m["javaLaunchDigest"].(string); ok {
		delete(m, "javaLaunchDigest")
		var app appConfig
		if json.Unmarshal(raw, &app) == nil && app.Type == "java-jar" {
			m["javaLaunchApplied"] = digest != "" && digest == javaLaunchDigest(app)
		}
		changed = true
	}
	for _, item := range envVarItems(m) {
		e, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if sec, _ := e["secret"].(bool); sec {
			e["hasValue"] = evStr(e, "value") != ""
			e["value"] = ""
			changed = true
		}
	}
	if !changed {
		return raw
	}
	if b, err := json.Marshal(m); err == nil {
		return b
	}
	return raw
}

// preserveSecretValues 把新配置 m 里 secret=true 且 value 为空的 envVar,用既有实体 old 中同名 secret 的
// 值补回:读路径已抹明文,前端保存带回空值即"保留原值";填了新值则以新值为准。
func preserveSecretValues(old json.RawMessage, m map[string]any) {
	var oldM map[string]any
	if json.Unmarshal(old, &oldM) != nil {
		return
	}
	oldSecret := map[string]string{}
	for _, item := range envVarItems(oldM) {
		if e, ok := item.(map[string]any); ok {
			if sec, _ := e["secret"].(bool); sec {
				if n := evStr(e, "name"); n != "" {
					oldSecret[n] = evStr(e, "value")
				}
			}
		}
	}
	for _, item := range envVarItems(m) {
		e, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if sec, _ := e["secret"].(bool); sec && evStr(e, "value") == "" {
			if v, ok := oldSecret[evStr(e, "name")]; ok {
				e["value"] = v
			}
		}
	}
}

// stripEnvHasValue 移除 envVars 各项的 hasValue(读投影字段,不落库)。
func stripEnvHasValue(m map[string]any) {
	for _, item := range envVarItems(m) {
		if e, ok := item.(map[string]any); ok {
			delete(e, "hasValue")
		}
	}
}

// flattenEnv 把结构化 envVars 拍平为 name→value map(下发 Agent 用)。
// 优先用 envVars(新形态);为空时回退旧 Env map(历史数据兼容)。重名以靠后者覆盖(与 map 语义一致)。
func flattenEnv(app appConfig) map[string]string {
	if len(app.EnvVars) == 0 {
		return app.Env
	}
	out := make(map[string]string, len(app.EnvVars))
	for _, e := range app.EnvVars {
		if n := strings.TrimSpace(e.Name); n != "" {
			out[n] = e.Value
		}
	}
	return out
}

// validStages 是允许的环境分组值(空串视为 prod,在校验里放行)。
var validStages = map[string]bool{"dev": true, "test": true, "prod": true}

// agentDeployConfig 是 Console 下发给 Agent 的配置形态。fingerprint 也从同一结构派生,
// 防止构造请求与本地幂等短路使用两套字段而漂移。
type agentDeployConfig struct {
	Name           string            `json:"name"`
	Type           string            `json:"type"`
	BinPath        string            `json:"binPath"`
	Workdir        string            `json:"workdir"`
	Runner         string            `json:"runner"`
	Interpreter    string            `json:"interpreter"`
	Args           string            `json:"args,omitempty"`
	JvmArgs        string            `json:"jvmArgs,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	User           string            `json:"user"`
	Health         string            `json:"health"`
	Version        string            `json:"version"`
	ReleaseID      string            `json:"releaseId"`
	ExpectedSha256 string            `json:"expectedSha256"`
	BackupKeep     int               `json:"backupKeep"`
	ReloadCmd      string            `json:"reloadCmd,omitempty"`
	ReloadArg      string            `json:"reloadArg,omitempty"` // reload 动作的受校验参数(如 nginx 容器名)
	Pm2Name        string            `json:"pm2Name,omitempty"`   // pm2 接管模式的已有进程名/ID(空=Mooncell 托管,用 deploy-<id>)
	LogPath        string            `json:"logPath,omitempty"`   // nohup runner:stdout/stderr 重定向目标日志文件
}

// reloadActionFor 按应用配置把「是否 reload」表意映射到 Agent 白名单内的固定动作名(+ 可选受校验参数)。
// 前端只能开关 bool / 填容器名,动作名由服务端按类型决定,前端无法注入任意动作;Agent 侧另有白名单 + 容器名二次校验。
// static-nginx 配了容器名 → 走 docker restart <容器名>(nginx 为 Docker 部署);否则宿主机 nginx -s reload。
func reloadActionFor(app appConfig) (cmd, arg string) {
	if !app.Reload {
		return "", ""
	}
	switch app.Type {
	case "static-nginx":
		if c := strings.TrimSpace(app.NginxContainer); c != "" {
			return "nginx-docker-restart", c
		}
		return "nginx-reload", ""
	case "tomcat-war":
		return "tomcat-restart", ""
	}
	return "", ""
}

// appBinPath 取应用落盘路径首段(static 的 path 可能含 " → release" 后缀)。
func appBinPath(app appConfig) string {
	if f := strings.Fields(app.Path); len(f) > 0 {
		return f[0]
	}
	return app.Path
}

// deployFingerprint 必须与 Agent releaseFingerprint 完全一致(字段、JSON key、顺序):
// 运行配置也进入指纹,避免同 releaseId 改 env/args/venv/reload/health 时误短路。
// 用于 Console 层短路前比对——指纹一致才返回缓存,否则放行给 Agent 做最终裁决。
// 部署 fpExtra 为空;还原传 "src=<backup>" 与 Agent 对齐。
func deployFingerprint(app appConfig, sha, version, fpExtra string) string {
	cfg := buildAgentDeployConfig(app, version, sha, "")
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

// backupKeepFixed 滚动备份固定保留份数(与 Agent backupKeepDefault 对齐)。
// 不再按应用可配:避免「展示份数 / Agent 实际保留 / Tab 计数」三处漂移。
const backupKeepFixed = 10

func buildAgentDeployConfig(app appConfig, version, expectedSha256, releaseID string) agentDeployConfig {
	cfg := agentDeployConfig{
		Name: app.Name, Type: app.Type, Runner: app.Runner, Interpreter: app.Interp,
		BinPath: appBinPath(app), Workdir: app.Workdir, User: app.User,
		Health: healthSpec(app), Version: version, ReleaseID: releaseID,
		ExpectedSha256: expectedSha256, BackupKeep: backupKeepFixed,
	}
	// static/tomcat 的部署后 reload 钩子:服务端按类型映射白名单动作名(+ 可选容器名,空则不下发)。
	// TongWeb 依赖 deployment 目录自动部署,不下发容器重启动作。
	if rc, ra := reloadActionFor(app); rc != "" {
		cfg.ReloadCmd = rc
		cfg.ReloadArg = ra
	}
	// nohup runner 不降权:服务端强制清空 user,避免已存陈旧值(老应用/API 直建/种子数据)漏到 Agent 被拒。
	// 与编辑表单(nohup 时清 user)对称——表单清、服务端剥、Agent 兜底拒,三层一致。
	if app.Runner == "nohup" {
		cfg.User = ""
	}
	// pm2 接管模式:仅 pm2 runner 下生效,透传已有进程名(Agent 据此 restart 而非写 ecosystem)。
	if app.Runner == "pm2" {
		cfg.Pm2Name = strings.TrimSpace(app.Pm2Name)
	}
	// nohup runner:把声明的首个日志文件作为 stdout/stderr 重定向目标,使在线 tail 与运行日志同源。
	if app.Runner == "nohup" && len(app.LogPaths) > 0 {
		cfg.LogPath = strings.TrimSpace(app.LogPaths[0])
	}
	// Java JAR 的应用参数与 JVM 参数分别传入两个 Runner 字段。
	if app.Type == "java-jar" {
		cfg.JvmArgs = app.Jvm
		cfg.Args = app.AppArgs
	} else {
		cfg.Args = app.Jvm
	}
	if env := flattenEnv(app); len(env) > 0 {
		cfg.Env = env
	}
	return cfg
}

func javaLaunchDigest(app appConfig) string {
	if app.Type != "java-jar" || (app.Runner == "pm2" && strings.TrimSpace(app.Pm2Name) != "") {
		return ""
	}
	cfg := buildAgentDeployConfig(app, "", "", "")
	b, _ := json.Marshal(struct {
		Agent, Runner, BinPath, JVM, Args, Workdir, User, LogPath string
		Env                                                       map[string]string
	}{
		Agent: app.AgentID, Runner: cfg.Runner, BinPath: cfg.BinPath, JVM: cfg.JvmArgs, Args: cfg.Args,
		Workdir: cfg.Workdir, User: cfg.User, LogPath: cfg.LogPath, Env: cfg.Env,
	})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func javaTargetChanged(current, next appConfig) bool {
	runner := func(r string) string {
		if r == "" {
			return "systemd"
		}
		return r
	}
	agent := func(id string) string {
		if id == "" {
			return "default"
		}
		return id
	}
	return runner(current.Runner) != runner(next.Runner) || agent(current.AgentID) != agent(next.AgentID) ||
		strings.TrimSpace(current.Pm2Name) != strings.TrimSpace(next.Pm2Name) || appBinPath(current) != appBinPath(next)
}

func verifyJavaTargetStopped(cl *agentClient, id string, current appConfig) (message string, unverified bool) {
	const unknown = "无法确认原 Agent 上的 Java 进程已停止。请恢复连接，或确认原服务已停止或主机已退役后迁移"
	if cl == nil {
		return unknown, true
	}
	query := url.Values{}
	addAppRunnerQuery(query, current.Runner, strings.TrimSpace(current.Pm2Name), appBinPath(current))
	path := "/api/apps/" + url.PathEscape(id) + "/status"
	if values := query.Encode(); values != "" {
		path += "?" + values
	}
	status, body, err := cl.get(path)
	var state agentLifecycleState
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &state) != nil || state.Active == nil {
		return unknown, true
	}
	if *state.Active || strInSlice(state.State, []string{"activating", "reloading", "deactivating", "auto-restart"}) {
		return "原 Runner 上的 Java 进程尚未停止，请先停止应用，再修改 Runner、Agent 或 JAR 路径", false
	}
	return "", false
}

// buildAgentConfig 据已存应用配置 + 本次 version + 制品 sha256 生成下发给 Agent 的部署配置 JSON。
// 返回 (配置 JSON, 目标 agentId)。binPath 取 path 首段(static 的 path 可能含 " → release")。
func buildAgentConfig(raw json.RawMessage, version, expectedSha256, releaseID string) ([]byte, string, error) {
	var app appConfig
	if err := json.Unmarshal(raw, &app); err != nil {
		return nil, "", err
	}
	cfg := buildAgentDeployConfig(app, version, expectedSha256, releaseID)
	b, err := json.Marshal(cfg)
	return b, app.AgentID, err
}

// appDeclaresLog 校验请求的日志文件路径是否在该应用已存配置声明的 logPaths 内。
//
// 信任边界:授权用户(含历史 operator/viewer)不能改 logPaths(那是 admin 的 manage 权限),
// 故只能 tail 管理员在应用配置中声明过的日志路径,符合"可部署可查看、不可改配置"。
// 对 admin 而言这不是提权:他们本就能改配置并部署。真正的穿越/越界由 Agent 端
// log_roots 白名单兜底(防路径穿越)。
//
// 匹配收紧为"必须绝对路径 + 规范化比对",fail-closed:相对路径/含 ../ 一律拒绝,规范化后精确相等才放行。
func (a *api) appDeclaresLog(id, path string) bool {
	raw, ok := a.store.getEntity("app", id)
	if !ok {
		return false
	}
	var app appConfig
	if json.Unmarshal(raw, &app) != nil {
		return false
	}
	return appConfigDeclaresLog(app, path)
}

func appConfigDeclaresLog(app appConfig, path string) bool {
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return false
	}
	for _, p := range app.LogPaths {
		if filepath.Clean(p) == clean {
			return true
		}
	}
	return false
}

// appPm2Name 取应用配置里的 pm2 接管进程名(trim);非接管/读不到返回空串。
// 供 status/lifecycle/logs 代理端点向 Agent 透传,使无状态 Agent 能定位用户的已有 pm2 进程。
func (a *api) appPm2Name(id string) string {
	if raw, ok := a.store.getEntity("app", id); ok {
		var app appConfig
		if json.Unmarshal(raw, &app) == nil {
			return strings.TrimSpace(app.Pm2Name)
		}
	}
	return ""
}

// appBinPathOf 取应用落盘路径(authoritative),供 nohup 启停/状态/下线向 Agent 透传以定位 pidfile/spec。
func (a *api) appBinPathOf(id string) string {
	if raw, ok := a.store.getEntity("app", id); ok {
		var app appConfig
		if json.Unmarshal(raw, &app) == nil {
			return appBinPath(app)
		}
	}
	return ""
}

// appRouting 据已存应用配置(authoritative)解析目标 Agent 客户端与 runner,
// 供日志/状态等接口服务端派生路由与 runner,不再信任前端传的 ?agent / ?runner。
// 应用未落库时退回配置内置 Agent(兼容尚未真机化的演示应用)。
func (a *api) appRouting(id string) (*agentClient, string) {
	raw, ok := a.store.getEntity("app", id)
	if !ok {
		return a.agent, ""
	}
	var app appConfig
	json.Unmarshal(raw, &app)
	return a.resolveAgentByID(app.AgentID), app.Runner
}

// requireAppRouting 与 appRouting 不同:应用必须已落库。运行日志这类只读接口也不能对
// 不存在的 id 回退默认 Agent,否则 viewer 可构造 deploy-<id> 读取任意托管单元日志。
func (a *api) requireAppRouting(w http.ResponseWriter, id string) (*agentClient, string, bool) {
	app, ok := a.requireAppConfig(w, id)
	if !ok {
		return nil, "", false
	}
	return a.resolveAgentByID(app.AgentID), app.Runner, true
}

func (a *api) requireAppConfig(w http.ResponseWriter, id string) (appConfig, bool) {
	var app appConfig
	raw, ok := a.store.getEntity("app", id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "应用不存在"})
		return app, false
	}
	if json.Unmarshal(raw, &app) != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "应用配置损坏"})
		return app, false
	}
	return app, true
}

// sha256Reader 流式计算 reader 的 sha256(十六进制)。
func sha256Reader(r io.Reader) string {
	h := sha256.New()
	io.Copy(h, r)
	return hex.EncodeToString(h.Sum(nil))
}

// healthSpec 决定下发给 Agent 的健康检查规格:
//   - 配了 http(s) URL → HTTP 探活(Agent 端 2xx/3xx 通过);
//   - 否则进程类有端口 → tcp://127.0.0.1:<port> 端口探活(UI 的"端口探活"由此真正落地);
//   - static-nginx 不做 TCP(无监听端口,由 reload + HTTP 判定),其它情况留空(退化为进程存活)。
//
// healthSpec 据 healthType 生成 Agent 健康检查规格(healthType 为权威):
//
//	HTTP 200 → health 的 http(s) URL;端口探活 → tcp://127.0.0.1:<port>;
//	进程存活 / 无 → 空 → Agent 跳过 HTTP/TCP 探活,仅判进程托管态(active/online)= 跳过健康检查。
//
// 历史数据无 healthType 时回退旧推断(health 含 http 前缀→HTTP,否则有端口→TCP),保持兼容。
func healthSpec(app appConfig) string {
	switch app.HealthType {
	case "无", "进程存活":
		return "" // 真正跳过探活(此前即便选这两项,只要 port>0 仍会被强制 TCP 探活,与预期不符)
	case "HTTP 200":
		if h := strings.TrimSpace(app.Health); strings.HasPrefix(h, "http://") || strings.HasPrefix(h, "https://") {
			return h
		}
		return "" // 选了 HTTP 但目标非法 → 退化为仅进程存活,不做必失败的空探活
	case "端口探活":
		if app.Type != "static-nginx" && app.Port > 0 {
			return fmt.Sprintf("tcp://127.0.0.1:%d", app.Port)
		}
		return ""
	}
	// 历史数据(无 healthType):沿用旧推断。
	if strings.HasPrefix(app.Health, "http://") || strings.HasPrefix(app.Health, "https://") {
		return app.Health
	}
	if app.Type != "static-nginx" && app.Port > 0 {
		return fmt.Sprintf("tcp://127.0.0.1:%d", app.Port)
	}
	return ""
}

// buildDeployBody 流式构造发给 Agent 的 multipart(config 字段 + artifact 文件),不整文件缓存进内存。
func buildDeployBody(configJSON []byte, file io.Reader) (*io.PipeReader, string) {
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	ct := mw.FormDataContentType()
	go func() {
		var err error
		defer func() { mw.Close(); pw.CloseWithError(err) }()
		if err = mw.WriteField("config", string(configJSON)); err != nil {
			return
		}
		fw, e := mw.CreateFormFile("artifact", "artifact")
		if e != nil {
			err = e
			return
		}
		_, err = io.Copy(fw, file)
	}()
	return pr, ct
}

// agentDeployStream 服务端部署:读已存应用配置 + 制品 + version/releaseId,生成 Agent 请求并透传 SSE。
func (a *api) agentDeployStream(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !a.tryBeginOp(id) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "应用正在移入回收站或 Console 正在自更新，请稍后重试"})
		return
	}
	defer a.unmarkBusy(id)
	defer r.Body.Close()
	if !a.requireAppUnlocked(w, r, id) {
		return
	}
	// 传输层硬上限:仅 ParseMultipartForm 的内存阈值不足以防 DoS,超大制品会先落临时盘撑爆磁盘。
	r.Body = http.MaxBytesReader(w, r.Body, a.maxUpload)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		if isMaxBytes(err) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": fmt.Sprintf("制品超过上限 %d MB", a.maxUpload>>20)})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "表单解析失败"})
		return
	}
	defer cleanupMultipart(r)
	version := r.FormValue("version")
	releaseID := r.FormValue("releaseId")
	uploadID := r.FormValue("uploadId")

	appRaw, ok := a.store.getEntity("app", id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "应用不存在,无法部署"})
		return
	}
	var app appConfig
	if json.Unmarshal(appRaw, &app) != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "应用配置损坏"})
		return
	}
	// 上传期间可能有人修改目标 Agent，按实际用于部署的配置重新核对。
	cl := a.resolveAgentByID(app.AgentID)
	if !a.checkAppUnlockTarget(w, r, id, appOperationLock{ID: app.AppLockID, AgentID: app.AgentID}, cl) {
		return
	}
	// 制品来源:uploadId(分块上传临时文件)> 本次 multipart artifact。
	var file interface {
		io.Reader
		io.Seeker
		io.Closer
	}
	switch {
	case uploadID != "":
		if sess, ok := a.getUpload(uploadID); ok {
			// 上传会话绑定的 appId 须与部署目标一致,防止用 A 应用授权上传后投到 B 应用。
			if sess.AppID != "" && sess.AppID != id {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "上传会话与目标应用不匹配"})
				return
			}
		}
		f, ok := a.openUploadArtifact(uploadID)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "上传未完成或会话不存在"})
			return
		}
		defer a.finishUpload(uploadID) // 部署消费后删会话与临时文件
		file = f
	default:
		f, _, err := r.FormFile("artifact")
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少 artifact 制品(或 uploadId)"})
			return
		}
		file = f
	}
	defer file.Close()
	// 服务端权威计算制品 sha256(不信任客户端传值),保证 Console→Agent 完整性;Agent 强校验。
	sha := sha256Reader(file)
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "制品读取失败"})
		return
	}

	// 幂等:同(部署 + 本 app + releaseId)已成功**且指纹一致**才短路返回缓存。
	// 指纹含制品 sha,故换了制品复用 releaseId 不会被 Console 误短路——放行给 Agent 做最终裁决。
	fp := deployFingerprint(app, sha, version, "")
	if releaseID != "" {
		if res, cfp, ok := a.store.getDeploy("deploy", id, releaseID); ok && res == "success" && cfp == fp {
			a.sseIdempotent(w, "部署", res, version)
			return
		}
	}

	cfgJSON, _, err := buildAgentConfig(appRaw, version, sha, releaseID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "生成部署配置失败"})
		return
	}
	if a.unknownAgent(w, cl) {
		return
	}

	body, ct := buildDeployBody(cfgJSON, file)
	resp, perr := cl.postStream("/api/apps/"+url.PathEscape(id)+"/deploy/stream", ct, body)
	a.streamAndAudit(w, r, cl, resp, perr, "部署", id, releaseID, fp, javaLaunchDigest(app))
}

// agentRestoreStream 服务端还原:读已存应用配置生成 Agent 请求(前端只提交 backup + version + releaseId)。
func (a *api) agentRestoreStream(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !a.tryBeginOp(id) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "应用正在移入回收站或 Console 正在自更新，请稍后重试"})
		return
	}
	defer a.unmarkBusy(id)
	defer r.Body.Close()
	if !a.requireAppUnlocked(w, r, id) {
		return
	}
	var req struct {
		Backup    string `json:"backup"`
		Version   string `json:"version"`
		ReleaseID string `json:"releaseId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
		return
	}
	appRaw, ok := a.store.getEntity("app", id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "应用不存在,无法还原"})
		return
	}
	// 幂等:同(还原 + 本 app + releaseId)已成功**且指纹一致**才短路。
	// 还原指纹含恢复源 src=<backup>,故同 releaseId 用不同备份还原不会被误短路——放行给 Agent 裁决。
	var app appConfig
	if json.Unmarshal(appRaw, &app) != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "应用配置损坏"})
		return
	}
	cl := a.resolveAgentByID(app.AgentID)
	if !a.checkAppUnlockTarget(w, r, id, appOperationLock{ID: app.AppLockID, AgentID: app.AgentID}, cl) {
		return
	}
	fp := deployFingerprint(app, "", req.Version, "src="+req.Backup)
	if releaseID := req.ReleaseID; releaseID != "" {
		if res, cfp, ok := a.store.getDeploy("restore", id, releaseID); ok && res == "success" && cfp == fp {
			a.sseIdempotent(w, "还原", res, req.Version)
			return
		}
	}
	cfgJSON, _, err := buildAgentConfig(appRaw, req.Version, "", req.ReleaseID) // 还原用 Agent 本地备份制品,无需上传 sha 校验
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "生成还原配置失败"})
		return
	}
	if a.unknownAgent(w, cl) {
		return
	}
	agentBody, _ := json.Marshal(map[string]any{"config": json.RawMessage(cfgJSON), "backup": req.Backup})
	resp, perr := cl.postStream("/api/apps/"+url.PathEscape(id)+"/restore/stream", "application/json", bytes.NewReader(agentBody))
	a.streamAndAudit(w, r, cl, resp, perr, "还原", id, req.ReleaseID, fp, "")
}

// sseIdempotent 对已成功的 releaseId 直接回一个 SSE done(幂等跳过,不重复部署)。
func (a *api) sseIdempotent(w http.ResponseWriter, action, result, version string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"result": result, "version": version, "idempotent": true})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	emit := func(event string, payload any) {
		b, _ := json.Marshal(payload)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
		flusher.Flush()
	}
	emit("step", map[string]any{"name": "幂等跳过", "ok": true, "logs": []string{"该 release 已成功" + action + ",跳过重复执行"}})
	emit("done", map[string]any{"result": result, "version": version, "idempotent": true})
}
