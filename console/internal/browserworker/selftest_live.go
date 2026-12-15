package browserworker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"mooncell/console/internal/browserproto"
)

const selfTestApprovalText = "审批金额 ¥1,234.50"

const selfTestPageHTML = `<!doctype html><html><head><meta charset="utf-8"><title>Mooncell Browser Check</title></head>
<body style="margin:0;background:#fff;color:#111;font-family:sans-serif;">
<div style="position:absolute;left:24px;top:24px;font-size:28px;font-weight:700;">审批金额 ¥1,234.50</div>
<input id="approval" autocomplete="off" style="position:absolute;left:24px;top:92px;width:640px;height:44px;font-size:24px;padding:4px 8px;" value="">
<div style="position:absolute;left:24px;top:158px;font-size:16px;">Mooncell remote browser non-sensitive font/input probe</div>
</body></html>`

type liveProbeResult struct {
	BrowserVersion string
	ArtifactPath   string
	NoTCPListener  bool
	NormalCleanup  string
	ForcedCleanup  string
	InputVerified  bool
	TabVerified    bool
	ResizeVerified bool
	FrameBytes     int
}

type cdpTargetInfo struct {
	TargetID string `json:"targetId"`
	Type     string `json:"type"`
	URL      string `json:"url"`
}

func decodeCDPResult(raw json.RawMessage, dst any) error {
	if len(raw) == 0 {
		return errors.New("empty CDP result")
	}
	return json.Unmarshal(raw, dst)
}

func attachToInitialPage(ctx context.Context, cdp *PipeCDPClient) (targetID, sessionID string, err error) {
	res, err := cdp.Call(ctx, "", "Target.getTargets", nil)
	if err != nil {
		return "", "", err
	}
	var targets struct {
		TargetInfos []cdpTargetInfo `json:"targetInfos"`
	}
	if err := decodeCDPResult(res, &targets); err != nil {
		return "", "", err
	}
	for _, t := range targets.TargetInfos {
		if t.Type == "page" && t.TargetID != "" {
			targetID = t.TargetID
			break
		}
	}
	if targetID == "" {
		res, err = cdp.Call(ctx, "", "Target.createTarget", map[string]any{"url": "about:blank"})
		if err != nil {
			return "", "", err
		}
		var created struct {
			TargetID string `json:"targetId"`
		}
		if err := decodeCDPResult(res, &created); err != nil {
			return "", "", err
		}
		targetID = created.TargetID
	}
	res, err = cdp.Call(ctx, "", "Target.attachToTarget", map[string]any{
		"targetId": targetID,
		"flatten":  true,
	})
	if err != nil {
		return "", "", err
	}
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := decodeCDPResult(res, &attached); err != nil {
		return "", "", err
	}
	if attached.SessionID == "" {
		return "", "", errors.New("Target.attachToTarget 未返回 sessionId")
	}
	return targetID, attached.SessionID, nil
}

