package server

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"

	"okdisk/dav"
)

type runningShare struct {
	davSrv  *dav.Server
	httpSrv *http.Server
	ln      net.Listener
	host    string
	port    int
	done    chan struct{}
}

func (rs *runningShare) stopDrain(timeout time.Duration) {
	rs.davSrv.BeginDrain()
	_ = rs.ln.Close()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	_ = rs.httpSrv.Shutdown(ctx)
	cancel()
	select {
	case <-rs.done:
	case <-time.After(time.Second):
	}
	rs.davSrv.Cleanup()
}

func (rs *runningShare) forceClose() {
	rs.davSrv.BeginDrain()
	_ = rs.ln.Close()
	_ = rs.httpSrv.Close()
	select {
	case <-rs.done:
	case <-time.After(500 * time.Millisecond):
	}
	rs.davSrv.Cleanup()
}

type ShareListener struct {
	svc       *Service
	adminPort int

	mu        sync.Mutex
	active    *runningShare
	draining  *runningShare
	cfg       ShareConfig
	hasCfg    bool
	closing   bool
	lastError string
}

func NewShareListener(svc *Service, adminPort int) *ShareListener {
	return &ShareListener{
		svc:       svc,
		adminPort: adminPort,
	}
}

func (s *ShareListener) SetAdminPort(port int) {
	s.mu.Lock()
	s.adminPort = port
	s.mu.Unlock()
}

func ValidateShareMap(raw map[string]any, adminPort int) (ShareConfig, *ListenerError) {
	allowed := map[string]bool{
		"enabled": true, "host": true, "port": true, "writable": true, "backend": true, "acl": true,
	}
	for k := range raw {
		if !allowed[k] {
			return ShareConfig{}, &ListenerError{Code: "invalid_argument", Message: fmt.Sprintf("unknown field: %s", k)}
		}
	}
	out := DefaultShareConfig()
	if v, has := raw["enabled"]; has {
		b, ok := v.(bool)
		if !ok {
			return ShareConfig{}, &ListenerError{Code: "invalid_argument", Message: "enabled must be a boolean"}
		}
		out.Enabled = b
	}
	if v, has := raw["writable"]; has {
		b, ok := v.(bool)
		if !ok {
			return ShareConfig{}, &ListenerError{Code: "invalid_argument", Message: "writable must be a boolean"}
		}
		out.Writable = b
	}
	if v, has := raw["host"]; has {
		str, ok := v.(string)
		if !ok {
			return ShareConfig{}, &ListenerError{Code: "invalid_argument", Message: "host must be an IP address literal"}
		}
		out.Host = str
	}
	if v, has := raw["port"]; has {
		p, ok := jsonInt(v)
		if !ok {
			return ShareConfig{}, &ListenerError{Code: "invalid_argument", Message: "port must be 1-65535"}
		}
		out.Port = int(p)
	}
	if v, has := raw["backend"]; has {
		str, ok := v.(string)
		if !ok || (str != "native" && str != "") {
			return ShareConfig{}, &ListenerError{Code: "invalid_argument", Message: "backend must be 'native'"}
		}
		out.Backend = "native"
	}
	if v, has := raw["acl"]; has && v != nil {
		arr, ok := v.([]any)
		if !ok {
			return ShareConfig{}, &ListenerError{Code: "invalid_argument", Message: "acl must be a list of rules"}
		}
		rules := make([]dav.ACLRule, 0, len(arr))
		for i, item := range arr {
			m, ok := item.(map[string]any)
			if !ok {
				return ShareConfig{}, &ListenerError{Code: "invalid_argument", Message: fmt.Sprintf("ACL rule %d must be an object", i+1)}
			}
			for rk := range m {
				if rk != "client" && rk != "dir" && rk != "access" && rk != "note" {
					return ShareConfig{}, &ListenerError{Code: "invalid_argument", Message: fmt.Sprintf("ACL rule %d: unknown field %q", i+1, rk)}
				}
			}
			client, ok1 := m["client"].(string)
			dir, ok2 := m["dir"].(string)
			access, ok3 := m["access"].(string)
			if !ok1 || !ok2 || !ok3 {
				return ShareConfig{}, &ListenerError{Code: "invalid_argument", Message: fmt.Sprintf("ACL rule %d: client, dir, and access must be strings", i+1)}
			}
			var note string
			if nv, hasNote := m["note"]; hasNote && nv != nil {
				ns, ok := nv.(string)
				if !ok {
					return ShareConfig{}, &ListenerError{Code: "invalid_argument", Message: fmt.Sprintf("ACL rule %d: note must be a string", i+1)}
				}
				note = ns
			}
			rules = append(rules, dav.ACLRule{
				Client: client,
				Dir:    dir,
				Access: access,
				Note:   note,
			})
		}
		out.ACL = rules
	}
	return ValidateShareConfig(out, adminPort)
}

