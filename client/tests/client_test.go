package clienttests

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const (
	testDirID  = "0123456789abcdef0123456789abcdef"
	testPrefix = "/v1/dirs/" + testDirID
)

var (
	clientTestData = makePatternBytes(256, 512)
	clientTestSHA  = sha256Hex(clientTestData)
)

func makePatternBytes(period, repeats int) []byte {
	out := make([]byte, period*repeats)
	for i := range out {
		out[i] = byte(i % period)
	}
	return out
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func testDir() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		panic("runtime.Caller failed")
	}
	return filepath.Dir(file)
}

func repoRoot() string {
	return filepath.Clean(filepath.Join(testDir(), "..", ".."))
}

func resolveEnvPath(envVar, defaultRelToTestDir string) string {
	val := os.Getenv(envVar)
	if val == "" {
		val = filepath.Join(testDir(), defaultRelToTestDir)
	}
	abs, err := filepath.Abs(val)
	if err != nil {
		return val
	}
	return abs
}

func clientBinaryPath() string {
	return resolveEnvPath("OKDISK_TEST_CLIENT", "../../build/okdisk-client")
}

func resolvedTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return dir
	}
	return resolved
}

func copyBinary(t *testing.T, src, dst string) {
	t.Helper()
	in, err := os.Open(src)
	if err != nil {
		t.Fatalf("open %s: %v", src, err)
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		t.Fatalf("stat %s: %v", src, err)
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode()|0o700)
	if err != nil {
		t.Fatalf("create %s: %v", dst, err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		t.Fatalf("copy %s -> %s: %v", src, dst, err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("close %s: %v", dst, err)
	}
}

func reservePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func quotePath(s string, safeSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		isUnreserved := (c >= 'A' && c <= 'Z') ||
			(c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '.' || c == '_' || c == '~'
		if isUnreserved || (safeSlash && c == '/') {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

type headerPair struct {
	Key   string
	Value string
}

type rawHTTPResp struct {
	Status     int
	Headers    map[string]string
	RawHeaders http.Header
	Body       []byte
}

func mapToHeaderPairs(h map[string]string) []headerPair {
	if len(h) == 0 {
		return nil
	}
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]headerPair, 0, len(keys))
	for _, k := range keys {
		out = append(out, headerPair{Key: k, Value: h[k]})
	}
	return out
}

func rawHTTPRequest(port int, method, path string, body []byte, headers []headerPair, timeout time.Duration) (rawHTTPResp, error) {
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	conn, err := net.DialTimeout("tcp4", addr, timeout)
	if err != nil {
		return rawHTTPResp{}, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))

	var reqBuf bytes.Buffer
	fmt.Fprintf(&reqBuf, "%s %s HTTP/1.1\r\n", method, path)

	hasHost := false
	hasContentLength := false
	hasTransferEncoding := false
	for _, h := range headers {
		switch strings.ToLower(h.Key) {
		case "host":
			hasHost = true
		case "content-length":
			hasContentLength = true
		case "transfer-encoding":
			hasTransferEncoding = true
		}
	}
	if !hasHost {
		fmt.Fprintf(&reqBuf, "Host: 127.0.0.1:%d\r\n", port)
	}
	if body != nil && !hasContentLength && !hasTransferEncoding {
		fmt.Fprintf(&reqBuf, "Content-Length: %d\r\n", len(body))
	}
	for _, h := range headers {
		fmt.Fprintf(&reqBuf, "%s: %s\r\n", h.Key, h.Value)
	}
	reqBuf.WriteString("\r\n")
	if len(body) > 0 {
		reqBuf.Write(body)
	}

	if _, err := conn.Write(reqBuf.Bytes()); err != nil {
		return rawHTTPResp{}, err
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: method})
	if err != nil {
		return rawHTTPResp{}, err
	}
	defer resp.Body.Close()

	data, readErr := io.ReadAll(resp.Body)
	lower := make(map[string]string, len(resp.Header))
	for k, vals := range resp.Header {
		if len(vals) > 0 {
			lower[strings.ToLower(k)] = vals[0]
		}
	}
	return rawHTTPResp{
		Status:     resp.StatusCode,
		Headers:    lower,
		RawHeaders: resp.Header,
		Body:       data,
	}, readErr
}

type rawUpstreamRequest struct {
	Method       string
	Path         string
	RawHeaders   map[string]string
	LowerHeaders map[string]string
	Reader       *bufio.Reader
	Conn         net.Conn
}

func readRawHTTPRequest(conn net.Conn) (*rawUpstreamRequest, error) {
	br := bufio.NewReader(conn)
	line, err := br.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	parts := strings.SplitN(line, " ", 3)
	if len(parts) != 3 {
		return nil, fmt.Errorf("malformed request line: %q", line)
	}
	rawH := make(map[string]string)
	lowerH := make(map[string]string)
	for {
		hline, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hline = strings.TrimRight(hline, "\r\n")
		if hline == "" {
			break
		}
		idx := strings.IndexByte(hline, ':')
		if idx < 0 {
			continue
		}
		k := strings.TrimSpace(hline[:idx])
		v := strings.TrimSpace(hline[idx+1:])
		rawH[k] = v
		lowerH[strings.ToLower(k)] = v
	}
	return &rawUpstreamRequest{
		Method:       parts[0],
		Path:         parts[1],
		RawHeaders:   rawH,
		LowerHeaders: lowerH,
		Reader:       br,
		Conn:         conn,
	}, nil
}

func writeRawHTTPResponse(conn net.Conn, status int, headers []headerPair, body []byte) error {
	statusText := http.StatusText(status)
	if statusText == "" {
		statusText = "Status"
	}
	var head bytes.Buffer
	fmt.Fprintf(&head, "HTTP/1.1 %d %s\r\n", status, statusText)
	for _, h := range headers {
		fmt.Fprintf(&head, "%s: %s\r\n", h.Key, h.Value)
	}
	head.WriteString("\r\n")
	if _, err := conn.Write(head.Bytes()); err != nil {
		return err
	}
	if len(body) > 0 {
		_, err := conn.Write(body)
		return err
	}
	return nil
}

type rawUpstreamServer struct {
	ln      net.Listener
	port    int
	wg      sync.WaitGroup
	closeMu sync.Mutex
	closed  bool
	connsMu sync.Mutex
	conns   map[net.Conn]struct{}
	handler func(*rawUpstreamRequest)
}

func startRawUpstreamServer(network, addr string, handler func(*rawUpstreamRequest)) (*rawUpstreamServer, error) {
	ln, err := net.Listen(network, addr)
	if err != nil {
		return nil, err
	}
	s := &rawUpstreamServer{
		ln:      ln,
		port:    ln.Addr().(*net.TCPAddr).Port,
		conns:   make(map[net.Conn]struct{}),
		handler: handler,
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.connsMu.Lock()
			s.conns[conn] = struct{}{}
			s.connsMu.Unlock()
			s.wg.Add(1)
			go func(c net.Conn) {
				defer s.wg.Done()
				defer func() {
					_ = c.Close()
					s.connsMu.Lock()
					delete(s.conns, c)
					s.connsMu.Unlock()
				}()
				req, err := readRawHTTPRequest(c)
				if err != nil {
					return
				}
				s.handler(req)
			}(conn)
		}
	}()
	return s, nil
}

