package consoleapp

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type trashAgentStub struct {
	status int
	calls  int
}

func (stub *trashAgentStub) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodDelete || r.URL.Path != "/api/apps/app-x" {
		return nil, errors.New("unexpected Agent request")
	}
	stub.calls++
	return &http.Response{StatusCode: stub.status, Header: make(http.Header),
		Body: io.NopCloser(strings.NewReader("{}"))}, nil
}

func TestAppTrashRestoreKeepsHistoryAndDropsGrants(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	stub := &trashAgentStub{status: http.StatusBadGateway}
	cl := &agentClient{base: "http://fixture.invalid", token: randomToken(), deploy: &http.Client{Transport: stub}}
	a := &api{store: s, agent: cl, busy: map[string]int{}, appEpoch: map[string]uint64{}}
	const id = "app-x"
	raw := json.RawMessage(`{"id":"app-x","name":"fixture","type":"java-jar","runner":"nohup","path":"/srv/apps/app.jar","status":"running","pid":123,"lastDeploy":20,"version":"v1","envVars":[{"name":"KEY","value":"fixture-value","secret":true}]}`)
	if err := s.putEntity("app", id, raw); err != nil {
		t.Fatal(err)
	}
	if err := s.appendRelease(id, "v1", "success", "fixture"); err != nil {
		t.Fatal(err)
	}
	if err := s.setUserApps("operator", []string{id}); err != nil {
		t.Fatal(err)
	}
	request := func(method string, handler http.HandlerFunc) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		var body io.Reader
		if method == http.MethodDelete {
			data, _ := json.Marshal(map[string]string{"key": cl.token})
			body = bytes.NewReader(data)
		}
		req := httptest.NewRequest(method, "/", body)
		req.SetPathValue("id", id)
		handler(w, req)
		return w
	}
	if !a.tryBeginOp(id) {
		t.Fatal("could not reserve a simulated deployment")
	}
	if w := request(http.MethodDelete, a.appDelete); w.Code != http.StatusConflict || stub.calls != 0 {
		t.Fatalf("delete during deployment affected the Agent: %d", w.Code)
	}
	a.unmarkBusy(id)
	if w := request(http.MethodDelete, a.appDelete); w.Code != http.StatusBadGateway {
		t.Fatalf("undeploy failure status = %d", w.Code)
	}
	if _, err := s.trashedApp(id); !errors.Is(err, sql.ErrNoRows) || !s.userHasApp("operator", id) {
		t.Fatalf("failed undeploy mutated metadata: %v", err)
	}
	stub.status = http.StatusOK
	if w := request(http.MethodDelete, a.appDelete); w.Code != http.StatusOK {
		t.Fatalf("trash status = %d, body = %s", w.Code, w.Body)
	}
	if _, exists := s.getEntity("app", id); exists || s.userHasApp("operator", id) {
		t.Fatal("trashed app is active or still granted")
	}
	if w := request(http.MethodGet, a.listAppTrash); w.Code != 200 ||
		!bytes.Contains(w.Body.Bytes(), []byte(id)) || bytes.Contains(w.Body.Bytes(), []byte("fixture-value")) {
		t.Fatalf("unexpected recycle projection: %d", w.Code)
	}
	if w := request(http.MethodGet, a.listAppReleases); w.Code != http.StatusNotFound {
		t.Fatalf("active releases endpoint exposes trashed app: %d", w.Code)
	}
	if w := request(http.MethodPost, a.restoreAppTrash); w.Code != 200 ||
		!bytes.Contains(w.Body.Bytes(), []byte(`"status":"stopped"`)) || bytes.Contains(w.Body.Bytes(), []byte("fixture-value")) {
		t.Fatalf("unexpected restore status: %d", w.Code)
	}
	if _, err := s.trashedApp(id); !errors.Is(err, sql.ErrNoRows) || s.userHasApp("operator", id) || stub.calls != 2 {
		t.Fatalf("restore did not clear the trash or affected the Agent or grants: %v", err)
	}
	if w := request(http.MethodGet, a.listAppReleases); w.Code != 200 ||
		!bytes.Contains(w.Body.Bytes(), []byte(`"total":1`)) || !bytes.Contains(w.Body.Bytes(), []byte(`"version":"v1"`)) {
		t.Fatalf("deployment history did not return after restore: %d, %s", w.Code, w.Body)
	}
}

