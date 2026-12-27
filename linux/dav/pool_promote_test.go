package dav

import (
	"bufio"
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

// MOVE and COPY across top-level directories over WebDAV against a real core.
//
// Plain-to-plain cross-directory MOVE and COPY work server-side (copy, verify, then delete the
// source). Cross-directory MOVE and COPY with a shared directory (pool) on either side are
// refused with 405 Method Not Allowed (with an Allow header) AFTER preconditions, ACLs, and
// WebDAV lock checks, leaving both sides untouched (use POST /v1/dirs/<dir>/transfer for pool
// transfers).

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

func (p *promoteDAV) plainFiles(dirID string) string {
	p.t.Helper()
	var out []string
	for _, f := range p.ctl("list", dirID)["files"].([]any) {
		fm := f.(map[string]any)
		out = append(out, fm["path"].(string)+":"+fm["sha256"].(string))
	}
	return strings.Join(out, " ")
}

func (p *promoteDAV) wantPlain(dirID, path, content string) {
	p.t.Helper()
	if !strings.Contains(" "+p.plainFiles(dirID)+" ", " "+path+":"+sha(content)+" ") {
		p.t.Fatalf("%s is not %q in the plain directory: %s", path, content, p.plainFiles(dirID))
	}
}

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
	if resp.StatusCode == 405 && resp.Header.Get("Allow") == "" {
		p.t.Fatalf("%s %s -> %s: 405 without Allow header", method, from, to)
	}
	if resp.StatusCode == 503 && resp.Header.Get("Retry-After") == "" {
		p.t.Fatalf("%s %s -> %s: 503 without Retry-After", method, from, to)
	}
	return body
}

var noOverwrite = map[string]string{"Overwrite": "F"}

// Cross-directory MOVE/COPY involving a shared directory on either side must return 405 with
// an Allow header AFTER ACL, HTTP precondition, and WebDAV lock checks, changing nothing.
func TestPromoteWebDAVCrossDirSharedRefused405(t *testing.T) {
	p := newPromoteDAV(t, true)
	p.put("/picks/seed.txt", "seed", 201)
	p.put("/picks/locked.txt", "locked", 201)
	before := p.everything()

	// Pool -> plain (file and folder) and plain -> pool (file and folder): 405 + Allow.
	p.move("/raw/shoot-a/IMG_2.CR3", "/picks/IMG_2.CR3", nil, 405)
	p.copy("/raw/root.txt", "/picks/root-copy.txt", nil, 405)
	p.move("/raw/shoot-a", "/picks/shoot-a", nil, 405)
	p.copy("/raw/shoot-b", "/picks/b-copy", nil, 405)
	p.move("/picks/seed.txt", "/raw/seed.txt", nil, 405)
	p.copy("/picks/seed.txt", "/raw/seed-copy.txt", nil, 405)

	// HTTP preconditions run BEFORE the 405 check.
	p.move("/raw/root.txt", "/picks/seed.txt", map[string]string{"If-Match": `"0000"`}, 412)
	p.copy("/picks/seed.txt", "/raw/root.txt", map[string]string{"If-Match": `"0000"`}, 412)

	// WebDAV locks run BEFORE the 405 check: locked destination -> 423; with lock token -> 405.
	lockBody := `<?xml version="1.0"?><D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockinfo>`
	xml := map[string]string{"Content-Type": "application/xml"}
	resp, _ := p.c.do("LOCK", "/picks/locked.txt", xml, lockBody)
	if resp.StatusCode != 200 {
		t.Fatalf("LOCK: %d", resp.StatusCode)
	}
	token := resp.Header.Get("Lock-Token")
	p.move("/raw/root.txt", "/picks/locked.txt", nil, 423)
	p.copy("/raw/root.txt", "/picks/locked.txt", nil, 423)
	p.move("/raw/root.txt", "/picks/locked.txt", map[string]string{"If": "<" + p.c.base + "/picks/locked.txt> (" + token + ")"}, 405)
	p.copy("/raw/root.txt", "/picks/locked.txt", map[string]string{"If": "<" + p.c.base + "/picks/locked.txt> (" + token + ")"}, 405)
	if r, _ := p.c.do("UNLOCK", "/picks/locked.txt", map[string]string{"Lock-Token": token}, ""); r.StatusCode != 204 {
		t.Fatalf("UNLOCK: %d", r.StatusCode)
	}

	// ACL checks run BEFORE the 405 check.
	setACL := func(rules ...ACLRule) {
		t.Helper()
		acl, err := ParseACL(rules)
		if err != nil {
			t.Fatal(err)
		}
		p.srv.SetPolicy(true, acl)
	}
	rule := func(dir, access string) ACLRule { return ACLRule{Client: "127.0.0.1", Dir: dir, Access: access} }
	setACL(rule(p.poolID, "ro"), rule(p.picksID, "ro"))
	p.move("/raw/root.txt", "/picks/acl.txt", nil, 403)
	p.copy("/raw/root.txt", "/picks/acl.txt", nil, 403)
	setACL(rule(p.poolID, "ro"), rule(p.picksID, "rw"))
	p.move("/raw/root.txt", "/picks/acl.txt", nil, 403) // MOVE needs rw on source
	p.copy("/raw/root.txt", "/picks/acl.txt", nil, 405) // COPY authorized -> hits shared-dir 405
	setACL(rule(p.poolID, "rw"), rule(p.picksID, "rw"))
	p.move("/raw/root.txt", "/picks/acl.txt", nil, 405)
	p.copy("/picks/seed.txt", "/raw/acl.txt", nil, 405)
	p.srv.SetPolicy(true, nil)

	if after := p.everything(); after != before {
		t.Fatalf("refused cross-dir shared MOVE/COPY mutated state:\n%s\n--\n%s", before, after)
	}
}

