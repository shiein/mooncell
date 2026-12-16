package remotebrowser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"mooncell/console/internal/browserproto"
)

type streamWorkerCall struct {
	Kind    browserproto.IPCKind
	Payload json.RawMessage
}

type streamFakeWorker struct {
	mu         sync.Mutex
	events     chan WorkerEvent
	calls      []streamWorkerCall
	syncResult browserproto.OpenSessionResultPayload
	closeCalls chan string
	subscribeN int
}

func newStreamFakeWorker() *streamFakeWorker {
	return &streamFakeWorker{
		events:     make(chan WorkerEvent, 32),
		closeCalls: make(chan string, 4),
		syncResult: browserproto.OpenSessionResultPayload{
			Epoch:       2,
			ActiveTabID: "t1",
			Tabs: []browserproto.TabState{{
				TabID: "t1", Title: "办公系统", DisplayURL: "https://oa.example.invalid/", Active: true,
			}},
		},
	}
}

func (f *streamFakeWorker) ProbeSite(_ context.Context, site *CompiledSite) SiteStatus {
	return SiteStatus{SiteID: site.Policy.ID, Connected: true, Capabilities: site.Capabilities}
}
func (f *streamFakeWorker) OpenSession(context.Context, *CompiledSite, browserproto.OpenSessionPayload) (browserproto.OpenSessionResultPayload, error) {
	return f.syncResult, nil
}
func (f *streamFakeWorker) SyncSession(context.Context, *CompiledSite, string) (browserproto.OpenSessionResultPayload, error) {
	return f.syncResult, nil
}
func (f *streamFakeWorker) CallSession(_ context.Context, _ *CompiledSite, _ string, kind browserproto.IPCKind, payload any) (json.RawMessage, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	if kind == browserproto.IPCContinue {
		var p browserproto.ContinuePayload
		if err := browserproto.DecodeStrictJSON(raw, &p); err != nil {
			return nil, err
		}
		if p.Epoch != f.syncResult.Epoch {
			return nil, errors.New("输入代次已过期")
		}
	}
	f.mu.Lock()
	f.calls = append(f.calls, streamWorkerCall{Kind: kind, Payload: raw})
	f.mu.Unlock()
	return nil, nil
}
func (f *streamFakeWorker) CloseSession(_ context.Context, _ *CompiledSite, workerSessionID string) error {
	f.closeCalls <- workerSessionID
	return nil
}
func (f *streamFakeWorker) SubscribeSession(context.Context, *CompiledSite, string) (<-chan WorkerEvent, func(), error) {
	f.mu.Lock()
	f.subscribeN++
	f.mu.Unlock()
	return f.events, func() {}, nil
}
func (f *streamFakeWorker) Close() error { return nil }

func (f *streamFakeWorker) callKinds() []browserproto.IPCKind {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]browserproto.IPCKind, len(f.calls))
	for i, c := range f.calls {
		out[i] = c.Kind
	}
	return out
}

func (f *streamFakeWorker) streamControlCount(paused bool) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for _, c := range f.calls {
		if c.Kind != browserproto.IPCStreamControl {
			continue
		}
		var payload browserproto.StreamControlPayload
		if err := browserproto.DecodeStrictJSON(c.Payload, &payload); err == nil && payload.Paused == paused {
			count++
		}
	}
	return count
}

func (f *streamFakeWorker) waitForKind(t *testing.T, kind browserproto.IPCKind) streamWorkerCall {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		for _, c := range f.calls {
			if c.Kind == kind {
				f.mu.Unlock()
				return c
			}
		}
		f.mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for worker call %s; calls=%v", kind, f.callKinds())
	return streamWorkerCall{}
}

type streamTestHarness struct {
	server    *httptest.Server
	service   *Service
	worker    *streamFakeWorker
	site      *CompiledSite
	snapshot  SessionSnapshot
	wsURL     string
	principal Principal
	touchMu   sync.Mutex
	touches   []string
}

func newStreamTestHarness(t *testing.T) *streamTestHarness {
	t.Helper()
	return newStreamTestHarnessWithClipboard(t, false)
}

