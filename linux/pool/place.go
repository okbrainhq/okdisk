package pool

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
)

// Typed placement errors. Every error Place and PlaceFolder return is a *PlaceError that matches
// exactly one of these with errors.Is. ErrorStatus maps them to HTTP.
var (
	// ErrUnavailable: the member that must take the write cannot take it now, or no member is
	// online and writable. 503 with Retry-After.
	ErrUnavailable = errors.New("pool member unavailable")
	// ErrConflict: the write would make a path both a file and a folder (FORMAT.md §4b). 409.
	ErrConflict = errors.New("path conflict")
	// ErrNoSpace: no member that may take the write has room for it. 507.
	ErrNoSpace = errors.New("no member has room")
	// ErrExists: PlaceFolder only; a file or folder is already at the path. The core's `exists`
	// (409 on the API; WebDAV answers MKCOL on an existing resource with 405).
	ErrExists = errors.New("path exists")
	// ErrMemberFailed: a member's proof failed hard or its facts are missing, so the
	// one-path-one-member rule cannot be checked. The write is refused (fail closed). 500.
	ErrMemberFailed = errors.New("pool member failed its proof")
	// ErrInvalidArgument: bad path, size, settings or member list. 400.
	ErrInvalidArgument = errors.New("invalid argument")
	// ErrIsFolder: an operation on a file found a folder at the path (the core's
	// `is_directory`). 409.
	ErrIsFolder = errors.New("path is a folder")
	// ErrNotEmpty: a folder that must be empty is not (the core's `not_empty`). 409.
	ErrNotEmpty = errors.New("folder is not empty")
	// ErrNotDirectory: an operation on a folder found a file at the path or at the place a folder
	// would take (the core's `not_directory`). 409.
	ErrNotDirectory = errors.New("path is a file, not a folder")
	// ErrVerify: a transfer between directories (promote.go) could not confirm that the
	// destination holds the bytes of the source. Nothing is deleted at the source. 500.
	ErrVerify = errors.New("verification failed")
	// ErrTooLarge: a transfer between directories is over a limit of the surface (file size,
	// number of entries). 413.
	ErrTooLarge = errors.New("too large")
)

// Clash says what is in the way when an error is about something that already exists.
type Clash string

const (
	ClashNone           Clash = ""
	ClashFolderAtPath   Clash = "folder_at_path"   // a member has a folder at the path
	ClashFileAtPath     Clash = "file_at_path"     // a member has a live file at the path
	ClashFileAtAncestor Clash = "file_at_ancestor" // a parent of the path is a live file on a member
	// ClashParentMissing marks the ErrNotFound of a move whose destination has no parent folder
	// in the pool (the core's "parent folder does not exist"). WebDAV answers it with 409.
	ClashParentMissing Clash = "parent_missing"
)

// RetryAfterSeconds is the Retry-After value for ErrUnavailable, the same value the daemon
// sends for a core 503 (linux/server/cli.go).
const RetryAfterSeconds = 30

// PlaceError is the error type of Place and PlaceFolder.
type PlaceError struct {
	Kind   error  // one of the Err* values above
	Path   string // logical path inside the pool
	Seq    int    // member the error is about, 0 if none
	DirID  string // that member's directory id, "" if none
	Detail string
	// Clash says what is at the path, or above it, when the error is about something that is
	// already there: always for ErrConflict, ErrExists and ErrIsFolder, and ClashFileAtPath for
	// the ErrUnavailable and ErrNoSpace of a path that is live on a member (DirID names it; the
	// file may be written nowhere else). A surface uses it to answer the way it answers the
	// same situation in a plain directory.
	Clash Clash
}

func (e *PlaceError) Error() string {
	msg := e.Kind.Error()
	if e.Detail != "" {
		msg += ": " + e.Detail
	}
	if e.Seq != 0 {
		msg += fmt.Sprintf(" (member %d)", e.Seq)
	}
	return msg
}

func (e *PlaceError) Unwrap() error { return e.Kind }

// Code is the stable error code for API bodies, using the core's codes where one exists.
func (e *PlaceError) Code() string {
	switch e.Kind {
	case ErrUnavailable:
		return "replica_unavailable"
	case ErrConflict:
		return "conflict"
	case ErrNoSpace:
		return "no_space"
	case ErrExists:
		return "exists"
	case ErrInvalidArgument:
		return "invalid_argument"
	case ErrNotFound:
		return "not_found"
	case ErrIsFolder:
		return "is_directory"
	case ErrNotEmpty:
		return "not_empty"
	case ErrNotDirectory:
		return "not_directory"
	case ErrVerify:
		return "verification_failed"
	case ErrTooLarge:
		return "too_large"
	}
	return "member_error"
}

