package nativedav

import (
	"bytes"
	"maps"
	"reflect"
	"strings"
	"testing"

	"okdisk/tests/testutil"
)

var (
	noteTag  = clarkTag(testNS, "note")
	winTag   = clarkTag(winNS, "Win32LastModifiedTime")
	mtimeTag = clarkTag(davNS, "getlastmodified")
)

func setPropsXML(props string) string {
	return "<D:set><D:prop>" + props + "</D:prop></D:set>"
}

func timePropXML(val string) string {
	return "<D:getlastmodified>" + val + "</D:getlastmodified>"
}

func (h *davHarness) patchExpect(path, changes string, wantCodes map[string]int) {
	h.t.Helper()
	reply := h.req1("PROPPATCH", path, 207, wireOpts{
		Headers: xmlHeaders,
		Body:    propPatchBody(changes),
	})
	root, err := parseXML(reply.Body)
	if err != nil {
		h.t.Fatalf("parse PROPPATCH XML for %s: %v", path, err)
	}
	props := h.propstats(root, path)
	gotCodes := make(map[string]int, len(props))
	for k, v := range props {
		gotCodes[k] = v.Status
	}
	if !maps.Equal(gotCodes, wantCodes) {
		h.t.Fatalf("PROPPATCH %s status mismatch: got %v want %v", path, gotCodes, wantCodes)
	}
}

func (h *davHarness) browseEntry(name string) map[string]any {
	h.t.Helper()
	for _, raw := range testutil.Slice(h.env.OK("browse", h.dirID), "entries") {
		m, _ := raw.(map[string]any)
		if testutil.Str(m, "name") == name {
			return m
		}
	}
	h.t.Fatalf("entry %q not found in browse", name)
	return nil
}

func (h *davHarness) assertMTime(path string, sec, ns int64, isFile bool) {
	h.t.Helper()
	date := httpDate(sec)
	root := h.propfind(path, "<D:prop><D:getlastmodified/></D:prop>", "0")
	pr := h.propstats(root, path)[mtimeTag]
	if pr.Status != 200 || pr.Node == nil || pr.Node.Text != date {
		h.t.Fatalf("PROPFIND mtime mismatch for %s: got status=%d text=%q want %q", path, pr.Status, pr.Node.Text, date)
	}
	if isFile {
		if got := h.req1("HEAD", path, 200, wireOpts{}).Header("Last-Modified"); got != date {
			h.t.Fatalf("HEAD Last-Modified mismatch for %s: got %q want %q", path, got, date)
		}
	}
	trimmed := strings.TrimRight(path, "/")
	base := trimmed[strings.LastIndexByte(trimmed, '/')+1:]
	entry := h.browseEntry(base)
	mtime := testutil.Map(testutil.Map(entry, "attrs"), "mtime")
	if gotSec, gotNS := testutil.Int64(mtime, "seconds"), testutil.Int64(mtime, "nanoseconds"); gotSec != sec || gotNS != ns {
		h.t.Fatalf("catalog mtime mismatch for %s: got (%d,%d) want (%d,%d)", path, gotSec, gotNS, sec, ns)
	}
}

func (h *davHarness) assertNote(expected string) {
	h.t.Helper()
	root := h.propfind(writableFile, "<D:prop><T:note/></D:prop>", "0")
	pr := h.propstats(root, writableFile)[noteTag]
	if pr.Status != 200 || pr.Node == nil || pr.Node.Text != expected {
		h.t.Fatalf("note mismatch: got status=%d text=%q want %q", pr.Status, pr.Node.Text, expected)
	}
}

func TestTimestampsLiveMtimeUpdatesCatalogNotPayloadOrOtherAttrs(t *testing.T) {
	h := newDAVHarness(t, true)
	h.env.OK("setattrs", h.dirID, "report.txt", "file",
		"416:1599999999000000031:1600000000000000000", "")
	before := h.browseEntry("report.txt")
	etag := h.req1("HEAD", writableFile, 200, wireOpts{}).Header("ETag")

	const sec = int64(1700000001)
	h.patchExpect(writableFile, setPropsXML(timePropXML(httpDate(sec))+"<T:note>saved</T:note>"),
		map[string]int{mtimeTag: 200, noteTag: 200})
	h.assertMTime(writableFile, sec, 0, true)
	h.assertNote("saved")

	reply := h.req1("GET", writableFile, 200, wireOpts{})
	if !bytes.Equal(reply.Body, writableOriginal) || reply.Header("ETag") != etag {
		t.Fatalf("GET changed payload or ETag: etag=%q want=%q", reply.Header("ETag"), etag)
	}
	after := h.browseEntry("report.txt")
	beforeAttrs := testutil.Map(before, "attrs")
	afterAttrs := testutil.Map(after, "attrs")
	for _, attr := range []string{"mode", "atime"} {
		if !reflect.DeepEqual(afterAttrs[attr], beforeAttrs[attr]) {
			t.Fatalf("attr %s changed: before=%v after=%v", attr, beforeAttrs[attr], afterAttrs[attr])
		}
	}
}

