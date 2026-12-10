package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"okdisk/pool"
)

// Folder operations and the journal of shared directories on the user API and its admin mirror
// (SHARED-MODE-PLAN.md, Phase 3), against a real core. The layout is seedPool's: member 1 holds
// shoot-a/IMG_1.CR3 and root.txt; member 2 holds the explicit folders "empty" (with a
// modification time) and "shoot-a", shoot-a/IMG_2.CR3 and shoot-b/x.bin.

// tree returns what a member holds: live files, and folders with a trailing slash.
func (w *poolWrites) tree(seq int) string {
	w.t.Helper()
	var out []string
	var walk func(folder string)
	walk = func(folder string) {
		args := []string{w.members[seq-1].DirID}
		if folder != "" {
			args = append(args, folder)
		}
		for _, e := range asObjects(w.cli("browse", args...)["entries"]) {
			path, _ := e["path"].(string)
			if e["kind"] == "folder" {
				out = append(out, path+"/")
				walk(path)
			} else {
				out = append(out, path)
			}
		}
	}
	walk("")
	return strings.Join(out, " ")
}

func (w *poolWrites) binItems() int {
	w.t.Helper()
	return len(asObjects(w.cli("trash-list")["items"]))
}

// browse returns the entry summary of a pool folder, or the error code.
func (w *poolWrites) browse(folder string) string {
	w.t.Helper()
	url := w.userBase + w.base + "/browse"
	if folder != "" {
		url += "?path=" + folder
	}
	st, doc, _ := w.call("GET", url, nil)
	if st != 200 {
		return fmt.Sprint(st, " ", doc["error"])
	}
	return entrySummary(doc)
}

// opState summarises the journal entry of an answer: its state and one word per member.
func opState(res map[string]any) string {
	op, _ := res["operation"].(map[string]any)
	if op == nil {
		return "<no operation>"
	}
	var parts []string
	for _, m := range asObjects(op["members"]) {
		parts = append(parts, fmt.Sprintf("%v:%v", m["seq"], m["state"]))
	}
	return fmt.Sprintf("%v %s", op["state"], strings.Join(parts, " "))
}

func (w *poolWrites) journal() []*pool.Op { return w.svc.Pools.journal.Ops() }

