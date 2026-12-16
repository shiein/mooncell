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
	"regexp"
	"strings"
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
//   - Sessions belong to the management connection that created them; when that connection
//     breaks, all owned sessions are reclaimed rather than re-adopted (§5.4).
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
	ctl        *sessionController
	owner      *serverConn
	cancelOpen context.CancelFunc
	// openingDone is closed after an asynchronous open has either published ctl or
	// completely reclaimed a late-started browser. Close paths wait for it so Console
	// never releases quota before process-tree cleanup has actually finished.
	openingDone  chan struct{}
	closing      bool
	cleanupMu    sync.Mutex
	retryCleanup func() error
	retryAfter   time.Time // protected by Server.mu
}

type ipcWritePacket struct {
	body    []byte
	written chan struct{}
}

// serverConn is one persistent multiplexed Console <-> Worker management connection.
// Writes are serialized by a single goroutine; control messages use the high-priority
// queue while image frames use the bounded low-priority queue (§7.2).
type serverConn struct {
	server *Server
	conn   *net.UnixConn

	highCh chan ipcWritePacket
	lowCh  chan ipcWritePacket
	done   chan struct{}

	closeOnce sync.Once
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
	if err := validatePrivateDir(s.loaded.Worker.WorkDir); err != nil {
		return fmt.Errorf("工作目录安全校验失败 %s: %w", s.loaded.Worker.WorkDir, err)
	}
	if err := cleanupStaleSessionDirs(s.loaded.Worker.WorkDir); err != nil {
		return fmt.Errorf("启动清理会话目录失败: %w", err)
	}

	sockPath := s.loaded.Site.Policy.Socket
	parent := filepath.Dir(sockPath)
	if err := validatePrivateDir(parent); err != nil {
		return fmt.Errorf("套接字目录不可用 %s: %w", parent, err)
	}
	if st, err := os.Lstat(sockPath); err == nil {
		if st.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("套接字路径已存在非 socket 文件: %s", sockPath)
		}
		if err := os.Remove(sockPath); err != nil {
			return fmt.Errorf("清理旧套接字失败 %s: %w", sockPath, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("检查套接字路径失败 %s: %w", sockPath, err)
	}

	addr := &net.UnixAddr{Name: sockPath, Net: "unix"}
	ln, err := net.ListenUnix("unix", addr)
	if err != nil {
		return fmt.Errorf("监听 Unix 套接字失败 %s: %w", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o660); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return fmt.Errorf("设置套接字权限 0660 失败: %w", err)
	}
	defer func() { _ = os.Remove(sockPath) }()

	s.mu.Lock()
	s.listener = ln
	s.mu.Unlock()

	var connWG sync.WaitGroup
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	// Lease expiry is a defense-in-depth complement to management-connection EOF.
	// Console renews leases on accepted activity/continue; expired sessions are closed locally.
	leaseDone := make(chan struct{})
	go func() {
		defer close(leaseDone)
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.closeExpiredLeases(time.Now())
			}
		}
	}()

	log.Printf("[mooncell-browser] site=%s listening on %s (policy=%s)",
		s.loaded.Site.Policy.ID, sockPath, s.loaded.Site.PolicyDigest)

	var serveErr error
	for {
		conn, err := ln.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				break
			}
			log.Printf("[mooncell-browser] accept error: %v", err)
			continue
		}
		connWG.Add(1)
		go func(c *net.UnixConn) {
			defer connWG.Done()
			s.handleConn(ctx, c)
		}(conn)
	}

	// Wait synchronously for all sessions and active connection cleanup before Serve returns (§5.4).
	s.closeAllSessions()
	connWG.Wait()
	<-leaseDone
	return serveErr
}

func validatePrivateDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return errors.New("不允许使用符号链接目录")
	}
	if !info.IsDir() {
		return errors.New("目标路径不是目录")
	}
	if info.Mode().Perm()&0o002 != 0 {
		return errors.New("目录不能对其他用户全局可写")
	}
	return nil
}

