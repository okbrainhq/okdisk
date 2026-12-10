package dav

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"okdisk/pool"
)

// MOVE and COPY across top-level directories over WebDAV (SHARED-MODE-PLAN.md, Phase 6), against
// a real core. The shared directory "raw" has seedShoot's layout over stores 0 and 1: member 1
// holds eight files of shoot-a, one in shoot-a/IMG_1.d, root.txt and the explicit folder "empty";
// member 2 holds the explicit folder shoot-a with IMG_2.CR3, shoot-b/IMG_9.CR3 and top.bin.
// "picks" is a plain directory with two replicas on two stores of its own (2 and 3), so that a
// store of the shared directory can go away without touching it. "docs" is the plain directory
// of the other pool tests (two replicas on stores 0 and 1).

type promoteDAV struct {
	*poolDAV
	picksID string
}

func newPromoteDAV(t *testing.T, withPools bool) *promoteDAV {
	t.Helper()
	p := newPoolDAV(t, true, withPools)
	var extra []string
	for i := 2; i < 4; i++ {
		s := filepath.Join(p.poolEnv.root, fmt.Sprintf("store-%d", i))
		if err := os.Mkdir(s, 0o700); err != nil {
			t.Fatal(err)
		}
		p.stores = append(p.stores, s)
		id := p.ctl("register", s)["id"].(string)
		p.storeIDs = append(p.storeIDs, id)
		extra = append(extra, id)
	}
	picksID := p.ctl("mkdir", "picks", "2", extra[0], extra[1])["id"].(string)
	return &promoteDAV{poolDAV: p, picksID: picksID}
}

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// plainFiles returns "path:sha256" of every live file of a plain directory, through the core.
func (p *promoteDAV) plainFiles(dirID string) string {
	p.t.Helper()
	var out []string
	for _, f := range p.ctl("list", dirID)["files"].([]any) {
		fm := f.(map[string]any)
		out = append(out, fm["path"].(string)+":"+fm["sha256"].(string))
	}
	return strings.Join(out, " ")
}

// wantPlain checks that a plain directory holds exactly content at path.
func (p *promoteDAV) wantPlain(dirID, path, content string) {
	p.t.Helper()
	if !strings.Contains(" "+p.plainFiles(dirID)+" ", " "+path+":"+sha(content)+" ") {
		p.t.Fatalf("%s is not %q in the plain directory: %s", path, content, p.plainFiles(dirID))
	}
}

// everything is the state of both sides, to prove that a refusal changed nothing.
func (p *promoteDAV) everything() string {
	return p.memberFiles() + "\n--\n" + p.plainFiles(p.picksID) + "\n--\n" + p.plainFiles(p.docsID)
}

func (p *promoteDAV) move(from, to string, headers map[string]string, want int) string {
	p.t.Helper()
	return p.xfer("MOVE", from, to, headers, want)
}

func (p *promoteDAV) copy(from, to string, headers map[string]string, want int) string {
	p.t.Helper()
	return p.xfer("COPY", from, to, headers, want)
}

func (p *promoteDAV) xfer(method, from, to string, headers map[string]string, want int) string {
	p.t.Helper()
	h := map[string]string{"Destination": to}
	for k, v := range headers {
		h[k] = v
	}
	resp, body := p.c.do(method, from, h, "")
	if resp.StatusCode != want {
		p.t.Fatalf("%s %s -> %s %v: %d, want %d\n%s", method, from, to, headers, resp.StatusCode, want, body)
	}
	if resp.StatusCode == 503 && resp.Header.Get("Retry-After") == "" {
		p.t.Fatalf("%s %s -> %s: 503 without Retry-After", method, from, to)
	}
	return body
}

var noOverwrite = map[string]string{"Overwrite": "F"}

func TestPromoteWebDAVFileFromSharedToReplicated(t *testing.T) {
	p := newPromoteDAV(t, true)
	bins := p.binItems()

	// MOVE: the destination holds the same bytes, the source is gone.
	p.move("/raw/shoot-a/IMG_2.CR3", "/picks/IMG_2.CR3", nil, 201)
	p.wantPlain(p.picksID, "IMG_2.CR3", "two:shoot-a/IMG_2.CR3")
	p.wantNowhere("shoot-a/IMG_2.CR3")
	p.get("/picks/IMG_2.CR3", "two:shoot-a/IMG_2.CR3")
	p.want("GET", "/raw/shoot-a/IMG_2.CR3", nil, 404)
	// The source went into the bin of its member: one item, as for a DELETE.
	if got := p.binItems(); got != bins+1 {
		t.Fatalf("bin items: %d, want %d", got, bins+1)
	}
	// The destination has its two replicas as usual: either store alone serves it.
	for _, i := range []int{2, 3} {
		p.offline(i)
		p.get("/picks/IMG_2.CR3", "two:shoot-a/IMG_2.CR3")
		p.online(i)
	}

	// COPY keeps the source.
	p.copy("/raw/root.txt", "/picks/root-copy.txt", nil, 201)
	p.wantPlain(p.picksID, "root-copy.txt", "one:root.txt")
	p.wantOn("root.txt", 1)
	p.get("/raw/root.txt", "one:root.txt")

	// Into a folder of the destination; the modification time travels with the file.
	p.want("MKCOL", "/picks/best", nil, 201)
	if resp, _ := p.c.do("PUT", "/raw/shoot-b/dated.CR3", map[string]string{"X-OC-Mtime": "1700000000"}, "dated"); resp.StatusCode != 201 {
		t.Fatalf("PUT with mtime: %d", resp.StatusCode)
	}
	p.move("/raw/shoot-b/dated.CR3", "/picks/best/dated.CR3", nil, 201)
	if _, body := p.c.do("PROPFIND", "/picks/best/dated.CR3", map[string]string{"Depth": "0"}, ""); !strings.Contains(body, "Tue, 14 Nov 2023 22:13:20 GMT") {
		t.Fatalf("the modification time was lost:\n%s", body)
	}

	// The other way: from the replicated directory into the shared one, through placement. A
	// sidecar lands with its raw file.
	p.put("/picks/IMG_9.xmp", "sidecar of nine", 201)
	p.move("/picks/IMG_9.xmp", "/raw/shoot-b/IMG_9.xmp", nil, 201)
	p.wantOn("shoot-b/IMG_9.xmp", 2)
	p.get("/raw/shoot-b/IMG_9.xmp", "sidecar of nine")
	p.want("GET", "/picks/IMG_9.xmp", nil, 404)

	// Between two plain directories.
	p.move("/docs/a.txt", "/picks/a.txt", nil, 201)
	p.wantPlain(p.picksID, "a.txt", "plain file")
	if p.plainFiles(p.docsID) != "" {
		t.Fatalf("docs must be empty: %s", p.plainFiles(p.docsID))
	}

	// An empty file is a file like any other.
	p.put("/raw/empty.bin", "", 201)
	p.move("/raw/empty.bin", "/picks/empty.bin", nil, 201)
	p.wantPlain(p.picksID, "empty.bin", "")
	p.wantNowhere("empty.bin")
	p.get("/picks/empty.bin", "")

	// A missing source, and a destination that is a top-level directory itself.
	p.move("/raw/nosuch.bin", "/picks/nosuch.bin", nil, 404)
	p.move("/raw/root.txt", "/picks", nil, 403)
	p.move("/raw/root.txt", "/nodir/root.txt", nil, 409)
	p.wantOn("root.txt", 1)
}

