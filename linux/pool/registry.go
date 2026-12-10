package pool

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

const (
	// RegistryVersion is the only pools.json version this package reads and writes.
	RegistryVersion = 1

	// RegistryFileName is the registry's file name inside the service directory.
	RegistryFileName = "pools.json"

	// DefaultReserveBytes is the per-disk reserve of a new pool: 1 GiB (§8).
	DefaultReserveBytes int64 = 1 << 30

	// MaxGroupDepth bounds settings.group_depth. A logical path is at most 1024 bytes, so it
	// has at most 512 segments.
	MaxGroupDepth = 512

	registryFileMode = 0o600
)

// PoolState is the lifecycle state of a pool (§3.2, §3.7).
type PoolState string

const (
	StateLive        PoolState = "live"
	StateDeleted     PoolState = "deleted"      // scheduled delete; no surface serves the pool
	StatePurging     PoolState = "purging"      // permanent delete in progress
	StateNeedsReview PoolState = "needs_review" // rebuilt from the catalog with mixed bin state (§3.8)
)

// Valid reports whether s is one of the known pool states.
func (s PoolState) Valid() bool {
	switch s {
	case StateLive, StateDeleted, StatePurging, StateNeedsReview:
		return true
	}
	return false
}

// MemberState is the state of one member in the registry. The plan defines only "active";
// later phases may add states.
type MemberState string

const MemberActive MemberState = "active"

// Valid reports whether s is one of the known member states.
func (s MemberState) Valid() bool { return s == MemberActive }

// Settings are the per-pool placement settings, fixed at creation.
type Settings struct {
	// GroupDepth selects the placement group: 0 = the file's parent folder, N > 0 = the first
	// N segments of the parent path (§3.4 step 4).
	GroupDepth int `json:"group_depth"`
	// ReserveBytes is kept free on every member's store (§3.4 "has room").
	ReserveBytes int64 `json:"reserve_bytes"`
}

// DefaultSettings returns the settings of a new pool: group_depth 0 and a 1 GiB reserve.
func DefaultSettings() Settings {
	return Settings{GroupDepth: 0, ReserveBytes: DefaultReserveBytes}
}

// UnmarshalJSON applies the defaults to keys that are absent, so a file without
// "reserve_bytes" gets the 1 GiB default instead of no reserve at all. Unknown keys are refused.
func (s *Settings) UnmarshalJSON(data []byte) error {
	var raw struct {
		GroupDepth   *int   `json:"group_depth"`
		ReserveBytes *int64 `json:"reserve_bytes"`
	}
	if err := decodeStrict(data, &raw); err != nil {
		return err
	}
	*s = DefaultSettings()
	if raw.GroupDepth != nil {
		s.GroupDepth = *raw.GroupDepth
	}
	if raw.ReserveBytes != nil {
		s.ReserveBytes = *raw.ReserveBytes
	}
	return nil
}

// Validate checks the settings.
func (s Settings) Validate() error {
	if s.GroupDepth < 0 || s.GroupDepth > MaxGroupDepth {
		return fmt.Errorf("group_depth %d is out of range (0..%d)", s.GroupDepth, MaxGroupDepth)
	}
	if s.ReserveBytes < 0 {
		return fmt.Errorf("reserve_bytes %d is negative", s.ReserveBytes)
	}
	return nil
}

// Member is one R=1 core directory of a pool. Its store is not recorded: it is read from
// status.dirs[].stores, so a rebalance needs no registry update.
type Member struct {
	Seq     int         `json:"seq"`
	DirID   string      `json:"dir_id"`
	State   MemberState `json:"state"`
	TrashID string      `json:"trash_id"` // bin item id once the member was binned by a pool delete, else ""
}

// Pool is one registry entry.
type Pool struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Created   int64     `json:"created"` // Unix seconds
	State     PoolState `json:"state"`
	DeletedAt *int64    `json:"deleted_at"` // Unix seconds; null while live
	Settings  Settings  `json:"settings"`
	NextSeq   int       `json:"next_seq"`
	Members   []Member  `json:"members"`
}

// UnmarshalJSON refuses unknown keys and gives a pool without a "settings" key the default
// settings (a zero reserve would otherwise appear without anybody having chosen it).
func (p *Pool) UnmarshalJSON(data []byte) error {
	type plain Pool
	v := plain{Settings: DefaultSettings()}
	if err := decodeStrict(data, &v); err != nil {
		return err
	}
	*p = Pool(v)
	return nil
}