// cleanupStaleSessionDirs removes only session-owned ws_* directories left in workDir
// by a prior abnormal worker crash, never touching unrelated files (§5.4).
func cleanupStaleSessionDirs(workDir string) error {
	entries, err := os.ReadDir(workDir)
	if err != nil {
		return err
	}
	for _, ent := range entries {
		if !strings.HasPrefix(ent.Name(), "ws_") || !ent.IsDir() {
			continue
		}
		if err := os.RemoveAll(filepath.Join(workDir, ent.Name())); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) handleConn(serverCtx context.Context, conn *net.UnixConn) {
	if !s.skipPeerCred {
		if err := VerifyConsolePeerUID(conn, s.expectedUID); err != nil {
			log.Printf("[mooncell-browser] 拒绝非授权 Unix 对端连接: %v", err)
			_ = conn.Close()
			return
		}
	}
	sc := newServerConn(s, conn)
	go sc.writeLoop()
	go func() {
		select {
		case <-serverCtx.Done():
			sc.close()
		case <-sc.done:
		}
	}()
	defer func() {
		sc.close()
		s.closeSessionsForConn(sc)
	}()

	// The first frame must arrive promptly; after a valid handshake the management
	// connection is intentionally long-lived and has no idle read deadline.
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	first := true
	for {
		raw, err := browserproto.ReadLengthPrefixed(conn, browserproto.MaxIPCMessageBytes)
		if err != nil {
			return
		}
		wasFirst := first
		if first {
			first = false
		}
		var env browserproto.IPCEnvelope
		if err := browserproto.DecodeStrictJSON(raw, &env); err != nil {
			sc.sendFinalError("", browserproto.IPCEvent, browserproto.CodeProtocolMismatch, "非法 IPC 消息")
			return
		}
		if wasFirst && env.Kind != browserproto.IPCHello && env.Kind != browserproto.IPCCheck {
			sc.sendFinalError(env.RequestID, env.Kind, browserproto.CodeProtocolMismatch, "首帧必须是 hello/check 握手")
			return
		}
		if env.ProtocolVersion != browserproto.ProtocolVersion {
			sc.sendFinalError(env.RequestID, env.Kind, browserproto.CodeProtocolMismatch, "协议版本不匹配")
			return
		}
		if env.SiteID != s.loaded.Site.Policy.ID || env.PolicyDigest != s.loaded.Site.PolicyDigest {
			sc.sendFinalError(env.RequestID, env.Kind, browserproto.CodePolicyMismatch, "站点标识或策略摘要不匹配")
			return
		}
		if wasFirst {
			_ = conn.SetReadDeadline(time.Time{})
		}
		s.handleIPCMessage(serverCtx, sc, env)
	}
}

func (s *Server) handleIPCMessage(serverCtx context.Context, sc *serverConn, env browserproto.IPCEnvelope) {
	respond := func(payload any) {
		if env.RequestID == "" && env.Kind != browserproto.IPCHello && env.Kind != browserproto.IPCCheck {
			return
		}
		var raw json.RawMessage
		if payload != nil {
			b, err := json.Marshal(payload)
			if err == nil {
				raw = b
			}
		}
		sc.sendResponse(env.RequestID, env.Kind, env.WorkerSessionID, raw)
	}
	respondErr := func(code, msg string) {
		sc.sendError(env.RequestID, env.Kind, code, msg)
	}

	// Keep state-changing CDP calls in receive order. Dialog replies, frame acks
	// and cancellation must remain able to unblock a slow operation.
	serial := func(ctl *sessionController, fn func()) {
		select {
		case ctl.controls <- fn:
		case <-ctl.closeCh:
			respondErr(browserproto.CodeSessionNotFound, "远程浏览器会话已关闭")
		default:
			respondErr(browserproto.CodeRuntimeUnavailable, "会话操作队列已满")
		}
	}
	commandError := func(err error, code string) {
		if errors.Is(err, errStaleEpoch) {
			code = browserproto.CodeStaleEpoch
		}
		respondErr(code, sanitizeWorkerError(err, s.loaded))
	}
	switch env.Kind {
	case browserproto.IPCHello, browserproto.IPCCheck:
		s.mu.Lock()
		active := len(s.sessions)
		browserVer := s.browserVersion
		checkedAt := s.checkedAtUnixMs
		s.mu.Unlock()
		respond(browserproto.HelloPayload{
			ProtocolVersion: browserproto.ProtocolVersion,
			SiteID:          s.loaded.Site.Policy.ID,
			PolicyDigest:    s.loaded.Site.PolicyDigest,
			BrowserVersion:  browserVer,
			CheckedAtUnixMs: checkedAt,
			Capabilities:    s.loaded.Site.Capabilities,
			ActiveSessions:  active,
		})

	case browserproto.IPCOpen:
		var req browserproto.OpenSessionPayload
		if err := browserproto.DecodeStrictJSON(env.Payload, &req); err != nil {
			respondErr(browserproto.CodeInvalidRequest, "open 参数非法")
			return
		}
		if req.WorkerSessionID == "" || req.WorkerSessionID != env.WorkerSessionID {
			respondErr(browserproto.CodeInvalidRequest, "workerSessionId 不一致")
			return
		}
		timeout := req.StartupTimeoutSeconds
		if timeout == 0 {
			timeout = 15
		}
		if timeout < 3 || timeout > 120 {
			respondErr(browserproto.CodeInvalidRequest, "启动超时越界")
			return
		}
		openCtx, cancelOpen := context.WithTimeout(serverCtx, time.Duration(timeout)*time.Second)
		s.mu.Lock()
		if _, duplicate := s.sessions[req.WorkerSessionID]; duplicate {
			s.mu.Unlock()
			cancelOpen()
			respondErr(browserproto.CodeSessionConflict, "workerSessionId 已存在")
			return
		}
		placeholder := &workerSession{
			id:          req.WorkerSessionID,
			traceID:     req.TraceID,
			owner:       sc,
			cancelOpen:  cancelOpen,
			openingDone: make(chan struct{}),
		}
		s.sessions[req.WorkerSessionID] = placeholder
		s.mu.Unlock()

		go func() {
			defer close(placeholder.openingDone)
			defer cancelOpen()
			// Also cancel in-flight startup immediately if the owning management connection drops.
			go func() {
				select {
				case <-sc.done:
					cancelOpen()
				case <-openCtx.Done():
				}
			}()
			ctl, result, err := newSessionController(openCtx, s.loaded, req, sc)

			s.mu.Lock()
			current, stillPresent := s.sessions[req.WorkerSessionID]
			ownerValid := stillPresent && current == placeholder && !placeholder.closing && !sc.isClosed()
			if err == nil && ownerValid {
				current.ctl = ctl
				if s.browserVersion == "" {
					s.browserVersion = ctl.browser.Version
					s.checkedAtUnixMs = time.Now().UnixMilli()
				}
				s.mu.Unlock()
				respond(result)
				return
			}
			placeholder.closing = true
			placeholder.ctl = ctl
			s.mu.Unlock()

			var closeErr error
			var pending *pendingLaunchCleanup
			if errors.As(err, &pending) {
				placeholder.retryCleanup = pending.retry
				closeErr = pending
			} else if ctl != nil {
				closeErr = ctl.Close("会话启动期间连接关闭")
			}
			s.mu.Lock()
			if closeErr != nil {
				placeholder.retryAfter = time.Now().Add(30 * time.Second)
			}
			if closeErr == nil && s.sessions[req.WorkerSessionID] == placeholder {
				delete(s.sessions, req.WorkerSessionID)
			}
			s.mu.Unlock()
			if closeErr != nil {
				log.Printf("[mooncell-browser] 启动回收失败 workerSession=%s: %v", req.WorkerSessionID, closeErr)
			}
			if err != nil {
				respondErr(browserproto.CodeRuntimeUnavailable, sanitizeWorkerError(err, s.loaded))
			} else {
				respondErr(browserproto.CodeSessionNotFound, "会话在启动完成前已关闭")
			}
		}()

	case browserproto.IPCSync:
		ctl := s.controllerForConn(env.WorkerSessionID, sc)
		if ctl == nil {
			respondErr(browserproto.CodeSessionNotFound, "远程浏览器会话不存在")
			return
		}
		respond(ctl.syncResult())

	case browserproto.IPCInput:
		var p browserproto.InputPayload
		if err := browserproto.DecodeStrictJSON(env.Payload, &p); err != nil {
			respondErr(browserproto.CodeInvalidRequest, "input 参数非法")
			return
		}
		if ctl := s.controllerForConn(env.WorkerSessionID, sc); ctl == nil {
			respondErr(browserproto.CodeSessionNotFound, "远程浏览器会话不存在")
		} else if err := ctl.handleInput(p); err != nil {
			commandError(err, browserproto.CodeInvalidRequest)
		} else {
			respond(nil)
		}

	case browserproto.IPCNavigate:
		var p browserproto.NavigatePayload
		if err := browserproto.DecodeStrictJSON(env.Payload, &p); err != nil {
			respondErr(browserproto.CodeInvalidRequest, "navigate 参数非法")
			return
		}
		ctl := s.controllerForConn(env.WorkerSessionID, sc)
		if ctl == nil {
			respondErr(browserproto.CodeSessionNotFound, "远程浏览器会话不存在")
			return
		}
		// Dispatch blocking CDP operations off the mux read loop so JS dialogs or slow tabs
		// cannot head-of-line block IPCDialogResponse or other sessions on the same connection.
		serial(ctl, func() {
			if err := ctl.handleNavigate(p); err != nil {
				commandError(err, browserproto.CodeNavigationDenied)
			} else {
				respond(nil)
			}
		})

	case browserproto.IPCTab:
		var p browserproto.TabControlPayload
		if err := browserproto.DecodeStrictJSON(env.Payload, &p); err != nil {
			respondErr(browserproto.CodeInvalidRequest, "tab 参数非法")
			return
		}
		ctl := s.controllerForConn(env.WorkerSessionID, sc)
		if ctl == nil {
			respondErr(browserproto.CodeSessionNotFound, "远程浏览器会话不存在")
			return
		}
		serial(ctl, func() {
			if err := ctl.handleTab(p); err != nil {
				commandError(err, browserproto.CodeInvalidRequest)
			} else {
				respond(nil)
			}
		})

	case browserproto.IPCResize:
		var p browserproto.ResizePayload
		if err := browserproto.DecodeStrictJSON(env.Payload, &p); err != nil {
			respondErr(browserproto.CodeInvalidRequest, "resize 参数非法")
			return
		}
		ctl := s.controllerForConn(env.WorkerSessionID, sc)
		if ctl == nil {
			respondErr(browserproto.CodeSessionNotFound, "远程浏览器会话不存在")
			return
		}
		serial(ctl, func() {
			if err := ctl.handleResize(p); err != nil {
				commandError(err, browserproto.CodeInvalidRequest)
			} else {
				respond(nil)
			}
		})

	case browserproto.IPCDialogResponse:
		var p browserproto.DialogResponsePayload
		if err := browserproto.DecodeStrictJSON(env.Payload, &p); err != nil {
			respondErr(browserproto.CodeInvalidRequest, "dialogResponse 参数非法")
			return
		}
		ctl := s.controllerForConn(env.WorkerSessionID, sc)
		if ctl == nil {
			respondErr(browserproto.CodeSessionNotFound, "远程浏览器会话不存在")
			return
		}
		go func() {
			if err := ctl.handleDialogResponse(p); err != nil {
				commandError(err, browserproto.CodeInvalidRequest)
			} else {
				respond(nil)
			}
		}()

	case browserproto.IPCFrameAck:
		var p browserproto.FrameAckPayload
		if err := browserproto.DecodeStrictJSON(env.Payload, &p); err != nil {
			respondErr(browserproto.CodeInvalidRequest, "frameAck 参数非法")
			return
		}
		if ctl := s.controllerForConn(env.WorkerSessionID, sc); ctl != nil {
			ctl.handleFrameAck(p)
		}
		respond(nil)

	case browserproto.IPCStreamControl:
		var p browserproto.StreamControlPayload
		if err := browserproto.DecodeStrictJSON(env.Payload, &p); err != nil {
			respondErr(browserproto.CodeInvalidRequest, "streamControl 参数非法")
			return
		}
		ctl := s.controllerForConn(env.WorkerSessionID, sc)
		if ctl == nil {
			respondErr(browserproto.CodeSessionNotFound, "远程浏览器会话不存在")
			return
		}
		serial(ctl, func() {
			ctl.setStreamPaused(p.Paused)
			respond(nil)
		})

	case browserproto.IPCContinue:
		var p browserproto.ContinuePayload
		if err := browserproto.DecodeStrictJSON(env.Payload, &p); err != nil {
			respondErr(browserproto.CodeInvalidRequest, "continue 参数非法")
			return
		}
		if ctl := s.controllerForConn(env.WorkerSessionID, sc); ctl == nil {
			respondErr(browserproto.CodeSessionNotFound, "远程浏览器会话不存在")
		} else if err := ctl.requireCurrentEpoch(p.Epoch); err != nil {
			respondErr(browserproto.CodeStaleEpoch, sanitizeWorkerError(err, s.loaded))
		} else {
			ctl.renewLeaseDefault()
			respond(nil)
		}

	case browserproto.IPCLeaseRenew:
		if ctl := s.controllerForConn(env.WorkerSessionID, sc); ctl == nil {
			respondErr(browserproto.CodeSessionNotFound, "远程浏览器会话不存在")
		} else {
			ctl.renewLeaseDefault()
			respond(nil)
		}

	case browserproto.IPCClose:
		// Only the owning management connection may close a session.
		go func() {
			if err := s.closeSessionForOwner(env.WorkerSessionID, sc); err != nil {
				if errors.Is(err, errSessionOwner) {
					respondErr(browserproto.CodeSessionNotFound, "远程浏览器会话不存在")
					return
				}
				respondErr(browserproto.CodeCleanupPending, "浏览器会话回收未确认")
				return
			}
			respond(nil)
		}()

	case browserproto.IPCCopy:
		var p browserproto.ClipboardCopyPayload
		if err := browserproto.DecodeStrictJSON(env.Payload, &p); err != nil {
			respondErr(browserproto.CodeInvalidRequest, "copy 参数非法")
			return
		}
		ctl := s.controllerForConn(env.WorkerSessionID, sc)
		if ctl == nil {
			respondErr(browserproto.CodeSessionNotFound, "远程浏览器会话不存在")
			return
		}
		go func() {
			if err := ctl.handleClipboardCopy(p); err != nil {
				respondErr(clipboardIPCErrorCode(err), sanitizeWorkerError(err, s.loaded))
			} else {
				respond(nil)
			}
		}()

	case browserproto.IPCPaste:
		var p browserproto.ClipboardPastePayload
		if err := browserproto.DecodeStrictJSON(env.Payload, &p); err != nil {
			respondErr(browserproto.CodeInvalidRequest, "paste 参数非法")
			return
		}
		ctl := s.controllerForConn(env.WorkerSessionID, sc)
		if ctl == nil {
			respondErr(browserproto.CodeSessionNotFound, "远程浏览器会话不存在")
			return
		}
		go func() {
			if err := ctl.handleClipboardPaste(p); err != nil {
				respondErr(clipboardIPCErrorCode(err), sanitizeWorkerError(err, s.loaded))
			} else {
				respond(nil)
			}
		}()

	case browserproto.IPCUploadBind:
		var p browserproto.UploadBindPayload
		if err := browserproto.DecodeStrictJSON(env.Payload, &p); err != nil {
			respondErr(browserproto.CodeInvalidRequest, "uploadBind 参数非法")
			return
		}
		ctl := s.controllerForConn(env.WorkerSessionID, sc)
		if ctl == nil {
			respondErr(browserproto.CodeSessionNotFound, "远程浏览器会话不存在")
			return
		}
		go func() {
			res, err := ctl.handleUploadBind(p)
			if err != nil {
				respondErr(transferIPCErrorCode(err), sanitizeWorkerError(err, s.loaded))
			} else {
				respond(res)
			}
		}()

	case browserproto.IPCTransferChunk:
		var p browserproto.TransferChunkPayload
		if err := browserproto.DecodeStrictJSON(env.Payload, &p); err != nil {
			respondErr(browserproto.CodeInvalidRequest, "transferChunk 参数非法")
			return
		}
		ctl := s.controllerForConn(env.WorkerSessionID, sc)
		if ctl == nil {
			respondErr(browserproto.CodeSessionNotFound, "远程浏览器会话不存在")
			return
		}
		go func() {
			if err := ctl.handleUploadChunk(p); err != nil {
				respondErr(transferIPCErrorCode(err), sanitizeWorkerError(err, s.loaded))
			} else {
				respond(nil)
			}
		}()

	case browserproto.IPCDownloadRead:
		var p browserproto.DownloadReadPayload
		if err := browserproto.DecodeStrictJSON(env.Payload, &p); err != nil {
			respondErr(browserproto.CodeInvalidRequest, "downloadRead 参数非法")
			return
		}
		ctl := s.controllerForConn(env.WorkerSessionID, sc)
		if ctl == nil {
			respondErr(browserproto.CodeSessionNotFound, "远程浏览器会话不存在")
			return
		}
		go func() {
			res, err := ctl.handleDownloadRead(p)
			if err != nil {
				respondErr(transferIPCErrorCode(err), sanitizeWorkerError(err, s.loaded))
			} else {
				respond(res)
			}
		}()

	case browserproto.IPCCancelTransfer:
		var p browserproto.CancelTransferPayload
		if err := browserproto.DecodeStrictJSON(env.Payload, &p); err != nil {
			respondErr(browserproto.CodeInvalidRequest, "cancelTransfer 参数非法")
			return
		}
		ctl := s.controllerForConn(env.WorkerSessionID, sc)
		if ctl == nil {
			respondErr(browserproto.CodeSessionNotFound, "远程浏览器会话不存在")
			return
		}
		go func() {
			if err := ctl.handleCancelTransfer(p); err != nil {
				respondErr(transferIPCErrorCode(err), sanitizeWorkerError(err, s.loaded))
			} else {
				respond(nil)
			}
		}()

	default:
		respondErr(browserproto.CodeInvalidRequest, "未实现或不支持的 IPC 操作类型")
	}
}

func newServerConn(s *Server, conn *net.UnixConn) *serverConn {
	return &serverConn{
		server: s,
		conn:   conn,
		highCh: make(chan ipcWritePacket, 256),
		lowCh:  make(chan ipcWritePacket, 8),
		done:   make(chan struct{}),
	}
}

func (c *serverConn) writeLoop() {
	for {
		select {
		case p := <-c.highCh:
			if !c.writePacket(p) {
				return
			}
			continue
		default:
		}
		select {
		case p := <-c.highCh:
			if !c.writePacket(p) {
				return
			}
		case p := <-c.lowCh:
			if !c.writePacket(p) {
				return
			}
		case <-c.done:
			return
		}
	}
}

func (c *serverConn) writePacket(p ipcWritePacket) bool {
	_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if p.written != nil {
		defer close(p.written)
	}
	if err := browserproto.WriteLengthPrefixed(c.conn, p.body, browserproto.MaxIPCMessageBytes); err != nil {
		c.close()
		return false
	}
	return true
}

func (c *serverConn) enqueue(body []byte, highPriority bool) {
	select {
	case <-c.done:
		return
	default:
	}
	ch := c.lowCh
	if highPriority {
		ch = c.highCh
	}
	select {
	case ch <- ipcWritePacket{body: body}:
	case <-c.done:
	default:
		if !highPriority {
			// Only image frames are droppable (§7.2): never tear down the shared
			// management connection because of transient frame bursts; replace oldest frame.
			select {
			case <-c.lowCh:
			default:
			}
			select {
			case c.lowCh <- ipcWritePacket{body: body}:
			default:
			}
			return
		}
		// A persistently full control queue means the peer is wedged; close fail-closed.
		c.close()
	}
}

func (c *serverConn) close() {
	c.closeOnce.Do(func() {
		close(c.done)
		_ = c.conn.Close()
	})
}

func (c *serverConn) isClosed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

func (c *serverConn) marshalEnvelope(env browserproto.IPCEnvelope) []byte {
	body, err := json.Marshal(env)
	if err != nil {
		return nil
	}
	return body
}

func (c *serverConn) sendResponse(requestID string, kind browserproto.IPCKind, workerSessionID string, payload json.RawMessage) {
	body := c.marshalEnvelope(browserproto.IPCEnvelope{
		ProtocolVersion: browserproto.ProtocolVersion,
		RequestID:       requestID,
		Kind:            kind,
		SiteID:          c.server.loaded.Site.Policy.ID,
		PolicyDigest:    c.server.loaded.Site.PolicyDigest,
		WorkerSessionID: workerSessionID,
		Payload:         payload,
	})
	if body != nil {
		c.enqueue(body, true)
	}
}

func (c *serverConn) sendError(requestID string, kind browserproto.IPCKind, code, msg string) {
	if b := c.errorPacket(requestID, kind, code, msg); b != nil {
		c.enqueue(b, true)
	}
}

func (c *serverConn) sendFinalError(requestID string, kind browserproto.IPCKind, code, msg string) {
	b := c.errorPacket(requestID, kind, code, msg)
	if b == nil {
		return
	}
	written := make(chan struct{})
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case c.highCh <- ipcWritePacket{body: b, written: written}:
	case <-c.done:
		return
	case <-timer.C:
		return
	}
	select {
	case <-written:
	case <-c.done:
	case <-timer.C:
	}
}

