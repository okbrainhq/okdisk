package pool

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

// ---- helpers ----

func (r *opsRig) cur() *Pool {
	r.t.Helper()
	reg, err := r.store.Snapshot()
	if err != nil {
		r.t.Fatal(err)
	}
	return reg.Pool(r.pool.ID)
}

// life runs a whole-pool operation under the pool's mutex, the way a surface does.
func (r *opsRig) life(fn func() (*LifecycleResult, error)) (*LifecycleResult, error) {
	var res *LifecycleResult
	var err error
	r.locked(func() { res, err = fn() })
	return res, err
}

func (r *opsRig) mustLife(what string, fn func() (*LifecycleResult, error)) *LifecycleResult {
	r.t.Helper()
	res, err := r.life(fn)
	if err != nil {
		r.t.Fatalf("%s: %v", what, err)
	}
	if res.Deferred != nil {
		r.t.Fatalf("%s: deferred: %v", what, res.Deferred)
	}
	return res
}

func (r *opsRig) del() *LifecycleResult {
	r.t.Helper()
	return r.mustLife("delete", func() (*LifecycleResult, error) { return r.eng.DeletePool(r.ctx(), r.pool.ID) })
}

func (r *opsRig) restore(name string, plain ...string) (*LifecycleResult, error) {
	return r.life(func() (*LifecycleResult, error) { return r.eng.RestorePool(r.ctx(), r.pool.ID, name, plain) })
}

func (r *opsRig) purge() (*LifecycleResult, error) {
	return r.life(func() (*LifecycleResult, error) { return r.eng.PurgePool(r.ctx(), r.pool.ID) })
}

// where is where every member directory is, in seq order: "live bin".
func (r *opsRig) where(seqs ...int) string {
	var out []string
	for _, s := range seqs {
		out = append(out, r.core.where(s))
	}
	return strings.Join(out, " ")
}

// trashIDs is what the registry knows about the members' bin items: "set -" in seq order.
func (r *opsRig) trashIDs() string {
	p := r.cur()
	if p == nil {
		return "<no pool>"
	}
	var out []string
	for _, m := range sortedBySeq(p.Members) {
		if m.TrashID != "" {
			out = append(out, "set")
		} else {
			out = append(out, "-")
		}
	}
	return strings.Join(out, " ")
}

// journalSummary is every entry as "kind:step states".
func (r *opsRig) journalSummary() string {
	var out []string
	for _, op := range r.journal.Ops() {
		out = append(out, string(op.Kind)+":"+stepStates(op))
	}
	return strings.Join(out, " | ")
}

func (r *opsRig) dirCommits() string {
	var out []string
	for _, c := range r.core.commits() {
		f := strings.Fields(c)
		if len(f) >= 2 {
			switch f[1] {
			case "dir-delete", "dir-rename", "trash-restore", "trash-purge", "mkdir":
				out = append(out, f[0]+" "+f[1])
			}
		}
	}
	return strings.Join(out, ", ")
}

func (r *opsRig) memberName(seq int) string {
	r.core.mu.Lock()
	defer r.core.mu.Unlock()
	return r.core.member(seq).name
}

// ---- the journal call that closes an entry without running it ----

func TestJournalCancelClosesStepsWithoutRunningThem(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	op := sampleOp(1, delStep(1, StepDone), delStep(2, StepPending))
	op.Pool = r.pool.ID
	if err := r.journal.Add(op); err != nil {
		t.Fatal(err)
	}
	if !r.journal.HasPending(r.pool.ID) || len(r.journal.Hides()) == 0 {
		t.Fatal("the entry must be pending and hiding")
	}
	// A match that selects nothing writes nothing and changes nothing.
	got, err := r.journal.Cancel(op.ID, 50, "", func(s Step) bool { return s.Action == ActDirDelete })
	if err != nil || got.Done() || got.Finished != 0 {
		t.Fatalf("no matching step: %+v %v", got, err)
	}
	got, err = r.journal.Cancel(op.ID, 77, "", nil)
	if err != nil || !got.Done() || got.Finished != 77 || got.Steps[1].Result != ResultCancelled || got.Steps[1].State != StepDone ||
		got.Steps[0].Result == ResultCancelled {
		t.Fatalf("cancel: %+v %v", got, err)
	}
	if r.journal.HasPending(r.pool.ID) || len(r.journal.Hides()) != 0 || got.Status() != OpDone {
		t.Fatal("a cancelled entry is finished and hides nothing")
	}
	// It is in the file, in the unchanged format, and nothing was run on a member.
	if disk := r.onDisk(); len(disk) != 1 || disk[0].Steps[1].Result != ResultCancelled || disk[0].Finished != 77 {
		t.Fatalf("on disk: %+v", disk)
	}
	if len(r.core.commits()) != 0 {
		t.Fatalf("a cancel must not touch a member: %v", r.core.commits())
	}
	if _, err := r.journal.Cancel(testID(0x999), 1, "", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown entry: %v", err)
	}
	// The directory-level actions are known, validated, and never hold up writes.
	if !KnownAction(ActDirDelete) || !DirLevel(ActTrashPurge) || DirLevel(ActFolderDelete) {
		t.Fatal("action classes")
	}
	bad := &Op{ID: testID(0x2), Kind: OpPoolPurge, Pool: r.pool.ID, Steps: []Step{{DirID: dirOf(1), Action: ActTrashPurge, State: StepPending}}}
	if err := r.journal.Add(bad); !errors.Is(err, ErrInvalidJournal) {
		t.Fatalf("a purge step without a bin item id must be refused: %v", err)
	}
	rename := &Op{ID: testID(0x3), Kind: OpPoolRename, Pool: r.pool.ID,
		Steps: []Step{{DirID: dirOf(1), Action: ActDirRename, Args: map[string]string{ArgName: "x"}, State: StepPending}}}
	if rename.Blocking() {
		t.Fatal("a pending member rename must not block writes")
	}
}

// ---- scheduled delete ----

