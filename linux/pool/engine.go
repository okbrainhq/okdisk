package pool

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// PoolRegistry is what the Engine needs from the registry: the pools and the per-pool write
// mutex every surface shares. *Store satisfies it.
type PoolRegistry interface {
	Snapshot() (*Registry, error)
	Lock(poolID string) (unlock func())
}

// DefaultRetryAfter is how long a request-driven replay leaves an entry alone after one of its
// steps failed for a reason other than an unavailable store. The timer and the daemon start
// ignore it.
const DefaultRetryAfter = 5 * time.Second

// HookPoint names a place in the execution of a journal step where a test can stop the daemon.
type HookPoint string

const (
	// HookBeforeCommit: the journal entry is durable, the member commit of the step has not been
	// tried yet.
	HookBeforeCommit HookPoint = "before_commit"
	// HookAfterCommit: the member took the commit; the journal does not say so yet.
	HookAfterCommit HookPoint = "after_commit"
	// HookAfterRecord: the journal says the step is done.
	HookAfterRecord HookPoint = "after_record"
)

// Engine runs the operations of a pool that span members, through the journal, and applies the
// journal's hide filters to everything that is read (plan §3.3, §3.6).
//
// It holds no state of its own: the registry, the journal and the member operations are shared
// values, so an Engine is cheap to build per request.
//
// Locking. The write operations (DeleteFolder, RemoveEmptyFolder, MoveFolder, MoveFileOver,
// WriteGate) expect the caller to hold the pool's mutex (PoolRegistry.Lock), like every other
// write decision (Planner). Reconcile, ReconcilePool and BeforeRequest take it themselves.
//
// Roll forward only. Once an entry is written, the operation is going to be completed: a step
// that cannot run now is tried again by the reconciler; nothing is rolled back.
type Engine struct {
	Pools   PoolRegistry
	Journal *Journal
	Ops     MemberOps
	// Now is the clock; nil uses time.Now.
	Now func() time.Time
	// Hook, when set, is called around every member commit of a step. A non-nil error stops the
	// run at once, without another journal write, exactly as a daemon that died there would. It
	// exists for crash tests.
	Hook func(point HookPoint, op *Op, step int) error
	// Logf, when set, receives one line per finished or failed entry.
	Logf func(format string, args ...any)
	// RetryAfter overrides DefaultRetryAfter; negative means no pause.
	RetryAfter time.Duration
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e *Engine) logf(format string, args ...any) {
	if e.Logf != nil {
		e.Logf(format, args...)
	}
}

func (e *Engine) hook(point HookPoint, op *Op, step int) error {
	if e.Hook == nil {
		return nil
	}
	return e.Hook(point, op, step)
}

func activeIDs(members []Member) []string {
	active := ActiveMembers(members)
	ids := make([]string, len(active))
	for i, m := range active {
		ids[i] = m.DirID
	}
	return ids
}

// ---------------- reads: everything goes through the hide filters ----------------

// Hides returns the hide filters of the pending journal steps.
func (e *Engine) Hides() Hides {
	if e == nil || e.Journal == nil {
		return nil
	}
	return e.Journal.Hides()
}

// Probe runs one probe and applies the hide filters. It is the probe every surface decides on.
func (e *Engine) Probe(ctx context.Context, req ProbeRequest) (Facts, error) {
	facts, err := e.Ops.Probe(ctx, req)
	if err != nil {
		return Facts{}, err
	}
	e.Hides().FilterFacts(req.Args, &facts)
	return facts, nil
}

// List returns the merged children of folder ("" = pool root) across the active members, with
// the hide filters applied before the merge (MergeListing).
func (e *Engine) List(ctx context.Context, members []Member, folder string) (Listing, error) {
	if folder != "" && !ValidPath(folder) {
		return Listing{}, invalidPath(folder)
	}
	ids := activeIDs(members)
	if len(ids) == 0 {
		return Listing{}, &PlaceError{Kind: ErrUnavailable, Path: folder, Detail: "the pool has no active member"}
	}
	lf, err := e.Ops.ListFacts(ctx, ids, folder)
	if err != nil {
		return Listing{}, err
	}
	e.Hides().FilterListFacts(folder, &lf)
	return MergeListing(folder, members, lf)
}

// Planner returns the write planner of a pool over the filtered probe.
func (e *Engine) Planner(ctx context.Context, p *Pool) Planner {
	return Planner{Pool: p, Probe: func(req ProbeRequest) (Facts, error) { return e.Probe(ctx, req) }}
}

// ---------------- member states ----------------

type memberState int

const (
	memberUsable  memberState = iota // proven, store online and writable: a commit can be tried
	memberAway                       // uncertain proof, or the store is offline or read-only
	memberMissing                    // not a live directory of the catalog
	memberFailed                     // the proof failed hard
	memberUnknown                    // not a member of the pool
)

