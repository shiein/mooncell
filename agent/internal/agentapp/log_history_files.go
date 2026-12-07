package agentapp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

type logHistoryFile struct {
	historyFileInfo
	dir    string
	info   fs.FileInfo
	sample [32]byte
	roots  []string
}

var (
	numberedLogRotation = regexp.MustCompile(`^\.[0-9]+$`)
	datedLogRotation    = regexp.MustCompile(`^[-.](?:[0-9]{8}(?:[-_.][0-9]{4,6})?|[0-9]{4}-[0-9]{2}-[0-9]{2}(?:[-_T][0-9]{2}[-:][0-9]{2}[-:][0-9]{2}(?:\.[0-9]{3})?)?)(?:\.[0-9]+)?$`)
	pm2LogRotation      = regexp.MustCompile(`^__[0-9]{4}-[0-9]{2}-[0-9]{2}(?:_[0-9]{2}-[0-9]{2}-[0-9]{2})?(?:-[0-9]+)?\.log$`)
	pm2LogNameUnsafe    = regexp.MustCompile(`[^a-zA-Z0-9.-]`)
)

func isLogRotation(base, name string) bool {
	name = strings.TrimSuffix(name, ".gz")
	if suffix, ok := strings.CutPrefix(name, base); ok &&
		(numberedLogRotation.MatchString(suffix) || datedLogRotation.MatchString(suffix)) {
		return true
	}
	extension := filepath.Ext(base)
	if extension != "" {
		suffix, ok := strings.CutPrefix(name, strings.TrimSuffix(base, extension))
		if ok && strings.HasSuffix(suffix, extension) && datedLogRotation.MatchString(strings.TrimSuffix(suffix, extension)) {
			return true
		}
		return ok && extension == ".log" && pm2LogRotation.MatchString(suffix)
	}
	return false
}

func pm2DefaultHistoryDir() string {
	home := os.Getenv("PM2_HOME")
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		home = filepath.Join(userHome, ".pm2")
	}
	dir, err := filepath.Abs(filepath.Join(home, "logs"))
	if err != nil {
		return ""
	}
	return dir
}

func (a *agent) historyLogRoots(src historySource, path string) []string {
	if src.kind == "nohup" {
		return a.nohupReadLogRoots(src.binPath, path)
	}
	// PM2 正在跟踪的同名进程可读自己的默认 stdout/stderr 文件。自定义文件继续走 log_roots。
	if src.kind == "pm2-out" || src.kind == "pm2-err" {
		dir := pm2DefaultHistoryDir()
		name := filepath.Base(path)
		if dir != "" && filepath.Dir(filepath.Clean(path)) == dir &&
			isPM2DefaultHistoryName(src, name) && !isSymlinkPath(dir) && !isSymlinkPath(path) {
			return []string{dir}
		}
	}
	return a.cfg.Paths.LogRoots
}

func isPM2DefaultHistoryName(src historySource, name string) bool {
	stem, ok := strings.CutSuffix(name, ".log")
	if !ok {
		return false
	}
	streams := []string{"out"}
	if src.kind == "pm2-err" {
		streams = []string{"error", "err"}
	}
	for _, appName := range []string{src.pm2Name, pm2LogNameUnsafe.ReplaceAllString(src.pm2Name, "-")} {
		for _, stream := range streams {
			base := appName + "-" + stream
			if stem == base {
				return true
			}
			if suffix, ok := strings.CutPrefix(stem, base+"-"); ok {
				id, err := strconv.Atoi(suffix)
				if err == nil && id >= 0 && strconv.Itoa(id) == suffix {
					return true
				}
			}
		}
	}
	return false
}

