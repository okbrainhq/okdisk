package dav

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

type propfindMode int

const (
	pfUnset propfindMode = iota
	pfAll
	pfNames
	pfNamed
)

type propfindQuery struct {
	mode    propfindMode
	wanted  uint32
	unknown []propKey
}

const (
	propDisplay uint32 = 1 << iota
	propResource
	propLength
	propType
	propModified
	propCreation
	propETag
	propSupportedLock
	propLockDiscovery
	propPrivileges
)

var livePropNames = []struct {
	bit  uint32
	name string
}{
	{propDisplay, "displayname"},
	{propResource, "resourcetype"},
	{propLength, "getcontentlength"},
	{propType, "getcontenttype"},
	{propModified, "getlastmodified"},
	{propCreation, "creationdate"},
	{propETag, "getetag"},
	{propSupportedLock, "supportedlock"},
	{propLockDiscovery, "lockdiscovery"},
	{propPrivileges, "current-user-privilege-set"},
}

func livePropBit(ns, local string) uint32 {
	if ns != davNS {
		return 0
	}
	for _, lp := range livePropNames {
		if lp.name == local {
			return lp.bit
		}
	}
	return 0
}

func parsePropfind(body []byte) (propfindQuery, int) {
	var q propfindQuery
	if len(body) == 0 {
		q.mode = pfAll
		return q, 0
	}
	if len(body) > xmlBodyCap {
		return q, 413
	}
	if !validateXMLInput(body) {
		return q, 400
	}
	dec := xml.NewDecoder(bytes.NewReader(body))
	dec.Strict = true
	dec.Entity = map[string]string{}

	level := 0
	sawRoot := false
	hasInclude := false
	collecting := false
	propCount := 0
	unknownSeen := make(map[propKey]bool)

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return q, 400
		}
		switch t := tok.(type) {
		case xml.Directive:
			if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(string(t))), "DOCTYPE") {
				return q, 400
			}
		case xml.StartElement:
			level++
			switch level {
			case 1:
				if sawRoot || t.Name.Space != davNS || t.Name.Local != "propfind" {
					return q, 400
				}
				sawRoot = true
			case 2:
				collecting = false
				if t.Name.Space != davNS {
					return q, 400
				}
				switch t.Name.Local {
				case "include":
					if hasInclude || (q.mode != pfAll && q.mode != pfUnset) {
						return q, 400
					}
					hasInclude = true
					collecting = true
				case "allprop":
					if q.mode != pfUnset {
						return q, 400
					}
					q.mode = pfAll
				case "prop":
					if q.mode != pfUnset || hasInclude {
						return q, 400
					}
					q.mode = pfNamed
					collecting = true
				case "propname":
					if q.mode != pfUnset || hasInclude {
						return q, 400
					}
					q.mode = pfNames
				default:
					return q, 400
				}
			case 3:
				if !collecting {
					return q, 400
				}
				if !isValidXMLNCName(t.Name.Local) || !isValidXMLNamespace(t.Name.Space) {
					return q, 400
				}
				propCount++
				if propCount > 64 || len(t.Name.Space)+len(t.Name.Local) > 1024 {
					return q, 413
				}
				if bit := livePropBit(t.Name.Space, t.Name.Local); bit != 0 {
					q.wanted |= bit
				} else {
					key := propKey{NS: t.Name.Space, Local: t.Name.Local}
					if !unknownSeen[key] {
						unknownSeen[key] = true
						q.unknown = append(q.unknown, key)
					}
				}
			default:
				return q, 400
			}
		case xml.EndElement:
			level--
		case xml.CharData:
			for _, b := range t {
				if b != ' ' && b != '\t' && b != '\r' && b != '\n' {
					return q, 400
				}
			}
		}
	}
	if q.mode == pfUnset {
		return q, 400
	}
	return q, 0
}

func writeLiveProp(b *strings.Builder, bit uint32, it *Item, tag, httpDate, isoDate string,
	writable, namesOnly bool, meta *MetaStore) {
	if bit == propLockDiscovery {
		b.WriteString(meta.LockDiscoveryXML(it.Path, namesOnly))
		return
	}
	if bit == propSupportedLock && writable {
		b.WriteString(meta.SupportedLockXML(namesOnly))
		return
	}
	var name string
	for _, lp := range livePropNames {
		if lp.bit == bit {
			name = lp.name
			break
		}
	}
	b.WriteString("<D:")
	b.WriteString(name)
	if namesOnly || bit == propSupportedLock || (bit == propResource && !it.Collection) {
		b.WriteString("/>")
		return
	}
	b.WriteByte('>')
	switch bit {
	case propDisplay:
		display := it.Name
		if display == "" || display == "/" {
			display = "OKDisk"
		}
		writeXMLEscaped(b, display, false)
	case propResource:
		b.WriteString("<D:collection/>")
	case propLength:
		b.WriteString(strconv.FormatUint(it.Size, 10))
	case propType:
		b.WriteString(contentTypeForName(it.Name))
	case propETag:
		b.WriteString(tag)
	case propModified:
		b.WriteString(httpDate)
	case propCreation:
		b.WriteString(isoDate)
	case propPrivileges:
		if writable {
			b.WriteString("<D:privilege><D:read/></D:privilege><D:privilege><D:write/></D:privilege>")
		} else {
			b.WriteString("<D:privilege><D:read/></D:privilege>")
		}
	}
	b.WriteString("</D:")
	b.WriteString(name)
	b.WriteByte('>')
}

