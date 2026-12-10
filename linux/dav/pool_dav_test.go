package dav

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"okdisk/pool"
)

type davClient struct {
	t    *testing.T
	base string
}

func (c davClient) do(method, path string, headers map[string]string, body string) (*http.Response, string) {
	c.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, c.base+path, rd)
	if err != nil {
		c.t.Fatal(err)
	}
	for k, v := range headers {
		if k == "Destination" && strings.HasPrefix(v, "/") {
			v = c.base + v
		}
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	data, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(data)
}

// hrefs returns the sorted hrefs of a PROPFIND response.
func (c davClient) hrefs(path, depth string) (int, []string, string) {
	c.t.Helper()
	resp, body := c.do("PROPFIND", path, map[string]string{"Depth": depth}, "")
	var out []string
	rest := body
	for {
		i := strings.Index(rest, "<D:href>")
		if i < 0 {
			break
		}
		rest = rest[i+len("<D:href>"):]
		j := strings.Index(rest, "</D:href>")
		if j < 0 {
			break
		}
		out = append(out, rest[:j])
		rest = rest[j:]
	}
	sort.Strings(out)
	return resp.StatusCode, out, body
}

// poolDAV is a pool environment with a plain directory next to it and an in-process server.
type poolDAV struct {
	*poolEnv
	srv    *Server
	c      davClient
	docsID string
}

