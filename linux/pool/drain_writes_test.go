package pool

import (
	"context"
	"errors"
	"testing"
)

// Writes that meet a drain whose move of one file was interrupted (the daemon died in it, or a
// store went away), against the fake core. A drain moves a file under the pool's mutex, so a
// writer never sees a move that is running; it can see one that was left behind. WriteGate
// settles it before the write decides anything, so that the write never acts on one of two
// copies. The same against the real core, with a transfer to another directory as the write:
// linux/server/pool_disks_promote_test.go.

// interruptDrain starts a drain of member 2 and stops it, like a daemon that died, the first
// time it passes point. It returns the entry, the file in transfer and the seq of its
// destination.
func interruptDrain(t *testing.T, r *opsRig, point HookPoint, discardBin bool) (op *Op, path string, dest int) {
	t.Helper()
	var err error
	r.locked(func() { op, err = r.eng.StartDrain(r.ctx(), r.pool.ID, DrainRequest{Seq: 2, DiscardBin: discardBin}) })
	if err != nil {
		t.Fatalf("start drain: %v", err)
	}
	r.eng.Hook = func(p HookPoint, _ *Op, _ int) error {
		if p == point {
			return errCrash
		}
		return nil
	}
	if err := r.eng.RunDrain(r.ctx(), op.ID); !errors.Is(err, errCrash) {
		t.Fatalf("the drain was not interrupted at %s: %v", point, err)
	}
	r.eng.Hook = nil
	id, path := r.journal.InTransfer(r.pool.ID)
	if id != op.ID || path == "" {
		t.Fatalf("no file in transfer at %s", point)
	}
	destDir := r.journal.Get(op.ID).Steps[0].Args[ArgDest]
	for _, m := range r.current().Members {
		if m.DirID == destDir {
			dest = m.Seq
		}
	}
	if dest == 0 || dest == 2 {
		t.Fatalf("destination of the transfer: %q", destDir)
	}
	return op, path, dest
}

func (r *opsRig) writeGate() error {
	var err error
	r.locked(func() { err = r.eng.WriteGate(r.ctx(), r.current()) })
	return err
}

// seenOn returns the seq of the one member the surfaces see path on, 0 when they see no file.
func (r *opsRig) seenOn(path string) int {
	r.t.Helper()
	loc, err := r.eng.Planner(r.ctx(), r.current()).Locate(path)
	if err != nil {
		r.t.Fatalf("locate %s: %v", path, err)
	}
	if loc.Kind != KindFile {
		return 0
	}
	if len(loc.Holders) != 1 {
		r.t.Fatalf("%s is seen on %d members", path, len(loc.Holders))
	}
	return loc.Member.Seq
}

func TestAWriteSettlesTheFileADrainLeftInTransfer(t *testing.T) {
	for _, at := range []HookPoint{HookDrainIntent, HookDrainCopied, HookDrainVerified, HookDrainFlipped, HookDrainDeleted} {
		t.Run(string(at), func(t *testing.T) {
			r := drainRig(t)
			op, path, _ := interruptDrain(t, r, at, true)
			r.seenOnce("with the move interrupted")

			// The next write of any surface passes the gate, which settles the move first.
			if err := r.writeGate(); err != nil {
				t.Fatalf("write gate: %v", err)
			}
			if _, cur := r.journal.InTransfer(r.pool.ID); cur != "" {
				t.Fatalf("%q is still in transfer behind the gate", cur)
			}
			r.storedOnce("behind the gate", 0)
			r.seenOnce("behind the gate")

			// The write deletes that very file (a client's delete, or the source of a move to
			// another directory). It must stay deleted: no second copy comes back later.
			holder := r.seenOn(path)
			if holder == 0 {
				t.Fatalf("%s is not seen", path)
			}
			r.locked(func() {
				if _, err := r.core.DeleteFile(r.ctx(), dirOf(holder), path); err != nil {
					t.Fatal(err)
				}
			})
			if err := r.eng.RunDrain(r.ctx(), op.ID); err != nil {
				t.Fatal(err)
			}
			if got := r.core.holders(path); len(got) != 0 {
				t.Fatalf("the deleted file %s is back on members %v", path, got)
			}
			if r.seenOn(path) != 0 {
				t.Fatalf("the deleted file %s is served again", path)
			}
			if r.seqs() != "1 3" || r.core.where(2) != WherePurged {
				t.Fatalf("members %q, member 2 is %s", r.seqs(), r.core.where(2))
			}
			for other := range drainFiles {
				if other == path {
					continue
				}
				if got := r.core.holders(other); len(got) != 1 || got[0] == 2 {
					t.Fatalf("%s is on members %v after the drain", other, got)
				}
			}
		})
	}
}