type memberStates struct {
	state  map[string]memberState
	detail map[string]string
}

func (ms memberStates) of(dirID string) memberState {
	if st, ok := ms.state[dirID]; ok {
		return st
	}
	return memberUnknown
}

// memberStates says, from one raw probe, which members of a pool can take a commit now.
func (e *Engine) memberStates(ctx context.Context, p *Pool) (memberStates, error) {
	ms := memberStates{state: map[string]memberState{}, detail: map[string]string{}}
	ids := p.MemberDirIDs()
	if len(ids) == 0 {
		return ms, nil
	}
	facts, err := e.Ops.Probe(ctx, ProbeRequest{MemberIDs: ids, Args: PathProbeArgs("")})
	if err != nil {
		return ms, err
	}
	for _, id := range ids {
		f, ok := facts.For(id)
		switch {
		case !ok:
			ms.state[id], ms.detail[id] = memberFailed, "the probe returned no facts for the member"
		case f.Proof() == ProofError && f.Error == "not_found":
			ms.state[id], ms.detail[id] = memberMissing, "the member directory is not a live directory of the catalog"
		case f.Proof() == ProofError:
			ms.state[id], ms.detail[id] = memberFailed, "the member failed its proof: "+f.Error
		case f.Proof() == ProofProven && f.Online && f.Writable:
			ms.state[id] = memberUsable
		default:
			ms.state[id], ms.detail[id] = memberAway, "the member's store is not available"
		}
	}
	return ms, nil
}

// ---------------- running steps ----------------

func clipError(msg string) string {
	if len(msg) > maxStepErrorBytes {
		return msg[:maxStepErrorBytes]
	}
	return msg
}

// note records why a pending step did not run. It writes the journal only when that changed.
func (e *Engine) note(op *Op, i int, code, msg string) (*Op, error) {
	msg = clipError(msg)
	if s := op.Steps[i]; s.ErrorCode == code && s.Error == msg {
		return op, nil
	}
	now := e.now().Unix()
	return e.Journal.Update(op.ID, now, func(o *Op) error {
		if i >= len(o.Steps) {
			return fmt.Errorf("journal entry %s has no step %d", o.ID, i)
		}
		o.Steps[i].ErrorCode, o.Steps[i].Error, o.Steps[i].Updated = code, msg, now
		return nil
	})
}

// throttled reports whether a request-driven replay should leave the entry alone for now.
func (e *Engine) throttled(op *Op) bool {
	pause := e.RetryAfter
	if pause == 0 {
		pause = DefaultRetryAfter
	}
	if pause < 0 {
		return false
	}
	at, ok := e.Journal.lastFailure(op.ID)
	return ok && e.now().Sub(at) < pause
}

// sourceAbsent verifies, with a raw probe of one member, that the member is proven and holds
// nothing at path. It is how a `not_found` on replay is told from any other `not_found` (a
// missing parent folder, a member directory that is gone).
func (e *Engine) sourceAbsent(ctx context.Context, dirID, path string) (bool, string) {
	facts, err := e.Ops.Probe(ctx, ProbeRequest{MemberIDs: []string{dirID}, Args: PathProbeArgs(path)})
	if err != nil {
		return false, err.Error()
	}
	f, ok := facts.For(dirID)
	switch {
	case !ok:
		return false, "the probe returned no facts for the member"
	case f.Proof() != ProofProven:
		if f.Error != "" {
			return false, "the member could not be proven: " + f.Error
		}
		return false, "the member could not be proven"
	case f.KindAtPath != KindNone:
		return false, "the path is still there"
	}
	return true, ""
}

// ensureParent creates the parent folder of path on a member that does not hold it. The core's
// move requires the parent in the directory it commits to; in a pool the folder may live on
// other members only (folders merge across members).
func (e *Engine) ensureParent(ctx context.Context, dirID, path string) error {
	parent, _ := SplitPath(path)
	if parent == "" {
		return nil
	}
	facts, err := e.Ops.Probe(ctx, ProbeRequest{MemberIDs: []string{dirID}, Args: PathProbeArgs(parent)})
	if err != nil {
		return err
	}
	f, ok := facts.For(dirID)
	if !ok || f.Proof() != ProofProven {
		return &PlaceError{Kind: ErrUnavailable, Path: parent, DirID: dirID, Detail: "the member could not be proven"}
	}
	switch f.KindAtPath {
	case KindFolder:
		return nil
	case KindFile:
		return &PlaceError{Kind: ErrConflict, Path: parent, DirID: dirID, Clash: ClashFileAtAncestor, Detail: "a parent of the destination is a file"}
	}
	return e.Ops.CreateFolder(ctx, dirID, parent)
}

