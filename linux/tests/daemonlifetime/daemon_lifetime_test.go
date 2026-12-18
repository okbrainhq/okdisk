// okdisk-native lifetime: start-up and shutdown races (linux/testing/JOURNAL-FIX.md, part 2).
//
// Real C daemon (build/okdisk-native) + real C core (OKDISK_CLI, default build/okdiskctl). Slow CLI
// calls are produced by a generated wrapper script that sleeps before exec'ing the real binary.
// Everything runs in fresh temp dirs below the system temp dir; only loopback listeners are used;
// only processes started here are signalled.
//
// Environment knobs:
//   OKDISK_CLI     okdiskctl under test (default build/okdiskctl)
//   OKDISK_DAEMON  okdisk-native under test (default build/okdisk-native)
//   DLIFE_ROUNDS   SIGTERM-under-load rounds (default 12)
//   DLIFE_SEED     PRNG seed for SIGTERM-under-load (default "20261206")
package daemonlifetime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math/rand"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"okdisk/tests/testutil"
)

func dlifeRounds() int {
	if s := os.Getenv("DLIFE_ROUNDS"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			return n
		}
	}
	return 12
}

func dlifeSeed() int64 {
	s := os.Getenv("DLIFE_SEED")
	if s == "" {
		s = "20261206"
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return int64(h.Sum64())
}

func requirePrereqs(t *testing.T) {
	t.Helper()
	if !testutil.IsExecutable(testutil.CLIPath()) {
		t.Skip("okdiskctl not built: make -f linux/core.mk core")
	}
	if !testutil.IsExecutable(testutil.DaemonPath()) {
		t.Skip("okdisk-native not built: make native")
	}
}

func waitFor(t *testing.T, timeout time.Duration, what string, fn func() bool) {
	t.Helper()
	if !testutil.WaitFor(timeout, fn) {
		t.Fatalf("timed out waiting for %s", what)
	}
}

// procsUsing returns pids of processes (other than us) whose argv mentions state: okdiskctl children.
func procsUsing(state, cmdFilter string) []int {
	var out []int
	myPID := os.Getpid()
	if st, err := os.Stat("/proc"); err == nil && st.IsDir() {
		entries, err := os.ReadDir("/proc")
		if err != nil {
			return out
		}
		for _, e := range entries {
			pid, err := strconv.Atoi(e.Name())
			if err != nil || pid == myPID {
				continue
			}
			raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
			if err != nil {
				continue
			}
			parts := bytes.Split(raw, []byte{0})
			hasState := false
			isDaemon := false
			hasCmd := cmdFilter == ""
			for _, p := range parts {
				s := string(p)
				if s == state {
					hasState = true
				}
				if strings.HasSuffix(s, "okdisk-native") || strings.HasSuffix(s, "okdiskd") || strings.HasSuffix(s, "okdiskd.py") {
					isDaemon = true
				}
				if cmdFilter != "" && s == cmdFilter {
					hasCmd = true
				}
			}
			if hasState && !isDaemon && hasCmd {
				out = append(out, pid)
			}
		}
		return out
	}

	// macOS fallback via ps
	daemon := testutil.DaemonPath()
	raw, _ := exec.Command("/bin/ps", "-eo", "pid=,args=").Output()
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		idx := strings.IndexAny(line, " \t")
		if idx < 0 {
			continue
		}
		pid, err := strconv.Atoi(line[:idx])
		if err != nil || pid == myPID {
			continue
		}
		args := strings.TrimSpace(line[idx+1:])
		if strings.Contains(args, state) && !strings.HasPrefix(args, daemon) && !strings.Contains(args, "okdisk-native ") && !strings.Contains(args, "okdiskd ") {
			if cmdFilter == "" || strings.Contains(" "+args+" ", " "+cmdFilter+" ") {
				out = append(out, pid)
			}
		}
	}
	return out
}

func sigcgtHas(pid int, sig syscall.Signal) bool {
	if st, err := os.Stat("/proc"); err == nil && st.IsDir() {
		raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
		if err != nil {
			return false
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, "SigCgt:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					v, err := strconv.ParseUint(fields[1], 16, 64)
					if err == nil {
						return (v & (1 << (uint(sig) - 1))) != 0
					}
				}
			}
		}
		return false
	}
	// Go okdiskd installs SIGTERM/SIGINT at the start of main(); brief yield on macOS.
	time.Sleep(10 * time.Millisecond)
	return true
}

