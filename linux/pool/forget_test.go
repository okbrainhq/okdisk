package pool

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// "Forget lost disk" against the fake core: the order of the steps, every refusal, a daemon that
// dies after each step, and what is left of the store.

// forgetRig is a pool of three members whose member 2 holds files on a store that is lost.
func forgetRig(t *testing.T) *opsRig {
	t.Helper()
	r := newOpsRig(t, 1, 2, 3)
	r.core.putFile(1, "shoot-a/IMG_1.CR3", 10, "one", "")
	r.core.putFile(2, "shoot-a/IMG_2.CR3", 20, "two", "420:-1:1700000000000000000")
	r.core.putFile(2, "shoot-b/deep/x.bin", 30, "three", "")
	r.core.putFile(2, "root.txt", 5, "four", "")
	r.core.putFile(3, "keep/k.bin", 7, "five", "")
	r.core.setLost(2)
	return r
}

func (r *opsRig) forget(seq int) (*ForgetResult, error) {
	var res *ForgetResult
	var err error
	r.locked(func() { res, err = r.eng.ForgetMember(r.ctx(), r.pool.ID, seq) })
	return res, err
}

func (r *opsRig) seqs() string {
	r.t.Helper()
	reg, err := r.store.Snapshot()
	if err != nil {
		r.t.Fatal(err)
	}
	p := reg.Pool(r.pool.ID)
	if p == nil {
		return "<gone>"
	}
	var out []string
	for _, m := range sortedBySeq(p.Members) {
		out = append(out, fmt.Sprint(m.Seq))
	}
	return strings.Join(out, " ")
}

// current returns the pool as the registry holds it now.
func (r *opsRig) current() *Pool {
	r.t.Helper()
	reg, err := r.store.Snapshot()
	if err != nil {
		r.t.Fatal(err)
	}
	p := reg.Pool(r.pool.ID)
	if p == nil {
		r.t.Fatal("the pool is not in the registry")
	}
	return p
}

// lostList reads a list of lost files: its header, its file lines by path, and its summary.
func lostList(t *testing.T, path string) (map[string]any, map[string]map[string]any, map[string]any) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var header, summary map[string]any
	files := map[string]map[string]any{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var line map[string]any
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			t.Fatalf("line %q: %v", sc.Text(), err)
		}
		switch line["type"] {
		case "header":
			header = line
		case "file":
			files[line["path"].(string)] = line
		case "summary":
			summary = line
		default:
			t.Fatalf("unknown line %v", line)
		}
	}
	return header, files, summary
}

func count(log []string, entry string) int {
	n := 0
	for _, l := range log {
		if l == entry {
			n++
		}
	}
	return n
}

func diskCode(err error) string {
	var de *DiskError
	if errors.As(err, &de) {
		return de.Code
	}
	return ""
}

