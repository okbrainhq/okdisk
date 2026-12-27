package pool

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
)

// "Drain disk" against the fake core: every file ends on exactly one other member with its
// content and attributes, the member is removed, a drain that is interrupted at any point
// resumes without loss or duplicates, and at no moment does a surface see a file twice or not at
// all.

const mtimeAttrs = "420:-1:1700000000000000000"

// drainFiles are the files of the rig, by path: which member holds them and their content tag.
var drainFiles = map[string]struct {
	seq  int
	size int64
}{
	"shoot-a/IMG_1.CR3":  {2, 100},
	"shoot-a/IMG_1.xmp":  {2, 1},
	"shoot-a/IMG_1.JPG":  {2, 10},
	"shoot-a/IMG_2.CR3":  {2, 100},
	"shoot-b/deep/x.bin": {2, 30},
	"root.txt":           {2, 5},
	"shoot-b/deep/y.bin": {3, 7},
	"keep/k.bin":         {1, 9},
}

// drainRig is a pool of three members. Member 2, the one to drain, holds most of the files, an
// empty folder nobody else has ("empty") and a folder another member has too ("shoot-b").
func drainRig(t *testing.T) *opsRig {
	t.Helper()
	r := newOpsRig(t, 1, 2, 3)
	for path, f := range drainFiles {
		attrs := ""
		if strings.HasSuffix(path, ".CR3") {
			attrs = mtimeAttrs
		}
		r.core.putFile(f.seq, path, f.size, path, attrs)
	}
	r.core.mkdir(2, "empty", 0)
	r.core.member(2).attrs["empty"] = "493:-1:1600000000000000000"
	r.core.mkdir(2, "shoot-a", 0)
	return r
}

func (r *opsRig) startDrain(seq int) *Op {
	r.t.Helper()
	var op *Op
	var err error
	r.locked(func() { op, err = r.eng.StartDrain(r.ctx(), r.pool.ID, DrainRequest{Seq: seq}) })
	if err != nil {
		r.t.Fatalf("start drain: %v", err)
	}
	return op
}

// seenOnce checks what every surface sees: each file of the rig exactly once, through the hide
// filters, with the content it was seeded with.
func (r *opsRig) seenOnce(when string) {
	r.t.Helper()
	p := r.current()
	for path := range drainFiles {
		loc, err := r.eng.Planner(r.ctx(), p).Locate(path)
		if err != nil {
			r.t.Fatalf("%s: locate %s: %v", when, path, err)
		}
		if loc.Kind != KindFile || len(loc.Holders) != 1 || loc.File == nil || loc.File.SHA256 != shaFor(path) || !loc.Available {
			r.t.Fatalf("%s: %s is seen as %s on %d members (%+v)", when, path, loc.Kind, len(loc.Holders), loc.File)
		}
	}
	// The merged listing agrees.
	for _, folder := range []string{"", "shoot-a", "shoot-b/deep", "keep"} {
		l, err := r.eng.List(r.ctx(), p.Members, folder)
		if err != nil {
			r.t.Fatalf("%s: list %q: %v", when, folder, err)
		}
		seen := map[string]bool{}
		for _, e := range l.Entries {
			if seen[e.Name] {
				r.t.Fatalf("%s: %q is listed twice in %q", when, e.Name, folder)
			}
			seen[e.Name] = true
		}
	}
}

// storedOnce checks what the members hold: each file on exactly one member, with its content,
// and none of them on the member notOn (0 = no such rule).
func (r *opsRig) storedOnce(when string, notOn int) map[string]int {
	r.t.Helper()
	where := map[string]int{}
	for path, f := range drainFiles {
		holders := r.core.holders(path)
		if len(holders) != 1 {
			r.t.Fatalf("%s: %s is stored on members %v", when, path, holders)
		}
		m := r.core.member(holders[0])
		if m.shaOf(path) != shaFor(path) || m.files[path] != f.size {
			r.t.Fatalf("%s: %s on member %d has other content", when, path, holders[0])
		}
		if holders[0] == notOn {
			r.t.Fatalf("%s: %s is still on member %d", when, path, notOn)
		}
		where[path] = holders[0]
	}
	return where
}

func (r *opsRig) drained(when string) map[string]int {
	r.t.Helper()
	where := r.storedOnce(when, 2)
	r.seenOnce(when)
	if r.seqs() != "1 3" || r.core.where(2) != WherePurged {
		r.t.Fatalf("%s: members %q, member 2 is %s", when, r.seqs(), r.core.where(2))
	}
	if pending := r.journal.Pending(""); len(pending) != 0 {
		r.t.Fatalf("%s: pending: %s", when, stepStates(pending[0]))
	}
	if len(r.core.unregistered) != 0 {
		r.t.Fatalf("%s: a drain must not unregister a store: %v", when, r.core.unregistered)
	}
	// Nothing of the drain is left in a bin.
	if len(r.core.items) != 0 {
		r.t.Fatalf("%s: bin items left: %d", when, len(r.core.items))
	}
	return where
}

