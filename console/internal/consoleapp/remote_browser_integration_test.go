package consoleapp

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mooncell/console/internal/browserproto"
	"mooncell/console/internal/remotebrowser"
)

func TestRemoteBrowserUserIDGrantIsolationOnRecreateAndLastAdminGuard(t *testing.T) {
	dir := t.TempDir()
	sitesPath := writeRemoteBrowserTestSitesFile(t, dir)

	cfg := &Config{
		Database: DatabaseConfig{Path: filepath.Join(dir, "mc.db")},
		Session:  SessionConfig{TTLHours: 1},
	}
	store := openDB(cfg)
	defer store.Close()
	store.seedAdmin("admin", "Secret123!")

	cat, err := remotebrowser.LoadSitesFile(sitesPath)
	if err != nil {
		t.Fatalf("LoadSitesFile: %v", err)
	}
	oa, _ := cat.Get("oa")

	// 1. Create user "alice" with a valid remote browser grant.
	if err := store.createUserBundle(
		"alice", "Pass123!", "user",
		nil, nil, nil, nil,
		[]remotebrowser.UserGrant{{SiteID: "oa", PolicyDigest: oa.PolicyDigest}},
		cat, "admin",
	); err != nil {
		t.Fatalf("createUserBundle(alice): %v", err)
	}
	aliceUID1, err := store.lookupUserID("alice")
	if err != nil || aliceUID1 <= 0 {
		t.Fatalf("expected valid alice UID, got %d err=%v", aliceUID1, err)
	}

	// 2. Verify updateUserBundle with nil rbGrants preserves existing grants (§5.3).
	if _, err := store.updateUserBundle("alice", "", nil, nil, nil, nil, nil, cat, "admin", nil); err != nil {
		t.Fatalf("updateUserBundle(preserve): %v", err)
	}
	gs, err := remotebrowser.UserGrants(store.db, aliceUID1)
	if err != nil || len(gs) != 1 || gs[0].SiteID != "oa" {
		t.Fatalf("expected preserved grant, got %+v err=%v", gs, err)
	}

	// 3. Delete "alice" and recreate a new user with the same username "alice" -> MUST NOT inherit grants (A05).
	deleted, deletedUID, err := store.deleteUserWithID("alice")
	if err != nil || !deleted || deletedUID != aliceUID1 {
		t.Fatalf("deleteUserWithID(alice) got deleted=%v uid=%d err=%v", deleted, deletedUID, err)
	}
	if err := store.createUserBundle("alice", "Pass456!", "user", nil, nil, nil, nil, nil, cat, "admin"); err != nil {
		t.Fatalf("recreate alice: %v", err)
	}
	aliceUID2, _ := store.lookupUserID("alice")
	if aliceUID2 == aliceUID1 {
		t.Fatalf("expected new autoincrement id on recreate, got %d == %d", aliceUID2, aliceUID1)
	}
	gsAfter, err := remotebrowser.UserGrants(store.db, aliceUID2)
	if err != nil || len(gsAfter) != 0 {
		t.Fatalf("recreated user must not inherit grants, got %+v err=%v", gsAfter, err)
	}

	// 4. Attempting to delete the last admin must roll back any grant cleanup (§5.3).
	adminUID, _ := store.lookupUserID("admin")
	tx, _ := store.db.Begin()
	_ = remotebrowser.SetUserGrantsTx(tx, adminUID, []remotebrowser.UserGrant{{SiteID: "oa", PolicyDigest: oa.PolicyDigest}}, "admin", cat)
	_ = tx.Commit()

	deletedAdmin, _, err := store.deleteUserWithID("admin")
	if err != nil || deletedAdmin {
		t.Fatalf("last admin must not be deleted: deleted=%v err=%v", deletedAdmin, err)
	}
	adminGrants, _ := remotebrowser.UserGrants(store.db, adminUID)
	if len(adminGrants) != 1 {
		t.Fatalf("last-admin rollback must preserve admin grants, got %+v", adminGrants)
	}

	// 5. Verify loginSession carries UserID via sessionWithRole (§5.3).
	tok, _, err := store.createSession("alice")
	if err != nil {
		t.Fatal(err)
	}
	sess, role, ok := store.sessionWithRole(tok)
	if !ok || role != "user" || sess.UserID != aliceUID2 {
		t.Fatalf("sessionWithRole mismatch: ok=%v role=%s sess=%+v wantUID=%d", ok, role, sess, aliceUID2)
	}
}

type consoleappRBFakeWorker struct{}

