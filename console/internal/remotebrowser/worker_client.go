package remotebrowser

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"mooncell/console/internal/browserproto"
)

// SiteStatus matches one item in GET /api/remote-browser/status (§6).
type SiteStatus struct {
	SiteID         string                    `json:"siteId"`
	Connected      bool                      `json:"connected"`
	CheckedAt      int64                     `json:"checkedAt"`
	BrowserVersion string                    `json:"browserVersion"`
	Capabilities   browserproto.Capabilities `json:"capabilities"`
	Sessions       int                       `json:"sessions"`
	ErrorCode      string                    `json:"errorCode,omitempty"`
}

// ErrWorkerManagementClosed marks a Worker event-stream failure caused by loss of the
// site's management connection. Worker-owned sessions cannot survive that connection
// (the Worker reclaims them on EOF), so Console must finalize its session record instead
// of leaving a phantom session behind for a later restart.
var ErrWorkerManagementClosed = errors.New("worker management connection closed")

// ErrWorkerConsumerSlow marks a slow per-stream consumer detached from a healthy site mux.
// Unlike ErrWorkerManagementClosed, the Worker session itself is still alive and may be
// resumed within reconnect_seconds.
var ErrWorkerConsumerSlow = errors.New("worker event consumer queue full")

// WorkerEvent is one asynchronous event received from the site's persistent IPC mux.
// Exactly one of Event, Frame, or Err is meaningful.
type WorkerEvent struct {
	Event *browserproto.ServerEvent
	Frame []byte
	Err   error
}

// WorkerClient abstracts Console <-> mooncell-browser Unix-socket IPC so unit tests
// can inject protocol doubles without a live Chromium runtime (§10.3).
type WorkerClient interface {
	// ProbeSite checks worker connectivity, SO_PEERCRED, protocol version, and policy digest.
	// Must NOT launch Chromium (§6 GET /status).
	ProbeSite(ctx context.Context, site *CompiledSite) SiteStatus

	// OpenSession asks the site's Worker to start an isolated Chromium session.
	OpenSession(ctx context.Context, site *CompiledSite, req browserproto.OpenSessionPayload) (browserproto.OpenSessionResultPayload, error)

	// SyncSession returns current tab/viewport state for reconnecting controllers.
	SyncSession(ctx context.Context, site *CompiledSite, workerSessionID string) (browserproto.OpenSessionResultPayload, error)

	// CallSession sends one bounded session-scoped command and waits for its IPC response.
	// Payload structs are limited to browserproto types; raw CDP/script/path fields are impossible by design.
	CallSession(ctx context.Context, site *CompiledSite, workerSessionID string, kind browserproto.IPCKind, payload any) (json.RawMessage, error)

	// CloseSession asks the site's Worker to terminate the session and clean up its temp dir.
	CloseSession(ctx context.Context, site *CompiledSite, workerSessionID string) error

	// SubscribeSession subscribes to asynchronous events/frames for one worker session.
	// The returned cancel function also stops the client's lease heartbeat.
	SubscribeSession(ctx context.Context, site *CompiledSite, workerSessionID string) (<-chan WorkerEvent, func(), error)

	// Close shuts down pooled management connections.
	Close() error
}

// UnixWorkerClient implements the default persistent per-site multiplexed Unix-socket client (§2.1 / §6.2).
type UnixWorkerClient struct {
	mu           sync.Mutex
	dialTimeout  time.Duration
	skipPeerCred bool // ONLY true in explicit non-Linux local tests
	closing      bool
	onDisconnect func(siteID string)
	conns        map[string]*siteMuxConn
}

type muxResponse struct {
	env browserproto.IPCEnvelope
	err error
}

type siteMuxConn struct {
	site         *CompiledSite
	conn         *net.UnixConn
	highCh       chan []byte
	lowCh        chan []byte
	done         chan struct{}
	onDisconnect func()

	mu        sync.Mutex
	eventMu   sync.Mutex // serializes subscriber channel sends with subscription close
	pending   map[string]chan muxResponse
	subs      map[string]map[uint64]chan WorkerEvent
	closed    bool
	closeErr  error
	nextSubID atomic.Uint64
	closeOnce sync.Once
}