type procHandle struct {
	cmd     *exec.Cmd
	done    chan struct{}
	waitErr error
}

func (p *procHandle) exited() bool {
	if p == nil || p.done == nil {
		return true
	}
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *procHandle) pid() int {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

func (p *procHandle) exitCode() int {
	if p.waitErr == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(p.waitErr, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return -int(ws.Signal())
		}
		return ee.ExitCode()
	}
	return -1
}

type dlifeLab struct {
	root       string
	state      string
	svc        string
	dir        string
	wrapper    string
	adminPort  int
	userPort   int
	proc       *procHandle
	listenerOn bool
	logPath    string
}

func newLab(t *testing.T, sleeps map[string]string) *dlifeLab {
	t.Helper()
	root, err := testutil.RealTempDir("okdisk-dlife-")
	if err != nil {
		t.Fatalf("RealTempDir: %v", err)
	}
	lab := &dlifeLab{
		root:      root,
		state:     filepath.Join(root, "state"),
		svc:       filepath.Join(root, "service"),
		wrapper:   filepath.Join(root, "okdiskctl-slow"),
		adminPort: testutil.FreePort(t),
		userPort:  testutil.FreePort(t),
		logPath:   filepath.Join(root, "daemon.log"),
	}
	t.Cleanup(lab.cleanup)

	storeA := filepath.Join(root, "A")
	if err := os.Mkdir(storeA, 0o700); err != nil {
		t.Fatalf("mkdir A: %v", err)
	}
	lab.cliOK(t, "register", storeA)
	lab.dir = testutil.Str(lab.cliOK(t, "mkdir", "docs", "1"), "id")
	lab.setSleeps(t, sleeps)
	return lab
}

func (l *dlifeLab) setSleeps(t *testing.T, sleeps map[string]string) {
	t.Helper()
	var lines []string
	lines = append(lines, "#!/bin/sh", "# test-only: delay selected okdiskctl commands")
	for cmd, secs := range sleeps {
		lines = append(lines, fmt.Sprintf(`if [ "$3" = %s ]; then sleep %s; fi`, cmd, secs))
	}
	lines = append(lines, fmt.Sprintf(`exec '%s' "$@"`, testutil.CLIPath()))
	tmp := l.wrapper + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(lines, "\n")+"\n"), 0o700); err != nil {
		t.Fatalf("write wrapper: %v", err)
	}
	if err := os.Rename(tmp, l.wrapper); err != nil {
		t.Fatalf("rename wrapper: %v", err)
	}
}

func (l *dlifeLab) cliOK(t *testing.T, args ...string) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	argv := append([]string{"--state", l.state}, args...)
	out, err := exec.CommandContext(ctx, testutil.CLIPath(), argv...).Output()
	var doc map[string]any
	_ = json.Unmarshal(out, &doc)
	if err != nil {
		t.Fatalf("cli %v failed: %v out=%s", args, err, string(out))
	}
	return doc
}

func (l *dlifeLab) fileSHA(path string) (string, bool) {
	out := filepath.Join(l.root, "out-get")
	cmd := exec.Command(testutil.CLIPath(), "--state", l.state, "get", l.dir, path, out)
	if err := cmd.Run(); err != nil {
		return "", false
	}
	data, err := os.ReadFile(out)
	_ = os.Remove(out)
	if err != nil {
		return "", false
	}
	return testutil.SHA256Hex(data), true
}

func (l *dlifeLab) spawn(t *testing.T, extra ...string) *procHandle {
	t.Helper()
	logf, err := os.OpenFile(l.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open daemon.log: %v", err)
	}
	args := []string{
		"--state", l.state,
		"--cli", l.wrapper,
		"--service-dir", l.svc,
		"--admin-port", strconv.Itoa(l.adminPort),
		"--disk-reserve", "0",
		"--log-level", "INFO",
	}
	args = append(args, extra...)
	cmd := exec.Command(testutil.DaemonPath(), args...)
	cmd.Stdout = logf
	cmd.Stderr = logf
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		_ = logf.Close()
		t.Fatalf("start okdisk-native: %v", err)
	}
	_ = logf.Close()
	ph := &procHandle{cmd: cmd, done: make(chan struct{})}
	go func() {
		ph.waitErr = cmd.Wait()
		close(ph.done)
	}()
	l.proc = ph
	return ph
}

