package dav

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	"okdisk/pool"
)

// MOVE and COPY across top-level directories over WebDAV ("server-side promote",
// linux/SHARED-MODE-PLAN.md, Phase 6): from a shared directory to a plain replicated one (the
// promote of picks), and the other three combinations (plain to shared through placement,
// shared to shared, plain to plain). Before, every such request answered 409.
//
// The rules are those of pool.Transfer (linux/pool/promote.go): every file is copied, read
// back, and only then deleted at the source; a destination that already holds the same bytes
// counts as transferred; a folder merges into a folder that is there; nothing at the
// destination is removed. This file adds what is WebDAV's own:
//
//   - access: read on the source directory, write on the destination directory, and write on
//     the source for a MOVE. A shared directory is checked under its pool id;
//   - locking: writeMu, then the mutexes of the shared directories involved in a fixed order;
//   - the Overwrite and Depth headers, If / lock tokens, and the status codes.
//
// With the standalone okdisk-dav, which has no shared directories, the transfer between two
// plain directories works the same way.

// transferHrefLimit bounds the entries of the 207 body of a folder transfer that did not
// complete.
const transferHrefLimit = 500

// ReadVerified streams the whole file at rel of the directory dirID through the verified read
// into w, and checks that the bytes it wrote are the ones the catalog row names (sha256 and
// size). It returns that row. The directory must be proven (503 otherwise); nothing is served
// from an unproven one.
func (c *Core) ReadVerified(dirID, rel string, w io.Writer) (Item, error) {
	opened, err := c.OpenFileIn(dirID, rel, "/"+rel, true)
	if err != nil {
		return Item{}, err
	}
	defer opened.CloseFDs()
	it := opened.Item
	if it.Collection || !isHexLen(it.SHA256, 64) {
		return Item{}, httpErr(409, "not a readable file")
	}
	stream, err := c.OpenVerifiedStream(opened, 0, it.Size)
	if err != nil {
		return Item{}, err
	}
	defer stream.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, h), stream)
	if err != nil {
		return Item{}, httpErr(500, "verified read failed")
	}
	if uint64(n) != it.Size || hex.EncodeToString(h.Sum(nil)) != it.SHA256 {
		return Item{}, httpErr(500, "the file does not read back as its catalog row")
	}
	return it, nil
}

// MtimeNS returns the modification time of an item in nanoseconds for Core.Put, or nil when the
// item has none.
func (it *Item) MtimeNS() *int64 {
	if !it.HasMtime || it.MtimeSec < 0 || it.MtimeSec >= 1<<32 {
		return nil
	}
	ns := it.MtimeSec * 1_000_000_000
	return &ns
}

// transferIO is pool.TransferIO over the in-process bridge: what a transfer reads and commits
// per core directory.
type transferIO struct{ s *Server }

func (t transferIO) Probe(ctx context.Context, req pool.ProbeRequest) (pool.Facts, error) {
	return t.s.core.PoolProbe(req.MemberIDs, req.Args)
}

func (t transferIO) ListFacts(ctx context.Context, dirIDs []string, folder string) (pool.ListFacts, error) {
	return t.s.core.PoolListFacts(dirIDs, folder)
}

func (t transferIO) CopyFile(ctx context.Context, src, dst pool.FileRef, want pool.FileMeta, createOnly bool) (pool.FileMeta, error) {
	s := t.s
	if want.Size < 0 || uint64(want.Size) > s.maxBytes {
		return pool.FileMeta{}, &pool.PlaceError{Kind: pool.ErrTooLarge, Path: src.Path,
			Detail: "the file is larger than the share's transfer limit"}
	}
	tmpPath, f, err := s.createUploadFile()
	if err != nil {
		return pool.FileMeta{}, httpErr(507, "could not stage the copy")
	}
	defer func() { _ = os.Remove(tmpPath) }()
	it, err := s.core.ReadVerified(src.DirID, src.Path, f)
	closeErr := f.Close()
	switch {
	case err != nil:
		return pool.FileMeta{}, err
	case closeErr != nil:
		return pool.FileMeta{}, httpErr(507, "could not stage the copy")
	case it.SHA256 != want.SHA256 || it.Size != uint64(want.Size):
		return pool.FileMeta{}, httpErr(409, "the source changed")
	}
	res, err := s.core.Put(dst.DirID, dst.Path, tmpPath, createOnly, it.MtimeNS())
	if err != nil {
		return pool.FileMeta{}, err
	}
	return pool.FileMeta{Size: res.Size, SHA256: res.SHA256, Generation: res.Generation}, nil
}

