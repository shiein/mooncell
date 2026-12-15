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

const (
	transferStreamChunkBytes = 256 << 10 // 256 KiB streaming chunk over local IPC
	uploadMultipartOverhead  = 256 << 10 // 256 KiB multipart header/boundary allowance
)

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

	maxFileBytes := int64(site.Capabilities.MaxFileMiB) << 20
	if maxFileBytes <= 0 {
		maxFileBytes = int64(browserproto.DefaultMaxFileMiB) << 20
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxFileBytes+uploadMultipartOverhead)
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

	var (
		transferID  string
		boundName   string
		totalBytes  int64
		fileHandled bool
	)

	for {
		part, partErr := mr.NextPart()
		if errors.Is(partErr, io.EOF) {
			break
		}
		if partErr != nil {
			if isMaxBytesError(partErr) {
				cancelRemote(transferID)
				auditUpload(totalBytes, "too_large")
				WriteError(w, http.StatusRequestEntityTooLarge, browserproto.CodeFileTooLarge,
					fmt.Sprintf("上传文件超过站点上限（≤ %d MiB）", site.Capabilities.MaxFileMiB), false)
				return
			}
			cancelRemote(transferID)
			auditUpload(totalBytes, "aborted")
			WriteError(w, http.StatusBadRequest, browserproto.CodeInvalidRequest, "读取上传内容失败或连接已中断", false)
			return
		}

		// Only one file part is allowed; reject multiple files or directories.
		if part.FormName() != "file" {
			_ = part.Close()
			continue
		}
		if fileHandled {
			_ = part.Close()
			cancelRemote(transferID)
			auditUpload(totalBytes, "multi_file_rejected")
			WriteError(w, http.StatusBadRequest, browserproto.CodeInvalidRequest, "仅支持单文件上传，拒绝多文件请求", false)
			return
		}
		fileHandled = true

		filename := strings.TrimSpace(part.FileName())
		if filename == "" {
			_ = part.Close()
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
				Size:      0, // Enforce exact byte ceiling strictly while streaming.
			})
		bindCancel()
		if bindErr != nil {
			_ = part.Close()
			code, status, msg := classifyTransferError(bindErr, false)
			auditUpload(0, code)
			WriteError(w, status, code, msg, false)
			return
		}
		var bindRes browserproto.UploadBindResultPayload
		if err := browserproto.DecodeStrictJSON(rawBind, &bindRes); err != nil || bindRes.TransferID == "" {
			_ = part.Close()
			auditUpload(0, "protocol_error")
			WriteError(w, http.StatusBadGateway, browserproto.CodeInternalError, "浏览器服务返回非法上传绑定响应", false)
			return
		}
		transferID = bindRes.TransferID
		boundName = bindRes.Filename

		buf := make([]byte, transferStreamChunkBytes)
		var seq uint64
		for {
			if r.Context().Err() != nil {
				_ = part.Close()
				cancelRemote(transferID)
				auditUpload(totalBytes, "cancelled")
				WriteError(w, http.StatusRequestTimeout, browserproto.CodeTransferCancelled, "上传已取消", false)
				return
			}
			// Re-check revocation/session liveness during multi-chunk uploads.
			if (s.sessionValidator != nil && !s.sessionValidator(p.LeaseID)) || !s.isSiteStillAuthorized(p, site) {
				_ = part.Close()
				cancelRemote(transferID)
				auditUpload(totalBytes, "auth_revoked")
				WriteError(w, http.StatusForbidden, browserproto.CodeForbidden, "站点权限或登录态已失效", false)
				return
			}

			n, readErr := part.Read(buf)
			if readErr != nil && !errors.Is(readErr, io.EOF) {
				_ = part.Close()
				cancelRemote(transferID)
				if isMaxBytesError(readErr) {
					auditUpload(totalBytes, "too_large")
					WriteError(w, http.StatusRequestEntityTooLarge, browserproto.CodeFileTooLarge,
						fmt.Sprintf("上传文件超过站点上限（≤ %d MiB）", site.Capabilities.MaxFileMiB), false)
					return
				}
				auditUpload(totalBytes, "cancelled")
				WriteError(w, http.StatusBadRequest, browserproto.CodeTransferCancelled, "上传数据流中断，已取消传输", false)
				return
			}

			totalBytes += int64(n)
			if totalBytes > maxFileBytes {
				_ = part.Close()
				cancelRemote(transferID)
				auditUpload(totalBytes, "too_large")
				WriteError(w, http.StatusRequestEntityTooLarge, browserproto.CodeFileTooLarge,
					fmt.Sprintf("上传文件超过站点上限（≤ %d MiB）", site.Capabilities.MaxFileMiB), false)
				return
			}

			isFinal := errors.Is(readErr, io.EOF)
			if n > 0 || isFinal {
				chunkCtx, chunkCancel := context.WithTimeout(r.Context(), 10*time.Second)
				_, chunkErr := s.worker.CallSession(chunkCtx, site, snap.WorkerSessionID, browserproto.IPCTransferChunk,
					browserproto.TransferChunkPayload{
						TransferID: transferID,
						Seq:        seq,
						Data:       buf[:n],
						Final:      isFinal,
					})
				chunkCancel()
				if chunkErr != nil {
					_ = part.Close()
					cancelRemote(transferID)
					code, status, msg := classifyTransferError(chunkErr, false)
					auditUpload(totalBytes, code)
					WriteError(w, status, code, msg, false)
					return
				}
				seq++
			}
			if isFinal {
				break
			}
		}
		_ = part.Close()
	}

	if !fileHandled || transferID == "" {
		WriteError(w, http.StatusBadRequest, browserproto.CodeInvalidRequest, "上传请求未包含 file 字段", false)
		return
	}

	if s.sessions.TouchSessionActivity(p, snap.ID) && s.touchSession != nil {
		go s.touchSession(p.LeaseID)
	}
	auditUpload(totalBytes, "ok")
	writeJSON(w, http.StatusCreated, map[string]any{
		"transferId": transferID,
		"filename":   boundName,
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
		offset        int64
		writtenBytes  int64
		headersSent   bool
	)

	for {
		if r.Context().Err() != nil {
			auditDownload(writtenBytes, "aborted")
			return
		}
		// Re-check session liveness and site authorization on every chunk so revocation
		// or session close immediately terminates an in-flight download stream (§8).
		curSnap, stillOwned := s.sessions.GetForLogin(p, sessionID)
		if !stillOwned || curSnap.State != StateActive ||
			(s.sessionValidator != nil && !s.sessionValidator(p.LeaseID)) ||
			!s.isSiteStillAuthorized(p, site) {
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

	if s.sessions.TouchSessionActivity(p, snap.ID) && s.touchSession != nil {
		go s.touchSession(p.LeaseID)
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
	encoded := strings.ReplaceAll(url.PathEscape(clean), "+", "%20")
	return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, fallback, encoded)
}

func isMaxBytesError(err error) bool {
	if err == nil {
		return false
	}
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "request body too large")
}

func classifyTransferError(err error, isDownload bool) (code string, status int, msg string) {
	if err == nil {
		return browserproto.CodeInternalError, http.StatusInternalServerError, "未知错误"
	}
	raw := strings.TrimSpace(err.Error())
	switch {
	case strings.HasPrefix(raw, browserproto.CodeCapabilityDisabled+":"):
		return browserproto.CodeCapabilityDisabled, http.StatusForbidden, strings.TrimSpace(strings.TrimPrefix(raw, browserproto.CodeCapabilityDisabled+":"))
	case strings.HasPrefix(raw, browserproto.CodeFileTooLarge+":"):
		return browserproto.CodeFileTooLarge, http.StatusRequestEntityTooLarge, strings.TrimSpace(strings.TrimPrefix(raw, browserproto.CodeFileTooLarge+":"))
	case strings.HasPrefix(raw, browserproto.CodeChooserInvalid+":"):
		return browserproto.CodeChooserInvalid, http.StatusConflict, strings.TrimSpace(strings.TrimPrefix(raw, browserproto.CodeChooserInvalid+":"))
	case strings.HasPrefix(raw, browserproto.CodeTransferCancelled+":"):
		return browserproto.CodeTransferCancelled, http.StatusConflict, strings.TrimSpace(strings.TrimPrefix(raw, browserproto.CodeTransferCancelled+":"))
	case strings.HasPrefix(raw, browserproto.CodeTransferInvalid+":"):
		st := http.StatusConflict
		if isDownload {
			st = http.StatusNotFound
		}
		return browserproto.CodeTransferInvalid, st, strings.TrimSpace(strings.TrimPrefix(raw, browserproto.CodeTransferInvalid+":"))
	case strings.HasPrefix(raw, browserproto.CodeStaleEpoch+":"):
		return browserproto.CodeStaleEpoch, http.StatusConflict, strings.TrimSpace(strings.TrimPrefix(raw, browserproto.CodeStaleEpoch+":"))
	case strings.HasPrefix(raw, browserproto.CodeSessionNotFound+":"):
		return browserproto.CodeSessionNotFound, http.StatusNotFound, "会话不存在或已结束"
	case strings.HasPrefix(raw, browserproto.CodeInvalidRequest+":"):
		return browserproto.CodeInvalidRequest, http.StatusBadRequest, strings.TrimSpace(strings.TrimPrefix(raw, browserproto.CodeInvalidRequest+":"))
	default:
		return browserproto.CodeRuntimeUnavailable, http.StatusServiceUnavailable, "浏览器文件传输暂不可用"
	}
}
