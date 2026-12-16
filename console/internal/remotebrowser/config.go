package remotebrowser

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"mooncell/console/internal/browserproto"
)

// Config corresponds to the optional [remote_browser] section in console/config.toml (§5.1).
type Config struct {
	Enabled               bool     `toml:"enabled"`
	PublicOrigin          string   `toml:"public_origin"`
	TrustedProxies        []string `toml:"trusted_proxies"`
	SitesFile             string   `toml:"sites_file"`
	MaxSessionsTotal      int      `toml:"max_sessions_total"`
	MaxSessionsPerUser    int      `toml:"max_sessions_per_user"`
	MaxTabs               int      `toml:"max_tabs"`
	StartupTimeoutSeconds int      `toml:"startup_timeout_seconds"`
	IdleTimeoutMinutes    int      `toml:"idle_timeout_minutes"`
	ReconnectSeconds      int      `toml:"reconnect_seconds"`
}

// DefaultConfig returns the conservative pilot defaults specified in §5.1.
func DefaultConfig() Config {
	return Config{
		Enabled:               false,
		SitesFile:             "/etc/mooncell-browser/sites.toml",
		MaxSessionsTotal:      1,
		MaxSessionsPerUser:    1,
		MaxTabs:               3,
		StartupTimeoutSeconds: 15,
		IdleTimeoutMinutes:    15,
		ReconnectSeconds:      30,
	}
}

// SitesFile is the read-only operations-managed site policy file (§5.1).
type SitesFile struct {
	Sites []SitePolicy `toml:"sites"`
}

// SitePolicy defines one authorized business application scope in sites.toml (§5.1).
type SitePolicy struct {
	ID                string   `toml:"id"`
	Name              string   `toml:"name"`
	HomeURL           string   `toml:"home_url"`
	NavigationOrigins []string `toml:"navigation_origins"`
	ResourceOrigins   []string `toml:"resource_origins"`
	Socket            string   `toml:"socket"`
	WorkerUser        string   `toml:"worker_user"`
	AllowUpload       bool     `toml:"allow_upload"`
	AllowDownload     bool     `toml:"allow_download"`
	AllowClipboard    bool     `toml:"allow_clipboard"`
	MaxFileMiB        int      `toml:"max_file_mib"` // Legacy digest compatibility only. No transfer size limit.
}

// CompiledSite is a validated, immutable site policy with canonical origins and SHA-256 digest.
type CompiledSite struct {
	Policy            SitePolicy
	PolicyDigest      string
	HomeURL           *url.URL
	NavigationOrigins []string
	ResourceOrigins   []string
	navOriginSet      map[string]struct{}
	resourceOriginSet map[string]struct{}
	Capabilities      browserproto.Capabilities
}

// SiteCatalog holds validated sites indexed by ID.
type SiteCatalog struct {
	sites []*CompiledSite
	byID  map[string]*CompiledSite
}

var siteIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// Validate checks Config constraints when remote_browser.enabled=true (§5.1 / §6.1).
// When disabled, paths are not required to exist.
func (c Config) Validate() error {
	if !c.Enabled {
		return nil
	}
	if _, err := NormalizeOrigin(c.PublicOrigin, false, true); err != nil {
		return fmt.Errorf("remote_browser.public_origin 无效（仅允许单个 HTTPS 来源）: %w", err)
	}
	for _, raw := range c.TrustedProxies {
		if _, err := ParseTrustedProxyPrefix(raw); err != nil {
			return fmt.Errorf("remote_browser.trusted_proxies 条目 %q 无效: %w", raw, err)
		}
	}
	if !filepath.IsAbs(strings.TrimSpace(c.SitesFile)) {
		return errors.New("remote_browser.sites_file 必须是绝对路径")
	}
	if c.MaxSessionsTotal < 1 || c.MaxSessionsTotal > 64 {
		return fmt.Errorf("remote_browser.max_sessions_total 越界: %d", c.MaxSessionsTotal)
	}
	if c.MaxSessionsPerUser < 1 || c.MaxSessionsPerUser > c.MaxSessionsTotal {
		return fmt.Errorf("remote_browser.max_sessions_per_user 无效: %d", c.MaxSessionsPerUser)
	}
	if c.MaxTabs < 1 || c.MaxTabs > 16 {
		return fmt.Errorf("remote_browser.max_tabs 越界: %d", c.MaxTabs)
	}
	if c.StartupTimeoutSeconds < 3 || c.StartupTimeoutSeconds > 120 {
		return fmt.Errorf("remote_browser.startup_timeout_seconds 越界: %d", c.StartupTimeoutSeconds)
	}
	if c.IdleTimeoutMinutes < 1 || c.IdleTimeoutMinutes > 180 {
		return fmt.Errorf("remote_browser.idle_timeout_minutes 越界: %d", c.IdleTimeoutMinutes)
	}
	if c.ReconnectSeconds < 5 || c.ReconnectSeconds > 300 {
		return fmt.Errorf("remote_browser.reconnect_seconds 越界: %d", c.ReconnectSeconds)
	}
	return nil
}

