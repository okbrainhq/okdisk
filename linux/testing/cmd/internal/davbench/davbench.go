package davbench

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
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
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	Host    = "127.0.0.1"
	MiB     = 1 << 20
	Dir     = "dav-smoke"
	Folder  = "Browse & seek"
	Nested  = "nested"
	Escaped = "100% & <\u96ea> #?.txt"
	Media   = "indexed.wav"
	MTime   = int64(1700000000)

	CrossStart = int64((5 << 20) + 65536 - 113)
	CrossEnd   = int64((5 << 20) + 65536 + 3982)

	DAVNS       = "DAV:"
	AllPropBody = `<D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>`
)

var (
	Payload = []byte("fixture bytes: readonly\x00\xff\n")

	DirURL     = TargetURL(true, Dir)
	FolderURL  = TargetURL(true, Dir, Folder)
	EscapedURL = TargetURL(false, Dir, Folder, Escaped)
	MediaURL   = TargetURL(false, Dir, Folder, Media)
	NestedURL  = TargetURL(true, Dir, Folder, Nested)

	statusLineRE = regexp.MustCompile(`^HTTP/1\.[01] ([1-5][0-9]{2})(?: [^\r\n]*)?\r\n$`)
	listeningRE  = regexp.MustCompile(`(?m)^DAV listening on 127\.0\.0\.1:([1-9][0-9]*)$`)
)

func RepoRoot() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "."
	}
	// file is <repo>/linux/testing/cmd/internal/davbench/davbench.go
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", "..", "..", ".."))
}

func DefaultCLI() string {
	if p := os.Getenv("OKDISK_CLI"); p != "" {
		return p
	}
	return filepath.Join(RepoRoot(), "build", "okdiskctl")
}

func DefaultDAV() string {
	if p := os.Getenv("OKDISK_DAV"); p != "" {
		return p
	}
	return filepath.Join(RepoRoot(), "build", "okdisk-dav")
}

func RequireExecutable(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(abs)
	if err != nil || st.IsDir() || st.Mode()&0o111 == 0 {
		return "", fmt.Errorf("missing executable: %s", abs)
	}
	return abs, nil
}

// Blob returns deterministic incompressible bytes of length n using SHA-256 counter blocks.
func Blob(seed string, n int) []byte {
	out := make([]byte, 0, n+32)
	for i := 0; len(out) < n; i++ {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", seed, i)))
		out = append(out, sum[:]...)
	}
	return out[:n]
}

