package pool

import (
	"context"
	"errors"
	"fmt"
	"strconv"
)

// "Drain disk" (plan Phase 5): shrink a pool by one member whose store works.
//
// The entry has two steps, in order:
//
//	1. drain_move    every file of the member is moved to the member placement chooses among
//	                 the others; folders the member alone holds are created elsewhere
//	2. drain_remove  the emptied member directory is deleted and purged, the registry drops
//	                 the member. The store stays registered.
//
// Moving one file is copy, verify, delete, and at every moment of it every surface sees the
// file on exactly one member. That is done with the hide filters of the journal (hide.go),
// which every read, listing and placement passes through:
//
//	a. the journal records the file and its destination (PhaseCopy). From this write on the
//	   destination's copy is hidden: the file is read from the source;
//	b. the file is copied to the destination (a verified read of the source, an absent-only
//	   create with the source's attributes) and read back from the destination's disk;
//	c. the journal flips to PhaseDelete, one atomic write. From it on the source's copy is
//	   hidden: the file is read from the destination;
//	d. the source's copy is deleted and its bin item purged.
//
// The whole of it runs under the pool's mutex, so no other write sees the pool in between, and
// the mutex is released between files: uploads, deletes and folder operations go on during a
// drain. A member that is being drained takes nothing new (MemberFacts.NoNew); what it holds is
// still changed in place until it has been moved.
//
// Restart. The journal names the one file in transfer. Whatever was interrupted, the next run
// (and the daemon's start, before it serves anything) settles that file first: a copy that
// never landed is forgotten, a copy that landed is verified and the move completed, a copy
// that fails its verification is removed again; a move past the flip is completed. A file is
// never deleted from the source before its copy was read back, and never while the destination
// does not hold it.
//
// Cancel. A drain is cancelled between two files: the file in transfer is settled, then the
// entry is closed. Files that were moved stay where they are; the member stays in the pool and
// takes new files again.
//
// Other writers. Nobody else holds the mutex while a file is moved, so another writer never
// sees a move that is running. It can see one that was interrupted and not settled yet (a store
// went away in the middle, or the daemon died and a store was away when it started again).
// Engine.WriteGate settles that move before any write decides anything, and refuses the write
// while it cannot: a write that took the one visible copy would leave the hidden one behind.
//
// A lost disk. A member whose disk is lost during the drain is forgotten (forget.go), which a
// pending drain does not refuse: forgetting the drained member ends the drain, forgetting the
// destination of the file in transfer drops that one move.

// Places of a drain where a crash test can stop the daemon (Engine.Hook).
const (
	// HookDrainIntent: the journal names the file and its destination; nothing is copied.
	HookDrainIntent HookPoint = "drain_intent"
	// HookDrainCopied: the copy is committed on the destination and not verified yet.
	HookDrainCopied HookPoint = "drain_copied"
	// HookDrainVerified: the copy was read back; the journal still says PhaseCopy.
	HookDrainVerified HookPoint = "drain_verified"
	// HookDrainFlipped: the journal says PhaseDelete; the source still holds the file.
	HookDrainFlipped HookPoint = "drain_flipped"
	// HookDrainDeleted: the source's copy is in the source's bin, not purged yet.
	HookDrainDeleted HookPoint = "drain_deleted"
	// HookDrainMoved: one file is done.
	HookDrainMoved HookPoint = "drain_moved"
	// HookDrainEmptied: the journal says the member is empty; the member is still there.
	HookDrainEmptied HookPoint = "drain_emptied"
	// HookDrainBinned: the member directory is in the bin, not purged yet.
	HookDrainBinned HookPoint = "drain_binned"
	// HookDrainPurged: the member directory is purged; the registry still lists the member.
	HookDrainPurged HookPoint = "drain_purged"
)

var (
	// errDrainOver: the entry is finished, cancelled or gone; there is nothing to run.
	errDrainOver = errors.New("the drain is over")
	// errDrainChanged: the file changed between the listing and its turn; the next pass takes it.
	errDrainChanged = errors.New("the file changed")
	// errDrainMore: the member is not empty yet; another pass is needed.
	errDrainMore = errors.New("the member is not empty yet")
)

// DrainFileError says that one file could not be moved. The drain goes on with the other files
// and reports the first such file as its error.
type DrainFileError struct {
	Path string
	Err  error
}

func (e *DrainFileError) Error() string {
	return fmt.Sprintf("%q could not be moved: %v", e.Path, e.Err)
}
func (e *DrainFileError) Unwrap() error { return e.Err }

// DrainRequest names the member to drain.
type DrainRequest struct {
	Seq int
	// DiscardBin: the admin agrees to lose what is in the member's bin. Bin items cannot be
	// moved, and removing the member removes them for good. Without it a drain is refused while
	// the member's bin holds anything, and a drain that is running does not remove the member
	// while its bin holds anything (a file a client deleted from the member during the drain
	// goes there): it waits until the items are restored, and then moved, or purged.
	DiscardBin bool
}

// DrainStatus is the progress of a drain, read from its journal entry.
type DrainStatus struct {
	Op    string `json:"operation"`
	Seq   int    `json:"member"`
	DirID string `json:"-"`
	// State: "moving" (files are being moved, or will be as soon as the runner has the entry),
	// "waiting" (for a store, or for the shared directory to be restored), "stuck" (it failed
	// for another reason and is retried), "removing" (everything is moved, the empty member is
	// being removed), "done", "cancelled".
	State      string `json:"state"`
	FilesTotal int64  `json:"files_total"`
	BytesTotal int64  `json:"bytes_total"`
	FilesDone  int64  `json:"files_done"`
	BytesDone  int64  `json:"bytes_done"`
	// FilesRemaining and BytesRemaining are the totals taken when the drain started minus what
	// was moved; files written to the member since then are not in them.
	FilesRemaining int64 `json:"files_remaining"`
	BytesRemaining int64 `json:"bytes_remaining"`
	FoldersCreated int64 `json:"folders_created"`
	// Current is the file in transfer, "" between two files.
	Current   string `json:"current,omitempty"`
	ErrorCode string `json:"error_code,omitempty"`
	Error     string `json:"error,omitempty"`
	Started   int64  `json:"started"`
	Updated   int64  `json:"updated,omitempty"`
	Finished  int64  `json:"finished,omitempty"`
}

