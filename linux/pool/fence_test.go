package pool

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestRegistryInDoubtAdoptsAndFencesWithoutRollback(t *testing.T) {
	dir := t.TempDir()
	regPath := RegistryPath(dir)
	jrPath := JournalPath(dir)

	failNext := false
	writeFn := func(path string, data []byte, mode os.FileMode) error {
		if err := AtomicWrite(path, data, mode); err != nil {
			return err
		}
		if failNext {
			failNext = false
			return &ReplacedError{Path: path, Err: syscall.EIO}
		}
		return nil
	}

	fence := &Fence{}
	st := NewStore(regPath, writeFn)
	st.SetFence(fence)
	if err := st.Load(); err != nil {
		t.Fatal(err)
	}
	jr := NewJournal(jrPath, writeFn)
	jr.SetFence(fence)
	if err := jr.Load(); err != nil {
		t.Fatal(err)
	}

	var deleted []string
	ops := &fakeMemberOps{
		onCreate: func(name, store string) (string, error) { return NewID() },
		onDelete: func(dirID string) (string, error) {
			deleted = append(deleted, dirID)
			return NewID()
		},
	}

	failNext = true
	_, err := CreatePool(context.Background(), ops, st, CreateRequest{
		Name:     "fenced",
		Created:  1000,
		Settings: DefaultSettings(),
		StoreIDs: []string{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
	})
	var ce *CreateError
	if !errors.As(err, &ce) || !ce.InDoubt || !IsReplaced(err) {
		t.Fatalf("expected in-doubt CreateError, got %T %v", err, err)
	}
	if len(deleted) != 0 {
		t.Fatalf("in-doubt CreatePool must NOT roll back members, deleted=%v", deleted)
	}
	// Memory adopted the new pool.
	snap, err := st.Snapshot()
	if err != nil || snap.LivePoolByName("fenced") == nil {
		t.Fatalf("expected adopted pool in memory, err=%v", err)
	}
	if _, fenced := st.Fenced(); !fenced {
		t.Fatalf("store fence must be tripped")
	}
	if _, fenced := jr.Fenced(); !fenced {
		t.Fatalf("shared journal fence must be tripped")
	}
	// Subsequent registry and journal writes are refused with ErrFenced.
	if err := st.Update(func(r *Registry) error { return nil }); !errors.Is(err, ErrFenced) {
		t.Fatalf("expected ErrFenced on store update, got %v", err)
	}
	if err := jr.Add(&Op{ID: "11111111111111111111111111111111", Kind: OpFolderDelete, Pool: snap.Pools[0].ID,
		Steps: []Step{{DirID: snap.Pools[0].Members[0].DirID, Action: ActFolderDelete, Args: map[string]string{ArgPath: "a"}, State: StepPending}}}); !errors.Is(err, ErrFenced) {
		t.Fatalf("expected ErrFenced on journal add, got %v", err)
	}
}

func TestJournalInDoubtAdoptsAndFences(t *testing.T) {
	dir := t.TempDir()
	fence := &Fence{}
	failNext := true
	writeFn := func(path string, data []byte, mode os.FileMode) error {
		if err := AtomicWrite(path, data, mode); err != nil {
			return err
		}
		if failNext {
			failNext = false
			return &ReplacedError{Path: path, Err: syscall.EIO}
		}
		return nil
	}
	st := NewStore(RegistryPath(dir), writeFn)
	st.SetFence(fence)
	if err := st.Load(); err != nil {
		t.Fatal(err)
	}
	jr := NewJournal(JournalPath(dir), writeFn)
	jr.SetFence(fence)
	if err := jr.Load(); err != nil {
		t.Fatal(err)
	}

	op := &Op{
		ID:      "22222222222222222222222222222222",
		Kind:    OpFolderRmdir,
		Pool:    "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Created: 1000,
		Steps: []Step{{
			DirID:  "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			Action: ActFolderRmdir,
			Args:   map[string]string{ArgPath: "jf"},
			State:  StepPending,
		}},
	}
	err := jr.Add(op)
	if !errors.Is(err, ErrJournalWrite) || !IsReplaced(err) {
		t.Fatalf("expected wrapped ErrJournalWrite+ErrInDoubt, got %v", err)
	}
	if got := jr.Get(op.ID); got == nil {
		t.Fatalf("expected journal to adopt op in memory after post-rename dirsync failure")
	}
	if _, fenced := st.Fenced(); !fenced {
		t.Fatalf("expected shared fence to block registry writes too")
	}
	if err := st.Update(func(r *Registry) error { return nil }); !errors.Is(err, ErrFenced) {
		t.Fatalf("expected ErrFenced, got %v", err)
	}
}

func TestDrainUndoPreservesLastCopyAndPreexistingCopy(t *testing.T) {
	// Case D: source deleted in flight before verify fails -> keep dest copy, transition to waiting.
	t.Run("source_deleted_in_flight", func(t *testing.T) {
		r := drainRig(t)
		op := r.startDrain(2)
		r.core.corruptCopies = true
		var deletedPath string
		r.eng.Hook = func(point HookPoint, o *Op, _ int) error {
			if point == HookDrainCopied && deletedPath == "" {
				p := o.Steps[0].Args[ArgCurrent]
				deletedPath = p
				delete(r.core.member(2).files, p)
			}
			return nil
		}
		err := r.eng.RunDrain(r.ctx(), op.ID)
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("expected ErrUnavailable (waiting), got %v", err)
		}
		st, _ := DrainStatusOf(r.journal.Get(op.ID))
		if st.State != "waiting" || st.Current != deletedPath {
			t.Fatalf("expected waiting with recorded transfer for %q, got %+v", deletedPath, st)
		}
		// Destination copy MUST survive!
		holders := r.core.holders(deletedPath)
		if len(holders) != 1 || holders[0] == 2 {
			t.Fatalf("last surviving copy on destination was lost! holders=%v", holders)
		}
		if len(r.core.items) != 0 {
			t.Fatalf("expected 0 bin items when keeping last copy, got %d", len(r.core.items))
		}
	})

	// Case C: destination already held an equal copy (have == true) -> never remove on verify fail.
	t.Run("preexisting_equal_copy", func(t *testing.T) {
		r := drainRig(t)
		// Place an equal copy of one of member 2's files on member 1 before starting drain.
		path := "shoot-a/IMG_1.CR3"
		r.core.member(1).files[path] = drainFiles[path].size
		op := r.startDrain(2)
		r.core.corruptCopies = true
		err := r.eng.RunDrain(r.ctx(), op.ID)
		var fe *DrainFileError
		if !errors.As(err, &fe) {
			t.Fatalf("expected DrainFileError, got %v", err)
		}
		// Pre-existing copy on member 1 MUST still be live!
		if _, ok := r.core.member(1).files[path]; !ok {
			t.Fatalf("pre-existing equal copy on member 1 was removed!")
		}
	})
}

type fakeMemberOps struct {
	MemberOps
	onCreate func(name, store string) (string, error)
	onDelete func(dirID string) (string, error)
}

func (f *fakeMemberOps) CreateMember(_ context.Context, name, storeID string) (string, error) {
	return f.onCreate(name, storeID)
}
func (f *fakeMemberOps) DeleteMember(_ context.Context, dirID string) (string, error) {
	return f.onDelete(dirID)
}
func (f *fakeMemberOps) PurgeTrash(_ context.Context, _ string) error { return nil }

var _ = filepath.Join
