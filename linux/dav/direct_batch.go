package dav

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"okdisk/pool"
)

const (
	batchMaxFiles   = 128
	batchMaxPayload = 16 << 20 // bytes of file content in one response
	batchMaxBody    = 1 << 20  // request JSON: 128 paths of 1024 bytes, escaped
	batchReadAhead  = 4        // files read and verified ahead of the client
	// Verified files wait in memory for the client. Bound that over all
	// requests: a batch whose share is not free waits, it does not fail.
	batchMemory = 4 * batchMaxPayload
	batchChunk  = 256 * 1024
)

// byteGate is a counting gate for bytes held in memory. The zero value is ready.
type byteGate struct {
	mu   sync.Mutex
	used uint64
	wake chan struct{}
}

func (g *byteGate) acquire(ctx context.Context, n, limit uint64) bool {
	for {
		g.mu.Lock()
		if g.used+n <= limit {
			g.used += n
			g.mu.Unlock()
			return true
		}
		if g.wake == nil {
			g.wake = make(chan struct{})
		}
		wake := g.wake
		g.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return false
		}
	}
}

func (g *byteGate) release(n uint64) {
	if n == 0 {
		return
	}
	g.mu.Lock()
	g.used -= n
	if g.wake != nil {
		close(g.wake)
		g.wake = nil
	}
	g.mu.Unlock()
}

type batchSpec struct {
	paths         []string // root-relative, in request order
	ranged        bool
	dir, from, to string
	limit         int
}

func jsonString(raw json.RawMessage) (string, bool) {
	var s string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

func jsonStrings(raw json.RawMessage) ([]string, bool) {
	var parts []json.RawMessage
	if len(raw) == 0 || raw[0] != '[' || json.Unmarshal(raw, &parts) != nil || len(parts) == 0 || len(parts) > batchMaxFiles {
		return nil, false
	}
	list := make([]string, len(parts))
	for i, p := range parts {
		var ok bool
		if list[i], ok = jsonString(p); !ok {
			return nil, false
		}
	}
	return list, true
}

func validName(s string) bool {
	return pool.ValidPath(s) && !strings.Contains(s, "/")
}

// Exactly one of the three shapes, with no other, repeated or null member.
// The decoder would replace invalid UTF-8, which could name another file.
func parseBatch(data []byte) *batchSpec {
	if !utf8.Valid(data) {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(data))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return nil
	}
	member := make(map[string]json.RawMessage)
	for d.More() {
		k, err := d.Token()
		name, ok := k.(string)
		if _, dup := member[name]; err != nil || !ok || dup {
			return nil
		}
		var raw json.RawMessage
		if d.Decode(&raw) != nil {
			return nil
		}
		member[name] = raw
	}
	if _, err := d.Token(); err != nil || d.Decode(new(json.RawMessage)) != io.EOF {
		return nil
	}
	has := func(keys ...string) bool {
		for _, k := range keys {
			if _, ok := member[k]; !ok {
				return false
			}
		}
		return len(member) == len(keys)
	}
	b := &batchSpec{}
	var ok bool
	if has("paths") {
		if b.paths, ok = jsonStrings(member["paths"]); !ok {
			return nil
		}
		for _, p := range b.paths {
			if !pool.ValidPath(p) {
				return nil
			}
		}
		return b
	}
	if b.dir, ok = jsonString(member["directory"]); !ok || (b.dir != "" && !pool.ValidPath(b.dir)) {
		return nil
	}
	prefix := ""
	if b.dir != "" {
		prefix = b.dir + "/"
	}
	switch {
	case has("directory", "names"):
		names, ok := jsonStrings(member["names"])
		if !ok {
			return nil
		}
		for _, n := range names {
			if !validName(n) {
				return nil
			}
			b.paths = append(b.paths, prefix+n)
		}
	case has("directory", "from", "to", "limit"):
		b.ranged = true
		var okFrom, okTo bool
		b.from, okFrom = jsonString(member["from"])
		b.to, okTo = jsonString(member["to"])
		// Bounds need not exist. An empty from starts at the first name.
		if !okFrom || !okTo || (b.from != "" && !validName(b.from)) || !validName(b.to) || b.from > b.to {
			return nil
		}
		limit := string(member["limit"])
		if len(limit) > 3 || strings.Trim(limit, "0123456789") != "" || strings.HasPrefix(limit, "0") {
			return nil
		}
		if b.limit, _ = strconv.Atoi(limit); b.limit < 1 || b.limit > batchMaxFiles {
			return nil
		}
	default:
		return nil
	}
	return b
}

