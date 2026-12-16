package remotebrowser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"mooncell/console/internal/browserproto"
)

var (
	errIdleWarningPending = errors.New("空闲提醒待确认：请先明确选择继续会话或结束会话")
	errAuthInvalidated    = errors.New("站点权限或登录态已失效，会话已结束")
)

const (
	streamWriteTimeout       = 5 * time.Second
	streamHeartbeatInterval  = 20 * time.Second
	streamHeartbeatTimeout   = 5 * time.Second
	streamControlQueueSize   = 64
	streamFrameQueueSize     = 4
	streamMaxRateViolations  = 5
	streamLoginTouchInterval = 5 * time.Second
	idleWarningLeadTime      = time.Minute
)

type wsOutboundFrame struct {
	written chan struct{}
	typ     websocket.MessageType
	data    []byte
}

type wsTokenBucket struct {
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
}

func newWSTokenBucket(rate, burst float64) *wsTokenBucket {
	return &wsTokenBucket{rate: rate, burst: burst, tokens: burst, last: time.Now()}
}

func (b *wsTokenBucket) allow() bool {
	if b == nil {
		return true
	}
	now := time.Now()
	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * b.rate
		if b.tokens > b.burst {
			b.tokens = b.burst
		}
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

type loginTouchThrottle struct {
	leaseID string
	fn      func(string)

	mu       sync.Mutex
	last     time.Time
	inflight bool
}

func (t *loginTouchThrottle) trigger() {
	if t == nil || t.fn == nil || t.leaseID == "" {
		return
	}
	now := time.Now()
	t.mu.Lock()
	if t.inflight || (!t.last.IsZero() && now.Sub(t.last) < streamLoginTouchInterval) {
		t.mu.Unlock()
		return
	}
	t.inflight = true
	t.last = now
	fn := t.fn
	leaseID := t.leaseID
	t.mu.Unlock()

	go func() {
		defer func() {
			t.mu.Lock()
			t.inflight = false
			t.mu.Unlock()
		}()
		fn(leaseID)
	}()
}

// Throttle both lease writes together. Passive subscriptions never renew either lease.
func (s *Service) activityToucher(p Principal, site *CompiledSite, snap SessionSnapshot) *loginTouchThrottle {
	return &loginTouchThrottle{leaseID: p.LeaseID, fn: func(id string) {
		if !s.sessions.IsCurrentController(snap.ID, snap.ControllerID) || s.sessions.IdleWarningPending(snap.ID) {
			return
		}
		if err := s.callWorkerSession(context.Background(), site, snap.WorkerSessionID, browserproto.IPCLeaseRenew, nil, 2*time.Second); err != nil {
			log.Printf("[remote-browser] Worker 续期未确认 traceId=%s: %v", snap.TraceID, err)
		}
		if s.touchSession != nil {
			s.touchSession(id)
		}
	}}
}

// handleSessionStream upgrades GET /api/remote-browser/sessions/{id}/stream to WSS
// and bridges the single BrowserWorkspace controller to the owning site's Worker.
// Security invariants enforced here:
//   - strict HTTPS/public_origin/Origin validation happens before Upgrade;
//   - one active controller only, never preempted;
//   - browser input is decoded as the fixed browserproto.ClientMessage schema and
//     translated only to allowlisted IPC kinds (never raw CDP / arbitrary JS);
//   - one writer goroutine emits control before image frames;
//   - passive frames, frameAck and ping never renew either the Mooncell login lease
//     or the browser-session idle deadline.
func (s *Service) handleSessionStream(w http.ResponseWriter, r *http.Request) {
	p, ok := PrincipalFromContext(r)
	if !ok {
		WriteError(w, http.StatusUnauthorized, browserproto.CodeUnauthorized, "未登录", false)
		return
	}
	if !s.checkGuard(w, r, true) {
		return
	}
	sessionID := strings.TrimSpace(r.PathValue("id"))
	snap, found := s.sessions.GetForLogin(p, sessionID)
	if !found {
		WriteError(w, http.StatusNotFound, browserproto.CodeSessionNotFound, "会话不存在或已结束", false)
		return
	}
	if snap.State == StateStarting {
		WriteError(w, http.StatusConflict, browserproto.CodeSessionConflict, "会话仍在启动，请稍后重连", true)
		return
	}
	site, siteOK := s.catalog.Get(snap.SiteID)
	if !siteOK {
		WriteError(w, http.StatusServiceUnavailable, browserproto.CodeSiteUnavailable, "站点配置已不可用", false)
		return
	}
	// Re-check revocation/password-reset races at attachment time; invalidation itself is
	// asynchronous, so the stream must fail closed here rather than trusting ownership alone.
	if (s.sessionValidator != nil && !s.sessionValidator(p.LeaseID)) || !s.isSiteStillAuthorized(p, site) {
		if closingSnap, transitioned := s.sessions.MarkClosing(snap.ID, "authorization_invalidated"); transitioned {
			go s.finalizeSessionClose(closingSnap, "权限失效回收")
		}
		WriteError(w, http.StatusForbidden, browserproto.CodeForbidden, "站点权限或登录态已失效", false)
		return
	}

	streamCtx, cancelStream := context.WithCancel(context.Background())
	defer cancelStream()
	closeReasonCh := make(chan string, 1)
	idleWarningCh := make(chan browserproto.IdleWarningInfo, 1)
	controllerID := "ctrl_" + randomHex(8)
	attachedSnap, err := s.sessions.AttachController(p, sessionID, controllerID, ControllerCallbacks{
		OnClose: func(reason string) {
			if reason == "" {
				reason = "会话已结束"
			}
			select {
			case closeReasonCh <- reason:
			default:
			}
		},
		OnIdleWarning: func(info browserproto.IdleWarningInfo) {
			select {
			case idleWarningCh <- info:
			default:
			}
		},
	})
	if err != nil {
		if errors.Is(err, ErrControllerConflict) {
			WriteError(w, http.StatusConflict, browserproto.CodeControllerConflict,
				"会话已在其他窗口使用，不能自动抢占", false)
			return
		}
		if errors.Is(err, ErrSessionConflict) {
			WriteError(w, http.StatusConflict, browserproto.CodeSessionConflict,
				"会话仍在启动，请稍后重连", true)
			return
		}
		WriteError(w, http.StatusNotFound, browserproto.CodeSessionNotFound, "会话不存在或已结束", false)
		return
	}
	streamEstablished := false
	defer func() {
		if !streamEstablished {
			// Handshake or Worker sync failed before stream became active: restore original
			// DetachedAt without resetting reconnect_seconds or issuing redundant Paused:true.
			s.sessions.AbortAttachController(sessionID, controllerID)
			return
		}
		// Pause Worker screencast WHILE still holding controller ownership so a fast
		// reconnecting controller cannot race Paused:false before our Paused:true lands.
		if s.sessions.IsCurrentController(sessionID, controllerID) {
			pauseCtx, pauseCancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			_, _ = s.worker.CallSession(pauseCtx, site, snap.WorkerSessionID, browserproto.IPCStreamControl,
				browserproto.StreamControlPayload{Paused: true})
			pauseCancel()
			s.sessions.DetachController(sessionID, controllerID)
		}
	}()
	snap = attachedSnap

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols:       []string{browserproto.WSSubprotocol},
		CompressionMode:    websocket.CompressionDisabled,
		InsecureSkipVerify: true, // Origin/Host already validated exactly by OriginGuard.
	})
	if err != nil {
		return
	}
	if conn.Subprotocol() != browserproto.WSSubprotocol {
		_ = conn.Close(websocket.StatusProtocolError, "required subprotocol missing")
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	conn.SetReadLimit(browserproto.MaxControlMessageBytes + 1)

	writeDirect := func(evt browserproto.ServerEvent) {
		data, merr := marshalStreamEvent(evt)
		if merr != nil {
			return
		}
		wctx, wcancel := context.WithTimeout(context.Background(), streamWriteTimeout)
		_ = conn.Write(wctx, websocket.MessageText, data)
		wcancel()
	}

	workerEvents, cancelSubscription, err := s.worker.SubscribeSession(streamCtx, site, snap.WorkerSessionID)
	if err != nil {
		if isWorkerSessionGoneError(err) {
			go s.closeSessionAfterWorkerEnded(snap.ID, "远端浏览器会话已不存在")
		}
		writeDirect(streamErrorEvent(snap, streamErrorPayload(err)))
		return
	}
	defer cancelSubscription()

	// A live controller means the stream is active unless the page later hides itself.
	// On detach the deferred cleanup pauses the worker again.
	if err := s.callWorkerSession(streamCtx, site, snap.WorkerSessionID, browserproto.IPCStreamControl,
		browserproto.StreamControlPayload{Paused: false}, 2*time.Second); err != nil {
		if isWorkerSessionGoneError(err) {
			go s.closeSessionAfterWorkerEnded(snap.ID, "远端浏览器会话已不存在")
		}
		writeDirect(streamErrorEvent(snap, streamErrorPayload(err)))
		return
	}
	syncPayload, err := s.syncWorkerSession(streamCtx, site, snap.WorkerSessionID)
	if err != nil {
		if isWorkerSessionGoneError(err) {
			go s.closeSessionAfterWorkerEnded(snap.ID, "远端浏览器会话已不存在")
		}
		writeDirect(streamErrorEvent(snap, streamErrorPayload(err)))
		return
	}
	streamEstablished = true

	highCh := make(chan wsOutboundFrame, streamControlQueueSize)
	lowCh := make(chan wsOutboundFrame, streamFrameQueueSize)
	enqueueControl := func(evt browserproto.ServerEvent) bool {
		data, merr := marshalStreamEvent(evt)
		if merr != nil {
			cancelStream()
			return false
		}
		var written chan struct{}
		if evt.Type == browserproto.EvtError {
			written = make(chan struct{})
		}
		select {
		case highCh <- wsOutboundFrame{typ: websocket.MessageText, data: data, written: written}:
			if written != nil {
				select {
				case <-written:
				case <-streamCtx.Done():
					return false
				}
			}
			return true
		default:
			cancelStream()
			return false
		}
	}
	enqueueBinary := func(data []byte) bool {
		select {
		case lowCh <- wsOutboundFrame{typ: websocket.MessageBinary, data: data}:
			return true
		default:
			// Screen frames are intentionally lossy at the Console edge as well as in
			// FrameGate; control messages must never be delayed by a slow network/client.
			return false
		}
	}

	writerDone := make(chan struct{})
	go streamWriter(streamCtx, cancelStream, conn, highCh, lowCh, closeReasonCh, snap, writerDone)
	defer func() {
		cancelStream()
		<-writerDone
	}()

	go streamHeartbeat(streamCtx, cancelStream, conn)

	caps := site.Capabilities
	viewport := snap.Viewport
	if viewport.Width == 0 || viewport.Height == 0 {
		viewport = browserproto.Viewport{Width: 1366, Height: 768, DeviceScaleFactor: 1}
	}
	if !enqueueControl(browserproto.ServerEvent{
		Type:         browserproto.EvtReady,
		SessionID:    snap.ID,
		SiteID:       snap.SiteID,
		Epoch:        syncPayload.Epoch,
		ActiveTabID:  syncPayload.ActiveTabID,
		Viewport:     &viewport,
		Capabilities: &caps,
		MaxTabs:      s.cfg.MaxTabs,
		Zoom:         syncPayload.Zoom,
		Tabs:         syncPayload.Tabs,
	}) {
		return
	}
	// Replay as ordinary, bounded events before live updates. A single ready
	// frame containing the entire transfer list could exceed the WS limit.
	replay := func(ev browserproto.ServerEvent) bool {
		ev.Replay = true
		ev.SessionID, ev.SiteID = snap.ID, snap.SiteID
		data, err := marshalStreamEvent(ev)
		if err != nil {
			return false
		}
		select {
		case highCh <- wsOutboundFrame{typ: websocket.MessageText, data: data}:
			return true
		case <-streamCtx.Done():
			return false
		}
	}
	for _, d := range syncPayload.Dialogs {
		if !replay(browserproto.ServerEvent{Type: browserproto.EvtDialog, Dialog: &d}) {
			return
		}
	}
	for _, tr := range syncPayload.Transfers {
		if !replay(browserproto.ServerEvent{Type: browserproto.EvtTransfer, Transfer: &tr}) {
			return
		}
	}
	// A warning already issued before a disconnect must be visible again on reconnect.
	// New warnings arrive through the controller callback and are pumped independently
	// of worker events so they cannot be starved by browser traffic.
	go pumpIdleWarnings(streamCtx, snap, idleWarningCh, enqueueControl)
	if info, pending := s.sessions.CurrentIdleWarning(sessionID); pending {
		enqueueControl(browserproto.ServerEvent{
			Type:        browserproto.EvtIdleWarning,
			SessionID:   snap.ID,
			SiteID:      snap.SiteID,
			IdleWarning: &info,
		})
	}
	// If the controller reconnects inside the warning lead before the next periodic sweep,
	// issue the one-shot warning immediately instead of leaving a few unprotected seconds.
	s.dispatchIdleWarnings()

	// Start asynchronous worker forwarding only after ready is first in the control queue;
	// subscription buffering ensures no event is lost meanwhile.
	go s.pumpWorkerEvents(streamCtx, cancelStream, snap, workerEvents, enqueueControl, enqueueBinary)

	buckets := map[browserproto.ClientMessageType]*wsTokenBucket{
		browserproto.MsgPointer:        newWSTokenBucket(120, 60),
		browserproto.MsgWheel:          newWSTokenBucket(90, 45),
		browserproto.MsgKey:            newWSTokenBucket(120, 60),
		browserproto.MsgIME:            newWSTokenBucket(30, 15),
		browserproto.MsgFrameAck:       newWSTokenBucket(30, 12),
		browserproto.MsgPing:           newWSTokenBucket(2, 2),
		browserproto.MsgNavigate:       newWSTokenBucket(8, 4),
		browserproto.MsgTab:            newWSTokenBucket(12, 6),
		browserproto.MsgResize:         newWSTokenBucket(8, 4),
		browserproto.MsgContinue:       newWSTokenBucket(4, 2),
		browserproto.MsgDialogResponse: newWSTokenBucket(8, 4),
		browserproto.MsgClipboardCopy:  newWSTokenBucket(4, 2),
		browserproto.MsgClipboardPaste: newWSTokenBucket(4, 2),
		browserproto.MsgCancelTransfer: newWSTokenBucket(8, 4),
	}
	toucher := s.activityToucher(p, site, snap)
	rateViolations := 0

	// coder/websocket delivers pongs only during Read. Keep one bounded reader
	// running even when ordered command processing waits for a slow Worker.
	type incoming struct {
		typ  websocket.MessageType
		data []byte
	}
	input := make(chan incoming, 128)
	go func() {
		defer cancelStream()
		for {
			typ, data, err := conn.Read(streamCtx)
			if err != nil {
				return
			}
			select {
			case input <- incoming{typ, data}:
			case <-streamCtx.Done():
				return
			default:
				return
			}
		}
	}()
	for {
		var packet incoming
		select {
		case <-streamCtx.Done():
			return
		case packet = <-input:
		}
		typ, data := packet.typ, packet.data
		if typ != websocket.MessageText {
			enqueueControl(streamErrorEvent(snap, browserproto.ErrorPayload{
				Code: browserproto.CodeInvalidRequest, Message: "客户端不得发送二进制控制消息",
			}))
			return
		}
		if len(data) == 0 || len(data) > browserproto.MaxControlMessageBytes {
			enqueueControl(streamErrorEvent(snap, browserproto.ErrorPayload{
				Code: browserproto.CodeInvalidRequest, Message: "控制消息为空或超过 64 KiB 上限",
			}))
			return
		}
		var msg browserproto.ClientMessage
		if err := browserproto.DecodeStrictJSON(data, &msg); err != nil {
			rateViolations++
			enqueueControl(streamErrorEvent(snap, browserproto.ErrorPayload{
				Code: browserproto.CodeInvalidRequest, Message: "控制消息不是合法协议 JSON",
			}))
			if rateViolations >= streamMaxRateViolations {
				return
			}
			continue
		}
		bucket := buckets[msg.Type]
		if bucket == nil {
			rateViolations++
			enqueueControl(streamErrorEvent(snap, browserproto.ErrorPayload{
				Code: browserproto.CodeInvalidRequest, Message: "不支持的控制消息类型",
			}))
			if rateViolations >= streamMaxRateViolations {
				return
			}
			continue
		}
		if !bucket.allow() {
			rateViolations++
			enqueueControl(streamErrorEvent(snap, browserproto.ErrorPayload{
				Code: browserproto.CodeInvalidRequest, Message: "控制消息速率超限", Retryable: true,
			}))
			if rateViolations >= streamMaxRateViolations {
				return
			}
			continue
		}

		if msg.Type == browserproto.MsgPing {
			enqueueControl(browserproto.ServerEvent{
				Type:      browserproto.EvtPong,
				SessionID: snap.ID,
				SiteID:    snap.SiteID,
				Epoch:     msg.Epoch,
			})
			continue
		}

		touch, cmdErr := s.forwardClientCommand(streamCtx, p, site, snap, controllerID, msg)
		if cmdErr != nil {
			enqueueControl(streamErrorEvent(snap, streamErrorPayload(cmdErr)))
			continue
		}
		if touch {
			// ConfirmIdleContinue has already slid the browser idle deadline atomically.
			// Other commands are counted only if no warning/detach/expiry won the race
			// while the Worker was executing them; this prevents warning-overlay bypasses.
			activityAccepted := msg.Type == browserproto.MsgContinue ||
				s.sessions.AcceptActivity(p, sessionID, controllerID)
			if activityAccepted {
				toucher.trigger()
				if msg.Type == browserproto.MsgContinue {
					enqueueControl(browserproto.ServerEvent{
						Type:      browserproto.EvtIdleContinue,
						SessionID: snap.ID,
						SiteID:    snap.SiteID,
						Epoch:     msg.Epoch,
					})
				}
			}
		}
	}
}

