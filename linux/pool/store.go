package pool

import (
	"fmt"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
)

// Store is the daemon's handle on pools.json: the file path, the atomic writer and the current
// registry. It is safe for concurrent use.
//
// The store never writes before a successful Load. That is what keeps a corrupt or invalid
// pools.json from being overwritten: Load fails, and every later Update fails with ErrNotLoaded.
type Store struct {
	path  string
	write WriteFunc

	mu     sync.RWMutex
	loaded bool
	cur    *Registry
	fence  *Fence

	// locks are the per-pool write mutexes shared by every surface of the daemon.
	locks   Locks
	outerMu sync.Locker
}

// SetFence attaches a shared write fence (also used by Journal).
func (s *Store) SetFence(f *Fence) {
	s.mu.Lock()
	s.fence = f
	s.mu.Unlock()
}

// SetOuterLock attaches an optional outer write mutex (e.g. Service.dataMu) acquired before
// per-pool locks so drains, bin operations and plain file commits serialize cleanly.
func (s *Store) SetOuterLock(mu sync.Locker) {
	s.mu.Lock()
	s.outerMu = mu
	s.mu.Unlock()
}

// Fenced reports whether writes are refused after an in-doubt registry or journal save.
func (s *Store) Fenced() (string, bool) {
	s.mu.RLock()
	f := s.fence
	s.mu.RUnlock()
	return f.Tripped()
}

// Lock takes the write mutex of one pool (see Locks) and returns the function that releases it.
// It is independent of the registry lock: View, Snapshot and Update may be called while it is
// held.
func (s *Store) Lock(poolID string) (unlock func()) {
	s.mu.RLock()
	outer := s.outerMu
	s.mu.RUnlock()
	if outer != nil {
		outer.Lock()
	}
	u := s.locks.Lock(poolID)
	return func() {
		u()
		if outer != nil {
			outer.Unlock()
		}
	}
}

// LockMany takes the optional outer lock once and then the per-pool mutexes of poolIDs in
// sorted order. LockPools uses it when available so Lock never double-locks outerMu.
func (s *Store) LockMany(poolIDs ...string) (unlock func()) {
	s.mu.RLock()
	outer := s.outerMu
	s.mu.RUnlock()
	ids := make([]string, 0, len(poolIDs))
	seen := map[string]bool{}
	for _, id := range poolIDs {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	if outer != nil {
		outer.Lock()
	}
	unlocks := make([]func(), 0, len(ids))
	for _, id := range ids {
		unlocks = append(unlocks, s.locks.Lock(id))
	}
	return func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
		if outer != nil {
			outer.Unlock()
		}
	}
}

// NewStore returns a store for the registry file at path. A nil write uses AtomicWrite of this
// package.
func NewStore(path string, write WriteFunc) *Store {
	if write == nil {
		write = AtomicWrite
	}
	return &Store{path: path, write: write, fence: &Fence{}}
}

// RegistryPath returns the registry path inside a service directory.
func RegistryPath(serviceDir string) string {
	return filepath.Join(serviceDir, RegistryFileName)
}

// Path returns the registry file path.
func (s *Store) Path() string { return s.path }

// Load reads the registry file (see Load). On error the store stays, or becomes, unloaded.
func (s *Store) Load() error {
	r, err := Load(s.path)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.loaded, s.cur = false, nil
		return err
	}
	s.loaded, s.cur = true, r
	return nil
}

// Loaded reports whether the last Load succeeded.
func (s *Store) Loaded() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.loaded
}

// View calls fn with the current registry under the read lock. fn must not change the registry
// or keep any part of it after it returns; use Snapshot for that.
func (s *Store) View(fn func(r *Registry)) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.loaded {
		return ErrNotLoaded
	}
	fn(s.cur)
	return nil
}

// Snapshot returns a private copy of the current registry.
func (s *Store) Snapshot() (*Registry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.loaded {
		return nil, ErrNotLoaded
	}
	return s.cur.Clone(), nil
}

// Update applies fn to a copy of the registry, validates the copy, writes it atomically and only
// then makes it current. If fn or a pre-rename write fails, the current registry is unchanged.
//
// If the write fails after the rename (post-rename directory fsync, IsReplaced(err)), the new
// file is already on disk: Update adopts next in memory so reads follow disk, trips the write
// fence so all further writes are refused until restart, and returns the ReplacedError.
func (s *Store) Update(fn func(r *Registry) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loaded {
		return ErrNotLoaded
	}
	if msg, fenced := s.fence.Tripped(); fenced {
		return fmt.Errorf("%w: %s", ErrFenced, msg)
	}
	next := s.cur.Clone()
	if err := fn(next); err != nil {
		return err
	}
	err := Save(s.path, next, s.write)
	if err == nil && TestFault("reg_dirsync") {
		err = &ReplacedError{Path: s.path, Err: syscall.EIO}
	}
	if err != nil {
		if IsReplaced(err) {
			s.cur = next
			s.fence.Trip("registry")
		}
		return err
	}
	s.cur = next
	return nil
}
