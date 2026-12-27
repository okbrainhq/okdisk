package core_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"okdisk/tests/testutil"
)

// Bin items of a live directory, or a whole directory in the bin, purged while every store of the
// directory was missing from disk: the purge is recorded in the catalog only and must survive the
// stores coming back without masking genuine corruption or resurrecting purged entries.

const detachedKeep = "keep/live.txt"

var detachedKeepData = []byte("precious")

type detachedLab struct {
	e    *testutil.Env
	did  string
	gone []byte // payload of the purged file
	old  string // trash id of old.txt
	more string // trash id of other.txt
}

// newDetachedLab makes a live directory on every store: a live file and two bin items.
func newDetachedLab(t *testing.T, r int) *detachedLab {
	t.Helper()
	e := testutil.NewEnv(t, r)
	e.RegisterAll()
	l := &detachedLab{e: e, gone: []byte("purged payload")}
	l.did = testutil.Str(e.Mkdir("t", r), "id")
	e.PutOK(l.did, detachedKeep, detachedKeepData)
	e.PutOK(l.did, "old.txt", l.gone)
	e.PutOK(l.did, "other.txt", []byte("other"))
	l.old = testutil.Str(e.OK("delete", l.did, "old.txt"), "trash_id")
	l.more = testutil.Str(e.OK("delete", l.did, "other.txt"), "trash_id")
	return l
}

func (l *detachedLab) away(args ...string) {
	l.e.T.Helper()
	l.hide()
	l.e.OK(args...)
	l.unhide()
}

func (l *detachedLab) hide() {
	for _, p := range l.e.Paths {
		l.e.Hide(p)
	}
}

func (l *detachedLab) unhide() {
	for _, p := range l.e.Paths {
		l.e.Unhide(p)
	}
}

func (l *detachedLab) receipts() int {
	l.e.T.Helper()
	db := mustOpenSQLite(l.e.T, filepath.Join(l.e.State, "okdisk.db"))
	defer db.Close()
	return len(mustQuery(l.e.T, db, "SELECT key FROM meta WHERE key LIKE 'detached_purge/"+l.did+"/%'"))
}

func (l *detachedLab) exec(sql string, args ...any) {
	l.e.T.Helper()
	db := mustOpenSQLite(l.e.T, filepath.Join(l.e.State, "okdisk.db"))
	defer db.Close()
	mustExec(l.e.T, db, sql, args...)
}

// healthy: reads work, the bin holds exactly want, and check agrees with the stores' history.
func (l *detachedLab) healthy(want ...string) {
	l.e.T.Helper()
	if got := getBytes(l.e, l.did, detachedKeep); !bytes.Equal(got, detachedKeepData) {
		l.e.T.Fatalf("live file: got %q", got)
	}
	list := l.e.OK("list", l.did)
	if !testutil.Bool(list, "index_verified") || !testutil.Bool(list, "head_proven") {
		l.e.T.Fatalf("listing is not proven: %v", list)
	}
	items := binItems(l.e)
	if len(items) != len(want) {
		l.e.T.Fatalf("bin: got %v want %v", items, want)
	}
	for _, id := range want {
		if items[id] == nil {
			l.e.T.Fatalf("bin lacks %s: %v", id, items)
		}
	}
	if chk := l.e.OK("check"); !testutil.Bool(chk, "healthy") {
		l.e.T.Fatalf("check is not healthy: %v", chk)
	}
}

// rebuiltBin is the bin of a catalog rebuilt from the given store paths (defaults to all stores).
func (l *detachedLab) rebuiltBin(name string, paths ...string) map[string]map[string]any {
	l.e.T.Helper()
	if len(paths) == 0 {
		paths = l.e.Paths
	}
	cand, _ := l.e.Rebuild(name, paths, testutil.RunOpts{ExpectOK: true})
	state := filepath.Join(l.e.Root, name+".state")
	if err := os.Mkdir(state, 0o700); err != nil {
		l.e.T.Fatal(err)
	}
	l.e.OKState(state, "promote", cand)
	return binItems(l.e, state)
}

func checkDirConsistent(t *testing.T, chk map[string]any, dirID string) bool {
	t.Helper()
	for _, raw := range testutil.Slice(chk, "dirs") {
		m := raw.(map[string]any)
		if testutil.Str(m, "id") == dirID {
			return testutil.Bool(m, "index_consistent")
		}
	}
	t.Fatalf("dir %s missing from check output: %v", dirID, chk)
	return false
}

