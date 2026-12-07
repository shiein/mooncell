package agentapp

import (
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	maxCachedHistoryArchives = 2
	maxDecodedHistoryArchive = 1 << 30
	historyArchiveIdleTTL    = 2 * time.Minute
)

type historyArchiveKey struct {
	id      string
	size    int64
	modTime int64
	sample  [32]byte
}

type cachedHistoryArchive struct {
	ready chan struct{}
	file  *os.File
	size  int64
	used  time.Time
	err   error
	timer *time.Timer
}

// 归档按文件版本共享一次解压结果。缓存最多保留两个归档，读取者各持独立文件描述符。
type historyArchiveCache struct {
	mu      sync.Mutex
	entries map[historyArchiveKey]*cachedHistoryArchive
}

func (cache *historyArchiveCache) open(ctx context.Context, archive logHistoryFile, raw *os.File) (*os.File, int64, error) {
	key := historyArchiveKey{archive.ID, archive.Size, archive.info.ModTime().UnixNano(), archive.sample}
	for {
		cache.mu.Lock()
		if entry := cache.entries[key]; entry != nil {
			if entry.file != nil {
				entry.used = time.Now()
				reader, err := duplicateHistoryFile(entry.file)
				cache.mu.Unlock()
				return reader, entry.size, err
			}
			cache.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, 0, ctx.Err()
			case <-entry.ready:
				if entry.err != nil && !errors.Is(entry.err, context.Canceled) && !errors.Is(entry.err, context.DeadlineExceeded) {
					return nil, 0, entry.err
				}
				continue
			}
		}
		if len(cache.entries) >= maxCachedHistoryArchives {
			var oldest *cachedHistoryArchive
			var oldestKey historyArchiveKey
			for storedKey, stored := range cache.entries {
				if stored.file != nil && (oldest == nil || stored.used.Before(oldest.used)) {
					oldest, oldestKey = stored, storedKey
				}
			}
			if oldest == nil {
				cache.mu.Unlock()
				return nil, 0, historyError(http.StatusTooManyRequests, "正在解压其它日志归档，请稍后重试")
			}
			cache.evict(oldestKey, oldest)
		}
		if cache.entries == nil {
			cache.entries = make(map[historyArchiveKey]*cachedHistoryArchive)
		}
		entry := &cachedHistoryArchive{ready: make(chan struct{}), used: time.Now()}
		cache.entries[key] = entry
		cache.mu.Unlock()

		file, size, err := inflateHistoryArchive(ctx, archive, raw)
		cache.mu.Lock()
		entry.file, entry.size, entry.err = file, size, err
		close(entry.ready)
		if err != nil {
			delete(cache.entries, key)
			cache.mu.Unlock()
			return nil, 0, err
		}
		entry.used = time.Now()
		entry.timer = time.AfterFunc(historyArchiveIdleTTL, func() { cache.expireIdle(key, entry) })
		reader, err := duplicateHistoryFile(file)
		cache.mu.Unlock()
		return reader, size, err
	}
}

func (cache *historyArchiveCache) expireIdle(key historyArchiveKey, entry *cachedHistoryArchive) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.entries[key] != entry {
		return
	}
	if remaining := time.Until(entry.used.Add(historyArchiveIdleTTL)); remaining > 0 {
		entry.timer.Reset(remaining)
		return
	}
	cache.evict(key, entry)
}

// Caller owns cache.mu. Active readers hold their own descriptors.
func (cache *historyArchiveCache) evict(key historyArchiveKey, entry *cachedHistoryArchive) {
	delete(cache.entries, key)
	entry.timer.Stop()
	_ = entry.file.Close()
}

func duplicateHistoryFile(file *os.File) (*os.File, error) {
	fd, err := unix.FcntlInt(file.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), file.Name()), nil
}

func inflateHistoryArchive(ctx context.Context, archive logHistoryFile, raw *os.File) (*os.File, int64, error) {
	src, err := gzip.NewReader(io.NewSectionReader(raw, 0, archive.Size))
	if err != nil {
		return nil, 0, err
	}
	defer src.Close()
	dest, err := os.CreateTemp("", "mooncell-history-*")
	if err != nil {
		return nil, 0, err
	}
	// Unix 上先 unlink 后使用句柄，退出、自更新或淘汰后内核会回收临时文件。
	if err := os.Remove(dest.Name()); err != nil {
		dest.Close()
		return nil, 0, err
	}
	size, err := io.Copy(dest, io.LimitReader(historyContextReader{ctx, src}, maxDecodedHistoryArchive+1))
	if err == nil && size > maxDecodedHistoryArchive {
		err = historyError(http.StatusRequestEntityTooLarge, "归档解压后超过 1 GiB 历史查询上限")
	}
	if err == nil {
		err = archive.verify(raw)
	}
	if err != nil {
		dest.Close()
		return nil, 0, err
	}
	return dest, size, nil
}
