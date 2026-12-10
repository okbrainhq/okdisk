package dav

import (
	"errors"
	"net/http"
	"sort"
	"strconv"

	"okdisk/pool"
)

// Shared directories ("pools", linux/SHARED-MODE-PLAN.md) on the WebDAV surface.
//
// A pool is served as one top-level collection named after the pool. Its members are ordinary
// R=1 directories whose names contain '/', so no DAV path can address them and the root listing
// never shows them. This file resolves a pool path to the member that holds it ("resolve, then
// delegate") for PROPFIND, GET and HEAD. The writes are in pool_write.go.
//
// Everything that is read about a pool passes the hide filters of the pending-operation journal
// first (plan §3.3): what a pending delete is about to remove is not listed and not served.
//
// Access rules name the pool id. Member ids are never matched.

// PoolSource gives the server the pool registry, the per-pool write mutexes and the engine of
// journalled operations it shares with the other surfaces of the daemon. The standalone
// okdisk-dav has none and therefore serves no pools (plan §3.9).
type PoolSource interface {
	Snapshot() (*pool.Registry, error)
	// Lock takes the write mutex of one pool (pool.Locks) and returns its release.
	Lock(poolID string) (unlock func())
	// Engine returns the engine over the daemon's journal: the hide filters of pending steps,
	// the reconciler and the operations that span members (folder delete, folder rename, a move
	// over another member's file). It must use the same registry and mutexes as this source.
	Engine() *pool.Engine
}

// SetPools attaches the pool registry. Without one the server behaves exactly as before.
func (s *Server) SetPools(src PoolSource) {
	if src == nil {
		s.pools.Store(nil)
		return
	}
	s.pools.Store(&src)
}

// poolRegistry returns a snapshot of the registry, or nil when there is none to serve from (no
// source, or a registry that could not be loaded: its pools are then not served at all).
func (s *Server) poolRegistry() *pool.Registry {
	src := s.pools.Load()
	if src == nil {
		return nil
	}
	reg, err := (*src).Snapshot()
	if err != nil {
		return nil
	}
	return reg
}

// poolEngine returns the engine of the pool source, or nil without one.
func (s *Server) poolEngine() *pool.Engine {
	src := s.pools.Load()
	if src == nil {
		return nil
	}
	return (*src).Engine()
}

// plainTopNames returns the names of the plain top-level directories as the root listing shows
// them. It costs one catalog open and no proof.
func (s *Server) plainTopNames() ([]string, error) {
	lst, err := s.core.Lookup("/", true)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(lst.Children))
	for i, ch := range lst.Children {
		names[i] = ch.Name
	}
	return names, nil
}

// poolByTop resolves a top-level name to the live pool served under it; (nil, nil) means the
// name is not a pool. A pool whose name is also the name of a plain directory is served under
// its fallback name (plan §3.2), so the plain directory keeps the name.
func (s *Server) poolByTop(top string) (*pool.Pool, error) {
	reg := s.poolRegistry()
	if reg == nil || top == "" {
		return nil, nil
	}
	candidate := false
	for _, p := range reg.Pools {
		if p != nil && p.State == pool.StateLive && (p.Name == top || pool.FallbackName(p.Name, p.ID) == top) {
			candidate = true
			break
		}
	}
	if !candidate {
		return nil, nil
	}
	names, err := s.plainTopNames()
	if err != nil {
		return nil, err
	}
	for _, sp := range reg.ServedNames(names) {
		if !sp.Hidden && sp.Name == top {
			return sp.Pool, nil
		}
	}
	return nil, nil
}

// poolRootItems returns one collection item per served pool for the root listing.
func (s *Server) poolRootItems(plainNames []string) []Item {
	reg := s.poolRegistry()
	if reg == nil {
		return nil
	}
	var items []Item
	for _, sp := range reg.ServedNames(plainNames) {
		if sp.Hidden || !isValidDAVSegment(sp.Name) {
			continue
		}
		items = append(items, Item{
			Name: sp.Name, Path: "/" + sp.Name, DirID: sp.Pool.ID, Collection: true,
			MtimeSec: -1, Pool: true,
		})
	}
	return items
}

