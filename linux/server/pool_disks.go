package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"okdisk/dav"
	"okdisk/pool"
)

// Lost and shrinking disks of shared directories in the daemon (linux/SHARED-MODE-PLAN.md,
// Phase 5): "forget lost disk" and "drain disk".
//
// The rules are in linux/pool (disks.go, forget.go, drain.go). This file holds what they need
// from the core (pool.DiskOps: `dir-forget`, `unregister`, the copy of one file from one member
// directory to another, its read-back), the runner that moves the files of a drain in the
// background and picks a drain up again when the daemon starts, the admin routes, and the lists
// of lost files.
//
// Both operations are admin only, like adding a disk: they change which disks a shared directory
// is made of, and one of them gives up data.

const (
	// DefaultDrainRetry is how long the runner of a drain waits before it tries again after the
	// drain could not go on (a store is away, a file fits nowhere, a copy failed).
	DefaultDrainRetry = 15 * time.Second

	// EnvPoolDrainRetrySeconds overrides it (whole seconds, at least 1).
	EnvPoolDrainRetrySeconds = "OKDISK_POOL_DRAIN_RETRY_SECONDS"
)

// ---------------- pool.DiskOps ----------------

// runRaw runs a core command for a drain or a forget. Unlike run it has no fixed timeout: the
// copy of a large file takes as long as it takes, and ends with the context.
func (o *coreMemberOps) runRaw(ctx context.Context, command string, args ...string) (map[string]any, error) {
	res, err := o.pm.svc.Cli.RunWithOptions(RunOptions{Ctx: ctx, NoTimeout: true}, command, args...)
	if err != nil {
		return nil, opsError(err)
	}
	return res, nil
}

func cliCode(err error) string {
	var ce *CliError
	if errors.As(err, &ce) {
		return ce.Code
	}
	return ""
}

func (o *coreMemberOps) ForgetMember(ctx context.Context, dirID string) error {
	_, err := o.run(ctx, "dir-forget", dirID)
	if cliCode(err) == "refused" {
		return fmt.Errorf("%w: %w", pool.ErrForgetRefused, err)
	}
	return err
}

func (o *coreMemberOps) UnregisterStore(ctx context.Context, storeID string) error {
	_, err := o.run(ctx, "unregister", storeID)
	if cliCode(err) == "conflict" {
		return fmt.Errorf("%w: %w", pool.ErrStoreInUse, err)
	}
	return err
}

func (o *coreMemberOps) CreateFolderWithAttrs(ctx context.Context, dirID, path, attrs string) error {
	if _, err := CheckArg(path, "path"); err != nil {
		return err
	}
	args := []string{dirID, path}
	if attrs != "" {
		// An attribute tuple may start with "-1" (no mode), which run takes for an option.
		at, herr := validateAttrsTuple(attrs)
		if herr != nil {
			return fmt.Errorf("the attributes %q of folder %q are not a valid tuple", attrs, path)
		}
		args = append(args, at)
	}
	_, err := o.pm.svc.Cli.RunWithOptions(RunOptions{Ctx: ctx, Timeout: 120 * time.Second}, "folder-create", args...)
	if cliCode(err) == "exists" {
		return nil
	}
	if err != nil {
		return opsError(err)
	}
	return nil
}

// sameContent reports whether a core answer names the size and SHA-256 of want.
func sameContent(res map[string]any, want pool.FileMeta) bool {
	sum, _ := res["sha256"].(string)
	return sum == want.SHA256 && sum != "" && intField(res, "size") == want.Size
}