func TestPoolDeleteBinsEveryMemberAndFreesTheName(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	seedShootA(r)
	res := r.del()
	if res.Pending != 0 || len(res.Ops) != 1 || res.Ops[0].Kind != OpPoolDelete || !res.Ops[0].Done() {
		t.Fatalf("delete: %+v", res)
	}
	p := r.cur()
	if p.State != StateDeleted || p.DeletedAt == nil || *p.DeletedAt != r.clock.Unix() {
		t.Fatalf("registry: %+v", p)
	}
	if r.where(1, 2) != "bin bin" || r.trashIDs() != "set set" || r.dirCommits() != "1 dir-delete, 2 dir-delete" {
		t.Fatalf("members: %s, registry %s, commits %s", r.where(1, 2), r.trashIDs(), r.dirCommits())
	}
	// The bin item ids in the registry are those of the steps.
	for i, s := range res.Ops[0].Steps {
		if m, _ := p.MemberByDirID(s.DirID); m.TrashID == "" || m.TrashID != s.TrashID || s.Hide == nil || *s.Hide != "" {
			t.Fatalf("step %d: %+v, member %+v", i, s, m)
		}
	}
	// The name is free at once, for a pool and for a plain directory.
	reg, _ := r.store.Snapshot()
	if reg.LivePoolByName("raw") != nil || reg.CheckNameFree("raw", nil, "") != nil {
		t.Fatal("the name of a deleted pool must be free")
	}
	if Unsettled(p) {
		t.Fatal("a deleted pool whose members are all binned is settled")
	}
	// Deleting again changes nothing.
	r.core.resetLog()
	again := r.del()
	if again.Pending != 0 || len(again.Ops) != 0 || r.dirCommits() != "" {
		t.Fatalf("second delete: %+v, commits %s", again, r.dirCommits())
	}
	// A pool that is not there.
	if _, err := r.life(func() (*LifecycleResult, error) { return r.eng.DeletePool(r.ctx(), testID(0xdead)) }); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown pool: %v", err)
	}
}

func TestPoolDeleteWithAMemberAwayHidesAtOnceAndCompletesOnReturn(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	seedShootA(r)
	r.core.setAway(2, true)
	res := r.del()
	// From the registry write on the pool is not live for anybody, whatever a member does.
	if p := r.cur(); p.State != StateDeleted {
		t.Fatalf("state: %s", p.State)
	}
	if res.Pending != 1 || r.where(1, 2) != "bin live" || r.trashIDs() != "set -" {
		t.Fatalf("delete with member 2 away: pending %d, %s, %s", res.Pending, r.where(1, 2), r.trashIDs())
	}
	op := r.journal.Ops()[0]
	if op.Status() != OpWaiting || stepStates(op) != "applied pending:unavailable" || op.Blocking() {
		t.Fatalf("entry: %s %s", op.Status(), stepStates(op))
	}
	if !Unsettled(r.cur()) {
		t.Fatal("a deleted pool with a member that is not binned yet is unsettled")
	}
	// The timer finds the store still away: nothing changes, nothing is written twice.
	r.core.resetLog()
	if sum := r.eng.Reconcile(r.ctx()); sum.Replayed != 0 || len(r.journal.Ops()) != 1 {
		t.Fatalf("store still away: %+v, %s", sum, r.journalSummary())
	}
	// A restart in between loses nothing.
	r.reopen()
	r.core.setAway(2, false)
	if sum := r.eng.Reconcile(r.ctx()); sum.Replayed != 1 || sum.Pending != 0 {
		t.Fatalf("store back: %+v, %s", sum, r.journalSummary())
	}
	if r.where(1, 2) != "bin bin" || r.trashIDs() != "set set" || Unsettled(r.cur()) {
		t.Fatalf("after the store returned: %s, %s", r.where(1, 2), r.trashIDs())
	}
}

