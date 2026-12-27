package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"okdisk/pool"
)

// Whole-pool operations against the real core (linux/SHARED-MODE-PLAN.md, Phase 4): rename,
// scheduled delete, restore, permanent delete, add a disk, the bin, capacity, access rules, and
// recovery after the loss of STATE or of the service directory.

// ---- helpers ----

func (w *poolWrites) away() {
	w.t.Helper()
	if err := os.Rename(w.storeB, w.storeB+".away"); err != nil {
		w.t.Fatal(err)
	}
}

func (w *poolWrites) back() {
	w.t.Helper()
	if err := os.Rename(w.storeB+".away", w.storeB); err != nil {
		w.t.Fatal(err)
	}
}

// adminAPI calls an /api/… route of the admin site.
func (p *poolRig) adminAPI(method, path string, payload any) (int, map[string]any) {
	p.t.Helper()
	return p.adminJSON(method, path, payload)
}

// bin calls an /admin/bin route.
func (p *poolRig) bin(method, path string, payload any) (int, map[string]any) {
	p.t.Helper()
	st, res, _ := p.jsonCall(method, p.adminBase+path, payload, map[string]string{"X-OKDisk-Admin": "1"})
	return st, res
}

// binRows summarises GET /admin/bin: one "kind:dir_name:path[:group N]" per row.
func (p *poolRig) binRows() []string {
	p.t.Helper()
	st, res := p.bin("GET", "/admin/bin", nil)
	if st != 200 {
		p.t.Fatalf("bin list: %d %v", st, res)
	}
	var out []string
	for _, it := range asObjects(res["items"]) {
		row := fmt.Sprintf("%v:%v:%v", it["kind"], it["dir_name"], it["path"])
		if it["group"] == true {
			row += fmt.Sprintf(":group %v", it["items"])
		}
		out = append(out, row)
	}
	sort.Strings(out)
	return out
}

func (p *poolRig) binRow(match func(map[string]any) bool) map[string]any {
	p.t.Helper()
	_, res := p.bin("GET", "/admin/bin", nil)
	for _, it := range asObjects(res["items"]) {
		if match(it) {
			return it
		}
	}
	return nil
}

// where says where every member directory of a pool is in the catalog: "live bin".
func (p *poolRig) where(members []pool.Member) string {
	p.t.Helper()
	cat := catalogFromStatus(p.cli("status"))
	var out []string
	for _, m := range members {
		out = append(out, cat.Where(m.DirID))
	}
	return strings.Join(out, " ")
}

func (p *poolRig) poolState(id string) string {
	p.t.Helper()
	reg, err := p.svc.Pools.Store().Snapshot()
	if err != nil {
		p.t.Fatal(err)
	}
	if pl := reg.Pool(id); pl != nil {
		return string(pl.State)
	}
	return "<gone>"
}

// listed reports the entry of GET /v1/dirs with this name, or nil.
func (p *poolRig) listed(name string) map[string]any {
	p.t.Helper()
	st, list, _ := p.userJSON("GET", "/v1/dirs", nil)
	if st != 200 {
		p.t.Fatalf("dir list: %d %v", st, list)
	}
	return dirByName(list, name)
}

// share turns the daemon's WebDAV share on and returns its base URL.
func (p *poolRig) share(extra map[string]any) string {
	p.t.Helper()
	port := freePort(p.t)
	cfg := map[string]any{"enabled": true, "host": "127.0.0.1", "port": port, "writable": true, "backend": "native"}
	for k, v := range extra {
		cfg[k] = v
	}
	if st, res := p.adminJSON("PUT", "/api/share", cfg); st != 200 {
		p.t.Fatalf("enable share: %d %v", st, res)
	}
	return fmt.Sprintf("http://127.0.0.1:%d", port)
}

func (p *poolRig) dav(method, url string, hdrs map[string]string, body string) (int, string) {
	p.t.Helper()
	var b []byte
	if body != "" {
		b = []byte(body)
	}
	resp, raw := p.doReq(method, url, b, hdrs)
	return resp.StatusCode, string(raw)
}

func (p *poolRig) memberNames(members []pool.Member) string {
	p.t.Helper()
	cat := catalogFromStatus(p.cli("status"))
	var out []string
	for _, m := range members {
		d, _ := cat.Dir(m.DirID)
		out = append(out, d.Name)
	}
	return strings.Join(out, " ")
}

// journalKinds is every journal entry as "kind:state", oldest first.
func (p *poolRig) journalKinds() string {
	var out []string
	for _, op := range p.svc.Pools.journal.Ops() {
		out = append(out, string(op.Kind)+":"+string(op.Status()))
	}
	return strings.Join(out, " ")
}

// ---- rename ----

func TestPoolRenameOnBothAPIsAndTheShare(t *testing.T) {
	w := newPoolWrites(t)
	share := w.share(nil)
	if st, res := w.adminJSON("POST", "/api/dirs", map[string]any{"name": "docs", "replicas": 1}); st != 200 {
		t.Fatalf("create docs: %d %v", st, res)
	}
	otherID, _ := w.createPool("scans")

	// The namespace is shared with plain directories and with other shared directories.
	for surface, url := range w.surfaces() {
		for name, want := range map[string]int{"docs": 409, "scans": 409, "a/b": 400, ".okdisk-pool/x": 400, "": 400} {
			st, res, _ := w.call("PATCH", url+w.base, map[string]any{"name": name})
			if st != want {
				t.Fatalf("%s rename to %q: %d %v, want %d", surface, name, st, res, want)
			}
			if want == 409 && res["error"] != "exists" {
				t.Fatalf("%s rename to %q: %v", surface, name, res)
			}
		}
	}
	if w.listed("raw") == nil || len(w.journal()) != 0 {
		t.Fatal("a refused rename must change nothing")
	}

	st, res, _ := w.call("PATCH", w.userBase+w.base, map[string]any{"name": "photos"})
	if st != 200 || res["id"] != w.id || res["name"] != "photos" || res["old_name"] != "raw" || res["pending_members"] != float64(0) || res["state"] != "live" {
		t.Fatalf("rename: %d %v", st, res)
	}
	// Every surface serves it under the new name at once, with the same id and the same files.
	if w.listed("raw") != nil || w.listed("photos")["id"] != w.id {
		t.Fatal("the directory list must show the new name")
	}
	w.content("shoot-a/IMG_1.CR3", "one:shoot-a/IMG_1.CR3")
	if st, body := w.dav("GET", share+"/photos/shoot-b/x.bin", nil, ""); st != 200 || body != "two:shoot-b/x.bin" {
		t.Fatalf("share GET under the new name: %d %q", st, body)
	}
	if st, _ := w.dav("GET", share+"/raw/shoot-b/x.bin", nil, ""); st != 404 {
		t.Fatalf("share GET under the old name: %d", st)
	}
	if st, _ := w.dav("PUT", share+"/raw/new.bin", nil, "x"); st == 201 || st == 204 {
		t.Fatalf("share PUT under the old name must not reach the shared directory: %d", st)
	}
	// The members carry the new name (the registry rebuild reads it from there).
	want1, _ := pool.MemberDirName(w.id, 1, "photos")
	want2, _ := pool.MemberDirName(w.id, 2, "photos")
	if got := w.memberNames(w.members); got != want1+" "+want2 {
		t.Fatalf("member names: %s", got)
	}
	// The old name is free for a plain directory, the new one is taken.
	if st, res := w.adminJSON("POST", "/api/dirs", map[string]any{"name": "photos", "replicas": 1}); st != 409 {
		t.Fatalf("plain directory with the new name: %d %v", st, res)
	}
	if st, res := w.adminJSON("POST", "/api/dirs", map[string]any{"name": "raw", "replicas": 1}); st != 200 {
		t.Fatalf("plain directory with the old name: %d %v", st, res)
	}

	// With a member away the rename still happens at once; that member is renamed when its
	// store returns, and nothing waits for it meanwhile.
	w.away()
	st, res, _ = w.call("PATCH", w.adminBase+FilesPrefix+w.base, map[string]any{"name": "pictures"})
	if st != 200 || res["name"] != "pictures" || res["pending_members"] != float64(1) {
		t.Fatalf("rename with a member away: %d %v", st, res)
	}
	if got := w.journalKinds(); got != "pool_rename:done pool_rename:waiting" {
		t.Fatalf("journal: %s", got)
	}
	if w.listed("pictures") == nil {
		t.Fatal("served under the new name while a member is away")
	}
	if st, res, _ := w.upload(w.userBase, "fresh/new.txt", "new", nil); st != 201 {
		t.Fatalf("an upload while a member rename is pending: %d %v", st, res)
	}
	w.back()
	w.svc.Pools.reconcile("test")
	want2, _ = pool.MemberDirName(w.id, 2, "pictures")
	if got := w.memberNames(w.members[1:]); got != want2 || w.svc.Pools.journal.HasPending(w.id) {
		t.Fatalf("after the store returned: %s (%s)", got, w.journalKinds())
	}
	// The admin route renames too; unknown ids and ids of other things are not found.
	if st, res := w.adminAPI("POST", "/api/pools/"+w.id+"/rename", map[string]any{"name": "raw2"}); st != 200 || res["name"] != "raw2" {
		t.Fatalf("admin rename: %d %v", st, res)
	}
	if st, _ := w.adminAPI("POST", "/api/pools/"+w.members[0].DirID+"/rename", map[string]any{"name": "x"}); st != 404 {
		t.Fatalf("rename by a member id: %d", st)
	}
	_ = otherID
}

