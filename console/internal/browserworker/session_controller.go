package browserworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mooncell/console/internal/browserproto"
	"mooncell/console/internal/remotebrowser"
)

const (
	screencastMinInterval = 83 * time.Millisecond // dynamic ceiling: <= 12 fps (§7.2)
	maxScreencastWidth    = 1920
	maxScreencastHeight   = 1080
	printBindingName      = "__mooncellPrintUnsupported"
)

// printOverrideJS is a fixed, auditable script installed in every new document.
// It does not accept external input; it only converts window.print() into a local
// binding notification so the workspace can show the unsupported-printing hint (§7.1).
const printOverrideJS = `(function() {
  var notifyPrint = function() {
    if (window.__mooncellPrintUnsupported) {
      window.__mooncellPrintUnsupported("print");
    }
  };
  try {
    Object.defineProperty(window, "print", {
      value: notifyPrint,
      writable: false,
      configurable: false
    });
  } catch (_) {
    window.print = notifyPrint;
  }
})()`

// SessionEventSink is implemented by the owning IPC connection. Implementations
// must queue asynchronously and must never block the CDP event loop.
type SessionEventSink interface {
	SendSessionEvent(workerSessionID string, ev browserproto.ServerEvent)
	SendSessionFrame(workerSessionID string, frame []byte)
	SessionEnded(workerSessionID, reason string)
}

type sessionTab struct {
	id                string
	targetID          string
	cdpSessionID      string
	openerID          string
	mainFrameID       string
	childFrames       map[string]struct{}
	title             string
	displayURL        string
	plainHTTP         bool
	canBack           bool
	canForward        bool
	loading           bool
	documentEpoch     uint64
	dialog            *browserproto.DialogInfo
	resumeAfterDialog bool
}

type pendingScreencastFrame struct {
	tabID   string
	epoch   uint64
	codec   browserproto.ImageCodec
	width   int
	height  int
	payload []byte
}

type sessionController struct {
	id        string
	traceID   string
	site      *remotebrowser.CompiledSite
	browser   *ChromiumInstance
	egress    *egressProxy
	cdp       *PipeCDPClient
	sink      SessionEventSink
	events    chan CDPEvent
	controls  chan func()
	closeCh   chan struct{}
	frameGate *FrameGate

	maxTabs          int
	viewport         browserproto.Viewport
	browserContextID string

	mu                 sync.Mutex
	closing            bool
	intentionalClose   bool
	closeReason        string
	tabs               map[string]*sessionTab
	byTargetID         map[string]*sessionTab
	byCDPSession       map[string]*sessionTab
	activeTabID        string
	zoom               float64
	nextTabSeq         int
	nextDialogSeq      int
	streamPaused       bool
	activationMu       sync.Mutex
	screencastMu       sync.Mutex
	lastFrameEnqueue   time.Time
	pendingFrame       *pendingScreencastFrame
	frameTimer         *time.Timer
	lastAuthNotice     map[string]time.Time
	lastPrintNotice    time.Time
	denyNoticeTokens   int
	denyNoticeRefillAt time.Time
	leaseTTL           time.Duration
	leaseExpiresAt     time.Time
	closeOnce          sync.Once
	closeErr           error

	uploadDir        string
	downloadDir      string
	transferMu       sync.Mutex
	pendingChooser   *pendingFileChooser
	activeTransferID string
	transfers        map[string]*workerTransfer
	downloadsByGUID  map[string]*workerTransfer
	transferHistory  []browserproto.TransferInfo
}