func TestDetachedTrash_StoreReturnsAfterBinWasEmptied(t *testing.T) {
	for _, r := range []int{1, 2} {
		l := newDetachedLab(t, r)
		l.away("trash-empty")
		l.healthy()
		if n := l.receipts(); n != 2 {
			t.Fatalf("R=%d: expected 2 receipts, got %d", r, n)
		}
		// reads never publish anything
		if g := dirGen(l.e, l.did); g != 6 {
			t.Fatalf("R=%d: reads moved the head to %d", r, g)
		}
		l.e.Err("not_found", "trash-restore", l.old)
		// the first write publishes the purge (one commit for the whole bin), then itself
		l.e.PutOK(l.did, "new.txt", []byte("new"))
		if g, n := dirGen(l.e, l.did), l.receipts(); g != 8 || n != 0 {
			t.Fatalf("R=%d: after a write: generation %d, %d receipts", r, g, n)
		}
		l.healthy()
		// later writes, new bin items and a normal purge work as usual
		again := testutil.Str(l.e.OK("delete", l.did, "new.txt"), "trash_id")
		l.e.OK("folder-create", l.did, "f")
		l.healthy(again)
		if bin := l.rebuiltBin("settled.db"); len(bin) != 1 || bin[again] == nil {
			t.Fatalf("R=%d: the stores' history still holds purged items: %v", r, bin)
		}
		l.e.OK("trash-empty")
		l.healthy()

		// trash-empty on an already-empty bin settles pending live-dir receipts too (purged=0)
		l2 := newDetachedLab(t, r)
		g := dirGen(l2.e, l2.did)
		l2.away("trash-empty")
		l2.healthy()
		if n := testutil.Int(l2.e.OK("trash-empty"), "purged"); n != 0 {
			t.Fatalf("R=%d: trash-empty on already-empty bin reported purged=%d", r, n)
		}
		if got, rec := dirGen(l2.e, l2.did), l2.receipts(); got != g+1 || rec != 0 {
			t.Fatalf("R=%d: after settling trash-empty: gen=%d want %d, receipts=%d want 0", r, got, g+1, rec)
		}
		l2.healthy()
		if bin := l2.rebuiltBin("empty-settled.db"); len(bin) != 0 {
			t.Fatalf("R=%d: purged items still in store history after trash-empty: %v", r, bin)
		}
	}
}

func TestDetachedTrash_SinglePurgeKeepsOtherItems(t *testing.T) {
	l := newDetachedLab(t, 1)
	l.away("trash-purge", l.old)
	l.healthy(l.more)
	l.e.Err("not_found", "trash-restore", l.old)
	l.e.OK("trash-restore", l.more)
	if got := getBytes(l.e, l.did, "other.txt"); string(got) != "other" {
		t.Fatalf("restored: %q", got)
	}
	if n := l.receipts(); n != 0 {
		t.Fatalf("%d receipts after a write", n)
	}
	l.healthy()
	if bin := l.rebuiltBin("single.db"); len(bin) != 0 {
		t.Fatalf("purged item is back: %v", bin)
	}

	// a purge after the return publishes the earlier one too, item by item or all at once
	for _, args := range [][]string{{"trash-purge"}, {"trash-empty"}} {
		l = newDetachedLab(t, 1)
		l.away("trash-purge", l.old)
		if args[0] == "trash-purge" {
			args = append(args, l.more)
		}
		l.e.OK(args...)
		if n := l.receipts(); n != 0 {
			t.Fatalf("%v: %d receipts left", args, n)
		}
		l.healthy()
	}

	// binned folder subtree (multiple trash rows under one trash_id) purged offline and restored/settled
	l = newDetachedLab(t, 1)
	l.e.OK("folder-create", l.did, "sub")
	l.e.PutOK(l.did, "sub/a.txt", []byte("alpha"))
	l.e.PutOK(l.did, "sub/b.txt", []byte("beta"))
	subBin := testutil.Str(l.e.OK("folder-delete", l.did, "sub"), "trash_id")
	l.away("trash-purge", subBin)
	l.healthy(l.old, l.more)
	l.e.Err("not_found", "trash-restore", subBin)
	l.e.OK("folder-create", l.did, "sub")
	if n := l.receipts(); n != 0 {
		t.Fatalf("%d receipts left after settling binned folder", n)
	}
	l.healthy(l.old, l.more)
	if bin := l.rebuiltBin("folder-settled.db"); len(bin) != 2 || bin[subBin] != nil {
		t.Fatalf("purged folder resurrected in store history: %v", bin)
	}

	// dir-delete settles pending item receipts before binning the directory (never leaves orphan item receipts)
	l = newDetachedLab(t, 1)
	l.away("trash-purge", l.old)
	binID := testutil.Str(l.e.OK("dir-delete", l.did), "trash_id")
	if n := l.receipts(); n != 0 {
		t.Fatalf("dir-delete left %d item receipts behind", n)
	}
	l.e.OK("trash-restore", binID)
	l.healthy(l.more)
}