func (s *rawUpstreamServer) Close() {
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return
	}
	s.closed = true
	s.closeMu.Unlock()
	_ = s.ln.Close()
	s.connsMu.Lock()
	for c := range s.conns {
		_ = c.Close()
	}
	s.connsMu.Unlock()
	s.wg.Wait()
}

// clientUpstream implements the fake upstream HTTP server for client_test.go.
type recordedClientReq struct {
	Path    string
	Headers map[string]string
}

type clientUpstream struct {
	server    *rawUpstreamServer
	port      int
	mu        sync.Mutex
	requests  []recordedClientReq
	shareName string
}

func newClientUpstream(ipv6 bool) (*clientUpstream, error) {
	u := &clientUpstream{shareName: "<test share>"}
	network, addr := "tcp4", "127.0.0.1:0"
	if ipv6 {
		network, addr = "tcp6", "[::1]:0"
	}
	srv, err := startRawUpstreamServer(network, addr, u.handle)
	if err != nil {
		return nil, err
	}
	u.server = srv
	u.port = srv.port
	return u, nil
}

func (u *clientUpstream) Close() {
	if u.server != nil {
		u.server.Close()
	}
}

func (u *clientUpstream) setShareName(name string) {
	u.mu.Lock()
	u.shareName = name
	u.mu.Unlock()
}

func (u *clientUpstream) getShareName() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.shareName
}

func (u *clientUpstream) getRequests() []recordedClientReq {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]recordedClientReq, len(u.requests))
	copy(out, u.requests)
	return out
}

func (u *clientUpstream) sendData(conn net.Conn, status int, kind string, body []byte, size int, extra []headerPair) {
	if size < 0 {
		size = len(body)
	}
	headers := []headerPair{
		{Key: "Content-Type", Value: kind},
		{Key: "Content-Length", Value: strconv.Itoa(size)},
		{Key: "Connection", Value: "close"},
		{Key: "Cache-Control", Value: "public, max-age=9999"},
	}
	headers = append(headers, extra...)
	_ = writeRawHTTPResponse(conn, status, headers, body)
}

func (u *clientUpstream) sendJSON(conn net.Conn, result any, status int, extra []headerPair) {
	raw, _ := json.Marshal(result)
	u.sendData(conn, status, "application/json; charset=utf-8", raw, -1, extra)
}

