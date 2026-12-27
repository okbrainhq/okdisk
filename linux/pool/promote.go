package pool

import (
	"context"
	"errors"
	"fmt"
	"sort"
)

// Transfers between top-level directories ("server-side promote", plan §5 "Phase 6"): move or
// copy a file or a folder from one top-level directory to another without a client round trip.
// The workflow it serves is the one of §1: picks are moved from a shared directory to a plain
// replicated one.
//
// A top-level directory is either a shared directory (a pool) or a plain directory. All four
// combinations run through the same code; the two kinds differ in two places only:
//
//   - reading: a pool is read through the Engine (the union of its members, with the hide
//     filters of the journal applied); a plain directory is read with the same probe and
//     listing, as a tree with a single holder;
//   - writing: a file for a pool goes to the member placement chooses (Planner.Upload, with the
//     one-path-one-member checks); a file for a plain directory goes to that directory.
//
// One file is one unit of three steps, in this order:
//
//  1. copy: the source is read through the core's verified read and stored at the destination
//     with the core's ordinary `put`, which re-reads and verifies every replica before it
//     commits. The sha256 and size the core stored must be the source's;
//  2. verify (move only): the destination is read back in full through the core's verified
//     read and its sha256 and size are compared with the source's once more;
//  3. delete (move only): the source file is deleted (into the bin of its directory), after a
//     last look that it is still the file that was copied.
//
// Nothing is deleted at the source before step 2 has succeeded. A daemon that dies anywhere in
// between leaves either both copies or only the destination, never neither.
//
// No journal. A transfer needs none, for a folder either: every file is its own unit, and a
// half-done folder transfer breaks no rule of either directory (each file is live at the
// source, at the destination, or for a moment at both). What makes a retry finish cleanly is
// the rule for a destination that already holds something:
//
//   - a file with the same content (sha256 and size) counts as already transferred: nothing is
//     written, and a move verifies it and deletes the source. This holds with and without
//     Overwrite, because nothing is overwritten;
//   - a file with other content is replaced when Overwrite is set and ErrExists otherwise;
//   - a folder transfer merges into a folder that is already there;
//   - a file never replaces a folder and a folder never replaces a file (ErrIsFolder,
//     ErrNotDirectory). A transfer removes nothing at the destination.
//
// Locking is the caller's: it holds the mutex of every pool involved (LockPools, a fixed order
// by pool id) for the whole run. Run itself passes Engine.WriteGate for every pool it writes to.

// TransferIO is what a transfer needs from the storage core, per core directory: a plain
// directory or a member directory of a pool. The WebDAV server implements it over the
// in-process bridge, the user and admin API over the bridge and okdiskctl.
//
// Probe, ListFacts, DeleteFile, CreateFolder and RemoveEmptyFolder are the methods of the same
// name of MemberOps. They are also called for plain directories here: the bridge's probe and
// listing work on any live directory.
type TransferIO interface {
	Probe(ctx context.Context, req ProbeRequest) (Facts, error)
	ListFacts(ctx context.Context, dirIDs []string, folder string) (ListFacts, error)

	// CopyFile reads the file src through the core's verified read, refuses it unless it is the
	// content want describes (sha256 and size), and stores it at dst with the core's `put`.
	// With createOnly nothing may be at dst (the core's absent-only create); without it the
	// file at dst is replaced. A modification time in want is carried over. It returns the
	// sha256 and size the core stored.
	CopyFile(ctx context.Context, src, dst FileRef, want FileMeta, createOnly bool) (FileMeta, error)

	// VerifyFile reads the whole file through the core's verified read and returns the sha256
	// and size of the bytes it read.
	VerifyFile(ctx context.Context, ref FileRef) (FileMeta, error)

	DeleteFile(ctx context.Context, dirID, path string) (trashID string, err error)
	CreateFolder(ctx context.Context, dirID, path string) error
	RemoveEmptyFolder(ctx context.Context, dirID, path string) (trashID string, err error)
}

// WritableChecker is an optional part of a TransferIO: a read-only check that a plain directory
// can take a commit now (the core's `preflight`). With it, a transfer whose plain destination,
// or plain source of a move, cannot be written is refused before anything is copied.
type WritableChecker interface {
	CheckWritable(ctx context.Context, dirID string) error
}

// FileRef names a path inside one core directory.
type FileRef struct {
	DirID string
	Path  string
}

// TransferSide is one end of a transfer: a top-level directory.
type TransferSide struct {
	// Pool is the shared directory, as the registry holds it now (read under its mutex). nil
	// for a plain directory.
	Pool *Pool
	// DirID is the id of the plain directory when Pool is nil.
	DirID string
}

// ID returns the id access rules and results name the directory by: the pool id, never a
// member's.
func (s TransferSide) ID() string {
	if s.Pool != nil {
		return s.Pool.ID
	}
	return s.DirID
}

// members returns the holders of the tree: the members of a pool, or the plain directory as
// the single holder of everything in it (with seq 0, so that no error speaks of a "member").
func (s TransferSide) members() []Member {
	if s.Pool != nil {
		return s.Pool.Members
	}
	return []Member{{Seq: 0, DirID: s.DirID, State: MemberActive}}
}