// CopyFile copies one file from one member directory to another: `get` into the staging
// directory (the core renames the output into place only after its size and SHA-256 matched the
// index), then an absent-only create on the destination with the source's attributes. The
// staging space is taken from the transfer budget, like an upload's.
func (o *coreMemberOps) CopyFile(ctx context.Context, srcDirID, dstDirID, path string, want pool.FileMeta, attrs string) error {
	svc := o.pm.svc
	// The commands that later delete the source go through run, which refuses such a path.
	if _, err := CheckArg(path, "path"); err != nil {
		return err
	}
	if want.Size > svc.Budget.maxTempBytes {
		// This will not change by waiting: the file is reported and the drain goes on with the rest.
		return fmt.Errorf("the file has %d bytes and the staging budget of the service is %d (--max-temp-bytes)", want.Size, svc.Budget.maxTempBytes)
	}
	if herr := svc.Budget.Acquire(want.Size); herr != nil {
		return fmt.Errorf("%w: no staging space for the copy now: %s", pool.ErrUnavailable, herr.Message)
	}
	defer svc.Budget.Release(want.Size)
	tag, err := pool.NewID()
	if err != nil {
		return fmt.Errorf("the staging directory could not be used: %w", err)
	}
	staged := filepath.Join(svc.UploadDir, "drain-"+tag)
	defer func() { _ = os.Remove(staged) }()
	got, err := o.runRaw(ctx, "get", srcDirID, path, staged)
	if err != nil {
		return fmt.Errorf("reading the source: %w", err)
	}
	if !boolField(got, "index_verified") || !boolField(got, "head_proven") {
		return fmt.Errorf("%w: the source could not be proven current", pool.ErrUnavailable)
	}
	if !sameContent(got, want) {
		return errors.New("the source no longer has the size and SHA-256 the drain decided on")
	}
	var put map[string]any
	if attrs != "" {
		put, err = o.runRaw(ctx, "create-with-attrs", dstDirID, path, staged, attrs)
	} else {
		put, err = o.runRaw(ctx, "put-if-absent", dstDirID, path, staged)
	}
	if err != nil {
		return fmt.Errorf("writing the destination: %w", err)
	}
	if !sameContent(put, want) {
		return errors.New("the destination did not store the size and SHA-256 of the source")
	}
	return nil
}

// ctxReader ends a read when its context ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// VerifyFile reads a file back from the store of its member directory, through the verified
// stream downloads use, and compares the SHA-256 of what was read with want.
func (o *coreMemberOps) VerifyFile(ctx context.Context, dirID, path string, want pool.FileMeta) error {
	core := o.pm.bridge()
	fail := func(err error) error {
		var de *dav.HTTPError
		if errors.As(err, &de) && de.Status == 503 {
			return fmt.Errorf("%w: %v", pool.ErrUnavailable, err)
		}
		return err
	}
	opened, err := core.OpenFileIn(dirID, path, "/"+path, true)
	if err != nil {
		return fail(err)
	}
	if opened.Item.Collection || opened.Item.SHA256 != want.SHA256 || int64(opened.Item.Size) != want.Size {
		opened.CloseFDs()
		return errors.New("the index row is not the one the copy wrote")
	}
	stream, err := core.OpenVerifiedStream(opened, 0, opened.Item.Size)
	if err != nil {
		return fail(err)
	}
	defer stream.Close()
	h := sha256.New()
	n, err := io.Copy(h, ctxReader{ctx: ctx, r: stream})
	if err != nil {
		return fmt.Errorf("reading the copy back: %w", err)
	}
	if n != want.Size || hex.EncodeToString(h.Sum(nil)) != want.SHA256 {
		return errors.New("the bytes read back do not have the size and SHA-256 of the source")
	}
	return nil
}

// binItemsOf returns the bin items of one member directory (files and folders deleted from it),
// as `trash-list` reports them.
func (o *coreMemberOps) binItemsOf(ctx context.Context, dirID string) ([]map[string]any, error) {
	res, err := o.pm.svc.Cli.RunWithOptions(RunOptions{Ctx: ctx, Timeout: 120 * time.Second}, "trash-list")
	if err != nil {
		return nil, opsError(err)
	}
	var out []map[string]any
	for _, it := range asObjects(res["items"]) {
		dir, _ := it["dir"].(string)
		kind, _ := it["kind"].(string)
		if dir == dirID && (kind == "file" || kind == "folder") {
			out = append(out, it)
		}
	}
	return out, nil
}

