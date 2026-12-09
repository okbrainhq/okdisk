package clienttests

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const (
	proxyDir    = testDirID
	proxyPrefix = testPrefix
	proxyFile   = proxyPrefix + "/files/caf%C3%A9/a%23%25.bin"
)

var (
	proxyBlock  = makePatternBytes(256, 256)
	proxyBinary = makeProxyBinary()
)

func makeProxyBinary() []byte {
	tail := []byte("\x00\xff\r\n\r\nend")
	out := make([]byte, 0, len(proxyBlock)*65+len(tail))
	for i := 0; i < 65; i++ {
		out = append(out, proxyBlock...)
	}
	out = append(out, tail...)
	return out
}

type loggedProc struct {
	cmd     *exec.Cmd
	logPath string
	logFile *os.File
	done    chan error
	stopped bool
	mu      sync.Mutex
}

func (lp *loggedProc) exited() (bool, error) {
	select {
	case err := <-lp.done:
		lp.done <- err
		return true, err
	default:
		return false, nil
	}
}

func (lp *loggedProc) readLog() string {
	b, err := os.ReadFile(lp.logPath)
	if err != nil {
		return fmt.Sprintf("<failed to read %s: %v>", lp.logPath, err)
	}
	return string(b)
}

func (lp *loggedProc) stop(t *testing.T) {
	t.Helper()
	lp.mu.Lock()
	if lp.stopped {
		lp.mu.Unlock()
		return
	}
	lp.stopped = true
	lp.mu.Unlock()

	if lp.cmd.Process != nil {
		_ = lp.cmd.Process.Signal(syscall.SIGTERM)
	}
	select {
	case <-lp.done:
	case <-time.After(10 * time.Second):
		if lp.cmd.Process != nil {
			_ = lp.cmd.Process.Kill()
		}
		select {
		case <-lp.done:
		case <-time.After(5 * time.Second):
		}
		_ = lp.logFile.Close()
		t.Fatalf("timed out stopping process %v", lp.cmd.Args)
	}
	_ = lp.logFile.Close()
}

func (lp *loggedProc) terminateAndWaitExitCode(t *testing.T, timeout time.Duration) int {
	t.Helper()
	lp.mu.Lock()
	lp.stopped = true
	lp.mu.Unlock()

	if lp.cmd.Process != nil {
		_ = lp.cmd.Process.Signal(syscall.SIGTERM)
	}
	select {
	case err := <-lp.done:
		_ = lp.logFile.Close()
		if err == nil {
			return 0
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		t.Fatalf("process wait error: %v", err)
		return -1
	case <-time.After(timeout):
		if lp.cmd.Process != nil {
			_ = lp.cmd.Process.Kill()
		}
		<-lp.done
		_ = lp.logFile.Close()
		t.Fatalf("timed out waiting for process %v to terminate", lp.cmd.Args)
		return -1
	}
}

type proxyHarness struct {
	t      *testing.T
	root   string
	port   int
	origin string
	client *loggedProc
	token  string
	guard  map[string]string
}

func newProxyHarness(t *testing.T) *proxyHarness {
	t.Helper()
	root := resolvedTempDir(t)
	port := reservePort(t)
	h := &proxyHarness{
		t:      t,
		root:   root,
		port:   port,
		origin: fmt.Sprintf("http://127.0.0.1:%d", port),
	}
	h.client = h.launch("client", clientBinaryPath(), "--state", filepath.Join(root, "client-state"), "--port", strconv.Itoa(port))
	h.waitFor(func() bool { return portListening(h.port) }, "loopback client", h.client)
	cfg := h.json("GET", "/ui/config", nil, 200, nil)
	h.token, _ = cfg["token"].(string)
	h.guard = map[string]string{
		"Origin":            h.origin,
		"Sec-Fetch-Site":    "same-origin",
		"X-OKDisk-UI-Token": h.token,
	}
	return h
}

func (h *proxyHarness) launch(name string, argv ...string) *loggedProc {
	h.t.Helper()
	logPath := filepath.Join(h.root, name+".log")
	f, err := os.Create(logPath)
	if err != nil {
		h.t.Fatalf("create %s: %v", logPath, err)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = h.root
	cmd.Stdin = nil
	cmd.Stdout = f
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		_ = f.Close()
		h.t.Fatalf("start %v: %v", argv, err)
	}
	lp := &loggedProc{
		cmd:     cmd,
		logPath: logPath,
		logFile: f,
		done:    make(chan error, 1),
	}
	go func() {
		lp.done <- cmd.Wait()
	}()
	h.t.Cleanup(func() { lp.stop(h.t) })
	return lp
}

func (h *proxyHarness) waitFor(probe func() bool, what string, proc *loggedProc) {
	h.t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if proc != nil {
			if exited, _ := proc.exited(); exited {
				h.t.Fatalf("%s exited early:\n%s", what, proc.readLog())
			}
		}
		if probe() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatalf("timed out waiting for %s", what)
}

func portListening(port int) bool {
	conn, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func (h *proxyHarness) json(method, path string, body any, expectedStatus int, extraHeaders map[string]string) map[string]any {
	h.t.Helper()
	sent := make(map[string]string)
	if method != "GET" {
		for k, v := range h.guard {
			sent[k] = v
		}
	}
	for k, v := range extraHeaders {
		sent[k] = v
	}
	var payload []byte
	switch v := body.(type) {
	case nil:
		payload = nil
	case map[string]any:
		sent["Content-Type"] = "application/json; charset=utf-8"
		raw, err := json.Marshal(v)
		if err != nil {
			h.t.Fatalf("marshal body: %v", err)
		}
		payload = raw
	case []byte:
		sent["Content-Type"] = "application/octet-stream"
		payload = v
	case string:
		payload = []byte(v)
	default:
		h.t.Fatalf("unsupported body type %T", body)
	}

	resp, err := rawHTTPRequest(h.port, method, path, payload, mapToHeaderPairs(sent), 8*time.Second)
	if err != nil {
		h.t.Fatalf("%s %s failed: %v", method, path, err)
	}
	if resp.Status != expectedStatus {
		preview := resp.Body
		if len(preview) > 300 {
			preview = preview[:300]
		}
		h.t.Fatalf("%s %s: status = %d, want %d (%q)", method, path, resp.Status, expectedStatus, preview)
	}
	if resp.Headers["content-type"] != "application/json; charset=utf-8" {
		h.t.Fatalf("%s %s: content-type = %q, want application/json; charset=utf-8", method, path, resp.Headers["content-type"])
	}
	if !strings.Contains(resp.Headers["cache-control"], "no-store") {
		h.t.Fatalf("%s %s: cache-control %q missing no-store", method, path, resp.Headers["cache-control"])
	}
	var out map[string]any
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		h.t.Fatalf("%s %s: invalid json %q: %v", method, path, resp.Body, err)
	}
	return out
}

func (h *proxyHarness) configure(port int) {
	h.t.Helper()
	form := url.Values{}
	form.Set("host", "127.0.0.1")
	form.Set("port", strconv.Itoa(port))
	got := h.json("POST", "/ui/config", form.Encode(), 200, map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
	})
	if int(got["port"].(float64)) != port {
		h.t.Fatalf("configured port = %v, want %d", got["port"], port)
	}
}