// TransferRequest describes one transfer.
type TransferRequest struct {
	Src, Dst TransferSide
	// From is the source path inside Src, To the destination path inside Dst.
	From, To string
	// Move deletes each source file once its copy is verified; without it the source stays.
	Move bool
	// Overwrite lets a destination file with other content be replaced.
	Overwrite bool
	// Shallow copies only the folder itself, not what is in it (WebDAV COPY with Depth: 0).
	Shallow bool
}

// TransferPoint names a place in the transfer of one file where a test can stop the run.
type TransferPoint string

const (
	// TransferAfterCopy: the destination holds the file; nothing was verified or deleted yet.
	TransferAfterCopy TransferPoint = "promote_after_copy"
	// TransferAfterVerify: the copy was read back and is right; the source still exists.
	TransferAfterVerify TransferPoint = "promote_after_verify"
	// TransferAfterDelete: the source file is gone.
	TransferAfterDelete TransferPoint = "promote_after_delete"
)

// TransferFailure is one path of a folder transfer that was not transferred.
type TransferFailure struct {
	Path string // source path
	To   string // destination path
	Err  error
}

// TransferResult says what a transfer did. After an error it is still returned (when the run
// got as far as looking at the source) and says exactly what was transferred and what was not.
type TransferResult struct {
	Kind PathKind // what the source is: file or folder
	// DestExisted: something was already at the destination path (a file that was replaced or
	// found identical, or a folder that was merged into).
	DestExisted bool
	// Files counts the source files the transfer covers.
	Files int
	// Copied counts the files stored at the destination, Bytes their size.
	Copied int
	Bytes  int64
	// AlreadyThere counts the files the destination already held with the same content.
	AlreadyThere int
	// Deleted counts the source files removed after their copy was verified (move).
	Deleted int
	// FoldersCreated counts the folders created at the destination.
	FoldersCreated int
	// SourceRemoved: a moved folder itself is gone from the source. A moved file is gone when
	// Deleted is 1.
	SourceRemoved bool
	// SourceLeft says why the folder of a complete folder move is still at the source, emptied
	// of everything that was transferred (nil when it was removed, and for every other request).
	// It is not an error of the transfer: every file is at the destination.
	SourceLeft error
	// Failed lists the paths that were refused or failed, in source order. Everything in it is
	// still at the source.
	Failed []TransferFailure
	// Remaining lists the source files that were not tried because the run stopped. They are
	// still at the source.
	Remaining []string
}

// Done counts the files that are at the destination now and, for a move, no longer at the
// source.
func (r *TransferResult) Done() int {
	if r == nil {
		return 0
	}
	return r.Copied + r.AlreadyThere
}

// Complete reports whether everything the request covers was transferred.
func (r *TransferResult) Complete() bool {
	return r != nil && len(r.Failed) == 0 && len(r.Remaining) == 0
}

// DefaultTransferNodes is the largest number of files and folders one folder transfer covers.
const DefaultTransferNodes = 65536

// maxTransferDepth bounds the depth of a transferred tree.
const maxTransferDepth = 256

// Transfer runs transfers between top-level directories.
type Transfer struct {
	// Engine reads and writes the pools involved. It may be nil when neither side is a pool.
	Engine *Engine
	IO     TransferIO
	// Planner, when set, returns the write planner of a destination pool instead of
	// Engine.Planner. The WebDAV server places through its own in-process probe.
	Planner func(ctx context.Context, p *Pool) Planner
	// Hook, when set, is called at the TransferPoints of every file with the source path. A
	// non-nil error stops the run at once, exactly as a daemon that died there would. It exists
	// for crash tests.
	Hook func(point TransferPoint, path string) error
	// OnTransferred, when set, is called for every path that is now at the destination: a file
	// after its unit is complete (for a move: after the source was deleted) and a folder once it
	// exists there. The WebDAV server carries dead properties and locks along with it.
	OnTransferred func(from, to string, folder bool)
	// MaxNodes overrides DefaultTransferNodes.
	MaxNodes int
}

func (t *Transfer) transferred(from, to string, folder bool) {
	if t.OnTransferred != nil {
		t.OnTransferred(from, to, folder)
	}
}

func (t *Transfer) hook(point TransferPoint, path string) error {
	if t.Hook == nil {
		return nil
	}
	return t.Hook(point, path)
}

// errStopped wraps the error of a hook, so that the run stops without touching anything else.
// done says that the file the hook was called for had been transferred completely.
type errStopped struct {
	err  error
	done bool
}

func (e *errStopped) Error() string { return e.err.Error() }
func (e *errStopped) Unwrap() error { return e.err }