func TestAppDeletionRequiresFreshAgentKey(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	stub := &trashAgentStub{status: http.StatusOK}
	cl := &agentClient{base: "http://fixture.invalid", token: randomToken(), deploy: &http.Client{Transport: stub}}
	a := &api{store: s, agent: cl, busy: map[string]int{}, appEpoch: map[string]uint64{}}
	const id = "app-x"
	if err := s.putEntity("app", id, json.RawMessage(`{"id":"app-x","name":"fixture","type":"native-binary","runner":"systemd","path":"/srv/apps/app","appLockID":"locked-fixture"}`)); err != nil {
		t.Fatal(err)
	}
	session, _, err := s.createSession("fixture")
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, key string, handler http.HandlerFunc) *httptest.ResponseRecorder {
		var body io.Reader
		if key != "" {
			data, _ := json.Marshal(map[string]string{"key": key})
			body = bytes.NewReader(data)
		}
		r := httptest.NewRequest(method, "/", body)
		r.SetPathValue("id", id)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: session})
		w := httptest.NewRecorder()
		handler(w, r)
		return w
	}
	if w := request(http.MethodPost, cl.token, a.unlockAppOperations); w.Code != http.StatusOK {
		t.Fatalf("unlock fixture failed: %d %s", w.Code, w.Body)
	}
	for _, handler := range []http.HandlerFunc{a.appDelete, a.agentUndeploy} {
		if w := request(http.MethodDelete, "", handler); w.Code != http.StatusLocked || !strings.Contains(w.Body.String(), "APP_DELETE_KEY_REQUIRED") {
			t.Fatalf("unlocked session must enter the key again: %d %s", w.Code, w.Body)
		}
		if w := request(http.MethodDelete, randomToken(), handler); w.Code != http.StatusForbidden {
			t.Fatalf("wrong key must be denied: %d %s", w.Code, w.Body)
		}
	}
	if _, exists := s.getEntity("app", id); !exists || stub.calls != 0 {
		t.Fatal("rejected operations must leave the app and Agent untouched")
	}
	if w := request(http.MethodPost, "", a.relockAppSession); w.Code != http.StatusOK {
		t.Fatalf("relock fixture failed: %d %s", w.Code, w.Body)
	}
	if w := request(http.MethodDelete, cl.token, a.appDelete); w.Code != http.StatusOK || stub.calls != 1 {
		t.Fatalf("a fresh matching key should authorize the deletion: %d %s, Agent calls=%d", w.Code, w.Body, stub.calls)
	}
	if _, err := s.trashedApp(id); err != nil {
		t.Fatal(err)
	}
}

func TestLockedTrashRestoreAfterAgentRemoval(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	const id = "locked-app"
	if err := s.addAgent("old-agent", "old", "127.0.0.1:9101", "fixture-old-token"); err != nil {
		t.Fatal(err)
	}
	if err := s.putEntity("app", id, json.RawMessage(`{"id":"locked-app","name":"locked app","type":"native-binary","runner":"nohup","path":"/srv/apps/app","agentId":"old-agent","appLockID":"previous-lock"}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.trashApp(id, "fixture"); err != nil {
		t.Fatal(err)
	}
	a := &api{
		store: s, agent: newAgentClient(AgentConfig{Addr: "127.0.0.1:9100", Token: "fixture-new-token"}),
		busy: map[string]int{}, appEpoch: map[string]uint64{},
	}
	remove := httptest.NewRequest(http.MethodDelete, "/", nil)
	remove.SetPathValue("id", "old-agent")
	w := httptest.NewRecorder()
	a.deleteAgent(w, remove)
	if w.Code != http.StatusOK {
		t.Fatalf("archived app should not block removing an Agent: %d %s", w.Code, w.Body)
	}
	restore := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		r.SetPathValue("id", id)
		w := httptest.NewRecorder()
		a.restoreAppTrash(w, r)
		return w
	}
	w = restore("")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "APP_TRASH_AGENT_REQUIRED") {
		t.Fatalf("missing Agent must require selection: %d %s", w.Code, w.Body)
	}
	if _, exists := s.getEntity("app", id); exists {
		t.Fatal("cannot restore a permanently locked app")
	}
	w = restore(`{"agentId":"default"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("restore with a usable replacement failed: %d %s", w.Code, w.Body)
	}
	lock, err := s.appOperationLock(id)
	if err != nil || lock.ID == "" || lock.ID == "previous-lock" || lock.AgentID != "default" {
		t.Fatalf("restore must retain protection with a fresh lock on the new Agent: %+v %v", lock, err)
	}
}
