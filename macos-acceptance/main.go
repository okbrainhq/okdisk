package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	loopbackAddr = "127.0.0.1"
	lsofPath     = "/usr/sbin/lsof"
	formMime     = "application/x-www-form-urlencoded"
)

var (
	defaultPorts = map[int]struct{}{8770: {}, 8771: {}, 8772: {}}
	adminHeaders = map[string]string{"X-OKDisk-Admin": "1"}
	uuidRegex    = regexp.MustCompile(`(?m)^UUID: ([0-9A-Fa-f-]+) `)
	dirIDRegex   = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

func stage(message string) {
	fmt.Printf("==> %s\n", message)
}

func percentEncode(s string, keepSlash bool) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '.' || c == '-' || c == '~' || (keepSlash && c == '/') {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func mediaType(contentType string) string {
	return strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
}

func intInSlice(v int, list []int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func resolvePath(p string) (string, error) {
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	return filepath.Abs(resolved)
}

// portLease holds a bound, non-listening loopback TCP socket to reserve a port or fence an outage.
type portLease struct {
	fd     int
	port   int
	closed bool
}

func leasePort(port int) (*portLease, error) {
	for {
		syscall.ForkLock.RLock()
		fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
		if err == nil {
			syscall.CloseOnExec(fd)
		}
		syscall.ForkLock.RUnlock()
		if err != nil {
			return nil, fmt.Errorf("create loopback lease socket: %w", err)
		}
		if err := syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1); err != nil {
			syscall.Close(fd)
			return nil, fmt.Errorf("setsockopt SO_REUSEADDR: %w", err)
		}
		sa := &syscall.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}}
		if err := syscall.Bind(fd, sa); err != nil {
			syscall.Close(fd)
			return nil, fmt.Errorf("bind %s:%d: %w", loopbackAddr, port, err)
		}
		name, err := syscall.Getsockname(fd)
		if err != nil {
			syscall.Close(fd)
			return nil, fmt.Errorf("getsockname: %w", err)
		}
		boundPort := name.(*syscall.SockaddrInet4).Port
		if _, isDefault := defaultPorts[boundPort]; !isDefault {
			return &portLease{fd: fd, port: boundPort}, nil
		}
		syscall.Close(fd)
		if port != 0 {
			return nil, fmt.Errorf("refusing an OKDisk default port")
		}
	}
}

func (l *portLease) Close() {
	if l != nil && !l.closed {
		l.closed = true
		_ = syscall.Close(l.fd)
	}
}

func tailFile(path string, limit int64) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil
	}
	start := info.Size() - limit
	if start < 0 {
		start = 0
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return nil
	}
	data, _ := io.ReadAll(f)
	return data
}

// Child manages a started helper subprocess in its own process group.
type Child struct {
	Name       string
	StdoutPath string
	StderrPath string

	cmd      *exec.Cmd
	done     chan struct{}
	mu       sync.Mutex
	exitCode int
}

func startChild(name string, command []string, root string, env []string) (*Child, error) {
	stdoutPath := filepath.Join(root, name+".stdout")
	stderrPath := filepath.Join(root, name+".stderr")

	outFile, err := os.Create(stdoutPath)
	if err != nil {
		return nil, err
	}
	errFile, err := os.Create(stderrPath)
	if err != nil {
		outFile.Close()
		return nil, err
	}

	cmd := exec.Command(command[0], command[1:]...)
	cmd.Dir = root
	cmd.Env = env
	cmd.Stdin = nil
	cmd.Stdout = outFile
	cmd.Stderr = errFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		outFile.Close()
		errFile.Close()
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	outFile.Close()
	errFile.Close()

	c := &Child{
		Name:       name,
		StdoutPath: stdoutPath,
		StderrPath: stderrPath,
		cmd:        cmd,
		done:       make(chan struct{}),
	}

	go func() {
		waitErr := cmd.Wait()
		code := 0
		if waitErr != nil {
			code = 1
			if exitErr, ok := waitErr.(*exec.ExitError); ok {
				if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok {
					if ws.Signaled() {
						code = -int(ws.Signal())
					} else {
						code = ws.ExitStatus()
					}
				} else {
					code = exitErr.ExitCode()
				}
			}
		}
		c.mu.Lock()
		c.exitCode = code
		c.mu.Unlock()
		close(c.done)
	}()

	return c, nil
}

func (c *Child) Exited() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

func (c *Child) ExitCode() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.exitCode
}

func (c *Child) Stop(requireZero bool) error {
	if !c.Exited() {
		pid := c.cmd.Process.Pid
		_ = syscall.Kill(pid, syscall.SIGTERM)
		select {
		case <-c.done:
		case <-time.After(15 * time.Second):
			// Escalate only against the process group started by this harness.
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			select {
			case <-c.done:
			case <-time.After(5 * time.Second):
			}
			return fmt.Errorf("%s did not stop on SIGTERM; killed its process group", c.Name)
		}
	}
	if requireZero && c.ExitCode() != 0 {
		return fmt.Errorf("%s exit status %d, expected 0", c.Name, c.ExitCode())
	}
	return nil
}

func (c *Child) Owns(port int) (bool, error) {
	if c.Exited() {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, lsofPath, "-nP", "-a", "-p", strconv.Itoa(c.cmd.Process.Pid),
		fmt.Sprintf("-iTCP:%d", port), "-sTCP:LISTEN", "-Fn")
	out, err := cmd.Output()

	names := make(map[string]struct{})
	for _, line := range bytes.Split(out, []byte("\n")) {
		if bytes.HasPrefix(line, []byte("n")) {
			names[string(line)] = struct{}{}
		}
	}
	if len(names) > 0 {
		expected := fmt.Sprintf("n%s:%d", loopbackAddr, port)
		if len(names) != 1 {
			return false, fmt.Errorf("%s not loopback-only: %v", c.Name, sortedKeys(names))
		}
		if _, ok := names[expected]; !ok {
			return false, fmt.Errorf("%s not loopback-only: %v", c.Name, sortedKeys(names))
		}
	}
	return err == nil && len(names) > 0 && !c.Exited(), nil
}

