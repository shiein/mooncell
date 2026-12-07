package consoleapp

import (
	"encoding/json"
	"net/http"
	"strconv"
)

// auditHydrateLimit 是 hydrate 下发的审计「最近一窗」条数:足够首屏总览与审计页常用查阅,
// 又避免每次登录把无限增长的审计全量塞进前端。更早记录走 GET /api/audit 分页。
const auditHydrateLimit = 500

// 前端复数键 ↔ 实体 kind(单数)
var kindOfKey = map[string]string{
	"apps": "app", "releases": "release", "backups": "backup", "cabinet": "cabinet", "audit": "audit",
}
var keyOfKind = map[string]string{
	"app": "apps", "release": "releases", "backup": "backups", "cabinet": "cabinet", "audit": "audit",
}

// serverOnlyKinds:权威实体,只由服务端在真实操作时写(审计 append、发布记录 appendRelease),
// 禁止前端经通用 PUT/DELETE 直写伪造。
var serverOnlyKinds = map[string]bool{"audit": true, "release": true}

// hydrate 处理 POST /api/data:body 为前端 INITIAL_* 种子(仅库为空时使用),
// 始终返回库中当前全部业务数据。前端据此首启种子、后续重载取持久化数据。
func (a *api) hydrate(w http.ResponseWriter, r *http.Request) {
	var seed map[string][]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&seed); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
		return
	}
	// 仅 demo 模式才把前端 mock 种子写库;生产(默认)空库即全真实,不污染权威数据。
	if a.demoSeed {
		items := map[string][]seedItem{}
		for key, arr := range seed {
			kind, ok := kindOfKey[key]
			if !ok {
				continue
			}
			for _, raw := range arr {
				var probe struct {
					ID string `json:"id"`
				}
				if err := json.Unmarshal(raw, &probe); err != nil || probe.ID == "" {
					continue
				}
				items[kind] = append(items[kind], seedItem{id: probe.ID, data: raw})
			}
		}
		if _, err := a.store.seedEntities(items); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "种子写入失败"})
			return
		}
	}

	grouped, err := a.store.loadEntities(auditHydrateLimit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取数据失败"})
		return
	}
	sess, role, _ := a.currentSession(r)
	user := sess.Username
	// 普通用户:仅下发授权应用;审计/文件柜/备份 mock 不下发(真实备份走 Agent API)。
	allowed := map[string]bool{}
	if !isAdmin(role) {
		ids, err := a.store.userAppIDs(user)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取授权失败"})
			return
		}
		for _, id := range ids {
			allowed[id] = true
		}
	}
	out := map[string][]json.RawMessage{
		"apps": {}, "releases": {}, "backups": {}, "cabinet": {}, "audit": {},
	}
	for kind, arr := range grouped {
		key, ok := keyOfKind[kind]
		if !ok {
			continue
		}
		if !isAdmin(role) {
			// 非 admin 只看应用(+关联发布记录);不看文件柜/审计/本地备份元数据。
			if kind == "cabinet" || kind == "audit" || kind == "backup" {
				continue
			}
			if kind == "app" || kind == "release" {
				arr = filterByAppAccess(arr, allowed, kind)
			}
		}
		if kind == "app" {
			if err := a.projectAppLockStates(arr, sess.LeaseID); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取应用锁定状态失败"})
				return
			}
			if err := a.projectAppAgentNames(arr); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取部署目标 Agent 失败"})
				return
			}
		}
		out[key] = arr
	}
	active := make(map[string]bool, len(out["apps"]))
	for _, raw := range out["apps"] {
		var item struct{ ID string }
		if json.Unmarshal(raw, &item) == nil {
			active[item.ID] = true
		}
	}
	out["releases"] = filterByAppAccess(out["releases"], active, "release")
	writeJSON(w, http.StatusOK, out)
}

// filterByAppAccess 按授权 app id 过滤实体;app 看 id,release 看 appId。
func filterByAppAccess(arr []json.RawMessage, allowed map[string]bool, kind string) []json.RawMessage {
	if len(allowed) == 0 {
		return []json.RawMessage{}
	}
	out := make([]json.RawMessage, 0, len(arr))
	for _, raw := range arr {
		var probe struct {
			ID    string `json:"id"`
			AppID string `json:"appId"`
		}
		if json.Unmarshal(raw, &probe) != nil {
			continue
		}
		key := probe.ID
		if kind == "release" {
			key = probe.AppID
		}
		if allowed[key] {
			out = append(out, raw)
		}
	}
	return out
}

func (a *api) listApps(w http.ResponseWriter, r *http.Request) {
	apps, err := a.store.appsRaw()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取应用失败"})
		return
	}
	sess, role, _ := a.currentSession(r)
	user := sess.Username
	if !isAdmin(role) {
		ids, err := a.store.userAppIDs(user)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取授权失败"})
			return
		}
		allowed := make(map[string]bool, len(ids))
		for _, id := range ids {
			allowed[id] = true
		}
		apps = filterByAppAccess(apps, allowed, "app")
	}
	if apps == nil {
		apps = []json.RawMessage{}
	}
	if err := a.projectAppLockStates(apps, sess.LeaseID); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取应用锁定状态失败"})
		return
	}
	if err := a.projectAppAgentNames(apps); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取部署目标 Agent 失败"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"apps": apps})
}

