package server

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"okdisk/bridge"
	"okdisk/dav"
)

//go:embed static/index.html static/app.js static/browser.js static/app.css static/jetbrains-mono.woff2 static/vendor/okcore/ok-theme.css
var staticFS embed.FS

const (
	AdminHeader = "X-OKDisk-Admin"
	FilesPrefix = "/admin/files"
	AdminCSP     = "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; connect-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"
	AdminMetaCSP = "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; connect-src 'self'; img-src 'self'; form-action 'self'; base-uri 'none'"
)

var (
	candidateRe = regexp.MustCompile(`^cand-[0-9TZ-]+-[0-9a-f]{8}\.db$`)
	coreIDRe    = regexp.MustCompile(`^[0-9a-f]{32}$`)
	binIDRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:\-]{0,127}$`)
)

type staticAsset struct {
	file  string
	ctype string
}

var staticFiles = map[string]staticAsset{
	"/":                                  {file: "static/index.html", ctype: "text/html; charset=utf-8"},
	"/static/browser.js":                 {file: "static/browser.js", ctype: "text/javascript; charset=utf-8"},
	"/static/app.js":                     {file: "static/app.js", ctype: "text/javascript; charset=utf-8"},
	"/static/app.css":                    {file: "static/app.css", ctype: "text/css; charset=utf-8"},
	"/static/jetbrains-mono.woff2":       {file: "static/jetbrains-mono.woff2", ctype: "font/woff2"},
	"/static/vendor/okcore/ok-theme.css": {file: "static/vendor/okcore/ok-theme.css", ctype: "text/css; charset=utf-8"},
}

var adminBaseHeaders = map[string]string{
	"Content-Security-Policy":      AdminCSP,
	"Cross-Origin-Opener-Policy":   "same-origin",
	"Cross-Origin-Resource-Policy": "same-origin",
}

type AdminServer struct {
	*BoundedHTTPServer
	svc        *Service
	fixtureDAV *dav.Server
}

func NewAdminServer(svc *Service, port int) (*AdminServer, error) {
	as := &AdminServer{svc: svc}
	if svc.FixtureMode {
		d, err := dav.NewServer(svc.Cli.State, true, svc.ShareMaxBytes(), false, svc.DavDir)
		if err != nil {
			return nil, err
		}
		d.SetMountPrefix("/dav")
		d.SetWritableCheck(svc.Layout.WritesAllowed)
		d.SetStagingBudget(svc.Budget)
		d.SetDataLocker(&svc.dataMu)
		if svc.Pools != nil {
			d.SetPools(svc.Pools)
		}
		d.SetTransferHook(transferHook())
		as.fixtureDAV = d
	}
	bs, err := NewBoundedHTTPServer("127.0.0.1", port, 32, as)
	if err != nil {
		if as.fixtureDAV != nil {
			as.fixtureDAV.Cleanup()
			as.fixtureDAV = nil
		}
		return nil, err
	}
	as.BoundedHTTPServer = bs
	actualPort := bs.Port()
	svc.AdminPort = actualPort
	svc.Listener.SetAdminPort(actualPort)
	svc.Share.SetAdminPort(actualPort)
	return as, nil
}

func (a *AdminServer) CleanupFixtureDAV() {
	if a.fixtureDAV != nil {
		a.fixtureDAV.BeginDrain()
		a.fixtureDAV.Cleanup()
		a.fixtureDAV = nil
	}
}

func isFixtureDAVRoute(r *http.Request, p string) bool {
	if p == "/dav" || strings.HasPrefix(p, "/dav/") {
		return true
	}
	if strings.HasPrefix(p, "/_okdisk/v1/") {
		if h := r.Header.Values("X-OKDisk-API"); len(h) == 1 && h[0] == "1" {
			return true
		}
	}
	return false
}

func (a *AdminServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	admitted := a.RequestBegin()
	defer a.RequestEnd()

	if !admitted {
		w.Header().Set("Connection", "close")
		WriteHTTPError(w, NewHTTPError(503, "shutting_down", "the service is shutting down; retry shortly",
			map[string]string{"Retry-After": "5"}), adminBaseHeaders)
		return
	}

	p := rawRequestPath(r)

	// Per-request layout / fixture integrity check before reading or writing.
	if a.svc.Layout != nil {
		if err := a.svc.Layout.Check(); err != nil {
			w.Header().Set("Connection", "close")
			WriteHTTPError(w, NewHTTPError(503, a.svc.Layout.InvalidCode(), err.Error(), nil), adminBaseHeaders)
			return
		}
	}

	// In fixture mode, /dav/* and /_okdisk/v1/* (with X-OKDisk-API: 1) are served by the
	// embedded DAV engine on the same loopback port (allowing OPTIONS and chunked TE).
	if a.fixtureDAV != nil && isFixtureDAVRoute(r, p) {
		a.fixtureDAV.ServeHTTP(w, r)
		return
	}

	if r.Method == http.MethodOptions {
		WriteHTTPError(w, NewHTTPError(405, "method_not_allowed", "OPTIONS is not allowed", nil), adminBaseHeaders)
		return
	}

	// In fixture mode, /v1/* is also served on the same loopback port (with user-listener Origin rules).
	if a.svc.FixtureMode && strings.HasPrefix(p, "/v1/") {
		fc := &filesContext{
			svc:           a.svc,
			srv:           a.BoundedHTTPServer,
			prefix:        "",
			transferLimit: a.svc.EffectiveUploadLimit(a.svc.FixtureMaxUpload),
			baseHeaders:   userBaseHeaders,
		}
		if herr := CheckFraming(r, fc.bodyAllowed(r)); herr != nil {
			w.Header().Set("Connection", "close")
			WriteHTTPError(w, herr, userBaseHeaders)
			return
		}
		if herr := a.checkFixtureUserHostOrigin(r); herr != nil {
			w.Header().Set("Connection", "close")
			WriteHTTPError(w, herr, userBaseHeaders)
			return
		}
		fc.dispatch(w, r)
		return
	}

	fc := &filesContext{
		svc:           a.svc,
		srv:           a.BoundedHTTPServer,
		prefix:        FilesPrefix,
		transferLimit: a.svc.Config.Listener().MaxUploadBytes,
		baseHeaders:   adminBaseHeaders,
	}

	if herr := CheckFraming(r, fc.bodyAllowed(r)); herr != nil {
		w.Header().Set("Connection", "close")
		WriteHTTPError(w, herr, adminBaseHeaders)
		return
	}

	if herr := a.checkHostOrigin(r); herr != nil {
		w.Header().Set("Connection", "close")
		WriteHTTPError(w, herr, adminBaseHeaders)
		return
	}

	if r.Method == http.MethodGet {
		if asset, ok := staticFiles[p]; ok {
			a.serveStatic(w, asset)
			return
		}
	}

	if p == FilesPrefix || strings.HasPrefix(p, FilesPrefix+"/") {
		if !isAdminFileDownload(r, p) {
			if herr := checkAdminHeader(r); herr != nil {
				w.Header().Set("Connection", "close")
				WriteHTTPError(w, herr, adminBaseHeaders)
				return
			}
		}
		if p == FilesPrefix {
			WriteHTTPError(w, NewHTTPError(404, "not_found", "not_found", nil), adminBaseHeaders)
			return
		}
		fc.dispatch(w, r)
		return
	}

	if p == "/admin/bin" || p == "/admin/bin/" {
		if herr := checkAdminHeader(r); herr != nil {
			WriteHTTPError(w, herr, adminBaseHeaders)
			return
		}
		a.handleBinList(w, r)
		return
	}
	if p == "/admin/bin/restore" || p == "/admin/bin/purge" || p == "/admin/bin/empty" {
		if herr := checkAdminHeader(r); herr != nil {
			WriteHTTPError(w, herr, adminBaseHeaders)
			return
		}
		a.handleBinMutation(w, r, strings.TrimPrefix(p, "/admin/bin/"))
		return
	}

	if id, ok := strings.CutPrefix(p, "/admin/bin/"); ok {
		if id, ok = strings.CutSuffix(id, "/browse"); ok && !strings.Contains(id, "/") {
			if herr := checkAdminHeader(r); herr != nil {
				WriteHTTPError(w, herr, adminBaseHeaders)
				return
			}
			a.handleBinBrowse(w, r, id)
			return
		}
	}

	if !strings.HasPrefix(p, "/api/") {
		WriteHTTPError(w, NewHTTPError(404, "not_found", "not_found", nil), adminBaseHeaders)
		return
	}
	if herr := checkAdminHeader(r); herr != nil {
		WriteHTTPError(w, herr, adminBaseHeaders)
		return
	}

	var body map[string]any
	if r.Method == http.MethodPost || r.Method == http.MethodPut {
		var herr *HTTPError
		body, herr = ReadJSONBody(r, true)
		if herr != nil {
			w.Header().Set("Connection", "close")
			WriteHTTPError(w, herr, adminBaseHeaders)
			return
		}
	} else {
		body = map[string]any{}
	}

	a.dispatchAPI(w, r.Method, p, body)
}

func (a *AdminServer) checkFixtureUserHostOrigin(r *http.Request) *HTTPError {
	portStr := strconv.Itoa(a.Port())
	name, hport := parseHostHeader(r.Host)
	if (name != "127.0.0.1" && name != "localhost") || hport != portStr {
		return NewHTTPError(421, "bad_host", "Host not allowed", nil)
	}
	if len(r.Header.Values("Origin")) > 0 {
		return NewHTTPError(403, "origin_not_allowed", "origin_not_allowed", nil)
	}
	sites := r.Header.Values("Sec-Fetch-Site")
	if len(sites) > 1 {
		return NewHTTPError(403, "cross_site_request", "cross_site_request", nil)
	}
	if len(sites) == 1 && sites[0] != "" && sites[0] != "same-origin" && sites[0] != "none" {
		return NewHTTPError(403, "cross_site_request", "cross_site_request", nil)
	}
	return nil
}

func (a *AdminServer) checkHostOrigin(r *http.Request) *HTTPError {
	portStr := strconv.Itoa(a.Port())
	name, hport := parseHostHeader(r.Host)
	if (name != "127.0.0.1" && name != "localhost") || hport != portStr {
		return NewHTTPError(421, "bad_host", "admin site must be addressed as 127.0.0.1 or localhost", nil)
	}
	if origins := r.Header.Values("Origin"); len(origins) > 0 {
		o := origins[0]
		if o != "http://127.0.0.1:"+portStr && o != "http://localhost:"+portStr {
			return NewHTTPError(403, "origin_not_allowed", "origin_not_allowed", nil)
		}
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return NewHTTPError(403, "cross_site_request", "cross_site_request", nil)
	}
	return nil
}

func checkAdminHeader(r *http.Request) *HTTPError {
	vals := r.Header.Values(AdminHeader)
	if len(vals) != 1 || strings.TrimSpace(vals[0]) != "1" {
		return NewHTTPError(403, "admin_header_required", fmt.Sprintf("API requests must send the header '%s: 1'", AdminHeader), nil)
	}
	return nil
}

func isAdminFileDownload(r *http.Request, p string) bool {
	if r.Method != http.MethodGet || !strings.HasPrefix(p, FilesPrefix+"/v1/") {
		return false
	}
	rt, err := resolveFileRoute(p[len(FilesPrefix):])
	return err == nil && rt != nil && rt.kind == "file"
}

func (a *AdminServer) serveStatic(w http.ResponseWriter, asset staticAsset) {
	data, err := staticFS.ReadFile(asset.file)
	if err != nil {
		WriteHTTPError(w, NewHTTPError(500, "internal_error", "missing static asset", nil), adminBaseHeaders)
		return
	}
	if asset.file == "static/index.html" {
		s := string(data)
		const needle = "  <meta charset=\"utf-8\">\n"
		if idx := strings.Index(s, needle); idx >= 0 {
			meta := "  <meta http-equiv=\"Content-Security-Policy\" content=\"" + AdminMetaCSP + "\">\n"
			s = s[:idx+len(needle)] + meta + s[idx+len(needle):]
			data = []byte(s)
		}
	}
	h := w.Header()
	for k, v := range adminBaseHeaders {
		h.Set(k, v)
	}
	h.Set("Content-Type", asset.ctype)
	h.Set("Content-Length", strconv.Itoa(len(data)))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(200)
	_, _ = w.Write(data)
}

func (a *AdminServer) checkCatalogGuard(w http.ResponseWriter) bool {
	if a.svc.Layout == nil {
		return true
	}
	why, err := a.svc.Layout.CheckCatalog(a.svc.Cli)
	if err != nil {
		var ce *CliError
		if errors.As(err, &ce) {
			a.writeCLIError(w, ce)
			return false
		}
		return true // unreadable/uninit catalog is handled by the core command itself
	}
	if why != "" {
		WriteHTTPError(w, NewHTTPError(403, "outside_fixture", why, nil), adminBaseHeaders)
		return false
	}
	return true
}

func (a *AdminServer) writeCLIError(w http.ResponseWriter, err error) {
	var ce *CliError
	if errors.As(err, &ce) {
		he := NewHTTPError(ce.HTTPStatus(), ce.Code, ce.Error(), nil)
		he.Extra["cli"] = ce.Payload
		WriteHTTPError(w, he, adminBaseHeaders)
		return
	}
	WriteHTTPError(w, NewHTTPError(500, "internal_error", err.Error(), nil), adminBaseHeaders)
}

func (a *AdminServer) dispatchAPI(w http.ResponseWriter, method, path string, body map[string]any) {
	switch {
	case method == http.MethodGet && path == "/api/status":
		a.apiStatus(w)
	case method == http.MethodGet && path == "/api/insights":
		a.apiInsights(w)
	case method == http.MethodPost && path == "/api/stores":
		a.apiRegister(w, body)
	case method == http.MethodPost && path == "/api/stores/remove":
		a.apiRemoveStore(w, body)
	case method == http.MethodPost && path == "/api/dirs":
		a.apiMkdir(w, body)
	case method == http.MethodPost && path == "/api/check":
		a.submitJob(w, "check", map[string]any{}, "check")
	case method == http.MethodPost && path == "/api/repair":
		a.apiRepair(w, body)
	case method == http.MethodPost && path == "/api/rebalance":
		a.apiRebalance(w, body)
	case method == http.MethodPost && path == "/api/cleanup/plan":
		a.submitJob(w, "cleanup-plan", map[string]any{}, "cleanup-plan")
	case method == http.MethodPost && path == "/api/cleanup/apply":
		a.apiCleanupApply(w, body)
	case method == http.MethodPost && path == "/api/recovery/rebuild":
		a.apiRebuild(w, body)
	case method == http.MethodGet && path == "/api/recovery/candidates":
		a.apiCandidates(w)
	case method == http.MethodPost && path == "/api/recovery/promote":
		a.apiPromote(w, body)
	case method == http.MethodPost && path == "/api/recovery/discard":
		a.apiDiscard(w, body)
	case method == http.MethodGet && path == "/api/pools/ops":
		WriteJSON(w, 200, a.svc.Pools.opsView(), nil, adminBaseHeaders)
	case method == http.MethodGet && path == "/api/pools/check":
		res, herr := a.svc.Pools.check(context.Background())
		if herr != nil {
			WriteHTTPError(w, herr, adminBaseHeaders)
			return
		}
		WriteJSON(w, 200, res, nil, adminBaseHeaders)
	case method == http.MethodGet && path == "/api/pools":
		WriteJSON(w, 200, a.svc.Pools.poolsView(context.Background()), nil, adminBaseHeaders)
	case strings.HasPrefix(path, "/api/pools/"):
		// One shared directory: its detail, and the operations on it as a whole.
		a.poolsAPI(w, method, strings.TrimPrefix(path, "/api/pools/"), body)
	case method == http.MethodGet && path == "/api/jobs":
		WriteJSON(w, 200, map[string]any{
			"jobs":        a.svc.Jobs.List(),
			"running":     a.svc.Jobs.RunningID(),
			"running_job": a.svc.Jobs.RunningJob(),
		}, nil, adminBaseHeaders)
	case method == http.MethodPost && strings.HasPrefix(path, "/api/jobs/") && strings.HasSuffix(path, "/cancel"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/api/jobs/"), "/cancel")
		if id == "" || strings.Contains(id, "/") {
			WriteHTTPError(w, NewHTTPError(404, "not_found", "not_found", nil), adminBaseHeaders)
			return
		}
		a.apiCancelJob(w, id)
	case method == http.MethodGet && strings.HasPrefix(path, "/api/jobs/") && len(path) > len("/api/jobs/"):
		id := path[len("/api/jobs/"):]
		if strings.Contains(id, "/") {
			WriteHTTPError(w, NewHTTPError(404, "not_found", "not_found", nil), adminBaseHeaders)
			return
		}
		j, ok := a.svc.Jobs.Get(id)
		if !ok {
			WriteHTTPError(w, NewHTTPError(404, "not_found", "not_found", nil), adminBaseHeaders)
			return
		}
		WriteJSON(w, 200, j, nil, adminBaseHeaders)
	case method == http.MethodGet && path == "/api/listener":
		WriteJSON(w, 200, a.listenerView(a.svc.Listener.Status()), nil, adminBaseHeaders)
	case method == http.MethodPut && path == "/api/listener":
		st, lerr := a.svc.Listener.Apply(body)
		if lerr != nil {
			WriteHTTPError(w, NewHTTPError(400, lerr.Code, lerr.Message, nil), adminBaseHeaders)
			return
		}
		WriteJSON(w, 200, a.listenerView(st), nil, adminBaseHeaders)
	case method == http.MethodGet && path == "/api/share":
		view, _ := a.svc.Share.View(nil)
		WriteJSON(w, 200, view, nil, adminBaseHeaders)
	case method == http.MethodPut && path == "/api/share":
		view, lerr := a.svc.Share.View(body)
		if lerr != nil {
			WriteHTTPError(w, NewHTTPError(400, lerr.Code, lerr.Message, nil), adminBaseHeaders)
			return
		}
		WriteJSON(w, 200, view, nil, adminBaseHeaders)
	default:
		WriteHTTPError(w, NewHTTPError(404, "not_found", "not_found", nil), adminBaseHeaders)
	}
}

func (a *AdminServer) listenerView(status map[string]any) map[string]any {
	var noticeVal any
	if n := a.svc.Config.Notice(); n != "" {
		noticeVal = n
	}
	var migVal any
	if m := a.svc.Config.MigrationError; m != "" {
		migVal = m
	}
	return map[string]any{
		"config":          a.svc.Config.Listener(),
		"status":          status,
		"notice":          noticeVal,
		"migration_error": migVal,
	}
}

func (a *AdminServer) apiStatus(w http.ResponseWriter) {
	var noticeVal any
	if n := a.svc.Config.Notice(); n != "" {
		noticeVal = n
	}
	svcDir := a.svc.ServiceDir
	if a.svc.FixtureMode && a.svc.WorkDir != "" {
		svcDir = a.svc.WorkDir
	}
	out := map[string]any{
		"service": map[string]any{
			"cli":              a.svc.Cli.Binary,
			"cli_available":    a.svc.Cli.Available(),
			"state":            a.svc.Cli.State,
			"service_dir":      svcDir,
			"listener":         a.svc.Listener.Status(),
			"share":            a.svc.Share.Status(),
			"notice":           noticeVal,
			"pool_registry":    a.svc.Pools.statusView(),
			"pool_journal":     a.svc.Pools.journalView(),
			"running_job":      a.svc.Jobs.RunningID(),
			"running_job_info": a.svc.Jobs.RunningJob(),
		},
	}
	core, err := a.svc.Cli.RunWithOptions(RunOptions{Timeout: 60 * time.Second}, "status")
	if err != nil {
		var ce *CliError
		if errors.As(err, &ce) && ce.Payload != nil {
			out["core_error"] = ce.Payload
		} else if errors.As(err, &ce) {
			out["core_error"] = map[string]any{"error": ce.Code, "message": ce.Error()}
		} else {
			out["core_error"] = map[string]any{"error": "cli_failed", "message": err.Error()}
		}
	} else {
		// Member directories of shared directories are grouped under their pool.
		a.svc.Pools.groupStatus(core)
		out["core"] = core
	}
	WriteJSON(w, 200, out, nil, adminBaseHeaders)
}

func (a *AdminServer) apiInsights(w http.ResponseWriter) {
	out := map[string]any{}
	core, err := a.svc.Cli.RunWithOptions(RunOptions{Timeout: 60 * time.Second}, "insights")
	if err != nil {
		var ce *CliError
		if errors.As(err, &ce) && ce.Payload != nil {
			out["core_error"] = ce.Payload
		} else if errors.As(err, &ce) {
			out["core_error"] = map[string]any{"error": ce.Code, "message": ce.Error()}
		} else {
			out["core_error"] = map[string]any{"error": "cli_failed", "message": err.Error()}
		}
	} else {
		// A shared directory is shown once, as the sum of its members.
		a.svc.Pools.groupInsights(core)
		out["core"] = core
	}
	WriteJSON(w, 200, out, nil, adminBaseHeaders)
}

func reqString(body map[string]any, key string) (string, *HTTPError) {
	s, ok := body[key].(string)
	if !ok || s == "" {
		return "", NewHTTPError(400, "invalid_argument", key+" is required", nil)
	}
	return s, nil
}

func reqCoreID(body map[string]any, key string) (string, *HTTPError) {
	s, herr := reqString(body, key)
	if herr != nil {
		return "", herr
	}
	if !coreIDRe.MatchString(s) {
		return "", NewHTTPError(400, "invalid_argument", key+" must be a 32-character lowercase hex id", nil)
	}
	return s, nil
}

func (a *AdminServer) apiRegister(w http.ResponseWriter, body map[string]any) {
	p, herr := reqString(body, "path")
	if herr != nil {
		WriteHTTPError(w, herr, adminBaseHeaders)
		return
	}
	if !filepath.IsAbs(p) {
		WriteHTTPError(w, NewHTTPError(400, "invalid_argument", "store path must be absolute", nil), adminBaseHeaders)
		return
	}
	if _, err := CheckArg(p, "path"); err != nil {
		a.writeCLIError(w, err)
		return
	}
	if a.svc.Layout != nil && !a.svc.Layout.StoreRegistrableOrMissing(p) {
		WriteHTTPError(w, NewHTTPError(403, "outside_fixture",
			"store path must be a canonical directory allowed by this daemon (no symlinks)", nil), adminBaseHeaders)
		return
	}
	if !a.checkCatalogGuard(w) {
		return
	}
	res, err := a.svc.Cli.Run("register", p)
	if err != nil {
		a.writeCLIError(w, err)
		return
	}
	WriteJSON(w, 200, res, nil, adminBaseHeaders)
}

func (a *AdminServer) apiRemoveStore(w http.ResponseWriter, body map[string]any) {
	id, herr := reqCoreID(body, "id")
	if herr != nil {
		WriteHTTPError(w, herr, adminBaseHeaders)
		return
	}
	if confirmed, _ := body["confirm"].(bool); !confirmed {
		WriteHTTPError(w, NewHTTPError(400, "confirmation_required", "set confirm: true to remove a store", nil), adminBaseHeaders)
		return
	}
	if !a.checkCatalogGuard(w) {
		return
	}
	res, err := a.svc.Cli.Run("unregister", id)
	if err != nil {
		a.writeCLIError(w, err)
		return
	}
	WriteJSON(w, 200, res, nil, adminBaseHeaders)
}

func (a *AdminServer) apiMkdir(w http.ResponseWriter, body map[string]any) {
	shared, herr := createMode(body)
	if herr != nil {
		WriteHTTPError(w, herr, adminBaseHeaders)
		return
	}
	if !a.checkCatalogGuard(w) {
		return
	}
	if shared {
		res, herr := a.svc.Pools.createFromBody(context.Background(), body)
		if herr != nil {
			WriteHTTPError(w, herr, adminBaseHeaders)
			return
		}
		WriteJSON(w, 200, res, nil, adminBaseHeaders)
		return
	}
	name, herr := reqString(body, "name")
	if herr != nil {
		WriteHTTPError(w, herr, adminBaseHeaders)
		return
	}
	if _, err := CheckArg(name, "name"); err != nil {
		a.writeCLIError(w, err)
		return
	}
	if herr := a.svc.Pools.checkPlainDirName(name); herr != nil {
		WriteHTTPError(w, herr, adminBaseHeaders)
		return
	}
	rep, ok := jsonInt(body["replicas"])
	if !ok || rep < 1 || rep > 64 {
		WriteHTTPError(w, NewHTTPError(400, "invalid_argument", "replicas must be an integer 1-64", nil), adminBaseHeaders)
		return
	}
	a.svc.dataMu.Lock()
	res, err := a.svc.Cli.Run("mkdir", name, strconv.FormatInt(rep, 10))
	a.svc.dataMu.Unlock()
	if err != nil {
		a.writeCLIError(w, err)
		return
	}
	WriteJSON(w, 200, res, nil, adminBaseHeaders)
}

func (a *AdminServer) apiCancelJob(w http.ResponseWriter, id string) {
	j, found, err := a.svc.Jobs.Cancel(id)
	if !found {
		WriteHTTPError(w, NewHTTPError(404, "not_found", "operation not found", nil), adminBaseHeaders)
		return
	}
	if errors.Is(err, ErrJobNotRunning) {
		WriteHTTPError(w, NewHTTPError(409, "conflict", "operation is not running", nil), adminBaseHeaders)
		return
	}
	WriteJSON(w, 200, j, nil, adminBaseHeaders)
}

func (a *AdminServer) submitJob(w http.ResponseWriter, kind string, params map[string]any, command string, args ...string) {
	if a.svc.Layout != nil {
		if why, err := a.svc.Layout.CheckCatalog(a.svc.Cli); err == nil && why != "" {
			WriteHTTPError(w, NewHTTPError(403, "outside_fixture", why, nil), adminBaseHeaders)
			return
		}
	}
	job, err := a.svc.Jobs.Submit(kind, params, func(ctx context.Context, report func(JobProgress)) (any, error) {
		if a.svc.Layout != nil {
			if why, cerr := a.svc.Layout.CheckCatalog(a.svc.Cli); cerr == nil && why != "" {
				return nil, &CliError{Code: "outside_fixture", Msg: why}
			}
		}
		return a.svc.Cli.RunWithOptions(RunOptions{
			Ctx:               ctx,
			Timeout:           a.svc.MaintTimeout,
			NoTimeout:         a.svc.MaintTimeout <= 0,
			OnProgress:        report,
			KillOnParentDeath: true,
		}, command, args...)
	})
	if err != nil {
		if errors.Is(err, ErrJobsClosed) {
			WriteHTTPError(w, NewHTTPError(503, "shutting_down", "the service is shutting down", nil), adminBaseHeaders)
			return
		}
		if errors.Is(err, ErrJobPersist) {
			WriteHTTPError(w, NewHTTPError(500, "internal_error", "cannot save the job history", nil), adminBaseHeaders)
			return
		}
		he := NewHTTPError(409, "busy", "another maintenance operation is running", nil)
		if rid := a.svc.Jobs.RunningID(); rid != nil {
			he.Extra["running_job"] = *rid
		}
		WriteHTTPError(w, he, adminBaseHeaders)
		return
	}
	WriteJSON(w, 202, job, nil, adminBaseHeaders)
}

func (a *AdminServer) apiRepair(w http.ResponseWriter, body map[string]any) {
	d, herr := reqCoreID(body, "dir")
	if herr != nil {
		WriteHTTPError(w, herr, adminBaseHeaders)
		return
	}
	a.submitJob(w, "repair", map[string]any{"dir": d}, "repair", d)
}

func (a *AdminServer) apiRebalance(w http.ResponseWriter, body map[string]any) {
	d, herr := reqCoreID(body, "dir")
	if herr != nil {
		WriteHTTPError(w, herr, adminBaseHeaders)
		return
	}
	oldS, herr := reqString(body, "old_store")
	if herr != nil {
		WriteHTTPError(w, herr, adminBaseHeaders)
		return
	}
	newS, herr := reqString(body, "new_store")
	if herr != nil {
		WriteHTTPError(w, herr, adminBaseHeaders)
		return
	}
	if !coreIDRe.MatchString(oldS) || !coreIDRe.MatchString(newS) {
		WriteHTTPError(w, NewHTTPError(400, "invalid_argument", "invalid store id", nil), adminBaseHeaders)
		return
	}
	if oldS == newS {
		WriteHTTPError(w, NewHTTPError(400, "invalid_argument", "old and new store must differ", nil), adminBaseHeaders)
		return
	}
	a.submitJob(w, "rebalance", map[string]any{"dir": d, "old_store": oldS, "new_store": newS}, "rebalance", d, oldS, newS)
}

func (a *AdminServer) apiCleanupApply(w http.ResponseWriter, body map[string]any) {
	plan, herr := reqCoreID(body, "plan_id")
	if herr != nil {
		WriteHTTPError(w, herr, adminBaseHeaders)
		return
	}
	if c, ok := body["confirm"].(bool); !ok || !c {
		WriteHTTPError(w, NewHTTPError(400, "confirmation_required", "set confirm: true to apply a cleanup plan", nil), adminBaseHeaders)
		return
	}
	a.submitJob(w, "cleanup-apply", map[string]any{"plan_id": plan}, "cleanup-apply", plan)
}

func (a *AdminServer) apiRebuild(w http.ResponseWriter, body map[string]any) {
	rawPaths, ok := body["store_paths"].([]any)
	if !ok || len(rawPaths) == 0 || len(rawPaths) > 64 {
		WriteHTTPError(w, NewHTTPError(400, "invalid_argument", "store_paths must be a non-empty list", nil), adminBaseHeaders)
		return
	}
	paths := make([]string, 0, len(rawPaths))
	for _, item := range rawPaths {
		p, ok := item.(string)
		if !ok || !filepath.IsAbs(p) {
			WriteHTTPError(w, NewHTTPError(400, "invalid_argument", "store paths must be absolute", nil), adminBaseHeaders)
			return
		}
		if _, err := CheckArg(p, "store path"); err != nil {
			a.writeCLIError(w, err)
			return
		}
		if a.svc.Layout != nil && !a.svc.Layout.StoreRegistrableOrMissing(p) {
			WriteHTTPError(w, NewHTTPError(403, "outside_fixture",
				"store path must be a canonical directory allowed by this daemon (no symlinks)", nil), adminBaseHeaders)
			return
		}
		paths = append(paths, p)
	}
	var rb [4]byte
	_, _ = rand.Read(rb[:])
	stamp := time.Now().UTC().Format("20060102T150405Z")
	name := fmt.Sprintf("cand-%s-%s.db", stamp, hex.EncodeToString(rb[:]))
	cand := filepath.Join(a.svc.CandidatesDir, name)
	args := append([]string{cand}, paths...)
	a.submitJob(w, "rebuild", map[string]any{"candidate": name, "store_paths": paths}, "rebuild", args...)
}

func (a *AdminServer) candidatePath(raw any) (string, *HTTPError) {
	name, ok := raw.(string)
	if !ok || !candidateRe.MatchString(name) {
		return "", NewHTTPError(400, "invalid_argument", "invalid candidate name", nil)
	}
	p := filepath.Join(a.svc.CandidatesDir, name)
	st, err := os.Lstat(p)
	if err != nil || !st.Mode().IsRegular() {
		return "", NewHTTPError(404, "not_found", "candidate not found", nil)
	}
	return p, nil
}

func (a *AdminServer) apiCandidates(w http.ResponseWriter) {
	entries, err := os.ReadDir(a.svc.CandidatesDir)
	if err != nil {
		WriteHTTPError(w, NewHTTPError(500, "io_error", err.Error(), nil), adminBaseHeaders)
		return
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if candidateRe.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	items := make([]map[string]any, 0, len(names))
	for _, name := range names {
		full := filepath.Join(a.svc.CandidatesDir, name)
		if st, err := os.Lstat(full); err == nil && st.Mode().IsRegular() {
			meta := bridge.InspectCandidate(full)
			item := map[string]any{
				"name":        name,
				"size":        st.Size(),
				"modified":    st.ModTime().UTC().Format(time.RFC3339),
				"readable":    meta.Readable,
				"store_count": meta.StoreCount,
				"dir_count":   meta.DirCount,
			}
			if meta.CatalogID != "" {
				item["catalog_id"] = meta.CatalogID
			}
			if meta.Complete != nil {
				item["complete"] = *meta.Complete
			}
			if meta.RebuiltAt != nil {
				item["rebuilt_at"] = *meta.RebuiltAt
			}
			if len(meta.DirStates) > 0 {
				item["dir_states"] = meta.DirStates
			}
			items = append(items, item)
		}
	}
	WriteJSON(w, 200, map[string]any{"candidates": items}, nil, adminBaseHeaders)
}

func (a *AdminServer) apiPromote(w http.ResponseWriter, body map[string]any) {
	p, herr := a.candidatePath(body["candidate"])
	if herr != nil {
		WriteHTTPError(w, herr, adminBaseHeaders)
		return
	}
	if body["confirm"] != "PROMOTE" {
		WriteHTTPError(w, NewHTTPError(400, "confirmation_required", `type "PROMOTE" to confirm`, nil), adminBaseHeaders)
		return
	}
	a.submitJob(w, "promote", map[string]any{"candidate": filepath.Base(p)}, "promote", p)
}

func (a *AdminServer) apiDiscard(w http.ResponseWriter, body map[string]any) {
	var herr *HTTPError
	var rmErr error
	err := a.svc.Jobs.WithExclusiveMaintenance(func() error {
		var p string
		p, herr = a.candidatePath(body["candidate"])
		if herr != nil {
			return nil
		}
		rmErr = os.Remove(p)
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrJobsClosed) {
			WriteHTTPError(w, NewHTTPError(503, "shutting_down", "the service is shutting down", nil), adminBaseHeaders)
			return
		}
		he := NewHTTPError(409, "busy", "cannot discard a candidate while a maintenance operation is running", nil)
		if rid := a.svc.Jobs.RunningID(); rid != nil {
			he.Extra["running_job"] = *rid
		}
		WriteHTTPError(w, he, adminBaseHeaders)
		return
	}
	if herr != nil {
		WriteHTTPError(w, herr, adminBaseHeaders)
		return
	}
	if rmErr != nil {
		WriteHTTPError(w, NewHTTPError(500, "io_error", rmErr.Error(), nil), adminBaseHeaders)
		return
	}
	WriteJSON(w, 200, map[string]any{"ok": true}, nil, adminBaseHeaders)
}

func (a *AdminServer) handleBinList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		WriteHTTPError(w, NewHTTPError(405, "method_not_allowed", "method_not_allowed", map[string]string{"Allow": "GET"}), adminBaseHeaders)
		return
	}
	res, err := a.svc.Cli.RunWithOptions(RunOptions{Timeout: 120 * time.Second}, "trash-list")
	if err != nil {
		WriteHTTPError(w, CLIHTTPError(err), adminBaseHeaders)
		return
	}
	rawItems, ok := res["items"].([]any)
	if !ok {
		WriteHTTPError(w, NewHTTPError(500, "cli_bad_output", "core trash-list did not return items", nil), adminBaseHeaders)
		return
	}
	items := make([]map[string]any, 0, len(rawItems))
	for _, it := range rawItems {
		if m, ok := it.(map[string]any); ok {
			items = append(items, m)
		}
	}
	// Items of member directories are shown as items of their shared directory; the items of one
	// operation are one row, and a deleted shared directory is one row (pool_bin.go).
	items = a.svc.Pools.binRows(r.Context(), items)
	WriteJSON(w, 200, map[string]any{"items": items}, nil, adminBaseHeaders)
}

func (a *AdminServer) handleBinBrowse(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		WriteHTTPError(w, NewHTTPError(405, "method_not_allowed", "method_not_allowed", map[string]string{"Allow": "GET"}), adminBaseHeaders)
		return
	}
	if !coreIDRe.MatchString(id) {
		WriteHTTPError(w, NewHTTPError(400, "invalid_argument", "invalid bin item id", nil), adminBaseHeaders)
		return
	}
	p, herr := parseBrowseQuery(rawRequestQuery(r), true)
	if herr != nil {
		WriteHTTPError(w, herr, adminBaseHeaders)
		return
	}
	if res, handled, herr := a.svc.Pools.binBrowse(r.Context(), id, p); handled {
		if herr != nil {
			WriteHTTPError(w, herr, adminBaseHeaders)
			return
		}
		WriteJSON(w, 200, res, nil, adminBaseHeaders)
		return
	}
	args := []string{id}
	if p != "" {
		args = append(args, p)
	}
	res, err := a.svc.Cli.Run("trash-browse", args...)
	if err != nil {
		WriteHTTPError(w, CLIHTTPError(err), adminBaseHeaders)
		return
	}
	if _, ok := res["entries"].([]any); !ok {
		WriteHTTPError(w, NewHTTPError(500, "cli_bad_output", "core trash-browse did not return entries", nil), adminBaseHeaders)
		return
	}
	WriteJSON(w, 200, res, nil, adminBaseHeaders)
}

func (a *AdminServer) handleBinMutation(w http.ResponseWriter, r *http.Request, op string) {
	if r.Method != http.MethodPost {
		WriteHTTPError(w, NewHTTPError(405, "method_not_allowed", "method_not_allowed", map[string]string{"Allow": "POST"}), adminBaseHeaders)
		return
	}
	body, herr := ReadJSONBody(r, false)
	if herr != nil {
		WriteHTTPError(w, herr, adminBaseHeaders)
		return
	}
	if confirmed, _ := body["confirm"].(bool); op != "restore" && !confirmed {
		WriteHTTPError(w, NewHTTPError(400, "confirmation_required", "set confirm: true to permanently delete bin items", nil), adminBaseHeaders)
		return
	}
	if _, hasID := body["id"]; op == "empty" && hasID {
		WriteHTTPError(w, NewHTTPError(400, "invalid_argument", "use /admin/bin/purge to permanently delete a single item", nil), adminBaseHeaders)
		return
	}
	var args []string
	if op != "empty" {
		item, herr := reqString(body, "id")
		if herr != nil {
			WriteHTTPError(w, herr, adminBaseHeaders)
			return
		}
		if !binIDRe.MatchString(item) {
			WriteHTTPError(w, NewHTTPError(400, "invalid_argument", "invalid bin item id", nil), adminBaseHeaders)
			return
		}
		args = append(args, item)
		// A row of a shared directory: a deleted shared directory, the items of one operation, or
		// one item of a member. The pool layer restores or purges it (pool_bin.go).
		var res map[string]any
		var handled bool
		if op == "restore" {
			name := ""
			if raw, has := body["name"]; has && raw != nil {
				s, ok := raw.(string)
				if !ok || s == "" {
					WriteHTTPError(w, NewHTTPError(400, "invalid_argument", "name must be a non-empty string", nil), adminBaseHeaders)
					return
				}
				name = s
			}
			res, handled, herr = a.svc.Pools.binRestore(context.Background(), item, name)
		} else {
			res, handled, herr = a.svc.Pools.binPurge(context.Background(), item)
		}
		if handled {
			if herr != nil {
				WriteHTTPError(w, herr, adminBaseHeaders)
				return
			}
			WriteJSON(w, 200, res, nil, adminBaseHeaders)
			return
		}
	}
	poolsPurged := 0
	if op == "empty" {
		// Deleted shared directories are deleted permanently through the pool layer first.
		var herr *HTTPError
		if poolsPurged, herr = a.svc.Pools.binEmptyPrepare(context.Background()); herr != nil {
			WriteHTTPError(w, herr, adminBaseHeaders)
			return
		}
	}
	a.svc.dataMu.Lock()
	res, err := a.svc.Cli.RunWithOptions(RunOptions{Timeout: 120 * time.Second}, "trash-"+op, args...)
	a.svc.dataMu.Unlock()
	if err != nil {
		WriteHTTPError(w, CLIHTTPError(err), adminBaseHeaders)
		return
	}
	if op == "empty" {
		a.svc.Pools.binEmptyDone()
		if poolsPurged > 0 {
			res["shared_directories_purged"] = poolsPurged
		}
	}
	WriteJSON(w, 200, res, nil, adminBaseHeaders)
}
