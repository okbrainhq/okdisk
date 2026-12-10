package server

import (
	"context"
	"errors"
	"net/http"

	"okdisk/pool"
)

// Writes to a shared directory on the user API and its admin mirror (linux/SHARED-MODE-PLAN.md,
// Phases 2 and 3): upload with every option of the plain upload, overwrite, delete of a file,
// rename or move of a file, folder creation and attribute changes, and the folder operations
// (delete, rmdir, rename, move).
//
// Each single-path handler follows "resolve, then delegate": it reads the request, takes the
// pool's mutex (the one the WebDAV share takes too), asks the pool layer which member directory
// takes the operation and then runs the handler of a plain directory with that member's id. The
// pool layer decides from one probe of all members, so a path stays on one member and never
// becomes a file on one member and a folder on another.
//
// A folder spans members. Its operations, and a file move over a file on another member, are
// one commit per member and run through the journal (pool.Engine): the entry is written first,
// then every member that holds part of the folder takes its commit, and what does not complete
// is finished by the reconciler.

// poolWriter is one write to one shared directory.
type poolWriter struct {
	fc  *filesContext
	ctx context.Context
	id  string // pool id
}

// begin takes the pool's mutex and returns the planner over the pool as it is now. The caller
// must call release once the commit has finished. The pool is read again here because a request
// body may have taken minutes: the members placed on are those of the moment of the commit.
//
// Under the mutex the journal is replayed as far as it can be, and the write is refused with 503
// while an earlier operation is half-applied in plain sight (pool.Engine.WriteGate).
//
// Phase 4 note: a pool that was renamed or deleted in the meantime is caught by the state check;
// nothing here depends on the pool's name.
func (pw *poolWriter) begin() (pl pool.Planner, release func(), herr *HTTPError) {
	pm := pw.fc.svc.Pools
	release = pm.store.Lock(pw.id)
	p, herr := pm.livePool(pw.id)
	if herr != nil {
		release()
		return pool.Planner{}, nil, herr
	}
	eng := pm.Engine()
	if err := eng.WriteGate(pw.ctx, p); err != nil {
		release()
		return pool.Planner{}, nil, poolHTTPError(err)
	}
	return eng.Planner(pw.ctx, p), release, nil
}

// livePool returns the registry's current entry of a served pool.
func (pm *PoolManager) livePool(id string) (*pool.Pool, *HTTPError) {
	reg := pm.registry()
	if reg == nil {
		return nil, pm.unavailableError()
	}
	p := reg.Pool(id)
	if p == nil || p.State != pool.StateLive {
		return nil, NewHTTPError(404, "not_found", "directory not found", nil)
	}
	return p, nil
}

// planner returns the write planner of a pool over the daemon's probe, with the hide filters of
// the journal applied.
func (pm *PoolManager) planner(ctx context.Context, p *pool.Pool) pool.Planner {
	return pm.Engine().Planner(ctx, p)
}

// memberResult makes the core's answer speak about the shared directory: a result that names the
// member directory names the pool instead. Generations stay those of the member that holds the
// path; they are only compared for that path.
func memberResult(res map[string]any, member pool.Member, poolID string) {
	if id, _ := res["id"].(string); id == member.DirID {
		res["id"] = poolID
	}
}

// ensureParent creates the parent folder of path on the member that is about to take a commit
// when the pool has that folder on other members only. The core's absent-only creates and its
// move require the parent in the directory they commit to (tree_require_parent); in a pool the
// folder may live elsewhere, and folders merge across members. When the pool has no such folder
// at all nothing is created and the core answers as it does in a plain directory.
func (pw *poolWriter) ensureParent(pl pool.Planner, path string, member pool.Member) *HTTPError {
	ps, err := pl.Parent(path, member)
	if err != nil {
		return poolHTTPError(err)
	}
	return pw.createParent(ps, member)
}

// ensureUploadParent is ensureParent for a placed upload; it reuses what the placement probe
// already showed about the parent.
func (pw *poolWriter) ensureUploadParent(pl pool.Planner, path string, place pool.Placement) *HTTPError {
	ps, err := pl.UploadParent(path, place)
	if err != nil {
		return poolHTTPError(err)
	}
	return pw.createParent(ps, place.Member)
}