// Registry is the content of pools.json.
type Registry struct {
	Version int     `json:"version"`
	Pools   []*Pool `json:"pools"`
}

// ErrCorrupt is matched (errors.Is) by every error that says pools.json exists but cannot be
// used: unreadable JSON, an unsupported version or content that fails Validate. Such a file is
// never replaced by this package; the operator has to look at it.
var ErrCorrupt = errors.New("pool registry is corrupt")

// ErrInvalidRegistry is matched (errors.Is) by every error Validate returns.
var ErrInvalidRegistry = errors.New("invalid pool registry")

// ErrNotLoaded is returned by Store methods used before a successful Load.
var ErrNotLoaded = errors.New("pool registry is not loaded")

// CorruptError reports an unusable registry file.
type CorruptError struct {
	Path string
	Err  error
}

func (e *CorruptError) Error() string {
	return fmt.Sprintf("pool registry %s is corrupt: %v", e.Path, e.Err)
}
func (e *CorruptError) Unwrap() error        { return e.Err }
func (e *CorruptError) Is(target error) bool { return target == ErrCorrupt }

// NewRegistry returns an empty registry of the current version.
func NewRegistry() *Registry {
	return &Registry{Version: RegistryVersion, Pools: []*Pool{}}
}

// NewPool returns a live pool with no members, ready for AddMember. It validates id, name and
// settings; the shared-namespace check (CheckNameFree) is the caller's job.
func NewPool(id, name string, created int64, settings Settings) (*Pool, error) {
	p := &Pool{ID: id, Name: name, Created: created, State: StateLive, Settings: settings, NextSeq: 1, Members: []Member{}}
	if err := p.validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidRegistry, err)
	}
	return p, nil
}

// TakeSeq returns the next member seq and advances next_seq. Call it before creating the member
// directory, because the seq is part of that directory's name.
func (p *Pool) TakeSeq() (int, error) {
	if p.NextSeq < 1 || p.NextSeq > MaxSeq {
		return 0, fmt.Errorf("%w: pool %s has no free member seq", ErrInvalidRegistry, p.ID)
	}
	seq := p.NextSeq
	p.NextSeq++
	return seq, nil
}

// AddMember records an active member under a seq obtained from TakeSeq.
func (p *Pool) AddMember(seq int, dirID string) error {
	if seq < 1 || seq >= p.NextSeq {
		return fmt.Errorf("%w: member seq %d was not taken from pool %s", ErrInvalidRegistry, seq, p.ID)
	}
	if !ValidID(dirID) {
		return fmt.Errorf("%w: member dir_id is malformed", ErrInvalidRegistry)
	}
	for _, m := range p.Members {
		if m.Seq == seq || m.DirID == dirID {
			return fmt.Errorf("%w: member seq %d / dir_id %s is already in pool %s", ErrInvalidRegistry, seq, dirID, p.ID)
		}
	}
	p.Members = append(p.Members, Member{Seq: seq, DirID: dirID, State: MemberActive})
	return nil
}

// MemberDirName is the core directory name of the member with this seq.
func (p *Pool) MemberDirName(seq int) (string, error) {
	return MemberDirName(p.ID, seq, p.Name)
}

// MemberByDirID returns the member with this directory id.
func (p *Pool) MemberByDirID(dirID string) (Member, bool) {
	for _, m := range p.Members {
		if m.DirID == dirID {
			return m, true
		}
	}
	return Member{}, false
}

// MemberDirIDs returns the directory ids of all members, in seq order.
func (p *Pool) MemberDirIDs() []string {
	ms := sortedBySeq(p.Members)
	ids := make([]string, len(ms))
	for i, m := range ms {
		ids[i] = m.DirID
	}
	return ids
}

// Clone returns a deep copy.
func (p *Pool) Clone() *Pool {
	if p == nil {
		return nil
	}
	c := *p
	if p.DeletedAt != nil {
		t := *p.DeletedAt
		c.DeletedAt = &t
	}
	c.Members = append([]Member{}, p.Members...)
	return &c
}

// Clone returns a deep copy.
func (r *Registry) Clone() *Registry {
	if r == nil {
		return nil
	}
	c := &Registry{Version: r.Version, Pools: make([]*Pool, len(r.Pools))}
	for i, p := range r.Pools {
		c.Pools[i] = p.Clone()
	}
	return c
}

// Pool returns the pool with this id in any state, or nil.
func (r *Registry) Pool(id string) *Pool {
	if r == nil {
		return nil
	}
	for _, p := range r.Pools {
		if p != nil && p.ID == id {
			return p
		}
	}
	return nil
}

