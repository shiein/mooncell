// DSN 构建：为每种数据库生成 database/sql 可接受的连接串。
//
// 安全约束：不开放任意 DSN 或任意驱动参数；只接受设计文档定义的固定字段。
// DSN 中包含密码，仅用于 sql.Open，不得出现在日志、错误响应或审计中。
package dataresource

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

// BuildDSN 根据资源配置和明文密码生成对应驱动的 DSN。
func BuildDSN(r DataResource, password string) string {
	switch r.DBType {
	case DriverPostgreSQL:
		return pgDSN(r, password)
	case DriverMySQL:
		return mysqlDSN(r, password)
	case DriverDM:
		return dmDSN(r, password)
	case DriverKingbase:
		return pgDSN(r, password) // Kingbase gokb 兼容 PostgreSQL DSN 格式
	default:
		return ""
	}
}

// pgQuote 按 libpq key=value 规则用单引号包裹并转义 \ 与 '。
func pgQuote(s string) string {
	return "'" + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `'`, `\'`) + "'"
}

// pgDSN 构建 PostgreSQL/Kingbase/Vastbase 的 key=value DSN。
// 用户名、密码、host、dbname 均做 libpq 引号转义，避免特殊字符破坏字段边界。
//
// sslMode=require 的语义（与 MySQL 路径不同，属驱动差异，勿假定完全一致）：
//   - libpq require：加密连接，但不校验证书（可被 MITM）
//   - MySQL TLSConfig="true"：加密且校验系统根证书
func pgDSN(r DataResource, password string) string {
	sslmode := r.SSLMode
	if sslmode == "" {
		sslmode = "disable"
	}
	return fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=%s",
		pgQuote(r.Host), r.Port, pgQuote(r.Username), pgQuote(password), pgQuote(r.DatabaseName), sslmode)
}

// mysqlDSN 构建 MySQL 的 DSN：使用驱动 Config.FormatDSN 正确转义用户名/密码。
// sslMode=require 使用驱动 TLSConfig="true"（校验系统根证书），强度高于 libpq require。
func mysqlDSN(r DataResource, password string) string {
	cfg := mysql.NewConfig()
	cfg.User = r.Username
	cfg.Passwd = password
	cfg.Net = "tcp"
	cfg.Addr = net.JoinHostPort(strings.Trim(r.Host, "[]"), strconv.Itoa(r.Port))
	cfg.DBName = r.DatabaseName
	cfg.ParseTime = true
	// 就地编辑以匹配行数判断并发冲突；匹配但值等价的 UPDATE 也应返回 1。
	cfg.ClientFoundRows = true
	// 默认关闭客户端拼参：走二进制协议预编译绑定，避免扩大转义边界依赖。
	cfg.InterpolateParams = false
	if r.SSLMode == "require" {
		cfg.TLSConfig = "true"
	} else {
		cfg.TLSConfig = "false"
	}
	return cfg.FormatDSN()
}

// dmSchema 达梦连接后 SET SCHEMA 的目标：默认 schema > database_name > 用户名。
// 达梦无独立 catalog（库）层，用户模式与 schema 对应（见驱动 README）。
func dmSchema(r DataResource) string {
	if s := strings.TrimSpace(r.DefaultSchema); s != "" {
		return s
	}
	if s := strings.TrimSpace(r.DatabaseName); s != "" {
		return s
	}
	return strings.TrimSpace(r.Username)
}

// quoteDMSchemaIdent 为达梦 SET SCHEMA 生成安全标识符。
// 官方驱动实现为：exec("set schema " + schema) 无自动加引号，
// ADMIN 等保留字会报 -2007 语法分析错误，必须始终双引号包裹并转义内部双引号。
func quoteDMSchemaIdent(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// dmDSN 构建达梦 DM 的 DSN：dm://user:pass@host:port?schema=…。
//
// 官方驱动 parseDSN（dm@v1.8.20）：
//   - userinfo 用 LastIndex("@") + SplitN(":", 2)，且 **不做 URL 解码**；
//   - query 同样不解码。
//
// 因此用户名/密码不得用 url.UserPassword（会变成 %40 等字面量导致认证失败）；
// schema 不能走 url.Values.Encode。密码可含 @（LastIndex 切 host）；
// 用户名不得含 ":"；schema 不得含 "?" 或 "&"（ValidateInput 已 fail-closed）。
func dmDSN(r DataResource, password string) string {
	// 手动拼接 userinfo，保持凭据原样
	addr := net.JoinHostPort(strings.Trim(r.Host, "[]"), strconv.Itoa(r.Port))
	base := fmt.Sprintf("dm://%s:%s@%s", r.Username, password, addr)
	schema := quoteDMSchemaIdent(dmSchema(r))
	timeoutSec := int(testTimeout / time.Second)
	if timeoutSec <= 0 {
		timeoutSec = 10
	}
	if schema == "" {
		return fmt.Sprintf("%s?socketTimeout=%d", base, timeoutSec)
	}
	return fmt.Sprintf("%s?schema=%s&socketTimeout=%d", base, schema, timeoutSec)
}

// DriverName 返回 dbType 对应的 database/sql 驱动注册名。
func DriverName(dbType string) string {
	return dbType // 驱动名与 dbType 常量值一致
}

// BoundSchema 返回适配器绑定用的默认 schema/owner。
// MySQL 常等同 database；达梦优先 default_schema / database_name / 用户名。
func BoundSchema(r DataResource) string {
	if r.DBType == DriverDM {
		return dmSchema(r)
	}
	if s := strings.TrimSpace(r.DefaultSchema); s != "" {
		return s
	}
	return strings.TrimSpace(r.DatabaseName)
}
