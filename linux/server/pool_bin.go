package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"time"

	"okdisk/pool"
)

// The bin of shared directories on the admin site (linux/SHARED-MODE-PLAN.md §3.7 "Bin").
//
// Bin items stay per member directory in the core. The admin never sees a member:
//
//   - an item of a member of a live shared directory is shown as an item of the shared
//     directory (`dir` is its id, `dir_name` its name);
//   - the items one journal entry created (a folder delete makes one on every member that held
//     part of the folder) are one row, restored or purged together. The link is kept in
//     pool-bin.json (pool.BinGroups), because the journal keeps finished entries only for a
//     while;
//   - the member directories of a deleted shared directory are one row for the shared
//     directory; restoring it is the pool restore, purging it the permanent delete;
//   - before a restore the conflict check runs across all members and answers `conflict`
//     instead of letting one path become live on two members.

// binRows rewrites the items of the core's `trash-list` for the admin (see above).
func (pm *PoolManager) binRows(ctx context.Context, items []map[string]any) []map[string]any {
	reg := pm.registry()
	if reg == nil {
		// The registry or the journal cannot be used: member items are not shown at all (what
		// they belong to is unknown), plain items are.
		kept := make([]map[string]any, 0, len(items))
		for _, it := range items {
			if name, _ := it["dir_name"].(string); !pool.IsReservedName(name) {
				kept = append(kept, it)
			}
		}
		return kept
	}
	if len(reg.Pools) == 0 {
		for _, it := range items {
			if name, _ := it["dir_name"].(string); pool.IsReservedName(name) {
				it["pool_member_unregistered"] = true
			}
		}
		return items
	}
	served := map[string]string{}
	if status, err := pm.svc.Cli.RunWithOptions(RunOptions{Ctx: ctx, Timeout: 60 * time.Second}, "status"); err == nil {
		served = servedNames(pm.view(asObjects(status["dirs"])))
	}
	nameOf := func(p *pool.Pool) string {
		if n, ok := served[p.ID]; ok {
			return n
		}
		return p.Name
	}
	rows := make([]map[string]any, 0, len(items))
	groupRow := map[string]map[string]any{}
	// What the binned members of each deleted pool hold, for its row.
	type sum struct {
		files, size int64
		unknown     bool
	}
	poolSums := map[string]*sum{}
	for _, it := range items {
		id, _ := it["id"].(string)
		dirID, _ := it["dir"].(string)
		kind, _ := it["kind"].(string)
		p, m, isMember := reg.PoolByMember(dirID)
		if !isMember {
			if name, _ := it["dir_name"].(string); pool.IsReservedName(name) {
				it["pool_member_unregistered"] = true
			}
			rows = append(rows, it)
			continue
		}
		if kind == "dir" {
			if p.State == pool.StateDeleted {
				s := poolSums[p.ID]
				if s == nil {
					s = &sum{}
					poolSums[p.ID] = s
				}
				s.files += intField(it, "files")
				s.size += intField(it, "size")
				s.unknown = s.unknown || boolField(it, "latest_unknown")
			}
			continue // the shared directory has one row of its own
		}
		if p.State != pool.StateLive || m.TrashID != "" {
			continue // comes back with the shared directory
		}
		var g *pool.BinGroup
		if pm.binErr == nil {
			if g = pm.bin.ByTrashID(id); g != nil && g.Pool != p.ID {
				g = nil
			}
		}
		if g == nil {
			it["dir"], it["dir_name"], it["mode"], it["member"] = p.ID, nameOf(p), "shared", m.Seq
			rows = append(rows, it)
			continue
		}
		row := groupRow[g.ID]
		if row == nil {
			row = map[string]any{
				"id": g.ID, "group": true, "dir": p.ID, "dir_name": nameOf(p), "mode": "shared",
				"path": it["path"], "kind": kind, "operation": string(g.Kind),
				"deleted_at": int64(0), "files": int64(0), "size": int64(0), "latest_unknown": false,
				"items": 0, "trash_ids": []string{}, "members": []int{}, "pending_members": 0,
			}
			if op := pm.journal.Get(g.ID); op != nil {
				row["pending_members"] = op.PendingSteps()
			}
			groupRow[g.ID] = row
			rows = append(rows, row)
		}
		row["items"] = row["items"].(int) + 1
		row["trash_ids"] = append(row["trash_ids"].([]string), id)
		row["members"] = append(row["members"].([]int), m.Seq)
		row["files"] = satAdd(row["files"].(int64), intField(it, "files"))
		row["size"] = satAdd(row["size"].(int64), intField(it, "size"))
		if at := intField(it, "deleted_at"); at > row["deleted_at"].(int64) {
			row["deleted_at"] = at
		}
		if boolField(it, "latest_unknown") {
			row["latest_unknown"] = true
		}
	}
	for _, row := range groupRow {
		sort.Ints(row["members"].([]int))
	}
	// One row per deleted shared directory.
	deleted := make([]*pool.Pool, 0)
	for _, p := range reg.Pools {
		if p.State == pool.StateDeleted {
			deleted = append(deleted, p)
		}
	}
	sort.SliceStable(deleted, func(a, b int) bool {
		return deleted[a].DeletedAt != nil && deleted[b].DeletedAt != nil && *deleted[a].DeletedAt > *deleted[b].DeletedAt
	})
	for _, p := range deleted {
		inBin := 0
		for _, m := range p.Members {
			if m.TrashID != "" {
				inBin++
			}
		}
		row := map[string]any{
			"id": p.ID, "dir": p.ID, "dir_name": p.Name, "path": "", "kind": "dir", "mode": "shared",
			"pool_state": string(p.State), "members": len(p.Members), "members_in_bin": inBin,
			"pending_members": len(p.Members) - inBin, "files": int64(0), "size": int64(0), "latest_unknown": false,
		}
		if p.DeletedAt != nil {
			row["deleted_at"] = *p.DeletedAt
		}
		if s := poolSums[p.ID]; s != nil {
			row["files"], row["size"], row["latest_unknown"] = s.files, s.size, s.unknown
		}
		rows = append(rows, row)
	}
	return rows
}

