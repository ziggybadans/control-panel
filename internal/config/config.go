// Package config loads and validates the panel configuration file.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Listen  string `yaml:"listen"`
	DataDir string `yaml:"data_dir"`

	// TrustedProxies lists reverse-proxy addresses (IPs or CIDRs). Requests
	// arriving from one use the rightmost non-trusted X-Forwarded-For hop as
	// the client address (login rate limiting, audit log). Empty = the panel
	// is reached directly and X-Forwarded-For is ignored.
	TrustedProxies []string `yaml:"trusted_proxies"`

	Auth        Auth        `yaml:"auth"`
	TLS         TLS         `yaml:"tls"`
	Metrics     Metrics     `yaml:"metrics"`
	Storage     Storage     `yaml:"storage"`
	Services    Services    `yaml:"services"`
	Plex        Plex        `yaml:"plex"`
	Apps        []App       `yaml:"apps"`
	QBittorrent QBittorrent `yaml:"qbittorrent"`
	Minecraft   Minecraft   `yaml:"minecraft"`
	Power       Power       `yaml:"power"`
	Update      Update      `yaml:"update"`
	Fans        Fans        `yaml:"fans"`
	Files       Files       `yaml:"files"`
	Terminal    Terminal    `yaml:"terminal"`
	Organise    Organise    `yaml:"organise"`
}

// Organise configures the Organise page: reviewed reorganisation plans run
// against these roots (see internal/organise). Empty disables the page.
type Organise struct {
	Roots []OrganiseRoot `yaml:"roots"`
}

type OrganiseRoot struct {
	// Name identifies the root; plans name the root they're for.
	Name string `yaml:"name"`
	// Path is the pool mount (e.g. /media/pool).
	Path string `yaml:"path"`
	// Branches optionally pins the mergerfs branch list. Empty = read it
	// from mergerfs; when set it must match exactly or nothing runs.
	Branches []string `yaml:"branches"`
	// Protect lists trees (relative to path) that nothing may move out of,
	// into, or above: app-owned folders such as Plex.
	Protect []string `yaml:"protect"`
	// Pin lists folders that must stay where they are (share roots, for
	// example); their contents may still move.
	Pin []string `yaml:"pin"`
	// Duplicates is the folder (relative to path) that gathered duplicates
	// go into. Nothing else may move into or out of it, and a duplicate's
	// keeper is never inside it. Empty = no gathering on this root.
	Duplicates string `yaml:"duplicates"`
	// Transient lists trees whose contents can vanish on their own, such
	// as download folders an app cleans up. Never accepted as keepers.
	Transient []string `yaml:"transient"`
}

// Terminal configures the opt-in web terminal — the one deliberate
// exception to the allowlist-exec rule, so it is off by default and heavily
// fenced (see internal/term).
type Terminal struct {
	// Enabled turns the Terminal page on. Off by default.
	Enabled bool `yaml:"enabled"`
	// RunAs is the system user shells run as. Required when the panel runs
	// as root (unless AllowRoot); create a user for it, e.g.:
	//   useradd --system --create-home --shell /bin/bash panel-shell
	RunAs string `yaml:"run_as"`
	// AllowRoot permits root shells when the panel itself runs as root.
	// Strongly discouraged.
	AllowRoot bool `yaml:"allow_root"`
	// Shell overrides the launched shell (default /bin/bash).
	Shell string `yaml:"shell"`
	// IdleTimeoutMin closes sessions with no input after this many minutes
	// (default 15).
	IdleTimeoutMin int `yaml:"idle_timeout_min"`
	// MaxSessions caps concurrent sessions (default 2, max 8).
	MaxSessions int `yaml:"max_sessions"`
}

// Files configures the general file manager.
type Files struct {
	// Roots lists the directory trees the panel may browse and manage.
	// Empty disables the Files page. Every operation is confined to its
	// root (no "..", symlinks may not escape).
	Roots []FilesRoot `yaml:"roots"`
}

type FilesRoot struct {
	// Name identifies the root in the UI and API (e.g. "pool").
	Name string `yaml:"name"`
	// Path is the absolute directory the root exposes.
	Path string `yaml:"path"`
	// ReadOnly hides all mutating operations (upload, rename, delete…).
	ReadOnly bool `yaml:"read_only"`
}

type Fans struct {
	// Control enables writing fan PWM (manual duty / curves). Monitoring is
	// always available. Fans stay under firmware control until a curve or
	// manual duty is explicitly applied in the UI.
	Control *bool `yaml:"control"`
	// IntervalMS is the control-loop period (default 2000, min 500).
	IntervalMS int `yaml:"interval_ms"`
}

