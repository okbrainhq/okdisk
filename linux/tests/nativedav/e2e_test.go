package nativedav

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"okdisk/tests/testutil"
)

var (
	namedPropBody = []byte(`<d:propfind xmlns:d="DAV:" xmlns:t="urn:okdisk:smoke"><d:prop>` +
		`<d:resourcetype/><d:displayname/><d:getetag/><d:getcontentlength/>` +
		`<t:unknown/></d:prop></d:propfind>`)
	propNameBody = []byte(`<d:propfind xmlns:d="DAV:"><d:propname/></d:propfind>`)
)

func fixtureFileETag() string {
	return `"` + testutil.SHA256Hex(fixturePayload) + `"`
}

func TestReadOnlyE2E(t *testing.T) {
	fixture := newDAVFixture(t, 48, davMediaMiB())
	t.Logf("fixture: two replicas, %d listing responses, %d media bytes, indexed range: %v",
		len(fixture.FolderListing), fixture.Size, fixture.CoreProbe)

	srv := startDAVServer(t, fixture.Root, fixture.State, davServerOpts{Label: "native"})

	t.Run("Metadata", func(t *testing.T) {
		conn := dialRaw(t, srv.Port, 30*time.Second)
		defer conn.Close()
		checkE2EMetadata(t, conn, fixture)
	})

	t.Run("Downloads", func(t *testing.T) {
		conn := dialRaw(t, srv.Port, 30*time.Second)
		defer conn.Close()
		checkE2EDownloads(t, conn, fixture)
	})

	t.Run("ReadOnly", func(t *testing.T) {
		checkE2EReadOnly(t, srv, fixture)
	})

	t.Run("KeepAlive", func(t *testing.T) {
		checkE2EKeepAlive(t, srv.Port)
	})

	t.Run("EmptyBodyOnWire", func(t *testing.T) {
		checkE2EEmptyBodyOnWire(t, srv.Port)
	})

	t.Run("ProtocolCases", func(t *testing.T) {
		runProtocolCases(t, srv.Port, escapedURL)
	})
}

func checkE2EMetadata(t *testing.T, conn *rawConn, fixture *davFixture) {
	t.Helper()
	fileETag := fixtureFileETag()

	options := expectStatus(t, conn.do("OPTIONS", dirURL, nil, nil, 4*mib), 200, 204)
	methods := headerTokens(options.Header("Allow"))
	for _, want := range []string{"OPTIONS", "GET", "HEAD", "PROPFIND"} {
		if !methods[want] {
			t.Fatalf("OPTIONS Allow missing %q: %v", want, methods)
		}
	}
	for _, forbidden := range []string{"PUT", "DELETE", "LOCK", "MKCOL", "MOVE", "COPY", "PROPPATCH"} {
		if methods[forbidden] {
			t.Fatalf("read-only OPTIONS Allow unexpectedly advertises %q: %v", forbidden, methods)
		}
	}
	if !headerHasToken(options.Header("DAV"), "1") {
		t.Fatalf("missing DAV class 1: %q", options.Header("DAV"))
	}

	checkListing(t, conn.propfind("/", "1", nil), map[string]bool{
		"/":                  true,
		mustUnquote(dirURL):  true,
	})
	checkListing(t, conn.propfind(dirURL, "1", nil), map[string]bool{
		mustUnquote(dirURL):    true,
		mustUnquote(folderURL): true,
	})
	checkListing(t, conn.propfind(folderURL, "0", nil), map[string]bool{
		mustUnquote(folderURL): true,
	})
	resources := checkListing(t, conn.propfind(folderURL, "1", nil), fixture.FolderListing)
	if got := resources[mustUnquote(mediaURL)][clarkTag(davNS, "getcontentlength")].Node.Text; got != strconv.FormatInt(fixture.Size, 10) {
		t.Fatalf("wrong file size in folder listing: got %q want %d", got, fixture.Size)
	}
	checkListing(t, conn.propfind(nestedURL, "1", nil), map[string]bool{
		mustUnquote(nestedURL): true,
		mustUnquote(targetURL(false, fixtureDir, fixtureFolder, fixtureNested, "grandchild.txt")): false,
	})
	// Depth 1 on a file.
	checkListing(t, conn.propfind(escapedURL, "1", nil), map[string]bool{
		mustUnquote(escapedURL): false,
	})
	expectStatus(t, conn.propfind(targetURL(false, fixtureDir, fixtureFolder, "does-not-exist"), "0", nil), 404)
	expectStatus(t, conn.propfind(folderURL, "infinity", nil), 400, 403)
	expectStatus(t, conn.propfind(folderURL, "2", nil), 400)

	ms := parseMultistatus(t, conn.propfind(escapedURL, "0", namedPropBody))
	escapedKey := mustUnquote(escapedURL)
	if len(ms) != 1 || ms[escapedKey] == nil {
		t.Fatalf("named PROPFIND returned wrong resources: %v", ms)
	}
	props := ms[escapedKey]
	wanted := map[string]string{
		clarkTag(davNS, "resourcetype"):     "",
		clarkTag(davNS, "displayname"):      fixtureEscaped,
		clarkTag(davNS, "getetag"):          fileETag,
		clarkTag(davNS, "getcontentlength"): strconv.Itoa(len(fixturePayload)),
	}
	unknownTag := clarkTag(smokeNS, "unknown")
	if len(props) != len(wanted)+1 {
		t.Fatalf("unexpected named properties count: got %d (%v)", len(props), props)
	}
	for name, value := range wanted {
		pr, ok := props[name]
		if !ok || pr.Status != 200 || pr.Node == nil || pr.Node.Text != value || len(pr.Node.Children) != 0 {
			t.Fatalf("named property mismatch for %s: got %+v want status=200 text=%q", name, pr, value)
		}
	}
	if pr, ok := props[unknownTag]; !ok || pr.Status != 404 {
		t.Fatalf("unknown property not in a 404 propstat: %+v", pr)
	}

	propnamesMS := parseMultistatus(t, conn.propfind(escapedURL, "0", propNameBody))
	propnames := propnamesMS[escapedKey]
	for name := range wanted {
		if _, ok := propnames[name]; !ok {
			t.Fatalf("propname missing %s", name)
		}
	}
	for name, pr := range propnames {
		if pr.Status != 200 || pr.Node == nil || pr.Node.Text != "" || len(pr.Node.Children) != 0 {
			t.Fatalf("propname did not return names only for %s: %+v", name, pr)
		}
	}
}

