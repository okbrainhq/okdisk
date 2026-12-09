package nativedav

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// runProtocolCases is a faithful port of native_dav_protocol_cases.py against a live read-only daemon.
func runProtocolCases(t *testing.T, port int, path string) {
	t.Helper()

	call := func(method, target string, headers map[string]string, body []byte) *rawReply {
		t.Helper()
		if target == "" {
			target = path
		}
		conn := dialRaw(t, port, 20*time.Second)
		defer conn.Close()
		return conn.do(method, target, body, headers, 4*mib)
	}

	propfind := func(selectors, target string) *rawReply {
		t.Helper()
		body := []byte(`<propfind xmlns="DAV:">` + selectors + `</propfind>`)
		return call("PROPFIND", target, map[string]string{
			"Depth":        "0",
			"Content-Type": "application/xml",
		}, body)
	}

	propstats := func(selectors, target string) map[string][]*xmlNode {
		t.Helper()
		reply := expectStatus(t, propfind(selectors, target), 207)
		root, err := parseXML(reply.Body)
		if err != nil {
			t.Fatalf("parse propstats XML: %v\nbody=%q", err, truncateBytes(reply.Body, 800))
		}
		responses := root.findAll(davNS, "response")
		if len(responses) != 1 {
			t.Fatalf("expected 1 DAV:response, got %d", len(responses))
		}
		out := make(map[string][]*xmlNode)
		for _, ps := range responses[0].findAll(davNS, "propstat") {
			statusText, _ := ps.findText(davNS, "status")
			propBox := ps.find(davNS, "prop")
			if propBox == nil {
				t.Fatalf("missing DAV:prop in propstat %q", statusText)
			}
			out[statusText] = propBox.Children
		}
		return out
	}

	tagSet := func(nodes []*xmlNode) []string {
		out := make([]string, 0, len(nodes))
		for _, n := range nodes {
			out = append(out, n.tag())
		}
		sort.Strings(out)
		return out
	}

	const (
		yes = "HTTP/1.1 200 OK"
		no  = "HTTP/1.1 404 Not Found"
	)

	// 1. Custom namespace escaping, empty namespace, and xml:lang.
	ns := `urn:example:a&b"c`
	stats := propstats(`<prop><getetag/><getcontentlength/>`+
		`<a:getetag xmlns:a="urn:example:a&amp;b&quot;c"/>`+
		`<unknown xmlns=""/><xml:lang/></prop>`, path)
	wantYes := []string{clarkTag(davNS, "getcontentlength"), clarkTag(davNS, "getetag")}
	sort.Strings(wantYes)
	if got := tagSet(stats[yes]); !slices.Equal(got, wantYes) {
		t.Fatalf("200 propstat mismatch: got %v want %v", got, wantYes)
	}
	wantNo := []string{clarkTag(ns, "getetag"), "unknown", clarkTag(xmlNS, "lang")}
	sort.Strings(wantNo)
	if got := tagSet(stats[no]); !slices.Equal(got, wantNo) {
		t.Fatalf("404 propstat mismatch: got %v want %v", got, wantNo)
	}

	// 2. propname returns empty elements only.
	props := propstats("<propname/>", path)[yes]
	if len(props) == 0 {
		t.Fatalf("propname returned no properties")
	}
	for _, e := range props {
		if len(e.Children) != 0 || e.Text != "" {
			t.Fatalf("propname element %s had children or text: text=%q children=%d", e.tag(), e.Text, len(e.Children))
		}
	}

	// 3. allprop + include with current-user-privilege-set and unknown property.
	stats = propstats("<include><current-user-privilege-set/><unknown/></include><allprop/>", path)
	var privilege *xmlNode
	for _, e := range stats[yes] {
		if e.tag() == clarkTag(davNS, "current-user-privilege-set") {
			privilege = e
			break
		}
	}
	if privilege == nil {
		t.Fatalf("missing current-user-privilege-set in 200 propstat")
	}
	privElem := privilege.find(davNS, "privilege")
	if privElem == nil || privElem.find(davNS, "read") == nil {
		t.Fatalf("current-user-privilege-set missing DAV:privilege/DAV:read")
	}
	if got := tagSet(stats[no]); !slices.Equal(got, []string{clarkTag(davNS, "unknown")}) {
		t.Fatalf("include unknown mismatch: got %v", got)
	}

	// 4. Collection resourcetype and missing getcontentlength on "/".
	stats = propstats("<prop><resourcetype/><getcontentlength/></prop>", "/")
	if len(stats[yes]) == 0 || stats[yes][0].find(davNS, "collection") == nil {
		t.Fatalf("root resourcetype missing DAV:collection")
	}
	if got := tagSet(stats[no]); !slices.Equal(got, []string{clarkTag(davNS, "getcontentlength")}) {
		t.Fatalf("root 404 propstat mismatch: got %v", got)
	}

	// 5. Malformed PROPFIND bodies -> 400.
	for _, selectors := range []string{"<allprop/><propname/>", "<prop><a><b/></a></prop>", "<prop/>oops"} {
		expectStatus(t, propfind(selectors, path), 400)
	}

	// 6. Too many named properties -> 413.
	expectStatus(t, propfind("<prop>"+strings.Repeat("<resourcetype/>", 65)+"</prop>", path), 413)

	// 7. DOCTYPE rejected -> 400.
	expectStatus(t, call("PROPFIND", "/", map[string]string{"Depth": "0"},
		[]byte(`<!DOCTYPE propfind><propfind xmlns="DAV:"><allprop/></propfind>`)), 400)

	// 8. Depth: infinity -> 403 with DAV:propfind-finite-depth.
	infReply := expectStatus(t, call("PROPFIND", "/", map[string]string{"Depth": "infinity"}, nil), 403)
	infXML, err := parseXML(infReply.Body)
	if err != nil {
		t.Fatalf("parse 403 infinity XML: %v", err)
	}
	if infXML.find(davNS, "propfind-finite-depth") == nil {
		t.Fatalf("403 infinity response missing DAV:propfind-finite-depth: %q", truncateBytes(infReply.Body, 400))
	}

	// 9. Invalid URL paths -> 400.
	invalidPaths := []string{
		"/a%2Fb", "/%5C", "/%00", "/%2e", "/a/../b", "/a//b", "/trailing%",
		"/%C0%AF", "/%ED%A0%80", "/%F4%90%80%80", "/%FF", "/%EF%BF%BE",
	}
	for _, inv := range invalidPaths {
		if r := call("HEAD", inv, nil, nil); r.Status != 400 {
			t.Fatalf("expected 400 for invalid path %q, got %d", inv, r.Status)
		}
	}

	// 10-16. Validators, conditional requests, and ranges.
	head := expectStatus(t, call("HEAD", path, nil, nil), 200)
	if len(head.Body) != 0 {
		t.Fatalf("HEAD returned non-empty body")
	}
	tag := head.Header("ETag")
	size, err := strconv.ParseInt(head.Header("Content-Length"), 10, 64)
	if err != nil || size <= 0 {
		t.Fatalf("invalid HEAD Content-Length %q", head.Header("Content-Length"))
	}

	expectStatus(t, call("GET", path, map[string]string{
		"If-None-Match": `"other,tag", W/` + tag,
		"Range":         "bytes=0-0",
	}, nil), 304)
	expectStatus(t, call("HEAD", path, map[string]string{
		"If-Match": "W/" + tag,
	}, nil), 412)
	expectStatus(t, call("HEAD", path, map[string]string{
		"Range": "bytes=0-0",
	}, nil), 200)

	if head.HasHeader("Last-Modified") {
		lm := head.Header("Last-Modified")
		expectStatus(t, call("HEAD", path, map[string]string{
			"If-Modified-Since": lm,
		}, nil), 304)
		expectStatus(t, call("HEAD", path, map[string]string{
			"If-Modified-Since": lm,
			"If-None-Match":     `"other"`,
		}, nil), 200)
	}

	for _, rangeHeader := range []string{"bytes=0-0", "bytes=-1"} {
		r := expectStatus(t, call("GET", path, map[string]string{
			"If-Range": tag,
			"Range":    rangeHeader,
		}, nil), 206)
		if len(r.Body) != 1 {
			t.Fatalf("expected 1 byte for %s, got %d", rangeHeader, len(r.Body))
		}
		idx := int64(0)
		if rangeHeader == "bytes=-1" {
			idx = size - 1
		}
		wantCR := fmt.Sprintf("bytes %d-%d/%d", idx, idx, size)
		if got := r.Header("Content-Range"); got != wantCR {
			t.Fatalf("wrong Content-Range for %s: got %q want %q", rangeHeader, got, wantCR)
		}
	}

	badRanges := []string{
		fmt.Sprintf("bytes=%d-", size),
		"bytes=-0",
		"bytes=0-1,2-3",
		"bytes=18446744073709551616-",
	}
	wantUnsat := fmt.Sprintf("bytes */%d", size)
	for _, rangeHeader := range badRanges {
		r := expectStatus(t, call("GET", path, map[string]string{"Range": rangeHeader}, nil), 416)
		if got := r.Header("Content-Range"); got != wantUnsat {
			t.Fatalf("wrong 416 Content-Range for %s: got %q want %q", rangeHeader, got, wantUnsat)
		}
		if len(r.Body) != 0 {
			t.Fatalf("expected empty 416 body for %s, got %d bytes", rangeHeader, len(r.Body))
		}
	}
}
