package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"okdisk/pool"
)

// "Forget lost disk" and "drain disk" against the real core (linux/SHARED-MODE-PLAN.md,
// Phase 5), through the admin API. The layout is seedPool's: member 1 (store A) holds
// shoot-a/IMG_1.CR3 and root.txt; member 2 (store B) holds the explicit folders "empty" and
// "shoot-a", shoot-a/IMG_2.CR3 (with a modification time) and shoot-b/x.bin.

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// liveHolders returns the seqs of the members of the registry that hold a live file at path.
func (w *poolWrites) liveHolders(path string) []int {
	w.t.Helper()
	live := map[string]bool{}
	for _, d := range asObjects(w.cli("status")["dirs"]) {
		live[d["id"].(string)] = true
	}
	var out []int
	for _, m := range w.poolRig.members(w.id) {
		if !live[m.DirID] {
			continue
		}
		for _, f := range asObjects(w.cli("list", m.DirID)["files"]) {
			if f["path"] == path {
				out = append(out, m.Seq)
			}
		}
	}
	sort.Ints(out)
	return out
}

// onOneMember checks that every path is stored on exactly one member, readable through the API
// with the content it was written with, and listed with that content's SHA-256.
func (w *poolWrites) onOneMember(when string, files map[string]string) map[string]int {
	w.t.Helper()
	where := map[string]int{}
	for path, content := range files {
		holders := w.liveHolders(path)
		if len(holders) != 1 {
			w.t.Fatalf("%s: %s is stored on members %v", when, path, holders)
		}
		where[path] = holders[0]
		w.content(path, content)
		folder, name := "", path
		if i := strings.LastIndexByte(path, '/'); i >= 0 {
			folder, name = path[:i], path[i+1:]
		}
		st, doc, _ := w.userJSON("GET", w.base+"/browse?path="+folder, nil)
		if st != 200 {
			w.t.Fatalf("%s: browse %q: %d %v", when, folder, st, doc)
		}
		seen := 0
		for _, e := range asObjects(doc["entries"]) {
			if e["name"] == name {
				seen++
				if e["sha256"] != sumOf(content) || e["available"] != true {
					w.t.Fatalf("%s: %s is listed as %v", when, path, e)
				}
			}
		}
		if seen != 1 {
			w.t.Fatalf("%s: %s is listed %d times", when, path, seen)
		}
	}
	return where
}

// seeded are the files of seedPool with their content.
func seeded() map[string]string {
	return map[string]string{
		"shoot-a/IMG_1.CR3": "one:shoot-a/IMG_1.CR3", "root.txt": "one:root.txt",
		"shoot-a/IMG_2.CR3": "two:shoot-a/IMG_2.CR3", "shoot-b/x.bin": "two:shoot-b/x.bin",
	}
}

func (w *poolWrites) drainState() map[string]any {
	w.t.Helper()
	st, res := w.adminAPI("GET", "/api/pools/"+w.id+"/drain", nil)
	if st != 200 {
		w.t.Fatalf("drain status: %d %v", st, res)
	}
	d, _ := res["drain"].(map[string]any)
	return d
}

func (w *poolWrites) waitDrain(state string) map[string]any {
	w.t.Helper()
	var d map[string]any
	waitUntil(w.t, "the drain to be "+state, func() bool {
		d = w.drainState()
		return d != nil && d["state"] == state
	})
	return d
}

func (w *poolWrites) storeIDs() string {
	w.t.Helper()
	var ids []string
	for _, s := range asObjects(w.cli("status")["stores"]) {
		ids = append(ids, s["id"].(string))
	}
	sort.Strings(ids)
	return strings.Join(ids, " ")
}

func (w *poolWrites) seqs() string {
	w.t.Helper()
	var out []string
	for _, m := range w.poolRig.members(w.id) {
		out = append(out, fmt.Sprint(m.Seq))
	}
	return strings.Join(out, " ")
}

func (w *poolWrites) checkKinds() string {
	w.t.Helper()
	st, res := w.adminAPI("GET", "/api/pools/check", nil)
	if st != 200 {
		w.t.Fatalf("pool check: %d %v", st, res)
	}
	var kinds []string
	for _, f := range asObjects(res["findings"]) {
		kinds = append(kinds, f["kind"].(string))
	}
	sort.Strings(kinds)
	return strings.Join(kinds, " ")
}

// lostLines downloads a list of lost files and returns its lines by type.
func (w *poolWrites) lostLines(name string) (header map[string]any, files map[string]map[string]any, summary map[string]any) {
	w.t.Helper()
	resp, raw := w.doReq("GET", w.adminBase+"/api/pools/lost-files/"+name, nil, map[string]string{"X-OKDisk-Admin": "1"})
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/x-ndjson" ||
		!strings.Contains(resp.Header.Get("Content-Disposition"), name) {
		w.t.Fatalf("download %s: %d %v", name, resp.StatusCode, resp.Header)
	}
	files = map[string]map[string]any{}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		var line map[string]any
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			w.t.Fatalf("line %q: %v", sc.Text(), err)
		}
		switch line["type"] {
		case "header":
			header = line
		case "file":
			files[line["path"].(string)] = line
		case "summary":
			summary = line
		}
	}
	return header, files, summary
}

