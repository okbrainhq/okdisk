package pool

// The write side of a pool for single-path operations (plan §3.6, Phase 2): upload, overwrite,
// delete, file rename, copy, folder creation and attribute changes.
//
// Both surfaces follow the same two rules.
//
//  1. Resolve, then delegate. The functions here only decide which member directory takes an
//     operation. The surface then runs its ordinary plain-directory code with that member's
//     directory id, so upload options, verification and error texts are the core's own.
//  2. One path, one member. Every decision starts from one probe of all members and applies
//     steps 1 and 2 of §3.4: a path that is live on a member is changed there and nowhere else
//     (ErrUnavailable when that member cannot take a write), and a write that would make a path
//     a file on one member and a folder on another is refused (ErrConflict).
//
// A decision is only valid while nothing else writes to the pool: the caller holds the pool's
// mutex (Locks) from the probe to the end of the commit.

// FileTarget is a live file and the member that holds it, resolved for a change in place.
type FileTarget struct {
	Member Member
	File   FileMeta

	facts   MemberFacts
	reserve int64
}

// CheckRoom reports ErrNoSpace when the member has no room for a new version of the file of
// size bytes (§3.4 "has room"). A patch or a resize writes a whole new object on the member that
// holds the file; it is never written elsewhere.
func (t FileTarget) CheckRoom(path string, size int64) error {
	if t.facts.HasRoom(size, t.reserve) {
		return nil
	}
	return &PlaceError{Kind: ErrNoSpace, Path: path, Seq: t.Member.Seq, DirID: t.Member.DirID,
		Detail: "the member holding the file has no room for the new version"}
}

// ResolveFile finds the live file at path for an operation that changes it in place: delete,
// attributes, an offset write, a resize, or the source of a move. facts must come from one probe
// of path (any ProbeArgs for that path will do).
//
// Errors: ErrNotFound when no member holds anything at the path, ErrIsFolder when it is a
// folder, ErrUnavailable when the member holding the file cannot take a write now (the file is
// never touched elsewhere), ErrMemberFailed when a member's facts cannot be trusted. If the path
// is live on several members (a broken invariant) the lowest seq is used, as for reads.
func ResolveFile(s Settings, path string, members []Member, facts Facts) (FileTarget, error) {
	loc, err := Locate(path, members, facts)
	if err != nil {
		return FileTarget{}, err
	}
	switch loc.Kind {
	case KindNone:
		return FileTarget{}, &PlaceError{Kind: ErrNotFound, Path: path, Detail: "file not found"}
	case KindFolder:
		return FileTarget{}, &PlaceError{Kind: ErrIsFolder, Path: path, Seq: loc.Member.Seq, DirID: loc.Member.DirID,
			Detail: "the path is a folder", Clash: ClashFolderAtPath}
	}
	f, _ := facts.For(loc.Member.DirID)
	if !f.Usable() {
		return FileTarget{}, &PlaceError{Kind: ErrUnavailable, Path: path, Seq: loc.Member.Seq, DirID: loc.Member.DirID,
			Detail: "the file lives on a member that is not available for writing"}
	}
	return FileTarget{Member: loc.Member, File: *loc.File, facts: f, reserve: s.ReserveBytes}, nil
}

// ResolveFolder finds the member that takes a change of a folder's own attributes: the
// lowest-seq member that holds the folder explicitly (the row a listing shows), or, when the
// folder is only implied everywhere, the lowest-seq member holding part of it. facts must come
// from one probe of path.
//
// Errors: ErrNotFound when the path is not a folder, ErrUnavailable when the chosen member
// cannot take a write now.
func ResolveFolder(path string, members []Member, facts Facts) (Member, error) {
	loc, err := Locate(path, members, facts)
	if err != nil {
		return Member{}, err
	}
	if loc.Kind != KindFolder || path == "" {
		return Member{}, &PlaceError{Kind: ErrNotFound, Path: path, Detail: "folder not found"}
	}
	target := loc.Member
	for _, m := range loc.Holders {
		if f, ok := facts.For(m.DirID); ok && f.Folder != nil && f.Folder.Explicit {
			target = m
			break
		}
	}
	if f, _ := facts.For(target.DirID); !f.Usable() {
		return Member{}, &PlaceError{Kind: ErrUnavailable, Path: path, Seq: target.Seq, DirID: target.DirID,
			Detail: "the folder's attributes live on a member that is not available for writing"}
	}
	return target, nil
}

// MovePlan is the decision about a rename or move inside a pool.
type MovePlan struct {
	// Folder: the source is a folder. Nothing else is decided here: a folder spans members and
	// is moved through the journal (Engine.MoveFolder). Member is then the lowest-seq holder.
	Folder bool
	// Member holds the source file. The move is one `move` commit inside it; no bytes are
	// copied and the file is not migrated to match its new folder (§3.4).
	Member Member
	Source FileMeta
	// DestExists: a live file is at the destination on Member; the core replaces it.
	DestExists bool
	// Replace, when set, is another member that holds a live file at the destination. The move
	// then takes two commits on two disks: bin that file there, then move here. The surface runs
	// it through the journal (Engine.MoveFileOver), never directly.
	Replace *Member
}