func TestPromoteWebDAVFolderSpreadOverTwoMembers(t *testing.T) {
	p := newPromoteDAV(t, true)
	wantFiles := map[string]string{}
	for _, m := range p.members {
		for _, f := range p.ctl("list", m.DirID)["files"].([]any) {
			fm := f.(map[string]any)
			if path := fm["path"].(string); strings.HasPrefix(path, "shoot-a/") {
				wantFiles[path] = fm["sha256"].(string)
			}
		}
	}
	if len(wantFiles) != 9 {
		t.Fatalf("test layout: shoot-a holds %d files", len(wantFiles))
	}
	// An explicit empty folder below the folder travels too.
	p.want("MKCOL", "/raw/shoot-a/empty-sub", nil, 201)

	p.move("/raw/shoot-a", "/picks/shoot-a", nil, 201)

	got := map[string]string{}
	for _, f := range p.ctl("list", p.picksID)["files"].([]any) {
		fm := f.(map[string]any)
		got[fm["path"].(string)] = fm["sha256"].(string)
	}
	if len(got) != len(wantFiles) {
		t.Fatalf("destination holds %d files, want %d: %v", len(got), len(wantFiles), got)
	}
	for path, sum := range wantFiles {
		if got[path] != sum {
			t.Fatalf("%s: sha256 %s at the destination, want %s", path, got[path], sum)
		}
	}
	if l := p.listing("/picks/shoot-a/"); !strings.Contains(l, "/picks/shoot-a/empty-sub/") || !strings.Contains(l, "/picks/shoot-a/IMG_1.d/") {
		t.Fatalf("folders at the destination: %s", l)
	}
	p.get("/picks/shoot-a/IMG_1.d/x.bin", "one:shoot-a/IMG_1.d/x.bin")
	// The source folder is gone on both members; the rest of the shared directory is untouched.
	p.want("PROPFIND", "/raw/shoot-a/", map[string]string{"Depth": "0"}, 404)
	if t1, t2 := p.tree(1), p.tree(2); strings.Contains(t1+t2, "shoot-a") {
		t.Fatalf("members still hold part of the folder: %q / %q", t1, t2)
	}
	p.get("/raw/root.txt", "one:root.txt")
	p.get("/raw/shoot-b/IMG_9.CR3", "two:shoot-b/IMG_9.CR3")

	// COPY of a collection keeps the source; Depth: 0 copies the collection itself only.
	p.copy("/raw/shoot-b", "/picks/b-copy", nil, 201)
	p.wantPlain(p.picksID, "b-copy/IMG_9.CR3", "two:shoot-b/IMG_9.CR3")
	p.wantOn("shoot-b/IMG_9.CR3", 2)
	p.copy("/raw/shoot-b", "/picks/b-shell", map[string]string{"Depth": "0"}, 201)
	if l := p.listing("/picks/b-shell/"); l != "/picks/b-shell/" {
		t.Fatalf("Depth: 0 must copy the collection only: %s", l)
	}
	// MOVE of a collection with Depth: 0 is refused, as inside one directory.
	p.move("/raw/shoot-b", "/picks/b-moved", map[string]string{"Depth": "0"}, 400)
	p.wantOn("shoot-b/IMG_9.CR3", 2)

	// A folder moved back into the shared directory is placed file by file, like uploads: the
	// files of one stem stay together.
	p.move("/picks/shoot-a", "/raw/back", nil, 201)
	stemOn := p.holders("back/IMG_1.CR3")
	if len(stemOn) != 1 {
		t.Fatalf("back/IMG_1.CR3 is live on members %v", stemOn)
	}
	for _, path := range []string{"back/IMG_1.xmp", "back/IMG_1.CR3.xmp", "back/IMG_1"} {
		p.wantOn(path, stemOn[0])
	}
	p.get("/raw/back/IMG_1.d/x.bin", "one:shoot-a/IMG_1.d/x.bin")
	p.want("PROPFIND", "/picks/shoot-a/", map[string]string{"Depth": "0"}, 404)
}

