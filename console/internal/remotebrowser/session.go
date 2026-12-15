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

	cancelStart func()
	closeStream func(reason string)
}

// SessionSnapshot is a read-only view returned to API handlers without holding the manager lock.
type SessionSnapshot struct {
	ID              string
	WorkerSessionID string
	TraceID         string
	UserID          int64
	Username        string
	LeaseID         string
	SiteID          string
	PolicyDigest    string
	State           SessionState
	Recoverable     bool
	HasController   bool
	IdleDeadline    time.Time
	Viewport        browserproto.Viewport
}

var (
	ErrDraining           = errors.New("Console 正在自更新，暂停创建新远程浏览器会话")
	ErrQuotaExceeded      = errors.New("远程浏览器会话名额已满")
	ErrSessionConflict    = errors.New("请求冲突或会话已存在/已结束")
	ErrRevokeInProgress   = errors.New("站点权限正在变更，请稍后重试")
	ErrControllerConflict = errors.New("该会话已在其他窗口打开")
)

type idempotencyRecord struct {
	UserID    int64
	LeaseID   string
	SiteID    string
	SessionID string
	Viewport  browserproto.Viewport
	Closed    bool
}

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
	sess := &Session{
		ID:              "rbs_" + randomHex(12),
		WorkerSessionID: "ws_" + randomHex(16),
		TraceID:         NewTraceID(),
		UserID:          p.UserID,
		Username:        p.Username,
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
		}
	}
	return snapshotOf(sess), false, nil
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

// TouchActivity records accepted real user activity and slides the browser-session
// idle deadline. Passive frames, frame acknowledgements, and application-level pings
// must never call this method; only validated input/navigation/continue commands may.
func (m *SessionManager) TouchActivity(sessionID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok || s.State == StateClosing || s.State == StateClosed {
		return false
	}
	now := m.now()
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
func (m *SessionManager) CurrentForLogin(p Principal, siteID string) (SessionSnapshot, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
		if s.UserID == p.UserID && s.LeaseID == p.LeaseID && s.SiteID == siteID &&
			s.State != StateClosing && s.State != StateClosed {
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

// AttachController binds a single WebSocket controller to sessionID (never preempts an active controller).
func (m *SessionManager) AttachController(p Principal, sessionID, controllerID string, closeFn func(reason string)) (SessionSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok || s.UserID != p.UserID || s.LeaseID != p.LeaseID || s.State == StateClosing || s.State == StateClosed {
		return SessionSnapshot{}, errors.New("session not found")
	}
	if s.HasController {
		return SessionSnapshot{}, ErrControllerConflict
	}
	s.HasController = true
	s.ControllerID = controllerID
	s.closeStream = closeFn
	s.State = StateActive
	s.DetachedAt = time.Time{}
	return snapshotOf(s), nil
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
	alreadyClosing := s.State == StateClosing
	s.State = StateClosing
	cancelStart := s.cancelStart
	closeStream := s.closeStream
	s.closeStream = nil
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
	return snap, !alreadyClosing
}

// Release frees the quota slot after Worker cleanup has confirmed process exit (§5.4).
func (m *SessionManager) Release(sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[sessionID]
	if !ok {
		return
	}
	s.State = StateClosed
	if s.RequestID != "" {
		k := s.LeaseID + ":" + s.RequestID
		if rec, exists := m.idempotency[k]; exists {
			rec.Closed = true
			m.idempotency[k] = rec
		}
	}
	delete(m.sessions, sessionID)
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
		LeaseID:         s.LeaseID,
		SiteID:          s.SiteID,
		PolicyDigest:    s.PolicyDigest,
		State:           s.State,
		Recoverable:     s.State == StateDetached && !s.HasController,
		HasController:   s.HasController,
		IdleDeadline:    s.IdleDeadline,
		Viewport:        s.Viewport,
	}
}