func TestDrainMovesEveryFileVerifiedAndRemovesTheMember(t *testing.T) {
	r := drainRig(t)
	op := r.startDrain(2)
	if st, _ := DrainStatusOf(op); st.State != "moving" || st.FilesTotal != 6 || st.BytesTotal != 246 || st.Seq != 2 {
		t.Fatalf("status at the start: %+v", st)
	}
	if err := r.eng.RunDrain(r.ctx(), op.ID); err != nil {
		t.Fatal(err)
	}
	where := r.drained("after the drain")

	// Every copy was read back from the destination before its source was deleted.
	log := r.core.commits()
	for path, f := range drainFiles {
		if f.seq != 2 {
			continue
		}
		dest := where[path]
		verify, del := -1, -1
		for i, l := range log {
			switch l {
			case fmt.Sprintf("%d verify %s", dest, path):
				verify = i
			case fmt.Sprintf("2 delete %s", path):
				del = i
			}
		}
		if verify < 0 || del < 0 || verify > del {
			t.Fatalf("%s: verified at %d, source deleted at %d\n%s", path, verify, del, strings.Join(log, "\n"))
		}
	}
	// A raw file, its sidecar and its JPG stay together.
	if where["shoot-a/IMG_1.xmp"] != where["shoot-a/IMG_1.CR3"] || where["shoot-a/IMG_1.JPG"] != where["shoot-a/IMG_1.CR3"] {
		t.Fatalf("the stem group was split: %v", where)
	}
	// Attributes travel with the file, and the folder only member 2 had exists elsewhere, with
	// its own attributes.
	if got := r.core.member(where["shoot-a/IMG_2.CR3"]).attrs["shoot-a/IMG_2.CR3"]; got != mtimeAttrs {
		t.Fatalf("attributes of a moved file: %q", got)
	}
	found := 0
	for _, seq := range []int{1, 3} {
		if _, ok := r.core.member(seq).folders["empty"]; ok {
			found++
			if got := r.core.member(seq).attrs["empty"]; got != "493:-1:1600000000000000000" {
				t.Fatalf("attributes of the carried folder: %q", got)
			}
		}
	}
	if found != 1 {
		t.Fatalf("the empty folder exists on %d other members", found)
	}
	r.pool = r.current()
	if got := r.names(""); got != "empty/ keep/ shoot-a/ shoot-b/ root.txt" {
		t.Fatalf("root after the drain: %q", got)
	}
	st, _ := DrainStatusOf(r.journal.Get(op.ID))
	if st.State != "done" || st.FilesDone != 6 || st.BytesDone != 246 || st.FilesRemaining != 0 || st.FoldersCreated != 1 || st.Current != "" {
		t.Fatalf("status at the end: %+v", st)
	}
	if rep := r.checkDisks(); len(rep.Findings) != 0 {
		t.Fatalf("check after the drain: %+v", rep.Findings)
	}
}

// drainStops are the places a drain can be interrupted at, and how often each is passed in a
// drain of the rig (6 files, one removal).
var drainStops = []struct {
	point HookPoint
	step  int
	times int
}{
	{HookDrainIntent, 0, 6}, {HookDrainCopied, 0, 6}, {HookDrainVerified, 0, 6}, {HookDrainFlipped, 0, 6},
	{HookDrainDeleted, 0, 6}, {HookDrainMoved, 0, 6}, {HookDrainEmptied, 0, 1},
	{HookBeforeCommit, 1, 1}, {HookDrainBinned, 1, 1}, {HookDrainPurged, 1, 1}, {HookAfterCommit, 1, 1}, {HookAfterRecord, 1, 1},
}

func TestDrainResumesAfterADaemonThatDiedAtEveryStep(t *testing.T) {
	for _, s := range drainStops {
		for n := 1; n <= s.times; n++ {
			if n > 2 && n < s.times {
				continue // the first, the second and the last file are the interesting ones
			}
			t.Run(fmt.Sprintf("%s number %d", s.point, n), func(t *testing.T) {
				r := drainRig(t)
				op := r.startDrain(2)
				passed := 0
				r.eng.Hook = func(point HookPoint, _ *Op, step int) error {
					if point == s.point && step == s.step {
						if passed++; passed == n {
							return errCrash
						}
					}
					return nil
				}
				if err := r.eng.RunDrain(r.ctx(), op.ID); !errors.Is(err, errCrash) {
					t.Fatalf("got %v", err)
				}
				// The moment the daemon died: every surface sees every file exactly once.
				if r.core.where(2) == WhereLive {
					r.seenOnce("at the crash")
				}

				// The next start: the journal is read again, the file in transfer is settled
				// before anything is served, the pending steps are replayed, the drain goes on.
				r.reopen()
				r.eng.SettleDrains(r.ctx())
				if r.core.where(2) == WhereLive {
					r.storedOnce("after settling", 0)
					r.seenOnce("after settling")
				}
				r.eng.Reconcile(r.ctx())
				if err := r.eng.RunDrain(r.ctx(), op.ID); err != nil {
					t.Fatal(err)
				}
				r.drained("after the restart")
				st, _ := DrainStatusOf(r.journal.Get(op.ID))
				if st.State != "done" || st.FilesDone != 6 || st.BytesDone != 246 {
					t.Fatalf("status: %+v", st)
				}
			})
		}
	}
}

