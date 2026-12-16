package browserworker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"mooncell/console/internal/browserproto"
	"mooncell/console/internal/remotebrowser"
)

func (c *sessionController) handleCDPEvent(ev CDPEvent) {
	switch ev.Method {
	case "Target.attachedToTarget":
		c.handleTargetAttached(ev)
	case "Target.detachedFromTarget":
		c.handleTargetDetached(ev)
	case "Target.targetInfoChanged":
		c.handleTargetInfoChanged(ev)
	case "Fetch.requestPaused":
		c.handleFetchRequestPaused(ev)
	case "Fetch.authRequired":
		c.handleFetchAuthRequired(ev)
	case "Page.frameNavigated":
		c.handleFrameNavigated(ev)
	case "Page.navigatedWithinDocument":
		c.handleNavigatedWithinDocument(ev)
	case "Page.frameAttached":
		c.handleFrameAttached(ev)
	case "Page.frameDetached":
		c.handleFrameDetached(ev)
	case "Page.frameStartedLoading", "Page.frameStoppedLoading":
		c.handleFrameLoading(ev)
	case "Page.loadEventFired":
		if tab := c.tabByCDPSessionID(ev.SessionID); tab != nil {
			go func(t *sessionTab) {
				c.refreshHistoryState(t)
				c.emitTabs()
			}(tab)
		}
	case "Page.javascriptDialogClosed":
		c.clearDialog(ev.SessionID, "")
	case "Page.javascriptDialogOpening":
		c.handleJavaScriptDialogOpening(ev)
	case "Page.fileChooserOpened":
		c.handleFileChooserOpened(ev)
	case "Browser.downloadWillBegin":
		c.handleDownloadWillBegin(ev)
	case "Browser.downloadProgress":
		c.handleDownloadProgress(ev)
	case "Runtime.bindingCalled":
		c.handleRuntimeBindingCalled(ev)
	case "Page.screencastFrame":
		c.handleScreencastFrame(ev)
	case "Inspector.targetCrashed":
		if tab := c.tabByCDPSessionID(ev.SessionID); tab != nil {
			c.emitNotice("远端页面渲染进程已崩溃，会话将关闭")
			c.emitClosed("远端页面渲染进程崩溃")
			if c.sink != nil {
				c.sink.SessionEnded(c.id, "渲染进程崩溃")
			}
		}
	}
}

func (c *sessionController) tabByCDPSessionID(sessionID string) *sessionTab {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.byCDPSession[sessionID]
}

func (c *sessionController) handleTargetAttached(ev CDPEvent) {
	var info attachedPageInfo
	if err := json.Unmarshal(ev.Params, &info); err != nil || info.SessionID == "" {
		return
	}
	// Older Chromium versions may not support the page-only auto-attach filter.
	// Never control or retain service workers/browser internals; detach them fail-closed.
	if info.TargetInfo.Type != "page" {
		sid := info.SessionID
		go func() {
			detachCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, _ = c.cdp.Call(detachCtx, "", "Target.detachFromTarget", map[string]any{"sessionId": sid})
			cancel()
		}()
		return
	}

	c.mu.Lock()
	if existing, exists := c.byTargetID[info.TargetInfo.TargetID]; exists {
		dupSID := ""
		if existing != nil && existing.cdpSessionID != info.SessionID {
			dupSID = info.SessionID
		}
		c.mu.Unlock()
		if dupSID != "" {
			go func() {
				detachCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_, _ = c.cdp.Call(detachCtx, "", "Target.detachFromTarget", map[string]any{"sessionId": dupSID})
				cancel()
			}()
		}
		return
	}
	if len(c.tabs) >= c.maxTabs {
		c.mu.Unlock()
		tid := info.TargetInfo.TargetID
		go func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, _ = c.cdp.Call(closeCtx, "", "Target.closeTarget", map[string]any{"targetId": tid})
			cancel()
		}()
		c.emitNotice(fmt.Sprintf("远程标签数量已达上限 %d，已阻止新窗口", c.maxTabs))
		return
	}
	tab := c.newTabLocked(info.TargetInfo.TargetID, info.SessionID, info.TargetInfo.OpenerID)
	tab.title = sanitizeTabTitleForURL(info.TargetInfo.Title, info.TargetInfo.URL)
	if tab.title == "" {
		tab.title = "加载中…"
	}
	c.setDisplayURL(tab, info.TargetInfo.URL)
	c.mu.Unlock()
	c.emitTabs()

	// A target created directly for a disallowed URL is closed before it is resumed.
	if raw := strings.TrimSpace(info.TargetInfo.URL); raw != "" && raw != "about:blank" {
		if _, err := validateWorkerFetchURL(c.site, raw, "Document", true); err != nil {
			c.mu.Lock()
			delete(c.tabs, tab.id)
			delete(c.byTargetID, tab.targetID)
			delete(c.byCDPSession, tab.cdpSessionID)
			c.mu.Unlock()
			tid := info.TargetInfo.TargetID
			go func() {
				closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_, _ = c.cdp.Call(closeCtx, "", "Target.closeTarget", map[string]any{"targetId": tid})
				cancel()
			}()
			c.emitNotice("已阻止站点范围外的新窗口或弹窗")
			c.emitTabs()
			return
		}
	}

	// Setup must never run synchronously in the event loop. Browser-wide Fetch pauses
	// popup navigation requests behind Target.attachedToTarget; those paused requests are
	// continued by later events in this same queue. A blocking wait here would therefore
	// deadlock the target before Runtime.runIfWaitingForDebugger could take effect.
	go c.configureAttachedPage(tab, info)
}

