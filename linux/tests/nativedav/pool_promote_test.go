package nativedav

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"okdisk/tests/testutil"
)

// Server-side promote against the real okdiskd: cross-dir WebDAV MOVE/COPY with a shared
// directory returns 405 (after preconditions/locks), plain-to-plain WebDAV MOVE/COPY succeeds,
// POST /admin/files/v1/dirs/<dir>/transfer transfers between shared and plain directories, and
// a daemon killed between copy/verify and source-delete recovers cleanly on retry.

func (h *poolHarness) newPicks() string {
	h.t.Helper()
	st, res := h.admin("POST", "/api/dirs", map[string]any{"name": "picks", "replicas": 2})
	if st != 200 {
		h.t.Fatalf("create the replicated directory: %d %v", st, res)
	}
	id := testutil.Str(res, "id")
	if id == "" {
		id = testutil.Str(testutil.Map(res, "dir"), "id")
	}
	if id == "" {
		h.t.Fatalf("no id in %v", res)
	}
	return id
}

func (h *poolHarness) newPlain(name string) string {
	h.t.Helper()
	st, res := h.admin("POST", "/api/dirs", map[string]any{"name": name, "replicas": 2})
	if st != 200 {
		h.t.Fatalf("create plain directory %s: %d %v", name, st, res)
	}
	id := testutil.Str(res, "id")
	if id == "" {
		id = testutil.Str(testutil.Map(res, "dir"), "id")
	}
	return id
}

func (h *poolHarness) plainFile(dirID, path string) string {
	h.t.Helper()
	for _, f := range testutil.Slice(h.env.OK("list", dirID), "files") {
		fm := f.(map[string]any)
		if testutil.Str(fm, "path") == path {
			return testutil.Str(fm, "sha256")
		}
	}
	return ""
}

func (h *poolHarness) onMember(seq int, path string) bool {
	h.t.Helper()
	for _, f := range testutil.Slice(h.env.OK("list", h.members[seq]), "files") {
		if testutil.Str(f.(map[string]any), "path") == path {
			return true
		}
	}
	return false
}

func (h *poolHarness) transfer(method, src, dst string, want int, headers map[string]string) *rawReply {
	h.t.Helper()
	hdrs := map[string]string{"Destination": h.url(dst)}
	for k, v := range headers {
		hdrs[k] = v
	}
	return h.req(method, src, want, wireOpts{Headers: hdrs})
}

