package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"okdisk/dav"
	"okdisk/pool"
)

// Shared directories ("pools", linux/SHARED-MODE-PLAN.md) in the daemon.
//
// A pool is a set of ordinary R=1 core directories, one per store ("members"), presented as one
// top-level directory. This file holds the registry handle, pool creation, the hiding of member
// directories from every directory listing, the reads of pool paths on the user/admin files API
// and the routing of every files route that names a pool. The single-path writes are in
// pool_write.go. The pure rules live in linux/pool; the per-member facts come from the
// in-process bridge in linux/dav.
//
// Operations that span members (folder delete, rmdir, folder rename or move, a file move over a
// file on another disk) run through the journal in <service-dir>/pool-ops.json; that part is in
// pool_ops.go. Whole-pool operations (rename, scheduled delete, restore, permanent delete, add a
// disk), the registry rebuild and the admin views of a pool are in pool_lifecycle.go, the bin of
// shared directories in pool_bin.go.

// PoolManager is the daemon's pool layer.
type PoolManager struct {
	svc   *Service
	store *pool.Store
	// ops is how member directories are created, removed and inspected. Tests wrap it to
	// inject failures.
	ops pool.MemberOps

	loadErr error // why pools.json could not be used; nil when loaded

	// journal is the pending-operation journal (pool-ops.json). journalErr says why it could not
	// be used; pools are then not served at all, because its hide filters are unknown.
	journal    *pool.Journal
	journalErr error
	// hook is the crash-test hook of the engine (nil in production).
	hook func(point pool.HookPoint, op *pool.Op, step int) error
	// reconciler state
	reconcileEvery  time.Duration
	stopOnce        sync.Once
	stop            chan struct{}
	reconcileCtx    context.Context
	reconcileCancel context.CancelFunc
	reconcileDone   chan struct{}
	statsMu         sync.Mutex
	lastReconcile   time.Time

	// bin links the bin items one journal entry created (pool-bin.json). binErr says why the
	// file could not be used; the bin then lists such items one by one.
	bin    *pool.BinGroups
	binErr error

	// rebuild state: pools.json was missing when the daemon started, so the registry is rebuilt
	// from the catalog as soon as the catalog can be read (plan §3.8).
	rebuildMu      sync.Mutex
	rebuildPending bool
	rebuilt        map[string]any // what the last rebuild found; nil when none ran

	createMu sync.Mutex // one change of the namespace of shared directories at a time

	coreMu sync.Mutex
	core   *dav.Core

	warnMu sync.Mutex
	warned map[string]string // pool id -> name situation already logged

	// disk is what "forget lost disk" and "drain disk" need from the core (pool_disks.go).
	disk pool.DiskOps
	// queryCapacity overrides QueryCapacity per member in tests (nil in production).
	queryCapacity func(dirID string, writeScratch int64) (map[string]any, *HTTPError)
	// The runners of the drains that are moving files, by journal entry. drainRetry overrides
	// how long a runner waits before it tries again (tests).
	drainMu       sync.Mutex
	drains        map[string]*drainRunner
	drainsStopped bool
	drainRetry    time.Duration
}

func newPoolManager(svc *Service) *PoolManager {
	fence := &pool.Fence{}
	store := pool.NewStore(pool.RegistryPath(svc.ServiceDir), AtomicWrite)
	store.SetFence(fence)
	store.SetOuterLock(&svc.dataMu)
	journal := pool.NewJournal(pool.JournalPath(svc.ServiceDir), AtomicWrite)
	journal.SetFence(fence)
	rctx, rcancel := context.WithCancel(context.Background())
	pm := &PoolManager{
		svc:             svc,
		store:           store,
		warned:          map[string]string{},
		journal:         journal,
		stop:            make(chan struct{}),
		reconcileCtx:    rctx,
		reconcileCancel: rcancel,
	}
	pm.ops = &coreMemberOps{pm: pm}
	pm.disk = &coreMemberOps{pm: pm}
	pm.loadJournal()
	pm.loadBinGroups()
	if _, err := os.Stat(pm.store.Path()); errors.Is(err, os.ErrNotExist) {
		// No registry file: either there never was a shared directory, or the service directory
		// was lost. The catalog tells (pool_lifecycle.go, tryRebuild).
		pm.rebuildPending = true
	}
	if err := pm.store.Load(); err != nil {
		pm.loadErr = err
		if errors.Is(err, pool.ErrCorrupt) {
			log.Printf("ERROR okdisk.pools: %v. The file was left untouched and will not be overwritten; "+
				"shared directories are not served and cannot be created until it is repaired or removed by hand", err)
		} else {
			log.Printf("ERROR okdisk.pools: cannot load the pool registry: %v. Shared directories are not served", err)
		}
	} else if reg, _ := pm.store.Snapshot(); reg != nil && len(reg.Pools) > 0 {
		log.Printf("INFO okdisk.pools: loaded %d shared directories from %s", len(reg.Pools), pm.store.Path())
	}
	return pm
}

// Store returns the registry handle (the WebDAV share reads pools through it).
func (pm *PoolManager) Store() *pool.Store { return pm.store }

// registry returns a snapshot of the registry, or nil when the registry or the journal could not
// be loaded. Without the journal nobody knows what a pending delete hides, so nothing is served.
func (pm *PoolManager) registry() *pool.Registry {
	reg, err := pm.Snapshot()
	if err != nil {
		return nil
	}
	return reg
}

// statusView is what /api/status reports about the registry file.
func (pm *PoolManager) statusView() map[string]any {
	out := map[string]any{"path": pm.store.Path(), "loaded": pm.loadErr == nil}
	if pm.loadErr != nil {
		out["error"] = pm.loadErr.Error()
		out["corrupt"] = errors.Is(pm.loadErr, pool.ErrCorrupt)
	}
	if msg, fenced := pm.store.Fenced(); fenced {
		out["writes_refused"] = true
		out["write_error"] = msg
	}
	pm.rebuildMu.Lock()
	if pm.rebuildPending {
		out["rebuild_pending"] = true
	}
	if pm.rebuilt != nil {
		out["rebuilt"] = pm.rebuilt
	}
	pm.rebuildMu.Unlock()
	return out
}

func (pm *PoolManager) isRebuildPending() bool {
	pm.rebuildMu.Lock()
	p := pm.rebuildPending
	pm.rebuildMu.Unlock()
	return p
}

// refuseUnknown fails closed whenever the registry or journal is unloaded/corrupt or a pending
// registry rebuild has not yet run against a usable catalog.
func (pm *PoolManager) refuseUnknown() *HTTPError {
	if pm.loadErr != nil || !pm.store.Loaded() || pm.journalErr != nil {
		return pm.unavailableError()
	}
	if pm.isRebuildPending() {
		pm.tryRebuild("request")
		if pm.isRebuildPending() {
			return NewHTTPError(500, "pool_registry_unavailable",
				"the registry of shared directories has not been rebuilt from the catalog yet; refusing changes while ownership is unknown", nil)
		}
	}
	return nil
}