func (u *clientUpstream) handle(req *rawUpstreamRequest) {
	if req.Method != "GET" {
		u.sendJSON(req.Conn, map[string]any{"error": "method_not_allowed"}, 405, nil)
		return
	}
	headersCopy := make(map[string]string, len(req.RawHeaders))
	for k, v := range req.RawHeaders {
		headersCopy[k] = v
	}
	u.mu.Lock()
	u.requests = append(u.requests, recordedClientReq{Path: req.Path, Headers: headersCopy})
	shareName := u.shareName
	u.mu.Unlock()

	switch {
	case req.Path == "/v1/health":
		u.sendJSON(req.Conn, map[string]any{"ok": true}, 200, nil)
	case req.Path == "/v1/dirs":
		u.sendJSON(req.Conn, map[string]any{
			"dirs": []map[string]any{{"id": testDirID, "name": shareName, "replicas": 2}},
		}, 200, nil)
	case req.Path == testPrefix+"/browse?path=nested%2Fcaf%C3%A9%20%2B%25":
		u.sendJSON(req.Conn, map[string]any{
			"dir":  testDirID,
			"path": "nested/café +%",
			"entries": []map[string]any{{
				"name": "a #%.bin",
				"path": "nested/café +%/a #%.bin",
				"kind": "file",
				"size": len(clientTestData),
			}},
		}, 200, nil)
	case req.Path == testPrefix+"/browse?path=":
		u.sendJSON(req.Conn, map[string]any{
			"dir":  testDirID,
			"path": "",
			"entries": []map[string]any{{
				"name": "nested",
				"path": "nested",
				"kind": "folder",
			}},
		}, 200, nil)
	case req.Path == testPrefix+"/files":
		u.sendJSON(req.Conn, map[string]any{"files": []any{}}, 200, nil)
	case strings.HasPrefix(req.Path, testPrefix+"/files/"):
		parts := strings.Split(req.Path, "/")
		testCase := parts[len(parts)-1]
		switch testCase {
		case "gone":
			u.sendJSON(req.Conn, map[string]any{"error": "not_found"}, 404, nil)
			return
		case "busy":
			u.sendJSON(req.Conn, map[string]any{"error": "busy"}, 503, []headerPair{{Key: "Retry-After", Value: "7"}})
			return
		case "redirect":
			u.sendJSON(req.Conn, map[string]any{}, 302, []headerPair{{Key: "Location", Value: "/api/admin"}})
			return
		}
		data := clientTestData
		if testCase == "empty" {
			data = []byte{}
		}
		digest := sha256Hex(data)
		if testCase == "bad-digest" {
			digest = strings.Repeat("f", 64)
		}
		headers := []headerPair{
			{Key: "X-OKDisk-Generation", Value: "72"},
			{Key: "X-OKDisk-Degraded", Value: "1"},
			{Key: "X-OKDisk-Latest-Unknown", Value: "1"},
			{Key: "Content-Disposition", Value: "inline"},
			{Key: "Set-Cookie", Value: "upstream=bad"},
		}
		if testCase != "no-digest" {
			headers = append(headers, headerPair{Key: "X-Content-SHA256", Value: digest})
		}
		size := len(data)
		switch testCase {
		case "truncated":
			size = len(data) + 10
		case "oversize":
			size = 1024*1024*1024 + 1
		}
		u.sendData(req.Conn, 200, "application/octet-stream", data, size, headers)
	default:
		u.sendJSON(req.Conn, map[string]any{"error": "not_found"}, 404, nil)
	}
}

type managedProc struct {
	cmd     *exec.Cmd
	stdout  bytes.Buffer
	stderr  bytes.Buffer
	done    chan error
	stopped bool
	mu      sync.Mutex
}

func startManagedProc(t *testing.T, dir string, argv ...string) *managedProc {
	t.Helper()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	mp := &managedProc{
		cmd:  cmd,
		done: make(chan error, 1),
	}
	cmd.Stdout = &mp.stdout
	cmd.Stderr = &mp.stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start %v: %v", argv, err)
	}
	go func() {
		mp.done <- cmd.Wait()
	}()
	return mp
}

func (mp *managedProc) exited() (bool, error) {
	select {
	case err := <-mp.done:
		mp.done <- err
		return true, err
	default:
		return false, nil
	}
}

