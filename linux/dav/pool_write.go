package dav

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"

	"okdisk/pool"
)

// Writes to a shared directory over WebDAV (linux/SHARED-MODE-PLAN.md, Phases 2 and 3): PUT,
// overwrite, DELETE, MOVE and COPY of a file inside the pool, MKCOL, PROPPATCH of the
// modification time, LOCK of an unmapped name, and DELETE and MOVE of a collection.
//
// Every handler here runs under writeMu and, inside it, the pool's own mutex (pool.Locks), which
// the user API and the admin mirror take as well. For a single path it asks the pool layer which
// member takes the operation (one probe of all members, then pool.Place or a resolve) and then
// calls the same Core method a plain directory uses, with the member's directory id. Nothing
// about uploading is duplicated here.
//
// A collection spans members. Its DELETE and MOVE, and a MOVE over something that lives on
// another member, are one commit per member and run through the journal of the daemon
// (pool.Engine): entry first, then the members, the reconciler for what is left.
//
// COPY of a collection (and COPY over a collection) is not available inside a shared directory:
// it answers 405 and changes nothing.

// allowPoolFolder is the Allow header of the 405 that refuses the COPY of a collection inside a
// shared directory: the methods that do work on such a collection.
const allowPoolFolder = "OPTIONS, PROPFIND, HEAD, GET, PUT, DELETE, MKCOL, MOVE, PROPPATCH, LOCK, UNLOCK"

// poolFolderRefused is the internal status of a refused collection COPY. It is written as 405
// with allowPoolFolder (writeMutationStatus) and never reaches a client as a number.
const poolFolderRefused = 1405

// writeMutationStatus writes the status of a mutation. For a shared directory a 503 carries the
// Retry-After the daemon uses for an offline store.
func writeMutationStatus(w http.ResponseWriter, st int, auth *reqAuth) {
	switch {
	case st == poolFolderRefused:
		w.Header().Set("Allow", allowPoolFolder)
		writeStatus(w, 405)
	case st == 405:
		w.Header().Set("Allow", allowRW)
		writeStatus(w, 405)
	case st == 503 && auth.pool != nil:
		writeUnavailable(w)
	default:
		writeStatus(w, st)
	}
}

// rejectMutation refuses a request whose body was not read.
func rejectMutation(w http.ResponseWriter, st int, auth *reqAuth) {
	w.Header().Set("Connection", "close")
	if st == 405 {
		w.Header().Set("Allow", allowRW)
	}
	writeMutationStatus(w, st, auth)
}

// lockPool takes the mutex of the request's shared directory and returns its release. The caller
// already holds writeMu. For a plain path it does nothing.
func (s *Server) lockPool(auth *reqAuth) (unlock func()) {
	if auth.pool == nil {
		return func() {}
	}
	src := s.pools.Load()
	if src == nil {
		return func() {}
	}
	return (*src).Lock(auth.pool.ID)
}

// poolCurrent re-reads the request's pool from the registry. A handler calls it under the pool's
// mutex, so the members it places on are those of the moment of the commit, not of the moment
// the request was authorised (an upload body may have taken minutes). nil means the pool is no
// longer served under the name the request used: it was deleted, or renamed, in the meantime.
//
// The name check matters because a pool's name can be reused at once (plan §3.7): the request's
// top-level name may by now name another pool, or a plain directory, and a write must not land
// in the pool that used to have it.
func (s *Server) poolCurrent(auth *reqAuth) *pool.Pool {
	reg := s.poolRegistry()
	if reg == nil || auth.pool == nil {
		return nil
	}
	p := reg.Pool(auth.pool.ID)
	if p == nil || p.State != pool.StateLive {
		return nil
	}
	if auth.poolTop != "" && p.Name != auth.pool.Name {
		// Renamed since the request was authorised: it is served under another name now.
		served, err := s.poolByTop(auth.poolTop)
		if err != nil || served == nil || served.ID != p.ID {
			return nil
		}
	}
	return p
}

// poolBegin is poolCurrent for a write: under the pool's mutex it also replays the journal as far
// as it can be and refuses the write with 503 while an earlier operation is half-applied in plain
// sight (pool.Engine.WriteGate). A status other than 0 is the answer.
func (s *Server) poolBegin(auth *reqAuth) (*pool.Pool, int) {
	p := s.poolCurrent(auth)
	if p == nil {
		return nil, 404
	}
	if err := s.poolEngine().WriteGate(context.Background(), p); err != nil {
		return nil, poolWriteStatus(err)
	}
	return p, 0
}