func (a *agent) historyBasePaths(ctx context.Context, src historySource) ([]string, error) {
	switch src.kind {
	case "file":
		return []string{src.path}, nil
	case "nohup":
		if !filepath.IsAbs(src.binPath) || !withinRoots(src.binPath, a.cfg.Paths.DeployRoots) {
			return nil, historyError(http.StatusForbidden, "nohup 制品路径不在 deploy_roots 内")
		}
		return []string{nohupResolvedLogPath(src.binPath)}, nil
	case "pm2-out", "pm2-err":
		out, err := exec.CommandContext(ctx, "pm2", "jlist").Output()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			return nil, fmt.Errorf("读取 PM2 进程日志配置失败: %w", err)
		}
		return pm2HistoryPaths(out, src.pm2Name, src.kind)
	default:
		return nil, nil
	}
}

func pm2HistoryPaths(data []byte, name, kind string) ([]string, error) {
	var processes []pm2Proc
	if err := json.Unmarshal(data, &processes); err != nil {
		return nil, errors.New("解析 PM2 进程日志配置失败")
	}
	paths := []string{}
	for _, process := range processes {
		if process.Name != name {
			continue
		}
		path := process.Pm2Env.PmOutLog
		if kind == "pm2-err" {
			path = process.Pm2Env.PmErrLog
		}
		if path != "" && path != "/dev/null" && !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

// 先把目录限定在配置的日志根下，再用 os.Root 打开其中的文件。归档只能来自同目录的受支持名称。
func openHistoryDir(dir string, roots []string) (*os.Root, error) {
	realDir := resolveExisting(dir)
	for _, allowed := range roots {
		base, err := filepath.Abs(allowed)
		if err != nil {
			continue
		}
		base = resolveExisting(base)
		relative, err := filepath.Rel(base, realDir)
		if err != nil || !filepath.IsLocal(relative) {
			continue
		}
		root, err := os.OpenRoot(base)
		if err != nil {
			return nil, err
		}
		child, err := root.OpenRoot(relative)
		root.Close()
		return child, err
	}
	return nil, historyError(http.StatusForbidden, "日志目录不在 Agent 的 log_roots 内")
}

func openHistoryRegular(root *os.Root, name string) (*os.File, fs.FileInfo, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && info.Mode().IsRegular() {
		return f, info, nil
	}
	f.Close()
	if err != nil {
		return nil, nil, err
	}
	return nil, nil, historyError(http.StatusForbidden, "历史日志源须为普通文件")
}

func historyFileSample(f *os.File, size int64) ([32]byte, error) {
	n := min(size, 128)
	var b [256]byte
	if n != 0 {
		if _, err := f.ReadAt(b[:n], 0); err != nil {
			return [32]byte{}, err
		}
		if _, err := f.ReadAt(b[128:128+n], size-n); err != nil {
			return [32]byte{}, err
		}
	}
	return sha256.Sum256(b[:]), nil
}

func (a *agent) historyFiles(ctx context.Context, src historySource) ([]logHistoryFile, []string, error) {
	paths, err := a.historyBasePaths(ctx, src)
	if err != nil {
		return nil, nil, err
	}
	files := []logHistoryFile{}
	var warnings []string
	seen := map[string]bool{}
	for _, path := range paths {
		roots := a.historyLogRoots(src, path)
		if !filepath.IsAbs(path) || !withinRoots(path, roots) {
			return nil, nil, historyError(http.StatusForbidden, "日志文件不在 Agent 允许的日志目录内")
		}
		dir := filepath.Dir(path)
		base := filepath.Base(path)
		root, err := openHistoryDir(dir, roots)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		items, notes, err := readHistoryDir(ctx, root, dir, base, seen, roots)
		root.Close()
		if err != nil {
			return nil, nil, err
		}
		files = append(files, items...)
		warnings = append(warnings, notes...)
	}
	// 普通文件缺少统一时间字段。归档按修改时间排列，正在写入的文件放在最后。
	slices.SortFunc(files, func(a, b logHistoryFile) int {
		if a.Current != b.Current {
			if a.Current {
				return 1
			}
			return -1
		}
		if order := a.info.ModTime().Compare(b.info.ModTime()); order != 0 {
			return order
		}
		order := strings.Compare(a.Name, b.Name)
		if order == 0 {
			order = strings.Compare(a.ID, b.ID)
		}
		return order
	})
	return files, warnings, nil
}

func readHistoryDir(ctx context.Context, root *os.Root, dir, base string, seen map[string]bool, roots []string) ([]logHistoryFile, []string, error) {
	children, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, nil, err
	}
	var files []logHistoryFile
	var warnings []string
	for _, child := range children {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		name := child.Name()
		current := name == base
		if !current && !isLogRotation(base, name) {
			continue
		}
		if !child.Type().IsRegular() && !current {
			warnings = append(warnings, fmt.Sprintf("已跳过非常规归档 %s", name))
			continue
		}
		key := filepath.Join(dir, name)
		if seen[key] {
			continue
		}
		f, info, err := openHistoryRegular(root, name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			if current {
				return nil, nil, fmt.Errorf("无法读取日志文件 %s: %w", name, err)
			}
			warnings = append(warnings, fmt.Sprintf("已跳过无法读取的归档 %s", name))
			continue
		}
		sample, err := historyFileSample(f, info.Size())
		f.Close()
		if err != nil {
			if current {
				return nil, nil, errHistoryChanged
			}
			warnings = append(warnings, fmt.Sprintf("已跳过读取期间变化的归档 %s", name))
			continue
		}
		identity := key
		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			identity = fmt.Sprintf("%s\x00%d\x00%d", key, stat.Dev, stat.Ino)
		}
		files = append(files, logHistoryFile{
			historyFileInfo: historyFileInfo{
				ID: fmt.Sprintf("%x", sha256.Sum256([]byte(identity))), Name: name, Size: info.Size(), Current: current,
			},
			dir: dir, roots: roots, info: info, sample: sample,
		})
		seen[key] = true
	}
	return files, warnings, nil
}