func (pw *poolWriter) createParent(ps pool.ParentState, member pool.Member) *HTTPError {
	if !ps.NeedsCreate() {
		return nil
	}
	if _, err := pw.fc.svc.Cli.Run("folder-create", member.DirID, ps.Path); err != nil {
		return CLIHTTPError(err)
	}
	return nil
}

// uploadSize is the size placement must find room for: the body of a new file, or the whole new
// version an offset write or a resize produces.
func uploadSize(plan *uploadPlan, current int64) int64 {
	switch plan.command {
	case "resize":
		return plan.number
	case "write-at", "write-at-if-generation":
		if end := plan.number + plan.length; end > current {
			return end
		}
		return current
	}
	return plan.length
}

// exclusiveUpload reports whether the command creates only an absent path.
func exclusiveUpload(command string) bool {
	return command == "put-if-absent" || command == "create-with-attrs"
}

// uploadClashError phrases a conflict the way the core does for the same upload in a plain
// directory: an absent-only create that finds a folder is 412 precondition_failed.
func uploadClashError(err error, plan *uploadPlan) *HTTPError {
	var pe *pool.PlaceError
	if errors.As(err, &pe) && errors.Is(err, pool.ErrConflict) && exclusiveUpload(plan.command) {
		switch pe.Clash {
		case pool.ClashFolderAtPath:
			return NewHTTPError(412, "precondition_failed", "a folder exists at that path", nil)
		case pool.ClashFileAtAncestor:
			return NewHTTPError(409, "not_directory", "a parent of the path is a file", nil)
		}
	}
	return poolHTTPError(err)
}

// uploadMember chooses the member for an upload. PUT goes through placement (an existing path is
// overwritten in place). PATCH changes a file that exists: it is resolved, never placed. The
// placement says whether the path is live on the member already and what the probe showed about
// its parent folder.
//
// group is the placement group the client named with X-OkDisk-Group ("" = none): it replaces the
// folder group of a placement and changes nothing about a file that exists.
func uploadMember(pl pool.Planner, plan *uploadPlan, group string) (pool.Placement, *HTTPError) {
	if plan.hasNumber {
		target, err := pl.File(plan.path)
		if err != nil {
			if errors.Is(err, pool.ErrIsFolder) {
				return pool.Placement{}, NewHTTPError(409, "is_directory", "PATCH path is a folder", nil)
			}
			return pool.Placement{}, poolHTTPError(err)
		}
		if err := target.CheckRoom(plan.path, uploadSize(plan, target.File.Size)); err != nil {
			return pool.Placement{}, poolHTTPError(err)
		}
		return existingPlacement(target.Member), nil
	}
	place, err := pl.UploadInGroup(plan.path, uploadSize(plan, 0), group)
	if err != nil {
		// The path is live on a member that lacks room for a new version. A request the core
		// may answer without writing (the replay of an idempotency key, an absent-only create
		// that finds the file) still goes to that member, the only one that may take it; the
		// core reports `no_space` itself if it does have to write.
		var pe *pool.PlaceError
		if errors.As(err, &pe) && errors.Is(err, pool.ErrNoSpace) && pe.Clash == pool.ClashFileAtPath &&
			(plan.key != "" || exclusiveUpload(plan.command)) {
			if m, ok := pl.Pool.MemberByDirID(pe.DirID); ok {
				return existingPlacement(m), nil
			}
		}
		return pool.Placement{}, uploadClashError(err, plan)
	}
	return place, nil
}

// existingPlacement is the placement of a path that is live on a member.
func existingPlacement(m pool.Member) pool.Placement {
	return pool.Placement{Member: m, Reason: pool.ReasonExisting, ParentOnMember: true}
}