func ValidateShareConfig(cfg ShareConfig, adminPort int) (ShareConfig, *ListenerError) {
	ip, err := netip.ParseAddr(cfg.Host)
	if err != nil {
		return ShareConfig{}, &ListenerError{Code: "invalid_argument", Message: "host must be an IP address literal"}
	}
	ip = ip.Unmap()
	if ip.IsUnspecified() {
		return ShareConfig{}, &ListenerError{Code: "invalid_argument", Message: "wildcard bind is not allowed for the network share; pick loopback or a specific LAN IP"}
	}
	cfg.Host = ip.String()
	if cfg.Port < 1 || cfg.Port > 65535 {
		return ShareConfig{}, &ListenerError{Code: "invalid_argument", Message: "port must be 1-65535"}
	}
	if cfg.Port == adminPort && ip.IsLoopback() {
		return ShareConfig{}, &ListenerError{Code: "invalid_argument", Message: "port collides with the admin listener"}
	}
	if cfg.Backend == "" || cfg.Backend == "python" {
		cfg.Backend = "native"
	}
	if cfg.Backend != "native" {
		return ShareConfig{}, &ListenerError{Code: "invalid_argument", Message: "backend must be 'native'"}
	}
	compiled, err := dav.ParseACL(cfg.ACL)
	if err != nil {
		return ShareConfig{}, &ListenerError{Code: "invalid_argument", Message: err.Error()}
	}
	cfg.ACL = compiled.Rules()
	return cfg, nil
}

func (s *ShareListener) startInstanceLocked(cfg ShareConfig) (*runningShare, *ListenerError) {
	stateDir := s.svc.Cli.State
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, &ListenerError{Code: "start_failed", Message: fmt.Sprintf("cannot prepare state dir: %v", err)}
	}
	realState, err := filepath.EvalSymlinks(stateDir)
	if err != nil {
		realState = stateDir
	}

	ln, actualHost, actualPort, err := listenExact(cfg.Host, cfg.Port)
	if err != nil {
		return nil, &ListenerError{Code: "bind_failed", Message: fmt.Sprintf("cannot bind %s:%d: %v", cfg.Host, cfg.Port, err)}
	}

	maxBytes := s.svc.ShareMaxBytes()
	scratchBase := s.svc.DavDir
	if scratchBase == "" {
		scratchBase = s.svc.TmpRoot
	}
	davSrv, err := dav.NewServer(realState, isLoopbackHost(actualHost), maxBytes, cfg.Writable, scratchBase)
	if err != nil {
		_ = ln.Close()
		return nil, &ListenerError{Code: "start_failed", Message: fmt.Sprintf("cannot start WebDAV share: %v", err)}
	}
	davSrv.SetStagingBudget(s.svc.Budget)
	davSrv.SetDataLocker(&s.svc.dataMu)
	acl, err := dav.ParseACL(cfg.ACL)
	if err != nil {
		davSrv.Cleanup()
		_ = ln.Close()
		return nil, &ListenerError{Code: "invalid_argument", Message: err.Error()}
	}
	davSrv.SetPolicy(cfg.Writable, acl)
	// Shared directories are served from the daemon's registry. If it could not be loaded the
	// share serves none (members stay invisible either way: their names contain '/').
	if s.svc.Pools != nil {
		davSrv.SetPools(s.svc.Pools)
	}
	davSrv.SetTransferHook(transferHook()) // nil unless a crash test asked for it

	httpSrv := &http.Server{
		Handler:           davSrv,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 * 1024,
	}
	rs := &runningShare{
		davSrv:  davSrv,
		httpSrv: httpSrv,
		ln:      ln,
		host:    actualHost,
		port:    actualPort,
		done:    make(chan struct{}),
	}
	go func() {
		defer close(rs.done)
		_ = httpSrv.Serve(ln)
	}()
	log.Printf("INFO okdisk.share: WebDAV share listening on http://%s:%d/ (writable=%v, acl_rules=%d)", actualHost, actualPort, davSrv.IsWritable(), davSrv.ACLRuleCount())
	return rs, nil
}

