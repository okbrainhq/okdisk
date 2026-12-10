package pool

import (
	"context"
	"errors"
	"fmt"
)

// Whole-pool operations (plan §3.7, Phase 4): rename, scheduled delete, restore, permanent
// delete and adding a disk.
//
// The registry is the single source of truth. The state of a pool says where its member
// directories belong:
//
//	live     every member is a live directory
//	deleted  every member is in the bin
//	purging  every member is permanently deleted; then the registry entry goes too
//
// An operation therefore is one atomic registry write (the state, or the name) followed by
// Converge, which compares every member with the catalog (`status`) and writes and runs the
// journal steps that are still owed: dir_delete, trash_restore, trash_purge. A member whose
// store is away keeps its step pending, and the reconciler runs it when the store returns. The
// steps are derived from the registry and the catalog, so a daemon that dies between the
// registry write and the journal write loses nothing: the next Converge writes the steps again.
//
// A step is only run while the registry still asks for it (applyDir): a dir_delete in a pool
// that was restored in the meantime waits and is cancelled by the next Converge, never run.
//
// The caller holds the pool's mutex for every method here except Converge.

// ErrPoolState: the shared directory is not in a state that allows the operation (restoring a
// pool that is not deleted, purging one that is live). 409.
var ErrPoolState = errors.New("the shared directory is not in the right state")

var (
	// errStepWaits: a directory-level step cannot run because the pool or its member is not in
	// the state the step needs. It stays pending with StepErrPoolState.
	errStepWaits = errors.New("the step waits")
	// errStepMemberMissing: the member directory is not in the catalog any more.
	errStepMemberMissing = errors.New("the member directory is not in the catalog")
)

// BinnedMembers returns the members of a pool that are in the bin according to the registry
// (trash_id set), in seq order. In a live pool they are the members a restore has not reached
// yet: they take no part in serving, and the pool is degraded and read-only until they are back.
func BinnedMembers(members []Member) []Member {
	var out []Member
	for _, m := range sortedBySeq(members) {
		if m.State == MemberActive && m.TrashID != "" {
			out = append(out, m)
		}
	}
	return out
}

// Unsettled reports whether a pool's members may not be where its state wants them yet, as far
// as the registry knows: a pool being purged, a deleted pool with a member that has no bin item
// yet, a live pool with a member still in the bin. The reconciler converges such pools.
func Unsettled(p *Pool) bool {
	if p == nil {
		return false
	}
	switch p.State {
	case StatePurging:
		return true
	case StateDeleted:
		for _, m := range p.Members {
			if m.TrashID == "" {
				return true
			}
		}
	case StateLive:
		return len(BinnedMembers(p.Members)) > 0
	}
	return false
}

func (e *Engine) unsettledPools() []string {
	reg, err := e.Pools.Snapshot()
	if err != nil || reg == nil {
		return nil
	}
	var out []string
	for _, p := range reg.Pools {
		if Unsettled(p) {
			out = append(out, p.ID)
		}
	}
	return out
}

// ---------------- directory-level steps ----------------

// whereIs looks a member directory up in the catalog after the core answered `not_found`.
func (e *Engine) whereIs(ctx context.Context, dirID string) (string, CatalogDir, error) {
	cat, err := e.Ops.Catalog(ctx)
	if err != nil {
		return "", CatalogDir{}, err
	}
	if !cat.Usable {
		return "", CatalogDir{}, fmt.Errorf("%w: the catalog is not usable now", errStepWaits)
	}
	d, _ := cat.Dir(dirID)
	return cat.Where(dirID), d, nil
}