func (t transferIO) VerifyFile(ctx context.Context, ref pool.FileRef) (pool.FileMeta, error) {
	it, err := t.s.core.ReadVerified(ref.DirID, ref.Path, io.Discard)
	if err != nil {
		return pool.FileMeta{}, err
	}
	return pool.FileMeta{Size: int64(it.Size), SHA256: it.SHA256}, nil
}

func (t transferIO) DeleteFile(ctx context.Context, dirID, path string) (string, error) {
	return t.s.core.Delete(dirID, path, false)
}

func (t transferIO) CreateFolder(ctx context.Context, dirID, path string) error {
	return t.s.core.FolderCreate(dirID, path, nil)
}

func (t transferIO) RemoveEmptyFolder(ctx context.Context, dirID, path string) (string, error) {
	return t.s.core.Rmdir(dirID, path)
}

// SetTransferHook sets a hook that is called around the steps of every file of a transfer
// between top-level directories (pool.Transfer.Hook). It exists for crash tests; nil removes it.
func (s *Server) SetTransferHook(hook func(point pool.TransferPoint, path string) error) {
	if hook == nil {
		s.transferHook.Store(nil)
		return
	}
	s.transferHook.Store(&hook)
}

// copiesAcrossTopLevel reports whether the request is a COPY whose Destination lies in another
// top-level directory. Such a request only reads its source directory, so the source is
// authorised for reading; the destination is authorised for writing by the handler below. A
// Destination that cannot be decoded is refused later, as before.
func (s *Server) copiesAcrossTopLevel(r *http.Request, path string) bool {
	if r.Method != "COPY" {
		return false
	}
	dst, _, st := decodeDAVURI(r.Host, r.Header.Get("Destination"))
	if st != 0 {
		return false
	}
	srcTop, _ := splitDAVPath(path)
	dstTop, dstRel := splitDAVPath(dst)
	return dstRel != "" && dstTop != srcTop
}

// transferLockID returns the id a transfer locks for the top-level directory of a path: the pool
// id of a shared directory, the directory id of a plain one, "" when there is no such directory.
func (s *Server) transferLockID(path string, auth *reqAuth) string {
	if auth.pool != nil {
		return auth.pool.ID
	}
	top, _ := splitDAVPath(path)
	lst, err := s.core.Lookup("/"+top, false)
	if err != nil || !lst.Self.Collection {
		return ""
	}
	return lst.Self.DirID
}

// lockDirs takes the mutexes of the two directories of a transfer, in the fixed order of
// pool.LockPools: for a shared directory the mutex of all its writes, for a plain one a mutex
// that orders transfers among themselves on every surface of the daemon. The caller holds
// writeMu. The standalone server has no such mutexes and needs none: writeMu is its only door.
func (s *Server) lockDirs(ids ...string) (unlock func()) {
	src := s.pools.Load()
	if src == nil {
		return func() {}
	}
	return pool.LockPools(*src, ids...)
}

