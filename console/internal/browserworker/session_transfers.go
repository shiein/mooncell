package browserworker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mooncell/console/internal/browserproto"
)

const (
	chooserTTL            = 2 * time.Minute
	downloadReadyTTL      = 10 * time.Minute
	maxTransferChunkBytes = 512 << 10 // 512 KiB per IPC chunk
	defaultReadChunkBytes = 256 << 10 // 256 KiB per download read
	maxFilenameUTF8Bytes  = 180
)

var (
	errTransferCapabilityDisabled = errors.New("该站点未开启受控文件传输能力")
	errTransferChooserInvalid     = errors.New("文件选择动作不存在、已过期或文档已变化")
	errTransferInvalid            = errors.New("文件传输记录不存在、未完成或已过期")
	errTransferTooLarge           = errors.New("文件大小超过站点单文件或会话暂存上限")
	errTransferBusy               = errors.New("当前会话已有进行中的文件传输，请等待完成或先取消")
	errTransferCancelled          = errors.New("文件传输已取消")
)

type pendingFileChooser struct {
	chooserID     string
	tabID         string
	cdpSessionID  string
	frameID       string
	documentEpoch uint64
	backendNodeID int
	createdAt     time.Time
	expiresAt     time.Time
	bound         bool
}

type workerTransfer struct {
	id            string
	direction     string // "upload" | "download"
	stage         string // uploading|delivered|downloading|ready|cancelled|failed
	filename      string
	diskPath      string
	stagingDir    string // upload subdir (<uploadDir>/<transferID>)
	guid          string // Chromium download guid
	tabID         string
	cdpSessionID  string
	documentEpoch uint64
	backendNodeID int
	bytesDone     int64
	bytesTotal    int64
	nextSeq       uint64
	file          *os.File
	expiresAt     time.Time
	lastEmitAt    time.Time
	lastEmitBytes int64
	message       string
}

func randomTransferHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b)
}

func (c *sessionController) maxFileBytes() int64 {
	mib := c.site.Capabilities.MaxFileMiB
	if mib <= 0 {
		mib = browserproto.DefaultMaxFileMiB
	}
	return int64(mib) << 20
}

func (c *sessionController) maxSessionScratchBytes() int64 {
	return int64(browserproto.DefaultSessionScratchMiB) << 20
}

func (c *sessionController) initTransferDirs() error {
	if !c.site.Capabilities.AllowUpload && !c.site.Capabilities.AllowDownload {
		return nil
	}
	base := filepath.Join(c.browser.UserDataDir, "transfers")
	uploadDir := filepath.Join(base, "upload")
	downloadDir := filepath.Join(base, "download")
	for _, dir := range []string{base, uploadDir, downloadDir} {
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("创建会话文件暂存目录失败: %w", err)
		}
	}
	c.transferRootDir = base
	c.uploadDir = uploadDir
	c.downloadDir = downloadDir
	return nil
}

// sanitizeUploadFilename validates a user-supplied single filename strictly per OWASP upload rules:
// rejects empty names, path separators, traversal segments, and ASCII control characters while
// preserving legitimate UTF-8 (including Chinese) filenames.
func sanitizeUploadFilename(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", errors.New("上传文件名不能为空")
	}
	if strings.ContainsAny(name, "/\\\x00") {
		return "", errors.New("上传文件名不允许包含路径分隔符或空字节")
	}
	if name == "." || name == ".." || strings.Contains(name, "..") {
		return "", errors.New("上传文件名包含非法路径片段")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("上传文件名包含非法控制字符")
		}
	}
	name = truncateUTF8Bytes(name, maxFilenameUTF8Bytes)
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return "", errors.New("上传文件名无效")
	}
	return name, nil
}

// sanitizeDownloadFilename turns Chromium's suggestedFilename into safe display metadata.
// Files on disk are always stored under Chromium's guid, never under this name.
func sanitizeDownloadFilename(raw string) string {
	s := strings.TrimSpace(raw)
	// Strip any path prefix using both Unix and Windows separators.
	if idx := strings.LastIndexAny(s, "/\\"); idx >= 0 {
		s = s[idx+1:]
	}
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			return '_'
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if s == "" || s == "." || s == ".." {
		return "download.bin"
	}
	s = truncateUTF8Bytes(s, maxFilenameUTF8Bytes)
	s = strings.TrimSpace(s)
	if s == "" || s == "." || s == ".." {
		return "download.bin"
	}
	return s
}

