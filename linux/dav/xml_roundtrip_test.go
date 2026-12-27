package dav

import (
	"encoding/xml"
	"io"
	"strings"
	"testing"
)

func TestDAVXMLRoundtripHardening(t *testing.T) {
	p := newPoolDAV(t, true, false)
	xmlHdr := map[string]string{"Content-Type": "application/xml"}

	// 1. Multiple root elements in PROPFIND rejected with 400.
	resp, _ := p.c.do("PROPFIND", "/docs/a.txt", map[string]string{"Depth": "0", "Content-Type": "application/xml"},
		`<D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind><extra/>`)
	if resp.StatusCode != 400 {
		t.Fatalf("PROPFIND multiple roots: %d, want 400", resp.StatusCode)
	}

	// 2. Invalid UTF-8 and forbidden XML 1.0 control chars / charrefs rejected with 400.
	for _, bad := range []string{
		"<?xml version=\"1.0\"?><D:propertyupdate xmlns:D=\"DAV:\"><D:set><D:prop><Z:a xmlns:Z=\"urn:x\">\xff\xfe</Z:a></D:prop></D:set></D:propertyupdate>",
		`<?xml version="1.0"?><D:propertyupdate xmlns:D="DAV:"><D:set><D:prop><Z:a xmlns:Z="urn:x">&#0;</Z:a></D:prop></D:set></D:propertyupdate>`,
		`<?xml version="1.0"?><D:propertyupdate xmlns:D="DAV:"><D:set><D:prop><Z:a xmlns:Z="urn:x">&#x0;</Z:a></D:prop></D:set></D:propertyupdate>`,
		`<?xml version="1.0"?><D:propertyupdate xmlns:D="DAV:"><D:set><D:prop><Z:a xmlns:Z="urn:x">&#1;</Z:a></D:prop></D:set></D:propertyupdate>`,
		`<?xml version="1.0"?><D:propertyupdate xmlns:D="DAV:"><D:set><D:prop><Z:a xmlns:Z="urn:x">&#x110000;</Z:a></D:prop></D:set></D:propertyupdate>`,
		"<?xml version=\"1.0\"?><D:propertyupdate xmlns:D=\"DAV:\"><D:set><D:prop><Z:a xmlns:Z=\"urn:x\">\x0b</Z:a></D:prop></D:set></D:propertyupdate>",
	} {
		resp, _ := p.c.do("PROPPATCH", "/docs/a.txt", xmlHdr, bad)
		if resp.StatusCode != 400 {
			t.Fatalf("bad XML %q: %d, want 400", bad, resp.StatusCode)
		}
	}

	// 3. Same-NS attribute normalizes to unprefixed; colliding cross-NS attributes get distinct
	// non-colliding prefixes; xml:lang preserves xml prefix; round-trips through Go encoding/xml.
	patch := `<?xml version="1.0"?><D:propertyupdate xmlns:D="DAV:" xmlns:Z="urn:z" xmlns:A="urn:a" xmlns:B="urn:b">` +
		`<D:set><D:prop>` +
		`<Z:color Z:tone="dark" A:k="1" B:k="2" xml:lang="en">red &amp; blue<A:child B:v="3">ok</A:child></Z:color>` +
		`<Z:zeta>2</Z:zeta><Z:alpha>1</Z:alpha>` +
		`</D:prop></D:set></D:propertyupdate>`
	resp, body := p.c.do("PROPPATCH", "/docs/a.txt", xmlHdr, patch)
	if resp.StatusCode != 207 || !strings.Contains(body, "200 OK") {
		t.Fatalf("PROPPATCH valid complex XML: %d %s", resp.StatusCode, body)
	}

	// PROPFIND response must be strictly parseable by encoding/xml and deterministic.
	resp1, pf1 := p.c.do("PROPFIND", "/docs/a.txt", map[string]string{"Depth": "0"}, "")
	resp2, pf2 := p.c.do("PROPFIND", "/docs/a.txt", map[string]string{"Depth": "0"}, "")
	if resp1.StatusCode != 207 || resp2.StatusCode != 207 {
		t.Fatalf("PROPFIND: %d %d", resp1.StatusCode, resp2.StatusCode)
	}
	if pf1 != pf2 {
		t.Fatalf("non-deterministic PROPFIND output:\n%s\nvs\n%s", pf1, pf2)
	}
	if !strings.Contains(pf1, `tone="dark"`) {
		t.Fatalf("expected same-NS attribute tone=\"dark\" in PROPFIND:\n%s", pf1)
	}
	if !strings.Contains(pf1, `xml:lang="en"`) {
		t.Fatalf("expected xml:lang=\"en\" in PROPFIND:\n%s", pf1)
	}
	if strings.Index(pf1, `<alpha xmlns="urn:z">`) >= strings.Index(pf1, `<zeta xmlns="urn:z">`) {
		t.Fatalf("expected deterministic sorted dead properties:\n%s", pf1)
	}
	// Strict XML parse of the entire PROPFIND response.
	dec := xml.NewDecoder(strings.NewReader(pf1))
	for {
		_, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("PROPFIND XML failed strict parse: %v\n%s", err, pf1)
		}
	}

	// 4. Lock owner with namespaces round-trips cleanly through LOCK + PROPFIND.
	lockBody := `<?xml version="1.0"?><D:lockinfo xmlns:D="DAV:" xmlns:A="urn:owner"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype><D:owner><A:user A:id="42" xml:lang="en">alice</A:user></D:owner></D:lockinfo>`
	resp, lbody := p.c.do("LOCK", "/docs/a.txt", xmlHdr, lockBody)
	if resp.StatusCode != 200 {
		t.Fatalf("LOCK with namespaced owner: %d %s", resp.StatusCode, lbody)
	}
	dec = xml.NewDecoder(strings.NewReader(lbody))
	for {
		_, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("LOCK response failed strict XML parse: %v\n%s", err, lbody)
		}
	}
	if tok := resp.Header.Get("Lock-Token"); tok != "" {
		_, _ = p.c.do("UNLOCK", "/docs/a.txt", map[string]string{"Lock-Token": tok}, "")
	}
}
