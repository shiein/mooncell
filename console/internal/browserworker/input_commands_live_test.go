package browserworker

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"
	"time"

	"mooncell/console/internal/browserproto"
)

func evalInputTestPage(t *testing.T, ctl *sessionController, cdpSessionID, expression string) {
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

func inputTestStringValue(ctl *sessionController, cdpSessionID, expression string) (string, bool) {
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

func waitInputTestValue(t *testing.T, ctl *sessionController, cdpSessionID, expression, want, label string) {
	t.Helper()
	waitForCondition(t, 2*time.Second, label, func() bool {
		got, ok := inputTestStringValue(ctl, cdpSessionID, expression)
		return ok && got == want
	})
}

func TestSessionControllerLiveSelectAllShortcut(t *testing.T) {
	body := `<!doctype html><meta charset="utf-8"><textarea id="memo" style="position:absolute;left:10px;top:10px;width:300px;height:100px">abcdef</textarea>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/html; charset=utf-8")
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	sink := &liveSessionSink{}
	ctl, initial := newLiveTestController(t, srv, sink)
	waitForCondition(t, 3*time.Second, "select-all fixture load", func() bool {
		out := ctl.syncResult()
		return len(out.Tabs) == 1 && !out.Tabs[0].Loading
	})
	tabID := initial.ActiveTabID
	ctl.mu.Lock()
	tab := ctl.tabs[tabID]
	var cdpSessionID string
	if tab != nil {
		cdpSessionID = tab.cdpSessionID
	}
	ctl.mu.Unlock()
	if cdpSessionID == "" {
		t.Fatal("active tab cdp session missing")
	}
	evalInputTestPage(t, ctl, cdpSessionID, `(function(){var el=document.getElementById('memo');el.focus();el.setSelectionRange(0,0);return true})()`)
	modifier := 2
	shortcutName := "ctrl+a"
	if runtime.GOOS == "darwin" {
		modifier = 4
		shortcutName = "meta+a"
	}
	epoch := ctl.frameGate.Epoch()
	for _, action := range []string{"down", "up"} {
		if err := ctl.handleInput(browserproto.InputPayload{InputType: "key", TabID: tabID, Epoch: epoch, Action: action, Key: "a", Code: "KeyA", KeyCode: 65, Modifiers: modifier}); err != nil {
			t.Fatalf("%s %s: %v", shortcutName, action, err)
		}
	}
	waitInputTestValue(t, ctl, cdpSessionID,
		"(function(){var el=document.getElementById('memo');return el.selectionStart+':'+el.selectionEnd+':'+el.value})()",
		"0:6:abcdef", "select-all shortcut selection")
}
