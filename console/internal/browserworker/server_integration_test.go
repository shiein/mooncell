package browserworker

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"mooncell/console/internal/browserproto"
	"mooncell/console/internal/remotebrowser"
)

func shellQuoteSingle(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func newLiveWorkerServer(t *testing.T, startupDelay string) (*Server, context.CancelFunc, *remotebrowser.CompiledSite, string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("worker server production invariant refuses root; integration test requires non-root user")
	}
	realBin := liveTestBrowserBin(t)
	current, err := user.Current()
	if err != nil {
		t.Fatalf("current user: %v", err)
	}
	homeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><title>mux home</title>mux`)
	}))
	t.Cleanup(homeSrv.Close)

	tmp, err := os.MkdirTemp("/tmp", "mcbtest-")
	if err != nil {
		t.Fatalf("create short test tempdir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	browserBin := realBin
	if startupDelay != "" {
		wrapper := filepath.Join(tmp, "delayed-browser.sh")
		script := "#!/bin/sh\nsleep " + startupDelay + "\nexec " + shellQuoteSingle(realBin) + " \"$@\"\n"
		if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
			t.Fatalf("write delayed browser wrapper: %v", err)
		}
		browserBin = wrapper
	}
	workDir := filepath.Join(tmp, "work")
	if err := os.Mkdir(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(tmp, "control.sock")
	site, err := remotebrowser.CompileSite(remotebrowser.SitePolicy{
		ID:                "oa",
		Name:              "测试站点",
		HomeURL:           homeSrv.URL + "/",
		NavigationOrigins: []string{homeSrv.URL},
		Socket:            sockPath,
		WorkerUser:        current.Username,
	})
	if err != nil {
		t.Fatalf("CompileSite: %v", err)
	}
	loaded := &LoadedConfig{
		Worker: WorkerConfig{
			SiteID:      "oa",
			ConsoleUser: current.Username,
			BrowserBin:  browserBin,
			WorkDir:     workDir,
		},
		Site: site,
	}
	srv, err := NewServer(loaded)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if runtime.GOOS != "linux" {
		srv.skipPeerCred = true
	}
	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-serveDone:
		case <-time.After(3 * time.Second):
			t.Errorf("worker server did not stop")
		}
	})
	waitForCondition(t, 2*time.Second, "worker socket", func() bool {
		_, err := os.Stat(sockPath)
		return err == nil
	})
	return srv, cancel, site, workDir
}

func newNonLinuxTestWorkerClient() *remotebrowser.UnixWorkerClient {
	client := remotebrowser.NewUnixWorkerClient()
	if runtime.GOOS != "linux" {
		client.DisablePeerCredVerificationForNonLinuxTests()
	}
	return client
}

func countSessionWorkDirs(t *testing.T, workDir string) int {
	t.Helper()
	entries, err := os.ReadDir(workDir)
	if err != nil {
		t.Fatalf("read work dir: %v", err)
	}
	count := 0
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), "ws_") {
			count++
		}
	}
	return count
}

func TestWorkerServerMuxOpenDoesNotBlockControlAndEOFReclaimsSession(t *testing.T) {
	_, _, site, workDir := newLiveWorkerServer(t, "0.45")
	client := newNonLinuxTestWorkerClient()

	openReq := browserproto.OpenSessionPayload{
		WorkerSessionID: "ws_mux_integration",
		TraceID:         "trace_mux_integration",
		Viewport:        browserproto.Viewport{Width: 800, Height: 600},
		MaxTabs:         3,
		LeaseTTLSeconds: 60,
	}
	type openResult struct {
		out browserproto.OpenSessionResultPayload
		err error
	}
	openDone := make(chan openResult, 1)
	go func() {
		out, err := client.OpenSession(context.Background(), site, openReq)
		openDone <- openResult{out: out, err: err}
	}()

	// Chromium startup is artificially delayed. A control-plane probe issued while that
	// open is in flight must complete before the open response; otherwise the mux is
	// head-of-line blocked behind process startup.
	time.Sleep(120 * time.Millisecond)
	probeDone := make(chan remotebrowser.SiteStatus, 1)
	go func() {
		probeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		probeDone <- client.ProbeSite(probeCtx, site)
	}()
	select {
	case st := <-probeDone:
		if !st.Connected {
			t.Fatalf("probe during open did not connect: %+v", st)
		}
		select {
		case res := <-openDone:
			t.Fatalf("open completed before probe; ordering inconclusive (err=%v)", res.err)
		default:
		}
	case res := <-openDone:
		t.Fatalf("open completed before concurrent probe; mux ordering failed or inconclusive (err=%v)", res.err)
	case <-time.After(2 * time.Second):
		t.Fatal("probe during open timed out")
	}

	var opened openResult
	select {
	case opened = <-openDone:
	case <-time.After(8 * time.Second):
		t.Fatal("open did not finish")
	}
	if opened.err != nil {
		t.Fatalf("OpenSession: %v", opened.err)
	}
	if len(opened.out.Tabs) != 1 || opened.out.ActiveTabID == "" {
		t.Fatalf("unexpected open result: %+v", opened.out)
	}

	// Closing the management connection without IPCClose must make the Worker reclaim
	// every owned session and its session-private directory (§5.4).
	if err := client.Close(); err != nil {
		t.Fatalf("close management client: %v", err)
	}
	waitForCondition(t, 5*time.Second, "EOF session reclamation", func() bool {
		return countSessionWorkDirs(t, workDir) == 0
	})

	// A later connection must observe zero active sessions rather than re-adopting a stale one.
	client2 := newNonLinuxTestWorkerClient()
	defer client2.Close()
	probeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	st := client2.ProbeSite(probeCtx, site)
	cancel()
	if !st.Connected || st.Sessions != 0 {
		t.Fatalf("unexpected post-EOF probe: %+v", st)
	}
}

func TestWorkerServerCloseDuringStartupWaitsForProcessReclaim(t *testing.T) {
	_, _, site, workDir := newLiveWorkerServer(t, "0.55")
	client := newNonLinuxTestWorkerClient()
	defer client.Close()

	req := browserproto.OpenSessionPayload{
		WorkerSessionID: "ws_startup_close",
		TraceID:         "trace_startup_close",
		Viewport:        browserproto.Viewport{Width: 800, Height: 600},
		MaxTabs:         3,
		LeaseTTLSeconds: 60,
	}
	openDone := make(chan error, 1)
	go func() {
		_, err := client.OpenSession(context.Background(), site, req)
		openDone <- err
	}()
	time.Sleep(150 * time.Millisecond)

	closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	closeErr := client.CloseSession(closeCtx, site, req.WorkerSessionID)
	cancel()
	if closeErr != nil {
		t.Fatalf("CloseSession during startup: %v", closeErr)
	}
	select {
	case err := <-openDone:
		if err == nil {
			t.Fatal("open must not publish a session after close during startup")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("open response missing after startup close")
	}
	if got := countSessionWorkDirs(t, workDir); got != 0 {
		t.Fatalf("startup close returned before session directory reclaim; residual=%d", got)
	}
}

func TestWorkerServerExpiredLeaseReclaimsSession(t *testing.T) {
	srv, _, site, workDir := newLiveWorkerServer(t, "")
	client := newNonLinuxTestWorkerClient()
	defer client.Close()
	req := browserproto.OpenSessionPayload{
		WorkerSessionID: "ws_lease_expiry",
		TraceID:         "trace_lease_expiry",
		Viewport:        browserproto.Viewport{Width: 800, Height: 600},
		MaxTabs:         3,
		LeaseTTLSeconds: 60,
	}
	openCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	_, err := client.OpenSession(openCtx, site, req)
	cancel()
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}

	srv.mu.Lock()
	sess := srv.sessions[req.WorkerSessionID]
	if sess == nil || sess.ctl == nil {
		srv.mu.Unlock()
		t.Fatal("opened session missing from server")
	}
	sess.ctl.mu.Lock()
	sess.ctl.leaseExpiresAt = time.Now().Add(-time.Second)
	sess.ctl.mu.Unlock()
	srv.mu.Unlock()

	waitForCondition(t, 5*time.Second, "lease expiry session reclaim", func() bool {
		return countSessionWorkDirs(t, workDir) == 0
	})
	probeCtx, probeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	st := client.ProbeSite(probeCtx, site)
	probeCancel()
	if !st.Connected || st.Sessions != 0 {
		t.Fatalf("unexpected post-lease-expiry probe: %+v", st)
	}
}

func TestWorkerCleanupFailureRequiresPositiveConfirmation(t *testing.T) {
	// A regular file in place of the directory's parent makes RemoveAll
	// fail deterministically without requiring elevated permissions.
	parent := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(parent, []byte("blocked"), 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	close(done)
	b := &ChromiumInstance{waitCh: done, UserDataDir: filepath.Join(parent, "profile")}
	ctl := &sessionController{browser: b, closeCh: make(chan struct{})}
	owner := &serverConn{}
	srv := &Server{sessions: map[string]*workerSession{"ws_test": {ctl: ctl, owner: owner}}}
	for i := 0; i < 2; i++ {
		if err := srv.closeSessionForOwner("ws_test", owner); err == nil {
			t.Fatal("cleanup failure reported as success")
		}
		if srv.sessions["ws_test"] == nil || srv.controllerForConn("ws_test", owner) != nil {
			t.Fatal("closing session must remain counted and inaccessible")
		}
		if ctl.Close("repeat") == nil {
			t.Fatal("repeat close lost original error")
		}
	}
	if err := os.Remove(parent); err != nil {
		t.Fatal(err)
	}
	srv.closeExpiredLeases(time.Now().Add(time.Minute))
	if len(srv.sessions) != 0 {
		t.Fatal("cleanup was not retried with the owner connected")
	}
}

func TestRejectedHandshakeDeliversPolicyError(t *testing.T) {
	_, _, site, _ := newLiveWorkerServer(t, "")
	client := newNonLinuxTestWorkerClient()
	defer client.Close()
	mismatch := *site
	mismatch.PolicyDigest = "wrong-digest"
	for i := 0; i < 8; i++ {
		st := client.ProbeSite(context.Background(), &mismatch)
		if st.Connected || st.ErrorCode != browserproto.CodePolicyMismatch {
			t.Fatalf("attempt %d: %+v", i, st)
		}
	}
}
