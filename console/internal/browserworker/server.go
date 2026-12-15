package browserworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"mooncell/console/internal/browserproto"
)

// Server listens on the site's private Unix domain socket and manages per-session
// isolated Chromium instances (§2 / §2.1 / §6.2).
//
// Security invariants:
//   - Refuses to start as root (§2).
//   - Verifies Console peer UID via SO_PEERCRED before exchanging any IPC messages (§2.1).
//   - Rejects unknown protocol versions, mismatched siteId/policyDigest, and raw CDP/script fields.
//   - Keeps zero idle/pre-warmed Chromium processes when no sessions are active (§2).
type Server struct {
	loaded          *LoadedConfig
	expectedUID     uint32
	skipPeerCred    bool // ONLY for non-Linux unit tests
	browserVersion  string
	checkedAtUnixMs int64

	mu       sync.Mutex
	listener *net.UnixListener
	sessions map[string]*workerSession
}

type workerSession struct {
	id         string
	traceID    string
	userDir    string
	frameGate  *FrameGate
	cdp        *PipeCDPClient
	cancelFunc context.CancelFunc
}

// NewServer prepares a Worker Server for loaded site config.
func NewServer(loaded *LoadedConfig) (*Server, error) {
	if loaded == nil || loaded.Site == nil {
		return nil, errors.New("nil loaded worker config")
	}
	if os.Geteuid() == 0 {
		return nil, errors.New("mooncell-browser 禁止以 root 身份运行（§2）")
	}
	uid, err := LookupUID(loaded.Worker.ConsoleUser)
	if err != nil {
		return nil, fmt.Errorf("解析 console_user 失败: %w", err)
	}
	return &Server{
		loaded:      loaded,
		expectedUID: uid,
		sessions:    make(map[string]*workerSession),
	}, nil
}

// Serve binds the site's Unix domain socket (mode 0660) and serves until ctx is canceled.
func (s *Server) Serve(ctx context.Context) error {
	sockPath := s.loaded.Site.Policy.Socket
	parent := filepath.Dir(sockPath)
	if info, err := os.Stat(parent); err != nil || !info.IsDir() {
		return fmt.Errorf("套接字目录不可用 %s: %w", parent, err)
	}
	_ = os.Remove(sockPath)

	addr := &net.UnixAddr{Name: sockPath, Net: "unix"}
	ln, err := net.ListenUnix("unix", addr)
	if err != nil {
		return fmt.Errorf("监听 Unix 套接字失败 %s: %w", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o660); err != nil {
		_ = ln.Close()
		return fmt.Errorf("设置套接字权限 0660 失败: %w", err)
	}

	s.mu.Lock()
	s.listener = ln
	s.mu.Unlock()

	go func() {
		<-ctx.Done()
		_ = ln.Close()
		s.closeAllSessions()
	}()

	log.Printf("[mooncell-browser] site=%s listening on %s (policy=%s)",
		s.loaded.Site.Policy.ID, sockPath, s.loaded.Site.PolicyDigest)

	for {
		conn, err := ln.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			log.Printf("[mooncell-browser] accept error: %v", err)
			continue
		}
		go s.handleConn(ctx, conn)
	}
}