// newSessionController launches one isolated Chromium process tree, attaches its
// initial page under Target.setAutoAttach(waitForDebuggerOnStart=true, flatten=true),
// installs the Fetch origin guard, opens HomeURL, and starts active-tab screencast.
func newSessionController(ctx context.Context, loaded *LoadedConfig, req browserproto.OpenSessionPayload, sink SessionEventSink) (*sessionController, browserproto.OpenSessionResultPayload, error) {
	if loaded == nil || loaded.Site == nil {
		return nil, browserproto.OpenSessionResultPayload{}, errors.New("nil worker config")
	}
	if strings.TrimSpace(req.WorkerSessionID) == "" {
		return nil, browserproto.OpenSessionResultPayload{}, errors.New("缺少 workerSessionId")
	}
	if err := req.Viewport.Validate(); err != nil {
		return nil, browserproto.OpenSessionResultPayload{}, err
	}
	if req.MaxTabs < 1 || req.MaxTabs > 16 {
		return nil, browserproto.OpenSessionResultPayload{}, errors.New("maxTabs 越界")
	}
	events := make(chan CDPEvent, 512)
	egress, err := startEgressProxy(loaded.Site)
	if err != nil {
		return nil, browserproto.OpenSessionResultPayload{}, err
	}
	var instPtr atomic.Pointer[ChromiumInstance]
	var closeTransportOnce sync.Once
	closeTransport := func() {
		inst := instPtr.Load()
		if inst == nil || inst.CDP() == nil {
			return
		}
		closeTransportOnce.Do(func() {
			// Once the instance exists, closing the transport on queue overflow is a
			// deliberate fail-closed runtime failure: dropping Fetch or screencast events
			// could either pause navigation forever or break frame progress.
			_ = inst.CDP().Close()
		})
	}
	inst, err := LaunchChromiumWithProxy(ctx, loaded.Worker.BrowserBin, loaded.Worker.WorkDir, req.WorkerSessionID, req.Viewport, egress.addr(), func(ev CDPEvent) {
		select {
		case events <- ev:
		default:
			log.Printf("[mooncell-browser] CDP event queue full for worker session %s; closing session transport", req.WorkerSessionID)
			closeTransport()
		}
	})
	if err != nil {
		egress.close()
		return nil, browserproto.OpenSessionResultPayload{}, err
	}
	instPtr.Store(inst)

	leaseTTL := time.Duration(req.LeaseTTLSeconds) * time.Second
	if leaseTTL <= 0 {
		leaseTTL = 15 * time.Minute
	}
	c := &sessionController{
		id:             req.WorkerSessionID,
		traceID:        req.TraceID,
		site:           loaded.Site,
		browser:        inst,
		egress:         egress,
		cdp:            inst.CDP(),
		sink:           sink,
		events:         events,
		closeCh:        make(chan struct{}),
		frameGate:      NewFrameGate(),
		maxTabs:        req.MaxTabs,
		viewport:       req.Viewport,
		zoom:           1,
		tabs:           make(map[string]*sessionTab),
		byTargetID:     make(map[string]*sessionTab),
		byCDPSession:   make(map[string]*sessionTab),
		lastAuthNotice: make(map[string]time.Time),
		leaseTTL:       leaseTTL,
		leaseExpiresAt: time.Now().Add(leaseTTL + 10*time.Second),
	}

	cleanup := func(err error) (*sessionController, browserproto.OpenSessionResultPayload, error) {
		if closeErr := c.Close("会话启动失败"); closeErr != nil {
			return nil, browserproto.OpenSessionResultPayload{}, &pendingLaunchCleanup{errors.Join(err, closeErr), inst.verifyCleanup}
		}
		return nil, browserproto.OpenSessionResultPayload{}, err
	}

	if err := c.initTransferDirs(); err != nil {
		return cleanup(err)
	}

	if _, err := c.cdp.Call(ctx, "", "Target.setDiscoverTargets", map[string]any{"discover": true}); err != nil {
		return cleanup(fmt.Errorf("Target.setDiscoverTargets 失败: %w", err))
	}

	// Auto-attach is intentionally unfiltered for compatibility with maintained older
	// Chromium builds; non-page targets are detached immediately in the event loop.
	autoAttachParams := map[string]any{
		"autoAttach":             true,
		"waitForDebuggerOnStart": true,
		"flatten":                true,
	}
	if _, err := c.cdp.Call(ctx, "", "Target.setAutoAttach", autoAttachParams); err != nil {
		return cleanup(fmt.Errorf("Target.setAutoAttach 失败: %w", err))
	}

	bcRes, err := c.cdp.Call(ctx, "", "Target.createBrowserContext", map[string]any{"disposeOnDetach": true})
	if err != nil {
		return cleanup(fmt.Errorf("Target.createBrowserContext 失败: %w", err))
	}
	var browserContext struct {
		BrowserContextID string `json:"browserContextId"`
	}
	if err := decodeCDPResult(bcRes, &browserContext); err != nil || browserContext.BrowserContextID == "" {
		return cleanup(fmt.Errorf("Target.createBrowserContext 响应非法: %w", err))
	}
	c.browserContextID = browserContext.BrowserContextID
	if c.site.Capabilities.AllowDownload {
		if _, err := c.cdp.Call(ctx, "", "Browser.setDownloadBehavior", map[string]any{
			"behavior":         "allowAndName",
			"downloadPath":     c.downloadDir,
			"eventsEnabled":    true,
			"browserContextId": browserContext.BrowserContextID,
		}); err != nil {
			return cleanup(fmt.Errorf("配置受控下载目录失败: %w", err))
		}
	} else {
		if _, err := c.cdp.Call(ctx, "", "Browser.setDownloadBehavior", map[string]any{
			"behavior":         "deny",
			"browserContextId": browserContext.BrowserContextID,
		}); err != nil {
			return cleanup(fmt.Errorf("禁用未受控下载失败: %w", err))
		}
	}
	ctRes, err := c.cdp.Call(ctx, "", "Target.createTarget", map[string]any{
		"url":              "about:blank",
		"browserContextId": browserContext.BrowserContextID,
	})
	if err != nil {
		return cleanup(fmt.Errorf("Target.createTarget 失败: %w", err))
	}
	var createdInitial struct {
		TargetID string `json:"targetId"`
	}
	if err := decodeCDPResult(ctRes, &createdInitial); err != nil || createdInitial.TargetID == "" {
		return cleanup(fmt.Errorf("Target.createTarget 响应非法: %w", err))
	}
	targetID := createdInitial.TargetID
	if err := closeUncontrolledStartupPages(ctx, c.cdp, targetID); err != nil {
		return cleanup(err)
	}
	attached, err := c.waitForAttachedPage(ctx, targetID, 4*time.Second)
	if err != nil {
		return cleanup(err)
	}
	tab := c.newTabLocked(attached.TargetInfo.TargetID, attached.SessionID, attached.TargetInfo.OpenerID)
	tab.title = attached.TargetInfo.Title
	c.setDisplayURL(tab, attached.TargetInfo.URL)
	c.activeTabID = tab.id

	if err := c.configurePageSession(ctx, tab, attached.WaitingForDebugger); err != nil {
		return cleanup(err)
	}
	// Enable browser-wide Fetch only after waitForAttachedPage finishes so startup cannot
	// drop Fetch.requestPaused events, and before Page.navigate so every business request
	// is intercepted from the very first navigation.
	if _, err := c.cdp.Call(ctx, "", "Fetch.enable", map[string]any{
		// Redirect responses are not re-emitted as ordinary request-stage pauses on all
		// supported Chromium builds. Intercept response stages as well so a redirect target
		// is validated before Chromium is allowed to follow it.
		"patterns": []any{
			map[string]any{"urlPattern": "*", "requestStage": "Request"},
			map[string]any{"urlPattern": "*", "requestStage": "Response"},
		},
		"handleAuthRequests": true,
	}); err != nil {
		return cleanup(fmt.Errorf("Fetch.enable 失败: %w", err))
	}
	if err := c.startScreencast(tab); err != nil {
		return cleanup(err)
	}
	// Fetch pauses the initial navigation until handleFetchRequestPaused continues it.
	// Therefore the event loop must already be running before Page.navigate is invoked,
	// otherwise the navigation response can never arrive (a startup deadlock).
	c.controls = make(chan func(), 16)
	go func() {
		for {
			select {
			case <-c.closeCh:
				return
			case fn := <-c.controls:
				if c.isClosing() {
					return
				}
				fn()
			}
		}
	}()
	go c.eventLoop()
	go c.watchBrowserExit()
	if _, err := c.cdp.Call(ctx, tab.cdpSessionID, "Page.navigate", map[string]any{"url": c.site.HomeURL.String()}); err != nil {
		return cleanup(fmt.Errorf("打开站点首页失败: %w", err))
	}
	c.renewLease(leaseTTL)

	result := c.syncResult()
	result.BrowserVersion = inst.Version
	return c, result, nil
}