// App is one media-stack integration (Radarr, Sonarr, Overseerr, …).
type App struct {
	// Name shown in the UI (defaults to the capitalized type).
	Name string `yaml:"name"`
	// Type selects the API dialect: radarr | sonarr | lidarr | readarr |
	// whisparr | prowlarr | overseerr | jellyseerr.
	Type   string `yaml:"type"`
	URL    string `yaml:"url"`
	APIKey string `yaml:"api_key"`
}

type Auth struct {
	// Mode is "password" (default) or "none". "none" disables authentication
	// entirely and must only be used on trusted networks or behind another
	// authenticating proxy.
	Mode         string `yaml:"mode"`
	PasswordHash string `yaml:"password_hash"`
	SessionHours int    `yaml:"session_hours"`
	// AllowRemoteNone permits mode "none" on a non-loopback listen address.
	// Without it the panel refuses to start in that combination: an
	// unauthenticated panel reachable from the network is one DNS-rebinding
	// page-load away from being driven by any website a LAN device visits.
	AllowRemoteNone bool `yaml:"allow_remote_none"`
}

type TLS struct {
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
}

type Metrics struct {
	IntervalMS int `yaml:"interval_ms"` // sample period while clients are connected
	History    int `yaml:"history"`     // number of samples kept for charts
}

type Storage struct {
	// Pools lists mergerfs mount points. Empty means auto-detect from
	// /proc/mounts (any fuse.mergerfs mount).
	Pools []string `yaml:"pools"`
	// Smart enables SMART polling via smartctl (if installed).
	Smart bool `yaml:"smart"`
	// ExcludeMounts hides mounts from the panel (in addition to pseudo
	// filesystems, which are always hidden).
	ExcludeMounts []string `yaml:"exclude_mounts"`
	Snapraid      Snapraid `yaml:"snapraid"`
}

type Snapraid struct {
	// Config is the path to snapraid.conf. Empty disables the integration.
	Config string `yaml:"config"`
	// Binary overrides the snapraid executable path (default: from $PATH).
	Binary string `yaml:"binary"`
}

type Services struct {
	// Units is the allowlist of systemd units shown in — and controllable
	// from — the panel. Anything not listed here cannot be touched.
	Units []string `yaml:"units"`
	// AllowActions globally enables start/stop/restart. When false the
	// services page is read-only.
	AllowActions bool `yaml:"allow_actions"`
}

type Plex struct {
	URL   string `yaml:"url"`
	Token string `yaml:"token"`
}

// QBittorrent configures the download-client integration. An empty URL
// disables the qBittorrent page.
type QBittorrent struct {
	URL string `yaml:"url"`
	// Username/Password authenticate against the WebUI. Leave the username
	// empty when the instance exempts the panel's address from
	// authentication ("Bypass authentication for clients on localhost").
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	// AllowActions enables pause/resume/delete/priority and the global
	// speed limits. When false the page is read-only. Default true.
	AllowActions *bool `yaml:"allow_actions"`
}

type Minecraft struct {
	// Root directory containing one subdirectory per server.
	Root string `yaml:"root"`
	// Java is the default java executable (overridable per server).
	Java string `yaml:"java"`
	// BackupDir stores server backups (default: <root>/.backups).
	BackupDir string `yaml:"backup_dir"`
	// RunAs launches server processes as this system user instead of the
	// panel's own (root) account. Strongly recommended: mods and plugins are
	// third-party code. Server directories are chowned to this user on start.
	RunAs string `yaml:"run_as"`
	// RunAsUID/RunAsGID are resolved from RunAs at startup (not config keys).
	RunAsUID int `yaml:"-"`
	RunAsGID int `yaml:"-"`
	// Resume restarts servers that were running when the panel stopped.
	Resume  *bool               `yaml:"resume"`
	Servers map[string]MCServer `yaml:"servers"`
}

type MCServer struct {
	// Mem is the JVM heap, e.g. "4G" (sets -Xms and -Xmx).
	Mem  string `yaml:"mem"`
	Java string `yaml:"java"`
	// Jar overrides jar auto-detection.
	Jar string `yaml:"jar"`
	// JVMArgs are appended verbatim to the java command line.
	JVMArgs []string `yaml:"jvm_args"`
	// Aikar enables the standard Aikar GC flags.
	Aikar bool `yaml:"aikar"`
	// AutoStart launches the server when the panel starts.
	AutoStart bool `yaml:"autostart"`
	// AutoRestart relaunches the server after a crash (max 3 in 10 minutes).
	AutoRestart bool `yaml:"auto_restart"`
}

