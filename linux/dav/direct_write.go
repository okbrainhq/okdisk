package dav

import (
	"net/http"
	"os"
	"strings"
)

func (a *directRequest) write(w http.ResponseWriter, r *http.Request) string {
	var u stagedUpload
	if a.op == "put" || a.op == "init" || a.op == "replace" {
		if uint64(r.ContentLength) > a.MaxBytes() {
			return "too_large"
		}
		// Reject a wrong library before receiving a potentially very large body.
		if _, c := a.checkRoot(); c != "" {
			return c
		}
		if st := a.poolPutPrecheck(r, a.path, &a.auth); st != 0 {
			if st == 405 {
				return "exists"
			}
			return directStatus(st)
		}
		if a.op == "init" {
			r.Body = http.MaxBytesReader(w, r.Body, markerLimit)
		}
		defer a.discardUpload(&u)
		if st, _ := a.receiveUpload(w, r, a.auth.pol.gen, &u); st != 0 {
			return directStatus(st)
		}
		if u.size != uint64(r.ContentLength) {
			return "io"
		}
		if a.op == "init" {
			f, err := os.Open(u.path)
			if err != nil {
				return "io"
			}
			valid := validMarker(f, u.size, u.sha, "", "")
			_ = f.Close()
			if !valid {
				return "invalid"
			}
		}
	}
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	defer a.lockData(&a.auth)()
	if r.Context().Err() != nil {
		return "io"
	}
	if a.auth.pool != nil {
		p, st := a.poolBegin(&a.auth)
		if st != 0 {
			if st == 404 {
				return "offline"
			}
			return directStatus(st)
		}
		a.auth.pool = p
	}
	if _, c := a.checkRoot(); c != "" {
		return c
	}
	if !a.auth.allowWriteDir(a.dirID) {
		return "readonly"
	}
	switch a.op {
	case "mkdir":
		return a.mkdirs(r, a.path)
	case "init", "put", "replace":
		if c := a.checkWrite(r, "PUT", a.path, ""); c != "" {
			return c
		}
		if a.op == "init" {
			if c := a.mkdirs(r, a.root+"/.okphotos"); c != "" {
				return c
			}
		}
		// Only replace may publish over a file, and only one with this exact spelling.
		kind := wantAbsent
		if a.op == "replace" {
			kind = allowFile
		}
		exists, c := a.destination(a.path, kind)
		if c != "" {
			return c
		}
		return a.publish(r, &u, exists)
	case "rename":
		if c := a.checkWrite(r, "MOVE", a.path, a.to); c != "" {
			return c
		}
	default:
		if c := a.checkWrite(r, "DELETE", a.path, ""); c != "" {
			return c
		}
	}
	l, c := a.lookupItem(a.path, false)
	if c != "" {
		return c
	}
	if l.Self.Collection != (a.op == "rmdir") {
		return "invalid"
	}
	if a.op == "rename" {
		return a.rename(r)
	}
	return a.remove(r)
}

// Supply the equivalent verb to DAV's lock logic (including source, destination
// and subtree checks), never a client-provided DAV token or override header.
func (a *directRequest) checkWrite(r *http.Request, method, path, to string) string {
	req := &http.Request{Method: method, Host: r.Host, URL: r.URL}
	return directStatus(a.checkWriteUnderLock(req, path, false, to, false, &a.auth))
}

// What may already exist at a destination with exactly the requested spelling.
type destKind int

const (
	wantAbsent destKind = iota
	allowFolder
	allowFile
)

// Inspect the visible union, including catalog names on unavailable members.
// EqualFold (not ToLower) is required for Unicode simple folding.
func (a *directRequest) destination(path string, allow destKind) (bool, string) {
	parent, _ := parentDAVPath(path)
	name := path[len(parent)+1:]
	l, c := a.lookupItem(parent, true)
	if c != "" {
		return false, c
	}
	if !l.Self.Collection {
		return false, "invalid"
	}
	exists := false
	for _, it := range l.Children {
		if !strings.EqualFold(name, it.Name) {
			continue
		}
		// Only the exact source in this parent may change its spelling.
		// Keep scanning: DAV may have created another fold-equivalent name.
		if a.op == "rename" && name != it.Name && parent+"/"+it.Name == a.path {
			continue
		}
		if name != it.Name || allow == wantAbsent || it.Collection != (allow == allowFolder) {
			return false, "exists"
		}
		if it.Unavailable {
			return false, "offline"
		}
		exists = true
	}
	return exists, ""
}

