package dav

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"okdisk/bridge"
)

const testLibrary = "1234567890abcdef1234567890abcdef"
const testMarker = `{"format":"okphotos-root","version":1,"library_id":"` + testLibrary + `","role":"working","extra":"preserved"}`

func directURL(op, root, path, to string, identified bool) string {
	q := url.Values{"root": {root}, "path": {path}}
	if to != "" {
		q.Set("to", to)
	}
	if identified {
		q.Set("library", testLibrary)
		q.Set("role", "working")
	}
	return directPrefix + op + "?" + q.Encode()
}
func (p *poolDAV) api(op, root, path, to, body, want string) string {
	p.t.Helper()
	method := "POST"
	status := 204
	switch op {
	case "file", "stat", "walk", "hash":
		method = "GET"
		status = 200
	}
	identified := op != "init" && !(op == "file" && path == markerPath || op == "stat" && path == "")
	resp, b := p.c.do(method, directURL(op, root, path, to, identified), map[string]string{directHeader: "1"}, body)
	if resp.Header.Get(directHeader) != "1" {
		p.t.Fatalf("%s: no direct response (%v) %s", op, resp.Status, b)
	}
	if want != "" {
		var e struct{ Error string }
		if resp.StatusCode < 400 || json.Unmarshal([]byte(b), &e) != nil || e.Error != want || (want == "missing" && resp.StatusCode != 404) {
			p.t.Fatalf("%s %q: want %s, got %s %s", op, path, want, resp.Status, b)
		}
	} else if resp.StatusCode != status {
		p.t.Fatalf("%s %q: want %d, got %s %s", op, path, status, resp.Status, b)
	} else if op == "file" && (resp.ContentLength != int64(len(b)) || resp.Header.Get("X-Content-SHA256") != fmt.Sprintf("%x", sha256.Sum256([]byte(b)))) {
		p.t.Fatalf("bad file headers %v", resp.Header)
	}
	return b
}

func TestDirectRoundTrip(t *testing.T) {
	for _, top := range []string{"docs", "raw"} {
		t.Run(top, func(t *testing.T) {
			p := newPoolDAV(t, true, true)
			root := top + "/Nested"
			p.api("init", root, "", "", testMarker, "offline")
			if resp, b := p.c.do("MKCOL", "/"+root, nil, ""); resp.StatusCode != 201 {
				t.Fatal(resp.Status, b)
			}
			if !strings.Contains(p.api("stat", root, "", "", "", ""), `"dir":true`) {
				t.Fatal("root stat")
			}
			p.api("file", root, markerPath, "", "", "missing")
			p.api("stat", root, "absent", "", "", "offline")
			p.api("init", root, "", "", `{}`, "invalid")
			p.api("init", root, "", "", testMarker, "")
			p.api("init", root, markerPath, "", testMarker, "exists")
			if p.api("file", root, markerPath, "", "", "") != testMarker {
				t.Fatal("marker changed")
			}
			p.api("mkdir", root, "A/B", "", "", "")
			p.api("mkdir", root, "A/B", "", "", "")
			p.api("mkdir", root, "a/b", "", "", "exists")
			path := "A/B/K + %🌳.jpg"
			data := strings.Repeat("img\x00", 100000)
			p.api("put", root, path, "", data, "")
			p.api("put", root, path, "", "no", "exists")
			p.api("put", root, "A/B/k + %🌳.JPG", "", "no", "exists")
			if p.api("file", root, path, "", "", "") != data {
				t.Fatal("content changed")
			}
			if !strings.Contains(p.api("hash", root, path, "", "", ""), fmt.Sprintf("%x", sha256.Sum256([]byte(data)))) {
				t.Fatal("hash")
			}
			if !strings.Contains(p.api("stat", root, path, "", "", ""), `"size":400000`) {
				t.Fatal("size")
			}
			walk := p.api("walk", root, "", "", "", "")
			if !strings.HasSuffix(walk, "{\"done\":true}\n") || !strings.Contains(walk, path) || !strings.Contains(walk, markerPath) || strings.Count(walk, "\n") != 3 {
				t.Fatal(walk)
			}
			p.api("remove", root, "A/B", "", "", "invalid")
			p.api("rmdir", root, "A/B", "", "", "exists")
			p.api("rename", root, "A/B", "other", "", "invalid")
			p.api("put", root, "empty", "", "", "")
			p.api("file", root, "empty", "", "", "")
			p.api("rename", root, path, "EMPTY", "", "exists")
			p.api("rename", root, path, "empty", "", "exists")
			p.api("rename", root, path, "A/image", "", "")
			p.api("file", root, path, "", "", "missing")
			if resp, b := p.c.do("GET", "/"+root+"/A/image", nil, ""); resp.StatusCode != 200 || b != data || resp.Header.Get(directHeader) != "" {
				t.Fatal("DAV read", resp.Status)
			}
			p.api("remove", root, "A/image", "", "", "")
			p.api("remove", root, "A/image", "", "", "missing")
			p.api("rmdir", root, "A/B", "", "", "")
			p.api("rmdir", root, "A", "", "", "")
			p.srv.SetWritable(false)
			p.api("put", root, "x", "", "x", "readonly")
		})
	}
}