func (mp *managedProc) stopClean(t *testing.T) {
	t.Helper()
	mp.mu.Lock()
	if mp.stopped {
		mp.mu.Unlock()
		return
	}
	mp.stopped = true
	mp.mu.Unlock()

	if mp.cmd.Process != nil {
		_ = mp.cmd.Process.Signal(syscall.SIGTERM)
	}
	select {
	case err := <-mp.done:
		if err != nil {
			t.Fatalf("client exited with error: %v (stdout=%q stderr=%q)", err, mp.stdout.String(), mp.stderr.String())
		}
	case <-time.After(16 * time.Second):
		_ = mp.cmd.Process.Kill()
		<-mp.done
		t.Fatalf("timed out waiting for client to stop (stdout=%q stderr=%q)", mp.stdout.String(), mp.stderr.String())
	}
}

type clientHarness struct {
	t      *testing.T
	bin    string
	root   string
	client string
	state  string
	port   int
	origin string
	fake   *clientUpstream
	proc   *managedProc
	token  string
}

func newClientHarness(t *testing.T) *clientHarness {
	t.Helper()
	root := resolvedTempDir(t)
	bin := clientBinaryPath()
	clientCopy := filepath.Join(root, "okdisk-client")
	copyBinary(t, bin, clientCopy)
	port := reservePort(t)
	h := &clientHarness{
		t:      t,
		bin:    bin,
		root:   root,
		client: clientCopy,
		state:  filepath.Join(root, "private-state"),
		port:   port,
		origin: fmt.Sprintf("http://127.0.0.1:%d", port),
	}
	h.fake = h.startUpstream(false)
	h.start()
	return h
}

func (h *clientHarness) startUpstream(ipv6 bool) *clientUpstream {
	h.t.Helper()
	u, err := newClientUpstream(ipv6)
	if err != nil {
		h.t.Fatalf("start upstream (ipv6=%v): %v", ipv6, err)
	}
	h.t.Cleanup(u.Close)
	return u
}

func (h *clientHarness) start() {
	h.t.Helper()
	mp := startManagedProc(h.t, h.root, h.client, "--port", strconv.Itoa(h.port), "--state", h.state)
	h.proc = mp
	h.t.Cleanup(func() { mp.stopClean(h.t) })

	deadline := time.Now().Add(4 * time.Second)
	for {
		resp, err := rawHTTPRequest(h.port, "GET", "/ui/config", nil, nil, 5*time.Second)
		if err == nil && resp.Status == 200 {
			var cfg map[string]any
			if jerr := json.Unmarshal(resp.Body, &cfg); jerr != nil {
				h.t.Fatalf("decode /ui/config: %v (%q)", jerr, resp.Body)
			}
			h.token, _ = cfg["token"].(string)
			return
		}
		if exited, exitErr := mp.exited(); exited {
			h.t.Fatalf("client did not start: err=%v stdout=%q stderr=%q", exitErr, mp.stdout.String(), mp.stderr.String())
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("client did not listen on port %d", h.port)
		}
		time.Sleep(30 * time.Millisecond)
	}
}

func (h *clientHarness) request(path, method string, body []byte, headers map[string]string) rawHTTPResp {
	h.t.Helper()
	resp, err := rawHTTPRequest(h.port, method, path, body, mapToHeaderPairs(headers), 5*time.Second)
	if err != nil {
		h.t.Fatalf("%s %s failed: %v", method, path, err)
	}
	return resp
}

func (h *clientHarness) get(path string, expected int) map[string]any {
	h.t.Helper()
	resp := h.request(path, "GET", nil, nil)
	if resp.Status != expected {
		preview := resp.Body
		if len(preview) > 400 {
			preview = preview[:400]
		}
		h.t.Fatalf("GET %s: got status %d, want %d (%q)", path, resp.Status, expected, preview)
	}
	if !strings.Contains(resp.Headers["cache-control"], "no-store") {
		h.t.Fatalf("GET %s: cache-control %q missing no-store", path, resp.Headers["cache-control"])
	}
	var out map[string]any
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		h.t.Fatalf("GET %s: invalid json %q: %v", path, resp.Body, err)
	}
	return out
}

func (h *clientHarness) post(path string, fields map[string]string, expected int, extraHeaders map[string]string) map[string]any {
	h.t.Helper()
	headers := map[string]string{
		"Origin":            h.origin,
		"X-OKDisk-UI-Token": h.token,
		"Content-Type":      "application/x-www-form-urlencoded; charset=UTF-8",
		"Sec-Fetch-Site":    "same-origin",
	}
	for k, v := range extraHeaders {
		headers[k] = v
	}
	form := url.Values{}
	for k, v := range fields {
		form.Set(k, v)
	}
	resp := h.request(path, "POST", []byte(form.Encode()), headers)
	if resp.Status != expected {
		h.t.Fatalf("POST %s: got status %d, want %d (%q)", path, resp.Status, expected, resp.Body)
	}
	var out map[string]any
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		h.t.Fatalf("POST %s: invalid json %q: %v", path, resp.Body, err)
	}
	return out
}