// ---- scheduled delete ----

func TestPoolDeleteWithAnOfflineMemberHidesEverythingAtOnceAndCompletesOnReturn(t *testing.T) {
	w := newPoolWrites(t)
	share := w.share(nil)
	// A third store, so that a new shared directory can be created while store B is away.
	storeC := filepath.Join(w.root, "store-c")
	if err := os.MkdirAll(storeC, 0o700); err != nil {
		t.Fatal(err)
	}
	w.register(storeC)
	w.away()

	st, res, _ := w.call("DELETE", w.userBase+w.base, nil)
	if st != 200 || res["id"] != w.id || res["state"] != "deleted" || res["pending_members"] != float64(1) || len(res["trash_ids"].([]any)) != 1 {
		t.Fatalf("delete with member 2 away: %d %v", st, res)
	}
	if got := w.where(w.members); got != "bin live" {
		t.Fatalf("members after the delete: %s", got)
	}
	// From that answer on nothing serves the shared directory, including the part on the disk
	// that is away.
	if w.listed("raw") != nil {
		t.Fatal("GET /v1/dirs still lists the deleted shared directory")
	}
	for surface, url := range w.surfaces() {
		for _, route := range []string{"/browse", "/files", "/files/shoot-a/IMG_1.CR3", "/files/shoot-b/x.bin", "/capacity"} {
			if st, res, _ := w.call("GET", url+w.base+route, nil); st != 404 {
				t.Fatalf("%s GET %s of a deleted shared directory: %d %v", surface, route, st, res)
			}
		}
		if st, res, _ := w.upload(url, "late.txt", "x", nil); st != 404 {
			t.Fatalf("%s upload into a deleted shared directory: %d %v", surface, st, res)
		}
		if st, res, _ := w.call("DELETE", url+w.base, nil); st != 404 {
			t.Fatalf("%s second delete: %d %v", surface, st, res)
		}
	}
	if st, body := w.dav("PROPFIND", share+"/", map[string]string{"Depth": "1"}, ""); st != 207 || strings.Contains(body, "raw") {
		t.Fatalf("share root after the delete: %d\n%s", st, body)
	}
	for _, path := range []string{"/raw/", "/raw/shoot-a/IMG_1.CR3", "/raw/shoot-b/x.bin"} {
		if st, _ := w.dav("GET", share+path, nil, ""); st != 404 {
			t.Fatalf("share GET %s after the delete: %d", path, st)
		}
	}
	if st, _ := w.dav("PUT", share+"/raw/late.bin", nil, "x"); st == 201 || st == 204 {
		t.Fatalf("share PUT into a deleted shared directory: %d", st)
	}
	_, status := w.adminJSON("GET", "/api/status", nil)
	if dirByName(status["core"].(map[string]any), "raw") != nil {
		t.Fatal("the admin status still lists the deleted shared directory")
	}
	// The admin sees it: one row in the bin, with the member that is still owed.
	row := w.binRow(func(it map[string]any) bool { return it["id"] == w.id })
	if row == nil || row["kind"] != "dir" || row["dir_name"] != "raw" || row["mode"] != "shared" || row["members"] != float64(2) ||
		row["members_in_bin"] != float64(1) || row["pending_members"] != float64(1) {
		t.Fatalf("bin row of the deleted shared directory: %v (rows %v)", row, w.binRows())
	}
	if got := w.binRows(); len(got) != 1 {
		t.Fatalf("the members must not be listed by themselves: %v", got)
	}

	// The name is free at once: a new shared directory takes it while the delete is pending.
	newID, created := w.createPool("raw")
	if newID == w.id || created["members"] != float64(2) {
		t.Fatalf("name reuse while a delete is pending: %v", created)
	}
	if st, res, _, _ := w.send("PUT", w.userBase+"/v1/dirs/"+newID+"/files/new/a.txt", []byte("fresh"), nil); st != 201 {
		t.Fatalf("upload into the new shared directory: %d %v", st, res)
	}
	if st, body := w.dav("GET", share+"/raw/new/a.txt", nil, ""); st != 200 || body != "fresh" {
		t.Fatalf("the share serves the new shared directory under the name: %d %q", st, body)
	}
	if st, _ := w.dav("GET", share+"/raw/shoot-a/IMG_1.CR3", nil, ""); st != 404 {
		t.Fatalf("nothing of the old shared directory may show through: %d", st)
	}

	// The store returns: the reconciler deletes the member before anything from it is served.
	w.back()
	w.svc.Pools.reconcile("test")
	if got := w.where(w.members); got != "bin bin" {
		t.Fatalf("after the store returned: %s (%s)", got, w.journalKinds())
	}
	if w.svc.Pools.journal.HasPending(w.id) {
		t.Fatalf("the delete must be complete: %s", w.journalKinds())
	}
	row = w.binRow(func(it map[string]any) bool { return it["id"] == w.id })
	if row["members_in_bin"] != float64(2) || row["pending_members"] != float64(0) || row["files"] != float64(4) {
		t.Fatalf("bin row after the store returned: %v", row)
	}
	if st, body := w.dav("GET", share+"/raw/shoot-b/x.bin", nil, ""); st != 404 {
		t.Fatalf("the returned store must not serve the deleted part: %d %q", st, body)
	}
	// Browsing the row shows what a restore brings back: the union of both members.
	st, br := w.bin("GET", "/admin/bin/"+w.id+"/browse", nil)
	var names []string
	for _, e := range asObjects(br["entries"]) {
		names = append(names, fmt.Sprint(e["kind"], ":", e["name"]))
	}
	if st != 200 || strings.Join(names, " ") != "folder:empty file:root.txt folder:shoot-a folder:shoot-b" || br["dir"] != w.id ||
		br["members"] != float64(2) || br["incomplete"] != false {
		t.Fatalf("browse of the deleted shared directory: %d %v", st, br)
	}
	st, br = w.bin("GET", "/admin/bin/"+w.id+"/browse?path=shoot-a", nil)
	if st != 200 || len(asObjects(br["entries"])) != 2 {
		t.Fatalf("browse of a folder of the deleted shared directory: %d %v", st, br)
	}
	// The bin items of the member directories themselves are not addressable.
	reg0, _ := w.svc.Pools.Store().Snapshot()
	memberItem := reg0.Pool(w.id).Members[0].TrashID
	for _, route := range []string{"/admin/bin/restore", "/admin/bin/purge"} {
		if st, res := w.bin("POST", route, map[string]any{"id": memberItem, "confirm": true}); st != 409 || res["error"] != "conflict" {
			t.Fatalf("%s of a member's own bin item: %d %v", route, st, res)
		}
	}
	if got := w.where(w.members); got != "bin bin" {
		t.Fatalf("a refused bin request changed a member: %s", got)
	}
	if st, res, _ := w.call("GET", w.userBase+"/v1/dirs/"+newID+"/browse", nil); st != 200 || entrySummary(res) != "folder:new" {
		t.Fatalf("the new shared directory is untouched: %d %v", st, res)
	}
	// The registry holds the bin items of both members; `pool check` has nothing to report.
	reg, _ := w.svc.Pools.Store().Snapshot()
	for _, m := range reg.Pool(w.id).Members {
		if m.TrashID == "" {
			t.Fatalf("member %d has no bin item in the registry", m.Seq)
		}
	}
	if st, rep := w.adminAPI("GET", "/api/pools/check", nil); st != 200 || rep["ok"] != true {
		t.Fatalf("pool check: %d %v", st, rep)
	}
}

func TestPoolDeleteKeepsAPendingFolderDeleteForARestore(t *testing.T) {
	// A folder delete is pending for a member that is away when the whole shared directory is
	// deleted and later restored: the folder must stay deleted, on the member that was away too.
	w := newPoolWrites(t)
	w.away()
	if st, res, _ := w.call("DELETE", w.userBase+w.base+"/folders", map[string]any{"path": "shoot-a"}); st != 200 || res["pending_members"] != float64(1) {
		t.Fatalf("folder delete: %d %v", st, res)
	}
	if st, res := w.adminAPI("POST", "/api/pools/"+w.id+"/delete", nil); st != 200 || res["pending_members"] != float64(1) {
		t.Fatalf("delete: %d %v", st, res)
	}
	// The store returns while the shared directory is in the bin: both steps run on the member,
	// the older one first, and nothing is reported as stuck meanwhile.
	w.back()
	w.svc.Pools.reconcile("test")
	if got := w.where(w.members); got != "bin bin" || w.svc.Pools.journal.HasPending(w.id) {
		t.Fatalf("after the store returned: %s (%s)", got, w.journalKinds())
	}
	if st, rep := w.adminAPI("GET", "/api/pools/check", nil); st != 200 || rep["ok"] != true {
		t.Fatalf("pool check: %d %v", st, rep)
	}
	if st, res := w.adminAPI("POST", "/api/pools/"+w.id+"/restore", nil); st != 200 || res["pending_members"] != float64(0) {
		t.Fatalf("restore: %d %v", st, res)
	}
	if got := w.browse(""); got != "folder:empty folder:shoot-b file:root.txt" {
		t.Fatalf("the folder must stay deleted after the restore: %s", got)
	}
	if strings.Contains(w.tree(2), "shoot-a/IMG_2.CR3") {
		t.Fatalf("member 2 still holds the deleted folder: %s", w.tree(2))
	}

	// The same with the store still away when the shared directory is restored: the member's
	// part of the folder stays hidden, and is removed when the store returns.
	w2 := newPoolWrites(t)
	w2.away()
	if st, res, _ := w2.call("DELETE", w2.userBase+w2.base+"/folders", map[string]any{"path": "shoot-a"}); st != 200 {
		t.Fatalf("folder delete: %d %v", st, res)
	}
	if st, res := w2.adminAPI("POST", "/api/pools/"+w2.id+"/delete", nil); st != 200 {
		t.Fatalf("delete: %d %v", st, res)
	}
	if st, res := w2.adminAPI("POST", "/api/pools/"+w2.id+"/restore", nil); st != 200 || res["pending_members"] != float64(0) {
		t.Fatalf("restore with the store away: %d %v", st, res)
	}
	if got := w2.where(w2.members); got != "live live" {
		t.Fatalf("members: %s", got)
	}
	if got := w2.browse(""); strings.Contains(got, "shoot-a") {
		t.Fatalf("the deleted folder shows through after the restore: %s", got)
	}
	w2.back()
	w2.svc.Pools.reconcile("test")
	if w2.svc.Pools.journal.HasPending(w2.id) || strings.Contains(w2.tree(2), "shoot-a/IMG_2.CR3") {
		t.Fatalf("the folder delete must have run on the member that returned: %s (%s)", w2.tree(2), w2.journalKinds())
	}
	w2.content("shoot-b/x.bin", "two:shoot-b/x.bin")
}

