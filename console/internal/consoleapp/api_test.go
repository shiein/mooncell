package consoleapp

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"
)

func TestConsoleStaticCachePolicy(t *testing.T) {
	h, err := consoleStatic(fstest.MapFS{
		"index.html":              {Data: []byte("<html>Mooncell</html>")},
		"assets/main-abCD12_3.js": {Data: []byte("1")},
		"assets/logo.svg":         {Data: []byte("<svg/>")},
	})
	if err != nil {
		t.Fatal(err)
	}
	get := func(path, tag string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("If-None-Match", tag)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	index := get("/", "")
	tag := index.Header().Get("ETag")
	if index.Code != http.StatusOK || index.Header().Get("Cache-Control") != "no-cache" || tag == "" {
		t.Fatalf("index: %d %v", index.Code, index.Header())
	}
	if reused := get("/", tag); reused.Code != http.StatusNotModified || reused.Body.Len() != 0 {
		t.Fatalf("conditional index: %d %q", reused.Code, reused.Body.String())
	}
	if asset := get("/assets/main-abCD12_3.js", ""); asset.Code != http.StatusOK || !strings.Contains(asset.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("hashed asset: %d %v", asset.Code, asset.Header())
	}
	for _, path := range []string{"/assets/logo.svg", "/assets/missing-abCD12_3.js"} {
		if value := get(path, "").Header().Get("Cache-Control"); value != "" {
			t.Fatalf("%s: unexpected Cache-Control %q", path, value)
		}
	}
}

func TestConsoleStaticGzipNegotiation(t *testing.T) {
	const name = "assets/main-abCD12_3.js"
	data := []byte(strings.Repeat("const sample = 123;\n", 128))
	h, err := consoleStatic(fstest.MapFS{
		"index.html": {Data: []byte("<html>Mooncell</html>")},
		name:         {Data: data},
	})
	if err != nil {
		t.Fatal(err)
	}
	get := func(accept, byteRange string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/"+name, nil)
		req.Header.Set("Accept-Encoding", accept)
		if byteRange != "" {
			req.Header.Set("Range", byteRange)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	w := get("br, gzip;q=0.5", "")
	if w.Code != http.StatusOK || w.Header().Get("Content-Encoding") != "gzip" ||
		w.Header().Get("Vary") != "Accept-Encoding" || w.Body.Len() >= len(data) {
		t.Fatalf("gzip asset: %d %v, %d bytes", w.Code, w.Header(), w.Body.Len())
	}
	zip, err := gzip.NewReader(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer zip.Close()
	if plain, err := io.ReadAll(zip); err != nil || !bytes.Equal(plain, data) {
		t.Fatalf("gzip round trip: %d bytes, %v", len(plain), err)
	}
	identity := get("*;q=1, gzip;q=0", "")
	if identity.Header().Get("Content-Encoding") != "" || !bytes.Equal(identity.Body.Bytes(), data) {
		t.Fatalf("identity asset: %d %v", identity.Code, identity.Header())
	}
	part := get("gzip", "bytes=0-2")
	if part.Code != http.StatusPartialContent || part.Header().Get("Content-Encoding") != "" ||
		!bytes.Equal(part.Body.Bytes(), data[:3]) {
		t.Fatalf("range asset: %d %v %q", part.Code, part.Header(), part.Body.String())
	}
}

func testStore(t *testing.T) *Store {
	t.Helper()
	cfg := &Config{
		Database: DatabaseConfig{Path: filepath.Join(t.TempDir(), "t.db")},
		Session:  SessionConfig{TTLHours: 1},
	}
	return openDB(cfg)
}

// 审计不可伪造:通用 PUT/DELETE /api/data/{kind} 必须拒绝 kind=audit。
func TestPutDeleteEntityRejectsAudit(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	a := &api{store: s}

	for _, kind := range []string{"audit", "release"} {
		for _, m := range []struct {
			name string
			call func(http.ResponseWriter, *http.Request)
			req  *http.Request
		}{
			{"PUT", a.putEntity, httptest.NewRequest("PUT", "/api/data/"+kind+"/x", strings.NewReader(`{"id":"x"}`))},
			{"DELETE", a.deleteEntity, httptest.NewRequest("DELETE", "/api/data/"+kind+"/x", nil)},
		} {
			m.req.SetPathValue("kind", kind)
			m.req.SetPathValue("id", "x")
			w := httptest.NewRecorder()
			m.call(w, m.req)
			if w.Code != http.StatusForbidden {
				t.Errorf("%s kind=%s 应 403,得 %d", m.name, kind, w.Code)
			}
		}
	}

	// app 不再走通用写入口(必须用类型化 /api/apps/{id}/config),通用入口应 403
	req := httptest.NewRequest("PUT", "/api/data/app/a1", strings.NewReader(`{"id":"a1"}`))
	req.SetPathValue("kind", "app")
	req.SetPathValue("id", "a1")
	w := httptest.NewRecorder()
	a.putEntity(w, req)
	if w.Code != http.StatusForbidden {
		t.Errorf("kind=app 通用写入口应 403,得 %d", w.Code)
	}

	// 非 app/audit 实体(如 backup)仍可走通用入口
	req = httptest.NewRequest("PUT", "/api/data/backup/b1", strings.NewReader(`{"id":"b1"}`))
	req.SetPathValue("kind", "backup")
	req.SetPathValue("id", "b1")
	w = httptest.NewRecorder()
	a.putEntity(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("kind=backup 应 200,得 %d", w.Code)
	}
}

// 类型化应用配置写入:合法落库,坏类型/坏 Runner/越界端口/未知 Agent 等拒绝。
func TestPutAppConfigValidation(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	a := &api{store: s, agent: &agentClient{}, clients: map[string]*agentClient{}}

	put := func(body string) int {
		req := httptest.NewRequest("PUT", "/api/apps/x/config", strings.NewReader(body))
		req.SetPathValue("id", "x")
		w := httptest.NewRecorder()
		a.putAppConfig(w, req)
		return w.Code
	}
	good := `{"name":"ok","type":"native-binary","runner":"systemd","path":"/srv/apps/x/app","port":8080,"backupKeep":5,"agentId":"default"}`
	if c := put(good); c != http.StatusOK {
		t.Fatalf("合法配置应 200,得 %d", c)
	}
	// static-nginx + 合法 Docker 容器名应通过(Docker 部署的 nginx)。
	goodDocker := `{"name":"site","type":"static-nginx","runner":"软链","path":"/data/web/site","backupKeep":5,"agentId":"default","reload":true,"nginxContainer":"nginx_proxy-1"}`
	if c := put(goodDocker); c != http.StatusOK {
		t.Fatalf("合法容器名配置应 200,得 %d", c)
	}
	// node + pm2 runner + 合法 pm2 接管进程名应通过。
	goodPm2 := `{"name":"svc","type":"node","runner":"pm2","path":"/srv/apps/svc/server.js","backupKeep":5,"agentId":"default","pm2Name":"my-proc"}`
	if c := put(goodPm2); c != http.StatusOK {
		t.Fatalf("合法 pm2 接管名配置应 200,得 %d", c)
	}
	// 合法环境分组应通过。
	goodStage := `{"name":"a","type":"native-binary","runner":"systemd","path":"/srv/apps/x/app","port":8080,"backupKeep":5,"agentId":"default","stage":"test"}`
	if c := put(goodStage); c != http.StatusOK {
		t.Fatalf("合法 stage 应 200,得 %d", c)
	}
	goodTongWeb := `{"name":"frontend","type":"tongweb-war","runner":"tongweb","path":"/opt/TongWeb/deployment/frontend.war","healthType":"HTTP 200","health":"http://127.0.0.1:8080/frontend/health","agentId":"default","backupKeep":10}`
	if c := put(goodTongWeb); c != http.StatusOK {
		t.Fatalf("合法 TongWeb WAR 配置应 200,得 %d", c)
	}
	for _, tc := range []struct {
		name, body string
	}{
		{"未知类型", `{"name":"a","type":"weird","runner":"systemd","path":"/x","agentId":"default","backupKeep":5}`},
		{"Runner 不属于类型", `{"name":"a","type":"native-binary","runner":"tomcat","path":"/x","agentId":"default","backupKeep":5}`},
		{"端口越界", `{"name":"a","type":"native-binary","runner":"systemd","path":"/x","port":70000,"agentId":"default","backupKeep":5}`},
		{"空名", `{"name":"","type":"native-binary","runner":"systemd","path":"/x","agentId":"default","backupKeep":5}`},
		{"空路径", `{"name":"a","type":"native-binary","runner":"systemd","path":"","agentId":"default","backupKeep":5}`},
		{"未知 Agent", `{"name":"a","type":"native-binary","runner":"systemd","path":"/x","agentId":"ghost","backupKeep":5}`},
		{"port 为字符串(类型不符)", `{"name":"a","type":"native-binary","runner":"systemd","path":"/x","port":"8080","agentId":"default","backupKeep":5}`},
		{"nginx 容器名含注入字符", `{"name":"a","type":"static-nginx","runner":"软链","path":"/data/web/a","agentId":"default","backupKeep":5,"reload":true,"nginxContainer":"ng;rm -rf /"}`},
		{"pm2 进程名用在非 pm2 runner", `{"name":"a","type":"node","runner":"systemd","path":"/srv/apps/a/s.js","agentId":"default","backupKeep":5,"pm2Name":"my-proc"}`},
		{"pm2 进程名含注入字符", `{"name":"a","type":"node","runner":"pm2","path":"/srv/apps/a/s.js","agentId":"default","backupKeep":5,"pm2Name":"p;rm -rf /"}`},
		{"未知环境分组", `{"name":"a","type":"native-binary","runner":"systemd","path":"/x","agentId":"default","backupKeep":5,"stage":"staging"}`},
		{"TongWeb 缺少 HTTP 健康检查", `{"name":"a","type":"tongweb-war","runner":"tongweb","path":"/opt/TongWeb/deployment/a.war","healthType":"无","agentId":"default"}`},
		{"TongWeb 路径非绝对路径", `{"name":"a","type":"tongweb-war","runner":"tongweb","path":"deployment/a.war","healthType":"HTTP 200","health":"http://127.0.0.1/a","agentId":"default"}`},
		{"TongWeb 路径缺少 war 文件名", `{"name":"a","type":"tongweb-war","runner":"tongweb","path":"/opt/TongWeb/deployment/a.jar","healthType":"HTTP 200","health":"http://127.0.0.1/a","agentId":"default"}`},
		{"TongWeb 禁止 reload", `{"name":"a","type":"tongweb-war","runner":"tongweb","path":"/opt/TongWeb/deployment/a.war","healthType":"HTTP 200","health":"http://127.0.0.1/a","reload":true,"agentId":"default"}`},
		{"TongWeb 健康 URL 缺少主机", `{"name":"a","type":"tongweb-war","runner":"tongweb","path":"/opt/TongWeb/deployment/a.war","healthType":"HTTP 200","health":"http:///health","agentId":"default"}`},
		{"TongWeb 健康 URL 含凭据", `{"name":"a","type":"tongweb-war","runner":"tongweb","path":"/opt/TongWeb/deployment/a.war","healthType":"HTTP 200","health":"http://user:pass@127.0.0.1/a","agentId":"default"}`},
	} {
		if c := put(tc.body); c != http.StatusBadRequest {
			t.Errorf("%s 应 400,得 %d", tc.name, c)
		}
	}
}

func TestPutAppConfigRejectsDuplicateTongWebTarget(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	a := &api{store: s, agent: &agentClient{base: "http://127.0.0.1:9876"}, clients: map[string]*agentClient{}}
	put := func(id, body string) int {
		req := httptest.NewRequest("PUT", "/api/apps/"+id+"/config", strings.NewReader(body))
		req.SetPathValue("id", id)
		w := httptest.NewRecorder()
		a.putAppConfig(w, req)
		return w.Code
	}
	first := `{"name":"frontend","type":"tongweb-war","runner":"tongweb","path":"/opt/TongWeb/deployment/app.war","healthType":"HTTP 200","health":"http://127.0.0.1/frontend","agentId":"default"}`
	if code := put("frontend", first); code != http.StatusOK {
		t.Fatalf("首个 TongWeb 配置应成功,got %d", code)
	}
	duplicate := `{"name":"backend","type":"tongweb-war","runner":"tongweb","path":"/opt/TongWeb/deployment/../deployment/app.war","healthType":"HTTP 200","health":"http://127.0.0.1/backend","agentId":"default"}`
	if code := put("backend", duplicate); code != http.StatusBadRequest {
		t.Fatalf("同 Agent 的规范化重复 WAR 路径应拒绝,got %d", code)
	}
	distinct := `{"name":"backend","type":"tongweb-war","runner":"tongweb","path":"/opt/TongWeb/deployment/backend.war","healthType":"HTTP 200","health":"http://127.0.0.1/backend","agentId":"default"}`
	if code := put("backend", distinct); code != http.StatusOK {
		t.Fatalf("前后端使用不同 WAR 路径应允许,got %d", code)
	}
}

func TestAgentDeployTimeoutCoversTongWebRollbackWindow(t *testing.T) {
	cl := newAgentClient(AgentConfig{})
	if cl.deploy.Timeout != agentDeployTimeout || cl.deploy.Timeout < 6*time.Minute {
		t.Fatalf("部署超时必须覆盖两次 180s 探活及制品处理,got %s", cl.deploy.Timeout)
	}
}

// 服务端审计/发布记录追加可用,且确实落库。
func TestAppendAuditAndRelease(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	if err := s.appendAudit("admin", "部署", "x v1", "成功"); err != nil {
		t.Fatalf("appendAudit err: %v", err)
	}
	if err := s.appendRelease("x", "v1", "success", "admin"); err != nil {
		t.Fatalf("appendRelease err: %v", err)
	}
	got, err := s.loadEntities(auditHydrateLimit, true)
	if err != nil || len(got["audit"]) != 1 || len(got["release"]) != 1 {
		t.Fatalf("审计/发布各应落库 1 条,得 audit=%d release=%d (err=%v)", len(got["audit"]), len(got["release"]), err)
	}
}

// T5 对账:SSE 没拿到 success 时,向 Agent 查权威幂等记录,recorded=success 则据此记账。
func TestFetchReleaseRecordReconcile(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	a := &api{store: s}

	var gotOp, gotRid string
	recorded := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotOp, gotRid = r.URL.Query().Get("op"), r.URL.Query().Get("releaseId")
		w.Header().Set("Content-Type", "application/json")
		if recorded {
			w.Write([]byte(`{"recorded":true,"result":"success","version":"v9"}`))
		} else {
			w.Write([]byte(`{"recorded":false}`))
		}
	}))
	defer srv.Close()
	cl := newAgentClient(AgentConfig{Addr: strings.TrimPrefix(srv.URL, "http://"), Token: "t"})

	// 命中权威成功记录
	res, ver, ok := a.fetchReleaseRecord(cl, "deploy", "app1", "R1")
	if !ok || res != "success" || ver != "v9" {
		t.Fatalf("应对账到 success/v9: ok=%v res=%q ver=%q", ok, res, ver)
	}
	if gotOp != "deploy" || gotRid != "R1" {
		t.Errorf("查询参数透传错误: op=%q rid=%q", gotOp, gotRid)
	}

	// 未记录(如失败/未完成)→ ok=false,不伪造结果
	recorded = false
	if _, _, ok := a.fetchReleaseRecord(cl, "deploy", "app1", "R2"); ok {
		t.Error("未记录时应返回 ok=false")
	}

	// releaseID 为空 / cl 为 nil → 直接 false,不发请求
	if _, _, ok := a.fetchReleaseRecord(cl, "deploy", "app1", ""); ok {
		t.Error("空 releaseID 应返回 false")
	}
	if _, _, ok := a.fetchReleaseRecord(nil, "deploy", "app1", "R1"); ok {
		t.Error("nil cl 应返回 false")
	}
}

// RBAC:普通用户不能访问 admin-only;requireRole("admin","user") 放行非 admin。
func TestRequireRole(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	s.createUser("op", "pw", "user")
	a := &api{store: s}
	opTok, _, _ := s.createSession("op")

	ok := func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }
	hit := func(h http.HandlerFunc, tok string) int {
		req := httptest.NewRequest("GET", "/x", nil)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
		w := httptest.NewRecorder()
		h(w, req)
		return w.Code
	}

	if c := hit(a.requireRole("admin")(ok), opTok); c != http.StatusForbidden {
		t.Errorf("user 访问 admin 路由应 403,得 %d", c)
	}
	if c := hit(a.requireRole("admin", "user")(ok), opTok); c != http.StatusOK {
		t.Errorf("user 访问 user 路由应 200,得 %d", c)
	}
}