func TestWritesWaitWhileAnInterruptedMoveCannotBeSettled(t *testing.T) {
	r := drainRig(t)
	op, path, dest := interruptDrain(t, r, HookDrainCopied, false)

	refused := func(when string) {
		t.Helper()
		err := r.writeGate()
		status, retry, ok := ErrorStatus(err)
		if !errors.Is(err, ErrUnavailable) || !ok || status != 503 || retry <= 0 {
			t.Fatalf("%s: the write gate answered %v (%d, retry %d)", when, err, status, retry)
		}
		if _, cur := r.journal.InTransfer(r.pool.ID); cur != path {
			t.Fatalf("%s: in transfer %q", when, cur)
		}
		// Nothing was removed, and the copy that landed is still not served.
		if got := r.core.holders(path); len(got) != 2 {
			t.Fatalf("%s: %s is stored on %v", when, path, got)
		}
	}

	// The destination is away: its copy can be neither verified nor removed.
	r.core.setAway(dest, true)
	refused("destination away")
	if got := r.seenOn(path); got != 2 {
		t.Fatalf("with the destination away %s is seen on member %d", path, got)
	}
	// A cancel cannot settle it either, and says so.
	var cerr error
	r.locked(func() { _, cerr = r.eng.CancelDrain(r.ctx(), r.pool.ID) })
	if !errors.Is(cerr, ErrUnavailable) {
		t.Fatalf("cancel with the destination away: %v", cerr)
	}
	r.core.setAway(dest, false)

	// The source is away and the copy has landed: the copy is not removed while the source
	// cannot be seen (it may be all that is left), and not served before it is verified
	// against it.
	r.core.setAway(2, true)
	refused("source away")
	r.core.setAway(2, false)

	if err := r.writeGate(); err != nil {
		t.Fatalf("with both stores back: %v", err)
	}
	if _, cur := r.journal.InTransfer(r.pool.ID); cur != "" {
		t.Fatalf("still in transfer: %q", cur)
	}
	if got := r.core.holders(path); len(got) != 1 || got[0] != dest {
		t.Fatalf("the move was not completed: %s is on %v", path, got)
	}
	r.storedOnce("settled", 0)
	r.seenOnce("settled")
	if err := r.eng.RunDrain(r.ctx(), op.ID); err != nil {
		t.Fatal(err)
	}
	r.drained("after the drain")

	// A copy that never landed is settled without the source: nothing has to be compared.
	r = drainRig(t)
	_, path, _ = interruptDrain(t, r, HookDrainIntent, false)
	r.core.setAway(2, true)
	if err := r.writeGate(); err != nil {
		t.Fatalf("no copy landed, source away: %v", err)
	}
	if _, cur := r.journal.InTransfer(r.pool.ID); cur != "" {
		t.Fatalf("still in transfer: %q", cur)
	}
	if got := r.core.holders(path); len(got) != 1 || got[0] != 2 {
		t.Fatalf("%s is on %v", path, got)
	}
}

