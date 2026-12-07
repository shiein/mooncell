package consoleapp

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// agentClient 是 Console 主动调用 Agent 的瘦客户端;所有请求带共享 token。
// 内网/固定 IP 场景下 Console 单向调 Agent,不需要反向注册。
type agentClient struct {
	base   string // http://<addr>
	token  string
	http   *http.Client // 短超时:ping/system/status
	deploy *http.Client // 长超时:部署(健康检查重试 + 回滚可能耗时数十秒)
	stream *http.Client // 无超时:应用日志等长连接流,靠请求 context 取消而非超时
}

// TongWeb 单次失败部署最坏包含新版本探活 180s + 旧版本回滚探活 180s，另需预留
// 上传、WAR 校验和备份时间。Console 必须晚于 Agent 完整事务超时，不能中途断开后留下未知状态。
const agentDeployTimeout = 10 * time.Minute

// agentBase 据 addr 构造 Agent 基址:addr 已含 http(s):// 前缀则原样(支持 TLS 终端 Agent),
// 否则默认 http://(向后兼容既有 host:port 配置)。
func agentBase(addr string) string {
	if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		return addr
	}
	return "http://" + addr
}

// isPlaintextNonLoopback 判定 addr 是否为"非 loopback 的明文 HTTP":生产开启 require_tls_agents 时
// 拒绝注册这类 Agent——共享 token 会明文过网,监听/劫持即得近 root 控制。loopback(本机,不过网)放行。
func isPlaintextNonLoopback(addr string) bool {
	if strings.HasPrefix(addr, "https://") {
		return false // TLS,不过明文
	}
	host := strings.TrimPrefix(addr, "http://")
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if host == "localhost" {
		return false
	}
	ip := net.ParseIP(host)
	return !(ip != nil && ip.IsLoopback())
}

func newAgentClient(cfg AgentConfig) *agentClient {
	var transport http.RoundTripper
	if cfg.requireTLS || cfg.roots != nil {
		base := http.DefaultTransport.(*http.Transport).Clone()
		if cfg.roots != nil {
			base.TLSClientConfig = &tls.Config{RootCAs: cfg.roots}
		}
		transport = base
		if cfg.requireTLS {
			transport = requireAgentTLS{base}
		}
	}
	return &agentClient{
		base:   agentBase(cfg.Addr),
		token:  cfg.Token,
		http:   &http.Client{Timeout: 5 * time.Second, Transport: transport},
		deploy: &http.Client{Timeout: agentDeployTimeout, Transport: transport},
		stream: &http.Client{Transport: transport},
	}
}

type requireAgentTLS struct{ http.RoundTripper }

var errAgentTLSRequired = errors.New("require_tls_agents：远程 Agent 连接须使用 HTTPS")

func (tr requireAgentTLS) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != "https" && (r.URL.Scheme != "http" || isPlaintextNonLoopback(r.URL.Host)) {
		return nil, errAgentTLSRequired
	}
	return tr.RoundTripper.RoundTrip(r)
}

// getStream 发起一个无超时的 GET 流式请求,绑定 ctx:前端断开 → ctx 取消 → 上游连接关闭 → Agent 端 journalctl 被杀。
func (c *agentClient) getStream(ctx context.Context, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	return c.stream.Do(req)
}

func (c *agentClient) get(path string) (int, []byte, error) {
	req, err := http.NewRequest(http.MethodGet, c.base+path, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, body, err
}

// post 透传请求体到 Agent(部署用,multipart 原样转发,Console 不解析制品)。
func (c *agentClient) post(path, contentType string, body io.Reader) (int, []byte, error) {
	req, err := http.NewRequest(http.MethodPost, c.base+path, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.deploy.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	rb, err := io.ReadAll(resp.Body)
	return resp.StatusCode, rb, err
}

// postStream 透传 multipart 到 Agent 并返回未关闭的响应,供调用方边读边 flush 转发(SSE)。
// 调用方负责 resp.Body.Close()。
func (c *agentClient) postStream(path, contentType string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodPost, c.base+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer "+c.token)
	return c.deploy.Do(req)
}

func (c *agentClient) del(path string) (int, []byte, error) {
	req, err := http.NewRequest(http.MethodDelete, c.base+path, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.deploy.Do(req) // 下线含 nohup SIGTERM 最多 5s 等待 + 停服,用长超时 client(非 5s 的 http)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	rb, err := io.ReadAll(resp.Body)
	return resp.StatusCode, rb, err
}

// requireAuth 包裹需要登录态的接口:校验会话 cookie,未登录返回 401。
func (a *api) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := a.currentSession(r); !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录"})
			return
		}
		next(w, r)
	}
}

