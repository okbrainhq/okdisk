package dav

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"okdisk/bridge"
)

const previewsMarker = `{"format":"okphotos-root","version":1,"library_id":"` + testLibrary + `","role":"previews"}`

func roleURL(op, root, path, role string) string {
	q := url.Values{"root": {root}}
	if path != "" {
		q.Set("path", path)
	}
	if role != "" {
		q.Set("library", testLibrary)
		q.Set("role", role)
	}
	return directPrefix + op + "?" + q.Encode()
}

// rapi is api for a root of any role. want is "" for success or the error code.
func (p *poolDAV) rapi(op, root, path, role, body, want string) string {
	p.t.Helper()
	method, status := "POST", 204
	if op == "file" || op == "stat" {
		method, status = "GET", 200
	}
	headers := map[string]string{directHeader: "1"}
	target := roleURL(op, root, path, role)
	var resp *http.Response
	var b string
	if body == "" && method == "POST" {
		// The client helper sends no Content-Length for an empty body.
		req := httptest.NewRequest(method, target, nil)
		req.Host = "127.0.0.1"
		req.Header.Set(directHeader, "1")
		req.Header.Set("Content-Length", "0")
		w := httptest.NewRecorder()
		p.srv.ServeHTTP(w, req)
		resp, b = w.Result(), w.Body.String()
	} else {
		resp, b = p.c.do(method, target, headers, body)
	}
	if resp.Header.Get(directHeader) != "1" {
		p.t.Fatalf("%s: no direct response (%v) %s", op, resp.Status, b)
	}
	if want != "" {
		var e struct{ Error string }
		if resp.StatusCode < 400 || json.Unmarshal([]byte(b), &e) != nil || e.Error != want {
			p.t.Fatalf("%s %q: want %s, got %s %s", op, path, want, resp.Status, b)
		}
	} else if resp.StatusCode != status {
		p.t.Fatalf("%s %q: want %d, got %s %s", op, path, status, resp.Status, b)
	} else if op == "file" && (resp.ContentLength != int64(len(b)) || resp.Header.Get("X-Content-SHA256") != fmt.Sprintf("%x", sha256.Sum256([]byte(b)))) {
		p.t.Fatalf("bad file headers %v", resp.Header)
	}
	return b
}

// holder is the index of the store whose member holds this path of the pool, or -1.
func (p *poolDAV) holder(rel string) int {
	p.t.Helper()
	found := -1
	for i, m := range p.members {
		files, _ := p.ctl("list", m.DirID)["files"].([]any)
		for _, f := range files {
			if f.(map[string]any)["path"] == rel {
				if found >= 0 {
					p.t.Fatalf("%s lives on two members", rel)
				}
				found = i
			}
		}
	}
	return found
}

func renditionPath(kind string, n int) string {
	sha := fmt.Sprintf("%x", sha256.Sum256([]byte{byte(n), byte(n >> 8)}))
	return kind + "/" + sha[:2] + "/" + sha + ".jpg"
}

func (p *poolDAV) previewsRoot(root string) {
	p.t.Helper()
	if strings.Contains(root, "/") {
		if resp, b := p.c.do("MKCOL", "/"+root, nil, ""); resp.StatusCode != 201 {
			p.t.Fatal(resp.Status, b)
		}
	}
	p.rapi("init", root, "", "", previewsMarker, "")
}