// ParseTrustedProxyPrefix parses a single IP or CIDR prefix for trusted_proxies.
func ParseTrustedProxyPrefix(raw string) (netip.Prefix, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return netip.Prefix{}, errors.New("空地址")
	}
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return netip.Prefix{}, err
		}
		if p.Bits() == 0 {
			return netip.Prefix{}, errors.New("禁止 0.0.0.0/0 或 ::/0 通配代理网段")
		}
		return p.Masked(), nil
	}
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	return netip.PrefixFrom(addr.Unmap(), addr.Unmap().BitLen()), nil
}

// LoadSitesFile reads and validates sites.toml from an absolute path.
func LoadSitesFile(path string) (*SiteCatalog, error) {
	if !filepath.IsAbs(strings.TrimSpace(path)) {
		return nil, errors.New("sites_file 必须是绝对路径")
	}
	var sf SitesFile
	md, err := toml.DecodeFile(path, &sf)
	if err != nil {
		return nil, fmt.Errorf("解析 sites.toml 失败: %w", err)
	}
	if undec := md.Undecoded(); len(undec) > 0 {
		return nil, fmt.Errorf("sites.toml 含未知字段: %v", undec)
	}
	return CompileSites(sf.Sites)
}

// CompileSites validates and compiles a slice of SitePolicy into an immutable SiteCatalog.
func CompileSites(policies []SitePolicy) (*SiteCatalog, error) {
	cat := &SiteCatalog{
		sites: make([]*CompiledSite, 0, len(policies)),
		byID:  make(map[string]*CompiledSite, len(policies)),
	}
	for i, raw := range policies {
		compiled, err := CompileSite(raw)
		if err != nil {
			return nil, fmt.Errorf("sites[%d] (%q): %w", i, raw.ID, err)
		}
		if _, dup := cat.byID[compiled.Policy.ID]; dup {
			return nil, fmt.Errorf("重复站点 ID: %q", compiled.Policy.ID)
		}
		cat.sites = append(cat.sites, compiled)
		cat.byID[compiled.Policy.ID] = compiled
	}
	return cat, nil
}

