package consoleapp

import (
	"net/http"
	"net/url"
	"testing"
)

func TestHistoryQueryUsesAppLogScope(t *testing.T) {
	app := appConfig{Type: "native-binary", Runner: "pm2", Pm2Name: "owned-process", LogPaths: []string{"/srv/apps/owned/app.log"}}
	q := url.Values{
		"source": {"pm2-out"}, "runner": {"nohup"}, "agent": {"other-agent"},
		"pm2Name": {"unrelated-process"}, "binPath": {"/srv/apps/other/app"}, "q": {"failure"}, "cursor": {"page-two"},
	}
	clean, status := historyAgentQuery(q, app)
	if status != 0 || clean.Get("runner") != "pm2" || clean.Get("pm2Name") != "owned-process" ||
		clean.Has("agent") || clean.Has("binPath") || clean.Get("q") != "failure" || clean.Get("cursor") != "page-two" {
		t.Fatalf("history routing must come from the app configuration: %d %v", status, clean)
	}
	q.Set("source", "journal")
	if _, status := historyAgentQuery(q, app); status != http.StatusBadRequest {
		t.Fatalf("journal source must be rejected for this runner, got %d", status)
	}
	q.Set("source", "file")
	q.Set("path", "/srv/apps/other/app.log")
	if _, status := historyAgentQuery(q, app); status != http.StatusForbidden {
		t.Fatalf("undeclared file must be forbidden, got %d", status)
	}
	q.Set("path", "/srv/apps/owned/app.log")
	if clean, status := historyAgentQuery(q, app); status != 0 || clean.Get("path") != q.Get("path") {
		t.Fatalf("declared file should be allowed: %d %v", status, clean)
	}
}