func (h *proxyHarness) partial(path string, body []byte, length int, extra string) *net.TCPConn {
	h.t.Helper()
	conn, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", h.port), 6*time.Second)
	if err != nil {
		h.t.Fatalf("dial partial %s: %v", path, err)
	}
	tc := conn.(*net.TCPConn)
	h.t.Cleanup(func() { _ = tc.Close() })
	_ = tc.SetDeadline(time.Now().Add(8 * time.Second))

	var req bytes.Buffer
	fmt.Fprintf(&req, "PUT %s HTTP/1.1\r\nHost: 127.0.0.1:%d\r\n", path, h.port)
	for _, hp := range mapToHeaderPairs(h.guard) {
		fmt.Fprintf(&req, "%s: %s\r\n", hp.Key, hp.Value)
	}
	fmt.Fprintf(&req, "Content-Type: application/octet-stream\r\nContent-Length: %d\r\n%s\r\n", length, extra)
	req.Write(body)
	if _, err := tc.Write(req.Bytes()); err != nil {
		h.t.Fatalf("write partial %s: %v", path, err)
	}
	return tc
}

func (h *proxyHarness) readJSONResponse(conn net.Conn, expectedStatus int) (http.Header, map[string]any) {
	h.t.Helper()
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: "PUT"})
	if err != nil {
		h.t.Fatalf("read response: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatalf("read response body: %v", err)
	}
	if resp.StatusCode != expectedStatus {
		h.t.Fatalf("response status = %d, want %d (%q)", resp.StatusCode, expectedStatus, raw)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		h.t.Fatalf("decode response json %q: %v", raw, err)
	}
	return resp.Header, out
}

type recordedProxyReq struct {
	Method  string
	Path    string
	Headers map[string]string
}

type downloadFixture struct {
	status  int
	headers []headerPair
	body    []byte
}

type cancellationRecord struct {
	path  string
	bytes int
}

type startedGate struct {
	ch   chan struct{}
	once sync.Once
}

func (g *startedGate) signal() {
	g.once.Do(func() { close(g.ch) })
}

func (g *startedGate) wait(timeout time.Duration) bool {
	select {
	case <-g.ch:
		return true
	case <-time.After(timeout):
		return false
	}
}

type proxyFixtureServer struct {
	server          *rawUpstreamServer
	port            int
	mu              sync.Mutex
	requests        []recordedProxyReq
	bodies          [][]byte
	cancellations   []cancellationRecord
	downloads       map[string]downloadFixture
	releaseDownload chan struct{}
	started         map[string]*startedGate
}

func newProxyFixtureServer(t *testing.T) *proxyFixtureServer {
	t.Helper()
	f := &proxyFixtureServer{
		downloads: make(map[string]downloadFixture),
		started: map[string]*startedGate{
			proxyPrefix + "/files/network-drop": {ch: make(chan struct{})},
			proxyPrefix + "/files/paused":       {ch: make(chan struct{})},
			proxyPrefix + "/files/paused2":      {ch: make(chan struct{})},
		},
	}
	srv, err := startRawUpstreamServer("tcp4", "127.0.0.1:0", f.handle)
	if err != nil {
		t.Fatalf("start fixture server: %v", err)
	}
	f.server = srv
	f.port = srv.port
	t.Cleanup(srv.Close)
	return f
}

func (f *proxyFixtureServer) setFileReply(status int, body []byte, contentRange *string, overrides []headerPair) {
	headers := []headerPair{
		{Key: "Content-Type", Value: "application/octet-stream"},
		{Key: "Content-Length", Value: strconv.Itoa(len(body))},
		{Key: "X-Content-SHA256", Value: sha256Hex(proxyBinary)},
	}
	if contentRange != nil {
		headers = append(headers, headerPair{Key: "Content-Range", Value: *contentRange})
	}
	for _, ov := range overrides {
		replaced := false
		for i := range headers {
			if headers[i].Key == ov.Key {
				headers[i].Value = ov.Value
				replaced = true
				break
			}
		}
		if !replaced {
			headers = append(headers, ov)
		}
	}
	f.mu.Lock()
	f.downloads[proxyFile] = downloadFixture{status: status, headers: headers, body: body}
	f.mu.Unlock()
}

func (f *proxyFixtureServer) setReleaseDownload(ch chan struct{}) {
	f.mu.Lock()
	f.releaseDownload = ch
	f.mu.Unlock()
}

func (f *proxyFixtureServer) getRequests() []recordedProxyReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedProxyReq, len(f.requests))
	copy(out, f.requests)
	return out
}

func (f *proxyFixtureServer) getLastBody() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.bodies) == 0 {
		return nil
	}
	return f.bodies[len(f.bodies)-1]
}

func (f *proxyFixtureServer) getCancellations() []cancellationRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]cancellationRecord, len(f.cancellations))
	copy(out, f.cancellations)
	return out
}

func (f *proxyFixtureServer) replyJSON(conn net.Conn, status int, payload any, extra []headerPair, extraLength int) {
	body, _ := json.Marshal(payload)
	headers := []headerPair{
		{Key: "Content-Type", Value: "application/json"},
		{Key: "Content-Length", Value: strconv.Itoa(len(body) + extraLength)},
		{Key: "Connection", Value: "close"},
	}
	headers = append(headers, extra...)
	_ = writeRawHTTPResponse(conn, status, headers, body)
}

func (f *proxyFixtureServer) handle(req *rawUpstreamRequest) {
	lowerCopy := make(map[string]string, len(req.LowerHeaders))
	for k, v := range req.LowerHeaders {
		lowerCopy[k] = v
	}

	f.mu.Lock()
	f.requests = append(f.requests, recordedProxyReq{
		Method:  req.Method,
		Path:    req.Path,
		Headers: lowerCopy,
	})
	dl, hasDownload := f.downloads[req.Path]
	releaseCh := f.releaseDownload
	gate, hasGate := f.started[req.Path]
	f.mu.Unlock()

	if req.Method == "GET" && hasDownload {
		statusText := http.StatusText(dl.status)
		if statusText == "" {
			statusText = "Status"
		}
		var head bytes.Buffer
		fmt.Fprintf(&head, "HTTP/1.1 %d %s\r\n", dl.status, statusText)
		for _, h := range dl.headers {
			fmt.Fprintf(&head, "%s: %s\r\n", h.Key, h.Value)
		}
		head.WriteString("\r\n")
		if _, err := req.Conn.Write(head.Bytes()); err != nil {
			return
		}
		body := dl.body
		if releaseCh != nil {
			prefixLen := 32
			if len(body) < prefixLen {
				prefixLen = len(body)
			}
			if _, err := req.Conn.Write(body[:prefixLen]); err != nil {
				return
			}
			select {
			case <-releaseCh:
			case <-time.After(5 * time.Second):
				return
			}
			body = body[prefixLen:]
		}
		if len(body) > 0 {
			_, _ = req.Conn.Write(body)
		}
		return
	}

	if strings.HasSuffix(req.Path, "/refused") || strings.HasSuffix(req.Path, "/redirect") {
		status := 307
		if strings.HasSuffix(req.Path, "/refused") {
			status = 503
		}
		f.replyJSON(req.Conn, status, map[string]any{
			"error":      "catalog_outcome_unknown",
			"generation": 19,
		}, []headerPair{
			{Key: "Retry-After", Value: "7"},
			{Key: "Location", Value: "/admin/bin"},
			{Key: "Set-Cookie", Value: "x=y"},
			{Key: "Access-Control-Allow-Origin", Value: "*"},
			{Key: "X-Arbitrary", Value: "not forwarded"},
		}, 0)
		return
	}

	length := 0
	if clStr, ok := req.LowerHeaders["content-length"]; ok {
		length, _ = strconv.Atoi(clStr)
	}

	if hasGate {
		chunk := make([]byte, len(proxyBlock))
		n, _ := io.ReadFull(req.Reader, chunk)
		gate.signal()
		if strings.HasSuffix(req.Path, "/network-drop") {
			if tc, ok := req.Conn.(*net.TCPConn); ok {
				if raw, err := tc.SyscallConn(); err == nil {
					_ = raw.Control(func(fd uintptr) {
						_ = syscall.Shutdown(int(fd), syscall.SHUT_RDWR)
					})
				}
			}
			_ = req.Conn.Close()
			return
		}
		remaining := length - n
		if remaining < 0 {
			remaining = 0
		}
		rest, _ := io.ReadAll(io.LimitReader(req.Reader, int64(remaining)))
		total := n + len(rest)
		f.mu.Lock()
		f.cancellations = append(f.cancellations, cancellationRecord{path: req.Path, bytes: total})
		f.mu.Unlock()
		if total != length {
			return
		}
	} else {
		body := make([]byte, length)
		if length > 0 {
			n, _ := io.ReadFull(req.Reader, body)
			body = body[:n]
		}
		f.mu.Lock()
		f.bodies = append(f.bodies, body)
		f.mu.Unlock()
		if strings.HasSuffix(req.Path, "/partial-response") {
			f.replyJSON(req.Conn, 201, map[string]any{"ok": true}, nil, 100)
			return
		}
	}

	status := 200
	if req.Method == "POST" || req.Method == "PUT" {
		status = 201
	}
	f.replyJSON(req.Conn, status, map[string]any{"ok": true}, nil, 0)
}