func TestADiskLostInTheMiddleOfADrainCanBeForgotten(t *testing.T) {
	t.Run("the disk a file was being moved to", func(t *testing.T) {
		r := drainRig(t)
		op, path, dest := interruptDrain(t, r, HookDrainCopied, false)
		other := 4 - dest // members 1 and 3 are the two that stay
		r.core.setLost(dest)
		if err := r.writeGate(); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("write gate with the destination lost: %v", err)
		}
		res, err := r.forget(dest)
		if err != nil {
			t.Fatalf("forget of the lost destination during the drain: %v", err)
		}
		if res.File == "" || r.core.where(dest) == WhereLive {
			t.Fatalf("forget: %+v, member %d is %s", res, dest, r.core.where(dest))
		}
		// The move that was on its way to the lost disk is dropped; the source has the file.
		if err := r.writeGate(); err != nil {
			t.Fatalf("write gate after the forget: %v", err)
		}
		if _, cur := r.journal.InTransfer(r.pool.ID); cur != "" {
			t.Fatalf("still in transfer: %q", cur)
		}
		if got := r.seenOn(path); got != 2 {
			t.Fatalf("%s is seen on member %d", path, got)
		}
		// The drain goes on with the disk that is left.
		if err := r.eng.RunDrain(r.ctx(), op.ID); err != nil {
			t.Fatal(err)
		}
		if st, _ := DrainStatusOf(r.journal.Get(op.ID)); st.State != "done" {
			t.Fatalf("drain: %+v", st)
		}
		want := "1"
		if other == 3 {
			want = "3"
		}
		if r.seqs() != want || r.core.where(2) != WherePurged {
			t.Fatalf("members %q, member 2 is %s", r.seqs(), r.core.where(2))
		}
		for p, f := range drainFiles {
			if f.seq == dest {
				continue // lost with the disk, and named in its list
			}
			if got := r.core.holders(p); len(got) != 1 || got[0] != other {
				t.Fatalf("%s is on members %v", p, got)
			}
			if r.seenOn(p) != other {
				t.Fatalf("%s is not served from member %d", p, other)
			}
		}
	})

	t.Run("the disk that is being drained", func(t *testing.T) {
		for _, at := range []HookPoint{HookDrainCopied, HookDrainFlipped} {
			r := drainRig(t)
			op, path, dest := interruptDrain(t, r, at, false)
			r.core.setLost(2)
			if err := r.writeGate(); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("%s: write gate with the source lost: %v", at, err)
			}
			if _, err := r.forget(2); err != nil {
				t.Fatalf("%s: forget of the drained disk: %v", at, err)
			}
			// That ended the drain; nothing is hidden or marked any more.
			st, _ := DrainStatusOf(r.journal.Get(op.ID))
			if st.State != "cancelled" || r.seqs() != "1 3" || r.journal.Hides().NoNew(dirOf(2)) {
				t.Fatalf("%s: drain %+v, members %q", at, st, r.seqs())
			}
			if err := r.writeGate(); err != nil {
				t.Fatalf("%s: write gate after the forget: %v", at, err)
			}
			// The copy that had landed is what is left of the file, and it is served.
			if got := r.seenOn(path); got != dest {
				t.Fatalf("%s: %s is seen on member %d, want %d", at, path, got, dest)
			}
			if got := findingKinds(r.checkDisks()); got != "" {
				t.Fatalf("%s: pool check: %s", at, got)
			}
		}
	})
}

// racingOps lets something happen between the moment a reader's probe took its facts and the
// moment the reader looks at the journal: the race of a read, which holds no mutex, with a drain.
type racingOps struct {
	MemberOps
	probes int
	after  func()
}

func (o *racingOps) Probe(ctx context.Context, req ProbeRequest) (Facts, error) {
	facts, err := o.MemberOps.Probe(ctx, req)
	o.probes++
	if fn := o.after; fn != nil {
		o.after = nil
		fn()
	}
	return facts, err
}

