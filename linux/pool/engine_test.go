package pool

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// The journalled operations and the reconciler against the fake core (fakecore_test.go). The
// same flows run against the real core in linux/server and linux/dav, and against a real daemon
// that is killed in linux/tests/nativedav.

var errCrash = errors.New("simulated daemon crash")

// crashAt makes the engine stop, like a daemon that died, the first time it passes point at
// step (0-based).
func (r *opsRig) crashAt(point HookPoint, step int) {
	r.eng.Hook = func(p HookPoint, op *Op, i int) error {
		if p == point && i == step {
			return errCrash
		}
		return nil
	}
}

// seedShootA spreads the folder "shoot-a" over members 1 and 2: files on both, the explicit row
// (with a modification time) on member 2 only, and something else on each.
func seedShootA(r *opsRig) {
	r.core.put(1, "shoot-a/IMG_1.CR3", "shoot-a/sub/IMG_3.CR3", "root.txt")
	r.core.mkdir(2, "shoot-a", 1700000000)
	r.core.put(2, "shoot-a/IMG_2.CR3", "shoot-b/x.bin")
}

func (r *opsRig) deleteFolder(path string) (*OpResult, error) {
	var res *OpResult
	var err error
	r.locked(func() { res, err = r.eng.DeleteFolder(r.ctx(), r.pool, path) })
	return res, err
}

func (r *opsRig) moveFolder(from, to string, opt FolderMove) (*OpResult, error) {
	var res *OpResult
	var err error
	r.locked(func() {
		if err = r.eng.WriteGate(r.ctx(), r.pool); err == nil {
			res, err = r.eng.MoveFolder(r.ctx(), r.pool, from, to, opt)
		}
	})
	return res, err
}

func (r *opsRig) gate() error {
	var err error
	r.locked(func() { err = r.eng.WriteGate(r.ctx(), r.pool) })
	return err
}

func TestFolderDeleteWritesTheJournalBeforeTheFirstCommit(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	seedShootA(r)
	checked := false
	r.eng.Hook = func(p HookPoint, op *Op, i int) error {
		if p == HookBeforeCommit && i == 0 {
			checked = true
			disk := r.onDisk()
			if len(disk) != 1 || disk[0].ID != op.ID || disk[0].PendingSteps() != 2 || disk[0].Kind != OpFolderDelete {
				t.Errorf("the entry must be on disk with both steps pending before the first commit: %+v", disk)
			}
			if got := r.core.commits(); len(got) != 0 {
				t.Errorf("no member may be touched before the entry is written: %v", got)
			}
		}
		return nil
	}
	res, err := r.deleteFolder("shoot-a")
	if err != nil || !checked {
		t.Fatalf("delete: %v (hook ran: %v)", err, checked)
	}
	if res.Pending() != 0 || stepStates(res.Op) != "applied applied" || len(res.Op.TrashIDs()) != 2 || res.Op.Finished == 0 {
		t.Fatalf("result: %s %+v", stepStates(res.Op), res.Op)
	}
	// One folder-delete per holder; the parent rule of the core does not apply at the root.
	if got := strings.Join(r.core.commits(), " | "); got != "1 folder-delete shoot-a | 2 folder-delete shoot-a" {
		t.Fatalf("member commits: %s", got)
	}
	if r.core.tree(1) != "root.txt" || r.core.tree(2) != "shoot-b/x.bin" {
		t.Fatalf("trees after the delete: %q / %q", r.core.tree(1), r.core.tree(2))
	}
	if got := r.names(""); got != "shoot-b/ root.txt" {
		t.Fatalf("root listing: %s", got)
	}
	if disk := r.onDisk(); len(disk) != 1 || !disk[0].Done() {
		t.Fatalf("the finished entry stays as history: %+v", disk)
	}

	// What is not a folder is refused and leaves no entry.
	for path, want := range map[string]error{"nowhere": ErrNotFound, "root.txt": ErrInvalidArgument, "a//b": ErrInvalidArgument} {
		if _, err := r.deleteFolder(path); !errors.Is(err, want) {
			t.Fatalf("delete of %q: %v, want %v", path, err, want)
		}
	}
	if len(r.onDisk()) != 1 {
		t.Fatal("a refused delete must not be journalled")
	}
}