// binTarget is what a bin item id names for a restore or a purge.
type binTarget struct {
	// kind: "plain" (the core answers), "pool" (a deleted shared directory), "items" (bin
	// items of a live shared directory: one, or the items of one group).
	kind  string
	pool  *pool.Pool
	group string // the id of the group, "" for a single item
	items []pool.BinItem
	row   map[string]any // the item as `trash-list` reported it (plain and single items)
}

func (pm *PoolManager) trashList(ctx context.Context) ([]map[string]any, *HTTPError) {
	res, err := pm.svc.Cli.RunWithOptions(RunOptions{Ctx: ctx, Timeout: 120 * time.Second}, "trash-list")
	if err != nil {
		return nil, CLIHTTPError(err)
	}
	if _, ok := res["items"].([]any); !ok {
		return nil, NewHTTPError(500, "cli_bad_output", "core trash-list did not return items", nil)
	}
	return asObjects(res["items"]), nil
}

// resolveBin finds what a bin item id names. Fails closed whenever the registry or journal is
// unavailable or a pending rebuild has not yet checked the catalog.
func (pm *PoolManager) resolveBin(ctx context.Context, id string) (binTarget, *HTTPError) {
	if herr := pm.refuseUnknown(); herr != nil {
		return binTarget{}, herr
	}
	reg := pm.registry()
	if reg == nil {
		return binTarget{}, pm.unavailableError()
	}
	if len(reg.Pools) == 0 {
		return binTarget{kind: "plain"}, nil
	}
	if p := reg.Pool(id); p != nil {
		return binTarget{kind: "pool", pool: p}, nil
	}
	list, herr := pm.trashList(ctx)
	if herr != nil {
		return binTarget{}, herr
	}
	byID := make(map[string]map[string]any, len(list))
	for _, it := range list {
		if iid, _ := it["id"].(string); iid != "" {
			byID[iid] = it
		}
	}
	itemOf := func(it map[string]any) pool.BinItem {
		bi := pool.BinItem{Kind: pool.KindFile}
		bi.TrashID, _ = it["id"].(string)
		bi.DirID, _ = it["dir"].(string)
		bi.Path, _ = it["path"].(string)
		if kind, _ := it["kind"].(string); kind == "folder" {
			bi.Kind = pool.KindFolder
		}
		return bi
	}
	var g *pool.BinGroup
	if pm.binErr == nil {
		if g = pm.bin.Get(id); g == nil {
			g = pm.bin.ByTrashID(id)
		}
	}
	if g != nil {
		p := reg.Pool(g.Pool)
		if p == nil || p.State != pool.StateLive {
			return binTarget{}, NewHTTPError(409, "conflict", "the items belong to a shared directory that is not live; restore or delete the shared directory", nil)
		}
		t := binTarget{kind: "items", pool: p, group: g.ID}
		for _, gi := range g.Items {
			if it := byID[gi.TrashID]; it != nil {
				t.items = append(t.items, itemOf(it))
			}
		}
		if len(t.items) == 0 {
			return binTarget{}, NewHTTPError(404, "not_found", "bin item not found", nil)
		}
		return t, nil
	}
	it := byID[id]
	if it == nil {
		return binTarget{kind: "plain"}, nil // the core answers not_found
	}
	dirID, _ := it["dir"].(string)
	p, m, isMember := reg.PoolByMember(dirID)
	if !isMember {
		return binTarget{kind: "plain", row: it}, nil
	}
	if kind, _ := it["kind"].(string); kind == "dir" || p.State != pool.StateLive || m.TrashID != "" {
		return binTarget{}, NewHTTPError(409, "conflict",
			fmt.Sprintf("the item belongs to shared directory %q (%s); restore or delete the shared directory itself", p.Name, p.ID), nil)
	}
	return binTarget{kind: "items", pool: p, items: []pool.BinItem{itemOf(it)}, row: it}, nil
}