func TestDetachedTrash_MultiReceiptPartialSettleDoesNotCache(t *testing.T) {
	// Three bin items: two purged offline individually, one kept in the bin.
	// Settling publishes item-by-item (trash_purge). After the first commit settles and the second
	// crashes before deciding, the remaining receipt must still have no cached proof masking it.
	l := newDetachedLab(t, 1)
	l.e.PutOK(l.did, "third.txt", []byte("third"))
	third := testutil.Str(l.e.OK("delete", l.did, "third.txt"), "trash_id")
	l.hide()
	l.e.OK("trash-purge", l.old)
	l.e.OK("trash-purge", l.more)
	l.unhide()
	if n := l.receipts(); n != 2 {
		t.Fatalf("expected 2 receipts, got %d", n)
	}
	// Crash after_pending during the first trash_purge
	code, doc := l.e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "after_pending"}}, "folder-create", l.did, "f")
	if code != testutil.CrashExit {
		t.Fatalf("expected crash, got %d %v", code, doc)
	}
	// repair resolves the first in-doubt trash_purge (1 receipt left), then crashes at after_prepare
	// before deciding the second trash_purge
	code, doc = l.e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "after_prepare"}}, "repair", l.did)
	if code != testutil.CrashExit {
		t.Fatalf("expected crash during second settle, got %d %v", code, doc)
	}
	if n := l.receipts(); n != 1 {
		t.Fatalf("expected 1 receipt left after partial settle, got %d", n)
	}
	// Reads still work, and no advisory proof cache may exist while a receipt remains
	l.healthy(third)
	if pathExists(filepath.Join(l.e.State, "proof", l.did)) {
		t.Fatalf("proof cache must not be populated while detached receipts remain")
	}
	// Complete repair settles the second receipt and restores normal proof caching
	l.e.OK("repair", l.did)
	if n := l.receipts(); n != 0 {
		t.Fatalf("expected 0 receipts after repair, got %d", n)
	}
	l.healthy(third)
	if !pathExists(filepath.Join(l.e.State, "proof", l.did)) {
		t.Fatalf("proof cache should be populated once all detached receipts are settled")
	}
	if bin := l.rebuiltBin("multi.db"); len(bin) != 1 || bin[third] == nil {
		t.Fatalf("unexpected bin after multi-receipt settle: %v", bin)
	}
}

func TestDetachedTrash_ReplicasReturnOneByOne(t *testing.T) {
	l := newDetachedLab(t, 2)
	l.hide()
	l.e.OK("trash-empty")
	l.e.Unhide(l.e.Paths[0])
	if got := getBytes(l.e, l.did, detachedKeep); !bytes.Equal(got, detachedKeepData) {
		t.Fatalf("live file: got %q", got)
	}
	code, doc := l.e.Put(l.did, "new.txt", []byte("new"), "", testutil.RunOpts{})
	if code == 0 || testutil.Str(doc, "error") != "replica_unavailable" {
		t.Fatalf("a write with a member away must be refused: %v", doc)
	}
	if testutil.Bool(l.e.OK("repair", l.did), "complete") || l.receipts() != 2 {
		t.Fatalf("an incomplete repair must keep the receipts")
	}
	l.e.Unhide(l.e.Paths[1])
	if !testutil.Bool(l.e.OK("repair", l.did), "complete") {
		t.Fatalf("repair is not complete")
	}
	if n := l.receipts(); n != 0 {
		t.Fatalf("%d receipts after a complete repair", n)
	}
	l.healthy()
	l.e.PutOK(l.did, "new.txt", []byte("new"))
	l.healthy()
}

func TestDetachedTrash_DoesNotHideDamage(t *testing.T) {
	damage := map[string]func(*detachedLab){
		"live row lost":       func(l *detachedLab) { l.exec("DELETE FROM entries WHERE path=?", detachedKeep) },
		"live row changed":    func(l *detachedLab) { l.exec("UPDATE entries SET size=size+1 WHERE path=?", detachedKeep) },
		"other bin item lost": func(l *detachedLab) { l.exec("DELETE FROM trash_items WHERE trash_id=?", l.more) },
		"other payload lost":  func(l *detachedLab) { l.exec("DELETE FROM trash WHERE trash_id=?", l.more) },
		"receipt lost":        func(l *detachedLab) { l.exec("DELETE FROM meta WHERE key LIKE 'detached_purge/%'") },
		"receipt value changed": func(l *detachedLab) {
			l.exec("UPDATE meta SET value='999' WHERE key=?", "detached_purge/"+l.did+"/"+l.old)
		},
		"malformed receipt key": func(l *detachedLab) {
			l.exec("INSERT INTO meta(key,value) VALUES(?,'1')", "detached_purge/"+l.did+"/not-a-32-hex-id")
		},
		"foreign receipt": func(l *detachedLab) {
			l.exec("INSERT INTO meta(key,value) VALUES(?,'1')", "detached_purge/"+l.did+"/"+strings.Repeat("0", 32))
		},
		"receipt of an item still in the bin": func(l *detachedLab) {
			l.exec("INSERT INTO meta(key,value) VALUES(?,'1')", "detached_purge/"+l.did+"/"+l.more)
		},
		"whole-dir receipt on live dir": func(l *detachedLab) {
			l.exec("INSERT INTO meta(key,value) VALUES(?,'x')", "detached_purge/"+l.did)
		},
	}
	for name, hurt := range damage {
		for _, warm := range []bool{false, true} {
			sub := name
			if warm {
				sub += "/warm"
			}
			t.Run(sub, func(t *testing.T) {
				l := newDetachedLab(t, 1)
				l.away("trash-purge", l.old)
				if warm {
					// Reads must never warm a proof cache that can later mask receipt loss/tamper.
					l.healthy(l.more)
				}
				gen := dirGen(l.e, l.did)
				hurt(l)
				l.e.Err("corrupt", "get", l.did, detachedKeep, filepath.Join(l.e.Root, "out"))
				l.e.Err("corrupt", "list", l.did)
				l.e.Err("corrupt", "folder-create", l.did, "f")
				if code, doc := l.e.Put(l.did, "new.txt", []byte("new"), "", testutil.RunOpts{}); code == 0 || testutil.Str(doc, "error") != "corrupt" {
					t.Fatalf("put on damaged catalog must return corrupt, got %d %v", code, doc)
				}
				if name != "other bin item lost" {
					l.e.Err("corrupt", "trash-purge", l.more)
				} else {
					l.e.Err("not_found", "trash-purge", l.more)
				}
				l.e.Err("corrupt", "trash-empty")
				l.e.Err("corrupt", "repair", l.did)
				l.e.Err("corrupt", "cleanup-plan")
				chk := l.e.OK("check")
				if testutil.Bool(chk, "healthy") {
					t.Fatalf("check calls a damaged index healthy: %v", chk)
				}
				if checkDirConsistent(t, chk, l.did) {
					t.Fatalf("check calls a damaged index consistent: %v", chk)
				}
				if g := dirGen(l.e, l.did); g != gen {
					t.Fatalf("damaged catalog published history: gen %d, was %d", g, gen)
				}
			})
		}
	}

	// a store that comes back as an older copy of itself still does not prove the head
	l := newDetachedLab(t, 1)
	p := l.e.Paths[0]
	if out, err := exec.Command("cp", "-a", p, p+".old").CombinedOutput(); err != nil {
		t.Fatalf("cp: %v %s", err, out)
	}
	l.e.PutOK(l.did, "late.txt", []byte("late"))
	l.hide()
	l.e.OK("trash-empty")
	if err := os.Rename(p+".old", p); err != nil {
		t.Fatal(err)
	}
	if code, doc := l.e.Put(l.did, "new.txt", []byte("new"), "", testutil.RunOpts{}); code == 0 {
		t.Fatalf("a write on a rolled back store must be refused: %v", doc)
	}
	if l.receipts() != 2 {
		t.Fatalf("receipts were settled on a store that lacks the head")
	}
}

