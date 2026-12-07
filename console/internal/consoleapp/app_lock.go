package consoleapp

import (
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

type appOperationLock struct {
	ID      string `json:"appLockID"`
	AgentID string `json:"agentId"`
}

type appOperationLockStatus struct {
	Locked           bool `json:"locked"`
	Unlocked         bool `json:"unlocked"`
	RecoveryRequired bool `json:"recoveryRequired,omitempty"`
}

func usableLockAgent(agent *agentClient) bool {
	return agent != nil && strings.TrimSpace(agent.token) != ""
}

func (s *Store) appOperationLock(id string) (appOperationLock, error) {
	var state appOperationLock
	var data string
	if err := s.db.QueryRow(`SELECT data FROM entities WHERE kind='app' AND id=?`, id).Scan(&data); err != nil {
		return state, err
	}
	err := json.Unmarshal([]byte(data), &state)
	return state, err
}

// 会话只记录目标 Agent 和锁代次的摘要。改地址、换密钥或从回收站还原会使旧解锁失效。
func (s appOperationLock) unlockBinding(agent *agentClient) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%q %q %q %q", s.ID, s.AgentID, agent.base, agent.token)))
	return fmt.Sprintf("%x", sum)
}

func (s *Store) sessionAppUnlock(leaseID, id string) (string, error) {
	var binding string
	err := s.db.QueryRow(`SELECT COALESCE(json_extract(app_unlocks, ?), '') FROM sessions WHERE lease_id=?`,
		appUnlockPath(id), leaseID).Scan(&binding)
	return binding, err
}

// 应用列表只返回当前会话的解锁状态，不下发锁代次或会话绑定摘要。
func (a *api) projectAppLockStates(apps []json.RawMessage, leaseID string) error {
	var bindings map[string]string
	loaded := false
	for i, raw := range apps {
		apps[i] = redactAppSecrets(raw)
		var app struct {
			appOperationLock
			AppID string `json:"id"`
		}
		if json.Unmarshal(raw, &app) != nil || app.ID == "" {
			continue
		}
		target := a.resolveAgentByID(app.AgentID)
		available := usableLockAgent(target)
		if !loaded && available && leaseID != "" {
			var text string
			err := a.store.db.QueryRow(`SELECT app_unlocks FROM sessions WHERE lease_id=?`, leaseID).Scan(&text)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil {
				if err := json.Unmarshal([]byte(text), &bindings); err != nil {
					return err
				}
			}
			loaded = true
		}
		var view map[string]any
		if err := json.Unmarshal(apps[i], &view); err != nil {
			return err
		}
		view["operationUnlocked"] = available && bindings[app.AppID] == app.unlockBinding(target)
		view["operationLockUnavailable"] = !available
		projected, err := json.Marshal(view)
		if err != nil {
			return err
		}
		apps[i] = projected
	}
	return nil
}

func appUnlockPath(id string) string {
	return `$."` + id + `"`
}

func writeAppLockError(w http.ResponseWriter, err error) {
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "应用不存在"})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取应用锁定状态失败"})
}

func (a *api) appUnlockStatus(w http.ResponseWriter, r *http.Request, id string, lock appOperationLock, agent *agentClient) (appOperationLockStatus, bool) {
	status := appOperationLockStatus{Locked: lock.ID != ""}
	if !status.Locked {
		return status, true
	}
	sess, _, ok := a.currentSession(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录"})
		return status, false
	}
	if !usableLockAgent(agent) {
		status.RecoveryRequired = true
		return status, true
	}
	binding, err := a.store.sessionAppUnlock(sess.LeaseID, id)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "当前登录会话已失效"})
		return status, false
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取应用解锁状态失败"})
		return status, false
	}
	status.Unlocked = binding == lock.unlockBinding(agent)
	return status, true
}

func (a *api) checkAppUnlock(w http.ResponseWriter, r *http.Request, id string, lock appOperationLock) bool {
	return a.checkAppUnlockTarget(w, r, id, lock, a.resolveAgentByID(lock.AgentID))
}