func (c *Child) AwaitListener(ctx context.Context, port int) error {
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if c.Exited() {
			return fmt.Errorf("%s exited: %d", c.Name, c.ExitCode())
		}
		owns, err := c.Owns(port)
		if err != nil {
			return err
		}
		if owns {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return fmt.Errorf("cannot verify that %s owns loopback port %d; no HTTP probe sent", c.Name, port)
}

// RequestOpts configures an Endpoint HTTP request.
type RequestOpts struct {
	Body     []byte
	JSONBody any
	Headers  map[string]string
	Statuses []int
}

// Endpoint wraps an owned loopback HTTP listener.
type Endpoint struct {
	Owner    *Child
	Port     int
	Headers  map[string]string
	Upstream *Endpoint
	ctx      context.Context

	// Test hooks for unit testing without spawning helper processes.
	baseURL  string
	client   *http.Client
	skipOwns bool
}

func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func (e *Endpoint) httpClient() *http.Client {
	if e.client != nil {
		return e.client
	}
	return &http.Client{
		Timeout: 20 * time.Second,
		Transport: &http.Transport{
			Proxy:              nil,
			DisableKeepAlives:  true,
			DisableCompression: true,
		},
		CheckRedirect: noRedirect,
	}
}

func (e *Endpoint) urlFor(route string) string {
	if e.baseURL != "" {
		return e.baseURL + route
	}
	return fmt.Sprintf("http://%s:%d%s", loopbackAddr, e.Port, route)
}

func (e *Endpoint) Request(method, path string, opts RequestOpts) (http.Header, []byte, error) {
	if !e.skipOwns {
		owns, err := e.Owner.Owns(e.Port)
		if err != nil {
			return nil, nil, err
		}
		if !owns {
			return nil, nil, fmt.Errorf("%s no longer owns loopback port %d", e.Owner.Name, e.Port)
		}
		if e.Upstream != nil {
			upOwns, err := e.Upstream.Owner.Owns(e.Upstream.Port)
			if err != nil {
				return nil, nil, err
			}
			if !upOwns {
				return nil, nil, fmt.Errorf("refusing to proxy to an unowned upstream")
			}
		}
	}

	reqHeaders := make(map[string]string, len(e.Headers)+len(opts.Headers)+1)
	for k, v := range e.Headers {
		reqHeaders[k] = v
	}
	for k, v := range opts.Headers {
		reqHeaders[k] = v
	}

	body := opts.Body
	if opts.JSONBody != nil {
		encoded, err := json.Marshal(opts.JSONBody)
		if err != nil {
			return nil, nil, err
		}
		body = encoded
		reqHeaders["Content-Type"] = "application/json"
	}

	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}

	ctx := e.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, method, e.urlFor(path), bodyReader)
	if err != nil {
		return nil, nil, err
	}
	for k, v := range reqHeaders {
		req.Header.Set(k, v)
	}

	resp, err := e.httpClient().Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024+1))
	if err != nil {
		return nil, nil, err
	}
	if len(data) > 1024*1024 {
		return nil, nil, fmt.Errorf("%s %s: unexpected response size", method, path)
	}

	wanted := opts.Statuses
	if len(wanted) == 0 {
		wanted = []int{200}
	}
	if !intInSlice(resp.StatusCode, wanted) {
		snippet := data
		if len(snippet) > 600 {
			snippet = snippet[:600]
		}
		ownerName := "endpoint"
		if e.Owner != nil {
			ownerName = e.Owner.Name
		}
		return nil, nil, fmt.Errorf("%s %s %s: HTTP %d, expected %v: %q", ownerName, method, path, resp.StatusCode, wanted, snippet)
	}
	return resp.Header, data, nil
}

func (e *Endpoint) JSON(method, path string, opts RequestOpts) (map[string]any, error) {
	headers, data, err := e.Request(method, path, opts)
	if err != nil {
		return nil, err
	}
	if mediaType(headers.Get("Content-Type")) != "application/json" {
		ownerName := "endpoint"
		if e.Owner != nil {
			ownerName = e.Owner.Name
		}
		return nil, fmt.Errorf("%s %s %s: expected JSON, got %s", ownerName, method, path, headers.Get("Content-Type"))
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var decoded any
	if err := dec.Decode(&decoded); err != nil {
		return nil, fmt.Errorf("%s %s: invalid JSON: %w", method, path, err)
	}
	obj, ok := decoded.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s %s: expected a JSON object", method, path)
	}
	return obj, nil
}

// JSON extraction helpers preserving exact integer precision via json.Number.
func asMap(v any) (map[string]any, bool) {
	m, ok := v.(map[string]any)
	return m, ok
}

func asSlice(v any) ([]any, bool) {
	s, ok := v.([]any)
	return s, ok
}

func asString(v any) (string, bool) {
	s, ok := v.(string)
	return s, ok
}

func asBool(v any) (bool, bool) {
	b, ok := v.(bool)
	return b, ok
}

func asInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		val, err := n.Int64()
		return val, err == nil
	case float64:
		return int64(n), float64(int64(n)) == n
	case int64:
		return n, true
	case int:
		return int64(n), true
	default:
		return 0, false
	}
}

func runCommand(timeout time.Duration, name string, args ...string) ([]byte, []byte, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		code = 1
		if exitErr, ok := err.(*exec.ExitError); ok {
			code = exitErr.ExitCode()
		}
	}
	return stdout.Bytes(), stderr.Bytes(), code, err
}

func artifact(bundle, relPath string, executable bool) (string, error) {
	candidate, err := resolvePath(filepath.Join(bundle, relPath))
	if err != nil {
		return "", fmt.Errorf("missing or external bundle artifact: %s (%w)", filepath.Join(bundle, relPath), err)
	}
	rel, err := filepath.Rel(bundle, candidate)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("missing or external bundle artifact: %s", candidate)
	}
	info, err := os.Stat(candidate)
	if err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("missing or external bundle artifact: %s", candidate)
	}
	if executable && syscall.Access(candidate, 1) != nil {
		return "", fmt.Errorf("not executable: %s", candidate)
	}
	return candidate, nil
}

func bundleInfo(bundle string) (map[string]any, error) {
	plistPath, err := artifact(bundle, "Contents/Info.plist", false)
	if err != nil {
		return nil, err
	}
	stdout, stderr, code, err := runCommand(10*time.Second, "/usr/bin/plutil", "-convert", "json", "-o", "-", plistPath)
	if err != nil || code != 0 {
		return nil, fmt.Errorf("cannot read Info.plist in %s: %q", bundle, stderr)
	}
	var info map[string]any
	if err := json.Unmarshal(stdout, &info); err != nil {
		return nil, fmt.Errorf("cannot decode Info.plist JSON in %s: %w", bundle, err)
	}
	return info, nil
}