// ---- restore ----

func TestPoolRestoreCancelsAPendingDeleteOnTheDaemon(t *testing.T) {
	w := newPoolWrites(t)
	w.away()
	if st, res := w.adminAPI("POST", "/api/pools/"+w.id+"/delete", nil); st != 200 || res["pending_members"] != float64(1) {
		t.Fatalf("delete: %d %v", st, res)
	}
	// Only a deleted shared directory is in the bin; restore it from there.
	st, res := w.bin("POST", "/admin/bin/restore", map[string]any{"id": w.id})
	if st != 200 || res["state"] != "live" || res["name"] != "raw" || res["pending_members"] != float64(0) {
		t.Fatalf("restore: %d %v", st, res)
	}
	if got := w.where(w.members); got != "live live" {
		t.Fatalf("members after the restore: %s", got)
	}
	// Member 2 was never binned: its delete step is closed without running.
	var cancelled int
	for _, op := range w.journal() {
		for _, s := range op.Steps {
			if s.Action == pool.ActDirDelete && s.Result == pool.ResultCancelled {
				cancelled++
			}
		}
	}
	if cancelled != 1 || w.svc.Pools.journal.HasPending(w.id) {
		t.Fatalf("journal after the restore: %s", w.journalKinds())
	}
	// It is served again; the part on the store that is away is listed and not readable, as for
	// any store that is away.
	if d := w.listed("raw"); d == nil || d["state"] != "degraded" {
		t.Fatalf("dir list after the restore: %v", d)
	}
	w.content("shoot-a/IMG_1.CR3", "one:shoot-a/IMG_1.CR3")
	if st, res, _ := w.call("GET", w.userBase+w.base+"/files/shoot-b/x.bin", nil); st != 503 {
		t.Fatalf("a file on the store that is away: %d %v", st, res)
	}
	// The store returns: nothing is deleted after all.
	w.back()
	w.svc.Pools.reconcile("test")
	w.content("shoot-b/x.bin", "two:shoot-b/x.bin")
	if got := w.where(w.members); got != "live live" || len(w.binRows()) != 0 {
		t.Fatalf("after the store returned: %s, bin %v", got, w.binRows())
	}
	if st, res, _ := w.upload(w.userBase, "after/restore.txt", "x", nil); st != 201 {
		t.Fatalf("upload after the restore: %d %v", st, res)
	}
	// A live shared directory cannot be restored or purged.
	if st, res := w.adminAPI("POST", "/api/pools/"+w.id+"/restore", nil); st != 409 || res["error"] != "conflict" {
		t.Fatalf("restore of a live shared directory: %d %v", st, res)
	}
	if st, res := w.adminAPI("POST", "/api/pools/"+w.id+"/purge", map[string]any{"confirm": true}); st != 409 || res["error"] != "conflict" {
		t.Fatalf("purge of a live shared directory: %d %v", st, res)
	}
}

func TestPoolRestoreWithAMemberAwayAndANameThatIsTaken(t *testing.T) {
	w := newPoolWrites(t)
	if st, res := w.adminAPI("POST", "/api/pools/"+w.id+"/delete", nil); st != 200 || res["pending_members"] != float64(0) {
		t.Fatalf("delete: %d %v", st, res)
	}
	if got := w.where(w.members); got != "bin bin" {
		t.Fatalf("members: %s", got)
	}
	// The name is taken by a plain directory meanwhile: like the core's restore of a directory,
	// the restore never takes a name that is in use.
	if st, res := w.adminJSON("POST", "/api/dirs", map[string]any{"name": "raw", "replicas": 1}); st != 200 {
		t.Fatalf("create a plain directory with the freed name: %d %v", st, res)
	}
	st, res := w.adminAPI("POST", "/api/pools/"+w.id+"/restore", nil)
	fallback := pool.FallbackName("raw", w.id)
	if st != 409 || res["error"] != "conflict" || res["suggested_name"] != fallback {
		t.Fatalf("restore under a name that is taken: %d %v", st, res)
	}
	if w.poolState(w.id) != "deleted" || w.where(w.members) != "bin bin" {
		t.Fatal("a refused restore must change nothing")
	}
	// Under another name, with the store of member 2 away: member 1 comes back, member 2 stays
	// pending, and the shared directory is served degraded and read-only.
	w.away()
	st, res = w.adminAPI("POST", "/api/pools/"+w.id+"/restore", map[string]any{"name": fallback})
	if st != 200 || res["name"] != fallback || res["old_name"] != "raw" || res["state"] != "live" || res["pending_members"] != float64(1) {
		t.Fatalf("restore under another name with a member away: %d %v", st, res)
	}
	if got := w.where(w.members); got != "live bin" {
		t.Fatalf("members: %s", got)
	}
	d := w.listed(fallback)
	if d == nil || d["id"] != w.id || d["state"] != "degraded" || d["members"] != float64(2) {
		t.Fatalf("dir list: %v", d)
	}
	w.content("shoot-a/IMG_1.CR3", "one:shoot-a/IMG_1.CR3")
	if got := w.browse("shoot-a"); got != "file:IMG_1.CR3" {
		t.Fatalf("degraded listing: %s", got)
	}
	st, up, hdr := w.upload(w.userBase, "while/restoring.txt", "x", nil)
	if st != 503 || up["error"] != "replica_unavailable" || hdr.Get("Retry-After") != "30" {
		t.Fatalf("a write while a member is still in the bin: %d %v", st, up)
	}
	if st, detail := w.adminAPI("GET", "/api/pools/"+w.id, nil); st != 200 || detail["health"] != "degraded" ||
		asObjects(detail["layout"])[1]["health"] != "pending_restore" {
		t.Fatalf("detail while restoring: %d %v", st, detail)
	}
	// The bin must not be emptied under a shared directory that is being restored.
	if st, res := w.bin("POST", "/admin/bin/empty", map[string]any{"confirm": true}); st != 409 || res["error"] != "conflict" {
		t.Fatalf("empty while restoring: %d %v", st, res)
	}
	// The store returns: the member is restored and renamed, and the shared directory is whole.
	w.back()
	w.svc.Pools.reconcile("test")
	if got := w.where(w.members); got != "live live" || w.svc.Pools.journal.HasPending(w.id) {
		t.Fatalf("after the store returned: %s (%s)", got, w.journalKinds())
	}
	want1, _ := pool.MemberDirName(w.id, 1, fallback)
	want2, _ := pool.MemberDirName(w.id, 2, fallback)
	if got := w.memberNames(w.members); got != want1+" "+want2 {
		t.Fatalf("member names after the restore: %s", got)
	}
	if got := w.browse("shoot-a"); got != "file:IMG_1.CR3 file:IMG_2.CR3" {
		t.Fatalf("listing: %s", got)
	}
	if st, res, _ := w.upload(w.userBase, "after/restore.txt", "x", nil); st != 201 {
		t.Fatalf("upload after the restore finished: %d %v", st, res)
	}
}

// ---- permanent delete ----