func TestFolderDeleteSurvivesACrashBetweenMemberCommits(t *testing.T) {
	for _, tc := range []struct {
		name      string
		point     HookPoint
		step      int
		wantFirst string // how step 1 ends up
		replayed  string // member commits of the replay
	}{
		// Member 1 took its commit, the journal does not know: the replay asks again, the core
		// answers not_found, and that is recorded as done.
		{"after the first commit, before its record", HookAfterCommit, 0, ResultAlreadyApplied, "1 folder-delete shoot-a | 2 folder-delete shoot-a"},
		// The journal knows about member 1: only member 2 is replayed.
		{"after the first step was recorded", HookAfterRecord, 0, ResultApplied, "2 folder-delete shoot-a"},
		{"before the second commit", HookBeforeCommit, 1, ResultApplied, "2 folder-delete shoot-a"},
		// Nothing was committed at all.
		{"before the first commit", HookBeforeCommit, 0, ResultApplied, "1 folder-delete shoot-a | 2 folder-delete shoot-a"},
		// Everything was committed, only the last record is missing.
		{"after the last commit, before its record", HookAfterCommit, 1, ResultApplied, "2 folder-delete shoot-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newOpsRig(t, 1, 2)
			seedShootA(r)
			r.crashAt(tc.point, tc.step)
			if _, err := r.deleteFolder("shoot-a"); !errors.Is(err, errCrash) {
				t.Fatalf("the run must stop at the crash point: %v", err)
			}
			// Restart: the journal is read from disk again.
			r.reopen()
			pending := r.journal.Pending(r.pool.ID)
			if len(pending) != 1 {
				t.Fatalf("the entry must be pending after the crash: %+v", r.onDisk())
			}
			// Whatever the members hold, no surface shows the folder any more.
			if got := r.names(""); got != "shoot-b/ root.txt" {
				t.Fatalf("listing between crash and replay: %s", got)
			}
			if r.kind("shoot-a/IMG_2.CR3") != KindNone || r.kind("shoot-a") != KindNone {
				t.Fatal("a path below the deleted folder must be gone before the replay")
			}

			r.core.resetLog()
			sum := r.eng.Reconcile(r.ctx())
			if len(sum.Errors) != 0 || sum.Pending != 0 {
				t.Fatalf("replay: %+v", sum)
			}
			if got := strings.Join(r.core.commits(), " | "); got != tc.replayed {
				t.Fatalf("replayed commits: %q, want %q", got, tc.replayed)
			}
			op := r.journal.Ops()[0]
			if !op.Done() || op.Steps[0].Result != tc.wantFirst || op.Steps[1].Result == "" {
				t.Fatalf("entry after the replay: %s", stepStates(op))
			}
			if r.core.tree(1) != "root.txt" || r.core.tree(2) != "shoot-b/x.bin" {
				t.Fatalf("trees after the replay: %q / %q", r.core.tree(1), r.core.tree(2))
			}

			// A second replay, and a second restart, do nothing at all.
			r.core.resetLog()
			r.eng.Reconcile(r.ctx())
			r.reopen()
			r.eng.Reconcile(r.ctx())
			if got := r.core.commits(); len(got) != 0 {
				t.Fatalf("a finished entry was replayed: %v", got)
			}
		})
	}
}

func TestReplayOfAnAppliedStepIsANoOp(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	seedShootA(r)
	r.crashAt(HookAfterCommit, 0)
	if _, err := r.deleteFolder("shoot-a"); !errors.Is(err, errCrash) {
		t.Fatal(err)
	}
	r.reopen()
	// While the daemon was down nothing could write. The replay of step 1 finds the folder gone
	// on member 1 and must leave everything else there exactly as it is.
	before := r.core.tree(1)
	r.eng.Reconcile(r.ctx())
	if r.core.tree(1) != before {
		t.Fatalf("the replay changed member 1: %q -> %q", before, r.core.tree(1))
	}
	op := r.journal.Ops()[0]
	if s := op.Steps[0]; s.State != StepDone || s.Result != ResultAlreadyApplied || s.TrashID != "" || s.Attempts != 1 {
		t.Fatalf("the replayed step: %+v", s)
	}

	// `not_found` only counts when the source really is gone. A move whose parent folder is
	// missing also answers not_found; that must stay pending, not be taken for "done".
	r2 := newOpsRig(t, 1, 2)
	r2.core.put(1, "a/src.bin")
	r2.core.put(2, "b/dst.bin")
	path, parent := "a/src.bin", "b/dst.bin"
	op2 := &Op{ID: testID(0x55), Kind: OpMoveOverwrite, Pool: r2.pool.ID, Created: 1, Ordered: true, Steps: []Step{
		{DirID: dirOf(1), Action: ActFolderRename, Args: map[string]string{ArgPath: "nothere", ArgNewPath: "x"}, State: StepPending},
		{DirID: dirOf(1), Action: ActFileMove, Args: map[string]string{ArgPath: path, ArgNewPath: parent}, State: StepPending},
	}}
	if err := r2.journal.Add(op2); err != nil {
		t.Fatal(err)
	}
	r2.core.member(1).failAlways["move"] = fmt.Errorf("%w: parent folder does not exist", ErrNotFound)
	r2.eng.Reconcile(r2.ctx())
	got := r2.journal.Ops()[0]
	if got.Steps[0].Result != ResultAlreadyApplied {
		t.Fatalf("a rename whose source is gone is done: %s", stepStates(got))
	}
	if s := got.Steps[1]; s.State != StepPending || s.ErrorCode != StepErrFailed || !strings.Contains(s.Error, "still there") {
		t.Fatalf("a not_found with the source still in place must stay pending: %+v", s)
	}
	if got.Status() != OpStuck {
		t.Fatalf("status: %s", got.Status())
	}
}