func TestDetachedTrash_CrashAndRollback(t *testing.T) {
	crash := func(l *detachedLab, point string, args ...string) {
		t.Helper()
		code, doc := l.e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": point}}, args...)
		if code != testutil.CrashExit {
			t.Fatalf("%s: expected a crash, got %d %v", point, code, doc)
		}
	}
	// the catalog-only purge: all or nothing
	for _, tc := range []struct {
		env, point string
		purged     bool
	}{{"OKDISK_CRASH", "purge_before_commit", false}, {"OKDISK_FAIL", "db_commit", false}, {"OKDISK_CRASH", "purge_after_commit", true}} {
		l := newDetachedLab(t, 1)
		l.hide()
		if code, doc := l.e.Run(testutil.RunOpts{ExtraEnv: map[string]string{tc.env: tc.point}}, "trash-empty"); code == 0 {
			t.Fatalf("%s: no failure: %v", tc.point, doc)
		}
		want, left := 2, 2
		if tc.purged {
			left = 0
		} else {
			want = 0
		}
		if n := l.receipts(); n != want {
			t.Fatalf("%s: %d receipts, want %d", tc.point, n, want)
		}
		if n := len(binItems(l.e)); n != left {
			t.Fatalf("%s: %d bin items, want %d", tc.point, n, left)
		}
		if tc.purged {
			l.unhide()
			l.healthy()
			continue
		}
		l.unhide()
		l.healthy(l.old, l.more) // rolled back: nothing was purged
		l.away("trash-empty")    // and a retry works
		l.healthy()
	}
	// publishing it after the return: rolled forward
	for _, point := range []string{"after_prepare", "after_pending", "after_commit_store", "before_finalize"} {
		l := newDetachedLab(t, 2)
		l.away("trash-empty")
		crash(l, point, "folder-create", l.did, "f")
		if point != "after_prepare" {
			l.e.Err("in_doubt", "folder-create", l.did, "f")
		}
		if n := l.receipts(); n != 2 {
			t.Fatalf("%s: %d receipts before the purge is folded", point, n)
		}
		l.e.OK("repair", l.did)
		if n := l.receipts(); n != 0 {
			t.Fatalf("%s: %d receipts after repair", point, n)
		}
		l.healthy()
		l.e.OK("folder-create", l.did, "f")
		l.healthy()
	}
}

