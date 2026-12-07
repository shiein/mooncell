// PTY 与 WebSocket 桥接。
// binary frame = PTY 原始字节（含 ZMODEM）；text frame = 控制 JSON。
package serverops

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"
)

// TerminalWS GET /api/server-resources/{id}/sessions/{sid}/terminal
func (s *Service) TerminalWS(w http.ResponseWriter, r *http.Request) {
	user, _, ok := userFromCtx(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, CodeUnauthorized, "未登录", false)
		return
	}
	loginSessionID, ok := loginSessionFromCtx(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, CodeUnauthorized, "登录会话无效", false)
		return
	}
	resourceID := r.PathValue("id")
	sessionID := r.PathValue("sid")

	if !originOK(r) {
		writeErr(w, http.StatusForbidden, CodeForbidden, "Origin 不允许", false)
		return
	}

	sess := s.sess.GetForLogin(sessionID, user, resourceID, loginSessionID)
	if sess == nil {
		writeErr(w, http.StatusNotFound, CodeSessionClosed, "会话不存在或已结束", false)
		return
	}
	sess.Touch()

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		CompressionMode: websocket.CompressionDisabled,
		// 同源已由 originOK 严格校验，跳过 coder/websocket 的 glob 模式（防 IPv6 方括号被误判为字符类）。
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(maxWSBinaryFrame + 1)
	// WebSocket 已 hijack，不继续依赖 request context；用专用 context 统一中断读写。
	ctx, cancelWS := context.WithCancel(context.Background())
	defer cancelWS()
	// 浏览器传输中断只释放 PTY。远端退出和显式断开会回收 SSH 会话。
	defer func() {
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}()

	client := sess.Client()
	if client == nil {
		_ = writeWSJSON(ctx, conn, map[string]any{"type": "error", "code": CodeSessionClosed, "message": "会话已结束"})
		return
	}

	sshSess, err := client.NewSession()
	if err != nil {
		_ = writeWSJSON(ctx, conn, map[string]any{"type": "error", "code": CodeSSHConnectionFailed, "message": "创建 SSH 会话失败"})
		sess.mu.Lock()
		hasPTY := sess.sshSession != nil
		sess.mu.Unlock()
		if !hasPTY {
			sess.Close()
		}
		return
	}
	sess.mu.Lock()
	if sess.closed.Load() {
		sess.mu.Unlock()
		_ = sshSess.Close()
		_ = writeWSJSON(ctx, conn, map[string]any{"type": "error", "code": CodeSessionClosed, "message": "会话已结束"})
		return
	}
	if sess.sshSession != nil {
		sess.mu.Unlock()
		_ = sshSess.Close()
		_ = writeWSJSON(ctx, conn, map[string]any{"type": "error", "message": "此 SSH 会话已有终端，请从新的工作台连接"})
		return
	}
	sess.sshSession = sshSess
	sess.mu.Unlock()

	// 远端 shell 退出或 WS 结束时的统一清理。
	ptyDone := make(chan struct{})
	var closeOnce sync.Once
	finish := func(closeSession bool) {
		closeOnce.Do(func() {
			close(ptyDone)
			// 远端 exit、撤权、idle/绝对超时都必须立即打断 conn.Read。
			cancelWS()
			if closeSession {
				sess.closeIfTerminal(sshSess)
			} else {
				sess.detachTerminal(sshSess)
			}
		})
	}
	defer finish(false)

	// 完整一点的 termios，减少 bash/readline 在半残模式下的回显错位。
	modes := ssh.TerminalModes{
		ssh.ECHO:          1, // 远端回显；浏览器侧不本地回显
		ssh.ECHOE:         1,
		ssh.ECHOK:         1,
		ssh.ECHONL:        0,
		ssh.ICANON:        1,
		ssh.ISIG:          1,
		ssh.ICRNL:         1,
		ssh.ONLCR:         1,
		ssh.OCRNL:         0,
		ssh.ONOCR:         0,
		ssh.ONLRET:        0,
		ssh.CS8:           1,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}
	cols, rows := sess.InitialCols, sess.InitialRows
	if cols <= 0 {
		cols = 120
	}
	if rows <= 0 {
		rows = 36
	}
	if err := sshSess.RequestPty("xterm-256color", rows, cols, modes); err != nil {
		_ = writeWSJSON(ctx, conn, map[string]any{"type": "error", "code": CodeSSHConnectionFailed, "message": "申请 PTY 失败"})
		return
	}

	stdout, err := sshSess.StdoutPipe()
	if err != nil {
		_ = writeWSJSON(ctx, conn, map[string]any{"type": "error", "code": CodeSSHConnectionFailed, "message": "打开终端输出失败"})
		return
	}
	stderr, err := sshSess.StderrPipe()
	if err != nil {
		_ = writeWSJSON(ctx, conn, map[string]any{"type": "error", "code": CodeSSHConnectionFailed, "message": "打开终端错误流失败"})
		return
	}
	stdin, err := sshSess.StdinPipe()
	if err != nil {
		_ = writeWSJSON(ctx, conn, map[string]any{"type": "error", "code": CodeSSHConnectionFailed, "message": "打开终端输入失败"})
		return
	}
	if err := sshSess.Shell(); err != nil {
		_ = writeWSJSON(ctx, conn, map[string]any{"type": "error", "code": CodeSSHConnectionFailed, "message": "启动 Shell 失败"})
		return
	}

	_ = writeWSJSON(ctx, conn, map[string]any{"type": "ready"})

	// 有界输出队列：队列满时暂停读取 SSH 输出，把背压传回远端。
	// PTY 也承载 ZMODEM，禁止丢弃或插入任何字节。
	type chunk struct{ b []byte }
	outCh := make(chan chunk, maxPTYOutputQueue/(32*1024))

	var pumps sync.WaitGroup
	pump := func(rd io.Reader) {
		defer pumps.Done()
		buf := make([]byte, 32*1024)
		for {
			n, err := rd.Read(buf)
			if n > 0 {
				cp := make([]byte, n)
				copy(cp, buf[:n])
				select {
				case outCh <- chunk{cp}:
				case <-ctx.Done():
					return
				case <-sess.ctx.Done():
					return
				case <-ptyDone:
					return
				}
			}
			if err != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-sess.ctx.Done():
				return
			case <-ptyDone:
				return
			default:
			}
		}
	}
	pumps.Add(2)
	go pump(stdout)
	go pump(stderr)
	go func() {
		pumps.Wait()
		close(outCh)
	}()

	// 写串行保护：控制帧与终端二进制共用 writeMu。
	var writeMu sync.Mutex
	writeBin := func(data []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return conn.Write(wctx, websocket.MessageBinary, data)
	}
	writeTxt := func(v any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return writeWSJSONLocked(ctx, conn, v)
	}
	go func() {
		_ = sshSess.Wait()
		if ctx.Err() == nil && writeMu.TryLock() {
			_ = writeWSJSONLocked(ctx, conn, map[string]any{"type": "exit", "code": 0})
			writeMu.Unlock()
		}
		finish(true)
	}()
	// 登录态校验独立于两个传输通道的保活。
	go func() {
		t := time.NewTicker(25 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-sess.ctx.Done():
				return
			case <-ptyDone:
				return
			case <-t.C:
				if s.valid != nil && !s.valid(loginSessionID) {
					if writeMu.TryLock() {
						wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
						_ = writeWSJSONLocked(wctx, conn, map[string]any{"type": "error", "code": CodeMooncellSessionExp, "message": "登录已过期"})
						cancel()
						writeMu.Unlock()
					}
					finish(true)
					return
				}
			}
		}
	}()
	if sess.KeepAlive {
		go func() {
			t := time.NewTicker(25 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-sess.ctx.Done():
					return
				case <-ptyDone:
					return
				case <-t.C:
					// 已有写入时，终端数据本身就能保活代理。空闲时发送单向控制帧，
					// 不等待 Pong，也不使用会关闭连接的短写入期限。
					if !writeMu.TryLock() {
						continue
					}
					wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
					err := conn.Write(wctx, websocket.MessageText, []byte(`{"type":"heartbeat"}`))
					cancel()
					writeMu.Unlock()
					if err != nil {
						finish(false)
						return
					}
				}
			}
		}()
	}
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		missed := 0
		for {
			select {
			case <-ctx.Done():
				return
			case <-sess.ctx.Done():
				return
			case <-ptyDone:
				return
			case <-t.C:
				kaCh := make(chan error, 1)
				go func() {
					_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
					kaCh <- err
				}()
				var err error
				timer := time.NewTimer(15 * time.Second)
				select {
				case err = <-kaCh:
					timer.Stop()
				case <-timer.C:
					err = context.DeadlineExceeded
				case <-ctx.Done():
					timer.Stop()
					return
				case <-sess.ctx.Done():
					timer.Stop()
					return
				case <-ptyDone:
					timer.Stop()
					return
				}
				if err != nil {
					missed++
					if missed >= defaultKeepaliveMissed {
						finish(true)
						return
					}
				} else {
					missed = 0
				}
			}
		}
	}()

	// 键入路径上的 Mooncell 登录续期：SQL 节流已有，但仍走 DB；额外 30s 内存节流避免每键一次 Exec。
	var lastMCTouch atomic.Int64
	touchActivity := func(forceMC bool) {
		sess.Touch()
		if s.touch == nil {
			return
		}
		now := time.Now().Unix()
		if !forceMC && now-lastMCTouch.Load() < 30 {
			return
		}
		lastMCTouch.Store(now)
		s.touch(loginSessionID)
	}

	go func() {
		// 非阻塞合并：有积压时拼帧，无积压立即写出 —— 不引入定时等待，避免拖慢键入回显。
		const coalesceMax = 8 * 1024
		buf := make([]byte, 0, coalesceMax)
		for {
			select {
			case <-ctx.Done():
				return
			case <-sess.ctx.Done():
				return
			case <-ptyDone:
				return
			case c, ok := <-outCh:
				if !ok {
					return
				}
				buf = append(buf[:0], c.b...)
			drain:
				for len(buf) < coalesceMax {
					select {
					case more, ok2 := <-outCh:
						if !ok2 {
							if err := writeBin(buf); err != nil {
								finish(false)
								return
							}
							return
						}
						buf = append(buf, more.b...)
					default:
						break drain
					}
				}
				if err := writeBin(buf); err != nil {
					finish(false)
					return
				}
			}
		}
	}()

	// 读循环：用户输入 / 控制消息