func TestFolderDeleteWithAMemberOfflineHidesAtOnceAndFinishesWhenItReturns(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	seedShootA(r)
	r.core.setAway(2, true)
	if got := r.names("shoot-a"); got != "sub/ IMG_1.CR3 IMG_2.CR3!" {
		t.Fatalf("before the delete: %s", got)
	}

	res, err := r.deleteFolder("shoot-a")
	if err != nil {
		t.Fatalf("a delete with a member away is accepted: %v", err)
	}
	if res.Pending() != 1 || stepStates(res.Op) != "applied pending:unavailable" || res.Op.Status() != OpWaiting {
		t.Fatalf("result: %s (%s)", stepStates(res.Op), res.Op.Status())
	}
	// Hidden at once, on every way of looking: listing, resolve, the facts placement decides on.
	if got := r.names(""); got != "shoot-b/! root.txt" {
		t.Fatalf("root listing right after the delete: %s", got)
	}
	for _, p := range []string{"shoot-a", "shoot-a/IMG_2.CR3", "shoot-a/IMG_1.CR3"} {
		if r.kind(p) != KindNone {
			t.Fatalf("%s must be gone at once", p)
		}
	}
	if r.core.tree(2) != "shoot-a/ shoot-a/IMG_2.CR3 shoot-b/x.bin" {
		t.Fatalf("member 2 is away and cannot have changed: %q", r.core.tree(2))
	}
	// A pending delete behind its hide filter does not hold up other writes.
	if err := r.gate(); err != nil {
		t.Fatalf("write gate with a waiting delete: %v", err)
	}
	// The same name can be used again; it lands on the member that is there.
	pl := r.eng.Planner(r.ctx(), r.pool)
	if place, err := pl.Upload("shoot-a/IMG_2.CR3", 1); err != nil || place.Member.Seq != 1 || place.Existing() {
		t.Fatalf("upload of a path that was deleted on the member that is away: %+v %v", place, err)
	}
	if _, err := pl.NewFolder("shoot-a"); err != nil {
		t.Fatalf("the folder name is free again: %v", err)
	}
	r.core.put(1, "shoot-a/IMG_2.CR3")

	// The store returns. Until the step has run there, member 2 still shows nothing of the old
	// folder and takes no new file below it, although it holds the most files of that group.
	r.core.setAway(2, false)
	if got := r.names("shoot-a"); got != "IMG_2.CR3" {
		t.Fatalf("listing after the store returned, before the replay: %s", got)
	}
	if place, err := pl.Upload("shoot-a/IMG_9.CR3", 1); err != nil || place.Member.Seq != 1 {
		t.Fatalf("a member with a pending delete must not take new files below it: %+v %v", place, err)
	}
	// Outside the hidden folder member 2 is a normal member again.
	if place, err := pl.Upload("shoot-b/y.bin", 1); err != nil || place.Member.Seq != 2 {
		t.Fatalf("placement outside the hidden folder: %+v %v", place, err)
	}

	// The next request that touches the pool replays the step.
	r.core.resetLog()
	r.eng.BeforeRequest(r.ctx(), r.pool.ID)
	if got := strings.Join(r.core.commits(), " | "); got != "2 folder-delete shoot-a" {
		t.Fatalf("replay on the first request after the store returned: %s", got)
	}
	if r.journal.HasPending(r.pool.ID) || len(r.eng.Hides()) != 0 {
		t.Fatalf("the entry must be finished: %+v", r.journal.Ops())
	}
	if r.core.tree(2) != "shoot-b/x.bin" {
		t.Fatalf("member 2 after the replay: %q", r.core.tree(2))
	}
	// The file written under the same name while the disk was away is untouched.
	if r.core.tree(1) != "root.txt shoot-a/IMG_2.CR3" || r.names("shoot-a") != "IMG_2.CR3" {
		t.Fatalf("member 1 after the replay: %q, listing %q", r.core.tree(1), r.names("shoot-a"))
	}
	// Without pending steps a request costs no probe and no commit.
	r.core.resetLog()
	r.eng.BeforeRequest(r.ctx(), r.pool.ID)
	if len(r.core.commits()) != 0 {
		t.Fatal("nothing left to replay")
	}
}

func TestFolderDeleteWaitsWithoutCommandsWhileTheStoreIsAway(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	seedShootA(r)
	r.core.setAway(2, true)
	if _, err := r.deleteFolder("shoot-a"); err != nil {
		t.Fatal(err)
	}
	r.core.resetLog()
	before := r.onDisk()[0]
	// Requests and timer passes while the store is away: no command is run on any member, and
	// the journal file is not rewritten.
	for i := 0; i < 3; i++ {
		r.eng.BeforeRequest(r.ctx(), r.pool.ID)
		r.eng.Reconcile(r.ctx())
	}
	if got := r.core.commits(); len(got) != 0 {
		t.Fatalf("commands while the store is away: %v", got)
	}
	if after := r.onDisk()[0]; after.Steps[1].Attempts != 0 || after.Steps[1].Updated != before.Steps[1].Updated {
		t.Fatalf("the waiting step was rewritten: %+v", after.Steps[1])
	}
	// The timer finishes it when the store is back, without any request.
	r.core.setAway(2, false)
	if sum := r.eng.Reconcile(r.ctx()); sum.Replayed != 1 || sum.Pending != 0 {
		t.Fatalf("timer pass after the store returned: %+v", sum)
	}
}

