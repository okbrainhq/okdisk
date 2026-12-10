package pool

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// Bin groups (plan §3.7 "Bin"): <service-dir>/pool-bin.json.
//
// Bin items stay per member in the core. An operation that spans members makes one bin item on
// every member it touches: a folder delete puts one item per member into the bin. The bin shows
// them as one row and restores or purges them together. The link between the items is the
// journal entry that created them, but the journal keeps only its last MaxFinishedOps finished
// entries, so the link is kept here for as long as the items are in the bin.
//
//	{"version": 1, "groups": [{
//	  "id": "<32 hex, the id of the journal entry>", "pool": "<32 hex>",
//	  "kind": "folder_delete", "path": "shoot-a", "created": 1765324800,
//	  "items": [{"dir_id": "<32 hex>", "trash_id": "<32 hex>"}, …]
//	}]}
//
// Only entries with more than one step that can create a bin item get a group; a single item
// is a row of its own anyway. The file is advisory: without it every item is still listed and
// can be restored or purged by itself. A file that cannot be used is never overwritten.

const (
	// BinGroupsVersion is the only pool-bin.json version this package reads and writes.
	BinGroupsVersion = 1
	// BinGroupsFileName is the file name inside the service directory.
	BinGroupsFileName = "pool-bin.json"
)

// ErrBinGroupsCorrupt is matched by the error of a pool-bin.json that exists but cannot be used.
var ErrBinGroupsCorrupt = errors.New("pool bin groups file is corrupt")

// ErrBinGroupsNotLoaded is returned by BinGroups methods that write before a successful Load.
var ErrBinGroupsNotLoaded = errors.New("pool bin groups are not loaded")

// BinGroupItem is one bin item of a group.
type BinGroupItem struct {
	DirID   string `json:"dir_id"`
	TrashID string `json:"trash_id"`
}

// BinGroup links the bin items one journal entry created.
type BinGroup struct {
	ID      string         `json:"id"` // the id of the journal entry
	Pool    string         `json:"pool"`
	Kind    OpKind         `json:"kind"`
	Path    string         `json:"path,omitempty"` // the entry's "path" argument, informative
	Created int64          `json:"created"`
	Items   []BinGroupItem `json:"items"`
}

func (g *BinGroup) clone() *BinGroup {
	c := *g
	c.Items = append([]BinGroupItem{}, g.Items...)
	return &c
}

func (g *BinGroup) validate() error {
	if g == nil {
		return errors.New("group is null")
	}
	if !ValidID(g.ID) || !ValidID(g.Pool) {
		return fmt.Errorf("group %q: malformed id or pool", g.ID)
	}
	if !validToken(string(g.Kind)) {
		return fmt.Errorf("group %s: invalid kind %q", g.ID, g.Kind)
	}
	if g.Path != "" && !ValidPath(g.Path) {
		return fmt.Errorf("group %s: invalid path", g.ID)
	}
	if g.Created < 0 {
		return fmt.Errorf("group %s: negative time", g.ID)
	}
	for _, it := range g.Items {
		if !ValidID(it.DirID) || !ValidID(it.TrashID) {
			return fmt.Errorf("group %s: malformed item", g.ID)
		}
	}
	return nil
}

type binGroupsFile struct {
	Version int         `json:"version"`
	Groups  []*BinGroup `json:"groups"`
}

// DecodeBinGroups parses and validates the bytes of a pool-bin.json file.
func DecodeBinGroups(data []byte) ([]*BinGroup, error) {
	if trimmed := bytes.TrimSpace(data); len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("not a JSON object")
	}
	var f binGroupsFile
	if err := decodeStrict(data, &f); err != nil {
		return nil, err
	}
	if f.Version != BinGroupsVersion {
		return nil, fmt.Errorf("unsupported version %d (this build reads version %d)", f.Version, BinGroupsVersion)
	}
	seen := map[string]bool{}
	for i, g := range f.Groups {
		if err := g.validate(); err != nil {
			return nil, fmt.Errorf("groups[%d]: %v", i, err)
		}
		if seen[g.ID] {
			return nil, fmt.Errorf("groups[%d]: duplicate id %s", i, g.ID)
		}
		seen[g.ID] = true
	}
	if f.Groups == nil {
		f.Groups = []*BinGroup{}
	}
	return f.Groups, nil
}

// BinGroupsPath returns the file path inside a service directory.
func BinGroupsPath(serviceDir string) string {
	return filepath.Join(serviceDir, BinGroupsFileName)
}

// BinGroups is the daemon's handle on pool-bin.json. It is safe for concurrent use. Like the
// registry Store it never writes before a successful Load.
type BinGroups struct {
	path  string
	write WriteFunc

	mu     sync.Mutex
	loaded bool
	groups []*BinGroup
}

// NewBinGroups returns a handle for the file at path. A nil write uses AtomicWrite.
func NewBinGroups(path string, write WriteFunc) *BinGroups {
	if write == nil {
		write = AtomicWrite
	}
	return &BinGroups{path: path, write: write}
}

// Path returns the file path.
func (b *BinGroups) Path() string { return b.path }

// Load reads the file. A missing file is an empty list. A file that exists but cannot be used
// is an error matching ErrBinGroupsCorrupt; it is left as it is and nothing is written later.
func (b *BinGroups) Load() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.loaded, b.groups = false, nil
	data, err := os.ReadFile(b.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			b.loaded, b.groups = true, []*BinGroup{}
			return nil
		}
		return fmt.Errorf("read pool bin groups: %w", err)
	}
	groups, err := DecodeBinGroups(data)
	if err != nil {
		return fmt.Errorf("%w: %s: %v", ErrBinGroupsCorrupt, b.path, err)
	}
	b.loaded, b.groups = true, groups
	return nil
}