func (c *sessionController) computeScratchBytes() (int64, error) {
	if c.transferRootDir == "" {
		return 0, nil
	}
	var total int64
	err := filepath.WalkDir(c.transferRootDir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return errors.New("暂存目录检测到非法符号链接")
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		total += info.Size()
		return nil
	})
	return total, err
}

func verifyStagedRegularFile(path, expectedRoot string) (os.FileInfo, error) {
	cleanRoot := filepath.Clean(expectedRoot)
	cleanPath := filepath.Clean(path)
	if cleanRoot == "" || !strings.HasPrefix(cleanPath, cleanRoot+string(filepath.Separator)) {
		return nil, errors.New("暂存文件路径超出允许目录")
	}
	// Verify every parent component up to expectedRoot is not a symlink.
	for cur := filepath.Dir(cleanPath); len(cur) >= len(cleanRoot); cur = filepath.Dir(cur) {
		st, err := os.Lstat(cur)
		if err != nil {
			return nil, err
		}
		if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return nil, errors.New("暂存目录含符号链接或非目录")
		}
		if cur == cleanRoot {
			break
		}
	}
	st, err := os.Lstat(cleanPath)
	if err != nil {
		return nil, err
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return nil, errors.New("暂存文件必须是普通文件且禁止符号链接")
	}
	return st, nil
}

func (c *sessionController) emitTransferEvent(tr *workerTransfer) {
	if tr == nil {
		return
	}
	info := browserproto.TransferInfo{
		TransferID: tr.id,
		Direction:  tr.direction,
		Stage:      tr.stage,
		Filename:   tr.filename,
		BytesDone:  tr.bytesDone,
		BytesTotal: tr.bytesTotal,
		Message:    tr.message,
	}
	c.emitEvent(browserproto.ServerEvent{
		Type:     browserproto.EvtTransfer,
		Transfer: &info,
	})
}

func (c *sessionController) handleFileChooserOpened(ev CDPEvent) {
	var params struct {
		FrameID       string `json:"frameId"`
		Mode          string `json:"mode"`
		BackendNodeID int    `json:"backendNodeId"`
	}
	if err := json.Unmarshal(ev.Params, &params); err != nil {
		return
	}
	if !c.site.Capabilities.AllowUpload {
		c.emitThrottledDenyNotice("该站点未开启受控文件上传，已拦截远端文件选择框")
		return
	}
	if params.BackendNodeID <= 0 {
		c.emitNotice("远端文件选择控件不可绑定，已拒绝上传")
		return
	}

	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return
	}
	tab := c.byCDPSession[ev.SessionID]
	if tab == nil || tab.id != c.activeTabID {
		c.mu.Unlock()
		return
	}
	if tab.mainFrameID == "" || tab.documentEpoch == 0 {
		c.mu.Unlock()
		return
	}
	tabID := tab.id
	cdpSessionID := tab.cdpSessionID
	frameID := params.FrameID
	if frameID == "" {
		frameID = tab.mainFrameID
	}
	docEpoch := tab.documentEpoch
	frameEpoch := c.frameGate.Epoch()
	c.mu.Unlock()

	now := time.Now()
	chooser := &pendingFileChooser{
		chooserID:     "chs_" + randomTransferHex(8),
		tabID:         tabID,
		cdpSessionID:  cdpSessionID,
		frameID:       frameID,
		documentEpoch: docEpoch,
		backendNodeID: params.BackendNodeID,
		createdAt:     now,
		expiresAt:     now.Add(chooserTTL),
	}

	c.transferMu.Lock()
	c.pendingChooser = chooser
	c.transferMu.Unlock()

	c.emitEvent(browserproto.ServerEvent{
		Type: browserproto.EvtFileChooser,
		FileChooser: &browserproto.FileChooserInfo{
			ChooserID: chooser.chooserID,
			TabID:     tabID,
			Epoch:     frameEpoch,
			MaxBytes:  c.maxFileBytes(),
		},
	})
}

