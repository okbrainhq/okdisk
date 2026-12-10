package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"

	"okdisk/pool"
)

// Single-path writes to a shared directory on the user API and its admin mirror
// (SHARED-MODE-PLAN.md, Phase 2), against a real core. The layout is seedPool's: member 1 holds
// shoot-a/IMG_1.CR3 and root.txt; member 2 holds the explicit folders "empty" and "shoot-a",
// shoot-a/IMG_2.CR3 and shoot-b/x.bin.

const testGiB = int64(1) << 30

// capOps is the daemon's MemberOps with the available bytes of the probe under the test's
// control, so a test decides which disk has the most room and which one is full.
type capOps struct {
	pool.MemberOps
	mu    sync.Mutex
	avail map[string]int64 // member dir id -> available bytes
	// preferLast makes the last member look like the holder of most of every folder, so that
	// this probe and the WebDAV server's own probe choose different members for a new path.
	preferLast bool
}

func (c *capOps) Probe(ctx context.Context, req pool.ProbeRequest) (pool.Facts, error) {
	facts, err := c.MemberOps.Probe(ctx, req)
	if err != nil {
		return facts, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range facts.Members {
		if n, ok := c.avail[facts.Members[i].DirID]; ok {
			facts.Members[i].AvailableBytes = n
		}
	}
	if c.preferLast && req.Args.HasGroup && len(facts.Members) > 0 {
		facts.Members[len(facts.Members)-1].GroupFiles += 1000
	}
	return facts, nil
}

// poolWrites is a pool rig with a seeded pool and the probe's capacity under control.
type poolWrites struct {
	*poolRig
	id      string
	base    string // /v1/dirs/<pool>
	members []pool.Member
	caps    *capOps
}

func newPoolWrites(t *testing.T) *poolWrites {
	t.Helper()
	p := newPoolRig(t)
	id, members := seedPool(p)
	w := &poolWrites{poolRig: p, id: id, base: "/v1/dirs/" + id, members: members}
	w.caps = &capOps{MemberOps: p.svc.Pools.ops, avail: map[string]int64{}}
	p.svc.Pools.ops = w.caps
	w.setAvail(50*testGiB, 80*testGiB)
	return w
}

// setAvail sets the available bytes the probe reports for member 1 and member 2.
func (w *poolWrites) setAvail(m1, m2 int64) {
	w.caps.mu.Lock()
	defer w.caps.mu.Unlock()
	w.caps.avail[w.members[0].DirID] = m1
	w.caps.avail[w.members[1].DirID] = m2
}

// surfaces returns the two base URLs of the files API: the user listener and the admin mirror.
func (w *poolWrites) surfaces() map[string]string {
	return map[string]string{"user": w.userBase, "admin": w.adminBase + FilesPrefix}
}

// holders returns the seqs of the members that hold a live file at path, through the core.
func (w *poolWrites) holders(path string) []int {
	w.t.Helper()
	var out []int
	for _, m := range w.members {
		for _, f := range asObjects(w.cli("list", m.DirID)["files"]) {
			if f["path"] == path {
				out = append(out, m.Seq)
			}
		}
	}
	sort.Ints(out)
	return out
}

func (w *poolWrites) wantOn(path string, seq int) {
	w.t.Helper()
	if got := w.holders(path); len(got) != 1 || got[0] != seq {
		w.t.Fatalf("%s is live on members %v, want exactly member %d", path, got, seq)
	}
}

func (w *poolWrites) wantNowhere(path string) {
	w.t.Helper()
	if got := w.holders(path); len(got) != 0 {
		w.t.Fatalf("%s is live on members %v, want none", path, got)
	}
}

// memberState is everything live on both members, to prove that a refusal changed nothing.
func (w *poolWrites) memberState() string {
	w.t.Helper()
	var b strings.Builder
	for _, m := range w.members {
		fmt.Fprintln(&b, m.Seq, w.cli("list", m.DirID)["files"], w.cli("browse", m.DirID)["entries"])
	}
	return b.String()
}

// send is one request to the files API of a surface. The admin header is harmless on the user
// listener.
func (w *poolWrites) send(method, url string, body []byte, hdrs map[string]string) (int, map[string]any, http.Header, []byte) {
	w.t.Helper()
	headers := map[string]string{"X-OKDisk-Admin": "1"}
	for k, v := range hdrs {
		headers[k] = v
	}
	resp, raw := w.doReq(method, url, body, headers)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	// No answer about a shared directory may name a member directory.
	for _, m := range w.members {
		if bytes.Contains(raw, []byte(m.DirID)) {
			w.t.Fatalf("%s %s: the answer names member directory %s:\n%s", method, url, m.DirID, raw)
		}
	}
	return resp.StatusCode, out, resp.Header, raw
}

func (w *poolWrites) call(method, url string, payload any) (int, map[string]any, http.Header) {
	w.t.Helper()
	var body []byte
	hdrs := map[string]string{}
	if payload != nil {
		var err error
		if body, err = json.Marshal(payload); err != nil {
			w.t.Fatal(err)
		}
		hdrs["Content-Type"] = "application/json"
	}
	st, res, hdr, _ := w.send(method, url, body, hdrs)
	return st, res, hdr
}

func (w *poolWrites) upload(surface, path, content string, hdrs map[string]string) (int, map[string]any, http.Header) {
	w.t.Helper()
	st, res, hdr, _ := w.send("PUT", surface+w.base+"/files/"+path, []byte(content), hdrs)
	return st, res, hdr
}

func (w *poolWrites) mustUpload(surface, path, content string, seq int) map[string]any {
	w.t.Helper()
	st, res, _ := w.upload(surface, path, content, nil)
	sum := sha256.Sum256([]byte(content))
	if st != 201 || res["id"] != w.id || res["sha256"] != hex.EncodeToString(sum[:]) {
		w.t.Fatalf("upload %s: %d %v", path, st, res)
	}
	w.wantOn(path, seq)
	return res
}

func (w *poolWrites) content(path, want string) {
	w.t.Helper()
	resp, body := w.doReq("GET", w.userBase+w.base+"/files/"+path, nil, nil)
	if resp.StatusCode != 200 || string(body) != want {
		w.t.Fatalf("download %s: %d %q, want %q", path, resp.StatusCode, body, want)
	}
}

// mtimeOf returns the modification time (seconds) in the attrs of a browse entry, 0 if none.
func mtimeOf(entry map[string]any) int64 {
	attrs, _ := entry["attrs"].(map[string]any)
	mtime, _ := attrs["mtime"].(map[string]any)
	sec, _ := mtime["seconds"].(float64)
	return int64(sec)
}

func wantError(t *testing.T, what string, st int, res map[string]any, wantStatus int, wantCode string) {
	t.Helper()
	if st != wantStatus || res["error"] != wantCode {
		t.Fatalf("%s: %d %v, want %d %s", what, st, res, wantStatus, wantCode)
	}
}

func TestPoolUploadsArePlacedByPathOnBothAPIs(t *testing.T) {
	w := newPoolWrites(t)
	s := w.surfaces()
	user, admin := s["user"], s["admin"]

	// Step 3: a sidecar lands with its raw file, whichever member that is.
	w.mustUpload(user, "shoot-a/IMG_2.xmp", "sidecar of IMG_2", 2)
	w.mustUpload(admin, "shoot-a/IMG_1.xmp", "sidecar of IMG_1", 1)
	w.mustUpload(admin, "shoot-a/IMG_2.CR3.xmp", "second sidecar of IMG_2", 2)
	w.mustUpload(user, "shoot-a/IMG_1.JPG", "jpeg of IMG_1", 1)
	// Step 4: a new name in a folder goes to the member holding most of that folder
	// (shoot-a: member 2 holds 3 files, member 1 holds 3; one more sidecar tips it).
	w.mustUpload(user, "shoot-a/IMG_2.pp3", "third sidecar of IMG_2", 2)
	w.mustUpload(user, "shoot-a/IMG_50.CR3", "a new raw file", 2)
	w.mustUpload(admin, "shoot-b/y.bin", "next to x.bin", 2)
	// Step 5: a new folder starts on the member with the most room and stays there, also when
	// the other member gets more room later.
	w.mustUpload(user, "shoot-c/IMG_1.CR3", "first of a new folder", 2)
	w.setAvail(500*testGiB, 80*testGiB)
	w.mustUpload(admin, "shoot-c/IMG_2.CR3", "second of the new folder", 2)
	w.mustUpload(user, "shoot-d/IMG_1.CR3", "another new folder", 1)
	w.setAvail(50*testGiB, 80*testGiB)
	w.mustUpload(user, "shoot-d/IMG_2.CR3", "stays with its folder", 1)
	// The folder that is explicit on member 2 and still empty attracts its first file.
	w.mustUpload(user, "empty/first.bin", "first file of an explicit folder", 2)

	// Step 1: an overwrite stays on the member that holds the path and replaces the content.
	for surface, url := range s {
		w.mustUpload(url, "root.txt", "root from "+surface, 1)
		w.content("root.txt", "root from "+surface)
		w.mustUpload(url, "shoot-b/x.bin", "x from "+surface, 2)
		w.content("shoot-b/x.bin", "x from "+surface)
	}

	// Step 2: a file never appears where a folder is, or below a file, on any member.
	before := w.memberState()
	for surface, url := range s {
		for _, path := range []string{"shoot-a", "empty", "shoot-b", "root.txt/below.bin", "shoot-b/x.bin/below.bin"} {
			st, res, _ := w.upload(url, path, "clash", nil)
			wantError(t, surface+" upload over "+path, st, res, 409, "conflict")
		}
	}
	if after := w.memberState(); after != before {
		t.Fatalf("a refused upload changed a member:\n%s\n%s", before, after)
	}

	// The union listing shows every upload once, and a download finds each file.
	st, list, _ := w.userJSON("GET", w.base+"/browse?path=shoot-a", nil)
	if st != 200 || entrySummary(list) != "file:IMG_1.CR3 file:IMG_1.JPG file:IMG_1.xmp file:IMG_2.CR3 file:IMG_2.CR3.xmp file:IMG_2.pp3 file:IMG_2.xmp file:IMG_50.CR3" {
		t.Fatalf("browse after the uploads: %d %s", st, entrySummary(list))
	}
	w.content("shoot-a/IMG_2.pp3", "third sidecar of IMG_2")
	w.content("shoot-c/IMG_2.CR3", "second of the new folder")
}

func TestPoolUploadOptionsOnBothAPIs(t *testing.T) {
	w := newPoolWrites(t)
	for surface, url := range w.surfaces() {
		dir := "opts-" + surface

		// Idempotency key: the retry is answered from the member that took the upload.
		key := map[string]string{"Idempotency-Key": "key-" + surface}
		st, res, _ := w.upload(url, dir+"/idem.bin", "idempotent", key)
		if st != 201 || res["id"] != w.id {
			t.Fatalf("%s upload with a key: %d %v", surface, st, res)
		}
		holder := w.holders(dir + "/idem.bin")
		st, res, _ = w.upload(url, dir+"/idem.bin", "idempotent", key)
		if st != 200 || res["replayed"] != true || res["id"] != w.id {
			t.Fatalf("%s replay of the key: %d %v", surface, st, res)
		}
		st, res, _ = w.upload(url, dir+"/idem.bin", "other content", key)
		wantError(t, surface+" key reused for other content", st, res, 409, "idempotency_conflict")
		if got := w.holders(dir + "/idem.bin"); fmt.Sprint(got) != fmt.Sprint(holder) || len(got) != 1 {
			t.Fatalf("%s: the keyed upload is on members %v, was %v", surface, got, holder)
		}

		// Absent-only create, with and without a verifier.
		absent := map[string]string{"If-None-Match": "*"}
		st, res, _ = w.upload(url, dir+"/once.bin", "created once", absent)
		if st != 201 || res["id"] != w.id {
			t.Fatalf("%s absent-only create: %d %v", surface, st, res)
		}
		st, res, _ = w.upload(url, dir+"/once.bin", "second try", absent)
		wantError(t, surface+" absent-only create of an existing file", st, res, 412, "precondition_failed")
		w.content(dir+"/once.bin", "created once")
		verified := map[string]string{"If-None-Match": "*", "Idempotency-Key": "verifier-" + surface}
		if st, res, _ = w.upload(url, dir+"/verified.bin", "with a verifier", verified); st != 201 {
			t.Fatalf("%s absent-only create with a verifier: %d %v", surface, st, res)
		}
		if st, res, _ = w.upload(url, dir+"/verified.bin", "with a verifier", verified); st != 200 || res["replayed"] != true {
			t.Fatalf("%s replay of the verifier: %d %v", surface, st, res)
		}
		// A folder at the path, on whichever member, is "exists" for an absent-only create; a
		// file above the path is not a directory.
		st, res, _ = w.upload(url, "shoot-b", "over a folder of member 2", absent)
		wantError(t, surface+" absent-only create over a folder", st, res, 412, "precondition_failed")
		st, res, _ = w.upload(url, "root.txt/below.bin", "below a file", absent)
		wantError(t, surface+" absent-only create below a file", st, res, 409, "not_directory")
		// Without a parent folder anywhere in the pool the core's own answer comes back.
		st, res, _ = w.upload(url, "no-such-folder-"+surface+"/x.bin", "no parent", absent)
		wantError(t, surface+" absent-only create without a parent", st, res, 404, "not_found")

		// Attributes on create.
		attrs := map[string]string{"If-None-Match": "*", "X-OKDisk-Attrs": "416:-1:1700000000000000000"}
		if st, res, _ = w.upload(url, dir+"/attrs.bin", "with attributes", attrs); st != 201 || res["id"] != w.id {
			t.Fatalf("%s create with attributes: %d %v", surface, st, res)
		}
		st, list, _ := w.userJSON("GET", w.base+"/browse?path="+dir, nil)
		var entry map[string]any
		for _, e := range asObjects(list["entries"]) {
			if e["name"] == "attrs.bin" {
				entry = e
			}
		}
		if st != 200 || entry == nil || mtimeOf(entry) != 1700000000 {
			t.Fatalf("%s: attributes of the created file: %d %v", surface, st, entry)
		}

		// Digest check: a body that does not match is refused and nothing is stored.
		st, res, _ = w.upload(url, dir+"/digest.bin", "body", map[string]string{"X-Content-SHA256": strings.Repeat("0", 64)})
		wantError(t, surface+" digest mismatch", st, res, 400, "digest_mismatch")
		w.wantNowhere(dir + "/digest.bin")
		sum := sha256.Sum256([]byte("body"))
		if st, res, _ = w.upload(url, dir+"/digest.bin", "body", map[string]string{"X-Content-SHA256": hex.EncodeToString(sum[:])}); st != 201 {
			t.Fatalf("%s upload with a digest: %d %v", surface, st, res)
		}

		// Offset write, guarded offset write and resize change the file on its member.
		patch := func(path, body string, hdrs map[string]string) (int, map[string]any) {
			st, res, _, _ := w.send("PATCH", url+w.base+"/files/"+path, []byte(body), hdrs)
			return st, res
		}
		w.mustUpload(url, dir+"/patched.bin", "0123456789", w.holders(dir + "/idem.bin")[0])
		member := w.holders(dir + "/patched.bin")[0]
		if st, res := patch(dir+"/patched.bin", "AB", map[string]string{"X-OKDisk-Offset": "4"}); st != 200 || res["size"] != float64(10) {
			t.Fatalf("%s offset write: %d %v", surface, st, res)
		}
		w.content(dir+"/patched.bin", "0123AB6789")
		_, list, _ = w.userJSON("GET", w.base+"/browse?path="+dir, nil)
		var gen float64
		for _, e := range asObjects(list["entries"]) {
			if e["name"] == "patched.bin" {
				gen, _ = e["generation"].(float64)
			}
		}
		if gen <= 0 {
			t.Fatalf("%s: no generation in the listing: %v", surface, list)
		}
		st, res = patch(dir+"/patched.bin", "zz", map[string]string{"X-OKDisk-Offset-If-Generation": fmt.Sprintf("0:%d", int64(gen)+1000)})
		wantError(t, surface+" guarded write with a stale generation", st, res, 412, "precondition_failed")
		if st, res = patch(dir+"/patched.bin", "zz", map[string]string{"X-OKDisk-Offset-If-Generation": fmt.Sprintf("0:%d", int64(gen))}); st != 200 {
			t.Fatalf("%s guarded write: %d %v", surface, st, res)
		}
		w.content(dir+"/patched.bin", "zz23AB6789")
		if st, res = patch(dir+"/patched.bin", "", map[string]string{"X-OKDisk-Size": "4"}); st != 200 || res["size"] != float64(4) {
			t.Fatalf("%s resize: %d %v", surface, st, res)
		}
		w.content(dir+"/patched.bin", "zz23")
		w.wantOn(dir+"/patched.bin", member)
		st, res = patch(dir+"/missing.bin", "x", map[string]string{"X-OKDisk-Offset": "0"})
		wantError(t, surface+" offset write to a missing file", st, res, 404, "not_found")
		st, res = patch("shoot-b", "x", map[string]string{"X-OKDisk-Offset": "0"})
		wantError(t, surface+" offset write to a folder", st, res, 409, "is_directory")
		w.wantNowhere(dir + "/missing.bin")
	}
}

// The core's absent-only create wants the parent folder in the directory it commits to. In a
// pool the folder may live on another member only: it is then created on the member that takes
// the file.
func TestPoolCreateWithAttrsWhenTheParentLivesOnAnotherMember(t *testing.T) {
	w := newPoolWrites(t)
	user := w.userBase
	absent := map[string]string{"If-None-Match": "*"}
	attrs := map[string]string{"If-None-Match": "*", "X-OKDisk-Attrs": "416:-1:1700000000000000000"}
	hasFolder := func(seq int, path string) bool {
		res, err := w.svc.Cli.Run("browse", w.members[seq-1].DirID, path)
		return err == nil && res != nil
	}
	if hasFolder(1, "empty") || hasFolder(1, "shoot-b") {
		t.Fatal("precondition: 'empty' and 'shoot-b' live on member 2 only")
	}

	// Member 2 is full, so new files of its folders spill to member 1, which has neither
	// folder.
	w.setAvail(50*testGiB, pool.DefaultReserveBytes)
	st, res, _ := w.upload(user, "empty/with-attrs.bin", "spilled, with attributes", attrs)
	if st != 201 || res["id"] != w.id {
		t.Fatalf("create with attributes on the member without the parent: %d %v", st, res)
	}
	w.wantOn("empty/with-attrs.bin", 1)
	if st, res, _ = w.upload(user, "shoot-b/absent-only.bin", "spilled, absent only", absent); st != 201 {
		t.Fatalf("absent-only create on the member without the parent: %d %v", st, res)
	}
	w.wantOn("shoot-b/absent-only.bin", 1)
	if !hasFolder(1, "empty") || !hasFolder(1, "shoot-b") {
		t.Fatal("the parent folders must now exist on member 1 too")
	}
	// The folders are still one folder each in the pool.
	_, root, _ := w.userJSON("GET", w.base+"/browse", nil)
	if got := entrySummary(root); got != "folder:empty folder:shoot-a folder:shoot-b file:root.txt" {
		t.Fatalf("pool root after the spills: %s", got)
	}
	_, list, _ := w.userJSON("GET", w.base+"/browse?path=shoot-b", nil)
	if got := entrySummary(list); got != "file:absent-only.bin file:x.bin" {
		t.Fatalf("merged folder after the spill: %s", got)
	}
	w.content("empty/with-attrs.bin", "spilled, with attributes")

	// A stem that lives on member 2 pulls a create there; with room again the parent is there
	// already and nothing else is created.
	w.setAvail(50*testGiB, 80*testGiB)
	if st, res, _ = w.upload(user, "shoot-a/IMG_2.xmp", "sidecar with attributes", attrs); st != 201 {
		t.Fatalf("create with attributes next to its raw file: %d %v", st, res)
	}
	w.wantOn("shoot-a/IMG_2.xmp", 2)
	// The same through the admin mirror, into a folder that only member 1 has.
	if st, res, _ = w.upload(w.adminBase+FilesPrefix, "shoot-a/IMG_1.xmp", "sidecar on member 1", attrs); st != 201 {
		t.Fatalf("create with attributes through the admin mirror: %d %v", st, res)
	}
	w.wantOn("shoot-a/IMG_1.xmp", 1)
}

func TestPoolSpillAndFullOnBothAPIs(t *testing.T) {
	w := newPoolWrites(t)
	full := pool.DefaultReserveBytes // nothing above the reserve
	for surface, url := range w.surfaces() {
		// shoot-b lives on member 2. With member 2 full, the next file of the folder spills.
		w.setAvail(50*testGiB, full)
		w.mustUpload(url, "shoot-b/spill-"+surface+".bin", "spilled", 1)
		// A zero-length file needs no room above the reserve.
		w.mustUpload(url, "shoot-a/IMG_2."+surface, "", 2)

		// An overwrite never moves: 507, and the old content stays where it was.
		before := w.memberState()
		st, res, _ := w.upload(url, "shoot-b/x.bin", "does not fit", nil)
		wantError(t, surface+" overwrite on the full member", st, res, 507, "no_space")
		st, res, _, _ = w.send("PATCH", url+w.base+"/files/shoot-b/x.bin", []byte("zz"), map[string]string{"X-OKDisk-Offset": "0"})
		wantError(t, surface+" offset write on the full member", st, res, 507, "no_space")
		st, res, _ = w.call("POST", url+w.base+"/attrs", map[string]any{"path": "shoot-b/x.bin", "kind": "file", "size": 4})
		wantError(t, surface+" resize on the full member", st, res, 507, "no_space")
		w.wantOn("shoot-b/x.bin", 2)

		// Every member full: 507 for anything new.
		w.setAvail(full, 0)
		for _, path := range []string{"shoot-a/IMG_900.CR3", "brand-new/x.bin", "root-level.bin"} {
			st, res, _ = w.upload(url, path, "no room anywhere", nil)
			wantError(t, surface+" upload of "+path+" with every member full", st, res, 507, "no_space")
			st, res, _ = w.upload(url, path, "no room anywhere", map[string]string{"If-None-Match": "*"})
			wantError(t, surface+" absent-only upload of "+path+" with every member full", st, res, 507, "no_space")
		}
		if after := w.memberState(); after != before {
			t.Fatalf("%s: a 507 wrote something:\n%s\n%s", surface, before, after)
		}
		// What needs no room still works: attributes, a rename, a delete, a new folder, and an
		// absent-only create that finds the file (it writes nothing).
		if st, res, _ = w.call("POST", url+w.base+"/attrs", map[string]any{"path": "shoot-b/x.bin", "kind": "file", "attrs": "416:-1:-1"}); st != 200 {
			t.Fatalf("%s attributes with every member full: %d %v", surface, st, res)
		}
		st, res, _ = w.upload(url, "shoot-b/x.bin", "exists", map[string]string{"If-None-Match": "*"})
		wantError(t, surface+" absent-only create of an existing file on a full member", st, res, 412, "precondition_failed")
		if st, res, _ = w.call("POST", url+w.base+"/folders", map[string]any{"path": "made-while-full-" + surface}); st != 201 {
			t.Fatalf("%s new folder with every member full: %d %v", surface, st, res)
		}
		if st, res, _ = w.call("POST", url+w.base+"/move", map[string]any{"path": "shoot-b/spill-" + surface + ".bin", "new_path": "shoot-b/renamed-" + surface + ".bin"}); st != 200 {
			t.Fatalf("%s rename with every member full: %d %v", surface, st, res)
		}
		if st, res, _ = w.call("DELETE", url+w.base+"/files/shoot-b/renamed-"+surface+".bin", nil); st != 200 {
			t.Fatalf("%s delete with every member full: %d %v", surface, st, res)
		}
	}

	// The replay of an idempotency key needs no room either: it is answered by the member that
	// holds the file, which is full by now.
	w.setAvail(50*testGiB, 80*testGiB)
	key := map[string]string{"Idempotency-Key": "before-full"}
	if st, res, _ := w.upload(w.userBase, "shoot-b/keyed.bin", "keyed", key); st != 201 {
		t.Fatalf("keyed upload: %d %v", st, res)
	}
	w.wantOn("shoot-b/keyed.bin", 2)
	w.setAvail(50*testGiB, 0)
	if st, res, _ := w.upload(w.userBase, "shoot-b/keyed.bin", "keyed", key); st != 200 || res["replayed"] != true {
		t.Fatalf("replay of the key on a member that is full now: %d %v", st, res)
	}
	st, res, _ := w.upload(w.userBase, "shoot-b/keyed.bin", "a new version", nil)
	wantError(t, "overwrite of the keyed file on the full member", st, res, 507, "no_space")
	w.wantOn("shoot-b/keyed.bin", 2)
}

func TestPoolWritesWithOneStoreOfflineOnBothAPIs(t *testing.T) {
	w := newPoolWrites(t)
	if err := os.Rename(w.storeB, w.storeB+".away"); err != nil { // the store of member 2
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Rename(w.storeB+".away", w.storeB) })
	before := fmt.Sprint(w.cli("list", w.members[0].DirID)["files"])

	unavailable := func(what string, st int, res map[string]any, hdr http.Header) {
		t.Helper()
		if st != 503 || res["error"] != "replica_unavailable" || hdr.Get("Retry-After") != "30" {
			t.Fatalf("%s: %d %v Retry-After=%q, want 503 replica_unavailable with Retry-After", what, st, res, hdr.Get("Retry-After"))
		}
	}
	for surface, url := range w.surfaces() {
		// A path that exists on the offline member: 503 with Retry-After, whatever the upload
		// option, and it is written nowhere else.
		for _, path := range []string{"shoot-b/x.bin", "shoot-a/IMG_2.CR3"} {
			for _, hdrs := range []map[string]string{nil, {"If-None-Match": "*"}, {"Idempotency-Key": "k-" + surface}, {"If-None-Match": "*", "X-OKDisk-Attrs": "416:-1:-1"}} {
				st, res, hdr := w.upload(url, path, "must not land on the other disk", hdrs)
				unavailable(fmt.Sprintf("%s upload of %s %v", surface, path, hdrs), st, res, hdr)
			}
			st, res, hdr, _ := w.send("PATCH", url+w.base+"/files/"+path, []byte("zz"), map[string]string{"X-OKDisk-Offset": "0"})
			unavailable(surface+" offset write to "+path, st, res, hdr)
			st, res, hdr = w.call("DELETE", url+w.base+"/files/"+path, nil)
			unavailable(surface+" delete of "+path, st, res, hdr)
			st, res, hdr = w.call("POST", url+w.base+"/move", map[string]any{"path": path, "new_path": "moved-" + surface + ".bin"})
			unavailable(surface+" move of "+path, st, res, hdr)
			st, res, hdr = w.call("POST", url+w.base+"/move", map[string]any{"path": "root.txt", "new_path": path})
			unavailable(surface+" move onto "+path, st, res, hdr)
			st, res, hdr = w.call("POST", url+w.base+"/attrs", map[string]any{"path": path, "kind": "file", "attrs": "416:-1:-1"})
			unavailable(surface+" attributes of "+path, st, res, hdr)
		}
		// The explicit row of the folder "empty" is on the offline member.
		st, res, hdr := w.call("POST", url+w.base+"/attrs", map[string]any{"path": "empty", "kind": "folder", "attrs": "448:-1:-1"})
		unavailable(surface+" attributes of a folder on the offline member", st, res, hdr)
		// Clashes are seen through the offline member's index rows.
		st, res, _ = w.call("POST", url+w.base+"/folders", map[string]any{"path": "shoot-b"})
		wantError(t, surface+" folder that exists on the offline member", st, res, 409, "exists")
		st, res, _ = w.call("POST", url+w.base+"/folders", map[string]any{"path": "shoot-b/x.bin"})
		wantError(t, surface+" folder over a file of the offline member", st, res, 409, "exists")
		st, res, _ = w.upload(url, "shoot-b", "a file over a folder of the offline member", nil)
		wantError(t, surface+" file over a folder of the offline member", st, res, 409, "conflict")
		st, res, _ = w.upload(url, "shoot-b/x.bin/below.bin", "below a file of the offline member", nil)
		wantError(t, surface+" file below a file of the offline member", st, res, 409, "conflict")
	}
	if after := fmt.Sprint(w.cli("list", w.members[0].DirID)["files"]); after != before {
		t.Fatalf("a refused write reached the online member:\n%s\n%s", before, after)
	}

	// New paths keep working on both surfaces, also into folders that so far live on the
	// offline disk only and next to a raw file that is offline.
	for surface, url := range w.surfaces() {
		w.mustUpload(url, "fresh-"+surface+".bin", "fresh", 1)
		w.mustUpload(url, "shoot-b/new-"+surface+".bin", "new while offline", 1)
		w.mustUpload(url, "shoot-a/IMG_2."+surface, "sidecar while its raw is offline", 1)
		if st, res, _ := w.upload(url, "empty/absent-"+surface+".bin", "absent only", map[string]string{"If-None-Match": "*"}); st != 201 {
			t.Fatalf("%s absent-only create into a folder of the offline member: %d %v", surface, st, res)
		}
		w.wantOn("empty/absent-"+surface+".bin", 1)
		if st, res, _ := w.call("POST", url+w.base+"/folders", map[string]any{"path": "made-offline-" + surface}); st != 201 {
			t.Fatalf("%s new folder with a store offline: %d %v", surface, st, res)
		}
		// Files on the member that is there are changed as usual.
		w.mustUpload(url, "root.txt", "root, changed while offline by "+surface, 1)
		if st, res, _ := w.call("POST", url+w.base+"/move", map[string]any{"path": "fresh-" + surface + ".bin", "new_path": "shoot-b/fresh-" + surface + ".bin"}); st != 200 {
			t.Fatalf("%s move on the online member: %d %v", surface, st, res)
		}
		if st, res, _ := w.call("DELETE", url+w.base+"/files/shoot-b/fresh-"+surface+".bin", nil); st != 200 {
			t.Fatalf("%s delete on the online member: %d %v", surface, st, res)
		}
	}

	if err := os.Rename(w.storeB+".away", w.storeB); err != nil {
		t.Fatal(err)
	}
	w.wantOn("shoot-b/x.bin", 2)
	w.content("shoot-b/x.bin", "two:shoot-b/x.bin")
	w.content("shoot-a/IMG_2.CR3", "two:shoot-a/IMG_2.CR3")
	w.content("shoot-b/new-user.bin", "new while offline")
}

