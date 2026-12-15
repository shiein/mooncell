package remotebrowser_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	_ "modernc.org/sqlite"

	"mooncell/console/internal/browserproto"
	"mooncell/console/internal/browserworker"
	"mooncell/console/internal/remotebrowser"
)

type oaTelemetryEvent struct {
	Kind string         `json:"kind"`
	Data map[string]any `json:"data"`
	At   int64          `json:"at"`
}

type oaTelemetryLog struct {
	mu    sync.Mutex
	items []oaTelemetryEvent
}

func (l *oaTelemetryLog) add(ev oaTelemetryEvent) {
	l.mu.Lock()
	l.items = append(l.items, ev)
	l.mu.Unlock()
}

func (l *oaTelemetryLog) wait(kind string, timeout time.Duration, pred func(oaTelemetryEvent) bool) (oaTelemetryEvent, bool) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		l.mu.Lock()
		for _, ev := range l.items {
			if ev.Kind == kind && (pred == nil || pred(ev)) {
				l.mu.Unlock()
				return ev, true
			}
		}
		l.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	return oaTelemetryEvent{}, false
}

func (l *oaTelemetryLog) count(kind string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, ev := range l.items {
		if ev.Kind == kind {
			n++
		}
	}
	return n
}

type oaTestServer struct {
	server    *httptest.Server
	cross     *httptest.Server
	crossHits *atomic.Int32
	log       *oaTelemetryLog
}

func originOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func startOATestServer(t *testing.T) *oaTestServer {
	t.Helper()
	html, err := os.ReadFile("testdata/oa_test_page.html")
	if err != nil {
		t.Fatal(err)
	}
	log := &oaTelemetryLog{}

	crossHits := &atomic.Int32{}
	crossMux := http.NewServeMux()
	crossMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		crossHits.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><meta charset="utf-8"><title>跨站目标</title><h1>不应到达的跨站目标</h1>`)
	})
	cross := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		crossMux.ServeHTTP(w, r)
	}))
	t.Cleanup(cross.Close)

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(html)
	})
	mux.HandleFunc("/telemetry", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<10))
		if err != nil {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		var ev oaTelemetryEvent
		if err := json.Unmarshal(body, &ev); err == nil && ev.Kind != "" {
			log.add(ev)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/detail", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><meta charset="utf-8"><title>审批详情</title><h1>审批详情 OA-1001</h1><p>金额 ¥1,234.50</p><script>navigator.sendBeacon('/telemetry',JSON.stringify({kind:'detail-loaded',data:{},at:Date.now()}));</script>`)
	})
	mux.HandleFunc("/basic", func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := r.BasicAuth(); !ok {
			w.Header().Set("WWW-Authenticate", `Basic realm="isolated-oa"`)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "authentication required")
			return
		}
		_, _ = io.WriteString(w, "unexpected authenticated response")
	})
	mux.HandleFunc("/redirect-cross", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, cross.URL+"/landed", http.StatusFound)
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			CompressionMode:    websocket.CompressionDisabled,
			InsecureSkipVerify: true,
		})
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		for {
			typ, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			if typ == websocket.MessageText && string(data) == "oa-ping" {
				_ = conn.Write(ctx, websocket.MessageText, []byte("oa-pong"))
			}
		}
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return &oaTestServer{server: server, cross: cross, crossHits: crossHits, log: log}
}

type wsFrameObservation struct {
	Header    browserproto.FrameHeader
	Bytes     int
	ArrivedAt time.Time
}

type wsProbe struct {
	conn    *websocket.Conn
	writeMu sync.Mutex

	mu           sync.Mutex
	events       []browserproto.ServerEvent
	frames       []wsFrameObservation
	readTypes    []string
	lastReadErr  error
	badFrameErrs []string
}

func (p *wsProbe) writeJSON(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	return p.conn.Write(ctx, websocket.MessageText, data)
}