func setupProxyFixture(t *testing.T) (*proxyHarness, *proxyFixtureServer) {
	t.Helper()
	h := newProxyHarness(t)
	srv := newProxyFixtureServer(t)
	h.configure(srv.port)
	return h, srv
}

func strPtr(s string) *string { return &s }

func TestProxyRangeIsAllowlistedAndStreamedWithoutLocalHashing(t *testing.T) {
	h, srv := setupProxyFixture(t)
	offset := 137
	body := proxyBinary[offset : offset+len(proxyBlock)]
	interval := fmt.Sprintf("bytes %d-%d/%d", offset, offset+len(body)-1, len(proxyBinary))
	srv.setFileReply(206, body, strPtr(interval), []headerPair{
		{Key: "X-OKDisk-Generation", Value: "19"},
		{Key: "Set-Cookie", Value: "x=y"},
		{Key: "Content-Disposition", Value: "inline; filename=wrong"},
		{Key: "Location", Value: "/admin/bin"},
		{Key: "ETag", Value: `"whole-object"`},
		{Key: "Access-Control-Allow-Origin", Value: "*"},
	})
	release := make(chan struct{})
	var releaseOnce sync.Once
	doRelease := func() { releaseOnce.Do(func() { close(release) }) }
	srv.setReleaseDownload(release)
	t.Cleanup(doRelease)

	conn, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", h.port), 4*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(8 * time.Second))

	rawReq := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: 127.0.0.1:%d\r\nOrigin: %s\r\nSec-Fetch-Site: same-origin\r\nrAnGe:  BYTES=00137-065672\t\r\nX-OKDisk-Admin: 1\r\nCookie: x=y\r\nAuthorization: hidden\r\nX-OKDisk-UI-Token: hidden\r\nX-Noise: hidden\r\n\r\n",
		proxyFile, h.port, h.origin)
	if _, err := conn.Write([]byte(rawReq)); err != nil {
		t.Fatalf("write request: %v", err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer resp.Body.Close()

	func() {
		defer doRelease()
		if resp.StatusCode != 206 {
			t.Fatalf("status = %d, want 206", resp.StatusCode)
		}
		if got := resp.Header.Get("Content-Range"); got != interval {
			t.Fatalf("Content-Range = %q, want %q", got, interval)
		}
		if got := resp.Header.Get("Content-Length"); got != strconv.Itoa(len(body)) {
			t.Fatalf("Content-Length = %q, want %d", got, len(body))
		}
		if got := resp.Header.Get("Accept-Ranges"); got != "bytes" {
			t.Fatalf("Accept-Ranges = %q, want bytes", got)
		}
		if got := resp.Header.Get("X-OKDisk-Generation"); got != "19" {
			t.Fatalf("X-OKDisk-Generation = %q, want 19", got)
		}
		if got := resp.Header.Get("Content-Disposition"); got != "attachment; filename*=UTF-8''a%23%25.bin" {
			t.Fatalf("Content-Disposition = %q", got)
		}
		for _, forbidden := range []string{"X-Content-SHA256", "ETag", "Set-Cookie", "Location", "Access-Control-Allow-Origin"} {
			if _, ok := resp.Header[http.CanonicalHeaderKey(forbidden)]; ok {
				t.Fatalf("unexpected forwarded header %s", forbidden)
			}
		}
		first32 := make([]byte, 32)
		if _, err := io.ReadFull(resp.Body, first32); err != nil {
			t.Fatalf("read first 32 bytes before release: %v", err)
		}
		if !bytes.Equal(first32, body[:32]) {
			t.Fatalf("first 32 bytes mismatch")
		}
	}()

	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read remainder: %v", err)
	}
	if !bytes.Equal(rest, body[32:]) {
		t.Fatalf("remainder mismatch: got len %d, want %d", len(rest), len(body)-32)
	}

	wantReqs := []recordedProxyReq{{
		Method: "GET",
		Path:   proxyFile,
		Headers: map[string]string{
			"host":            fmt.Sprintf("127.0.0.1:%d", srv.port),
			"accept":          "application/octet-stream, application/json",
			"accept-encoding": "identity",
			"connection":      "close",
			"cache-control":   "no-cache",
			"range":           fmt.Sprintf("bytes=%d-%d", offset, offset+len(body)-1),
		},
	}}
	gotReqs := srv.getRequests()
	if !reflect.DeepEqual(gotReqs, wantReqs) {
		t.Fatalf("upstream requests =\n%#v\nwant\n%#v", gotReqs, wantReqs)
	}
}