// CompileSite validates a single SitePolicy and calculates its canonical PolicyDigest.
func CompileSite(p SitePolicy) (*CompiledSite, error) {
	p.ID = strings.TrimSpace(p.ID)
	p.Name = strings.TrimSpace(p.Name)
	p.HomeURL = strings.TrimSpace(p.HomeURL)
	p.Socket = strings.TrimSpace(p.Socket)
	p.WorkerUser = strings.TrimSpace(p.WorkerUser)

	if !siteIDPattern.MatchString(p.ID) {
		return nil, fmt.Errorf("非法站点 ID %q（需匹配 ^[a-z0-9][a-z0-9_-]{0,63}$）", p.ID)
	}
	if p.Name == "" {
		return nil, errors.New("站点名称不能为空")
	}
	if !filepath.IsAbs(p.Socket) {
		return nil, errors.New("socket 必须是绝对路径")
	}
	if p.WorkerUser == "" {
		return nil, errors.New("worker_user 不能为空")
	}
	if strings.EqualFold(p.WorkerUser, "root") || p.WorkerUser == "0" {
		return nil, errors.New("worker_user 禁止使用 root")
	}
	// Preserve the old digest on sites without transfers. File-enabled
	// sites require a fresh grant for the new, unrestricted size policy.
	if p.AllowUpload || p.AllowDownload {
		p.MaxFileMiB = 0
	} else if p.MaxFileMiB == 0 {
		p.MaxFileMiB = 20
	}
	if len(p.NavigationOrigins) == 0 {
		return nil, errors.New("navigation_origins 至少需要一个允许来源")
	}

	navSet := make(map[string]struct{}, len(p.NavigationOrigins))
	navList := make([]string, 0, len(p.NavigationOrigins))
	for _, raw := range p.NavigationOrigins {
		norm, err := NormalizeOrigin(raw, false, false)
		if err != nil {
			return nil, fmt.Errorf("navigation_origins 条目 %q 无效: %w", raw, err)
		}
		if _, seen := navSet[norm]; !seen {
			navSet[norm] = struct{}{}
			navList = append(navList, norm)
		}
	}
	sort.Strings(navList)

	resSet := make(map[string]struct{}, len(p.ResourceOrigins))
	resList := make([]string, 0, len(p.ResourceOrigins))
	for _, raw := range p.ResourceOrigins {
		norm, err := NormalizeOrigin(raw, true, false)
		if err != nil {
			return nil, fmt.Errorf("resource_origins 条目 %q 无效: %w", raw, err)
		}
		if _, seen := resSet[norm]; !seen {
			resSet[norm] = struct{}{}
			resList = append(resList, norm)
		}
	}
	sort.Strings(resList)

	homeParsed, err := parseStrictHTTPURL(p.HomeURL)
	if err != nil {
		return nil, fmt.Errorf("home_url 无效: %w", err)
	}
	homeOrigin, err := URLOrigin(homeParsed)
	if err != nil {
		return nil, fmt.Errorf("home_url 来源无效: %w", err)
	}
	if _, ok := navSet[homeOrigin]; !ok {
		return nil, fmt.Errorf("home_url 来源 %q 不在 navigation_origins 中", homeOrigin)
	}

	// Canonicalize HomeURL string for digest calculation (preserve path/query, strip default port).
	canonHome := *homeParsed
	canonHome.Scheme = strings.ToLower(canonHome.Scheme)
	canonHost := normalizeCanonicalHost(canonHome.Hostname())
	canonHome.Host = canonicalHostPort(canonHost, effectivePort(canonHome.Scheme, canonHome.Port()), canonHome.Scheme)
	if canonHome.Path == "" {
		canonHome.Path = "/"
	}

	caps := browserproto.Capabilities{
		AllowUpload:    p.AllowUpload,
		AllowDownload:  p.AllowDownload,
		AllowClipboard: p.AllowClipboard,
	}

	// PolicyDigest intentionally EXCLUDES p.Name so display-name tweaks do not invalidate grants (§5.1).
	digestInput := struct {
		ID                string   `json:"id"`
		HomeURL           string   `json:"homeUrl"`
		NavigationOrigins []string `json:"navigationOrigins"`
		ResourceOrigins   []string `json:"resourceOrigins"`
		AllowUpload       bool     `json:"allowUpload"`
		AllowDownload     bool     `json:"allowDownload"`
		AllowClipboard    bool     `json:"allowClipboard"`
		MaxFileMiB        int      `json:"maxFileMiB"`
	}{
		ID:                p.ID,
		HomeURL:           canonHome.String(),
		NavigationOrigins: navList,
		ResourceOrigins:   resList,
		AllowUpload:       p.AllowUpload,
		AllowDownload:     p.AllowDownload,
		AllowClipboard:    p.AllowClipboard,
		MaxFileMiB:        p.MaxFileMiB,
	}
	digestBytes, err := json.Marshal(digestInput)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(digestBytes)

	return &CompiledSite{
		Policy:            p,
		PolicyDigest:      "sha256:" + hex.EncodeToString(sum[:]),
		HomeURL:           &canonHome,
		NavigationOrigins: navList,
		ResourceOrigins:   resList,
		navOriginSet:      navSet,
		resourceOriginSet: resSet,
		Capabilities:      caps,
	}, nil
}