func (o *coreMemberOps) MemberBinItems(ctx context.Context, dirID string) (int64, error) {
	items, err := o.binItemsOf(ctx, dirID)
	return int64(len(items)), err
}

// PurgeDeletedFile purges the bin item of one member directory that is the file path with this
// size and was deleted after afterGeneration: the source copy a drain deleted just before it
// was interrupted. The generation of a delete is above the generation of the file it deleted,
// and an older version of the file that a client deleted earlier is below it.
func (o *coreMemberOps) PurgeDeletedFile(ctx context.Context, dirID, path string, size, afterGeneration int64) error {
	items, err := o.binItemsOf(ctx, dirID)
	if err != nil {
		return err
	}
	for _, it := range items {
		p, _ := it["path"].(string)
		kind, _ := it["kind"].(string)
		id, _ := it["id"].(string)
		if p != path || kind != "file" || intField(it, "size") != size || intField(it, "deleted_generation") <= afterGeneration || !pool.ValidID(id) {
			continue
		}
		if err := o.PurgeTrash(ctx, id); err != nil && !errors.Is(err, pool.ErrNotFound) {
			return err
		}
	}
	return nil
}

// ---------------- errors ----------------

// diskHTTPError maps the error of a forget or a drain to the API error contract.
func diskHTTPError(err error) *HTTPError {
	var de *pool.DiskError
	if !errors.As(err, &de) {
		return poolHTTPError(err)
	}
	status, retryAfter, ok := pool.ErrorStatus(de.Kind)
	if !ok {
		status = 500
	}
	var headers map[string]string
	if retryAfter > 0 {
		headers = map[string]string{"Retry-After": strconv.Itoa(retryAfter)}
	}
	he := NewHTTPError(status, de.Code, de.Detail, headers)
	for k, v := range de.Fields {
		he.Extra[k] = v
	}
	return he
}

// ---------------- forget ----------------

func (pm *PoolManager) lostDir() string { return pool.LostDirPath(pm.svc.ServiceDir) }

// lostFileView describes one list of lost files for the admin.
func lostFileView(info pool.LostFileInfo) map[string]any {
	out := map[string]any{
		"name": info.Name, "pool": info.Pool, "pool_name": info.PoolName, "member": info.Member, "dir": info.Dir,
		"created": info.Created, "operation": info.Operation, "files": info.Files, "bytes": info.Bytes,
		"complete": info.Complete, "index_available": info.IndexAvailable, "size_bytes": info.SizeBytes,
		"format": pool.LostFilesFormat, "download": "/api/pools/lost-files/" + info.Name,
	}
	if info.Store != "" {
		out["store"] = info.Store
	}
	if info.StorePath != "" {
		out["store_path"] = info.StorePath
	}
	return out
}

// lostFiles is GET /api/pools/lost-files and GET /api/pools/<id>/lost-files: the lists that were
// written before a member was forgotten, newest first. poolID "" means all of them.
func (pm *PoolManager) lostFiles(poolID string) (map[string]any, *HTTPError) {
	infos, err := pool.ListLostFiles(pm.lostDir())
	if err != nil {
		log.Printf("ERROR okdisk.pools: the lists of lost files could not be read: %v", err)
		return nil, NewHTTPError(500, "internal_error", "the lists of lost files could not be read", nil)
	}
	views := make([]map[string]any, 0, len(infos))
	for _, info := range infos {
		if poolID == "" || info.Pool == poolID {
			views = append(views, lostFileView(info))
		}
	}
	return map[string]any{"files": views}, nil
}

