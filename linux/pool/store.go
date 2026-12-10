package pool

import (
	"path/filepath"
	"sync"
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

	// locks are the per-pool write mutexes shared by every surface of the daemon.
	locks Locks
}

// Lock takes the write mutex of one pool (see Locks) and returns the function that releases it.
// It is independent of the registry lock: View, Snapshot and Update may be called while it is
// held.
func (s *Store) Lock(poolID string) (unlock func()) { return s.locks.Lock(poolID) }

// NewStore returns a store for the registry file at path. A nil write uses AtomicWrite of this
// package.
func NewStore(path string, write WriteFunc) *Store {
	if write == nil {
		write = AtomicWrite
	}
	return &Store{path: path, write: write}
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
// then makes it current. If fn or the write fails, the current registry is unchanged. Updates
// are serialised.
//
// If the write fails after the rename (directory fsync), the file may already hold the new
// content while the store keeps the old one; the caller should treat the error as fatal for the
// operation and may call Load again.
func (s *Store) Update(fn func(r *Registry) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loaded {
		return ErrNotLoaded
	}
	next := s.cur.Clone()
	if err := fn(next); err != nil {
		return err
	}
	if err := Save(s.path, next, s.write); err != nil {
		return err
	}
	s.cur = next
	return nil
}
