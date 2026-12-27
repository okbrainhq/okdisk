package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"okdisk/pool"
)

// Whole-pool operations of shared directories in the daemon (linux/SHARED-MODE-PLAN.md §3.7 and
// §3.8, Phase 4): rename, scheduled delete, restore, permanent delete and adding a disk; the
// comparison of the registry with the catalog when the daemon starts; the rebuild of a lost
// registry; capacity; and what the admin sees of a pool.
//
// The rules are in linux/pool (lifecycle.go, rebuild.go, capacity.go). Every operation is one
// atomic registry write followed by journal steps on the member directories, under the mutex of
// the pool that the WebDAV share, the user API and the admin mirror take for every write.

// ---------------- the catalog ----------------

// catalogFromStatus reads the directories of the core's `status`: live, in the bin and
// permanently deleted.
func catalogFromStatus(status map[string]any) pool.Catalog {
	kind, _ := status["kind"].(string)
	cat := pool.Catalog{Usable: boolField(status, "initialized") && kind == "authoritative"}
	for _, d := range asObjects(status["dirs"]) {
		cd := pool.CatalogDir{
			Generation: intField(d, "generation"), Stores: asStrings(d["stores"]), StoresOnline: int(intField(d, "stores_online")),
			Writable: boolField(d, "writable"), LatestUnknown: boolField(d, "latest_unknown"),
		}
		cd.ID, _ = d["id"].(string)
		cd.Name, _ = d["name"].(string)
		cd.State, _ = d["state"].(string)
		cat.Dirs = append(cat.Dirs, cd)
	}
	for _, d := range asObjects(status["trashed_dirs"]) {
		cd := pool.CatalogDir{Bin: true, Generation: intField(d, "deleted_generation"), DeletedAt: intField(d, "deleted_at")}
		cd.ID, _ = d["id"].(string)
		cd.Name, _ = d["name"].(string)
		cd.TrashID, _ = d["trash_id"].(string)
		cat.Dirs = append(cat.Dirs, cd)
	}
	for _, d := range asObjects(status["purged_dirs"]) {
		cd := pool.CatalogDir{Purged: true, Stores: asStrings(d["stores"])}
		cd.ID, _ = d["id"].(string)
		cd.Name, _ = d["name"].(string)
		cat.Dirs = append(cat.Dirs, cd)
	}
	for _, s := range asObjects(status["stores"]) {
		cs := pool.CatalogStore{Online: boolField(s, "online")}
		cs.ID, _ = s["id"].(string)
		cs.Path, _ = s["path"].(string)
		cs.Reason, _ = s["reason"].(string)
		cat.Stores = append(cat.Stores, cs)
	}
	for _, d := range asObjects(status["forgotten_dirs"]) {
		fd := pool.ForgottenDir{Stores: asStrings(d["stores"]), Generation: intField(d, "generation"), ForgottenAt: intField(d, "forgotten_at")}
		fd.ID, _ = d["id"].(string)
		fd.Name, _ = d["name"].(string)
		cat.Forgotten = append(cat.Forgotten, fd)
	}
	return cat
}

func (o *coreMemberOps) Catalog(ctx context.Context) (pool.Catalog, error) {
	status, err := o.pm.svc.Cli.RunWithOptions(RunOptions{Ctx: ctx, Timeout: 60 * time.Second}, "status")
	if err != nil {
		return pool.Catalog{}, opsError(err)
	}
	return catalogFromStatus(status), nil
}

// ---------------- start-up: bin groups, rebuild, comparison with the catalog ----------------

// loadBinGroups reads pool-bin.json. A file that cannot be used is left as it is; the bin then
// lists the items of an operation one by one instead of as one row.
func (pm *PoolManager) loadBinGroups() {
	pm.bin = pool.NewBinGroups(pool.BinGroupsPath(pm.svc.ServiceDir), AtomicWrite)
	if err := pm.bin.Load(); err != nil {
		pm.binErr = err
		log.Printf("ERROR okdisk.pools: %v. The file was left untouched; the bin lists the items of one operation on a "+
			"shared directory one by one until it is repaired or removed by hand", err)
	}
}

