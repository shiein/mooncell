// 单表 SELECT 可编辑性检测：仅简单「单表 FROM」可就地改删（Navicat 同类约束）。
// 多表 JOIN/UNION/子查询 FROM 一律不可编辑；无主键时也不开放改删。
package dataresource

import (
	"strings"
	"unicode"
)

// EditableInfo 附在 SELECT 结果上，供前端开启就地编辑。
type EditableInfo struct {
	Schema      string   `json:"schema,omitempty"`
	Table       string   `json:"table"`
	PrimaryKeys []string `json:"primaryKeys"`
	// Reason 非空表示检测到单表但因故不可编辑（如无主键）。
	Reason string `json:"reason,omitempty"`
}

// EditableTarget 是从 SELECT 解析出的单表目标。
type EditableTarget struct {
	Schema       string
	Table        string
	schemaQuoted bool
	tableQuoted  bool
}

func (t EditableTarget) namesFor(adapter DataSourceAdapter) (schema, table string) {
	schema, table = t.Schema, t.Table
	var fold func(string) string
	switch adapter.(type) {
	case *pgAdapter:
		fold = strings.ToLower
	case *dmAdapter:
		fold = strings.ToUpper
	default:
		return schema, table
	}
	if !t.schemaQuoted {
		schema = fold(schema)
	}
	if !t.tableQuoted {
		table = fold(table)
	}
	return schema, table
}

// DetectEditableSelect 判断 SQL 是否为可安全就地编辑的单表 SELECT。
// 最小可靠策略（避免投影映射错误）：
//   - 必须是 SELECT * / table.* 从单表（允许 WHERE/ORDER/LIMIT）
//   - 禁止 JOIN/UNION/CTE/子查询 FROM/显式列清单/聚合
//
// 主键是否齐全在 attach 时结合结果列再校验。
func DetectEditableSelect(sqlText string) (EditableTarget, bool) {
	if ClassifySQL(sqlText) != StmtSelect {
		return EditableTarget{}, false
	}
	// 去掉末尾分号
	s := strings.TrimSpace(sqlText)
	if strings.HasSuffix(s, ";") {
		s = strings.TrimSpace(s[:len(s)-1])
	}
	origRunes := []rune(s)
	upperRunes := stripSQLLiteralsForKeywordScanRunes(origRunes)
	// 多表 / 集合操作 / CTE（基于词边界，兼容换行与制表符）
	for _, kw := range []string{"JOIN", "UNION", "INTERSECT", "EXCEPT"} {
		if indexKeywordRunes(upperRunes, kw) >= 0 {
			return EditableTarget{}, false
		}
	}
	if strings.HasPrefix(strings.TrimLeftFunc(string(upperRunes), unicode.IsSpace), "WITH") &&
		indexKeywordRunes(upperRunes, "WITH") == len(origRunes)-len([]rune(strings.TrimLeftFunc(string(upperRunes), unicode.IsSpace))) {
		return EditableTarget{}, false
	}
	// 仅允许 SELECT * 或 SELECT alias.*
	if !isSelectStarProjectionRunes(upperRunes) {
		return EditableTarget{}, false
	}

	fromIdx := indexKeywordRunes(upperRunes, "FROM")
	if fromIdx < 0 {
		return EditableTarget{}, false
	}
	// FROM 之后到 WHERE/GROUP/ORDER/LIMIT/HAVING/WINDOW/OFFSET/FETCH/FOR 之前（全按 rune 下标切片）
	rest := origRunes[fromIdx+4:]
	restUpper := upperRunes[fromIdx+4:]
	endRel := len(restUpper)
	for _, kw := range []string{"WHERE", "GROUP", "HAVING", "ORDER", "LIMIT", "OFFSET", "FETCH", "WINDOW", "FOR"} {
		if i := indexKeywordRunes(restUpper, kw); i >= 0 && i < endRel {
			endRel = i
		}
	}
	fromClause := strings.TrimSpace(string(rest[:endRel]))
	fromUpper := strings.TrimSpace(string(restUpper[:endRel]))
	if strings.Contains(fromUpper, ",") {
		return EditableTarget{}, false
	}
	if strings.HasPrefix(strings.TrimSpace(fromClause), "(") {
		return EditableTarget{}, false
	}
	// 有 GROUP BY 的 * 仍是聚合场景，禁止
	if indexKeywordRunes(upperRunes, "GROUP") >= 0 {
		return EditableTarget{}, false
	}
	tablePart := firstTableRef(fromClause)
	if tablePart == "" {
		return EditableTarget{}, false
	}
	parts := splitIdentParts(tablePart)
	switch len(parts) {
	case 1:
		return EditableTarget{Table: unquoteIdent(parts[0]), tableQuoted: quotedIdent(parts[0])}, true
	case 2:
		return EditableTarget{
			Schema: unquoteIdent(parts[0]), Table: unquoteIdent(parts[1]),
			schemaQuoted: quotedIdent(parts[0]), tableQuoted: quotedIdent(parts[1]),
		}, true
	}
	return EditableTarget{}, false
}