func TestPoolFolderOperationsOnBothAPIs(t *testing.T) {
	for _, surface := range []string{"user", "admin"} {
		t.Run(surface, func(t *testing.T) {
			w := newPoolWrites(t)
			api := w.surfaces()[surface] + w.base
			folders, move, rmdir := api+"/folders", api+"/move", api+"/rmdir"

			// ---- rmdir: only if empty across all members ----
			st, res, _ := w.call("POST", rmdir, map[string]any{"path": "shoot-a"})
			wantError(t, "rmdir of a folder with files", st, res, 409, "not_empty")
			st, res, _ = w.call("POST", rmdir, map[string]any{"path": "root.txt"})
			wantError(t, "rmdir of a file", st, res, 409, "not_directory")
			st, res, _ = w.call("POST", rmdir, map[string]any{"path": "nowhere"})
			wantError(t, "rmdir of nothing", st, res, 404, "not_found")
			// "both" is explicit on both members; only member 2 has a file in it. Member 1
			// alone would call it empty.
			w.cli("folder-create", w.members[0].DirID, "both")
			w.cli("folder-create", w.members[1].DirID, "both")
			w.seed(w.members[1].DirID, "both/x.bin", "x")
			st, res, _ = w.call("POST", rmdir, map[string]any{"path": "both"})
			wantError(t, "rmdir of a folder that has a file on the other member", st, res, 409, "not_empty")
			if len(w.journal()) != 0 {
				t.Fatalf("a refused rmdir must not be journalled: %+v", w.journal())
			}
			if st, res, _ = w.call("DELETE", api+"/files/both/x.bin", nil); st != 200 {
				t.Fatalf("delete of the file: %d %v", st, res)
			}
			st, res, _ = w.call("POST", rmdir, map[string]any{"path": "both"})
			if st != 200 || res["id"] != w.id || res["path"] != "both" || opState(res) != "done 1:done 2:done" || res["pending_members"] != float64(0) {
				t.Fatalf("rmdir of a folder that is empty on both members: %d %v", st, res)
			}
			if strings.Contains(w.tree(1), "both") || strings.Contains(w.tree(2), "both") {
				t.Fatalf("the folder is still on a member: %q / %q", w.tree(1), w.tree(2))
			}

			// ---- folder rename: every holder, the explicit row and its attributes included ----
			if st, res, _ = w.call("POST", api+"/attrs", map[string]any{"path": "shoot-a", "kind": "folder", "attrs": "-1:-1:1700000002000000000"}); st != 200 {
				t.Fatalf("set the folder's mtime: %d %v", st, res)
			}
			for _, c := range []struct {
				what     string
				body     map[string]any
				status   int
				code     string
				viaMove  bool
				wantKind string
			}{
				{"rename onto a folder of the other member", map[string]any{"path": "shoot-a", "new_path": "shoot-b"}, 409, "conflict", false, ""},
				{"rename onto a file of the other member", map[string]any{"path": "shoot-b", "new_path": "root.txt"}, 409, "conflict", false, ""},
				{"rename onto an empty folder (never merged)", map[string]any{"path": "shoot-a", "new_path": "empty"}, 409, "conflict", false, ""},
				{"rename into itself", map[string]any{"path": "shoot-a", "new_path": "shoot-a/inner"}, 400, "invalid_argument", false, ""},
				{"rename of a file", map[string]any{"path": "root.txt", "new_path": "x"}, 400, "invalid_argument", false, ""},
				{"rename of nothing", map[string]any{"path": "nowhere", "new_path": "x"}, 404, "not_found", false, ""},
				{"rename to the same path", map[string]any{"path": "shoot-a", "new_path": "shoot-a"}, 400, "invalid_argument", false, ""},
				{"rename below a file", map[string]any{"path": "shoot-a", "new_path": "root.txt/x"}, 409, "conflict", false, ""},
				{"move of a folder into a missing parent", map[string]any{"path": "shoot-a", "new_path": "nodir/x"}, 404, "not_found", true, ""},
				{"move of a folder onto a file", map[string]any{"path": "shoot-a", "new_path": "root.txt"}, 409, "not_directory", true, ""},
				{"move of a folder onto a folder with files", map[string]any{"path": "shoot-a", "new_path": "shoot-b"}, 409, "not_empty", true, ""},
			} {
				method, url := "PATCH", folders
				if c.viaMove {
					method, url = "POST", move
				}
				st, res, _ = w.call(method, url, c.body)
				wantError(t, c.what, st, res, c.status, c.code)
			}
			if len(w.journal()) != 1 { // only the rmdir above
				t.Fatalf("a refused rename must not be journalled: %+v", w.journal())
			}

			st, res, _ = w.call("PATCH", folders, map[string]any{"path": "shoot-a", "new_path": "shoot-z"})
			if st != 200 || res["id"] != w.id || res["path"] != "shoot-a" || res["new_path"] != "shoot-z" || opState(res) != "done 1:done 2:done" {
				t.Fatalf("folder rename: %d %v", st, res)
			}
			if w.tree(1) != "shoot-z/ shoot-z/IMG_1.CR3 root.txt" {
				t.Fatalf("member 1 after the rename: %q", w.tree(1))
			}
			if !strings.Contains(w.tree(2), "shoot-z/IMG_2.CR3") || strings.Contains(w.tree(2), "shoot-a") {
				t.Fatalf("member 2 after the rename: %q", w.tree(2))
			}
			w.wantOn("shoot-z/IMG_1.CR3", 1) // files keep their member
			w.wantOn("shoot-z/IMG_2.CR3", 2)
			w.content("shoot-z/IMG_2.CR3", "two:shoot-a/IMG_2.CR3")
			// The folder's modification time lives on the explicit row of member 2; it moved along.
			_, root, _ := w.call("GET", api+"/browse", nil)
			var renamed map[string]any
			for _, e := range asObjects(root["entries"]) {
				if e["name"] == "shoot-z" {
					renamed = e
				}
			}
			if renamed == nil || mtimeOf(renamed) != 1700000002 {
				t.Fatalf("the renamed folder lost its attributes: %v", renamed)
			}
			if got := w.browse("shoot-a"); got != "404 not_found" {
				t.Fatalf("the old name: %s", got)
			}

			// ---- the `move` route with a folder: the core's move rules, across members ----
			st, res, _ = w.call("POST", move, map[string]any{"path": "shoot-z", "new_path": "empty"})
			if st != 200 || res["kind"] != "folder" || opState(res) != "done 2:done 1:done 2:done" {
				t.Fatalf("move of a folder onto an empty folder: %d %v", st, res)
			}
			if got := w.browse("empty"); got != "file:IMG_1.CR3 file:IMG_2.CR3" {
				t.Fatalf("after the move: %s", got)
			}
			st, res, _ = w.call("POST", move, map[string]any{"path": "empty", "new_path": "shoot-b/inner"})
			if st != 200 || res["kind"] != "folder" {
				t.Fatalf("move of a folder into another folder: %d %v", st, res)
			}
			if got := w.browse("shoot-b"); got != "folder:inner file:x.bin" {
				t.Fatalf("after the move into shoot-b: %s", got)
			}

			// ---- a file move over a file that lives on another member ----
			bin := w.binItems()
			st, res, _ = w.call("POST", move, map[string]any{"path": "root.txt", "new_path": "shoot-b/x.bin"})
			if st != 200 || res["kind"] != "file" || res["id"] != w.id || opState(res) != "done 2:done 1:done" || len(res["trash_ids"].([]any)) != 1 {
				t.Fatalf("move over a file on another member: %d %v", st, res)
			}
			w.wantOn("shoot-b/x.bin", 1) // the source keeps its member; the old file is in member 2's bin
			w.wantNowhere("root.txt")
			w.content("shoot-b/x.bin", "one:root.txt")
			if got := w.binItems(); got != bin+1 {
				t.Fatalf("bin items: %d -> %d", bin, got)
			}

			// ---- folder delete: one bin item per member that holds part of it ----
			st, res, _ = w.call("DELETE", folders, map[string]any{"path": "shoot-b/x.bin"})
			wantError(t, "folder delete of a file", st, res, 400, "invalid_argument")
			st, res, _ = w.call("DELETE", folders, map[string]any{"path": "nowhere"})
			wantError(t, "folder delete of nothing", st, res, 404, "not_found")
			st, res, _ = w.call("DELETE", folders, map[string]any{"path": "shoot-b"})
			if st != 200 || res["path"] != "shoot-b" || opState(res) != "done 1:done 2:done" || len(res["trash_ids"].([]any)) != 2 || res["pending_members"] != float64(0) {
				t.Fatalf("folder delete: %d %v", st, res)
			}
			// One bin item per member that held part of the folder (the core folds what was binned
			// below it before into that item, so the ids are checked, not the count).
			inBin := map[string]bool{}
			for _, it := range asObjects(w.cli("trash-list")["items"]) {
				inBin[fmt.Sprint(it["id"])] = it["kind"] == "folder" && it["path"] == "shoot-b"
			}
			for _, id := range res["trash_ids"].([]any) {
				if !inBin[fmt.Sprint(id)] {
					t.Fatalf("bin item %v of the folder delete is not a folder item of shoot-b: %v", id, inBin)
				}
			}
			if w.tree(1) != "" || w.tree(2) != "" || w.browse("") != "" {
				t.Fatalf("everything is deleted: %q / %q / %q", w.tree(1), w.tree(2), w.browse(""))
			}
			for _, op := range w.journal() {
				if !op.Done() {
					t.Fatalf("unfinished journal entry: %+v", op)
				}
			}
		})
	}
}