func TestPoolDeleteSurvivesACrashBetweenTheRegistryAndTheJournal(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	// The daemon died after the registry write: the pool is deleted, no step was written.
	now := r.clock.Unix()
	if err := r.store.Update(func(reg *Registry) error {
		p := reg.Pool(r.pool.ID)
		p.State, p.DeletedAt = StateDeleted, &now
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r.reopen()
	if sum := r.eng.Reconcile(r.ctx()); sum.Replayed != 2 {
		t.Fatalf("the reconciler must write and run the steps the state asks for: %+v", sum)
	}
	if r.where(1, 2) != "bin bin" || r.trashIDs() != "set set" {
		t.Fatalf("members: %s %s", r.where(1, 2), r.trashIDs())
	}

	// The daemon died after a member took its dir-delete and before the journal said so: the
	// replay finds the directory in the bin and records its bin item.
	r2 := newOpsRig(t, 1, 2)
	r2.eng.Hook = func(point HookPoint, op *Op, step int) error {
		if point == HookAfterCommit && step == 0 {
			return errors.New("crash")
		}
		return nil
	}
	res, err := r2.life(func() (*LifecycleResult, error) { return r2.eng.DeletePool(r2.ctx(), r2.pool.ID) })
	if err != nil || res.Deferred == nil {
		t.Fatalf("interrupted delete: %+v %v", res, err)
	}
	if r2.where(1, 2) != "bin live" || r2.trashIDs() != "- -" {
		t.Fatalf("at the crash: %s %s", r2.where(1, 2), r2.trashIDs())
	}
	r2.reopen()
	if sum := r2.eng.Reconcile(r2.ctx()); sum.Pending != 0 {
		t.Fatalf("after the restart: %+v %s", sum, r2.journalSummary())
	}
	if r2.where(1, 2) != "bin bin" || r2.trashIDs() != "set set" {
		t.Fatalf("after the restart: %s %s (%s)", r2.where(1, 2), r2.trashIDs(), r2.journalSummary())
	}
	if n := strings.Count(r2.dirCommits(), "1 dir-delete"); n != 1 {
		t.Fatalf("member 1 must be deleted once: %s", r2.dirCommits())
	}
}

// ---- restore ----

func TestPoolRestoreCancelsAPendingDelete(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	seedShootA(r)
	r.core.setAway(2, true)
	r.del()
	r.core.resetLog()

	res, err := r.restore("")
	if err != nil || res.Deferred != nil {
		t.Fatalf("restore: %+v %v", res, err)
	}
	p := r.cur()
	if p.State != StateLive || p.DeletedAt != nil || r.trashIDs() != "- -" || r.where(1, 2) != "live live" {
		t.Fatalf("after the restore: %+v, %s, %s", p, r.trashIDs(), r.where(1, 2))
	}
	// Member 2 was never binned: its delete step is cancelled, not run. Member 1 is restored.
	if got := r.journalSummary(); got != "pool_delete:applied cancelled | pool_restore:applied" {
		t.Fatalf("journal: %s", got)
	}
	if got := r.dirCommits(); got != "1 trash-restore" {
		t.Fatalf("commits: %s", got)
	}
	// The store returns: nothing is deleted after all, and the pool serves everything.
	r.core.setAway(2, false)
	r.core.resetLog()
	if sum := r.eng.Reconcile(r.ctx()); sum.Replayed != 0 || r.dirCommits() != "" {
		t.Fatalf("after the store returned: %+v, commits %s", sum, r.dirCommits())
	}
	if got := r.names("shoot-a"); got != "sub/ IMG_1.CR3 IMG_2.CR3" {
		t.Fatalf("the restored pool: %s", got)
	}
	r.locked(func() {
		if err := r.eng.WriteGate(r.ctx(), r.cur()); err != nil {
			t.Fatalf("a restored pool takes writes: %v", err)
		}
	})
	// Only a deleted pool can be restored.
	if _, err := r.restore(""); !errors.Is(err, ErrPoolState) {
		t.Fatalf("restore of a live pool: %v", err)
	}
}

func TestPoolRestoreNeverRunsADeleteStepOfALivePool(t *testing.T) {
	// The registry says live while the journal still holds a delete step (the daemon died
	// between the two writes of a restore). The step must never run.
	r := newOpsRig(t, 1, 2)
	whole := ""
	stale := &Op{ID: testID(0x51), Kind: OpPoolDelete, Pool: r.pool.ID, Created: 1,
		Steps: []Step{{DirID: dirOf(2), Action: ActDirDelete, Hide: &whole, State: StepPending}}}
	if err := r.journal.Add(stale); err != nil {
		t.Fatal(err)
	}
	if _, err := r.eng.ReconcilePool(r.ctx(), r.pool.ID, true); err != nil {
		t.Fatal(err)
	}
	if s := r.journal.Ops()[0].Steps[0]; s.State != StepPending || s.ErrorCode != StepErrPoolState || r.where(2) != "live" {
		t.Fatalf("a delete step of a live pool must wait: %+v, member %s", s, r.where(2))
	}
	if r.journal.Ops()[0].Status() != OpWaiting {
		t.Fatalf("it is waiting, not stuck: %s", r.journal.Ops()[0].Status())
	}
	// Converge closes it.
	if _, err := r.eng.Converge(r.ctx(), r.pool.ID, nil); err != nil {
		t.Fatal(err)
	}
	if got := r.journalSummary(); got != "pool_delete:cancelled" || r.dirCommits() != "" || r.where(2) != "live" {
		t.Fatalf("after converge: %s, commits %s", got, r.dirCommits())
	}
}

func TestPoolRestoreWithAMemberAwayIsServedDegradedAndReadOnly(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	seedShootA(r)
	r.del()
	r.core.setAway(2, true)

	res, err := r.restore("")
	if err != nil || res.Pending != 1 {
		t.Fatalf("restore with member 2 away: %+v %v", res, err)
	}
	p := r.cur()
	if p.State != StateLive || r.where(1, 2) != "live bin" || r.trashIDs() != "- set" {
		t.Fatalf("after the restore: %s, %s, %s", p.State, r.where(1, 2), r.trashIDs())
	}
	if got := ActiveMembers(p.Members); len(got) != 1 || got[0].Seq != 1 || len(BinnedMembers(p.Members)) != 1 {
		t.Fatalf("serving members: %+v", got)
	}
	// It is served from the member that is back, and takes no write until the other one is.
	r.pool = p
	if got := r.names("shoot-a"); got != "sub/ IMG_1.CR3" {
		t.Fatalf("degraded listing: %s", got)
	}
	r.locked(func() {
		if err := r.eng.WriteGate(r.ctx(), r.cur()); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("a write while a member is still in the bin: %v", err)
		}
	})
	if op := r.journal.Pending(p.ID); len(op) != 1 || op[0].Kind != OpPoolRestore || op[0].Status() != OpWaiting {
		t.Fatalf("pending restore: %s", r.journalSummary())
	}
	// A request does not hammer the core while the store is away.
	r.core.resetLog()
	for i := 0; i < 5; i++ {
		r.eng.BeforeRequest(r.ctx(), p.ID)
	}
	if got := r.dirCommits(); got != "" {
		t.Fatalf("the restore was retried on every request: %s", got)
	}
	// The store returns: the next request (after the pause) restores the member, and the pool
	// is whole and writable again.
	r.core.setAway(2, false)
	r.clock = r.clock.Add(2 * DefaultRetryAfter)
	r.eng.BeforeRequest(r.ctx(), p.ID)
	if r.where(1, 2) != "live live" || r.trashIDs() != "- -" {
		t.Fatalf("after the store returned: %s %s (%s)", r.where(1, 2), r.trashIDs(), r.journalSummary())
	}
	r.pool = r.cur()
	if got := r.names("shoot-a"); got != "sub/ IMG_1.CR3 IMG_2.CR3" {
		t.Fatalf("whole listing: %s", got)
	}
	r.locked(func() {
		if err := r.eng.WriteGate(r.ctx(), r.cur()); err != nil {
			t.Fatalf("writes after the restore finished: %v", err)
		}
	})
}

func TestPoolRestoreNeverTakesANameThatIsInUse(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	r.del()
	// The name was reused by a new pool while this one was in the bin.
	other, _ := NewPool(testID(0xb), "raw", 5, DefaultSettings())
	if err := r.store.Update(func(reg *Registry) error { return reg.Add(other) }); err != nil {
		t.Fatalf("name reuse while a delete is in the bin: %v", err)
	}
	_, err := r.restore("")
	var clash *NameClashError
	if !errors.As(err, &clash) || clash.With != "pool" || clash.PoolID != other.ID {
		t.Fatalf("restore under a name a pool uses: %v", err)
	}
	if p := r.cur(); p.State != StateDeleted || r.where(1, 2) != "bin bin" {
		t.Fatal("a refused restore must change nothing")
	}
	// A plain directory with the name is in the way just the same.
	if _, err := r.restore("photos", "docs", "photos"); !errors.As(err, &clash) || clash.With != "directory" {
		t.Fatalf("restore under a name a directory uses: %v", err)
	}
	if _, err := r.restore("bad/name"); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("invalid name: %v", err)
	}
	// Under another name it comes back, and the members learn the new name.
	fallback := FallbackName("raw", r.pool.ID)
	res, err := r.restore(fallback)
	if err != nil || res.OldName != "raw" || res.Pool.Name != fallback || res.Pool.State != StateLive {
		t.Fatalf("restore under the fallback name: %+v %v", res, err)
	}
	for _, seq := range []int{1, 2} {
		want, _ := MemberDirName(r.pool.ID, seq, fallback)
		if got := r.memberName(seq); got != want {
			t.Fatalf("member %d is named %q, want %q", seq, got, want)
		}
	}
	if reg, _ := r.store.Snapshot(); reg.Validate() != nil {
		t.Fatal("registry invalid")
	}
}

// ---- permanent delete ----

