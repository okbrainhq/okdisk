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

// Server-side promote against the real okdiskd (linux/SHARED-MODE-PLAN.md, Phase 6): WebDAV MOVE
// and COPY from a shared directory to a plain replicated one over the wire, the transfer route
// of the admin mirror, and a daemon that is killed between "copied and verified" and "source
// deleted".

// newPicks creates the plain replicated directory "picks" (two replicas) next to the shared
// directory "raw" and returns its id.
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

// plainFile returns the sha256 of a live file of a plain directory, "" when it is not there.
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

// onMember reports whether a member holds a live file at path.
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
	h.seedBothMembers()
	raw := testutil.Blob("pick", 300*1024)
	h.req("PUT", "/raw/shoot-a/IMG_9.CR3", 201, wireOpts{Body: raw})
	bin := len(testutil.Slice(h.env.OK("trash-list"), "items"))

	// MOVE of a file from the shared directory to the replicated one: the same bytes at the
	// destination, in two replicas, and the source gone.
	h.transfer("MOVE", "/raw/shoot-a/IMG_9.CR3", "/picks/IMG_9.CR3", 201, nil)
	h.contents("/picks/IMG_9.CR3", raw)
	if got := h.plainFile(picks, "IMG_9.CR3"); got != testutil.SHA256Hex(raw) {
		t.Fatalf("sha256 at the destination: %s, want %s", got, testutil.SHA256Hex(raw))
	}
	h.req("GET", "/raw/shoot-a/IMG_9.CR3", 404, wireOpts{})
	if h.onMember(1, "shoot-a/IMG_9.CR3") || h.onMember(2, "shoot-a/IMG_9.CR3") {
		t.Fatal("the source is still live on a member")
	}
	if got := len(testutil.Slice(h.env.OK("trash-list"), "items")); got != bin+1 {
		t.Fatalf("the source must be one item in the bin: %d, want %d", got, bin+1)
	}
	if st := h.env.DirStatus(picks); testutil.Int(st, "replicas") != 2 || testutil.Str(st, "state") != "ok" {
		t.Fatalf("the destination directory: %v", st)
	}
	for _, s := range h.stores {
		if _, err := os.Stat(h.env.ObjPath(s, testutil.SHA256Hex(raw))); err != nil {
			t.Fatalf("the promoted file has no replica on %s: %v", s, err)
		}
	}

	// COPY keeps the source.
	h.transfer("COPY", "/raw/keep/a.bin", "/picks/a.bin", 201, nil)
	h.contents("/picks/a.bin", []byte("kept one"))
	h.contents("/raw/keep/a.bin", []byte("kept one"))

	// The destination rules of a plain directory: 412 when overwriting is forbidden, 409
	// without a parent collection, 204 when a file is replaced.
	h.transfer("MOVE", "/raw/keep/b.bin", "/picks/a.bin", 412, map[string]string{"Overwrite": "F"})
	h.transfer("MOVE", "/raw/keep/b.bin", "/picks/nodir/b.bin", 409, nil)
	h.contents("/raw/keep/b.bin", []byte("kept two"))
	h.transfer("MOVE", "/raw/keep/b.bin", "/picks/a.bin", 204, nil)
	h.contents("/picks/a.bin", []byte("kept two"))
	h.req("GET", "/raw/keep/b.bin", 404, wireOpts{})

	// A folder spread over both members.
	h.transfer("MOVE", "/raw/shoot-a/", "/picks/shoot-a/", 201, nil)
	h.contents("/picks/shoot-a/IMG_1.CR3", []byte("on member one"))
	h.contents("/picks/shoot-a/IMG_2.CR3", []byte("on member two"))
	h.req("PROPFIND", "/raw/shoot-a/", 404, wireOpts{Headers: map[string]string{"Depth": "0"}})
	if one, two := h.memberTree(1), h.memberTree(2); strings.Contains(one+two, "shoot-a") {
		t.Fatalf("members still hold part of the folder: %q / %q", one, two)
	}
	// The removal of the emptied source folder is the one journalled step.
	if ops := h.journal(); len(ops) != 1 || testutil.Str(ops[0], "kind") != "folder_delete" || testutil.Str(ops[0], "state") != "done" {
		t.Fatalf("journal: %v", ops)
	}

	// The same through the transfer route of the admin mirror, and back into the shared
	// directory through placement.
	st, res := h.admin("POST", "/admin/files/v1/dirs/"+h.poolID+"/transfer", map[string]any{"path": "keep/a.bin", "to_dir": picks, "new_path": "from-api.bin"})
	if st != 200 || res["complete"] != true || testutil.Int(res, "source_deleted") != 1 {
		t.Fatalf("transfer route: %d %v", st, res)
	}
	h.contents("/picks/from-api.bin", []byte("kept one"))
	st, res = h.admin("POST", "/admin/files/v1/dirs/"+picks+"/transfer", map[string]any{"path": "shoot-a", "to_dir": h.poolID, "new_path": "back"})
	if st != 200 || res["complete"] != true || testutil.Int(res, "copied") != 2 {
		t.Fatalf("transfer back into the shared directory: %d %v", st, res)
	}
	h.contents("/raw/back/IMG_1.CR3", []byte("on member one"))
	h.contents("/raw/back/IMG_2.CR3", []byte("on member two"))

	// The X-OkDisk-Group upload header changes the member, not the path: the file goes to the
	// member holding the most files of the group (the lower seq on a tie).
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
		t.Fatalf("the upload did not follow its group: member %d, the group is mostly on member %d", got, groupHome)
	}
	h.contents("/raw/elsewhere/x.CR3", []byte("grouped"))
	h.req("PUT", "/raw/elsewhere/y.CR3", 400, wireOpts{Body: []byte("bad"), Headers: map[string]string{"X-OkDisk-Group": "../back"}})
}