// invalidateTabTransfers expires any pending file chooser and cancels any in-flight upload
// bound to tabID when that tab navigates, reloads, or closes (§8).
func (c *sessionController) invalidateTabTransfers(tabID string) {
	if tabID == "" {
		return
	}
	var cancelled *workerTransfer
	c.transferMu.Lock()
	if c.pendingChooser != nil && c.pendingChooser.tabID == tabID {
		c.pendingChooser = nil
	}
	if c.activeTransferID != "" {
		if tr := c.transfers[c.activeTransferID]; tr != nil && tr.direction == "upload" && tr.stage == "uploading" && tr.tabID == tabID {
			if tr.file != nil {
				_ = tr.file.Close()
				tr.file = nil
			}
			if tr.stagingDir != "" {
				_ = os.RemoveAll(tr.stagingDir)
			}
			tr.stage = "cancelled"
			tr.message = "页面已导航或标签已关闭，上传已自动取消"
			c.activeTransferID = ""
			cp := *tr
			cancelled = &cp
		}
	}
	c.transferMu.Unlock()
	if cancelled != nil {
		c.emitTransferEvent(cancelled)
	}
}

func (c *sessionController) closeAllTransfers() {
	c.transferMu.Lock()
	c.pendingChooser = nil
	c.activeTransferID = ""
	for _, tr := range c.transfers {
		if tr.file != nil {
			_ = tr.file.Close()
			tr.file = nil
		}
	}
	c.transfers = nil
	c.downloadsByGUID = nil
	c.transferMu.Unlock()
}

func (c *sessionController) handleUploadBind(p browserproto.UploadBindPayload) (browserproto.UploadBindResultPayload, error) {
	if !c.site.Capabilities.AllowUpload {
		return browserproto.UploadBindResultPayload{}, errTransferCapabilityDisabled
	}
	if p.ChooserID == "" || len(p.ChooserID) > 64 {
		return browserproto.UploadBindResultPayload{}, errTransferChooserInvalid
	}
	safeName, err := sanitizeUploadFilename(p.Filename)
	if err != nil {
		return browserproto.UploadBindResultPayload{}, err
	}
	maxFile := c.maxFileBytes()
	if p.Size < 0 || p.Size > maxFile {
		return browserproto.UploadBindResultPayload{}, errTransferTooLarge
	}

	c.transferMu.Lock()
	defer c.transferMu.Unlock()

	if c.isClosing() {
		return browserproto.UploadBindResultPayload{}, errors.New("远程浏览器会话正在关闭")
	}
	if c.activeTransferID != "" {
		return browserproto.UploadBindResultPayload{}, errTransferBusy
	}
	ch := c.pendingChooser
	if ch == nil || ch.chooserID != p.ChooserID || ch.bound || time.Now().After(ch.expiresAt) {
		return browserproto.UploadBindResultPayload{}, errTransferChooserInvalid
	}
	if p.TabID != "" && p.TabID != ch.tabID {
		return browserproto.UploadBindResultPayload{}, errTransferChooserInvalid
	}
	if p.Epoch != 0 && p.Epoch != c.frameGate.Epoch() {
		return browserproto.UploadBindResultPayload{}, errors.New("输入代次已过期")
	}

	// Verify tab still exists, is active, and documentEpoch has not changed since fileChooserOpened.
	c.mu.Lock()
	tab := c.tabs[ch.tabID]
	validTab := !c.closing && tab != nil && tab.id == c.activeTabID && tab.documentEpoch == ch.documentEpoch
	c.mu.Unlock()
	if !validTab {
		c.pendingChooser = nil
		return browserproto.UploadBindResultPayload{}, errTransferChooserInvalid
	}

	scratchUsed, err := c.computeScratchBytes()
	if err != nil {
		return browserproto.UploadBindResultPayload{}, err
	}
	if scratchUsed+p.Size > c.maxSessionScratchBytes() {
		return browserproto.UploadBindResultPayload{}, errTransferTooLarge
	}
	if c.uploadDir == "" {
		return browserproto.UploadBindResultPayload{}, errTransferCapabilityDisabled
	}

	transferID := "trf_" + randomTransferHex(8)
	stageDir := filepath.Join(c.uploadDir, transferID)
	if err := os.Mkdir(stageDir, 0o700); err != nil {
		return browserproto.UploadBindResultPayload{}, fmt.Errorf("创建上传暂存子目录失败: %w", err)
	}
	diskPath := filepath.Join(stageDir, safeName)
	f, err := os.OpenFile(diskPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		_ = os.RemoveAll(stageDir)
		return browserproto.UploadBindResultPayload{}, fmt.Errorf("创建上传暂存文件失败: %w", err)
	}

	ch.bound = true
	c.pendingChooser = nil
	tr := &workerTransfer{
		id:            transferID,
		direction:     "upload",
		stage:         "uploading",
		filename:      safeName,
		diskPath:      diskPath,
		stagingDir:    stageDir,
		tabID:         ch.tabID,
		cdpSessionID:  ch.cdpSessionID,
		documentEpoch: ch.documentEpoch,
		backendNodeID: ch.backendNodeID,
		bytesTotal:    p.Size,
		file:          f,
		lastEmitAt:    time.Now(),
		message:       "正在传到远程浏览器",
	}
	if c.transfers == nil {
		c.transfers = make(map[string]*workerTransfer)
	}
	c.transfers[transferID] = tr
	c.activeTransferID = transferID
	cp := *tr
	go c.emitTransferEvent(&cp)

	return browserproto.UploadBindResultPayload{
		TransferID: transferID,
		Filename:   safeName,
		MaxBytes:   maxFile,
	}, nil
}