// items resolves the request to root-relative file paths. Only a range reads
// the catalog here; more says that the range holds files beyond its limit.
func (a *directRequest) batchItems(b *batchSpec) (items []string, more bool, code string) {
	fits := func(rel string) bool {
		_, shareRel := splitDAVPath(a.root + "/" + rel)
		return len(shareRel) <= pool.MaxPathBytes
	}
	if !b.ranged {
		for _, p := range b.paths {
			if !fits(p) {
				return nil, false, "invalid"
			}
		}
		return b.paths, false, ""
	}
	dir, prefix := a.root, ""
	if b.dir != "" {
		if !fits(b.dir) {
			return nil, false, "invalid"
		}
		dir, prefix = a.root+"/"+b.dir, b.dir+"/"
	}
	l, c := a.lookupItem(dir, true)
	if c != "" {
		return nil, false, c
	}
	if !l.Self.Collection {
		return nil, false, "invalid"
	}
	for _, it := range l.Children {
		// A name on a member that is away stays in the range: its part says offline.
		if !it.Collection && it.Name >= b.from && it.Name <= b.to {
			items = append(items, prefix+it.Name)
		}
	}
	sort.Strings(items)
	if len(items) > b.limit {
		items, more = items[:b.limit], true
	}
	return items, more, ""
}

type batchPart struct {
	index         int
	path          string
	sha           string
	data          []byte
	err           string
	held          uint64 // of Server.batchMem, until the part is written or dropped
	releaseBudget func()
	budgetRefused bool
}

func (p *batchPart) release(g *byteGate) {
	g.release(p.held)
	p.held = 0
	if p.releaseBudget != nil {
		p.releaseBudget()
		p.releaseBudget = nil
	}
}

// batchAdmit hands out the payload cap in request order, whatever order the
// reads finish in: the same request always admits the same files.
type batchAdmit struct {
	mu          sync.Mutex
	cond        *sync.Cond
	next        int
	used, limit uint64
}

// Every index a worker took calls claim exactly once, so the wait ends.
func (q *batchAdmit) claim(index int, size uint64, readable bool) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for q.next != index {
		q.cond.Wait()
	}
	q.next++
	q.cond.Broadcast()
	if !readable || size > q.limit-q.used {
		return false
	}
	q.used += size
	return true
}

// One file, read and verified completely before any of it is sent: a part is
// either the whole file or an error, never a truncated body.
func (a *directRequest) batchRead(ctx context.Context, index int, rel string, adm *batchAdmit) (part batchPart) {
	part = batchPart{index: index, path: rel}
	var o *OpenedFile
	code := "offline"
	if !a.draining.Load() && a.policy.Load().gen == a.auth.pol.gen {
		o, code = a.pin(a.root + "/" + rel)
	}
	var size uint64
	if code == "" {
		defer o.CloseFDs()
		size = o.Item.Size
	}
	// The size is known without reading: refuse before a large original is hashed.
	if fits := adm.claim(index, size, code == ""); code != "" {
		part.err = code
		return part
	} else if !fits {
		part.err = "too_large"
		return part
	}
	if !a.batchMem.acquire(ctx, size, batchMemory) {
		part.err = "io"
		return part
	}
	part.held = size
	if a.budget != nil {
		// Reserve both read buffer and multipart output staging against shared --max-temp-bytes.
		overhead := uint64(256 + 3*len(rel))
		if size > (^uint64(0)-overhead)/2 {
			part.err = "offline"
			part.budgetRefused = true
			a.batchMem.release(part.held)
			part.held = 0
			return part
		}
		relFn, st := a.budget.AcquireStaging(int64(2*size + overhead))
		if st != 0 {
			part.err = "offline"
			part.budgetRefused = true
			a.batchMem.release(part.held)
			part.held = 0
			return part
		}
		part.releaseBudget = relFn
	}
	defer func() {
		if part.err != "" {
			part.release(&a.batchMem)
			part.data, part.sha = nil, ""
		}
	}()
	if hook := a.batchHook.Load(); hook != nil {
		(*hook)(index)
	}
	if !isHexLen(o.Item.SHA256, 64) {
		part.err = "corrupt"
		return part
	}
	data, err := a.core.ReadVerifiedSlice(o, 0, size)
	if err != nil {
		if httpStatusOf(err) == 500 {
			part.err = "corrupt"
		} else {
			part.err = directStatus(httpStatusOf(err))
		}
		return part
	}
	if ctx.Err() != nil {
		part.err = "io"
		return part
	}
	sum := sha256.Sum256(data)
	if part.sha = hex.EncodeToString(sum[:]); part.sha != o.Item.SHA256 {
		part.err = "corrupt"
		return part
	}
	part.data = data
	return part
}