// 只投影已授权应用的目标 Agent 名称，不下发注册表、地址或 token。
func (a *api) projectAppAgentNames(apps []json.RawMessage) error {
	if len(apps) == 0 {
		return nil
	}
	agents, err := a.store.listAgents()
	if err != nil {
		return err
	}
	names := make(map[string]string, len(agents)+2)
	names[""], names["default"] = defaultAgentName, defaultAgentName
	for _, agent := range agents {
		names[agent.ID] = agent.Name
	}
	for i, raw := range apps {
		var view map[string]json.RawMessage
		if err := json.Unmarshal(raw, &view); err != nil || view == nil {
			continue
		}
		var id string
		if v, ok := view["agentId"]; ok && json.Unmarshal(v, &id) != nil {
			continue
		}
		if name := names[id]; name != "" {
			view["agentName"], err = json.Marshal(name)
			if err != nil {
				return err
			}
		} else {
			delete(view, "agentName")
		}
		apps[i], err = json.Marshal(view)
		if err != nil {
			return err
		}
	}
	return nil
}

func (a *api) listAppReleases(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, exists := a.store.getEntity("app", id); !exists {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "应用不存在"})
		return
	}
	offset := max(0, atoiDefault(r.URL.Query().Get("offset"), 0))
	limit := min(100, max(1, atoiDefault(r.URL.Query().Get("limit"), 25)))
	tx, err := a.store.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取部署记录失败"})
		return
	}
	defer tx.Rollback()
	const releaseFilter = ` FROM entities WHERE kind='release' AND json_extract(data,'$.appId')=?`
	var total int64
	if err := tx.QueryRow(`SELECT COUNT(*)`+releaseFilter, id).Scan(&total); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取部署记录总数失败"})
		return
	}
	rows, err := tx.Query(`SELECT data`+releaseFilter+` ORDER BY seq DESC LIMIT ? OFFSET ?`, id, limit, offset)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取部署记录失败"})
		return
	}
	defer rows.Close()
	items := []json.RawMessage{}
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "部署记录损坏"})
			return
		}
		items = append(items, json.RawMessage(data))
	}
	if err := rows.Err(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取部署记录失败"})
		return
	}
	if err := tx.Commit(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "结束部署记录读取失败"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": total})
}

// listAudit 处理 GET /api/audit?offset=&limit=:倒序(最近在前)分页审计,返回 {items,total}。
// hydrate 只下发最近一窗,审计页「加载更多」用本端点翻到更早记录。
func (a *api) listAudit(w http.ResponseWriter, r *http.Request) {
	offset := atoiDefault(r.URL.Query().Get("offset"), 0)
	if offset < 0 {
		offset = 0
	}
	limit := atoiDefault(r.URL.Query().Get("limit"), 100)
	if limit < 1 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	items, total, err := a.store.pageAudit(offset, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取审计失败"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "total": total})
}

func atoiDefault(s string, def int) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	return def
}

// putEntity 处理 PUT /api/data/{kind}/{id}:upsert 单条业务实体。
func (a *api) putEntity(w http.ResponseWriter, r *http.Request) {
	kind, id := r.PathValue("kind"), r.PathValue("id")
	if !entityKinds[kind] || id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "非法 kind 或 id"})
		return
	}
	// 审计/发布记录为权威记录,只允许服务端在真实操作时写,禁止前端直接写入伪造。
	if serverOnlyKinds[kind] {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "该实体为服务端权威记录,不可前端写入"})
		return
	}
	// 应用配置不走通用 JSON 写入口:必须经 PUT /api/apps/{id}/config 做服务端 schema/能力/范围校验,
	// 否则可绕过配置页预检写入坏 path/runner/agentId 等。
	if kind == "app" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "应用配置请用 PUT /api/apps/{id}/config(带服务端校验)"})
		return
	}
	var data json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
		return
	}
	if err := a.store.putEntity(kind, id, data); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "写入失败"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// deleteEntity 处理 DELETE /api/data/{kind}/{id}。
func (a *api) deleteEntity(w http.ResponseWriter, r *http.Request) {
	kind, id := r.PathValue("kind"), r.PathValue("id")
	if !entityKinds[kind] || id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "非法 kind 或 id"})
		return
	}
	if serverOnlyKinds[kind] {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "服务端权威记录不可前端删除"})
		return
	}
	// 应用不允许走通用元数据删除:只删 Console 元数据会在 Agent 侧残留 systemd/pm2/软链资源,
	// 且审计「删除应用」名不副实。真正删除须先 DELETE /api/agent/apps/{id} 下线,再删元数据。
	if kind == "app" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "应用不能仅删元数据;请先经 Agent 下线(DELETE /api/agent/apps/{id})再删除"})
		return
	}
	if err := a.store.deleteEntity(kind, id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "删除失败"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