func SHA256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func QuoteSegment(s string) string {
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

func TargetURL(collection bool, segments ...string) string {
	parts := make([]string, len(segments))
	for i, seg := range segments {
		parts[i] = QuoteSegment(seg)
	}
	out := "/" + strings.Join(parts, "/")
	if collection {
		out += "/"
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

func UnquoteStrict(s string) (string, error) {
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
		return "", fmt.Errorf("invalid UTF-8 in %q", s)
	}
	return string(out), nil
}

func mustUnquote(s string) string {
	out, err := UnquoteStrict(s)
	if err != nil {
		panic(err)
	}
	return out
}

func WriteWAVFixture(path string, totalBytes int64, seedPrefix string) error {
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
	binary.LittleEndian.PutUint32(hdr[16:20], 16)
	binary.LittleEndian.PutUint16(hdr[20:22], 1)
	binary.LittleEndian.PutUint16(hdr[22:24], 2)
	binary.LittleEndian.PutUint32(hdr[24:28], 48000)
	binary.LittleEndian.PutUint32(hdr[28:32], 48000*4)
	binary.LittleEndian.PutUint16(hdr[32:34], 4)
	binary.LittleEndian.PutUint16(hdr[34:36], 16)
	copy(hdr[36:40], "data")
	binary.LittleEndian.PutUint32(hdr[40:44], dataSize)
	if _, err := f.Write(hdr[:]); err != nil {
		return err
	}

	remaining := totalBytes - 44
	for n := 0; remaining > 0; n++ {
		part := int(min(remaining, int64(MiB)))
		chunk := Blob(fmt.Sprintf("%s:%d", seedPrefix, n), part)
		if _, err := f.Write(chunk); err != nil {
			return err
		}
		remaining -= int64(part)
	}
	return f.Close()
}

type Fixture struct {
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

func NewFixture(root, cli string, entries, mediaMiB int) (*Fixture, error) {
	realRoot, err := filepath.EvalSymlinks(root)
	if err == nil {
		root = realRoot
	}
	f := &Fixture{
		Root:      root,
		State:     filepath.Join(root, "state"),
		CLI:       cli,
		MediaPath: filepath.Join(root, Media),
		Size:      int64(mediaMiB) * MiB,
		Names:     make([]string, entries),
		Stores:    make([]string, 2),
	}
	for i := 0; i < entries; i++ {
		f.Names[i] = fmt.Sprintf("entry-%04d.txt", i)
	}
	for i := 0; i < 2; i++ {
		store := filepath.Join(root, fmt.Sprintf("replica-%d", i))
		if err := os.Mkdir(store, 0o700); err != nil {
			return nil, err
		}
		f.Stores[i] = store
		if _, err := f.Core("register", store); err != nil {
			return nil, err
		}
	}

	dirDoc, err := f.Core("mkdir", Dir, "2")
	if err != nil {
		return nil, err
	}
	f.DirID, _ = dirDoc["id"].(string)
	if f.DirID == "" {
		return nil, fmt.Errorf("mkdir returned no id: %v", dirDoc)
	}
	if _, err := f.Core("folder-create", f.DirID, Folder+"/"+Nested); err != nil {
		return nil, err
	}

	src := filepath.Join(root, "small.src")
	if err := os.WriteFile(src, Payload, 0o600); err != nil {
		return nil, err
	}
	putList := make([]string, 0, len(f.Names)+1)
	putList = append(putList, f.Names...)
	putList = append(putList, Nested+"/grandchild.txt")
	sort.Strings(putList)
	for _, name := range putList {
		if _, err := f.Core("put", f.DirID, Folder+"/"+name, src); err != nil {
			return nil, err
		}
	}
	if _, err := f.Core("create-with-attrs", f.DirID, Folder+"/"+Escaped, src,
		fmt.Sprintf("-1:-1:%d", MTime*1_000_000_000)); err != nil {
		return nil, err
	}

	if err := WriteWAVFixture(f.MediaPath, f.Size, "okdisk-dav-v1"); err != nil {
		return nil, err
	}
	putMedia, err := f.Core("put", f.DirID, Folder+"/"+Media, f.MediaPath)
	if err != nil {
		return nil, err
	}
	f.SHA, _ = putMedia["sha256"].(string)
	if len(f.SHA) < 4 {
		return nil, fmt.Errorf("missing sha256 from put: %v", putMedia)
	}

	st, err := os.Stat(f.MediaPath)
	if err != nil || st.Size() != f.Size {
		return nil, fmt.Errorf("invalid WAV fixture size")
	}
	for _, store := range f.Stores {
		obj := filepath.Join(store, "objects", f.SHA[:2], f.SHA)
		ost, err := os.Stat(obj)
		if err != nil || ost.Size() != f.Size {
			return nil, fmt.Errorf("missing replica %s", obj)
		}
	}

	trees, err := filepath.Glob(filepath.Join(f.State, "range-v1", "*", f.SHA[:2], f.SHA+".tree"))
	if err != nil || len(trees) != 1 {
		return nil, fmt.Errorf("fixture is missing a complete range index: %v", trees)
	}
	treeStat, err := os.Stat(trees[0])
	rootStat, rerr := os.Stat(strings.TrimSuffix(trees[0], ".tree") + ".root")
	if err != nil || rerr != nil || treeStat.Size() == 0 || rootStat.Size() == 0 {
		return nil, fmt.Errorf("empty range index files for %s", trees[0])
	}

	probeOut := filepath.Join(root, "range-probe")
	probe, err := f.Core("get-range", f.DirID, Folder+"/"+Media, probeOut,
		strconv.FormatInt(CrossStart, 10), strconv.FormatInt(CrossEnd, 10),
		f.SHA, strconv.FormatInt(f.Size, 10))
	if err != nil {
		return nil, err
	}
	gotProbe, err := os.ReadFile(probeOut)
	if err != nil {
		return nil, err
	}
	wantProbe, err := f.Span(CrossStart, CrossEnd)
	if err != nil {
		return nil, err
	}
	if rv, _ := probe["range_verification"].(string); rv != "blocks-v1" || !bytes.Equal(gotProbe, wantProbe) {
		return nil, fmt.Errorf("fixture range verification failed: %v", probe)
	}
	f.CoreProbe = map[string]any{
		"range_verification":     probe["range_verification"],
		"object_bytes_read":      probe["object_bytes_read"],
		"range_index_bytes_read": probe["range_index_bytes_read"],
		"staged_bytes":           len(gotProbe),
	}
	_ = os.Remove(probeOut)

	f.FolderListing = map[string]bool{
		mustUnquote(FolderURL):  true,
		mustUnquote(NestedURL):  true,
		mustUnquote(EscapedURL): false,
		mustUnquote(MediaURL):   false,
	}
	for _, name := range f.Names {
		f.FolderListing[mustUnquote(TargetURL(false, Dir, Folder, name))] = false
	}
	return f, nil
}

func (f *Fixture) Core(args ...string) (map[string]any, error) {
	argv := append([]string{"--state", f.State}, args...)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, f.CLI, argv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("okdiskctl %v: %w stdout=%q stderr=%q", args, err, stdout.String(), stderr.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		return nil, fmt.Errorf("invalid JSON from okdiskctl %v: %w", args, err)
	}
	return doc, nil
}

func (f *Fixture) Span(first, last int64) ([]byte, error) {
	file, err := os.Open(f.MediaPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	buf := make([]byte, last-first+1)
	if _, err := file.ReadAt(buf, first); err != nil {
		return nil, err
	}
	return buf, nil
}

type ServerOpts struct {
	Label    string
	Writable bool
	MaxBytes int64
}

type Server struct {
	Port      int
	Authority string
	LogPath   string
	cmd       *exec.Cmd
	done      chan error
	stopped   bool
}

func StartServer(nativeBin, workRoot, stateDir string, opts ServerOpts) (*Server, error) {
	label := opts.Label
	if label == "" {
		label = "native"
	}
	work := filepath.Join(workRoot, label)
	if err := os.MkdirAll(work, 0o700); err != nil {
		return nil, err
	}
	scratch := filepath.Join(work, "tmp")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		return nil, err
	}
	logPath := filepath.Join(work, "server.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}

	argv := []string{"--state", stateDir, "--host", Host, "--port", "0"}
	if opts.Writable {
		argv = append(argv, "--writable")
	}
	if opts.MaxBytes > 0 {
		argv = append(argv, "--max-bytes", strconv.FormatInt(opts.MaxBytes, 10))
	}

	cmd := exec.Command(nativeBin, argv...)
	cmd.Dir = work
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Env = append(os.Environ(), "TMPDIR="+scratch)

	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, err
	}
	_ = logFile.Close()

	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	srv := &Server{
		LogPath: logPath,
		cmd:     cmd,
		done:    done,
	}

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			srv.stopped = true
			return nil, fmt.Errorf("okdisk-dav exited early (%v):\n%s", err, srv.TailLog())
		default:
		}
		raw, _ := os.ReadFile(logPath)
		if m := listeningRE.FindSubmatch(raw); m != nil {
			port, err := strconv.Atoi(string(m[1]))
			if err != nil {
				srv.Stop()
				return nil, err
			}
			srv.Port = port
			srv.Authority = fmt.Sprintf("%s:%d", Host, port)

			conn, err := Dial(port, 5*time.Second)
			if err != nil {
				srv.Stop()
				return nil, fmt.Errorf("probe dial: %w\n%s", err, srv.TailLog())
			}
			probe, err := conn.Do("OPTIONS", "/", nil, nil, 4*MiB)
			conn.Close()
			if err != nil || (probe.Status != 200 && probe.Status != 204) || probe.Header("DAV") == "" {
				srv.Stop()
				return nil, fmt.Errorf("unexpected DAV readiness: err=%v reply=%+v\n%s", err, probe, srv.TailLog())
			}
			return srv, nil
		}
		time.Sleep(25 * time.Millisecond)
	}
	srv.Stop()
	return nil, fmt.Errorf("okdisk-dav did not become ready:\n%s", srv.TailLog())
}

func (s *Server) TailLog() string {
	raw, err := os.ReadFile(s.LogPath)
	if err != nil {
		return fmt.Sprintf("(unreadable log: %v)", err)
	}
	if len(raw) > 6000 {
		raw = raw[len(raw)-6000:]
	}
	return string(raw)
}

func (s *Server) Stop() {
	if s.stopped || s.cmd == nil || s.cmd.Process == nil {
		return
	}
	s.stopped = true
	_ = s.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-s.done:
	case <-time.After(10 * time.Second):
		_ = s.cmd.Process.Kill()
		<-s.done
	}
}

