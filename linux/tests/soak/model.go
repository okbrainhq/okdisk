package soak

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const MiB = 1 << 20

type SizeBucket struct {
	Weight int
	Lo     int
	Hi     int
}

// SizeBuckets: (weight, lo, hi) -- inclusive.
var SizeBuckets = []SizeBucket{
	{20, 0, 256},
	{40, 257, 16 << 10},
	{25, (16 << 10) + 1, 128 << 10},
	{12, (128 << 10) + 1, 1 << 20},
	{3, (1 << 20) + 1, (5 << 20) / 2},
}

var BoundarySizes = []int{0, 1, 4095, 4096, 4097, 65535, 65536, 65537, MiB - 1, MiB, MiB + 1}

var TransientCodes = map[string]bool{
	"locked":                true,
	"busy":                  true,
	"timeout":               true,
	"in_doubt":              true,
	"replica_stale":         true,
	"listener_reconfigured": true,
	"insufficient_storage":  true,
}

// SeriousFailure represents an integrity gate failure (data mismatch, resurrection, lost write, bad rebuild, etc.).
type SeriousFailure struct {
	Message string
	Detail  map[string]any
}

func (e *SeriousFailure) Error() string {
	return e.Message
}

func newSeriousFailure(msg string, detail map[string]any) *SeriousFailure {
	if detail == nil {
		detail = map[string]any{}
	}
	return &SeriousFailure{Message: msg, Detail: detail}
}

// NotSentError indicates the request never reached the server (connect failed).
type NotSentError struct {
	Msg string
}

func (e *NotSentError) Error() string {
	return e.Msg
}

// UncertainError indicates the request may have been processed but no response arrived.
type UncertainError struct {
	Msg string
}

func (e *UncertainError) Error() string {
	return e.Msg
}

// TimeoutError indicates a bounded repair or lock wait exceeded its deadline.
type TimeoutError struct {
	Msg string
}

func (e *TimeoutError) Error() string {
	return e.Msg
}

// JobTimeoutError indicates a Daemon.Job call exceeded its deadline.
type JobTimeoutError struct {
	Msg string
}

func (e *JobTimeoutError) Error() string {
	return e.Msg
}

// Package-level injectable hooks for deterministic tests (mirroring Python monkeypatching).
var (
	monoBase = time.Now()
	nowS     = func() float64 {
		return time.Since(monoBase).Seconds()
	}
	sleepFn = func(d time.Duration) {
		if d > 0 {
			time.Sleep(d)
		}
	}
	httpReqFn = defaultHTTPReq
)

func pct(values []float64, p float64) *float64 {
	if len(values) == 0 {
		return nil
	}
	s := make([]float64, len(values))
	copy(s, values)
	sort.Float64s(s)
	idx := int(math.Round(p / 100.0 * float64(len(s)-1)))
	if idx >= len(s) {
		idx = len(s) - 1
	}
	if idx < 0 {
		idx = 0
	}
	v := s[idx]
	return &v
}

func freePort() (int, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port, nil
}

// treeBytes returns allocated bytes (st_blocks * 512) under path, without following symlinks.
func treeBytes(path string) int64 {
	var total int64
	stack := []string{path}
	for len(stack) > 0 {
		p := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		entries, err := os.ReadDir(p)
		if err != nil {
			continue
		}
		for _, e := range entries {
			full := filepath.Join(p, e.Name())
			st, err := os.Lstat(full)
			if err != nil {
				continue
			}
			if sys, ok := st.Sys().(*syscall.Stat_t); ok {
				total += sys.Blocks * 512
			}
			if st.Mode().IsDir() && st.Mode()&os.ModeSymlink == 0 {
				stack = append(stack, full)
			}
		}
	}
	return total
}

func diskFree(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}

func seedFromString(s string) int64 {
	sum := sha256.Sum256([]byte(s))
	return int64(binary.LittleEndian.Uint64(sum[:8]))
}

func payloadFor(cseed int64, size int) []byte {
	b := make([]byte, size)
	if size == 0 {
		return b
	}
	rng := rand.New(rand.NewSource(cseed))
	_, _ = rng.Read(b)
	return b
}

// quotePath mirrors Python's urllib.parse.quote(p, safe="/").
func quotePath(p string) string {
	var sb strings.Builder
	sb.Grow(len(p))
	const hexChars = "0123456789ABCDEF"
	for i := 0; i < len(p); i++ {
		c := p[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' || c == '/' {
			sb.WriteByte(c)
		} else {
			sb.WriteByte('%')
			sb.WriteByte(hexChars[c>>4])
			sb.WriteByte(hexChars[c&0x0f])
		}
	}
	return sb.String()
}