// poolPlanner returns the write planner of a pool over the in-process probe, with the hide
// filters of the journal applied.
func (s *Server) poolPlanner(p *pool.Pool) pool.Planner {
	return pool.Planner{Pool: p, Probe: func(req pool.ProbeRequest) (pool.Facts, error) {
		var facts pool.Facts
		hides, err := s.poolEngine().StableHides(func() (err error) {
			facts, err = s.core.PoolProbe(req.MemberIDs, req.Args)
			return err
		})
		if err != nil {
			return pool.Facts{}, err
		}
		hides.FilterFacts(req.Args, &facts)
		if hook := s.poolFactsHook.Load(); hook != nil {
			(*hook)(&facts)
		}
		return facts, nil
	}}
}

// poolWriteStatus maps an error of the pool layer or of the bridge to the status of a write.
func poolWriteStatus(err error) int {
	var he *HTTPError
	if errors.As(err, &he) {
		return he.Status
	}
	if status, _, ok := pool.ErrorStatus(err); ok {
		return status
	}
	return 500
}

// poolClash returns what is in the way according to a pool error.
func poolClash(err error) pool.Clash {
	var pe *pool.PlaceError
	if errors.As(err, &pe) {
		return pe.Clash
	}
	return pool.ClashNone
}

// poolPutStatus is poolWriteStatus for a PUT: a collection at the path is 405, as in a plain
// directory.
func poolPutStatus(err error) int {
	if errors.Is(err, pool.ErrConflict) && poolClash(err) == pool.ClashFolderAtPath {
		return 405
	}
	return poolWriteStatus(err)
}

// poolEnsureParent makes sure the parent collection of rel exists on the member that is about to
// take a commit. WebDAV requires the parent to exist (409 otherwise); in a pool it may live on
// other members only, while the core's absent-only create and its move want it in the directory
// they commit to. It is then created there as an explicit folder (folders merge across members).
func (s *Server) poolEnsureParent(pl pool.Planner, rel string, member pool.Member) int {
	ps, err := pl.Parent(rel, member)
	if err != nil {
		return poolWriteStatus(err)
	}
	return s.poolCreateParent(ps, member)
}

// poolEnsureUploadParent is poolEnsureParent for a placed upload; it reuses what the placement
// probe already showed about the parent.
func (s *Server) poolEnsureUploadParent(pl pool.Planner, rel string, place pool.Placement) int {
	ps, err := pl.UploadParent(rel, place)
	if err != nil {
		return poolWriteStatus(err)
	}
	return s.poolCreateParent(ps, place.Member)
}

func (s *Server) poolCreateParent(ps pool.ParentState, member pool.Member) int {
	if !ps.InPool {
		return 409
	}
	if ps.NeedsCreate() {
		if err := s.core.FolderCreate(member.DirID, ps.Path, nil); err != nil {
			return httpStatusOf(err)
		}
	}
	return 0
}

// poolPrecheckMinBytes is the body size from which a PUT is placed once before its body is read.
// A probe costs one read proof per member (milliseconds on a large pool); below this size
// sending the body is cheaper than asking first.
const poolPrecheckMinBytes = 1 << 20

// poolPutPrecheck runs the placement of a large PUT before its body is read, so that a refusal
// (503, 409, 405, 507) costs no upload. It decides nothing: the commit plans again under the
// locks, and a small or chunked PUT is only checked there.
func (s *Server) poolPutPrecheck(r *http.Request, path string, auth *reqAuth) int {
	if auth.pool == nil || r.ContentLength < poolPrecheckMinBytes {
		return 0
	}
	_, rel := splitDAVPath(path)
	if rel == "" {
		return 0 // refused by the caller
	}
	if _, err := s.poolPlanner(auth.pool).UploadInGroup(rel, r.ContentLength, auth.poolGroup); err != nil {
		return poolPutStatus(err)
	}
	return 0
}