type Reply struct {
	Status    int
	Headers   http.Header
	Body      []byte
	FirstMS   float64
	TotalMS   float64
	WillClose bool
	HTTP11    bool
}

func (r *Reply) Header(name string) string {
	return r.Headers.Get(name)
}

type Conn struct {
	conn      net.Conn
	br        *bufio.Reader
	authority string
	timeout   time.Duration
}

func Dial(port int, timeout time.Duration) (*Conn, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	authority := net.JoinHostPort(Host, strconv.Itoa(port))
	c, err := net.DialTimeout("tcp4", authority, timeout)
	if err != nil {
		return nil, err
	}
	return &Conn{
		conn:      c,
		br:        bufio.NewReaderSize(c, 64*1024),
		authority: authority,
		timeout:   timeout,
	}, nil
}

func (c *Conn) Close() {
	if c != nil && c.conn != nil {
		_ = c.conn.Close()
	}
}

func (c *Conn) Do(method, path string, body []byte, headers map[string]string, limit int64) (*Reply, error) {
	if limit <= 0 {
		limit = 4 * MiB
	}
	if err := c.conn.SetDeadline(time.Now().Add(c.timeout)); err != nil {
		return nil, err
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
		return nil, err
	}
	return readResponse(c.br, method, limit, started)
}