// DrainStatusOf reads the progress of a drain from its entry. ok is false when op is not one.
func DrainStatusOf(op *Op) (DrainStatus, bool) {
	if op == nil || op.Kind != OpMemberDrain || len(op.Steps) < 2 || op.Steps[0].Action != ActDrainMove {
		return DrainStatus{}, false
	}
	move, remove := op.Steps[0], op.Steps[1]
	st := DrainStatus{Op: op.ID, Seq: int(argInt(op.Args, ArgSeq)), DirID: move.DirID, Started: op.Created, Finished: op.Finished,
		FilesTotal: argInt(op.Args, ArgFilesTotal), BytesTotal: argInt(op.Args, ArgBytesTotal),
		FilesDone: argInt(move.Args, ArgFilesDone), BytesDone: argInt(move.Args, ArgBytesDone),
		FoldersCreated: argInt(move.Args, ArgFolders), Updated: move.Updated}
	if st.FilesRemaining = st.FilesTotal - st.FilesDone; st.FilesRemaining < 0 {
		st.FilesRemaining = 0
	}
	if st.BytesRemaining = st.BytesTotal - st.BytesDone; st.BytesRemaining < 0 {
		st.BytesRemaining = 0
	}
	pending := move
	switch {
	case op.Done() && (move.Result == ResultCancelled || remove.Result == ResultCancelled || move.Result == ResultMemberGone):
		st.State = "cancelled"
		return st, true
	case op.Done():
		st.State, st.FilesRemaining, st.BytesRemaining = "done", 0, 0
		return st, true
	case move.State == StepDone:
		st.State, pending = "removing", remove
		st.FilesRemaining, st.BytesRemaining = 0, 0
	default:
		st.State, st.Current = "moving", move.Args[ArgCurrent]
	}
	switch pending.ErrorCode {
	case "":
	case StepErrUnavailable, StepErrPoolState:
		st.State = "waiting"
	default:
		st.State = "stuck"
	}
	st.ErrorCode, st.Error = pending.ErrorCode, pending.Error
	if pending.Updated > st.Updated {
		st.Updated = pending.Updated
	}
	return st, true
}

// StartDrain writes the entry of a drain of member req.Seq. Nothing is moved here: the caller
// starts Engine.RunDrain for the entry it returns. The caller holds the pool's mutex.
//
// Refusals, with nothing changed (*DiskError unless noted):
//
//   - ErrNotFound: no live pool with this id; CodeNoMember (404): no such member;
//   - CodeOpInProgress (409): a forget or another drain of this pool has not finished;
//   - CodeLastMember (409): no member would be left;
//   - CodeSourceAway (503): the member's store is offline or read-only, or the member cannot be
//     proven, or still owes a step of an earlier operation. Its files cannot be moved;
//   - what Engine.WriteGate refuses (503): an earlier operation is half-applied, or a member is
//     still in the bin;
//   - CodeNoSpace (507): the other members that are available do not have room, each counted
//     minus the pool's reserve, for the files of the member, or the largest of them fits on no
//     single member. The fields say how much is needed and how much there is;
//   - CodeBinNotEmpty (409): the member's bin holds something and req.DiscardBin is not set.
func (e *Engine) StartDrain(ctx context.Context, poolID string, req DrainRequest) (*Op, error) {
	if e.Disk == nil {
		return nil, errors.New("draining a member is not available")
	}
	p := e.pool(poolID)
	if p == nil || p.State != StateLive {
		return nil, poolNotFound()
	}
	m, ok := memberBySeq(p, req.Seq)
	if !ok {
		return nil, noMember(req.Seq)
	}
	if busy := e.PendingDiskOp(poolID); busy != nil {
		return nil, opInProgress(busy)
	}
	if err := e.WriteGate(ctx, p); err != nil {
		return nil, err
	}
	if m, ok = memberBySeq(p, req.Seq); !ok {
		return nil, noMember(req.Seq)
	}
	active := ActiveMembers(p.Members)
	if len(active) < 2 {
		return nil, &DiskError{Code: CodeLastMember, Kind: ErrPoolState,
			Detail: "the shared directory has no other disk to move the files to: add a disk first, or delete the shared directory"}
	}
	away := func(detail string) error {
		return &DiskError{Code: CodeSourceAway, Kind: ErrUnavailable, Detail: fmt.Sprintf("member %d cannot be drained now: %s", m.Seq, detail)}
	}
	if e.Journal.PendingMembers(poolID)[m.DirID] {
		return nil, away("an earlier operation is still pending on its disk")
	}
	facts, err := e.Ops.Probe(ctx, ProbeRequest{MemberIDs: activeIDs(p.Members), Args: PathProbeArgs("")})
	if err != nil {
		return nil, err
	}
	sf, ok := facts.For(m.DirID)
	switch {
	case !ok || sf.Proof() == ProofError:
		return nil, &PlaceError{Kind: ErrMemberFailed, Seq: m.Seq, DirID: m.DirID, Detail: "the member could not be checked: " + sf.Error}
	case sf.Proof() != ProofProven || !sf.Online:
		return nil, away("its store is offline, so its files cannot be read (a disk that is gone for good is forgotten, not drained)")
	case !sf.Writable:
		return nil, away("its store is read-only, so its files cannot be removed from it")
	}
	files, bytes, largest, err := e.memberUsage(ctx, m.DirID, e.Hides())
	if err != nil {
		return nil, err
	}
	var room, largestRoom int64
	usable := 0
	for _, o := range active {
		f, _ := facts.For(o.DirID)
		if o.DirID == m.DirID || !f.Usable() {
			continue
		}
		usable++
		r := f.AvailableBytes - p.Settings.ReserveBytes
		if r < 0 {
			r = 0
		}
		room = satAdd(room, r)
		if r > largestRoom {
			largestRoom = r
		}
	}
	if bytes > room || largest > largestRoom {
		detail := fmt.Sprintf("member %d holds %d bytes in %d files, and the %d other disks that are available have room for %d bytes "+
			"(after the reserve of %d bytes per disk)", m.Seq, bytes, files, usable, room, p.Settings.ReserveBytes)
		if bytes <= room {
			detail = fmt.Sprintf("the largest file of member %d has %d bytes, and no other disk has room for more than %d bytes "+
				"(after the reserve of %d bytes per disk)", m.Seq, largest, largestRoom, p.Settings.ReserveBytes)
		}
		return nil, &DiskError{Code: CodeNoSpace, Kind: ErrNoSpace, Detail: "not enough room to drain the disk: " + detail,
			Fields: map[string]any{"needed_bytes": bytes, "available_bytes": room, "files": files, "largest_file_bytes": largest,
				"largest_room_bytes": largestRoom, "reserve_bytes": p.Settings.ReserveBytes, "members_available": usable}}
	}
	if !req.DiscardBin {
		if err := e.binMustBeEmpty(ctx, m); err != nil {
			return nil, err
		}
	}
	args := map[string]string{ArgSeq: strconv.Itoa(m.Seq),
		ArgFilesTotal: strconv.FormatInt(files, 10), ArgBytesTotal: strconv.FormatInt(bytes, 10)}
	if sf.StoreID != "" {
		args[ArgStore] = sf.StoreID
	}
	if req.DiscardBin {
		args[ArgDiscardBin] = "1"
	}
	op, err := e.newOp(OpMemberDrain, p, args, true)
	if err != nil {
		return nil, err
	}
	op.Steps = []Step{
		{DirID: m.DirID, Action: ActDrainMove, Args: map[string]string{ArgFilesDone: "0", ArgBytesDone: "0"}, State: StepPending},
		{DirID: m.DirID, Action: ActDrainRemove, State: StepPending},
	}
	if err := e.Journal.Add(op); err != nil {
		return nil, fmt.Errorf("the drain was not started: %w", err)
	}
	e.logf("INFO okdisk.pools: draining member %d (%s) of shared directory %q (%s): %d files, %d bytes, journal entry %s",
		m.Seq, m.DirID, p.Name, p.ID, files, bytes, op.ID)
	return op, nil
}