func TestFolderRenameAcrossMembersCarriesTheExplicitRows(t *testing.T) {
	r := newOpsRig(t, 1, 2, 3)
	seedShootA(r)
	res, err := r.moveFolder("shoot-a", "shoot-z", FolderMove{})
	if err != nil {
		t.Fatalf("rename: %v", err)
	}
	if res.DestExisted || stepStates(res.Op) != "applied applied" || !res.Op.Ordered || res.Op.Blocking() {
		t.Fatalf("result: %s %+v", stepStates(res.Op), res.Op)
	}
	if got := strings.Join(r.core.commits(), " | "); got != "1 folder-rename shoot-a shoot-z | 2 folder-rename shoot-a shoot-z" {
		t.Fatalf("member commits: %s", got)
	}
	if r.core.tree(1) != "root.txt shoot-z/IMG_1.CR3 shoot-z/sub/IMG_3.CR3" || r.core.tree(2) != "shoot-b/x.bin shoot-z/ shoot-z/IMG_2.CR3" {
		t.Fatalf("trees: %q / %q", r.core.tree(1), r.core.tree(2))
	}
	// The folder's attributes live on the lowest-seq explicit holder; they moved with it.
	if got := r.core.member(2).folders["shoot-z"]; got != 1700000000 {
		t.Fatalf("the explicit row of member 2 lost its modification time: %d", got)
	}
	if m, err := r.eng.Planner(r.ctx(), r.pool).Folder("shoot-z"); err != nil || m.Seq != 2 {
		t.Fatalf("the attributes of the renamed folder are on member %d (%v), want 2", m.Seq, err)
	}
	if r.kind("shoot-a") != KindNone || r.names("shoot-z") != "sub/ IMG_1.CR3 IMG_2.CR3" {
		t.Fatalf("after the rename: old %s, new %q", r.kind("shoot-a"), r.names("shoot-z"))
	}
	// Member 3 holds nothing of the folder and got no commit.
	if r.core.tree(3) != "" {
		t.Fatalf("member 3: %q", r.core.tree(3))
	}
}

func TestFolderRenameIsRefusedWhenAHolderIsOffline(t *testing.T) {
	r := newOpsRig(t, 1, 2, 3)
	seedShootA(r)
	r.core.put(3, "elsewhere/y.bin")
	before := r.core.tree(1) + "|" + r.core.tree(2) + "|" + r.core.tree(3)

	r.core.setAway(2, true)
	_, err := r.moveFolder("shoot-a", "shoot-z", FolderMove{})
	pe := wantKind(t, "rename with a holder away", err, ErrUnavailable)
	if pe.Seq != 2 {
		t.Fatalf("the refusal must name member 2: %+v", pe)
	}
	if st, retry, _ := ErrorStatus(err); st != 503 || retry != RetryAfterSeconds {
		t.Fatalf("status %d retry %d, want 503 with Retry-After", st, retry)
	}
	if got := r.core.commits(); len(got) != 0 {
		t.Fatalf("a refused rename must not touch any member: %v", got)
	}
	if len(r.onDisk()) != 0 || r.core.tree(1)+"|"+r.core.tree(2)+"|"+r.core.tree(3) != before {
		t.Fatal("a refused rename must change nothing and journal nothing")
	}
	// A member that is away but holds nothing of the folder does not matter.
	r.core.setAway(2, false)
	r.core.setAway(3, true)
	if _, err := r.moveFolder("shoot-a", "shoot-z", FolderMove{}); err != nil {
		t.Fatalf("rename with an uninvolved member away: %v", err)
	}
	// But it does when it holds something at the destination, whatever the policy.
	r.core.setAway(3, false)
	r.core.put(3, "taken/old.bin")
	r.core.setAway(3, true)
	for _, opt := range []FolderMove{{Dest: DestReplace}, {Dest: DestReplaceEmptyFolder}} {
		if _, err := r.moveFolder("shoot-z", "taken", opt); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("destination on a member that is away (policy %d): %v", opt.Dest, err)
		}
	}
	_, err = r.moveFolder("shoot-z", "taken", FolderMove{})
	if pe := wantKind(t, "destination exists on a member that is away", err, ErrConflict); pe.Clash != ClashFolderAtPath || pe.Seq != 3 {
		t.Fatalf("conflict: %+v", pe)
	}
}