func TestPoolFolderDeleteWithAMemberOfflineOnBothAPIs(t *testing.T) {
	for _, surface := range []string{"user", "admin"} {
		t.Run(surface, func(t *testing.T) {
			w := newPoolWrites(t)
			api := w.surfaces()[surface] + w.base
			// Take the store of member 2 away: the explicit shoot-a, shoot-a/IMG_2.CR3, shoot-b,
			// the explicit "empty".
			if err := os.Rename(w.storeB, w.storeB+".away"); err != nil {
				t.Fatal(err)
			}
			back := false
			t.Cleanup(func() {
				if !back {
					_ = os.Rename(w.storeB+".away", w.storeB)
				}
			})
			if got := w.browse("shoot-a"); got != "file:IMG_1.CR3 file:IMG_2.CR3!" {
				t.Fatalf("before the delete: %s", got)
			}

			// Accepted, and the answer says that one member still owes its part.
			st, res, _ := w.call("DELETE", api+"/folders", map[string]any{"path": "shoot-a"})
			if st != 200 || opState(res) != "waiting 1:done 2:pending" || res["pending_members"] != float64(1) || len(res["trash_ids"].([]any)) != 1 {
				t.Fatalf("folder delete with a member away: %d %v", st, res)
			}
			// Hidden at once on every way of looking, on both surfaces.
			if got := w.browse(""); got != "folder:empty! folder:shoot-b! file:root.txt" {
				t.Fatalf("root right after the delete: %s", got)
			}
			if got := w.browse("shoot-a"); got != "404 not_found" {
				t.Fatalf("the deleted folder: %s", got)
			}
			for _, url := range w.surfaces() {
				for _, path := range []string{"shoot-a/IMG_2.CR3", "shoot-a/IMG_1.CR3"} {
					if st, res, _, _ := w.send("GET", url+w.base+"/files/"+path, nil, nil); st != 404 {
						t.Fatalf("download of a deleted file on the member that is away: %d %v", st, res)
					}
				}
				_, files, _ := w.call("GET", url+w.base+"/files", nil)
				for _, f := range asObjects(files["files"]) {
					if strings.HasPrefix(f["path"].(string), "shoot-a/") {
						t.Fatalf("the file list still shows %v", f)
					}
				}
			}
			// rmdir of a folder whose files are on the member that is away: nobody can say, 503.
			st, res, hdr := w.call("POST", api+"/rmdir", map[string]any{"path": "shoot-b"})
			wantError(t, "rmdir with the files on a member that is away", st, res, 503, "replica_unavailable")
			if hdr.Get("Retry-After") != "30" {
				t.Fatalf("503 without Retry-After: %v", hdr)
			}

			// The admin sees the pending entry, and `pool check` counts it without calling it a
			// problem.
			_, status := w.adminJSON("GET", "/api/status", nil)
			jv := status["service"].(map[string]any)["pool_journal"].(map[string]any)
			if jv["loaded"] != true || jv["pending"] != float64(1) || jv["waiting"] != float64(1) || jv["stuck"] != float64(0) {
				t.Fatalf("journal on the status: %v", jv)
			}
			_, opsDoc := w.adminJSON("GET", "/api/pools/ops", nil)
			entries := asObjects(opsDoc["ops"])
			if len(entries) != 1 || entries[0]["state"] != "waiting" || entries[0]["kind"] != "folder_delete" || entries[0]["pool_name"] != "raw" {
				t.Fatalf("admin view of the journal: %v", opsDoc)
			}
			step := asObjects(entries[0]["members"])[1]
			if step["seq"] != float64(2) || step["dir"] != w.members[1].DirID || step["hide"] != "shoot-a" || step["waiting_for"] != "unavailable" {
				t.Fatalf("the pending step as the admin sees it: %v", step)
			}
			if st, check := w.adminJSON("GET", "/api/pools/check", nil); st != 200 || check["ok"] != true || check["waiting_ops"] != float64(1) || check["stuck_ops"] != float64(0) {
				t.Fatalf("pool check with a waiting entry: %d %v", st, check)
			}

			// The name is free again; what is written under it lands on the member that is there.
			st, res, _ = w.upload(w.surfaces()[surface], "shoot-a/IMG_2.CR3", "second life", nil)
			if st != 201 {
				t.Fatalf("upload under the deleted name: %d %v", st, res)
			}

			// The store returns. The first request that touches the pool runs the pending step,
			// before anything from that store is served.
			if err := os.Rename(w.storeB+".away", w.storeB); err != nil {
				t.Fatal(err)
			}
			back = true
			if got := w.browse("shoot-a"); got != "file:IMG_2.CR3" {
				t.Fatalf("the folder after the store returned: %s", got)
			}
			ops := w.journal()
			if len(ops) != 1 || !ops[0].Done() || ops[0].Steps[1].Result != pool.ResultApplied {
				t.Fatalf("the entry after the store returned: %+v", ops)
			}
			if strings.Contains(w.tree(2), "shoot-a") {
				t.Fatalf("member 2 still holds the deleted folder: %q", w.tree(2))
			}
			w.wantOn("shoot-a/IMG_2.CR3", 1)
			w.content("shoot-a/IMG_2.CR3", "second life")
			if got := w.browse(""); got != "folder:empty folder:shoot-a folder:shoot-b file:root.txt" {
				t.Fatalf("root after the store returned: %s", got)
			}
			_, opsDoc = w.adminJSON("GET", "/api/pools/ops", nil)
			if e := asObjects(opsDoc["ops"])[0]; e["state"] != "done" || e["finished"] == nil {
				t.Fatalf("the finished entry stays visible to the admin: %v", e)
			}
		})
	}
}

