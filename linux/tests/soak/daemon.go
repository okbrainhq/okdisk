package soak

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"okdisk/tests/testutil"
)

// defaultHTTPReq uses a fresh TCP connection per request.
// Connect failures return *NotSentError; any post-connect I/O or protocol error returns *UncertainError.
func defaultHTTPReq(port int, method, path string, body []byte, headers map[string]string, timeoutSec float64) (int, []byte, map[string]string, error) {
	if timeoutSec <= 0 {
		timeoutSec = 0.001
	}
	timeout := time.Duration(timeoutSec * float64(time.Second))
	addr := fmt.Sprintf("127.0.0.1:%d", port)

	var mu sync.Mutex
	connected := false
	var dialErr error

	tr := &http.Transport{
		DisableKeepAlives:  true,
		DisableCompression: true,
		DialContext: func(ctx context.Context, network, dialAddr string) (net.Conn, error) {
			d := &net.Dialer{Timeout: timeout}
			c, err := d.DialContext(ctx, "tcp4", dialAddr)
			mu.Lock()
			if err != nil {
				dialErr = err
			} else {
				connected = true
			}
			mu.Unlock()
			return c, err
		},
	}
	defer tr.CloseIdleConnections()

	client := &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	var bodyReader io.ReadCloser
	var contentLength int64
	if body != nil {
		contentLength = int64(len(body))
		if len(body) == 0 {
			bodyReader = http.NoBody
		} else {
			bodyReader = io.NopCloser(bytes.NewReader(body))
		}
	}

	req := &http.Request{
		Method:        method,
		URL:           &url.URL{Scheme: "http", Host: addr, Opaque: path},
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        make(http.Header),
		Host:          addr,
		Body:          bodyReader,
		ContentLength: contentLength,
		Close:         true,
	}
	for k, v := range headers {
		if strings.EqualFold(k, "Host") {
			req.Host = v
		} else {
			req.Header.Set(k, v)
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		mu.Lock()
		wasConnected := connected
		dErr := dialErr
		mu.Unlock()
		if !wasConnected && dErr != nil {
			return 0, nil, nil, &NotSentError{Msg: dErr.Error()}
		}
		if !wasConnected {
			return 0, nil, nil, &NotSentError{Msg: err.Error()}
		}
		return 0, nil, nil, &UncertainError{Msg: err.Error()}
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, nil, &UncertainError{Msg: fmt.Sprintf("read body: %v", err)}
	}
	outHeaders := make(map[string]string, len(resp.Header))
	for k, vals := range resp.Header {
		outHeaders[strings.ToLower(k)] = strings.Join(vals, ", ")
	}
	return resp.StatusCode, data, outHeaders, nil
}

// Daemon supervises an okdiskd process and provides admin HTTP and maintenance job helpers.
type Daemon struct {
	CLI        string
	DaemonBin  string
	State      string
	ServiceDir string
	LogPath    string
	Args       *Config
	AdminPort  int

	alock *TimedLock

	procMu   sync.Mutex
	cmd      *exec.Cmd
	waitDone chan struct{}
	exitCode int
	exited   bool
}

func NewDaemon(cli, daemonBin, state, serviceDir, logPath string, args *Config) (*Daemon, error) {
	port, err := freePort()
	if err != nil {
		return nil, err
	}
	return &Daemon{
		CLI:        cli,
		DaemonBin:  daemonBin,
		State:      state,
		ServiceDir: serviceDir,
		LogPath:    logPath,
		Args:       args,
		AdminPort:  port,
		alock:      NewTimedLock(),
	}, nil
}

func (d *Daemon) Start(timeoutSec float64) error {
	logFH, err := os.OpenFile(d.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	argv := []string{
		"--state", d.State,
		"--service-dir", d.ServiceDir,
		"--cli", d.CLI,
		"--admin-port", strconv.Itoa(d.AdminPort),
		"--max-transfers", strconv.Itoa(d.Args.Workers*2 + 4),
		"--max-temp-bytes", strconv.FormatInt(d.Args.MaxUpload*int64(d.Args.Workers+2), 10),
		"--disk-reserve", strconv.FormatInt(64*MiB, 10),
		"--cli-timeout", "300",
		"--log-level", "WARNING",
	}
	cmd := exec.Command(d.DaemonBin, argv...)
	cmd.Dir = testutil.RepoRoot()
	cmd.Stdin = nil
	cmd.Stdout = logFH
	cmd.Stderr = logFH
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	if err := cmd.Start(); err != nil {
		_ = logFH.Close()
		return fmt.Errorf("start daemon: %w", err)
	}
	_ = logFH.Close()

	waitDone := make(chan struct{})
	d.procMu.Lock()
	d.cmd = cmd
	d.waitDone = waitDone
	d.exited = false
	d.exitCode = 0
	d.procMu.Unlock()

	go func() {
		err := cmd.Wait()
		rc := 0
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				rc = ee.ExitCode()
			} else {
				rc = -1
			}
		}
		d.procMu.Lock()
		d.exitCode = rc
		d.exited = true
		d.procMu.Unlock()
		close(waitDone)
	}()

	deadline := nowS() + timeoutSec
	for nowS() < deadline {
		if exited, rc := d.poll(); exited {
			return fmt.Errorf("daemon exited at startup with %d; see %s", rc, d.LogPath)
		}
		st, _, _, err := httpReqFn(d.AdminPort, "GET", "/", nil, nil, 5.0)
		if err == nil && st == 200 {
			return nil
		}
		sleepFn(100 * time.Millisecond)
	}
	return errors.New("daemon did not become ready")
}