func TestPoolPermanentDelete(t *testing.T) {
	w := newPoolWrites(t)
	purge := "/api/pools/" + w.id + "/purge"
	if st, res := w.adminAPI("POST", "/api/pools/"+w.id+"/delete", nil); st != 200 {
		t.Fatalf("delete: %d %v", st, res)
	}
	if st, res := w.adminAPI("POST", purge, nil); st != 400 || res["error"] != "confirmation_required" {
		t.Fatalf("purge without confirmation: %d %v", st, res)
	}
	st, res := w.adminAPI("POST", purge, map[string]any{"confirm": true})
	if st != 200 || res["removed"] != true || res["state"] != "purged" || res["pending_members"] != float64(0) || res["name"] != "raw" {
		t.Fatalf("purge: %d %v", st, res)
	}
	if got := w.where(w.members); got != "purged purged" || w.poolState(w.id) != "<gone>" {
		t.Fatalf("after the purge: %s, registry %s", got, w.poolState(w.id))
	}
	if st, list := w.adminAPI("GET", "/api/pools", nil); st != 200 || len(asObjects(list["pools"])) != 0 {
		t.Fatalf("pool list after the purge: %d %v", st, list)
	}
	if got := w.binRows(); len(got) != 0 {
		t.Fatalf("bin after the purge: %v", got)
	}
	if st, res := w.adminAPI("POST", purge, map[string]any{"confirm": true}); st != 404 {
		t.Fatalf("second purge: %d %v", st, res)
	}
	// The purged members stay hidden in the admin's status.
	_, status := w.adminJSON("GET", "/api/status", nil)
	core := status["core"].(map[string]any)
	if len(asObjects(core["purged_dirs"])) != 0 || len(asObjects(core["pool_members"])) != 2 {
		t.Fatalf("status after the purge: purged %v, members %v", core["purged_dirs"], core["pool_members"])
	}

	// With a member whose store cannot take the purge: the step stays pending and the registry
	// entry stays until it has run.
	id2, _ := w.createPool("second")
	members2 := w.members2(id2)
	if st, res := w.adminAPI("POST", "/api/pools/"+id2+"/delete", nil); st != 200 {
		t.Fatalf("delete: %d %v", st, res)
	}
	real := w.svc.Pools.ops
	reg2, _ := w.svc.Pools.Store().Snapshot()
	w.svc.Pools.ops = &failingPurgeOps{MemberOps: real, refuse: reg2.Pool(id2).Members[1].TrashID}
	st, res = w.bin("POST", "/admin/bin/purge", map[string]any{"id": id2, "confirm": true})
	if st != 200 || res["removed"] == true || res["state"] != "purging" || res["pending_members"] != float64(1) {
		t.Fatalf("purge with one member refusing: %d %v", st, res)
	}
	if got := w.where(members2); got != "purged bin" || w.poolState(id2) != "purging" {
		t.Fatalf("while a purge is pending: %s %s", got, w.poolState(id2))
	}
	if st, list := w.adminAPI("GET", "/api/pools", nil); st != 200 || asObjects(list["pools"])[0]["state"] != "purging" {
		t.Fatalf("pool list while purging: %v", list)
	}
	if st, res := w.adminAPI("POST", "/api/pools/"+id2+"/restore", nil); st != 409 {
		t.Fatalf("restore while purging: %d %v", st, res)
	}
	w.svc.Pools.ops = real
	w.svc.Pools.reconcile("test")
	if got := w.where(members2); got != "purged purged" || w.poolState(id2) != "<gone>" || w.svc.Pools.journal.HasPending(id2) {
		t.Fatalf("after the store took the purge: %s %s (%s)", got, w.poolState(id2), w.journalKinds())
	}

	// Emptying the bin deletes a deleted shared directory permanently, through the registry.
	id3, _ := w.createPool("third")
	if st, res := w.adminAPI("POST", "/api/pools/"+id3+"/delete", nil); st != 200 {
		t.Fatalf("delete: %d %v", st, res)
	}
	st, res = w.bin("POST", "/admin/bin/empty", map[string]any{"confirm": true})
	if st != 200 || res["shared_directories_purged"] != float64(1) || w.poolState(id3) != "<gone>" {
		t.Fatalf("empty: %d %v, registry %s", st, res, w.poolState(id3))
	}
}

// failingPurgeOps refuses the purge of one bin item, like a store that cannot take it now.
type failingPurgeOps struct {
	pool.MemberOps
	refuse string
}

func (f *failingPurgeOps) PurgeTrash(ctx context.Context, trashID string) error {
	if trashID == f.refuse {
		return fmt.Errorf("%w: injected: the store is away", pool.ErrUnavailable)
	}
	return f.MemberOps.PurgeTrash(ctx, trashID)
}

// ---- add a disk ----

func TestPoolAddDisk(t *testing.T) {
	w := newPoolWrites(t)
	storeC := filepath.Join(w.root, "store-c")
	if err := os.MkdirAll(storeC, 0o700); err != nil {
		t.Fatal(err)
	}
	idC := w.register(storeC)
	members := "/api/pools/" + w.id + "/members"
	for name, tc := range map[string]struct {
		body any
		st   int
		code string
	}{
		"no store":           {map[string]any{}, 400, "invalid_argument"},
		"malformed store":    {map[string]any{"store": "nope"}, 400, "invalid_argument"},
		"unregistered store": {map[string]any{"store": strings.Repeat("ab", 16)}, 404, "not_found"},
		"store has a member": {map[string]any{"store": w.idA}, 400, "invalid_argument"},
	} {
		if st, res := w.adminAPI("POST", members, tc.body); st != tc.st || res["error"] != tc.code {
			t.Fatalf("%s: %d %v, want %d %s", name, st, res, tc.st, tc.code)
		}
	}
	if got := len(w.members2(w.id)); got != 2 {
		t.Fatalf("refusals must add nothing: %d members", got)
	}

	st, res := w.adminAPI("POST", members, map[string]any{"store": idC})
	if st != 200 || res["members"] != float64(3) || res["member"].(map[string]any)["seq"] != float64(3) || res["member"].(map[string]any)["store"] != idC ||
		!strings.Contains(warningCodes(res), "stores_share_filesystem") {
		t.Fatalf("add a disk: %d %v", st, res)
	}
	all := w.members2(w.id)
	if len(all) != 3 || all[2].Seq != 3 {
		t.Fatalf("registry after the add: %+v", all)
	}
	// The new member is an R=1 directory on the new store, with the reserved name.
	want, _ := pool.MemberDirName(w.id, 3, "raw")
	cat := catalogFromStatus(w.cli("status"))
	if d, ok := cat.Dir(all[2].DirID); !ok || d.Name != want || len(d.Stores) != 1 || d.Stores[0] != idC {
		t.Fatalf("the new member directory: %+v", d)
	}
	// No data moved; every surface shows three members and the same files.
	if d := w.listed("raw"); d["members"] != float64(3) || d["state"] != "ok" {
		t.Fatalf("dir list: %v", d)
	}
	if got := w.browse(""); got != "folder:empty folder:shoot-a folder:shoot-b file:root.txt" {
		t.Fatalf("listing after the add: %s", got)
	}
	if files := asObjects(w.cli("list", all[2].DirID)["files"]); len(files) != 0 {
		t.Fatalf("the new member must be empty: %v", files)
	}
	// It takes new files: with the most room it gets the next new folder.
	w.caps.mu.Lock()
	w.caps.avail[all[2].DirID] = 900 * testGiB
	w.caps.mu.Unlock()
	if st, res, _ := w.upload(w.userBase, "shoot-c/IMG_1.CR3", "three", nil); st != 201 {
		t.Fatalf("upload after the add: %d %v", st, res)
	}
	if files := asObjects(w.cli("list", all[2].DirID)["files"]); len(files) != 1 || files[0]["path"] != "shoot-c/IMG_1.CR3" {
		t.Fatalf("the new member must take the new folder: %v", files)
	}
	// The same store cannot be added twice; a deleted shared directory does not grow.
	if st, res := w.adminAPI("POST", members, map[string]any{"store": idC}); st != 400 {
		t.Fatalf("the same store twice: %d %v", st, res)
	}
	// The detail shows every member with its store and what it holds.
	st, detail := w.adminAPI("GET", "/api/pools/"+w.id, nil)
	layout := asObjects(detail["layout"])
	if st != 200 || len(layout) != 3 || layout[2]["store"] != idC || layout[2]["file_count"] != float64(1) || layout[2]["size_bytes"] != float64(5) ||
		layout[2]["health"] != "ok" || layout[2]["where"] != "live" || layout[2]["store_online"] != true || layout[0]["store"] != w.idA {
		t.Fatalf("detail: %d %v", st, detail)
	}
}

// ---- the bin of a live shared directory ----