func (h *clientHarness) configure(host string, port int) map[string]any {
	h.t.Helper()
	if host == "" {
		host = "127.0.0.1"
	}
	if port == 0 {
		port = h.fake.port
	}
	return h.post("/ui/config", map[string]string{
		"host": host,
		"port": strconv.Itoa(port),
	}, 200, nil)
}

func TestClientEmbeddedResourcesAndAtomicPersistence(t *testing.T) {
	h := newClientHarness(t)

	if got := h.get("/v1/dirs", 503)["error"]; got != "not_configured" {
		t.Fatalf("unconfigured /v1/dirs error = %v, want not_configured", got)
	}

	buildDir := filepath.Dir(h.bin)
	webTheme := filepath.Join(repoRoot(), "linux", "server", "static", "app.css")
	resources := []struct {
		path   string
		source string
		mime   string
	}{
		{"/", filepath.Join(buildDir, "client-obj", "index.html"), "text/html; charset=utf-8"},
		{"/app.js", filepath.Join(buildDir, "client-obj", "app.js"), "text/javascript; charset=utf-8"},
		{"/style.css", webTheme, "text/css; charset=utf-8"},
	}
	for _, tc := range resources {
		resp := h.request(tc.path, "GET", nil, nil)
		if resp.Status != 200 {
			t.Fatalf("GET %s: status = %d, want 200", tc.path, resp.Status)
		}
		wantBytes, err := os.ReadFile(tc.source)
		if err != nil {
			t.Fatalf("read %s: %v", tc.source, err)
		}
		if !bytes.Equal(resp.Body, wantBytes) {
			t.Fatalf("GET %s: body differs from %s", tc.path, tc.source)
		}
		if resp.Headers["content-type"] != tc.mime {
			t.Fatalf("GET %s: content-type = %q, want %q", tc.path, resp.Headers["content-type"], tc.mime)
		}
		if tc.path == "/" {
			if !bytes.Contains(resp.Body, []byte(`href="/style.css"`)) {
				t.Fatalf("GET /: missing href=\"/style.css\"")
			}
			if !bytes.Contains(resp.Body, []byte(`src="/app.js"`)) {
				t.Fatalf("GET /: missing src=\"/app.js\"")
			}
			if resp.Headers["referrer-policy"] != "same-origin" {
				t.Fatalf("GET /: referrer-policy = %q, want same-origin", resp.Headers["referrer-policy"])
			}
		}
		if !strings.Contains(resp.Headers["content-security-policy"], "frame-ancestors") {
			t.Fatalf("GET %s: CSP %q missing frame-ancestors", tc.path, resp.Headers["content-security-policy"])
		}
	}

	for _, bad := range []string{"example.com", "localhost.", "https://localhost", "0.0.0.0", "127.000.0.1"} {
		h.post("/ui/config", map[string]string{"host": bad, "port": strconv.Itoa(h.fake.port)}, 400, nil)
	}
	for _, host := range []string{"127.0.0.1", "localhost"} {
		h.post("/ui/config", map[string]string{"host": host, "port": strconv.Itoa(h.port)}, 400, nil)
	}
	if got := h.configure("LOCALHOST", 0)["host"]; got != "127.0.0.1" {
		t.Fatalf("configure LOCALHOST host = %v, want 127.0.0.1", got)
	}

	endpointPath := filepath.Join(h.state, "endpoint")
	endpointBytes, err := os.ReadFile(endpointPath)
	if err != nil {
		t.Fatalf("read %s: %v", endpointPath, err)
	}
	wantEndpoint := fmt.Sprintf("127.0.0.1\n%d\n", h.fake.port)
	if string(endpointBytes) != wantEndpoint {
		t.Fatalf("endpoint file = %q, want %q", string(endpointBytes), wantEndpoint)
	}
	fInfo, err := os.Stat(endpointPath)
	if err != nil {
		t.Fatalf("stat endpoint: %v", err)
	}
	if perm := fInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("endpoint mode = %04o, want 0600", perm)
	}
	dInfo, err := os.Stat(h.state)
	if err != nil {
		t.Fatalf("stat state dir: %v", err)
	}
	if perm := dInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("state dir mode = %04o, want 0700", perm)
	}

	oldToken := h.token
	h.proc.stopClean(t)
	h.start()
	if h.token == oldToken {
		t.Fatalf("expected new UI token after restart, still got %q", h.token)
	}
	cfg := h.get("/ui/config", 200)
	if cfg["host"] != "127.0.0.1" || int(cfg["port"].(float64)) != h.fake.port {
		t.Fatalf("restarted config = %v, want host=127.0.0.1 port=%d", cfg, h.fake.port)
	}
	health := h.get("/v1/health", 200)
	if !reflect.DeepEqual(health, map[string]any{"ok": true}) {
		t.Fatalf("health = %v, want {ok: true}", health)
	}
}