// binMustBeEmpty refuses while the bin of the member holds anything.
func (e *Engine) binMustBeEmpty(ctx context.Context, m Member) error {
	n, err := e.Disk.MemberBinItems(ctx, m.DirID)
	if err != nil {
		return fmt.Errorf("the bin of member %d could not be read: %w", m.Seq, err)
	}
	if n > 0 {
		return &DiskError{Code: CodeBinNotEmpty, Kind: ErrPoolState, Fields: map[string]any{"bin_items": n, "member": m.Seq},
			Detail: fmt.Sprintf("the bin of member %d holds %d items; they cannot be moved and are deleted for good with the member. "+
				"Restore what is needed (it is then moved with the rest) or purge them, or set discard_bin", m.Seq, n)}
	}
	return nil
}

// drainRun is the state of one pass over the member.
type drainRun struct {
	opID string
	pool string
	src  string
	// folderAttrs are the attributes of the source's explicit folders, by path, as the listings
	// of the pass showed them.
	folderAttrs map[string]string
	moved       int
	// fileErr is the first file of the pass that could not be moved.
	fileErr error
}

// RunDrain runs a drain until it is over: every file moved, the member removed, or the entry
// cancelled. It takes the pool's mutex itself, file by file. nil means the drain is over.
//
// An error means it cannot go on now: the member's store or a destination is away, an earlier
// operation holds the pool, a file fits nowhere, the context ended. Except for the last the
// reason is recorded in the entry (DrainStatus); the caller calls again later. Calling it again
// after any interruption, including a daemon that died, is safe: it starts by settling the file
// that was in transfer.
func (e *Engine) RunDrain(ctx context.Context, opID string) error {
	stalled := 0
	for {
		op := e.Journal.Get(opID)
		if op == nil || op.Done() {
			return nil
		}
		if _, ok := DrainStatusOf(op); !ok {
			return fmt.Errorf("journal entry %s is not a drain", opID)
		}
		if op.Steps[0].State != StepDone {
			st := &drainRun{opID: opID, pool: op.Pool, src: op.Steps[0].DirID, folderAttrs: map[string]string{}}
			err := e.underLock(op.Pool, func() error {
				if _, _, _, err := e.drainGate(ctx, opID); err != nil {
					return err
				}
				return e.settleTransfer(ctx, opID)
			})
			if err == nil {
				err = e.drainFolder(ctx, st, "")
			}
			if err == nil {
				err = st.fileErr
			}
			if errors.Is(err, errDrainOver) {
				continue
			}
			if err != nil {
				return e.drainFailed(ctx, opID, 0, err)
			}
			if st.moved > 0 {
				stalled = 0
			}
		}
		err := e.underLock(op.Pool, func() error { return e.drainFinish(ctx, opID) })
		switch {
		case err == nil, errors.Is(err, errDrainOver):
		case errors.Is(err, errDrainMore):
			// Files appeared on the member, or changed, while the pass ran. Two passes in a row
			// that move nothing mean they cannot be moved now.
			if stalled++; stalled >= 3 {
				return e.drainFailed(ctx, opID, 0, errors.New("the member still holds files that could not be moved"))
			}
		default:
			step := 0
			if cur := e.Journal.Get(opID); cur != nil && cur.Steps[0].State == StepDone {
				step = 1
			}
			return e.drainFailed(ctx, opID, step, err)
		}
	}
}

func (e *Engine) underLock(poolID string, fn func() error) error {
	unlock := e.Pools.Lock(poolID)
	defer unlock()
	return fn()
}

// drainFailed records why a drain cannot go on and returns the error. A hook's stop and the end
// of the context are not recorded: the first is a daemon that died, the second one that stops.
func (e *Engine) drainFailed(ctx context.Context, opID string, step int, err error) error {
	if Stopped(err) || ctx.Err() != nil {
		return err
	}
	op := e.Journal.Get(opID)
	if op == nil || step >= len(op.Steps) || op.Steps[step].State == StepDone {
		return err
	}
	code := StepErrFailed
	switch {
	case errors.Is(err, errStepWaits):
		code = StepErrPoolState
	case errors.Is(err, ErrUnavailable):
		code = StepErrUnavailable
	case errors.Is(err, ErrNoSpace):
		code = "no_space"
	case errors.Is(err, errStepMemberMissing):
		code = StepErrMemberMissing
	}
	if code == StepErrFailed || code == "no_space" {
		e.logf("WARNING okdisk.pools: drain %s cannot go on and is retried: %v", opID, err)
	}
	if _, nerr := e.note(op, step, code, err.Error()); nerr != nil {
		return nerr
	}
	return err
}