func isSelectStarProjectionRunes(upperRunes []rune) bool {
	fromIdx := indexKeywordRunes(upperRunes, "FROM")
	if fromIdx < 0 {
		return false
	}
	head := strings.TrimSpace(string(upperRunes[:fromIdx]))
	if !strings.HasPrefix(head, "SELECT") {
		return false
	}
	if len(head) > len("SELECT") && isIdentRune(rune(head[len("SELECT")])) {
		return false
	}
	proj := strings.TrimSpace(head[len("SELECT"):])
	if strings.HasPrefix(proj, "DISTINCT") && (len(proj) == len("DISTINCT") || !isIdentRune(rune(proj[len("DISTINCT")]))) {
		proj = strings.TrimSpace(proj[len("DISTINCT"):])
	} else if strings.HasPrefix(proj, "ALL") && (len(proj) == len("ALL") || !isIdentRune(rune(proj[len("ALL")]))) {
		proj = strings.TrimSpace(proj[len("ALL"):])
	}
	if proj == "*" {
		return true
	}
	// t.* / SCHEMA.T.*
	if strings.HasSuffix(proj, ".*") && !strings.Contains(proj, ",") {
		return true
	}
	return false
}

// stripSQLLiteralsForKeywordScanRunes 将字符串/注释/引号标识符替换为空格，保留与输入切片严格的 1:1 rune 对齐。
func stripSQLLiteralsForKeywordScanRunes(r []rune) []rune {
	out := make([]rune, len(r))
	for idx, ch := range r {
		if ch >= 'a' && ch <= 'z' {
			out[idx] = ch - 'a' + 'A'
		} else {
			out[idx] = ch
		}
	}
	i := 0
	for i < len(r) {
		switch {
		case r[i] == '\'':
			j := skipSingleQuote(r, i)
			for k := i; k <= j && k < len(out); k++ {
				out[k] = ' '
			}
			i = j + 1
		case r[i] == '"':
			j := skipDoubleQuote(r, i)
			for k := i; k <= j && k < len(out); k++ {
				out[k] = ' '
			}
			i = j + 1
		case r[i] == '`':
			j := skipBacktick(r, i)
			for k := i; k <= j && k < len(out); k++ {
				out[k] = ' '
			}
			i = j + 1
		case r[i] == '-' && i+1 < len(r) && r[i+1] == '-':
			j := skipLineComment(r, i)
			for k := i; k <= j && k < len(out); k++ {
				out[k] = ' '
			}
			i = j + 1
		case r[i] == '/' && i+1 < len(r) && r[i+1] == '*':
			j := skipBlockComment(r, i)
			for k := i; k <= j && k < len(out); k++ {
				out[k] = ' '
			}
			i = j + 1
		case r[i] == '$':
			if ni, ok := trySkipDollarQuote(r, i); ok {
				for k := i; k <= ni && k < len(out); k++ {
					out[k] = ' '
				}
				i = ni + 1
				continue
			}
			i++
		default:
			i++
		}
	}
	return out
}