// ErrorStatus maps a placement error to its HTTP status and, for 503, the Retry-After seconds
// (0 = send no Retry-After). ok is false when err is not one of this package's typed errors.
func ErrorStatus(err error) (status, retryAfter int, ok bool) {
	switch {
	case errors.Is(err, ErrUnavailable):
		return 503, RetryAfterSeconds, true
	case errors.Is(err, ErrConflict), errors.Is(err, ErrExists), errors.Is(err, ErrIsFolder),
		errors.Is(err, ErrNotEmpty), errors.Is(err, ErrNotDirectory):
		return 409, 0, true
	case errors.Is(err, ErrNoSpace):
		return 507, 0, true
	case errors.Is(err, ErrInvalidArgument):
		return 400, 0, true
	case errors.Is(err, ErrMemberFailed), errors.Is(err, ErrVerify):
		return 500, 0, true
	case errors.Is(err, ErrTooLarge):
		return 413, 0, true
	case errors.Is(err, ErrNotFound):
		return 404, 0, true
	case errors.Is(err, ErrInsufficientStores):
		return 503, RetryAfterSeconds, true
	case errors.Is(err, ErrNameClash), errors.Is(err, ErrPoolState):
		return 409, 0, true
	case errors.Is(err, ErrInvalidName):
		return 400, 0, true
	}
	return 0, 0, false
}

// Reason says which step of §3.4 chose the member.
type Reason string

const (
	ReasonExisting    Reason = "existing"     // step 1: the path is live there, overwrite in place
	ReasonStem        Reason = "stem"         // step 3: a file with the same stem is there
	ReasonGroup       Reason = "group"        // step 4: most live files under the group folder
	ReasonGroupFolder Reason = "group_folder" // step 4: holds the explicit group folder
	ReasonSpread      Reason = "spread"       // step 5: one of the members with the most room
)

// SpreadSlackPercent is how far below the member with the most available bytes another member
// may be and still count as having the same room in step 5 of Place. Members within it share the
// new files about evenly; a member further below receives none until the others come down to it.
const SpreadSlackPercent = 10

// Placement is the result of Place and PlaceFolder.
type Placement struct {
	Member Member
	Reason Reason
	// Spilled is true when a member that step 3 or 4 preferred was passed over only because it
	// lacks room (§3.4 step 6).
	Spilled bool
	// File is the index row of the live file at the path when Reason is ReasonExisting.
	File *FileMeta
	// ParentOnMember is true when the facts of the placement probe already show that the parent
	// folder of the path exists on Member: the path is live there, or the parent is the
	// placement group and Member holds files under it or its explicit row. It saves the probe
	// of the parent folder (Planner.UploadParent) for the common upload into a folder the
	// member already holds. False means "not known", not "absent".
	ParentOnMember bool
}

// Existing reports whether the path is already a live file on the chosen member, so that the
// write replaces it in place.
func (p Placement) Existing() bool { return p.Reason == ReasonExisting }

// candidate is one participating member with its facts.
type candidate struct {
	m Member
	f MemberFacts
}

// Place chooses the member that receives a file of size bytes at path (§3.4). It is a pure
// function of its arguments. facts must come from one probe made with FileProbeArgs(s, path).
//
// Steps, first match wins:
//
//  1. Existing path. The path is a live file on a member: that member (overwrite in place).
//     If it cannot take a write now: ErrUnavailable. If it lacks room: ErrNoSpace. The file is
//     never written elsewhere. Should the path be live on several members (broken invariant),
//     the lowest seq is used, like reads do.
//  2. Conflict check. A member has a folder at the path or a file at an ancestor: ErrConflict.
//  3. Filename stem. Among usable members with room, the one holding the most live files with
//     the same stem in the same folder.
//  4. Folder group, only when the pool's group_depth is above 0. Among usable members with room,
//     the one with the most live files under the group folder; if none holds files there, one
//     that holds the explicit group folder. With group_depth 0 (the default) the files of a
//     folder are not kept together: they spread over the members by step 5.
//  5. Spread. Among usable members with room, those within SpreadSlackPercent of the most
//     available bytes, and of those the one a hash of the file's folder and stem picks. Files
//     spread about evenly over members with about the same room, and the files of one stem pick
//     the same member even before step 3 can see the first of them.
//  6. Spill. A preferred member without room is passed over (Placement.Spilled). No usable
//     member has room: ErrNoSpace. No member is usable at all: ErrUnavailable.
//
// "Usable" is MemberFacts.Usable (proven, online, writable); "has room" is MemberFacts.HasRoom
// with the pool's reserve. Members that are not usable are skipped in steps 3 to 5, but their
// unproven index rows still count in steps 1 and 2. Every tie of steps 1 to 4 is broken by the
// lower seq.
//
// Only members that are active and not in the bin take part. If one of them has no facts or a
// hard proof error, the result is ErrMemberFailed: the invariant cannot be checked.
func Place(s Settings, path string, size int64, members []Member, facts Facts) (Placement, error) {
	return placeIn(s, path, size, members, facts, GroupFolder(path, s.GroupDepth), s.GroupDepth > 0)
}