// PoolByMember returns the pool and member a core directory belongs to. The daemon uses it to
// hide member directories and to map bin items to their pool.
func (r *Registry) PoolByMember(dirID string) (*Pool, Member, bool) {
	if r == nil {
		return nil, Member{}, false
	}
	for _, p := range r.Pools {
		if p == nil {
			continue
		}
		if m, ok := p.MemberByDirID(dirID); ok {
			return p, m, true
		}
	}
	return nil, Member{}, false
}

// Add appends a pool and validates the result; on error the registry is unchanged.
func (r *Registry) Add(p *Pool) error {
	r.Pools = append(r.Pools, p)
	if err := r.Validate(); err != nil {
		r.Pools = r.Pools[:len(r.Pools)-1]
		return err
	}
	return nil
}

// Remove drops the pool with this id and reports whether it was present.
func (r *Registry) Remove(id string) bool {
	for i, p := range r.Pools {
		if p != nil && p.ID == id {
			r.Pools = append(r.Pools[:i], r.Pools[i+1:]...)
			return true
		}
	}
	return false
}

// Validate checks the whole registry. Every error matches ErrInvalidRegistry.
//
// Rules: version 1; pool ids are 32 lowercase hex and unique; names pass ValidatePoolName and are
// unique among live pools; states are known; deleted_at is null for a live pool and set for a
// deleted one; settings are in range; member seqs are unique, >= 1 and below next_seq; member
// dir_ids are well formed, unique across the whole registry and never equal to a pool id; member
// states are known; trash_id is empty or 32 lowercase hex.
func (r *Registry) Validate() error {
	if err := r.validate(); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRegistry, err)
	}
	return nil
}

func (r *Registry) validate() error {
	if r == nil {
		return errors.New("registry is nil")
	}
	if r.Version != RegistryVersion {
		return fmt.Errorf("unsupported version %d (this build reads version %d)", r.Version, RegistryVersion)
	}
	poolIDs := make(map[string]bool, len(r.Pools))
	liveNames := make(map[string]string)
	for i, p := range r.Pools {
		if p == nil {
			return fmt.Errorf("pools[%d] is null", i)
		}
		if err := p.validate(); err != nil {
			return fmt.Errorf("pools[%d]: %v", i, err)
		}
		if poolIDs[p.ID] {
			return fmt.Errorf("pools[%d]: duplicate pool id %s", i, p.ID)
		}
		poolIDs[p.ID] = true
		if p.State == StateLive {
			if other, dup := liveNames[p.Name]; dup {
				return fmt.Errorf("pools[%d]: live pools %s and %s share the name %q", i, other, p.ID, p.Name)
			}
			liveNames[p.Name] = p.ID
		}
	}
	dirIDs := make(map[string]string)
	for i, p := range r.Pools {
		for _, m := range p.Members {
			if poolIDs[m.DirID] {
				return fmt.Errorf("pools[%d]: member dir_id %s is also a pool id", i, m.DirID)
			}
			if owner, dup := dirIDs[m.DirID]; dup {
				return fmt.Errorf("pools[%d]: member dir_id %s is already a member of pool %s", i, m.DirID, owner)
			}
			dirIDs[m.DirID] = p.ID
		}
	}
	return nil
}