func TestPromoteWebDAVDestinationRules(t *testing.T) {
	p := newPromoteDAV(t, true)
	p.put("/picks/root.txt", "another root", 201)
	p.put("/picks/same.bin", "two:top.bin", 201)
	p.put("/picks/afile", "a file", 201)
	p.want("MKCOL", "/picks/folder", nil, 201)

	refused := func(method, from, to string, headers map[string]string, want int) {
		t.Helper()
		before := p.everything()
		p.xfer(method, from, to, headers, want)
		if after := p.everything(); after != before {
			t.Fatalf("%s %s -> %s (%d) changed something:\n%s\n--\n%s", method, from, to, want, before, after)
		}
	}
	// A file with other content: 412 when overwriting is forbidden.
	refused("MOVE", "/raw/root.txt", "/picks/root.txt", noOverwrite, 412)
	refused("COPY", "/raw/root.txt", "/picks/root.txt", noOverwrite, 412)
	// No parent collection, or a parent that is a file.
	refused("MOVE", "/raw/root.txt", "/picks/nodir/root.txt", nil, 409)
	refused("MOVE", "/raw/root.txt", "/picks/afile/root.txt", nil, 409)
	refused("MOVE", "/raw/shoot-a", "/picks/nodir/shoot-a", nil, 409)
	// File and folder never replace each other across directories.
	refused("MOVE", "/raw/root.txt", "/picks/folder", nil, 409)
	refused("MOVE", "/raw/root.txt", "/picks/folder", noOverwrite, 412)
	refused("COPY", "/raw/root.txt", "/picks/folder", nil, 409)
	refused("MOVE", "/raw/shoot-b", "/picks/afile", nil, 409)
	refused("MOVE", "/raw/shoot-b", "/picks/afile", noOverwrite, 412)
	refused("COPY", "/raw/shoot-b", "/picks/afile", nil, 409)
	// Bad headers.
	refused("MOVE", "/raw/root.txt", "/picks/x.txt", map[string]string{"Overwrite": "maybe"}, 400)
	refused("COPY", "/raw/root.txt", "/picks/x.txt", map[string]string{"Depth": "1"}, 400)

	// With overwriting allowed (the default) the file is replaced: 204.
	p.move("/raw/root.txt", "/picks/root.txt", nil, 204)
	p.wantPlain(p.picksID, "root.txt", "one:root.txt")
	p.wantNowhere("root.txt")

	// The same bytes at the destination are never a conflict, also with Overwrite: F: nothing is
	// written and the source of a MOVE is deleted.
	p.move("/raw/top.bin", "/picks/same.bin", noOverwrite, 204)
	p.wantPlain(p.picksID, "same.bin", "two:top.bin")
	p.wantNowhere("top.bin")

	// A collection merges into a collection that is there; a file in it that differs is kept
	// with Overwrite: F and reported, and replaced without it.
	p.want("MKCOL", "/picks/shoot-b", nil, 201)
	p.put("/picks/shoot-b/IMG_9.CR3", "an older pick", 201)
	p.put("/picks/shoot-b/keep.txt", "already here", 201)
	p.put("/raw/shoot-b/IMG_10.CR3", "ten", 201)
	body := p.move("/raw/shoot-b", "/picks/shoot-b", noOverwrite, 207)
	if !strings.Contains(body, "<D:href>/raw/shoot-b/IMG_9.CR3</D:href><D:status>HTTP/1.1 412 Precondition Failed</D:status>") ||
		strings.Count(body, "<D:response>") != 1 {
		t.Fatalf("207 body must name the one file that stayed:\n%s", body)
	}
	p.wantPlain(p.picksID, "shoot-b/IMG_9.CR3", "an older pick")
	p.wantPlain(p.picksID, "shoot-b/IMG_10.CR3", "ten")
	p.wantPlain(p.picksID, "shoot-b/keep.txt", "already here")
	p.wantOn("shoot-b/IMG_9.CR3", 2)
	p.wantNowhere("shoot-b/IMG_10.CR3")
	// The same request without the header finishes the move.
	p.move("/raw/shoot-b", "/picks/shoot-b", nil, 204)
	p.wantPlain(p.picksID, "shoot-b/IMG_9.CR3", "two:shoot-b/IMG_9.CR3")
	p.wantPlain(p.picksID, "shoot-b/keep.txt", "already here")
	p.want("PROPFIND", "/raw/shoot-b/", map[string]string{"Depth": "0"}, 404)

	// Into a shared directory the one-path-one-member checks apply: below a file of another
	// member, and onto a collection that another member holds.
	p.put("/picks/c.bin", "c", 201)
	refused("COPY", "/picks/c.bin", "/raw/shoot-a/IMG_1.CR3/c.bin", nil, 409)
	refused("COPY", "/picks/c.bin", "/raw/empty", nil, 409)
	refused("COPY", "/picks/c.bin", "/raw/nodir/c.bin", nil, 409)
	// An existing path is replaced where it lives.
	p.copy("/picks/c.bin", "/raw/shoot-a/IMG_10.CR3", nil, 204)
	p.wantOn("shoot-a/IMG_10.CR3", 1)
	p.get("/raw/shoot-a/IMG_10.CR3", "c")
}