// NewUnixWorkerClient creates a UnixWorkerClient with conservative timeouts.
func NewUnixWorkerClient() *UnixWorkerClient {
	return &UnixWorkerClient{
		dialTimeout: 3 * time.Second,
		conns:       make(map[string]*siteMuxConn),
	}
}

// SetOnSiteDisconnect registers a callback invoked asynchronously when a site's
// persistent management connection drops unexpectedly so Console can immediately reap
// detached sessions that Worker reclaimed on EOF.
func (c *UnixWorkerClient) SetOnSiteDisconnect(fn func(siteID string)) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.onDisconnect = fn
	c.mu.Unlock()
}

// DisablePeerCredVerificationForNonLinuxTests explicitly disables peer-credential
// verification only on development-only non-Linux hosts. Linux production behavior
// cannot be weakened through this hook; it panics if called there.
func (c *UnixWorkerClient) DisablePeerCredVerificationForNonLinuxTests() {
	if runtime.GOOS == "linux" {
		panic("SO_PEERCRED verification cannot be disabled on Linux")
	}
	c.mu.Lock()
	c.skipPeerCred = true
	c.mu.Unlock()
}

func randomRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return "rq_" + hex.EncodeToString(b[:])
}

func (c *UnixWorkerClient) dialAndHandshake(ctx context.Context, site *CompiledSite) (*net.UnixConn, browserproto.HelloPayload, error) {
	if site == nil {
		return nil, browserproto.HelloPayload{}, errors.New("nil site")
	}
	expectedUID, err := LookupUID(site.Policy.WorkerUser)
	if err != nil {
		return nil, browserproto.HelloPayload{}, fmt.Errorf("%s: %w", browserproto.CodePeerCredMismatch, err)
	}
	dialer := net.Dialer{Timeout: c.dialTimeout}
	rawConn, err := dialer.DialContext(ctx, "unix", site.Policy.Socket)
	if err != nil {
		return nil, browserproto.HelloPayload{}, fmt.Errorf("%s: %w", browserproto.CodeRuntimeUnavailable, err)
	}
	uconn, ok := rawConn.(*net.UnixConn)
	if !ok {
		_ = rawConn.Close()
		return nil, browserproto.HelloPayload{}, errors.New("unexpected non-unix connection")
	}
	c.mu.Lock()
	skipPeerCred := c.skipPeerCred
	c.mu.Unlock()
	if !skipPeerCred {
		if err := VerifyPeerUID(uconn, expectedUID); err != nil {
			_ = uconn.Close()
			return nil, browserproto.HelloPayload{}, fmt.Errorf("%s: %w", browserproto.CodePeerCredMismatch, err)
		}
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = uconn.SetDeadline(dl)
	} else {
		_ = uconn.SetDeadline(time.Now().Add(5 * time.Second))
	}

	reqBody, err := json.Marshal(browserproto.IPCEnvelope{
		ProtocolVersion: browserproto.ProtocolVersion,
		RequestID:       "handshake",
		Kind:            browserproto.IPCHello,
		SiteID:          site.Policy.ID,
		PolicyDigest:    site.PolicyDigest,
	})
	if err != nil {
		_ = uconn.Close()
		return nil, browserproto.HelloPayload{}, err
	}
	if err := browserproto.WriteLengthPrefixed(uconn, reqBody, browserproto.MaxIPCMessageBytes); err != nil {
		_ = uconn.Close()
		return nil, browserproto.HelloPayload{}, err
	}
	respBytes, err := browserproto.ReadLengthPrefixed(uconn, browserproto.MaxIPCMessageBytes)
	if err != nil {
		_ = uconn.Close()
		return nil, browserproto.HelloPayload{}, err
	}
	var env browserproto.IPCEnvelope
	if err := browserproto.DecodeStrictJSON(respBytes, &env); err != nil {
		_ = uconn.Close()
		return nil, browserproto.HelloPayload{}, fmt.Errorf("%s: %w", browserproto.CodeProtocolMismatch, err)
	}
	if env.Error != nil {
		_ = uconn.Close()
		return nil, browserproto.HelloPayload{}, fmt.Errorf("%s: %s", env.Error.Code, env.Error.Message)
	}
	var hello browserproto.HelloPayload
	if err := browserproto.DecodeStrictJSON(env.Payload, &hello); err != nil {
		_ = uconn.Close()
		return nil, browserproto.HelloPayload{}, fmt.Errorf("%s: %w", browserproto.CodeProtocolMismatch, err)
	}
	if hello.ProtocolVersion != browserproto.ProtocolVersion {
		_ = uconn.Close()
		return nil, browserproto.HelloPayload{}, fmt.Errorf("%s: worker version %d != %d",
			browserproto.CodeProtocolMismatch, hello.ProtocolVersion, browserproto.ProtocolVersion)
	}
	if hello.SiteID != site.Policy.ID || hello.PolicyDigest != site.PolicyDigest {
		_ = uconn.Close()
		return nil, browserproto.HelloPayload{}, fmt.Errorf("%s: worker site/policy mismatch", browserproto.CodePolicyMismatch)
	}
	_ = uconn.SetDeadline(time.Time{})
	return uconn, hello, nil
}