// syncBinGroups records the bin items of every journal entry (a daemon may have died between
// the journal write and the write of the link).
func (pm *PoolManager) syncBinGroups() {
	if pm.binErr != nil || pm.journalErr != nil {
		return
	}
	if err := pm.bin.Sync(pm.journal.Ops()); err != nil {
		log.Printf("WARNING okdisk.pools: the bin groups could not be brought up to date: %v", err)
	}
}

// anyUnsettled reports whether a pool's members may not be where its state wants them.
func (pm *PoolManager) anyUnsettled() bool {
	reg, err := pm.store.Snapshot()
	if err != nil {
		return false
	}
	for _, p := range reg.Pools {
		if pool.Unsettled(p) {
			return true
		}
	}
	return false
}

// tryRebuild rebuilds a lost registry from the catalog (plan §3.8 "Service directory lost").
// It runs when pools.json was missing at start, as soon as the catalog can be read: at start,
// on the reconciler's timer, when the admin lists the shared directories and before one is
// created. Without member directories in the catalog there is nothing to rebuild and no file
// is written. It reports whether a registry was written.
func (pm *PoolManager) tryRebuild(why string) bool {
	pm.rebuildMu.Lock()
	defer pm.rebuildMu.Unlock()
	if !pm.rebuildPending || pm.loadErr != nil || pm.journalErr != nil {
		return false
	}
	cat, err := pm.ops.Catalog(context.Background())
	if err != nil {
		if why == "start" {
			log.Printf("WARNING okdisk.pools: no pool registry and the catalog cannot be read (%v); it is looked at again later", err)
		}
		return false
	}
	if !cat.Usable {
		return false // nothing can be said yet: the catalog is not initialised or not authoritative
	}
	rebuilt, notes := pool.RebuildRegistry(cat.Dirs, time.Now().Unix())
	if len(rebuilt.Pools) == 0 {
		pm.rebuildPending = false
		return false
	}
	err = pm.store.Update(func(r *pool.Registry) error {
		if len(r.Pools) > 0 {
			return errors.New("the registry is not empty")
		}
		r.Pools = rebuilt.Pools
		return nil
	})
	if err != nil {
		log.Printf("ERROR okdisk.pools: the pool registry could not be rebuilt from the catalog: %v", err)
		return false
	}
	pm.rebuildPending = false
	review := 0
	for _, p := range rebuilt.Pools {
		if p.State == pool.StateNeedsReview {
			review++
		}
	}
	log.Printf("WARNING okdisk.pools: %s was missing; rebuilt %d shared directories from the catalog (%d need review). "+
		"Their settings are the defaults", pm.store.Path(), len(rebuilt.Pools), review)
	texts := make([]string, 0, len(notes))
	for _, n := range notes {
		log.Printf("INFO okdisk.pools: registry rebuild: %s %s%s", n.Pool, n.Dir, " "+n.Detail)
		texts = append(texts, strings.TrimSpace(n.Pool+" "+n.Detail))
	}
	pm.rebuilt = map[string]any{"at": time.Now().Unix(), "pools": len(rebuilt.Pools), "needs_review": review, "notes": texts}
	return true
}

// reconcileRegistry compares every pool of the registry with the catalog when the daemon
// starts (plan §3.8): it logs members that are missing, not healthy (for example `partial`
// after a rebuild that did not see all of a member's history) or not where the pool's state
// wants them, and brings the last kind in line (pool.Engine.Converge): a member of a deleted
// pool that is still live is deleted, a binned member of a live pool is restored.
func (pm *PoolManager) reconcileRegistry() {
	reg, err := pm.store.Snapshot()
	if err != nil || len(reg.Pools) == 0 {
		return
	}
	ctx := context.Background()
	cat, err := pm.ops.Catalog(ctx)
	if err != nil {
		log.Printf("WARNING okdisk.pools: the shared directories could not be compared with the catalog: %v", err)
		return
	}
	if !cat.Usable {
		log.Printf("WARNING okdisk.pools: the catalog is not initialised or not authoritative; %d shared directories are "+
			"compared with it once it is", len(reg.Pools))
		return
	}
	eng := pm.Engine()
	for _, p := range reg.Pools {
		for _, m := range p.Members {
			where := cat.Where(m.DirID)
			d, _ := cat.Dir(m.DirID)
			switch {
			case p.State == pool.StateLive && where != pool.WhereLive:
				log.Printf("WARNING okdisk.pools: shared directory %q (%s): member %d is not a live directory of the catalog (%s)", p.Name, p.ID, m.Seq, where)
			case p.State == pool.StateLive && d.State != "ok":
				log.Printf("WARNING okdisk.pools: shared directory %q (%s): member %d is in state %q", p.Name, p.ID, m.Seq, d.State)
			case p.State == pool.StateDeleted && where != pool.WhereBin:
				log.Printf("WARNING okdisk.pools: deleted shared directory %q (%s): member %d is not in the bin (%s)", p.Name, p.ID, m.Seq, where)
			}
		}
		if p.State == pool.StateNeedsReview {
			log.Printf("WARNING okdisk.pools: shared directory %q (%s) needs review: restore all of it or delete all of it on the admin site", p.Name, p.ID)
		}
		c := cat
		if _, err := eng.Converge(ctx, p.ID, &c); err != nil {
			log.Printf("WARNING okdisk.pools: shared directory %q (%s) could not be brought in line with the catalog: %v", p.Name, p.ID, err)
		}
	}
}