// listUsers 在 MaxOpenConns(1) 下不得嵌套查询:原先 rows 未关就查 user_apps 会死锁整库。
func TestListUsersNoNestedQueryDeadlock(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	if err := s.createUser("admin1", "pw", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.createUser("u1", "pw", "user"); err != nil {
		t.Fatal(err)
	}
	if err := s.setUserApps("u1", []string{"app-a", "app-b"}); err != nil {
		t.Fatal(err)
	}
	// 若实现仍嵌套 Query,此处会永久阻塞(测试表现为超时)。
	done := make(chan struct{})
	var users []UserInfo
	var err error
	go func() {
		users, err = s.listUsers()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("listUsers 超时:疑似 MaxOpenConns(1) 下嵌套查询死锁")
	}
	if err != nil {
		t.Fatalf("listUsers: %v", err)
	}
	if len(users) < 2 {
		t.Fatalf("应至少 2 用户,got %d", len(users))
	}
	var u1 *UserInfo
	for i := range users {
		if users[i].Username == "u1" {
			u1 = &users[i]
			break
		}
	}
	if u1 == nil || len(u1.AppIDs) != 2 {
		t.Fatalf("u1 应有 2 个授权应用,got %+v", u1)
	}
}

// 删应用时清理 user_apps 中对应 app_id。
func TestDeleteUserAppsByApp(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	s.createUser("u1", "pw", "user")
	s.setUserApps("u1", []string{"app-a", "app-b"})
	if err := s.deleteUserAppsByApp("app-a"); err != nil {
		t.Fatal(err)
	}
	if s.userHasApp("u1", "app-a") {
		t.Fatal("app-a 授权应已清")
	}
	if !s.userHasApp("u1", "app-b") {
		t.Fatal("app-b 授权应保留")
	}
}

// user_apps 授权:set/list/has;requireAppOp 对未授权应用 403。
func TestUserAppACL(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	if err := s.createUser("u1", "pw", "user"); err != nil {
		t.Fatal(err)
	}
	if err := s.setUserApps("u1", []string{"app-a", "app-b"}); err != nil {
		t.Fatal(err)
	}
	ids, err := s.userAppIDs("u1")
	if err != nil || len(ids) != 2 {
		t.Fatalf("userAppIDs: %v %v", ids, err)
	}
	if !s.userHasApp("u1", "app-a") || s.userHasApp("u1", "app-x") {
		t.Fatal("userHasApp 判断错误")
	}
	// 全量替换
	if err := s.setUserApps("u1", []string{"app-c"}); err != nil {
		t.Fatal(err)
	}
	if s.userHasApp("u1", "app-a") || !s.userHasApp("u1", "app-c") {
		t.Fatal("setUserApps 应全量替换")
	}

	a := &api{store: s}
	tok, _, _ := s.createSession("u1")
	ok := func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }
	hit := func(appID string) int {
		req := httptest.NewRequest("GET", "/api/agent/apps/"+appID+"/status", nil)
		req.SetPathValue("id", appID)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
		w := httptest.NewRecorder()
		a.requireAppOp(ok)(w, req)
		return w.Code
	}
	if c := hit("app-c"); c != http.StatusOK {
		t.Errorf("授权应用应 200,得 %d", c)
	}
	if c := hit("app-a"); c != http.StatusForbidden {
		t.Errorf("未授权应用应 403,得 %d", c)
	}
}