func newPoolDAV(t *testing.T, writable bool, withPools bool) *poolDAV {
	t.Helper()
	e := newPoolEnv(t, "raw", 2)
	seedShoot(e)
	docsID := e.ctl("mkdir", "docs", "2")["id"].(string)
	src := filepath.Join(e.root, "plain.tmp")
	if err := os.WriteFile(src, []byte("plain file"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.ctl("put", docsID, "a.txt", src)

	srv, err := newServer(e.state, true, 64<<20, writable)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.cleanup)
	if withPools {
		srv.SetPools(fixedPools{e.reg})
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return &poolDAV{poolEnv: e, srv: srv, c: davClient{t: t, base: ts.URL}, docsID: docsID}
}

// memberFiles lists the live files of every member through the core, to prove that a refused
// write changed nothing.
func (p *poolDAV) memberFiles() string {
	p.t.Helper()
	var all []string
	for _, m := range p.members {
		doc := p.ctl("list", m.DirID)
		files, _ := doc["files"].([]any)
		for _, f := range files {
			fm := f.(map[string]any)
			all = append(all, m.DirID[:4]+":"+fm["path"].(string)+":"+fm["sha256"].(string))
		}
	}
	return strings.Join(all, "\n")
}

func TestPoolWebDAVRootListingReadsAndRanges(t *testing.T) {
	p := newPoolDAV(t, true, true)

	// The root shows the pool once and never a member directory.
	st, hrefs, body := p.c.hrefs("/", "1")
	if st != 207 || strings.Join(hrefs, " ") != "/ /docs/ /raw/" {
		t.Fatalf("root PROPFIND: %d %v", st, hrefs)
	}
	if strings.Contains(body, "okdisk-pool") {
		t.Fatalf("a member directory leaked into the root listing:\n%s", body)
	}

	// Union listing with merged folders.
	st, hrefs, _ = p.c.hrefs("/raw/", "1")
	if st != 207 || strings.Join(hrefs, " ") != "/raw/ /raw/empty/ /raw/root.txt /raw/shoot-a/ /raw/shoot-b/ /raw/top.bin" {
		t.Fatalf("pool PROPFIND: %d %v", st, hrefs)
	}
	st, hrefs, body = p.c.hrefs("/raw/shoot-a/", "1")
	if st != 207 || len(hrefs) != 10 || !strings.Contains(body, "/raw/shoot-a/IMG_1.CR3</D:href>") ||
		!strings.Contains(body, "/raw/shoot-a/IMG_2.CR3</D:href>") || !strings.Contains(body, "/raw/shoot-a/IMG_1.d/</D:href>") {
		t.Fatalf("merged folder PROPFIND: %d %v", st, hrefs)
	}
	// Depth 0 on a file, on the pool and on a folder; a missing path is 404.
	st, hrefs, body = p.c.hrefs("/raw/top.bin", "0")
	if st != 207 || len(hrefs) != 1 || !strings.Contains(body, "<D:getcontentlength>11</D:getcontentlength>") || !strings.Contains(body, "<D:getetag>") {
		t.Fatalf("file PROPFIND: %d %v\n%s", st, hrefs, body)
	}
	// A shared directory is read-only for now: only the read privilege is granted.
	_, body = p.c.do("PROPFIND", "/raw/", map[string]string{"Depth": "0", "Content-Type": "application/xml"},
		`<?xml version="1.0"?><D:propfind xmlns:D="DAV:"><D:prop><D:current-user-privilege-set/></D:prop></D:propfind>`)
	if !strings.Contains(body, "<D:read/>") || strings.Contains(body, "<D:write/>") {
		t.Fatalf("pool privileges: %s", body)
	}
	_, body = p.c.do("PROPFIND", "/docs/", map[string]string{"Depth": "0", "Content-Type": "application/xml"},
		`<?xml version="1.0"?><D:propfind xmlns:D="DAV:"><D:prop><D:current-user-privilege-set/></D:prop></D:propfind>`)
	if !strings.Contains(body, "<D:write/>") {
		t.Fatalf("plain directory privileges changed: %s", body)
	}
	if st, _, _ = p.c.hrefs("/raw/nope.bin", "0"); st != 404 {
		t.Fatalf("missing pool path: %d", st)
	}
	if st, _, _ = p.c.hrefs("/raw/shoot-a/nope/deeper", "1"); st != 404 {
		t.Fatalf("missing pool folder: %d", st)
	}

	// GET resolves the member: one file from each.
	resp, got := p.c.do("GET", "/raw/root.txt", nil, "")
	if resp.StatusCode != 200 || got != "one:root.txt" || resp.Header.Get("ETag") == "" || resp.Header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("GET from member 1: %d %q %v", resp.StatusCode, got, resp.Header)
	}
	etag := resp.Header.Get("ETag")
	if resp, got = p.c.do("GET", "/raw/shoot-b/IMG_9.CR3", nil, ""); resp.StatusCode != 200 || got != "two:shoot-b/IMG_9.CR3" {
		t.Fatalf("GET from member 2: %d %q", resp.StatusCode, got)
	}
	// Range, If-None-Match, If header and HEAD go through the reader plain directories use.
	if resp, got = p.c.do("GET", "/raw/root.txt", map[string]string{"Range": "bytes=4-7"}, ""); resp.StatusCode != 206 || got != "root" ||
		resp.Header.Get("Content-Range") != "bytes 4-7/12" {
		t.Fatalf("range GET: %d %q %q", resp.StatusCode, got, resp.Header.Get("Content-Range"))
	}
	if resp, _ = p.c.do("GET", "/raw/root.txt", map[string]string{"Range": "bytes=99-"}, ""); resp.StatusCode != 416 {
		t.Fatalf("unsatisfiable range: %d", resp.StatusCode)
	}
	if resp, _ = p.c.do("GET", "/raw/root.txt", map[string]string{"If-None-Match": etag}, ""); resp.StatusCode != 304 {
		t.Fatalf("If-None-Match: %d", resp.StatusCode)
	}
	if resp, got = p.c.do("GET", "/raw/root.txt", map[string]string{"If": "([" + etag + "])"}, ""); resp.StatusCode != 200 || got != "one:root.txt" {
		t.Fatalf("If header with the matching ETag: %d %q", resp.StatusCode, got)
	}
	if resp, _ = p.c.do("GET", "/raw/root.txt", map[string]string{"If": `(["0000"])`}, ""); resp.StatusCode != 412 {
		t.Fatalf("If header with another ETag: %d", resp.StatusCode)
	}
	if resp, got = p.c.do("HEAD", "/raw/root.txt", nil, ""); resp.StatusCode != 200 || got != "" || resp.Header.Get("Content-Length") != "12" || resp.Header.Get("ETag") != etag {
		t.Fatalf("HEAD: %d %v", resp.StatusCode, resp.Header)
	}
	// A folder and the pool itself have no bytes; a missing file is 404.
	for path, want := range map[string]int{"/raw/shoot-a": 403, "/raw/": 403, "/raw/missing.bin": 404, "/raw/root.txt/": 404} {
		if resp, _ = p.c.do("GET", path, nil, ""); resp.StatusCode != want {
			t.Fatalf("GET %s: %d, want %d", path, resp.StatusCode, want)
		}
	}
	// A member cannot be addressed by its directory name.
	memberName, _ := pool.MemberDirName(p.poolID, 1, p.name)
	if resp, _ = p.c.do("GET", "/"+memberName+"/root.txt", nil, ""); resp.StatusCode != 404 {
		t.Fatalf("GET through the member name: %d", resp.StatusCode)
	}
	// OPTIONS on a pool path advertises the read-only method set; a plain path keeps class 2.
	if resp, _ = p.c.do("OPTIONS", "/raw/root.txt", nil, ""); resp.Header.Get("Allow") != allowRO || resp.Header.Get("DAV") != "1" {
		t.Fatalf("OPTIONS on a pool path: %v", resp.Header)
	}
	if resp, _ = p.c.do("OPTIONS", "/docs/a.txt", nil, ""); resp.Header.Get("Allow") != allowRW {
		t.Fatalf("OPTIONS on a plain path: %v", resp.Header)
	}
}

func TestPoolWebDAVWritesAreRefused(t *testing.T) {
	p := newPoolDAV(t, true, true)
	before := p.memberFiles()

	lockBody := `<?xml version="1.0"?><D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockinfo>`
	patchBody := `<?xml version="1.0"?><D:propertyupdate xmlns:D="DAV:"><D:set><D:prop><x:a xmlns:x="urn:x">1</x:a></D:prop></D:set></D:propertyupdate>`
	cases := []struct {
		method, path string
		headers      map[string]string
		body         string
	}{
		{"PUT", "/raw/new.bin", nil, "data"},
		{"PUT", "/raw/root.txt", nil, "overwrite"},
		{"PUT", "/raw/shoot-a/IMG_3.CR3", map[string]string{"Expect": "100-continue"}, "data"},
		{"DELETE", "/raw/root.txt", nil, ""},
		{"DELETE", "/raw/shoot-a/", nil, ""},
		{"DELETE", "/raw/", nil, ""},
		{"MKCOL", "/raw/newdir", nil, ""},
		{"MOVE", "/raw/root.txt", map[string]string{"Destination": "/raw/moved.txt"}, ""},
		{"MOVE", "/raw/shoot-a/", map[string]string{"Destination": "/raw/shoot-z/"}, ""},
		{"COPY", "/raw/root.txt", map[string]string{"Destination": "/raw/copy.txt"}, ""},
		{"MOVE", "/raw/root.txt", map[string]string{"Destination": "/docs/root.txt"}, ""},
		{"PROPPATCH", "/raw/root.txt", map[string]string{"Content-Type": "application/xml"}, patchBody},
		{"LOCK", "/raw/root.txt", map[string]string{"Content-Type": "application/xml"}, lockBody},
		{"LOCK", "/raw/unmapped.bin", map[string]string{"Content-Type": "application/xml"}, lockBody},
		{"UNLOCK", "/raw/root.txt", map[string]string{"Lock-Token": "<urn:uuid:0>"}, ""},
	}
	for _, tc := range cases {
		resp, _ := p.c.do(tc.method, tc.path, tc.headers, tc.body)
		if resp.StatusCode != 405 || resp.Header.Get("Allow") != allowRO {
			t.Fatalf("%s %s: %d Allow=%q, want 405 with the read-only method set", tc.method, tc.path, resp.StatusCode, resp.Header.Get("Allow"))
		}
	}
	// From a plain directory into the pool: refused as any move across top-level directories.
	for _, m := range []string{"MOVE", "COPY"} {
		if resp, _ := p.c.do(m, "/docs/a.txt", map[string]string{"Destination": "/raw/a.txt"}, ""); resp.StatusCode != 409 {
			t.Fatalf("%s into the pool: %d, want 409", m, resp.StatusCode)
		}
	}
	if after := p.memberFiles(); after != before {
		t.Fatalf("a refused write changed a member:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if st, hrefs, _ := p.c.hrefs("/raw/", "1"); st != 207 || len(hrefs) != 6 {
		t.Fatalf("pool listing after the refused writes: %d %v", st, hrefs)
	}

	// The plain directory next to the pool is written exactly as before.
	if resp, _ := p.c.do("PUT", "/docs/new.txt", nil, "fresh"); resp.StatusCode != 201 {
		t.Fatalf("PUT into the plain directory: %d", resp.StatusCode)
	}
	if resp, _ := p.c.do("MKCOL", "/docs/sub", nil, ""); resp.StatusCode != 201 {
		t.Fatalf("MKCOL in the plain directory: %d", resp.StatusCode)
	}
	if resp, _ := p.c.do("MOVE", "/docs/new.txt", map[string]string{"Destination": "/docs/sub/new.txt"}, ""); resp.StatusCode != 201 {
		t.Fatalf("MOVE in the plain directory: %d", resp.StatusCode)
	}
	if resp, got := p.c.do("GET", "/docs/sub/new.txt", nil, ""); resp.StatusCode != 200 || got != "fresh" {
		t.Fatalf("GET from the plain directory: %d %q", resp.StatusCode, got)
	}
	if resp, _ := p.c.do("DELETE", "/docs/sub/", nil, ""); resp.StatusCode != 204 {
		t.Fatalf("DELETE in the plain directory: %d", resp.StatusCode)
	}
	if st, hrefs, _ := p.c.hrefs("/docs/", "1"); st != 207 || strings.Join(hrefs, " ") != "/docs/ /docs/a.txt" {
		t.Fatalf("plain listing: %d %v", st, hrefs)
	}
}

func TestPoolWebDAVOneStoreOffline(t *testing.T) {
	p := newPoolDAV(t, false, true)
	p.offline(1) // the store of member 2

	// Listed from the index: name, size and the rest of the row are still there.
	st, hrefs, body := p.c.hrefs("/raw/", "1")
	if st != 207 || strings.Join(hrefs, " ") != "/raw/ /raw/empty/ /raw/root.txt /raw/shoot-a/ /raw/shoot-b/ /raw/top.bin" {
		t.Fatalf("degraded pool PROPFIND: %d %v", st, hrefs)
	}
	if !strings.Contains(body, "<D:getcontentlength>11</D:getcontentlength>") {
		t.Fatalf("the offline file lost its size:\n%s", body)
	}
	if st, hrefs, _ = p.c.hrefs("/raw/shoot-b/", "1"); st != 207 || strings.Join(hrefs, " ") != "/raw/shoot-b/ /raw/shoot-b/IMG_9.CR3" {
		t.Fatalf("folder that lives only on the offline member: %d %v", st, hrefs)
	}
	if st, hrefs, _ = p.c.hrefs("/raw/top.bin", "0"); st != 207 || len(hrefs) != 1 {
		t.Fatalf("stat of an offline file: %d %v", st, hrefs)
	}

	// Reads of it answer 503 with Retry-After; no byte is served from the unproven member.
	for _, m := range []string{"GET", "HEAD"} {
		for _, path := range []string{"/raw/top.bin", "/raw/shoot-b/IMG_9.CR3", "/raw/shoot-a/IMG_2.CR3"} {
			resp, got := p.c.do(m, path, map[string]string{"Range": "bytes=0-1"}, "")
			if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "30" || got != "" {
				t.Fatalf("%s %s with its store offline: %d Retry-After=%q body=%q", m, path, resp.StatusCode, resp.Header.Get("Retry-After"), got)
			}
		}
	}
	// The rest of the pool reads normally.
	if resp, got := p.c.do("GET", "/raw/shoot-a/IMG_1.CR3", nil, ""); resp.StatusCode != 200 || got != "one:shoot-a/IMG_1.CR3" {
		t.Fatalf("GET on the online member: %d %q", resp.StatusCode, got)
	}
	// So does the replicated directory, which still has one of its two stores.
	if resp, got := p.c.do("GET", "/docs/a.txt", nil, ""); resp.StatusCode != 200 || got != "plain file" {
		t.Fatalf("GET from the plain directory: %d %q", resp.StatusCode, got)
	}

	p.online(1)
	if resp, got := p.c.do("GET", "/raw/top.bin", nil, ""); resp.StatusCode != 200 || got != "two:top.bin" {
		t.Fatalf("GET after the store returned: %d %q", resp.StatusCode, got)
	}
}

func TestPoolWebDAVACLUsesPoolID(t *testing.T) {
	p := newPoolDAV(t, true, true)
	setACL := func(rules ...ACLRule) {
		t.Helper()
		acl, err := ParseACL(rules)
		if err != nil {
			t.Fatal(err)
		}
		p.srv.SetPolicy(true, acl)
	}

	// A rule naming the pool id opens the pool and nothing else.
	setACL(ACLRule{Client: "127.0.0.1", Dir: p.poolID, Access: "ro"})
	if st, hrefs, _ := p.c.hrefs("/", "1"); st != 207 || strings.Join(hrefs, " ") != "/ /raw/" {
		t.Fatalf("root with a pool rule: %d %v", st, hrefs)
	}
	if resp, got := p.c.do("GET", "/raw/root.txt", nil, ""); resp.StatusCode != 200 || got != "one:root.txt" {
		t.Fatalf("GET with a pool rule: %d %q", resp.StatusCode, got)
	}
	if st, _, _ := p.c.hrefs("/raw/shoot-a/", "1"); st != 207 {
		t.Fatalf("PROPFIND with a pool rule: %d", st)
	}
	if resp, _ := p.c.do("GET", "/docs/a.txt", nil, ""); resp.StatusCode != 403 {
		t.Fatalf("the plain directory must stay closed: %d", resp.StatusCode)
	}
	if resp, _ := p.c.do("PUT", "/raw/x.bin", nil, "x"); resp.StatusCode != 403 {
		t.Fatalf("a read-only client writing to the pool: %d", resp.StatusCode)
	}

	// Read-write on the pool id still cannot write: the pool is read-only for now.
	setACL(ACLRule{Client: "127.0.0.1", Dir: p.poolID, Access: "rw"})
	if resp, _ := p.c.do("PUT", "/raw/x.bin", nil, "x"); resp.StatusCode != 405 || resp.Header.Get("Allow") != allowRO {
		t.Fatalf("a read-write client writing to the pool: %d %q", resp.StatusCode, resp.Header.Get("Allow"))
	}

	// Rules naming member ids are never matched: not at the root, not for a read.
	setACL(ACLRule{Client: "127.0.0.1", Dir: p.member(1).DirID, Access: "rw"},
		ACLRule{Client: "127.0.0.1", Dir: p.member(2).DirID, Access: "rw"})
	if st, _, _ := p.c.hrefs("/", "1"); st != 403 {
		t.Fatalf("root with member rules only: %d", st)
	}
	if resp, _ := p.c.do("GET", "/raw/root.txt", nil, ""); resp.StatusCode != 403 {
		t.Fatalf("GET with member rules only: %d", resp.StatusCode)
	}

	// A rule on the plain directory does not open the pool.
	setACL(ACLRule{Client: "127.0.0.1", Dir: p.docsID, Access: "rw"})
	if st, hrefs, _ := p.c.hrefs("/", "1"); st != 207 || strings.Join(hrefs, " ") != "/ /docs/" {
		t.Fatalf("root with a plain rule: %d %v", st, hrefs)
	}
	if resp, _ := p.c.do("GET", "/raw/root.txt", nil, ""); resp.StatusCode != 403 {
		t.Fatalf("the pool must stay closed: %d", resp.StatusCode)
	}
	if resp, _ := p.c.do("PUT", "/docs/acl.txt", nil, "ok"); resp.StatusCode != 201 {
		t.Fatalf("PUT into the plain directory with its rule: %d", resp.StatusCode)
	}
}

func TestPoolWebDAVNameClashFallsBack(t *testing.T) {
	// The pool is called "docs", like the plain directory created next to it by hand.
	e := newPoolEnv(t, "docs", 2)
	e.put(1, "pooled.txt", "in the pool")
	docsID := e.ctl("mkdir", "docs", "1")["id"].(string)
	src := filepath.Join(e.root, "plain.tmp")
	if err := os.WriteFile(src, []byte("plain"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.ctl("put", docsID, "plain.txt", src)

	srv, err := newServer(e.state, true, 64<<20, false)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.cleanup()
	srv.SetPools(fixedPools{e.reg})
	ts := httptest.NewServer(srv)
	defer ts.Close()
	c := davClient{t: t, base: ts.URL}

	fallback := pool.FallbackName("docs", e.poolID)
	st, hrefs, _ := c.hrefs("/", "1")
	if st != 207 || strings.Join(hrefs, " ") != "/ /docs/ /"+fallback+"/" {
		t.Fatalf("root with a name clash: %d %v", st, hrefs)
	}
	if resp, got := c.do("GET", "/docs/plain.txt", nil, ""); resp.StatusCode != 200 || got != "plain" {
		t.Fatalf("the plain directory keeps its name: %d %q", resp.StatusCode, got)
	}
	if resp, _ := c.do("GET", "/docs/pooled.txt", nil, ""); resp.StatusCode != 404 {
		t.Fatalf("the pool must not answer under the clashing name: %d", resp.StatusCode)
	}
	if resp, got := c.do("GET", "/"+fallback+"/pooled.txt", nil, ""); resp.StatusCode != 200 || got != "in the pool" {
		t.Fatalf("the pool under its fallback name: %d %q", resp.StatusCode, got)
	}
}

func TestStandaloneWebDAVHidesMembersAndServesNoPool(t *testing.T) {
	// No registry: this is what the standalone okdisk-dav has (plan §3.9).
	p := newPoolDAV(t, true, false)
	st, hrefs, body := p.c.hrefs("/", "1")
	if st != 207 || strings.Join(hrefs, " ") != "/ /docs/" || strings.Contains(body, "okdisk-pool") {
		t.Fatalf("standalone root: %d %v", st, hrefs)
	}
	if resp, _ := p.c.do("GET", "/raw/root.txt", nil, ""); resp.StatusCode != 404 {
		t.Fatalf("a pool must not be served without a registry: %d", resp.StatusCode)
	}
	memberName, _ := pool.MemberDirName(p.poolID, 1, p.name)
	for _, path := range []string{"/" + memberName + "/root.txt", "/.okdisk-pool/", "/" + strings.ReplaceAll(memberName, "/", "%2F") + "/root.txt"} {
		if resp, _ := p.c.do("GET", path, nil, ""); resp.StatusCode != 404 && resp.StatusCode != 400 {
			t.Fatalf("GET %s: %d, a member must not be reachable", path, resp.StatusCode)
		}
		if resp, _ := p.c.do("PUT", path, nil, "x"); resp.StatusCode < 400 {
			t.Fatalf("PUT %s: %d, a member must not be writable", path, resp.StatusCode)
		}
	}
	if resp, got := p.c.do("GET", "/docs/a.txt", nil, ""); resp.StatusCode != 200 || got != "plain file" {
		t.Fatalf("plain directory: %d %q", resp.StatusCode, got)
	}
	// A rule naming a member id grants nothing at the root either.
	acl, err := ParseACL([]ACLRule{{Client: "127.0.0.1", Dir: p.member(1).DirID, Access: "rw"}})
	if err != nil {
		t.Fatal(err)
	}
	p.srv.SetPolicy(true, acl)
	if st, _, _ := p.c.hrefs("/", "1"); st != 403 {
		t.Fatalf("standalone root with a member rule: %d", st)
	}
	if !bytes.Contains([]byte(p.memberFiles()), []byte("root.txt")) {
		t.Fatal("the members lost their files")
	}
}