func setEqual(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

func verifyBundle(app, role string, helpers, resources map[string]struct{}, bundleID string) (map[string]struct{}, error) {
	if filepath.Ext(app) != ".app" {
		return nil, fmt.Errorf("expected a packaged .app: %s", app)
	}
	_, stderr, code, err := runCommand(20*time.Second, "/usr/bin/codesign", "--verify", "--deep", "--strict", app)
	if err != nil || code != 0 {
		return nil, fmt.Errorf("bundle verification failed for %s: %q", app, stderr)
	}

	executable := "OKDisk" + role
	icon := executable + ".icns"
	info, err := bundleInfo(app)
	if err != nil {
		return nil, err
	}
	if v, _ := asString(info["CFBundleExecutable"]); v != executable {
		return nil, fmt.Errorf("wrong main executable in %s", app)
	}
	if v, _ := asString(info["CFBundleIdentifier"]); v != bundleID {
		return nil, fmt.Errorf("wrong bundle ID in %s", app)
	}
	if _, hasRole := info["OKDiskRole"]; hasRole {
		return nil, fmt.Errorf("runtime role selector present in %s", app)
	}
	if v, _ := asString(info["CFBundleIconFile"]); v != icon {
		return nil, fmt.Errorf("wrong CFBundleIconFile in %s: expected %s", app, icon)
	}

	expectedResources := make(map[string]struct{}, len(resources)+1)
	for k := range resources {
		expectedResources[k] = struct{}{}
	}
	expectedResources[icon] = struct{}{}

	dirChecks := []struct {
		dir      string
		expected map[string]struct{}
	}{
		{"MacOS", map[string]struct{}{executable: {}}},
		{"Helpers", helpers},
		{"Resources", expectedResources},
	}
	for _, dc := range dirChecks {
		dirPath := filepath.Join(app, "Contents", dc.dir)
		names := make(map[string]struct{})
		entries, readErr := os.ReadDir(dirPath)
		if readErr == nil {
			for _, e := range entries {
				names[e.Name()] = struct{}{}
			}
		} else if !os.IsNotExist(readErr) {
			return nil, readErr
		}
		if !setEqual(names, dc.expected) {
			return nil, fmt.Errorf("unexpected %s in %s: expected %v, got %v",
				dc.dir, app, sortedKeys(dc.expected), sortedKeys(names))
		}
	}

	if role == "Client" {
		if err := VerifyClientLayout(app); err != nil {
			return nil, err
		}
		if err := VerifyClientLinks(app); err != nil {
			return nil, err
		}
	} else {
		if _, err := os.Lstat(filepath.Join(app, "Contents", "PlugIns")); !os.IsNotExist(err) {
			return nil, fmt.Errorf("unexpected Server plug-in directory")
		}
	}

	if _, err := artifact(app, filepath.Join("Contents", "Resources", icon), false); err != nil {
		return nil, err
	}
	binaryPath, err := artifact(app, filepath.Join("Contents", "MacOS", executable), true)
	if err != nil {
		return nil, err
	}

	// Signatures can differ even if both bundles wrap the same compiled executable.
	stdout, stderr, code, err := runCommand(10*time.Second, "/usr/bin/xcrun", "dwarfdump", "--uuid", binaryPath)
	uuids := make(map[string]struct{})
	for _, m := range uuidRegex.FindAllSubmatch(stdout, -1) {
		uuids[string(m[1])] = struct{}{}
	}
	if err != nil || code != 0 || len(uuids) == 0 {
		return nil, fmt.Errorf("cannot read Mach-O UUID from %s: %q", binaryPath, stderr)
	}
	return uuids, nil
}

func clientToken(client *Endpoint, expectedHost string, expectedPort int) (map[string]string, error) {
	config, err := client.JSON("GET", "/ui/config", RequestOpts{})
	if err != nil {
		return nil, err
	}
	host, _ := asString(config["host"])
	port, ok := asInt64(config["port"])
	if !ok || host != expectedHost || int(port) != expectedPort {
		return nil, fmt.Errorf("unexpected client endpoint")
	}
	token, ok := asString(config["token"])
	if !ok || token == "" {
		return nil, fmt.Errorf("no client UI session token")
	}
	return map[string]string{
		"Origin":            fmt.Sprintf("http://%s:%d", loopbackAddr, client.Port),
		"X-OKDisk-UI-Token": token,
	}, nil
}

func postForm(client *Endpoint, route string, fields map[string]string, ui map[string]string, status int) (map[string]any, error) {
	values := url.Values{}
	for k, v := range fields {
		values.Set(k, v)
	}
	headers := make(map[string]string, len(ui)+1)
	for k, v := range ui {
		headers[k] = v
	}
	headers["Content-Type"] = formMime
	return client.JSON("POST", route, RequestOpts{
		Body:     []byte(values.Encode()),
		Headers:  headers,
		Statuses: []int{status},
	})
}

func fileRoute(base, path string) string {
	return base + "/files/" + percentEncode(path, true)
}

func browse(endpoint *Endpoint, base, path string) ([]map[string]any, error) {
	route := base + "/browse"
	if path != "" {
		route += "?path=" + percentEncode(path, false)
	}
	doc, err := endpoint.JSON("GET", route, RequestOpts{})
	if err != nil {
		return nil, err
	}
	rawEntries, ok := asSlice(doc["entries"])
	if !ok {
		return nil, fmt.Errorf("browse %s: missing entries array", route)
	}
	entries := make([]map[string]any, 0, len(rawEntries))
	for _, item := range rawEntries {
		m, ok := asMap(item)
		if !ok {
			return nil, fmt.Errorf("browse %s: non-object entry", route)
		}
		entries = append(entries, m)
	}
	return entries, nil
}

// Replicas verifies commit records and object payloads directly on both scratch stores.
type Replicas struct {
	Stores [2]string
	IDs    [2]string
}

func (r *Replicas) Commit(dirID string, generation int64, op string, path *string) error {
	var records [2]string
	for i, store := range r.Stores {
		records[i] = filepath.Join(store, "dirs", dirID, "commits", fmt.Sprintf("%020d.json", generation))
	}
	a, err := os.ReadFile(records[0])
	if err != nil {
		return err
	}
	b, err := os.ReadFile(records[1])
	if err != nil {
		return err
	}
	if !bytes.Equal(a, b) {
		return fmt.Errorf("generation %d differs across stores: %v", generation, records)
	}
	dec := json.NewDecoder(bytes.NewReader(a))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return err
	}

	genVal, genOK := asInt64(obj["generation"])
	dirVal, _ := asString(obj["dir_id"])
	opVal, _ := asString(obj["op"])
	repVal, repOK := asInt64(obj["replicas"])
	storesSlice, storesOK := asSlice(obj["stores"])
	actualStores := make(map[string]struct{}, len(storesSlice))
	for _, s := range storesSlice {
		if str, ok := asString(s); ok {
			actualStores[str] = struct{}{}
		}
	}
	expectedStores := map[string]struct{}{r.IDs[0]: {}, r.IDs[1]: {}}

	if !genOK || genVal != generation || dirVal != dirID || opVal != op ||
		!repOK || repVal != 2 || !storesOK || !setEqual(actualStores, expectedStores) {
		return fmt.Errorf("unexpected replica commit: %v", obj)
	}
	if path != nil {
		if p, _ := asString(obj["path"]); p != *path {
			return fmt.Errorf("generation %d committed the wrong path: %v", generation, obj)
		}
	}
	return nil
}

