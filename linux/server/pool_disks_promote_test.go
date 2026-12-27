package server

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"okdisk/pool"
)

// A transfer between top-level directories (Phase 6) while a disk of the shared directory is
// being drained (Phase 5), against the real core, on the user API and over the daemon's WebDAV
// share. The rig is the one of the transfer tests: the shared directory "raw" over members 1
// (store A) and 2 (store B), and the plain directory "picks" with two replicas on stores of its
// own. Member 2 is drained, so everything it holds goes to member 1.
//
// What must hold:
//
//   - a transfer never acts on one of two copies of a file: a move of the drain that was
//     interrupted is completed or undone before the transfer looks at anything, and while that
//     cannot be done the transfer waits (503 with Retry-After);
//   - the file a transfer moved out stays out: no copy of it comes back with the drain;
//   - nothing a transfer brings into the shared directory lands on the member that is leaving.

// promoteDrainFiles are the files of the shared directory of the rig, with their content.
func promoteDrainFiles() map[string]string {
	files := seeded()
	files["shoot-a/sub/deep/IMG_3.CR3"] = "one:shoot-a/sub/deep/IMG_3.CR3"
	files["shoot-a/sub/IMG_4.CR3"] = "two:shoot-a/sub/IMG_4.CR3"
	return files
}

// interruptDrain starts the drain of member 2 and lets its runner "die" the first time it
// passes point. It returns the journal entry and the file that was in transfer.
func (r *promoteRig) interruptDrain(point pool.HookPoint) (opID, path string) {
	r.t.Helper()
	r.svc.Pools.hook = func(p pool.HookPoint, _ *pool.Op, step int) error {
		if p == point && step == 0 {
			return errTestCrash
		}
		return nil
	}
	st, res := r.adminAPI("POST", "/api/pools/"+r.id+"/drain", map[string]any{"member": 2, "discard_bin": true})
	if st != 202 {
		r.t.Fatalf("start the drain: %d %v", st, res)
	}
	opID = res["drain"].(map[string]any)["operation"].(string)
	waitUntil(r.t, "the runner to stop at "+string(point), func() bool { return !r.svc.Pools.drainActive(opID) })
	r.svc.Pools.hook = nil
	path, _ = r.drainState()["current"].(string)
	if path == "" {
		r.t.Fatalf("no file in transfer at %s: %v", point, r.drainState())
	}
	return opID, path
}

// finishDrain lets the drain run to its end and checks what is left: one member, every file of
// files on it exactly once, and gone not served and not stored anywhere in the shared directory.
func (r *promoteRig) finishDrain(opID string, files map[string]string, gone ...string) {
	r.t.Helper()
	r.svc.Pools.runDrain(opID)
	r.waitDrain("done")
	r.members = r.poolRig.members(r.id)
	if got := r.seqs(); got != "1" {
		r.t.Fatalf("members after the drain: %q", got)
	}
	r.onOneMember("after the drain", files)
	for _, path := range gone {
		if got := r.liveHolders(path); len(got) != 0 {
			r.t.Fatalf("%s was moved out of the shared directory and is back on members %v", path, got)
		}
		if resp, _ := r.doReq("GET", r.userBase+r.base+"/files/"+path, nil, nil); resp.StatusCode != 404 {
			r.t.Fatalf("%s was moved out of the shared directory and answers %d", path, resp.StatusCode)
		}
	}
	if got := r.checkKinds(); got != pool.FindMembersBelowMinimum {
		r.t.Fatalf("pool check after the drain: %q", got)
	}
}

func TestPromoteOfTheFileADrainLeftInTransfer(t *testing.T) {
	points := []pool.HookPoint{pool.HookDrainIntent, pool.HookDrainCopied, pool.HookDrainVerified, pool.HookDrainFlipped, pool.HookDrainDeleted}
	for _, point := range points {
		for _, via := range []string{"api", "webdav"} {
			t.Run(string(point)+" "+via, func(t *testing.T) {
				r := newPromoteRig(t)
				files := promoteDrainFiles()
				opID, path := r.interruptDrain(point)
				content := files[path]
				// The move is half done, and every surface sees the file once.
				r.content(path, content)

				// The promote of that very file.
				if via == "api" {
					st, res, _ := r.promote(r.userBase, path, "picked.CR3", nil)
					if st != 200 || res["complete"] != true || num(res, "copied") != 1 || num(res, "source_deleted") != 1 {
						t.Fatalf("promote of the file in transfer: %d %v", st, res)
					}
					r.wantPlain(r.picks, "picked.CR3", content)
					// Neither member holds it any more, hidden or not, and the drain names no file.
					if got := r.liveHolders(path); len(got) != 0 {
						t.Fatalf("after the promote %s is still stored on members %v", path, got)
					}
					if cur, _ := r.drainState()["current"].(string); cur != "" {
						t.Fatalf("the drain still names %q as in transfer", cur)
					}
					delete(files, path)
					r.finishDrain(opID, files, path)
					r.wantPlain(r.picks, "picked.CR3", content)
				} else {
					// Cross-dir WebDAV MOVE with a shared directory is refused with 405 and leaves
					// both the file and the drain untouched.
					share := r.share(nil)
					if st, body := r.dav("MOVE", share+"/raw/"+path, map[string]string{"Destination": share + "/picks/picked.CR3"}, ""); st != 405 {
						t.Fatalf("cross-dir MOVE from shared dir: %d %s, want 405", st, body)
					}
					if got := r.plain(r.picks); got != "" {
						t.Fatalf("refused MOVE wrote to destination: %s", got)
					}
					r.finishDrain(opID, files)
				}
			})
		}
	}
}