func (s *Server) handleConn(ctx context.Context, conn *net.UnixConn) {
	defer conn.Close()
	if !s.skipPeerCred {
		if err := VerifyConsolePeerUID(conn, s.expectedUID); err != nil {
			log.Printf("[mooncell-browser] 拒绝非授权 Unix 对端连接: %v", err)
			return
		}
	}

	for {
		_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
		raw, err := browserproto.ReadLengthPrefixed(conn, browserproto.MaxIPCMessageBytes)
		if err != nil {
			return
		}
		var env browserproto.IPCEnvelope
		if err := browserproto.DecodeStrictJSON(raw, &env); err != nil {
			s.writeErr(conn, browserproto.CodeProtocolMismatch, "非法 IPC 消息")
			return
		}
		if env.ProtocolVersion != browserproto.ProtocolVersion {
			s.writeErr(conn, browserproto.CodeProtocolMismatch, "协议版本不匹配")
			return
		}
		if env.SiteID != s.loaded.Site.Policy.ID || env.PolicyDigest != s.loaded.Site.PolicyDigest {
			s.writeErr(conn, browserproto.CodePolicyMismatch, "站点标识或策略摘要不匹配")
			return
		}

		switch env.Kind {
		case browserproto.IPCHello, browserproto.IPCCheck:
			s.handleHello(conn, env)
		case browserproto.IPCOpen:
			// TODO(devin)[M0/M1]:
			//   1. Create isolated temp --user-data-dir inside loaded.Worker.WorkDir.
			//   2. Launch Chromium with BuildChromiumArgs + ExtraFiles (fd 3/4) + ApplyProcessGroup.
			//   3. Attach PipeCDPClient, enforce Target.setAutoAttach(waitForDebuggerOnStart=true)
			//      and Fetch.enable navigation origin guard (§5.2), navigate to HomeURL.
			//   4. Start Page.startScreencast feeding FrameGate and forward frames/events over IPC.
			s.writeErr(conn, browserproto.CodeRuntimeUnavailable, "TODO(devin)[M0]: Chromium 会话启动待实现")
		case browserproto.IPCClose:
			s.closeSession(env.WorkerSessionID)
			s.writeOK(conn, browserproto.IPCClose, env.WorkerSessionID, nil)
		default:
			s.writeErr(conn, browserproto.CodeInvalidRequest, "未实现或不支持的 IPC 操作类型")
		}
	}
}

func (s *Server) handleHello(conn *net.UnixConn, _ browserproto.IPCEnvelope) {
	s.mu.Lock()
	active := len(s.sessions)
	s.mu.Unlock()
	payload, _ := json.Marshal(browserproto.HelloPayload{
		ProtocolVersion: browserproto.ProtocolVersion,
		SiteID:          s.loaded.Site.Policy.ID,
		PolicyDigest:    s.loaded.Site.PolicyDigest,
		BrowserVersion:  s.browserVersion,
		CheckedAtUnixMs: s.checkedAtUnixMs,
		Capabilities:    s.loaded.Site.Capabilities,
		ActiveSessions:  active,
	})
	s.writeOK(conn, browserproto.IPCHello, "", payload)
}

func (s *Server) closeSession(workerSessionID string) {
	s.mu.Lock()
	sess, ok := s.sessions[workerSessionID]
	if ok {
		delete(s.sessions, workerSessionID)
	}
	s.mu.Unlock()
	if !ok || sess == nil {
		return
	}
	if sess.cancelFunc != nil {
		sess.cancelFunc()
	}
	if sess.cdp != nil {
		_ = sess.cdp.Close()
	}
	if sess.userDir != "" {
		_ = os.RemoveAll(sess.userDir)
	}
}

func (s *Server) closeAllSessions() {
	s.mu.Lock()
	ids := make([]string, 0, len(s.sessions))
	for id := range s.sessions {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	for _, id := range ids {
		s.closeSession(id)
	}
}

func (s *Server) writeOK(conn *net.UnixConn, kind browserproto.IPCKind, workerSessionID string, payload json.RawMessage) {
	body, _ := json.Marshal(browserproto.IPCEnvelope{
		ProtocolVersion: browserproto.ProtocolVersion,
		Kind:            kind,
		SiteID:          s.loaded.Site.Policy.ID,
		PolicyDigest:    s.loaded.Site.PolicyDigest,
		WorkerSessionID: workerSessionID,
		Payload:         payload,
	})
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_ = browserproto.WriteLengthPrefixed(conn, body, browserproto.MaxIPCMessageBytes)
}

func (s *Server) writeErr(conn *net.UnixConn, code, msg string) {
	body, _ := json.Marshal(browserproto.IPCEnvelope{
		ProtocolVersion: browserproto.ProtocolVersion,
		Kind:            browserproto.IPCEvent,
		SiteID:          s.loaded.Site.Policy.ID,
		PolicyDigest:    s.loaded.Site.PolicyDigest,
		Error: &browserproto.ErrorPayload{
			Code:      code,
			Message:   msg,
			Retryable: false,
		},
	})
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_ = browserproto.WriteLengthPrefixed(conn, body, browserproto.MaxIPCMessageBytes)
}