func (c *sessionController) configureAttachedPage(tab *sessionTab, info attachedPageInfo) {
	cfgCtx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	err := c.configurePageSession(cfgCtx, tab, info.WaitingForDebugger)
	cancel()
	if c.isClosing() || !c.tabExists(tab) {
		return
	}
	if err != nil {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _ = c.cdp.Call(closeCtx, "", "Target.closeTarget", map[string]any{"targetId": info.TargetInfo.TargetID})
		closeCancel()
		c.removeTabForSetupFailure(tab)
		c.emitError(browserproto.CodeRuntimeUnavailable, "附加新标签失败")
		return
	}
	// Popup/target=_blank pages are foreground tabs in normal browser UX. Activating
	// them here also keeps internal active-tab state aligned with Chromium.
	if err := c.activateTab(tab, false); err != nil && c.tabExists(tab) {
		c.emitError(browserproto.CodeRuntimeUnavailable, "激活新标签失败")
	}
}

func (c *sessionController) tabExists(tab *sessionTab) bool {
	if tab == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tabs[tab.id] == tab
}

// removeTabForSetupFailure removes a not-yet-usable tab if it is still registered.
// Target.detachedFromTarget normally performs this cleanup for user/browser closes;
// setup failures use the same active-tab fallback so a failed popup cannot strand the UI.
func (c *sessionController) removeTabForSetupFailure(tab *sessionTab) {
	c.mu.Lock()
	if c.tabs[tab.id] != tab {
		c.mu.Unlock()
		return
	}
	delete(c.tabs, tab.id)
	delete(c.byTargetID, tab.targetID)
	delete(c.byCDPSession, tab.cdpSessionID)
	var nextActive *sessionTab
	if c.activeTabID == tab.id {
		c.activeTabID = ""
		for i := c.nextTabSeq; i >= 1; i-- {
			if candidate := c.tabs[fmt.Sprintf("t%d", i)]; candidate != nil {
				nextActive = candidate
				break
			}
		}
	}
	c.mu.Unlock()
	c.invalidateTabTransfers(tab.id, true)
	if nextActive != nil {
		// Re-activate fallback tab asynchronously through activateTab so viewport/zoom
		// and activationMu ordering stay consistent without blocking eventLoop.
		go func(t *sessionTab) {
			if c.isClosing() || !c.tabExists(t) {
				return
			}
			_ = c.activateTab(t, true)
		}(nextActive)
		return
	}
	c.emitTabs()
}

func (c *sessionController) handleTargetDetached(ev CDPEvent) {
	var params struct {
		SessionID string `json:"sessionId"`
		TargetID  string `json:"targetId"`
	}
	if err := json.Unmarshal(ev.Params, &params); err != nil {
		return
	}
	c.mu.Lock()
	var tab *sessionTab
	if params.SessionID != "" {
		tab = c.byCDPSession[params.SessionID]
	}
	if tab == nil && params.TargetID != "" {
		tab = c.byTargetID[params.TargetID]
	}
	if tab == nil {
		c.mu.Unlock()
		return
	}
	delete(c.tabs, tab.id)
	delete(c.byTargetID, tab.targetID)
	delete(c.byCDPSession, tab.cdpSessionID)
	wasActive := c.activeTabID == tab.id
	remaining := len(c.tabs)
	var nextActive *sessionTab
	if wasActive && remaining > 0 {
		c.activeTabID = ""
		for i := c.nextTabSeq; i >= 1; i-- {
			if candidate := c.tabs[fmt.Sprintf("t%d", i)]; candidate != nil {
				nextActive = candidate
				break
			}
		}
	}
	c.mu.Unlock()
	c.invalidateTabTransfers(tab.id, true)

	if remaining == 0 {
		c.emitClosed("最后一个远程标签已关闭")
		if c.sink != nil {
			c.sink.SessionEnded(c.id, "最后一个标签已关闭")
		}
		return
	}
	if nextActive != nil {
		go func(t *sessionTab) {
			if c.isClosing() || !c.tabExists(t) {
				return
			}
			_ = c.activateTab(t, true)
		}(nextActive)
		return
	}
	c.emitTabs()
}