func (consoleappRBFakeWorker) ProbeSite(_ context.Context, site *remotebrowser.CompiledSite) remotebrowser.SiteStatus {
	return remotebrowser.SiteStatus{SiteID: site.Policy.ID, Connected: true, Capabilities: site.Capabilities}
}
func (consoleappRBFakeWorker) OpenSession(context.Context, *remotebrowser.CompiledSite, browserproto.OpenSessionPayload) (browserproto.OpenSessionResultPayload, error) {
	return browserproto.OpenSessionResultPayload{
		Epoch: 1, ActiveTabID: "t1",
		Tabs: []browserproto.TabState{{TabID: "t1", Active: true, DisplayURL: "https://oa.example.invalid/"}},
	}, nil
}
func (consoleappRBFakeWorker) SyncSession(context.Context, *remotebrowser.CompiledSite, string) (browserproto.OpenSessionResultPayload, error) {
	return browserproto.OpenSessionResultPayload{}, errors.New("not implemented")
}
func (consoleappRBFakeWorker) CallSession(context.Context, *remotebrowser.CompiledSite, string, browserproto.IPCKind, any) (json.RawMessage, error) {
	return nil, errors.New("not implemented")
}
func (consoleappRBFakeWorker) CloseSession(context.Context, *remotebrowser.CompiledSite, string) error {
	return nil
}
func (consoleappRBFakeWorker) SubscribeSession(context.Context, *remotebrowser.CompiledSite, string) (<-chan remotebrowser.WorkerEvent, func(), error) {
	return nil, func() {}, errors.New("not implemented")
}
func (consoleappRBFakeWorker) Close() error { return nil }

func writeRemoteBrowserTestSitesFile(t *testing.T, dir string) string {
	t.Helper()
	sitesPath := filepath.Join(dir, "sites.toml")
	if err := os.WriteFile(sitesPath, []byte(`
[[sites]]
id = "oa"
name = "办公系统"
home_url = "https://oa.example.invalid/"
navigation_origins = ["https://oa.example.invalid"]
resource_origins = []
socket = "/run/mooncell-browser/oa/control.sock"
worker_user = "mooncell-browser-oa"
allow_upload = false
allow_download = false
allow_clipboard = false
max_file_mib = 20
`), 0o600); err != nil {
		t.Fatal(err)
	}
	return sitesPath
}

func newRemoteBrowserServiceForConsoleTest(t *testing.T, store *Store, sitesPath string) *remotebrowser.Service {
	t.Helper()
	cfg := remotebrowser.DefaultConfig()
	cfg.Enabled = true
	cfg.PublicOrigin = "https://mooncell.example.invalid"
	cfg.SitesFile = sitesPath
	svc := remotebrowser.NewService(store.db, cfg)
	if !svc.Ready() {
		t.Fatalf("remote browser service not ready: %v", svc.InitError())
	}
	svc.SetWorkerClient(consoleappRBFakeWorker{})
	return svc
}

func remoteBrowserTestRequest(t *testing.T, method, path string, body string) *http.Request {
	t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, "https://mooncell.example.invalid"+path, reader)
	req.TLS = &tls.ConnectionState{}
	req.Header.Set("Origin", "https://mooncell.example.invalid")
	return remotebrowser.WithSession(req, 1, "admin", "admin", "lease-console-test")
}

func createRemoteBrowserSessionForConsoleTest(t *testing.T, mux *http.ServeMux, requestID string) string {
	t.Helper()
	body := `{"siteId":"oa","requestId":"` + requestID + `","viewport":{"width":800,"height":600}}`
	req := remoteBrowserTestRequest(t, http.MethodPost, "/api/remote-browser/sessions", body)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create remote browser status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.SessionID == "" {
		t.Fatalf("invalid create response %q err=%v", rec.Body.String(), err)
	}
	return out.SessionID
}

func TestSelfUpdateRejectsActiveRemoteBrowserSessionAndEndDrainRestoresAdmission(t *testing.T) {
	dir := t.TempDir()
	cfg := &Config{
		Database: DatabaseConfig{Path: filepath.Join(dir, "mc.db")},
		Session:  SessionConfig{TTLHours: 1},
	}
	store := openDB(cfg)
	defer store.Close()
	sitesPath := writeRemoteBrowserTestSitesFile(t, dir)
	svc := newRemoteBrowserServiceForConsoleTest(t, store, sitesPath)
	mux := http.NewServeMux()
	svc.RegisterRoutes(mux, nil)

	sessionID := createRemoteBrowserSessionForConsoleTest(t, mux, "self-update-rb-1")
	a := &api{
		busy:          map[string]int{},
		appEpoch:      map[string]uint64{},
		remoteBrowser: svc,
	}
	rec := httptest.NewRecorder()
	a.selfUpdate(rec, httptest.NewRequest(http.MethodPost, "/api/console/self-update", nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("active remote browser session must reject self-update with 409, got %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "远程浏览器") {
		t.Fatalf("409 response should identify remote browser occupancy: %s", rec.Body.String())
	}

	// Close the occupied session. The next self-update attempt reaches the later runtime/body
	// validation failure instead of the occupancy conflict; its deferred release must call
	// EndDrain so session creation admission is restored rather than staying closed forever.
	del := httptest.NewRecorder()
	mux.ServeHTTP(del, remoteBrowserTestRequest(t, http.MethodDelete, "/api/remote-browser/sessions/"+sessionID, ""))
	if del.Code != http.StatusNoContent {
		t.Fatalf("delete remote browser status=%d body=%s", del.Code, del.Body.String())
	}
	rec = httptest.NewRecorder()
	a.selfUpdate(rec, httptest.NewRequest(http.MethodPost, "/api/console/self-update", nil))
	if rec.Code == http.StatusConflict {
		t.Fatalf("self-update must not remain occupied after session close, body=%s", rec.Body.String())
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected later validation failure after successful drain, got %d body=%s", rec.Code, rec.Body.String())
	}
	_ = createRemoteBrowserSessionForConsoleTest(t, mux, "self-update-rb-2")
}
