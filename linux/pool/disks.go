package pool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// Lost and shrinking disks (plan Phase 5): what "forget lost disk" (forget.go) and "drain disk"
// (drain.go) share. Both take a member out of a pool for good:
//
//   - a forgotten member is on a store that is lost. Its files are gone; the list of them is
//     exported first, then the core drops the directory (`dir-forget`), the registry drops the
//     member and the store is unregistered when nothing else is on it;
//   - a drained member is on a store that works. Its files are moved to the other members one
//     by one, then the empty member directory is deleted and purged and the registry drops it.
//
// Both are journal entries, so a daemon that dies in the middle finds at its next start what is
// left to do. Their steps work on a member directory as a whole (DirLevel): no probe gates them
// and they hold up no other write. The moving of a drain is the one step no replay runs: it
// takes hours and has its own runner (Engine.RunDrain).
//
// The registry has no state for a member that is gone (a new value would make older builds
// refuse the file), so the member simply leaves it. What the journal says about a member while
// it is on its way out reaches every surface through the hide filters (hide.go): a member that
// is being drained takes nothing new, the file a drain is moving is visible on one member only,
// and a member that is being forgotten is read as away once the catalog has dropped it.

// DiskOps is what the two operations need from the storage core beyond MemberOps. The daemon
// implements it with okdiskctl and the in-process bridge (linux/server/pool_disks.go).
//
// Error contract: a core `not_found` satisfies errors.Is(err, ErrNotFound), an offline or
// uncertain store errors.Is(err, ErrUnavailable); ErrForgetRefused and ErrStoreInUse as
// described at the methods.
type DiskOps interface {
	// ForgetMember drops a live directory whose stores are all missing from disk
	// (`dir-forget DIR`, FORMAT.md §4b). ErrForgetRefused when the core refuses because the
	// directory is not lost (a store that holds it, or history of it, can be reached).
	// ErrNotFound when the catalog holds no live directory with this id, which is also the
	// answer to a repeated forget.
	ForgetMember(ctx context.Context, dirID string) error

	// UnregisterStore removes a store from the catalog (`unregister STORE_ID`). ErrStoreInUse
	// when the core keeps it because directories are still assigned to it; ErrNotFound when the
	// store is not registered.
	UnregisterStore(ctx context.Context, storeID string) error

	// CopyFile copies one live file from one member directory to another, under the same path:
	// a verified read of the source (the bytes must have the size and SHA-256 of want), then an
	// absent-only create on the destination with attrs (the core's request tuple
	// "mode:atime:mtime", or "" for none). The parent folder exists on the destination. It
	// never overwrites: something at the path on the destination is an error.
	CopyFile(ctx context.Context, srcDirID, dstDirID, path string, want FileMeta, attrs string) error

	// VerifyFile reads the file back from the member's store and checks that its bytes have the
	// size and SHA-256 of want.
	VerifyFile(ctx context.Context, dirID, path string, want FileMeta) error

	// CreateFolderWithAttrs creates an explicit folder with attrs (`folder-create DIR PATH
	// [ATTRS]`; "" for none).
	CreateFolderWithAttrs(ctx context.Context, dirID, path, attrs string) error

	// PurgeDeletedFile permanently removes, from the bin of one member directory, the item that
	// is the file path with this size and was deleted after the generation afterGeneration. A
	// drain calls it for a source copy it deleted just before it was interrupted, whose bin item
	// it therefore never learned; afterGeneration is the generation that copy had, so an older
	// version of the file that a client deleted earlier is not touched. No such item is not an
	// error.
	PurgeDeletedFile(ctx context.Context, dirID, path string, size, afterGeneration int64) error

	// MemberBinItems counts the items in the bin of one member directory: the files and folders
	// that were deleted from it and can still be restored.
	MemberBinItems(ctx context.Context, dirID string) (int64, error)
}

var (
	// ErrForgetRefused: the core refused `dir-forget` because the directory is not lost.
	ErrForgetRefused = errors.New("the directory is not lost")
	// ErrStoreInUse: the core keeps a store because directories are assigned to it.
	ErrStoreInUse = errors.New("the store still holds directories")
)

// DiskError is the refusal of a forget or a drain. Code is the stable error code for API
// bodies; Kind is the typed error ErrorStatus maps to the HTTP status (ErrPoolState 409,
// ErrNoSpace 507, ErrUnavailable 503 with Retry-After, ErrNotFound 404, ErrInvalidArgument 400);
// Fields are extra members of the error body.
type DiskError struct {
	Code   string
	Kind   error
	Detail string
	Fields map[string]any
}