func (a *api) checkAppUnlockTarget(w http.ResponseWriter, r *http.Request, id string, lock appOperationLock, agent *agentClient) bool {
	status, ok := a.appUnlockStatus(w, r, id, lock, agent)
	if !ok {
		return false
	}
	if status.Locked && !status.Unlocked {
		message := "应用已锁定，请使用 Agent 连接密钥解锁"
		if status.RecoveryRequired {
			message = "应用关联的 Agent 不可用于解锁，请由管理员重新关联 Agent"
		}
		writeJSON(w, http.StatusLocked, map[string]string{"code": "APP_LOCKED", "error": message})
		return false
	}
	return true
}

func (a *api) requireAppUnlocked(w http.ResponseWriter, r *http.Request, id string) bool {
	lock, err := a.store.appOperationLock(id)
	if errors.Is(err, sql.ErrNoRows) {
		return true // 交由操作接口返回本站既有的应用缺失错误。
	}
	if err != nil {
		writeAppLockError(w, err)
		return false
	}
	return a.checkAppUnlock(w, r, id, lock)
}

func (a *api) appLockStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id := r.PathValue("id")
	lock, err := a.store.appOperationLock(id)
	if err != nil {
		writeAppLockError(w, err)
		return
	}
	if status, ok := a.appUnlockStatus(w, r, id, lock, a.resolveAgentByID(lock.AgentID)); ok {
		writeJSON(w, http.StatusOK, status)
	}
}

func (a *api) lockAppOperations(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validAppID(id) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "应用 ID 非法"})
		return
	}
	if !a.beginAppOp(id, true) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "应用有操作正在执行，或 Console 正在自更新，请稍后锁定"})
		return
	}
	defer a.unmarkBusy(id)
	defer a.lockAppEntity(id)()
	lock, err := a.store.appOperationLock(id)
	if err != nil {
		writeAppLockError(w, err)
		return
	}
	agent := a.resolveAgentByID(lock.AgentID)
	if lock.ID != "" {
		if status, ok := a.appUnlockStatus(w, r, id, lock, agent); ok {
			writeJSON(w, http.StatusOK, status)
		}
		return
	}
	if !usableLockAgent(agent) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "应用未关联配置了连接密钥的 Agent"})
		return
	}
	if _, err := a.store.db.Exec(`UPDATE entities SET data=json_set(data, '$.appLockID', ?) WHERE kind='app' AND id=?`,
		randomToken(), id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存应用锁定状态失败"})
		return
	}
	a.store.appendAudit(a.sessionUser(r), "锁定应用", id, "成功")
	writeJSON(w, http.StatusOK, appOperationLockStatus{Locked: true})
}

