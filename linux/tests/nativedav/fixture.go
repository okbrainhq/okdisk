package nativedav

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"okdisk/tests/testutil"
)

const (
	davHost        = "127.0.0.1"
	mib            = 1 << 20
	fixtureDir     = "dav-smoke"
	fixtureFolder  = "Browse & seek"
	fixtureNested  = "nested"
	fixtureEscaped = "100% & <\u96ea> #?.txt"
	fixtureMedia   = "indexed.wav"
	fixtureMTime   = int64(1700000000)

	// Deliberately unaligned and crossing the 64 KiB verification block boundary.
	crossStart = int64((5 << 20) + 65536 - 113)
	crossEnd   = int64((5 << 20) + 65536 + 3982)

	davNS   = "DAV:"
	testNS  = "urn:okdisk:test"
	smokeNS = "urn:okdisk:smoke"
	xmlNS   = "http://www.w3.org/XML/1998/namespace"
	winNS   = "urn:schemas-microsoft-com:"

	allPropBody = `<D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>`

	writableFile = "/docs/report.txt"
)

var (
	fixturePayload   = []byte("fixture bytes: readonly\x00\xff\n")
	writableOriginal = []byte("original report\n")

	dirURL     = targetURL(true, fixtureDir)
	folderURL  = targetURL(true, fixtureDir, fixtureFolder)
	escapedURL = targetURL(false, fixtureDir, fixtureFolder, fixtureEscaped)
	mediaURL   = targetURL(false, fixtureDir, fixtureFolder, fixtureMedia)
	nestedURL  = targetURL(true, fixtureDir, fixtureFolder, fixtureNested)

	statusLineRE = regexp.MustCompile(`^HTTP/1\.[01] ([1-5][0-9]{2})(?: [^\r\n]*)?\r\n$`)
	listeningRE  = regexp.MustCompile(`(?m)^DAV listening on 127\.0\.0\.1:([1-9][0-9]*)$`)

	lockInfoBody = []byte(`<D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope>` +
		`<D:locktype><D:write/></D:locktype><D:owner>loopback test</D:owner></D:lockinfo>`)
	xmlHeaders     = map[string]string{"Content-Type": "application/xml; charset=utf-8"}
	refusedCodes   = []int{403, 405}
	setNotePayload = propPatchBody(`<D:set><D:prop><T:note>First &amp; second</T:note></D:prop></D:set>`)
)

func propPatchBody(properties string) []byte {
	return []byte(`<D:propertyupdate xmlns:D="DAV:" xmlns:T="urn:okdisk:test">` + properties + `</D:propertyupdate>`)
}

func davMediaMiB() int {
	if raw := os.Getenv("OKDISK_DAV_MEDIA_MIB"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 8 && n <= 96 {
			return n
		}
	}
	return 32
}

func httpDate(sec int64) string {
	return time.Unix(sec, 0).UTC().Format(http.TimeFormat)
}

func quoteSegment(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func targetURL(collection bool, segments ...string) string {
	parts := make([]string, len(segments))
	for i, seg := range segments {
		parts[i] = quoteSegment(seg)
	}
	out := "/" + strings.Join(parts, "/")
	if collection {
		out += "/"
	}
	return out
}

func unquoteStrict(s string) (string, error) {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' {
			if i+2 >= len(s) {
				return "", fmt.Errorf("incomplete percent escape in %q", s)
			}
			hi, ok1 := fromHex(s[i+1])
			lo, ok2 := fromHex(s[i+2])
			if !ok1 || !ok2 {
				return "", fmt.Errorf("invalid percent escape in %q", s)
			}
			out = append(out, (hi<<4)|lo)
			i += 2
		} else {
			out = append(out, s[i])
		}
	}
	if !utf8.Valid(out) {
		return "", fmt.Errorf("invalid UTF-8 after unquote of %q", s)
	}
	return string(out), nil
}

func mustUnquote(s string) string {
	out, err := unquoteStrict(s)
	if err != nil {
		panic(err)
	}
	return out
}

func fromHex(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

func splitHref(href string) (rawPath, query, fragment string) {
	s := href
	if idx := strings.Index(s, "://"); idx >= 0 {
		rest := s[idx+3:]
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			s = rest[slash:]
		} else {
			s = ""
		}
	}
	if idx := strings.IndexByte(s, '#'); idx >= 0 {
		fragment = s[idx+1:]
		s = s[:idx]
	}
	if idx := strings.IndexByte(s, '?'); idx >= 0 {
		query = s[idx+1:]
		s = s[:idx]
	}
	return s, query, fragment
}

func isValidEscapedHrefPath(p string) bool {
	if !strings.HasPrefix(p, "/") {
		return false
	}
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c >= 0x80 || c <= 0x20 || c == '<' || c == '>' || c == '"' {
			return false
		}
		if c == '%' {
			if i+2 >= len(p) {
				return false
			}
			if _, ok := fromHex(p[i+1]); !ok {
				return false
			}
			if _, ok := fromHex(p[i+2]); !ok {
				return false
			}
		}
	}
	return true
}

