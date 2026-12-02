package steps_test

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mooncell/console/internal/etl/pipeline"
)

func TestPhase5StepsRegressions(t *testing.T) {
	t.Run("db_lookup quoted table and empty returns", func(t *testing.T) {
		e, db := env(t)
		mustExec(t, db, `CREATE TABLE "select" (id INTEGER PRIMARY KEY, name TEXT)`)
		mustExec(t, db, `INSERT INTO "select" VALUES (1, 'one')`)
		def := &pipeline.Definition{
			Nodes: []pipeline.Node{
				node("in", "generate_rows", map[string]any{"sequenceField": "id", "limit": 1}),
				node("lk", "db_lookup", map[string]any{
					"connection": "db", "table": "select",
					"keys":    []map[string]any{{"stream": "id", "column": "id"}},
					"returns": []any{},
				}),
			},
			Hops: []pipeline.Hop{hop("in", "main", "lk")},
		}
		if res := run(t, e, def, nil); res.Err != nil {
			t.Fatalf("db_lookup failed: %v", res.Err)
		}
	})

	t.Run("insert_update NoUpdate keeps first row, handles >500 rows and NOCASE", func(t *testing.T) {
		e, db := env(t)
		mustExec(t, db, `CREATE TABLE iu_noup (k TEXT PRIMARY KEY COLLATE NOCASE, v INTEGER)`)
		mustExec(t, db, `INSERT INTO iu_noup VALUES ('ALPHA', 100)`)
		def := &pipeline.Definition{
			Nodes: []pipeline.Node{
				node("g", "generate_rows", map[string]any{
					"sequenceField": "seq", "limit": 520,
					"fields": []map[string]any{{"name": "k", "kind": "string", "value": "alpha"}},
				}),
				node("calc", "calculator", map[string]any{"fields": []map[string]any{
					{"name": "key", "kind": "string", "expr": `seq <= 2 ? "alpha" : "k_" + toString(seq)`},
				}}),
				node("iu", "insert_update", map[string]any{
					"connection": "db", "table": "iu_noup", "noUpdate": true, "commitSize": 600,
					"keys": []map[string]any{{"stream": "key", "column": "k"}},
					"fields": []map[string]any{
						{"stream": "seq", "column": "v", "update": false},
					},
				}),
			},
			Hops: []pipeline.Hop{hop("g", "main", "calc"), hop("calc", "main", "iu")},
		}
		// First verify Copies=2 does not race on shared CommitSize:
		def.Nodes[2].Copies = 2
		if res := run(t, e, def, nil); res.Err != nil {
			t.Fatalf("insert_update copies=2 failed: %v", res.Err)
		}
		mustExec(t, db, `DELETE FROM iu_noup`)
		mustExec(t, db, `INSERT INTO iu_noup VALUES ('ALPHA', 100)`)
		// Now verify single-copy NoUpdate first-occurrence & >500 rows:
		def.Nodes[2].Copies = 1
		if res := run(t, e, def, nil); res.Err != nil {
			t.Fatalf("insert_update >500 rows failed: %v", res.Err)
		}
		var vAlpha, cnt int
		_ = db.QueryRow(`SELECT v FROM iu_noup WHERE k = 'ALPHA'`).Scan(&vAlpha)
		_ = db.QueryRow(`SELECT COUNT(*) FROM iu_noup`).Scan(&cnt)
		if vAlpha != 100 {
			t.Fatalf("NOCASE existing row should not be updated under NoUpdate: got v=%d", vAlpha)
		}
		if cnt != 519 { // ALPHA + k_3..k_520
			t.Fatalf("expected 519 rows in iu_noup, got %d", cnt)
		}
	})

	t.Run("sync_after_merge deletes before inserting and handles empty non-key fields", func(t *testing.T) {
		e, db := env(t)
		mustExec(t, db, `CREATE TABLE sync_dst (id INTEGER PRIMARY KEY)`)
		mustExec(t, db, `INSERT INTO sync_dst VALUES (1)`)
		// Batch contains: deleted id=1, then new id=1
		def := &pipeline.Definition{
			Nodes: []pipeline.Node{
				node("g", "generate_rows", map[string]any{"sequenceField": "seq", "limit": 2}),
				node("c", "calculator", map[string]any{"fields": []map[string]any{
					{"name": "id", "kind": "integer", "expr": `1`},
					{"name": "flag", "kind": "string", "expr": `seq == 1 ? "deleted" : "new"`},
				}}),
				node("k", "select_fields", map[string]any{"fields": []map[string]any{{"source": "id"}, {"source": "flag"}}}),
				node("sync", "sync_after_merge", map[string]any{
					"connection": "db", "table": "sync_dst",
					"keys": []map[string]any{{"stream": "id", "column": "id"}},
				}),
			},
			Hops: []pipeline.Hop{hop("g", "main", "c"), hop("c", "main", "k"), hop("k", "main", "sync")},
		}
		if res := run(t, e, def, nil); res.Err != nil {
			t.Fatalf("sync_after_merge failed: %v", res.Err)
		}
		var cnt int
		_ = db.QueryRow(`SELECT COUNT(*) FROM sync_dst WHERE id = 1`).Scan(&cnt)
		if cnt != 1 {
			t.Fatalf("expected deleted-then-new key=1 to exist (count=1), got %d", cnt)
		}
	})

	t.Run("sort handles extreme timestamps spill and NaN floats without panic", func(t *testing.T) {
		e, _ := env(t)
		// Spill with extreme timestamps (Year 0001 & 9999) + NaN
		_ = math.NaN()
		_ = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)
		def := &pipeline.Definition{
			Settings: pipeline.Settings{MemoryBudgetMB: 0, BatchSize: 2},
			Nodes: []pipeline.Node{
				node("g", "generate_rows", map[string]any{"sequenceField": "seq", "limit": 5}),
				node("c", "calculator", map[string]any{"fields": []map[string]any{
					{"name": "x", "kind": "number", "expr": `seq == 2 ? (0.0 / 0.0) : toNumber(10 - seq)`},
					{"name": "ts", "kind": "timestamp", "expr": `seq % 2 == 0 ? parseDate("0001-01-01 00:00:00") : parseDate("9999-12-31 23:59:59")`},
				}}),
				node("s", "sort_rows", map[string]any{
					"fields": []map[string]any{{"name": "ts"}, {"name": "x"}},
				}),
			},
			Hops: []pipeline.Hop{hop("g", "main", "c"), hop("c", "main", "s")},
		}
		pv := previewOf(t, e, def, "s")
		if len(pv.Ports["main"].Rows) != 5 {
			t.Fatalf("expected 5 sorted rows, got %d", len(pv.Ports["main"].Rows))
		}
	})

	t.Run("csv_input strips UTF-8 BOM and csv_output increments Output metric", func(t *testing.T) {
		e, _ := env(t)
		dir := t.TempDir()
		e = withFileRoot(e, dir)
		bomCSV := append([]byte{0xEF, 0xBB, 0xBF}, []byte("a,b\nhello,42\n")...)
		if err := os.WriteFile(filepath.Join(dir, "in.csv"), bomCSV, 0o600); err != nil {
			t.Fatal(err)
		}
		def := &pipeline.Definition{
			Nodes: []pipeline.Node{
				node("in", "csv_input", map[string]any{
					"path": "in.csv", "hasHeader": false,
					"fields": []map[string]any{{"name": "a", "kind": "string"}, {"name": "b", "kind": "string"}},
				}),
				node("out", "csv_output", map[string]any{"path": "out.csv", "header": false}),
			},
			Hops: []pipeline.Hop{hop("in", "main", "out")},
		}
		res := run(t, e, def, nil)
		if res.Err != nil {
			t.Fatalf("csv roundtrip failed: %v", res.Err)
		}
		if res.Metrics["out"].Output != 2 {
			t.Fatalf("csv_output Metrics.Output = %d, want 2", res.Metrics["out"].Output)
		}
		rawOut, _ := os.ReadFile(filepath.Join(dir, "out.csv"))
		if strings.HasPrefix(string(rawOut), "\xEF\xBB\xBF") || !strings.HasPrefix(string(rawOut), "a,b") {
			t.Fatalf("BOM was not stripped from csv_input: %q", string(rawOut))
		}
	})
}