// closeUncontrolledStartupPages closes any pre-existing page targets outside the
// session-created target. Headless builds differ in whether the initial about:blank
// argument materializes a tab; leaving such a target open would violate the one
// isolated browser-context session model and interfere with last-tab lifecycle.
func closeUncontrolledStartupPages(ctx context.Context, cdp *PipeCDPClient, controlledTargetID string) error {
	res, err := cdp.Call(ctx, "", "Target.getTargets", nil)
	if err != nil {
		return fmt.Errorf("检查初始页面目标失败: %w", err)
	}
	var targets struct {
		TargetInfos []cdpTargetInfo `json:"targetInfos"`
	}
	if err := decodeCDPResult(res, &targets); err != nil {
		return fmt.Errorf("初始页面目标响应非法: %w", err)
	}
	for _, target := range targets.TargetInfos {
		if target.Type != "page" || target.TargetID == "" || target.TargetID == controlledTargetID {
			continue
		}
		closeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, err := cdp.Call(closeCtx, "", "Target.closeTarget", map[string]any{"targetId": target.TargetID})
		cancel()
		if err != nil {
			return fmt.Errorf("关闭未受控初始页面失败: %w", err)
		}
	}
	return nil
}

type attachedPageInfo struct {
	SessionID          string `json:"sessionId"`
	WaitingForDebugger bool   `json:"waitingForDebugger"`
	TargetInfo         struct {
		TargetID string `json:"targetId"`
		Type     string `json:"type"`
		Title    string `json:"title"`
		URL      string `json:"url"`
		OpenerID string `json:"openerId"`
	} `json:"targetInfo"`
}

