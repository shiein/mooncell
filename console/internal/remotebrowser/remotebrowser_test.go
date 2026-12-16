package remotebrowser

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"mooncell/console/internal/browserproto"
)

func sampleSite() SitePolicy {
	return SitePolicy{
		ID:                "oa",
		Name:              "办公系统",
		HomeURL:           "https://oa.example.invalid/",
		NavigationOrigins: []string{"https://oa.example.invalid", "https://login.example.invalid"},
		ResourceOrigins:   []string{"https://assets.example.invalid", "wss://events.example.invalid"},
		Socket:            "/run/mooncell-browser/oa/control.sock",
		WorkerUser:        "mooncell-browser-oa",
		AllowUpload:       false,
		AllowDownload:     false,
		AllowClipboard:    false,
		MaxFileMiB:        20,
	}
}

func TestPolicyDigestStabilityAndNavigationGuard(t *testing.T) {
	p1 := sampleSite()
	s1, err := CompileSite(p1)
	if err != nil {
		t.Fatalf("CompileSite(p1): %v", err)
	}

	// Renaming display name MUST NOT invalidate policy digest (§5.1).
	pRenamed := p1
	pRenamed.Name = "新办公系统名称"
	pRenamed.NavigationOrigins = []string{"https://login.example.invalid:443", "https://OA.EXAMPLE.INVALID"}
	sRenamed, err := CompileSite(pRenamed)
	if err != nil {
		t.Fatalf("CompileSite(pRenamed): %v", err)
	}
	if s1.PolicyDigest != sRenamed.PolicyDigest {
		t.Fatalf("display name / origin order changed digest: %s != %s", s1.PolicyDigest, sRenamed.PolicyDigest)
	}

	// Enabling upload MUST change policy digest (§5.1).
	pUpload := p1
	pUpload.AllowUpload = true
	sUpload, err := CompileSite(pUpload)
	if err != nil {
		t.Fatalf("CompileSite(pUpload): %v", err)
	}
	if s1.PolicyDigest == sUpload.PolicyDigest {
		t.Fatal("capability change must rotate policy digest")
	}

	for _, legacy := range []int{0, 1, 100, 1024} {
		pUpload.MaxFileMiB = legacy
		withLegacy, err := CompileSite(pUpload)
		if err != nil || withLegacy.PolicyDigest != sUpload.PolicyDigest || withLegacy.Policy.MaxFileMiB != 0 {
			t.Fatalf("legacy size field affected policy: %d, %v", legacy, err)
		}
	}

	// In-site relative path allowed and display URL strips query/fragment.
	full, disp, plain, err := s1.ValidateNavigationTarget("/approvals?id=42#top")
	if err != nil {
		t.Fatalf("relative path failed: %v", err)
	}
	if full != "https://oa.example.invalid/approvals?id=42#top" {
		t.Fatalf("unexpected full URL: %s", full)
	}
	if disp != "https://oa.example.invalid/approvals" || plain {
		t.Fatalf("unexpected display URL=%s plain=%v", disp, plain)
	}

	// Resource-only origin MUST NOT be allowed as top-level navigation (§5.2).
	if _, _, _, err := s1.ValidateNavigationTarget("https://assets.example.invalid/app.js"); err == nil {
		t.Fatal("resource-only origin must be rejected for top-level navigation")
	}
	// Userinfo / internal schemes rejected.
	for _, bad := range []string{
		"https://user:pass@oa.example.invalid/",
		"file:///etc/passwd",
		"chrome://settings",
		"javascript:alert(1)",
		"https://evil.example.invalid/",
	} {
		if _, _, _, err := s1.ValidateNavigationTarget(bad); err == nil {
			t.Fatalf("expected %q to be rejected", bad)
		}
	}
}

func TestOriginGuardStrictHTTPSAndTrustedProxies(t *testing.T) {
	guard, err := NewOriginGuard("https://mooncell.example.invalid", []string{"10.0.0.10/32"})
	if err != nil {
		t.Fatalf("NewOriginGuard: %v", err)
	}

	// 1. Direct TLS with matching Origin passes.
	req := httptest.NewRequest(http.MethodPost, "https://mooncell.example.invalid/api/remote-browser/sessions", nil)
	req.TLS = &tls.ConnectionState{}
	req.Header.Set("Origin", "https://mooncell.example.invalid")
	if err := guard.ValidateRequest(req, false); err != nil {
		t.Fatalf("direct TLS valid request rejected: %v", err)
	}

	// 2. Missing or null Origin on WS / POST MUST be rejected (§6.1).
	reqNoOrigin := httptest.NewRequest(http.MethodGet, "https://mooncell.example.invalid/api/remote-browser/sessions/1/stream", nil)
	reqNoOrigin.TLS = &tls.ConnectionState{}
	if err := guard.ValidateRequest(reqNoOrigin, true); err == nil {
		t.Fatal("WS without Origin must be rejected")
	}
	reqNoOrigin.Header.Set("Origin", "null")
	if err := guard.ValidateRequest(reqNoOrigin, true); err == nil {
		t.Fatal("WS with null Origin must be rejected")
	}

	// 3. Spoofed X-Forwarded-Proto from untrusted IP MUST be rejected.
	reqSpoof := httptest.NewRequest(http.MethodGet, "http://mooncell.example.invalid/api/remote-browser/sites", nil)
	reqSpoof.RemoteAddr = "192.168.1.99:54321"
	reqSpoof.Header.Set("X-Forwarded-Proto", "https")
	if err := guard.ValidateRequest(reqSpoof, false); err == nil {
		t.Fatal("untrusted X-Forwarded-Proto must be rejected")
	}

	// 4. Trusted proxy with single X-Forwarded-Proto: https passes; multi-value rejected.
	reqProxy := httptest.NewRequest(http.MethodGet, "http://mooncell.example.invalid/api/remote-browser/sites", nil)
	reqProxy.RemoteAddr = "10.0.0.10:44444"
	reqProxy.Header.Set("X-Forwarded-Proto", "https")
	if err := guard.ValidateRequest(reqProxy, false); err != nil {
		t.Fatalf("trusted proxy request rejected: %v", err)
	}
	reqProxy.Header.Set("X-Forwarded-Proto", "http, https")
	if err := guard.ValidateRequest(reqProxy, false); err == nil {
		t.Fatal("comma-separated X-Forwarded-Proto must be rejected")
	}
}

