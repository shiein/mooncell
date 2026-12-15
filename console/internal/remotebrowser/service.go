package remotebrowser

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"mooncell/console/internal/browserproto"
)

// Service coordinates Console-side remote browser configuration, authorization,
// sessions, audit logging, and per-site Worker communication.
type Service struct {
	db          *sql.DB
	cfg         Config
	catalog     *SiteCatalog
	originGuard *OriginGuard
	sessions    *SessionManager
	worker      WorkerClient
	initErr     error

	sessionValidator func(leaseID string) bool
	touchSession     func(leaseID string)

	stopOnce sync.Once
	stopCh   chan struct{}
}

// NewService builds a Service from Console's SQLite DB and [remote_browser] config.
// When cfg.Enabled is false, the service stays inert and does not read sites_file (§5.1).
// When cfg.Enabled is true and config/sites_file is invalid, Service fails closed
// (records initErr, reports unavailable) rather than crashing unrelated Mooncell modules (§2 / §6.1).
func NewService(db *sql.DB, cfg Config) *Service {
	unixWorker := NewUnixWorkerClient()
	s := &Service{
		db:       db,
		cfg:      cfg,
		sessions: NewSessionManager(cfg),
		worker:   unixWorker,
		stopCh:   make(chan struct{}),
	}
	unixWorker.SetOnSiteDisconnect(s.handleWorkerSiteDisconnected)
	if !cfg.Enabled {
		return s
	}
	if err := cfg.Validate(); err != nil {
		s.initErr = err
		log.Printf("[remote-browser] 配置校验失败，模块已降级为不可用: %v", err)
		return s
	}
	guard, err := NewOriginGuard(cfg.PublicOrigin, cfg.TrustedProxies)
	if err != nil {
		s.initErr = err
		log.Printf("[remote-browser] public_origin 初始化失败，模块已降级为不可用: %v", err)
		return s
	}
	s.originGuard = guard

	cat, err := LoadSitesFile(cfg.SitesFile)
	if err != nil {
		s.initErr = err
		log.Printf("[remote-browser] 加载站点策略失败，模块已降级为不可用: %v", err)
		return s
	}
	s.catalog = cat
	return s
}

// Enabled reports whether the remote browser feature flag is turned on in config.toml.
func (s *Service) Enabled() bool {
	return s != nil && s.cfg.Enabled
}

// Ready reports whether the module is enabled AND passed configuration/sites validation.
func (s *Service) Ready() bool {
	return s.Enabled() && s.initErr == nil && s.catalog != nil && s.originGuard != nil
}

// InitError returns any startup configuration/policy error (for admin diagnostics).
func (s *Service) InitError() error {
	if s == nil {
		return nil
	}
	return s.initErr
}

// Catalog returns the compiled read-only SiteCatalog (nil if disabled or init failed).
func (s *Service) Catalog() *SiteCatalog {
	if s == nil {
		return nil
	}
	return s.catalog
}

// SetWorkerClient allows tests to inject a fake WorkerClient.
func (s *Service) SetWorkerClient(w WorkerClient) {
	if s != nil && w != nil {
		s.worker = w
		if uw, ok := w.(*UnixWorkerClient); ok {
			uw.SetOnSiteDisconnect(s.handleWorkerSiteDisconnected)
		}
	}
}

// SetSessionValidator injects store.loginSessionActive for periodic session-validity sweeps (§5.4).
func (s *Service) SetSessionValidator(fn func(leaseID string) bool) {
	if s != nil {
		s.sessionValidator = fn
	}
}

// SetTouchSession injects store.touchLeaseSession for throttled user-activity renewal (§5.4).
func (s *Service) SetTouchSession(fn func(leaseID string)) {
	if s != nil {
		s.touchSession = fn
	}
}

