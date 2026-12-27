package pool

import (
	"context"
	"fmt"
	"strings"
)

// The operations of a pool that take a commit on more than one member (plan §3.6, Phase 3):
// folder delete, removal of an empty folder, folder rename or move, and a file move over a file
// that lives on another member. Each one is decided from probes of all members (with the hide
// filters applied), written to the journal, and only then committed member by member.
//
// A folder has no single home: it can be explicit on several members and can outlive its files
// on a member, so every member that holds it, explicitly or implied, is a holder and gets a
// step. The explicit rows (and with them the folder's attributes) travel with the member's own
// `folder-rename`, so a rename keeps them.
//
// The caller holds the pool's mutex and has passed Engine.WriteGate.

// OpResult is the outcome of a journalled operation.
type OpResult struct {
	// Op is the journal entry as stored after the attempt. It may still have pending steps.
	Op *Op
	// DestExisted: a rename or move replaced something at its destination.
	DestExisted bool
}

// Pending counts the steps that have not run yet.
func (r *OpResult) Pending() int {
	if r == nil || r.Op == nil {
		return 0
	}
	return r.Op.PendingSteps()
}

// DestPolicy says what a folder rename or move does when something is at its destination.
type DestPolicy int

const (
	// DestMustBeFree: anything at the destination is ErrConflict, as for the core's
	// `folder-rename` ("never merged or overwritten").
	DestMustBeFree DestPolicy = iota
	// DestReplaceEmptyFolder: an empty folder at the destination is removed first; a file is
	// ErrNotDirectory and a folder with children ErrNotEmpty, as for the core's `move`.
	DestReplaceEmptyFolder
	// DestReplace: whatever is at the destination goes into the bin first (WebDAV MOVE with
	// Overwrite: T).
	DestReplace
)

// FolderMove are the options of Engine.MoveFolder.
type FolderMove struct {
	Dest DestPolicy
	// RequireParent: the parent folder of the destination must exist in the pool, else
	// ErrNotFound with ClashParentMissing (the core's `move`; WebDAV answers 409).
	RequireParent bool
}

func hidePrefix(path string) *string { return &path }

func (e *Engine) newOp(kind OpKind, p *Pool, args map[string]string, ordered bool) (*Op, error) {
	id, err := NewID()
	if err != nil {
		return nil, err
	}
	return &Op{ID: id, Kind: kind, Pool: p.ID, Args: args, Created: e.now().Unix(), Ordered: ordered}, nil
}

// start writes the entry (the write that precedes the first member commit) and runs every step
// that can run now.
func (e *Engine) start(ctx context.Context, p *Pool, op *Op) (*Op, error) {
	// The commits of a journalled operation are not tied to the request: a client that goes away
	// must not leave a step half-tried.
	ctx = context.WithoutCancel(ctx)
	states, err := e.memberStates(ctx, p)
	if err != nil {
		return nil, err
	}
	if err := e.Journal.Add(op); err != nil {
		if IsReplaced(err) {
			return nil, fmt.Errorf("the operation was recorded, but the journal directory could not be synced (it is recorded and runs after a restart): %w", err)
		}
		return nil, fmt.Errorf("the operation was not started: %w", err)
	}
	return e.runSteps(ctx, op, states, true)
}

// unfinished is the error of an ordered operation that did not complete in the request: the
// entry stays in the journal and the reconciler finishes it.
func unfinished(p *Pool, op *Op, path string) error {
	for _, s := range op.Steps {
		if s.State == StepDone {
			continue
		}
		kind := ErrMemberFailed
		if s.ErrorCode == StepErrUnavailable {
			kind = ErrUnavailable
		}
		pe := &PlaceError{Kind: kind, Path: path, DirID: s.DirID,
			Detail: "the operation is recorded and will be completed, but a disk has not taken its part yet"}
		if m, ok := p.MemberByDirID(s.DirID); ok {
			pe.Seq = m.Seq
		}
		return pe
	}
	return nil
}

func (e *Engine) probePath(ctx context.Context, p *Pool, path string) (Facts, error) {
	ids := activeIDs(p.Members)
	if len(ids) == 0 {
		return Facts{}, &PlaceError{Kind: ErrUnavailable, Path: path, Detail: "the pool has no active member"}
	}
	return e.Probe(ctx, ProbeRequest{MemberIDs: ids, Args: PathProbeArgs(path)})
}