// poolUpload is PUT and PATCH of a file in a shared directory.
func (fc *filesContext) poolUpload(w http.ResponseWriter, r *http.Request, p *pool.Pool, fpath string) {
	group, herr := uploadGroup(r)
	if herr != nil {
		w.Header().Set("Connection", "close") // the body is not read
		WriteHTTPError(w, herr, fc.baseHeaders)
		return
	}
	pw := &poolWriter{fc: fc, ctx: r.Context(), id: p.ID}
	var member pool.Member
	routing := &uploadRouting{
		// Before the body: a first placement, without the mutex. It picks the member to
		// preflight and refuses what would be refused anyway (the path is on a disk that is
		// away, something is in the way, no disk has room) before anything is uploaded.
		before: func(plan *uploadPlan) (string, *HTTPError) {
			place, herr := uploadMember(fc.svc.Pools.planner(pw.ctx, p), plan, group)
			if herr != nil {
				return "", herr
			}
			return place.Member.DirID, nil
		},
		// After the body: the decision that counts, under the pool's mutex.
		commit: func(plan *uploadPlan) (string, func(), *HTTPError) {
			pl, release, herr := pw.begin()
			if herr != nil {
				return "", nil, herr
			}
			place, herr := uploadMember(pl, plan, group)
			if herr == nil && !place.Existing() && exclusiveUpload(plan.command) {
				herr = pw.ensureUploadParent(pl, plan.path, place)
			}
			if herr != nil {
				release()
				return "", nil, herr
			}
			member = place.Member
			return member.DirID, release, nil
		},
		result: func(res map[string]any) { memberResult(res, member, p.ID) },
	}
	fc.upload(w, r, p.ID, fpath, routing)
}

// commit runs one write under the pool's mutex and writes its answer after the mutex has been
// released, so a slow client never holds up the other writers of the shared directory. op gets
// the planner over the pool as it is now and returns the core's answer and the member it came
// from.
func (pw *poolWriter) commit(w http.ResponseWriter, okStatus int, op func(pl pool.Planner) (map[string]any, pool.Member, *HTTPError)) {
	res, member, herr := func() (map[string]any, pool.Member, *HTTPError) {
		pl, release, herr := pw.begin()
		if herr != nil {
			return nil, pool.Member{}, herr
		}
		defer release()
		return op(pl)
	}()
	if herr != nil {
		WriteHTTPError(w, herr, pw.fc.baseHeaders)
		return
	}
	memberResult(res, member, pw.id)
	WriteJSON(w, okStatus, res, nil, pw.fc.baseHeaders)
}

// run executes one core command on a member directory.
func (pw *poolWriter) run(member pool.Member, command string, args ...string) (map[string]any, pool.Member, *HTTPError) {
	res, err := pw.fc.svc.Cli.Run(command, append([]string{member.DirID}, args...)...)
	if err != nil {
		return nil, member, CLIHTTPError(err)
	}
	return res, member, nil
}

// poolDeleteFile moves one file into the bin of the member that holds it.
func (fc *filesContext) poolDeleteFile(w http.ResponseWriter, r *http.Request, p *pool.Pool, fpath string) {
	pw := &poolWriter{fc: fc, ctx: r.Context(), id: p.ID}
	pw.commit(w, 200, func(pl pool.Planner) (map[string]any, pool.Member, *HTTPError) {
		target, err := pl.File(fpath)
		if err != nil {
			if errors.Is(err, pool.ErrIsFolder) {
				// `delete` of a folder path is "file not found" in a plain directory too.
				return nil, pool.Member{}, NewHTTPError(404, "not_found", "file not found", nil)
			}
			return nil, pool.Member{}, poolHTTPError(err)
		}
		return pw.run(target.Member, "delete", fpath)
	})
}

// opResult is the answer of a journalled operation: the shared directory, what was asked, and
// the journal entry with one line per member (by seq, never by member directory id).
func opResult(p *pool.Pool, res *pool.OpResult, fields map[string]any) map[string]any {
	out := map[string]any{"id": p.ID, "mode": "shared"}
	for k, v := range fields {
		out[k] = v
	}
	if res != nil && res.Op != nil {
		ids := res.Op.TrashIDs()
		if ids == nil {
			ids = []string{}
		}
		out["trash_ids"] = ids
		out["pending_members"] = res.Pending()
		out["operation"] = opView(res.Op, p, false)
	}
	return out
}

