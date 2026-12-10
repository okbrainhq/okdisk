package dav

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"okdisk/pool"
)

// Single-path writes to a shared directory over WebDAV (SHARED-MODE-PLAN.md, Phase 2), against
// a real core. The layout is seedShoot's: member 1 holds most of shoot-a and root.txt, member 2
// holds shoot-a/IMG_2.CR3, shoot-b and top.bin.

const testGiB = int64(1) << 30

// setAvail makes the placement probe report these available bytes per member seq, so a test
// decides which disk has the most room and which one is full. Members not named keep what the
// store reports.
func (p *poolDAV) setAvail(bySeq map[int]int64) {
	p.t.Helper()
	byDir := map[string]int64{}
	for seq, n := range bySeq {
		byDir[p.member(seq).DirID] = n
	}
	hook := func(f *pool.Facts) {
		for i := range f.Members {
			if n, ok := byDir[f.Members[i].DirID]; ok {
				f.Members[i].AvailableBytes = n
			}
		}
	}
	p.srv.poolFactsHook.Store(&hook)
}

// holders returns the seqs of the members that hold a live file at path, through the core.
func (p *poolDAV) holders(path string) []int {
	p.t.Helper()
	var out []int
	for _, m := range p.members {
		for _, f := range p.ctl("list", m.DirID)["files"].([]any) {
			if f.(map[string]any)["path"] == path {
				out = append(out, m.Seq)
			}
		}
	}
	sort.Ints(out)
	return out
}

func (p *poolDAV) wantOn(path string, seq int) {
	p.t.Helper()
	if got := p.holders(path); len(got) != 1 || got[0] != seq {
		p.t.Fatalf("%s is live on members %v, want exactly member %d", path, got, seq)
	}
}

func (p *poolDAV) wantNowhere(path string) {
	p.t.Helper()
	if got := p.holders(path); len(got) != 0 {
		p.t.Fatalf("%s is live on members %v, want none", path, got)
	}
}

func (p *poolDAV) put(path, body string, want int) {
	p.t.Helper()
	if resp, _ := p.c.do("PUT", path, nil, body); resp.StatusCode != want {
		p.t.Fatalf("PUT %s: %d, want %d", path, resp.StatusCode, want)
	}
}

func (p *poolDAV) get(path, want string) {
	p.t.Helper()
	if resp, got := p.c.do("GET", path, nil, ""); resp.StatusCode != 200 || got != want {
		p.t.Fatalf("GET %s: %d %q, want %q", path, resp.StatusCode, got, want)
	}
}

// folderOn reports whether a member holds a folder (explicit or implied) at path.
func (p *poolDAV) folderOn(seq int, path string) bool {
	p.t.Helper()
	facts, err := p.srv.core.PoolProbe([]string{p.member(seq).DirID}, pool.PathProbeArgs(path))
	if err != nil {
		p.t.Fatal(err)
	}
	return facts.Members[0].KindAtPath == pool.KindFolder
}