func TestPoolFileOperationsOnBothAPIs(t *testing.T) {
	w := newPoolWrites(t)
	for surface, url := range w.surfaces() {
		api := url + w.base
		d := "ops-" + surface // files of this round

		// Delete: one bin item on the member that holds the file.
		w.mustUpload(url, "shoot-b/"+d+".bin", "to be deleted", 2)
		st, res, _ := w.call("DELETE", api+"/files/shoot-b/"+d+".bin", nil)
		if st != 200 || res["trash_id"] == nil {
			t.Fatalf("%s delete: %d %v", surface, st, res)
		}
		w.wantNowhere("shoot-b/" + d + ".bin")
		st, res, _ = w.call("DELETE", api+"/files/shoot-b/"+d+".bin", nil)
		wantError(t, surface+" delete of a missing file", st, res, 404, "not_found")
		st, res, _ = w.call("DELETE", api+"/files/shoot-b", nil)
		wantError(t, surface+" file delete of a folder", st, res, 404, "not_found")

		// Move: a rename inside the member, also into a folder the member does not have yet.
		w.mustUpload(url, "shoot-b/"+d+"-a.bin", "moves around", 2)
		st, res, _ = w.call("POST", api+"/move", map[string]any{"path": "shoot-b/" + d + "-a.bin", "new_path": "shoot-b/" + d + "-b.bin"})
		if st != 200 || res["kind"] != "file" || res["new_path"] != "shoot-b/"+d+"-b.bin" {
			t.Fatalf("%s rename: %d %v", surface, st, res)
		}
		w.wantOn("shoot-b/"+d+"-b.bin", 2)
		w.mustUpload(url, d+"-only-on-1/keep.bin", "makes a folder on member 1", 2) // new folder: most room
		w.mustUpload(url, "shoot-a/IMG_1."+d, "a file of member 1", 1)
		st, res, _ = w.call("POST", api+"/move", map[string]any{"path": "shoot-a/IMG_1." + d, "new_path": d + "-only-on-1/moved.bin"})
		if st != 200 {
			t.Fatalf("%s move into a folder of the other member: %d %v", surface, st, res)
		}
		w.wantOn(d+"-only-on-1/moved.bin", 1) // the file keeps its member
		w.content(d+"-only-on-1/moved.bin", "a file of member 1")
		_, list, _ := w.userJSON("GET", w.base+"/browse?path="+d+"-only-on-1", nil)
		if got := entrySummary(list); got != "file:keep.bin file:moved.bin" {
			t.Fatalf("%s: the folder must stay one merged folder: %s", surface, got)
		}
		// Replacing a file on the same member works as in a plain directory.
		st, res, _ = w.call("POST", api+"/move", map[string]any{"path": "shoot-b/" + d + "-b.bin", "new_path": "shoot-b/x.bin"})
		if st != 200 {
			t.Fatalf("%s move over a file on the same member: %d %v", surface, st, res)
		}
		w.content("shoot-b/x.bin", "moves around")
		w.wantOn("shoot-b/x.bin", 2)
		// Replacing a file on another member needs the journal: refused, nothing changes.
		before := w.memberState()
		st, res, _ = w.call("POST", api+"/move", map[string]any{"path": "root.txt", "new_path": "shoot-b/x.bin"})
		wantError(t, surface+" move over a file on another member", st, res, 409, "pool_cross_member_overwrite")
		st, res, _ = w.call("POST", api+"/move", map[string]any{"path": "root.txt", "new_path": "shoot-b"})
		wantError(t, surface+" move over a folder", st, res, 409, "is_directory")
		st, res, _ = w.call("POST", api+"/move", map[string]any{"path": "root.txt", "new_path": "shoot-b/x.bin/below"})
		wantError(t, surface+" move below a file", st, res, 409, "conflict")
		st, res, _ = w.call("POST", api+"/move", map[string]any{"path": "missing.bin", "new_path": "x.bin"})
		wantError(t, surface+" move of a missing file", st, res, 404, "not_found")
		st, res, _ = w.call("POST", api+"/move", map[string]any{"path": "root.txt", "new_path": "no-such-folder/x.bin"})
		wantError(t, surface+" move into a folder that does not exist", st, res, 404, "not_found")
		// A folder source is a folder rename: refused as before.
		st, res, _ = w.call("POST", api+"/move", map[string]any{"path": "shoot-a", "new_path": "shoot-z"})
		wantError(t, surface+" move of a folder", st, res, 403, "pool_read_only")
		if after := w.memberState(); after != before {
			t.Fatalf("%s: a refused move changed a member:\n%s\n%s", surface, before, after)
		}

		// Folder creation: 201; `exists` when any member has a file or folder there.
		st, res, _ = w.call("POST", api+"/folders", map[string]any{"path": d + "-folder", "attrs": "448:-1:1700000000000000000"})
		if st != 201 || res["path"] != d+"-folder" {
			t.Fatalf("%s folder create: %d %v", surface, st, res)
		}
		for _, path := range []string{d + "-folder", "empty", "shoot-a", "shoot-b", d + "-only-on-1", "root.txt", "shoot-b/x.bin"} {
			st, res, _ = w.call("POST", api+"/folders", map[string]any{"path": path})
			wantError(t, surface+" folder create over "+path, st, res, 409, "exists")
		}
		st, res, _ = w.call("POST", api+"/folders", map[string]any{"path": "root.txt/sub"})
		wantError(t, surface+" folder below a file", st, res, 409, "conflict")
		_, root, _ := w.userJSON("GET", w.base+"/browse", nil)
		var made map[string]any
		for _, e := range asObjects(root["entries"]) {
			if e["name"] == d+"-folder" {
				made = e
			}
		}
		if made == nil || made["kind"] != "folder" || mtimeOf(made) != 1700000000 {
			t.Fatalf("%s: the created folder in the listing: %v", surface, made)
		}

		// Attributes: a file on its member; a folder on the member whose row the listing shows.
		st, res, _ = w.call("POST", api+"/attrs", map[string]any{"path": "shoot-b/x.bin", "kind": "file", "attrs": "416:-1:1700000002000000000"})
		if st != 200 {
			t.Fatalf("%s file attributes: %d %v", surface, st, res)
		}
		st, res, _ = w.call("POST", api+"/attrs", map[string]any{"path": "empty", "kind": "folder", "attrs": "448:-1:1700000003000000000"})
		if st != 200 {
			t.Fatalf("%s attributes of an explicit folder: %d %v", surface, st, res)
		}
		st, res, _ = w.call("POST", api+"/attrs", map[string]any{"path": "shoot-b", "kind": "folder", "attrs": "448:-1:1700000004000000000"})
		if st != 200 {
			t.Fatalf("%s attributes of an implied folder: %d %v", surface, st, res)
		}
		_, root, _ = w.userJSON("GET", w.base+"/browse", nil)
		for _, e := range asObjects(root["entries"]) {
			want := map[string]int64{"empty": 1700000003, "shoot-b": 1700000004}[fmt.Sprint(e["name"])]
			if want != 0 && mtimeOf(e) != want {
				t.Fatalf("%s: folder attributes in the listing: %v", surface, e)
			}
		}
		_, list, _ = w.userJSON("GET", w.base+"/browse?path=shoot-b", nil)
		var x map[string]any
		for _, e := range asObjects(list["entries"]) {
			if e["name"] == "x.bin" {
				x = e
			}
		}
		if x == nil || mtimeOf(x) != 1700000002 {
			t.Fatalf("%s: file attributes in the listing: %v", surface, x)
		}
		gen, _ := x["generation"].(float64)
		st, res, _ = w.call("POST", api+"/attrs", map[string]any{"path": "shoot-b/x.bin", "kind": "file", "attrs": "416:-1:-1", "generation": int64(gen) + 1000})
		wantError(t, surface+" attributes with a stale generation", st, res, 412, "not_sync")
		if st, res, _ = w.call("POST", api+"/attrs", map[string]any{"path": "shoot-b/x.bin", "kind": "file", "attrs": "416:-1:-1", "generation": int64(gen)}); st != 200 {
			t.Fatalf("%s attributes with the current generation: %d %v", surface, st, res)
		}
		if st, res, _ = w.call("POST", api+"/attrs", map[string]any{"path": "shoot-b/x.bin", "kind": "file", "size": 5}); st != 200 || res["size"] != float64(5) {
			t.Fatalf("%s resize through attributes: %d %v", surface, st, res)
		}
		w.content("shoot-b/x.bin", "moves")
		for _, body := range []map[string]any{
			{"path": "missing.bin", "kind": "file", "attrs": "416:-1:-1"},
			{"path": "missing", "kind": "folder", "attrs": "448:-1:-1"},
			{"path": "shoot-b", "kind": "file", "attrs": "416:-1:-1"},         // a folder, asked as a file
			{"path": "shoot-b/x.bin", "kind": "folder", "attrs": "448:-1:-1"}, // a file, asked as a folder
		} {
			st, res, _ = w.call("POST", api+"/attrs", body)
			wantError(t, fmt.Sprintf("%s attributes %v", surface, body), st, res, 404, "not_found")
		}

		// Put the fixture back for the other surface.
		w.mustUpload(url, "shoot-b/x.bin", "two:shoot-b/x.bin", 2)
	}
}

