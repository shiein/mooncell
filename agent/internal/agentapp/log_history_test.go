package agentapp

import (
	"compress/gzip"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func historyTestRequest(t *testing.T, a *agent, id, endpoint string, q url.Values, status int, out any) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/api/apps/"+id+"/logs/history"+endpoint+"?"+q.Encode(), nil)
	r.SetPathValue("id", id)
	w := httptest.NewRecorder()
	if endpoint == "/files" {
		a.logHistoryFiles(w, r)
	} else {
		a.searchLogHistory(w, r)
	}
	if w.Code != status {
		t.Fatalf("want %d, got %d: %s", status, w.Code, w.Body)
	}
	if out != nil {
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFileLogHistorySnapshotLineAndContext(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "app.log")
	if err := os.WriteFile(path, []byte("first\r\nsecond\nthird\nfourth\nfifth"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &agent{cfg: &Config{Paths: PathsConfig{LogRoots: []string{root}}}}
	q := url.Values{"source": {"file"}, "path": {path}}
	var catalog struct{ Files []historyFileInfo }
	historyTestRequest(t, a, "app", "/files", q, http.StatusOK, &catalog)
	if len(catalog.Files) != 1 || !catalog.Files[0].Current {
		t.Fatalf("unexpected files: %+v", catalog)
	}
	q.Set("file", catalog.Files[0].ID)
	q.Set("afterLine", "2")
	q.Set("limit", "2")

	var page historyPage
	historyTestRequest(t, a, "app", "", q, http.StatusOK, &page)
	if len(page.Items) != 2 || page.Items[0].Line != 3 || page.Items[0].Text != "third" || page.Next == "" {
		t.Fatalf("unexpected page: %+v", page)
	}
	continuation := url.Values{"source": {"file"}, "path": {path}, "snapshot": {page.Snapshot}, "cursor": {page.Next}}
	historyTestRequest(t, a, "other-app", "", continuation, http.StatusConflict, nil)

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString("\nafter-snapshot\n")
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	var following historyPage
	historyTestRequest(t, a, "app", "", continuation, http.StatusOK, &following)
	if len(following.Items) != 1 || following.Items[0].Text != "fifth" || following.Items[0].Line != 5 || following.Next != "" {
		t.Fatalf("appends must not enter an existing snapshot: %+v", following)
	}

	around := url.Values{"source": {"file"}, "path": {path}, "snapshot": {page.Snapshot}, "anchor": {following.Items[0].Anchor}}
	var context historyPage
	historyTestRequest(t, a, "app", "", around, http.StatusOK, &context)
	if len(context.Items) != 5 || context.Items[0].Text != "first" || !context.Items[4].Target {
		t.Fatalf("context across a page boundary: %+v", context)
	}

	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("fresh log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	historyTestRequest(t, a, "app", "", continuation, http.StatusConflict, nil)
	historyTestRequest(t, a, "app", "", q, http.StatusConflict, nil)
}

func TestFileLogHistorySearchesSupportedArchivesAndLongLines(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "app.log")
	if err := os.WriteFile(path, []byte(strings.Repeat("a", 32764)+"needle\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path + ".1.gz")
	if err != nil {
		t.Fatal(err)
	}
	z := gzip.NewWriter(f)
	if _, err := z.Write([]byte("skip\nneedle in archive\n")); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := os.WriteFile(path+".unrelated", []byte("needle from a different log"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".unrelated", path+".2"); err != nil {
		t.Fatal(err)
	}
	a := &agent{cfg: &Config{Paths: PathsConfig{LogRoots: []string{root}}}}
	q := url.Values{"source": {"file"}, "path": {path}, "q": {"needle"}, "limit": {"1"}}
	var first historyPage
	historyTestRequest(t, a, "app", "", q, http.StatusOK, &first)
	if first.FileCount != 2 || len(first.Items) != 1 || first.Items[0].File != "app.log.1.gz" ||
		first.Items[0].Line != 2 || first.Next == "" || len(first.Warnings) != 1 {
		t.Fatalf("unexpected archive search: %+v", first)
	}
	around := url.Values{"source": {"file"}, "path": {path}, "snapshot": {first.Snapshot}, "anchor": {first.Items[0].Anchor}}
	var spool *cachedHistoryArchive
	for _, cached := range a.logHistory.archives.entries {
		spool = cached
	}
	historyTestRequest(t, a, "app", "", around, http.StatusOK, nil)
	if spool == nil || len(a.logHistory.archives.entries) != 1 {
		t.Fatal("archive spool should survive a context read")
	}
	for _, cached := range a.logHistory.archives.entries {
		if cached != spool {
			t.Fatal("context must reuse decompressed archive")
		}
	}
	var next historyPage
	q.Set("snapshot", first.Snapshot)
	q.Set("cursor", first.Next)
	historyTestRequest(t, a, "app", "", q, http.StatusOK, &next)
	if len(next.Items) != 1 || next.Items[0].File != "app.log" || !next.Items[0].Truncated ||
		next.Items[0].Line != 1 || next.Next != "" {
		t.Fatalf("missing match across buffers or unexpected continuation: %+v", next)
	}
}

func TestFileLogHistoryContinuesAfterEmptyScanWindow(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "app.log")
	data := strings.Repeat("noise\n", historyScanRows) + "needle\n"
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &agent{cfg: &Config{Paths: PathsConfig{LogRoots: []string{root}}}}
	q := url.Values{"source": {"file"}, "path": {path}, "q": {"needle"}}
	var first historyPage
	historyTestRequest(t, a, "app", "", q, http.StatusOK, &first)
	if len(first.Items) != 0 || first.Scanned != historyScanRows || first.Next == "" {
		t.Fatalf("query should have a continuation even when no matches in the first chunk: %+v", first)
	}
	var next historyPage
	q.Set("snapshot", first.Snapshot)
	q.Set("cursor", first.Next)
	historyTestRequest(t, a, "app", "", q, http.StatusOK, &next)
	if len(next.Items) != 1 || next.Items[0].Line != historyScanRows+1 || next.Next != "" {
		t.Fatalf("continuation lost file position: %+v", next)
	}
}

func TestPM2LogHistoryUsesTrackedProcessPaths(t *testing.T) {
	data := []byte(`[
		{"name":"mine","pm2_env":{"pm_out_log_path":"/logs/stdout-0.log","pm_err_log_path":"/logs/stderr.log"}},
		{"name":"mine","pm2_env":{"pm_out_log_path":"/logs/stdout-1.log","pm_err_log_path":"/logs/stderr.log"}},
		{"name":"other","pm2_env":{"pm_out_log_path":"/logs/other.log"}}
	]`)
	out, err := pm2HistoryPaths(data, "mine", "pm2-out")
	if err != nil || strings.Join(out, ",") != "/logs/stdout-0.log,/logs/stdout-1.log" {
		t.Fatalf("unexpected PM2 stdout paths: %v %v", out, err)
	}
	out, err = pm2HistoryPaths(data, "mine", "pm2-err")
	if err != nil || strings.Join(out, ",") != "/logs/stderr.log" {
		t.Fatalf("unexpected PM2 stderr paths: %v %v", out, err)
	}
}

func TestHistorySupportsScopedDefaultPathsAndRotations(t *testing.T) {
	t.Setenv("PM2_HOME", t.TempDir())
	dir := pm2DefaultHistoryDir()
	deploy := t.TempDir()
	a := &agent{cfg: &Config{Paths: PathsConfig{DeployRoots: []string{deploy}, LogRoots: []string{t.TempDir()}}}}
	pm2 := historySource{kind: "pm2-out", pm2Name: "deploy-owned"}
	if got := a.historyLogRoots(pm2, filepath.Join(dir, "deploy-owned-out-7.log")); len(got) != 1 || got[0] != dir {
		t.Fatalf("PM2 default stdout directory rejected: %v", got)
	}
	if got := a.historyLogRoots(pm2, filepath.Join(dir, "deploy-other-out-7.log")); len(got) != 1 || got[0] == dir {
		t.Fatalf("history scope must not admit another process log: %v", got)
	}
	for _, tc := range []struct{ kind, name string }{
		{"pm2-out", "deploy-order-api-out.log"},
		{"pm2-err", "deploy-order-api-error-7.log"},
		{"pm2-err", "deploy-order_api-err.log"},
	} {
		src := historySource{kind: tc.kind, pm2Name: "deploy-order_api"}
		if got := a.historyLogRoots(src, filepath.Join(dir, tc.name)); len(got) != 1 || got[0] != dir {
			t.Fatalf("PM2 default path rejected: %s (%v)", tc.name, got)
		}
	}
	src := historySource{kind: "pm2-err", pm2Name: "deploy-order_api"}
	if got := a.historyLogRoots(src, filepath.Join(dir, "deploy-order-api-other-error-7.log")); got[0] == dir {
		t.Fatalf("another application's PM2 log was accepted: %v", got)
	}
	bin := filepath.Join(deploy, "app")
	if got := a.nohupReadLogRoots(bin, bin+".nohup.log"); len(got) != 1 || got[0] != deploy {
		t.Fatalf("nohup's precise fallback should be readable: %v", got)
	}
	for _, name := range []string{"app.log.0", "app.log.2026-12-03.0.gz", "app-2026-12-03.1.log.gz", "app-2026-12-03T10-13-00.000.log"} {
		if !isLogRotation("app.log", name) {
			t.Errorf("expected a supported rotation: %s", name)
		}
	}
	if isLogRotation("app.log", "app-other.log.0") {
		t.Fatal("an unrelated log must not enter the rotation family")
	}
}

func TestHistoryArchiveIdleExpiryKeepsActiveReader(t *testing.T) {
	file, err := os.Create(filepath.Join(t.TempDir(), "archive"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	if _, err := file.WriteString("fixture"); err != nil {
		t.Fatal(err)
	}
	reader, err := duplicateHistoryFile(file)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	key := historyArchiveKey{id: "archive"}
	entry := &cachedHistoryArchive{file: file, used: time.Now(), timer: time.NewTimer(time.Hour)}
	defer entry.timer.Stop()
	cache := historyArchiveCache{entries: map[historyArchiveKey]*cachedHistoryArchive{key: entry}}
	cache.expireIdle(key, entry)
	if cache.entries[key] != entry {
		t.Fatal("recently used archive was evicted")
	}
	entry.used = time.Now().Add(-historyArchiveIdleTTL)
	cache.expireIdle(key, entry)
	if cache.entries[key] != nil {
		t.Fatal("idle archive was retained")
	}
	if _, err := file.Stat(); err == nil {
		t.Fatal("cache descriptor still open after eviction")
	}
	data := make([]byte, len("fixture"))
	if _, err := reader.ReadAt(data, 0); err != nil || string(data) != "fixture" {
		t.Fatalf("eviction interrupted an active reader: %q, %v", data, err)
	}
}

func TestJournalHistoryPaginatesAndReturnsContext(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	script := `#!/bin/sh
	unit= reverse= cursor= after= since=
for arg in "$@"; do
  case "$arg" in
    --unit=*) unit=${arg#*=};;
    --reverse) reverse=yes;;
    --cursor=*) cursor=${arg#*=};;
    --after-cursor=*) after=${arg#*=};;
    --since=*) since=${arg#*=};;
  esac
done
[ "$unit" = deploy-app ] || exit 2
if [ -n "$cursor$after" ]; then
  [ -z "$since" ] || exit 4
else
  [ -n "$since" ] || exit 5
fi
row() { printf '{"__CURSOR":"c%s","__REALTIME_TIMESTAMP":"170000000000000%s","MESSAGE":"line %s","PRIORITY":"6"}\n' "$1" "$1" "$1"; }
case "$reverse:$cursor:$after" in
    ::) row 1; row 2; row 3; row 4; row 5;;
    :c2:) row 2; row 3; row 4; row 5;;
    yes:c3:) row 3; row 2; row 1; printf '{"__CURSOR":"older","__REALTIME_TIMESTAMP":"1699999999000000","MESSAGE":"out of range"}\n';;
    ::c3) row 4; row 5;;
    *) exit 3;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "journalctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	a := &agent{}
	q := url.Values{"source": {"journal"}, "runner": {"systemd"}, "since": {"1700000000"}, "limit": {"2"}}
	var first historyPage
	historyTestRequest(t, a, "app", "", q, http.StatusOK, &first)
	if len(first.Items) != 2 || first.Items[1].Text != "line 2" || first.Next == "" {
		t.Fatalf("unexpected first journal page: %+v", first)
	}
	q.Set("snapshot", first.Snapshot)
	q.Set("cursor", first.Next)
	var next historyPage
	historyTestRequest(t, a, "app", "", q, http.StatusOK, &next)
	if len(next.Items) != 2 || next.Items[0].Text != "line 3" || next.Items[0].Line != 0 {
		t.Fatalf("cursor position or line numbering is wrong: %+v", next)
	}
	q.Del("cursor")
	q.Set("anchor", next.Items[0].Anchor)
	var around historyPage
	historyTestRequest(t, a, "app", "", q, http.StatusOK, &around)
	if len(around.Items) != 5 || around.Items[0].Text != "line 1" || !around.Items[2].Target {
		t.Fatalf("journal context is out of order: %+v", around)
	}
}