// writeWAVFixture writes a valid 44-byte PCM stereo 48kHz 16-bit WAV header followed by
// deterministic incompressible bytes via testutil.Blob so total file length equals totalBytes.
func writeWAVFixture(path string, totalBytes int64, seedPrefix string) error {
	if totalBytes < 44 {
		return fmt.Errorf("WAV fixture too small: %d", totalBytes)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()

	dataSize := uint32(totalBytes - 44)
	var hdr [44]byte
	copy(hdr[0:4], "RIFF")
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(totalBytes-8))
	copy(hdr[8:12], "WAVE")
	copy(hdr[12:16], "fmt ")
	binary.LittleEndian.PutUint32(hdr[16:20], 16)       // PCM fmt chunk size
	binary.LittleEndian.PutUint16(hdr[20:22], 1)        // PCM format
	binary.LittleEndian.PutUint16(hdr[22:24], 2)        // stereo (2 channels)
	binary.LittleEndian.PutUint32(hdr[24:28], 48000)    // sample rate
	binary.LittleEndian.PutUint32(hdr[28:32], 48000*4)  // byte rate
	binary.LittleEndian.PutUint16(hdr[32:34], 4)        // block align
	binary.LittleEndian.PutUint16(hdr[34:36], 16)       // bits per sample
	copy(hdr[36:40], "data")
	binary.LittleEndian.PutUint32(hdr[40:44], dataSize)
	if _, err := f.Write(hdr[:]); err != nil {
		return err
	}

	remaining := totalBytes - 44
	for n := 0; remaining > 0; n++ {
		part := int(min(remaining, int64(mib)))
		chunk := testutil.Blob(fmt.Sprintf("%s:%d", seedPrefix, n), part)
		if _, err := f.Write(chunk); err != nil {
			return err
		}
		remaining -= int64(part)
	}
	return f.Close()
}

// davFixture mirrors native_dav_fixture.Fixture: a private two-replica real-core state
// containing small entries, an escaped filename with explicit mtime, nested folder, and
// a range-indexed PCM WAV file.
type davFixture struct {
	tb            testing.TB
	Root          string
	State         string
	CLI           string
	MediaPath     string
	Size          int64
	SHA           string
	DirID         string
	Names         []string
	Stores        []string
	FolderListing map[string]bool
	CoreProbe     map[string]any
}

func requireBinaries(tb testing.TB, needDAV bool, needDaemon bool) {
	tb.Helper()
	cli := testutil.CLIPath()
	if !testutil.IsExecutable(cli) {
		tb.Fatalf("missing executable okdiskctl at %s (run make build-core or set OKDISK_CLI)", cli)
	}
	if needDAV {
		dav := testutil.DAVPath()
		if !testutil.IsExecutable(dav) {
			tb.Fatalf("missing executable okdisk-dav at %s (run make native-dav or set OKDISK_DAV)", dav)
		}
	}
	if needDaemon {
		daemon := testutil.DaemonPath()
		if !testutil.IsExecutable(daemon) {
			tb.Fatalf("missing executable okdiskd at %s (set OKDISK_DAEMON)", daemon)
		}
	}
}

func newDAVFixture(tb testing.TB, entries, mediaMiB int) *davFixture {
	tb.Helper()
	requireBinaries(tb, true, false)

	root, err := testutil.RealTempDir("okd-dav-smoke-")
	if err != nil {
		tb.Fatalf("RealTempDir: %v", err)
	}
	tb.Cleanup(func() {
		testutil.ChmodTree(root)
		_ = os.RemoveAll(root)
	})

	f := &davFixture{
		tb:        tb,
		Root:      root,
		State:     filepath.Join(root, "state"),
		CLI:       testutil.CLIPath(),
		MediaPath: filepath.Join(root, fixtureMedia),
		Size:      int64(mediaMiB) * mib,
		Names:     make([]string, entries),
		Stores:    make([]string, 2),
	}
	for i := 0; i < entries; i++ {
		f.Names[i] = fmt.Sprintf("entry-%04d.txt", i)
	}
	for i := 0; i < 2; i++ {
		store := filepath.Join(root, fmt.Sprintf("replica-%d", i))
		if err := os.Mkdir(store, 0o700); err != nil {
			tb.Fatalf("mkdir %s: %v", store, err)
		}
		f.Stores[i] = store
		f.core("register", store)
	}

	dirDoc := f.core("mkdir", fixtureDir, "2")
	f.DirID = testutil.Str(dirDoc, "id")
	if testutil.Int(dirDoc, "replicas") != 2 || len(testutil.Slice(dirDoc, "stores")) != 2 {
		tb.Fatalf("unexpected mkdir output: %v", dirDoc)
	}
	f.core("folder-create", f.DirID, fixtureFolder+"/"+fixtureNested)

	src := filepath.Join(root, "small.src")
	if err := os.WriteFile(src, fixturePayload, 0o600); err != nil {
		tb.Fatalf("write small.src: %v", err)
	}
	putList := make([]string, 0, len(f.Names)+1)
	putList = append(putList, f.Names...)
	putList = append(putList, fixtureNested+"/grandchild.txt")
	sort.Strings(putList)
	for _, name := range putList {
		f.core("put", f.DirID, fixtureFolder+"/"+name, src)
	}
	f.core("create-with-attrs", f.DirID, fixtureFolder+"/"+fixtureEscaped, src,
		fmt.Sprintf("-1:-1:%d", fixtureMTime*1_000_000_000))

	if err := writeWAVFixture(f.MediaPath, f.Size, "okdisk-dav-v1"); err != nil {
		tb.Fatalf("writeWAVFixture: %v", err)
	}
	putMedia := f.core("put", f.DirID, fixtureFolder+"/"+fixtureMedia, f.MediaPath)
	f.SHA = testutil.Str(putMedia, "sha256")

	st, err := os.Stat(f.MediaPath)
	if err != nil || st.Size() != f.Size {
		tb.Fatalf("invalid WAV fixture size: err=%v size=%v want=%d", err, st, f.Size)
	}
	for _, store := range f.Stores {
		obj := filepath.Join(store, "objects", f.SHA[:2], f.SHA)
		ost, err := os.Stat(obj)
		if err != nil || ost.Size() != f.Size {
			tb.Fatalf("missing or wrong-size replica %s: err=%v", obj, err)
		}
	}

	trees, err := filepath.Glob(filepath.Join(f.State, "range-v1", "*", f.SHA[:2], f.SHA+".tree"))
	if err != nil || len(trees) != 1 {
		tb.Fatalf("fixture is missing a complete range index: matches=%v err=%v", trees, err)
	}
	treeStat, err := os.Stat(trees[0])
	rootStat, rerr := os.Stat(strings.TrimSuffix(trees[0], ".tree") + ".root")
	if err != nil || rerr != nil || treeStat.Size() == 0 || rootStat.Size() == 0 {
		tb.Fatalf("empty range index files for %s", trees[0])
	}

	probeOut := filepath.Join(root, "range-probe")
	probe := f.core("get-range", f.DirID, fixtureFolder+"/"+fixtureMedia, probeOut,
		strconv.FormatInt(crossStart, 10), strconv.FormatInt(crossEnd, 10),
		f.SHA, strconv.FormatInt(f.Size, 10))
	gotProbe, err := os.ReadFile(probeOut)
	if err != nil {
		tb.Fatalf("read range-probe: %v", err)
	}
	wantProbe := f.span(crossStart, crossEnd)
	if testutil.Str(probe, "range_verification") != "blocks-v1" || !bytes.Equal(gotProbe, wantProbe) {
		tb.Fatalf("fixture range verification failed: probe=%v len=%d want=%d", probe, len(gotProbe), len(wantProbe))
	}
	f.CoreProbe = map[string]any{
		"range_verification":     probe["range_verification"],
		"object_bytes_read":      probe["object_bytes_read"],
		"range_index_bytes_read": probe["range_index_bytes_read"],
		"staged_bytes":           len(gotProbe),
	}
	_ = os.Remove(probeOut)

	f.FolderListing = map[string]bool{
		mustUnquote(folderURL):  true,
		mustUnquote(nestedURL):  true,
		mustUnquote(escapedURL): false,
		mustUnquote(mediaURL):   false,
	}
	for _, name := range f.Names {
		f.FolderListing[mustUnquote(targetURL(false, fixtureDir, fixtureFolder, name))] = false
	}
	return f
}