func (c *UnixWorkerClient) connForSite(ctx context.Context, site *CompiledSite) (*siteMuxConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return nil, errors.New("worker client closed")
	}
	if existing := c.conns[site.Policy.ID]; existing != nil && !existing.isClosed() {
		c.mu.Unlock()
		return existing, nil
	}
	c.mu.Unlock()

	// Connect outside the client mutex so one slow site cannot block another site's admission.
	uconn, _, err := c.dialAndHandshake(ctx, site)
	if err != nil {
		return nil, err
	}
	var mux *siteMuxConn
	mux = newSiteMuxConn(site, uconn, func() {
		c.handleMuxClosed(site.Policy.ID, mux)
	})

	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		mux.closeWithoutNotify(errors.New("worker client closed"))
		return nil, errors.New("worker client closed")
	}
	if existing := c.conns[site.Policy.ID]; existing != nil && !existing.isClosed() {
		c.mu.Unlock()
		mux.closeWithoutNotify(errors.New("duplicate site connection"))
		return existing, nil
	}
	c.conns[site.Policy.ID] = mux
	c.mu.Unlock()
	mux.start()
	return mux, nil
}

func (c *UnixWorkerClient) handleMuxClosed(siteID string, closedMux *siteMuxConn) {
	c.mu.Lock()
	if c.conns[siteID] == closedMux {
		delete(c.conns, siteID)
	}
	notify := !c.closing
	cb := c.onDisconnect
	c.mu.Unlock()
	if notify && cb != nil {
		go cb(siteID)
	}
}

func newSiteMuxConn(site *CompiledSite, conn *net.UnixConn, onDisconnect func()) *siteMuxConn {
	return &siteMuxConn{
		site:         site,
		conn:         conn,
		highCh:       make(chan []byte, 256),
		lowCh:        make(chan []byte, 8),
		done:         make(chan struct{}),
		onDisconnect: onDisconnect,
		pending:      make(map[string]chan muxResponse),
		subs:         make(map[string]map[uint64]chan WorkerEvent),
	}
}

func (m *siteMuxConn) start() {
	go m.writeLoop()
	go m.readLoop()
}

func (m *siteMuxConn) isClosed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

func (m *siteMuxConn) close(err error) {
	m.closeInternal(err, true)
}

func (m *siteMuxConn) closeWithoutNotify(err error) {
	m.closeInternal(err, false)
}

func (m *siteMuxConn) closeInternal(err error, notify bool) {
	if err == nil {
		err = errors.New("worker management connection closed")
	}
	m.closeOnce.Do(func() {
		streamErr := fmt.Errorf("%w: %w", ErrWorkerManagementClosed, err)
		m.mu.Lock()
		m.closed = true
		m.closeErr = err
		pending := m.pending
		m.pending = make(map[string]chan muxResponse)
		subs := m.subs
		m.subs = make(map[string]map[uint64]chan WorkerEvent)
		close(m.done)
		m.mu.Unlock()
		_ = m.conn.Close()
		for _, ch := range pending {
			ch <- muxResponse{err: err}
		}
		m.eventMu.Lock()
		for _, byID := range subs {
			for _, ch := range byID {
				deliverTerminalEvent(ch, WorkerEvent{Err: streamErr})
				close(ch)
			}
		}
		m.eventMu.Unlock()
		if notify && m.onDisconnect != nil {
			m.onDisconnect()
		}
	})
}