// placeIn is Place with the folder group named by the caller: the group the facts were counted
// under (GroupFolder(path), or the override of PlaceInGroup). byGroup says whether step 4 runs;
// without it the group facts only serve ParentOnMember.
func placeIn(s Settings, path string, size int64, members []Member, facts Facts, group string, byGroup bool) (Placement, error) {
	if size < 0 {
		return Placement{}, &PlaceError{Kind: ErrInvalidArgument, Path: path, Detail: "negative size"}
	}
	cands, err := candidates(s, path, members, facts)
	if err != nil {
		return Placement{}, err
	}

	// Step 1: existing path.
	for _, c := range cands {
		if c.f.KindAtPath != KindFile {
			continue
		}
		if !c.f.Usable() {
			return Placement{}, clashError(ErrUnavailable, ClashFileAtPath, path, c, "the file lives on a member that is not available for writing")
		}
		if !c.f.HasRoom(size, s.ReserveBytes) {
			return Placement{}, clashError(ErrNoSpace, ClashFileAtPath, path, c, "the member holding the file has no room for the new version")
		}
		pl := Placement{Member: c.m, Reason: ReasonExisting, ParentOnMember: true}
		if c.f.File != nil {
			meta := *c.f.File
			pl.File = &meta
		}
		return pl, nil
	}

	// Step 2: conflict check, on every member including unavailable ones.
	for _, c := range cands {
		if c.f.KindAtPath == KindFolder {
			return Placement{}, clashError(ErrConflict, ClashFolderAtPath, path, c, "a folder exists at the path")
		}
		if c.f.FileAtAncestor {
			return Placement{}, clashError(ErrConflict, ClashFileAtAncestor, path, c, "a parent of the path is a file")
		}
	}

	// Steps 3 to 6.
	pl, err := choose(s, path, size, cands, true, byGroup, StemBounds(path).Point)
	if err != nil {
		return Placement{}, err
	}
	// The group facts were counted under the group folder. When that is the parent folder
	// itself, files or an explicit row there prove that the parent exists on the member.
	parent, _ := SplitPath(path)
	if parent == "" {
		pl.ParentOnMember = true
	} else if group == parent {
		if f, ok := facts.For(pl.Member.DirID); ok && (f.GroupFiles > 0 || f.ExplicitGroupFolder) {
			pl.ParentOnMember = true
		}
	}
	return pl, nil
}

// PlaceFolder chooses the member that receives a new explicit folder at path (MKCOL of an empty
// folder, §3.4). facts must come from one probe made with FolderProbeArgs(s, path).
//
// A file or folder already at the path on any member is ErrExists and a file at an ancestor is
// ErrConflict, as for the core's folder-create. Otherwise the member is chosen by steps 4 to 5
// of Place with a size of 0: with group_depth above 0, most live files under the folder's group
// (FolderGroup), then a holder of the explicit group folder; else a member picked by spread
// from those with the most room.
func PlaceFolder(s Settings, path string, members []Member, facts Facts) (Placement, error) {
	cands, err := candidates(s, path, members, facts)
	if err != nil {
		return Placement{}, err
	}
	for _, c := range cands {
		if c.f.KindAtPath == KindFile || c.f.KindAtPath == KindFolder {
			clash := ClashFileAtPath
			if c.f.KindAtPath == KindFolder {
				clash = ClashFolderAtPath
			}
			return Placement{}, clashError(ErrExists, clash, path, c, "a "+string(c.f.KindAtPath)+" exists at the path")
		}
	}
	for _, c := range cands {
		if c.f.FileAtAncestor {
			return Placement{}, clashError(ErrConflict, ClashFileAtAncestor, path, c, "a parent of the path is a file")
		}
	}
	return choose(s, path, 0, cands, false, s.GroupDepth > 0, path)
}

// candidates validates the arguments and pairs every participating member with its facts, in
// seq order.
func candidates(s Settings, path string, members []Member, facts Facts) ([]candidate, error) {
	if err := s.Validate(); err != nil {
		return nil, &PlaceError{Kind: ErrInvalidArgument, Path: path, Detail: err.Error()}
	}
	if !ValidPath(path) {
		return nil, &PlaceError{Kind: ErrInvalidArgument, Path: path, Detail: "invalid path"}
	}
	seqs := make(map[int]bool, len(members))
	dirs := make(map[string]bool, len(members))
	var cands []candidate
	for _, m := range sortedBySeq(members) {
		if seqs[m.Seq] || dirs[m.DirID] {
			return nil, &PlaceError{Kind: ErrInvalidArgument, Path: path, Seq: m.Seq, DirID: m.DirID, Detail: "duplicate member"}
		}
		seqs[m.Seq], dirs[m.DirID] = true, true
		if m.State != MemberActive || m.TrashID != "" {
			continue
		}
		c := candidate{m: m}
		f, ok := facts.For(m.DirID)
		if !ok {
			return nil, memberError(ErrMemberFailed, path, c, "the probe returned no facts for the member")
		}
		c.f = f
		if f.Proof() == ProofError {
			detail := f.Error
			if detail == "" {
				detail = "inconsistent proof flags"
			}
			return nil, memberError(ErrMemberFailed, path, c, detail)
		}
		cands = append(cands, c)
	}
	if len(cands) == 0 {
		return nil, &PlaceError{Kind: ErrUnavailable, Path: path, Detail: "the pool has no active member"}
	}
	return cands, nil
}

