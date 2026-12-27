package server

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Members of a shared directory under the core's own maintenance, against the real core
// (linux/SHARED-MODE-PLAN.md §6: "check, repair, cleanup, rebuild + promote behave for members
// exactly as for plain R=1 directories"; rebuild + promote is
// TestPoolIsServedAgainAfterStateIsLostRebuiltAndPromoted), the replacement of a healthy disk
// with rebalance (§3.7), the read rule for a path that is live on two members (§3.6), and a
// member that vanished from the catalog under a live shared directory.

// registryBytes is pools.json as it is on disk.
func (w *poolWrites) registryBytes() []byte {
	w.t.Helper()
	raw, err := os.ReadFile(filepath.Join(w.svcDir, "pools.json"))
	if err != nil {
		w.t.Fatal(err)
	}
	return raw
}

// seededReadable checks that every seeded file is served with its content.
func (w *poolWrites) seededReadable(except ...string) {
	w.t.Helper()
	skip := map[string]bool{}
	for _, p := range except {
		skip[p] = true
	}
	for path, content := range seeded() {
		if !skip[path] {
			w.content(path, content)
		}
	}
}

func TestPoolMembersTakeCheckRepairAndCleanupLikePlainDirectories(t *testing.T) {
	w := newPoolWrites(t)
	if chk := w.cli("check"); chk["healthy"] != true {
		t.Fatalf("check of a catalog with a shared directory: %v", chk)
	}
	for _, m := range w.members {
		rep := w.cli("repair", m.DirID)
		if rep["complete"] != true {
			t.Fatalf("repair of member %d: %v", m.Seq, rep)
		}
	}

	// A file deleted through the shared directory goes into the bin of its member; purged
	// there, its bytes are what cleanup reclaims.
	st, res, _ := w.call("DELETE", w.userBase+w.base+"/files/shoot-b/x.bin", nil)
	if st != 200 {
		t.Fatalf("delete: %d %v", st, res)
	}
	trashID, _ := res["trash_id"].(string)
	if trashID == "" {
		t.Fatalf("delete answer without a bin item: %v", res)
	}
	if st, res := w.bin("POST", "/admin/bin/purge", map[string]any{"id": trashID, "confirm": true}); st != 200 {
		t.Fatalf("purge: %d %v", st, res)
	}
	plan := w.cli("cleanup-plan")
	planID, _ := plan["plan_id"].(string)
	if planID == "" || len(asObjects(plan["items"])) == 0 {
		t.Fatalf("cleanup plan after a purge in a member: %v", plan)
	}
	applied := w.cli("cleanup-apply", planID)
	if fmt.Sprint(applied["skipped"]) != "0" || fmt.Sprint(applied["moved_to_trash"]) == "0" {
		t.Fatalf("cleanup apply: %v", applied)
	}

	if chk := w.cli("check"); chk["healthy"] != true {
		t.Fatalf("check after repair and cleanup: %v", chk)
	}
	w.seededReadable("shoot-b/x.bin")
	if st, res, _ := w.call("GET", w.userBase+w.base+"/files/shoot-b/x.bin", nil); st != 404 {
		t.Fatalf("the deleted file: %d %v", st, res)
	}
	w.mustUpload(w.userBase, "shoot-b/y.bin", "y", 2)
	if got := w.checkKinds(); got != "" {
		t.Fatalf("pool check after the maintenance: %s", got)
	}
}

func TestPoolHealthyDiskIsReplacedWithRebalanceWithoutARegistryChange(t *testing.T) {
	w := newPoolWrites(t)
	share := w.share(nil)
	storeC := filepath.Join(w.root, "store-c")
	if err := os.MkdirAll(storeC, 0o700); err != nil {
		t.Fatal(err)
	}
	idC := w.register(storeC)
	before := w.registryBytes()

	// Member 2 moves from store B to store C, by its directory id, as for any R=1 directory.
	if st, job := w.adminJSON("POST", "/api/rebalance", map[string]any{
		"dir": w.members[1].DirID, "old_store": w.idB, "new_store": idC,
	}); st != 202 {
		t.Fatalf("rebalance through the admin API: %d %v", st, job)
	}
	waitUntil(t, "member 2 to be on store C", func() bool {
		for _, d := range w.catalogDirs() {
			if d["id"] == w.members[1].DirID {
				stores, _ := d["stores"].([]any)
				return len(stores) == 1 && stores[0] == idC
			}
		}
		return false
	})
	if !bytes.Equal(before, w.registryBytes()) {
		t.Fatalf("a rebalance of a member must not change pools.json:\n%s\n%s", before, w.registryBytes())
	}
	st, detail := w.adminAPI("GET", "/api/pools/"+w.id, nil)
	layout := asObjects(detail["layout"])
	if st != 200 || len(layout) != 2 || layout[1]["store"] != idC {
		t.Fatalf("layout after the rebalance: %d %v", st, layout)
	}

	// Store B can go: nothing of the shared directory is on it any more.
	w.away()
	w.seededReadable()
	if st, body := w.dav("GET", share+"/raw/shoot-b/x.bin", nil, ""); st != 200 || body != "two:shoot-b/x.bin" {
		t.Fatalf("share GET after the rebalance: %d %q", st, body)
	}
	if d := w.listed("raw"); d == nil || d["state"] != "ok" {
		t.Fatalf("dir list after the rebalance with the old store away: %v", d)
	}
	w.mustUpload(w.userBase, "shoot-b/after.bin", "after", 2)
	if got := w.checkKinds(); got != "" {
		t.Fatalf("pool check after the rebalance: %s", got)
	}
}

