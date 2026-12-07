package consoleapp

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestUpgradeSnapshotIncludesCommittedWALDataAndKey(t *testing.T) {
	dir := t.TempDir()
	cfg := &Config{Database: DatabaseConfig{Path: filepath.Join(dir, "source.db")},
		ETL: ETLConfig{Enabled: true, KeyFile: filepath.Join(dir, "fixture.key")}}
	if err := os.WriteFile(cfg.ETL.KeyFile, []byte("fixture-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := openDB(cfg)
	defer s.Close()
	if _, err := s.db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		t.Fatal(err)
	}
	if err := s.putEntity("app", "fixture", []byte(`{"id":"fixture","name":"before"}`)); err != nil {
		t.Fatal(err)
	}
	a := &api{store: s, upgradeConfig: cfg}
	snap, err := a.backupBeforeSelfUpdate(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if key, err := os.ReadFile(filepath.Join(snap, "mooncell-etl.key")); err != nil || string(key) != "fixture-key" {
		t.Fatalf("snapshot missing its key: %v", err)
	}
	if err := s.putEntity("app", "fixture", []byte(`{"id":"fixture","name":"after"}`)); err != nil {
		t.Fatal(err)
	}
	backup, err := sql.Open("sqlite", filepath.Join(snap, "mooncell.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Close()
	var value string
	if err := backup.QueryRow(`SELECT json_extract(data,'$.name') FROM entities WHERE kind='app' AND id=?`, "fixture").Scan(&value); err != nil || value != "before" {
		t.Fatalf("unexpected snapshot state %q (%v)", value, err)
	}
	cfg.ETL.KeyFile = filepath.Join(dir, "missing.key")
	if _, err := a.backupBeforeSelfUpdate(t.Context()); err == nil {
		t.Fatal("snapshot without the required ETL key succeeded")
	}
	if entries, err := os.ReadDir(filepath.Dir(snap)); err != nil || len(entries) != 1 {
		t.Fatalf("incomplete snapshot leaked: %v (%v)", entries, err)
	}
}