func cabinetUploadRequest(t *testing.T, path, expireDays string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	part, err := w.CreateFormFile("file", "test.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("cabinet-test")); err != nil {
		t.Fatal(err)
	}
	if expireDays != "" {
		if err := w.WriteField("expireDays", expireDays); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	return req
}

func TestCabinetPermanentUploadRequiresAuthenticatedEndpoint(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	if err := s.createUser("cabinet-admin", "pw", "admin"); err != nil {
		t.Fatal(err)
	}
	token, _, err := s.createSession("cabinet-admin")
	if err != nil {
		t.Fatal(err)
	}
	a := &api{
		store: s, cabinetDir: t.TempDir(), cabinetMaxBytes: 1 << 20,
		anonUpload: true,
	}

	// 登录路由自身仍必须经过鉴权,不能仅依赖前端隐藏永久选项。
	req := cabinetUploadRequest(t, "/api/cabinet", "0")
	rec := httptest.NewRecorder()
	a.requireRole("admin")(a.uploadCabinet)(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("未登录永久上传应 401,实际 %d body=%s", rec.Code, rec.Body.String())
	}

	// 已登录管理员选择 0 时,服务端持久化 expires=0 永久哨兵。
	req = cabinetUploadRequest(t, "/api/cabinet", "0")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
	rec = httptest.NewRecorder()
	a.requireRole("admin")(a.uploadCabinet)(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("登录后永久上传应 200,实际 %d body=%s", rec.Code, rec.Body.String())
	}
	var meta struct {
		ID      string `json:"id"`
		Expires int64  `json:"expires"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &meta); err != nil {
		t.Fatal(err)
	}
	if meta.ID == "" || meta.Expires != 0 {
		t.Fatalf("永久上传元数据错误: %+v", meta)
	}
	if _, err := os.Stat(a.storedPath(meta.ID)); err != nil {
		t.Fatalf("永久文件未落盘: %v", err)
	}

	// 匿名入口即使显式伪造 expireDays=0 也必须拒绝,而不是创建永久文件或静默改成 7 天。
	req = cabinetUploadRequest(t, "/api/pub/cabinet", "0")
	rec = httptest.NewRecorder()
	a.uploadCabinetAnon(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "仅限登录") {
		t.Fatalf("匿名永久上传应明确拒绝,实际 %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestParseCabinetExpiryDays(t *testing.T) {
	for _, tc := range []struct {
		name           string
		value          string
		allowPermanent bool
		want           int
		wantErr        bool
	}{
		{name: "旧客户端缺省", value: "", want: 7},
		{name: "一天", value: "1", want: 1},
		{name: "七天", value: "7", want: 7},
		{name: "三十天", value: "30", want: 30},
		{name: "登录永久", value: "0", allowPermanent: true, want: 0},
		{name: "匿名永久", value: "0", wantErr: true},
		{name: "非白名单", value: "365", allowPermanent: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseExpiryDays(tc.value, tc.allowPermanent)
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("parseExpiryDays(%q, %v)=(%d, %v), want (%d, err=%v)", tc.value, tc.allowPermanent, got, err, tc.want, tc.wantErr)
			}
		})
	}
}

// 文件柜过期清理:过期条目(元数据 + 字节)删除,未过期保留。
func TestCabinetExpiryCleanup(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	dir := t.TempDir()
	a := &api{store: s, cabinetDir: dir}
	now := time.Now().UnixMilli()

	os.WriteFile(filepath.Join(dir, "cf_old"), []byte("x"), 0644)
	s.putEntity("cabinet", "cf_old", []byte(fmt.Sprintf(`{"id":"cf_old","expires":%d}`, now-1000)))
	os.WriteFile(filepath.Join(dir, "cf_new"), []byte("y"), 0644)
	s.putEntity("cabinet", "cf_new", []byte(fmt.Sprintf(`{"id":"cf_new","expires":%d}`, now+100000)))
	os.WriteFile(filepath.Join(dir, "cf_forever"), []byte("z"), 0644)
	s.putEntity("cabinet", "cf_forever", []byte(`{"id":"cf_forever","expires":0}`))

	if n := a.cleanupExpiredCabinet(); n != 1 {
		t.Fatalf("应清理 1 个过期文件,得 %d", n)
	}
	if _, err := os.Stat(filepath.Join(dir, "cf_old")); !os.IsNotExist(err) {
		t.Error("过期文件字节应被删除")
	}
	if _, err := os.Stat(filepath.Join(dir, "cf_new")); err != nil {
		t.Error("未过期文件应保留")
	}
	if _, err := os.Stat(filepath.Join(dir, "cf_forever")); err != nil {
		t.Error("永久文件不应被过期清理")
	}
	if _, ok := s.getEntity("cabinet", "cf_old"); ok {
		t.Error("过期条目元数据应被删除")
	}
}

func TestCabinetDownloadEnforcesExpiryBeforeCleanup(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	dir := t.TempDir()
	a := &api{store: s, cabinetDir: dir}
	now := time.Now().UnixMilli()

	os.WriteFile(filepath.Join(dir, "cf_expired"), []byte("expired"), 0644)
	s.putEntity("cabinet", "cf_expired", []byte(fmt.Sprintf(`{"id":"cf_expired","name":"expired.txt","code":"OLD123","public":true,"expires":%d}`, now-1)))
	req := httptest.NewRequest(http.MethodGet, "/api/cabinet/cf_expired/download", nil)
	req.SetPathValue("id", "cf_expired")
	rec := httptest.NewRecorder()
	a.downloadCabinet(rec, req)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "已过期") {
		t.Fatalf("清理 tick 前也必须拒绝过期下载,实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if _, ok := s.cabinetByCode("OLD123"); ok {
		t.Fatal("过期公开文件不应再能凭提取码访问")
	}

	os.WriteFile(filepath.Join(dir, "cf_forever"), []byte("forever"), 0644)
	s.putEntity("cabinet", "cf_forever", []byte(`{"id":"cf_forever","name":"forever.txt","code":"KEEP01","public":true,"expires":0}`))
	req = httptest.NewRequest(http.MethodGet, "/api/cabinet/cf_forever/download", nil)
	req.SetPathValue("id", "cf_forever")
	rec = httptest.NewRecorder()
	a.downloadCabinet(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "forever" {
		t.Fatalf("永久文件应可下载,实际 %d body=%q", rec.Code, rec.Body.String())
	}
	if _, ok := s.cabinetByCode("KEEP01"); !ok {
		t.Fatal("永久公开文件应可凭提取码访问")
	}
}

func TestCabinetContentDispositionHasFallbackAndUTF8Name(t *testing.T) {
	got := cabinetContentDisposition("现场截图.zip")
	if !strings.Contains(got, `filename="____.zip"`) {
		t.Fatalf("应包含兼容 filename fallback,实际 %q", got)
	}
	if !strings.Contains(got, "filename*=UTF-8''%E7%8E%B0%E5%9C%BA%E6%88%AA%E5%9B%BE.zip") {
		t.Fatalf("应保留 UTF-8 filename*,实际 %q", got)
	}
}

func TestSetCabinetPublicPersistsShareState(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	a := &api{store: s}
	s.putEntity("cabinet", "cf1", []byte(`{"id":"cf1","name":"a.txt","code":"ABC123","public":false}`))
	req := httptest.NewRequest(http.MethodPatch, "/api/cabinet/cf1/public", strings.NewReader(`{"public":true}`))
	req.SetPathValue("id", "cf1")
	w := httptest.NewRecorder()
	a.setCabinetPublic(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("公开文件应返回 200,实际 %d body=%s", w.Code, w.Body.String())
	}
	raw, ok := s.getEntity("cabinet", "cf1")
	if !ok || !strings.Contains(string(raw), `"public":true`) {
		t.Fatalf("公开状态必须服务端持久化,实际 %s", raw)
	}
}

// 幂等键按 (op, app_id, release_id) 隔离:同 releaseId 跨操作/跨 app 不得互相误命中。
func TestDeployIdempotencyIsolation(t *testing.T) {
	s := testStore(t)
	defer s.Close()

	s.putDeploy("deploy", "app-a", "rid-1", "success", "fp1")

	// 同 op+app+rid:命中,指纹一并返回
	if res, fp, ok := s.getDeploy("deploy", "app-a", "rid-1"); !ok || res != "success" || fp != "fp1" {
		t.Fatalf("同键应命中 success/fp1,got %q fp=%q ok=%v", res, fp, ok)
	}
	// 同 rid 不同 op(还原):不得命中
	if _, _, ok := s.getDeploy("restore", "app-a", "rid-1"); ok {
		t.Error("还原复用部署 releaseId 不应命中(op 隔离)")
	}
	// 同 rid 不同 app:不得命中
	if _, _, ok := s.getDeploy("deploy", "app-b", "rid-1"); ok {
		t.Error("不同 app 复用 releaseId 不应命中(app 隔离)")
	}
	// 同键再写不同结果+指纹:覆盖(ON CONFLICT)
	s.putDeploy("deploy", "app-a", "rid-1", "failed", "fp2")
	if res, fp, _ := s.getDeploy("deploy", "app-a", "rid-1"); res != "failed" || fp != "fp2" {
		t.Errorf("同键重写应覆盖为 failed/fp2,got %q fp=%q", res, fp)
	}
}

// 幂等指纹必须覆盖运行配置,否则同 releaseId 改 env/args/venv/reload 会被 Console 误短路。
func TestDeployFingerprintIncludesRuntimeConfig(t *testing.T) {
	base := appConfig{
		Name: "app", Type: "python", Runner: "systemd", Path: "/srv/apps/app/main.py",
		Workdir: "/srv/apps/app", Health: "http://127.0.0.1:8080/health",
		Interp: "/srv/apps/app/venv/bin/python", Jvm: "--port 8080", User: "appuser",
		BackupKeep: 5, Reload: false, Env: map[string]string{"MODE": "prod"},
	}
	fp := deployFingerprint(base, strings.Repeat("a", 64), "v1", "")

	changedArgs := base
	changedArgs.Jvm = "--port 9090"
	if deployFingerprint(changedArgs, strings.Repeat("a", 64), "v1", "") == fp {
		t.Fatal("启动参数变化必须改变 fingerprint")
	}

	changedEnv := base
	changedEnv.Env = map[string]string{"MODE": "staging"}
	if deployFingerprint(changedEnv, strings.Repeat("a", 64), "v1", "") == fp {
		t.Fatal("环境变量变化必须改变 fingerprint")
	}

	changedInterp := base
	changedInterp.Interp = "/srv/apps/app/venv2/bin/python"
	if deployFingerprint(changedInterp, strings.Repeat("a", 64), "v1", "") == fp {
		t.Fatal("解释器/venv 变化必须改变 fingerprint")
	}
}

func TestJavaLaunchArgsAndDeployedState(t *testing.T) {
	app := appConfig{Type: "java-jar", Runner: "nohup", Path: "/srv/apps/vms/app.jar",
		Jvm: "-Xms512m -Xmx1g", AppArgs: "--gateway.play-url-template=ws://host:9081/live/{streamKey}.live.flv"}
	config := buildAgentDeployConfig(app, "", "", "")
	if config.Args != app.AppArgs || config.JvmArgs != app.Jvm {
		t.Fatalf("unexpected JVM and application args: %q / %q", config.JvmArgs, config.Args)
	}
	digest := javaLaunchDigest(app)
	assertApplied := func(want bool) {
		t.Helper()
		b, _ := json.Marshal(struct {
			appConfig
			Digest string `json:"javaLaunchDigest"`
		}{app, digest})
		var projection map[string]any
		if err := json.Unmarshal(redactAppSecrets(b), &projection); err != nil {
			t.Fatal(err)
		}
		if projection["javaLaunchApplied"] != want || projection["javaLaunchDigest"] != nil {
			t.Fatalf("unexpected launch status: %+v", projection)
		}
	}
	assertApplied(true)
	initial := app
	app.Workdir = "/srv/apps/new-workdir"
	assertApplied(false)
	app = initial
	app.EnvVars = append(app.EnvVars, EnvVar{Name: "PROFILE", Value: "prod"})
	assertApplied(false)
	app = initial
	app.AppArgs += " --port=9080"
	assertApplied(false)

	legacy := json.RawMessage(`{"type":"java-jar","jvm":"-Xms512m","lastDeploy":1}`)
	next := map[string]any{"type": "java-jar", "jvm": "-Xms1g"}
	saved, err := mergePreserveRuntime(legacy, next)
	if err != nil {
		t.Fatal(err)
	}
	var projection map[string]any
	if err := json.Unmarshal(redactAppSecrets(saved), &projection); err != nil || projection["javaLaunchApplied"] != false {
		t.Fatalf("edited legacy launch config should be pending: %+v (%v)", projection, err)
	}
}

func TestBuildAgentConfigMapsReloadFlag(t *testing.T) {
	static := buildAgentDeployConfig(appConfig{Type: "static-nginx", Path: "/data/web/site", Reload: true}, "v1", "", "r1")
	if static.ReloadCmd != "nginx-reload" {
		t.Fatalf("static reload=true 应映射 nginx-reload,got %q", static.ReloadCmd)
	}

	tomcat := buildAgentDeployConfig(appConfig{Type: "tomcat-war", Path: "/opt/tomcat/webapps/a.war", Reload: true}, "v1", "", "r1")
	if tomcat.ReloadCmd != "tomcat-restart" {
		t.Fatalf("tomcat reload=true 应映射 tomcat-restart,got %q", tomcat.ReloadCmd)
	}
	tongweb := buildAgentDeployConfig(appConfig{Type: "tongweb-war", Runner: "tongweb", Path: "/opt/TongWeb/deployment/a.war", Reload: true, HealthType: "HTTP 200", Health: "http://127.0.0.1/a"}, "v1", "", "r1")
	if tongweb.ReloadCmd != "" || tongweb.ReloadArg != "" {
		t.Fatalf("TongWeb 自动部署不应下发 reload/restart,got %q/%q", tongweb.ReloadCmd, tongweb.ReloadArg)
	}
	if tongweb.Health != "http://127.0.0.1/a" {
		t.Fatalf("TongWeb 应下发强制 HTTP 健康检查,got %q", tongweb.Health)
	}

	disabled := buildAgentDeployConfig(appConfig{Type: "static-nginx", Path: "/data/web/site", Reload: false}, "v1", "", "r1")
	if disabled.ReloadCmd != "" {
		t.Fatalf("reload=false 不应下发 reloadCmd,got %q", disabled.ReloadCmd)
	}

	// nginx 为 Docker 部署:配了容器名 → nginx-docker-restart + 容器名作受校验参数。
	dock := buildAgentDeployConfig(appConfig{Type: "static-nginx", Path: "/data/web/site", Reload: true, NginxContainer: "nginx-proxy"}, "v1", "", "r1")
	if dock.ReloadCmd != "nginx-docker-restart" || dock.ReloadArg != "nginx-proxy" {
		t.Fatalf("配容器名应映射 nginx-docker-restart/nginx-proxy,got %q/%q", dock.ReloadCmd, dock.ReloadArg)
	}

	// pm2 接管:runner=pm2 + pm2Name → 透传(trim);非 pm2 runner 不下发。
	adopt := buildAgentDeployConfig(appConfig{Type: "node", Runner: "pm2", Path: "/srv/apps/x/server.js", Pm2Name: "  my-proc "}, "v1", "", "r1")
	if adopt.Pm2Name != "my-proc" {
		t.Fatalf("pm2 接管名应 trim 后透传 my-proc,got %q", adopt.Pm2Name)
	}
	if sys := buildAgentDeployConfig(appConfig{Type: "node", Runner: "systemd", Path: "/srv/apps/x/server.js", Pm2Name: "my-proc"}, "v1", "", "r1"); sys.Pm2Name != "" {
		t.Fatalf("非 pm2 runner 不应下发 pm2Name,got %q", sys.Pm2Name)
	}
}

func TestContainerManagedUndeployPath(t *testing.T) {
	for _, runner := range []string{"tomcat", "tongweb"} {
		got := undeployPath("app1", appConfig{Runner: runner})
		if got != "/api/apps/app1?runner=container" {
			t.Fatalf("runner=%s 的删除应只注销容器托管关系,got %q", runner, got)
		}
	}
}

// 旧库(单列 release_id 主键)迁移:启动时清空旧表,以复合主键重建,迁移后可正常隔离写入。
func TestMigrateLegacyDeploys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "legacy.db")

	// 手造旧 schema 并塞一条遗留记录
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	legacy.Exec(`CREATE TABLE deploys (release_id TEXT PRIMARY KEY, app_id TEXT NOT NULL, result TEXT NOT NULL, created_at INTEGER NOT NULL)`)
	legacy.Exec(`INSERT INTO deploys (release_id, app_id, result, created_at) VALUES ('old','x','success',1)`)
	legacy.Close()

	// openDB 触发迁移
	cfg := &Config{Database: DatabaseConfig{Path: path}, Session: SessionConfig{TTLHours: 1}}
	s := openDB(cfg)
	defer s.Close()

	// 旧记录已随旧表清空(迁移丢弃去重记录,可接受)
	if _, _, ok := s.getDeploy("deploy", "x", "old"); ok {
		t.Error("迁移后旧单列记录应被清空")
	}
	// 新复合主键正常工作
	s.putDeploy("deploy", "x", "new", "success", "fp")
	if res, _, ok := s.getDeploy("deploy", "x", "new"); !ok || res != "success" {
		t.Errorf("迁移后复合主键写入应可用,got %q ok=%v", res, ok)
	}
}

// 复合主键库缺 fingerprint 列时:迁移补列,旧记录指纹为空(命中比对视为不一致),新写入带指纹。
func TestMigrateAddsFingerprint(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "v2.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// 复合主键但无 fingerprint 列(review5 形态)
	old.Exec(`CREATE TABLE deploys (op TEXT NOT NULL, app_id TEXT NOT NULL, release_id TEXT NOT NULL, result TEXT NOT NULL, created_at INTEGER NOT NULL, PRIMARY KEY(op,app_id,release_id))`)
	old.Exec(`INSERT INTO deploys (op,app_id,release_id,result,created_at) VALUES ('deploy','x','r1','success',1)`)
	old.Close()

	s := openDB(&Config{Database: DatabaseConfig{Path: path}, Session: SessionConfig{TTLHours: 1}})
	defer s.Close()

	// 旧记录保留,指纹为空(命中后调用方比对会因空指纹放行给 Agent)
	res, fp, ok := s.getDeploy("deploy", "x", "r1")
	if !ok || res != "success" || fp != "" {
		t.Fatalf("迁移后旧记录应保留且指纹为空,got res=%q fp=%q ok=%v", res, fp, ok)
	}
	// 新写入带指纹
	s.putDeploy("deploy", "x", "r2", "success", "fpX")
	if _, fp2, _ := s.getDeploy("deploy", "x", "r2"); fp2 != "fpX" {
		t.Errorf("迁移后新写入应带指纹,got %q", fp2)
	}
}

// 日志文件 tail 授权:只有应用声明的 logPaths 才放行,其它一律拒绝(防越权读他应用/任意文件)。
func TestAppDeclaresLog(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	a := &api{store: s}

	app := appConfig{Name: "x", Type: "native-binary", LogPaths: []string{"/srv/apps/x/logs/app.log", "/srv/apps/x/logs/err.log"}}
	b, _ := json.Marshal(app)
	s.putEntity("app", "x", b)

	if !a.appDeclaresLog("x", "/srv/apps/x/logs/app.log") {
		t.Error("已声明路径应放行")
	}
	if a.appDeclaresLog("x", "/srv/apps/other/secret.log") {
		t.Error("未声明路径必须拒绝")
	}
	if a.appDeclaresLog("x", "") {
		t.Error("空路径必须拒绝")
	}
	if a.appDeclaresLog("nope", "/srv/apps/x/logs/app.log") {
		t.Error("应用不存在必须拒绝")
	}
	// 规范化后等价的路径应放行(/./、重复斜杠)
	if !a.appDeclaresLog("x", "/srv/apps/x/logs/./app.log") {
		t.Error("规范化后等价的已声明路径应放行")
	}
	// 相对路径 / 穿越必须拒绝(fail-closed)
	if a.appDeclaresLog("x", "srv/apps/x/logs/app.log") {
		t.Error("相对路径必须拒绝")
	}
	if a.appDeclaresLog("x", "/srv/apps/x/logs/../../other/secret.log") {
		t.Error("穿越路径规范化后不在声明内,必须拒绝")
	}
}

func TestAgentLogsRequireExistingApp(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	a := &api{store: s}

	cases := []struct {
		name string
		call func(http.ResponseWriter, *http.Request)
		url  string
	}{
		{"stream", a.agentLogStream, "/api/agent/apps/missing/logs/stream"},
		{"download", a.agentLogDownload, "/api/agent/apps/missing/logs/download"},
		{"file", a.agentLogFileStream, "/api/agent/apps/missing/logs/file/stream?path=/srv/apps/x/app.log"},
	}
	for _, c := range cases {
		req := httptest.NewRequest("GET", c.url, nil)
		req.SetPathValue("id", "missing")
		w := httptest.NewRecorder()
		c.call(w, req)
		if w.Code != http.StatusNotFound {
			t.Fatalf("%s: 不存在应用应 404,got %d", c.name, w.Code)
		}
	}
}

// 服务端权威更新应用状态:部署成功切版本+running;失败=failed;启停据 Agent 真实状态。
func TestApplyAppRuntimeState(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	a := &api{store: s}
	put := func(m map[string]any) {
		b, _ := json.Marshal(m)
		s.putEntity("app", "x", b)
	}
	get := func() map[string]any {
		raw, _ := s.getEntity("app", "x")
		var m map[string]any
		json.Unmarshal(raw, &m)
		return m
	}
	// 部署成功:版本切到 v2,状态 running,pid 清空
	put(map[string]any{"id": "x", "type": "native-binary", "version": "v1", "status": "stopped", "pid": float64(123)})
	a.applyAppRuntimeState("x", "v2", "success", "")
	if m := get(); m["version"] != "v2" || m["status"] != "running" || m["pid"] != nil {
		t.Fatalf("success 应切 v2/running/pid空,got %v", m)
	}
	// 回滚:版本不动(保留 v2),状态 running
	a.applyAppRuntimeState("x", "v3", "rolledback", "")
	if m := get(); m["version"] != "v2" || m["status"] != "running" {
		t.Errorf("rolledback 应保留旧版本 v2,got version=%v status=%v", get()["version"], m["status"])
	}
	// 失败:status=failed,版本不动
	a.applyAppRuntimeState("x", "v3", "failed", "")
	if m := get(); m["status"] != "failed" || m["version"] != "v2" {
		t.Errorf("failed 应 status=failed/版本不动,got %v", m)
	}
	// static 类型:成功 → static
	put(map[string]any{"id": "x", "type": "static-nginx", "version": "v1"})
	a.applyAppRuntimeState("x", "v2", "success", "")
	if get()["status"] != "static" {
		t.Errorf("static 成功应 status=static,got %v", get()["status"])
	}
}

func TestApplyLifecycleState(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	a := &api{store: s}
	b, _ := json.Marshal(map[string]any{"id": "x", "type": "native-binary", "status": "stopped"})
	s.putEntity("app", "x", b)
	// stop 返回 active=false
	active := false
	a.applyLifecycleState("x", agentLifecycleState{Active: &active, Pid: "0"}, "")
	raw, _ := s.getEntity("app", "x")
	var m map[string]any
	json.Unmarshal(raw, &m)
	if m["status"] != "stopped" || m["pid"] != nil {
		t.Fatalf("stop 应 stopped/pid空,got %v", m)
	}
	// start 返回 active=true,pid
	active = true
	a.applyLifecycleState("x", agentLifecycleState{Active: &active, Pid: "4321"}, "")
	raw, _ = s.getEntity("app", "x")
	json.Unmarshal(raw, &m)
	if m["status"] != "running" || m["pid"] != "4321" {
		t.Errorf("start 应 running/pid=4321,got %v", m)
	}
}

func TestJavaLifecycleStartsWithSavedArguments(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	const id = "java-launch-fixture"
	if err := s.putEntity("app", id, json.RawMessage(`{"type":"java-jar","runner":"nohup","path":"/srv/apps/a.jar","status":"stopped","jvm":"-Xmx1g","appArgs":"--spring.config.location=/srv/apps/live.yml","javaLaunchDigest":"old"}`)); err != nil {
		t.Fatal(err)
	}
	handler := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/apps/" + id + "/start-java", "/api/apps/" + id + "/restart-java":
		default:
			t.Errorf("unexpected Java lifecycle endpoint: %s", r.URL.Path)
		}
		var cfg agentDeployConfig
		if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil ||
			cfg.JvmArgs != "-Xmx1g" || cfg.Args != "--spring.config.location=/srv/apps/live.yml" {
			t.Errorf("start configuration did not use saved Java arguments: %v", err)
		}
		fmt.Fprint(w, `{"active":true,"pid":"4321","cpu":"4.1%","mem":"92 MB"}`)
	}
	agent := httptest.NewServer(http.HandlerFunc(handler))
	defer agent.Close()
	a := &api{store: s, agent: &agentClient{base: agent.URL, deploy: agent.Client()}, busy: map[string]int{}}
	for _, action := range []string{"start", "restart"} {
		req := httptest.NewRequest(http.MethodPost, "/?action="+action, nil)
		req.SetPathValue("id", id)
		w := httptest.NewRecorder()
		a.agentLifecycle(w, req)
		raw, _ := s.getEntity("app", id)
		var out struct {
			Applied bool   `json:"javaLaunchApplied"`
			Status  string `json:"status"`
			Mem     string `json:"mem"`
			Cpu     string `json:"cpu"`
			Sampled bool   `json:"lastCheckActive"`
		}
		if err := json.Unmarshal(redactAppSecrets(raw), &out); err != nil || w.Code != 200 || !out.Applied ||
			out.Status != "running" || !out.Sampled || out.Cpu != "4.1%" || out.Mem != "92 MB" ||
			!strings.Contains(w.Body.String(), `"javaLaunchApplied":true`) {
			t.Fatalf("%s failed or launch configuration/metrics were not recorded: %d %s (%+v)", action, w.Code, w.Body, out)
		}
	}
}

func TestJavaRunnerChangeChecksOriginalTarget(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	const id = "java-runner-fixture"
	old := json.RawMessage(`{"name":"fixture","type":"java-jar","runner":"nohup","path":"/srv/apps/a.jar","status":"stopped"}`)
	if err := s.putEntity("app", id, old); err != nil {
		t.Fatal(err)
	}
	dial := func(state string, httpStatus int) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/apps/"+id+"/status" || r.URL.Query().Get("runner") != "nohup" ||
				r.URL.Query().Get("binPath") != "/srv/apps/a.jar" {
				t.Errorf("runner check did not use the original target: %s", r.URL)
			}
			w.WriteHeader(httpStatus)
			fmt.Fprint(w, state)
		}))
	}
	for _, tc := range []struct {
		name, state  string
		status, want int
		confirm      bool
	}{
		{"active despite stale Console status", `{"active":true}`, 200, 409, false},
		{"force cannot bypass an active process", `{"active":true}`, 200, 409, true},
		{"unavailable", `{}`, 502, 409, false},
		{"stopped", `{"active":false,"state":"stopped"}`, 200, 200, false},
		{"confirmed path recovery", `{"error":"outside deploy_roots"}`, 400, 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := s.putEntity("app", id, old); err != nil {
				t.Fatal(err)
			}
			agent := dial(tc.state, tc.status)
			defer agent.Close()
			a := &api{store: s, agent: &agentClient{base: agent.URL, http: agent.Client()}, busy: map[string]int{}}
			body := fmt.Sprintf(`{"name":"fixture","type":"java-jar","runner":"systemd","path":"/srv/apps/a.jar","confirmUnverifiedJavaTarget":%t}`, tc.confirm)
			req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(body))
			req.SetPathValue("id", id)
			w := httptest.NewRecorder()
			a.putAppConfig(w, req)
			if w.Code != tc.want {
				t.Fatalf("runner change: want %d got %d %s", tc.want, w.Code, w.Body)
			}
			raw, _ := s.getEntity("app", id)
			var stored appConfig
			if err := json.Unmarshal(raw, &stored); err != nil || (stored.Runner == "systemd") != (tc.want == 200) {
				t.Fatalf("unexpected stored Runner: %q (%v)", stored.Runner, err)
			}
			if bytes.Contains(raw, []byte("confirmUnverifiedJavaTarget")) {
				t.Fatal("one-time confirmation was persisted")
			}
		})
	}
}

func TestJavaTargetCheckDoesNotBlockAnotherAppConfig(t *testing.T) {
	s := testStore(t)
	defer s.Close()
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		fmt.Fprint(w, `{"active":false}`)
	}))
	defer agent.Close()
	defer unblock()
	a := &api{store: s, agent: &agentClient{base: agent.URL, http: agent.Client()}, busy: map[string]int{}}
	if err := s.putEntity("app", "old", json.RawMessage(`{"name":"old","type":"java-jar","runner":"nohup","path":"/srv/old.jar"}`)); err != nil {
		t.Fatal(err)
	}
	save := func(id, body string) int {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(body))
		r.SetPathValue("id", id)
		a.putAppConfig(w, r)
		return w.Code
	}
	changed := make(chan int, 1)
	go func() {
		changed <- save("old", `{"name":"old","type":"java-jar","runner":"nohup","path":"/srv/new.jar"}`)
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("original Agent did not receive status check")
	}
	independent := make(chan int, 1)
	go func() {
		independent <- save("other", `{"name":"other","type":"native-binary","runner":"systemd","path":"/srv/other"}`)
	}()
	select {
	case code := <-independent:
		if code != http.StatusOK {
			t.Fatalf("other app save failed: %d", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Agent status check blocked saving an unrelated app")
	}
	unblock()
	select {
	case code := <-changed:
		if code != http.StatusOK {
			t.Fatalf("Java migration failed after status check: %d", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Java migration did not complete")
	}
}