func TestPoolWebDAVUploadPlacement(t *testing.T) {
	p := newPoolDAV(t, true, true)
	p.setAvail(map[int]int64{1: 50 * testGiB, 2: 80 * testGiB})

	// Step 3: a sidecar lands with its raw file, whichever member that is.
	p.put("/raw/shoot-a/IMG_2.xmp", "sidecar of IMG_2", 201)
	p.wantOn("shoot-a/IMG_2.xmp", 2)
	p.put("/raw/shoot-a/IMG_1.JPG", "jpeg of IMG_1", 201)
	p.wantOn("shoot-a/IMG_1.JPG", 1)
	p.put("/raw/shoot-a/IMG_2.CR3.xmp", "second sidecar", 201)
	p.wantOn("shoot-a/IMG_2.CR3.xmp", 2)

	// Step 5: a new name goes to the member with the most room, whoever holds the rest of its
	// folder (member 1 holds most of shoot-a). The folder then spans both members.
	p.put("/raw/shoot-a/IMG_77.CR3", "new raw", 201)
	p.wantOn("shoot-a/IMG_77.CR3", 2)
	p.put("/raw/shoot-b/IMG_10.CR3", "new raw in shoot-b", 201)
	p.wantOn("shoot-b/IMG_10.CR3", 2)
	// The folder is created on the member that takes the file when only the other one has it.
	p.put("/raw/empty/new.bin", "new file in a folder of member 1", 201)
	p.wantOn("empty/new.bin", 2)
	if !p.folderOn(1, "empty") || !p.folderOn(2, "empty") {
		t.Fatal("empty must now be on both members")
	}

	// With about the same room on both members the files of one folder spread over both, and
	// the files of one stem stay together.
	p.setAvail(map[int]int64{1: 80 * testGiB, 2: 78 * testGiB})
	if resp, _ := p.c.do("MKCOL", "/raw/shoot-d", nil, ""); resp.StatusCode != 201 {
		t.Fatalf("MKCOL: %d", resp.StatusCode)
	}
	perMember := map[int]int{}
	for i := 0; i < 40; i++ {
		raw, side := fmt.Sprintf("shoot-d/IMG_%d.CR3", i), fmt.Sprintf("shoot-d/IMG_%d.CR3.xmp", i)
		p.put("/raw/"+raw, "d"+raw, 201)
		p.put("/raw/"+side, "d"+side, 201)
		got := p.holders(raw)
		if len(got) != 1 {
			t.Fatalf("%s is live on members %v", raw, got)
		}
		p.wantOn(side, got[0])
		perMember[got[0]]++
	}
	if perMember[1] == 0 || perMember[2] == 0 {
		t.Fatalf("the files of shoot-d did not spread: %v", perMember)
	}
	if st, hrefs, _ := p.c.hrefs("/raw/shoot-d/", "1"); st != 207 || len(hrefs) != 81 {
		t.Fatalf("listing of the spread folder: %d, %d entries", st, len(hrefs))
	}
	p.setAvail(map[int]int64{1: 50 * testGiB, 2: 80 * testGiB})

	// A new folder starts on the member with the most room, and so do its files here.
	if resp, _ := p.c.do("MKCOL", "/raw/shoot-c", nil, ""); resp.StatusCode != 201 {
		t.Fatalf("MKCOL: %d", resp.StatusCode)
	}
	if !p.folderOn(2, "shoot-c") || p.folderOn(1, "shoot-c") {
		t.Fatal("the new folder must be explicit on member 2 only")
	}
	for i := 0; i < 4; i++ {
		name := fmt.Sprintf("shoot-c/IMG_%d.CR3", i)
		p.put("/raw/"+name, "c"+name, 201)
		p.wantOn(name, 2)
	}
	// A file in the pool root is placed like any other.
	p.put("/raw/loose.bin", "loose", 201)
	p.wantOn("loose.bin", 2)

	// Step 1: an overwrite stays on the member that holds the path, even though the other
	// member has more room, and replaces the content.
	p.put("/raw/root.txt", "root, second version", 204)
	p.wantOn("root.txt", 1)
	p.get("/raw/root.txt", "root, second version")
	p.put("/raw/top.bin", "top, second version", 204)
	p.wantOn("top.bin", 2)
	p.get("/raw/top.bin", "top, second version")

	// Step 2 and the WebDAV rules around it.
	p.put("/raw/shoot-a", "a file over a collection", 405)
	p.put("/raw/empty", "a file over an explicit collection on the other member", 405)
	p.put("/raw/nodir/x.bin", "no parent collection", 409)
	p.put("/raw/root.txt/below.bin", "the parent is a file", 409)
	p.put("/raw/top.bin/below.bin", "the parent is a file on the other member", 409)
	p.wantNowhere("nodir/x.bin")
	p.wantNowhere("root.txt/below.bin")

	// The listing is the union and every upload is there once.
	if st, hrefs, _ := p.c.hrefs("/raw/shoot-c/", "1"); st != 207 || len(hrefs) != 5 {
		t.Fatalf("listing of the new folder: %d %v", st, hrefs)
	}
	// An X-OC-Mtime on a create and on an overwrite reaches the member.
	if resp, _ := p.c.do("PUT", "/raw/shoot-a/IMG_2.pp3", map[string]string{"X-OC-Mtime": "1700000000"}, "with mtime"); resp.StatusCode != 201 {
		t.Fatalf("PUT with mtime: %d", resp.StatusCode)
	}
	p.wantOn("shoot-a/IMG_2.pp3", 2)
	if _, body := p.c.do("PROPFIND", "/raw/shoot-a/IMG_2.pp3", map[string]string{"Depth": "0"}, ""); !strings.Contains(body, "Tue, 14 Nov 2023 22:13:20 GMT") {
		t.Fatalf("the modification time of the create was lost:\n%s", body)
	}
	if resp, _ := p.c.do("PUT", "/raw/shoot-a/IMG_2.pp3", map[string]string{"X-OC-Mtime": "1700000100"}, "again"); resp.StatusCode != 204 {
		t.Fatalf("overwrite with mtime: %d", resp.StatusCode)
	}
	if _, body := p.c.do("PROPFIND", "/raw/shoot-a/IMG_2.pp3", map[string]string{"Depth": "0"}, ""); !strings.Contains(body, "Tue, 14 Nov 2023 22:15:00 GMT") {
		t.Fatalf("the modification time of the overwrite was lost:\n%s", body)
	}
}