func TestPoolPathOnTwoMembersIsServedFromTheLowestSeq(t *testing.T) {
	w := newPoolWrites(t)
	share := w.share(nil)
	// Broken by hand: shoot-b/x.bin (member 2) is also put on member 1.
	w.seed(w.members[0].DirID, "shoot-b/x.bin", "dup:shoot-b/x.bin")

	for surface, url := range w.surfaces() {
		resp, body := w.doReq("GET", url+w.base+"/files/shoot-b/x.bin", nil, map[string]string{"X-OKDisk-Admin": "1"})
		if resp.StatusCode != 200 || string(body) != "dup:shoot-b/x.bin" {
			t.Fatalf("%s download of a duplicated path: %d %q", surface, resp.StatusCode, body)
		}
		st, res, _ := w.call("GET", url+w.base+"/browse?path=shoot-b", nil)
		entries := asObjects(res["entries"])
		if st != 200 || len(entries) != 1 || entries[0]["size"] != float64(len("dup:shoot-b/x.bin")) {
			t.Fatalf("%s browse of a duplicated path: %d %v", surface, st, entries)
		}
	}
	if st, body := w.dav("GET", share+"/raw/shoot-b/x.bin", nil, ""); st != 200 || body != "dup:shoot-b/x.bin" {
		t.Fatalf("share GET of a duplicated path: %d %q", st, body)
	}
	if got := w.checkKinds(); got != "duplicate_file" {
		t.Fatalf("pool check: %q, want duplicate_file", got)
	}
	// Nothing is deleted automatically.
	if got := w.holders("shoot-b/x.bin"); len(got) != 2 {
		t.Fatalf("holders after the reads and the check: %v", got)
	}
}

func TestPoolMemberThatVanishedFromTheCatalogFailsClosedUntilForgotten(t *testing.T) {
	w := newPoolWrites(t)
	share := w.share(nil)
	// The member's disk is lost and its directory is dropped by hand with okdiskctl instead of
	// through the daemon's forget.
	w.away()
	w.cli("dir-forget", w.members[1].DirID)

	for surface, url := range w.surfaces() {
		st, res, _ := w.call("GET", url+w.base+"/browse", nil)
		wantError(t, surface+" browse", st, res, 500, "member_error")
		st, res, _ = w.upload(url, "new/file.bin", "x", nil)
		wantError(t, surface+" upload", st, res, 500, "member_error")
	}
	if st, _ := w.dav("GET", share+"/raw/root.txt", nil, ""); st != 500 {
		t.Fatalf("share GET with a vanished member: %d", st)
	}
	if got := w.checkKinds(); !strings.Contains(got, "member_missing") {
		t.Fatalf("pool check: %q, want member_missing", got)
	}

	// The daemon's forget takes the member out of the registry; the rest is served again.
	st, res := w.adminAPI("POST", "/api/pools/"+w.id+"/forget", map[string]any{"member": 2, "confirm": true})
	if st != 200 {
		t.Fatalf("forget of the vanished member: %d %v", st, res)
	}
	if got := w.seqs(); got != "1" {
		t.Fatalf("members after the forget: %s", got)
	}
	// What the hand-made dir-forget threw away cannot be had back: the catalog's index of the
	// member is gone, so the list of lost files is empty, and the catalog no longer says which
	// store the member was on, so the store stays registered.
	lost, _ := res["lost_files"].(map[string]any)
	store, _ := res["store"].(map[string]any)
	if fmt.Sprint(lost["files"]) != "0" || store["unregistered"] != false || store["kept"] == nil {
		t.Fatalf("forget answer after a hand-made dir-forget: %v", res)
	}
	w.content("root.txt", "one:root.txt")
	w.content("shoot-a/IMG_1.CR3", "one:shoot-a/IMG_1.CR3")
	if st, res, _ := w.upload(w.userBase, "new/file.bin", "x", nil); st != 201 {
		t.Fatalf("upload after the forget: %d %v", st, res)
	}
}