// unavailableError is the answer to a pool operation while the registry cannot be used.
func (pm *PoolManager) unavailableError() *HTTPError {
	if pm.loadErr == nil && pm.store.Loaded() && pm.journalErr != nil {
		return NewHTTPError(500, "pool_journal_unavailable", pm.journalErr.Error()+
			"; shared directories are not available until the journal file is repaired (it is never overwritten)", nil)
	}
	msg := "the pool registry is not loaded"
	if pm.loadErr != nil {
		msg = pm.loadErr.Error()
	}
	return NewHTTPError(500, "pool_registry_unavailable",
		msg+"; shared directories are not available until the registry file is repaired (it is never overwritten)", nil)
}

// bridge returns the in-process catalog handle used for probes and merged listings.
func (pm *PoolManager) bridge() *dav.Core {
	pm.coreMu.Lock()
	defer pm.coreMu.Unlock()
	if pm.core != nil {
		return pm.core
	}
	state := pm.svc.Cli.State
	real, err := filepath.EvalSymlinks(state)
	if err != nil {
		// No state directory yet: answer from the plain path now and resolve it next time.
		return dav.NewCore(state)
	}
	pm.core = dav.NewCore(real)
	return pm.core
}

// ---------------- member operations ----------------

// coreMemberOps implements pool.MemberOps for the daemon: probes and listings through the
// in-process bridge, everything that changes the catalog through okdiskctl.
type coreMemberOps struct {
	pm *PoolManager
}

// opsError keeps the core's error and adds the pool package's sentinel (ErrNotFound or
// ErrUnavailable) the pool layer decides on.
func opsError(err error) error {
	var ce *CliError
	if !errors.As(err, &ce) {
		return err
	}
	switch {
	case ce.Code == "not_found":
		return fmt.Errorf("%w: %w", pool.ErrNotFound, err)
	case unavailableCodes[ce.Code]:
		return fmt.Errorf("%w: %w", pool.ErrUnavailable, err)
	}
	return err
}

func (o *coreMemberOps) run(ctx context.Context, command string, args ...string) (map[string]any, error) {
	for _, a := range args {
		if _, err := CheckArg(a, "argument"); err != nil {
			return nil, err
		}
	}
	res, err := o.pm.svc.Cli.RunWithOptions(RunOptions{Ctx: ctx, Timeout: 120 * time.Second}, command, args...)
	if err != nil {
		return nil, opsError(err)
	}
	return res, nil
}

func (o *coreMemberOps) runID(ctx context.Context, key, command string, args ...string) (string, error) {
	res, err := o.run(ctx, command, args...)
	if err != nil {
		return "", err
	}
	id, _ := res[key].(string)
	if !pool.ValidID(id) {
		return "", &CliError{Code: "cli_bad_output", Msg: fmt.Sprintf("core %s did not return %s", command, key)}
	}
	return id, nil
}

func (o *coreMemberOps) Probe(ctx context.Context, req pool.ProbeRequest) (pool.Facts, error) {
	return o.pm.bridge().PoolProbe(req.MemberIDs, req.Args)
}

func (o *coreMemberOps) ListFacts(ctx context.Context, memberIDs []string, folder string) (pool.ListFacts, error) {
	return o.pm.bridge().PoolListFacts(memberIDs, folder)
}

func (o *coreMemberOps) DeleteFile(ctx context.Context, dirID, path string) (string, error) {
	return o.runID(ctx, "trash_id", "delete", dirID, path)
}

func (o *coreMemberOps) MoveFile(ctx context.Context, dirID, from, to string) error {
	_, err := o.run(ctx, "move", dirID, from, to)
	return err
}

func (o *coreMemberOps) CreateFolder(ctx context.Context, dirID, path string) error {
	_, err := o.run(ctx, "folder-create", dirID, path)
	return err
}

func (o *coreMemberOps) RemoveEmptyFolder(ctx context.Context, dirID, path string) (string, error) {
	res, err := o.run(ctx, "rmdir", dirID, path)
	if err != nil {
		return "", err
	}
	id, _ := res["trash_id"].(string)
	return id, nil
}

func (o *coreMemberOps) DeleteFolder(ctx context.Context, dirID, path string) (string, error) {
	return o.runID(ctx, "trash_id", "folder-delete", dirID, path)
}

func (o *coreMemberOps) RenameFolder(ctx context.Context, dirID, from, to string) error {
	_, err := o.run(ctx, "folder-rename", dirID, from, to)
	return err
}

func (o *coreMemberOps) CreateMember(ctx context.Context, name, storeID string) (string, error) {
	return o.runID(ctx, "id", "mkdir", name, "1", storeID)
}

func (o *coreMemberOps) RenameMember(ctx context.Context, dirID, name string) error {
	_, err := o.run(ctx, "dir-rename", dirID, name)
	return err
}

func (o *coreMemberOps) DeleteMember(ctx context.Context, dirID string) (string, error) {
	return o.runID(ctx, "trash_id", "dir-delete", dirID)
}

func (o *coreMemberOps) RestoreTrash(ctx context.Context, trashID string) error {
	_, err := o.run(ctx, "trash-restore", trashID)
	return err
}

func (o *coreMemberOps) PurgeTrash(ctx context.Context, trashID string) error {
	_, err := o.run(ctx, "trash-purge", trashID)
	return err
}

// ---------------- errors ----------------