func TestFolderRenameDestinationChecksAcrossMembers(t *testing.T) {
	seed := func() *opsRig {
		r := newOpsRig(t, 1, 2)
		seedShootA(r)
		r.core.put(2, "taken/file.bin", "afile")
		r.core.mkdir(1, "empty", 0)
		r.core.mkdir(2, "empty", 0)
		return r
	}
	r := seed()
	cases := []struct {
		name      string
		from, to  string
		opt       FolderMove
		want      error
		wantClash Clash
	}{
		{"missing source", "nowhere", "x", FolderMove{}, ErrNotFound, ""},
		{"source is a file", "root.txt", "x", FolderMove{}, ErrInvalidArgument, ClashFileAtPath},
		{"same path", "shoot-a", "shoot-a", FolderMove{}, ErrInvalidArgument, ""},
		{"into itself", "shoot-a", "shoot-a/inner", FolderMove{}, ErrInvalidArgument, ""},
		{"onto its parent chain", "shoot-a/sub", "shoot-a", FolderMove{}, ErrInvalidArgument, ""},
		{"invalid destination", "shoot-a", "x//y", FolderMove{}, ErrInvalidArgument, ""},
		{"folder at the destination on the other member", "shoot-a", "taken", FolderMove{}, ErrConflict, ClashFolderAtPath},
		{"file at the destination on the other member", "shoot-a", "afile", FolderMove{}, ErrConflict, ClashFileAtPath},
		{"empty folder at the destination, never merged", "shoot-a", "empty", FolderMove{}, ErrConflict, ClashFolderAtPath},
		{"a parent of the destination is a file on the other member", "shoot-a", "afile/x", FolderMove{Dest: DestReplace}, ErrConflict, ClashFileAtAncestor},
		{"move: a folder cannot replace a file", "shoot-a", "afile", FolderMove{Dest: DestReplaceEmptyFolder}, ErrNotDirectory, ClashFileAtPath},
		{"move: the destination folder is not empty", "shoot-a", "taken", FolderMove{Dest: DestReplaceEmptyFolder}, ErrNotEmpty, ClashFolderAtPath},
		{"move: the destination has no parent", "shoot-a", "nodir/x", FolderMove{RequireParent: true}, ErrNotFound, ClashParentMissing},
	}
	before := r.core.tree(1) + "|" + r.core.tree(2)
	for _, c := range cases {
		_, err := r.moveFolder(c.from, c.to, c.opt)
		pe := wantKind(t, c.name, err, c.want)
		if pe.Clash != c.wantClash {
			t.Fatalf("%s: clash %q, want %q", c.name, pe.Clash, c.wantClash)
		}
	}
	if len(r.onDisk()) != 0 || len(r.core.commits()) != 0 || r.core.tree(1)+"|"+r.core.tree(2) != before {
		t.Fatal("a refused rename must change nothing and journal nothing")
	}
	// Without RequireParent the destination's parent need not exist (the core's folder-rename).
	if _, err := r.moveFolder("shoot-a", "nodir/x", FolderMove{}); err != nil {
		t.Fatalf("folder-rename into a new parent: %v", err)
	}

	// `move` replaces an empty folder: it is removed on every member that holds it, first.
	r = seed()
	res, err := r.moveFolder("shoot-a", "empty", FolderMove{Dest: DestReplaceEmptyFolder, RequireParent: true})
	if err != nil || !res.DestExisted {
		t.Fatalf("move onto an empty folder: %+v %v", res, err)
	}
	if got := strings.Join(r.core.commits(), " | "); got != "1 rmdir empty | 2 rmdir empty | 1 folder-rename shoot-a empty | 2 folder-rename shoot-a empty" {
		t.Fatalf("commits: %s", got)
	}
	if r.names("empty") != "sub/ IMG_1.CR3 IMG_2.CR3" {
		t.Fatalf("after the move: %q", r.names("empty"))
	}

	// WebDAV Overwrite: T: whatever is at the destination goes into the bin of its member first.
	r = seed()
	if res, err = r.moveFolder("shoot-a", "taken", FolderMove{Dest: DestReplace, RequireParent: true}); err != nil || !res.DestExisted {
		t.Fatalf("replace a folder: %+v %v", res, err)
	}
	if got := strings.Join(r.core.commits(), " | "); got != "2 folder-delete taken | 1 folder-rename shoot-a taken | 2 folder-rename shoot-a taken" {
		t.Fatalf("commits: %s", got)
	}
	if r.names("taken") != "sub/ IMG_1.CR3 IMG_2.CR3" || len(res.Op.TrashIDs()) != 1 {
		t.Fatalf("after replacing: %q, bin items %v", r.names("taken"), res.Op.TrashIDs())
	}
	if res, err = r.moveFolder("taken", "afile", FolderMove{Dest: DestReplace}); err != nil || !res.DestExisted {
		t.Fatalf("replace a file: %+v %v", res, err)
	}
	if r.kind("afile") != KindFolder || r.kind("afile/IMG_2.CR3") != KindFile {
		t.Fatal("the folder must have taken the place of the file")
	}
}