type Power struct {
	// Allow enables the reboot/shutdown endpoints. Off by default.
	Allow bool `yaml:"allow"`
}

type Update struct {
	// Repo pins the GitHub "owner/name" repository the panel updates itself
	// from. Only this repo's releases are ever fetched. Empty disables the
	// in-panel updater.
	Repo string `yaml:"repo"`
	// Token authenticates release requests when the repo is private
	// (fine-grained PAT with contents: read-only). Public repos need none.
	Token string `yaml:"token"`
}

// Default returns the built-in configuration.
func Default() Config {
	return Config{
		Listen:  "0.0.0.0:9090",
		DataDir: "/var/lib/control-panel",
		Auth: Auth{
			Mode:         "password",
			SessionHours: 24 * 7,
		},
		Metrics: Metrics{
			IntervalMS: 1000,
			History:    600,
		},
		Storage: Storage{Smart: true},
		Services: Services{
			AllowActions: true,
		},
		Plex: Plex{URL: "http://127.0.0.1:32400"},
		Minecraft: Minecraft{
			Root: "/srv/minecraft",
			Java: "java",
		},
	}
}

// Load reads path (if non-empty) over the defaults and validates the result.
func Load(path string) (Config, error) {
	cfg := Default()
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return cfg, fmt.Errorf("read config: %w", err)
		}
		dec := yaml.NewDecoder(bytes.NewReader(b))
		dec.KnownFields(true)
		if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
			return cfg, fmt.Errorf("parse %s: %w", path, err)
		}
	}
	if err := cfg.validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func (c *Config) validate() error {
	switch c.Auth.Mode {
	case "", "password":
		c.Auth.Mode = "password"
	case "none":
		if !c.ListenIsLoopback() && !c.Auth.AllowRemoteNone {
			return fmt.Errorf("auth.mode \"none\" with a non-loopback listen (%q) exposes the panel "+
				"to the whole network without a password.\n"+
				"Either bind to loopback (listen: \"127.0.0.1:9090\"), use auth.mode: password,\n"+
				"or set auth.allow_remote_none: true if you accept the risk", c.Listen)
		}
	default:
		return fmt.Errorf("auth.mode must be \"password\" or \"none\", got %q", c.Auth.Mode)
	}
	for _, p := range c.TrustedProxies {
		if _, err := parseIPOrCIDR(p); err != nil {
			return fmt.Errorf("trusted_proxies: %w", err)
		}
	}
	if c.Auth.SessionHours <= 0 {
		c.Auth.SessionHours = 24 * 7
	}
	if c.Metrics.IntervalMS < 250 {
		c.Metrics.IntervalMS = 250
	}
	if c.Metrics.History < 60 {
		c.Metrics.History = 60
	}
	if c.Metrics.History > 3600 {
		c.Metrics.History = 3600
	}
	if (c.TLS.Cert == "") != (c.TLS.Key == "") {
		return fmt.Errorf("tls.cert and tls.key must be set together")
	}
	if c.Minecraft.BackupDir == "" {
		c.Minecraft.BackupDir = c.Minecraft.Root + "/.backups"
	}
	if c.Minecraft.Java == "" {
		c.Minecraft.Java = "java"
	}
	if c.Fans.IntervalMS == 0 {
		c.Fans.IntervalMS = 2000
	}
	if c.Fans.IntervalMS < 500 {
		c.Fans.IntervalMS = 500
	}
	if c.Terminal.IdleTimeoutMin <= 0 {
		c.Terminal.IdleTimeoutMin = 15
	}
	if c.Terminal.MaxSessions <= 0 {
		c.Terminal.MaxSessions = 2
	}
	if c.Terminal.MaxSessions > 8 {
		c.Terminal.MaxSessions = 8
	}
	seenRoots := map[string]bool{}
	for i, root := range c.Files.Roots {
		if root.Name == "" {
			return fmt.Errorf("files.roots[%d]: name is required", i)
		}
		if strings.ContainsAny(root.Name, "/\\") || root.Name == "." || root.Name == ".." {
			return fmt.Errorf("files.roots[%d]: invalid name %q", i, root.Name)
		}
		if seenRoots[root.Name] {
			return fmt.Errorf("files.roots: duplicate name %q", root.Name)
		}
		seenRoots[root.Name] = true
		if !filepath.IsAbs(root.Path) {
			return fmt.Errorf("files.roots[%d] (%s): path must be absolute, got %q", i, root.Name, root.Path)
		}
	}
	seenOrg := map[string]bool{}
	for i, root := range c.Organise.Roots {
		where := fmt.Sprintf("organise.roots[%d]", i)
		if root.Name == "" || strings.ContainsAny(root.Name, "/\\") || root.Name == "." || root.Name == ".." {
			return fmt.Errorf("%s: invalid name %q", where, root.Name)
		}
		if seenOrg[root.Name] {
			return fmt.Errorf("organise.roots: duplicate name %q", root.Name)
		}
		seenOrg[root.Name] = true
		if !filepath.IsAbs(root.Path) || filepath.Clean(root.Path) == "/" {
			return fmt.Errorf("%s (%s): path must be an absolute folder other than /, got %q", where, root.Name, root.Path)
		}
		for _, b := range root.Branches {
			if !filepath.IsAbs(b) {
				return fmt.Errorf("%s (%s): branches must be absolute, got %q", where, root.Name, b)
			}
		}
		if root.Duplicates != "" && !validRelPath(root.Duplicates) {
			return fmt.Errorf("%s (%s): duplicates must be a path relative to the root, got %q", where, root.Name, root.Duplicates)
		}
		for _, list := range [][]string{root.Protect, root.Pin, root.Transient} {
			for _, p := range list {
				if !validRelPath(p) {
					return fmt.Errorf("%s (%s): protect/pin/transient entries are paths relative to the root, got %q", where, root.Name, p)
				}
			}
		}
	}
	if r := c.Update.Repo; r != "" {
		parts := strings.Split(r, "/")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" || strings.Contains(r, ":") {
			return fmt.Errorf("update.repo must be \"owner/name\", got %q", r)
		}
	}
	for i := range c.Apps {
		app := &c.Apps[i]
		if !ValidAppTypes[app.Type] {
			return fmt.Errorf("apps[%d]: unknown type %q (valid: radarr, sonarr, lidarr, readarr, whisparr, prowlarr, overseerr, jellyseerr)", i, app.Type)
		}
		if app.URL == "" {
			return fmt.Errorf("apps[%d] (%s): url is required", i, app.Type)
		}
		if app.Name == "" {
			app.Name = strings.ToUpper(app.Type[:1]) + app.Type[1:]
		}
	}
	if u := c.QBittorrent.URL; u != "" &&
		!strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return fmt.Errorf("qbittorrent.url must start with http:// or https://, got %q", u)
	}
	return nil
}