func TestDrainSettlesACopyThatLandedAfterTheDaemonDied(t *testing.T) {
	// The daemon is killed while okdiskctl writes the copy. The new daemon finds no copy and
	// forgets the transfer; then the orphaned okdiskctl commits. The drain takes the copy that
	// is there for what it is: verified, then the source is deleted.
	r := drainRig(t)
	op := r.startDrain(2)
	r.eng.Hook = func(point HookPoint, _ *Op, _ int) error {
		if point == HookDrainIntent {
			return errCrash
		}
		return nil
	}
	if err := r.eng.RunDrain(r.ctx(), op.ID); !errors.Is(err, errCrash) {
		t.Fatalf("got %v", err)
	}
	move := r.journal.Get(op.ID).Steps[0]
	path := move.Args[ArgCurrent]
	if path == "" || move.Args[ArgPhase] != PhaseCopy {
		t.Fatalf("transfer at the crash: %v", move.Args)
	}
	r.reopen()
	r.eng.SettleDrains(r.ctx())
	if cur := r.journal.Get(op.ID).Steps[0].Args[ArgCurrent]; cur != "" {
		t.Fatalf("still in transfer after settling: %q", cur)
	}
	r.core.putFile(3, path, drainFiles[path].size, path, "") // the orphan's commit
	if got := r.core.holders(path); len(got) != 2 {
		t.Fatalf("holders: %v", got)
	}
	if err := r.eng.RunDrain(r.ctx(), op.ID); err != nil {
		t.Fatal(err)
	}
	if where := r.drained("after the drain"); where[path] != 3 {
		t.Fatalf("%s ended on member %d", path, where[path])
	}
	if count(r.core.commits(), "3 copy "+path) != 0 || count(r.core.commits(), "3 verify "+path) != 1 {
		t.Fatalf("the copy that was there must be verified, not written again: %v", r.core.commits())
	}
}

func TestDrainNeverDeletesTheSourceOfACopyThatDoesNotVerify(t *testing.T) {
	r := drainRig(t)
	op := r.startDrain(2)
	r.core.corruptCopies = true
	err := r.eng.RunDrain(r.ctx(), op.ID)
	var fe *DrainFileError
	if !errors.As(err, &fe) {
		t.Fatalf("got %v", err)
	}
	// Nothing left member 2, and no bad copy stayed behind.
	for path, f := range drainFiles {
		if got := r.core.holders(path); len(got) != 1 || got[0] != f.seq {
			t.Fatalf("%s is on %v", path, got)
		}
	}
	r.seenOnce("after the failed copies")
	st, _ := DrainStatusOf(r.journal.Get(op.ID))
	if st.State != "stuck" || st.FilesDone != 0 || !strings.Contains(st.Error, "did not verify") || st.Current != "" {
		t.Fatalf("status: %+v", st)
	}
	if rep := r.checkDisks(); !strings.Contains(findingKinds(rep), FindDrainUnfinished) || !strings.Contains(findingKinds(rep), FindStuckOperation) {
		t.Fatalf("check: %s", findingKinds(rep))
	}
	// The 6 rolled-back destination copies stay in the destination bin (never purged as a safety net).
	if len(r.core.items) != 6 {
		r.t.Fatalf("expected 6 rolled-back destination bin items, got %d", len(r.core.items))
	}
	// The disk is fine again: the next run moves everything.
	r.core.corruptCopies = false
	for _, m := range r.core.members {
		m.badBytes = nil
	}
	if err := r.eng.RunDrain(r.ctx(), op.ID); err != nil {
		t.Fatal(err)
	}
	// Only the 6 earlier rolled-back destination copies remain in the bin (source copies were purged).
	if len(r.core.items) != 6 {
		t.Fatalf("after second run: expected 6 rolled-back bin items, got %d", len(r.core.items))
	}
	clear(r.core.items)
	r.drained("after the second run")
}

func findingKinds(rep CheckReport) string {
	var kinds []string
	for _, f := range rep.Findings {
		kinds = append(kinds, f.Kind)
	}
	sort.Strings(kinds)
	return strings.Join(kinds, " ")
}

func TestDrainUndoesACopyThatReportedAnErrorAlthoughItLanded(t *testing.T) {
	r := drainRig(t)
	op := r.startDrain(2)
	r.core.copyLandsThenFails = errFakeBroken
	if err := r.eng.RunDrain(r.ctx(), op.ID); !errors.Is(err, errFakeBroken) {
		t.Fatalf("got %v", err)
	}
	r.storedOnce("after the failed copy", 0)
	r.seenOnce("after the failed copy")
	if len(r.core.items) != 1 {
		t.Fatalf("expected 1 rolled-back destination bin item, got %d", len(r.core.items))
	}
	if err := r.eng.RunDrain(r.ctx(), op.ID); err != nil {
		t.Fatal(err)
	}
	if len(r.core.items) != 1 {
		t.Fatalf("after second run: expected 1 rolled-back bin item, got %d", len(r.core.items))
	}
	clear(r.core.items)
	r.drained("after the second run")
}

