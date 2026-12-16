package browserworker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mooncell/console/internal/browserproto"
	"mooncell/console/internal/remotebrowser"
)

func TestLaunchArgsGuardrails(t *testing.T) {
	args, err := BuildChromiumArgs("/var/lib/mooncell-browser/oa/s1", browserproto.Viewport{Width: 1366, Height: 768})
	if err != nil {
		t.Fatalf("BuildChromiumArgs: %v", err)
	}
	if err := ValidateLaunchArgs(args); err != nil {
		t.Fatalf("ValidateLaunchArgs(default): %v", err)
	}

	// Ensure forbidden flags are always rejected (§3.3).
	for _, forbidden := range []string{
		"--no-sandbox",
		"--disable-setuid-sandbox",
		"--remote-debugging-port=9222",
		"--ignore-certificate-errors",
		"--password-store=basic",
	} {
		bad := append(append([]string{}, args...), forbidden)
		if err := ValidateLaunchArgs(bad); err == nil {
			t.Fatalf("expected forbidden arg %q to be rejected", forbidden)
		}
	}
}

func TestPipeCDPClientSplitCoalescedEventsAndEOFWakeup(t *testing.T) {
	cmdR, cmdW := io.Pipe()
	evtR, evtW := io.Pipe()
	defer cmdR.Close()

	events := make(chan CDPEvent, 8)
	client := NewPipeCDPClient(cmdW, evtR, 4096, func(ev CDPEvent) {
		events <- ev
	})
	defer client.Close()

	// Fake Chromium server reading fd 3 and responding on fd 4 with split + coalesced packets.
	go func() {
		buf := make([]byte, 4096)
		var acc []byte
		for {
			n, err := cmdR.Read(buf)
			if err != nil {
				return
			}
			acc = append(acc, buf[:n]...)
			for {
				idx := -1
				for i, b := range acc {
					if b == 0 {
						idx = i
						break
					}
				}
				if idx < 0 {
					break
				}
				msg := acc[:idx]
				acc = acc[idx+1:]
				var req struct {
					ID     int64  `json:"id"`
					Method string `json:"method"`
				}
				_ = json.Unmarshal(msg, &req)
				switch req.Method {
				case "Browser.getVersion":
					// Send an event + split response coalesced across writes.
					part1 := []byte(`{"method":"Target.targetCreated","params":{"targetInfo":{"targetId":"t1"}}}` + "\x00" + `{"id":1,"res`)
					part2 := []byte(`ult":{"product":"Chrome/148.0"}}` + "\x00")
					_, _ = evtW.Write(part1)
					_, _ = evtW.Write(part2)
				case "HangForever":
					// Simulate Chromium process exit closing both pipe endpoints -> wakes all blocked callers.
					_ = evtW.Close()
					_ = cmdR.Close()
					return
				}
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	res, err := client.Call(ctx, "", "Browser.getVersion", nil)
	if err != nil {
		t.Fatalf("Call(Browser.getVersion): %v", err)
	}
	if !strings.Contains(string(res), "Chrome/148.0") {
		t.Fatalf("unexpected version result: %s", string(res))
	}

	select {
	case ev := <-events:
		if ev.Method != "Target.targetCreated" {
			t.Fatalf("unexpected event method: %s", ev.Method)
		}
	case <-time.After(time.Second):
		t.Fatal("expected CDP event")
	}

	// Verify EOF wakes all concurrent blocked callers immediately (§3.3).
	var wg sync.WaitGroup
	wg.Add(2)
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			defer wg.Done()
			_, err := client.Call(ctx, "", "HangForever", nil)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err == nil {
			t.Fatal("expected error after EOF")
		}
	}
}

func TestPipeCDPClientRejectsOversizedMessage(t *testing.T) {
	_, cmdW := io.Pipe()
	evtR, evtW := io.Pipe()
	client := NewPipeCDPClient(cmdW, evtR, 64, nil)
	defer client.Close()

	go func() {
		_, _ = evtW.Write([]byte(`{"method":"Big","params":"` + strings.Repeat("x", 128) + `"}` + "\x00"))
	}()

	select {
	case <-client.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("expected oversized CDP message to fail closed")
	}
}

func TestFrameGateBoundedDropAndEpochFence(t *testing.T) {
	g := NewFrameGate()

	// First frame goes in-flight immediately.
	f1, ok := g.Enqueue("t1", 1, browserproto.CodecJPEG, 800, 600, []byte{1})
	if !ok || f1.Header.Seq != 1 || f1.Header.Epoch != 1 {
		t.Fatalf("unexpected f1: ok=%v hdr=%+v", ok, f1)
	}
	// Second frame becomes latest candidate.
	if f2, ok := g.Enqueue("t1", 1, browserproto.CodecJPEG, 800, 600, []byte{2}); ok || f2 != nil {
		t.Fatal("expected second frame to wait as candidate")
	}
	// Third frame overwrites candidate -> 1 dropped frame.
	if f3, ok := g.Enqueue("t1", 1, browserproto.CodecJPEG, 800, 600, []byte{3}); ok || f3 != nil {
		t.Fatal("expected third frame to replace candidate")
	}
	if m := g.Metrics(); m.DroppedFrames != 1 || m.UnackedFrames != 1 {
		t.Fatalf("unexpected metrics: %+v", m)
	}

	// Wrong tab or sequence must not release the bounded in-flight slot.
	if next, ok := g.Ack("wrong-tab", 1, 1); ok || next != nil {
		t.Fatal("frameAck with wrong tab must be ignored")
	}
	// Ack for f1 must dispatch f3 (not f2).
	next, ok := g.Ack("t1", 1, 1)
	if !ok || next.Header.Seq != 3 || next.Payload[0] != 3 {
		t.Fatalf("expected candidate f3 on ack, got ok=%v next=%+v", ok, next)
	}

	// AdvanceEpoch flushes state; stale ack for epoch 1 is ignored.
	ep := g.AdvanceEpoch()
	if ep != 2 {
		t.Fatalf("expected epoch 2, got %d", ep)
	}
	if next, ok := g.Ack("t1", 1, 3); ok || next != nil {
		t.Fatal("stale epoch ack must be ignored")
	}
}

func TestLaunchChromiumValidatesPathsAndSessionID(t *testing.T) {
	vp := browserproto.Viewport{Width: 800, Height: 600}
	if _, err := LaunchChromium(context.Background(), "relative/chrome", t.TempDir(), "ws_valid", vp, nil); err == nil {
		t.Fatal("expected relative browser path to be rejected")
	}
	if _, err := LaunchChromium(context.Background(), "/bin/sh", "relative-work", "ws_valid", vp, nil); err == nil {
		t.Fatal("expected relative work dir to be rejected")
	}
	for _, badID := range []string{"", "../escape", "a/b", "a\x00b", "-leading-dash"} {
		if _, err := LaunchChromium(context.Background(), "/bin/sh", t.TempDir(), badID, vp, nil); err == nil {
			t.Fatalf("expected session id %q to be rejected", badID)
		}
	}
}

func TestResidualSessionDirsIgnoresCheckArtifacts(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"ws_abc", "check-probe-a", "check-artifacts", "unrelated"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ResidualSessionDirs(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("expected exactly two session residue candidates, got %v", got)
	}
	for _, p := range got {
		if filepath.Base(p) == "check-artifacts" || filepath.Base(p) == "unrelated" {
			t.Fatalf("unexpected residual path %s", p)
		}
	}
}

func TestPendingScreencastFrameIsDroppedAfterTabSwitch(t *testing.T) {
	ctl := &sessionController{
		activeTabID: "t2",
		frameGate:   NewFrameGate(),
	}
	ctl.pendingFrame = &pendingScreencastFrame{tabID: "t1", codec: browserproto.CodecJPEG, width: 10, height: 10, payload: []byte{1}}
	ctl.flushPendingFrame()
	if m := ctl.frameGate.Metrics(); m.SentFrames != 0 {
		t.Fatalf("stale pending frame reached FrameGate: %+v", m)
	}
}

func TestSanitizeWorkerErrorRedactsHostPathsAndCDPMethods(t *testing.T) {
	loaded := &LoadedConfig{
		Worker: WorkerConfig{BrowserBin: "/opt/browser/chromium", WorkDir: "/var/lib/mooncell-browser/oa"},
		Site:   &remotebrowser.CompiledSite{Policy: remotebrowser.SitePolicy{Socket: "/run/mooncell/oa.sock"}},
	}
	err := fmt.Errorf("启动失败: open /opt/browser/chromium; next /tmp/private-state; Page.navigate invalid --user-data-dir=/tmp/private-state")
	out := sanitizeWorkerError(err, loaded)
	for _, forbidden := range []string{"/opt/browser", "/tmp/private-state", "Page.navigate", "--user-data-dir"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("sanitized error leaks %q: %q", forbidden, out)
		}
	}
	originErr := fmt.Errorf("导航来源 http://oa.example.test/abc 不在允许范围内")
	if got := sanitizeWorkerError(originErr, loaded); !strings.Contains(got, "http://oa.example.test/abc") {
		t.Fatalf("sanitizer must not destroy validation origin context: %q", got)
	}
}

func TestWorkerContinueRequiresCurrentEpoch(t *testing.T) {
	site, err := remotebrowser.CompileSite(remotebrowser.SitePolicy{
		ID:                "oa",
		Name:              "测试站点",
		HomeURL:           "https://oa.example.invalid/",
		NavigationOrigins: []string{"https://oa.example.invalid"},
		Socket:            "/tmp/oa-test.sock",
		WorkerUser:        "mooncell-browser-oa",
	})
	if err != nil {
		t.Fatalf("CompileSite: %v", err)
	}
	srv := &Server{
		loaded:   &LoadedConfig{Site: site},
		sessions: make(map[string]*workerSession),
	}
	sc := newServerConn(srv, nil)
	ctl := &sessionController{
		frameGate: NewFrameGate(),
		leaseTTL:  time.Minute,
	}
	srv.sessions["ws_continue"] = &workerSession{id: "ws_continue", ctl: ctl, owner: sc}

	callContinue := func(requestID string, epoch uint64) browserproto.IPCEnvelope {
		t.Helper()
		payload, err := json.Marshal(browserproto.ContinuePayload{Epoch: epoch})
		if err != nil {
			t.Fatal(err)
		}
		srv.handleIPCMessage(context.Background(), sc, browserproto.IPCEnvelope{
			ProtocolVersion: browserproto.ProtocolVersion,
			RequestID:       requestID,
			Kind:            browserproto.IPCContinue,
			SiteID:          site.Policy.ID,
			PolicyDigest:    site.PolicyDigest,
			WorkerSessionID: "ws_continue",
			Payload:         payload,
		})
		select {
		case pkt := <-sc.highCh:
			var out browserproto.IPCEnvelope
			if err := browserproto.DecodeStrictJSON(pkt.body, &out); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			return out
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for continue response")
		}
		return browserproto.IPCEnvelope{}
	}

	stale := callContinue("req-stale", 2)
	if stale.Error == nil || stale.Error.Code != browserproto.CodeStaleEpoch {
		t.Fatalf("stale epoch response: %+v", stale)
	}
	if !ctl.leaseExpiresAt.IsZero() {
		t.Fatal("stale continue must not renew worker lease")
	}
	ok := callContinue("req-current", 1)
	if ok.Error != nil {
		t.Fatalf("current epoch rejected: %+v", ok.Error)
	}
	if ctl.leaseExpiresAt.IsZero() {
		t.Fatal("valid continue did not renew worker lease")
	}
}

func TestWorkerClipboardIPCRouteAndCapabilityError(t *testing.T) {
	site, err := remotebrowser.CompileSite(remotebrowser.SitePolicy{
		ID:                "oa",
		Name:              "测试站点",
		HomeURL:           "https://oa.example.invalid/",
		NavigationOrigins: []string{"https://oa.example.invalid"},
		Socket:            "/tmp/oa-test.sock",
		WorkerUser:        "mooncell-browser-oa",
		AllowClipboard:    false,
	})
	if err != nil {
		t.Fatalf("CompileSite: %v", err)
	}
	srv := &Server{
		loaded:   &LoadedConfig{Site: site},
		sessions: make(map[string]*workerSession),
	}
	sc := newServerConn(srv, nil)
	ctl := &sessionController{site: site, frameGate: NewFrameGate()}
	srv.sessions["ws_clipboard"] = &workerSession{id: "ws_clipboard", ctl: ctl, owner: sc}

	call := func(kind browserproto.IPCKind, payload any) browserproto.IPCEnvelope {
		t.Helper()
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		srv.handleIPCMessage(context.Background(), sc, browserproto.IPCEnvelope{
			ProtocolVersion: browserproto.ProtocolVersion,
			RequestID:       "req-" + string(kind),
			Kind:            kind,
			SiteID:          site.Policy.ID,
			PolicyDigest:    site.PolicyDigest,
			WorkerSessionID: "ws_clipboard",
			Payload:         raw,
		})
		select {
		case pkt := <-sc.highCh:
			var out browserproto.IPCEnvelope
			if err := browserproto.DecodeStrictJSON(pkt.body, &out); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			return out
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for clipboard IPC response")
		}
		return browserproto.IPCEnvelope{}
	}

	copyRes := call(browserproto.IPCCopy, browserproto.ClipboardCopyPayload{TabID: "t1", Epoch: 1})
	if copyRes.Error == nil || copyRes.Error.Code != browserproto.CodeCapabilityDisabled {
		t.Fatalf("copy capability response: %+v", copyRes)
	}
	pasteRes := call(browserproto.IPCPaste, browserproto.ClipboardPastePayload{TabID: "t1", Epoch: 1, Text: "x"})
	if pasteRes.Error == nil || pasteRes.Error.Code != browserproto.CodeCapabilityDisabled {
		t.Fatalf("paste capability response: %+v", pasteRes)
	}

	srv.handleIPCMessage(context.Background(), sc, browserproto.IPCEnvelope{
		ProtocolVersion: browserproto.ProtocolVersion,
		RequestID:       "req-bad-paste",
		Kind:            browserproto.IPCPaste,
		SiteID:          site.Policy.ID,
		PolicyDigest:    site.PolicyDigest,
		WorkerSessionID: "ws_clipboard",
		Payload:         json.RawMessage(`{"tabId":1}`),
	})
	select {
	case pkt := <-sc.highCh:
		var out browserproto.IPCEnvelope
		if err := browserproto.DecodeStrictJSON(pkt.body, &out); err != nil {
			t.Fatalf("decode malformed response: %v", err)
		}
		if out.Error == nil || out.Error.Code != browserproto.CodeInvalidRequest {
			t.Fatalf("malformed paste response: %+v", out)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for malformed paste response")
	}
}

func TestLowPriorityFrameOverflowDoesNotCloseServerConnAndIMECap(t *testing.T) {
	sc := newServerConn(&Server{}, nil)
	for i := 0; i < 32; i++ {
		sc.enqueue([]byte{byte(i)}, false)
	}
	if sc.isClosed() {
		t.Fatal("low-priority frame bursts must drop frames, never close the shared management connection")
	}

	ctl := &sessionController{
		tabs:        map[string]*sessionTab{"t1": {id: "t1", cdpSessionID: "s1"}},
		activeTabID: "t1",
		frameGate:   NewFrameGate(),
	}
	if err := ctl.handleInput(browserproto.InputPayload{
		InputType: "ime", TabID: "t1", Epoch: 1, Text: strings.Repeat("a", maxIMECommitBytes+1),
	}); err == nil {
		t.Fatal("oversized IME commit must be rejected")
	}
	if err := ctl.handleInput(browserproto.InputPayload{
		InputType: "ime", TabID: "t1", Epoch: 1, Text: "line1\nline2",
	}); err == nil {
		t.Fatal("multiline IME commit must be rejected so clipboard policy cannot be bypassed")
	}
}

func TestFrameGateRecoversDroppedStaticAndMovingFrames(t *testing.T) {
	g := NewFrameGate()
	first, _ := g.Enqueue("x", 1, browserproto.CodecJPEG, 800, 600, []byte{1})
	if g.retryExpired(time.Now()) != nil {
		t.Fatal("premature resend")
	}
	second := g.retryExpired(time.Now().Add(5 * time.Second))
	if second == nil || first.Header.Seq == second.Header.Seq {
		t.Fatal("static frame not recovered")
	}
	g.Ack("x", 1, first.Header.Seq)
	if _, sent := g.Enqueue("x", 1, browserproto.CodecJPEG, 800, 600, []byte{2}); sent {
		t.Fatal("late ack released new frame")
	}
	if next := g.retryExpired(time.Now().Add(10 * time.Second)); next == nil || next.Payload[0] != 2 {
		t.Fatal("latest candidate lost")
	}
	g.AdvanceEpoch()
	if _, sent := g.Enqueue("x", 1, browserproto.CodecJPEG, 800, 600, []byte{3}); sent || g.retryExpired(time.Now().Add(time.Hour)) != nil {
		t.Fatal("stale epoch escaped")
	}
}
