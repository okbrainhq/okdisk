package nativedav

import (
	"bytes"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"okdisk/tests/testutil"
)

func TestFixtureSmokeRealTwoReplica(t *testing.T) {
	env, dirID := newReplicaEnv(t)

	gotStores := testutil.StringSlice(env.DirStatus(dirID), "stores")
	wantStores := slices.Clone(env.IDs)
	sort.Strings(gotStores)
	sort.Strings(wantStores)
	if !slices.Equal(gotStores, wantStores) {
		t.Fatalf("stores mismatch: got %v want %v", gotStores, wantStores)
	}

	sha := testutil.SHA256Hex(writableOriginal)
	for _, store := range env.Paths {
		data, err := os.ReadFile(env.ObjPath(store, sha))
		if err != nil || !bytes.Equal(data, writableOriginal) {
			t.Fatalf("replica %s mismatch: err=%v", store, err)
		}
	}
	code, doc, data := env.Get(dirID, "report.txt", testutil.RunOpts{})
	if code != 0 || !bytes.Equal(data, writableOriginal) {
		t.Fatalf("core get mismatch: code=%d doc=%v", code, doc)
	}
	if items := testutil.Slice(env.OK("trash-list"), "items"); len(items) != 0 {
		t.Fatalf("expected empty trash, got %v", items)
	}
	if !testutil.Bool(env.OK("check"), "healthy") {
		t.Fatalf("expected healthy check")
	}
}

func TestSafeDefaultEveryDAVWriteMethodRefusedWithoutFlag(t *testing.T) {
	h := newDAVHarness(t, false)
	gen := h.generation()

	requests := []struct {
		method  string
		path    string
		headers map[string]string
		body    []byte
	}{
		{"PUT", writableFile, nil, []byte("replaced")},
		{"PUT", "/docs/new.txt", nil, []byte("new")},
		{"MKCOL", "/docs/new-folder", nil, nil},
		{"DELETE", writableFile, nil, nil},
		{"COPY", writableFile, map[string]string{"Destination": h.url("/docs/copy.txt")}, nil},
		{"MOVE", writableFile, map[string]string{"Destination": h.url("/docs/moved.txt")}, nil},
		{"LOCK", writableFile, map[string]string{
			"Content-Type": xmlHeaders["Content-Type"],
			"Depth":        "0",
		}, lockInfoBody},
		{"UNLOCK", writableFile, map[string]string{
			"Lock-Token": "<opaquelocktoken:11111111-1111-4111-8111-111111111111>",
		}, nil},
		{"PROPPATCH", writableFile, xmlHeaders, setNotePayload},
	}

	for _, tc := range requests {
		t.Run(tc.method+"_"+tc.path, func(t *testing.T) {
			r := h.req(tc.method, tc.path, refusedCodes, wireOpts{Headers: tc.headers, Body: tc.body})
			if r.HasHeader("Lock-Token") {
				t.Fatalf("refused %s returned Lock-Token header", tc.method)
			}
		})
	}

	h.req("PUT", writableFile, refusedCodes, wireOpts{Body: []byte("not sent"), Interim: boolPtr(false)})
	h.contents(writableFile, writableOriginal)
	if got := h.generation(); got != gen {
		t.Fatalf("generation changed: got %d want %d", got, gen)
	}
	if bins := h.bins(); len(bins) != 0 {
		t.Fatalf("expected empty trash, got %v", bins)
	}
	entries := testutil.Slice(h.env.OK("browse", h.dirID, ""), "entries")
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		m, _ := e.(map[string]any)
		names = append(names, testutil.Str(m, "name"))
	}
	if !slices.Equal(names, []string{"report.txt"}) {
		t.Fatalf("browse entries changed: %v", names)
	}
	h.assertNoAdmin()
}