func (r *Replicas) Payload(data []byte) error {
	digest := sha256Hex(data)
	for _, store := range r.Stores {
		objPath := filepath.Join(store, "objects", digest[:2], digest)
		got, err := os.ReadFile(objPath)
		if err != nil {
			return fmt.Errorf("wrong replicated payload on %s: %s (%w)", store, digest, err)
		}
		if !bytes.Equal(got, data) {
			return fmt.Errorf("wrong replicated payload on %s: %s", store, digest)
		}
	}
	return nil
}

func verified(endpoint *Endpoint, route string, expected []byte, degraded bool) (int64, error) {
	headers, body, err := endpoint.Request("GET", route, RequestOpts{})
	if err != nil {
		return 0, err
	}
	if !bytes.Equal(body, expected) {
		return 0, fmt.Errorf("%s: wrong download bytes (length %d)", endpoint.Owner.Name, len(body))
	}
	if headers.Get("X-Content-SHA256") != sha256Hex(expected) {
		return 0, fmt.Errorf("%s: wrong SHA-256 header", endpoint.Owner.Name)
	}
	if (headers.Get("X-OKDisk-Degraded") == "1") != degraded {
		return 0, fmt.Errorf("wrong degraded marker: %v", headers)
	}
	if headers.Get("X-OKDisk-Latest-Unknown") == "1" {
		return 0, fmt.Errorf("server could not prove current generation")
	}
	genStr := headers.Get("X-OKDisk-Generation")
	if genStr == "" {
		return 0, fmt.Errorf("download is missing a numeric generation")
	}
	for i := 0; i < len(genStr); i++ {
		if genStr[i] < '0' || genStr[i] > '9' {
			return 0, fmt.Errorf("download is missing a numeric generation")
		}
	}
	return strconv.ParseInt(genStr, 10, 64)
}

type runConfig struct {
	serverApp         string
	clientApp         string
	benchmarkHTTPOnly bool
	benchRounds       int
	keepScratch       bool
}

type runner struct {
	cfg      runConfig
	root     string
	ctx      context.Context
	children []*Child
	env      []string
}

func newRunner(ctx context.Context, cfg runConfig, root string) (*runner, error) {
	for _, name := range []string{"home", "tmp", "client-state", "store-a", "store-b"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
			return nil, err
		}
	}
	return &runner{
		cfg:  cfg,
		root: root,
		ctx:  ctx,
		env: []string{
			"PATH=/usr/bin:/bin:/usr/sbin:/sbin",
			"LC_ALL=C",
			"HOME=" + filepath.Join(root, "home"),
			"TMPDIR=" + filepath.Join(root, "tmp"),
		},
	}, nil
}

func (r *runner) start(name string, command []string) (*Child, error) {
	child, err := startChild(name, command, r.root, r.env)
	if err != nil {
		return nil, err
	}
	r.children = append(r.children, child)
	return child, nil
}

func (r *runner) benchmark(local, upstream *Endpoint, base, folder string) error {
	for roundID := 1; roundID <= r.cfg.benchRounds; roundID++ {
		trial := fmt.Sprintf("Benchmark %d", roundID)
		parent := folder + "/" + trial
		stage(fmt.Sprintf("Benchmark round %d: seed a fresh tree outside timing", roundID))
		expected, err := Seed(upstream, base, parent, trial)
		if err != nil {
			return err
		}
		localOwns, err := local.Owner.Owns(local.Port)
		if err != nil {
			return err
		}
		upOwns, err := upstream.Owner.Owns(upstream.Port)
		if err != nil {
			return err
		}
		if !localOwns || !upOwns {
			return fmt.Errorf("refusing to benchmark unowned listeners")
		}
		rows, err := Measure(NewBrowserHTTP(local, base, parent), expected, upstream.Owner.StderrPath)
		if err != nil {
			return err
		}
		for _, row := range rows {
			row["round"] = roundID
			encoded, err := json.Marshal(row)
			if err != nil {
				return err
			}
			fmt.Printf("BENCH %s\n", encoded)
		}
	}
	return nil
}

