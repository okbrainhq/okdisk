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
	// Update applies fn to a copy of the registry and stores it atomically (Store.Update). The
	// whole-pool operations change the registry through it.
	Update(fn func(r *Registry) error) error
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
// that cannot run now is tried again by the reconciler; nothing is rolled back. The one way out
// is Journal.Cancel, which closes steps that have not run: a restore uses it for the delete
// steps of members that never reached the bin (lifecycle.go).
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
	// Bin, when set, records which bin items one journal entry created (BinGroups), so that the
	// bin can show them as one row after the entry has left the journal's history.
	Bin *BinGroups
	// Disk are the operations "forget lost disk" and "drain disk" need beyond MemberOps
	// (disks.go). Without it those two operations are refused.
	Disk DiskOps
	// LostDir is the directory the lists of lost files are written to before a member is
	// forgotten (forget.go): <service-dir>/pool-lost.
	LostDir string

	// onDiskErr, when set, receives the typed error of a failed step of a forget or a drain
	// (the journal keeps only its text). The operation that started the entry answers with it.
	onDiskErr func(error)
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

// maxStableReads bounds how often StableHides repeats a read that the journal overtook.
const maxStableReads = 8

// StableHides runs read, which takes raw facts from the core (a probe or a listing), and returns
// the hide filters that were in force for the whole of it. The filters and the facts belong
// together: a drain hides the destination's copy of the file it moves, then flips to hiding the
// source's, then forgets the file (drain.go). A reader that took the facts under one of these
// states and the filters under the next would see the file on two members, or on none. Writers
// hold the pool's mutex, under which nothing of that changes; readers do not (a read must not
// wait behind the move of a large file), so their read is repeated when the journal changed
// while it ran. After maxStableReads tries the last one stands.
func (e *Engine) StableHides(read func() error) (Hides, error) {
	if e == nil || e.Journal == nil {
		return nil, read()
	}
	for try := 1; ; try++ {
		before := e.Journal.Seq()
		if err := read(); err != nil {
			return nil, err
		}
		hides, after := e.Journal.HidesSeq()
		if after == before || try >= maxStableReads {
			return hides, nil
		}
	}
}

// JournalSeq returns the change counter of the journal (0 without one). A reader that resolved
// a path and then failed to open it compares the counter: if it moved, the file may just have
// been moved by a drain, and the path is resolved again.
func (e *Engine) JournalSeq() uint64 {
	if e == nil || e.Journal == nil {
		return 0
	}
	return e.Journal.Seq()
}

// Probe runs one probe and applies the hide filters. It is the probe every surface decides on.
func (e *Engine) Probe(ctx context.Context, req ProbeRequest) (Facts, error) {
	var facts Facts
	hides, err := e.StableHides(func() (err error) {
		facts, err = e.Ops.Probe(ctx, req)
		return err
	})
	if err != nil {
		return Facts{}, err
	}
	hides.FilterFacts(req.Args, &facts)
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
	var lf ListFacts
	hides, err := e.StableHides(func() (err error) {
		lf, err = e.Ops.ListFacts(ctx, ids, folder)
		return err
	})
	if err != nil {
		return Listing{}, err
	}
	hides.FilterListFacts(folder, &lf)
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
	// poolNotLive: the pool is deleted, being purged or under review, so a member that is not a
	// live directory is expected (it is in the bin) and its steps wait for the pool.
	poolNotLive bool
	// binned are the members the registry holds as binned (a restore has not reached them yet):
	// their steps wait for the restore.
	binned map[string]bool
}

func (ms memberStates) of(dirID string) memberState {
	if st, ok := ms.state[dirID]; ok {
		return st
	}
	return memberUnknown
}