func TestPromoteWebDAVPlainToPlainFilesAndFolders(t *testing.T) {
	p := newPromoteDAV(t, true)
	bins := p.binItems()

	// File MOVE between plain directories.
	p.move("/docs/a.txt", "/picks/a.txt", nil, 201)
	p.wantPlain(p.picksID, "a.txt", "plain file")
	if p.plainFiles(p.docsID) != "" {
		t.Fatalf("docs must be empty: %s", p.plainFiles(p.docsID))
	}
	if got := p.binItems(); got != bins+1 {
		t.Fatalf("bin items: %d, want %d", got, bins+1)
	}
	// Destination holds both replicas: either store alone serves it.
	for _, i := range []int{2, 3} {
		p.offline(i)
		p.get("/picks/a.txt", "plain file")
		p.online(i)
	}

	// COPY keeps the source, and mtime travels with a file.
	p.want("MKCOL", "/picks/best", nil, 201)
	if resp, _ := p.c.do("PUT", "/docs/dated.txt", map[string]string{"X-OC-Mtime": "1700000000"}, "dated"); resp.StatusCode != 201 {
		t.Fatalf("PUT with mtime: %d", resp.StatusCode)
	}
	p.copy("/docs/dated.txt", "/picks/best/dated.txt", nil, 201)
	p.wantPlain(p.docsID, "dated.txt", "dated")
	if _, body := p.c.do("PROPFIND", "/picks/best/dated.txt", map[string]string{"Depth": "0"}, ""); !strings.Contains(body, "Tue, 14 Nov 2023 22:13:20 GMT") {
		t.Fatalf("mtime was lost:\n%s", body)
	}

	// Empty file.
	p.put("/docs/empty.bin", "", 201)
	p.move("/docs/empty.bin", "/picks/empty.bin", nil, 201)
	p.wantPlain(p.picksID, "empty.bin", "")
	p.get("/picks/empty.bin", "")

	// Nested folder with explicit empty subfolder.
	p.want("MKCOL", "/docs/album", nil, 201)
	p.want("MKCOL", "/docs/album/sub", nil, 201)
	p.want("MKCOL", "/docs/album/empty-sub", nil, 201)
	p.put("/docs/album/one.txt", "one", 201)
	p.put("/docs/album/sub/two.txt", "two", 201)
	p.move("/docs/album", "/picks/album", nil, 201)
	p.wantPlain(p.picksID, "album/one.txt", "one")
	p.wantPlain(p.picksID, "album/sub/two.txt", "two")
	if l := p.listing("/picks/album/"); !strings.Contains(l, "/picks/album/empty-sub/") || !strings.Contains(l, "/picks/album/sub/") {
		t.Fatalf("folders at destination: %s", l)
	}
	p.want("PROPFIND", "/docs/album/", map[string]string{"Depth": "0"}, 404)

	// Depth: 0 COPY copies only the collection shell; Depth: 0 MOVE on collection is 400.
	p.copy("/picks/album", "/docs/shell", map[string]string{"Depth": "0"}, 201)
	if l := p.listing("/docs/shell/"); l != "/docs/shell/" {
		t.Fatalf("Depth: 0 must copy collection only: %s", l)
	}
	p.move("/picks/album", "/docs/moved", map[string]string{"Depth": "0"}, 400)

	// Missing source / top-level destination / missing dest dir.
	p.move("/docs/nosuch.bin", "/picks/nosuch.bin", nil, 404)
	p.move("/docs/dated.txt", "/picks", nil, 403)
	p.move("/docs/dated.txt", "/nodir/dated.txt", nil, 409)
}