func (r *runner) scenario() error {
	root := r.root
	server, err := resolvePath(r.cfg.serverApp)
	if err != nil {
		return fmt.Errorf("resolve server app %s: %w", r.cfg.serverApp, err)
	}
	client, err := resolvePath(r.cfg.clientApp)
	if err != nil {
		return fmt.Errorf("resolve client app %s: %w", r.cfg.clientApp, err)
	}

	serverHelpers := map[string]struct{}{"okdiskctl": {}, "okdiskd": {}}
	clientHelpers := map[string]struct{}{"okdisk-client": {}}
	emptySet := map[string]struct{}{}

	stage("Verify signed app identities, distinct Mach-O executables and role-only bundle contents")
	serverUUIDs, err := verifyBundle(server, "Server", serverHelpers, emptySet, "org.okdisk.v2.server")
	if err != nil {
		return err
	}
	clientUUIDs, err := verifyBundle(client, "Client", clientHelpers, emptySet, "org.okdisk.v2.client")
	if err != nil {
		return err
	}
	for u := range serverUUIDs {
		if _, dup := clientUUIDs[u]; dup {
			return fmt.Errorf("Server and Client share a compiled main executable")
		}
	}

	// Run both backends from intact, relocated copies of the signed bundles.
	for _, pair := range [][2]string{{server, "OKDisk Server.app"}, {client, "OKDisk Client.app"}} {
		dst := filepath.Join(root, pair[1])
		_, stderr, code, err := runCommand(30*time.Second, "/usr/bin/ditto", pair[0], dst)
		if err != nil || code != 0 {
			return fmt.Errorf("cannot stage intact bundle: %q", stderr)
		}
	}
	server = filepath.Join(root, "OKDisk Server.app")
	client = filepath.Join(root, "OKDisk Client.app")
	if _, err := verifyBundle(server, "Server", serverHelpers, emptySet, "org.okdisk.v2.server"); err != nil {
		return err
	}
	if _, err := verifyBundle(client, "Client", clientHelpers, emptySet, "org.okdisk.v2.client"); err != nil {
		return err
	}

	daemon, err := artifact(server, "Contents/Helpers/okdiskd", true)
	if err != nil {
		return err
	}
	core, err := artifact(server, "Contents/Helpers/okdiskctl", true)
	if err != nil {
		return err
	}
	clientBin, err := artifact(client, "Contents/Helpers/okdisk-client", true)
	if err != nil {
		return err
	}

	adminLease, err := leasePort(0)
	if err != nil {
		return err
	}
	defer adminLease.Close()
	userLease, err := leasePort(0)
	if err != nil {
		return err
	}
	defer userLease.Close()
	clientLease, err := leasePort(0)
	if err != nil {
		return err
	}
	defer clientLease.Close()

	adminPort, userPort, clientPort := adminLease.port, userLease.port, clientLease.port
	if adminPort == userPort || adminPort == clientPort || userPort == clientPort {
		return fmt.Errorf("port allocations must be distinct")
	}

	serverCommand := []string{
		daemon, "--cli", core,
		"--state", filepath.Join(root, "core-state"),
		"--service-dir", filepath.Join(root, "service-state"),
		"--admin-port", strconv.Itoa(adminPort),
		"--cli-timeout", "12",
		"--shutdown-grace", "8",
	}
	clientCommand := []string{
		clientBin, "--port", strconv.Itoa(clientPort),
		"--state", filepath.Join(root, "client-state"),
	}

	adminLease.Close()
	stage("Start packaged daemon and register two empty stores")
	s, err := r.start("server", serverCommand)
	if err != nil {
		return err
	}
	if err := s.AwaitListener(r.ctx, adminPort); err != nil {
		return err
	}
	admin := &Endpoint{Owner: s, Port: adminPort, Headers: adminHeaders, ctx: r.ctx}
	upstream := &Endpoint{Owner: s, Port: userPort, ctx: r.ctx}

	statusDoc, err := admin.JSON("GET", "/api/status", RequestOpts{})
	if err != nil {
		return err
	}
	service, _ := asMap(statusDoc["service"])
	cliAvail, _ := asBool(service["cli_available"])
	cliPathStr, _ := asString(service["cli"])
	cliResolved, _ := resolvePath(cliPathStr)
	stateStr, _ := asString(service["state"])
	serviceDirStr, _ := asString(service["service_dir"])
	if !cliAvail || cliResolved != core ||
		stateStr != filepath.Join(root, "core-state") ||
		serviceDirStr != filepath.Join(root, "service-state") {
		return fmt.Errorf("unexpected post-launch service paths: %v", service)
	}

	listenerDoc, err := admin.JSON("GET", "/api/listener", RequestOpts{})
	if err != nil {
		return err
	}
	listenerCfg, _ := asMap(listenerDoc["config"])
	listenerStatus, _ := asMap(listenerDoc["status"])
	enabledVal, enabledOK := asBool(listenerCfg["enabled"])
	runningVal, _ := asBool(listenerStatus["running"])
	if !enabledOK || enabledVal || runningVal {
		return fmt.Errorf("fresh state unexpectedly has a user listener")
	}

	storeA := filepath.Join(root, "store-a")
	storeB := filepath.Join(root, "store-b")
	var ids [2]string
	for i, p := range [2]string{storeA, storeB} {
		res, err := admin.JSON("POST", "/api/stores", RequestOpts{JSONBody: map[string]any{"path": p}})
		if err != nil {
			return err
		}
		id, ok := asString(res["id"])
		if !ok || id == "" {
			return fmt.Errorf("store registration missing id: %v", res)
		}
		ids[i] = id
	}
	if ids[0] == ids[1] {
		return fmt.Errorf("stores did not register independently")
	}

	assertStores := func(api *Endpoint, online [2]bool) error {
		doc, err := api.JSON("GET", "/api/status", RequestOpts{})
		if err != nil {
			return err
		}
		coreDoc, _ := asMap(doc["core"])
		storesSlice, _ := asSlice(coreDoc["stores"])
		type storeState struct {
			path   string
			online bool
		}
		actual := make(map[string]storeState, len(storesSlice))
		for _, item := range storesSlice {
			sm, _ := asMap(item)
			id, _ := asString(sm["id"])
			p, _ := asString(sm["path"])
			on, _ := asBool(sm["online"])
			actual[id] = storeState{path: p, online: on}
		}
		expected := map[string]storeState{
			ids[0]: {path: storeA, online: online[0]},
			ids[1]: {path: storeB, online: online[1]},
		}
		if len(storesSlice) != 2 || len(actual) != 2 || actual[ids[0]] != expected[ids[0]] || actual[ids[1]] != expected[ids[1]] {
			return fmt.Errorf("unexpected scratch store state: %+v", actual)
		}
		return nil
	}

	if err := assertStores(admin, [2]bool{true, true}); err != nil {
		return err
	}

	stage("Enable the owned loopback user API and configure the packaged C client")
	userLease.Close()
	maxUpload := 1048576
	if r.cfg.benchmarkHTTPOnly {
		maxUpload = MediaSize
	}
	putListener, err := admin.JSON("PUT", "/api/listener", RequestOpts{
		JSONBody: map[string]any{
			"enabled":          true,
			"host":             loopbackAddr,
			"port":             userPort,
			"max_upload_bytes": maxUpload,
		},
	})
	if err != nil {
		return err
	}
	st, _ := asMap(putListener["status"])
	stRunning, _ := asBool(st["running"])
	stHost, _ := asString(st["host"])
	stPort, stPortOK := asInt64(st["port"])
	if !stRunning || stHost != loopbackAddr || !stPortOK || int(stPort) != userPort {
		return fmt.Errorf("unexpected user listener: %v", st)
	}
	health, err := upstream.JSON("GET", "/v1/health", RequestOpts{})
	if err != nil {
		return err
	}
	if okVal, _ := asBool(health["ok"]); !okVal {
		return fmt.Errorf("bad user health response")
	}

	clientLease.Close()
	c, err := r.start("client", clientCommand)
	if err != nil {
		return err
	}
	if err := c.AwaitListener(r.ctx, clientPort); err != nil {
		return err
	}
	local := &Endpoint{Owner: c, Port: clientPort, Upstream: upstream, ctx: r.ctx}

	stage("Verify the browser assets are served by the packaged C helper")
	assets := []struct {
		path    string
		mime    string
		markers [][]byte
	}{
		{"/", "text/html", [][]byte{[]byte("OKDisk Client"), []byte("/app.js"), []byte("/style.css")}},
		{"/app.js", "text/javascript", [][]byte{[]byte("/ui/config")}},
		{"/style.css", "text/css", nil},
	}
	for _, a := range assets {
		headers, data, err := local.Request("GET", a.path, RequestOpts{})
		if err != nil {
			return err
		}
		if mediaType(headers.Get("Content-Type")) != a.mime || len(data) == 0 {
			return fmt.Errorf("missing or invalid browser asset: %s", a.path)
		}
		for _, marker := range a.markers {
			if !bytes.Contains(data, marker) {
				return fmt.Errorf("missing or invalid browser asset: %s", a.path)
			}
		}
	}

	ui, err := clientToken(local, "", 0)
	if err != nil {
		return err
	}
	configured, err := postForm(local, "/ui/config", map[string]string{
		"host": loopbackAddr,
		"port": strconv.Itoa(userPort),
	}, ui, 200)
	if err != nil {
		return err
	}
	cfgHost, _ := asString(configured["host"])
	cfgPort, cfgPortOK := asInt64(configured["port"])
	if cfgHost != loopbackAddr || !cfgPortOK || int(cfgPort) != userPort {
		return fmt.Errorf("client did not save endpoint")
	}
	ui, err = clientToken(local, loopbackAddr, userPort)
	if err != nil {
		return err
	}
	replicas := &Replicas{Stores: [2]string{storeA, storeB}, IDs: ids}

	stage("Create a two-replica dir and folder through the token-protected C proxy")
	const (
		dirName  = "Acceptance tree"
		folder   = "Test folder"
		filename = "data + proof.bin"
	)
	dirBody := map[string]any{"name": dirName, "replicas": 2}
	if _, _, err := local.Request("POST", "/v1/dirs", RequestOpts{
		JSONBody: dirBody,
		Headers:  map[string]string{"Origin": ui["Origin"]},
		Statuses: []int{403},
	}); err != nil {
		return err
	}
	dirsCheck, err := upstream.JSON("GET", "/v1/dirs", RequestOpts{})
	if err != nil {
		return err
	}
	if dirsList, ok := asSlice(dirsCheck["dirs"]); !ok || len(dirsList) != 0 {
		return fmt.Errorf("tokenless write reached server")
	}

	createdDir, err := local.JSON("POST", "/v1/dirs", RequestOpts{
		JSONBody: dirBody,
		Headers:  ui,
		Statuses: []int{201},
	})
	if err != nil {
		return err
	}
	dirID, _ := asString(createdDir["id"])
	if !dirIDRegex.MatchString(dirID) {
		return fmt.Errorf("invalid directory ID: %s", dirID)
	}
	base := "/v1/dirs/" + dirID
	relative := folder + "/" + filename
	route := fileRoute(base, relative)

	assertDirs := func(api *Endpoint) (int64, error) {
		doc, err := api.JSON("GET", "/v1/dirs", RequestOpts{})
		if err != nil {
			return 0, err
		}
		dirs, ok := asSlice(doc["dirs"])
		if !ok || len(dirs) != 1 {
			return 0, fmt.Errorf("unexpected dirs: %v", doc["dirs"])
		}
		d, _ := asMap(dirs[0])
		idVal, _ := asString(d["id"])
		nameVal, _ := asString(d["name"])
		repVal, repOK := asInt64(d["replicas"])
		unkVal, unkOK := asBool(d["latest_unknown"])
		genVal, genOK := asInt64(d["generation"])
		if idVal != dirID || nameVal != dirName || !repOK || repVal != 2 || !unkOK || unkVal || !genOK {
			return 0, fmt.Errorf("unexpected dirs: %v", dirs)
		}
		return genVal, nil
	}

	gen, err := assertDirs(upstream)
	if err != nil {
		return err
	}
	if err := replicas.Commit(dirID, gen, "create", nil); err != nil {
		return err
	}

	if _, err := local.JSON("POST", base+"/folders", RequestOpts{
		JSONBody: map[string]any{"path": folder},
		Headers:  ui,
		Statuses: []int{201},
	}); err != nil {
		return err
	}
	gen, err = assertDirs(upstream)
	if err != nil {
		return err
	}
	folderCopy := folder
	if err := replicas.Commit(dirID, gen, "folder_create", &folderCopy); err != nil {
		return err
	}
	emptyEntries, err := browse(upstream, base, folder)
	if err != nil {
		return err
	}
	if len(emptyEntries) != 0 {
		return fmt.Errorf("created folder is not empty on server")
	}

	if r.cfg.benchmarkHTTPOnly {
		return r.benchmark(local, upstream, base, folder)
	}

	v1 := deterministicBytes("proxy upload", 96*1024+7)
	v2 := deterministicBytes("proxy overwrite", 128*1024+3)

	assertBrowse := func(api *Endpoint, data []byte) error {
		entries, err := browse(api, base, "")
		if err != nil {
			return err
		}
		if len(entries) != 1 {
			return fmt.Errorf("wrong root tree: %v", entries)
		}
		if p, _ := asString(entries[0]["path"]); p != folder {
			return fmt.Errorf("wrong root tree: %v", entries)
		}
		if k, _ := asString(entries[0]["kind"]); k != "folder" {
			return fmt.Errorf("wrong root tree: %v", entries)
		}

		nested, err := browse(api, base, folder)
		if err != nil {
			return err
		}
		if len(nested) != 1 {
			return fmt.Errorf("wrong nested tree: %v", nested)
		}
		p, _ := asString(nested[0]["path"])
		k, _ := asString(nested[0]["kind"])
		sz, szOK := asInt64(nested[0]["size"])
		if p != relative || k != "file" || !szOK || sz != int64(len(data)) {
			return fmt.Errorf("wrong nested tree: %v", nested)
		}
		return nil
	}

	uploadAndVerify := func(data []byte) (int64, error) {
		headers := make(map[string]string, len(ui)+2)
		for k, v := range ui {
			headers[k] = v
		}
		headers["Content-Type"] = "application/octet-stream"
		headers["X-Content-SHA256"] = sha256Hex(data)
		if _, err := local.JSON("PUT", route, RequestOpts{
			Body:     data,
			Headers:  headers,
			Statuses: []int{201},
		}); err != nil {
			return 0, err
		}
		if err := assertBrowse(upstream, data); err != nil {
			return 0, err
		}
		generation, err := verified(upstream, route, data, false)
		if err != nil {
			return 0, err
		}
		relCopy := relative
		if err := replicas.Commit(dirID, generation, "put", &relCopy); err != nil {
			return 0, err
		}
		if err := replicas.Payload(data); err != nil {
			return 0, err
		}
		if err := assertBrowse(local, data); err != nil {
			return 0, err
		}
		proxyGen, err := verified(local, route, data, false)
		if err != nil {
			return 0, err
		}
		if proxyGen != generation {
			return 0, fmt.Errorf("proxy and server generations differ")
		}
		return generation, nil
	}

	stage("Upload binary data through the proxy and verify the real server and both stores")
	if _, err := assertDirs(local); err != nil {
		return err
	}
	generation1, err := uploadAndVerify(v1)
	if err != nil {
		return err
	}

	stage("Overwrite through the same proxy and verify an advanced generation on both stores")
	generation2, err := uploadAndVerify(v2)
	if err != nil {
		return err
	}
	if generation2 <= generation1 {
		return fmt.Errorf("overwrite did not advance the visible generation")
	}

	stage("Hide one store, verify degraded read, restore store and verify normal read")
	hidden := filepath.Join(root, "store-a.offline")
	if err := os.Rename(storeA, hidden); err != nil {
		return err
	}
	degradedErr := func() error {
		defer func() { _ = os.Rename(hidden, storeA) }()
		if err := assertStores(admin, [2]bool{false, true}); err != nil {
			return err
		}
		degGen, err := verified(local, route, v2, true)
		if err != nil {
			return err
		}
		if degGen != generation2 {
			return fmt.Errorf("degraded read did not return the updated generation")
		}
		return nil
	}()
	if degradedErr != nil {
		return degradedErr
	}
	if err := assertStores(admin, [2]bool{true, true}); err != nil {
		return err
	}
	if _, err := verified(local, route, v2, false); err != nil {
		return err
	}

	stage("Stop owned upstream; client must return an error, not cached content")
	if err := s.Stop(true); err != nil {
		return err
	}
	// A non-listening reservation keeps other local programs from taking this port
	// during the outage assertion. If anything already took it, fail without proxying.
	outageErr := func() error {
		ul, err := leasePort(userPort)
		if err != nil {
			return err
		}
		defer ul.Close()
		al, err := leasePort(adminPort)
		if err != nil {
			return err
		}
		defer al.Close()

		offline := &Endpoint{Owner: c, Port: clientPort, ctx: r.ctx}
		for _, offlineRoute := range []string{"/v1/dirs", route} {
			headers, data, err := offline.Request("GET", offlineRoute, RequestOpts{Statuses: []int{502, 504}})
			if err != nil {
				return err
			}
			if mediaType(headers.Get("Content-Type")) != "application/json" {
				return fmt.Errorf("outage response was not JSON: %v", headers)
			}
			var errDoc map[string]any
			if err := json.Unmarshal(data, &errDoc); err != nil {
				return fmt.Errorf("invalid outage JSON: %w", err)
			}
			errCode, _ := asString(errDoc["error"])
			if errCode != "upstream_unavailable" && errCode != "upstream_timeout" {
				return fmt.Errorf("wrong outage error: %v", errDoc)
			}
		}
		return nil
	}()
	if outageErr != nil {
		return outageErr
	}

	stage("Restart server and client on the same scratch state; verify persisted data/config")
	s, err = r.start("server-restart", serverCommand)
	if err != nil {
		return err
	}
	if err := s.AwaitListener(r.ctx, adminPort); err != nil {
		return err
	}
	if err := s.AwaitListener(r.ctx, userPort); err != nil {
		return err
	}
	upstream = &Endpoint{Owner: s, Port: userPort, ctx: r.ctx}
	admin = &Endpoint{Owner: s, Port: adminPort, Headers: adminHeaders, ctx: r.ctx}
	if err := assertStores(admin, [2]bool{true, true}); err != nil {
		return err
	}
	local = &Endpoint{Owner: c, Port: clientPort, Upstream: upstream, ctx: r.ctx}
	if _, err := assertDirs(local); err != nil {
		return err
	}
	if _, err := verified(local, route, v2, false); err != nil {
		return err
	}

	if err := c.Stop(true); err != nil {
		return err
	}
	cl, err := leasePort(clientPort)
	if err != nil {
		return err
	}
	cl.Close()

	c, err = r.start("client-restart", clientCommand)
	if err != nil {
		return err
	}
	if err := c.AwaitListener(r.ctx, clientPort); err != nil {
		return err
	}
	local = &Endpoint{Owner: c, Port: clientPort, Upstream: upstream, ctx: r.ctx}
	if _, err := assertDirs(local); err != nil {
		return err
	}
	if err := assertBrowse(local, v2); err != nil {
		return err
	}
	if _, err := verified(local, route, v2, false); err != nil {
		return err
	}

	ui, err = clientToken(local, loopbackAddr, userPort)
	if err != nil {
		return err
	}

	assertDeleted := func(kind, path, op string) error {
		doc, err := admin.JSON("GET", "/admin/bin", RequestOpts{})
		if err != nil {
			return err
		}
		items, ok := asSlice(doc["items"])
		if !ok {
			return fmt.Errorf("server bin missing items: %v", doc)
		}
		var matches []map[string]any
		for _, raw := range items {
			item, _ := asMap(raw)
			d, _ := asString(item["dir"])
			k, _ := asString(item["kind"])
			p, _ := asString(item["path"])
			if d == dirID && k == kind && p == path {
				matches = append(matches, item)
			}
		}
		if len(matches) != 1 {
			return fmt.Errorf("server bin did not confirm %s deletion: %v", kind, items)
		}
		unk, unkOK := asBool(matches[0]["latest_unknown"])
		delGen, delGenOK := asInt64(matches[0]["deleted_generation"])
		if !unkOK || unk || !delGenOK {
			return fmt.Errorf("server bin did not confirm %s deletion: %v", kind, items)
		}
		pCopy := path
		return replicas.Commit(dirID, delGen, op, &pCopy)
	}

	stage("Delete the file, folder and managed dir through the proxy; verify server bin and replicas")
	if _, err := local.JSON("DELETE", route, RequestOpts{Headers: ui}); err != nil {
		return err
	}
	for _, api := range []*Endpoint{upstream, local} {
		if _, _, err := api.Request("GET", route, RequestOpts{Statuses: []int{404}}); err != nil {
			return err
		}
		entries, err := browse(api, base, folder)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if p, _ := asString(e["path"]); p == relative {
				return fmt.Errorf("deleted file still listed")
			}
		}
	}
	if err := assertDeleted("file", relative, "trash"); err != nil {
		return err
	}

	if _, err := local.JSON("DELETE", base+"/folders", RequestOpts{
		JSONBody: map[string]any{"path": folder},
		Headers:  ui,
	}); err != nil {
		return err
	}
	rootEntries, err := browse(upstream, base, "")
	if err != nil {
		return err
	}
	if len(rootEntries) != 0 {
		return fmt.Errorf("deleted folder still listed on server")
	}
	if err := assertDeleted("folder", folder, "trash_subtree"); err != nil {
		return err
	}

	if _, err := local.JSON("DELETE", base, RequestOpts{Headers: ui}); err != nil {
		return err
	}
	for _, api := range []*Endpoint{upstream, local} {
		doc, err := api.JSON("GET", "/v1/dirs", RequestOpts{})
		if err != nil {
			return err
		}
		if dirs, ok := asSlice(doc["dirs"]); !ok || len(dirs) != 0 {
			return fmt.Errorf("deleted dir still listed")
		}
	}
	return assertDeleted("dir", "", "dir_trash")
}