// LockPools takes the write mutexes of several directories in a fixed order (by id), so that two
// transfers between the same two directories in opposite directions cannot wait for each other.
// Empty and repeated ids are skipped. The returned function releases them all.
//
// A transfer takes the mutex of both of its directories, plain ones included. For a pool that is
// the mutex every write to it holds. For a plain directory nothing else takes it: it only orders
// transfers among themselves, which is what keeps two opposite moves of the same bytes between
// two plain directories from each finding "already there" and each deleting its source.
func LockPools(reg interface{ Lock(poolID string) func() }, poolIDs ...string) (unlock func()) {
	if lm, ok := reg.(interface{ LockMany(...string) func() }); ok {
		return lm.LockMany(poolIDs...)
	}
	ids := make([]string, 0, len(poolIDs))
	seen := map[string]bool{}
	for _, id := range poolIDs {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	unlocks := make([]func(), 0, len(ids))
	for _, id := range ids {
		unlocks = append(unlocks, reg.Lock(id))
	}
	return func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}
}

// ---------------- reading a side ----------------

func (t *Transfer) probe(ctx context.Context, side TransferSide, path string) (Facts, error) {
	ids := activeIDs(side.members())
	if len(ids) == 0 {
		return Facts{}, &PlaceError{Kind: ErrUnavailable, Path: path, Detail: "the pool has no active member"}
	}
	req := ProbeRequest{MemberIDs: ids, Args: PathProbeArgs(path)}
	if side.Pool != nil {
		return t.Engine.Probe(ctx, req)
	}
	facts, err := t.IO.Probe(ctx, req)
	if err != nil {
		return Facts{}, err
	}
	if f, ok := facts.For(side.DirID); ok && f.Proof() == ProofError && f.Error == "not_found" {
		return Facts{}, &PlaceError{Kind: ErrNotFound, Path: path, Detail: "directory not found"}
	}
	return facts, nil
}

// locate says what a side holds at path ("" = its root).
func (t *Transfer) locate(ctx context.Context, side TransferSide, path string) (Located, Facts, error) {
	if path != "" && !ValidPath(path) {
		return Located{}, Facts{}, invalidPath(path)
	}
	facts, err := t.probe(ctx, side, path)
	if err != nil {
		return Located{}, Facts{}, err
	}
	loc, err := Locate(path, side.members(), facts)
	if err != nil {
		return Located{}, Facts{}, err
	}
	return loc, facts, nil
}

// list returns the children of a folder of a side.
func (t *Transfer) list(ctx context.Context, side TransferSide, folder string) (Listing, error) {
	if side.Pool != nil {
		return t.Engine.List(ctx, side.Pool.Members, folder)
	}
	lf, err := t.IO.ListFacts(ctx, []string{side.DirID}, folder)
	if err != nil {
		return Listing{}, err
	}
	return MergeListing(folder, side.members(), lf)
}

func fileAtAncestor(members []Member, facts Facts) (Member, bool) {
	for _, m := range ActiveMembers(members) {
		if f, ok := facts.For(m.DirID); ok && f.FileAtAncestor {
			return m, true
		}
	}
	return Member{}, false
}

func sameContent(a, b FileMeta) bool {
	return a.SHA256 != "" && a.SHA256 == b.SHA256 && a.Size == b.Size
}

// ---------------- checks before anything is written ----------------

func (t *Transfer) validate(req TransferRequest) error {
	if t.IO == nil {
		return errors.New("transfer: no storage operations")
	}
	for _, side := range []TransferSide{req.Src, req.Dst} {
		switch {
		case side.Pool != nil && t.Engine == nil:
			return errors.New("transfer: a shared directory needs the pool engine")
		case side.Pool != nil && side.Pool.State != StateLive:
			return &PlaceError{Kind: ErrNotFound, Detail: "directory not found"}
		case side.Pool == nil && !ValidID(side.DirID):
			return &PlaceError{Kind: ErrInvalidArgument, Detail: "invalid directory id"}
		}
	}
	if req.Src.ID() == req.Dst.ID() {
		return &PlaceError{Kind: ErrInvalidArgument, Path: req.To,
			Detail: "source and destination are the same directory; use the move of that directory"}
	}
	if !ValidPath(req.From) {
		return invalidPath(req.From)
	}
	if !ValidPath(req.To) {
		return invalidPath(req.To)
	}
	return nil
}

func unavailable(path string, m Member, detail string) *PlaceError {
	return &PlaceError{Kind: ErrUnavailable, Path: path, Seq: m.Seq, DirID: m.DirID, Detail: detail}
}

// plainReady checks a plain directory before it is read (and, with write, written): its proof
// must be certain, and the core's preflight must pass when the surface offers it. A pool needs
// neither: its members are judged path by path.
func (t *Transfer) plainReady(ctx context.Context, side TransferSide, path string, write bool) error {
	if side.Pool != nil {
		return nil
	}
	loc, _, err := t.locate(ctx, side, "")
	if err != nil {
		return err
	}
	if len(loc.Unavailable) > 0 {
		return &PlaceError{Kind: ErrUnavailable, Path: path, Detail: "the directory cannot be proven now (a store is not available)"}
	}
	if wc, ok := t.IO.(WritableChecker); ok && write {
		if err := wc.CheckWritable(ctx, side.DirID); err != nil {
			return err
		}
	}
	return nil
}