func TestPromoteWebDAVDestinationRulesPlain(t *testing.T) {
	p := newPromoteDAV(t, true)
	p.put("/picks/a.txt", "another a", 201)
	p.put("/picks/same.txt", "plain file", 201)
	p.put("/picks/afile", "a file", 201)
	p.want("MKCOL", "/picks/folder", nil, 201)
	p.want("MKCOL", "/docs/dir", nil, 201)
	p.put("/docs/dir/x.txt", "ex", 201)

	refused := func(method, from, to string, headers map[string]string, want int) {
		t.Helper()
		before := p.everything()
		p.xfer(method, from, to, headers, want)
		if after := p.everything(); after != before {
			t.Fatalf("%s %s -> %s (%d) changed something", method, from, to, want)
		}
	}
	refused("MOVE", "/docs/a.txt", "/picks/a.txt", noOverwrite, 412)
	refused("COPY", "/docs/a.txt", "/picks/a.txt", noOverwrite, 412)
	refused("MOVE", "/docs/a.txt", "/picks/nodir/a.txt", nil, 409)
	refused("MOVE", "/docs/a.txt", "/picks/afile/a.txt", nil, 409)
	refused("MOVE", "/docs/a.txt", "/picks/folder", nil, 409)
	refused("MOVE", "/docs/a.txt", "/picks/folder", noOverwrite, 412)
	refused("MOVE", "/docs/dir", "/picks/afile", nil, 409)
	refused("MOVE", "/docs/dir", "/picks/afile", noOverwrite, 412)
	refused("MOVE", "/docs/a.txt", "/picks/x.txt", map[string]string{"Overwrite": "maybe"}, 400)
	refused("COPY", "/docs/a.txt", "/picks/x.txt", map[string]string{"Depth": "1"}, 400)

	// Identical bytes at destination are not a conflict even with Overwrite: F.
	p.move("/docs/a.txt", "/picks/same.txt", noOverwrite, 204)
	p.wantPlain(p.picksID, "same.txt", "plain file")
	p.want("GET", "/docs/a.txt", nil, 404)

	// Partial merge with Overwrite: F returns 207 naming only the conflicting file.
	p.put("/docs/dir/y.txt", "why", 201)
	p.want("MKCOL", "/picks/dir", nil, 201)
	p.put("/picks/dir/x.txt", "older", 201)
	p.put("/picks/dir/keep.txt", "kept", 201)
	body := p.move("/docs/dir", "/picks/dir", noOverwrite, 207)
	if !strings.Contains(body, "<D:href>/docs/dir/x.txt</D:href><D:status>HTTP/1.1 412 Precondition Failed</D:status>") ||
		strings.Count(body, "<D:response>") != 1 {
		t.Fatalf("207 body:\n%s", body)
	}
	p.wantPlain(p.picksID, "dir/y.txt", "why")
	p.wantPlain(p.picksID, "dir/x.txt", "older")
	p.move("/docs/dir", "/picks/dir", nil, 204)
	p.wantPlain(p.picksID, "dir/x.txt", "ex")
	p.wantPlain(p.picksID, "dir/keep.txt", "kept")
	p.want("PROPFIND", "/docs/dir/", map[string]string{"Depth": "0"}, 404)
}

var errKilled = errors.New("simulated daemon kill")

func TestPromoteWebDAVKilledBetweenCopyAndDeleteThenRetriedPlain(t *testing.T) {
	for _, point := range []pool.TransferPoint{pool.TransferAfterCopy, pool.TransferAfterVerify} {
		for _, headers := range []map[string]string{nil, noOverwrite} {
			p := newPromoteDAV(t, true)
			p.srv.SetTransferHook(func(pt pool.TransferPoint, path string) error {
				if pt == point {
					return errKilled
				}
				return nil
			})
			p.move("/docs/a.txt", "/picks/a.txt", headers, 500)
			p.wantPlain(p.picksID, "a.txt", "plain file")
			p.wantPlain(p.docsID, "a.txt", "plain file")

			p.srv.SetTransferHook(nil)
			p.move("/docs/a.txt", "/picks/a.txt", headers, 204)
			p.wantPlain(p.picksID, "a.txt", "plain file")
			p.want("GET", "/docs/a.txt", nil, 404)
		}
	}
}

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

func TestPromoteWebDAVDamagedCopyNeverDeletesSourcePlain(t *testing.T) {
	p := newPromoteDAV(t, true)
	p.srv.SetTransferHook(func(pt pool.TransferPoint, path string) error {
		if pt == pool.TransferAfterCopy {
			p.corruptObject("plain file", 2, 3)
		}
		return nil
	})
	resp, _ := p.c.do("MOVE", "/docs/a.txt", dest("/picks/a.txt"), "")
	if resp.StatusCode < 500 {
		t.Fatalf("damaged copy: %d, want 5xx", resp.StatusCode)
	}
	p.wantPlain(p.docsID, "a.txt", "plain file")
	p.srv.SetTransferHook(nil)
	if resp, _ = p.c.do("MOVE", "/docs/a.txt", dest("/picks/a.txt"), ""); resp.StatusCode < 500 {
		t.Fatalf("retry over damaged copy: %d, want 5xx", resp.StatusCode)
	}
	p.wantPlain(p.docsID, "a.txt", "plain file")
}