func (c *Conn) Propfind(path, depth string, body []byte) (*Reply, error) {
	if depth == "" {
		depth = "1"
	}
	if body == nil {
		body = []byte(AllPropBody)
	}
	return c.Do("PROPFIND", path, body, map[string]string{
		"Depth":        depth,
		"Content-Type": "application/xml; charset=utf-8",
	}, 4*MiB)
}

func readResponse(br *bufio.Reader, method string, limit int64, started time.Time) (*Reply, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return nil, err
	}
	m := statusLineRE.FindStringSubmatch(line)
	if m == nil {
		return nil, fmt.Errorf("invalid HTTP status line: %q", line)
	}
	status, _ := strconv.Atoi(m[1])
	isHTTP11 := strings.HasPrefix(line, "HTTP/1.1 ")

	tp := textproto.NewReader(br)
	mimeHdr, err := tp.ReadMIMEHeader()
	if err != nil {
		return nil, err
	}
	hdr := http.Header(mimeHdr)

	connHdr := strings.ToLower(hdr.Get("Connection"))
	willClose := strings.Contains(connHdr, "close") || (!isHTTP11 && !strings.Contains(connHdr, "keep-alive"))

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
					return nil, err
				}
				sizeStr := strings.TrimSpace(strings.SplitN(sizeLine, ";", 2)[0])
				sz, err := strconv.ParseInt(sizeStr, 16, 64)
				if err != nil || sz < 0 {
					return nil, fmt.Errorf("invalid chunk size %q", sizeLine)
				}
				if sz == 0 {
					if _, err := tp.ReadMIMEHeader(); err != nil && !errors.Is(err, io.EOF) {
						return nil, err
					}
					break
				}
				if int64(out.Len())+sz > limit {
					return nil, fmt.Errorf("chunked body exceeded limit %d", limit)
				}
				if !gotFirst {
					b, err := br.ReadByte()
					if err != nil {
						return nil, err
					}
					firstTime = time.Now()
					gotFirst = true
					out.WriteByte(b)
					if sz > 1 {
						buf := make([]byte, sz-1)
						if _, err := io.ReadFull(br, buf); err != nil {
							return nil, err
						}
						out.Write(buf)
					}
				} else {
					buf := make([]byte, sz)
					if _, err := io.ReadFull(br, buf); err != nil {
						return nil, err
					}
					out.Write(buf)
				}
				var crlf [2]byte
				if _, err := io.ReadFull(br, crlf[:]); err != nil || crlf[0] != '\r' || crlf[1] != '\n' {
					return nil, fmt.Errorf("missing chunk CRLF")
				}
			}
			body = out.Bytes()
		} else if clVals, ok := hdr["Content-Length"]; ok && len(clVals) > 0 {
			cl, err := strconv.ParseInt(strings.TrimSpace(clVals[0]), 10, 64)
			if err != nil || cl < 0 {
				return nil, fmt.Errorf("invalid Content-Length %q", clVals[0])
			}
			if cl > limit {
				return nil, fmt.Errorf("body exceeded limit %d", limit)
			}
			if cl > 0 {
				body = make([]byte, cl)
				b, err := br.ReadByte()
				if err != nil {
					return nil, err
				}
				firstTime = time.Now()
				body[0] = b
				if cl > 1 {
					if _, err := io.ReadFull(br, body[1:]); err != nil {
						return nil, err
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
					return nil, err
				}
			}
			body = out.Bytes()
		}
	}
	doneTime := time.Now()
	return &Reply{
		Status:    status,
		Headers:   hdr,
		Body:      body,
		FirstMS:   float64(firstTime.Sub(started).Nanoseconds()) / 1e6,
		TotalMS:   float64(doneTime.Sub(started).Nanoseconds()) / 1e6,
		WillClose: willClose,
		HTTP11:    isHTTP11,
	}, nil
}

