package remotebrowser

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"mooncell/console/internal/browserproto"
)

const transferStreamChunkBytes = 256 << 10

// Check ownership on every chunk. Revalidate persisted grants periodically
// and immediately before committing an upload, even on a fast local link.
func (s *Service) transferGuard(p Principal, site *CompiledSite, snap SessionSnapshot) func(bool) bool {
	next := s.sessions.Now().Add(time.Second)
	return func(final bool) bool {
		cur, ok := s.sessions.GetForLogin(p, snap.ID)
		now := s.sessions.Now()
		if !ok || cur.State != StateActive || !cur.HasController || cur.ControllerID != snap.ControllerID || !now.Before(cur.IdleDeadline) {
			return false
		}
		if final || !now.Before(next) {
			if (s.sessionValidator != nil && !s.sessionValidator(p.LeaseID)) || !s.isSiteStillAuthorized(p, site) {
				return false
			}
			next = now.Add(time.Second)
		}
		return true
	}
}

// handleUpload streams one single-file multipart upload directly from the authenticated browser
// request to the owning site's Worker without ever writing file content to Console disk (§8).
func (s *Service) handleUpload(w http.ResponseWriter, r *http.Request) {
	p, ok := PrincipalFromContext(r)
	if !ok {
		WriteError(w, http.StatusUnauthorized, browserproto.CodeUnauthorized, "未登录", false)
		return
	}
	if !s.checkGuard(w, r, false) {
		return
	}
	sessionID := strings.TrimSpace(r.PathValue("id"))
	chooserID := strings.TrimSpace(r.PathValue("chooserId"))
	if sessionID == "" || chooserID == "" || len(chooserID) > 64 {
		WriteError(w, http.StatusBadRequest, browserproto.CodeInvalidRequest, "缺少有效的会话或文件选择标识", false)
		return
	}
	s.sweepInMemory()
	snap, found := s.sessions.GetForLogin(p, sessionID)
	if !found || snap.State != StateActive || !snap.HasController {
		WriteError(w, http.StatusNotFound, browserproto.CodeSessionNotFound, "会话不存在、未连接或已结束", false)
		return
	}
	if s.sessions.IdleWarningPending(snap.ID) {
		WriteError(w, http.StatusConflict, browserproto.CodeInvalidRequest, errIdleWarningPending.Error(), false)
		return
	}
	site, _ := s.catalog.Get(snap.SiteID)
	if site == nil || !site.Capabilities.AllowUpload {
		WriteError(w, http.StatusForbidden, browserproto.CodeCapabilityDisabled, "该站点未开启文件上传", false)
		return
	}
	if (s.sessionValidator != nil && !s.sessionValidator(p.LeaseID)) || !s.isSiteStillAuthorized(p, site) {
		if closingSnap, transitioned := s.sessions.MarkClosing(snap.ID, "authorization_invalidated"); transitioned {
			go s.finalizeSessionClose(closingSnap, "上传前权限失效回收")
		}
		WriteError(w, http.StatusForbidden, browserproto.CodeForbidden, "站点权限或登录态已失效", false)
		return
	}

	tabID := strings.TrimSpace(r.URL.Query().Get("tabId"))
	var epoch uint64
	if rawEpoch := strings.TrimSpace(r.URL.Query().Get("epoch")); rawEpoch != "" {
		parsed, err := strconv.ParseUint(rawEpoch, 10, 64)
		if err != nil {
			WriteError(w, http.StatusBadRequest, browserproto.CodeInvalidRequest, "epoch 参数非法", false)
			return
		}
		epoch = parsed
	}

	mr, err := r.MultipartReader()
	if err != nil {
		WriteError(w, http.StatusBadRequest, browserproto.CodeInvalidRequest, "上传请求必须为 multipart/form-data", false)
		return
	}

	auditUpload := func(bytes int64, result string) {
		_ = WriteAudit(s.db, AuditEntry{
			User:    p.Username,
			Action:  "远程浏览器·文件上传",
			SiteID:  site.Policy.ID,
			Result:  fmt.Sprintf("direction=upload bytes=%d result=%s", bytes, result),
			TraceID: snap.TraceID,
		})
	}

	cancelRemote := func(transferID string) {
		if transferID == "" || s.worker == nil {
			return
		}
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _ = s.worker.CallSession(cctx, site, snap.WorkerSessionID, browserproto.IPCCancelTransfer,
			browserproto.CancelTransferPayload{TransferID: transferID})
		cancel()
	}

	part, err := mr.NextPart()
	if err != nil || part.FormName() != "file" {
		auditUpload(0, "invalid_part")
		WriteError(w, http.StatusBadRequest, browserproto.CodeInvalidRequest, "上传请求必须包含一个 file 字段", false)
		return
	}
	filename := strings.TrimSpace(part.FileName())
	if filename == "" {
		auditUpload(0, "invalid_filename")
		WriteError(w, http.StatusBadRequest, browserproto.CodeInvalidRequest, "上传文件缺少有效文件名", false)
		return
	}

	bindCtx, bindCancel := context.WithTimeout(r.Context(), 5*time.Second)
	rawBind, bindErr := s.worker.CallSession(bindCtx, site, snap.WorkerSessionID, browserproto.IPCUploadBind,
		browserproto.UploadBindPayload{
			ChooserID: chooserID,
			TabID:     tabID,
			Epoch:     epoch,
			Filename:  filename,
			Size:      0, // Unknown until the final chunk.
		})
	bindCancel()
	if bindErr != nil {
		code, status, msg := classifyTransferError(bindErr, false)
		auditUpload(0, code)
		WriteError(w, status, code, msg, false)
		return
	}
	var bindRes browserproto.UploadBindResultPayload
	if err := browserproto.DecodeStrictJSON(rawBind, &bindRes); err != nil || bindRes.TransferID == "" {
		auditUpload(0, "protocol_error")
		WriteError(w, http.StatusBadGateway, browserproto.CodeInternalError, "浏览器服务返回非法上传绑定响应", false)
		return
	}
	transferID := bindRes.TransferID
	committed := false
	defer func() {
		if !committed {
			cancelRemote(transferID)
		}
	}()
	allowed := s.transferGuard(p, site, snap)
	toucher := s.activityToucher(p, site, snap)
	var totalBytes int64
	buf := make([]byte, transferStreamChunkBytes)
	for seq := uint64(0); ; seq++ {
		n, readErr := io.ReadFull(part, buf)
		final := readErr == io.EOF || readErr == io.ErrUnexpectedEOF
		// A short final chunk is valid only if NextPart confirms the closing
		// boundary. A truncated body may return a wrapped EOF instead.
		if readErr != nil && !final {
			auditUpload(totalBytes, "aborted")
			WriteError(w, http.StatusBadRequest, browserproto.CodeInvalidRequest, "上传数据流中断，文件未交付", false)
			return
		}
		totalBytes += int64(n)
		if final {
			if _, tailErr := mr.NextPart(); tailErr != io.EOF {
				auditUpload(totalBytes, "invalid_multipart")
				WriteError(w, http.StatusBadRequest, browserproto.CodeInvalidRequest, "仅支持单文件上传，文件或请求结尾无效", false)
				return
			}
		}
		if r.Context().Err() != nil {
			auditUpload(totalBytes, "cancelled")
			WriteError(w, http.StatusRequestTimeout, browserproto.CodeTransferCancelled, "上传已取消", false)
			return
		}
		if !allowed(final) {
			auditUpload(totalBytes, "auth_revoked")
			WriteError(w, http.StatusForbidden, browserproto.CodeForbidden, "会话或站点授权已失效", false)
			return
		}
		chunkCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		_, err := s.worker.CallSession(chunkCtx, site, snap.WorkerSessionID, browserproto.IPCTransferChunk,
			browserproto.TransferChunkPayload{TransferID: transferID, Seq: seq, Data: buf[:n], Final: final})
		cancel()
		if err != nil {
			code, status, msg := classifyTransferError(err, false)
			auditUpload(totalBytes, code)
			WriteError(w, status, code, msg, false)
			return
		}
		if (n > 0 || final) && s.sessions.AcceptActivity(p, snap.ID, snap.ControllerID) {
			toucher.trigger()
		}
		if final {
			committed = true
			break
		}
	}

	auditUpload(totalBytes, "ok")
	writeJSON(w, http.StatusCreated, map[string]any{
		"transferId": transferID,
		"filename":   bindRes.Filename,
		"bytes":      totalBytes,
	})
}

