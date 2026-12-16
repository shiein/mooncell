package browserworker

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"mooncell/console/internal/browserproto"
)

var errStaleEpoch = errors.New("输入代次已过期")

func (c *sessionController) requireCurrentEpoch(epoch uint64) error {
	if epoch == 0 {
		return errors.New("缺少输入代次")
	}
	if epoch != c.frameGate.Epoch() {
		return errStaleEpoch
	}
	return nil
}

func (c *sessionController) requireActiveTab(tabID string, epoch uint64) (*sessionTab, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return nil, errors.New("远程浏览器会话正在关闭")
	}
	if err := c.requireCurrentEpoch(epoch); err != nil {
		return nil, err
	}
	if tabID == "" || tabID != c.activeTabID {
		return nil, errors.New("目标标签不是活动标签")
	}
	tab := c.tabs[tabID]
	if tab == nil {
		return nil, errors.New("目标标签不存在")
	}
	return tab, nil
}

const maxIMECommitBytes = 512

func (c *sessionController) currentViewport() browserproto.Viewport {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.viewport
}

func (c *sessionController) handleInput(p browserproto.InputPayload) error {
	tab, err := c.requireActiveTab(p.TabID, p.Epoch)
	if err != nil {
		return err
	}
	switch p.InputType {
	case "pointer":
		var typ string
		switch p.Action {
		case "down":
			typ = "mousePressed"
		case "up":
			typ = "mouseReleased"
		case "move":
			typ = "mouseMoved"
		default:
			return fmt.Errorf("未知指针动作 %q", p.Action)
		}
		button := "none"
		if typ == "mouseMoved" {
			// DOM Button is undefined for ordinary movement. Derive the drag button from
			// the CDP buttons bitmask (1=left, 2=right, 4=middle); otherwise movement must
			// not accidentally become a left-button drag.
			switch {
			case p.Buttons&1 != 0:
				button = "left"
			case p.Buttons&2 != 0:
				button = "right"
			case p.Buttons&4 != 0:
				button = "middle"
			}
		} else {
			switch p.Button {
			case 0:
				button = "left"
			case 1:
				button = "middle"
			case 2:
				button = "right"
			}
		}
		if !finiteFloat(p.X) || !finiteFloat(p.Y) {
			return errors.New("指针坐标不是有限数值")
		}
		if p.Button < 0 || p.Button > 2 || p.Buttons < 0 || p.Buttons > 7 {
			return errors.New("指针按键状态越界")
		}
		if p.Modifiers < 0 || p.Modifiers > 15 {
			return errors.New("修饰键状态越界")
		}
		if p.ClickCount < 0 || p.ClickCount > 4 {
			return errors.New("点击次数越界")
		}
		vp := c.currentViewport()
		params := map[string]any{
			"type":      typ,
			"x":         clampFloat(p.X, 0, float64(vp.Width)),
			"y":         clampFloat(p.Y, 0, float64(vp.Height)),
			"button":    button,
			"buttons":   p.Buttons,
			"modifiers": p.Modifiers,
		}
		if typ != "mouseMoved" {
			params["clickCount"] = p.ClickCount
			if params["clickCount"] == 0 {
				params["clickCount"] = 1
			}
		}
		err := c.cdp.Send(tab.cdpSessionID, "Input.dispatchMouseEvent", params)
		return err
	case "wheel":
		if !finiteFloat(p.X) || !finiteFloat(p.Y) || !finiteFloat(p.DeltaX) || !finiteFloat(p.DeltaY) {
			return errors.New("滚轮参数不是有限数值")
		}
		if p.Modifiers < 0 || p.Modifiers > 15 {
			return errors.New("修饰键状态越界")
		}
		vp := c.currentViewport()
		err := c.cdp.Send(tab.cdpSessionID, "Input.dispatchMouseEvent", map[string]any{
			"type":      "mouseWheel",
			"x":         clampFloat(p.X, 0, float64(vp.Width)),
			"y":         clampFloat(p.Y, 0, float64(vp.Height)),
			"deltaX":    clampFloat(p.DeltaX, -2400, 2400),
			"deltaY":    clampFloat(p.DeltaY, -2400, 2400),
			"modifiers": p.Modifiers,
		})
		return err
	case "key":
		var typ string
		switch p.Action {
		case "down":
			typ = "rawKeyDown"
			if p.Text != "" || utf8.RuneCountInString(p.Key) == 1 || p.Key == "Enter" {
				typ = "keyDown"
			}
		case "up":
			typ = "keyUp"
		default:
			return fmt.Errorf("未知键盘动作 %q", p.Action)
		}
		if len(p.Key) > 64 || len(p.Code) > 64 || len(p.Text) > 16 {
			return errors.New("键盘字段过长")
		}
		if p.KeyCode < 0 || p.KeyCode > 65535 || p.Modifiers < 0 || p.Modifiers > 15 {
			return errors.New("键盘编码或修饰键状态越界")
		}
		params := map[string]any{
			"type":                  typ,
			"key":                   p.Key,
			"code":                  p.Code,
			"windowsVirtualKeyCode": p.KeyCode,
			"nativeVirtualKeyCode":  p.KeyCode,
			"modifiers":             p.Modifiers,
			"autoRepeat":            p.AutoRepeat,
		}
		if typ == "keyDown" || typ == "rawKeyDown" {
			if commands := macEditingCommands(p.Code, p.Modifiers); len(commands) > 0 {
				params["commands"] = commands
			}
		}
		if typ == "keyDown" && p.Text != "" {
			params["text"] = p.Text
		}
		err := c.cdp.Send(tab.cdpSessionID, "Input.dispatchKeyEvent", params)
		return err
	case "ime":
		if p.Text == "" {
			return errors.New("IME 文本为空")
		}
		// Keep IME commits bounded to single-composition granularity so IME cannot be used
		// to smuggle bulk/multiline clipboard pastes when allow_clipboard=false (§8).
		if len(p.Text) > maxIMECommitBytes {
			return errors.New("单次 IME 文本超过 512 字节上限")
		}
		if strings.ContainsAny(p.Text, "\r\n") {
			return errors.New("IME 文本不允许包含换行，请使用回车键或受控粘贴")
		}
		err := c.cdp.Send(tab.cdpSessionID, "Input.insertText", map[string]any{"text": p.Text})
		return err
	default:
		return fmt.Errorf("未知输入类型 %q", p.InputType)
	}
}

