package pool

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// MinStores is the smallest number of stores a new pool may span (§3.7, §8).
const MinStores = 2

// ErrInsufficientStores: there are not enough usable stores, or not enough distinct filesystems,
// to create a pool. The core's code for it is `insufficient_stores`.
var ErrInsufficientStores = errors.New("not enough stores")

// StoreInfo is what pool creation needs to know about one registered store. The values are
// those of `insights` (stores[].id / online / shares_filesystem / fs_dev).
type StoreInfo struct {
	ID     string
	Online bool
	// SharesFilesystem: the core saw another online store on the same filesystem.
	SharesFilesystem bool
	// FSDev identifies the filesystem of an online store; HasFSDev is false when the core did
	// not report it.
	FSDev    int64
	HasFSDev bool
}

// Warning is a non-fatal remark in the shape the core uses for its own warnings.
type Warning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ChooseStores picks and checks the stores of a new pool (§3.7 "Create"). It is a pure function.
//
// requested is the caller's list of store ids; empty means "all online stores", in the order of
// all. Rules:
//
//   - a requested id must be well formed (ErrInvalidArgument), listed once (ErrInvalidArgument),
//     registered (ErrNotFound) and online (ErrUnavailable), the same answers the core gives for
//     `mkdir NAME R STORE_ID...`;
//   - at least MinStores stores: fewer requested ids are ErrInvalidArgument, fewer online stores
//     ErrInsufficientStores;
//   - the stores must lie on at least two distinct filesystems, otherwise losing one disk would
//     lose the whole pool: ErrInsufficientStores. allowSharedFilesystem turns this refusal into
//     a warning; it exists for tests and single-disk development machines only;
//   - every chosen store that shares its filesystem with another store gets a
//     `stores_share_filesystem` warning.
func ChooseStores(all []StoreInfo, requested []string, allowSharedFilesystem bool) ([]StoreInfo, []Warning, error) {
	byID := make(map[string]StoreInfo, len(all))
	for _, s := range all {
		byID[s.ID] = s
	}
	var chosen []StoreInfo
	if len(requested) == 0 {
		for _, s := range all {
			if s.Online {
				chosen = append(chosen, s)
			}
		}
		if len(chosen) < MinStores {
			return nil, nil, fmt.Errorf("%w: a shared directory needs at least %d online stores, have %d",
				ErrInsufficientStores, MinStores, len(chosen))
		}
	} else {
		seen := make(map[string]bool, len(requested))
		for _, id := range requested {
			if !ValidID(id) {
				return nil, nil, fmt.Errorf("%w: invalid store id", ErrInvalidArgument)
			}
			if seen[id] {
				return nil, nil, fmt.Errorf("%w: store %s is listed twice", ErrInvalidArgument, id)
			}
			seen[id] = true
			s, ok := byID[id]
			if !ok {
				return nil, nil, fmt.Errorf("%w: store %s is not registered", ErrNotFound, id)
			}
			if !s.Online {
				return nil, nil, fmt.Errorf("%w: store %s is offline", ErrUnavailable, id)
			}
			chosen = append(chosen, s)
		}
		if len(chosen) < MinStores {
			return nil, nil, fmt.Errorf("%w: a shared directory needs at least %d stores", ErrInvalidArgument, MinStores)
		}
	}

	// Distinct filesystems. A store without a reported device cannot be told apart from the
	// others, so it adds no filesystem to the count.
	devs := make(map[int64][]string)
	for _, s := range chosen {
		if s.HasFSDev {
			devs[s.FSDev] = append(devs[s.FSDev], s.ID)
		}
	}
	var warnings []Warning
	for _, s := range chosen {
		peer := ""
		if s.HasFSDev {
			for _, other := range devs[s.FSDev] {
				if other != s.ID {
					peer = other
					break
				}
			}
		}
		switch {
		case peer != "":
			warnings = append(warnings, Warning{Code: "stores_share_filesystem",
				Message: fmt.Sprintf("stores %s and %s are on the same filesystem", s.ID, peer)})
		case s.SharesFilesystem:
			warnings = append(warnings, Warning{Code: "stores_share_filesystem",
				Message: fmt.Sprintf("store %s shares its filesystem with another store", s.ID)})
		}
	}
	if len(devs) < MinStores && !allowSharedFilesystem {
		return nil, nil, fmt.Errorf("%w: a shared directory needs stores on at least %d distinct filesystems, the chosen stores are on %d",
			ErrInsufficientStores, MinStores, len(devs))
	}
	return chosen, warnings, nil
}