// rootDirIDs returns the ids an access rule can name at the root: the plain directories and the
// served pools. Member directories are left out, so a rule naming a member id grants nothing.
func (s *Server) rootDirIDs() ([]string, error) {
	doc, err := s.core.rawStatus()
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(doc.Dirs))
	names := make([]string, 0, len(doc.Dirs))
	for _, d := range doc.Dirs {
		if pool.IsReservedName(d.Name) {
			continue
		}
		ids = append(ids, d.ID)
		names = append(names, d.Name)
	}
	if reg := s.poolRegistry(); reg != nil {
		for _, sp := range reg.ServedNames(names) {
			if !sp.Hidden {
				ids = append(ids, sp.Pool.ID)
			}
		}
	}
	return ids, nil
}

// poolErr maps an error of the pool layer to the HTTP error the handlers work with.
func poolErr(err error) error {
	if err == nil {
		return nil
	}
	var he *HTTPError
	if errors.As(err, &he) {
		return err
	}
	if status, _, ok := pool.ErrorStatus(err); ok {
		return httpErr(status, err.Error())
	}
	return httpErr(500, err.Error())
}

func memberIDs(members []pool.Member) []string {
	active := pool.ActiveMembers(members)
	ids := make([]string, len(active))
	for i, m := range active {
		ids[i] = m.DirID
	}
	return ids
}

// poolItem builds the item of a pool path from what the pool holds there. DirID is the pool id,
// because that is what access rules are checked against; the member is kept separately.
func poolItem(p *pool.Pool, davPath, rel string, kind pool.PathKind, member string, available bool,
	file *pool.FileMeta, folder *pool.FolderMeta) Item {
	name := davPath
	if i := lastSlash(davPath); i >= 0 {
		name = davPath[i+1:]
	}
	it := Item{
		Name: name, Path: davPath, DirID: p.ID, RelPath: rel, Collection: kind == pool.KindFolder,
		MtimeSec: -1, Pool: true, PoolMember: member, Unavailable: !available,
	}
	if file != nil && kind == pool.KindFile {
		if file.Size >= 0 {
			it.Size = uint64(file.Size)
		}
		it.SHA256 = file.SHA256
		it.Generation = file.Generation
		it.HasMtime, it.MtimeSec = file.HasMtime, file.MtimeSec
	}
	if folder != nil && kind == pool.KindFolder {
		it.Generation = folder.Generation
		it.HasMtime, it.MtimeSec = folder.HasMtime, folder.MtimeSec
	}
	if !it.HasMtime {
		it.MtimeSec = -1
	}
	return it
}

func lastSlash(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '/' {
			return i
		}
	}
	return -1
}

// poolLocate resolves one pool path with a single probe.
func (s *Server) poolLocate(p *pool.Pool, rel string) (pool.Located, error) {
	args := pool.PathProbeArgs(rel)
	var facts pool.Facts
	// The facts and the hide filters are taken as one state (pool.Engine.StableHides): a read
	// holds no mutex, and a drain may be moving this very file.
	hides, err := s.poolEngine().StableHides(func() (err error) {
		facts, err = s.core.PoolProbe(memberIDs(p.Members), args)
		return err
	})
	if err != nil {
		return pool.Located{}, err
	}
	hides.FilterFacts(args, &facts)
	loc, err := pool.Locate(rel, p.Members, facts)
	if err != nil {
		return pool.Located{}, poolErr(err)
	}
	return loc, nil
}

// poolLookup is Core.Lookup for a path inside a pool: the union of the members. Files on an
// unavailable member are listed from the index (name, size, mtime) and marked Unavailable.
func (s *Server) poolLookup(p *pool.Pool, davPath, rel string, includeChildren bool) (*Listing, error) {
	if rel != "" && !pool.ValidPath(rel) {
		return nil, httpErr(400, "invalid path")
	}
	if !includeChildren {
		loc, err := s.poolLocate(p, rel)
		if err != nil {
			return nil, err
		}
		if loc.Kind == pool.KindNone {
			return nil, httpErr(404, "not found")
		}
		return &Listing{Self: poolItem(p, davPath, rel, loc.Kind, loc.Member.DirID, loc.Available, loc.File, loc.Folder)}, nil
	}
	var lf pool.ListFacts
	hides, err := s.poolEngine().StableHides(func() (err error) {
		lf, err = s.core.PoolListFacts(memberIDs(p.Members), rel)
		return err
	})
	if err != nil {
		return nil, err
	}
	hides.FilterListFacts(rel, &lf)
	merged, err := pool.MergeListing(rel, p.Members, lf)
	if err != nil {
		return nil, poolErr(err)
	}
	loc := merged.Self
	if loc.Kind == pool.KindNone {
		return nil, httpErr(404, "not found")
	}
	lst := &Listing{Self: poolItem(p, davPath, rel, loc.Kind, loc.Member.DirID, loc.Available, loc.File, loc.Folder)}
	for _, e := range merged.Entries {
		if !isValidDAVSegment(e.Name) {
			return nil, httpErr(500, "invalid entry name")
		}
		childRel := e.Name
		if rel != "" {
			childRel = rel + "/" + e.Name
		}
		lst.Children = append(lst.Children, poolItem(p, joinDAVPath(davPath, e.Name), childRel, e.Kind, e.DirID, e.Available, e.File, e.Folder))
	}
	return lst, nil
}