func (f *davFixture) core(args ...string) map[string]any {
	f.tb.Helper()
	argv := append([]string{"--state", f.State}, args...)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, f.CLI, argv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		f.tb.Fatalf("okdiskctl %v failed: %v stdout=%q stderr=%q", args, err, stdout.String(), stderr.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		f.tb.Fatalf("invalid JSON from okdiskctl %v: %v raw=%q", args, err, stdout.String())
	}
	return doc
}

func (f *davFixture) span(first, last int64) []byte {
	f.tb.Helper()
	file, err := os.Open(f.MediaPath)
	if err != nil {
		f.tb.Fatalf("open media: %v", err)
	}
	defer file.Close()
	buf := make([]byte, last-first+1)
	if _, err := file.ReadAt(buf, first); err != nil {
		f.tb.Fatalf("ReadAt(%d, %d): %v", first, len(buf), err)
	}
	return buf
}

// davServer manages an okdisk-dav child process bound to an ephemeral loopback port.
type davServer struct {
	tb        testing.TB
	Port      int
	Authority string
	LogPath   string
	cmd       *exec.Cmd
	done      chan error
	stopped   bool
}

type davServerOpts struct {
	Label    string
	Writable bool
	MaxBytes int64
}

func startDAVServer(tb testing.TB, workRoot, stateDir string, opts davServerOpts) *davServer {
	tb.Helper()
	requireBinaries(tb, true, false)

	label := opts.Label
	if label == "" {
		if opts.Writable {
			label = "native-writable"
		} else {
			label = "native"
		}
	}
	work := filepath.Join(workRoot, label)
	if err := os.MkdirAll(work, 0o700); err != nil {
		tb.Fatalf("mkdir %s: %v", work, err)
	}
	scratch := filepath.Join(work, "tmp")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		tb.Fatalf("mkdir %s: %v", scratch, err)
	}
	logPath := filepath.Join(work, "server.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		tb.Fatalf("open log %s: %v", logPath, err)
	}

	argv := []string{"--state", stateDir, "--host", davHost, "--port", "0"}
	if opts.Writable {
		argv = append(argv, "--writable")
	}
	if opts.MaxBytes > 0 {
		argv = append(argv, "--max-bytes", strconv.FormatInt(opts.MaxBytes, 10))
	}

	cmd := exec.Command(testutil.DAVPath(), argv...)
	cmd.Dir = work
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Env = append(os.Environ(), "TMPDIR="+scratch)

	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		tb.Fatalf("start okdisk-dav: %v", err)
	}
	_ = logFile.Close()

	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	srv := &davServer{
		tb:      tb,
		LogPath: logPath,
		cmd:     cmd,
		done:    done,
	}
	tb.Cleanup(srv.Stop)

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			srv.stopped = true
			tb.Fatalf("okdisk-dav exited early (%v):\n%s", err, srv.tailLog())
		default:
		}
		raw, _ := os.ReadFile(logPath)
		if m := listeningRE.FindSubmatch(raw); m != nil {
			port, err := strconv.Atoi(string(m[1]))
			if err != nil {
				tb.Fatalf("bad port in log: %v", err)
			}
			srv.Port = port
			srv.Authority = fmt.Sprintf("%s:%d", davHost, port)
			// Verify OPTIONS readiness.
			conn := dialRaw(tb, port, 5*time.Second)
			probe := conn.do("OPTIONS", "/", nil, nil, 4*mib)
			conn.Close()
			if (probe.Status != 200 && probe.Status != 204) || probe.Header("DAV") == "" {
				tb.Fatalf("unexpected DAV readiness response: status=%d dav=%q\n%s",
					probe.Status, probe.Header("DAV"), srv.tailLog())
			}
			if opts.Writable && !headerHasToken(probe.Header("DAV"), "2") {
				tb.Fatalf("writable native DAV did not advertise DAV class 2: %q", probe.Header("DAV"))
			}
			return srv
		}
		time.Sleep(25 * time.Millisecond)
	}
	srv.Stop()
	tb.Fatalf("okdisk-dav did not become ready:\n%s", srv.tailLog())
	return nil
}