func TestDetachedTrash_CleanupRebalanceRebuildAndForget(t *testing.T) {
	cleanup := func(l *detachedLab) {
		for i := 0; i < 2; i++ {
			l.e.OK("cleanup-apply", testutil.Str(l.e.OK("cleanup-plan"), "plan_id"))
		}
	}
	// the payload stays until the purge is in the history, then it is reclaimed
	l := newDetachedLab(t, 1)
	obj := l.e.ObjPath(l.e.Paths[0], testutil.SHA256Hex(l.gone))
	l.away("trash-empty")
	cleanup(l)
	if !pathExists(obj) {
		t.Fatalf("cleanup removed a payload that the stores' history still references")
	}
	l.e.OK("repair", l.did)
	cleanup(l)
	if pathExists(obj) {
		t.Fatalf("cleanup kept the purged payload")
	}
	l.healthy()

	// promoting a rebuilt catalog does not bring the items back
	l = newDetachedLab(t, 1)
	l.away("trash-purge", l.old)
	cand, _ := l.e.Rebuild("cand.db", l.e.Paths, testutil.RunOpts{ExpectOK: true})
	l.e.OK("promote", cand)
	l.healthy(l.more)
	l.e.OK("trash-empty")
	l.healthy()
	cand, _ = l.e.Rebuild("cand2.db", l.e.Paths, testutil.RunOpts{ExpectOK: true})
	l.e.OK("promote", cand)
	if n := l.receipts(); n != 0 {
		t.Fatalf("%d receipts after promoting a settled history", n)
	}
	l.healthy()

	// promoting with a damaged item receipt warns and recovers the item into the bin instead of failing
	l = newDetachedLab(t, 1)
	l.away("trash-purge", l.old)
	l.exec("UPDATE meta SET value='999' WHERE key=?", "detached_purge/"+l.did+"/"+l.old)
	cand, _ = l.e.Rebuild("cand-bad.db", l.e.Paths, testutil.RunOpts{ExpectOK: true})
	doc := l.e.OK("promote", cand)
	if !strings.Contains(testutil.Str(doc["warnings"].([]any)[0].(map[string]any), "code"), "purge_not_carried") {
		t.Fatalf("promote did not warn on mismatched item receipt: %v", doc)
	}
	l.healthy(l.old, l.more)

	// a rebalance before the first write settles the purge first so the new store never gets an
	// unsettled history referencing uncopied payloads
	l = newDetachedLab(t, 1)
	l.away("trash-empty")
	from := testutil.StringSlice(l.e.DirStatus(l.did), "stores")[0]
	extraPath := l.e.AddStoreDir("extra")
	to := testutil.Str(l.e.OK("register", extraPath), "id")
	l.e.OK("rebalance", l.did, from, to)
	if n := l.receipts(); n != 0 {
		t.Fatalf("%d receipts left after rebalance", n)
	}
	l.healthy()
	cleanup(l)
	// rebuilding from the new store alone right after rebalance must have no missing objects and no resurrected items
	if bin := l.rebuiltBin("rebalanced.db", extraPath); len(bin) != 0 {
		t.Fatalf("new store still lists purged items after rebalance: %v", bin)
	}
	l.e.PutOK(l.did, "new.txt", []byte("new"))
	l.healthy()
	cleanup(l)
	l.healthy()

	// forgetting the lost directory leaves no receipts behind
	l = newDetachedLab(t, 1)
	l.hide()
	l.e.OK("trash-empty")
	l.e.OK("dir-forget", l.did)
	if n := l.receipts(); n != 0 {
		t.Fatalf("%d receipts of a forgotten directory", n)
	}
}

// A receipt is checked against the stores' history before it becomes history itself, even when a
// cached proof already vouched for the rows of a previously clean index.
func TestDetachedTrash_WarmProofCannotPublishAForeignReceipt(t *testing.T) {
	l := newDetachedLab(t, 1)
	l.away("trash-purge", l.old)
	l.healthy(l.more)
	l.exec("INSERT INTO meta(key,value) VALUES(?,'1')", "detached_purge/"+l.did+"/"+strings.Repeat("0", 32))
	gen := dirGen(l.e, l.did)
	l.e.Err("corrupt", "folder-create", l.did, "f")
	l.e.Err("corrupt", "trash-purge", l.more)
	if g := dirGen(l.e, l.did); g != gen {
		t.Fatalf("a bad receipt was published: generation %d, was %d", g, gen)
	}
	l.exec("DELETE FROM meta WHERE key LIKE '%/" + strings.Repeat("0", 32) + "'")
	l.healthy(l.more)

	// Also verify a warm cache on a clean directory (no detached purges) cannot hide a planted receipt.
	l2 := newDetachedLab(t, 1)
	l2.healthy(l2.old, l2.more) // warms STATE/proof/<dir_id>
	l2.exec("INSERT INTO meta(key,value) VALUES(?,'1')", "detached_purge/"+l2.did+"/"+strings.Repeat("0", 32))
	l2.e.Err("corrupt", "list", l2.did)
	l2.e.Err("corrupt", "folder-create", l2.did, "f")
}

// ---- a WHOLE directory in the bin, purged while all its stores were away ----

type detachedDirLab struct {
	*detachedLab
	bin  string // bin id of the directory
	live string // another directory, live, on one store
}

func newDetachedDirLab(t *testing.T, r int) *detachedDirLab {
	t.Helper()
	l := &detachedDirLab{detachedLab: newDetachedLab(t, r)}
	l.bin = testutil.Str(l.e.OK("dir-delete", l.did), "trash_id")
	l.live = testutil.Str(l.e.Mkdir("other", 1), "id")
	l.e.PutOK(l.live, detachedKeep, detachedKeepData)
	return l
}

func (l *detachedDirLab) stores() []string {
	l.e.T.Helper()
	db := mustOpenSQLite(l.e.T, filepath.Join(l.e.State, "okdisk.db"))
	defer db.Close()
	var ids []string
	for _, row := range mustQuery(l.e.T, db, "SELECT store_id FROM members WHERE dir_id=? ORDER BY pos", l.did) {
		ids = append(ids, row[0].(string))
	}
	return ids
}

