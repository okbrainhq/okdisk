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
// --state, --cli and --service-dir are required; there are no defaults that
// could point at real data.
//
// The first stdout line is http://127.0.0.1:PORT/ once the port is serving.
// SIGTERM or SIGINT drains in-flight requests (up to 10 s) and exits 0.
package main

import (
	"flag"
	"fmt"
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
)

// readOnly forwards /api/insights unchanged and sends every other request
// through the real handler at a path it does not route.
type readOnly struct{ real http.Handler }

func (h readOnly) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.RequestURI
	if !strings.HasPrefix(p, "/") {
		p = r.URL.EscapedPath()
	}
	p, _, _ = strings.Cut(p, "?")
	if p == insightsPath {
		h.real.ServeHTTP(w, r)
		return
	}
	r2 := r.Clone(r.Context())
	r2.RequestURI = blockedPath
	r2.URL = &url.URL{Path: blockedPath}
	h.real.ServeHTTP(w, r2)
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

	fs := flag.NewFlagSet("okdisk-go-insights", flag.ContinueOnError)
	state := fs.String("state", "", "okdiskctl state directory of the fixture (required, absolute)")
	cliPath := fs.String("cli", "", "okdiskctl binary (required, absolute)")
	svcDir := fs.String("service-dir", "", "new or empty private service directory (required, absolute)")
	if err := fs.Parse(os.Args[1:]); err != nil {
		os.Exit(2)
	}
	if fs.NArg() != 0 {
		fail(2, "unexpected arguments: %v", fs.Args())
	}
	for name, v := range map[string]string{"--state": *state, "--cli": *cliPath, "--service-dir": *svcDir} {
		if v == "" || !filepath.IsAbs(v) {
			fail(2, "%s must be an absolute path", name)
		}
	}
	if st, err := os.Stat(*state); err != nil || !st.IsDir() {
		fail(2, "--state %s is not a directory", *state)
	}

	cli, err := server.NewCli(*cliPath, *state, 60*time.Second, 8)
	if err != nil {
		fail(2, "%v", err)
	}
	if !cli.Available() {
		fail(2, "okdiskctl not executable at %s", cli.Binary)
	}
	svc, err := server.NewService(server.ServiceOptions{
		Cli:            cli,
		ServiceDir:     *svcDir,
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
	admin.Server.Handler = readOnly{real: admin}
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