func TestPoolBinGroupingAndTheRestoreConflictCheck(t *testing.T) {
	w := newPoolWrites(t)
	before1, before2 := w.tree(1), w.tree(2)

	// One file: one item, shown as an item of the shared directory.
	if st, res, _ := w.call("DELETE", w.userBase+w.base+"/files/root.txt", nil); st != 200 {
		t.Fatalf("delete of a file: %d %v", st, res)
	}
	row := w.binRow(func(it map[string]any) bool { return it["path"] == "root.txt" })
	if row == nil || row["dir"] != w.id || row["dir_name"] != "raw" || row["mode"] != "shared" || row["kind"] != "file" || row["member"] != float64(1) {
		t.Fatalf("bin row of a file: %v", row)
	}
	fileItem := row["id"].(string)

	// Something else took the path meanwhile, on the other member. The core alone would restore
	// the item into its own member, and the path would be live twice. The check across all
	// members answers `conflict`.
	w.seed(w.members[1].DirID, "root.txt", "another root.txt")
	if st, res := w.bin("POST", "/admin/bin/restore", map[string]any{"id": fileItem}); st != 409 || res["error"] != "conflict" {
		t.Fatalf("restore over a file on another member: %d %v", st, res)
	}
	w.wantOn("root.txt", 2)
	w.cli("delete", w.members[1].DirID, "root.txt")
	// A folder at the path, or a file above it, is in the way just the same.
	w.seed(w.members[1].DirID, "root.txt/inside.bin", "x")
	if st, res := w.bin("POST", "/admin/bin/restore", map[string]any{"id": fileItem}); st != 409 || res["error"] != "conflict" {
		t.Fatalf("restore over a folder on another member: %d %v", st, res)
	}
	w.cli("folder-delete", w.members[1].DirID, "root.txt")
	for _, it := range asObjects(w.cli("trash-list")["items"]) {
		if it["id"] != fileItem {
			w.cli("trash-purge", it["id"].(string))
		}
	}
	// With the disk that holds the item away nothing can be restored.
	if err := os.Rename(w.storeA, w.storeA+".away"); err != nil {
		t.Fatal(err)
	}
	if st, res := w.bin("POST", "/admin/bin/restore", map[string]any{"id": fileItem}); st != 503 {
		t.Fatalf("restore with the holder away: %d %v", st, res)
	}
	if err := os.Rename(w.storeA+".away", w.storeA); err != nil {
		t.Fatal(err)
	}
	st, res := w.bin("POST", "/admin/bin/restore", map[string]any{"id": fileItem})
	if st != 200 || res["dir"] != w.id || res["group"] != false || len(res["restored"].([]any)) != 1 {
		t.Fatalf("restore of the file: %d %v", st, res)
	}
	w.wantOn("root.txt", 1)
	w.content("root.txt", "one:root.txt")

	// A folder on both members: two items in the core, one row in the bin.
	st, del, _ := w.call("DELETE", w.userBase+w.base+"/folders", map[string]any{"path": "shoot-a"})
	if st != 200 || len(del["trash_ids"].([]any)) != 2 {
		t.Fatalf("folder delete: %d %v", st, del)
	}
	if got := w.binRows(); len(got) != 1 || got[0] != "folder:raw:shoot-a:group 2" {
		t.Fatalf("bin rows after a folder delete: %v", got)
	}
	group := w.binRow(func(it map[string]any) bool { return it["group"] == true })
	gid := group["id"].(string)
	if group["dir"] != w.id || group["files"] != float64(2) || group["operation"] != "folder_delete" || group["pending_members"] != float64(0) ||
		fmt.Sprint(group["members"]) != "[1 2]" || len(group["trash_ids"].([]any)) != 2 {
		t.Fatalf("group row: %v", group)
	}
	raw, _ := json.Marshal(group)
	for _, m := range w.members {
		if strings.Contains(string(raw), m.DirID) {
			t.Fatalf("the bin row names a member directory: %s", raw)
		}
	}
	// Browsing the row shows what will come back: the union of both items.
	st, br := w.bin("GET", "/admin/bin/"+gid+"/browse", nil)
	var names []string
	for _, e := range asObjects(br["entries"]) {
		names = append(names, e["name"].(string))
	}
	if st != 200 || strings.Join(names, ",") != "IMG_1.CR3,IMG_2.CR3" || br["dir"] != w.id || br["members"] != float64(2) {
		t.Fatalf("browse of the group: %d %v", st, br)
	}
	// The link does not depend on the journal: without its history the row is still one row.
	w.admin.CloseNow()
	w.svc.Close()
	if err := os.Remove(pool.JournalPath(w.svcDir)); err != nil {
		t.Fatal(err)
	}
	w.restart()
	if got := w.binRows(); len(got) != 1 || got[0] != "folder:raw:shoot-a:group 2" {
		t.Fatalf("bin rows without the journal: %v", got)
	}
	// A new folder of that name is in the way of the whole row; nothing is restored.
	w.seed(w.members[1].DirID, "shoot-a/later.jpg", "later")
	if st, res := w.bin("POST", "/admin/bin/restore", map[string]any{"id": gid}); st != 409 || res["error"] != "conflict" {
		t.Fatalf("restore of the group over a new folder: %d %v", st, res)
	}
	if w.binItems() != 2 {
		t.Fatalf("a refused restore must leave both items in the bin: %d", w.binItems())
	}
	w.cli("folder-delete", w.members[1].DirID, "shoot-a")
	for _, it := range asObjects(w.cli("trash-list")["items"]) {
		if it["path"] == "shoot-a" && it["dir"] == w.members[1].DirID && intField(it, "size") == 5 {
			w.cli("trash-purge", it["id"].(string))
		}
	}
	// Restoring one item of a group restores the group: they belong together.
	one := group["trash_ids"].([]any)[0].(string)
	st, res = w.bin("POST", "/admin/bin/restore", map[string]any{"id": one})
	if st != 200 || res["group"] != true || len(res["restored"].([]any)) != 2 {
		t.Fatalf("restore of the group: %d %v", st, res)
	}
	if w.tree(1) != before1 || w.tree(2) != before2 {
		t.Fatalf("after the restore:\n 1: %s\n    %s\n 2: %s\n    %s", w.tree(1), before1, w.tree(2), before2)
	}
	if got := w.binRows(); len(got) != 0 || len(w.svc.Pools.bin.Groups()) != 0 {
		t.Fatalf("bin after the restore: %v, groups %v", got, w.svc.Pools.bin.Groups())
	}

	// Purging a row removes all of its items.
	if st, res, _ := w.call("DELETE", w.userBase+w.base+"/folders", map[string]any{"path": "shoot-a"}); st != 200 {
		t.Fatalf("folder delete: %d %v", st, res)
	}
	gid = w.binRow(func(it map[string]any) bool { return it["group"] == true })["id"].(string)
	if st, res := w.bin("POST", "/admin/bin/purge", map[string]any{"id": gid}); st != 400 || res["error"] != "confirmation_required" {
		t.Fatalf("purge without confirmation: %d %v", st, res)
	}
	st, res = w.bin("POST", "/admin/bin/purge", map[string]any{"id": gid, "confirm": true})
	if st != 200 || len(res["purged"].([]any)) != 2 || w.binItems() != 0 || len(w.svc.Pools.bin.Groups()) != 0 {
		t.Fatalf("purge of the group: %d %v, items left %d", st, res, w.binItems())
	}
	// A plain directory keeps its bin exactly as before, next to the shared directory.
	docs := w.cli("mkdir", "docs", "1")["id"].(string)
	w.seed(docs, "a.txt", "plain")
	w.cli("delete", docs, "a.txt")
	row = w.binRow(func(it map[string]any) bool { return it["path"] == "a.txt" })
	if row == nil || row["dir"] != docs || row["dir_name"] != "docs" || row["mode"] != nil {
		t.Fatalf("bin row of a plain directory: %v", row)
	}
	if st, res := w.bin("POST", "/admin/bin/restore", map[string]any{"id": row["id"]}); st != 200 || res["path"] != "a.txt" {
		t.Fatalf("restore in a plain directory: %d %v", st, res)
	}
	// A plain directory in the bin does not come back under the name of a shared directory:
	// both kinds share one namespace.
	old := w.cli("mkdir", "old", "1")["id"].(string)
	binned := w.cli("dir-delete", old)["trash_id"].(string)
	if _, created := w.createPool("old"); created["name"] != "old" {
		t.Fatalf("create a shared directory with the freed name: %v", created)
	}
	if st, res := w.bin("POST", "/admin/bin/restore", map[string]any{"id": binned}); st != 409 || res["error"] != "conflict" {
		t.Fatalf("restore of a plain directory under the name of a shared one: %d %v", st, res)
	}
	// A directory with the reserved name that no shared directory claims is shown as what it
	// is, so that the admin can purge it.
	name, _ := pool.MemberDirName(strings.Repeat("ab", 16), 1, "leftover")
	left := w.cli("mkdir", name, "1", w.idA)["id"].(string)
	w.cli("dir-delete", left)
	row = w.binRow(func(it map[string]any) bool { return it["dir"] == left })
	if row == nil || row["pool_member_unregistered"] != true || row["kind"] != "dir" {
		t.Fatalf("bin row of an unregistered member: %v (%v)", row, w.binRows())
	}
	if st, res := w.bin("POST", "/admin/bin/purge", map[string]any{"id": row["id"], "confirm": true}); st != 200 {
		t.Fatalf("purge of an unregistered member: %d %v", st, res)
	}
}

func TestPoolBinRestoreBringsBackTheHiddenPartOfAFolderDelete(t *testing.T) {
	w := newPoolWrites(t)
	before1, before2 := w.tree(1), w.tree(2)
	w.away()
	st, del, _ := w.call("DELETE", w.userBase+w.base+"/folders", map[string]any{"path": "shoot-a"})
	if st != 200 || del["pending_members"] != float64(1) {
		t.Fatalf("folder delete with a member away: %d %v", st, del)
	}
	group := w.binRow(func(it map[string]any) bool { return it["group"] == true })
	if group == nil || group["items"] != float64(1) || group["pending_members"] != float64(1) {
		t.Fatalf("group row with a member owed: %v (%v)", group, w.binRows())
	}
	st, res := w.bin("POST", "/admin/bin/restore", map[string]any{"id": group["id"]})
	if st != 200 || len(res["restored"].([]any)) != 1 {
		t.Fatalf("restore: %d %v", st, res)
	}
	// The part on the disk that is away was never removed; its delete is cancelled.
	if w.svc.Pools.journal.HasPending(w.id) {
		t.Fatalf("the pending delete must be cancelled: %s", w.journalKinds())
	}
	w.back()
	w.svc.Pools.reconcile("test")
	if w.tree(1) != before1 || w.tree(2) != before2 {
		t.Fatalf("after the store returned:\n 1: %s\n 2: %s", w.tree(1), w.tree(2))
	}
	if got := w.browse("shoot-a"); got != "file:IMG_1.CR3 file:IMG_2.CR3" {
		t.Fatalf("listing: %s", got)
	}
}

// ---- capacity ----

func approxEqual(got, want int64) bool {
	diff := got - want
	if diff < 0 {
		diff = -diff
	}
	tol := want / 100
	if tol < 1024 {
		tol = 1024
	}
	return diff <= tol
}

