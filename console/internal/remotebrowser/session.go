package remotebrowser

import (
	"errors"
	"sync"
	"time"

	"mooncell/console/internal/browserproto"
)

// SessionState enumerates the §5.4 lifecycle states.
type SessionState string

const (
	StateStarting SessionState = "starting"
	StateActive   SessionState = "active"
	StateDetached SessionState = "detached"
	StateClosing  SessionState = "closing"
	StateClosed   SessionState = "closed"
)

// Session represents one isolated remote Chromium session bound to
// UserID + LeaseID + SiteID + PolicyDigest + SessionID (§5.3 / §5.4).
type Session struct {
	ID              string
	WorkerSessionID string
	TraceID         string
	UserID          int64
	Username        string
	Role            string
	LeaseID         string
	SiteID          string
	PolicyDigest    string
	RequestID       string
	Viewport        browserproto.Viewport

	State          SessionState
	CreatedAt      time.Time
	LastActivityAt time.Time
	DetachedAt     time.Time
	WarningSentAt  time.Time
	IdleDeadline   time.Time

	HasController bool
	ControllerID  string

	prevDetachedAt  time.Time
	openingDone     chan struct{}
	openingFinished bool
	cleanupRetryAt  time.Time
	cleanupAttempts int

	cancelStart   func()
	closeStream   func(reason string)
	warningStream func(info browserproto.IdleWarningInfo)
}

// SessionSnapshot is a read-only view returned to API handlers without holding the manager lock.
type SessionSnapshot struct {
	ID              string
	WorkerSessionID string
	TraceID         string
	UserID          int64
	Username        string
	Role            string
	LeaseID         string
	SiteID          string
	PolicyDigest    string
	State           SessionState
	Recoverable     bool
	HasController   bool
	ControllerID    string `json:"-"`
	IdleDeadline    time.Time
	WarningSentAt   time.Time
	CreatedAt       time.Time
	DetachedAt      time.Time
	Viewport        browserproto.Viewport
	OpeningDone     <-chan struct{}
	CleanupRetryAt  time.Time
	CleanupAttempts int
}

var (
	ErrDraining           = errors.New("Console 正在自更新，暂停创建新远程浏览器会话")
	ErrQuotaExceeded      = errors.New("远程浏览器会话名额已满")
	ErrSessionConflict    = errors.New("请求冲突或会话已存在/已结束")
	ErrRevokeInProgress   = errors.New("站点权限正在变更，请稍后重试")
	ErrControllerConflict = errors.New("该会话已在其他窗口打开")
)

// ControllerCallbacks are owned by the single active stream controller. They are
// invoked outside the manager lock and must never block session lifecycle cleanup.
type ControllerCallbacks struct {
	OnClose       func(reason string)
	OnIdleWarning func(info browserproto.IdleWarningInfo)
}

// IdleWarningDispatch is a one-shot warning delivery captured after WarningSentAt
// has already been marked, so concurrent sweeps cannot duplicate it.
type IdleWarningDispatch struct {
	SessionID string
	Info      browserproto.IdleWarningInfo
	Send      func()
}

type idempotencyRecord struct {
	UserID    int64
	LeaseID   string
	SiteID    string
	SessionID string
	Viewport  browserproto.Viewport
	Closed    bool
	UpdatedAt time.Time
}

const (
	maxIdempotencyRecords = 4096
	idempotencyClosedTTL  = time.Hour
)

type revokeKey struct {
	UserID int64
	SiteID string
}

// SessionManager enforces quotas, idempotency, single-controller attachment,
// revoke fences, and atomic self-update draining under one lock (§5.3 / §5.4).
type SessionManager struct {
	mu                sync.Mutex
	cfg               Config
	draining          bool
	sessions          map[string]*Session
	idempotency       map[string]idempotencyRecord
	revokingUserSites map[revokeKey]int
	revokingUsers     map[int64]int
	nowFn             func() time.Time
}

// NewSessionManager creates a SessionManager configured with cfg.
func NewSessionManager(cfg Config) *SessionManager {
	return &SessionManager{
		cfg:               cfg,
		sessions:          make(map[string]*Session),
		idempotency:       make(map[string]idempotencyRecord),
		revokingUserSites: make(map[revokeKey]int),
		revokingUsers:     make(map[int64]int),
		nowFn:             time.Now,
	}
}