func TestDirectGuards(t *testing.T) {
	p := newPoolDAV(t, true, false)
	p.api("init", "docs", "", "", testMarker, "")
	for _, bad := range []string{"", "..", ".okphotos/root.json", ".OKPHOTOS/Root.json", "/x", "x/", "x//y", "x/../z", "x\\z", "\x00", "\xff", strings.Repeat("a", 256)} {
		p.api("put", "docs", bad, "", "x", "invalid")
	}
	p.api("rename", "docs", "a.txt", markerPath, "", "invalid")
	endpoint := directURL("stat", "docs", "a.txt", "", true)
	for _, target := range []string{endpoint + "&root=docs", endpoint + "&junk=%XX", directURL("stat", "docs", "a.txt", "", false)} {
		resp, b := p.c.do("GET", target, map[string]string{directHeader: "1"}, "")
		if resp.StatusCode != 400 || !strings.Contains(b, "invalid") {
			t.Fatal(resp.Status, b)
		}
	}
	for _, target := range []string{strings.Replace(endpoint, "working", "backup", 1), strings.Replace(endpoint, testLibrary, strings.Repeat("b", 32), 1)} {
		_, b := p.c.do("GET", target, map[string]string{directHeader: "1"}, "")
		if !strings.Contains(b, "offline") {
			t.Fatal(b)
		}
	}
	for _, target := range []string{"/docs/a.txt", "/_okdisk/v1/%73tat", "/_okdisk/v1/stat/"} {
		resp, _ := p.c.do("GET", target, map[string]string{directHeader: "1"}, "")
		if resp.Header.Get(directHeader) != "" {
			t.Fatal(target)
		}
	}
	if resp, _ := p.c.do("GET", endpoint, nil, ""); resp.Header.Get(directHeader) != "" {
		t.Fatal("DAV intercepted")
	}
	if resp, _ := p.c.do("GET", endpoint, map[string]string{directHeader: "1", "Origin": "http://invalid"}, ""); resp.StatusCode != 403 || resp.Header.Get(directHeader) != "1" {
		t.Fatal(resp.Status)
	}
	if err := p.srv.core.MoveFileToFree(p.docsID, "a.txt", markerPath); httpStatusOf(err) != 409 {
		t.Fatal("clobber", err)
	}
}