func finiteFloat(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func clampFloat(v, min, max float64) float64 {
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}

func (c *sessionController) handleNavigate(p browserproto.NavigatePayload) error {
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return errors.New("远程浏览器会话正在关闭")
	}
	if err := c.requireCurrentEpoch(p.Epoch); err != nil {
		c.mu.Unlock()
		return err
	}
	tabID := p.TabID
	if tabID == "" {
		tabID = c.activeTabID
	}
	tab := c.tabs[tabID]
	c.mu.Unlock()
	if tab == nil {
		return errors.New("目标标签不存在")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	switch p.Action {
	case "go":
		if strings.TrimSpace(p.URL) == "" {
			return errors.New("目标地址不能为空")
		}
		full, _, _, err := c.site.ValidateNavigationTarget(p.URL)
		if err != nil {
			return err
		}
		_, err = c.cdp.Call(ctx, tab.cdpSessionID, "Page.navigate", map[string]any{"url": full})
		return err
	case "home":
		_, err := c.cdp.Call(ctx, tab.cdpSessionID, "Page.navigate", map[string]any{"url": c.site.HomeURL.String()})
		return err
	case "reload":
		_, err := c.cdp.Call(ctx, tab.cdpSessionID, "Page.reload", map[string]any{"ignoreCache": false})
		return err
	case "stop":
		_, err := c.cdp.Call(ctx, tab.cdpSessionID, "Page.stopLoading", nil)
		return err
	case "back", "forward":
		res, err := c.cdp.Call(ctx, tab.cdpSessionID, "Page.getNavigationHistory", nil)
		if err != nil {
			return err
		}
		var history struct {
			CurrentIndex int `json:"currentIndex"`
			Entries      []struct {
				ID int `json:"id"`
			} `json:"entries"`
		}
		if err := decodeCDPResult(res, &history); err != nil {
			return err
		}
		next := history.CurrentIndex
		if p.Action == "back" {
			next--
		} else {
			next++
		}
		if next < 0 || next >= len(history.Entries) {
			return errors.New("没有可导航的历史记录")
		}
		_, err = c.cdp.Call(ctx, tab.cdpSessionID, "Page.navigateToHistoryEntry", map[string]any{"entryId": history.Entries[next].ID})
		return err
	default:
		return fmt.Errorf("未知导航动作 %q", p.Action)
	}
}

func (c *sessionController) handleTab(p browserproto.TabControlPayload) error {
	if p.Action == "new" || p.Action == "activate" || p.Action == "close" {
		if err := c.requireCurrentEpoch(p.Epoch); err != nil {
			return err
		}
	}
	switch p.Action {
	case "new":
		c.mu.Lock()
		count := len(c.tabs)
		closing := c.closing
		c.mu.Unlock()
		if closing {
			return errors.New("远程浏览器会话正在关闭")
		}
		if count >= c.maxTabs {
			return fmt.Errorf("远程标签数量已达上限 %d", c.maxTabs)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		res, err := c.cdp.Call(ctx, "", "Target.createTarget", map[string]any{"url": "about:blank", "browserContextId": c.browserContextID})
		cancel()
		if err != nil {
			return err
		}
		var created struct {
			TargetID string `json:"targetId"`
		}
		if err := decodeCDPResult(res, &created); err != nil {
			return err
		}
		activateCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _ = c.cdp.Call(activateCtx, "", "Target.activateTarget", map[string]any{"targetId": created.TargetID})
		cancel()
		return nil
	case "activate":
		c.mu.Lock()
		tab := c.tabs[p.TabID]
		c.mu.Unlock()
		return c.activateTab(tab, true)
	case "close":
		c.mu.Lock()
		tab := c.tabs[p.TabID]
		c.mu.Unlock()
		if tab == nil {
			return errors.New("目标标签不存在")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, err := c.cdp.Call(ctx, "", "Target.closeTarget", map[string]any{"targetId": tab.targetID})
		cancel()
		return err
	case "pauseStream":
		c.setStreamPaused(true)
		return nil
	case "resumeStream":
		c.setStreamPaused(false)
		return nil
	default:
		return fmt.Errorf("未知标签动作 %q", p.Action)
	}
}

func (c *sessionController) setStreamPaused(paused bool) {
	c.activationMu.Lock()
	defer c.activationMu.Unlock()
	c.mu.Lock()
	if c.closing || (paused && c.streamPaused) {
		c.mu.Unlock()
		return
	}
	// Resume is also the reconnect/keyframe-request operation: even when the stream was
	// not explicitly paused, force a fresh epoch and restart screencast. Frames emitted
	// while no Console controller was subscribed may otherwise leave FrameGate waiting
	// for an acknowledgement that can never arrive on a static page.
	c.streamPaused = paused
	c.advanceEpochLocked()
	active := c.tabs[c.activeTabID]
	// Page.captureScreenshot can block while JS is waiting on a modal.
	// Finish the handshake first so the user can dismiss it.
	if active != nil && active.dialog != nil {
		active.resumeAfterDialog = !paused
		c.mu.Unlock()
		c.emitTabs()
		return
	}
	c.mu.Unlock()
	c.screencastMu.Lock()
	if paused {
		if active != nil {
			c.stopScreencastLocked(active)
		}
		c.screencastMu.Unlock()
		c.emitTabs()
		return
	}
	if active != nil {
		c.restartStreamLocked(active)
	}
	c.screencastMu.Unlock()
	c.emitTabs()
}

func (c *sessionController) resumeDialogStream(tab *sessionTab) {
	c.screencastMu.Lock()
	defer c.screencastMu.Unlock()
	c.mu.Lock()
	ok := !c.closing && !c.streamPaused && c.tabs[c.activeTabID] == tab
	if ok && tab.dialog != nil {
		tab.resumeAfterDialog = true
		ok = false
	}
	c.mu.Unlock()
	if ok {
		c.restartStreamLocked(tab)
	}
}

func (c *sessionController) restartStreamLocked(active *sessionTab) {
	c.stopScreencastLocked(active)
	if err := c.captureStaticKeyframe(active); err != nil {
		c.emitError(browserproto.CodeRuntimeUnavailable, "恢复静态首帧失败")
	}
	if err := c.startScreencastLocked(active); err != nil {
		c.emitError(browserproto.CodeRuntimeUnavailable, "恢复画面推流失败")
	}
}

// applyViewportAndZoom applies the fixed viewport emulation commands to one tab. Zoom is
// optional Chromium functionality; its command failure is intentionally non-fatal, but its
// numeric range is validated before any viewport mutation occurs.
func (c *sessionController) applyViewportAndZoom(ctx context.Context, tab *sessionTab, viewport browserproto.Viewport, zoom float64) error {
	if tab == nil {
		return errors.New("活动标签不存在")
	}
	if err := viewport.Validate(); err != nil {
		return err
	}
	if zoom != 0 && (zoom < 0.5 || zoom > 2) {
		return errors.New("页面缩放越界")
	}
	dsf := viewport.DeviceScaleFactor
	if dsf == 0 {
		dsf = 1
	}
	metricsCtx, metricsCancel := context.WithTimeout(ctx, 3*time.Second)
	_, err := c.cdp.Call(metricsCtx, tab.cdpSessionID, "Emulation.setDeviceMetricsOverride", map[string]any{
		"width": viewport.Width, "height": viewport.Height,
		"screenWidth": viewport.Width, "screenHeight": viewport.Height,
		"deviceScaleFactor": dsf, "mobile": false,
		"screenOrientation": map[string]any{"angle": 0, "type": "landscapePrimary"},
	})
	metricsCancel()
	if err != nil {
		return err
	}
	if zoom > 0 {
		zoomCtx, zoomCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		// Older Chromium builds may not implement this command; viewport/screencast correctness
		// must not depend on optional page-scale support.
		_, _ = c.cdp.Call(zoomCtx, tab.cdpSessionID, "Emulation.setPageScaleFactor", map[string]any{"pageScaleFactor": zoom})
		zoomCancel()
	}
	return nil
}

func (c *sessionController) handleResize(p browserproto.ResizePayload) error {
	c.activationMu.Lock()
	defer c.activationMu.Unlock()
	if err := c.requireCurrentEpoch(p.Epoch); err != nil {
		return err
	}
	if err := p.Viewport.Validate(); err != nil {
		return err
	}
	if p.Zoom != 0 && (p.Zoom < 0.5 || p.Zoom > 2) {
		return errors.New("页面缩放越界")
	}
	c.mu.Lock()
	tab := c.tabs[c.activeTabID]
	nextZoom := c.zoom
	if p.Zoom > 0 {
		nextZoom = p.Zoom
	}
	c.mu.Unlock()
	if tab == nil {
		return errors.New("活动标签不存在")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	err := c.applyViewportAndZoom(ctx, tab, p.Viewport, nextZoom)
	cancel()
	if err != nil {
		return err
	}
	c.screencastMu.Lock()
	c.mu.Lock()
	if c.closing || c.tabs[c.activeTabID] != tab {
		c.mu.Unlock()
		c.screencastMu.Unlock()
		return errors.New("活动标签不存在")
	}
	c.viewport = p.Viewport
	c.zoom = nextZoom
	c.advanceEpochLocked()
	streamPaused := c.streamPaused
	c.mu.Unlock()
	if !streamPaused {
		c.stopScreencastLocked(tab)
		err = c.startScreencastLocked(tab)
	}
	c.screencastMu.Unlock()
	if err != nil {
		return err
	}
	c.emitTabs()
	return nil
}

func (c *sessionController) handleDialogResponse(p browserproto.DialogResponsePayload) error {
	c.mu.Lock()
	tab := c.tabs[p.TabID]
	valid := tab != nil && tab.dialog != nil && tab.dialog.DialogID == p.DialogID
	c.mu.Unlock()
	if !valid {
		return errors.New("远端对话框不存在或已过期")
	}
	params := map[string]any{"accept": p.Accept}
	if p.PromptText != "" {
		if len(p.PromptText) > 4096 {
			return errors.New("对话框输入过长")
		}
		params["promptText"] = p.PromptText
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_, err := c.cdp.Call(ctx, tab.cdpSessionID, "Page.handleJavaScriptDialog", params)
	cancel()
	if err != nil {
		return err
	}
	c.clearDialog(tab.cdpSessionID, p.DialogID)
	return nil
}

func (c *sessionController) handleFrameAck(p browserproto.FrameAckPayload) {
	next, _ := c.frameGate.Ack(p.TabID, p.Epoch, p.Seq)
	c.sendFrame(next)
}

func (c *sessionController) renewLeaseDefault() {
	c.renewLease(c.leaseTTL)
}