func (m *SessionManager) now() time.Time {
	if m.nowFn != nil {
		return m.nowFn()
	}
	return time.Now()
}

// Now exposes the manager clock for lifecycle decisions that must agree with
// MarkIdleWarnings/ConfirmIdleContinue, including deterministic tests.
func (m *SessionManager) Now() time.Time {
	return m.now()
}

// BeginDrain blocks new session creations and rejects self-update with ErrDraining
// if ANY session is starting, active, detached, or closing (§5.4 / A11).
func (m *SessionManager) BeginDrain() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.draining {
		return ErrDraining
	}
	if len(m.sessions) > 0 {
		return ErrSessionConflict
	}
	m.draining = true
	return nil
}

// EndDrain restores admission if self-update is aborted or rolled back (§5.4).
func (m *SessionManager) EndDrain() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.draining = false
}

// BlockUser blocks new session creation for all sites of userID during password reset,
// user deletion, or grant-update transactions (§5.3).
func (m *SessionManager) BlockUser(userID int64) {
	if userID <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.revokingUsers[userID]++
}

// UnblockUser releases a prior BlockUser fence.
func (m *SessionManager) UnblockUser(userID int64) {
	if userID <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.revokingUsers[userID] <= 1 {
		delete(m.revokingUsers, userID)
	} else {
		m.revokingUsers[userID]--
	}
}

// BlockUserSite blocks new session creation for (userID, siteID) before a grant-update tx commits (§5.3).
func (m *SessionManager) BlockUserSite(userID int64, siteID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.revokingUserSites[revokeKey{UserID: userID, SiteID: siteID}]++
}

// UnblockUserSite releases a prior BlockUserSite fence (called on tx commit or rollback).
func (m *SessionManager) UnblockUserSite(userID int64, siteID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := revokeKey{UserID: userID, SiteID: siteID}
	if m.revokingUserSites[k] <= 1 {
		delete(m.revokingUserSites, k)
	} else {
		m.revokingUserSites[k]--
	}
}

// Reserve allocates a quota slot in StateStarting or returns an existing idempotent session.
// Returns (snapshot, reused, err).
func (m *SessionManager) Reserve(p Principal, site *CompiledSite, requestID string, vp browserproto.Viewport) (SessionSnapshot, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.draining {
		return SessionSnapshot{}, false, ErrDraining
	}
	if m.revokingUsers[p.UserID] > 0 || m.revokingUserSites[revokeKey{UserID: p.UserID, SiteID: site.Policy.ID}] > 0 {
		return SessionSnapshot{}, false, ErrRevokeInProgress
	}

	// Idempotency check scoped to exact login (UserID + LeaseID) and requestId (§6).
	if requestID != "" {
		idemKey := p.LeaseID + ":" + requestID
		if rec, ok := m.idempotency[idemKey]; ok {
			if rec.UserID != p.UserID || rec.SiteID != site.Policy.ID || rec.Viewport != vp {
				return SessionSnapshot{}, false, ErrSessionConflict
			}
			if rec.Closed {
				return SessionSnapshot{}, false, ErrSessionConflict
			}
			if existing, alive := m.sessions[rec.SessionID]; alive && existing.State != StateClosing && existing.State != StateClosed {
				return snapshotOf(existing), true, nil
			}
			return SessionSnapshot{}, false, ErrSessionConflict
		}
	}

	// Reject duplicate live session for the same login + site.
	userCount := 0
	for _, s := range m.sessions {
		if s.UserID == p.UserID {
			userCount++
		}
		if s.UserID == p.UserID && s.LeaseID == p.LeaseID && s.SiteID == site.Policy.ID {
			return SessionSnapshot{}, false, ErrSessionConflict
		}
	}
	if len(m.sessions) >= m.cfg.MaxSessionsTotal || userCount >= m.cfg.MaxSessionsPerUser {
		return SessionSnapshot{}, false, ErrQuotaExceeded
	}

	now := m.now()
	m.pruneIdempotencyLocked(now)
	sess := &Session{
		ID:              "rbs_" + randomHex(12),
		WorkerSessionID: "ws_" + randomHex(16),
		TraceID:         NewTraceID(),
		UserID:          p.UserID,
		Username:        p.Username,
		Role:            p.Role,
		LeaseID:         p.LeaseID,
		SiteID:          site.Policy.ID,
		PolicyDigest:    site.PolicyDigest,
		RequestID:       requestID,
		Viewport:        vp,
		State:           StateStarting,
		CreatedAt:       now,
		LastActivityAt:  now,
		DetachedAt:      now, // Unattached startup also counts against reconnect_seconds (§5.1).
		IdleDeadline:    now.Add(time.Duration(m.cfg.IdleTimeoutMinutes) * time.Minute),
	}
	m.sessions[sess.ID] = sess
	if requestID != "" {
		m.idempotency[p.LeaseID+":"+requestID] = idempotencyRecord{
			UserID:    p.UserID,
			LeaseID:   p.LeaseID,
			SiteID:    site.Policy.ID,
			SessionID: sess.ID,
			Viewport:  vp,
			UpdatedAt: now,
		}
	}
	return snapshotOf(sess), false, nil
}