func TestOriginGuardRejectsAmbiguousHeadersAndBadOrigins(t *testing.T) {
	guard, err := NewOriginGuard("https://mooncell.example.invalid", []string{"10.0.0.10/32"})
	if err != nil {
		t.Fatalf("NewOriginGuard: %v", err)
	}
	if _, err := NewOriginGuard("https://mooncell.example.invalid/path", nil); err == nil {
		t.Fatal("public_origin with path must be rejected")
	}
	if _, err := NewOriginGuard("https://a.example.invalid,https://b.example.invalid", nil); err == nil {
		t.Fatal("multi-entry public_origin must be rejected")
	}

	newReq := func(mutate func(*http.Request)) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "https://mooncell.example.invalid/api/remote-browser/sessions", nil)
		req.TLS = &tls.ConnectionState{}
		req.Header.Set("Origin", "https://mooncell.example.invalid")
		if mutate != nil {
			mutate(req)
		}
		return req
	}

	t.Run("multiple Origin headers rejected", func(t *testing.T) {
		req := newReq(func(req *http.Request) {
			req.Header.Add("Origin", "https://mooncell.example.invalid")
		})
		if err := guard.ValidateRequest(req, true); err == nil {
			t.Fatal("multiple Origin headers must be rejected")
		}
	})

	badOrigins := []string{
		"",
		"null",
		"http://mooncell.example.invalid",
		"https://evil.example.invalid",
		"https://user@mooncell.example.invalid",
		"https://mooncell.example.invalid/path",
		"https://mooncell.example.invalid/?x=1",
		"javascript:alert(1)",
	}
	for _, bad := range badOrigins {
		req := newReq(func(req *http.Request) {
			req.Header.Set("Origin", bad)
		})
		if err := guard.ValidateRequest(req, true); err == nil {
			t.Fatalf("bad Origin %q must be rejected", bad)
		}
	}

	t.Run("host mismatch rejected even with valid Origin", func(t *testing.T) {
		req := newReq(func(req *http.Request) { req.Host = "evil.example.invalid" })
		if err := guard.ValidateRequest(req, true); err == nil {
			t.Fatal("Host mismatch must be rejected")
		}
	})

	t.Run("direct non-TLS rejected", func(t *testing.T) {
		req := newReq(func(req *http.Request) { req.TLS = nil })
		if err := guard.ValidateRequest(req, true); err == nil {
			t.Fatal("direct non-TLS request must be rejected")
		}
	})

	t.Run("multiple forwarded proto headers rejected", func(t *testing.T) {
		req := newReq(func(req *http.Request) {
			req.TLS = nil
			req.RemoteAddr = "10.0.0.10:44444"
			req.Header.Set("X-Forwarded-Proto", "https")
			req.Header.Add("X-Forwarded-Proto", "https")
		})
		if err := guard.ValidateRequest(req, true); err == nil {
			t.Fatal("multiple X-Forwarded-Proto headers must be rejected")
		}
	})

	t.Run("comma shaped forwarded proto rejected", func(t *testing.T) {
		for _, value := range []string{"https,http", "http, https", "https,", " https "} {
			req := newReq(func(req *http.Request) {
				req.TLS = nil
				req.RemoteAddr = "10.0.0.10:44444"
				req.Header.Set("X-Forwarded-Proto", value)
			})
			err := guard.ValidateRequest(req, true)
			if value == " https " {
				if err != nil {
					t.Fatalf("single padded X-Forwarded-Proto should normalize: %v", err)
				}
			} else if err == nil {
				t.Fatalf("ambiguous X-Forwarded-Proto %q must be rejected", value)
			}
		}
	})
}

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`
		CREATE TABLE entities (
			seq  INTEGER PRIMARY KEY AUTOINCREMENT,
			kind TEXT NOT NULL,
			id   TEXT NOT NULL,
			data TEXT NOT NULL,
			UNIQUE(kind, id)
		);
	`); err != nil {
		t.Fatalf("create entities: %v", err)
	}
	if err := Migrate(db); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestGrantsAtomicityAndConcurrentAudit(t *testing.T) {
	db := openTestDB(t)
	cat, err := CompileSites([]SitePolicy{sampleSite()})
	if err != nil {
		t.Fatalf("CompileSites: %v", err)
	}
	site, _ := cat.Get("oa")

	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := SetUserGrantsTx(tx, 7, []UserGrant{{SiteID: "oa", PolicyDigest: site.PolicyDigest}}, "admin", cat); err != nil {
		t.Fatalf("SetUserGrantsTx valid: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	ok, err := HasValidGrant(db, 7, cat)
	if err != nil || !ok {
		t.Fatalf("expected valid grant, got ok=%v err=%v", ok, err)
	}

	// Stale digest must fail and leave prior grant intact on rollback.
	tx2, _ := db.Begin()
	if err := SetUserGrantsTx(tx2, 7, []UserGrant{{SiteID: "oa", PolicyDigest: "sha256:stale"}}, "admin", cat); !errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("expected ErrInvalidGrant, got %v", err)
	}
	_ = tx2.Rollback()

	// Concurrent audit writes must never overwrite each other (§6.3).
	const workers = 20
	var wg sync.WaitGroup
	wg.Add(workers)
	trace := NewTraceID()
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			if err := WriteAudit(db, AuditEntry{
				User:    "alice",
				Action:  "远程浏览器·并发测试",
				SiteID:  "oa",
				Result:  "成功",
				TraceID: trace,
			}); err != nil {
				t.Errorf("WriteAudit failed: %v", err)
			}
		}()
	}
	wg.Wait()
	var cnt int
	if err := db.QueryRow(`SELECT COUNT(*) FROM entities WHERE kind = 'audit'`).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != workers {
		t.Fatalf("audit overwrite detected: got %d rows want %d", cnt, workers)
	}
}