func TestCopyOfTheFileADrainLeftInTransferReadsItsOneCopy(t *testing.T) {
	for _, point := range []pool.HookPoint{pool.HookDrainCopied, pool.HookDrainFlipped} {
		t.Run(string(point), func(t *testing.T) {
			r := newPromoteRig(t)
			files := promoteDrainFiles()
			opID, path := r.interruptDrain(point)
			share := r.share(nil)
			// A copy only reads the shared directory: it takes the copy every surface serves,
			// and leaves the move of the drain as it is.
			st, res, _ := r.promote(r.userBase, path, "copy-api.CR3", map[string]any{"copy": true})
			if st != 200 || res["complete"] != true || num(res, "copied") != 1 || num(res, "source_deleted") != 0 {
				t.Fatalf("copy of the file in transfer: %d %v", st, res)
			}
			if st, body := r.dav("COPY", share+"/raw/"+path, map[string]string{"Destination": share + "/picks/copy-dav.CR3"}, ""); st != 405 {
				t.Fatalf("cross-dir COPY from shared dir: %d %s, want 405", st, body)
			}
			r.wantPlain(r.picks, "copy-api.CR3", files[path])
			r.content(path, files[path])
			if cur, _ := r.drainState()["current"].(string); cur != path {
				t.Fatalf("in transfer after the copies: %q", cur)
			}
			r.finishDrain(opID, files)
		})
	}
}

func TestPromoteWaitsWhileTheMoveOfADrainCannotBeSettled(t *testing.T) {
	r := newPromoteRig(t)
	files := promoteDrainFiles()
	// The copy has landed on member 1 and is not verified; then store A goes away.
	opID, path := r.interruptDrain(pool.HookDrainCopied)
	share := r.share(nil)
	if err := os.Rename(r.storeA, r.storeA+".away"); err != nil {
		t.Fatal(err)
	}
	st, res, hdr := r.promote(r.userBase, path, "picked.CR3", nil)
	if st != 503 || res["error"] != "replica_unavailable" || hdr.Get("Retry-After") == "" ||
		!strings.Contains(fmt.Sprint(res["message"]), "being drained") {
		t.Fatalf("promote while the move cannot be settled: %d %v %v", st, res, hdr)
	}
	if st, _ := r.dav("MOVE", share+"/raw/"+path, map[string]string{"Destination": share + "/picks/picked.CR3"}, ""); st != 405 {
		t.Fatalf("cross-dir MOVE from shared dir: %d, want 405", st)
	}
	// So is every other write to the shared directory, like behind any half-applied operation.
	if st, res, _ := r.upload(r.userBase, "shoot-b/late.bin", "late", nil); st != 503 {
		t.Fatalf("upload while the move cannot be settled: %d %v", st, res)
	}
	if got := r.plain(r.picks); got != "" {
		t.Fatalf("the refused promotes wrote to the destination: %s", got)
	}
	// Reading goes on: the file is served from the member that has it, and a copy takes it.
	r.content(path, files[path])
	if st, res, _ := r.promote(r.userBase, path, "copied.CR3", map[string]any{"copy": true}); st != 200 || num(res, "copied") != 1 {
		t.Fatalf("copy while the move cannot be settled: %d %v", st, res)
	}
	r.wantPlain(r.picks, "copied.CR3", files[path])

	if err := os.Rename(r.storeA+".away", r.storeA); err != nil {
		t.Fatal(err)
	}
	if got := r.liveHolders(path); fmt.Sprint(got) != "[1 2]" {
		t.Fatalf("with the store back %s is stored on %v", path, got)
	}
	// Now the promote settles the move (the copy verifies, the source goes) and moves the file.
	st, res, _ = r.promote(r.userBase, path, "picked.CR3", nil)
	if st != 200 || res["complete"] != true || num(res, "source_deleted") != 1 {
		t.Fatalf("promote with the store back: %d %v", st, res)
	}
	r.wantPlain(r.picks, "picked.CR3", files[path])
	if got := r.liveHolders(path); len(got) != 0 {
		t.Fatalf("after the promote %s is stored on %v", path, got)
	}
	delete(files, path)
	r.finishDrain(opID, files, path)
}

