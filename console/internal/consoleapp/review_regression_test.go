package consoleapp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestPhase6ConsoleRegressions(t *testing.T) {
	t.Run("CrossOriginProtection rejects cross-site POST and allows same-origin", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("POST /api/ping", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		h := buildHTTPHandler(mux)

		// Cross-site request with Origin/Sec-Fetch-Site
		req := httptest.NewRequest(http.MethodPost, "http://console.local/api/ping", nil)
		req.Host = "console.local"
		req.Header.Set("Origin", "https://evil.example")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("cross-origin POST = %d, want 403", rec.Code)
		}

		// Same-origin request
		req2 := httptest.NewRequest(http.MethodPost, "http://console.local/api/ping", nil)
		req2.Host = "console.local"
		req2.Header.Set("Origin", "http://console.local")
		req2.Header.Set("Sec-Fetch-Site", "same-origin")
		rec2 := httptest.NewRecorder()
		h.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusOK {
			t.Fatalf("same-origin POST = %d, want 200", rec2.Code)
		}
	})

	t.Run("uploadChunk rejects over-declared bytes and uploadStart rejects draining", func(t *testing.T) {
		s := testStore(t)
		defer s.Close()
		if err := s.createUser("admin", "pw", "admin"); err != nil {
			t.Fatal(err)
		}
		tok, _, _ := s.createSession("admin")
		a := &api{store: s, maxUpload: 64 << 20, uploads: map[string]*uploadSession{}}

		mux := http.NewServeMux()
		mux.HandleFunc("POST /api/upload/start", a.uploadStart)
		mux.HandleFunc("PUT /api/upload/{uploadId}", a.uploadChunk)
		srv := httptest.NewServer(mux)
		defer srv.Close()

		withAuth := func(req *http.Request) {
			req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
		}

		// Start upload of size 4 bytes
		body, _ := json.Marshal(map[string]any{"filename": "tiny.bin", "size": 4, "appId": "app1"})
		reqStart, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/upload/start", bytes.NewReader(body))
		reqStart.Header.Set("Content-Type", "application/json")
		withAuth(reqStart)
		respStart, err := http.DefaultClient.Do(reqStart)
		if err != nil {
			t.Fatal(err)
		}
		var st struct {
			UploadID string `json:"uploadId"`
		}
		_ = json.NewDecoder(respStart.Body).Decode(&st)
		respStart.Body.Close()
		if respStart.StatusCode != http.StatusOK || st.UploadID == "" {
			t.Fatalf("uploadStart failed: status=%d id=%q", respStart.StatusCode, st.UploadID)
		}

		// Sending 5 bytes (> remaining 4) must fail with 413 (previously remaining+1 let 5 bytes pass)
		reqOver, _ := http.NewRequest(http.MethodPut, srv.URL+"/api/upload/"+st.UploadID+"?index=0", strings.NewReader("12345"))
		withAuth(reqOver)
		respOver, err := http.DefaultClient.Do(reqOver)
		if err != nil {
			t.Fatal(err)
		}
		respOver.Body.Close()
		if respOver.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("over-size chunk = %d, want 413", respOver.StatusCode)
		}

		// Retry exact 4 bytes -> 200 OK
		reqExact, _ := http.NewRequest(http.MethodPut, srv.URL+"/api/upload/"+st.UploadID+"?index=0", strings.NewReader("1234"))
		withAuth(reqExact)
		respExact, err := http.DefaultClient.Do(reqExact)
		if err != nil {
			t.Fatal(err)
		}
		respExact.Body.Close()
		if respExact.StatusCode != http.StatusOK {
			t.Fatalf("exact-size retry = %d, want 200", respExact.StatusCode)
		}

		// Further chunk when remaining == 0 -> 413
		reqMore, _ := http.NewRequest(http.MethodPut, srv.URL+"/api/upload/"+st.UploadID+"?index=1", strings.NewReader("x"))
		withAuth(reqMore)
		respMore, err := http.DefaultClient.Do(reqMore)
		if err != nil {
			t.Fatal(err)
		}
		respMore.Body.Close()
		if respMore.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("chunk when remaining<=0 = %d, want 413", respMore.StatusCode)
		}

		// Draining rejects new uploadStart with 409
		if !a.beginDrain() {
			t.Fatal("beginDrain failed")
		}
		defer a.endDrain()
		reqDrain, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/upload/start", bytes.NewReader(body))
		reqDrain.Header.Set("Content-Type", "application/json")
		withAuth(reqDrain)
		respDrain, err := http.DefaultClient.Do(reqDrain)
		if err != nil {
			t.Fatal(err)
		}
		respDrain.Body.Close()
		if respDrain.StatusCode != http.StatusConflict {
			t.Fatalf("draining uploadStart = %d, want 409", respDrain.StatusCode)
		}
	})

	t.Run("putAppConfig rejects null body and invalid ids", func(t *testing.T) {
		s := testStore(t)
		defer s.Close()
		a := &api{store: s, appMu: map[string]*sync.Mutex{}}

		// JSON null body must return 400 and not panic
		reqNull := httptest.NewRequest(http.MethodPut, "/api/apps/app1/config", strings.NewReader("null"))
		reqNull.SetPathValue("id", "app1")
		recNull := httptest.NewRecorder()
		a.putAppConfig(recNull, reqNull)
		if recNull.Code != http.StatusBadRequest {
			t.Fatalf("null body = %d, want 400", recNull.Code)
		}

		for _, badID := range []string{"../evil", "bad/id", ".dotstart", strings.Repeat("a", 65)} {
			reqBad := httptest.NewRequest(http.MethodPut, "/api/apps/x/config", strings.NewReader(`{"name":"x"}`))
			reqBad.SetPathValue("id", badID)
			recBad := httptest.NewRecorder()
			a.putAppConfig(recBad, reqBad)
			if recBad.Code != http.StatusBadRequest {
				t.Fatalf("badID %q = %d, want 400", badID, recBad.Code)
			}
		}
	})

	t.Run("unsafeConsoleConfigReason rejects RequireTLSAgents with plaintext non-loopback Agent", func(t *testing.T) {
		cfg := &Config{
			Server:   ServerConfig{Addr: "127.0.0.1", Port: 8787},
			Admin:    AdminConfig{Username: "admin", Password: "strong-password"},
			Agent:    AgentConfig{Addr: "http://10.0.0.5:9100", Token: "tok-123"},
			Security: SecurityConfig{RequireTLSAgents: true},
		}
		if reason := unsafeConsoleConfigReason(cfg); reason == "" {
			t.Fatal("expected RequireTLSAgents + plaintext non-loopback Agent to be rejected even on 127.0.0.1")
		}
		cfg.Agent.Addr = "https://10.0.0.5:9100"
		if reason := unsafeConsoleConfigReason(cfg); reason != "" {
			t.Fatalf("unexpected rejection for https agent: %s", reason)
		}
	})

	t.Run("incrementCabinetDownloads atomically increments without clobbering public", func(t *testing.T) {
		s := testStore(t)
		defer s.Close()
		if err := s.putEntity("cabinet", "c1", []byte(`{"id":"c1","public":true,"downloads":0}`)); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = s.incrementCabinetDownloads("c1")
			}()
		}
		wg.Wait()
		raw, ok := s.getEntity("cabinet", "c1")
		if !ok {
			t.Fatal("cabinet entity missing")
		}
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if got["public"] != true {
			t.Fatalf("public field clobbered: %#v", got["public"])
		}
		if got["downloads"] != float64(10) {
			t.Fatalf("downloads = %#v, want 10", got["downloads"])
		}
	})
}