// poolHTTPError maps an error of the pool layer or of the bridge to the API error contract.
func poolHTTPError(err error) *HTTPError {
	var he *HTTPError
	if errors.As(err, &he) {
		return he
	}
	retry := map[string]string{"Retry-After": strconv.Itoa(pool.RetryAfterSeconds)}
	var pe *pool.PlaceError
	if errors.As(err, &pe) {
		status, retryAfter, _ := pool.ErrorStatus(err)
		if retryAfter > 0 {
			return NewHTTPError(status, pe.Code(), pe.Error(), retry)
		}
		return NewHTTPError(status, pe.Code(), pe.Error(), nil)
	}
	var ce *CliError
	if errors.As(err, &ce) {
		return CLIHTTPError(ce)
	}
	var de *dav.HTTPError
	if errors.As(err, &de) {
		switch {
		case de.Status == 400:
			return NewHTTPError(400, "invalid_argument", "invalid request", nil)
		case de.Status == 404:
			return NewHTTPError(404, "not_found", "not found", nil)
		case de.Status == 503:
			return NewHTTPError(503, "unavailable", "the catalog is not available now", retry)
		}
		return NewHTTPError(500, "internal_error", "the catalog could not be read", nil)
	}
	switch {
	case errors.Is(err, pool.ErrFenced):
		return NewHTTPError(500, "pool_registry_unavailable", err.Error(), nil)
	case errors.Is(err, pool.ErrNotLoaded), errors.Is(err, pool.ErrCorrupt):
		return NewHTTPError(500, "pool_registry_unavailable", err.Error(), nil)
	case errors.Is(err, pool.ErrJournalWrite):
		// The cause may name paths of the service directory: it goes to the log, not to the client.
		log.Printf("ERROR okdisk.pools: %v", err)
		return NewHTTPError(500, "pool_journal_unavailable", "the journal of shared directories could not be written", nil)
	case errors.Is(err, pool.ErrJournalNotLoaded), errors.Is(err, pool.ErrJournalCorrupt), errors.Is(err, pool.ErrInvalidJournal):
		return NewHTTPError(500, "pool_journal_unavailable", err.Error(), nil)
	case pool.IsReplaced(err):
		return NewHTTPError(500, "pool_registry_unavailable", err.Error(), nil)
	case errors.Is(err, pool.ErrNameClash):
		return NewHTTPError(409, "exists", err.Error(), nil)
	case errors.Is(err, pool.ErrPoolState):
		return NewHTTPError(409, "conflict", err.Error(), nil)
	case errors.Is(err, pool.ErrInvalidName), errors.Is(err, pool.ErrInvalidArgument):
		return NewHTTPError(400, "invalid_argument", err.Error(), nil)
	case errors.Is(err, pool.ErrInsufficientStores):
		return NewHTTPError(503, "insufficient_stores", err.Error(), retry)
	case errors.Is(err, pool.ErrUnavailable):
		return NewHTTPError(503, "replica_unavailable", err.Error(), retry)
	case errors.Is(err, pool.ErrNotFound):
		return NewHTTPError(404, "not_found", err.Error(), nil)
	}
	return NewHTTPError(500, "internal_error", err.Error(), nil)
}

// poolReadOnlyError is the refusal of a files route a shared directory does not have. Every
// route of the files API has a handler for a shared directory today, so nothing answers with it;
// it stays as the fail-closed answer for a route added later without one.
func poolReadOnlyError(what string) *HTTPError {
	return NewHTTPError(403, "pool_read_only",
		"not available on a shared directory in this version: "+what, nil)
}

func reservedNameError() *HTTPError {
	return NewHTTPError(400, "invalid_argument",
		fmt.Sprintf("directory names starting with %q are reserved for shared directories", pool.ReservedPrefix), nil)
}

// checkPlainDirName is the daemon-side name rule for creating or renaming a plain directory: the
// reserved member prefix is refused, and so is the name of a live shared directory, because both
// kinds share one namespace (plan §3.2).
func (pm *PoolManager) checkPlainDirName(name string) *HTTPError {
	if pool.IsReservedName(name) {
		return reservedNameError()
	}
	if reg := pm.registry(); reg != nil {
		if p := reg.LivePoolByName(name); p != nil {
			return NewHTTPError(409, "exists", "a shared directory named that already exists", nil)
		}
	}
	return nil
}

// ---------------- classification of directory ids ----------------

type dirClass int

const (
	dirPlain         dirClass = iota // not a pool matter: the core answers
	dirPool                          // a live shared directory
	dirPoolNotServed                 // a shared directory that is deleted or under review
	dirMember                        // a member directory: never addressable
)

// classify says what a directory id in a files route names.
//
// A member is recognised by the registry and, independently of it, by its reserved name. The
// name test matters for the directories the registry does not (or not yet) list: a member whose
// roll-back failed, one created by a pool creation that is still running or was interrupted, and
// all of them when pools.json is corrupt or was lost. If the name cannot be read at all, the
// request is refused with the error of that read instead of being passed on.
func (pm *PoolManager) classify(dirID string) (dirClass, *pool.Pool, *HTTPError) {
	if reg := pm.registry(); reg != nil {
		if p := reg.Pool(dirID); p != nil {
			if p.State == pool.StateLive {
				return dirPool, p, nil
			}
			return dirPoolNotServed, p, nil
		}
		if _, _, ok := reg.PoolByMember(dirID); ok {
			return dirMember, nil, nil
		}
	}
	name, found, herr := pm.dirName(dirID)
	if herr != nil {
		return dirPlain, nil, herr
	}
	if found && pool.IsReservedName(name) {
		return dirMember, nil, nil
	}
	return dirPlain, nil, nil
}

// dirName looks the name of a directory up in the catalog: through the in-process bridge (one
// cheap catalog open) and, if that cannot read the catalog, through `status`, which may. An id
// the catalog does not know is found == false; the core then answers the request itself.
func (pm *PoolManager) dirName(dirID string) (name string, found bool, herr *HTTPError) {
	name, found, err := pm.bridge().DirName(dirID)
	if err == nil {
		return name, found, nil
	}
	status, serr := pm.svc.Cli.RunWithOptions(RunOptions{Timeout: 60 * time.Second}, "status")
	if serr != nil {
		return "", false, CLIHTTPError(serr)
	}
	for _, key := range []string{"dirs", "trashed_dirs", "purged_dirs"} {
		for _, d := range asObjects(status[key]) {
			if id, _ := d["id"].(string); id == dirID {
				name, _ := d["name"].(string)
				return name, true, nil
			}
		}
	}
	return "", false, nil
}

