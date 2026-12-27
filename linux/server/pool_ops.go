package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"okdisk/pool"
)

// The pending-operation journal of shared directories in the daemon (linux/SHARED-MODE-PLAN.md
// §3.3, Phase 3): loading pool-ops.json, the engine every surface runs multi-member operations
// through, the reconciler (at start, on a timer, and before a request touches a pool with
// pending steps), what the admin sees of the journal, and `pool check`.
//
// The rules themselves (journal format, replay, hide filters, the folder operations) are in
// linux/pool: journal.go, engine.go, hide.go, folderops.go, check.go.

const (
	// DefaultPoolReconcileInterval is how often the reconciler looks whether a member with
	// pending steps has come back (plan §3.3).
	DefaultPoolReconcileInterval = 30 * time.Second

	// EnvPoolReconcileSeconds overrides the interval (whole seconds, at least 1).
	EnvPoolReconcileSeconds = "OKDISK_POOL_RECONCILE_SECONDS"

	// EnvPoolTestPause stops the daemon at a chosen place of a journalled operation so that a
	// test can kill the process exactly there. The value is "POINT:N:MARKER": at the N-th time
	// the engine passes POINT (before_commit, after_commit or after_record, counted over the
	// life of the process) it creates the file MARKER and then never continues. It is a test
	// hook; nothing sets it in production.
	EnvPoolTestPause = "OKDISK_POOL_TEST_PAUSE"
)

// loadJournal reads pool-ops.json. A file that cannot be used is left exactly as it is; pools
// are then not served, because nobody knows what a pending delete hides.
func (pm *PoolManager) loadJournal() {
	pm.reconcileEvery = DefaultPoolReconcileInterval
	if raw := os.Getenv(EnvPoolReconcileSeconds); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 1 {
			pm.reconcileEvery = time.Duration(n) * time.Second
		} else {
			log.Printf("WARNING okdisk.pools: ignoring %s=%q (whole seconds, at least 1)", EnvPoolReconcileSeconds, raw)
		}
	}
	pm.hook = poolTestPauseHook(os.Getenv(EnvPoolTestPause))
	if err := pm.journal.Load(); err != nil {
		pm.journalErr = err
		if errors.Is(err, pool.ErrJournalCorrupt) {
			log.Printf("ERROR okdisk.pools: %v. The file was left untouched and will not be overwritten; "+
				"shared directories are not served until it is repaired or removed by hand", err)
		} else {
			log.Printf("ERROR okdisk.pools: cannot load the pool journal: %v. Shared directories are not served", err)
		}
		return
	}
	if n := len(pm.journal.Pending("")); n > 0 {
		log.Printf("INFO okdisk.pools: %d operations of shared directories are pending in %s", n, pm.journal.Path())
	}
}

// poolTestPauseHook builds the hook of EnvPoolTestPause; nil when the variable is unset or
// malformed.
func poolTestPauseHook(spec string) func(pool.HookPoint, *pool.Op, int) error {
	if spec == "" {
		return nil
	}
	parts := strings.SplitN(spec, ":", 3)
	if len(parts) != 3 || parts[2] == "" {
		log.Printf("WARNING okdisk.pools: ignoring malformed %s", EnvPoolTestPause)
		return nil
	}
	n, err := strconv.Atoi(parts[1])
	if err != nil || n < 1 {
		log.Printf("WARNING okdisk.pools: ignoring malformed %s", EnvPoolTestPause)
		return nil
	}
	point, marker := pool.HookPoint(parts[0]), parts[2]
	var seen atomic.Int64
	log.Printf("WARNING okdisk.pools: %s is set: the daemon will stop at %s number %d (testing only)", EnvPoolTestPause, point, n)
	return func(p pool.HookPoint, op *pool.Op, step int) error {
		if p != point || seen.Add(1) != int64(n) {
			return nil
		}
		_ = os.WriteFile(marker, []byte(fmt.Sprintf("%s %s step %d\n", p, op.ID, step)), 0o600)
		select {} // wait to be killed
	}
}

// Snapshot returns the registry for serving. It fails while the registry or the journal cannot
// be used, so that no surface serves a pool then. With Lock and Engine it makes the PoolManager
// the pool source of the WebDAV share (dav.PoolSource).
func (pm *PoolManager) Snapshot() (*pool.Registry, error) {
	if pm.journalErr != nil {
		return nil, pm.journalErr
	}
	return pm.store.Snapshot()
}

