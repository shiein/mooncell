package consoleapp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAppUnlockBindsSessionAndConfiguredAgent(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	const id = "locked.app"
	const agentID = "remote"
	if err := s.addAgent(agentID, "Fixture", "127.0.0.1:9112", "remote-fixture-key"); err != nil {
		t.Fatal(err)
	}
	if err := s.putEntity("app", id, json.RawMessage(`{"id":"locked.app","agentId":"remote","appLockID":"fixture-lock"}`)); err != nil {
		t.Fatal(err)
	}
	a := &api{store: s, agent: newAgentClient(AgentConfig{Addr: "127.0.0.1:9111", Token: "default-fixture-key"})}
	token1, _, err := s.createSession("user")
	if err != nil {
		t.Fatal(err)
	}
	token2, _, err := s.createSession("user")
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, pathID, token, body string, handler http.HandlerFunc) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/", strings.NewReader(body))
		req.SetPathValue("id", pathID)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
		w := httptest.NewRecorder()
		handler(w, req)
		return w
	}
	status := func(token string, wantUnlocked bool) {
		t.Helper()
		w := call(http.MethodGet, id, token, "", a.appLockStatus)
		var got appOperationLockStatus
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK || !got.Locked || got.Unlocked != wantUnlocked {
			t.Fatalf("want locked app, unlocked=%v, got %d %s, err=%v", wantUnlocked, w.Code, w.Body, err)
		}
	}

	w := call(http.MethodPost, id, token1, `{"key":"default-fixture-key"}`, a.unlockAppOperations)
	if w.Code != http.StatusForbidden {
		t.Fatalf("default Agent key must not unlock an app on a registered Agent: %d %s", w.Code, w.Body)
	}
	w = call(http.MethodPost, id, token1, `{"key":"remote-fixture-key"}`, a.unlockAppOperations)
	if w.Code != http.StatusOK {
		t.Fatalf("configured Agent key failed: %d %s", w.Code, w.Body)
	}
	status(token1, true)
	status(token2, false)

	w = call(http.MethodPut, agentID, token1, `{"name":"Fixture","addr":"127.0.0.1:9112","token":"rotated-fixture-key"}`, a.editAgent)
	if w.Code != http.StatusOK {
		t.Fatalf("Agent rotation failed: %d %s", w.Code, w.Body)
	}
	status(token1, false)
}