func checkE2EDownloads(t *testing.T, conn *rawConn, fixture *davFixture) {
	t.Helper()
	fileETag := fixtureFileETag()

	head := expectStatus(t, conn.do("HEAD", escapedURL, nil, nil, 4*mib), 200)
	if len(head.Body) != 0 ||
		head.Header("Content-Length") != strconv.Itoa(len(fixturePayload)) ||
		head.Header("ETag") != fileETag ||
		head.Header("Accept-Ranges") != "bytes" ||
		head.Header("Last-Modified") != httpDate(fixtureMTime) {
		t.Fatalf("wrong HEAD metadata: status=%d len=%d hdrs=%v", head.Status, len(head.Body), head.Headers)
	}

	match := expectStatus(t, conn.do("GET", escapedURL, nil, map[string]string{"If-None-Match": fileETag}, 4*mib), 304)
	if len(match.Body) != 0 {
		t.Fatalf("304 advertised a body: %d bytes", len(match.Body))
	}
	expectStatus(t, conn.do("GET", escapedURL, nil, map[string]string{"If-Modified-Since": httpDate(fixtureMTime + 1)}, 4*mib), 304)
	changed := expectStatus(t, conn.do("GET", escapedURL, nil, map[string]string{"If-None-Match": `"different"`}, 4*mib), 200)
	if !bytes.Equal(changed.Body, fixturePayload) || changed.Header("ETag") != fileETag {
		t.Fatalf("wrong conditional GET body or ETag: len=%d etag=%q", len(changed.Body), changed.Header("ETag"))
	}

	mediaETag := `"` + fixture.SHA + `"`
	whole := expectStatus(t, conn.do("GET", mediaURL, nil, nil, fixture.Size), 200)
	if int64(len(whole.Body)) != fixture.Size ||
		whole.Header("ETag") != mediaETag ||
		testutil.SHA256Hex(whole.Body) != fixture.SHA {
		t.Fatalf("wrong full-media GET: len=%d etag=%q", len(whole.Body), whole.Header("ETag"))
	}

	ranges := []struct {
		first  int64
		last   int64
		header string
	}{
		{crossStart, crossEnd, fmt.Sprintf("bytes=%d-%d", crossStart, crossEnd)},
		{fixture.Size - 997, fixture.Size - 1, "bytes=-997"},
		{fixture.Size - 4097, fixture.Size - 1, fmt.Sprintf("bytes=%d-", fixture.Size-4097)},
	}
	for _, rc := range ranges {
		reply := conn.do("GET", mediaURL, nil, map[string]string{"Range": rc.header}, 4*mib)
		verifyRange(t, reply, fixture, rc.first, rc.last, nil)
		if got := reply.Header("ETag"); got != mediaETag {
			t.Fatalf("wrong ranged ETag: got %q want %q", got, mediaETag)
		}
	}

	reply := expectStatus(t, conn.do("GET", mediaURL, nil, map[string]string{
		"Range": fmt.Sprintf("bytes=%d-", fixture.Size),
	}, 4*mib), 416)
	wantCR := fmt.Sprintf("bytes */%d", fixture.Size)
	if got := reply.Header("Content-Range"); got != wantCR {
		t.Fatalf("wrong 416 Content-Range: got %q want %q", got, wantCR)
	}
}

