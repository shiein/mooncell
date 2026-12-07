package consoleapp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxAppTags      = 32
	maxAppTagLength = 64
)

func normalizeAppTags(input []string) ([]string, error) {
	if len(input) > maxAppTags {
		return nil, fmt.Errorf("每个应用最多 %d 个标签", maxAppTags)
	}
	tags := make([]string, 0, len(input))
	seen := make(map[string]bool, len(input))
	for _, raw := range input {
		tag := strings.TrimSpace(raw)
		if tag == "" || strings.ContainsFunc(tag, unicode.IsControl) {
			return nil, fmt.Errorf("标签不能为空或包含控制字符")
		}
		if utf8.RuneCountInString(tag) > maxAppTagLength {
			return nil, fmt.Errorf("单个标签最多 %d 个字符", maxAppTagLength)
		}
		if !seen[tag] {
			tags = append(tags, tag)
			seen[tag] = true
		}
	}
	return tags, nil
}

func (a *api) putAppTags(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validAppID(id) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "应用 ID 非法"})
		return
	}
	var input struct {
		Tags []string `json:"tags"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&input); err != nil || input.Tags == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请提供标签列表"})
		return
	}
	tags, err := normalizeAppTags(input.Tags)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	defer a.lockAppEntity(id)()
	raw, exists := a.store.getEntity("app", id)
	if !exists {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "应用不存在"})
		return
	}
	var app struct {
		appOperationLock
		Name string `json:"name"`
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &app) != nil || json.Unmarshal(raw, &fields) != nil || fields == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "应用配置损坏"})
		return
	}
	if !a.checkAppUnlock(w, r, id, app.appOperationLock) {
		return
	}

	fields["tags"], err = json.Marshal(tags)
	if err == nil {
		raw, err = json.Marshal(fields)
	}
	if err == nil {
		err = a.store.putEntity("app", id, raw)
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存应用标签失败"})
		return
	}
	a.store.appendAudit(a.sessionUser(r), "修改应用标签", app.Name, "成功")
	writeJSON(w, http.StatusOK, map[string][]string{"tags": tags})
}