// binRestore is POST /admin/bin/restore for an id that names something of a shared directory.
// handled is false for a plain item: the core restores it.
func (pm *PoolManager) binRestore(ctx context.Context, id, name string) (res map[string]any, handled bool, herr *HTTPError) {
	t, herr := pm.resolveBin(ctx, id)
	if herr != nil {
		return nil, true, herr
	}
	switch t.kind {
	case "pool":
		res, herr = pm.Restore(ctx, id, name)
		return res, true, herr
	case "items":
		unlock := pm.store.Lock(t.pool.ID)
		defer unlock()
		p, herr := pm.livePool(t.pool.ID)
		if herr != nil {
			return nil, true, herr
		}
		restored, err := pm.Engine().RestoreBinItems(ctx, p, t.items, t.group)
		if err != nil {
			he := poolHTTPError(err)
			if len(restored) > 0 {
				he.Extra["restored"] = restored
				log.Printf("WARNING okdisk.pools: restore of bin row %s of shared directory %s stopped after %d of %d items: %v", id, p.ID, len(restored), len(t.items), err)
			}
			return nil, true, he
		}
		return map[string]any{"ok": true, "id": id, "dir": p.ID, "mode": "shared", "group": t.group != "",
			"path": t.items[0].Path, "kind": string(t.items[0].Kind), "restored": restored}, true, nil
	}
	// A plain directory never comes back under the name of a live shared directory: both kinds
	// share one namespace, and the core does not know about shared directories.
	if t.row != nil {
		if kind, _ := t.row["kind"].(string); kind == "dir" {
			dirName, _ := t.row["dir_name"].(string)
			if herr := pm.checkPlainDirName(dirName); herr != nil && herr.Status == 409 {
				return nil, true, NewHTTPError(409, "conflict", "a shared directory named that exists; a restore never takes a name that is in use", nil)
			}
		}
	}
	return nil, false, nil
}

// binPurge is POST /admin/bin/purge for an id that names something of a shared directory.
func (pm *PoolManager) binPurge(ctx context.Context, id string) (res map[string]any, handled bool, herr *HTTPError) {
	t, herr := pm.resolveBin(ctx, id)
	if herr != nil {
		return nil, true, herr
	}
	switch t.kind {
	case "pool":
		res, herr = pm.Purge(ctx, id)
		return res, true, herr
	case "items":
		unlock := pm.store.Lock(t.pool.ID)
		defer unlock()
		purged, err := pm.Engine().PurgeBinItems(ctx, t.pool, t.items)
		if err != nil {
			he := poolHTTPError(err)
			if len(purged) > 0 {
				he.Extra["purged"] = purged
			}
			return nil, true, he
		}
		return map[string]any{"ok": true, "id": id, "dir": t.pool.ID, "mode": "shared", "group": t.group != "", "purged": purged}, true, nil
	}
	return nil, false, nil
}

