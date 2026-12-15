package browserworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"mooncell/console/internal/browserproto"
)

const clipboardIsolatedWorldName = "mooncell-readonly-selection-v1"

var errClipboardCapabilityDisabled = errors.New("该站点未开启剪贴板能力")

type clipboardTargetSnapshot struct {
	tab           *sessionTab
	frameID       string
	documentEpoch uint64
}

func (c *sessionController) clipboardTarget(tabID string, epoch uint64) (clipboardTargetSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return clipboardTargetSnapshot{}, errors.New("远程浏览器会话正在关闭")
	}
	if err := c.requireCurrentEpoch(epoch); err != nil {
		return clipboardTargetSnapshot{}, err
	}
	if tabID == "" || tabID != c.activeTabID {
		return clipboardTargetSnapshot{}, errors.New("目标标签不是活动标签")
	}
	tab := c.tabs[tabID]
	if tab == nil {
		return clipboardTargetSnapshot{}, errors.New("目标标签不存在")
	}
	if tab.mainFrameID == "" || tab.documentEpoch == 0 {
		return clipboardTargetSnapshot{}, errors.New("远端文档状态尚未就绪，无法确认焦点")
	}
	return clipboardTargetSnapshot{tab: tab, frameID: tab.mainFrameID, documentEpoch: tab.documentEpoch}, nil
}

func (c *sessionController) clipboardTargetStillCurrent(target clipboardTargetSnapshot) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing || target.tab == nil {
		return false
	}
	current := c.tabs[target.tab.id]
	return current == target.tab &&
		target.tab.id == c.activeTabID &&
		target.tab.mainFrameID == target.frameID &&
		target.tab.documentEpoch == target.documentEpoch
}