func (e *DiskError) Error() string { return e.Detail }
func (e *DiskError) Unwrap() error { return e.Kind }

// Codes of DiskError.
const (
	CodeNoMember        = "not_found"             // the pool has no member with this seq
	CodeOpInProgress    = "operation_in_progress" // another forget or drain of the pool is pending
	CodeStoreReachable  = "store_reachable"       // forget: the member's store is online
	CodeStoreNotMissing = "store_not_missing"     // forget: the store is away, but not missing from disk
	CodeMemberInBin     = "member_in_bin"         // forget: the member directory is in the bin
	CodeForgetRefused   = "forget_refused"        // forget: the core refused `dir-forget`
	CodeLastMember      = "last_member"           // drain: no member would be left
	CodeBinNotEmpty     = "bin_not_empty"         // drain: the member's bin holds files
	CodeNoSpace         = "no_space"              // drain: the other members have no room
	CodeSourceAway      = "replica_unavailable"   // drain: the member's store is not available
	CodeNotDraining     = "not_draining"          // cancel: no drain is running
	CodeDrainFinishing  = "drain_finishing"       // cancel: everything is moved already
)

// Step actions of the two operations.
const (
	// ActLostExport writes the list of the member's files to Engine.LostDir.
	ActLostExport StepAction = "lost_export"
	// ActDirForget: `dir-forget DIR`, then the registry drops the member.
	ActDirForget StepAction = "dir_forget"
	// ActStoreUnregister: `unregister STORE_ID`, when nothing else is on the store.
	ActStoreUnregister StepAction = "store_unregister"
	// ActDrainMove moves every file of the member to the other members (Engine.RunDrain).
	ActDrainMove StepAction = "drain_move"
	// ActDrainRemove: `dir-delete` and `trash-purge` of the emptied member, then the registry
	// drops it.
	ActDrainRemove StepAction = "drain_remove"
)

// Kinds of the two operations.
const (
	OpMemberForget OpKind = "member_forget"
	OpMemberDrain  OpKind = "member_drain"
)

// Argument keys of the two operations.
const (
	ArgSeq   = "seq"   // entry: the seq of the member
	ArgStore = "store" // entry and store_unregister: the member's store
	ArgFile  = "file"  // entry, lost_export and dir_forget: the name of the list of lost files

	ArgLostFiles = "lost_files" // entry: files in the list
	ArgLostBytes = "lost_bytes" // entry: their bytes
	// ArgRefused, on an entry, is why the core refused the forget; the entry was closed without
	// forgetting anything.
	ArgRefused = "refused"
	// ArgStoreKept, on an entry, is why the store stayed registered.
	ArgStoreKept = "store_kept"

	ArgFilesTotal = "files_total" // entry: files on the member when the drain started
	ArgBytesTotal = "bytes_total"
	ArgDiscardBin = "discard_bin" // entry: "1" when the admin agreed to lose the member's bin
	ArgFilesDone  = "files_done"  // drain_move: files moved so far
	ArgBytesDone  = "bytes_done"
	ArgFolders    = "folders_created" // drain_move: folders created on other members
	// The file a drain is moving right now: its path, the member it goes to, its size, and how
	// far it is (PhaseCopy, PhaseDelete).
	ArgCurrent = "current"
	ArgDest    = "dest"
	ArgSize    = "size"
	ArgPhase   = "phase"
	// ArgGeneration is the generation the file in transfer has on the source.
	ArgGeneration = "generation"
)

// The two halves of moving one file (drain.go).
const (
	// PhaseCopy: the copy is being written to the destination and verified. Until it is, the
	// destination's copy is hidden: every surface reads the file from the source.
	PhaseCopy = "copy"
	// PhaseDelete: the verified copy is on the destination and the source is being deleted.
	// The source's copy is hidden: every surface reads the file from the destination.
	PhaseDelete = "delete"
)

// ResultSkipped: the step decided that there is nothing it should do (a store that is kept
// registered because other directories are on it).
const ResultSkipped = "skipped"