// applyDir runs a step on a member directory as a whole. It runs the step only while the
// registry asks for it, and reads a `not_found` answer with the catalog: the member may already
// be where the step wants it (an earlier attempt was committed).
func (e *Engine) applyDir(ctx context.Context, op *Op, s Step) (trashID, result string, err error) {
	if diskAction(s.Action) {
		// Forgetting a lost member and removing a drained one (forget.go, drain.go): the member
		// leaves the registry on the way, so these do not start from it.
		return e.applyDisk(ctx, op, s)
	}
	p := e.pool(op.Pool)
	if p == nil {
		return "", "", fmt.Errorf("%w: the shared directory is not in the registry", errStepMemberMissing)
	}
	m, ok := p.MemberByDirID(s.DirID)
	if !ok {
		return "", "", errors.New("the directory is not a member of the shared directory")
	}
	notFound := func(cause error) (string, CatalogDir, error) {
		where, d, werr := e.whereIs(ctx, s.DirID)
		if werr != nil {
			if errors.Is(werr, errStepWaits) {
				return "", d, werr
			}
			return "", d, fmt.Errorf("%w (the catalog could not be read: %v)", cause, werr)
		}
		return where, d, nil
	}
	switch s.Action {
	case ActDirRename:
		name, nerr := p.MemberDirName(m.Seq)
		if nerr != nil {
			return "", "", nerr
		}
		if err = e.Ops.RenameMember(ctx, s.DirID, name); err == nil {
			return "", ResultApplied, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return "", "", err
		}
		where, _, werr := notFound(err)
		switch {
		case werr != nil:
			return "", "", werr
		case where == WhereBin:
			return "", "", fmt.Errorf("%w: the member is in the bin; it is renamed once it is restored", errStepWaits)
		case where == WhereLive:
			return "", "", err
		}
		return "", "", fmt.Errorf("%w (%s)", errStepMemberMissing, where)

	case ActDirDelete:
		if p.State != StateDeleted && p.State != StatePurging {
			return "", "", fmt.Errorf("%w: the shared directory is not deleted", errStepWaits)
		}
		if trashID, err = e.Ops.DeleteMember(ctx, s.DirID); err == nil {
			if !ValidID(trashID) {
				trashID = ""
			}
			return trashID, ResultApplied, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return "", "", err
		}
		where, d, werr := notFound(err)
		switch {
		case werr != nil:
			return "", "", werr
		case where == WhereBin:
			return d.TrashID, ResultAlreadyApplied, nil
		case where == WhereLive:
			return "", "", err
		}
		return "", ResultMemberGone, nil

	case ActTrashRestore:
		if p.State != StateLive {
			return "", "", fmt.Errorf("%w: the shared directory is not live", errStepWaits)
		}
		if err = e.Ops.RestoreTrash(ctx, s.Args[ArgTrashID]); err == nil {
			return "", ResultApplied, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return "", "", err
		}
		where, d, werr := notFound(err)
		switch {
		case werr != nil:
			return "", "", werr
		case where == WhereLive:
			return "", ResultAlreadyApplied, nil
		case where == WhereBin && d.TrashID != s.Args[ArgTrashID] && ValidID(d.TrashID):
			// The member was restored and deleted again under another bin item.
			if err = e.Ops.RestoreTrash(ctx, d.TrashID); err == nil {
				return "", ResultApplied, nil
			}
			return "", "", err
		case where == WhereBin:
			return "", "", err
		}
		return "", "", fmt.Errorf("%w (%s): it cannot be restored", errStepMemberMissing, where)

	case ActTrashPurge:
		if p.State != StatePurging {
			return "", "", fmt.Errorf("%w: the shared directory is not being deleted permanently", errStepWaits)
		}
		if err = e.Ops.PurgeTrash(ctx, s.Args[ArgTrashID]); err == nil {
			return "", ResultApplied, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return "", "", err
		}
		where, d, werr := notFound(err)
		switch {
		case werr != nil:
			return "", "", werr
		case where == WherePurged || where == WhereAbsent:
			return "", ResultAlreadyApplied, nil
		case where == WhereBin && d.TrashID != s.Args[ArgTrashID] && ValidID(d.TrashID):
			if err = e.Ops.PurgeTrash(ctx, d.TrashID); err == nil {
				return "", ResultApplied, nil
			}
			return "", "", err
		case where == WhereLive:
			return "", "", fmt.Errorf("%w: the member is not in the bin yet", errStepWaits)
		}
		return "", "", err
	}
	return "", "", fmt.Errorf("this build cannot replay the action %q", s.Action)
}

// setMemberTrashID records in the registry that a member is in the bin (its bin item id) or
// live again (""). It writes only when that changes something.
func (e *Engine) setMemberTrashID(poolID, dirID, trashID string) error {
	if p := e.pool(poolID); p != nil {
		if m, ok := p.MemberByDirID(dirID); !ok || m.TrashID == trashID {
			return nil
		}
	}
	return e.Pools.Update(func(r *Registry) error {
		p := r.Pool(poolID)
		if p == nil {
			return nil
		}
		for i := range p.Members {
			if p.Members[i].DirID == dirID {
				p.Members[i].TrashID = trashID
			}
		}
		return nil
	})
}

// afterDirStep brings the registry in line with a directory-level step that just finished: a
// binned member gets its bin item id (the member is then no longer served), a restored one
// loses it (it is served again).
func (e *Engine) afterDirStep(op *Op, s Step) {
	if s.State != StepDone || (s.Result != ResultApplied && s.Result != ResultAlreadyApplied) {
		return
	}
	var err error
	switch s.Action {
	case ActDirDelete:
		if s.TrashID != "" {
			err = e.setMemberTrashID(op.Pool, s.DirID, s.TrashID)
		}
	case ActTrashRestore:
		err = e.setMemberTrashID(op.Pool, s.DirID, "")
	}
	if err != nil {
		e.logf("WARNING okdisk.pools: journal entry %s: the registry could not be updated after %s: %v (it is brought in line at the next pass)", op.ID, s.Action, err)
	}
}