func (p *wsProbe) readLoop() {
	for {
		typ, data, err := p.conn.Read(context.Background())
		if err != nil {
			p.mu.Lock()
			p.lastReadErr = err
			p.mu.Unlock()
			return
		}
		p.mu.Lock()
		p.readTypes = append(p.readTypes, fmt.Sprintf("%v/%d", typ, len(data)))
		p.mu.Unlock()
		if typ == websocket.MessageBinary {
			hdr, _, decErr := browserproto.DecodeBinaryFrame(data)
			if decErr != nil {
				p.mu.Lock()
				p.badFrameErrs = append(p.badFrameErrs, decErr.Error())
				p.mu.Unlock()
				continue
			}
			p.mu.Lock()
			p.frames = append(p.frames, wsFrameObservation{Header: hdr, Bytes: len(data), ArrivedAt: time.Now()})
			p.mu.Unlock()
			_ = p.writeJSON(browserproto.ClientMessage{
				Type:  browserproto.MsgFrameAck,
				TabID: hdr.TabID,
				Epoch: hdr.Epoch,
				Seq:   hdr.Seq,
			})
			continue
		}
		if typ != websocket.MessageText {
			continue
		}
		var evt browserproto.ServerEvent
		if err := browserproto.DecodeStrictJSON(data, &evt); err == nil {
			p.mu.Lock()
			p.events = append(p.events, evt)
			p.mu.Unlock()
		}
	}
}

func (p *wsProbe) waitEvent(timeout time.Duration, pred func(browserproto.ServerEvent) bool) (browserproto.ServerEvent, bool) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		for _, ev := range p.events {
			if pred(ev) {
				p.mu.Unlock()
				return ev, true
			}
		}
		p.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	return browserproto.ServerEvent{}, false
}

func (p *wsProbe) latestEpoch() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	var epoch uint64
	for _, ev := range p.events {
		if ev.Epoch > epoch {
			epoch = ev.Epoch
		}
	}
	return epoch
}

func (p *wsProbe) latestActiveTab() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	active := ""
	for _, ev := range p.events {
		if ev.ActiveTabID != "" {
			active = ev.ActiveTabID
		}
	}
	return active
}

func (p *wsProbe) waitFrameMatching(timeout time.Duration, pred func(wsFrameObservation) bool) (wsFrameObservation, bool) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		for _, f := range p.frames {
			if pred(f) {
				p.mu.Unlock()
				return f, true
			}
		}
		p.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	return wsFrameObservation{}, false
}

func (p *wsProbe) frameCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.frames)
}

func (p *wsProbe) frameBytes() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, f := range p.frames {
		n += f.Bytes
	}
	return n
}

func (p *wsProbe) eventCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.events)
}

func (p *wsProbe) waitEventAfter(start int, timeout time.Duration, pred func(browserproto.ServerEvent) bool) (browserproto.ServerEvent, bool) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		for i := start; i < len(p.events); i++ {
			if pred(p.events[i]) {
				ev := p.events[i]
				p.mu.Unlock()
				return ev, true
			}
		}
		p.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	return browserproto.ServerEvent{}, false
}

func (p *wsProbe) waitFrameSince(index int, timeout time.Duration) (wsFrameObservation, bool) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		if len(p.frames) > index {
			f := p.frames[index]
			p.mu.Unlock()
			return f, true
		}
		p.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	return wsFrameObservation{}, false
}

type liveOAHarness struct {
	console  *httptest.Server
	service  *remotebrowser.Service
	worker   *browserworker.Server
	oa       *oaTestServer
	hostport string
	touchMu  sync.Mutex
	touches  int
}

func openLiveTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE entities (
		seq INTEGER PRIMARY KEY AUTOINCREMENT,
		kind TEXT NOT NULL,
		id TEXT NOT NULL,
		data TEXT NOT NULL,
		UNIQUE(kind, id)
	)`); err != nil {
		t.Fatal(err)
	}
	if err := remotebrowser.Migrate(db); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func startLiveOAHarness(t *testing.T) *liveOAHarness {
	t.Helper()
	browserBin := os.Getenv("MOONCELL_TEST_BROWSER_BIN")
	if browserBin == "" {
		t.Skip("set MOONCELL_TEST_BROWSER_BIN to run live Chromium OA integration test")
	}
	if st, err := os.Stat(browserBin); err != nil || st.IsDir() {
		t.Skipf("MOONCELL_TEST_BROWSER_BIN is not an executable file: %s", browserBin)
	}
	if os.Geteuid() == 0 {
		t.Skip("worker correctly refuses to run as root")
	}
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	oa := startOATestServer(t)
	tmp, err := os.MkdirTemp("/tmp", "rb-live-oa-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	sockPath := filepath.Join(tmp, "w", "c.sock")
	workDir := filepath.Join(tmp, "browser-work")
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	navOrigin := originOf(oa.server.URL)
	wsOrigin := "ws://" + oa.server.Listener.Addr().String()
	sitesTOML := fmt.Sprintf(`[[sites]]