// destParent checks that the parent folder of the destination exists: ErrNotFound with
// ClashParentMissing when it does not, ErrConflict when a file is in the way above it.
func (t *Transfer) destParent(ctx context.Context, side TransferSide, to string) error {
	parent, _ := SplitPath(to)
	if parent == "" {
		return nil
	}
	loc, facts, err := t.locate(ctx, side, parent)
	if err != nil {
		return err
	}
	switch loc.Kind {
	case KindFolder:
		return nil
	case KindFile:
		return &PlaceError{Kind: ErrConflict, Path: to, Seq: loc.Member.Seq, DirID: loc.Member.DirID,
			Clash: ClashFileAtAncestor, Detail: "a parent of the destination is a file"}
	}
	if m, ok := fileAtAncestor(side.members(), facts); ok {
		return &PlaceError{Kind: ErrConflict, Path: to, Seq: m.Seq, DirID: m.DirID,
			Clash: ClashFileAtAncestor, Detail: "a parent of the destination is a file"}
	}
	return &PlaceError{Kind: ErrNotFound, Path: to, Clash: ClashParentMissing, Detail: "parent folder does not exist"}
}

// ---------------- one file ----------------

// fileJob is one source file and where it goes.
type fileJob struct {
	from, to string
	srcDir   string // the core directory that holds the source: a member or the plain directory
	meta     FileMeta
}

func (t *Transfer) planner(ctx context.Context, p *Pool) Planner {
	if t.Planner != nil {
		return t.Planner(ctx, p)
	}
	return t.Engine.Planner(ctx, p)
}

// target chooses the core directory that takes a new or replaced file at the destination.
func (t *Transfer) target(ctx context.Context, dst TransferSide, to string, size int64, existing bool) (dirID string, createOnly bool, err error) {
	if dst.Pool == nil {
		return dst.DirID, !existing, nil
	}
	pl := t.planner(ctx, dst.Pool)
	place, err := pl.Upload(to, size)
	if err != nil {
		return "", false, err
	}
	if place.Existing() {
		return place.Member.DirID, false, nil
	}
	parent, err := pl.UploadParent(to, place)
	if err != nil {
		return "", false, err
	}
	if !parent.InPool {
		return "", false, &PlaceError{Kind: ErrNotFound, Path: to, Clash: ClashParentMissing, Detail: "parent folder does not exist"}
	}
	if parent.NeedsCreate() {
		// The folder lives on other members only; the core wants it in the directory that takes
		// an absent-only create (folders merge across members).
		if err := t.IO.CreateFolder(ctx, place.Member.DirID, parent.Path); err != nil {
			return "", false, err
		}
	}
	return place.Member.DirID, true, nil
}

// sourceStill checks, right before a source file is deleted, that it is still the file that was
// copied and that its holder can take the commit.
func (t *Transfer) sourceStill(ctx context.Context, req TransferRequest, job fileJob) error {
	loc, facts, err := t.locate(ctx, req.Src, job.from)
	if err != nil {
		return err
	}
	if loc.Kind != KindFile || loc.Member.DirID != job.srcDir || loc.File == nil ||
		!sameContent(*loc.File, job.meta) || loc.File.Generation != job.meta.Generation {
		return &PlaceError{Kind: ErrConflict, Path: job.from,
			Detail: "the source changed while it was transferred; it was left as it is"}
	}
	f, _ := facts.For(job.srcDir)
	if req.Src.Pool != nil && !f.Usable() || req.Src.Pool == nil && !f.CanServe() {
		return unavailable(job.from, loc.Member, "the source is on a store that is not available for writing")
	}
	return nil
}