func (c *sessionController) handleTargetInfoChanged(ev CDPEvent) {
	var params struct {
		TargetInfo struct {
			TargetID string `json:"targetId"`
			Title    string `json:"title"`
			URL      string `json:"url"`
		} `json:"targetInfo"`
	}
	if err := json.Unmarshal(ev.Params, &params); err != nil {
		return
	}
	changed := false
	c.mu.Lock()
	tab := c.byTargetID[params.TargetInfo.TargetID]
	if tab != nil && params.TargetInfo.Title != "" {
		next := sanitizeTabTitleForURL(params.TargetInfo.Title, params.TargetInfo.URL)
		if next != "" && next != tab.title {
			tab.title = next
			changed = true
		}
	}
	c.mu.Unlock()
	if changed {
		c.emitTabs()
	}
}

func validateWorkerFetchURL(site *remotebrowser.CompiledSite, raw, resourceType string, topLevel bool) (string, error) {
	if site == nil {
		return "", errors.New("站点策略不存在")
	}
	var u *url.URL
	var err error
	if strings.EqualFold(resourceType, "WebSocket") {
		u, err = remotebrowser.ParseStrictWebSocketURL(strings.TrimSpace(raw))
	} else {
		u, err = remotebrowser.ParseStrictHTTPURL(strings.TrimSpace(raw))
	}
	if err != nil {
		return "", err
	}
	origin, err := remotebrowser.URLOrigin(u)
	if err != nil {
		return "", err
	}
	if strings.EqualFold(resourceType, "Document") {
		if topLevel {
			if !site.AllowsNavigationOrigin(origin) {
				return origin, fmt.Errorf("导航来源 %s 不在允许范围内", origin)
			}
			return origin, nil
		}
		// A document loaded into a subframe is still a subresource of the authorized page.
		// Resource-only origins therefore may embed documents, but never become top-level pages.
		if !site.AllowsResourceOrigin(origin) {
			return origin, fmt.Errorf("子框架来源 %s 不在允许范围内", origin)
		}
		return origin, nil
	}
	if !site.AllowsResourceOrigin(origin) {
		return origin, fmt.Errorf("资源来源 %s 不在允许范围内", origin)
	}
	return origin, nil
}

