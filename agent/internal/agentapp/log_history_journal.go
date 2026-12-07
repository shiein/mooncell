package agentapp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

type journalHistoryEntry struct {
	Cursor   string          `json:"__CURSOR"`
	Realtime string          `json:"__REALTIME_TIMESTAMP"`
	Priority string          `json:"PRIORITY"`
	Message  json.RawMessage `json:"MESSAGE"`
}

func (e journalHistoryEntry) message() string {
	var text string
	if json.Unmarshal(e.Message, &text) == nil {
		return text
	}
	var data []byte
	if json.Unmarshal(e.Message, &data) == nil {
		return string(data)
	}
	var values []string
	if json.Unmarshal(e.Message, &values) == nil {
		return strings.Join(values, "\n")
	}
	return string(e.Message)
}

func journalHistoryRow(e journalHistoryEntry, text string) historyRow {
	us, _ := strconv.ParseInt(e.Realtime, 10, 64)
	row := historyRow{TS: us / 1000, Level: lineLevel(text, priorityLevel(e.Priority)), Text: text}
	if len(text) > historyPreview {
		row.Text = historyTextPrefix(text[:historyPreview])
		row.Truncated = true
	}
	return row
}

func journalHistoryTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05.000000 UTC")
}

func (s *logHistorySnapshot) walkJournal(ctx context.Context, cursor string, reverse, after bool, visit func(journalHistoryEntry, int) bool) error {
	args := []string{"--no-pager", "--quiet", "--all", "--output=json", "--unit=" + unitName(s.binding.appID), "--until=" + journalHistoryTime(s.until)}
	if cursor == "" && !s.since.IsZero() {
		args = append(args, "--since="+journalHistoryTime(s.since))
	}
	if reverse {
		args = append(args, "--reverse")
	}
	if cursor != "" {
		option := "--cursor="
		if after {
			option = "--after-cursor="
		}
		args = append(args, option+cursor)
	}
	cmdCtx, stop := context.WithCancel(ctx)
	defer stop()
	cmd := exec.CommandContext(cmdCtx, "journalctl", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("无法启动 journalctl: %w", err)
	}
	scanner := bufio.NewScanner(output)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	var parseErr error
	stopped := false
	for scanner.Scan() {
		var entry journalHistoryEntry
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil || entry.Cursor == "" {
			parseErr = errors.New("journalctl 返回无法识别的日志条目")
			break
		}
		if cursor != "" && !s.since.IsZero() {
			us, err := strconv.ParseInt(entry.Realtime, 10, 64)
			if err != nil {
				parseErr = errors.New("journald 日志条目缺少有效时间")
				break
			}
			if us < s.since.UnixMicro() {
				if reverse {
					stopped = true
					break
				}
				continue
			}
		}
		if !visit(entry, len(scanner.Bytes())) {
			stopped = true
			break
		}
	}
	scanErr := scanner.Err()
	if stopped || parseErr != nil || scanErr != nil {
		stop()
	}
	err = cmd.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if parseErr != nil {
		return parseErr
	}
	if scanErr != nil {
		return fmt.Errorf("读取 journald 日志失败: %w", scanErr)
	}
	if !stopped && err != nil {
		detail := strings.TrimSpace(stderr.String())
		if len(detail) > 512 {
			detail = detail[:512]
		}
		return historyError(http.StatusBadGateway, fmt.Sprintf("journalctl 查询失败: %v %s", err, detail))
	}
	return nil
}

func (s *logHistorySnapshot) readJournalPage(ctx context.Context, pos historyPosition, page *historyPage) error {
	if s.since.After(s.until) {
		return nil
	}
	if pos.Anchor {
		return s.readJournalContext(ctx, pos.Journal, page)
	}
	scannedBytes := 0
	waitingForCursor := pos.Journal != ""
	nextAt := ""
	err := s.walkJournal(ctx, pos.Journal, false, false, func(entry journalHistoryEntry, length int) bool {
		if waitingForCursor {
			waitingForCursor = entry.Cursor != pos.Journal
			return !waitingForCursor
		}
		if nextAt != "" {
			page.Next = s.position(historyPosition{Journal: nextAt})
			return false
		}
		text := entry.message()
		page.Scanned++
		scannedBytes += length
		if strings.Contains(text, s.keyword) {
			row := journalHistoryRow(entry, text)
			row.Anchor = s.position(historyPosition{Journal: entry.Cursor, Anchor: true})
			page.Items = append(page.Items, row)
		}
		if len(page.Items) >= s.limit || page.Scanned >= historyScanRows || scannedBytes >= historyScanBytes {
			nextAt = entry.Cursor
		}
		return true
	})
	if err == nil && waitingForCursor {
		return historyError(http.StatusConflict, "上次定位的日志已离开 journald 保留范围，请重新查询")
	}
	return err
}

func (s *logHistorySnapshot) readJournalContext(ctx context.Context, cursor string, page *historyPage) error {
	found := false
	if err := s.walkJournal(ctx, cursor, true, false, func(entry journalHistoryEntry, _ int) bool {
		if len(page.Items) == 0 {
			found = entry.Cursor == cursor
			if !found {
				return false
			}
		}
		row := journalHistoryRow(entry, entry.message())
		row.Target = entry.Cursor == cursor
		page.Items = append(page.Items, row)
		return len(page.Items) <= historyContextRows
	}); err != nil {
		return err
	}
	if !found {
		return historyError(http.StatusConflict, "该日志已离开 journald 保留范围，请重新查询")
	}
	slices.Reverse(page.Items)
	after := 0
	if err := s.walkJournal(ctx, cursor, false, true, func(entry journalHistoryEntry, _ int) bool {
		page.Items = append(page.Items, journalHistoryRow(entry, entry.message()))
		after++
		return after < historyContextRows
	}); err != nil {
		return err
	}
	page.Scanned = len(page.Items)
	return nil
}