// List returns all compiled sites in definition order.
func (c *SiteCatalog) List() []*CompiledSite {
	if c == nil {
		return nil
	}
	out := make([]*CompiledSite, len(c.sites))
	copy(out, c.sites)
	return out
}

// Get looks up a site by ID.
func (c *SiteCatalog) Get(id string) (*CompiledSite, bool) {
	if c == nil {
		return nil, false
	}
	s, ok := c.byID[id]
	return s, ok
}

// AllowsNavigationOrigin reports whether origin is permitted for top-level navigation.
func (s *CompiledSite) AllowsNavigationOrigin(origin string) bool {
	if s == nil {
		return false
	}
	_, ok := s.navOriginSet[origin]
	return ok
}

// AllowsResourceOrigin reports whether origin is permitted for subresources / XHR / WS.
// Navigation origins implicitly allow their own subresources; resource-only origins cannot be navigated top-level.
func (s *CompiledSite) AllowsResourceOrigin(origin string) bool {
	if s == nil {
		return false
	}
	if _, ok := s.navOriginSet[origin]; ok {
		return true
	}
	_, ok := s.resourceOriginSet[origin]
	return ok
}

// ValidateNavigationTarget resolves raw (full URL or in-site path relative to HomeURL)
// and enforces §5.2 navigation origin boundaries.
// Returns the full resolved URL, the sanitized display URL (origin + path only), and whether it is plain HTTP.
func (s *CompiledSite) ValidateNavigationTarget(raw string) (fullURL, displayURL string, isPlainHTTP bool, err error) {
	if s == nil {
		return "", "", false, errors.New("站点不存在")
	}
	input := strings.TrimSpace(raw)
	if input == "" {
		return "", "", false, errors.New("目标地址不能为空")
	}
	var u *url.URL
	if strings.HasPrefix(input, "/") && !strings.HasPrefix(input, "//") {
		rel, perr := url.Parse(input)
		if perr != nil {
			return "", "", false, fmt.Errorf("站内路径无效: %w", perr)
		}
		u = s.HomeURL.ResolveReference(rel)
	} else {
		var perr error
		u, perr = parseStrictHTTPURL(input)
		if perr != nil {
			return "", "", false, perr
		}
	}
	origin, err := URLOrigin(u)
	if err != nil {
		return "", "", false, err
	}
	if !s.AllowsNavigationOrigin(origin) {
		return "", "", false, fmt.Errorf("目标来源 %q 不在站点允许导航范围内", origin)
	}
	return u.String(), SanitizeDisplayURL(u), strings.EqualFold(u.Scheme, "http"), nil
}

// SanitizeDisplayURL returns origin + path, stripping credentials, query string, and fragment (§7.1).
func SanitizeDisplayURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	origin, err := URLOrigin(u)
	if err != nil {
		return ""
	}
	p := u.EscapedPath()
	if p == "" {
		p = "/"
	}
	// The display address is UI metadata, not a replayable navigation URL. Bound it so
	// a malicious long path cannot inflate control events beyond the §7.2 message budget.
	const maxDisplayPathBytes = 1024
	if len(p) > maxDisplayPathBytes {
		p = p[:maxDisplayPathBytes] + "…"
	}
	return origin + p
}