// runFixedIsolatedProbe executes one compile-time constant probe inside the fixed
// CDP isolated world. probe must never contain client-, page-, or configuration-controlled input.
func (c *sessionController) runFixedIsolatedProbe(tab *sessionTab, frameID, probe string) (json.RawMessage, error) {
	if tab == nil || frameID == "" {
		return nil, errors.New("目标标签或主框架不存在")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	worldRaw, err := c.cdp.Call(ctx, tab.cdpSessionID, "Page.createIsolatedWorld", map[string]any{
		"frameId":   frameID,
		"worldName": clipboardIsolatedWorldName,
	})
	if err != nil {
		return nil, fmt.Errorf("创建隔离执行环境失败: %w", err)
	}
	var world struct {
		ExecutionContextID int `json:"executionContextId"`
	}
	if err := decodeCDPResult(worldRaw, &world); err != nil || world.ExecutionContextID == 0 {
		return nil, errors.New("隔离执行环境响应非法")
	}
	evalRaw, err := c.cdp.Call(ctx, tab.cdpSessionID, "Runtime.evaluate", map[string]any{
		"expression":            probe,
		"contextId":             world.ExecutionContextID,
		"returnByValue":         true,
		"includeCommandLineAPI": false,
	})
	if err != nil {
		return nil, fmt.Errorf("执行固定只读探针失败: %w", err)
	}
	var evaluated struct {
		Result struct {
			Type  string          `json:"type"`
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails json.RawMessage `json:"exceptionDetails"`
	}
	if err := decodeCDPResult(evalRaw, &evaluated); err != nil {
		return nil, errors.New("固定只读探针响应非法")
	}
	if len(evaluated.ExceptionDetails) != 0 && string(evaluated.ExceptionDetails) != "null" {
		return nil, errors.New("固定只读探针执行异常")
	}
	if evaluated.Result.Type != "object" || len(evaluated.Result.Value) == 0 || string(evaluated.Result.Value) == "null" {
		return nil, errors.New("固定只读探针未返回可读结果")
	}
	return evaluated.Result.Value, nil
}

func decodeClipboardProbeResult(raw json.RawMessage) (browserproto.ClipboardCopyResultPayload, error) {
	var out browserproto.ClipboardCopyResultPayload
	if err := browserproto.DecodeStrictJSON(raw, &out); err != nil {
		return browserproto.ClipboardCopyResultPayload{}, errors.New("固定只读探针结果结构非法")
	}
	return out, nil
}

func normalizedCopyFailureReason(reason string) string {
	switch reason {
	case "sensitive_input", "empty_selection", "unsupported_input", "cross_frame_focus", "too_large", "unfocused_document", "document_changed":
		return reason
	default:
		return "probe_failed"
	}
}

func (c *sessionController) handleClipboardCopy(p browserproto.ClipboardCopyPayload) error {
	if !c.site.Capabilities.AllowClipboard {
		return errClipboardCapabilityDisabled
	}
	target, err := c.clipboardTarget(p.TabID, p.Epoch)
	if err != nil {
		return err
	}
	raw, err := c.runFixedIsolatedProbe(target.tab, target.frameID, ReadOnlySelectionProbeJS)
	if err != nil {
		return err
	}
	result, err := decodeClipboardProbeResult(raw)
	if err != nil {
		return err
	}
	// The probe also caps by character count; this byte cap is the authoritative protocol ceiling.
	if result.OK && (result.Text == "" || len(result.Text) > browserproto.DefaultClipboardMaxBytes) {
		result.OK = false
		if result.Text == "" {
			result.Reason = "empty_selection"
		} else {
			result.Reason = "too_large"
		}
	}
	if !result.OK {
		result.Text = ""
		result.Reason = normalizedCopyFailureReason(result.Reason)
	}
	if !c.clipboardTargetStillCurrent(target) {
		result.OK = false
		result.Text = ""
		result.Reason = "document_changed"
	}
	c.emitEvent(browserproto.ServerEvent{
		Type:        browserproto.EvtClipboard,
		Epoch:       p.Epoch,
		ActiveTabID: p.TabID,
		Text:        result.Text,
		Reason:      result.Reason,
	})
	return nil
}

func pasteFocusError(reason string) error {
	switch reason {
	case "unfocused_document":
		return errors.New("远端文档当前没有可信焦点，已拒绝粘贴")
	case "cross_frame_focus":
		return errors.New("远端焦点位于嵌入框架，已拒绝粘贴")
	case "readonly_focus":
		return errors.New("远端焦点为只读或禁用控件，已拒绝粘贴")
	case "unsupported_input":
		return errors.New("远端焦点不是可接受纯文本粘贴的控件，已拒绝粘贴")
	default:
		return errors.New("远端焦点不是可编辑文本区域，已拒绝粘贴")
	}
}

func (c *sessionController) handleClipboardPaste(p browserproto.ClipboardPastePayload) error {
	if !c.site.Capabilities.AllowClipboard {
		return errClipboardCapabilityDisabled
	}
	if p.Text == "" {
		return errors.New("粘贴文本为空")
	}
	if len(p.Text) > browserproto.DefaultClipboardMaxBytes {
		return errors.New("粘贴文本超过 16 KiB 上限")
	}
	target, err := c.clipboardTarget(p.TabID, p.Epoch)
	if err != nil {
		return err
	}
	raw, err := c.runFixedIsolatedProbe(target.tab, target.frameID, PasteTargetProbeJS)
	if err != nil {
		return err
	}
	probe, err := decodeClipboardProbeResult(raw)
	if err != nil {
		return err
	}
	if !probe.OK {
		return pasteFocusError(probe.Reason)
	}
	if !c.clipboardTargetStillCurrent(target) {
		return errors.New("远端文档已切换，粘贴已取消")
	}
	pasteCtx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	_, err = c.cdp.Call(pasteCtx, target.tab.cdpSessionID, "Input.insertText", map[string]any{"text": p.Text})
	return err
}

func clipboardIPCErrorCode(err error) string {
	if errors.Is(err, errClipboardCapabilityDisabled) {
		return browserproto.CodeCapabilityDisabled
	}
	msg := err.Error()
	if containsAnyFold(msg, "代次", "epoch", "stale") {
		return browserproto.CodeStaleEpoch
	}
	return browserproto.CodeClipboardDenied
}

func containsAnyFold(s string, needles ...string) bool {
	lower := strings.ToLower(s)
	for _, needle := range needles {
		if strings.Contains(lower, strings.ToLower(needle)) {
			return true
		}
	}
	return false
}