func TestPoolForgetLostDisk(t *testing.T) {
	w := newPoolWrites(t)
	api := "/api/pools/" + w.id
	lostDir := w.members[1].DirID

	// Refused while the disk is there, and without the confirmation.
	st, res := w.adminAPI("POST", api+"/forget", map[string]any{"member": 2, "confirm": true})
	wantError(t, "forget of a reachable store", st, res, 409, "store_reachable")
	if res["store"] != w.idB {
		t.Fatalf("the refusal should name the store: %v", res)
	}
	w.away()
	st, res = w.adminAPI("POST", api+"/forget", map[string]any{"member": 2})
	wantError(t, "forget without confirm", st, res, 400, "confirmation_required")
	st, res = w.adminAPI("POST", api+"/forget", map[string]any{"confirm": true})
	wantError(t, "forget without a member", st, res, 400, "invalid_argument")
	st, res = w.adminAPI("POST", api+"/forget", map[string]any{"member": 9, "confirm": true})
	wantError(t, "forget of an unknown member", st, res, 404, "not_found")
	st, res = w.adminAPI("POST", api+"/forget", map[string]any{"member": 1, "confirm": true})
	wantError(t, "forget of the member whose store is there", st, res, 409, "store_reachable")
	if got := w.seqs(); got != "1 2" || len(w.svc.Pools.journal.Ops()) != 0 {
		t.Fatalf("refusals changed something: members %q, journal %s", got, w.journalKinds())
	}
	// The user API has no such route.
	if st, res, _ := w.userJSON("POST", "/api/pools/"+w.id+"/forget", map[string]any{"member": 2, "confirm": true}); st != 404 {
		t.Fatalf("forget on the user listener: %d %v", st, res)
	}

	// Before: the files of the lost disk are listed and cannot be read.
	_, doc, _ := w.userJSON("GET", w.base+"/browse?path=shoot-a", nil)
	if got := entrySummary(doc); got != "file:IMG_1.CR3 file:IMG_2.CR3!" || doc["degraded"] != true {
		t.Fatalf("before the forget: %q %v", got, doc["degraded"])
	}
	st, detail := w.adminAPI("GET", api, nil)
	if st != 200 {
		t.Fatalf("detail: %d %v", st, detail)
	}
	rows := asObjects(detail["layout"])
	if fmt.Sprint(rows[0]["actions"]) != "[drain]" || fmt.Sprint(rows[1]["actions"]) != "[forget]" || rows[1]["store_reason"] != "path_missing" {
		t.Fatalf("what can be done with each member: %v / %v", rows[0], rows[1])
	}

	st, res = w.adminAPI("POST", api+"/forget", map[string]any{"member": 2, "confirm": true})
	if st != 200 || res["ok"] != true || res["members"] != float64(1) || res["state"] != "live" {
		t.Fatalf("forget: %d %v", st, res)
	}
	lost := res["lost_files"].(map[string]any)
	name := lost["name"].(string)
	if lost["files"] != float64(2) || lost["complete"] != true || lost["member"] != float64(2) || lost["download"] != "/api/pools/lost-files/"+name {
		t.Fatalf("lost files in the answer: %v", lost)
	}
	store := res["store"].(map[string]any)
	if store["id"] != w.idB || store["unregistered"] != true || store["kept"] != nil {
		t.Fatalf("store in the answer: %v", store)
	}
	if fmt.Sprint(res["warnings"]) == "<nil>" {
		t.Fatalf("a shared directory of one member should carry a warning: %v", res)
	}

	// The list: on disk in the service directory, listed and downloadable.
	if _, err := os.Stat(filepath.Join(w.svcDir, "pool-lost", name)); err != nil {
		t.Fatal(err)
	}
	st, list := w.adminAPI("GET", "/api/pools/lost-files", nil)
	if st != 200 || len(asObjects(list["files"])) != 1 || asObjects(list["files"])[0]["name"] != name {
		t.Fatalf("lost-files: %d %v", st, list)
	}
	st, list = w.adminAPI("GET", api+"/lost-files", nil)
	if st != 200 || len(asObjects(list["files"])) != 1 {
		t.Fatalf("lost-files of the pool: %d %v", st, list)
	}
	header, files, summary := w.lostLines(name)
	if header["format"] != pool.LostFilesFormat || header["pool"] != w.id || header["pool_name"] != "raw" || header["member"] != float64(2) ||
		header["dir"] != lostDir || header["store"] != w.idB || header["store_path"] != w.storeB {
		t.Fatalf("header: %v", header)
	}
	img := files["shoot-a/IMG_2.CR3"]
	if img == nil || img["sha256"] != sumOf("two:shoot-a/IMG_2.CR3") || img["size"] != float64(len("two:shoot-a/IMG_2.CR3")) || img["mtime"] != float64(1700000001) {
		t.Fatalf("file line: %v", img)
	}
	if x := files["shoot-b/x.bin"]; x == nil || x["sha256"] != sumOf("two:shoot-b/x.bin") || len(files) != 2 {
		t.Fatalf("files: %v", files)
	}
	if summary["files"] != float64(2) || summary["complete"] != true {
		t.Fatalf("summary: %v", summary)
	}
	for _, bad := range []string{"pools.json", "..%2Fpools.json", "lost-x.jsonl", "lost-../../pools.json"} {
		if resp, _ := w.doReq("GET", w.adminBase+"/api/pools/lost-files/"+bad, nil, map[string]string{"X-OKDisk-Admin": "1"}); resp.StatusCode != 404 {
			t.Fatalf("download of %q: %d", bad, resp.StatusCode)
		}
	}

	// The core: the directory is forgotten, the store gone from the catalog.
	status := w.cli("status")
	if got := w.storeIDs(); got != w.idA {
		t.Fatalf("stores after the forget: %s", got)
	}
	forgotten := asObjects(status["forgotten_dirs"])
	if len(forgotten) != 1 || forgotten[0]["id"] != lostDir {
		t.Fatalf("forgotten_dirs: %v", forgotten)
	}
	for _, d := range asObjects(status["dirs"]) {
		if d["id"] == lostDir {
			t.Fatal("the forgotten member is still a directory of the catalog")
		}
	}

	// The pool: one member, no lost paths, no 503 entries, writes work on both surfaces.
	if got := w.seqs(); got != "1" {
		t.Fatalf("members: %q", got)
	}
	_, doc, _ = w.userJSON("GET", w.base+"/browse?path=", nil)
	if got := entrySummary(doc); got != "folder:shoot-a file:root.txt" || doc["degraded"] != false {
		t.Fatalf("root after the forget: %q %v", got, doc)
	}
	_, doc, _ = w.userJSON("GET", w.base+"/browse?path=shoot-a", nil)
	if got := entrySummary(doc); got != "file:IMG_1.CR3" {
		t.Fatalf("shoot-a after the forget: %q", got)
	}
	if resp, _ := w.doReq("GET", w.userBase+w.base+"/files/shoot-a/IMG_2.CR3", nil, nil); resp.StatusCode != 404 {
		t.Fatalf("read of a lost file: %d", resp.StatusCode)
	}
	w.members = w.poolRig.members(w.id)
	for surface, base := range w.surfaces() {
		w.mustUpload(base, "shoot-a/new-"+surface+".bin", "new on "+surface, 1)
	}
	// A path that was lost can be written again.
	w.mustUpload(w.userBase, "shoot-a/IMG_2.CR3", "a new IMG_2", 1)
	st, detail = w.adminAPI("GET", api, nil)
	if st != 200 || len(asObjects(detail["layout"])) != 1 || len(asObjects(detail["lost_files"])) != 1 || detail["health"] != "ok" {
		t.Fatalf("detail after the forget: %d %v", st, detail)
	}
	if got := w.checkKinds(); got != pool.FindMembersBelowMinimum {
		t.Fatalf("pool check after the forget: %q", got)
	}
	if got := w.journalKinds(); got != "member_forget:done" {
		t.Fatalf("journal: %s", got)
	}
	// The second forget of the same member finds nothing to forget.
	st, res = w.adminAPI("POST", api+"/forget", map[string]any{"member": 2, "confirm": true})
	wantError(t, "a second forget", st, res, 404, "not_found")

	// The shared directory can grow again.
	storeC := filepath.Join(w.root, "store-c-new")
	if err := os.MkdirAll(storeC, 0o700); err != nil {
		t.Fatal(err)
	}
	st, res = w.adminAPI("POST", api+"/members", map[string]any{"store": w.register(storeC)})
	if st != 200 || w.seqs() != "1 3" {
		t.Fatalf("add a disk after the forget: %d %v (%s)", st, res, w.seqs())
	}
	if got := w.checkKinds(); got != "" {
		t.Fatalf("pool check with two members again: %q", got)
	}
}