func newStreamTestHarnessWithClipboard(t *testing.T, allowClipboard bool) *streamTestHarness {
	t.Helper()
	db := openTestDB(t)
	policy := sampleSite()
	policy.AllowClipboard = allowClipboard
	cat, err := CompileSites([]SitePolicy{policy})
	if err != nil {
		t.Fatal(err)
	}
	site, _ := cat.Get("oa")
	worker := newStreamFakeWorker()
	h := &streamTestHarness{
		worker: worker,
		site:   site,
		principal: Principal{
			UserID: 1, Username: "admin", Role: "admin", LeaseID: "lease-stream-test",
		},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/remote-browser/sessions/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		r = WithSession(r, h.principal.UserID, h.principal.Username, h.principal.Role, h.principal.LeaseID)
		h.service.handleSessionStream(w, r)
	})
	server := httptest.NewUnstartedServer(mux)
	hostport := server.Listener.Addr().String()
	publicOrigin := "https://" + hostport
	guard, err := NewOriginGuard(publicOrigin, []string{"127.0.0.1/32", "::1/128"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.IdleTimeoutMinutes = 15
	h.service = &Service{
		db:          db,
		cfg:         cfg,
		catalog:     cat,
		originGuard: guard,
		sessions:    NewSessionManager(cfg),
		worker:      worker,
		sessionValidator: func(leaseID string) bool {
			return leaseID == h.principal.LeaseID
		},
	}
	h.service.SetTouchSession(func(leaseID string) {
		h.touchMu.Lock()
		h.touches = append(h.touches, leaseID)
		h.touchMu.Unlock()
	})
	server.Start()
	t.Cleanup(server.Close)
	h.server = server

	vp := browserproto.Viewport{Width: 800, Height: 600, DeviceScaleFactor: 1}
	snap, reused, err := h.service.sessions.Reserve(h.principal, site, "req-stream-test", vp)
	if err != nil || reused {
		t.Fatalf("Reserve: reused=%v err=%v", reused, err)
	}
	ready, ok := h.service.sessions.MarkReady(snap.ID)
	if !ok {
		t.Fatal("MarkReady failed")
	}
	h.snapshot = ready
	h.wsURL = "ws://" + hostport + "/api/remote-browser/sessions/" + ready.ID + "/stream"
	return h
}

func (h *streamTestHarness) dial(t *testing.T) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	hdr := http.Header{}
	hdr.Set("Origin", "https://"+h.server.Listener.Addr().String())
	hdr.Set("X-Forwarded-Proto", "https")
	conn, resp, err := websocket.Dial(ctx, h.wsURL, &websocket.DialOptions{
		HTTPHeader:   hdr,
		Subprotocols: []string{browserproto.WSSubprotocol},
	})
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("websocket dial failed status=%d err=%v", status, err)
	}
	if conn.Subprotocol() != browserproto.WSSubprotocol {
		t.Fatalf("unexpected subprotocol %q", conn.Subprotocol())
	}
	return conn
}

func writeWSJSON(t *testing.T, conn *websocket.Conn, v any) {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		t.Fatalf("write ws json: %v", err)
	}
}

func readWSMessage(t *testing.T, conn *websocket.Conn) (websocket.MessageType, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	typ, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read ws message: %v", err)
	}
	return typ, data
}

func readWSEvent(t *testing.T, conn *websocket.Conn) browserproto.ServerEvent {
	t.Helper()
	typ, data := readWSMessage(t, conn)
	if typ != websocket.MessageText {
		t.Fatalf("expected text event, got type=%v len=%d", typ, len(data))
	}
	var evt browserproto.ServerEvent
	if err := browserproto.DecodeStrictJSON(data, &evt); err != nil {
		t.Fatalf("invalid server event json: %v raw=%s", err, data)
	}
	return evt
}

func (h *streamTestHarness) touchCount() int {
	h.touchMu.Lock()
	defer h.touchMu.Unlock()
	return len(h.touches)
}