// VisibleForUser determines features.remoteBrowser visibility (§5.3):
//   - Disabled: always false.
//   - Admin: true when enabled (even if initErr != nil, so admin can view diagnostics).
//   - Regular user: true only when ready AND user holds at least one valid current-digest grant.
func (s *Service) VisibleForUser(userID int64, isAdmin bool) bool {
	if !s.Enabled() {
		return false
	}
	if isAdmin {
		return true
	}
	if !s.Ready() || userID <= 0 {
		return false
	}
	ok, err := HasValidGrant(s.db, userID, s.catalog)
	return err == nil && ok
}

// Start launches the periodic lifecycle sweep: 1s in-memory deadline/warning/reconnect checks
// (zero DB I/O) and 5s login-session & site-grant validation (§5.4).
func (s *Service) Start() {
	if !s.Enabled() {
		return
	}
	go func() {
		fastTicker := time.NewTicker(time.Second)
		authTicker := time.NewTicker(5 * time.Second)
		defer fastTicker.Stop()
		defer authTicker.Stop()
		for {
			select {
			case <-s.stopCh:
				return
			case <-fastTicker.C:
				s.sweepInMemory()
			case <-authTicker.C:
				s.sweepAuthorization()
			}
		}
	}()
}

func (s *Service) idleWarningLead() time.Duration {
	idleTimeout := time.Duration(s.cfg.IdleTimeoutMinutes) * time.Minute
	if idleTimeout <= 0 {
		return idleWarningLeadTime
	}
	if lead := idleTimeout / 3; lead < idleWarningLeadTime {
		return lead
	}
	return idleWarningLeadTime
}

func (s *Service) handleWorkerSiteDisconnected(siteID string) {
	if s == nil || s.sessions == nil || siteID == "" {
		return
	}
	// Worker reclaims all sessions owned by a management connection when that Unix socket closes.
	// Reap active/detached sessions on this site immediately so quota is freed and ghost sessions
	// cannot linger in StateDetached until reconnect_seconds expires.
	snaps := s.sessions.CollectMatching("worker_disconnected", func(sess *Session) bool {
		return sess.SiteID == siteID && (sess.State == StateDetached || sess.State == StateActive)
	})
	for _, snap := range snaps {
		go s.finalizeSessionClose(snap, "浏览器服务连接断开回收")
	}
}

func (s *Service) dispatchIdleWarnings() {
	if s.sessions == nil {
		return
	}
	for _, dispatch := range s.sessions.MarkIdleWarnings(s.idleWarningLead()) {
		if dispatch.Send != nil {
			dispatch.Send()
		}
	}
}

func (s *Service) sweepSessions() {
	s.sweepInMemory()
	s.sweepAuthorization()
}

// sweepInMemory evaluates idle warnings, idle deadlines, startup timeouts, and reconnect
// windows purely from in-memory state (zero SQLite I/O) so expired sessions close their
// WebSocket and start Worker reclamation immediately rather than lingering between 5s ticks.
func (s *Service) sweepInMemory() {
	if s.sessions == nil {
		return
	}
	s.dispatchIdleWarnings()

	now := s.sessions.Now()
	reconnectTTL := time.Duration(s.cfg.ReconnectSeconds) * time.Second
	startupTTL := time.Duration(s.cfg.StartupTimeoutSeconds) * time.Second
	for _, snap := range s.sessions.ListSnapshots() {
		reason := ""
		auditResult := ""
		switch {
		case !now.Before(snap.IdleDeadline):
			reason = "idle_expired"
			auditResult = "空闲到期回收"
		case snap.State == StateStarting && now.Sub(snap.CreatedAt) > startupTTL:
			reason = "startup_timeout"
			auditResult = "启动超时回收"
		case snap.State == StateDetached && !snap.DetachedAt.IsZero() && now.Sub(snap.DetachedAt) > reconnectTTL:
			reason = "reconnect_expired"
			auditResult = "断线保留到期回收"
		}
		if reason == "" {
			continue
		}
		if closingSnap, transitioned := s.sessions.MarkClosing(snap.ID, reason); transitioned {
			go s.finalizeSessionClose(closingSnap, auditResult)
		}
	}
}

