package browserworker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"mooncell/console/internal/browserproto"
	"mooncell/console/internal/remotebrowser"
)

func TestSanitizeUploadAndDownloadFilenames(t *testing.T) {
	got, err := sanitizeUploadFilename("审批单-2026年Q1.pdf")
	if err != nil || got != "审批单-2026年Q1.pdf" {
		t.Fatalf("valid Chinese upload filename rejected: got=%q err=%v", got, err)
	}
	for _, bad := range []string{"", " ", ".", "..", "../etc/passwd", "a/b.txt", `a\b.txt`, "foo\x00bar.txt", "line\nbreak.txt"} {
		if _, err := sanitizeUploadFilename(bad); err == nil {
			t.Fatalf("expected invalid upload filename %q to be rejected", bad)
		}
	}

	if dl := sanitizeDownloadFilename(`C:\fakepath\审批回执-测试.bin`); dl != "审批回执-测试.bin" {
		t.Fatalf("unexpected sanitized download filename: %q", dl)
	}
	if dl := sanitizeDownloadFilename("../../.."); dl != "download.bin" {
		t.Fatalf("expected fallback download.bin for traversal, got %q", dl)
	}
}

func TestSessionControllerLiveUploadAndDownload(t *testing.T) {
	bin := liveTestBrowserBin(t)
	_ = bin

	downloadBytes := make([]byte, (65<<20)+17)
	for i := range downloadBytes {
		downloadBytes[i] = byte((i*31 + 17) & 0xff)
	}
	dlSum := sha256.Sum256(downloadBytes)
	wantDLHash := hex.EncodeToString(dlSum[:])

	var uploadMu sync.Mutex
	var gotUploadName string
	var gotUploadHash string
	var gotUploadSize int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/upload-report":
			body, _ := io.ReadAll(r.Body)
			var payload struct {
				Name   string `json:"name"`
				SHA256 string `json:"sha256"`
				Size   int    `json:"size"`
			}
			if err := json.Unmarshal(body, &payload); err == nil {
				uploadMu.Lock()
				gotUploadName = payload.Name
				gotUploadHash = payload.SHA256
				gotUploadSize = payload.Size
				uploadMu.Unlock()
			}
			w.WriteHeader(http.StatusOK)
		case "/dl":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", `attachment; filename="report.bin"; filename*=UTF-8''%E5%AE%A1%E6%89%B9%E5%9B%9E%E6%89%A7-%E6%B5%8B%E8%AF%95.bin`)
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(downloadBytes)))
			_, _ = w.Write(downloadBytes)
		case "/dl-oversize":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", `attachment; filename="too-big.bin"`)
			big := make([]byte, 1280*1024) // 1.25 MiB > 1 MiB cap
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(big)))
			_, _ = w.Write(big)
		case "/dl-slow":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", `attachment; filename="slow.bin"`)
			flusher, _ := w.(http.Flusher)
			chunk := make([]byte, 32*1024)
			for i := 0; i < 20; i++ {
				if _, err := w.Write(chunk); err != nil {
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
				select {
				case <-r.Context().Done():
					return
				case <-time.After(120 * time.Millisecond):
				}
			}
		case "/other":
			fmt.Fprint(w, `<!doctype html><title>Other</title><h1>other</h1>`)
		default:
			fmt.Fprint(w, `<!doctype html><html><head><meta charset="utf-8"><title>传输测试</title></head>
<body style="margin:0">
<input id="f" type="file" style="position:fixed;left:10px;top:10px;width:240px;height:40px">
<a id="dl" href="/dl" style="position:fixed;left:10px;top:70px;width:160px;height:36px;display:block;background:#eef">下载正常</a>
<a id="dlBig" href="/dl-oversize" style="position:fixed;left:10px;top:120px;width:160px;height:36px;display:block;background:#fee">下载超限</a>
<a id="dlSlow" href="/dl-slow" style="position:fixed;left:10px;top:170px;width:160px;height:36px;display:block;background:#efe">下载慢速</a>
<script>
document.getElementById('f').addEventListener('change', async (e) => {
  const file = e.target.files && e.target.files[0];
  if (!file) return;
  const buf = await file.arrayBuffer();
  const digest = await crypto.subtle.digest('SHA-256', buf);
  const hex = Array.from(new Uint8Array(digest)).map(b => b.toString(16).padStart(2, '0')).join('');
  await fetch('/upload-report', {
    method: 'POST',
    headers: {'content-type': 'application/json'},
    body: JSON.stringify({ name: file.name, size: file.size, sha256: hex })
  });
});
</script></body></html>`)
		}
	}))
	defer srv.Close()

	// 1. Enabled site (max_file_mib = 1): upload + download + oversize + cancel + navigation invalidation.
	sink := &liveSessionSink{}
	tmp, err := os.MkdirTemp("/tmp", "mcb-xfer-live-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	workDir := filepath.Join(tmp, "work")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	site, err := remotebrowser.CompileSite(remotebrowser.SitePolicy{
		ID:                "oa",
		Name:              "文件传输测试站",
		HomeURL:           srv.URL + "/",
		NavigationOrigins: []string{srv.URL},
		Socket:            filepath.Join(tmp, "oa.sock"),
		WorkerUser:        "nobody",
		AllowUpload:       true,
		AllowDownload:     true,
		MaxFileMiB:        1,
	})
	if err != nil {
		t.Fatal(err)
	}
	loaded := &LoadedConfig{
		Worker: WorkerConfig{SiteID: "oa", ConsoleUser: "nobody", SitesFile: "/tmp/sites.toml", BrowserBin: liveTestBrowserBin(t), WorkDir: workDir},
		Site:   site,
	}
	openCtx, cancelOpen := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancelOpen()
	ctl, initial, err := newSessionController(openCtx, loaded, browserproto.OpenSessionPayload{
		WorkerSessionID: "ws_xfer_live",
		TraceID:         "tr_xfer_live",
		Viewport:        browserproto.Viewport{Width: 900, Height: 640, DeviceScaleFactor: 1},
		MaxTabs:         3,
		LeaseTTLSeconds: 120,
	}, sink)
	if err != nil {
		t.Fatalf("newSessionController: %v", err)
	}
	defer func() { _ = ctl.Close("done") }()

	waitForCondition(t, 4*time.Second, "initial transfer page load", func() bool {
		out := ctl.syncResult()
		return len(out.Tabs) == 1 && !out.Tabs[0].Loading
	})

	click := func(x, y float64) {
		t.Helper()
		ep := ctl.frameGate.Epoch()
		for _, act := range []string{"down", "up"} {
			btns := 0
			if act == "down" {
				btns = 1
			}
			if err := ctl.handleInput(browserproto.InputPayload{
				InputType: "pointer", TabID: initial.ActiveTabID, Epoch: ep, Action: act,
				X: x, Y: y, Button: 0, Buttons: btns, ClickCount: 1,
			}); err != nil {
				t.Fatalf("click(%v,%v): %v", x, y, err)
			}
		}
	}

	// Click <input type="file"> -> expect EvtFileChooser.
	click(40, 25)
	var chooser *browserproto.FileChooserInfo
	waitForCondition(t, 4*time.Second, "fileChooser event", func() bool {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		for i := len(sink.events) - 1; i >= 0; i-- {
			if sink.events[i].Type == browserproto.EvtFileChooser && sink.events[i].FileChooser != nil {
				chooser = sink.events[i].FileChooser
				return true
			}
		}
		return false
	})

	uploadData := downloadBytes
	upSum := sha256.Sum256(uploadData)
	wantUpHash := hex.EncodeToString(upSum[:])

	bindRes, err := ctl.handleUploadBind(browserproto.UploadBindPayload{
		ChooserID: chooser.ChooserID,
		TabID:     chooser.TabID,
		Epoch:     chooser.Epoch,
		Filename:  "审批附件-甲子.txt",
		Size:      int64(len(uploadData)),
	})
	if err != nil {
		t.Fatalf("handleUploadBind: %v", err)
	}
	// Re-using one-time chooserId must fail.
	if _, err := ctl.handleUploadBind(browserproto.UploadBindPayload{
		ChooserID: chooser.ChooserID, TabID: chooser.TabID, Epoch: chooser.Epoch, Filename: "dup.txt",
	}); err == nil {
		t.Fatal("reused chooserId must be rejected")
	}

	const chunkSz = 256 * 1024
	var seq uint64
	for off := 0; off < len(uploadData); off += chunkSz {
		end := off + chunkSz
		final := false
		if end >= len(uploadData) {
			end = len(uploadData)
			final = true
		}
		if err := ctl.handleUploadChunk(browserproto.TransferChunkPayload{
			TransferID: bindRes.TransferID,
			Seq:        seq,
			Data:       uploadData[off:end],
			Final:      final,
		}); err != nil {
			t.Fatalf("handleUploadChunk seq=%d: %v", seq, err)
		}
		seq++
	}

	waitForCondition(t, 15*time.Second, "remote page received uploaded file with exact hash", func() bool {
		uploadMu.Lock()
		defer uploadMu.Unlock()
		return gotUploadHash != ""
	})
	uploadMu.Lock()
	if gotUploadName != "审批附件-甲子.txt" || gotUploadSize != len(uploadData) || gotUploadHash != wantUpHash {
		t.Fatalf("uploaded file mismatch: name=%q size=%d/%d hash=%s/%s", gotUploadName, gotUploadSize, len(uploadData), gotUploadHash, wantUpHash)
	}
	uploadMu.Unlock()

	// Normal download -> EvtTransfer(stage="ready") -> stream read -> exact SHA-256 + Chinese filename.
	click(40, 85)
	var readyDL *browserproto.TransferInfo
	waitForCondition(t, 5*time.Second, "download ready event", func() bool {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		for i := len(sink.events) - 1; i >= 0; i-- {
			ev := sink.events[i]
			if ev.Type == browserproto.EvtTransfer && ev.Transfer != nil && ev.Transfer.Direction == "download" && ev.Transfer.Stage == "ready" {
				readyDL = ev.Transfer
				return true
			}
		}
		return false
	})
	if readyDL.Filename != "审批回执-测试.bin" {
		t.Fatalf("unexpected download filename: %q", readyDL.Filename)
	}
	gotDL := sha256.New()
	var off int64
	for {
		ch, err := ctl.handleDownloadRead(browserproto.DownloadReadPayload{
			TransferID: readyDL.TransferID, Offset: off, MaxBytes: 256 * 1024,
		})
		if err != nil {
			t.Fatalf("handleDownloadRead offset=%d: %v", off, err)
		}
		gotDL.Write(ch.Data)
		off += int64(len(ch.Data))
		if ch.Final {
			break
		}
	}
	gotDLSum := gotDL.Sum(nil)
	if hex.EncodeToString(gotDLSum[:]) != wantDLHash {
		t.Fatalf("download hash mismatch: got=%x want=%s", gotDLSum, wantDLHash)
	}

	// A second ready file can coexist with more than 64 MiB already staged.
	click(40, 135)
	waitForCondition(t, 5*time.Second, "second download ready", func() bool {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		for i := len(sink.events) - 1; i >= 0; i-- {
			ev := sink.events[i]
			if ev.Type == browserproto.EvtTransfer && ev.Transfer != nil && ev.Transfer.Direction == "download" && ev.Transfer.Stage == "ready" && ev.Transfer.Filename == "too-big.bin" {
				return true
			}
		}
		return false
	})

	// Slow download -> cancel mid-flight -> stage="cancelled" and unreadable.
	click(40, 185)
	var slowID string
	waitForCondition(t, 4*time.Second, "slow download started", func() bool {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		for i := len(sink.events) - 1; i >= 0; i-- {
			ev := sink.events[i]
			if ev.Type == browserproto.EvtTransfer && ev.Transfer != nil && ev.Transfer.Direction == "download" && ev.Transfer.Stage == "downloading" && ev.Transfer.Filename == "slow.bin" {
				slowID = ev.Transfer.TransferID
				return true
			}
		}
		return false
	})
	if err := ctl.handleCancelTransfer(browserproto.CancelTransferPayload{TransferID: slowID}); err != nil {
		t.Fatalf("handleCancelTransfer: %v", err)
	}
	if _, err := ctl.handleDownloadRead(browserproto.DownloadReadPayload{TransferID: slowID}); err == nil {
		t.Fatal("cancelled download must not be readable")
	}

	if got := ctl.syncResult().Transfers; len(got) != 4 {
		t.Fatalf("missing restorable transfer: %+v", got)
	}
	ctl.transferMu.Lock()
	dir := ctl.transfers[bindRes.TransferID].stagingDir
	ctl.transferMu.Unlock()
	ctl.invalidateTabTransfers(initial.ActiveTabID, false)
	if _, err := os.Stat(dir); err != nil {
		t.Fatal("same document lost its file", err)
	}
	// Open chooser, then navigate away -> chooser must be invalidated.
	prevChoosers := 0
	sink.mu.Lock()
	for _, ev := range sink.events {
		if ev.Type == browserproto.EvtFileChooser {
			prevChoosers++
		}
	}
	sink.mu.Unlock()
	click(40, 25)
	var navChooser *browserproto.FileChooserInfo
	waitForCondition(t, 4*time.Second, "second fileChooser event", func() bool {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		seen := 0
		for _, ev := range sink.events {
			if ev.Type == browserproto.EvtFileChooser && ev.FileChooser != nil {
				seen++
				navChooser = ev.FileChooser
			}
		}
		return seen > prevChoosers
	})
	if err := ctl.handleNavigate(browserproto.NavigatePayload{TabID: initial.ActiveTabID, Epoch: ctl.frameGate.Epoch(), Action: "go", URL: srv.URL + "/other"}); err != nil {
		t.Fatalf("navigate away: %v", err)
	}
	waitForCondition(t, 4*time.Second, "other page loaded", func() bool {
		out := ctl.syncResult()
		return len(out.Tabs) == 1 && strings.HasSuffix(out.Tabs[0].DisplayURL, "/other")
	})
	if _, err := ctl.handleUploadBind(browserproto.UploadBindPayload{
		ChooserID: navChooser.ChooserID, TabID: navChooser.TabID, Epoch: navChooser.Epoch, Filename: "stale.txt",
	}); err == nil {
		t.Fatal("chooser invalidated by navigation must be rejected")
	}

	waitForCondition(t, 3*time.Second, "upload removed after document change", func() bool {
		_, err := os.Stat(dir)
		return os.IsNotExist(err)
	})
	ctl.expireTransfers(time.Now().Add(downloadReadyTTL + time.Minute))
	stages := map[string]int{}
	for _, tr := range ctl.syncResult().Transfers {
		stages[tr.Stage]++
	}
	if stages["expired"] != 2 || stages["cancelled"] != 1 || stages["delivered"] != 1 || stages["ready"] != 0 {
		t.Fatalf("wrong terminal metadata: %+v", stages)
	}
	if _, err := ctl.handleDownloadRead(browserproto.DownloadReadPayload{TransferID: readyDL.TransferID}); err == nil {
		t.Fatal("expired download readable")
	}

	// 2. Disabled site: clicking <input type="file"> must NOT emit EvtFileChooser (only deny notice).
	disabledSink := &liveSessionSink{}
	disabledSite, err := remotebrowser.CompileSite(remotebrowser.SitePolicy{
		ID:                "oa",
		Name:              "禁用传输站",
		HomeURL:           srv.URL + "/",
		NavigationOrigins: []string{srv.URL},
		Socket:            filepath.Join(tmp, "oa-dis.sock"),
		WorkerUser:        "nobody",
		AllowUpload:       false,
		AllowDownload:     false,
		MaxFileMiB:        1,
	})
	if err != nil {
		t.Fatal(err)
	}
	disLoaded := &LoadedConfig{
		Worker: WorkerConfig{SiteID: "oa", ConsoleUser: "nobody", SitesFile: "/tmp/sites.toml", BrowserBin: liveTestBrowserBin(t), WorkDir: workDir},
		Site:   disabledSite,
	}
	disCtx, cancelDis := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancelDis()
	disCtl, disInit, err := newSessionController(disCtx, disLoaded, browserproto.OpenSessionPayload{
		WorkerSessionID: "ws_xfer_dis",
		TraceID:         "tr_xfer_dis",
		Viewport:        browserproto.Viewport{Width: 900, Height: 640, DeviceScaleFactor: 1},
		MaxTabs:         3,
		LeaseTTLSeconds: 120,
	}, disabledSink)
	if err != nil {
		t.Fatalf("disabled newSessionController: %v", err)
	}
	defer func() { _ = disCtl.Close("done") }()
	waitForCondition(t, 4*time.Second, "disabled page load", func() bool {
		out := disCtl.syncResult()
		return len(out.Tabs) == 1 && !out.Tabs[0].Loading
	})
	ep := disCtl.frameGate.Epoch()
	for _, act := range []string{"down", "up"} {
		btns := 0
		if act == "down" {
			btns = 1
		}
		_ = disCtl.handleInput(browserproto.InputPayload{
			InputType: "pointer", TabID: disInit.ActiveTabID, Epoch: ep, Action: act,
			X: 40, Y: 25, Button: 0, Buttons: btns, ClickCount: 1,
		})
	}
	waitForCondition(t, 3*time.Second, "disabled upload deny notice", func() bool {
		return disabledSink.noticeCount() > 0
	})
	disabledSink.mu.Lock()
	for _, ev := range disabledSink.events {
		if ev.Type == browserproto.EvtFileChooser {
			disabledSink.mu.Unlock()
			t.Fatal("disabled upload site emitted EvtFileChooser")
		}
	}
	disabledSink.mu.Unlock()
}