func TestPoolPurgeRemovesTheMembersAndThenTheRegistryEntry(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	seedShootA(r)
	// Only a deleted pool can be purged.
	if _, err := r.purge(); !errors.Is(err, ErrPoolState) {
		t.Fatalf("purge of a live pool: %v", err)
	}
	r.del()
	// A folder delete that was pending for the pool is closed with it.
	stale := sampleOp(0x61, delStep(2, StepPending))
	stale.Pool = r.pool.ID
	if err := r.journal.Add(stale); err != nil {
		t.Fatal(err)
	}
	r.core.resetLog()
	res, err := r.purge()
	if err != nil || !res.Removed || res.Pool != nil || res.Pending != 0 {
		t.Fatalf("purge: %+v %v", res, err)
	}
	if r.cur() != nil || r.where(1, 2) != "purged purged" || r.dirCommits() != "1 trash-purge, 2 trash-purge" {
		t.Fatalf("after the purge: pool %v, %s, commits %s", r.cur(), r.where(1, 2), r.dirCommits())
	}
	if r.journal.HasPending(r.pool.ID) {
		t.Fatalf("nothing may stay pending for a pool that is gone: %s", r.journalSummary())
	}
	for _, op := range r.journal.Ops() {
		if op.ID == stale.ID && op.Steps[0].Result != ResultMemberGone {
			t.Fatalf("the stale entry: %+v", op.Steps[0])
		}
	}
	if _, err := r.purge(); !errors.Is(err, ErrNotFound) {
		t.Fatalf("purge of a pool that is gone: %v", err)
	}
}

func TestPoolPurgeKeepsPendingStepsForMembersThatAreAway(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	r.core.setAway(2, true)
	r.del() // member 2 never reached the bin
	res, err := r.purge()
	if err != nil || res.Removed || res.Pending != 1 {
		t.Fatalf("purge with member 2 away: %+v %v", res, err)
	}
	if p := r.cur(); p == nil || p.State != StatePurging || r.where(1, 2) != "purged live" {
		t.Fatalf("while member 2 is away: %+v %s", p, r.where(1, 2))
	}
	if !Unsettled(r.cur()) {
		t.Fatal("a pool being purged is unsettled")
	}
	// A purging pool cannot be restored or deleted again.
	if _, err := r.restore(""); !errors.Is(err, ErrPoolState) {
		t.Fatalf("restore while purging: %v", err)
	}
	if _, err := r.life(func() (*LifecycleResult, error) { return r.eng.DeletePool(r.ctx(), r.pool.ID) }); !errors.Is(err, ErrPoolState) {
		t.Fatalf("delete while purging: %v", err)
	}
	// A purge step that fails for another reason stays pending, too.
	r.core.setAway(2, false)
	r.core.member(2).failAlways["trash-purge"] = errFakeBroken
	r.reopen()
	r.eng.Reconcile(r.ctx())
	if p := r.cur(); p == nil || r.where(2) != "bin" {
		t.Fatalf("with a failing purge: %+v %s (%s)", p, r.where(2), r.journalSummary())
	}
	delete(r.core.member(2).failAlways, "trash-purge")
	r.eng.Reconcile(r.ctx())
	if r.cur() != nil || r.where(1, 2) != "purged purged" || r.journal.HasPending(r.pool.ID) {
		t.Fatalf("after the store returned: pool %v, %s, %s", r.cur(), r.where(1, 2), r.journalSummary())
	}
}

func TestConvergeDecidesNothingOnACatalogThatIsNotUsable(t *testing.T) {
	// STATE was lost and nothing is promoted yet: the members are not in the catalog. A pool
	// that is being purged must not be taken for finished, and nothing else is touched.
	r := newOpsRig(t, 1, 2)
	r.del()
	if err := r.store.Update(func(reg *Registry) error { reg.Pool(r.pool.ID).State = StatePurging; return nil }); err != nil {
		t.Fatal(err)
	}
	r.core.catalogUnusable = true
	for _, m := range r.core.members {
		m.gone = true
	}
	r.core.resetLog()
	res, err := r.eng.Converge(r.ctx(), r.pool.ID, nil)
	if err != nil || res.Removed || res.Skipped == "" || r.cur() == nil || len(r.core.commits()) != 0 {
		t.Fatalf("unusable catalog: %+v %v", res, err)
	}
	// A catalog that cannot be read at all is an error, and nothing changes either.
	r.core.catalogErr = errFakeBroken
	if _, err := r.eng.Converge(r.ctx(), r.pool.ID, nil); err == nil || r.cur() == nil {
		t.Fatalf("unreadable catalog: %v", err)
	}
	// Once the catalog is usable again and the members are really gone, the purge finishes.
	r.core.catalogErr, r.core.catalogUnusable = nil, false
	if res, err := r.eng.Converge(r.ctx(), r.pool.ID, nil); err != nil || !res.Removed || r.cur() != nil {
		t.Fatalf("usable catalog: %+v %v", res, err)
	}
}

// ---- rename ----

func TestPoolRename(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	seedShootA(r)
	other, _ := NewPool(testID(0xb), "scans", 5, DefaultSettings())
	if err := r.store.Update(func(reg *Registry) error { return reg.Add(other) }); err != nil {
		t.Fatal(err)
	}
	rename := func(name string, plain ...string) (*LifecycleResult, error) {
		return r.life(func() (*LifecycleResult, error) { return r.eng.RenamePool(r.ctx(), r.pool.ID, name, plain) })
	}
	// The namespace is shared with pools and with plain directories.
	var clash *NameClashError
	if _, err := rename("scans"); !errors.As(err, &clash) || clash.With != "pool" {
		t.Fatalf("rename to the name of a pool: %v", err)
	}
	if _, err := rename("docs", "docs", ".okdisk-pool/x/1/y"); !errors.As(err, &clash) || clash.With != "directory" {
		t.Fatalf("rename to the name of a directory: %v", err)
	}
	if _, err := rename("a/b"); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("invalid name: %v", err)
	}
	if r.cur().Name != "raw" || len(r.journal.Ops()) != 0 || len(r.core.commits()) != 0 {
		t.Fatal("a refused rename must change nothing")
	}
	// To its own name: nothing happens.
	if res, err := rename("raw"); err != nil || len(res.Ops) != 0 {
		t.Fatalf("rename to the same name: %+v %v", res, err)
	}
	res, err := rename("photos", "docs")
	if err != nil || res.Deferred != nil || res.OldName != "raw" || res.Pool.Name != "photos" || res.Pending != 0 {
		t.Fatalf("rename: %+v %v", res, err)
	}
	if got := r.journalSummary(); got != "pool_rename:applied applied" {
		t.Fatalf("journal: %s", got)
	}
	for _, seq := range []int{1, 2} {
		want, _ := MemberDirName(r.pool.ID, seq, "photos")
		if got := r.memberName(seq); got != want {
			t.Fatalf("member %d is named %q, want %q", seq, got, want)
		}
	}
	// Nothing about the files changed.
	r.pool = r.cur()
	if got := r.names("shoot-a"); got != "sub/ IMG_1.CR3 IMG_2.CR3" {
		t.Fatalf("listing after the rename: %s", got)
	}
	// A pool that is not live cannot be renamed.
	r.del()
	if _, err := rename("again"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rename of a deleted pool: %v", err)
	}
}