func (c *sessionController) handleUploadChunk(p browserproto.TransferChunkPayload) error {
	if !c.site.Capabilities.AllowUpload {
		return errTransferCapabilityDisabled
	}
	if p.TransferID == "" || len(p.Data) > maxTransferChunkBytes {
		return errors.New("上传分片参数非法或超过上限")
	}

	var (
		emitSnap      *workerTransfer
		finalize      bool
		cdpSessionID  string
		backendNodeID int
		diskPath      string
		tabID         string
		docEpoch      uint64
		transferID    = p.TransferID
	)

	c.transferMu.Lock()
	tr := c.transfers[transferID]
	if tr == nil || tr.direction != "upload" {
		c.transferMu.Unlock()
		return errTransferInvalid
	}
	if tr.stage == "cancelled" {
		c.transferMu.Unlock()
		return errTransferCancelled
	}
	if tr.stage != "uploading" || tr.file == nil {
		c.transferMu.Unlock()
		return errTransferInvalid
	}
	if p.Seq != tr.nextSeq {
		c.transferMu.Unlock()
		return errors.New("上传分片序号不连续")
	}

	nextBytes := tr.bytesDone + int64(len(p.Data))
	maxFile := c.maxFileBytes()
	scratchUsed, scratchErr := c.computeScratchBytes()
	if scratchErr != nil || nextBytes > maxFile || scratchUsed+int64(len(p.Data)) > c.maxSessionScratchBytes() {
		_ = tr.file.Close()
		tr.file = nil
		_ = os.RemoveAll(tr.stagingDir)
		tr.stage = "failed"
		tr.message = "上传文件超过站点单文件或暂存配额上限"
		if c.activeTransferID == tr.id {
			c.activeTransferID = ""
		}
		cp := *tr
		c.transferMu.Unlock()
		c.emitTransferEvent(&cp)
		return errTransferTooLarge
	}

	if len(p.Data) > 0 {
		if _, err := tr.file.Write(p.Data); err != nil {
			_ = tr.file.Close()
			tr.file = nil
			_ = os.RemoveAll(tr.stagingDir)
			tr.stage = "failed"
			tr.message = "写入远端暂存文件失败"
			if c.activeTransferID == tr.id {
				c.activeTransferID = ""
			}
			cp := *tr
			c.transferMu.Unlock()
			c.emitTransferEvent(&cp)
			return err
		}
		tr.bytesDone = nextBytes
	}
	tr.nextSeq++

	if !p.Final {
		now := time.Now()
		if now.Sub(tr.lastEmitAt) >= 200*time.Millisecond || tr.bytesDone-tr.lastEmitBytes >= 256<<10 {
			tr.lastEmitAt = now
			tr.lastEmitBytes = tr.bytesDone
			cp := *tr
			emitSnap = &cp
		}
		c.transferMu.Unlock()
		if emitSnap != nil {
			c.emitTransferEvent(emitSnap)
		}
		return nil
	}

	// Final chunk: close staged file cleanly, then release lock during CDP delivery.
	closeErr := tr.file.Close()
	tr.file = nil
	if closeErr != nil {
		_ = os.RemoveAll(tr.stagingDir)
		tr.stage = "failed"
		tr.message = "完成上传暂存文件失败"
		if c.activeTransferID == tr.id {
			c.activeTransferID = ""
		}
		cp := *tr
		c.transferMu.Unlock()
		c.emitTransferEvent(&cp)
		return closeErr
	}
	st, statErr := verifyStagedRegularFile(tr.diskPath, c.uploadDir)
	if statErr != nil || st.Size() > maxFile {
		_ = os.RemoveAll(tr.stagingDir)
		tr.stage = "failed"
		tr.message = "暂存文件校验失败或超过大小上限"
		if c.activeTransferID == tr.id {
			c.activeTransferID = ""
		}
		cp := *tr
		c.transferMu.Unlock()
		c.emitTransferEvent(&cp)
		if statErr != nil {
			return statErr
		}
		return errTransferTooLarge
	}
	tr.bytesDone = st.Size()
	tr.bytesTotal = st.Size()

	finalize = true
	cdpSessionID = tr.cdpSessionID
	backendNodeID = tr.backendNodeID
	diskPath = tr.diskPath
	tabID = tr.tabID
	docEpoch = tr.documentEpoch
	c.transferMu.Unlock()

	if !finalize {
		return nil
	}

	// Re-verify document epoch & session liveness right before DOM.setFileInputFiles (§8).
	c.mu.Lock()
	tab := c.tabs[tabID]
	stillValid := !c.closing && tab != nil && tab.id == c.activeTabID && tab.documentEpoch == docEpoch
	c.mu.Unlock()
	if !stillValid {
		c.failOrCancelUploadAfterClose(transferID, "cancelled", "远端页面已切换，上传已作废")
		return errTransferChooserInvalid
	}

	callCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_, cdpErr := c.cdp.Call(callCtx, cdpSessionID, "DOM.setFileInputFiles", map[string]any{
		"backendNodeId": backendNodeID,
		"files":         []string{diskPath},
	})
	cancel()
	if cdpErr != nil {
		c.failOrCancelUploadAfterClose(transferID, "failed", "无法把文件交给远端网页输入框")
		return fmt.Errorf("设置远端文件输入框失败: %w", cdpErr)
	}

	c.transferMu.Lock()
	tr = c.transfers[transferID]
	if tr == nil || tr.stage != "uploading" {
		c.transferMu.Unlock()
		return errTransferCancelled
	}
	tr.stage = "delivered"
	tr.message = "已交给网页（业务系统是否保存以页面响应为准）"
	if c.activeTransferID == tr.id {
		c.activeTransferID = ""
	}
	cp := *tr
	c.transferMu.Unlock()
	c.emitTransferEvent(&cp)
	return nil
}