func runLiveChromiumProbe(ctx context.Context, loaded *LoadedConfig) (*liveProbeResult, error) {
	vp := browserproto.Viewport{Width: 960, Height: 540}
	events := make(chan CDPEvent, 256)
	handler := func(ev CDPEvent) {
		select {
		case events <- ev:
		default:
		}
	}

	probeID := "check-probe-" + time.Now().UTC().Format("20060102T150405.000000000")
	probeID = strings.ReplaceAll(strings.ReplaceAll(probeID, ".", "-"), ":", "")
	inst, err := LaunchChromium(ctx, loaded.Worker.BrowserBin, loaded.Worker.WorkDir, probeID, vp, handler)
	if err != nil {
		return nil, err
	}
	out := &liveProbeResult{BrowserVersion: inst.Version}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		_ = inst.Close(closeCtx)
		cancel()
	}()

	targetID, pageSession, err := attachToInitialPage(ctx, inst.CDP())
	if err != nil {
		return out, fmt.Errorf("附加初始页面失败: %w", err)
	}
	if targetID == "" {
		return out, errors.New("未找到初始页面目标")
	}
	for _, step := range []struct {
		method string
		params any
	}{
		{"Page.enable", nil},
		{"Runtime.enable", nil},
		{"Emulation.setDeviceMetricsOverride", map[string]any{"width": vp.Width, "height": vp.Height, "deviceScaleFactor": 0, "mobile": false}},
		{"Page.startScreencast", map[string]any{"format": "jpeg", "quality": 80, "maxWidth": vp.Width, "maxHeight": vp.Height, "everyNthFrame": 1}},
	} {
		if _, err := inst.CDP().Call(ctx, pageSession, step.method, step.params); err != nil {
			return out, fmt.Errorf("%s 失败: %w", step.method, err)
		}
	}

	dataURL := "data:text/html;base64," + base64.StdEncoding.EncodeToString([]byte(selfTestPageHTML))
	if _, err := inst.CDP().Call(ctx, pageSession, "Page.navigate", map[string]any{"url": dataURL}); err != nil {
		return out, fmt.Errorf("打开内置中文检查页失败: %w", err)
	}

	frame, frameMeta, err := collectSelfTestFrames(ctx, inst.CDP(), events, pageSession, 10*time.Second)
	if err != nil {
		return out, err
	}
	out.FrameBytes = len(frame)
	artifactDir := filepath.Join(loaded.Worker.WorkDir, "check-artifacts")
	if err := os.MkdirAll(artifactDir, 0o700); err != nil {
		return out, fmt.Errorf("创建自检图像目录失败: %w", err)
	}
	artifactPath := filepath.Join(artifactDir, "font-input-check-"+time.Now().UTC().Format("20060102T150405")+".jpg")
	if err := os.WriteFile(artifactPath, frame, 0o600); err != nil {
		return out, fmt.Errorf("保存中文渲染检查图失败: %w", err)
	}
	out.ArtifactPath = artifactPath
	_ = frameMeta

	// Input capability: click into the fixed input and insert mixed Chinese/ASCII text once.
	for _, ev := range []map[string]any{
		{"type": "mouseMoved", "x": 96, "y": 116, "button": "none"},
		{"type": "mousePressed", "x": 96, "y": 116, "button": "left", "buttons": 1, "clickCount": 1},
		{"type": "mouseReleased", "x": 96, "y": 116, "button": "left", "buttons": 0, "clickCount": 1},
	} {
		if _, err := inst.CDP().Call(ctx, pageSession, "Input.dispatchMouseEvent", ev); err != nil {
			return out, fmt.Errorf("Input.dispatchMouseEvent 失败: %w", err)
		}
	}
	if _, err := inst.CDP().Call(ctx, pageSession, "Input.insertText", map[string]any{"text": selfTestApprovalText}); err != nil {
		return out, fmt.Errorf("Input.insertText 失败: %w", err)
	}
	res, err := inst.CDP().Call(ctx, pageSession, "Runtime.evaluate", map[string]any{
		"expression":    "document.getElementById('approval').value",
		"returnByValue": true,
	})
	if err != nil {
		return out, fmt.Errorf("验证输入文本失败: %w", err)
	}
	var evalRes struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if err := decodeCDPResult(res, &evalRes); err != nil {
		return out, err
	}
	out.InputVerified = evalRes.Result.Value == selfTestApprovalText
	if !out.InputVerified {
		return out, errors.New("Input.insertText 内容与预期不一致")
	}

	// Resize and multi-tab protocol capability checks.
	if _, err := inst.CDP().Call(ctx, pageSession, "Emulation.setDeviceMetricsOverride", map[string]any{"width": 800, "height": 500, "deviceScaleFactor": 0, "mobile": false}); err != nil {
		return out, fmt.Errorf("调整视口失败: %w", err)
	}
	out.ResizeVerified = true
	res, err = inst.CDP().Call(ctx, "", "Target.createTarget", map[string]any{"url": "about:blank"})
	if err != nil {
		return out, fmt.Errorf("创建第二标签失败: %w", err)
	}
	var created struct {
		TargetID string `json:"targetId"`
	}
	if err := decodeCDPResult(res, &created); err != nil {
		return out, err
	}
	if _, err := inst.CDP().Call(ctx, "", "Target.activateTarget", map[string]any{"targetId": created.TargetID}); err != nil {
		return out, fmt.Errorf("切换第二标签失败: %w", err)
	}
	if _, err := inst.CDP().Call(ctx, "", "Target.closeTarget", map[string]any{"targetId": created.TargetID}); err != nil {
		return out, fmt.Errorf("关闭第二标签失败: %w", err)
	}
	out.TabVerified = true

	if runtime.GOOS == "linux" {
		if err := VerifyNoExternalDebugListener(inst.PID); err != nil {
			return out, err
		}
		out.NoTCPListener = true
	}

	// Graceful lifecycle cleanup.
	closeStart := time.Now()
	closeCtx1, cancelClose1 := context.WithTimeout(context.Background(), 8*time.Second)
	err = inst.Close(closeCtx1)
	cancelClose1()
	if err != nil {
		return out, fmt.Errorf("正常关闭回收失败: %w", err)
	}
	out.NormalCleanup = time.Since(closeStart).String()
	if ProcessGroupAlive(inst.PID) {
		return out, errors.New("正常关闭后仍存在浏览器进程组")
	}
	if _, err := os.Lstat(inst.UserDataDir); !os.IsNotExist(err) {
		return out, errors.New("正常关闭后会话用户目录仍存在")
	}

	// Crash/forced-exit lifecycle cleanup. This intentionally sends SIGKILL only to
	// the probe process group, then exercises the same Wait + descendants + directory checks.
	events2 := make(chan CDPEvent, 16)
	probe2ID := probeID + "-kill"
	inst2, err := LaunchChromium(ctx, loaded.Worker.BrowserBin, loaded.Worker.WorkDir, probe2ID, vp, func(ev CDPEvent) {
		select {
		case events2 <- ev:
		default:
		}
	})
	if err != nil {
		return out, fmt.Errorf("异常回收探针启动失败: %w", err)
	}
	inst2.ForceKill()
	forcedStart := time.Now()
	closeCtx2, cancelClose2 := context.WithTimeout(context.Background(), 8*time.Second)
	err = inst2.Close(closeCtx2)
	cancelClose2()
	if err != nil {
		return out, fmt.Errorf("异常退出回收失败: %w", err)
	}
	out.ForcedCleanup = time.Since(forcedStart).String()
	if ProcessGroupAlive(inst2.PID) {
		return out, errors.New("异常关闭后仍存在浏览器进程组")
	}
	if _, err := os.Lstat(inst2.UserDataDir); !os.IsNotExist(err) {
		return out, errors.New("异常关闭后会话用户目录仍存在")
	}
	residual, err := ResidualSessionDirs(loaded.Worker.WorkDir)
	if err != nil {
		return out, fmt.Errorf("扫描残留会话目录失败: %w", err)
	}
	if len(residual) > 0 {
		return out, fmt.Errorf("发现 %d 个残留会话目录", len(residual))
	}
	return out, nil
}