func asObjects(v any) []map[string]any {
	arr, _ := v.([]any)
	out := make([]map[string]any, 0, len(arr))
	for _, item := range arr {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func asStrings(v any) []string {
	arr, _ := v.([]any)
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// isMemberDir reports whether a catalog directory is a pool member: listed in the registry (in
// any pool state) or carrying the reserved name. The name test keeps members hidden even when
// the registry cannot be loaded or a creation was interrupted before the registry was written.
func isMemberDir(reg *pool.Registry, d map[string]any) bool {
	if name, _ := d["name"].(string); pool.IsReservedName(name) {
		return true
	}
	if reg != nil {
		if id, _ := d["id"].(string); id != "" {
			if _, _, ok := reg.PoolByMember(id); ok {
				return true
			}
		}
	}
	return false
}

// ---------------- directory listings ----------------

// dirView is the catalog's live directories as the daemon presents them: plain directories as the
// core reports them, members taken out, live pools added under the name they are served with.
type dirView struct {
	reg     *pool.Registry
	plain   []map[string]any
	members []map[string]any // hidden member directories
	served  []pool.ServedPool
	byID    map[string]map[string]any // every live directory of the catalog, by id
}

func (pm *PoolManager) view(dirs []map[string]any) *dirView {
	v := &dirView{reg: pm.registry(), byID: make(map[string]map[string]any, len(dirs))}
	var names []string
	for _, d := range dirs {
		if id, _ := d["id"].(string); id != "" {
			v.byID[id] = d
		}
		if isMemberDir(v.reg, d) {
			v.members = append(v.members, d)
			continue
		}
		v.plain = append(v.plain, d)
		if name, _ := d["name"].(string); name != "" {
			names = append(names, name)
		}
	}
	if v.reg != nil {
		v.served = v.reg.ServedNames(names)
		pm.logNameClashes(v.served)
	}
	return v
}

// logNameClashes logs once per pool and situation that a pool is served under its fallback name,
// or not at all, because its name is taken by a plain directory (plan §3.2).
func (pm *PoolManager) logNameClashes(served []pool.ServedPool) {
	pm.warnMu.Lock()
	defer pm.warnMu.Unlock()
	for _, sp := range served {
		state := ""
		switch {
		case sp.Hidden:
			state = "hidden"
		case sp.Fallback:
			state = "fallback:" + sp.Name
		}
		if pm.warned[sp.Pool.ID] == state {
			continue
		}
		pm.warned[sp.Pool.ID] = state
		switch {
		case sp.Hidden:
			log.Printf("WARNING okdisk.pools: shared directory %s (%q) is not served: its name and its fallback name %q are both used by plain directories",
				sp.Pool.ID, sp.Pool.Name, pool.FallbackName(sp.Pool.Name, sp.Pool.ID))
		case sp.Fallback:
			log.Printf("WARNING okdisk.pools: the name %q of shared directory %s is also used by a plain directory; the shared directory is served as %q",
				sp.Pool.Name, sp.Pool.ID, sp.Name)
		}
	}
}

func boolField(m map[string]any, key string) bool {
	b, _ := m[key].(bool)
	return b
}

func intField(m map[string]any, key string) int64 {
	n, _ := jsonInt(m[key])
	return n
}

// memberHealthy says whether a member directory is fully there according to `status`.
func memberHealthy(d map[string]any) bool {
	if d == nil {
		return false
	}
	state, _ := d["state"].(string)
	return state == "ok" && intField(d, "stores_online") >= 1 && !boolField(d, "latest_unknown")
}

// poolState is "ok", or "degraded" when a member is unavailable (plan §3.7): its store is away,
// it is not healthy, or it is still in the bin after a restore of the shared directory.
func (v *dirView) poolState(p *pool.Pool) string {
	if len(pool.BinnedMembers(p.Members)) > 0 {
		return "degraded"
	}
	for _, m := range pool.ActiveMembers(p.Members) {
		if !memberHealthy(v.byID[m.DirID]) {
			return "degraded"
		}
	}
	return "ok"
}

// poolEntry is how a pool appears among the directories: once, with "mode": "shared",
// replicas 1, a member count and a state.
func (v *dirView) poolEntry(sp pool.ServedPool) map[string]any {
	state := v.poolState(sp.Pool)
	return map[string]any{
		"id":             sp.Pool.ID,
		"name":           sp.Name,
		"mode":           "shared",
		"replicas":       1,
		"members":        len(sp.Pool.Members),
		"state":          state,
		"latest_unknown": state != "ok",
	}
}

// listEntries returns the plain directories (reduced to keys, or whole when keys is nil) and the
// served pools, ordered by name like the core orders its directories.
func (v *dirView) listEntries(keys []string, poolEntry func(pool.ServedPool) map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(v.plain)+len(v.served))
	for _, d := range v.plain {
		if keys != nil {
			out = append(out, pickFields(d, keys))
		} else {
			out = append(out, d)
		}
	}
	for _, sp := range v.served {
		if !sp.Hidden {
			out = append(out, poolEntry(sp))
		}
	}
	sort.SliceStable(out, func(a, b int) bool {
		na, _ := out[a]["name"].(string)
		nb, _ := out[b]["name"].(string)
		return na < nb
	})
	return out
}

// memberInfo describes a hidden member directory for the admin: which pool and seq it is.
func (v *dirView) memberInfo(d map[string]any, where string) map[string]any {
	out := make(map[string]any, len(d)+4)
	for k, val := range d {
		out[k] = val
	}
	out["where"] = where
	id, _ := d["id"].(string)
	name, _ := d["name"].(string)
	if v.reg != nil {
		if p, m, ok := v.reg.PoolByMember(id); ok {
			out["pool"], out["pool_name"], out["seq"], out["pool_state"] = p.ID, p.Name, m.Seq, string(p.State)
			return out
		}
	}
	if mn, err := pool.ParseMemberDirName(name); err == nil {
		out["pool"], out["pool_name"], out["seq"] = mn.PoolID, mn.PoolName, mn.Seq
	}
	out["unregistered"] = true
	return out
}

// groupStatus rewrites the core's `status` for the admin site: member directories leave dirs,
// trashed_dirs and purged_dirs and are listed under pool_members; every served pool appears once
// in dirs.
func (pm *PoolManager) groupStatus(core map[string]any) {
	v := pm.view(asObjects(core["dirs"]))
	stores := func(sp pool.ServedPool) (ids []string, online int64) {
		for _, m := range pool.ActiveMembers(sp.Pool.Members) {
			d := v.byID[m.DirID]
			if d == nil {
				continue
			}
			ids = append(ids, asStrings(d["stores"])...)
			online += intField(d, "stores_online")
		}
		return ids, online
	}
	core["dirs"] = v.listEntries(nil, func(sp pool.ServedPool) map[string]any {
		e := v.poolEntry(sp)
		ids, online := stores(sp)
		if ids == nil {
			ids = []string{}
		}
		e["stores"], e["stores_online"] = ids, online
		// Writable like a plain directory: every member is, and none is missing. With a member
		// away the rest of the shared directory still takes new files.
		writable := len(ids) > 0
		for _, m := range pool.ActiveMembers(sp.Pool.Members) {
			if d := v.byID[m.DirID]; d == nil || !boolField(d, "writable") {
				writable = false
			}
		}
		e["writable"] = writable
		return e
	})
	members := make([]map[string]any, 0, len(v.members))
	for _, d := range v.members {
		members = append(members, v.memberInfo(d, "live"))
	}
	for _, kw := range [][2]string{{"trashed_dirs", "bin"}, {"purged_dirs", "purged"}} {
		key, where := kw[0], kw[1]
		if _, ok := core[key]; !ok {
			continue
		}
		kept := make([]map[string]any, 0)
		for _, d := range asObjects(core[key]) {
			if isMemberDir(v.reg, d) {
				members = append(members, v.memberInfo(d, where))
			} else {
				kept = append(kept, d)
			}
		}
		core[key] = kept
	}
	sort.SliceStable(members, func(a, b int) bool {
		pa, _ := members[a]["pool_name"].(string)
		pb, _ := members[b]["pool_name"].(string)
		if pa != pb {
			return pa < pb
		}
		return intField(members[a], "seq") < intField(members[b], "seq")
	})
	core["pool_members"] = members
}

func satAdd(a, b int64) int64 {
	if b > 0 && a > MaxInt63-b {
		return MaxInt63
	}
	return a + b
}

// mergeSized merges lists of {key..., size_bytes, file_count} objects: entries with the same
// identity are summed, the result is ordered by size (then name) and cut to limit.
func mergeSized(lists [][]map[string]any, identity []string, sum []string, limit int) []map[string]any {
	index := map[string]int{}
	var out []map[string]any
	for _, list := range lists {
		for _, item := range list {
			key := ""
			for _, k := range identity {
				s, _ := item[k].(string)
				key += s + "\x00"
			}
			i, seen := index[key]
			if !seen {
				cp := make(map[string]any, len(item))
				for k, val := range item {
					cp[k] = val
				}
				for _, k := range sum {
					cp[k] = intField(item, k)
				}
				index[key] = len(out)
				out = append(out, cp)
				continue
			}
			for _, k := range sum {
				out[i][k] = satAdd(intField(out[i], k), intField(item, k))
			}
		}
	}
	sort.SliceStable(out, func(a, b int) bool {
		sa, sb := intField(out[a], "size_bytes"), intField(out[b], "size_bytes")
		if sa != sb {
			return sa > sb
		}
		na, _ := out[a][identity[0]].(string)
		nb, _ := out[b][identity[0]].(string)
		return na < nb
	})
	if len(out) > limit {
		out = out[:limit]
	}
	if out == nil {
		out = []map[string]any{}
	}
	return out
}

// groupInsights rewrites the core's `insights` so that a pool is shown once: its members are
// summed into one directory entry (per store and overall), and the largest-files lists name the
// pool instead of a member.
func (pm *PoolManager) groupInsights(core map[string]any) {
	dirs := asObjects(core["dirs"])
	v := pm.view(dirs)
	// member directory id -> the pool it is shown as
	shown := map[string]pool.ServedPool{}
	for _, sp := range v.served {
		if sp.Hidden {
			continue
		}
		for _, m := range pool.ActiveMembers(sp.Pool.Members) {
			shown[m.DirID] = sp
		}
	}

	byPool := map[string][]map[string]any{}
	for _, d := range v.members {
		id, _ := d["id"].(string)
		if sp, ok := shown[id]; ok {
			byPool[sp.Pool.ID] = append(byPool[sp.Pool.ID], d)
		}
	}
	poolEntry := func(sp pool.ServedPool) map[string]any {
		e := map[string]any{
			"id": sp.Pool.ID, "name": sp.Name, "mode": "shared", "replicas": 1,
			"members": len(sp.Pool.Members), "state": "ok",
		}
		var size, files, trashBytes, trashFiles, online int64
		stores := []string{}
		var tops, largest [][]map[string]any
		parts := byPool[sp.Pool.ID]
		if len(parts) < len(sp.Pool.Members) {
			e["state"] = "degraded" // a member is missing from the catalog, or still in the bin
		}
		for _, d := range parts {
			size = satAdd(size, intField(d, "size_bytes"))
			files = satAdd(files, intField(d, "file_count"))
			trashBytes = satAdd(trashBytes, intField(d, "trash_bytes"))
			trashFiles = satAdd(trashFiles, intField(d, "trash_file_count"))
			memberStores := asStrings(d["stores"])
			stores = append(stores, memberStores...)
			memberOnline := intField(d, "stores_online")
			online += memberOnline
			if st, _ := d["state"].(string); st != "ok" || memberOnline < 1 {
				e["state"] = "degraded"
			}
			tops = append(tops, asObjects(d["top_entries"]))
			largest = append(largest, asObjects(d["largest_files"]))
		}
		e["size_bytes"], e["replicated_bytes"], e["file_count"] = size, size, files
		e["trash_bytes"], e["trash_file_count"] = trashBytes, trashFiles
		e["stores"], e["stores_online"] = stores, online
		e["top_entries"] = mergeSized(tops, []string{"name", "kind"}, []string{"size_bytes", "file_count"}, 12)
		e["largest_files"] = mergeSized(largest, []string{"path"}, []string{"size_bytes"}, 10)
		return e
	}
	merged := v.listEntries(nil, poolEntry)
	sort.SliceStable(merged, func(a, b int) bool {
		sa, sb := intField(merged[a], "size_bytes"), intField(merged[b], "size_bytes")
		if sa != sb {
			return sa > sb
		}
		na, _ := merged[a]["name"].(string)
		nb, _ := merged[b]["name"].(string)
		return na < nb
	})
	core["dirs"] = merged

	// Per store: the member a store holds is shown as its pool.
	for _, s := range asObjects(core["stores"]) {
		var kept []map[string]any
		perPool := map[string]map[string]any{}
		var hidden int64
		for _, d := range asObjects(s["dirs"]) {
			id, _ := d["id"].(string)
			sp, isShown := shown[id]
			switch {
			case isShown:
				e := perPool[sp.Pool.ID]
				if e == nil {
					e = map[string]any{"id": sp.Pool.ID, "name": sp.Name, "mode": "shared", "replicas": 1,
						"state": d["state"], "size_bytes": int64(0), "file_count": int64(0)}
					perPool[sp.Pool.ID] = e
					kept = append(kept, e)
				} else {
					hidden++
				}
				e["size_bytes"] = satAdd(intField(e, "size_bytes"), intField(d, "size_bytes"))
				e["file_count"] = satAdd(intField(e, "file_count"), intField(d, "file_count"))
			case isMemberDir(v.reg, d):
				hidden++ // a member that is not served (unregistered, or its pool is not live)
			default:
				kept = append(kept, d)
			}
		}
		if kept == nil {
			kept = []map[string]any{}
		}
		sort.SliceStable(kept, func(a, b int) bool {
			sa, sb := intField(kept[a], "size_bytes"), intField(kept[b], "size_bytes")
			if sa != sb {
				return sa > sb
			}
			na, _ := kept[a]["name"].(string)
			nb, _ := kept[b]["name"].(string)
			return na < nb
		})
		if _, ok := s["dirs"]; ok {
			s["dirs"] = kept
		}
		if _, ok := s["dir_count"]; ok {
			s["dir_count"] = intField(s, "dir_count") - hidden
		}
	}

	// Largest files overall: name the pool, never a member.
	if _, ok := core["largest_files"]; ok {
		kept := make([]map[string]any, 0)
		for _, f := range asObjects(core["largest_files"]) {
			id, _ := f["dir_id"].(string)
			if sp, isShown := shown[id]; isShown {
				f["dir_id"], f["dir_name"] = sp.Pool.ID, sp.Name
			} else if name, _ := f["dir_name"].(string); pool.IsReservedName(name) {
				continue
			} else if _, _, member := v.reg.PoolByMember(id); member {
				continue
			}
			kept = append(kept, f)
		}
		core["largest_files"] = kept
	}
	if summary, ok := core["summary"].(map[string]any); ok {
		if _, has := summary["dir_count"]; has {
			summary["dir_count"] = len(merged)
		}
	}
}

// ---------------- creation ----------------

// insightsStores reads what pool creation needs from `insights`: the registered stores and the
// names of the live directories.
func insightsStores(doc map[string]any) (stores []pool.StoreInfo, dirNames []string) {
	for _, s := range asObjects(doc["stores"]) {
		info := pool.StoreInfo{Online: boolField(s, "online"), SharesFilesystem: boolField(s, "shares_filesystem")}
		info.ID, _ = s["id"].(string)
		if dev, ok := jsonInt(s["fs_dev"]); ok {
			info.FSDev, info.HasFSDev = dev, true
		}
		stores = append(stores, info)
	}
	for _, d := range asObjects(doc["dirs"]) {
		if name, _ := d["name"].(string); name != "" {
			dirNames = append(dirNames, name)
		}
	}
	return stores, dirNames
}

// Create creates a shared directory over the given stores (empty = all online stores) and
// returns its description (plan §3.7 "Create").
func (pm *PoolManager) Create(ctx context.Context, name string, storeIDs []string) (map[string]any, *HTTPError) {
	if pm.loadErr != nil || !pm.store.Loaded() || pm.journalErr != nil {
		return nil, pm.unavailableError()
	}
	if _, err := CheckArg(name, "name"); err != nil {
		return nil, CLIHTTPError(err)
	}
	if err := pool.ValidatePoolName(name); err != nil {
		return nil, poolHTTPError(err)
	}
	// A registry that was lost is rebuilt before anything is added to it. If the catalog is
	// not usable yet, refuse pool creation with 503 unavailable instead of creating pools.json
	// before knowing what the catalog already holds.
	pm.tryRebuild("create")
	if pm.isRebuildPending() {
		return nil, NewHTTPError(503, "unavailable",
			"cannot create a shared directory until the catalog is readable to check for existing shared directories",
			map[string]string{"Retry-After": strconv.Itoa(pool.RetryAfterSeconds)})
	}
	if msg, fenced := pm.store.Fenced(); fenced {
		return nil, NewHTTPError(500, "pool_registry_unavailable", msg, nil)
	}
	pm.createMu.Lock()
	defer pm.createMu.Unlock()

	doc, err := pm.svc.Cli.RunWithOptions(RunOptions{Ctx: ctx, Timeout: 60 * time.Second}, "insights")
	if err != nil {
		return nil, CLIHTTPError(err)
	}
	all, dirNames := insightsStores(doc)
	chosen, warnings, err := pool.ChooseStores(all, storeIDs)
	if err != nil {
		return nil, poolHTTPError(err)
	}
	ids := make([]string, len(chosen))
	for i, s := range chosen {
		ids[i] = s.ID
	}
	p, err := pool.CreatePool(ctx, pm.ops, pm.store, pool.CreateRequest{
		Name: name, Created: time.Now().Unix(), Settings: pool.DefaultSettings(),
		StoreIDs: ids, PlainDirNames: dirNames,
	})
	if err != nil {
		var ce *pool.CreateError
		if !errors.As(err, &ce) {
			return nil, poolHTTPError(err)
		}
		he := poolHTTPError(ce.Err)
		he.Message = "could not create the shared directory: " + ce.Error()
		if ce.Seq != 0 {
			he.Extra["failed_member"] = map[string]any{"seq": ce.Seq, "store": ce.StoreID}
		}
		if ce.InDoubt {
			he.Status = 500
			he.Code = "pool_registry_unavailable"
			he.Extra["in_doubt"] = true
			he.Extra["rolled_back"] = false
			log.Printf("ERROR okdisk.pools: creating shared directory %q left registry durability in doubt (not rolled back, writes fenced): %v", name, ce.Err)
			return nil, he
		}
		he.Extra["rolled_back"] = len(ce.Leftovers) == 0
		if len(ce.Leftovers) > 0 {
			left := make([]map[string]any, len(ce.Leftovers))
			for i, l := range ce.Leftovers {
				left[i] = map[string]any{"dir": l.DirID, "trash_id": l.TrashID, "error": l.Err.Error()}
			}
			he.Extra["leftover_members"] = left
			log.Printf("ERROR okdisk.pools: creating shared directory %q failed and %d member directories could not be removed again: %v",
				name, len(ce.Leftovers), ce)
		} else {
			log.Printf("WARNING okdisk.pools: creating shared directory %q failed and was rolled back: %v", name, ce.Err)
		}
		return nil, he
	}
	warnings = append(warnings, pool.Warning{Code: "no_redundancy",
		Message: "a shared directory keeps a single copy of each file: losing a store loses the files on it"})
	log.Printf("INFO okdisk.pools: created shared directory %q (%s) with %d members", p.Name, p.ID, len(p.Members))
	members := make([]map[string]any, len(p.Members))
	for i, m := range p.Members {
		members[i] = map[string]any{"seq": m.Seq, "store": ids[i]}
	}
	return map[string]any{
		"ok":       true,
		"id":       p.ID,
		"name":     p.Name,
		"mode":     "shared",
		"replicas": 1,
		"members":  len(p.Members),
		"state":    "ok",
		"stores":   ids,
		"layout":   members,
		"settings": p.Settings,
		"warnings": warnings,
	}, nil
}

// parseCreateStores reads the optional "stores" list of a create request.
func parseCreateStores(body map[string]any) ([]string, *HTTPError) {
	raw, has := body["stores"]
	if !has || raw == nil {
		return nil, nil
	}
	arr, ok := raw.([]any)
	if !ok || len(arr) > 256 {
		return nil, NewHTTPError(400, "invalid_argument", "stores must be a list of store ids", nil)
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		s, ok := item.(string)
		if !ok || !coreIDRe.MatchString(s) {
			return nil, NewHTTPError(400, "invalid_argument", "stores must be a list of 32-character lowercase hex store ids", nil)
		}
		out = append(out, s)
	}
	return out, nil
}

// createMode reads the "mode" of a create request: "shared" for a pool, "replicated" or absent
// for a plain directory.
func createMode(body map[string]any) (shared bool, herr *HTTPError) {
	raw, has := body["mode"]
	if !has || raw == nil {
		if _, hasStores := body["stores"]; hasStores {
			return false, NewHTTPError(400, "invalid_argument", `stores can only be chosen with "mode": "shared"`, nil)
		}
		return false, nil
	}
	mode, ok := raw.(string)
	switch {
	case ok && mode == "shared":
		if rep, has := body["replicas"]; has && rep != nil {
			if n, isInt := jsonInt(rep); !isInt || n != 1 {
				return false, NewHTTPError(400, "invalid_argument", "a shared directory keeps one copy: leave replicas out or set it to 1", nil)
			}
		}
		return true, nil
	case ok && mode == "replicated":
		if _, hasStores := body["stores"]; hasStores {
			return false, NewHTTPError(400, "invalid_argument", `stores can only be chosen with "mode": "shared"`, nil)
		}
		return false, nil
	}
	return false, NewHTTPError(400, "invalid_argument", `mode must be "replicated" or "shared"`, nil)
}

// createFromBody handles the body of a create request with "mode": "shared".
func (pm *PoolManager) createFromBody(ctx context.Context, body map[string]any) (map[string]any, *HTTPError) {
	name, ok := body["name"].(string)
	if !ok || name == "" {
		return nil, NewHTTPError(400, "invalid_argument", "name (string) is required", nil)
	}
	stores, herr := parseCreateStores(body)
	if herr != nil {
		return nil, herr
	}
	return pm.Create(ctx, name, stores)
}

// ---------------- reads on the files API ----------------

// unavailableMembers describes the members of a listing that are away: their seq and store.
func unavailableMembers(p *pool.Pool, dirIDs []string, stores map[string]string) []map[string]any {
	out := make([]map[string]any, 0, len(dirIDs))
	for _, id := range dirIDs {
		item := map[string]any{}
		if m, ok := p.MemberByDirID(id); ok {
			item["seq"] = m.Seq
		}
		if s := stores[id]; s != "" {
			item["store"] = s
		}
		out = append(out, item)
	}
	return out
}

// browse lists one folder of a pool: the union of the members.
func (pm *PoolManager) browse(ctx context.Context, p *pool.Pool, folder string) (map[string]any, *HTTPError) {
	listing, err := pm.Engine().List(ctx, p.Members, folder)
	if err != nil {
		return nil, poolHTTPError(err)
	}
	switch listing.Self.Kind {
	case pool.KindNone:
		return nil, NewHTTPError(404, "not_found", "folder not found", nil)
	case pool.KindFile:
		return nil, NewHTTPError(400, "invalid_argument", "path is a file, not a folder", nil)
	}
	entries := make([]map[string]any, 0, len(listing.Entries))
	for _, e := range listing.Entries {
		path := e.Name
		if folder != "" {
			path = folder + "/" + e.Name
		}
		item := map[string]any{"name": e.Name, "path": path, "kind": string(e.Kind), "available": e.Available}
		if e.Kind == pool.KindFile && e.File != nil {
			item["size"], item["sha256"] = e.File.Size, e.File.SHA256
			if e.File.Generation > 0 {
				item["generation"] = e.File.Generation
			}
		}
		if e.Kind == pool.KindFolder && e.Folder != nil && e.Folder.Generation > 0 {
			item["generation"] = e.Folder.Generation
		}
		if len(e.Attrs) > 0 {
			item["attrs"] = json.RawMessage(e.Attrs)
		}
		entries = append(entries, item)
	}
	return map[string]any{
		"dir":                 p.ID,
		"path":                folder,
		"mode":                "shared",
		"degraded":            listing.Degraded,
		"unavailable_members": unavailableMembers(p, listing.UnavailableMembers, listing.MemberStores),
		"entries":             entries,
	}, nil
}

// locate resolves one path of a pool with a single probe.
func (pm *PoolManager) locate(ctx context.Context, p *pool.Pool, path string) (pool.Located, pool.Facts, *HTTPError) {
	active := pool.ActiveMembers(p.Members)
	ids := make([]string, len(active))
	for i, m := range active {
		ids[i] = m.DirID
	}
	facts, err := pm.Engine().Probe(ctx, pool.ProbeRequest{MemberIDs: ids, Args: pool.PathProbeArgs(path)})
	if err != nil {
		return pool.Located{}, pool.Facts{}, poolHTTPError(err)
	}
	loc, err := pool.Locate(path, p.Members, facts)
	if err != nil {
		return pool.Located{}, pool.Facts{}, poolHTTPError(err)
	}
	return loc, facts, nil
}

// listFiles is the pool form of `list DIR`: every live file of every member. Rows of an
// unavailable member come from the index and are flagged.
func (pm *PoolManager) listFiles(ctx context.Context, p *pool.Pool, name string) (map[string]any, *HTTPError) {
	root, facts, herr := pm.locate(ctx, p, "")
	if herr != nil {
		return nil, herr
	}
	stores := map[string]string{}
	away := map[string]bool{}
	var awayIDs []string
	for _, m := range root.Unavailable {
		away[m.DirID] = true
		awayIDs = append(awayIDs, m.DirID)
	}
	for _, f := range facts.Members {
		if f.StoreID != "" {
			stores[f.DirID] = f.StoreID
		}
	}
	seen := map[string]bool{}
	files := make([]map[string]any, 0)
	// The members are listed one after the other, without the pool's mutex. The lists and the
	// hide filters are taken as one state (pool.Engine.StableHides), so that a file a drain
	// moves meanwhile is neither listed twice nor left out.
	active := pool.ActiveMembers(p.Members)
	lists := make([]map[string]any, len(active))
	var listErr *HTTPError
	hides, err := pm.Engine().StableHides(func() error {
		for i, m := range active {
			res, err := pm.svc.Cli.RunWithOptions(RunOptions{Ctx: ctx}, "list", m.DirID)
			if err != nil {
				he := CLIHTTPError(err)
				listErr = NewHTTPError(500, "member_error", fmt.Sprintf("member %d could not be listed: %s", m.Seq, he.Message), nil)
				return err
			}
			lists[i] = res
		}
		return nil
	})
	if err != nil {
		return nil, listErr
	}
	for i, m := range active {
		res := lists[i]
		proven := boolField(res, "index_verified") && boolField(res, "head_proven")
		for _, f := range asObjects(res["files"]) {
			path, _ := f["path"].(string)
			if path == "" || seen[path] {
				continue // a path on two members: the lowest seq wins, as for reads
			}
			if hides.Covers(m.DirID, path) {
				continue // behind the hide filter of a pending delete (plan §3.3)
			}
			seen[path] = true
			f["available"] = proven && !away[m.DirID]
			files = append(files, f)
		}
		if !proven && !away[m.DirID] {
			away[m.DirID] = true
			awayIDs = append(awayIDs, m.DirID)
		}
	}
	sort.SliceStable(files, func(a, b int) bool {
		pa, _ := files[a]["path"].(string)
		pb, _ := files[b]["path"].(string)
		return pa < pb
	})
	return map[string]any{
		"id":                  p.ID,
		"name":                name,
		"mode":                "shared",
		"replicas":            1,
		"degraded":            len(awayIDs) > 0,
		"unavailable_members": unavailableMembers(p, awayIDs, stores),
		"files":               files,
	}, nil
}

// ---------------- files routes ----------------

// poolReadRoutes are the route kinds a shared directory answers with GET.
var poolReadRoutes = map[string]bool{"browse": true, "list": true, "file": true, "capacity": true}

// poolWrite returns the handler of a write to a shared directory, or nil for a route a shared
// directory does not have.
func (fc *filesContext) poolWrite(method string, rt *fileRoute) func(http.ResponseWriter, *http.Request, *pool.Pool) {
	switch {
	case rt.kind == "dir" && method == http.MethodPatch:
		return fc.poolRenameDir
	case rt.kind == "dir" && method == http.MethodDelete:
		return fc.poolDeleteDir
	case rt.kind == "file" && (method == http.MethodPut || method == http.MethodPatch):
		return func(w http.ResponseWriter, r *http.Request, p *pool.Pool) { fc.poolUpload(w, r, p, rt.fpath) }
	case rt.kind == "file" && method == http.MethodDelete:
		return func(w http.ResponseWriter, r *http.Request, p *pool.Pool) { fc.poolDeleteFile(w, r, p, rt.fpath) }
	case rt.kind == "move" && method == http.MethodPost:
		return fc.poolMove
	case rt.kind == "folders" && method == http.MethodPost:
		return fc.poolFolderCreate
	case rt.kind == "folders" && method == http.MethodPatch:
		return fc.poolFolderRename
	case rt.kind == "folders" && method == http.MethodDelete:
		return fc.poolFolderDelete
	case rt.kind == "rmdir" && method == http.MethodPost:
		return fc.poolRmdir
	case rt.kind == "attrs" && method == http.MethodPost:
		return fc.poolSetAttrs
	}
	return nil
}

// dispatchPool handles a files route whose directory id names a shared directory or a member
// directory. It reports whether it answered; false means the id is a plain directory's (or
// unknown) and the ordinary handlers take over.
//
// Member directories are internal: whatever the method, their id answers 404 like an unknown
// directory, and so does the id of a shared directory that is deleted, being deleted permanently
// or under review. A live shared directory answers its read routes and its writes, folder
// operations, rename and delete included.
//
// Before anything is served, pending journal steps of the pool whose store has come back are
// replayed (plan §3.3).
func (fc *filesContext) dispatchPool(w http.ResponseWriter, r *http.Request, rt *fileRoute) bool {
	refuse := func(herr *HTTPError) bool {
		if r.ContentLength != 0 {
			w.Header().Set("Connection", "close") // the body is not read
		}
		WriteHTTPError(w, herr, fc.baseHeaders)
		return true
	}
	class, p, herr := fc.svc.Pools.classify(rt.dirID)
	if herr != nil {
		return refuse(herr)
	}
	if class == dirPlain {
		return false
	}
	if class != dirPool {
		return refuse(NewHTTPError(404, "not_found", "directory not found", nil))
	}
	fc.svc.Pools.Engine().BeforeRequest(r.Context(), p.ID)
	// A replayed step may have brought a member back from the bin: serve from the registry as
	// it is now.
	if cur, herr := fc.svc.Pools.livePool(p.ID); herr == nil {
		p = cur
	}
	if r.Method != http.MethodGet || !poolReadRoutes[rt.kind] {
		if write := fc.poolWrite(r.Method, rt); write != nil {
			write(w, r, p)
			return true
		}
		return refuse(poolReadOnlyError(poolRouteAction(r.Method, rt.kind)))
	}
	switch rt.kind {
	case "browse":
		folder, herr := parseBrowseQuery(rawRequestQuery(r), false)
		if herr != nil {
			return refuse(herr)
		}
		res, herr := fc.svc.Pools.browse(r.Context(), p, folder)
		if herr != nil {
			return refuse(herr)
		}
		WriteJSON(w, 200, res, nil, fc.baseHeaders)
	case "list":
		res, herr := fc.svc.Pools.listFiles(r.Context(), p, fc.svc.Pools.servedName(p))
		if herr != nil {
			return refuse(herr)
		}
		WriteJSON(w, 200, res, nil, fc.baseHeaders)
	case "capacity":
		if rawRequestQuery(r) != "" {
			return refuse(NewHTTPError(400, "invalid_argument", "capacity takes no query parameters", nil))
		}
		res, herr := fc.svc.Pools.capacity(p, fc.svc.GuardedWriteLimit(fc.transferLimit))
		if herr != nil {
			return refuse(herr)
		}
		WriteJSON(w, 200, res, nil, fc.baseHeaders)
	case "file":
		// Resolve, then delegate: the ordinary download handler, with the member's directory id.
		// It must find the member proven as well: the core's `get` would otherwise serve a
		// member whose proof turned uncertain after the probe.
		//
		// Between the two a drain may move the file to another member and delete it where it
		// was found. A refusal of the download is therefore held back (heldErrorWriter): when
		// the journal changed since the path was resolved, the path is resolved again instead
		// of answering for a file that only moved.
		eng := fc.svc.Pools.Engine()
		for try := 1; ; try++ {
			seq := eng.JournalSeq()
			loc, _, herr := fc.svc.Pools.locate(r.Context(), p, rt.fpath)
			if herr != nil {
				return refuse(herr)
			}
			switch {
			case loc.Kind != pool.KindFile:
				// The core answers `get` of a folder or of nothing the same way.
				return refuse(NewHTTPError(404, "not_found", "file not found", nil))
			case !loc.Available:
				return refuse(NewHTTPError(503, "replica_unavailable",
					"the file is on a store that is not available now", map[string]string{"Retry-After": strconv.Itoa(pool.RetryAfterSeconds)}))
			}
			held := &heldErrorWriter{ResponseWriter: w}
			fc.download(held, r, loc.Member.DirID, rt.fpath, true)
			if !held.holding() {
				break // the answer went out
			}
			if try >= poolReadTries || eng.JournalSeq() == seq {
				held.release()
				break
			}
		}
	}
	return true
}

// poolRouteAction names the refused operation for the error message.
func poolRouteAction(method, kind string) string {
	switch kind {
	case "dir":
		if method == http.MethodPatch {
			return "renaming a shared directory"
		}
		return "deleting a shared directory"
	case "folders":
		switch method {
		case http.MethodPost:
			return "creating a folder"
		case http.MethodPatch:
			return "renaming a folder"
		}
		return "deleting a folder"
	case "move":
		return "moving a file"
	case "rmdir":
		return "removing a folder"
	case "attrs":
		return "changing attributes"
	case "file":
		if method == http.MethodDelete {
			return "deleting a file"
		}
		return "uploading"
	}
	return method
}

// servedName is the name a live pool is listed under (its own, or the fallback when a plain
// directory uses the same name).
func (pm *PoolManager) servedName(p *pool.Pool) string {
	status, err := pm.svc.Cli.RunWithOptions(RunOptions{Timeout: 60 * time.Second}, "status")
	if err != nil {
		return p.Name
	}
	for _, sp := range pm.view(asObjects(status["dirs"])).served {
		if sp.Pool.ID == p.ID && !sp.Hidden {
			return sp.Name
		}
	}
	return p.Name
}