func (s *Service) sweepAuthorization() {
	if s.sessions == nil {
		return
	}
	for _, snap := range s.sessions.ListSnapshots() {
		reason := ""
		auditResult := ""
		switch {
		case s.sessionValidator != nil && !s.sessionValidator(snap.LeaseID):
			reason = "login_invalidated"
			auditResult = "登录会话失效回收"
		default:
			site, ok := s.catalog.Get(snap.SiteID)
			if !ok {
				reason = "site_removed"
				auditResult = "站点配置失效回收"
			} else if !s.isSiteStillAuthorized(Principal{UserID: snap.UserID, Username: snap.Username, Role: snap.Role, LeaseID: snap.LeaseID}, site) {
				reason = "grant_invalid"
				auditResult = "站点授权或策略失效回收"
			}
		}
		if reason == "" {
			continue
		}
		if closingSnap, transitioned := s.sessions.MarkClosing(snap.ID, reason); transitioned {
			go s.finalizeSessionClose(closingSnap, auditResult)
		}
	}
}

// Close shuts down background loops and terminates all active sessions on graceful Console exit (§5.4).
func (s *Service) Close() {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() {
		close(s.stopCh)
	})
	if s.sessions != nil {
		snaps := s.sessions.CollectMatching("shutdown", func(_ *Session) bool { return true })
		for _, snap := range snaps {
			s.finalizeSessionClose(snap, "Console 停机回收")
		}
	}
	if s.worker != nil {
		_ = s.worker.Close()
	}
}

// BeginDrain blocks new sessions and rejects Console self-update if any session is occupied (§5.4).
func (s *Service) BeginDrain() error {
	if !s.Enabled() || s.sessions == nil {
		return nil
	}
	return s.sessions.BeginDrain()
}

// EndDrain restores session creation if Console self-update fails or is aborted.
func (s *Service) EndDrain() {
	if !s.Enabled() || s.sessions == nil {
		return
	}
	s.sessions.EndDrain()
}

// BlockUser / UnblockUser fence new session creation for all sites of userID during
// password reset, user deletion, or grant-update transactions (§5.3).
func (s *Service) BlockUser(userID int64) {
	if s != nil && s.sessions != nil {
		s.sessions.BlockUser(userID)
	}
}

func (s *Service) UnblockUser(userID int64) {
	if s != nil && s.sessions != nil {
		s.sessions.UnblockUser(userID)
	}
}

// BlockUserSite / UnblockUserSite fence new session creation during grant-update transactions (§5.3).
func (s *Service) BlockUserSite(userID int64, siteID string) {
	if s != nil && s.sessions != nil {
		s.sessions.BlockUserSite(userID, siteID)
	}
}

func (s *Service) UnblockUserSite(userID int64, siteID string) {
	if s != nil && s.sessions != nil {
		s.sessions.UnblockUserSite(userID, siteID)
	}
}

// InvalidateLoginSession terminates all sessions bound to leaseID (logout / expiry) (§5.4).
func (s *Service) InvalidateLoginSession(leaseID string) {
	if s == nil || s.sessions == nil || leaseID == "" {
		return
	}
	snaps := s.sessions.CollectMatching("login_invalidated", func(sess *Session) bool {
		return sess.LeaseID == leaseID
	})
	for _, snap := range snaps {
		go s.finalizeSessionClose(snap, "登录会话失效")
	}
}

// InvalidateUser terminates all sessions belonging to userID (password reset / user deletion).
func (s *Service) InvalidateUser(userID int64) {
	if s == nil || s.sessions == nil || userID <= 0 {
		return
	}
	snaps := s.sessions.CollectMatching("user_invalidated", func(sess *Session) bool {
		return sess.UserID == userID
	})
	for _, snap := range snaps {
		go s.finalizeSessionClose(snap, "用户状态变更")
	}
}