func indexKeywordRunes(upperRunes []rune, kw string) int {
	kwRunes := []rune(strings.ToUpper(kw))
	klen := len(kwRunes)
	if klen == 0 || klen > len(upperRunes) {
		return -1
	}
	for i := 0; i <= len(upperRunes)-klen; i++ {
		if i > 0 && isIdentRune(upperRunes[i-1]) {
			continue
		}
		if i+klen < len(upperRunes) && isIdentRune(upperRunes[i+klen]) {
			continue
		}
		match := true
		for t := 0; t < klen; t++ {
			if upperRunes[i+t] != kwRunes[t] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// firstTableRef 取 FROM 子句第一个表引用，去掉 AS alias。
func firstTableRef(fromClause string) string {
	s := strings.TrimSpace(fromClause)
	if s == "" {
		return ""
	}
	// 读第一个标识符或 schema.table（可带引号）
	r := []rune(s)
	i := 0
	readIdent := func() (string, int) {
		if i >= len(r) {
			return "", i
		}
		switch r[i] {
		case '"':
			j := skipDoubleQuote(r, i)
			if j >= len(r) {
				return "", len(r)
			}
			return string(r[i : j+1]), j + 1
		case '`':
			j := skipBacktick(r, i)
			if j >= len(r) {
				return "", len(r)
			}
			return string(r[i : j+1]), j + 1
		case '[':
			j := i + 1
			for j < len(r) && r[j] != ']' {
				j++
			}
			if j >= len(r) {
				return "", len(r)
			}
			return string(r[i : j+1]), j + 1
		default:
			j := i
			for j < len(r) && (unicode.IsLetter(r[j]) || unicode.IsDigit(r[j]) || r[j] == '_' || r[j] == '$') {
				j++
			}
			return string(r[i:j]), j
		}
	}
	part1, ni := readIdent()
	if part1 == "" {
		return ""
	}
	i = ni
	for i < len(r) && unicode.IsSpace(r[i]) {
		i++
	}
	if i < len(r) && r[i] == '.' {
		i++
		for i < len(r) && unicode.IsSpace(r[i]) {
			i++
		}
		part2, nj := readIdent()
		if part2 == "" || strings.HasPrefix(strings.TrimSpace(string(r[nj:])), ".") {
			return ""
		}
		return part1 + "." + part2
	}
	return part1
}

func splitIdentParts(ref string) []string {
	r := []rune(strings.TrimSpace(ref))
	var parts []string
	i := 0
	for i < len(r) {
		for i < len(r) && unicode.IsSpace(r[i]) {
			i++
		}
		if i >= len(r) {
			break
		}
		if r[i] == '.' {
			i++
			continue
		}
		switch r[i] {
		case '"':
			j := skipDoubleQuote(r, i)
			if j >= len(r) {
				return nil
			}
			parts = append(parts, string(r[i:j+1]))
			i = j + 1
		case '`':
			j := skipBacktick(r, i)
			if j >= len(r) {
				return nil
			}
			parts = append(parts, string(r[i:j+1]))
			i = j + 1
		default:
			j := i
			for j < len(r) && r[j] != '.' && !unicode.IsSpace(r[j]) {
				j++
			}
			parts = append(parts, string(r[i:j]))
			i = j
		}
	}
	return parts
}

func unquoteIdent(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '`' && s[len(s)-1] == '`') {
			inner := s[1 : len(s)-1]
			if s[0] == '"' {
				return strings.ReplaceAll(inner, `""`, `"`)
			}
			return strings.ReplaceAll(inner, "``", "`")
		}
	}
	return s
}

func quotedIdent(s string) bool {
	return strings.HasPrefix(s, `"`) || strings.HasPrefix(s, "`")
}

// primaryKeyColumns 从结构描述中提取主键列名（顺序保持约束定义）。
func primaryKeyColumns(structure ObjectStructure) []string {
	for _, c := range structure.Constraints {
		if c.Type == "primary" && len(c.Columns) > 0 {
			return append([]string(nil), c.Columns...)
		}
	}
	return nil
}
