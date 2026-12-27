package dav

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"okdisk/bridge"
	"okdisk/pool"
)

const (
	allowRO               = "OPTIONS, PROPFIND, HEAD, GET"
	allowRW               = "OPTIONS, PROPFIND, HEAD, GET, PUT, MKCOL, DELETE, MOVE, COPY, PROPPATCH, LOCK, UNLOCK"
	stagePrefix           = ".okdisk-dav-stage-"
	maxCopyNodes          = 65536
	maxTreeDepth          = 256
	readIdleLimit         = 30 * time.Second
	writeIdleLimit        = 60 * time.Second
	xmlReadLimit          = 15 * time.Second
	davStreamMinSize      = 1 << 20 // 1 MiB: full GETs >= this stream boundedly with 16-producer cap
	davBufferedRangeMax   = 2 << 20 // <= 2 MiB reads/ranges pre-verify in memory (mid-stream .tree repair)
	davStreamMaxProducers = 16
)

// StagingBudget lets the daemon share its --max-temp-bytes and --disk-reserve budget
// between /v1, /admin/files/v1, pool transfers, WebDAV, and the direct API.
type StagingBudget interface {
	AcquireStaging(bytes int64) (release func(), status int)
}

type policySnapshot struct {
	gen      uint64
	writable bool
	acl      *ACL
}

type reqAuth struct {
	pol      *policySnapshot
	clientIP netip.Addr
	hasIP    bool
	dirID    string
	access   AccessLevel
	rootRW   bool

	// pool is the shared directory the request path lies in (nil for a plain path) and poolTop
	// the top-level name it was resolved from.
	pool    *pool.Pool
	poolTop string
	// poolGroup is the placement group a PUT into a shared directory named with X-OkDisk-Group
	// ("" = none): it overrides the folder group of placement, not the path.
	poolGroup string
}

func (a *reqAuth) allowReadDir(dirID string) bool {
	if a.pol.acl == nil {
		return true
	}
	if !a.hasIP || dirID == "" {
		return false
	}
	return a.pol.acl.Eval(a.clientIP, dirID) >= AccessRO
}

func (a *reqAuth) allowWriteDir(dirID string) bool {
	if a.pol.acl == nil {
		return a.access == AccessRW
	}
	if !a.hasIP || dirID == "" {
		return false
	}
	return a.pol.acl.Eval(a.clientIP, dirID) == AccessRW
}

type Server struct {
	core         *Core
	meta         *MetaStore
	loopbackOnly bool
	maxBytes     atomic.Uint64
	scratchDir   string
	ownsScratch  bool
	mountPrefix  string
	budget       StagingBudget
	dataMu       sync.Locker
	streamSlots  chan struct{}

	// policy holds an immutable (gen, writable, acl) snapshot swapped atomically.
	// gen increments on every policy change so in-flight uploads cannot commit
	// after write permissions are modified or revoked.
	policyMu      sync.Mutex
	policy        atomic.Pointer[policySnapshot]
	writableCheck atomic.Pointer[func() bool]
	draining      atomic.Bool

	// pools is the registry of shared directories; nil for the standalone okdisk-dav.
	pools atomic.Pointer[PoolSource]
	// poolFactsHook, when set, may change the facts of a placement probe. Tests use it to make a
	// disk look full; nothing else sets it.
	poolFactsHook atomic.Pointer[func(*pool.Facts)]
	// transferHook, when set, is called around the steps of a transfer between top-level
	// directories (pool_promote.go). Crash tests use it; nothing else sets it.
	transferHook atomic.Pointer[func(pool.TransferPoint, string) error]

	writeMu  sync.Mutex // serializes DAV commit + lock/prop updates (never held during HTTP body I/O)
	staged   atomic.Int64
	uploadID atomic.Uint64

	// batchMem counts the verified bytes direct batch responses hold for their clients.
	batchMem byteGate
	// batchHook, when set, is called with the index of an admitted batch item before its
	// content is read. Tests use it to hold a read back; nothing else sets it.
	batchHook atomic.Pointer[func(int)]
}