func ExpectStatus(reply *Reply, codes ...int) error {
	if !slices.Contains(codes, reply.Status) {
		b := reply.Body
		if len(b) > 400 {
			b = b[:400]
		}
		return fmt.Errorf("expected status in %v, got %d: %q", codes, reply.Status, b)
	}
	return nil
}

type xmlNode struct {
	Name     xml.Name
	Text     string
	Children []*xmlNode
}

func clarkTag(space, local string) string {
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

func (n *xmlNode) findText(space, local string) string {
	if ch := n.find(space, local); ch != nil {
		return ch.Text
	}
	return ""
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
			node := &xmlNode{Name: t.Name}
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
		return nil, fmt.Errorf("empty XML")
	}
	return root, nil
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

func VerifyListing(reply *Reply, expected map[string]bool) (int, error) {
	if err := ExpectStatus(reply, 207); err != nil {
		return 0, err
	}
	root, err := parseXML(reply.Body)
	if err != nil {
		return 0, err
	}
	if root.tag() != clarkTag(DAVNS, "multistatus") {
		return 0, fmt.Errorf("wrong XML root %s", root.tag())
	}
	seen := make(map[string]bool)
	rtTag := clarkTag(DAVNS, "resourcetype")
	for _, resp := range root.findAll(DAVNS, "response") {
		hrefs := resp.findAll(DAVNS, "href")
		if len(hrefs) != 1 || hrefs[0].Text == "" {
			return 0, fmt.Errorf("DAV response has no unique href")
		}
		rawPath, q, frag := splitHref(hrefs[0].Text)
		if q != "" || frag != "" || !isValidEscapedHrefPath(rawPath) {
			return 0, fmt.Errorf("invalid escaped href %q", hrefs[0].Text)
		}
		path, err := UnquoteStrict(rawPath)
		if err != nil {
			return 0, err
		}
		if seen[path] {
			return 0, fmt.Errorf("duplicate DAV href %q", path)
		}
		wantColl, ok := expected[path]
		if !ok {
			return 0, fmt.Errorf("unexpected DAV href %q", path)
		}
		foundRT := false
		for _, ps := range resp.findAll(DAVNS, "propstat") {
			parts := strings.Fields(ps.findText(DAVNS, "status"))
			box := ps.find(DAVNS, "prop")
			if len(parts) < 2 || !strings.HasPrefix(parts[0], "HTTP/") || box == nil {
				return 0, fmt.Errorf("malformed propstat for %s", path)
			}
			code, err := strconv.Atoi(parts[1])
			if err != nil {
				return 0, err
			}
			for _, prop := range box.Children {
				if prop.tag() == rtTag {
					isColl := prop.find(DAVNS, "collection") != nil
					if code != 200 || isColl != wantColl {
						return 0, fmt.Errorf("wrong resourcetype for %q", path)
					}
					foundRT = true
				}
			}
		}
		if !foundRT {
			return 0, fmt.Errorf("missing resourcetype for %q", path)
		}
		seen[path] = true
	}
	if len(seen) != len(expected) {
		return 0, fmt.Errorf("DAV href count mismatch: got %d want %d", len(seen), len(expected))
	}
	return len(seen), nil
}

func VerifyRange(reply *Reply, fixture *Fixture, first, last int64, expected []byte) error {
	if err := ExpectStatus(reply, 206); err != nil {
		return err
	}
	wantCR := fmt.Sprintf("bytes %d-%d/%d", first, last, fixture.Size)
	if got := reply.Header("Content-Range"); got != wantCR {
		return fmt.Errorf("wrong Content-Range: got %q want %q", got, wantCR)
	}
	if got := reply.Header("Content-Length"); got != strconv.Itoa(len(expected)) {
		return fmt.Errorf("wrong Content-Length: got %q want %d", got, len(expected))
	}
	if !bytes.Equal(reply.Body, expected) {
		return fmt.Errorf("wrong range bytes for %d-%d", first, last)
	}
	if got := reply.Header("ETag"); got != `"`+fixture.SHA+`"` {
		return fmt.Errorf("range returned wrong ETag: %q", got)
	}
	return nil
}

func Median(vals []float64) float64 {
	cp := slices.Clone(vals)
	sort.Float64s(cp)
	n := len(cp)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return cp[n/2]
	}
	return (cp[n/2-1] + cp[n/2]) / 2
}
