package browserworker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mooncell/console/internal/browserproto"
)

func evalClipboardTestPage(t *testing.T, ctl *sessionController, cdpSessionID, expression string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	res, err := ctl.cdp.Call(ctx, cdpSessionID, "Runtime.evaluate", map[string]any{
		"expression":    expression,
		"returnByValue": true,
	})
	if err != nil {
		t.Fatalf("test evaluate: %v", err)
	}
	var out struct {
		ExceptionDetails any `json:"exceptionDetails"`
	}
	if err := decodeCDPResult(res, &out); err != nil {
		t.Fatalf("decode test evaluate: %v", err)
	}
	if out.ExceptionDetails != nil {
		t.Fatalf("test evaluate exception: %v", out.ExceptionDetails)
	}
}

func clipboardTestStringValue(ctl *sessionController, cdpSessionID, expression string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	res, err := ctl.cdp.Call(ctx, cdpSessionID, "Runtime.evaluate", map[string]any{
		"expression":    expression,
		"returnByValue": true,
	})
	cancel()
	if err != nil {
		return "", false
	}
	var out struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
		ExceptionDetails any `json:"exceptionDetails"`
	}
	if err := decodeCDPResult(res, &out); err != nil || out.ExceptionDetails != nil {
		return "", false
	}
	return out.Result.Value, true
}

func waitClipboardTestValue(t *testing.T, ctl *sessionController, cdpSessionID, expression, want, label string) {
	t.Helper()
	waitForCondition(t, 2*time.Second, label, func() bool {
		got, ok := clipboardTestStringValue(ctl, cdpSessionID, expression)
		return ok && got == want
	})
}

func clipboardEvents(sink *liveSessionSink) []browserproto.ServerEvent {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	out := make([]browserproto.ServerEvent, 0)
	for _, ev := range sink.events {
		if ev.Type == browserproto.EvtClipboard {
			out = append(out, ev)
		}
	}
	return out
}

func lastClipboardEvent(sink *liveSessionSink) (browserproto.ServerEvent, bool) {
	events := clipboardEvents(sink)
	if len(events) == 0 {
		return browserproto.ServerEvent{}, false
	}
	return events[len(events)-1], true
}

func newClipboardLiveFixture(t *testing.T, body string, allow bool) (*httptest.Server, *liveSessionSink, *sessionController, browserproto.OpenSessionResultPayload) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/html; charset=utf-8")
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	sink := &liveSessionSink{}
	ctl, initial := newLiveTestControllerWithOriginsAndClipboard(t, srv, sink, []string{srv.URL}, []string{srv.URL}, allow)
	waitForCondition(t, 3*time.Second, "clipboard fixture load", func() bool {
		out := ctl.syncResult()
		return len(out.Tabs) == 1 && !out.Tabs[0].Loading
	})
	return srv, sink, ctl, initial
}

func activeClipboardTarget(t *testing.T, ctl *sessionController, initial browserproto.OpenSessionResultPayload) (tabID, cdpSessionID string, epoch uint64) {
	t.Helper()
	tabID = initial.ActiveTabID
	ctl.mu.Lock()
	tab := ctl.tabs[tabID]
	if tab != nil {
		cdpSessionID = tab.cdpSessionID
	}
	ctl.mu.Unlock()
	if cdpSessionID == "" {
		t.Fatal("active tab cdp session missing")
	}
	return tabID, cdpSessionID, ctl.frameGate.Epoch()
}

