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

func TestReplacingTerminalKeepsSharedSSHConnection(t *testing.T) {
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
		client: client, ctx: ctx, cancel: cancel, ExpiresAt: time.Now().Add(time.Hour)}
	s.sess.Register(session)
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
	openTab := func() *websocket.Conn {
		t.Helper()
		tab, _, err := websocket.Dial(wsCtx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tab.CloseNow() })
		readControl(tab, "ready")
		return tab
	}
	first := openTab()
	second := openTab()
	if _, _, err := first.Read(wsCtx); err == nil {
		t.Fatal("被替换的终端应关闭")
	}
	if err := second.Write(wsCtx, websocket.MessageText, []byte(`{"type":"ping"}`)); err != nil {
		t.Fatal(err)
	}
	readControl(second, "pong")
	if session.closed.Load() {
		t.Fatal("旧终端退出关闭了共享 SSH 连接")
	}
	if err := second.Write(wsCtx, websocket.MessageText, []byte(`{"type":"close"}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-session.ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("当前终端退出后未回收会话")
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
		ctx: ctx, cancel: cancel, ExpiresAt: time.Now().Add(time.Hour)}
	session.sftpOnce.Do(func() { session.sftp = client })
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