func (c *sessionController) waitForAttachedPage(ctx context.Context, targetID string, timeout time.Duration) (attachedPageInfo, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return attachedPageInfo{}, ctx.Err()
		case <-timer.C:
			return attachedPageInfo{}, errors.New("等待初始页面自动附加超时")
		case ev := <-c.events:
			if ev.Method != "Target.attachedToTarget" {
				continue
			}
			var info attachedPageInfo
			if err := json.Unmarshal(ev.Params, &info); err != nil {
				continue
			}
			if info.TargetInfo.TargetID == targetID && info.TargetInfo.Type == "page" && info.SessionID != "" {
				return info, nil
			}
		}
	}
}

func (c *sessionController) newTabLocked(targetID, cdpSessionID, openerID string) *sessionTab {
	c.nextTabSeq++
	tab := &sessionTab{
		id:           fmt.Sprintf("t%d", c.nextTabSeq),
		targetID:     targetID,
		cdpSessionID: cdpSessionID,
		openerID:     openerID,
		childFrames:  make(map[string]struct{}),
		title:        "加载中…",
		displayURL:   "about:blank",
	}
	c.tabs[tab.id] = tab
	c.byTargetID[targetID] = tab
	c.byCDPSession[cdpSessionID] = tab
	return tab
}

type cdpFrameTreeNode struct {
	Frame struct {
		ID       string `json:"id"`
		ParentID string `json:"parentId"`
	} `json:"frame"`
	ChildFrames []cdpFrameTreeNode `json:"childFrames"`
}