// agentProxy 把已登录用户的请求转发到 Agent 对应路径,回传状态码与 JSON。
// Agent 不可达时返回 502 + online:false,前端据此把 Agent 状态显示为离线。
func (a *api) agentProxy(agentPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cl := a.resolveAgent(r)
		if cl == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "目标 Agent 不存在", "online": false})
			return
		}
		status, body, err := cl.get(agentPath)
		relayAgent(w, status, body, err)
	}
}

const agentAuthFailedCode = "AGENT_AUTH_FAILED"

// rejectAgentUnauthorized 隔离 Console 登录鉴权与下游 Agent 共享 token 鉴权。
// 浏览器把 Console 返回的 401 统一视为 mc_sid 过期,因此不能把 Agent 401 原样透传,
// 否则一台 token 错误的 Agent 会让前端误退出、且每次进入 Agent 管理页都重复触发。
func rejectAgentUnauthorized(w http.ResponseWriter, status int) bool {
	if status != http.StatusUnauthorized {
		return false
	}
	writeJSON(w, http.StatusBadGateway, map[string]any{
		"code":   agentAuthFailedCode,
		"error":  "Agent 鉴权失败,请检查共享 token",
		"online": false,
	})
	return true
}

// relayAgent 统一回传 Agent 响应;不可达或下游鉴权失败时转换为 502。
func relayAgent(w http.ResponseWriter, status int, body []byte, err error) {
	if err != nil {
		if errors.Is(err, errAgentTLSRequired) {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": errAgentTLSRequired.Error(), "online": false})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error": "Agent 不可达", "detail": err.Error(), "online": false,
		})
		return
	}
	if rejectAgentUnauthorized(w, status) {
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	w.Write(body)
}

// sessionUser 从会话 cookie 取已登录用户名(requireAuth 已校验合法性);取不到回 "unknown"。
func (a *api) sessionUser(r *http.Request) string {
	if c, err := r.Cookie(sessionCookie); err == nil {
		if u, ok := a.store.userByToken(c.Value); ok {
			return u
		}
	}
	return "unknown"
}

// unknownAgent 在目标 Agent 解析失败时回 404 并返回 false。
func (a *api) unknownAgent(w http.ResponseWriter, cl *agentClient) bool {
	if cl == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "目标 Agent 不存在", "online": false})
		return true
	}
	return false
}