// memberStates says, from one raw probe, which members of a pool can take a commit now.
func (e *Engine) memberStates(ctx context.Context, p *Pool) (memberStates, error) {
	ms := memberStates{state: map[string]memberState{}, detail: map[string]string{}, poolNotLive: p.State != StateLive, binned: map[string]bool{}}
	for _, m := range BinnedMembers(p.Members) {
		ms.binned[m.DirID] = true
	}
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
func (e *Engine) apply(ctx context.Context, op *Op, s Step) (trashID, result string, err error) {
	if DirLevel(s.Action) {
		return e.applyDir(ctx, op, s)
	}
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
	trashID, result, err := e.apply(ctx, op, s)
	now := e.now()
	if Stopped(err) {
		return op, err // a crash-test hook inside the step: nothing more is written
	}
	if err != nil {
		code := StepErrFailed
		switch {
		case errors.Is(err, errStepWaits):
			// The step waits for the pool or its member to change state. A request-driven
			// replay leaves it alone for a moment, like a step that failed.
			code = StepErrPoolState
			e.Journal.noteFailure(op.ID, now)
		case errors.Is(err, ErrUnavailable):
			code = StepErrUnavailable
			if DirLevel(s.Action) {
				// Nothing told us beforehand that the store is away: do not try on every request.
				e.Journal.noteFailure(op.ID, now)
			}
		case errors.Is(err, errStepMemberMissing):
			code = StepErrMemberMissing
			e.Journal.noteFailure(op.ID, now)
		default:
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
	if DirLevel(s.Action) {
		e.afterDirStep(updated, updated.Steps[i])
	} else if trashID != "" && e.Bin != nil {
		// The link the bin needs to show the items of one operation as one row (plan §3.7).
		if err := e.Bin.Record(updated); err != nil {
			e.logf("WARNING okdisk.pools: the bin group of journal entry %s could not be recorded: %v", updated.ID, err)
		}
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
		case backgroundAction(s.Action):
			// The moving of a drain takes hours and has its own runner (Engine.RunDrain): a
			// replay driven by a request or by the timer leaves it alone.
		case DirLevel(s.Action):
			// A step on a member directory as a whole is not gated by a probe (a probe cannot
			// see a directory in the bin): it is tried, and its answer says why it waits.
			if force || !e.throttled(op) {
				op, err = e.execStep(ctx, op, i)
			}
		case state == memberUsable && !KnownAction(s.Action):
			op, err = e.note(op, i, StepErrUnsupported, fmt.Sprintf("this build cannot replay the action %q", s.Action))
		case state == memberUsable && !force && e.throttled(op):
			// left alone for a moment; the timer tries again
		case state == memberUsable:
			op, err = e.execStep(ctx, op, i)
		case state == memberAway:
			op, err = e.note(op, i, StepErrUnavailable, states.detail[s.DirID])
		case state == memberMissing && (states.poolNotLive || states.binned[s.DirID]):
			op, err = e.note(op, i, StepErrPoolState, "the member is in the bin; the step runs when the shared directory is restored")
		case state == memberMissing:
			op, err = e.note(op, i, StepErrMemberMissing, states.detail[s.DirID])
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
	// Only steps on paths are gated by a probe of the members.
	states := memberStates{state: map[string]memberState{}, detail: map[string]string{}, poolNotLive: p.State != StateLive}
	if needsProbe(pending) {
		var err error
		if states, err = e.memberStates(ctx, p); err != nil {
			return 0, err
		}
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

// needsProbe reports whether any pending step works on a path (and is therefore gated by the
// state of its member as a probe shows it).
func needsProbe(pending []*Op) bool {
	for _, op := range pending {
		for _, s := range op.Steps {
			if s.State != StepDone && !DirLevel(s.Action) {
				return true
			}
		}
	}
	return false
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
	// Pools whose members are not where the registry wants them (a delete, restore or purge
	// that has not reached every member) are brought there first; that replays their steps too.
	converged := map[string]bool{}
	for _, poolID := range e.unsettledPools() {
		converged[poolID] = true
		sum.Pools++
		res, err := e.Converge(ctx, poolID, nil)
		sum.Replayed += res.Replayed
		if err != nil {
			sum.Errors = append(sum.Errors, fmt.Errorf("pool %s: %w", poolID, err))
		}
	}
	for _, poolID := range e.Journal.PendingPools() {
		if converged[poolID] {
			continue
		}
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
	pending := e.Journal.Pending(poolID)
	states := memberStates{state: map[string]memberState{}, detail: map[string]string{}}
	if needsProbe(pending) {
		var err error
		if states, err = e.memberStates(ctx, p); err != nil {
			return
		}
	}
	runnable := false
	for _, op := range pending {
		if e.throttled(op) {
			continue
		}
		for _, s := range op.Steps {
			if s.State == StepDone {
				continue
			}
			if diskAction(s.Action) {
				// A forget or a drain is carried on by the operation itself, by its runner, by
				// the daemon's start and by the timer. A request that only reads does not wait
				// for it behind the pool's mutex.
			} else if DirLevel(s.Action) {
				// Whether it can run is only known by trying; the pause after an attempt that
				// did not succeed (throttled, above) keeps that to one try every few seconds.
				runnable = true
			} else if states.of(s.DirID) == memberUsable && KnownAction(s.Action) {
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

// restoringDetail is the detail of the refusal of a write while a member of a live pool is still
// in the bin (a restore has not reached it yet).
const restoringDetail = "a disk of this shared directory has not been restored from the bin yet; " +
	"until then the shared directory is read-only and incomplete"

// WriteGate is called by every write to a pool, under the pool's mutex, before it decides
// anything. It replays what can be replayed and then refuses the write (ErrUnavailable, 503 with
// Retry-After) while an earlier operation is half-applied in plain sight: a pending step without
// a hide filter (Op.Blocking), for example a folder rename that reached one disk only. Writing
// next to it could put one path on two disks. Pending deletes behind a hide filter block nothing.
//
// It also refuses the write while a member of the pool is still in the bin (the pool was
// restored and that member's store has not come back yet): the files of that member are not
// visible, so a new file could take a path that is live there.
//
// Last, it settles the file a drain left in transfer (drain.go). A drain moves a file under this
// same mutex, so a writer that finds one named in the journal has found an interrupted move: the
// daemon died in it, or a store went away. The move is completed or undone here, before the
// write decides anything; while that cannot be done (a store of the move is away) the write is
// refused like behind any other half-applied operation. Without this a write could act on the
// one visible copy (delete it, rename its folder, promote it to another directory) and the
// hidden one would come back later as a file nobody asked for.
func (e *Engine) WriteGate(ctx context.Context, p *Pool) error {
	if err := e.writeGate(ctx, p); err != nil {
		return err
	}
	return e.settleInterrupted(ctx, p.ID)
}

// writeGate is WriteGate without the settling of a drain's file in transfer: the drain itself
// passes this one and settles its file with its own error handling.
func (e *Engine) writeGate(ctx context.Context, p *Pool) error {
	if e == nil {
		return nil
	}
	if fc, ok := e.Pools.(interface{ Fenced() (string, bool) }); ok {
		if msg, fenced := fc.Fenced(); fenced {
			return fmt.Errorf("%w: %s", ErrFenced, msg)
		}
	}
	if e.Journal != nil {
		if msg, fenced := e.Journal.Fenced(); fenced {
			return fmt.Errorf("%w: %s", ErrFenced, msg)
		}
	}
	if e.Journal == nil {
		return nil
	}
	if e.Journal.HasPending(p.ID) {
		if _, err := e.reconcileLocked(ctx, p.ID, false); err != nil {
			return err
		}
		// A restore step may just have brought a member back.
		if cur := e.pool(p.ID); cur != nil {
			*p = *cur
		}
	}
	if len(BinnedMembers(p.Members)) > 0 {
		return &PlaceError{Kind: ErrUnavailable, Detail: restoringDetail}
	}
	if !e.Journal.HasPending(p.ID) {
		return nil
	}
	if e.Journal.Blocking(p.ID) {
		return &PlaceError{Kind: ErrUnavailable,
			Detail: "an earlier operation on this shared directory has not finished on every disk yet; it is retried automatically"}
	}
	return nil
}