func (a *api) unlockAppOperations(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validAppID(id) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "应用 ID 非法"})
		return
	}
	sess, _, ok := a.currentSession(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录"})
		return
	}
	var body struct {
		Key string `json:"key"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil || body.Key == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请输入 Agent 连接密钥"})
		return
	}
	defer a.lockAppEntity(id)()
	lock, err := a.store.appOperationLock(id)
	if err != nil {
		writeAppLockError(w, err)
		return
	}
	if lock.ID == "" {
		writeJSON(w, http.StatusOK, appOperationLockStatus{})
		return
	}
	agent := a.resolveAgentByID(lock.AgentID)
	if !usableLockAgent(agent) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "应用未关联配置了连接密钥的 Agent"})
		return
	}
	if !a.verifyAppLockKey(w, r, sess.Username, id, "解锁应用", body.Key, agent) {
		return
	}
	now := time.Now()
	result, err := a.store.db.Exec(`UPDATE sessions SET app_unlocks=json_set(app_unlocks, ?, ?)
		WHERE lease_id=? AND expires_at>? AND (? - created_at) < ?`,
		appUnlockPath(id), lock.unlockBinding(agent), sess.LeaseID, now.UnixMilli(), now.UnixMilli(), sessionAbsoluteMax.Milliseconds())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存应用解锁状态失败"})
		return
	}
	if count, _ := result.RowsAffected(); count != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "当前登录会话已失效"})
		return
	}
	a.store.appendAudit(sess.Username, "解锁应用", id, "成功")
	writeJSON(w, http.StatusOK, appOperationLockStatus{Locked: true, Unlocked: true})
}

func (a *api) verifyAppLockKey(w http.ResponseWriter, r *http.Request, user, id, action, key string, agent *agentClient) bool {
	account := user + "\x00" + agent.base
	if !a.appUnlockLimiter.allow(r.RemoteAddr, account, time.Now()) {
		w.Header().Set("Retry-After", "60")
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "密钥验证尝试过多，请稍后重试"})
		return false
	}
	provided, expected := sha256.Sum256([]byte(key)), sha256.Sum256([]byte(agent.token))
	if subtle.ConstantTimeCompare(provided[:], expected[:]) != 1 {
		a.store.appendAudit(user, action, id, "密钥验证失败")
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "Agent 连接密钥错误"})
		return false
	}
	a.appUnlockLimiter.clearAccount(account)
	return true
}

func (a *api) relockAppSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, _, ok := a.currentSession(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录"})
		return
	}
	defer a.lockAppEntity(id)()
	lock, err := a.store.appOperationLock(id)
	if err != nil {
		writeAppLockError(w, err)
		return
	}
	if lock.ID != "" {
		if _, err := a.store.db.Exec(`UPDATE sessions SET app_unlocks=json_remove(app_unlocks, ?) WHERE lease_id=?`,
			appUnlockPath(id), sess.LeaseID); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "重新锁定失败"})
			return
		}
		a.store.appendAudit(sess.Username, "重新锁定应用", id, "成功")
	}
	writeJSON(w, http.StatusOK, appOperationLockStatus{Locked: lock.ID != ""})
}

func (a *api) disableAppLock(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !a.beginAppOp(id, true) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "应用有操作正在执行，请稍后取消锁定"})
		return
	}
	defer a.unmarkBusy(id)
	defer a.lockAppEntity(id)()
	lock, err := a.store.appOperationLock(id)
	if err != nil {
		writeAppLockError(w, err)
		return
	}
	if !a.checkAppUnlock(w, r, id, lock) {
		return
	}
	if lock.ID != "" {
		if _, err := a.store.db.Exec(`UPDATE entities SET data=json_remove(data, '$.appLockID') WHERE kind='app' AND id=?`, id); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "取消应用锁定失败"})
			return
		}
		a.store.appendAudit(a.sessionUser(r), "取消应用锁定", id, "成功")
	}
	writeJSON(w, http.StatusOK, appOperationLockStatus{})
}

// recoverAppLock 只修复缺少可用 Agent 的旧锁定记录。更换 Agent 需验证新密钥，并轮换锁代次。
func (a *api) recoverAppLock(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		AgentID string `json:"agentId"`
		Key     string `json:"key"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil ||
		strings.TrimSpace(body.AgentID) == "" || body.Key == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请选择 Agent 并填写其连接密钥"})
		return
	}
	if !a.beginAppOp(id, true) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "应用有操作正在执行，请稍后重新关联 Agent"})
		return
	}
	defer a.unmarkBusy(id)
	a.appConfigMu.Lock()
	defer a.appConfigMu.Unlock()
	defer a.lockAppEntity(id)()
	app, ok := a.requireAppConfig(w, id)
	if !ok {
		return
	}
	if app.AppLockID == "" || usableLockAgent(a.resolveAgentByID(app.AgentID)) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "当前应用可以正常管理，请从应用配置修改 Agent"})
		return
	}
	targetID := strings.TrimSpace(body.AgentID)
	target := a.resolveAgentByID(targetID)
	if !usableLockAgent(target) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "所选 Agent 不存在或未配置连接密钥"})
		return
	}
	user := a.sessionUser(r)
	if !a.verifyAppLockKey(w, r, user, id, "重新关联锁定应用", body.Key, target) {
		return
	}
	// 只写 Agent 及锁代次，保留环境变量、运行信息和历史数据。
	var raw string
	if err := a.store.db.QueryRow(`SELECT json_set(data, '$.agentId', ?, '$.appLockID', ?)
		FROM entities WHERE kind='app' AND id=?`, targetID, randomToken(), id).Scan(&raw); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "生成应用配置失败"})
		return
	}
	if msg, err := a.validateTongWebTargetUnique(id, json.RawMessage(raw)); err != nil || msg != "" {
		if err != nil {
			msg = "检查部署目标冲突失败"
		}
		writeJSON(w, http.StatusConflict, map[string]string{"error": msg})
		return
	}
	if err := a.store.putEntity("app", id, json.RawMessage(raw)); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "重新关联应用失败"})
		return
	}
	a.store.appendAudit(user, "重新关联锁定应用", id, "成功")
	writeJSON(w, http.StatusOK, appOperationLockStatus{Locked: true})
}