func TestDrainCancelLeavesEveryFileOnExactlyOneMember(t *testing.T) {
	for _, at := range []HookPoint{HookDrainIntent, HookDrainCopied, HookDrainVerified, HookDrainFlipped, HookDrainDeleted, HookDrainMoved} {
		t.Run(string(at), func(t *testing.T) {
			r := drainRig(t)
			op := r.startDrain(2)
			// The runner is stopped in the middle of the third file, the way the daemon stops
			// it for a cancel: its context ends.
			ctx, stop := context.WithCancel(r.ctx())
			passed := 0
			r.eng.Hook = func(point HookPoint, _ *Op, _ int) error {
				if point == at {
					if passed++; passed == 3 {
						stop()
						return context.Canceled
					}
				}
				return nil
			}
			if err := r.eng.RunDrain(ctx, op.ID); err == nil {
				t.Fatal("the drain ran to its end")
			}
			r.eng.Hook = nil
			var cancelled *Op
			var err error
			r.locked(func() { cancelled, err = r.eng.CancelDrain(r.ctx(), r.pool.ID) })
			if err != nil {
				t.Fatal(err)
			}
			if !cancelled.Done() || stepStates(cancelled) != "cancelled cancelled" {
				t.Fatalf("entry: %s", stepStates(cancelled))
			}
			where := r.storedOnce("after the cancel", 0)
			r.seenOnce("after the cancel")
			st, _ := DrainStatusOf(cancelled)
			onOthers := 0
			for path, f := range drainFiles {
				if f.seq == 2 && where[path] != 2 {
					onOthers++
				}
			}
			if st.State != "cancelled" || int64(onOthers) != st.FilesDone || onOthers < 2 || onOthers > 3 {
				t.Fatalf("status %+v, %d files moved", st, onOthers)
			}
			// The member stays, is served, and takes new files again.
			if r.seqs() != "1 2 3" || r.core.where(2) != WhereLive {
				t.Fatalf("members %q", r.seqs())
			}
			if r.journal.Hides().NoNew(dirOf(2)) {
				t.Fatal("the member is still marked as draining")
			}
			if len(r.core.items) != 0 {
				t.Fatalf("bin items left: %d", len(r.core.items))
			}
			// A cancelled drain can be started again and then runs to its end.
			op2 := r.startDrain(2)
			if err := r.eng.RunDrain(r.ctx(), op2.ID); err != nil {
				t.Fatal(err)
			}
			r.drained("after the second drain")
			var none *DiskError
			r.locked(func() { _, err = r.eng.CancelDrain(r.ctx(), r.pool.ID) })
			if !errors.As(err, &none) || none.Code != CodeNotDraining {
				t.Fatalf("cancel without a drain: %v", err)
			}
		})
	}
}