func (s *ShareListener) StartFromConfig() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return
	}
	cfg, lerr := ValidateShareConfig(s.svc.Config.Share(), s.adminPort)
	if lerr != nil {
		s.lastError = lerr.Message
		log.Printf("ERROR okdisk.share: share not started: %s", lerr.Message)
		return
	}
	if cfg.Enabled {
		rs, serr := s.startInstanceLocked(cfg)
		if serr != nil {
			s.lastError = serr.Message
			log.Printf("ERROR okdisk.share: share not started: %s", serr.Message)
			return
		}
		s.active = rs
		s.cfg = cfg
		s.hasCfg = true
	}
	s.lastError = ""
}

func (s *ShareListener) View(update map[string]any) (map[string]any, *ListenerError) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if update != nil {
		if s.closing {
			return nil, &ListenerError{Code: "shutting_down", Message: "the service is shutting down"}
		}
		cfg, lerr := ValidateShareMap(update, s.adminPort)
		if lerr != nil {
			return nil, lerr
		}
		if !cfg.Enabled {
			if err := s.svc.Config.SetShare(cfg); err != nil {
				return nil, &ListenerError{Code: "persist_failed", Message: fmt.Sprintf("could not save share config: %v", err)}
			}
			old := s.active
			s.active = nil
			s.hasCfg = false
			s.lastError = ""
			if old != nil {
				go old.stopDrain(5 * time.Second)
			}
		} else if s.active != nil && s.hasCfg && s.cfg.Host == cfg.Host && s.cfg.Port == cfg.Port {
			acl, err := dav.ParseACL(cfg.ACL)
			if err != nil {
				return nil, &ListenerError{Code: "invalid_argument", Message: err.Error()}
			}
			if err := s.svc.Config.SetShare(cfg); err != nil {
				return nil, &ListenerError{Code: "persist_failed", Message: fmt.Sprintf("could not save share config: %v", err)}
			}
			s.active.davSrv.SetPolicy(cfg.Writable, acl)
			s.cfg = cfg
			s.lastError = ""
		} else {
			rs, serr := s.startInstanceLocked(cfg)
			if serr != nil {
				return nil, serr
			}
			if err := s.svc.Config.SetShare(cfg); err != nil {
				rs.stopDrain(2 * time.Second)
				return nil, &ListenerError{Code: "persist_failed", Message: fmt.Sprintf("could not save share config: %v", err)}
			}
			old := s.active
			s.active = rs
			s.cfg = cfg
			s.hasCfg = true
			s.lastError = ""
			if old != nil {
				go old.stopDrain(5 * time.Second)
			}
		}
	}
	return map[string]any{
		"config": s.svc.Config.Share(),
		"status": s.statusLocked(),
	}, nil
}

func (s *ShareListener) statusLocked() map[string]any {
	running := s.active != nil
	var errVal any
	if s.lastError != "" {
		errVal = s.lastError
	}
	out := map[string]any{
		"running": running,
		"error":   errVal,
	}
	if running {
		out["host"] = s.active.host
		out["port"] = s.active.port
		out["writable"] = s.active.davSrv.IsWritable()
		out["acl_rules"] = s.active.davSrv.ACLRuleCount()
		out["backend"] = "native"
	} else {
		out["backend"] = nil
	}
	return out
}

func (s *ShareListener) Status() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statusLocked()
}

func (s *ShareListener) Drain(deadline time.Time) {
	s.mu.Lock()
	s.closing = true
	active := s.active
	s.active = nil
	s.draining = active
	s.mu.Unlock()
	if active != nil {
		rem := time.Until(deadline)
		if rem < 200*time.Millisecond {
			rem = 200 * time.Millisecond
		}
		active.stopDrain(rem)
		s.mu.Lock()
		if s.draining == active {
			s.draining = nil
		}
		s.mu.Unlock()
	}
}

func (s *ShareListener) ForceClose() {
	s.mu.Lock()
	s.closing = true
	active := s.active
	s.active = nil
	draining := s.draining
	s.draining = nil
	s.mu.Unlock()
	if active != nil {
		active.forceClose()
	}
	if draining != nil && draining != active {
		draining.forceClose()
	}
}

func (s *ShareListener) Stop() {
	s.Drain(time.Now().Add(2 * time.Second))
}
