package nativedav

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"okdisk/tests/testutil"
)

// Folder operations of shared directories against the real okdiskd (linux/SHARED-MODE-PLAN.md,
// Phase 3): over the wire, with a store that goes away and returns, and with the daemon killed
// between the member commits of a folder delete and of a folder rename.

// memberTree returns what a member holds, through okdiskctl: live files, and folders with a
// trailing slash.
func (h *poolHarness) memberTree(seq int) string {
	h.t.Helper()
	var out []string
	var walk func(folder string)
	walk = func(folder string) {
		args := []string{"browse", h.members[seq]}
		if folder != "" {
			args = append(args, folder)
		}
		for _, e := range testutil.Slice(h.env.OK(args...), "entries") {
			em := e.(map[string]any)
			path := testutil.Str(em, "path")
			if testutil.Str(em, "kind") == "folder" {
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

// seedBothMembers puts one file of the folder "shoot-a" on each member, straight through the
// core, so the folder spans both disks whatever placement would have chosen.
func (h *poolHarness) seedBothMembers() {
	h.t.Helper()
	h.env.PutOK(h.members[1], "shoot-a/IMG_1.CR3", []byte("on member one"))
	h.env.PutOK(h.members[2], "shoot-a/IMG_2.CR3", []byte("on member two"))
	h.env.PutOK(h.members[1], "keep/a.bin", []byte("kept one"))
	h.env.PutOK(h.members[2], "keep/b.bin", []byte("kept two"))
}

// journal returns the entries of GET /api/pools/ops, newest first.
func (h *poolHarness) journal() []map[string]any {
	h.t.Helper()
	st, doc := h.admin("GET", "/api/pools/ops", nil)
	if st != 200 {
		h.t.Fatalf("GET /api/pools/ops: %d %v", st, doc)
	}
	var out []map[string]any
	for _, e := range testutil.Slice(doc, "ops") {
		out = append(out, e.(map[string]any))
	}
	return out
}

func (h *poolHarness) waitShare() {
	h.t.Helper()
	if !testutil.WaitFor(20*time.Second, func() bool { return testutil.Connectable(h.sharePort) }) {
		raw, _ := os.ReadFile(h.logPath)
		h.t.Fatalf("the WebDAV share did not come up:\n%s", raw)
	}
}

func TestPoolFolderOperationsOverTheWire(t *testing.T) {
	h := newPoolHarness(t)
	h.seedBothMembers()
	move := func(src, dst string, want int, overwrite string) *rawReply {
		t.Helper()
		hdrs := map[string]string{"Destination": h.url(dst)}
		if overwrite != "" {
			hdrs["Overwrite"] = overwrite
		}
		return h.req("MOVE", src, want, wireOpts{Headers: hdrs})
	}

	// MOVE of a collection that spans both members: one folder-rename on each.
	move("/raw/shoot-a/", "/raw/keep/", 412, "F")
	move("/raw/shoot-a/", "/raw/nodir/shoot-z/", 409, "")
	move("/raw/shoot-a/", "/raw/shoot-z/", 201, "")
	h.contents("/raw/shoot-z/IMG_1.CR3", []byte("on member one"))
	h.contents("/raw/shoot-z/IMG_2.CR3", []byte("on member two"))
	h.req("GET", "/raw/shoot-a/IMG_1.CR3", 404, wireOpts{})
	if h.holder("shoot-z/IMG_1.CR3") != 1 || h.holder("shoot-z/IMG_2.CR3") != 2 {
		t.Fatal("a renamed folder's files must stay on their members")
	}
	// A file over a file that lives on the other member.
	move("/raw/shoot-z/IMG_1.CR3", "/raw/shoot-z/IMG_2.CR3", 204, "")
	h.contents("/raw/shoot-z/IMG_2.CR3", []byte("on member one"))
	if h.holder("shoot-z/IMG_2.CR3") != 1 {
		t.Fatal("the moved file must stay on its member")
	}

	// DELETE of a collection with the store of one member away: 204, gone at once, and finished
	// by the daemon when the store is back.
	h.req("DELETE", "/raw/keep/", 400, wireOpts{Headers: map[string]string{"Depth": "0"}})
	away := h.stores[2] + ".away"
	if err := os.Rename(h.stores[2], away); err != nil {
		t.Fatal(err)
	}
	restored := false
	t.Cleanup(func() {
		if !restored {
			_ = os.Rename(away, h.stores[2])
		}
	})
	moved := move("/raw/keep/", "/raw/kept/", 503, "")
	if moved.Header("Retry-After") != "30" {
		t.Fatalf("503 of a folder MOVE without Retry-After: %v", moved.Headers)
	}
	h.req("DELETE", "/raw/keep/", 204, wireOpts{})
	h.req("PROPFIND", "/raw/keep/", 404, wireOpts{Headers: map[string]string{"Depth": "0"}})
	h.req("GET", "/raw/keep/b.bin", 404, wireOpts{})
	listing := h.req("PROPFIND", "/raw/", 207, wireOpts{Headers: map[string]string{"Depth": "1"}})
	if bytes.Contains(listing.Body, []byte("/raw/keep/")) {
		t.Fatalf("the deleted collection is still listed:\n%s", listing.Body)
	}
	if ops := h.journal(); len(ops) == 0 || testutil.Str(ops[0], "state") != "waiting" || testutil.Str(ops[0], "kind") != "folder_delete" {
		t.Fatalf("journal with a member away: %v", ops)
	}
	// The name is free again at once.
	h.req("MKCOL", "/raw/keep", 201, wireOpts{})
	h.req("PUT", "/raw/keep/b.bin", 201, wireOpts{Body: []byte("written while the disk was away")})
	if err := os.Rename(away, h.stores[2]); err != nil {
		t.Fatal(err)
	}
	restored = true
	h.contents("/raw/keep/b.bin", []byte("written while the disk was away"))
	if ops := h.journal(); testutil.Str(ops[0], "state") != "done" {
		t.Fatalf("journal after the store returned: %v", ops[0])
	}
	if strings.Contains(h.memberTree(2), "keep") {
		t.Fatalf("member 2 still holds the deleted folder: %q", h.memberTree(2))
	}
	if h.holder("keep/b.bin") != 1 {
		t.Fatal("the file written while the disk was away must be on member 1")
	}
}

func TestPoolReconcilerTimerFinishesWithoutARequest(t *testing.T) {
	h := newPoolHarness(t)
	h.seedBothMembers()
	h.stop()
	h.start("OKDISK_POOL_RECONCILE_SECONDS=1")
	h.waitShare()

	away := h.stores[2] + ".away"
	if err := os.Rename(h.stores[2], away); err != nil {
		t.Fatal(err)
	}
	h.req("DELETE", "/raw/shoot-a/", 204, wireOpts{})
	if err := os.Rename(away, h.stores[2]); err != nil {
		t.Fatal(err)
	}
	// Nothing is asked of the daemon now; okdiskctl looks at the member directly. The timer
	// finds the store back and runs the pending step. Only the root of the member is read while
	// waiting: a walk into "shoot-a" would race with the very delete it waits for (the folder is
	// listed, then gone when it is opened).
	gone := func() bool {
		for _, e := range testutil.Slice(h.env.OK("browse", h.members[2]), "entries") {
			if testutil.Str(e.(map[string]any), "path") == "shoot-a" {
				return false
			}
		}
		return true
	}
	if !testutil.WaitFor(20*time.Second, gone) {
		raw, _ := os.ReadFile(h.logPath)
		t.Fatalf("the reconciler's timer did not finish the delete: %q\n%s", h.memberTree(2), raw)
	}
}

// pausedRequest sends one request that the daemon will never answer (it stops inside the
// operation) and returns a channel that is closed when the connection ends.
func pausedRequest(t *testing.T, method, url string, headers map[string]string, body []byte) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		req, err := http.NewRequest(method, url, bytes.NewReader(body))
		if err != nil {
			return
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	return done
}

func TestPoolFolderOperationsSurviveAKilledDaemon(t *testing.T) {
	// The daemon is stopped by its test hook between the two member commits of the operation,
	// then killed with SIGKILL: once before the first commit was recorded in the journal, once
	// after. A new daemon on the same directories must complete the operation before it serves
	// anything.
	for _, tc := range []struct {
		op, point string
	}{
		{"delete", "after_commit"},
		{"delete", "after_record"},
		{"rename", "after_commit"},
		{"rename", "after_record"},
	} {
		t.Run(tc.op+"/"+tc.point, func(t *testing.T) {
			h := newPoolHarness(t)
			h.seedBothMembers()
			h.stop()
			marker := filepath.Join(h.env.Root, "paused")
			h.start(fmt.Sprintf("OKDISK_POOL_TEST_PAUSE=%s:1:%s", tc.point, marker))
			h.waitShare()

			var hung <-chan struct{}
			if tc.op == "delete" {
				// Through the admin mirror of the user API.
				hung = pausedRequest(t, "DELETE", fmt.Sprintf("http://127.0.0.1:%d/admin/files/v1/dirs/%s/folders", h.adminPort, h.poolID),
					map[string]string{"X-OKDisk-Admin": "1", "Content-Type": "application/json"}, []byte(`{"path":"shoot-a"}`))
			} else {
				// Through the WebDAV share.
				hung = pausedRequest(t, "MOVE", h.url("/raw/shoot-a/"), map[string]string{"Destination": h.url("/raw/shoot-z/")}, nil)
			}
			if !testutil.WaitFor(30*time.Second, func() bool { _, err := os.Stat(marker); return err == nil }) {
				raw, _ := os.ReadFile(h.logPath)
				t.Fatalf("the daemon did not reach the pause point:\n%s", raw)
			}

			// Exactly one member has taken its commit.
			one, two := h.memberTree(1), h.memberTree(2)
			if tc.op == "delete" {
				if strings.Contains(one, "shoot-a") || !strings.Contains(two, "shoot-a/IMG_2.CR3") {
					t.Fatalf("members at the pause: %q / %q", one, two)
				}
			} else if !strings.Contains(one, "shoot-z/IMG_1.CR3") || !strings.Contains(two, "shoot-a/IMG_2.CR3") || strings.Contains(two, "shoot-z") {
				t.Fatalf("members at the pause: %q / %q", one, two)
			}
			journalFile := filepath.Join(h.env.Root, "service", "pool-ops.json")
			raw, err := os.ReadFile(journalFile)
			if err != nil || !bytes.Contains(raw, []byte(`"pending"`)) {
				t.Fatalf("the journal must hold the pending entry before the kill: %v\n%s", err, raw)
			}
			wantRecorded := tc.point == "after_record"
			if got := bytes.Contains(raw, []byte(`"done"`)); got != wantRecorded {
				t.Fatalf("first step recorded in the journal: %v, want %v\n%s", got, wantRecorded, raw)
			}

			h.kill()
			<-hung
			h.start()
			h.waitShare()

			// The new daemon has completed the operation.
			ops := h.journal()
			if len(ops) != 1 || testutil.Str(ops[0], "state") != "done" {
				t.Fatalf("journal after the restart: %v", ops)
			}
			steps := testutil.Slice(ops[0], "members")
			first, second := steps[0].(map[string]any), steps[1].(map[string]any)
			wantFirst := "applied"
			if tc.point == "after_commit" {
				wantFirst = "already_applied" // the replay found the commit already in place
			}
			if testutil.Str(first, "result") != wantFirst || testutil.Str(second, "result") != "applied" {
				t.Fatalf("how the steps finished: %v / %v", first, second)
			}
			one, two = h.memberTree(1), h.memberTree(2)
			if strings.Contains(one, "shoot-a") || strings.Contains(two, "shoot-a") {
				t.Fatalf("members after the restart: %q / %q", one, two)
			}
			h.req("GET", "/raw/shoot-a/IMG_1.CR3", 404, wireOpts{})
			h.req("GET", "/raw/shoot-a/IMG_2.CR3", 404, wireOpts{})
			if tc.op == "rename" {
				h.contents("/raw/shoot-z/IMG_1.CR3", []byte("on member one"))
				h.contents("/raw/shoot-z/IMG_2.CR3", []byte("on member two"))
				if h.holder("shoot-z/IMG_1.CR3") != 1 || h.holder("shoot-z/IMG_2.CR3") != 2 {
					t.Fatal("the renamed files must be on their members")
				}
			}
			// What the operation was not about is untouched, and the pool takes writes again.
			h.contents("/raw/keep/a.bin", []byte("kept one"))
			h.contents("/raw/keep/b.bin", []byte("kept two"))
			h.req("PUT", "/raw/keep/c.bin", 201, wireOpts{Body: []byte("after the restart")})

			// One more restart replays nothing.
			before := h.memberTree(1) + "|" + h.memberTree(2)
			h.stop()
			h.start()
			h.waitShare()
			if after := h.memberTree(1) + "|" + h.memberTree(2); after != before || testutil.Str(h.journal()[0], "state") != "done" {
				t.Fatalf("a second restart changed something:\n%s\n%s", before, after)
			}
		})
	}
}