// streamAndAudit 透传 Agent 的 SSE 流(部署/还原),同时旁路捕获末尾 done 事件,
// 据实际结果与会话操作人服务端写一条权威审计;releaseID 非空时记录结果用于幂等。
// 仅用于有限流(部署/还原),日志等无限流不可用此法。
//
// 关键:结果记账不再绑定在"浏览器→Console"这条瞬时流上。
//  1. 浏览器中途断开时,继续读尽 Agent 流(只停止向浏览器写),确保仍能拿到权威 done;
//  2. 即便 Console↔Agent 也断流没拿到 done,再向 Agent 查询权威幂等记录对账——
//     Agent 真机已完成的部署绝不会被误记为失败,也不会漏记幂等导致重试时重复部署。
//
// streamAndAudit 透传 Agent 的部署/还原 SSE 给浏览器,并据权威 done 结果落审计/发布/幂等记录。
// 返回最终 (result, version) 供调用方在成功后做旁路动作(如部署成功自动归档制品);早返回回空串。
func (a *api) streamAndAudit(w http.ResponseWriter, r *http.Request, cl *agentClient, resp *http.Response, err error, action, appID, releaseID, fingerprint, launchDigest string) (string, string) {
	user := a.sessionUser(r)
	op := "deploy"
	if action == "还原" {
		op = "restore"
	}
	if err != nil {
		a.store.appendAudit(user, action, appID, "失败·Agent不可达")
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "Agent 不可达", "detail": err.Error(), "online": false})
		return "", ""
	}
	defer resp.Body.Close()
	if rejectAgentUnauthorized(w, resp.StatusCode) {
		a.store.appendAudit(user, action, appID, "失败·Agent鉴权")
		return "", ""
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "不支持流式响应"})
		return "", ""
	}
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(resp.StatusCode)
	flusher.Flush()

	// 部署/还原流体量小(数步),旁路全量缓存以解析 done。浏览器断开后不再向其写,
	// 但继续读尽 Agent 流——Agent→Console 是 LAN 服务端连接,远比浏览器可靠,
	// 且不绑 r.Context(postStream 未绑),浏览器取消不会掐断它。
	var capture bytes.Buffer
	buf := make([]byte, 4096)
	clientGone := false
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			capture.Write(buf[:n])
			if !clientGone {
				if _, werr := w.Write(buf[:n]); werr != nil {
					clientGone = true // 浏览器断开:停止写,但继续读尽 Agent 流以拿到权威 done
				} else {
					flusher.Flush()
				}
			}
		}
		if rerr != nil {
			break
		}
	}

	result, version := parseDoneResult(capture.Bytes())
	// 对账:未从流里拿到 success(可能 Console↔Agent 断流),查 Agent 权威幂等记录兜底。
	if result != "success" && releaseID != "" {
		if ares, aver, ok := a.fetchReleaseRecord(cl, op, appID, releaseID); ok && ares == "success" {
			result = ares
			if version == "" {
				version = aver
			}
		}
	}

	target := appID
	if version != "" {
		target += " " + version
	}
	a.store.appendAudit(user, action, target, auditResultText(result))
	if result != "" {
		a.store.appendRelease(appID, version, result, user) // 服务端权威发布记录(真实结果,前端不再伪造)
	}
	if releaseID != "" {
		a.store.putDeploy(op, appID, releaseID, result, fingerprint) // 幂等:按 操作+app+release 记录结果与指纹
	}
	if result == "success" || result == "rolledback" || result == "failed" {
		a.applyAppRuntimeState(appID, version, result, launchDigest)
	}
	return result, version
}

// applyAppRuntimeState 在真机部署/还原结束后,由 Console 服务端权威更新应用实体状态,
// 并清零前端曾伪造的 pid/cpu/mem(运行态由 …/status 轮询补)。前端真实操作只做即时显示、
// 不再 patch 落库,刷新后一律以服务端记录为准。三态:
//
//	success    → 切到新 version,running/static
//	rolledback → 保留旧 version(已回滚),running/static
//	failed     → status=failed,version 不变
func (a *api) applyAppRuntimeState(appID, version, result, launchDigest string) {
	defer a.lockAppEntity(appID)() // 与启停/巡检/配置写回串行,防读改写丢更新
	raw, ok := a.store.getEntity("app", appID)
	if !ok {
		return
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return
	}
	static := false
	if typ, _ := m["type"].(string); typ == "static-nginx" {
		static = true
	}
	switch result {
	case "success":
		if version != "" {
			m["version"] = version
		}
		m["status"] = boolStr(static, "static", "running")
		if m["type"] == "java-jar" {
			m["javaLaunchDigest"] = launchDigest
		}
	case "rolledback":
		m["status"] = boolStr(static, "static", "running") // 旧版本仍在跑,version 不动
	case "failed":
		m["status"] = "failed"
	default:
		return
	}
	m["lastDeploy"] = time.Now().UnixMilli()
	m["pid"] = nil
	m["cpu"] = "—"
	delete(m, "cpuHost")
	m["mem"] = "—"
	m["uptime"] = "—"
	if b, err := json.Marshal(m); err == nil {
		a.store.putEntity("app", appID, b)
	}
}