func TestPoolCapacityNumbersOnBothAPIs(t *testing.T) {
	w := newPoolWrites(t)
	// What the core says about each member directory by itself.
	member := func(i int) map[string]any {
		res, herr := QueryCapacity(w.svc, w.members[i].DirID, 16<<20)
		if herr != nil {
			t.Fatalf("capacity of member %d: %v", i+1, herr)
		}
		return res
	}
	m1, m2 := member(0), member(1)
	num := func(m map[string]any, k string) int64 { return intField(m, k) }
	w.setAvail(50*testGiB, 80*testGiB)
	reserve := pool.DefaultReserveBytes
	wantTotalFiles := num(m1, "total_files") + num(m2, "total_files")
	maxSingleTotalFiles := num(m1, "total_files")
	if n2 := num(m2, "total_files"); n2 > maxSingleTotalFiles {
		maxSingleTotalFiles = n2
	}
	for surface, url := range w.surfaces() {
		st, c, _ := w.call("GET", url+w.base+"/capacity", nil)
		if st != 200 {
			t.Fatalf("%s capacity: %d %v", surface, st, c)
		}
		// The sum of the members' available bytes minus the reserve of each; the largest single
		// file is what the roomiest member takes, and never more than the core lets one upload
		// into that member take.
		largest := num(m2, "available_bytes")
		if room := 80*testGiB - reserve; room < largest {
			largest = room
		}
		want := map[string]int64{
			"available_bytes":    (50*testGiB - reserve) + (80*testGiB - reserve),
			"largest_file_bytes": largest,
			"total_bytes":        num(m1, "total_bytes") + num(m2, "total_bytes"),
			"members":            2,
			"members_available":  2,
			"reserve_bytes":      reserve,
		}
		for k, v := range want {
			if num(c, k) != v {
				t.Fatalf("%s capacity %s = %d, want %d (%v)", surface, k, num(c, k), v, c)
			}
		}
		// On dynamic-inode filesystems (such as macOS APFS), statfs.f_files fluctuates with live
		// free space, so verify exact counter ordering and that both members were summed.
		tf, ff, af := num(c, "total_files"), num(c, "free_files"), num(c, "available_files")
		if tf <= maxSingleTotalFiles || !approxEqual(tf, wantTotalFiles) {
			t.Fatalf("%s capacity total_files = %d, want sum near %d (single max %d) (%v)", surface, tf, wantTotalFiles, maxSingleTotalFiles, c)
		}
		if !(tf >= ff && ff >= af && af > 0) {
			t.Fatalf("%s capacity file counters out of order: total=%d free=%d avail=%d (%v)", surface, tf, ff, af, c)
		}
		if c["mode"] != "shared" || num(c, "free_bytes") <= 0 || num(c, "free_bytes") > num(c, "total_bytes") || largest <= 0 {
			t.Fatalf("%s capacity: %v", surface, c)
		}
		if st, res, _ := w.call("GET", url+w.base+"/capacity?x=1", nil); st != 400 {
			t.Fatalf("%s capacity with a query: %d %v", surface, st, res)
		}
	}
	// A member with less than the reserve left adds nothing.
	w.setAvail(reserve/2, 80*testGiB)
	if _, c, _ := w.call("GET", w.userBase+w.base+"/capacity", nil); num(c, "available_bytes") != 80*testGiB-reserve || num(c, "members_available") != 2 {
		t.Fatalf("capacity with a full member: %v", c)
	}
	// A store that is away adds nothing: only the other member counts.
	w.setAvail(50*testGiB, 80*testGiB)
	w.away()
	st, c, _ := w.call("GET", w.userBase+w.base+"/capacity", nil)
	if st != 200 || num(c, "available_bytes") != 50*testGiB-reserve || num(c, "members") != 2 || num(c, "members_available") != 1 ||
		num(c, "total_bytes") != num(m1, "total_bytes") || !approxEqual(num(c, "total_files"), num(m1, "total_files")) {
		t.Fatalf("capacity with a store away: %d %v", st, c)
	}
	// No store at all: there is nothing to report.
	if err := os.Rename(w.storeA, w.storeA+".away"); err != nil {
		t.Fatal(err)
	}
	st, c, hdr := w.call("GET", w.userBase+w.base+"/capacity", nil)
	if st != 503 || c["error"] != "capacity_unavailable" || hdr.Get("Retry-After") != "30" {
		t.Fatalf("capacity with every store away: %d %v", st, c)
	}
}

func TestPoolCapacityExactCountersOnBothAPIs(t *testing.T) {
	w := newPoolWrites(t)
	num := func(m map[string]any, k string) int64 { return intField(m, k) }
	w.setAvail(50*testGiB, 80*testGiB)
	w.svc.Pools.queryCapacity = func(dirID string, writeScratch int64) (map[string]any, *HTTPError) {
		switch dirID {
		case w.members[0].DirID:
			return map[string]any{
				"total_bytes": int64(100 * testGiB), "free_bytes": int64(60 * testGiB), "available_bytes": int64(48 << 20),
				"total_files": int64(123456), "free_files": int64(100000), "available_files": int64(99990),
			}, nil
		case w.members[1].DirID:
			return map[string]any{
				"total_bytes": int64(200 * testGiB), "free_bytes": int64(90 * testGiB), "available_bytes": int64(64 << 20),
				"total_files": int64(654321), "free_files": int64(500000), "available_files": int64(499990),
			}, nil
		default:
			t.Fatalf("unexpected member dirID %q", dirID)
			return nil, nil
		}
	}
	reserve := pool.DefaultReserveBytes
	want := map[string]int64{
		"total_bytes":        300 * testGiB,
		"free_bytes":         150 * testGiB,
		"available_bytes":    (50*testGiB - reserve) + (80*testGiB - reserve),
		"largest_file_bytes": 64 << 20,
		"total_files":        123456 + 654321,
		"free_files":         100000 + 500000,
		"available_files":    99990 + 499990,
		"members":            2,
		"members_available":  2,
		"reserve_bytes":      reserve,
	}
	for surface, url := range w.surfaces() {
		st, c, _ := w.call("GET", url+w.base+"/capacity", nil)
		if st != 200 {
			t.Fatalf("%s capacity: %d %v", surface, st, c)
		}
		for k, v := range want {
			if num(c, k) != v {
				t.Fatalf("%s capacity %s = %d, want %d (%v)", surface, k, num(c, k), v, c)
			}
		}
	}
}

// ---- access rules ----

func TestPoolACLByPoolIDThroughTheLifecycle(t *testing.T) {
	w := newPoolWrites(t)
	docs := w.cli("mkdir", "docs", "2")["id"].(string)
	w.seed(docs, "a.txt", "plain")
	// The list the ACL editor offers: the shared directory once, by its id; never a member.
	_, status := w.adminJSON("GET", "/api/status", nil)
	var ids []string
	for _, d := range asObjects(status["core"].(map[string]any)["dirs"]) {
		ids = append(ids, d["id"].(string))
	}
	sort.Strings(ids)
	want := []string{docs, w.id}
	sort.Strings(want)
	if strings.Join(ids, " ") != strings.Join(want, " ") {
		t.Fatalf("directories offered for an access rule: %v, want %v", ids, want)
	}

	// A rule naming the shared directory's id opens it, and nothing else.
	rule := func(dir, access string) map[string]any {
		return map[string]any{"client": "127.0.0.1", "dir": dir, "access": access}
	}
	share := w.share(map[string]any{"acl": []any{rule(w.id, "rw")}})
	get := func(path string) int { st, _ := w.dav("GET", share+path, nil, ""); return st }
	if get("/raw/root.txt") != 200 || get("/docs/a.txt") != 403 {
		t.Fatalf("pool rule: pool %d, plain %d", get("/raw/root.txt"), get("/docs/a.txt"))
	}
	if st, _ := w.dav("PUT", share+"/raw/acl/new.txt", nil, "x"); st != 409 && st != 201 {
		t.Fatalf("PUT with a pool rule: %d", st)
	}
	if st, _ := w.dav("MKCOL", share+"/raw/acl/", nil, ""); st != 201 && st != 405 {
		t.Fatalf("MKCOL with a pool rule: %d", st)
	}
	if st, _ := w.dav("PUT", share+"/raw/acl/new.txt", nil, "x"); st != 201 && st != 204 {
		t.Fatalf("PUT with a pool rule: %d", st)
	}
	// The rule follows the shared directory through a rename: it names the id, not the name.
	if st, res := w.adminAPI("POST", "/api/pools/"+w.id+"/rename", map[string]any{"name": "photos"}); st != 200 {
		t.Fatalf("rename: %d %v", st, res)
	}
	if get("/photos/root.txt") != 200 || get("/raw/root.txt") == 200 {
		t.Fatalf("after the rename: new name %d, old name %d", get("/photos/root.txt"), get("/raw/root.txt"))
	}
	// A deleted shared directory is not served whatever the rules say, and is not offered.
	if st, res := w.adminAPI("POST", "/api/pools/"+w.id+"/delete", nil); st != 200 {
		t.Fatalf("delete: %d %v", st, res)
	}
	if st := get("/photos/root.txt"); st == 200 {
		t.Fatalf("a deleted shared directory with a matching rule: %d", st)
	}
	_, status = w.adminJSON("GET", "/api/status", nil)
	if dirs := asObjects(status["core"].(map[string]any)["dirs"]); len(dirs) != 1 || dirs[0]["id"] != docs {
		t.Fatalf("directories offered after the delete: %v", dirs)
	}
	// Restored, the same rule applies again.
	if st, res := w.adminAPI("POST", "/api/pools/"+w.id+"/restore", nil); st != 200 {
		t.Fatalf("restore: %d %v", st, res)
	}
	if get("/photos/root.txt") != 200 {
		t.Fatalf("after the restore: %d", get("/photos/root.txt"))
	}

	// A rule naming a member id grants nothing: member ids are never matched.
	if st, res := w.adminJSON("PUT", "/api/share", map[string]any{"enabled": true, "host": "127.0.0.1", "port": mustPort(t, share),
		"writable": true, "backend": "native", "acl": []any{rule(w.members[0].DirID, "rw"), rule(w.members[1].DirID, "rw")}}); st != 200 {
		t.Fatalf("set member rules: %d %v", st, res)
	}
	if st := get("/photos/root.txt"); st != 403 {
		t.Fatalf("a rule naming a member id must grant nothing: %d", st)
	}
	if st, _ := w.dav("PUT", share+"/photos/x.bin", nil, "x"); st != 403 {
		t.Fatalf("a write with member rules: %d", st)
	}
	// The user API has no access rules of its own; it takes the shared directory's id on every
	// route and never a member's.
	for _, m := range w.members {
		for _, route := range []string{"", "/browse", "/files", "/capacity"} {
			method := "GET"
			if route == "" {
				method = "DELETE"
			}
			if st, res, _ := w.call(method, w.userBase+"/v1/dirs/"+m.DirID+route, nil); st != 404 {
				t.Fatalf("user API %s %s by a member id: %d %v", method, route, st, res)
			}
		}
	}
	if st, res, _ := w.call("GET", w.userBase+w.base+"/browse", nil); st != 200 {
		t.Fatalf("user API by the shared directory's id: %d %v", st, res)
	}
}

