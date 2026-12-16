package browserworker

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"

	"mooncell/console/internal/remotebrowser"
)

// WorkerConfig corresponds to the standalone worker.toml (§5.1).
// Worker is strictly forbidden from reading Console's config.toml, DB, or keys.
type WorkerConfig struct {
	SiteID      string `toml:"site_id"`
	ConsoleUser string `toml:"console_user"`
	SitesFile   string `toml:"sites_file"`
	BrowserBin  string `toml:"browser_bin"`
	WorkDir     string `toml:"work_dir"`
}

// LoadedConfig pairs validated WorkerConfig with its matched CompiledSite from sites.toml.
type LoadedConfig struct {
	Worker WorkerConfig
	Site   *remotebrowser.CompiledSite
}

// LoadWorkerConfig reads and validates worker.toml and binds the matching site from sites.toml.
func LoadWorkerConfig(path string) (*LoadedConfig, error) {
	var cfg WorkerConfig
	md, err := toml.DecodeFile(path, &cfg)
	if err != nil {
		return nil, fmt.Errorf("解析 worker.toml 失败: %w", err)
	}
	if undec := md.Undecoded(); len(undec) > 0 {
		return nil, fmt.Errorf("worker.toml 含未知字段: %v", undec)
	}
	for _, v := range []*string{&cfg.SiteID, &cfg.ConsoleUser, &cfg.BrowserBin, &cfg.SitesFile, &cfg.WorkDir} {
		*v = strings.TrimSpace(*v)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	catalog, err := remotebrowser.LoadSitesFile(cfg.SitesFile)
	if err != nil {
		return nil, err
	}
	site, ok := catalog.Get(cfg.SiteID)
	if !ok {
		return nil, fmt.Errorf("sites.toml 中未找到 site_id=%q", cfg.SiteID)
	}
	return &LoadedConfig{Worker: cfg, Site: site}, nil
}

// Validate enforces absolute paths and non-empty mandatory fields on WorkerConfig.
func (c WorkerConfig) Validate() error {
	if strings.TrimSpace(c.SiteID) == "" {
		return errors.New("worker.site_id 不能为空")
	}
	if strings.TrimSpace(c.ConsoleUser) == "" {
		return errors.New("worker.console_user 不能为空")
	}
	if !filepath.IsAbs(strings.TrimSpace(c.SitesFile)) {
		return errors.New("worker.sites_file 必须是绝对路径")
	}
	if !filepath.IsAbs(strings.TrimSpace(c.BrowserBin)) {
		return errors.New("worker.browser_bin 必须是绝对路径")
	}
	if !filepath.IsAbs(strings.TrimSpace(c.WorkDir)) {
		return errors.New("worker.work_dir 必须是绝对路径")
	}
	return nil
}