func TestPoolForgottenDiskThatReturnsIsNeverResurrected(t *testing.T) {
	w := newPoolWrites(t)
	api := "/api/pools/" + w.id
	lostDir := w.members[1].DirID
	// A plain directory with a copy on each store: store B cannot be unregistered while it lives.
	if st, res := w.adminJSON("POST", "/api/dirs", map[string]any{"name": "docs", "replicas": 2}); st != 200 {
		t.Fatalf("create docs: %d %v", st, res)
	}
	w.away()
	st, res := w.adminAPI("POST", api+"/forget", map[string]any{"member": 2, "confirm": true})
	if st != 200 {
		t.Fatalf("forget: %d %v", st, res)
	}
	store := res["store"].(map[string]any)
	if store["unregistered"] != false || !strings.Contains(fmt.Sprint(store["kept"]), "other directories still live on it") {
		t.Fatalf("store in the answer: %v", store)
	}
	if got := w.storeIDs(); !strings.Contains(got, w.idB) {
		t.Fatalf("the store was unregistered although docs lives on it: %s", got)
	}

	// The disk is plugged in again.
	w.back()
	check := w.cli("check")
	unknown := asObjects(check["unknown_dirs"])
	found := false
	for _, u := range unknown {
		if u["dir_id"] == lostDir && u["forgotten"] == true && u["store"] == w.idB {
			found = true
		}
	}
	if !found || check["healthy"] != false {
		t.Fatalf("the core's check must report the returned directory as unknown and forgotten: healthy=%v %v", check["healthy"], unknown)
	}
	// Nothing serves it: not the catalog, not the registry, not the shared directory, on any
	// surface, and not after a restart of the daemon.
	share := w.share(nil)
	for round := 0; round < 2; round++ {
		for _, d := range asObjects(w.cli("status")["dirs"]) {
			if d["id"] == lostDir {
				t.Fatal("the forgotten directory is back in the catalog")
			}
		}
		if got := w.seqs(); got != "1" {
			t.Fatalf("round %d: members %q", round, got)
		}
		_, doc, _ := w.userJSON("GET", w.base+"/browse?path=shoot-a", nil)
		if got := entrySummary(doc); got != "file:IMG_1.CR3" {
			t.Fatalf("round %d: shoot-a: %q", round, got)
		}
		_, doc, _ = w.adminFiles("GET", w.base+"/browse?path=", nil)
		if got := entrySummary(doc); got != "folder:shoot-a file:root.txt" {
			t.Fatalf("round %d: root on the admin mirror: %q", round, got)
		}
		if resp, _ := w.doReq("GET", w.userBase+w.base+"/files/shoot-b/x.bin", nil, nil); resp.StatusCode != 404 {
			t.Fatalf("round %d: read of a lost file: %d", round, resp.StatusCode)
		}
		if st, _ := w.dav("GET", share+"/raw/shoot-b/x.bin", nil, ""); st != 404 {
			t.Fatalf("round %d: WebDAV read of a lost file: %d", round, st)
		}
		if st, body := w.dav("PROPFIND", share+"/raw/", map[string]string{"Depth": "1"}, ""); st != 207 || strings.Contains(body, "shoot-b") || strings.Contains(body, "empty") {
			t.Fatalf("round %d: WebDAV listing: %d %s", round, st, body)
		}
		st, check := w.adminAPI("GET", "/api/pools/check", nil)
		if st != 200 {
			t.Fatalf("pool check: %d", st)
		}
		var returned map[string]any
		for _, f := range asObjects(check["findings"]) {
			if f["kind"] == pool.FindForgottenReturned {
				returned = f
			}
		}
		if returned == nil || returned["pool"] != w.id || returned["dir"] != lostDir || fmt.Sprint(returned["members"]) != "[2]" || check["ok"] != false {
			t.Fatalf("round %d: pool check: %v", round, check["findings"])
		}
		// The member directory itself is not addressable either.
		if st, _, _ := w.userJSON("GET", "/v1/dirs/"+lostDir+"/browse", nil); st != 404 {
			t.Fatalf("round %d: the forgotten member answers %d", round, st)
		}
		w.restart()
	}
	// A new file at a path the lost disk held lands on the member that is there.
	w.members = w.poolRig.members(w.id)
	w.mustUpload(w.userBase, "shoot-b/x.bin", "written after the forget", 1)
}

