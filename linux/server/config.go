package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"okdisk/dav"
	"okdisk/pool"
)

const (
	ConfigVersion    = 2
	LegacyAdminToken = "admin.token"
	LegacyNotice     = "The user API listener was disabled during the upgrade: earlier versions required bearer tokens, which no longer exist. Re-enable it here when you are ready."
	DefaultMaxUpload = int64(1024 * 1024 * 1024) // 1 GiB
)

type ListenerConfig struct {
	Enabled        bool     `json:"enabled"`
	Host           string   `json:"host"`
	Port           int      `json:"port"`
	MaxUploadBytes int64    `json:"max_upload_bytes"`
	AllowedHosts   []string `json:"allowed_hosts"`
}

type ShareConfig struct {
	Enabled  bool          `json:"enabled"`
	Host     string        `json:"host"`
	Port     int           `json:"port"`
	Writable bool          `json:"writable"`
	Backend  string        `json:"backend"`
	ACL      []dav.ACLRule `json:"acl,omitempty"`
}

func cloneACL(in []dav.ACLRule) []dav.ACLRule {
	if len(in) == 0 {
		return nil
	}
	out := make([]dav.ACLRule, len(in))
	copy(out, in)
	return out
}

func DefaultListenerConfig() ListenerConfig {
	return ListenerConfig{
		Enabled:        false,
		Host:           "127.0.0.1",
		Port:           8771,
		MaxUploadBytes: DefaultMaxUpload,
		AllowedHosts:   []string{},
	}
}

func DefaultShareConfig() ShareConfig {
	return ShareConfig{
		Enabled:  false,
		Host:     "127.0.0.1",
		Port:     8773,
		Writable: false,
		Backend:  "native",
	}
}

// AtomicWrite writes data atomically to path (temp file + chmod + fsync + rename + dir fsync).
// If the post-rename directory fsync fails, it returns *pool.ReplacedError (matching pool.ErrInDoubt).
func AtomicWrite(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if dir == "" {
		dir = "."
	}
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	cleanup = false
	dfd, err := os.Open(dir)
	if err != nil {
		return &pool.ReplacedError{Path: path, Err: err}
	}
	syncErr := dfd.Sync()
	_ = dfd.Close()
	if syncErr != nil {
		return &pool.ReplacedError{Path: path, Err: syncErr}
	}
	return nil
}

type storedConfig struct {
	Version      int            `json:"version"`
	UserListener ListenerConfig `json:"user_listener"`
	Share        storedShare    `json:"share"`
	Notice       string         `json:"notice,omitempty"`
}

type storedShare struct {
	Enabled  bool          `json:"enabled"`
	Host     string        `json:"host"`
	Port     int           `json:"port"`
	Writable bool          `json:"writable"`
	Backend  string        `json:"backend,omitempty"`
	ACL      []dav.ACLRule `json:"acl,omitempty"`
}

type ServiceConfig struct {
	Dir            string
	Path           string
	MigrationError string
	DroppedTLS     bool

	mu   sync.Mutex
	data storedConfig
}

func NewServiceConfig(serviceDir string) (*ServiceConfig, error) {
	absDir, err := filepath.Abs(serviceDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(absDir, 0o700); err != nil {
		return nil, err
	}
	cfg := &ServiceConfig{
		Dir:  absDir,
		Path: filepath.Join(absDir, "service.json"),
	}
	data, legacy, err := cfg.load()
	if err != nil {
		return nil, err
	}
	cfg.data = data
	if legacy {
		cfg.migrate()
	} else if cfg.DroppedTLS {
		cfg.dropTLS()
	}
	return cfg, nil
}

func (c *ServiceConfig) load() (storedConfig, bool, error) {
	defL := DefaultListenerConfig()
	defS := DefaultShareConfig()
	data := storedConfig{
		Version:      ConfigVersion,
		UserListener: defL,
		Share: storedShare{
			Enabled:  defS.Enabled,
			Host:     defS.Host,
			Port:     defS.Port,
			Writable: defS.Writable,
		},
	}
	_, tokErr := os.Lstat(filepath.Join(c.Dir, LegacyAdminToken))
	legacyToken := tokErr == nil

	raw, err := os.ReadFile(c.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return data, legacyToken, nil
		}
		return data, false, err
	}

	var loaded map[string]any
	if err := json.Unmarshal(raw, &loaded); err != nil {
		return data, false, fmt.Errorf("%s: %w", c.Path, err)
	}
	if loaded == nil {
		return data, false, fmt.Errorf("%s: expected a JSON object", c.Path)
	}

	if ul, ok := loaded["user_listener"].(map[string]any); ok {
		if _, has := ul["tls_cert"]; has {
			c.DroppedTLS = true
		}
		if _, has := ul["tls_key"]; has {
			c.DroppedTLS = true
		}
		if v, ok := ul["enabled"].(bool); ok {
			data.UserListener.Enabled = v
		}
		if v, ok := ul["host"].(string); ok {
			data.UserListener.Host = v
		}
		if v, ok := jsonInt(ul["port"]); ok {
			data.UserListener.Port = int(v)
		}
		if v, ok := jsonInt(ul["max_upload_bytes"]); ok {
			data.UserListener.MaxUploadBytes = v
		}
		if arr, ok := ul["allowed_hosts"].([]any); ok {
			hosts := make([]string, 0, len(arr))
			for _, item := range arr {
				if s, ok := item.(string); ok {
					hosts = append(hosts, s)
				}
			}
			data.UserListener.AllowedHosts = hosts
		}
	}

	if sh, ok := loaded["share"].(map[string]any); ok {
		if v, ok := sh["enabled"].(bool); ok {
			data.Share.Enabled = v
		}
		if v, ok := sh["host"].(string); ok {
			data.Share.Host = v
		}
		if v, ok := jsonInt(sh["port"]); ok {
			data.Share.Port = int(v)
		}
		if v, ok := sh["writable"].(bool); ok {
			data.Share.Writable = v
		}
		if v, ok := sh["backend"].(string); ok && v != "" {
			// Migrate legacy python backend selection to native Go engine.
			if v == "python" {
				data.Share.Backend = "native"
			} else {
				data.Share.Backend = v
			}
		}
		if arr, ok := sh["acl"].([]any); ok {
			rules := make([]dav.ACLRule, 0, len(arr))
			for _, item := range arr {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				var r dav.ACLRule
				if s, ok := m["client"].(string); ok {
					r.Client = s
				}
				if s, ok := m["dir"].(string); ok {
					r.Dir = s
				}
				if s, ok := m["access"].(string); ok {
					r.Access = s
				}
				if s, ok := m["note"].(string); ok {
					r.Note = s
				}
				rules = append(rules, r)
			}
			data.Share.ACL = rules
		}
	}

	if n, ok := loaded["notice"].(string); ok {
		data.Notice = n
	}

	ver, hasVer := jsonInt(loaded["version"])
	_, hasUserTokens := loaded["user_tokens"]
	current := hasVer && ver == ConfigVersion && !hasUserTokens
	if !current {
		if data.UserListener.Enabled {
			data.UserListener.Enabled = false
			data.Notice = LegacyNotice
		}
	}
	return data, (!current) || legacyToken, nil
}