func (l *dlifeLab) start(t *testing.T, extra ...string) {
	t.Helper()
	ph := l.spawn(t, extra...)
	waitFor(t, 20*time.Second, "admin port", func() bool {
		return ph.exited() || testutil.Connectable(l.adminPort)
	})
	if ph.exited() {
		t.Fatalf("daemon exited on start:\n%s", l.readLog())
	}
	if !l.listenerOn {
		cfg := map[string]any{
			"enabled":          true,
			"host":             "127.0.0.1",
			"port":             l.userPort,
			"max_upload_bytes": 1 << 20,
		}
		st, obj, _, err := l.admin("PUT", "/api/listener", cfg)
		if err != nil || st != 200 {
			t.Fatalf("enable listener failed: st=%d err=%v obj=%v", st, err, obj)
		}
		l.listenerOn = true
	}
	waitFor(t, 20*time.Second, "user port", func() bool {
		return testutil.Connectable(l.userPort)
	})
}

func doHTTP(port int, method, path string, body []byte, headers map[string]string, timeout time.Duration) (int, []byte, http.Header, error) {
	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	client := &http.Client{Timeout: timeout, Transport: tr}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), reader)
	if err != nil {
		return 0, nil, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, resp.Header, err
	}
	return resp.StatusCode, raw, resp.Header, nil
}

func (l *dlifeLab) admin(method, path string, body any) (int, map[string]any, http.Header, error) {
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			return 0, nil, nil, err
		}
	}
	st, respBody, hdr, err := doHTTP(l.adminPort, method, path, raw, map[string]string{
		"X-OKDisk-Admin": "1",
		"Content-Type":   "application/json",
	}, 60*time.Second)
	var doc map[string]any
	_ = json.Unmarshal(respBody, &doc)
	return st, doc, hdr, err
}

func (l *dlifeLab) user(method, path string, body []byte, headers map[string]string, timeout time.Duration) (int, []byte, http.Header, error) {
	return doHTTP(l.userPort, method, path, body, headers, timeout)
}

func (l *dlifeLab) fpath(p string) string {
	return fmt.Sprintf("/v1/dirs/%s/files/%s", l.dir, p)
}

// terminate sends sig and waits up to timeout. Returns (exitCode, hung, elapsed).
func (l *dlifeLab) terminate(sig syscall.Signal, timeout time.Duration) (int, bool, time.Duration) {
	t0 := time.Now()
	_ = l.proc.cmd.Process.Signal(sig)
	select {
	case <-l.proc.done:
		return l.proc.exitCode(), false, time.Since(t0)
	case <-time.After(timeout):
		_ = syscall.Kill(-l.proc.pid(), syscall.SIGKILL)
		<-l.proc.done
		return -1, true, time.Since(t0)
	}
}

func (l *dlifeLab) waitExit(timeout time.Duration) (int, bool) {
	select {
	case <-l.proc.done:
		return l.proc.exitCode(), false
	case <-time.After(timeout):
		_ = syscall.Kill(-l.proc.pid(), syscall.SIGKILL)
		<-l.proc.done
		return -1, true
	}
}

func (l *dlifeLab) readLog() string {
	data, err := os.ReadFile(l.logPath)
	if err != nil {
		return ""
	}
	return string(data)
}