// drainGate is the start of everything a drain does under the pool's mutex: the entry must
// still be running, the pool live, the member in it, and no earlier operation half-applied.
func (e *Engine) drainGate(ctx context.Context, opID string) (*Op, *Pool, Member, error) {
	op := e.Journal.Get(opID)
	if op == nil || op.Done() {
		return nil, nil, Member{}, errDrainOver
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, Member{}, err
	}
	p := e.pool(op.Pool)
	if p == nil {
		return nil, nil, Member{}, fmt.Errorf("%w: the shared directory is not in the registry", errStepMemberMissing)
	}
	if p.State != StateLive {
		return nil, nil, Member{}, fmt.Errorf("%w: the shared directory is not live; the drain goes on when it is restored", errStepWaits)
	}
	if _, ok := p.MemberByDirID(op.Steps[0].DirID); !ok {
		// The member left the pool another way: there is nothing left to drain.
		if _, err := e.Journal.Cancel(op.ID, e.now().Unix(), ResultMemberGone, nil); err != nil {
			return nil, nil, Member{}, err
		}
		return nil, nil, Member{}, errDrainOver
	}
	// The gate replays what it can, and that may have been the end of this very drain.
	if err := e.writeGate(ctx, p); err != nil {
		return nil, nil, Member{}, err
	}
	if op = e.Journal.Get(opID); op == nil || op.Done() {
		return nil, nil, Member{}, errDrainOver
	}
	m, ok := p.MemberByDirID(op.Steps[0].DirID)
	if !ok || m.TrashID != "" {
		return nil, nil, Member{}, fmt.Errorf("%w: the member is in the bin", errStepWaits)
	}
	return op, p, m, nil
}

// setTransfer records the file in transfer on the moving step (path "" clears it) and, with
// done, counts the file as moved. It is the one journal write of each half of a move.
func (e *Engine) setTransfer(opID, path, dest, phase string, file FileMeta, done bool) (*Op, error) {
	size := file.Size
	now := e.now().Unix()
	return e.Journal.Update(opID, now, func(o *Op) error {
		s := &o.Steps[0]
		if s.State == StepDone {
			return errDrainOver
		}
		args := cloneArgs(s.Args)
		if args == nil {
			args = map[string]string{}
		}
		if path == "" {
			delete(args, ArgCurrent)
			delete(args, ArgDest)
			delete(args, ArgPhase)
			delete(args, ArgSize)
			delete(args, ArgGeneration)
		} else {
			args[ArgCurrent], args[ArgDest], args[ArgPhase] = path, dest, phase
			args[ArgSize] = strconv.FormatInt(size, 10)
			args[ArgGeneration] = strconv.FormatInt(file.Generation, 10)
		}
		if done {
			args[ArgFilesDone] = strconv.FormatInt(argInt(args, ArgFilesDone)+1, 10)
			args[ArgBytesDone] = strconv.FormatInt(satAdd(argInt(args, ArgBytesDone), size), 10)
		}
		s.Args = args
		s.ErrorCode, s.Error, s.Updated = "", "", now
		return nil
	})
}

// probeTwo probes one path on the source and the destination of a transfer, raw: the hide
// filters of the transfer itself must not get in the way. Both must be proven.
func (e *Engine) probeTwo(ctx context.Context, src, dest, path string) (sf, df MemberFacts, err error) {
	facts, err := e.Ops.Probe(ctx, ProbeRequest{MemberIDs: []string{src, dest}, Args: PathProbeArgs(path)})
	if err != nil {
		return sf, df, err
	}
	sf, sok := facts.For(src)
	df, dok := facts.For(dest)
	for _, c := range []struct {
		f  MemberFacts
		ok bool
		id string
	}{{sf, sok, src}, {df, dok, dest}} {
		switch {
		case !c.ok || c.f.Proof() == ProofError:
			return sf, df, &PlaceError{Kind: ErrMemberFailed, Path: path, DirID: c.id, Detail: "a member of the transfer could not be checked: " + c.f.Error}
		case c.f.Proof() != ProofProven:
			return sf, df, &PlaceError{Kind: ErrUnavailable, Path: path, DirID: c.id, Detail: "a member of the transfer is not available now"}
		}
	}
	return sf, df, nil
}

func sameFile(a, b *FileMeta) bool {
	return a != nil && b != nil && a.Size == b.Size && a.SHA256 == b.SHA256 && a.SHA256 != ""
}

// removeCopy deletes one file from one member: into the member's bin, and when purge is true
// out of it again. purge is set only when deleting the source after the flip; destination
// rollbacks leave the bin item intact as a safety net. A file that is not there is fine.
func (e *Engine) removeCopy(ctx context.Context, dirID, path string, purge bool, between func() error) error {
	trashID, err := e.Ops.DeleteFile(ctx, dirID, path)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		if absent, why := e.sourceAbsent(ctx, dirID, path); !absent {
			return fmt.Errorf("%w (%s)", err, why)
		}
		return nil
	}
	if between != nil {
		if err := between(); err != nil {
			return err
		}
	}
	if purge && ValidID(trashID) {
		if err := e.Ops.PurgeTrash(ctx, trashID); err != nil && !errors.Is(err, ErrNotFound) {
			// The file is out of the tree; its bin item goes with the member at the latest.
			e.logf("WARNING okdisk.pools: bin item %s of %q could not be purged: %v", trashID, path, err)
		}
	}
	return nil
}

// verifyCopy checks the destination's copy of a file: the index row, then the bytes on its disk.
func (e *Engine) verifyCopy(ctx context.Context, dest, path string, want FileMeta) error {
	if TestFault("drain_verify") {
		return errors.New("injected drain verify failure (OKDISK_POOL_TEST_FAULT)")
	}
	facts, err := e.Ops.Probe(ctx, ProbeRequest{MemberIDs: []string{dest}, Args: PathProbeArgs(path)})
	if err != nil {
		return err
	}
	f, ok := facts.For(dest)
	switch {
	case !ok || f.Proof() != ProofProven:
		return &PlaceError{Kind: ErrUnavailable, Path: path, DirID: dest, Detail: "the destination could not be proven after the copy"}
	case f.KindAtPath != KindFile || !sameFile(f.File, &want):
		return errors.New("the copy on the destination does not have the size and SHA-256 of the source")
	}
	return e.Disk.VerifyFile(ctx, dest, path, want)
}