// BeginOpening registers startup cancellation and an opening-completion barrier before
// calling Worker OpenSession so concurrent close paths wait for OpenSession to finish
// before issuing CloseSession and releasing quota.
func (m *SessionManager) BeginOpening(sessionID string, cancel func()) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok || s.State != StateStarting || cancel == nil {
		return false
	}
	s.cancelStart = cancel
	if s.openingDone == nil {
		s.openingDone = make(chan struct{})
		s.openingFinished = false
	}
	return true
}

// FinishOpening signals that the in-flight Worker OpenSession call has returned.
func (m *SessionManager) FinishOpening(sessionID string) {
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	if !ok || s.openingDone == nil || s.openingFinished {
		m.mu.Unlock()
		return
	}
	s.openingFinished = true
	ch := s.openingDone
	m.mu.Unlock()
	close(ch)
}

// AbortReservation releases a pre-startup reservation (e.g. admission audit failure before
// Worker OpenSession) without marking its requestId permanently closed.
func (m *SessionManager) AbortReservation(sessionID string) {
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	if !ok {
		m.mu.Unlock()
		return
	}
	var ch chan struct{}
	if s.openingDone != nil && !s.openingFinished {
		s.openingFinished = true
		ch = s.openingDone
	}
	s.State = StateClosed
	if s.RequestID != "" {
		delete(m.idempotency, s.LeaseID+":"+s.RequestID)
	}
	delete(m.sessions, sessionID)
	m.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

// SetStartCancel registers cancellation for an in-flight Worker open operation.
// MarkClosing invokes it outside the manager lock; the Worker-side close request still
// remains authoritative because client context cancellation cannot cross Unix IPC by itself.
func (m *SessionManager) SetStartCancel(sessionID string, cancel func()) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok || s.State != StateStarting || cancel == nil {
		return false
	}
	s.cancelStart = cancel
	return true
}

// AcceptActivity atomically records real user activity only if the exact controller
// is still active, the session has not expired, and no idle warning won the race while
// the Worker was executing the command. Passive frames, frame acknowledgements, and
// application-level pings must never call this method.
func (m *SessionManager) AcceptActivity(p Principal, sessionID, controllerID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok || s.State != StateActive || !s.HasController || s.ControllerID != controllerID ||
		s.UserID != p.UserID || s.LeaseID != p.LeaseID {
		return false
	}
	now := m.now()
	if !now.Before(s.IdleDeadline) || !s.WarningSentAt.IsZero() {
		return false
	}
	s.LastActivityAt = now
	s.IdleDeadline = now.Add(time.Duration(m.cfg.IdleTimeoutMinutes) * time.Minute)
	return true
}

// UpdateViewport records the last accepted remote viewport so a reconnecting controller
// receives the actual worker geometry rather than the original launch-time size.
func (m *SessionManager) UpdateViewport(sessionID string, viewport browserproto.Viewport) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok || s.State == StateClosing || s.State == StateClosed {
		return false
	}
	s.Viewport = viewport
	return true
}

// MarkReady transitions a starting session to detached (ready for controller attachment).
func (m *SessionManager) MarkReady(sessionID string) (SessionSnapshot, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok || s.State != StateStarting {
		return SessionSnapshot{}, false
	}
	now := m.now()
	s.State = StateDetached
	s.DetachedAt = now
	s.cancelStart = nil
	return snapshotOf(s), true
}

