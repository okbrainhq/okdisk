package server

import (
	"net/http"
	"net/netip"
	"strings"
)

func parseHostHeader(raw string) (string, string) {
	h := strings.TrimSpace(raw)
	if h == "" {
		return "", ""
	}
	if strings.HasPrefix(h, "[") {
		idx := strings.IndexByte(h, ']')
		if idx < 0 {
			return strings.ToLower(h), ""
		}
		name := strings.ToLower(h[:idx+1])
		rest := h[idx+1:]
		if strings.HasPrefix(rest, ":") {
			return name, rest[1:]
		}
		return name, ""
	}
	if idx := strings.LastIndexByte(h, ':'); idx >= 0 {
		return strings.ToLower(h[:idx]), h[idx+1:]
	}
	return strings.ToLower(h), ""
}

func isLoopbackHost(name string) bool {
	trimmed := strings.Trim(strings.ToLower(strings.TrimSpace(name)), "[]")
	if trimmed == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(trimmed)
	if err != nil {
		return false
	}
	return ip.IsLoopback()
}

type UserAPIHandler struct {
	svc    *Service
	srv    *BoundedHTTPServer
	getCfg func() ListenerConfig
}

func NewUserAPIHandler(svc *Service, getCfg func() ListenerConfig) *UserAPIHandler {
	return &UserAPIHandler{svc: svc, getCfg: getCfg}
}

func (h *UserAPIHandler) AttachServer(srv *BoundedHTTPServer) {
	h.srv = srv
}

var userBaseHeaders = map[string]string{
	"Cross-Origin-Resource-Policy": "same-origin",
}

func (h *UserAPIHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	admitted := h.srv.RequestBegin()
	defer h.srv.RequestEnd()

	if !admitted {
		w.Header().Set("Connection", "close")
		WriteHTTPError(w, NewHTTPError(503, "shutting_down", "the service is shutting down; retry shortly",
			map[string]string{"Retry-After": "5"}), userBaseHeaders)
		return
	}

	if h.svc.Layout != nil {
		if err := h.svc.Layout.Check(); err != nil {
			w.Header().Set("Connection", "close")
			WriteHTTPError(w, NewHTTPError(403, h.svc.Layout.InvalidCode(), err.Error(), nil), userBaseHeaders)
			return
		}
	}

	_, connGen := connFromRequest(r)
	if h.srv.IsRetired() || (connGen >= 0 && connGen != h.srv.Generation()) {
		w.Header().Set("Connection", "close")
		WriteHTTPError(w, NewHTTPError(503, "listener_reconfigured", "listener settings changed; reconnect",
			map[string]string{"Retry-After": "5"}), userBaseHeaders)
		return
	}

	if r.Method == http.MethodOptions {
		WriteHTTPError(w, NewHTTPError(405, "method_not_allowed", "OPTIONS is not allowed", nil), userBaseHeaders)
		return
	}

	cfg := h.getCfg()
	fc := &filesContext{
		svc:           h.svc,
		srv:           h.srv,
		prefix:        "",
		transferLimit: cfg.MaxUploadBytes,
		baseHeaders:   userBaseHeaders,
	}

	if herr := CheckFraming(r, fc.bodyAllowed(r)); herr != nil {
		w.Header().Set("Connection", "close")
		WriteHTTPError(w, herr, userBaseHeaders)
		return
	}

	if herr := h.gate(r, cfg); herr != nil {
		if r.Method == http.MethodPut || r.Method == http.MethodPost || r.Method == http.MethodPatch || r.ContentLength > 0 {
			w.Header().Set("Connection", "close")
		}
		WriteHTTPError(w, herr, userBaseHeaders)
		return
	}

	fc.dispatch(w, r)
}

func (h *UserAPIHandler) gate(r *http.Request, cfg ListenerConfig) *HTTPError {
	name, _ := parseHostHeader(r.Host)
	if name == "" {
		return NewHTTPError(400, "bad_host", "Host header required", nil)
	}
	if isLoopbackHost(cfg.Host) && !isLoopbackHost(name) {
		return NewHTTPError(421, "bad_host", "Host not allowed", nil)
	}
	if len(cfg.AllowedHosts) > 0 {
		ok := false
		for _, a := range cfg.AllowedHosts {
			if strings.ToLower(a) == name {
				ok = true
				break
			}
		}
		if !ok {
			return NewHTTPError(421, "bad_host", "Host not allowed", nil)
		}
	}
	if len(r.Header.Values("Origin")) > 0 {
		return NewHTTPError(403, "origin_not_allowed", "browser origins are not accepted", nil)
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "none" && site != "same-origin" {
		return NewHTTPError(403, "cross_site_request", "cross-site browser requests are not accepted", nil)
	}
	return nil
}
