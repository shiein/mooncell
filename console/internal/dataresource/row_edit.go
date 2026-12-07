// 结果集就地编辑：按主键参数化 UPDATE/DELETE，仅单表且必须有主键。
package dataresource

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// RowEditRequest 是批量行编辑请求。
type RowEditRequest struct {
	Schema  string        `json:"schema"`
	Table   string        `json:"table"`
	Updates []RowUpdateOp `json:"updates"`
	Deletes []RowDeleteOp `json:"deletes"`
}

// RowUpdateOp 以主键定位一行并更新非主键列。
type RowUpdateOp struct {
	Keys map[string]any `json:"keys"` // 主键列 → 原值
	Set  map[string]any `json:"set"`  // 要更新的列 → 新值
	// Old 为变更列的查询时原值，用于乐观条件（主键 + 原值），避免静默覆盖他人修改。
	Old map[string]any `json:"old,omitempty"`
}

// RowDeleteOp 以主键删除一行。
type RowDeleteOp struct {
	Keys map[string]any `json:"keys"`
	// Old 为查询时该行非主键列的原值，用于乐观条件，避免静默删除他人已改的新版本。
	Old map[string]any `json:"old,omitempty"`
}

// RowEditResult 批量编辑结果。
type RowEditResult struct {
	Updated    int   `json:"updated"`
	Deleted    int   `json:"deleted"`
	DurationMs int64 `json:"durationMs"`
}

// RowEditMaxOps 单次就地编辑 updates+deletes 条数上限。
// 逐条 Exec 受 QueryTimeout 约束，10000 形同虚设；取能在超时内完成的经验上限。
const RowEditMaxOps = 500

// ApplyRowEdits 在适配器上执行批量 UPDATE/DELETE（独立事务，自动提交）。
// primaryKeys 必须由服务端从 Describe 重新读取，不得信任客户端。
func ApplyRowEdits(ctx context.Context, adapter DataSourceAdapter, schema, table string, primaryKeys []string, req RowEditRequest) (*RowEditResult, error) {
	return applyRowEditsGuarded(ctx, adapter, schema, table, primaryKeys, req, nil)
}