func TestProxyUnsupportedRangesStayOnVerifiedFullPath(t *testing.T) {
	h, srv := setupProxyFixture(t)
	srv.setFileReply(200, proxyBinary, nil, nil)

	headerCases := []map[string]string{
		{},
		{"Range": "items=0-10"},
		{"Range": "bytes=0-1,3-4"},
		{"Range": "bytes=0-9", "If-Range": `"unmatched"`},
		{"Range": "bytes=0-9", "Connection": "keep-alive, rAnGe"},
	}
	wantSHA := sha256Hex(proxyBinary)
	for i, hdrs := range headerCases {
		t.Run(fmt.Sprintf("fallback_%d", i), func(t *testing.T) {
			resp, err := rawHTTPRequest(h.port, "GET", proxyFile, nil, mapToHeaderPairs(hdrs), 8*time.Second)
			if err != nil {
				t.Fatalf("request failed: %v", err)
			}
			if resp.Status != 200 || !bytes.Equal(resp.Body, proxyBinary) {
				t.Fatalf("status=%d len=%d, want 200 len=%d", resp.Status, len(resp.Body), len(proxyBinary))
			}
			if resp.Headers["x-content-sha256"] != wantSHA {
				t.Fatalf("x-content-sha256 = %q, want %q", resp.Headers["x-content-sha256"], wantSHA)
			}
			if _, ok := resp.Headers["content-range"]; ok {
				t.Fatalf("unexpected content-range header")
			}
			reqs := srv.getRequests()
			last := reqs[len(reqs)-1].Headers
			if _, ok := last["range"]; ok {
				t.Fatalf("range forwarded upstream unexpectedly: %v", last)
			}
			if _, ok := last["if-range"]; ok {
				t.Fatalf("if-range forwarded upstream unexpectedly: %v", last)
			}
		})
	}

	// Duplicate Range headers fall back to full verified GET.
	resp, err := rawHTTPRequest(h.port, "GET", proxyFile, nil, []headerPair{
		{Key: "Range", Value: "bytes=0-1"},
		{Key: "range", Value: "bytes=3-4"},
	}, 8*time.Second)
	if err != nil {
		t.Fatalf("duplicate range request: %v", err)
	}
	if resp.Status != 200 || !bytes.Equal(resp.Body, proxyBinary) {
		t.Fatalf("duplicate range: status=%d len=%d", resp.Status, len(resp.Body))
	}
	reqs := srv.getRequests()
	if _, ok := reqs[len(reqs)-1].Headers["range"]; ok {
		t.Fatalf("duplicate range forwarded upstream")
	}

	browse := h.json("GET", proxyPrefix+"/browse", nil, 200, map[string]string{"Range": "bytes=0-1"})
	if !reflect.DeepEqual(browse, map[string]any{"ok": true}) {
		t.Fatalf("browse = %v, want {ok: true}", browse)
	}
	reqs = srv.getRequests()
	if _, ok := reqs[len(reqs)-1].Headers["range"]; ok {
		t.Fatalf("range forwarded on browse")
	}

	calls := len(reqs)
	guardCases := []struct {
		headers map[string]string
		status  int
	}{
		{map[string]string{"Host": "foreign.invalid", "Range": "bytes=0-1"}, 421},
		{map[string]string{"Origin": "http://foreign.invalid", "Range": "bytes=0-1"}, 403},
		{map[string]string{"Sec-Fetch-Site": "cross-site", "Range": "bytes=0-1"}, 403},
	}
	for _, tc := range guardCases {
		r, err := rawHTTPRequest(h.port, "GET", proxyFile, nil, mapToHeaderPairs(tc.headers), 8*time.Second)
		if err != nil {
			t.Fatalf("guard case %v: %v", tc.headers, err)
		}
		if r.Status != tc.status {
			t.Fatalf("guard case %v: status = %d, want %d", tc.headers, r.Status, tc.status)
		}
	}

	adminResp := h.json("GET", "/admin/files"+proxyFile, nil, 404, map[string]string{
		"Range":          "bytes=0-1",
		"X-OKDisk-Admin": "1",
	})
	if adminResp["error"] != "not_found" {
		t.Fatalf("admin route error = %v, want not_found", adminResp["error"])
	}

	for _, bad := range []string{"bytes=-", "bytes=0- 1", "bytes=0-18446744073709551616"} {
		got := h.json("GET", proxyFile, nil, 400, map[string]string{"Range": bad})
		if got["error"] != "invalid_range" {
			t.Fatalf("bad range %q error = %v, want invalid_range", bad, got["error"])
		}
	}
	if len(srv.getRequests()) != calls {
		t.Fatalf("rejected range requests reached upstream")
	}

	// If an upstream ignores an allowed Range, the 200 still requires full SHA verification.
	corrupt := append([]byte(nil), proxyBinary...)
	corrupt[len(corrupt)-1] = 'x'
	srv.setFileReply(200, corrupt, nil, nil)
	got := h.json("GET", proxyFile, nil, 502, map[string]string{"Range": "bytes=0-1"})
	if got["error"] != "verification_failed" {
		t.Fatalf("corrupt 200 error = %v, want verification_failed", got["error"])
	}
	reqs = srv.getRequests()
	if reqs[len(reqs)-1].Headers["range"] != "bytes=0-1" {
		t.Fatalf("expected range bytes=0-1 upstream, got %q", reqs[len(reqs)-1].Headers["range"])
	}
}

func TestProxyBadRangeResponsesAndTruncatedStream(t *testing.T) {
	h, srv := setupProxyFixture(t)
	headers := map[string]string{"Range": "bytes=2-4"}
	interval := "bytes 2-4/9"

	cases := []struct {
		name         string
		contentRange *string
		extras       []headerPair
	}{
		{"missing_content_range", nil, nil},
		{"wrong_start_end", strPtr("bytes 3-5/9"), nil},
		{"total_smaller_than_end", strPtr("bytes 2-4/4"), nil},
		{"content_length_mismatch", strPtr(interval), []headerPair{{Key: "Content-Length", Value: "4"}}},
		{"content_encoding_gzip", strPtr(interval), []headerPair{{Key: "Content-Encoding", Value: "gzip"}}},
		{"transfer_encoding_chunked", strPtr(interval), []headerPair{{Key: "Transfer-Encoding", Value: "chunked"}}},
		{"multipart_byteranges", strPtr(interval), []headerPair{{Key: "Content-Type", Value: "multipart/byteranges; boundary=x"}}},
		{"duplicate_content_range", strPtr(interval), []headerPair{{Key: "content-range", Value: interval}}},
		{"bad_sha256_header", strPtr(interval), []headerPair{{Key: "X-Content-SHA256", Value: "bad"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv.setFileReply(206, []byte("abc"), tc.contentRange, tc.extras)
			got := h.json("GET", proxyFile, nil, 502, headers)
			if got["error"] != "bad_upstream_response" {
				t.Fatalf("%s: error = %v, want bad_upstream_response", tc.name, got["error"])
			}
		})
	}

	srv.setFileReply(416, []byte("{}"), strPtr("bytes 2-4/9"), []headerPair{{Key: "Content-Type", Value: "application/json"}})
	if got := h.json("GET", proxyFile, nil, 502, headers)["error"]; got != "bad_upstream_response" {
		t.Fatalf("bad 416 content-range error = %v, want bad_upstream_response", got)
	}

	srv.setFileReply(206, []byte("abc"), strPtr(interval), nil)
	if got := h.json("GET", proxyFile, nil, 502, nil)["error"]; got != "bad_upstream_response" {
		t.Fatalf("unrequested 206 error = %v, want bad_upstream_response", got)
	}

	srv.setFileReply(206, []byte("ab"), strPtr(interval), []headerPair{{Key: "Content-Length", Value: "3"}})
	resp, err := rawHTTPRequest(h.port, "GET", proxyFile, nil, mapToHeaderPairs(headers), 8*time.Second)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected unexpected EOF on truncated 206 stream, got err=%v status=%d body=%q", err, resp.Status, resp.Body)
	}
	if string(resp.Body) != "ab" {
		t.Fatalf("truncated partial body = %q, want %q", resp.Body, "ab")
	}
}

