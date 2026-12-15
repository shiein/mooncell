package remotebrowser

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"mooncell/console/internal/browserproto"
)

type transferFakeWorker struct {
	mu            sync.Mutex
	uploadBound   bool
	uploadData    []byte
	uploadName    string
	uploadFinal   bool
	cancelledIDs  []string
	downloadData  []byte
	downloadName  string
	downloadReady bool
}

func (f *transferFakeWorker) ProbeSite(_ context.Context, site *CompiledSite) SiteStatus {
	return SiteStatus{SiteID: site.Policy.ID, Connected: true, Capabilities: site.Capabilities}
}
func (f *transferFakeWorker) OpenSession(_ context.Context, _ *CompiledSite, _ browserproto.OpenSessionPayload) (browserproto.OpenSessionResultPayload, error) {
	return browserproto.OpenSessionResultPayload{Epoch: 1, ActiveTabID: "t1"}, nil
}
func (f *transferFakeWorker) SyncSession(_ context.Context, _ *CompiledSite, _ string) (browserproto.OpenSessionResultPayload, error) {
	return browserproto.OpenSessionResultPayload{Epoch: 1, ActiveTabID: "t1"}, nil
}
func (f *transferFakeWorker) CloseSession(_ context.Context, _ *CompiledSite, _ string) error { return nil }
func (f *transferFakeWorker) SubscribeSession(_ context.Context, _ *CompiledSite, _ string) (<-chan WorkerEvent, func(), error) {
	ch := make(chan WorkerEvent, 1)
	return ch, func() {}, nil
}
func (f *transferFakeWorker) Close() error { return nil }

func (f *transferFakeWorker) CallSession(_ context.Context, _ *CompiledSite, _ string, kind browserproto.IPCKind, payload any) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch kind {
	case browserproto.IPCUploadBind:
		p := payload.(browserproto.UploadBindPayload)
		if p.ChooserID != "chs_valid" {
			return nil, fmt.Errorf("%s: 选择器已过期", browserproto.CodeChooserInvalid)
		}
		f.uploadBound = true
		f.uploadName = p.Filename
		f.uploadData = nil
		f.uploadFinal = false
		return json.Marshal(browserproto.UploadBindResultPayload{
			TransferID: "trf_up1",
			Filename:   p.Filename,
			MaxBytes:   1 << 20,
		})
	case browserproto.IPCTransferChunk:
		p := payload.(browserproto.TransferChunkPayload)
		f.uploadData = append(f.uploadData, p.Data...)
		if p.Final {
			f.uploadFinal = true
		}
		return nil, nil
	case browserproto.IPCCancelTransfer:
		p := payload.(browserproto.CancelTransferPayload)
		f.cancelledIDs = append(f.cancelledIDs, p.TransferID)
		return nil, nil
	case browserproto.IPCDownloadRead:
		p := payload.(browserproto.DownloadReadPayload)
		if p.TransferID != "trf_dl1" || !f.downloadReady {
			return nil, fmt.Errorf("%s: 下载不存在或未完成", browserproto.CodeTransferInvalid)
		}
		if p.Offset > int64(len(f.downloadData)) {
			return nil, fmt.Errorf("%s: 越界", browserproto.CodeTransferInvalid)
		}
		end := p.Offset + int64(p.MaxBytes)
		if end > int64(len(f.downloadData)) {
			end = int64(len(f.downloadData))
		}
		return json.Marshal(browserproto.TransferChunkPayload{
			TransferID: p.TransferID,
			Seq:        uint64(p.Offset),
			Data:       f.downloadData[p.Offset:end],
			Final:      end >= int64(len(f.downloadData)),
			BytesDone:  end,
			BytesTotal: int64(len(f.downloadData)),
			Filename:   f.downloadName,
		})
	default:
		return nil, errors.New("unexpected ipc call")
	}
}

