package browserworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"mooncell/console/internal/browserproto"
	"mooncell/console/internal/remotebrowser"
)

// These are opt-in live Chromium integration tests. They never download a browser;
// set MOONCELL_TEST_BROWSER_BIN to a local Chromium/headless-shell executable.
func liveTestBrowserBin(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("MOONCELL_TEST_BROWSER_BIN")
	if bin == "" {
		t.Skip("set MOONCELL_TEST_BROWSER_BIN to run live Chromium integration tests")
	}
	return bin
}

type liveSessionSink struct {
	mu     sync.Mutex
	events []browserproto.ServerEvent
	frames [][]byte
	ended  string
}

func (s *liveSessionSink) SendSessionEvent(_ string, ev browserproto.ServerEvent) {
	s.mu.Lock()
	s.events = append(s.events, ev)
	s.mu.Unlock()
}

func (s *liveSessionSink) SendSessionFrame(_ string, frame []byte) {
	s.mu.Lock()
	s.frames = append(s.frames, append([]byte(nil), frame...))
	s.mu.Unlock()
}

func (s *liveSessionSink) SessionEnded(_, reason string) {
	s.mu.Lock()
	s.ended = reason
	s.mu.Unlock()
}

func (s *liveSessionSink) snapshot() (int, int, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.events), len(s.frames), s.ended
}

func (s *liveSessionSink) noticeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, ev := range s.events {
		if ev.Type == browserproto.EvtNotice {
			count++
		}
	}
	return count
}

func (s *liveSessionSink) noticeContains(text string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ev := range s.events {
		if ev.Type == browserproto.EvtNotice && strings.Contains(ev.Text, text) {
			return true
		}
	}
	return false
}

func (s *liveSessionSink) dialogs() []browserproto.DialogInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]browserproto.DialogInfo, 0)
	for _, ev := range s.events {
		if ev.Type == browserproto.EvtDialog && ev.Dialog != nil {
			out = append(out, *ev.Dialog)
		}
	}
	return out
}

func (s *liveSessionSink) frameCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.frames)
}

func (s *liveSessionSink) frameAt(index int) (browserproto.FrameHeader, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if index < 0 || index >= len(s.frames) {
		return browserproto.FrameHeader{}, fmt.Errorf("frame index %d out of range", index)
	}
	hdr, _, err := browserproto.DecodeBinaryFrame(s.frames[index])
	return hdr, err
}

func newLiveTestController(t *testing.T, home *httptest.Server, sink SessionEventSink) (*sessionController, browserproto.OpenSessionResultPayload) {
	return newLiveTestControllerWithOrigins(t, home, sink, []string{home.URL}, []string{home.URL})
}

func newLiveTestControllerWithOrigins(t *testing.T, home *httptest.Server, sink SessionEventSink, navigationOrigins, resourceOrigins []string) (*sessionController, browserproto.OpenSessionResultPayload) {
	return newLiveTestControllerWithOriginsAndClipboard(t, home, sink, navigationOrigins, resourceOrigins, false)
}

func newLiveTestControllerWithOriginsAndClipboard(t *testing.T, home *httptest.Server, sink SessionEventSink, navigationOrigins, resourceOrigins []string, allowClipboard bool) (*sessionController, browserproto.OpenSessionResultPayload) {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	cat, err := remotebrowser.CompileSites([]remotebrowser.SitePolicy{{
		ID:                "oa",
		Name:              "OA",
		HomeURL:           home.URL + "/",
		NavigationOrigins: navigationOrigins,
		ResourceOrigins:   resourceOrigins,
		Socket:            "/tmp/mooncell-live-test.sock",
		WorkerUser:        u.Username,
		AllowClipboard:    allowClipboard,
	}})
	if err != nil {
		t.Fatal(err)
	}
	site, ok := cat.Get("oa")
	if !ok {
		t.Fatal("compiled test site missing")
	}
	loaded := &LoadedConfig{
		Worker: WorkerConfig{
			SiteID:      "oa",
			ConsoleUser: u.Username,
			BrowserBin:  liveTestBrowserBin(t),
			WorkDir:     t.TempDir(),
		},
		Site: site,
	}
	ctl, result, err := newSessionController(context.Background(), loaded, browserproto.OpenSessionPayload{
		WorkerSessionID: "live" + fmt.Sprintf("%d", time.Now().UnixNano()%1000000),
		Viewport:        browserproto.Viewport{Width: 960, Height: 540},
		MaxTabs:         3,
		LeaseTTLSeconds: 120,
	}, sink)
	if err != nil {
		t.Fatalf("newSessionController: %v", err)
	}
	t.Cleanup(func() { _ = ctl.Close("test cleanup") })
	return ctl, result
}

