package browserworker

import (
	"testing"

	"mooncell/console/internal/remotebrowser"
)

func TestValidateWorkerFetchURLWebSocketResourceOrigins(t *testing.T) {
	site, err := remotebrowser.CompileSite(remotebrowser.SitePolicy{
		ID:                "oa",
		Name:              "测试站点",
		HomeURL:           "http://oa.example.test/",
		NavigationOrigins: []string{"http://oa.example.test"},
		ResourceOrigins:   []string{"wss://events.example.test"},
		Socket:            "/tmp/oa.sock",
		WorkerUser:        "nobody",
	})
	if err != nil {
		t.Fatalf("CompileSite: %v", err)
	}
	if _, err := validateWorkerFetchURL(site, "wss://events.example.test/socket", "WebSocket", false); err != nil {
		t.Fatalf("allowed websocket resource rejected: %v", err)
	}
	if _, err := validateWorkerFetchURL(site, "wss://evil.example.test/socket", "WebSocket", false); err == nil {
		t.Fatal("out-of-scope websocket resource must be rejected")
	}
	if _, err := validateWorkerFetchURL(site, "https://events.example.test/socket", "WebSocket", false); err == nil {
		t.Fatal("non-websocket scheme must be rejected for websocket resource")
	}
}