// row is the directory's generation and whether its receipt is still there.
func (l *detachedDirLab) row() (gen int64, receipt bool) {
	l.e.T.Helper()
	db := mustOpenSQLite(l.e.T, filepath.Join(l.e.State, "okdisk.db"))
	defer db.Close()
	gen = mustQuery(l.e.T, db, "SELECT head_gen FROM dirs WHERE dir_id=?", l.did)[0][0].(int64)
	return gen, len(mustQuery(l.e.T, db, "SELECT 1 FROM meta WHERE key=?", "detached_purge/"+l.did)) == 1
}

func (l *detachedDirLab) want(when string, gen int64, receipt bool) {
	l.e.T.Helper()
	if g, r := l.row(); g != gen || r != receipt {
		l.e.T.Fatalf("%s: generation %d, receipt %v; want %d, %v", when, g, r, gen, receipt)
	}
}

// assertGone: the directory is permanently deleted, everything else works and check agrees.
func (l *detachedDirLab) assertGone() {
	l.e.T.Helper()
	if items := binItems(l.e); len(items) != 0 {
		l.e.T.Fatalf("bin: %v", items)
	}
	l.e.Err("not_found", "list", l.did)
	l.e.Err("not_found", "trash-restore", l.bin)
	if got := getBytes(l.e, l.live, detachedKeep); !bytes.Equal(got, detachedKeepData) {
		l.e.T.Fatalf("other directory: got %q", got)
	}
	if chk := l.e.OK("check"); !testutil.Bool(chk, "healthy") {
		l.e.T.Fatalf("check is not healthy: %v", chk)
	}
}

func (l *detachedDirLab) cleanup() {
	l.e.T.Helper()
	for i := 0; i < 2; i++ {
		l.e.OK("cleanup-apply", testutil.Str(l.e.OK("cleanup-plan"), "plan_id"))
	}
}

func (l *detachedDirLab) payloads() int {
	n := 0
	for _, p := range l.e.Paths {
		if pathExists(l.e.ObjPath(p, testutil.SHA256Hex(l.detachedLab.gone))) {
			n++
		}
	}
	return n
}

func TestDetachedDir_StoreReturnsAfterPurge(t *testing.T) {
	for _, r := range []int{1, 2} {
		for _, purge := range []string{"trash-empty", "trash-purge"} {
			l := newDetachedDirLab(t, r)
			g, _ := l.row()
			if purge == "trash-purge" {
				l.away(purge, l.bin)
			} else {
				l.away(purge)
			}
			l.assertGone()
			l.want("reads", g, true)
			// the payload stays while the stores' history still lists the directory
			l.cleanup()
			l.want("cleanup", g, true)
			if n := l.payloads(); n != r {
				t.Fatalf("R=%d: %d payload copies before the purge is published", r, n)
			}
			if n := testutil.Int(l.e.OK("trash-empty"), "purged"); n != 0 {
				t.Fatalf("R=%d: purged %d items of an empty bin", r, n)
			}
			l.want("trash-empty", g+1, false)
			l.assertGone()
			l.cleanup()
			if n := l.payloads(); n != 0 {
				t.Fatalf("R=%d: %d payload copies after the purge was published", r, n)
			}
			l.e.OK("trash-empty")
			l.want("a second trash-empty", g+1, false)
			// the stores alone tell the same story
			if bin := l.rebuiltBin("settled.db"); len(bin) != 0 {
				t.Fatalf("R=%d: the stores' history still holds the directory: %v", r, bin)
			}
			// the name is free and later writes work
			again := testutil.Str(l.e.Mkdir("t", r), "id")
			l.e.PutOK(again, "new.txt", []byte("new"))
			l.assertGone()
		}
	}
}

func TestDetachedDir_RepairRebalanceAndUnregisterPublishIt(t *testing.T) {
	// repair
	l := newDetachedDirLab(t, 2)
	g, _ := l.row()
	l.away("trash-empty")
	if !testutil.Bool(l.e.OK("repair", l.did), "complete") {
		t.Fatalf("repair is not complete")
	}
	l.want("repair", g+1, false)
	l.assertGone()

	// rebalance: the purge first, then the assignment
	l = newDetachedDirLab(t, 1)
	g, _ = l.row()
	l.away("trash-empty")
	extraPath := l.e.AddStoreDir("extra")
	to := testutil.Str(l.e.OK("register", extraPath), "id")
	l.e.OK("rebalance", l.did, l.stores()[0], to)
	l.want("rebalance", g+2, false)
	l.assertGone()
	if bin := l.rebuiltBin("rebalanced-dir.db", extraPath); len(bin) != 0 {
		t.Fatalf("rebalanced new store still holds binned directory: %v", bin)
	}

	// unregister R=1: publishes dir_purge onto the store before removing it, then records the
	// zero-member receipt at g+1; the removed store alone must not resurrect the directory
	l = newDetachedDirLab(t, 1)
	g, _ = l.row()
	l.away("trash-empty")
	from := l.stores()[0]
	fromPath := l.e.StorePath(from)
	liveBin := testutil.Str(l.e.OK("dir-delete", l.live), "trash_id")
	l.e.OK("trash-purge", liveBin)
	l.want("purging another dir leaves detached dir unsettled", g, true)
	l.e.OK("unregister", from)
	l.want("unregister R=1 last store", g+1, true)
	if chk := l.e.OK("check"); !testutil.Bool(chk, "healthy") {
		t.Fatalf("check is not healthy after R=1 unregister: %v", chk)
	}
	if bin := l.rebuiltBin("unreg-r1.db", fromPath); len(bin) != 0 {
		t.Fatalf("unregistered R=1 store still lists directory in bin: %v", bin)
	}

	// unregister R=2: first unregister publishes dir_purge to both stores and drops receipt;
	// second unregister records the zero-member receipt at g+1
	l = newDetachedDirLab(t, 2)
	g, _ = l.row()
	l.away("trash-empty")
	ids := l.stores()
	p0 := l.e.StorePath(ids[0])
	l.e.OK("dir-delete", l.live)
	l.e.OK("trash-purge", testutil.Str(l.e.OK("trash-list")["items"].([]any)[0].(map[string]any), "id"))
	l.want("purging another item", g, true)
	l.e.OK("unregister", ids[0])
	l.want("unregister", g+1, false)
	if bin := l.rebuiltBin("unreg-r2-s0.db", p0); len(bin) != 0 {
		t.Fatalf("unregistered R=2 store still lists directory in bin: %v", bin)
	}
	l.e.OK("unregister", ids[1])
	l.want("last unregister", g+1, true) // the evidence for a directory without stores, as before
	if chk := l.e.OK("check"); !testutil.Bool(chk, "healthy") {
		t.Fatalf("check is not healthy: %v", chk)
	}
	l.e.OK("trash-empty")
}

