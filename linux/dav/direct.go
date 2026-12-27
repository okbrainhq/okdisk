package dav

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"okdisk/pool"
)

const (
	directHeader = "X-OKDisk-API"
	directPrefix = "/_okdisk/v1/"
	markerPath   = ".okphotos/root.json"
	markerLimit  = 64 << 10 // bytes, including JSON whitespace and extension fields
)

// Match the raw target: no ServeMux cleaning, aliases or escaped route names.
// Even a DAV share called _okdisk remains usable without the opt-in header.
func directOperation(r *http.Request) string {
	if h := r.Header.Values(directHeader); len(h) != 1 || h[0] != "1" {
		return ""
	}
	target := r.RequestURI
	if target == "" {
		target = r.URL.RequestURI()
	}
	path, _, _ := strings.Cut(target, "?")
	op, ok := strings.CutPrefix(path, directPrefix)
	if !ok || strings.ContainsAny(op, "/%") || op == "." || op == ".." {
		return ""
	}
	return op
}

func directStatus(st int) string {
	switch st {
	case 0, 200, 201, 204:
		return ""
	case 400, 411, 413, 415, 417, 421, 505:
		return "invalid"
	case 403, 405, 423:
		return "readonly"
	case 404:
		return "missing"
	case 409, 412:
		return "exists"
	case 503:
		return "offline"
	default:
		return "io"
	}
}
func directError(w http.ResponseWriter, r *http.Request, code string) {
	st := map[string]int{"invalid": 400, "readonly": 403, "missing": 404, "exists": 409, "too_large": 413, "offline": 503, "corrupt": 500, "io": 500}[code]
	if r.ContentLength != 0 || len(r.TransferEncoding) > 0 {
		w.Header().Set("Connection", "close")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(st)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
}

type directRequest struct {
	*Server
	auth               reqAuth
	op, root, path, to string // absolute DAV paths after validation
	library, role      string
	dirID              string // pin the share identity across staging, including with no ACL
	mutation           bool   // batch is a POST with read semantics
}

func validLibrary(lib, role string) bool {
	switch role {
	case "working", "picked", "backup", "previews":
		return isHexLen(lib, 32)
	}
	return false
}

// Generated renditions are the only files replace may overwrite: never a marker,
// an original or anything a user named.
func previewPath(p string) bool {
	parts := strings.Split(p, "/")
	if len(parts) != 3 || (parts[0] != "thumbnails" && parts[0] != "previews") {
		return false
	}
	sha, ok := strings.CutSuffix(parts[2], ".jpg")
	return ok && isHexLen(sha, 64) && parts[1] == sha[:2]
}

func parseDirect(r *http.Request, op string) *directRequest {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(r.TransferEncoding) != 0 {
		return nil
	}
	for k, v := range q {
		if len(v) != 1 {
			return nil
		}
		switch k {
		case "root", "path", "library", "role":
		case "to":
			if op != "rename" {
				return nil
			}
		default:
			return nil
		}
	}
	root, path, to := q.Get("root"), q.Get("path"), q.Get("to")
	top, prefix, slash := strings.Cut(root, "/")
	if !isValidDAVSegment(top) || (slash && (!utf8.ValidString(prefix) || !pool.ValidPath(prefix))) {
		return nil
	}
	a := &directRequest{op: op, root: "/" + root, library: q.Get("library"), role: q.Get("role")}
	identified := q.Has("library") || q.Has("role")
	inspection := (op == "stat" && path == "") || (op == "file" && path == markerPath)
	if op == "init" {
		if r.ContentLength > markerLimit || identified || (path != "" && path != markerPath) {
			return nil
		}
		path = markerPath
	} else if identified || !inspection {
		if !validLibrary(a.library, a.role) {
			return nil
		}
	}
	write := false
	switch op {
	case "stat", "file", "walk", "hash", "batch":
	case "init", "put", "replace", "mkdir", "remove", "rmdir", "rename":
		write = true
	default:
		return nil
	}
	a.mutation = write
	if post := write || op == "batch"; (post && r.Method != "POST") || (!post && r.Method != "GET") {
		return nil
	}
	if op == "init" || op == "put" || op == "replace" || op == "batch" {
		if r.ContentLength < 0 || (r.ContentLength == 0 && r.Header.Get("Content-Length") != "0") {
			return nil
		}
	} else if r.ContentLength != 0 {
		return nil
	}
	if op == "batch" {
		ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || ct != "application/json" || len(r.Header.Values("Content-Type")) != 1 ||
			r.ContentLength == 0 || r.ContentLength > batchMaxBody || path != "" {
			return nil
		}
	} else if path == "" && op != "stat" && op != "walk" {
		return nil
	}
	if op == "replace" && (a.role != "previews" || !previewPath(path)) {
		return nil
	}
	if op == "rename" && to == "" {
		return nil
	}
	for _, p := range []string{path, to} {
		if p == "" {
			continue
		}
		if !utf8.ValidString(p) || !pool.ValidPath(p) {
			return nil
		}
		if write && op != "init" {
			// Protect markers even if a nested library is addressed from its parent.
			parent, name := pool.SplitPath(p)
			_, folder := pool.SplitPath(parent)
			if strings.EqualFold(folder, ".okphotos") && strings.EqualFold(name, "root.json") {
				return nil
			}
		}
	}
	a.path = a.root
	if path != "" {
		a.path += "/" + path
	}
	if to != "" {
		a.to = a.root + "/" + to
	}
	for _, p := range []string{a.path, a.to, a.root + "/" + markerPath} {
		if p != "" {
			if _, rel := splitDAVPath(p); len(rel) > pool.MaxPathBytes {
				return nil
			}
		}
	}
	return a
}

func (s *Server) serveDirect(w http.ResponseWriter, r *http.Request, op string) {
	a := parseDirect(r, op)
	if a == nil {
		directError(w, r, "invalid")
		return
	}
	a.Server = s
	write := a.mutation
	var st int
	a.auth, st = s.authorizeRequest(r, s.policy.Load(), a.root, write)
	if st != 0 {
		directError(w, r, directStatus(st))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	var code string
	if write {
		code = a.write(w, r)
	} else if root, c := a.checkRoot(); c != "" {
		code = c
	} else {
		code = a.read(w, r, root)
	}
	if code == "missing" {
		// A disappearing share/marker must never be interpreted as a missing photo.
		if _, c := a.checkRoot(); c != "" {
			code = "offline"
		}
	}
	if code != "" {
		directError(w, r, code)
	} else if write {
		w.WriteHeader(204)
	}
}

func (a *directRequest) lookupItem(path string, children bool) (*Listing, string) {
	l, err := a.lookup(path, children, &a.auth)
	if err != nil {
		return nil, directStatus(httpStatusOf(err))
	}
	if l.Self.Unavailable || (a.dirID != "" && l.Self.DirID != a.dirID) {
		return nil, "offline"
	}
	if !a.auth.allowReadDir(l.Self.DirID) {
		return nil, "readonly"
	}
	return l, ""
}

func (a *directRequest) checkRoot() (*Item, string) {
	l, c := a.lookupItem(a.root, false)
	if c != "" || !l.Self.Collection {
		return nil, "offline"
	}
	a.dirID = l.Self.DirID
	if a.library != "" {
		it, stream, c := a.open(a.root + "/" + markerPath)
		if c != "" {
			return nil, "offline"
		}
		defer stream.Close()
		if !validMarker(stream, it.Size, it.SHA256, a.library, a.role) {
			return nil, "offline"
		}
	}
	return &l.Self, ""
}

// Accept additional marker fields but not duplicate or case-aliased identity keys.
func validMarker(src io.Reader, size uint64, sha, library, role string) bool {
	if size == 0 || size > markerLimit {
		return false
	}
	// Also bound the actual read and reject a stream longer than advertised.
	limited := &io.LimitedReader{R: src, N: int64(size) + 1}
	h := sha256.New()
	d := json.NewDecoder(io.TeeReader(limited, h))
	tok, err := d.Token()
	if err != nil || tok != json.Delim('{') {
		return false
	}
	var format, lib, r string
	var version int
	seen := make(map[string]bool)
	for d.More() {
		k, err := d.Token()
		name, ok := k.(string)
		if err != nil || !ok || seen[name] {
			return false
		}
		seen[name] = true
		var dst any
		switch name {
		case "format":
			dst = &format
		case "version":
			dst = &version
		case "library_id":
			dst = &lib
		case "role":
			dst = &r
		default:
			for _, key := range []string{"format", "version", "library_id", "role"} {
				if strings.EqualFold(name, key) {
					return false
				}
			}
			dst = new(json.RawMessage)
		}
		if d.Decode(dst) != nil {
			return false
		}
	}
	if _, err = d.Token(); err != nil || d.Decode(new(json.RawMessage)) != io.EOF {
		return false
	}
	return limited.N == 1 && hex.EncodeToString(h.Sum(nil)) == sha && format == "okphotos-root" && version == 1 && validLibrary(lib, r) && (library == "" || (lib == library && r == role))
}

// Pin the open fds, not the server mutex, for the duration of a download.
// The caller closes the fds or hands them to stream.
func (a *directRequest) pin(path string) (*OpenedFile, string) {
	_, rel := splitDAVPath(path)
	var o *OpenedFile
	var err error
	if a.auth.pool == nil {
		o, err = a.core.OpenFile(path, true)
		if err != nil {
			return nil, directStatus(httpStatusOf(err))
		}
		if o.Item.DirID != a.dirID {
			o.CloseFDs()
			return nil, "offline"
		}
	} else {
		for try := 1; ; try++ {
			seq := a.poolEngine().JournalSeq()
			l, c := a.lookupItem(path, false)
			if c != "" {
				return nil, c
			}
			if l.Self.Collection {
				return nil, "invalid"
			}
			o, err = a.core.OpenFileIn(l.Self.PoolMember, rel, path, true)
			if err == nil {
				break
			}
			if try >= poolReadTries || seq == a.poolEngine().JournalSeq() {
				return nil, "offline"
			}
		}
	}
	if o.Item.Collection {
		o.CloseFDs()
		return nil, "invalid"
	}
	// Opening a verified stream can hash the entire object. Check the pinned
	// size first, even for marker discovery without a library ID.
	if path == a.root+"/"+markerPath && o.Item.Size > markerLimit {
		o.CloseFDs()
		return nil, "offline"
	}
	return o, ""
}

// Takes over the pinned fds, also on failure.
func (a *directRequest) stream(o *OpenedFile) (io.ReadCloser, string) {
	defer o.CloseFDs()
	if !isHexLen(o.Item.SHA256, 64) {
		return nil, "corrupt"
	}
	stream, err := a.core.OpenVerifiedStream(o, 0, o.Item.Size)
	if err != nil {
		// Without a block index the bridge verifies the entire object at open.
		// A failed replica digest therefore precedes the first Read.
		if httpStatusOf(err) == 500 {
			return nil, "corrupt"
		}
		return nil, directStatus(httpStatusOf(err))
	}
	return stream, ""
}

func (a *directRequest) open(path string) (Item, io.ReadCloser, string) {
	o, c := a.pin(path)
	if c != "" {
		return Item{}, nil, c
	}
	if o.Item.Size > a.MaxBytes() {
		o.CloseFDs()
		return Item{}, nil, "io"
	}
	stream, c := a.stream(o)
	if c != "" {
		return Item{}, nil, c
	}
	return o.Item, stream, ""
}

func (a *directRequest) read(w http.ResponseWriter, r *http.Request, root *Item) string {
	switch a.op {
	case "stat":
		it := root
		if a.path != a.root {
			l, c := a.lookupItem(a.path, false)
			if c != "" {
				return c
			}
			it = &l.Self
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"size": it.Size, "mtime": it.MtimeSec, "dir": it.Collection})
		return ""
	case "walk":
		return a.walk(w, r)
	case "batch":
		return a.batch(w, r)
	}
	o, c := a.pin(a.path)
	if c != "" {
		return c
	}
	it := o.Item
	if it.Size > a.MaxBytes() {
		o.CloseFDs()
		return "io"
	}
	if !isHexLen(it.SHA256, 64) {
		o.CloseFDs()
		return "corrupt"
	}

	// Small files (< 1 MiB) and small hash requests verify into memory first so a corrupt .tree
	// leaf mid-stream transparently falls back to whole-file verification and repairs the sidecar.
	if (a.op == "file" && it.Size < davStreamMinSize) || (a.op == "hash" && it.Size <= 4<<20) {
		data, err := a.core.ReadVerifiedSlice(o, 0, it.Size)
		if err != nil {
			if httpStatusOf(err) == 500 {
				return "corrupt"
			}
			return directStatus(httpStatusOf(err))
		}
		if a.op == "hash" {
			sum := sha256.Sum256(data)
			got := hex.EncodeToString(sum[:])
			if got != it.SHA256 {
				return "corrupt"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"size": uint64(len(data)), "sha256": got})
			return ""
		}
		fileHeaders(w, it)
		w.WriteHeader(200)
		if len(data) > 0 {
			rc := http.NewResponseController(w)
			_ = rc.SetWriteDeadline(time.Now().Add(writeIdleLimit))
			_, _ = w.Write(data)
			_ = rc.SetWriteDeadline(time.Time{})
		}
		return ""
	}

	// Full streaming file >= 1 MiB shares the 16-producer cap with WebDAV.
	if a.op == "file" && it.Size >= davStreamMinSize {
		select {
		case a.streamSlots <- struct{}{}:
			defer func() { <-a.streamSlots }()
		default:
			o.CloseFDs()
			return "offline"
		}
	}

	stream, c := a.stream(o)
	if c != "" {
		return c
	}
	defer stream.Close()
	h := sha256.New()
	rc := http.NewResponseController(w)
	defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()
	buf := make([]byte, 256*1024)
	var total uint64
	for {
		if r.Context().Err() != nil {
			if a.op == "file" && total != 0 {
				panic(http.ErrAbortHandler)
			}
			return "io"
		}
		n, err := stream.Read(buf)
		if n > 0 {
			if a.op == "hash" {
				_, _ = h.Write(buf[:n])
			} else {
				if total == 0 {
					fileHeaders(w, it)
				}
				_ = rc.SetWriteDeadline(time.Now().Add(writeIdleLimit))
				if _, e := w.Write(buf[:n]); e != nil {
					panic(http.ErrAbortHandler)
				}
			}
			total += uint64(n)
		}
		if err == io.EOF && total == it.Size {
			break
		}
		if err != nil {
			if a.op == "file" && total != 0 {
				panic(http.ErrAbortHandler)
			}
			return "corrupt"
		}
	}
	if a.op == "hash" {
		sum := hex.EncodeToString(h.Sum(nil))
		if sum != it.SHA256 {
			return "corrupt"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"size": total, "sha256": sum})
	} else if total == 0 {
		fileHeaders(w, it)
		w.WriteHeader(200)
	}
	return ""
}
func fileHeaders(w http.ResponseWriter, it Item) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatUint(it.Size, 10))
	w.Header().Set("X-Content-SHA256", it.SHA256)
}

