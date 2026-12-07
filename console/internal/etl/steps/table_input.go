package steps

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"mooncell/console/internal/etl/conn"
	"mooncell/console/internal/etl/core"
	"mooncell/console/internal/etl/sqltext"
)

// TableInputConfig 是「表输入」配置。SQL 中 ${var} 为绑定参数，#{var} 为受控标识符替换。
type TableInputConfig struct {
	Connection string `json:"connection"`
	SQL        string `json:"sql"`
	MaxRows    int64  `json:"maxRows"` // 0 = 不限
	// PushArgs 是源端下推（settings.pushdown）写入的追加绑定参数：
	// 占位符编号续接 ${} 参数之后，故在 render 之后追加。人工勿填。
	// 用 json.Number 保留字面量原文：[]any 经 JSON 往返会把整数解成 float64，
	// 超过 2^53 的 bigint（如雪花 ID）会丢精度、匹配到错误的行。
	PushArgs []json.Number `json:"pushArgs,omitempty"`
}

func init() {
	core.Steps.Register(core.Define(core.Definition[TableInputConfig]{
		Meta: core.Meta{
			ID: "table_input", Order: 10, Label: "表输入", Category: core.CategoryInput, Icon: "database",
			Description: "执行 SQL 查询并流式读出结果。用 ${变量} 绑定参数（安全），#{变量} 仅可替换表名/模式名。",
			Outputs:     []core.PortDecl{{Name: core.PortMain, Label: "输出"}},
			Keywords:    []string{"Table input", "SQL", "查询", "select"},
		},
		Defaults: func() TableInputConfig { return TableInputConfig{SQL: "SELECT *\nFROM "} },
		Infer: func(ic *core.InferContext, c *TableInputConfig) error {
			if strings.TrimSpace(c.SQL) == "" {
				ic.Errorf("sql", "sql_required", "请填写 SQL")
				return nil
			}
			pool, h := handleFor(ic, c.Connection, "connection")
			if h == nil {
				return nil
			}
			refs, err := sqltext.Scan(c.SQL, h.Dialect.Lexer())
			if err != nil {
				ic.Errorf("sql", "sql_vars", "%s", err.Error())
				return nil
			}
			for _, r := range refs {
				if _, ok := ic.VarKinds[r.Name]; !ok {
					ic.Errorf("sql", "var_undeclared", "SQL 引用了未声明的变量 %q，请在转换参数中声明", r.Name)
				}
			}
			if ic.Problems().HasErrors() {
				return nil
			}
			text, args, err := render(h.Dialect, c.SQL, samplesResolver(ic))
			if err != nil {
				ic.Errorf("sql", "sql_render", "%s", err.Error())
				return nil
			}
			if args, err = bindExtra(h.Dialect, args, c.PushArgs); err != nil {
				ic.Errorf("sql", "sql_render", "%s", err.Error())
				return nil
			}
			s, err := pool.Probe(ic.Ctx, c.Connection, text, args)
			if err != nil {
				ic.Errorf("sql", "sql_probe", "SQL 无法执行：%s", err.Error())
				return nil
			}
			ic.SetOutput(core.PortMain, withOrigin(s, ic.NodeID))
			return nil
		},
		Open: func(rc *core.RunContext, c *TableInputConfig) (core.Runner, error) {
			return core.RunnerFunc(func(ctx context.Context) error {
				h, err := runHandle(ctx, rc, c.Connection)
				if err != nil {
					return err
				}
				text, args, err := render(h.Dialect, c.SQL, varsResolver(rc.Vars))
				if err != nil {
					return err
				}
				if args, err = bindExtra(h.Dialect, args, c.PushArgs); err != nil {
					return err
				}
				rc.Log.Detail("执行查询：%s", oneLine(text))
				text, err = sqltext.ValidateSingleStatement(text, h.Dialect.Lexer())
				if err != nil {
					return err
				}
				tx, release, err := conn.BeginReadOnly(ctx, h)
				if err != nil {
					return err
				}
				defer release()
				rows, err := tx.QueryContext(ctx, text, args...)
				if err != nil {
					return fmt.Errorf("查询失败：%w", err)
				}
				defer rows.Close()
				out := rc.Out(core.PortMain)
				runtime, err := conn.SchemaFromRows(h.Dialect, rows)
				if err != nil {
					return err
				}
				// 设计期与运行期的字段布局必须一致，否则下游按下标取值会错位。
				if out.Schema != nil {
					if err := out.Schema.Compatible(runtime); err != nil {
						return fmt.Errorf("查询结果与设计时不一致（表结构可能已变更，请重新校验）：%w", err)
					}
				}
				reader := conn.NewRowReader(h, rows, runtime)
				em := rc.Emitter(core.PortMain)
				emit := func(row core.Row) error { return em.Emit(ctx, row) }
				if h.DB.Stats().MaxOpenConnections == 1 && rc.HasOutput(core.PortMain) {
					// 输出会阻塞在有界通道上。先保存查询结果、释放唯一连接，下游才能查询或写库。
					err = spoolTableInput(ctx, rc, runtime, reader, c.MaxRows, release, emit)
				} else {
					err = readTableInput(ctx, reader, c.MaxRows, rc.Metrics, emit)
				}
				if err != nil {
					return err
				}
				return em.Flush(ctx)
			}), nil
		},
	}))
}

func readTableInput(ctx context.Context, rows *conn.RowReader, maxRows int64, metrics *core.Metrics, consume func(core.Row) error) error {
	for n := int64(0); maxRows <= 0 || n < maxRows; n++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		row, ok, err := rows.Next()
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		metrics.Input.Add(1)
		if err := consume(row); err != nil {
			return err
		}
	}
	return rows.Close()
}

func spoolTableInput(ctx context.Context, rc *core.RunContext, schema *core.Schema, rows *conn.RowReader, maxRows int64, release func(), emit func(core.Row) error) error {
	dir, err := rc.TempDir()
	if err != nil {
		return fmt.Errorf("创建表输入暂存目录失败：%w", err)
	}
	file, err := os.CreateTemp(dir, "table-input-*.bin")
	if err != nil {
		return fmt.Errorf("创建表输入暂存文件失败：%w", err)
	}
	defer file.Close()
	rc.Log.Debug("连接池仅允许一个连接，表输入在释放连接后输出暂存行")
	bw := bufio.NewWriter(file)
	var spooled int64
	if err := readTableInput(ctx, rows, maxRows, rc.Metrics, func(row core.Row) error {
		if err := encodeRow(bw, schema, row); err != nil {
			return fmt.Errorf("暂存表输入失败：%w", err)
		}
		spooled++
		return nil
	}); err != nil {
		return err
	}
	release()
	if err := bw.Flush(); err != nil {
		return fmt.Errorf("暂存表输入失败：%w", err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("读取表输入暂存文件失败：%w", err)
	}
	br := bufio.NewReader(file)
	for range spooled {
		if err := ctx.Err(); err != nil {
			return err
		}
		row, err := decodeRow(br, schema)
		if err != nil {
			return fmt.Errorf("读取表输入暂存文件失败：%w", err)
		}
		if err := emit(row); err != nil {
			return err
		}
	}
	return nil
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 300 {
		return string(r[:300]) + "…"
	}
	return s
}