func (c *serverConn) errorPacket(requestID string, kind browserproto.IPCKind, code, msg string) []byte {
	if kind == "" {
		kind = browserproto.IPCEvent
	}
	body := c.marshalEnvelope(browserproto.IPCEnvelope{
		ProtocolVersion: browserproto.ProtocolVersion,
		RequestID:       requestID,
		Kind:            kind,
		SiteID:          c.server.loaded.Site.Policy.ID,
		PolicyDigest:    c.server.loaded.Site.PolicyDigest,
		Error: &browserproto.ErrorPayload{
			Code:      code,
			Message:   msg,
			Retryable: false,
		},
	})
	return body
}

// SendSessionEvent implements SessionEventSink for control events.
func (c *serverConn) SendSessionEvent(workerSessionID string, ev browserproto.ServerEvent) {
	payload, err := json.Marshal(ev)
	if err != nil {
		return
	}
	body := c.marshalEnvelope(browserproto.IPCEnvelope{
		ProtocolVersion: browserproto.ProtocolVersion,
		Kind:            browserproto.IPCEvent,
		SiteID:          c.server.loaded.Site.Policy.ID,
		PolicyDigest:    c.server.loaded.Site.PolicyDigest,
		WorkerSessionID: workerSessionID,
		Payload:         payload,
	})
	if body != nil {
		c.enqueue(body, true)
	}
}