func TestSessionManagerDrainIdempotencyAndSingleController(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxSessionsTotal = 1
	cfg.MaxSessionsPerUser = 1
	mgr := NewSessionManager(cfg)
	site, _ := CompileSite(sampleSite())
	p := Principal{UserID: 1, Username: "alice", Role: "user", LeaseID: "lease-1"}
	vp := browserproto.Viewport{Width: 1366, Height: 768}

	snap, reused, err := mgr.Reserve(p, site, "req-1", vp)
	if err != nil || reused {
		t.Fatalf("Reserve failed: reused=%v err=%v", reused, err)
	}
	// Same login + same requestId + same viewport reuses reservation.
	snap2, reused2, err := mgr.Reserve(p, site, "req-1", vp)
	if err != nil || !reused2 || snap2.ID != snap.ID {
		t.Fatalf("expected idempotent reuse, got id=%s reused=%v err=%v", snap2.ID, reused2, err)
	}
	// BeginDrain MUST reject while session is occupied (§5.4).
	if err := mgr.BeginDrain(); !errors.Is(err, ErrSessionConflict) {
		t.Fatalf("expected ErrSessionConflict during active session, got %v", err)
	}

	cancelled := false
	if !mgr.SetStartCancel(snap.ID, func() { cancelled = true }) {
		t.Fatal("SetStartCancel must accept a starting session")
	}
	mgr.MarkReady(snap.ID)
	if cancelled {
		t.Fatal("startup cancel must not run merely because startup completed")
	}
	if mgr.SetStartCancel(snap.ID, func() { cancelled = true }) {
		t.Fatal("SetStartCancel must reject a non-starting session")
	}
	if _, err := mgr.AttachController(p, snap.ID, "ctrl-1", ControllerCallbacks{}); err != nil {
		t.Fatalf("AttachController 1: %v", err)
	}
	if _, err := mgr.AttachController(p, snap.ID, "ctrl-2", ControllerCallbacks{}); !errors.Is(err, ErrControllerConflict) {
		t.Fatalf("expected ErrControllerConflict, got %v", err)
	}

	mgr.Release(snap.ID)
	// After release, BeginDrain succeeds and blocks new sessions until EndDrain.
	if err := mgr.BeginDrain(); err != nil {
		t.Fatalf("BeginDrain after release failed: %v", err)
	}
	if _, _, err := mgr.Reserve(p, site, "req-2", vp); !errors.Is(err, ErrDraining) {
		t.Fatalf("expected ErrDraining, got %v", err)
	}
	mgr.EndDrain()
	// Reusing closed requestId MUST return ErrSessionConflict (§6).
	if _, _, err := mgr.Reserve(p, site, "req-1", vp); !errors.Is(err, ErrSessionConflict) {
		t.Fatalf("expected closed requestId conflict, got %v", err)
	}
}

type remoteBrowserTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *remoteBrowserTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *remoteBrowserTestClock) Add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestIdleWarningLifecycleStrictContinue(t *testing.T) {
	cfg := DefaultConfig()
	cfg.IdleTimeoutMinutes = 15
	clock := &remoteBrowserTestClock{now: time.Unix(1_700_000_000, 0)}
	mgr := NewSessionManager(cfg)
	mgr.nowFn = clock.Now
	site, _ := CompileSite(sampleSite())
	p := Principal{UserID: 1, Username: "alice", Role: "user", LeaseID: "lease-idle"}
	vp := browserproto.Viewport{Width: 800, Height: 600, DeviceScaleFactor: 1}

	snap, reused, err := mgr.Reserve(p, site, "req-idle", vp)
	if err != nil || reused {
		t.Fatalf("Reserve: reused=%v err=%v", reused, err)
	}
	if _, ok := mgr.MarkReady(snap.ID); !ok {
		t.Fatal("MarkReady failed")
	}
	warnings := make(chan browserproto.IdleWarningInfo, 4)
	if _, err := mgr.AttachController(p, snap.ID, "ctrl-idle", ControllerCallbacks{
		OnIdleWarning: func(info browserproto.IdleWarningInfo) { warnings <- info },
	}); err != nil {
		t.Fatalf("AttachController: %v", err)
	}

	if _, err := mgr.ConfirmIdleContinue(p, snap.ID, "ctrl-idle"); err == nil {
		t.Fatal("continue must be rejected before any idle warning")
	}

	// Enter the final minute before the 15-minute idle deadline.
	clock.Add(14*time.Minute + 30*time.Second)
	dispatches := mgr.MarkIdleWarnings(time.Minute)
	if len(dispatches) != 1 {
		t.Fatalf("expected one idle warning dispatch, got %d", len(dispatches))
	}
	dispatches[0].Send()
	select {
	case info := <-warnings:
		if info.DeadlineUnixMs != snap.IdleDeadline.UnixMilli() || info.RemainingSec < 29 || info.RemainingSec > 31 {
			t.Fatalf("unexpected idle warning info: %+v deadline=%d", info, snap.IdleDeadline.UnixMilli())
		}
	case <-time.After(time.Second):
		t.Fatal("idle warning callback was not invoked")
	}
	if got := len(mgr.MarkIdleWarnings(time.Minute)); got != 0 {
		t.Fatalf("warning must be one-shot per activity period, got %d duplicate dispatches", got)
	}
	if !mgr.IdleWarningPending(snap.ID) {
		t.Fatal("warning should be pending after dispatch")
	}
	if mgr.AcceptActivity(p, snap.ID, "ctrl-idle") {
		t.Fatal("ordinary activity must not clear or extend a pending idle warning")
	}
	if _, err := mgr.ConfirmIdleContinue(p, snap.ID, "wrong-controller"); !errors.Is(err, ErrControllerConflict) {
		t.Fatalf("wrong controller continue: %v", err)
	}
	continued, err := mgr.ConfirmIdleContinue(p, snap.ID, "ctrl-idle")
	if err != nil {
		t.Fatalf("valid continue rejected: %v", err)
	}
	if mgr.IdleWarningPending(snap.ID) {
		t.Fatal("warning must clear after accepted continue")
	}
	wantDeadline := clock.Now().Add(15 * time.Minute)
	if !continued.IdleDeadline.Equal(wantDeadline) {
		t.Fatalf("idle deadline mismatch: got=%v want=%v", continued.IdleDeadline, wantDeadline)
	}
	if _, err := mgr.ConfirmIdleContinue(p, snap.ID, "ctrl-idle"); err == nil {
		t.Fatal("duplicate continue must be rejected after warning was cleared")
	}
	if !mgr.AcceptActivity(p, snap.ID, "ctrl-idle") {
		t.Fatal("ordinary activity should be accepted again after valid continue")
	}

	// In the next activity period the warning is issued again, but expiry cannot be revived.
	clock.Add(14*time.Minute + 30*time.Second)
	if got := len(mgr.MarkIdleWarnings(time.Minute)); got != 1 {
		t.Fatalf("expected warning in renewed activity period, got %d", got)
	}
	clock.Add(31 * time.Second)
	if _, err := mgr.ConfirmIdleContinue(p, snap.ID, "ctrl-idle"); err == nil {
		t.Fatal("expired idle session must not be resurrected by continue")
	}
	if _, err := mgr.ValidateController(p, snap.ID, "ctrl-idle"); err == nil {
		t.Fatal("expired idle session must reject controller validation")
	}
}

