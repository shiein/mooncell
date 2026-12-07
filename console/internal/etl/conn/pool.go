package conn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	_ "gitea.com/kingbase/gokb"        // "kingbase"
	_ "gitee.com/chunanyong/dm"        // "dm"
	_ "github.com/go-sql-driver/mysql" // "mysql"
	_ "github.com/jackc/pgx/v5/stdlib" // "pgx"
	_ "modernc.org/sqlite"             // "sqlite"（仅测试方言）

	"mooncell/console/internal/etl/core"
)

// Resolver 按连接 ID 取配置与明文密码（由 service 从 store + secret 解出）。
type Resolver func(ctx context.Context, id string) (Config, string, error)

// Handle 是一个可用连接：配置 + 方言 + 连接池。调用方不得 Close DB。
type Handle struct {
	Config  Config
	Dialect Dialect
	DB      *sql.DB
}

// Location 返回连接时区。
func (h *Handle) Location() *time.Location { return h.Config.Options.Location() }

// Pool 按连接 ID 缓存 *sql.DB。连接配置变更/删除时由 service 调 Invalidate。
type Pool struct {
	resolve    Resolver
	mu         sync.Mutex
	entries    map[string]*poolEntry
	closed     bool
	probeMu    sync.Mutex
	probeCache map[probeKey]probeEntry
}

type poolEntry struct {
	handle  *Handle
	users   int
	retired bool
}

type poolLeaseKey struct{}
type poolLease struct {
	pool    *Pool
	entries map[string]*poolEntry
}

// Lease pins a connection version for an execution or metadata request.
func (p *Pool) Lease(ctx context.Context) (context.Context, func()) {
	lease := &poolLease{pool: p, entries: map[string]*poolEntry{}}
	return context.WithValue(ctx, poolLeaseKey{}, lease), func() {
		p.mu.Lock()
		var closing []*Handle
		for _, entry := range lease.entries {
			entry.users--
			if entry.users == 0 && entry.retired {
				closing = append(closing, entry.handle)
			}
		}
		lease.entries = nil
		p.mu.Unlock()
		for _, handle := range closing {
			_ = handle.DB.Close()
		}
	}
}

// NewPool 创建连接池。
func NewPool(resolve Resolver) *Pool {
	return &Pool{
		resolve:    resolve,
		entries:    map[string]*poolEntry{},
		probeCache: map[probeKey]probeEntry{},
	}
}

// Get 返回连接（首次使用时打开并 Ping）。
func (p *Pool) Get(ctx context.Context, id string) (*Handle, error) {
	lease, _ := ctx.Value(poolLeaseKey{}).(*poolLease)
	if lease != nil && lease.pool != p {
		lease = nil
	}
	pin := func(entry *poolEntry) {
		if lease != nil && lease.entries != nil && lease.entries[id] == nil {
			entry.users++
			lease.entries[id] = entry
		}
	}
	for ctx.Err() == nil {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, errors.New("连接池已关闭")
		}
		if lease != nil {
			if lease.entries == nil {
				p.mu.Unlock()
				return nil, errors.New("连接租约已结束")
			}
			if entry := lease.entries[id]; entry != nil {
				p.mu.Unlock()
				return entry.handle, nil
			}
		}
		entry := p.entries[id]
		if entry == nil {
			entry = &poolEntry{}
			p.entries[id] = entry
		}
		if h := entry.handle; h != nil {
			pin(entry)
			p.mu.Unlock()
			return h, nil
		}
		p.mu.Unlock()

		cfg, password, err := p.resolve(ctx, id)
		var h *Handle
		if err == nil {
			h, err = Open(ctx, cfg, password)
		}
		p.mu.Lock()
		current := p.entries[id] == entry
		cached := entry.handle
		if current && cached == nil {
			if err != nil {
				delete(p.entries, id)
			} else {
				entry.handle = h
				pin(entry)
			}
			p.mu.Unlock()
			return h, err
		}
		if current && cached != nil {
			pin(entry)
		}
		p.mu.Unlock()
		if h != nil {
			_ = h.DB.Close()
		}
		if current {
			return cached, nil
		}
		// 打开期间配置已失效或被关闭，丢弃旧结果并按当前配置重新获取。
	}
	return nil, ctx.Err()
}

// Invalidate 让新请求使用新配置；已借用的旧池在最后一个调用方退出时关闭。
func (p *Pool) Invalidate(id string) {
	p.mu.Lock()
	entry := p.entries[id]
	delete(p.entries, id)
	closeNow := entry != nil && entry.users == 0
	if entry != nil {
		entry.retired = true
	}
	p.mu.Unlock()
	if entry != nil && entry.handle != nil {
		p.evictProbeHandle(entry.handle)
		if closeNow {
			_ = entry.handle.DB.Close()
		}
	}
}