func TestWritableFinderTempSaveMoveOverwrites(t *testing.T) {
	h := newDAVHarness(t, true)
	tmp := "/docs/.report%20save%20temporary"
	edited := []byte("Finder replacement\x00\xff\n")

	h.req1("PUT", tmp, 201, wireOpts{Body: edited})
	h.contents(tmp, edited)
	h.contents(writableFile, writableOriginal)
	h.transfer("MOVE", tmp, writableFile, []int{204}, "T", nil)
	h.req1("GET", tmp, 404, wireOpts{})
	h.contents(writableFile, edited)
	h.coreBytes("report.txt", edited)

	sha := testutil.SHA256Hex(edited)
	for _, store := range h.env.Paths {
		got, err := os.ReadFile(h.env.ObjPath(store, sha))
		if err != nil || !bytes.Equal(got, edited) {
			t.Fatalf("replica %s mismatch: err=%v", store, err)
		}
	}
}

func TestWritablePutContentLengthAndChunkedWithExpect(t *testing.T) {
	h := newDAVHarness(t, true)
	path := "/docs/upload.bin"

	h.req1("PUT", path, 201, wireOpts{Body: []byte("\xff\x00first"), Interim: boolPtr(true)})
	h.contents(path, []byte("\xff\x00first"))

	seq := make([]byte, 256*17)
	for i := range seq {
		seq[i] = byte(i % 256)
	}
	chunks := [][]byte{[]byte("first\r\n"), seq, []byte("last\x00\xff")}
	joined := bytes.Join(chunks, nil)
	h.req1("PUT", path, 204, wireOpts{Chunks: chunks, Interim: boolPtr(true)})
	h.contents(path, joined)
	h.coreBytes("upload.bin", joined)

	gen := h.generation()
	h.req1("PUT", path, 412, wireOpts{
		Headers: map[string]string{"If-None-Match": "*"},
		Body:    []byte("withheld"),
		Interim: boolPtr(false),
	})
	h.contents(path, joined)
	if got := h.generation(); got != gen {
		t.Fatalf("generation changed after 412: got %d want %d", got, gen)
	}
}

func TestWritableNestedMkcolAndDeleteToBin(t *testing.T) {
	h := newDAVHarness(t, true)
	h.req1("MKCOL", "/docs/parent/child", 409, wireOpts{})
	h.req1("MKCOL", "/docs/parent", 201, wireOpts{})
	h.req1("MKCOL", "/docs/parent/child", 201, wireOpts{})
	h.req1("MKCOL", "/docs/parent/child", 405, wireOpts{})

	nested := "/docs/parent/child/payload"
	h.req1("PUT", nested, 201, wireOpts{Body: []byte("nested payload")})
	h.req1("DELETE", writableFile, 204, wireOpts{})
	h.req1("GET", writableFile, 404, wireOpts{})
	h.req1("DELETE", "/docs/parent/", 204, wireOpts{})
	h.req1("GET", nested, 404, wireOpts{})
	h.req1("PROPFIND", "/docs/parent/", 404, wireOpts{Headers: map[string]string{"Depth": "0"}})

	type binKey struct{ kind, path string }
	items := make(map[binKey]map[string]any)
	for _, it := range h.bins() {
		items[binKey{testutil.Str(it, "kind"), testutil.Str(it, "path")}] = it
	}
	if len(items) != 2 || items[binKey{"file", "report.txt"}] == nil || items[binKey{"folder", "parent"}] == nil {
		t.Fatalf("unexpected trash items: %v", items)
	}
	if got := testutil.Int(items[binKey{"folder", "parent"}], "files"); got != 1 {
		t.Fatalf("expected parent bin entry files=1, got %d", got)
	}
	for _, it := range items {
		h.env.OK("trash-restore", testutil.Str(it, "id"))
	}
	h.contents(writableFile, writableOriginal)
	h.contents(nested, []byte("nested payload"))
}

func TestWritableFileCopyAndMoveOverwrite(t *testing.T) {
	h := newDAVHarness(t, true)
	for _, method := range []string{"COPY", "MOVE"} {
		t.Run(method, func(t *testing.T) {
			src := fmt.Sprintf("/docs/%s-src.txt", method)
			dst := fmt.Sprintf("/docs/%s-dst.txt", method)
			fresh := fmt.Sprintf("/docs/%s-new.txt", method)

			h.req1("PUT", src, 201, wireOpts{Body: []byte("source")})
			h.req1("PUT", dst, 201, wireOpts{Body: []byte("destination")})
			gen := h.generation()
			h.transfer(method, src, dst, []int{412}, "F", nil)
			h.contents(src, []byte("source"))
			h.contents(dst, []byte("destination"))
			if got := h.generation(); got != gen {
				t.Fatalf("generation changed on Overwrite: F: got %d want %d", got, gen)
			}

			h.transfer(method, src, dst, []int{204}, "T", nil)
			h.contents(dst, []byte("source"))
			if method == "COPY" {
				h.contents(src, []byte("source"))
			} else {
				h.req1("GET", src, 404, wireOpts{})
			}
			h.transfer(method, dst, fresh, []int{201}, "F", nil)
			h.contents(fresh, []byte("source"))
		})
	}
}