// lookup is the pool-aware Core.Lookup every read path uses. known, when not nil, is the pool
// already resolved for this request's own path, which saves resolving it again.
func (s *Server) lookup(path string, includeChildren bool, known *reqAuth) (*Listing, error) {
	if path == "/" {
		lst, err := s.core.Lookup(path, includeChildren)
		if err != nil || !includeChildren {
			return lst, err
		}
		names := make([]string, len(lst.Children))
		for i, ch := range lst.Children {
			names[i] = ch.Name
		}
		if extra := s.poolRootItems(names); len(extra) > 0 {
			lst.Children = append(lst.Children, extra...)
			sort.SliceStable(lst.Children, func(a, b int) bool { return lst.Children[a].Name < lst.Children[b].Name })
		}
		return lst, nil
	}
	top, rel := splitDAVPath(path)
	var p *pool.Pool
	if known != nil && known.poolTop == top {
		p = known.pool
	} else {
		var err error
		if p, err = s.poolByTop(top); err != nil {
			return nil, err
		}
	}
	if p != nil {
		return s.poolLookup(p, path, rel, includeChildren)
	}
	return s.core.Lookup(path, includeChildren)
}

// poolAwareLookup lets the lock and If-header code look a resource up without knowing about
// pools.
type poolAwareLookup struct {
	s     *Server
	known *reqAuth
}

func (l poolAwareLookup) Lookup(path string, includeChildren bool) (*Listing, error) {
	return l.s.lookup(path, includeChildren, l.known)
}

// writeUnavailable answers 503 with the Retry-After the daemon uses for an offline store.
func writeUnavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", strconv.Itoa(pool.RetryAfterSeconds))
	writeStatus(w, 503)
}

func writePoolStatus(w http.ResponseWriter, err error) {
	if st := httpStatusOf(err); st == 503 {
		writeUnavailable(w)
	} else {
		writeStatus(w, st)
	}
}

// handlePoolRead serves GET and HEAD of a pool path: resolve the member, then delegate to the
// reader every plain directory uses, with the member's directory id. A file on an unavailable
// member answers 503 with Retry-After; bytes are never served from an unproven member.
func (s *Server) handlePoolRead(w http.ResponseWriter, r *http.Request, path string, trailing bool, head bool, auth *reqAuth) {
	p := auth.pool
	if !auth.allowReadDir(p.ID) {
		writeStatus(w, 403)
		return
	}
	_, rel := splitDAVPath(path)
	if rel == "" {
		writeStatus(w, 403) // the pool itself is a collection
		return
	}
	if !pool.ValidPath(rel) {
		writeStatus(w, 400)
		return
	}
	// Resolve, then open. Between the two a drain may move the file to another member and
	// delete it where it was found: when the open fails and the journal changed since the path
	// was resolved, the path is resolved again instead of answering for a file that only moved.
	var opened *OpenedFile
	for try := 1; ; try++ {
		seq := s.poolEngine().JournalSeq()
		loc, err := s.poolLocate(p, rel)
		if err != nil {
			writePoolStatus(w, err)
			return
		}
		switch {
		case loc.Kind == pool.KindNone:
			writeStatus(w, 404)
			return
		case loc.Kind == pool.KindFolder:
			writeStatus(w, 403)
			return
		case trailing:
			writeStatus(w, 404)
			return
		case !loc.Available:
			writeUnavailable(w)
			return
		}
		if opened, err = s.core.OpenFileIn(loc.Member.DirID, rel, path, !head); err == nil {
			break
		}
		if try >= poolReadTries || s.poolEngine().JournalSeq() == seq {
			writePoolStatus(w, err)
			return
		}
	}
	defer opened.CloseFDs()
	s.serveOpened(w, r, opened, trailing, head)
}

// poolReadTries bounds how often a read resolves its path again after the file moved under it.
const poolReadTries = 4