func TestPoolReconcilerTimerFinishesAPendingDelete(t *testing.T) {
	w := newPoolWrites(t)
	if err := os.Rename(w.storeB, w.storeB+".away"); err != nil {
		t.Fatal(err)
	}
	if st, res, _ := w.call("DELETE", w.userBase+w.base+"/folders", map[string]any{"path": "shoot-b"}); st != 200 || res["pending_members"] != float64(1) {
		t.Fatalf("folder delete: %d %v", st, res)
	}
	// A timer pass while the store is away changes nothing.
	if sum := w.svc.Pools.reconcile("timer"); sum.Replayed != 0 || sum.Pending != 1 {
		t.Fatalf("timer pass with the store away: %+v", sum)
	}
	if err := os.Rename(w.storeB+".away", w.storeB); err != nil {
		t.Fatal(err)
	}
	// No request touches the pool: the timer alone finishes the delete.
	if sum := w.svc.Pools.reconcile("timer"); sum.Replayed != 1 || sum.Pending != 0 || len(sum.Errors) != 0 {
		t.Fatalf("timer pass after the store returned: %+v", sum)
	}
	if strings.Contains(w.tree(2), "shoot-b") {
		t.Fatalf("member 2 after the timer pass: %q", w.tree(2))
	}
}

func TestPoolFolderRenameWithAMemberOfflineIsRefused(t *testing.T) {
	w := newPoolWrites(t)
	before := w.memberState()
	if err := os.Rename(w.storeB, w.storeB+".away"); err != nil {
		t.Fatal(err)
	}
	for surface, url := range w.surfaces() {
		api := url + w.base
		for _, c := range []struct {
			method, url string
			body        map[string]any
		}{
			{"PATCH", api + "/folders", map[string]any{"path": "shoot-a", "new_path": "shoot-z"}},
			{"POST", api + "/move", map[string]any{"path": "shoot-a", "new_path": "shoot-z"}},
			// Only member 2 holds shoot-b.
			{"PATCH", api + "/folders", map[string]any{"path": "shoot-b", "new_path": "shoot-c"}},
		} {
			st, res, hdr := w.call(c.method, c.url, c.body)
			wantError(t, surface+" folder rename with a holder away", st, res, 503, "replica_unavailable")
			if hdr.Get("Retry-After") != "30" {
				t.Fatalf("%s: 503 without Retry-After: %v", surface, hdr)
			}
		}
		// A file move over a file on the member that is away is refused as well.
		st, res, _ := w.call("POST", api+"/move", map[string]any{"path": "root.txt", "new_path": "shoot-b/x.bin"})
		wantError(t, surface+" move over a file on a member that is away", st, res, 503, "replica_unavailable")
	}
	if len(w.journal()) != 0 {
		t.Fatalf("a refused rename must not be journalled: %+v", w.journal())
	}
	if err := os.Rename(w.storeB+".away", w.storeB); err != nil {
		t.Fatal(err)
	}
	if after := w.memberState(); after != before {
		t.Fatalf("a refused rename changed a member:\n%s\n%s", before, after)
	}
	// With the store back the same request goes through.
	if st, res, _ := w.call("PATCH", w.userBase+w.base+"/folders", map[string]any{"path": "shoot-a", "new_path": "shoot-z"}); st != 200 {
		t.Fatalf("rename after the store returned: %d %v", st, res)
	}
}