func TestSessionControllerLivePopupLifecycle(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/new":
			fmt.Fprint(w, "<title>新标签</title>new")
		default:
			fmt.Fprint(w, `<html><title>主页</title><a style="position:absolute;left:10px;top:10px;width:200px;height:30px;display:block" href="/new" target="_blank">new</a>`)
		}
	}))
	defer srv.Close()

	sink := &liveSessionSink{}
	ctl, initial := newLiveTestController(t, srv, sink)
	waitForCondition(t, 3*time.Second, "initial page load", func() bool {
		out := ctl.syncResult()
		return len(out.Tabs) == 1 && !out.Tabs[0].Loading && out.Tabs[0].Title == "主页"
	})

	epoch := ctl.frameGate.Epoch()
	tabID := initial.ActiveTabID
	for _, action := range []string{"down", "up"} {
		buttons := 0
		if action == "down" {
			buttons = 1
		}
		if err := ctl.handleInput(browserproto.InputPayload{
			InputType: "pointer", TabID: tabID, Epoch: epoch, Action: action,
			X: 20, Y: 20, Button: 0, Buttons: buttons, ClickCount: 1,
		}); err != nil {
			t.Fatalf("click %s: %v", action, err)
		}
	}

	var popupID string
	waitForCondition(t, 3*time.Second, "popup attach and activation", func() bool {
		out := ctl.syncResult()
		if len(out.Tabs) != 2 || out.ActiveTabID == "" || out.ActiveTabID == tabID {
			return false
		}
		for _, tab := range out.Tabs {
			if tab.TabID == out.ActiveTabID {
				popupID = tab.TabID
				return tab.DisplayURL == srv.URL+"/new" && tab.Title == "新标签" && !tab.Loading
			}
		}
		return false
	})

	if err := ctl.handleTab(browserproto.TabControlPayload{Action: "close", TabID: popupID, Epoch: ctl.frameGate.Epoch()}); err != nil {
		t.Fatalf("close popup: %v", err)
	}
	waitForCondition(t, 3*time.Second, "popup close and fallback activation", func() bool {
		out := ctl.syncResult()
		return len(out.Tabs) == 1 && out.Tabs[0].TabID == tabID && out.ActiveTabID == tabID
	})

	_, frameCount, ended := sink.snapshot()
	if frameCount == 0 {
		t.Fatal("expected at least one screencast frame")
	}
	if ended != "" {
		t.Fatalf("session ended unexpectedly: %s", ended)
	}
	sink.mu.Lock()
	frame := append([]byte(nil), sink.frames[len(sink.frames)-1]...)
	sink.mu.Unlock()
	hdr, payload, err := browserproto.DecodeBinaryFrame(frame)
	if err != nil {
		t.Fatalf("decode latest frame: %v", err)
	}
	if hdr.Codec != browserproto.CodecJPEG || len(payload) == 0 || hdr.Width <= 0 || hdr.Height <= 0 {
		t.Fatalf("invalid latest frame header/payload: %+v len=%d", hdr, len(payload))
	}
}