// CurrentForLogin returns the current session for (UserID, LeaseID, siteID), if any (§6).
// Expired idle or detached sessions are excluded even before the periodic sweep runs.
func (m *SessionManager) CurrentForLogin(p Principal, siteID string) (SessionSnapshot, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for _, s := range m.sessions {
		if s.UserID == p.UserID && s.LeaseID == p.LeaseID && s.SiteID == siteID &&
			s.State != StateClosing && s.State != StateClosed {
			if !now.Before(s.IdleDeadline) || m.isReconnectExpiredLocked(s, now) {
				continue
			}
			return snapshotOf(s), true
		}
	}
	return SessionSnapshot{}, false
}

// GetForLogin returns a specific session only if owned by (UserID, LeaseID).
func (m *SessionManager) GetForLogin(p Principal, sessionID string) (SessionSnapshot, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok || s.UserID != p.UserID || s.LeaseID != p.LeaseID || s.State == StateClosed {
		return SessionSnapshot{}, false
	}
	return snapshotOf(s), true
}

func (m *SessionManager) isReconnectExpiredLocked(s *Session, now time.Time) bool {
	reconnectTTL := time.Duration(m.cfg.ReconnectSeconds) * time.Second
	return s.State == StateDetached && !s.DetachedAt.IsZero() && reconnectTTL > 0 && now.Sub(s.DetachedAt) > reconnectTTL
}

// AttachController binds a single WebSocket controller to sessionID (never preempts an active controller).
func (m *SessionManager) AttachController(p Principal, sessionID, controllerID string, callbacks ControllerCallbacks) (SessionSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok || s.UserID != p.UserID || s.LeaseID != p.LeaseID || s.State == StateClosing || s.State == StateClosed {
		return SessionSnapshot{}, errors.New("session not found")
	}
	if s.State == StateStarting {
		return SessionSnapshot{}, ErrSessionConflict
	}
	if s.HasController {
		return SessionSnapshot{}, ErrControllerConflict
	}
	now := m.now()
	if !now.Before(s.IdleDeadline) {
		return SessionSnapshot{}, errors.New("会话空闲时间已到期")
	}
	if m.isReconnectExpiredLocked(s, now) {
		return SessionSnapshot{}, errors.New("断线保留时间已到期")
	}
	s.prevDetachedAt = s.DetachedAt
	s.HasController = true
	s.ControllerID = controllerID
	s.closeStream = callbacks.OnClose
	s.warningStream = callbacks.OnIdleWarning
	s.State = StateActive
	s.DetachedAt = time.Time{}
	return snapshotOf(s), nil
}

// AbortAttachController rolls back an incomplete attachment (before WS handshake / Worker sync
// succeeded) and preserves the original DetachedAt timestamp so failed reconnect loops cannot
// extend reconnect_seconds indefinitely.
func (m *SessionManager) AbortAttachController(sessionID, controllerID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok || s.ControllerID != controllerID {
		return false
	}
	s.HasController = false
	s.ControllerID = ""
	s.closeStream = nil
	s.warningStream = nil
	if s.State == StateActive {
		s.State = StateDetached
		s.DetachedAt = s.prevDetachedAt
		if s.DetachedAt.IsZero() {
			s.DetachedAt = m.now()
		}
	}
	return true
}

// IsCurrentController reports whether controllerID currently owns sessionID in StateActive.
func (m *SessionManager) IsCurrentController(sessionID, controllerID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	return ok && s.State == StateActive && s.HasController && s.ControllerID == controllerID
}

// ValidateController re-checks exact login and live controller ownership before a
// security-sensitive control-plane operation. It does not refresh activity by itself.
func (m *SessionManager) ValidateController(p Principal, sessionID, controllerID string) (SessionSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok || s.UserID != p.UserID || s.LeaseID != p.LeaseID || s.State == StateClosing || s.State == StateClosed {
		return SessionSnapshot{}, errors.New("会话不存在或已结束")
	}
	if !s.HasController || s.ControllerID != controllerID {
		return SessionSnapshot{}, ErrControllerConflict
	}
	if !m.now().Before(s.IdleDeadline) {
		return SessionSnapshot{}, errors.New("会话空闲时间已到期")
	}
	return snapshotOf(s), nil
}

// IdleWarningPending reports whether ordinary input must be held until explicit continue.
func (m *SessionManager) IdleWarningPending(sessionID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	return ok && s.State == StateActive && !s.WarningSentAt.IsZero()
}