func newHTTPTestService(t *testing.T, db *sql.DB, worker *fakeWorkerClient) (*Service, *CompiledSite) {
	t.Helper()
	cat, err := CompileSites([]SitePolicy{sampleSite()})
	if err != nil {
		t.Fatal(err)
	}
	site, _ := cat.Get("oa")
	guard, err := NewOriginGuard("https://mooncell.example.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.Enabled = true
	svc := &Service{
		db:          db,
		cfg:         cfg,
		catalog:     cat,
		originGuard: guard,
		sessions:    NewSessionManager(cfg),
		worker:      worker,
	}
	return svc, site
}

func performRBCreate(t *testing.T, svc *Service, requestID string) *httptest.ResponseRecorder {
	t.Helper()
	return performRBCreateAs(t, svc, Principal{UserID: 1, Username: "admin", Role: "admin", LeaseID: "lease-" + requestID}, requestID)
}

func performRBCreateAs(t *testing.T, svc *Service, p Principal, requestID string) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"siteId":"oa","requestId":"` + requestID + `","viewport":{"width":800,"height":600}}`
	req := httptest.NewRequest(http.MethodPost, "https://mooncell.example.invalid/api/remote-browser/sessions", strings.NewReader(body))
	req.TLS = &tls.ConnectionState{}
	req.Header.Set("Origin", "https://mooncell.example.invalid")
	req = WithSession(req, p.UserID, p.Username, p.Role, p.LeaseID)
	rec := httptest.NewRecorder()
	svc.handleCreateSession(rec, req)
	return rec
}

func performRBDelete(t *testing.T, svc *Service, sessionID, leaseID string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodDelete, "https://mooncell.example.invalid/api/remote-browser/sessions/"+sessionID, nil)
	req.TLS = &tls.ConnectionState{}
	req.Header.Set("Origin", "https://mooncell.example.invalid")
	req = WithSession(req, 1, "admin", "admin", leaseID)
	req.SetPathValue("id", sessionID)
	rec := httptest.NewRecorder()
	svc.handleDeleteSession(rec, req)
	return rec
}

func TestAuditTraceCorrelationAndCloseAlwaysExecutes(t *testing.T) {
	db := openTestDB(t)
	worker := &fakeWorkerClient{closeCalls: make(chan string, 4)}
	svc, _ := newHTTPTestService(t, db, worker)

	create := performRBCreate(t, svc, "req-audit-trace")
	if create.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", create.Code, create.Body.String())
	}
	var created struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(create.Body.Bytes(), &created); err != nil || created.SessionID == "" {
		t.Fatalf("invalid create response %q err=%v", create.Body.String(), err)
	}
	del := performRBDelete(t, svc, created.SessionID, "lease-req-audit-trace")
	if del.Code != http.StatusNoContent {
		t.Fatalf("delete status=%d body=%s", del.Code, del.Body.String())
	}
	select {
	case <-worker.closeCalls:
	case <-time.After(time.Second):
		t.Fatal("delete did not close worker session")
	}

	rows, err := db.Query(`SELECT seq, data FROM entities WHERE kind = 'audit' ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	type auditRow struct {
		Action  string `json:"action"`
		Result  string `json:"result"`
		TraceID string `json:"traceId"`
	}
	var createTrace, closeTrace string
	for rows.Next() {
		var seq int64
		var raw string
		if err := rows.Scan(&seq, &raw); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		var rec auditRow
		if err := json.Unmarshal([]byte(raw), &rec); err != nil {
			rows.Close()
			t.Fatalf("audit row %d invalid json: %v", seq, err)
		}
		var opaque map[string]any
		if err := json.Unmarshal([]byte(raw), &opaque); err == nil {
			if _, leaked := opaque["sessionId"]; leaked {
				rows.Close()
				t.Fatal("audit must not contain real sessionId")
			}
		}
		switch rec.Action {
		case "远程浏览器·创建会话":
			createTrace = rec.TraceID
		case "远程浏览器·结束会话":
			closeTrace = rec.TraceID
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	rows.Close()
	if createTrace == "" || closeTrace == "" {
		t.Fatalf("missing create/close audit rows: create=%q close=%q", createTrace, closeTrace)
	}
	if createTrace != closeTrace {
		t.Fatalf("create/close traceId mismatch: %s != %s", createTrace, closeTrace)
	}
}

func TestAdmissionAuditFailureRejectsCreateAndCloseStillExecutesWhenAuditFails(t *testing.T) {
	t.Run("admission audit failure rejects create", func(t *testing.T) {
		db := openTestDB(t)
		worker := &fakeWorkerClient{closeCalls: make(chan string, 2)}
		svc, _ := newHTTPTestService(t, db, worker)
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		rec := performRBCreate(t, svc, "req-audit-failure")
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("expected admission audit failure status 500, got %d body=%s", rec.Code, rec.Body.String())
		}
		if got := len(svc.sessions.ListSnapshots()); got != 0 {
			t.Fatalf("quota slot leaked after admission audit failure: %d", got)
		}
	})

	t.Run("close executes even when close audit fails", func(t *testing.T) {
		db := openTestDB(t)
		worker := &fakeWorkerClient{closeCalls: make(chan string, 2)}
		svc, _ := newHTTPTestService(t, db, worker)
		create := performRBCreate(t, svc, "req-close-audit-failure")
		if create.Code != http.StatusCreated {
			t.Fatalf("create status=%d body=%s", create.Code, create.Body.String())
		}
		var created struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal(create.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		del := performRBDelete(t, svc, created.SessionID, "lease-req-close-audit-failure")
		if del.Code != http.StatusNoContent {
			t.Fatalf("close must remain idempotent despite audit failure, got %d", del.Code)
		}
		select {
		case <-worker.closeCalls:
		case <-time.After(time.Second):
			t.Fatal("worker close did not execute when close audit failed")
		}
		if got := len(svc.sessions.ListSnapshots()); got != 0 {
			t.Fatalf("session quota leaked when close audit failed: %d", got)
		}
	})
}

type lifecycleSweepHarness struct {
	service *Service
	worker  *fakeWorkerClient
	clock   *remoteBrowserTestClock
	site    *CompiledSite
	db      *sql.DB
}

func newLifecycleSweepHarness(t *testing.T) *lifecycleSweepHarness {
	t.Helper()
	db := openTestDB(t)
	cat, err := CompileSites([]SitePolicy{sampleSite()})
	if err != nil {
		t.Fatal(err)
	}
	site, _ := cat.Get("oa")
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.StartupTimeoutSeconds = 3
	cfg.ReconnectSeconds = 5
	cfg.IdleTimeoutMinutes = 1
	clock := &remoteBrowserTestClock{now: time.Unix(1_700_100_000, 0)}
	mgr := NewSessionManager(cfg)
	mgr.nowFn = clock.Now
	worker := &fakeWorkerClient{closeCalls: make(chan string, 8)}
	svc := &Service{
		db:               db,
		cfg:              cfg,
		catalog:          cat,
		sessions:         mgr,
		worker:           worker,
		sessionValidator: func(string) bool { return true },
	}
	return &lifecycleSweepHarness{service: svc, worker: worker, clock: clock, site: site, db: db}
}

func (h *lifecycleSweepHarness) reserveActive(t *testing.T, p Principal, requestID string) SessionSnapshot {
	t.Helper()
	vp := browserproto.Viewport{Width: 800, Height: 600, DeviceScaleFactor: 1}
	snap, reused, err := h.service.sessions.Reserve(p, h.site, requestID, vp)
	if err != nil || reused {
		t.Fatalf("Reserve: reused=%v err=%v", reused, err)
	}
	if _, ok := h.service.sessions.MarkReady(snap.ID); !ok {
		t.Fatal("MarkReady failed")
	}
	if _, err := h.service.sessions.AttachController(p, snap.ID, "ctrl-"+requestID, ControllerCallbacks{}); err != nil {
		t.Fatalf("AttachController: %v", err)
	}
	return snap
}

func (h *lifecycleSweepHarness) waitReclaimed(t *testing.T, what string) {
	t.Helper()
	waitForCondition(t, what, func() bool {
		return len(h.service.sessions.ListSnapshots()) == 0
	})
	select {
	case workerID := <-h.worker.closeCalls:
		if !strings.HasPrefix(workerID, "ws_") {
			t.Fatalf("unexpected closed worker session id %q", workerID)
		}
	case <-time.After(time.Second):
		t.Fatalf("worker close was not requested for %s", what)
	}
}

func TestServiceSweepLifecycleTimeoutsLoginAndGrant(t *testing.T) {
	t.Run("startup timeout", func(t *testing.T) {
		h := newLifecycleSweepHarness(t)
		p := Principal{UserID: 1, Username: "admin", Role: "admin", LeaseID: "lease-startup"}
		vp := browserproto.Viewport{Width: 800, Height: 600, DeviceScaleFactor: 1}
		if _, _, err := h.service.sessions.Reserve(p, h.site, "req-startup", vp); err != nil {
			t.Fatal(err)
		}
		h.clock.Add(4 * time.Second)
		h.service.sweepSessions()
		h.waitReclaimed(t, "startup timeout")
	})

	t.Run("detached reconnect expiry", func(t *testing.T) {
		h := newLifecycleSweepHarness(t)
		p := Principal{UserID: 1, Username: "admin", Role: "admin", LeaseID: "lease-detached"}
		vp := browserproto.Viewport{Width: 800, Height: 600, DeviceScaleFactor: 1}
		snap, _, err := h.service.sessions.Reserve(p, h.site, "req-detached", vp)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := h.service.sessions.MarkReady(snap.ID); !ok {
			t.Fatal("MarkReady failed")
		}
		h.clock.Add(6 * time.Second)
		h.service.sweepSessions()
		h.waitReclaimed(t, "detached reconnect expiry")
	})

	t.Run("idle expiry active", func(t *testing.T) {
		h := newLifecycleSweepHarness(t)
		p := Principal{UserID: 1, Username: "admin", Role: "admin", LeaseID: "lease-idle-expiry"}
		h.reserveActive(t, p, "req-idle-expiry")
		h.clock.Add(time.Minute + time.Second)
		h.service.sweepSessions()
		h.waitReclaimed(t, "idle expiry")
	})

	t.Run("login invalid", func(t *testing.T) {
		h := newLifecycleSweepHarness(t)
		p := Principal{UserID: 1, Username: "admin", Role: "admin", LeaseID: "lease-invalid"}
		h.reserveActive(t, p, "req-login-invalid")
		h.service.sessionValidator = func(leaseID string) bool { return leaseID != p.LeaseID }
		h.service.sweepSessions()
		h.waitReclaimed(t, "invalid login")
	})

	t.Run("non-admin grant or policy digest invalid", func(t *testing.T) {
		h := newLifecycleSweepHarness(t)
		p := Principal{UserID: 7, Username: "alice", Role: "user", LeaseID: "lease-grant"}
		tx, err := h.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := SetUserGrantsTx(tx, p.UserID, []UserGrant{{SiteID: "oa", PolicyDigest: h.site.PolicyDigest}}, "admin", h.service.catalog); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		h.reserveActive(t, p, "req-grant")
		// Simulate a sites.toml policy rotation: the persisted digest no longer matches the
		// currently compiled site policy and must fail closed even without a revocation notice.
		if _, err := h.db.Exec(`UPDATE remote_browser_grants SET policy_digest = ? WHERE user_id = ? AND site_id = ?`, "sha256:stale", p.UserID, "oa"); err != nil {
			t.Fatal(err)
		}
		h.service.sweepSessions()
		h.waitReclaimed(t, "invalid grant digest")
	})

	t.Run("admin without row is not swept as grantless", func(t *testing.T) {
		h := newLifecycleSweepHarness(t)
		p := Principal{UserID: 1, Username: "admin", Role: "admin", LeaseID: "lease-admin"}
		h.reserveActive(t, p, "req-admin")
		h.service.sweepSessions()
		if got := len(h.service.sessions.ListSnapshots()); got != 1 {
			t.Fatalf("admin session should survive grant sweep, sessions=%d", got)
		}
	})
}

func TestOfflineWorkerDoesNotReserveQuota(t *testing.T) {
	db := openTestDB(t)
	w := &fakeWorkerClient{openErr: openNotSentError{errors.New("missing socket")}, closeCalls: make(chan string, 1)}
	svc, _ := newHTTPTestService(t, db, w)
	if rec := performRBCreate(t, svc, "offline"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("offline status=%d", rec.Code)
	}
	if len(w.closeCalls) != 0 || len(svc.sessions.ListSnapshots()) != 0 {
		t.Fatal("unsent open occupied a slot or required cleanup")
	}
}

func TestCleanupFailureRetainsQuotaUntilConfirmed(t *testing.T) {
	db := openTestDB(t)
	w := &fakeWorkerClient{closeCalls: make(chan string, 4), closeErr: errors.New("cleanup failed")}
	svc, _ := newHTTPTestService(t, db, w)
	resp := performRBCreate(t, svc, "retry-close")
	if resp.Code != http.StatusCreated {
		t.Fatal(resp.Body.String())
	}
	id := svc.sessions.ListSnapshots()[0].ID
	for i := 0; i < 2; i++ {
		del := performRBDelete(t, svc, id, "lease-retry-close")
		if del.Code != http.StatusServiceUnavailable || !strings.Contains(del.Body.String(), browserproto.CodeCleanupPending) {
			t.Fatalf("close %d: %d %s", i, del.Code, del.Body.String())
		}
		snap := svc.sessions.ListSnapshots()[0]
		if snap.CleanupAttempts != i+1 || snap.CleanupRetryAt.Sub(svc.sessions.Now()) < time.Duration(9<<i)*time.Second {
			t.Fatalf("missing retry backoff: %+v", snap)
		}
		if got := svc.sessions.ListSnapshots(); len(got) != 1 || got[0].State != StateClosing || got[0].CleanupRetryAt.IsZero() {
			t.Fatalf("lost quota: %+v", got)
		}
		if svc.BeginDrain() == nil {
			t.Fatal("drain allowed with cleanup pending")
		}
	}
	w.closeErr = nil
	if del := performRBDelete(t, svc, id, "lease-retry-close"); del.Code != http.StatusNoContent || len(svc.sessions.ListSnapshots()) != 0 {
		t.Fatal("confirmed close did not release quota")
	}
}

type fakeWorkerClient struct {
	closeErr   error
	openErr    error
	closeCalls chan string
}

func (f *fakeWorkerClient) ProbeSite(_ context.Context, site *CompiledSite) SiteStatus {
	return SiteStatus{SiteID: site.Policy.ID, Connected: true, Capabilities: site.Capabilities}
}
func (f *fakeWorkerClient) OpenSession(context.Context, *CompiledSite, browserproto.OpenSessionPayload) (browserproto.OpenSessionResultPayload, error) {
	return browserproto.OpenSessionResultPayload{}, f.openErr
}
func (f *fakeWorkerClient) SyncSession(context.Context, *CompiledSite, string) (browserproto.OpenSessionResultPayload, error) {
	return browserproto.OpenSessionResultPayload{}, errors.New("not implemented")
}
func (f *fakeWorkerClient) CallSession(context.Context, *CompiledSite, string, browserproto.IPCKind, any) (json.RawMessage, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeWorkerClient) CloseSession(_ context.Context, _ *CompiledSite, workerSessionID string) error {
	f.closeCalls <- workerSessionID
	return f.closeErr
}
func (f *fakeWorkerClient) SubscribeSession(context.Context, *CompiledSite, string) (<-chan WorkerEvent, func(), error) {
	return nil, nil, errors.New("not implemented")
}
func (f *fakeWorkerClient) Close() error { return nil }

type blockingOpenWorker struct {
	fakeWorkerClient
	started  chan struct{}
	unblock  chan struct{}
	once     sync.Once
	openOpen browserproto.OpenSessionResultPayload
}

func newBlockingOpenWorker() *blockingOpenWorker {
	return &blockingOpenWorker{
		fakeWorkerClient: fakeWorkerClient{closeCalls: make(chan string, 4)},
		started:          make(chan struct{}),
		unblock:          make(chan struct{}),
		openOpen: browserproto.OpenSessionResultPayload{
			Epoch: 1, ActiveTabID: "t1",
			Tabs: []browserproto.TabState{{TabID: "t1", Active: true, DisplayURL: "https://oa.example.invalid/"}},
		},
	}
}

func (f *blockingOpenWorker) OpenSession(ctx context.Context, site *CompiledSite, req browserproto.OpenSessionPayload) (browserproto.OpenSessionResultPayload, error) {
	f.once.Do(func() { close(f.started) })
	// Deliberately do not select on ctx.Done: Console-side cancellation cannot cross the
	// Unix IPC call by itself, and a real Worker may publish the session just after cancellation.
	<-f.unblock
	return f.openOpen, nil
}

func TestCreateStartupRacingPasswordOrDeleteInvalidationClosesExactlyOnce(t *testing.T) {
	db := openTestDB(t)
	worker := newBlockingOpenWorker()
	svc, _ := newHTTPTestService(t, db, &worker.fakeWorkerClient)
	// Replace the embedded interface value with the blocking implementation (the helper accepts
	// the embedded fake only for convenient initialization of shared fields).
	svc.worker = worker
	valid := atomic.Bool{}
	valid.Store(true)
	svc.sessionValidator = func(string) bool { return valid.Load() }

	type createResult struct {
		code int
		body string
	}
	createDone := make(chan createResult, 1)
	go func() {
		rec := performRBCreate(t, svc, "req-startup-invalidate-race")
		createDone <- createResult{code: rec.Code, body: rec.Body.String()}
	}()
	select {
	case <-worker.started:
	case <-time.After(time.Second):
		t.Fatal("worker open did not start")
	}

	// Password reset and user deletion both invalidate every session for userID. Trigger it
	// while Chromium startup is still in flight, then let the late Worker open complete.
	valid.Store(false)
	svc.InvalidateUser(1)
	close(worker.unblock)

	var res createResult
	select {
	case res = <-createDone:
	case <-time.After(2 * time.Second):
		t.Fatal("create handler did not finish")
	}
	if res.code != http.StatusForbidden {
		t.Fatalf("expected forbidden after login invalidation race, got %d body=%s", res.code, res.body)
	}
	waitForCondition(t, "startup race session reclamation", func() bool {
		return len(svc.sessions.ListSnapshots()) == 0
	})
	closeCount := 0
	for {
		select {
		case <-worker.closeCalls:
			closeCount++
		default:
			if closeCount != 1 {
				t.Fatalf("worker close must execute exactly once, got %d", closeCount)
			}
			return
		}
	}
}

func TestCreateStartupRacingGrantOrPolicyRevocationClosesExactlyOnce(t *testing.T) {
	db := openTestDB(t)
	worker := newBlockingOpenWorker()
	svc, site := newHTTPTestService(t, db, &worker.fakeWorkerClient)
	svc.worker = worker
	svc.sessionValidator = func(string) bool { return true }
	p := Principal{UserID: 7, Username: "alice", Role: "user", LeaseID: "lease-startup-grant-race"}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := SetUserGrantsTx(tx, p.UserID, []UserGrant{{SiteID: "oa", PolicyDigest: site.PolicyDigest}}, "admin", svc.catalog); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	type createResult struct {
		code int
		body string
	}
	createDone := make(chan createResult, 1)
	go func() {
		rec := performRBCreateAs(t, svc, p, "req-startup-grant-race")
		createDone <- createResult{code: rec.Code, body: rec.Body.String()}
	}()
	select {
	case <-worker.started:
	case <-time.After(time.Second):
		t.Fatal("worker open did not start")
	}

	// A sites.toml policy rotation makes the persisted digest stale while startup is in flight.
	// Creation must fail closed even though admission was valid when the request began.
	if _, err := db.Exec(`UPDATE remote_browser_grants SET policy_digest = ? WHERE user_id = ? AND site_id = ?`, "sha256:stale", p.UserID, "oa"); err != nil {
		t.Fatal(err)
	}
	svc.InvalidateUserSite(p.UserID, "oa")
	close(worker.unblock)

	var res createResult
	select {
	case res = <-createDone:
	case <-time.After(2 * time.Second):
		t.Fatal("create handler did not finish")
	}
	if res.code != http.StatusForbidden {
		t.Fatalf("expected forbidden after grant/policy race, got %d body=%s", res.code, res.body)
	}
	waitForCondition(t, "grant race session reclamation", func() bool {
		return len(svc.sessions.ListSnapshots()) == 0
	})
	closeCount := 0
	for {
		select {
		case <-worker.closeCalls:
			closeCount++
		default:
			if closeCount != 1 {
				t.Fatalf("worker close must execute exactly once, got %d", closeCount)
			}
			return
		}
	}
}

func TestInvalidateUserSiteRacingReconnectNeverLeavesLiveController(t *testing.T) {
	for i := 0; i < 30; i++ {
		db := openTestDB(t)
		worker := &fakeWorkerClient{closeCalls: make(chan string, 8)}
		svc, site := newHTTPTestService(t, db, worker)
		p := Principal{UserID: 7, Username: "alice", Role: "user", LeaseID: "lease-reconnect-race"}
		vp := browserproto.Viewport{Width: 800, Height: 600, DeviceScaleFactor: 1}
		snap, _, err := svc.sessions.Reserve(p, site, "req-reconnect-race", vp)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := svc.sessions.MarkReady(snap.ID); !ok {
			t.Fatal("MarkReady failed")
		}
		closeNotified := make(chan string, 1)
		start := make(chan struct{})
		var wg sync.WaitGroup
		var attachErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, attachErr = svc.sessions.AttachController(p, snap.ID, "ctrl-reconnect-race", ControllerCallbacks{
				OnClose: func(reason string) { closeNotified <- reason },
			})
		}()
		go func() {
			defer wg.Done()
			<-start
			svc.InvalidateUserSite(p.UserID, site.Policy.ID)
		}()
		close(start)
		wg.Wait()

		if attachErr == nil {
			select {
			case <-closeNotified:
			case <-time.After(time.Second):
				t.Fatalf("iteration %d: attached controller was not closed by revocation", i)
			}
		}
		waitForCondition(t, "revoked session reclamation", func() bool {
			return len(svc.sessions.ListSnapshots()) == 0
		})
	}
}