func waitForCondition(t *testing.T, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestSessionStreamRejectsMissingRequiredSubprotocol(t *testing.T) {
	h := newStreamTestHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	hdr := http.Header{}
	hdr.Set("Origin", "https://"+h.server.Listener.Addr().String())
	hdr.Set("X-Forwarded-Proto", "https")
	conn, resp, err := websocket.Dial(ctx, h.wsURL, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("dial without subprotocol failed before application close status=%d err=%v", status, err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	if got := conn.Subprotocol(); got != "" {
		t.Fatalf("server unexpectedly selected subprotocol %q", got)
	}
	readCtx, readCancel := context.WithTimeout(context.Background(), time.Second)
	defer readCancel()
	_, _, err = conn.Read(readCtx)
	if err == nil {
		t.Fatal("connection without mooncell.browser.v1 remained open")
	}
}

func TestSessionStreamBridgesControlAndFrames(t *testing.T) {
	h := newStreamTestHarness(t)
	conn := h.dial(t)
	defer conn.Close(websocket.StatusNormalClosure, "")

	ready := readWSEvent(t, conn)
	if ready.Type != browserproto.EvtReady || ready.Epoch != 2 || ready.ActiveTabID != "t1" {
		t.Fatalf("unexpected ready event: %+v", ready)
	}
	if ready.Viewport == nil || ready.Viewport.Width != 800 || ready.Viewport.Height != 600 {
		t.Fatalf("ready did not carry reserved viewport: %+v", ready.Viewport)
	}
	if len(ready.Tabs) != 1 || ready.Tabs[0].TabID != "t1" {
		t.Fatalf("ready did not carry synchronized tabs: %+v", ready.Tabs)
	}
	h.worker.waitForKind(t, browserproto.IPCStreamControl)

	writeWSJSON(t, conn, browserproto.ClientMessage{
		Type: browserproto.MsgPointer, TabID: "t1", Epoch: 2, Action: "down",
		Button: 0, Buttons: 1, ClickCnt: 1, X: 120, Y: 80,
	})
	call := h.worker.waitForKind(t, browserproto.IPCInput)
	var input browserproto.InputPayload
	if err := browserproto.DecodeStrictJSON(call.Payload, &input); err != nil {
		t.Fatalf("decode forwarded input: %v", err)
	}
	if input.InputType != "pointer" || input.Action != "down" || input.X != 120 || input.Y != 80 {
		t.Fatalf("unexpected forwarded input: %+v", input)
	}
	waitForCondition(t, "throttled login touch", func() bool { return h.touchCount() == 1 })

	// frameAck and ping are passive: they may be forwarded/answered, but must not renew login activity.
	for i := 0; i < 4; i++ {
		writeWSJSON(t, conn, browserproto.ClientMessage{Type: browserproto.MsgFrameAck, TabID: "t1", Epoch: 2, Seq: uint64(i + 1)})
	}
	writeWSJSON(t, conn, browserproto.ClientMessage{Type: browserproto.MsgPing, Epoch: 2})
	h.worker.waitForKind(t, browserproto.IPCFrameAck)
	pong := readWSEvent(t, conn)
	if pong.Type != browserproto.EvtPong {
		t.Fatalf("expected pong, got %+v", pong)
	}
	time.Sleep(30 * time.Millisecond)
	if got := h.touchCount(); got != 1 {
		t.Fatalf("passive frameAck/ping renewed login lease: touches=%d", got)
	}

	writeWSJSON(t, conn, browserproto.ClientMessage{
		Type: browserproto.MsgResize, Epoch: 2, Zoom: 1,
		Viewport: &browserproto.Viewport{Width: 780, Height: 560, DeviceScaleFactor: 1},
	})
	h.worker.waitForKind(t, browserproto.IPCResize)
	waitForCondition(t, "session viewport updated after resize", func() bool {
		snap, ok := h.service.sessions.GetForLogin(h.principal, h.snapshot.ID)
		return ok && snap.Viewport.Width == 780 && snap.Viewport.Height == 560
	})

	// Worker binary frames pass through unchanged on the low-priority binary lane.
	payload := []byte{0xff, 0xd8, 0xff, 0xd9}
	frame, err := browserproto.EncodeBinaryFrame(browserproto.FrameHeader{
		TabID: "t1", Epoch: 2, Seq: 1, Codec: browserproto.CodecJPEG, Width: 800, Height: 600,
	}, payload)
	if err != nil {
		t.Fatal(err)
	}
	h.worker.events <- WorkerEvent{Frame: frame}
	typ, raw := readWSMessage(t, conn)
	if typ != websocket.MessageBinary {
		t.Fatalf("expected binary frame, got type=%v", typ)
	}
	hdr, gotPayload, err := browserproto.DecodeBinaryFrame(raw)
	if err != nil || hdr.TabID != "t1" || string(gotPayload) != string(payload) {
		t.Fatalf("bad passthrough frame hdr=%+v err=%v payload=%x", hdr, err, gotPayload)
	}

	// Unknown control fields are rejected strictly and surfaced as protocol errors.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"ping","script":"alert(1)"}`))
	cancel()
	evt := readWSEvent(t, conn)
	if evt.Type != browserproto.EvtError || evt.Error == nil || evt.Error.Code != browserproto.CodeInvalidRequest {
		t.Fatalf("expected invalid-request error event, got %+v", evt)
	}
}

func TestSessionStreamRateLimitsControlMessages(t *testing.T) {
	h := newStreamTestHarness(t)
	conn := h.dial(t)
	defer conn.Close(websocket.StatusNormalClosure, "")
	_ = readWSEvent(t, conn)

	// Navigate has a small burst. A burst of six immediate commands must not all reach
	// the worker; excess messages are rejected with an explicit rate-limit error.
	for i := 0; i < 6; i++ {
		writeWSJSON(t, conn, browserproto.ClientMessage{
			Type: browserproto.MsgNavigate, TabID: "t1", Epoch: 2, Action: "home",
		})
	}
	seenRateError := false
	for i := 0; i < 4 && !seenRateError; i++ {
		evt := readWSEvent(t, conn)
		if evt.Type == browserproto.EvtError && evt.Error != nil &&
			evt.Error.Code == browserproto.CodeInvalidRequest && strings.Contains(evt.Error.Message, "速率超限") {
			seenRateError = true
		}
	}
	if !seenRateError {
		t.Fatal("burst control traffic did not produce a rate-limit error")
	}
	time.Sleep(30 * time.Millisecond)
	navigateCalls := 0
	for _, kind := range h.worker.callKinds() {
		if kind == browserproto.IPCNavigate {
			navigateCalls++
		}
	}
	if navigateCalls > 4 {
		t.Fatalf("rate-limited navigate burst reached worker %d times", navigateCalls)
	}
}

func TestStreamWriterPrioritizesControlOverFrames(t *testing.T) {
	highCh := make(chan wsOutboundFrame, 2)
	lowCh := make(chan wsOutboundFrame, 2)
	closeReasonCh := make(chan string, 1)
	done := make(chan struct{})
	snap := SessionSnapshot{ID: "rbs_priority", SiteID: "oa"}
	cancelWriterCh := make(chan context.CancelFunc, 1)
	startWriter := make(chan struct{})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
		if err != nil {
			return
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancelWriterCh <- cancel
		go func() {
			<-startWriter
			streamWriter(ctx, cancel, conn, highCh, lowCh, closeReasonCh, snap, done)
		}()
		<-done
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	client, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial priority test websocket: %v", err)
	}
	defer client.CloseNow()
	cancelWriter := <-cancelWriterCh
	defer cancelWriter()

	// Preload a frame before control. Even when both lanes are ready, the writer must
	// drain control first rather than queuing dialog/navigation state behind an image.
	lowCh <- wsOutboundFrame{typ: websocket.MessageBinary, data: []byte("jpeg-like-frame")}
	highCh <- wsOutboundFrame{typ: websocket.MessageText, data: []byte(`{"type":"dialog","sessionId":"rbs_priority","siteId":"oa"}`)}
	close(startWriter)
	typ, data := readWSMessage(t, client)
	if typ != websocket.MessageText || !strings.Contains(string(data), `"type":"dialog"`) {
		t.Fatalf("control message did not overtake preloaded frame: type=%v data=%q", typ, data)
	}
	typ, data = readWSMessage(t, client)
	if typ != websocket.MessageBinary || string(data) != "jpeg-like-frame" {
		t.Fatalf("binary frame missing after control: type=%v data=%q", typ, data)
	}
}

func TestSessionStreamSingleControllerAndReconnect(t *testing.T) {
	h := newStreamTestHarness(t)
	first := h.dial(t)
	_ = readWSEvent(t, first)

	// A second simultaneous controller must receive the HTTP 409 conflict before Upgrade.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	hdr := http.Header{}
	hdr.Set("Origin", "https://"+h.server.Listener.Addr().String())
	hdr.Set("X-Forwarded-Proto", "https")
	conn2, resp, err := websocket.Dial(ctx, h.wsURL, &websocket.DialOptions{
		HTTPHeader: hdr, Subprotocols: []string{browserproto.WSSubprotocol},
	})
	if err == nil {
		_ = conn2.Close(websocket.StatusNormalClosure, "")
		t.Fatal("second controller unexpectedly attached")
	}
	if resp == nil || resp.StatusCode != http.StatusConflict {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("expected 409 conflict, got status=%d err=%v", status, err)
	}

	_ = first.Close(websocket.StatusNormalClosure, "")
	waitForCondition(t, "controller detach", func() bool {
		snap, ok := h.service.sessions.GetForLogin(h.principal, h.snapshot.ID)
		return ok && !snap.HasController && snap.State == StateDetached
	})
	waitForCondition(t, "worker stream paused after detach", func() bool {
		return h.worker.streamControlCount(true) == 1
	})

	reconnected := h.dial(t)
	defer reconnected.Close(websocket.StatusNormalClosure, "")
	ready := readWSEvent(t, reconnected)
	if ready.Type != browserproto.EvtReady {
		t.Fatalf("reconnect missing ready: %+v", ready)
	}
	waitForCondition(t, "worker stream resumed after reconnect", func() bool {
		return h.worker.streamControlCount(false) == 2
	})
}

func TestSessionStreamWorkerClosedEventFinalizesSession(t *testing.T) {
	h := newStreamTestHarness(t)
	conn := h.dial(t)
	defer conn.Close(websocket.StatusNormalClosure, "")
	_ = readWSEvent(t, conn)

	h.worker.events <- WorkerEvent{Event: &browserproto.ServerEvent{Type: browserproto.EvtClosed, Reason: "Chromium 进程异常退出"}}
	seenClosed := false
	for i := 0; i < 4 && !seenClosed; i++ {
		evt := readWSEvent(t, conn)
		if evt.Type == browserproto.EvtClosed {
			seenClosed = true
			if evt.Reason != "Chromium 进程异常退出" {
				t.Fatalf("closed event lost reason: %+v", evt)
			}
		}
	}
	if !seenClosed {
		t.Fatal("did not receive closed event")
	}
	waitForCondition(t, "worker close finalization", func() bool {
		select {
		case <-h.worker.closeCalls:
			return true
		default:
			return false
		}
	})
	if _, found := h.service.sessions.GetForLogin(h.principal, h.snapshot.ID); found {
		t.Fatal("closed worker session must no longer be attachable")
	}
}

func TestSessionStreamWorkerManagementFailureFinalizesSession(t *testing.T) {
	h := newStreamTestHarness(t)
	conn := h.dial(t)
	defer conn.Close(websocket.StatusNormalClosure, "")
	_ = readWSEvent(t, conn)

	h.worker.events <- WorkerEvent{Err: fmt.Errorf("%w: EOF", ErrWorkerManagementClosed)}
	waitForCondition(t, "worker-management failure finalization", func() bool {
		select {
		case <-h.worker.closeCalls:
			return true
		default:
			return false
		}
	})
	if _, found := h.service.sessions.GetForLogin(h.principal, h.snapshot.ID); found {
		t.Fatal("session must be finalized when the owning worker management connection dies")
	}
}

func TestSessionStreamUnexpectedEventChannelCloseFinalizesSession(t *testing.T) {
	h := newStreamTestHarness(t)
	conn := h.dial(t)
	defer conn.Close(websocket.StatusNormalClosure, "")
	_ = readWSEvent(t, conn)

	close(h.worker.events)
	waitForCondition(t, "unexpected event-channel close finalization", func() bool {
		select {
		case <-h.worker.closeCalls:
			return true
		default:
			return false
		}
	})
	if _, found := h.service.sessions.GetForLogin(h.principal, h.snapshot.ID); found {
		t.Fatal("session must be finalized when its worker event channel closes unexpectedly")
	}
}

func TestSessionStreamRejectsControllerWhenLoginInvalid(t *testing.T) {
	h := newStreamTestHarness(t)
	h.service.sessionValidator = func(string) bool { return false }
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	hdr := http.Header{}
	hdr.Set("Origin", "https://"+h.server.Listener.Addr().String())
	hdr.Set("X-Forwarded-Proto", "https")
	conn, resp, err := websocket.Dial(ctx, h.wsURL, &websocket.DialOptions{
		HTTPHeader: hdr, Subprotocols: []string{browserproto.WSSubprotocol},
	})
	if err == nil {
		_ = conn.Close(websocket.StatusNormalClosure, "")
		t.Fatal("invalid login unexpectedly upgraded")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("expected 403, got status=%d err=%v", status, err)
	}
}

func TestStreamErrorPayloadDoesNotMisclassifyValidation(t *testing.T) {
	payload := streamErrorPayload(errors.New("输入代次已过期"))
	if payload.Code != browserproto.CodeStaleEpoch {
		t.Fatalf("unexpected stale classification: %+v", payload)
	}
	payload = streamErrorPayload(errors.New("指针坐标不是有限数值"))
	if payload.Code != browserproto.CodeInvalidRequest {
		t.Fatalf("unexpected validation classification: %+v", payload)
	}
}

func TestSessionStreamIdleWarningBlocksInputAndAcknowledgesContinue(t *testing.T) {
	h := newStreamTestHarness(t)
	// Keep the real 15-minute configuration, but move this test session into its final
	// warning minute. The one-shot server sweep/attach path must deliver exactly one warning.
	h.service.sessions.mu.Lock()
	sess := h.service.sessions.sessions[h.snapshot.ID]
	if sess == nil {
		h.service.sessions.mu.Unlock()
		t.Fatal("test session missing")
	}
	sess.IdleDeadline = time.Now().Add(30 * time.Second)
	h.service.sessions.mu.Unlock()

	conn := h.dial(t)
	ready := readWSEvent(t, conn)
	if ready.Type != browserproto.EvtReady {
		t.Fatalf("expected ready, got %s", ready.Type)
	}
	warning := readWSEvent(t, conn)
	if warning.Type != browserproto.EvtIdleWarning || warning.IdleWarning == nil {
		t.Fatalf("expected idleWarning after ready, got %s %+v", warning.Type, warning)
	}
	if warning.IdleWarning.RemainingSec < 1 || warning.IdleWarning.RemainingSec > 31 {
		t.Fatalf("unexpected remainingSec: %+v", warning.IdleWarning)
	}

	// Reconnecting inside the warning window must show the warning again rather than
	// silently dropping the blocking state with the old WebSocket.
	_ = conn.Close(websocket.StatusNormalClosure, "")
	waitForCondition(t, "first controller detaches", func() bool {
		snap, ok := h.service.sessions.GetForLogin(h.principal, h.snapshot.ID)
		return ok && snap.State == StateDetached && !snap.HasController
	})
	conn = h.dial(t)
	ready = readWSEvent(t, conn)
	if ready.Type != browserproto.EvtReady {
		t.Fatalf("expected reconnect ready, got %s", ready.Type)
	}
	warning = readWSEvent(t, conn)
	if warning.Type != browserproto.EvtIdleWarning || warning.IdleWarning == nil {
		t.Fatalf("expected resent idleWarning on reconnect, got %s %+v", warning.Type, warning)
	}

	// Ordinary input is held server-side while the warning is pending; it must not reach Worker.
	writeWSJSON(t, conn, browserproto.ClientMessage{
		Type: browserproto.MsgPointer, TabID: "t1", Epoch: 2, Action: "move", X: 10, Y: 10,
	})
	blocked := readWSEvent(t, conn)
	if blocked.Type != browserproto.EvtError || blocked.Error == nil || !strings.Contains(blocked.Error.Message, "空闲提醒") {
		t.Fatalf("expected idle-warning input rejection, got %s %+v", blocked.Type, blocked)
	}
	for _, kind := range h.worker.callKinds() {
		if kind == browserproto.IPCInput {
			t.Fatal("input reached worker while idle warning was pending")
		}
	}

	// A stale input epoch is rejected by the Worker boundary and must not clear the warning.
	writeWSJSON(t, conn, browserproto.ClientMessage{Type: browserproto.MsgContinue, Epoch: 1})
	stale := readWSEvent(t, conn)
	if stale.Type != browserproto.EvtError || stale.Error == nil {
		t.Fatalf("expected stale continue error, got %s %+v", stale.Type, stale)
	}
	if !h.service.sessions.IdleWarningPending(h.snapshot.ID) {
		t.Fatal("stale continue must not clear pending idle warning")
	}

	// Valid continue is acknowledged explicitly; only that acknowledgement may unblock input.
	writeWSJSON(t, conn, browserproto.ClientMessage{Type: browserproto.MsgContinue, Epoch: 2})
	continued := readWSEvent(t, conn)
	if continued.Type != browserproto.EvtIdleContinue {
		t.Fatalf("expected idleContinue acknowledgement, got %s %+v", continued.Type, continued)
	}
	if h.service.sessions.IdleWarningPending(h.snapshot.ID) {
		t.Fatal("valid continue did not clear server-side warning")
	}
	waitForCondition(t, "login lease touch after valid continue", func() bool { return h.touchCount() == 1 })

	writeWSJSON(t, conn, browserproto.ClientMessage{
		Type: browserproto.MsgPointer, TabID: "t1", Epoch: 2, Action: "move", X: 12, Y: 12,
	})
	h.worker.waitForKind(t, browserproto.IPCInput)
	_ = conn.Close(websocket.StatusNormalClosure, "")
}

func TestSessionStreamClipboardCommandsForwardWhenEnabled(t *testing.T) {
	h := newStreamTestHarnessWithClipboard(t, true)
	conn := h.dial(t)
	defer conn.Close(websocket.StatusNormalClosure, "")

	ready := readWSEvent(t, conn)
	if ready.Type != browserproto.EvtReady {
		t.Fatalf("unexpected ready event: %+v", ready)
	}
	writeWSJSON(t, conn, browserproto.ClientMessage{Type: browserproto.MsgClipboardCopy, TabID: "t1", Epoch: 2})
	copyCall := h.worker.waitForKind(t, browserproto.IPCCopy)
	var copyPayload browserproto.ClipboardCopyPayload
	if err := browserproto.DecodeStrictJSON(copyCall.Payload, &copyPayload); err != nil {
		t.Fatalf("decode copy payload: %v", err)
	}
	if copyPayload.TabID != "t1" || copyPayload.Epoch != 2 {
		t.Fatalf("unexpected copy payload: %+v", copyPayload)
	}

	writeWSJSON(t, conn, browserproto.ClientMessage{Type: browserproto.MsgClipboardPaste, TabID: "t1", Epoch: 2, Text: "粘贴文本"})
	pasteCall := h.worker.waitForKind(t, browserproto.IPCPaste)
	var pastePayload browserproto.ClipboardPastePayload
	if err := browserproto.DecodeStrictJSON(pasteCall.Payload, &pastePayload); err != nil {
		t.Fatalf("decode paste payload: %v", err)
	}
	if pastePayload.TabID != "t1" || pastePayload.Epoch != 2 || pastePayload.Text != "粘贴文本" {
		t.Fatalf("unexpected paste payload: %+v", pastePayload)
	}
	waitForCondition(t, "clipboard activity touch", func() bool { return h.touchCount() >= 1 })
}

func TestSessionStreamClipboardCommandsRejectedWhenDisabledOrOversized(t *testing.T) {
	h := newStreamTestHarness(t)
	conn := h.dial(t)
	defer conn.Close(websocket.StatusNormalClosure, "")
	if ready := readWSEvent(t, conn); ready.Type != browserproto.EvtReady {
		t.Fatalf("unexpected ready event: %+v", ready)
	}

	writeWSJSON(t, conn, browserproto.ClientMessage{Type: browserproto.MsgClipboardCopy, TabID: "t1", Epoch: 2})
	evt := readWSEvent(t, conn)
	if evt.Type != browserproto.EvtError || evt.Error == nil || evt.Error.Code != browserproto.CodeCapabilityDisabled {
		t.Fatalf("disabled copy was not rejected as capability error: %+v", evt)
	}

	h2 := newStreamTestHarnessWithClipboard(t, true)
	conn2 := h2.dial(t)
	defer conn2.Close(websocket.StatusNormalClosure, "")
	if ready := readWSEvent(t, conn2); ready.Type != browserproto.EvtReady {
		t.Fatalf("unexpected ready event: %+v", ready)
	}
	// 6000 个中文字符只有 6000 个 UTF-16 code units，但约 18 KiB 字节；
	// Console 必须按 UTF-8 字节数在 Worker 前拒绝。
	oversized := strings.Repeat("审", 6000)
	writeWSJSON(t, conn2, browserproto.ClientMessage{Type: browserproto.MsgClipboardPaste, TabID: "t1", Epoch: 2, Text: oversized})
	evt = readWSEvent(t, conn2)
	if evt.Type != browserproto.EvtError || evt.Error == nil || evt.Error.Code != browserproto.CodeInvalidRequest {
		t.Fatalf("oversized paste was not rejected before worker forwarding: %+v", evt)
	}
	for _, call := range h2.worker.callKinds() {
		if call == browserproto.IPCPaste {
			t.Fatalf("oversized paste reached worker: %v", h2.worker.callKinds())
		}
	}
}

func TestPointerMoveDoesNotRenewIdleAndMalformedBurstDisconnects(t *testing.T) {
	h := newStreamTestHarness(t)
	conn := h.dial(t)
	defer conn.Close(websocket.StatusNormalClosure, "")
	if ready := readWSEvent(t, conn); ready.Type != browserproto.EvtReady {
		t.Fatalf("unexpected ready event: %+v", ready)
	}
	snapBefore, _ := h.service.sessions.GetForLogin(h.principal, h.snapshot.ID)
	time.Sleep(15 * time.Millisecond)

	writeWSJSON(t, conn, browserproto.ClientMessage{
		Type: browserproto.MsgPointer, TabID: "t1", Epoch: 2, Action: "move", X: 50, Y: 50,
	})
	h.worker.waitForKind(t, browserproto.IPCInput)
	time.Sleep(25 * time.Millisecond)
	snapAfter, _ := h.service.sessions.GetForLogin(h.principal, h.snapshot.ID)
	if !snapAfter.IdleDeadline.Equal(snapBefore.IdleDeadline) {
		t.Fatalf("pure pointer move extended idle deadline: before=%v after=%v", snapBefore.IdleDeadline, snapAfter.IdleDeadline)
	}
	if got := h.touchCount(); got != 0 {
		t.Fatalf("pure pointer move renewed login lease: touches=%d", got)
	}

	// Verify streamErrorPayload does not misclassify idle warning or auth failure as SESSION_NOT_FOUND.
	if p := streamErrorPayload(errIdleWarningPending); p.Code != browserproto.CodeInvalidRequest || p.Retryable {
		t.Fatalf("bad idle warning error payload: %+v", p)
	}
	if p := streamErrorPayload(errAuthInvalidated); p.Code != browserproto.CodeForbidden || p.Retryable {
		t.Fatalf("bad auth invalidated error payload: %+v", p)
	}

	// Repeated malformed JSON must hit rate limit and close the control stream.
	for i := 0; i < streamMaxRateViolations-1; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"bad":true}`))
		cancel()
		evt := readWSEvent(t, conn)
		if evt.Type != browserproto.EvtError || evt.Error == nil || evt.Error.Code != browserproto.CodeInvalidRequest {
			t.Fatalf("expected invalid-request error on attempt %d, got %+v", i, evt)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	_ = conn.Write(ctx, websocket.MessageText, []byte(`{"bad":true}`))
	cancel()
	if evt := readWSEvent(t, conn); evt.Type != browserproto.EvtError || evt.Error == nil || evt.Error.Code != browserproto.CodeInvalidRequest {
		t.Fatalf("terminal error not delivered: %+v", evt)
	}
	// The threshold violation closes the stream after delivering the final error.
	closed := false
	for attempt := 0; attempt < 2; attempt++ {
		readCtx, readCancel := context.WithTimeout(context.Background(), time.Second)
		_, _, err := conn.Read(readCtx)
		readCancel()
		if err != nil {
			closed = true
			break
		}
	}
	if !closed {
		t.Fatal("stream stayed open after repeated malformed JSON messages")
	}
}

func TestStreamPreservesTypedErrorsAndBoundedClipboard(t *testing.T) {
	msg := strings.Repeat("<&>", 5400)
	b, err := marshalStreamEvent(browserproto.ServerEvent{Type: browserproto.EvtClipboard, Text: msg})
	if err != nil || len(b) > browserproto.MaxControlMessageBytes {
		t.Fatal(err)
	}
	src := browserproto.ErrorPayload{Code: browserproto.CodeStorageFull, Message: "空间不足", Retryable: true}
	if got := streamErrorPayload(fmt.Errorf("RPC: %w", &src)); got != src {
		t.Fatalf("lost error: %+v", got)
	}
}
