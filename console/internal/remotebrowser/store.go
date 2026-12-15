package remotebrowser

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// UserGrant is the wire/storage representation of one site grant for a user (§5.3).
type UserGrant struct {
	SiteID       string `json:"siteId"`
	PolicyDigest string `json:"policyDigest"`
}

// ErrInvalidGrant indicates an unknown siteId, duplicate entry, or stale policyDigest.
var ErrInvalidGrant = errors.New("无效或已过期的远程浏览器站点授权")

// Migrate idempotently creates the remote_browser_grants table (§5.3).
// Runs unconditionally in openDB even when remote_browser.enabled=false.
func Migrate(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS remote_browser_grants (
			user_id       INTEGER NOT NULL,
			site_id       TEXT    NOT NULL,
			policy_digest TEXT    NOT NULL,
			granted_by    TEXT    NOT NULL,
			granted_at    INTEGER NOT NULL,
			PRIMARY KEY (user_id, site_id)
		);
		CREATE INDEX IF NOT EXISTS idx_remote_browser_grants_site
			ON remote_browser_grants(site_id);
	`)
	return err
}

// UserGrants returns all persisted remote browser grants for userID.
func UserGrants(db *sql.DB, userID int64) ([]UserGrant, error) {
	if userID <= 0 {
		return nil, nil
	}
	rows, err := db.Query(
		`SELECT site_id, policy_digest FROM remote_browser_grants WHERE user_id = ? ORDER BY site_id`,
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]UserGrant, 0)
	for rows.Next() {
		var g UserGrant
		if err := rows.Scan(&g.SiteID, &g.PolicyDigest); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// UserGrantsTx returns persisted remote browser grants for userID inside an open transaction.
func UserGrantsTx(tx *sql.Tx, userID int64) ([]UserGrant, error) {
	if userID <= 0 {
		return nil, nil
	}
	rows, err := tx.Query(
		`SELECT site_id, policy_digest FROM remote_browser_grants WHERE user_id = ? ORDER BY site_id`,
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]UserGrant, 0)
	for rows.Next() {
		var g UserGrant
		if err := rows.Scan(&g.SiteID, &g.PolicyDigest); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// AllGrantsByUserID batch-loads all grants indexed by user_id (single-connection safe).
func AllGrantsByUserID(db *sql.DB) (map[int64][]UserGrant, error) {
	rows, err := db.Query(
		`SELECT user_id, site_id, policy_digest FROM remote_browser_grants ORDER BY user_id, site_id`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := make(map[int64][]UserGrant)
	for rows.Next() {
		var uid int64
		var g UserGrant
		if err := rows.Scan(&uid, &g.SiteID, &g.PolicyDigest); err != nil {
			return nil, err
		}
		res[uid] = append(res[uid], g)
	}
	return res, rows.Err()
}

// HasValidGrant reports whether userID holds at least one grant whose policy_digest matches catalog.
func HasValidGrant(db *sql.DB, userID int64, catalog *SiteCatalog) (bool, error) {
	if userID <= 0 || catalog == nil {
		return false, nil
	}
	grants, err := UserGrants(db, userID)
	if err != nil {
		return false, err
	}
	for _, g := range grants {
		site, ok := catalog.Get(g.SiteID)
		if ok && site.PolicyDigest == g.PolicyDigest {
			return true, nil
		}
	}
	return false, nil
}

// HasValidSiteGrant reports whether userID holds a valid current-digest grant for siteID.
func HasValidSiteGrant(db *sql.DB, userID int64, siteID string, catalog *SiteCatalog) (bool, error) {
	if userID <= 0 || catalog == nil {
		return false, nil
	}
	site, ok := catalog.Get(siteID)
	if !ok {
		return false, nil
	}
	var digest string
	err := db.QueryRow(
		`SELECT policy_digest FROM remote_browser_grants WHERE user_id = ? AND site_id = ?`,
		userID, siteID,
	).Scan(&digest)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return digest == site.PolicyDigest, nil
}

// SetUserGrantsTx validates all grants against catalog (rejecting unknown siteId, duplicates,
// and stale policyDigest) and atomically replaces remote_browser_grants for userID inside tx (§5.3).
func SetUserGrantsTx(tx *sql.Tx, userID int64, grants []UserGrant, grantedBy string, catalog *SiteCatalog) error {
	if userID <= 0 {
		return errors.New("无效 user_id")
	}
	seen := make(map[string]struct{}, len(grants))
	normalized := make([]UserGrant, 0, len(grants))
	for _, g := range grants {
		siteID := strings.TrimSpace(g.SiteID)
		digest := strings.TrimSpace(g.PolicyDigest)
		if siteID == "" || digest == "" {
			return fmt.Errorf("%w: 缺少 siteId 或 policyDigest", ErrInvalidGrant)
		}
		if _, dup := seen[siteID]; dup {
			return fmt.Errorf("%w: 重复站点 %q", ErrInvalidGrant, siteID)
		}
		seen[siteID] = struct{}{}
		if catalog == nil {
			return fmt.Errorf("%w: 远程浏览器站点目录未加载", ErrInvalidGrant)
		}
		site, ok := catalog.Get(siteID)
		if !ok {
			return fmt.Errorf("%w: 未知站点 %q", ErrInvalidGrant, siteID)
		}
		if site.PolicyDigest != digest {
			return fmt.Errorf("%w: 站点 %q 策略摘要已过期，请刷新后重新审阅授权", ErrInvalidGrant, siteID)
		}
		normalized = append(normalized, UserGrant{SiteID: siteID, PolicyDigest: digest})
	}

	if _, err := tx.Exec(`DELETE FROM remote_browser_grants WHERE user_id = ?`, userID); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	for _, g := range normalized {
		if _, err := tx.Exec(
			`INSERT INTO remote_browser_grants (user_id, site_id, policy_digest, granted_by, granted_at)
			 VALUES (?, ?, ?, ?, ?)`,
			userID, g.SiteID, g.PolicyDigest, grantedBy, now,
		); err != nil {
			return err
		}
	}
	return nil
}

// DeleteUserGrantsTx removes all remote browser grants for userID inside tx (§5.3).
func DeleteUserGrantsTx(tx *sql.Tx, userID int64) error {
	if userID <= 0 {
		return nil
	}
	_, err := tx.Exec(`DELETE FROM remote_browser_grants WHERE user_id = ?`, userID)
	return err
}

// AuditEntry carries strictly non-sensitive audit fields for §6.3.
// Forbidden: cookies, real session IDs, full URLs, query strings, titles, keystrokes, clipboard, file contents.
type AuditEntry struct {
	User    string
	Action  string
	SiteID  string
	Result  string
	TraceID string
}

type sqlExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// WriteAudit inserts a collision-safe audit record into the existing entities(kind='audit') table (§6.3).
// Uses insert-only semantics with a random unique ID and bounded retry so concurrent writes never overwrite.
func WriteAudit(db *sql.DB, entry AuditEntry) error {
	if db == nil {
		return errors.New("audit db is nil")
	}
	return writeAuditExec(db, entry)
}

// WriteAuditTx inserts an audit record inside an existing transaction (never acquires a second DB connection).
func WriteAuditTx(tx *sql.Tx, entry AuditEntry) error {
	if tx == nil {
		return errors.New("audit tx is nil")
	}
	return writeAuditExec(tx, entry)
}

func writeAuditExec(execer sqlExecer, entry AuditEntry) error {
	traceID := strings.TrimSpace(entry.TraceID)
	if traceID == "" {
		traceID = NewTraceID()
	}
	now := time.Now().UnixMilli()
	const maxAttempts = 5
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		id := "rb_" + randomHex(12)
		rec := map[string]any{
			"id":      id,
			"time":    now,
			"user":    entry.User,
			"action":  entry.Action,
			"target":  entry.SiteID,
			"result":  entry.Result,
			"traceId": traceID,
			"ip":      "",
			"source":  "remote-browser",
		}
		body, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		_, err = execer.Exec(
			`INSERT INTO entities (kind, id, data) VALUES ('audit', ?, ?)`,
			id, string(body),
		)
		if err == nil {
			return nil
		}
		lastErr = err
		if !strings.Contains(strings.ToLower(err.Error()), "unique") {
			return err
		}
	}
	return fmt.Errorf("写入远程浏览器审计失败（重试耗尽）: %w", lastErr)
}

// NewTraceID returns an opaque random correlation ID for audit logging (§6.3).
func NewTraceID() string {
	return "tr_" + randomHex(8)
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b)
}