func TestTransferExpirationAndDocumentScope(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	c := &sessionController{
		site:        &remotebrowser.CompiledSite{Capabilities: browserproto.Capabilities{AllowDownload: true}},
		downloadDir: dir, transfers: make(map[string]*workerTransfer), downloadsByGUID: make(map[string]*workerTransfer),
		pendingChooser: &pendingFileChooser{expiresAt: now},
	}
	for _, id := range []string{"old", "active"} {
		tr := &workerTransfer{id: id, direction: "download", stage: "ready", diskPath: filepath.Join(dir, id), guid: id, bytesTotal: 4, expiresAt: now.Add(time.Minute)}
		if err := os.WriteFile(tr.diskPath, []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
		c.transfers[id] = tr
		c.downloadsByGUID[id] = tr
	}
	if _, err := c.handleDownloadRead(browserproto.DownloadReadPayload{TransferID: "active", MaxBytes: 1}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"main", "child", "stalled"} {
		stage := filepath.Join(dir, id)
		if err := os.Mkdir(stage, 0700); err != nil {
			t.Fatal(err)
		}
		tr := &workerTransfer{id: id, direction: "upload", stage: "delivered", tabID: "t1", frameID: id, stagingDir: stage}
		c.transfers[id] = tr
		if id == "stalled" {
			c.activeTransferID = id
			tr.stage = "uploading"
			tr.expiresAt = now
			f, err := os.Create(filepath.Join(stage, "partial"))
			if err != nil {
				t.Fatal(err)
			}
			tr.file = f
		}
	}
	c.invalidateFrameTransfers("t1", "child", true)
	c.expireTransfers(now.Add(2 * time.Minute))
	for _, id := range []string{"old", "child", "stalled"} {
		if _, err := os.Stat(filepath.Join(dir, id)); !os.IsNotExist(err) || c.transfers[id] != nil {
			t.Fatalf("leftover %s: %v", id, err)
		}
	}
	if c.pendingChooser != nil || c.activeTransferID != "" || len(c.downloadsByGUID) != 1 || len(c.transfers) != 2 {
		t.Fatal("stale transfer state")
	}
	for _, id := range []string{"main", "active"} {
		if _, err := os.Stat(filepath.Join(dir, id)); err != nil {
			t.Fatal(err)
		}
	}
	for _, cause := range []error{syscall.ENOSPC, syscall.EDQUOT} {
		if transferIPCErrorCode(&os.PathError{Op: "write", Err: cause}) != browserproto.CodeStorageFull {
			t.Fatal("missing disk error")
		}
	}
}

func TestDeliveryAndLateDownloadCleanup(t *testing.T) {
	if name, err := sanitizeUploadFilename("审批...终版.docx"); err != nil || name != "审批...终版.docx" {
		t.Fatal(name, err)
	}
	dir := t.TempDir()
	stage := filepath.Join(dir, "upload")
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	tr := &workerTransfer{id: "up", stage: "delivering", direction: "upload", tabID: "t1", stagingDir: stage}
	c := &sessionController{activeTransferID: "up", transfers: map[string]*workerTransfer{"up": tr}, downloadDir: dir}
	if err := c.handleCancelTransfer(browserproto.CancelTransferPayload{TransferID: "up"}); err != nil {
		t.Fatal(err)
	}
	c.invalidateTabTransfers("t1", true)
	if _, err := os.Stat(stage); err != nil || tr.stage != "delivering" || !tr.documentGone {
		t.Fatalf("delivery file removed early: %v %+v", err, tr)
	}
	c.failOrCancelUploadAfterClose("up", "cancelled", "document changed")
	c.failOrCancelUploadAfterClose("up", "failed", "late")
	if tr.stage != "cancelled" {
		t.Fatal("terminal state overwritten")
	}
	for _, stage := range []string{"unknown", "cancelled", "ready"} {
		path := filepath.Join(dir, stage)
		if err := os.WriteFile(path, []byte("OK"), 0600); err != nil {
			t.Fatal(err)
		}
		if stage != "unknown" {
			c.downloadsByGUID = map[string]*workerTransfer{stage: {stage: stage, diskPath: path}}
		}
		c.handleDownloadProgress(CDPEvent{Params: json.RawMessage(fmt.Sprintf(`{"guid":"%s","state":"completed"}`, stage))})
		if _, err := os.Stat(path); (err == nil) != (stage == "ready") {
			t.Errorf("late completion: %s stat=%v", stage, err)
		}
	}
}
