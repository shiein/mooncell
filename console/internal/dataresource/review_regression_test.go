package dataresource

import (
	"context"
	"math"
	"math/big"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDataResourceReviewRegressions(t *testing.T) {
	t.Run("DM read-only probe releases the only connection", func(t *testing.T) {
		db, _ := openTestSQLite(t)
		defer db.Close()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		// SQLite accepts BeginTx but lacks DM's read-only procedure. It must fail on that
		// procedure promptly instead of waiting for the only connection in the pool.
		if testReadOnlyTx(ctx, db, DriverDM) {
			t.Fatal("SQLite should not pass the DM read-only probe")
		}
		if waits := db.Stats().WaitCount; waits != 0 || ctx.Err() != nil {
			t.Fatalf("DM probe waited for a second connection: waits=%d, context=%v", waits, ctx.Err())
		}
	})

	t.Run("export-only cancellation is reported", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ws := &Workspace{}
		id := ws.registerExportCancel(cancel)
		if canceled := ws.cancelRunningStmt(); !canceled || ctx.Err() != context.Canceled {
			t.Fatalf("cancel result=%v, export context=%v", canceled, ctx.Err())
		}
		ws.unregisterExportCancel(id)
		if ws.cancelRunningStmt() {
			t.Fatal("an idle workspace must report that nothing was canceled")
		}
	})

	t.Run("quoteDMSchemaIdent escapes embedded quotes", func(t *testing.T) {
		got := quoteDMSchemaIdent(`"A"; DROP TABLE x; --"`)
		want := `"""A""; DROP TABLE x; --"""`
		if got != want {
			t.Fatalf("got %s want %s", got, want)
		}
	})

	t.Run("ValidateSingleStatementFor dollar quote continue, digit tag, nested block, E string, mysql hash", func(t *testing.T) {
		if err := ValidateSingleStatementFor(DriverPostgreSQL, "SELECT $tag$a;b$tag$; DROP TABLE x"); err == nil {
			t.Fatal("expected multi-statement error after dollar quote")
		}
		if err := ValidateSingleStatementFor(DriverPostgreSQL, "SELECT $1; DROP TABLE x"); err == nil {
			t.Fatal("expected multi-statement error after $1")
		}
		if err := ValidateSingleStatementFor(DriverPostgreSQL, "SELECT /* outer /* inner */ still comment ; */ 1"); err != nil {
			t.Fatalf("nested block comment failed: %v", err)
		}
		if err := ValidateSingleStatementFor(DriverPostgreSQL, `SELECT E'it\'s ok'; DROP TABLE x`); err == nil {
			t.Fatal("expected multi-statement error after E-string")
		}
		if err := ValidateSingleStatementFor(DriverMySQL, `SELECT 'a\'; b' # ; still comment`); err != nil {
			t.Fatalf("mysql backslash escape / # failed: %v", err)
		}
		if err := ValidateSingleStatementFor(DriverMySQL, "SELECT 1; SELECT 2"); err == nil {
			t.Fatal("expected error for two statements")
		}
	})

	t.Run("ClassifySQLFor SELECT INTO and IsDangerousWriteFor CTE", func(t *testing.T) {
		if st := ClassifySQLFor(DriverPostgreSQL, "SELECT * INTO backup_t FROM t"); st != StmtUnknown {
			t.Fatalf("SELECT INTO classified as %s, want StmtUnknown", st)
		}
		if !StmtDelete.IsDangerousWriteFor(DriverPostgreSQL, "WITH del AS (DELETE FROM t) SELECT * FROM del WHERE 1=1") {
			t.Fatal("CTE DELETE without WHERE inside DML should be dangerous")
		}
		if StmtDelete.IsDangerousWriteFor(DriverPostgreSQL, "WITH del AS (DELETE FROM t WHERE id = 1) SELECT * FROM del") {
			t.Fatal("CTE DELETE with WHERE inside DML should not be dangerous")
		}
	})

	t.Run("DetectEditableSelect multibyte idents, multiline join, unterminated quote", func(t *testing.T) {
		target, ok := DetectEditableSelect(`SELECT * FROM "我的模式"."我的中文表" WHERE id > 0`)
		if !ok || target.Schema != "我的模式" || target.Table != "我的中文表" {
			t.Fatalf("expected editable Chinese table, got ok=%v target=%+v", ok, target)
		}
		if _, ok := DetectEditableSelect("SELECT * FROM a\nJOIN b ON a.id = b.id"); ok {
			t.Fatal("multiline JOIN should not be editable")
		}
		if _, ok := DetectEditableSelect("SELECT * FROM a\nUNION ALL\nSELECT * FROM b"); ok {
			t.Fatal("multiline UNION should not be editable")
		}
		if _, ok := DetectEditableSelect(`SELECT * FROM "unterminated`); ok {
			t.Fatal("unterminated quoted table should fail closed without panic")
		}
	})

	t.Run("PageSQL and CountSQL handle trailing line comment", func(t *testing.T) {
		for _, a := range []DataSourceAdapter{&pgAdapter{}, &mysqlAdapter{}, &dmAdapter{}} {
			psql, err := a.PageSQL("SELECT 1 -- trailing comment", 10, 0)
			if err != nil {
				t.Fatalf("PageSQL error: %v", err)
			}
			if !strings.Contains(psql, "\n)") && !strings.Contains(psql, "\n LIMIT ") {
				t.Fatalf("expected newline before LIMIT or closing paren in %q", psql)
			}
			wrapped, err := a.PageSQL("SELECT * FROM t LIMIT 5 -- trailing comment", 10, 0)
			if err != nil {
				t.Fatalf("wrapped PageSQL error: %v", err)
			}
			if !strings.Contains(wrapped, "\n)") {
				t.Fatalf("expected newline before closing paren in %q", wrapped)
			}
			csql, err := a.CountSQL("SELECT 1 -- trailing comment")
			if err != nil {
				t.Fatalf("CountSQL error: %v", err)
			}
			if !strings.Contains(csql, "\n)") {
				t.Fatalf("expected newline before closing count paren in %q", csql)
			}
		}
	})

	t.Run("NaN and Inf normalize to string", func(t *testing.T) {
		if got := normalizeValue(math.NaN(), "FLOAT8"); got != "NaN" {
			t.Fatalf("NaN got %#v", got)
		}
		if got := normalizeValue(math.Inf(1), "FLOAT8"); got != "Infinity" {
			t.Fatalf("+Inf got %#v", got)
		}
		if got := normalizeValue(math.Inf(-1), "FLOAT8"); got != "-Infinity" {
			t.Fatalf("-Inf got %#v", got)
		}
		if got := valueToCSV(big.NewInt(1234567890123456789), "NUMERIC"); got != "1234567890123456789" {
			t.Fatalf("big.Int csv got %q", got)
		}
	})

	t.Run("ExportCSV sanitizes formula headers", func(t *testing.T) {
		db, adapter := openTestSQLite(t)
		defer db.Close()
		rec := httptest.NewRecorder()
		err := ExportCSV(context.Background(), adapter, `SELECT 1 AS "=cmd('calc')"`, rec)
		if err != nil {
			t.Fatalf("ExportCSV error: %v", err)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "'=cmd('calc')") {
			t.Fatalf("expected formula-escaped header in CSV body: %q", body)
		}
	})

	t.Run("TxFailed rejects ExecuteInWorkspace and CommitWorkspace", func(t *testing.T) {
		db, adapter := openTestSQLite(t)
		defer db.Close()
		pool := NewPoolManager()
		wm := NewWorkspaceManager(pool)
		ws := wm.CreateWorkspace("res-txf", "alice", adapter, false)
		_, _ = wm.SetAutoCommit(ws, false)
		_, _ = wm.ExecuteInWorkspace(context.Background(), ws, `INSERT INTO nonexistent_tbl VALUES (1)`, 0, 0)
		if ws.TxState != TxFailed {
			t.Fatalf("expected TxFailed, got %s", ws.TxState)
		}
		if _, err := wm.CommitWorkspace(ws); err == nil {
			t.Fatal("CommitWorkspace should fail on TxFailed")
		}
		if _, err := wm.ExecuteInWorkspace(context.Background(), ws, `SELECT 1`, 10, 0); err == nil {
			t.Fatal("ExecuteInWorkspace should reject on TxFailed")
		}
		_, _ = wm.RollbackWorkspace(ws)
	})
}