func mustPort(t *testing.T, base string) int {
	t.Helper()
	var port int
	if _, err := fmt.Sscanf(base[strings.LastIndex(base, ":")+1:], "%d", &port); err != nil {
		t.Fatal(err)
	}
	return port
}

// ---- recovery ----

func TestPoolIsServedAgainAfterStateIsLostRebuiltAndPromoted(t *testing.T) {
	w := newPoolWrites(t)
	// A second shared directory that is in the bin: its pending state must survive too.
	binnedID, _ := w.createPool("old")
	binnedMembers := w.members2(binnedID)
	if st, res := w.adminAPI("POST", "/api/pools/"+binnedID+"/delete", nil); st != 200 {
		t.Fatalf("delete: %d %v", st, res)
	}

	// STATE is lost. The registry lives in the service directory and is untouched.
	w.admin.CloseNow()
	w.svc.Close()
	if err := os.RemoveAll(w.state); err != nil {
		t.Fatal(err)
	}
	w.restart()
	if got := w.poolState(w.id) + " " + w.poolState(binnedID); got != "live deleted" {
		t.Fatalf("registry after the loss of STATE: %s", got)
	}
	// Nothing can be served, and nothing is decided on the empty catalog: no member is taken
	// for gone.
	if st, res, _ := w.call("GET", w.userBase+w.base+"/browse", nil); st == 200 {
		t.Fatalf("browse without a catalog: %d %v", st, res)
	}
	journalBefore := w.journalKinds()
	w.svc.Pools.reconcile("test")
	if len(w.members2(w.id)) != 2 || w.journalKinds() != journalBefore {
		t.Fatalf("nothing may be decided without a catalog: %d members, journal %s", len(w.members2(w.id)), w.journalKinds())
	}

	// Rebuild from the stores and promote.
	cand := filepath.Join(w.root, "cand.db")
	w.cli("rebuild", cand, w.storeA, w.storeB)
	w.cli("promote", cand)
	w.restart()

	// The shared directory is served again, from both members, under its id.
	if d := w.listed("raw"); d == nil || d["id"] != w.id || d["state"] != "ok" || d["members"] != float64(2) {
		t.Fatalf("dir list after the promote: %v", d)
	}
	if got := w.browse("shoot-a"); got != "file:IMG_1.CR3 file:IMG_2.CR3" {
		t.Fatalf("listing after the promote: %s", got)
	}
	w.content("shoot-a/IMG_1.CR3", "one:shoot-a/IMG_1.CR3")
	w.content("shoot-b/x.bin", "two:shoot-b/x.bin")
	if st, res, _ := w.upload(w.userBase, "after/promote.txt", "x", nil); st != 201 {
		t.Fatalf("upload after the promote: %d %v", st, res)
	}
	// The deleted one is still deleted, still in the bin, and can still be restored.
	if got := w.where(binnedMembers); got != "bin bin" || w.poolState(binnedID) != "deleted" {
		t.Fatalf("the deleted shared directory after the promote: %s %s", got, w.poolState(binnedID))
	}
	if st, res := w.bin("POST", "/admin/bin/restore", map[string]any{"id": binnedID}); st != 200 || res["state"] != "live" {
		t.Fatalf("restore after the promote: %d %v", st, res)
	}
	if w.listed("old") == nil {
		t.Fatal("the restored shared directory must be listed")
	}
	if st, rep := w.adminAPI("GET", "/api/pools/check", nil); st != 200 || rep["ok"] != true {
		t.Fatalf("pool check after the recovery: %d %v", st, rep)
	}
}