// ---------------- the operations ----------------

// usable answers why whole-pool operations cannot run, or nil.
func (pm *PoolManager) usable() *HTTPError {
	if pm.loadErr != nil || !pm.store.Loaded() || pm.journalErr != nil {
		return pm.unavailableError()
	}
	return nil
}

// plainDirNames returns the names of the live directories of the catalog, for the namespace
// shared by pool names and plain directory names.
func (pm *PoolManager) plainDirNames(ctx context.Context) ([]string, *HTTPError) {
	status, err := pm.svc.Cli.RunWithOptions(RunOptions{Ctx: ctx, Timeout: 60 * time.Second}, "status")
	if err != nil {
		return nil, CLIHTTPError(err)
	}
	var names []string
	for _, d := range asObjects(status["dirs"]) {
		if name, _ := d["name"].(string); name != "" {
			names = append(names, name)
		}
	}
	return names, nil
}

// lifecycleResult is the answer of a whole-pool operation. before is the pool as it was, for
// the member seqs of a pool that is gone afterwards. Member directory ids appear only when
// admin is set.
func (pm *PoolManager) lifecycleResult(id string, before *pool.Pool, res *pool.LifecycleResult, admin bool) map[string]any {
	out := map[string]any{"ok": true, "id": id, "mode": "shared", "pending_members": res.Pending}
	p := res.Pool
	switch {
	case res.Removed:
		out["state"], out["removed"] = "purged", true
		if before != nil {
			out["name"] = before.Name
		}
	case p != nil:
		out["name"], out["state"], out["members"] = p.Name, string(p.State), len(p.Members)
		if p.DeletedAt != nil {
			out["deleted_at"] = *p.DeletedAt
		}
	}
	seqs := p
	if seqs == nil {
		seqs = before
	}
	ops := make([]map[string]any, 0, len(res.Ops))
	for _, op := range res.Ops {
		ops = append(ops, opView(op, seqs, admin))
	}
	out["operations"] = ops
	if len(res.Warnings) > 0 {
		out["warnings"] = res.Warnings
	}
	if res.Deferred != nil {
		// The registry holds the change; the reconciler carries it on. The cause may name paths
		// of the service directory, so it goes to the log.
		log.Printf("WARNING okdisk.pools: shared directory %s: the operation is recorded but could not be carried on now: %v", id, res.Deferred)
		out["deferred"] = "the change is recorded; the daemon completes it on its next pass"
	}
	return out
}

// Rename renames a live shared directory (plan §3.7 "Rename").
func (pm *PoolManager) Rename(ctx context.Context, id, name string, admin bool) (map[string]any, *HTTPError) {
	if herr := pm.usable(); herr != nil {
		return nil, herr
	}
	if _, err := CheckArg(name, "name"); err != nil {
		return nil, CLIHTTPError(err)
	}
	if err := pool.ValidatePoolName(name); err != nil {
		return nil, poolHTTPError(err)
	}
	pm.createMu.Lock()
	defer pm.createMu.Unlock()
	names, herr := pm.plainDirNames(ctx)
	if herr != nil {
		return nil, herr
	}
	unlock := pm.store.Lock(id)
	defer unlock()
	res, err := pm.Engine().RenamePool(ctx, id, name, names)
	if err != nil {
		return nil, poolHTTPError(err)
	}
	out := pm.lifecycleResult(id, nil, res, admin)
	out["old_name"] = res.OldName
	return out, nil
}