// CurrentIdleWarning returns the already-issued warning as observed by the manager clock.
// It is used when a replacement control connection attaches after the original warning.
func (m *SessionManager) CurrentIdleWarning(sessionID string) (browserproto.IdleWarningInfo, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok || s.WarningSentAt.IsZero() {
		return browserproto.IdleWarningInfo{}, false
	}
	now := m.now()
	if !now.Before(s.IdleDeadline) {
		return browserproto.IdleWarningInfo{}, false
	}
	remaining := s.IdleDeadline.Sub(now)
	remainingSec := int((remaining + time.Second - 1) / time.Second)
	if remainingSec < 1 {
		remainingSec = 1
	}
	return browserproto.IdleWarningInfo{DeadlineUnixMs: s.IdleDeadline.UnixMilli(), RemainingSec: remainingSec}, true
}

// ConfirmIdleContinue atomically validates the warning window, exact controller, and
// deadline, then slides the idle deadline. Expired sessions cannot be resurrected.
func (m *SessionManager) ConfirmIdleContinue(p Principal, sessionID, controllerID string) (SessionSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok || s.UserID != p.UserID || s.LeaseID != p.LeaseID || s.State != StateActive {
		return SessionSnapshot{}, errors.New("会话不存在或已结束")
	}
	if !s.HasController || s.ControllerID != controllerID {
		return SessionSnapshot{}, ErrControllerConflict
	}
	now := m.now()
	if s.WarningSentAt.IsZero() {
		return SessionSnapshot{}, errors.New("当前没有待确认的空闲提醒")
	}
	if !now.Before(s.IdleDeadline) {
		return SessionSnapshot{}, errors.New("空闲续期截止时间已过")
	}
	s.LastActivityAt = now
	s.IdleDeadline = now.Add(time.Duration(m.cfg.IdleTimeoutMinutes) * time.Minute)
	s.WarningSentAt = time.Time{}
	return snapshotOf(s), nil
}

// MarkIdleWarnings marks due active sessions once and returns non-blocking senders.
// The mark happens under the manager lock; actual WebSocket enqueue happens outside it.
func (m *SessionManager) MarkIdleWarnings(lead time.Duration) []IdleWarningDispatch {
	m.mu.Lock()
	type captured struct {
		sessionID string
		info      browserproto.IdleWarningInfo
		send      func(browserproto.IdleWarningInfo)
	}
	var due []captured
	now := m.now()
	for id, s := range m.sessions {
		if s.State != StateActive || !s.HasController || s.warningStream == nil || !s.WarningSentAt.IsZero() {
			continue
		}
		if !now.Before(s.IdleDeadline) || s.IdleDeadline.After(now.Add(lead)) {
			continue
		}
		remaining := s.IdleDeadline.Sub(now)
		remainingSec := int((remaining + time.Second - 1) / time.Second)
		if remainingSec < 1 {
			remainingSec = 1
		}
		s.WarningSentAt = now
		send := s.warningStream
		info := browserproto.IdleWarningInfo{
			DeadlineUnixMs: s.IdleDeadline.UnixMilli(),
			RemainingSec:   remainingSec,
		}
		due = append(due, captured{
			sessionID: id,
			info:      info,
			send:      send,
		})
	}
	m.mu.Unlock()

	out := make([]IdleWarningDispatch, 0, len(due))
	for _, item := range due {
		send := item.send
		info := item.info
		out = append(out, IdleWarningDispatch{
			SessionID: item.sessionID,
			Info:      info,
			Send: func() {
				send(info)
			},
		})
	}
	return out
}

// DetachController releases the active controller and enters StateDetached for reconnect_seconds (§5.4).
// It reports whether the caller still owned the controller; session close paths that already
// cleared ownership return false so transport cleanup does not issue redundant worker commands.
func (m *SessionManager) DetachController(sessionID, controllerID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok || s.ControllerID != controllerID {
		return false
	}
	s.HasController = false
	s.ControllerID = ""
	s.closeStream = nil
	s.warningStream = nil
	if s.State == StateActive {
		s.State = StateDetached
		s.DetachedAt = m.now()
	}
	return true
}