// ---------------- convergence ----------------

// ConvergeResult is the outcome of bringing the members of one pool to the pool's state.
type ConvergeResult struct {
	// Pool is the registry entry afterwards; nil when the pool is not (or no longer) there.
	Pool *Pool
	// Removed: the pool was being deleted permanently, every member is gone, and the registry
	// entry was removed.
	Removed bool
	// Ops are the journal entries this run created, as stored at its end.
	Ops []*Op
	// Replayed counts the steps that became done; Pending the directory-level steps of the pool
	// that are still owed.
	Replayed int
	Pending  int
	// Skipped says why nothing was compared: the catalog is not usable now.
	Skipped string
}

// contraryActions are the pending directory-level steps a pool state makes obsolete: they are
// cancelled, never run.
var contraryActions = map[PoolState]map[StepAction]bool{
	StateLive:    {ActDirDelete: true, ActTrashPurge: true},
	StateDeleted: {ActTrashRestore: true, ActTrashPurge: true},
	StatePurging: {ActTrashRestore: true},
}

// Converge brings the members of one pool to where the pool's state wants them, under the
// pool's mutex (see the comment at the top of this file). cat, when not nil, is a catalog the
// caller already read; otherwise it is read here. It is safe to call at any time and does
// nothing for a pool that is settled.
func (e *Engine) Converge(ctx context.Context, poolID string, cat *Catalog) (ConvergeResult, error) {
	unlock := e.Pools.Lock(poolID)
	defer unlock()
	return e.convergeLocked(ctx, poolID, cat, true)
}

func (e *Engine) convergeLocked(ctx context.Context, poolID string, cat *Catalog, force bool) (ConvergeResult, error) {
	var res ConvergeResult
	ctx = context.WithoutCancel(ctx)
	var created []string
	finish := func(err error) (ConvergeResult, error) {
		for _, id := range created {
			if op := e.Journal.Get(id); op != nil {
				res.Ops = append(res.Ops, op)
			}
		}
		for _, op := range e.Journal.Pending(poolID) {
			for _, s := range op.Steps {
				if s.State != StepDone && DirLevel(s.Action) && s.Action != ActDirRename && !diskAction(s.Action) {
					res.Pending++
				}
			}
		}
		return res, err
	}
	// A pool being purged needs three rounds per member at most (dir_delete, trash_purge, and
	// the look that finds it gone); one more does no harm.
	for round := 0; round < 4; round++ {
		p := e.pool(poolID)
		res.Pool = p
		if p == nil {
			break
		}
		if p.State == StateNeedsReview {
			// Nothing is decided for the admin; steps on paths still replay.
			n, err := e.reconcileLocked(ctx, poolID, force)
			res.Replayed += n
			return finish(err)
		}
		if cat == nil {
			c, err := e.Ops.Catalog(ctx)
			if err != nil {
				return finish(fmt.Errorf("the catalog could not be read: %w", err))
			}
			cat = &c
		}
		if !cat.Usable {
			res.Skipped = "the catalog is not usable now (not initialised or not authoritative)"
			break
		}
		now := e.now().Unix()

		// 1. Steps the state no longer asks for are closed without running.
		for _, op := range e.Journal.Pending(poolID) {
			if _, err := e.Journal.Cancel(op.ID, now, "", func(s Step) bool { return contraryActions[p.State][s.Action] }); err != nil {
				return finish(err)
			}
		}

		// 2. The registry learns what the catalog says about each member; a purged pool goes.
		removed, err := e.syncMembers(p, *cat, now)
		if err != nil {
			return finish(err)
		}
		if removed {
			res.Removed, res.Pool = true, nil
			break
		}
		if p = e.pool(poolID); p == nil {
			res.Pool = nil
			break
		}
		res.Pool = p

		// 3. Steps that are owed and not in the journal yet.
		op, err := e.owedSteps(p, *cat)
		if err != nil {
			return finish(err)
		}
		if op != nil {
			if err := e.Journal.Add(op); err != nil {
				return finish(fmt.Errorf("the operation was not recorded: %w", err))
			}
			created = append(created, op.ID)
		}

		// 4. Run what can run now.
		n, err := e.reconcileLocked(ctx, poolID, force)
		res.Replayed += n
		if err != nil {
			return finish(err)
		}
		if op == nil && n == 0 {
			break
		}
		cat = nil // members moved: look again
	}
	if res.Pool != nil {
		res.Pool = e.pool(poolID)
	}
	return finish(nil)
}