func (s *davServer) tailLog() string {
	raw, err := os.ReadFile(s.LogPath)
	if err != nil {
		return fmt.Sprintf("(unreadable log: %v)", err)
	}
	if len(raw) > 6000 {
		raw = raw[len(raw)-6000:]
	}
	return string(raw)
}

func (s *davServer) Stop() {
	if s.stopped || s.cmd == nil || s.cmd.Process == nil {
		return
	}
	s.stopped = true
	_ = s.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		_ = s.cmd.Process.Kill()
		<-s.done
	}
}

func (s *davServer) URL(path string) string {
	return fmt.Sprintf("http://%s%s", s.Authority, path)
}

// rawReply holds a parsed HTTP/1.1 wire response.
type rawReply struct {
	Status    int
	Headers   http.Header
	Body      []byte
	FirstMS   float64
	TotalMS   float64
	WillClose bool
}

func (r *rawReply) Header(name string) string {
	return r.Headers.Get(name)
}

func (r *rawReply) HasHeader(name string) bool {
	_, ok := r.Headers[textproto.CanonicalMIMEHeaderKey(name)]
	return ok
}

func headerHasToken(val, token string) bool {
	for _, part := range strings.Split(val, ",") {
		if strings.TrimSpace(part) == token {
			return true
		}
	}
	return false
}

func headerTokens(val string) map[string]bool {
	out := make(map[string]bool)
	for _, part := range strings.Split(val, ",") {
		if t := strings.TrimSpace(part); t != "" {
			out[t] = true
		}
	}
	return out
}

// rawConn is a single pinned HTTP/1.1 TCP connection that never reconnects transparently.
type rawConn struct {
	tb        testing.TB
	conn      net.Conn
	br        *bufio.Reader
	authority string
	timeout   time.Duration
}

func dialRaw(tb testing.TB, port int, timeout time.Duration) *rawConn {
	tb.Helper()
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	authority := net.JoinHostPort(davHost, strconv.Itoa(port))
	c, err := net.DialTimeout("tcp4", authority, timeout)
	if err != nil {
		tb.Fatalf("dial %s: %v", authority, err)
	}
	return &rawConn{
		tb:        tb,
		conn:      c,
		br:        bufio.NewReaderSize(c, 64*1024),
		authority: authority,
		timeout:   timeout,
	}
}

func (c *rawConn) Close() {
	if c != nil && c.conn != nil {
		_ = c.conn.Close()
	}
}

func (c *rawConn) do(method, path string, body []byte, headers map[string]string, limit int64) *rawReply {
	c.tb.Helper()
	if limit <= 0 {
		limit = 4 * mib
	}
	if err := c.conn.SetDeadline(time.Now().Add(c.timeout)); err != nil {
		c.tb.Fatalf("SetDeadline: %v", err)
	}

	var reqBuf bytes.Buffer
	fmt.Fprintf(&reqBuf, "%s %s HTTP/1.1\r\n", method, path)
	hasHost := false
	hasCL := false
	hasTE := false
	for k, v := range headers {
		lk := strings.ToLower(k)
		if lk == "host" {
			hasHost = true
		} else if lk == "content-length" {
			hasCL = true
		} else if lk == "transfer-encoding" {
			hasTE = true
		}
		fmt.Fprintf(&reqBuf, "%s: %s\r\n", k, v)
	}
	if !hasHost {
		fmt.Fprintf(&reqBuf, "Host: %s\r\n", c.authority)
	}
	if !hasCL && !hasTE && len(body) > 0 {
		fmt.Fprintf(&reqBuf, "Content-Length: %d\r\n", len(body))
	}
	reqBuf.WriteString("\r\n")
	if len(body) > 0 {
		reqBuf.Write(body)
	}

	started := time.Now()
	if _, err := c.conn.Write(reqBuf.Bytes()); err != nil {
		c.tb.Fatalf("%s %s write: %v", method, path, err)
	}

	reply, err := readRawResponse(c.br, method, limit, started)
	if err != nil {
		c.tb.Fatalf("%s %s read response: %v", method, path, err)
	}
	return reply
}

func (c *rawConn) propfind(path, depth string, body []byte) *rawReply {
	c.tb.Helper()
	if depth == "" {
		depth = "1"
	}
	if body == nil {
		body = []byte(allPropBody)
	}
	return c.do("PROPFIND", path, body, map[string]string{
		"Depth":        depth,
		"Content-Type": "application/xml; charset=utf-8",
	}, 4*mib)
}