// folderAt resolves path to a folder and its holders.
func (e *Engine) folderAt(ctx context.Context, p *Pool, path string) (Located, Facts, error) {
	if !ValidPath(path) {
		return Located{}, Facts{}, invalidPath(path)
	}
	facts, err := e.probePath(ctx, p, path)
	if err != nil {
		return Located{}, Facts{}, err
	}
	loc, err := Locate(path, p.Members, facts)
	if err != nil {
		return Located{}, Facts{}, err
	}
	switch loc.Kind {
	case KindNone:
		return Located{}, Facts{}, &PlaceError{Kind: ErrNotFound, Path: path, Detail: "folder not found"}
	case KindFile:
		return Located{}, Facts{}, &PlaceError{Kind: ErrInvalidArgument, Path: path, Seq: loc.Member.Seq, DirID: loc.Member.DirID,
			Clash: ClashFileAtPath, Detail: "path is a file, not a folder"}
	}
	return loc, facts, nil
}

// DeleteFolder deletes a folder with everything below it (§3.6 "Delete folder"): one
// `folder-delete` on each member that holds part of it, so one bin item per member.
//
// The folder disappears from every surface the moment the entry is written, including the part
// on a member that is away: that member's step stays pending behind a hide filter and runs when
// its store returns. The result is therefore a success as soon as the entry is durable; OpResult
// says how many members are still owed.
//
// Errors: ErrNotFound when nothing is at the path, ErrInvalidArgument (ClashFileAtPath) for a
// file, ErrMemberFailed when a member's facts cannot be trusted. Nothing is changed then.
func (e *Engine) DeleteFolder(ctx context.Context, p *Pool, path string) (*OpResult, error) {
	loc, _, err := e.folderAt(ctx, p, path)
	if err != nil {
		return nil, err
	}
	op, err := e.newOp(OpFolderDelete, p, map[string]string{ArgPath: path}, false)
	if err != nil {
		return nil, err
	}
	for _, m := range loc.Holders {
		op.Steps = append(op.Steps, Step{DirID: m.DirID, Action: ActFolderDelete,
			Args: map[string]string{ArgPath: path}, Hide: hidePrefix(path), State: StepPending})
	}
	stored, err := e.start(ctx, p, op)
	if err != nil {
		return &OpResult{Op: stored}, err
	}
	return &OpResult{Op: stored}, nil
}

// RemoveEmptyFolder removes a folder only if it is empty across all members (§3.6 "rmdir").
//
// Emptiness is judged on the merged listing. If the only children are on a member that is away,
// the answer is ErrUnavailable (503): nothing can be said for sure, and nothing is removed. If
// any child is there on an available member: ErrNotEmpty. An empty folder is removed with one
// `rmdir` on every holder; a holder that is away keeps its step pending behind a hide filter,
// like a folder delete.
//
// Other errors: ErrNotFound, ErrNotDirectory for a file.
func (e *Engine) RemoveEmptyFolder(ctx context.Context, p *Pool, path string) (*OpResult, error) {
	if !ValidPath(path) {
		return nil, invalidPath(path)
	}
	listing, err := e.List(ctx, p.Members, path)
	if err != nil {
		return nil, err
	}
	switch listing.Self.Kind {
	case KindNone:
		return nil, &PlaceError{Kind: ErrNotFound, Path: path, Detail: "folder not found"}
	case KindFile:
		return nil, &PlaceError{Kind: ErrNotDirectory, Path: path, Seq: listing.Self.Member.Seq, DirID: listing.Self.Member.DirID,
			Clash: ClashFileAtPath, Detail: "rmdir path is a file"}
	}
	if len(listing.Entries) > 0 {
		for _, entry := range listing.Entries {
			if entry.Available {
				return nil, &PlaceError{Kind: ErrNotEmpty, Path: path, Detail: "folder is not empty"}
			}
		}
		return nil, &PlaceError{Kind: ErrUnavailable, Path: path,
			Detail: "the folder holds files on a member that is not available now"}
	}
	op, err := e.newOp(OpFolderRmdir, p, map[string]string{ArgPath: path}, false)
	if err != nil {
		return nil, err
	}
	for _, m := range listing.Self.Holders {
		op.Steps = append(op.Steps, Step{DirID: m.DirID, Action: ActFolderRmdir,
			Args: map[string]string{ArgPath: path}, Hide: hidePrefix(path), State: StepPending})
	}
	stored, err := e.start(ctx, p, op)
	if err != nil {
		return &OpResult{Op: stored}, err
	}
	return &OpResult{Op: stored}, nil
}

func pathWithin(path, folder string) bool {
	return strings.HasPrefix(path, folder+"/")
}