func pumpIdleWarnings(ctx context.Context, snap SessionSnapshot, warnings <-chan browserproto.IdleWarningInfo,
	enqueueControl func(browserproto.ServerEvent) bool) {
	for {
		select {
		case <-ctx.Done():
			return
		case info := <-warnings:
			if !enqueueControl(browserproto.ServerEvent{
				Type:        browserproto.EvtIdleWarning,
				SessionID:   snap.ID,
				SiteID:      snap.SiteID,
				IdleWarning: &info,
			}) {
				return
			}
		}
	}
}

func streamWriter(ctx context.Context, cancel context.CancelFunc, conn *websocket.Conn,
	highCh, lowCh <-chan wsOutboundFrame, closeReasonCh <-chan string, snap SessionSnapshot, done chan<- struct{}) {
	defer close(done)
	writePacket := func(pkt wsOutboundFrame) bool {
		if pkt.written != nil {
			defer close(pkt.written)
		}
		wctx, wcancel := context.WithTimeout(ctx, streamWriteTimeout)
		err := conn.Write(wctx, pkt.typ, pkt.data)
		wcancel()
		if err != nil {
			cancel()
			return false
		}
		return true
	}
	writeClosed := func(reason string) bool {
		data, err := marshalStreamEvent(browserproto.ServerEvent{
			Type:      browserproto.EvtClosed,
			SessionID: snap.ID,
			SiteID:    snap.SiteID,
			Reason:    reason,
		})
		if err != nil {
			return false
		}
		return writePacket(wsOutboundFrame{typ: websocket.MessageText, data: data})
	}

	for {
		// Strict termination-and-control priority: deliver close reason first, then drain
		// ready control packets before considering binary frames.
		select {
		case reason := <-closeReasonCh:
			_ = writeClosed(reason)
			cancel()
			return
		default:
		}
		select {
		case pkt := <-highCh:
			if !writePacket(pkt) {
				return
			}
			continue
		default:
		}

		select {
		case <-ctx.Done():
			return
		case reason := <-closeReasonCh:
			_ = writeClosed(reason)
			cancel()
			return
		case pkt := <-highCh:
			if !writePacket(pkt) {
				return
			}
		case lowPkt := <-lowCh:
			// select{} alone cannot express priority. Before writing a frame, re-check
			// closeReasonCh and the control lane once more so termination/control messages
			// are never queued behind that image.
			select {
			case reason := <-closeReasonCh:
				_ = writeClosed(reason)
				cancel()
				return
			default:
			}
			select {
			case controlPkt := <-highCh:
				if !writePacket(controlPkt) {
					return
				}
			default:
			}
			if !writePacket(lowPkt) {
				return
			}
		}
	}
}