// handleDownload streams one completed, unexpired remote browser download owned by the
// caller's active session directly from Worker as a forced attachment with no-store (§8).
func (s *Service) handleDownload(w http.ResponseWriter, r *http.Request) {
	p, ok := PrincipalFromContext(r)
	if !ok {
		WriteError(w, http.StatusUnauthorized, browserproto.CodeUnauthorized, "未登录", false)
		return
	}
	if !s.checkGuard(w, r, false) {
		return
	}
	sessionID := strings.TrimSpace(r.PathValue("id"))
	transferID := strings.TrimSpace(r.PathValue("transferId"))
	if sessionID == "" || transferID == "" || len(transferID) > 96 {
		WriteError(w, http.StatusBadRequest, browserproto.CodeInvalidRequest, "缺少有效的会话或传输标识", false)
		return
	}
	s.sweepInMemory()
	snap, found := s.sessions.GetForLogin(p, sessionID)
	if !found || snap.State != StateActive || !snap.HasController {
		WriteError(w, http.StatusNotFound, browserproto.CodeSessionNotFound, "会话不存在、未连接或已结束", false)
		return
	}
	if s.sessions.IdleWarningPending(snap.ID) {
		WriteError(w, http.StatusConflict, browserproto.CodeInvalidRequest, errIdleWarningPending.Error(), false)
		return
	}
	site, _ := s.catalog.Get(snap.SiteID)
	if site == nil || !site.Capabilities.AllowDownload {
		WriteError(w, http.StatusForbidden, browserproto.CodeCapabilityDisabled, "该站点未开启文件下载", false)
		return
	}
	if (s.sessionValidator != nil && !s.sessionValidator(p.LeaseID)) || !s.isSiteStillAuthorized(p, site) {
		if closingSnap, transitioned := s.sessions.MarkClosing(snap.ID, "authorization_invalidated"); transitioned {
			go s.finalizeSessionClose(closingSnap, "下载前权限失效回收")
		}
		WriteError(w, http.StatusForbidden, browserproto.CodeForbidden, "站点权限或登录态已失效", false)
		return
	}

	auditDownload := func(bytes int64, result string) {
		_ = WriteAudit(s.db, AuditEntry{
			User:    p.Username,
			Action:  "远程浏览器·文件下载",
			SiteID:  site.Policy.ID,
			Result:  fmt.Sprintf("direction=download bytes=%d result=%s", bytes, result),
			TraceID: snap.TraceID,
		})
	}

	flusher, _ := w.(http.Flusher)
	var (
		offset       int64
		writtenBytes int64
		headersSent  bool
	)
	allowed := s.transferGuard(p, site, snap)
	toucher := s.activityToucher(p, site, snap)

	for {
		if r.Context().Err() != nil {
			auditDownload(writtenBytes, "aborted")
			return
		}
		if !allowed(false) {
			if !headersSent {
				WriteError(w, http.StatusForbidden, browserproto.CodeForbidden, "会话或站点授权已失效", false)
			}
			auditDownload(writtenBytes, "auth_revoked")
			return
		}

		readCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		rawChunk, err := s.worker.CallSession(readCtx, site, snap.WorkerSessionID, browserproto.IPCDownloadRead,
			browserproto.DownloadReadPayload{
				TransferID: transferID,
				Offset:     offset,
				MaxBytes:   transferStreamChunkBytes,
			})
		cancel()
		if err != nil {
			code, status, msg := classifyTransferError(err, true)
			auditDownload(writtenBytes, code)
			if !headersSent {
				WriteError(w, status, code, msg, false)
			}
			return
		}
		var chunk browserproto.TransferChunkPayload
		if err := browserproto.DecodeStrictJSON(rawChunk, &chunk); err != nil {
			auditDownload(writtenBytes, "protocol_error")
			if !headersSent {
				WriteError(w, http.StatusBadGateway, browserproto.CodeInternalError, "浏览器服务返回非法下载分片", false)
			}
			return
		}

		if !headersSent {
			filename := chunk.Filename
			if filename == "" {
				filename = "download.bin"
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", buildAttachmentDisposition(filename))
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Cache-Control", "no-store")
			if chunk.BytesTotal >= 0 {
				w.Header().Set("Content-Length", strconv.FormatInt(chunk.BytesTotal, 10))
			}
			w.WriteHeader(http.StatusOK)
			headersSent = true
		}

		if len(chunk.Data) > 0 {
			n, werr := w.Write(chunk.Data)
			writtenBytes += int64(n)
			if werr != nil {
				auditDownload(writtenBytes, "aborted")
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
			offset += int64(len(chunk.Data))
			if s.sessions.AcceptActivity(p, snap.ID, snap.ControllerID) {
				toucher.trigger()
			}
		}
		if chunk.Final {
			break
		}
		if len(chunk.Data) == 0 {
			// Guard against a buggy peer returning non-final zero-length chunks forever.
			auditDownload(writtenBytes, "empty_chunk")
			return
		}
	}

	auditDownload(writtenBytes, "ok")
}

// buildAttachmentDisposition produces a standards-compliant RFC 5987 Content-Disposition
// attachment header preserving UTF-8 (Chinese) filenames while keeping a safe ASCII fallback.
func buildAttachmentDisposition(filename string) string {
	clean := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '"' || r == '\\' || r == '/' {
			return '_'
		}
		return r
	}, strings.TrimSpace(filename))
	if clean == "" {
		clean = "download.bin"
	}
	ext := path.Ext(clean)
	asciiExt := ""
	if len(ext) > 1 && len(ext) <= 12 {
		valid := true
		for i := 1; i < len(ext); i++ {
			c := ext[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
				valid = false
				break
			}
		}
		if valid {
			asciiExt = ext
		}
	}
	var asciiName strings.Builder
	for i := 0; i < len(clean); i++ {
		c := clean[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_' {
			asciiName.WriteByte(c)
		}
	}
	fallback := strings.Trim(asciiName.String(), "._-")
	if fallback == "" || fallback == strings.TrimPrefix(asciiExt, ".") {
		if asciiExt != "" {
			fallback = "download" + asciiExt
		} else {
			fallback = "download.bin"
		}
	}
	encoded := strings.ReplaceAll(url.QueryEscape(clean), "+", "%20")
	return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, fallback, encoded)
}