// Delete schedules the delete of a shared directory (plan §3.7 "Delete"): it is gone from every
// surface at once and its members go into the bin.
func (pm *PoolManager) Delete(ctx context.Context, id string, admin bool) (map[string]any, *HTTPError) {
	if herr := pm.usable(); herr != nil {
		return nil, herr
	}
	unlock := pm.store.Lock(id)
	defer unlock()
	res, err := pm.Engine().DeletePool(ctx, id)
	if err != nil {
		return nil, poolHTTPError(err)
	}
	out := pm.lifecycleResult(id, nil, res, admin)
	trash := []string{}
	if res.Pool != nil {
		for _, m := range res.Pool.Members {
			if m.TrashID != "" {
				trash = append(trash, m.TrashID)
			}
		}
	}
	out["trash_ids"] = trash
	return out, nil
}

// Restore brings a deleted shared directory back (plan §3.7 "Restore"), under its own name or
// under name. Like the restore of a plain directory it never takes a name that is in use: the
// answer is then 409 `conflict` with a `suggested_name`.
func (pm *PoolManager) Restore(ctx context.Context, id, name string) (map[string]any, *HTTPError) {
	if herr := pm.usable(); herr != nil {
		return nil, herr
	}
	if name != "" {
		if _, err := CheckArg(name, "name"); err != nil {
			return nil, CLIHTTPError(err)
		}
	}
	pm.createMu.Lock()
	defer pm.createMu.Unlock()
	names, herr := pm.plainDirNames(ctx)
	if herr != nil {
		return nil, herr
	}
	unlock := pm.store.Lock(id)
	defer unlock()
	res, err := pm.Engine().RestorePool(ctx, id, name, names)
	if err != nil {
		var clash *pool.NameClashError
		if errors.As(err, &clash) {
			he := NewHTTPError(409, "conflict", "a restore never takes a name that is in use: "+clash.Error()+
				`; restore it under another name ("name")`, nil)
			he.Extra["suggested_name"] = pool.FallbackName(clash.Name, id)
			return nil, he
		}
		return nil, poolHTTPError(err)
	}
	out := pm.lifecycleResult(id, nil, res, true)
	if res.Pool != nil && res.Pool.Name != res.OldName {
		out["old_name"] = res.OldName
	}
	return out, nil
}

// Purge deletes a deleted shared directory permanently (plan §3.7 "Permanent delete").
func (pm *PoolManager) Purge(ctx context.Context, id string) (map[string]any, *HTTPError) {
	if herr := pm.usable(); herr != nil {
		return nil, herr
	}
	unlock := pm.store.Lock(id)
	defer unlock()
	var was *pool.Pool
	if reg, err := pm.store.Snapshot(); err == nil {
		was = reg.Pool(id)
	}
	res, err := pm.Engine().PurgePool(ctx, id)
	if err != nil {
		return nil, poolHTTPError(err)
	}
	return pm.lifecycleResult(id, was, res, true), nil
}

// AddMember adds a store to a live shared directory (plan §3.7 "Add a disk").
func (pm *PoolManager) AddMember(ctx context.Context, id, storeID string) (map[string]any, *HTTPError) {
	if herr := pm.usable(); herr != nil {
		return nil, herr
	}
	doc, err := pm.svc.Cli.RunWithOptions(RunOptions{Ctx: ctx, Timeout: 60 * time.Second}, "insights")
	if err != nil {
		return nil, CLIHTTPError(err)
	}
	stores, _ := insightsStores(doc)
	unlock := pm.store.Lock(id)
	defer unlock()
	res, err := pm.Engine().AddMember(ctx, id, pool.AddMemberRequest{StoreID: storeID, Stores: stores})
	if err != nil {
		var ce *pool.CreateError
		if errors.As(err, &ce) {
			he := poolHTTPError(ce.Err)
			he.Message = "could not add the store: " + ce.Error()
			left := make([]map[string]any, len(ce.Leftovers))
			for i, l := range ce.Leftovers {
				left[i] = map[string]any{"dir": l.DirID, "trash_id": l.TrashID, "error": l.Err.Error()}
			}
			he.Extra["leftover_members"] = left
			return nil, he
		}
		return nil, poolHTTPError(err)
	}
	out := pm.lifecycleResult(id, nil, res, true)
	out["member"] = map[string]any{"seq": res.Member.Seq, "store": storeID, "dir": res.Member.DirID}
	return out, nil
}