func TestPoolPromoteOverTheWire(t *testing.T) {
	h := newPoolHarness(t)
	picks := h.newPicks()
	plain2 := h.newPlain("plain2")
	h.seedBothMembers()
	raw := testutil.Blob("pick", 300*1024)
	h.req("PUT", "/raw/shoot-a/IMG_9.CR3", 201, wireOpts{Body: raw})

	// WebDAV MOVE/COPY across top-level directories with a shared directory returns 405 + Allow
	// and makes zero mutations.
	for _, tc := range []struct{ method, src, dst string }{
		{"MOVE", "/raw/shoot-a/IMG_9.CR3", "/picks/IMG_9.CR3"},
		{"COPY", "/raw/keep/a.bin", "/picks/a.bin"},
		{"MOVE", "/raw/shoot-a/", "/picks/shoot-a/"},
	} {
		rep := h.transfer(tc.method, tc.src, tc.dst, 405, nil)
		if rep.Headers.Get("Allow") == "" {
			t.Fatalf("%s %s -> %s: 405 without Allow", tc.method, tc.src, tc.dst)
		}
	}
	h.contents("/raw/shoot-a/IMG_9.CR3", raw)
	h.req("GET", "/picks/IMG_9.CR3", 404, wireOpts{})

	// Plain-to-plain WebDAV MOVE/COPY across top-level directories still works.
	h.req("PUT", "/picks/plain.txt", 201, wireOpts{Body: []byte("plain copy")})
	h.transfer("COPY", "/picks/plain.txt", "/plain2/plain.txt", 201, nil)
	h.contents("/plain2/plain.txt", []byte("plain copy"))
	h.transfer("MOVE", "/picks/plain.txt", "/plain2/moved.txt", 201, nil)
	h.req("GET", "/picks/plain.txt", 404, wireOpts{})
	h.contents("/plain2/moved.txt", []byte("plain copy"))
	if got := h.plainFile(plain2, "moved.txt"); got != testutil.SHA256Hex([]byte("plain copy")) {
		t.Fatalf("plain2 moved sha256: %s", got)
	}

	// Shared <-> plain transfer through /admin/files/v1/dirs/<dir>/transfer (the production route).
	bin := len(testutil.Slice(h.env.OK("trash-list"), "items"))
	st, res := h.admin("POST", "/admin/files/v1/dirs/"+h.poolID+"/transfer", map[string]any{
		"path": "shoot-a/IMG_9.CR3", "to_dir": picks, "new_path": "IMG_9.CR3",
	})
	if st != 200 || res["complete"] != true || testutil.Int(res, "source_deleted") != 1 {
		t.Fatalf("transfer pool -> plain: %d %v", st, res)
	}
	h.contents("/picks/IMG_9.CR3", raw)
	if got := h.plainFile(picks, "IMG_9.CR3"); got != testutil.SHA256Hex(raw) {
		t.Fatalf("sha256 at destination: %s, want %s", got, testutil.SHA256Hex(raw))
	}
	h.req("GET", "/raw/shoot-a/IMG_9.CR3", 404, wireOpts{})
	if got := len(testutil.Slice(h.env.OK("trash-list"), "items")); got != bin+1 {
		t.Fatalf("bin items: %d, want %d", got, bin+1)
	}
	for _, s := range h.stores {
		if _, err := os.Stat(h.env.ObjPath(s, testutil.SHA256Hex(raw))); err != nil {
			t.Fatalf("promoted file has no replica on %s: %v", s, err)
		}
	}

	// Folder transfer spread over both members via /transfer, then back into the shared directory.
	st, res = h.admin("POST", "/admin/files/v1/dirs/"+h.poolID+"/transfer", map[string]any{
		"path": "shoot-a", "to_dir": picks, "new_path": "shoot-a",
	})
	if st != 200 || res["complete"] != true || testutil.Int(res, "copied") != 2 {
		t.Fatalf("folder transfer pool -> plain: %d %v", st, res)
	}
	if one, two := h.memberTree(1), h.memberTree(2); strings.Contains(one+two, "shoot-a") {
		t.Fatalf("members still hold part of folder: %q / %q", one, two)
	}
	if ops := h.journal(); len(ops) != 1 || testutil.Str(ops[0], "kind") != "folder_delete" || testutil.Str(ops[0], "state") != "done" {
		t.Fatalf("journal: %v", ops)
	}
	st, res = h.admin("POST", "/admin/files/v1/dirs/"+picks+"/transfer", map[string]any{
		"path": "shoot-a", "to_dir": h.poolID, "new_path": "back",
	})
	if st != 200 || res["complete"] != true || testutil.Int(res, "copied") != 2 {
		t.Fatalf("transfer back into shared directory: %d %v", st, res)
	}
	h.contents("/raw/back/IMG_1.CR3", []byte("on member one"))
	h.contents("/raw/back/IMG_2.CR3", []byte("on member two"))

	// X-OkDisk-Group upload header changes the member, not the path.
	h.req("PUT", "/raw/back/IMG_3.CR3", 201, wireOpts{Body: []byte("third")})
	perMember := map[int]int{}
	for _, p := range []string{"back/IMG_1.CR3", "back/IMG_2.CR3", "back/IMG_3.CR3"} {
		perMember[h.holder(p)]++
	}
	groupHome := 1
	if perMember[2] > perMember[1] {
		groupHome = 2
	}
	h.req("PUT", "/raw/elsewhere/x.CR3", 409, wireOpts{Body: []byte("no parent"), Headers: map[string]string{"X-OkDisk-Group": "back"}})
	h.req("MKCOL", "/raw/elsewhere", 201, wireOpts{})
	h.req("PUT", "/raw/elsewhere/x.CR3", 201, wireOpts{Body: []byte("grouped"), Headers: map[string]string{"X-OkDisk-Group": "back"}})
	if got := h.holder("elsewhere/x.CR3"); got != groupHome {
		t.Fatalf("upload did not follow its group: member %d, want %d", got, groupHome)
	}
	h.contents("/raw/elsewhere/x.CR3", []byte("grouped"))
	h.req("PUT", "/raw/elsewhere/y.CR3", 400, wireOpts{Body: []byte("bad"), Headers: map[string]string{"X-OkDisk-Group": "../back"}})
}