func waitForCondition(t *testing.T, timeout time.Duration, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestSessionControllerLiveOriginGuard(t *testing.T) {
	var evilHitsMu sync.Mutex
	evilHits := 0
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHitsMu.Lock()
		evilHits++
		evilHitsMu.Unlock()
		fmt.Fprint(w, "<title>evil</title>evil")
	}))
	defer evil.Close()
	hits := func() int {
		evilHitsMu.Lock()
		defer evilHitsMu.Unlock()
		return evilHits
	}

	var allowed *httptest.Server
	allowed = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redir-evil":
			http.Redirect(w, r, evil.URL+"/landing", http.StatusFound)
		case "/framed":
			fmt.Fprintf(w, `<html><title> framed </title><iframe src=%q></iframe>`, evil.URL+"/frame")
		default:
			fmt.Fprintf(w, `<html><title>主页</title><a style="position:absolute;left:10px;top:10px;width:300px;height:30px;display:block" href=%q>evil</a>`, evil.URL+"/clicked")
		}
	}))
	defer allowed.Close()

	sink := &liveSessionSink{}
	ctl, initial := newLiveTestController(t, allowed, sink)
	waitForCondition(t, 3*time.Second, "origin test initial load", func() bool {
		out := ctl.syncResult()
		return len(out.Tabs) == 1 && !out.Tabs[0].Loading
	})
	click := func(x, y float64) {
		t.Helper()
		epoch := ctl.frameGate.Epoch()
		for _, action := range []string{"down", "up"} {
			buttons := 0
			if action == "down" {
				buttons = 1
			}
			if err := ctl.handleInput(browserproto.InputPayload{
				InputType: "pointer", TabID: initial.ActiveTabID, Epoch: epoch, Action: action,
				X: x, Y: y, Button: 0, Buttons: buttons, ClickCount: 1,
			}); err != nil {
				t.Fatalf("click: %v", err)
			}
		}
	}

	beforeNotices := sink.noticeCount()
	click(20, 20)
	waitForCondition(t, 2*time.Second, "cross-origin click notice", func() bool {
		return sink.noticeCount() > beforeNotices
	})
	if got := hits(); got != 0 {
		t.Fatalf("cross-origin navigation reached evil server %d times", got)
	}
	out := ctl.syncResult()
	if len(out.Tabs) == 0 {
		sink.mu.Lock()
		t.Fatalf("tab disappeared after blocked navigation; events=%+v", sink.events)
	}
	if strings.Contains(out.Tabs[0].DisplayURL, "clicked") {
		t.Fatalf("cross-origin navigation committed in address state: %+v", out.Tabs[0])
	}

	beforeNotices = sink.noticeCount()
	if err := ctl.handleNavigate(browserproto.NavigatePayload{TabID: initial.ActiveTabID, Epoch: ctl.frameGate.Epoch(), Action: "go", URL: allowed.URL + "/redir-evil"}); err != nil {
		t.Fatalf("navigate redirect start: %v", err)
	}
	waitForCondition(t, 2*time.Second, "redirect block notice", func() bool {
		return sink.noticeCount() > beforeNotices
	})
	time.Sleep(150 * time.Millisecond)
	if got := hits(); got != 0 {
		t.Fatalf("cross-origin redirect reached evil server %d times", got)
	}

	beforeNotices = sink.noticeCount()
	if err := ctl.handleNavigate(browserproto.NavigatePayload{TabID: initial.ActiveTabID, Epoch: ctl.frameGate.Epoch(), Action: "go", URL: allowed.URL + "/framed"}); err != nil {
		t.Fatalf("navigate framed page: %v", err)
	}
	waitForCondition(t, 2*time.Second, "subframe block notice", func() bool {
		return sink.noticeCount() > beforeNotices
	})
	if got := hits(); got != 0 {
		t.Fatalf("cross-origin subframe reached evil server %d times", got)
	}
}

func TestSessionControllerLiveResourceOnlySubframe(t *testing.T) {
	var resourceHitsMu sync.Mutex
	resourceHits := 0
	resource := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resourceHitsMu.Lock()
		resourceHits++
		resourceHitsMu.Unlock()
		fmt.Fprint(w, "<title>资源子框架</title>resource")
	}))
	defer resource.Close()
	resourceHitsCount := func() int {
		resourceHitsMu.Lock()
		defer resourceHitsMu.Unlock()
		return resourceHits
	}

	allowed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/framed-resource" {
			fmt.Fprintf(w, `<html><title>主页</title><iframe src=%q></iframe>
 <iframe srcdoc="<p>local</p>"></iframe>
 <script>
 const frame=document.createElement('iframe');
 frame.src=URL.createObjectURL(new Blob(['<p>blob</p>'], {type:'text/html'}));
 document.body.appendChild(frame);
 </script>`, resource.URL+"/frame")
			return
		}
		fmt.Fprint(w, `<html><title>主页</title>home`)
	}))
	defer allowed.Close()

	sink := &liveSessionSink{}
	ctl, initial := newLiveTestControllerWithOrigins(t, allowed, sink, []string{allowed.URL}, []string{allowed.URL, resource.URL})
	waitForCondition(t, 3*time.Second, "resource test initial load", func() bool {
		out := ctl.syncResult()
		return len(out.Tabs) == 1 && !out.Tabs[0].Loading
	})
	if err := ctl.handleNavigate(browserproto.NavigatePayload{TabID: initial.ActiveTabID, Epoch: ctl.frameGate.Epoch(), Action: "go", URL: resource.URL + "/frame"}); err == nil {
		t.Fatal("resource-only origin must be rejected as top-level navigation")
	}
	if err := ctl.handleNavigate(browserproto.NavigatePayload{TabID: initial.ActiveTabID, Epoch: ctl.frameGate.Epoch(), Action: "go", URL: allowed.URL + "/framed-resource"}); err != nil {
		t.Fatalf("navigate framed resource page: %v", err)
	}
	waitForCondition(t, 2*time.Second, "resource-only subframe load", func() bool {
		ctl.mu.Lock()
		defer ctl.mu.Unlock()
		tab := ctl.tabs[initial.ActiveTabID]
		return resourceHitsCount() > 0 && tab != nil && len(tab.childFrames) >= 3 && !tab.loading
	})
}