func (a *directRequest) walk(w http.ResponseWriter, r *http.Request) string {
	w.Header().Set("Content-Type", "application/x-ndjson")
	enc := json.NewEncoder(w)
	rc := http.NewResponseController(w)
	defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()
	started := false
	fail := func(code string) string {
		if started {
			panic(http.ErrAbortHandler)
		}
		return code
	}
	dirs := []string{a.path}
	for len(dirs) > 0 {
		path := dirs[len(dirs)-1]
		dirs = dirs[:len(dirs)-1]
		if r.Context().Err() != nil || a.draining.Load() || a.policy.Load().gen != a.auth.pol.gen {
			return fail("offline")
		}
		l, c := a.lookupItem(path, true)
		if c != "" {
			return fail(c)
		}
		if !l.Self.Collection {
			return fail("invalid")
		}
		for _, it := range l.Children {
			if it.Unavailable {
				return fail("offline")
			}
			if it.Collection {
				dirs = append(dirs, it.Path)
				continue
			}
			started = true
			_ = rc.SetWriteDeadline(time.Now().Add(writeIdleLimit))
			if err := enc.Encode(struct {
				Path  string `json:"path"`
				Size  uint64 `json:"size"`
				Mtime int64  `json:"mtime"`
			}{strings.TrimPrefix(it.Path, a.root+"/"), it.Size, it.MtimeSec}); err != nil {
				panic(http.ErrAbortHandler)
			}
		}
	}
	if _, c := a.checkRoot(); c != "" {
		return fail(c)
	}
	_ = enc.Encode(map[string]bool{"done": true})
	return ""
}