func TestDirectInterruptedAndMarkerRace(t *testing.T) {
	p := newPoolDAV(t, true, false)
	p.api("init", "docs", "", "", testMarker, "")
	for _, short := range []bool{true, false} {
		rd, wr := io.Pipe()
		req := httptest.NewRequest("POST", directURL("put", "docs", "late", "", true), rd)
		req.Host = "127.0.0.1"
		req.ContentLength = 5
		req.Header.Set(directHeader, "1")
		w := httptest.NewRecorder()
		done := make(chan struct{})
		go func() { defer close(done); defer rd.Close(); p.srv.ServeHTTP(w, req) }()
		if _, err := wr.Write([]byte("ab")); err != nil {
			t.Fatal(err)
		}
		if !short {
			if resp, _ := p.c.do("PUT", "/docs/"+markerPath, nil, strings.Replace(testMarker, "working", "picked", 1)); resp.StatusCode != 204 {
				t.Fatal(resp.Status)
			}
			_, _ = wr.Write([]byte("cde"))
		}
		wr.Close()
		<-done
		if w.Code < 400 || (!short && !strings.Contains(w.Body.String(), "offline")) || p.srv.staged.Load() != 0 {
			t.Fatal(w.Code, w.Body.String())
		}
		if _, err := p.srv.core.Lookup("/docs/late", false); httpStatusOf(err) != 404 {
			t.Fatal(err)
		}
	}
}

func TestDirectHashVerifiesReplicas(t *testing.T) {
	p := newPoolDAV(t, true, false)
	p.api("init", "docs", "", "", testMarker, "")
	// Exercise the C ingest and replica rehash across several Merkle blocks
	// and a partial tail, with Go's digest as an independent reference.
	payload := make([]byte, 5*bridge.BlockBytes+57)
	for i := range payload {
		payload[i] = byte(i*73 + i/251)
	}
	p.api("put", "docs", "img", "", string(payload), "")
	sha := fmt.Sprintf("%x", sha256.Sum256(payload))
	for _, store := range p.stores {
		if !strings.Contains(p.api("hash", "docs", "img", "", "", ""), sha) {
			t.Fatal("wrong digest with a healthy replica")
		}
		path := filepath.Join(store, "objects", sha[:2], sha)
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(strings.Repeat("!", len(payload))), 0600); err != nil {
			t.Fatal(err)
		}
	}
	p.api("hash", "docs", "img", "", "", "corrupt")
}

func TestDirectPoolPolicyLocksAndOffline(t *testing.T) {
	p := newPoolDAV(t, true, true)
	p.api("init", "raw", "", "", testMarker, "")
	lock := `<D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockinfo>`
	if resp, b := p.c.do("LOCK", "/raw/root.txt", map[string]string{"Content-Type": "application/xml"}, lock); resp.StatusCode != 200 {
		t.Fatal(resp.Status, b)
	}
	p.api("remove", "raw", "root.txt", "", "", "readonly")
	p.api("rename", "raw", "root.txt", "dest", "", "readonly")
	acl, err := ParseACL([]ACLRule{{Client: "127.0.0.1", Dir: p.poolID, Access: "ro"}})
	if err != nil {
		t.Fatal(err)
	}
	p.srv.SetPolicy(true, acl)
	p.api("stat", "docs", "", "", "", "readonly")
	p.api("stat", "raw", "root.txt", "", "", "")
	p.api("put", "raw", "dest", "", "x", "readonly")
	p.offline(1)
	p.api("file", "raw", "top.bin", "", "", "offline")
	p.api("stat", "raw", "top.bin", "", "", "offline")
	p.online(1)
}

func TestDirectConcurrentCreates(t *testing.T) {
	p := newPoolDAV(t, true, true)
	p.api("init", "raw", "", "", testMarker, "")
	results := make(chan int, 4)
	for _, name := range []string{"img", "IMG", "img", "Img"} {
		go func() {
			req := httptest.NewRequest("POST", directURL("put", "raw", name, "", true), strings.NewReader(name))
			req.Host = "127.0.0.1"
			req.Header.Set(directHeader, "1")
			w := httptest.NewRecorder()
			p.srv.ServeHTTP(w, req)
			results <- w.Code
		}()
	}
	counts := map[int]int{}
	for range 4 {
		counts[<-results]++
	}
	if counts[204] != 1 || counts[409] != 3 {
		t.Fatal(counts)
	}
}