// apply runs the member commit of one step. A `not_found` answer counts as "already applied"
// when the member no longer holds the source path (§3.3).
func (e *Engine) apply(ctx context.Context, s Step) (trashID, result string, err error) {
	switch s.Action {
	case ActFolderDelete:
		trashID, err = e.Ops.DeleteFolder(ctx, s.DirID, s.Path())
	case ActFolderRmdir:
		trashID, err = e.Ops.RemoveEmptyFolder(ctx, s.DirID, s.Path())
	case ActFolderRename:
		err = e.Ops.RenameFolder(ctx, s.DirID, s.Path(), s.NewPath())
	case ActFileDelete:
		trashID, err = e.Ops.DeleteFile(ctx, s.DirID, s.Path())
	case ActFileMove:
		if err = e.ensureParent(ctx, s.DirID, s.NewPath()); err == nil {
			err = e.Ops.MoveFile(ctx, s.DirID, s.Path(), s.NewPath())
		}
	default:
		return "", "", fmt.Errorf("this build cannot replay the action %q", s.Action)
	}
	if err == nil {
		if !ValidID(trashID) {
			trashID = ""
		}
		return trashID, ResultApplied, nil
	}
	if errors.Is(err, ErrNotFound) {
		if absent, why := e.sourceAbsent(ctx, s.DirID, s.Path()); absent {
			return "", ResultAlreadyApplied, nil
		} else if why != "" {
			err = fmt.Errorf("%w (%s)", err, why)
		}
	}
	return "", "", err
}

// execStep tries the member commit of step i and records the outcome. The returned error is not
// the step's: it means the run must stop (the journal could not be written, or a hook said so).
func (e *Engine) execStep(ctx context.Context, op *Op, i int) (*Op, error) {
	if err := e.hook(HookBeforeCommit, op, i); err != nil {
		return op, err
	}
	s := op.Steps[i]
	trashID, result, err := e.apply(ctx, s)
	now := e.now()
	if err != nil {
		code := StepErrFailed
		if errors.Is(err, ErrUnavailable) {
			code = StepErrUnavailable
		} else {
			e.Journal.noteFailure(op.ID, now)
			e.logf("WARNING okdisk.pools: journal entry %s (%s): step %d (%s) failed and stays pending: %v", op.ID, op.Kind, i+1, s.Action, err)
		}
		msg := clipError(err.Error())
		return e.Journal.Update(op.ID, now.Unix(), func(o *Op) error {
			st := &o.Steps[i]
			st.Attempts++
			st.ErrorCode, st.Error, st.Updated = code, msg, now.Unix()
			return nil
		})
	}
	if err := e.hook(HookAfterCommit, op, i); err != nil {
		return op, err
	}
	updated, err := e.Journal.Update(op.ID, now.Unix(), func(o *Op) error {
		st := &o.Steps[i]
		st.Attempts++
		st.State, st.TrashID, st.Result = StepDone, trashID, result
		st.ErrorCode, st.Error, st.Updated = "", "", now.Unix()
		return nil
	})
	if err != nil {
		return op, fmt.Errorf("a member took its commit, but the journal could not be updated: %w", err)
	}
	if updated.Done() {
		e.logf("INFO okdisk.pools: journal entry %s (%s %v) finished on all %d members", updated.ID, updated.Kind, updated.Args, len(updated.Steps))
	}
	if err := e.hook(HookAfterRecord, updated, i); err != nil {
		return updated, err
	}
	return updated, nil
}

// runSteps tries, in order, every pending step of op whose member can take a commit, and notes
// for the others why they wait. force ignores the pause after a hard failure. The returned error
// means the run was cut short (see execStep); the entry is returned as stored.
func (e *Engine) runSteps(ctx context.Context, op *Op, states memberStates, force bool) (*Op, error) {
	for i := 0; i < len(op.Steps); i++ {
		s := op.Steps[i]
		if s.State == StepDone {
			continue
		}
		var err error
		state := states.of(s.DirID)
		switch {
		case state == memberUsable && !KnownAction(s.Action):
			op, err = e.note(op, i, StepErrUnsupported, fmt.Sprintf("this build cannot replay the action %q", s.Action))
		case state == memberUsable && !force && e.throttled(op):
			// left alone for a moment; the timer tries again
		case state == memberUsable:
			op, err = e.execStep(ctx, op, i)
		case state == memberAway:
			op, err = e.note(op, i, StepErrUnavailable, states.detail[s.DirID])
		case state == memberMissing:
			op, err = e.note(op, i, "member_missing", states.detail[s.DirID])
		case state == memberFailed:
			op, err = e.note(op, i, StepErrFailed, states.detail[s.DirID])
		default:
			op, err = e.note(op, i, "not_a_member", "the directory is not a member of the shared directory")
		}
		if err != nil {
			return op, err
		}
		if op.Ordered && op.Steps[i].State != StepDone {
			break
		}
	}
	return op, nil
}

