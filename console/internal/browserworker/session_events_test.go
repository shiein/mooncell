package browserworker

import (
	"strings"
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

func TestValidatePausedFetchRedirectTargets(t *testing.T) {
	site, err := remotebrowser.CompileSite(remotebrowser.SitePolicy{
		ID:                "oa",
		Name:              "测试站点",
		HomeURL:           "http://oa.example.test/",
		NavigationOrigins: []string{"http://oa.example.test"},
		ResourceOrigins:   []string{"https://assets.example.test"},
		Socket:            "/tmp/oa.sock",
		WorkerUser:        "nobody",
	})
	if err != nil {
		t.Fatalf("CompileSite: %v", err)
	}
	if err := validatePausedFetchRedirect(site, "http://oa.example.test/start", "../next", "Document", true); err != nil {
		t.Fatalf("same-site relative redirect rejected: %v", err)
	}
	for _, location := range []string{
		"http://evil.example.test/landing",
		"http://oa.example.test@evil.example.test/landing",
		"file:///etc/passwd",
		"https://assets.example.test/must-not-be-top-level",
		`/\assets.example.test/whatwg-backslash`,
		`\\evil.example.test/whatwg-backslash`,
		"http://oa.example.test/\r\nX-Injected: 1",
	} {
		if err := validatePausedFetchRedirect(site, "http://oa.example.test/start", location, "Document", true); err == nil {
			t.Fatalf("redirect target %q must be rejected", location)
		}
	}
	if err := validatePausedFetchRedirect(site, "http://oa.example.test/app.js", "https://assets.example.test/app.js", "Script", false); err != nil {
		t.Fatalf("resource-origin script redirect rejected: %v", err)
	}
	if err := validatePausedFetchRedirect(site, "http://oa.example.test/app.js", "http://evil.example.test/app.js", "Script", false); err == nil {
		t.Fatal("cross-origin script redirect must be rejected")
	}
}

func TestIsTopLevelFrameFailsClosedForUnknownFrames(t *testing.T) {
	c := &sessionController{
		tabs:       make(map[string]*sessionTab),
		byTargetID: make(map[string]*sessionTab),
	}
	tab := &sessionTab{
		id:          "t1",
		targetID:    "target-1",
		mainFrameID: "frame-main",
		childFrames: map[string]struct{}{"frame-child": {}},
	}
	c.tabs["t1"] = tab
	c.byTargetID["target-1"] = tab

	if !c.isTopLevelFrame("frame-main") {
		t.Fatal("main frame must be top-level")
	}
	if !c.isTopLevelFrame("frame-unknown-popup") {
		t.Fatal("unknown frame must fail closed as top-level")
	}
	if c.isTopLevelFrame("frame-child") {
		t.Fatal("known attached child frame must be classified as subframe")
	}
}

func TestSanitizeTabTitleRedactsURLLikeTransientTitles(t *testing.T) {
	got := sanitizeTabTitle("http://oa.example.test/detail?ticket=OA-1001&secret=hidden#frag")
	if got != "http://oa.example.test/detail" {
		t.Fatalf("URL-like transient title leaked query/fragment: %q", got)
	}
	if strings.Contains(got, "secret") || strings.Contains(got, "ticket") {
		t.Fatalf("sanitized title still contains sensitive query data: %q", got)
	}
	if got := sanitizeTabTitle("审批详情 OA-1001"); got != "审批详情 OA-1001" {
		t.Fatalf("ordinary page title was rewritten: %q", got)
	}
	got = sanitizeTabTitleForURL(
		"127.0.0.1:58225/detail?ticket=OA-1001&secret=hidden",
		"http://127.0.0.1:58225/detail?ticket=OA-1001&secret=hidden",
	)
	if got != "http://127.0.0.1:58225/detail" {
		t.Fatalf("schemeless URL-like transient title leaked query data: %q", got)
	}
}