func TestPoolRenameWithAMemberAwayStaysPendingAndBlocksNothing(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	seedShootA(r)
	r.core.setAway(2, true)
	rename := func(name string) *LifecycleResult {
		return r.mustLife("rename", func() (*LifecycleResult, error) { return r.eng.RenamePool(r.ctx(), r.pool.ID, name, nil) })
	}
	res := rename("photos")
	if res.Pool.Name != "photos" || res.Pending != 1 || res.Ops[0].Status() != OpWaiting {
		t.Fatalf("rename with member 2 away: %+v", res)
	}
	old, _ := MemberDirName(r.pool.ID, 2, "raw")
	if r.memberName(2) != old {
		t.Fatal("member 2 cannot have been renamed")
	}
	// The pool is served and written under its new name meanwhile.
	r.locked(func() {
		if err := r.eng.WriteGate(r.ctx(), r.cur()); err != nil {
			t.Fatalf("a pending member rename must not hold up writes: %v", err)
		}
	})
	// A second rename replaces the first: one rename of member 2, to the last name.
	res = rename("pictures")
	if got := r.journalSummary(); got != "pool_rename:applied cancelled | pool_rename:applied pending:unavailable" {
		t.Fatalf("journal after the second rename: %s", got)
	}
	r.core.setAway(2, false)
	r.core.resetLog()
	if sum := r.eng.Reconcile(r.ctx()); sum.Replayed != 1 || sum.Pending != 0 {
		t.Fatalf("store back: %+v", sum)
	}
	want, _ := MemberDirName(r.pool.ID, 2, "pictures")
	if r.memberName(2) != want || r.dirCommits() != "2 dir-rename" {
		t.Fatalf("member 2: %q, commits %s", r.memberName(2), r.dirCommits())
	}
	_ = res
}

// ---- add a disk ----

func TestPoolAddMember(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	seedShootA(r)
	stores := []StoreInfo{
		{ID: testID(0x5001), Online: true, FSDev: 1, HasFSDev: true},
		{ID: testID(0x5002), Online: true, FSDev: 2, HasFSDev: true},
		{ID: testID(0x5003), Online: true, FSDev: 3, HasFSDev: true},
		{ID: testID(0x5004), Online: false, FSDev: 4, HasFSDev: true},
		{ID: testID(0x5005), Online: true, FSDev: 2, HasFSDev: true}, // the filesystem of member 2
	}
	add := func(store string, allowShared bool) (*LifecycleResult, error) {
		return r.life(func() (*LifecycleResult, error) {
			return r.eng.AddMember(r.ctx(), r.pool.ID, AddMemberRequest{StoreID: store, Stores: stores, AllowSharedFilesystem: allowShared})
		})
	}
	for name, tc := range map[string]struct {
		store string
		want  error
	}{
		"malformed id":       {"nope", ErrInvalidArgument},
		"unregistered store": {testID(0x5099), ErrNotFound},
		"offline store":      {testID(0x5004), ErrUnavailable},
		"store has a member": {testID(0x5001), ErrInvalidArgument},
		"same filesystem":    {testID(0x5005), ErrInsufficientStores},
	} {
		if _, err := add(tc.store, false); !errors.Is(err, tc.want) {
			t.Fatalf("%s: %v, want %v", name, err, tc.want)
		}
	}
	if p := r.cur(); len(p.Members) != 2 || p.NextSeq != 3 || r.dirCommits() != "" {
		t.Fatalf("refusals must change nothing: %+v, commits %s", p, r.dirCommits())
	}

	res, err := add(testID(0x5003), false)
	if err != nil || res.Member.Seq != 3 || res.Member.DirID != dirOf(3) || len(res.Warnings) != 0 {
		t.Fatalf("add: %+v %v", res, err)
	}
	p := r.cur()
	if len(p.Members) != 3 || p.NextSeq != 4 || r.dirCommits() != "3 mkdir" {
		t.Fatalf("after the add: %+v, commits %s", p, r.dirCommits())
	}
	if want, _ := MemberDirName(p.ID, 3, "raw"); r.memberName(3) != want || r.core.member(3).store != testID(0x5003) {
		t.Fatalf("the new member: %q on %s", r.memberName(3), r.core.member(3).store)
	}
	// No data moved, and the new member takes part in serving and placement.
	r.pool = p
	if got := r.names("shoot-a"); got != "sub/ IMG_1.CR3 IMG_2.CR3" || r.core.tree(3) != "" {
		t.Fatalf("after the add: %s, member 3 holds %q", got, r.core.tree(3))
	}

	// With the testing switch a shared filesystem is a warning.
	res, err = add(testID(0x5005), true)
	if err != nil || res.Member.Seq != 4 || len(res.Warnings) != 1 || res.Warnings[0].Code != "stores_share_filesystem" {
		t.Fatalf("add on a shared filesystem: %+v %v", res, err)
	}

	// A mkdir that fails burns its seq and registers nothing.
	stores = append(stores, StoreInfo{ID: testID(0x5006), Online: true, FSDev: 6, HasFSDev: true})
	r.core.createErr = errFakeBroken
	if _, err := add(testID(0x5006), false); !errors.Is(err, errFakeBroken) {
		t.Fatalf("failing mkdir: %v", err)
	}
	if p := r.cur(); len(p.Members) != 4 || p.NextSeq != 6 {
		t.Fatalf("after a failed mkdir: %d members, next_seq %d", len(p.Members), p.NextSeq)
	}
	r.core.createErr = nil
	if res, err := add(testID(0x5006), false); err != nil || res.Member.Seq != 6 {
		t.Fatalf("add after a failed one: %+v %v", res, err)
	}
	// Only a live pool grows.
	r.del()
	if _, err := add(testID(0x5003), false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("add to a deleted pool: %v", err)
	}
}

// ---- the bin of a live pool ----