// SendSessionFrame implements SessionEventSink for low-priority image frames.
func (c *serverConn) SendSessionFrame(workerSessionID string, frame []byte) {
	if len(frame) == 0 || len(frame) > browserproto.MaxBinaryMessageBytes {
		return
	}
	body := c.marshalEnvelope(browserproto.IPCEnvelope{
		ProtocolVersion: browserproto.ProtocolVersion,
		Kind:            browserproto.IPCFrame,
		SiteID:          c.server.loaded.Site.Policy.ID,
		PolicyDigest:    c.server.loaded.Site.PolicyDigest,
		WorkerSessionID: workerSessionID,
		BinaryFrame:     frame,
	})
	if body != nil {
		c.enqueue(body, false)
	}
}

// SessionEnded removes a session after a browser crash or last-tab close.
func (c *serverConn) SessionEnded(workerSessionID, reason string) {
	go c.server.closeSession(workerSessionID)
}

func (s *Server) controllerForConn(workerSessionID string, owner *serverConn) *sessionController {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess := s.sessions[workerSessionID]; sess != nil && !sess.closing && sess.owner == owner {
		return sess.ctl
	}
	return nil
}

func (s *Server) closeSession(workerSessionID string) {
	if err := s.closeSessionForOwner(workerSessionID, nil); err != nil {
		log.Printf("[mooncell-browser] 会话回收失败 workerSession=%s: %v", workerSessionID, err)
	}
}

