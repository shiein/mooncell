package agentapp

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	historyTTL         = 15 * time.Minute
	maxHistorySessions = 64
	maxHistoryFiles    = 1024
	historyTimeout     = 20 * time.Second
	historyScanRows    = 50_000
	historyScanBytes   = 16 << 20
	historyPreview     = 16 << 10
	historyContextRows = 5
)

var errHistoryChanged = errors.New("日志文件已轮转、截断或移除，请刷新后重新查询")

func historyTextPrefix(text string) string {
	i := len(text) - 1
	for i >= 0 && !utf8.RuneStart(text[i]) {
		i--
	}
	if i >= 0 && !utf8.FullRuneInString(text[i:]) {
		return text[:i]
	}
	return text
}

// 查询只保存范围和文件版本。日志内容按页读取，同一行号始终指向快照内的单个文件。
type logHistorySnapshots struct {
	mu       sync.Mutex
	entries  map[string]*logHistorySnapshot
	archives historyArchiveCache
}

type logHistorySnapshot struct {
	id        string
	binding   historySource
	lastUsed  time.Time // 由快照缓存的锁保护，正在分页的查询会续期
	key       [32]byte
	files     []logHistoryFile
	warnings  []string
	since     time.Time
	until     time.Time
	keyword   string
	afterLine int64
	limit     int
}

type historySource struct {
	appID, kind, path, pm2Name, binPath string
}

type historyFileInfo struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	Current bool   `json:"current"`
}

type historyRow struct {
	File      string `json:"file,omitempty"`
	Line      int64  `json:"line,omitempty"`
	TS        int64  `json:"ts,omitempty"`
	Level     string `json:"level"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated,omitempty"`
	Anchor    string `json:"anchor,omitempty"`
	Target    bool   `json:"target,omitempty"`
}

type historyPage struct {
	Items     []historyRow `json:"items"`
	Snapshot  string       `json:"snapshot"`
	Next      string       `json:"next,omitempty"`
	Scanned   int          `json:"scanned"`
	FileCount int          `json:"fileCount,omitempty"`
	Since     int64        `json:"since,omitempty"`
	Until     int64        `json:"until,omitempty"`
	Warnings  []string     `json:"warnings,omitempty"`
}

// 行号从 1 开始。Recent 为当前行之前的物理行偏移，用于读取前文。
type historyPosition struct {
	Index   int     `json:"i,omitempty"`
	Offset  int64   `json:"o,omitempty"`
	Line    int64   `json:"l,omitempty"`
	Recent  []int64 `json:"r,omitempty"`
	Journal string  `json:"j,omitempty"`
	Anchor  bool    `json:"a,omitempty"`
}

func (s *logHistorySnapshot) position(p historyPosition) string {
	payload, _ := json.Marshal(p)
	sign := hmac.New(sha256.New, s.key[:])
	sign.Write(payload)
	return base64.RawURLEncoding.EncodeToString(append(payload, sign.Sum(nil)...))
}

func (s *logHistorySnapshot) readPosition(raw string, anchor bool) (historyPosition, bool) {
	if len(raw) > 4096 {
		return historyPosition{}, false
	}
	bytes, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(bytes) <= sha256.Size {
		return historyPosition{}, false
	}
	payload, tag := bytes[:len(bytes)-sha256.Size], bytes[len(bytes)-sha256.Size:]
	sign := hmac.New(sha256.New, s.key[:])
	sign.Write(payload)
	var pos historyPosition
	ok := hmac.Equal(sign.Sum(nil), tag) && json.Unmarshal(payload, &pos) == nil && pos.Anchor == anchor
	return pos, ok
}

func (s *logHistorySnapshots) get(id string, binding historySource, now time.Time) *logHistorySnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	item := s.entries[id]
	if item != nil && now.Sub(item.lastUsed) < historyTTL && item.binding == binding {
		item.lastUsed = now
		return item
	}
	return nil
}

