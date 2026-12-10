package nativedav

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"okdisk/tests/testutil"
)

// Whole-pool operations against the real okdiskd (linux/SHARED-MODE-PLAN.md, Phase 4): a shared
// directory is deleted, the daemon is restarted or killed in the middle, and the shared
// directory is restored or deleted permanently afterwards.

// where says where the member directories are according to the core: "live bin", by seq.
func (h *poolHarness) where() string {
	h.t.Helper()
	status := h.env.OK("status")
	at := map[string]string{}
	for key, word := range map[string]string{"dirs": "live", "trashed_dirs": "bin", "purged_dirs": "purged"} {
		for _, d := range testutil.Slice(status, key) {
			at[testutil.Str(d.(map[string]any), "id")] = word
		}
	}
	out := make([]string, 0, 2)
	for _, seq := range []int{1, 2} {
		w := at[h.members[seq]]
		if w == "" {
			w = "absent"
		}
		out = append(out, w)
	}
	return strings.Join(out, " ")
}

// pool returns the entry of GET /api/pools for the harness's shared directory, or nil.
func (h *poolHarness) pool() map[string]any {
	h.t.Helper()
	st, doc := h.admin("GET", "/api/pools", nil)
	if st != 200 {
		h.t.Fatalf("GET /api/pools: %d %v", st, doc)
	}
	for _, e := range testutil.Slice(doc, "pools") {
		if em := e.(map[string]any); testutil.Str(em, "id") == h.poolID {
			return em
		}
	}
	return nil
}

func (h *poolHarness) rootHasPool() bool {
	h.t.Helper()
	resp := h.req("PROPFIND", "/", 207, wireOpts{Headers: map[string]string{"Depth": "1"}})
	return bytes.Contains(resp.Body, []byte("/raw/"))
}

func TestPoolDeleteWithAStoreAwayCompletesAfterARestartAndCanBeRestored(t *testing.T) {
	h := newPoolHarness(t)
	h.seedBothMembers()
	h.contents("/raw/shoot-a/IMG_2.CR3", []byte("on member two"))

	// The store of member 2 goes away; the shared directory is deleted.
	away := h.stores[2] + ".away"
	if err := os.Rename(h.stores[2], away); err != nil {
		t.Fatal(err)
	}
	st, res := h.admin("DELETE", "/admin/files/v1/dirs/"+h.poolID, nil)
	if st != 200 || testutil.Str(res, "state") != "deleted" || testutil.Int(res, "pending_members") != 1 {
		t.Fatalf("delete with a store away: %d %v", st, res)
	}
	// Nothing of it is served from that answer on, over the wire either.
	if h.rootHasPool() {
		t.Fatal("the share still lists the deleted shared directory")
	}
	h.req("GET", "/raw/shoot-a/IMG_1.CR3", 404, wireOpts{})
	h.req("GET", "/raw/shoot-a/IMG_2.CR3", 404, wireOpts{})
	h.req("PUT", "/raw/late.bin", 409, wireOpts{Body: []byte("x")})
	if got := h.where(); got != "bin live" {
		t.Fatalf("members after the delete: %s", got)
	}
	if p := h.pool(); p == nil || testutil.Str(p, "state") != "deleted" || testutil.Int(p, "pending_operations") != 1 {
		t.Fatalf("pool list: %v", p)
	}

	// The daemon is killed while the delete is pending; the store returns while it is down.
	h.kill()
	if err := os.Rename(away, h.stores[2]); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.waitShare()
	// The new daemon deleted the member before it served anything.
	if got := h.where(); got != "bin bin" {
		t.Fatalf("members after the restart: %s", got)
	}
	if h.rootHasPool() {
		t.Fatal("the share lists the deleted shared directory after the restart")
	}
	h.req("GET", "/raw/shoot-a/IMG_2.CR3", 404, wireOpts{})
	if p := h.pool(); p == nil || testutil.Str(p, "state") != "deleted" || testutil.Int(p, "pending_operations") != 0 ||
		testutil.Int(p, "members_in_bin") != 2 {
		t.Fatalf("pool list after the restart: %v", p)
	}
	// One row in the bin, for the shared directory.
	st, bin := h.admin("GET", "/admin/bin", nil)
	rows := testutil.Slice(bin, "items")
	if st != 200 || len(rows) != 1 || testutil.Str(rows[0].(map[string]any), "id") != h.poolID || testutil.Str(rows[0].(map[string]any), "kind") != "dir" {
		t.Fatalf("bin: %d %v", st, bin)
	}

	// Restore it from the bin: everything is back, on the member it was on.
	st, res = h.admin("POST", "/admin/bin/restore", map[string]any{"id": h.poolID})
	if st != 200 || testutil.Str(res, "state") != "live" || testutil.Int(res, "pending_members") != 0 {
		t.Fatalf("restore: %d %v", st, res)
	}
	if got := h.where(); got != "live live" || !h.rootHasPool() {
		t.Fatalf("after the restore: %s", got)
	}
	h.contents("/raw/shoot-a/IMG_1.CR3", []byte("on member one"))
	h.contents("/raw/shoot-a/IMG_2.CR3", []byte("on member two"))
	if h.holder("shoot-a/IMG_1.CR3") != 1 || h.holder("shoot-a/IMG_2.CR3") != 2 {
		t.Fatal("the restored files must be on their members")
	}
	h.req("PUT", "/raw/keep/c.bin", 201, wireOpts{Body: []byte("after the restore")})

	// A restart changes nothing about a restored shared directory.
	h.stop()
	h.start()
	h.waitShare()
	h.contents("/raw/keep/c.bin", []byte("after the restore"))
	if got := h.where(); got != "live live" {
		t.Fatalf("after one more restart: %s", got)
	}
}