var errTestCrash = errors.New("simulated daemon crash")

// crashOnce makes the engine of the rig stop, like a daemon that died, the first time it passes
// point at step.
func (w *poolWrites) crashOnce(point pool.HookPoint, step int) {
	fired := false
	w.svc.Pools.hook = func(p pool.HookPoint, op *pool.Op, i int) error {
		if p == point && i == step && !fired {
			fired = true
			return errTestCrash
		}
		return nil
	}
}

func TestPoolFolderOperationsCompleteAfterACrashAndRestart(t *testing.T) {
	// The daemon dies between the two member commits of a folder delete and of a folder rename:
	// once with the first commit not yet recorded, once with it recorded. The journal is replayed
	// when the daemon starts again, before it serves anything. (The same with a real process that
	// is killed: linux/tests/nativedav.)
	for _, point := range []pool.HookPoint{pool.HookAfterCommit, pool.HookAfterRecord} {
		t.Run("delete/"+string(point), func(t *testing.T) {
			w := newPoolWrites(t)
			w.crashOnce(point, 0)
			st, res, _ := w.call("DELETE", w.userBase+w.base+"/folders", map[string]any{"path": "shoot-a"})
			if st != 500 {
				t.Fatalf("interrupted delete: %d %v", st, res)
			}
			if strings.Contains(w.tree(1), "shoot-a") || !strings.Contains(w.tree(2), "shoot-a/IMG_2.CR3") {
				t.Fatalf("members at the crash: %q / %q", w.tree(1), w.tree(2))
			}
			journalFile := filepath.Join(w.svcDir, pool.JournalFileName)
			if raw, err := os.ReadFile(journalFile); err != nil || !bytes.Contains(raw, []byte(`"pending"`)) {
				t.Fatalf("the journal file must hold the pending entry: %v\n%s", err, raw)
			}

			w.restart()
			ops := w.journal()
			if len(ops) != 1 || !ops[0].Done() {
				t.Fatalf("the entry must be finished when the daemon is up again: %+v", ops)
			}
			wantFirst := pool.ResultApplied
			if point == pool.HookAfterCommit {
				wantFirst = pool.ResultAlreadyApplied // the replay found the commit already there
			}
			if ops[0].Steps[0].Result != wantFirst || ops[0].Steps[1].Result != pool.ResultApplied {
				t.Fatalf("how the steps finished: %+v", ops[0].Steps)
			}
			if strings.Contains(w.tree(1), "shoot-a") || strings.Contains(w.tree(2), "shoot-a") {
				t.Fatalf("members after the restart: %q / %q", w.tree(1), w.tree(2))
			}
			if st, root := w.adminJSON("GET", "/admin/files"+w.base+"/browse", nil); st != 200 || entrySummary(root) != "folder:empty folder:shoot-b file:root.txt" {
				t.Fatalf("browse after the restart: %d %v", st, root)
			}
			// Another restart replays nothing.
			bin := w.binItems()
			w.restart()
			if got := w.binItems(); got != bin || !w.journal()[0].Done() {
				t.Fatalf("a second restart changed something: bin %d -> %d", bin, got)
			}
		})
		t.Run("rename/"+string(point), func(t *testing.T) {
			w := newPoolWrites(t)
			w.crashOnce(point, 0)
			st, res, _ := w.call("PATCH", w.userBase+w.base+"/folders", map[string]any{"path": "shoot-a", "new_path": "shoot-z"})
			if st != 500 {
				t.Fatalf("interrupted rename: %d %v", st, res)
			}
			// Half applied: member 1 renamed, member 2 not.
			if !strings.Contains(w.tree(1), "shoot-z/IMG_1.CR3") || !strings.Contains(w.tree(2), "shoot-a/IMG_2.CR3") {
				t.Fatalf("members at the crash: %q / %q", w.tree(1), w.tree(2))
			}
			w.restart()
			ops := w.journal()
			if len(ops) != 1 || !ops[0].Done() || ops[0].Kind != pool.OpFolderRename {
				t.Fatalf("the entry must be finished when the daemon is up again: %+v", ops)
			}
			if strings.Contains(w.tree(1), "shoot-a") || strings.Contains(w.tree(2), "shoot-a") ||
				!strings.Contains(w.tree(1), "shoot-z/IMG_1.CR3") || !strings.Contains(w.tree(2), "shoot-z/IMG_2.CR3") {
				t.Fatalf("members after the restart: %q / %q", w.tree(1), w.tree(2))
			}
			st, sub := w.adminJSON("GET", "/admin/files"+w.base+"/browse?path=shoot-z", nil)
			if st != 200 || entrySummary(sub) != "file:IMG_1.CR3 file:IMG_2.CR3" {
				t.Fatalf("the renamed folder after the restart: %d %v", st, sub)
			}
		})
	}
}

