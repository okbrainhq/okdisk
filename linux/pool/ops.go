package pool

import (
	"context"
	"encoding/json"
	"errors"
)

// ErrNotFound is what a MemberOps implementation returns (wrapped or not) when the core answers
// `not_found`. Journal replay treats it as "this step was already applied" (§3.3).
var ErrNotFound = errors.New("not found")

// ProbeRequest asks for the placement facts of one path on a set of members (§3.5).
type ProbeRequest struct {
	MemberIDs []string // directory ids of the members to probe
	Args      ProbeArgs
}

// Entry is one child in a merged folder listing (§3.5, §3.6 "List").
type Entry struct {
	Name string   `json:"name"`
	Kind PathKind `json:"kind"` // file or folder
	// DirID is the member that holds the file. For a folder it is the lowest-seq member holding
	// part of it; Members lists all of them.
	DirID   string   `json:"dir_id"`
	Members []string `json:"members,omitempty"`
	// Available is false for a file on a member whose proof is uncertain: it is listed from the
	// index, and a read answers 503 with Retry-After. A folder is available when at least one
	// of the members holding part of it is proven.
	Available bool      `json:"available"`
	File      *FileMeta `json:"file,omitempty"`
	// Folder is set for a folder that is explicit on at least one member (the lowest seq wins).
	Folder *FolderMeta `json:"folder,omitempty"`
	// Attrs is the optional per-path attribute object exactly as the core's browse emits it
	// ({"mode":…, "mtime":{"seconds":…, "nanoseconds":…}, …}), passed through untouched.
	Attrs json.RawMessage `json:"attrs,omitempty"`
}

// Listing is the union of one folder across the members of a pool (MergeListing).
type Listing struct {
	// Self is what the pool holds at the listed path. Entries are only filled in when it is a
	// folder.
	Self    Located `json:"self"`
	Entries []Entry `json:"entries"`
	// Degraded is true when at least one member was unavailable.
	Degraded           bool     `json:"degraded"`
	UnavailableMembers []string `json:"unavailable_members,omitempty"`
	// MemberStores maps the directory id of every participating member to the store it is on,
	// as far as the listing reported it. Surfaces use it to say which disk is away.
	MemberStores map[string]string `json:"member_stores,omitempty"`
}

// MemberOps is everything the pool layer needs from the storage core, expressed per member
// directory. The two surfaces implement it: the WebDAV server through the in-process bridge
// (linux/dav/core_bridge.c) and the user/admin API through the same bridge plus okdiskctl. The
// pool layer resolves a logical operation to members ("resolve, then delegate") and calls these.
//
// Uploads and reads are not part of the interface: after placement a surface calls its existing
// upload or read handler with the member's directory id, so idempotency keys, offset patches,
// attributes and range reads are reused unchanged. A copy is a read plus an upload through
// placement.
//
// Error contract. A core `not_found` must satisfy errors.Is(err, ErrNotFound) and an offline or
// uncertain member errors.Is(err, ErrUnavailable); other errors are passed through. No method
// retries or falls back to another member.
//
// Probe and ListFacts answer raw: what the catalog holds. Surfaces do not call them directly but
// go through the Engine, which applies the hide filters of pending journal steps (§3.3).
//
// The member commits of whole-folder operations (DeleteFolder, RenameFolder, RemoveEmptyFolder)
// and of a move over another member's file are only ever called by the Engine, with the journal
// entry written first.
type MemberOps interface {
	// Probe returns the facts of §3.5 for every requested member in one catalog open, with the
	// capacity fields (store_id, online, writable, available_bytes) filled in.
	Probe(ctx context.Context, req ProbeRequest) (Facts, error)

	// ListFacts returns, in one catalog open, every requested member's immediate children of
	// folder ("" = pool root) together with the probe facts about folder itself. The result is
	// raw: the pool layer applies the hide filters of the journal and merges it (Engine.List).
	ListFacts(ctx context.Context, memberIDs []string, folder string) (ListFacts, error)

	// DeleteFile moves one file into the member's bin (`delete DIR PATH`) and returns the bin
	// item id.
	DeleteFile(ctx context.Context, dirID, path string) (trashID string, err error)

	// MoveFile renames a file inside one member (`move DIR PATH NEWPATH`); no bytes are copied.
	// The core replaces a file at the destination on the same member. A destination that lives
	// on another member is the pool layer's job: it journals, bins that file, then moves.
	MoveFile(ctx context.Context, dirID, from, to string) error

	// CreateFolder creates an explicit folder (`folder-create DIR PATH`).
	CreateFolder(ctx context.Context, dirID, path string) error

	// RemoveEmptyFolder removes a folder that has no live children on this member
	// (`rmdir DIR PATH`). Emptiness across members is checked by the pool layer first.
	RemoveEmptyFolder(ctx context.Context, dirID, path string) (trashID string, err error)

	// DeleteFolder bins the member's part of a folder as one item (`folder-delete DIR PATH`).
	DeleteFolder(ctx context.Context, dirID, path string) (trashID string, err error)

	// RenameFolder renames the member's part of a folder (`folder-rename DIR PATH NEWPATH`).
	RenameFolder(ctx context.Context, dirID, from, to string) error

	// CreateMember creates an R=1 directory pinned to one store (`mkdir NAME 1 STORE_ID`, §3.1)
	// and returns its directory id. name comes from MemberDirName.
	CreateMember(ctx context.Context, name, storeID string) (dirID string, err error)

	// RenameMember refreshes the pool name embedded in a member directory name
	// (`dir-rename DIR NAME`).
	RenameMember(ctx context.Context, dirID, name string) error

	// DeleteMember bins a whole member directory (`dir-delete DIR`) and returns the bin item id.
	DeleteMember(ctx context.Context, dirID string) (trashID string, err error)

	// RestoreTrash restores a bin item to its original place (`trash-restore ID`): a member
	// directory binned by a pool delete, or a file or folder item.
	RestoreTrash(ctx context.Context, trashID string) error

	// PurgeTrash permanently removes a bin item (`trash-purge ID`).
	PurgeTrash(ctx context.Context, trashID string) error

	// Catalog returns the directories of the catalog as `status` reports them: live, in the bin
	// and permanently deleted. The whole-pool operations decide on it (is a member live, in the
	// bin or gone), because a probe cannot see a directory that is not live.
	Catalog(ctx context.Context) (Catalog, error)
}