func TestDetachedDir_ReplicasReturnOneByOne(t *testing.T) {
	l := newDetachedDirLab(t, 2)
	g, _ := l.row()
	ids := l.stores()
	first, second := l.e.StorePath(ids[0]), l.e.StorePath(ids[1])
	l.hide()
	l.e.OK("trash-empty")
	l.e.Unhide(first)
	if testutil.Bool(l.e.OK("repair", l.did), "complete") {
		t.Fatalf("repair with a member away cannot be complete")
	}
	l.want("incomplete repair", g, true)
	// like any purge, it goes to the members that are there; repair brings the other one up to date
	l.e.OK("trash-empty")
	l.want("trash-empty", g+1, false)
	l.e.Unhide(second)
	if !testutil.Bool(l.e.OK("repair", l.did), "complete") {
		t.Fatalf("repair is not complete")
	}
	l.want("repair", g+1, false)
	l.assertGone()

	// one store is removed for good, the other one returns
	l = newDetachedDirLab(t, 2)
	g, _ = l.row()
	ids = l.stores()
	first, second = l.e.StorePath(ids[0]), l.e.StorePath(ids[1])
	l.e.OK("dir-delete", l.live)
	l.hide()
	l.e.OK("trash-empty")
	l.e.OK("unregister", ids[0])
	l.e.Unhide(second)
	l.e.OK("trash-empty")
	l.want("the last member returned", g+1, false)
	l.e.OK("unregister", ids[1])
	l.e.OK("trash-empty")
	if chk := l.e.OK("check"); !testutil.Bool(chk, "healthy") {
		t.Fatalf("check is not healthy: %v", chk)
	}
	_ = first
}

