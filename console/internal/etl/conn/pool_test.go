package conn

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPoolInvalidatesConnectionOpeningConcurrently(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		name := "update"
		if deleted {
			name = "delete"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			old := Config{ID: "conn", DBType: "sqlite", Database: filepath.Join(dir, "old.db")}
			fresh := Config{ID: "conn", DBType: "sqlite", Database: filepath.Join(dir, "new.db")}
			started, proceed := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			notFound := errors.New("fixture connection deleted")
			pool := NewPool(func(ctx context.Context, _ string) (Config, string, error) {
				if calls.Add(1) == 1 {
					close(started)
					select {
					case <-proceed:
						return old, "", nil
					case <-ctx.Done():
						return Config{}, "", ctx.Err()
					}
				}
				if deleted {
					return Config{}, "", notFound
				}
				return fresh, "", nil
			})
			defer pool.Close()
			done := make(chan error, 1)
			go func() {
				h, err := pool.Get(t.Context(), old.ID)
				if err == nil && h.Config.Database != fresh.Database {
					err = errors.New("in-flight opener returned the old database")
				}
				done <- err
			}()
			<-started
			pool.Invalidate(old.ID)
			close(proceed)
			if err := <-done; (deleted && !errors.Is(err, notFound)) || (!deleted && err != nil) {
				t.Fatalf("并发打开返回 %v", err)
			}
			h, err := pool.Get(t.Context(), old.ID)
			if deleted {
				if !errors.Is(err, notFound) {
					t.Fatalf("删除后获取返回 %+v, %v", h, err)
				}
			} else if err != nil || h.Config.Database != fresh.Database {
				t.Fatalf("切换后获取返回 %+v, %v", h, err)
			}
		})
	}
}

func TestPoolProbeUsesCurrentConnection(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{ID: "conn", DBType: "sqlite", Database: filepath.Join(dir, "old.db")}
	pool := NewPool(func(context.Context, string) (Config, string, error) { return cfg, "", nil })
	defer pool.Close()
	ctx := t.Context()
	for _, column := range []string{"old_col", "new_col"} {
		h, err := pool.Get(ctx, cfg.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.DB.ExecContext(ctx, "CREATE TABLE src ("+h.Dialect.Quote(column)+" INTEGER)"); err != nil {
			t.Fatal(err)
		}
		schema, err := pool.Probe(ctx, cfg.ID, "SELECT * FROM src", nil)
		if err != nil || schema.Field(0).Name != column {
			t.Fatalf("探测仍使用旧库元数据：%v, %v", schema, err)
		}
		pool.Invalidate(cfg.ID)
		cfg.Database = filepath.Join(dir, "new.db")
	}
}

func TestDMConnectionRefusesUnenforceableSSL(t *testing.T) {
	cfg := Config{DBType: "dm", SSLMode: "require"}
	if dsn, err := (dm{}).DSN(cfg, ""); err == nil || dsn != "" {
		t.Fatal("不支持的 SSL 要求不得生成连接串")
	}
	if result := Test(t.Context(), cfg, ""); result.OK || !strings.Contains(result.Error, "达梦连接不支持强制 SSL 加密") {
		t.Fatalf("连接测试返回 %+v", result)
	}
	cfg.SSLMode = "disable"
	if _, err := (dm{}).DSN(cfg, ""); err != nil {
		t.Fatalf("使用服务器策略应保留支持：%v", err)
	}
}

func TestInvalidationRetainsLeasedHandleUntilRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "original.db")
	p := NewPool(func(_ context.Context, id string) (Config, string, error) {
		return Config{ID: id, DBType: "sqlite", Database: path}, "", nil
	})
	defer p.Close()
	ctx, release := p.Lease(t.Context())
	defer release()
	old, err := p.Get(ctx, "c")
	if err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(t.TempDir(), "replacement.db")
	p.Invalidate("c")
	leased, err := p.Get(ctx, "c")
	if err != nil || leased != old {
		t.Fatalf("lease lost its original connection: %v", err)
	}
	if err := old.DB.PingContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	next, err := p.Get(t.Context(), "c")
	if err != nil || next == old {
		t.Fatalf("new operation did not use updated config: %v", err)
	}
	release()
	if err := old.DB.PingContext(t.Context()); err == nil {
		t.Fatal("retired handle should close after the last lease")
	}
}