func TestPromoteWebDAVSourceOnAnOfflineMember(t *testing.T) {
	p := newPromoteDAV(t, true)
	p.offline(1) // member 2's store
	before := p.plainFiles(p.picksID) + "|" + p.tree(1)

	// A file on the member that is away: 503 with Retry-After, nothing changed on either side.
	p.move("/raw/shoot-a/IMG_2.CR3", "/picks/IMG_2.CR3", nil, 503)
	p.copy("/raw/shoot-a/IMG_2.CR3", "/picks/IMG_2.CR3", nil, 503)
	// A folder with a part on it is refused up front, although most of it could be read.
	p.move("/raw/shoot-a", "/picks/shoot-a", nil, 503)
	p.copy("/raw/shoot-a", "/picks/shoot-a", nil, 503)
	if after := p.plainFiles(p.picksID) + "|" + p.tree(1); after != before {
		t.Fatalf("a refused transfer changed something:\n%s\n--\n%s", before, after)
	}
	if l := p.listing("/picks/"); l != "/picks/" {
		t.Fatalf("nothing may be created at the destination: %s", l)
	}

	// What does not touch the member that is away goes through.
	p.move("/raw/root.txt", "/picks/root.txt", nil, 201)
	p.move("/raw/shoot-a/IMG_1.d", "/picks/IMG_1.d", nil, 201)
	p.wantPlain(p.picksID, "IMG_1.d/x.bin", "one:shoot-a/IMG_1.d/x.bin")

	// Into the shared directory: a path that lives on the member that is away is never written
	// elsewhere; a new path lands on the member that is there.
	p.put("/picks/new.bin", "new", 201)
	p.copy("/picks/new.bin", "/raw/top.bin", nil, 503)
	p.copy("/picks/new.bin", "/raw/new.bin", nil, 201)
	p.wantOn("new.bin", 1)

	// The store is back: everything goes.
	p.online(1)
	p.move("/raw/shoot-a", "/picks/shoot-a", nil, 201)
	p.wantPlain(p.picksID, "shoot-a/IMG_2.CR3", "two:shoot-a/IMG_2.CR3")
	p.want("PROPFIND", "/raw/shoot-a/", map[string]string{"Depth": "0"}, 404)
}

func TestPromoteWebDAVAccessRules(t *testing.T) {
	p := newPromoteDAV(t, true)
	// A file moved back into the shared directory is placed anew: member 1 has the most room.
	p.setAvail(map[int]int64{1: 80 * testGiB, 2: 50 * testGiB})
	setACL := func(rules ...ACLRule) {
		t.Helper()
		acl, err := ParseACL(rules)
		if err != nil {
			t.Fatal(err)
		}
		p.srv.SetPolicy(true, acl)
	}
	rule := func(dir, access string) ACLRule { return ACLRule{Client: "127.0.0.1", Dir: dir, Access: access} }
	check := func(name string, rules []ACLRule, want map[string]int) {
		t.Helper()
		reqs := []struct{ key, method, from, to string }{
			{"copy out", "COPY", "/raw/root.txt", "/picks/acl-copy.txt"},
			{"move out", "MOVE", "/raw/root.txt", "/picks/acl-move.txt"},
			{"copy folder out", "COPY", "/raw/shoot-b", "/picks/acl-b-copy"},
			{"move folder out", "MOVE", "/raw/shoot-b", "/picks/acl-b-move"},
			{"copy in", "COPY", "/picks/seed.txt", "/raw/acl-in-copy.txt"},
			{"move in", "MOVE", "/picks/seed.txt", "/raw/acl-in-move.txt"},
		}
		for _, rq := range reqs {
			st, ok := want[rq.key]
			if !ok {
				st = 403
			}
			setACL(rules...)
			var before string
			if st == 403 {
				p.srv.SetPolicy(true, nil)
				before = p.everything()
				setACL(rules...)
			}
			if got := p.status(rq.method, rq.from, dest(rq.to)); got != st {
				t.Fatalf("%s: %s: %d, want %d", name, rq.key, got, st)
			}
			p.srv.SetPolicy(true, nil)
			if st == 403 {
				if after := p.everything(); after != before {
					t.Fatalf("%s: %s was denied but changed something", name, rq.key)
				}
				continue
			}
			// Undo what an allowed request did, so every case starts from the same state.
			switch rq.key {
			case "copy out":
				p.want("DELETE", rq.to, nil, 204)
			case "move out":
				p.move(rq.to, rq.from, nil, 201)
			case "copy folder out":
				p.want("DELETE", rq.to, nil, 204)
			case "move folder out":
				p.move(rq.to, rq.from, nil, 201)
			case "copy in":
				p.want("DELETE", rq.to, nil, 204)
			case "move in":
				p.move(rq.to, rq.from, nil, 201)
			}
		}
	}
	p.put("/picks/seed.txt", "seed", 201)

	check("read on the source, write on the destination",
		[]ACLRule{rule(p.poolID, "ro"), rule(p.picksID, "rw")},
		map[string]int{"copy out": 201, "copy folder out": 201}) // a MOVE also writes the source
	check("write on the source, read on the destination",
		[]ACLRule{rule(p.poolID, "rw"), rule(p.picksID, "ro")},
		map[string]int{"copy in": 201}) // nothing may be written to picks; moving out of it is a write too
	check("nothing on the source",
		[]ACLRule{rule(p.picksID, "rw")}, map[string]int{})
	check("nothing on the destination",
		[]ACLRule{rule(p.poolID, "rw")}, map[string]int{})
	check("read on both",
		[]ACLRule{rule(p.poolID, "ro"), rule(p.picksID, "ro")}, map[string]int{})
	// Rules naming the member directories are never matched: with them alone the shared
	// directory is closed, as a source and as a destination.
	check("member ids instead of the pool id",
		[]ACLRule{rule(p.member(1).DirID, "rw"), rule(p.member(2).DirID, "rw"), rule(p.picksID, "rw")}, map[string]int{})
	check("write on both",
		[]ACLRule{rule(p.poolID, "rw"), rule(p.picksID, "rw")},
		map[string]int{"copy out": 201, "move out": 201, "copy folder out": 201, "move folder out": 201, "copy in": 201, "move in": 201})

	// Without access rules a read-only share refuses both methods.
	p.srv.SetPolicy(false, nil)
	p.want("MOVE", "/raw/root.txt", dest("/picks/ro.txt"), 405)
	p.want("COPY", "/raw/root.txt", dest("/picks/ro.txt"), 405)
	p.srv.SetPolicy(true, nil)
	p.wantOn("root.txt", 1)
}

var errKilled = errors.New("simulated daemon kill")

