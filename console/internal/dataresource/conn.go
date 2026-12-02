// 连接测试：验证外部数据库可达性、版本、只读事务支持。
//
// 设计文档第三节：连接测试超时 10 秒，返回
//
//	ok, latencyMs, serverVersion, currentDatabase, readOnlyTxSupported, errorCode
package dataresource

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

// fmtError import placeholder removed

// 最近连接测试状态（写入 data_resources.last_test_status）。
// 设计：只读事务认证未通过时不得向普通用户授予 read。
const (
	TestStatusOK     = "ok"       // 连通且只读事务可用
	TestStatusOKNoRO = "ok_no_ro" // 连通但只读事务不可用
	TestStatusFail   = "fail"     // 连接失败
)

// TestResult 是连接测试的返回结构。
type TestResult struct {
	OK                  bool   `json:"ok"`
	LatencyMs           int64  `json:"latencyMs"`
	ServerVersion       string `json:"serverVersion"`
	CurrentDatabase     string `json:"currentDatabase"`
	ReadOnlyTxSupported bool   `json:"readOnlyTxSupported"`
	ErrorCode           string `json:"errorCode,omitempty"`
	// Error 用户可读失败原因（含稳定描述 + 脱敏后的驱动细节，不含密码/DSN）。
	Error string `json:"error,omitempty"`
}

// PersistStatus 返回应写入 last_test_status 的值。
func (r TestResult) PersistStatus() string {
	if !r.OK {
		return TestStatusFail
	}
	if r.ReadOnlyTxSupported {
		return TestStatusOK
	}
	return TestStatusOKNoRO
}

// SupportsReadGrant 是否允许对该资源授予普通用户 read（需最近测试通过只读事务）。
func SupportsReadGrant(lastTestStatus string) bool {
	return lastTestStatus == TestStatusOK
}

// testTimeout 连接测试超时时间。
const testTimeout = 10 * time.Second

// TestConnection 测试给定资源配置的连接。password 为明文密码。
// 不使用连接池：临时打开 *sql.DB，测试后关闭。
func TestConnection(r DataResource, password string) TestResult {
	return TestConnectionContext(context.Background(), r, password)
}

// TestConnectionContext 支持请求级取消的连接测试。
func TestConnectionContext(parentCtx context.Context, r DataResource, password string) TestResult {
	start := time.Now()
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, testTimeout)
	defer cancel()

	driverName := DriverName(r.DBType)
	dsn := BuildDSN(r, password)
	if dsn == "" {
		return TestResult{
			ErrorCode: "UNSUPPORTED_DB_TYPE",
			Error:     ErrorDescription("UNSUPPORTED_DB_TYPE"),
		}
	}

	db, err := sql.Open(driverName, dsn)
	if err != nil {
		code := "OPEN_FAILED"
		return TestResult{
			ErrorCode: code,
			Error:     formatConnErrorWithSecret(code, err, password),
			LatencyMs: time.Since(start).Milliseconds(),
		}
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(testTimeout)

	// Ping
	if err := db.PingContext(ctx); err != nil {
		code := classifyConnError(err)
		return TestResult{
			LatencyMs: time.Since(start).Milliseconds(),
			ErrorCode: code,
			Error:     formatConnErrorWithSecret(code, err, password),
		}
	}

	// 查询版本和当前数据库
	version, currentDB := queryServerInfo(ctx, db, r.DBType)

	// 测试只读事务支持：只查询当前事务/会话状态，不执行任何可能落库的写探针。
	roSupported := testReadOnlyTx(ctx, db, r.DBType)

	return TestResult{
		OK:                  true,
		LatencyMs:           time.Since(start).Milliseconds(),
		ServerVersion:       version,
		CurrentDatabase:     currentDB,
		ReadOnlyTxSupported: roSupported,
	}
}

// queryServerInfo 查询数据库版本和当前数据库名。失败时返回空字符串，不阻断测试结果。
func queryServerInfo(ctx context.Context, db *sql.DB, dbType string) (version, currentDB string) {
	versionSQL, currentDBSQL := serverInfoSQL(dbType)
	if versionSQL != "" {
		var v string
		if err := db.QueryRowContext(ctx, versionSQL).Scan(&v); err == nil {
			version = v
		}
	}
	if currentDBSQL != "" {
		var c string
		if err := db.QueryRowContext(ctx, currentDBSQL).Scan(&c); err == nil {
			currentDB = c
		}
	}
	return
}

// serverInfoSQL 返回各数据库的版本查询和当前数据库查询 SQL。
func serverInfoSQL(dbType string) (versionSQL, currentDBSQL string) {
	switch dbType {
	case DriverPostgreSQL, DriverKingbase:
		return "SELECT version()", "SELECT current_database()"
	case DriverMySQL:
		return "SELECT VERSION()", "SELECT DATABASE()"
	case DriverDM:
		// v$version 多列；与 adapter_dm.Ping 一致，只取 banner 供单列 Scan
		return "SELECT banner FROM v$version WHERE rownum = 1", "SELECT name FROM v$database WHERE rownum = 1"
	}
	return "", ""
}

