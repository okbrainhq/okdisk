package dav

import (
	"io"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func extractDirID(t *testing.T, out string) string {
	t.Helper()
	idx := strings.Index(out, `"id":"`)
	if idx < 0 {
		t.Fatalf("unexpected mkdir output: %s", out)
	}
	return out[idx+6 : idx+6+32]
}

func TestParseACLValidationAndNormalization(t *testing.T) {
	dirA := strings.Repeat("a", 32)
	dirB := strings.Repeat("b", 32)

	// Empty rules => nil ACL (inactive)
	acl, err := ParseACL(nil)
	if err != nil || acl != nil {
		t.Fatalf("empty ACL expected (nil, nil), got (%v, %v)", acl, err)
	}

	// Valid rules with normalization
	acl, err = ParseACL([]ACLRule{
		{Client: " * ", Dir: "*", Access: "NONE", Note: "  default deny  "},
		{Client: "192.168.1.55/24", Dir: "*", Access: "RO"},
		{Client: "::ffff:192.168.1.10", Dir: dirA, Access: "RW", Note: "MacBook"},
		{Client: "fd7a:115c:a1e0::1", Dir: dirB, Access: "rw"},
	})
	if err != nil {
		t.Fatalf("ParseACL valid failed: %v", err)
	}
	got := acl.Rules()
	if len(got) != 4 {
		t.Fatalf("expected 4 rules, got %d", len(got))
	}
	if got[0].Client != "*" || got[0].Access != "none" || got[0].Note != "default deny" {
		t.Fatalf("rule 0 normalization mismatch: %+v", got[0])
	}
	if got[1].Client != "192.168.1.0/24" || got[1].Access != "ro" {
		t.Fatalf("rule 1 CIDR masking mismatch: %+v", got[1])
	}
	if got[2].Client != "192.168.1.10" || got[2].Access != "rw" {
		t.Fatalf("rule 2 IPv4-mapped unmap mismatch: %+v", got[2])
	}
	if got[3].Client != "fd7a:115c:a1e0::1" || !acl.HasAnyWrite() {
		t.Fatalf("rule 3 mismatch or HasAnyWrite false: %+v", got[3])
	}

	// Catch-all non-RW at the end makes HasAnyWrite false
	shadowed, err := ParseACL([]ACLRule{
		{Client: "192.168.1.10", Dir: "*", Access: "rw"},
		{Client: "*", Dir: "*", Access: "ro"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if shadowed.HasAnyWrite() {
		t.Fatal("expected HasAnyWrite=false when shadowed by final * -> * -> ro")
	}

	// Invalid cases
	badCases := [][]ACLRule{
		{{Client: "", Dir: "*", Access: "ro"}},
		{{Client: "not-an-ip", Dir: "*", Access: "ro"}},
		{{Client: "192.168.1.0/33", Dir: "*", Access: "ro"}},
		{{Client: "fe80::1%en0", Dir: "*", Access: "ro"}},
		{{Client: "::ffff:192.168.1.0/120", Dir: "*", Access: "ro"}},
		{{Client: "*", Dir: "", Access: "ro"}},
		{{Client: "*", Dir: "docs", Access: "ro"}},
		{{Client: "*", Dir: strings.Repeat("A", 32), Access: "ro"}},
		{{Client: "*", Dir: "*", Access: "admin"}},
		{{Client: "*", Dir: "*", Access: "ro", Note: "bad\nline"}},
		{{Client: "*", Dir: "*", Access: "ro", Note: strings.Repeat("x", MaxACLNoteRune+1)}},
	}
	for i, tc := range badCases {
		if _, err := ParseACL(tc); err == nil {
			t.Fatalf("case %d (%+v): expected error, got nil", i, tc)
		}
	}
}

func TestACLEvalPrecedence(t *testing.T) {
	dirDocs := strings.Repeat("1", 32)
	dirPhotos := strings.Repeat("2", 32)
	dirPrivate := strings.Repeat("3", 32)

	// User's example:
	// 1. No access
	// 2. Read ALL
	// 3. IP: Write ALL
	// 4. IP: <directory>: RW
	// 5. IP: <private>: No access
	acl, err := ParseACL([]ACLRule{
		{Client: "*", Dir: "*", Access: "none"},
		{Client: "*", Dir: "*", Access: "ro"},
		{Client: "192.168.1.50", Dir: "*", Access: "rw"},
		{Client: "192.168.1.60", Dir: dirPhotos, Access: "rw"},
		{Client: "192.168.1.99", Dir: dirPrivate, Access: "none"},
	})
	if err != nil {
		t.Fatal(err)
	}

	check := func(ipStr, dir string, want AccessLevel) {
		t.Helper()
		ip := netip.MustParseAddr(ipStr)
		if got := acl.Eval(ip, dir); got != want {
			t.Fatalf("Eval(%s, %s) = %s, want %s", ipStr, dir, got, want)
		}
	}

	check("10.0.0.1", dirDocs, AccessRO)
	check("10.0.0.1", dirPhotos, AccessRO)
	check("192.168.1.50", dirDocs, AccessRW)
	check("192.168.1.50", dirPrivate, AccessRW)
	check("::ffff:192.168.1.50", dirPrivate, AccessRW) // IPv4-mapped IPv6 matches IPv4 rule
	check("192.168.1.60", dirPhotos, AccessRW)
	check("192.168.1.60", dirDocs, AccessRO)
	check("192.168.1.99", dirDocs, AccessRO)
	check("192.168.1.99", dirPrivate, AccessNone)
}

func TestWebDAVACLEnforcementEndToEnd(t *testing.T) {
	env := newTestEnv(t, 1) // creates "docs"
	dirDocs := env.dirID
	dirPhotos := extractDirID(t, env.run(t, "mkdir", "photos", "1"))
	dirPrivate := extractDirID(t, env.run(t, "mkdir", "private", "1"))

	writeSeed := func(dirID, name, content string) {
		p := filepath.Join(env.root, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		env.run(t, "put", dirID, name, p)
	}
	writeSeed(dirDocs, "doc.txt", "doc-content")
	writeSeed(dirPhotos, "pic.txt", "pic-content")
	writeSeed(dirPrivate, "secret.txt", "top-secret")

	srv, err := newServer(env.state, false, 16<<20, false)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.cleanup()

	doDAV := func(remoteAddr, method, target, body string, hdrs map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, "http://192.168.1.10:8773"+target, r)
		req.RemoteAddr = remoteAddr
		req.Host = "192.168.1.10:8773"
		req.RequestURI = target
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Policy 1: Allowlist-only mode (No access + specific IP write all + specific IP single-dir RW + CIDR RO with per-IP deny)
	acl1, err := ParseACL([]ACLRule{
		{Client: "*", Dir: "*", Access: "none"},
		{Client: "192.168.1.50", Dir: "*", Access: "rw"},
		{Client: "192.168.1.60", Dir: dirPhotos, Access: "rw"},
		{Client: "10.20.0.0/24", Dir: "*", Access: "ro"},
		{Client: "10.20.0.99", Dir: dirPrivate, Access: "none"},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.SetPolicy(false, acl1)

	// 1. Blocked IP (192.168.1.200) - even with spoofed X-Forwarded-For!
	spoofHdr := map[string]string{"X-Forwarded-For": "192.168.1.50"}
	for _, tc := range []struct {
		method, path string
		hdrs         map[string]string
	}{
		{"OPTIONS", "/", spoofHdr},
		{"PROPFIND", "/", map[string]string{"Depth": "1", "X-Forwarded-For": "192.168.1.50"}},
		{"GET", "/docs/doc.txt", spoofHdr},
		{"GET", "/nonexistent", spoofHdr},
		{"PUT", "/docs/x.txt", spoofHdr},
	} {
		rec := doDAV("192.168.1.200:54321", tc.method, tc.path, "", tc.hdrs)
		if rec.Code != 403 {
			t.Fatalf("blocked IP %s %s: got %d, want 403", tc.method, tc.path, rec.Code)
		}
	}

	// 2. Single-dir RW IP (192.168.1.60 -> photos RW ONLY)
	rec := doDAV("192.168.1.60:40001", "OPTIONS", "/", "", nil)
	if rec.Code != 200 || !strings.Contains(rec.Header().Get("Allow"), "PUT") || strings.Join(rec.Header()["DAV"], ",") != "1, 2" {
		t.Fatalf("single-dir RW OPTIONS /: code=%d allow=%q dav=%v", rec.Code, rec.Header().Get("Allow"), rec.Header()["DAV"])
	}
	rec = doDAV("192.168.1.60:40001", "PROPFIND", "/",
		`<D:propfind xmlns:D="DAV:"><D:prop><D:displayname/><D:current-user-privilege-set/></D:prop></D:propfind>`,
		map[string]string{"Depth": "1"})
	if rec.Code != 207 {
		t.Fatalf("single-dir RW PROPFIND /: code=%d", rec.Code)
	}
	pfBody := rec.Body.String()
	if !strings.Contains(pfBody, "/photos/") || !strings.Contains(pfBody, "<D:write/>") {
		t.Fatalf("expected /photos/ with write privilege in PROPFIND: %s", pfBody)
	}
	if strings.Contains(pfBody, "/docs/") || strings.Contains(pfBody, "/private/") {
		t.Fatalf("disallowed dirs leaked in root PROPFIND: %s", pfBody)
	}
	// Finder probe for /.DS_Store gets 404 (not 403)
	rec = doDAV("192.168.1.60:40001", "PROPFIND", "/.DS_Store", "", map[string]string{"Depth": "0"})
	if rec.Code != 404 {
		t.Fatalf("Finder /.DS_Store probe: got %d, want 404", rec.Code)
	}
	// Can read & write in /photos
	rec = doDAV("192.168.1.60:40001", "GET", "/photos/pic.txt", "", nil)
	if rec.Code != 200 || rec.Body.String() != "pic-content" {
		t.Fatalf("GET /photos/pic.txt: code=%d body=%q", rec.Code, rec.Body.String())
	}
	rec = doDAV("192.168.1.60:40001", "PUT", "/photos/new.txt", "uploaded", nil)
	if rec.Code != 201 {
		t.Fatalf("PUT /photos/new.txt: code=%d, want 201", rec.Code)
	}
	// Blocked from /docs and /private
	for _, tc := range []struct{ m, p string }{
		{"GET", "/docs/doc.txt"},
		{"PROPFIND", "/private/"},
		{"PUT", "/docs/hack.txt"},
		{"MKCOL", "/docs/dir"},
		{"DELETE", "/docs/doc.txt"},
		{"LOCK", "/"},
	} {
		rec = doDAV("192.168.1.60:40001", tc.m, tc.p, "", map[string]string{"Depth": "0"})
		if rec.Code != 403 {
			t.Fatalf("192.168.1.60 %s %s: got %d, want 403", tc.m, tc.p, rec.Code)
		}
	}
	// Tagged If header cannot probe disallowed /private/secret.txt
	rec = doDAV("192.168.1.60:40001", "GET", "/photos/pic.txt", "", map[string]string{
		"If": `<http://192.168.1.10:8773/private/secret.txt> (["0000000000000000000000000000000000000000000000000000000000000000"])`,
	})
	if rec.Code != 403 {
		t.Fatalf("cross-dir tagged If probe: got %d, want 403", rec.Code)
	}

	// 3. CIDR RO client (10.20.0.10) vs CIDR RO + private denied (10.20.0.99)
	rec = doDAV("10.20.0.10:50001", "OPTIONS", "/", "", nil)
	if rec.Code != 200 || strings.Contains(rec.Header().Get("Allow"), "PUT") || strings.Join(rec.Header()["DAV"], ",") != "1" {
		t.Fatalf("RO client OPTIONS /: code=%d allow=%q dav=%v", rec.Code, rec.Header().Get("Allow"), rec.Header()["DAV"])
	}
	rec = doDAV("10.20.0.10:50001", "GET", "/private/secret.txt", "", nil)
	if rec.Code != 200 || rec.Body.String() != "top-secret" {
		t.Fatalf("10.20.0.10 GET /private/secret.txt: code=%d", rec.Code)
	}
	rec = doDAV("10.20.0.10:50001", "PUT", "/docs/ro.txt", "no", nil)
	if rec.Code != 403 {
		t.Fatalf("RO client PUT: got %d, want 403", rec.Code)
	}
	rec = doDAV("10.20.0.99:50002", "GET", "/docs/doc.txt", "", nil)
	if rec.Code != 200 {
		t.Fatalf("10.20.0.99 GET /docs/doc.txt: code=%d", rec.Code)
	}
	rec = doDAV("10.20.0.99:50002", "GET", "/private/secret.txt", "", nil)
	if rec.Code != 403 {
		t.Fatalf("10.20.0.99 GET /private/secret.txt: got %d, want 403", rec.Code)
	}
	rec = doDAV("10.20.0.99:50002", "PROPFIND", "/", "", map[string]string{"Depth": "1"})
	if rec.Code != 207 || strings.Contains(rec.Body.String(), "/private/") || !strings.Contains(rec.Body.String(), "/docs/") {
		t.Fatalf("10.20.0.99 PROPFIND /: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. Write-ALL IP (192.168.1.50) can write everywhere
	rec = doDAV("192.168.1.50:50003", "PUT", "/private/updated.txt", "admin-write", nil)
	if rec.Code != 201 {
		t.Fatalf("Write-ALL PUT /private/updated.txt: code=%d, want 201", rec.Code)
	}

	// 5. Renaming "photos" -> "albums" preserves ACL because rules bind to DirID!
	env.run(t, "dir-rename", dirPhotos, "albums")
	rec = doDAV("192.168.1.60:40001", "GET", "/albums/new.txt", "", nil)
	if rec.Code != 200 || rec.Body.String() != "uploaded" {
		t.Fatalf("post-rename GET /albums/new.txt: code=%d body=%q", rec.Code, rec.Body.String())
	}
	rec = doDAV("192.168.1.60:40001", "PUT", "/albums/after-rename.txt", "ok", nil)
	if rec.Code != 201 {
		t.Fatalf("post-rename PUT /albums/after-rename.txt: code=%d", rec.Code)
	}

	// 6. Mixed RO + per-dir RW (Read ALL + IP: docs RW) advertises accurate per-dir privileges!
	acl2, err := ParseACL([]ACLRule{
		{Client: "*", Dir: "*", Access: "none"},
		{Client: "*", Dir: "*", Access: "ro"},
		{Client: "192.168.1.70", Dir: dirDocs, Access: "rw"},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.SetPolicy(false, acl2)
	rec = doDAV("192.168.1.70:40002", "OPTIONS", "/docs/", "", nil)
	if rec.Code != 200 || !strings.Contains(rec.Header().Get("Allow"), "PUT") {
		t.Fatalf("mixed IP OPTIONS /docs/: code=%d allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
	rec = doDAV("192.168.1.70:40002", "OPTIONS", "/albums/", "", nil)
	if rec.Code != 200 || strings.Contains(rec.Header().Get("Allow"), "PUT") {
		t.Fatalf("mixed IP OPTIONS /albums/: code=%d allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
	rec = doDAV("192.168.1.70:40002", "PUT", "/docs/allowed.txt", "yes", nil)
	if rec.Code != 201 {
		t.Fatalf("mixed IP PUT /docs/allowed.txt: code=%d", rec.Code)
	}
	rec = doDAV("192.168.1.70:40002", "PUT", "/albums/denied.txt", "no", nil)
	if rec.Code != 403 {
		t.Fatalf("mixed IP PUT /albums/denied.txt: code=%d, want 403", rec.Code)
	}
	rec = doDAV("192.168.1.70:40002", "GET", "/albums/new.txt", "", nil)
	if rec.Code != 200 {
		t.Fatalf("mixed IP GET /albums/new.txt: code=%d, want 200", rec.Code)
	}
}