// choose runs steps 3 (only with useStem), 4 (only with byGroup), 5 and 6 over candidates in seq
// order. key is what step 5 hashes: the file's folder and stem, or the new folder's path.
func choose(s Settings, path string, size int64, cands []candidate, useStem, byGroup bool, key string) (Placement, error) {
	var usable, roomy []candidate
	for _, c := range cands {
		if !c.f.Usable() || c.f.NoNew {
			continue // not available, or being drained: nothing new goes there
		}
		usable = append(usable, c)
		if c.f.HasRoom(size, s.ReserveBytes) {
			roomy = append(roomy, c)
		}
	}
	if len(usable) == 0 {
		return Placement{}, &PlaceError{Kind: ErrUnavailable, Path: path, Detail: "no member is online and writable"}
	}
	if len(roomy) == 0 {
		return Placement{}, &PlaceError{Kind: ErrNoSpace, Path: path, Detail: "no member has room"}
	}
	got, reason := prefer(roomy, useStem, byGroup, key)
	// Only a member that step 3 or 4 preferred can be spilled from. Step 5 picks among the
	// members with room anyway.
	ideal, idealReason := prefer(usable, useStem, byGroup, key)
	spilled := idealReason != ReasonSpread && ideal.m.Seq != got.m.Seq
	return Placement{Member: got.m, Reason: reason, Spilled: spilled}, nil
}

// prefer applies the preference order of steps 3 to 5 to a non-empty list in seq order. In steps
// 3 and 4 only a strictly better member replaces the current best, so the lower seq wins every
// tie.
func prefer(list []candidate, useStem, byGroup bool, key string) (candidate, Reason) {
	if useStem {
		if c, ok := most(list, func(f MemberFacts) int64 { return f.StemFiles }); ok {
			return c, ReasonStem
		}
	}
	if byGroup {
		if c, ok := most(list, func(f MemberFacts) int64 { return f.GroupFiles }); ok {
			return c, ReasonGroup
		}
		for _, c := range list {
			if c.f.ExplicitGroupFolder {
				return c, ReasonGroupFolder
			}
		}
	}
	return spread(list, key), ReasonSpread
}

// spread is step 5: among the members within SpreadSlackPercent of the most available bytes, the
// one with the highest hash of key and its dir id (rendezvous hashing). The pick is a pure
// function of key and the members, so the files of one stem land together even when they are
// placed at the same time, and a member joining or leaving the set moves only the keys it wins
// or held.
func spread(list []candidate, key string) candidate {
	avail := func(c candidate) int64 { return max(c.f.AvailableBytes, 0) }
	top := int64(0)
	for _, c := range list {
		top = max(top, avail(c))
	}
	floor := top - top/100*SpreadSlackPercent
	var best candidate
	var bestScore uint64
	found := false
	for _, c := range list {
		if avail(c) < floor {
			continue
		}
		if score := spreadScore(key, c.m.DirID); !found || score > bestScore {
			best, bestScore, found = c, score, true
		}
	}
	return best
}

func spreadScore(key, dirID string) uint64 {
	sum := sha256.Sum256([]byte(key + "\x00" + dirID))
	return binary.BigEndian.Uint64(sum[:8])
}

// most returns the first member with the largest positive count.
func most(list []candidate, count func(MemberFacts) int64) (candidate, bool) {
	var best candidate
	found := false
	for _, c := range list {
		if n := count(c.f); n > 0 && (!found || n > count(best.f)) {
			best, found = c, true
		}
	}
	return best, found
}

func memberError(kind error, path string, c candidate, detail string) *PlaceError {
	return &PlaceError{Kind: kind, Path: path, Seq: c.m.Seq, DirID: c.m.DirID, Detail: detail}
}

func clashError(kind error, clash Clash, path string, c candidate, detail string) *PlaceError {
	e := memberError(kind, path, c, detail)
	e.Clash = clash
	return e
}

// sortedBySeq returns a copy of members ordered by seq.
func sortedBySeq(members []Member) []Member {
	out := append([]Member(nil), members...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out
}