func TestPoolPromoteSurvivesAKilledDaemon(t *testing.T) {
	// The daemon is stopped by its test hook after the copy (and, in the second case, after the
	// copy was read back), then killed with SIGKILL before the source is deleted. Both copies
	// must exist then, and after a restart the same request must finish the move.
	for _, tc := range []struct{ point, surface string }{
		{"promote_after_copy", "webdav"},
		{"promote_after_verify", "webdav"},
		{"promote_after_verify", "api"},
	} {
		t.Run(tc.point+"/"+tc.surface, func(t *testing.T) {
			h := newPoolHarness(t)
			picks := h.newPicks()
			h.seedBothMembers()
			want := testutil.SHA256Hex([]byte("on member one"))
			h.stop()
			marker := filepath.Join(h.env.Root, "paused")
			h.start(fmt.Sprintf("OKDISK_POOL_TEST_PAUSE=%s:1:%s", tc.point, marker))
			h.waitShare()

			apiURL := fmt.Sprintf("http://127.0.0.1:%d/admin/files/v1/dirs/%s/transfer", h.adminPort, h.poolID)
			apiBody, _ := json.Marshal(map[string]any{"path": "shoot-a/IMG_1.CR3", "to_dir": picks, "new_path": "IMG_1.CR3"})
			var hung <-chan struct{}
			if tc.surface == "webdav" {
				hung = pausedRequest(t, "MOVE", h.url("/raw/shoot-a/IMG_1.CR3"), map[string]string{"Destination": h.url("/picks/IMG_1.CR3")}, nil)
			} else {
				hung = pausedRequest(t, "POST", apiURL, map[string]string{"X-OKDisk-Admin": "1", "Content-Type": "application/json"}, apiBody)
			}
			if !testutil.WaitFor(30*time.Second, func() bool { _, err := os.Stat(marker); return err == nil }) {
				raw, _ := os.ReadFile(h.logPath)
				t.Fatalf("the daemon did not reach the pause point:\n%s", raw)
			}
			// Copied, not deleted: the file is on both sides.
			if got := h.plainFile(picks, "IMG_1.CR3"); got != want || !h.onMember(1, "shoot-a/IMG_1.CR3") {
				t.Fatalf("at the pause: destination sha256 %q, source live %v", got, h.onMember(1, "shoot-a/IMG_1.CR3"))
			}

			h.kill()
			<-hung
			h.start()
			h.waitShare()

			// Nothing was lost and nothing is pending: a transfer keeps no journal entry.
			if got := h.plainFile(picks, "IMG_1.CR3"); got != want || !h.onMember(1, "shoot-a/IMG_1.CR3") {
				t.Fatalf("after the restart: destination sha256 %q, source live %v", got, h.onMember(1, "shoot-a/IMG_1.CR3"))
			}
			h.contents("/picks/IMG_1.CR3", []byte("on member one"))
			h.contents("/raw/shoot-a/IMG_1.CR3", []byte("on member one"))
			if ops := h.journal(); len(ops) != 0 {
				t.Fatalf("journal after the restart: %v", ops)
			}
			generation := testutil.Int(h.env.DirStatus(picks), "generation")

			// The same request again finishes the move: the bytes are not written a second time,
			// the source is deleted.
			if tc.surface == "webdav" {
				h.transfer("MOVE", "/raw/shoot-a/IMG_1.CR3", "/picks/IMG_1.CR3", 204, nil)
			} else {
				st, res := h.admin("POST", "/admin/files/v1/dirs/"+h.poolID+"/transfer", json.RawMessage(apiBody))
				if st != 200 || testutil.Int(res, "already_present") != 1 || testutil.Int(res, "copied") != 0 || testutil.Int(res, "source_deleted") != 1 {
					t.Fatalf("retry through the API: %d %v", st, res)
				}
			}
			if got := h.plainFile(picks, "IMG_1.CR3"); got != want || h.onMember(1, "shoot-a/IMG_1.CR3") {
				t.Fatalf("after the retry: destination sha256 %q, source live %v", got, h.onMember(1, "shoot-a/IMG_1.CR3"))
			}
			if got := testutil.Int(h.env.DirStatus(picks), "generation"); got != generation {
				t.Fatalf("the retry committed to the destination again: generation %d -> %d", generation, got)
			}
			h.req("GET", "/raw/shoot-a/IMG_1.CR3", 404, wireOpts{})
			h.contents("/picks/IMG_1.CR3", []byte("on member one"))
			// The rest of the shared directory is untouched and takes writes.
			h.contents("/raw/shoot-a/IMG_2.CR3", []byte("on member two"))
			h.req("PUT", "/raw/keep/c.bin", 201, wireOpts{Body: []byte("after the restart")})
			if !bytes.Equal(h.req("GET", "/raw/keep/a.bin", 200, wireOpts{}).Body, []byte("kept one")) {
				t.Fatal("a file the move was not about changed")
			}
		})
	}
}