func (c *sessionController) recordFrameTree(tab *sessionTab, raw json.RawMessage) {
	var res struct {
		FrameTree cdpFrameTreeNode `json:"frameTree"`
	}
	if err := decodeCDPResult(raw, &res); err != nil || res.FrameTree.Frame.ID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tabs[tab.id] != tab {
		return
	}
	tab.mainFrameID = res.FrameTree.Frame.ID
	if tab.childFrames == nil {
		tab.childFrames = make(map[string]struct{})
	}
	var walk func(nodes []cdpFrameTreeNode)
	walk = func(nodes []cdpFrameTreeNode) {
		for _, n := range nodes {
			if n.Frame.ID != "" && n.Frame.ID != tab.mainFrameID {
				tab.childFrames[n.Frame.ID] = struct{}{}
			}
			walk(n.ChildFrames)
		}
	}
	walk(res.FrameTree.ChildFrames)
}

func (c *sessionController) configurePageSession(ctx context.Context, tab *sessionTab, resumeAfterSetup bool) error {
	c.mu.Lock()
	vp := c.viewport
	c.mu.Unlock()
	dsf := vp.DeviceScaleFactor
	if dsf == 0 {
		dsf = 1
	}
	winCtx, winCancel := context.WithTimeout(ctx, 2*time.Second)
	windowRes, err := c.cdp.Call(winCtx, tab.cdpSessionID, "Browser.getWindowForTarget", nil)
	winCancel()
	if err != nil {
		return fmt.Errorf("获取页面窗口失败: %w", err)
	}
	var windowInfo struct {
		WindowID int `json:"windowId"`
	}
	if err := decodeCDPResult(windowRes, &windowInfo); err == nil && windowInfo.WindowID != 0 {
		boundsCtx, boundsCancel := context.WithTimeout(ctx, 2*time.Second)
		_, _ = c.cdp.Call(boundsCtx, tab.cdpSessionID, "Browser.setWindowBounds", map[string]any{
			"windowId": windowInfo.WindowID,
			"bounds":   map[string]any{"width": vp.Width, "height": vp.Height},
		})
		boundsCancel()
	}

	// Note: Network.enable is intentionally omitted because Fetch handles all request/response
	// inspection and unused Network.* events can flood the bounded CDP event queue.
	// Browser-level Target.setAutoAttach already covers popup/new targets without duplicate attaches.
	commands := []CDPCommand{
		{Method: "Page.enable"},
		{Method: "Page.getFrameTree"},
		{Method: "Page.setInterceptFileChooserDialog", Params: map[string]any{"enabled": true}},
		{Method: "Runtime.enable"},
		{Method: "Runtime.addBinding", Params: map[string]any{"name": printBindingName}},
		{Method: "Page.addScriptToEvaluateOnNewDocument", Params: map[string]any{"source": printOverrideJS}},
		{Method: "Emulation.setFocusEmulationEnabled", Params: map[string]any{"enabled": true}},
		{Method: "Emulation.setDeviceMetricsOverride", Params: map[string]any{
			"width": vp.Width, "height": vp.Height,
			"screenWidth": vp.Width, "screenHeight": vp.Height,
			"deviceScaleFactor": dsf, "mobile": false,
			"screenOrientation": map[string]any{"angle": 0, "type": "landscapePrimary"},
		}},
	}
	if resumeAfterSetup {
		commands = append(commands, CDPCommand{Method: "Runtime.runIfWaitingForDebugger"})
	}
	results, err := c.cdp.CallBatch(ctx, tab.cdpSessionID, commands)
	if err != nil {
		return fmt.Errorf("配置页面会话失败: %w", err)
	}
	if len(results) > 1 {
		c.recordFrameTree(tab, results[1])
	}
	return nil
}