// ---------------- files routes: rename and delete of the shared directory itself ----------------

// poolRenameDir is PATCH /v1/dirs/<pool> {"name"}.
func (fc *filesContext) poolRenameDir(w http.ResponseWriter, r *http.Request, p *pool.Pool) {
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
	res, herr := fc.svc.Pools.Rename(r.Context(), p.ID, name, false)
	if herr != nil {
		WriteHTTPError(w, herr, fc.baseHeaders)
		return
	}
	WriteJSON(w, 200, res, nil, fc.baseHeaders)
}

// poolDeleteDir is DELETE /v1/dirs/<pool>.
func (fc *filesContext) poolDeleteDir(w http.ResponseWriter, r *http.Request, p *pool.Pool) {
	res, herr := fc.svc.Pools.Delete(r.Context(), p.ID, false)
	if herr != nil {
		WriteHTTPError(w, herr, fc.baseHeaders)
		return
	}
	WriteJSON(w, 200, res, nil, fc.baseHeaders)
}

// ---------------- capacity ----------------

// capacity is GET /v1/dirs/<pool>/capacity (plan §3.7 "Capacity"). Every member is asked with
// the core's `capacity DIR …`, the command a plain directory answers this route with; the room
// on each store is the value placement decides on (the probe's available bytes, which is what
// `insights` reports for the store) minus the pool's reserve. The rules are pool.PoolCapacity.
func (pm *PoolManager) capacity(p *pool.Pool, writeScratch int64) (map[string]any, *HTTPError) {
	retry := map[string]string{"Retry-After": fmt.Sprint(pool.RetryAfterSeconds)}
	active := pool.ActiveMembers(p.Members)
	ids := make([]string, len(active))
	for i, m := range active {
		ids[i] = m.DirID
	}
	var facts pool.Facts
	if len(ids) > 0 {
		var err error
		if facts, err = pm.ops.Probe(context.Background(), pool.ProbeRequest{MemberIDs: ids, Args: pool.PathProbeArgs("")}); err != nil {
			return nil, NewHTTPError(503, "capacity_unavailable", "could not query the capacity of the shared directory", retry)
		}
	}
	members := make([]pool.MemberCapacity, 0, len(p.Members))
	for _, m := range pool.BinnedMembers(p.Members) {
		members = append(members, pool.MemberCapacity{Seq: m.Seq}) // still in the bin: no room
	}
	draining := pm.journal.Draining(p.ID)
	for _, m := range active {
		mc := pool.MemberCapacity{Seq: m.Seq}
		if f, ok := facts.For(m.DirID); ok {
			// A member that is being drained takes nothing new: its room is not the pool's.
			mc.Usable, mc.StoreAvailableBytes = f.Usable() && !draining[m.DirID], f.AvailableBytes
		}
		queryCap := pm.queryCapacity
		if queryCap == nil {
			queryCap = func(dirID string, scratch int64) (map[string]any, *HTTPError) {
				return QueryCapacity(pm.svc, dirID, scratch)
			}
		}
		res, herr := queryCap(m.DirID, writeScratch)
		switch {
		case herr == nil:
			mc.TotalBytes, mc.FreeBytes, mc.AvailableBytes = intField(res, "total_bytes"), intField(res, "free_bytes"), intField(res, "available_bytes")
			mc.TotalFiles, mc.FreeFiles, mc.AvailableFiles = intField(res, "total_files"), intField(res, "free_files"), intField(res, "available_files")
			// A member whose store is away answers with zeros: it has no capacity now.
			mc.OK = mc.TotalBytes > 0
		case herr.Status == 501:
			return nil, herr
		}
		members = append(members, mc)
	}
	c := pool.PoolCapacity(members, p.Settings.ReserveBytes)
	answered := 0
	for _, m := range members {
		if m.OK {
			answered++
		}
	}
	if answered == 0 {
		return nil, NewHTTPError(503, "capacity_unavailable", "no store of the shared directory is available now", retry)
	}
	return map[string]any{
		"total_bytes": c.TotalBytes, "free_bytes": c.FreeBytes, "available_bytes": c.AvailableBytes,
		"total_files": c.TotalFiles, "free_files": c.FreeFiles, "available_files": c.AvailableFiles,
		"mode": "shared", "largest_file_bytes": c.LargestFileBytes,
		"members": c.Members, "members_available": c.MembersAvailable, "reserve_bytes": p.Settings.ReserveBytes,
	}, nil
}