func TestPoolFolderAndWholePoolOperationsStayRefused(t *testing.T) {
	w := newPoolWrites(t)
	before := w.memberState()
	for surface, url := range w.surfaces() {
		api := url + w.base
		for _, wr := range []struct {
			method, path string
			body         any
		}{
			{"PATCH", api, map[string]any{"name": "renamed"}},
			{"DELETE", api, nil},
			{"PATCH", api + "/folders", map[string]any{"path": "shoot-a", "new_path": "shoot-z"}},
			{"DELETE", api + "/folders", map[string]any{"path": "shoot-a"}},
			{"DELETE", api + "/folders", map[string]any{"path": "empty"}},
			{"POST", api + "/rmdir", map[string]any{"path": "empty"}},
			{"POST", api + "/move", map[string]any{"path": "shoot-a", "new_path": "shoot-z"}},
			{"POST", api + "/move", map[string]any{"path": "empty", "new_path": "empty2"}},
		} {
			st, res, _ := w.call(wr.method, wr.path, wr.body)
			if st != 403 || res["error"] != "pool_read_only" {
				t.Fatalf("%s %s %s: %d %v, want 403 pool_read_only", surface, wr.method, wr.path, st, res)
			}
		}
		if st, res, _ := w.call("GET", api+"/capacity", nil); st != 501 || res["error"] != "not_supported" {
			t.Fatalf("%s capacity: %d %v", surface, st, res)
		}
		// A member directory is never addressable, whatever the operation.
		for _, m := range w.members {
			mapi := url + "/v1/dirs/" + m.DirID
			for _, wr := range []struct {
				method, path string
				body         any
			}{
				{"POST", mapi + "/folders", map[string]any{"path": "x"}},
				{"POST", mapi + "/move", map[string]any{"path": "root.txt", "new_path": "y"}},
				{"POST", mapi + "/attrs", map[string]any{"path": "root.txt", "kind": "file", "attrs": "416:-1:-1"}},
				{"DELETE", mapi + "/files/root.txt", nil},
			} {
				resp, raw := w.doReq(wr.method, wr.path, mustJSON(t, wr.body), map[string]string{"X-OKDisk-Admin": "1", "Content-Type": "application/json"})
				if resp.StatusCode != 404 {
					t.Fatalf("%s %s on a member id: %d %s, want 404", surface, wr.method, resp.StatusCode, raw)
				}
			}
			resp, raw := w.doReq("PUT", mapi+"/files/direct.bin", []byte("x"), map[string]string{"X-OKDisk-Admin": "1"})
			if resp.StatusCode != 404 {
				t.Fatalf("%s upload to a member id: %d %s, want 404", surface, resp.StatusCode, raw)
			}
		}
	}
	if after := w.memberState(); after != before {
		t.Fatalf("a refused operation changed a member:\n%s\n%s", before, after)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	if v == nil {
		return nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// Uploads of the same new path arriving at the same time on the WebDAV share, the user API and
// the admin mirror must leave exactly one live file, on one member. The three surfaces take the
// same per-pool mutex around the probe and the commit. The probe of the API is made to prefer
// member 2 for a new path while the share's own probe prefers member 1, so without the mutex two
// uploads that both find the path absent would put it on two members.
func TestPoolConcurrentUploadsFromWebDAVAndTheAPIsYieldOneFile(t *testing.T) {
	w := newPoolWrites(t)
	sharePort := freePort(t)
	if st, res := w.adminJSON("PUT", "/api/share", map[string]any{
		"enabled": true, "host": "127.0.0.1", "port": sharePort, "writable": true, "backend": "native",
	}); st != 200 {
		t.Fatalf("enable share: %d %v", st, res)
	}
	share := fmt.Sprintf("http://127.0.0.1:%d", sharePort)
	w.caps.mu.Lock()
	w.caps.preferLast = true
	w.caps.mu.Unlock()

	const paths = 12
	type result struct {
		who  string
		code int
	}
	results := make(chan result, paths*5)
	var wg sync.WaitGroup
	put := func(who, url, body string, hdrs map[string]string) {
		defer wg.Done()
		req, err := http.NewRequest("PUT", url, strings.NewReader(body))
		if err != nil {
			t.Error(err)
			return
		}
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		resp, err := w.client.Do(req)
		if err != nil {
			t.Errorf("%s: %v", who, err)
			return
		}
		_ = resp.Body.Close()
		results <- result{who, resp.StatusCode}
	}
	// Two paths race at a time: five uploads each, within the daemon's transfer budget.
	for i := 0; i < paths; i += 2 {
		for _, name := range []string{fmt.Sprintf("race-%02d.bin", i), fmt.Sprintf("race-%02d.bin", i+1)} {
			wg.Add(5)
			go put("dav", share+"/raw/"+name, "from the share", nil)
			go put("dav", share+"/raw/"+name, "from the share, again", nil)
			go put("user", w.userBase+w.base+"/files/"+name, "from the user API", nil)
			go put("user", w.userBase+w.base+"/files/"+name, "from the user API, absent only", map[string]string{"If-None-Match": "*"})
			go put("admin", w.adminBase+FilesPrefix+w.base+"/files/"+name, "from the admin mirror", map[string]string{"X-OKDisk-Admin": "1"})
		}
		wg.Wait()
	}
	close(results)
	bodies := map[string]bool{"from the share": true, "from the share, again": true, "from the user API": true,
		"from the user API, absent only": true, "from the admin mirror": true}
	used := map[int]int{}
	for i := 0; i < paths; i++ {
		name := fmt.Sprintf("race-%02d.bin", i)
		got := w.holders(name)
		if len(got) != 1 {
			t.Fatalf("%s is live on members %v, want exactly one", name, got)
		}
		used[got[0]]++
		resp, body := w.doReq("GET", share+"/raw/"+name, nil, nil)
		if resp.StatusCode != 200 || !bodies[string(body)] {
			t.Fatalf("GET %s: %d %q", name, resp.StatusCode, body)
		}
	}
	// Every upload was answered as a create, an overwrite or (absent-only) "exists": none saw a
	// half-done state of another.
	for r := range results {
		ok := r.code == 201 || (r.who == "dav" && r.code == 204) || (r.who == "user" && r.code == 412)
		if !ok {
			t.Fatalf("%s upload: %d", r.who, r.code)
		}
	}
	// The listing shows each path once.
	st, root, _ := w.userJSON("GET", w.base+"/browse", nil)
	if n := strings.Count(entrySummary(root), "file:race-"); st != 200 || n != paths {
		t.Fatalf("the listing shows %d race files, want %d: %s", n, paths, entrySummary(root))
	}
	t.Logf("members used by the winners: %v", used)
}