func (a *directRequest) mkdirs(r *http.Request, path string) string {
	cur := a.root
	for _, part := range strings.Split(path[len(a.root)+1:], "/") {
		cur += "/" + part
		if c := a.checkWrite(r, "MKCOL", cur, ""); c != "" {
			return c
		}
		exists, c := a.destination(cur, allowFolder)
		if c != "" {
			return c
		}
		if exists {
			continue
		}
		if c := a.beforePublish(r); c != "" {
			return c
		}
		if a.auth.pool != nil {
			if st := a.poolMkcolLocked(cur, &a.auth, nil); st != 201 {
				if st == 405 {
					return "exists"
				}
				return directStatus(st)
			}
		} else {
			_, rel := splitDAVPath(cur)
			if err := a.core.FolderCreate(a.dirID, rel, nil); err != nil {
				return directStatus(httpStatusOf(err))
			}
		}
	}
	return ""
}

// writeMu serializes DAV mutations, but policy changes and drain can race
// with destination checks and pool planning. Recheck at the commit boundary.
func (a *directRequest) beforePublish(r *http.Request) string {
	if r.Context().Err() != nil {
		return "io"
	}
	if a.draining.Load() {
		return "offline"
	}
	if a.policy.Load().gen != a.auth.pol.gen || !a.auth.allowWriteDir(a.dirID) {
		return "readonly"
	}
	return ""
}

// overwrite is what destination found for a replace. Either way the core makes
// one commit: the path never goes through an absent state, and a create still
// refuses a name that appeared in the meantime.
func (a *directRequest) publish(r *http.Request, u *stagedUpload, overwrite bool) string {
	id := a.dirID
	_, rel := splitDAVPath(a.path)
	overwrite = overwrite && a.op == "replace"
	if p := a.auth.pool; p != nil {
		pl := a.poolPlanner(p)
		place, err := pl.UploadInGroup(rel, int64(u.size), "")
		if err != nil {
			return directStatus(poolWriteStatus(err))
		}
		// The member that holds the file takes the new version: no second copy elsewhere.
		overwrite = place.Existing()
		if overwrite && a.op != "replace" {
			return "exists"
		}
		if !overwrite {
			if st := a.poolEnsureUploadParent(pl, rel, place); st != 0 {
				return directStatus(st)
			}
		}
		id = place.Member.DirID
	}
	if c := a.beforePublish(r); c != "" {
		return c
	}
	res, err := a.core.Put(id, rel, u.path, !overwrite, nil)
	if err != nil {
		return directStatus(httpStatusOf(err))
	}
	if res.Size < 0 || uint64(res.Size) != u.size || res.SHA256 != u.sha {
		return "corrupt"
	}
	return ""
}

func (a *directRequest) rename(r *http.Request) string {
	if _, c := a.destination(a.to, wantAbsent); c != "" {
		return c
	}
	_, src := splitDAVPath(a.path)
	_, dst := splitDAVPath(a.to)
	id := a.dirID
	if p := a.auth.pool; p != nil {
		pl := a.poolPlanner(p)
		plan, err := pl.Move(src, dst, false)
		if err != nil {
			return directStatus(poolWriteStatus(err))
		}
		if plan.Folder || plan.DestExists || plan.Replace != nil {
			return "exists"
		}
		if st := a.poolEnsureParent(pl, dst, plan.Member); st != 0 {
			return directStatus(st)
		}
		id = plan.Member.DirID
	}
	if c := a.beforePublish(r); c != "" {
		return c
	}
	if err := a.core.MoveFileToFree(id, src, dst); err != nil {
		return directStatus(httpStatusOf(err))
	}
	a.meta.AfterMutation("MOVE", a.path, a.to, false)
	return ""
}

func (a *directRequest) remove(r *http.Request) string {
	_, rel := splitDAVPath(a.path)
	var err error
	if a.op == "rmdir" {
		if c := a.beforePublish(r); c != "" {
			return c
		}
		if p := a.auth.pool; p != nil {
			_, err = a.poolEngine().RemoveEmptyFolder(r.Context(), p, rel)
		} else {
			_, err = a.core.Rmdir(a.dirID, rel)
		}
	} else {
		id := a.dirID
		if p := a.auth.pool; p != nil {
			target, e := a.poolPlanner(p).File(rel)
			if e != nil {
				return directStatus(poolWriteStatus(e))
			}
			id = target.Member.DirID
		}
		if c := a.beforePublish(r); c != "" {
			return c
		}
		_, err = a.core.Delete(id, rel, false)
	}
	if err != nil {
		return directStatus(poolWriteStatus(err))
	}
	a.meta.AfterMutation("DELETE", a.path, "", false)
	return ""
}