func NewServer(stateDir string, loopbackOnly bool, maxBytes uint64, writable bool, scratchBase ...string) (*Server, error) {
	var scratch string
	ownsScratch := false
	if len(scratchBase) > 0 && scratchBase[0] != "" {
		realDir, err := filepath.EvalSymlinks(scratchBase[0])
		if err != nil {
			return nil, fmt.Errorf("resolve scratch dir: %w", err)
		}
		scratch = realDir
	} else {
		tmpBase := os.Getenv("TMPDIR")
		if tmpBase == "" {
			tmpBase = "/tmp"
		}
		realTmp, err := filepath.EvalSymlinks(tmpBase)
		if err != nil {
			return nil, fmt.Errorf("resolve TMPDIR: %w", err)
		}
		dir, err := os.MkdirTemp(realTmp, "okdisk-dav.")
		if err != nil {
			return nil, fmt.Errorf("create scratch dir: %w", err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			_ = os.RemoveAll(dir)
			return nil, fmt.Errorf("chmod scratch dir: %w", err)
		}
		scratch = dir
		ownsScratch = true
	}
	s := &Server{
		core:         bridge.NewCore(stateDir),
		meta:         newMetaStore(),
		loopbackOnly: loopbackOnly,
		scratchDir:   scratch,
		ownsScratch:  ownsScratch,
		streamSlots:  make(chan struct{}, davStreamMaxProducers),
	}
	s.maxBytes.Store(maxBytes)
	s.policy.Store(&policySnapshot{gen: 1, writable: writable})
	return s, nil
}

func (s *Server) MaxBytes() uint64 { return s.maxBytes.Load() }

func (s *Server) SetMaxBytes(n uint64) { s.maxBytes.Store(n) }

func (s *Server) SetStagingBudget(b StagingBudget) { s.budget = b }

func (s *Server) SetDataLocker(mu sync.Locker) { s.dataMu = mu }

func (s *Server) SetMountPrefix(prefix string) {
	s.mountPrefix = prefix
	s.meta.SetMountPrefix(prefix)
}

func (s *Server) SetWritableCheck(fn func() bool) {
	if fn == nil {
		s.writableCheck.Store(nil)
		return
	}
	s.writableCheck.Store(&fn)
}

func (s *Server) decodeURI(host, uri string) (string, bool, int) {
	return decodeDAVURIMount(s.mountPrefix, host, uri)
}

func (s *Server) effectiveWritable(pol *policySnapshot) bool {
	if fn := s.writableCheck.Load(); fn != nil {
		return (*fn)()
	}
	return pol.writable
}

func (s *Server) lockData(auth *reqAuth) func() {
	if auth.pool != nil {
		return s.lockPool(auth)
	}
	if s.dataMu != nil {
		s.dataMu.Lock()
		return s.dataMu.Unlock
	}
	return func() {}
}

func newServer(stateDir string, loopbackOnly bool, maxBytes uint64, writable bool) (*Server, error) {
	return NewServer(stateDir, loopbackOnly, maxBytes, writable)
}

func (s *Server) CheckCatalog() error {
	if _, err := s.core.RawStatus(); err != nil {
		if httpStatusOf(err) == 503 && os.Getenv("OKDISK_ALLOW_UNINIT") == "" {
			if _, statErr := os.Stat(filepath.Join(s.core.StateDir(), "okdisk.db")); statErr != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Server) Cleanup() {
	s.cleanup()
}

func (s *Server) cleanup() {
	if s.ownsScratch && s.scratchDir != "" {
		_ = os.RemoveAll(s.scratchDir)
	}
}

func (s *Server) IsWritable() bool {
	return s.isWritable()
}

func (s *Server) isWritable() bool {
	pol := s.policy.Load()
	if pol.acl != nil {
		return pol.acl.HasAnyWrite()
	}
	return s.effectiveWritable(pol)
}

func (s *Server) ACLRuleCount() int {
	return s.policy.Load().acl.Len()
}

func (s *Server) SetWritable(w bool) {
	s.setWritable(w)
}

func (s *Server) setWritable(w bool) {
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	old := s.policy.Load()
	if old.writable == w {
		return
	}
	s.policy.Store(&policySnapshot{
		gen:      old.gen + 1,
		writable: w,
		acl:      old.acl,
	})
}

func (s *Server) SetPolicy(w bool, acl *ACL) {
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	old := s.policy.Load()
	if old.writable == w && old.acl.Equal(acl) {
		return
	}
	s.policy.Store(&policySnapshot{
		gen:      old.gen + 1,
		writable: w,
		acl:      acl,
	})
}

func (s *Server) BeginDrain() {
	s.beginDrain()
}

func (s *Server) beginDrain() {
	s.draining.Store(true)
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	old := s.policy.Load()
	s.policy.Store(&policySnapshot{
		gen:      old.gen + 1,
		writable: false,
		acl:      nil,
	})
}

func (s *Server) authorizeRequest(r *http.Request, pol *policySnapshot, path string, mutation bool) (reqAuth, int) {
	if pol.acl == nil {
		w := s.effectiveWritable(pol)
		lvl := AccessRO
		if w {
			lvl = AccessRW
		}
		if mutation && !w {
			return reqAuth{pol: pol, access: AccessRO}, 405
		}
		auth := reqAuth{pol: pol, access: lvl, rootRW: w}
		if path != "/" {
			top, _ := splitDAVPath(path)
			p, err := s.poolByTop(top)
			if err != nil {
				return auth, httpStatusOf(err)
			}
			auth.pool, auth.poolTop = p, top
		}
		return auth, 0
	}

	ip, ok := remoteIP(r)
	if !ok {
		return reqAuth{pol: pol}, 403
	}
	if !pol.acl.MayAccessAny(ip) {
		return reqAuth{pol: pol, clientIP: ip, hasIP: true}, 403
	}

	if path == "/" {
		ids, err := s.rootDirIDs()
		if err != nil {
			if pol.acl.Eval(ip, "*") == AccessNone {
				return reqAuth{pol: pol, clientIP: ip, hasIP: true}, 403
			}
			return reqAuth{pol: pol, clientIP: ip, hasIP: true}, httpStatusOf(err)
		}
		canRead, canWrite := pol.acl.RootSummary(ip, ids)
		if !canRead {
			return reqAuth{pol: pol, clientIP: ip, hasIP: true}, 403
		}
		def := pol.acl.Eval(ip, "*")
		lvl := AccessRO
		if canWrite {
			lvl = AccessRW
		}
		if mutation && def != AccessRW {
			return reqAuth{pol: pol, clientIP: ip, hasIP: true, access: lvl}, 403
		}
		return reqAuth{pol: pol, clientIP: ip, hasIP: true, access: lvl, rootRW: def == AccessRW}, 0
	}

	top, _ := splitDAVPath(path)
	// A shared directory is checked under its pool id; its member ids are never matched.
	pl, perr := s.poolByTop(top)
	if perr != nil {
		if pol.acl.Eval(ip, "*") == AccessNone {
			return reqAuth{pol: pol, clientIP: ip, hasIP: true}, 403
		}
		return reqAuth{pol: pol, clientIP: ip, hasIP: true}, httpStatusOf(perr)
	}
	if pl != nil {
		lvl := pol.acl.Eval(ip, pl.ID)
		auth := reqAuth{pol: pol, clientIP: ip, hasIP: true, dirID: pl.ID, access: lvl, pool: pl, poolTop: top}
		if lvl == AccessNone || (mutation && lvl != AccessRW) {
			return auth, 403
		}
		return auth, 0
	}
	lst, err := s.core.Lookup("/"+top, false)
	if err != nil {
		st := httpStatusOf(err)
		if st != 404 {
			return reqAuth{pol: pol, clientIP: ip, hasIP: true}, st
		}
		// Non-existent top-level entry (e.g. Finder probing /.DS_Store):
		// reject blocked clients with 403, let mounted clients receive 404 downstream.
		ids, serr := s.rootDirIDs()
		if serr != nil {
			if pol.acl.Eval(ip, "*") == AccessNone {
				return reqAuth{pol: pol, clientIP: ip, hasIP: true}, 403
			}
			return reqAuth{pol: pol, clientIP: ip, hasIP: true}, httpStatusOf(serr)
		}
		canRead, canWrite := pol.acl.RootSummary(ip, ids)
		if !canRead {
			return reqAuth{pol: pol, clientIP: ip, hasIP: true}, 403
		}
		def := pol.acl.Eval(ip, "*")
		if mutation && def != AccessRW {
			return reqAuth{pol: pol, clientIP: ip, hasIP: true}, 403
		}
		lvl := AccessRO
		if canWrite {
			lvl = AccessRW
		}
		return reqAuth{pol: pol, clientIP: ip, hasIP: true, access: lvl}, 0
	}

	dirID := lst.Self.DirID
	lvl := pol.acl.Eval(ip, dirID)
	if lvl == AccessNone {
		return reqAuth{pol: pol, clientIP: ip, hasIP: true, dirID: dirID}, 403
	}
	if mutation && lvl != AccessRW {
		return reqAuth{pol: pol, clientIP: ip, hasIP: true, dirID: dirID, access: lvl}, 403
	}
	return reqAuth{pol: pol, clientIP: ip, hasIP: true, dirID: dirID, access: lvl}, 0
}

func (s *Server) reserveUpload(n uint64) bool {
	if n == 0 {
		return true
	}
	limit := s.MaxBytes()
	if n > limit {
		return false
	}
	for {
		cur := s.staged.Load()
		if uint64(cur) > limit || n > limit-uint64(cur) {
			return false
		}
		if s.staged.CompareAndSwap(cur, cur+int64(n)) {
			return true
		}
	}
}

func (s *Server) releaseUpload(n uint64) {
	if n > 0 {
		s.staged.Add(-int64(n))
	}
}

func (s *Server) acquireStaging(n uint64) (func(), int) {
	if n == 0 {
		return func() {}, 0
	}
	if s.budget != nil {
		if n > uint64(1<<62) {
			return nil, 503
		}
		return s.budget.AcquireStaging(int64(n))
	}
	if !s.reserveUpload(n) {
		return nil, 503
	}
	return func() { s.releaseUpload(n) }, 0
}

func (s *Server) createUploadFile() (string, *os.File, error) {
	id := s.uploadID.Add(1)
	name := filepath.Join(s.scratchDir, fmt.Sprintf("put-%016x", id))
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", nil, err
	}
	return name, f, nil
}

func isMutationMethod(m string) bool {
	switch m {
	case "PUT", "MKCOL", "DELETE", "MOVE", "COPY", "PROPPATCH", "LOCK", "UNLOCK":
		return true
	}
	return false
}

func isReadMethod(m string) bool {
	switch m {
	case "OPTIONS", "PROPFIND", "HEAD", "GET":
		return true
	}
	return false
}

func isXMLMethod(m string) bool {
	return m == "PROPFIND" || m == "PROPPATCH" || m == "LOCK"
}

func (s *Server) requestGuard(r *http.Request) int {
	if s.draining.Load() {
		return 503
	}
	if r.ProtoMajor != 1 || r.ProtoMinor != 1 {
		return 505
	}

	// Browser & Host security guards.
	if r.Host == "" {
		return 400
	}
	if _, hasOrigin := r.Header["Origin"]; hasOrigin {
		return 403
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" &&
		!strings.EqualFold(site, "none") && !strings.EqualFold(site, "same-origin") {
		return 403
	}
	if s.loopbackOnly && !isLoopbackHostHeader(r.Host) {
		return 421
	}
	if _, hasUpg := r.Header["Upgrade"]; hasUpg {
		return 400
	}
	if _, hasTrl := r.Header["Trailer"]; hasTrl {
		return 400
	}
	if enc := strings.TrimSpace(r.Header.Get("Content-Encoding")); enc != "" && !strings.EqualFold(enc, "identity") {
		return 415
	}
	if exp := strings.TrimSpace(r.Header.Get("Expect")); exp != "" && !strings.EqualFold(exp, "100-continue") {
		return 417
	}

	return 0
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	op := directOperation(r)
	if op != "" {
		w.Header().Set(directHeader, "1")
		w.Header().Set("Cache-Control", "no-store")
	}
	if st := s.requestGuard(r); st != 0 {
		if op != "" {
			directError(w, r, directStatus(st))
		} else {
			writeReject(w, st, s.isWritable())
		}
		return
	}
	if op != "" {
		s.serveDirect(w, r, op)
		return
	}

	m := r.Method
	pol := s.policy.Load()
	mutation := isMutationMethod(m)
	if !isReadMethod(m) && !mutation {
		writeReject(w, 405, s.isWritable())
		return
	}
	if mutation && pol.acl == nil && !s.effectiveWritable(pol) {
		writeReject(w, 405, false)
		return
	}

	// Decode raw request target (bypassing http.ServeMux path cleaning).
	rawTarget := r.RequestURI
	if rawTarget == "" {
		rawTarget = r.URL.RequestURI()
	}
	var path string
	var trailing bool
	if m == "OPTIONS" && rawTarget == "*" {
		path = "/"
	} else {
		var st int
		path, trailing, st = s.decodeURI(r.Host, rawTarget)
		if st != 0 {
			if st == 502 {
				st = 421
			}
			writeReject(w, st, s.isWritable())
			return
		}
	}

	// A COPY into another top-level directory only reads its source directory; the destination
	// is authorised for writing in handleCrossCopyMove.
	auth, authStatus := s.authorizeRequest(r, pol, path, mutation && !s.copiesAcrossTopLevel(r, path))
	if authStatus != 0 {
		writeReject(w, authStatus, auth.access == AccessRW)
		return
	}
	writable := auth.access == AccessRW
	if auth.pool != nil {
		// Pending journal steps of the shared directory whose store has come back are replayed
		// before anything of it is served (plan §3.3). Without pending steps this costs nothing.
		s.poolEngine().BeforeRequest(r.Context(), auth.pool.ID)
		// A replayed step may have brought a member back from the bin: serve from the registry
		// as it is now.
		if cur := s.poolCurrent(&auth); cur != nil {
			auth.pool = cur
		}
	}

	// Validate framing before reading any body (so Expect: 100-continue is refused cleanly).
	chunked := len(r.TransferEncoding) > 0
	if chunked {
		if len(r.TransferEncoding) != 1 || !strings.EqualFold(r.TransferEncoding[0], "chunked") {
			writeReject(w, 501, writable)
			return
		}
		if !isXMLMethod(m) && m != "PUT" {
			writeReject(w, 400, writable)
			return
		}
	}
	if r.ContentLength > 0 && !isXMLMethod(m) && m != "PUT" {
		writeReject(w, 400, writable)
		return
	}
	if m == "PUT" {
		if _, hasCR := r.Header["Content-Range"]; hasCR {
			writeReject(w, 400, writable)
			return
		}
		if r.ContentLength < 0 && !chunked {
			writeReject(w, 411, writable)
			return
		}
		if r.ContentLength > 0 && uint64(r.ContentLength) > s.MaxBytes() {
			writeReject(w, 413, writable)
			return
		}
		if trailing {
			writeReject(w, 409, writable)
			return
		}
	} else if isXMLMethod(m) {
		if r.ContentLength > xmlBodyCap {
			writeReject(w, 413, writable)
			return
		}
	}

	// Validate top-level immutability & Destination early (before reading body / 100-continue).
	var dstPath string
	var dstTrailing bool
	if m == "PUT" || m == "MKCOL" || m == "DELETE" || m == "MOVE" || m == "COPY" {
		_, rel := splitDAVPath(path)
		if rel == "" {
			writeReject(w, 403, writable)
			return
		}
	}
	if m == "MOVE" || m == "COPY" {
		var st int
		dstPath, dstTrailing, st = s.decodeURI(r.Host, r.Header.Get("Destination"))
		if st != 0 {
			writeReject(w, st, writable)
			return
		}
		srcTop, _ := splitDAVPath(path)
		dstTop, dstRel := splitDAVPath(dstPath)
		if dstRel == "" {
			writeReject(w, 403, writable)
			return
		}
		if dstTop != srcTop {
			// Another top-level directory: copy, verify, then (for MOVE) delete the source.
			s.handleCrossCopyMove(w, r, path, trailing, dstPath, dstTrailing, &auth)
			return
		}
	}

	// Read-only methods (fully concurrent; never acquire writeMu).
	if !mutation {
		if _, hasIf := r.Header["If"]; hasIf {
			if st := s.meta.CheckLocks(r, poolAwareLookup{s, &auth}, path, "", auth.allowReadDir); st != 0 {
				writeStatus(w, st)
				return
			}
		}
		switch m {
		case "OPTIONS":
			if writable {
				w.Header()["DAV"] = []string{"1, 2"}
				w.Header().Set("Allow", allowRW)
			} else {
				w.Header()["DAV"] = []string{"1"}
				w.Header().Set("Allow", allowRO)
			}
			writeStatus(w, 200)
			return
		case "PROPFIND":
			if r.Header.Get("Expect") != "" && hasHTTPConditions(r.Header) {
				if st := s.checkWriteHTTPPreconditions(r, path, trailing, "", false, &auth); st != 0 {
					writeReject(w, st, writable)
					return
				}
			}
			body, st := readBoundedXML(w, r)
			if st != 0 {
				writeReject(w, st, writable)
				return
			}
			s.handlePropfind(w, r, body, path, trailing, &auth)
			return
		case "HEAD", "GET":
			s.handleRead(w, r, path, trailing, m == "HEAD", &auth)
			return
		}
	}

	// Mutation preflight BEFORE reading body (blocks Expect: 100-continue on invalid requests).
	if st := s.preflightMutation(r, m, path, trailing, dstPath, dstTrailing, &auth); st != 0 {
		writeReject(w, st, writable)
		return
	}

	// Receive body outside writeMu so slow uploads never block other requests.
	switch m {
	case "PUT":
		s.handlePut(w, r, path, &auth)
		return
	case "PROPPATCH", "LOCK":
		body, st := readBoundedXML(w, r)
		if st != 0 {
			writeReject(w, st, writable)
			return
		}
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		defer s.lockData(&auth)() // a shared directory's own mutex (or dataMu), inside writeMu
		if st := s.checkWriteUnderLock(r, path, trailing, "", false, &auth); st != 0 {
			if st == 405 {
				writeReject(w, 405, s.isWritable())
			} else {
				writeStatus(w, st)
			}
			return
		}
		if st := s.verifyPathWriteLocked(path, &auth); st != 0 {
			writeStatus(w, st)
			return
		}
		lookup := poolAwareLookup{s, &auth}
		if m == "PROPPATCH" {
			s.meta.HandleProppatch(w, r, body, lookup, path, func(it *Item, mtimeNS int64) error {
				return s.setItemMtimeLocked(it, mtimeNS, &auth)
			})
		} else {
			s.meta.HandleLock(w, r, body, lookup, path, func(p string) int {
				return s.touchEmptyLocked(p, &auth)
			}, auth.allowReadDir)
		}
		return
	default:
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
		defer s.lockData(&auth)() // a shared directory's own mutex (or dataMu), inside writeMu
		if st := s.checkWriteUnderLock(r, path, trailing, dstPath, dstTrailing, &auth); st != 0 {
			if st == 405 {
				writeReject(w, 405, s.isWritable())
			} else {
				writeStatus(w, st)
			}
			return
		}
		switch m {
		case "UNLOCK":
			if st := s.verifyPathWriteLocked(path, &auth); st != 0 {
				writeStatus(w, st)
				return
			}
			s.meta.HandleUnlock(w, r, path)
		case "MKCOL":
			writeMutationStatus(w, s.mutateMkcolLocked(r, path, &auth), &auth)
		case "DELETE":
			writeMutationStatus(w, s.mutateDeleteLocked(r, path, &auth), &auth)
		case "MOVE":
			writeMutationStatus(w, s.mutateCopyMoveLocked(r, path, dstPath, true, &auth), &auth)
		case "COPY":
			writeMutationStatus(w, s.mutateCopyMoveLocked(r, path, dstPath, false, &auth), &auth)
		}
	}
}

func readBoundedXML(w http.ResponseWriter, r *http.Request) ([]byte, int) {
	if r.Body == nil || (r.ContentLength == 0 && len(r.TransferEncoding) == 0) {
		return nil, 0
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(xmlReadLimit))
	defer func() { _ = rc.SetReadDeadline(time.Time{}) }()

	data, err := io.ReadAll(io.LimitReader(r.Body, xmlBodyCap+1))
	if err != nil {
		if os.IsTimeout(err) {
			return nil, 408
		}
		return nil, 400
	}
	if len(data) > xmlBodyCap {
		return nil, 413
	}
	return data, 0
}

func (s *Server) preflightMutation(r *http.Request, method, path string, trailing bool, dst string, dstTrailing bool, auth *reqAuth) int {
	if method == "PUT" || method == "MKCOL" {
		if raw := r.Header.Get("X-OC-Mtime"); raw != "" {
			if _, ok := parseMtime(raw, true); !ok {
				return 400
			}
		} else if _, has := r.Header["X-Oc-Mtime"]; has {
			// Empty X-OC-Mtime header explicitly present -> 400
			return 400
		}
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.checkWriteUnderLock(r, path, trailing, dst, dstTrailing, auth)
}

func (s *Server) checkWriteHTTPPreconditions(r *http.Request, path string, trailing bool, dst string, dstTrailing bool, auth *reqAuth) int {
	if !trailing && !dstTrailing && !hasHTTPConditions(r.Header) {
		return 0
	}
	lst, err := s.lookup(path, false, auth)
	if err != nil {
		st := httpStatusOf(err)
		if st != 404 {
			return st
		}
		if trailing && r.Method == "LOCK" {
			return 404
		}
		return evalHTTPConditions(r.Header, nil, false)
	}
	if trailing && !lst.Self.Collection {
		return 404
	}
	if dstTrailing && !lst.Self.Collection {
		return 409
	}
	if st := evalHTTPConditions(r.Header, &lst.Self, false); st != 0 {
		return st
	}
	if dstTrailing && dst != "" {
		dlst, derr := s.lookup(dst, false, auth)
		if derr != nil {
			if st := httpStatusOf(derr); st != 404 {
				return st
			}
		} else if !dlst.Self.Collection {
			return 409
		}
	}
	return 0
}

func (s *Server) policyChangedStatus() int {
	if s.draining.Load() {
		return 503
	}
	cur := s.policy.Load()
	if cur.acl != nil {
		return 403
	}
	return 405
}

func (s *Server) verifyPathWriteLocked(path string, auth *reqAuth) int {
	if auth.pol.acl == nil {
		return 0
	}
	if path == "/" {
		if !auth.rootRW {
			return 403
		}
		return 0
	}
	if auth.pool != nil {
		// A shared directory is checked under its pool id; member ids are never matched.
		if !auth.allowWriteDir(auth.pool.ID) {
			return 403
		}
		return 0
	}
	top, _ := splitDAVPath(path)
	lst, err := s.core.Lookup("/"+top, false)
	if err != nil {
		if st := httpStatusOf(err); st == 404 {
			if !auth.rootRW {
				return 403
			}
			return 0
		} else {
			return st
		}
	}
	if !auth.allowWriteDir(lst.Self.DirID) {
		return 403
	}
	return 0
}

func (s *Server) checkWriteUnderLock(r *http.Request, path string, trailing bool, dst string, dstTrailing bool, auth *reqAuth) int {
	if s.draining.Load() {
		return 503
	}
	if s.policy.Load().gen != auth.pol.gen {
		return s.policyChangedStatus()
	}
	if auth.pol.acl == nil && !s.effectiveWritable(auth.pol) {
		return 405
	}
	if auth.pol.acl != nil && auth.access != AccessRW {
		return 403
	}
	if st := s.checkWriteHTTPPreconditions(r, path, trailing, dst, dstTrailing, auth); st != 0 {
		return st
	}
	if st := s.meta.CheckLocks(r, poolAwareLookup{s, auth}, path, dst, auth.allowReadDir); st != 0 {
		return st
	}
	if s.policy.Load().gen != auth.pol.gen {
		return s.policyChangedStatus()
	}
	return 0
}

// ---------------- Streaming GET / HEAD ----------------

func (s *Server) handleRead(w http.ResponseWriter, r *http.Request, path string, trailing bool, head bool, auth *reqAuth) {
	if auth.pool != nil {
		s.handlePoolRead(w, r, path, trailing, head, auth)
		return
	}
	opened, err := s.core.OpenFile(path, !head)
	if err != nil {
		writeStatus(w, httpStatusOf(err))
		return
	}
	defer opened.CloseFDs()

	if path != "/" && !auth.allowReadDir(opened.Item.DirID) {
		writeStatus(w, 403)
		return
	}
	s.serveOpened(w, r, opened, trailing, head)
}

// serveOpened answers GET or HEAD from an opened item: conditions, a single byte range and the
// verified stream. Plain directories and pool members share it.
func (s *Server) serveOpened(w http.ResponseWriter, r *http.Request, opened *OpenedFile, trailing bool, head bool) {
	it := &opened.Item
	if trailing && !it.Collection {
		writeStatus(w, 404)
		return
	}
	if it.Collection {
		writeStatus(w, 403)
		return
	}

	tag := itemETag(it)
	lastMod := ""
	if it.HasMtime {
		lastMod = formatHTTPDate(it.MtimeSec)
	}
	w.Header().Set("Accept-Ranges", "bytes")
	if tag != "" {
		w.Header().Set("ETag", tag)
	}
	if lastMod != "" {
		w.Header().Set("Last-Modified", lastMod)
	}

	status := evalHTTPConditions(r.Header, it, true)
	if status == 0 {
		status = 200
	}

	start := uint64(0)
	length := it.Size
	if status == 200 && !head {
		if rng := r.Header.Get("Range"); rng != "" {
			ir := strings.TrimSpace(r.Header.Get("If-Range"))
			if ir == "" || (tag != "" && ir == tag) {
				rs, rl, code := parseByteRange(rng, it.Size)
				if code == 206 {
					status = 206
					start = rs
					length = rl
					w.Header().Set("Content-Range", formatContentRange(start, length, it.Size))
				} else if code == 416 {
					status = 416
					w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", it.Size))
				}
			}
		}
	}

	if status == 304 {
		w.WriteHeader(304)
		return
	}
	if status >= 400 {
		writeStatus(w, status)
		return
	}
	w.Header().Set("Content-Type", contentTypeForName(it.Name))
	w.Header().Set("Content-Length", strconv.FormatUint(length, 10))
	if head {
		w.WriteHeader(status)
		return
	}
	if length > s.MaxBytes() {
		w.Header().Del("Content-Type")
		w.Header().Del("Content-Range")
		writeStatus(w, 413)
		return
	}

	// Small full GETs (< 1 MiB) and small Range GETs (<= 2 MiB) verify into memory before
	// writing HTTP headers so a corrupt .tree leaf mid-stream transparently falls back to
	// whole-file verification and repairs the sidecar.
	if length <= davBufferedRangeMax && (status == 206 || length < davStreamMinSize) {
		data, err := s.core.ReadVerifiedSlice(opened, start, length)
		if err != nil {
			w.Header().Del("Content-Type")
			w.Header().Del("Content-Range")
			writeStatus(w, httpStatusOf(err))
			return
		}
		w.WriteHeader(status)
		if len(data) > 0 {
			rc := http.NewResponseController(w)
			_ = rc.SetWriteDeadline(time.Now().Add(writeIdleLimit))
			_, _ = w.Write(data)
			_ = rc.SetWriteDeadline(time.Time{})
		}
		return
	}

	// Bounded concurrent producer cap (16) for full streaming GETs >= 1 MiB.
	if status == 200 && length >= davStreamMinSize {
		select {
		case s.streamSlots <- struct{}{}:
			defer func() { <-s.streamSlots }()
		default:
			w.Header().Del("Content-Type")
			w.Header().Del("Content-Range")
			writeStatus(w, 503)
			return
		}
	}

	stream, err := s.core.OpenVerifiedStream(opened, start, length)
	if err != nil {
		w.Header().Del("Content-Type")
		w.Header().Del("Content-Range")
		writeStatus(w, httpStatusOf(err))
		return
	}
	defer stream.Close()

	rc := http.NewResponseController(w)
	w.WriteHeader(status)

	buf := make([]byte, 256*1024)
	var sent uint64
	for sent < length {
		n, rerr := stream.Read(buf)
		if n > 0 {
			_ = rc.SetWriteDeadline(time.Now().Add(writeIdleLimit))
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			sent += uint64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			// Verification or I/O failed mid-stream: abort cleanly without sending corrupt bytes.
			panic(http.ErrAbortHandler)
		}
	}
	_ = rc.SetWriteDeadline(time.Time{})
}

// ---------------- Streaming PUT ----------------

type stagedUpload struct {
	path, sha string
	size      uint64
	releases  []func()
}

func (s *Server) discardUpload(u *stagedUpload) {
	if u.path != "" {
		_ = os.Remove(u.path)
	}
	for i := len(u.releases) - 1; i >= 0; i-- {
		u.releases[i]()
	}
	u.releases = nil
}

// Both protocols reserve scratch through publication, but never hold writeMu
// while receiving the body. The caller always defers discardUpload.
func (s *Server) receiveUpload(w http.ResponseWriter, r *http.Request, gen uint64, u *stagedUpload) (int, bool) {
	knownLen := r.ContentLength >= 0
	if knownLen && r.ContentLength > 0 {
		rel, st := s.acquireStaging(uint64(r.ContentLength))
		if st != 0 {
			return st, true
		}
		u.releases = append(u.releases, rel)
	}

	path, f, err := s.createUploadFile()
	if err != nil {
		return 507, true
	}
	u.path = path
	defer func() {
		if f != nil {
			_ = f.Close()
		}
	}()

	// Stream HTTP body to temp file while computing SHA-256 in a single pass.
	// Note: first Read triggers Go net/http's automatic "100 Continue" if Expect was set.
	hasher := sha256.New()
	buf := make([]byte, 64*1024)
	rc := http.NewResponseController(w)
	var total uint64

	if r.Body != nil {
		for {
			if s.draining.Load() {
				return 503, s.isWritable()
			}
			if s.policy.Load().gen != gen {
				return s.policyChangedStatus(), s.isWritable()
			}
			_ = rc.SetReadDeadline(time.Now().Add(readIdleLimit))
			n, rerr := r.Body.Read(buf)
			if n > 0 {
				if total+uint64(n) > s.MaxBytes() {
					return 413, true
				}
				if !knownLen {
					rel, st := s.acquireStaging(uint64(n))
					if st != 0 {
						return st, true
					}
					u.releases = append(u.releases, rel)
				}
				chunk := buf[:n]
				_, _ = hasher.Write(chunk)
				if _, werr := f.Write(chunk); werr != nil {
					return 507, true
				}
				total += uint64(n)
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				if os.IsTimeout(rerr) {
					return 408, true
				}
				return 400, true
			}
		}
	}
	_ = rc.SetReadDeadline(time.Time{})

	if err := f.Close(); err != nil {
		f = nil
		return 507, true
	}
	f = nil
	u.sha = hex.EncodeToString(hasher.Sum(nil))
	u.size = total
	return 0, true
}

func (s *Server) handlePut(w http.ResponseWriter, r *http.Request, path string, auth *reqAuth) {
	gen := auth.pol.gen
	var mtimeNS *int64
	if raw := r.Header.Get("X-OC-Mtime"); raw != "" {
		ns, ok := parseMtime(raw, true)
		if !ok {
			writeReject(w, 400, true)
			return
		}
		mtimeNS = &ns
	} else if _, has := r.Header["X-Oc-Mtime"]; has {
		writeReject(w, 400, true)
		return
	}

	// A custom client may name the placement group of an upload into a shared directory.
	if st := s.poolPutGroup(r, auth); st != 0 {
		rejectMutation(w, st, auth)
		return
	}

	// A shared directory can refuse an upload before its body is sent: the path lives on a disk
	// that is away, something is in the way, or no disk has room. The check is repeated under
	// the locks before the commit.
	if st := s.poolPutPrecheck(r, path, auth); st != 0 {
		rejectMutation(w, st, auth)
		return
	}

	var u stagedUpload
	defer s.discardUpload(&u)
	if st, writable := s.receiveUpload(w, r, gen, &u); st != 0 {
		writeReject(w, st, writable)
		return
	}
	uploadPath, total, expectedSHA := u.path, u.size, u.sha

	// Commit under writeMu (and, for a shared directory, its own mutex inside it).
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	defer s.lockData(auth)()

	if s.draining.Load() {
		writeReject(w, 503, s.isWritable())
		return
	}
	if s.policy.Load().gen != gen {
		writeReject(w, s.policyChangedStatus(), s.isWritable())
		return
	}
	if st := s.checkWriteUnderLock(r, path, false, "", false, auth); st != 0 {
		writeStatus(w, st)
		return
	}

	_, rel := splitDAVPath(path)
	if rel == "" {
		writeStatus(w, 403)
		return
	}
	if auth.pool != nil {
		writeMutationStatus(w, s.poolPutLocked(path, auth, uploadPath, total, expectedSHA, mtimeNS), auth)
		return
	}

	var before *Item
	if lst, err := s.core.Lookup(path, false); err == nil {
		it := lst.Self
		before = &it
		if before.Collection {
			w.Header().Set("Allow", allowRW)
			writeStatus(w, 405)
			return
		}
	} else if st := httpStatusOf(err); st != 404 {
		writeStatus(w, st)
		return
	}

	parentPath, ok := parentDAVPath(path)
	if !ok {
		writeStatus(w, 409)
		return
	}
	parentLst, err := s.core.Lookup(parentPath, false)
	if err != nil {
		st := httpStatusOf(err)
		if st == 404 {
			st = 409
		}
		writeStatus(w, st)
		return
	}
	if !parentLst.Self.Collection {
		writeStatus(w, 409)
		return
	}
	if !auth.allowWriteDir(parentLst.Self.DirID) {
		writeStatus(w, 403)
		return
	}
	if before != nil && before.DirID != parentLst.Self.DirID {
		writeStatus(w, 409)
		return
	}

	res, err := s.core.Put(parentLst.Self.DirID, rel, uploadPath, before == nil, mtimeNS)
	if err != nil {
		writeStatus(w, httpStatusOf(err))
		return
	}
	if res.SHA256 != expectedSHA || res.Size < 0 || uint64(res.Size) != total {
		writeStatus(w, 500)
		return
	}

	if before != nil {
		writeStatus(w, 204)
	} else {
		writeStatus(w, 201)
	}
}

// ---------------- MKCOL / DELETE / MOVE / COPY / touchEmpty ----------------

func (s *Server) touchEmptyLocked(path string, auth *reqAuth) int {
	_, rel := splitDAVPath(path)
	if rel == "" {
		return 403
	}
	if auth.pool != nil {
		return s.poolTouchEmptyLocked(path, auth)
	}
	parentPath, ok := parentDAVPath(path)
	if !ok {
		return 409
	}
	parentLst, err := s.core.Lookup(parentPath, false)
	if err != nil {
		if st := httpStatusOf(err); st == 404 {
			return 409
		} else {
			return st
		}
	}
	if !parentLst.Self.Collection {
		return 409
	}
	if !auth.allowWriteDir(parentLst.Self.DirID) {
		return 403
	}
	emptyPath, f, err := s.createUploadFile()
	if err != nil {
		return 507
	}
	_ = f.Close()
	defer func() { _ = os.Remove(emptyPath) }()

	_, err = s.core.Put(parentLst.Self.DirID, rel, emptyPath, true, nil)
	if err != nil {
		if st := httpStatusOf(err); st == 412 {
			// Created concurrently.
			if _, lerr := s.core.Lookup(path, false); lerr == nil {
				return 0
			}
		}
		return httpStatusOf(err)
	}
	return 0
}

func (s *Server) mutateMkcolLocked(r *http.Request, path string, auth *reqAuth) int {
	if r.ContentLength > 0 || len(r.TransferEncoding) > 0 {
		return 415
	}
	var mtimeNS *int64
	if raw := r.Header.Get("X-OC-Mtime"); raw != "" {
		ns, ok := parseMtime(raw, true)
		if !ok {
			return 400
		}
		mtimeNS = &ns
	} else if _, has := r.Header["X-Oc-Mtime"]; has {
		return 400
	}

	_, rel := splitDAVPath(path)
	if rel == "" {
		return 403
	}
	if auth.pool != nil {
		return s.poolMkcolLocked(path, auth, mtimeNS)
	}
	if _, err := s.core.Lookup(path, false); err == nil {
		return 405
	} else if st := httpStatusOf(err); st != 404 {
		return st
	}
	parentPath, ok := parentDAVPath(path)
	if !ok {
		return 409
	}
	parentLst, err := s.core.Lookup(parentPath, false)
	if err != nil {
		if st := httpStatusOf(err); st == 404 {
			return 409
		} else {
			return st
		}
	}
	if !parentLst.Self.Collection {
		return 409
	}
	if !auth.allowWriteDir(parentLst.Self.DirID) {
		return 403
	}
	if err := s.core.FolderCreate(parentLst.Self.DirID, rel, mtimeNS); err != nil {
		st := httpStatusOf(err)
		if st == 409 {
			if _, lerr := s.core.Lookup(path, false); lerr == nil {
				return 405
			}
		}
		return st
	}
	return 201
}

func (s *Server) mutateDeleteLocked(r *http.Request, path string, auth *reqAuth) int {
	_, rel := splitDAVPath(path)
	if rel == "" {
		return 403
	}
	if auth.pool != nil {
		return s.poolDeleteLocked(r, path, auth)
	}
	lst, err := s.core.Lookup(path, false)
	if err != nil {
		return httpStatusOf(err)
	}
	if !auth.allowWriteDir(lst.Self.DirID) {
		return 403
	}
	if d := strings.TrimSpace(r.Header.Get("Depth")); d != "" && !strings.EqualFold(d, "infinity") {
		if lst.Self.Collection || d != "0" {
			return 400
		}
	}
	if _, err := s.core.Delete(lst.Self.DirID, rel, lst.Self.Collection); err != nil {
		return httpStatusOf(err)
	}
	s.meta.AfterMutation("DELETE", path, "", false)
	return 204
}

func (s *Server) copyFileLocked(src *Item, dstRel string, dstExisted bool) int {
	if src.Size > s.MaxBytes() {
		return 413
	}
	need := src.Size
	if s.budget != nil {
		// Staging a COPY holds source and destination bytes concurrently against --max-temp-bytes.
		if src.Size > (^uint64(0))/2 {
			return 503
		}
		need = 2 * src.Size
	}
	rel, st := s.acquireStaging(need)
	if st != 0 {
		return st
	}
	defer rel()
	stream, err := s.core.OpenStream(src, 0, src.Size)
	if err != nil {
		return httpStatusOf(err)
	}
	defer stream.Close()

	tmpPath, st := s.stageCopy(stream, src.Size, src.SHA256)
	if st != 0 {
		return st
	}
	defer func() { _ = os.Remove(tmpPath) }()
	res, err := s.core.Put(src.DirID, dstRel, tmpPath, !dstExisted, nil)
	if err != nil {
		return httpStatusOf(err)
	}
	if res.SHA256 != src.SHA256 || uint64(res.Size) != src.Size {
		return 500
	}
	return 0
}

// stageCopy reads a verified stream of size bytes into a scratch file and checks its digest. The
// caller removes the file. Plain directories and shared directories stage a COPY the same way.
func (s *Server) stageCopy(stream io.Reader, size uint64, sha string) (string, int) {
	tmpPath, f, err := s.createUploadFile()
	if err != nil {
		return "", 507
	}
	hasher := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, hasher), stream)
	closeErr := f.Close()
	st := 0
	switch {
	case err != nil || uint64(n) != size:
		st = 500
	case closeErr != nil:
		st = 507
	case hex.EncodeToString(hasher.Sum(nil)) != sha:
		st = 500
	}
	if st != 0 {
		_ = os.Remove(tmpPath)
		return "", st
	}
	return tmpPath, 0
}

type copyNode struct {
	item  Item
	depth int
}

func (s *Server) collectTreeLocked(srcRoot string, source *Item, descend bool) ([]copyNode, int) {
	nodes := []copyNode{{item: *source, depth: 0}}
	var totalBytes uint64
	if !source.Collection {
		totalBytes = source.Size
	}
	for i := 0; descend && i < len(nodes); i++ {
		cur := nodes[i]
		if !cur.item.Collection {
			continue
		}
		if cur.depth >= maxTreeDepth {
			return nil, 507
		}
		lst, err := s.core.Lookup(cur.item.Path, true)
		if err != nil {
			return nil, httpStatusOf(err)
		}
		if !lst.Self.Collection || lst.Self.DirID != source.DirID {
			return nil, 412
		}
		for _, ch := range lst.Children {
			if len(nodes) >= maxCopyNodes {
				return nil, 507
			}
			if !ch.Collection {
				limit := s.MaxBytes()
				if ch.Size > limit || totalBytes > limit-ch.Size {
					return nil, 413
				}
				totalBytes += ch.Size
			}
			nodes = append(nodes, copyNode{item: ch, depth: cur.depth + 1})
		}
	}
	return nodes, 0
}

func (s *Server) publishLocked(dirID, fromRel, dstRel string, before *Item, needsBin bool) int {
	var trashID string
	if needsBin && before != nil {
		var err error
		trashID, err = s.core.Delete(before.DirID, dstRel, before.Collection)
		if err != nil {
			return httpStatusOf(err)
		}
	}
	if err := s.core.Move(dirID, fromRel, dstRel); err != nil {
		if trashID != "" {
			_ = s.core.TrashRestore(trashID, dstRel)
		}
		return httpStatusOf(err)
	}
	return 0
}

func (s *Server) mutateCopyMoveLocked(r *http.Request, src, dst string, isMove bool, auth *reqAuth) int {
	depthHdr := strings.TrimSpace(r.Header.Get("Depth"))
	depthZero := depthHdr == "0"
	if depthHdr != "" && !depthZero && !strings.EqualFold(depthHdr, "infinity") {
		return 400
	}
	owHdr := strings.TrimSpace(r.Header.Get("Overwrite"))
	if owHdr != "" && owHdr != "T" && owHdr != "F" {
		return 400
	}
	overwriteFalse := owHdr == "F"

	if pathWithin(dst, src) || pathWithin(src, dst) {
		return 403
	}
	if auth.pool != nil {
		return s.poolCopyMoveLocked(r, src, dst, isMove, depthZero, overwriteFalse, auth)
	}

	srcLst, err := s.core.Lookup(src, false)
	if err != nil {
		return httpStatusOf(err)
	}
	source := &srcLst.Self
	if !auth.allowWriteDir(source.DirID) {
		return 403
	}
	if isMove && source.Collection && depthZero {
		return 400
	}

	dstParent, ok := parentDAVPath(dst)
	if !ok {
		return 409
	}
	pLst, err := s.core.Lookup(dstParent, false)
	if err != nil {
		if st := httpStatusOf(err); st == 404 {
			return 409
		} else {
			return st
		}
	}
	if !pLst.Self.Collection || pLst.Self.DirID != source.DirID {
		return 409
	}

	var before *Item
	if tLst, err := s.core.Lookup(dst, false); err == nil {
		it := tLst.Self
		before = &it
		if before.DirID != source.DirID {
			return 409
		}
		if overwriteFalse {
			return 412
		}
	} else if st := httpStatusOf(err); st != 404 {
		return st
	}

	_, srcRel := splitDAVPath(src)
	_, dstRel := splitDAVPath(dst)

	var rc int
	if isMove {
		needsBin := before != nil && (before.Collection || source.Collection)
		rc = s.publishLocked(source.DirID, srcRel, dstRel, before, needsBin)
	} else if !source.Collection && (before == nil || !before.Collection) {
		rc = s.copyFileLocked(source, dstRel, before != nil)
	} else {
		// Staged collection (or collection-overwriting) COPY: build tree under a hidden
		// staging root, then atomically move into place.
		var rb [16]byte
		if _, err := rand.Read(rb[:]); err != nil {
			return 500
		}
		stageRel := stagePrefix + hex.EncodeToString(rb[:])
		nodes, st := s.collectTreeLocked(src, source, !depthZero)
		if st != 0 {
			return st
		}
		ownsStage := false
		for i, n := range nodes {
			tail := n.item.Path[len(src):]
			relTarget := stageRel + tail
			if n.item.Collection {
				if err := s.core.FolderCreate(source.DirID, relTarget, nil); err != nil {
					rc = httpStatusOf(err)
					break
				}
				if i == 0 {
					ownsStage = true
				}
			} else {
				rc = s.copyFileLocked(&n.item, relTarget, false)
				if rc != 0 {
					break
				}
				if i == 0 {
					ownsStage = true
				}
			}
		}
		if rc == 0 {
			rc = s.publishLocked(source.DirID, stageRel, dstRel, before, before != nil)
		}
		if rc != 0 && ownsStage {
			_, _ = s.core.Delete(source.DirID, stageRel, source.Collection)
		}
	}

	if rc != 0 {
		return rc
	}
	s.meta.AfterMutation(r.Method, src, dst, !isMove && depthZero)
	if before != nil {
		return 204
	}
	return 201
}

// Sanity check that errors package is used for future extensions.
var _ = errors.New