// serveLostFile is GET /api/pools/lost-files/<name>: one list, as it is on disk (JSON Lines).
func (pm *PoolManager) serveLostFile(w http.ResponseWriter, name string) {
	if !pool.ValidLostFileName(name) {
		WriteHTTPError(w, NewHTTPError(404, "not_found", "not_found", nil), adminBaseHeaders)
		return
	}
	f, err := os.Open(filepath.Join(pm.lostDir(), name))
	if err != nil {
		WriteHTTPError(w, NewHTTPError(404, "not_found", "no such list of lost files", nil), adminBaseHeaders)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		WriteHTTPError(w, NewHTTPError(404, "not_found", "no such list of lost files", nil), adminBaseHeaders)
		return
	}
	h := w.Header()
	for k, v := range adminBaseHeaders {
		h.Set(k, v)
	}
	h.Set("Content-Type", "application/x-ndjson")
	h.Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	h.Set("Content-Disposition", `attachment; filename="`+name+`"`)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(200)
	_, _ = io.Copy(w, f)
}

// ForgetMember is POST /api/pools/<id>/forget: it forgets the member seq of a shared directory
// whose store is lost for good (pool.Engine.ForgetMember).
func (pm *PoolManager) ForgetMember(ctx context.Context, id string, seq int) (map[string]any, *HTTPError) {
	if herr := pm.usable(); herr != nil {
		return nil, herr
	}
	unlock := pm.store.Lock(id)
	defer unlock()
	var before *pool.Pool
	if reg, err := pm.store.Snapshot(); err == nil {
		before = reg.Pool(id)
	}
	res, err := pm.Engine().ForgetMember(ctx, id, seq)
	if err != nil {
		if pool.Stopped(err) {
			return nil, NewHTTPError(500, "internal_error", err.Error(), nil)
		}
		return nil, diskHTTPError(err)
	}
	out := map[string]any{"ok": true, "id": id, "mode": "shared",
		"member":    map[string]any{"seq": res.Member.Seq, "dir": res.Member.DirID},
		"operation": opView(res.Op, before, true)}
	lost := map[string]any{"name": res.File, "files": res.LostFiles, "bytes": res.LostBytes, "download": "/api/pools/lost-files/" + res.File}
	if info, err := pool.ReadLostFileInfo(filepath.Join(pm.lostDir(), res.File)); err == nil {
		lost = lostFileView(info)
	}
	out["lost_files"] = lost
	store := map[string]any{"unregistered": res.StoreUnregistered}
	if res.StoreID != "" {
		store["id"] = res.StoreID
	}
	switch {
	case res.StorePending:
		store["pending"] = true
		store["message"] = "the store could not be removed from the catalog now; the daemon tries again"
	case res.StoreKept != "":
		store["kept"] = res.StoreKept
	}
	out["store"] = store
	switch {
	case res.Removed:
		out["state"], out["removed"] = "purged", true
		if before != nil {
			out["name"] = before.Name
		}
	case res.Pool != nil:
		out["name"], out["state"], out["members"] = res.Pool.Name, string(res.Pool.State), len(res.Pool.Members)
		if res.Pool.State == pool.StateLive && len(res.Pool.Members) < pool.MinStores {
			out["warnings"] = []pool.Warning{{Code: "members_below_minimum",
				Message: fmt.Sprintf("the shared directory has %d member left; add a disk to spread it over several again", len(res.Pool.Members))}}
		}
	}
	return out, nil
}

// ---------------- drain ----------------

// drainRunner is the goroutine that moves the files of one drain.
type drainRunner struct {
	op     string
	cancel context.CancelFunc
	done   chan struct{}
}

func (pm *PoolManager) drainRetryEvery() time.Duration {
	if pm.drainRetry > 0 {
		return pm.drainRetry
	}
	if raw := os.Getenv(EnvPoolDrainRetrySeconds); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 1 {
			return time.Duration(n) * time.Second
		}
	}
	return DefaultDrainRetry
}