// poolPutLocked commits a received PUT body to the member placement chooses.
func (s *Server) poolPutLocked(path string, auth *reqAuth, uploadPath string, total uint64, expectedSHA string, mtimeNS *int64) int {
	p, st := s.poolBegin(auth)
	if st != 0 {
		return st
	}
	_, rel := splitDAVPath(path)
	if !auth.allowWriteDir(p.ID) {
		return 403
	}
	pl := s.poolPlanner(p)
	place, err := pl.UploadInGroup(rel, int64(total), auth.poolGroup)
	if err != nil {
		return poolPutStatus(err)
	}
	existed := place.Existing()
	if !existed {
		if st := s.poolEnsureUploadParent(pl, rel, place); st != 0 {
			return st
		}
	}
	res, err := s.core.Put(place.Member.DirID, rel, uploadPath, !existed, mtimeNS)
	if err != nil {
		return httpStatusOf(err)
	}
	if res.SHA256 != expectedSHA || res.Size < 0 || uint64(res.Size) != total {
		return 500
	}
	if existed {
		return 204
	}
	return 201
}

// poolTouchEmptyLocked creates the empty file a LOCK of an unmapped name asks for.
func (s *Server) poolTouchEmptyLocked(path string, auth *reqAuth) int {
	p, st := s.poolBegin(auth)
	if st != 0 {
		return st
	}
	_, rel := splitDAVPath(path)
	if !auth.allowWriteDir(p.ID) {
		return 403
	}
	pl := s.poolPlanner(p)
	place, err := pl.Upload(rel, 0)
	if err != nil {
		return poolPutStatus(err)
	}
	if place.Existing() {
		return 0
	}
	if st := s.poolEnsureUploadParent(pl, rel, place); st != 0 {
		return st
	}
	emptyPath, f, err := s.createUploadFile()
	if err != nil {
		return 507
	}
	_ = f.Close()
	defer func() { _ = os.Remove(emptyPath) }()
	if _, err := s.core.Put(place.Member.DirID, rel, emptyPath, true, nil); err != nil {
		return httpStatusOf(err)
	}
	return 0
}

// poolMkcolLocked creates an explicit folder on one member. A file or folder at the path on any
// member, available or not, is 405.
func (s *Server) poolMkcolLocked(path string, auth *reqAuth, mtimeNS *int64) int {
	p, st := s.poolBegin(auth)
	if st != 0 {
		return st
	}
	_, rel := splitDAVPath(path)
	pl := s.poolPlanner(p)
	place, err := pl.NewFolder(rel)
	if err != nil {
		if errors.Is(err, pool.ErrExists) {
			return 405
		}
		return poolWriteStatus(err)
	}
	ps, err := pl.Parent(rel, place.Member)
	if err != nil {
		return poolWriteStatus(err)
	}
	if !ps.InPool {
		return 409
	}
	if !auth.allowWriteDir(p.ID) {
		return 403
	}
	if err := s.core.FolderCreate(place.Member.DirID, rel, mtimeNS); err != nil {
		return httpStatusOf(err)
	}
	return 201
}

// poolDeleteLocked handles DELETE inside a shared directory. A file goes into the bin of the
// member that holds it. A collection is deleted on every member that holds part of it, through
// the journal: it is gone for every client at once, and a member that is away takes its part
// when its store returns.
func (s *Server) poolDeleteLocked(r *http.Request, path string, auth *reqAuth) int {
	p, st := s.poolBegin(auth)
	if st != 0 {
		return st
	}
	_, rel := splitDAVPath(path)
	target, err := s.poolPlanner(p).File(rel)
	isFolder := errors.Is(err, pool.ErrIsFolder)
	if err != nil && !isFolder {
		return poolWriteStatus(err)
	}
	if !auth.allowWriteDir(p.ID) {
		return 403
	}
	if d := strings.TrimSpace(r.Header.Get("Depth")); d != "" && !strings.EqualFold(d, "infinity") {
		if isFolder || d != "0" {
			return 400
		}
	}
	if isFolder {
		if _, err := s.poolEngine().DeleteFolder(r.Context(), p, rel); err != nil {
			return poolWriteStatus(err)
		}
		s.meta.AfterMutation("DELETE", path, "", false)
		return 204
	}
	if _, err := s.core.Delete(target.Member.DirID, rel, false); err != nil {
		return httpStatusOf(err)
	}
	s.meta.AfterMutation("DELETE", path, "", false)
	return 204
}