func TestWritableCollectionCopyAndMoveOverwrite(t *testing.T) {
	h := newDAVHarness(t, true)
	for _, method := range []string{"COPY", "MOVE"} {
		t.Run(method, func(t *testing.T) {
			src := fmt.Sprintf("/docs/%s-tree/", method)
			dst := fmt.Sprintf("/docs/%s-target/", method)
			fresh := fmt.Sprintf("/docs/%s-new/", method)

			for _, folder := range []string{src, src + "sub/", src + "empty/", dst} {
				h.req1("MKCOL", folder, 201, wireOpts{})
			}
			h.req1("PUT", src+"sub/file", 201, wireOpts{Body: []byte("nested source")})
			h.req1("PUT", dst+"obsolete", 201, wireOpts{Body: []byte("only in destination")})

			gen := h.generation()
			h.transfer(method, src, dst, []int{412}, "F", map[string]string{"Depth": "infinity"})
			h.contents(src+"sub/file", []byte("nested source"))
			h.contents(dst+"obsolete", []byte("only in destination"))
			if got := h.generation(); got != gen {
				t.Fatalf("generation changed: got %d want %d", got, gen)
			}

			h.transfer(method, src, dst, []int{204}, "T", map[string]string{"Depth": "infinity"})
			h.contents(dst+"sub/file", []byte("nested source"))
			h.req1("GET", dst+"obsolete", 404, wireOpts{})
			h.propfind(dst+"empty/", "<D:propname/>", "0")

			if method == "COPY" {
				h.contents(src+"sub/file", []byte("nested source"))
				h.transfer(method, src, fresh, []int{201}, "F", map[string]string{"Depth": "0"})
				h.propfind(fresh, "<D:propname/>", "0")
				h.req1("GET", fresh+"sub/file", 404, wireOpts{})
			} else {
				h.req1("PROPFIND", src, 404, wireOpts{Headers: map[string]string{"Depth": "0"}})
				h.transfer(method, dst, fresh, []int{201}, "F", map[string]string{"Depth": "infinity"})
				h.contents(fresh+"sub/file", []byte("nested source"))
			}
		})
	}
}

func TestWritableDeepCollectionCopyAndMoveOverwrite(t *testing.T) {
	h := newDAVHarness(t, true)
	// Deeper than the store's 16 simultaneous listing reservations.
	nested := strings.Repeat("d/", 20) + "payload"
	body := []byte("deep payload")
	h.env.PutOK(h.dirID, "source/"+nested, body)

	src, dst := "/docs/source/", "/docs/deep-target/"
	h.req1("MKCOL", dst, 201, wireOpts{})
	h.req1("PUT", dst+"obsolete", 201, wireOpts{Body: []byte("old target")})
	h.transfer("COPY", src, dst, []int{204}, "T", map[string]string{"Depth": "infinity"})
	h.contents(src+nested, body)
	h.contents(dst+nested, body)
	h.req1("GET", dst+"obsolete", 404, wireOpts{})
	h.transfer("MOVE", src, dst, []int{204}, "T", map[string]string{"Depth": "infinity"})
	h.req1("GET", src+nested, 404, wireOpts{})
	h.contents(dst+nested, body)
	h.coreBytes("deep-target/"+nested, body)
}

