package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

const MaxJSONBody = 64 * 1024

type HTTPError struct {
	Status  int
	Code    string
	Message string
	Headers map[string]string
	Extra   map[string]any
}

func NewHTTPError(status int, code, message string, headers map[string]string) *HTTPError {
	if message == "" {
		message = code
	}
	h := map[string]string{}
	for k, v := range headers {
		h[k] = v
	}
	return &HTTPError{
		Status:  status,
		Code:    code,
		Message: message,
		Headers: h,
		Extra:   map[string]any{},
	}
}

func (e *HTTPError) Error() string { return e.Message }

type connMetaKey struct{}

type connMeta struct {
	conn       net.Conn
	generation int64
}

func connFromRequest(r *http.Request) (net.Conn, int64) {
	if m, ok := r.Context().Value(connMetaKey{}).(*connMeta); ok && m != nil {
		return m.conn, m.generation
	}
	return nil, -1
}

// BoundedHTTPServer wraps net/http.Server with connection capping, generation tracking,
// graceful draining, and atomic upload body cutoff on drain.
type BoundedHTTPServer struct {
	Server *http.Server
	ln     net.Listener
	host   string
	port   int

	mu             sync.Mutex
	generation     int64
	retired        bool
	draining       bool
	activeRequests int
	receiving      map[net.Conn]struct{}
	done           chan struct{}
	started        bool
	closed         bool
}

type capListener struct {
	net.Listener
	slots chan struct{}
}

type trackedConn struct {
	net.Conn
	once  sync.Once
	slots chan struct{}
}

func (tc *trackedConn) Close() error {
	tc.once.Do(func() { <-tc.slots })
	return tc.Conn.Close()
}

// Unwrap allows accessing *net.TCPConn for CloseRead() during drain cutoff.
func (tc *trackedConn) Unwrap() net.Conn { return tc.Conn }

func (cl *capListener) Accept() (net.Conn, error) {
	for {
		c, err := cl.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case cl.slots <- struct{}{}:
			return &trackedConn{Conn: c, slots: cl.slots}, nil
		default:
			_ = c.Close()
		}
	}
}

func listenExact(host string, port int) (net.Listener, string, int, error) {
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return nil, "", 0, fmt.Errorf("invalid IP address: %s", host)
	}
	network := "tcp4"
	if ip.Is6() && !ip.Is4In6() {
		network = "tcp6"
	} else if ip.Is4In6() {
		ip = ip.Unmap()
	}
	lc := net.ListenConfig{
		Control: func(network, address string, c syscall.RawConn) error {
			var sockErr error
			if err := c.Control(func(fd uintptr) {
				_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
				if network == "tcp6" {
					_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IPV6, syscall.IPV6_V6ONLY, 1)
				}
			}); err != nil {
				return err
			}
			return sockErr
		},
	}
	addr := net.JoinHostPort(ip.String(), strconv.Itoa(port))
	ln, err := lc.Listen(context.Background(), network, addr)
	if err != nil {
		return nil, "", 0, err
	}
	tcpAddr := ln.Addr().(*net.TCPAddr)
	actualIP, _ := netip.AddrFromSlice(tcpAddr.IP)
	actualIP = actualIP.Unmap()
	return ln, actualIP.String(), tcpAddr.Port, nil
}

func NewBoundedHTTPServer(host string, port int, maxConnections int, handler http.Handler) (*BoundedHTTPServer, error) {
	if maxConnections <= 0 {
		maxConnections = 64
	}
	rawLn, actualHost, actualPort, err := listenExact(host, port)
	if err != nil {
		return nil, err
	}
	bs := &BoundedHTTPServer{
		ln:        &capListener{Listener: rawLn, slots: make(chan struct{}, maxConnections)},
		host:      actualHost,
		port:      actualPort,
		receiving: make(map[net.Conn]struct{}),
		done:      make(chan struct{}),
	}
	bs.Server = &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 * 1024,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			bs.mu.Lock()
			gen := bs.generation
			bs.mu.Unlock()
			return context.WithValue(ctx, connMetaKey{}, &connMeta{conn: c, generation: gen})
		},
	}
	return bs, nil
}

func (b *BoundedHTTPServer) Host() string { return b.host }
func (b *BoundedHTTPServer) Port() int    { return b.port }

func (b *BoundedHTTPServer) Start() {
	b.mu.Lock()
	b.started = true
	b.mu.Unlock()
	go func() {
		defer close(b.done)
		_ = b.Server.Serve(b.ln)
	}()
}

func (b *BoundedHTTPServer) Generation() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.generation
}

func (b *BoundedHTTPServer) BumpGeneration() {
	b.mu.Lock()
	b.generation++
	b.mu.Unlock()
}

func (b *BoundedHTTPServer) MarkRetired() {
	b.mu.Lock()
	b.retired = true
	b.mu.Unlock()
}

func (b *BoundedHTTPServer) IsRetired() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.retired
}

func (b *BoundedHTTPServer) RequestBegin() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.activeRequests++
	return !b.draining
}

func (b *BoundedHTTPServer) RequestEnd() {
	b.mu.Lock()
	b.activeRequests--
	b.mu.Unlock()
}

func (b *BoundedHTTPServer) ActiveRequests() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.activeRequests
}

func (b *BoundedHTTPServer) IsDraining() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.draining
}

func closeReadConn(c net.Conn) {
	if c == nil {
		return
	}
	if tc, ok := c.(*trackedConn); ok {
		c = tc.Unwrap()
	}
	// Always set an immediate read deadline first so Go's netpoll wakes up
	// blocked reads immediately on macOS/BSD as well as Linux.
	_ = c.SetReadDeadline(time.Now())
	if tcp, ok := c.(*net.TCPConn); ok {
		_ = tcp.CloseRead()
	}
}