func TestClientAllowlistedGetsFetchFreshImmediateEntries(t *testing.T) {
	h := newClientHarness(t)
	h.configure("", 0)

	dirs := h.get("/v1/dirs", 200)["dirs"].([]any)
	if dirs[0].(map[string]any)["name"] != "<test share>" {
		t.Fatalf("initial share name = %v, want <test share>", dirs[0])
	}
	h.fake.setShareName("new name")
	dirs = h.get("/v1/dirs", 200)["dirs"].([]any)
	if dirs[0].(map[string]any)["name"] != "new name" {
		t.Fatalf("updated share name = %v, want new name", dirs[0])
	}

	entries := h.get(testPrefix+"/browse", 200)["entries"].([]any)
	if entries[0].(map[string]any)["name"] != "nested" {
		t.Fatalf("root browse entry = %v, want nested", entries[0])
	}
	entries = h.get(testPrefix+"/browse?path=%2Fnested%2Fcaf%C3%A9+%2B%25%2F", 200)["entries"].([]any)
	if entries[0].(map[string]any)["name"] != "a #%.bin" {
		t.Fatalf("nested browse entry = %v, want a #%%.bin", entries[0])
	}
	filesResp := h.get(testPrefix+"/files", 200)
	if !reflect.DeepEqual(filesResp, map[string]any{"files": []any{}}) {
		t.Fatalf("/files = %v, want {files: []}", filesResp)
	}

	reqs := h.fake.getRequests()
	lastHeaders := reqs[len(reqs)-1].Headers
	wantHost := fmt.Sprintf("127.0.0.1:%d", h.fake.port)
	if lastHeaders["Host"] != wantHost {
		t.Fatalf("upstream Host = %q, want %q", lastHeaders["Host"], wantHost)
	}
	if _, ok := lastHeaders["Origin"]; ok {
		t.Fatalf("Origin leaked upstream: %v", lastHeaders)
	}
	if _, ok := lastHeaders["X-OKDisk-UI-Token"]; ok {
		t.Fatalf("X-OKDisk-UI-Token leaked upstream: %v", lastHeaders)
	}

	before := len(reqs)
	cases := []struct {
		url      string
		method   string
		expected int
	}{
		{"/api/listener", "GET", 404},
		{"/admin/files/v1/dirs", "GET", 404},
		{testPrefix + "/browse", "POST", 405},
		{testPrefix + "/bin", "POST", 404},
		{testPrefix + "/browse?path=a&path=b", "GET", 400},
		{testPrefix + "/browse?path=%FF", "GET", 400},
		{testPrefix + "/files/%2e%2e/a", "GET", 400},
		{testPrefix + "/files/a%2Fb", "GET", 400},
		{testPrefix + "/files/%00a", "GET", 400},
		{testPrefix + "/files/%", "GET", 400},
		{"/v1/dirs/invalid/browse", "GET", 400},
	}
	for _, tc := range cases {
		t.Run(tc.method+"_"+tc.url, func(t *testing.T) {
			resp := h.request(tc.url, tc.method, nil, nil)
			if resp.Status != tc.expected {
				t.Fatalf("%s %s: status = %d, want %d", tc.method, tc.url, resp.Status, tc.expected)
			}
			if tc.expected == 405 && resp.Headers["allow"] != "GET" {
				t.Fatalf("%s %s: allow = %q, want GET", tc.method, tc.url, resp.Headers["allow"])
			}
		})
	}
	if got := len(h.fake.getRequests()); got != before {
		t.Fatalf("rejected requests reached upstream: before=%d after=%d", before, got)
	}
}