// opError maps the error of a journalled operation. When the entry was written and a member
// still owes its part, the answer carries the entry, so the client can see that the operation
// is recorded and will be completed.
func opError(p *pool.Pool, res *pool.OpResult, err error) *HTTPError {
	he := poolHTTPError(err)
	if res != nil && res.Op != nil {
		he.Extra["operation"] = opView(res.Op, p, false)
	}
	return he
}

// journalled runs one multi-member operation under the pool's mutex and writes its answer after
// the mutex has been released.
func (pw *poolWriter) journalled(w http.ResponseWriter, op func(eng *pool.Engine, pl pool.Planner) (map[string]any, *HTTPError)) {
	res, herr := func() (map[string]any, *HTTPError) {
		pl, release, herr := pw.begin()
		if herr != nil {
			return nil, herr
		}
		defer release()
		return op(pw.fc.svc.Pools.Engine(), pl)
	}()
	if herr != nil {
		WriteHTTPError(w, herr, pw.fc.baseHeaders)
		return
	}
	WriteJSON(w, 200, res, nil, pw.fc.baseHeaders)
}

// poolMove is the `move` route. A file is renamed inside the member that holds it: one `move`,
// no copy. If the destination is a file on another member, that file is binned there first and
// the two commits run through the journal. A folder is moved on every member that holds part of
// it, through the journal, with the rules of the core's `move`: the destination's parent must
// exist, an empty folder at the destination is replaced, a file or a folder with children is
// refused.
func (fc *filesContext) poolMove(w http.ResponseWriter, r *http.Request, p *pool.Pool) {
	oldP, newP, herr := readMoveRequest(r)
	if herr != nil {
		WriteHTTPError(w, herr, fc.baseHeaders)
		return
	}
	pw := &poolWriter{fc: fc, ctx: r.Context(), id: p.ID}
	var member pool.Member
	pw.journalled(w, func(eng *pool.Engine, pl pool.Planner) (map[string]any, *HTTPError) {
		// The core's move replaces a file at the destination, so the API always allows
		// overwriting.
		plan, err := pl.Move(oldP, newP, true)
		if err != nil {
			if errors.Is(err, pool.ErrNotFound) {
				return nil, NewHTTPError(404, "not_found", "move source does not exist", nil)
			}
			return nil, poolHTTPError(err)
		}
		cur := pl.Pool
		switch {
		case plan.Folder:
			res, err := eng.MoveFolder(pw.ctx, cur, oldP, newP, pool.FolderMove{Dest: pool.DestReplaceEmptyFolder, RequireParent: true})
			if err != nil {
				return nil, opError(cur, res, err)
			}
			return opResult(cur, res, map[string]any{"path": oldP, "new_path": newP, "kind": "folder"}), nil
		case plan.Replace != nil:
			res, err := eng.MoveFileOver(pw.ctx, cur, oldP, newP, false)
			if err != nil {
				return nil, opError(cur, res, err)
			}
			return opResult(cur, res, map[string]any{"path": oldP, "new_path": newP, "kind": "file"}), nil
		}
		if herr := pw.ensureParent(pl, newP, plan.Member); herr != nil {
			return nil, herr
		}
		res, m, herr := pw.run(plan.Member, "move", oldP, newP)
		if herr != nil {
			return nil, herr
		}
		member = m
		memberResult(res, member, pw.id)
		return res, nil
	})
}

// poolFolderRename is PATCH folders: the core's `folder-rename` across the members. Nothing may
// be at the new path (409 `conflict`, never merged or overwritten). It is refused with 503 when
// a member holding part of the folder is not available.
func (fc *filesContext) poolFolderRename(w http.ResponseWriter, r *http.Request, p *pool.Pool) {
	body, herr := ReadJSONBody(r, false)
	if herr != nil {
		WriteHTTPError(w, herr, fc.baseHeaders)
		return
	}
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
	pw := &poolWriter{fc: fc, ctx: r.Context(), id: p.ID}
	pw.journalled(w, func(eng *pool.Engine, pl pool.Planner) (map[string]any, *HTTPError) {
		res, err := eng.MoveFolder(pw.ctx, pl.Pool, oldP, newP, pool.FolderMove{Dest: pool.DestMustBeFree})
		if err != nil {
			return nil, opError(pl.Pool, res, err)
		}
		return opResult(pl.Pool, res, map[string]any{"path": oldP, "new_path": newP}), nil
	})
}