func readRawResponse(br *bufio.Reader, method string, limit int64, started time.Time) (*rawReply, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("read status line: %w", err)
	}
	m := statusLineRE.FindStringSubmatch(line)
	if m == nil {
		return nil, fmt.Errorf("invalid HTTP status line: %q", line)
	}
	status, _ := strconv.Atoi(m[1])
	isHTTP10 := strings.HasPrefix(line, "HTTP/1.0 ")

	tp := textproto.NewReader(br)
	mimeHdr, err := tp.ReadMIMEHeader()
	if err != nil {
		return nil, fmt.Errorf("read headers: %w", err)
	}
	hdr := http.Header(mimeHdr)

	connHdr := strings.ToLower(hdr.Get("Connection"))
	willClose := strings.Contains(connHdr, "close") || (isHTTP10 && !strings.Contains(connHdr, "keep-alive"))

	var body []byte
	firstTime := time.Now()
	if status >= 200 && status != 204 && status != 304 && method != "HEAD" {
		te := strings.ToLower(hdr.Get("Transfer-Encoding"))
		if strings.Contains(te, "chunked") {
			var out bytes.Buffer
			gotFirst := false
			for {
				sizeLine, err := br.ReadString('\n')
				if err != nil {
					return nil, fmt.Errorf("read chunk size: %w", err)
				}
				sizeStr := strings.TrimSpace(strings.SplitN(sizeLine, ";", 2)[0])
				sz, err := strconv.ParseInt(sizeStr, 16, 64)
				if err != nil || sz < 0 {
					return nil, fmt.Errorf("invalid chunk size %q", sizeLine)
				}
				if sz == 0 {
					if _, err := tp.ReadMIMEHeader(); err != nil && !errors.Is(err, io.EOF) {
						return nil, fmt.Errorf("read chunk trailers: %w", err)
					}
					break
				}
				if int64(out.Len())+sz > limit {
					return nil, fmt.Errorf("chunked body exceeded limit %d", limit)
				}
				if !gotFirst {
					b, err := br.ReadByte()
					if err != nil {
						return nil, fmt.Errorf("read first chunk byte: %w", err)
					}
					firstTime = time.Now()
					gotFirst = true
					out.WriteByte(b)
					if sz > 1 {
						buf := make([]byte, sz-1)
						if _, err := io.ReadFull(br, buf); err != nil {
							return nil, fmt.Errorf("read chunk body: %w", err)
						}
						out.Write(buf)
					}
				} else {
					buf := make([]byte, sz)
					if _, err := io.ReadFull(br, buf); err != nil {
						return nil, fmt.Errorf("read chunk body: %w", err)
					}
					out.Write(buf)
				}
				var crlf [2]byte
				if _, err := io.ReadFull(br, crlf[:]); err != nil || crlf[0] != '\r' || crlf[1] != '\n' {
					return nil, fmt.Errorf("missing chunk CRLF terminator")
				}
			}
			body = out.Bytes()
		} else if clVals, ok := hdr["Content-Length"]; ok && len(clVals) > 0 {
			cl, err := strconv.ParseInt(strings.TrimSpace(clVals[0]), 10, 64)
			if err != nil || cl < 0 {
				return nil, fmt.Errorf("invalid Content-Length %q", clVals[0])
			}
			if cl > limit {
				return nil, fmt.Errorf("body Content-Length %d exceeded limit %d", cl, limit)
			}
			if cl > 0 {
				body = make([]byte, cl)
				b, err := br.ReadByte()
				if err != nil {
					return nil, fmt.Errorf("read first body byte: %w", err)
				}
				firstTime = time.Now()
				body[0] = b
				if cl > 1 {
					if _, err := io.ReadFull(br, body[1:]); err != nil {
						return nil, fmt.Errorf("truncated body: %w", err)
					}
				}
			}
		} else {
			willClose = true
			var out bytes.Buffer
			buf := make([]byte, 32*1024)
			gotFirst := false
			for {
				n, err := br.Read(buf)
				if n > 0 {
					if !gotFirst {
						firstTime = time.Now()
						gotFirst = true
					}
					if int64(out.Len()+n) > limit {
						return nil, fmt.Errorf("body exceeded limit %d", limit)
					}
					out.Write(buf[:n])
				}
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					return nil, fmt.Errorf("read body to EOF: %w", err)
				}
			}
			body = out.Bytes()
		}
	}
	doneTime := time.Now()

	return &rawReply{
		Status:    status,
		Headers:   hdr,
		Body:      body,
		FirstMS:   float64(firstTime.Sub(started).Nanoseconds()) / 1e6,
		TotalMS:   float64(doneTime.Sub(started).Nanoseconds()) / 1e6,
		WillClose: willClose,
	}, nil
}

type wireOpts struct {
	Headers map[string]string
	Body    []byte
	Chunks  [][]byte
	Interim *bool // nil: normal; true: expect 100 then send body; false: expect final rejection without sending body
	Limit   int64
}

func boolPtr(v bool) *bool { return &v }