func TestFolderRenameSurvivesACrashBetweenMemberCommits(t *testing.T) {
	for _, tc := range []struct {
		name  string
		point HookPoint
	}{
		{"after the first commit, before its record", HookAfterCommit},
		{"after the first step was recorded", HookAfterRecord},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newOpsRig(t, 1, 2)
			seedShootA(r)
			r.crashAt(tc.point, 0)
			if _, err := r.moveFolder("shoot-a", "shoot-z", FolderMove{}); !errors.Is(err, errCrash) {
				t.Fatalf("the run must stop at the crash point: %v", err)
			}
			// Half applied: member 1 renamed, member 2 not.
			if r.core.tree(1) != "root.txt shoot-z/IMG_1.CR3 shoot-z/sub/IMG_3.CR3" || r.core.tree(2) != "shoot-a/ shoot-a/IMG_2.CR3 shoot-b/x.bin" {
				t.Fatalf("trees at the crash: %q / %q", r.core.tree(1), r.core.tree(2))
			}
			r.reopen()
			if !r.journal.Blocking(r.pool.ID) {
				t.Fatal("a half-applied rename must block other writes")
			}
			// While the second member cannot take its commit, every write to the pool is refused.
			r.core.setAway(2, true)
			if err := r.gate(); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("write gate with a half-applied rename: %v", err)
			}
			if _, err := r.moveFolder("shoot-b", "shoot-c", FolderMove{}); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("another folder operation while a rename is half applied: %v", err)
			}
			// The store is back: the next write finishes the rename first and then goes ahead.
			r.core.setAway(2, false)
			if err := r.gate(); err != nil {
				t.Fatalf("write gate after the store returned: %v", err)
			}
			op := r.journal.Ops()[0]
			if !op.Done() {
				t.Fatalf("entry: %s", stepStates(op))
			}
			if r.core.tree(1) != "root.txt shoot-z/IMG_1.CR3 shoot-z/sub/IMG_3.CR3" || r.core.tree(2) != "shoot-b/x.bin shoot-z/ shoot-z/IMG_2.CR3" {
				t.Fatalf("trees after the replay: %q / %q", r.core.tree(1), r.core.tree(2))
			}
			if got := r.core.member(2).folders["shoot-z"]; got != 1700000000 {
				t.Fatalf("the explicit row lost its modification time in the replay: %d", got)
			}
		})
	}
}

func (r *opsRig) rmdir(path string) (*OpResult, error) {
	var res *OpResult
	var err error
	r.locked(func() { res, err = r.eng.RemoveEmptyFolder(r.ctx(), r.pool, path) })
	return res, err
}

func TestRmdirChecksEmptinessAcrossAllMembers(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	// "both" is explicit and empty on both members; "half" is empty on member 1 but holds a
	// file on member 2; "one" is explicit on member 1 only.
	r.core.mkdir(1, "both", 0)
	r.core.mkdir(2, "both", 0)
	r.core.mkdir(1, "half", 0)
	r.core.put(2, "half/x.bin", "file.txt")
	r.core.mkdir(1, "one", 0)

	// Not empty on the other member: refused, also though member 1 alone would say "empty".
	_, err := r.rmdir("half")
	wantKind(t, "children on the other member", err, ErrNotEmpty)
	// The other member is away and holds files there: nobody can say, 503.
	r.core.setAway(2, true)
	_, err = r.rmdir("half")
	wantKind(t, "children on a member that is away", err, ErrUnavailable)
	r.core.setAway(2, false)
	if _, err = r.rmdir("nowhere"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing folder: %v", err)
	}
	if _, err = r.rmdir("file.txt"); !errors.Is(err, ErrNotDirectory) {
		t.Fatalf("a file: %v", err)
	}
	if len(r.onDisk()) != 0 || len(r.core.commits()) != 0 {
		t.Fatal("a refused rmdir must change nothing and journal nothing")
	}

	// Empty everywhere: removed on every member that holds it.
	res, err := r.rmdir("both")
	if err != nil || stepStates(res.Op) != "applied applied" {
		t.Fatalf("rmdir of a folder that is empty on both members: %v %+v", err, res)
	}
	if got := strings.Join(r.core.commits(), " | "); got != "1 rmdir both | 2 rmdir both" {
		t.Fatalf("commits: %s", got)
	}
	if r.kind("both") != KindNone {
		t.Fatal("the folder must be gone")
	}
	if res, err = r.rmdir("one"); err != nil || len(res.Op.Steps) != 1 {
		t.Fatalf("rmdir of a folder on one member: %v", err)
	}

	// An empty folder whose explicit row is also on a member that is away: gone at once, and
	// that member's row is removed when it returns.
	r.core.mkdir(1, "late", 0)
	r.core.mkdir(2, "late", 0)
	r.core.setAway(2, true)
	if res, err = r.rmdir("late"); err != nil || res.Pending() != 1 || r.kind("late") != KindNone {
		t.Fatalf("rmdir with a holder away: %v pending %d kind %s", err, res.Pending(), r.kind("late"))
	}
	r.core.setAway(2, false)
	r.eng.BeforeRequest(r.ctx(), r.pool.ID)
	if r.journal.HasPending(r.pool.ID) || strings.Contains(r.core.tree(2), "late") {
		t.Fatalf("the row on member 2 must be removed when it returns: %q", r.core.tree(2))
	}
}

func (r *opsRig) moveFileOver(from, to string, replaceFolder bool) (*OpResult, error) {
	var res *OpResult
	var err error
	r.locked(func() {
		if err = r.eng.WriteGate(r.ctx(), r.pool); err == nil {
			res, err = r.eng.MoveFileOver(r.ctx(), r.pool, from, to, replaceFolder)
		}
	})
	return res, err
}

