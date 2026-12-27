package pool

import "sync"

// Locks holds one mutex per pool (§3.6 "Serialisation"). A pool write is a probe followed by the
// commit the probe justifies, and the two must not interleave with another write to the same
// pool: otherwise two uploads of one new path could both see "nothing there" and land on two
// members. Every surface that writes to a pool (the WebDAV share, the user API and its admin
// mirror) takes the pool's mutex around that pair. They must all use the same Locks value; the
// daemon uses the one inside its registry Store.
//
// Lock order: the WebDAV server takes its own write mutex first and the pool mutex inside it;
// the API takes only the pool mutex. Only a transfer between two directories (promote.go) holds
// two of these mutexes, and it always takes them in the order of their ids (LockPools), so there
// is no cycle. Upload bodies are received before the mutex is taken.
//
// The mutex only orders writers inside this process. Writing to a member directory with
// okdiskctl by hand bypasses it and is unsupported (§3.9).
//
// The zero value is ready to use. Mutexes are kept for the life of the process; a pool id is
// never reused for another pool.
type Locks struct {
	mu sync.Mutex
	m  map[string]*sync.Mutex
}

// Lock takes the mutex of one pool and returns the function that releases it.
func (l *Locks) Lock(poolID string) (unlock func()) {
	l.mu.Lock()
	if l.m == nil {
		l.m = make(map[string]*sync.Mutex)
	}
	mu := l.m[poolID]
	if mu == nil {
		mu = new(sync.Mutex)
		l.m[poolID] = mu
	}
	l.mu.Unlock()
	mu.Lock()
	return mu.Unlock
}