func init() {
	fileArg := func(a StepAction) func(args map[string]string) error {
		return func(args map[string]string) error {
			if !ValidLostFileName(args[ArgFile]) {
				return fmt.Errorf("action %s needs a valid %q argument", a, ArgFile)
			}
			return nil
		}
	}
	dirActions[ActLostExport] = fileArg(ActLostExport)
	dirActions[ActDirForget] = fileArg(ActDirForget)
	dirActions[ActStoreUnregister] = func(args map[string]string) error {
		if s := args[ArgStore]; s != "" && !ValidID(s) {
			return fmt.Errorf("action %s needs a valid %q argument", ActStoreUnregister, ArgStore)
		}
		return nil
	}
	dirActions[ActDrainMove] = func(args map[string]string) error {
		cur := args[ArgCurrent]
		if cur == "" {
			return nil
		}
		if !ValidPath(cur) || !ValidID(args[ArgDest]) || (args[ArgPhase] != PhaseCopy && args[ArgPhase] != PhaseDelete) {
			return fmt.Errorf("action %s names a file in transfer without a valid %q, %q and %q", ActDrainMove, ArgCurrent, ArgDest, ArgPhase)
		}
		return nil
	}
	dirActions[ActDrainRemove] = func(map[string]string) error { return nil }
}

// diskAction reports whether the action belongs to a forget or a drain.
func diskAction(a StepAction) bool {
	switch a {
	case ActLostExport, ActDirForget, ActStoreUnregister, ActDrainMove, ActDrainRemove:
		return true
	}
	return false
}

// backgroundAction reports whether the action is run by its own runner only, never by a replay.
func backgroundAction(a StepAction) bool { return a == ActDrainMove }

// diskHides adds what a pending step of a forget or a drain means for reads and placement.
func (s Step) diskHides(h Hides) {
	switch s.Action {
	case ActDirForget:
		h.mark(s.DirID, leavingMark)
	case ActDrainMove:
		h.mark(s.DirID, noNewMark)
	case ActDrainRemove:
		// The emptied member directory is deleted and purged a moment before the registry
		// drops the member: like a member that is being forgotten, it is read as away and empty
		// in between, instead of failing every request that still names it.
		h.mark(s.DirID, noNewMark)
		h.mark(s.DirID, leavingMark)
	}
	if s.Action != ActDrainMove || s.Args[ArgCurrent] == "" {
		return
	}
	switch s.Args[ArgPhase] {
	case PhaseCopy:
		if dest := s.Args[ArgDest]; ValidID(dest) {
			h[dest] = append(h[dest], s.Args[ArgCurrent])
		}
	case PhaseDelete:
		h[s.DirID] = append(h[s.DirID], s.Args[ArgCurrent])
	}
}

// memberLeft reports whether a finished step took its member directory out of the catalog for
// good: the member was forgotten, or drained and removed.
func (s Step) memberLeft() bool {
	if s.State != StepDone || (s.Action != ActDirForget && s.Action != ActDrainRemove) {
		return false
	}
	return s.Result == ResultApplied || s.Result == ResultAlreadyApplied
}

// Draining returns the member directories of a pool that are being drained: they take nothing
// new. poolID "" means every pool.
func (j *Journal) Draining(poolID string) map[string]bool {
	out := map[string]bool{}
	for _, op := range j.Pending(poolID) {
		for _, s := range op.Steps {
			if s.State != StepDone && (s.Action == ActDrainMove || s.Action == ActDrainRemove) {
				out[s.DirID] = true
			}
		}
	}
	return out
}

// PendingDrain returns the drain of a pool that has not finished, or nil.
func (j *Journal) PendingDrain(poolID string) *Op {
	for _, op := range j.Pending(poolID) {
		if op.Kind == OpMemberDrain {
			return op
		}
	}
	return nil
}

// PendingDiskOp returns a forget or a drain of the pool that is still on its way, or nil: while
// there is one, no other forget or drain of that pool is started. A forget that only waits to
// unregister its store is over as far as the pool is concerned.
func (e *Engine) PendingDiskOp(poolID string) *Op {
	for _, op := range e.Journal.Pending(poolID) {
		if op.Kind != OpMemberForget && op.Kind != OpMemberDrain {
			continue
		}
		for _, s := range op.Steps {
			if s.State != StepDone && s.Action != ActStoreUnregister {
				return op
			}
		}
	}
	return nil
}

func opInProgress(op *Op) error {
	what := "a drain"
	if op.Kind == OpMemberForget {
		what = "a forget"
	}
	return &DiskError{Code: CodeOpInProgress, Kind: ErrPoolState, Fields: map[string]any{"operation": op.ID, "kind": string(op.Kind)},
		Detail: what + " of a disk of this shared directory has not finished yet; one disk leaves at a time"}
}

// memberBySeq returns the member of a pool with this seq.
func memberBySeq(p *Pool, seq int) (Member, bool) {
	for _, m := range p.Members {
		if m.Seq == seq {
			return m, true
		}
	}
	return Member{}, false
}

