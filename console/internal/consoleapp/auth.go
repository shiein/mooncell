package consoleapp

import (
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"mooncell/console/internal/dataresource"
	"mooncell/console/internal/etl"
	etlstore "mooncell/console/internal/etl/store"
	"mooncell/console/internal/remotebrowser"
	"mooncell/console/internal/serverops"
)

const sessionCookie = "mc_sid"

// api 持有依赖,挂载各 HTTP handler。
type api struct {
	store            *Store
	agent            *agentClient            // 配置内的默认 Agent(id="default"/空)
	clients          map[string]*agentClient // 注册的远端 Agent 客户端缓存(按 id)
	clientsMu        sync.Mutex
	cabinetDir       string
	anonUpload       bool
	cabinetMaxBytes  int64  // 文件柜单文件上限(字节),来自 cabinet.max_upload_mb(默认 300MB)
	agentBinDir      string // Agent 升级包(按架构)的存储目录
	demoSeed         bool
	maxUpload        int64                     // 部署制品上传硬上限(字节);超出在传输层截断回 413
	uploads          map[string]*uploadSession // 分块上传会话(按 uploadId)
	uploadsMu        sync.Mutex
	busy             map[string]int // 在飞操作的应用(部署/还原/启停/下线)引用计数:健康巡检跳过,避免误判掉线。进程内状态 → Console 须单实例运行(见 README 约束)
	busyMu           sync.Mutex
	exclusiveAppOps  map[string]bool        // 与部署、启停、还原互斥的应用移入回收站操作，busyMu 保护
	appMu            map[string]*sync.Mutex // 按 app id 的实体写锁:串行化"读实体—改字段—写回",防部署/启停/巡检/配置四链路并发丢更新
	appMuMu          sync.Mutex
	appConfigMu      sync.Mutex        // 全局串行应用配置写入:重复部署目标检查与落库必须是一个临界区
	appEpoch         map[string]uint64 // 按 app id 的操作代际:每次启停/部署/还原/下线自增(markBusy 内);巡检据此丢弃陈旧回写。busyMu 保护
	draining         bool              // 自更新 draining:置位后 tryBeginOp 拒绝新操作,等在飞清零再 self-exec 重启。busyMu 保护
	requireTLSAgents bool              // 开启后拒绝注册非 loopback 明文 Agent(security.require_tls_agents)
	agentRoots       *x509.CertPool
	upgradeConfig    *Config
	loginLimiter     loginThrottle
	appUnlockLimiter loginThrottle
	selfUpdateMu     sync.Mutex            // Console 自更新全局串行:固定临时路径 <exe>.new 不能被并发推送互相踩
	agentBinMu       sync.Mutex            // 保护 Agent 升级包二进制与元数据 .json 的配对读写与原子替换
	dataResSvc       *dataresource.Service  // 数据资源模块服务（工作台事务回滚等）
	serverOps        *serverops.Service     // 服务器运维（SSH/SFTP）；nil 表示未启用
	etl              *etl.Service           // 数据集成；nil 表示未启用
	remoteBrowser    *remotebrowser.Service // 轻量远程浏览器；Enabled=false 时仅保留 schema 兼容
}

func (a *api) remoteBrowserCatalog() *remotebrowser.SiteCatalog {
	if a.remoteBrowser == nil {
		return nil
	}
	return a.remoteBrowser.Catalog()
}

func randomToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func isHTTPSRequest(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func (a *api) login(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
		return
	}
	username := strings.TrimSpace(body.Username)
	if username == "" || body.Password == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "用户名或密码不能为空"})
		return
	}
	now := time.Now()
	if !a.loginLimiter.allow(r.RemoteAddr, username, now) {
		w.Header().Set("Retry-After", "60")
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "登录尝试过多，请稍后再试"})
		return
	}
	if !a.store.verifyUser(username, body.Password) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "用户名或密码错误"})
		return
	}
	a.loginLimiter.clearAccount(username)

	token, _, err := a.store.createSession(username)
	if err != nil {
		// 常见原因:另一 Console 实例占着 sqlite 锁(双开/僵尸进程),或磁盘满。
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "创建会话失败(数据库忙或不可写)。请确认只运行一个 Console 实例后重试",
		})
		return
	}
	// 不设 Expires/MaxAge → session cookie:浏览器关闭即清除,重开必须重新登录。
	// 服务端另有闲置超时(滑动续期,见 userByToken),双重保证。
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   isHTTPSRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
	userID, _ := a.store.lookupUserID(username)
	role := a.store.userRole(username)
	writeJSON(w, http.StatusOK, map[string]any{
		"user":     username,
		"role":     role,
		"features": a.featureFlags(userID, username, role),
	})
}

func (a *api) logout(w http.ResponseWriter, r *http.Request) {
	// 先删除数据库 session 再失效工作台/连接池/SSH 会话与凭据租约，防竞态重建。
	var leaseID string
	if sess, _, ok := a.currentSession(r); ok {
		leaseID = sess.LeaseID
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		a.store.deleteSession(c.Value)
	}
	a.invalidateLoginSession(leaseID)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   isHTTPSRequest(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
		Expires:  time.Unix(0, 0),
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *api) session(w http.ResponseWriter, r *http.Request) {
	sess, role, ok := a.currentSession(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录"})
		return
	}
	// features.serverOperations 供前端 fail-closed 隐藏菜单
	writeJSON(w, http.StatusOK, map[string]any{
		"user":     sess.Username,
		"role":     role,
		"features": a.featureFlags(sess.UserID, sess.Username, role),
	})
}

// touchLoginSession 仅由前端真实用户交互触发。后台轮询只校验登录态，不再续期。
func (a *api) touchLoginSession(w http.ResponseWriter, r *http.Request) {
	sess, _, ok := a.currentSession(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录"})
		return
	}
	a.store.touchLeaseSession(sess.LeaseID)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// featureFlags 返回前端能力开关与相关客户端软限制。
// zmodemMaxTransferMB 仅为浏览器侧软上限（ZMODEM 走 PTY 裸字节，服务端不强制）。
// etl 对普通用户按定义级授权判定：无任何授权则入口隐藏（接口层仍有逐路由强制校验）。
func (a *api) featureFlags(userID int64, username, role string) map[string]any {
	enabled := a.serverOps != nil && a.serverOps.Enabled()
	etlVisible := a.etl != nil
	if etlVisible && !isAdmin(role) {
		ok, err := etlstore.HasAnyGrant(a.store.db, username)
		etlVisible = err == nil && ok
	}
	rbVisible := a.remoteBrowser != nil && a.remoteBrowser.VisibleForUser(userID, isAdmin(role))
	out := map[string]any{
		"serverOperations": enabled,
		"etl":              etlVisible,
		"remoteBrowser":    rbVisible,
	}
	if a.serverOps != nil {
		out["zmodemMaxTransferMB"] = a.serverOps.Config().ZmodemMaxTransferMB
	}
	return out
}

// isAdmin 判定管理员。历史 operator/viewer 均视为普通用户(按 user_apps 授权)。
func isAdmin(role string) bool { return role == "admin" }

func (a *api) invalidateLoginSession(leaseID string) {
	if leaseID == "" {
		return
	}
	if a.dataResSvc != nil {
		a.dataResSvc.InvalidateLoginSession(leaseID)
	}
	if a.serverOps != nil {
		a.serverOps.InvalidateLoginSession(leaseID)
	}
	if a.remoteBrowser != nil {
		a.remoteBrowser.InvalidateLoginSession(leaseID)
	}
}

// currentSession 校验 mc_sid 并返回精确登录会话；普通 API 请求不会自动续期。
func (a *api) currentSession(r *http.Request) (loginSession, string, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return loginSession{}, "", false
	}
	sess, role, ok := a.store.sessionWithRole(c.Value)
	if !ok {
		a.invalidateLoginSession(sess.LeaseID)
		return loginSession{}, "", false
	}
	return sess, role, true
}

func (a *api) currentUser(r *http.Request) (string, string, bool) {
	sess, role, ok := a.currentSession(r)
	return sess.Username, role, ok
}

// requireRole 包裹需要特定角色的接口:未登录 401,角色不符 403。
// "admin" 精确匹配;"user" 匹配所有非 admin(含历史 operator/viewer)。
func (a *api) requireRole(allowed ...string) func(http.HandlerFunc) http.HandlerFunc {
	allowAdmin, allowUser := false, false
	for _, role := range allowed {
		switch role {
		case "admin":
			allowAdmin = true
		case "user", "operator", "viewer":
			allowUser = true
		}
	}
	return func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			_, role, ok := a.currentUser(r)
			if !ok {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录"})
				return
			}
			okRole := (allowAdmin && isAdmin(role)) || (allowUser && !isAdmin(role))
			if !okRole {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "权限不足:需要 " + strings.Join(allowed, "/") + " 角色"})
				return
			}
			next(w, r)
		}
	}
}