// wireExchange performs a single raw HTTP/1.1 request with Connection: close and full 100-continue support.
func wireExchange(tb testing.TB, port int, method, path string, opts wireOpts) *rawReply {
	tb.Helper()
	limit := opts.Limit
	if limit <= 0 {
		limit = 4 * mib
	}
	authority := net.JoinHostPort(davHost, strconv.Itoa(port))
	fields := map[string]string{
		"Host":       authority,
		"Connection": "close",
		"User-Agent": "okdisk-native-dav-test",
	}
	for k, v := range opts.Headers {
		fields[k] = v
	}

	var payload []byte
	if opts.Chunks != nil {
		if opts.Body != nil {
			tb.Fatalf("wireExchange: cannot set both Body and Chunks")
		}
		fields["Transfer-Encoding"] = "chunked"
		var cb bytes.Buffer
		for _, ch := range opts.Chunks {
			fmt.Fprintf(&cb, "%X\r\n", len(ch))
			cb.Write(ch)
			cb.WriteString("\r\n")
		}
		cb.WriteString("0\r\n\r\n")
		payload = cb.Bytes()
	} else {
		payload = opts.Body
		fields["Content-Length"] = strconv.Itoa(len(payload))
	}
	if opts.Interim != nil {
		fields["Expect"] = "100-continue"
	}

	// Deterministic header ordering for cleaner diagnostics.
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var head bytes.Buffer
	fmt.Fprintf(&head, "%s %s HTTP/1.1\r\n", method, path)
	for _, k := range keys {
		fmt.Fprintf(&head, "%s: %s\r\n", k, fields[k])
	}
	head.WriteString("\r\n")

	label := fmt.Sprintf("%s %s (%v)", method, path, opts.Headers)
	conn, err := net.DialTimeout("tcp4", authority, 10*time.Second)
	if err != nil {
		tb.Fatalf("%s: dial: %v", label, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))

	br := bufio.NewReaderSize(conn, 64*1024)
	started := time.Now()
	if opts.Interim == nil {
		wire := append(head.Bytes(), payload...)
		if _, err := conn.Write(wire); err != nil {
			tb.Fatalf("%s: write: %v", label, err)
		}
	} else {
		if _, err := conn.Write(head.Bytes()); err != nil {
			tb.Fatalf("%s: write headers: %v", label, err)
		}
	}

	resp, err := readRawResponse(br, method, limit, started)
	if err != nil {
		tb.Fatalf("%s: read response: %v", label, err)
	}
	if opts.Interim != nil && *opts.Interim {
		if resp.Status != 100 {
			tb.Fatalf("%s: expected 100 Continue, got %d %q", label, resp.Status, truncateBytes(resp.Body, 400))
		}
		if _, err := conn.Write(payload); err != nil {
			tb.Fatalf("%s: write body after 100: %v", label, err)
		}
		resp, err = readRawResponse(br, method, limit, started)
		if err != nil {
			tb.Fatalf("%s: read final response: %v", label, err)
		}
	}
	return resp
}

func truncateBytes(b []byte, maxLen int) []byte {
	if len(b) <= maxLen {
		return b
	}
	return b[:maxLen]
}

func expectStatus(tb testing.TB, reply *rawReply, codes ...int) *rawReply {
	tb.Helper()
	if !slices.Contains(codes, reply.Status) {
		tb.Fatalf("expected HTTP status in %v, got %d: %q", codes, reply.Status, truncateBytes(reply.Body, 800))
	}
	return reply
}

// --- WebDAV XML DOM and multistatus/propstat parser ---

type xmlNode struct {
	Name     xml.Name
	Text     string
	Children []*xmlNode
}

func clarkTag(space, local string) string {
	if space == "xml" {
		space = xmlNS
	}
	if space == "" {
		return local
	}
	return "{" + space + "}" + local
}

func (n *xmlNode) tag() string {
	return clarkTag(n.Name.Space, n.Name.Local)
}

func (n *xmlNode) findAll(space, local string) []*xmlNode {
	want := clarkTag(space, local)
	var out []*xmlNode
	for _, ch := range n.Children {
		if ch.tag() == want {
			out = append(out, ch)
		}
	}
	return out
}

func (n *xmlNode) find(space, local string) *xmlNode {
	want := clarkTag(space, local)
	for _, ch := range n.Children {
		if ch.tag() == want {
			return ch
		}
	}
	return nil
}

func (n *xmlNode) findDeep(space, local string) *xmlNode {
	want := clarkTag(space, local)
	for _, ch := range n.Children {
		if ch.tag() == want {
			return ch
		}
		if found := ch.findDeep(space, local); found != nil {
			return found
		}
	}
	return nil
}

func (n *xmlNode) findText(space, local string) (string, bool) {
	ch := n.find(space, local)
	if ch == nil {
		return "", false
	}
	return ch.Text, true
}

func parseXML(data []byte) (*xmlNode, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var stack []*xmlNode
	var root *xmlNode
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name := t.Name
			if name.Space == "xml" {
				name.Space = xmlNS
			}
			node := &xmlNode{Name: name}
			if len(stack) > 0 {
				parent := stack[len(stack)-1]
				parent.Children = append(parent.Children, node)
			} else {
				root = node
			}
			stack = append(stack, node)
		case xml.CharData:
			if len(stack) > 0 {
				top := stack[len(stack)-1]
				if len(top.Children) == 0 {
					top.Text += string(t)
				}
			}
		case xml.EndElement:
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}
	if root == nil {
		return nil, fmt.Errorf("empty XML document")
	}
	return root, nil
}

type propResult struct {
	Status int
	Node   *xmlNode
}