// ---------------- admin views ----------------

// poolActions are the operations the admin can run on a pool in its state.
func poolActions(p *pool.Pool) []string {
	switch p.State {
	case pool.StateLive:
		return []string{"rename", "delete", "add_member"}
	case pool.StateDeleted:
		return []string{"restore", "purge"}
	case pool.StateNeedsReview:
		return []string{"restore", "delete"}
	}
	return []string{}
}

// poolSummary describes one pool of the registry, in any state.
func (pm *PoolManager) poolSummary(p *pool.Pool, cat pool.Catalog, catalogOK bool, served map[string]string) map[string]any {
	out := map[string]any{
		"id": p.ID, "name": p.Name, "mode": "shared", "replicas": 1, "state": string(p.State),
		"created": p.Created, "settings": p.Settings, "members": len(p.Members), "actions": poolActions(p),
	}
	if p.DeletedAt != nil {
		out["deleted_at"] = *p.DeletedAt
	}
	if p.State == pool.StateLive {
		if name, ok := served[p.ID]; ok {
			out["served_name"] = name
		} else if served != nil {
			out["served_name"] = nil // its name and its fallback name are both taken
		}
	}
	pending, waiting, stuck := 0, 0, 0
	for _, op := range pm.journal.Pending(p.ID) {
		pending++
		switch op.Status() {
		case pool.OpWaiting:
			waiting++
		case pool.OpStuck:
			stuck++
		}
	}
	out["pending_operations"], out["waiting_operations"], out["stuck_operations"] = pending, waiting, stuck
	if !catalogOK {
		return out
	}
	live, bin, missing, unhealthy := 0, 0, 0, 0
	for _, m := range p.Members {
		d, _ := cat.Dir(m.DirID)
		switch cat.Where(m.DirID) {
		case pool.WhereLive:
			live++
			if !d.Healthy() {
				unhealthy++
			}
		case pool.WhereBin:
			bin++
		default:
			missing++
		}
	}
	out["members_live"], out["members_in_bin"], out["members_missing"] = live, bin, missing
	if p.State == pool.StateLive {
		health := "ok"
		if bin > 0 || missing > 0 || unhealthy > 0 || len(pool.BinnedMembers(p.Members)) > 0 {
			health = "degraded"
		}
		out["health"] = health
	}
	return out
}

// servedNames maps every served pool to the name it is served under.
func servedNames(v *dirView) map[string]string {
	out := map[string]string{}
	for _, sp := range v.served {
		if !sp.Hidden {
			out[sp.Pool.ID] = sp.Name
		}
	}
	return out
}

// poolsView is GET /api/pools: every shared directory of the registry, in any state.
func (pm *PoolManager) poolsView(ctx context.Context) map[string]any {
	// A registry that was lost shows up here as soon as the catalog can be read (after a promote).
	if pm.tryRebuild("request") {
		pm.reconcileRegistry()
	}
	out := map[string]any{"registry": pm.statusView(), "journal": pm.journalView(), "pools": []map[string]any{}}
	reg := pm.registry()
	if reg == nil {
		return out
	}
	var cat pool.Catalog
	var served map[string]string
	status, err := pm.svc.Cli.RunWithOptions(RunOptions{Ctx: ctx, Timeout: 60 * time.Second}, "status")
	if err == nil {
		cat = catalogFromStatus(status)
		served = servedNames(pm.view(asObjects(status["dirs"])))
	} else {
		var ce *CliError
		if errors.As(err, &ce) {
			out["core_error"] = ce.Payload
		} else {
			out["core_error"] = map[string]any{"error": "cli_failed", "message": err.Error()}
		}
	}
	pools := make([]map[string]any, 0, len(reg.Pools))
	for _, p := range reg.Pools {
		pools = append(pools, pm.poolSummary(p, cat, err == nil, served))
	}
	sort.SliceStable(pools, func(a, b int) bool {
		na, _ := pools[a]["name"].(string)
		nb, _ := pools[b]["name"].(string)
		return na < nb
	})
	out["pools"] = pools
	return out
}