func TestPoolForgetResumesAfterACrashAtEveryStep(t *testing.T) {
	stops := []struct {
		point pool.HookPoint
		step  int
	}{
		{pool.HookBeforeCommit, 0}, {pool.HookAfterCommit, 0}, {pool.HookAfterRecord, 0},
		{pool.HookBeforeCommit, 1}, {pool.HookAfterCommit, 1}, {pool.HookForgotten, 1}, {pool.HookAfterRecord, 1},
		{pool.HookBeforeCommit, 2}, {pool.HookAfterCommit, 2},
	}
	for _, s := range stops {
		t.Run(fmt.Sprintf("%s step %d", s.point, s.step), func(t *testing.T) {
			w := newPoolWrites(t)
			lostDir := w.members[1].DirID
			w.away()
			w.crashOnce(s.point, s.step)
			if st, res := w.adminAPI("POST", "/api/pools/"+w.id+"/forget", map[string]any{"member": 2, "confirm": true}); st != 500 {
				t.Fatalf("the daemon should have died in the request: %d %v", st, res)
			}
			// Whatever was reached: if the core has forgotten the directory, the list is there.
			infos, err := pool.ListLostFiles(filepath.Join(w.svcDir, "pool-lost"))
			if err != nil {
				t.Fatal(err)
			}
			if forgotten := len(asObjects(w.cli("status")["forgotten_dirs"])) == 1; forgotten && (len(infos) != 1 || !infos[0].Complete || infos[0].Files != 2) {
				t.Fatalf("forgotten without its list: %+v", infos)
			}
			// Nothing the surfaces show is an error.
			if st, doc, _ := w.userJSON("GET", w.base+"/browse?path=", nil); st != 200 {
				t.Fatalf("browse after the crash: %d %v", st, doc)
			}

			w.restart() // the journal is replayed before the new daemon serves anything
			if got := w.seqs(); got != "1" {
				t.Fatalf("members after the restart: %q", got)
			}
			status := w.cli("status")
			if f := asObjects(status["forgotten_dirs"]); len(f) != 1 || f[0]["id"] != lostDir {
				t.Fatalf("forgotten_dirs: %v", f)
			}
			if got := w.storeIDs(); got != w.idA {
				t.Fatalf("stores: %s", got)
			}
			infos, _ = pool.ListLostFiles(filepath.Join(w.svcDir, "pool-lost"))
			if len(infos) != 1 || !infos[0].Complete || infos[0].Files != 2 || infos[0].Member != 2 {
				t.Fatalf("the list after the restart: %+v", infos)
			}
			if got := w.journalKinds(); got != "member_forget:done" {
				t.Fatalf("journal: %s", got)
			}
			_, doc, _ := w.userJSON("GET", w.base+"/browse?path=", nil)
			if got := entrySummary(doc); got != "folder:shoot-a file:root.txt" {
				t.Fatalf("root after the restart: %q", got)
			}
		})
	}
}

// threeMembers adds a third store and member to the rig, and files on member 2 that show how
// stems and folders travel.
func (w *poolWrites) threeMembers() map[string]string {
	w.t.Helper()
	storeC := filepath.Join(w.root, "store-c")
	if err := os.MkdirAll(storeC, 0o700); err != nil {
		w.t.Fatal(err)
	}
	idC := w.register(storeC)
	if st, res := w.adminAPI("POST", "/api/pools/"+w.id+"/members", map[string]any{"store": idC}); st != 200 {
		w.t.Fatalf("add a disk: %d %v", st, res)
	}
	w.members = w.poolRig.members(w.id)
	w.caps.mu.Lock()
	w.caps.avail[w.members[2].DirID] = 60 * testGiB
	w.caps.mu.Unlock()
	files := seeded()
	for _, path := range []string{"shoot-c/IMG_5.CR3", "shoot-c/IMG_5.xmp", "shoot-c/IMG_6.CR3", "deep/a/b/c.bin"} {
		files[path] = "two:" + path
		w.seed(w.members[1].DirID, path, files[path])
	}
	return files
}

