package conn

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"mooncell/console/internal/etl/core"
)

func mustDialect(t *testing.T, id string) Dialect {
	t.Helper()
	d, ok := Get(id)
	if !ok {
		t.Fatalf("无方言 %s", id)
	}
	return d
}

func TestUpdateFromSQL(t *testing.T) {
	pg := mustDialect(t, "postgres")
	tab := TableRef{Schema: "public", Name: "t"}
	// PG/KB/SQLite 形态：UPDATE … SET c=m.c FROM (VALUES …) AS m(…) WHERE t.k=m.k
	// （VALUES 派生表替代 N×SELECT UNION ALL，省掉每语句 N 个 SELECT 的解析/规划开销）
	keys := []DerivedCol{{Name: "k", Cast: "bigint"}}
	set := []DerivedCol{{Name: "a", Cast: "numeric(12,2)"}, {Name: "b"}}
	q := UpdateFromSQL(pg, tab, keys, set, 2)
	want := `UPDATE "public"."t" AS t SET "a" = m."a", "b" = m."b" ` +
		`FROM (VALUES (CAST($1 AS bigint), CAST($2 AS numeric(12,2)), $3), ($4, $5, $6)) ` +
		`AS m("k", "a", "b") WHERE t."k" = m."k"`
	if q != want {
		t.Errorf("PG 派生行集 UPDATE 不符：\n%s\n期望：\n%s", q, want)
	}
	// DM/SQLite 保留 UNION ALL（不支持 AS m(列名) 的 VALUES 派生表）
	for _, id := range []string{"dm", "sqlite"} {
		dd := mustDialect(t, id)
		q = UpdateFromSQL(dd, tab, keys, set, 2)
		if strings.Contains(q, "VALUES (") {
			t.Errorf("%s 不应使用 VALUES 派生表：%s", id, q)
		}
		if !strings.Contains(q, "UNION ALL") {
			t.Errorf("%s 应保留 UNION ALL 派生行集：%s", id, q)
		}
	}
	// MySQL 形态：UPDATE … JOIN (SELECT … UNION ALL …) m ON … SET t.c=m.c
	my := mustDialect(t, "mysql")
	q = UpdateFromSQL(my, TableRef{Schema: "db", Name: "t"},
		[]DerivedCol{{Name: "k"}}, []DerivedCol{{Name: "a"}}, 2)
	want = "UPDATE `db`.`t` t JOIN (SELECT ? AS `k`, ? AS `a` UNION ALL SELECT ?, ?) m " +
		"ON t.`k` = m.`k` SET t.`a` = m.`a`"
	if q != want {
		t.Errorf("MySQL 派生行集 UPDATE 不符：\n%s\n期望：\n%s", q, want)
	}
	// 达梦首行 SELECT 需 FROM DUAL
	dmd := mustDialect(t, "dm")
	q = UpdateFromSQL(dmd, tab, []DerivedCol{{Name: "k"}}, []DerivedCol{{Name: "a"}}, 1)
	if !strings.Contains(q, "SELECT ? AS \"k\", ? AS \"a\" FROM DUAL") {
		t.Errorf("达梦派生行集应含 FROM DUAL：%s", q)
	}
	if !strings.Contains(q, ") m WHERE t.\"k\" = m.\"k\"") {
		t.Errorf("达梦 UPDATE...FROM 形态不符：%s", q)
	}
}

func TestUpsertSQL(t *testing.T) {
	pg := mustDialect(t, "postgres")
	tab := TableRef{Schema: "s", Name: "t"}
	q, ok := pg.UpsertSQL(tab, []string{"k", "v", "w"}, []string{"k"}, []string{"v", "w"}, 2, true)
	if !ok {
		t.Fatal("postgres 应支持 upsert")
	}
	want := `INSERT INTO "s"."t" ("k", "v", "w") VALUES ($1, $2, $3), ($4, $5, $6) ` +
		`ON CONFLICT ("k") DO UPDATE SET "v" = EXCLUDED."v", "w" = EXCLUDED."w"`
	if q != want {
		t.Errorf("PG upsert 不符：\n%s\n期望：\n%s", q, want)
	}
	// doUpdate=false → DO NOTHING
	q, _ = pg.UpsertSQL(tab, []string{"k", "v"}, []string{"k"}, nil, 1, false)
	if !strings.HasSuffix(q, `ON CONFLICT ("k") DO NOTHING`) {
		t.Errorf("忽略冲突应 DO NOTHING：%s", q)
	}
	// MySQL：VALUES(col) 引用待插值；doUpdate=false → key=key 空更新
	my := mustDialect(t, "mysql")
	q, ok = my.UpsertSQL(tab, []string{"k", "v"}, []string{"k"}, []string{"v"}, 1, true)
	if !ok || !strings.Contains(q, "ON DUPLICATE KEY UPDATE `v` = VALUES(`v`)") {
		t.Errorf("MySQL upsert 不符：%v %s", ok, q)
	}
	q, _ = my.UpsertSQL(tab, []string{"k", "v"}, []string{"k"}, nil, 1, false)
	if !strings.HasSuffix(q, "ON DUPLICATE KEY UPDATE `k` = `k`") {
		t.Errorf("MySQL 忽略冲突应为 key=key：%s", q)
	}
	// 达梦不支持 → ok=false 走 CASE 批量更新
	dmd := mustDialect(t, "dm")
	if _, ok := dmd.UpsertSQL(tab, []string{"k"}, []string{"k"}, nil, 1, true); ok {
		t.Error("达梦不应声明支持 upsert")
	}
}