func TestBinGroupsLinkTheItemsOfOneOperation(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	seedShootA(r)
	res, err := r.deleteFolder("shoot-a")
	if err != nil {
		t.Fatal(err)
	}
	ids := res.Op.TrashIDs()
	groups := r.bin.Groups()
	if len(ids) != 2 || len(groups) != 1 || groups[0].ID != res.Op.ID || groups[0].Pool != r.pool.ID || groups[0].Path != "shoot-a" ||
		groups[0].Kind != OpFolderDelete || len(groups[0].Items) != 2 {
		t.Fatalf("group: %+v, bin items %v", groups, ids)
	}
	if g := r.bin.ByTrashID(ids[1]); g == nil || g.ID != res.Op.ID || r.bin.Get(res.Op.ID) == nil || r.bin.ByTrashID(testID(1)) != nil {
		t.Fatal("lookup by bin item")
	}
	// The link survives a restart and does not depend on the journal's history.
	r.reopen()
	if g := r.bin.Get(res.Op.ID); g == nil || len(g.Items) != 2 {
		t.Fatalf("after a reload: %+v", g)
	}
	// A folder that lives on one member only makes one item and needs no group.
	if _, err := r.deleteFolder("shoot-b"); err != nil {
		t.Fatal(err)
	}
	if len(r.bin.Groups()) != 1 {
		t.Fatalf("a single item must not make a group: %+v", r.bin.Groups())
	}
	// A daemon that died before the link was written finds it again from the journal.
	fresh := NewBinGroups(BinGroupsPath(t.TempDir()), nil)
	if err := fresh.Load(); err != nil {
		t.Fatal(err)
	}
	if err := fresh.Sync(r.journal.Ops()); err != nil || len(fresh.Groups()) != 1 || len(fresh.Groups()[0].Items) != 2 {
		t.Fatalf("sync from the journal: %+v %v", fresh.Groups(), err)
	}
	// Items that left the bin are forgotten; an empty group goes.
	if err := r.bin.RemoveItems(ids[:1]); err != nil || len(r.bin.Get(res.Op.ID).Items) != 1 {
		t.Fatal("remove one item")
	}
	if err := r.bin.Prune(func(*BinGroup, BinGroupItem) bool { return false }); err != nil || len(r.bin.Groups()) != 0 {
		t.Fatal("prune")
	}
	// A file that cannot be used is never overwritten.
	bad := NewBinGroups(BinGroupsPath(t.TempDir()), nil)
	writeFile(t, bad.Path(), `{"version": 9}`)
	if err := bad.Load(); !errors.Is(err, ErrBinGroupsCorrupt) {
		t.Fatalf("corrupt file: %v", err)
	}
	if err := bad.Record(res.Op); !errors.Is(err, ErrBinGroupsNotLoaded) {
		t.Fatalf("record on a corrupt file: %v", err)
	}
	if got := readFile(t, bad.Path()); got != `{"version": 9}` {
		t.Fatalf("the corrupt file was changed: %s", got)
	}
}

func (r *opsRig) groupItems(opID string) []BinItem {
	r.t.Helper()
	g := r.bin.Get(opID)
	if g == nil {
		r.t.Fatalf("no bin group %s", opID)
	}
	var items []BinItem
	for _, it := range g.Items {
		items = append(items, BinItem{DirID: it.DirID, TrashID: it.TrashID, Path: g.Path, Kind: KindFolder})
	}
	return items
}

func (r *opsRig) restoreItems(items []BinItem, opID string) ([]string, error) {
	var got []string
	var err error
	r.locked(func() { got, err = r.eng.RestoreBinItems(r.ctx(), r.cur(), items, opID) })
	return got, err
}

func TestBinRestoreOfAGroupChecksAllMembersFirst(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	seedShootA(r)
	before1, before2 := r.core.tree(1), r.core.tree(2)
	res, err := r.deleteFolder("shoot-a")
	if err != nil {
		t.Fatal(err)
	}
	items := r.groupItems(res.Op.ID)

	// Something took the name meanwhile, on the other member than the one an item belongs to:
	// every item alone could be restored into its own member, and the pool would hold the path
	// twice. The check across all members refuses.
	r.core.put(2, "shoot-a")
	if _, err := r.restoreItems(items[:1], ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("restore over a file on another member: %v", err)
	}
	delete(r.core.member(2).files, "shoot-a")
	r.core.put(1, "shoot-a/new.jpg") // a new folder of that name
	if _, err := r.restoreItems(items, res.Op.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("restore over a folder: %v", err)
	}
	delete(r.core.member(1).files, "shoot-a/new.jpg")
	delete(r.core.member(1).folders, "shoot-a")
	// A member that holds one of the items is away: nothing is restored.
	r.core.setAway(2, true)
	if got, err := r.restoreItems(items, res.Op.ID); !errors.Is(err, ErrUnavailable) || len(got) != 0 {
		t.Fatalf("restore with a holder away: %v %v", got, err)
	}
	if r.core.tree(1) == before1 {
		t.Fatal("nothing may have been restored yet")
	}
	r.core.setAway(2, false)

	got, err := r.restoreItems(items, res.Op.ID)
	if err != nil || len(got) != 2 {
		t.Fatalf("restore of the group: %v %v", got, err)
	}
	if r.core.tree(1) != before1 || r.core.tree(2) != before2 {
		t.Fatalf("after the restore:\n 1: %s\n 2: %s", r.core.tree(1), r.core.tree(2))
	}
	if r.bin.Get(res.Op.ID) != nil {
		t.Fatal("a restored group must be forgotten")
	}
}

func TestBinRestoreCancelsThePendingPartOfAFolderDelete(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	seedShootA(r)
	before1, before2 := r.core.tree(1), r.core.tree(2)
	r.core.setAway(2, true)
	res, err := r.deleteFolder("shoot-a")
	if err != nil || res.Pending() != 1 {
		t.Fatalf("delete with member 2 away: %+v %v", res, err)
	}
	// One item so far; the group exists because a second one is owed.
	items := r.groupItems(res.Op.ID)
	if len(items) != 1 {
		t.Fatalf("items: %+v", items)
	}
	got, err := r.restoreItems(items, res.Op.ID)
	if err != nil || len(got) != 1 {
		t.Fatalf("restore: %v %v", got, err)
	}
	// The part on member 2 was never removed. Its step is cancelled, so it is neither hidden
	// nor deleted when the store returns: the whole folder is back.
	if got := r.journalSummary(); got != "folder_delete:applied cancelled" {
		t.Fatalf("journal: %s", got)
	}
	r.core.setAway(2, false)
	r.core.resetLog()
	r.eng.Reconcile(r.ctx())
	if len(r.core.commits()) != 0 || r.core.tree(1) != before1 || r.core.tree(2) != before2 {
		t.Fatalf("after the store returned: commits %v\n 1: %s\n 2: %s", r.core.commits(), r.core.tree(1), r.core.tree(2))
	}
	if got := r.names("shoot-a"); got != "sub/ IMG_1.CR3 IMG_2.CR3" {
		t.Fatalf("listing: %s", got)
	}

	// Purging a row removes its items and forgets the group.
	res, err = r.deleteFolder("shoot-a")
	if err != nil {
		t.Fatal(err)
	}
	var purged []string
	r.locked(func() { purged, err = r.eng.PurgeBinItems(r.ctx(), r.cur(), r.groupItems(res.Op.ID)) })
	if err != nil || len(purged) != 2 || len(r.core.items) != 0 || r.bin.Get(res.Op.ID) != nil {
		t.Fatalf("purge of the group: %v %v, items left %d", purged, err, len(r.core.items))
	}
}