func boolStr(b bool, t, f string) string {
	if b {
		return t
	}
	return f
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

// fetchReleaseRecord 向 Agent 查询某 (op,app,releaseId) 的权威幂等记录(仅成功才记录)。
// 用 cl 自带的短超时客户端(不绑浏览器请求 context),浏览器断开不影响本次对账查询。
func (a *api) fetchReleaseRecord(cl *agentClient, op, appID, releaseID string) (result, version string, ok bool) {
	if cl == nil || releaseID == "" {
		return "", "", false
	}
	status, body, err := cl.get("/api/apps/" + url.PathEscape(appID) + "/release?op=" + op + "&releaseId=" + url.QueryEscape(releaseID))
	if err != nil || status != http.StatusOK {
		return "", "", false
	}
	var d struct {
		Recorded bool   `json:"recorded"`
		Result   string `json:"result"`
		Version  string `json:"version"`
	}
	if json.Unmarshal(body, &d) != nil || !d.Recorded {
		return "", "", false
	}
	return d.Result, d.Version, true
}

// parseDoneResult 从 SSE 字节流中取最后一个 `event: done` 帧的 data,解析出 result 与 version。
func parseDoneResult(b []byte) (result, version string) {
	s := string(b)
	idx := strings.LastIndex(s, "event: done")
	if idx < 0 {
		return "", ""
	}
	rest := s[idx:]
	di := strings.Index(rest, "data:")
	if di < 0 {
		return "", ""
	}
	line := rest[di+len("data:"):]
	if nl := strings.IndexByte(line, '\n'); nl >= 0 {
		line = line[:nl]
	}
	var d struct {
		Result  string `json:"result"`
		Version string `json:"version"`
	}
	json.Unmarshal([]byte(strings.TrimSpace(line)), &d)
	return d.Result, d.Version
}

// auditResultText 把流水线结果映射为审计结果文案;无 done(出错/非 SSE)记为失败。
func auditResultText(result string) string {
	switch result {
	case "success":
		return "成功"
	case "rolledback":
		return "失败·已回滚"
	case "failed":
		return "失败"
	default:
		return "失败"
	}
}

// streamAgentResp 把 Agent 的流式响应边读边 flush 透传给前端;Agent 出错(非 SSE)时原样回传 JSON 便于前端读到 error。
// 部署与还原的 SSE 透传共用此逻辑。
func (a *api) streamAgentResp(w http.ResponseWriter, resp *http.Response, err error) {
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "Agent 不可达", "detail": err.Error(), "online": false})
		return
	}
	defer resp.Body.Close()
	if rejectAgentUnauthorized(w, resp.StatusCode) {
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "不支持流式响应"})
		return
	}
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(resp.StatusCode)
	flusher.Flush()

	buf := make([]byte, 4096)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return // 前端断开
			}
			flusher.Flush()
		}
		if rerr != nil {
			return
		}
	}
}

// agentListBackups 透传历史备份列表(Agent 据已存应用配置服务端派生)。
// static-nginx 的历史版本是 release 软链,改查 /releases(binPath 服务端从应用配置取)。
func (a *api) agentListBackups(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cl, _, ok := a.requireAppRouting(w, id)
	if !ok {
		return
	}
	if a.unknownAgent(w, cl) {
		return
	}
	path := "/api/apps/" + url.PathEscape(id) + "/backups"
	if raw, ok := a.store.getEntity("app", id); ok {
		var app appConfig
		json.Unmarshal(raw, &app)
		if app.Type == "static-nginx" {
			binPath := app.Path
			if f := strings.Fields(app.Path); len(f) > 0 {
				binPath = f[0]
			}
			path = "/api/apps/" + url.PathEscape(id) + "/releases?binPath=" + url.QueryEscape(binPath)
		}
	}
	status, body, err := cl.get(path)
	relayAgent(w, status, body, err)
}