func TestWritableInvalidDestinationsHaveNoSideEffects(t *testing.T) {
	h := newDAVHarness(t, true)
	tree := "/docs/tree/"
	h.req1("MKCOL", tree, 201, wireOpts{})
	h.req1("PUT", tree+"child", 201, wireOpts{Body: []byte("child")})

	gen := h.generation()
	for _, method := range []string{"COPY", "MOVE"} {
		cases := []struct {
			name     string
			hasDest  bool
			dest     string
			expected []int
		}{
			{"missing", false, "", []int{400}},
			{"foreign", true, "http://127.0.0.1:0/docs/foreign.txt", []int{400, 403, 502}},
			// Another top-level directory is a valid destination now (TestWritableAcrossDirectories);
			// one that does not exist is a missing parent collection.
			{"cross-dir", true, h.url("/nosuch/cross-dir.txt"), []int{403, 409, 502}},
			{"no-parent", true, h.url("/docs/no-parent/target.txt"), []int{409}},
			{"self", true, h.url(writableFile), []int{403}},
		}
		for _, tc := range cases {
			t.Run(method+"_"+tc.name, func(t *testing.T) {
				var hdrs map[string]string
				if tc.hasDest {
					hdrs = map[string]string{"Destination": tc.dest}
				}
				h.req(method, writableFile, tc.expected, wireOpts{Headers: hdrs})
			})
		}
		h.transfer(method, tree, tree+"subtree/", []int{403, 409}, "T", nil)
	}

	h.contents(writableFile, writableOriginal)
	h.contents(tree+"child", []byte("child"))
	h.req1("GET", "/nosuch/cross-dir.txt", 404, wireOpts{})
	h.req1("PROPFIND", tree+"subtree/", 404, wireOpts{Headers: map[string]string{"Depth": "0"}})
	if got := h.generation(); got != gen {
		t.Fatalf("generation changed: got %d want %d", got, gen)
	}
	if bins := h.bins(); len(bins) != 0 {
		t.Fatalf("expected empty trash, got %v", bins)
	}
}

// MOVE and COPY into another top-level directory (linux/SHARED-MODE-PLAN.md, Phase 6) also work
// between the plain directories of the standalone okdisk-dav: copy, read back, then delete.
func TestWritableAcrossDirectories(t *testing.T) {
	h := newDAVHarness(t, true)
	h.req1("MKCOL", "/docs/tree/", 201, wireOpts{})
	h.req1("PUT", "/docs/tree/child", 201, wireOpts{Body: []byte("child")})

	h.transfer("COPY", writableFile, "/other/copied.txt", []int{201}, "F", nil)
	h.contents("/other/copied.txt", writableOriginal)
	h.contents(writableFile, writableOriginal)
	h.transfer("COPY", "/docs/tree/child", "/other/copied.txt", []int{412}, "F", nil)
	h.contents("/other/copied.txt", writableOriginal)

	h.transfer("MOVE", "/docs/tree/", "/other/tree/", []int{201}, "T", nil)
	h.contents("/other/tree/child", []byte("child"))
	h.req1("PROPFIND", "/docs/tree/", 404, wireOpts{Headers: map[string]string{"Depth": "0"}})

	// The same bytes at the destination: a MOVE with Overwrite: F just deletes the source.
	h.transfer("MOVE", writableFile, "/other/copied.txt", []int{204}, "F", nil)
	h.req1("GET", writableFile, 404, wireOpts{})
	h.contents("/other/copied.txt", writableOriginal)
	h.transfer("MOVE", "/other/copied.txt", "/nosuch/copied.txt", []int{409}, "T", nil)
	h.contents("/other/copied.txt", writableOriginal)
}