func (c *sessionController) failOrCancelUploadAfterClose(transferID, stage, msg string) {
	c.transferMu.Lock()
	tr := c.transfers[transferID]
	if tr == nil {
		c.transferMu.Unlock()
		return
	}
	if tr.stagingDir != "" {
		_ = os.RemoveAll(tr.stagingDir)
	}
	tr.stage = stage
	tr.message = msg
	if c.activeTransferID == tr.id {
		c.activeTransferID = ""
	}
	cp := *tr
	c.transferMu.Unlock()
	c.emitTransferEvent(&cp)
}

func (c *sessionController) cancelChromiumDownloadAsync(guid string) {
	if guid == "" || c.browserContextID == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, _ = c.cdp.Call(ctx, "", "Browser.cancelDownload", map[string]any{
			"guid":             guid,
			"browserContextId": c.browserContextID,
		})
		cancel()
	}()
}

func removeDownloadArtifacts(diskPath string) {
	if diskPath == "" {
		return
	}
	_ = os.Remove(diskPath)
	_ = os.Remove(diskPath + ".crdownload")
}

func (c *sessionController) handleDownloadWillBegin(ev CDPEvent) {
	var params struct {
		FrameID           string `json:"frameId"`
		GUID              string `json:"guid"`
		URL               string `json:"url"`
		SuggestedFilename string `json:"suggestedFilename"`
	}
	if err := json.Unmarshal(ev.Params, &params); err != nil || params.GUID == "" {
		return
	}
	// Reject path-traversal or weird guid characters fail-closed.
	if strings.ContainsAny(params.GUID, "/\\\x00") || params.GUID == "." || params.GUID == ".." {
		c.cancelChromiumDownloadAsync(params.GUID)
		return
	}
	if !c.site.Capabilities.AllowDownload || c.downloadDir == "" {
		c.cancelChromiumDownloadAsync(params.GUID)
		return
	}

	c.transferMu.Lock()
	if c.isClosing() {
		c.transferMu.Unlock()
		c.cancelChromiumDownloadAsync(params.GUID)
		return
	}
	if c.activeTransferID != "" {
		c.transferMu.Unlock()
		c.cancelChromiumDownloadAsync(params.GUID)
		c.emitNotice("当前已有进行中的文件传输，已取消并发下载")
		return
	}
	scratchUsed, scratchErr := c.computeScratchBytes()
	if scratchErr != nil || scratchUsed >= c.maxSessionScratchBytes() {
		c.transferMu.Unlock()
		c.cancelChromiumDownloadAsync(params.GUID)
		c.emitNotice("会话文件暂存空间已满（上限 64 MiB），已取消下载")
		return
	}

	transferID := "trf_" + randomTransferHex(8)
	tr := &workerTransfer{
		id:         transferID,
		direction:  "download",
		stage:      "downloading",
		filename:   sanitizeDownloadFilename(params.SuggestedFilename),
		diskPath:   filepath.Join(c.downloadDir, params.GUID),
		guid:       params.GUID,
		lastEmitAt: time.Now(),
		message:    "远端下载中",
	}
	if c.transfers == nil {
		c.transfers = make(map[string]*workerTransfer)
	}
	if c.downloadsByGUID == nil {
		c.downloadsByGUID = make(map[string]*workerTransfer)
	}
	c.transfers[transferID] = tr
	c.downloadsByGUID[params.GUID] = tr
	c.activeTransferID = transferID
	cp := *tr
	c.transferMu.Unlock()
	c.emitTransferEvent(&cp)
}