func TestPoolDrainMovesEverythingAndRemovesTheMember(t *testing.T) {
	w := newPoolWrites(t)
	files := w.threeMembers()
	api := "/api/pools/" + w.id
	drainedDir := w.members[1].DirID

	st, detail := w.adminAPI("GET", api, nil)
	rows := asObjects(detail["layout"])
	if st != 200 || fmt.Sprint(rows[1]["actions"]) != "[drain]" || rows[1]["draining"] != false || detail["drain"] != nil {
		t.Fatalf("detail before the drain: %d %v", st, rows)
	}
	st, res := w.adminAPI("POST", api+"/drain", map[string]any{"member": 2})
	if st != 202 || res["ok"] != true {
		t.Fatalf("start the drain: %d %v", st, res)
	}
	started := res["drain"].(map[string]any)
	if started["member"] != float64(2) || started["files_total"] != float64(6) || started["state"] != "moving" || started["can_cancel"] != true {
		t.Fatalf("drain at the start: %v", started)
	}
	done := w.waitDrain("done")
	if done["files_done"] != float64(6) || done["files_remaining"] != float64(0) || done["bytes_done"] != done["bytes_total"] || done["active"] != false {
		t.Fatalf("drain at the end: %v", done)
	}

	// The member is gone from the pool and from the catalog; its store stays registered.
	w.members = w.poolRig.members(w.id)
	if got := w.seqs(); got != "1 3" {
		t.Fatalf("members: %q", got)
	}
	if got := catalogFromStatus(w.cli("status")).Where(drainedDir); got != pool.WherePurged {
		t.Fatalf("the drained member directory is %s", got)
	}
	if got := w.storeIDs(); !strings.Contains(got, w.idB) {
		t.Fatalf("the store of the drained member was unregistered: %s", got)
	}
	// Every file on exactly one member, with its content.
	where := w.onOneMember("after the drain", files)
	// A moved file goes to the member with the most room (member 3), not to where the rest of
	// its folder lives (shoot-a is on member 1); a sidecar follows its raw file.
	if where["shoot-a/IMG_2.CR3"] != 3 || where["shoot-c/IMG_5.xmp"] != where["shoot-c/IMG_5.CR3"] {
		t.Fatalf("placement of the moved files: %v", where)
	}
	// Attributes travel: the modification time of the file and of the folder only member 2 had.
	_, doc, _ := w.userJSON("GET", w.base+"/browse?path=shoot-a", nil)
	for _, e := range asObjects(doc["entries"]) {
		if e["name"] == "IMG_2.CR3" && mtimeOf(e) != 1700000001 {
			t.Fatalf("mtime of the moved file: %v", e)
		}
	}
	_, doc, _ = w.userJSON("GET", w.base+"/browse?path=", nil)
	if got := entrySummary(doc); got != "folder:deep folder:empty folder:shoot-a folder:shoot-b folder:shoot-c file:root.txt" || doc["degraded"] != false {
		t.Fatalf("root after the drain: %q", got)
	}
	for _, e := range asObjects(doc["entries"]) {
		if e["name"] == "empty" && mtimeOf(e) != 1700000000 {
			t.Fatalf("mtime of the carried folder: %v", e)
		}
	}
	// Nothing of it is left in the bin.
	if rows := w.binRows(); len(rows) != 0 {
		t.Fatalf("bin after the drain: %v", rows)
	}
	st, detail = w.adminAPI("GET", api, nil)
	if st != 200 || len(asObjects(detail["layout"])) != 2 || detail["drain"].(map[string]any)["state"] != "done" || detail["health"] != "ok" {
		t.Fatalf("detail after the drain: %d %v", st, detail)
	}
	if got := w.checkKinds(); got != "" {
		t.Fatalf("pool check after the drain: %q", got)
	}
	if got := w.journalKinds(); got != "member_drain:done" {
		t.Fatalf("journal: %s", got)
	}
	// The pool goes on: a new file goes to the member with the most room.
	w.mustUpload(w.userBase, "shoot-a/after.bin", "after the drain", 3)
}

func TestPoolDrainResumesAfterACrashAtEveryStep(t *testing.T) {
	t.Setenv(EnvPoolDrainRetrySeconds, "1")
	stops := []struct {
		point pool.HookPoint
		step  int
	}{
		{pool.HookDrainIntent, 0}, {pool.HookDrainCopied, 0}, {pool.HookDrainVerified, 0}, {pool.HookDrainFlipped, 0},
		{pool.HookDrainDeleted, 0}, {pool.HookDrainMoved, 0}, {pool.HookDrainEmptied, 0},
		{pool.HookBeforeCommit, 1}, {pool.HookDrainBinned, 1}, {pool.HookDrainPurged, 1}, {pool.HookAfterCommit, 1},
	}
	for _, s := range stops {
		t.Run(string(s.point), func(t *testing.T) {
			w := newPoolWrites(t)
			files := w.threeMembers()
			drainedDir := w.members[1].DirID
			// The daemon "dies" the second time it passes the point (the first, where there is
			// only one).
			passed := 0
			want := 2
			if s.step == 1 || s.point == pool.HookDrainEmptied {
				want = 1
			}
			w.svc.Pools.hook = func(p pool.HookPoint, _ *pool.Op, i int) error {
				if p == s.point && i == s.step {
					if passed++; passed == want {
						return errTestCrash
					}
				}
				return nil
			}
			st, res := w.adminAPI("POST", "/api/pools/"+w.id+"/drain", map[string]any{"member": 2})
			if st != 202 {
				t.Fatalf("start the drain: %d %v", st, res)
			}
			opID := res["drain"].(map[string]any)["operation"].(string)
			waitUntil(t, "the runner to stop at the hook", func() bool { return !w.svc.Pools.drainActive(opID) })
			if passed != want {
				t.Fatalf("the drain ended without passing %s %d times", s.point, want)
			}
			// At the moment of the crash no surface sees a file twice or not at all.
			if catalogFromStatus(w.cli("status")).Where(drainedDir) == pool.WhereLive {
				for path, content := range files {
					w.content(path, content)
				}
				_, doc, _ := w.userJSON("GET", w.base+"/browse?path=shoot-c", nil)
				if got := entrySummary(doc); got != "file:IMG_5.CR3 file:IMG_5.xmp file:IMG_6.CR3" {
					t.Fatalf("shoot-c at the crash: %q", got)
				}
			}

			// The next start settles the file in transfer before it serves, and goes on.
			w.restart()
			w.waitDrain("done")
			w.members = w.poolRig.members(w.id)
			if got := w.seqs(); got != "1 3" {
				t.Fatalf("members after the restart: %q", got)
			}
			if got := catalogFromStatus(w.cli("status")).Where(drainedDir); got != pool.WherePurged {
				t.Fatalf("the drained member directory is %s", got)
			}
			w.onOneMember("after the restart", files)
			if rows := w.binRows(); len(rows) != 0 {
				t.Fatalf("bin after the drain: %v", rows)
			}
			if d := w.drainState(); d["files_done"] != float64(6) {
				t.Fatalf("drain after the restart: %v", d)
			}
		})
	}
}

