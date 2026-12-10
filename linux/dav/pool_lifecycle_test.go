package dav

import (
	"context"
	"strings"
	"testing"

	"okdisk/pool"
)

// Whole-pool operations as the WebDAV share sees them (linux/SHARED-MODE-PLAN.md, Phase 4): the
// share reads the registry on every request, so a rename, a delete and a restore take effect
// at once; access rules keep naming the pool's id; and a request that was authorised under a
// name the pool no longer has does not write into it.

// life runs a whole-pool operation of the engine under the pool's mutex, like the daemon does.
func (p *poolDAV) life(fn func(e *pool.Engine) (*pool.LifecycleResult, error)) *pool.LifecycleResult {
	p.t.Helper()
	unlock := p.src.Lock(p.poolID)
	defer unlock()
	res, err := fn(p.src.Engine())
	if err != nil {
		p.t.Fatal(err)
	}
	if res.Deferred != nil {
		p.t.Fatalf("deferred: %v", res.Deferred)
	}
	return res
}

func (p *poolDAV) root() string {
	p.t.Helper()
	st, hrefs, body := p.c.hrefs("/", "1")
	if st != 207 {
		p.t.Fatalf("PROPFIND /: %d\n%s", st, body)
	}
	return strings.Join(hrefs, " ")
}

func TestPoolWebDAVRenameDeleteAndRestore(t *testing.T) {
	p := newPoolDAV(t, true, true)
	ctx := context.Background()
	if got := p.root(); got != "/ /docs/ /raw/" {
		t.Fatalf("root: %s", got)
	}

	// Rename: served under the new name at once, gone under the old one.
	res := p.life(func(e *pool.Engine) (*pool.LifecycleResult, error) {
		return e.RenamePool(ctx, p.poolID, "photos", []string{"docs"})
	})
	if res.Pool.Name != "photos" || res.Pending != 0 {
		t.Fatalf("rename: %+v", res)
	}
	if got := p.root(); got != "/ /docs/ /photos/" {
		t.Fatalf("root after the rename: %s", got)
	}
	p.get("/photos/root.txt", "one:root.txt")
	p.want("GET", "/raw/root.txt", nil, 404)
	p.put("/photos/renamed.txt", "x", 201)
	if resp, _ := p.c.do("PUT", "/raw/old-name.txt", nil, "x"); resp.StatusCode == 201 || resp.StatusCode == 204 {
		t.Fatalf("PUT under the old name: %d", resp.StatusCode)
	}
	// The member directories carry the new name.
	want, _ := pool.MemberDirName(p.poolID, 2, "photos")
	if name, _, _ := p.srv.core.DirName(p.member(2).DirID); name != want {
		t.Fatalf("member 2 is named %q, want %q", name, want)
	}

	// Delete: nothing of it is served, on any path, and its name is free.
	p.life(func(e *pool.Engine) (*pool.LifecycleResult, error) { return e.DeletePool(ctx, p.poolID) })
	if got := p.root(); got != "/ /docs/" {
		t.Fatalf("root after the delete: %s", got)
	}
	for _, path := range []string{"/photos/", "/photos/root.txt", "/photos/shoot-b/IMG_9.CR3"} {
		p.want("GET", path, nil, 404)
	}
	if st := p.status("PROPFIND", "/photos/", map[string]string{"Depth": "1"}); st != 404 {
		t.Fatalf("PROPFIND of a deleted pool: %d", st)
	}
	if resp, _ := p.c.do("PUT", "/photos/late.txt", nil, "x"); resp.StatusCode == 201 || resp.StatusCode == 204 {
		t.Fatalf("PUT into a deleted pool: %d", resp.StatusCode)
	}
	p.want("MKCOL", "/photos/late/", nil, 409)

	// Restore: served again, with everything it held.
	p.life(func(e *pool.Engine) (*pool.LifecycleResult, error) {
		return e.RestorePool(ctx, p.poolID, "", []string{"docs"})
	})
	if got := p.root(); got != "/ /docs/ /photos/" {
		t.Fatalf("root after the restore: %s", got)
	}
	p.get("/photos/root.txt", "one:root.txt")
	p.get("/photos/shoot-b/IMG_9.CR3", "two:shoot-b/IMG_9.CR3")
	if strings.Contains(p.memberFiles(), "late") {
		t.Fatal("something was written into a member while the pool was deleted")
	}
	p.put("/photos/after-restore.txt", "x", 201)
}