func TestAReadTakesTheFactsAndTheHideFiltersAsOneState(t *testing.T) {
	// The reader's probe runs while the copy is on both members and hidden on the destination.
	// Before the reader gets to the hide filters, the move is completed: the journal now hides
	// nothing and the source no longer has the file. The old facts under the new filters would
	// show the file on the source, where it is no longer; the read is repeated instead.
	r := drainRig(t)
	_, path, dest := interruptDrain(t, r, HookDrainCopied, false)
	racing := &racingOps{MemberOps: r.eng.Ops}
	r.eng.Ops = racing
	racing.after = func() {
		if err := r.writeGate(); err != nil { // completes the move, like the drain's runner would
			t.Errorf("settling: %v", err)
		}
	}
	racing.probes = 0
	if got := r.seenOn(path); got != dest {
		t.Fatalf("the reader saw %s on member %d, want %d", path, got, dest)
	}
	if racing.after != nil || racing.probes < 2 {
		t.Fatalf("the read was not repeated (%d probes)", racing.probes)
	}

	// The same with the flip in between: facts from before it, filters from after it. Without
	// the repeat the file would be on no member at all (the copy not yet there in the facts,
	// the source hidden by the filters).
	r = drainRig(t)
	var op *Op
	var err error
	r.locked(func() { op, err = r.eng.StartDrain(r.ctx(), r.pool.ID, DrainRequest{Seq: 2}) })
	if err != nil {
		t.Fatal(err)
	}
	const first = "root.txt" // the first file of the member's root
	racing = &racingOps{MemberOps: r.eng.Ops}
	r.eng.Ops = racing
	stopped := false
	racing.after = func() {
		r.eng.Hook = func(p HookPoint, _ *Op, _ int) error {
			if p == HookDrainFlipped {
				stopped = true
				return errCrash
			}
			return nil
		}
		if err := r.eng.RunDrain(r.ctx(), op.ID); !errors.Is(err, errCrash) {
			t.Errorf("the drain was not stopped at the flip: %v", err)
		}
		r.eng.Hook = nil
	}
	got := r.seenOn(first)
	if !stopped {
		t.Fatal("the drain did not reach the flip during the read")
	}
	if _, cur := r.journal.InTransfer(r.pool.ID); cur != first {
		t.Fatalf("the file in transfer is %q, the test expected %q", cur, first)
	}
	if got == 0 || got == 2 {
		t.Fatalf("with the flip during the read %s was seen on member %d", first, got)
	}
}

func TestARequestThatStillNamesAMemberThatLeftIsNotFailed(t *testing.T) {
	// A request reads the registry, then the member is drained and removed (or forgotten), then
	// the request probes: its list of members still names a directory the catalog no longer
	// knows. That is read as a member that is away and empty, not as a broken one.
	t.Run("drained", func(t *testing.T) {
		r := drainRig(t)
		stale := r.current()
		op := r.startDrain(2)
		if err := r.eng.RunDrain(r.ctx(), op.ID); err != nil {
			t.Fatal(err)
		}
		where := r.drained("after the drain")
		for path := range drainFiles {
			loc, err := r.eng.Planner(r.ctx(), stale).Locate(path)
			if err != nil || loc.Kind != KindFile || loc.Member.Seq != where[path] || !loc.Available {
				t.Fatalf("%s with the registry of before the drain: %+v, %v", path, loc, err)
			}
		}
		if _, err := r.eng.List(r.ctx(), stale.Members, "shoot-a"); err != nil {
			t.Fatalf("listing with the registry of before the drain: %v", err)
		}
	})
	t.Run("forgotten", func(t *testing.T) {
		r := forgetRig(t)
		stale := r.current()
		if _, err := r.forget(2); err != nil {
			t.Fatal(err)
		}
		loc, err := r.eng.Planner(r.ctx(), stale).Locate("keep/k.bin")
		if err != nil || loc.Kind != KindFile || loc.Member.Seq != 3 || !loc.Available {
			t.Fatalf("with the registry of before the forget: %+v, %v", loc, err)
		}
		if _, err := r.eng.List(r.ctx(), stale.Members, ""); err != nil {
			t.Fatalf("listing with the registry of before the forget: %v", err)
		}
	})
}