// parseMultistatus validates a 207 DAV multistatus reply and returns path -> (clarkTag -> propResult).
func parseMultistatus(tb testing.TB, reply *rawReply) map[string]map[string]propResult {
	tb.Helper()
	expectStatus(tb, reply, 207)
	root, err := parseXML(reply.Body)
	if err != nil {
		tb.Fatalf("parse multistatus XML: %v\nbody=%q", err, truncateBytes(reply.Body, 800))
	}
	if root.tag() != clarkTag(davNS, "multistatus") {
		tb.Fatalf("wrong XML root: %s", root.tag())
	}
	resources := make(map[string]map[string]propResult)
	for _, resp := range root.findAll(davNS, "response") {
		hrefs := resp.findAll(davNS, "href")
		if len(hrefs) != 1 || hrefs[0].Text == "" {
			tb.Fatalf("DAV response has no unique href")
		}
		rawPath, query, fragment := splitHref(hrefs[0].Text)
		if query != "" || fragment != "" || !isValidEscapedHrefPath(rawPath) {
			tb.Fatalf("invalid escaped href: %q", hrefs[0].Text)
		}
		path, err := unquoteStrict(rawPath)
		if err != nil {
			tb.Fatalf("invalid href %q: %v", hrefs[0].Text, err)
		}
		if _, dup := resources[path]; dup {
			tb.Fatalf("duplicate DAV href: %q", path)
		}
		props := make(map[string]propResult)
		for _, ps := range resp.findAll(davNS, "propstat") {
			statusText, _ := ps.findText(davNS, "status")
			parts := strings.Fields(statusText)
			box := ps.find(davNS, "prop")
			if len(parts) < 2 || !strings.HasPrefix(parts[0], "HTTP/") || box == nil {
				tb.Fatalf("malformed propstat for %s: status=%q", path, statusText)
			}
			code, err := strconv.Atoi(parts[1])
			if err != nil {
				tb.Fatalf("malformed propstat status code %q for %s", parts[1], path)
			}
			for _, prop := range box.Children {
				tag := prop.tag()
				if _, dup := props[tag]; dup {
					tb.Fatalf("duplicate property %s at %s", tag, path)
				}
				props[tag] = propResult{Status: code, Node: prop}
			}
		}
		if len(props) == 0 {
			tb.Fatalf("no properties for %s", path)
		}
		resources[path] = props
	}
	return resources
}

func checkListing(tb testing.TB, reply *rawReply, expected map[string]bool) map[string]map[string]propResult {
	tb.Helper()
	resources := parseMultistatus(tb, reply)
	var missing, unexpected []string
	for k := range expected {
		if _, ok := resources[k]; !ok {
			missing = append(missing, k)
		}
	}
	for k := range resources {
		if _, ok := expected[k]; !ok {
			unexpected = append(unexpected, k)
		}
	}
	if len(missing) > 0 || len(unexpected) > 0 {
		sort.Strings(missing)
		sort.Strings(unexpected)
		tb.Fatalf("DAV href mismatch: missing=%v unexpected=%v", missing, unexpected)
	}
	rtTag := clarkTag(davNS, "resourcetype")
	for path, wantCollection := range expected {
		pr, ok := resources[path][rtTag]
		isColl := pr.Node != nil && pr.Node.find(davNS, "collection") != nil
		if !ok || pr.Status != 200 || isColl != wantCollection {
			tb.Fatalf("wrong resourcetype for %q: ok=%v status=%d isColl=%v want=%v",
				path, ok, pr.Status, isColl, wantCollection)
		}
	}
	return resources
}

func verifyRange(tb testing.TB, reply *rawReply, fixture *davFixture, first, last int64, expected []byte) {
	tb.Helper()
	expectStatus(tb, reply, 206)
	if expected == nil {
		expected = fixture.span(first, last)
	}
	wantCR := fmt.Sprintf("bytes %d-%d/%d", first, last, fixture.Size)
	if got := reply.Header("Content-Range"); got != wantCR {
		tb.Fatalf("wrong Content-Range: got %q, want %q", got, wantCR)
	}
	if got := reply.Header("Content-Length"); got != strconv.Itoa(len(expected)) {
		tb.Fatalf("wrong range Content-Length: got %q, want %d", got, len(expected))
	}
	if !bytes.Equal(reply.Body, expected) {
		tb.Fatalf("wrong range bytes for %d-%d (received %d bytes, want %d)", first, last, len(reply.Body), len(expected))
	}
}

// --- Shared harness for writable_test.go and timestamps_test.go ---

type davHarness struct {
	t      *testing.T
	env    *testutil.Env
	dirID  string
	server *davServer
}

func newReplicaEnv(t *testing.T) (*testutil.Env, string) {
	t.Helper()
	requireBinaries(t, false, false)
	env := testutil.NewEnv(t, 2)
	env.RegisterAll()
	dirID := testutil.Str(env.Mkdir("docs", 2), "id")
	env.Mkdir("other", 2)
	env.PutOK(dirID, "report.txt", writableOriginal)
	return env, dirID
}

func newDAVHarness(t *testing.T, writable bool) *davHarness {
	t.Helper()
	requireBinaries(t, true, false)
	env, dirID := newReplicaEnv(t)
	srv := startDAVServer(t, env.Root, env.State, davServerOpts{
		Label:    "native-dav",
		Writable: writable,
	})
	return &davHarness{
		t:      t,
		env:    env,
		dirID:  dirID,
		server: srv,
	}
}

func (h *davHarness) url(path string) string {
	return h.server.URL(path)
}

func (h *davHarness) coreBytes(relPath string, expected []byte) {
	h.t.Helper()
	code, doc, data := h.env.Get(h.dirID, relPath, testutil.RunOpts{})
	if code != 0 {
		h.t.Fatalf("core get %s failed: code=%d doc=%v", relPath, code, doc)
	}
	if !bytes.Equal(data, expected) {
		h.t.Fatalf("core get %s mismatch: got %q want %q", relPath, truncateBytes(data, 120), truncateBytes(expected, 120))
	}
}