func classifyTransferError(err error, isDownload bool) (code string, status int, msg string) {
	if err == nil {
		return browserproto.CodeInternalError, http.StatusInternalServerError, "未知错误"
	}
	var rpc *browserproto.ErrorPayload
	if !errors.As(err, &rpc) {
		// Compatibility with local WorkerClient implementations returning prefixed errors.
		prefix, detail, _ := strings.Cut(err.Error(), ":")
		rpc = &browserproto.ErrorPayload{Code: prefix, Message: strings.TrimSpace(detail)}
	}
	switch rpc.Code {
	case browserproto.CodeCapabilityDisabled:
		return browserproto.CodeCapabilityDisabled, http.StatusForbidden, rpc.Message
	case browserproto.CodeStorageFull:
		return browserproto.CodeStorageFull, http.StatusInsufficientStorage, "远端暂存空间不足，请清理后重试"
	case browserproto.CodeChooserInvalid:
		return browserproto.CodeChooserInvalid, http.StatusConflict, rpc.Message
	case browserproto.CodeTransferCancelled:
		return browserproto.CodeTransferCancelled, http.StatusConflict, rpc.Message
	case browserproto.CodeTransferInvalid:
		st := http.StatusConflict
		if isDownload {
			st = http.StatusNotFound
		}
		return browserproto.CodeTransferInvalid, st, rpc.Message
	case browserproto.CodeStaleEpoch:
		return browserproto.CodeStaleEpoch, http.StatusConflict, rpc.Message
	case browserproto.CodeSessionNotFound:
		return browserproto.CodeSessionNotFound, http.StatusNotFound, "会话不存在或已结束"
	case browserproto.CodeInvalidRequest:
		return browserproto.CodeInvalidRequest, http.StatusBadRequest, rpc.Message
	default:
		return browserproto.CodeRuntimeUnavailable, http.StatusServiceUnavailable, "浏览器文件传输暂不可用"
	}
}