// syncMembers writes what the catalog says about the members into the registry: the bin item id
// of a member in the bin, none for a live one. When the pool is being deleted permanently and no
// member is left in the catalog (or only as a purged directory), the registry entry is removed
// and what is still pending for it in the journal is closed.
func (e *Engine) syncMembers(p *Pool, cat Catalog, now int64) (removed bool, err error) {
	if p.State == StatePurging {
		left := 0
		for _, m := range p.Members {
			if w := cat.Where(m.DirID); w == WhereLive || w == WhereBin {
				left++
			}
		}
		if left == 0 {
			for _, op := range e.Journal.Pending(p.ID) {
				if _, err := e.Journal.Cancel(op.ID, now, ResultMemberGone, nil); err != nil {
					return false, err
				}
			}
			if err := e.Pools.Update(func(r *Registry) error { r.Remove(p.ID); return nil }); err != nil {
				return false, err
			}
			if e.Bin != nil {
				if err := e.Bin.RemovePool(p.ID); err != nil {
					e.logf("WARNING okdisk.pools: the bin groups of shared directory %s could not be removed: %v", p.ID, err)
				}
			}
			e.logf("INFO okdisk.pools: shared directory %q (%s) is permanently deleted; its registry entry is removed", p.Name, p.ID)
			return true, nil
		}
	}
	want := map[string]string{}
	for _, m := range p.Members {
		d, _ := cat.Dir(m.DirID)
		switch cat.Where(m.DirID) {
		case WhereBin:
			if ValidID(d.TrashID) && m.TrashID != d.TrashID {
				want[m.DirID] = d.TrashID
			}
		case WhereLive:
			if m.TrashID != "" {
				want[m.DirID] = ""
			}
		}
	}
	if len(want) == 0 {
		return false, nil
	}
	return false, e.Pools.Update(func(r *Registry) error {
		q := r.Pool(p.ID)
		if q == nil {
			return nil
		}
		for i := range q.Members {
			if v, ok := want[q.Members[i].DirID]; ok {
				q.Members[i].TrashID = v
			}
		}
		return nil
	})
}

// owedSteps returns a journal entry with the directory-level steps the pool's state asks for
// and the journal does not hold yet, or nil when nothing is owed.
func (e *Engine) owedSteps(p *Pool, cat Catalog) (*Op, error) {
	have := map[string]bool{}
	for _, op := range e.Journal.Pending(p.ID) {
		for _, s := range op.Steps {
			if s.State != StepDone {
				have[s.DirID+" "+string(s.Action)] = true
			}
		}
	}
	whole := ""
	var steps []Step
	add := func(m Member, action StepAction, args map[string]string) {
		if have[m.DirID+" "+string(action)] {
			return
		}
		st := Step{DirID: m.DirID, Action: action, Args: args, State: StepPending}
		if action == ActDirDelete {
			st.Hide = &whole // the whole member (plan §3.3)
		}
		steps = append(steps, st)
	}
	var kind OpKind
	for _, m := range sortedBySeq(p.Members) {
		d, _ := cat.Dir(m.DirID)
		where := cat.Where(m.DirID)
		binArgs := map[string]string{ArgTrashID: d.TrashID}
		switch p.State {
		case StateDeleted:
			kind = OpPoolDelete
			if where == WhereLive {
				add(m, ActDirDelete, nil)
			}
		case StateLive:
			kind = OpPoolRestore
			if where == WhereBin && ValidID(d.TrashID) {
				add(m, ActTrashRestore, binArgs)
			}
		case StatePurging:
			kind = OpPoolPurge
			switch {
			case where == WhereLive:
				add(m, ActDirDelete, nil)
			case where == WhereBin && ValidID(d.TrashID):
				add(m, ActTrashPurge, binArgs)
			}
		}
	}
	if len(steps) == 0 {
		return nil, nil
	}
	op, err := e.newOp(kind, p, map[string]string{ArgName: p.Name}, false)
	if err != nil {
		return nil, err
	}
	op.Steps = steps
	return op, nil
}

// ---------------- the operations ----------------

// LifecycleResult is the outcome of a whole-pool operation.
type LifecycleResult struct {
	// Pool is the registry entry after the operation; nil when it was removed.
	Pool *Pool
	// OldName is the name before a rename (or a restore under another name).
	OldName string
	// Member is the member AddMember created.
	Member Member
	// Ops are the journal entries the operation created, as stored now.
	Ops []*Op
	// Pending counts the member steps that have not run yet (a store is away).
	Pending int
	// Removed: a permanent delete finished and the registry entry is gone.
	Removed  bool
	Warnings []Warning
	// Deferred is a problem that came up after the registry was changed: the operation is
	// recorded and will be completed by the reconciler, but could not be carried on now.
	Deferred error
}

func poolNotFound() error {
	return &PlaceError{Kind: ErrNotFound, Detail: "directory not found"}
}

func (r *LifecycleResult) take(c ConvergeResult, err error) {
	r.Pool, r.Removed = c.Pool, c.Removed
	r.Ops = append(r.Ops, c.Ops...)
	r.Pending += c.Pending
	if err != nil && r.Deferred == nil {
		r.Deferred = err
	}
}