// agentLogStream 把 Agent 的应用日志 SSE 流透传给前端;Agent 与 runner 据已存应用配置服务端派生,
// pm2 应用自动转发 runner=pm2(走 pm2 logs)。用请求 context 绑定上游,前端断开即级联取消。
func (a *api) agentLogStream(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cl, runner, ok := a.requireAppRouting(w, id)
	if !ok {
		return
	}
	if a.unknownAgent(w, cl) {
		return
	}
	// tail 必须是纯数字:否则前端可注入 &runner=pm2&pm2Name=x 篡改服务端派生的 runner,
	// 越权读取非本应用日志(用 url.Values 构造,杜绝拼接注入)。
	tail := strings.TrimSpace(r.URL.Query().Get("tail"))
	if _, err := strconv.Atoi(tail); err != nil || tail == "" {
		tail = "200"
	}
	q := url.Values{"tail": {tail}}
	a.addRunnerQuery(q, id, runner)
	resp, err := cl.getStream(r.Context(), "/api/apps/"+url.PathEscape(id)+"/logs/stream?"+q.Encode())
	a.streamAgentResp(w, resp, err)
}

// agentLogDownload 按时间范围导出应用日志(gzip),Agent 与 runner 服务端派生;转发 Content-Disposition。
func (a *api) agentLogDownload(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cl, runner, ok := a.requireAppRouting(w, id)
	if !ok {
		return
	}
	if a.unknownAgent(w, cl) {
		return
	}
	q := url.Values{}
	if s := r.URL.Query().Get("since"); s != "" {
		q.Set("since", s)
	}
	if u := r.URL.Query().Get("until"); u != "" {
		q.Set("until", u)
	}
	if runner == "pm2" {
		q.Set("runner", "pm2")
		if n := a.appPm2Name(id); n != "" {
			q.Set("pm2Name", n)
		}
	} else if runner == "nohup" {
		q.Set("runner", "nohup")
		q.Set("binPath", a.appBinPathOf(id))
	}
	resp, err := cl.getStream(r.Context(), "/api/apps/"+url.PathEscape(id)+"/logs/download?"+q.Encode())
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "Agent 不可达", "detail": err.Error()})
		return
	}
	defer resp.Body.Close()
	if rejectAgentUnauthorized(w, resp.StatusCode) {
		return
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		w.Header().Set("Content-Disposition", cd)
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

// agentLogFileStream tail 声明的日志文件。除 Agent 端 log_roots 白名单外,Console 先校验
// 请求的 path 必须属于「该应用已声明的 logPaths」——否则已登录用户可越权 tail log_roots 下
// 任意文件(含他应用日志)。Agent 据应用 agentId 服务端路由。
func (a *api) agentLogFileStream(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cl, _, ok := a.requireAppRouting(w, id)
	if !ok {
		return
	}
	reqPath := r.URL.Query().Get("path")
	if !a.appDeclaresLog(id, reqPath) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "日志路径不属于该应用声明的 logPaths"})
		return
	}
	if a.unknownAgent(w, cl) {
		return
	}
	path := "/api/apps/" + url.PathEscape(id) + "/logs/file/stream?path=" + url.QueryEscape(reqPath)
	if t := r.URL.Query().Get("tail"); t != "" {
		path += "&tail=" + url.QueryEscape(t)
	}
	resp, err := cl.getStream(r.Context(), path)
	a.streamAgentResp(w, resp, err)
}

// agentPrecheck 新建应用前预检(只读),按 ?agent 路由(应用尚未创建,不能据已存配置派生)。
func (a *api) agentPrecheck(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	q.Del("managedApp")
	cl := a.resolveAgent(r)
	if id := q.Get("appId"); validAppID(id) {
		var app appConfig
		if raw, ok := a.store.getEntity("app", id); ok && json.Unmarshal(raw, &app) == nil {
			cl = a.resolveAgentByID(app.AgentID)
			if q.Get("type") == app.Type && q.Get("runner") == app.Runner &&
				q.Get("port") == strconv.Itoa(app.Port) && q.Get("binPath") == appBinPath(app) &&
				strings.TrimSpace(q.Get("pm2Name")) == strings.TrimSpace(app.Pm2Name) {
				q.Set("managedApp", id)
			}
		}
	}
	q.Del("appId")
	if a.unknownAgent(w, cl) {
		return
	}
	path := "/api/precheck"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	status, body, err := cl.get(path)
	relayAgent(w, status, body, err)
}

func (a *api) agentAppStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cl, runner, ok := a.requireAppRouting(w, id)
	if !ok {
		return
	}
	if a.unknownAgent(w, cl) {
		return
	}
	status, body, err := cl.get(a.appStatusPath(id, runner))
	relayAgent(w, status, body, err)
}