func makeMultipartUpload(t *testing.T, field, filename string, content []byte) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	pw, err := mw.CreateFormFile(field, filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf, mw.FormDataContentType()
}

func TestUploadDownloadHandlersSecurityStreamingAndAudit(t *testing.T) {
	db := openTestDB(t)
	policy := sampleSite()
	policy.AllowUpload = true
	policy.AllowDownload = true
	policy.MaxFileMiB = 1
	disabledPolicy := sampleSite()
	disabledPolicy.ID = "oa_ro"
	disabledPolicy.AllowUpload = false
	disabledPolicy.AllowDownload = false

	cat, err := CompileSites([]SitePolicy{policy, disabledPolicy})
	if err != nil {
		t.Fatal(err)
	}
	guard, err := NewOriginGuard("https://mooncell.example.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.MaxSessionsTotal = 4
	cfg.MaxSessionsPerUser = 2

	dlContent := bytes.Repeat([]byte("下载内容-UTF8-安全测试\n"), 20000)
	worker := &transferFakeWorker{
		downloadData:  dlContent,
		downloadName:  "审批回执-测试.txt",
		downloadReady: true,
	}
	svc := &Service{
		db:          db,
		cfg:         cfg,
		catalog:     cat,
		originGuard: guard,
		sessions:    NewSessionManager(cfg),
		worker:      worker,
	}

	mux := http.NewServeMux()
	svc.RegisterRoutes(mux, nil)

	owner := Principal{UserID: 1, Username: "admin", Role: "admin", LeaseID: "lease-owner"}
	other := Principal{UserID: 2, Username: "bob", Role: "user", LeaseID: "lease-other"}
	site, _ := cat.Get("oa")
	roSite, _ := cat.Get("oa_ro")

	snap, _, err := svc.sessions.Reserve(owner, site, "req-xfer-1", browserproto.Viewport{Width: 900, Height: 600})
	if err != nil {
		t.Fatal(err)
	}
	svc.sessions.MarkReady(snap.ID)
	if _, err := svc.sessions.AttachController(owner, snap.ID, "ctrl-1", ControllerCallbacks{}); err != nil {
		t.Fatal(err)
	}

	roSnap, _, err := svc.sessions.Reserve(owner, roSite, "req-xfer-ro", browserproto.Viewport{Width: 900, Height: 600})
	if err != nil {
		t.Fatal(err)
	}
	svc.sessions.MarkReady(roSnap.ID)
	if _, err := svc.sessions.AttachController(owner, roSnap.ID, "ctrl-ro", ControllerCallbacks{}); err != nil {
		t.Fatal(err)
	}

	// 1. Disabled capability -> 403 CAPABILITY_DISABLED.
	body, ct := makeMultipartUpload(t, "file", "a.txt", []byte("hi"))
	req := httptest.NewRequest(http.MethodPost, "https://mooncell.example.invalid/api/remote-browser/sessions/"+roSnap.ID+"/uploads/chs_valid", body)
	req.TLS = &tls.ConnectionState{}
	req.Header.Set("Origin", "https://mooncell.example.invalid")
	req.Header.Set("Content-Type", ct)
	req = WithSession(req, owner.UserID, owner.Username, owner.Role, owner.LeaseID)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), browserproto.CodeCapabilityDisabled) {
		t.Fatalf("disabled upload status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Valid streaming upload -> 201 + exact bytes + audit without filename/content.
	upContent := bytes.Repeat([]byte("敏感表单附件秘密正文"), 3000)
	body, ct = makeMultipartUpload(t, "file", "绝密合同-2026.txt", upContent)
	req = httptest.NewRequest(http.MethodPost, "https://mooncell.example.invalid/api/remote-browser/sessions/"+snap.ID+"/uploads/chs_valid?tabId=t1&epoch=1", body)
	req.TLS = &tls.ConnectionState{}
	req.Header.Set("Origin", "https://mooncell.example.invalid")
	req.Header.Set("Content-Type", ct)
	req = WithSession(req, owner.UserID, owner.Username, owner.Role, owner.LeaseID)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("valid upload status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !worker.uploadFinal || !bytes.Equal(worker.uploadData, upContent) || worker.uploadName != "绝密合同-2026.txt" {
		t.Fatalf("worker did not receive exact streamed upload: final=%v len=%d/%d name=%q",
			worker.uploadFinal, len(worker.uploadData), len(upContent), worker.uploadName)
	}

	// 3. Oversize upload (> 1 MiB) -> 413 FILE_TOO_LARGE and worker receives cancelTransfer.
	bigContent := make([]byte, 1200*1024)
	body, ct = makeMultipartUpload(t, "file", "big.bin", bigContent)
	req = httptest.NewRequest(http.MethodPost, "https://mooncell.example.invalid/api/remote-browser/sessions/"+snap.ID+"/uploads/chs_valid", body)
	req.TLS = &tls.ConnectionState{}
	req.Header.Set("Origin", "https://mooncell.example.invalid")
	req.Header.Set("Content-Type", ct)
	req = WithSession(req, owner.UserID, owner.Username, owner.Role, owner.LeaseID)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), browserproto.CodeFileTooLarge) {
		t.Fatalf("oversize upload status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(worker.cancelledIDs) == 0 {
		t.Fatal("oversize upload did not cancel worker transfer")
	}

	// 4. Cross-login download -> 404 SESSION_NOT_FOUND.
	req = httptest.NewRequest(http.MethodGet, "https://mooncell.example.invalid/api/remote-browser/sessions/"+snap.ID+"/downloads/trf_dl1", nil)
	req.TLS = &tls.ConnectionState{}
	req = WithSession(req, other.UserID, other.Username, other.Role, other.LeaseID)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-login download status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 5. Valid download -> 200 attachment + no-store + nosniff + RFC 5987 Chinese filename + exact bytes.
	req = httptest.NewRequest(http.MethodGet, "https://mooncell.example.invalid/api/remote-browser/sessions/"+snap.ID+"/downloads/trf_dl1", nil)
	req.TLS = &tls.ConnectionState{}
	req = WithSession(req, owner.UserID, owner.Username, owner.Role, owner.LeaseID)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid download status=%d body=%s", rec.Code, rec.Body.String())
	}
	cd := rec.Header().Get("Content-Disposition")
	if !strings.HasPrefix(cd, "attachment;") || !strings.Contains(cd, "filename*=UTF-8''") {
		t.Fatalf("unexpected Content-Disposition: %q", cd)
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing security headers: cache=%q nosniff=%q", rec.Header().Get("Cache-Control"), rec.Header().Get("X-Content-Type-Options"))
	}
	gotBody, _ := io.ReadAll(rec.Result().Body)
	if !bytes.Equal(gotBody, dlContent) {
		t.Fatalf("downloaded bytes mismatch: got=%d want=%d", len(gotBody), len(dlContent))
	}

	// 6. Verify audit logs recorded direction/bytes/result/traceId and leaked ZERO filename/content.
	rows, err := db.Query(`SELECT data FROM entities WHERE kind = 'audit'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	sawUploadAudit := false
	sawDownloadAudit := false
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(raw, "绝密合同") || strings.Contains(raw, "秘密正文") || strings.Contains(raw, "审批回执") {
			t.Fatalf("audit record leaked filename or content: %s", raw)
		}
		if strings.Contains(raw, "direction=upload") && strings.Contains(raw, snap.TraceID) {
			sawUploadAudit = true
		}
		if strings.Contains(raw, "direction=download") && strings.Contains(raw, snap.TraceID) {
			sawDownloadAudit = true
		}
	}
	if !sawUploadAudit || !sawDownloadAudit {
		t.Fatalf("missing upload/download audit records: upload=%v download=%v", sawUploadAudit, sawDownloadAudit)
	}
}