// MoveFolder renames or moves a folder (§3.6 "Rename / move folder"): one `folder-rename` on
// every member that holds part of it.
//
// It is refused with ErrUnavailable (503) when any member holding part of the folder, or of what
// is replaced at the destination, cannot take a commit now, or still has a pending journal step:
// new files could otherwise be written under the new name while a disk still holds the old one.
// Nothing is changed then.
//
// The destination is checked across all members, including unavailable ones: a file above it is
// ErrConflict (ClashFileAtAncestor); something at it is handled by opt.Dest. With
// opt.RequireParent its parent folder must exist in the pool.
//
// The steps run in order: first what clears the destination, then the renames. If one does not
// complete, the error says so (ErrUnavailable or ErrMemberFailed), the entry stays in the
// journal, the reconciler completes it, and until then WriteGate refuses other writes to the
// pool.
func (e *Engine) MoveFolder(ctx context.Context, p *Pool, from, to string, opt FolderMove) (*OpResult, error) {
	if !ValidPath(to) {
		return nil, invalidPath(to)
	}
	src, srcFacts, err := e.folderAt(ctx, p, from)
	if err != nil {
		return nil, err
	}
	if from == to {
		return nil, &PlaceError{Kind: ErrInvalidArgument, Path: to, Detail: "path and new_path are the same"}
	}
	if pathWithin(to, from) || pathWithin(from, to) {
		return nil, &PlaceError{Kind: ErrInvalidArgument, Path: to,
			Detail: "a folder cannot be moved into itself or onto its own parent chain"}
	}
	involved := map[string]Member{}
	for _, m := range src.Holders {
		if f, _ := srcFacts.For(m.DirID); !f.Usable() {
			return nil, &PlaceError{Kind: ErrUnavailable, Path: from, Seq: m.Seq, DirID: m.DirID,
				Detail: "part of the folder is on a member that is not available; a folder is renamed only when every disk holding part of it is there"}
		}
		involved[m.DirID] = m
	}

	dstFacts, err := e.probePath(ctx, p, to)
	if err != nil {
		return nil, err
	}
	cands, err := participants(to, p.Members, dstFacts)
	if err != nil {
		return nil, err
	}
	for _, c := range cands {
		if c.f.FileAtAncestor {
			return nil, clashError(ErrConflict, ClashFileAtAncestor, to, c, "a parent of the destination is a file")
		}
	}
	var clear []Step // what frees the destination, in member order
	destExisted := false
	for _, c := range cands {
		kind := c.f.KindAtPath
		if kind != KindFile && kind != KindFolder {
			continue
		}
		destExisted = true
		clash := ClashFolderAtPath
		if kind == KindFile {
			clash = ClashFileAtPath
		}
		action := ActFolderDelete
		switch opt.Dest {
		case DestMustBeFree:
			return nil, clashError(ErrConflict, clash, to, c, "the destination already exists (never overwritten)")
		case DestReplaceEmptyFolder:
			if kind == KindFile {
				return nil, clashError(ErrNotDirectory, clash, to, c, "a folder cannot replace a file")
			}
			action = ActFolderRmdir
		case DestReplace:
			if kind == KindFile {
				action = ActFileDelete
			}
		}
		if !c.f.Usable() {
			return nil, clashError(ErrUnavailable, clash, to, c, "the destination exists on a member that is not available for writing")
		}
		involved[c.m.DirID] = c.m
		clear = append(clear, Step{DirID: c.m.DirID, Action: action, Args: map[string]string{ArgPath: to}, State: StepPending})
	}
	if destExisted && opt.Dest == DestReplaceEmptyFolder {
		listing, err := e.List(ctx, p.Members, to)
		if err != nil {
			return nil, err
		}
		if len(listing.Entries) > 0 {
			return nil, &PlaceError{Kind: ErrNotEmpty, Path: to, Clash: ClashFolderAtPath, Detail: "move destination folder is not empty"}
		}
	}
	if parent, _ := SplitPath(to); opt.RequireParent && parent != "" {
		facts, err := e.probePath(ctx, p, parent)
		if err != nil {
			return nil, err
		}
		loc, err := Locate(parent, p.Members, facts)
		if err != nil {
			return nil, err
		}
		if loc.Kind != KindFolder {
			return nil, &PlaceError{Kind: ErrNotFound, Path: to, Clash: ClashParentMissing, Detail: "parent folder does not exist"}
		}
	}
	// A member that still owes a commit of an earlier operation takes no part in a rename: its
	// pending step names paths, and the rename would move what that step is about.
	owing := e.Journal.PendingMembers(p.ID)
	for id, m := range involved {
		if owing[id] {
			return nil, &PlaceError{Kind: ErrUnavailable, Path: from, Seq: m.Seq, DirID: id,
				Detail: "an earlier operation is still pending on a disk that holds part of the folder"}
		}
	}

	op, err := e.newOp(OpFolderRename, p, map[string]string{ArgPath: from, ArgNewPath: to}, true)
	if err != nil {
		return nil, err
	}
	op.Steps = append(op.Steps, clear...)
	for _, m := range src.Holders {
		op.Steps = append(op.Steps, Step{DirID: m.DirID, Action: ActFolderRename,
			Args: map[string]string{ArgPath: from, ArgNewPath: to}, State: StepPending})
	}
	stored, err := e.start(ctx, p, op)
	res := &OpResult{Op: stored, DestExisted: destExisted}
	if err != nil {
		return res, err
	}
	if err := unfinished(p, stored, from); err != nil {
		return res, err
	}
	return res, nil
}