readLoop:
	for {
		msgType, data, err := conn.Read(ctx)
		if err != nil {
			break
		}
		select {
		case <-ptyDone:
			break readLoop
		default:
		}
		if msgType == websocket.MessageBinary {
			if len(data) > maxWSBinaryFrame {
				_ = writeTxt(map[string]any{"type": "error", "code": CodeBadRequest, "message": "单帧过大"})
				break
			}
			if _, err := stdin.Write(data); err != nil {
				break
			}
			// 键入：只更新会话 idle 原子；Mooncell 登录续期 30s 节流
			touchActivity(false)
			continue
		}
		var ctrl struct {
			Type string `json:"type"`
			Cols int    `json:"cols"`
			Rows int    `json:"rows"`
		}
		if err := json.Unmarshal(data, &ctrl); err != nil {
			continue
		}
		switch ctrl.Type {
		case "resize":
			if ctrl.Cols > 0 && ctrl.Rows > 0 {
				cols, rows := ctrl.Cols, ctrl.Rows
				if cols > 1000 {
					cols = 1000
				}
				if rows > 500 {
					rows = 500
				}
				_ = sshSess.WindowChange(rows, cols)
				touchActivity(false)
			}
		case "ping":
			_ = writeTxt(map[string]any{"type": "pong"})
		case "close":
			_ = writeTxt(map[string]any{"type": "exit", "code": 0})
			finish(true)
			return
		}
	}

	log.Printf("[serverops] terminal closed user=%s resource=%s", user, resourceID)
}

func writeWSJSON(ctx context.Context, conn *websocket.Conn, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return conn.Write(wctx, websocket.MessageText, b)
}

func writeWSJSONLocked(ctx context.Context, conn *websocket.Conn, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return conn.Write(wctx, websocket.MessageText, b)
}