// isTopLevelFrame reports whether a CDP frame id should be enforced as a top-level
// document navigation. Returns false ONLY when frameID is explicitly known to be a
// child subframe of a controlled tab; unknown frame IDs fail closed as top-level (§5.2).
func (c *sessionController) isTopLevelFrame(frameID string) bool {
	if frameID == "" {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for targetID, tab := range c.byTargetID {
		if targetID == frameID || tab.mainFrameID == frameID {
			return true
		}
	}
	for _, tab := range c.tabs {
		if _, isChild := tab.childFrames[frameID]; isChild {
			return false
		}
	}
	return true
}

func (c *sessionController) handleFrameAttached(ev CDPEvent) {
	var params struct {
		FrameID       string `json:"frameId"`
		ParentFrameID string `json:"parentFrameId"`
	}
	if err := json.Unmarshal(ev.Params, &params); err != nil || params.FrameID == "" || params.ParentFrameID == "" {
		return
	}
	c.mu.Lock()
	if tab := c.byCDPSession[ev.SessionID]; tab != nil && params.FrameID != tab.mainFrameID && params.FrameID != tab.targetID {
		if tab.childFrames == nil {
			tab.childFrames = make(map[string]struct{})
		}
		tab.childFrames[params.FrameID] = struct{}{}
	}
	c.mu.Unlock()
}

func (c *sessionController) handleFrameDetached(ev CDPEvent) {
	var params struct {
		FrameID string `json:"frameId"`
	}
	if err := json.Unmarshal(ev.Params, &params); err != nil || params.FrameID == "" {
		return
	}
	c.mu.Lock()
	tab := c.byCDPSession[ev.SessionID]
	if tab != nil {
		delete(tab.childFrames, params.FrameID)
	}
	c.mu.Unlock()
	if tab != nil {
		c.invalidateFrameTransfers(tab.id, params.FrameID, true)
	}
}

func (c *sessionController) handleFetchRequestPaused(ev CDPEvent) {
	var params struct {
		RequestID           string `json:"requestId"`
		ResourceType        string `json:"resourceType"`
		IsNavigationRequest bool   `json:"isNavigationRequest"`
		FrameID             string `json:"frameId"`
		ResponseStatusCode  int    `json:"responseStatusCode"`
		ResponseHeaders     []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"responseHeaders"`
		Request struct {
			URL    string `json:"url"`
			Method string `json:"method"`
		} `json:"request"`
	}
	if err := json.Unmarshal(ev.Params, &params); err != nil || params.RequestID == "" {
		return
	}
	topLevel := c.isTopLevelFrame(params.FrameID)
	origin, validateErr := validateWorkerFetchURL(c.site, params.Request.URL, params.ResourceType, topLevel)
	if validateErr != nil {
		c.failPausedFetch(ev.SessionID, params.RequestID, "AccessDenied")
		if strings.EqualFold(params.ResourceType, "Document") || params.IsNavigationRequest {
			if origin != "" {
				c.emitThrottledDenyNotice("已阻止站点范围外的导航或子框架来源")
			} else {
				c.emitThrottledDenyNotice("已阻止非法或非 HTTP(S) 导航")
			}
		}
		return
	}

	// Chromium does not consistently emit a fresh request-stage pause for the target of
	// an HTTP redirect. At response stage, validate every Location header before allowing
	// the redirect to proceed; duplicate Location headers or backslashes fail closed.
	if isHTTPRedirectStatus(params.ResponseStatusCode) {
		locations := make([]string, 0, 1)
		for _, h := range params.ResponseHeaders {
			if strings.EqualFold(strings.TrimSpace(h.Name), "location") {
				locations = append(locations, strings.TrimSpace(h.Value))
			}
		}
		if len(locations) != 1 || locations[0] == "" {
			c.failPausedFetch(ev.SessionID, params.RequestID, "AccessDenied")
			c.emitThrottledDenyNotice("已阻止缺少目标或含多个 Location 头的重定向")
			return
		}
		if err := validatePausedFetchRedirect(c.site, params.Request.URL, locations[0], params.ResourceType, topLevel); err != nil {
			c.failPausedFetch(ev.SessionID, params.RequestID, "AccessDenied")
			if strings.EqualFold(params.ResourceType, "Document") || params.IsNavigationRequest {
				c.emitThrottledDenyNotice("已阻止站点范围外的导航或子框架来源")
			}
			return
		}
	}
	c.continuePausedFetch(ev.SessionID, params.RequestID)
}

func (c *sessionController) emitThrottledDenyNotice(text string) {
	const (
		denyBurst  = 4
		denyRefill = 500 * time.Millisecond
	)
	now := time.Now()
	c.mu.Lock()
	if c.denyNoticeRefillAt.IsZero() {
		c.denyNoticeTokens = denyBurst
		c.denyNoticeRefillAt = now
	} else if elapsed := now.Sub(c.denyNoticeRefillAt); elapsed >= denyRefill {
		added := int(elapsed / denyRefill)
		c.denyNoticeTokens += added
		if c.denyNoticeTokens > denyBurst {
			c.denyNoticeTokens = denyBurst
		}
		c.denyNoticeRefillAt = c.denyNoticeRefillAt.Add(time.Duration(added) * denyRefill)
	}
	emit := false
	if c.denyNoticeTokens > 0 {
		c.denyNoticeTokens--
		emit = true
	}
	c.mu.Unlock()
	if emit {
		c.emitNotice(text)
	}
}

// validatePausedFetchRedirect resolves a redirect Location against the already validated
// request URL and applies exactly the same document/resource origin rules to the target.
func validatePausedFetchRedirect(site *remotebrowser.CompiledSite, requestURL, location, resourceType string, topLevel bool) error {
	loc := strings.TrimSpace(location)
	if loc == "" {
		return errors.New("空重定向目标")
	}
	// Reject backslashes and ASCII control chars so Chromium WHATWG URL normalization
	// (which turns '\' into '/' in special schemes) can never diverge from Go net/url.
	for i := 0; i < len(loc); i++ {
		ch := loc[i]
		if ch == '\\' || ch < 0x20 || ch == 0x7f {
			return errors.New("重定向目标含非法反斜杠或控制字符")
		}
	}
	base, err := url.Parse(strings.TrimSpace(requestURL))
	if err != nil {
		return errors.New("非法重定向源地址")
	}
	target, err := url.Parse(loc)
	if err != nil {
		return errors.New("非法重定向目标")
	}
	target = base.ResolveReference(target)
	_, err = validateWorkerFetchURL(site, target.String(), resourceType, topLevel)
	return err
}

func isHTTPRedirectStatus(status int) bool {
	// Validate every redirect-like 3xx that carries Location, not only the common 301/302/307/308
	// set. 304 is not a redirect and never causes Chromium to follow Location.
	return status >= http.StatusMultipleChoices && status < http.StatusBadRequest && status != http.StatusNotModified
}

// continuePausedFetch settles paused requests without waiting for meaningless CDP
// responses. Fetch continuations are fire-and-forget so a wedged target cannot block
// the session event loop behind other paused navigation requests (§5.2 / §7.2).
func (c *sessionController) continuePausedFetch(sessionID, requestID string) {
	if err := c.cdp.Send(sessionID, "Fetch.continueRequest", map[string]any{"requestId": requestID}); err != nil {
		c.failPausedFetch(sessionID, requestID, "Aborted")
	}
}

func (c *sessionController) failPausedFetch(sessionID, requestID, reason string) {
	_ = c.cdp.Send(sessionID, "Fetch.failRequest", map[string]any{
		"requestId":   requestID,
		"errorReason": reason,
	})
}

func (c *sessionController) handleFetchAuthRequired(ev CDPEvent) {
	var params struct {
		RequestID string `json:"requestId"`
		Request   struct {
			URL string `json:"url"`
		} `json:"request"`
		AuthChallenge struct {
			Source string `json:"source"`
			Origin string `json:"origin"`
			Scheme string `json:"scheme"`
			Realm  string `json:"realm"`
		} `json:"authChallenge"`
	}
	if err := json.Unmarshal(ev.Params, &params); err != nil || params.RequestID == "" {
		return
	}
	// The only authentication challenge Worker may answer is the per-session,
	// random-credential challenge of its own loopback controlled egress proxy.
	// Business-site Basic/Digest challenges continue down the cancellation path below.
	if c.egress != nil && strings.EqualFold(params.AuthChallenge.Source, "Proxy") &&
		params.AuthChallenge.Origin == c.egress.origin && strings.EqualFold(params.AuthChallenge.Scheme, "basic") {
		if err := c.cdp.Send(ev.SessionID, "Fetch.continueWithAuth", map[string]any{
			"requestId": params.RequestID,
			"authChallengeResponse": map[string]any{
				"response": "ProvideCredentials",
				"username": c.egress.username,
				"password": c.egress.password,
			},
		}); err == nil {
			return
		}
	}
	cancelAuth := func() error {
		return c.cdp.Send(ev.SessionID, "Fetch.continueWithAuth", map[string]any{
			"requestId": params.RequestID,
			"authChallengeResponse": map[string]any{
				"response": "CancelAuth",
			},
		})
	}
	if err := cancelAuth(); err != nil {
		_ = cancelAuth()
	}

	origin := ""
	if u, err := url.Parse(params.Request.URL); err == nil {
		origin, _ = remotebrowser.URLOrigin(u)
	}
	key := ev.SessionID + "|" + origin
	c.mu.Lock()
	last := c.lastAuthNotice[key]
	if time.Since(last) > 8*time.Second {
		c.lastAuthNotice[key] = time.Now()
		last = time.Time{}
	}
	c.mu.Unlock()
	if last.IsZero() {
		c.emitNotice("远端站点请求 HTTP Basic/Digest 认证；首版已主动取消该挑战，不会使用 Mooncell 凭据")
	}
}

func (c *sessionController) handleFrameNavigated(ev CDPEvent) {
	var params struct {
		Frame struct {
			ID       string `json:"id"`
			ParentID string `json:"parentId"`
			URL      string `json:"url"`
		} `json:"frame"`
	}
	if err := json.Unmarshal(ev.Params, &params); err != nil {
		return
	}
	tab := c.tabByCDPSessionID(ev.SessionID)
	if tab == nil {
		return
	}
	raw := params.Frame.URL
	isChromiumErrorPage := strings.HasPrefix(raw, "chrome-error://")
	localChild := params.Frame.ParentID != "" && raw == "about:srcdoc"
	if params.Frame.ParentID != "" && strings.HasPrefix(raw, "blob:") {
		c.mu.Lock()
		parentURL := tab.displayURL
		c.mu.Unlock()
		origin, err := validateWorkerFetchURL(c.site, strings.TrimPrefix(raw, "blob:"), "Document", false)
		parentOrigin, parentErr := validateWorkerFetchURL(c.site, parentURL, "Document", true)
		localChild = err == nil && parentErr == nil && origin == parentOrigin
	}
	if raw != "" && raw != "about:blank" && !isChromiumErrorPage && !localChild {
		if _, err := validateWorkerFetchURL(c.site, raw, "Document", params.Frame.ParentID == ""); err != nil {
			// Defense in depth: Fetch is the enforcement point; if a non-HTTP bypass or
			// internal-page navigation is observed after commit, close the affected tab.
			tid := tab.targetID
			go func() {
				closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_, _ = c.cdp.Call(closeCtx, "", "Target.closeTarget", map[string]any{"targetId": tid})
				cancel()
			}()
			c.emitThrottledDenyNotice("检测到未授权导航结果，已关闭受影响标签")
			return
		}
	}

	c.mu.Lock()
	if params.Frame.ParentID == "" {
		tab.mainFrameID = params.Frame.ID
		tab.childFrames = make(map[string]struct{})
		tab.documentEpoch++
		// Fetch.failRequest deliberately produces Chromium's internal error document for a
		// blocked navigation. That error page is a consequence of our enforcement, not a
		// user-supplied internal navigation; keep the last sanitized display URL instead of
		// closing the tab or blanking the address state.
		if !isChromiumErrorPage {
			c.setDisplayURL(tab, raw)
		}
	} else if params.Frame.ID != "" && params.Frame.ID != tab.mainFrameID {
		if tab.childFrames == nil {
			tab.childFrames = make(map[string]struct{})
		}
		tab.childFrames[params.Frame.ID] = struct{}{}
	}
	c.mu.Unlock()
	if params.Frame.ParentID == "" {
		c.invalidateTabTransfers(tab.id, true)
		go func(t *sessionTab) {
			c.refreshHistoryState(t)
			c.emitTabs()
		}(tab)
	} else if params.Frame.ID != "" {
		c.invalidateFrameTransfers(tab.id, params.Frame.ID, true)
	}
}

func (c *sessionController) handleNavigatedWithinDocument(ev CDPEvent) {
	var params struct {
		FrameID string `json:"frameId"`
		URL     string `json:"url"`
	}
	if err := json.Unmarshal(ev.Params, &params); err != nil || params.URL == "" {
		return
	}
	tab := c.tabByCDPSessionID(ev.SessionID)
	if tab == nil {
		return
	}
	c.mu.Lock()
	isMain := tab.mainFrameID == "" || tab.mainFrameID == params.FrameID
	if isMain {
		tab.documentEpoch++
		c.setDisplayURL(tab, params.URL)
	}
	c.mu.Unlock()
	if isMain {
		c.invalidateTabTransfers(tab.id, false)
		go func(t *sessionTab) {
			c.refreshHistoryState(t)
			c.emitTabs()
		}(tab)
	}
}

func (c *sessionController) handleFrameLoading(ev CDPEvent) {
	var params struct {
		FrameID string `json:"frameId"`
	}
	_ = json.Unmarshal(ev.Params, &params)
	tab := c.tabByCDPSessionID(ev.SessionID)
	if tab == nil {
		return
	}
	nextLoading := ev.Method == "Page.frameStartedLoading"
	changed := false
	isMainLoading := false
	c.mu.Lock()
	if tab.mainFrameID == "" || tab.mainFrameID == params.FrameID {
		if nextLoading {
			tab.documentEpoch++
			isMainLoading = true
		}
		if tab.loading != nextLoading {
			tab.loading = nextLoading
			changed = true
		}
	}
	c.mu.Unlock()
	if isMainLoading {
		c.invalidateTabTransfers(tab.id, false)
	}
	if changed {
		c.emitTabs()
	}
}

func sanitizeTabTitle(title string) string {
	return sanitizeTabTitleForURL(title, "")
}

func sanitizeTabTitleForURL(title, rawURL string) string {
	trimmedTitle := strings.TrimSpace(title)
	// Chromium uses the pending URL as a transient target title before the document title
	// arrives. Treat URL-shaped titles as navigation metadata and apply the same query,
	// fragment, and credential redaction as the address bar.
	if u, err := url.Parse(trimmedTitle); err == nil && u != nil && u.Host != "" &&
		(u.Scheme == "http" || u.Scheme == "https") {
		title = remotebrowser.SanitizeDisplayURL(u)
	} else if u, err := url.Parse(strings.TrimSpace(rawURL)); err == nil && u != nil && u.Host != "" &&
		(u.Scheme == "http" || u.Scheme == "https") {
		// Some Chromium builds omit the scheme in the transient title (for example
		// "127.0.0.1:8080/detail?secret=..."), so absolute-URL parsing alone is insufficient.
		// Only rewrite when the title is clearly the same URL-shaped target label.
		if strings.HasPrefix(trimmedTitle, u.Host) {
			rest := strings.TrimPrefix(trimmedTitle, u.Host)
			if rest == "" || strings.HasPrefix(rest, "/") {
				title = remotebrowser.SanitizeDisplayURL(u)
			}
		}
	}
	title = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(title))
	if len(title) > 300 {
		title = truncateUTF8Bytes(title, 300)
	}
	return title
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.ValidString(s[:cut]) {
		cut--
	}
	return s[:cut]
}

func (c *sessionController) refreshHistoryState(tab *sessionTab) {
	if tab == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	res, err := c.cdp.Call(ctx, tab.cdpSessionID, "Page.getNavigationHistory", nil)
	cancel()
	if err != nil {
		return
	}
	var history struct {
		CurrentIndex int `json:"currentIndex"`
		Entries      []struct {
			ID    int    `json:"id"`
			URL   string `json:"url"`
			Title string `json:"title"`
		} `json:"entries"`
	}
	if err := decodeCDPResult(res, &history); err != nil {
		return
	}
	c.mu.Lock()
	if current := c.tabs[tab.id]; current == tab {
		tab.canBack = history.CurrentIndex > 0
		tab.canForward = history.CurrentIndex >= 0 && history.CurrentIndex < len(history.Entries)-1
		if history.CurrentIndex >= 0 && history.CurrentIndex < len(history.Entries) {
			if title := sanitizeTabTitleForURL(history.Entries[history.CurrentIndex].Title, history.Entries[history.CurrentIndex].URL); title != "" {
				tab.title = title
			}
		}
	}
	c.mu.Unlock()
}

func clampDialogText(s string) string {
	const maxDialogTextBytes = 4096
	if len(s) <= maxDialogTextBytes {
		return s
	}
	return truncateUTF8Bytes(s, maxDialogTextBytes) + "…"
}

func (c *sessionController) handleJavaScriptDialogOpening(ev CDPEvent) {
	var params struct {
		Type          string `json:"type"`
		Message       string `json:"message"`
		DefaultPrompt string `json:"defaultPrompt"`
		URL           string `json:"url"`
	}
	if err := json.Unmarshal(ev.Params, &params); err != nil {
		return
	}
	tab := c.tabByCDPSessionID(ev.SessionID)
	if tab == nil {
		return
	}
	origin := ""
	if u, err := url.Parse(params.URL); err == nil {
		origin, _ = remotebrowser.URLOrigin(u)
	}
	c.mu.Lock()
	c.nextDialogSeq++
	dialogID := fmt.Sprintf("d%d", c.nextDialogSeq)
	dialog := &browserproto.DialogInfo{
		DialogID: dialogID, TabID: tab.id, Kind: params.Type, Origin: origin,
		Message: clampDialogText(params.Message), DefaultPrompt: clampDialogText(params.DefaultPrompt),
	}
	tab.dialog = dialog
	c.mu.Unlock()
	c.emitEvent(browserproto.ServerEvent{Type: browserproto.EvtDialog, Dialog: dialog})
}

func (c *sessionController) clearDialog(sessionID, id string) {
	c.mu.Lock()
	tab := c.byCDPSession[sessionID]
	if tab == nil || tab.dialog == nil || (id != "" && tab.dialog.DialogID != id) {
		c.mu.Unlock()
		return
	}
	d := tab.dialog
	tab.dialog = nil
	resume := tab.resumeAfterDialog && !c.streamPaused && tab.id == c.activeTabID
	tab.resumeAfterDialog = false
	c.mu.Unlock()
	c.emitEvent(browserproto.ServerEvent{Type: browserproto.EvtDialogClosed,
		Dialog: &browserproto.DialogInfo{TabID: d.TabID, DialogID: d.DialogID}})
	if resume {
		go c.resumeDialogStream(tab)
	}
}

func (c *sessionController) handleRuntimeBindingCalled(ev CDPEvent) {
	var params struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(ev.Params, &params); err != nil || params.Name != printBindingName {
		return
	}
	c.mu.Lock()
	emit := time.Since(c.lastPrintNotice) > 3*time.Second
	if emit {
		c.lastPrintNotice = time.Now()
	}
	c.mu.Unlock()
	if emit {
		c.emitNotice("远端网页调用了 window.print()；首版不支持原生打印，请使用站点自身导出入口")
	}
}

func (c *sessionController) handleScreencastFrame(ev CDPEvent) {
	tab := c.tabByCDPSessionID(ev.SessionID)
	if tab == nil {
		return
	}
	var params struct {
		Data      string `json:"data"`
		SessionID int    `json:"sessionId"`
	}
	if err := json.Unmarshal(ev.Params, &params); err != nil {
		return
	}
	// ACK immediately and independently from client frameAck, even when the frame is dropped (§7.2).
	// The acknowledgement has no meaningful response; fire-and-forget keeps the event
	// loop non-blocking while preserving write order on the CDP pipe.
	_ = c.cdp.Send(ev.SessionID, "Page.screencastFrameAck", map[string]any{"sessionId": params.SessionID})

	payload, err := base64.StdEncoding.DecodeString(params.Data)
	if err != nil || len(payload) == 0 || len(payload) > browserproto.MaxFramePayloadBytes {
		return
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(payload))
	if err != nil {
		return
	}
	width, height := cfg.Width, cfg.Height
	if width <= 0 || height <= 0 || width > 3840 || height > 2160 {
		return
	}
	c.enqueueFrame(tab.id, browserproto.CodecJPEG, width, height, payload)
}

// captureStaticKeyframe captures the current already-visible viewport through the fixed
// Page.captureScreenshot CDP command and feeds it into the normal bounded FrameGate.
// Restarting screencast alone is not guaranteed to damage a static headless page; without
// this keyframe a reconnecting controller can wait forever even though the page is healthy.
// This is internal worker functionality only: neither arbitrary CDP nor page script is exposed.
func (c *sessionController) captureStaticKeyframe(tab *sessionTab) error {
	if tab == nil {
		return errors.New("nil tab")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	c.mu.Lock()
	vp := c.viewport
	c.mu.Unlock()
	params := map[string]any{"format": "jpeg", "quality": 80}
	if vp.DeviceScaleFactor > 1 || vp.Width > maxScreencastWidth || vp.Height > maxScreencastHeight {
		// Page coordinates keep a scrolled or zoomed viewport aligned with the live stream.
		metrics, err := c.cdp.Call(ctx, tab.cdpSessionID, "Page.getLayoutMetrics", nil)
		if err != nil {
			return err
		}
		var layout struct {
			View struct{ PageX, PageY, ClientWidth, ClientHeight float64 } `json:"cssVisualViewport"`
		}
		if err := decodeCDPResult(metrics, &layout); err != nil {
			return err
		}
		v := layout.View
		if v.ClientWidth <= 0 || v.ClientHeight <= 0 {
			return errors.New("静态首帧视口非法")
		}
		scale := math.Min(math.Min(float64(min(vp.Width, maxScreencastWidth))/v.ClientWidth, float64(min(vp.Height, maxScreencastHeight))/v.ClientHeight)/math.Max(1, vp.DeviceScaleFactor), 1)
		params["clip"] = map[string]any{"x": v.PageX, "y": v.PageY, "width": v.ClientWidth, "height": v.ClientHeight, "scale": scale}
	}
	res, err := c.cdp.Call(ctx, tab.cdpSessionID, "Page.captureScreenshot", params)
	if err != nil {
		return err
	}
	var out struct {
		Data string `json:"data"`
	}
	if err := decodeCDPResult(res, &out); err != nil || out.Data == "" {
		return errors.New("Page.captureScreenshot 响应非法")
	}
	payload, err := base64.StdEncoding.DecodeString(out.Data)
	if err != nil || len(payload) == 0 || len(payload) > browserproto.MaxFramePayloadBytes {
		return errors.New("静态首帧图像非法或超限")
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(payload))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 3840 || cfg.Height > 2160 {
		return errors.New("静态首帧尺寸非法")
	}
	c.enqueueFrame(tab.id, browserproto.CodecJPEG, cfg.Width, cfg.Height, payload)
	return nil
}

func (c *sessionController) startScreencast(tab *sessionTab) error {
	c.screencastMu.Lock()
	defer c.screencastMu.Unlock()
	return c.startScreencastLocked(tab)
}

func (c *sessionController) startScreencastLocked(tab *sessionTab) error {
	if tab == nil {
		return errors.New("nil tab")
	}
	c.mu.Lock()
	vp := c.viewport
	c.mu.Unlock()
	maxW := vp.Width
	if maxW > maxScreencastWidth {
		maxW = maxScreencastWidth
	}
	maxH := vp.Height
	if maxH > maxScreencastHeight {
		maxH = maxScreencastHeight
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	_, err := c.cdp.Call(ctx, tab.cdpSessionID, "Page.startScreencast", map[string]any{
		"format":        "jpeg",
		"quality":       80,
		"maxWidth":      maxW,
		"maxHeight":     maxH,
		"everyNthFrame": 1,
	})
	cancel()
	if err != nil {
		return fmt.Errorf("Page.startScreencast: %w", err)
	}
	return nil
}

func (c *sessionController) stopScreencast(tab *sessionTab) {
	c.screencastMu.Lock()
	defer c.screencastMu.Unlock()
	c.stopScreencastLocked(tab)
}

func (c *sessionController) stopScreencastLocked(tab *sessionTab) {
	if tab == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	_, _ = c.cdp.Call(ctx, tab.cdpSessionID, "Page.stopScreencast", nil)
	cancel()
}

// Hold c.mu so snapshots never pair a new active tab or viewport with an old epoch.
func (c *sessionController) advanceEpochLocked() {
	c.pendingFrame = nil
	if c.frameTimer != nil {
		c.frameTimer.Stop()
		c.frameTimer = nil
	}
	c.frameGate.AdvanceEpoch()
}

func (c *sessionController) enqueueFrame(tabID string, codec browserproto.ImageCodec, width, height int, payload []byte) {
	c.mu.Lock()
	epoch := c.frameGate.Epoch()
	if c.closing || c.streamPaused || tabID != c.activeTabID {
		c.mu.Unlock()
		return
	}
	now := time.Now()
	if !c.lastFrameEnqueue.IsZero() && now.Sub(c.lastFrameEnqueue) < screencastMinInterval {
		c.pendingFrame = &pendingScreencastFrame{tabID: tabID, epoch: epoch, codec: codec, width: width, height: height, payload: payload}
		if c.frameTimer == nil {
			wait := screencastMinInterval - now.Sub(c.lastFrameEnqueue)
			c.frameTimer = time.AfterFunc(wait, c.flushPendingFrame)
		}
		c.mu.Unlock()
		return
	}
	c.lastFrameEnqueue = now
	c.mu.Unlock()
	c.offerFrame(tabID, epoch, codec, width, height, payload)
}

func (c *sessionController) flushPendingFrame() {
	c.mu.Lock()
	currentEpoch := c.frameGate.Epoch()
	frame := c.pendingFrame
	c.pendingFrame = nil
	c.frameTimer = nil
	valid := frame != nil && !c.closing && !c.streamPaused && frame.tabID == c.activeTabID && frame.epoch == currentEpoch
	if valid {
		c.lastFrameEnqueue = time.Now()
	}
	c.mu.Unlock()
	if valid {
		c.offerFrame(frame.tabID, frame.epoch, frame.codec, frame.width, frame.height, frame.payload)
	}
}

func (c *sessionController) offerFrame(tabID string, expectedEpoch uint64, codec browserproto.ImageCodec, width, height int, payload []byte) {
	frame, _ := c.frameGate.Enqueue(tabID, expectedEpoch, codec, width, height, payload)
	c.sendFrame(frame)
}

func (c *sessionController) sendFrame(frame *ScreencastFrame) {
	if frame == nil {
		return
	}
	encoded, err := browserproto.EncodeBinaryFrame(frame.Header, frame.Payload)
	if err != nil {
		c.emitError(browserproto.CodeInvalidRequest, "画面编码失败")
		next, _ := c.frameGate.Ack(frame.Header.TabID, frame.Header.Epoch, frame.Header.Seq)
		c.sendFrame(next)
		return
	}
	if c.sink != nil {
		c.sink.SendSessionFrame(c.id, encoded)
	}
}