func (c *sessionController) eventLoop() {
	for {
		select {
		case ev := <-c.events:
			if c.isClosing() {
				return
			}
			c.handleCDPEvent(ev)
		case <-c.closeCh:
			return
		}
	}
}

func (c *sessionController) watchBrowserExit() {
	select {
	case <-c.browser.Done():
	case <-c.cdp.Done():
		if c.isIntentionalClose() {
			return
		}
		c.emitClosed("浏览器控制通道已关闭")
		if c.sink != nil {
			c.sink.SessionEnded(c.id, "浏览器控制通道已关闭")
		}
		return
	}
	if c.egress != nil {
		c.egress.close()
	}
	err := c.browser.WaitError()
	if c.isIntentionalClose() {
		return
	}
	reason := "远端浏览器进程异常退出"
	if err != nil {
		reason = "远端浏览器进程异常退出（非零状态）"
	}
	c.emitClosed(reason)
	if c.sink != nil {
		c.sink.SessionEnded(c.id, reason)
	}
}

func (c *sessionController) isClosing() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closing
}

func (c *sessionController) isIntentionalClose() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.intentionalClose
}

// Close terminates the browser process tree exactly once and removes its isolated directory.
func (c *sessionController) Close(reason string) error {
	c.closeOnce.Do(func() {
		close(c.closeCh)
		c.mu.Lock()
		c.closing = true
		c.intentionalClose = true
		c.closeReason = reason
		if c.frameTimer != nil {
			c.frameTimer.Stop()
			c.frameTimer = nil
		}
		c.mu.Unlock()
		c.closeAllTransfers()
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		c.closeErr = c.browser.Close(ctx)
		cancel()
		if c.egress != nil {
			c.egress.close()
		}
	})
	return c.closeErr
}

func (c *sessionController) renewLease(ttl time.Duration) {
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	c.mu.Lock()
	c.leaseExpiresAt = time.Now().Add(ttl + 10*time.Second)
	c.mu.Unlock()
}

func (c *sessionController) leaseExpired(now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return now.After(c.leaseExpiresAt)
}

func (c *sessionController) syncResult() browserproto.OpenSessionResultPayload {
	transfers := c.transferSnapshot()
	c.mu.Lock()
	defer c.mu.Unlock()
	var dialogs []browserproto.DialogInfo
	tabs := c.tabsLocked()
	for _, t := range tabs {
		if d := c.tabs[t.TabID].dialog; d != nil {
			dialogs = append(dialogs, *d)
		}
	}
	return browserproto.OpenSessionResultPayload{
		Dialogs:        dialogs,
		Transfers:      transfers,
		Epoch:          c.frameGate.Epoch(),
		ActiveTabID:    c.activeTabID,
		Tabs:           tabs,
		Zoom:           c.zoom,
		BrowserVersion: c.browser.Version,
	}
}

func (c *sessionController) tabsLocked() []browserproto.TabState {
	out := make([]browserproto.TabState, 0, len(c.tabs))
	for i := 1; i <= c.nextTabSeq; i++ {
		id := fmt.Sprintf("t%d", i)
		if tab, ok := c.tabs[id]; ok {
			out = append(out, browserproto.TabState{
				TabID:       tab.id,
				Title:       tab.title,
				DisplayURL:  tab.displayURL,
				IsPlainHTTP: tab.plainHTTP,
				CanBack:     tab.canBack,
				CanForward:  tab.canForward,
				Loading:     tab.loading,
				Active:      tab.id == c.activeTabID,
			})
		}
	}
	return out
}

func (c *sessionController) emitTabs() {
	c.mu.Lock()
	// Detach selects its replacement asynchronously. Wait for that activation.
	if len(c.tabs) > 0 && c.tabs[c.activeTabID] == nil {
		c.mu.Unlock()
		return
	}
	vp := c.viewport
	ev := browserproto.ServerEvent{
		Viewport: &vp, Zoom: c.zoom,
		Type:        browserproto.EvtTabs,
		Epoch:       c.frameGate.Epoch(),
		ActiveTabID: c.activeTabID,
		Tabs:        c.tabsLocked(),
	}
	c.mu.Unlock()
	c.emitEvent(ev)
}