func streamHeartbeat(ctx context.Context, cancel context.CancelFunc, conn *websocket.Conn) {
	ticker := time.NewTicker(streamHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		pctx, pcancel := context.WithTimeout(ctx, streamHeartbeatTimeout)
		err := conn.Ping(pctx)
		pcancel()
		if err != nil {
			cancel()
			return
		}
	}
}

func (s *Service) pumpWorkerEvents(ctx context.Context, cancel context.CancelFunc, snap SessionSnapshot,
	events <-chan WorkerEvent, enqueueControl func(browserproto.ServerEvent) bool, enqueueBinary func([]byte) bool) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				select {
				case <-ctx.Done():
				default:
					enqueueControl(streamErrorEvent(snap, browserproto.ErrorPayload{
						Code: browserproto.CodeRuntimeUnavailable, Message: "浏览器服务事件通道已断开", Retryable: true,
					}))
					// A subscription channel must never close independently while this stream is
					// still active. Treat an unexpected close as loss of the worker event plane;
					// keeping a phantom resumable session would violate the A11 lifecycle boundary.
					go s.closeSessionAfterWorkerEnded(snap.ID, "浏览器服务事件通道已断开")
					cancel()
				}
				return
			}
			if ev.Err != nil {
				enqueueControl(streamErrorEvent(snap, streamErrorPayload(ev.Err)))
				if errors.Is(ev.Err, ErrWorkerManagementClosed) || classifyWorkerError(ev.Err) == browserproto.CodeSessionNotFound {
					go s.closeSessionAfterWorkerEnded(snap.ID, "浏览器服务连接已断开")
				}
				cancel()
				return
			}
			if len(ev.Frame) > 0 {
				if len(ev.Frame) <= browserproto.MaxBinaryMessageBytes {
					if _, _, err := browserproto.DecodeBinaryFrame(ev.Frame); err == nil {
						enqueueBinary(ev.Frame)
					}
				}
				continue
			}
			if ev.Event == nil {
				continue
			}
			evt := *ev.Event
			// Always overwrite SessionID/SiteID from Console's authoritative session snapshot.
			evt.SessionID = snap.ID
			evt.SiteID = snap.SiteID
			if evt.Type == browserproto.EvtClosed {
				reason := evt.Reason
				if reason == "" {
					reason = "浏览器会话已结束"
				}
				// MarkClosing is the only producer of the terminal event.
				if closing, ok := s.sessions.MarkClosing(snap.ID, reason); ok {
					go s.finalizeSessionClose(closing, "远端会话已结束")
				}
				return
			}
			if !enqueueControl(evt) {
				cancel()
				return
			}
		}
	}
}