// InvalidateUserSite terminates all sessions for (userID, siteID) after grant revocation.
func (s *Service) InvalidateUserSite(userID int64, siteID string) {
	if s == nil || s.sessions == nil || userID <= 0 || siteID == "" {
		return
	}
	snaps := s.sessions.CollectMatching("grant_revoked", func(sess *Session) bool {
		return sess.UserID == userID && sess.SiteID == siteID
	})
	for _, snap := range snaps {
		go s.finalizeSessionClose(snap, "站点授权已撤销")
	}
}

func (s *Service) finalizeSessionClose(snap SessionSnapshot, reason string) {
	// If OpenSession was in flight when MarkClosing won, wait for it to return before sending
	// CloseSession and releasing quota so Worker cannot open an orphan Chromium after IPCClose.
	if snap.OpeningDone != nil {
		waitDur := time.Duration(s.cfg.StartupTimeoutSeconds)*time.Second + 10*time.Second
		if waitDur < 15*time.Second {
			waitDur = 15 * time.Second
		}
		select {
		case <-snap.OpeningDone:
		case <-time.After(waitDur):
		}
	}
	if site, ok := s.catalog.Get(snap.SiteID); ok && s.worker != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_ = s.worker.CloseSession(ctx, site, snap.WorkerSessionID)
		cancel()
	}
	s.sessions.Release(snap.ID)
	if err := WriteAudit(s.db, AuditEntry{
		User:    snap.Username,
		Action:  "远程浏览器·结束会话",
		SiteID:  snap.SiteID,
		Result:  reason,
		TraceID: snap.TraceID,
	}); err != nil {
		log.Printf("[remote-browser] 关闭审计写入失败 traceId=%s: %v", snap.TraceID, err)
	}
}

// RegisterRoutes mounts the §6 /api/remote-browser/* endpoints ONLY when enabled.
func (s *Service) RegisterRoutes(mux *http.ServeMux, wrap func(http.HandlerFunc) http.HandlerFunc) {
	if !s.Enabled() {
		return
	}
	if wrap == nil {
		wrap = func(h http.HandlerFunc) http.HandlerFunc { return h }
	}
	mux.HandleFunc("GET /api/remote-browser/sites", wrap(s.handleListSites))
	mux.HandleFunc("GET /api/remote-browser/status", wrap(s.handleStatus))
	mux.HandleFunc("POST /api/remote-browser/sessions", wrap(s.handleCreateSession))
	mux.HandleFunc("GET /api/remote-browser/sessions/current", wrap(s.handleCurrentSession))
	mux.HandleFunc("GET /api/remote-browser/sessions/{id}/stream", wrap(s.handleSessionStream))
	mux.HandleFunc("DELETE /api/remote-browser/sessions/{id}", wrap(s.handleDeleteSession))
	mux.HandleFunc("POST /api/remote-browser/sessions/{id}/uploads/{chooserId}", wrap(s.handleUpload))
	mux.HandleFunc("GET /api/remote-browser/sessions/{id}/downloads/{transferId}", wrap(s.handleDownload))
}

func guardErrorCode(err error) string {
	if errors.Is(err, ErrHTTPSRequired) {
		return browserproto.CodeHTTPSRequired
	}
	return browserproto.CodeOriginDenied
}

func (s *Service) checkGuard(w http.ResponseWriter, r *http.Request, isWS bool) bool {
	if !s.Ready() {
		WriteError(w, http.StatusServiceUnavailable, browserproto.CodeRuntimeUnavailable,
			"远程浏览器配置未就绪，请联系管理员检查配置与站点策略", false)
		return false
	}
	if err := s.originGuard.ValidateRequest(r, isWS); err != nil {
		WriteError(w, http.StatusForbidden, guardErrorCode(err), err.Error(), false)
		return false
	}
	return true
}