func (s *logHistorySnapshots) put(item *logHistorySnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[string]*logHistorySnapshot)
	}
	var oldest *logHistorySnapshot
	for id, stored := range s.entries {
		if item.lastUsed.Sub(stored.lastUsed) >= historyTTL {
			delete(s.entries, id)
		} else if oldest == nil || stored.lastUsed.Before(oldest.lastUsed) {
			oldest = stored
		}
	}
	if len(s.entries) >= maxHistorySessions {
		delete(s.entries, oldest.id)
	}
	s.entries[item.id] = item
}

func readHistorySource(r *http.Request) (historySource, bool) {
	q := r.URL.Query()
	src := historySource{appID: r.PathValue("id"), kind: q.Get("source")}
	switch src.kind {
	case "file":
		src.path = q.Get("path")
		return src, src.path != ""
	case "journal":
		return src, q.Get("runner") == "systemd"
	case "nohup":
		src.binPath = q.Get("binPath")
		return src, q.Get("runner") == "nohup" && src.binPath != ""
	case "pm2-out", "pm2-err":
		src.pm2Name = pm2NameReq(r, src.appID)
		return src, q.Get("runner") == "pm2"
	}
	return src, false
}

func historyNumber(q url.Values, key string, fallback, max int64) (int64, error) {
	s := q.Get(key)
	if s == "" {
		return fallback, nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 || n > max {
		return 0, fmt.Errorf("无效的日志查询参数 %s", key)
	}
	return n, nil
}

type historyRequestError struct {
	status int
	err    error
}

func (e *historyRequestError) Error() string { return e.err.Error() }

func historyError(status int, message string) error {
	return &historyRequestError{status: status, err: errors.New(message)}
}

func respondHistoryError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	var specific *historyRequestError
	switch {
	case errors.As(err, &specific):
		status = specific.status
	case errors.Is(err, errHistoryChanged):
		status = http.StatusConflict
	case errors.Is(err, context.DeadlineExceeded):
		status = http.StatusGatewayTimeout
		err = errors.New("历史日志读取超时，可缩小范围或选择单个归档")
	case errors.Is(err, context.Canceled):
		return
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func (a *agent) historyRequest(w http.ResponseWriter, r *http.Request) (historySource, context.Context, func(), bool) {
	w.Header().Set("Cache-Control", "no-store")
	if !requireValidID(w, r.PathValue("id")) {
		return historySource{}, nil, nil, false
	}
	src, ok := readHistorySource(r)
	if !ok {
		respondHistoryError(w, historyError(http.StatusBadRequest, "无效的历史日志源"))
		return historySource{}, nil, nil, false
	}
	release, ok := a.acquireLogStream()
	if !ok {
		respondHistoryError(w, historyError(http.StatusTooManyRequests, "日志读取并发已达上限，请稍后重试"))
		return historySource{}, nil, nil, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), historyTimeout)
	return src, ctx, func() { cancel(); release() }, true
}

func (a *agent) logHistoryFiles(w http.ResponseWriter, r *http.Request) {
	src, ctx, done, ok := a.historyRequest(w, r)
	if !ok {
		return
	}
	defer done()
	files, warnings, err := a.historyFiles(ctx, src)
	if err != nil {
		respondHistoryError(w, err)
		return
	}
	out := make([]historyFileInfo, 0, len(files))
	for _, file := range files {
		out = append(out, file.historyFileInfo)
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": out, "warnings": warnings})
}

func (a *agent) newHistorySnapshot(ctx context.Context, src historySource, q url.Values, now time.Time) (*logHistorySnapshot, error) {
	keyword := strings.TrimSpace(q.Get("q"))
	if len(keyword) > 512 {
		return nil, historyError(http.StatusBadRequest, "搜索关键字最多 512 字节")
	}
	limit, err := historyNumber(q, "limit", 100, 200)
	if err != nil || limit == 0 {
		return nil, historyError(http.StatusBadRequest, "每页行数须为 1 到 200")
	}
	after, err := historyNumber(q, "afterLine", 0, 1<<53-1)
	if err != nil {
		return nil, historyError(http.StatusBadRequest, err.Error())
	}
	s := &logHistorySnapshot{id: rand.Text(), lastUsed: now, binding: src, until: now, keyword: keyword, afterLine: after, limit: int(limit)}
	if _, err := rand.Read(s.key[:]); err != nil {
		return nil, err
	}
	if src.kind == "journal" {
		since, sinceErr := historyNumber(q, "since", 0, 253402300799)
		until, untilErr := historyNumber(q, "until", 0, 253402300799)
		if sinceErr != nil || untilErr != nil || (until != 0 && until < since) || after != 0 || q.Get("file") != "" {
			return nil, historyError(http.StatusBadRequest, "无效的 journald 时间范围")
		}
		if since != 0 {
			s.since = time.Unix(since, 0)
		}
		if until != 0 {
			end := time.Unix(until, 999999999)
			if end.Before(now) {
				s.until = end
			}
		}
		return s, nil
	}
	if q.Get("since") != "" || q.Get("until") != "" {
		return nil, historyError(http.StatusBadRequest, "文件日志请按文件或行号查询")
	}
	files, warnings, err := a.historyFiles(ctx, src)
	if err != nil {
		return nil, err
	}
	selected := q.Get("file")
	if selected != "" {
		for _, file := range files {
			if file.ID == selected {
				s.files = append(s.files, file)
				return s, nil
			}
		}
		return nil, errHistoryChanged
	}
	if after > 0 {
		return nil, historyError(http.StatusBadRequest, "按行跳转时请选择单个日志文件")
	}
	if len(files) > maxHistoryFiles {
		return nil, historyError(http.StatusRequestEntityTooLarge, "当前日志源归档较多，请选择单个文件查询")
	}
	s.files = files
	s.warnings = warnings
	return s, nil
}

func (a *agent) searchLogHistory(w http.ResponseWriter, r *http.Request) {
	src, ctx, done, ok := a.historyRequest(w, r)
	if !ok {
		return
	}
	defer done()
	q := r.URL.Query()
	snapshotID, cursor, anchor := q.Get("snapshot"), q.Get("cursor"), q.Get("anchor")
	now := time.Now()
	pos := historyPosition{Line: 1}
	var snapshot *logHistorySnapshot
	var err error
	if snapshotID == "" && cursor == "" && anchor == "" {
		snapshot, err = a.newHistorySnapshot(ctx, src, q, now)
	} else {
		snapshot = a.logHistory.get(snapshotID, src, now)
		if snapshot == nil {
			err = historyError(http.StatusConflict, "日志查询快照已失效，请重新搜索")
		} else if cursor != "" || anchor != "" {
			key := cursor
			if anchor != "" {
				key = anchor
			}
			if pos, ok = snapshot.readPosition(key, anchor != ""); !ok || (cursor != "" && anchor != "") {
				err = historyError(http.StatusBadRequest, "无效的日志定位游标")
			}
		}
	}
	if err != nil {
		respondHistoryError(w, err)
		return
	}
	page := historyPage{Items: []historyRow{}, Snapshot: snapshot.id, FileCount: len(snapshot.files), Warnings: snapshot.warnings}
	if snapshot.binding.kind == "journal" {
		if !snapshot.since.IsZero() {
			page.Since = snapshot.since.UnixMilli()
		}
		page.Until = snapshot.until.UnixMilli()
		err = snapshot.readJournalPage(ctx, pos, &page)
	} else {
		err = snapshot.readFilePage(ctx, pos, &page, &a.logHistory.archives)
	}
	if err != nil {
		respondHistoryError(w, err)
		return
	}
	if snapshotID == "" && (len(page.Items) > 0 || page.Next != "") {
		a.logHistory.put(snapshot)
	}
	writeJSON(w, http.StatusOK, page)
}