func TestWritableTopDirsImmutableAndNoAdmin(t *testing.T) {
	h := newDAVHarness(t, true)
	gen := h.generation()

	cases := []struct {
		name     string
		method   string
		path     string
		headers  map[string]string
		body     []byte
		expected []int
	}{
		{"mkcol_root", "MKCOL", "/new-root", nil, nil, refusedCodes},
		{"delete_docs", "DELETE", "/docs/", nil, nil, refusedCodes},
		{"put_docs", "PUT", "/docs/", nil, []byte("cannot change a directory into a file"), []int{403, 405, 409}},
		{"move_docs", "MOVE", "/docs/", map[string]string{"Destination": h.url("/renamed/")}, nil, []int{403, 405, 409}},
		{"copy_docs", "COPY", "/docs/", map[string]string{"Destination": h.url("/copied/")}, nil, []int{403, 405, 409}},
		{"move_into_docs", "MOVE", writableFile, map[string]string{"Destination": h.url("/docs/")}, nil, []int{403, 405, 409}},
		{"copy_into_docs", "COPY", writableFile, map[string]string{"Destination": h.url("/docs/")}, nil, []int{403, 405, 409}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h.req(tc.method, tc.path, tc.expected, wireOpts{Headers: tc.headers, Body: tc.body})
		})
	}

	h.contents(writableFile, writableOriginal)
	root := h.propfind("/", "<D:propname/>", "1")
	var paths []string
	for _, r := range root.findAll(davNS, "response") {
		href, _ := r.findText(davNS, "href")
		rawPath, _, _ := splitHref(href)
		paths = append(paths, strings.TrimRight(rawPath, "/"))
	}
	sort.Strings(paths)
	if !slices.Equal(paths, []string{"", "/docs", "/other"}) {
		t.Fatalf("unexpected root listing: %v", paths)
	}
	if got := h.generation(); got != gen {
		t.Fatalf("generation changed: got %d want %d", got, gen)
	}
	if bins := h.bins(); len(bins) != 0 {
		t.Fatalf("expected empty trash, got %v", bins)
	}
	h.assertNoAdmin()
}

func TestWritableLockContentionRefreshAndUnlock(t *testing.T) {
	h := newDAVHarness(t, true)
	token := h.lock(writableFile, 200, "Second-120")
	gen := h.generation()

	h.req1("LOCK", writableFile, 423, wireOpts{
		Headers: map[string]string{"Content-Type": xmlHeaders["Content-Type"], "Depth": "0"},
		Body:    lockInfoBody,
	})
	h.req1("PUT", writableFile, 423, wireOpts{Body: []byte("blocked")})
	h.req1("UNLOCK", writableFile, 409, wireOpts{
		Headers: map[string]string{"Lock-Token": "<opaquelocktoken:11111111-1111-4111-8111-111111111111>"},
	})
	if got := h.generation(); got != gen {
		t.Fatalf("generation changed during lock contention: got %d want %d", got, gen)
	}

	refresh := h.req1("LOCK", writableFile, 200, wireOpts{
		Headers: map[string]string{"If": "(" + token + ")", "Timeout": "Second-13"},
	})
	active := h.activeLock(refresh)
	lt := active.find(davNS, "locktoken")
	if lt == nil {
		t.Fatalf("missing locktoken on refresh")
	}
	href, _ := lt.findText(davNS, "href")
	if href != token[1:len(token)-1] {
		t.Fatalf("refresh token mismatch: got %q want %q", href, token[1:len(token)-1])
	}
	timeoutText, _ := active.findText(davNS, "timeout")
	if !regexp.MustCompile(`^Second-1[23]$`).MatchString(timeoutText) {
		t.Fatalf("unexpected refresh timeout: %q", timeoutText)
	}

	h.req1("PUT", writableFile, 204, wireOpts{
		Headers: map[string]string{"If": "(" + token + ")"},
		Body:    []byte("token accepted"),
	})
	h.req1("UNLOCK", writableFile, 204, wireOpts{
		Headers: map[string]string{"Lock-Token": token},
	})
	h.req1("PUT", writableFile, 204, wireOpts{Body: []byte("unlocked")})
	h.contents(writableFile, []byte("unlocked"))
}

func TestWritableLockExpiresWithoutUnlock(t *testing.T) {
	h := newDAVHarness(t, true)
	token := h.lock(writableFile, 200, "Second-2")
	h.req1("PUT", writableFile, 423, wireOpts{Body: []byte("too soon")})

	deadline := time.Now().Add(6 * time.Second)
	for {
		r := h.req("LOCK", writableFile, []int{200, 423}, wireOpts{
			Headers: map[string]string{
				"Content-Type": xmlHeaders["Content-Type"],
				"Depth":        "0",
				"Timeout":      "Second-30",
			},
			Body: lockInfoBody,
		})
		if r.Status == 200 {
			newToken := r.Header("Lock-Token")
			if newToken == "" || newToken == token {
				t.Fatalf("expected fresh Lock-Token different from %q, got %q", token, newToken)
			}
			h.req1("UNLOCK", writableFile, 204, wireOpts{Headers: map[string]string{"Lock-Token": newToken}})
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Second-2 lock did not expire")
		}
		time.Sleep(100 * time.Millisecond)
	}
	h.contents(writableFile, writableOriginal)
}

