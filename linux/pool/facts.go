package pool

import (
	"encoding/json"
	"fmt"
)

// PathKind is what a member holds at a path.
type PathKind string

const (
	KindNone   PathKind = "none"
	KindFile   PathKind = "file"
	KindFolder PathKind = "folder" // explicit or implied
)

// FileMeta is the index row of a live file. The field names are those the WebDAV bridge already
// emits for an entry (emit_entry_json in linux/dav/core_bridge.c).
type FileMeta struct {
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256"`
	Generation int64  `json:"generation"`
	HasMtime   bool   `json:"has_mtime"`
	MtimeSec   int64  `json:"mtime_sec"`
}

// FolderMeta describes a folder on one member. Only an explicit folder (one with a catalog row)
// has a generation and, possibly, a modification time; an implied folder exists just because
// something lives below it.
type FolderMeta struct {
	Explicit   bool  `json:"explicit"`
	Generation int64 `json:"generation"`
	HasMtime   bool  `json:"has_mtime"`
	MtimeSec   int64 `json:"mtime_sec"`
}

// MemberFacts is what one probe (§3.5) knows about one member. The JSON tags are the contract
// for okd_dav_pool_probe, whose output is decoded straight into this type:
//
//	{"members": [{
//	  "dir_id": "<32 hex>",
//	  "proven": true, "unavailable": false, "error": "",
//	  "kind_at_path": "file",
//	  "file": {"size": 1, "sha256": "...", "generation": 7, "has_mtime": true, "mtime_sec": 1765324800},
//	  "folder": {"explicit": true, "generation": 4, "has_mtime": false, "mtime_sec": -1},
//	  "file_at_ancestor": false,
//	  "stem_files": 2, "group_files": 40, "explicit_group_folder": false,
//	  "store_id": "<32 hex>", "online": true, "writable": true, "available_bytes": 123456789
//	}]}
//
// Exactly one of proven / unavailable / error describes the proof:
//
//   - proven: proof_dir(PROOF_READ) succeeded with the index verified and the head proven;
//   - unavailable: the proof was uncertain (store offline). The path facts are then read from the
//     index unproven. They are used only to refuse writes and to list entries as unavailable;
//   - error: the proof failed hard, or the member directory is not a live directory of the
//     catalog; the value is the core error code ("conflict", "corrupt", "not_found") and
//     error_message its text. No path facts are trusted and every operation fails closed.
//
// "file" is present when kind_at_path is "file" and "folder" when it is "folder". A probe that
// was not asked for stem or group facts (ProbeArgs.HasStem / HasGroup false) reports them as 0
// and false.
//
// store_id, online, writable and available_bytes are not catalog facts. They describe the
// member's store (the same values `insights` reports as stores[].online / writable /
// available_bytes). The in-process bridge fills them in from the catalog open it already has;
// an implementation that cannot do that joins them in with SetStore.
type MemberFacts struct {
	DirID string `json:"dir_id"`

	Proven      bool   `json:"proven"`
	Unavailable bool   `json:"unavailable"`
	Error       string `json:"error,omitempty"`
	// ErrorMessage is the core's text for Error. It is for logs and error bodies only.
	ErrorMessage string `json:"error_message,omitempty"`

	// KindAtPath is what the member holds at the probed path. File is set when it is a file.
	KindAtPath PathKind  `json:"kind_at_path"`
	File       *FileMeta `json:"file,omitempty"`
	// Folder is set when KindAtPath is a folder.
	Folder *FolderMeta `json:"folder,omitempty"`
	// FileAtAncestor: a proper prefix of the probed path is a live file on this member.
	FileAtAncestor bool `json:"file_at_ancestor"`
	// StemFiles: live files in the same folder with the same stem (StemScan), not counting the
	// probed path itself.
	StemFiles int64 `json:"stem_files"`
	// GroupFiles: live files under the group folder (GroupBounds). The bridge may cap the count
	// (for example at 1000), because only the largest holder matters.
	GroupFiles int64 `json:"group_files"`
	// ExplicitGroupFolder: the group folder is an explicit folder on this member.
	ExplicitGroupFolder bool `json:"explicit_group_folder"`

	StoreID        string `json:"store_id,omitempty"`
	Online         bool   `json:"online"`
	Writable       bool   `json:"writable"`
	AvailableBytes int64  `json:"available_bytes"`

	// Held is set by a hide filter (Hides.FilterFacts), never by the bridge: a pending journal
	// step is about to remove what this member holds at or above the probed path, and the path
	// facts above were blanked for that reason. Nothing new may be placed on the member at this
	// path until the step is done, or the replay of the step would remove it too.
	Held bool `json:"-"`
	// NoNew is set by the hide filters too (Hides.FilterFacts): the member is being drained, so
	// nothing new is placed on it (placement steps 3 to 5 skip it). What it already holds is
	// still served and changed in place until the drain has moved it.
	NoNew bool `json:"-"`
}