func TestPoolDrainCancel(t *testing.T) {
	w := newPoolWrites(t)
	files := w.threeMembers()
	api := "/api/pools/" + w.id
	st, res := w.adminAPI("POST", api+"/drain/cancel", nil)
	wantError(t, "cancel without a drain", st, res, 409, "not_draining")

	// The runner is held where it has named its third file and copied nothing of it yet.
	reached, gate := make(chan struct{}), make(chan struct{})
	passed := 0
	w.svc.Pools.hook = func(p pool.HookPoint, _ *pool.Op, _ int) error {
		if p == pool.HookDrainIntent {
			if passed++; passed == 3 {
				close(reached)
				<-gate
			}
		}
		return nil
	}
	if st, res := w.adminAPI("POST", api+"/drain", map[string]any{"member": 2}); st != 202 {
		t.Fatalf("start the drain: %d %v", st, res)
	}
	<-reached
	if d := w.drainState(); d["state"] != "moving" || d["files_done"] != float64(2) || d["current"] == nil || d["active"] != true {
		t.Fatalf("drain in the middle: %v", d)
	}
	type answer struct {
		st  int
		res map[string]any
	}
	cancelled := make(chan answer, 1)
	go func() {
		st, res := w.adminAPI("POST", api+"/drain/cancel", nil)
		cancelled <- answer{st, res}
	}()
	time.Sleep(50 * time.Millisecond) // the cancel is waiting for the runner
	close(gate)
	got := <-cancelled
	if got.st != 200 || got.res["drain"].(map[string]any)["state"] != "cancelled" {
		t.Fatalf("cancel: %d %v", got.st, got.res)
	}
	d := w.drainState()
	if d["state"] != "cancelled" || d["files_done"] != float64(2) || d["current"] != nil || d["active"] != false || d["can_cancel"] != false {
		t.Fatalf("drain after the cancel: %v", d)
	}
	// Every file is on exactly one member: two were moved, four stayed.
	where := w.onOneMember("after the cancel", files)
	moved := 0
	for path := range files {
		if strings.HasPrefix(files[path], "two:") && where[path] != 2 {
			moved++
		}
	}
	if moved != 2 || w.seqs() != "1 2 3" {
		t.Fatalf("%d files moved, members %q: %v", moved, w.seqs(), where)
	}
	if rows := w.binRows(); len(rows) != 0 {
		t.Fatalf("bin after the cancel: %v", rows)
	}
	// The member takes new files again (it has the most room), and the check is quiet.
	w.mustUpload(w.userBase, "brand-new/a.bin", "after the cancel", 2)
	if got := w.checkKinds(); got != "" {
		t.Fatalf("pool check after the cancel: %q", got)
	}
	st, res = w.adminAPI("POST", api+"/drain/cancel", nil)
	wantError(t, "a second cancel", st, res, 409, "not_draining")
}