// Close 关闭全部连接。
func (p *Pool) Close() {
	p.mu.Lock()
	p.closed = true
	entries := p.entries
	p.entries = nil
	p.mu.Unlock()
	p.probeMu.Lock()
	p.probeCache = nil
	p.probeMu.Unlock()
	for _, entry := range entries {
		if entry.handle != nil {
			_ = entry.handle.DB.Close()
		}
	}
}

// Open 按配置打开并验证连接（不入池，测试连接也用它）。
func Open(ctx context.Context, cfg Config, password string) (*Handle, error) {
	d, ok := Get(cfg.DBType)
	if !ok {
		return nil, fmt.Errorf("不支持的数据库类型 %q", cfg.DBType)
	}
	dsn, err := d.DSN(cfg, password)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open(d.DriverName(), dsn)
	if err != nil {
		return nil, errors.New("打开连接失败") // 不回显 DSN
	}
	maxOpen := cfg.Options.MaxOpenConns
	if maxOpen <= 0 {
		maxOpen = 8
	}
	if d.ID() == "sqlite" {
		maxOpen = 1
	}
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(min(2, maxOpen))
	db.SetConnMaxLifetime(30 * time.Minute)
	db.SetConnMaxIdleTime(5 * time.Minute)
	pctx, cancel := context.WithTimeout(ctx, cfg.Options.connectTimeout())
	defer cancel()
	if err := db.PingContext(pctx); err != nil {
		db.Close()
		return nil, SanitizeError(err, password)
	}
	return &Handle{Config: cfg, Dialect: d, DB: db}, nil
}

// TestResult 是连接测试结果。
type TestResult struct {
	OK        bool   `json:"ok"`
	Version   string `json:"version,omitempty"`
	LatencyMs int64  `json:"latencyMs"`
	Error     string `json:"error,omitempty"`
}

// Test 打开连接、查询版本后关闭。
func Test(ctx context.Context, cfg Config, password string) TestResult {
	start := time.Now()
	h, err := Open(ctx, cfg, password)
	if err != nil {
		return TestResult{Error: err.Error(), LatencyMs: time.Since(start).Milliseconds()}
	}
	defer h.DB.Close()
	var version string
	if err := h.DB.QueryRowContext(ctx, h.Dialect.VersionSQL()).Scan(&version); err != nil {
		return TestResult{Error: SanitizeError(err, password).Error(), LatencyMs: time.Since(start).Milliseconds()}
	}
	return TestResult{OK: true, Version: strings.TrimSpace(version), LatencyMs: time.Since(start).Milliseconds()}
}

// SanitizeError 去掉错误文本中可能回显的密码。
func SanitizeError(err error, password string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if password != "" {
		msg = strings.ReplaceAll(msg, password, "******")
	}
	return errors.New(msg)
}

// ---------------------------------------------------------------- Env 接入

type poolKey struct{}

// EnvEntry 返回注入 core.Env 的键值。
func (p *Pool) EnvEntry() (any, any) { return poolKey{}, p }

// PoolFrom 从步骤上下文的 Env 取连接池。
func PoolFrom(env core.Env) (*Pool, error) {
	if env == nil {
		return nil, errors.New("运行环境未注入连接池")
	}
	p, ok := env.Lookup(poolKey{}).(*Pool)
	if !ok || p == nil {
		return nil, errors.New("运行环境未注入连接池")
	}
	return p, nil
}

// ---------------------------------------------------------------- 设计期探测缓存

type probeEntry struct {
	schema *core.Schema
	err    error
	at     time.Time
}

type probeKey struct {
	handle      *Handle
	query, args string
}

const probeTTL = 30 * time.Second

func (p *Pool) evictProbeHandle(h *Handle) {
	if h == nil {
		return
	}
	p.probeMu.Lock()
	for k := range p.probeCache {
		if k.handle == h {
			delete(p.probeCache, k)
		}
	}
	p.probeMu.Unlock()
}

// Probe 推导查询结果字段，带 30s 缓存：设计器每次编辑都会触发校验，避免反复打数据库。
func (p *Pool) Probe(ctx context.Context, id, query string, args []any) (*core.Schema, error) {
	h, err := p.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	key := probeKey{handle: h, query: query, args: fmt.Sprintf("%#v", args)}
	p.probeMu.Lock()
	if e, ok := p.probeCache[key]; ok && time.Since(e.at) < probeTTL {
		p.probeMu.Unlock()
		return e.schema, e.err
	}
	p.probeMu.Unlock()
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	s, err := QuerySchema(pctx, h, query, args)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	}
	p.probeMu.Lock()
	if p.probeCache == nil {
		p.probeCache = map[probeKey]probeEntry{}
	}
	if len(p.probeCache) > 512 { // 简单上限，防止无界增长
		p.probeCache = map[probeKey]probeEntry{}
	}
	p.probeCache[key] = probeEntry{schema: s, err: err, at: time.Now()}
	p.probeMu.Unlock()
	return s, err
}