// deliverTerminalEvent guarantees a buffered subscriber channel receives its terminal error
// even when full by evicting at most one stale buffered item before writing. Must be called
// while holding eventMu.
func deliverTerminalEvent(ch chan WorkerEvent, ev WorkerEvent) {
	select {
	case ch <- ev:
		return
	default:
	}
	select {
	case <-ch:
	default:
	}
	select {
	case ch <- ev:
	default:
	}
}

func (m *siteMuxConn) writeLoop() {
	for {
		select {
		case body := <-m.highCh:
			if !m.writePacket(body) {
				return
			}
			continue
		default:
		}
		select {
		case body := <-m.highCh:
			if !m.writePacket(body) {
				return
			}
		case body := <-m.lowCh:
			if !m.writePacket(body) {
				return
			}
		case <-m.done:
			return
		}
	}
}

func (m *siteMuxConn) writePacket(body []byte) bool {
	_ = m.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := browserproto.WriteLengthPrefixed(m.conn, body, browserproto.MaxIPCMessageBytes); err != nil {
		m.close(err)
		return false
	}
	return true
}

func (m *siteMuxConn) enqueue(body []byte, high bool) error {
	m.mu.Lock()
	closed := m.closed
	err := m.closeErr
	m.mu.Unlock()
	if closed {
		return err
	}
	ch := m.lowCh
	if high {
		ch = m.highCh
	}
	select {
	case ch <- body:
		return nil
	case <-m.done:
		return errors.New("worker management connection closed")
	default:
		err := errors.New("worker management connection write queue full")
		m.close(err)
		return err
	}
}

func (m *siteMuxConn) readLoop() {
	for {
		raw, err := browserproto.ReadLengthPrefixed(m.conn, browserproto.MaxIPCMessageBytes)
		if err != nil {
			m.close(err)
			return
		}
		var env browserproto.IPCEnvelope
		if err := browserproto.DecodeStrictJSON(raw, &env); err != nil {
			m.close(fmt.Errorf("%s: %w", browserproto.CodeProtocolMismatch, err))
			return
		}
		if env.ProtocolVersion != browserproto.ProtocolVersion || env.SiteID != m.site.Policy.ID || env.PolicyDigest != m.site.PolicyDigest {
			m.close(errors.New("worker response protocol/site/policy mismatch"))
			return
		}
		if env.RequestID != "" {
			m.mu.Lock()
			ch, ok := m.pending[env.RequestID]
			if ok {
				delete(m.pending, env.RequestID)
			}
			m.mu.Unlock()
			if ok {
				ch <- muxResponse{env: env}
			}
			continue
		}
		switch env.Kind {
		case browserproto.IPCFrame:
			if len(env.BinaryFrame) > 0 {
				m.dispatchWorkerEvent(env.WorkerSessionID, WorkerEvent{Frame: append([]byte(nil), env.BinaryFrame...)})
			}
		case browserproto.IPCEvent:
			var ev browserproto.ServerEvent
			if err := browserproto.DecodeStrictJSON(env.Payload, &ev); err == nil {
				m.dispatchWorkerEvent(env.WorkerSessionID, WorkerEvent{Event: &ev})
			}
		}
	}
}

func (m *siteMuxConn) dispatchWorkerEvent(workerSessionID string, ev WorkerEvent) {
	m.eventMu.Lock()
	defer m.eventMu.Unlock()
	type target struct {
		id uint64
		ch chan WorkerEvent
	}
	m.mu.Lock()
	targets := make([]target, 0, len(m.subs[workerSessionID]))
	for id, ch := range m.subs[workerSessionID] {
		targets = append(targets, target{id: id, ch: ch})
	}
	m.mu.Unlock()
	for _, tgt := range targets {
		select {
		case tgt.ch <- ev:
		default:
			// Binary screen frames are intentionally lossy under backpressure: dropping
			// a frame must never detach a live controller or kill the remote browser session.
			if len(ev.Frame) > 0 && ev.Event == nil && ev.Err == nil {
				continue
			}
			// A wedged controller unable to drain control events must not block or kill
			// unrelated sessions sharing this site mux. Detach only that subscription and
			// deliver ErrWorkerConsumerSlow so the WS bridge detaches cleanly without killing
			// the underlying Worker session.
			m.mu.Lock()
			if byID := m.subs[workerSessionID]; byID != nil {
				if current, ok := byID[tgt.id]; ok && current == tgt.ch {
					delete(byID, tgt.id)
					if len(byID) == 0 {
						delete(m.subs, workerSessionID)
					}
				} else {
					tgt.ch = nil
				}
			} else {
				tgt.ch = nil
			}
			m.mu.Unlock()
			if tgt.ch != nil {
				deliverTerminalEvent(tgt.ch, WorkerEvent{Err: ErrWorkerConsumerSlow})
				close(tgt.ch)
			}
			continue
		}
	}
}