// refreshNames writes and runs a pool_rename entry: one dir_rename per member, so that the
// name embedded in the member directories (which the registry rebuild of §3.8 reads) follows
// the pool's name. Earlier rename entries that are still pending are closed: a replay always
// renames to the registry's current name, so they have nothing left to do.
func (e *Engine) refreshNames(ctx context.Context, p *Pool, oldName string) (*Op, error) {
	ctx = context.WithoutCancel(ctx)
	now := e.now().Unix()
	for _, old := range e.Journal.Pending(p.ID) {
		if old.Kind != OpPoolRename {
			continue
		}
		if _, err := e.Journal.Cancel(old.ID, now, "", func(s Step) bool { return s.Action == ActDirRename }); err != nil {
			return nil, err
		}
	}
	op, err := e.newOp(OpPoolRename, p, map[string]string{ArgName: p.Name, ArgOldName: oldName}, false)
	if err != nil {
		return nil, err
	}
	for _, m := range sortedBySeq(p.Members) {
		op.Steps = append(op.Steps, Step{DirID: m.DirID, Action: ActDirRename,
			Args: map[string]string{ArgName: p.Name}, State: StepPending})
	}
	if len(op.Steps) == 0 {
		return nil, nil
	}
	if err := e.Journal.Add(op); err != nil {
		return nil, err
	}
	return e.runSteps(ctx, op, memberStates{}, true)
}

// RenamePool renames a live pool (§3.7 "Rename"). The rename itself is one atomic registry
// write; from that write on every surface serves the pool under the new name. The members are
// then renamed best effort to refresh the embedded name; a member that is away keeps its step
// pending. Member names are never used for serving.
//
// plainDirNames are the names of the live core directories: pool names and plain directory
// names share one namespace (CheckNameFree). Errors, with nothing changed: ErrNotFound (no live
// pool with this id), ErrInvalidName, ErrNameClash, and what WriteGate refuses.
func (e *Engine) RenamePool(ctx context.Context, poolID, name string, plainDirNames []string) (*LifecycleResult, error) {
	p := e.pool(poolID)
	if p == nil || p.State != StateLive {
		return nil, poolNotFound()
	}
	if err := ValidatePoolName(name); err != nil {
		return nil, err
	}
	res := &LifecycleResult{Pool: p, OldName: p.Name}
	if name == p.Name {
		return res, nil
	}
	if err := e.WriteGate(ctx, p); err != nil {
		return nil, err
	}
	err := e.Pools.Update(func(r *Registry) error {
		q := r.Pool(poolID)
		if q == nil || q.State != StateLive {
			return poolNotFound()
		}
		if err := r.CheckNameFree(name, plainDirNames, poolID); err != nil {
			return err
		}
		q.Name = name
		return nil
	})
	if err != nil {
		return nil, err
	}
	res.Pool = e.pool(poolID)
	e.logf("INFO okdisk.pools: shared directory %s renamed from %q to %q", poolID, res.OldName, name)
	op, err := e.refreshNames(ctx, res.Pool, res.OldName)
	if op != nil {
		res.Ops = append(res.Ops, op)
		res.Pending = op.PendingSteps()
	}
	res.Deferred = err
	return res, nil
}

// DeletePool schedules the delete of a pool (§3.7 "Delete"): the registry entry becomes
// `deleted`, and from that write on no surface serves the pool, including the part on a disk
// that is away. Every member that is there goes into the bin (`dir-delete`) and its bin item id
// is recorded; a member that is away keeps a pending step and is deleted by the reconciler when
// its store returns, before anything from that store is served. The name is free for reuse at
// once.
//
// A pool under review (needs_review) is deleted the same way ("delete all"). Deleting a pool
// that is already deleted only carries the pending steps on. Errors, with nothing changed:
// ErrNotFound, ErrPoolState (the pool is being deleted permanently).
func (e *Engine) DeletePool(ctx context.Context, poolID string) (*LifecycleResult, error) {
	p := e.pool(poolID)
	if p == nil {
		return nil, poolNotFound()
	}
	if p.State == StatePurging {
		return nil, fmt.Errorf("%w: it is being deleted permanently", ErrPoolState)
	}
	res := &LifecycleResult{Pool: p}
	if p.State != StateDeleted {
		now := e.now().Unix()
		err := e.Pools.Update(func(r *Registry) error {
			q := r.Pool(poolID)
			if q == nil {
				return poolNotFound()
			}
			if q.State == StatePurging {
				return fmt.Errorf("%w: it is being deleted permanently", ErrPoolState)
			}
			q.State = StateDeleted
			q.DeletedAt = &now
			return nil
		})
		if err != nil {
			return nil, err
		}
		e.logf("INFO okdisk.pools: shared directory %q (%s) is deleted; its %d members go into the bin", p.Name, poolID, len(p.Members))
	}
	res.take(e.convergeLocked(ctx, poolID, nil, true))
	if res.Pool == nil {
		res.Pool = e.pool(poolID)
	}
	return res, nil
}