func (s *Service) closeSessionAfterWorkerEnded(sessionID, reason string) {
	if closingSnap, transitioned := s.sessions.MarkClosing(sessionID, "worker_session_closed"); transitioned {
		s.finalizeSessionClose(closingSnap, reason)
	}
}

func marshalStreamEvent(evt browserproto.ServerEvent) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(evt); err != nil {
		return nil, err
	}
	data := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if len(data) > browserproto.MaxControlMessageBytes {
		return nil, fmt.Errorf("control event %d exceeds %d bytes", len(data), browserproto.MaxControlMessageBytes)
	}
	return data, nil
}

func streamErrorEvent(snap SessionSnapshot, payload browserproto.ErrorPayload) browserproto.ServerEvent {
	return browserproto.ServerEvent{
		Type:      browserproto.EvtError,
		SessionID: snap.ID,
		SiteID:    snap.SiteID,
		Error:     &payload,
	}
}

func isWorkerSessionGoneError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ErrWorkerManagementClosed) || classifyWorkerError(err) == browserproto.CodeSessionNotFound
}

func streamErrorPayload(err error) browserproto.ErrorPayload {
	if err == nil {
		return browserproto.ErrorPayload{Code: browserproto.CodeInternalError, Message: "未知错误", Retryable: true}
	}
	var rpc *browserproto.ErrorPayload
	if errors.As(err, &rpc) {
		return *rpc
	}
	if errors.Is(err, errIdleWarningPending) {
		return browserproto.ErrorPayload{Code: browserproto.CodeInvalidRequest, Message: err.Error(), Retryable: false}
	}
	if errors.Is(err, errAuthInvalidated) {
		return browserproto.ErrorPayload{Code: browserproto.CodeForbidden, Message: err.Error(), Retryable: false}
	}
	if errors.Is(err, ErrWorkerConsumerSlow) {
		return browserproto.ErrorPayload{Code: browserproto.CodeRuntimeUnavailable, Message: "浏览器事件消费过慢，正在断开并允许重连", Retryable: true}
	}
	msg := strings.TrimSpace(err.Error())
	if len(msg) > 512 {
		msg = msg[:512]
	}
	lower := strings.ToLower(msg)
	switch {
	case errors.Is(err, ErrControllerConflict):
		return browserproto.ErrorPayload{Code: browserproto.CodeControllerConflict, Message: msg}
	case errors.Is(err, ErrSessionConflict):
		return browserproto.ErrorPayload{Code: browserproto.CodeSessionConflict, Message: msg}
	case errors.Is(err, context.DeadlineExceeded), strings.Contains(lower, "deadline"), strings.Contains(lower, "timeout"):
		return browserproto.ErrorPayload{Code: browserproto.CodeRuntimeUnavailable, Message: "浏览器服务响应超时", Retryable: true}
	case strings.Contains(lower, "epoch") || strings.Contains(lower, "stale") || strings.Contains(lower, "代次"):
		return browserproto.ErrorPayload{Code: browserproto.CodeStaleEpoch, Message: msg, Retryable: true}
	case strings.Contains(lower, "目标来源") || strings.Contains(lower, "导航") || strings.Contains(lower, "navigation") || strings.Contains(lower, "origin"):
		return browserproto.ErrorPayload{Code: browserproto.CodeNavigationDenied, Message: msg}
	case strings.Contains(lower, "capability") || strings.Contains(lower, "未开启") || strings.Contains(lower, "disabled"):
		return browserproto.ErrorPayload{Code: browserproto.CodeCapabilityDisabled, Message: msg}
	case strings.HasPrefix(lower, strings.ToLower(browserproto.CodeClipboardDenied)+":"):
		return browserproto.ErrorPayload{Code: browserproto.CodeClipboardDenied, Message: msg}
	case strings.HasPrefix(lower, strings.ToLower(browserproto.CodeSessionNotFound)+":") ||
		strings.Contains(lower, "session not found") ||
		strings.Contains(msg, "会话不存在") ||
		strings.Contains(msg, "会话已结束") ||
		strings.Contains(msg, "会话空闲时间已到期") ||
		strings.Contains(msg, "断线保留时间已到期"):
		return browserproto.ErrorPayload{Code: browserproto.CodeSessionNotFound, Message: msg, Retryable: false}
	case strings.Contains(lower, "非法") || strings.Contains(lower, "invalid") ||
		strings.Contains(lower, "不支持") || strings.Contains(lower, "缺失") || strings.Contains(lower, "超过") || strings.Contains(lower, "超出") ||
		strings.Contains(lower, "有限") || strings.Contains(lower, "越界") || strings.Contains(lower, "过长") ||
		strings.Contains(lower, "未知") || strings.Contains(lower, "为空") || strings.Contains(lower, "不能") ||
		strings.Contains(msg, "空闲提醒"):
		return browserproto.ErrorPayload{Code: browserproto.CodeInvalidRequest, Message: msg}
	default:
		// Infrastructure errors from the Unix client may contain socket paths or other host
		// layout details. Worker-side validation errors are already sanitized and are
		// preserved by the explicit branches above; everything else stays generic here.
		return browserproto.ErrorPayload{Code: browserproto.CodeRuntimeUnavailable, Message: "浏览器服务暂不可用或连接异常", Retryable: true}
	}
}