// requireAppOp 要求对路径中 {id} 应用可操作:admin 全放行;普通用户须在 user_apps 授权内。
// 用于部署/还原/启停等应用级写操作。
func (a *api) requireAppOp(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, role, ok := a.currentUser(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录"})
			return
		}
		if isAdmin(role) {
			next(w, r)
			return
		}
		id := r.PathValue("id")
		if id == "" || !a.store.userHasApp(user, id) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "无权操作该应用"})
			return
		}
		next(w, r)
	}
}

// canAccessApp 读路径:admin 全放行;普通用户须授权。
func (a *api) canAccessApp(user, role, appID string) bool {
	if isAdmin(role) {
		return true
	}
	return appID != "" && a.store.userHasApp(user, appID)
}

// requireAuthDR 是数据资源模块的认证 wrapper：验证登录后注入用户/角色到 context，
// 交由 dataresource handler 做细粒度权限校验（admin 管理资源、普通用户按授权访问）。
func (a *api) requireAuthDR(next func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, role, ok := a.currentSession(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录"})
			return
		}
		next(w, dataresource.WithSession(r, sess.Username, role, sess.LeaseID))
	}
}

// requireAuthETL 是数据集成模块的认证 wrapper：验证登录后注入用户名/角色到 context。
// 零授权普通用户在此直接 403（与 featureFlags 的 etl 可见性一致，撤销授权立即生效）；
// 更细的定义级权限（use/edit）由 etl handler 按 etl_grants 逐路由强制校验。
func (a *api) requireAuthETL(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, role, ok := a.currentUser(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录"})
			return
		}
		if !isAdmin(role) {
			granted, err := etlstore.HasAnyGrant(a.store.db, user)
			if err != nil || !granted {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "无数据集成授权"})
				return
			}
		}
		next(w, etl.WithUser(r, user, role))
	}
}

// requireAuthSO 是服务器运维模块的认证 wrapper：注入 serverops Principal。
func (a *api) requireAuthSO(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, role, ok := a.currentSession(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录"})
			return
		}
		next(w, serverops.WithSession(r, sess.Username, role, sess.LeaseID))
	}
}

// requireAuthRB 是远程浏览器模块的认证 wrapper：校验精确登录态及有效 users.id 并注入 Principal（§5.3）。
func (a *api) requireAuthRB(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, role, ok := a.currentSession(r)
		if !ok || sess.UserID <= 0 {
			remotebrowser.WriteError(w, http.StatusUnauthorized, "UNAUTHORIZED", "未登录或用户身份无效", false)
			return
		}
		next(w, remotebrowser.WithSession(r, sess.UserID, sess.Username, role, sess.LeaseID))
	}
}