func TestForgetExportsTheListThenForgetsThenUnregisters(t *testing.T) {
	r := forgetRig(t)
	if got := r.names("shoot-a"); got != "IMG_1.CR3 IMG_2.CR3!" {
		t.Fatalf("before: %q", got)
	}
	// When the core is asked to forget, the list must be on disk already, complete.
	listPath := ""
	r.eng.Hook = func(point HookPoint, op *Op, step int) error {
		if point == HookBeforeCommit && op.Steps[step].Action == ActDirForget {
			listPath = filepath.Join(LostDirPath(r.dir), op.Steps[step].Args[ArgFile])
			_, files, summary := lostList(t, listPath)
			if len(files) != 3 || summary["complete"] != true {
				t.Errorf("the list at the moment of the forget: %v %v", files, summary)
			}
			if r.core.where(2) != WhereLive || count(r.core.commits(), "2 dir-forget") != 0 {
				t.Error("the member was forgotten before its list was written")
			}
		}
		return nil
	}
	res, err := r.forget(2)
	if err != nil {
		t.Fatal(err)
	}
	if listPath == "" {
		t.Fatal("the forget step did not run")
	}
	header, files, summary := lostList(t, listPath)
	if header["format"] != LostFilesFormat || header["pool"] != r.pool.ID || header["pool_name"] != "raw" || header["member"] != float64(2) ||
		header["dir"] != dirOf(2) || header["store"] != testID(0x5002) || header["index_available"] != true {
		t.Fatalf("header: %v", header)
	}
	if f := files["shoot-a/IMG_2.CR3"]; f == nil || f["size"] != float64(20) || f["sha256"] != shaFor("two") {
		t.Fatalf("file line: %v", f)
	}
	if files["shoot-b/deep/x.bin"] == nil || files["root.txt"] == nil || files["shoot-a/IMG_1.CR3"] != nil {
		t.Fatalf("files in the list: %v", files)
	}
	if summary["files"] != float64(3) || summary["bytes"] != float64(55) {
		t.Fatalf("summary: %v", summary)
	}
	if res.File != filepath.Base(listPath) || res.LostFiles != 3 || res.LostBytes != 55 || !res.StoreUnregistered || res.StoreKept != "" || res.StorePending {
		t.Fatalf("result: %+v", res)
	}
	infos, err := ListLostFiles(LostDirPath(r.dir))
	if err != nil || len(infos) != 1 || infos[0].Files != 3 || infos[0].Bytes != 55 || !infos[0].Complete || infos[0].Member != 2 {
		t.Fatalf("ListLostFiles: %v %+v", err, infos)
	}

	// The core forgot the directory once, then lost the store; the registry lost the member.
	log := r.core.commits()
	if count(log, "2 dir-forget") != 1 || count(log, "unregister "+testID(0x5002)) != 1 || log[len(log)-1] != "unregister "+testID(0x5002) {
		t.Fatalf("commands: %v", log)
	}
	if r.seqs() != "1 3" || r.core.where(2) != WhereAbsent {
		t.Fatalf("members %q, member 2 %s", r.seqs(), r.core.where(2))
	}
	if op := r.journal.Get(res.Op.ID); op == nil || !op.Done() || stepStates(op) != "applied applied applied" {
		t.Fatalf("entry: %v", stepStates(res.Op))
	}

	// The pool goes on with the other members and no longer lists what was lost.
	r.pool = r.current()
	if got := r.names(""); got != "keep/ shoot-a/" {
		t.Fatalf("root after the forget: %q", got)
	}
	if got := r.names("shoot-a"); got != "IMG_1.CR3" {
		t.Fatalf("shoot-a after the forget: %q", got)
	}
	if pl, err := r.eng.Planner(r.ctx(), r.pool).Upload("shoot-a/IMG_2.CR3", 1); err != nil || pl.Member.Seq != 1 {
		t.Fatalf("upload of a lost path: %+v %v", pl, err)
	}
	if rep := r.checkDisks(); len(rep.Findings) != 0 {
		t.Fatalf("check after the forget: %+v", rep.Findings)
	}
}

// checkDisks runs `pool check` over the registry, the whole catalog and the journal of the rig.
func (r *opsRig) checkDisks(returned ...ReturnedDir) CheckReport {
	r.t.Helper()
	reg, err := r.store.Snapshot()
	if err != nil {
		r.t.Fatal(err)
	}
	cat, err := r.core.Catalog(r.ctx())
	if err != nil {
		r.t.Fatal(err)
	}
	rep, err := Check(CheckInput{Registry: reg, Dirs: cat.Dirs, Ops: r.journal.Ops(), Hides: r.journal.Hides(), Returned: returned,
		List: func(ids []string, folder string) (ListFacts, error) { return r.core.ListFacts(r.ctx(), ids, folder) }})
	if err != nil {
		r.t.Fatal(err)
	}
	return rep
}