func (m *siteMuxConn) call(ctx context.Context, kind browserproto.IPCKind, workerSessionID string, payload any) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var raw json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		raw = b
	}
	requestID := randomRequestID()
	envBytes, err := json.Marshal(browserproto.IPCEnvelope{
		ProtocolVersion: browserproto.ProtocolVersion,
		RequestID:       requestID,
		Kind:            kind,
		SiteID:          m.site.Policy.ID,
		PolicyDigest:    m.site.PolicyDigest,
		WorkerSessionID: workerSessionID,
		Payload:         raw,
	})
	if err != nil {
		return nil, err
	}
	respCh := make(chan muxResponse, 1)
	m.mu.Lock()
	if m.closed {
		err := m.closeErr
		m.mu.Unlock()
		return nil, err
	}
	m.pending[requestID] = respCh
	m.mu.Unlock()
	if err := m.enqueue(envBytes, kind != browserproto.IPCFrame); err != nil {
		m.mu.Lock()
		delete(m.pending, requestID)
		m.mu.Unlock()
		return nil, err
	}
	select {
	case resp := <-respCh:
		if resp.err != nil {
			return nil, resp.err
		}
		if resp.env.Error != nil {
			return nil, fmt.Errorf("%s: %s", resp.env.Error.Code, resp.env.Error.Message)
		}
		return resp.env.Payload, nil
	case <-ctx.Done():
		m.mu.Lock()
		delete(m.pending, requestID)
		m.mu.Unlock()
		return nil, ctx.Err()
	case <-m.done:
		return nil, errors.New("worker management connection closed")
	}
}

// ProbeSite verifies worker identity/protocol/policy on the persistent per-site mux.
func (c *UnixWorkerClient) ProbeSite(ctx context.Context, site *CompiledSite) SiteStatus {
	st := SiteStatus{SiteID: site.Policy.ID, Capabilities: site.Capabilities}
	mux, err := c.connForSite(ctx, site)
	if err != nil {
		st.ErrorCode = classifyWorkerError(err)
		return st
	}
	raw, err := mux.call(ctx, browserproto.IPCHello, "", nil)
	if err != nil {
		st.ErrorCode = classifyWorkerError(err)
		return st
	}
	var hello browserproto.HelloPayload
	if err := browserproto.DecodeStrictJSON(raw, &hello); err != nil {
		st.ErrorCode = browserproto.CodeProtocolMismatch
		return st
	}
	st.Connected = true
	st.CheckedAt = hello.CheckedAtUnixMs
	st.BrowserVersion = hello.BrowserVersion
	st.Capabilities = hello.Capabilities
	st.Sessions = hello.ActiveSessions
	return st
}

// OpenSession sends IPCOpen over the site's persistent multiplexed connection.
func (c *UnixWorkerClient) OpenSession(ctx context.Context, site *CompiledSite, req browserproto.OpenSessionPayload) (browserproto.OpenSessionResultPayload, error) {
	mux, err := c.connForSite(ctx, site)
	if err != nil {
		return browserproto.OpenSessionResultPayload{}, err
	}
	raw, err := mux.call(ctx, browserproto.IPCOpen, req.WorkerSessionID, req)
	if err != nil {
		return browserproto.OpenSessionResultPayload{}, err
	}
	var out browserproto.OpenSessionResultPayload
	if err := browserproto.DecodeStrictJSON(raw, &out); err != nil {
		return browserproto.OpenSessionResultPayload{}, fmt.Errorf("%s: %w", browserproto.CodeProtocolMismatch, err)
	}
	return out, nil
}