func writePropfindResponse(b *strings.Builder, q *propfindQuery, it *Item, writable bool,
	meta *MetaStore) {
	b.WriteString("<D:response><D:href>")
	b.WriteString(meta.encodeHref(it.Path, it.Collection))
	b.WriteString("</D:href>")

	tag := itemETag(it)
	httpDate := ""
	isoDate := ""
	if it.HasMtime {
		httpDate = formatHTTPDate(it.MtimeSec)
		isoDate = formatISO8601Date(it.MtimeSec)
	}

	live := propDisplay | propResource | propSupportedLock | propLockDiscovery | propPrivileges
	if !it.Collection {
		live |= propLength | propType
	}
	if tag != "" {
		live |= propETag
	}
	if httpDate != "" {
		live |= propModified
	}
	if isoDate != "" {
		live |= propCreation
	}

	okBits := q.wanted & live
	missingBits := q.wanted &^ live
	namesOnly := q.mode == pfNames
	if namesOnly {
		okBits = live
	} else if q.mode == pfAll {
		// Per RFC 3744, privilege-set is omitted from allprop unless explicitly included.
		okBits |= live &^ propPrivileges
	}

	var okBuf strings.Builder
	for _, lp := range livePropNames {
		if okBits&lp.bit != 0 {
			writeLiveProp(&okBuf, lp.bit, it, tag, httpDate, isoDate, writable, namesOnly, meta)
		}
	}
	if q.mode == pfAll || namesOnly {
		meta.AppendAllDeadProps(&okBuf, it.Path, namesOnly)
	}

	var missingUnknown []propKey
	for _, key := range q.unknown {
		val, found := meta.GetDeadProp(it.Path, key.NS, key.Local, false)
		if !found {
			missingUnknown = append(missingUnknown, key)
		} else if q.mode != pfAll {
			okBuf.WriteString(val)
		}
	}

	if okBuf.Len() > 0 || (missingBits == 0 && len(missingUnknown) == 0) {
		b.WriteString("<D:propstat><D:prop>")
		b.WriteString(okBuf.String())
		b.WriteString("</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>")
	}
	if missingBits != 0 || len(missingUnknown) > 0 {
		b.WriteString("<D:propstat><D:prop>")
		for _, lp := range livePropNames {
			if missingBits&lp.bit != 0 {
				b.WriteString("<D:")
				b.WriteString(lp.name)
				b.WriteString("/>")
			}
		}
		for _, key := range missingUnknown {
			writePropNameEmpty(b, key.NS, key.Local)
		}
		b.WriteString("</D:prop><D:status>HTTP/1.1 404 Not Found</D:status></D:propstat>")
	}
	b.WriteString("</D:response>")
}

func (s *Server) handlePropfind(w http.ResponseWriter, r *http.Request, body []byte, path string, trailing bool, auth *reqAuth) {
	depth := strings.TrimSpace(r.Header.Get("Depth"))
	if depth == "" || strings.EqualFold(depth, "infinity") {
		writeXML(w, 403, `<D:error xmlns:D="DAV:"><D:propfind-finite-depth/></D:error>`)
		return
	}
	if depth != "0" && depth != "1" {
		writeStatus(w, 400)
		return
	}
	q, st := parsePropfind(body)
	if st != 0 {
		writeStatus(w, st)
		return
	}
	includeChildren := depth == "1"
	lst, err := s.lookup(path, includeChildren, auth)
	if err != nil {
		if auth.pool != nil {
			writePoolStatus(w, err)
		} else {
			writeStatus(w, httpStatusOf(err))
		}
		return
	}
	if path != "/" && !auth.allowReadDir(lst.Self.DirID) {
		writeStatus(w, 403)
		return
	}
	if trailing && !lst.Self.Collection {
		writeStatus(w, 404)
		return
	}
	if cond := evalHTTPConditions(r.Header, &lst.Self, false); cond != 0 {
		writeStatus(w, cond)
		return
	}

	selfWritable := auth.access == AccessRW
	if path != "/" {
		selfWritable = auth.allowWriteDir(lst.Self.DirID)
	}
	var doc strings.Builder
	doc.Grow(512 + len(lst.Children)*384)
	doc.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:">`)
	writePropfindResponse(&doc, &q, &lst.Self, selfWritable, s.meta)
	if includeChildren {
		for i := range lst.Children {
			ch := &lst.Children[i]
			if path == "/" && auth.pol.acl != nil {
				lvl := auth.pol.acl.Eval(auth.clientIP, ch.DirID)
				if lvl == AccessNone {
					continue
				}
				writePropfindResponse(&doc, &q, ch, lvl == AccessRW, s.meta)
			} else {
				writePropfindResponse(&doc, &q, ch, selfWritable, s.meta)
			}
		}
	}
	doc.WriteString("</D:multistatus>")
	writeXML(w, 207, doc.String())
}

func writeXML(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func writeStatus(w http.ResponseWriter, status int) {
	if status != 204 && status != 304 {
		w.Header().Set("Content-Length", "0")
	}
	w.WriteHeader(status)
}

func writeReject(w http.ResponseWriter, status int, writable bool) {
	w.Header().Set("Connection", "close")
	if status == 405 {
		if writable {
			w.Header().Set("Allow", allowRW)
		} else {
			w.Header().Set("Allow", allowRO)
		}
	}
	writeStatus(w, status)
}

func formatContentRange(start, length, total uint64) string {
	return fmt.Sprintf("bytes %d-%d/%d", start, start+length-1, total)
}