func TestClientDownloadsAreVerifiedAndErrorsNeverReturnFileBytes(t *testing.T) {
	h := newClientHarness(t)
	h.configure("", 0)

	testFile := testPrefix + "/files/" + quotePath("nested/café +%/a #%.bin", true)
	resp := h.request(testFile, "GET", nil, nil)
	if resp.Status != 200 || !bytes.Equal(resp.Body, clientTestData) {
		t.Fatalf("download failed: status=%d len=%d want 200 len=%d", resp.Status, len(resp.Body), len(clientTestData))
	}
	if resp.Headers["x-content-sha256"] != clientTestSHA {
		t.Fatalf("x-content-sha256 = %q, want %q", resp.Headers["x-content-sha256"], clientTestSHA)
	}
	if resp.Headers["x-okdisk-generation"] != "72" {
		t.Fatalf("x-okdisk-generation = %q, want 72", resp.Headers["x-okdisk-generation"])
	}
	if resp.Headers["x-okdisk-degraded"] != "1" {
		t.Fatalf("x-okdisk-degraded = %q, want 1", resp.Headers["x-okdisk-degraded"])
	}
	if resp.Headers["x-okdisk-latest-unknown"] != "1" {
		t.Fatalf("x-okdisk-latest-unknown = %q, want 1", resp.Headers["x-okdisk-latest-unknown"])
	}
	wantDisp := "attachment; filename*=UTF-8''a%20%23%25.bin"
	if resp.Headers["content-disposition"] != wantDisp {
		t.Fatalf("content-disposition = %q, want %q", resp.Headers["content-disposition"], wantDisp)
	}
	if _, ok := resp.Headers["set-cookie"]; ok {
		t.Fatalf("set-cookie should not be forwarded")
	}
	if !strings.Contains(resp.Headers["cache-control"], "no-store") {
		t.Fatalf("cache-control %q missing no-store", resp.Headers["cache-control"])
	}

	emptyResp := h.request(testPrefix+"/files/empty", "GET", nil, nil)
	if len(emptyResp.Body) != 0 {
		t.Fatalf("empty file body len = %d, want 0", len(emptyResp.Body))
	}

	errCases := []struct {
		name   string
		status int
	}{
		{"bad-digest", 502},
		{"no-digest", 502},
		{"truncated", 502},
		{"oversize", 413},
		{"gone", 404},
		{"busy", 503},
		{"redirect", 502},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			r := h.request(testPrefix+"/files/"+tc.name, "GET", nil, nil)
			if r.Status != tc.status {
				t.Fatalf("%s: status = %d, want %d (%q)", tc.name, r.Status, tc.status, r.Body)
			}
			var payload map[string]any
			if err := json.Unmarshal(r.Body, &payload); err != nil {
				t.Fatalf("%s: invalid json %q: %v", tc.name, r.Body, err)
			}
			if _, ok := payload["error"]; !ok {
				t.Fatalf("%s: missing error key in %v", tc.name, payload)
			}
			if _, ok := r.Headers["content-disposition"]; ok {
				t.Fatalf("%s: unexpected content-disposition header", tc.name)
			}
			if _, ok := r.Headers["location"]; ok {
				t.Fatalf("%s: unexpected location header", tc.name)
			}
			if tc.name == "busy" && r.Headers["retry-after"] != "7" {
				t.Fatalf("busy: retry-after = %q, want 7", r.Headers["retry-after"])
			}
		})
	}

	matches, err := filepath.Glob(filepath.Join(h.state, ".transfer-*"))
	if err != nil {
		t.Fatalf("glob .transfer-*: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("stale transfer temp files left behind: %v", matches)
	}

	h.fake.Close()
	if got := h.get("/v1/health", 502)["error"]; got != "upstream_unavailable" {
		t.Fatalf("/v1/health after upstream close = %v, want upstream_unavailable", got)
	}
}

func TestClientBrowserSettingsSave(t *testing.T) {
	webkit := os.Getenv("OKDISK_TEST_WEBKIT")
	if webkit == "" {
		t.Skip("run make -f client/client.mk test-browser for the WebKit test")
	}
	h := newClientHarness(t)

	for _, tc := range []struct {
		uiHost  string
		setting string
	}{
		{"localhost", "127.0.0.1"},
		{"127.0.0.1", "localhost"},
	} {
		t.Run(tc.uiHost, func(t *testing.T) {
			fake := h.startUpstream(false)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, webkit, fmt.Sprintf("http://%s:%d/", tc.uiHost, h.port), tc.setting, strconv.Itoa(fake.port))
			cmd.Dir = h.root
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("webkit helper failed: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
			}
			lines := strings.Split(strings.TrimRight(stdout.String(), "\r\n"), "\n")
			if len(lines) == 0 || lines[len(lines)-1] != fake.getShareName() {
				t.Fatalf("webkit stdout last line = %q, want %q (full=%q)", lines, fake.getShareName(), stdout.String())
			}
			cfg := h.get("/ui/config", 200)
			if cfg["host"] != "127.0.0.1" || int(cfg["port"].(float64)) != fake.port {
				t.Fatalf("config = %v, want host=127.0.0.1 port=%d", cfg, fake.port)
			}
			wantHeaders := map[string]string{
				"Host":            fmt.Sprintf("127.0.0.1:%d", fake.port),
				"Accept":          "application/json",
				"Accept-Encoding": "identity",
				"Cache-Control":   "no-cache",
				"Connection":      "close",
			}
			wantReqs := []recordedClientReq{
				{Path: "/v1/dirs", Headers: wantHeaders},
				{Path: testPrefix + "/browse?path=", Headers: wantHeaders},
			}
			gotReqs := fake.getRequests()
			if !reflect.DeepEqual(gotReqs, wantReqs) {
				t.Fatalf("upstream requests =\n%#v\nwant\n%#v", gotReqs, wantReqs)
			}
		})
	}
}

