package dav

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"okdisk/pool"
)

// Folder operations in a shared directory over WebDAV (SHARED-MODE-PLAN.md, Phase 3), against a
// real core. The layout is seedShoot's: member 1 holds eight files of shoot-a, one in
// shoot-a/IMG_1.d, root.txt and the explicit folder "empty" (with a modification time); member 2
// holds the explicit folder shoot-a with IMG_2.CR3, shoot-b/IMG_9.CR3 and top.bin.

// tree returns what a member holds below folder: live files, and explicit or implied folders
// with a trailing slash, through the core.
func (p *poolDAV) tree(seq int) string {
	p.t.Helper()
	var out []string
	var walk func(folder string)
	walk = func(folder string) {
		args := []string{"browse", p.member(seq).DirID}
		if folder != "" {
			args = append(args, folder)
		}
		for _, e := range p.ctl(args...)["entries"].([]any) {
			em := e.(map[string]any)
			path := em["path"].(string)
			if em["kind"] == "folder" {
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

func (p *poolDAV) binItems() int {
	p.t.Helper()
	items, _ := p.ctl("trash-list")["items"].([]any)
	return len(items)
}

func (p *poolDAV) status(method, path string, headers map[string]string) int {
	p.t.Helper()
	resp, _ := p.c.do(method, path, headers, "")
	return resp.StatusCode
}

func (p *poolDAV) want(method, path string, headers map[string]string, want int) {
	p.t.Helper()
	if got := p.status(method, path, headers); got != want {
		p.t.Fatalf("%s %s %v: %d, want %d", method, path, headers, got, want)
	}
}

func (p *poolDAV) listing(path string) string {
	p.t.Helper()
	st, hrefs, body := p.c.hrefs(path, "1")
	if st != 207 {
		p.t.Fatalf("PROPFIND %s: %d\n%s", path, st, body)
	}
	return strings.Join(hrefs, " ")
}

func dest(path string) map[string]string { return map[string]string{"Destination": path} }

func TestPoolWebDAVFolderDelete(t *testing.T) {
	p := newPoolDAV(t, true, true)
	bin := p.binItems()

	p.want("DELETE", "/raw/shoot-a/", map[string]string{"Depth": "0"}, 400)
	p.want("DELETE", "/raw/nowhere/", nil, 404)
	if len(p.src.journal.Ops()) != 0 {
		t.Fatal("a refused DELETE must not be journalled")
	}

	// The folder lives on both members: one folder-delete, and so one bin item, on each.
	p.want("DELETE", "/raw/shoot-a/", nil, 204)
	if got := p.binItems(); got != bin+2 {
		t.Fatalf("bin items: %d -> %d, want one more per member", bin, got)
	}
	if p.tree(1) != "empty/ root.txt" || p.tree(2) != "shoot-b/ shoot-b/IMG_9.CR3 top.bin" {
		t.Fatalf("members after the delete: %q / %q", p.tree(1), p.tree(2))
	}
	if got := p.listing("/raw/"); got != "/raw/ /raw/empty/ /raw/root.txt /raw/shoot-b/ /raw/top.bin" {
		t.Fatalf("pool listing: %s", got)
	}
	p.want("GET", "/raw/shoot-a/IMG_1.CR3", nil, 404)
	p.want("DELETE", "/raw/shoot-a/", nil, 404)
	ops := p.src.journal.Ops()
	if len(ops) != 1 || !ops[0].Done() || ops[0].Kind != pool.OpFolderDelete || len(ops[0].Steps) != 2 || len(ops[0].TrashIDs()) != 2 {
		t.Fatalf("journal: %+v", ops)
	}
	// An explicit empty folder on one member.
	p.want("DELETE", "/raw/empty", nil, 204)
	if p.tree(1) != "root.txt" {
		t.Fatalf("member 1: %q", p.tree(1))
	}
	// The name is free again.
	p.want("MKCOL", "/raw/shoot-a", nil, 201)
	p.put("/raw/shoot-a/new.CR3", "new", 201)
	p.get("/raw/shoot-a/new.CR3", "new")
}

func TestPoolWebDAVFolderDeleteWithOneStoreOffline(t *testing.T) {
	p := newPoolDAV(t, true, true)
	p.offline(1) // member 2: the explicit shoot-a, shoot-a/IMG_2.CR3, shoot-b, top.bin

	// The delete is accepted, and the folder is gone at once: also the part on the disk that is
	// away, which was listed (and answered 503) a moment ago.
	p.want("GET", "/raw/shoot-a/IMG_2.CR3", nil, 503)
	p.want("DELETE", "/raw/shoot-a/", nil, 204)
	if got := p.listing("/raw/"); got != "/raw/ /raw/empty/ /raw/root.txt /raw/shoot-b/ /raw/top.bin" {
		t.Fatalf("listing right after the delete: %s", got)
	}
	for _, path := range []string{"/raw/shoot-a/", "/raw/shoot-a/IMG_2.CR3", "/raw/shoot-a/IMG_1.CR3"} {
		p.want("GET", path, nil, 404)
		p.want("PROPFIND", path, map[string]string{"Depth": "0"}, 404)
	}
	ops := p.src.journal.Ops()
	if len(ops) != 1 || ops[0].Status() != pool.OpWaiting || ops[0].PendingSteps() != 1 {
		t.Fatalf("journal with a member away: %+v", ops)
	}
	// Other files of the member that is away are still listed and still 503.
	p.want("GET", "/raw/top.bin", nil, 503)

	// The name can be used again at once; the new files land on the disk that is there, also a
	// path that still exists, hidden, on the other one.
	p.want("MKCOL", "/raw/shoot-a", nil, 201)
	p.put("/raw/shoot-a/IMG_2.CR3", "second life", 201)
	// (The old file is still in the index of the member that is away, behind the hide filter.)
	if got := p.holders("shoot-a/IMG_2.CR3"); len(got) != 2 {
		t.Fatalf("holders while the delete is pending: %v", got)
	}
	p.get("/raw/shoot-a/IMG_2.CR3", "second life")

	// The store returns: the first request that touches the pool finishes the delete on it,
	// before anything of that store is served.
	p.online(1)
	if got := p.listing("/raw/shoot-a/"); got != "/raw/shoot-a/ /raw/shoot-a/IMG_2.CR3" {
		t.Fatalf("listing after the store returned: %s", got)
	}
	if p.src.journal.HasPending(p.poolID) {
		t.Fatalf("the pending step must have run: %+v", p.src.journal.Ops())
	}
	if p.tree(2) != "shoot-b/ shoot-b/IMG_9.CR3 top.bin" {
		t.Fatalf("member 2 after the replay: %q", p.tree(2))
	}
	p.get("/raw/shoot-a/IMG_2.CR3", "second life")
	p.wantOn("shoot-a/IMG_2.CR3", 1)
	p.get("/raw/top.bin", "two:top.bin")
}

func TestPoolWebDAVFolderMove(t *testing.T) {
	p := newPoolDAV(t, true, true)

	// Refusals first; none of them changes or journals anything.
	before := p.memberFiles()
	p.want("MOVE", "/raw/shoot-a/", map[string]string{"Destination": "/raw/shoot-z/", "Depth": "0"}, 400)
	p.want("MOVE", "/raw/shoot-a/", dest("/raw/nodir/shoot-z/"), 409)
	p.want("MOVE", "/raw/shoot-a/", map[string]string{"Destination": "/raw/shoot-b/", "Overwrite": "F"}, 412)
	p.want("MOVE", "/raw/shoot-a/", map[string]string{"Destination": "/raw/top.bin", "Overwrite": "F"}, 412)
	p.want("MOVE", "/raw/shoot-a/", dest("/raw/root.txt/below/"), 409)
	p.want("MOVE", "/raw/shoot-a/", dest("/raw/shoot-a/inner/"), 403)
	p.want("MOVE", "/raw/nowhere/", dest("/raw/shoot-z/"), 404)
	if after := p.memberFiles(); after != before || len(p.src.journal.Ops()) != 0 {
		t.Fatalf("a refused MOVE changed something:\n%s\njournal %+v", after, p.src.journal.Ops())
	}

	// A folder that lives on both members: one folder-rename on each.
	p.want("MOVE", "/raw/shoot-a/", dest("/raw/shoot-z/"), 201)
	if !strings.Contains(p.tree(1), "shoot-z/IMG_1.CR3") || strings.Contains(p.tree(1), "shoot-a") ||
		!strings.Contains(p.tree(2), "shoot-z/IMG_2.CR3") || strings.Contains(p.tree(2), "shoot-a") {
		t.Fatalf("members after the rename: %q / %q", p.tree(1), p.tree(2))
	}
	p.want("GET", "/raw/shoot-a/IMG_1.CR3", nil, 404)
	p.get("/raw/shoot-z/IMG_1.CR3", "one:shoot-a/IMG_1.CR3")
	p.get("/raw/shoot-z/IMG_2.CR3", "two:shoot-a/IMG_2.CR3")
	p.get("/raw/shoot-z/IMG_1.d/x.bin", "one:shoot-a/IMG_1.d/x.bin")
	// The files did not change member.
	p.wantOn("shoot-z/IMG_1.CR3", 1)
	p.wantOn("shoot-z/IMG_2.CR3", 2)

	// The folder's own modification time lives on its explicit row and travels with it.
	_, _, body := p.c.hrefs("/raw/empty/", "0")
	if !strings.Contains(body, "Tue, 14 Nov 2023 22:13:20 GMT") {
		t.Fatalf("the seeded folder has no modification time:\n%s", body)
	}
	p.want("MOVE", "/raw/empty", dest("/raw/shoot-z/kept"), 201)
	if _, _, body = p.c.hrefs("/raw/shoot-z/kept/", "0"); !strings.Contains(body, "Tue, 14 Nov 2023 22:13:20 GMT") {
		t.Fatalf("the renamed folder lost its modification time:\n%s", body)
	}

	// Overwrite: T (the default) replaces what is at the destination, wherever it lives: a
	// folder of the other member, then a file of the other member.
	bin := p.binItems()
	p.want("MOVE", "/raw/shoot-z/kept", dest("/raw/shoot-b"), 204)
	if got := p.binItems(); got != bin+1 {
		t.Fatalf("the replaced folder must be one bin item on its member: %d -> %d", bin, got)
	}
	p.want("GET", "/raw/shoot-b/IMG_9.CR3", nil, 404)
	p.want("MOVE", "/raw/shoot-b", dest("/raw/top.bin"), 204)
	if got := p.listing("/raw/"); got != "/raw/ /raw/root.txt /raw/shoot-z/ /raw/top.bin/" {
		t.Fatalf("pool listing: %s", got)
	}
	for _, op := range p.src.journal.Ops() {
		if !op.Done() || op.Kind != pool.OpFolderRename || !op.Ordered {
			t.Fatalf("journal entry: %+v", op)
		}
	}
}

func TestPoolWebDAVFolderMoveIsRefusedWithAHolderOffline(t *testing.T) {
	p := newPoolDAV(t, true, true)
	before := p.memberFiles()
	p.offline(1) // member 2 holds part of shoot-a

	resp, _ := p.c.do("MOVE", "/raw/shoot-a/", dest("/raw/shoot-z/"), "")
	if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "30" {
		t.Fatalf("MOVE of a folder with a holder away: %d Retry-After=%q, want 503 with Retry-After", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if len(p.src.journal.Ops()) != 0 {
		t.Fatalf("a refused MOVE must not be journalled: %+v", p.src.journal.Ops())
	}
	// A folder that only the member that is there holds moves normally.
	p.want("MOVE", "/raw/empty", dest("/raw/empty2"), 201)
	p.want("MOVE", "/raw/empty2", dest("/raw/empty"), 201)

	p.online(1)
	if after := p.memberFiles(); after != before {
		t.Fatalf("the refused MOVE changed a member:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if got := p.listing("/raw/"); got != "/raw/ /raw/empty/ /raw/root.txt /raw/shoot-a/ /raw/shoot-b/ /raw/top.bin" {
		t.Fatalf("pool listing: %s", got)
	}
	p.want("MOVE", "/raw/shoot-a/", dest("/raw/shoot-z/"), 201)
}

func TestPoolWebDAVMoveOverAnotherMembersFile(t *testing.T) {
	p := newPoolDAV(t, true, true)
	bin := p.binItems()

	// root.txt is on member 1, top.bin on member 2: bin top.bin there, then move here.
	p.want("MOVE", "/raw/root.txt", map[string]string{"Destination": "/raw/top.bin", "Overwrite": "F"}, 412)
	p.want("MOVE", "/raw/root.txt", dest("/raw/top.bin"), 204)
	p.get("/raw/top.bin", "one:root.txt")
	p.wantOn("top.bin", 1)
	p.wantNowhere("root.txt")
	if got := p.binItems(); got != bin+1 {
		t.Fatalf("the replaced file must be in the bin of its member: %d -> %d", bin, got)
	}
	// Into a folder the source's member does not hold: the parent is created there.
	p.put("/raw/loose.bin", "loose", 201)
	home := p.holders("loose.bin")[0]
	target := "shoot-b/IMG_9.CR3"
	if home == 2 {
		target = "shoot-a/IMG_1.CR3"
	}
	p.want("MOVE", "/raw/loose.bin", dest("/raw/"+target), 204)
	p.get("/raw/"+target, "loose")
	p.wantOn(target, home)

	// A file over a collection: the collection goes into the bin on every member holding it.
	p.put("/raw/plain.bin", "plain", 201)
	p.want("MOVE", "/raw/plain.bin", map[string]string{"Destination": "/raw/shoot-a", "Overwrite": "F"}, 412)
	p.want("MOVE", "/raw/plain.bin", dest("/raw/shoot-a"), 204)
	p.get("/raw/shoot-a", "plain")
	if strings.Contains(p.tree(1), "shoot-a/") || strings.Contains(p.tree(2), "shoot-a/") {
		t.Fatalf("the replaced folder is still on a member: %q / %q", p.tree(1), p.tree(2))
	}
	for _, op := range p.src.journal.Ops() {
		if !op.Done() || op.Kind != pool.OpMoveOverwrite {
			t.Fatalf("journal entry: %+v", op)
		}
	}

	// The member holding the destination is away: 503, and nothing is binned or moved.
	p.put("/raw/again.bin", "again", 201)
	src := p.holders("again.bin")[0]
	other := 3 - src
	p.put("/raw/victim.bin", "victim", 201)
	if p.holders("victim.bin")[0] != other {
		// Place the victim on the other member by hand.
		p.want("DELETE", "/raw/victim.bin", nil, 204)
		p.poolEnv.put(other, "victim.bin", "victim")
	}
	p.offline(other - 1)
	resp, _ := p.c.do("MOVE", "/raw/again.bin", dest("/raw/victim.bin"), "")
	if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "30" {
		t.Fatalf("MOVE over a file on a member that is away: %d", resp.StatusCode)
	}
	p.online(other - 1)
	p.get("/raw/again.bin", "again")
	p.get("/raw/victim.bin", "victim")
}

var errStopped = errors.New("stopped by the test")

func TestPoolWebDAVFolderOperationsResumeAfterAnInterruption(t *testing.T) {
	// The operation stops between its two member commits (as if the daemon had died), once with
	// the first commit recorded and once not. The journal then finishes it: at the next write,
	// or when the reconciler runs.
	for _, point := range []pool.HookPoint{pool.HookAfterCommit, pool.HookAfterRecord} {
		t.Run("rename/"+string(point), func(t *testing.T) {
			p := newPoolDAV(t, true, true)
			fired := false
			p.src.hook = func(pt pool.HookPoint, op *pool.Op, step int) error {
				if pt == point && step == 0 && !fired {
					fired = true
					return errStopped
				}
				return nil
			}
			if got := p.status("MOVE", "/raw/shoot-a/", dest("/raw/shoot-z/")); got != 500 || !fired {
				t.Fatalf("interrupted MOVE: %d (hook fired: %v)", got, fired)
			}
			// Half applied: member 1 renamed, member 2 not; the journal knows.
			if !strings.Contains(p.tree(1), "shoot-z/") || !strings.Contains(p.tree(2), "shoot-a/") {
				t.Fatalf("members at the interruption: %q / %q", p.tree(1), p.tree(2))
			}
			if !p.src.journal.Blocking(p.poolID) {
				t.Fatal("the half-applied rename must be pending in the journal")
			}
			// The next write to the pool completes the rename before it does anything else.
			p.put("/raw/after.bin", "after", 201)
			if p.src.journal.HasPending(p.poolID) {
				t.Fatalf("journal after the next write: %+v", p.src.journal.Ops())
			}
			if strings.Contains(p.tree(1), "shoot-a") || strings.Contains(p.tree(2), "shoot-a") {
				t.Fatalf("members after the replay: %q / %q", p.tree(1), p.tree(2))
			}
			p.get("/raw/shoot-z/IMG_1.CR3", "one:shoot-a/IMG_1.CR3")
			p.get("/raw/shoot-z/IMG_2.CR3", "two:shoot-a/IMG_2.CR3")
			p.want("GET", "/raw/shoot-a/IMG_2.CR3", nil, 404)
		})
		t.Run("delete/"+string(point), func(t *testing.T) {
			p := newPoolDAV(t, true, true)
			fired := false
			p.src.hook = func(pt pool.HookPoint, op *pool.Op, step int) error {
				if pt == point && step == 0 && !fired {
					fired = true
					return errStopped
				}
				return nil
			}
			if got := p.status("DELETE", "/raw/shoot-a/", nil); got != 500 || !fired {
				t.Fatalf("interrupted DELETE: %d (hook fired: %v)", got, fired)
			}
			if strings.Contains(p.tree(1), "shoot-a") || !strings.Contains(p.tree(2), "shoot-a/IMG_2.CR3") {
				t.Fatalf("members at the interruption: %q / %q", p.tree(1), p.tree(2))
			}
			// Hidden already, on both members.
			p.want("GET", "/raw/shoot-a/IMG_2.CR3", nil, 404)
			// The reconciler (the daemon's timer, or its start) finishes it.
			sum := p.src.Engine().Reconcile(context.Background())
			if sum.Pending != 0 || len(sum.Errors) != 0 {
				t.Fatalf("reconcile: %+v", sum)
			}
			if p.tree(2) != "shoot-b/ shoot-b/IMG_9.CR3 top.bin" {
				t.Fatalf("member 2 after the replay: %q", p.tree(2))
			}
			op := p.src.journal.Ops()[0]
			want := pool.ResultApplied
			if point == pool.HookAfterCommit {
				want = pool.ResultAlreadyApplied // the replay found the commit already there
			}
			if op.Steps[0].Result != want || op.Steps[1].Result != pool.ResultApplied {
				t.Fatalf("entry: %+v", op.Steps)
			}
			// Replaying again is a no-op.
			bin := p.binItems()
			p.src.Engine().Reconcile(context.Background())
			if got := p.binItems(); got != bin {
				t.Fatalf("a second replay changed the bin: %d -> %d", bin, got)
			}
		})
	}
}

func TestPoolWebDAVConcurrentFolderOperationsKeepOnePathOnOneMember(t *testing.T) {
	p := newPoolDAV(t, true, true)
	// Uploads into a folder race with a rename of that folder and a delete of another one.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 12; i++ {
			resp, _ := p.c.do("PUT", fmt.Sprintf("/raw/shoot-a/new_%02d.CR3", i), nil, "x")
			if resp.StatusCode != 201 && resp.StatusCode != 409 {
				t.Errorf("PUT during a rename: %d", resp.StatusCode)
			}
		}
	}()
	p.want("MOVE", "/raw/shoot-a/", dest("/raw/shoot-z/"), 201)
	p.want("DELETE", "/raw/shoot-b/", nil, 204)
	<-done
	seen := map[string]int{}
	for _, m := range p.members {
		for _, f := range p.ctl("list", m.DirID)["files"].([]any) {
			path := f.(map[string]any)["path"].(string)
			if prev, dup := seen[path]; dup {
				t.Fatalf("%s is live on members %d and %d", path, prev, m.Seq)
			}
			seen[path] = m.Seq
		}
	}
	if p.src.journal.HasPending(p.poolID) {
		t.Fatalf("pending entries: %+v", p.src.journal.Ops())
	}
}