// MarkClosing transitions sessionID to StateClosing and triggers any active stream/start cancellation.
func (m *SessionManager) MarkClosing(sessionID, reason string) (SessionSnapshot, bool) {
	m.mu.Lock()
	s, ok := m.sessions[sessionID]
	if !ok || s.State == StateClosed {
		m.mu.Unlock()
		return SessionSnapshot{}, false
	}
	if s.State == StateClosing && (s.cleanupRetryAt.IsZero() || (reason != "user_closed" && reason != "shutdown" && m.now().Before(s.cleanupRetryAt))) {
		m.mu.Unlock()
		return SessionSnapshot{}, false
	}
	s.cleanupRetryAt = time.Time{}
	s.State = StateClosing
	cancelStart := s.cancelStart
	closeStream := s.closeStream
	s.closeStream = nil
	s.warningStream = nil
	s.HasController = false
	s.ControllerID = ""
	snap := snapshotOf(s)
	m.mu.Unlock()

	if cancelStart != nil {
		cancelStart()
	}
	if closeStream != nil {
		closeStream(reason)
	}
	return snap, true
}

// RetryCleanup keeps the closing session non-attachable and charged to quota.
func (m *SessionManager) RetryCleanup(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.sessions[id]; s != nil && s.State == StateClosing {
		s.cleanupRetryAt = m.now().Add(min(10*time.Second<<min(s.cleanupAttempts, 5), 5*time.Minute))
		s.cleanupAttempts++
	}
}

// Release frees the quota slot after Worker cleanup has confirmed process exit (§5.4).
func (m *SessionManager) Release(sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok {
		return
	}
	now := m.now()
	s.State = StateClosed
	if s.RequestID != "" {
		k := s.LeaseID + ":" + s.RequestID
		if rec, exists := m.idempotency[k]; exists {
			rec.Closed = true
			rec.UpdatedAt = now
			m.idempotency[k] = rec
		}
	}
	delete(m.sessions, sessionID)
	m.pruneIdempotencyLocked(now)
}

func (m *SessionManager) pruneIdempotencyLocked(now time.Time) {
	if len(m.idempotency) < 256 {
		return
	}
	for k, rec := range m.idempotency {
		if rec.Closed && !rec.UpdatedAt.IsZero() && now.Sub(rec.UpdatedAt) > idempotencyClosedTTL {
			delete(m.idempotency, k)
		}
	}
	for len(m.idempotency) > maxIdempotencyRecords {
		var oldestKey string
		var oldestTime time.Time
		for k, rec := range m.idempotency {
			if !rec.Closed {
				continue
			}
			if oldestKey == "" || rec.UpdatedAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = rec.UpdatedAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(m.idempotency, oldestKey)
	}
}

// ListSnapshots returns stable snapshots without changing session state. Lifecycle
// decisions that close a session must still win MarkClosing afterwards.
func (m *SessionManager) ListSnapshots() []SessionSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]SessionSnapshot, 0, len(m.sessions))
	for _, s := range m.sessions {
		out = append(out, snapshotOf(s))
	}
	return out
}

// CollectMatching returns snapshots of all sessions matching predicate and marks them closing.
func (m *SessionManager) CollectMatching(reason string, match func(*Session) bool) []SessionSnapshot {
	m.mu.Lock()
	var ids []string
	for id, s := range m.sessions {
		if match(s) {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()

	out := make([]SessionSnapshot, 0, len(ids))
	for _, id := range ids {
		if snap, ok := m.MarkClosing(id, reason); ok {
			out = append(out, snap)
		}
	}
	return out
}

// CountBySite returns current occupied session counts grouped by siteId.
func (m *SessionManager) CountBySite() map[string]int {
	m.mu.Lock()
	defer m.mu.Unlock()
	counts := make(map[string]int)
	for _, s := range m.sessions {
		counts[s.SiteID]++
	}
	return counts
}

func snapshotOf(s *Session) SessionSnapshot {
	return SessionSnapshot{
		ID:              s.ID,
		WorkerSessionID: s.WorkerSessionID,
		TraceID:         s.TraceID,
		UserID:          s.UserID,
		Username:        s.Username,
		Role:            s.Role,
		LeaseID:         s.LeaseID,
		SiteID:          s.SiteID,
		PolicyDigest:    s.PolicyDigest,
		State:           s.State,
		Recoverable:     s.State == StateDetached && !s.HasController,
		HasController:   s.HasController,
		ControllerID:    s.ControllerID,
		IdleDeadline:    s.IdleDeadline,
		WarningSentAt:   s.WarningSentAt,
		CreatedAt:       s.CreatedAt,
		DetachedAt:      s.DetachedAt,
		Viewport:        s.Viewport,
		OpeningDone:     s.openingDone,
		CleanupRetryAt:  s.cleanupRetryAt,
		CleanupAttempts: s.cleanupAttempts,
	}
}