func TestSessionControllerLiveAuthRequiredCancelled(t *testing.T) {
	var challengeMu sync.Mutex
	challenges := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/secure" {
			if r.Header.Get("Authorization") == "" {
				challengeMu.Lock()
				challenges++
				challengeMu.Unlock()
				w.Header().Set("WWW-Authenticate", `Basic realm="oa-test"`)
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(w, "<title>需要认证</title>auth required")
				return
			}
			fmt.Fprint(w, "<title>认证通过</title>secret")
			return
		}
		fmt.Fprint(w, `<html><title>主页</title>home`)
	}))
	defer srv.Close()

	sink := &liveSessionSink{}
	ctl, initial := newLiveTestController(t, srv, sink)
	waitForCondition(t, 3*time.Second, "auth test initial load", func() bool {
		out := ctl.syncResult()
		return len(out.Tabs) == 1 && !out.Tabs[0].Loading
	})
	before := sink.noticeCount()
	if err := ctl.handleNavigate(browserproto.NavigatePayload{TabID: initial.ActiveTabID, Epoch: ctl.frameGate.Epoch(), Action: "go", URL: srv.URL + "/secure"}); err != nil {
		t.Fatalf("navigate secure page: %v", err)
	}
	waitForCondition(t, 3*time.Second, "auth cancellation notice", func() bool {
		return sink.noticeCount() > before
	})
	// The browser must not hang on the challenge. A subsequent allowed navigation remains usable.
	if err := ctl.handleNavigate(browserproto.NavigatePayload{TabID: initial.ActiveTabID, Epoch: ctl.frameGate.Epoch(), Action: "go", URL: srv.URL + "/"}); err != nil {
		t.Fatalf("navigate after cancelled auth: %v", err)
	}
	challengeMu.Lock()
	got := challenges
	challengeMu.Unlock()
	if got == 0 {
		t.Fatal("test server did not issue any HTTP Basic challenge")
	}
}