func TestProxyPublicWriteMatrixAndSynthesizedHeaders(t *testing.T) {
	h, srv := setupProxyFixture(t)
	cases := []struct {
		method   string
		path     string
		body     any
		expected int
	}{
		{"POST", "/v1/dirs", map[string]any{"name": "test", "replicas": 1}, 201},
		{"PATCH", proxyPrefix, map[string]any{"name": "new"}, 200},
		{"DELETE", proxyPrefix, nil, 200},
		{"POST", proxyPrefix + "/folders", map[string]any{"path": "a"}, 201},
		{"PATCH", proxyPrefix + "/folders", map[string]any{"path": "a", "new_path": "b"}, 200},
		{"DELETE", proxyPrefix + "/folders", map[string]any{"path": "b"}, 200},
		{"PUT", proxyFile, proxyBinary, 201},
		{"PUT", proxyFile, []byte{}, 201},
		{"DELETE", proxyFile, nil, 200},
	}

	for i, tc := range cases {
		t.Run(fmt.Sprintf("%d_%s_%s", i, tc.method, tc.path), func(t *testing.T) {
			noise := map[string]string{
				"Cookie":          "secret=1",
				"Authorization":   "not-forwarded",
				"X-OKDisk-Admin":  "1",
				"Range":           "bytes=0-9",
				"If-Range":        "a",
				"Connection":      "keep-alive, X-Noise",
				"X-Noise":         "x",
				"Accept-Encoding": "gzip",
			}
			var payload []byte
			if m, ok := tc.body.(map[string]any); ok {
				payload, _ = json.Marshal(m)
			} else if b, ok := tc.body.([]byte); ok {
				payload = b
			}
			if tc.method == "PUT" {
				noise["Idempotency-Key"] = "proof.1"
				noise["X-Content-SHA256"] = sha256Hex(payload)
			}
			got := h.json(tc.method, tc.path, tc.body, tc.expected, noise)
			if !reflect.DeepEqual(got, map[string]any{"ok": true}) {
				t.Fatalf("response = %v, want {ok: true}", got)
			}

			reqs := srv.getRequests()
			last := reqs[len(reqs)-1]
			if last.Method != tc.method || last.Path != tc.path {
				t.Fatalf("upstream got (%s, %s), want (%s, %s)", last.Method, last.Path, tc.method, tc.path)
			}
			wanted := map[string]string{
				"host":            fmt.Sprintf("127.0.0.1:%d", srv.port),
				"accept":          "application/json",
				"accept-encoding": "identity",
				"connection":      "close",
				"cache-control":   "no-cache",
			}
			if tc.body != nil {
				wanted["content-length"] = strconv.Itoa(len(payload))
				if _, isJSON := tc.body.(map[string]any); isJSON {
					wanted["content-type"] = "application/json"
				} else {
					wanted["content-type"] = "application/octet-stream"
				}
			}
			if tc.method == "PUT" {
				wanted["idempotency-key"] = noise["Idempotency-Key"]
				wanted["x-content-sha256"] = noise["X-Content-SHA256"]
			}
			if !reflect.DeepEqual(last.Headers, wanted) {
				t.Fatalf("upstream headers =\n%#v\nwant\n%#v", last.Headers, wanted)
			}
			wantBody := payload
			if wantBody == nil {
				wantBody = []byte{}
			}
			if !bytes.Equal(srv.getLastBody(), wantBody) {
				t.Fatalf("upstream body mismatch (got len %d, want %d)", len(srv.getLastBody()), len(wantBody))
			}
		})
	}
}