func parseJSONLoose(data []byte) map[string]any {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || obj == nil {
		n := len(data)
		if n > 200 {
			n = 200
		}
		return map[string]any{"raw": string(data[:n])}
	}
	return obj
}

func strVal(v any) string {
	s, _ := v.(string)
	return s
}

func boolValExact(v any) bool {
	b, ok := v.(bool)
	return ok && b
}

func int64FromAny(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case float64:
		if math.Trunc(x) == x {
			return int64(x), true
		}
		return 0, false
	case json.Number:
		i, err := x.Int64()
		if err != nil {
			return 0, false
		}
		return i, true
	default:
		return 0, false
	}
}

func hasInt64(m map[string]any, key string, want int64) bool {
	if m == nil {
		return false
	}
	v, ok := m[key]
	if !ok {
		return false
	}
	got, ok := int64FromAny(v)
	return ok && got == want
}

func countField(m map[string]any, key string) int64 {
	if m == nil {
		return 0
	}
	v, ok := m[key]
	if !ok || v == nil {
		return 0
	}
	if s, ok := v.([]any); ok {
		return int64(len(s))
	}
	if n, ok := int64FromAny(v); ok {
		return n
	}
	return 0
}

func truncStr(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func round3(v float64) float64 {
	return math.Round(v*1000) / 1000
}

// ---------------------------------------------------------------- Event & TimedLock

// Event is a reusable thread-safe signal matching Python's threading.Event.
type Event struct {
	mu       sync.Mutex
	set      bool
	ch       chan struct{}
	WaitHook func(timeoutSec float64) bool
}

func NewEvent() *Event {
	return &Event{ch: make(chan struct{})}
}

func (e *Event) Set() {
	e.mu.Lock()
	if !e.set {
		e.set = true
		close(e.ch)
	}
	e.mu.Unlock()
}

func (e *Event) Clear() {
	e.mu.Lock()
	if e.set {
		e.set = false
		e.ch = make(chan struct{})
	}
	e.mu.Unlock()
}

func (e *Event) IsSet() bool {
	e.mu.Lock()
	v := e.set
	e.mu.Unlock()
	return v
}

func (e *Event) Wait(timeoutSec float64) bool {
	if e.WaitHook != nil {
		return e.WaitHook(timeoutSec)
	}
	e.mu.Lock()
	if e.set {
		e.mu.Unlock()
		return true
	}
	ch := e.ch
	e.mu.Unlock()

	if timeoutSec <= 0 {
		return false
	}
	d := time.Duration(timeoutSec * float64(time.Second))
	if d <= 0 {
		d = time.Nanosecond
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ch:
		return true
	case <-timer.C:
		return false
	}
}

// TimedLock is a mutex supporting bounded acquisition timeouts.
type TimedLock struct {
	ch chan struct{}
}

func NewTimedLock() *TimedLock {
	ch := make(chan struct{}, 1)
	ch <- struct{}{}
	return &TimedLock{ch: ch}
}

func (l *TimedLock) Lock() {
	<-l.ch
}

func (l *TimedLock) Unlock() {
	l.ch <- struct{}{}
}

func (l *TimedLock) Acquire(timeoutSec float64) bool {
	select {
	case <-l.ch:
		return true
	default:
	}
	if timeoutSec <= 0 {
		return false
	}
	d := time.Duration(timeoutSec * float64(time.Second))
	if d <= 0 {
		d = time.Nanosecond
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-l.ch:
		return true
	case <-timer.C:
		return false
	}
}

// ---------------------------------------------------------------- metrics

// ActiveClock measures the monotonic union of intervals during which >= 1 request is in flight.
type ActiveClock struct {
	mu    sync.Mutex
	n     int
	since float64
	total float64
}

func NewActiveClock() *ActiveClock {
	return &ActiveClock{}
}

func (c *ActiveClock) Enter() {
	c.mu.Lock()
	if c.n == 0 {
		c.since = nowS()
	}
	c.n++
	c.mu.Unlock()
}

func (c *ActiveClock) Exit() {
	c.mu.Lock()
	c.n--
	if c.n == 0 {
		c.total += nowS() - c.since
	}
	c.mu.Unlock()
}

func (c *ActiveClock) Value() float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n > 0 {
		return c.total + (nowS() - c.since)
	}
	return c.total
}