// RestorePool brings a deleted pool back (§3.7 "Restore"): the registry entry becomes `live`,
// pending delete steps are cancelled (those members were never binned and simply stay live),
// and every binned member is restored (`trash-restore`). A member that cannot be restored now
// keeps a pending step; until it is back the pool is served without it, degraded and read-only.
// A pool under review (needs_review) is restored the same way ("restore all").
//
// Name. A pool comes back under its own name, or under name when that is not empty. Like the
// core's `trash-restore` of a directory, a restore never takes a name that is in use: if a live
// pool or a plain directory has the name, the answer is ErrNameClash and nothing changes; the
// caller restores under another name (FallbackName is the suggestion).
//
// Errors, with nothing changed: ErrNotFound, ErrPoolState (the pool is not deleted),
// ErrInvalidName, ErrNameClash.
func (e *Engine) RestorePool(ctx context.Context, poolID, name string, plainDirNames []string) (*LifecycleResult, error) {
	p := e.pool(poolID)
	if p == nil {
		return nil, poolNotFound()
	}
	if p.State != StateDeleted && p.State != StateNeedsReview {
		return nil, fmt.Errorf("%w: only a deleted shared directory can be restored (this one is %s)", ErrPoolState, p.State)
	}
	if name == "" {
		name = p.Name
	}
	if err := ValidatePoolName(name); err != nil {
		return nil, err
	}
	res := &LifecycleResult{OldName: p.Name}
	err := e.Pools.Update(func(r *Registry) error {
		q := r.Pool(poolID)
		if q == nil {
			return poolNotFound()
		}
		if q.State != StateDeleted && q.State != StateNeedsReview {
			return fmt.Errorf("%w: only a deleted shared directory can be restored", ErrPoolState)
		}
		if err := r.CheckNameFree(name, plainDirNames, poolID); err != nil {
			return err
		}
		q.Name, q.State, q.DeletedAt = name, StateLive, nil
		return nil
	})
	if err != nil {
		return nil, err
	}
	e.logf("INFO okdisk.pools: shared directory %q (%s) is restored", name, poolID)
	res.take(e.convergeLocked(ctx, poolID, nil, true))
	if res.Pool == nil {
		res.Pool = e.pool(poolID)
	}
	if name != res.OldName && res.Pool != nil {
		op, err := e.refreshNames(ctx, res.Pool, res.OldName)
		if op != nil {
			res.Ops = append(res.Ops, op)
		}
		if err != nil && res.Deferred == nil {
			res.Deferred = err
		}
	}
	return res, nil
}

// PurgePool deletes a deleted pool permanently (§3.7 "Permanent delete"): the registry entry
// becomes `purging`, every member's bin item is purged (`trash-purge`; a member that never
// reached the bin is deleted first), and when no member is left the registry entry is removed.
// A member whose store cannot take the purge keeps a pending step. Space returns only after
// `cleanup`, as for any purged directory.
//
// Errors, with nothing changed: ErrNotFound, ErrPoolState (the pool is not deleted: delete it
// first).
func (e *Engine) PurgePool(ctx context.Context, poolID string) (*LifecycleResult, error) {
	p := e.pool(poolID)
	if p == nil {
		return nil, poolNotFound()
	}
	if p.State != StateDeleted && p.State != StatePurging {
		return nil, fmt.Errorf("%w: only a deleted shared directory can be deleted permanently (this one is %s)", ErrPoolState, p.State)
	}
	res := &LifecycleResult{Pool: p}
	if p.State != StatePurging {
		err := e.Pools.Update(func(r *Registry) error {
			q := r.Pool(poolID)
			if q == nil {
				return poolNotFound()
			}
			if q.State != StateDeleted && q.State != StatePurging {
				return fmt.Errorf("%w: only a deleted shared directory can be deleted permanently", ErrPoolState)
			}
			q.State = StatePurging
			return nil
		})
		if err != nil {
			return nil, err
		}
		e.logf("INFO okdisk.pools: shared directory %q (%s) is being deleted permanently", p.Name, poolID)
	}
	res.take(e.convergeLocked(ctx, poolID, nil, true))
	if res.Pool == nil && !res.Removed {
		res.Pool = e.pool(poolID)
	}
	return res, nil
}

// AddMemberRequest describes the disk to add to a pool.
type AddMemberRequest struct {
	StoreID string
	// Stores are all registered stores (`insights`), for the same checks pool creation makes.
	Stores []StoreInfo
	// AllowSharedFilesystem turns the distinct-filesystem refusal into a warning (testing only).
	AllowSharedFilesystem bool
}