// MoveFileOver runs a file move that needs more than the one `move` commit on the source's
// member (§3.6 "Rename / move file"): the destination is a live file on another member, or, with
// replaceFolder, a folder (WebDAV MOVE with Overwrite: T onto a collection). What is at the
// destination goes into the bin of the members that hold it, then the source is moved on its
// own member. A destination file on the source's member needs no step: the core replaces it.
//
// It decides again from its own probes, so the caller only has to know that a plain move will
// not do (MovePlan.Replace, or ErrIsFolder from PlanMove). Every member involved must be able to
// take a commit and owe none from an earlier operation (ErrUnavailable). The steps run in order
// and are completed by the reconciler if one does not run now (ErrUnavailable or
// ErrMemberFailed, as for MoveFolder).
func (e *Engine) MoveFileOver(ctx context.Context, p *Pool, from, to string, replaceFolder bool) (*OpResult, error) {
	if !ValidPath(from) {
		return nil, invalidPath(from)
	}
	if !ValidPath(to) {
		return nil, invalidPath(to)
	}
	srcFacts, err := e.probePath(ctx, p, from)
	if err != nil {
		return nil, err
	}
	src, err := ResolveFile(p.Settings, from, p.Members, srcFacts)
	if err != nil {
		return nil, err
	}
	if from == to || pathWithin(to, from) || pathWithin(from, to) {
		return nil, &PlaceError{Kind: ErrInvalidArgument, Path: to, Detail: "the destination lies on the source's own path"}
	}
	dstFacts, err := e.probePath(ctx, p, to)
	if err != nil {
		return nil, err
	}
	cands, err := participants(to, p.Members, dstFacts)
	if err != nil {
		return nil, err
	}
	for _, c := range cands {
		if c.f.FileAtAncestor {
			return nil, clashError(ErrConflict, ClashFileAtAncestor, to, c, "a parent of the destination is a file")
		}
	}
	involved := []Member{src.Member}
	var steps []Step
	destExisted := false
	for _, c := range cands {
		switch c.f.KindAtPath {
		case KindFile:
			destExisted = true
			if c.m.DirID == src.Member.DirID {
				continue // replaced by the move itself
			}
			if !c.f.Usable() {
				return nil, clashError(ErrUnavailable, ClashFileAtPath, to, c, "the destination exists on a member that is not available for writing")
			}
			steps = append(steps, Step{DirID: c.m.DirID, Action: ActFileDelete, Args: map[string]string{ArgPath: to}, State: StepPending})
		case KindFolder:
			destExisted = true
			if !replaceFolder {
				return nil, clashError(ErrIsFolder, ClashFolderAtPath, to, c, "a file cannot replace a folder")
			}
			if !c.f.Usable() {
				return nil, clashError(ErrUnavailable, ClashFolderAtPath, to, c, "the destination exists on a member that is not available for writing")
			}
			steps = append(steps, Step{DirID: c.m.DirID, Action: ActFolderDelete, Args: map[string]string{ArgPath: to}, State: StepPending})
		default:
			continue
		}
		involved = append(involved, c.m)
	}
	owing := e.Journal.PendingMembers(p.ID)
	for _, m := range involved {
		if owing[m.DirID] {
			return nil, &PlaceError{Kind: ErrUnavailable, Path: from, Seq: m.Seq, DirID: m.DirID,
				Detail: "an earlier operation is still pending on a disk this move needs"}
		}
	}
	op, err := e.newOp(OpMoveOverwrite, p, map[string]string{ArgPath: from, ArgNewPath: to}, true)
	if err != nil {
		return nil, err
	}
	op.Steps = append(steps, Step{DirID: src.Member.DirID, Action: ActFileMove,
		Args: map[string]string{ArgPath: from, ArgNewPath: to}, State: StepPending})
	stored, err := e.start(ctx, p, op)
	res := &OpResult{Op: stored, DestExisted: destExisted}
	if err != nil {
		return res, err
	}
	if err := unfinished(p, stored, from); err != nil {
		return res, err
	}
	return res, nil
}