// binEmptyPrepare runs before `trash-empty`: every deleted shared directory is deleted
// permanently through its own path (so that the registry follows), and the empty is refused
// while it would remove something a shared directory still needs and the bin does not show.
func (pm *PoolManager) binEmptyPrepare(ctx context.Context) (purged int, herr *HTTPError) {
	if herr := pm.refuseUnknown(); herr != nil {
		return 0, herr
	}
	reg := pm.registry()
	if reg == nil {
		return 0, pm.unavailableError()
	}
	if len(reg.Pools) == 0 {
		return 0, nil
	}
	for _, p := range reg.Pools {
		switch {
		case p.State == pool.StateNeedsReview:
			return 0, NewHTTPError(409, "conflict", fmt.Sprintf("shared directory %q (%s) needs review first: some of its members are in the bin", p.Name, p.ID), nil)
		case p.State == pool.StateLive && len(pool.BinnedMembers(p.Members)) > 0:
			return 0, NewHTTPError(409, "conflict", fmt.Sprintf("shared directory %q (%s) is still being restored from the bin", p.Name, p.ID), nil)
		}
	}
	for _, p := range reg.Pools {
		if p.State != pool.StateDeleted {
			continue
		}
		if _, herr := pm.Purge(ctx, p.ID); herr != nil {
			return purged, herr
		}
		purged++
	}
	return purged, nil
}

// binEmptyDone forgets the bin groups after the bin was emptied.
func (pm *PoolManager) binEmptyDone() {
	if pm.binErr != nil {
		return
	}
	if err := pm.bin.Prune(func(*pool.BinGroup, pool.BinGroupItem) bool { return false }); err != nil {
		log.Printf("WARNING okdisk.pools: the bin groups could not be cleared: %v", err)
	}
}

// binBrowse is GET /admin/bin/ID/browse for a row of a shared directory: the union of the
// members' bin items, folders merged. handled is false for a plain item.
func (pm *PoolManager) binBrowse(ctx context.Context, id, path string) (res map[string]any, handled bool, herr *HTTPError) {
	reg := pm.registry()
	if reg == nil || len(reg.Pools) == 0 {
		return nil, false, nil
	}
	var p *pool.Pool
	var trashIDs []string
	incomplete := false
	if p = reg.Pool(id); p != nil {
		if p.State != pool.StateDeleted {
			return nil, true, NewHTTPError(404, "not_found", "bin item not found", nil)
		}
		for _, m := range sortedMembers(p.Members) {
			if m.TrashID != "" {
				trashIDs = append(trashIDs, m.TrashID)
			} else {
				incomplete = true // a member that is away has not reached the bin yet
			}
		}
	} else {
		t, herr := pm.resolveBin(ctx, id)
		if herr != nil {
			return nil, true, herr
		}
		if t.kind != "items" {
			return nil, false, nil
		}
		p = t.pool
		for _, it := range t.items {
			trashIDs = append(trashIDs, it.TrashID)
		}
	}
	merged := map[string]map[string]any{}
	var names []string
	var first map[string]any
	var lastErr error
	for _, tid := range trashIDs {
		args := []string{tid}
		if path != "" {
			args = append(args, path)
		}
		one, err := pm.svc.Cli.RunWithOptions(RunOptions{Ctx: ctx, Timeout: 60 * time.Second}, "trash-browse", args...)
		if err != nil {
			var ce *CliError
			if errors.As(err, &ce) && ce.Code == "not_found" {
				continue // this member holds nothing at the path
			}
			lastErr = err
			incomplete = true
			continue
		}
		if first == nil {
			first = one
		}
		for _, e := range asObjects(one["entries"]) {
			name, _ := e["name"].(string)
			if have, ok := merged[name]; ok {
				if k, _ := have["kind"].(string); k == "folder" {
					continue // folders merge
				}
				continue // a file listed twice: the lowest seq wins, as for reads
			}
			merged[name] = e
			names = append(names, name)
		}
	}
	if first == nil {
		if lastErr != nil {
			return nil, true, CLIHTTPError(lastErr)
		}
		return nil, true, NewHTTPError(404, "not_found", "bin item or folder not found", nil)
	}
	sort.Strings(names)
	entries := make([]map[string]any, 0, len(names))
	for _, n := range names {
		entries = append(entries, merged[n])
	}
	out := map[string]any{"id": id, "dir": p.ID, "dir_name": p.Name, "mode": "shared", "path": path,
		"entries": entries, "members": len(trashIDs), "incomplete": incomplete}
	for _, k := range []string{"kind", "original_path", "deleted_at"} {
		if v, ok := first[k]; ok {
			out[k] = v
		}
	}
	return out, true, nil
}