func TestPoolHalfAppliedRenameBlocksWritesUntilItIsFinished(t *testing.T) {
	w := newPoolWrites(t)
	w.crashOnce(pool.HookAfterRecord, 0)
	if st, res, _ := w.call("PATCH", w.userBase+w.base+"/folders", map[string]any{"path": "shoot-a", "new_path": "shoot-z"}); st != 500 {
		t.Fatalf("interrupted rename: %d %v", st, res)
	}
	// Member 2 cannot take its part now.
	if err := os.Rename(w.storeB, w.storeB+".away"); err != nil {
		t.Fatal(err)
	}
	for surface, url := range w.surfaces() {
		st, res, hdr := w.upload(url, "anything.bin", "x", nil)
		wantError(t, surface+" upload while a rename is half applied", st, res, 503, "replica_unavailable")
		if hdr.Get("Retry-After") != "30" {
			t.Fatalf("%s: 503 without Retry-After", surface)
		}
		st, res, _ = w.call("DELETE", url+w.base+"/folders", map[string]any{"path": "shoot-z"})
		wantError(t, surface+" folder delete while a rename is half applied", st, res, 503, "replica_unavailable")
	}
	// Reads go on.
	if got := w.browse("shoot-z"); got != "file:IMG_1.CR3" {
		t.Fatalf("browse while the rename is half applied: %s", got)
	}
	_, status := w.adminJSON("GET", "/api/status", nil)
	if jv := status["service"].(map[string]any)["pool_journal"].(map[string]any); jv["pending"] != float64(1) || jv["waiting"] != float64(1) {
		t.Fatalf("journal on the status: %v", jv)
	}
	if err := os.Rename(w.storeB+".away", w.storeB); err != nil {
		t.Fatal(err)
	}
	// The store is back: the next write finishes the rename first.
	if st, res, _ := w.upload(w.userBase, "anything.bin", "x", nil); st != 201 {
		t.Fatalf("upload after the store returned: %d %v", st, res)
	}
	if got := w.browse("shoot-z"); got != "file:IMG_1.CR3 file:IMG_2.CR3" {
		t.Fatalf("after the rename finished: %s", got)
	}
	if got := w.browse("shoot-a"); got != "404 not_found" {
		t.Fatalf("the old name: %s", got)
	}
}

// failingFolderOps makes folder-delete fail on one member, so an entry gets stuck.
type failingFolderOps struct {
	pool.MemberOps
	dirID string
}

func (f *failingFolderOps) DeleteFolder(ctx context.Context, dirID, path string) (string, error) {
	if dirID == f.dirID {
		return "", &CliError{Code: "io_error", Msg: "injected folder-delete failure"}
	}
	return f.MemberOps.DeleteFolder(ctx, dirID, path)
}