func TestMoveOverAFileOnAnotherMember(t *testing.T) {
	seed := func() *opsRig {
		r := newOpsRig(t, 1, 2)
		r.core.put(1, "a/src.bin", "keep.txt")
		r.core.put(2, "b/dst.bin", "b/other.bin")
		return r
	}
	r := seed()
	// The planner says that a plain move will not do.
	plan, err := r.eng.Planner(r.ctx(), r.pool).Move("a/src.bin", "b/dst.bin", true)
	if err != nil || plan.Replace == nil || plan.Replace.Seq != 2 || plan.Member.Seq != 1 {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	res, err := r.moveFileOver("a/src.bin", "b/dst.bin", false)
	if err != nil || !res.DestExisted || stepStates(res.Op) != "applied applied" || len(res.Op.TrashIDs()) != 1 {
		t.Fatalf("move over another member's file: %v %+v", err, res)
	}
	// Bin the destination on member 2, create the parent on member 1 (it lived on member 2
	// only), then move. The file stays on its member.
	if got := strings.Join(r.core.commits(), " | "); got != "2 delete b/dst.bin | 1 folder-create b | 1 move a/src.bin b/dst.bin" {
		t.Fatalf("commits: %s", got)
	}
	if r.core.tree(1) != "a/ b/ b/dst.bin keep.txt" || r.core.tree(2) != "b/ b/other.bin" {
		t.Fatalf("trees: %q / %q", r.core.tree(1), r.core.tree(2))
	}

	// Killed after the destination was binned: the replay moves the source.
	for _, point := range []HookPoint{HookAfterCommit, HookAfterRecord} {
		r = seed()
		r.crashAt(point, 0)
		if _, err := r.moveFileOver("a/src.bin", "b/dst.bin", false); !errors.Is(err, errCrash) {
			t.Fatal(err)
		}
		if r.core.tree(1) != "a/src.bin keep.txt" || r.core.tree(2) != "b/ b/other.bin" {
			t.Fatalf("%s: trees at the crash: %q / %q", point, r.core.tree(1), r.core.tree(2))
		}
		r.reopen()
		if sum := r.eng.Reconcile(r.ctx()); sum.Pending != 0 {
			t.Fatalf("%s: replay: %+v", point, sum)
		}
		if r.core.tree(1) != "a/ b/ b/dst.bin keep.txt" || r.core.tree(2) != "b/ b/other.bin" {
			t.Fatalf("%s: trees after the replay: %q / %q", point, r.core.tree(1), r.core.tree(2))
		}
	}

	// The member holding the destination is away: refused, nothing changed.
	r = seed()
	r.core.setAway(2, true)
	if _, err := r.eng.Planner(r.ctx(), r.pool).Move("a/src.bin", "b/dst.bin", true); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("plan with the destination's member away: %v", err)
	}
	if _, err := r.moveFileOver("a/src.bin", "b/dst.bin", false); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("move with the destination's member away: %v", err)
	}
	if len(r.onDisk()) != 0 || len(r.core.commits()) != 0 {
		t.Fatal("a refused move must change nothing and journal nothing")
	}

	// A folder at the destination: refused, unless the surface asked to replace it (WebDAV
	// Overwrite: T), in which case every holder bins its part first.
	r = seed()
	r.core.put(1, "b/sub/deep.bin")
	if _, err := r.moveFileOver("keep.txt", "b", false); !errors.Is(err, ErrIsFolder) {
		t.Fatalf("a file over a folder: %v", err)
	}
	if res, err = r.moveFileOver("keep.txt", "b", true); err != nil || !res.DestExisted {
		t.Fatalf("a file replacing a folder: %v", err)
	}
	if got := strings.Join(r.core.commits(), " | "); got != "1 folder-delete b | 2 folder-delete b | 1 move keep.txt b" {
		t.Fatalf("commits: %s", got)
	}
	if r.kind("b") != KindFile || r.core.tree(2) != "" {
		t.Fatalf("after replacing the folder: %s, member 2 %q", r.kind("b"), r.core.tree(2))
	}
}