// AddMember adds a disk to a live pool (§3.7 "Add a disk"): one new member directory on the
// store, then the registry entry. No data moves; new files start to land on the new member by
// placement (it usually has the most room).
//
// The store must be registered (ErrNotFound) and online (ErrUnavailable), must not already hold
// a member of this pool (ErrInvalidArgument), and must lie on another filesystem than every
// member the pool has (ErrInsufficientStores), the rule pool creation applies.
//
// The member's seq is reserved in the registry before the directory is created, so a daemon
// that dies in between leaves an unregistered member directory (reported by `pool check`) and
// a seq that is not used again, never two directories with one name. If the registry cannot be
// written after the directory was created, the directory is removed again.
func (e *Engine) AddMember(ctx context.Context, poolID string, req AddMemberRequest) (*LifecycleResult, error) {
	p := e.pool(poolID)
	if p == nil || p.State != StateLive {
		return nil, poolNotFound()
	}
	if !ValidID(req.StoreID) {
		return nil, fmt.Errorf("%w: invalid store id", ErrInvalidArgument)
	}
	if err := e.WriteGate(ctx, p); err != nil {
		return nil, err
	}
	byID := make(map[string]StoreInfo, len(req.Stores))
	for _, s := range req.Stores {
		byID[s.ID] = s
	}
	store, ok := byID[req.StoreID]
	if !ok {
		return nil, fmt.Errorf("%w: store %s is not registered", ErrNotFound, req.StoreID)
	}
	if !store.Online {
		return nil, fmt.Errorf("%w: store %s is offline", ErrUnavailable, req.StoreID)
	}
	cat, err := e.Ops.Catalog(ctx)
	if err != nil {
		return nil, fmt.Errorf("the catalog could not be read: %w", err)
	}
	res := &LifecycleResult{}
	for _, m := range p.Members {
		d, found := cat.Dir(m.DirID)
		if !found {
			continue
		}
		for _, sid := range d.Stores {
			if sid == req.StoreID {
				return nil, fmt.Errorf("%w: the shared directory already has a member on store %s", ErrInvalidArgument, req.StoreID)
			}
			other, known := byID[sid]
			if !known || !other.HasFSDev || !store.HasFSDev || other.FSDev != store.FSDev {
				continue
			}
			if !req.AllowSharedFilesystem {
				return nil, fmt.Errorf("%w: store %s is on the same filesystem as store %s, which already holds a member of this shared directory",
					ErrInsufficientStores, req.StoreID, sid)
			}
			res.Warnings = append(res.Warnings, Warning{Code: "stores_share_filesystem",
				Message: fmt.Sprintf("stores %s and %s are on the same filesystem", req.StoreID, sid)})
		}
	}
	if len(res.Warnings) == 0 && store.SharesFilesystem && !store.HasFSDev {
		res.Warnings = append(res.Warnings, Warning{Code: "stores_share_filesystem",
			Message: fmt.Sprintf("store %s shares its filesystem with another store", req.StoreID)})
	}

	// Reserve the seq first: it is part of the directory name.
	seq := 0
	err = e.Pools.Update(func(r *Registry) error {
		q := r.Pool(poolID)
		if q == nil || q.State != StateLive {
			return poolNotFound()
		}
		var terr error
		seq, terr = q.TakeSeq()
		return terr
	})
	if err != nil {
		return nil, err
	}
	name, err := MemberDirName(poolID, seq, p.Name)
	if err != nil {
		return nil, err
	}
	dirID, err := e.Ops.CreateMember(ctx, name, req.StoreID)
	if err != nil {
		return nil, err
	}
	err = e.Pools.Update(func(r *Registry) error {
		q := r.Pool(poolID)
		if q == nil || q.State != StateLive {
			return poolNotFound()
		}
		return q.AddMember(seq, dirID)
	})
	if err != nil {
		if left := rollbackMembers(ctx, e.Ops, []string{dirID}); len(left) > 0 {
			return nil, &CreateError{Err: err, Seq: seq, StoreID: req.StoreID, Leftovers: left}
		}
		return nil, err
	}
	res.Pool = e.pool(poolID)
	res.Member = Member{Seq: seq, DirID: dirID, State: MemberActive}
	e.logf("INFO okdisk.pools: shared directory %q (%s) got member %d on store %s", p.Name, poolID, seq, req.StoreID)
	return res, nil
}

// ---------------- the bin of a live pool ----------------

// BinItem is one bin item of a member of a pool: a file or a folder the member holds in its
// bin, with the logical path it had in the pool.
type BinItem struct {
	DirID   string
	TrashID string
	Path    string
	Kind    PathKind
}

