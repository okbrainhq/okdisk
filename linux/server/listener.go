package server

import (
	"fmt"
	"log"
	"net/netip"
	"strings"
	"sync"
)

const MaxUploadCap = int64(1) << 40 // 1 TiB

type ListenerError struct {
	Code    string
	Message string
}

func (e *ListenerError) Error() string { return e.Message }

func ValidateListenerMap(raw map[string]any, adminPort int) (ListenerConfig, *ListenerError) {
	allowedKeys := map[string]bool{
		"enabled": true, "host": true, "port": true,
		"max_upload_bytes": true, "allowed_hosts": true,
		"tls_cert": true, "tls_key": true,
	}
	for k, v := range raw {
		if !allowedKeys[k] {
			return ListenerConfig{}, &ListenerError{Code: "invalid_argument", Message: fmt.Sprintf("unknown field: %s", k)}
		}
		if k == "tls_cert" || k == "tls_key" {
			if v != nil && v != "" {
				return ListenerConfig{}, &ListenerError{Code: "invalid_argument", Message: "TLS is not supported: the user API is plain HTTP"}
			}
		}
	}
	out := DefaultListenerConfig()
	if v, has := raw["enabled"]; has {
		b, ok := v.(bool)
		if !ok {
			return ListenerConfig{}, &ListenerError{Code: "invalid_argument", Message: "enabled must be a boolean"}
		}
		out.Enabled = b
	}
	if v, has := raw["host"]; has {
		s, ok := v.(string)
		if !ok {
			return ListenerConfig{}, &ListenerError{Code: "invalid_argument", Message: "host must be an IP address literal"}
		}
		out.Host = s
	}
	if v, has := raw["port"]; has {
		p, ok := jsonInt(v)
		if !ok {
			return ListenerConfig{}, &ListenerError{Code: "invalid_argument", Message: "port must be 1-65535"}
		}
		out.Port = int(p)
	}
	if v, has := raw["max_upload_bytes"]; has {
		m, ok := jsonInt(v)
		if !ok {
			return ListenerConfig{}, &ListenerError{Code: "invalid_argument", Message: "max_upload_bytes out of range"}
		}
		out.MaxUploadBytes = m
	}
	if v, has := raw["allowed_hosts"]; has {
		arr, ok := v.([]any)
		if !ok {
			return ListenerConfig{}, &ListenerError{Code: "invalid_argument", Message: "allowed_hosts must be a list of hostnames"}
		}
		hosts := make([]string, 0, len(arr))
		for _, item := range arr {
			s, ok := item.(string)
			if !ok || s == "" || len(s) > 253 {
				return ListenerConfig{}, &ListenerError{Code: "invalid_argument", Message: "allowed_hosts must be a list of hostnames"}
			}
			hosts = append(hosts, strings.ToLower(s))
		}
		out.AllowedHosts = hosts
	}
	return ValidateListenerConfig(out, adminPort)
}

func ValidateListenerConfig(cfg ListenerConfig, adminPort int) (ListenerConfig, *ListenerError) {
	ip, err := netip.ParseAddr(cfg.Host)
	if err != nil {
		return ListenerConfig{}, &ListenerError{Code: "invalid_argument", Message: "host must be an IP address literal"}
	}
	ip = ip.Unmap()
	if ip.IsUnspecified() {
		return ListenerConfig{}, &ListenerError{Code: "invalid_argument", Message: "wildcard bind is not allowed for the user listener; pick loopback or a specific LAN IP"}
	}
	cfg.Host = ip.String()
	if cfg.Port < 1 || cfg.Port > 65535 {
		return ListenerConfig{}, &ListenerError{Code: "invalid_argument", Message: "port must be 1-65535"}
	}
	if cfg.Port == adminPort && (ip.IsLoopback() || ip.IsUnspecified()) {
		return ListenerConfig{}, &ListenerError{Code: "invalid_argument", Message: "port collides with the admin listener"}
	}
	if cfg.MaxUploadBytes < 1 || cfg.MaxUploadBytes > MaxUploadCap {
		return ListenerConfig{}, &ListenerError{Code: "invalid_argument", Message: "max_upload_bytes out of range"}
	}
	hosts := make([]string, 0, len(cfg.AllowedHosts))
	for _, h := range cfg.AllowedHosts {
		if h == "" || len(h) > 253 {
			return ListenerConfig{}, &ListenerError{Code: "invalid_argument", Message: "allowed_hosts must be a list of hostnames"}
		}
		hosts = append(hosts, strings.ToLower(h))
	}
	cfg.AllowedHosts = hosts
	return cfg, nil
}

type UserListener struct {
	svc       *Service
	adminPort int

	mu        sync.Mutex
	server    *BoundedHTTPServer
	cfg       ListenerConfig
	hasCfg    bool
	closing   bool
	retired   []*BoundedHTTPServer
	lastError string
}

func NewUserListener(svc *Service, adminPort int) *UserListener {
	return &UserListener{
		svc:       svc,
		adminPort: adminPort,
	}
}

func (u *UserListener) SetAdminPort(port int) {
	u.mu.Lock()
	u.adminPort = port
	u.mu.Unlock()
}

func (u *UserListener) currentCfg() ListenerConfig {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.cfg
}