// applyRowEditsGuarded 在提交前执行 guard；handler 用它阻止已失效工作台提交。
func applyRowEditsGuarded(ctx context.Context, adapter DataSourceAdapter, schema, table string, primaryKeys []string, req RowEditRequest, guard func() error) (*RowEditResult, error) {
	if table == "" {
		return nil, fmt.Errorf("表名不能为空")
	}
	if len(primaryKeys) == 0 {
		return nil, fmt.Errorf("表无主键，无法安全执行就地编辑或删除")
	}
	if len(req.Updates) == 0 && len(req.Deletes) == 0 {
		return nil, fmt.Errorf("没有需要保存的变更")
	}
	if len(req.Updates)+len(req.Deletes) > RowEditMaxOps {
		return nil, fmt.Errorf("单次编辑条数超过上限 (%d)", RowEditMaxOps)
	}

	// 校验表存在并取得列白名单
	obj := MetadataNode{Kind: NodeTable, Schema: schema, Name: table}
	structure, err := adapter.Describe(ctx, obj)
	if err != nil {
		return nil, fmt.Errorf("读取表结构失败: %w", err)
	}
	serverPKs := primaryKeyColumns(structure)
	if len(serverPKs) == 0 {
		return nil, fmt.Errorf("表无主键，无法安全执行就地编辑或删除")
	}
	if !sameStringSet(serverPKs, primaryKeys) {
		// 以服务端为准，但要求客户端声明的 PK 集合一致，避免指错行
		return nil, fmt.Errorf("主键信息不一致，请重新查询后再编辑")
	}
	pkSet := map[string]bool{}
	for _, pk := range serverPKs {
		pkSet[pk] = true
		pkSet[strings.ToLower(pk)] = true
	}
	colTypeMap := map[string]string{}
	for _, c := range structure.Columns {
		colTypeMap[c.Name] = c.DataType
	}
	dbType := dbTypeOfAdapter(adapter)
	isPG := dbType == DriverPostgreSQL

	qual := qualifyTable(adapter, schema, table)
	start := time.Now()
	tx, err := adapter.Begin(ctx, false)
	if err != nil {
		return nil, fmt.Errorf("开启事务失败: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	updated, deleted := 0, 0
	ph := 0
	nextPH := func() string {
		ph++
		return adapter.Placeholder(ph)
	}

	for i, up := range req.Updates {
		if len(up.Keys) == 0 || len(up.Set) == 0 {
			return nil, fmt.Errorf("第 %d 条更新缺少主键或变更列", i+1)
		}
		setArgs := make([]any, 0, len(up.Set)+len(serverPKs)*2)
		ph = 0
		var setParts []string
		type oldCond struct {
			col string
			val any
		}
		var oldConds []oldCond
		setCols := map[string]bool{}
		for col, val := range up.Set {
			col = strings.TrimSpace(col)
			real, err := resolveColumnName(structure, col)
			if err != nil {
				return nil, fmt.Errorf("第 %d 条更新: %w", i+1, err)
			}
			if col == "" || pkSet[real] || pkSet[strings.ToLower(real)] {
				return nil, fmt.Errorf("不允许通过就地编辑修改主键列: %s", col)
			}
			if setCols[real] {
				return nil, fmt.Errorf("第 %d 条更新重复指定列: %s", i+1, real)
			}
			setCols[real] = true
			nv, err := normalizeEditValueForCol(val, colTypeMap[real])
			if err != nil {
				return nil, fmt.Errorf("第 %d 条更新列 %s: %w", i+1, col, err)
			}
			setParts = append(setParts, adapter.QuoteIdentifier(real)+" = "+nextPH())
			setArgs = append(setArgs, nv)
			ov, ok := lookupKey(up.Old, real)
			if !ok {
				return nil, fmt.Errorf("第 %d 条更新缺少列 %s 的原值，请重新查询后再编辑", i+1, real)
			}
			onv, err := normalizeEditPredicate(ov, colTypeMap[real], dbType)
			if err != nil {
				return nil, fmt.Errorf("第 %d 条更新列 %s 原值: %w", i+1, col, err)
			}
			oldConds = append(oldConds, oldCond{col: real, val: onv})
		}
		whereSQL, whereArgs, err := buildPKWhere(adapter, serverPKs, colTypeMap, up.Keys, &ph)
		if err != nil {
			return nil, fmt.Errorf("第 %d 条更新: %w", i+1, err)
		}
		// 乐观条件接在主键 WHERE 之后，占位符序号连续
		for _, oc := range oldConds {
			lhs := adapter.QuoteIdentifier(oc.col)
			if isPG && pgNeedsTextEquality(colTypeMap[oc.col]) {
				lhs += "::text"
			}
			if oc.val == nil {
				whereSQL += " AND " + adapter.QuoteIdentifier(oc.col) + " IS NULL"
			} else {
				ph++
				whereSQL += " AND " + lhs + " = " + adapter.Placeholder(ph)
				whereArgs = append(whereArgs, oc.val)
			}
		}
		sqlText := fmt.Sprintf("UPDATE %s SET %s WHERE %s", qual, strings.Join(setParts, ", "), whereSQL)
		args := append(setArgs, whereArgs...)
		res, err := tx.Exec(ctx, sqlText, args...)
		if err != nil {
			return nil, adapter.NormalizeError(err).toError()
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, fmt.Errorf("读取第 %d 条更新的匹配行数: %w", i+1, err)
		}
		if n == 0 {
			return nil, fmt.Errorf("第 %d 条更新未命中行（数据可能已被他人修改，请重新查询）", i+1)
		}
		updated += int(n)
	}

	for i, del := range req.Deletes {
		if len(del.Keys) == 0 {
			return nil, fmt.Errorf("第 %d 条删除缺少主键", i+1)
		}
		ph = 0
		// 校验主键值类型
		for _, pk := range serverPKs {
			if v, ok := lookupKey(del.Keys, pk); ok {
				if _, err := normalizeEditValueForCol(v, colTypeMap[pk]); err != nil {
					return nil, fmt.Errorf("第 %d 条删除: %w", i+1, err)
				}
			}
		}
		whereSQL, whereArgs, err := buildPKWhere(adapter, serverPKs, colTypeMap, del.Keys, &ph)
		if err != nil {
			return nil, fmt.Errorf("第 %d 条删除: %w", i+1, err)
		}
		// 乐观条件必须覆盖所有非主键列；缺列会把并发修改漏掉，必须 fail-closed。
		for _, column := range structure.Columns {
			col := column.Name
			if pkSet[col] || pkSet[strings.ToLower(col)] {
				continue
			}
			val, ok := lookupKey(del.Old, col)
			if !ok {
				return nil, fmt.Errorf("第 %d 条删除缺少列 %s 的原值，请重新查询后再删除", i+1, col)
			}
			nv, err := normalizeEditPredicate(val, column.DataType, dbType)
			if err != nil {
				return nil, fmt.Errorf("第 %d 条删除列 %s: %w", i+1, col, err)
			}
			if nv == nil {
				whereSQL += " AND " + adapter.QuoteIdentifier(col) + " IS NULL"
			} else {
				ph++
				lhs := adapter.QuoteIdentifier(col)
				if isPG && pgNeedsTextEquality(column.DataType) {
					lhs += "::text"
				}
				whereSQL += " AND " + lhs + " = " + adapter.Placeholder(ph)
				whereArgs = append(whereArgs, nv)
			}
		}
		sqlText := fmt.Sprintf("DELETE FROM %s WHERE %s", qual, whereSQL)
		res, err := tx.Exec(ctx, sqlText, whereArgs...)
		if err != nil {
			return nil, adapter.NormalizeError(err).toError()
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, fmt.Errorf("读取第 %d 条删除的匹配行数: %w", i+1, err)
		}
		if n == 0 {
			return nil, fmt.Errorf("第 %d 条删除未命中行（数据可能已被他人修改，请重新查询）", i+1)
		}
		deleted += int(n)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if guard != nil {
		if err := guard(); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("提交失败: %w", err)
	}
	committed = true
	return &RowEditResult{
		Updated:    updated,
		Deleted:    deleted,
		DurationMs: time.Since(start).Milliseconds(),
	}, nil
}

func qualifyTable(adapter DataSourceAdapter, schema, table string) string {
	qt := adapter.QuoteIdentifier(table)
	if schema == "" {
		return qt
	}
	return adapter.QuoteIdentifier(schema) + "." + qt
}

func buildPKWhere(adapter DataSourceAdapter, primaryKeys []string, colTypes map[string]string, keys map[string]any, ph *int) (string, []any, error) {
	parts := make([]string, 0, len(primaryKeys))
	args := make([]any, 0, len(primaryKeys))
	for _, pk := range primaryKeys {
		val, ok := lookupKey(keys, pk)
		if !ok {
			return "", nil, fmt.Errorf("缺少主键值: %s", pk)
		}
		nv, err := normalizeEditPredicate(val, colTypes[pk], dbTypeOfAdapter(adapter))
		if err != nil {
			return "", nil, err
		}
		if nv == nil {
			parts = append(parts, adapter.QuoteIdentifier(pk)+" IS NULL")
			continue
		}
		*ph++
		parts = append(parts, adapter.QuoteIdentifier(pk)+" = "+adapter.Placeholder(*ph))
		args = append(args, nv)
	}
	return strings.Join(parts, " AND "), args, nil
}

func lookupKey(keys map[string]any, name string) (any, bool) {
	if v, ok := keys[name]; ok {
		return v, true
	}
	var value any
	found := false
	for k, v := range keys {
		if strings.EqualFold(k, name) {
			if found {
				return nil, false
			}
			value = v
			found = true
		}
	}
	return value, found
}

func resolveColumnName(structure ObjectStructure, name string) (string, error) {
	for _, c := range structure.Columns {
		if c.Name == name {
			return c.Name, nil
		}
	}
	match := ""
	for _, c := range structure.Columns {
		if strings.EqualFold(c.Name, name) {
			if match != "" && match != c.Name {
				return "", fmt.Errorf("列名大小写不明确: %s", name)
			}
			match = c.Name
		}
	}
	if match == "" {
		return "", fmt.Errorf("未知列: %s", name)
	}
	return match, nil
}

func normalizeEditPredicate(v any, dataType, dbType string) (any, error) {
	value, err := normalizeEditValueForCol(v, dataType)
	if err != nil || value == nil || dbType != DriverMySQL || !strings.EqualFold(strings.TrimSpace(dataType), "float") {
		return value, err
	}
	// 驱动将 FLOAT 读成 float32，JSON 按最短往返字符串保存。比较时用相同精度恢复，再以数值绑定。
	switch value.(type) {
	case string, int64, float64, float32:
		return strconv.ParseFloat(fmt.Sprint(value), 32)
	default:
		return nil, fmt.Errorf("FLOAT 原值必须为数值")
	}
}

func normalizeEditValue(v any) (any, error) {
	return normalizeEditValueForCol(v, "")
}

func normalizeEditValueForCol(v any, dataType string) (any, error) {
	if v == nil {
		return nil, nil
	}
	// 拒绝对象/数组（含 binary 占位），避免被静默写成 NULL
	switch val := v.(type) {
	case map[string]any, []any:
		return nil, fmt.Errorf("不支持的单元格值类型（对象/数组/二进制不可写回）")
	case json.Number:
		if i64, err := val.Int64(); err == nil {
			return i64, nil
		}
		// 大整数或高精小数保留精确十进制字符串交由驱动/服务端解析，避免 float64 丢精度。
		return val.String(), nil
	case string:
		if isTemporalColumnType(dataType) {
			if t, ok := parseEditTemporal(val); ok {
				return t, nil
			}
		}
		return val, nil
	}
	return v, nil
}

func isTemporalColumnType(dataType string) bool {
	u := strings.ToUpper(strings.TrimSpace(dataType))
	if idx := strings.IndexByte(u, '('); idx >= 0 {
		u = strings.TrimSpace(u[:idx])
	}
	return strings.Contains(u, "DATE") || strings.Contains(u, "TIME")
}

func parseEditTemporal(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func pgNeedsTextEquality(dataType string) bool {
	u := strings.ToLower(strings.TrimSpace(dataType))
	return u == "json" || u == "xml" || u == "point" || u == "line" || u == "lseg" || u == "box" || u == "path" || u == "polygon" || u == "circle"
}

func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	mb := map[string]bool{}
	for _, x := range b {
		mb[strings.ToLower(x)] = true
	}
	for _, x := range a {
		if !mb[strings.ToLower(x)] {
			return false
		}
	}
	return true
}