func (p *Pool) validate() error {
	if !ValidID(p.ID) {
		return fmt.Errorf("pool id %q is not %d lowercase hex characters", p.ID, IDLen)
	}
	if err := ValidatePoolName(p.Name); err != nil {
		return fmt.Errorf("pool %s: %v", p.ID, err)
	}
	if p.Created < 0 {
		return fmt.Errorf("pool %s: created %d is negative", p.ID, p.Created)
	}
	if !p.State.Valid() {
		return fmt.Errorf("pool %s: unknown state %q", p.ID, p.State)
	}
	switch {
	case p.State == StateLive && p.DeletedAt != nil:
		return fmt.Errorf("pool %s: a live pool must have deleted_at null", p.ID)
	case p.State == StateDeleted && p.DeletedAt == nil:
		return fmt.Errorf("pool %s: a deleted pool needs deleted_at", p.ID)
	case p.DeletedAt != nil && *p.DeletedAt < 0:
		return fmt.Errorf("pool %s: deleted_at %d is negative", p.ID, *p.DeletedAt)
	}
	if err := p.Settings.Validate(); err != nil {
		return fmt.Errorf("pool %s: settings: %v", p.ID, err)
	}
	if p.NextSeq < 1 || p.NextSeq > MaxSeq+1 {
		return fmt.Errorf("pool %s: next_seq %d is out of range", p.ID, p.NextSeq)
	}
	seqs := make(map[int]bool, len(p.Members))
	dirs := make(map[string]bool, len(p.Members))
	for j, m := range p.Members {
		if m.Seq < 1 || m.Seq > MaxSeq {
			return fmt.Errorf("pool %s: members[%d]: seq %d is out of range", p.ID, j, m.Seq)
		}
		if m.Seq >= p.NextSeq {
			return fmt.Errorf("pool %s: members[%d]: seq %d is not below next_seq %d", p.ID, j, m.Seq, p.NextSeq)
		}
		if seqs[m.Seq] {
			return fmt.Errorf("pool %s: members[%d]: duplicate seq %d", p.ID, j, m.Seq)
		}
		seqs[m.Seq] = true
		if !ValidID(m.DirID) {
			return fmt.Errorf("pool %s: members[%d]: dir_id %q is not %d lowercase hex characters", p.ID, j, m.DirID, IDLen)
		}
		if dirs[m.DirID] {
			return fmt.Errorf("pool %s: members[%d]: duplicate dir_id %s", p.ID, j, m.DirID)
		}
		dirs[m.DirID] = true
		if !m.State.Valid() {
			return fmt.Errorf("pool %s: members[%d]: unknown state %q", p.ID, j, m.State)
		}
		if m.TrashID != "" && !ValidID(m.TrashID) {
			return fmt.Errorf("pool %s: members[%d]: trash_id %q is malformed", p.ID, j, m.TrashID)
		}
	}
	return nil
}

// decodeStrict decodes exactly one JSON value, refusing unknown keys and trailing data. Unknown
// keys are refused because a load followed by a save would silently drop them.
func decodeStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected data after the JSON value")
	}
	return nil
}

// Decode parses and validates the bytes of a pools.json file.
func Decode(data []byte) (*Registry, error) {
	// The top level must be an object: "null" would otherwise decode into an empty registry.
	if trimmed := bytes.TrimSpace(data); len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("not a JSON object")
	}
	var r Registry
	if err := decodeStrict(data, &r); err != nil {
		return nil, err
	}
	if r.Pools == nil {
		r.Pools = []*Pool{}
	}
	for _, p := range r.Pools {
		if p != nil && p.Members == nil {
			p.Members = []Member{}
		}
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return &r, nil
}

// Encode validates the registry and returns the bytes to store.
func Encode(r *Registry) ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	out := r.Clone()
	for _, p := range out.Pools {
		if p.Members == nil {
			p.Members = []Member{}
		}
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// Load reads pools.json. A missing file is an empty registry. A file that exists but cannot be
// used (unreadable JSON, unsupported version, invalid content, zero length) is a *CorruptError
// matching ErrCorrupt; the file is left exactly as it is. Any other read failure is returned
// as it is.
func Load(path string) (*Registry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return NewRegistry(), nil
		}
		return nil, fmt.Errorf("read pool registry: %w", err)
	}
	r, err := Decode(data)
	if err != nil {
		return nil, &CorruptError{Path: path, Err: err}
	}
	return r, nil
}

// WriteFunc stores data at path atomically. linux/server.AtomicWrite has this signature; the
// daemon can inject it so every state file of the service directory is written by one function.
type WriteFunc func(path string, data []byte, mode os.FileMode) error

// Save validates the registry and writes it atomically with mode 0600. A nil write uses this
// package's AtomicWrite. An invalid registry is never written.
//
// Save does not look at the file it replaces. To make sure a corrupt file is never overwritten,
// go through a Store, which refuses to save before a successful Load.
func Save(path string, r *Registry, write WriteFunc) error {
	data, err := Encode(r)
	if err != nil {
		return err
	}
	if write == nil {
		write = AtomicWrite
	}
	return write(path, data, registryFileMode)
}

// AtomicWrite writes data to path through a temporary file in the same directory: write, chmod,
// fsync, rename, fsync of the directory. It is the equivalent of linux/server.AtomicWrite, which
// this package may not import. When it returns an error the old file is still in place, unless
// the error is from the final directory fsync.
func AtomicWrite(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	renamed = true
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("%s replaced, but its directory could not be synced: %w", filepath.Base(path), err)
	}
	syncErr := d.Sync()
	_ = d.Close()
	if syncErr != nil {
		return fmt.Errorf("%s replaced, but its directory could not be synced: %w", filepath.Base(path), syncErr)
	}
	return nil
}