// Lock takes the write mutex of one pool.
func (pm *PoolManager) Lock(poolID string) (unlock func()) { return pm.store.Lock(poolID) }

// LockMany takes the shared write lock once and then the per-pool mutexes in sorted order.
func (pm *PoolManager) LockMany(poolIDs ...string) (unlock func()) {
	return pm.store.LockMany(poolIDs...)
}

// Engine returns the engine over the daemon's registry, journal and member operations. It is
// built per call because tests swap pm.ops; it holds no state of its own.
func (pm *PoolManager) Engine() *pool.Engine {
	eng := &pool.Engine{
		Pools:   pm.store,
		Journal: pm.journal,
		Ops:     pm.ops,
		Hook:    pm.hook,
		Logf:    log.Printf,
		Disk:    pm.disk,
		LostDir: pool.LostDirPath(pm.svc.ServiceDir),
	}
	if pm.binErr == nil {
		eng.Bin = pm.bin
	}
	return eng
}

// Start replays the journal once, before any listener serves a request, and then starts the
// reconciler's timer. Service.Close stops it.
func (pm *PoolManager) Start() {
	if pm.journalErr != nil || pm.loadErr != nil {
		return
	}
	// A lost registry is rebuilt from the catalog, every pool is compared with the catalog
	// (plan §3.8), and what the journal still owes is replayed.
	pm.tryRebuild("start")
	pm.reconcileRegistry()
	pm.syncBinGroups()
	// A drain that was interrupted: the file it was moving is brought to exactly one member
	// before anything is served, and its runner goes on once the journal is replayed.
	pm.settleDrains()
	pm.reconcile("start")
	pm.resumeDrains()
	done := make(chan struct{})
	pm.statsMu.Lock()
	pm.reconcileDone = done
	pm.statsMu.Unlock()
	go func() {
		defer close(done)
		t := time.NewTicker(pm.reconcileEvery)
		defer t.Stop()
		for {
			select {
			case <-pm.stop:
				return
			case <-t.C:
				if pm.tryRebuild("timer") {
					pm.reconcileRegistry()
				}
				pm.reconcile("timer")
			}
		}
	}()
}

// Stop ends the reconciler's timer and waits for a pass that is running.
func (pm *PoolManager) Stop() {
	pm.stopDrains()
	pm.stopOnce.Do(func() {
		if pm.reconcileCancel != nil {
			pm.reconcileCancel()
		}
		close(pm.stop)
	})
	pm.statsMu.Lock()
	done := pm.reconcileDone
	pm.statsMu.Unlock()
	if done != nil {
		<-done
	}
}

// reconcile is one pass over every pool with pending steps. A step whose member is still away
// costs one probe; one whose store has come back is replayed.
func (pm *PoolManager) reconcile(why string) pool.ReconcileSummary {
	if len(pm.journal.PendingPools()) == 0 && !pm.anyUnsettled() {
		return pool.ReconcileSummary{}
	}
	ctx := pm.reconcileCtx
	if ctx == nil {
		ctx = context.Background()
	}
	sum := pm.Engine().Reconcile(ctx)
	pm.statsMu.Lock()
	pm.lastReconcile = time.Now()
	pm.statsMu.Unlock()
	for _, err := range sum.Errors {
		log.Printf("WARNING okdisk.pools: journal replay (%s): %v", why, err)
	}
	if sum.Replayed > 0 || why == "start" {
		log.Printf("INFO okdisk.pools: journal replay (%s): %d steps done, %d still pending in %d shared directories",
			why, sum.Replayed, sum.Pending, sum.Pools)
	}
	return sum
}

// journalView is what /api/status reports about the journal.
func (pm *PoolManager) journalView() map[string]any {
	out := map[string]any{"path": pm.journal.Path(), "loaded": pm.journalErr == nil,
		"reconcile_interval_seconds": int(pm.reconcileEvery / time.Second)}
	if pm.journalErr != nil {
		out["error"] = pm.journalErr.Error()
		out["corrupt"] = errors.Is(pm.journalErr, pool.ErrJournalCorrupt)
		return out
	}
	pending, waiting, stuck := 0, 0, 0
	for _, op := range pm.journal.Pending("") {
		pending++
		switch op.Status() {
		case pool.OpWaiting:
			waiting++
		case pool.OpStuck:
			stuck++
		}
	}
	out["pending"], out["waiting"], out["stuck"] = pending, waiting, stuck
	pm.statsMu.Lock()
	if !pm.lastReconcile.IsZero() {
		out["last_reconcile"] = pm.lastReconcile.Unix()
	}
	pm.statsMu.Unlock()
	return out
}