func TestPromoteWebDAVBetweenPlainDirectoriesWithoutPools(t *testing.T) {
	p := newPromoteDAV(t, false)
	p.want("MKCOL", "/docs/sub", nil, 201)
	p.put("/docs/sub/b.txt", "bee", 201)
	p.copy("/docs/a.txt", "/picks/a.txt", nil, 201)
	p.wantPlain(p.picksID, "a.txt", "plain file")
	p.wantPlain(p.docsID, "a.txt", "plain file")
	p.move("/docs/sub", "/picks/sub", nil, 201)
	p.wantPlain(p.picksID, "sub/b.txt", "bee")
	p.want("PROPFIND", "/docs/sub/", map[string]string{"Depth": "0"}, 404)
	p.move("/docs/a.txt", "/picks/a.txt", noOverwrite, 204)
	if p.plainFiles(p.docsID) != "" {
		t.Fatalf("docs must be empty: %s", p.plainFiles(p.docsID))
	}
	p.move("/picks/a.txt", "/.okdisk-pool/x.txt", nil, 409)
	p.wantPlain(p.picksID, "a.txt", "plain file")
}

func TestPromoteWebDAVPropertiesAndLocksFollowPlain(t *testing.T) {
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
			return ""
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

	p.put("/picks/locked.txt", "locked", 201)
	tok := lock("/picks/locked.txt")
	p.move("/docs/a.txt", "/picks/locked.txt", nil, 423)
	setProp("/docs/a.txt", "docprop")
	p.move("/docs/a.txt", "/picks/locked.txt", map[string]string{"If": "<" + p.c.base + "/picks/locked.txt> (" + tok + ")"}, 204)
	p.wantPlain(p.picksID, "locked.txt", "plain file")
	if got := prop("/picks/locked.txt"); got != "docprop" {
		t.Fatalf("property after MOVE: %q", got)
	}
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
	p.setAvail(map[int]int64{1: 50 * testGiB, 2: 80 * testGiB})
	p.want("MKCOL", "/raw/day-1", nil, 201)
	putWith("/raw/day-1/IMG_1.CR3", nil, 201)
	p.wantOn("day-1/IMG_1.CR3", 2)
	p.setAvail(map[int]int64{1: 90 * testGiB, 2: 60 * testGiB})
	p.want("MKCOL", "/raw/day-2", nil, 201)
	putWith("/raw/day-2/IMG_5.CR3", nil, 201)
	p.wantOn("day-2/IMG_5.CR3", 1)

	putWith("/raw/day-2/IMG_6.CR3", group("day-1"), 201)
	p.wantOn("day-2/IMG_6.CR3", 2)
	p.get("/raw/day-2/IMG_6.CR3", "body of /raw/day-2/IMG_6.CR3")
	if l := p.listing("/raw/day-2/"); l != "/raw/day-2/ /raw/day-2/IMG_5.CR3 /raw/day-2/IMG_6.CR3" {
		t.Fatalf("the folder is one folder: %s", l)
	}
	p.want("MKCOL", "/raw/day-2/jpg", nil, 201)
	putWith("/raw/day-2/jpg/IMG_6.JPG", group("day-1"), 201)
	p.wantOn("day-2/jpg/IMG_6.JPG", 2)
	putWith("/raw/day-2/IMG_5.xmp", group("day-1"), 201)
	p.wantOn("day-2/IMG_5.xmp", 1)
	putWith("/raw/day-2/IMG_5.CR3", group("day-1"), 204)
	p.wantOn("day-2/IMG_5.CR3", 1)
	putWith("/raw/day-2/IMG_7.CR3", group("no/such/group"), 201)
	p.wantOn("day-2/IMG_7.CR3", 1)

	before := p.memberFiles()
	for _, bad := range []string{"/day-1", "day-1/", "a//b", "../x", "a/./b", `a\b`} {
		putWith("/raw/day-2/bad.CR3", group(bad), 400)
	}
	if got := expectContinueWith(t, p.c.base, "/raw/day-2/bad-large.CR3", 2<<20, pool.GroupHeader+": ../x"); !strings.HasPrefix(got, "HTTP/1.1 400") {
		t.Fatalf("a bad group on a large PUT: %q", got)
	}
	if p.memberFiles() != before {
		t.Fatal("a refused PUT stored something")
	}
	putWith("/docs/grouped.txt", group("../x"), 201)
	putWith("/docs/grouped2.txt", group("day-1"), 201)
}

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