func TestPoolCheckFindsEachClassOfProblem(t *testing.T) {
	w := newPoolWrites(t)
	check := func() (map[string]any, string) {
		t.Helper()
		st, doc := w.adminJSON("GET", "/api/pools/check", nil)
		if st != 200 {
			t.Fatalf("pool check: %d %v", st, doc)
		}
		var kinds []string
		for _, f := range asObjects(doc["findings"]) {
			s := fmt.Sprint(f["kind"])
			if p, _ := f["path"].(string); p != "" {
				s += " " + p
			}
			kinds = append(kinds, s)
		}
		sort.Strings(kinds)
		return doc, strings.Join(kinds, "; ")
	}

	// A healthy pool: nothing found, every folder of the union tree compared.
	doc, found := check()
	if doc["ok"] != true || found != "" || doc["pools"] != float64(1) || doc["folders"] != float64(4) || doc["truncated"] != false {
		t.Fatalf("healthy pool: %v", doc)
	}

	// Break the rules by hand, the way only okdiskctl can.
	before := w.memberState()
	w.seed(w.members[1].DirID, "root.txt", "a second copy")                // duplicate
	w.seed(w.members[0].DirID, "shoot-b", "a file where a folder is")      // file/folder clash, implied folder
	w.seed(w.members[0].DirID, "empty", "a file where an empty folder is") // file/folder clash, explicit empty folder
	strayName, err := pool.MemberDirName(strings.Repeat("ab", 16), 7, "gone")
	if err != nil {
		t.Fatal(err)
	}
	stray := w.cli("mkdir", strayName, "1", w.idA)["id"].(string) // a member nobody lists
	second, _ := w.createPool("second")
	lost := w.members2(second)[1]
	w.cli("dir-delete", lost.DirID) // a registered member that is not live any more

	doc, found = check()
	want := "duplicate_file root.txt; file_folder_clash empty; file_folder_clash shoot-b; member_missing; unregistered_member"
	if found != want || doc["ok"] != false {
		t.Fatalf("findings:\n got %s\nwant %s\n%v", found, want, doc)
	}
	for _, f := range asObjects(doc["findings"]) {
		switch f["kind"] {
		case pool.FindDuplicateFile:
			if fmt.Sprint(f["members"]) != "[1 2]" || f["pool"] != w.id || f["pool_name"] != "raw" {
				t.Fatalf("duplicate: %v", f)
			}
		case pool.FindFileFolderClash:
			if fmt.Sprint(f["files"]) != "[1]" || fmt.Sprint(f["folders"]) != "[2]" {
				t.Fatalf("clash: %v", f)
			}
		case pool.FindMemberMissing:
			if f["pool"] != second || f["dir"] != lost.DirID || fmt.Sprint(f["members"]) != "[2]" || !strings.Contains(fmt.Sprint(f["detail"]), "in the bin") {
				t.Fatalf("member missing: %v", f)
			}
		case pool.FindUnregisteredMember:
			if f["dir"] != stray || f["dir_name"] != strayName || f["pool_name"] != "gone" {
				t.Fatalf("unregistered member: %v", f)
			}
		}
	}

	// A stuck journal entry.
	w.svc.Pools.ops = &failingFolderOps{MemberOps: w.svc.Pools.ops, dirID: w.members[1].DirID}
	if st, res, _ := w.call("DELETE", w.userBase+w.base+"/folders", map[string]any{"path": "shoot-a"}); st != 200 || opState(res) != "stuck 1:done 2:pending" {
		t.Fatalf("folder delete with a failing member: %d %v", st, res)
	}
	doc, found = check()
	if !strings.Contains(found, "stuck_operation shoot-a") || doc["stuck_ops"] != float64(1) || doc["pending_ops"] != float64(1) {
		t.Fatalf("stuck entry: %s %v", found, doc)
	}
	for _, f := range asObjects(doc["findings"]) {
		if f["kind"] == pool.FindStuckOperation && (!strings.Contains(fmt.Sprint(f["detail"]), "injected folder-delete failure") || f["op"] != w.journal()[0].ID || fmt.Sprint(f["members"]) != "[2]") {
			t.Fatalf("stuck finding: %v", f)
		}
	}
	_, status := w.adminJSON("GET", "/api/status", nil)
	if jv := status["service"].(map[string]any)["pool_journal"].(map[string]any); jv["stuck"] != float64(1) {
		t.Fatalf("journal on the status: %v", jv)
	}
	_, opsDoc := w.adminJSON("GET", "/api/pools/ops", nil)
	if e := asObjects(opsDoc["ops"])[0]; e["state"] != "stuck" || !strings.Contains(fmt.Sprint(asObjects(e["members"])[1]["error"]), "injected") {
		t.Fatalf("admin view of the stuck entry: %v", e)
	}

	// The check itself changed nothing: what the members held before plus what the test broke.
	w.svc.Pools.ops = w.caps
	state := w.memberState()
	check()
	check()
	if after := w.memberState(); after != state || before == "" {
		t.Fatalf("pool check changed a member:\n%s\n%s", state, after)
	}
}

// members2 returns the registry's members of another pool of the rig.
func (w *poolWrites) members2(poolID string) []pool.Member { return w.poolRig.members(poolID) }