// testReadOnlyTx 测试数据库是否真正进入只读事务/会话。
// 不使用 DDL/DML 探针：权限错误、语法错误不能证明只读生效，且部分数据库 DDL 可能隐式提交。
func testReadOnlyTx(ctx context.Context, db *sql.DB, dbType string) bool {
	if dbType == DriverDM {
		// 达梦适配器在 Begin 中验证 RDONLY。顺序探测两次，验证单连接复用后依然为只读。
		adapter := newDMAdapter(db, "")
		for i := 0; i < 2; i++ {
			tx, err := adapter.Begin(ctx, true)
			if err != nil {
				return false
			}
			if err := tx.Rollback(); err != nil {
				return false
			}
		}
		return true
	}

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false
	}
	defer tx.Rollback()

	switch dbType {
	case DriverPostgreSQL, DriverKingbase:
		var state string
		if err := tx.QueryRowContext(ctx, "SHOW transaction_read_only").Scan(&state); err != nil {
			return false
		}
		return isReadOnlyState(state)
	case DriverMySQL:
		var state any
		err := tx.QueryRowContext(ctx, "SELECT @@transaction_read_only").Scan(&state)
		if err != nil {
			// MySQL 5.7/部分兼容实现使用旧变量名。
			err = tx.QueryRowContext(ctx, "SELECT @@tx_read_only").Scan(&state)
		}
		return err == nil && isReadOnlyState(state)
	default:
		return false
	}
}

func isReadOnlyState(v any) bool {
	switch value := v.(type) {
	case bool:
		return value
	case int64:
		return value == 1
	case int:
		return value == 1
	case uint64:
		return value == 1
	case uint:
		return value == 1
	case []byte:
		return isReadOnlyState(string(value))
	case string:
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "1", "on", "true", "yes", "y":
			return true
		}
	}
	return false
}

// classifyConnError 将底层连接错误归类为稳定的错误码（不含敏感信息）。
func classifyConnError(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.ToLower(err.Error())
	// 含中文达梦/国产库常见文案
	switch {
	case strings.Contains(msg, "timeout") || strings.Contains(msg, "context deadline exceeded") ||
		strings.Contains(msg, "i/o timeout") || strings.Contains(msg, "超时"):
		return "CONN_TIMEOUT"
	case strings.Contains(msg, "authentication") || strings.Contains(msg, "password") ||
		strings.Contains(msg, "login") || strings.Contains(msg, "auth fail") ||
		strings.Contains(msg, "invalid username") || strings.Contains(msg, "invalid user") ||
		strings.Contains(msg, "access denied") || strings.Contains(msg, "登录失败") ||
		strings.Contains(msg, "用户名") || strings.Contains(msg, "密码错误") ||
		strings.Contains(msg, "口令") || strings.Contains(msg, "鉴权"):
		return "AUTH_FAILED"
	case strings.Contains(msg, "connection refused") || strings.Contains(msg, "no such host") ||
		strings.Contains(msg, "network is unreachable") || strings.Contains(msg, "connectex") ||
		strings.Contains(msg, "actively refused") || strings.Contains(msg, "找不到主机") ||
		strings.Contains(msg, "无法连接") || strings.Contains(msg, "拒绝") && strings.Contains(msg, "连接"):
		return "CONN_REFUSED"
	case strings.Contains(msg, "tls") || strings.Contains(msg, "ssl") || strings.Contains(msg, "certificate"):
		return "TLS_ERROR"
	default:
		return "CONN_ERROR"
	}
}

// ErrorDescription 返回错误码的可读描述（供 API 直接返回）。
func ErrorDescription(code string) string {
	switch code {
	case "CONN_TIMEOUT":
		return "连接超时"
	case "AUTH_FAILED":
		return "认证失败：用户名或密码错误"
	case "CONN_REFUSED":
		return "无法连接：主机不可达或端口未开放"
	case "TLS_ERROR":
		return "TLS/SSL 错误"
	case "UNSUPPORTED_DB_TYPE":
		return "不支持的数据库类型"
	case "OPEN_FAILED":
		return "驱动初始化失败"
	case "CONN_ERROR":
		return "连接失败"
	default:
		return "连接失败"
	}
}

// formatConnError 组合稳定描述与脱敏驱动细节，便于用户排查（尤其达梦等中文错误）。
func formatConnError(code string, err error) string {
	return formatConnErrorWithSecret(code, err, "")
}

func formatConnErrorWithSecret(code string, err error, secret string) string {
	base := ErrorDescription(code)
	if err == nil {
		return base
	}
	msg := err.Error()
	if len(secret) >= 4 {
		msg = strings.ReplaceAll(msg, secret, "***")
	}
	detail := sanitizeErrMsg(msg)
	detail = strings.TrimSpace(detail)
	if detail == "" {
		return base
	}
	// 细节已与基线相同或已含基线时不再重复拼接
	if strings.EqualFold(detail, base) || strings.Contains(detail, base) {
		return detail
	}
	return base + "（" + detail + "）"
}