// RestoreBinItems restores bin items of a live pool to their original paths (§3.7 "Bin"). The
// items are those of one row of the bin: one item, or the items one journal entry created (a
// folder delete makes one per member).
//
// Before anything is restored the conflict check of §3.4 runs across all members, with the same
// outcome a restore has in a plain directory, where it never overwrites: if the pool holds
// anything at an item's path on any member (a file, an explicit or implied folder), or a file
// at a parent of the path, the answer is ErrConflict and nothing changes. Restoring into one
// member what another member holds as well would break the one-path-one-member rule.
//
// Every member that holds one of the items must be able to take a commit now (ErrUnavailable
// otherwise, nothing changed). opID, when it names a journal entry that still has pending
// steps, is the entry that created the items: its pending steps are cancelled, so the part of
// the folder on a member that was away when the folder was deleted, and was therefore never
// removed, comes back with the rest.
//
// It returns the ids of the items that were restored. An error after the first restore leaves
// the others in the bin.
func (e *Engine) RestoreBinItems(ctx context.Context, p *Pool, items []BinItem, opID string) ([]string, error) {
	if p == nil || p.State != StateLive {
		return nil, poolNotFound()
	}
	if len(items) == 0 {
		return nil, nil
	}
	if err := e.WriteGate(ctx, p); err != nil {
		return nil, err
	}
	checked := map[string]Facts{}
	for _, it := range items {
		m, ok := p.MemberByDirID(it.DirID)
		if !ok || m.TrashID != "" {
			return nil, fmt.Errorf("%w: the bin item does not belong to a member that is served", ErrPoolState)
		}
		if !ValidPath(it.Path) {
			return nil, invalidPath(it.Path)
		}
		facts, seen := checked[it.Path]
		if !seen {
			var err error
			if facts, err = e.probePath(ctx, p, it.Path); err != nil {
				return nil, err
			}
			checked[it.Path] = facts
			for _, f := range facts.Members {
				fm, _ := p.MemberByDirID(f.DirID)
				switch {
				case f.Proof() == ProofError:
					return nil, &PlaceError{Kind: ErrMemberFailed, Path: it.Path, Seq: fm.Seq, DirID: f.DirID,
						Detail: "a member could not be checked: " + f.Error}
				case f.KindAtPath == KindFile:
					return nil, &PlaceError{Kind: ErrConflict, Path: it.Path, Seq: fm.Seq, DirID: f.DirID, Clash: ClashFileAtPath,
						Detail: "a file exists at the path of the bin item (a restore never overwrites)"}
				case f.KindAtPath == KindFolder:
					return nil, &PlaceError{Kind: ErrConflict, Path: it.Path, Seq: fm.Seq, DirID: f.DirID, Clash: ClashFolderAtPath,
						Detail: "a folder exists at the path of the bin item (a restore never overwrites)"}
				case f.FileAtAncestor:
					return nil, &PlaceError{Kind: ErrConflict, Path: it.Path, Seq: fm.Seq, DirID: f.DirID, Clash: ClashFileAtAncestor,
						Detail: "a parent of the path of the bin item is a file"}
				}
			}
		}
		if f, ok := facts.For(it.DirID); !ok || !f.Usable() {
			return nil, &PlaceError{Kind: ErrUnavailable, Path: it.Path, Seq: m.Seq, DirID: it.DirID,
				Detail: "the disk that holds the bin item is not available now"}
		}
	}
	ctx = context.WithoutCancel(ctx)
	if opID != "" {
		if op := e.Journal.Get(opID); op != nil && op.Pool == p.ID && !op.Done() {
			if _, err := e.Journal.Cancel(opID, e.now().Unix(), "", nil); err != nil {
				return nil, err
			}
		}
	}
	var restored []string
	for _, it := range items {
		if err := e.Ops.RestoreTrash(ctx, it.TrashID); err != nil {
			return restored, err
		}
		restored = append(restored, it.TrashID)
	}
	if e.Bin != nil {
		if err := e.Bin.RemoveItems(restored); err != nil {
			e.logf("WARNING okdisk.pools: the bin groups could not be updated: %v", err)
		}
	}
	return restored, nil
}

// PurgeBinItems permanently removes bin items of a live pool (one row of the bin). It returns
// the ids that were purged; an item that is already gone counts as purged.
func (e *Engine) PurgeBinItems(ctx context.Context, p *Pool, items []BinItem) ([]string, error) {
	ctx = context.WithoutCancel(ctx)
	var purged []string
	for _, it := range items {
		if err := e.Ops.PurgeTrash(ctx, it.TrashID); err != nil && !errors.Is(err, ErrNotFound) {
			return purged, err
		}
		purged = append(purged, it.TrashID)
	}
	if e.Bin != nil {
		if err := e.Bin.RemoveItems(purged); err != nil {
			e.logf("WARNING okdisk.pools: the bin groups could not be updated: %v", err)
		}
	}
	return purged, nil
}