// poolCopyMoveLocked handles MOVE and COPY inside one shared directory. The caller validated the
// headers and that neither path lies within the other.
func (s *Server) poolCopyMoveLocked(r *http.Request, src, dst string, isMove, depthZero, overwriteFalse bool, auth *reqAuth) int {
	p, st := s.poolBegin(auth)
	if st != 0 {
		return st
	}
	_, srcRel := splitDAVPath(src)
	_, dstRel := splitDAVPath(dst)
	pl := s.poolPlanner(p)

	var existed bool
	if isMove {
		existed, st = s.poolMoveLocked(r, pl, p, srcRel, dstRel, depthZero, overwriteFalse, auth)
	} else {
		existed, st = s.poolCopyLocked(pl, p, src, srcRel, dstRel, overwriteFalse, auth)
	}
	if st != 0 {
		return st
	}
	s.meta.AfterMutation(r.Method, src, dst, !isMove && depthZero)
	if existed {
		return 204
	}
	return 201
}

// destClashStatus answers a destination that is in the way of a COPY: 412 when the client
// forbade overwriting, otherwise the refusal of replacing a collection by a copy.
func destClashStatus(err error, overwriteFalse bool) (int, bool) {
	switch {
	case errors.Is(err, pool.ErrExists):
		return 412, true
	case errors.Is(err, pool.ErrIsFolder),
		errors.Is(err, pool.ErrConflict) && poolClash(err) == pool.ClashFolderAtPath:
		if overwriteFalse {
			return 412, true
		}
		return poolFolderRefused, true
	}
	return 0, false
}

// journalStatus maps the error of a journalled move. A destination without a parent collection
// is 409; something at the destination that the client forbade to overwrite is 412.
func journalStatus(err error, overwriteFalse bool) int {
	clash := poolClash(err)
	switch {
	case errors.Is(err, pool.ErrNotFound) && clash == pool.ClashParentMissing:
		return 409
	case overwriteFalse && errors.Is(err, pool.ErrConflict) && (clash == pool.ClashFileAtPath || clash == pool.ClashFolderAtPath):
		return 412
	}
	return poolWriteStatus(err)
}

// poolMoveLocked handles MOVE inside a shared directory.
//
// A file is renamed inside the member that holds it: one `move`, no copy. A destination file on
// the same member is replaced as in a plain directory. If the destination lives on another
// member, or is a collection, it goes into the bin there first and the commits run through the
// journal.
//
// A collection is renamed on every member that holds part of it, through the journal. It answers
// 503 with Retry-After, and changes nothing, when a member holding part of it is not available.
func (s *Server) poolMoveLocked(r *http.Request, pl pool.Planner, p *pool.Pool, srcRel, dstRel string, depthZero, overwriteFalse bool, auth *reqAuth) (bool, int) {
	plan, err := pl.Move(srcRel, dstRel, !overwriteFalse)
	replaceFolder := false
	if err != nil {
		if errors.Is(err, pool.ErrNotFound) {
			return false, poolWriteStatus(err)
		}
		if !auth.allowWriteDir(p.ID) {
			return false, 403
		}
		switch {
		case errors.Is(err, pool.ErrExists):
			return false, 412
		case errors.Is(err, pool.ErrIsFolder):
			replaceFolder = true // Overwrite: T onto a collection: it goes into the bin first
		default:
			return false, poolWriteStatus(err)
		}
	}
	if !auth.allowWriteDir(p.ID) {
		return false, 403
	}
	eng := s.poolEngine()
	switch {
	case plan.Folder:
		if depthZero {
			return false, 400
		}
		opt := pool.FolderMove{Dest: pool.DestReplace, RequireParent: true}
		if overwriteFalse {
			opt.Dest = pool.DestMustBeFree
		}
		res, err := eng.MoveFolder(r.Context(), p, srcRel, dstRel, opt)
		if err != nil {
			return false, journalStatus(err, overwriteFalse)
		}
		return res.DestExisted, 0
	case replaceFolder || plan.Replace != nil:
		// The parent collection must exist before anything is binned.
		ps, err := pl.Parent(dstRel, pool.Member{})
		if err != nil {
			return false, poolWriteStatus(err)
		}
		if !ps.InPool {
			return false, 409
		}
		res, err := eng.MoveFileOver(r.Context(), p, srcRel, dstRel, replaceFolder)
		if err != nil {
			return false, journalStatus(err, overwriteFalse)
		}
		return res.DestExisted, 0
	}
	if st := s.poolEnsureParent(pl, dstRel, plan.Member); st != 0 {
		return false, st
	}
	if err := s.core.Move(plan.Member.DirID, srcRel, dstRel); err != nil {
		return false, httpStatusOf(err)
	}
	return plan.DestExists, 0
}