func TestWritableLockMissingNameThenPut(t *testing.T) {
	h := newDAVHarness(t, true)
	path := "/docs/new-locked.txt"
	h.req1("GET", path, 404, wireOpts{})
	token := h.lock(path, 201, "Second-120")
	h.contents(path, nil)
	h.req1("PUT", path, 423, wireOpts{Body: []byte("no token")})
	h.req1("PUT", path, 204, wireOpts{
		Headers: map[string]string{"If": "(" + token + ")"},
		Body:    []byte("created via lock"),
	})
	h.req1("UNLOCK", path, 204, wireOpts{Headers: map[string]string{"Lock-Token": token}})
	h.coreBytes("new-locked.txt", []byte("created via lock"))
}

func TestWritableTaggedIfDestinationTokensAreScoped(t *testing.T) {
	h := newDAVHarness(t, true)
	for _, method := range []string{"COPY", "MOVE"} {
		t.Run(method, func(t *testing.T) {
			src := fmt.Sprintf("/docs/%s-source", method)
			dst := fmt.Sprintf("/docs/%s-locked", method)
			h.req1("PUT", src, 201, wireOpts{Body: []byte("incoming")})
			h.req1("PUT", dst, 201, wireOpts{Body: []byte("protected")})
			token := h.lock(dst, 200, "Second-120")

			gen := h.generation()
			h.transfer(method, src, dst, []int{423}, "T", nil)
			h.transfer(method, src, dst, []int{412}, "T", map[string]string{
				"If": fmt.Sprintf("<%s> (%s)", h.url(src), token),
			})
			h.contents(dst, []byte("protected"))
			h.contents(src, []byte("incoming"))
			if got := h.generation(); got != gen {
				t.Fatalf("generation changed: got %d want %d", got, gen)
			}

			h.transfer(method, src, dst, []int{204}, "T", map[string]string{
				"If": fmt.Sprintf("<%s> (%s)", h.url(dst), token),
			})
			h.contents(dst, []byte("incoming"))
			if method == "MOVE" {
				h.req1("GET", src, 404, wireOpts{})
			} else {
				h.contents(src, []byte("incoming"))
			}
		})
	}
}

func TestWritableMatchingAndStaleValidators(t *testing.T) {
	h := newDAVHarness(t, true)
	initial := h.req1("GET", writableFile, 200, wireOpts{})
	etag := initial.Header("ETag")
	if !regexp.MustCompile(`^"[^"\r\n]+"$`).MatchString(etag) {
		t.Fatalf("expected strong ETag, got %q", etag)
	}

	h.req1("GET", writableFile, 304, wireOpts{Headers: map[string]string{"If-None-Match": etag}})
	h.req1("PUT", writableFile, 204, wireOpts{
		Headers: map[string]string{"If-Match": etag},
		Body:    []byte("edited"),
	})
	fresh := h.req1("GET", writableFile, 200, wireOpts{Headers: map[string]string{"If-None-Match": etag}})
	if !bytes.Equal(fresh.Body, []byte("edited")) {
		t.Fatalf("unexpected fresh body: %q", fresh.Body)
	}
	newETag := fresh.Header("ETag")
	if newETag == "" || newETag == etag {
		t.Fatalf("expected new ETag different from %q, got %q", etag, newETag)
	}

	gen := h.generation()
	h.req1("PUT", writableFile, 412, wireOpts{
		Headers: map[string]string{"If-Match": etag},
		Body:    []byte("stale write"),
	})
	h.req1("DELETE", writableFile, 412, wireOpts{Headers: map[string]string{"If-Match": etag}})
	h.req1("PUT", writableFile, 412, wireOpts{
		Headers: map[string]string{"If": fmt.Sprintf("([%s])", etag)},
		Body:    []byte("stale DAV write"),
	})
	h.contents(writableFile, []byte("edited"))
	if got := h.generation(); got != gen {
		t.Fatalf("generation changed after stale validators: got %d want %d", got, gen)
	}
	if bins := h.bins(); len(bins) != 0 {
		t.Fatalf("expected empty trash, got %v", bins)
	}

	h.req1("PUT", writableFile, 204, wireOpts{
		Headers: map[string]string{"If": fmt.Sprintf("([%s])", newETag)},
		Body:    []byte("DAV edit"),
	})
	h.contents(writableFile, []byte("DAV edit"))
}