func TestTransfersIntoASharedDirectoryAvoidTheDrainingMember(t *testing.T) {
	t.Setenv(EnvPoolDrainRetrySeconds, "1")
	r := newPromoteRig(t)
	files := promoteDrainFiles()
	share := r.share(nil)
	for path, content := range map[string]string{"new.bin": "plain:new.bin", "set/1.bin": "plain:set/1.bin", "set/sub/2.bin": "plain:set/sub/2.bin"} {
		r.seed(r.picks, path, content)
	}

	// The entry of the drain is written and its runner not started: the drain is between two
	// files for as long as the test wants.
	pm := r.svc.Pools
	unlock := pm.store.Lock(r.id)
	op, err := pm.Engine().StartDrain(context.Background(), r.id, pool.DrainRequest{Seq: 2})
	unlock()
	if err != nil {
		t.Fatal(err)
	}

	// Into shoot-b, whose files are all on member 2: the folder group would send a new file
	// there. A file on the API, a folder over WebDAV, a folder on the API.
	st, res, _ := r.transfer(r.userBase, r.picks, map[string]any{"path": "new.bin", "to_dir": r.id, "new_path": "shoot-b/new.bin", "copy": true})
	if st != 200 || res["complete"] != true || num(res, "copied") != 1 {
		t.Fatalf("copy of a file into the shared directory during the drain: %d %v", st, res)
	}
	if st, body := r.dav("COPY", share+"/picks/set/", map[string]string{"Destination": share + "/raw/shoot-b/set-dav/"}, ""); st != 405 {
		t.Fatalf("cross-dir COPY into shared dir: %d %s, want 405", st, body)
	}
	st, res, _ = r.transfer(r.userBase, r.picks, map[string]any{"path": "set", "to_dir": r.id, "new_path": "shoot-b/set-api", "copy": true})
	if st != 200 || res["complete"] != true || num(res, "copied") != 2 {
		t.Fatalf("copy of a folder into the shared directory during the drain: %d %v", st, res)
	}
	for path, content := range map[string]string{
		"shoot-b/new.bin":       "plain:new.bin",
		"shoot-b/set-api/1.bin": "plain:set/1.bin", "shoot-b/set-api/sub/2.bin": "plain:set/sub/2.bin",
	} {
		files[path] = content
		if got := r.liveHolders(path); fmt.Sprint(got) != "[1]" {
			t.Fatalf("%s was placed on %v during the drain of member 2", path, got)
		}
	}
	// The folders a transfer created are not on the member that is leaving either.
	for _, e := range asObjects(r.cli("browse", r.members[1].DirID, "shoot-b")["entries"]) {
		if name := fmt.Sprint(e["name"]); strings.HasPrefix(name, "set-") {
			t.Fatalf("the folder %s was created on the draining member", name)
		}
	}

	// A file that is still on the draining member is promoted from there, like it is read.
	st, res, _ = r.promote(r.userBase, "shoot-b/x.bin", "x.bin", nil)
	if st != 200 || res["complete"] != true || num(res, "source_deleted") != 1 {
		t.Fatalf("promote from the draining member: %d %v", st, res)
	}
	r.wantPlain(r.picks, "x.bin", files["shoot-b/x.bin"])
	delete(files, "shoot-b/x.bin")

	// The source of a promote goes into the bin of its member, like a delete: the drain moves
	// everything else and keeps the member until that item is purged (or restored).
	pm.runDrain(op.ID)
	stuck := r.waitDrain("stuck")
	if !strings.Contains(fmt.Sprint(stuck["error"]), "bin of member 2 holds 1 items") {
		t.Fatalf("drain with the promoted file in the member's bin: %v", stuck)
	}
	row := r.binRow(func(it map[string]any) bool { return it["path"] == "shoot-b/x.bin" })
	if row == nil {
		t.Fatalf("the promoted file is not in the bin: %v", r.binRows())
	}
	if st, res := r.bin("POST", "/admin/bin/purge", map[string]any{"id": row["id"], "confirm": true}); st != 200 {
		t.Fatalf("purge: %d %v", st, res)
	}
	r.finishDrain(op.ID, files, "shoot-b/x.bin")
	r.wantPlain(r.picks, "x.bin", "two:shoot-b/x.bin")
}