type Metrics struct {
	mu        sync.Mutex
	Ops       map[string]int64
	Lat       map[string][]float64
	BytesUp   int64
	BytesDown int64
	Events    map[string]int64
	Errors    map[string]int64
	Anomalies []string
	rng       *rand.Rand
}

func NewMetrics() *Metrics {
	return &Metrics{
		Ops:       make(map[string]int64),
		Lat:       make(map[string][]float64),
		Events:    make(map[string]int64),
		Errors:    make(map[string]int64),
		Anomalies: []string{},
		rng:       rand.New(rand.NewSource(1)),
	}
}

func (m *Metrics) Op(name, outcome string, latency *float64, up, down int64) {
	m.mu.Lock()
	m.Ops[name+":"+outcome]++
	m.BytesUp += up
	m.BytesDown += down
	if latency != nil {
		lst := m.Lat[name]
		if len(lst) < 20000 {
			m.Lat[name] = append(lst, *latency)
		} else {
			lst[m.rng.Intn(20000)] = *latency
		}
	}
	m.mu.Unlock()
}

func (m *Metrics) Err(code string) {
	m.mu.Lock()
	m.Errors[code]++
	m.mu.Unlock()
}

func (m *Metrics) Event(name string, n int64) {
	m.mu.Lock()
	m.Events[name] += n
	m.mu.Unlock()
}

func (m *Metrics) EventCount(name string) int64 {
	m.mu.Lock()
	v := m.Events[name]
	m.mu.Unlock()
	return v
}

func (m *Metrics) ErrorCount(name string) int64 {
	m.mu.Lock()
	v := m.Errors[name]
	m.mu.Unlock()
	return v
}

func (m *Metrics) TotalOps() int64 {
	m.mu.Lock()
	var sum int64
	for _, v := range m.Ops {
		sum += v
	}
	m.mu.Unlock()
	return sum
}

func (m *Metrics) BytesSnapshot() (int64, int64) {
	m.mu.Lock()
	up, down := m.BytesUp, m.BytesDown
	m.mu.Unlock()
	return up, down
}

func (m *Metrics) Anomaly(text string) {
	m.mu.Lock()
	if len(m.Anomalies) < 200 {
		m.Anomalies = append(m.Anomalies, text)
	}
	m.mu.Unlock()
}

// ---------------------------------------------------------------- journal / oracle

// Journal is an append-only JSONL log, flushed and fsynced per record; lives outside stores and STATE.
type Journal struct {
	Path    string
	mu      sync.Mutex
	fh      *os.File
	Records int64
}

func NewJournal(path string) (*Journal, error) {
	fh, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	return &Journal{Path: path, fh: fh}, nil
}

func (j *Journal) Append(rec map[string]any) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.fh == nil {
		return errors.New("journal closed")
	}
	if _, err := j.fh.Write(b); err != nil {
		return err
	}
	if err := j.fh.Sync(); err != nil {
		return err
	}
	j.Records++
	return nil
}

func (j *Journal) RecordCount() int64 {
	j.mu.Lock()
	n := j.Records
	j.mu.Unlock()
	return n
}

func (j *Journal) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.fh == nil {
		return nil
	}
	err := j.fh.Close()
	j.fh = nil
	return err
}

type PathKey struct {
	Dir  string
	Path string
}

type OracleDir struct {
	Name      string   `json:"name"`
	Replicas  int      `json:"replicas"`
	Stores    []string `json:"stores"`
	Mutations int64    `json:"mutations"`
}

type OraclePath struct {
	Live  bool    `json:"live"`
	SHA   *string `json:"sha"`
	Size  *int64  `json:"size"`
	CSeed *int64  `json:"cseed"`
	Gen   *int64  `json:"gen"`
}

// Oracle tracks expected state, built only from client-side data (SHA computed by the client).
type Oracle struct {
	Dirs   map[string]*OracleDir
	Paths  map[PathKey]*OraclePath
	MaxGen map[string]int64
}

func NewOracle() *Oracle {
	return &Oracle{
		Dirs:   make(map[string]*OracleDir),
		Paths:  make(map[PathKey]*OraclePath),
		MaxGen: make(map[string]int64),
	}
}