// transferMeta carries the dead properties of one transferred resource to its new path and, for
// a MOVE, drops the properties and locks of the path it left. Only that one resource is touched:
// a collection that is merged into keeps the properties of everything else in it.
func (m *MetaStore) transferMeta(src, dst string, move, collection bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if pm, has := m.props[src]; has {
		cp := make(map[propKey]string, len(pm))
		for k, v := range pm {
			cp[k] = v
		}
		m.props[dst] = cp
	} else if !collection {
		delete(m.props, dst) // the file there is the source's now, and that had none
	}
	if !move {
		return
	}
	delete(m.props, src)
	for tok, l := range m.locks {
		if l.Path == src {
			delete(m.locks, tok)
		}
	}
}

// transferSide resolves the top-level directory of a path for a transfer, under the locks: the
// shared directory as the registry holds it now, or the plain directory's id. ok is false when
// the directory is not there (any more).
func (s *Server) transferSide(path string, auth *reqAuth) (side pool.TransferSide, ok bool, status int) {
	if auth.pool != nil {
		p := s.poolCurrent(auth)
		if p == nil {
			return pool.TransferSide{}, false, 0
		}
		return pool.TransferSide{Pool: p}, true, 0
	}
	top, _ := splitDAVPath(path)
	lst, err := s.core.Lookup("/"+top, false)
	if err != nil {
		if st := httpStatusOf(err); st != 404 {
			return pool.TransferSide{}, false, st
		}
		return pool.TransferSide{}, false, 0
	}
	if !lst.Self.Collection || !isHexLen(lst.Self.DirID, 32) {
		return pool.TransferSide{}, false, 0
	}
	return pool.TransferSide{DirID: lst.Self.DirID}, true, 0
}

// transferStatus maps the error of a transfer to the status of MOVE and COPY. A destination
// without its parent collection is 409; a file with other content at the destination can only
// be the error of a request that forbade overwriting (412); a file where a collection would go,
// or the other way round, is 412 for such a request and 409 otherwise.
func transferStatus(err error, overwriteFalse bool) int {
	var he *HTTPError
	if errors.As(err, &he) {
		return he.Status
	}
	switch {
	case errors.Is(err, pool.ErrNotFound) && poolClash(err) == pool.ClashParentMissing:
		return 409
	case errors.Is(err, pool.ErrExists):
		return 412
	case errors.Is(err, pool.ErrIsFolder), errors.Is(err, pool.ErrNotDirectory):
		if overwriteFalse {
			return 412
		}
		return 409
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return 503
	}
	return poolWriteStatus(err)
}

// handleCrossCopyMove serves MOVE and COPY whose Destination lies in another top-level
// directory. ServeHTTP has authorised the source (for reading; for writing when it is a MOVE)
// and validated the Destination.
func (s *Server) handleCrossCopyMove(w http.ResponseWriter, r *http.Request, src string, trailing bool, dst string, dstTrailing bool, auth *reqAuth) {
	writable := auth.access == AccessRW
	dstAuth, st := s.authorizeRequest(r, auth.pol, dst, true)
	if st != 0 {
		writeReject(w, st, writable)
		return
	}
	if dstAuth.pool != nil {
		s.poolEngine().BeforeRequest(r.Context(), dstAuth.pool.ID)
		// A replayed step may have brought a member back from the bin (as in ServeHTTP).
		if cur := s.poolCurrent(&dstAuth); cur != nil {
			dstAuth.pool = cur
		}
	}

	srcLock, dstLock := s.transferLockID(src, auth), s.transferLockID(dst, &dstAuth)

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	defer s.lockDirs(srcLock, dstLock)() // inside writeMu, in a fixed order

	st, res, overwriteFalse := s.crossCopyMoveLocked(r, src, trailing, dst, dstTrailing, auth, &dstAuth, srcLock, dstLock)
	switch {
	case res != nil && res.Kind == pool.KindFolder && (res.SourceLeft != nil || st >= 400 && len(res.Failed)+len(res.Remaining) > 0):
		writeTransferMultiStatus(w, src, res, overwriteFalse)
	case st == 405:
		writeReject(w, 405, s.isWritable())
	case st == 503:
		writeUnavailable(w)
	default:
		writeStatus(w, st)
	}
}

