package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"okdisk/server"
)

func main() {
	// Fast internal helper mode for RLIMIT_FSIZE-bounded downloads (replaces prlimit / _fsize_exec.py).
	if len(os.Args) >= 2 && os.Args[1] == "--internal-fsize-exec" {
		os.Exit(server.RunFsizeExec(os.Args[2:]))
	}

	// Register SIGTERM/SIGINT handler as early as possible for clean startup cancellation.
	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	var stopCount atomic.Int32
	stopNotify := make(chan struct{}, 4)
	go func() {
		for range sigCh {
			stopCount.Add(1)
			select {
			case stopNotify <- struct{}{}:
			default:
			}
		}
	}()

	syscall.Umask(0o077)

	fs := flag.NewFlagSet("okdiskd", flag.ExitOnError)
	statePath := fs.String("state", "", "Path to the OKDisk core state directory")
	cliPath := fs.String("cli", "", "Path to okdiskctl (default: sibling of okdiskd or build/okdiskctl)")
	serviceDir := fs.String("service-dir", "", "Private service state directory (default: <state>.service)")
	adminPort := fs.Int("admin-port", 8770, "Loopback port for the admin site (default: 8770)")
	cliTimeout := fs.Float64("cli-timeout", 600.0, "Per-CLI-command timeout in seconds")
	maintTimeout := fs.Float64("maint-timeout", 0.0, "Timeout in seconds for maintenance jobs (0 = no timeout)")
	maxTransfers := fs.Int("max-transfers", 8, "Maximum concurrent uploads/downloads")
	maxTempBytes := fs.Int64("max-temp-bytes", 8<<30, "Maximum bytes reserved in temp dir")
	diskReserve := fs.Int64("disk-reserve", 256<<20, "Minimum free bytes to leave on temp filesystem")
	printLoginURL := fs.Bool("print-login-url", false, "Obsolete no-op flag kept for compatibility")
	shutdownGrace := fs.Float64("shutdown-grace", 30.0, "Seconds to wait for in-flight requests and jobs on SIGTERM/SIGINT")
	logLevel := fs.String("log-level", "INFO", "Log level")

	if err := fs.Parse(os.Args[1:]); err != nil {
		os.Exit(2)
	}
	_ = logLevel
	if *statePath == "" {
		fmt.Fprintln(os.Stderr, "okdiskd: --state is required")
		os.Exit(2)
	}
	if *adminPort < 0 || *adminPort > 65535 {
		fmt.Fprintln(os.Stderr, "okdiskd: --admin-port must be 0-65535")
		os.Exit(2)
	}

	resolvedCLI := *cliPath
	if resolvedCLI == "" {
		if exe, err := os.Executable(); err == nil {
			if realExe, err := filepath.EvalSymlinks(exe); err == nil {
				cand := filepath.Join(filepath.Dir(realExe), "okdiskctl")
				if st, err := os.Stat(cand); err == nil && st.Mode().IsRegular() {
					resolvedCLI = cand
				}
			}
		}
		if resolvedCLI == "" {
			resolvedCLI = "build/okdiskctl"
		}
	}

	resolvedSvcDir := *serviceDir
	if resolvedSvcDir == "" {
		resolvedSvcDir = filepath.Clean(*statePath) + ".service"
	}

	if *printLoginURL {
		log.Printf("WARNING okdisk.daemon: --print-login-url is obsolete (login was removed); ignoring")
	}

	if stopCount.Load() > 0 {
		os.Exit(0)
	}

	cli, err := server.NewCli(resolvedCLI, *statePath, time.Duration(*cliTimeout*float64(time.Second)), *maxTransfers)
	if err != nil {
		fmt.Fprintf(os.Stderr, "okdiskd: %v\n", err)
		os.Exit(2)
	}

	var maintTimeoutDur time.Duration
	if *maintTimeout > 0 {
		maintTimeoutDur = time.Duration(*maintTimeout * float64(time.Second))
	}

	svc, err := server.NewService(server.ServiceOptions{
		Cli:            cli,
		ServiceDir:     resolvedSvcDir,
		AdminPort:      *adminPort,
		MaxTransfers:   *maxTransfers,
		MaxTempBytes:   *maxTempBytes,
		DiskReserve:    *diskReserve,
		MaxConnections: 64,
		MaintTimeout:   maintTimeoutDur,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "okdiskd: %v\n", err)
		os.Exit(2)
	}
	defer svc.Close()

	if stopCount.Load() > 0 {
		os.Exit(0)
	}

	adminSrv, err := server.NewAdminServer(svc, *adminPort)
	if err != nil {
		fmt.Fprintf(os.Stderr, "okdiskd: cannot bind admin site on 127.0.0.1:%d: %v\n", *adminPort, err)
		os.Exit(2)
	}
	adminSrv.Start()

	if stopCount.Load() == 0 {
		svc.Listener.StartFromConfig()
	}
	if stopCount.Load() == 0 {
		svc.Share.StartFromConfig()
	}

	if stopCount.Load() == 0 {
		url := fmt.Sprintf("http://127.0.0.1:%d/", adminSrv.Port())
		fmt.Printf("okdiskd: admin site %s\n", url)
		_ = os.Stdout.Sync()
		log.Printf("INFO okdisk.daemon: admin site listening on %s (loopback only, no login)", url)
		if !cli.Available() {
			log.Printf("WARNING okdisk.daemon: okdiskctl not found at %s (build it or pass --cli)", cli.Binary)
		}
	}

	// Wait for first shutdown signal.
	if stopCount.Load() == 0 {
		<-stopNotify
	}

	grace := time.Duration(*shutdownGrace * float64(time.Second))
	if grace < 0 {
		grace = 0
	}
	exitCode := drainDaemon(adminSrv, svc, grace, &stopCount, stopNotify)
	svc.Close()
	os.Exit(exitCode)
}