func (c *sessionController) handleDownloadProgress(ev CDPEvent) {
	var params struct {
		GUID          string  `json:"guid"`
		TotalBytes    float64 `json:"totalBytes"`
		ReceivedBytes float64 `json:"receivedBytes"`
		State         string  `json:"state"` // inProgress | completed | canceled
	}
	if err := json.Unmarshal(ev.Params, &params); err != nil || params.GUID == "" {
		return
	}
	maxFile := c.maxFileBytes()
	maxScratch := c.maxSessionScratchBytes()

	c.transferMu.Lock()
	tr := c.downloadsByGUID[params.GUID]
	if tr == nil {
		c.transferMu.Unlock()
		if params.State == "inProgress" {
			c.cancelChromiumDownloadAsync(params.GUID)
		}
		return
	}
	if tr.stage != "downloading" {
		c.transferMu.Unlock()
		return
	}

	received := int64(params.ReceivedBytes)
	if received < 0 {
		received = 0
	}
	total := int64(params.TotalBytes)
	if total < 0 {
		total = 0
	}
	// Check actual disk bytes too so unknown-length or chunked streams can never bypass limits.
	diskBytes := int64(0)
	if st, err := os.Lstat(tr.diskPath); err == nil && st.Mode().IsRegular() {
		diskBytes = st.Size()
	} else if st, err := os.Lstat(tr.diskPath + ".crdownload"); err == nil && st.Mode().IsRegular() {
		diskBytes = st.Size()
	}
	observed := received
	if diskBytes > observed {
		observed = diskBytes
	}
	scratchUsed, scratchErr := c.computeScratchBytes()
	effectiveScratch := scratchUsed
	if observed > diskBytes {
		effectiveScratch += observed - diskBytes
	}

	if scratchErr != nil || observed > maxFile || (total > 0 && total > maxFile) || effectiveScratch > maxScratch {
		guid := tr.guid
		diskPath := tr.diskPath
		tr.stage = "failed"
		tr.bytesDone = observed
		tr.bytesTotal = total
		tr.message = fmt.Sprintf("下载文件超过上限（单文件 ≤ %d MiB，会话暂存 ≤ %d MiB）", c.site.Capabilities.MaxFileMiB, browserproto.DefaultSessionScratchMiB)
		if c.activeTransferID == tr.id {
			c.activeTransferID = ""
		}
		cp := *tr
		c.transferMu.Unlock()
		c.cancelChromiumDownloadAsync(guid)
		removeDownloadArtifacts(diskPath)
		c.emitTransferEvent(&cp)
		return
	}

	switch params.State {
	case "canceled":
		diskPath := tr.diskPath
		tr.stage = "cancelled"
		tr.message = "远端下载已取消"
		if c.activeTransferID == tr.id {
			c.activeTransferID = ""
		}
		cp := *tr
		c.transferMu.Unlock()
		removeDownloadArtifacts(diskPath)
		c.emitTransferEvent(&cp)
		return

	case "completed":
		st, statErr := verifyStagedRegularFile(tr.diskPath, c.downloadDir)
		if statErr != nil || st.Size() > maxFile || scratchUsed > maxScratch {
			diskPath := tr.diskPath
			tr.stage = "failed"
			tr.message = "已完成下载校验失败或超过大小上限"
			if c.activeTransferID == tr.id {
				c.activeTransferID = ""
			}
			cp := *tr
			c.transferMu.Unlock()
			removeDownloadArtifacts(diskPath)
			c.emitTransferEvent(&cp)
			return
		}
		tr.bytesDone = st.Size()
		tr.bytesTotal = st.Size()
		tr.stage = "ready"
		tr.expiresAt = time.Now().Add(downloadReadyTTL)
		tr.message = "可保存到本地"
		if c.activeTransferID == tr.id {
			c.activeTransferID = ""
		}
		cp := *tr
		c.transferMu.Unlock()
		c.emitTransferEvent(&cp)
		return

	default: // inProgress
		tr.bytesDone = observed
		tr.bytesTotal = total
		now := time.Now()
		var emitSnap *workerTransfer
		if now.Sub(tr.lastEmitAt) >= 200*time.Millisecond || tr.bytesDone-tr.lastEmitBytes >= 256<<10 {
			tr.lastEmitAt = now
			tr.lastEmitBytes = tr.bytesDone
			cp := *tr
			emitSnap = &cp
		}
		c.transferMu.Unlock()
		if emitSnap != nil {
			c.emitTransferEvent(emitSnap)
		}
	}
}