// NewID returns a random id in the shape of a pool id (32 lowercase hex).
func NewID() (string, error) {
	var b [IDLen / 2]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// CreateRequest describes a pool to create.
type CreateRequest struct {
	// ID is the pool id; empty means a fresh random one.
	ID       string
	Name     string
	Created  int64 // Unix seconds
	Settings Settings
	// StoreIDs are the stores that get one member each, in member seq order (ChooseStores).
	StoreIDs []string
	// PlainDirNames are the names of the live core directories, for the shared namespace check.
	// Member directory names in the list are ignored (CheckNameFree).
	PlainDirNames []string
}

// Leftover is a member directory that a failed creation could not remove again.
type Leftover struct {
	DirID   string
	TrashID string // set when the directory reached the bin but could not be purged
	Err     error
}

// CreateError is the error of CreatePool once member directories were touched.
type CreateError struct {
	Err     error  // what failed
	Seq     int    // member the failure is about, 0 if none
	StoreID string // its store, "" if none
	// Leftovers are members that already existed and could not be rolled back. They are
	// ordinary R=1 directories with a reserved name: hidden everywhere, never served, and
	// reported by `pool check` once that exists.
	Leftovers []Leftover
}

func (e *CreateError) Error() string {
	var b strings.Builder
	b.WriteString(e.Err.Error())
	if e.Seq != 0 {
		fmt.Fprintf(&b, " (member %d on store %s)", e.Seq, e.StoreID)
	}
	for _, l := range e.Leftovers {
		fmt.Fprintf(&b, "; member directory %s could not be removed again: %v", l.DirID, l.Err)
	}
	return b.String()
}

func (e *CreateError) Unwrap() error { return e.Err }

// CreatePool creates a pool (§3.7 "Create"): one R=1 member directory per store, each pinned
// with `mkdir <member name> 1 <store>`, and then the registry entry. The registry is written
// only after every member exists, so a pool is never registered half built.
//
// If a member cannot be created, or the registry cannot be written, the members created so far
// are removed again (DeleteMember, then PurgeTrash) and the error is a *CreateError naming what
// failed and what, if anything, could not be removed. The roll-back runs even when ctx is
// already cancelled.
//
// Errors before the first member is created are plain: ErrNotLoaded (the registry is not
// usable, so nothing is touched), ErrInvalidName, ErrNameClash, ErrInvalidArgument.
func CreatePool(ctx context.Context, ops MemberOps, st *Store, req CreateRequest) (*Pool, error) {
	reg, err := st.Snapshot()
	if err != nil {
		return nil, err
	}
	if err := ValidatePoolName(req.Name); err != nil {
		return nil, err
	}
	if err := reg.CheckNameFree(req.Name, req.PlainDirNames, ""); err != nil {
		return nil, err
	}
	if len(req.StoreIDs) < MinStores {
		return nil, fmt.Errorf("%w: a shared directory needs at least %d stores", ErrInvalidArgument, MinStores)
	}
	seen := make(map[string]bool, len(req.StoreIDs))
	for _, id := range req.StoreIDs {
		if !ValidID(id) {
			return nil, fmt.Errorf("%w: invalid store id", ErrInvalidArgument)
		}
		if seen[id] {
			return nil, fmt.Errorf("%w: store %s is listed twice", ErrInvalidArgument, id)
		}
		seen[id] = true
	}
	id := req.ID
	for tries := 0; id == ""; tries++ {
		cand, err := NewID()
		if err != nil {
			return nil, fmt.Errorf("pool id: %w", err)
		}
		if _, _, member := reg.PoolByMember(cand); reg.Pool(cand) == nil && !member {
			id = cand
		} else if tries > 8 {
			return nil, errors.New("pool id: no free id")
		}
	}
	p, err := NewPool(id, req.Name, req.Created, req.Settings)
	if err != nil {
		return nil, err
	}
	if reg.Pool(id) != nil {
		return nil, fmt.Errorf("%w: pool id %s is already in use", ErrInvalidArgument, id)
	}

	var created []string
	fail := func(cause error, seq int, storeID string) (*Pool, error) {
		return nil, &CreateError{Err: cause, Seq: seq, StoreID: storeID, Leftovers: rollbackMembers(ctx, ops, created)}
	}
	for _, storeID := range req.StoreIDs {
		seq, err := p.TakeSeq()
		if err != nil {
			return fail(err, 0, "")
		}
		name, err := p.MemberDirName(seq)
		if err != nil {
			return fail(err, seq, storeID)
		}
		dirID, err := ops.CreateMember(ctx, name, storeID)
		if err != nil {
			return fail(err, seq, storeID)
		}
		if ValidID(dirID) {
			created = append(created, dirID)
		}
		if err := p.AddMember(seq, dirID); err != nil {
			return fail(err, seq, storeID)
		}
	}
	err = st.Update(func(r *Registry) error {
		// The name may have been taken by another pool while the members were created.
		if other := r.LivePoolByName(p.Name); other != nil {
			return &NameClashError{Name: p.Name, With: "pool", PoolID: other.ID}
		}
		return r.Add(p.Clone())
	})
	if err != nil {
		return fail(err, 0, "")
	}
	return p, nil
}

// rollbackMembers removes member directories again, newest first: dir-delete, then trash-purge.
// It returns what could not be removed.
func rollbackMembers(ctx context.Context, ops MemberOps, dirIDs []string) []Leftover {
	ctx = context.WithoutCancel(ctx)
	var left []Leftover
	for i := len(dirIDs) - 1; i >= 0; i-- {
		dirID := dirIDs[i]
		trashID, err := ops.DeleteMember(ctx, dirID)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				continue // already gone
			}
			left = append(left, Leftover{DirID: dirID, Err: fmt.Errorf("dir-delete: %w", err)})
			continue
		}
		if err := ops.PurgeTrash(ctx, trashID); err != nil && !errors.Is(err, ErrNotFound) {
			left = append(left, Leftover{DirID: dirID, TrashID: trashID, Err: fmt.Errorf("trash-purge: %w", err)})
		}
	}
	return left
}
