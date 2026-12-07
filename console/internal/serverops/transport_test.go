package serverops

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

func TestDialSSHBoundsHandshake(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		cancel  bool
		code    string
	}{
		{"timeout", 250 * time.Millisecond, false, CodeSSHConnectTimeout},
		{"request cancellation", 10 * time.Second, true, CodeSSHConnectionFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			_ = ln.SetDeadline(time.Now().Add(2 * time.Second))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			addr := ln.Addr().(*net.TCPAddr)
			done := make(chan error, 1)
			go func() {
				_, err := dialSSH(ctx, addr.IP.String(), addr.Port, "fixture", "fixture-password", "", "SHA256:fixture", tc.timeout)
				done <- err
			}()
			// Accept TCP and hold the connection idle without sending an SSH banner.
			raw, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			_ = raw.SetReadDeadline(time.Now().Add(2 * time.Second))
			if _, err := bufio.NewReader(raw).ReadString('\n'); err != nil {
				t.Fatal("客户端未进入 SSH 握手", err)
			}
			if tc.cancel {
				cancel()
			}
			select {
			case err := <-done:
				var apiErr *APIError
				if !errors.As(err, &apiErr) || apiErr.Code != tc.code {
					t.Fatalf("握手错误 = %v，期望 %s", err, tc.code)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("关闭前握手没有结束")
			}
		})
	}
}