func (c *sessionController) handleDownloadRead(p browserproto.DownloadReadPayload) (browserproto.TransferChunkPayload, error) {
	if !c.site.Capabilities.AllowDownload {
		return browserproto.TransferChunkPayload{}, errTransferCapabilityDisabled
	}
	if p.TransferID == "" || p.Offset < 0 {
		return browserproto.TransferChunkPayload{}, errTransferInvalid
	}
	maxRead := p.MaxBytes
	if maxRead <= 0 || maxRead > defaultReadChunkBytes {
		maxRead = defaultReadChunkBytes
	}

	c.transferMu.Lock()
	if c.isClosing() {
		c.transferMu.Unlock()
		return browserproto.TransferChunkPayload{}, errors.New("远程浏览器会话正在关闭")
	}
	tr := c.transfers[p.TransferID]
	if tr == nil || tr.direction != "download" || tr.stage != "ready" {
		c.transferMu.Unlock()
		return browserproto.TransferChunkPayload{}, errTransferInvalid
	}
	if time.Now().After(tr.expiresAt) {
		diskPath := tr.diskPath
		tr.stage = "cancelled"
		tr.message = "下载链接已过期"
		c.transferMu.Unlock()
		removeDownloadArtifacts(diskPath)
		return browserproto.TransferChunkPayload{}, errTransferInvalid
	}
	diskPath := tr.diskPath
	filename := tr.filename
	c.transferMu.Unlock()

	st, err := verifyStagedRegularFile(diskPath, c.downloadDir)
	if err != nil {
		return browserproto.TransferChunkPayload{}, errTransferInvalid
	}
	totalSize := st.Size()
	if p.Offset > totalSize {
		return browserproto.TransferChunkPayload{}, errTransferInvalid
	}
	f, err := os.Open(diskPath)
	if err != nil {
		return browserproto.TransferChunkPayload{}, errTransferInvalid
	}
	defer f.Close()

	if totalSize == 0 || p.Offset == totalSize {
		return browserproto.TransferChunkPayload{
			TransferID: p.TransferID,
			Seq:        uint64(p.Offset),
			Data:       nil,
			Final:      true,
			BytesDone:  totalSize,
			BytesTotal: totalSize,
			Filename:   filename,
		}, nil
	}

	toRead := int64(maxRead)
	if rem := totalSize - p.Offset; rem < toRead {
		toRead = rem
	}
	buf := make([]byte, toRead)
	n, rerr := f.ReadAt(buf, p.Offset)
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return browserproto.TransferChunkPayload{}, rerr
	}
	nextOff := p.Offset + int64(n)
	return browserproto.TransferChunkPayload{
		TransferID: p.TransferID,
		Seq:        uint64(p.Offset),
		Data:       buf[:n],
		Final:      nextOff >= totalSize,
		BytesDone:  nextOff,
		BytesTotal: totalSize,
		Filename:   filename,
	}, nil
}