// ---- registry rebuild ----

func TestRebuildRegistryFromTheCatalog(t *testing.T) {
	a, b, c, d, e := testID(0xa1), testID(0xb2), testID(0xc3), testID(0xd4), testID(0xe5)
	name := func(pool string, seq int, n string) string {
		return MemberName{PoolID: pool, Seq: seq, PoolName: n}.String()
	}
	dirs := []CatalogDir{
		{ID: testID(0x1), Name: "docs", Generation: 9},
		// a: live; the rename to "photos" reached member 2 only, which has the newest commit
		{ID: testID(0x11), Name: name(a, 1, "raw"), Generation: 4, State: "ok"},
		{ID: testID(0x12), Name: name(a, 2, "photos"), Generation: 7, State: "ok"},
		{ID: testID(0x15), Name: name(a, 5, "raw"), Generation: 2, State: "ok"},
		// b: every member in the bin
		{ID: testID(0x21), Name: name(b, 1, "old"), Bin: true, TrashID: testID(0x7001), Generation: 3, DeletedAt: 100},
		{ID: testID(0x22), Name: name(b, 2, "old"), Bin: true, TrashID: testID(0x7002), Generation: 5, DeletedAt: 140},
		// c: mixed
		{ID: testID(0x31), Name: name(c, 1, "mixed"), Generation: 3, State: "ok"},
		{ID: testID(0x32), Name: name(c, 2, "mixed"), Bin: true, TrashID: testID(0x7003), Generation: 6, DeletedAt: 150},
		// d: a single live member, what a failed creation can leave behind
		{ID: testID(0x41), Name: name(d, 1, "half"), Generation: 1, State: "ok"},
		// e: purged members are not rebuilt
		{ID: testID(0x51), Name: name(e, 1, "gone"), Purged: true},
		// not a member name
		{ID: testID(0x61), Name: ".okdisk-pool/whatever", Generation: 1},
	}
	reg, notes := RebuildRegistry(dirs, 1000)
	if err := reg.Validate(); err != nil {
		t.Fatalf("the rebuilt registry must be valid: %v", err)
	}
	if len(reg.Pools) != 4 || reg.Pool(e) != nil {
		t.Fatalf("pools: %d", len(reg.Pools))
	}
	pa := reg.Pool(a)
	if pa.State != StateLive || pa.Name != "photos" || pa.NextSeq != 6 || len(pa.Members) != 3 || pa.Created != 1000 ||
		pa.Settings != DefaultSettings() || pa.Members[2].Seq != 5 || pa.Members[2].DirID != testID(0x15) {
		t.Fatalf("pool a: %+v", pa)
	}
	pb := reg.Pool(b)
	if pb.State != StateDeleted || pb.DeletedAt == nil || *pb.DeletedAt != 140 || pb.Members[0].TrashID != testID(0x7001) || pb.Members[1].TrashID != testID(0x7002) {
		t.Fatalf("pool b: %+v", pb)
	}
	pc := reg.Pool(c)
	if pc.State != StateNeedsReview || pc.Name != "mixed" || pc.Members[0].TrashID != "" || pc.Members[1].TrashID != testID(0x7003) {
		t.Fatalf("mixed bin state must give needs_review: %+v", pc)
	}
	if pd := reg.Pool(d); pd.State != StateNeedsReview {
		t.Fatalf("a single member must be reviewed: %+v", pd)
	}
	joined := fmt.Sprint(notes)
	for _, want := range []string{"needs review: 1 members are live and 1 are in the bin", "not a member name", `rebuilt "photos" as live with 3 members`} {
		if !strings.Contains(joined, want) {
			t.Fatalf("notes lack %q: %s", want, joined)
		}
	}
	// Deterministic, and empty for a catalog without members.
	again, _ := RebuildRegistry(dirs, 1000)
	x, _ := Encode(reg)
	y, _ := Encode(again)
	if string(x) != string(y) {
		t.Fatal("rebuild is not deterministic")
	}
	if empty, _ := RebuildRegistry(dirs[:1], 1); len(empty.Pools) != 0 {
		t.Fatal("no members, no pools")
	}
	// Two pools that would be live under one name: the second needs a decision.
	twins := []CatalogDir{
		{ID: testID(0x11), Name: name(a, 1, "same"), Generation: 1}, {ID: testID(0x12), Name: name(a, 2, "same"), Generation: 1},
		{ID: testID(0x21), Name: name(b, 1, "same"), Generation: 1}, {ID: testID(0x22), Name: name(b, 2, "same"), Generation: 1},
	}
	reg, _ = RebuildRegistry(twins, 1)
	if reg.Validate() != nil || reg.Pool(a).State != StateLive || reg.Pool(b).State != StateNeedsReview {
		t.Fatalf("twins: %+v %+v", reg.Pool(a), reg.Pool(b))
	}
}

// ---- capacity ----