// NormalizeOrigin validates and canonicalizes an origin string into scheme://host[:port].
// Rejects userinfo, paths, queries, fragments, wildcards, and ambiguous hosts (§5.2 / §6.1).
func NormalizeOrigin(raw string, allowWS bool, httpsOnly bool) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("来源为空")
	}
	if strings.ContainsAny(s, "* \t\r\n?#") {
		return "", errors.New("来源不允许通配符、查询、片段或空白字符")
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", err
	}
	if u.User != nil {
		return "", errors.New("来源不允许包含用户信息")
	}
	if u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New("来源不允许包含路径、查询参数或片段")
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https":
	case "http":
		if httpsOnly {
			return "", errors.New("必须使用 https 来源")
		}
	case "wss", "ws":
		if !allowWS || httpsOnly {
			return "", fmt.Errorf("不支持的协议 %q", scheme)
		}
	default:
		return "", fmt.Errorf("不支持的协议 %q", scheme)
	}
	return URLOrigin(u)
}

// ParseStrictHTTPURL validates one absolute HTTP(S) URL without credentials or ambiguous
// control/whitespace characters. It is exported only for the trusted local worker's Fetch guard.
func ParseStrictHTTPURL(raw string) (*url.URL, error) {
	return parseStrictHTTPURL(raw)
}

// ParseStrictWebSocketURL validates one absolute WS(S) URL without credentials or ambiguous
// control/whitespace characters. It is exported only for the trusted local worker's Fetch guard.
func ParseStrictWebSocketURL(raw string) (*url.URL, error) {
	return parseStrictURLForSchemes(raw, map[string]bool{"ws": true, "wss": true}, "ws/wss")
}

func parseStrictHTTPURL(raw string) (*url.URL, error) {
	return parseStrictURLForSchemes(raw, map[string]bool{"http": true, "https": true}, "http/https")
}

func parseStrictURLForSchemes(raw string, allowed map[string]bool, label string) (*url.URL, error) {
	if strings.ContainsAny(raw, " \t\r\n\x00") {
		return nil, errors.New("URL 含非法空白或控制字符")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	scheme := strings.ToLower(u.Scheme)
	if !allowed[scheme] {
		return nil, fmt.Errorf("仅允许 %s 协议，拒绝 %q", label, u.Scheme)
	}
	if u.User != nil {
		return nil, errors.New("URL 不允许包含用户名或密码")
	}
	if u.Host == "" || u.Hostname() == "" {
		return nil, errors.New("URL 缺少主机名")
	}
	if _, err := URLOrigin(u); err != nil {
		return nil, err
	}
	return u, nil
}

// URLOrigin extracts the canonical origin (scheme://host[:non-default-port]) from a parsed URL.
func URLOrigin(u *url.URL) (string, error) {
	if u == nil {
		return "", errors.New("空 URL")
	}
	if u.User != nil {
		return "", errors.New("不允许带用户信息")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" && scheme != "ws" && scheme != "wss" {
		return "", fmt.Errorf("非法协议 %q", u.Scheme)
	}
	host := normalizeCanonicalHost(u.Hostname())
	if host == "" || strings.ContainsAny(host, "*\\/@ ") {
		return "", fmt.Errorf("非法主机名 %q", u.Host)
	}
	port := u.Port()
	if port != "" && !validStrictPort(port) {
		return "", fmt.Errorf("非法端口 %q", port)
	}
	effPort := effectivePort(scheme, port)
	return scheme + "://" + canonicalHostPort(host, effPort, scheme), nil
}

func normalizeCanonicalHost(raw string) string {
	host := strings.ToLower(strings.TrimSpace(raw))
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().String()
	}
	return host
}

func validStrictPort(port string) bool {
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535 && strconv.Itoa(n) == port
}

func effectivePort(scheme, port string) string {
	if port != "" {
		return port
	}
	switch scheme {
	case "https", "wss":
		return "443"
	default:
		return "80"
	}
}

func canonicalHostPort(host, effPort, scheme string) string {
	formattedHost := host
	if strings.Contains(host, ":") {
		formattedHost = "[" + host + "]"
	}
	isDefault := (effPort == "443" && (scheme == "https" || scheme == "wss")) ||
		(effPort == "80" && (scheme == "http" || scheme == "ws"))
	if isDefault {
		return formattedHost
	}
	return formattedHost + ":" + effPort
}