func noMember(seq int) error {
	return &DiskError{Code: CodeNoMember, Kind: ErrNotFound, Detail: fmt.Sprintf("the shared directory has no member %d", seq)}
}

// stopError is the error of a hook: the run ends at once, without another write, exactly as a
// daemon that died there (Engine.Hook). Nothing is cleaned up or recorded after it.
type stopError struct{ err error }

func (s *stopError) Error() string { return s.err.Error() }
func (s *stopError) Unwrap() error { return s.err }

// Stopped reports whether err is the stop of a crash-test hook.
func Stopped(err error) bool {
	var s *stopError
	return errors.As(err, &s)
}

// stopAt calls the hook at a point of a forget or a drain.
func (e *Engine) stopAt(point HookPoint, op *Op, step int) error {
	if err := e.hook(point, op, step); err != nil {
		return &stopError{err: err}
	}
	return nil
}

// stepRunner returns a copy of the engine for running the steps of a forget or a drain from the
// operation itself: onErr receives the typed error of a step that fails, and the stop of a
// crash-test hook around a step is marked as one (Stopped), like a stop inside a step.
func (e *Engine) stepRunner(onErr func(error)) *Engine {
	run := *e
	run.onDiskErr = onErr
	if hook := e.Hook; hook != nil {
		run.Hook = func(point HookPoint, op *Op, step int) error {
			if err := hook(point, op, step); err != nil {
				return &stopError{err: err}
			}
			return nil
		}
	}
	return &run
}

// applyDisk runs a step of a forget or of the removal that ends a drain.
func (e *Engine) applyDisk(ctx context.Context, op *Op, s Step) (trashID, result string, err error) {
	switch s.Action {
	case ActLostExport:
		result, err = e.applyLostExport(ctx, op, s)
	case ActDirForget:
		result, err = e.applyDirForget(ctx, op, s)
	case ActStoreUnregister:
		result, err = e.applyStoreUnregister(ctx, op, s)
	case ActDrainRemove:
		result, err = e.applyDrainRemove(ctx, op, s)
	default:
		err = fmt.Errorf("the action %q is not run by a replay", s.Action)
	}
	if err != nil && e.onDiskErr != nil {
		e.onDiskErr(err)
	}
	return "", result, err
}

// dropMember takes a member out of the registry and closes what the journal and the bin groups
// still hold about it. It is safe to repeat. except is the entry that is doing the removal.
func (e *Engine) dropMember(poolID, dirID, except string) error {
	p := e.pool(poolID)
	if p != nil {
		if _, ok := p.MemberByDirID(dirID); ok {
			err := e.Pools.Update(func(r *Registry) error {
				q := r.Pool(poolID)
				if q == nil {
					return nil
				}
				kept := make([]Member, 0, len(q.Members))
				for _, m := range q.Members {
					if m.DirID != dirID {
						kept = append(kept, m)
					}
				}
				q.Members = kept
				return nil
			})
			if err != nil {
				return fmt.Errorf("the member could not be taken out of the registry: %w", err)
			}
		}
	}
	now := e.now().Unix()
	for _, other := range e.Journal.Pending(poolID) {
		if other.ID == except {
			continue
		}
		if _, err := e.Journal.Cancel(other.ID, now, ResultMemberGone, func(s Step) bool { return s.DirID == dirID }); err != nil {
			return err
		}
	}
	if e.Bin != nil {
		if err := e.Bin.Prune(func(_ *BinGroup, it BinGroupItem) bool { return it.DirID != dirID }); err != nil {
			e.logf("WARNING okdisk.pools: the bin groups could not be updated: %v", err)
		}
	}
	return nil
}

// setOpArgs writes arguments of an entry ("" removes one).
func (e *Engine) setOpArgs(opID string, kv map[string]string) (*Op, error) {
	return e.Journal.Update(opID, e.now().Unix(), func(o *Op) error {
		if o.Args == nil {
			o.Args = map[string]string{}
		}
		for k, v := range kv {
			if v == "" {
				delete(o.Args, k)
			} else {
				o.Args[k] = v
			}
		}
		return nil
	})
}