// appStatusPath 构造向 Agent 查应用运行态的路径(按 runner 透传 pm2Name/binPath 以定位无状态 Agent 的进程)。
// 供 status 代理端点与健康巡检共用。
func (a *api) appStatusPath(id, runner string) string {
	path := "/api/apps/" + url.PathEscape(id) + "/status"
	switch runner {
	case "pm2":
		path += "?runner=pm2"
		if n := a.appPm2Name(id); n != "" {
			path += "&pm2Name=" + url.QueryEscape(n)
		}
	case "nohup":
		path += "?runner=nohup&binPath=" + url.QueryEscape(a.appBinPathOf(id))
	}
	return path
}

// agentLifecycle 使用已保存的 Agent 和 Runner 执行进程操作并记录审计。
func (a *api) agentLifecycle(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	action := r.URL.Query().Get("action")
	verbs := map[string]string{"start": "启动服务", "stop": "停止服务", "restart": "重启服务"}
	verb, valid := verbs[action]
	if !valid {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "action 仅支持 start|stop|restart"})
		return
	}
	if !a.beginAppOp(id, action == "restart") {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "应用有操作正在执行或 Console 正在自更新，请稍后重试"})
		return
	}
	defer a.unmarkBusy(id)
	app, cl, ok := a.requireUnlockedAppTarget(w, r, id)
	if !ok {
		return
	}
	if action == "restart" {
		switch app.Type {
		case "java-jar", "native-binary", "python", "node":
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "此应用没有可重启的托管进程"})
			return
		}
	}
	query := url.Values{"action": {action}}
	addAppRunnerQuery(query, app.Runner, strings.TrimSpace(app.Pm2Name), appBinPath(app))
	base := "/api/apps/" + url.PathEscape(id)
	path := base + "/lifecycle?" + query.Encode()
	var config io.Reader
	launchDigest := ""
	if action != "stop" {
		launchDigest = javaLaunchDigest(app)
		if launchDigest != "" {
			path = base + "/" + action + "-java"
			cfg := buildAgentDeployConfig(app, "", "", "")
			if cfg.Runner == "" {
				cfg.Runner = "systemd"
			}
			payload, err := json.Marshal(cfg)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "构建 Java 启动配置失败"})
				return
			}
			config = bytes.NewReader(payload)
		}
	}
	status, body, err := cl.post(path, "application/json", config)
	user := a.sessionUser(r)
	if err != nil || status < 200 || status >= 300 {
		a.store.appendAudit(user, verb, id, "失败")
		if action == "restart" &&
			(status == http.StatusNotFound || (status == http.StatusBadRequest && bytes.Contains(body, []byte("action 仅支持 start|stop")))) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "当前 Agent 不支持重启，请升级 Agent 后重试"})
			return
		}
		if launchDigest != "" && status == http.StatusNotFound {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "当前 Agent 不支持读取最新 Java 启动配置，请升级 Agent 后重试"})
			return
		}
		var timeout net.Error
		if errors.As(err, &timeout) && timeout.Timeout() {
			writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "等待 Agent 返回" + verb + "结果超时，请查看应用状态"})
			return
		}
		if action == "restart" && err == nil {
			// 重启可能已停止旧进程。一次状态确认使列表及时反映到达的状态。
			query.Del("action")
			statusPath := base + "/status"
			if encoded := query.Encode(); encoded != "" {
				statusPath += "?" + encoded
			}
			code, state, probeErr := cl.get(statusPath)
			var observed agentLifecycleState
			if probeErr == nil && code == http.StatusOK && json.Unmarshal(state, &observed) == nil && observed.Active != nil {
				a.applyLifecycleState(id, observed, "")
				var failure struct {
					Error string `json:"error"`
				}
				if json.Unmarshal(body, &failure) != nil || failure.Error == "" {
					failure.Error = "Agent 重启失败（HTTP " + strconv.Itoa(status) + "）"
				}
				writeJSON(w, status, map[string]any{"error": failure.Error, "status": observed})
				return
			}
		}
		relayAgent(w, status, body, err)
		return
	}
	var st agentLifecycleState
	if json.Unmarshal(body, &st) != nil || st.Active == nil {
		a.store.appendAudit(user, verb, id, "失败")
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "Agent 未返回有效的进程状态，请刷新应用状态"})
		return
	}
	applied := a.applyLifecycleState(id, st, launchDigest)
	if *st.Active != (action != "stop") {
		a.store.appendAudit(user, verb, id, "失败")
		message := "进程仍在运行"
		if action == "start" {
			message = "启动后进程未处于运行状态，请查看应用日志"
		}
		if action == "restart" {
			message = "重启后进程未处于运行状态，请查看应用日志"
		}
		if state := strings.TrimSpace(st.State); state != "" {
			message += "（Agent 状态 " + state + "）"
		}
		if action == "restart" {
			writeJSON(w, http.StatusConflict, map[string]any{"error": message, "status": st})
			return
		}
		writeJSON(w, http.StatusConflict, map[string]string{"error": message})
		return
	}
	a.store.appendAudit(user, verb, id, "成功")
	if applied != nil {
		var payload map[string]any
		if json.Unmarshal(body, &payload) == nil && payload != nil {
			payload["javaLaunchApplied"] = *applied
			writeJSON(w, status, payload)
			return
		}
	}
	relayAgent(w, status, body, err)
}