// ProofState is the outcome of a member's read proof.
type ProofState int

const (
	// ProofError: the proof failed hard, or the facts are inconsistent. Fail closed.
	ProofError ProofState = iota
	// ProofProven: index verified and head proven.
	ProofProven
	// ProofUnavailable: uncertain proof (store offline); path facts are unproven index rows.
	ProofUnavailable
)

func (s ProofState) String() string {
	switch s {
	case ProofProven:
		return "proven"
	case ProofUnavailable:
		return "unavailable"
	}
	return "error"
}

// Proof classifies the member. Facts that are neither proven, unavailable nor an error, or that
// claim to be both proven and unavailable, count as an error so that nothing is decided on them.
func (f MemberFacts) Proof() ProofState {
	switch {
	case f.Error != "":
		return ProofError
	case f.Proven && !f.Unavailable:
		return ProofProven
	case f.Unavailable && !f.Proven:
		return ProofUnavailable
	}
	return ProofError
}

// Usable reports whether new data can be written to the member now: proven, its store is online
// and writable, and no pending journal step holds the probed path on it (Held). Members that are
// not usable are skipped in placement steps 3 to 5.
func (f MemberFacts) Usable() bool {
	return f.Proof() == ProofProven && f.Online && f.Writable && !f.Held
}

// CanServe reports whether bytes may be read from the member: only from a proven one (§3.5).
func (f MemberFacts) CanServe() bool { return f.Proof() == ProofProven }

// HasRoom is the room rule of §3.4: available_bytes - reserve_bytes >= size.
func (f MemberFacts) HasRoom(size, reserveBytes int64) bool {
	avail := f.AvailableBytes
	if avail < 0 {
		avail = 0
	}
	if reserveBytes < 0 {
		reserveBytes = 0
	}
	return size >= 0 && avail-reserveBytes >= size
}

// Facts is the result of one probe: one entry per member.
type Facts struct {
	Members []MemberFacts `json:"members"`
}

// DecodeFacts decodes the JSON of the pool probe and checks its shape: well-formed dir_ids, no
// member twice, a known kind_at_path (absent counts as "none"), non-negative counts.
func DecodeFacts(data []byte) (Facts, error) {
	var f Facts
	if err := json.Unmarshal(data, &f); err != nil {
		return Facts{}, fmt.Errorf("pool probe: %w", err)
	}
	seen := make(map[string]bool, len(f.Members))
	for i := range f.Members {
		m := &f.Members[i]
		if !ValidID(m.DirID) {
			return Facts{}, fmt.Errorf("pool probe: members[%d]: malformed dir_id", i)
		}
		if seen[m.DirID] {
			return Facts{}, fmt.Errorf("pool probe: members[%d]: dir_id %s appears twice", i, m.DirID)
		}
		seen[m.DirID] = true
		switch m.KindAtPath {
		case "":
			m.KindAtPath = KindNone
		case KindNone, KindFile, KindFolder:
		default:
			return Facts{}, fmt.Errorf("pool probe: members[%d]: unknown kind_at_path %q", i, m.KindAtPath)
		}
		if m.StemFiles < 0 || m.GroupFiles < 0 {
			return Facts{}, fmt.Errorf("pool probe: members[%d]: negative file count", i)
		}
	}
	return f, nil
}

// For returns the facts of one member.
func (f Facts) For(dirID string) (MemberFacts, bool) {
	for _, m := range f.Members {
		if m.DirID == dirID {
			return m, true
		}
	}
	return MemberFacts{}, false
}

// SetStore joins the capacity facts of a member's store into its entry and reports whether the
// member was found.
func (f *Facts) SetStore(dirID, storeID string, online, writable bool, availableBytes int64) bool {
	for i := range f.Members {
		if f.Members[i].DirID == dirID {
			m := &f.Members[i]
			m.StoreID, m.Online, m.Writable, m.AvailableBytes = storeID, online, writable, availableBytes
			return true
		}
	}
	return false
}