func TestDirectReplace(t *testing.T) {
	for _, top := range []string{"docs", "raw"} {
		t.Run(top, func(t *testing.T) {
			p := newPoolDAV(t, true, true)
			root := top + "/Cache"
			p.previewsRoot(root)
			// The role is part of the identity: this root is no working library.
			p.rapi("stat", root, "", "previews", "", "")
			p.rapi("stat", root, "", "working", "", "offline")
			p.rapi("init", root, "", "", previewsMarker, "exists")

			thumb := renditionPath("thumbnails", 1)
			dir := thumb[:len("thumbnails/xx")]
			p.rapi("replace", root, thumb, "previews", "v1", "missing") // as put: the folder must exist
			p.rapi("mkdir", root, dir, "previews", "", "")
			trash := len(p.ctl("trash-list")["items"].([]any))
			big := strings.Repeat("jpeg\x00", 150000)
			// Also the same bytes twice, and bytes an earlier version had.
			for _, body := range []string{"v1", big, "", "v1", "v3", "v3"} {
				p.rapi("replace", root, thumb, "previews", body, "")
				if got := p.rapi("file", root, thumb, "previews", "", ""); got != body {
					t.Fatalf("after replace: %d bytes, want %d", len(got), len(body))
				}
				if !strings.Contains(p.rapi("stat", root, thumb, "previews", "", ""), fmt.Sprintf(`"size":%d}`, len(body))) {
					t.Fatal("stat after replace")
				}
			}
			if top == "raw" && p.holder("Cache/"+thumb) < 0 {
				t.Fatal("replaced file is not on exactly one member")
			}
			// Replaced versions do not go to the bin.
			if n := len(p.ctl("trash-list")["items"].([]any)); n != trash {
				t.Fatalf("bin grew from %d to %d items", trash, n)
			}
			// put stays create-only, also in a previews root and next to replace.
			p.rapi("put", root, thumb, "previews", "no", "exists")
			if p.rapi("file", root, thumb, "previews", "", "") != "v3" {
				t.Fatal("put overwrote")
			}
			preview := renditionPath("previews", 2)
			p.rapi("mkdir", root, preview[:len("previews/xx")], "previews", "", "")
			p.rapi("put", root, preview, "previews", "created", "")
			p.rapi("replace", root, preview, "previews", "replaced", "")
			if p.rapi("file", root, preview, "previews", "", "") != "replaced" {
				t.Fatal("replace of a put file")
			}

			// Nothing but a rendition name may be replaced.
			sha := thumb[len(dir)+1 : len(thumb)-4]
			p.rapi("put", root, "original.raw", "previews", "keep", "")
			p.rapi("put", root, dir+"/note.txt", "previews", "keep", "")
			for _, bad := range []string{
				"", "original.raw", markerPath, dir + "/note.txt", dir,
				"thumbnails/" + sha + ".jpg", "thumbnails/00/" + sha + ".jpg", "other/" + sha[:2] + "/" + sha + ".jpg",
				dir + "/" + sha + ".JPG", dir + "/" + sha + ".jpeg", dir + "/" + sha, dir + "/" + sha[:63] + ".jpg",
				dir + "/" + strings.ToUpper(sha) + ".jpg", "Thumbnails/" + sha[:2] + "/" + sha + ".jpg",
				strings.ToUpper(dir) + "/" + sha + ".jpg", thumb + "/x", "x/" + thumb, dir + "/" + sha + "g.jpg",
				dir + "//" + sha + ".jpg", dir + "/../" + sha[:2] + "/" + sha + ".jpg",
			} {
				p.rapi("replace", root, bad, "previews", "x", "invalid")
			}
			for _, role := range []string{"working", "picked", "backup", "Previews", ""} {
				p.rapi("replace", root, thumb, role, "x", "invalid")
			}
			for _, bad := range []struct {
				method string
				hdr    map[string]string
			}{{"GET", nil}, {"PUT", nil}, {"POST", map[string]string{"Transfer-Encoding": "chunked"}}} {
				hdr := map[string]string{directHeader: "1"}
				for k, v := range bad.hdr {
					hdr[k] = v
				}
				body := "x"
				if bad.method == "GET" {
					body = ""
				}
				if resp, b := p.c.do(bad.method, roleURL("replace", root, thumb, "previews"), hdr, body); resp.StatusCode != 400 {
					t.Fatal(bad.method, resp.Status, b)
				}
			}
			if p.rapi("file", root, "original.raw", "previews", "", "") != "keep" || p.rapi("file", root, thumb, "previews", "", "") != "v3" {
				t.Fatal("a refused replace wrote")
			}

			// Collisions: a folder with the name, and another spelling of it.
			folder := renditionPath("thumbnails", 3)
			p.rapi("mkdir", root, folder, "previews", "", "")
			p.rapi("replace", root, folder, "previews", "x", "exists")
			other := renditionPath("thumbnails", 4)
			otherDir, otherName := other[:len("thumbnails/xx")], other[len("thumbnails/xx/"):]
			p.rapi("mkdir", root, otherDir, "previews", "", "")
			if resp, b := p.c.do("PUT", "/"+root+"/"+otherDir+"/"+strings.ToUpper(otherName), nil, "dav"); resp.StatusCode != 201 {
				t.Fatal(resp.Status, b)
			}
			p.rapi("replace", root, other, "previews", "x", "exists")
			p.rapi("stat", root, other, "previews", "", "missing")

			// A DAV lock constrains replace like any direct write.
			lock := `<D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockinfo>`
			resp, b := p.c.do("LOCK", "/"+root+"/"+thumb, map[string]string{"Content-Type": "application/xml"}, lock)
			if resp.StatusCode != 200 {
				t.Fatal(resp.Status, b)
			}
			p.rapi("replace", root, thumb, "previews", "locked out", "readonly")
			if resp, b := p.c.do("UNLOCK", "/"+root+"/"+thumb, map[string]string{"Lock-Token": resp.Header.Get("Lock-Token")}, ""); resp.StatusCode != 204 {
				t.Fatal(resp.Status, b)
			}
			p.rapi("replace", root, thumb, "previews", "v4", "")

			// A marker of another role or library is not a previews root.
			if resp, b := p.c.do("PUT", "/"+root+"/"+markerPath, nil, testMarker); resp.StatusCode != 204 {
				t.Fatal(resp.Status, b)
			}
			p.rapi("replace", root, thumb, "previews", "x", "offline")
			if resp, b := p.c.do("PUT", "/"+root+"/"+markerPath, nil, previewsMarker); resp.StatusCode != 204 {
				t.Fatal(resp.Status, b)
			}
			p.srv.SetWritable(false)
			p.rapi("replace", root, thumb, "previews", "x", "readonly")
			if p.rapi("file", root, thumb, "previews", "", "") != "v4" {
				t.Fatal("content changed by a refused replace")
			}
			p.srv.SetWritable(true)
			if p.srv.staged.Load() != 0 {
				t.Fatal("staged bytes left")
			}

			if top != "raw" {
				return
			}
			// The member holding the file takes the new version or nothing does.
			h := p.holder("Cache/" + thumb)
			before := p.memberFiles()
			p.offline(h)
			p.rapi("replace", root, thumb, "previews", "elsewhere", "offline")
			p.online(h)
			if p.memberFiles() != before {
				t.Fatal("a replace with the holder away changed the pool")
			}
			p.rapi("replace", root, thumb, "previews", "v5", "")
			if p.holder("Cache/"+thumb) != h || p.rapi("file", root, thumb, "previews", "", "") != "v5" {
				t.Fatal("the new version moved to another member")
			}
		})
	}
}