// ---------------- the reconciler ----------------

func (e *Engine) pool(poolID string) *Pool {
	reg, err := e.Pools.Snapshot()
	if err != nil || reg == nil {
		return nil
	}
	return reg.Pool(poolID)
}

// reconcileLocked replays the pending steps of one pool. The caller holds the pool's mutex.
// It returns the number of steps that became done.
func (e *Engine) reconcileLocked(ctx context.Context, poolID string, force bool) (int, error) {
	pending := e.Journal.Pending(poolID)
	if len(pending) == 0 {
		return 0, nil
	}
	ctx = context.WithoutCancel(ctx)
	p := e.pool(poolID)
	if p == nil {
		for _, op := range pending {
			for i, s := range op.Steps {
				if s.State != StepDone {
					if _, err := e.note(op, i, "pool_missing", "the shared directory is not in the registry"); err != nil {
						return 0, err
					}
					break
				}
			}
		}
		return 0, nil
	}
	states, err := e.memberStates(ctx, p)
	if err != nil {
		return 0, err
	}
	done := 0
	for _, op := range pending {
		before := op.PendingSteps()
		after, err := e.runSteps(ctx, op, states, force)
		if after != nil {
			done += before - after.PendingSteps()
		}
		if err != nil {
			return done, err
		}
	}
	return done, nil
}

// ReconcilePool replays the pending steps of one pool under its mutex.
func (e *Engine) ReconcilePool(ctx context.Context, poolID string, force bool) (int, error) {
	if !e.Journal.HasPending(poolID) {
		return 0, nil
	}
	unlock := e.Pools.Lock(poolID)
	defer unlock()
	return e.reconcileLocked(ctx, poolID, force)
}

// ReconcileSummary is the outcome of one pass over every pool.
type ReconcileSummary struct {
	Pools    int // pools that had pending steps
	Replayed int // steps that became done
	Pending  int // steps still pending afterwards
	Errors   []error
}

// Reconcile replays the pending steps of every pool: at daemon start and on the timer (§3.3).
// A step whose member is still away costs one probe and no command.
func (e *Engine) Reconcile(ctx context.Context) ReconcileSummary {
	var sum ReconcileSummary
	for _, poolID := range e.Journal.PendingPools() {
		sum.Pools++
		n, err := e.ReconcilePool(ctx, poolID, true)
		sum.Replayed += n
		if err != nil {
			sum.Errors = append(sum.Errors, fmt.Errorf("pool %s: %w", poolID, err))
		}
	}
	for _, op := range e.Journal.Pending("") {
		sum.Pending += op.PendingSteps()
	}
	return sum
}

// BeforeRequest is called before a request that touches a pool is served (§3.3: "before serving
// any request that touches a member with pending steps"). Without pending steps it costs a map
// lookup. With pending steps it probes the members once and, only if a pending step can run now
// (its store is back), takes the pool's mutex and replays. The caller must not hold the mutex.
func (e *Engine) BeforeRequest(ctx context.Context, poolID string) {
	if e == nil || e.Journal == nil || !e.Journal.HasPending(poolID) {
		return
	}
	p := e.pool(poolID)
	if p == nil {
		return
	}
	states, err := e.memberStates(ctx, p)
	if err != nil {
		return
	}
	runnable := false
	for _, op := range e.Journal.Pending(poolID) {
		if e.throttled(op) {
			continue
		}
		for _, s := range op.Steps {
			if s.State == StepDone {
				continue
			}
			if states.of(s.DirID) == memberUsable && KnownAction(s.Action) {
				runnable = true
			}
			if op.Ordered {
				break
			}
		}
	}
	if !runnable {
		return
	}
	unlock := e.Pools.Lock(poolID)
	defer unlock()
	if _, err := e.reconcileLocked(ctx, poolID, false); err != nil {
		e.logf("WARNING okdisk.pools: replaying the journal of shared directory %s: %v", poolID, err)
	}
}

// WriteGate is called by every write to a pool, under the pool's mutex, before it decides
// anything. It replays what can be replayed and then refuses the write (ErrUnavailable, 503 with
// Retry-After) while an earlier operation is half-applied in plain sight: a pending step without
// a hide filter (Op.Blocking), for example a folder rename that reached one disk only. Writing
// next to it could put one path on two disks. Pending deletes behind a hide filter block nothing.
func (e *Engine) WriteGate(ctx context.Context, p *Pool) error {
	if e == nil || e.Journal == nil || !e.Journal.HasPending(p.ID) {
		return nil
	}
	if _, err := e.reconcileLocked(ctx, p.ID, false); err != nil {
		return err
	}
	if e.Journal.Blocking(p.ID) {
		return &PlaceError{Kind: ErrUnavailable,
			Detail: "an earlier operation on this shared directory has not finished on every disk yet; it is retried automatically"}
	}
	return nil
}
