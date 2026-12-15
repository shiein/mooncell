package consoleapp

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"log"
	"os"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite" // 纯 Go sqlite 驱动,无 CGO,利于单二进制

	"mooncell/console/internal/dataresource"
	"mooncell/console/internal/etl"
	etlstore "mooncell/console/internal/etl/store"
	"mooncell/console/internal/remotebrowser"
	"mooncell/console/internal/serverops"
)

type Store struct {
	db  *sql.DB
	ttl time.Duration
}

func openDB(cfg *Config) *Store {
	// busy_timeout:双开/自更新竞态下另一进程持锁时,避免登录等请求无限挂起(浏览器一直 pending)。
	// 5s 内拿不到锁则返回 error,前端可报错而非转圈到超时。
	dsn := cfg.Database.Path
	if dsn == "" {
		dsn = "mooncell.db"
	}
	// modernc.org/sqlite:查询串参数 _pragma=...
	if !strings.Contains(dsn, "?") {
		dsn += "?_pragma=busy_timeout(5000)"
	} else {
		dsn += "&_pragma=busy_timeout(5000)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		log.Fatalf("[db] 打开数据库失败: %v", err)
	}
	// sqlite 写串行,限制连接数避免 "database is locked"
	db.SetMaxOpenConns(1)
	// 验证连接 + 再次声明 busy_timeout(部分驱动对 DSN pragma 支持不一,双保险)。
	if _, err := db.Exec(`PRAGMA busy_timeout = 5000`); err != nil {
		log.Printf("[db] 设置 busy_timeout 失败(可忽略): %v", err)
	}

	migrateDeploys(db) // 旧库 deploys(单列 release_id 主键)→ 复合主键前的一次性迁移

	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS users (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			username      TEXT    UNIQUE NOT NULL,
			password_hash TEXT    NOT NULL,
			role          TEXT    NOT NULL DEFAULT 'admin',
			created_at    INTEGER NOT NULL
		);
		CREATE TABLE IF NOT EXISTS sessions (
			token      TEXT    PRIMARY KEY,
			lease_id   TEXT    NOT NULL DEFAULT '',
			username   TEXT    NOT NULL,
			created_at INTEGER NOT NULL,
			expires_at INTEGER NOT NULL,
			app_unlocks TEXT NOT NULL DEFAULT '{}'
		);
		CREATE INDEX IF NOT EXISTS idx_sessions_expires ON sessions(expires_at);
		CREATE INDEX IF NOT EXISTS idx_sessions_username ON sessions(username);
		CREATE TABLE IF NOT EXISTS entities (
			seq  INTEGER PRIMARY KEY AUTOINCREMENT,
			kind TEXT NOT NULL,
			id   TEXT NOT NULL,
			data TEXT NOT NULL,
			UNIQUE(kind, id)
		);
		CREATE INDEX IF NOT EXISTS idx_entities_kind_seq ON entities(kind, seq DESC);
		CREATE INDEX IF NOT EXISTS idx_entities_release_app ON entities(json_extract(data,'$.appId'), seq DESC)
			WHERE kind='release';
		CREATE TABLE IF NOT EXISTS agents (
			id         TEXT    PRIMARY KEY,
			name       TEXT    NOT NULL,
			addr       TEXT    NOT NULL,
			token      TEXT    NOT NULL,
			created_at INTEGER NOT NULL
		);
		CREATE TABLE IF NOT EXISTS deploys (
			op          TEXT    NOT NULL,
			app_id      TEXT    NOT NULL,
			release_id  TEXT    NOT NULL,
			result      TEXT    NOT NULL,
			fingerprint TEXT    NOT NULL DEFAULT '',
			created_at  INTEGER NOT NULL,
			PRIMARY KEY (op, app_id, release_id)
		);
		CREATE TABLE IF NOT EXISTS app_trash (
			id TEXT PRIMARY KEY,
			data TEXT NOT NULL,
			deleted_at INTEGER NOT NULL,
			deleted_by TEXT NOT NULL
		);
		CREATE INDEX IF NOT EXISTS idx_app_trash_deleted ON app_trash(deleted_at DESC, id);
		CREATE TABLE IF NOT EXISTS metrics (
			agent_id TEXT    NOT NULL,
			ts       INTEGER NOT NULL,
			cpu      REAL,
			mem      REAL,
			disk     REAL
		);
		CREATE INDEX IF NOT EXISTS idx_metrics_agent_ts ON metrics(agent_id, ts);
		CREATE INDEX IF NOT EXISTS idx_metrics_ts ON metrics(ts);
		CREATE TABLE IF NOT EXISTS user_apps (
			username TEXT NOT NULL,
			app_id   TEXT NOT NULL,
			PRIMARY KEY (username, app_id)
		);
		CREATE INDEX IF NOT EXISTS idx_user_apps_app ON user_apps(app_id);
	`); err != nil {
		log.Fatalf("[db] 建表失败: %v", err)
	}
	if err := migrateSessionLeaseIDs(db); err != nil {
		log.Fatalf("[db] 迁移会话租约标识失败: %v", err)
	}

	store := &Store{db: db, ttl: time.Duration(cfg.Session.TTLHours) * time.Hour}

	// 数据资源模块迁移会清空旧版本遗留的 credential_cipher，密码不再持久化。
	if err := dataresource.MigrateDataResources(db); err != nil {
		log.Fatalf("[db] 数据资源迁移失败: %v", err)
	}
	// 服务器运维表无条件迁移（feature flag 只控制路由/运行时，不控制 schema）。
	if err := serverops.Migrate(db); err != nil {
		log.Fatalf("[db] 服务器运维迁移失败: %v", err)
	}
	// 数据集成表无条件迁移（[etl].enabled 只控制服务与路由）。
	if err := etl.Migrate(db); err != nil {
		log.Fatalf("[db] 数据集成迁移失败: %v", err)
	}
	// 远程浏览器授权表无条件迁移（[remote_browser].enabled 只控制服务与路由）。
	if err := remotebrowser.Migrate(db); err != nil {
		log.Fatalf("[db] 远程浏览器迁移失败: %v", err)
	}
	rawPath := cfg.Database.Path
	if rawPath == "" {
		rawPath = "mooncell.db"
	}
	if rawPath != ":memory:" && !strings.HasPrefix(rawPath, "file:") {
		for _, p := range []string{rawPath, rawPath + "-wal", rawPath + "-shm"} {
			if err := os.Chmod(p, 0o600); err != nil && !os.IsNotExist(err) {
				log.Printf("[db] 收紧数据库文件权限失败 %s: %v", p, err)
			}
		}
	}
	return store
}

func (s *Store) Close() error { return s.db.Close() }

// AgentRow 是注册的远端 Agent(token 仅服务端用,列表对外时置空)。
type AgentRow struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Addr      string `json:"addr"`
	Token     string `json:"token,omitempty"`
	CreatedAt int64  `json:"createdAt"`
}

func (s *Store) listAgents() ([]AgentRow, error) {
	rows, err := s.db.Query("SELECT id, name, addr, created_at FROM agents ORDER BY created_at")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AgentRow{}
	for rows.Next() {
		var a AgentRow
		if err := rows.Scan(&a.ID, &a.Name, &a.Addr, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a) // 不含 token
	}
	return out, rows.Err()
}

func (s *Store) getAgent(id string) (AgentRow, bool) {
	var a AgentRow
	if err := s.db.QueryRow("SELECT id, name, addr, token, created_at FROM agents WHERE id = ?", id).
		Scan(&a.ID, &a.Name, &a.Addr, &a.Token, &a.CreatedAt); err != nil {
		return AgentRow{}, false
	}
	return a, true
}

func (s *Store) addAgent(id, name, addr, token string) error {
	_, err := s.db.Exec(
		"INSERT INTO agents (id, name, addr, token, created_at) VALUES (?, ?, ?, ?, ?)",
		id, name, addr, token, time.Now().UnixMilli(),
	)
	return err
}

func (s *Store) deleteAgent(id string) error {
	_, err := s.db.Exec("DELETE FROM agents WHERE id = ?", id)
	return err
}

// migrateDeploys 把旧的「单列 release_id 主键」deploys 表迁移到复合主键前清理:
// 旧表无 op 列时直接 DROP(幂等去重记录非持久业务数据,丢弃可接受),由后续 CREATE 重建新结构。
func migrateDeploys(db *sql.DB) {
	rows, err := db.Query(`PRAGMA table_info(deploys)`)
	if err != nil {
		return // 表尚不存在(全新库):无需迁移
	}
	defer rows.Close()
	hasOp, hasFp, hasAny := false, false, false
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return
		}
		hasAny = true
		switch name {
		case "op":
			hasOp = true
		case "fingerprint":
			hasFp = true
		}
	}
	if hasAny && !hasOp {
		db.Exec(`DROP TABLE deploys`)
		log.Printf("[db] 迁移 deploys → 复合主键(op,app_id,release_id),旧去重记录已清空")
		return
	}
	if hasAny && hasOp && !hasFp {
		// 已是复合主键但缺 fingerprint 列:补列(旧记录指纹为空,命中比对时视为不一致 → 放行给 Agent 裁决)。
		db.Exec(`ALTER TABLE deploys ADD COLUMN fingerprint TEXT NOT NULL DEFAULT ''`)
		log.Printf("[db] 迁移 deploys → 增加 fingerprint 列")
	}
}

// getDeploy 返回某 (op,appId,releaseId) 已记录的结果与指纹(幂等:同操作+同 app+同 release)。
// 按操作与应用隔离——部署/还原、不同 app 复用同一 releaseId 不会互相误命中。
// 调用方还需比对指纹:仅当指纹一致才短路,否则放行给 Agent 做最终裁决。
func (s *Store) getDeploy(op, appID, releaseID string) (result, fingerprint string, ok bool) {
	if err := s.db.QueryRow(
		"SELECT result, fingerprint FROM deploys WHERE op = ? AND app_id = ? AND release_id = ?",
		op, appID, releaseID,
	).Scan(&result, &fingerprint); err != nil {
		return "", "", false
	}
	return result, fingerprint, true
}

func (s *Store) putDeploy(op, appID, releaseID, result, fingerprint string) {
	s.db.Exec(
		`INSERT INTO deploys (op, app_id, release_id, result, fingerprint, created_at) VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(op, app_id, release_id) DO UPDATE SET result = excluded.result, fingerprint = excluded.fingerprint, created_at = excluded.created_at`,
		op, appID, releaseID, result, fingerprint, time.Now().UnixMilli(),
	)
}

// seedAdmin 仅在用户表为空时种入默认管理员(bcrypt)。
func (s *Store) seedAdmin(username, password string) {
	var n int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM users").Scan(&n); err != nil {
		log.Printf("[db] 统计用户失败: %v", err)
		return
	}
	if n > 0 {
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		log.Printf("[db] 口令哈希失败: %v", err)
		return
	}
	if _, err := s.db.Exec(
		"INSERT INTO users (username, password_hash, role, created_at) VALUES (?, ?, ?, ?)",
		username, string(hash), "admin", time.Now().UnixMilli(),
	); err != nil {
		log.Printf("[db] 种子管理员失败: %v", err)
		return
	}
	// 不打印明文口令:journal 会长期留存;初始密码由 install.sh 首次安装摘要一次性输出。
	log.Printf("[db] 已创建默认管理员: %s(初始口令见安装摘要 / config.toml)", username)
}

// UserInfo 是用户列表对外形态(不含口令哈希)。
type UserInfo struct {
	Username             string                           `json:"username"`
	Role                 string                           `json:"role"`
	CreatedAt            int64                            `json:"createdAt"`
	AppIDs               []string                         `json:"appIds"`               // 授权访问的应用;admin 忽略(全量)
	DataResourceGrants   []dataresource.DataResourceGrant `json:"dataResourceGrants"`   // 数据资源授权;admin 忽略(隐式全量)
	ServerResourceGrants []serverops.ServerResourceGrant  `json:"serverResourceGrants"` // 服务器运维授权;admin 忽略(隐式全量)
	EtlGrants            []etlstore.DefinitionGrant       `json:"etlGrants"`            // 数据集成定义授权;admin 忽略(隐式全量)
	RemoteBrowserGrants  []remotebrowser.UserGrant        `json:"remoteBrowserGrants"`  // 远程浏览器站点授权（按 users.id 持久化）
}

func (s *Store) lookupUserID(username string) (int64, error) {
	var id int64
	err := s.db.QueryRow("SELECT id FROM users WHERE username = ?", username).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

func (s *Store) userRole(username string) string {
	role, _ := s.lookupUserRole(username)
	return role
}

func (s *Store) lookupUserRole(username string) (string, error) {
	var role string
	err := s.db.QueryRow("SELECT role FROM users WHERE username = ?", username).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return role, err
}

func (s *Store) listUsers() ([]UserInfo, error) {
	// 注意:db.SetMaxOpenConns(1)。禁止在 rows 未 Close 时再 Query——会占死唯一连接,
	// 用户管理页无限 loading,随后登录/hydrate 全部挂起。
	rows, err := s.db.Query("SELECT id, username, role, created_at FROM users ORDER BY created_at")
	if err != nil {
		return nil, err
	}
	out := []UserInfo{}
	userIDs := []int64{}
	for rows.Next() {
		var uid int64
		var u UserInfo
		if err := rows.Scan(&uid, &u.Username, &u.Role, &u.CreatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		u.AppIDs = []string{}
		u.DataResourceGrants = []dataresource.DataResourceGrant{}
		u.ServerResourceGrants = []serverops.ServerResourceGrant{}
		u.EtlGrants = []etlstore.DefinitionGrant{}
		u.RemoteBrowserGrants = []remotebrowser.UserGrant{}
		out = append(out, u)
		userIDs = append(userIDs, uid)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	// 批量拉应用授权,再按用户填入(一次查询,无嵌套)。
	appRows, err := s.db.Query("SELECT username, app_id FROM user_apps ORDER BY username, app_id")
	if err != nil {
		return nil, err
	}
	defer appRows.Close()
	byUser := map[string][]string{}
	for appRows.Next() {
		var user, appID string
		if err := appRows.Scan(&user, &appID); err != nil {
			return nil, err
		}
		byUser[user] = append(byUser[user], appID)
	}
	if err := appRows.Err(); err != nil {
		return nil, err
	}
	// 批量拉数据资源授权。
	grantsByUser, err := dataresource.AllGrantsByUser(s.db)
	if err != nil {
		return nil, err
	}
	// 批量拉服务器运维授权。
	srvGrantsByUser, err := serverops.AllGrantsByUser(s.db)
	if err != nil {
		return nil, err
	}
	// 批量拉数据集成定义授权。
	etlGrantsByUser, err := etlstore.AllGrantsByUser(s.db)
	if err != nil {
		return nil, err
	}
	// 批量拉远程浏览器站点授权（按 users.id 映射，不向客户端暴露 user_id）。
	rbGrantsByUID, err := remotebrowser.AllGrantsByUserID(s.db)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if apps, ok := byUser[out[i].Username]; ok {
			out[i].AppIDs = apps
		}
		if gs, ok := grantsByUser[out[i].Username]; ok {
			out[i].DataResourceGrants = gs
		}
		if gs, ok := srvGrantsByUser[out[i].Username]; ok {
			out[i].ServerResourceGrants = gs
		}
		if gs, ok := etlGrantsByUser[out[i].Username]; ok {
			out[i].EtlGrants = gs
		}
		if gs, ok := rbGrantsByUID[userIDs[i]]; ok {
			out[i].RemoteBrowserGrants = gs
		}
	}
	return out, nil
}

func (s *Store) createUser(username, password, role string) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(
		"INSERT INTO users (username, password_hash, role, created_at) VALUES (?, ?, ?, ?)",
		username, string(hash), role, time.Now().UnixMilli(),
	)
	return err // UNIQUE 冲突 → 用户名已存在
}

// createUserBundle 在一个 SQLite 事务中创建用户、应用授权、数据资源授权、服务器运维、数据集成与远程浏览器授权。
func (s *Store) createUserBundle(
	username, password, role string,
	appIDs []string,
	grants []dataresource.DataResourceGrant,
	serverGrants []serverops.ServerResourceGrant,
	etlGrants []etlstore.DefinitionGrant,
	rbGrants []remotebrowser.UserGrant,
	rbCatalog *remotebrowser.SiteCatalog,
	grantedBy string,
) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(
		"INSERT INTO users (username, password_hash, role, created_at) VALUES (?, ?, ?, ?)",
		username, string(hash), role, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	newUserID, err := res.LastInsertId()
	if err != nil || newUserID <= 0 {
		return errors.New("获取新建用户 ID 失败")
	}
	for _, id := range appIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, err := tx.Exec(
			"INSERT INTO user_apps (username, app_id) VALUES (?, ?)", username, id); err != nil {
			return err
		}
	}
	if err := dataresource.SetUserGrantsTx(tx, username, grants, grantedBy); err != nil {
		return err
	}
	if err := serverops.SetUserGrantsTx(tx, username, serverGrants, grantedBy); err != nil {
		return err
	}
	if err := etlstore.SetUserGrantsTx(tx, username, etlGrants, grantedBy); err != nil {
		return err
	}
	if len(rbGrants) > 0 {
		if err := remotebrowser.SetUserGrantsTx(tx, newUserID, rbGrants, grantedBy, rbCatalog); err != nil {
			return err
		}
		for _, g := range rbGrants {
			if err := remotebrowser.WriteAuditTx(tx, remotebrowser.AuditEntry{
				User:   grantedBy,
				Action: "远程浏览器·变更站点授权",
				SiteID: strings.TrimSpace(g.SiteID),
				Result: "已授予:" + username,
			}); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// setUserApps 全量替换用户的应用授权列表(事务:失败回滚,不留半成品 ACL)。
func (s *Store) setUserApps(username string, appIDs []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM user_apps WHERE username = ?", username); err != nil {
		return err
	}
	for _, id := range appIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, err := tx.Exec("INSERT INTO user_apps (username, app_id) VALUES (?, ?)", username, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// deleteUserAppsByApp 删除应用时清理所有用户对该 app 的授权行。
func (s *Store) deleteUserAppsByApp(appID string) error {
	_, err := s.db.Exec("DELETE FROM user_apps WHERE app_id = ?", appID)
	return err
}

func (s *Store) userAppIDs(username string) ([]string, error) {
	rows, err := s.db.Query("SELECT app_id FROM user_apps WHERE username = ? ORDER BY app_id", username)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// userHasApp 判断非 admin 用户是否被授权访问某应用。
func (s *Store) userHasApp(username, appID string) bool {
	var n int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM user_apps WHERE username = ? AND app_id = ?", username, appID).Scan(&n); err != nil {
		return false
	}
	return n > 0
}

// updateUserPassword 更新口令;password 空则跳过。
func (s *Store) updateUserPassword(username, password string) error {
	if strings.TrimSpace(password) == "" {
		return nil
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	res, err := s.db.Exec("UPDATE users SET password_hash = ? WHERE username = ?", string(hash), username)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// deleteUser 原子删除用户并清其会话、应用授权、数据资源授权与个人保存 SQL。
// admin 仅在「删除后仍至少剩 1 个 admin」时才删。
// 返回是否实际删除(false 且 err==nil = 被守卫拦下或用户不存在)。
func (s *Store) deleteUser(username string) (bool, error) {
	deleted, _, err := s.deleteUserWithID(username)
	return deleted, err
}

// deleteUserWithID 原子删除用户并返回其原 users.id，供运行时失效远程浏览器会话（§5.3）。
// 事务内先取 ID 并清理 remote_browser_grants；若用户删除影响行数不为 1（如最后一名管理员受保护），整笔回滚。
func (s *Store) deleteUserWithID(username string) (bool, int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, 0, err
	}
	defer tx.Rollback()
	var targetUID int64
	if err := tx.QueryRow("SELECT id FROM users WHERE username = ?", username).Scan(&targetUID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, 0, nil
		}
		return false, 0, err
	}
	if err := remotebrowser.DeleteUserGrantsTx(tx, targetUID); err != nil {
		return false, 0, err
	}
	res, err := tx.Exec(
		`DELETE FROM users
		 WHERE username = ?
		   AND (role != 'admin' OR (SELECT COUNT(*) FROM users WHERE role = 'admin') > 1)`,
		username)
	if err != nil {
		return false, 0, err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		// 未实际删除（如最后一名管理员保护）→ 回滚上面对 remote_browser_grants 的清理。
		return false, 0, nil
	}
	for _, stmt := range []string{
		"DELETE FROM sessions WHERE username = ?",
		"DELETE FROM user_apps WHERE username = ?",
		"DELETE FROM data_resource_grants WHERE username = ?",
		"DELETE FROM saved_sql WHERE username = ?",
		"DELETE FROM server_resource_grants WHERE username = ?",
		"DELETE FROM etl_grants WHERE username = ?",
		"DELETE FROM etl_connection_grants WHERE username = ?",
	} {
		if _, err := tx.Exec(stmt, username); err != nil {
			return false, 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, 0, err
	}
	return true, targetUID, nil
}

// updateUserBundle 在同一 SQLite 事务中更新口令(可选)与各类授权(可选)。
// 任一失败整单回滚，避免半成品。返回事务内确认被撤销/策略变更的远程浏览器站点列表。
func (s *Store) updateUserBundle(
	username, password string,
	appIDs *[]string,
	grants *[]dataresource.DataResourceGrant,
	serverGrants *[]serverops.ServerResourceGrant,
	etlGrants *[]etlstore.DefinitionGrant,
	rbGrants *[]remotebrowser.UserGrant,
	rbCatalog *remotebrowser.SiteCatalog,
	grantedBy string,
	beforeCommit func(),
) ([]string, error) {
	var hash []byte
	if strings.TrimSpace(password) != "" {
		var err error
		hash, err = bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
		if err != nil {
			return nil, err
		}
	}

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var targetUID int64
	if err := tx.QueryRow("SELECT id FROM users WHERE username = ?", username).Scan(&targetUID); err != nil {
		return nil, err
	}

	if hash != nil {
		res, err := tx.Exec("UPDATE users SET password_hash = ? WHERE username = ?", string(hash), username)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil, sql.ErrNoRows
		}
	}
	if appIDs != nil {
		if _, err := tx.Exec("DELETE FROM user_apps WHERE username = ?", username); err != nil {
			return nil, err
		}
		for _, id := range *appIDs {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if _, err := tx.Exec("INSERT INTO user_apps (username, app_id) VALUES (?, ?)", username, id); err != nil {
				return nil, err
			}
		}
	}
	if grants != nil {
		if err := dataresource.SetUserGrantsTx(tx, username, *grants, grantedBy); err != nil {
			return nil, err
		}
	}
	if serverGrants != nil {
		if err := serverops.SetUserGrantsTx(tx, username, *serverGrants, grantedBy); err != nil {
			return nil, err
		}
	}
	if etlGrants != nil {
		if err := etlstore.SetUserGrantsTx(tx, username, *etlGrants, grantedBy); err != nil {
			return nil, err
		}
	}
	var revokedRBSites []string
	if rbGrants != nil {
		oldRBGrants, err := remotebrowser.UserGrantsTx(tx, targetUID)
		if err != nil {
			return nil, err
		}
		oldRB := make(map[string]string, len(oldRBGrants))
		for _, g := range oldRBGrants {
			oldRB[g.SiteID] = g.PolicyDigest
		}
		nextRB := make(map[string]string, len(*rbGrants))
		for _, g := range *rbGrants {
			nextRB[strings.TrimSpace(g.SiteID)] = strings.TrimSpace(g.PolicyDigest)
		}
		for _, old := range oldRBGrants {
			if digest, still := nextRB[old.SiteID]; !still || digest != old.PolicyDigest {
				revokedRBSites = append(revokedRBSites, old.SiteID)
			}
		}
		if err := remotebrowser.SetUserGrantsTx(tx, targetUID, *rbGrants, grantedBy, rbCatalog); err != nil {
			return nil, err
		}
		for _, siteID := range revokedRBSites {
			result := "已撤销:" + username
			if _, still := nextRB[siteID]; still {
				result = "策略更新重授:" + username
			}
			if err := remotebrowser.WriteAuditTx(tx, remotebrowser.AuditEntry{
				User:   grantedBy,
				Action: "远程浏览器·变更站点授权",
				SiteID: siteID,
				Result: result,
			}); err != nil {
				return nil, err
			}
		}
		for _, g := range *rbGrants {
			siteID := strings.TrimSpace(g.SiteID)
			if _, existed := oldRB[siteID]; !existed {
				if err := remotebrowser.WriteAuditTx(tx, remotebrowser.AuditEntry{
					User:   grantedBy,
					Action: "远程浏览器·变更站点授权",
					SiteID: siteID,
					Result: "已授予:" + username,
				}); err != nil {
					return nil, err
				}
			}
		}
	}
	if beforeCommit != nil {
		beforeCommit()
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return revokedRBSites, nil
}

// countAdmins 用于防止删掉最后一个管理员。
func (s *Store) countAdmins() int {
	var n int
	s.db.QueryRow("SELECT COUNT(*) FROM users WHERE role = 'admin'").Scan(&n)
	return n
}

func (s *Store) verifyUser(username, password string) bool {
	var hash string
	if err := s.db.QueryRow("SELECT password_hash FROM users WHERE username = ?", username).Scan(&hash); err != nil {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

func (s *Store) createSession(username string) (string, time.Time, error) {
	token := randomToken()
	leaseID := sessionLeaseID(token)
	now := time.Now()
	exp := now.Add(s.ttl)
	if _, err := s.db.Exec(
		"INSERT INTO sessions (token, lease_id, username, created_at, expires_at) VALUES (?, ?, ?, ?, ?)",
		token, leaseID, username, now.UnixMilli(), exp.UnixMilli(),
	); err != nil {
		log.Printf("[db] 写入会话失败: %v", err)
		return "", time.Time{}, err
	}
	return token, exp, nil
}

// sessionAbsoluteMax 是会话绝对最长生命周期:即便持续有动作滑动续期,从登录起超过即失效、需重新登录(纵深防御)。
const sessionAbsoluteMax = 3 * time.Hour

// sessionLeaseID 是登录 token 的单向标识，只用于进程内凭据租约和精确失效。
// 下游模块永远拿不到可作为 Bearer 凭据使用的原始 mc_sid。
func sessionLeaseID(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

type loginSession struct {
	UserID   int64
	Username string
	LeaseID  string
}

// sessionByToken 只校验会话，不续期。过期时仍返回身份，供调用方精确清理该登录会话的内存租约。
func (s *Store) sessionByToken(token string) (loginSession, bool) {
	sess, _, ok := s.sessionWithRole(token)
	return sess, ok
}

func (s *Store) sessionWithRole(token string) (loginSession, string, bool) {
	var sess loginSession
	var role string
	var created, exp int64
	if err := s.db.QueryRow(`
		SELECT s.username, s.lease_id, s.created_at, s.expires_at, COALESCE(u.role, ''), COALESCE(u.id, 0)
		FROM sessions AS s LEFT JOIN users AS u ON u.username = s.username
		WHERE s.token = ?`, token,
	).Scan(&sess.Username, &sess.LeaseID, &created, &exp, &role, &sess.UserID); err != nil {
		return loginSession{}, "", false
	}
	if sess.LeaseID == "" {
		sess.LeaseID = sessionLeaseID(token)
	}
	now := time.Now().UnixMilli()
	if exp <= now || now-created >= sessionAbsoluteMax.Milliseconds() {
		_, _ = s.db.Exec("DELETE FROM sessions WHERE token = ?", token)
		return sess, "", false
	}
	return sess, role, true
}

// userByToken 仅校验会话有效性(闲置过期 / 超绝对寿命即清理并失败),不做续期。
// 续期由 touchSession 单独负责,且只在"用户动作"请求上调用——避免后台轮询把闲置会话续命。
// 过期时仍返回 username 且 ok=false，便于调用方回滚该用户数据资源工作台事务。
func (s *Store) userByToken(token string) (string, bool) {
	sess, ok := s.sessionByToken(token)
	return sess.Username, ok
}

// touchSession 滑动续期(idle timeout):把过期推到 now+ttl。仅供"用户动作"请求调用。
// 节流写在 SQL 里(距上次续期满 1 分钟才更新),避免高频请求写放大。
func (s *Store) touchSession(token string) {
	s.touchLeaseSession(sessionLeaseID(token))
}

// touchLeaseSession 仅续期指定登录会话，不能让同一用户的其它浏览器会话被一并续期。
func (s *Store) touchLeaseSession(leaseID string) {
	if s.ttl <= time.Minute {
		return
	}
	now := time.Now()
	_, _ = s.db.Exec(
		`UPDATE sessions SET expires_at = ?
		 WHERE lease_id = ? AND expires_at > ? AND (? - created_at) < ? AND expires_at <= ?`,
		now.Add(s.ttl).UnixMilli(), leaseID, now.UnixMilli(), now.UnixMilli(),
		sessionAbsoluteMax.Milliseconds(), now.Add(s.ttl-time.Minute).UnixMilli(),
	)
}

func (s *Store) deleteSession(token string) {
	s.db.Exec("DELETE FROM sessions WHERE token = ?", token)
}

func (s *Store) deleteUserSessions(username string) {
	_, _ = s.db.Exec("DELETE FROM sessions WHERE username = ?", username)
}

// loginSessionActive 判断精确登录会话是否有效，供 SSH WebSocket 周期校验。
func (s *Store) loginSessionActive(leaseID string) bool {
	var n int
	now := time.Now().UnixMilli()
	_ = s.db.QueryRow(
		`SELECT COUNT(*) FROM sessions WHERE lease_id = ? AND expires_at > ? AND (? - created_at) < ?`,
		leaseID, now, now, sessionAbsoluteMax.Milliseconds(),
	).Scan(&n)
	return n > 0
}

// reapExpiredSessions 删除已闲置或达到绝对寿命的登录会话，并返回需清理的内存租约。
func (s *Store) reapExpiredSessions(now time.Time) []loginSession {
	nowMS := now.UnixMilli()
	rows, err := s.db.Query(
		`SELECT username, lease_id FROM sessions
		 WHERE expires_at <= ? OR (? - created_at) >= ?`,
		nowMS, nowMS, sessionAbsoluteMax.Milliseconds(),
	)
	if err != nil {
		return nil
	}
	var expired []loginSession
	for rows.Next() {
		var sess loginSession
		if err := rows.Scan(&sess.Username, &sess.LeaseID); err == nil && sess.LeaseID != "" {
			expired = append(expired, sess)
		}
	}
	_ = rows.Close()
	if len(expired) > 0 {
		_, _ = s.db.Exec(
			`DELETE FROM sessions WHERE expires_at <= ? OR (? - created_at) >= ?`,
			nowMS, nowMS, sessionAbsoluteMax.Milliseconds(),
		)
	}
	return expired
}

func migrateSessionLeaseIDs(db *sql.DB) error {
	rows, err := db.Query(`PRAGMA table_info(sessions)`)
	if err != nil {
		return err
	}
	hasLeaseID := false
	hasAppUnlocks := false
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull, pk int
		var defaultValue any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk); err != nil {
			rows.Close()
			return err
		}
		if name == "lease_id" {
			hasLeaseID = true
		}
		if name == "app_unlocks" {
			hasAppUnlocks = true
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if !hasLeaseID {
		if _, err := db.Exec(`ALTER TABLE sessions ADD COLUMN lease_id TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if !hasAppUnlocks {
		if _, err := db.Exec(`ALTER TABLE sessions ADD COLUMN app_unlocks TEXT NOT NULL DEFAULT '{}'`); err != nil {
			return err
		}
	}
	tokenRows, err := db.Query(`SELECT token FROM sessions WHERE lease_id = ''`)
	if err != nil {
		return err
	}
	var tokens []string
	for tokenRows.Next() {
		var token string
		if err := tokenRows.Scan(&token); err != nil {
			tokenRows.Close()
			return err
		}
		tokens = append(tokens, token)
	}
	if err := tokenRows.Close(); err != nil {
		return err
	}
	for _, token := range tokens {
		if _, err := db.Exec(`UPDATE sessions SET lease_id = ? WHERE token = ?`, sessionLeaseID(token), token); err != nil {
			return err
		}
	}
	_, err = db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_sessions_lease_id ON sessions(lease_id)`)
	return err
}