func TestPoolJournalCorruptFileIsNeverOverwrittenAndStopsServing(t *testing.T) {
	p := newPoolRig(t)
	if st, res := p.adminJSON("POST", "/api/dirs", map[string]any{"name": "docs", "replicas": 1}); st != 200 {
		t.Fatalf("create docs: %d %v", st, res)
	}
	rawID, members := seedPool(p)
	journalPath := filepath.Join(p.svcDir, pool.JournalFileName)
	corrupt := []byte(`{"version": 1, "ops": [{"id": "half an entry"`)
	if err := os.WriteFile(journalPath, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	p.restart()

	// Surfaced on the admin status.
	st, status := p.adminJSON("GET", "/api/status", nil)
	jv := status["service"].(map[string]any)["pool_journal"].(map[string]any)
	if st != 200 || jv["loaded"] != false || jv["corrupt"] != true || !strings.Contains(fmt.Sprint(jv["error"]), journalPath) {
		t.Fatalf("status with a corrupt journal: %v", jv)
	}
	// Nobody knows what a pending delete hides, so no shared directory is served; members stay
	// hidden and unaddressable; plain directories work.
	st, list := p.adminJSON("GET", "/admin/files/v1/dirs", nil)
	if st != 200 || strings.Join(dirNames(list), ",") != "docs" {
		t.Fatalf("dir list with a corrupt journal: %d %v", st, list)
	}
	for _, id := range []string{rawID, members[0].DirID} {
		if st, res := p.adminJSON("GET", "/admin/files/v1/dirs/"+id+"/browse", nil); st != 404 {
			t.Fatalf("browse of %s with a corrupt journal: %d %v", id, st, res)
		}
	}
	for _, path := range []string{"/api/dirs", "/admin/files/v1/dirs"} {
		if st, res := p.adminJSON("POST", path, map[string]any{"name": "another", "mode": "shared"}); st != 500 || res["error"] != "pool_journal_unavailable" {
			t.Fatalf("create with a corrupt journal: %d %v", st, res)
		}
	}
	if st, res := p.adminJSON("GET", "/api/pools/check", nil); st != 500 || res["error"] != "pool_journal_unavailable" {
		t.Fatalf("pool check with a corrupt journal: %d %v", st, res)
	}
	if st, res := p.adminJSON("POST", "/api/dirs", map[string]any{"name": "notes", "replicas": 1}); st != 200 {
		t.Fatalf("plain mkdir with a corrupt journal: %d %v", st, res)
	}
	// The file is byte for byte what was there.
	if got, err := os.ReadFile(journalPath); err != nil || !bytes.Equal(got, corrupt) {
		t.Fatalf("the corrupt journal was touched: %v %q", err, got)
	}
	if left, _ := filepath.Glob(filepath.Join(p.svcDir, ".tmp-*")); len(left) != 0 {
		t.Fatalf("temporary files: %v", left)
	}

	// Removed by hand: the shared directory is served again.
	if err := os.Remove(journalPath); err != nil {
		t.Fatal(err)
	}
	p.restart()
	if st, root := p.adminJSON("GET", "/admin/files/v1/dirs/"+rawID+"/browse", nil); st != 200 || len(asObjects(root["entries"])) != 4 {
		t.Fatalf("browse after the journal was removed: %d %v", st, root)
	}
}

func TestPoolFolderOperationsThroughTheDaemonsShare(t *testing.T) {
	w := newPoolWrites(t)
	sharePort := freePort(t)
	if st, res := w.adminJSON("PUT", "/api/share", map[string]any{
		"enabled": true, "host": "127.0.0.1", "port": sharePort, "writable": true, "backend": "native",
	}); st != 200 {
		t.Fatalf("enable share: %d %v", st, res)
	}
	share := fmt.Sprintf("http://127.0.0.1:%d", sharePort)
	do := func(method, path string, hdrs map[string]string) int {
		t.Helper()
		resp, _ := w.doReq(method, share+path, nil, hdrs)
		return resp.StatusCode
	}
	// The share runs folder operations through the same journal and the same mutex as the API.
	if st := do("MOVE", "/raw/shoot-a/", map[string]string{"Destination": share + "/raw/shoot-z/"}); st != 201 {
		t.Fatalf("MOVE of a collection through the share: %d", st)
	}
	if got := w.browse("shoot-z"); got != "file:IMG_1.CR3 file:IMG_2.CR3" {
		t.Fatalf("the API sees the folder renamed through the share: %s", got)
	}
	if st := do("MOVE", "/raw/root.txt", map[string]string{"Destination": share + "/raw/shoot-b/x.bin"}); st != 204 {
		t.Fatalf("MOVE over a file on another member through the share: %d", st)
	}
	w.wantOn("shoot-b/x.bin", 1)

	// One member away: a DELETE of a collection is accepted and hides it on every surface; a
	// MOVE of a collection that the member holds part of is refused with 503.
	if err := os.Rename(w.storeB, w.storeB+".away"); err != nil {
		t.Fatal(err)
	}
	resp, _ := w.doReq("MOVE", share+"/raw/shoot-z/", nil, map[string]string{"Destination": share + "/raw/shoot-y/"})
	if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "30" {
		t.Fatalf("MOVE of a collection with a holder away: %d", resp.StatusCode)
	}
	if st := do("DELETE", "/raw/shoot-z/", nil); st != 204 {
		t.Fatalf("DELETE of a collection with a holder away: %d", st)
	}
	if st := do("PROPFIND", "/raw/shoot-z/", map[string]string{"Depth": "0"}); st != 404 {
		t.Fatalf("the deleted collection over the share: %d", st)
	}
	if got := w.browse("shoot-z"); got != "404 not_found" {
		t.Fatalf("the deleted collection over the API: %s", got)
	}
	if err := os.Rename(w.storeB+".away", w.storeB); err != nil {
		t.Fatal(err)
	}
	// A request over the share finishes the delete on the member that returned.
	if st := do("PROPFIND", "/raw/", map[string]string{"Depth": "1"}); st != 207 {
		t.Fatalf("PROPFIND after the store returned: %d", st)
	}
	if w.svc.Pools.journal.HasPending(w.id) || strings.Contains(w.tree(2), "shoot-z") {
		t.Fatalf("the pending delete must have run: %q %+v", w.tree(2), w.journal())
	}
}
