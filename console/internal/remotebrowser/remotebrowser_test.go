package remotebrowser

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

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
	if _, err := mgr.AttachController(p, snap.ID, "ctrl-1", nil); err != nil {
		t.Fatalf("AttachController 1: %v", err)
	}
	if _, err := mgr.AttachController(p, snap.ID, "ctrl-2", nil); !errors.Is(err, ErrControllerConflict) {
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

type fakeWorkerClient struct {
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
	return nil
}
func (f *fakeWorkerClient) SubscribeSession(context.Context, *CompiledSite, string) (<-chan WorkerEvent, func(), error) {
	return nil, nil, errors.New("not implemented")
}
func (f *fakeWorkerClient) Close() error { return nil }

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