func TestPromoteWebDAVKilledBetweenCopyAndDeleteThenRetried(t *testing.T) {
	for _, point := range []pool.TransferPoint{pool.TransferAfterCopy, pool.TransferAfterVerify} {
		for _, headers := range []map[string]string{nil, noOverwrite} {
			p := newPromoteDAV(t, true)
			p.srv.SetTransferHook(func(pt pool.TransferPoint, path string) error {
				if pt == point {
					return errKilled
				}
				return nil
			})
			p.move("/raw/root.txt", "/picks/root.txt", headers, 500)
			// Both copies exist: never neither.
			p.wantPlain(p.picksID, "root.txt", "one:root.txt")
			p.wantOn("root.txt", 1)
			p.get("/raw/root.txt", "one:root.txt")

			// The daemon is back; the same request finishes the move without writing the bytes again.
			p.srv.SetTransferHook(nil)
			p.move("/raw/root.txt", "/picks/root.txt", headers, 204)
			p.wantPlain(p.picksID, "root.txt", "one:root.txt")
			p.wantNowhere("root.txt")
		}
	}

	// A folder, killed after the copy of its third file: every file is on at least one side, and
	// the retry completes the move.
	p := newPromoteDAV(t, true)
	n := 0
	p.srv.SetTransferHook(func(pt pool.TransferPoint, path string) error {
		if pt == pool.TransferAfterCopy {
			if n++; n == 3 {
				return errKilled
			}
		}
		return nil
	})
	want := map[string]string{}
	for _, m := range p.members {
		for _, f := range p.ctl("list", m.DirID)["files"].([]any) {
			fm := f.(map[string]any)
			if path := fm["path"].(string); strings.HasPrefix(path, "shoot-a/") {
				want[path] = fm["sha256"].(string)
			}
		}
	}
	body := p.move("/raw/shoot-a", "/picks/shoot-a", nil, 207)
	if strings.Count(body, " 500 ") != 1 || strings.Count(body, " 424 ") != len(want)-3 {
		t.Fatalf("207 body: one failure and %d resources not tried:\n%s", len(want)-3, body)
	}
	atDst := p.plainFiles(p.picksID)
	both := 0
	for path, sum := range want {
		there := strings.Contains(" "+atDst+" ", " "+path+":"+sum+" ")
		here := len(p.holders(path)) > 0
		if !there && !here {
			t.Fatalf("%s is on neither side", path)
		}
		if there && here {
			both++
		}
	}
	if both != 1 || strings.Count(atDst, "shoot-a/") != 3 {
		t.Fatalf("after the kill: %d files on both sides, destination %s", both, atDst)
	}
	p.srv.SetTransferHook(nil)
	p.move("/raw/shoot-a", "/picks/shoot-a", nil, 204)
	atDst = p.plainFiles(p.picksID)
	for path, sum := range want {
		if !strings.Contains(" "+atDst+" ", " "+path+":"+sum+" ") || len(p.holders(path)) != 0 {
			t.Fatalf("%s after the retry: destination %s, holders %v", path, atDst, p.holders(path))
		}
	}
	p.want("PROPFIND", "/raw/shoot-a/", map[string]string{"Depth": "0"}, 404)
}

// corruptObject overwrites the stored object of content on the given stores, the way a disk
// that returns other bytes would.
func (p *promoteDAV) corruptObject(content string, stores ...int) {
	p.t.Helper()
	sum := sha(content)
	for _, i := range stores {
		path := filepath.Join(p.stores[i], "objects", sum[:2], sum)
		if err := os.Chmod(path, 0o600); err != nil {
			p.t.Fatalf("object of %q on store %d: %v", content, i, err)
		}
		if err := os.WriteFile(path, []byte(strings.Repeat("X", len(content))), 0o600); err != nil {
			p.t.Fatal(err)
		}
	}
}

func TestPromoteWebDAVACopyThatDoesNotReadBackNeverDeletesTheSource(t *testing.T) {
	p := newPromoteDAV(t, true)
	// Both replicas of the copy are damaged after the core committed it and before it is read
	// back.
	p.srv.SetTransferHook(func(pt pool.TransferPoint, path string) error {
		if pt == pool.TransferAfterCopy {
			p.corruptObject("one:root.txt", 2, 3)
		}
		return nil
	})
	resp, _ := p.c.do("MOVE", "/raw/root.txt", dest("/picks/root.txt"), "")
	if resp.StatusCode < 500 {
		t.Fatalf("a copy that does not read back: %d, want a 5xx", resp.StatusCode)
	}
	p.wantOn("root.txt", 1)
	p.get("/raw/root.txt", "one:root.txt")
	// The retry finds the row of the same content at the destination; it does not read back
	// either, so the source stays again.
	p.srv.SetTransferHook(nil)
	if resp, _ = p.c.do("MOVE", "/raw/root.txt", dest("/picks/root.txt"), ""); resp.StatusCode < 500 {
		t.Fatalf("retry over a damaged copy: %d, want a 5xx", resp.StatusCode)
	}
	p.wantOn("root.txt", 1)
	p.get("/raw/root.txt", "one:root.txt")
}

func TestPromoteWebDAVBetweenPlainDirectoriesWithoutPools(t *testing.T) {
	// The standalone okdisk-dav has no shared directories; plain directories transfer the same way.
	p := newPromoteDAV(t, false)
	p.want("MKCOL", "/docs/sub", nil, 201)
	p.put("/docs/sub/b.txt", "bee", 201)
	p.copy("/docs/a.txt", "/picks/a.txt", nil, 201)
	p.wantPlain(p.picksID, "a.txt", "plain file")
	p.wantPlain(p.docsID, "a.txt", "plain file")
	p.move("/docs/sub", "/picks/sub", nil, 201)
	p.wantPlain(p.picksID, "sub/b.txt", "bee")
	p.want("PROPFIND", "/docs/sub/", map[string]string{"Depth": "0"}, 404)
	p.move("/docs/a.txt", "/picks/a.txt", noOverwrite, 204) // the same bytes: just delete the source
	if p.plainFiles(p.docsID) != "" {
		t.Fatalf("docs must be empty: %s", p.plainFiles(p.docsID))
	}
	// A member directory is not a top-level name: nothing can be moved into or out of one.
	p.move("/picks/a.txt", "/.okdisk-pool/x.txt", nil, 409)
	p.wantPlain(p.picksID, "a.txt", "plain file")
}