func (s logHistoryFile) verify(f *os.File) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(s.info, info) || info.Size() < s.Size ||
		(!s.Current && (info.Size() != s.Size || !info.ModTime().Equal(s.info.ModTime()))) {
		return errHistoryChanged
	}
	sample, err := historyFileSample(f, s.Size)
	if err != nil || sample != s.sample {
		return errHistoryChanged
	}
	return nil
}

type historyContextReader struct {
	ctx context.Context
	io.Reader
}

func (r historyContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func (s logHistoryFile) reader(ctx context.Context, f *os.File, offset int64, cache *historyArchiveCache) (*io.SectionReader, func(), error) {
	if !strings.HasSuffix(s.Name, ".gz") {
		if offset > s.Size {
			return nil, nil, errHistoryChanged
		}
		return io.NewSectionReader(f, offset, s.Size-offset), func() {}, nil
	}
	decoded, size, err := cache.open(ctx, s, f)
	if err != nil {
		return nil, nil, err
	}
	if offset > size {
		decoded.Close()
		return nil, nil, errHistoryChanged
	}
	return io.NewSectionReader(decoded, offset, size-offset), func() { decoded.Close() }, nil
}

// 长行按块匹配，保留展示前缀。行号仍按物理换行计算。
func nextHistoryLine(ctx context.Context, r *bufio.Reader, needle []byte) (text string, size int64, matched, truncated bool, err error) {
	var preview []byte
	var overlap []byte
	matched = len(needle) == 0
	for {
		if err := ctx.Err(); err != nil {
			return "", 0, false, false, err
		}
		part, readErr := r.ReadSlice('\n')
		size += int64(len(part))
		if readErr != bufio.ErrBufferFull {
			part = bytes.TrimSuffix(bytes.TrimSuffix(part, []byte{'\n'}), []byte{'\r'})
		}
		count := min(len(part), historyPreview-len(preview))
		preview = append(preview, part[:count]...)
		truncated = truncated || count < len(part)
		if !matched {
			window := append(overlap, part...)
			matched = bytes.Contains(window, needle)
			keep := min(len(needle)-1, len(window))
			overlap = append(overlap[:0], window[len(window)-keep:]...)
		}
		if readErr != bufio.ErrBufferFull {
			text := string(preview)
			if truncated {
				text = historyTextPrefix(text)
			}
			return text, size, matched, truncated, readErr
		}
	}
}

func advanceHistoryLine(pos *historyPosition, size int64) {
	if len(pos.Recent) < historyContextRows {
		pos.Recent = append(pos.Recent, pos.Offset)
	} else {
		copy(pos.Recent, pos.Recent[1:])
		pos.Recent[len(pos.Recent)-1] = pos.Offset
	}
	pos.Offset += size
	pos.Line++
}

func (s *logHistorySnapshot) readFilePage(ctx context.Context, pos historyPosition, page *historyPage, cache *historyArchiveCache) error {
	target := int64(0)
	limit := s.limit
	keyword := []byte(s.keyword)
	if pos.Anchor {
		if pos.Index >= len(s.files) {
			return errHistoryChanged
		}
		target = pos.Line
		if len(pos.Recent) != 0 {
			pos.Offset = pos.Recent[0]
			pos.Line -= int64(len(pos.Recent))
		}
		pos.Recent = nil
		limit = int(target-pos.Line) + 1 + historyContextRows
		keyword = nil
	}
	var scannedBytes int64
	for pos.Index < len(s.files) {
		file := s.files[pos.Index]
		exhausted, err := s.scanHistoryFile(ctx, file, &pos, page, keyword, target, limit, &scannedBytes, cache)
		if err != nil {
			return err
		}
		if target != 0 {
			if !slices.ContainsFunc(page.Items, func(row historyRow) bool { return row.Target }) {
				return errHistoryChanged
			}
			return nil
		}
		if exhausted {
			pos = historyPosition{Index: pos.Index + 1, Line: 1}
		}
		if len(page.Items) >= limit || page.Scanned >= historyScanRows || scannedBytes >= historyScanBytes {
			if pos.Index < len(s.files) {
				page.Next = s.position(pos)
			}
			return nil
		}
	}
	return nil
}

func (s *logHistorySnapshot) scanHistoryFile(ctx context.Context, file logHistoryFile, pos *historyPosition, page *historyPage, keyword []byte, target int64, limit int, scannedBytes *int64, cache *historyArchiveCache) (bool, error) {
	root, err := openHistoryDir(file.dir, file.roots)
	if err != nil {
		return false, errHistoryChanged
	}
	defer root.Close()
	f, _, err := openHistoryRegular(root, file.Name)
	if err != nil {
		return false, errHistoryChanged
	}
	defer f.Close()
	if err := file.verify(f); err != nil {
		return false, err
	}
	content, closeReader, err := file.reader(ctx, f, pos.Offset, cache)
	if err != nil {
		return false, err
	}
	defer closeReader()
	reader := bufio.NewReaderSize(content, 32<<10)
	end := pos.Offset + content.Size()
	exhausted := false
	for len(page.Items) < limit && (target != 0 || page.Scanned < historyScanRows && *scannedBytes < historyScanBytes) {
		text, size, match, truncated, err := nextHistoryLine(ctx, reader, keyword)
		if err != nil && !errors.Is(err, io.EOF) {
			return false, err
		}
		if size == 0 {
			exhausted = true
			break
		}
		page.Scanned++
		*scannedBytes += size
		if match && (target != 0 || pos.Line > s.afterLine) {
			row := historyRow{File: file.Name, Line: pos.Line, Level: lineLevel(text, "info"), Text: text, Truncated: truncated, Target: target == pos.Line}
			if target == 0 {
				anchor := *pos
				anchor.Anchor = true
				row.Anchor = s.position(anchor)
			}
			page.Items = append(page.Items, row)
		}
		advanceHistoryLine(pos, size)
		if errors.Is(err, io.EOF) || pos.Offset == end {
			exhausted = true
			break
		}
	}
	return exhausted, file.verify(f)
}