// PlanMove decides a file rename or move from one path to another. src and dst must come from
// one probe of from and one of to.
//
// The source must exist (ErrNotFound). A folder source is reported as MovePlan.Folder without
// looking at the destination. A file source must be on a member that can take a write
// (ErrUnavailable). The destination is then checked on every member, including unavailable ones:
//
//   - a parent of it is a file somewhere: ErrConflict;
//   - a folder is there: ErrExists without overwrite, else ErrIsFolder (a file never replaces a
//     folder);
//   - a file is there: ErrExists without overwrite. With overwrite it is replaced: in the same
//     commit when it lives on the source's member, else through the journal (MovePlan.Replace).
//     ErrUnavailable if the member holding it cannot take a write.
func PlanMove(from, to string, members []Member, src, dst Facts, overwrite bool) (MovePlan, error) {
	loc, err := Locate(from, members, src)
	if err != nil {
		return MovePlan{}, err
	}
	switch loc.Kind {
	case KindNone:
		return MovePlan{}, &PlaceError{Kind: ErrNotFound, Path: from, Detail: "file not found"}
	case KindFolder:
		return MovePlan{Folder: true, Member: loc.Member}, nil
	}
	if f, _ := src.For(loc.Member.DirID); !f.Usable() {
		return MovePlan{}, &PlaceError{Kind: ErrUnavailable, Path: from, Seq: loc.Member.Seq, DirID: loc.Member.DirID,
			Detail: "the file lives on a member that is not available for writing"}
	}
	if !ValidPath(to) {
		return MovePlan{}, &PlaceError{Kind: ErrInvalidArgument, Path: to, Detail: "invalid path"}
	}
	cands, err := participants(to, members, dst)
	if err != nil {
		return MovePlan{}, err
	}
	for _, c := range cands {
		if c.f.FileAtAncestor {
			return MovePlan{}, clashError(ErrConflict, ClashFileAtAncestor, to, c, "a parent of the destination is a file")
		}
	}
	for _, c := range cands {
		if c.f.KindAtPath != KindFolder {
			continue
		}
		if !overwrite {
			return MovePlan{}, clashError(ErrExists, ClashFolderAtPath, to, c, "a folder exists at the destination")
		}
		return MovePlan{}, clashError(ErrIsFolder, ClashFolderAtPath, to, c, "a file cannot replace a folder")
	}
	plan := MovePlan{Member: loc.Member, Source: *loc.File}
	for _, c := range cands {
		if c.f.KindAtPath != KindFile {
			continue
		}
		if !overwrite {
			return MovePlan{}, clashError(ErrExists, ClashFileAtPath, to, c, "a file exists at the destination")
		}
		if c.m.DirID == loc.Member.DirID {
			plan.DestExists = true
			continue
		}
		if !c.f.Usable() {
			return MovePlan{}, clashError(ErrUnavailable, ClashFileAtPath, to, c,
				"the destination exists on a member that is not available for writing")
		}
		if plan.Replace == nil {
			m := c.m
			plan.Replace = &m
		}
	}
	return plan, nil
}

// ParentState says where the parent folder of a path exists. The core requires the parent of an
// absent-only create and of a move destination to exist in the directory that takes the commit
// (tree_require_parent in linux/core/tree.c). In a pool the parent may live on other members
// only, so the surface creates it on the chosen member first (one explicit folder; folders merge
// across members).
type ParentState struct {
	// Path is the parent folder, "" when the path is directly in the pool root.
	Path string
	// InPool: some member holds the parent as a folder (explicit or implied). The pool root
	// always exists.
	InPool bool
	// OnMember: the member the state was asked for holds it.
	OnMember bool
}

// NeedsCreate reports whether the parent must be created on the member before a core command
// that requires it there.
func (p ParentState) NeedsCreate() bool { return p.InPool && !p.OnMember }

// ParentOf evaluates the parent folder of path for member. facts must come from one probe of
// the parent path (PathProbeArgs); they are not looked at for a path in the pool root.
func ParentOf(path string, member Member, members []Member, facts Facts) (ParentState, error) {
	parent, _ := SplitPath(path)
	if parent == "" {
		return ParentState{InPool: true, OnMember: true}, nil
	}
	cands, err := participants(parent, members, facts)
	if err != nil {
		return ParentState{}, err
	}
	st := ParentState{Path: parent}
	for _, c := range cands {
		if c.f.KindAtPath != KindFolder {
			continue
		}
		st.InPool = true
		if c.m.DirID == member.DirID {
			st.OnMember = true
		}
	}
	return st, nil
}