var errSessionOwner = errors.New("会话归属不匹配")

func (s *Server) closeSessionForOwner(workerSessionID string, owner *serverConn) error {
	s.mu.Lock()
	sess := s.sessions[workerSessionID]
	if sess == nil {
		s.mu.Unlock()
		return nil
	}
	if owner != nil && sess.owner != owner {
		s.mu.Unlock()
		return errSessionOwner
	}
	sess.closing = true
	sess.retryAfter = time.Time{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.sessions[workerSessionID] == sess {
			sess.retryAfter = time.Now().Add(30 * time.Second)
		}
		s.mu.Unlock()
	}()
	if sess.cancelOpen != nil {
		sess.cancelOpen()
	}
	if sess.openingDone != nil {
		select {
		case <-sess.openingDone:
		case <-time.After(30 * time.Second):
			return errors.New("等待启动中的会话退出超时")
		}
	}

	// Concurrent owner/disconnect/lease closes must observe the same cleanup.
	sess.cleanupMu.Lock()
	defer sess.cleanupMu.Unlock()
	s.mu.Lock()
	current := s.sessions[workerSessionID] == sess
	s.mu.Unlock()
	if !current {
		return nil
	}
	if sess.retryCleanup != nil {
		if err := sess.retryCleanup(); err != nil {
			return err
		}
	} else if sess.ctl != nil {
		if err := sess.ctl.Close("会话关闭"); err != nil {
			sess.retryCleanup = sess.ctl.browser.verifyCleanup
			log.Printf("[mooncell-browser] 会话回收未确认 workerSession=%s: %v", workerSessionID, err)
			return err
		}
	}
	s.mu.Lock()
	delete(s.sessions, workerSessionID)
	s.mu.Unlock()
	return nil
}