type agentLifecycleState struct {
	Active  *bool  `json:"active"`
	State   string `json:"state"`
	Pid     string `json:"pid"`
	Cpu     string `json:"cpu"`
	CPUHost string `json:"cpuHost,omitempty"`
	Mem     string `json:"mem"`
}

// applyLifecycleState 据 Agent 启停后返回的真实状态({active,pid})服务端权威更新应用实体的
// status/pid——前端启停只做即时显示,不再 patch 落库。
func (a *api) applyLifecycleState(appID string, st agentLifecycleState, launchDigest string) *bool {
	defer a.lockAppEntity(appID)() // 与部署/巡检/配置写回串行,防读改写丢更新
	raw, ok := a.store.getEntity("app", appID)
	if !ok {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	if *st.Active {
		m["status"] = "running"
		m["pid"] = nil
		if launchDigest != "" {
			m["javaLaunchDigest"] = launchDigest
		}
		if st.Pid != "" && st.Pid != "0" {
			m["pid"] = st.Pid
		}
	} else {
		m["status"] = "stopped"
		m["pid"] = nil
		st.Cpu, st.CPUHost, st.Mem = "", "", ""
	}
	m["cpu"] = orDash(st.Cpu)
	m["cpuHost"] = orDash(st.CPUHost)
	m["mem"] = orDash(st.Mem)
	m["lastCheck"] = time.Now().UnixMilli()
	m["lastCheckActive"] = *st.Active
	b, err := json.Marshal(m)
	if err != nil || a.store.putEntity("app", appID, b) != nil {
		return nil
	}
	if launchDigest != "" && *st.Active {
		var current appConfig
		if json.Unmarshal(raw, &current) == nil {
			applied := javaLaunchDigest(current) == launchDigest
			return &applied
		}
	}
	return nil
}

// addRunnerQuery 据服务端派生的 runner 往 query 注入定位参数:pm2→runner+pm2Name、nohup→runner+binPath、
// 软链(static-nginx)→binPath、容器托管(tomcat/tongweb)→container 标记。集中一处,避免某条链路
// 漏传定位信息；容器托管删除只注销 Mooncell 记录,不停止共享容器、不删除在役 WAR。
func (a *api) addRunnerQuery(q url.Values, id, runner string) {
	addAppRunnerQuery(q, runner, a.appPm2Name(id), a.appBinPathOf(id))
}

func addAppRunnerQuery(q url.Values, runner, pm2Name, binPath string) {
	switch runner {
	case "pm2":
		q.Set("runner", "pm2")
		if pm2Name != "" {
			q.Set("pm2Name", pm2Name)
		}
	case "nohup":
		q.Set("runner", "nohup")
		q.Set("binPath", binPath)
	case "软链":
		q.Set("binPath", binPath) // Agent 据此删除对外软链下线 web root
	case "tomcat", "tongweb":
		q.Set("runner", "container")
	}
}

// undeployPath 构造 Agent 下线路径(带 runner 定位参数)。
func undeployPath(id string, app appConfig) string {
	q := url.Values{}
	addAppRunnerQuery(q, app.Runner, strings.TrimSpace(app.Pm2Name), appBinPath(app))
	base := "/api/apps/" + url.PathEscape(id)
	if e := q.Encode(); e != "" {
		return base + "?" + e
	}
	return base
}

func (a *api) requireUnlockedAppTarget(w http.ResponseWriter, r *http.Request, id string) (appConfig, *agentClient, bool) {
	app, ok := a.requireAppConfig(w, id)
	if !ok {
		return app, nil, false
	}
	cl := a.resolveAgentByID(app.AgentID)
	lock := appOperationLock{ID: app.AppLockID, AgentID: app.AgentID}
	return app, cl, a.checkAppUnlockTarget(w, r, id, lock, cl) && !a.unknownAgent(w, cl)
}

func (a *api) agentUndeploy(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	key, ok := readAppDeleteKey(w, r)
	if !ok {
		return
	}
	if !a.tryBeginOp(id) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "应用正在移入回收站或 Console 正在自更新，请稍后重试"})
		return
	}
	defer a.unmarkBusy(id)
	app, cl, ok := a.requireAppDeleteTarget(w, r, id, key)
	if !ok {
		return
	}
	status, body, err := cl.del(undeployPath(id, app))
	relayAgent(w, status, body, err)
}

