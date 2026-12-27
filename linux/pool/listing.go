package pool

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Child is one immediate child of a folder on one member, as the listing half of the bridge
// reports it (okd_dav_pool_list).
type Child struct {
	Name   string          `json:"name"`
	Kind   PathKind        `json:"kind"` // file or folder
	File   *FileMeta       `json:"file,omitempty"`
	Folder *FolderMeta     `json:"folder,omitempty"`
	Attrs  json.RawMessage `json:"attrs,omitempty"`
}

// MemberListing is one member's part of a folder listing: the same proof and path facts a probe
// gives for the folder path, plus the member's immediate children of that folder. Children of
// an unavailable member are read from the index unproven; a member with a hard error has none.
//
// The JSON is the contract for okd_dav_pool_list:
//
//	{"members": [{
//	  "dir_id": "<32 hex>", "proven": true, "unavailable": false, "error": "",
//	  "kind_at_path": "folder", "folder": {...}, "store_id": "<32 hex>", "online": true, ...
//	  "children": [
//	    {"name": "IMG_1.CR3", "kind": "file",
//	     "file": {"size": 1, "sha256": "...", "generation": 7, "has_mtime": true, "mtime_sec": 1},
//	     "attrs": {"mtime": {"seconds": 1, "nanoseconds": 0}}},
//	    {"name": "shoot-a", "kind": "folder", "folder": {"explicit": false, ...}}]
//	}]}
type MemberListing struct {
	MemberFacts
	Children []Child `json:"children"`
}

// ListFacts is the raw result of one listing call: one entry per member.
type ListFacts struct {
	Members []MemberListing `json:"members"`
}

// Facts returns the probe view of the listing (the facts about the listed path itself).
func (lf ListFacts) Facts() Facts {
	f := Facts{Members: make([]MemberFacts, len(lf.Members))}
	for i, m := range lf.Members {
		f.Members[i] = m.MemberFacts
	}
	return f
}

// DecodeListFacts decodes the JSON of the pool listing and checks its shape like DecodeFacts
// does; child names must be one path segment and a file child must carry its index row.
func DecodeListFacts(data []byte) (ListFacts, error) {
	var lf ListFacts
	if err := json.Unmarshal(data, &lf); err != nil {
		return ListFacts{}, fmt.Errorf("pool listing: %w", err)
	}
	seen := make(map[string]bool, len(lf.Members))
	for i := range lf.Members {
		m := &lf.Members[i]
		if !ValidID(m.DirID) {
			return ListFacts{}, fmt.Errorf("pool listing: members[%d]: malformed dir_id", i)
		}
		if seen[m.DirID] {
			return ListFacts{}, fmt.Errorf("pool listing: members[%d]: dir_id %s appears twice", i, m.DirID)
		}
		seen[m.DirID] = true
		switch m.KindAtPath {
		case "":
			m.KindAtPath = KindNone
		case KindNone, KindFile, KindFolder:
		default:
			return ListFacts{}, fmt.Errorf("pool listing: members[%d]: unknown kind_at_path %q", i, m.KindAtPath)
		}
		for j, ch := range m.Children {
			if ch.Name == "" || ch.Name == "." || ch.Name == ".." || len(ch.Name) > MaxSegmentBytes || strings.ContainsAny(ch.Name, "/\\") {
				return ListFacts{}, fmt.Errorf("pool listing: members[%d].children[%d]: invalid name", i, j)
			}
			switch ch.Kind {
			case KindFile:
				if ch.File == nil || ch.File.Size < 0 {
					return ListFacts{}, fmt.Errorf("pool listing: members[%d].children[%d]: a file without its index row", i, j)
				}
			case KindFolder:
			default:
				return ListFacts{}, fmt.Errorf("pool listing: members[%d].children[%d]: unknown kind %q", i, j, ch.Kind)
			}
		}
	}
	return lf, nil
}

// MergeListing builds the union listing of one folder ("" = pool root) from the per-member
// listings (§3.6 "List"). It is a pure function.
//
// Rules:
//
//   - The listed path is resolved with Locate. If it is not a folder, Listing.Self says what it
//     is and there are no entries.
//   - Folders merge: a folder name held by several members is one entry, tagged with all of
//     them.
//   - A file is tagged with its member. A file on an unavailable member is listed with
//     Available false (name, size and mtime come from the index).
//   - If two members disagree about a name (file on both, or file on one and folder on the
//     other), the one-path-one-member rule is broken and the lowest seq wins, exactly as Locate
//     decides for a read of that path.
//   - A member with a hard proof error makes the whole listing fail (ErrMemberFailed).
//
// Entries are ordered like the core's browse: folders first, then by name, byte for byte.
func MergeListing(folder string, members []Member, lf ListFacts) (Listing, error) {
	self, err := Locate(folder, members, lf.Facts())
	if err != nil {
		return Listing{}, err
	}
	out := Listing{Self: self, Entries: []Entry{}, Degraded: self.Degraded()}
	for _, m := range self.Unavailable {
		out.UnavailableMembers = append(out.UnavailableMembers, m.DirID)
	}
	byDir := make(map[string]*MemberListing, len(lf.Members))
	for i := range lf.Members {
		byDir[lf.Members[i].DirID] = &lf.Members[i]
	}
	for _, m := range ActiveMembers(members) {
		if ml := byDir[m.DirID]; ml != nil && ml.StoreID != "" {
			if out.MemberStores == nil {
				out.MemberStores = make(map[string]string)
			}
			out.MemberStores[m.DirID] = ml.StoreID
		}
	}
	if self.Kind != KindFolder {
		return out, nil
	}
	index := make(map[string]int)
	for _, m := range ActiveMembers(members) {
		ml := byDir[m.DirID]
		if ml == nil {
			continue // Locate already refused a member without facts
		}
		proven := ml.CanServe()
		for _, ch := range ml.Children {
			i, seen := index[ch.Name]
			if !seen {
				e := Entry{Name: ch.Name, Kind: ch.Kind, DirID: m.DirID, Available: proven}
				if ch.Kind == KindFile {
					meta := *ch.File
					e.File = &meta
					e.Attrs = ch.Attrs
				} else {
					e.Members = []string{m.DirID}
					if ch.Folder != nil && ch.Folder.Explicit {
						meta := *ch.Folder
						e.Folder = &meta
						e.Attrs = ch.Attrs
					}
				}
				index[ch.Name] = len(out.Entries)
				out.Entries = append(out.Entries, e)
				continue
			}
			e := &out.Entries[i]
			if e.Kind != KindFolder || ch.Kind != KindFolder {
				continue // duplicate file or file/folder clash: the lowest seq already won
			}
			if e.Members[len(e.Members)-1] != m.DirID {
				e.Members = append(e.Members, m.DirID)
			}
			e.Available = e.Available || proven
			if e.Folder == nil && ch.Folder != nil && ch.Folder.Explicit {
				meta := *ch.Folder
				e.Folder = &meta
				e.Attrs = ch.Attrs
			}
		}
	}
	sort.SliceStable(out.Entries, func(a, b int) bool {
		ea, eb := out.Entries[a], out.Entries[b]
		if (ea.Kind == KindFolder) != (eb.Kind == KindFolder) {
			return ea.Kind == KindFolder
		}
		return ea.Name < eb.Name
	})
	return out, nil
}