func TestPoolWebDAVACLFollowsThePoolIDThroughTheLifecycle(t *testing.T) {
	p := newPoolDAV(t, true, true)
	ctx := context.Background()
	acl, err := ParseACL([]ACLRule{{Client: "127.0.0.1", Dir: p.poolID, Access: "rw"}})
	if err != nil {
		t.Fatal(err)
	}
	p.srv.SetPolicy(true, acl)
	p.get("/raw/root.txt", "one:root.txt")
	p.want("GET", "/docs/a.txt", nil, 403)

	// The rule names the id: it applies under the new name without being touched.
	p.life(func(e *pool.Engine) (*pool.LifecycleResult, error) {
		return e.RenamePool(ctx, p.poolID, "photos", []string{"docs"})
	})
	p.get("/photos/root.txt", "one:root.txt")
	p.put("/photos/acl.txt", "x", 201)
	if got := p.root(); got != "/ /photos/" {
		t.Fatalf("root with the pool rule after the rename: %s", got)
	}
	// A deleted pool is not served whatever the rules say; the client keeps no access to it.
	p.life(func(e *pool.Engine) (*pool.LifecycleResult, error) { return e.DeletePool(ctx, p.poolID) })
	if resp, _ := p.c.do("GET", "/photos/root.txt", nil, ""); resp.StatusCode == 200 {
		t.Fatal("a deleted pool was served to a client with a matching rule")
	}
	if st, _, _ := p.c.hrefs("/", "1"); st != 403 {
		t.Fatalf("root with a rule for a deleted pool only: %d", st)
	}
	if resp, _ := p.c.do("PUT", "/photos/late.txt", nil, "x"); resp.StatusCode == 201 || resp.StatusCode == 204 {
		t.Fatalf("PUT into a deleted pool with a matching rule: %d", resp.StatusCode)
	}
	// Restored, the same rule applies again.
	p.life(func(e *pool.Engine) (*pool.LifecycleResult, error) {
		return e.RestorePool(ctx, p.poolID, "", []string{"docs"})
	})
	p.get("/photos/root.txt", "one:root.txt")
	p.put("/photos/acl2.txt", "x", 201)
	// Member ids are never matched, in any state of the pool.
	acl, _ = ParseACL([]ACLRule{{Client: "127.0.0.1", Dir: p.member(1).DirID, Access: "rw"}, {Client: "127.0.0.1", Dir: p.member(2).DirID, Access: "rw"}})
	p.srv.SetPolicy(true, acl)
	p.want("GET", "/photos/root.txt", nil, 403)
	p.want("PUT", "/photos/member-rule.txt", nil, 403)
}

