package consoleapp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"
)

// 每次分页、定位和上下文读取均按当前应用配置派生路由。浏览器只选日志类型与已声明路径。
func (a *api) agentLogHistory(suffix string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id := r.PathValue("id")
		raw, ok := a.store.getEntity("app", id)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "应用不存在"})
			return
		}
		var app appConfig
		if json.Unmarshal(raw, &app) != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取应用日志配置失败"})
			return
		}
		query, errStatus := historyAgentQuery(r.URL.Query(), app)
		if errStatus != 0 {
			message := "该应用不支持此历史日志源"
			if errStatus == http.StatusForbidden {
				message = "日志路径不属于该应用声明的 logPaths"
			}
			writeJSON(w, errStatus, map[string]string{"error": message})
			return
		}
		cl := a.resolveAgentByID(app.AgentID)
		if a.unknownAgent(w, cl) {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		path := "/api/apps/" + url.PathEscape(id) + "/logs/history"
		if suffix != "" {
			path += "/" + suffix
		}
		resp, err := cl.getStream(ctx, path+"?"+query.Encode())
		if err != nil {
			relayAgent(w, 0, nil, err)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound && !strings.Contains(resp.Header.Get("Content-Type"), "application/json") {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "该 Agent 版本未提供历史日志接口，请更新 Agent"})
			return
		}
		const maxHistoryResponse = 24 << 20
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxHistoryResponse+1))
		if len(body) > maxHistoryResponse {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "Agent 日志响应超过大小限制"})
			return
		}
		relayAgent(w, resp.StatusCode, body, err)
	}
}

func historyAgentQuery(input url.Values, app appConfig) (url.Values, int) {
	source := input.Get("source")
	q := url.Values{"source": {source}}
	switch source {
	case "file":
		path := input.Get("path")
		if !appConfigDeclaresLog(app, path) {
			return nil, http.StatusForbidden
		}
		q.Set("path", filepath.Clean(path))
	case "journal":
		switch app.Type {
		case "java-jar", "native-binary", "python", "node":
		default:
			return nil, http.StatusBadRequest
		}
		if app.Runner != "" && app.Runner != "systemd" {
			return nil, http.StatusBadRequest
		}
		q.Set("runner", "systemd")
	case "nohup":
		if app.Runner != "nohup" {
			return nil, http.StatusBadRequest
		}
		q.Set("runner", "nohup")
		q.Set("binPath", appBinPath(app))
	case "pm2-out", "pm2-err":
		if app.Runner != "pm2" {
			return nil, http.StatusBadRequest
		}
		q.Set("runner", "pm2")
		q.Set("pm2Name", strings.TrimSpace(app.Pm2Name))
	default:
		return nil, http.StatusBadRequest
	}
	for _, field := range []string{"q", "file", "afterLine", "limit", "since", "until", "snapshot", "cursor", "anchor"} {
		if value := input.Get(field); value != "" {
			q.Set(field, value)
		}
	}
	return q, 0
}