func batchWrite(w http.ResponseWriter, rc *http.ResponseController, boundary string, part batchPart) error {
	var h strings.Builder
	h.WriteString("--" + boundary + "\r\n")
	h.WriteString("X-OKDisk-Index: " + strconv.Itoa(part.index) + "\r\n")
	h.WriteString("X-OKDisk-Path: " + url.PathEscape(part.path) + "\r\n")
	if part.err != "" {
		h.WriteString("Content-Length: 0\r\nX-OKDisk-Error: " + part.err + "\r\n\r\n\r\n")
	} else {
		h.WriteString("Content-Type: application/octet-stream\r\n")
		h.WriteString("Content-Length: " + strconv.Itoa(len(part.data)) + "\r\n")
		h.WriteString("X-Content-SHA256: " + part.sha + "\r\n\r\n")
	}
	send := func(p []byte) error {
		_ = rc.SetWriteDeadline(time.Now().Add(writeIdleLimit))
		_, err := w.Write(p)
		return err
	}
	if err := send([]byte(h.String())); err != nil {
		return err
	}
	if part.err == "" {
		for data := part.data; len(data) > 0; {
			n := min(len(data), batchChunk)
			if err := send(data[:n]); err != nil {
				return err
			}
			data = data[n:]
		}
		if err := send([]byte("\r\n")); err != nil {
			return err
		}
	}
	// A part the client waits for must not sit in a server buffer.
	_ = rc.Flush()
	return nil
}

func (a *directRequest) batch(w http.ResponseWriter, r *http.Request) string {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(xmlReadLimit))
	data, err := io.ReadAll(io.LimitReader(r.Body, batchMaxBody+1))
	_ = rc.SetReadDeadline(time.Time{})
	if err != nil || int64(len(data)) != r.ContentLength {
		return "invalid"
	}
	spec := parseBatch(data)
	if spec == nil {
		return "invalid"
	}
	items, more, code := a.batchItems(spec)
	if code != "" {
		return code
	}
	var seed [16]byte
	if _, err := rand.Read(seed[:]); err != nil {
		return "io"
	}
	boundary := "okdisk-" + hex.EncodeToString(seed[:])

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	adm := &batchAdmit{limit: min(batchMaxPayload, a.MaxBytes())}
	adm.cond = sync.NewCond(&adm.mu)
	out := make(chan batchPart) // unbuffered: read-ahead is the workers, nothing more
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(batchReadAhead, len(items)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				i := int(next.Add(1)) - 1
				if i >= len(items) {
					return
				}
				part := a.batchRead(ctx, i, items[i], adm)
				select {
				case out <- part:
				case <-ctx.Done():
					part.release(&a.batchMem)
					return
				}
			}
		}()
	}
	go func() { wg.Wait(); close(out) }()

	// When sharing a server staging budget, inspect the first part before sending 200 so a
	// budget refusal sheds the batch cleanly with 503 offline instead of a 200 stream.
	var firstPart batchPart
	hasFirst := false
	if a.budget != nil && len(items) > 0 {
		firstPart, hasFirst = <-out
		if hasFirst && firstPart.budgetRefused {
			firstPart.release(&a.batchMem)
			cancel()
			for p := range out {
				p.release(&a.batchMem)
			}
			return "offline"
		}
	}

	w.Header().Set("Content-Type", "multipart/mixed; boundary="+boundary)
	w.Header().Set("X-OKDisk-Count", strconv.Itoa(len(items)))
	if spec.ranged {
		w.Header().Set("X-OKDisk-More", strconv.FormatBool(more))
	}
	w.WriteHeader(200)
	_ = rc.Flush()
	defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()

	// No lock is held here: a client that stops reading holds only its own
	// read-ahead, until the write deadline or its disconnect ends the request.
	var missing []batchPart
	sent, failed := 0, false
	handlePart := func(part batchPart) {
		switch {
		case failed:
		case part.err == "missing":
			missing = append(missing, part)
		case batchWrite(w, rc, boundary, part) != nil:
			failed = true
			cancel()
		default:
			sent++
		}
		part.release(&a.batchMem)
	}
	if hasFirst {
		handlePart(firstPart)
	}
	for part := range out {
		handlePart(part)
	}
	// The workers are gone. A response without its closing boundary is incomplete.
	if failed || sent+len(missing) != len(items) {
		panic(http.ErrAbortHandler)
	}
	if len(missing) > 0 {
		// As for a single read: a share or marker that went away is not an absent
		// file. One check after the last lookup covers every absent name.
		if _, c := a.checkRoot(); c != "" {
			for i := range missing {
				missing[i].err = "offline"
			}
		}
		for _, part := range missing {
			if batchWrite(w, rc, boundary, part) != nil {
				panic(http.ErrAbortHandler)
			}
		}
	}
	_ = rc.SetWriteDeadline(time.Now().Add(writeIdleLimit))
	if _, err := w.Write([]byte("--" + boundary + "--\r\n")); err != nil {
		panic(http.ErrAbortHandler)
	}
	return ""
}