func (c *sessionController) emitEvent(ev browserproto.ServerEvent) {
	if c.sink != nil {
		c.sink.SendSessionEvent(c.id, ev)
	}
}

func (c *sessionController) emitNotice(text string) {
	c.emitEvent(browserproto.ServerEvent{Type: browserproto.EvtNotice, Text: text})
}

func (c *sessionController) emitError(code, msg string) {
	c.emitEvent(browserproto.ServerEvent{Type: browserproto.EvtError, Error: &browserproto.ErrorPayload{Code: code, Message: msg, Retryable: false}})
}

func (c *sessionController) emitClosed(reason string) {
	c.emitEvent(browserproto.ServerEvent{Type: browserproto.EvtClosed, Reason: reason})
}

// activateTab makes one existing page target the sole screencast source, advances
// the frame epoch, and emits updated tab state. CDP calls happen outside c.mu.
func (c *sessionController) activateTab(tab *sessionTab, captureStatic bool) error {
	c.activationMu.Lock()
	defer c.activationMu.Unlock()
	if tab == nil {
		return errors.New("目标标签不存在")
	}
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return errors.New("远程浏览器会话正在关闭")
	}
	previous := c.tabs[c.activeTabID]
	already := c.activeTabID == tab.id
	if c.tabs[tab.id] != tab {
		c.mu.Unlock()
		return errors.New("目标标签不存在")
	}
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_, err := c.cdp.Call(ctx, "", "Target.activateTarget", map[string]any{"targetId": tab.targetID})
	cancel()
	if err != nil {
		return err
	}
	c.mu.Lock()
	viewport := c.viewport
	zoom := c.zoom
	c.mu.Unlock()
	if !already {
		applyCtx, applyCancel := context.WithTimeout(context.Background(), 3*time.Second)
		err = c.applyViewportAndZoom(applyCtx, tab, viewport, zoom)
		applyCancel()
		if err != nil {
			return err
		}
	}
	// Pause/resume sets streamPaused before taking screencastMu. Re-check only after
	// winning the same mutex; that makes the activation-versus-pause ordering deterministic.
	c.screencastMu.Lock()
	c.mu.Lock()
	if c.closing || c.tabs[tab.id] != tab {
		c.mu.Unlock()
		c.screencastMu.Unlock()
		return errors.New("目标标签不存在")
	}
	c.activeTabID = tab.id
	c.advanceEpochLocked()
	paused := c.streamPaused
	c.mu.Unlock()
	if !already && previous != nil && previous != tab {
		c.stopScreencastLocked(previous)
	}
	if !paused {
		if captureStatic {
			// A pre-existing static background tab may produce no damage when screencast
			// restarts. Newly attached tabs deliberately skip this capture: their first
			// navigation may still be resuming, and captureScreenshot can wait for a
			// compositor state that does not exist yet.
			if err := c.captureStaticKeyframe(tab); err != nil {
				c.emitError(browserproto.CodeRuntimeUnavailable, "切换静态首帧捕获失败")
			}
		}
		if err := c.startScreencastLocked(tab); err != nil {
			c.screencastMu.Unlock()
			return err
		}
	}
	c.screencastMu.Unlock()
	c.emitTabs()
	return nil
}

func (c *sessionController) setDisplayURL(tab *sessionTab, raw string) {
	if tab == nil {
		return
	}
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "about:blank" {
		tab.displayURL = "about:blank"
		tab.plainHTTP = false
		return
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		tab.displayURL = ""
		tab.plainHTTP = false
		return
	}
	tab.displayURL = remotebrowser.SanitizeDisplayURL(u)
	tab.plainHTTP = u.Scheme == "http"
}