func TestSessionManagerRevokeFenceAndConcurrentCreate(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxSessionsTotal = 64
	cfg.MaxSessionsPerUser = 64
	mgr := NewSessionManager(cfg)
	site, _ := CompileSite(sampleSite())
	vp := browserproto.Viewport{Width: 800, Height: 600, DeviceScaleFactor: 1}
	p := Principal{UserID: 7, Username: "alice", Role: "user", LeaseID: "lease-fence"}

	mgr.BlockUserSite(p.UserID, site.Policy.ID)
	if _, _, err := mgr.Reserve(p, site, "blocked-create", vp); !errors.Is(err, ErrRevokeInProgress) {
		t.Fatalf("creation during revoke fence must fail with ErrRevokeInProgress, got %v", err)
	}
	mgr.UnblockUserSite(p.UserID, site.Policy.ID)
	snap, _, err := mgr.Reserve(p, site, "after-fence", vp)
	if err != nil {
		t.Fatalf("creation after fence release: %v", err)
	}
	mgr.Release(snap.ID)

	// Concurrent smoke test for race detector: outcomes may depend on timing, but every
	// Reserve must either succeed cleanly or fail with the explicit revoke fence error.
	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	for i := 0; i < 32; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			userID := int64(100 + i)
			mgr.BlockUserSite(userID, site.Policy.ID)
			done := make(chan struct{})
			go func() {
				mgr.UnblockUserSite(userID, site.Policy.ID)
				close(done)
			}()
			pp := Principal{UserID: userID, Username: "u", Role: "user", LeaseID: "lease-" + strconv.Itoa(i)}
			reserved, _, err := mgr.Reserve(pp, site, "race", vp)
			if err == nil {
				mgr.Release(reserved.ID)
			} else if !errors.Is(err, ErrRevokeInProgress) {
				errCh <- err
			}
			<-done
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("unexpected concurrent reserve error: %v", err)
	}
}