// crossCopyMoveLocked runs the transfer under writeMu and the pool mutexes. It returns the
// status and, when a folder transfer started, what it did.
func (s *Server) crossCopyMoveLocked(r *http.Request, src string, trailing bool, dst string, dstTrailing bool, auth, dstAuth *reqAuth, srcLock, dstLock string) (int, *pool.TransferResult, bool) {
	isMove := r.Method == "MOVE"

	// What checkWriteUnderLock does for a request inside one directory, with the access rule of
	// a transfer: the destination is written, the source only when it is moved.
	if s.draining.Load() {
		return 503, nil, false
	}
	if s.policy.Load().gen != auth.pol.gen {
		return s.policyChangedStatus(), nil, false
	}
	if auth.pol.acl == nil && !auth.pol.writable {
		return 405, nil, false
	}
	if auth.pol.acl != nil && (auth.access < AccessRO || dstAuth.access != AccessRW || (isMove && auth.access != AccessRW)) {
		return 403, nil, false
	}
	if st := s.checkWriteHTTPPreconditions(r, src, trailing, dst, dstTrailing, auth); st != 0 {
		return st, nil, false
	}
	if st := s.meta.CheckLocks(r, poolAwareLookup{s, auth}, src, dst, auth.allowReadDir); st != 0 {
		return st, nil, false
	}
	if s.policy.Load().gen != auth.pol.gen {
		return s.policyChangedStatus(), nil, false
	}

	depthHdr := strings.TrimSpace(r.Header.Get("Depth"))
	depthZero := depthHdr == "0"
	if depthHdr != "" && !depthZero && !strings.EqualFold(depthHdr, "infinity") {
		return 400, nil, false
	}
	owHdr := strings.TrimSpace(r.Header.Get("Overwrite"))
	if owHdr != "" && owHdr != "T" && owHdr != "F" {
		return 400, nil, false
	}
	overwriteFalse := owHdr == "F"

	// The two directories, as they are now. A source directory that is gone is 404; a
	// destination directory that is not there is a missing parent collection, 409.
	srcSide, ok, st := s.transferSide(src, auth)
	if st != 0 {
		return st, nil, overwriteFalse
	}
	if !ok {
		return 404, nil, overwriteFalse
	}
	dstSide, ok, st := s.transferSide(dst, dstAuth)
	if st != 0 {
		return st, nil, overwriteFalse
	}
	if !ok {
		return 409, nil, overwriteFalse
	}
	if srcSide.ID() != srcLock || dstSide.ID() != dstLock {
		// A directory was replaced by another of the same name between the request and the lock.
		return 503, nil, overwriteFalse
	}
	// Access rules name the directory: the pool id for a shared directory, never a member's.
	if !auth.allowReadDir(srcSide.ID()) || !auth.allowWriteDir(dstSide.ID()) || (isMove && !auth.allowWriteDir(srcSide.ID())) {
		return 403, nil, overwriteFalse
	}
	_, srcRel := splitDAVPath(src)
	_, dstRel := splitDAVPath(dst)
	if !pool.ValidPath(srcRel) || !pool.ValidPath(dstRel) {
		return 400, nil, overwriteFalse
	}
	if isMove && depthZero {
		// As inside one directory: a collection is moved with everything in it or not at all.
		lst, err := s.lookup(src, false, auth)
		if err != nil {
			return httpStatusOf(err), nil, overwriteFalse
		}
		if lst.Self.Collection {
			return 400, nil, overwriteFalse
		}
	}

	srcTop, _ := splitDAVPath(src)
	dstTop, _ := splitDAVPath(dst)
	tr := &pool.Transfer{
		Engine:  s.poolEngine(),
		IO:      transferIO{s},
		Planner: func(ctx context.Context, p *pool.Pool) pool.Planner { return s.poolPlanner(p) },
		// Dead properties and locks follow each resource as it arrives, so a transfer that stops
		// half way leaves them right for what was transferred and for what was not.
		OnTransferred: func(from, to string, folder bool) {
			s.meta.transferMeta("/"+srcTop+"/"+from, "/"+dstTop+"/"+to, isMove, folder)
		},
	}
	if hook := s.transferHook.Load(); hook != nil {
		tr.Hook = *hook
	}
	res, err := tr.Run(r.Context(), pool.TransferRequest{
		Src: srcSide, Dst: dstSide, From: srcRel, To: dstRel,
		Move: isMove, Overwrite: !overwriteFalse, Shallow: !isMove && depthZero,
	})
	if err != nil {
		return transferStatus(err, overwriteFalse), res, overwriteFalse
	}
	if isMove && res.Kind == pool.KindFolder && res.SourceRemoved {
		s.meta.AfterMutation("DELETE", src, "", false) // nothing is left below the source path
	}
	if res.DestExisted {
		return 204, res, overwriteFalse
	}
	return 201, res, overwriteFalse
}