// Planner makes the write decisions for one pool with a probe function of the surface. It holds
// no state: every method probes afresh, so its answers are only as old as the call. Hold the
// pool's mutex (Locks) from the call to the end of the commit it justifies.
type Planner struct {
	Pool *Pool
	// Probe runs one probe (§3.5) and returns the facts with the store fields filled in
	// (MemberOps.Probe without the context).
	Probe func(ProbeRequest) (Facts, error)
}

func (pl Planner) probe(args ProbeArgs) (Facts, error) {
	active := ActiveMembers(pl.Pool.Members)
	if len(active) == 0 {
		return Facts{}, &PlaceError{Kind: ErrUnavailable, Path: args.RelPath, Detail: "the pool has no active member"}
	}
	ids := make([]string, len(active))
	for i, m := range active {
		ids[i] = m.DirID
	}
	return pl.Probe(ProbeRequest{MemberIDs: ids, Args: args})
}

func invalidPath(path string) error {
	return &PlaceError{Kind: ErrInvalidArgument, Path: path, Detail: "invalid path"}
}

// Locate resolves what the pool holds at path ("" = the pool root).
func (pl Planner) Locate(path string) (Located, error) {
	if path != "" && !ValidPath(path) {
		return Located{}, invalidPath(path)
	}
	facts, err := pl.probe(PathProbeArgs(path))
	if err != nil {
		return Located{}, err
	}
	return Locate(path, pl.Pool.Members, facts)
}

// Upload chooses the member for a file of size bytes at path: the member that already holds the
// path (overwrite in place), or a placement by stem, folder group and free space (Place).
func (pl Planner) Upload(path string, size int64) (Placement, error) {
	if !ValidPath(path) {
		return Placement{}, invalidPath(path)
	}
	facts, err := pl.probe(FileProbeArgs(pl.Pool.Settings, path))
	if err != nil {
		return Placement{}, err
	}
	return Place(pl.Pool.Settings, path, size, pl.Pool.Members, facts)
}

// NewFolder chooses the member for a new explicit folder at path (PlaceFolder). ErrExists when
// any member, available or not, already has a file or folder there.
func (pl Planner) NewFolder(path string) (Placement, error) {
	if !ValidPath(path) {
		return Placement{}, invalidPath(path)
	}
	facts, err := pl.probe(FolderProbeArgs(pl.Pool.Settings, path))
	if err != nil {
		return Placement{}, err
	}
	return PlaceFolder(pl.Pool.Settings, path, pl.Pool.Members, facts)
}

// File resolves the live file at path for a change in place (ResolveFile).
func (pl Planner) File(path string) (FileTarget, error) {
	if !ValidPath(path) {
		return FileTarget{}, invalidPath(path)
	}
	facts, err := pl.probe(PathProbeArgs(path))
	if err != nil {
		return FileTarget{}, err
	}
	return ResolveFile(pl.Pool.Settings, path, pl.Pool.Members, facts)
}

// Folder resolves the member that takes a change of a folder's own attributes (ResolveFolder).
func (pl Planner) Folder(path string) (Member, error) {
	if !ValidPath(path) {
		return Member{}, invalidPath(path)
	}
	facts, err := pl.probe(PathProbeArgs(path))
	if err != nil {
		return Member{}, err
	}
	return ResolveFolder(path, pl.Pool.Members, facts)
}

// Move decides a file rename or move (PlanMove).
func (pl Planner) Move(from, to string, overwrite bool) (MovePlan, error) {
	if !ValidPath(from) {
		return MovePlan{}, invalidPath(from)
	}
	if !ValidPath(to) {
		return MovePlan{}, invalidPath(to)
	}
	src, err := pl.probe(PathProbeArgs(from))
	if err != nil {
		return MovePlan{}, err
	}
	dst, err := pl.probe(PathProbeArgs(to))
	if err != nil {
		return MovePlan{}, err
	}
	return PlanMove(from, to, pl.Pool.Members, src, dst, overwrite)
}

// UploadParent evaluates the parent folder of a placed upload. When the placement probe already
// showed the parent on the chosen member (Placement.ParentOnMember) it answers without another
// probe; that is the usual case, an upload into a folder the member already holds files of.
func (pl Planner) UploadParent(path string, place Placement) (ParentState, error) {
	if place.ParentOnMember {
		parent, _ := SplitPath(path)
		return ParentState{Path: parent, InPool: true, OnMember: true}, nil
	}
	return pl.Parent(path, place.Member)
}

// Parent evaluates the parent folder of path for member (ParentOf). It probes only when the
// path has a parent.
func (pl Planner) Parent(path string, member Member) (ParentState, error) {
	parent, _ := SplitPath(path)
	if parent == "" {
		return ParentState{InPool: true, OnMember: true}, nil
	}
	facts, err := pl.probe(PathProbeArgs(parent))
	if err != nil {
		return ParentState{}, err
	}
	return ParentOf(path, member, pl.Pool.Members, facts)
}