func (b *BoundedHTTPServer) BodyReceiving(c net.Conn) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.draining {
		return false
	}
	if c != nil {
		b.receiving[c] = struct{}{}
	}
	return true
}

func (b *BoundedHTTPServer) BodyReceived(c net.Conn) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if c == nil {
		return !b.draining
	}
	if _, ok := b.receiving[c]; ok {
		delete(b.receiving, c)
		return true
	}
	return false
}

// BeginDrain stops admitting new requests, cuts off uploads still reading their body,
// and closes the listening socket immediately.
func (b *BoundedHTTPServer) BeginDrain() {
	b.mu.Lock()
	b.draining = true
	for c := range b.receiving {
		closeReadConn(c)
	}
	clear(b.receiving)
	b.mu.Unlock()
	_ = b.ln.Close()
}

// WaitDrain waits up to deadline for active requests and idle connections to finish.
func (b *BoundedHTTPServer) WaitDrain(deadline time.Time) bool {
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	err := b.Server.Shutdown(ctx)
	if err != nil && errors.Is(err, context.DeadlineExceeded) {
		_ = b.Server.Close()
		return false
	}
	select {
	case <-b.done:
	case <-time.After(time.Until(deadline)):
	}
	return b.ActiveRequests() == 0
}

func (b *BoundedHTTPServer) CloseNow() {
	b.BeginDrain()
	_ = b.Server.Close()
	b.mu.Lock()
	started := b.started
	b.mu.Unlock()
	if !started {
		return
	}
	select {
	case <-b.done:
	case <-time.After(2 * time.Second):
	}
}

// ---- Shared HTTP response & framing helpers ----

func WriteJSON(w http.ResponseWriter, status int, obj any, extraHeaders map[string]string, baseHeaders map[string]string) {
	body, err := json.Marshal(obj)
	if err != nil {
		body = []byte(`{"error":"internal_error","message":"marshal failed"}`)
		status = 500
	}
	h := w.Header()
	for k, v := range baseHeaders {
		h.Set(k, v)
	}
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	for k, v := range extraHeaders {
		h.Set(k, v)
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func WriteHTTPError(w http.ResponseWriter, err *HTTPError, baseHeaders map[string]string) {
	body := map[string]any{
		"error":   err.Code,
		"message": err.Message,
	}
	for k, v := range err.Extra {
		body[k] = v
	}
	WriteJSON(w, err.Status, body, err.Headers, baseHeaders)
}

// CheckFraming enforces Transfer-Encoding rejection (411), duplicate/invalid Content-Length (400),
// and unexpected body rejection (400).
func CheckFraming(r *http.Request, bodyAllowed bool) *HTTPError {
	if len(r.TransferEncoding) > 0 || len(r.Header.Values("Transfer-Encoding")) > 0 {
		return NewHTTPError(411, "length_required", "Transfer-Encoding is not accepted; send Content-Length", nil)
	}
	lengths := r.Header.Values("Content-Length")
	if len(lengths) > 1 {
		return NewHTTPError(400, "invalid_content_length", "duplicate Content-Length", nil)
	}
	if len(lengths) == 1 {
		raw := strings.TrimSpace(lengths[0])
		if len(raw) == 0 || len(raw) > 15 {
			return NewHTTPError(400, "invalid_content_length", "invalid_content_length", nil)
		}
		for i := 0; i < len(raw); i++ {
			if raw[i] < '0' || raw[i] > '9' {
				return NewHTTPError(400, "invalid_content_length", "invalid_content_length", nil)
			}
		}
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			return NewHTTPError(400, "invalid_content_length", "invalid_content_length", nil)
		}
		if n > 0 && !bodyAllowed {
			return NewHTTPError(400, "unexpected_body", fmt.Sprintf("%s must not carry a body here", r.Method), nil)
		}
	} else if r.ContentLength > 0 && !bodyAllowed {
		return NewHTTPError(400, "unexpected_body", fmt.Sprintf("%s must not carry a body here", r.Method), nil)
	}
	return nil
}

func ReadJSONBody(r *http.Request, allowEmpty bool) (map[string]any, *HTTPError) {
	if len(r.TransferEncoding) > 0 || len(r.Header.Values("Transfer-Encoding")) > 0 {
		return nil, NewHTTPError(411, "length_required", "Transfer-Encoding is not accepted; send Content-Length", nil)
	}
	cl := r.ContentLength
	if cl < 0 {
		cl = 0
	}
	if cl == 0 {
		if allowEmpty {
			return map[string]any{}, nil
		}
		return nil, NewHTTPError(400, "invalid_json", "request body is required", nil)
	}
	if cl > MaxJSONBody {
		return nil, NewHTTPError(413, "too_large", "JSON body too large", nil)
	}
	ct := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0]))
	if ct != "application/json" {
		return nil, NewHTTPError(415, "unsupported_media_type", "Content-Type must be application/json", nil)
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, MaxJSONBody+1))
	if err != nil {
		return nil, NewHTTPError(400, "invalid_json", "truncated request body", nil)
	}
	if int64(len(raw)) != cl {
		return nil, NewHTTPError(400, "invalid_json", "truncated request body", nil)
	}
	if !utf8.Valid(raw) {
		return nil, NewHTTPError(400, "invalid_json", "request body must be valid UTF-8 JSON", nil)
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, NewHTTPError(400, "invalid_json", "request body must be a JSON object", nil)
	}
	// Ensure no trailing garbage.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, NewHTTPError(400, "invalid_json", "request body must be a JSON object", nil)
	}
	return obj, nil
}