func (o *Oracle) AddDir(d, name string, replicas int, stores []string) {
	cp := make([]string, len(stores))
	copy(cp, stores)
	o.Dirs[d] = &OracleDir{
		Name:      name,
		Replicas:  replicas,
		Stores:    cp,
		Mutations: 0,
	}
}

func (o *Oracle) ExpectedGen(d string) int64 {
	return 1 + o.Dirs[d].Mutations
}

func (o *Oracle) Apply(rec map[string]any) {
	t := strVal(rec["t"])
	if t == "dir" {
		d := strVal(rec["dir"])
		name := strVal(rec["name"])
		rep, _ := int64FromAny(rec["replicas"])
		var stores []string
		switch sv := rec["stores"].(type) {
		case []string:
			stores = sv
		case []any:
			for _, x := range sv {
				if s, ok := x.(string); ok {
					stores = append(stores, s)
				}
			}
		}
		o.AddDir(d, name, int(rep), stores)
		return
	}
	if t != "ack" || boolValExact(rec["dup"]) {
		return
	}
	d := strVal(rec["dir"])
	p := strVal(rec["path"])
	key := PathKey{Dir: d, Path: p}
	o.Dirs[d].Mutations++
	var genPtr *int64
	if g, ok := int64FromAny(rec["gen"]); ok {
		gv := g
		genPtr = &gv
		if gv > o.MaxGen[d] {
			o.MaxGen[d] = gv
		}
	}
	if strVal(rec["op"]) == "put" {
		sha := strVal(rec["sha"])
		sz, _ := int64FromAny(rec["size"])
		cs, _ := int64FromAny(rec["cseed"])
		o.Paths[key] = &OraclePath{
			Live:  true,
			SHA:   &sha,
			Size:  &sz,
			CSeed: &cs,
			Gen:   genPtr,
		}
	} else {
		o.Paths[key] = &OraclePath{
			Live:  false,
			SHA:   nil,
			Size:  nil,
			CSeed: nil,
			Gen:   genPtr,
		}
	}
}

func (o *Oracle) Snapshot() string {
	paths := make(map[string]*OraclePath, len(o.Paths))
	for k, v := range o.Paths {
		paths[k.Dir+"|"+k.Path] = v
	}
	snap := map[string]any{
		"dirs":  o.Dirs,
		"paths": paths,
	}
	b, _ := json.Marshal(snap)
	return string(b)
}

func ReplayOracle(path string, epoch int) (*Oracle, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	o := NewOracle()
	reader := bufio.NewReader(fh)
	for {
		line, err := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			dec := json.NewDecoder(bytes.NewReader(line))
			dec.UseNumber()
			var rec map[string]any
			if jerr := dec.Decode(&rec); jerr != nil {
				return nil, fmt.Errorf("replay journal line: %w", jerr)
			}
			if ep, ok := int64FromAny(rec["epoch"]); ok && int(ep) == epoch {
				o.Apply(rec)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
	}
	return o, nil
}

// ---------------------------------------------------------------- TokenBucket

type TokenBucket struct {
	rate   float64
	burst  float64
	tokens float64
	t      float64
	mu     sync.Mutex
}

func NewTokenBucket(rate, burst float64) *TokenBucket {
	return &TokenBucket{
		rate:   rate,
		burst:  burst,
		tokens: burst,
		t:      nowS(),
	}
}

func (tb *TokenBucket) TryTake(n float64) bool {
	if n > tb.burst {
		n = tb.burst
	}
	tb.mu.Lock()
	defer tb.mu.Unlock()
	t := nowS()
	tb.tokens = math.Min(tb.burst, tb.tokens+(t-tb.t)*tb.rate)
	tb.t = t
	if tb.tokens >= n {
		tb.tokens -= n
		return true
	}
	return false
}

func (tb *TokenBucket) Take(n float64, stop *Event) float64 {
	slept := 0.0
	if n > tb.burst {
		n = tb.burst
	}
	for !stop.IsSet() {
		tb.mu.Lock()
		t := nowS()
		tb.tokens = math.Min(tb.burst, tb.tokens+(t-tb.t)*tb.rate)
		tb.t = t
		if tb.tokens >= n {
			tb.tokens -= n
			tb.mu.Unlock()
			return slept
		}
		wait := (n - tb.tokens) / tb.rate
		tb.mu.Unlock()
		if wait > 0.25 {
			wait = 0.25
		}
		sleepFn(time.Duration(wait * float64(time.Second)))
		slept += wait
	}
	return slept
}