func TestDrainIsRefusedUpFront(t *testing.T) {
	start := func(r *opsRig, req DrainRequest) error {
		var err error
		r.locked(func() { _, err = r.eng.StartDrain(r.ctx(), r.pool.ID, req) })
		if err != nil && len(r.journal.Ops()) != 0 {
			r.t.Fatalf("a refused drain wrote a journal entry")
		}
		return err
	}
	t.Run("not enough room", func(t *testing.T) {
		r := drainRig(t)
		// Member 2 holds 246 bytes. The others have 100 and 145 bytes above the reserve.
		r.core.member(1).avail, r.core.member(3).avail = reserve+100, reserve+145
		err := start(r, DrainRequest{Seq: 2})
		var de *DiskError
		if !errors.As(err, &de) || de.Code != CodeNoSpace || !errors.Is(err, ErrNoSpace) {
			t.Fatalf("got %v", err)
		}
		if st, _, _ := ErrorStatus(err); st != 507 {
			t.Fatalf("status %d", st)
		}
		if de.Fields["needed_bytes"] != int64(246) || de.Fields["available_bytes"] != int64(245) || de.Fields["files"] != int64(6) {
			t.Fatalf("fields: %v", de.Fields)
		}
		// One more byte and it fits.
		r.core.member(3).avail = reserve + 146
		if err := start(r, DrainRequest{Seq: 2}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("the largest file fits on no single disk", func(t *testing.T) {
		r := drainRig(t)
		r.core.member(1).avail, r.core.member(3).avail = reserve+99, reserve+1000
		r.core.putFile(2, "big.bin", 1001, "big", "")
		err := start(r, DrainRequest{Seq: 2})
		var de *DiskError
		if !errors.As(err, &de) || de.Code != CodeNoSpace || de.Fields["largest_file_bytes"] != int64(1001) || de.Fields["largest_room_bytes"] != int64(1000) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("a disk that is away has no room", func(t *testing.T) {
		r := drainRig(t)
		r.core.member(1).avail = reserve + 10
		r.core.setAway(3, true)
		if err := start(r, DrainRequest{Seq: 2}); diskCode(err) != CodeNoSpace {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("the last member", func(t *testing.T) {
		r := newOpsRig(t, 1)
		r.core.put(1, "a.bin")
		err := start(r, DrainRequest{Seq: 1})
		if diskCode(err) != CodeLastMember || !errors.Is(err, ErrPoolState) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("down to one member is allowed", func(t *testing.T) {
		r := newOpsRig(t, 1, 2)
		r.core.putFile(2, "a.bin", 3, "a", "")
		op := r.startDrain(2)
		if err := r.eng.RunDrain(r.ctx(), op.ID); err != nil {
			t.Fatal(err)
		}
		if r.seqs() != "1" || len(r.core.holders("a.bin")) != 1 {
			t.Fatalf("members %q", r.seqs())
		}
		if got := findingKinds(r.checkDisks()); got != FindMembersBelowMinimum {
			t.Fatalf("check: %s", got)
		}
	})
	t.Run("the store of the member is offline", func(t *testing.T) {
		r := drainRig(t)
		r.core.setAway(2, true)
		err := start(r, DrainRequest{Seq: 2})
		if diskCode(err) != CodeSourceAway || !errors.Is(err, ErrUnavailable) {
			t.Fatalf("got %v", err)
		}
		if st, retry, _ := ErrorStatus(err); st != 503 || retry == 0 {
			t.Fatalf("status %d retry %d", st, retry)
		}
	})
	t.Run("the bin of the member holds something", func(t *testing.T) {
		r := drainRig(t)
		if _, err := r.core.DeleteFile(r.ctx(), dirOf(2), "root.txt"); err != nil {
			t.Fatal(err)
		}
		r.core.resetLog()
		err := start(r, DrainRequest{Seq: 2})
		var de *DiskError
		if !errors.As(err, &de) || de.Code != CodeBinNotEmpty || de.Fields["bin_items"] != int64(1) || !errors.Is(err, ErrPoolState) {
			t.Fatalf("got %v", err)
		}
		if err := start(r, DrainRequest{Seq: 2, DiscardBin: true}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("no such member, and one drain at a time", func(t *testing.T) {
		r := drainRig(t)
		if err := start(r, DrainRequest{Seq: 9}); diskCode(err) != CodeNoMember {
			t.Fatalf("got %v", err)
		}
		r.startDrain(2)
		var err error
		r.locked(func() { _, err = r.eng.StartDrain(r.ctx(), r.pool.ID, DrainRequest{Seq: 3}) })
		if diskCode(err) != CodeOpInProgress {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("an earlier operation is half applied", func(t *testing.T) {
		r := drainRig(t)
		r.core.member(3).failAlways["folder-rename"] = errFakeBroken
		r.locked(func() { _, _ = r.eng.MoveFolder(r.ctx(), r.pool, "shoot-b", "shoot-z", FolderMove{}) })
		var err error
		r.locked(func() { _, err = r.eng.StartDrain(r.ctx(), r.pool.ID, DrainRequest{Seq: 1}) })
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("got %v", err)
		}
	})
}

func TestUploadsDuringADrainAvoidTheDrainingMember(t *testing.T) {
	r := drainRig(t)
	upload := func(path string) Placement {
		t.Helper()
		pl, err := r.eng.Planner(r.ctx(), r.current()).Upload(path, 10)
		if err != nil {
			t.Fatalf("upload %s: %v", path, err)
		}
		return pl
	}
	// Before the drain, member 2 is where a new file (it has the most room) and a new sidecar
	// belong.
	r.core.member(2).avail = 200 * gib
	if pl := upload("shoot-a/IMG_9.CR3"); pl.Member.Seq != 2 || pl.Reason != ReasonSpread {
		t.Fatalf("before: %+v", pl)
	}
	if pl := upload("shoot-a/IMG_2.xmp"); pl.Member.Seq != 2 || pl.Reason != ReasonStem {
		t.Fatalf("before: %+v", pl)
	}
	op := r.startDrain(2)
	for _, path := range []string{"shoot-a/IMG_9.CR3", "shoot-a/IMG_2.xmp", "empty/new.bin", "brand/new.bin"} {
		if pl := upload(path); pl.Member.Seq == 2 {
			t.Fatalf("%s was placed on the member that is being drained: %+v", path, pl)
		}
	}
	if pl, err := r.eng.Planner(r.ctx(), r.current()).NewFolder("shoot-a/sub"); err != nil || pl.Member.Seq == 2 {
		t.Fatalf("new folder: %+v %v", pl, err)
	}
	// What the member still holds is changed in place: it is not written a second time elsewhere.
	if pl := upload("shoot-a/IMG_2.CR3"); pl.Member.Seq != 2 || !pl.Existing() {
		t.Fatalf("overwrite of a file that is not moved yet: %+v", pl)
	}
	if target, err := r.eng.Planner(r.ctx(), r.current()).File("root.txt"); err != nil || target.Member.Seq != 2 {
		t.Fatalf("delete of a file that is not moved yet: %+v %v", target, err)
	}
	// Writes go on during the drain: the gate is open.
	if err := r.eng.WriteGate(r.ctx(), r.current()); err != nil {
		t.Fatalf("write gate during a drain: %v", err)
	}
	// A file uploaded while the drain runs (it landed on another member) is left alone, and a
	// file written to the member during the drain is moved like the others.
	r.core.putFile(1, "brand/new.bin", 10, "new", "")
	r.core.putFile(2, "late.bin", 3, "late", "")
	if err := r.eng.RunDrain(r.ctx(), op.ID); err != nil {
		t.Fatal(err)
	}
	r.drained("after the drain")
	if got := r.core.holders("late.bin"); len(got) != 1 || got[0] == 2 {
		t.Fatalf("late.bin: %v", got)
	}
	if got := r.core.holders("brand/new.bin"); len(got) != 1 || got[0] != 1 {
		t.Fatalf("brand/new.bin: %v", got)
	}
}

func TestDrainKeepsSidecarsWithTheirFileWhereThereIsRoom(t *testing.T) {
	r := newOpsRig(t, 1, 2, 3)
	for i := 1; i <= 4; i++ {
		base := fmt.Sprintf("shoot/IMG_%d", i)
		r.core.putFile(2, base+".CR3", 100, base+".CR3", "")
		r.core.putFile(2, base+".xmp", 1, base+".xmp", "")
		r.core.putFile(2, base+".CR3.xmp", 1, base+".CR3.xmp", "")
	}
	op := r.startDrain(2)
	if err := r.eng.RunDrain(r.ctx(), op.ID); err != nil {
		t.Fatal(err)
	}
	// With room everywhere the whole folder, and with it every stem group, lands on one member.
	first := r.core.holders("shoot/IMG_1.CR3")
	for i := 1; i <= 4; i++ {
		for _, ext := range []string{".CR3", ".xmp", ".CR3.xmp"} {
			path := fmt.Sprintf("shoot/IMG_%d%s", i, ext)
			if got := r.core.holders(path); len(got) != 1 || got[0] != first[0] {
				t.Fatalf("%s is on %v, the folder on %v", path, got, first)
			}
		}
	}

	// Without room for everything on one member the folder spills, and a sidecar still follows
	// its own raw file.
	r = newOpsRig(t, 1, 2, 3)
	for i := 1; i <= 4; i++ {
		base := fmt.Sprintf("shoot/IMG_%d", i)
		r.core.putFile(2, base+".CR3", 100, base+".CR3", "")
		r.core.putFile(2, base+".xmp", 1, base+".xmp", "")
	}
	r.core.member(1).avail, r.core.member(3).avail = reserve+250, reserve+250
	op = r.startDrain(2)
	// The fake's free space does not shrink by itself: take what each copy uses.
	r.eng.Hook = func(point HookPoint, o *Op, _ int) error {
		if point == HookDrainCopied {
			dest, size := o.Steps[0].Args[ArgDest], argInt(o.Steps[0].Args, ArgSize)
			r.core.mu.Lock()
			r.core.members[dest].avail -= size
			r.core.mu.Unlock()
		}
		return nil
	}
	if err := r.eng.RunDrain(r.ctx(), op.ID); err != nil {
		t.Fatal(err)
	}
	onOne, onThree := 0, 0
	for i := 1; i <= 4; i++ {
		raw := r.core.holders(fmt.Sprintf("shoot/IMG_%d.CR3", i))
		side := r.core.holders(fmt.Sprintf("shoot/IMG_%d.xmp", i))
		if len(raw) != 1 || len(side) != 1 || raw[0] != side[0] {
			t.Fatalf("IMG_%d: raw on %v, sidecar on %v", i, raw, side)
		}
		if raw[0] == 1 {
			onOne++
		} else {
			onThree++
		}
	}
	if onOne != 2 || onThree != 2 {
		t.Fatalf("the folder should have spilled 2 and 2: %d and %d", onOne, onThree)
	}
}

func TestDrainWaitsForAStoreAndGoesOn(t *testing.T) {
	r := drainRig(t)
	op := r.startDrain(2)
	// The member's own store goes away after two files.
	moved := 0
	r.eng.Hook = func(point HookPoint, _ *Op, _ int) error {
		if point == HookDrainMoved {
			if moved++; moved == 2 {
				r.core.setAway(2, true)
			}
		}
		return nil
	}
	if err := r.eng.RunDrain(r.ctx(), op.ID); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("got %v", err)
	}
	st, _ := DrainStatusOf(r.journal.Get(op.ID))
	if st.State != "waiting" || st.FilesDone != 2 || st.FilesRemaining != 4 || st.Error == "" {
		t.Fatalf("status: %+v", st)
	}
	if got := findingKinds(r.checkDisks()); got != FindDrainUnfinished {
		t.Fatalf("check while the drain waits: %s", got)
	}
	// Files on the member are listed as away meanwhile, like any file on a disk that is away.
	r.core.setAway(2, false)
	if err := r.eng.RunDrain(r.ctx(), op.ID); err != nil {
		t.Fatal(err)
	}
	r.drained("after the store came back")

	// A destination that is away is skipped: the files go to the one that is there.
	r = drainRig(t)
	r.core.setAway(1, true)
	op = r.startDrain(2)
	if err := r.eng.RunDrain(r.ctx(), op.ID); err != nil {
		t.Fatal(err)
	}
	for path, f := range drainFiles {
		if f.seq == 2 {
			if got := r.core.holders(path); len(got) != 1 || got[0] != 3 {
				t.Fatalf("%s is on %v", path, got)
			}
		}
	}
}

func TestDrainLeavesAFileThatIsAlsoElsewhereWithOtherContent(t *testing.T) {
	// A broken one-path-one-member rule (hand edits): the drain does not decide which copy is
	// the right one. It moves everything else and reports the file.
	r := drainRig(t)
	r.core.putFile(1, "root.txt", 5, "another root", "")
	op := r.startDrain(2)
	err := r.eng.RunDrain(r.ctx(), op.ID)
	var fe *DrainFileError
	if !errors.As(err, &fe) || fe.Path != "root.txt" {
		t.Fatalf("got %v", err)
	}
	if got := r.core.holders("root.txt"); len(got) != 2 {
		t.Fatalf("root.txt: %v", got)
	}
	st, _ := DrainStatusOf(r.journal.Get(op.ID))
	if st.State != "stuck" || st.FilesDone != 5 || r.seqs() != "1 2 3" {
		t.Fatalf("status %+v members %q", st, r.seqs())
	}
}

func TestDrainRemovalNeverPurgesAMemberThatHoldsFiles(t *testing.T) {
	r := drainRig(t)
	op := r.startDrain(2)
	// The daemon dies right after the journal says "empty". Before it starts again, a file
	// appears on the member (a write with okdiskctl by hand, which no mutex covers).
	r.eng.Hook = func(point HookPoint, _ *Op, _ int) error {
		if point == HookDrainEmptied {
			return errCrash
		}
		return nil
	}
	if err := r.eng.RunDrain(r.ctx(), op.ID); !errors.Is(err, errCrash) {
		t.Fatalf("got %v", err)
	}
	r.core.putFile(2, "by-hand.bin", 1, "hand", "")
	r.reopen()
	if err := r.eng.RunDrain(r.ctx(), op.ID); err == nil {
		t.Fatal("the member was removed with a file on it")
	}
	if r.core.where(2) != WhereLive || r.seqs() != "1 2 3" {
		t.Fatalf("member 2 is %s, members %q", r.core.where(2), r.seqs())
	}
	st, _ := DrainStatusOf(r.journal.Get(op.ID))
	if st.State != "stuck" || !strings.Contains(st.Error, "holds 1 files again") {
		t.Fatalf("status: %+v", st)
	}
}

func TestDrainJournalEntryRoundTrip(t *testing.T) {
	r := drainRig(t)
	op := r.startDrain(2)
	if _, err := r.eng.setTransfer(op.ID, "shoot-a/IMG_1.CR3", dirOf(3), PhaseCopy, FileMeta{Size: 100, Generation: 7}, false); err != nil {
		t.Fatal(err)
	}
	h := r.journal.Hides()
	if !h.NoNew(dirOf(2)) || !h.Covers(dirOf(3), "shoot-a/IMG_1.CR3") || h.Covers(dirOf(2), "shoot-a/IMG_1.CR3") || h.Covers(dirOf(3), "shoot-a") {
		t.Fatalf("hides in the copy phase: %v", h)
	}
	if _, err := r.eng.setTransfer(op.ID, "shoot-a/IMG_1.CR3", dirOf(3), PhaseDelete, FileMeta{Size: 100, Generation: 7}, true); err != nil {
		t.Fatal(err)
	}
	h = r.journal.Hides()
	if !h.Covers(dirOf(2), "shoot-a/IMG_1.CR3") || h.Covers(dirOf(3), "shoot-a/IMG_1.CR3") {
		t.Fatalf("hides in the delete phase: %v", h)
	}
	// The file on disk loads again, and says the same.
	r.reopen()
	got := r.journal.Get(op.ID)
	if got == nil || got.Kind != OpMemberDrain || !got.Ordered || got.Blocking() {
		t.Fatalf("entry: %+v", got)
	}
	if st, ok := DrainStatusOf(got); !ok || st.Current != "shoot-a/IMG_1.CR3" || st.FilesDone != 1 || st.BytesDone != 100 {
		t.Fatalf("status: %+v", st)
	}
	// A transfer without its destination is refused: the hide filter could not be built.
	bad := got.Clone()
	delete(bad.Steps[0].Args, ArgDest)
	if _, err := EncodeJournal([]*Op{bad}); !errors.Is(err, ErrInvalidJournal) {
		t.Fatalf("got %v", err)
	}
}

func TestMemberListingNamesAFolderOnce(t *testing.T) {
	// The raw listing of a member names a folder twice when it is explicit and also the parent
	// of a file. A walk must not visit it twice: its files would be counted, and listed as
	// lost, two times.
	explicit := Child{Name: "shoot-a", Kind: KindFolder, Folder: &FolderMeta{Explicit: true, Generation: 4}, Attrs: []byte(`{"mode":493}`)}
	got := uniqueChildren([]Child{
		{Name: "shoot-a", Kind: KindFolder, Folder: &FolderMeta{}},
		{Name: "a.bin", Kind: KindFile, File: &FileMeta{Size: 1}},
		explicit,
		{Name: "shoot-b", Kind: KindFolder, Folder: &FolderMeta{}},
	})
	if len(got) != 3 || got[0].Name != "shoot-a" || !got[0].Folder.Explicit || string(got[0].Attrs) != `{"mode":493}` || got[1].Name != "a.bin" || got[2].Name != "shoot-b" {
		t.Fatalf("got %+v", got)
	}
	if AttrsTuple([]byte(`null`)) != "" || AttrsTuple(nil) != "" || AttrsTuple([]byte(`{"ctime":{"seconds":5,"nanoseconds":1}}`)) != "" {
		t.Fatal("an entry without mode, atime and mtime has no attribute tuple")
	}
	if got := AttrsTuple([]byte(`{"mode":420,"mtime":{"seconds":1700000001,"nanoseconds":7},"ctime":{"seconds":9,"nanoseconds":0}}`)); got != "420:-1:1700000001000000007" {
		t.Fatalf("tuple: %q", got)
	}
}

func TestDrainDoesNotRemoveAMemberWhoseBinHoldsSomething(t *testing.T) {
	// A client deletes a file that is still on the member while the drain runs. The file goes
	// into the member's bin, where it can be restored from. The drain moves everything else and
	// then waits: removing the member would delete the bin item for good.
	const victim = "shoot-b/deep/x.bin" // the last file the drain gets to
	r := drainRig(t)
	op := r.startDrain(2)
	deleted := false
	r.eng.Hook = func(point HookPoint, _ *Op, _ int) error {
		if point == HookDrainMoved && !deleted {
			deleted = true
			if _, err := r.core.DeleteFile(r.ctx(), dirOf(2), victim); err != nil {
				t.Error(err)
			}
		}
		return nil
	}
	err := r.eng.RunDrain(r.ctx(), op.ID)
	if diskCode(err) != CodeBinNotEmpty {
		t.Fatalf("got %v", err)
	}
	if r.seqs() != "1 2 3" || r.core.where(2) != WhereLive || len(r.core.items) != 1 {
		t.Fatalf("members %q, member 2 %s, bin items %d", r.seqs(), r.core.where(2), len(r.core.items))
	}
	st, _ := DrainStatusOf(r.journal.Get(op.ID))
	if st.State != "stuck" || st.FilesDone != 5 || !strings.Contains(st.Error, "bin of member 2 holds 1 items") {
		t.Fatalf("status: %+v", st)
	}
	// The admin restores the file: it is back on the member, and the drain moves it.
	var trashID string
	for id := range r.core.items {
		trashID = id
	}
	if err := r.core.RestoreTrash(r.ctx(), trashID); err != nil {
		t.Fatal(err)
	}
	if err := r.eng.RunDrain(r.ctx(), op.ID); err != nil {
		t.Fatal(err)
	}
	r.drained("after the restore")
}

func TestDrainWithDiscardBinRemovesTheMemberWithItsBin(t *testing.T) {
	r := drainRig(t)
	if _, err := r.core.DeleteFile(r.ctx(), dirOf(2), "root.txt"); err != nil {
		t.Fatal(err)
	}
	var op *Op
	var err error
	r.locked(func() { op, err = r.eng.StartDrain(r.ctx(), r.pool.ID, DrainRequest{Seq: 2, DiscardBin: true}) })
	if err != nil {
		t.Fatal(err)
	}
	if err := r.eng.RunDrain(r.ctx(), op.ID); err != nil {
		t.Fatal(err)
	}
	if r.seqs() != "1 3" || r.core.where(2) != WherePurged {
		t.Fatalf("members %q, member 2 %s", r.seqs(), r.core.where(2))
	}
}

func TestDrainSettlingPurgesOnlyItsOwnBinItem(t *testing.T) {
	// An older version of a file is in the member's bin (a client deleted it, then uploaded the
	// file again). The drain dies right after it deleted the source's copy. Settling purges the
	// bin item of that delete, and leaves the older one alone.
	r := drainRig(t)
	old := r.core.binItem(&fakeItem{dir: dirOf(2), path: "root.txt", files: map[string]int64{"root.txt": 5}, folders: map[string]int64{}, old: true})
	var op *Op
	var err error
	r.locked(func() { op, err = r.eng.StartDrain(r.ctx(), r.pool.ID, DrainRequest{Seq: 2, DiscardBin: true}) })
	if err != nil {
		t.Fatal(err)
	}
	r.eng.Hook = func(point HookPoint, o *Op, _ int) error {
		if point == HookDrainDeleted && o.Steps[0].Args[ArgCurrent] == "root.txt" {
			return errCrash
		}
		return nil
	}
	if err := r.eng.RunDrain(r.ctx(), op.ID); !errors.Is(err, errCrash) {
		t.Fatalf("got %v", err)
	}
	if len(r.core.items) != 2 {
		t.Fatalf("bin items at the crash: %d", len(r.core.items))
	}
	r.reopen()
	r.eng.SettleDrains(r.ctx())
	if len(r.core.items) != 1 || r.core.items[old] == nil {
		t.Fatalf("bin items after settling: %v", r.core.items)
	}
}