func (d *Daemon) poll() (bool, int) {
	d.procMu.Lock()
	defer d.procMu.Unlock()
	return d.exited, d.exitCode
}

func (d *Daemon) HasProc() bool {
	d.procMu.Lock()
	defer d.procMu.Unlock()
	return d.cmd != nil
}

func (d *Daemon) Admin(method, path string, body any, timeoutSec float64) (int, map[string]any, error) {
	h := map[string]string{
		"X-OKDisk-Admin": "1",
		"Host":           fmt.Sprintf("127.0.0.1:%d", d.AdminPort),
	}
	var data []byte
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		h["Content-Type"] = "application/json"
	}
	st, raw, _, err := httpReqFn(d.AdminPort, method, path, data, h, timeoutSec)
	if err != nil {
		return 0, nil, err
	}
	return st, parseJSONLoose(raw), nil
}

// Job submits an admin maintenance job and waits for it (one job at a time).
// The lock wait, every admin request (as its socket timeout) and every retry sleep share one deadline.
func (d *Daemon) Job(path string, body map[string]any, timeoutSec float64) (map[string]any, error) {
	deadline := nowS() + timeoutSec
	left := func() float64 {
		return deadline - nowS()
	}
	if !d.alock.Acquire(math.Max(0.0, timeoutSec)) {
		return nil, &JobTimeoutError{Msg: fmt.Sprintf("job %s timed out waiting for the admin lock", path)}
	}
	defer d.alock.Unlock()

	if body == nil {
		body = map[string]any{}
	}
	var obj map[string]any
	for {
		rem := left()
		if rem <= 0 {
			return nil, &JobTimeoutError{Msg: fmt.Sprintf("job submit %s timed out", path)}
		}
		reqTimeout := math.Min(300.0, rem)
		st, respObj, err := d.Admin("POST", path, body, reqTimeout)
		if err != nil {
			return nil, err
		}
		if st == 202 {
			obj = respObj
			break
		}
		if st == 409 && strVal(respObj["error"]) == "busy" {
			sleepSec := math.Max(0.0, math.Min(0.2, left()))
			sleepFn(time.Duration(sleepSec * float64(time.Second)))
			continue
		}
		return nil, fmt.Errorf("job submit %s failed: %d %v", path, st, respObj)
	}
	jid := strVal(obj["id"])
	for left() > 0 {
		reqTimeout := math.Min(300.0, left())
		st, job, err := d.Admin("GET", "/api/jobs/"+jid, nil, reqTimeout)
		if err != nil {
			return nil, err
		}
		if st == 200 && strVal(job["state"]) != "running" {
			return job, nil
		}
		sleepSec := math.Max(0.0, math.Min(0.1, left()))
		sleepFn(time.Duration(sleepSec * float64(time.Second)))
	}
	return nil, &JobTimeoutError{Msg: fmt.Sprintf("job %s timed out", path)}
}