// InTransfer returns the file a drain of the pool has in transfer, "" when there is none. Under
// the pool's mutex a file named here is one whose move was interrupted (see WriteGate).
func (j *Journal) InTransfer(poolID string) (opID, path string) {
	op := j.PendingDrain(poolID)
	if op == nil || len(op.Steps) == 0 || op.Steps[0].Action != ActDrainMove || op.Steps[0].State == StepDone {
		return "", ""
	}
	if path = op.Steps[0].Args[ArgCurrent]; path == "" {
		return "", ""
	}
	return op.ID, path
}

// settleInterrupted settles the file a drain of the pool left in transfer, for a writer that
// holds the pool's mutex (WriteGate). ErrUnavailable when that cannot be done now.
func (e *Engine) settleInterrupted(ctx context.Context, poolID string) error {
	if e == nil || e.Journal == nil {
		return nil
	}
	opID, path := e.Journal.InTransfer(poolID)
	if opID == "" {
		return nil
	}
	var err error
	if e.Disk == nil {
		err = errors.New("this build cannot settle it")
	} else {
		// Detached from the request: a client that goes away does not leave the move half-tried.
		err = e.settleTransfer(context.WithoutCancel(ctx), opID)
	}
	if err == nil {
		return nil
	}
	return &PlaceError{Kind: ErrUnavailable, Path: path,
		Detail: "a disk of this shared directory is being drained and the move of one file was interrupted; " +
			"it could not be completed yet (" + clipError(err.Error()) + "). It is retried automatically"}
}

// probeOne probes one path on one member, raw (see probeTwo). proven is false when the member
// cannot be proven now (its store is away); a member that fails its proof hard is an error.
func (e *Engine) probeOne(ctx context.Context, dirID, path string) (f MemberFacts, proven bool, err error) {
	facts, err := e.Ops.Probe(ctx, ProbeRequest{MemberIDs: []string{dirID}, Args: PathProbeArgs(path)})
	if err != nil {
		return f, false, err
	}
	f, ok := facts.For(dirID)
	if !ok || f.Proof() == ProofError {
		return f, false, &PlaceError{Kind: ErrMemberFailed, Path: path, DirID: dirID, Detail: "a member of the transfer could not be checked: " + f.Error}
	}
	return f, f.Proof() == ProofProven, nil
}

// settleTransfer finishes or undoes the file a drain had in transfer, so that exactly one
// member holds it and the journal names no file. The caller holds the pool's mutex.
//
// Nothing else writes to the pool between the intent of a move and its settling (WriteGate), so
// what the two members hold at the path is what the move left there.
func (e *Engine) settleTransfer(ctx context.Context, opID string) error {
	op := e.Journal.Get(opID)
	if op == nil || op.Done() || op.Steps[0].State == StepDone {
		return nil
	}
	move := op.Steps[0]
	path, dest, src := move.Args[ArgCurrent], move.Args[ArgDest], move.DirID
	if path == "" {
		return nil
	}
	file := FileMeta{Size: argInt(move.Args, ArgSize), Generation: argInt(move.Args, ArgGeneration)}
	clear := func() error {
		_, err := e.setTransfer(opID, "", "", "", FileMeta{}, false)
		return err
	}
	if p := e.pool(op.Pool); p != nil {
		if _, ok := p.MemberByDirID(dest); !ok {
			// The destination left the pool with whatever it held (its disk was lost and forgotten
			// in the middle of the move). The source has the file, or had it deleted only after
			// the copy was verified; either way there is nothing left to do for this move.
			e.logf("WARNING okdisk.pools: drain %s: the destination of the file in transfer (%q) is no longer a member; the move is dropped", opID, path)
			return clear()
		}
	}
	if move.Args[ArgPhase] != PhaseDelete {
		// Before the flip a destination that holds nothing at the path settles the move by
		// itself, whatever the state of the source's store: the copy never landed. (A copy that
		// did land is not removed while the source cannot be seen: it may be all that is left
		// if the source's disk does not come back.)
		df, proven, err := e.probeOne(ctx, dest, path)
		if err != nil {
			return err
		}
		if proven && df.KindAtPath != KindFile {
			return clear()
		}
	}
	sf, df, err := e.probeTwo(ctx, src, dest, path)
	if err != nil {
		return err
	}
	srcHas, destHas := sf.KindAtPath == KindFile, df.KindAtPath == KindFile
	if move.Args[ArgPhase] == PhaseDelete {
		// Past the flip: the destination's copy was verified. Complete the move.
		if !destHas {
			// Never the last copy. Nothing in the pool can make this happen; a hand edit can.
			e.logf("ERROR okdisk.pools: drain %s: %q is not on its destination although its copy was verified; the source keeps it", opID, path)
			return clear()
		}
		if srcHas {
			if err := e.removeCopy(ctx, src, path, true, nil); err != nil {
				return err
			}
		} else if err := e.Disk.PurgeDeletedFile(ctx, src, path, file.Size, file.Generation); err != nil {
			// The source's copy was deleted and the run ended before its bin item was purged.
			e.logf("WARNING okdisk.pools: drain %s: the bin item of the moved file %q could not be purged: %v", opID, path, err)
		}
		return clear()
	}
	switch {
	case !destHas:
		return clear() // the copy never landed
	case !srcHas:
		return clear() // the destination holds the only copy
	case !sameFile(sf.File, df.File):
		// A copy of something the source no longer holds in that form. The source is the truth.
		// Leave the rolled-back destination copy in the bin (purge=false).
		if err := e.removeCopy(ctx, dest, path, false, nil); err != nil {
			return err
		}
		return clear()
	}
	// The copy landed (the daemon died after it, or its okdiskctl finished after the daemon was
	// killed). Verify it and complete the move; a copy that does not verify is removed into the bin.
	if err := e.verifyCopy(ctx, dest, path, *sf.File); err != nil {
		if errors.Is(err, ErrUnavailable) || ctx.Err() != nil {
			return err
		}
		e.logf("WARNING okdisk.pools: drain %s: the copy of %q did not verify and is removed: %v", opID, path, err)
		if err := e.removeCopy(ctx, dest, path, false, nil); err != nil {
			return err
		}
		return clear()
	}
	file.Generation = sf.File.Generation
	if _, err := e.setTransfer(opID, path, dest, PhaseDelete, file, true); err != nil {
		return err
	}
	if err := e.removeCopy(ctx, src, path, true, nil); err != nil {
		return err
	}
	return clear()
}