func TestParamCast(t *testing.T) {
	// PG 系统一返回列原生类型（派生行集首行 CAST 目标）
	for _, id := range []string{"postgres", "kingbase"} {
		if got := mustDialect(t, id).ParamCast(core.Field{NativeType: "numeric(12,2)"}); got != "numeric(12,2)" {
			t.Errorf("%s 应 CAST 到列原生类型：%q", id, got)
		}
	}
	// MySQL 按逻辑类型映射 CAST 安全目标
	my := mustDialect(t, "mysql")
	cases := []struct {
		f    core.Field
		want string
	}{
		{core.Field{Kind: core.KindInteger, NativeType: "bigint"}, "SIGNED"},
		{core.Field{Kind: core.KindInteger, NativeType: "bigint unsigned"}, "UNSIGNED"},
		{core.Field{Kind: core.KindDecimal, NativeType: "decimal", Precision: 14, Scale: 2}, "DECIMAL(14,2)"},
		{core.Field{Kind: core.KindDecimal, NativeType: "decimal", Precision: -1}, "DECIMAL(65,30)"},
		{core.Field{Kind: core.KindTimestamp}, "DATETIME"},
		{core.Field{Kind: core.KindString, NativeType: "varchar(64)"}, ""},
		{core.Field{Kind: core.KindNumber}, ""},
	}
	for _, c := range cases {
		if got := my.ParamCast(c.f); got != c.want {
			t.Errorf("mysql ParamCast(%+v) = %q，期望 %q", c.f, got, c.want)
		}
	}
	// DM/SQLite 无需 CAST
	for _, id := range []string{"dm", "sqlite"} {
		if got := mustDialect(t, id).ParamCast(core.Field{Kind: core.KindInteger, NativeType: "int"}); got != "" {
			t.Errorf("%s 无需 CAST：%q", id, got)
		}
	}
}

func TestPhase4ConnRegressions(t *testing.T) {
	// UpdateRowsPerStatement 限制非 PG/KB 方言单批 256 行
	if n := UpdateRowsPerStatement(mustDialect(t, "sqlite"), 2, 1000); n != 256 {
		t.Fatalf("sqlite UpdateRowsPerStatement = %d, want 256", n)
	}
	if n := UpdateRowsPerStatement(mustDialect(t, "mysql"), 2, 1000); n != 256 {
		t.Fatalf("mysql UpdateRowsPerStatement = %d, want 256", n)
	}
	if n := UpdateRowsPerStatement(mustDialect(t, "dm"), 2, 1000); n != 256 {
		t.Fatalf("dm UpdateRowsPerStatement = %d, want 256", n)
	}
	if n := UpdateRowsPerStatement(mustDialect(t, "postgres"), 2, 1000); n != 1000 {
		t.Fatalf("postgres UpdateRowsPerStatement = %d, want 1000", n)
	}

	// ProbeSQL 处理尾部单行注释
	for _, id := range []string{"postgres", "mysql", "dm", "sqlite"} {
		ps := mustDialect(t, id).ProbeSQL("SELECT 1 -- cmt")
		if !strings.Contains(ps, "\n) mc_probe") {
			t.Fatalf("%s ProbeSQL missing newline before ): %q", id, ps)
		}
	}

	// QuerySchema 拒绝堆叠多语句
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := &Handle{Dialect: mustDialect(t, "sqlite"), DB: db}
	if _, err := QuerySchema(context.Background(), h, "SELECT 1; SELECT 2", nil); err == nil {
		t.Fatal("expected QuerySchema to reject stacked statements")
	}
	if _, err := QuerySchema(context.Background(), h, "SELECT 1 AS a -- comment\n;", nil); err != nil {
		t.Fatalf("QuerySchema single statement with trailing semicolon+comment failed: %v", err)
	}

	// Pool.Probe 不缓存 context.Canceled 且 Invalidate 清理缓存
	p := NewPool(func(context.Context, string) (Config, string, error) {
		return Config{DBType: "sqlite"}, "", nil
	})
	p.mu.Lock()
	p.entries["c1"] = &poolEntry{handle: h}
	p.mu.Unlock()
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Probe(cctx, "c1", "SELECT 1", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	p.probeMu.Lock()
	if len(p.probeCache) != 0 {
		p.probeMu.Unlock()
		t.Fatalf("canceled probe must not be cached")
	}
	p.probeMu.Unlock()
	if _, err := p.Probe(context.Background(), "c1", "SELECT 1", nil); err != nil {
		t.Fatalf("Probe failed: %v", err)
	}
	p.Invalidate("c1")
	p.probeMu.Lock()
	if len(p.probeCache) != 0 {
		p.probeMu.Unlock()
		t.Fatalf("Invalidate must evict probeCache entries")
	}
	p.probeMu.Unlock()
}