func TestStuckEntriesAreRetriedAndReported(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	seedShootA(r)
	r.core.member(2).failAlways["folder-delete"] = errFakeBroken
	res, err := r.deleteFolder("shoot-a")
	if err != nil {
		t.Fatalf("the delete is accepted once it is journalled: %v", err)
	}
	if res.Op.Status() != OpStuck || stepStates(res.Op) != "applied pending:error" || !strings.Contains(res.Op.Steps[1].Error, "injected failure") {
		t.Fatalf("after a hard failure: %s %s", res.Op.Status(), stepStates(res.Op))
	}
	// Hidden all the same: the delete was accepted.
	if r.kind("shoot-a/IMG_2.CR3") != KindNone {
		t.Fatal("the folder must be hidden although member 2 failed")
	}
	// Requests do not hammer a failing step: within the pause nothing is tried.
	r.core.resetLog()
	for i := 0; i < 5; i++ {
		r.eng.BeforeRequest(r.ctx(), r.pool.ID)
	}
	if got := r.core.commits(); len(got) != 0 {
		t.Fatalf("a failing step was retried on every request: %v", got)
	}
	// After the pause a request tries again; the timer always does.
	r.clock = r.clock.Add(DefaultRetryAfter + time.Second)
	r.eng.BeforeRequest(r.ctx(), r.pool.ID)
	if got := r.core.commits(); len(got) != 1 {
		t.Fatalf("one retry after the pause: %v", got)
	}
	r.eng.Reconcile(r.ctx())
	if got := r.journal.Ops()[0].Steps[1]; got.Attempts != 3 || got.State != StepPending {
		t.Fatalf("attempts are counted: %+v", got)
	}
	// The cause is fixed: the timer finishes the entry.
	delete(r.core.member(2).failAlways, "folder-delete")
	if sum := r.eng.Reconcile(r.ctx()); sum.Replayed != 1 || sum.Pending != 0 {
		t.Fatalf("replay after the fix: %+v", sum)
	}

	// An action this build does not know is kept, never run, and reported as stuck.
	unknown := &Op{ID: testID(0x66), Kind: "pool_purge", Pool: r.pool.ID, Created: 1,
		Steps: []Step{{DirID: dirOf(1), Action: "trash_purge", State: StepPending}}}
	if err := r.journal.Add(unknown); err != nil {
		t.Fatal(err)
	}
	r.core.resetLog()
	r.eng.Reconcile(r.ctx())
	got := r.journal.Pending(r.pool.ID)
	if len(got) != 1 || got[0].Status() != OpStuck || got[0].Steps[0].ErrorCode != StepErrUnsupported || len(r.core.commits()) != 0 {
		t.Fatalf("unknown action: %+v, commits %v", got, r.core.commits())
	}

	// A member that is no longer a live directory, or not a member at all, keeps its step
	// pending with a reason; nothing is assumed done.
	r2 := newOpsRig(t, 1, 2)
	seedShootA(r2)
	r2.core.setAway(2, true)
	if _, err := r2.deleteFolder("shoot-a"); err != nil {
		t.Fatal(err)
	}
	r2.core.setAway(2, false)
	r2.core.member(2).missing = true
	r2.eng.Reconcile(r2.ctx())
	if s := r2.journal.Ops()[0].Steps[1]; s.State != StepPending || s.ErrorCode != "member_missing" {
		t.Fatalf("a step on a member that is gone: %+v", s)
	}
	stray := sampleOp(7, delStep(9, StepPending))
	stray.Pool = r2.pool.ID
	if err := r2.journal.Add(stray); err != nil {
		t.Fatal(err)
	}
	r2.eng.Reconcile(r2.ctx())
	if s := r2.journal.Ops()[1].Steps[0]; s.State != StepPending || s.ErrorCode != "not_a_member" {
		t.Fatalf("a step on a directory that is no member: %+v", s)
	}
	// An entry of a pool the registry does not know.
	orphan := sampleOp(8, delStep(1, StepPending))
	orphan.Pool = testID(0xbad)
	if err := r2.journal.Add(orphan); err != nil {
		t.Fatal(err)
	}
	r2.eng.Reconcile(r2.ctx())
	if s := r2.journal.Ops()[2].Steps[0]; s.State != StepPending || s.ErrorCode != "pool_missing" {
		t.Fatalf("a step of an unknown pool: %+v", s)
	}
}

func TestAMemberWithAPendingStepTakesNoPartInARename(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	seedShootA(r)
	r.core.put(2, "shoot-a/old/x.bin")
	// A delete of shoot-a/old is stuck on member 2, which is otherwise fine.
	r.core.member(2).failAlways["folder-delete"] = errFakeBroken
	if _, err := r.deleteFolder("shoot-a/old"); err != nil {
		t.Fatal(err)
	}
	// Renaming shoot-a now would move what the pending step is about out from under its hide
	// filter. It is refused until the step is done.
	_, err := r.moveFolder("shoot-a", "shoot-z", FolderMove{})
	if pe := wantKind(t, "rename over a pending step", err, ErrUnavailable); pe.Seq != 2 {
		t.Fatalf("the refusal must name member 2: %+v", pe)
	}
	delete(r.core.member(2).failAlways, "folder-delete")
	r.eng.Reconcile(r.ctx())
	if _, err := r.moveFolder("shoot-a", "shoot-z", FolderMove{}); err != nil {
		t.Fatalf("rename after the pending step ran: %v", err)
	}
	if strings.Contains(r.core.tree(2), "old/x.bin") {
		t.Fatalf("the deleted sub-folder came back: %q", r.core.tree(2))
	}
}

func TestEngineIsSafeForConcurrentUse(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	for i := 0; i < 20; i++ {
		r.core.put(1, fmt.Sprintf("f%02d/a.bin", i))
		r.core.put(2, fmt.Sprintf("f%02d/b.bin", i))
	}
	r.core.setAway(2, true)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				r.eng.BeforeRequest(r.ctx(), r.pool.ID)
				_, _ = r.eng.List(r.ctx(), r.pool.Members, "")
				r.eng.Reconcile(r.ctx())
				_ = r.journal.Hides()
			}
		}()
	}
	for i := 0; i < 20; i++ {
		if i == 10 {
			r.core.setAway(2, false)
		}
		if _, err := r.deleteFolder(fmt.Sprintf("f%02d", i)); err != nil {
			t.Errorf("delete f%02d: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
	if sum := r.eng.Reconcile(r.ctx()); sum.Pending != 0 {
		t.Fatalf("pending after everything returned: %+v", sum)
	}
	if r.core.tree(1) != "" || r.core.tree(2) != "" {
		t.Fatalf("every folder was deleted: %q / %q", r.core.tree(1), r.core.tree(2))
	}
	for _, op := range r.journal.Ops() {
		for _, s := range op.Steps {
			if s.State != StepDone {
				t.Fatalf("unfinished step: %+v", op)
			}
		}
	}
}