// SettleDrains settles the file in transfer of every drain that was interrupted. The daemon
// calls it when it starts, before it serves anything, so no client ever finds a file on two
// members or on none.
func (e *Engine) SettleDrains(ctx context.Context) {
	for _, op := range e.Journal.Pending("") {
		if _, ok := DrainStatusOf(op); !ok || op.Steps[0].State == StepDone || op.Steps[0].Args[ArgCurrent] == "" {
			continue
		}
		id := op.ID
		if err := e.underLock(op.Pool, func() error { return e.settleTransfer(ctx, id) }); err != nil {
			e.logf("WARNING okdisk.pools: drain %s: the file in transfer (%q) could not be settled yet: %v", id, op.Steps[0].Args[ArgCurrent], err)
		}
	}
}

// drainFolder moves the files of one folder of the member, then those of its subfolders, and
// makes sure the folder itself exists on another member.
func (e *Engine) drainFolder(ctx context.Context, st *drainRun, folder string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ml, err := e.listMember(ctx, st.src, folder, e.Hides())
	if err != nil {
		return err
	}
	if ml.Proof() != ProofProven {
		return &PlaceError{Kind: ErrUnavailable, Path: folder, DirID: st.src, Detail: "the disk that is being drained is not available"}
	}
	var folders []string
	for i := range ml.Children {
		ch := &ml.Children[i]
		path := joinPath(folder, ch.Name)
		if ch.Kind == KindFolder {
			if ch.Folder != nil && ch.Folder.Explicit {
				st.folderAttrs[path] = AttrsTuple(ch.Attrs)
			}
			folders = append(folders, path)
			continue
		}
		err := e.underLock(st.pool, func() error { return e.drainFile(ctx, st, path, ch) })
		var fe *DrainFileError
		switch {
		case err == nil, errors.Is(err, errDrainChanged):
		case errors.As(err, &fe):
			if st.fileErr == nil {
				st.fileErr = err
			}
			e.logf("WARNING okdisk.pools: drain %s: %v", st.opID, err)
		default:
			return err
		}
	}
	for _, sub := range folders {
		if err := e.drainFolder(ctx, st, sub); err != nil {
			return err
		}
	}
	if folder == "" {
		return nil
	}
	return e.underLock(st.pool, func() error {
		_, p, src, err := e.drainGate(ctx, st.opID)
		if err != nil {
			return err
		}
		return e.carryFolder(ctx, p, src, folder, st.folderAttrs[folder], st.opID)
	})
}

// carryFolder makes sure a folder the drained member holds exists on another member: a folder
// only that member holds (an empty folder, or one whose files went elsewhere without leaving it
// behind) would vanish with the member. It is created on the member placement chooses for a
// folder, with the attributes of the source's explicit folder.
func (e *Engine) carryFolder(ctx context.Context, p *Pool, src Member, folder, attrs, opID string) error {
	facts, err := e.Probe(ctx, ProbeRequest{MemberIDs: activeIDs(p.Members), Args: FolderProbeArgs(p.Settings, folder)})
	if err != nil {
		return err
	}
	if sf, ok := facts.For(src.DirID); !ok || sf.KindAtPath != KindFolder {
		return nil
	}
	others, ofacts := withoutMember(p.Members, facts, src.DirID)
	for _, f := range ofacts.Members {
		if f.Proof() != ProofError && f.KindAtPath != KindNone {
			return nil // another member holds it (a file there is a clash `pool check` reports)
		}
	}
	pl, err := PlaceFolder(p.Settings, folder, others, ofacts)
	if err != nil {
		if errors.Is(err, ErrExists) {
			return nil
		}
		return err
	}
	if err := e.Disk.CreateFolderWithAttrs(ctx, pl.Member.DirID, folder, attrs); err != nil {
		return fmt.Errorf("folder %q could not be created on member %d: %w", folder, pl.Member.Seq, err)
	}
	_, err = e.Journal.Update(opID, e.now().Unix(), func(o *Op) error {
		s := &o.Steps[0]
		if s.State == StepDone {
			return nil
		}
		s.Args = cloneArgs(s.Args)
		if s.Args == nil {
			s.Args = map[string]string{}
		}
		s.Args[ArgFolders] = strconv.FormatInt(argInt(s.Args, ArgFolders)+1, 10)
		return nil
	})
	return err
}