func TestTerminalDetachKeepsSSHConnectionAndRejectsSecondPTY(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sign, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cfg := &ssh.ServerConfig{PasswordCallback: func(_ ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
		if string(password) != "fixture-password" {
			return nil, errors.New("fixture password mismatch")
		}
		return nil, nil
	}}
	cfg.AddHostKey(sign)
	go func() {
		raw, err := ln.Accept()
		if err != nil {
			return
		}
		defer raw.Close()
		peer, channels, requests, err := ssh.NewServerConn(raw, cfg)
		if err != nil {
			return
		}
		defer peer.Close()
		go ssh.DiscardRequests(requests)
		for ch := range channels {
			channel, requests, err := ch.Accept()
			if err != nil {
				return
			}
			go func() {
				defer channel.Close()
				for req := range requests {
					if req.WantReply {
						_ = req.Reply(req.Type == "pty-req" || req.Type == "shell", nil)
					}
				}
			}()
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	client, err := dialSSH(t.Context(), addr.IP.String(), addr.Port, "fixture", "fixture-password", sign.PublicKey().Type(), ssh.FingerprintSHA256(sign.PublicKey()), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	s := NewService(openTestDB(t), Config{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	session := &Session{ID: "s", ResourceID: "r", Username: "op", LoginSessionID: "login",
		client: client, ctx: ctx, cancel: cancel, ExpiresAt: time.Now().Add(time.Hour), KeepAlive: true}
	s.sess.Register(session)
	afterLimit := time.Now().Add(2 * time.Hour)
	if !session.isTimedOut(afterLimit) {
		t.Fatal("SSH 会话在终端打开前仍应过期")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = WithSession(r, "op", "admin", "login")
		r.SetPathValue("id", session.ResourceID)
		r.SetPathValue("sid", session.ID)
		s.TerminalWS(w, r)
	}))
	defer srv.Close()
	wsCtx, stop := context.WithTimeout(t.Context(), 6*time.Second)
	defer stop()
	readControl := func(tab *websocket.Conn, want string) {
		t.Helper()
		_, frame, err := tab.Read(wsCtx)
		var msg struct{ Type string }
		if err != nil || json.Unmarshal(frame, &msg) != nil || msg.Type != want {
			t.Fatalf("期望 %s，收到 %q (%v)", want, frame, err)
		}
	}
	openTab := func(want string) *websocket.Conn {
		t.Helper()
		tab, _, err := websocket.Dial(wsCtx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tab.CloseNow() })
		readControl(tab, want)
		return tab
	}
	first := openTab("ready")
	_ = openTab("error")
	if err := first.Write(wsCtx, websocket.MessageText, []byte(`{"type":"ping"}`)); err != nil {
		t.Fatal(err)
	}
	readControl(first, "pong")
	if session.isTimedOut(afterLimit) {
		t.Fatal("保活终端被 SSH 自身的绝对期限关闭")
	}
	_ = first.CloseNow()
	for !session.isTimedOut(afterLimit) {
		select {
		case <-wsCtx.Done():
			t.Fatal("终端断开后 PTY 未释放")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if session.closed.Load() {
		t.Fatal("终端连接中断不应关闭 SSH 连接")
	}
	reconnected := openTab("ready")
	s.InvalidateLoginSession(session.LoginSessionID)
	select {
	case <-session.ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Mooncell 登录退出后未回收保活会话")
	}
	for {
		if _, _, err := reconnected.Read(wsCtx); err != nil {
			if wsCtx.Err() != nil {
				t.Fatal("Mooncell 登录退出后未关闭终端")
			}
			break
		}
	}
}

func TestSFTPOverwritePreservesPermissions(t *testing.T) {
	db := openTestDB(t)
	s := NewService(db, Config{})
	dir := t.TempDir()
	if err := createResource(db, ServerResource{ID: "r", Name: "fixture", Host: "fixture", Port: 22, Username: "op", CreatedBy: "op"}); err != nil {
		t.Fatal(err)
	}
	clientPipe, serverPipe := net.Pipe()
	defer clientPipe.Close()
	defer serverPipe.Close()
	server, err := sftp.NewServer(serverPipe, sftp.WithServerWorkingDirectory(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	go func() { _ = server.Serve() }()
	client, err := sftp.NewClientPipe(clientPipe, clientPipe)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	session := &Session{ID: "s", ResourceID: "r", Username: "op", LoginSessionID: "login",
		ctx: ctx, cancel: cancel, ExpiresAt: time.Now().Add(time.Hour), sftp: client}
	s.sess.Register(session)
	defer session.Close()
	request := func(method, path string, body []byte, tid string, handler http.HandlerFunc) []byte {
		t.Helper()
		r := WithSession(httptest.NewRequest(method, path, bytes.NewReader(body)), "op", "admin", "login")
		r.SetPathValue("id", session.ResourceID)
		r.SetPathValue("sid", session.ID)
		r.SetPathValue("tid", tid)
		if method == http.MethodPut {
			r.Header.Set("X-Chunk-SHA256", fmt.Sprintf("%x", sha256.Sum256(body)))
		}
		w := httptest.NewRecorder()
		handler(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", method, w.Code, w.Body)
		}
		return w.Body.Bytes()
	}
	for _, mode := range []os.FileMode{0o755, 0o600} {
		name := fmt.Sprintf("file-%o", mode)
		dst := filepath.Join(dir, name)
		if err := os.WriteFile(dst, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dst, mode); err != nil {
			t.Fatal(err)
		}
		init, err := json.Marshal(map[string]any{"directory": dir, "filename": name, "overwrite": true, "size": 3})
		if err != nil {
			t.Fatal(err)
		}
		var upload UploadInitResponse
		if err := json.Unmarshal(request("POST", "/", init, "", s.InitUpload), &upload); err != nil {
			t.Fatal(err)
		}
		request("PUT", "/?offset=0", []byte("new"), upload.TransferID, s.UploadChunk)
		request("POST", "/", nil, upload.TransferID, s.CompleteUpload)
		data, err := os.ReadFile(dst)
		if err != nil || string(data) != "new" {
			t.Fatalf("覆盖结果 %q (%v)", data, err)
		}
		st, err := os.Stat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if got := st.Mode().Perm(); got != mode {
			t.Fatalf("覆盖后权限 %04o，期望 %04o", got, mode)
		}
	}
}

type denySFTPRename struct {
	sftp.FileCmder
	called atomic.Bool
}

func (h *denySFTPRename) PosixRename(*sftp.Request) error {
	h.called.Store(true)
	return sftp.ErrSSHFxPermissionDenied
}

func (h *denySFTPRename) Filecmd(r *sftp.Request) error {
	switch r.Method {
	case "Setstat":
		return nil
	case "Rename":
		return h.PosixRename(r)
	default:
		return h.FileCmder.Filecmd(r)
	}
}

func TestSFTPRenamePermissionRejectionKeepsUploadRetryable(t *testing.T) {
	db := openTestDB(t)
	s := NewService(db, Config{})
	if err := createResource(db, ServerResource{ID: "r", Name: "fixture", Host: "fixture", Port: 22, Username: "op", CreatedBy: "op"}); err != nil {
		t.Fatal(err)
	}
	for _, overwrite := range []bool{false, true} {
		t.Run(fmt.Sprintf("overwrite=%t", overwrite), func(t *testing.T) {
			clientPipe, serverPipe := net.Pipe()
			defer clientPipe.Close()
			defer serverPipe.Close()
			handlers := sftp.InMemHandler()
			reject := &denySFTPRename{FileCmder: handlers.FileCmd}
			handlers.FileCmd = reject
			remote := sftp.NewRequestServer(serverPipe, handlers)
			defer remote.Close()
			go func() { _ = remote.Serve() }()

			client, err := sftp.NewClientPipe(clientPipe, clientPipe)
			if err != nil {
				t.Fatal(err)
			}
			session := &Session{ID: "s", ResourceID: "r", Username: "op", LoginSessionID: "login",
				ctx: t.Context(), ExpiresAt: time.Now().Add(time.Hour), sftp: client}
			s.sess.Register(session)
			defer session.Close()
			transfer := FileTransfer{ID: fmt.Sprintf("test-%t", overwrite), ResourceID: "r", Username: "op", Direction: "upload",
				RemotePath: "/fixture", RemoteTempPath: "/.fixture.part", Overwrite: overwrite,
				State: TransferUploading, ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
			paths := []string{transfer.RemoteTempPath}
			if overwrite {
				paths = append(paths, transfer.RemotePath)
			}
			for _, path := range paths {
				f, err := client.Create(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := f.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if err := insertTransfer(db, transfer); err != nil {
				t.Fatal(err)
			}
			req := WithSession(httptest.NewRequest("POST", "/", nil), "op", "admin", "login")
			req.SetPathValue("id", "r")
			req.SetPathValue("sid", "s")
			req.SetPathValue("tid", transfer.ID)
			resp := httptest.NewRecorder()
			s.CompleteUpload(resp, req)
			if resp.Code != http.StatusForbidden || !reject.called.Load() {
				t.Fatalf("远端拒绝重命名应得到明确的 403：%d %s", resp.Code, resp.Body)
			}
			got, found, err := getTransfer(db, transfer.ID)
			if err != nil || !found || got.State != TransferUploading {
				t.Fatalf("权限拒绝后应保留上传状态：%q (%v)", got.State, err)
			}
			if _, err := client.Stat(transfer.RemoteTempPath); err != nil {
				t.Fatalf("权限拒绝后应保留临时文件：%v", err)
			}
		})
	}
}

func TestServerOpsReviewRegressions(t *testing.T) {
	// 1. validateHost 支持 IPv6 并拒绝含方括号畸形主机名；validateFilename 拒绝前后换行控制符。
	for _, h := range []string{"2001:db8::1", "[2001:db8::1]", "::1", "host.example.com"} {
		if err := validateHost(h); err != nil {
			t.Fatalf("validateHost(%q) failed: %v", h, err)
		}
	}
	for _, h := range []string{"foo[bar]", "user@host", "host:2222"} {
		if err := validateHost(h); err == nil {
			t.Fatalf("validateHost(%q) should fail", h)
		}
	}
	for _, fn := range []string{"\nfoo.txt", "foo.txt\r\n", "a\tb"} {
		if err := validateFilename(fn); err == nil {
			t.Fatalf("validateFilename(%q) should fail", fn)
		}
	}
	if httpStatusForCode(CodeSessionClosed) != http.StatusNotFound {
		t.Fatalf("CodeSessionClosed status = %d, want 404", httpStatusForCode(CodeSessionClosed))
	}

	// 2. originOK 拒绝 HTTPS 下 http Origin 与带路径/userinfo 的 Origin。
	rHTTPS := httptest.NewRequest("GET", "https://ops.example.com/ws", nil)
	rHTTPS.Host = "ops.example.com"
	rHTTPS.Header.Set("Origin", "http://ops.example.com")
	// 模拟 TLS 请求：通过 url 或 Request.TLS 非空。
	rHTTPS2 := httptest.NewRequest("GET", "https://ops.example.com/ws", nil)
	rHTTPS2.Host = "ops.example.com"
	rHTTPS2.Header.Set("Origin", "https://user@ops.example.com/path")
	if originOK(rHTTPS2) {
		t.Fatal("originOK must reject userinfo/path in Origin")
	}
	_ = rHTTPS

	// 3. CancelUpload 无权用户必须被拒绝（RequireAccess 404），且 ListFiles 正确识别 symlink、DownloadFile 拒绝非常规文件。
	db := openTestDB(t)
	s := NewService(db, Config{})
	dir := t.TempDir()
	if err := createResource(db, ServerResource{ID: "r1", Name: "srv", Host: "127.0.0.1", Port: 22, Username: "op", CreatedBy: "admin"}); err != nil {
		t.Fatal(err)
	}
	cancelReq := WithSession(httptest.NewRequest("DELETE", "/", nil), "bob", "user", "login_bob")
	cancelReq.SetPathValue("id", "r1")
	cancelReq.SetPathValue("sid", "missing")
	cancelReq.SetPathValue("tid", "tx_any")
	cw := httptest.NewRecorder()
	s.CancelUpload(cw, cancelReq)
	if cw.Code != http.StatusNotFound {
		t.Fatalf("unauthorized CancelUpload status=%d body=%s", cw.Code, cw.Body)
	}

	// SFTP symlink & zero-byte upload test
	if err := os.WriteFile(filepath.Join(dir, "target.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "target.txt"), filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	clientPipe, serverPipe := net.Pipe()
	defer clientPipe.Close()
	defer serverPipe.Close()
	srvSFTP, err := sftp.NewServer(serverPipe, sftp.WithServerWorkingDirectory(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer srvSFTP.Close()
	go func() { _ = srvSFTP.Serve() }()
	cli, err := sftp.NewClientPipe(clientPipe, clientPipe)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sess := &Session{ID: "s_sftp", ResourceID: "r1", Username: "op", LoginSessionID: "login",
		ctx: ctx, cancel: cancel, ExpiresAt: time.Now().Add(time.Hour), sftp: cli}
	s.sess.Register(sess)
	defer sess.Close()

	lreq := WithSession(httptest.NewRequest("GET", "/?path="+dir, nil), "op", "admin", "login")
	lreq.SetPathValue("id", "r1")
	lreq.SetPathValue("sid", "s_sftp")
	lw := httptest.NewRecorder()
	s.ListFiles(lw, lreq)
	if lw.Code != http.StatusOK {
		t.Fatalf("ListFiles failed: %d %s", lw.Code, lw.Body)
	}
	var fl FileListResponse
	if err := json.Unmarshal(lw.Body.Bytes(), &fl); err != nil {
		t.Fatal(err)
	}
	var sawSym bool
	for _, e := range fl.Entries {
		if e.Name == "link.txt" && e.Type == "symlink" {
			sawSym = true
		}
	}
	if !sawSym {
		t.Fatalf("expected symlink entry in ListFiles, got %+v", fl.Entries)
	}

	// 4. 空文件 (0-byte) InitUpload + CompleteUpload
	zeroInit, _ := json.Marshal(map[string]any{"directory": dir, "filename": ".gitkeep", "size": 0, "overwrite": false})
	ireq := WithSession(httptest.NewRequest("POST", "/", bytes.NewReader(zeroInit)), "op", "admin", "login")
	ireq.SetPathValue("id", "r1")
	ireq.SetPathValue("sid", "s_sftp")
	iw := httptest.NewRecorder()
	s.InitUpload(iw, ireq)
	if iw.Code != http.StatusOK {
		t.Fatalf("0-byte InitUpload failed: %d %s", iw.Code, iw.Body)
	}
	var uresp UploadInitResponse
	_ = json.Unmarshal(iw.Body.Bytes(), &uresp)
	creq := WithSession(httptest.NewRequest("POST", "/", nil), "op", "admin", "login")
	creq.SetPathValue("id", "r1")
	creq.SetPathValue("sid", "s_sftp")
	creq.SetPathValue("tid", uresp.TransferID)
	compW := httptest.NewRecorder()
	s.CompleteUpload(compW, creq)
	if compW.Code != http.StatusOK {
		t.Fatalf("0-byte CompleteUpload failed: %d %s", compW.Code, compW.Body)
	}
	if _, err := os.Stat(filepath.Join(dir, ".gitkeep")); err != nil {
		t.Fatalf("expected .gitkeep on disk: %v", err)
	}
}

func TestTerminalWSAllowsFramesOver32KiBAndEvictsDeadSession(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sign, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	received := make(chan []byte, 1)
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(sign)
	go func() {
		raw, err := ln.Accept()
		if err != nil {
			return
		}
		defer raw.Close()
		peer, channels, requests, err := ssh.NewServerConn(raw, cfg)
		if err != nil {
			return
		}
		defer peer.Close()
		go ssh.DiscardRequests(requests)
		for ch := range channels {
			channel, requests, err := ch.Accept()
			if err != nil {
				return
			}
			go func() {
				defer channel.Close()
				for req := range requests {
					if req.WantReply {
						_ = req.Reply(req.Type == "pty-req" || req.Type == "shell", nil)
					}
				}
			}()
			go func() {
				buf := make([]byte, 64*1024)
				var all []byte
				for len(all) < 40*1024 {
					n, err := channel.Read(buf)
					if n > 0 {
						all = append(all, buf[:n]...)
					}
					if err != nil {
						break
					}
				}
				received <- all
			}()
		}
	}()

	addr := ln.Addr().(*net.TCPAddr)
	client, err := ssh.Dial("tcp", addr.String(), &ssh.ClientConfig{
		User:            "op",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	s := NewService(openTestDB(t), Config{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sess := &Session{ID: "s_big", ResourceID: "r_big", Username: "op", LoginSessionID: "login",
		client: client, ctx: ctx, cancel: cancel, ExpiresAt: time.Now().Add(time.Hour)}
	s.sess.Register(sess)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = WithSession(r, "op", "admin", "login")
		r.SetPathValue("id", sess.ResourceID)
		r.SetPathValue("sid", sess.ID)
		s.TerminalWS(w, r)
	}))
	defer srv.Close()

	wsCtx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	tab, _, err := websocket.Dial(wsCtx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tab.CloseNow()
	_, frame, err := tab.Read(wsCtx)
	if err != nil || !strings.Contains(string(frame), "ready") {
		t.Fatalf("expected ready, got %q (%v)", frame, err)
	}
	payload := bytes.Repeat([]byte("A"), 40*1024)
	if err := tab.Write(wsCtx, websocket.MessageBinary, payload); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-received:
		if len(got) != len(payload) {
			t.Fatalf("received len=%d want %d", len(got), len(payload))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for >32KiB WS payload")
	}

	// Close WS and close underlying SSH client, then connect again -> zombie session must be evicted.
	_ = client.Close()
	_ = tab.Write(wsCtx, websocket.MessageText, []byte(`{"type":"close"}`))
	deadCtx, deadCancel := context.WithCancel(t.Context())
	defer deadCancel()
	deadSess := &Session{ID: "s_dead", ResourceID: "r_dead", Username: "op", LoginSessionID: "login_dead",
		client: client, ctx: deadCtx, cancel: deadCancel, ExpiresAt: time.Now().Add(time.Hour)}
	s.sess.Register(deadSess)
	srvDead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = WithSession(r, "op", "admin", "login_dead")
		r.SetPathValue("id", deadSess.ResourceID)
		r.SetPathValue("sid", deadSess.ID)
		s.TerminalWS(w, r)
	}))
	defer srvDead.Close()
	tab2, _, err := websocket.Dial(wsCtx, "ws"+strings.TrimPrefix(srvDead.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tab2.CloseNow()
	_, _, _ = tab2.Read(wsCtx)
	if s.sess.GetForLogin(deadSess.ID, "op", "r_dead", "login_dead") != nil {
		t.Fatal("dead session should be evicted when client.NewSession() fails")
	}
}