// Loaded reports whether the last Load succeeded.
func (b *BinGroups) Loaded() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.loaded
}

func (b *BinGroups) save(next []*BinGroup) error {
	if next == nil {
		next = []*BinGroup{}
	}
	data, err := json.MarshalIndent(binGroupsFile{Version: BinGroupsVersion, Groups: next}, "", "  ")
	if err != nil {
		return err
	}
	if err := b.write(b.path, append(data, '\n'), registryFileMode); err != nil {
		return err
	}
	b.groups = next
	return nil
}

// groupable reports whether a journal entry links bin items of several members: more than one
// of its steps is an action on a path that puts something into the bin.
func groupable(op *Op) bool {
	n := 0
	for _, s := range op.Steps {
		switch s.Action {
		case ActFolderDelete, ActFolderRmdir, ActFileDelete:
			n++
		}
	}
	return n > 1
}

// Record stores the bin items a journal entry has created so far. It is called after every step
// that made one, and with every entry of the journal when the daemon starts (Sync), so that a
// daemon that died between the journal write and this one loses no link. It writes only when
// something is new.
func (b *BinGroups) Record(op *Op) error {
	if op == nil || !groupable(op) {
		return nil
	}
	var items []BinGroupItem
	for _, s := range op.Steps {
		if s.State == StepDone && s.TrashID != "" && !DirLevel(s.Action) {
			items = append(items, BinGroupItem{DirID: s.DirID, TrashID: s.TrashID})
		}
	}
	if len(items) == 0 {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.loaded {
		return ErrBinGroupsNotLoaded
	}
	next := make([]*BinGroup, len(b.groups))
	copy(next, b.groups)
	idx := -1
	for i, g := range next {
		if g.ID == op.ID {
			idx = i
		}
	}
	var g *BinGroup
	if idx >= 0 {
		g = next[idx].clone()
	} else {
		g = &BinGroup{ID: op.ID, Pool: op.Pool, Kind: op.Kind, Path: op.Args[ArgPath], Created: op.Created}
		if g.Path != "" && !ValidPath(g.Path) {
			g.Path = ""
		}
	}
	changed := false
	for _, it := range items {
		known := false
		for _, have := range g.Items {
			if have.TrashID == it.TrashID {
				known = true
			}
		}
		if !known {
			g.Items = append(g.Items, it)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if idx >= 0 {
		next[idx] = g
	} else {
		next = append(next, g)
	}
	return b.save(next)
}

// Sync records every journal entry (Record). Items that were restored or purged since are not
// brought back: Record only adds to a group that is still there or makes a new one for an entry
// whose items were never recorded, and the caller prunes afterwards (Prune).
func (b *BinGroups) Sync(ops []*Op) error {
	var first error
	for _, op := range ops {
		if err := b.Record(op); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// Groups returns a copy of every group.
func (b *BinGroups) Groups() []*BinGroup {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]*BinGroup, len(b.groups))
	for i, g := range b.groups {
		out[i] = g.clone()
	}
	return out
}

// Get returns a copy of the group with this id, or nil.
func (b *BinGroups) Get(id string) *BinGroup {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, g := range b.groups {
		if g.ID == id {
			return g.clone()
		}
	}
	return nil
}

// ByTrashID returns a copy of the group that holds a bin item, or nil.
func (b *BinGroups) ByTrashID(trashID string) *BinGroup {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, g := range b.groups {
		for _, it := range g.Items {
			if it.TrashID == trashID {
				return g.clone()
			}
		}
	}
	return nil
}

// rewrite applies keep to every item and drops the groups that end up empty or that dropGroup
// selects. It writes only when something changed.
func (b *BinGroups) rewrite(keep func(g *BinGroup, it BinGroupItem) bool, dropGroup func(g *BinGroup) bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.loaded {
		return ErrBinGroupsNotLoaded
	}
	changed := false
	next := make([]*BinGroup, 0, len(b.groups))
	for _, g := range b.groups {
		if dropGroup != nil && dropGroup(g) {
			changed = true
			continue
		}
		c := g.clone()
		c.Items = c.Items[:0]
		for _, it := range g.Items {
			if keep == nil || keep(g, it) {
				c.Items = append(c.Items, it)
			} else {
				changed = true
			}
		}
		if len(c.Items) == 0 {
			changed = true
			continue
		}
		next = append(next, c)
	}
	if !changed {
		return nil
	}
	return b.save(next)
}

// RemoveItems forgets bin items that were restored or purged.
func (b *BinGroups) RemoveItems(trashIDs []string) error {
	if len(trashIDs) == 0 {
		return nil
	}
	gone := make(map[string]bool, len(trashIDs))
	for _, id := range trashIDs {
		gone[id] = true
	}
	return b.rewrite(func(_ *BinGroup, it BinGroupItem) bool { return !gone[it.TrashID] }, nil)
}

// RemovePool forgets every group of a pool that no longer exists.
func (b *BinGroups) RemovePool(poolID string) error {
	return b.rewrite(nil, func(g *BinGroup) bool { return g.Pool == poolID })
}

// Prune forgets the items keep rejects (items that are no longer in the bin) and the groups
// that are left without any.
func (b *BinGroups) Prune(keep func(g *BinGroup, it BinGroupItem) bool) error {
	return b.rewrite(keep, nil)
}
