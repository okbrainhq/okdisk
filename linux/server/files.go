package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"okdisk/pool"
)

const (
	transferChunk   = 1024 * 1024
	maxPathBytes    = 1024
	maxSegmentBytes = 255
	maxNameBytes    = 255
)

var (
	dirIDRe       = regexp.MustCompile(`^[0-9a-f]{32}$`)
	idempotencyRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:\-]{0,127}$`)
	sha256Re      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	byteRangeRe   = regexp.MustCompile(`^([0-9]*)-([0-9]*)$`)
	attrsNumRe    = regexp.MustCompile(`^-?[0-9]{1,19}$`)
	guardedRe     = regexp.MustCompile(`^([0-9]+):([0-9]{1,19})$`)
	digitsRe      = regexp.MustCompile(`^[0-9]+$`)
	strongETagRe  = regexp.MustCompile(`^"([0-9a-f]{64})"$`)
)

var routeMethods = map[string][]string{
	"health":   {"GET"},
	"dirs":     {"GET", "POST"},
	"dir":      {"PATCH", "DELETE"},
	"browse":   {"GET"},
	"capacity": {"GET"},
	"folders":  {"POST", "PATCH", "DELETE"},
	"list":     {"GET"},
	"file":     {"GET", "PUT", "PATCH", "DELETE"},
	"move":     {"POST"},
	"transfer": {"POST"},
	"rmdir":    {"POST"},
	"attrs":    {"POST"},
}

var (
	dirFields         = []string{"id", "name", "replicas", "generation", "state", "latest_unknown"}
	browseEntryFields = []string{"name", "path", "kind", "size", "sha256", "generation", "modified", "attrs"}
	browseTopFields   = []string{"generation", "latest_unknown", "degraded", "index_verified", "head_proven", "warnings"}
)

type TransferBudget struct {
	tmpDir       string
	maxTransfers int
	maxTempBytes int64
	diskReserve  int64

	mu       sync.Mutex
	active   int
	reserved int64
}

func NewTransferBudget(tmpDir string, maxTransfers int, maxTempBytes, diskReserve int64) *TransferBudget {
	return &TransferBudget{
		tmpDir:       tmpDir,
		maxTransfers: maxTransfers,
		maxTempBytes: maxTempBytes,
		diskReserve:  diskReserve,
	}
}

func (b *TransferBudget) CapacityBudget() (int64, int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var remaining int64
	if b.active < b.maxTransfers {
		remaining = b.maxTempBytes - b.reserved
		if remaining < 0 {
			remaining = 0
		}
	}
	return b.diskReserve + b.reserved, remaining
}

func fsFreeBytes(dir string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	avail := uint64(st.Bavail)
	bsize := uint64(st.Bsize)
	if avail > uint64(MaxInt63)/bsize {
		return MaxInt63, nil
	}
	return int64(avail * bsize), nil
}

func (b *TransferBudget) checkLocked(nbytes int64) *HTTPError {
	if b.active >= b.maxTransfers {
		return NewHTTPError(503, "busy", "too many concurrent transfers", map[string]string{"Retry-After": "30"})
	}
	if b.reserved+nbytes > b.maxTempBytes {
		return NewHTTPError(503, "busy", "temporary space budget exhausted", map[string]string{"Retry-After": "30"})
	}
	free, err := fsFreeBytes(b.tmpDir)
	if err == nil && free-nbytes-b.reserved < b.diskReserve {
		return NewHTTPError(507, "insufficient_storage", "not enough local temp space", nil)
	}
	return nil
}

func (b *TransferBudget) Check(nbytes int64) *HTTPError {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.checkLocked(nbytes)
}

func (b *TransferBudget) Acquire(nbytes int64) *HTTPError {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.checkLocked(nbytes); err != nil {
		return err
	}
	b.active++
	b.reserved += nbytes
	return nil
}

func (b *TransferBudget) Release(nbytes int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.active--
	b.reserved -= nbytes
}

// AcquireStaging reserves nbytes against maxTempBytes and diskReserve without taking a
// transfer concurrency slot (shared by WebDAV and direct /_okdisk/v1/ staging).
// Returns (releaseFn, 0) on success, (nil, 503) if temp budget is full, or (nil, 507) if local
// free space is below diskReserve.
func (b *TransferBudget) AcquireStaging(nbytes int64) (func(), int) {
	if nbytes <= 0 {
		return func() {}, 0
	}
	b.mu.Lock()
	if nbytes > b.maxTempBytes || b.reserved > b.maxTempBytes-nbytes {
		b.mu.Unlock()
		return nil, 503
	}
	free, err := fsFreeBytes(b.tmpDir)
	if err == nil && free-nbytes-b.reserved < b.diskReserve {
		b.mu.Unlock()
		return nil, 507
	}
	b.reserved += nbytes
	b.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			b.reserved -= nbytes
			b.mu.Unlock()
		})
	}, 0
}

func validateAttrsTuple(val string) (string, *HTTPError) {
	if len(val) > 48 {
		return "", NewHTTPError(400, "invalid_argument", "invalid attributes", nil)
	}
	parts := strings.Split(val, ":")
	if len(parts) != 3 {
		return "", NewHTTPError(400, "invalid_argument", "invalid attributes", nil)
	}
	var nums [3]int64
	for i, p := range parts {
		if !attrsNumRe.MatchString(p) {
			return "", NewHTTPError(400, "invalid_argument", "invalid attributes", nil)
		}
		n, err := strconv.ParseInt(p, 10, 64)
		if err != nil {
			return "", NewHTTPError(400, "invalid_argument", "invalid attributes", nil)
		}
		nums[i] = n
	}
	mode, atime, mtime := nums[0], nums[1], nums[2]
	maxTime := int64(1<<32) * 1_000_000_000
	if val != fmt.Sprintf("%d:%d:%d", mode, atime, mtime) ||
		mode < -1 || mode > 0o777 ||
		atime < -2 || atime >= maxTime ||
		mtime < -2 || mtime >= maxTime ||
		(mode == -1 && atime == -1 && mtime == -1) {
		return "", NewHTTPError(400, "invalid_argument", "invalid attributes", nil)
	}
	return val, nil
}

func checkSegments(segments []string) (string, *HTTPError) {
	for _, seg := range segments {
		if !utf8.ValidString(seg) {
			return "", NewHTTPError(400, "invalid_path", "path is not UTF-8", nil)
		}
		if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, `/\`) || len(seg) > maxSegmentBytes {
			return "", NewHTTPError(400, "invalid_path", "invalid path segment", nil)
		}
		for i := 0; i < len(seg); i++ {
			if seg[i] < 0x20 || seg[i] == 0x7f {
				return "", NewHTTPError(400, "invalid_path", "control characters in path", nil)
			}
		}
	}
	rel := strings.Join(segments, "/")
	if rel == "" || len(rel) > maxPathBytes || strings.HasPrefix(rel, "-") {
		return "", NewHTTPError(400, "invalid_path", "invalid path", nil)
	}
	return rel, nil
}

func cleanPath(val any, what string, allowRoot bool) (string, *HTTPError) {
	s, ok := val.(string)
	if !ok {
		return "", NewHTTPError(400, "invalid_argument", what+" must be a string", nil)
	}
	trimmed := s
	if strings.HasPrefix(trimmed, "/") {
		trimmed = trimmed[1:]
	}
	if strings.HasSuffix(trimmed, "/") {
		trimmed = trimmed[:len(trimmed)-1]
	}
	if trimmed == "" {
		if allowRoot {
			return "", nil
		}
		return "", NewHTTPError(400, "invalid_path", what+" is required", nil)
	}
	rel, err := checkSegments(strings.Split(trimmed, "/"))
	if err != nil {
		return "", NewHTTPError(err.Status, err.Code, what+": "+err.Message, nil)
	}
	return rel, nil
}

// strictPercentDecode decodes %XX escapes and rejects invalid UTF-8 sequences.
func strictPercentDecode(s string) (string, bool) {
	// Unlike url.PathUnescape, enforce valid UTF-8 and valid hex escapes.
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' {
			if i+2 >= len(s) {
				return "", false
			}
			hi, ok1 := fromHex(s[i+1])
			lo, ok2 := fromHex(s[i+2])
			if !ok1 || !ok2 {
				return "", false
			}
			b.WriteByte((hi << 4) | lo)
			i += 2
		} else {
			b.WriteByte(s[i])
		}
	}
	out := b.String()
	if !utf8.ValidString(out) {
		return "", false
	}
	return out, true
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

type fileRoute struct {
	kind  string
	dirID string
	fpath string
}

func resolveFileRoute(rel string) (*fileRoute, *HTTPError) {
	if rel == "/v1/health" {
		return &fileRoute{kind: "health"}, nil
	}
	if rel == "/v1/dirs" || rel == "/v1/dirs/" {
		return &fileRoute{kind: "dirs"}, nil
	}
	const prefix = "/v1/dirs/"
	if !strings.HasPrefix(rel, prefix) {
		return nil, nil
	}
	rest := rel[len(prefix):]
	dirEnc, tail, hasSep := strings.Cut(rest, "/")
	dirID, ok := strictPercentDecode(dirEnc)
	if !ok || !dirIDRe.MatchString(dirID) {
		return nil, NewHTTPError(400, "invalid_argument", "invalid dir id", nil)
	}
	if !hasSep {
		return &fileRoute{kind: "dir", dirID: dirID}, nil
	}
	switch tail {
	case "browse", "capacity", "folders", "move", "rmdir", "attrs", "transfer":
		return &fileRoute{kind: tail, dirID: dirID}, nil
	case "files", "files/":
		return &fileRoute{kind: "list", dirID: dirID}, nil
	}
	if !strings.HasPrefix(tail, "files/") {
		return nil, nil
	}
	rawSegs := strings.Split(tail[len("files/"):], "/")
	segs := make([]string, 0, len(rawSegs))
	for _, enc := range rawSegs {
		dec, ok := strictPercentDecode(enc)
		if !ok {
			return nil, NewHTTPError(400, "invalid_path", "path is not UTF-8", nil)
		}
		segs = append(segs, dec)
	}
	clean, err := checkSegments(segs)
	if err != nil {
		return nil, err
	}
	return &fileRoute{kind: "file", dirID: dirID, fpath: clean}, nil
}

func rawRequestPath(r *http.Request) string {
	// Preserve percent-encoding on path segments (e.g. %2F inside a segment).
	if r.RequestURI != "" && strings.HasPrefix(r.RequestURI, "/") {
		p, _, _ := strings.Cut(r.RequestURI, "?")
		return p
	}
	return r.URL.EscapedPath()
}

func rawRequestQuery(r *http.Request) string {
	if r.RequestURI != "" {
		if _, q, ok := strings.Cut(r.RequestURI, "?"); ok {
			return q
		}
		return ""
	}
	return r.URL.RawQuery
}

func pickFields(m map[string]any, keys []string) map[string]any {
	out := make(map[string]any, len(keys))
	for _, k := range keys {
		if v, ok := m[k]; ok {
			out[k] = v
		}
	}
	return out
}

func isBinnedDir(d map[string]any) bool {
	for _, k := range []string{"deleted", "in_bin", "trashed"} {
		if b, ok := d[k].(bool); ok && b {
			return true
		}
	}
	if st, ok := d["state"].(string); ok && (st == "deleted" || st == "trashed") {
		return true
	}
	return false
}

type filesContext struct {
	svc           *Service
	srv           *BoundedHTTPServer
	prefix        string
	transferLimit int64
	baseHeaders   map[string]string
}

func (fc *filesContext) bodyAllowed(r *http.Request) bool {
	if r.Method == http.MethodDelete {
		p := rawRequestPath(r)
		if strings.HasPrefix(p, fc.prefix+"/v1/") {
			rt, err := resolveFileRoute(p[len(fc.prefix):])
			return err == nil && rt != nil && rt.kind == "folders"
		}
		return false
	}
	return r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions
}

func (fc *filesContext) dispatch(w http.ResponseWriter, r *http.Request) {
	p := rawRequestPath(r)
	if !strings.HasPrefix(p, fc.prefix+"/v1/") {
		WriteHTTPError(w, NewHTTPError(404, "not_found", "not_found", nil), fc.baseHeaders)
		return
	}
	rt, herr := resolveFileRoute(p[len(fc.prefix):])
	if herr != nil {
		WriteHTTPError(w, herr, fc.baseHeaders)
		return
	}
	if rt == nil {
		WriteHTTPError(w, NewHTTPError(404, "not_found", "not_found", nil), fc.baseHeaders)
		return
	}
	allowed := routeMethods[rt.kind]
	methodOK := false
	for _, m := range allowed {
		if m == r.Method {
			methodOK = true
			break
		}
	}
	if !methodOK {
		WriteHTTPError(w, NewHTTPError(405, "method_not_allowed", r.Method+" is not allowed here",
			map[string]string{"Allow": strings.Join(allowed, ", ")}), fc.baseHeaders)
		return
	}

	// In fixture mode, /v1 mutations require the opt-in .okdisk-dav-writable marker.
	if fc.svc.FixtureMode && fc.prefix == "" && r.Method != http.MethodGet && r.Method != http.MethodHead {
		if !fc.svc.Layout.WritesAllowed() {
			if r.ContentLength != 0 {
				w.Header().Set("Connection", "close")
			}
			WriteHTTPError(w, NewHTTPError(403, "writes_disabled",
				"fixture writes are disabled (create .okdisk-dav-writable to enable)", nil), fc.baseHeaders)
			return
		}
	}

	// A transfer to another top-level directory names two directories, each a shared or a plain
	// one; it resolves both itself (pool_promote.go).
	if rt.kind == "transfer" {
		fc.handleTransfer(w, r, rt.dirID)
		return
	}

	// A directory id may name a shared directory (served by the pool layer, which resolves the
	// member directory and then runs the handlers below with it) or one of its member
	// directories (never addressable).
	if rt.dirID != "" && fc.dispatchPool(w, r, rt) {
		return
	}

	switch rt.kind {
	case "health":
		WriteJSON(w, 200, map[string]any{"ok": true}, nil, fc.baseHeaders)
	case "dirs":
		if r.Method == http.MethodGet {
			fc.handleListDirs(w)
		} else {
			fc.handleMkdir(w, r)
		}
	case "dir":
		if r.Method == http.MethodPatch {
			fc.handleRenameDir(w, r, rt.dirID)
		} else {
			fc.handleDeleteDir(w, rt.dirID)
		}
	case "browse":
		fc.handleBrowse(w, r, rt.dirID)
	case "capacity":
		if rawRequestQuery(r) != "" {
			WriteHTTPError(w, NewHTTPError(400, "invalid_argument", "capacity takes no query parameters", nil), fc.baseHeaders)
			return
		}
		res, cerr := QueryCapacity(fc.svc, rt.dirID, fc.svc.GuardedWriteLimit(fc.transferLimit))
		if cerr != nil {
			WriteHTTPError(w, cerr, fc.baseHeaders)
			return
		}
		WriteJSON(w, 200, res, nil, fc.baseHeaders)
	case "attrs":
		fc.handleSetAttrs(w, r, rt.dirID)
	case "folders":
		fc.handleFolders(w, r, rt.dirID)
	case "list":
		res, err := fc.svc.Cli.Run("list", rt.dirID)
		if err != nil {
			WriteHTTPError(w, CLIHTTPError(err), fc.baseHeaders)
			return
		}
		WriteJSON(w, 200, res, nil, fc.baseHeaders)
	case "rmdir":
		body, herr := ReadJSONBody(r, false)
		if herr != nil {
			WriteHTTPError(w, herr, fc.baseHeaders)
			return
		}
		path, herr := cleanPath(body["path"], "path", false)
		if herr != nil {
			WriteHTTPError(w, herr, fc.baseHeaders)
			return
		}
		fc.svc.dataMu.Lock()
		res, err := fc.svc.Cli.Run("rmdir", rt.dirID, path)
		fc.svc.dataMu.Unlock()
		if err != nil {
			WriteHTTPError(w, CLIHTTPError(err), fc.baseHeaders)
			return
		}
		WriteJSON(w, 200, res, nil, fc.baseHeaders)
	case "move":
		oldP, newP, herr := readMoveRequest(r)
		if herr != nil {
			WriteHTTPError(w, herr, fc.baseHeaders)
			return
		}
		fc.svc.dataMu.Lock()
		res, err := fc.svc.Cli.Run("move", rt.dirID, oldP, newP)
		fc.svc.dataMu.Unlock()
		if err != nil {
			WriteHTTPError(w, CLIHTTPError(err), fc.baseHeaders)
			return
		}
		WriteJSON(w, 200, res, nil, fc.baseHeaders)
	case "file":
		switch r.Method {
		case http.MethodPut, http.MethodPatch:
			fc.handleUpload(w, r, rt.dirID, rt.fpath)
		case http.MethodGet:
			fc.handleDownload(w, r, rt.dirID, rt.fpath)
		case http.MethodDelete:
			fc.svc.dataMu.Lock()
			res, err := fc.svc.Cli.Run("delete", rt.dirID, rt.fpath)
			fc.svc.dataMu.Unlock()
			if err != nil {
				WriteHTTPError(w, CLIHTTPError(err), fc.baseHeaders)
				return
			}
			WriteJSON(w, 200, res, nil, fc.baseHeaders)
		}
	}
}

// readMoveRequest reads the body of a move: {"path", "new_path"}.
func readMoveRequest(r *http.Request) (oldP, newP string, herr *HTTPError) {
	body, herr := ReadJSONBody(r, false)
	if herr != nil {
		return "", "", herr
	}
	if oldP, herr = cleanPath(body["path"], "path", false); herr != nil {
		return "", "", herr
	}
	if newP, herr = cleanPath(body["new_path"], "new_path", false); herr != nil {
		return "", "", herr
	}
	return oldP, newP, nil
}

func (fc *filesContext) handleListDirs(w http.ResponseWriter) {
	status, err := fc.svc.Cli.RunWithOptions(RunOptions{Timeout: 60 * time.Second}, "status")
	if err != nil {
		WriteHTTPError(w, CLIHTTPError(err), fc.baseHeaders)
		return
	}
	live := make([]map[string]any, 0)
	for _, d := range asObjects(status["dirs"]) {
		if !isBinnedDir(d) {
			live = append(live, d)
		}
	}
	// Member directories of shared directories are never listed; each shared directory appears
	// once, with "mode": "shared".
	view := fc.svc.Pools.view(live)
	WriteJSON(w, 200, map[string]any{"dirs": view.listEntries(dirFields, view.poolEntry)}, nil, fc.baseHeaders)
}

func (fc *filesContext) handleMkdir(w http.ResponseWriter, r *http.Request) {
	body, herr := ReadJSONBody(r, false)
	if herr != nil {
		WriteHTTPError(w, herr, fc.baseHeaders)
		return
	}
	shared, herr := createMode(body)
	if herr != nil {
		WriteHTTPError(w, herr, fc.baseHeaders)
		return
	}
	if shared {
		res, herr := fc.svc.Pools.createFromBody(r.Context(), body)
		if herr != nil {
			WriteHTTPError(w, herr, fc.baseHeaders)
			return
		}
		WriteJSON(w, 201, res, nil, fc.baseHeaders)
		return
	}
	name, okName := body["name"].(string)
	if okName {
		if herr := fc.svc.Pools.checkPlainDirName(name); herr != nil {
			WriteHTTPError(w, herr, fc.baseHeaders)
			return
		}
	}
	replicas, okRep := jsonInt(body["replicas"])
	if !okName || !okRep {
		WriteHTTPError(w, NewHTTPError(400, "invalid_argument", "name (string) and replicas (integer) required", nil), fc.baseHeaders)
		return
	}
	if replicas < 1 || replicas > 64 {
		WriteHTTPError(w, NewHTTPError(400, "invalid_argument", "replicas out of range", nil), fc.baseHeaders)
		return
	}
	if _, err := CheckArg(name, "name"); err != nil {
		WriteHTTPError(w, CLIHTTPError(err), fc.baseHeaders)
		return
	}
	fc.svc.dataMu.Lock()
	res, err := fc.svc.Cli.Run("mkdir", name, strconv.FormatInt(replicas, 10))
	fc.svc.dataMu.Unlock()
	if err != nil {
		WriteHTTPError(w, CLIHTTPError(err), fc.baseHeaders)
		return
	}
	WriteJSON(w, 201, res, nil, fc.baseHeaders)
}

func (fc *filesContext) handleRenameDir(w http.ResponseWriter, r *http.Request, dirID string) {
	body, herr := ReadJSONBody(r, false)
	if herr != nil {
		WriteHTTPError(w, herr, fc.baseHeaders)
		return
	}
	name, ok := body["name"].(string)
	if !ok || name == "" {
		WriteHTTPError(w, NewHTTPError(400, "invalid_argument", "name (string) is required", nil), fc.baseHeaders)
		return
	}
	if pool.IsReservedName(name) {
		WriteHTTPError(w, reservedNameError(), fc.baseHeaders)
		return
	}
	if strings.Contains(name, "/") || len(name) > maxNameBytes {
		WriteHTTPError(w, NewHTTPError(400, "invalid_argument", "name must be at most 255 bytes without '/'", nil), fc.baseHeaders)
		return
	}
	if _, err := CheckArg(name, "name"); err != nil {
		WriteHTTPError(w, CLIHTTPError(err), fc.baseHeaders)
		return
	}
	if herr := fc.svc.Pools.checkPlainDirName(name); herr != nil {
		WriteHTTPError(w, herr, fc.baseHeaders)
		return
	}
	fc.svc.dataMu.Lock()
	res, err := fc.svc.Cli.Run("dir-rename", dirID, name)
	fc.svc.dataMu.Unlock()
	if err != nil {
		WriteHTTPError(w, CLIHTTPError(err), fc.baseHeaders)
		return
	}
	WriteJSON(w, 200, res, nil, fc.baseHeaders)
}

func (fc *filesContext) handleDeleteDir(w http.ResponseWriter, dirID string) {
	fc.svc.dataMu.Lock()
	res, err := fc.svc.Cli.Run("dir-delete", dirID)
	fc.svc.dataMu.Unlock()
	if err != nil {
		WriteHTTPError(w, CLIHTTPError(err), fc.baseHeaders)
		return
	}
	WriteJSON(w, 200, res, nil, fc.baseHeaders)
}

func parseBrowseQuery(rawQuery string, itemRelative bool) (string, *HTTPError) {
	if rawQuery == "" {
		return "", nil
	}
	pairs := strings.Split(rawQuery, "&")
	if len(pairs) > 8 {
		return "", NewHTTPError(400, "invalid_argument", "malformed query string", nil)
	}
	var pathVals []string
	unknown := map[string]struct{}{}
	for _, pair := range pairs {
		if pair == "" {
			return "", NewHTTPError(400, "invalid_argument", "malformed query string", nil)
		}
		kRaw, vRaw, hasEq := strings.Cut(pair, "=")
		if !hasEq {
			return "", NewHTTPError(400, "invalid_argument", "malformed query string", nil)
		}
		k, ok1 := strictQueryUnescape(kRaw)
		v, ok2 := strictQueryUnescape(vRaw)
		if !ok1 || !ok2 {
			return "", NewHTTPError(400, "invalid_argument", "malformed query string", nil)
		}
		if k != "path" {
			unknown[k] = struct{}{}
		} else {
			pathVals = append(pathVals, v)
		}
	}
	if len(unknown) > 0 {
		keys := make([]string, 0, len(unknown))
		for k := range unknown {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return "", NewHTTPError(400, "invalid_argument", fmt.Sprintf("unknown query parameters: %v", keys), nil)
	}
	if len(pathVals) > 1 {
		return "", NewHTTPError(400, "invalid_argument", "path given more than once", nil)
	}
	if len(pathVals) == 0 {
		return "", nil
	}
	if itemRelative {
		// The core validates the relative path. A valid child name can start with
		// a dash once its original parent prefix has been removed.
		return pathVals[0], nil
	}
	return cleanPath(pathVals[0], "path", true)
}

func strictQueryUnescape(s string) (string, bool) {
	return strictPercentDecode(strings.ReplaceAll(s, "+", " "))
}

func (fc *filesContext) handleBrowse(w http.ResponseWriter, r *http.Request, dirID string) {
	p, herr := parseBrowseQuery(rawRequestQuery(r), false)
	if herr != nil {
		WriteHTTPError(w, herr, fc.baseHeaders)
		return
	}
	args := []string{dirID}
	if p != "" {
		args = append(args, p)
	}
	res, err := fc.svc.Cli.Run("browse", args...)
	if err != nil {
		WriteHTTPError(w, CLIHTTPError(err), fc.baseHeaders)
		return
	}
	rawEntries, ok := res["entries"].([]any)
	if !ok {
		WriteHTTPError(w, NewHTTPError(500, "cli_bad_output", "core browse did not return entries", nil), fc.baseHeaders)
		return
	}
	entries := make([]map[string]any, 0, len(rawEntries))
	for _, item := range rawEntries {
		e, ok := item.(map[string]any)
		if !ok {
			continue
		}
		kind, _ := e["kind"].(string)
		if kind == "file" || kind == "folder" {
			entries = append(entries, pickFields(e, browseEntryFields))
		}
	}
	out := pickFields(res, browseTopFields)
	out["dir"] = dirID
	out["path"] = p
	out["guarded_write_limit"] = fc.svc.GuardedWriteLimit(fc.transferLimit)
	out["entries"] = entries
	WriteJSON(w, 200, out, nil, fc.baseHeaders)
}

func (fc *filesContext) handleFolders(w http.ResponseWriter, r *http.Request, dirID string) {
	body, herr := ReadJSONBody(r, false)
	if herr != nil {
		WriteHTTPError(w, herr, fc.baseHeaders)
		return
	}
	if r.Method == http.MethodPatch {
		oldP, herr := cleanPath(body["path"], "path", false)
		if herr != nil {
			WriteHTTPError(w, herr, fc.baseHeaders)
			return
		}
		newP, herr := cleanPath(body["new_path"], "new_path", false)
		if herr != nil {
			WriteHTTPError(w, herr, fc.baseHeaders)
			return
		}
		if oldP == newP {
			WriteHTTPError(w, NewHTTPError(400, "invalid_argument", "path and new_path are the same", nil), fc.baseHeaders)
			return
		}
		fc.svc.dataMu.Lock()
		res, err := fc.svc.Cli.Run("folder-rename", dirID, oldP, newP)
		fc.svc.dataMu.Unlock()
		if err != nil {
			WriteHTTPError(w, CLIHTTPError(err), fc.baseHeaders)
			return
		}
		WriteJSON(w, 200, res, nil, fc.baseHeaders)
		return
	}
	p, herr := cleanPath(body["path"], "path", false)
	if herr != nil {
		WriteHTTPError(w, herr, fc.baseHeaders)
		return
	}
	if r.Method == http.MethodPost {
		extra, herr := folderCreateAttrs(body)
		if herr != nil {
			WriteHTTPError(w, herr, fc.baseHeaders)
			return
		}
		args := append([]string{dirID, p}, extra...)
		fc.svc.dataMu.Lock()
		res, err := fc.svc.Cli.Run("folder-create", args...)
		fc.svc.dataMu.Unlock()
		if err != nil {
			WriteHTTPError(w, CLIHTTPError(err), fc.baseHeaders)
			return
		}
		WriteJSON(w, 201, res, nil, fc.baseHeaders)
		return
	}
	fc.svc.dataMu.Lock()
	res, err := fc.svc.Cli.Run("folder-delete", dirID, p)
	fc.svc.dataMu.Unlock()
	if err != nil {
		WriteHTTPError(w, CLIHTTPError(err), fc.baseHeaders)
		return
	}
	WriteJSON(w, 200, res, nil, fc.baseHeaders)
}

// folderCreateAttrs reads the optional "attrs" of a folder creation and returns the extra
// arguments of `folder-create`.
func folderCreateAttrs(body map[string]any) ([]string, *HTTPError) {
	rawAttrs, has := body["attrs"]
	if !has {
		return nil, nil
	}
	s, ok := rawAttrs.(string)
	if !ok {
		return nil, NewHTTPError(400, "invalid_argument", "invalid attributes", nil)
	}
	at, herr := validateAttrsTuple(s)
	if herr != nil {
		return nil, herr
	}
	return []string{at}, nil
}

// attrsRequest is a validated SETATTR body.
type attrsRequest struct {
	path, kind, attrs, gen string
	hasSize                bool
	size                   int64
}

func readAttrsRequest(r *http.Request) (*attrsRequest, *HTTPError) {
	invalid := NewHTTPError(400, "invalid_argument", "invalid SETATTR request", nil)
	body, herr := ReadJSONBody(r, false)
	if herr != nil {
		return nil, herr
	}
	allowed := map[string]bool{"path": true, "kind": true, "attrs": true, "generation": true, "size": true}
	for k := range body {
		if !allowed[k] {
			return nil, NewHTTPError(400, "invalid_argument", "unknown SETATTR fields", nil)
		}
	}
	q := &attrsRequest{}
	if q.path, herr = cleanPath(body["path"], "path", false); herr != nil {
		return nil, herr
	}
	q.kind, _ = body["kind"].(string)
	if rawA, has := body["attrs"]; has {
		s, ok := rawA.(string)
		if !ok {
			return nil, NewHTTPError(400, "invalid_argument", "invalid attributes", nil)
		}
		at, herr := validateAttrsTuple(s)
		if herr != nil {
			return nil, herr
		}
		q.attrs = at
	}
	if _, q.hasSize = body["size"]; q.hasSize {
		v, ok := jsonInt(body["size"])
		if !ok || v < 0 || q.kind != "file" {
			return nil, invalid
		}
		q.size = v
	}
	if rawGen, has := body["generation"]; has {
		g, ok := jsonInt(rawGen)
		if !ok || g <= 0 || g > MaxInt63 {
			return nil, invalid
		}
		q.gen = strconv.FormatInt(g, 10)
	}
	if (q.kind != "file" && q.kind != "folder") || (q.attrs == "" && !q.hasSize) {
		return nil, invalid
	}
	return q, nil
}

// runSetAttrs applies a SETATTR request to one core directory.
func (fc *filesContext) runSetAttrs(dirID string, q *attrsRequest) (map[string]any, *HTTPError) {
	if !q.hasSize {
		res, err := fc.svc.Cli.Run("setattrs", dirID, q.path, q.kind, q.attrs, q.gen)
		if err != nil {
			return nil, CLIHTTPError(err)
		}
		return res, nil
	}
	capLim := fc.svc.EffectiveUploadLimit(fc.transferLimit)
	if q.size > capLim {
		return nil, NewHTTPError(413, "too_large", fmt.Sprintf("PATCH size limit is %d bytes", capLim), nil)
	}
	if herr := fc.svc.Budget.Acquire(q.size); herr != nil {
		return nil, herr
	}
	defer fc.svc.Budget.Release(q.size)
	res, err := fc.svc.Cli.Run("setattrs", dirID, q.path, q.kind, q.attrs, q.gen,
		strconv.FormatInt(q.size, 10), strconv.FormatInt(capLim, 10), fc.svc.UploadDir)
	if err != nil {
		return nil, CLIHTTPError(err)
	}
	return res, nil
}

func (fc *filesContext) handleSetAttrs(w http.ResponseWriter, r *http.Request, dirID string) {
	q, herr := readAttrsRequest(r)
	if herr != nil {
		WriteHTTPError(w, herr, fc.baseHeaders)
		return
	}
	fc.svc.dataMu.Lock()
	res, herr := fc.runSetAttrs(dirID, q)
	fc.svc.dataMu.Unlock()
	if herr != nil {
		WriteHTTPError(w, herr, fc.baseHeaders)
		return
	}
	WriteJSON(w, 200, res, nil, fc.baseHeaders)
}

func oneHeader(h http.Header, name string) (string, bool, *HTTPError) {
	vals := h.Values(name)
	if len(vals) > 1 {
		return "", false, NewHTTPError(400, "invalid_argument", name+" given more than once", nil)
	}
	if len(vals) == 0 {
		return "", false, nil
	}
	return strings.Trim(vals[0], " \t"), true, nil
}

func boundedDecimal(digits string, limit int64) int64 {
	d := strings.TrimLeft(digits, "0")
	if d == "" {
		return 0
	}
	limStr := strconv.FormatInt(limit, 10)
	if len(d) > len(limStr) {
		return limit
	}
	v, err := strconv.ParseInt(d, 10, 64)
	if err != nil || v > limit {
		return limit
	}
	return v
}

type uploadPlan struct {
	dirID      string
	path       string
	length     int64
	reserve    int64
	cap        int64
	command    string
	hasNumber  bool
	number     int64
	key        string
	digest     string
	hasGen     bool
	generation int64
	attrs      string
}

// uploadRouting lets an upload go to a directory that is only known once the request has been
// looked at. A plain directory needs none (nil): the directory of the route takes the upload. A
// shared directory supplies one: the pool layer chooses the member, and everything else about the
// upload (headers, staging, the core command, verification) stays the code below.
type uploadRouting struct {
	// before runs after the headers are validated and before the body is read. It returns the
	// directory to preflight, or the refusal that saves the client the upload.
	before func(plan *uploadPlan) (dirID string, herr *HTTPError)
	// commit runs once the body is staged. It returns the directory that takes the command and
	// a release function, called when the command has finished.
	commit func(plan *uploadPlan) (dirID string, release func(), herr *HTTPError)
	// result may rewrite the core's answer before it is sent.
	result func(res map[string]any)
}

func (fc *filesContext) precheckUpload(r *http.Request, dirID, fpath string, routing *uploadRouting) (*uploadPlan, *HTTPError) {
	var hasCL bool
	var n int64
	if clVals := r.Header.Values("Content-Length"); len(clVals) == 1 {
		v, err := strconv.ParseInt(strings.TrimSpace(clVals[0]), 10, 64)
		if err != nil || v < 0 {
			return nil, NewHTTPError(400, "invalid_content_length", "invalid_content_length", nil)
		}
		hasCL = true
		n = v
	}

	effLim := fc.svc.EffectiveUploadLimit(fc.transferLimit)
	guardedLim := fc.svc.GuardedWriteLimit(fc.transferLimit)
	limit := effLim

	key, hasKey, herr := oneHeader(r.Header, "Idempotency-Key")
	if herr != nil {
		return nil, herr
	}
	digest, hasDigest, herr := oneHeader(r.Header, "X-Content-SHA256")
	if herr != nil {
		return nil, herr
	}
	conditional, hasCond, herr := oneHeader(r.Header, "If-None-Match")
	if herr != nil {
		return nil, herr
	}
	offset, hasOffset, herr := oneHeader(r.Header, "X-OKDisk-Offset")
	if herr != nil {
		return nil, herr
	}
	sizeHdr, hasSize, herr := oneHeader(r.Header, "X-OKDisk-Size")
	if herr != nil {
		return nil, herr
	}
	attrs, hasAttrs, herr := oneHeader(r.Header, "X-OKDisk-Attrs")
	if herr != nil {
		return nil, herr
	}
	if hasAttrs {
		if _, herr := validateAttrsTuple(attrs); herr != nil {
			return nil, herr
		}
		if r.Method != http.MethodPut || hasKey || (routing == nil && (!hasCond || conditional != "*")) || (hasCond && conditional != "*") {
			return nil, NewHTTPError(400, "invalid_argument", "attributes require a conditional create without verifier", nil)
		}
	}
	guarded, hasGuarded, herr := oneHeader(r.Header, "X-OKDisk-Offset-If-Generation")
	if herr != nil {
		return nil, herr
	}
	var hasNum bool
	var number int64
	var hasGen bool
	var gen int64
	if hasGuarded {
		m := guardedRe.FindStringSubmatch(guarded)
		if r.Method != http.MethodPatch || hasOffset || hasSize || m == nil {
			return nil, NewHTTPError(400, "invalid_argument", "expected exclusive offset:generation PATCH header", nil)
		}
		offset = m[1]
		hasOffset = true
		g, err := strconv.ParseInt(m[2], 10, 64)
		if err != nil || g <= 0 || g >= MaxInt63 {
			return nil, NewHTTPError(400, "invalid_argument", "invalid PATCH generation", nil)
		}
		gen = g
		hasGen = true
	}

	var command string
	var scratch int64
	if r.Method == http.MethodPut {
		if hasOffset || hasSize {
			return nil, NewHTTPError(400, "invalid_argument", "offset and size headers require PATCH", nil)
		}
		if hasCond && conditional != "*" {
			return nil, NewHTTPError(400, "invalid_argument", "only If-None-Match: * is supported for PUT", nil)
		}
		if hasAttrs {
			command = "create-with-attrs"
		} else if hasCond {
			command = "put-if-absent"
		} else {
			command = "put"
		}
	} else {
		if hasCond || hasKey {
			return nil, NewHTTPError(400, "invalid_argument", "PATCH does not accept If-None-Match or Idempotency-Key", nil)
		}
		if hasOffset == hasSize {
			return nil, NewHTTPError(400, "invalid_argument", "PATCH requires exactly one offset or size header", nil)
		}
		if hasOffset {
			limit = guardedLim
		}
		digits := offset
		if hasSize {
			digits = sizeHdr
		}
		if !digitsRe.MatchString(digits) {
			return nil, NewHTTPError(400, "invalid_argument", "offset and size must be decimal byte counts", nil)
		}
		number = boundedDecimal(digits, limit+1)
		hasNum = true
		if number > limit {
			return nil, NewHTTPError(413, "too_large", fmt.Sprintf("PATCH size limit is %d bytes", limit), nil)
		}
		if hasSize {
			if hasCL && n > 0 {
				return nil, NewHTTPError(400, "unexpected_body", "size PATCH requires an empty body", nil)
			}
			command = "resize"
			hasCL = true
			n = 0
			scratch = number
		} else {
			if hasGen {
				command = "write-at-if-generation"
			} else {
				command = "write-at"
			}
			if hasCL && n > 0 {
				scratch = limit
			}
			if hasCL && n > limit-number {
				return nil, NewHTTPError(413, "too_large", fmt.Sprintf("write end exceeds the %d-byte limit", limit), nil)
			}
		}
	}

	if !hasCL {
		return nil, NewHTTPError(411, "length_required", "length_required", nil)
	}
	if n > limit {
		return nil, NewHTTPError(413, "too_large", fmt.Sprintf("upload limit is %d bytes", limit), nil)
	}
	if hasKey && !idempotencyRe.MatchString(key) {
		return nil, NewHTTPError(400, "invalid_argument", "invalid Idempotency-Key", nil)
	}
	if hasDigest {
		digest = strings.ToLower(digest)
		if !sha256Re.MatchString(digest) {
			return nil, NewHTTPError(400, "invalid_argument", "X-Content-SHA256 must be 64 hex chars", nil)
		}
	}

	if herr := fc.svc.Budget.Check(n + scratch); herr != nil {
		return nil, herr
	}
	plan := &uploadPlan{
		dirID:      dirID,
		path:       fpath,
		length:     n,
		reserve:    n + scratch,
		cap:        limit,
		command:    command,
		hasNumber:  hasNum,
		number:     number,
		key:        key,
		digest:     digest,
		hasGen:     hasGen,
		generation: gen,
		attrs:      attrs,
	}
	if routing != nil {
		target, herr := routing.before(plan)
		if herr != nil {
			return nil, herr
		}
		plan.dirID = target
	}
	if err := fc.svc.Preflight(plan.dirID); err != nil {
		return nil, CLIHTTPError(err)
	}
	return plan, nil
}

func (fc *filesContext) receiveUpload(r *http.Request, f *os.File, length int64) (string, *HTTPError) {
	conn, _ := connFromRequest(r)
	if !fc.srv.BodyReceiving(conn) {
		return "", NewHTTPError(503, "shutting_down", "the service is shutting down; retry shortly",
			map[string]string{"Retry-After": "5", "Connection": "close"})
	}
	h := sha256.New()
	buf := make([]byte, min(int64(transferChunk), max(length, 1)))
	remaining := length
	for remaining > 0 {
		toRead := int64(len(buf))
		if remaining < toRead {
			toRead = remaining
		}
		n, err := r.Body.Read(buf[:toRead])
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				fc.srv.BodyReceived(conn)
				if errors.Is(werr, syscall.ENOSPC) || errors.Is(werr, syscall.EDQUOT) {
					return "", NewHTTPError(507, "no_space", "could not stage request body: local storage is full", nil)
				}
				return "", NewHTTPError(500, "io_error", "could not stage request body", nil)
			}
			h.Write(buf[:n])
			remaining -= int64(n)
		}
		if err != nil {
			if err == io.EOF && remaining == 0 {
				break
			}
			fc.srv.BodyReceived(conn)
			if fc.srv.IsDraining() {
				return "", NewHTTPError(503, "shutting_down", "the service is shutting down; retry shortly",
					map[string]string{"Retry-After": "5", "Connection": "close"})
			}
			return "", NewHTTPError(400, "incomplete_body", "connection closed before full body", nil)
		}
	}
	if err := f.Sync(); err != nil {
		fc.srv.BodyReceived(conn)
		if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
			return "", NewHTTPError(507, "no_space", "could not stage request body: local storage is full", nil)
		}
		return "", NewHTTPError(500, "io_error", "could not stage request body", nil)
	}
	if !fc.srv.BodyReceived(conn) {
		return "", NewHTTPError(503, "shutting_down", "the service is shutting down; retry shortly",
			map[string]string{"Retry-After": "5", "Connection": "close"})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (fc *filesContext) handleUpload(w http.ResponseWriter, r *http.Request, dirID, fpath string) {
	fc.upload(w, r, dirID, fpath, nil)
}

// upload receives and commits one PUT or PATCH. routing is nil for a plain directory.
func (fc *filesContext) upload(w http.ResponseWriter, r *http.Request, dirID, fpath string, routing *uploadRouting) {
	// Note: precheck runs BEFORE reading r.Body, so net/http refuses Expect: 100-continue automatically on error.
	plan, herr := fc.precheckUpload(r, dirID, fpath, routing)
	if herr != nil {
		w.Header().Set("Connection", "close")
		WriteHTTPError(w, herr, fc.baseHeaders)
		return
	}
	if herr := fc.svc.Budget.Acquire(plan.reserve); herr != nil {
		w.Header().Set("Connection", "close")
		WriteHTTPError(w, herr, fc.baseHeaders)
		return
	}
	defer fc.svc.Budget.Release(plan.reserve)

	var tmpPath string
	defer func() {
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()

	var got string
	if plan.command == "resize" {
		emptySum := sha256.Sum256(nil)
		got = hex.EncodeToString(emptySum[:])
	} else {
		f, err := createStaged(fc.svc.UploadDir)
		if err != nil {
			w.Header().Set("Connection", "close")
			if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
				WriteHTTPError(w, NewHTTPError(507, "no_space", "could not stage request body: local storage is full", nil), fc.baseHeaders)
			} else {
				WriteHTTPError(w, NewHTTPError(500, "io_error", "could not stage request body", nil), fc.baseHeaders)
			}
			return
		}
		tmpPath = f.Name()
		got, herr = fc.receiveUpload(r, f, plan.length)
		_ = f.Close()
		if herr != nil {
			w.Header().Set("Connection", "close")
			WriteHTTPError(w, herr, fc.baseHeaders)
			return
		}
	}

	if plan.digest != "" && got != plan.digest {
		WriteHTTPError(w, NewHTTPError(400, "digest_mismatch", "body does not match X-Content-SHA256", nil), fc.baseHeaders)
		return
	}

	// The body is staged. A shared directory now takes its mutex (which includes dataMu) and
	// decides the member for good; a plain directory takes dataMu around its commit.
	// committed is called as soon as the core command has returned, before the answer is
	// written, so a slow client never holds the lock.
	fixResult := func(map[string]any) {}
	var commitOnce sync.Once
	committed := func() {}
	if routing != nil {
		target, release, herr := routing.commit(plan)
		if herr != nil {
			WriteHTTPError(w, herr, fc.baseHeaders)
			return
		}
		committed = func() { commitOnce.Do(release) }
		defer committed()
		plan.dirID = target
		fixResult = routing.result
	} else {
		fc.svc.dataMu.Lock()
		committed = func() { commitOnce.Do(fc.svc.dataMu.Unlock) }
		defer committed()
	}

	args := []string{plan.dirID, plan.path}
	if plan.hasNumber {
		args = append(args, strconv.FormatInt(plan.number, 10), strconv.FormatInt(plan.cap, 10), fc.svc.UploadDir)
		if tmpPath != "" {
			args = append(args, tmpPath)
		}
		if plan.hasGen {
			args = append(args, strconv.FormatInt(plan.generation, 10))
		}
		res, err := fc.svc.Cli.Run(plan.command, args...)
		committed()
		if err != nil {
			WriteHTTPError(w, CLIHTTPError(err), fc.baseHeaders)
			return
		}
		fixResult(res)
		WriteJSON(w, 200, res, nil, fc.baseHeaders)
		return
	}

	args = append(args, tmpPath)
	if plan.attrs != "" {
		args = append(args, plan.attrs)
	}
	if plan.key != "" {
		args = append(args, plan.key)
	}
	res, err := fc.svc.Cli.Run(plan.command, args...)
	committed()
	if err != nil {
		WriteHTTPError(w, CLIHTTPError(err), fc.baseHeaders)
		return
	}
	fixResult(res)
	replayed, _ := res["replayed"].(bool)
	if plan.command != "put-if-absent" || !replayed {
		if s, ok := res["sha256"].(string); ok && strings.ToLower(s) != got {
			WriteHTTPError(w, NewHTTPError(500, "verification_failed", "core stored different content", nil), fc.baseHeaders)
			return
		}
		if sz, ok := jsonInt(res["size"]); ok && sz != plan.length {
			WriteHTTPError(w, NewHTTPError(500, "verification_failed", "core stored a different size", nil), fc.baseHeaders)
			return
		}
	}
	status := 201
	if replayed {
		status = 200
	}
	WriteJSON(w, status, res, nil, fc.baseHeaders)
}

func singleRangeSpec(h http.Header) (string, bool) {
	vals := h.Values("Range")
	if len(vals) != 1 {
		return "", false
	}
	unit, spec, ok := strings.Cut(strings.Trim(vals[0], " \t"), "=")
	if !ok || !strings.EqualFold(unit, "bytes") || strings.Contains(spec, ",") {
		return "", false
	}
	return spec, true
}

func cliRangeArgs(h http.Header) ([]string, bool) {
	spec, ok := singleRangeSpec(h)
	if !ok {
		return nil, false
	}
	m := byteRangeRe.FindStringSubmatch(spec)
	if m == nil || (m[1] == "" && m[2] == "") {
		return nil, false
	}
	digest := ""
	if vals := h.Values("If-Range"); len(vals) > 0 {
		if len(vals) != 1 {
			return nil, false
		}
		sm := strongETagRe.FindStringSubmatch(strings.Trim(vals[0], " \t"))
		if sm == nil {
			return nil, false
		}
		digest = sm[1]
	}
	first := ""
	if m[1] != "" {
		first = strconv.FormatInt(boundedDecimal(m[1], MaxInt63), 10)
	}
	last := ""
	if m[2] != "" {
		last = strconv.FormatInt(boundedDecimal(m[2], MaxInt63), 10)
	}
	return []string{first, last, digest}, true
}

func downloadRange(h http.Header, size int64, etag string) (int64, int64, bool, *HTTPError) {
	spec, ok := singleRangeSpec(h)
	if !ok {
		return 0, 0, false, nil
	}
	if vals := h.Values("If-Range"); len(vals) > 0 {
		if len(vals) != 1 || strings.Trim(vals[0], " \t") != etag {
			return 0, 0, false, nil
		}
	}
	err416 := NewHTTPError(416, "range_not_satisfiable", "range_not_satisfiable", map[string]string{
		"Accept-Ranges": "bytes",
		"Content-Range": fmt.Sprintf("bytes */%d", size),
	})
	m := byteRangeRe.FindStringSubmatch(spec)
	if m == nil || size == 0 {
		return 0, 0, false, err416
	}
	first, last := m[1], m[2]
	if first == "" {
		suffix := boundedDecimal(last, size)
		if suffix == 0 {
			return 0, 0, false, err416
		}
		return size - suffix, size - 1, true, nil
	}
	start := boundedDecimal(first, size)
	end := size - 1
	if last != "" {
		e := boundedDecimal(last, size)
		if e < end {
			end = e
		}
	}
	if start > end {
		return 0, 0, false, err416
	}
	return start, end, true, nil
}

func openVerified(path string, wantSHA string, wantSize int64, checkSize bool) (*os.File, int64, *HTTPError) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, 0, NewHTTPError(500, "verification_failed", "core produced no output file", nil)
	}
	f := os.NewFile(uintptr(fd), path)
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, 0, NewHTTPError(500, "verification_failed", "output is not a regular file", nil)
	}
	wantSHA = strings.ToLower(wantSHA)
	if !sha256Re.MatchString(wantSHA) {
		_ = f.Close()
		return nil, 0, NewHTTPError(500, "verification_failed", "core did not report a sha256", nil)
	}
	if checkSize && st.Size() != wantSize {
		_ = f.Close()
		return nil, 0, NewHTTPError(500, "verification_failed", "size mismatch", nil)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		_ = f.Close()
		return nil, 0, NewHTTPError(500, "verification_failed", "read staged file failed", nil)
	}
	if hex.EncodeToString(h.Sum(nil)) != wantSHA {
		_ = f.Close()
		return nil, 0, NewHTTPError(500, "verification_failed", "sha256 mismatch", nil)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, 0, NewHTTPError(500, "verification_failed", "seek staged file failed", nil)
	}
	return f, st.Size(), nil
}

func (fc *filesContext) handleDownload(w http.ResponseWriter, r *http.Request, dirID, fpath string) {
	fc.download(w, r, dirID, fpath, false)
}

// download serves a file of one core directory. With requireProven, a result the core read from
// an index it could not prove current is refused with 503 instead of being served; shared
// directories ask for that (bytes are never served from an unproven member), plain directories
// keep the degraded read with its X-OKDisk-Degraded header.
func (fc *filesContext) download(w http.ResponseWriter, r *http.Request, dirID, fpath string, requireProven bool) {
	unproven := func(res map[string]any) bool {
		return requireProven && !(boolField(res, "index_verified") && boolField(res, "head_proven"))
	}
	refuseUnproven := func() {
		WriteHTTPError(w, NewHTTPError(503, "replica_unavailable", "the file is on a store that is not available now",
			map[string]string{"Retry-After": strconv.Itoa(pool.RetryAfterSeconds)}), fc.baseHeaders)
	}
	capLim := fc.svc.EffectiveUploadLimit(fc.transferLimit)
	reserve := capLim
	if herr := fc.svc.Budget.Acquire(reserve); herr != nil {
		// If capLim exceeds the remaining temp budget, tighten reservation to the actual file size.
		if herr.Status == 503 && fc.svc.Pools != nil {
			if opened, oerr := fc.svc.Pools.bridge().OpenFileIn(dirID, fpath, "/"+fpath, false); oerr == nil {
				opened.CloseFDs()
				if !opened.Item.Collection && opened.Item.Size <= uint64(capLim) {
					reserve = int64(opened.Item.Size)
					herr = fc.svc.Budget.Acquire(reserve)
				}
			}
		}
		if herr != nil {
			WriteHTTPError(w, herr, fc.baseHeaders)
			return
		}
	}
	defer fc.svc.Budget.Release(reserve)

	work, err := makeStageDir(fc.svc.DownloadDir)
	if err != nil {
		WriteHTTPError(w, NewHTTPError(500, "io_error", "could not create download staging dir", nil), fc.baseHeaders)
		return
	}
	defer dropStageDir(work)
	outPath := filepath.Join(work, stageOut)

	var result map[string]any
	if rArgs, ok := cliRangeArgs(r.Header); ok {
		maxLim := capLim
		if maxLim > MaxInt63 {
			maxLim = MaxInt63
		}
		cmdArgs := append([]string{dirID, fpath, outPath}, rArgs...)
		cmdArgs = append(cmdArgs, strconv.FormatInt(maxLim, 10))
		res, err := fc.svc.Cli.RunWithOptions(RunOptions{WatchDir: work, WatchLimit: capLim}, "get-range", cmdArgs...)
		if err != nil {
			var ce *CliError
			if !errors.As(err, &ce) || ce.Code != "unknown_command" {
				WriteHTTPError(w, CLIHTTPError(err), fc.baseHeaders)
				return
			}
		} else if rs, _ := res["range_status"].(string); rs != "full" {
			if unproven(res) {
				refuseUnproven()
				return
			}
			result = res
		}
	}

	var f *os.File
	var fullSize int64
	var ranged bool
	var start, end int64
	var hasInterval bool

	if result == nil {
		res, err := fc.svc.Cli.RunWithOptions(RunOptions{WatchDir: work, WatchLimit: capLim}, "get", dirID, fpath, outPath)
		if err != nil {
			WriteHTTPError(w, CLIHTTPError(err), fc.baseHeaders)
			return
		}
		if unproven(res) {
			refuseUnproven()
			return
		}
		result = res
		wantSHA, _ := result["sha256"].(string)
		wantSize, hasWantSize := jsonInt(result["size"])
		var herr *HTTPError
		f, fullSize, herr = openVerified(outPath, wantSHA, wantSize, hasWantSize)
		if herr != nil {
			WriteHTTPError(w, herr, fc.baseHeaders)
			return
		}
	} else {
		ranged = true
		sz, okSz := jsonInt(result["size"])
		shaStr, _ := result["sha256"].(string)
		mode, _ := result["range_verification"].(string)
		if !okSz || sz <= 0 || sz > capLim || !sha256Re.MatchString(shaStr) || (mode != "blocks-v1" && mode != "whole-sha256") {
			WriteHTTPError(w, NewHTTPError(500, "verification_failed", "invalid core range metadata", nil), fc.baseHeaders)
			return
		}
		fullSize = sz
		var herr *HTTPError
		start, end, hasInterval, herr = downloadRange(r.Header, fullSize, `"`+shaStr+`"`)
		if herr != nil {
			WriteHTTPError(w, herr, fc.baseHeaders)
			return
		}
		rStart, ok1 := jsonInt(result["range_start"])
		rEnd, ok2 := jsonInt(result["range_end"])
		if !hasInterval || !ok1 || !ok2 || rStart != start || rEnd != end {
			WriteHTTPError(w, NewHTTPError(500, "verification_failed", "core returned a different range", nil), fc.baseHeaders)
			return
		}
		sliceSHA, _ := result["slice_sha256"].(string)
		f, _, herr = openVerified(outPath, sliceSHA, end-start+1, true)
		if herr != nil {
			WriteHTTPError(w, herr, fc.baseHeaders)
			return
		}
	}
	defer f.Close()

	shaStr, _ := result["sha256"].(string)
	etag := `"` + shaStr + `"`
	if !ranged {
		var herr *HTTPError
		start, end, hasInterval, herr = downloadRange(r.Header, fullSize, etag)
		if herr != nil {
			WriteHTTPError(w, herr, fc.baseHeaders)
			return
		}
	}

	name := fpath
	if idx := strings.LastIndexByte(fpath, '/'); idx >= 0 {
		name = fpath[idx+1:]
	}
	hdr := w.Header()
	for k, v := range fc.baseHeaders {
		hdr.Set(k, v)
	}
	hdr.Set("X-Content-Type-Options", "nosniff")
	hdr.Set("Cache-Control", "no-store")
	hdr.Set("Content-Type", "application/octet-stream")
	hdr.Set("Content-Disposition", "attachment; filename*=UTF-8''"+percentEncodeRFC5987(name))
	hdr.Set("ETag", etag)
	hdr.Set("X-Content-SHA256", shaStr)
	hdr.Set("Accept-Ranges", "bytes")
	if genVal, ok := result["generation"]; ok && genVal != nil {
		hdr.Set("X-OKDisk-Generation", fmt.Sprint(genVal))
	}
	if deg, ok := result["degraded"].(bool); ok && deg {
		hdr.Set("X-OKDisk-Degraded", "1")
	}
	if unk, ok := result["latest_unknown"].(bool); ok && unk {
		hdr.Set("X-OKDisk-Latest-Unknown", "1")
	}

	status := 200
	remaining := fullSize
	if hasInterval {
		if !ranged {
			if _, err := f.Seek(start, io.SeekStart); err != nil {
				WriteHTTPError(w, NewHTTPError(500, "io_error", "seek failed", nil), fc.baseHeaders)
				return
			}
		}
		status = 206
		remaining = end - start + 1
		hdr.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, fullSize))
		rv := "whole-sha256"
		if ranged {
			if m, ok := result["range_verification"].(string); ok && m != "" {
				rv = m
			}
		}
		hdr.Set("X-OKDisk-Range-Verification", rv)
	}
	hdr.Set("Content-Length", strconv.FormatInt(remaining, 10))
	w.WriteHeader(status)
	_, _ = io.CopyN(w, f, remaining)
}

func percentEncodeRFC5987(s string) string {
	// Matches urllib.parse.quote(name, safe="").
	return strings.ReplaceAll(url.PathEscape(s), "+", "%2B")
}

// Suppress unused import.
var _ = json.Number("")