func argInt(args map[string]string, key string) int64 {
	n, err := strconv.ParseInt(args[key], 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// AttrsTuple turns the attribute object of a listing (Child.Attrs, as the core's browse emits
// it: {"mode":…, "atime":{"seconds":…,"nanoseconds":…}, "mtime":{…}, "ctime":{…}}) into the
// request tuple "mode:atime:mtime" of the core's `create-with-attrs` and `folder-create`. It
// returns "" when the entry has none of the three (an entry written before attributes existed).
// The change time is not part of a request: the core sets it.
func AttrsTuple(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	type ts struct {
		Seconds     *int64 `json:"seconds"`
		Nanoseconds int64  `json:"nanoseconds"`
	}
	var a struct {
		Mode  *int64 `json:"mode"`
		Atime *ts    `json:"atime"`
		Mtime *ts    `json:"mtime"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return ""
	}
	packed := func(t *ts) int64 {
		if t == nil || t.Seconds == nil || *t.Seconds < 0 || t.Nanoseconds < 0 || t.Nanoseconds > 999999999 {
			return -1
		}
		return *t.Seconds*1_000_000_000 + t.Nanoseconds
	}
	mode := int64(-1)
	if a.Mode != nil && *a.Mode >= 0 && *a.Mode <= 0o777 {
		mode = *a.Mode
	}
	atime, mtime := packed(a.Atime), packed(a.Mtime)
	if mode == -1 && atime == -1 && mtime == -1 {
		return ""
	}
	return fmt.Sprintf("%d:%d:%d", mode, atime, mtime)
}

// withoutMember returns the members and the facts of a probe without one member: the view the
// placement of a drained file decides on.
func withoutMember(members []Member, facts Facts, dirID string) ([]Member, Facts) {
	var ms []Member
	for _, m := range members {
		if m.DirID != dirID {
			ms = append(ms, m)
		}
	}
	var fs Facts
	for _, f := range facts.Members {
		if f.DirID != dirID {
			fs.Members = append(fs.Members, f)
		}
	}
	return ms, fs
}

// memberUsage walks the tree of one member directory and counts its live files. With hides the
// files a pending delete is about to remove are left out.
func (e *Engine) memberUsage(ctx context.Context, dirID string, hides Hides) (files, bytes, largest int64, err error) {
	queue := []string{""}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return 0, 0, 0, err
		}
		folder := queue[0]
		queue = queue[1:]
		ml, err := e.listMember(ctx, dirID, folder, hides)
		if err != nil {
			return 0, 0, 0, err
		}
		for _, ch := range ml.Children {
			path := joinPath(folder, ch.Name)
			if ch.Kind == KindFolder {
				queue = append(queue, path)
				continue
			}
			files++
			if ch.File != nil {
				bytes = satAdd(bytes, ch.File.Size)
				if ch.File.Size > largest {
					largest = ch.File.Size
				}
			}
		}
	}
	return files, bytes, largest, nil
}

// listMember returns one member's own children of folder. The member must not have failed its
// proof; whether an unproven listing will do is the caller's decision.
func (e *Engine) listMember(ctx context.Context, dirID, folder string, hides Hides) (MemberListing, error) {
	lf, err := e.Ops.ListFacts(ctx, []string{dirID}, folder)
	if err != nil {
		return MemberListing{}, err
	}
	hides.FilterListFacts(folder, &lf)
	for _, ml := range lf.Members {
		if ml.DirID != dirID {
			continue
		}
		if ml.Proof() == ProofError {
			detail := ml.Error
			if ml.ErrorMessage != "" {
				detail += ": " + ml.ErrorMessage
			}
			return MemberListing{}, &PlaceError{Kind: ErrMemberFailed, Path: folder, DirID: dirID, Detail: "the member could not be listed: " + detail}
		}
		ml.Children = uniqueChildren(ml.Children)
		return ml, nil
	}
	return MemberListing{}, &PlaceError{Kind: ErrMemberFailed, Path: folder, DirID: dirID, Detail: "the listing returned nothing for the member"}
}

// uniqueChildren returns the children of one member's listing with every name once. The raw
// listing names a folder twice when the member holds it both as an explicit folder and as the
// parent of something (the merged listing of a pool folds that by itself); the explicit row,
// which carries the folder's attributes, is the one that is kept.
func uniqueChildren(children []Child) []Child {
	at := make(map[string]int, len(children))
	out := make([]Child, 0, len(children))
	for _, ch := range children {
		i, seen := at[ch.Name]
		if !seen {
			at[ch.Name] = len(out)
			out = append(out, ch)
			continue
		}
		if ch.Kind == KindFolder && out[i].Kind == KindFolder && ch.Folder != nil && ch.Folder.Explicit &&
			(out[i].Folder == nil || !out[i].Folder.Explicit) {
			out[i] = ch
		}
	}
	return out
}