func TestPromoteWebDAVRespectsLocks(t *testing.T) {
	p := newPromoteDAV(t, true)
	lockBody := `<?xml version="1.0"?><D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockinfo>`
	xml := map[string]string{"Content-Type": "application/xml"}
	p.put("/picks/locked.txt", "locked", 201)
	resp, _ := p.c.do("LOCK", "/picks/locked.txt", xml, lockBody)
	if resp.StatusCode != 200 {
		t.Fatalf("LOCK: %d", resp.StatusCode)
	}
	token := resp.Header.Get("Lock-Token")
	// The destination is locked by somebody else.
	p.move("/raw/root.txt", "/picks/locked.txt", nil, 423)
	p.copy("/raw/root.txt", "/picks/locked.txt", nil, 423)
	p.wantOn("root.txt", 1)
	p.wantPlain(p.picksID, "locked.txt", "locked")
	// With the token it goes through.
	p.move("/raw/root.txt", "/picks/locked.txt", map[string]string{"If": "<" + p.c.base + "/picks/locked.txt> (" + token + ")"}, 204)
	p.wantPlain(p.picksID, "locked.txt", "one:root.txt")
}

func TestPoolWebDAVUploadGroupHeader(t *testing.T) {
	p := newPoolDAV(t, true, true)
	group := func(g string) map[string]string { return map[string]string{pool.GroupHeader: g} }
	putWith := func(path string, h map[string]string, want int) {
		t.Helper()
		if resp, _ := p.c.do("PUT", path, h, "body of "+path); resp.StatusCode != want {
			t.Fatalf("PUT %s %v: %d, want %d", path, h, resp.StatusCode, want)
		}
	}
	// "day-1" starts on member 2, which has the most room.
	p.setAvail(map[int]int64{1: 50 * testGiB, 2: 80 * testGiB})
	p.want("MKCOL", "/raw/day-1", nil, 201)
	putWith("/raw/day-1/IMG_1.CR3", nil, 201)
	p.wantOn("day-1/IMG_1.CR3", 2)
	// Now member 1 has the most room: a new folder and its files start there.
	p.setAvail(map[int]int64{1: 90 * testGiB, 2: 60 * testGiB})
	p.want("MKCOL", "/raw/day-2", nil, 201)
	putWith("/raw/day-2/IMG_5.CR3", nil, 201)
	p.wantOn("day-2/IMG_5.CR3", 1)

	// With the header the file follows the named group, and only that changes: its path is the
	// one of the request.
	putWith("/raw/day-2/IMG_6.CR3", group("day-1"), 201)
	p.wantOn("day-2/IMG_6.CR3", 2)
	p.get("/raw/day-2/IMG_6.CR3", "body of /raw/day-2/IMG_6.CR3")
	if l := p.listing("/raw/day-2/"); l != "/raw/day-2/ /raw/day-2/IMG_5.CR3 /raw/day-2/IMG_6.CR3" {
		t.Fatalf("the folder is one folder: %s", l)
	}
	// A new folder below a group that exists elsewhere: also for a file in a new subfolder.
	p.want("MKCOL", "/raw/day-2/jpg", nil, 201)
	putWith("/raw/day-2/jpg/IMG_6.JPG", group("day-1"), 201)
	p.wantOn("day-2/jpg/IMG_6.JPG", 2)
	// The stem still comes first: a sidecar goes with its raw file whatever the group says.
	putWith("/raw/day-2/IMG_5.xmp", group("day-1"), 201)
	p.wantOn("day-2/IMG_5.xmp", 1)
	// An existing path is overwritten where it lives.
	putWith("/raw/day-2/IMG_5.CR3", group("day-1"), 204)
	p.wantOn("day-2/IMG_5.CR3", 1)
	// A group nobody holds is a new group: the member with the most room.
	putWith("/raw/day-2/IMG_7.CR3", group("no/such/group"), 201)
	p.wantOn("day-2/IMG_7.CR3", 1)

	// A value that is not a relative folder path is 400 and stores nothing.
	before := p.memberFiles()
	for _, bad := range []string{"/day-1", "day-1/", "a//b", "../x", "a/./b", `a\b`} {
		putWith("/raw/day-2/bad.CR3", group(bad), 400)
	}
	// A large upload is refused before its body is sent.
	if got := expectContinueWith(t, p.c.base, "/raw/day-2/bad-large.CR3", 2<<20, pool.GroupHeader+": ../x"); !strings.HasPrefix(got, "HTTP/1.1 400") {
		t.Fatalf("a bad group on a large PUT: %q", got)
	}
	if p.memberFiles() != before {
		t.Fatal("a refused PUT stored something")
	}
	// For a plain directory the header is ignored, whatever it holds.
	putWith("/docs/grouped.txt", group("../x"), 201)
	putWith("/docs/grouped2.txt", group("day-1"), 201)
}

// expectContinueWith sends the head of a PUT with Expect: 100-continue, one extra header and no
// body, and returns the first status line of the answer.
func expectContinueWith(t *testing.T, base, path string, length int, header string) string {
	t.Helper()
	host := strings.TrimPrefix(base, "http://")
	conn, err := net.DialTimeout("tcp", host, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(conn, "PUT %s HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\n%s\r\nExpect: 100-continue\r\n\r\n", path, host, length, header)
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("PUT %s with Expect: 100-continue: %v", path, err)
	}
	return strings.TrimSpace(line)
}