func TestForgetIsRefusedUnlessTheStoreIsMissing(t *testing.T) {
	untouched := func(t *testing.T, r *opsRig) {
		t.Helper()
		if r.seqs() != "1 2 3" || r.core.where(2) != WhereLive {
			t.Fatalf("members %q, member 2 %s", r.seqs(), r.core.where(2))
		}
		if infos, _ := ListLostFiles(LostDirPath(r.dir)); len(infos) != 0 {
			t.Fatalf("a list was left behind: %+v", infos)
		}
		if len(r.journal.Pending("")) != 0 {
			t.Fatalf("an entry was left pending: %v", r.journal.Pending(""))
		}
		if count(r.core.commits(), "unregister "+testID(0x5002)) != 0 {
			t.Fatal("the store was unregistered")
		}
	}
	t.Run("the store is online", func(t *testing.T) {
		r := forgetRig(t)
		r.core.member(2).away, r.core.member(2).lost = false, false
		_, err := r.forget(2)
		if diskCode(err) != CodeStoreReachable || !errors.Is(err, ErrPoolState) {
			t.Fatalf("got %v", err)
		}
		if st, _, _ := ErrorStatus(err); st != 409 {
			t.Fatalf("status %d", st)
		}
		untouched(t, r)
		if len(r.journal.Ops()) != 0 {
			t.Fatal("a refused forget wrote a journal entry")
		}
	})
	t.Run("the store is away but not missing", func(t *testing.T) {
		r := forgetRig(t)
		r.core.member(2).lost = false
		if _, err := r.forget(2); diskCode(err) != CodeStoreNotMissing {
			t.Fatalf("got %v", err)
		}
		untouched(t, r)
	})
	t.Run("no such member", func(t *testing.T) {
		r := forgetRig(t)
		_, err := r.forget(7)
		if diskCode(err) != CodeNoMember || !errors.Is(err, ErrNotFound) {
			t.Fatalf("got %v", err)
		}
		untouched(t, r)
	})
	t.Run("the core refuses", func(t *testing.T) {
		// The daemon saw a missing store; the core sees something it does not (for example a
		// retired copy of the directory on another store).
		r := forgetRig(t)
		r.core.member(2).failAlways["dir-forget"] = errFakeRefused
		_, err := r.forget(2)
		if diskCode(err) != CodeForgetRefused {
			t.Fatalf("got %v", err)
		}
		untouched(t, r)
		ops := r.journal.Ops()
		if len(ops) != 1 || !ops[0].Done() || stepStates(ops[0]) != "applied cancelled cancelled" || ops[0].Args[ArgRefused] == "" {
			t.Fatalf("entry: %v %v", stepStates(ops[0]), ops[0].Args)
		}
		if got := r.names("shoot-a"); got != "IMG_1.CR3 IMG_2.CR3!" {
			t.Fatalf("the member's files are still listed as away: %q", got)
		}
	})
	t.Run("the forget fails for another reason", func(t *testing.T) {
		r := forgetRig(t)
		r.core.member(2).fail["dir-forget"] = errFakeBroken
		if _, err := r.forget(2); !errors.Is(err, errFakeBroken) {
			t.Fatalf("got %v", err)
		}
		untouched(t, r)
		// Nothing is left that would stop a second try.
		if _, err := r.forget(2); err != nil {
			t.Fatal(err)
		}
		if r.seqs() != "1 3" {
			t.Fatalf("members %q", r.seqs())
		}
	})
	t.Run("the list cannot be written", func(t *testing.T) {
		r := forgetRig(t)
		if err := os.WriteFile(LostDirPath(r.dir), []byte("in the way"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := r.forget(2); err == nil {
			t.Fatal("forgot a member without its list")
		}
		if count(r.core.commits(), "2 dir-forget") != 0 || r.seqs() != "1 2 3" || len(r.journal.Pending("")) != 0 {
			t.Fatalf("commands %v members %q", r.core.commits(), r.seqs())
		}
	})
	t.Run("the member is in the bin", func(t *testing.T) {
		r := forgetRig(t)
		r.locked(func() {
			if _, err := r.eng.DeletePool(r.ctx(), r.pool.ID); err != nil {
				t.Fatal(err)
			}
		})
		// Members 1 and 3 are in the bin; member 2 could not be deleted and is forgettable.
		if _, err := r.forget(1); diskCode(err) != CodeMemberInBin {
			t.Fatalf("got %v", err)
		}
		if _, err := r.forget(2); err != nil {
			t.Fatal(err)
		}
		if r.seqs() != "1 3" {
			t.Fatalf("members %q", r.seqs())
		}
	})
	t.Run("a drain is running", func(t *testing.T) {
		r := forgetRig(t)
		r.core.member(2).away, r.core.member(2).lost = false, false
		r.locked(func() {
			if _, err := r.eng.StartDrain(r.ctx(), r.pool.ID, DrainRequest{Seq: 3}); err != nil {
				t.Fatal(err)
			}
		})
		// A drain does not refuse the forget of a disk that is lost (it may be the very reason
		// the drain cannot go on); a disk that is there is refused for that.
		if _, err := r.forget(3); diskCode(err) != CodeStoreReachable {
			t.Fatalf("got %v", err)
		}
		r.core.setLost(2)
		if _, err := r.forget(2); err != nil {
			t.Fatalf("got %v", err)
		}
		if r.seqs() != "1 3" {
			t.Fatalf("members %q", r.seqs())
		}
	})
}

func TestForgetResumesAfterADaemonThatDiedAtEveryStep(t *testing.T) {
	type stop struct {
		point HookPoint
		step  int
	}
	var stops []stop
	for step := 0; step < 3; step++ {
		for _, p := range []HookPoint{HookBeforeCommit, HookAfterCommit, HookAfterRecord} {
			stops = append(stops, stop{p, step})
		}
	}
	stops = append(stops, stop{HookForgotten, 1})
	for _, s := range stops {
		t.Run(fmt.Sprintf("%s step %d", s.point, s.step), func(t *testing.T) {
			r := forgetRig(t)
			r.eng.Hook = func(point HookPoint, op *Op, step int) error {
				if point == s.point && step == s.step {
					return errCrash
				}
				return nil
			}
			if _, err := r.forget(2); !errors.Is(err, errCrash) {
				t.Fatalf("got %v", err)
			}
			forgotten := r.core.where(2) == WhereAbsent
			// Whatever the daemon had reached: nobody is served an error, and a member the
			// core has forgotten is no longer listed.
			if forgotten {
				infos, _ := ListLostFiles(LostDirPath(r.dir))
				if len(infos) != 1 || !infos[0].Complete || infos[0].Files != 3 {
					t.Fatalf("the member is forgotten and its list is not there: %+v", infos)
				}
			}
			l, err := r.eng.List(r.ctx(), r.current().Members, "shoot-a")
			if err != nil {
				t.Fatalf("listing after the daemon died: %v", err)
			}
			if forgotten && len(l.Entries) != 1 {
				t.Fatalf("a forgotten member is still listed: %+v", l.Entries)
			}

			// The next start.
			r.reopen()
			if sum := r.eng.Reconcile(r.ctx()); len(sum.Errors) != 0 || sum.Pending != 0 {
				t.Fatalf("reconcile: %+v", sum)
			}
			log := r.core.commits()
			if count(log, "2 dir-forget") != 1 || count(log, "unregister "+testID(0x5002)) != 1 {
				t.Fatalf("the member must be forgotten once and the store unregistered once: %v", log)
			}
			if r.seqs() != "1 3" || r.core.where(2) != WhereAbsent {
				t.Fatalf("members %q, member 2 %s", r.seqs(), r.core.where(2))
			}
			infos, _ := ListLostFiles(LostDirPath(r.dir))
			if len(infos) != 1 || !infos[0].Complete || infos[0].Files != 3 || infos[0].Bytes != 55 {
				t.Fatalf("the list after the restart: %+v", infos)
			}
			ops := r.journal.Ops()
			if len(ops) != 1 || !ops[0].Done() {
				t.Fatalf("entry: %v", stepStates(ops[0]))
			}
			r.pool = r.current()
			if got := r.names("shoot-a"); got != "IMG_1.CR3" {
				t.Fatalf("shoot-a: %q", got)
			}
		})
	}
}

func TestForgetAbandonsWhenTheDiskIsBackAtTheRestart(t *testing.T) {
	// The daemon dies after the list is written. Before it starts again, the disk is plugged in.
	r := forgetRig(t)
	r.eng.Hook = func(point HookPoint, op *Op, step int) error {
		if point == HookBeforeCommit && step == 1 {
			return errCrash
		}
		return nil
	}
	if _, err := r.forget(2); !errors.Is(err, errCrash) {
		t.Fatalf("got %v", err)
	}
	r.core.member(2).away, r.core.member(2).lost = false, false
	r.reopen()
	if sum := r.eng.Reconcile(r.ctx()); sum.Pending != 0 {
		t.Fatalf("reconcile: %+v", sum)
	}
	if r.seqs() != "1 2 3" || r.core.where(2) != WhereLive {
		t.Fatalf("members %q, member 2 %s", r.seqs(), r.core.where(2))
	}
	if infos, _ := ListLostFiles(LostDirPath(r.dir)); len(infos) != 0 {
		t.Fatalf("the list of a forget that did not happen: %+v", infos)
	}
	if got := r.names("shoot-a"); got != "IMG_1.CR3 IMG_2.CR3" {
		t.Fatalf("shoot-a: %q", got)
	}
}

func TestForgetKeepsAStoreThatHoldsOtherDirectories(t *testing.T) {
	t.Run("a live directory", func(t *testing.T) {
		r := forgetRig(t)
		// A plain directory on the lost store.
		r.core.members[dirOf(9)] = &fakeMember{seq: 9, files: map[string]int64{}, folders: map[string]int64{}, fail: map[string]error{},
			failAlways: map[string]error{}, name: "docs", store: testID(0x5002), gen: 1, away: true, lost: true}
		res, err := r.forget(2)
		if err != nil {
			t.Fatal(err)
		}
		if res.StoreUnregistered || !strings.Contains(res.StoreKept, "1 other directories") || res.StorePending {
			t.Fatalf("result: %+v", res)
		}
		if count(r.core.commits(), "unregister "+testID(0x5002)) != 0 || stepStates(res.Op) != "applied applied skipped" {
			t.Fatalf("commands %v, entry %s", r.core.commits(), stepStates(res.Op))
		}
		if r.seqs() != "1 3" {
			t.Fatalf("members %q", r.seqs())
		}
	})
	t.Run("a directory in the bin", func(t *testing.T) {
		r := forgetRig(t)
		r.core.members[dirOf(9)] = &fakeMember{seq: 9, files: map[string]int64{}, folders: map[string]int64{}, fail: map[string]error{},
			failAlways: map[string]error{}, name: "old", store: testID(0x5001), gen: 1, trash: testID(0x7777)}
		res, err := r.forget(2)
		if err != nil {
			t.Fatal(err)
		}
		if res.StoreUnregistered || !strings.Contains(res.StoreKept, "in the bin") {
			t.Fatalf("result: %+v", res)
		}
	})
	t.Run("the unregister fails now and is retried", func(t *testing.T) {
		r := forgetRig(t)
		r.core.unregisterErr = errFakeBroken
		res, err := r.forget(2)
		if err != nil {
			t.Fatal(err)
		}
		if !res.StorePending || res.StoreUnregistered || r.seqs() != "1 3" {
			t.Fatalf("result: %+v members %q", res, r.seqs())
		}
		// The pool is free for the next operation although the store is still owed.
		if busy := r.eng.PendingDiskOp(r.pool.ID); busy != nil {
			t.Fatalf("still busy: %v", busy.ID)
		}
		r.core.unregisterErr = nil
		if sum := r.eng.Reconcile(r.ctx()); sum.Pending != 0 || sum.Replayed != 1 {
			t.Fatalf("reconcile: %+v", sum)
		}
		if !r.core.unregistered[testID(0x5002)] {
			t.Fatal("the store was not unregistered by the reconciler")
		}
	})
}

func TestForgetLetsAPoolThatIsBeingDeletedPermanentlyFinish(t *testing.T) {
	r := forgetRig(t)
	r.locked(func() {
		if _, err := r.eng.DeletePool(r.ctx(), r.pool.ID); err != nil {
			t.Fatal(err)
		}
		res, err := r.eng.PurgePool(r.ctx(), r.pool.ID)
		if err != nil || res.Removed {
			t.Fatalf("purge: %+v %v", res, err)
		}
	})
	// Member 2 is a live directory on a disk that is gone: its dir-delete can never run.
	if r.core.where(1) != WherePurged || r.core.where(2) != WhereLive || r.seqs() != "1 2 3" {
		t.Fatalf("before the forget: %s %s %q", r.core.where(1), r.core.where(2), r.seqs())
	}
	res, err := r.forget(2)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Removed || res.Pool != nil || r.seqs() != "<gone>" {
		t.Fatalf("result %+v, registry %q", res, r.seqs())
	}
	if pending := r.journal.Pending(""); len(pending) != 0 {
		t.Fatalf("pending after the forget: %d", len(pending))
	}
}

func TestForgetOfAMemberTheCatalogNoLongerKnows(t *testing.T) {
	r := forgetRig(t)
	r.core.member(2).gone = true
	if _, err := r.eng.List(r.ctx(), r.pool.Members, ""); !errors.Is(err, ErrMemberFailed) {
		t.Fatalf("a vanished member: %v", err)
	}
	res, err := r.forget(2)
	if err != nil {
		t.Fatal(err)
	}
	infos, _ := ListLostFiles(LostDirPath(r.dir))
	if len(infos) != 1 || infos[0].IndexAvailable || infos[0].Files != 0 || !infos[0].Complete {
		t.Fatalf("list: %+v", infos)
	}
	if r.seqs() != "1 3" || count(r.core.commits(), "2 dir-forget") != 0 || res.StoreUnregistered {
		t.Fatalf("members %q, commands %v, result %+v", r.seqs(), r.core.commits(), res)
	}
	r.pool = r.current()
	if got := r.names(""); got != "keep/ shoot-a/" {
		t.Fatalf("root: %q", got)
	}
}

func TestForgetDownToOneMemberIsServedAndReported(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	r.core.putFile(1, "a/one.bin", 1, "one", "")
	r.core.putFile(2, "a/two.bin", 2, "two", "")
	r.core.setLost(2)
	// A pending delete that waits for the lost disk is closed with the member.
	r.locked(func() {
		if _, err := r.eng.DeleteFolder(r.ctx(), r.pool, "a"); err != nil {
			t.Fatal(err)
		}
	})
	if len(r.journal.Pending(r.pool.ID)) != 1 {
		t.Fatal("the folder delete should wait for member 2")
	}
	if _, err := r.forget(2); err != nil {
		t.Fatal(err)
	}
	if pending := r.journal.Pending(r.pool.ID); len(pending) != 0 {
		t.Fatalf("still pending: %s", stepStates(pending[0]))
	}
	_, files, _ := lostList(t, filepath.Join(LostDirPath(r.dir), mustOne(t, r).Name))
	if f := files["a/two.bin"]; f == nil || f["pending_delete"] != true {
		t.Fatalf("a file whose delete was pending: %v", files)
	}
	r.pool = r.current()
	if len(r.pool.Members) != 1 {
		t.Fatalf("members: %v", r.pool.Members)
	}
	if pl, err := r.eng.Planner(r.ctx(), r.pool).Upload("b/new.bin", 1); err != nil || pl.Member.Seq != 1 {
		t.Fatalf("upload into a pool of one member: %+v %v", pl, err)
	}
	rep := r.checkDisks()
	if len(rep.Findings) != 1 || rep.Findings[0].Kind != FindMembersBelowMinimum {
		t.Fatalf("check: %+v", rep.Findings)
	}
}

func mustOne(t *testing.T, r *opsRig) LostFileInfo {
	t.Helper()
	infos, err := ListLostFiles(LostDirPath(r.dir))
	if err != nil || len(infos) != 1 {
		t.Fatalf("lists: %v %+v", err, infos)
	}
	return infos[0]
}

func TestCheckReportsAForgottenMemberThatIsBack(t *testing.T) {
	r := forgetRig(t)
	name := r.core.member(2).name
	if _, err := r.forget(2); err != nil {
		t.Fatal(err)
	}
	// The disk is plugged in again: a store holds dirs/<member 2>. The registry and the catalog
	// know nothing of it, and nothing in the pool layer brings it back.
	r.core.member(2).away, r.core.member(2).lost = false, false
	r.reopen()
	r.eng.Reconcile(r.ctx())
	if r.seqs() != "1 3" {
		t.Fatalf("members %q", r.seqs())
	}
	rep := r.checkDisks(ReturnedDir{DirID: dirOf(2), Name: name, StoreID: testID(0x5002)}, ReturnedDir{DirID: testID(0x99), Name: "docs", StoreID: testID(0x5002)})
	if len(rep.Findings) != 1 {
		t.Fatalf("findings: %+v", rep.Findings)
	}
	f := rep.Findings[0]
	if f.Kind != FindForgottenReturned || f.Pool != r.pool.ID || f.PoolName != "raw" || len(f.Members) != 1 || f.Members[0] != 2 || f.Dir != dirOf(2) || rep.OK {
		t.Fatalf("finding: %+v", f)
	}
}

func TestLostFileNames(t *testing.T) {
	name := LostFileName(testID(1), 12, testID(2))
	if !ValidLostFileName(name) {
		t.Fatalf("%q", name)
	}
	for _, bad := range []string{"", "lost-.jsonl", "lost-a/b.jsonl", "../lost-a.jsonl", "lost-A.jsonl", "lost-a.json", "pools.json", "lost-a..jsonl", strings.Repeat("a", 200)} {
		if ValidLostFileName(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}