func TestPoolWebDAVSpillAndFull(t *testing.T) {
	p := newPoolDAV(t, true, true)
	reserve := pool.DefaultReserveBytes

	// shoot-b lives on member 2. With member 2 full the next file of that folder spills to
	// member 1, which does not have the folder yet: it is created there.
	p.setAvail(map[int]int64{1: 50 * testGiB, 2: reserve}) // member 2: nothing above the reserve
	if p.folderOn(1, "shoot-b") {
		t.Fatal("precondition: shoot-b must not exist on member 1")
	}
	// A zero-length file needs no room above the reserve: it stays with its raw file.
	p.put("/raw/shoot-b/IMG_9.marker", "", 201)
	p.wantOn("shoot-b/IMG_9.marker", 2)
	p.put("/raw/shoot-b/IMG_9.xmp", "spilled sidecar", 201)
	p.wantOn("shoot-b/IMG_9.xmp", 1)
	p.get("/raw/shoot-b/IMG_9.xmp", "spilled sidecar")
	if st, hrefs, _ := p.c.hrefs("/raw/shoot-b/", "1"); st != 207 || strings.Join(hrefs, " ") != "/raw/shoot-b/ /raw/shoot-b/IMG_9.CR3 /raw/shoot-b/IMG_9.marker /raw/shoot-b/IMG_9.xmp" {
		t.Fatalf("the folder must still be one merged folder: %d %v", st, hrefs)
	}

	// An overwrite never moves: the member holding the path is full, so it is 507 and the old
	// content stays where it was.
	before := p.memberFiles()
	p.put("/raw/top.bin", "does not fit", 507)
	p.wantOn("top.bin", 2)
	p.get("/raw/top.bin", "two:top.bin")

	// Every member full: 507, whatever the path, and nothing is written.
	p.setAvail(map[int]int64{1: reserve, 2: 0})
	p.put("/raw/shoot-a/IMG_500.CR3", "no room anywhere", 507)
	p.put("/raw/brand-new.bin", "no room anywhere", 507)
	if resp, _ := p.c.do("COPY", "/raw/root.txt", map[string]string{"Destination": "/raw/root-copy.txt"}, ""); resp.StatusCode != 507 {
		t.Fatalf("COPY with every member full: %d, want 507", resp.StatusCode)
	}
	if after := p.memberFiles(); after != before {
		t.Fatalf("a 507 wrote something:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	// Deleting and renaming need no room.
	if resp, _ := p.c.do("MOVE", "/raw/root.txt", map[string]string{"Destination": "/raw/root-renamed.txt"}, ""); resp.StatusCode != 201 {
		t.Fatalf("MOVE with every member full: %d", resp.StatusCode)
	}
	if resp, _ := p.c.do("DELETE", "/raw/top.bin", nil, ""); resp.StatusCode != 204 {
		t.Fatalf("DELETE with every member full: %d", resp.StatusCode)
	}

	// Room again on member 1 only: everything new goes there.
	p.setAvail(map[int]int64{1: 50 * testGiB, 2: 0})
	p.put("/raw/shoot-b/IMG_11.CR3", "second spill", 201)
	p.wantOn("shoot-b/IMG_11.CR3", 1)
}

func TestPoolWebDAVWritesWithOneStoreOffline(t *testing.T) {
	p := newPoolDAV(t, true, true)
	p.setAvail(map[int]int64{1: 50 * testGiB, 2: 80 * testGiB})
	p.offline(1) // the store of member 2
	before := p.ctl("list", p.member(1).DirID)["files"]

	// A path that exists on the offline member is 503 with Retry-After, before and after the
	// body, and is written nowhere else.
	for _, path := range []string{"/raw/top.bin", "/raw/shoot-b/IMG_9.CR3", "/raw/shoot-a/IMG_2.CR3"} {
		resp, _ := p.c.do("PUT", path, nil, "must not land on the other disk")
		if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "30" {
			t.Fatalf("PUT %s with its store offline: %d Retry-After=%q", path, resp.StatusCode, resp.Header.Get("Retry-After"))
		}
		// Chunked: no Content-Length, so the refusal comes at the commit.
		resp, _ = p.c.do("PUT", path, map[string]string{"Transfer-Encoding": "chunked"}, "must not land on the other disk")
		if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "30" {
			t.Fatalf("chunked PUT %s with its store offline: %d Retry-After=%q", path, resp.StatusCode, resp.Header.Get("Retry-After"))
		}
	}
	for _, tc := range []struct {
		method, path string
		headers      map[string]string
		want         int
	}{
		{"DELETE", "/raw/top.bin", nil, 503},
		{"MOVE", "/raw/top.bin", map[string]string{"Destination": "/raw/top2.bin"}, 503},
		{"COPY", "/raw/top.bin", map[string]string{"Destination": "/raw/top2.bin"}, 503},
		// The destination exists on the offline member: nothing may replace or shadow it.
		{"MOVE", "/raw/root.txt", map[string]string{"Destination": "/raw/top.bin"}, 503},
		{"COPY", "/raw/root.txt", map[string]string{"Destination": "/raw/top.bin"}, 503},
		// Folder and file clashes are seen through the offline member's index rows.
		{"MKCOL", "/raw/shoot-b", nil, 405},
		{"MKCOL", "/raw/top.bin", nil, 405},
		{"PUT", "/raw/shoot-b", nil, 405},
		{"PUT", "/raw/top.bin/below.bin", nil, 409},
		{"MKCOL", "/raw/top.bin/sub", nil, 409},
	} {
		resp, _ := p.c.do(tc.method, tc.path, tc.headers, "")
		if resp.StatusCode != tc.want {
			t.Fatalf("%s %s with a store offline: %d, want %d", tc.method, tc.path, resp.StatusCode, tc.want)
		}
		if tc.want == 503 && resp.Header.Get("Retry-After") != "30" {
			t.Fatalf("%s %s: 503 without Retry-After", tc.method, tc.path)
		}
	}
	patch := `<?xml version="1.0"?><D:propertyupdate xmlns:D="DAV:"><D:set><D:prop><D:getlastmodified>Tue, 14 Nov 2023 22:13:20 GMT</D:getlastmodified></D:prop></D:set></D:propertyupdate>`
	if resp, body := p.c.do("PROPPATCH", "/raw/top.bin", map[string]string{"Content-Type": "application/xml"}, patch); resp.StatusCode != 207 || !strings.Contains(body, " 503 ") {
		t.Fatalf("PROPPATCH of a file on the offline member: %d\n%s", resp.StatusCode, body)
	}
	if after := p.ctl("list", p.member(1).DirID)["files"]; fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("a refused write reached the online member:\n%v\n%v", before, after)
	}

	// New paths keep working: they go to the member that is there, also into a folder that so
	// far lives only on the offline disk, and next to a raw file that is offline.
	p.put("/raw/fresh.bin", "fresh", 201)
	p.put("/raw/shoot-b/IMG_12.CR3", "new while offline", 201)
	p.put("/raw/shoot-a/IMG_2.xmp", "sidecar while its raw is offline", 201)
	if resp, _ := p.c.do("MKCOL", "/raw/shoot-d", nil, ""); resp.StatusCode != 201 {
		t.Fatalf("MKCOL with a store offline: %d", resp.StatusCode)
	}
	p.put("/raw/shoot-d/IMG_1.CR3", "in the new folder", 201)
	p.get("/raw/shoot-b/IMG_12.CR3", "new while offline")
	// Files on the member that is there are changed as usual.
	p.put("/raw/root.txt", "root, changed while offline", 204)
	if resp, _ := p.c.do("MOVE", "/raw/root.txt", map[string]string{"Destination": "/raw/shoot-b/root.txt"}, ""); resp.StatusCode != 201 {
		t.Fatalf("MOVE on the online member: %d", resp.StatusCode)
	}
	if resp, _ := p.c.do("DELETE", "/raw/shoot-a/IMG_1.xmp", nil, ""); resp.StatusCode != 204 {
		t.Fatalf("DELETE on the online member: %d", resp.StatusCode)
	}

	p.online(1)
	for _, path := range []string{"fresh.bin", "shoot-b/IMG_12.CR3", "shoot-a/IMG_2.xmp", "shoot-d/IMG_1.CR3", "shoot-b/root.txt"} {
		p.wantOn(path, 1)
	}
	p.wantOn("top.bin", 2)
	p.get("/raw/top.bin", "two:top.bin")
	p.get("/raw/shoot-a/IMG_2.CR3", "two:shoot-a/IMG_2.CR3")
	// With the disk back, new files of shoot-b prefer the member holding most of the folder.
	p.put("/raw/shoot-b/IMG_9.xmp", "sidecar after the return", 201)
	p.wantOn("shoot-b/IMG_9.xmp", 2)
}

// expectContinue sends the head of a PUT with Expect: 100-continue and no body, and returns the
// first status line the server answers with. A server that wants the body answers
// "100 Continue"; one that refuses the upload answers with the final status at once.
func (p *poolDAV) expectContinue(path string, length int) string {
	p.t.Helper()
	conn, err := net.DialTimeout("tcp", strings.TrimPrefix(p.c.base, "http://"), 5*time.Second)
	if err != nil {
		p.t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(conn, "PUT %s HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\nExpect: 100-continue\r\n\r\n",
		path, strings.TrimPrefix(p.c.base, "http://"), length)
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		p.t.Fatalf("PUT %s with Expect: 100-continue: %v", path, err)
	}
	return strings.TrimSpace(line)
}

// A large upload that would be refused anyway is refused before its body is sent.
func TestPoolWebDAVLargePutIsRefusedBeforeItsBody(t *testing.T) {
	p := newPoolDAV(t, true, true)
	p.setAvail(map[int]int64{1: 50 * testGiB, 2: 80 * testGiB})
	const big = 2 << 20
	if got := p.expectContinue("/raw/fresh-big.bin", big); got != "HTTP/1.1 100 Continue" {
		t.Fatalf("a large PUT of a new path must be asked for its body: %q", got)
	}
	if got := p.expectContinue("/raw/shoot-a", big); got != "HTTP/1.1 405 Method Not Allowed" {
		t.Fatalf("a large PUT over a collection: %q", got)
	}
	if got := p.expectContinue("/raw/root.txt/below.bin", big); got != "HTTP/1.1 409 Conflict" {
		t.Fatalf("a large PUT below a file: %q", got)
	}
	// Every member full.
	p.setAvail(map[int]int64{1: 0, 2: 0})
	if got := p.expectContinue("/raw/fresh-big.bin", big); got != "HTTP/1.1 507 Insufficient Storage" {
		t.Fatalf("a large PUT with every member full: %q", got)
	}
	p.setAvail(map[int]int64{1: 50 * testGiB, 2: 80 * testGiB})
	// The path lives on a disk that is away.
	p.offline(1)
	if got := p.expectContinue("/raw/top.bin", big); got != "HTTP/1.1 503 Service Unavailable" {
		t.Fatalf("a large PUT of a path on an offline member: %q", got)
	}
	if got := p.expectContinue("/raw/fresh-big.bin", big); got != "HTTP/1.1 100 Continue" {
		t.Fatalf("a large PUT of a new path with a store offline: %q", got)
	}
	p.online(1)
	// The plain directory is asked for its body as always.
	if got := p.expectContinue("/docs/big.bin", big); got != "HTTP/1.1 100 Continue" {
		t.Fatalf("a large PUT into the plain directory: %q", got)
	}
	p.wantNowhere("fresh-big.bin")
}

func TestPoolWebDAVFileOperations(t *testing.T) {
	p := newPoolDAV(t, true, true)
	p.setAvail(map[int]int64{1: 50 * testGiB, 2: 80 * testGiB})
	trashCount := func() int { return len(p.ctl("trash-list")["items"].([]any)) }

	// DELETE of a file: one bin item on the member that holds it.
	bin := trashCount()
	if resp, _ := p.c.do("DELETE", "/raw/top.bin", nil, ""); resp.StatusCode != 204 {
		t.Fatalf("DELETE: %d", resp.StatusCode)
	}
	p.wantNowhere("top.bin")
	if trashCount() != bin+1 {
		t.Fatalf("DELETE must add one bin item: %d -> %d", bin, trashCount())
	}
	if resp, _ := p.c.do("DELETE", "/raw/top.bin", nil, ""); resp.StatusCode != 404 {
		t.Fatalf("DELETE of a missing file: %d", resp.StatusCode)
	}

	// MOVE is a rename inside the member: the file stays on its disk and no bytes are copied,
	// even into a folder that so far lives on the other member only.
	if p.folderOn(2, "empty") {
		t.Fatal("precondition: the folder 'empty' is on member 1 only")
	}
	if resp, _ := p.c.do("MOVE", "/raw/shoot-a/IMG_2.CR3", map[string]string{"Destination": "/raw/empty/IMG_2.CR3"}, ""); resp.StatusCode != 201 {
		t.Fatalf("MOVE into a folder of the other member: %d", resp.StatusCode)
	}
	p.wantOn("empty/IMG_2.CR3", 2)
	p.wantNowhere("shoot-a/IMG_2.CR3")
	p.get("/raw/empty/IMG_2.CR3", "two:shoot-a/IMG_2.CR3")
	if st, hrefs, _ := p.c.hrefs("/raw/empty/", "1"); st != 207 || strings.Join(hrefs, " ") != "/raw/empty/ /raw/empty/IMG_2.CR3" {
		t.Fatalf("the folder must stay one merged folder: %d %v", st, hrefs)
	}
	// Overwriting a destination on the same member replaces it.
	p.put("/raw/shoot-a/IMG_1.tmp", "new IMG_1.xmp", 201)
	p.wantOn("shoot-a/IMG_1.tmp", 1)
	if resp, _ := p.c.do("MOVE", "/raw/shoot-a/IMG_1.tmp", map[string]string{"Destination": "/raw/shoot-a/IMG_1.xmp"}, ""); resp.StatusCode != 204 {
		t.Fatalf("MOVE over a file on the same member: %d", resp.StatusCode)
	}
	p.wantOn("shoot-a/IMG_1.xmp", 1)
	p.get("/raw/shoot-a/IMG_1.xmp", "new IMG_1.xmp")
	// Overwrite: F never replaces, wherever the destination lives.
	for _, dst := range []string{"/raw/shoot-a/IMG_1.CR3", "/raw/shoot-b/IMG_9.CR3", "/raw/shoot-b"} {
		resp, _ := p.c.do("MOVE", "/raw/root.txt", map[string]string{"Destination": dst, "Overwrite": "F"}, "")
		if resp.StatusCode != 412 {
			t.Fatalf("MOVE with Overwrite: F onto %s: %d, want 412", dst, resp.StatusCode)
		}
	}
	// A destination on another member takes a commit on each disk: the file there goes into the
	// bin of its member, then the source is moved on its own. Both run through the journal.
	if resp, _ := p.c.do("MOVE", "/raw/root.txt", map[string]string{"Destination": "/raw/shoot-b/IMG_9.CR3"}, ""); resp.StatusCode != 204 {
		t.Fatalf("MOVE over a file on another member: %d, want 204", resp.StatusCode)
	}
	p.wantOn("shoot-b/IMG_9.CR3", 1) // the file keeps its member; it is not migrated
	p.get("/raw/shoot-b/IMG_9.CR3", "one:root.txt")
	for _, tc := range []struct {
		dst  string
		want int
	}{
		{"/raw/nodir/x.bin", 409},               // no parent collection
		{"/raw/shoot-a/IMG_1/below.bin", 409},   // the parent is a file
		{"/raw/shoot-a/IMG_10.CR3/deeper", 409}, // the parent is a file
	} {
		if resp, _ := p.c.do("MOVE", "/raw/shoot-a/IMG_1.CR3", map[string]string{"Destination": tc.dst}, ""); resp.StatusCode != tc.want {
			t.Fatalf("MOVE to %s: %d, want %d", tc.dst, resp.StatusCode, tc.want)
		}
	}
	if resp, _ := p.c.do("MOVE", "/raw/missing.bin", map[string]string{"Destination": "/raw/x.bin"}, ""); resp.StatusCode != 404 {
		t.Fatalf("MOVE of a missing file: %d", resp.StatusCode)
	}

	// COPY reads the source and uploads the bytes through placement: the copy is a new file of
	// shoot-b and goes to the member with the most room, though shoot-b now has its only file
	// on member 1 (the moved root.txt).
	if resp, _ := p.c.do("COPY", "/raw/shoot-a/IMG_1.CR3", map[string]string{"Destination": "/raw/shoot-b/IMG_1.CR3"}, ""); resp.StatusCode != 201 {
		t.Fatalf("COPY: %d", resp.StatusCode)
	}
	p.wantOn("shoot-a/IMG_1.CR3", 1)
	p.wantOn("shoot-b/IMG_1.CR3", 2)
	p.get("/raw/shoot-b/IMG_1.CR3", "one:shoot-a/IMG_1.CR3")
	// A copy next to a raw file of another member follows the stem.
	if resp, _ := p.c.do("COPY", "/raw/shoot-a/IMG_1.CR3", map[string]string{"Destination": "/raw/empty/IMG_2.xmp"}, ""); resp.StatusCode != 201 {
		t.Fatalf("COPY next to a raw file: %d", resp.StatusCode)
	}
	p.wantOn("empty/IMG_2.xmp", 2)
	// COPY over an existing file replaces it in place, on the member that holds it.
	if resp, _ := p.c.do("COPY", "/raw/shoot-a/IMG_1.CR3", map[string]string{"Destination": "/raw/empty/IMG_2.CR3"}, ""); resp.StatusCode != 204 {
		t.Fatalf("COPY over a file on another member: %d", resp.StatusCode)
	}
	p.wantOn("empty/IMG_2.CR3", 2)
	p.get("/raw/empty/IMG_2.CR3", "one:shoot-a/IMG_1.CR3")
	if resp, _ := p.c.do("COPY", "/raw/shoot-a/IMG_1.CR3", map[string]string{"Destination": "/raw/empty/IMG_2.CR3", "Overwrite": "F"}, ""); resp.StatusCode != 412 {
		t.Fatalf("COPY with Overwrite: F: %d", resp.StatusCode)
	}
	if resp, _ := p.c.do("COPY", "/raw/shoot-a/IMG_1.CR3", map[string]string{"Destination": "/raw/nodir/x.bin"}, ""); resp.StatusCode != 409 {
		t.Fatalf("COPY without a parent collection: %d", resp.StatusCode)
	}
	if resp, _ := p.c.do("COPY", "/raw/missing.bin", map[string]string{"Destination": "/raw/x.bin"}, ""); resp.StatusCode != 404 {
		t.Fatalf("COPY of a missing file: %d", resp.StatusCode)
	}

	// MKCOL: 201 for a new folder; 405 when any member has a file or folder there (explicit or
	// implied, on this member or the other); 409 without a parent.
	if resp, _ := p.c.do("MKCOL", "/raw/shoot-a/sub", map[string]string{"X-OC-Mtime": "1700000000"}, ""); resp.StatusCode != 201 {
		t.Fatalf("MKCOL: %d", resp.StatusCode)
	}
	// A new folder starts on the member with the most room, whatever its parent folder holds.
	if !p.folderOn(2, "shoot-a/sub") || p.folderOn(1, "shoot-a/sub") {
		t.Fatal("the new sub-folder belongs on the member with the most room")
	}
	for path, want := range map[string]int{
		"/raw/shoot-a/sub": 405, "/raw/shoot-a": 405, "/raw/empty": 405, "/raw/shoot-b": 405,
		"/raw/shoot-a/IMG_1.CR3": 405, "/raw/shoot-a/IMG_1.d": 405,
		"/raw/nodir/sub": 409, "/raw/shoot-a/IMG_1.CR3/sub": 409,
	} {
		if resp, _ := p.c.do("MKCOL", path, nil, ""); resp.StatusCode != want {
			t.Fatalf("MKCOL %s: %d, want %d", path, resp.StatusCode, want)
		}
	}

	// PROPPATCH of the modification time: on the member that holds the file, and for a folder
	// on the member whose explicit row the listing shows.
	patch := func(when string) string {
		return `<?xml version="1.0"?><D:propertyupdate xmlns:D="DAV:"><D:set><D:prop><D:getlastmodified>` + when +
			`</D:getlastmodified><x:note xmlns:x="urn:x">kept</x:note></D:prop></D:set></D:propertyupdate>`
	}
	for _, path := range []string{"/raw/empty/IMG_2.CR3", "/raw/shoot-a/IMG_1.CR3", "/raw/empty", "/raw/shoot-a/sub"} {
		resp, body := p.c.do("PROPPATCH", path, map[string]string{"Content-Type": "application/xml"}, patch("Tue, 14 Nov 2023 22:13:20 GMT"))
		if resp.StatusCode != 207 || !strings.Contains(body, " 200 ") || strings.Contains(body, " 4") || strings.Contains(body, " 5") {
			t.Fatalf("PROPPATCH %s: %d\n%s", path, resp.StatusCode, body)
		}
		_, body = p.c.do("PROPFIND", path, map[string]string{"Depth": "0"}, "")
		if !strings.Contains(body, "Tue, 14 Nov 2023 22:13:20 GMT") || !strings.Contains(body, "kept") {
			t.Fatalf("PROPFIND %s after PROPPATCH:\n%s", path, body)
		}
	}
	// The pool itself has no modification time to set.
	if resp, body := p.c.do("PROPPATCH", "/raw", map[string]string{"Content-Type": "application/xml"}, patch("Tue, 14 Nov 2023 22:13:20 GMT")); resp.StatusCode != 207 || !strings.Contains(body, " 403 ") {
		t.Fatalf("PROPPATCH of the pool: %d\n%s", resp.StatusCode, body)
	}

	// LOCK, a write that needs the token, UNLOCK; LOCK of an unmapped name creates an empty file
	// through placement.
	lockBody := `<?xml version="1.0"?><D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockinfo>`
	resp, _ := p.c.do("LOCK", "/raw/shoot-a/IMG_1.CR3", map[string]string{"Content-Type": "application/xml"}, lockBody)
	token := resp.Header.Get("Lock-Token")
	if resp.StatusCode != 200 || token == "" {
		t.Fatalf("LOCK: %d %q", resp.StatusCode, token)
	}
	p.put("/raw/shoot-a/IMG_1.CR3", "without the token", 423)
	if resp, _ = p.c.do("PUT", "/raw/shoot-a/IMG_1.CR3", map[string]string{"If": "(" + token + ")"}, "with the token"); resp.StatusCode != 204 {
		t.Fatalf("PUT with the lock token: %d", resp.StatusCode)
	}
	if resp, _ = p.c.do("UNLOCK", "/raw/shoot-a/IMG_1.CR3", map[string]string{"Lock-Token": token}, ""); resp.StatusCode != 204 {
		t.Fatalf("UNLOCK: %d", resp.StatusCode)
	}
	p.put("/raw/shoot-a/IMG_1.CR3", "unlocked", 204)
	resp, _ = p.c.do("LOCK", "/raw/shoot-a/IMG_2.lock", map[string]string{"Content-Type": "application/xml"}, lockBody)
	if resp.StatusCode != 201 {
		t.Fatalf("LOCK of an unmapped name: %d", resp.StatusCode)
	}
	p.wantOn("shoot-a/IMG_2.lock", 2) // no IMG_2 file is left in shoot-a: the most room
	if resp, _ = p.c.do("UNLOCK", "/raw/shoot-a/IMG_2.lock", map[string]string{"Lock-Token": resp.Header.Get("Lock-Token")}, ""); resp.StatusCode != 204 {
		t.Fatalf("UNLOCK of the created file: %d", resp.StatusCode)
	}
	// An If header with the ETag of a pool file is evaluated against the pool, not a member.
	_, body := p.c.do("PROPFIND", "/raw/shoot-a/IMG_1.CR3", map[string]string{"Depth": "0"}, "")
	i := strings.Index(body, "<D:getetag>")
	j := strings.Index(body, "</D:getetag>")
	if i < 0 || j < i {
		t.Fatalf("no ETag in:\n%s", body)
	}
	etag := body[i+len("<D:getetag>") : j]
	if resp, _ = p.c.do("PUT", "/raw/shoot-a/IMG_1.CR3", map[string]string{"If-Match": `"not-the-etag"`}, "stale"); resp.StatusCode != 412 {
		t.Fatalf("PUT with a stale If-Match: %d", resp.StatusCode)
	}
	if resp, _ = p.c.do("PUT", "/raw/shoot-a/IMG_1.CR3", map[string]string{"If-Match": etag}, "current"); resp.StatusCode != 204 {
		t.Fatalf("PUT with the current If-Match: %d", resp.StatusCode)
	}
	if resp, _ = p.c.do("PUT", "/raw/shoot-a/IMG_1.CR3", map[string]string{"If-None-Match": "*"}, "exists"); resp.StatusCode != 412 {
		t.Fatalf("PUT with If-None-Match on an existing file: %d", resp.StatusCode)
	}
}

func TestPoolWebDAVCollectionCopyStaysRefused(t *testing.T) {
	p := newPoolDAV(t, true, true)
	before := p.memberFiles()

	// COPY of a collection, and COPY over a collection, are not available inside a shared
	// directory: 405, with an Allow header that leaves COPY out, and nothing changes.
	for _, tc := range []struct {
		method, path string
		headers      map[string]string
	}{
		{"COPY", "/raw/shoot-a/", map[string]string{"Destination": "/raw/shoot-y/"}},
		{"COPY", "/raw/empty", map[string]string{"Destination": "/raw/empty2"}},
		{"COPY", "/raw/root.txt", map[string]string{"Destination": "/raw/shoot-b"}},
	} {
		resp, _ := p.c.do(tc.method, tc.path, tc.headers, "")
		allow := resp.Header.Get("Allow")
		if resp.StatusCode != 405 || allow != allowPoolFolder || strings.Contains(allow, "COPY") || !strings.Contains(allow, "DELETE") || !strings.Contains(allow, "MOVE") {
			t.Fatalf("%s %s: %d Allow=%q, want 405 without COPY", tc.method, tc.path, resp.StatusCode, allow)
		}
	}
	if len(p.src.journal.Ops()) != 0 {
		t.Fatalf("a refused COPY must not be journalled: %+v", p.src.journal.Ops())
	}
	// The shared directory itself is as immutable as any top-level directory.
	for _, tc := range []struct {
		method, path string
		headers      map[string]string
		want         int
	}{
		{"DELETE", "/raw/", nil, 403},
		{"MOVE", "/raw/", map[string]string{"Destination": "/raw2/"}, 403},
		{"PUT", "/raw", nil, 403},
		{"MKCOL", "/raw", nil, 403},
		// Across top-level directories (Phase 6, pool_promote_test.go) a top-level directory is
		// still neither a source nor a destination itself.
		{"MOVE", "/raw/root.txt", map[string]string{"Destination": "/docs"}, 403},
		{"COPY", "/docs/a.txt", map[string]string{"Destination": "/raw/"}, 403},
		{"MOVE", "/raw", map[string]string{"Destination": "/docs/raw"}, 403},
	} {
		if resp, _ := p.c.do(tc.method, tc.path, tc.headers, ""); resp.StatusCode != tc.want {
			t.Fatalf("%s %s: %d, want %d", tc.method, tc.path, resp.StatusCode, tc.want)
		}
	}
	if after := p.memberFiles(); after != before {
		t.Fatalf("a refused operation changed a member:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if st, hrefs, _ := p.c.hrefs("/raw/", "1"); st != 207 || len(hrefs) != 6 {
		t.Fatalf("pool listing after the refused operations: %d %v", st, hrefs)
	}

	// A read-only share refuses every write to the pool like any other write.
	ro := newPoolDAV(t, false, true)
	for _, m := range []string{"PUT", "MKCOL", "DELETE", "PROPPATCH", "LOCK"} {
		resp, _ := ro.c.do(m, "/raw/root.txt", nil, "")
		if resp.StatusCode != 405 || resp.Header.Get("Allow") != allowRO {
			t.Fatalf("%s on a read-only share: %d Allow=%q", m, resp.StatusCode, resp.Header.Get("Allow"))
		}
	}

	// The plain directory next to the pool is written exactly as before.
	p.put("/docs/new.txt", "fresh", 201)
	if resp, _ := p.c.do("MKCOL", "/docs/sub", nil, ""); resp.StatusCode != 201 {
		t.Fatalf("MKCOL in the plain directory: %d", resp.StatusCode)
	}
	if resp, _ := p.c.do("MOVE", "/docs/new.txt", map[string]string{"Destination": "/docs/sub/new.txt"}, ""); resp.StatusCode != 201 {
		t.Fatalf("MOVE in the plain directory: %d", resp.StatusCode)
	}
	if resp, _ := p.c.do("COPY", "/docs/sub/", map[string]string{"Destination": "/docs/sub2/"}, ""); resp.StatusCode != 201 {
		t.Fatalf("COPY of a collection in the plain directory: %d", resp.StatusCode)
	}
	p.get("/docs/sub2/new.txt", "fresh")
	if resp, _ := p.c.do("COPY", "/docs/a.txt", map[string]string{"Destination": "/docs/sub/a-copy.txt"}, ""); resp.StatusCode != 201 {
		t.Fatalf("COPY of a file in the plain directory: %d", resp.StatusCode)
	}
	p.get("/docs/sub/a-copy.txt", "plain file")
	for _, path := range []string{"/docs/sub/", "/docs/sub2/"} {
		if resp, _ := p.c.do("DELETE", path, nil, ""); resp.StatusCode != 204 {
			t.Fatalf("DELETE %s in the plain directory: %d", path, resp.StatusCode)
		}
	}
	if st, hrefs, _ := p.c.hrefs("/docs/", "1"); st != 207 || strings.Join(hrefs, " ") != "/docs/ /docs/a.txt" {
		t.Fatalf("plain listing: %d %v", st, hrefs)
	}
}

// Concurrent PUTs of the same new paths must leave every path live on exactly one member: the
// probe and the commit it justifies never interleave with another write to the pool.
func TestPoolWebDAVConcurrentPutsOfOnePath(t *testing.T) {
	p := newPoolDAV(t, true, true)
	const paths, writers = 6, 8
	var wg sync.WaitGroup
	for i := 0; i < paths; i++ {
		for w := 0; w < writers; w++ {
			wg.Add(1)
			go func(i, w int) {
				defer wg.Done()
				path := fmt.Sprintf("/raw/race/IMG_%d.CR3", i)
				if w%2 == 1 {
					path = fmt.Sprintf("/raw/race-%d.bin", i)
				}
				resp, _ := p.c.do("PUT", path, nil, fmt.Sprintf("writer %d", w))
				if resp.StatusCode != 201 && resp.StatusCode != 204 && resp.StatusCode != 409 {
					t.Errorf("PUT %s: %d", path, resp.StatusCode)
				}
			}(i, w)
		}
	}
	wg.Wait()
	for i := 0; i < paths; i++ {
		if got := p.holders(fmt.Sprintf("race-%d.bin", i)); len(got) != 1 {
			t.Fatalf("race-%d.bin is live on members %v, want exactly one", i, got)
		}
	}
	// /raw/race does not exist, so those PUTs are 409 and write nothing.
	if st, _, _ := p.c.hrefs("/raw/race/", "1"); st != 404 {
		t.Fatalf("a PUT below a missing collection created it: %d", st)
	}
}

// BenchmarkPoolPlacementProbe measures what placement adds to an upload into a large folder
// (SHARED-MODE-PLAN.md §7): the probe of a new file in a folder of 10,000 files, and the whole
// decision the commit of a PUT makes. It is not run by `go test` without -bench, and is skipped
// with -short.
//
//	make build-server
//	go test -run '^$' -bench PoolPlacementProbe -benchtime 500x -timeout 30m ./dav   (with the cgo flags of linux/server.mk)
func BenchmarkPoolPlacementProbe(b *testing.B) {
	if testing.Short() {
		b.Skip("fills a folder with 10,000 files")
	}
	const files = 10000
	root := b.TempDir()
	state := filepath.Join(root, "state")
	cli := os.Getenv("OKDISK_TEST_CLI")
	if cli == "" {
		cli = "../../build/okdiskctl"
	}
	if _, err := os.Stat(cli); err != nil {
		b.Skipf("okdiskctl not built at %s", cli)
	}
	ctl := func(args ...string) map[string]any {
		b.Helper()
		return cliJSON(b, cli, state, args...)
	}
	p, err := pool.NewPool(strings.Repeat("ab", 16), "raw", 1765324800, pool.DefaultSettings())
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		store := filepath.Join(root, fmt.Sprintf("store-%d", i))
		if err := os.Mkdir(store, 0o700); err != nil {
			b.Fatal(err)
		}
		storeID := ctl("register", store)["id"].(string)
		seq, _ := p.TakeSeq()
		name, _ := p.MemberDirName(seq)
		if err := p.AddMember(seq, ctl("mkdir", name, "1", storeID)["id"].(string)); err != nil {
			b.Fatal(err)
		}
	}
	core := NewCore(state)
	src := filepath.Join(root, "src")
	if err := os.WriteFile(src, []byte("x"), 0o600); err != nil {
		b.Fatal(err)
	}
	fill := time.Now()
	for i := 0; i < files; i++ {
		// 9 files of 10 on member 1, the rest on member 2, raw files and sidecars.
		m := p.Members[0]
		if i%10 == 9 {
			m = p.Members[1]
		}
		ext := "CR3"
		if i%2 == 1 {
			ext = "xmp"
		}
		if _, err := core.Put(m.DirID, fmt.Sprintf("shoot/IMG_%05d.%s", i/2, ext), src, false, nil); err != nil {
			b.Fatal(err)
		}
	}
	b.Logf("filled shoot/ with %d files in %s", files, time.Since(fill).Round(time.Millisecond))

	ids := []string{p.Members[0].DirID, p.Members[1].DirID}
	planner := pool.Planner{Pool: p, Probe: func(req pool.ProbeRequest) (pool.Facts, error) {
		return core.PoolProbe(req.MemberIDs, req.Args)
	}}
	// Warm the proof cache: the first probe of a member pays for its proof.
	if _, err := core.PoolProbe(ids, pool.PathProbeArgs("shoot")); err != nil {
		b.Fatal(err)
	}

	b.Run("probe", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			path := fmt.Sprintf("shoot/NEW_%07d.CR3", i)
			facts, err := core.PoolProbe(ids, pool.FileProbeArgs(p.Settings, path))
			if err != nil {
				b.Fatal(err)
			}
			if facts.Members[0].GroupFiles != 1000 { // OKD_DAV_POOL_GROUP_CAP
				b.Fatalf("group count: %d", facts.Members[0].GroupFiles)
			}
		}
	})
	b.Run("probe-sidecar", func(b *testing.B) {
		// A sidecar of an existing raw file: the stem scan finds its sibling.
		for i := 0; i < b.N; i++ {
			path := fmt.Sprintf("shoot/IMG_%05d.pp3", i%(files/2))
			facts, err := core.PoolProbe(ids, pool.FileProbeArgs(p.Settings, path))
			if err != nil {
				b.Fatal(err)
			}
			if facts.Members[0].StemFiles+facts.Members[1].StemFiles == 0 {
				b.Fatal("the stem scan found nothing")
			}
		}
	})
	b.Run("probe-path-only", func(b *testing.B) {
		// No stem or group scan: what is left is the read proof of each member and two point
		// lookups.
		for i := 0; i < b.N; i++ {
			if _, err := core.PoolProbe(ids, pool.PathProbeArgs(fmt.Sprintf("shoot/NEW_%07d.CR3", i))); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("put-decision", func(b *testing.B) {
		// Everything the pool layer adds to the commit of a PUT: the placement, and the parent
		// folder (answered from the same probe here, because the member holds the folder).
		for i := 0; i < b.N; i++ {
			path := fmt.Sprintf("shoot/NEW_%07d.CR3", i)
			place, err := planner.Upload(path, 1<<20)
			if err != nil {
				b.Fatal(err)
			}
			if st, err := planner.UploadParent(path, place); err != nil || !st.OnMember {
				b.Fatal(st, err)
			}
		}
	})

	// For scale: a plain R=1 directory with the same 10,000 files, and the two lookups a PUT
	// into it makes (the path, then its parent).
	plain := ctl("mkdir", "plain", "1")["id"].(string)
	for i := 0; i < files; i++ {
		ext := "CR3"
		if i%2 == 1 {
			ext = "xmp"
		}
		if _, err := core.Put(plain, fmt.Sprintf("shoot/IMG_%05d.%s", i/2, ext), src, false, nil); err != nil {
			b.Fatal(err)
		}
	}
	b.Run("plain-put-lookups", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_, _ = core.Lookup("/plain/shoot/NEW.CR3", false)
			if _, err := core.Lookup("/plain/shoot", false); err != nil {
				b.Fatal(err)
			}
		}
	})

	// A second, almost empty pool in the same catalog: the probe's cost follows the size of the
	// members it proves, not the size of the catalog.
	small, err := pool.NewPool(strings.Repeat("cd", 16), "small", 1765324800, pool.DefaultSettings())
	if err != nil {
		b.Fatal(err)
	}
	stores := ctl("status")["stores"].([]any)
	for _, st := range stores {
		seq, _ := small.TakeSeq()
		name, _ := small.MemberDirName(seq)
		if err := small.AddMember(seq, ctl("mkdir", name, "1", st.(map[string]any)["id"].(string))["id"].(string)); err != nil {
			b.Fatal(err)
		}
	}
	for i := 0; i < 10; i++ {
		if _, err := core.Put(small.Members[i%2].DirID, fmt.Sprintf("shoot/IMG_%05d.CR3", i), src, false, nil); err != nil {
			b.Fatal(err)
		}
	}
	smallIDs := []string{small.Members[0].DirID, small.Members[1].DirID}
	b.Run("probe-10-file-pool", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := core.PoolProbe(smallIDs, pool.FileProbeArgs(small.Settings, fmt.Sprintf("shoot/NEW_%07d.CR3", i))); err != nil {
				b.Fatal(err)
			}
		}
	})
}