func TestProxyWritesRejectedBeforeUpstream(t *testing.T) {
	h, srv := setupProxyFixture(t)

	operations := []struct {
		method string
		route  string
	}{
		{"POST", "/v1/dirs"},
		{"PATCH", proxyPrefix},
		{"DELETE", proxyPrefix},
		{"POST", proxyPrefix + "/folders"},
		{"PATCH", proxyPrefix + "/folders"},
		{"DELETE", proxyPrefix + "/folders"},
		{"PUT", proxyFile},
		{"DELETE", proxyFile},
	}

	type headerMod struct {
		key   string
		value *string
	}
	badGuards := []headerMod{
		{"Origin", nil},
		{"Origin", strPtr("null")},
		{"Origin", strPtr(strings.Replace(h.origin, "127.0.0.1", "localhost", 1))},
		{"X-OKDisk-UI-Token", nil},
		{"X-OKDisk-UI-Token", strPtr(strings.Repeat("0", 64))},
		{"Sec-Fetch-Site", strPtr("cross-site")},
	}

	for _, op := range operations {
		for idx, mod := range badGuards {
			headers := make(map[string]string, len(h.guard))
			for k, v := range h.guard {
				headers[k] = v
			}
			if mod.value == nil {
				delete(headers, mod.key)
			} else {
				headers[mod.key] = *mod.value
			}
			resp, err := rawHTTPRequest(h.port, op.method, op.route, nil, mapToHeaderPairs(headers), 8*time.Second)
			if err != nil {
				t.Fatalf("%s %s badGuard[%d]: %v", op.method, op.route, idx, err)
			}
			if resp.Status != 403 {
				t.Fatalf("%s %s badGuard[%d] (%s): status = %d, want 403", op.method, op.route, idx, mod.key, resp.Status)
			}
		}
	}

	routeCases := []struct {
		method string
		route  string
		status int
	}{
		{"PUT", "/api/listener", 404},
		{"POST", "/admin/files/v1/dirs", 404},
		{"POST", "/admin/bin/restore", 404},
		{"DELETE", proxyPrefix + "/bin", 404},
		{"DELETE", proxyPrefix + "/files", 405},
		{"PUT", proxyPrefix + "/files/a%2Fb", 400},
		{"PUT", proxyPrefix + "/files/%2e%2e/hidden", 400},
		{"PUT", proxyFile + "?other=1", 400},
		{"OPTIONS", proxyPrefix + "/folders", 405},
	}
	for _, tc := range routeCases {
		resp, err := rawHTTPRequest(h.port, tc.method, tc.route, nil, mapToHeaderPairs(h.guard), 8*time.Second)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.route, err)
		}
		if resp.Status != tc.status {
			t.Fatalf("%s %s: status = %d, want %d", tc.method, tc.route, resp.Status, tc.status)
		}
		if _, ok := resp.Headers["access-control-allow-origin"]; ok {
			t.Fatalf("%s %s: unexpected access-control-allow-origin", tc.method, tc.route)
		}
		if tc.method == "OPTIONS" && resp.Headers["allow"] != "POST, PATCH, DELETE" {
			t.Fatalf("OPTIONS allow = %q, want POST, PATCH, DELETE", resp.Headers["allow"])
		}
	}

	framingCases := []struct {
		name   string
		method string
		route  string
		body   []byte
		extra  map[string]string
		status int
	}{
		{"bad_host", "PUT", proxyFile, []byte{}, map[string]string{"Host": "bad.invalid"}, 421},
		{"bad_content_type", "PUT", proxyFile, []byte{}, map[string]string{"Content-Type": "text/plain"}, 415},
		{"oversize_upload", "PUT", proxyFile, []byte{}, map[string]string{"Content-Length": strconv.Itoa((1 << 30) + 1)}, 413},
		{"content_encoding", "PUT", proxyFile, []byte{}, map[string]string{"Content-Encoding": "gzip"}, 400},
		{"chunked_upload", "PUT", proxyFile, []byte{}, map[string]string{"Transfer-Encoding": "chunked"}, 400},
		{"expect_100", "PUT", proxyFile, []byte{}, map[string]string{"Expect": "100-continue"}, 417},
		{"bad_idempotency_key", "PUT", proxyFile, []byte{}, map[string]string{"Idempotency-Key": "a/b"}, 400},
		{"bad_sha256", "PUT", proxyFile, []byte{}, map[string]string{"X-Content-SHA256": "garbage"}, 400},
		{"delete_with_body", "DELETE", proxyFile, []byte("x"), nil, 400},
		{"oversize_json_patch", "PATCH", proxyPrefix, []byte{}, map[string]string{"Content-Type": "application/json", "Content-Length": "65537"}, 413},
	}
	for _, tc := range framingCases {
		t.Run(tc.name, func(t *testing.T) {
			headers := make(map[string]string, len(h.guard)+1+len(tc.extra))
			for k, v := range h.guard {
				headers[k] = v
			}
			headers["Content-Type"] = "application/octet-stream"
			for k, v := range tc.extra {
				headers[k] = v
			}
			resp, err := rawHTTPRequest(h.port, tc.method, tc.route, tc.body, mapToHeaderPairs(headers), 8*time.Second)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if resp.Status != tc.status {
				t.Fatalf("%s: status = %d, want %d (%q)", tc.name, resp.Status, tc.status, resp.Body)
			}
		})
	}

	// PUT without Content-Length -> 411 length_required
	conn, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", h.port), 6*time.Second)
	if err != nil {
		t.Fatalf("dial 411: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
	var noLen bytes.Buffer
	fmt.Fprintf(&noLen, "PUT %s HTTP/1.1\r\nHost: 127.0.0.1:%d\r\n", proxyFile, h.port)
	for _, hp := range mapToHeaderPairs(h.guard) {
		fmt.Fprintf(&noLen, "%s: %s\r\n", hp.Key, hp.Value)
	}
	noLen.WriteString("Content-Type: application/octet-stream\r\n\r\n")
	if _, err := conn.Write(noLen.Bytes()); err != nil {
		t.Fatalf("write 411 req: %v", err)
	}
	_, body411 := h.readJSONResponse(conn, 411)
	if body411["error"] != "length_required" {
		t.Fatalf("411 error = %v, want length_required", body411["error"])
	}

	// Duplicate Content-Length and trailing bytes after Content-Length: 0 -> 400
	for _, tc := range []struct {
		extra string
		tail  []byte
	}{
		{"Content-Length: 3\r\n", []byte("ab")},
		{"", proxyBlock},
	} {
		sock := h.partial(proxyFile, tc.tail, 0, tc.extra)
		h.readJSONResponse(sock, 400)
		_ = sock.Close()
	}

	if reqs := srv.getRequests(); len(reqs) != 0 {
		t.Fatalf("rejected writes reached upstream: %#v", reqs)
	}
}

func TestProxyStreamingCancellationAndIndependentNetworkLoss(t *testing.T) {
	h, srv := setupProxyFixture(t)

	pausedPath := proxyPrefix + "/files/paused"
	peer := h.partial(pausedPath, proxyBlock, 3*len(proxyBlock), "")
	if !srv.started[pausedPath].wait(5 * time.Second) {
		t.Fatalf("upstream must receive bytes before the browser finishes")
	}
	if err := peer.CloseWrite(); err != nil {
		t.Fatalf("shutdown write: %v", err)
	}
	_, res := h.readJSONResponse(peer, 400)
	if res["error"] != "incomplete_body" {
		t.Fatalf("cancelled upload error = %v, want incomplete_body", res["error"])
	}
	_ = peer.Close()
	h.waitFor(func() bool { return len(srv.getCancellations()) > 0 }, "upstream cancellation", nil)
	wantCancels := []cancellationRecord{{path: pausedPath, bytes: len(proxyBlock)}}
	if got := srv.getCancellations(); !reflect.DeepEqual(got, wantCancels) {
		t.Fatalf("cancellations = %#v, want %#v", got, wantCancels)
	}

	dropPath := proxyPrefix + "/files/network-drop"
	peer = h.partial(dropPath, proxyBlock, 3*len(proxyBlock), "")
	if !srv.started[dropPath].wait(5 * time.Second) {
		t.Fatalf("upstream did not receive network-drop start")
	}
	_, res = h.readJSONResponse(peer, 502)
	if res["error"] != "bad_upstream_response" {
		t.Fatalf("network-drop error = %v, want bad_upstream_response", res["error"])
	}
	_ = peer.Close()

	if tok := h.json("GET", "/ui/config", nil, 200, nil)["token"]; tok != h.token {
		t.Fatalf("token changed after network drop: got %v, want %q", tok, h.token)
	}
	if got := h.json("PUT", proxyFile, proxyBinary, 201, nil); !reflect.DeepEqual(got, map[string]any{"ok": true}) {
		t.Fatalf("post-drop PUT = %v, want {ok: true}", got)
	}
}

func TestProxyUploadSlotsDoNotBlockLocalSettingsAndRecover(t *testing.T) {
	h, srv := setupProxyFixture(t)

	var pending []*net.TCPConn
	for _, name := range []string{"paused", "paused2"} {
		path := proxyPrefix + "/files/" + name
		pending = append(pending, h.partial(path, proxyBlock, 3*len(proxyBlock), ""))
		if !srv.started[path].wait(5 * time.Second) {
			t.Fatalf("upstream did not receive start for %s", path)
		}
	}
	if got := h.json("PUT", proxyFile, []byte{}, 503, nil)["error"]; got != "busy" {
		t.Fatalf("3rd concurrent upload error = %v, want busy", got)
	}
	if tok := h.json("GET", "/ui/config", nil, 200, nil)["token"]; tok != h.token {
		t.Fatalf("/ui/config token = %v, want %q", tok, h.token)
	}
	for _, peer := range pending {
		_ = peer.CloseWrite()
		h.readJSONResponse(peer, 400)
		_ = peer.Close()
	}
	h.waitFor(func() bool { return len(srv.getCancellations()) == 2 }, "both upstream cancellations", nil)
	if got := h.json("PUT", proxyFile, []byte{}, 201, nil); !reflect.DeepEqual(got, map[string]any{"ok": true}) {
		t.Fatalf("recovery PUT = %v, want {ok: true}", got)
	}
}

func TestProxyEarlyErrorPassthroughAndInvalidUpstreamResponses(t *testing.T) {
	h, srv := setupProxyFixture(t)

	peer := h.partial(proxyPrefix+"/files/refused", proxyBlock, 100*len(proxyBlock), "")
	hdrs, result := h.readJSONResponse(peer, 503)
	want := map[string]any{"error": "catalog_outcome_unknown", "generation": float64(19)}
	if !reflect.DeepEqual(result, want) {
		t.Fatalf("early error result = %#v, want %#v", result, want)
	}
	if hdrs.Get("Retry-After") != "7" {
		t.Fatalf("Retry-After = %q, want 7", hdrs.Get("Retry-After"))
	}
	for _, forbidden := range []string{"Location", "Set-Cookie", "Access-Control-Allow-Origin", "X-Arbitrary"} {
		if _, ok := hdrs[http.CanonicalHeaderKey(forbidden)]; ok {
			t.Fatalf("unexpected forwarded header %s", forbidden)
		}
	}
	_ = peer.Close()

	for _, name := range []string{"redirect", "partial-response"} {
		res := h.json("PUT", proxyPrefix+"/files/"+name, []byte{}, 502, nil)
		if res["error"] != "bad_upstream_response" {
			t.Fatalf("%s error = %v, want bad_upstream_response", name, res["error"])
		}
	}
	if got := len(srv.getRequests()); got != 3 {
		t.Fatalf("upstream request count = %d, want 3 (no redirect follow or retry)", got)
	}
}

func TestRealProxyPublicRoundtripCancellationAndOfflineRecovery(t *testing.T) {
	coreEnv := os.Getenv("OKDISK_TEST_CORE")
	if coreEnv == "" {
		t.Skip("set OKDISK_TEST_CORE (or run make -f client/client.mk test-proxy-real)")
	}
	coreBin, err := filepath.Abs(coreEnv)
	if err != nil {
		t.Fatalf("abs core path: %v", err)
	}
	daemonBin := resolveEnvPath("OKDISK_TEST_DAEMON", "../../build/okdiskd")

	h := newProxyHarness(t)
	state := filepath.Join(h.root, "core-state")
	work := filepath.Join(h.root, "service")
	store := filepath.Join(h.root, "store")
	if err := os.Mkdir(store, 0o755); err != nil {
		t.Fatalf("mkdir store: %v", err)
	}

	initCtx, initCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer initCancel()
	initCmd := exec.CommandContext(initCtx, coreBin, "--state", state, "register", store)
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("core register failed: %v\n%s", err, out)
	}

	adminPort, userPort := reservePort(t), reservePort(t)
	for adminPort == h.port || userPort == h.port || adminPort == userPort {
		adminPort, userPort = reservePort(t), reservePort(t)
	}
	argv := []string{
		daemonBin,
		"--cli", coreBin,
		"--state", state,
		"--service-dir", work,
		"--admin-port", strconv.Itoa(adminPort),
		"--disk-reserve", "0",
	}
	daemon := h.launch("server", argv...)
	h.waitFor(func() bool { return portListening(adminPort) }, "admin listener", daemon)

	listenerBody, _ := json.Marshal(map[string]any{
		"enabled":          true,
		"host":             "127.0.0.1",
		"port":             userPort,
		"max_upload_bytes": 8 * (1 << 20),
	})
	resp, err := rawHTTPRequest(adminPort, "PUT", "/api/listener", listenerBody, mapToHeaderPairs(map[string]string{
		"X-OKDisk-Admin": "1",
		"Content-Type":   "application/json",
	}), 8*time.Second)
	if err != nil || resp.Status != 200 {
		t.Fatalf("enable listener: err=%v status=%d body=%q", err, resp.Status, resp.Body)
	}

	h.configure(userPort)
	if got := h.json("GET", "/v1/health", nil, 200, nil); !reflect.DeepEqual(got, map[string]any{"ok": true}) {
		t.Fatalf("/v1/health = %v, want {ok: true}", got)
	}

	// Browser cannot write to daemon directly, even from the loopback UI origin.
	directHeaders := make(map[string]string, len(h.guard)+1)
	for k, v := range h.guard {
		directHeaders[k] = v
	}
	directHeaders["Content-Type"] = "application/json"
	directResp, err := rawHTTPRequest(userPort, "POST", "/v1/dirs", []byte("{}"), mapToHeaderPairs(directHeaders), 8*time.Second)
	if err != nil {
		t.Fatalf("direct daemon write failed: %v", err)
	}
	if directResp.Status != 403 {
		t.Fatalf("direct daemon write status = %d, want 403", directResp.Status)
	}

	for _, route := range []string{"/api/listener", "/admin/bin", "/admin/files/v1/dirs"} {
		if got := h.json("GET", route, nil, 404, nil)["error"]; got != "not_found" {
			t.Fatalf("GET %s error = %v, want not_found", route, got)
		}
	}

	dirs := "/v1/dirs"
	createdDir := h.json("POST", dirs, map[string]any{"name": "scratch", "replicas": 1}, 201, nil)
	directory := dirs + "/" + createdDir["id"].(string)
	h.json("PATCH", directory, map[string]any{"name": "renamed"}, 200, nil)
	listedDirs := h.json("GET", dirs, nil, 200, nil)["dirs"].([]any)
	var dirNames []string
	for _, d := range listedDirs {
		dirNames = append(dirNames, d.(map[string]any)["name"].(string))
	}
	if !reflect.DeepEqual(dirNames, []string{"renamed"}) {
		t.Fatalf("dir names = %v, want [renamed]", dirNames)
	}

	folders := directory + "/folders"
	files := directory + "/files/"
	h.json("POST", folders, map[string]any{"path": "café +"}, 201, nil)
	invalid := h.json("PATCH", folders, map[string]any{"path": "café +", "new_path": "café +"}, 400, nil)
	if invalid["error"] != "invalid_argument" {
		t.Fatalf("same-path rename error = %v, want invalid_argument", invalid["error"])
	}

	name := quotePath("café +", false) + "/" + quotePath("a #%.bin", false)
	tooLarge := h.partial(files+name, proxyBlock, 8*(1<<20)+1, "")
	_, refusal := h.readJSONResponse(tooLarge, 413)
	if refusal["error"] != "too_large" {
		t.Fatalf("too_large error = %v, want too_large", refusal["error"])
	}
	_ = tooLarge.Close()

	first := h.json("PUT", files+name, proxyBinary, 201, nil)
	if first["sha256"] != sha256Hex(proxyBinary) {
		t.Fatalf("uploaded sha256 = %v, want %s", first["sha256"], sha256Hex(proxyBinary))
	}
	if int(first["size"].(float64)) != len(proxyBinary) {
		t.Fatalf("uploaded size = %v, want %d", first["size"], len(proxyBinary))
	}

	size := len(proxyBinary)
	target := files + name
	rangeCases := []struct {
		spec  string
		start int
		stop  int
	}{
		{"0-65535", 0, 65536},
		{fmt.Sprintf("%d-", size-65536), size - 65536, size},
		{"-65536", size - 65536, size},
		{fmt.Sprintf("%d-%d", size-5, size+10), size - 5, size},
	}
	for _, tc := range rangeCases {
		t.Run("range_"+tc.spec, func(t *testing.T) {
			r, err := rawHTTPRequest(h.port, "GET", target, nil, []headerPair{{Key: "Range", Value: "bytes=" + tc.spec}}, 8*time.Second)
			if err != nil {
				t.Fatalf("range %s: %v", tc.spec, err)
			}
			if r.Status != 206 {
				t.Fatalf("range %s: status = %d, want 206", tc.spec, r.Status)
			}
			if r.Headers["content-length"] != strconv.Itoa(tc.stop-tc.start) {
				t.Fatalf("range %s: content-length = %q, want %d", tc.spec, r.Headers["content-length"], tc.stop-tc.start)
			}
			wantCR := fmt.Sprintf("bytes %d-%d/%d", tc.start, tc.stop-1, size)
			if r.Headers["content-range"] != wantCR {
				t.Fatalf("range %s: content-range = %q, want %q", tc.spec, r.Headers["content-range"], wantCR)
			}
			if !bytes.Equal(r.Body, proxyBinary[tc.start:tc.stop]) {
				t.Fatalf("range %s: body mismatch", tc.spec)
			}
		})
	}

	for _, spec := range []string{fmt.Sprintf("%d-", size), "-0", "3-2"} {
		r, err := rawHTTPRequest(h.port, "GET", target, nil, []headerPair{{Key: "Range", Value: "bytes=" + spec}}, 8*time.Second)
		if err != nil {
			t.Fatalf("416 range %s: %v", spec, err)
		}
		if r.Status != 416 {
			t.Fatalf("416 range %s: status = %d, want 416", spec, r.Status)
		}
		wantCR := fmt.Sprintf("bytes */%d", size)
		if r.Headers["content-range"] != wantCR {
			t.Fatalf("416 range %s: content-range = %q, want %q", spec, r.Headers["content-range"], wantCR)
		}
		if r.Headers["content-length"] != strconv.Itoa(len(r.Body)) {
			t.Fatalf("416 range %s: content-length = %q, want %d", spec, r.Headers["content-length"], len(r.Body))
		}
		var payload map[string]any
		if err := json.Unmarshal(r.Body, &payload); err != nil || payload["error"] != "range_not_satisfiable" {
			t.Fatalf("416 range %s: body = %q", spec, r.Body)
		}
	}

	fullResp, err := rawHTTPRequest(h.port, "GET", target, nil, nil, 8*time.Second)
	if err != nil {
		t.Fatalf("full GET: %v", err)
	}
	if fullResp.Status != 200 || !bytes.Equal(fullResp.Body, proxyBinary) {
		t.Fatalf("full GET: status=%d len=%d", fullResp.Status, len(fullResp.Body))
	}
	if fullResp.Headers["x-content-sha256"] != first["sha256"] {
		t.Fatalf("full GET sha256 = %q, want %v", fullResp.Headers["x-content-sha256"], first["sha256"])
	}
	if _, ok := fullResp.Headers["content-range"]; ok {
		t.Fatalf("full GET should not include content-range")
	}

	h.json("PATCH", folders, map[string]any{"path": "café +", "new_path": "moved"}, 200, nil)
	browse := h.json("GET", directory+"/browse?path=moved", nil, 200, nil)
	entries := browse["entries"].([]any)
	if len(entries) != 1 {
		t.Fatalf("moved browse entries = %v, want 1 entry", entries)
	}
	e0 := entries[0].(map[string]any)
	if e0["name"] != "a #%.bin" || e0["kind"] != "file" || int(e0["size"].(float64)) != len(proxyBinary) {
		t.Fatalf("moved entry = %v", e0)
	}

	file := files + "moved/" + quotePath("a #%.bin", false)
	emptySHA := sha256Hex([]byte{})
	repeat := map[string]string{
		"Idempotency-Key":  "replace.1",
		"X-Content-SHA256": emptySHA,
	}
	if int(h.json("PUT", file, []byte{}, 201, repeat)["size"].(float64)) != 0 {
		t.Fatalf("empty replace size != 0")
	}
	if replayed, _ := h.json("PUT", file, []byte{}, 200, repeat)["replayed"].(bool); !replayed {
		t.Fatalf("idempotent replay did not return replayed=true")
	}

	emptyResp, err := rawHTTPRequest(h.port, "GET", file, nil, nil, 8*time.Second)
	if err != nil {
		t.Fatalf("GET empty file: %v", err)
	}
	if emptyResp.Status != 200 || len(emptyResp.Body) != 0 {
		t.Fatalf("GET empty file: status=%d len=%d", emptyResp.Status, len(emptyResp.Body))
	}
	if emptyResp.Headers["x-content-sha256"] != emptySHA {
		t.Fatalf("empty sha256 = %q, want %q", emptyResp.Headers["x-content-sha256"], emptySHA)
	}
	if !strings.Contains(emptyResp.Headers["content-disposition"], "attachment;") {
		t.Fatalf("content-disposition = %q missing attachment;", emptyResp.Headers["content-disposition"])
	}

	emptyRangeResp, err := rawHTTPRequest(h.port, "GET", file, nil, []headerPair{{Key: "Range", Value: "bytes=0-"}}, 8*time.Second)
	if err != nil {
		t.Fatalf("GET empty range: %v", err)
	}
	var emptyRangeErr map[string]any
	_ = json.Unmarshal(emptyRangeResp.Body, &emptyRangeErr)
	if emptyRangeResp.Status != 416 || emptyRangeResp.Headers["content-range"] != "bytes */0" || emptyRangeErr["error"] != "range_not_satisfiable" {
		t.Fatalf("empty range: status=%d cr=%q body=%q", emptyRangeResp.Status, emptyRangeResp.Headers["content-range"], emptyRangeResp.Body)
	}

	if got := h.json("PUT", file, []byte("not empty"), 400, repeat)["error"]; got != "digest_mismatch" {
		t.Fatalf("digest mismatch error = %v, want digest_mismatch", got)
	}

	cancelled := files + "moved/cancelled.bin"
	uploadsDir := filepath.Join(work, "tmp", "uploads")
	peer := h.partial(cancelled, proxyBlock, 3*len(proxyBlock), "")
	h.waitFor(func() bool {
		ents, err := os.ReadDir(uploadsDir)
		return err == nil && len(ents) > 0
	}, "real daemon receiving partial upload", nil)
	_ = peer.Close()
	h.waitFor(func() bool {
		ents, err := os.ReadDir(uploadsDir)
		return os.IsNotExist(err) || (err == nil && len(ents) == 0)
	}, "real daemon cleanup after cancellation", nil)
	if got := h.json("GET", cancelled, nil, 404, nil)["error"]; got != "not_found" {
		t.Fatalf("cancelled file GET error = %v, want not_found", got)
	}

	// Stop/restart the real daemon independently of the client, with no endpoint or token refresh.
	if code := daemon.terminateAndWaitExitCode(t, 8*time.Second); code != 0 {
		t.Fatalf("daemon exit code = %d, want 0", code)
	}
	if got := h.json("PUT", file, []byte("not stored"), 502, nil)["error"]; got != "upstream_unavailable" {
		t.Fatalf("PUT while daemon stopped error = %v, want upstream_unavailable", got)
	}
	if got := h.json("GET", dirs, nil, 502, nil)["error"]; got != "upstream_unavailable" {
		t.Fatalf("GET /v1/dirs while daemon stopped error = %v, want upstream_unavailable", got)
	}
	if tok := h.json("GET", "/ui/config", nil, 200, nil)["token"]; tok != h.token {
		t.Fatalf("token changed while daemon stopped: %v != %q", tok, h.token)
	}

	restarted := h.launch("restarted", argv...)
	h.waitFor(func() bool { return portListening(userPort) }, "persisted public listener", restarted)
	afterRestart, err := rawHTTPRequest(h.port, "GET", file, nil, nil, 8*time.Second)
	if err != nil || len(afterRestart.Body) != 0 {
		t.Fatalf("GET after restart: err=%v body=%q", err, afterRestart.Body)
	}

	h.json("DELETE", file, nil, 200, nil)
	if got := h.json("GET", file, nil, 404, nil)["error"]; got != "not_found" {
		t.Fatalf("deleted file GET error = %v, want not_found", got)
	}
	h.json("DELETE", folders, map[string]any{"path": "moved"}, 200, nil)
	if ents := h.json("GET", directory+"/browse", nil, 200, nil)["entries"].([]any); len(ents) != 0 {
		t.Fatalf("browse after folder delete = %v, want []", ents)
	}
	h.json("DELETE", directory, nil, 200, nil)
	if ds := h.json("GET", dirs, nil, 200, nil)["dirs"].([]any); len(ds) != 0 {
		t.Fatalf("/v1/dirs after delete = %v, want []", ds)
	}
}