func TestPoolDrainIsRefusedUpFront(t *testing.T) {
	w := newPoolWrites(t)
	api := "/api/pools/" + w.id
	unchanged := func(what string) {
		t.Helper()
		if len(w.svc.Pools.journal.Ops()) != 0 || w.seqs() != "1 2" {
			t.Fatalf("%s changed something: %s, members %q", what, w.journalKinds(), w.seqs())
		}
	}
	st, res := w.adminAPI("POST", api+"/drain", map[string]any{})
	wantError(t, "drain without a member", st, res, 400, "invalid_argument")
	st, res = w.adminAPI("POST", api+"/drain", map[string]any{"member": 2, "discard_bin": "yes"})
	wantError(t, "drain with a bad discard_bin", st, res, 400, "invalid_argument")
	st, res = w.adminAPI("POST", api+"/drain", map[string]any{"member": 7})
	wantError(t, "drain of an unknown member", st, res, 404, "not_found")
	st, res = w.adminAPI("POST", "/api/pools/"+strings.Repeat("ab", 16)+"/drain", map[string]any{"member": 1})
	wantError(t, "drain in an unknown pool", st, res, 404, "not_found")
	if st, res, _ := w.userJSON("POST", "/api/pools/"+w.id+"/drain", map[string]any{"member": 2}); st != 404 {
		t.Fatalf("drain on the user listener: %d %v", st, res)
	}

	// Not enough room: member 2 holds 38 bytes; member 1 has 37 above the reserve.
	need := int64(len("two:shoot-a/IMG_2.CR3") + len("two:shoot-b/x.bin"))
	w.setAvail(testGiB+need-1, 80*testGiB)
	st, res = w.adminAPI("POST", api+"/drain", map[string]any{"member": 2})
	wantError(t, "drain without room", st, res, 507, "no_space")
	if res["needed_bytes"] != float64(need) || res["available_bytes"] != float64(need-1) || res["files"] != float64(2) || res["reserve_bytes"] != float64(testGiB) {
		t.Fatalf("the refusal should say how much is missing: %v", res)
	}
	unchanged("a drain without room")
	w.setAvail(50*testGiB, 80*testGiB)

	// The store of the member is away: nothing can be read from it.
	w.away()
	st, res, hdr := w.jsonCall("POST", w.adminBase+api+"/drain", map[string]any{"member": 2}, map[string]string{"X-OKDisk-Admin": "1"})
	wantError(t, "drain of a member whose store is away", st, res, 503, "replica_unavailable")
	if len(hdr["Retry-After"]) == 0 {
		t.Fatal("503 without Retry-After")
	}
	// And the other way round: the only other member is away, so there is no room at all.
	st, res = w.adminAPI("POST", api+"/drain", map[string]any{"member": 1})
	wantError(t, "drain with the destination away", st, res, 507, "no_space")
	w.back()
	unchanged("a drain with a store away")

	// Files in the bin of the member would be lost with it.
	if st, res, _ := w.userJSON("DELETE", w.base+"/files/shoot-b/x.bin", nil); st != 200 {
		t.Fatalf("delete: %d %v", st, res)
	}
	st, res = w.adminAPI("POST", api+"/drain", map[string]any{"member": 2})
	wantError(t, "drain with files in the bin", st, res, 409, "bin_not_empty")
	if res["bin_items"] != float64(1) {
		t.Fatalf("the refusal should count the bin: %v", res)
	}
	unchanged("a drain with files in the bin")
	st, res = w.adminAPI("POST", api+"/drain", map[string]any{"member": 2, "discard_bin": true})
	if st != 202 || warningCodes(res) != "bin_discarded" {
		t.Fatalf("drain with discard_bin: %d %v", st, res)
	}
	w.waitDrain("done")
	if rows := w.binRows(); len(rows) != 0 {
		t.Fatalf("bin after the drain: %v", rows)
	}
	// One member is left: it cannot be drained.
	st, res = w.adminAPI("POST", api+"/drain", map[string]any{"member": 1})
	wantError(t, "drain of the last member", st, res, 409, "last_member")
	if got := w.checkKinds(); got != pool.FindMembersBelowMinimum {
		t.Fatalf("pool check with one member: %q", got)
	}
}