// handleCancelTransfer idempotently cancels an in-flight upload or download (or removes a
// staged completed download). If an upload was already delivered to the webpage, it cannot
// undo the remote business form and leaves stage="delivered" unchanged (§8).
func (c *sessionController) handleCancelTransfer(p browserproto.CancelTransferPayload) error {
	if p.TransferID == "" {
		return nil
	}
	var (
		cancelGUID string
		emitSnap   *workerTransfer
	)
	c.transferMu.Lock()
	tr := c.transfers[p.TransferID]
	if tr == nil {
		c.transferMu.Unlock()
		return nil
	}
	switch tr.direction {
	case "upload":
		if tr.stage == "uploading" {
			if tr.file != nil {
				_ = tr.file.Close()
				tr.file = nil
			}
			if tr.stagingDir != "" {
				_ = os.RemoveAll(tr.stagingDir)
			}
			tr.stage = "cancelled"
			tr.message = "上传已取消"
			if c.activeTransferID == tr.id {
				c.activeTransferID = ""
			}
			cp := *tr
			emitSnap = &cp
		}
	case "download":
		if tr.stage == "downloading" || tr.stage == "ready" {
			if tr.stage == "downloading" {
				cancelGUID = tr.guid
			}
			removeDownloadArtifacts(tr.diskPath)
			tr.stage = "cancelled"
			tr.message = "下载已取消并清理暂存文件"
			if c.activeTransferID == tr.id {
				c.activeTransferID = ""
			}
			cp := *tr
			emitSnap = &cp
		}
	}
	c.transferMu.Unlock()

	if cancelGUID != "" {
		c.cancelChromiumDownloadAsync(cancelGUID)
	}
	if emitSnap != nil {
		c.emitTransferEvent(emitSnap)
	}
	return nil
}

func transferIPCErrorCode(err error) string {
	switch {
	case errors.Is(err, errTransferCapabilityDisabled):
		return browserproto.CodeCapabilityDisabled
	case errors.Is(err, errTransferChooserInvalid):
		return browserproto.CodeChooserInvalid
	case errors.Is(err, errTransferTooLarge):
		return browserproto.CodeFileTooLarge
	case errors.Is(err, errTransferCancelled):
		return browserproto.CodeTransferCancelled
	case errors.Is(err, errTransferInvalid), errors.Is(err, errTransferBusy):
		return browserproto.CodeTransferInvalid
	default:
		if err != nil && containsAnyFold(err.Error(), "代次", "epoch", "stale") {
			return browserproto.CodeStaleEpoch
		}
		return browserproto.CodeInvalidRequest
	}
}