// Dead properties and locks follow each resource that is transferred, and only that resource: a
// collection that is merged into keeps the properties of everything else in it, and after a MOVE
// that stops half way nothing stays locked at a path that was vacated.
func TestPromoteWebDAVPropertiesAndLocksFollowTheResource(t *testing.T) {
	p := newPromoteDAV(t, true)
	xml := map[string]string{"Content-Type": "application/xml"}
	setProp := func(path, value string) {
		t.Helper()
		body := `<?xml version="1.0"?><D:propertyupdate xmlns:D="DAV:"><D:set><D:prop><x:note xmlns:x="urn:x">` + value + `</x:note></D:prop></D:set></D:propertyupdate>`
		if resp, out := p.c.do("PROPPATCH", path, xml, body); resp.StatusCode != 207 || !strings.Contains(out, "200 OK") {
			t.Fatalf("PROPPATCH %s: %d %s", path, resp.StatusCode, out)
		}
	}
	prop := func(path string) string {
		t.Helper()
		body := `<?xml version="1.0"?><D:propfind xmlns:D="DAV:"><D:prop><x:note xmlns:x="urn:x"/></D:prop></D:propfind>`
		h := map[string]string{"Content-Type": "application/xml", "Depth": "0"}
		_, out := p.c.do("PROPFIND", path, h, body)
		const open = `<note xmlns="urn:x">`
		i := strings.Index(out, open)
		if i < 0 {
			return "" // absent: the property is listed empty under a 404 propstat
		}
		out = out[i+len(open):]
		return out[:strings.Index(out, "<")]
	}
	lockBody := `<?xml version="1.0"?><D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockinfo>`
	lock := func(path string) string {
		t.Helper()
		resp, _ := p.c.do("LOCK", path, xml, lockBody)
		if resp.StatusCode != 200 {
			t.Fatalf("LOCK %s: %d", path, resp.StatusCode)
		}
		return resp.Header.Get("Lock-Token")
	}
	ifTokens := func(pairs ...string) map[string]string {
		var b strings.Builder
		for i := 0; i+1 < len(pairs); i += 2 {
			b.WriteString("<" + p.c.base + pairs[i] + "> (" + pairs[i+1] + ") ")
		}
		return map[string]string{"If": strings.TrimSpace(b.String())}
	}

	// A collection merged into: the properties of what was already there stay.
	p.want("MKCOL", "/picks/shoot-b", nil, 201)
	p.put("/picks/shoot-b/keep.txt", "already here", 201)
	setProp("/picks/shoot-b/keep.txt", "kept")
	setProp("/picks/shoot-b", "the folder")
	setProp("/raw/shoot-b/IMG_9.CR3", "nine")
	p.copy("/raw/shoot-b", "/picks/shoot-b", nil, 204)
	if got := prop("/picks/shoot-b/keep.txt"); got != "kept" {
		t.Fatalf("a merge dropped the property of a file it did not touch: %q", got)
	}
	if got := prop("/picks/shoot-b"); got != "the folder" {
		t.Fatalf("a merge dropped the property of the collection it merged into: %q", got)
	}
	// The property of a copied file is at both ends; of a moved file only at the destination.
	if a, b := prop("/raw/shoot-b/IMG_9.CR3"), prop("/picks/shoot-b/IMG_9.CR3"); a != "nine" || b != "nine" {
		t.Fatalf("property after COPY: source %q, destination %q", a, b)
	}
	setProp("/raw/root.txt", "root")
	p.move("/raw/root.txt", "/picks/root.txt", nil, 201)
	if got := prop("/picks/root.txt"); got != "root" {
		t.Fatalf("property after MOVE: %q", got)
	}

	// A MOVE of a collection that stops half way: one file stays because the destination holds
	// other bytes and overwriting is forbidden. The files that did move leave no lock behind.
	p.put("/raw/shoot-b/IMG_10.CR3", "ten", 201)
	p.put("/picks/shoot-b/IMG_9.CR3", "an older pick", 204)
	token9, token10 := lock("/raw/shoot-b/IMG_9.CR3"), lock("/raw/shoot-b/IMG_10.CR3")
	h := ifTokens("/raw/shoot-b/IMG_9.CR3", token9, "/raw/shoot-b/IMG_10.CR3", token10)
	h["Overwrite"] = "F"
	body := p.move("/raw/shoot-b", "/picks/shoot-b", h, 207)
	if !strings.Contains(body, "/raw/shoot-b/IMG_9.CR3") || strings.Contains(body, "IMG_10") {
		t.Fatalf("207 body:\n%s", body)
	}
	p.wantNowhere("shoot-b/IMG_10.CR3")
	// The vacated path takes a new file from anybody; the file that stayed is still locked.
	p.put("/raw/shoot-b/IMG_10.CR3", "a new ten", 201)
	p.put("/raw/shoot-b/IMG_9.CR3", "without the token", 423)
	if got := prop("/raw/shoot-b/IMG_9.CR3"); got != "nine" {
		t.Fatalf("the file that stayed lost its property: %q", got)
	}
}

// When every file of a collection was moved but the emptied collection cannot be removed, the
// answer names that collection as the one resource that was not moved. Here member 2 holds a
// file where member 1 holds a folder (made by hand; the shared directory shows the folder).
func TestPromoteWebDAVReportsASourceCollectionThatWasLeft(t *testing.T) {
	p := newPromoteDAV(t, true)
	p.poolEnv.put(1, "odd/x/inner.CR3", "inner")
	p.poolEnv.put(2, "odd/x", "a file where member 1 has a folder")
	body := p.move("/raw/odd", "/picks/odd", nil, 207)
	if !strings.Contains(body, "<D:href>/raw/odd/</D:href><D:status>HTTP/1.1 409 Conflict</D:status>") || strings.Count(body, "<D:response>") != 1 {
		t.Fatalf("207 body:\n%s", body)
	}
	p.wantPlain(p.picksID, "odd/x/inner.CR3", "inner")
	// The file the listing did not show was neither transferred nor deleted.
	if got := p.holders("odd/x"); len(got) != 1 || got[0] != 2 {
		t.Fatalf("the hidden file must still be on member 2: %v", got)
	}
}