// drainFile moves one file off the member. The caller holds the pool's mutex. listed is the
// file as the listing of the pass showed it; a file that changed since is left to the next pass.
func (e *Engine) drainFile(ctx context.Context, st *drainRun, path string, listed *Child) error {
	op, p, src, err := e.drainGate(ctx, st.opID)
	if err != nil {
		return err
	}
	if op.Steps[0].State == StepDone {
		return errDrainOver
	}
	facts, err := e.Probe(ctx, ProbeRequest{MemberIDs: activeIDs(p.Members), Args: FileProbeArgs(p.Settings, path)})
	if err != nil {
		return err
	}
	sf, ok := facts.For(src.DirID)
	switch {
	case !ok || sf.Proof() == ProofError:
		return &PlaceError{Kind: ErrMemberFailed, Path: path, Seq: src.Seq, DirID: src.DirID, Detail: "the member that is being drained could not be checked: " + sf.Error}
	case sf.Proof() != ProofProven || !sf.Online || !sf.Writable:
		return &PlaceError{Kind: ErrUnavailable, Path: path, Seq: src.Seq, DirID: src.DirID, Detail: "the disk that is being drained is not available"}
	case sf.KindAtPath != KindFile || sf.File == nil:
		return nil // deleted or moved away since the listing
	}
	meta := *sf.File
	if listed == nil || !sameFile(listed.File, &meta) || listed.File.Generation != meta.Generation {
		return errDrainChanged
	}
	attrs := AttrsTuple(listed.Attrs)

	// Where it goes. A member that already holds exactly this file is the destination: that is
	// the copy of an earlier run whose commit landed after the daemon had died.
	others, ofacts := withoutMember(p.Members, facts, src.DirID)
	var dest Member
	have := false
	for _, f := range ofacts.Members {
		if f.Proof() == ProofError || f.KindAtPath != KindFile {
			continue
		}
		m, _ := p.MemberByDirID(f.DirID)
		if !sameFile(f.File, &meta) || !f.Usable() {
			return &DrainFileError{Path: path, Err: fmt.Errorf("the path is also a file on member %d, with other content or on a disk that is away", m.Seq)}
		}
		dest, have = m, true
		break
	}
	if !have {
		pl, err := Place(p.Settings, path, meta.Size, others, ofacts)
		switch {
		case err == nil:
			dest = pl.Member
		case errors.Is(err, ErrNoSpace), errors.Is(err, ErrConflict):
			return &DrainFileError{Path: path, Err: err}
		default:
			return err
		}
	}

	// a. the intent: from here on the destination's copy is hidden
	if op, err = e.setTransfer(st.opID, path, dest.DirID, PhaseCopy, meta, false); err != nil {
		return err
	}
	if err := e.stopAt(HookDrainIntent, op, 0); err != nil {
		return err
	}
	// b. copy and verify
	if !have {
		err := e.ensureDrainParent(ctx, st, dest, path)
		if err == nil {
			err = e.Disk.CopyFile(ctx, src.DirID, dest.DirID, path, meta, attrs)
		}
		if err != nil {
			return e.undoCopy(ctx, st, dest, path, meta, have, err)
		}
	}
	TestHold(string(HookDrainCopied), op.ID, 0)
	if err := e.stopAt(HookDrainCopied, op, 0); err != nil {
		return err
	}
	if err := e.verifyCopy(ctx, dest.DirID, path, meta); err != nil {
		return e.undoCopy(ctx, st, dest, path, meta, have, fmt.Errorf("the copy on member %d did not verify: %w", dest.Seq, err))
	}
	if err := e.stopAt(HookDrainVerified, op, 0); err != nil {
		return err
	}
	// c. the flip: from here on the source's copy is hidden
	if op, err = e.setTransfer(st.opID, path, dest.DirID, PhaseDelete, meta, true); err != nil {
		return err
	}
	if err := e.stopAt(HookDrainFlipped, op, 0); err != nil {
		return err
	}
	// d. delete the source (and purge its bin item)
	if err := e.removeCopy(ctx, src.DirID, path, true, func() error { return e.stopAt(HookDrainDeleted, op, 0) }); err != nil {
		return err
	}
	if _, err := e.setTransfer(st.opID, "", "", "", FileMeta{}, false); err != nil {
		return err
	}
	st.moved++
	return e.stopAt(HookDrainMoved, op, 0)
}

// undoCopy ends a move that failed before the flip without ever risking the last surviving copy:
//   - both source and destination must be proven;
//   - the source must still prove the exact copied size and SHA-256; if the source disappeared or
//     was overwritten in flight, the destination copy and recorded "copy" transfer are kept and the
//     drain transitions to waiting so settling decides safely;
//   - a pre-existing destination copy (have == true) is never removed;
//   - a newly created destination copy is moved to the bin without purging (purge = false).
func (e *Engine) undoCopy(ctx context.Context, st *drainRun, dest Member, path string, meta FileMeta, have bool, cause error) error {
	if Stopped(cause) || ctx.Err() != nil {
		return cause
	}
	sf, df, err := e.probeTwo(ctx, st.src, dest.DirID, path)
	if err != nil {
		return cause
	}
	if sf.KindAtPath != KindFile || !sameFile(sf.File, &meta) {
		return &PlaceError{Kind: ErrUnavailable, Path: path, DirID: st.src,
			Detail: "the source file changed or disappeared while verifying its copy; keeping the destination copy until settled"}
	}
	if !have && df.KindAtPath == KindFile {
		if err := e.removeCopy(ctx, dest.DirID, path, false, nil); err != nil {
			return cause
		}
	}
	if _, err := e.setTransfer(st.opID, "", "", "", FileMeta{}, false); err != nil {
		return err
	}
	if errors.Is(cause, ErrUnavailable) {
		return cause
	}
	return &DrainFileError{Path: path, Err: cause}
}

// ensureDrainParent creates the parent folder of path on the destination when it is not there:
// the core's absent-only create wants the parent in the directory it commits to. The folder
// gets the attributes of the source's explicit folder.
func (e *Engine) ensureDrainParent(ctx context.Context, st *drainRun, dest Member, path string) error {
	parent, _ := SplitPath(path)
	if parent == "" {
		return nil
	}
	facts, err := e.Ops.Probe(ctx, ProbeRequest{MemberIDs: []string{dest.DirID}, Args: PathProbeArgs(parent)})
	if err != nil {
		return err
	}
	f, ok := facts.For(dest.DirID)
	switch {
	case !ok || f.Proof() != ProofProven:
		return &PlaceError{Kind: ErrUnavailable, Path: parent, Seq: dest.Seq, DirID: dest.DirID, Detail: "the destination could not be proven"}
	case f.KindAtPath == KindFolder:
		return nil
	case f.KindAtPath == KindFile:
		return &PlaceError{Kind: ErrConflict, Path: parent, Seq: dest.Seq, DirID: dest.DirID, Clash: ClashFileAtAncestor, Detail: "a parent of the path is a file on the destination"}
	}
	return e.Disk.CreateFolderWithAttrs(ctx, dest.DirID, parent, st.folderAttrs[parent])
}

// drainFinish ends the moving: under the pool's mutex it looks at the member once more, and if
// nothing is left on it, records that and removes the member. errDrainMore when files are left.
func (e *Engine) drainFinish(ctx context.Context, opID string) error {
	op, p, src, err := e.drainGate(ctx, opID)
	if err != nil {
		return err
	}
	if op.Steps[0].State != StepDone {
		if err := e.settleTransfer(ctx, opID); err != nil {
			return err
		}
		if e.Journal.PendingMembers(p.ID)[src.DirID] {
			return fmt.Errorf("%w: an earlier operation is still pending on the disk that is being drained", errStepWaits)
		}
		// Under the mutex, and with the member taking nothing new, what this look finds is final.
		files, _, _, err := e.memberUsage(ctx, src.DirID, nil)
		if err != nil {
			return err
		}
		if files > 0 {
			return errDrainMore
		}
		// What clients deleted from the member while it was drained is in its bin, and would go
		// with it. The member stays until that is restored (and then moved) or purged.
		if op.Args[ArgDiscardBin] != "1" {
			if err := e.binMustBeEmpty(ctx, src); err != nil {
				return err
			}
		}
		if err := e.carryAllFolders(ctx, p, src, opID); err != nil {
			return err
		}
		now := e.now().Unix()
		if op, err = e.Journal.Update(opID, now, func(o *Op) error {
			s := &o.Steps[0]
			s.Args = cloneArgs(s.Args)
			delete(s.Args, ArgCurrent)
			delete(s.Args, ArgDest)
			delete(s.Args, ArgPhase)
			delete(s.Args, ArgSize)
			delete(s.Args, ArgGeneration)
			s.State, s.Result, s.ErrorCode, s.Error, s.Updated = StepDone, ResultApplied, "", "", now
			return nil
		}); err != nil {
			return err
		}
		e.logf("INFO okdisk.pools: drain %s: member %d of shared directory %s is empty", opID, src.Seq, p.ID)
		if err := e.stopAt(HookDrainEmptied, op, 0); err != nil {
			return err
		}
	}
	var stepErr error
	run := e.stepRunner(func(err error) { stepErr = err })
	op, err = run.execStep(ctx, op, 1)
	if err != nil {
		return err
	}
	if op.Steps[1].State != StepDone {
		if stepErr != nil {
			return stepErr
		}
		return errors.New(op.Steps[1].Error)
	}
	return nil
}