// writeTransferMultiStatus answers a folder transfer that did not complete with 207: one
// response per source resource that was not transferred, with the status that stopped it, and
// 424 (Failed Dependency) for those that were not tried because the run stopped. Everything
// that is not listed is at the destination; everything listed is still at the source.
//
// A MOVE that transferred every file but could not remove the emptied source collection is
// answered the same way, with that collection as the one resource that was not moved.
func writeTransferMultiStatus(w http.ResponseWriter, src string, res *pool.TransferResult, overwriteFalse bool) {
	top, _ := splitDAVPath(src)
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:">`)
	n := 0
	add := func(rel string, status int) {
		if n++; n > transferHrefLimit {
			return
		}
		b.WriteString("<D:response><D:href>")
		b.WriteString(encodeDAVHref("/"+top+"/"+rel, false))
		b.WriteString("</D:href><D:status>HTTP/1.1 ")
		b.WriteString(strconv.Itoa(status))
		b.WriteByte(' ')
		b.WriteString(http.StatusText(status))
		b.WriteString("</D:status></D:response>")
	}
	retry := false
	for _, f := range res.Failed {
		st := transferStatus(f.Err, overwriteFalse)
		retry = retry || st == 503
		add(f.Path, st)
	}
	for _, p := range res.Remaining {
		add(p, 424)
	}
	if res.SourceLeft != nil {
		st := transferStatus(res.SourceLeft, overwriteFalse)
		retry = retry || st == 503
		_, rel := splitDAVPath(src)
		add(rel+"/", st)
	}
	if n > transferHrefLimit {
		b.WriteString("<D:responsedescription>")
		b.WriteString(strconv.Itoa(n - transferHrefLimit))
		b.WriteString(" more resources were not transferred</D:responsedescription>")
	}
	b.WriteString("</D:multistatus>")
	if retry {
		w.Header().Set("Retry-After", strconv.Itoa(pool.RetryAfterSeconds))
	}
	w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
	w.Header().Set("Content-Length", strconv.Itoa(b.Len()))
	w.WriteHeader(207)
	_, _ = io.WriteString(w, b.String())
}

// poolPutGroup reads the optional X-OkDisk-Group header of a PUT into a shared directory: the
// folder group placement uses instead of the file's own folder (pool.ParseGroup). The file's
// path is not changed by it. A value that is not a relative folder path is 400, before the body
// is read. For a plain directory the header is ignored.
func (s *Server) poolPutGroup(r *http.Request, auth *reqAuth) int {
	if auth.pool == nil {
		return 0
	}
	vals := r.Header.Values(pool.GroupHeader)
	if len(vals) == 0 {
		return 0
	}
	if len(vals) != 1 {
		return 400
	}
	group, err := pool.ParseGroup(vals[0])
	if err != nil {
		return 400
	}
	auth.poolGroup = group
	return 0
}