// Phase 4 gave a shared directory states. Only a live one is a source or a destination of a
// transfer: a deleted one is no collection at all, a renamed one is a collection under its new
// name only, and a restored one with a member still in the bin is read-only.
func TestPromoteWebDAVOnlyTakesALiveSharedDirectoryThatIsWhole(t *testing.T) {
	p := newPromoteDAV(t, true)
	ctx := context.Background()
	plain := []string{"docs", "picks"}
	p.put("/picks/pick.bin", "pick", 201)
	picksBefore := p.plainFiles(p.picksID)
	membersBefore := p.memberFiles()
	unchanged := func(when string) {
		t.Helper()
		if got := p.plainFiles(p.picksID); got != picksBefore {
			t.Fatalf("%s: the plain directory changed:\n%s\n--\n%s", when, picksBefore, got)
		}
	}

	// Renamed: a request authorised under the old name does not reach the pool (the name may
	// belong to another directory by now), on either side of a transfer.
	reg, _ := p.src.Snapshot()
	stale := &reqAuth{pool: reg.Pool(p.poolID), poolTop: "raw"}
	if side, ok, st := p.srv.transferSide("/raw/root.txt", stale); !ok || st != 0 || side.Pool == nil || side.ID() != p.poolID {
		t.Fatalf("an unchanged pool is a side of a transfer: %+v %v %d", side, ok, st)
	}
	p.life(func(e *pool.Engine) (*pool.LifecycleResult, error) {
		return e.RenamePool(ctx, p.poolID, "photos", plain)
	})
	if _, ok, st := p.srv.transferSide("/raw/root.txt", stale); ok || st != 0 {
		t.Fatalf("a transfer authorised under the old name must not use the renamed pool: %v %d", ok, st)
	}
	p.move("/raw/root.txt", "/picks/root.txt", nil, 404)
	p.copy("/picks/pick.bin", "/raw/pick.bin", nil, 409)
	unchanged("under the old name")
	p.copy("/photos/root.txt", "/picks/renamed.txt", nil, 201)
	p.wantPlain(p.picksID, "renamed.txt", "one:root.txt")
	p.want("DELETE", "/picks/renamed.txt", nil, 204)
	p.life(func(e *pool.Engine) (*pool.LifecycleResult, error) { return e.RenamePool(ctx, p.poolID, "raw", plain) })

	// Deleted: as a source it is not found, as a destination its name is no collection.
	p.life(func(e *pool.Engine) (*pool.LifecycleResult, error) { return e.DeletePool(ctx, p.poolID) })
	p.move("/raw/root.txt", "/picks/root.txt", nil, 404)
	p.copy("/raw/root.txt", "/picks/root.txt", nil, 404)
	p.move("/raw/shoot-a", "/picks/shoot-a", nil, 404)
	p.copy("/raw/shoot-a", "/picks/shoot-a", nil, 404)
	p.copy("/picks/pick.bin", "/raw/pick.bin", nil, 409)
	p.move("/picks/pick.bin", "/raw/pick.bin", map[string]string{"Overwrite": "T"}, 409)
	unchanged("while the shared directory is deleted")

	// Restored while the store of member 2 is away: member 1 is back, member 2 stays in the bin.
	p.offline(1)
	res := p.life(func(e *pool.Engine) (*pool.LifecycleResult, error) { return e.RestorePool(ctx, p.poolID, "", plain) })
	if res.Pending != 1 {
		t.Fatalf("restore with member 2 away: %+v", res)
	}
	// No destination: a new file could take a path that is live on the member in the bin.
	p.copy("/picks/pick.bin", "/raw/pick.bin", nil, 503)
	p.move("/picks/pick.bin", "/raw/pick.bin", nil, 503)
	// No source of a move (the delete is a write), and no source of a folder copy (the part on
	// the member in the bin would be left out without a word).
	p.move("/raw/root.txt", "/picks/root.txt", nil, 503)
	p.move("/raw/shoot-a", "/picks/shoot-a", nil, 503)
	p.copy("/raw/shoot-a", "/picks/shoot-a", nil, 503)
	p.copy("/raw/empty", "/picks/empty", map[string]string{"Depth": "0"}, 503)
	// What the member in the bin holds is not there, as for a GET.
	p.copy("/raw/top.bin", "/picks/top.bin", nil, 404)
	unchanged("while a member is still in the bin")
	if l := p.listing("/picks/"); l != "/picks/ /picks/pick.bin" {
		t.Fatalf("nothing may be created at the destination: %s", l)
	}
	// A file on the member that is back is copied, like it is read.
	p.copy("/raw/root.txt", "/picks/root.txt", nil, 201)
	p.wantPlain(p.picksID, "root.txt", "one:root.txt")
	p.want("DELETE", "/picks/root.txt", nil, 204)

	// The store returns: the next request restores the member, and nothing a refused transfer
	// touched is different from before the delete.
	p.online(1)
	p.get("/raw/top.bin", "two:top.bin")
	if got := p.memberFiles(); got != membersBefore {
		t.Fatalf("the shared directory changed:\n%s\n--\n%s", membersBefore, got)
	}
	unchanged("after the restore")
	p.copy("/picks/pick.bin", "/raw/pick.bin", nil, 201)
	p.move("/raw/shoot-a", "/picks/shoot-a", nil, 201)
	p.wantPlain(p.picksID, "shoot-a/IMG_2.CR3", "two:shoot-a/IMG_2.CR3")
	p.want("PROPFIND", "/raw/shoot-a/", map[string]string{"Depth": "0"}, 404)
	if p.src.journal.HasPending(p.poolID) {
		t.Fatal("the restore must be complete")
	}
}