id = "oa"
name = "隔离 OA"
home_url = %q
navigation_origins = [%q]
resource_origins = [%q]
socket = %q
worker_user = %q
allow_upload = false
allow_download = false
allow_clipboard = false
max_file_mib = 20
`, oa.server.URL+"/", navOrigin, wsOrigin, sockPath, current.Username)
	sitesPath := filepath.Join(tmp, "sites.toml")
	if err := os.WriteFile(sitesPath, []byte(sitesTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	catalog, err := remotebrowser.LoadSitesFile(sitesPath)
	if err != nil {
		t.Fatal(err)
	}
	site, ok := catalog.Get("oa")
	if !ok {
		t.Fatal("compiled catalog missing oa")
	}

	loaded := &browserworker.LoadedConfig{
		Worker: browserworker.WorkerConfig{
			SiteID:      "oa",
			ConsoleUser: current.Username,
			SitesFile:   sitesPath,
			BrowserBin:  browserBin,
			WorkDir:     workDir,
		},
		Site: site,
	}
	workerSrv, err := browserworker.NewServer(loaded)
	if err != nil {
		t.Fatal(err)
	}
	workerCtx, stopWorker := context.WithCancel(context.Background())
	workerErr := make(chan error, 1)
	go func() { workerErr <- workerSrv.Serve(workerCtx) }()
	t.Cleanup(func() {
		stopWorker()
		select {
		case <-workerErr:
		case <-time.After(3 * time.Second):
		}
	})
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(sockPath); err == nil {
			break
		}
		select {
		case serveErr := <-workerErr:
			t.Fatalf("worker exited before socket appeared: %v", serveErr)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("worker socket did not appear")
		}
		time.Sleep(10 * time.Millisecond)
	}

	mux := http.NewServeMux()
	console := httptest.NewUnstartedServer(mux)
	hostport := console.Listener.Addr().String()
	publicOrigin := "https://" + hostport
	cfg := remotebrowser.DefaultConfig()
	cfg.Enabled = true
	cfg.PublicOrigin = publicOrigin
	cfg.TrustedProxies = []string{"127.0.0.1/32", "::1/128"}
	cfg.SitesFile = sitesPath
	cfg.StartupTimeoutSeconds = 15
	cfg.IdleTimeoutMinutes = 15
	cfg.ReconnectSeconds = 30
	db := openLiveTestDB(t)
	svc := remotebrowser.NewService(db, cfg)
	if !svc.Ready() {
		t.Fatalf("remote browser service not ready: %v", svc.InitError())
	}
	h := &liveOAHarness{console: console, service: svc, worker: workerSrv, oa: oa, hostport: hostport}
	svc.SetSessionValidator(func(string) bool { return true })
	svc.SetTouchSession(func(string) {
		h.touchMu.Lock()
		h.touches++
		h.touchMu.Unlock()
	})
	svc.Start()
	t.Cleanup(svc.Close)
	principalWrap := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			next(w, remotebrowser.WithSession(r, 1, "admin", "admin", "lease-live-oa"))
		}
	}
	svc.RegisterRoutes(mux, principalWrap)
	console.Start()
	t.Cleanup(console.Close)
	return h
}

func (h *liveOAHarness) doJSON(t *testing.T, method, path string, body any) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = strings.NewReader(string(raw))
	}
	req, err := http.NewRequest(method, h.console.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", "https://"+h.hostport)
	req.Header.Set("X-Forwarded-Proto", "https")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := h.console.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, raw
}

func (h *liveOAHarness) dialStream(t *testing.T, sessionID string) *wsProbe {
	t.Helper()
	hdr := http.Header{}
	hdr.Set("Origin", "https://"+h.hostport)
	hdr.Set("X-Forwarded-Proto", "https")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx,
		"ws://"+h.hostport+"/api/remote-browser/sessions/"+sessionID+"/stream",
		&websocket.DialOptions{HTTPHeader: hdr, Subprotocols: []string{browserproto.WSSubprotocol}},
	)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("dial stream status=%d err=%v", status, err)
	}
	conn.SetReadLimit(browserproto.MaxBinaryMessageBytes + 1)
	probe := &wsProbe{conn: conn}
	go probe.readLoop()
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })
	return probe
}

func (h *liveOAHarness) touchCount() int {
	h.touchMu.Lock()
	defer h.touchMu.Unlock()
	return h.touches
}

func sendPointer(t *testing.T, probe *wsProbe, tabID string, epoch uint64, action string, button, buttons, x, y int) {
	t.Helper()
	if err := probe.writeJSON(browserproto.ClientMessage{
		Type: browserproto.MsgPointer, TabID: tabID, Epoch: epoch, Action: action,
		Button: button, Buttons: buttons, ClickCnt: 1, X: float64(x), Y: float64(y),
	}); err != nil {
		t.Fatalf("send pointer %s: %v", action, err)
	}
}

func clickAt(t *testing.T, probe *wsProbe, tabID string, epoch uint64, x, y int) {
	t.Helper()
	sendPointer(t, probe, tabID, epoch, "down", 0, 1, x, y)
	sendPointer(t, probe, tabID, epoch, "up", 0, 0, x, y)
}

func rightClickAt(t *testing.T, probe *wsProbe, tabID string, epoch uint64, x, y int) {
	t.Helper()
	sendPointer(t, probe, tabID, epoch, "down", 2, 2, x, y)
	sendPointer(t, probe, tabID, epoch, "up", 2, 0, x, y)
}

func sendWheel(t *testing.T, probe *wsProbe, tabID string, epoch uint64, x, y int, deltaX, deltaY float64) {
	t.Helper()
	if err := probe.writeJSON(browserproto.ClientMessage{
		Type: browserproto.MsgWheel, TabID: tabID, Epoch: epoch,
		X: float64(x), Y: float64(y), DeltaX: deltaX, DeltaY: deltaY,
	}); err != nil {
		t.Fatalf("send wheel: %v", err)
	}
}

func sendIME(t *testing.T, probe *wsProbe, tabID string, epoch uint64, text string) {
	t.Helper()
	if err := probe.writeJSON(browserproto.ClientMessage{
		Type: browserproto.MsgIME, TabID: tabID, Epoch: epoch, Text: text,
	}); err != nil {
		t.Fatalf("send IME %q: %v", text, err)
	}
}

func sendKey(t *testing.T, probe *wsProbe, tabID string, epoch uint64, key, code string, keyCode int, text string) {
	t.Helper()
	if err := probe.writeJSON(browserproto.ClientMessage{
		Type: browserproto.MsgKey, TabID: tabID, Epoch: epoch, Action: "down",
		Key: key, Code: code, KeyCode: keyCode, Text: text,
	}); err != nil {
		t.Fatalf("send key down %s: %v", key, err)
	}
	if err := probe.writeJSON(browserproto.ClientMessage{
		Type: browserproto.MsgKey, TabID: tabID, Epoch: epoch, Action: "up",
		Key: key, Code: code, KeyCode: keyCode,
	}); err != nil {
		t.Fatalf("send key up %s: %v", key, err)
	}
}

func TestLiveConsoleWorkerWSSBridgeOA(t *testing.T) {
	h := startLiveOAHarness(t)
	startedAt := time.Now()
	status, body := h.doJSON(t, http.MethodPost, "/api/remote-browser/sessions", map[string]any{
		"siteId":    "oa",
		"requestId": "req-live-oa-1",
		"viewport":  map[string]any{"width": 800, "height": 600, "deviceScaleFactor": 1},
	})
	if status != http.StatusCreated {
		t.Fatalf("create session status=%d body=%s", status, body)
	}
	var created struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(body, &created); err != nil || created.SessionID == "" {
		t.Fatalf("decode create response: %v body=%s", err, body)
	}

	dialStarted := time.Now()
	probe := h.dialStream(t, created.SessionID)
	ready, ok := probe.waitEvent(3*time.Second, func(ev browserproto.ServerEvent) bool { return ev.Type == browserproto.EvtReady })
	if !ok {
		t.Fatal("missing ready event")
	}
	if ready.Epoch == 0 || len(ready.Tabs) != 1 {
		t.Fatalf("unexpected ready payload: %+v", ready)
	}
	firstFrame, ok := probe.waitFrameSince(0, 8*time.Second)
	if !ok {
		probe.mu.Lock()
		events := append([]browserproto.ServerEvent(nil), probe.events...)
		probe.mu.Unlock()
		t.Fatalf("missing first screencast frame; control events=%+v readTypes=%v badFrames=%v readErr=%v telemetry=%+v", events, probe.readTypes, probe.badFrameErrs, probe.lastReadErr, h.oa.log.items)
	}
	firstFrameMS := time.Since(dialStarted).Milliseconds()
	if firstFrame.Header.Width != 800 || firstFrame.Header.Height != 600 {
		t.Fatalf("unexpected first frame dimensions: %+v", firstFrame.Header)
	}

	if _, ok := h.oa.log.wait("page-loaded", 4*time.Second, nil); !ok {
		t.Fatal("OA page telemetry did not report page-loaded")
	}
	if _, ok := h.oa.log.wait("ws-echo", 5*time.Second, func(ev oaTelemetryEvent) bool {
		return ev.Data["text"] == "oa-pong"
	}); !ok {
		t.Fatal("OA WebSocket echo did not complete")
	}

	epoch := probe.latestEpoch()
	tabID := probe.latestActiveTab()
	if tabID == "" {
		tabID = ready.ActiveTabID
	}
	beforeInputFrames := probe.frameCount()
	inputStarted := time.Now()
	clickAt(t, probe, tabID, epoch, 82, 62)
	sendIME(t, probe, tabID, epoch, "张三")
	if _, ok := h.oa.log.wait("name-input", 4*time.Second, func(ev oaTelemetryEvent) bool {
		return ev.Data["value"] == "张三"
	}); !ok {
		t.Fatal("Chinese IME text did not reach OA form")
	}
	sendKey(t, probe, tabID, epoch, "Backspace", "Backspace", 8, "")
	if _, ok := h.oa.log.wait("name-input", 3*time.Second, func(ev oaTelemetryEvent) bool {
		return ev.Data["value"] == "张"
	}); !ok {
		t.Fatal("Backspace key input did not edit the OA form")
	}
	inputToTelemetryMS := time.Since(inputStarted).Milliseconds()
	repaintFrame, repainted := probe.waitFrameSince(beforeInputFrames, 3*time.Second)
	repaintMS := int64(0)
	if repainted {
		repaintMS = repaintFrame.ArrivedAt.Sub(inputStarted).Milliseconds()
	}

	clickAt(t, probe, tabID, epoch, 320, 70)
	sendKey(t, probe, tabID, epoch, "a", "KeyA", 65, "a")
	if _, ok := h.oa.log.wait("memo-input", 3*time.Second, func(ev oaTelemetryEvent) bool {
		return strings.Contains(fmt.Sprint(ev.Data["value"]), "a")
	}); !ok {
		t.Fatal("ASCII key input did not reach memo textarea")
	}
	sendIME(t, probe, tabID, epoch, "同意")
	if _, ok := h.oa.log.wait("memo-input", 3*time.Second, func(ev oaTelemetryEvent) bool {
		return strings.Contains(fmt.Sprint(ev.Data["value"]), "同意")
	}); !ok {
		t.Fatal("Chinese IME text did not reach memo textarea")
	}

	clickAt(t, probe, tabID, epoch, 110, 198)
	sendIME(t, probe, tabID, epoch, "上海")
	if ev, ok := h.oa.log.wait("table-filter", 3*time.Second, func(ev oaTelemetryEvent) bool {
		return ev.Data["query"] == "上海" && ev.Data["visible"] == float64(2)
	}); !ok {
		t.Fatal("table filter did not narrow rows to two visible entries")
	} else if ev.Data["visible"] != float64(2) {
		t.Fatalf("unexpected table filter telemetry: %+v", ev)
	}

	clickAt(t, probe, tabID, epoch, 82, 140)
	sendKey(t, probe, tabID, epoch, "ArrowDown", "ArrowDown", 40, "")
	sendKey(t, probe, tabID, epoch, "Enter", "Enter", 13, "\r")
	selectEvent, selectWorked := h.oa.log.wait("select-change", 700*time.Millisecond, nil)
	if !selectWorked {
		t.Logf("native select observation: click/key path did not produce a change event within 700ms on this Chromium runtime")
	} else {
		t.Logf("native select observation: value=%v open=%v", selectEvent.Data["value"], selectEvent.Data["open"])
	}
	clickAt(t, probe, tabID, epoch, 250, 140)
	dateClick, dateClickSeen := h.oa.log.wait("date-click", 700*time.Millisecond, nil)
	if dateClickSeen {
		t.Logf("native date observation: click open=%v", dateClick.Data["open"])
	}

	rightClickAt(t, probe, tabID, epoch, 430, 138)
	if _, ok := h.oa.log.wait("context-menu", 2*time.Second, nil); !ok {
		t.Fatal("right-click did not open the OA custom context menu")
	}

	sendWheel(t, probe, tabID, epoch, 120, 500, 0, -240)
	if _, ok := h.oa.log.wait("result-wheel-scroll", 2*time.Second, func(ev oaTelemetryEvent) bool {
		top, _ := ev.Data["top"].(float64)
		return top > 0
	}); !ok {
		t.Fatal("wheel input did not scroll the OA result log")
	}

	clickAt(t, probe, tabID, epoch, 690, 380)
	if _, ok := h.oa.log.wait("form-submit", 2*time.Second, func(ev oaTelemetryEvent) bool {
		return ev.Data["name"] == "张" && strings.Contains(fmt.Sprint(ev.Data["memo"]), "同意")
	}); !ok {
		t.Fatal("OA form submit did not preserve Chinese input values")
	}

	clickAt(t, probe, tabID, epoch, 70, 380)
	dialogEvt, ok := probe.waitEvent(3*time.Second, func(ev browserproto.ServerEvent) bool {
		return ev.Type == browserproto.EvtDialog && ev.Dialog != nil && ev.Dialog.Kind == "alert"
	})
	if !ok {
		t.Fatal("remote alert did not produce dialog event")
	}
	if err := probe.writeJSON(browserproto.ClientMessage{
		Type: browserproto.MsgDialogResponse, TabID: dialogEvt.Dialog.TabID, DialogID: dialogEvt.Dialog.DialogID, Accept: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.oa.log.wait("alert-returned", 3*time.Second, nil); !ok {
		t.Fatal("accepted alert did not return control to OA page")
	}

	clickAt(t, probe, tabID, epoch, 190, 380)
	if _, ok := probe.waitEvent(3*time.Second, func(ev browserproto.ServerEvent) bool {
		return ev.Type == browserproto.EvtNotice && strings.Contains(ev.Text, "window.print")
	}); !ok {
		t.Fatal("window.print override notice was not emitted")
	}

	prePopupEpoch := epoch
	clickAt(t, probe, tabID, epoch, 310, 382)
	popupTabsEvt, ok := probe.waitEvent(4*time.Second, func(ev browserproto.ServerEvent) bool {
		if ev.Type != browserproto.EvtTabs || len(ev.Tabs) != 2 || ev.Epoch <= prePopupEpoch {
			return false
		}
		for _, tab := range ev.Tabs {
			if !tab.Active {
				continue
			}
			u, err := url.Parse(tab.DisplayURL)
			return err == nil && u.Path == "/detail" && u.RawQuery == ""
		}
		return false
	})
	if !ok {
		t.Fatal("target=_blank popup did not attach as a second controlled tab with committed detail URL")
	}
	var popupDisplayURL string
	for _, tab := range popupTabsEvt.Tabs {
		if tab.Active {
			popupDisplayURL = tab.DisplayURL
		}
	}
	if strings.Contains(popupDisplayURL, "secret=hidden") || strings.Contains(popupDisplayURL, "ticket=") {
		t.Fatalf("popup display URL leaked query parameters: %q", popupDisplayURL)
	}
	if _, ok := h.oa.log.wait("detail-loaded", 4*time.Second, nil); !ok {
		t.Fatal("popup detail page did not load")
	}
	epoch = probe.latestEpoch()
	popupTab := probe.latestActiveTab()
	if popupTab == "" {
		popupTab = "t2"
	}
	closeStart := probe.eventCount()
	if err := probe.writeJSON(browserproto.ClientMessage{Type: browserproto.MsgTab, TabID: popupTab, Epoch: epoch, Action: "close"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := probe.waitEventAfter(closeStart, 4*time.Second, func(ev browserproto.ServerEvent) bool {
		return ev.Type == browserproto.EvtTabs && len(ev.Tabs) == 1 && ev.Epoch > epoch
	}); !ok {
		probe.mu.Lock()
		events := append([]browserproto.ServerEvent(nil), probe.events...)
		probe.mu.Unlock()
		t.Fatalf("closing popup did not return to one tab; epoch=%d popup=%q events=%+v", epoch, popupTab, events)
	}
	epoch = probe.latestEpoch()
	tabID = probe.latestActiveTab()

	clickAt(t, probe, tabID, epoch, 430, 382)
	if _, ok := probe.waitEvent(4*time.Second, func(ev browserproto.ServerEvent) bool {
		return ev.Type == browserproto.EvtNotice && strings.Contains(ev.Text, "Basic/Digest")
	}); !ok {
		probe.mu.Lock()
		events := append([]browserproto.ServerEvent(nil), probe.events...)
		probe.mu.Unlock()
		t.Fatalf("HTTP Basic auth cancellation notice was not emitted; epoch=%d tab=%q events=%+v telemetry=%+v", epoch, tabID, events, h.oa.log.items)
	}

	epoch = probe.latestEpoch()
	if err := probe.writeJSON(browserproto.ClientMessage{Type: browserproto.MsgNavigate, TabID: tabID, Epoch: epoch, Action: "home"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := probe.waitEvent(4*time.Second, func(ev browserproto.ServerEvent) bool {
		if ev.Type != browserproto.EvtTabs || len(ev.Tabs) == 0 {
			return false
		}
		for _, tab := range ev.Tabs {
			if tab.Active && strings.HasSuffix(tab.DisplayURL, "/") && !tab.Loading {
				return true
			}
		}
		return false
	}); !ok {
		t.Fatal("did not return to OA home after Basic-auth cancellation")
	}

	if err := probe.writeJSON(browserproto.ClientMessage{Type: browserproto.MsgNavigate, TabID: tabID, Epoch: epoch, Action: "go", URL: h.oa.server.URL + "/redirect-cross"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := probe.waitEvent(4*time.Second, func(ev browserproto.ServerEvent) bool {
		return ev.Type == browserproto.EvtNotice && strings.Contains(ev.Text, "站点范围外")
	}); !ok {
		probe.mu.Lock()
		events := append([]browserproto.ServerEvent(nil), probe.events...)
		probe.mu.Unlock()
		t.Fatalf("cross-site redirect was not visibly blocked by the origin guard; events=%+v telemetry=%+v", events, h.oa.log.items)
	}
	time.Sleep(250 * time.Millisecond)
	if got := h.oa.crossHits.Load(); got != 0 {
		t.Fatalf("cross-origin redirect target was contacted %d times", got)
	}

	ackTouches := h.touchCount()
	if ackTouches == 0 {
		t.Fatal("accepted input did not throttle-renew the login lease")
	}
	for i := 0; i < 4; i++ {
		if err := probe.writeJSON(browserproto.ClientMessage{Type: browserproto.MsgFrameAck, TabID: tabID, Epoch: epoch, Seq: uint64(900 + i)}); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(40 * time.Millisecond)
	if got := h.touchCount(); got < ackTouches {
		t.Fatalf("touch counter regressed: got %d before %d", got, ackTouches)
	}

	if err := probe.writeJSON(browserproto.ClientMessage{Type: browserproto.MsgTab, TabID: tabID, Epoch: epoch, Action: "pauseStream"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := probe.waitEvent(2*time.Second, func(ev browserproto.ServerEvent) bool {
		return ev.Type == browserproto.EvtTabs && ev.Epoch > epoch
	}); !ok {
		t.Fatal("pauseStream did not advance epoch/tab state")
	}
	epoch = probe.latestEpoch()
	resumeEventStart := probe.eventCount()
	pausedEpoch := epoch
	if err := probe.writeJSON(browserproto.ClientMessage{Type: browserproto.MsgTab, TabID: tabID, Epoch: epoch, Action: "resumeStream"}); err != nil {
		t.Fatal(err)
	}
	resumeBase := probe.frameCount()
	if _, ok := probe.waitFrameSince(resumeBase, 3*time.Second); !ok {
		t.Fatal("resumeStream did not produce a fresh first frame")
	}
	if _, ok := probe.waitEventAfter(resumeEventStart, 2*time.Second, func(ev browserproto.ServerEvent) bool {
		return ev.Type == browserproto.EvtTabs && ev.Epoch > pausedEpoch
	}); !ok {
		t.Fatal("resumeStream did not publish refreshed tab state")
	}
	epoch = probe.latestEpoch()

	if err := probe.writeJSON(browserproto.ClientMessage{
		Type:     browserproto.MsgResize,
		Epoch:    epoch,
		Viewport: &browserproto.Viewport{Width: 780, Height: 560, DeviceScaleFactor: 1},
		Zoom:     1,
	}); err != nil {
		t.Fatal(err)
	}
	resizedFrame, ok := probe.waitFrameMatching(4*time.Second, func(f wsFrameObservation) bool {
		return f.Header.Width == 780 && f.Header.Height == 560
	})
	if !ok {
		probe.mu.Lock()
		frames := append([]wsFrameObservation(nil), probe.frames...)
		events := append([]browserproto.ServerEvent(nil), probe.events...)
		probe.mu.Unlock()
		t.Fatalf("resize did not produce a 780x560 frame; frames=%+v events=%+v", frames, events)
	}
	if resizedFrame.Header.Width != 780 || resizedFrame.Header.Height != 560 {
		t.Fatalf("unexpected resized frame dimensions: %+v", resizedFrame.Header)
	}

	// Continue is intentionally strict in M1: outside an active idle-warning window it
	// must be rejected rather than acting as a hidden keepalive. The full accepted path
	// is covered by deterministic stream lifecycle tests; here verify the live boundary
	// emits an explicit protocol error and no idleContinue acknowledgement.
	continueStart := probe.eventCount()
	if err := probe.writeJSON(browserproto.ClientMessage{Type: browserproto.MsgContinue, Epoch: probe.latestEpoch()}); err != nil {
		t.Fatal(err)
	}
	if _, ok := probe.waitEventAfter(continueStart, 2*time.Second, func(ev browserproto.ServerEvent) bool {
		return ev.Type == browserproto.EvtError && ev.Error != nil && strings.Contains(ev.Error.Message, "空闲提醒")
	}); !ok {
		t.Fatal("continue outside idle-warning window was not explicitly rejected")
	}

	probe.mu.Lock()
	var streamErrors []browserproto.ErrorPayload
	for _, ev := range probe.events {
		if ev.Type == browserproto.EvtIdleContinue {
			probe.mu.Unlock()
			t.Fatal("idleContinue acknowledgement emitted without an active warning")
		}
		if ev.Type == browserproto.EvtError && ev.Error != nil &&
			!strings.Contains(ev.Error.Message, "空闲提醒") {
			streamErrors = append(streamErrors, *ev.Error)
		}
	}
	probe.mu.Unlock()
	if len(streamErrors) != 0 {
		t.Fatalf("live OA stream emitted unexpected errors: %+v", streamErrors)
	}
	probe.mu.Lock()
	eventsRaw, marshalErr := json.Marshal(probe.events)
	probe.mu.Unlock()
	if marshalErr == nil && (strings.Contains(string(eventsRaw), "secret=hidden") || strings.Contains(string(eventsRaw), "ticket=OA-1001")) {
		probe.mu.Lock()
		for _, ev := range probe.events {
			for _, tab := range ev.Tabs {
				if strings.Contains(tab.Title, "secret") || strings.Contains(tab.Title, "ticket") || strings.Contains(tab.DisplayURL, "secret") || strings.Contains(tab.DisplayURL, "ticket") {
					t.Logf("leaking tab metadata eventType=%s tabId=%s title=%q displayUrl=%q", ev.Type, tab.TabID, tab.Title, tab.DisplayURL)
				}
			}
		}
		probe.mu.Unlock()
		t.Fatal("control events leaked popup query parameters in title or display URL")
	}

	frameCount := probe.frameCount()
	frameBytes := probe.frameBytes()
	t.Logf("M0 live OA metrics: total=%dms firstFrame=%dms inputToTelemetry=%dms inputToRepaint=%dms frames=%d frameBytes=%d touches=%d startupToFirstFrame=%dms",
		time.Since(startedAt).Milliseconds(), firstFrameMS, inputToTelemetryMS, repaintMS, frameCount, frameBytes, h.touchCount(), firstFrame.ArrivedAt.Sub(startedAt).Milliseconds())
	if !repainted {
		t.Logf("no new repaint frame observed after IME input within 3s (static headless screencast timing); telemetry input path itself passed")
	}
}
