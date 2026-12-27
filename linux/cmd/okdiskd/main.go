package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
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

	if len(os.Args) <= 1 {
		fmt.Fprintln(os.Stderr, "usage: okdiskd --state DIR [--existing] [--service-dir DIR] [--cli PATH] [--admin-port PORT]")
		fmt.Fprintln(os.Stderr, "       okdiskd --fixture ROOT [--cli PATH] [--port PORT] [--max-upload BYTES]")
		os.Exit(2)
	}

	fs := flag.NewFlagSet("okdiskd", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: okdiskd --state DIR [--existing] [--service-dir DIR] [--cli PATH] [--admin-port PORT]")
		fmt.Fprintln(os.Stderr, "       okdiskd --fixture ROOT [--cli PATH] [--port PORT] [--max-upload BYTES]")
		fs.PrintDefaults()
	}
	fixtureRoot := fs.String("fixture", "", "Serve a disposable pilot fixture root on one loopback port")
	existingMode := fs.Bool("existing", false, "Open an existing service directory without creating missing state/service files")
	statePath := fs.String("state", "", "Path to the OKDisk core state directory")
	cliPath := fs.String("cli", "", "Path to okdiskctl (default: sibling of okdiskd or build/okdiskctl)")
	serviceDir := fs.String("service-dir", "", "Private service state directory (default: <state>.service)")
	adminPort := fs.Int("admin-port", 8770, "Loopback port for the admin site (default: 8770)")
	fixturePort := fs.Int("port", -1, "Loopback port (alias for --admin-port, default 8770)")
	cliTimeout := fs.Float64("cli-timeout", 600.0, "Per-CLI-command timeout in seconds")
	cliTimeoutMS := fs.Int64("cli-timeout-ms", -1, "Per-CLI-command timeout in milliseconds")
	maintTimeout := fs.Float64("maint-timeout", 0.0, "Timeout in seconds for maintenance jobs (0 = no timeout)")
	maintTimeoutMS := fs.Int64("maint-timeout-ms", -1, "Timeout in milliseconds for maintenance jobs (0 = no timeout)")
	maxTransfers := fs.Int("max-transfers", 8, "Maximum concurrent uploads/downloads")
	maxTempBytes := fs.Int64("max-temp-bytes", 8<<30, "Maximum bytes reserved in temp dir")
	diskReserve := fs.Int64("disk-reserve", 256<<20, "Minimum free bytes to leave on temp filesystem")
	maxUpload := fs.Int64("max-upload", 0, "Fixture-mode max file upload/transfer size in bytes")
	printLoginURL := fs.Bool("print-login-url", false, "Obsolete no-op flag kept for compatibility")
	shutdownGrace := fs.Float64("shutdown-grace", 30.0, "Seconds to wait for in-flight requests and jobs on SIGTERM/SIGINT")
	shutdownGraceMS := fs.Int64("shutdown-grace-ms", -1, "Milliseconds to wait for in-flight requests and jobs on SIGTERM/SIGINT")
	logLevel := fs.String("log-level", "INFO", "Log level")

	if err := fs.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		os.Exit(2)
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "okdiskd: unexpected positional argument: %s\n", fs.Arg(0))
		os.Exit(2)
	}
	_ = logLevel

	// Reject incompatible mode combinations.
	if *fixtureRoot != "" && (*existingMode || *statePath != "" || *serviceDir != "") {
		fmt.Fprintln(os.Stderr, "okdiskd: --fixture cannot be combined with --existing, --state, or --service-dir")
		os.Exit(2)
	}
	if *fixtureRoot == "" && *statePath == "" {
		fmt.Fprintln(os.Stderr, "okdiskd: --state (or --fixture) is required")
		os.Exit(2)
	}

	port := *adminPort
	if *fixturePort >= 0 {
		port = *fixturePort
	}
	if port < 0 || port > 65535 {
		fmt.Fprintln(os.Stderr, "okdiskd: port must be 0-65535")
		os.Exit(2)
	}
	if *maxTransfers < 1 || *maxTransfers > 1024 {
		fmt.Fprintln(os.Stderr, "okdiskd: --max-transfers must be 1-1024")
		os.Exit(2)
	}
	if *maxTempBytes < 1 {
		fmt.Fprintln(os.Stderr, "okdiskd: --max-temp-bytes must be positive")
		os.Exit(2)
	}
	if *diskReserve < 0 {
		fmt.Fprintln(os.Stderr, "okdiskd: --disk-reserve must be non-negative")
		os.Exit(2)
	}
	if *maxUpload < 0 || *maxUpload > server.MaxUploadCap {
		fmt.Fprintln(os.Stderr, "okdiskd: --max-upload out of range")
		os.Exit(2)
	}
	if math.IsNaN(*cliTimeout) || math.IsInf(*cliTimeout, 0) || *cliTimeout <= 0 {
		fmt.Fprintln(os.Stderr, "okdiskd: --cli-timeout must be a positive finite number")
		os.Exit(2)
	}
	if math.IsNaN(*maintTimeout) || math.IsInf(*maintTimeout, 0) || *maintTimeout < 0 {
		fmt.Fprintln(os.Stderr, "okdiskd: --maint-timeout must be a non-negative finite number")
		os.Exit(2)
	}
	if math.IsNaN(*shutdownGrace) || math.IsInf(*shutdownGrace, 0) || *shutdownGrace < 0 {
		fmt.Fprintln(os.Stderr, "okdiskd: --shutdown-grace must be a non-negative finite number")
		os.Exit(2)
	}

	cliDur := time.Duration(*cliTimeout * float64(time.Second))
	if *cliTimeoutMS >= 0 {
		if *cliTimeoutMS == 0 {
			fmt.Fprintln(os.Stderr, "okdiskd: --cli-timeout-ms must be positive")
			os.Exit(2)
		}
		cliDur = time.Duration(*cliTimeoutMS) * time.Millisecond
	}
	var maintTimeoutDur time.Duration
	if *maintTimeoutMS >= 0 {
		maintTimeoutDur = time.Duration(*maintTimeoutMS) * time.Millisecond
	} else if *maintTimeout > 0 {
		maintTimeoutDur = time.Duration(*maintTimeout * float64(time.Second))
	}
	grace := time.Duration(*shutdownGrace * float64(time.Second))
	if *shutdownGraceMS >= 0 {
		grace = time.Duration(*shutdownGraceMS) * time.Millisecond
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
	if *fixtureRoot == "" && resolvedSvcDir == "" {
		resolvedSvcDir = filepath.Clean(*statePath) + ".service"
	}

	if *printLoginURL {
		log.Printf("WARNING okdisk.daemon: --print-login-url is obsolete (login was removed); ignoring")
	}

	if stopCount.Load() > 0 {
		os.Exit(0)
	}

	cliState := *statePath
	if *fixtureRoot != "" {
		cliState = filepath.Join(*fixtureRoot, "state")
	}
	cli, err := server.NewCli(resolvedCLI, cliState, cliDur, *maxTransfers)
	if err != nil {
		fmt.Fprintf(os.Stderr, "okdiskd: %v\n", err)
		os.Exit(2)
	}
	if !cli.Available() {
		fmt.Fprintf(os.Stderr, "okdiskd: --cli %s is not an executable file\n", cli.Binary)
		os.Exit(2)
	}

	svc, err := server.NewService(server.ServiceOptions{
		Cli:              cli,
		ServiceDir:       resolvedSvcDir,
		FixtureRoot:      *fixtureRoot,
		ExistingMode:     *existingMode,
		FixtureMaxUpload: *maxUpload,
		AdminPort:        port,
		MaxTransfers:     *maxTransfers,
		MaxTempBytes:     *maxTempBytes,
		DiskReserve:      *diskReserve,
		MaxConnections:   64,
		MaintTimeout:     maintTimeoutDur,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "okdiskd: %v\n", err)
		os.Exit(2)
	}

	if stopCount.Load() > 0 {
		svc.Close()
		os.Exit(0)
	}

	adminSrv, err := server.NewAdminServer(svc, port)
	if err != nil {
		svc.Close()
		fmt.Fprintf(os.Stderr, "okdiskd: cannot bind admin site on 127.0.0.1:%d: %v\n", port, err)
		os.Exit(2)
	}
	adminSrv.Start()

	if !svc.FixtureMode {
		if stopCount.Load() == 0 {
			svc.Listener.StartFromConfig()
		}
		if stopCount.Load() == 0 {
			svc.Share.StartFromConfig()
		}
	}

	if stopCount.Load() == 0 {
		url := fmt.Sprintf("http://127.0.0.1:%d/", adminSrv.Port())
		if svc.FixtureMode {
			fmt.Printf("%s\n", url)
		} else {
			fmt.Printf("okdiskd: admin site %s\n", url)
		}
		_ = os.Stdout.Sync()
		log.Printf("INFO okdisk.daemon: admin site listening on %s (loopback only, no login)", url)
	}

	// Wait for first shutdown signal.
	if stopCount.Load() == 0 {
		<-stopNotify
	}

	exitCode := drainDaemon(adminSrv, svc, grace, &stopCount, stopNotify)
	adminSrv.CleanupFixtureDAV()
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
			// Wait for share drain while still honoring a second signal.
			rem := time.Until(deadline)
			if rem < 0 {
				rem = 0
			}
			timer := time.NewTimer(rem)
			select {
			case <-shareDone:
				timer.Stop()
				log.Printf("INFO okdisk.daemon: drained cleanly")
				return 0
			case <-stopNotify:
				timer.Stop()
				if stopCount.Load() >= 2 {
					log.Printf("WARNING okdisk.daemon: second signal received; skipping drain")
					break
				}
			case <-timer.C:
				break
			}
			break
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
	svc.Share.ForceClose()
	select {
	case <-shareDone:
	case <-time.After(time.Second):
	}
	jobRunning := svc.Jobs.RunningID() != nil
	if abandoned > 0 {
		log.Printf("WARNING okdisk.daemon: abandoning %d in-flight request(s)", abandoned)
	}
	if jobRunning {
		log.Printf("WARNING okdisk.daemon: terminating the running maintenance job before exit")
		svc.Jobs.CancelRunning()
		if !svc.Jobs.Wait(time.Now().Add(3 * time.Second)) {
			log.Printf("WARNING okdisk.daemon: maintenance job did not exit within 3s after cancellation")
		}
	}
	return 1
}