func TestPoolWebDAVRequestsDoNotFollowANameThePoolNoLongerHas(t *testing.T) {
	p := newPoolDAV(t, true, true)
	ctx := context.Background()
	reg, _ := p.src.Snapshot()
	// A request that was authorised while the pool was called "raw" (an upload whose body took
	// a while) and reaches its commit later.
	auth := &reqAuth{pool: reg.Pool(p.poolID), poolTop: "raw"}
	if cur := p.srv.poolCurrent(auth); cur == nil || cur.ID != p.poolID {
		t.Fatal("an unchanged pool must stay current")
	}

	// Renamed in between: the name of the request no longer names the pool.
	p.life(func(e *pool.Engine) (*pool.LifecycleResult, error) {
		return e.RenamePool(ctx, p.poolID, "photos", []string{"docs"})
	})
	if cur := p.srv.poolCurrent(auth); cur != nil {
		t.Fatal("a request under the old name must not be served by the renamed pool")
	}
	if _, st := p.srv.poolBegin(auth); st != 404 {
		t.Fatalf("a write under the old name: %d, want 404", st)
	}
	// A request under the new name is current.
	reg, _ = p.src.Snapshot()
	renamed := &reqAuth{pool: reg.Pool(p.poolID), poolTop: "photos"}
	if cur := p.srv.poolCurrent(renamed); cur == nil || cur.Name != "photos" {
		t.Fatal("a request under the new name must be served")
	}
	// The old name is reused by a plain directory: the old request still does not land anywhere.
	p.ctl("mkdir", "raw", "2")
	if cur := p.srv.poolCurrent(auth); cur != nil {
		t.Fatal("a reused name must not lead back to the pool")
	}
	// Renamed back: the name names the pool again (it was served under it when authorised).
	p.ctl("dir-delete", p.ctl("status")["dirs"].([]any)[2].(map[string]any)["id"].(string))
	p.life(func(e *pool.Engine) (*pool.LifecycleResult, error) {
		return e.RenamePool(ctx, p.poolID, "raw", []string{"docs"})
	})
	if cur := p.srv.poolCurrent(auth); cur == nil {
		t.Fatal("a pool that has its name back is current under it")
	}
	// Deleted: no request is current, whatever its name.
	p.life(func(e *pool.Engine) (*pool.LifecycleResult, error) { return e.DeletePool(ctx, p.poolID) })
	if p.srv.poolCurrent(auth) != nil || p.srv.poolCurrent(renamed) != nil {
		t.Fatal("a deleted pool is never current")
	}
}

func TestPoolWebDAVRestoredPoolWithAMemberStillInTheBinIsReadOnly(t *testing.T) {
	p := newPoolDAV(t, true, true)
	ctx := context.Background()
	p.life(func(e *pool.Engine) (*pool.LifecycleResult, error) { return e.DeletePool(ctx, p.poolID) })
	// The store of member 2 is away when the pool is restored: member 1 comes back, member 2
	// stays in the bin with a pending step.
	p.offline(1)
	res := p.life(func(e *pool.Engine) (*pool.LifecycleResult, error) {
		return e.RestorePool(ctx, p.poolID, "", []string{"docs"})
	})
	if res.Pending != 1 {
		t.Fatalf("restore with member 2 away: %+v", res)
	}
	// Served from the member that is back; what the other one holds is not there yet.
	p.get("/raw/root.txt", "one:root.txt")
	p.want("GET", "/raw/top.bin", nil, 404)
	// No write is taken: a new file could take a path that is live on the member in the bin.
	for _, wr := range []struct {
		method, path string
		headers      map[string]string
		body         string
	}{
		{"PUT", "/raw/top.bin", nil, "x"},
		{"MKCOL", "/raw/newdir/", nil, ""},
		{"DELETE", "/raw/root.txt", nil, ""},
		{"MOVE", "/raw/root.txt", dest("/raw/moved.txt"), ""},
	} {
		resp, _ := p.c.do(wr.method, wr.path, wr.headers, wr.body)
		if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "30" {
			t.Fatalf("%s %s while a member is still in the bin: %d, want 503", wr.method, wr.path, resp.StatusCode)
		}
	}
	// The store returns: the next request restores the member, and the pool is whole; the
	// refused writes left nothing behind.
	p.online(1)
	p.get("/raw/top.bin", "two:top.bin")
	p.get("/raw/root.txt", "one:root.txt")
	p.want("GET", "/raw/moved.txt", nil, 404)
	if st := p.status("PROPFIND", "/raw/newdir/", map[string]string{"Depth": "0"}); st != 404 {
		t.Fatalf("a refused MKCOL left a collection: %d", st)
	}
	p.put("/raw/after.txt", "x", 201)
	if p.src.journal.HasPending(p.poolID) {
		t.Fatal("the restore must be complete")
	}
}