// poolFolderDelete is DELETE folders: the folder and everything below it go into the bin, one
// item per member that holds part of it. The folder is gone for every client at once; a member
// that is away takes its part when its store returns (`pending_members`).
func (fc *filesContext) poolFolderDelete(w http.ResponseWriter, r *http.Request, p *pool.Pool) {
	fc.poolFolderRemove(w, r, p, false)
}

// poolRmdir is the `rmdir` route: the folder is removed only if it is empty across all members.
func (fc *filesContext) poolRmdir(w http.ResponseWriter, r *http.Request, p *pool.Pool) {
	fc.poolFolderRemove(w, r, p, true)
}

func (fc *filesContext) poolFolderRemove(w http.ResponseWriter, r *http.Request, p *pool.Pool, onlyEmpty bool) {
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
	pw := &poolWriter{fc: fc, ctx: r.Context(), id: p.ID}
	pw.journalled(w, func(eng *pool.Engine, pl pool.Planner) (map[string]any, *HTTPError) {
		var res *pool.OpResult
		var err error
		if onlyEmpty {
			res, err = eng.RemoveEmptyFolder(pw.ctx, pl.Pool, path)
		} else {
			res, err = eng.DeleteFolder(pw.ctx, pl.Pool, path)
		}
		if err != nil {
			return nil, opError(pl.Pool, res, err)
		}
		return opResult(pl.Pool, res, map[string]any{"path": path}), nil
	})
}

// poolFolderCreate creates an explicit folder on the member placement chooses. `exists` when any
// member, available or not, already has a file or folder there.
func (fc *filesContext) poolFolderCreate(w http.ResponseWriter, r *http.Request, p *pool.Pool) {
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
	extra, herr := folderCreateAttrs(body)
	if herr != nil {
		WriteHTTPError(w, herr, fc.baseHeaders)
		return
	}
	pw := &poolWriter{fc: fc, ctx: r.Context(), id: p.ID}
	pw.commit(w, 201, func(pl pool.Planner) (map[string]any, pool.Member, *HTTPError) {
		place, err := pl.NewFolder(path)
		if err != nil {
			return nil, pool.Member{}, poolHTTPError(err)
		}
		return pw.run(place.Member, "folder-create", append([]string{path}, extra...)...)
	})
}

// poolSetAttrs changes the attributes of a file on the member that holds it, or of a folder on
// the member whose explicit row a listing shows.
func (fc *filesContext) poolSetAttrs(w http.ResponseWriter, r *http.Request, p *pool.Pool) {
	q, herr := readAttrsRequest(r)
	if herr != nil {
		WriteHTTPError(w, herr, fc.baseHeaders)
		return
	}
	pw := &poolWriter{fc: fc, ctx: r.Context(), id: p.ID}
	pw.commit(w, 200, func(pl pool.Planner) (map[string]any, pool.Member, *HTTPError) {
		missing := NewHTTPError(404, "not_found", "metadata target is missing", nil)
		var member pool.Member
		if q.kind == "folder" {
			m, err := pl.Folder(q.path)
			switch {
			case errors.Is(err, pool.ErrNotFound):
				return nil, pool.Member{}, missing
			case err != nil:
				return nil, pool.Member{}, poolHTTPError(err)
			}
			member = m
		} else {
			target, err := pl.File(q.path)
			if err == nil && q.hasSize {
				err = target.CheckRoom(q.path, q.size)
			}
			switch {
			case err == nil:
			case errors.Is(err, pool.ErrIsFolder) && q.hasSize:
				return nil, pool.Member{}, NewHTTPError(409, "is_directory", "PATCH path is a folder", nil)
			case errors.Is(err, pool.ErrNotFound), errors.Is(err, pool.ErrIsFolder):
				return nil, pool.Member{}, missing
			default:
				return nil, pool.Member{}, poolHTTPError(err)
			}
			member = target.Member
		}
		res, herr := fc.runSetAttrs(member.DirID, q)
		return res, member, herr
	})
}