func TestClientBrowserGuardsBindMutations(t *testing.T) {
	h := newClientHarness(t)

	getCases := []struct {
		headers  map[string]string
		expected int
	}{
		{map[string]string{"Host": fmt.Sprintf("not-local:%d", h.port)}, 421},
		{map[string]string{"Host": "127.0.0.1:1"}, 421},
		{map[string]string{"Origin": "http://external.invalid"}, 403},
		{map[string]string{"Origin": "null"}, 403},
		{map[string]string{"Sec-Fetch-Site": "same-site"}, 403},
		{map[string]string{"Sec-Fetch-Site": "cross-site"}, 403},
		{map[string]string{"Host": fmt.Sprintf("localhost:%d", h.port)}, 200},
	}
	for _, tc := range getCases {
		resp := h.request("/ui/config", "GET", nil, tc.headers)
		if resp.Status != tc.expected {
			t.Fatalf("GET /ui/config with %v: status = %d, want %d", tc.headers, resp.Status, tc.expected)
		}
		if _, ok := resp.Headers["access-control-allow-origin"]; ok {
			t.Fatalf("GET /ui/config with %v: unexpected access-control-allow-origin", tc.headers)
		}
	}

	fields := map[string]string{"host": "127.0.0.1", "port": strconv.Itoa(h.fake.port)}
	badPostHeaders := []map[string]string{
		{"X-OKDisk-UI-Token": "bad"},
		{"Origin": fmt.Sprintf("http://localhost:%d", h.port)},
		{"Origin": "null"},
		{"Origin": "http://external.invalid"},
		{"Sec-Fetch-Site": "cross-site"},
	}
	for _, hdrs := range badPostHeaders {
		h.post("/ui/config", fields, 403, hdrs)
	}

	form := url.Values{}
	for k, v := range fields {
		form.Set(k, v)
	}
	if resp := h.request("/ui/config", "POST", []byte(form.Encode()), map[string]string{"X-OKDisk-UI-Token": h.token}); resp.Status != 403 {
		t.Fatalf("POST /ui/config without Origin: status = %d, want 403", resp.Status)
	}
	if resp := h.request("/ui/config", "OPTIONS", nil, nil); resp.Status != 405 {
		t.Fatalf("OPTIONS /ui/config: status = %d, want 405", resp.Status)
	}
	if port := int(h.get("/ui/config", 200)["port"].(float64)); port != 0 {
		t.Fatalf("config port = %d, want 0", port)
	}
	if reqs := h.fake.getRequests(); len(reqs) != 0 {
		t.Fatalf("expected 0 upstream requests, got %d", len(reqs))
	}
}

func TestClientRemovedMountRoutesAreUnknown(t *testing.T) {
	h := newClientHarness(t)
	h.configure("", 0)

	cases := []struct {
		path   string
		fields map[string]string
	}{
		{"/ui/mounts", map[string]string{"dir": testDirID, "path": "", "name": "Scratch"}},
		{"/ui/unmount", map[string]string{"id": "1"}},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			if got := h.get(tc.path, 404)["error"]; got != "not_found" {
				t.Fatalf("GET %s error = %v, want not_found", tc.path, got)
			}
			if got := h.post(tc.path, tc.fields, 404, nil)["error"]; got != "not_found" {
				t.Fatalf("POST %s error = %v, want not_found", tc.path, got)
			}
		})
	}
	if reqs := h.fake.getRequests(); len(reqs) != 0 {
		t.Fatalf("expected 0 upstream requests, got %d", len(reqs))
	}
}

func TestClientRemovedFilesystemFlagIsUnknown(t *testing.T) {
	h := newClientHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, h.client, "--check-filesystem")
	cmd.Dir = h.root
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
		t.Fatalf("expected exit code 2, got err=%v stderr=%q", err, stderr.String())
	}
	if !strings.Contains(stderr.String(), "usage:") {
		t.Fatalf("stderr %q missing usage:", stderr.String())
	}
	if strings.Contains(stderr.String(), "--check-filesystem") {
		t.Fatalf("stderr %q should not mention --check-filesystem", stderr.String())
	}
}

func TestClientIPv6NumericUpstream(t *testing.T) {
	h := newClientHarness(t)
	fake, err := newClientUpstream(true)
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	t.Cleanup(fake.Close)

	h.configure("::1", fake.port)
	if got := h.get("/v1/health", 200); !reflect.DeepEqual(got, map[string]any{"ok": true}) {
		t.Fatalf("/v1/health = %v, want {ok: true}", got)
	}
	reqs := fake.getRequests()
	if len(reqs) == 0 {
		t.Fatalf("no upstream requests recorded")
	}
	wantHost := fmt.Sprintf("[::1]:%d", fake.port)
	if got := reqs[len(reqs)-1].Headers["Host"]; got != wantHost {
		t.Fatalf("upstream Host = %q, want %q", got, wantHost)
	}
}