// opView describes one journal entry. Members are named by their seq; admin adds the member
// directory ids, which no user-facing answer may carry.
func opView(op *pool.Op, p *pool.Pool, admin bool) map[string]any {
	steps := make([]map[string]any, len(op.Steps))
	for i, s := range op.Steps {
		st := map[string]any{"action": string(s.Action), "state": string(s.State)}
		if p != nil {
			if m, ok := p.MemberByDirID(s.DirID); ok {
				st["seq"] = m.Seq
			}
		}
		if s.TrashID != "" {
			st["trash_id"] = s.TrashID
		}
		if s.State != pool.StepDone && s.ErrorCode != "" {
			st["waiting_for"] = s.ErrorCode
		}
		if admin {
			st["dir"] = s.DirID
			st["args"] = s.Args
			st["attempts"] = s.Attempts
			if s.Hide != nil {
				st["hide"] = *s.Hide
			}
			if s.Result != "" {
				st["result"] = s.Result
			}
			if s.Error != "" {
				st["error"] = s.Error
			}
			if s.Updated != 0 {
				st["updated"] = s.Updated
			}
		}
		steps[i] = st
	}
	out := map[string]any{
		"id": op.ID, "kind": string(op.Kind), "state": string(op.Status()),
		"pending": op.PendingSteps(), "members": steps,
	}
	if admin {
		out["pool"], out["args"], out["created"], out["ordered"] = op.Pool, op.Args, op.Created, op.Ordered
		if op.Finished != 0 {
			out["finished"] = op.Finished
		}
		if p != nil {
			out["pool_name"] = p.Name
		}
	}
	return out
}

// opsView is GET /api/pools/ops: every journal entry, newest first, pending and stuck ones
// together with the finished ones kept as history.
func (pm *PoolManager) opsView() map[string]any {
	out := map[string]any{"journal": pm.journalView()}
	ops := pm.journal.Ops()
	reg, _ := pm.store.Snapshot()
	views := make([]map[string]any, 0, len(ops))
	for i := len(ops) - 1; i >= 0; i-- {
		var p *pool.Pool
		if reg != nil {
			p = reg.Pool(ops[i].Pool)
		}
		views = append(views, opView(ops[i], p, true))
	}
	out["ops"] = views
	return out
}

// check is GET /api/pools/check (plan §3.6 `pool check`). It reads only: `status` for the
// catalog's directories, the journal, and one listing of all members per folder of every live
// shared directory.
func (pm *PoolManager) check(ctx context.Context) (map[string]any, *HTTPError) {
	if pm.loadErr != nil || !pm.store.Loaded() || pm.journalErr != nil {
		return nil, pm.unavailableError()
	}
	reg, err := pm.store.Snapshot()
	if err != nil {
		return nil, poolHTTPError(err)
	}
	status, err := pm.svc.Cli.RunWithOptions(RunOptions{Ctx: ctx, Timeout: 60 * time.Second}, "status")
	if err != nil {
		return nil, CLIHTTPError(err)
	}
	cat := catalogFromStatus(status)
	dirs := cat.Dirs
	ops := pm.ops
	started := time.Now()
	rep, err := pool.Check(pool.CheckInput{
		Registry: reg, Dirs: dirs, Ops: pm.journal.Ops(), Hides: pm.journal.Hides(), Returned: returnedDirs(cat),
		List: func(memberIDs []string, folder string) (pool.ListFacts, error) {
			if err := ctx.Err(); err != nil {
				return pool.ListFacts{}, err
			}
			return ops.ListFacts(ctx, memberIDs, folder)
		},
	})
	if err != nil {
		return nil, poolHTTPError(err)
	}
	return map[string]any{
		"ok": rep.OK, "pools": rep.Pools, "folders": rep.Folders, "truncated": rep.Truncated,
		"findings": rep.Findings, "pending_ops": rep.PendingOps, "waiting_ops": rep.WaitingOps, "stuck_ops": rep.StuckOps,
		"checked_at": started.Unix(), "seconds": time.Since(started).Seconds(),
	}, nil
}