func checkE2EReadOnly(t *testing.T, srv *davServer, fixture *davFixture) {
	t.Helper()
	missing := targetURL(false, fixtureDir, fixtureFolder, "denied")
	depth1Before := fixture.core("browse", fixture.DirID, fixtureFolder)

	cases := []struct {
		method  string
		path    string
		body    []byte
		headers map[string]string
	}{
		{"PUT", escapedURL, []byte("must not overwrite"), nil},
		{"PUT", missing, []byte("must not create"), nil},
		{"MKCOL", missing, nil, nil},
		{"DELETE", escapedURL, nil, nil},
		{"MOVE", escapedURL, nil, map[string]string{"Destination": srv.URL(missing)}},
		{"COPY", escapedURL, nil, map[string]string{"Destination": srv.URL(missing)}},
		{"PROPPATCH", escapedURL,
			[]byte(`<d:propertyupdate xmlns:d="DAV:" xmlns:t="urn:okdisk:smoke"><d:set><d:prop>` +
				`<t:note>no</t:note></d:prop></d:set></d:propertyupdate>`),
			map[string]string{"Content-Type": "application/xml"}},
	}
	for _, tc := range cases {
		conn := dialRaw(t, srv.Port, 15*time.Second)
		reply := conn.do(tc.method, tc.path, tc.body, tc.headers, 4*mib)
		conn.Close()
		expectStatus(t, reply, 403, 405)
	}

	conn := dialRaw(t, srv.Port, 15*time.Second)
	defer conn.Close()
	got := expectStatus(t, conn.do("GET", escapedURL, nil, nil, 4*mib), 200)
	if !bytes.Equal(got.Body, fixturePayload) {
		t.Fatalf("refusals changed content")
	}
	expectStatus(t, conn.do("GET", missing, nil, nil, 4*mib), 404)
	checkListing(t, conn.propfind(folderURL, "1", nil), fixture.FolderListing)

	depth1After := fixture.core("browse", fixture.DirID, fixtureFolder)
	if !reflect.DeepEqual(depth1After, depth1Before) {
		t.Fatalf("refusal changed the core listing: before=%v after=%v", depth1Before, depth1After)
	}
}

func checkE2EKeepAlive(t *testing.T, port int) {
	t.Helper()
	fileETag := fixtureFileETag()
	// rawConn pins a single TCP socket and never reconnects transparently.
	conn := dialRaw(t, port, 15*time.Second)
	defer conn.Close()

	steps := []struct {
		method  string
		status  int
		body    []byte
		headers map[string]string
	}{
		{"PROPFIND", 207, []byte(allPropBody), map[string]string{"Depth": "0", "Content-Type": "application/xml"}},
		{"HEAD", 200, nil, nil},
		{"GET", 304, nil, map[string]string{"If-None-Match": fileETag}},
		{"GET", 200, nil, nil},
	}
	for _, step := range steps {
		reply := expectStatus(t, conn.do(step.method, escapedURL, step.body, step.headers, 4*mib), step.status)
		if reply.WillClose {
			t.Fatalf("closed socket after %s %d", step.method, step.status)
		}
		if step.status == 207 {
			checkListing(t, reply, map[string]bool{mustUnquote(escapedURL): false})
		} else {
			var want []byte
			if step.status == 200 && step.method == "GET" {
				want = fixturePayload
			}
			if !bytes.Equal(reply.Body, want) {
				t.Fatalf("wrong body on reused socket after %s %d: got %d bytes want %d",
					step.method, step.status, len(reply.Body), len(want))
			}
		}
	}
}

func checkE2EEmptyBodyOnWire(t *testing.T, port int) {
	t.Helper()
	fileETag := fixtureFileETag()
	authority := net.JoinHostPort(davHost, strconv.Itoa(port))

	cases := []struct {
		method    string
		status    string
		validator string
	}{
		{"HEAD", "200", ""},
		{"GET", "304", fmt.Sprintf("If-None-Match: %s\r\n", fileETag)},
	}
	for _, tc := range cases {
		msg := fmt.Sprintf("%s %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n%s\r\n",
			tc.method, escapedURL, authority, tc.validator)
		c, err := net.DialTimeout("tcp4", authority, 10*time.Second)
		if err != nil {
			t.Fatalf("dial %s: %v", authority, err)
		}
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := c.Write([]byte(msg)); err != nil {
			_ = c.Close()
			t.Fatalf("write %s: %v", tc.method, err)
		}
		var raw bytes.Buffer
		buf := make([]byte, 4096)
		for {
			n, err := c.Read(buf)
			if n > 0 {
				raw.Write(buf[:n])
				if raw.Len() > 8192 {
					_ = c.Close()
					t.Fatalf("unexpected wire bytes after %s: %d bytes", tc.method, raw.Len())
				}
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				_ = c.Close()
				t.Fatalf("read %s: %v", tc.method, err)
			}
		}
		_ = c.Close()

		data := raw.Bytes()
		hdrs, body, found := bytes.Cut(data, []byte("\r\n\r\n"))
		if !found {
			t.Fatalf("expected %s %s with header terminator, got %q", tc.method, tc.status, truncateBytes(data, 400))
		}
		firstLine, _, _ := strings.Cut(string(hdrs), "\r\n")
		fields := strings.Fields(firstLine)
		if len(fields) < 2 || fields[1] != tc.status || len(body) != 0 {
			t.Fatalf("expected %s %s with zero wire body bytes, got %q", tc.method, tc.status, truncateBytes(data, 400))
		}
	}
}