func TestPoolCapacityNumbers(t *testing.T) {
	const g = int64(1) << 30
	members := []MemberCapacity{
		// plenty of room; one upload is limited to 20 GiB by the staging budget
		{Seq: 1, OK: true, Usable: true, StoreAvailableBytes: 30 * g, TotalBytes: 100 * g, FreeBytes: 40 * g, AvailableBytes: 20 * g,
			TotalFiles: 1000, FreeFiles: 400, AvailableFiles: 300},
		// the largest member
		{Seq: 2, OK: true, Usable: true, StoreAvailableBytes: 80 * g, TotalBytes: 500 * g, FreeBytes: 90 * g, AvailableBytes: 85 * g,
			TotalFiles: 5000, FreeFiles: 900, AvailableFiles: 800},
		// its store is away: no answer, no room
		{Seq: 3, OK: false, StoreAvailableBytes: 999 * g, TotalBytes: 999 * g, AvailableBytes: 999 * g},
		// less than the reserve is left
		{Seq: 4, OK: true, Usable: true, StoreAvailableBytes: g / 2, TotalBytes: 10 * g, FreeBytes: g / 2, AvailableBytes: g / 2, TotalFiles: 10, FreeFiles: 5, AvailableFiles: 5},
		// a read-only store: counted in the totals, takes nothing
		{Seq: 5, OK: true, Usable: false, StoreAvailableBytes: 50 * g, TotalBytes: 60 * g, FreeBytes: 50 * g, TotalFiles: 100, FreeFiles: 50},
		// online, but the core allows no write (staging area full)
		{Seq: 6, OK: true, Usable: true, StoreAvailableBytes: 70 * g, TotalBytes: 70 * g, FreeBytes: 70 * g, TotalFiles: 100, FreeFiles: 50},
	}
	c := PoolCapacity(members, g)
	want := Capacity{
		TotalBytes: 740 * g, FreeBytes: 250*g + g/2,
		TotalFiles: 6210, FreeFiles: 1405, AvailableFiles: 1105,
		// (30-1) + (80-1) + 0 GiB; members 3, 5 and 6 add nothing
		AvailableBytes: 108 * g,
		// member 2 has the most room: 79 GiB after the reserve, and the core allows 85
		LargestFileBytes: 79 * g,
		Members:          6, MembersAvailable: 3,
	}
	if c != want {
		t.Fatalf("capacity:\n got %+v\nwant %+v", c, want)
	}
	// One upload is never larger than the core allows into the member.
	members[1].AvailableBytes = 10 * g
	if c := PoolCapacity(members, g); c.LargestFileBytes != 20*g || c.AvailableBytes != 108*g {
		t.Fatalf("with a per-upload limit: %+v", c)
	}
	if c := PoolCapacity(nil, g); c != (Capacity{}) {
		t.Fatalf("no members: %+v", c)
	}
	// Sums saturate instead of wrapping.
	big := []MemberCapacity{
		{OK: true, Usable: true, StoreAvailableBytes: maxInt63, AvailableBytes: maxInt63, AvailableFiles: 1, TotalBytes: maxInt63},
		{OK: true, Usable: true, StoreAvailableBytes: maxInt63, AvailableBytes: maxInt63, AvailableFiles: 1, TotalBytes: maxInt63},
	}
	if c := PoolCapacity(big, 0); c.AvailableBytes != maxInt63 || c.TotalBytes != maxInt63 || c.LargestFileBytes != maxInt63 {
		t.Fatalf("saturation: %+v", c)
	}
}

// ---- pool check ----

func TestCheckReportsTheProblemsOfTheNewStates(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	n1, _ := r.pool.MemberDirName(1)
	n2, _ := r.pool.MemberDirName(2)
	store := testID(0x5001)
	run := func(reg *Registry, ops []*Op, dirs ...CatalogDir) string {
		t.Helper()
		rep, err := Check(CheckInput{Registry: reg, Dirs: dirs, Ops: ops})
		if err != nil {
			t.Fatal(err)
		}
		return findingSummary(rep)
	}
	live, _ := r.store.Snapshot()

	// A healthy live pool.
	if got := run(live, nil, CatalogDir{ID: dirOf(1), Name: n1, State: "ok", Stores: []string{store}},
		CatalogDir{ID: dirOf(2), Name: n2, State: "ok", Stores: []string{testID(0x5002)}}); got != "" {
		t.Fatalf("healthy: %s", got)
	}
	// A member that is partial after a rebuild, a stale name, two members on one store, and a
	// plain directory with the pool's name.
	stale, _ := MemberDirName(r.pool.ID, 2, "old-name")
	got := run(live, nil,
		CatalogDir{ID: dirOf(1), Name: n1, State: "partial", Stores: []string{store}},
		CatalogDir{ID: dirOf(2), Name: stale, State: "ok", Stores: []string{store}},
		CatalogDir{ID: testID(0x900), Name: "raw", State: "ok"})
	if got != "name_clash; member_unhealthy [1]; member_name_stale [2]; members_share_store [1 2]" {
		t.Fatalf("live pool problems: %s", got)
	}
	// A rename that is on its way to the member is not a finding.
	pendingRename := []*Op{{ID: testID(0x71), Kind: OpPoolRename, Pool: r.pool.ID,
		Steps: []Step{{DirID: dirOf(2), Action: ActDirRename, Args: map[string]string{ArgName: "raw"}, State: StepPending, ErrorCode: StepErrUnavailable}}}}
	if got := run(live, pendingRename, CatalogDir{ID: dirOf(1), Name: n1, State: "ok"}, CatalogDir{ID: dirOf(2), Name: stale, State: "ok"}); got != "" {
		t.Fatalf("pending rename: %s", got)
	}
	// A member in the bin: a finding, unless its restore is on its way.
	binned := CatalogDir{ID: dirOf(2), Name: n2, Bin: true, TrashID: testID(0x7001)}
	if got := run(live, nil, CatalogDir{ID: dirOf(1), Name: n1, State: "ok"}, binned); got != "member_missing [2]" {
		t.Fatalf("member in the bin: %s", got)
	}
	pendingRestore := []*Op{{ID: testID(0x72), Kind: OpPoolRestore, Pool: r.pool.ID,
		Steps: []Step{{DirID: dirOf(2), Action: ActTrashRestore, Args: map[string]string{ArgTrashID: testID(0x7001)}, State: StepPending, ErrorCode: StepErrUnavailable}}}}
	if got := run(live, pendingRestore, CatalogDir{ID: dirOf(1), Name: n1, State: "ok"}, binned); got != "" {
		t.Fatalf("restore on its way: %s", got)
	}

	// A deleted pool: a live member without a delete step, and a member purged under it.
	deleted := live.Clone()
	at := int64(5)
	deleted.Pool(r.pool.ID).State, deleted.Pool(r.pool.ID).DeletedAt = StateDeleted, &at
	if got := run(deleted, nil, CatalogDir{ID: dirOf(1), Name: n1, State: "ok"}); got != "member_state_mismatch [1]; member_state_mismatch [2]" {
		t.Fatalf("deleted pool: %s", got)
	}
	whole := ""
	pendingDelete := []*Op{{ID: testID(0x73), Kind: OpPoolDelete, Pool: r.pool.ID,
		Steps: []Step{{DirID: dirOf(1), Action: ActDirDelete, Hide: &whole, State: StepPending, ErrorCode: StepErrUnavailable}}}}
	if got := run(deleted, pendingDelete, CatalogDir{ID: dirOf(1), Name: n1, State: "ok"}, binned); got != "" {
		t.Fatalf("deleted pool with its delete on the way: %s", got)
	}
	// A pool under review is always a finding.
	review := live.Clone()
	review.Pool(r.pool.ID).State = StateNeedsReview
	if got := run(review, nil, CatalogDir{ID: dirOf(1), Name: n1, State: "ok"}, binned); got != "pool_needs_review" {
		t.Fatalf("needs_review: %s", got)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