func TestDetachedDir_DoesNotHideDamage(t *testing.T) {
	damage := map[string]func(*detachedDirLab){
		"receipt lost": func(l *detachedDirLab) { l.exec("DELETE FROM meta WHERE key=?", "detached_purge/"+l.did) },
		"receipt changed": func(l *detachedDirLab) {
			l.exec("UPDATE meta SET value=replace(value,' 0 ',' 1 ') WHERE key=?", "detached_purge/"+l.did)
		},
		"name changed": func(l *detachedDirLab) { l.exec("UPDATE dirs SET name='x' WHERE dir_id=?", l.did) },
		"extra row": func(l *detachedDirLab) {
			l.exec("INSERT INTO folders(dir_id,path,generation) VALUES(?,'f',1)", l.did)
		},
		"member order": func(l *detachedDirLab) { l.exec("UPDATE members SET pos=pos+5 WHERE dir_id=?", l.did) },
		"stray item receipt": func(l *detachedDirLab) {
			l.exec("INSERT INTO meta(key,value) VALUES(?,'1')", "detached_purge/"+l.did+"/"+strings.Repeat("0", 32))
		},
	}
	for name, hurt := range damage {
		for _, warm := range []bool{false, true} {
			sub := name
			if warm {
				sub += "/warm"
			}
			t.Run(sub, func(t *testing.T) {
				l := newDetachedDirLab(t, 1)
				g, _ := l.row()
				l.away("trash-empty")
				if warm {
					// Must never warm a proof cache that can mask receipt loss/tamper.
					l.assertGone()
				}
				// Remove l.live from the same store so unregister reaches l.did directly.
				liveBin := testutil.Str(l.e.OK("dir-delete", l.live), "trash_id")
				l.e.OK("trash-purge", liveBin)
				extra := testutil.Str(l.e.OK("register", l.e.AddStoreDir("extra")), "id")
				hurt(l)
				chk := l.e.OK("check")
				if testutil.Bool(chk, "healthy") {
					t.Fatalf("%s: check calls a damaged index healthy", name)
				}
				if checkDirConsistent(t, chk, l.did) {
					t.Fatalf("%s: check calls a damaged index consistent", name)
				}
				l.e.Err("corrupt", "list", l.did)
				l.e.Err("corrupt", "cleanup-plan")
				l.e.Err("corrupt", "trash-empty")
				l.e.Err("corrupt", "repair", l.did)
				l.e.Err("corrupt", "rebalance", l.did, l.stores()[0], extra)
				l.e.Err("corrupt", "unregister", l.stores()[0])
				if now, _ := l.row(); now != g {
					t.Fatalf("%s (warm %v): something was published (gen %d, was %d)", name, warm, now, g)
				}
			})
		}
	}

	// a live directory that only the index calls purged is damage, with or without a receipt
	l := newDetachedLab(t, 1)
	l.exec("UPDATE dirs SET trash_id='purged' WHERE dir_id=?", l.did)
	l.exec("INSERT INTO meta(key,value) VALUES(?,'x')", "detached_purge/"+l.did)
	l.e.Err("corrupt", "list", l.did)
	l.e.Err("corrupt", "trash-empty")
	l.e.Err("corrupt", "repair", l.did)

	// a store that comes back as an older copy of itself does not prove the head
	d := newDetachedDirLab(t, 1)
	d.e.OK("trash-restore", d.bin)
	p := d.e.StorePath(d.stores()[0])
	if out, err := exec.Command("cp", "-a", p, p+".old").CombinedOutput(); err != nil {
		t.Fatalf("cp: %v %s", err, out)
	}
	d.e.OK("dir-delete", d.did)
	g, _ := d.row()
	d.hide()
	d.e.OK("trash-empty")
	for _, q := range d.e.Paths {
		if q != p {
			d.e.Unhide(q)
		}
	}
	if err := os.Rename(p+".old", p); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"trash-empty"}, {"repair", d.did}, {"unregister", d.stores()[0]}, {"cleanup-plan"}} {
		if code, doc := d.e.Run(testutil.RunOpts{}, args...); code == 0 {
			t.Fatalf("%v on a rolled back store must be refused: %v", args, doc)
		}
	}
	d.want("a rolled back store", g, true)
}

func TestDetachedDir_CrashAndRollback(t *testing.T) {
	for _, tc := range []struct {
		env, point string
		purged     bool
	}{{"OKDISK_CRASH", "purge_before_commit", false}, {"OKDISK_FAIL", "db_commit", false}, {"OKDISK_CRASH", "purge_after_commit", true}} {
		l := newDetachedDirLab(t, 1)
		l.hide()
		if code, doc := l.e.Run(testutil.RunOpts{ExtraEnv: map[string]string{tc.env: tc.point}}, "trash-empty"); code == 0 {
			t.Fatalf("%s: expected failure, got %v", tc.point, doc)
		}
		l.unhide()
		if !tc.purged { // nothing happened: the directory can still be restored
			l.e.OK("trash-restore", l.bin)
			l.healthy(l.old, l.more)
			continue
		}
		l.assertGone()
	}
	for _, point := range []string{"after_prepare", "after_pending", "after_commit_store", "before_finalize"} {
		l := newDetachedDirLab(t, 2)
		g, _ := l.row()
		l.away("trash-empty")
		if code, doc := l.e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": point}}, "trash-empty"); code != testutil.CrashExit {
			t.Fatalf("%s: expected a crash, got %d %v", point, code, doc)
		}
		l.want(point, g, true)
		if point != "after_prepare" {
			l.e.Err("in_doubt", "trash-empty")
		}
		l.e.OK("repair", l.did)
		l.want(point+", repaired", g+1, false)
		l.assertGone()
	}
}

func TestDetachedDir_PromoteDoesNotBringItBack(t *testing.T) {
	l := newDetachedDirLab(t, 2)
	g, _ := l.row()
	l.away("trash-empty")
	cand, _ := l.e.Rebuild("cand.db", l.e.Paths, testutil.RunOpts{ExpectOK: true})
	l.e.OK("promote", cand)
	l.assertGone()
	l.want("promote", g, true)
	l.e.OK("trash-empty")
	l.want("trash-empty", g+1, false)
	cand, _ = l.e.Rebuild("cand2.db", l.e.Paths, testutil.RunOpts{ExpectOK: true})
	l.e.OK("promote", cand)
	l.want("promoting a settled history", g+1, false)
	l.assertGone()

	// a damaged receipt purges nothing: rebuild and promote recover the directory into the bin
	l = newDetachedDirLab(t, 1)
	l.away("trash-empty")
	l.exec("UPDATE meta SET value='x' WHERE key=?", "detached_purge/"+l.did)
	cand, _ = l.e.Rebuild("cand.db", l.e.Paths, testutil.RunOpts{ExpectOK: true})
	doc := l.e.OK("promote", cand)
	if !strings.Contains(testutil.Str(doc["warnings"].([]any)[0].(map[string]any), "code"), "purge_not_carried") {
		t.Fatalf("promote does not report the dropped receipt: %v", doc)
	}
	l.e.OK("trash-restore", l.bin)
	l.healthy(l.old, l.more)
}