func TestPoolWritesDuringADrainAvoidTheDrainingMember(t *testing.T) {
	t.Setenv(EnvPoolDrainRetrySeconds, "1")
	w := newPoolWrites(t)
	files := w.threeMembers()
	api := "/api/pools/" + w.id
	share := w.share(nil)
	// Before: member 2 has the most room, and it is where shoot-c lives.
	w.mustUpload(w.userBase, "before/a.bin", "before", 2)
	files["before/a.bin"] = "before"

	// The entry of the drain is written; its runner is not started yet, so nothing moves while
	// the three surfaces write.
	pm := w.svc.Pools
	unlock := pm.store.Lock(w.id)
	op, err := pm.Engine().StartDrain(context.Background(), w.id, pool.DrainRequest{Seq: 2})
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	for surface, base := range w.surfaces() {
		for _, path := range []string{"shoot-c/IMG_5.JPG", "shoot-c/new.bin", "fresh/x.bin"} {
			path = strings.Replace(path, ".", "-"+surface+".", 1)
			st, res, _ := w.upload(base, path, "during:"+path, nil)
			if st != 201 {
				t.Fatalf("upload %s on %s during the drain: %d %v", path, surface, st, res)
			}
			files[path] = "during:" + path
			if got := w.liveHolders(path); len(got) != 1 || got[0] == 2 {
				t.Fatalf("%s was placed on %v during the drain of member 2", path, got)
			}
		}
		if st, res, _ := w.call("POST", base+w.base+"/folders", map[string]any{"path": "shoot-c/sub-" + surface}); st != 201 {
			t.Fatalf("new folder on %s: %d %v", surface, st, res)
		}
	}
	for _, path := range []string{"shoot-c/IMG_5.dav.JPG", "fresh-dav/y.bin"} {
		if path == "fresh-dav/y.bin" {
			if st, _ := w.dav("MKCOL", share+"/raw/fresh-dav", nil, ""); st != 201 {
				t.Fatalf("MKCOL during the drain: %d", st)
			}
		}
		if st, body := w.dav("PUT", share+"/raw/"+path, nil, "dav:"+path); st != 201 {
			t.Fatalf("PUT %s during the drain: %d %s", path, st, body)
		}
		files[path] = "dav:" + path
		if got := w.liveHolders(path); len(got) != 1 || got[0] == 2 {
			t.Fatalf("%s was placed on %v over WebDAV during the drain of member 2", path, got)
		}
	}
	// A file that is still on the member is overwritten and deleted in place, not written a
	// second time elsewhere.
	if st, res, _ := w.upload(w.userBase, "shoot-b/x.bin", "x, new version", nil); st != 201 {
		t.Fatalf("overwrite during the drain: %d %v", st, res)
	}
	files["shoot-b/x.bin"] = "x, new version"
	if got := w.liveHolders("shoot-b/x.bin"); len(got) != 1 || got[0] != 2 {
		t.Fatalf("the overwritten file is on %v", got)
	}
	if st, res, _ := w.userJSON("DELETE", w.base+"/files/deep/a/b/c.bin", nil); st != 200 {
		t.Fatalf("delete during the drain: %d %v", st, res)
	}

	// What the admin sees meanwhile.
	st, detail := w.adminAPI("GET", api, nil)
	if st != 200 {
		t.Fatalf("detail: %d", st)
	}
	d := detail["drain"].(map[string]any)
	rows := asObjects(detail["layout"])
	if d["state"] != "moving" || d["active"] != false || rows[1]["draining"] != true || rows[0]["draining"] != false ||
		fmt.Sprint(rows[1]["actions"]) != "[]" || fmt.Sprint(rows[0]["actions"]) != "[]" {
		t.Fatalf("detail during the drain: %v / %v", d, rows)
	}
	if got := w.checkKinds(); got != pool.FindDrainUnfinished {
		t.Fatalf("pool check during the drain: %q", got)
	}
	st, res := w.adminAPI("POST", api+"/drain", map[string]any{"member": 3})
	wantError(t, "a second drain", st, res, 409, "operation_in_progress")
	st, res = w.adminAPI("POST", api+"/forget", map[string]any{"member": 3, "confirm": true})
	// A drain does not refuse a forget (a disk lost in the middle of one must be forgettable);
	// this member is simply not lost.
	wantError(t, "a forget of a working disk during a drain", st, res, 409, "store_reachable")
	// The capacity of the shared directory no longer counts the member that is leaving.
	_, capacity, _ := w.userJSON("GET", w.base+"/capacity", nil)
	if capacity["members_available"] != float64(2) || capacity["available_bytes"] != float64(50*testGiB+60*testGiB-2*testGiB) {
		t.Fatalf("capacity during the drain: %v", capacity)
	}

	// Now it runs. The file that was deleted from the member is in the member's bin, where it
	// can be restored from: the drain moves everything and then does not remove the member.
	pm.runDrain(op.ID)
	stuck := w.waitDrain("stuck")
	if !strings.Contains(fmt.Sprint(stuck["error"]), "bin of member 2 holds 1 items") || w.seqs() != "1 2 3" {
		t.Fatalf("drain with a bin item on the member: %v (members %s)", stuck, w.seqs())
	}
	if resp, _ := w.doReq("GET", w.userBase+w.base+"/files/deep/a/b/c.bin", nil, nil); resp.StatusCode != 404 {
		t.Fatalf("the deleted file answers %d", resp.StatusCode)
	}
	// The admin restores it from the bin: it is back on the member, and the drain moves it.
	row := w.binRow(func(it map[string]any) bool { return it["path"] == "deep/a/b/c.bin" })
	if row == nil {
		t.Fatalf("the deleted file is not in the bin: %v", w.binRows())
	}
	if st, res := w.bin("POST", "/admin/bin/restore", map[string]any{"id": row["id"]}); st != 200 {
		t.Fatalf("restore: %d %v", st, res)
	}
	w.waitDrain("done")
	w.members = w.poolRig.members(w.id)
	if got := w.seqs(); got != "1 3" {
		t.Fatalf("members: %q", got)
	}
	w.onOneMember("after the drain", files)
	if got := w.checkKinds(); got != "" {
		t.Fatalf("pool check after the drain: %q", got)
	}
}

func TestPoolDrainPurgesOnlyTheBinItemOfItsOwnDelete(t *testing.T) {
	// A drain that was interrupted right after it deleted a source copy purges that copy's bin
	// item when it settles. An older version of the same file, deleted by a client before, has
	// the same path and may have the same size: it is told apart by its generation.
	w := newPoolWrites(t)
	dir := w.members[1].DirID
	disk := w.svc.Pools.disk
	ctx := context.Background()
	w.seed(dir, "twice.bin", "version one")
	w.cli("delete", dir, "twice.bin") // the client's delete of the older version
	w.seed(dir, "twice.bin", "version two")
	gen := int64(0)
	for _, f := range asObjects(w.cli("list", dir)["files"]) {
		if f["path"] == "twice.bin" {
			gen = intField(f, "generation")
		}
	}
	w.cli("delete", dir, "twice.bin") // the drain's delete of the source copy
	if n, err := disk.MemberBinItems(ctx, dir); err != nil || n != 2 || gen == 0 {
		t.Fatalf("bin items: %d %v (generation %d)", n, err, gen)
	}
	size := int64(len("version two"))
	if err := disk.PurgeDeletedFile(ctx, dir, "twice.bin", size+1, gen); err != nil {
		t.Fatal(err)
	}
	if n, _ := disk.MemberBinItems(ctx, dir); n != 2 {
		t.Fatalf("an item of another size was purged: %d left", n)
	}
	if err := disk.PurgeDeletedFile(ctx, dir, "twice.bin", size, gen); err != nil {
		t.Fatal(err)
	}
	if n, _ := disk.MemberBinItems(ctx, dir); n != 1 {
		t.Fatalf("bin items after the purge: %d", n)
	}
	// What is left is the client's: restoring it brings version one back.
	row := w.binRow(func(it map[string]any) bool { return it["path"] == "twice.bin" })
	if row == nil {
		t.Fatal("the older version is gone from the bin")
	}
	if st, res := w.bin("POST", "/admin/bin/restore", map[string]any{"id": row["id"]}); st != 200 {
		t.Fatalf("restore: %d %v", st, res)
	}
	w.content("twice.bin", "version one")
	// Calling it again finds nothing and is not an error.
	if err := disk.PurgeDeletedFile(ctx, dir, "twice.bin", size, gen); err != nil {
		t.Fatal(err)
	}
}
