package browserworker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"mooncell/console/internal/browserproto"
)

var safeSessionDirPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,96}$`)

// ChromiumInstance owns exactly one session's Chromium process tree, private CDP
// pipe, and isolated user-data directory (§3.3). It never exposes a TCP debugging port.
type ChromiumInstance struct {
	PID         int
	UserDataDir string
	Version     string

	cmd     *exec.Cmd
	cdp     *PipeCDPClient
	waitCh  chan struct{}
	waitMu  sync.RWMutex
	waitErr error

	closeOnce sync.Once
	closeErr  error
	stderr    *limitedBuffer
}

// limitedBuffer bounds Chromium stderr retained for diagnostics.
type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func newLimitedBuffer(max int) *limitedBuffer {
	return &limitedBuffer{max: max}
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remaining := b.max - b.buf.Len()
	if remaining > 0 {
		if len(p) > remaining {
			b.buf.Write(p[:remaining])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// LaunchChromium starts Chromium with the fixed hardened argument baseline and a
// private --remote-debugging-pipe transported only over child fd 3/4 (§3.3).
//
// File descriptor layout, from Chromium's perspective:
//   - fd 3: read end of cmdPipe (parent writes JSON commands)
//   - fd 4: write end of evtPipe (parent reads JSON responses/events)
//
// os/exec.Cmd.ExtraFiles maps ExtraFiles[0] to fd 3 and ExtraFiles[1] to fd 4.
// All unrelated fds remain close-on-exec, and the child receives only a minimal
// non-secret environment rather than inheriting Console/Worker variables.
func LaunchChromium(ctx context.Context, browserBin, workDir, sessionID string, vp browserproto.Viewport, eventHandler func(CDPEvent)) (*ChromiumInstance, error) {
	browserBin = strings.TrimSpace(browserBin)
	workDir = strings.TrimSpace(workDir)
	if browserBin == "" || !filepath.IsAbs(browserBin) {
		return nil, errors.New("browserBin 必须是绝对路径")
	}
	if workDir == "" || !filepath.IsAbs(workDir) {
		return nil, errors.New("workDir 必须是绝对路径")
	}
	if !safeSessionDirPattern.MatchString(sessionID) {
		return nil, fmt.Errorf("非法会话目录标识 %q", sessionID)
	}
	if err := vp.Validate(); err != nil {
		return nil, err
	}
	info, err := os.Stat(browserBin)
	if err != nil {
		return nil, fmt.Errorf("浏览器可执行文件不可访问: %w", err)
	}
	if info.IsDir() || info.Mode()&0o111 == 0 {
		return nil, errors.New("browserBin 不是可执行文件")
	}
	if st, err := os.Stat(workDir); err != nil || !st.IsDir() {
		if err == nil {
			err = errors.New("不是目录")
		}
		return nil, fmt.Errorf("工作目录不可用: %w", err)
	}

	userDir := filepath.Join(workDir, sessionID)
	// Reject a pre-existing path instead of reusing potentially attacker-controlled state.
	if _, err := os.Lstat(userDir); err == nil {
		return nil, fmt.Errorf("会话用户目录已存在: %s", userDir)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(userDir, "home"), 0o700); err != nil {
		return nil, err
	}
	for _, sub := range []string{"tmp", "xdg-config", "xdg-cache"} {
		if err := os.Mkdir(filepath.Join(userDir, sub), 0o700); err != nil {
			_ = os.RemoveAll(userDir)
			return nil, err
		}
	}
	cleanupOnErr := func() { _ = os.RemoveAll(userDir) }

	cmdChildR, cmdParentW, err := os.Pipe()
	if err != nil {
		cleanupOnErr()
		return nil, err
	}
	evtParentR, evtChildW, err := os.Pipe()
	if err != nil {
		_ = cmdChildR.Close()
		_ = cmdParentW.Close()
		cleanupOnErr()
		return nil, err
	}

	args, err := BuildChromiumArgs(userDir, vp)
	if err != nil {
		_ = cmdChildR.Close()
		_ = cmdParentW.Close()
		_ = evtParentR.Close()
		_ = evtChildW.Close()
		cleanupOnErr()
		return nil, err
	}

	cmd := exec.Command(browserBin, args...)
	cmd.Dir = userDir
	// Minimal deterministic environment. In particular, Console credentials, Agent tokens,
	// HTTP proxy variables, and user shell secrets are never inherited (§2 / §5.2).
	cmd.Env = []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"HOME=" + filepath.Join(userDir, "home"),
		"TMPDIR=" + filepath.Join(userDir, "tmp"),
		"XDG_CONFIG_HOME=" + filepath.Join(userDir, "xdg-config"),
		"XDG_CACHE_HOME=" + filepath.Join(userDir, "xdg-cache"),
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
	}
	cmd.ExtraFiles = []*os.File{cmdChildR, evtChildW}
	stderr := newLimitedBuffer(16 << 10)
	cmd.Stderr = stderr
	ApplyProcessGroup(cmd)

	if err := cmd.Start(); err != nil {
		_ = cmdChildR.Close()
		_ = cmdParentW.Close()
		_ = evtParentR.Close()
		_ = evtChildW.Close()
		cleanupOnErr()
		return nil, fmt.Errorf("启动 Chromium 失败: %w", err)
	}

	// Parent must close the child ends immediately after successful Start so EOF is
	// observed when Chromium exits and so no extra pipe copies leak into later children.
	_ = cmdChildR.Close()
	_ = evtChildW.Close()

	inst := &ChromiumInstance{
		PID:         cmd.Process.Pid,
		UserDataDir: userDir,
		cmd:         cmd,
		waitCh:      make(chan struct{}),
		stderr:      stderr,
	}
	go func() {
		err := cmd.Wait()
		inst.waitMu.Lock()
		inst.waitErr = err
		inst.waitMu.Unlock()
		close(inst.waitCh)
	}()

	cdp := NewPipeCDPClient(cmdParentW, evtParentR, browserproto.MaxCDPPipeMessageBytes, eventHandler)
	inst.cdp = cdp

	versionCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		versionCtx, cancel = context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
	}
	res, err := cdp.Call(versionCtx, "", "Browser.getVersion", nil)
	if err != nil {
		_ = inst.Close(context.Background())
		if trimmed := sanitizeChromiumStderr(stderr.String()); trimmed != "" {
			return nil, fmt.Errorf("Chromium CDP 管道握手失败: %w；stderr=%s", err, trimmed)
		}
		return nil, fmt.Errorf("Chromium CDP 管道握手失败: %w", err)
	}
	var version struct {
		Product string `json:"product"`
	}
	if err := json.Unmarshal(res, &version); err == nil {
		inst.Version = version.Product
	}
	return inst, nil
}

// StderrDiagnostic returns bounded Chromium stderr for local operational diagnostics.
// It must never be surfaced to end users or audit records as page/session content.
func (b *ChromiumInstance) StderrDiagnostic() string {
	if b == nil || b.stderr == nil {
		return ""
	}
	return sanitizeChromiumStderr(b.stderr.String())
}

// CDP returns the private pipe client for this browser instance.
func (b *ChromiumInstance) CDP() *PipeCDPClient {
	if b == nil {
		return nil
	}
	return b.cdp
}

// Done is closed when the browser process exits. It is a broadcast channel:
// multiple watchers may wait simultaneously without consuming each other's result.
func (b *ChromiumInstance) Done() <-chan struct{} {
	return b.waitCh
}

// WaitError returns the process wait result after Done closes.
func (b *ChromiumInstance) WaitError() error {
	b.waitMu.RLock()
	defer b.waitMu.RUnlock()
	return b.waitErr
}

// Close first asks Chromium to exit through Browser.close, then escalates only to
// this session's process group, always calls Wait, verifies descendants are gone,
// and removes only the session-owned user-data directory (§3.3).
func (b *ChromiumInstance) Close(ctx context.Context) error {
	if b == nil {
		return nil
	}
	b.closeOnce.Do(func() {
		b.closeErr = b.closeLocked(ctx)
	})
	return b.closeErr
}

func (b *ChromiumInstance) closeLocked(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var errs []string

	// Graceful CDP shutdown first. Browser.close may race an already-crashed pipe;
	// that is expected and handled by the process-group fallback below.
	if b.cdp != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		_, _ = b.cdp.Call(closeCtx, "", "Browser.close", nil)
		cancel()
	}

	waitTimeout := 2500 * time.Millisecond
	if dl, ok := ctx.Deadline(); ok {
		remain := time.Until(dl)
		if remain < waitTimeout {
			waitTimeout = remain
		}
	}
	if waitTimeout < 300*time.Millisecond {
		waitTimeout = 300 * time.Millisecond
	}

	needForcedWait := false
	select {
	case <-b.waitCh:
	case <-time.After(waitTimeout):
		if err := KillProcessGroup(b.PID); err != nil {
			errs = append(errs, "终止进程组失败: "+err.Error())
		}
		needForcedWait = true
	case <-ctx.Done():
		_ = KillProcessGroup(b.PID)
		errs = append(errs, "关闭 Chromium 被取消: "+ctx.Err().Error())
		needForcedWait = true
	}
	if needForcedWait {
		// Even when the caller's context is cancelled, cmd.Wait must be given a bounded
		// chance to reap the child; otherwise cleanup can race process teardown and leave
		// unreaped children or half-written profile directories (§3.3).
		select {
		case <-b.waitCh:
		case <-time.After(2 * time.Second):
			errs = append(errs, "Chromium 进程 Wait 超时")
		}
	}

	if b.cdp != nil {
		_ = b.cdp.Close()
	}
	if ProcessGroupAlive(b.PID) {
		errs = append(errs, fmt.Sprintf("进程组 %d 仍有后代残留", b.PID))
	}
	if err := os.RemoveAll(b.UserDataDir); err != nil {
		errs = append(errs, "清理会话用户目录失败: "+err.Error())
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "；"))
	}
	return nil
}

// ForceKill terminates the process group immediately. It is used only by runtime
// self-checks and crash-path tests; normal sessions use Close.
func (b *ChromiumInstance) ForceKill() {
	if b != nil && b.PID > 0 {
		_ = KillProcessGroup(b.PID)
	}
}

func sanitizeChromiumStderr(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 240 {
		s = s[:240] + "…"
	}
	return s
}

// ResidualSessionDirs returns session-owned directories left directly under workDir.
// Check artifacts live in check-artifacts/ and are intentionally excluded.
func ResidualSessionDirs(workDir string) ([]string, error) {
	entries, err := os.ReadDir(workDir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		name := ent.Name()
		if strings.HasPrefix(name, "ws_") || strings.HasPrefix(name, "check-probe-") {
			out = append(out, filepath.Join(workDir, name))
		}
	}
	return out, nil
}