// A reader sees one complete version, never a mix, a gap or a short file.
func TestDirectReplaceIsolation(t *testing.T) {
	for _, top := range []string{"docs", "raw"} {
		t.Run(top, func(t *testing.T) {
			p := newPoolDAV(t, true, true)
			p.previewsRoot(top)
			path := renditionPath("thumbnails", 7)
			p.rapi("mkdir", top, path[:len("thumbnails/xx")], "previews", "", "")
			versions := map[string]bool{}
			var bodies []string
			for i := range 4 {
				// Several Merkle blocks, and a different length per version.
				b := strings.Repeat(string(rune('a'+i)), 3*bridge.BlockBytes+1000*i+17)
				bodies = append(bodies, b)
				versions[b] = true
			}
			p.rapi("replace", top, path, "previews", bodies[0], "")

			request := func(method, target, ctype, body string) (*http.Response, string) {
				var rd io.Reader
				if method == "POST" {
					rd = strings.NewReader(body)
				}
				req := httptest.NewRequest(method, target, rd)
				req.Host = "127.0.0.1"
				req.Header.Set(directHeader, "1")
				if ctype != "" {
					req.Header.Set("Content-Type", ctype)
				}
				w := httptest.NewRecorder()
				p.srv.ServeHTTP(w, req)
				return w.Result(), w.Body.String()
			}
			stop := make(chan struct{})
			var wg sync.WaitGroup
			var reads atomic.Int64
			fail := make(chan string, 16)
			report := func(format string, args ...any) {
				select {
				case fail <- fmt.Sprintf(format, args...):
				default:
				}
			}
			for reader := range 4 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for {
						select {
						case <-stop:
							return
						default:
						}
						if reader%2 == 0 {
							resp, b := request("GET", roleURL("file", top, path, "previews"), "", "")
							if resp.StatusCode != 200 || !versions[b] || resp.Header.Get("X-Content-SHA256") != fmt.Sprintf("%x", sha256.Sum256([]byte(b))) {
								report("file read: %s, %d bytes", resp.Status, len(b))
								return
							}
						} else {
							resp, b := request("POST", roleURL("batch", top, "", "previews"), "application/json", `{"paths":["`+path+`","`+path+`"]}`)
							parts, err := parseBatchBody(resp, strings.NewReader(b))
							if err != nil || len(parts) != 2 {
								report("batch read: %s %v", resp.Status, err)
								return
							}
							for _, part := range parts {
								if part.err != "" || !versions[part.data] {
									report("batch part: %q, %d bytes", part.err, len(part.data))
									return
								}
							}
						}
						reads.Add(1)
					}
				}()
			}
			// Two writers race on the same name: each replace is one whole commit.
			var writers sync.WaitGroup
			for wr := range 2 {
				writers.Add(1)
				go func() {
					defer writers.Done()
					for i := range 12 {
						resp, b := request("POST", roleURL("replace", top, path, "previews"), "", bodies[(i+wr)%len(bodies)])
						if resp.StatusCode != 204 {
							report("replace: %s %s", resp.Status, b)
							return
						}
					}
				}()
			}
			writers.Wait()
			close(stop)
			wg.Wait()
			select {
			case msg := <-fail:
				t.Fatal(msg)
			default:
			}
			if reads.Load() == 0 {
				t.Fatal("no read completed")
			}
			if !versions[p.rapi("file", top, path, "previews", "", "")] || p.srv.staged.Load() != 0 || p.srv.batchMem.used != 0 {
				t.Fatal("final state")
			}
			if top == "raw" && p.holder(path) < 0 {
				t.Fatal("not on exactly one member")
			}
		})
	}
}

type gotPart struct {
	index      int
	path, data string
	err        string
	header     textproto.MIMEHeader
}

// parseBatchBody reads a batch response the way a client should: every part by
// its Content-Length, and the closing boundary at the end.
func parseBatchBody(resp *http.Response, body io.Reader) ([]gotPart, error) {
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("status %s", resp.Status)
	}
	mt, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/mixed" || len(params["boundary"]) < 32 {
		return nil, fmt.Errorf("content type %q", resp.Header.Get("Content-Type"))
	}
	rd := newBatchReader(body, params["boundary"])
	var parts []gotPart
	for {
		part, err := rd.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return parts, err
		}
		parts = append(parts, *part)
	}
	if n, _ := strconv.Atoi(resp.Header.Get("X-OKDisk-Count")); n != len(parts) {
		return parts, fmt.Errorf("X-OKDisk-Count %q for %d parts", resp.Header.Get("X-OKDisk-Count"), len(parts))
	}
	return parts, nil
}

type batchReader struct {
	br       *bufio.Reader
	boundary string
}

func newBatchReader(body io.Reader, boundary string) *batchReader {
	return &batchReader{br: bufio.NewReader(body), boundary: boundary}
}