func (s *Service) handleListSites(w http.ResponseWriter, r *http.Request) {
	p, ok := PrincipalFromContext(r)
	if !ok {
		WriteError(w, http.StatusUnauthorized, browserproto.CodeUnauthorized, "未登录", false)
		return
	}
	if !s.Ready() {
		if p.IsAdmin() {
			writeJSON(w, http.StatusOK, map[string]any{
				"sites": []any{},
				"error": s.initErr.Error(),
			})
			return
		}
		WriteError(w, http.StatusServiceUnavailable, browserproto.CodeRuntimeUnavailable,
			"远程浏览器服务暂不可用", true)
		return
	}
	if err := s.originGuard.ValidateRequest(r, false); err != nil {
		WriteError(w, http.StatusForbidden, guardErrorCode(err), err.Error(), false)
		return
	}

	var allowed map[string]string
	if !p.IsAdmin() {
		grants, err := UserGrants(s.db, p.UserID)
		if err != nil {
			WriteError(w, http.StatusInternalServerError, browserproto.CodeInternalError, "读取站点授权失败", true)
			return
		}
		allowed = make(map[string]string, len(grants))
		for _, g := range grants {
			allowed[g.SiteID] = g.PolicyDigest
		}
	}

	type siteDTO struct {
		ID           string                    `json:"id"`
		Name         string                    `json:"name"`
		HomeURL      string                    `json:"homeUrl"`
		PolicyDigest string                    `json:"policyDigest"`
		Available    bool                      `json:"available"`
		Capabilities browserproto.Capabilities `json:"capabilities"`
	}

	all := s.catalog.List()
	items := make([]siteDTO, 0, len(all))
	for _, site := range all {
		if !p.IsAdmin() {
			digest, has := allowed[site.Policy.ID]
			if !has || digest != site.PolicyDigest {
				continue
			}
		}
		probeCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		st := s.worker.ProbeSite(probeCtx, site)
		cancel()
		items = append(items, siteDTO{
			ID:           site.Policy.ID,
			Name:         site.Policy.Name,
			HomeURL:      SanitizeDisplayURL(site.HomeURL),
			PolicyDigest: site.PolicyDigest,
			Available:    st.Connected,
			Capabilities: site.Capabilities,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"sites": items})
}

func (s *Service) handleStatus(w http.ResponseWriter, r *http.Request) {
	p, ok := PrincipalFromContext(r)
	if !ok {
		WriteError(w, http.StatusUnauthorized, browserproto.CodeUnauthorized, "未登录", false)
		return
	}
	if !p.IsAdmin() {
		WriteError(w, http.StatusForbidden, browserproto.CodeForbidden, "仅管理员可查看运行时状态", false)
		return
	}
	if !s.Ready() {
		WriteError(w, http.StatusServiceUnavailable, browserproto.CodeRuntimeUnavailable,
			"远程浏览器配置无效: "+s.initErr.Error(), false)
		return
	}
	if err := s.originGuard.ValidateRequest(r, false); err != nil {
		WriteError(w, http.StatusForbidden, guardErrorCode(err), err.Error(), false)
		return
	}

	counts := s.sessions.CountBySite()
	all := s.catalog.List()
	statuses := make([]SiteStatus, 0, len(all))
	for _, site := range all {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		st := s.worker.ProbeSite(ctx, site)
		cancel()
		st.Sessions = counts[site.Policy.ID]
		statuses = append(statuses, st)
	}
	writeJSON(w, http.StatusOK, map[string]any{"sites": statuses})
}

func (s *Service) handleCurrentSession(w http.ResponseWriter, r *http.Request) {
	p, ok := PrincipalFromContext(r)
	if !ok {
		WriteError(w, http.StatusUnauthorized, browserproto.CodeUnauthorized, "未登录", false)
		return
	}
	if !s.checkGuard(w, r, false) {
		return
	}
	siteID := strings.TrimSpace(r.URL.Query().Get("siteId"))
	if siteID == "" {
		WriteError(w, http.StatusBadRequest, browserproto.CodeInvalidRequest, "缺少 siteId 参数", false)
		return
	}
	if !s.authorizeSite(w, p, siteID) {
		return
	}
	s.sweepInMemory()
	snap, found := s.sessions.CurrentForLogin(p, siteID)
	if !found {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sessionId":     snap.ID,
		"siteId":        snap.SiteID,
		"state":         snap.State,
		"recoverable":   snap.Recoverable,
		"hasController": snap.HasController,
	})
}