func (h *davHarness) bins() []map[string]any {
	h.t.Helper()
	raw := testutil.Slice(h.env.OK("trash-list"), "items")
	out := make([]map[string]any, 0, len(raw))
	for _, it := range raw {
		if m, ok := it.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func (h *davHarness) generation() int64 {
	h.t.Helper()
	return testutil.Int64(h.env.DirStatus(h.dirID), "generation")
}

func (h *davHarness) req(method, path string, expected []int, opts wireOpts) *rawReply {
	h.t.Helper()
	resp := wireExchange(h.t, h.server.Port, method, path, opts)
	return expectStatus(h.t, resp, expected...)
}

func (h *davHarness) req1(method, path string, expected int, opts wireOpts) *rawReply {
	h.t.Helper()
	return h.req(method, path, []int{expected}, opts)
}

func (h *davHarness) contents(path string, expected []byte) {
	h.t.Helper()
	resp := h.req1("GET", path, 200, wireOpts{})
	if !bytes.Equal(resp.Body, expected) {
		h.t.Fatalf("GET %s mismatch: got %q want %q", path, truncateBytes(resp.Body, 120), truncateBytes(expected, 120))
	}
}

func (h *davHarness) transfer(method, src, dst string, expected []int, overwrite string, extra map[string]string) *rawReply {
	h.t.Helper()
	if overwrite == "" {
		overwrite = "T"
	}
	hdrs := map[string]string{
		"Destination": h.url(dst),
		"Overwrite":   overwrite,
	}
	for k, v := range extra {
		hdrs[k] = v
	}
	return h.req(method, src, expected, wireOpts{Headers: hdrs})
}

func (h *davHarness) propfind(path, selector, depth string) *xmlNode {
	h.t.Helper()
	if depth == "" {
		depth = "0"
	}
	body := []byte(`<D:propfind xmlns:D="DAV:" xmlns:T="urn:okdisk:test">` + selector + `</D:propfind>`)
	hdrs := map[string]string{
		"Content-Type": "application/xml; charset=utf-8",
		"Depth":        depth,
	}
	resp := h.req1("PROPFIND", path, 207, wireOpts{Headers: hdrs, Body: body})
	root, err := parseXML(resp.Body)
	if err != nil {
		h.t.Fatalf("parse PROPFIND XML for %s: %v", path, err)
	}
	return root
}

func (h *davHarness) propstats(root *xmlNode, path string) map[string]propResult {
	h.t.Helper()
	if root.tag() != clarkTag(davNS, "multistatus") {
		h.t.Fatalf("expected DAV:multistatus, got %s", root.tag())
	}
	wantTrim := strings.TrimRight(path, "/")
	var matches []*xmlNode
	for _, r := range root.findAll(davNS, "response") {
		hrefText, _ := r.findText(davNS, "href")
		rawPath, _, _ := splitHref(hrefText)
		dec, err := unquoteStrict(rawPath)
		if err == nil && strings.TrimRight(dec, "/") == wantTrim {
			matches = append(matches, r)
		}
	}
	if len(matches) != 1 {
		h.t.Fatalf("expected 1 response matching %q, got %d", path, len(matches))
	}
	result := make(map[string]propResult)
	for _, group := range matches[0].findAll(davNS, "propstat") {
		statusText, _ := group.findText(davNS, "status")
		parts := strings.Fields(statusText)
		if len(parts) < 2 {
			h.t.Fatalf("malformed propstat status %q", statusText)
		}
		code, err := strconv.Atoi(parts[1])
		if err != nil {
			h.t.Fatalf("bad propstat status code %q", parts[1])
		}
		box := group.find(davNS, "prop")
		if box == nil {
			h.t.Fatalf("missing DAV:prop in propstat")
		}
		for _, prop := range box.Children {
			tag := prop.tag()
			if _, dup := result[tag]; dup {
				h.t.Fatalf("duplicate property %s", tag)
			}
			result[tag] = propResult{Status: code, Node: prop}
		}
	}
	return result
}

var lockTokenRE = regexp.MustCompile(`^<[^<>:\s]+:[^<>\s]+>$`)

func (h *davHarness) lock(path string, expected int, timeout string) string {
	h.t.Helper()
	if expected == 0 {
		expected = 200
	}
	if timeout == "" {
		timeout = "Second-120"
	}
	hdrs := map[string]string{
		"Content-Type": "application/xml; charset=utf-8",
		"Depth":        "0",
		"Timeout":      timeout,
	}
	resp := h.req1("LOCK", path, expected, wireOpts{Headers: hdrs, Body: lockInfoBody})
	token := resp.Header("Lock-Token")
	if !lockTokenRE.MatchString(token) {
		h.t.Fatalf("invalid Lock-Token header: %q", token)
	}
	active := h.activeLock(resp)
	lt := active.find(davNS, "locktoken")
	if lt == nil {
		h.t.Fatalf("missing locktoken in activelock")
	}
	href, _ := lt.findText(davNS, "href")
	if href != token[1:len(token)-1] {
		h.t.Fatalf("activelock token %q != Lock-Token %q", href, token)
	}
	return token
}

func (h *davHarness) activeLock(resp *rawReply) *xmlNode {
	h.t.Helper()
	root, err := parseXML(resp.Body)
	if err != nil {
		h.t.Fatalf("parse LOCK XML: %v\nbody=%q", err, truncateBytes(resp.Body, 400))
	}
	active := root.findDeep(davNS, "activelock")
	if active == nil {
		h.t.Fatalf("missing DAV:activelock in %q", truncateBytes(resp.Body, 400))
	}
	return active
}

func (h *davHarness) assertNoAdmin() {
	h.t.Helper()
	for _, p := range []string{"/v1/admin", "/v1/admin/status"} {
		h.req("GET", p, []int{403, 404, 405}, wireOpts{})
		h.req("PROPFIND", p, []int{403, 404, 405}, wireOpts{Headers: map[string]string{"Depth": "0"}})
	}
}