// SyncSession returns the worker-authoritative tab state after reconnect.
func (c *UnixWorkerClient) SyncSession(ctx context.Context, site *CompiledSite, workerSessionID string) (browserproto.OpenSessionResultPayload, error) {
	mux, err := c.connForSite(ctx, site)
	if err != nil {
		return browserproto.OpenSessionResultPayload{}, err
	}
	raw, err := mux.call(ctx, browserproto.IPCSync, workerSessionID, nil)
	if err != nil {
		return browserproto.OpenSessionResultPayload{}, err
	}
	var out browserproto.OpenSessionResultPayload
	if err := browserproto.DecodeStrictJSON(raw, &out); err != nil {
		return browserproto.OpenSessionResultPayload{}, fmt.Errorf("%s: %w", browserproto.CodeProtocolMismatch, err)
	}
	return out, nil
}

// CallSession sends a typed command to one session on the site's persistent mux.
func (c *UnixWorkerClient) CallSession(ctx context.Context, site *CompiledSite, workerSessionID string, kind browserproto.IPCKind, payload any) (json.RawMessage, error) {
	mux, err := c.connForSite(ctx, site)
	if err != nil {
		return nil, err
	}
	return mux.call(ctx, kind, workerSessionID, payload)
}

// CloseSession asks the Worker to terminate and clean up one session.
func (c *UnixWorkerClient) CloseSession(ctx context.Context, site *CompiledSite, workerSessionID string) error {
	mux, err := c.connForSite(ctx, site)
	if err != nil {
		return err
	}
	_, err = mux.call(ctx, browserproto.IPCClose, workerSessionID, nil)
	return err
}

// SubscribeSession subscribes to events/frames and starts a lightweight lease heartbeat.
func (c *UnixWorkerClient) SubscribeSession(ctx context.Context, site *CompiledSite, workerSessionID string) (<-chan WorkerEvent, func(), error) {
	mux, err := c.connForSite(ctx, site)
	if err != nil {
		return nil, nil, err
	}
	ch := make(chan WorkerEvent, 32)
	subID := mux.nextSubID.Add(1)
	mux.mu.Lock()
	if mux.closed {
		err := mux.closeErr
		mux.mu.Unlock()
		return nil, nil, err
	}
	if mux.subs[workerSessionID] == nil {
		mux.subs[workerSessionID] = make(map[uint64]chan WorkerEvent)
	}
	mux.subs[workerSessionID][subID] = ch
	mux.mu.Unlock()

	leaseCtx, leaseCancel := context.WithCancel(context.Background())
	cancel := func() {
		leaseCancel()
		mux.eventMu.Lock()
		mux.mu.Lock()
		var chToClose chan WorkerEvent
		if byID := mux.subs[workerSessionID]; byID != nil {
			if existing, ok := byID[subID]; ok {
				chToClose = existing
				delete(byID, subID)
			}
			if len(byID) == 0 {
				delete(mux.subs, workerSessionID)
			}
		}
		mux.mu.Unlock()
		if chToClose != nil {
			close(chToClose)
		}
		mux.eventMu.Unlock()
	}
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-leaseCtx.Done():
				return
			case <-mux.done:
				return
			case <-ticker.C:
				callCtx, cancelCall := context.WithTimeout(context.Background(), 2*time.Second)
				_, err := mux.call(callCtx, browserproto.IPCLeaseRenew, workerSessionID, nil)
				cancelCall()
				if err != nil && classifyWorkerError(err) == browserproto.CodeSessionNotFound {
					return
				}
			}
		}
	}()
	return ch, cancel, nil
}

// Close releases all pooled management connections.
func (c *UnixWorkerClient) Close() error {
	c.mu.Lock()
	c.closing = true
	conns := c.conns
	c.conns = make(map[string]*siteMuxConn)
	c.mu.Unlock()
	for _, conn := range conns {
		conn.closeWithoutNotify(errors.New("console shutdown"))
	}
	return nil
}

func classifyWorkerError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	for _, code := range []string{
		browserproto.CodePeerCredMismatch,
		browserproto.CodeProtocolMismatch,
		browserproto.CodePolicyMismatch,
		browserproto.CodeRuntimeUnavailable,
		browserproto.CodeSessionNotFound,
	} {
		if len(msg) >= len(code) && msg[:len(code)] == code {
			return code
		}
	}
	return browserproto.CodeRuntimeUnavailable
}