// transferFile runs the unit of one file: copy, verify, delete. The caller has checked that the
// source can be read. It is detached from the request: a client that goes away does not leave a
// unit half-tried.
func (t *Transfer) transferFile(ctx context.Context, req TransferRequest, job fileJob, res *TransferResult) (destExisted bool, err error) {
	ctx = context.WithoutCancel(ctx)

	// What is at the destination?
	dloc, dfacts, err := t.locate(ctx, req.Dst, job.to)
	if err != nil {
		return false, err
	}
	if m, ok := fileAtAncestor(req.Dst.members(), dfacts); ok {
		return false, &PlaceError{Kind: ErrConflict, Path: job.to, Seq: m.Seq, DirID: m.DirID,
			Clash: ClashFileAtAncestor, Detail: "a parent of the destination is a file"}
	}
	var dstDir string
	already := false
	switch dloc.Kind {
	case KindFolder:
		return true, &PlaceError{Kind: ErrIsFolder, Path: job.to, Seq: dloc.Member.Seq, DirID: dloc.Member.DirID,
			Clash: ClashFolderAtPath, Detail: "a folder exists at the destination; a file never replaces a folder"}
	case KindFile:
		destExisted = true
		if !dloc.Available {
			return true, unavailable(job.to, dloc.Member, "the destination exists on a store that is not available")
		}
		switch {
		case sameContent(*dloc.File, job.meta):
			already, dstDir = true, dloc.Member.DirID
		case !req.Overwrite:
			return true, &PlaceError{Kind: ErrExists, Path: job.to, Seq: dloc.Member.Seq, DirID: dloc.Member.DirID,
				Clash: ClashFileAtPath, Detail: "a file with other content exists at the destination"}
		}
	}

	// 1. Copy, unless the destination already holds these bytes.
	if already {
		res.AlreadyThere++
	} else {
		var createOnly bool
		if dstDir, createOnly, err = t.target(ctx, req.Dst, job.to, job.meta.Size, destExisted); err != nil {
			return destExisted, err
		}
		if TestFault("promote_copy") {
			return destExisted, errors.New("injected copy failure (OKDISK_POOL_TEST_FAULT)")
		}
		got, err := t.IO.CopyFile(ctx, FileRef{DirID: job.srcDir, Path: job.from}, FileRef{DirID: dstDir, Path: job.to}, job.meta, createOnly)
		if err != nil {
			return destExisted, err
		}
		if !sameContent(got, job.meta) {
			return destExisted, &PlaceError{Kind: ErrVerify, Path: job.to,
				Detail: "the destination did not store the bytes of the source; the source was left as it is"}
		}
		res.Copied++
		res.Bytes += job.meta.Size
	}
	TestHold(string(TransferAfterCopy), job.from, 0)
	if err := t.hook(TransferAfterCopy, job.from); err != nil {
		return destExisted, &errStopped{err: err}
	}
	if !req.Move {
		t.transferred(job.from, job.to, false)
		return destExisted, nil
	}

	// 2. Verify: read the destination back in full.
	if TestFault("promote_verify") {
		return destExisted, &PlaceError{Kind: ErrVerify, Path: job.to,
			Detail: "injected verification failure (OKDISK_POOL_TEST_FAULT)"}
	}
	got, err := t.IO.VerifyFile(ctx, FileRef{DirID: dstDir, Path: job.to})
	if err != nil {
		return destExisted, err
	}
	if !sameContent(got, job.meta) {
		return destExisted, &PlaceError{Kind: ErrVerify, Path: job.to,
			Detail: "the destination does not read back as the source; the source was left as it is"}
	}
	if err := t.hook(TransferAfterVerify, job.from); err != nil {
		return destExisted, &errStopped{err: err}
	}

	// 3. Delete the source, if it is still the file that was copied.
	if err := t.sourceStill(ctx, req, job); err != nil {
		return destExisted, err
	}
	if TestFault("promote_delete") {
		return destExisted, errors.New("injected delete failure (OKDISK_POOL_TEST_FAULT)")
	}
	if _, err := t.IO.DeleteFile(ctx, job.srcDir, job.from); err != nil {
		return destExisted, err
	}
	res.Deleted++
	t.transferred(job.from, job.to, false)
	if err := t.hook(TransferAfterDelete, job.from); err != nil {
		return destExisted, &errStopped{err: err, done: true}
	}
	return destExisted, nil
}

// ---------------- Run ----------------

// Run transfers the file or folder at req.From of req.Src to req.To of req.Dst.
//
// The caller holds the mutex of every pool involved (LockPools) and has read each Pool from the
// registry under it. Only live pools take part: a pool that is deleted, being purged or under
// review is ErrNotFound, as on every other route. A live pool with a member still in the bin (a
// restore has not reached it) is read-only and incomplete: it is no destination and no source
// of a move (ErrUnavailable from WriteGate) and no source of a folder copy (ErrUnavailable: the
// part on that member cannot be seen); a file on a member that is there is copied like it is
// read.
//
// A file is refused, with nothing changed, when its source cannot be read now (ErrUnavailable;
// for a move also when its holder cannot take the delete), when the destination's parent folder
// does not exist (ErrNotFound with ClashParentMissing) or lies below a file (ErrConflict), when
// a folder is at the destination (ErrIsFolder) or a file with other content and no Overwrite
// (ErrExists). When an error comes back after the copy (the verification failed, the delete
// failed, a hook stopped the run), both copies exist and the result says so (Deleted is 0).
//
// A folder is refused up front, with nothing changed, when any member holding part of it cannot
// be read (for a move: cannot take a commit, or still owes one to the journal), when a file is
// at the destination (ErrNotDirectory), and when a member holding part of a destination folder
// that is merged into is not available. Then its files are transferred one by one, parents
// first. A file that is refused for what is at its destination (ErrExists, ErrIsFolder,
// ErrNotDirectory, ErrConflict, ErrTooLarge) is skipped and the others go on; any other failure
// stops the run. The error returned is then the first failure, and the result lists what
// failed and what was not tried; everything else is at the destination. After a complete move
// the source folder itself is removed.
func (t *Transfer) Run(ctx context.Context, req TransferRequest) (*TransferResult, error) {
	if err := t.validate(req); err != nil {
		return nil, err
	}
	if req.Move && req.Src.Pool != nil {
		if err := t.Engine.WriteGate(ctx, req.Src.Pool); err != nil {
			return nil, err
		}
	}
	if req.Dst.Pool != nil {
		if err := t.Engine.WriteGate(ctx, req.Dst.Pool); err != nil {
			return nil, err
		}
	}
	src, srcFacts, err := t.locate(ctx, req.Src, req.From)
	if err != nil {
		return nil, err
	}
	switch src.Kind {
	case KindFile:
		return t.runFile(ctx, req, src, srcFacts)
	case KindFolder:
		return t.runFolder(ctx, req, src, srcFacts)
	}
	return nil, &PlaceError{Kind: ErrNotFound, Path: req.From, Detail: "the source does not exist"}
}