// carryAllFolders walks the folders of the emptied member and makes sure each exists on another
// member (carryFolder). The pass did that folder by folder; this is the look under the mutex.
func (e *Engine) carryAllFolders(ctx context.Context, p *Pool, src Member, opID string) error {
	type item struct{ path, attrs string }
	queue := []item{{}}
	for len(queue) > 0 {
		it := queue[0]
		queue = queue[1:]
		ml, err := e.listMember(ctx, src.DirID, it.path, nil)
		if err != nil {
			return err
		}
		for _, ch := range ml.Children {
			if ch.Kind != KindFolder {
				continue
			}
			sub := item{path: joinPath(it.path, ch.Name)}
			if ch.Folder != nil && ch.Folder.Explicit {
				sub.attrs = AttrsTuple(ch.Attrs)
			}
			queue = append(queue, sub)
		}
		if it.path == "" {
			continue
		}
		if err := e.carryFolder(ctx, p, src, it.path, it.attrs, opID); err != nil {
			return err
		}
	}
	return nil
}

// applyDrainRemove removes the emptied member: `dir-delete`, `trash-purge`, then the registry.
// It runs only in a live pool and only after the moving step, which ended with the member
// empty under the pool's mutex; since then the member took nothing new. It still looks once
// more before it deletes anything.
func (e *Engine) applyDrainRemove(ctx context.Context, op *Op, s Step) (string, error) {
	p := e.pool(op.Pool)
	if p == nil {
		return "", fmt.Errorf("%w: the shared directory is not in the registry", errStepMemberMissing)
	}
	if p.State != StateLive {
		return "", fmt.Errorf("%w: the shared directory is not live", errStepWaits)
	}
	if len(op.Steps) == 0 || op.Steps[0].Action != ActDrainMove || op.Steps[0].State != StepDone || op.Steps[0].Result != ResultApplied {
		return "", errors.New("the member was not emptied by this entry")
	}
	m, _ := p.MemberByDirID(s.DirID)
	m.DirID = s.DirID
	if m.Seq == 0 {
		m.Seq = int(argInt(op.Args, ArgSeq))
	}
	cat, err := e.usableCatalog(ctx)
	if err != nil {
		return "", err
	}
	d, _ := cat.Dir(s.DirID)
	trashID := d.TrashID
	if cat.Where(s.DirID) == WhereLive {
		files, _, _, err := e.memberUsage(ctx, s.DirID, nil)
		if err != nil {
			return "", err
		}
		if files > 0 {
			return "", fmt.Errorf("the member holds %d files again; it is not removed", files)
		}
		if op.Args[ArgDiscardBin] != "1" && m.TrashID == "" {
			if err := e.binMustBeEmpty(ctx, m); err != nil {
				return "", err
			}
		}
		if trashID, err = e.Ops.DeleteMember(ctx, s.DirID); err != nil {
			return "", err
		}
		if err := e.stopAt(HookDrainBinned, op, 1); err != nil {
			return "", err
		}
	}
	if cat.Where(s.DirID) == WhereLive || cat.Where(s.DirID) == WhereBin {
		if !ValidID(trashID) {
			return "", errors.New("the bin item of the member directory is not known")
		}
		if err := e.Ops.PurgeTrash(ctx, trashID); err != nil && !errors.Is(err, ErrNotFound) {
			return "", err
		}
	}
	if err := e.stopAt(HookDrainPurged, op, 1); err != nil {
		return "", err
	}
	if err := e.dropMember(op.Pool, s.DirID, op.ID); err != nil {
		return "", err
	}
	e.logf("INFO okdisk.pools: member %s of shared directory %q (%s) was drained and removed; its store stays registered", op.Args[ArgSeq], p.Name, p.ID)
	return ResultApplied, nil
}

// CancelDrain cancels the drain of a pool. The caller has stopped the runner and holds the
// pool's mutex. The file in transfer is settled first, so every file is on exactly one member;
// then the entry is closed. The member stays in the pool with whatever was not moved yet and
// takes new files again.
//
// Errors (*DiskError): CodeNotDraining (409) when no drain is pending, CodeDrainFinishing (409)
// when everything is moved already and the empty member is being removed. Any other error means
// the file in transfer could not be settled now; the drain is still there.
func (e *Engine) CancelDrain(ctx context.Context, poolID string) (*Op, error) {
	op := e.Journal.PendingDrain(poolID)
	if op == nil {
		return nil, &DiskError{Code: CodeNotDraining, Kind: ErrPoolState, Detail: "no disk of this shared directory is being drained"}
	}
	if op.Steps[0].State == StepDone {
		return nil, &DiskError{Code: CodeDrainFinishing, Kind: ErrPoolState,
			Detail: "every file is moved already and the empty member is being removed; there is nothing left to cancel"}
	}
	ctx = context.WithoutCancel(ctx)
	if err := e.settleTransfer(ctx, op.ID); err != nil {
		return nil, err
	}
	stored, err := e.Journal.Cancel(op.ID, e.now().Unix(), ResultCancelled, nil)
	if err != nil {
		return nil, err
	}
	e.logf("INFO okdisk.pools: drain %s of shared directory %s was cancelled", op.ID, poolID)
	return stored, nil
}