// poolDetail is GET /api/pools/<id>: one shared directory with every member (its store, usage
// and state), its capacity and its journal entries.
func (pm *PoolManager) poolDetail(ctx context.Context, id string) (map[string]any, *HTTPError) {
	if herr := pm.usable(); herr != nil {
		return nil, herr
	}
	reg := pm.registry()
	if reg == nil {
		return nil, pm.unavailableError()
	}
	p := reg.Pool(id)
	if p == nil {
		return nil, NewHTTPError(404, "not_found", "shared directory not found", nil)
	}
	status, err := pm.svc.Cli.RunWithOptions(RunOptions{Ctx: ctx, Timeout: 60 * time.Second}, "status")
	if err != nil {
		return nil, CLIHTTPError(err)
	}
	cat := catalogFromStatus(status)
	out := pm.poolSummary(p, cat, true, servedNames(pm.view(asObjects(status["dirs"]))))

	// Usage per member and the state of each store come from `insights`; without it the layout
	// still says where every member is.
	usage := map[string]map[string]any{}
	stores := map[string]map[string]any{}
	if doc, ierr := pm.svc.Cli.RunWithOptions(RunOptions{Ctx: ctx, Timeout: 60 * time.Second}, "insights"); ierr == nil {
		for _, d := range asObjects(doc["dirs"]) {
			if did, _ := d["id"].(string); did != "" {
				usage[did] = d
			}
		}
		for _, s := range asObjects(doc["stores"]) {
			if sid, _ := s["id"].(string); sid != "" {
				stores[sid] = s
			}
		}
	}
	owed := map[string][]string{}
	for _, op := range pm.journal.Pending(p.ID) {
		for _, s := range op.Steps {
			if s.State != pool.StepDone {
				owed[s.DirID] = append(owed[s.DirID], string(s.Action))
			}
		}
	}
	problems := []string{}
	layout := make([]map[string]any, 0, len(p.Members))
	for _, m := range sortedMembers(p.Members) {
		d, _ := cat.Dir(m.DirID)
		where := cat.Where(m.DirID)
		row := map[string]any{"seq": m.Seq, "dir": m.DirID, "where": where, "pending_steps": owed[m.DirID]}
		if row["pending_steps"] == nil {
			row["pending_steps"] = []string{}
		}
		if d.Name != "" {
			row["dir_name"] = d.Name
		}
		if m.TrashID != "" {
			row["trash_id"] = m.TrashID
		}
		health := "ok"
		switch where {
		case pool.WhereLive:
			row["state"], row["writable"], row["latest_unknown"] = d.State, d.Writable, d.LatestUnknown
			if len(d.Stores) > 0 {
				row["store"] = d.Stores[0]
				if s := stores[d.Stores[0]]; s != nil {
					row["store_path"], row["store_online"], row["store_writable"] = s["path"], boolField(s, "online"), boolField(s, "writable")
					if boolField(s, "online") {
						row["store_total_bytes"], row["store_available_bytes"] = intField(s, "total_bytes"), intField(s, "available_bytes")
					}
				} else {
					row["store_online"] = d.StoresOnline >= 1
				}
			}
			if u := usage[m.DirID]; u != nil {
				row["size_bytes"], row["file_count"] = intField(u, "size_bytes"), intField(u, "file_count")
				row["trash_bytes"], row["trash_file_count"] = intField(u, "trash_bytes"), intField(u, "trash_file_count")
			}
			switch {
			case d.StoresOnline < 1:
				health = "unavailable"
				if p.State == pool.StateLive {
					problems = append(problems, fmt.Sprintf("member %d: its store is not available", m.Seq))
				}
			case !d.Healthy():
				health = "degraded"
				problems = append(problems, fmt.Sprintf("member %d: the directory is in state %q", m.Seq, d.State))
			}
			if p.State == pool.StateDeleted {
				health = "pending_delete"
			}
		case pool.WhereBin:
			health = "in_bin"
			if p.State == pool.StateLive {
				health = "pending_restore"
				problems = append(problems, fmt.Sprintf("member %d: still in the bin; the shared directory is read-only until it is restored", m.Seq))
			}
		default:
			health = "missing"
			if p.State != pool.StatePurging {
				problems = append(problems, fmt.Sprintf("member %d: the directory is not in the catalog (%s)", m.Seq, where))
			}
		}
		row["health"] = health
		layout = append(layout, row)
	}
	out["layout"] = layout
	pm.addDiskViews(out, p, cat, layout)
	if p.State == pool.StateNeedsReview {
		problems = append(problems, "rebuilt from the catalog with some members live and some in the bin: restore all of it or delete all of it")
	}
	out["problems"] = problems

	if p.State == pool.StateLive {
		if c, herr := pm.capacity(p, pm.svc.GuardedWriteLimit(pm.svc.Config.Listener().MaxUploadBytes)); herr == nil {
			out["capacity"] = c
		} else {
			out["capacity"] = nil
		}
	}
	// Journal entries of this pool: what is pending, and the latest finished ones.
	ops := pm.journal.Ops()
	views := make([]map[string]any, 0)
	finished := 0
	for i := len(ops) - 1; i >= 0; i-- {
		if ops[i].Pool != p.ID {
			continue
		}
		if ops[i].Done() {
			if finished >= 20 {
				continue
			}
			finished++
		}
		views = append(views, opView(ops[i], p, true))
	}
	out["operations"] = views
	return out, nil
}

