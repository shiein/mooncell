package consoleapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"modernc.org/sqlite"
	"mooncell/console/internal/etl"
)

func (a *api) backupBeforeSelfUpdate(ctx context.Context) (path string, err error) {
	cfg := a.upgradeConfig
	if cfg == nil {
		return "", errors.New("缺少升级备份配置")
	}
	var databaseFile string
	if err := a.store.db.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&databaseFile); err != nil {
		return "", fmt.Errorf("读取 SQLite 文件位置: %w", err)
	}
	base, err := filepath.Abs(filepath.Join(filepath.Dir(databaseFile), "upgrade-backups"))
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(base, "pre-upgrade-"+time.Now().UTC().Format("20060102T150405Z")+"-")
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(dir))
		}
	}()
	key := etl.KeyFilePath(cfg.Database.Path, cfg.ETL.KeyFile)
	if err := copyFile(key, filepath.Join(dir, "mooncell-etl.key"), 0o600); err != nil &&
		(!errors.Is(err, os.ErrNotExist) || cfg.ETL.Enabled || cfg.ETL.KeyFile != "") {
		return "", fmt.Errorf("备份 ETL 密钥: %w", err)
	}
	if err := copyFile("config.toml", filepath.Join(dir, "config.toml"), 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("备份 Console 配置: %w", err)
	}
	dest := filepath.Join(dir, "mooncell.db")
	conn, err := a.store.db.Conn(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if err := conn.Raw(func(driverConn any) (backupErr error) {
		source, ok := driverConn.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		})
		if !ok {
			return errors.New("SQLite 驱动不支持在线快照")
		}
		backup, err := source.NewBackup(dest)
		if err != nil {
			return err
		}
		defer func() { backupErr = errors.Join(backupErr, backup.Finish()) }()
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			more, err := backup.Step(256)
			if err != nil || !more {
				return err
			}
		}
	}); err != nil {
		return "", fmt.Errorf("备份 SQLite: %w", err)
	}
	if err := os.Chmod(dest, 0o600); err != nil {
		return "", err
	}
	return dir, nil
}