func (s *Service) callWorkerSession(ctx context.Context, site *CompiledSite, workerSessionID string,
	kind browserproto.IPCKind, payload any, timeout time.Duration) error {
	if s.worker == nil {
		return errors.New("浏览器服务客户端未初始化")
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err := s.worker.CallSession(cctx, site, workerSessionID, kind, payload)
	return err
}

func (s *Service) syncWorkerSession(ctx context.Context, site *CompiledSite, workerSessionID string) (browserproto.OpenSessionResultPayload, error) {
	if s.worker == nil {
		return browserproto.OpenSessionResultPayload{}, errors.New("浏览器服务客户端未初始化")
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return s.worker.SyncSession(cctx, site, workerSessionID)
}

// forwardClientCommand validates one browser control envelope and forwards exactly one
// fixed-shape IPC payload. It returns touch=true only for real user activity.
func (s *Service) forwardClientCommand(ctx context.Context, p Principal, site *CompiledSite, snap SessionSnapshot,
	controllerID string, msg browserproto.ClientMessage) (bool, error) {
	if len(msg.TabID) > 64 || len(msg.DialogID) > 64 || len(msg.TransferID) > 96 {
		return false, errors.New("标识符长度超出协议上限")
	}
	if _, err := s.sessions.ValidateController(p, snap.ID, controllerID); err != nil {
		return false, err
	}
	if s.sessions.IdleWarningPending(snap.ID) &&
		msg.Type != browserproto.MsgContinue && msg.Type != browserproto.MsgFrameAck {
		return false, errIdleWarningPending
	}

	switch msg.Type {
	case browserproto.MsgPointer, browserproto.MsgWheel, browserproto.MsgKey, browserproto.MsgIME:
		if msg.TabID == "" {
			return false, errors.New("缺少 tabId")
		}
		input := browserproto.InputPayload{
			TabID: msg.TabID, Epoch: msg.Epoch, Action: msg.Action,
			Button: msg.Button, Buttons: msg.Buttons, ClickCount: msg.ClickCnt,
			X: msg.X, Y: msg.Y, DeltaX: msg.DeltaX, DeltaY: msg.DeltaY,
			Modifiers: msg.Modifiers, Key: msg.Key, Code: msg.Code, Text: msg.Text,
			KeyCode: msg.KeyCode, AutoRepeat: msg.AutoRepeat,
		}
		switch msg.Type {
		case browserproto.MsgPointer:
			if msg.Action != "down" && msg.Action != "up" && msg.Action != "move" {
				return false, fmt.Errorf("不支持的 pointer action %q", msg.Action)
			}
			if math.IsNaN(msg.X) || math.IsInf(msg.X, 0) || math.IsNaN(msg.Y) || math.IsInf(msg.Y, 0) {
				return false, errors.New("pointer 坐标必须为有限数值")
			}
			input.InputType = "pointer"
		case browserproto.MsgWheel:
			if math.IsNaN(msg.X) || math.IsInf(msg.X, 0) || math.IsNaN(msg.Y) || math.IsInf(msg.Y, 0) ||
				math.IsNaN(msg.DeltaX) || math.IsInf(msg.DeltaX, 0) || math.IsNaN(msg.DeltaY) || math.IsInf(msg.DeltaY, 0) {
				return false, errors.New("wheel 参数必须为有限数值")
			}
			input.InputType = "wheel"
		case browserproto.MsgKey:
			if msg.Action != "down" && msg.Action != "up" {
				return false, fmt.Errorf("不支持的 key action %q", msg.Action)
			}
			input.InputType = "key"
		case browserproto.MsgIME:
			if msg.Text == "" || len(msg.Text) > 512 {
				return false, errors.New("IME 文本为空或超过 512 字节上限")
			}
			if strings.ContainsAny(msg.Text, "\r\n") {
				return false, errors.New("IME 提交不允许包含换行符")
			}
			input.InputType = "ime"
		}
		if err := s.callWorkerSession(ctx, site, snap.WorkerSessionID, browserproto.IPCInput, input, 1500*time.Millisecond); err != nil {
			return false, err
		}
		// Pure mouse hover/move never extends the browser idle deadline or login lease (§5.4).
		if msg.Type == browserproto.MsgPointer && msg.Action == "move" {
			return false, nil
		}
		return true, nil

	case browserproto.MsgNavigate:
		if msg.TabID == "" {
			return false, errors.New("缺少 tabId")
		}
		switch msg.Action {
		case "back", "forward", "reload", "stop", "home":
		case "go":
			if strings.TrimSpace(msg.URL) == "" {
				return false, errors.New("导航目标不能为空")
			}
			if len(msg.URL) > 4096 {
				return false, errors.New("导航目标超过长度上限")
			}
			if _, _, _, err := site.ValidateNavigationTarget(msg.URL); err != nil {
				return false, err
			}
		default:
			return false, fmt.Errorf("不支持的 navigate action %q", msg.Action)
		}
		payload := browserproto.NavigatePayload{TabID: msg.TabID, Epoch: msg.Epoch, Action: msg.Action, URL: msg.URL}
		if err := s.callWorkerSession(ctx, site, snap.WorkerSessionID, browserproto.IPCNavigate, payload, 5*time.Second); err != nil {
			return false, err
		}
		return true, nil

	case browserproto.MsgTab:
		switch msg.Action {
		case "new", "activate", "close", "pauseStream", "resumeStream":
		default:
			return false, fmt.Errorf("不支持的 tab action %q", msg.Action)
		}
		payload := browserproto.TabControlPayload{TabID: msg.TabID, Epoch: msg.Epoch, Action: msg.Action}
		if err := s.callWorkerSession(ctx, site, snap.WorkerSessionID, browserproto.IPCTab, payload, 4*time.Second); err != nil {
			return false, err
		}
		return msg.Action != "pauseStream" && msg.Action != "resumeStream", nil

	case browserproto.MsgResize:
		if msg.Viewport == nil {
			return false, errors.New("缺少 viewport")
		}
		if err := msg.Viewport.Validate(); err != nil {
			return false, err
		}
		if math.IsNaN(msg.Zoom) || math.IsInf(msg.Zoom, 0) || (msg.Zoom != 0 && (msg.Zoom < 0.5 || msg.Zoom > 2.0)) {
			return false, errors.New("zoom 参数越界")
		}
		payload := browserproto.ResizePayload{Epoch: msg.Epoch, Viewport: *msg.Viewport, Zoom: msg.Zoom}
		if err := s.callWorkerSession(ctx, site, snap.WorkerSessionID, browserproto.IPCResize, payload, 4*time.Second); err != nil {
			return false, err
		}
		s.sessions.UpdateViewport(snap.ID, payload.Viewport)
		// Resize may be browser-layout driven, so it does not renew the login lease.
		return false, nil

	case browserproto.MsgContinue:
		if msg.Epoch == 0 {
			return false, errors.New("continue 缺少输入代次")
		}
		if !s.sessions.IdleWarningPending(snap.ID) {
			return false, errors.New("当前没有待确认的空闲提醒")
		}
		if (s.sessionValidator != nil && !s.sessionValidator(p.LeaseID)) || !s.isSiteStillAuthorized(p, site) {
			if closingSnap, transitioned := s.sessions.MarkClosing(snap.ID, "authorization_invalidated"); transitioned {
				go s.finalizeSessionClose(closingSnap, "续期校验权限失效")
			}
			return false, errAuthInvalidated
		}
		// The Worker re-checks the current frame/input epoch before renewing its own lease;
		// Console then atomically re-checks warning state, controller ownership, and deadline.
		payload := browserproto.ContinuePayload{Epoch: msg.Epoch}
		if err := s.callWorkerSession(ctx, site, snap.WorkerSessionID, browserproto.IPCContinue, payload, 2*time.Second); err != nil {
			return false, err
		}
		if _, err := s.sessions.ConfirmIdleContinue(p, snap.ID, controllerID); err != nil {
			return false, err
		}
		return true, nil

	case browserproto.MsgDialogResponse:
		if msg.DialogID == "" || msg.TabID == "" {
			return false, errors.New("缺少 dialogId 或 tabId")
		}
		if len(msg.PromptText) > 4096 {
			return false, errors.New("对话框输入超过长度上限")
		}
		payload := browserproto.DialogResponsePayload{
			DialogID: msg.DialogID, TabID: msg.TabID,
			Accept: msg.Accept, PromptText: msg.PromptText,
		}
		if err := s.callWorkerSession(ctx, site, snap.WorkerSessionID, browserproto.IPCDialogResponse, payload, 2*time.Second); err != nil {
			return false, err
		}
		return true, nil

	case browserproto.MsgFrameAck:
		if msg.TabID == "" || msg.Seq == 0 {
			return false, errors.New("frameAck 缺少 tabId 或 seq")
		}
		payload := browserproto.FrameAckPayload{TabID: msg.TabID, Epoch: msg.Epoch, Seq: msg.Seq}
		if err := s.callWorkerSession(ctx, site, snap.WorkerSessionID, browserproto.IPCFrameAck, payload, 1500*time.Millisecond); err != nil {
			return false, err
		}
		return false, nil

	case browserproto.MsgClipboardCopy:
		if !site.Capabilities.AllowClipboard {
			return false, errors.New("该站点未开启剪贴板能力")
		}
		if msg.TabID == "" {
			return false, errors.New("clipboardCopy 缺少 tabId")
		}
		payload := browserproto.ClipboardCopyPayload{TabID: msg.TabID, Epoch: msg.Epoch}
		if err := s.callWorkerSession(ctx, site, snap.WorkerSessionID, browserproto.IPCCopy, payload, 3*time.Second); err != nil {
			return false, err
		}
		return true, nil

	case browserproto.MsgClipboardPaste:
		if !site.Capabilities.AllowClipboard {
			return false, errors.New("该站点未开启剪贴板能力")
		}
		if msg.TabID == "" {
			return false, errors.New("clipboardPaste 缺少 tabId")
		}
		if msg.Text == "" {
			return false, errors.New("粘贴文本为空")
		}
		if len(msg.Text) > browserproto.DefaultClipboardMaxBytes {
			return false, errors.New("粘贴文本超过 16 KiB 上限")
		}
		payload := browserproto.ClipboardPastePayload{TabID: msg.TabID, Epoch: msg.Epoch, Text: msg.Text}
		if err := s.callWorkerSession(ctx, site, snap.WorkerSessionID, browserproto.IPCPaste, payload, 3*time.Second); err != nil {
			return false, err
		}
		return true, nil

	case browserproto.MsgCancelTransfer:
		if msg.TransferID == "" {
			return false, errors.New("cancelTransfer 缺少 transferId")
		}
		payload := browserproto.CancelTransferPayload{TransferID: msg.TransferID}
		if err := s.callWorkerSession(ctx, site, snap.WorkerSessionID, browserproto.IPCCancelTransfer, payload, 3*time.Second); err != nil {
			return false, err
		}
		return true, nil
	default:
		return false, fmt.Errorf("不支持的控制消息类型 %q", msg.Type)
	}
}
