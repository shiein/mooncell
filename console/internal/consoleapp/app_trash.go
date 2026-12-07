package consoleapp

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

func (s *Store) trashedApp(id string) (json.RawMessage, error) {
	var data string
	err := s.db.QueryRow(`SELECT data FROM app_trash WHERE id=?`, id).Scan(&data)
	return json.RawMessage(data), err
}

func (s *Store) trashApp(id, user string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec(`INSERT INTO app_trash (id, data, deleted_at, deleted_by)
		SELECT id, data, ?, ? FROM entities WHERE kind='app' AND id=?`, time.Now().UnixMilli(), user, id)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return sql.ErrNoRows
	}
	if _, err := tx.Exec(`DELETE FROM entities WHERE kind='app' AND id=?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM user_apps WHERE app_id=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) restoreTrashedApp(id string, raw json.RawMessage) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO entities (kind, id, data) VALUES ('app', ?, ?)`, id, string(raw)); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM user_apps WHERE app_id=?`, id); err != nil {
		return err
	}
	result, err := tx.Exec(`DELETE FROM app_trash WHERE id=?`, id)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return sql.ErrNoRows
	}
	return tx.Commit()
}

type appTrashItem struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Type      string `json:"type"`
	Runner    string `json:"runner"`
	Version   string `json:"version"`
	DeletedAt int64  `json:"deletedAt"`
	DeletedBy string `json:"deletedBy"`
}

func (a *api) listAppTrash(w http.ResponseWriter, r *http.Request) {
	offset := max(0, atoiDefault(r.URL.Query().Get("offset"), 0))
	const limit = 50
	rows, err := a.store.db.QueryContext(r.Context(), `SELECT id, data, deleted_at, deleted_by
		FROM app_trash ORDER BY deleted_at DESC, id LIMIT ? OFFSET ?`, limit+1, offset)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取应用回收站失败"})
		return
	}
	defer rows.Close()
	items := []appTrashItem{}
	for rows.Next() {
		var item appTrashItem
		var data string
		var entry struct{ Name, Type, Runner, Version string }
		if err := rows.Scan(&item.ID, &data, &item.DeletedAt, &item.DeletedBy); err != nil || json.Unmarshal([]byte(data), &entry) != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "应用回收站记录损坏"})
			return
		}
		item.Name, item.Type, item.Runner, item.Version = entry.Name, entry.Type, entry.Runner, entry.Version
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取应用回收站失败"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items[:min(len(items), limit)], "hasMore": len(items) > limit})
}

func (a *api) restoreAppTrash(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validAppID(id) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "应用 ID 非法"})
		return
	}
	var input struct {
		AgentID *string `json:"agentId"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&input); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "还原参数无效"})
			return
		}
	}
	if !a.tryBeginOp(id) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "应用正在移入回收站或 Console 正在自更新，请稍后还原"})
		return
	}
	defer a.unmarkBusy(id)
	a.appConfigMu.Lock()
	defer a.appConfigMu.Unlock()
	defer a.lockAppEntity(id)()
	raw, err := a.store.trashedApp(id)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "回收站中没有该应用"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取应用配置失败"})
		return
	}
	if _, exists := a.store.getEntity("app", id); exists {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "应用 ID 已存在"})
		return
	}
	var app appConfig
	var data map[string]any
	if json.Unmarshal(raw, &app) != nil || json.Unmarshal(raw, &data) != nil || data == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "回收站中的应用配置损坏"})
		return
	}
	if input.AgentID != nil {
		app.AgentID = strings.TrimSpace(*input.AgentID)
		data["agentId"] = app.AgentID
	}
	target := a.resolveAgentByID(app.AgentID)
	if target == nil || (app.AppLockID != "" && !usableLockAgent(target)) {
		writeJSON(w, http.StatusConflict, map[string]string{
			"code": "APP_TRASH_AGENT_REQUIRED", "error": "原 Agent 已不可用，请选择可用的 Agent 后还原",
		})
		return
	}
	apps, err := a.store.appsRaw()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "无法核对部署目标"})
		return
	}
	key := a.agentConfigKey(app.AgentID)
	pm2Name := strings.TrimSpace(app.Pm2Name)
	for _, active := range apps {
		var other appConfig
		if json.Unmarshal(active, &other) != nil || a.agentConfigKey(other.AgentID) != key {
			continue
		}
		if filepath.Clean(appBinPath(app)) == filepath.Clean(appBinPath(other)) ||
			(app.Runner == "pm2" && other.Runner == "pm2" && pm2Name != "" && pm2Name == strings.TrimSpace(other.Pm2Name)) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "部署目标已由其他应用使用"})
			return
		}
	}
	// 还原管理记录。历史运行态和授权不能代表当前状态。
	for _, field := range []string{"pid", "lastCheck", "lastCheckActive", "javaLaunchDigest", "cpuHost"} {
		delete(data, field)
	}
	data["status"], data["cpu"], data["mem"], data["uptime"] = "stopped", "—", "—", "—"
	if id, _ := data["appLockID"].(string); id != "" {
		data["appLockID"] = randomToken()
	}
	if app.Type == "java-jar" {
		data["javaLaunchDigest"] = ""
	}
	raw, err = json.Marshal(data)
	if err == nil {
		err = a.store.restoreTrashedApp(id, raw)
	}
	if err != nil {
		log.Printf("[appTrash] 还原应用失败 app=%s: %v", id, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "还原应用失败"})
		return
	}
	a.store.appendAudit(a.sessionUser(r), "还原应用", id, "成功")
	writeJSON(w, http.StatusOK, map[string]any{"app": redactAppSecrets(raw)})
}