func (u *UserListener) bindLocked(cfg ListenerConfig) (*BoundedHTTPServer, *ListenerError) {
	var localCfg ListenerConfig = cfg
	var cfgMu sync.Mutex
	handler := NewUserAPIHandler(u.svc, func() ListenerConfig {
		cfgMu.Lock()
		defer cfgMu.Unlock()
		return localCfg
	})
	// Keep a pointer to update config in-place on same-address reconfigure.
	srv, err := NewBoundedHTTPServer(cfg.Host, cfg.Port, u.svc.MaxConnections, handler)
	if err != nil {
		return nil, &ListenerError{Code: "bind_failed", Message: fmt.Sprintf("cannot bind %s:%d: %v", cfg.Host, cfg.Port, err)}
	}
	handler.AttachServer(srv)
	// Store updater via closure on user listener cfg; simplest: handler reads u.currentCfg()
	// Wait: a retired server might still need its own cfg if another server starts; use u.cfg via per-server cfg:
	handler.getCfg = func() ListenerConfig {
		u.mu.Lock()
		defer u.mu.Unlock()
		if u.server == srv {
			return u.cfg
		}
		return localCfg
	}
	return srv, nil
}

func (u *UserListener) stopCurrentLocked() {
	if u.server != nil {
		u.server.MarkRetired()
		_ = u.server.ln.Close()
		kept := make([]*BoundedHTTPServer, 0, len(u.retired)+1)
		for _, r := range u.retired {
			if r.ActiveRequests() > 0 {
				kept = append(kept, r)
			}
		}
		kept = append(kept, u.server)
		u.retired = kept
	}
	u.server = nil
	u.hasCfg = false
}

func (u *UserListener) StartFromConfig() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closing {
		return
	}
	cfg, lerr := ValidateListenerConfig(u.svc.Config.Listener(), u.adminPort)
	if lerr != nil {
		u.lastError = lerr.Message
		log.Printf("ERROR okdisk.listener: user listener not started: %s", lerr.Message)
		return
	}
	if cfg.Enabled {
		srv, berr := u.bindLocked(cfg)
		if berr != nil {
			u.lastError = berr.Message
			log.Printf("ERROR okdisk.listener: user listener not started: %s", berr.Message)
			return
		}
		log.Printf("INFO okdisk.listener: user API listening on http://%s:%d", cfg.Host, cfg.Port)
		srv.Start()
		u.server = srv
		u.cfg = cfg
		u.hasCfg = true
	}
	u.lastError = ""
}

func (u *UserListener) Apply(raw map[string]any) (map[string]any, *ListenerError) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closing {
		return nil, &ListenerError{Code: "shutting_down", Message: "the service is shutting down"}
	}
	cfg, lerr := ValidateListenerMap(raw, u.adminPort)
	if lerr != nil {
		return nil, lerr
	}
	if !cfg.Enabled {
		if err := u.svc.Config.SetListener(cfg); err != nil {
			return nil, &ListenerError{Code: "persist_failed", Message: fmt.Sprintf("could not save listener config: %v", err)}
		}
		u.stopCurrentLocked()
		u.lastError = ""
		return u.statusLocked(), nil
	}
	if u.server != nil && u.hasCfg && u.cfg.Host == cfg.Host && u.cfg.Port == cfg.Port {
		if err := u.svc.Config.SetListener(cfg); err != nil {
			return nil, &ListenerError{Code: "persist_failed", Message: fmt.Sprintf("could not save listener config: %v", err)}
		}
		hostsChanged := !stringSliceEqual(u.cfg.AllowedHosts, cfg.AllowedHosts)
		u.cfg = cfg
		if hostsChanged {
			u.server.BumpGeneration()
		}
		u.lastError = ""
		return u.statusLocked(), nil
	}
	newSrv, berr := u.bindLocked(cfg)
	if berr != nil {
		return nil, berr
	}
	if err := u.svc.Config.SetListener(cfg); err != nil {
		newSrv.CloseNow()
		return nil, &ListenerError{Code: "persist_failed", Message: fmt.Sprintf("could not save listener config: %v", err)}
	}
	u.stopCurrentLocked()
	log.Printf("INFO okdisk.listener: user API listening on http://%s:%d", cfg.Host, cfg.Port)
	newSrv.Start()
	u.server = newSrv
	u.cfg = cfg
	u.hasCfg = true
	u.lastError = ""
	return u.statusLocked(), nil
}

func (u *UserListener) statusLocked() map[string]any {
	running := u.server != nil
	var errVal any
	if u.lastError != "" {
		errVal = u.lastError
	}
	out := map[string]any{
		"running": running,
		"error":   errVal,
	}
	if running {
		out["host"] = u.server.Host()
		out["port"] = u.server.Port()
	}
	return out
}

func (u *UserListener) Status() map[string]any {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.statusLocked()
}

func (u *UserListener) Drain() []*BoundedHTTPServer {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.closing = true
	servers := make([]*BoundedHTTPServer, 0, len(u.retired)+1)
	servers = append(servers, u.retired...)
	if u.server != nil {
		servers = append(servers, u.server)
	}
	for _, s := range servers {
		s.BeginDrain()
	}
	return servers
}

func (u *UserListener) Stop() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.closing = true
	u.stopCurrentLocked()
}

func stringSliceEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
