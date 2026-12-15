package consoleapp

import (
	"os"
	"path/filepath"
	"testing"

	"mooncell/console/internal/remotebrowser"
)

func TestRemoteBrowserUserIDGrantIsolationOnRecreateAndLastAdminGuard(t *testing.T) {
	dir := t.TempDir()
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
	if err := store.updateUserBundle("alice", "", nil, nil, nil, nil, nil, cat, "admin", nil); err != nil {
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