func TestSessionControllerLiveDialogAndPrint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><title>对话框页</title>
<button style="position:absolute;left:10px;top:10px;width:160px;height:30px" onclick="alert('远端提醒')">alert</button>
<button style="position:absolute;left:10px;top:50px;width:160px;height:30px" onclick="window.promptResult=prompt('输入审批意见','默认')">prompt</button>
<button style="position:absolute;left:10px;top:90px;width:160px;height:30px" onclick="window.print()">print</button>`)
	}))
	defer srv.Close()

	sink := &liveSessionSink{}
	ctl, initial := newLiveTestController(t, srv, sink)
	waitForCondition(t, 3*time.Second, "dialog test initial load", func() bool {
		out := ctl.syncResult()
		return len(out.Tabs) == 1 && !out.Tabs[0].Loading
	})
	clickAsync := func(x, y float64) <-chan error {
		done := make(chan error, 1)
		go func() {
			epoch := ctl.frameGate.Epoch()
			var firstErr error
			for _, action := range []string{"down", "up"} {
				buttons := 0
				if action == "down" {
					buttons = 1
				}
				if err := ctl.handleInput(browserproto.InputPayload{
					InputType: "pointer", TabID: initial.ActiveTabID, Epoch: epoch, Action: action,
					X: x, Y: y, Button: 0, Buttons: buttons, ClickCount: 1,
				}); err != nil && firstErr == nil {
					firstErr = err
				}
			}
			done <- firstErr
		}()
		return done
	}
	waitInputDone := func(done <-chan error) {
		t.Helper()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("click input: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("click input did not finish after dialog response")
		}
	}
	waitDialog := func(kind string) browserproto.DialogInfo {
		t.Helper()
		var found browserproto.DialogInfo
		waitForCondition(t, 2*time.Second, kind+" dialog event", func() bool {
			for _, d := range sink.dialogs() {
				if d.Kind == kind {
					found = d
					return true
				}
			}
			return false
		})
		return found
	}

	alertClick := clickAsync(20, 20)
	alert := waitDialog("alert")
	if alert.Message != "远端提醒" || alert.TabID != initial.ActiveTabID {
		t.Fatalf("unexpected alert dialog: %+v", alert)
	}
	if err := ctl.handleDialogResponse(browserproto.DialogResponsePayload{DialogID: alert.DialogID, TabID: alert.TabID, Accept: true}); err != nil {
		t.Fatalf("accept alert: %v", err)
	}
	waitInputDone(alertClick)

	promptClick := clickAsync(20, 60)
	prompt := waitDialog("prompt")
	if got := ctl.syncResult().Dialogs; len(got) != 1 || got[0] != prompt {
		t.Fatalf("unrestorable prompt %+v", got)
	}
	if prompt.DefaultPrompt != "默认" {
		t.Fatalf("unexpected prompt default: %+v", prompt)
	}
	if err := ctl.handleDialogResponse(browserproto.DialogResponsePayload{DialogID: prompt.DialogID, TabID: prompt.TabID, Accept: true, PromptText: "同意"}); err != nil {
		t.Fatalf("answer prompt: %v", err)
	}
	waitInputDone(promptClick)
	if got := ctl.syncResult().Dialogs; len(got) != 0 {
		t.Fatalf("stale prompts: %+v", got)
	}
	if tab := ctl.tabs[initial.ActiveTabID]; tab != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		res, err := ctl.cdp.Call(ctx, tab.cdpSessionID, "Runtime.evaluate", map[string]any{"expression": "window.promptResult", "returnByValue": true})
		cancel()
		var evalOut struct {
			Result struct {
				Value string `json:"value"`
			} `json:"result"`
		}
		if err != nil || json.Unmarshal(res, &evalOut) != nil || evalOut.Result.Value != "同意" {
			t.Fatalf("prompt result mismatch err=%v res=%s", err, string(res))
		}
	}

	printClick := clickAsync(20, 100)
	waitForCondition(t, 2*time.Second, "print unsupported notice", func() bool {
		return sink.noticeContains("window.print()")
	})
	waitInputDone(printClick)
}

func TestSessionControllerLiveInputBridge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><title>输入页</title><body style="height:2000px;margin:0"><input id="field" style="position:absolute;left:10px;top:10px;width:300px;height:30px"></body>`)
	}))
	defer srv.Close()

	sink := &liveSessionSink{}
	ctl, initial := newLiveTestController(t, srv, sink)
	waitForCondition(t, 3*time.Second, "input test initial load", func() bool {
		out := ctl.syncResult()
		return len(out.Tabs) == 1 && !out.Tabs[0].Loading
	})
	tabID := initial.ActiveTabID
	send := func(p browserproto.InputPayload) {
		t.Helper()
		p.TabID = tabID
		p.Epoch = ctl.frameGate.Epoch()
		if err := ctl.handleInput(p); err != nil {
			t.Fatalf("input %s/%s: %v", p.InputType, p.Action, err)
		}
	}
	for _, action := range []string{"down", "up"} {
		buttons := 0
		if action == "down" {
			buttons = 1
		}
		send(browserproto.InputPayload{InputType: "pointer", Action: action, X: 20, Y: 20, Button: 0, Buttons: buttons, ClickCount: 1})
	}
	send(browserproto.InputPayload{InputType: "key", Action: "down", Key: "a", Code: "KeyA", KeyCode: 65, Text: "a"})
	send(browserproto.InputPayload{InputType: "key", Action: "up", Key: "a", Code: "KeyA", KeyCode: 65})
	send(browserproto.InputPayload{InputType: "ime", Text: "中文"})
	send(browserproto.InputPayload{InputType: "wheel", X: 100, Y: 100, DeltaY: 320})

	var evalOut struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	waitForCondition(t, 2*time.Second, "field value and scroll", func() bool {
		tab := ctl.tabs[tabID]
		if tab == nil {
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		res, err := ctl.cdp.Call(ctx, tab.cdpSessionID, "Runtime.evaluate", map[string]any{"expression": "document.getElementById('field').value+'|'+Math.round(window.scrollY)", "returnByValue": true})
		cancel()
		if err != nil || json.Unmarshal(res, &evalOut) != nil {
			return false
		}
		parts := strings.Split(evalOut.Result.Value, "|")
		if len(parts) != 2 || parts[0] != "a中文" {
			return false
		}
		scrollY, err := strconv.Atoi(parts[1])
		return err == nil && scrollY >= 300
	})
}