func TestPoolDeleteAndPurgeSurviveAKilledDaemon(t *testing.T) {
	h := newPoolHarness(t)
	h.seedBothMembers()
	h.stop()
	// The daemon stops for good after the first member took its `dir-delete`, before the
	// journal says so; then it is killed.
	marker := filepath.Join(h.env.Root, "paused")
	h.start(fmt.Sprintf("OKDISK_POOL_TEST_PAUSE=after_commit:1:%s", marker))
	h.waitShare()
	hung := pausedRequest(t, "POST", fmt.Sprintf("http://127.0.0.1:%d/api/pools/%s/delete", h.adminPort, h.poolID),
		map[string]string{"X-OKDisk-Admin": "1", "Content-Type": "application/json"}, []byte(`{}`))
	if !testutil.WaitFor(30*time.Second, func() bool { _, err := os.Stat(marker); return err == nil }) {
		raw, _ := os.ReadFile(h.logPath)
		t.Fatalf("the daemon did not reach the pause point:\n%s", raw)
	}
	if got := h.where(); got != "bin live" {
		t.Fatalf("members at the pause: %s", got)
	}
	// The registry already says deleted: that write came first.
	raw, err := os.ReadFile(filepath.Join(h.env.Root, "service", "pools.json"))
	if err != nil || !bytes.Contains(raw, []byte(`"state": "deleted"`)) {
		t.Fatalf("the registry before the kill: %v\n%s", err, raw)
	}
	h.kill()
	<-hung
	h.start()
	h.waitShare()

	// The new daemon finished the delete before serving: both members are in the bin, the
	// first one found there (its commit had not been recorded), the second deleted now.
	if got := h.where(); got != "bin bin" {
		t.Fatalf("members after the restart: %s", got)
	}
	if h.rootHasPool() {
		t.Fatal("the share lists a deleted shared directory")
	}
	var del map[string]any
	for _, op := range h.journal() {
		if testutil.Str(op, "kind") == "pool_delete" {
			del = op
		}
	}
	if del == nil || testutil.Str(del, "state") != "done" {
		t.Fatalf("journal after the restart: %v", h.journal())
	}
	steps := testutil.Slice(del, "members")
	if testutil.Str(steps[0].(map[string]any), "result") != "already_applied" || testutil.Str(steps[1].(map[string]any), "result") != "applied" {
		t.Fatalf("how the delete steps finished: %v", steps)
	}

	// Permanent delete, with the daemon killed between the two purges.
	h.stop()
	_ = os.Remove(marker)
	h.start(fmt.Sprintf("OKDISK_POOL_TEST_PAUSE=after_commit:1:%s", marker))
	h.waitShare()
	hung = pausedRequest(t, "POST", fmt.Sprintf("http://127.0.0.1:%d/admin/bin/purge", h.adminPort),
		map[string]string{"X-OKDisk-Admin": "1", "Content-Type": "application/json"}, []byte(fmt.Sprintf(`{"id":%q,"confirm":true}`, h.poolID)))
	if !testutil.WaitFor(30*time.Second, func() bool { _, err := os.Stat(marker); return err == nil }) {
		raw, _ := os.ReadFile(h.logPath)
		t.Fatalf("the daemon did not reach the pause point of the purge:\n%s", raw)
	}
	if got := h.where(); got != "purged bin" {
		t.Fatalf("members at the pause of the purge: %s", got)
	}
	h.kill()
	<-hung
	h.start()
	h.waitShare()
	// The new daemon finished the purge and removed the registry entry.
	if got := h.where(); got != "purged purged" {
		t.Fatalf("members after the purge: %s", got)
	}
	if p := h.pool(); p != nil {
		t.Fatalf("the registry still holds the purged shared directory: %v", p)
	}
	raw, _ = os.ReadFile(filepath.Join(h.env.Root, "service", "pools.json"))
	if bytes.Contains(raw, []byte(h.poolID)) {
		t.Fatalf("pools.json still names the purged shared directory:\n%s", raw)
	}
	st, bin := h.admin("GET", "/admin/bin", nil)
	if st != 200 || len(testutil.Slice(bin, "items")) != 0 {
		t.Fatalf("bin after the purge: %d %v", st, bin)
	}
	// The name is free: a new shared directory of that name works over the wire.
	st, created := h.admin("POST", "/api/dirs", map[string]any{"name": "raw", "mode": "shared"})
	if st != 200 || testutil.Str(created, "id") == h.poolID {
		t.Fatalf("create after the purge: %d %v", st, created)
	}
	h.req("PUT", "/raw/new.bin", 201, wireOpts{Body: []byte("new")})
	h.contents("/raw/new.bin", []byte("new"))
}