func (s *Server) closeSessionsForConn(owner *serverConn) {
	s.mu.Lock()
	ids := make([]string, 0)
	for id, sess := range s.sessions {
		if sess.owner == owner {
			ids = append(ids, id)
		}
	}
	s.mu.Unlock()
	for _, id := range ids {
		s.closeSession(id)
	}
}

func (s *Server) closeExpiredLeases(now time.Time) {
	s.mu.Lock()
	type expiredEntry struct {
		id  string
		ctl *sessionController
	}
	expired := make([]expiredEntry, 0)
	var live []*sessionController
	var retries []string
	for id, sess := range s.sessions {
		if sess.closing {
			if !sess.retryAfter.IsZero() && !now.Before(sess.retryAfter) {
				retries = append(retries, id)
			}
			continue
		}
		if sess.ctl != nil && sess.ctl.leaseExpired(now) {
			expired = append(expired, expiredEntry{id: id, ctl: sess.ctl})
		} else if sess.ctl != nil {
			live = append(live, sess.ctl)
		}
	}
	s.mu.Unlock()
	for _, id := range retries {
		s.closeSession(id)
	}
	for _, ctl := range live {
		if ctl.frameGate != nil {
			ctl.sendFrame(ctl.frameGate.retryExpired(now))
		}
		ctl.expireTransfers(now)
	}
	for _, entry := range expired {
		log.Printf("[mooncell-browser] 租约到期回收会话 %s", entry.id)
		entry.ctl.emitClosed("会话租约已到期")
		s.closeSession(entry.id)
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

var (
	cdpMethodErrorPattern = regexp.MustCompile(`\b(?:Page|Runtime|Input|Target|Fetch|Emulation|Browser|Network|DOM)\.[A-Za-z][A-Za-z0-9]*\b`)
	chromiumFlagPattern   = regexp.MustCompile(`\B--[A-Za-z0-9][A-Za-z0-9-]*(?:=[^\s]+)?`)
	unixPathErrorPattern  = regexp.MustCompile(`(^|[\s\(\["'=：])(/[^\s\)\]'"]+)`)
)

func sanitizeWorkerError(err error, loaded *LoadedConfig) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	// The IPC boundary must not disclose host paths, raw CDP methods, launch flags,
	// page data, cookies, keystrokes, clipboard text, or file contents. Validation errors
	// intentionally retain sanitized origins/numbers needed for user correction.
	if loaded != nil {
		for _, redaction := range []struct{ value, token string }{
			{loaded.Worker.BrowserBin, "<browser-bin>"},
			{loaded.Worker.WorkDir, "<worker-workdir>"},
			{loaded.Site.Policy.Socket, "<control-socket>"},
		} {
			if redaction.value != "" {
				msg = strings.ReplaceAll(msg, redaction.value, redaction.token)
			}
		}
	}
	msg = cdpMethodErrorPattern.ReplaceAllString(msg, "cdp.<redacted-method>")
	msg = chromiumFlagPattern.ReplaceAllString(msg, "<chromium-flag>")
	msg = unixPathErrorPattern.ReplaceAllString(msg, "${1}<redacted-path>")
	if len(msg) > 300 {
		msg = truncateUTF8Bytes(msg, 300) + "…"
	}
	return msg
}