func (l *dlifeLab) tailLog(n int) string {
	s := l.readLog()
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

func (l *dlifeLab) cleanup() {
	if l.proc != nil && !l.proc.exited() {
		_ = syscall.Kill(-l.proc.pid(), syscall.SIGKILL)
		<-l.proc.done
	}
	for _, pid := range procsUsing(l.state, "") {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	_ = os.RemoveAll(l.root)
}

func assertCleanExit(t *testing.T, lab *dlifeLab, rc int, hung bool, secs, limit time.Duration) {
	t.Helper()
	if hung || rc != 0 {
		t.Fatalf("clean exit failed: rc=%d hung=%v after %.2fs\n%s", rc, hung, secs.Seconds(), lab.tailLog(2000))
	}
	if secs >= limit {
		t.Fatalf("exit took %.2fs >= limit %.2fs\n%s", secs.Seconds(), limit.Seconds(), lab.tailLog(2000))
	}
	if testutil.Connectable(lab.adminPort) {
		t.Fatalf("admin port %d still open", lab.adminPort)
	}
	if lab.listenerOn && testutil.Connectable(lab.userPort) {
		t.Fatalf("user port %d still open", lab.userPort)
	}
	if pids := procsUsing(lab.state, ""); len(pids) != 0 {
		t.Fatalf("okdiskctl children left behind: %v", pids)
	}
}

// keepAliveConn drives explicit HTTP/1.1 requests over a single persistent TCP socket.
type keepAliveConn struct {
	conn net.Conn
	br   *bufio.Reader
}

func dialKeepAlive(t *testing.T, port int) *keepAliveConn {
	t.Helper()
	c, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", port), 20*time.Second)
	if err != nil {
		t.Fatalf("dial keepalive 127.0.0.1:%d: %v", port, err)
	}
	return &keepAliveConn{conn: c, br: bufio.NewReader(c)}
}

func (k *keepAliveConn) request(t *testing.T, method, path string) (int, []byte, http.Header, bool) {
	t.Helper()
	_ = k.conn.SetDeadline(time.Now().Add(20 * time.Second))
	reqStr := fmt.Sprintf("%s %s HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n", method, path)
	if _, err := k.conn.Write([]byte(reqStr)); err != nil {
		t.Fatalf("write request %s %s: %v", method, path, err)
	}
	dummyReq, _ := http.NewRequest(method, "http://127.0.0.1"+path, nil)
	resp, err := http.ReadResponse(k.br, dummyReq)
	if err != nil {
		t.Fatalf("read response %s %s: %v", method, path, err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read body %s %s: %v", method, path, err)
	}
	return resp.StatusCode, body, resp.Header, resp.Close
}

func (k *keepAliveConn) close() {
	if k.conn != nil {
		_ = k.conn.Close()
	}
}

// ----------------------------------------------------------------------------------------------
// StartupSignalTest
// ----------------------------------------------------------------------------------------------

func TestStartupSignal_OrderlyExit(t *testing.T) {
	requirePrereqs(t)
	lab := newLab(t, nil)
	lab.start(t) // persist a listener config, so start-up also binds the user listener
	rc, hung, secs := lab.terminate(syscall.SIGTERM, 20*time.Second)
	assertCleanExit(t, lab, rc, hung, secs, 5*time.Second)

	sigs := []struct {
		name string
		sig  syscall.Signal
	}{
		{"SIGTERM", syscall.SIGTERM},
		{"SIGINT", syscall.SIGINT},
	}
	offsets := []time.Duration{
		0,
		1 * time.Millisecond,
		3 * time.Millisecond,
		6 * time.Millisecond,
		10 * time.Millisecond,
		20 * time.Millisecond,
		40 * time.Millisecond,
		70 * time.Millisecond,
		100 * time.Millisecond,
		150 * time.Millisecond,
		250 * time.Millisecond,
		400 * time.Millisecond,
	}
	for _, s := range sigs {
		for _, off := range offsets {
			t.Run(fmt.Sprintf("%s/%s", s.name, off), func(t *testing.T) {
				p := lab.spawn(t)
				waitFor(t, 10*time.Second, "handler installed", func() bool {
					return p.exited() || sigcgtHas(p.pid(), syscall.SIGTERM)
				})
				time.Sleep(off)
				rc, hung, secs := lab.terminate(s.sig, 20*time.Second)
				// Exit 0 and everything released: the next iteration reuses the same service dir
				// (its flock) and ports, which proves nothing was left bound or locked.
				assertCleanExit(t, lab, rc, hung, secs, 5*time.Second)
			})
		}
	}
	if strings.Contains(lab.readLog(), "Traceback") {
		t.Fatalf("unexpected Traceback in daemon log:\n%s", lab.tailLog(2000))
	}
}

// ----------------------------------------------------------------------------------------------
// DrainTest
// ----------------------------------------------------------------------------------------------

func TestDrain_InflightPutIsAnsweredBeforeExit(t *testing.T) {
	requirePrereqs(t)
	lab := newLab(t, map[string]string{"put": "1.5"})
	lab.start(t)

	type putResult struct {
		status int
		body   []byte
		err    error
	}
	ch := make(chan putResult, 1)
	go func() {
		st, body, _, err := lab.user("PUT", lab.fpath("a"), []byte("hello"), map[string]string{"Idempotency-Key": "k1"}, 60*time.Second)
		ch <- putResult{st, body, err}
	}()
	waitFor(t, 20*time.Second, "CLI child running", func() bool {
		return len(procsUsing(lab.state, "put")) > 0
	})
	rc, hung, secs := lab.terminate(syscall.SIGTERM, 20*time.Second)

	select {
	case r := <-ch:
		if r.err != nil || r.status != 201 {
			t.Fatalf("expected PUT 201, got status=%d err=%v body=%s", r.status, r.err, string(r.body))
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for inflight PUT response")
	}
	assertCleanExit(t, lab, rc, hung, secs, 10*time.Second)
	gotSHA, ok := lab.fileSHA("a")
	if !ok || gotSHA != testutil.SHA256Hex([]byte("hello")) {
		t.Fatalf("file a sha mismatch: ok=%v got=%s", ok, gotSHA)
	}
}

func TestDrain_NewRequestsRefusedWhileDraining(t *testing.T) {
	requirePrereqs(t)
	lab := newLab(t, map[string]string{"put": "2"})
	lab.start(t)

	keep := dialKeepAlive(t, lab.userPort)
	defer keep.close()
	st, body, _, _ := keep.request(t, "GET", "/v1/health")
	if st != 200 {
		t.Fatalf("GET /v1/health status=%d body=%s", st, string(body))
	}
	var health map[string]any
	if err := json.Unmarshal(body, &health); err != nil || !testutil.Bool(health, "ok") {
		t.Fatalf("unexpected health response: %s", string(body))
	}

	type putResult struct {
		status int
		body   []byte
		err    error
	}
	ch := make(chan putResult, 1)
	go func() {
		st, body, _, err := lab.user("PUT", lab.fpath("b"), []byte("bee"), nil, 60*time.Second)
		ch <- putResult{st, body, err}
	}()
	waitFor(t, 20*time.Second, "CLI child running", func() bool {
		return len(procsUsing(lab.state, "put")) > 0
	})
	_ = lab.proc.cmd.Process.Signal(syscall.SIGTERM)
	t0 := time.Now()
	waitFor(t, 5*time.Second, "listener closed", func() bool {
		return !testutil.Connectable(lab.userPort)
	})

	st, body, hdr, connClose := keep.request(t, "GET", lab.fpath("b"))
	var errDoc map[string]any
	_ = json.Unmarshal(body, &errDoc)
	if st != 503 || testutil.Str(errDoc, "error") != "shutting_down" {
		t.Fatalf("expected (503, shutting_down), got (%d, %s)", st, string(body))
	}
	if !connClose && !strings.EqualFold(hdr.Get("Connection"), "close") {
		t.Fatalf("expected Connection: close, got close=%v header=%q", connClose, hdr.Get("Connection"))
	}
	if hdr.Get("Retry-After") == "" {
		t.Fatalf("expected Retry-After header, got none: %v", hdr)
	}
	keep.close()

	c, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", lab.adminPort), time.Second)
	if err == nil {
		_ = c.Close()
		t.Fatalf("admin port %d unexpectedly accepted connection during drain", lab.adminPort)
	}

	rc, hung := lab.waitExit(20 * time.Second)
	select {
	case r := <-ch:
		if r.err != nil || r.status != 201 {
			t.Fatalf("expected inflight PUT 201, got status=%d err=%v body=%s", r.status, r.err, string(r.body))
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for inflight PUT response")
	}
	assertCleanExit(t, lab, rc, hung, time.Since(t0), 10*time.Second)
}

func TestDrain_SlowUploadBodyIsCutOff(t *testing.T) {
	requirePrereqs(t)
	lab := newLab(t, nil)
	lab.start(t)

	conn, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", lab.userPort), 20*time.Second)
	if err != nil {
		t.Fatalf("dial user port: %v", err)
	}
	defer conn.Close()
	hdr := fmt.Sprintf("PUT %s HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 100000\r\n\r\n", lab.fpath("slow"))
	payload := append([]byte(hdr), bytes.Repeat([]byte("x"), 1000)...)
	if _, err := conn.Write(payload); err != nil {
		t.Fatalf("write partial upload: %v", err)
	}
	time.Sleep(300 * time.Millisecond)

	rc, hung, secs := lab.terminate(syscall.SIGTERM, 20*time.Second)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 65536)
	n, _ := conn.Read(buf)
	_ = conn.Close()
	resp := string(buf[:n])
	if !strings.HasPrefix(resp, "HTTP/1.1 503") {
		t.Fatalf("expected HTTP/1.1 503 response, got %q", resp)
	}
	if !strings.Contains(resp, "shutting_down") {
		t.Fatalf("expected shutting_down in response, got %q", resp)
	}
	assertCleanExit(t, lab, rc, hung, secs, 3*time.Second)
	if _, ok := lab.fileSHA("slow"); ok {
		t.Fatalf("cut-off slow upload unexpectedly persisted")
	}
}

func TestDrain_RunningJobIsWaitedFor(t *testing.T) {
	requirePrereqs(t)
	lab := newLab(t, map[string]string{"check": "1.5"})
	lab.start(t)

	st, job, _, err := lab.admin("POST", "/api/check", map[string]any{})
	if err != nil || st != 202 {
		t.Fatalf("POST /api/check: st=%d err=%v job=%v", st, err, job)
	}
	waitFor(t, 20*time.Second, "job CLI running", func() bool {
		return len(procsUsing(lab.state, "")) > 0
	})
	rc, hung, secs := lab.terminate(syscall.SIGTERM, 20*time.Second)
	assertCleanExit(t, lab, rc, hung, secs, 10*time.Second)
	if secs <= 500*time.Millisecond {
		t.Fatalf("daemon exited too fast (%.2fs); did not wait for running job", secs.Seconds())
	}
}

func TestDrain_IdleKeepaliveDoesNotDelayExit(t *testing.T) {
	requirePrereqs(t)
	lab := newLab(t, nil)
	lab.start(t)

	keep := dialKeepAlive(t, lab.userPort)
	defer keep.close()
	st, _, _, _ := keep.request(t, "GET", "/v1/health")
	if st != 200 {
		t.Fatalf("GET /v1/health status=%d", st)
	}
	rc, hung, secs := lab.terminate(syscall.SIGTERM, 20*time.Second)
	keep.close()
	assertCleanExit(t, lab, rc, hung, secs, 1500*time.Millisecond)
}

func TestDrain_GraceExpiryIsBounded(t *testing.T) {
	requirePrereqs(t)
	lab := newLab(t, map[string]string{"put": "3"})
	lab.start(t, "--shutdown-grace", "0.5")

	type putRes struct {
		status int
		err    error
	}
	ch := make(chan putRes, 1)
	go func() {
		st, _, _, err := lab.user("PUT", lab.fpath("late"), []byte("late"), map[string]string{"Idempotency-Key": "kl"}, 60*time.Second)
		ch <- putRes{st, err}
	}()
	waitFor(t, 20*time.Second, "CLI child running", func() bool {
		return len(procsUsing(lab.state, "put")) > 0
	})
	rc, hung, secs := lab.terminate(syscall.SIGTERM, 20*time.Second)

	var res putRes
	select {
	case res = <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for abandoned client goroutine")
	}
	if hung || rc != 1 {
		t.Fatalf("expected rc=1 on grace expiry, got rc=%d hung=%v\n%s", rc, hung, lab.tailLog(1500))
	}
	if secs >= 2500*time.Millisecond {
		t.Fatalf("grace expiry took %.2fs >= 2.5s", secs.Seconds())
	}
	if !strings.Contains(lab.readLog(), "abandoning 1 in-flight request") {
		t.Fatalf("missing 'abandoning 1 in-flight request' in log:\n%s", lab.tailLog(1500))
	}
	if res.err == nil {
		t.Fatalf("expected dropped connection error for abandoned request, got status=%d", res.status)
	}
	waitFor(t, 15*time.Second, "orphaned CLI to finish", func() bool {
		return len(procsUsing(lab.state, "")) == 0
	})
	// ... but the orphaned CLI completed the write (crash-safe core); a same-key retry replays it
	gotSHA, ok := lab.fileSHA("late")
	if !ok || gotSHA != testutil.SHA256Hex([]byte("late")) {
		t.Fatalf("orphaned CLI write missing: ok=%v got=%s", ok, gotSHA)
	}
}

func TestDrain_SecondSignalSkipsTheDrain(t *testing.T) {
	requirePrereqs(t)
	lab := newLab(t, map[string]string{"put": "4"})
	lab.start(t)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _, _ = lab.user("PUT", lab.fpath("x"), []byte("x"), nil, 60*time.Second)
	}()
	waitFor(t, 20*time.Second, "CLI child running", func() bool {
		return len(procsUsing(lab.state, "put")) > 0
	})
	t0 := time.Now()
	_ = lab.proc.cmd.Process.Signal(syscall.SIGTERM)
	time.Sleep(300 * time.Millisecond)
	rc, hung, _ := lab.terminate(syscall.SIGINT, 5*time.Second)
	if hung || rc != 1 {
		t.Fatalf("expected rc=1, got rc=%d hung=%v", rc, hung)
	}
	if time.Since(t0) >= 2*time.Second {
		t.Fatalf("second signal took %.2fs >= 2.0s", time.Since(t0).Seconds())
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("client goroutine did not return")
	}
	waitFor(t, 15*time.Second, "orphaned CLI to finish", func() bool {
		return len(procsUsing(lab.state, "")) == 0
	})
}

func TestDrain_TwoQuickSignalsSkipTheDrain(t *testing.T) {
	requirePrereqs(t)
	lab := newLab(t, map[string]string{"put": "4"})
	lab.start(t)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _, _ = lab.user("PUT", lab.fpath("y"), []byte("y"), nil, 60*time.Second)
	}()
	waitFor(t, 20*time.Second, "CLI child running", func() bool {
		return len(procsUsing(lab.state, "put")) > 0
	})
	t0 := time.Now()
	_ = lab.proc.cmd.Process.Signal(syscall.SIGTERM)
	// Both land within one 0.2 s poll, i.e. before drain() starts. (A gap is needed: two
	// identical signals still pending at the same moment are merged by the kernel into one.)
	time.Sleep(50 * time.Millisecond)
	rc, hung, _ := lab.terminate(syscall.SIGTERM, 5*time.Second)
	if hung || rc != 1 {
		t.Fatalf("expected rc=1, got rc=%d hung=%v", rc, hung)
	}
	if time.Since(t0) >= 2*time.Second {
		t.Fatalf("two quick signals took %.2fs >= 2.0s", time.Since(t0).Seconds())
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("client goroutine did not return")
	}
	waitFor(t, 15*time.Second, "orphaned CLI to finish", func() bool {
		return len(procsUsing(lab.state, "")) == 0
	})
}

func TestDrain_RequestsOnARetiredListenerAreAwaited(t *testing.T) {
	requirePrereqs(t)
	for _, change := range []string{"rebind", "disable"} {
		t.Run(change, func(t *testing.T) {
			lab := newLab(t, map[string]string{"put": "2"})
			lab.start(t)

			type putResult struct {
				status int
				body   []byte
				err    error
			}
			ch := make(chan putResult, 1)
			go func() {
				st, body, _, err := lab.user("PUT", lab.fpath("r"), []byte("retired"), map[string]string{"Idempotency-Key": "kr"}, 60*time.Second)
				ch <- putResult{st, body, err}
			}()
			waitFor(t, 20*time.Second, "CLI child running", func() bool {
				return len(procsUsing(lab.state, "put")) > 0
			})
			cfg := map[string]any{
				"enabled":          change == "rebind",
				"host":             "127.0.0.1",
				"port":             testutil.FreePort(t),
				"max_upload_bytes": 1 << 20,
			}
			st, obj, _, err := lab.admin("PUT", "/api/listener", cfg)
			if err != nil || st != 200 {
				t.Fatalf("PUT /api/listener: st=%d err=%v obj=%v", st, err, obj)
			}
			if testutil.Connectable(lab.userPort) {
				t.Fatalf("old user port %d still connectable after %s", lab.userPort, change)
			}
			rc, hung, _ := lab.terminate(syscall.SIGTERM, 20*time.Second)
			select {
			case r := <-ch:
				if r.err != nil || r.status != 201 {
					t.Fatalf("expected 201 on retired listener, got status=%d err=%v body=%s", r.status, r.err, string(r.body))
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("timed out waiting for PUT on retired listener")
			}
			if hung || rc != 0 {
				t.Fatalf("expected rc=0, got rc=%d hung=%v\n%s", rc, hung, lab.tailLog(1500))
			}
			if pids := procsUsing(lab.state, ""); len(pids) != 0 {
				t.Fatalf("leftover CLI processes: %v", pids)
			}
			gotSHA, ok := lab.fileSHA("r")
			if !ok || gotSHA != testutil.SHA256Hex([]byte("retired")) {
				t.Fatalf("file r sha mismatch: ok=%v got=%s", ok, gotSHA)
			}
		})
	}
}

// ----------------------------------------------------------------------------------------------
// SigtermUnderLoadTest
// ----------------------------------------------------------------------------------------------

func TestSigtermUnderLoad(t *testing.T) {
	requirePrereqs(t)
	rounds := dlifeRounds()
	rng := rand.New(rand.NewSource(dlifeSeed()))
	lab := newLab(t, nil)
	lab.start(t)

	type opRec struct {
		sha     string
		outcome string
	}
	var (
		mu      sync.Mutex
		history = make(map[string][]opRec)
		stats   = map[string]int{"ok": 0, "refused": 0, "uncertain": 0}
	)

	for rnd := 0; rnd < rounds; rnd++ {
		t.Run(fmt.Sprintf("round_%d", rnd), func(t *testing.T) {
			if rnd > 0 {
				lab.start(t)
			}
			stopCh := make(chan struct{})
			var wg sync.WaitGroup
			for i := 0; i < 10; i++ {
				i := i
				wg.Add(1)
				go func() {
					defer wg.Done()
					n := 0
					path := fmt.Sprintf("w%d", i)
					for {
						select {
						case <-stopCh:
							return
						default:
						}
						n++
						kind := n % 4
						switch kind {
						case 0:
							_, _, _, _ = lab.admin("GET", "/api/status", nil)
						case 1:
							_, _, _, _ = lab.user("GET", fmt.Sprintf("/v1/dirs/%s/files", lab.dir), nil, nil, 20*time.Second)
						default:
							unit := []byte(fmt.Sprintf("%d/%d/%d", rnd, i, n))
							data := bytes.Repeat(unit, 1+(n%50))
							h := testutil.SHA256Hex(data)
							st, _, _, err := lab.user("PUT", lab.fpath(path), data, nil, 20*time.Second)
							var outcome string
							if err != nil {
								if errors.Is(err, syscall.ECONNREFUSED) {
									outcome = "refused" // never sent
								} else {
									outcome = "uncertain"
								}
							} else if st == 200 || st == 201 {
								outcome = "ok"
							} else {
								outcome = "refused"
							}
							mu.Lock()
							history[path] = append(history[path], opRec{sha: h, outcome: outcome})
							stats[outcome]++
							mu.Unlock()
						}
					}
				}()
			}

			delay := time.Duration((0.05 + rng.Float64()*(0.8-0.05)) * float64(time.Second))
			time.Sleep(delay)
			rc, hung, secs := lab.terminate(syscall.SIGTERM, 20*time.Second)
			close(stopCh)

			workersDone := make(chan struct{})
			go func() {
				wg.Wait()
				close(workersDone)
			}()
			select {
			case <-workersDone:
			case <-time.After(30 * time.Second):
				t.Fatalf("workers did not stop within 30s")
			}

			assertCleanExit(t, lab, rc, hung, secs, 10*time.Second)
			if strings.Contains(lab.readLog(), "abandoning") {
				t.Fatalf("unexpected abandoning in daemon log:\n%s", lab.tailLog(2000))
			}
		})
	}

	// every acknowledged write is the final state unless a later write's outcome is uncertain
	for path, ops := range history {
		last := -1
		for i, op := range ops {
			if op.outcome == "ok" {
				last = i
			}
		}
		finalSHA, exists := lab.fileSHA(path)
		if !exists {
			finalSHA = ""
		}
		allowed := make(map[string]bool)
		if last >= 0 {
			allowed[ops[last].sha] = true
		} else {
			allowed[""] = true
		}
		for _, op := range ops[last+1:] {
			if op.outcome == "uncertain" {
				allowed[op.sha] = true
			}
		}
		if !allowed[finalSHA] {
			tail := ops
			if len(tail) > 5 {
				tail = tail[len(tail)-5:]
			}
			t.Fatalf("%s: final %q not in allowed %v, history tail %+v", path, finalSHA, allowed, tail)
		}
	}
	if stats["ok"] <= 0 {
		t.Fatalf("expected at least one successful PUT, stats=%v", stats)
	}
	t.Logf("[sigterm_under_load] %d rounds, puts %v", rounds, stats)
}