func TestDirectMarkerLimits(t *testing.T) {
	p := newPoolDAV(t, true, false)
	const limit = 64 << 10
	full := testMarker + strings.Repeat(" ", limit-len(testMarker))
	oversize := full + " "
	body := strings.NewReader(oversize)
	req := httptest.NewRequest("POST", directURL("init", "docs", "", "", false), body)
	req.Host = "127.0.0.1"
	req.Header.Set(directHeader, "1")
	w := httptest.NewRecorder()
	p.srv.ServeHTTP(w, req)
	if w.Code != 400 || body.Len() != len(oversize) || p.srv.staged.Load() != 0 {
		t.Fatalf("oversize init: status %d, %d bytes left", w.Code, body.Len())
	}
	upper := strings.ToUpper(testLibrary)
	p.api("init", "docs", "", "", strings.Replace(testMarker, testLibrary, upper, 1), "invalid")
	p.api("init", "docs", "", "", full, "")
	p.api("stat", "docs", "a.txt", "", "", "")
	target := strings.Replace(directURL("stat", "docs", "a.txt", "", true), testLibrary, upper, 1)
	if resp, _ := p.c.do("GET", target, map[string]string{directHeader: "1"}, ""); resp.StatusCode != 400 {
		t.Fatal(resp.Status)
	}
	// Ordinary DAV is not subject to the direct marker limit.
	if resp, _ := p.c.do("PUT", "/docs/"+markerPath, nil, oversize); resp.StatusCode != 204 {
		t.Fatal(resp.Status)
	}
	p.api("file", "docs", markerPath, "", "", "offline")
	p.api("stat", "docs", "a.txt", "", "", "offline")
}

func TestDirectCaseOnlyRename(t *testing.T) {
	for _, root := range []string{"docs", "raw"} {
		t.Run(root, func(t *testing.T) {
			p := newPoolDAV(t, true, true)
			p.api("init", root, "", "", testMarker, "")
			p.api("mkdir", root, "album", "", "", "")
			p.api("put", root, "album/K.jpg", "", "photo", "")
			p.api("rename", root, "album/K.jpg", "album/k.JPG", "", "")
			p.api("stat", root, "album/K.jpg", "", "", "missing")
			p.api("put", root, "k.JPG", "", "other", "")
			p.api("rename", root, "k.JPG", "album/K.jpg", "", "exists")
			if resp, _ := p.c.do("PUT", "/"+root+"/album/K.jpg", nil, "distinct"); resp.StatusCode != 201 {
				t.Fatal(resp.Status)
			}
			p.api("rename", root, "album/k.JPG", "album/k.jpg", "", "exists")
			if p.api("file", root, "album/k.JPG", "", "", "") != "photo" || p.api("file", root, "album/K.jpg", "", "", "") != "distinct" {
				t.Fatal("rename clobbered a file")
			}
		})
	}
}

func TestDirectPublishRechecksPolicyAndDrain(t *testing.T) {
	p := newPoolDAV(t, true, false)
	r := httptest.NewRequest("POST", directURL("put", "docs", "late", "", true), nil)
	r.Header.Set("Content-Length", "0")
	a := parseDirect(r, "put")
	a.Server, a.dirID = p.srv, p.docsID
	a.auth.pol = p.srv.policy.Load()
	// Even restoring write access must not revive a staged request.
	p.srv.SetWritable(false)
	p.srv.SetWritable(true)
	if c := a.publish(r, &stagedUpload{}, false); c != "readonly" {
		t.Fatalf("stale policy: %q", c)
	}
	a.auth.pol = p.srv.policy.Load()
	p.srv.BeginDrain()
	if c := a.publish(r, &stagedUpload{}, false); c != "offline" {
		t.Fatalf("draining: %q", c)
	}
}