// validRelPath accepts "a/b/c": relative, no empty, "." or ".." parts.
func validRelPath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || strings.ContainsRune(p, 0) {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// ValidAppTypes is the set of supported media-stack integrations.
var ValidAppTypes = map[string]bool{
	"radarr": true, "sonarr": true, "lidarr": true, "readarr": true,
	"whisparr": true, "prowlarr": true, "overseerr": true, "jellyseerr": true,
}

// SessionTTL returns the configured session lifetime.
func (c *Config) SessionTTL() time.Duration {
	return time.Duration(c.Auth.SessionHours) * time.Hour
}

// ListenIsLoopback reports whether the listen address binds only loopback.
func (c *Config) ListenIsLoopback() bool {
	host, _, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// TrustedProxyNets returns the parsed trusted_proxies networks. Entries are
// syntax-checked at load time; anything unparsable here is skipped.
func (c *Config) TrustedProxyNets() []*net.IPNet {
	var nets []*net.IPNet
	for _, p := range c.TrustedProxies {
		if n, err := parseIPOrCIDR(p); err == nil {
			nets = append(nets, n)
		}
	}
	return nets
}

func parseIPOrCIDR(s string) (*net.IPNet, error) {
	if _, n, err := net.ParseCIDR(s); err == nil {
		return n, nil
	}
	ip := net.ParseIP(s)
	if ip == nil {
		return nil, fmt.Errorf("invalid IP or CIDR %q", s)
	}
	bits := 32
	if ip.To4() == nil {
		bits = 128
	}
	return &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)}, nil
}

// ResumeMC reports whether previously-running Minecraft servers should be
// restarted on panel startup (default true).
func (c *Config) ResumeMC() bool {
	return c.Minecraft.Resume == nil || *c.Minecraft.Resume
}

// FanControl reports whether fan PWM writes are enabled (default true).
func (c *Config) FanControl() bool {
	return c.Fans.Control == nil || *c.Fans.Control
}

// QBitActions reports whether qBittorrent actions are enabled (default
// true; irrelevant when no URL is configured).
func (c *Config) QBitActions() bool {
	return c.QBittorrent.AllowActions == nil || *c.QBittorrent.AllowActions
}