// poolCopyLocked copies a file: read the source from the member that holds it, then upload it to
// the destination through placement, exactly as a PUT of those bytes would be placed.
func (s *Server) poolCopyLocked(pl pool.Planner, p *pool.Pool, src, srcRel, dstRel string, overwriteFalse bool, auth *reqAuth) (bool, int) {
	loc, err := pl.Locate(srcRel)
	if err != nil {
		return false, poolWriteStatus(err)
	}
	switch {
	case loc.Kind == pool.KindNone:
		return false, 404
	case !auth.allowWriteDir(p.ID):
		return false, 403
	case loc.Kind == pool.KindFolder:
		return false, poolFolderRefused // copying a collection is not available in a shared directory
	case !loc.Available:
		return false, 503
	case loc.File.Size < 0 || uint64(loc.File.Size) > s.MaxBytes():
		return false, 413
	}
	size := uint64(loc.File.Size)
	need := size
	if s.budget != nil {
		if size > (^uint64(0))/2 {
			return false, 503
		}
		need = 2 * size
	}
	relBudget, st := s.acquireStaging(need)
	if st != 0 {
		return false, st
	}
	defer relBudget()

	place, err := pl.Upload(dstRel, loc.File.Size)
	if err != nil {
		if st, ok := destClashStatus(err, overwriteFalse); ok {
			return false, st
		}
		return false, poolWriteStatus(err)
	}
	existed := place.Existing()
	if existed && overwriteFalse {
		return false, 412
	}
	// The parent collection must exist before anything is read; it is created on the member, if
	// it lives elsewhere, only once the bytes are staged.
	var parent pool.ParentState
	if !existed {
		if parent, err = pl.UploadParent(dstRel, place); err != nil {
			return false, poolWriteStatus(err)
		}
		if !parent.InPool {
			return false, 409
		}
	}

	opened, err := s.core.OpenFileIn(loc.Member.DirID, srcRel, src, true)
	if err != nil {
		return false, httpStatusOf(err)
	}
	defer opened.CloseFDs()
	if opened.Item.Collection || opened.Item.SHA256 != loc.File.SHA256 || opened.Item.Size != size {
		return false, 409
	}
	stream, err := s.core.OpenVerifiedStream(opened, 0, size)
	if err != nil {
		return false, httpStatusOf(err)
	}
	defer stream.Close()
	tmpPath, st := s.stageCopy(stream, size, loc.File.SHA256)
	if st != 0 {
		return false, st
	}
	defer func() { _ = os.Remove(tmpPath) }()

	if !existed {
		if st := s.poolCreateParent(parent, place.Member); st != 0 {
			return false, st
		}
	}
	res, err := s.core.Put(place.Member.DirID, dstRel, tmpPath, !existed, nil)
	if err != nil {
		return false, httpStatusOf(err)
	}
	if res.SHA256 != loc.File.SHA256 || res.Size != loc.File.Size {
		return false, 500
	}
	return existed, 0
}

// setItemMtimeLocked writes a modification time to a looked-up item (PROPPATCH). For a shared
// directory the member is resolved first: the holder of a file, or for a folder the member whose
// explicit row a listing shows.
func (s *Server) setItemMtimeLocked(it *Item, mtimeNS int64, auth *reqAuth) error {
	if !it.Pool {
		return s.core.SetMtime(it.DirID, it.RelPath, it.Collection, mtimeNS, 0)
	}
	p, st := s.poolBegin(auth)
	if st == 404 {
		return httpErr(404, "the shared directory is not served")
	} else if st != 0 {
		return httpErr(st, "an earlier operation on the shared directory has not finished yet")
	}
	pl := s.poolPlanner(p)
	var member pool.Member
	if it.Collection {
		m, err := pl.Folder(it.RelPath)
		if err != nil {
			return httpErr(poolWriteStatus(err), err.Error())
		}
		member = m
	} else {
		t, err := pl.File(it.RelPath)
		if err != nil {
			return httpErr(poolWriteStatus(err), err.Error())
		}
		member = t.Member
	}
	return s.core.SetMtime(member.DirID, it.RelPath, it.Collection, mtimeNS, 0)
}