// appDelete 处理 DELETE /api/apps/{id}:服务端权威删除——先经 Agent 下线(停服 + 清理 unit/pm2/nohup),
// 成功后才删 Console 元数据并审计。前端不能走通用 /api/data 删除(那里禁止删 app,只会"前端假删、刷新复现")。
func (a *api) appDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validAppID(id) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "应用 id 非法"})
		return
	}
	key, ok := readAppDeleteKey(w, r)
	if !ok {
		return
	}
	if !a.beginAppOp(id, true) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "应用有部署、启停或还原在执行，或 Console 正在自更新，请稍后删除"})
		return
	}
	defer a.unmarkBusy(id)
	a.appConfigMu.Lock()
	defer a.appConfigMu.Unlock()
	defer a.lockAppEntity(id)()
	app, cl, ok := a.requireAppDeleteTarget(w, r, id, key)
	if !ok {
		return
	}
	// 1. 下线目标机服务;失败则中止、不删元数据(否则留孤儿服务且丢失管理入口)。
	if status, body, err := cl.del(undeployPath(id, app)); err != nil || status >= 300 {
		a.store.appendAudit(a.sessionUser(r), "删除应用", id, "下线失败")
		relayAgent(w, status, body, err)
		return
	}
	// 2. 原子归档配置并撤销应用授权，失败时保留现有管理记录。
	if err := a.store.trashApp(id, a.sessionUser(r)); err != nil {
		log.Printf("[appDelete] 应用移入回收站失败 app=%s: %v", id, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "应用已下线但移入回收站失败，管理记录已保留，请重试"})
		return
	}
	a.store.appendAudit(a.sessionUser(r), "删除应用", id, "成功")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func readAppDeleteKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	var body struct {
		Key string `json:"key"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "删除请求格式错误"})
			return "", false
		}
	}
	if body.Key == "" {
		writeJSON(w, http.StatusLocked, map[string]string{"code": "APP_DELETE_KEY_REQUIRED", "error": "删除或下线应用需要输入 Agent 连接密钥"})
		return "", false
	}
	return body.Key, true
}

func (a *api) requireAppDeleteTarget(w http.ResponseWriter, r *http.Request, id, key string) (appConfig, *agentClient, bool) {
	app, ok := a.requireAppConfig(w, id)
	if !ok {
		return app, nil, false
	}
	cl := a.resolveAgentByID(app.AgentID)
	if !usableLockAgent(cl) {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": "无法验证原 Agent 的连接密钥。请恢复该 Agent 的连接配置后再删除，以便确认原服务已下线",
		})
		return app, nil, false
	}
	return app, cl, a.verifyAppLockKey(w, r, a.sessionUser(r), id, "删除或下线应用", key, cl)
}