func TestWritableDeadPropertyRoundtripAndProtectedRollback(t *testing.T) {
	h := newDAVHarness(t, true)
	note := clarkTag(testNS, "note")
	etag := clarkTag(davNS, "getetag")
	missing := clarkTag(testNS, "missing")
	selector := "<D:prop><T:note/><D:getetag/><T:missing/></D:prop>"

	readProps := func(sel string) map[string]propResult {
		t.Helper()
		return h.propstats(h.propfind(writableFile, sel, "0"), writableFile)
	}

	before := readProps(selector)
	if before[note].Status != 404 {
		t.Fatalf("expected note=404 before patch, got %+v", before[note])
	}
	if before[etag].Status != 200 {
		t.Fatalf("expected getetag=200 before patch, got %+v", before[etag])
	}
	originalETag := before[etag].Node.Text

	resp := h.req1("PROPPATCH", writableFile, 207, wireOpts{Headers: xmlHeaders, Body: setNotePayload})
	respXML, err := parseXML(resp.Body)
	if err != nil {
		t.Fatalf("parse PROPPATCH XML: %v", err)
	}
	if got := h.propstats(respXML, writableFile)[note].Status; got != 200 {
		t.Fatalf("expected PROPPATCH note=200, got %d", got)
	}

	named := readProps(selector)
	if named[missing].Status != 404 || named[note].Status != 200 || named[note].Node.Text != "First & second" {
		t.Fatalf("named prop mismatch: %+v", named)
	}

	allprops := readProps("<D:allprop/>")
	if allprops[note].Status != 200 || allprops[note].Node.Text != "First & second" {
		t.Fatalf("allprop note mismatch: %+v", allprops[note])
	}

	names := readProps("<D:propname/>")
	for _, name := range []string{note, etag} {
		pr := names[name]
		if pr.Status != 200 || strings.TrimSpace(pr.Node.Text) != "" || len(pr.Node.Children) != 0 {
			t.Fatalf("propname mismatch for %s: %+v", name, pr)
		}
	}

	changes := propPatchBody(`<D:set><D:prop><T:note>uncommitted</T:note><D:getetag>forged</D:getetag></D:prop></D:set>`)
	resp = h.req1("PROPPATCH", writableFile, 207, wireOpts{Headers: xmlHeaders, Body: changes})
	respXML, err = parseXML(resp.Body)
	if err != nil {
		t.Fatalf("parse failed PROPPATCH XML: %v", err)
	}
	failures := h.propstats(respXML, writableFile)
	if failures[etag].Status != 403 || failures[note].Status != 424 {
		t.Fatalf("expected getetag=403 note=424, got %+v", failures)
	}

	after := readProps(selector)
	if after[note].Node.Text != "First & second" || after[etag].Node.Text != originalETag {
		t.Fatalf("protected rollback failed: note=%q etag=%q", after[note].Node.Text, after[etag].Node.Text)
	}
	h.contents(writableFile, writableOriginal)

	resp = h.req1("PROPPATCH", writableFile, 207, wireOpts{
		Headers: xmlHeaders,
		Body:    propPatchBody(`<D:remove><D:prop><T:note/></D:prop></D:remove>`),
	})
	respXML, err = parseXML(resp.Body)
	if err != nil {
		t.Fatalf("parse remove PROPPATCH XML: %v", err)
	}
	if got := h.propstats(respXML, writableFile)[note].Status; got != 200 {
		t.Fatalf("expected remove note=200, got %d", got)
	}
	if got := readProps(selector)[note].Status; got != 404 {
		t.Fatalf("expected note=404 after remove, got %d", got)
	}
}