func TestTimestampsWindowsAliasAndDocumentOrderWriteOneTimestamp(t *testing.T) {
	h := newDAVHarness(t, true)
	start := h.generation()
	win := `<W:Win32LastModifiedTime xmlns:W="urn:schemas-microsoft-com:">Tue, 14 Nov 2023 23:13:20 +0100</W:Win32LastModifiedTime>`

	h.patchExpect(writableFile, setPropsXML(timePropXML("1"))+setPropsXML(win),
		map[string]int{mtimeTag: 200, winTag: 200})
	h.assertMTime(writableFile, 1700000000, 0, true)
	if got := h.generation(); got != start+1 {
		t.Fatalf("expected generation=%d, got %d", start+1, got)
	}

	h.patchExpect(writableFile, setPropsXML(win)+setPropsXML(timePropXML("1700000000.123456789")),
		map[string]int{mtimeTag: 200, winTag: 200})
	h.assertMTime(writableFile, 1700000000, 123456789, true)

	// This is a write alias, not a fake stored dead property.
	res := h.propfind(writableFile, `<D:prop><W:Win32LastModifiedTime xmlns:W="urn:schemas-microsoft-com:"/></D:prop>`, "0")
	if got := h.propstats(res, writableFile)[winTag].Status; got != 404 {
		t.Fatalf("expected Win32LastModifiedTime PROPFIND=404, got %d", got)
	}
}

func TestTimestampsFailedPatchesDoNotTouchGenerationAttrsOrDeadProps(t *testing.T) {
	h := newDAVHarness(t, true)
	h.patchExpect(writableFile, setPropsXML(timePropXML("1700000000")+"<T:note>kept</T:note>"),
		map[string]int{mtimeTag: 200, noteTag: 200})
	before := h.browseEntry("report.txt")
	gen := h.generation()

	change := setPropsXML(timePropXML("1700000001") + "<T:note>discarded</T:note>")
	h.patchExpect(writableFile, change+setPropsXML("<D:getetag/>"),
		map[string]int{mtimeTag: 424, noteTag: 424, clarkTag(davNS, "getetag"): 403})

	badValues := []string{
		"Thu, 30 Feb 2023 00:00:00 GMT",
		"Thu, 29 Feb 2024 24:00:00 GMT",
		"Tue, 14 Nov 2023 22:13:20 GMT junk",
		"4294967296",
		"NaN",
		"<T:not-text/>",
	}
	for _, value := range badValues {
		t.Run(value, func(t *testing.T) {
			h.patchExpect(writableFile, change+setPropsXML(timePropXML(value)),
				map[string]int{mtimeTag: 400, noteTag: 424})
		})
	}

	h.patchExpect(writableFile, "<D:remove><D:prop><D:getlastmodified/><T:note/></D:prop></D:remove>",
		map[string]int{mtimeTag: 403, noteTag: 424})

	for _, path := range []string{"/", "/docs/"} {
		h.patchExpect(path, change, map[string]int{mtimeTag: 403, noteTag: 424})
	}

	if got := h.generation(); got != gen {
		t.Fatalf("generation changed after failed patches: got %d want %d", got, gen)
	}
	if after := h.browseEntry("report.txt"); !reflect.DeepEqual(after, before) {
		t.Fatalf("entry changed after failed patches: before=%v after=%v", before, after)
	}
	h.assertNote("kept")
}

func TestTimestampsPutAndMkcolMtimeAndBadHeaders(t *testing.T) {
	h := newDAVHarness(t, true)
	f, d := "/docs/upload.txt", "/docs/new-folder"

	h.req1("PUT", f, 201, wireOpts{Headers: map[string]string{"x-oc-mtime": "0"}, Body: []byte("first")})
	h.assertMTime(f, 0, 0, true)

	h.req1("PUT", f, 204, wireOpts{Headers: map[string]string{"X-OC-Mtime": "1700000002"}, Body: []byte("second")})
	h.assertMTime(f, 1700000002, 0, true)

	h.req1("MKCOL", d, 201, wireOpts{Headers: map[string]string{"X-OC-Mtime": "4294967295"}})
	h.assertMTime(d+"/", 4294967295, 0, false)

	h.patchExpect(d+"/", setPropsXML(timePropXML("Thu, 29 Feb 2024 00:00:00 GMT")), map[string]int{mtimeTag: 200})
	h.assertMTime(d+"/", 1709164800, 0, false)

	before := h.generation()
	missing := "/docs/not-created"
	badHeaders := []string{"", "-1", "+1", "1.5", "1, 2", "4294967296", "99999999999999999999"}
	for _, value := range badHeaders {
		t.Run("hdr_"+value, func(t *testing.T) {
			hdr := map[string]string{"X-OC-Mtime": value}
			h.req1("PUT", f, 400, wireOpts{Headers: hdr, Body: []byte("do not overwrite")})
			h.req1("PUT", missing, 400, wireOpts{Headers: hdr, Body: []byte("do not create")})
			h.req1("MKCOL", missing, 400, wireOpts{Headers: hdr})
		})
	}

	if got := h.generation(); got != before {
		t.Fatalf("generation changed after bad X-OC-Mtime headers: got %d want %d", got, before)
	}
	h.req1("HEAD", missing, 404, wireOpts{})
	h.contents(f, []byte("second"))
	h.assertMTime(f, 1700000002, 0, true)
}
