// okdisk-go-insights is the Go baseline for the OkDisk Insights comparison in
// pilot/compare. It serves the production admin site (server.NewService,
// server.NewAdminServer, AdminServer.ServeHTTP) with the production okdiskctl
// CLI, bound to an ephemeral port on 127.0.0.1, and changes one thing only:
// every request whose path is not exactly /api/insights is re-addressed to a
// path the admin site does not route, so it still passes through all the real
// guards (admission, OPTIONS, framing, Host/Origin/Sec-Fetch-Site, admin
// header) and ends in the real 404. Nothing that writes can be reached.
//
// It never starts the user listener, the WebDAV share or any job. All three of
// --fixture, --cli and --service-dir are required and have no defaults.
// --fixture takes only a pilot fixture ROOT made by pilot/fixture.sh, with the
// same checks as the C pilot (canonical path without symlinks, ROOT and
// ROOT/state private and owned by this user, exact marker file), re-checked on
// every /api/insights request; there is no --state, so it cannot be pointed at
// an arbitrary okdiskctl state. --service-dir must be new and outside ROOT.
//
// Limits are matched to the C pilot where the production code allows: 4 CLI
// slots (the pilot's 4 OkCore workers), 32 connections (both defaults). See
// docs/insights-bench.md for the differences that remain.
//
// The first stdout line is http://127.0.0.1:PORT/ once the port is serving.
// SIGTERM or SIGINT drains in-flight requests (up to 10 s) and exits 0.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"okdisk/server"
)

const (
	insightsPath = "/api/insights"
	blockedPath  = "/__okdisk_pilot_compare_not_served__"

	// Matched to pilot/insights/main.c: PILOT_WORKERS 4 (each worker waits on one CLI call)
	// and CLI_TIMEOUT_MS_DEFAULT 10 s. apiInsights passes its own 60 s deadline, so cliTimeout
	// only applies to CLI calls that do not set one (none on this path).
	cliSlots   = 4
	cliTimeout = 10 * time.Second
)

// readOnly forwards /api/insights unchanged (after re-checking the fixture, as
// the C pilot does per request) and sends every other request through the real
// handler at a path it does not route.
type readOnly struct {
	real http.Handler
	fx   *fixture // checked once in main before serving; later checks only read it
}

func (h readOnly) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.RequestURI
	if !strings.HasPrefix(p, "/") {
		p = r.URL.EscapedPath()
	}
	p, _, _ = strings.Cut(p, "?")
	if p == insightsPath {
		if err := h.fx.check(); err != nil {
			fmt.Fprintf(os.Stderr, "okdisk-go-insights: refusing request: %v\n", err)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "fixture_invalid", "message": err.Error()})
			return
		}
		h.real.ServeHTTP(w, r)
		return
	}
	r2 := r.Clone(r.Context())
	r2.RequestURI = blockedPath
	r2.URL = &url.URL{Path: blockedPath}
	h.real.ServeHTTP(w, r2)
}

type config struct{ root, cli, serviceDir string }

// parseArgs: exactly --fixture ROOT --cli CLI --service-dir DIR, all absolute. The fixture
// itself is checked by fixture.check; here only the service directory: it must not exist yet
// and must not overlap ROOT, so nothing the service writes lands in the fixture.
func parseArgs(args []string) (config, error) {
	var c config
	fs := flag.NewFlagSet("okdisk-go-insights", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&c.root, "fixture", "", "pilot fixture ROOT made by pilot/fixture.sh (required, absolute)")
	fs.StringVar(&c.cli, "cli", "", "okdiskctl binary (required, absolute)")
	fs.StringVar(&c.serviceDir, "service-dir", "", "new private service directory outside ROOT (required, absolute)")
	if err := fs.Parse(args); err != nil {
		return c, fmt.Errorf("%v (usage: --fixture ROOT --cli CLI --service-dir DIR)", err)
	}
	if fs.NArg() != 0 {
		return c, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	seen := map[string]bool{} // like the C pilot, refuse an option given twice
	for _, a := range args {
		if name, _, _ := strings.Cut(strings.TrimLeft(a, "-"), "="); strings.HasPrefix(a, "-") {
			if seen[name] {
				return c, fmt.Errorf("--%s given twice", name)
			}
			seen[name] = true
		}
	}
	for _, v := range [][2]string{{"--fixture", c.root}, {"--cli", c.cli}, {"--service-dir", c.serviceDir}} {
		if v[1] == "" || !filepath.IsAbs(v[1]) {
			return c, fmt.Errorf("%s must be an absolute path", v[0])
		}
	}
	if filepath.Clean(c.serviceDir) != c.serviceDir {
		return c, fmt.Errorf("--service-dir must be a clean path: %s", c.serviceDir)
	}
	if _, err := os.Lstat(c.serviceDir); err == nil || !os.IsNotExist(err) {
		return c, fmt.Errorf("--service-dir must not exist yet: %s", c.serviceDir)
	}
	svc, err := realParent(c.serviceDir)
	if err != nil {
		return c, fmt.Errorf("--service-dir parent: %v", err)
	}
	if root := filepath.Clean(c.root); isWithin(svc, root) || isWithin(root, svc) {
		return c, fmt.Errorf("--service-dir %s must be outside the fixture %s", c.serviceDir, c.root)
	}
	return c, nil
}

func fail(code int, format string, args ...any) {
	fmt.Fprintf(os.Stderr, "okdisk-go-insights: "+format+"\n", args...)
	os.Exit(code)
}

func main() {
	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	dieWithParent()
	syscall.Umask(0o077)

	cfg, err := parseArgs(os.Args[1:])
	if err != nil {
		fail(2, "%v", err)
	}
	fx := newFixture(cfg.root)
	if err := fx.check(); err != nil {
		fail(2, "refusing --fixture: %v", err)
	}

	cli, err := server.NewCli(cfg.cli, fx.state, cliTimeout, cliSlots)
	if err != nil {
		fail(2, "%v", err)
	}
	if !cli.Available() {
		fail(2, "okdiskctl not executable at %s", cli.Binary)
	}
	svc, err := server.NewService(server.ServiceOptions{
		Cli:            cli,
		ServiceDir:     cfg.serviceDir,
		MaxTransfers:   8,
		MaxConnections: 64,
	})
	if err != nil {
		fail(2, "%v", err)
	}
	admin, err := server.NewAdminServer(svc, 0)
	if err != nil {
		svc.Close()
		fail(2, "cannot bind 127.0.0.1: %v", err)
	}
	if admin.Host() != "127.0.0.1" || admin.Port() <= 0 {
		admin.CloseNow()
		svc.Close()
		fail(2, "unexpected listen address %s:%d", admin.Host(), admin.Port())
	}
	admin.Server.Handler = readOnly{real: admin, fx: fx}
	admin.Start()
	fmt.Printf("http://127.0.0.1:%d/\n", admin.Port())
	_ = os.Stdout.Sync()

	<-sigCh

	// Same order as okdiskd's drain: stop jobs, stop accepting, wait for requests.
	svc.Jobs.Close()
	admin.BeginDrain()
	deadline := time.Now().Add(10 * time.Second)
	for admin.ActiveRequests() > 0 && time.Now().Before(deadline) {
		select {
		case <-sigCh:
			deadline = time.Now()
		case <-time.After(20 * time.Millisecond):
		}
	}
	code := 0
	if !admin.WaitDrain(deadline) {
		fmt.Fprintf(os.Stderr, "okdisk-go-insights: abandoned %d in-flight request(s)\n", admin.ActiveRequests())
		admin.CloseNow()
		code = 1
	}
	svc.Close()
	os.Exit(code)
}