// next returns io.EOF only after the closing boundary.
func (b *batchReader) next() (*gotPart, error) {
	line, err := b.br.ReadString('\n')
	if err != nil {
		return nil, fmt.Errorf("truncated before a boundary: %w", err)
	}
	if line == "--"+b.boundary+"--\r\n" {
		if rest, _ := io.ReadAll(b.br); len(rest) != 0 {
			return nil, fmt.Errorf("%d bytes after the closing boundary", len(rest))
		}
		return nil, io.EOF
	}
	if line != "--"+b.boundary+"\r\n" {
		return nil, fmt.Errorf("not a boundary: %q", line)
	}
	h, err := textproto.NewReader(b.br).ReadMIMEHeader()
	if err != nil {
		return nil, err
	}
	p := &gotPart{header: h, err: h.Get("X-OKDisk-Error")}
	if p.index, err = strconv.Atoi(h.Get("X-OKDisk-Index")); err != nil {
		return nil, err
	}
	if p.path, err = url.PathUnescape(h.Get("X-OKDisk-Path")); err != nil {
		return nil, err
	}
	if url.PathEscape(p.path) != h.Get("X-OKDisk-Path") {
		return nil, fmt.Errorf("path %q is not PathEscape output", h.Get("X-OKDisk-Path"))
	}
	size, err := strconv.Atoi(h.Get("Content-Length"))
	if err != nil {
		return nil, err
	}
	data := make([]byte, size+2)
	if _, err := io.ReadFull(b.br, data); err != nil {
		return nil, fmt.Errorf("truncated part %d: %w", p.index, err)
	}
	if string(data[size:]) != "\r\n" {
		return nil, fmt.Errorf("part %d does not end with CRLF", p.index)
	}
	p.data = string(data[:size])
	sum := h.Get("X-Content-SHA256")
	if p.err != "" {
		if size != 0 || sum != "" || h.Get("Content-Type") != "" {
			return nil, fmt.Errorf("error part %d carries content headers: %v", p.index, h)
		}
	} else if sum != fmt.Sprintf("%x", sha256.Sum256(data[:size])) || h.Get("Content-Type") != "application/octet-stream" {
		return nil, fmt.Errorf("part %d: digest or type: %v", p.index, h)
	}
	return p, nil
}

func (p *poolDAV) batchRaw(root, role, body string) (*http.Response, string) {
	p.t.Helper()
	resp, b := p.c.do("POST", roleURL("batch", root, "", role), map[string]string{directHeader: "1", "Content-Type": "application/json"}, body)
	if resp.Header.Get(directHeader) != "1" || resp.Header.Get("Cache-Control") != "no-store" {
		p.t.Fatalf("batch: no direct response (%v) %s", resp.Status, b)
	}
	return resp, b
}

// batch returns the parts by index. A standard multipart parser must agree.
func (p *poolDAV) batch(root, body string) (map[int]gotPart, *http.Response) {
	p.t.Helper()
	resp, b := p.batchRaw(root, "working", body)
	parts, err := parseBatchBody(resp, strings.NewReader(b))
	if err != nil {
		p.t.Fatalf("batch %s: %v\n%.300q", body, err, b)
	}
	_, params, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	mr := multipart.NewReader(strings.NewReader(b), params["boundary"])
	byIndex := map[int]gotPart{}
	for _, part := range parts {
		if _, dup := byIndex[part.index]; dup {
			p.t.Fatalf("index %d twice", part.index)
		}
		byIndex[part.index] = part
		mp, err := mr.NextRawPart()
		if err != nil {
			p.t.Fatal(err)
		}
		data, err := io.ReadAll(mp)
		if err != nil || string(data) != part.data || mp.Header.Get("X-OKDisk-Index") != strconv.Itoa(part.index) {
			p.t.Fatalf("multipart reader disagrees on part %d: %v", part.index, err)
		}
	}
	if _, err := mr.NextRawPart(); err != io.EOF {
		p.t.Fatalf("multipart reader: no clean end: %v", err)
	}
	return byIndex, resp
}

func jsonList(items ...string) string {
	b, _ := json.Marshal(items)
	return string(b)
}