func TestSessionControllerLiveScreencastBackpressureAndResize(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><title>画面页</title><body><div id="box" style="width:200px;height:100px;background:red">frame</div></body>`)
	}))
	defer srv.Close()

	sink := &liveSessionSink{}
	ctl, initial := newLiveTestController(t, srv, sink)
	waitForCondition(t, 3*time.Second, "screencast initial frame", func() bool {
		return sink.frameCount() >= 1
	})
	mutate := func(expr string) {
		t.Helper()
		tab := ctl.tabs[initial.ActiveTabID]
		if tab == nil {
			t.Fatal("active tab missing")
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, err := ctl.cdp.Call(ctx, tab.cdpSessionID, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true})
		cancel()
		if err != nil {
			t.Fatalf("mutate page: %v", err)
		}
	}
	ackIndex := func(index int) {
		t.Helper()
		hdr, err := sink.frameAt(index)
		if err != nil {
			t.Fatal(err)
		}
		ctl.handleFrameAck(browserproto.FrameAckPayload{TabID: hdr.TabID, Epoch: hdr.Epoch, Seq: hdr.Seq})
	}

	mutate("document.getElementById('box').style.background='blue'")
	ackIndex(0)
	waitForCondition(t, 2*time.Second, "second frame after ack", func() bool {
		return sink.frameCount() >= 2
	})
	// Further visual changes must not overrun the one-in-flight client budget.
	mutate("document.getElementById('box').style.background='green'")
	mutate("document.getElementById('box').style.background='yellow'")
	time.Sleep(250 * time.Millisecond)
	if got := sink.frameCount(); got != 2 {
		t.Fatalf("frame gate released too many frames without client ack: got %d", got)
	}
	ackIndex(1)
	waitForCondition(t, 2*time.Second, "third frame after backlog ack", func() bool {
		return sink.frameCount() >= 3
	})

	// An explicit resume while already unpaused is the reconnect/keyframe operation:
	// it must discard stale in-flight state and produce a fresh frame even for static pages.
	resumeCount := sink.frameCount()
	if err := ctl.handleTab(browserproto.TabControlPayload{Action: "resumeStream"}); err != nil {
		t.Fatalf("unpaused resume/keyframe: %v", err)
	}
	waitForCondition(t, 2*time.Second, "fresh keyframe after unpaused resume", func() bool {
		return sink.frameCount() > resumeCount
	})

	if err := ctl.handleTab(browserproto.TabControlPayload{Action: "pauseStream"}); err != nil {
		t.Fatalf("pause stream: %v", err)
	}
	pausedCount := sink.frameCount()
	mutate("document.getElementById('box').style.background='black'")
	time.Sleep(200 * time.Millisecond)
	if got := sink.frameCount(); got != pausedCount {
		t.Fatalf("frames continued while stream paused: before=%d after=%d", pausedCount, got)
	}
	if err := ctl.handleTab(browserproto.TabControlPayload{Action: "resumeStream"}); err != nil {
		t.Fatalf("resume stream: %v", err)
	}
	waitForCondition(t, 2*time.Second, "fresh frame after stream resume", func() bool {
		return sink.frameCount() > pausedCount
	})

	resizeCount := sink.frameCount()
	if err := ctl.handleResize(browserproto.ResizePayload{Epoch: ctl.frameGate.Epoch(), Viewport: browserproto.Viewport{Width: 640, Height: 400}}); err != nil {
		t.Fatalf("resize: %v", err)
	}
	waitForCondition(t, 2*time.Second, "fresh frame after resize", func() bool {
		return sink.frameCount() > resizeCount
	})
	hdr, err := sink.frameAt(sink.frameCount() - 1)
	if err != nil {
		t.Fatal(err)
	}
	if hdr.Width != 640 || hdr.Height != 400 {
		t.Fatalf("unexpected post-resize frame dimensions: %+v", hdr)
	}

	// A tab that already existed before the resize must not keep the stale launch-time
	// viewport when it becomes active again (§7.2 / §7.3).
	firstTabID := initial.ActiveTabID
	if err := ctl.handleTab(browserproto.TabControlPayload{Action: "new", Epoch: ctl.frameGate.Epoch()}); err != nil {
		t.Fatalf("create pre-existing inactive tab: %v", err)
	}
	waitForCondition(t, 2*time.Second, "second tab active", func() bool {
		out := ctl.syncResult()
		return len(out.Tabs) == 2 && out.ActiveTabID != firstTabID
	})
	secondTabID := ctl.syncResult().ActiveTabID
	if err := ctl.handleTab(browserproto.TabControlPayload{Action: "activate", TabID: firstTabID, Epoch: ctl.frameGate.Epoch()}); err != nil {
		t.Fatalf("reactivate first tab before resize: %v", err)
	}
	waitForCondition(t, 2*time.Second, "first tab active before resize", func() bool {
		return ctl.syncResult().ActiveTabID == firstTabID
	})
	if err := ctl.handleResize(browserproto.ResizePayload{Epoch: ctl.frameGate.Epoch(), Viewport: browserproto.Viewport{Width: 640, Height: 400}}); err != nil {
		t.Fatalf("resize first tab before tab switch: %v", err)
	}
	if err := ctl.handleTab(browserproto.TabControlPayload{Action: "activate", TabID: secondTabID, Epoch: ctl.frameGate.Epoch()}); err != nil {
		t.Fatalf("activate pre-existing second tab after resize: %v", err)
	}
	waitForCondition(t, 3*time.Second, "resized frame on reactivated pre-existing tab", func() bool {
		hdr, err := sink.frameAt(sink.frameCount() - 1)
		return err == nil && hdr.TabID == secondTabID && hdr.Width == 640 && hdr.Height == 400
	})
}

func TestStaticFrameHighDPI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "<html>static</html>") }))
	defer srv.Close()
	sink := &liveSessionSink{}
	ctl, initial := newLiveTestController(t, srv, sink)
	ctl.setStreamPaused(true)
	if err := ctl.handleResize(browserproto.ResizePayload{Epoch: ctl.frameGate.Epoch(), Viewport: browserproto.Viewport{Width: 1728, Height: 1117, DeviceScaleFactor: 2}}); err != nil {
		t.Fatal(err)
	}
	ctl.mu.Lock()
	tab := ctl.tabs[initial.ActiveTabID]
	ctl.mu.Unlock()
	if err := ctl.captureStaticKeyframe(tab); err != nil {
		t.Fatal(err)
	}
	ctl.setStreamPaused(false)
	waitForCondition(t, 3*time.Second, "bounded HiDPI frame", func() bool {
		if sink.frameCount() == 0 {
			return false
		}
		h, err := sink.frameAt(sink.frameCount() - 1)
		return err == nil && h.Epoch == ctl.frameGate.Epoch() && h.Width <= 1920 && h.Height <= 1080 && h.Width > 1500
	})
}

func TestSessionControllerLiveManualNewTabAndLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><title>主页</title>home`)
	}))
	defer srv.Close()
	sink := &liveSessionSink{}
	ctl, _ := newLiveTestController(t, srv, sink)
	waitForCondition(t, 3*time.Second, "manual tab initial load", func() bool {
		return len(ctl.syncResult().Tabs) == 1
	})
	for _, want := range []int{2, 3} {
		if err := ctl.handleTab(browserproto.TabControlPayload{Action: "new", Epoch: ctl.frameGate.Epoch()}); err != nil {
			t.Fatalf("new tab %d: %v", want, err)
		}
		waitForCondition(t, 2*time.Second, fmt.Sprintf("manual tab count %d", want), func() bool {
			out := ctl.syncResult()
			return len(out.Tabs) == want && out.ActiveTabID == out.Tabs[len(out.Tabs)-1].TabID
		})
	}
	if err := ctl.handleTab(browserproto.TabControlPayload{Action: "new", Epoch: ctl.frameGate.Epoch()}); err == nil {
		t.Fatal("fourth tab must be rejected by maxTabs=3")
	}
}