func (t *Transfer) runFile(ctx context.Context, req TransferRequest, src Located, srcFacts Facts) (*TransferResult, error) {
	if !src.Available {
		return nil, unavailable(req.From, src.Member, "the file is on a store that is not available now")
	}
	if f, _ := srcFacts.For(src.Member.DirID); req.Move && req.Src.Pool != nil && !f.Usable() {
		return nil, unavailable(req.From, src.Member, "the file is on a store that is not available for writing")
	}
	if err := t.plainReady(ctx, req.Src, req.From, req.Move); err != nil {
		return nil, err
	}
	if err := t.plainReady(ctx, req.Dst, req.To, true); err != nil {
		return nil, err
	}
	if err := t.destParent(ctx, req.Dst, req.To); err != nil {
		return nil, err
	}
	res := &TransferResult{Kind: KindFile, Files: 1}
	job := fileJob{from: req.From, to: req.To, srcDir: src.Member.DirID, meta: *src.File}
	var err error
	res.DestExisted, err = t.transferFile(ctx, req, job, res)
	if err != nil {
		if !stoppedDone(err) {
			res.Failed = []TransferFailure{{Path: job.from, To: job.to, Err: unwrapStopped(err)}}
		}
		return res, unwrapStopped(err)
	}
	return res, nil
}

func unwrapStopped(err error) error {
	var st *errStopped
	if errors.As(err, &st) {
		return st.err
	}
	return err
}

// stoppedDone reports whether err is a hook's stop right after a file was transferred completely.
func stoppedDone(err error) bool {
	var st *errStopped
	return errors.As(err, &st) && st.done
}

// skippable reports whether a failure is about one path only, so that a folder transfer goes on
// with the others.
func skippable(err error) bool {
	var st *errStopped
	if errors.As(err, &st) {
		return false
	}
	return errors.Is(err, ErrExists) || errors.Is(err, ErrIsFolder) || errors.Is(err, ErrNotDirectory) ||
		errors.Is(err, ErrConflict) || errors.Is(err, ErrTooLarge)
}

// treeNode is one entry of a source tree, relative to the transferred folder.
type treeNode struct {
	rel    string // "" is the folder itself
	folder bool
	depth  int
	srcDir string
	meta   FileMeta
}

// walk lists the tree below root, parents before children. Any entry that cannot be read now is
// ErrUnavailable: a folder is transferred only when every disk holding part of it is there.
func (t *Transfer) walk(ctx context.Context, side TransferSide, root string, shallow bool) ([]treeNode, error) {
	limit := t.MaxNodes
	if limit <= 0 {
		limit = DefaultTransferNodes
	}
	nodes := []treeNode{{folder: true}}
	for i := 0; !shallow && i < len(nodes); i++ {
		cur := nodes[i]
		if !cur.folder {
			continue
		}
		if cur.depth >= maxTransferDepth {
			return nil, &PlaceError{Kind: ErrTooLarge, Path: root, Detail: "the folder is nested too deeply"}
		}
		folder := joinRel(root, cur.rel)
		listing, err := t.list(ctx, side, folder)
		if err != nil {
			return nil, err
		}
		if listing.Self.Kind != KindFolder {
			return nil, &PlaceError{Kind: ErrConflict, Path: folder, Detail: "the source changed while it was read"}
		}
		for _, e := range listing.Entries {
			if !e.Available {
				pe := &PlaceError{Kind: ErrUnavailable, Path: joinPath(folder, e.Name), DirID: e.DirID,
					Detail: "part of the folder is on a store that is not available; a folder is transferred only when every disk holding part of it is there"}
				return nil, pe
			}
			if len(nodes) >= limit {
				return nil, &PlaceError{Kind: ErrTooLarge, Path: root,
					Detail: fmt.Sprintf("the folder holds more than %d entries; transfer it in parts", limit)}
			}
			n := treeNode{rel: joinRel(cur.rel, e.Name), folder: e.Kind == KindFolder, depth: cur.depth + 1}
			if !n.folder {
				if e.File == nil {
					return nil, &PlaceError{Kind: ErrMemberFailed, Path: joinPath(folder, e.Name), Detail: "a file without its index row"}
				}
				n.srcDir, n.meta = e.DirID, *e.File
			}
			nodes = append(nodes, n)
		}
	}
	return nodes, nil
}

// joinRel joins a base path and a relative path, either of which may be "".
func joinRel(base, rel string) string {
	switch {
	case rel == "":
		return base
	case base == "":
		return rel
	}
	return base + "/" + rel
}