func TestSessionManagerConcurrentBeginDrainSingleWinner(t *testing.T) {
	cfg := DefaultConfig()
	mgr := NewSessionManager(cfg)
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make(chan error, 16)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results <- mgr.BeginDrain()
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
			continue
		}
		if !errors.Is(err, ErrDraining) {
			t.Fatalf("unexpected BeginDrain error: %v", err)
		}
	}
	if successes != 1 {
		t.Fatalf("expected exactly one drain winner, got %d", successes)
	}
	mgr.EndDrain()

	site, _ := CompileSite(sampleSite())
	p := Principal{UserID: 1, Username: "admin", Role: "admin", LeaseID: "lease-drain"}
	vp := browserproto.Viewport{Width: 800, Height: 600, DeviceScaleFactor: 1}
	if _, _, err := mgr.Reserve(p, site, "after-end-drain", vp); err != nil {
		t.Fatalf("Reserve after EndDrain: %v", err)
	}
	if err := mgr.BeginDrain(); !errors.Is(err, ErrSessionConflict) {
		t.Fatalf("BeginDrain with active session must conflict, got %v", err)
	}
}

func TestCreateSessionOpenFailureClosesPossibleLateWorker(t *testing.T) {
	db := openTestDB(t)
	cat, err := CompileSites([]SitePolicy{sampleSite()})
	if err != nil {
		t.Fatal(err)
	}
	guard, err := NewOriginGuard("https://mooncell.example.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.Enabled = true
	fake := &fakeWorkerClient{
		openErr:    errors.New("simulated client-side open timeout"),
		closeCalls: make(chan string, 1),
	}
	svc := &Service{
		db:          db,
		cfg:         cfg,
		catalog:     cat,
		originGuard: guard,
		sessions:    NewSessionManager(cfg),
		worker:      fake,
	}
	body := `{"siteId":"oa","requestId":"req-open-failure","viewport":{"width":800,"height":600}}`
	req := httptest.NewRequest(http.MethodPost, "https://mooncell.example.invalid/api/remote-browser/sessions", strings.NewReader(body))
	req.TLS = &tls.ConnectionState{}
	req.Header.Set("Origin", "https://mooncell.example.invalid")
	req = WithSession(req, 1, "admin", "admin", "lease-open-failure")
	rec := httptest.NewRecorder()
	svc.handleCreateSession(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unexpected status %d body=%s", rec.Code, rec.Body.String())
	}
	select {
	case workerID := <-fake.closeCalls:
		if !strings.HasPrefix(workerID, "ws_") {
			t.Fatalf("unexpected worker session id %q", workerID)
		}
	default:
		t.Fatal("open failure did not issue best-effort worker close")
	}
	if got := len(svc.sessions.CollectMatching("test", func(*Session) bool { return true })); got != 0 {
		t.Fatalf("quota slot was not released after close ownership completed: %d", got)
	}
}

func TestOriginAndSiteHardeningEdgeCases(t *testing.T) {
	for _, badOrigin := range []string{
		"https://oa.example.invalid?",
		"https://oa.example.invalid#",
		"https://oa.example.invalid:0",
		"https://oa.example.invalid:0443",
		"https://oa.example.invalid:http",
	} {
		if _, err := NormalizeOrigin(badOrigin, false, false); err == nil {
			t.Fatalf("expected invalid origin %q to be rejected", badOrigin)
		}
	}
	if _, err := normalizeHostHeader("oa.example.invalid?", "https"); err == nil {
		t.Fatal("expected Host with query to be rejected")
	}
	if _, err := normalizeHostHeader("oa.example.invalid:0443", "https"); err == nil {
		t.Fatal("expected Host with leading-zero port to be rejected")
	}

	rootSite := sampleSite()
	rootSite.WorkerUser = "root"
	if _, err := CompileSite(rootSite); err == nil {
		t.Fatal("worker_user=root must be rejected")
	}
	upperHome := sampleSite()
	upperHome.HomeURL = "https://OA.EXAMPLE.INVALID/"
	s1, err := CompileSite(sampleSite())
	if err != nil {
		t.Fatal(err)
	}
	s2, err := CompileSite(upperHome)
	if err != nil {
		t.Fatal(err)
	}
	if s1.PolicyDigest != s2.PolicyDigest {
		t.Fatalf("home_url host case changed digest: %s != %s", s1.PolicyDigest, s2.PolicyDigest)
	}
}

func TestReconnectExpiryAbortAttachAndOneMinuteIdleLead(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.IdleTimeoutMinutes = 1
	cfg.ReconnectSeconds = 10
	clock := &remoteBrowserTestClock{now: time.Unix(1_700_000_000, 0)}
	mgr := NewSessionManager(cfg)
	mgr.nowFn = clock.Now
	svc := &Service{cfg: cfg, sessions: mgr}
	if lead := svc.idleWarningLead(); lead != 20*time.Second {
		t.Fatalf("expected 1m idle timeout lead=20s, got %v", lead)
	}

	site, _ := CompileSite(sampleSite())
	p := Principal{UserID: 7, Username: "bob", Role: "user", LeaseID: "lease-bob"}
	vp := browserproto.Viewport{Width: 800, Height: 600, DeviceScaleFactor: 1}
	snap, _, err := mgr.Reserve(p, site, "req-reconn", vp)
	if err != nil {
		t.Fatal(err)
	}
	// Starting session must not be attachable before MarkReady.
	if _, err := mgr.AttachController(p, snap.ID, "ctrl-early", ControllerCallbacks{}); !errors.Is(err, ErrSessionConflict) {
		t.Fatalf("expected ErrSessionConflict attaching StateStarting, got %v", err)
	}
	mgr.MarkReady(snap.ID)
	detachedAt := clock.Now()

	// AbortAttachController must restore original DetachedAt rather than sliding reconnect TTL.
	clock.Add(6 * time.Second)
	if _, err := mgr.AttachController(p, snap.ID, "ctrl-abort", ControllerCallbacks{}); err != nil {
		t.Fatalf("AttachController before expiry: %v", err)
	}
	if !mgr.AbortAttachController(snap.ID, "ctrl-abort") {
		t.Fatal("AbortAttachController returned false")
	}
	afterAbort, ok := mgr.GetForLogin(p, snap.ID)
	if !ok || !afterAbort.DetachedAt.Equal(detachedAt) {
		t.Fatalf("AbortAttachController did not preserve DetachedAt: got %v want %v", afterAbort.DetachedAt, detachedAt)
	}

	// Advancing past original reconnectSeconds (6s + 5s = 11s > 10s) must expire both CurrentForLogin and AttachController.
	clock.Add(5 * time.Second)
	if _, found := mgr.CurrentForLogin(p, site.Policy.ID); found {
		t.Fatal("expired detached session must not be returned by CurrentForLogin")
	}
	if _, err := mgr.AttachController(p, snap.ID, "ctrl-late", ControllerCallbacks{}); err == nil {
		t.Fatal("expired detached session must not be attachable")
	}
}

func TestFinalizeSessionCloseWaitsForOpeningBarrier(t *testing.T) {
	db := openTestDB(t)
	cat, _ := CompileSites([]SitePolicy{sampleSite()})
	cfg := DefaultConfig()
	cfg.Enabled = true
	fake := &fakeWorkerClient{closeCalls: make(chan string, 1)}
	svc := &Service{
		db:       db,
		cfg:      cfg,
		catalog:  cat,
		sessions: NewSessionManager(cfg),
		worker:   fake,
	}
	site, _ := cat.Get("oa")
	p := Principal{UserID: 2, Username: "alice", Role: "user", LeaseID: "lease-open-race"}
	snap, _, err := svc.sessions.Reserve(p, site, "req-open-race", browserproto.Viewport{Width: 800, Height: 600})
	if err != nil {
		t.Fatal(err)
	}
	if !svc.sessions.BeginOpening(snap.ID, func() {}) {
		t.Fatal("BeginOpening failed")
	}
	closingSnap, ok := svc.sessions.MarkClosing(snap.ID, "grant_revoked")
	if !ok {
		t.Fatal("MarkClosing failed")
	}
	done := make(chan struct{})
	go func() {
		svc.finalizeSessionClose(closingSnap, "并发撤权")
		close(done)
	}()
	select {
	case <-fake.closeCalls:
		t.Fatal("CloseSession was issued before in-flight OpenSession finished")
	case <-time.After(50 * time.Millisecond):
	}
	svc.sessions.FinishOpening(snap.ID)
	select {
	case <-fake.closeCalls:
	case <-time.After(time.Second):
		t.Fatal("CloseSession was not issued after FinishOpening")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("finalizeSessionClose did not finish")
	}
}