func (s *Service) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	p, ok := PrincipalFromContext(r)
	if !ok {
		WriteError(w, http.StatusUnauthorized, browserproto.CodeUnauthorized, "未登录", false)
		return
	}
	if !s.checkGuard(w, r, false) {
		return
	}
	var body struct {
		SiteID    string                `json:"siteId"`
		RequestID string                `json:"requestId"`
		Viewport  browserproto.Viewport `json:"viewport"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, browserproto.MaxControlMessageBytes)
	rawBody, readErr := io.ReadAll(r.Body)
	if readErr != nil {
		WriteError(w, http.StatusBadRequest, browserproto.CodeInvalidRequest, "请求体读取失败或超过上限", false)
		return
	}
	if err := browserproto.DecodeStrictJSON(rawBody, &body); err != nil {
		WriteError(w, http.StatusBadRequest, browserproto.CodeInvalidRequest, "请求格式错误", false)
		return
	}
	body.SiteID = strings.TrimSpace(body.SiteID)
	body.RequestID = strings.TrimSpace(body.RequestID)
	if body.SiteID == "" || body.RequestID == "" {
		WriteError(w, http.StatusBadRequest, browserproto.CodeInvalidRequest, "缺少 siteId 或 requestId", false)
		return
	}
	if len(body.RequestID) > 128 {
		WriteError(w, http.StatusBadRequest, browserproto.CodeInvalidRequest, "requestId 超过长度上限", false)
		return
	}
	if err := body.Viewport.Validate(); err != nil {
		WriteError(w, http.StatusBadRequest, browserproto.CodeInvalidRequest, err.Error(), false)
		return
	}
	if !s.authorizeSite(w, p, body.SiteID) {
		_ = WriteAudit(s.db, AuditEntry{
			User:   p.Username,
			Action: "远程浏览器·拒绝创建",
			SiteID: body.SiteID,
			Result: "未授权或策略已变更",
		})
		return
	}
	site, _ := s.catalog.Get(body.SiteID)
	s.sweepInMemory()

	snap, reused, err := s.sessions.Reserve(p, site, body.RequestID, body.Viewport)
	if err != nil {
		denyResult := "准入被拒绝"
		switch {
		case errors.Is(err, ErrDraining):
			denyResult = browserproto.CodeUpdating
			WriteError(w, http.StatusConflict, browserproto.CodeUpdating, err.Error(), true)
		case errors.Is(err, ErrQuotaExceeded):
			denyResult = browserproto.CodeQuotaExceeded
			WriteError(w, http.StatusTooManyRequests, browserproto.CodeQuotaExceeded, err.Error(), true)
		case errors.Is(err, ErrSessionConflict), errors.Is(err, ErrRevokeInProgress):
			denyResult = browserproto.CodeSessionConflict
			WriteError(w, http.StatusConflict, browserproto.CodeSessionConflict, err.Error(), false)
		default:
			denyResult = browserproto.CodeInternalError
			WriteError(w, http.StatusInternalServerError, browserproto.CodeInternalError, err.Error(), true)
		}
		_ = WriteAudit(s.db, AuditEntry{
			User:   p.Username,
			Action: "远程浏览器·拒绝创建",
			SiteID: site.Policy.ID,
			Result: denyResult,
		})
		return
	}
	if reused {
		writeJSON(w, http.StatusCreated, s.sessionCreateResponse(snap, site))
		return
	}

	// Admission audit failure MUST reject session startup (§6.3).
	if err := WriteAudit(s.db, AuditEntry{
		User:    p.Username,
		Action:  "远程浏览器·创建会话",
		SiteID:  site.Policy.ID,
		Result:  "启动中",
		TraceID: snap.TraceID,
	}); err != nil {
		log.Printf("[remote-browser] 准入审计写入失败 traceId=%s: %v", snap.TraceID, err)
		s.sessions.AbortReservation(snap.ID)
		WriteError(w, http.StatusInternalServerError, browserproto.CodeInternalError, "准入审计写入失败，已拒绝创建会话", true)
		return
	}

	startCtx, cancel := context.WithTimeout(r.Context(), time.Duration(s.cfg.StartupTimeoutSeconds)*time.Second)
	defer cancel()
	if !s.sessions.BeginOpening(snap.ID, cancel) {
		WriteError(w, http.StatusConflict, browserproto.CodeSessionConflict, "会话已被取消", false)
		return
	}
	openingFinished := false
	finishOpening := func() {
		if !openingFinished {
			openingFinished = true
			s.sessions.FinishOpening(snap.ID)
		}
	}
	defer finishOpening()
	_, openErr := s.worker.OpenSession(startCtx, site, browserproto.OpenSessionPayload{
		WorkerSessionID: snap.WorkerSessionID,
		TraceID:         snap.TraceID,
		Viewport:        body.Viewport,
		MaxTabs:         s.cfg.MaxTabs,
		LeaseTTLSeconds: s.cfg.IdleTimeoutMinutes * 60,
	})
	finishOpening()
	if openErr != nil {
		// Client-side timeout/cancellation does not propagate through the Unix IPC call by
		// itself: the Worker may still be in asynchronous Chromium startup. Take close
		// ownership through MarkClosing; the winner waits for Worker cleanup before Release,
		// while concurrent revocation/user-close finalizers remain the sole owner if they won first.
		if closingSnap, transitioned := s.sessions.MarkClosing(snap.ID, "startup_failed"); transitioned {
			s.finalizeSessionClose(closingSnap, "创建失败回收")
		}
		_ = WriteAudit(s.db, AuditEntry{
			User:    p.Username,
			Action:  "远程浏览器·创建失败",
			SiteID:  site.Policy.ID,
			Result:  classifyWorkerError(openErr),
			TraceID: snap.TraceID,
		})
		WriteError(w, http.StatusServiceUnavailable, classifyWorkerError(openErr), "浏览器服务不可用，请检查站点运行时状态", true)
		return
	}

	// Re-verify login & grant validity before publishing session (§5.3).
	if (s.sessionValidator != nil && !s.sessionValidator(p.LeaseID)) || !s.isSiteStillAuthorized(p, site) {
		// Revocation/password-reset invalidation may already have won close ownership while
		// Chromium startup was in flight. Only the MarkClosing winner performs Worker cleanup;
		// otherwise a slow open path can double-close and double-audit the same session.
		if closingSnap, transitioned := s.sessions.MarkClosing(snap.ID, "authorization_invalidated_before_ready"); transitioned {
			s.finalizeSessionClose(closingSnap, "启动完成前权限失效")
		}
		WriteError(w, http.StatusForbidden, browserproto.CodeForbidden, "站点权限或登录态已失效", false)
		return
	}
	readySnap, ok := s.sessions.MarkReady(snap.ID)
	if !ok {
		if closingSnap, transitioned := s.sessions.MarkClosing(snap.ID, "startup_cancelled_before_ready"); transitioned {
			s.finalizeSessionClose(closingSnap, "启动期间会话已取消")
		}
		WriteError(w, http.StatusConflict, browserproto.CodeSessionConflict, "会话已被取消", false)
		return
	}
	writeJSON(w, http.StatusCreated, s.sessionCreateResponse(readySnap, site))
}

func (s *Service) sessionCreateResponse(snap SessionSnapshot, site *CompiledSite) map[string]any {
	return map[string]any{
		"sessionId": snap.ID,
		"state":     snap.State,
		"limits": map[string]any{
			"maxTabs":            s.cfg.MaxTabs,
			"idleTimeoutMinutes": s.cfg.IdleTimeoutMinutes,
			"reconnectSeconds":   s.cfg.ReconnectSeconds,
			"capabilities":       site.Capabilities,
		},
	}
}

func (s *Service) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	p, ok := PrincipalFromContext(r)
	if !ok {
		WriteError(w, http.StatusUnauthorized, browserproto.CodeUnauthorized, "未登录", false)
		return
	}
	if !s.checkGuard(w, r, false) {
		return
	}
	sessionID := strings.TrimSpace(r.PathValue("id"))
	snap, found := s.sessions.GetForLogin(p, sessionID)
	if !found {
		// Idempotent and non-leaking to unauthorized callers (§6).
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if closingSnap, transitioned := s.sessions.MarkClosing(snap.ID, "user_closed"); transitioned {
		s.finalizeSessionClose(closingSnap, "用户主动结束")
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleUpload streams a single file bound to chooserId to the site's Worker (M2, §8).
// TODO(devin)[M2]: Enforce site.Capabilities.AllowUpload, MaxBytesReader(max_file_mib),
// single concurrent transfer per session, stream directly to Worker without writing to Console disk.
func (s *Service) handleUpload(w http.ResponseWriter, r *http.Request) {
	p, ok := PrincipalFromContext(r)
	if !ok {
		WriteError(w, http.StatusUnauthorized, browserproto.CodeUnauthorized, "未登录", false)
		return
	}
	if !s.checkGuard(w, r, false) {
		return
	}
	sessionID := strings.TrimSpace(r.PathValue("id"))
	snap, found := s.sessions.GetForLogin(p, sessionID)
	if !found {
		WriteError(w, http.StatusNotFound, browserproto.CodeSessionNotFound, "会话不存在或已结束", false)
		return
	}
	site, _ := s.catalog.Get(snap.SiteID)
	if site == nil || !site.Capabilities.AllowUpload {
		WriteError(w, http.StatusForbidden, browserproto.CodeCapabilityDisabled, "该站点未开启文件上传", false)
		return
	}
	WriteError(w, http.StatusNotImplemented, browserproto.CodeCapabilityDisabled, "受控文件上传待在 M2 实现", false)
}

// handleDownload streams a completed remote browser download as attachment (M2, §8).
// TODO(devin)[M2]: Enforce site.Capabilities.AllowDownload, session ownership, completed transferId,
// Content-Disposition: attachment, Cache-Control: no-store, audit transfer direction/size/result.
func (s *Service) handleDownload(w http.ResponseWriter, r *http.Request) {
	p, ok := PrincipalFromContext(r)
	if !ok {
		WriteError(w, http.StatusUnauthorized, browserproto.CodeUnauthorized, "未登录", false)
		return
	}
	if !s.checkGuard(w, r, false) {
		return
	}
	sessionID := strings.TrimSpace(r.PathValue("id"))
	snap, found := s.sessions.GetForLogin(p, sessionID)
	if !found {
		WriteError(w, http.StatusNotFound, browserproto.CodeSessionNotFound, "会话不存在或已结束", false)
		return
	}
	site, _ := s.catalog.Get(snap.SiteID)
	if site == nil || !site.Capabilities.AllowDownload {
		WriteError(w, http.StatusForbidden, browserproto.CodeCapabilityDisabled, "该站点未开启文件下载", false)
		return
	}
	WriteError(w, http.StatusNotImplemented, browserproto.CodeCapabilityDisabled, "受控文件下载待在 M2 实现", false)
}

func (s *Service) authorizeSite(w http.ResponseWriter, p Principal, siteID string) bool {
	site, exists := s.catalog.Get(siteID)
	if !exists {
		WriteError(w, http.StatusForbidden, browserproto.CodeSiteNotFound, "站点不存在或未授权", false)
		return false
	}
	if !s.isSiteStillAuthorized(p, site) {
		WriteError(w, http.StatusForbidden, browserproto.CodeForbidden, "站点权限未授予或策略已更新需重新授权", false)
		return false
	}
	return true
}

func (s *Service) isSiteStillAuthorized(p Principal, site *CompiledSite) bool {
	if p.IsAdmin() {
		return true
	}
	ok, err := HasValidSiteGrant(s.db, p.UserID, site.Policy.ID, s.catalog)
	return err == nil && ok
}