func TestSessionControllerLiveClipboardCopyPaste(t *testing.T) {
	body := `<!doctype html><meta charset="utf-8"><title>clipboard fixture</title>
<textarea id="memo" style="position:absolute;left:10px;top:10px;width:300px;height:100px">批准上海合同</textarea>
<input id="pwd" type="password" value="secret-value" style="position:absolute;left:10px;top:130px">
<input id="ro" type="text" value="readonly" readonly style="position:absolute;left:10px;top:170px">
<div id="plain" style="position:absolute;left:10px;top:220px">普通页面选区</div>
<div id="editable" contenteditable="true" style="position:absolute;left:10px;top:260px;width:160px;height:40px"></div>
<iframe id="frame" src="about:blank" style="position:absolute;left:10px;top:320px;width:100px;height:60px"></iframe>`
	_, sink, ctl, initial := newClipboardLiveFixture(t, body, true)
	tabID, cdpSessionID, epoch := activeClipboardTarget(t, ctl, initial)

	evalClipboardTestPage(t, ctl, cdpSessionID, `(function(){var el=document.getElementById('memo');el.focus();el.setSelectionRange(0,2);return true})()`)
	if err := ctl.handleClipboardCopy(browserproto.ClipboardCopyPayload{TabID: tabID, Epoch: epoch}); err != nil {
		t.Fatalf("copy selected textarea text: %v", err)
	}
	ev, ok := lastClipboardEvent(sink)
	if !ok || ev.Text != "批准" || ev.Reason != "" {
		t.Fatalf("copy event mismatch: %+v", ev)
	}

	// 普通 DOM 选区也必须可读；隔离世界只隔离 JS 状态，不隔离文档选区。
	evalClipboardTestPage(t, ctl, cdpSessionID, `(function(){var n=document.getElementById('plain').firstChild;var r=document.createRange();r.selectNodeContents(n);var sel=window.getSelection();sel.removeAllRanges();sel.addRange(r);document.activeElement&&document.activeElement.blur();return true})()`)
	if err := ctl.handleClipboardCopy(browserproto.ClipboardCopyPayload{TabID: tabID, Epoch: epoch}); err != nil {
		t.Fatalf("copy dom selection: %v", err)
	}
	ev, ok = lastClipboardEvent(sink)
	if !ok || ev.Text != "普通页面选区" || ev.Reason != "" {
		t.Fatalf("dom selection copy event mismatch: %+v", ev)
	}

	// iframe 焦点一律拒绝；无论同源还是跨源，主进程探针都不能进入子框架取数。
	evalClipboardTestPage(t, ctl, cdpSessionID, `(function(){window.getSelection().removeAllRanges();document.getElementById('frame').focus();return true})()`)
	if err := ctl.handleClipboardCopy(browserproto.ClipboardCopyPayload{TabID: tabID, Epoch: epoch}); err != nil {
		t.Fatalf("copy iframe focus: %v", err)
	}
	ev, ok = lastClipboardEvent(sink)
	if !ok || ev.Text != "" || ev.Reason != "cross_frame_focus" {
		t.Fatalf("iframe copy event mismatch: %+v", ev)
	}

	// 8192 个中文 BMP 字符低于探针 16384 字符上限，但超过 16 KiB 字节上限；
	// Go 侧必须作为权威字节边界拒绝，且不得把超大文本放进事件。
	large := strings.Repeat("审", 8192)
	evalClipboardTestPage(t, ctl, cdpSessionID, fmt.Sprintf(`(function(){var el=document.getElementById('memo');el.value=%q;el.focus();el.setSelectionRange(0,%d);return true})()`, large, len([]rune(large))))
	if err := ctl.handleClipboardCopy(browserproto.ClipboardCopyPayload{TabID: tabID, Epoch: epoch}); err != nil {
		t.Fatalf("copy oversized selection: %v", err)
	}
	ev, ok = lastClipboardEvent(sink)
	if !ok || ev.Text != "" || ev.Reason != "too_large" {
		t.Fatalf("oversized copy event mismatch: len=%d reason=%q", len(ev.Text), ev.Reason)
	}

	// 无选区时不得退化为复制整个字段。
	evalClipboardTestPage(t, ctl, cdpSessionID, `(function(){var el=document.getElementById('memo');el.value='abc';el.focus();el.setSelectionRange(0,0);return true})()`)
	if err := ctl.handleClipboardCopy(browserproto.ClipboardCopyPayload{TabID: tabID, Epoch: epoch}); err != nil {
		t.Fatalf("copy empty selection: %v", err)
	}
	ev, ok = lastClipboardEvent(sink)
	if !ok || ev.Text != "" || ev.Reason != "empty_selection" {
		t.Fatalf("empty selection copy event mismatch: %+v", ev)
	}

	evalClipboardTestPage(t, ctl, cdpSessionID, `(function(){var el=document.getElementById('pwd');el.focus();el.setSelectionRange(0,6);return true})()`)
	if err := ctl.handleClipboardCopy(browserproto.ClipboardCopyPayload{TabID: tabID, Epoch: epoch}); err != nil {
		t.Fatalf("copy password selection: %v", err)
	}
	ev, ok = lastClipboardEvent(sink)
	if !ok || ev.Text != "" || ev.Reason != "sensitive_input" {
		t.Fatalf("password copy event mismatch: %+v", ev)
	}

	if err := ctl.handleClipboardCopy(browserproto.ClipboardCopyPayload{TabID: tabID, Epoch: epoch + 1}); err == nil {
		t.Fatal("copy with stale input epoch unexpectedly succeeded")
	}
	if err := ctl.handleClipboardPaste(browserproto.ClipboardPastePayload{TabID: "missing-tab", Epoch: epoch, Text: "x"}); err == nil {
		t.Fatal("paste into missing/inactive tab unexpectedly succeeded")
	}
	if err := ctl.handleClipboardPaste(browserproto.ClipboardPastePayload{TabID: tabID, Epoch: epoch, Text: strings.Repeat("x", browserproto.DefaultClipboardMaxBytes+1)}); err == nil {
		t.Fatal("oversized paste unexpectedly succeeded")
	}

	evalClipboardTestPage(t, ctl, cdpSessionID, `(function(){var el=document.getElementById('memo');el.value='';el.focus();el.setSelectionRange(0,0);return true})()`)
	if err := ctl.handleClipboardPaste(browserproto.ClipboardPastePayload{TabID: tabID, Epoch: epoch, Text: "中文粘贴 ABC"}); err != nil {
		t.Fatalf("paste into textarea: %v", err)
	}
	waitClipboardTestValue(t, ctl, cdpSessionID, "document.getElementById('memo').value", "中文粘贴 ABC", "pasted textarea value")

	// 粘贴密码框是用户登录场景，允许；复制密码框则仍被禁止。
	evalClipboardTestPage(t, ctl, cdpSessionID, `(function(){var el=document.getElementById('pwd');el.value='';el.focus();return true})()`)
	if err := ctl.handleClipboardPaste(browserproto.ClipboardPastePayload{TabID: tabID, Epoch: epoch, Text: "login-secret"}); err != nil {
		t.Fatalf("paste into password input: %v", err)
	}
	waitClipboardTestValue(t, ctl, cdpSessionID, "document.getElementById('pwd').value", "login-secret", "pasted password value")

	evalClipboardTestPage(t, ctl, cdpSessionID, `(function(){var el=document.getElementById('editable');el.textContent='';el.focus();return true})()`)
	if err := ctl.handleClipboardPaste(browserproto.ClipboardPastePayload{TabID: tabID, Epoch: epoch, Text: "富文本区纯文本"}); err != nil {
		t.Fatalf("paste into contenteditable: %v", err)
	}
	waitClipboardTestValue(t, ctl, cdpSessionID, "document.getElementById('editable').textContent", "富文本区纯文本", "pasted contenteditable text")

	evalClipboardTestPage(t, ctl, cdpSessionID, `(function(){document.getElementById('ro').focus();return true})()`)
	if err := ctl.handleClipboardPaste(browserproto.ClipboardPastePayload{TabID: tabID, Epoch: epoch, Text: "x"}); err == nil {
		t.Fatal("paste into readonly input unexpectedly succeeded")
	}

	evalClipboardTestPage(t, ctl, cdpSessionID, `(function(){document.activeElement && document.activeElement.blur();return true})()`)
	if err := ctl.handleClipboardPaste(browserproto.ClipboardPastePayload{TabID: tabID, Epoch: epoch, Text: "x"}); err == nil {
		t.Fatal("paste without editable focus unexpectedly succeeded")
	}
}

func TestSessionControllerLiveClipboardCapabilityDisabled(t *testing.T) {
	_, sink, ctl, initial := newClipboardLiveFixture(t, `<!doctype html><meta charset="utf-8"><textarea id="memo">abc</textarea>`, false)
	tabID, _, epoch := activeClipboardTarget(t, ctl, initial)
	if err := ctl.handleClipboardCopy(browserproto.ClipboardCopyPayload{TabID: tabID, Epoch: epoch}); !errors.Is(err, errClipboardCapabilityDisabled) {
		t.Fatalf("copy disabled error: %v", err)
	}
	if err := ctl.handleClipboardPaste(browserproto.ClipboardPastePayload{TabID: tabID, Epoch: epoch, Text: "x"}); !errors.Is(err, errClipboardCapabilityDisabled) {
		t.Fatalf("paste disabled error: %v", err)
	}
	if events := clipboardEvents(sink); len(events) != 0 {
		t.Fatalf("disabled capability emitted clipboard events: %+v", events)
	}
}