// ensureFolder makes sure a folder exists at path of the destination: one that is there is
// merged into, a file there is ErrNotDirectory.
func (t *Transfer) ensureFolder(ctx context.Context, dst TransferSide, path string, res *TransferResult) error {
	ctx = context.WithoutCancel(ctx)
	loc, facts, err := t.locate(ctx, dst, path)
	if err != nil {
		return err
	}
	switch loc.Kind {
	case KindFolder:
		return nil
	case KindFile:
		return &PlaceError{Kind: ErrNotDirectory, Path: path, Seq: loc.Member.Seq, DirID: loc.Member.DirID,
			Clash: ClashFileAtPath, Detail: "a file exists at the destination; a folder never replaces a file"}
	}
	if m, ok := fileAtAncestor(dst.members(), facts); ok {
		return &PlaceError{Kind: ErrConflict, Path: path, Seq: m.Seq, DirID: m.DirID,
			Clash: ClashFileAtAncestor, Detail: "a parent of the destination is a file"}
	}
	dirID := dst.DirID
	if dst.Pool != nil {
		place, err := t.planner(ctx, dst.Pool).NewFolder(path)
		if err != nil {
			return err
		}
		dirID = place.Member.DirID
	}
	if err := t.IO.CreateFolder(ctx, dirID, path); err != nil {
		return err
	}
	res.FoldersCreated++
	return nil
}

func (t *Transfer) runFolder(ctx context.Context, req TransferRequest, src Located, srcFacts Facts) (*TransferResult, error) {
	// The source: every member holding part of the folder must be there.
	if req.Src.Pool != nil {
		// A member a restore of the pool has not brought back from the bin yet is not served, so
		// nobody can say whether it holds part of the folder: a copy would be silently
		// incomplete. (A move was refused by WriteGate already; a single file that an available
		// member holds is copied like it is read.)
		if len(BinnedMembers(req.Src.Pool.Members)) > 0 {
			return nil, &PlaceError{Kind: ErrUnavailable, Path: req.From, Detail: restoringDetail}
		}
		var owing map[string]bool
		if req.Move && t.Engine.Journal != nil {
			owing = t.Engine.Journal.PendingMembers(req.Src.Pool.ID)
		}
		for _, m := range src.Holders {
			f, _ := srcFacts.For(m.DirID)
			switch {
			case !f.CanServe(), req.Move && !f.Usable():
				return nil, unavailable(req.From, m, "part of the folder is on a store that is not available; a folder is transferred only when every disk holding part of it is there")
			case owing[m.DirID]:
				return nil, unavailable(req.From, m, "an earlier operation is still pending on a disk that holds part of the folder")
			}
		}
	}
	if err := t.plainReady(ctx, req.Src, req.From, req.Move); err != nil {
		return nil, err
	}
	nodes, err := t.walk(ctx, req.Src, req.From, req.Shallow)
	if err != nil {
		return nil, err
	}

	// The destination.
	if err := t.plainReady(ctx, req.Dst, req.To, true); err != nil {
		return nil, err
	}
	dloc, dfacts, err := t.locate(ctx, req.Dst, req.To)
	if err != nil {
		return nil, err
	}
	if m, ok := fileAtAncestor(req.Dst.members(), dfacts); ok {
		return nil, &PlaceError{Kind: ErrConflict, Path: req.To, Seq: m.Seq, DirID: m.DirID,
			Clash: ClashFileAtAncestor, Detail: "a parent of the destination is a file"}
	}
	res := &TransferResult{Kind: KindFolder}
	switch dloc.Kind {
	case KindFile:
		return nil, &PlaceError{Kind: ErrNotDirectory, Path: req.To, Seq: dloc.Member.Seq, DirID: dloc.Member.DirID,
			Clash: ClashFileAtPath, Detail: "a file exists at the destination; a folder never replaces a file"}
	case KindFolder:
		res.DestExisted = true
		if req.Dst.Pool != nil {
			for _, m := range dloc.Holders {
				if f, _ := dfacts.For(m.DirID); !f.Usable() {
					return nil, unavailable(req.To, m, "part of the destination folder is on a store that is not available")
				}
			}
		}
	default:
		if err := t.destParent(ctx, req.Dst, req.To); err != nil {
			return nil, err
		}
	}
	for _, n := range nodes {
		if !n.folder {
			res.Files++
		}
	}

	// Transfer, parents first.
	var blocked []string // destination folders that could not be created
	var stop error
	for i, n := range nodes {
		from, to := joinRel(req.From, n.rel), joinRel(req.To, n.rel)
		if stop == nil && ctx.Err() != nil {
			stop = ctx.Err()
		}
		if stop != nil {
			if !n.folder {
				res.Remaining = append(res.Remaining, from)
			}
			continue
		}
		under := false
		for _, b := range blocked {
			if pathWithin(n.rel, b) {
				under = true
				break
			}
		}
		if under {
			if !n.folder {
				res.Failed = append(res.Failed, TransferFailure{Path: from, To: to, Err: &PlaceError{Kind: ErrNotDirectory, Path: to,
					Clash: ClashFileAtAncestor, Detail: "its folder could not be created at the destination"}})
			}
			continue
		}
		var err error
		if n.folder {
			if err = t.ensureFolder(ctx, req.Dst, to, res); err == nil {
				t.transferred(from, to, true)
			}
		} else {
			_, err = t.transferFile(ctx, req, fileJob{from: from, to: to, srcDir: n.srcDir, meta: n.meta}, res)
		}
		if err == nil {
			continue
		}
		if stoppedDone(err) {
			stop = unwrapStopped(err) // this file is done; the run stops after it
			continue
		}
		res.Failed = append(res.Failed, TransferFailure{Path: from, To: to, Err: unwrapStopped(err)})
		switch {
		case !skippable(err) || i == 0:
			stop = unwrapStopped(err)
		case n.folder:
			blocked = append(blocked, n.rel)
		}
	}
	if stop != nil {
		return res, stop
	}
	if len(res.Failed) > 0 {
		return res, res.Failed[0].Err
	}
	if req.Move {
		t.removeSourceFolder(ctx, req, nodes, res)
	}
	return res, nil
}