func TestDirectBatch(t *testing.T) {
	for _, top := range []string{"docs", "raw"} {
		t.Run(top, func(t *testing.T) {
			p := newPoolDAV(t, true, true)
			root := top + "/Lib"
			if resp, b := p.c.do("MKCOL", "/"+root, nil, ""); resp.StatusCode != 201 {
				t.Fatal(resp.Status, b)
			}
			p.api("init", root, "", "", testMarker, "")
			p.api("mkdir", root, "t/ab", "", "", "")
			p.api("mkdir", root, "t/ab/sub", "", "", "")
			odd := "t/K + %🌳.jpg"
			content := map[string]string{
				"t/ab/a1.jpg": "one",
				"t/ab/a2.jpg": strings.Repeat("two\x00\r\n--", 3*bridge.BlockBytes/9+5),
				"t/ab/a3.jpg": "",
				"t/ab/b1.jpg": "four",
				odd:           "odd name",
				"top.jpg":     "at the root",
			}
			for path, body := range content {
				p.api("put", root, path, "", body, "")
			}
			check := func(parts map[int]gotPart, want ...string) {
				t.Helper()
				if len(parts) != len(want) {
					t.Fatalf("%d parts, want %d", len(parts), len(want))
				}
				for i, path := range want {
					code := ""
					if at := strings.Index(path, "!"); at >= 0 {
						path, code = path[:at], path[at+1:]
					}
					got := parts[i]
					if got.path != path || got.err != code || (code == "" && got.data != content[path]) {
						t.Fatalf("part %d: %q error %q (%d bytes), want %q error %q", i, got.path, got.err, len(got.data), path, code)
					}
				}
			}

			// Explicit paths: request order is the index, with per-item errors.
			parts, resp := p.batch(root, `{"paths":`+jsonList("t/ab/a2.jpg", "t/ab/nope.jpg", "t/ab/a3.jpg", "t/ab", odd, "t/ab/a1.jpg", "t/ab/a1.jpg", markerPath, "nodir/x")+`}`)
			content[markerPath] = testMarker
			check(parts, "t/ab/a2.jpg", "t/ab/nope.jpg!missing", "t/ab/a3.jpg", "t/ab!invalid", odd, "t/ab/a1.jpg", "t/ab/a1.jpg", markerPath, "nodir/x!missing")
			if resp.Header.Get("X-OKDisk-More") != "" || resp.ContentLength != -1 {
				t.Fatalf("headers %v", resp.Header)
			}
			if parts[4].header.Get("X-OKDisk-Path") != "t%2FK%20+%20%25%F0%9F%8C%B3.jpg" {
				t.Fatal(parts[4].header)
			}

			// Names in one directory, and in the root.
			parts, _ = p.batch(root, ` { "names" : ["b1.jpg","zz","a1.jpg","sub"] , "directory" : "t/ab" } `)
			check(parts, "t/ab/b1.jpg", "t/ab/zz!missing", "t/ab/a1.jpg", "t/ab/sub!invalid")
			parts, _ = p.batch(root, `{"directory":"","names":["top.jpg","t"]}`)
			check(parts, "top.jpg", "t!invalid")
			parts, _ = p.batch(root, `{"directory":"none","names":["x"]}`)
			check(parts, "none/x!missing")

			// Ranges: files only, sorted, both bounds inclusive, cut at the limit.
			rng := func(dir, from, to string, limit int, more string, want ...string) {
				t.Helper()
				body, _ := json.Marshal(map[string]any{"directory": dir, "from": from, "to": to, "limit": limit})
				parts, resp := p.batch(root, string(body))
				check(parts, want...)
				if resp.Header.Get("X-OKDisk-More") != more {
					t.Fatalf("range %s: more %q", body, resp.Header.Get("X-OKDisk-More"))
				}
			}
			rng("t/ab", "", "zzzz", 128, "false", "t/ab/a1.jpg", "t/ab/a2.jpg", "t/ab/a3.jpg", "t/ab/b1.jpg")
			rng("t/ab", "a2.jpg", "a3.jpg", 32, "false", "t/ab/a2.jpg", "t/ab/a3.jpg")
			rng("t/ab", "a1.jpg", "b1.jpg", 2, "true", "t/ab/a1.jpg", "t/ab/a2.jpg")
			rng("t/ab", "a2.jpg", "b1.jpg", 2, "true", "t/ab/a2.jpg", "t/ab/a3.jpg")
			rng("t/ab", "a3.jpg", "b1.jpg", 2, "false", "t/ab/a3.jpg", "t/ab/b1.jpg")
			rng("t/ab", "a1.jpg!", "a1.jpg~", 5, "false")
			rng("t/ab", "s", "t", 5, "false") // the folder sub is no file
			rng("", "a", "z", 5, "false", "top.jpg")
			rng("t", "A", "Z", 5, "false", odd)

			errors := func(role, body, want string, status int) {
				t.Helper()
				resp, b := p.batchRaw(root, role, body)
				var e struct{ Error string }
				if resp.StatusCode != status || json.Unmarshal([]byte(b), &e) != nil || e.Error != want {
					t.Fatalf("batch %.80s: want %d %s, got %s %.200s", body, status, want, resp.Status, b)
				}
			}
			errors("working", `{"directory":"none","from":"a","to":"z","limit":3}`, "missing", 404)
			errors("working", `{"directory":"top.jpg","from":"a","to":"z","limit":3}`, "invalid", 400)

			// The body is one of three exact shapes.
			many := make([]string, batchMaxFiles+1)
			for i := range many {
				many[i] = fmt.Sprintf("t/ab/n%03d", i)
			}
			for _, bad := range []string{
				``, ` `, `{}`, `[]`, `null`, `"paths"`, `{"paths":[]}`, `{"paths":null}`, `{"paths":"a"}`, `{"paths":[1]}`, `{"paths":[null]}`,
				`{"paths":["a"],"directory":""}`, `{"paths":["a"],"paths":["b"]}`, `{"paths":["a"],"extra":1}`, `{"Paths":["a"]}`,
				`{"paths":["a"]} x`, `{"paths":["a"]}{}`, `{"paths":["a"]`, `{"paths":[""]}`, `{"paths":["/a"]}`, `{"paths":["a/"]}`,
				`{"paths":["a//b"]}`, `{"paths":["a/../b"]}`, `{"paths":["."]}`, `{"paths":["a\\b"]}`, `{"paths":["a\u0000"]}`,
				`{"paths":["ok","` + strings.Repeat("a", 256) + `"]}`, `{"paths":["` + strings.Repeat("abcdefg/", 128) + `x"]}`,
				"{\"paths\":[\"a\xff\"]}", `{"paths":` + jsonList(many...) + `}`,
				`{"directory":"t/ab"}`, `{"names":["a"]}`, `{"directory":null,"names":["a"]}`, `{"directory":"..","names":["a"]}`,
				`{"directory":"t/","names":["a"]}`, `{"directory":"","names":[]}`, `{"directory":"","names":["a/b"]}`, `{"directory":"","names":[".."]}`,
				`{"directory":"","names":["a"],"limit":1}`, `{"directory":"","names":["a"],"from":"a","to":"b","limit":1}`,
				`{"directory":"","names":` + jsonList(many...) + `}`,
				`{"directory":"","from":"a","to":"z"}`, `{"directory":"","from":"a","limit":1}`, `{"from":"a","to":"z","limit":1}`,
				`{"directory":"","from":"b","to":"a","limit":1}`, `{"directory":"","from":"a","to":"","limit":1}`, `{"directory":"","from":"a/b","to":"z","limit":1}`,
				`{"directory":"","from":"a","to":"z","limit":0}`, `{"directory":"","from":"a","to":"z","limit":129}`, `{"directory":"","from":"a","to":"z","limit":-1}`,
				`{"directory":"","from":"a","to":"z","limit":1.0}`, `{"directory":"","from":"a","to":"z","limit":1e1}`, `{"directory":"","from":"a","to":"z","limit":"1"}`,
				`{"directory":"","from":"a","to":"z","limit":null}`, `{"directory":"","from":null,"to":"z","limit":1}`, `{"directory":"","from":1,"to":"z","limit":1}`,
			} {
				if bad == "" {
					req := httptest.NewRequest("POST", roleURL("batch", root, "", "working"), nil)
					req.Host = "127.0.0.1"
					req.Header.Set(directHeader, "1")
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Content-Length", "0")
					w := httptest.NewRecorder()
					p.srv.ServeHTTP(w, req)
					if w.Code != 400 {
						t.Fatal("empty body", w.Code)
					}
					continue
				}
				errors("working", bad, "invalid", 400)
			}
			// The request frame: POST, JSON, explicit length, identity, no path.
			okBody := `{"paths":["top.jpg"]}`
			target := roleURL("batch", root, "", "working")
			for name, c := range map[string]struct {
				method, target, ctype, body string
				chunked                     bool
			}{
				"GET":           {"GET", target, "application/json", "", false},
				"PUT":           {"PUT", target, "application/json", okBody, false},
				"text":          {"POST", target, "text/plain", okBody, false},
				"no type":       {"POST", target, "", okBody, false},
				"chunked":       {"POST", target, "application/json", okBody, true},
				"path":          {"POST", target + "&path=t", "application/json", okBody, false},
				"to":            {"POST", target + "&to=t", "application/json", okBody, false},
				"no identity":   {"POST", roleURL("batch", root, "", ""), "application/json", okBody, false},
				"oversize body": {"POST", target, "application/json", `{"paths":["top.jpg"]}` + strings.Repeat(" ", batchMaxBody), false},
			} {
				hdr := map[string]string{directHeader: "1"}
				if c.ctype != "" {
					hdr["Content-Type"] = c.ctype
				}
				if c.chunked {
					hdr["Transfer-Encoding"] = "chunked"
				}
				if resp, b := p.c.do(c.method, c.target, hdr, c.body); resp.StatusCode != 400 || !strings.Contains(b, "invalid") {
					t.Fatalf("%s: %s %s", name, resp.Status, b)
				}
			}
			// An empty path and a JSON type with a parameter are the same request.
			if resp, b := p.c.do("POST", target+"&path=", map[string]string{directHeader: "1", "Content-Type": "application/json; charset=utf-8"}, okBody); resp.StatusCode != 200 {
				t.Fatal(resp.Status, b)
			}
			errors("picked", okBody, "offline", 503)

			// The full count is allowed.
			parts, _ = p.batch(root, `{"paths":`+jsonList(many[:batchMaxFiles]...)+`}`)
			if len(parts) != batchMaxFiles || parts[batchMaxFiles-1].err != "missing" {
				t.Fatal("128 paths")
			}

			// A batch only reads: it works on a read-only share and with ro access.
			p.srv.SetWritable(false)
			parts, _ = p.batch(root, okBody)
			check(parts, "top.jpg")
			p.api("put", root, "denied", "", "x", "readonly")
			id := p.docsID
			if top == "raw" {
				id = p.poolID
			}
			for access, want := range map[string]string{"ro": "", "none": "readonly"} {
				acl, err := ParseACL([]ACLRule{{Client: "127.0.0.1", Dir: "*", Access: "ro"}, {Client: "127.0.0.1", Dir: id, Access: access}})
				if err != nil {
					t.Fatal(err)
				}
				p.srv.SetPolicy(true, acl)
				if want == "" {
					parts, _ = p.batch(root, okBody)
					check(parts, "top.jpg")
				} else {
					errors("working", okBody, want, 403)
				}
			}
			p.srv.SetPolicy(true, nil)

			// One damaged file is one failed part.
			sum := fmt.Sprintf("%x", sha256.Sum256([]byte(content["t/ab/a2.jpg"])))
			for _, store := range p.stores {
				obj := filepath.Join(store, "objects", sum[:2], sum)
				if _, err := os.Stat(obj); err != nil {
					continue
				}
				if err := os.Chmod(obj, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(obj, []byte(strings.Repeat("!", len(content["t/ab/a2.jpg"]))), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			parts, _ = p.batch(root, `{"directory":"t/ab","from":"a","to":"b","limit":10}`)
			check(parts, "t/ab/a1.jpg", "t/ab/a2.jpg!corrupt", "t/ab/a3.jpg")
			if p.srv.batchMem.used != 0 {
				t.Fatal("batch memory held after the responses")
			}
		})
	}
}

func TestDirectBatchPayloadCapAndOffline(t *testing.T) {
	p := newPoolDAV(t, true, true)
	p.api("init", "raw", "", "", testMarker, "")
	// 9 + 9 MiB do not fit in 16 MiB: the cap is handed out in request order,
	// and a later small file still fits.
	big := strings.Repeat("0123456789abcdef", 9<<16)
	p.api("put", "raw", "big1", "", big, "")
	p.api("put", "raw", "big2", "", big+"!", "")
	p.api("put", "raw", "small", "", "small", "")
	for range 3 {
		parts, _ := p.batch("raw", `{"paths":["big1","big2","small","big1"]}`)
		if parts[0].data != big || parts[1].err != "too_large" || parts[2].data != "small" || parts[3].err != "too_large" {
			t.Fatalf("cap: %q %q %q %q", parts[0].err, parts[1].err, parts[2].err, parts[3].err)
		}
	}
	parts, _ := p.batch("raw", `{"paths":["big2","small"]}`)
	if parts[0].data != big+"!" || parts[1].data != "small" {
		t.Fatal("a file under the cap")
	}
	if p.srv.batchMem.used != 0 {
		t.Fatal("batch memory held")
	}

	// A member that is away fails its own files only; the name of a file on it
	// is still listed, so a range reports it as offline, not as absent.
	marker := p.holder(markerPath)
	away := 1 - marker
	var here, gone string
	for _, name := range []string{"root.txt", "top.bin"} {
		if p.holder(name) == away {
			gone = name
		} else {
			here = name
		}
	}
	if here == "" || gone == "" {
		t.Skip("the seeded files share a member")
	}
	p.offline(away)
	defer p.online(away)
	parts, _ = p.batch("raw", `{"paths":`+jsonList(gone, here, "absent")+`}`)
	if parts[0].err != "offline" || parts[1].err != "" || parts[1].data == "" || parts[2].err == "" {
		t.Fatalf("offline member: %q %q %q", parts[0].err, parts[1].err, parts[2].err)
	}
	parts, _ = p.batch("raw", `{"directory":"","from":"root.txt","to":"top.bin","limit":128}`)
	seen := map[string]string{}
	for _, part := range parts {
		seen[part.path] = part.err
	}
	if seen[gone] != "offline" || seen[here] != "" || len(seen) < 2 {
		t.Fatalf("range with a member away: %v", seen)
	}
}

// openBatch starts a batch over a real connection and returns a reader of its parts.
func (p *poolDAV) openBatch(ctx context.Context, root, body string) (*http.Response, *batchReader) {
	p.t.Helper()
	req, err := http.NewRequestWithContext(ctx, "POST", p.c.base+roleURL("batch", root, "", "working"), strings.NewReader(body))
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set(directHeader, "1")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	p.t.Cleanup(func() { _ = resp.Body.Close() })
	_, params, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode != 200 || params["boundary"] == "" {
		p.t.Fatal(resp.Status, resp.Header)
	}
	return resp, newBatchReader(resp.Body, params["boundary"])
}

func nextWithin(t *testing.T, rd *batchReader) *gotPart {
	t.Helper()
	type result struct {
		part *gotPart
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		part, err := rd.next()
		ch <- result{part, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatal(r.err)
		}
		return r.part
	case <-time.After(20 * time.Second):
		t.Fatal("no part arrived")
		return nil
	}
}

func (p *poolDAV) setBatchHook(hook func(int)) {
	p.srv.batchHook.Store(&hook)
	p.t.Cleanup(func() { p.srv.batchHook.Store(nil) })
}

// A part reaches the client while later files are still being read, and a
// file that is ready first is sent first.
func TestDirectBatchProgressiveAndOutOfOrder(t *testing.T) {
	p := newPoolDAV(t, true, false)
	p.api("init", "docs", "", "", testMarker, "")
	for _, name := range []string{"f0", "f1", "f2"} {
		p.api("put", "docs", name, "", strings.Repeat(name, 50000), "")
	}
	hold := make(chan struct{})
	p.setBatchHook(func(i int) {
		if i != 1 {
			<-hold
		}
	})
	_, rd := p.openBatch(context.Background(), "docs", `{"paths":["f0","f1","f2","absent"]}`)
	first := nextWithin(t, rd)
	if first.index != 1 || first.data != strings.Repeat("f1", 50000) {
		t.Fatalf("first part is index %d", first.index)
	}
	close(hold)
	seen := map[int]string{1: first.data}
	var order []int
	for range 3 {
		part := nextWithin(t, rd)
		seen[part.index] = part.data + part.err
		order = append(order, part.index)
	}
	if _, err := rd.next(); err != io.EOF {
		t.Fatal("no closing boundary:", err)
	}
	// Absent names come last, after the root was checked again.
	if seen[0] != strings.Repeat("f0", 50000) || seen[2] != strings.Repeat("f2", 50000) || seen[3] != "missing" || order[2] != 3 {
		t.Fatalf("parts %v", order)
	}
}

// An absent name is only reported as missing while the root still verifies.
func TestDirectBatchMissingNeedsTheRoot(t *testing.T) {
	p := newPoolDAV(t, true, false)
	p.api("init", "docs", "", "", testMarker, "")
	entered, hold := make(chan struct{}), make(chan struct{})
	p.setBatchHook(func(int) { close(entered); <-hold })
	_, rd := p.openBatch(context.Background(), "docs", `{"paths":["a.txt","absent"]}`)
	select {
	case <-entered:
	case <-time.After(20 * time.Second):
		t.Fatal("the read did not start")
	}
	if resp, b := p.c.do("PUT", "/docs/"+markerPath, nil, strings.Replace(testMarker, "working", "picked", 1)); resp.StatusCode != 204 {
		t.Fatal(resp.Status, b)
	}
	close(hold)
	a, b := nextWithin(t, rd), nextWithin(t, rd)
	if a.index != 0 || a.data != "plain file" || b.index != 1 || b.err != "offline" {
		t.Fatalf("%d %q %q, %d %q", a.index, a.data, a.err, b.index, b.err)
	}
	if _, err := rd.next(); err != io.EOF {
		t.Fatal(err)
	}
}

// stallWriter is a client that stops reading: Write blocks until released.
type stallWriter struct {
	header  http.Header
	release chan struct{}
	writes  atomic.Int64
}

func (w *stallWriter) Header() http.Header { return w.header }
func (w *stallWriter) WriteHeader(int)     {}
func (w *stallWriter) Write(p []byte) (int, error) {
	w.writes.Add(1)
	<-w.release
	return 0, io.ErrClosedPipe
}

func TestDirectBatchReadAheadAndAbort(t *testing.T) {
	p := newPoolDAV(t, true, false)
	p.api("init", "docs", "", "", testMarker, "")
	const files, size = 24, 40000
	var names []string
	for i := range files {
		names = append(names, fmt.Sprintf("f%02d", i))
		p.api("put", "docs", names[i], "", strings.Repeat("x", size-i), "")
	}
	var started atomic.Int64
	p.setBatchHook(func(int) { started.Add(1) })

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("POST", roleURL("batch", "docs", "", "working"), strings.NewReader(`{"paths":`+jsonList(names...)+`}`)).WithContext(ctx)
	req.Host = "127.0.0.1"
	req.Header.Set(directHeader, "1")
	req.Header.Set("Content-Type", "application/json")
	w := &stallWriter{header: http.Header{}, release: make(chan struct{})}
	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		p.srv.ServeHTTP(w, req)
	}()
	// One part is with the stalled client and one waits in each reader.
	deadline := time.Now().Add(20 * time.Second)
	for started.Load() < batchReadAhead+1 || w.writes.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d reads started, %d writes", started.Load(), w.writes.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	p.srv.batchMem.mu.Lock()
	held := p.srv.batchMem.used
	p.srv.batchMem.mu.Unlock()
	if n := started.Load(); n != batchReadAhead+1 || held == 0 || held > (batchReadAhead+1)*size {
		t.Fatalf("a stalled client: %d of %d files read, %d bytes held", n, files, held)
	}
	// Other requests are not held up by it: no lock is kept across the send.
	p.api("put", "docs", "meanwhile", "", "written", "")
	if p.api("file", "docs", "meanwhile", "", "", "") != "written" {
		t.Fatal("read during a stalled batch")
	}

	// The client goes away: the response is aborted and everything is released.
	cancel()
	close(w.release)
	select {
	case got := <-done:
		if got != http.ErrAbortHandler {
			t.Fatalf("handler ended with %v", got)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the handler did not end")
	}
	if n := started.Load(); n > batchReadAhead+2 {
		t.Fatalf("%d files read after the abort", n)
	}
	if p.srv.batchMem.used != 0 || p.srv.staged.Load() != 0 {
		t.Fatalf("held after abort: %d bytes", p.srv.batchMem.used)
	}
	// The server still serves batches.
	parts, _ := p.batch("docs", `{"paths":["f00","meanwhile"]}`)
	if len(parts) != 2 || parts[1].data != "written" {
		t.Fatal("batch after an abort")
	}
}

// A real client that disconnects mid-response ends the request too.
func TestDirectBatchClientDisconnect(t *testing.T) {
	p := newPoolDAV(t, true, false)
	p.api("init", "docs", "", "", testMarker, "")
	var names []string
	for i := range 6 {
		names = append(names, fmt.Sprintf("f%d", i))
		p.api("put", "docs", names[i], "", strings.Repeat("y", 100000), "")
	}
	hold := make(chan struct{})
	var blocked atomic.Int64
	p.setBatchHook(func(i int) {
		if i > 0 {
			blocked.Add(1)
			<-hold
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	resp, rd := p.openBatch(ctx, "docs", `{"paths":`+jsonList(names...)+`}`)
	if nextWithin(t, rd).index != 0 {
		t.Fatal("first part")
	}
	cancel()
	_ = resp.Body.Close()
	close(hold)
	deadline := time.Now().Add(20 * time.Second)
	for {
		p.srv.batchMem.mu.Lock()
		held := p.srv.batchMem.used
		p.srv.batchMem.mu.Unlock()
		if held == 0 && blocked.Load() > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d bytes still held after the disconnect", held)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDirectBatchParse(t *testing.T) {
	if b := parseBatch([]byte(`{"paths":["a/b","c"]}`)); b == nil || len(b.paths) != 2 || b.ranged {
		t.Fatal("escaped key")
	}
	if b := parseBatch([]byte(`{"paths":["a"],"paths":["b"]}`)); b != nil {
		t.Fatal("duplicate key through an escape")
	}
	if b := parseBatch([]byte("{\n\t\"limit\" : 128 , \"to\":\"é\", \"from\":\"\", \"directory\":\"d/e\"}")); b == nil || !b.ranged || b.limit != 128 || b.dir != "d/e" || b.to != "é" {
		t.Fatal("range form")
	}
	var g byteGate
	if !g.acquire(context.Background(), 3, 4) || !g.acquire(context.Background(), 1, 4) {
		t.Fatal("gate")
	}
	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan bool)
	go func() { got <- g.acquire(ctx, 2, 4) }()
	g.release(1)
	select {
	case <-got:
		t.Fatal("admitted over the limit")
	case <-time.After(50 * time.Millisecond):
	}
	g.release(3)
	if !<-got {
		t.Fatal("not admitted after a release")
	}
	go func() { got <- g.acquire(ctx, 4, 4) }()
	cancel()
	if <-got || g.used != 2 {
		t.Fatal("a cancelled wait")
	}
}