func drainDaemon(adminSrv *server.AdminServer, svc *server.Service, grace time.Duration, stopCount *atomic.Int32, stopNotify <-chan struct{}) int {
	log.Printf("INFO okdisk.daemon: shutting down (draining up to %.1fs)", grace.Seconds())

	// Stop admitting new requests & jobs, cut off uploads still reading their body,
	// and close listening sockets immediately.
	svc.Jobs.Close()
	adminSrv.BeginDrain()
	userServers := svc.Listener.Drain()

	allServers := make([]*server.BoundedHTTPServer, 0, 1+len(userServers))
	allServers = append(allServers, adminSrv.BoundedHTTPServer)
	allServers = append(allServers, userServers...)

	deadline := time.Now().Add(grace)

	// Drain WebDAV share in parallel.
	shareDone := make(chan struct{})
	go func() {
		defer close(shareDone)
		svc.Share.Drain(deadline)
	}()

	// Wait for all HTTP servers + running job, unless a second signal skips the drain.
	for {
		if stopCount.Load() >= 2 {
			log.Printf("WARNING okdisk.daemon: second signal received; skipping drain")
			break
		}
		activeReqs := 0
		for _, s := range allServers {
			activeReqs += s.ActiveRequests()
		}
		jobRunning := svc.Jobs.RunningID() != nil
		if activeReqs == 0 && !jobRunning {
			// Ensure all listeners finished shutting down cleanly.
			for _, s := range allServers {
				_ = s.WaitDrain(deadline)
			}
			select {
			case <-shareDone:
			case <-time.After(time.Until(deadline)):
			}
			log.Printf("INFO okdisk.daemon: drained cleanly")
			return 0
		}
		if time.Now().After(deadline) {
			break
		}
		select {
		case <-stopNotify:
		case <-time.After(25 * time.Millisecond):
		}
	}

	abandoned := 0
	for _, s := range allServers {
		abandoned += s.ActiveRequests()
		s.CloseNow()
	}
	jobRunning := svc.Jobs.RunningID() != nil
	if abandoned > 0 {
		log.Printf("WARNING okdisk.daemon: abandoning %d in-flight request(s)", abandoned)
	}
	if jobRunning {
		log.Printf("WARNING okdisk.daemon: terminating running maintenance job before exit")
		svc.Jobs.CancelRunning()
		if !svc.Jobs.Wait(time.Now().Add(3 * time.Second)) {
			log.Printf("WARNING okdisk.daemon: maintenance job did not exit within 3s after cancellation")
		}
	}
	return 1
}