func TestPoolPromoteSurvivesAKilledDaemon(t *testing.T) {
	for _, point := range []string{"promote_after_copy", "promote_after_verify"} {
		t.Run(point+"/api", func(t *testing.T) {
			h := newPoolHarness(t)
			picks := h.newPicks()
			h.seedBothMembers()
			want := testutil.SHA256Hex([]byte("on member one"))
			h.stop()
			marker := filepath.Join(h.env.Root, "paused")
			h.start(fmt.Sprintf("OKDISK_POOL_TEST_PAUSE=%s:1:%s", point, marker))
			h.waitShare()

			apiURL := fmt.Sprintf("http://127.0.0.1:%d/admin/files/v1/dirs/%s/transfer", h.adminPort, h.poolID)
			apiBody, _ := json.Marshal(map[string]any{"path": "shoot-a/IMG_1.CR3", "to_dir": picks, "new_path": "IMG_1.CR3"})
			hung := pausedRequest(t, "POST", apiURL, map[string]string{"X-OKDisk-Admin": "1", "Content-Type": "application/json"}, apiBody)
			if !testutil.WaitFor(30*time.Second, func() bool { _, err := os.Stat(marker); return err == nil }) {
				raw, _ := os.ReadFile(h.logPath)
				t.Fatalf("the daemon did not reach the pause point:\n%s", raw)
			}
			if got := h.plainFile(picks, "IMG_1.CR3"); got != want || !h.onMember(1, "shoot-a/IMG_1.CR3") {
				t.Fatalf("at pause: destination sha256 %q, source live %v", got, h.onMember(1, "shoot-a/IMG_1.CR3"))
			}

			h.kill()
			<-hung
			h.start()
			h.waitShare()

			if got := h.plainFile(picks, "IMG_1.CR3"); got != want || !h.onMember(1, "shoot-a/IMG_1.CR3") {
				t.Fatalf("after restart: destination sha256 %q, source live %v", got, h.onMember(1, "shoot-a/IMG_1.CR3"))
			}
			h.contents("/picks/IMG_1.CR3", []byte("on member one"))
			h.contents("/raw/shoot-a/IMG_1.CR3", []byte("on member one"))
			if ops := h.journal(); len(ops) != 0 {
				t.Fatalf("journal after restart: %v", ops)
			}
			generation := testutil.Int(h.env.DirStatus(picks), "generation")

			st, res := h.admin("POST", "/admin/files/v1/dirs/"+h.poolID+"/transfer", json.RawMessage(apiBody))
			if st != 200 || testutil.Int(res, "already_present") != 1 || testutil.Int(res, "copied") != 0 || testutil.Int(res, "source_deleted") != 1 {
				t.Fatalf("retry through the API: %d %v", st, res)
			}
			if got := h.plainFile(picks, "IMG_1.CR3"); got != want || h.onMember(1, "shoot-a/IMG_1.CR3") {
				t.Fatalf("after retry: destination sha256 %q, source live %v", got, h.onMember(1, "shoot-a/IMG_1.CR3"))
			}
			if got := testutil.Int(h.env.DirStatus(picks), "generation"); got != generation {
				t.Fatalf("retry committed to destination again: generation %d -> %d", generation, got)
			}
			h.req("GET", "/raw/shoot-a/IMG_1.CR3", 404, wireOpts{})
			h.contents("/picks/IMG_1.CR3", []byte("on member one"))
			h.contents("/raw/shoot-a/IMG_2.CR3", []byte("on member two"))
			h.req("PUT", "/raw/keep/c.bin", 201, wireOpts{Body: []byte("after the restart")})
			if !bytes.Equal(h.req("GET", "/raw/keep/a.bin", 200, wireOpts{}).Body, []byte("kept one")) {
				t.Fatal("a file the move was not about changed")
			}
		})
	}
}