func (r *runner) cleanup() ([]string, bool) {
	var problems []string
	for i := len(r.children) - 1; i >= 0; i-- {
		if err := r.children[i].Stop(true); err != nil {
			problems = append(problems, err.Error())
		}
	}
	return problems, len(problems) == 0
}

func defaultBundlePath(name string) string {
	p := filepath.Join("build", name)
	if _, err := os.Stat(p); err == nil {
		return p
	}
	parent := filepath.Join("..", "build", name)
	if _, err := os.Stat(parent); err == nil {
		return parent
	}
	return p
}

func runMain(args []string) int {
	fs := flag.NewFlagSet("macos-acceptance", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	verifyClientBundle := fs.String("verify-client-bundle", "", "verify exact layout and dynamic links of a signed Client .app bundle")
	serverApp := fs.String("server-app", defaultBundlePath("OKDisk Server.app"), "path to signed OKDisk Server.app")
	clientApp := fs.String("client-app", defaultBundlePath("OKDisk Client.app"), "path to signed OKDisk Client.app")
	benchmarkHTTPOnly := fs.Bool("benchmark-http-only", false, "measure packaged browser HTTP routes instead of the default write scenario")
	benchRounds := fs.Int("bench-rounds", 2, "number of HTTP benchmark rounds (default: 2)")
	keepScratch := fs.Bool("keep-scratch", false, "retain scratch state and logs")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "unexpected positional arguments: %v\n", fs.Args())
		return 2
	}

	if *verifyClientBundle != "" {
		if err := VerifyClientLayout(*verifyClientBundle); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if err := VerifyClientLinks(*verifyClientBundle); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}

	benchRoundsSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "bench-rounds" {
			benchRoundsSet = true
		}
	})
	if benchRoundsSet && (!*benchmarkHTTPOnly || *benchRounds < 1 || *benchRounds > 10) {
		fmt.Fprintln(os.Stderr, "--bench-rounds must be between 1 and 10 and requires --benchmark-http-only")
		return 2
	}
	if runtime.GOOS != "darwin" || os.Geteuid() == 0 {
		fmt.Fprintln(os.Stderr, "run on macOS as a regular user (no sudo)")
		return 2
	}
	if syscall.Access(lsofPath, 1) != nil {
		fmt.Fprintf(os.Stderr, "%s is required to verify listener ownership\n", lsofPath)
		return 2
	}

	syscall.Umask(0o077)
	rawRoot, err := os.MkdirTemp("", "okdisk-acceptance-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "FAIL: %v\n", err)
		return 1
	}
	root, err := resolvePath(rawRoot)
	if err != nil {
		root = rawRoot
	}
	fmt.Printf("Scratch: %s\n", root)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	var sigMu sync.Mutex
	var sigErr error
	go func() {
		if sig, ok := <-sigCh; ok {
			sigMu.Lock()
			sigErr = fmt.Errorf("interrupted by signal %v", sig)
			sigMu.Unlock()
			cancel()
		}
	}()

	cfg := runConfig{
		serverApp:         *serverApp,
		clientApp:         *clientApp,
		benchmarkHTTPOnly: *benchmarkHTTPOnly,
		benchRounds:       *benchRounds,
		keepScratch:       *keepScratch,
	}

	var r *runner
	var runErr error
	r, runErr = newRunner(ctx, cfg, root)
	if runErr == nil {
		runErr = r.scenario()
	}

	// Do not interrupt teardown of owned child processes with a second signal.
	signal.Stop(sigCh)
	signal.Ignore(syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)

	sigMu.Lock()
	if sigErr != nil && runErr == nil {
		runErr = sigErr
	}
	sigMu.Unlock()

	var problems []string
	safe := true
	if r != nil {
		problems, safe = r.cleanup()
	}

	if runErr != nil || len(problems) > 0 {
		if runErr != nil {
			fmt.Fprintf(os.Stderr, "FAIL: %v\n", runErr)
		} else {
			fmt.Fprintln(os.Stderr, "FAIL: cleanup")
		}
		for _, problem := range problems {
			fmt.Fprintln(os.Stderr, problem)
		}
		if r != nil {
			for _, child := range r.children {
				for _, logPath := range []string{child.StdoutPath, child.StderrPath} {
					text := strings.TrimSpace(string(tailFile(logPath, 4000)))
					if text != "" {
						fmt.Fprintf(os.Stderr, "--- %s (tail) ---\n%s\n", filepath.Base(logPath), text)
					}
				}
			}
		}
	}

	if safe && !cfg.keepScratch {
		_ = os.RemoveAll(root)
	} else {
		fmt.Fprintf(os.Stderr, "Scratch retained: %s\n", root)
	}

	if runErr != nil || len(problems) > 0 {
		return 1
	}
	if cfg.benchmarkHTTPOnly {
		fmt.Println("PASS: packaged browser HTTP benchmark")
	} else {
		fmt.Println("PASS: packaged macOS OKDisk browser and replication acceptance")
	}
	return 0
}

func main() {
	os.Exit(runMain(os.Args[1:]))
}