// Stop sends SIGTERM and waits up to timeoutSec; returns (exitCode, killedAfterTimeout).
func (d *Daemon) Stop(timeoutSec float64) (int, bool) {
	d.procMu.Lock()
	cmd := d.cmd
	waitDone := d.waitDone
	exited := d.exited
	rc := d.exitCode
	d.procMu.Unlock()

	if cmd == nil {
		return 0, false
	}
	if !exited {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		timer := time.NewTimer(time.Duration(timeoutSec * float64(time.Second)))
		select {
		case <-waitDone:
			timer.Stop()
		case <-timer.C:
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			t2 := time.NewTimer(30 * time.Second)
			select {
			case <-waitDone:
				t2.Stop()
			case <-t2.C:
			}
			d.procMu.Lock()
			d.cmd = nil
			d.procMu.Unlock()
			return -1, true
		}
	}
	d.procMu.Lock()
	rc = d.exitCode
	d.cmd = nil
	d.procMu.Unlock()
	return rc, false
}

// Kill sends SIGKILL to the daemon process or its entire process group.
func (d *Daemon) Kill(group bool) {
	d.procMu.Lock()
	cmd := d.cmd
	waitDone := d.waitDone
	d.procMu.Unlock()

	if cmd == nil {
		return
	}
	if group {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	} else {
		_ = syscall.Kill(cmd.Process.Pid, syscall.SIGKILL)
	}
	timer := time.NewTimer(30 * time.Second)
	select {
	case <-waitDone:
		timer.Stop()
	case <-timer.C:
	}
	d.procMu.Lock()
	d.cmd = nil
	d.procMu.Unlock()
}

func orphanCLIPIDs(state string) []int {
	entries, err := os.ReadDir("/proc")
	if err == nil {
		var out []int
		needle := []byte(state)
		for _, e := range entries {
			name := e.Name()
			pid, err := strconv.Atoi(name)
			if err != nil {
				continue
			}
			cmd, err := os.ReadFile("/proc/" + name + "/cmdline")
			if err != nil {
				continue
			}
			if bytes.Contains(cmd, []byte("okdiskctl")) && bytes.Contains(cmd, needle) {
				out = append(out, pid)
			}
		}
		return out
	}

	// Fallback for macOS / systems without /proc.
	outBytes, err := exec.Command("ps", "-axo", "pid=,args=").Output()
	if err != nil {
		return nil
	}
	var out []int
	for _, line := range strings.Split(string(outBytes), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil {
			continue
		}
		rest := strings.Join(fields[1:], " ")
		if strings.Contains(rest, "okdiskctl") && strings.Contains(rest, state) {
			out = append(out, pid)
		}
	}
	return out
}

func runCLI(cli, state string, check bool, args ...string) (int, map[string]any, error) {
	var argv []string
	if state != "" {
		argv = append(argv, "--state", state)
	}
	argv = append(argv, args...)

	ctx, cancel := context.WithTimeout(context.Background(), 900*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, cli, argv...)
	cmd.Stdin = nil
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C.UTF-8"}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	rc := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			rc = ee.ExitCode()
		} else {
			return -1, nil, fmt.Errorf("okdiskctl %v failed: %w", args, err)
		}
	}

	var obj map[string]any
	trimmed := strings.TrimSpace(stdout.String())
	if trimmed != "" {
		lines := strings.Split(trimmed, "\n")
		lastLine := lines[len(lines)-1]
		dec := json.NewDecoder(strings.NewReader(lastLine))
		dec.UseNumber()
		if jerr := dec.Decode(&obj); jerr != nil {
			obj = nil
		}
	}
	if obj == nil {
		outStr := stdout.String()
		if len(outStr) > 500 {
			outStr = outStr[len(outStr)-500:]
		}
		errStr := stderr.String()
		if len(errStr) > 500 {
			errStr = errStr[len(errStr)-500:]
		}
		obj = map[string]any{
			"ok":     false,
			"error":  "bad_output",
			"stdout": outStr,
			"stderr": errStr,
		}
	}
	if check && (rc != 0 || !boolValExact(obj["ok"])) {
		sub := ""
		if len(args) > 0 {
			sub = args[0]
		}
		return rc, obj, fmt.Errorf("okdiskctl %s failed rc=%d: %v", sub, rc, obj)
	}
	return rc, obj, nil
}