// runDrain starts the runner of a drain unless it is running already. The runner calls
// pool.Engine.RunDrain until the drain is over; when it cannot go on (the reason is in the
// entry) it waits and tries again. It ends with the daemon, or when the drain is cancelled.
func (pm *PoolManager) runDrain(opID string) {
	pm.drainMu.Lock()
	defer pm.drainMu.Unlock()
	if pm.drainsStopped {
		return
	}
	if pm.drains == nil {
		pm.drains = map[string]*drainRunner{}
	}
	if _, running := pm.drains[opID]; running {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &drainRunner{op: opID, cancel: cancel, done: make(chan struct{})}
	pm.drains[opID] = r
	retry := pm.drainRetryEvery()
	go func() {
		defer close(r.done)
		defer func() {
			pm.drainMu.Lock()
			if pm.drains[opID] == r {
				delete(pm.drains, opID)
			}
			pm.drainMu.Unlock()
		}()
		for {
			err := pm.Engine().RunDrain(ctx, opID)
			switch {
			case err == nil:
				return
			case ctx.Err() != nil:
				return
			case pool.Stopped(err):
				return // a crash-test hook: the daemon "died" here
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(retry):
			}
		}
	}()
}

// stopDrain stops the runner of one drain and waits for it. The file it was moving stays
// recorded in the journal and is settled by whoever goes on: the next runner, or the cancel.
func (pm *PoolManager) stopDrain(opID string) {
	pm.drainMu.Lock()
	r := pm.drains[opID]
	pm.drainMu.Unlock()
	if r == nil {
		return
	}
	r.cancel()
	<-r.done
}

// stopDrains stops every runner when the daemon stops.
func (pm *PoolManager) stopDrains() {
	pm.drainMu.Lock()
	pm.drainsStopped = true
	runners := make([]*drainRunner, 0, len(pm.drains))
	for _, r := range pm.drains {
		runners = append(runners, r)
	}
	pm.drainMu.Unlock()
	for _, r := range runners {
		r.cancel()
	}
	for _, r := range runners {
		<-r.done
	}
}

// drainActive reports whether a runner is working on the entry.
func (pm *PoolManager) drainActive(opID string) bool {
	pm.drainMu.Lock()
	defer pm.drainMu.Unlock()
	_, ok := pm.drains[opID]
	return ok
}

// settleDrains runs when the daemon starts, before anything is served: the file an interrupted
// drain had in transfer is brought to exactly one member.
func (pm *PoolManager) settleDrains() {
	pm.Engine().SettleDrains(context.Background())
}

// resumeDrains starts a runner for every drain the journal holds as unfinished.
func (pm *PoolManager) resumeDrains() {
	for _, op := range pm.journal.Pending("") {
		if st, ok := pool.DrainStatusOf(op); ok {
			log.Printf("INFO okdisk.pools: resuming the drain of member %d of shared directory %s (%d of %d files moved)",
				st.Seq, op.Pool, st.FilesDone, st.FilesTotal)
			pm.runDrain(op.ID)
		}
	}
}

// drainView describes a drain for the admin: the progress the journal holds, and whether a
// runner is working on it right now.
func (pm *PoolManager) drainView(op *pool.Op) map[string]any {
	st, ok := pool.DrainStatusOf(op)
	if !ok {
		return nil
	}
	out := map[string]any{
		"operation": st.Op, "member": st.Seq, "state": st.State, "dir": st.DirID,
		"files_total": st.FilesTotal, "bytes_total": st.BytesTotal, "files_done": st.FilesDone, "bytes_done": st.BytesDone,
		"files_remaining": st.FilesRemaining, "bytes_remaining": st.BytesRemaining, "folders_created": st.FoldersCreated,
		// A drain that is over has no runner at work, even in the instant before the runner's
		// goroutine has left.
		"started": st.Started, "active": st.State != "done" && st.State != "cancelled" && pm.drainActive(st.Op),
		"can_cancel": st.State == "moving" || st.State == "waiting" || st.State == "stuck",
	}
	if st.Current != "" {
		out["current"] = st.Current
	}
	if st.Error != "" {
		out["error"], out["error_code"] = st.Error, st.ErrorCode
	}
	if st.Updated != 0 {
		out["updated"] = st.Updated
	}
	if st.Finished != 0 {
		out["finished"] = st.Finished
	}
	if store := op.Args[pool.ArgStore]; store != "" {
		out["store"] = store
	}
	return out
}

// latestDrain returns the drain of a pool that is running, or else the last one that ended and
// is still in the journal's history.
func (pm *PoolManager) latestDrain(poolID string) *pool.Op {
	ops := pm.journal.Ops()
	var last *pool.Op
	for i := len(ops) - 1; i >= 0; i-- {
		if ops[i].Pool != poolID || ops[i].Kind != pool.OpMemberDrain {
			continue
		}
		if !ops[i].Done() {
			return ops[i]
		}
		if last == nil {
			last = ops[i]
		}
	}
	return last
}

// StartDrain is POST /api/pools/<id>/drain: it starts to move every file of member seq to the
// other members and, when the member is empty, removes it from the shared directory
// (pool.Engine.StartDrain, RunDrain). The answer comes at once; the moving runs in the
// background.
func (pm *PoolManager) StartDrain(ctx context.Context, id string, seq int, discardBin bool) (map[string]any, *HTTPError) {
	if herr := pm.usable(); herr != nil {
		return nil, herr
	}
	if _, herr := pm.livePool(id); herr != nil {
		return nil, NewHTTPError(404, "not_found", "shared directory not found", nil)
	}
	unlock := pm.store.Lock(id)
	op, err := pm.Engine().StartDrain(ctx, id, pool.DrainRequest{Seq: seq, DiscardBin: discardBin})
	unlock()
	if err != nil {
		return nil, diskHTTPError(err)
	}
	out := map[string]any{"ok": true, "id": id, "mode": "shared"}
	if discardBin {
		if n, err := pm.disk.MemberBinItems(ctx, op.Steps[0].DirID); err == nil && n > 0 {
			out["warnings"] = []pool.Warning{{Code: "bin_discarded",
				Message: fmt.Sprintf("the %d items in the bin of member %d are deleted for good when the member is removed", n, seq)}}
		}
	}
	pm.runDrain(op.ID)
	out["drain"] = pm.drainView(op)
	return out, nil
}

// DrainStatus is GET /api/pools/<id>/drain.
func (pm *PoolManager) DrainStatus(id string) (map[string]any, *HTTPError) {
	if herr := pm.usable(); herr != nil {
		return nil, herr
	}
	reg := pm.registry()
	if reg == nil {
		return nil, pm.unavailableError()
	}
	op := pm.latestDrain(id)
	if reg.Pool(id) == nil && op == nil {
		return nil, NewHTTPError(404, "not_found", "shared directory not found", nil)
	}
	out := map[string]any{"id": id, "drain": nil}
	if op != nil {
		out["drain"] = pm.drainView(op)
	}
	return out, nil
}

// CancelDrain is POST /api/pools/<id>/drain/cancel. The runner is stopped, the file it was
// moving is settled, and the entry is closed: every file is on exactly one member.
func (pm *PoolManager) CancelDrain(ctx context.Context, id string) (map[string]any, *HTTPError) {
	if herr := pm.usable(); herr != nil {
		return nil, herr
	}
	pending := pm.journal.PendingDrain(id)
	if pending == nil {
		return nil, diskHTTPError(&pool.DiskError{Code: pool.CodeNotDraining, Kind: pool.ErrPoolState, Detail: "no disk of this shared directory is being drained"})
	}
	pm.stopDrain(pending.ID)
	unlock := pm.store.Lock(id)
	op, err := pm.Engine().CancelDrain(ctx, id)
	unlock()
	if err != nil {
		// The drain is still there (it could not be settled now, or it is past cancelling):
		// its runner goes on.
		if pm.journal.PendingDrain(id) != nil {
			pm.runDrain(pending.ID)
		}
		return nil, diskHTTPError(err)
	}
	return map[string]any{"ok": true, "id": id, "mode": "shared", "drain": pm.drainView(op)}, nil
}

// ---------------- views ----------------

// addDiskViews adds to the detail of a pool what the forget and the drain have to say: the
// drain that is running (or the last one), the lists of lost files of the pool, and per member
// whether it is being drained and what can be done with it.
func (pm *PoolManager) addDiskViews(out map[string]any, p *pool.Pool, cat pool.Catalog, layout []map[string]any) {
	out["drain"] = nil
	if op := pm.latestDrain(p.ID); op != nil {
		out["drain"] = pm.drainView(op)
	}
	if lost, herr := pm.lostFiles(p.ID); herr == nil {
		out["lost_files"] = lost["files"]
	}
	draining := pm.journal.Draining(p.ID)
	// One drain or forget at a time, except that a disk that is lost can be forgotten while a
	// drain is pending: otherwise a disk lost in the middle of a drain would hold it up for good.
	busy, forgetting := false, false
	if op := pm.Engine().PendingDiskOp(p.ID); op != nil {
		busy, forgetting = true, op.Kind == pool.OpMemberForget
	}
	active := len(pool.ActiveMembers(p.Members))
	for _, row := range layout {
		dirID, _ := row["dir"].(string)
		row["draining"] = draining[dirID]
		actions := []string{}
		d, _ := cat.Dir(dirID)
		where := cat.Where(dirID)
		lostStore := false
		if where == pool.WhereLive && len(d.Stores) > 0 {
			lostStore = true
			for _, sid := range d.Stores {
				st, ok := cat.Store(sid)
				if ok && !st.Online {
					row["store_reason"] = st.Reason
				}
				if !ok || !st.Missing() {
					lostStore = false
				}
			}
		}
		switch {
		case forgetting:
		case lostStore, where == pool.WhereAbsent, where == pool.WherePurged:
			actions = append(actions, "forget")
		case busy:
		case where == pool.WhereLive && p.State == pool.StateLive && d.StoresOnline >= 1 && active >= 2:
			actions = append(actions, "drain")
		}
		row["actions"] = actions
	}
}

// returnedDirs looks, for `pool check`, whether a registered store that is there holds the
// history of a directory the catalog dropped with `dir-forget`: the lost disk is back. It reads
// only: one stat of <store>/dirs/<dir id> per store and forgotten directory.
func returnedDirs(cat pool.Catalog) []pool.ReturnedDir {
	var out []pool.ReturnedDir
	for _, f := range cat.Forgotten {
		if !pool.ValidID(f.ID) {
			continue
		}
		for _, st := range cat.Stores {
			if !st.Online || st.Path == "" {
				continue
			}
			if info, err := os.Stat(filepath.Join(st.Path, "dirs", f.ID)); err == nil && info.IsDir() {
				out = append(out, pool.ReturnedDir{DirID: f.ID, Name: f.Name, StoreID: st.ID})
			}
		}
	}
	return out
}

// ---------------- routes ----------------

// memberSeq reads the "member" of a forget or drain request: the seq of the member.
func memberSeq(body map[string]any) (int, *HTTPError) {
	n, ok := jsonInt(body["member"])
	if !ok || n < 1 || n > pool.MaxSeq {
		return 0, NewHTTPError(400, "invalid_argument", "member (the seq of the member, a positive integer) is required", nil)
	}
	return int(n), nil
}

// poolLostFilesAPI serves GET /api/pools/lost-files and GET /api/pools/lost-files/<name>.
func (a *AdminServer) poolLostFilesAPI(w http.ResponseWriter, method, rest string) {
	if method != http.MethodGet {
		WriteHTTPError(w, NewHTTPError(404, "not_found", "not_found", nil), adminBaseHeaders)
		return
	}
	if rest == "" {
		res, herr := a.svc.Pools.lostFiles("")
		if herr != nil {
			WriteHTTPError(w, herr, adminBaseHeaders)
			return
		}
		WriteJSON(w, 200, res, nil, adminBaseHeaders)
		return
	}
	a.svc.Pools.serveLostFile(w, strings.TrimPrefix(rest, "/"))
}

// poolDisksAPI serves the routes of one shared directory that take a disk out of it. It reports
// whether the route was one of them.
//
//	POST /api/pools/<id>/forget         {"member": <seq>, "confirm": true}
//	POST /api/pools/<id>/drain          {"member": <seq>, "discard_bin": false}
//	GET  /api/pools/<id>/drain
//	POST /api/pools/<id>/drain/cancel
//	GET  /api/pools/<id>/lost-files
func (a *AdminServer) poolDisksAPI(w http.ResponseWriter, method, id, action string, body map[string]any) bool {
	pm := a.svc.Pools
	ctx := context.Background()
	var res map[string]any
	var herr *HTTPError
	status := 200
	switch {
	case action == "forget" && method == http.MethodPost:
		var seq int
		if seq, herr = memberSeq(body); herr != nil {
			break
		}
		if confirmed, _ := body["confirm"].(bool); !confirmed {
			herr = NewHTTPError(400, "confirmation_required",
				"set confirm: true to forget a disk: the files on it are given up, and the list of them is all that is kept", nil)
			break
		}
		res, herr = pm.ForgetMember(ctx, id, seq)
	case action == "drain" && method == http.MethodPost:
		var seq int
		if seq, herr = memberSeq(body); herr != nil {
			break
		}
		discard := false
		if raw, has := body["discard_bin"]; has && raw != nil {
			b, ok := raw.(bool)
			if !ok {
				herr = NewHTTPError(400, "invalid_argument", "discard_bin must be true or false", nil)
				break
			}
			discard = b
		}
		status = 202
		res, herr = pm.StartDrain(ctx, id, seq, discard)
	case action == "drain" && method == http.MethodGet:
		res, herr = pm.DrainStatus(id)
	case action == "drain/cancel" && method == http.MethodPost:
		res, herr = pm.CancelDrain(ctx, id)
	case action == "lost-files" && method == http.MethodGet:
		res, herr = pm.lostFiles(id)
	default:
		return false
	}
	if herr != nil {
		WriteHTTPError(w, herr, adminBaseHeaders)
		return true
	}
	WriteJSON(w, status, res, nil, adminBaseHeaders)
	return true
}

// ---------------- reads during a drain ----------------

// poolReadTries bounds how often a download resolves its path again after the file moved under
// it (a drain moved it to another member between the look and the read).
const poolReadTries = 4

// heldErrorWriter lets a success answer of a handler through as it is written and holds an error
// answer (status 400 and above) back, so that the caller can decide to try again instead. An
// error answer is small; a success may be a large stream and is never buffered.
type heldErrorWriter struct {
	http.ResponseWriter
	header  http.Header
	status  int
	body    []byte
	through bool
}

// Header is the handler's own header map until it is known that the answer goes out.
func (h *heldErrorWriter) Header() http.Header {
	if h.through {
		return h.ResponseWriter.Header()
	}
	if h.header == nil {
		h.header = http.Header{}
	}
	return h.header
}

func (h *heldErrorWriter) WriteHeader(status int) {
	switch {
	case h.through:
		h.ResponseWriter.WriteHeader(status)
	case h.status != 0:
	case status >= 400:
		h.status = status
	default:
		h.pass()
		h.ResponseWriter.WriteHeader(status)
	}
}

func (h *heldErrorWriter) Write(b []byte) (int, error) {
	if !h.through && h.status == 0 {
		h.pass() // an implicit 200
	}
	if h.through {
		return h.ResponseWriter.Write(b)
	}
	h.body = append(h.body, b...)
	return len(b), nil
}

// pass copies the handler's headers to the real answer; from here on everything goes through.
func (h *heldErrorWriter) pass() {
	dst := h.ResponseWriter.Header()
	for k, v := range h.header {
		dst[k] = v
	}
	h.through = true
}

// holding reports whether an error answer is held back (nothing was sent).
func (h *heldErrorWriter) holding() bool { return !h.through && h.status != 0 }

// release sends the held error answer.
func (h *heldErrorWriter) release() {
	if !h.holding() {
		return
	}
	status, body := h.status, h.body
	h.pass()
	h.ResponseWriter.WriteHeader(status)
	_, _ = h.ResponseWriter.Write(body)
}