func sortedMembers(members []pool.Member) []pool.Member {
	out := append([]pool.Member(nil), members...)
	sort.SliceStable(out, func(a, b int) bool { return out[a].Seq < out[b].Seq })
	return out
}

// poolsAPI serves the admin routes below /api/pools/<id>.
func (a *AdminServer) poolsAPI(w http.ResponseWriter, method, rest string, body map[string]any) {
	if rest == "lost-files" || strings.HasPrefix(rest, "lost-files/") {
		a.poolLostFilesAPI(w, method, strings.TrimPrefix(rest, "lost-files"))
		return
	}
	id, action, _ := strings.Cut(rest, "/")
	if coreIDRe.MatchString(id) && a.poolDisksAPI(w, method, id, action, body) {
		return // forget and drain (pool_disks.go)
	}
	if !coreIDRe.MatchString(id) || strings.Contains(action, "/") {
		WriteHTTPError(w, NewHTTPError(404, "not_found", "not_found", nil), adminBaseHeaders)
		return
	}
	pm := a.svc.Pools
	ctx := context.Background()
	var res map[string]any
	var herr *HTTPError
	switch {
	case action == "" && method == http.MethodGet:
		res, herr = pm.poolDetail(ctx, id)
	case method != http.MethodPost:
		herr = NewHTTPError(404, "not_found", "not_found", nil)
	case action == "rename":
		var name string
		if name, herr = reqString(body, "name"); herr == nil {
			if pool.IsReservedName(name) {
				herr = reservedNameError()
			} else {
				res, herr = pm.Rename(ctx, id, name, true)
			}
		}
	case action == "delete":
		res, herr = pm.Delete(ctx, id, true)
	case action == "restore":
		name := ""
		if raw, has := body["name"]; has && raw != nil {
			s, ok := raw.(string)
			if !ok || s == "" {
				herr = NewHTTPError(400, "invalid_argument", "name must be a non-empty string", nil)
				break
			}
			name = s
		}
		res, herr = pm.Restore(ctx, id, name)
	case action == "purge":
		if confirmed, _ := body["confirm"].(bool); !confirmed {
			herr = NewHTTPError(400, "confirmation_required", "set confirm: true to permanently delete a shared directory", nil)
			break
		}
		res, herr = pm.Purge(ctx, id)
	case action == "members":
		var store string
		if store, herr = reqCoreID(body, "store"); herr == nil {
			res, herr = pm.AddMember(ctx, id, store)
		}
	default:
		herr = NewHTTPError(404, "not_found", "not_found", nil)
	}
	if herr != nil {
		WriteHTTPError(w, herr, adminBaseHeaders)
		return
	}
	WriteJSON(w, 200, res, nil, adminBaseHeaders)
}