func TestPoolRegistryIsRebuiltWhenTheServiceDirectoryIsLost(t *testing.T) {
	w := newPoolWrites(t)
	// raw: live, renamed once (the members carry the new name).
	if st, res := w.adminAPI("POST", "/api/pools/"+w.id+"/rename", map[string]any{"name": "photos"}); st != 200 {
		t.Fatalf("rename: %d %v", st, res)
	}
	// old: deleted, both members in the bin.
	oldID, _ := w.createPool("old")
	oldMembers := w.members2(oldID)
	w.seed(oldMembers[0].DirID, "kept.txt", "kept")
	if st, res := w.adminAPI("POST", "/api/pools/"+oldID+"/delete", nil); st != 200 {
		t.Fatalf("delete: %d %v", st, res)
	}
	// mixed and mixed2: one member in the bin and one live. Nobody can tell from the catalog
	// whether a delete or a restore was under way.
	mixedID, _ := w.createPool("mixed")
	mixedMembers := w.members2(mixedID)
	w.seed(mixedMembers[0].DirID, "one.txt", "one")
	w.seed(mixedMembers[1].DirID, "two.txt", "two")
	mixed2ID, _ := w.createPool("mixed2")
	mixed2Members := w.members2(mixed2ID)

	w.admin.CloseNow()
	w.svc.Close()
	w.cli("dir-delete", mixedMembers[1].DirID)
	w.cli("dir-delete", mixed2Members[0].DirID)
	// The service directory is lost: no registry, no journal, no bin groups.
	for _, f := range []string{pool.RegistryFileName, pool.JournalFileName, pool.BinGroupsFileName} {
		if err := os.Remove(filepath.Join(w.svcDir, f)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	w.restart()

	// pools.json is back, rebuilt from the member directories of the catalog.
	if _, err := os.Stat(pool.RegistryPath(w.svcDir)); err != nil {
		t.Fatalf("the registry file must have been written: %v", err)
	}
	got := fmt.Sprintf("%s %s %s %s", w.poolState(w.id), w.poolState(oldID), w.poolState(mixedID), w.poolState(mixed2ID))
	if got != "live deleted needs_review needs_review" {
		t.Fatalf("rebuilt states: %s", got)
	}
	reg, _ := w.svc.Pools.Store().Snapshot()
	p := reg.Pool(w.id)
	if p.Name != "photos" || len(p.Members) != 2 || p.NextSeq != 3 || p.Members[0].DirID != w.members[0].DirID || p.Members[1].DirID != w.members[1].DirID ||
		p.Settings != pool.DefaultSettings() {
		t.Fatalf("rebuilt entry of the live shared directory: %+v", p)
	}
	_, status := w.adminJSON("GET", "/api/status", nil)
	rebuilt, _ := status["service"].(map[string]any)["pool_registry"].(map[string]any)["rebuilt"].(map[string]any)
	if rebuilt == nil || rebuilt["pools"] != float64(4) || rebuilt["needs_review"] != float64(2) {
		t.Fatalf("status must say that the registry was rebuilt: %v", status["service"])
	}

	// The live one is served again, by the same id.
	if d := w.listed("photos"); d == nil || d["id"] != w.id || d["state"] != "ok" {
		t.Fatalf("dir list: %v", d)
	}
	w.content("shoot-a/IMG_1.CR3", "one:shoot-a/IMG_1.CR3")
	w.content("shoot-b/x.bin", "two:shoot-b/x.bin")
	// The deleted one is in the bin as one row and can be restored.
	if row := w.binRow(func(it map[string]any) bool { return it["id"] == oldID }); row == nil || row["members_in_bin"] != float64(2) {
		t.Fatalf("bin rows: %v", w.binRows())
	}

	// A shared directory under review is hidden from the user API and the share, and from the
	// bin; the admin API shows it with its two ways out.
	share := w.share(nil)
	for _, id := range []string{mixedID, mixed2ID} {
		if st, res, _ := w.call("GET", w.userBase+"/v1/dirs/"+id+"/browse", nil); st != 404 {
			t.Fatalf("user API on a shared directory under review: %d %v", st, res)
		}
	}
	if w.listed("mixed") != nil || w.listed("mixed2") != nil {
		t.Fatal("a shared directory under review must not be listed")
	}
	if st, body := w.dav("PROPFIND", share+"/", map[string]string{"Depth": "1"}, ""); st != 207 || strings.Contains(body, "mixed") {
		t.Fatalf("share root: %d\n%s", st, body)
	}
	if got := w.binRows(); len(got) != 1 {
		t.Fatalf("the bin shows the deleted shared directory only: %v", got)
	}
	st, list := w.adminAPI("GET", "/api/pools", nil)
	byName := map[string]map[string]any{}
	for _, e := range asObjects(list["pools"]) {
		byName[e["name"].(string)] = e
	}
	if st != 200 || len(byName) != 4 || byName["mixed"]["state"] != "needs_review" || fmt.Sprint(byName["mixed"]["actions"]) != "[restore delete]" ||
		byName["mixed"]["members_live"] != float64(1) || byName["mixed"]["members_in_bin"] != float64(1) ||
		fmt.Sprint(byName["old"]["actions"]) != "[restore purge]" || fmt.Sprint(byName["photos"]["actions"]) != "[rename delete add_member]" ||
		byName["photos"]["health"] != "ok" || byName["photos"]["served_name"] != "photos" {
		t.Fatalf("pool list: %d %v", st, list)
	}
	st, rep := w.adminAPI("GET", "/api/pools/check", nil)
	var kinds []string
	for _, f := range asObjects(rep["findings"]) {
		kinds = append(kinds, f["kind"].(string))
	}
	if st != 200 || strings.Join(kinds, ",") != "pool_needs_review,pool_needs_review" {
		t.Fatalf("pool check: %d %v", st, rep)
	}
	// The bin is not emptied under a shared directory that waits for a decision.
	if st, res := w.bin("POST", "/admin/bin/empty", map[string]any{"confirm": true}); st != 409 {
		t.Fatalf("empty with a shared directory under review: %d %v", st, res)
	}

	// "Restore all": the binned member comes back and the shared directory is served.
	st, res := w.adminAPI("POST", "/api/pools/"+mixedID+"/restore", nil)
	if st != 200 || res["state"] != "live" || res["pending_members"] != float64(0) {
		t.Fatalf("restore all: %d %v", st, res)
	}
	if got := w.where(mixedMembers); got != "live live" {
		t.Fatalf("members after restore all: %s", got)
	}
	if st, br, _ := w.call("GET", w.userBase+"/v1/dirs/"+mixedID+"/browse", nil); st != 200 || entrySummary(br) != "file:one.txt file:two.txt" {
		t.Fatalf("the restored shared directory: %d %v", st, br)
	}
	// "Delete all": the live member goes into the bin too; the shared directory is then an
	// ordinary deleted one.
	st, res = w.adminAPI("POST", "/api/pools/"+mixed2ID+"/delete", nil)
	if st != 200 || res["state"] != "deleted" || res["pending_members"] != float64(0) {
		t.Fatalf("delete all: %d %v", st, res)
	}
	if got := w.where(mixed2Members); got != "bin bin" {
		t.Fatalf("members after delete all: %s", got)
	}
	if got := w.binRows(); len(got) != 2 {
		t.Fatalf("bin rows after delete all: %v", got)
	}
	if st, rep := w.adminAPI("GET", "/api/pools/check", nil); st != 200 || rep["ok"] != true {
		t.Fatalf("pool check at the end: %d %v", st, rep)
	}
	// A new shared directory can be created next to the rebuilt ones.
	if id, _ := w.createPool("fresh"); id == "" {
		t.Fatal("create after a rebuild")
	}
}

func TestPoolStartReconcilesTheRegistryWithTheCatalog(t *testing.T) {
	w := newPoolWrites(t)
	oldID, _ := w.createPool("old")
	oldMembers := w.members2(oldID)
	if st, res := w.adminAPI("POST", "/api/pools/"+oldID+"/delete", nil); st != 200 {
		t.Fatalf("delete: %d %v", st, res)
	}
	reg, _ := w.svc.Pools.Store().Snapshot()
	trash := reg.Pool(oldID).Members[0].TrashID

	// While the daemon is down the bin state of two members is changed by hand: a member of the
	// live shared directory is deleted, and a member of the deleted one is restored.
	w.admin.CloseNow()
	w.svc.Close()
	w.cli("dir-delete", w.members[1].DirID)
	w.cli("trash-restore", trash)
	w.restart()

	// The registry is the truth: at start the daemon brings both back in line.
	if got := w.where(w.members) + " | " + w.where(oldMembers); got != "live live | bin bin" {
		t.Fatalf("members after the start: %s (%s)", got, w.journalKinds())
	}
	if got := w.journalKinds(); !strings.Contains(got, "pool_restore:done") || !strings.Contains(got, "pool_delete:done") {
		t.Fatalf("journal after the start: %s", got)
	}
	w.content("shoot-b/x.bin", "two:shoot-b/x.bin")
	if st, rep := w.adminAPI("GET", "/api/pools/check", nil); st != 200 || rep["ok"] != true {
		t.Fatalf("pool check: %d %v", st, rep)
	}
}

// ---- insights and the admin views ----

func TestPoolAdminViewsAndInsights(t *testing.T) {
	w := newPoolWrites(t)
	st, list := w.adminAPI("GET", "/api/pools", nil)
	pools := asObjects(list["pools"])
	if st != 200 || len(pools) != 1 || pools[0]["id"] != w.id || pools[0]["state"] != "live" || pools[0]["health"] != "ok" ||
		pools[0]["members"] != float64(2) || pools[0]["members_live"] != float64(2) || pools[0]["pending_operations"] != float64(0) ||
		pools[0]["mode"] != "shared" {
		t.Fatalf("pool list: %d %v", st, list)
	}
	st, detail := w.adminAPI("GET", "/api/pools/"+w.id, nil)
	layout := asObjects(detail["layout"])
	if st != 200 || len(layout) != 2 || detail["name"] != "raw" || len(detail["problems"].([]any)) != 0 || detail["capacity"] == nil {
		t.Fatalf("detail: %d %v", st, detail)
	}
	// Member 1 holds root.txt and shoot-a/IMG_1.CR3, member 2 the other two files.
	if layout[0]["seq"] != float64(1) || layout[0]["dir"] != w.members[0].DirID || layout[0]["store"] != w.idA || layout[0]["file_count"] != float64(2) ||
		layout[0]["size_bytes"] != float64(len("one:shoot-a/IMG_1.CR3")+len("one:root.txt")) || layout[0]["health"] != "ok" ||
		layout[1]["store"] != w.idB || layout[1]["file_count"] != float64(2) || layout[1]["store_path"] != w.storeB {
		t.Fatalf("layout: %v", layout)
	}
	if st, res := w.adminAPI("GET", "/api/pools/"+strings.Repeat("0", 32), nil); st != 404 {
		t.Fatalf("detail of an unknown id: %d %v", st, res)
	}
	if st, res := w.adminAPI("GET", "/api/pools/"+w.members[0].DirID, nil); st != 404 {
		t.Fatalf("detail by a member id: %d %v", st, res)
	}

	// One member away: the detail says which, the pending folder delete shows up with it.
	w.away()
	if st, res, _ := w.call("DELETE", w.userBase+w.base+"/folders", map[string]any{"path": "shoot-a"}); st != 200 {
		t.Fatalf("folder delete: %d %v", st, res)
	}
	st, detail = w.adminAPI("GET", "/api/pools/"+w.id, nil)
	layout = asObjects(detail["layout"])
	ops := asObjects(detail["operations"])
	if st != 200 || detail["health"] != "degraded" || layout[1]["health"] != "unavailable" || layout[1]["store_online"] != false ||
		fmt.Sprint(layout[1]["pending_steps"]) != "[folder_delete]" || len(ops) != 1 || ops[0]["state"] != "waiting" ||
		detail["pending_operations"] != float64(1) || len(detail["problems"].([]any)) != 1 {
		t.Fatalf("detail with a member away: %d %v", st, detail)
	}
	w.back()
	w.svc.Pools.reconcile("test")

	// Insights: the shared directory once, as the sum of its members; a deleted one not at all.
	_, ins := w.adminJSON("GET", "/api/insights", nil)
	core := ins["core"].(map[string]any)
	d := dirByName(core, "raw")
	if d == nil || d["mode"] != "shared" || d["members"] != float64(2) || d["state"] != "ok" || d["file_count"] != float64(2) ||
		len(asObjects(core["dirs"])) != 1 {
		t.Fatalf("insights: %v", core["dirs"])
	}
	if st, res := w.adminAPI("POST", "/api/pools/"+w.id+"/delete", nil); st != 200 {
		t.Fatalf("delete: %d %v", st, res)
	}
	_, ins = w.adminJSON("GET", "/api/insights", nil)
	core = ins["core"].(map[string]any)
	if len(asObjects(core["dirs"])) != 0 || strings.Contains(fmt.Sprint(core), pool.ReservedPrefix) {
		t.Fatalf("insights after the delete: %v", core)
	}
	st, detail = w.adminAPI("GET", "/api/pools/"+w.id, nil)
	layout = asObjects(detail["layout"])
	if st != 200 || detail["state"] != "deleted" || detail["deleted_at"] == nil || layout[0]["where"] != "bin" || layout[0]["health"] != "in_bin" ||
		layout[0]["trash_id"] == nil || fmt.Sprint(detail["actions"]) != "[restore purge]" {
		t.Fatalf("detail of a deleted shared directory: %d %v", st, detail)
	}
}
