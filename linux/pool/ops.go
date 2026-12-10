package pool

import (
	"context"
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
	// index, and a read answers 503 with Retry-After.
	Available bool      `json:"available"`
	File      *FileMeta `json:"file,omitempty"`
}

// Listing is the union of one folder across the members of a pool.
type Listing struct {
	Entries []Entry `json:"entries"`
	// Degraded is true when at least one member was unavailable.
	Degraded           bool     `json:"degraded"`
	UnavailableMembers []string `json:"unavailable_members,omitempty"`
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
// This is the Phase 1 shape, derived from §3.6 and §3.7. Later phases may extend it.
type MemberOps interface {
	// Probe returns the facts of §3.5 for every requested member in one catalog open, with the
	// capacity fields (store_id, online, writable, available_bytes) filled in.
	Probe(ctx context.Context, req ProbeRequest) (Facts, error)

	// List returns the merged children of folder ("" = pool root) across the members, each
	// child tagged with its member and availability.
	List(ctx context.Context, memberIDs []string, folder string) (Listing, error)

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
}