func (c *ServiceConfig) migrate() {
	if err := c.write(c.data); err != nil {
		c.MigrationError = fmt.Sprintf("could not save migrated service config: %v", err)
		log.Printf("ERROR okdisk.config: %s (the user listener stays disabled)", c.MigrationError)
		return
	}
	tokPath := filepath.Join(c.Dir, LegacyAdminToken)
	if err := os.Remove(tokPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("WARNING okdisk.config: could not remove obsolete %s: %v (it is no longer used)", tokPath, err)
	} else if err == nil {
		log.Printf("INFO okdisk.config: removed obsolete %s", tokPath)
	}
	if c.data.Notice != "" {
		log.Printf("WARNING okdisk.config: user listener disabled by upgrade: token authentication was removed; re-enable it explicitly in the admin site")
	}
}

func (c *ServiceConfig) dropTLS() {
	if err := c.write(c.data); err != nil {
		log.Printf("WARNING okdisk.config: could not rewrite %s without its TLS settings: %v (they are ignored)", c.Path, err)
		return
	}
	log.Printf("INFO okdisk.config: removed obsolete TLS settings from %s; the user listener serves plain HTTP", c.Path)
}

func (c *ServiceConfig) write(d storedConfig) error {
	b, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	return AtomicWrite(c.Path, b, 0o600)
}

func (c *ServiceConfig) Listener() ListenerConfig {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.data.UserListener
	out.AllowedHosts = append([]string{}, c.data.UserListener.AllowedHosts...)
	return out
}

func (c *ServiceConfig) Notice() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.data.Notice
}

func (c *ServiceConfig) SetListener(cfg ListenerConfig) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	next := c.data
	next.Version = ConfigVersion
	next.UserListener = cfg
	next.UserListener.AllowedHosts = append([]string{}, cfg.AllowedHosts...)
	next.Notice = ""
	if err := c.write(next); err != nil {
		return err
	}
	c.data = next
	return nil
}

func (c *ServiceConfig) Share() ShareConfig {
	c.mu.Lock()
	defer c.mu.Unlock()
	b := c.data.Share.Backend
	if b == "" {
		b = "native"
	}
	return ShareConfig{
		Enabled:  c.data.Share.Enabled,
		Host:     c.data.Share.Host,
		Port:     c.data.Share.Port,
		Writable: c.data.Share.Writable,
		Backend:  b,
		ACL:      cloneACL(c.data.Share.ACL),
	}
}

func (c *ServiceConfig) SetShare(cfg ShareConfig) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	next := c.data
	next.Version = ConfigVersion
	next.Share = storedShare{
		Enabled:  cfg.Enabled,
		Host:     cfg.Host,
		Port:     cfg.Port,
		Writable: cfg.Writable,
		Backend:  cfg.Backend,
		ACL:      cloneACL(cfg.ACL),
	}
	if err := c.write(next); err != nil {
		if pool.IsReplaced(err) {
			if rbErr := c.write(c.data); rbErr != nil {
				return fmt.Errorf("%v; restoring saved share settings failed: %w", err, rbErr)
			}
		}
		return err
	}
	c.data = next
	return nil
}

func jsonInt(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n {
			return 0, false
		}
		if n < float64(math.MinInt64) || n >= float64(1<<63) {
			return 0, false
		}
		return int64(n), true
	case json.Number:
		s := n.String()
		if s == "" || strings.ContainsAny(s, ".eE") {
			return 0, false
		}
		if i, err := n.Int64(); err == nil {
			return i, true
		}
	case int:
		return int64(n), true
	case int64:
		return n, true
	}
	return 0, false
}