type selfTestFrameMeta struct {
	Width  int
	Height int
}

func collectSelfTestFrames(ctx context.Context, cdp *PipeCDPClient, events <-chan CDPEvent, pageSession string, maxWait time.Duration) ([]byte, selfTestFrameMeta, error) {
	deadline := time.NewTimer(maxWait)
	defer deadline.Stop()
	loadSeen := false
	var loadTimer *time.Timer
	defer func() {
		if loadTimer != nil {
			loadTimer.Stop()
		}
	}()
	var loadC <-chan time.Time
	var latest []byte
	var meta selfTestFrameMeta

	for {
		select {
		case <-ctx.Done():
			return nil, meta, ctx.Err()
		case <-deadline.C:
			return nil, meta, errors.New("等待检查页加载或 screencast 帧超时")
		case <-loadC:
			if len(latest) == 0 {
				return nil, meta, errors.New("已加载但未收到有效 screencast 帧")
			}
			return latest, meta, nil
		case ev := <-events:
			switch ev.Method {
			case "Page.loadEventFired":
				if ev.SessionID == pageSession && !loadSeen {
					loadSeen = true
					loadTimer = time.NewTimer(900 * time.Millisecond)
					loadC = loadTimer.C
				}
			case "Page.screencastFrame":
				if ev.SessionID != pageSession {
					continue
				}
				var params struct {
					Data      string `json:"data"`
					SessionID int    `json:"sessionId"`
					Metadata  struct {
						DeviceWidth  int `json:"deviceWidth"`
						DeviceHeight int `json:"deviceHeight"`
					} `json:"metadata"`
				}
				if err := json.Unmarshal(ev.Params, &params); err != nil {
					continue
				}
				// ACK every frame promptly, including frames we choose not to retain (§7.2).
				ackCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_, _ = cdp.Call(ackCtx, pageSession, "Page.screencastFrameAck", map[string]any{"sessionId": params.SessionID})
				cancel()
				payload, err := base64.StdEncoding.DecodeString(params.Data)
				if err != nil || len(payload) == 0 || len(payload) > browserproto.MaxFramePayloadBytes {
					continue
				}
				latest = append([]byte(nil), payload...)
				meta.Width = params.Metadata.DeviceWidth
				meta.Height = params.Metadata.DeviceHeight
			}
		}
	}
}