// removeSourceFolder removes the folder a complete move has emptied. Nothing that holds a file
// is removed, and a folder that cannot be removed is not an error of the transfer: every file is
// at the destination, and TransferResult.SourceLeft says why the emptied folder is still there.
//
// A pool: every member is looked through by itself once more, under the mutex, and only when
// none holds a file below the folder is it deleted, in one journalled operation. The members are
// asked one by one on purpose: the merged listing shows a path once, so a file that one member
// holds where another holds a folder (a broken invariant, `pool check` reports it) would not be
// seen there, and the folder delete would take it along.
//
// A plain directory, which has no such mutex against other writers, takes one `rmdir` per
// folder, children first, and keeps whatever somebody put there in the meantime.
func (t *Transfer) removeSourceFolder(ctx context.Context, req TransferRequest, nodes []treeNode, res *TransferResult) {
	ctx = context.WithoutCancel(ctx)
	if req.Src.Pool != nil {
		for _, m := range ActiveMembers(req.Src.Pool.Members) {
			left, err := t.fileBelow(ctx, m.DirID, req.From)
			if err != nil {
				res.SourceLeft = err
				return
			}
			if left != "" {
				res.SourceLeft = &PlaceError{Kind: ErrConflict, Path: left, Seq: m.Seq, DirID: m.DirID,
					Detail: "the source folder still holds a file that was not transferred; the folder was left"}
				return
			}
		}
		if _, err := t.Engine.DeleteFolder(ctx, req.Src.Pool, req.From); err != nil && !errors.Is(err, ErrNotFound) {
			res.SourceLeft = err
			return
		}
		res.SourceRemoved = true
		return
	}
	res.SourceRemoved = true
	for i := len(nodes) - 1; i >= 0; i-- {
		if !nodes[i].folder {
			continue
		}
		path := joinRel(req.From, nodes[i].rel)
		_, err := t.IO.RemoveEmptyFolder(ctx, req.Src.DirID, path)
		if err == nil {
			continue
		}
		// Not removed. Gone already is fine; a folder that is still there holds something new.
		if loc, _, lerr := t.locate(ctx, req.Src, path); lerr != nil || loc.Kind != KindNone {
			res.SourceRemoved = false
			if res.SourceLeft == nil {
				res.SourceLeft = &PlaceError{Kind: ErrNotEmpty, Path: path,
					Detail: "the source folder was not removed (" + err.Error() + ")"}
			}
		}
	}
}

// fileBelow returns the path of a live file that one member directory holds at or below root, ""
// when it holds none. It reads that member alone. What a pending delete of the journal hides on
// it does not count: that is going away anyway, and the member may even be away.
func (t *Transfer) fileBelow(ctx context.Context, dirID, root string) (string, error) {
	single := []Member{{DirID: dirID, State: MemberActive}}
	queue := []string{root}
	for i := 0; i < len(queue); i++ {
		lf, err := t.IO.ListFacts(ctx, []string{dirID}, queue[i])
		if err != nil {
			return "", err
		}
		t.Engine.Hides().FilterListFacts(queue[i], &lf)
		if len(lf.Members) == 1 && lf.Members[0].Held {
			continue
		}
		listing, err := MergeListing(queue[i], single, lf)
		if err != nil {
			return "", err
		}
		switch listing.Self.Kind {
		case KindNone:
			// Also for a member that is away: its index rows say that it holds nothing here,
			// and they are what every other decision about an absent member rests on.
			continue
		case KindFile:
			return queue[i], nil
		}
		if len(listing.Self.Unavailable) > 0 {
			return "", &PlaceError{Kind: ErrUnavailable, Path: queue[i], DirID: dirID, Detail: "a member holding part of the folder is not available"}
		}
		for _, e := range listing.Entries {
			path := joinPath(queue[i], e.Name)
			if e.Kind == KindFile {
				return path, nil
			}
			if len(queue) >= DefaultTransferNodes {
				return "", &PlaceError{Kind: ErrTooLarge, Path: root, Detail: "the folder holds too many entries to be checked"}
			}
			queue = append(queue, path)
		}
	}
	return "", nil
}
