package dav

import (
	"bytes"
	"crypto/rand"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	davNS      = "DAV:"
	xmlNS      = "http://www.w3.org/XML/1998/namespace"
	xmlnsNS    = "http://www.w3.org/2000/xmlns/"
	winNS      = "urn:schemas-microsoft-com:"
	xmlBodyCap = 64 * 1024
	maxLocks   = 4096
	maxProps   = 16384
	lockDefSec = 600
	lockMaxSec = 3600
)

type propKey struct {
	NS    string
	Local string
}

type davLock struct {
	Path       string
	OwnerXML   string // serialized <D:owner>...</D:owner> or empty
	Token      string // opaquelocktoken:<uuid>
	ExpiresAt  time.Time
	Shared     bool
	Infinite   bool
	Collection bool
}

func (l *davLock) covers(path string) bool {
	if l.Infinite && l.Collection {
		return pathWithin(path, l.Path)
	}
	return l.Path == path
}

// MetaStore holds process-local RFC 4918 locks and dead properties.
// Thread-safe via sync.RWMutex; maps replace O(N) linked lists from the old C server.
type MetaStore struct {
	mu          sync.RWMutex
	mountPrefix string
	locks       map[string]*davLock           // token -> lock
	props       map[string]map[propKey]string // path -> (ns,local) -> serialized XML element
	propCount   int
}

func newMetaStore() *MetaStore {
	return &MetaStore{
		locks: make(map[string]*davLock),
		props: make(map[string]map[propKey]string),
	}
}

func (m *MetaStore) SetMountPrefix(prefix string) {
	m.mu.Lock()
	m.mountPrefix = prefix
	m.mu.Unlock()
}

func (m *MetaStore) getMountPrefix() string {
	m.mu.RLock()
	p := m.mountPrefix
	m.mu.RUnlock()
	return p
}

func (m *MetaStore) encodeHref(path string, collection bool) string {
	return encodeDAVHrefMount(m.getMountPrefix(), path, collection)
}

func (m *MetaStore) decodeURI(host, uri string) (string, bool, int) {
	return decodeDAVURIMount(m.getMountPrefix(), host, uri)
}

func (m *MetaStore) pruneLocked(now time.Time) {
	for tok, l := range m.locks {
		if !l.ExpiresAt.After(now) {
			delete(m.locks, tok)
		}
	}
}

func generateLockToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("opaquelocktoken:%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// ---------------- XML escaping & helpers ----------------

func writeXMLEscaped(b *strings.Builder, s string, attr bool) {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '"':
			if attr {
				b.WriteString("&quot;")
			} else {
				b.WriteByte('"')
			}
		case '\r':
			b.WriteString("&#13;")
		case '\n':
			if attr {
				b.WriteString("&#10;")
			} else {
				b.WriteByte('\n')
			}
		case '\t':
			if attr {
				b.WriteString("&#9;")
			} else {
				b.WriteByte('\t')
			}
		default:
			b.WriteByte(s[i])
		}
	}
}

func writePropNameEmpty(b *strings.Builder, ns, local string) {
	b.WriteByte('<')
	switch ns {
	case "":
		b.WriteString(local)
		b.WriteString(` xmlns=""`)
	case davNS:
		b.WriteString("D:")
		b.WriteString(local)
	case xmlNS:
		b.WriteString("xml:")
		b.WriteString(local)
	default:
		b.WriteString(local)
		b.WriteString(` xmlns="`)
		writeXMLEscaped(b, ns, true)
		b.WriteByte('"')
	}
	b.WriteString("/>")
}

func (m *MetaStore) writeActiveLockXML(b *strings.Builder, l *davLock, now time.Time) {
	b.WriteString("<D:activelock><D:locktype><D:write/></D:locktype><D:lockscope>")
	if l.Shared {
		b.WriteString("<D:shared/>")
	} else {
		b.WriteString("<D:exclusive/>")
	}
	b.WriteString("</D:lockscope><D:depth>")
	if l.Infinite {
		b.WriteString("infinity")
	} else {
		b.WriteString("0")
	}
	b.WriteString("</D:depth>")
	if l.OwnerXML != "" {
		b.WriteString(l.OwnerXML)
	}
	rem := int(l.ExpiresAt.Sub(now).Seconds())
	if l.ExpiresAt.Sub(now) > time.Duration(rem)*time.Second {
		rem++
	}
	if rem < 0 {
		rem = 0
	}
	fmt.Fprintf(b, "<D:timeout>Second-%d</D:timeout>", rem)
	b.WriteString("<D:locktoken><D:href>")
	b.WriteString(l.Token)
	b.WriteString("</D:href></D:locktoken><D:lockroot><D:href>")
	b.WriteString(encodeDAVHrefMount(m.mountPrefix, l.Path, l.Collection))
	b.WriteString("</D:href></D:lockroot></D:activelock>")
}

func (m *MetaStore) SupportedLockXML(namesOnly bool) string {
	if namesOnly {
		return "<D:supportedlock/>"
	}
	return `<D:supportedlock>` +
		`<D:lockentry><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockentry>` +
		`<D:lockentry><D:lockscope><D:shared/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockentry>` +
		`</D:supportedlock>`
}

func (m *MetaStore) LockDiscoveryXML(path string, namesOnly bool) string {
	if namesOnly {
		return "<D:lockdiscovery/>"
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	now := time.Now()
	var active []*davLock
	for _, l := range m.locks {
		if l.ExpiresAt.After(now) && l.covers(path) {
			active = append(active, l)
		}
	}
	sort.Slice(active, func(i, j int) bool { return active[i].Token < active[j].Token })
	var b strings.Builder
	b.WriteString("<D:lockdiscovery>")
	for _, l := range active {
		m.writeActiveLockXML(&b, l, now)
	}
	b.WriteString("</D:lockdiscovery>")
	return b.String()
}

func (m *MetaStore) GetDeadProp(path, ns, local string, namesOnly bool) (string, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	pm := m.props[path]
	if pm == nil {
		return "", false
	}
	val, ok := pm[propKey{NS: ns, Local: local}]
	if !ok {
		return "", false
	}
	if namesOnly {
		var b strings.Builder
		writePropNameEmpty(&b, ns, local)
		return b.String(), true
	}
	return val, true
}

func (m *MetaStore) AppendAllDeadProps(b *strings.Builder, path string, namesOnly bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	pm := m.props[path]
	if len(pm) == 0 {
		return
	}
	keys := make([]propKey, 0, len(pm))
	for k := range pm {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].NS != keys[j].NS {
			return keys[i].NS < keys[j].NS
		}
		return keys[i].Local < keys[j].Local
	})
	for _, k := range keys {
		if namesOnly {
			writePropNameEmpty(b, k.NS, k.Local)
		} else {
			b.WriteString(pm[k])
		}
	}
}

// ---------------- RFC 4918 If header & lock enforcement ----------------

type ifToken struct {
	URI     string
	Negated bool
}

type ifSubmission struct {
	tokens []ifToken
}

func (s *ifSubmission) hasToken(tok string) bool {
	for _, t := range s.tokens {
		if t.URI == tok {
			return true
		}
	}
	return false
}

func isValidTokenURI(s string) bool {
	if len(s) < 2 {
		return false
	}
	c0 := s[0]
	if !((c0 >= 'a' && c0 <= 'z') || (c0 >= 'A' && c0 <= 'Z')) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if c == ':' {
			return true
		}
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.') {
			return false
		}
	}
	return false
}

// itemLookup resolves a DAV path. *Core does it for plain directories; the server passes a
// pool-aware one, which answers for shared directories too.
type itemLookup interface {
	Lookup(path string, includeChildren bool) (*Listing, error)
}

// evalIfHeader evaluates the RFC 4918 §10.4 If header and collects submitted lock tokens.
func (m *MetaStore) evalIfHeader(r *http.Request, core itemLookup, reqPath string, allowDir func(string) bool) (ifSubmission, int) {
	var sub ifSubmission
	raw, ok := headerJoined(r.Header, "If")
	if !ok {
		return sub, 0
	}
	if len(raw) > 16384 {
		return sub, 400
	}
	p := strings.TrimLeft(raw, " \t")
	if p == "" {
		return sub, 400
	}
	tagged := p[0] == '<'
	anyListTrue := false
	lookupErr := 0
	groups := 0
	terms := 0

	m.mu.Lock()
	m.pruneLocked(time.Now())
	m.mu.Unlock()

	for {
		resource := reqPath
		if tagged {
			groups++
			if groups > 32 || len(p) == 0 || p[0] != '<' {
				return sub, 400
			}
			end := strings.IndexByte(p[1:], '>')
			if end <= 0 {
				return sub, 400
			}
			rawTag := p[1 : 1+end]
			p = strings.TrimLeft(p[end+2:], " \t")
			decoded, _, st := m.decodeURI(r.Host, rawTag)
			if st != 0 {
				return sub, 400
			}
			resource = decoded
		}
		if len(p) == 0 || p[0] != '(' {
			return sub, 400
		}

		queried := false
		exists := false
		sha := ""

		for len(p) > 0 && p[0] == '(' {
			p = strings.TrimLeft(p[1:], " \t")
			listTrue := true
			termInList := false
			for len(p) > 0 && p[0] != ')' {
				terms++
				if terms > 128 {
					return sub, 400
				}
				termInList = true
				negated := false
				if strings.HasPrefix(p, "Not") && len(p) > 3 &&
					(p[3] == ' ' || p[3] == '\t' || p[3] == '<' || p[3] == '[') {
					negated = true
					p = strings.TrimLeft(p[3:], " \t")
				}
				if len(p) == 0 {
					return sub, 400
				}
				var match bool
				switch p[0] {
				case '<':
					end := strings.IndexByte(p[1:], '>')
					if end <= 0 {
						return sub, 400
					}
					tokURI := p[1 : 1+end]
					if !isValidTokenURI(tokURI) {
						return sub, 400
					}
					for i := 0; i < len(tokURI); i++ {
						c := tokURI[i]
						if c <= 0x20 || c >= 0x7f || c == '<' || c == '"' || c == '\\' {
							return sub, 400
						}
					}
					sub.tokens = append(sub.tokens, ifToken{URI: tokURI, Negated: negated})
					p = strings.TrimLeft(p[end+2:], " \t")

					m.mu.RLock()
					l, hasLock := m.locks[tokURI]
					lockCovers := hasLock && l.covers(resource)
					m.mu.RUnlock()

					if !queried && lockCovers {
						queried = true
						lst, err := core.Lookup(resource, false)
						if err != nil {
							if st := httpStatusOf(err); st != 404 {
								lookupErr = st
							}
						} else if allowDir != nil && lst.Self.DirID != "" && !allowDir(lst.Self.DirID) {
							return sub, 403
						} else {
							exists = true
							sha = lst.Self.SHA256
						}
					}
					if exists && lockCovers {
						match = true
					}
				case '[':
					p = p[1:]
					if strings.HasPrefix(p, "W/") {
						p = p[2:]
					}
					if len(p) == 0 || p[0] != '"' {
						return sub, 400
					}
					end := strings.IndexByte(p[1:], '"')
					if end < 0 || len(p) < end+3 || p[end+2] != ']' {
						return sub, 400
					}
					etagVal := p[1 : 1+end]
					p = strings.TrimLeft(p[end+3:], " \t")

					if !queried {
						queried = true
						if allowDir != nil && resource != "/" {
							top, _ := splitDAVPath(resource)
							if top != "" {
								if tlst, terr := core.Lookup("/"+top, false); terr == nil && tlst.Self.DirID != "" && !allowDir(tlst.Self.DirID) {
									return sub, 403
								}
							}
						}
						lst, err := core.Lookup(resource, false)
						if err != nil {
							if st := httpStatusOf(err); st != 404 {
								lookupErr = st
							}
						} else if allowDir != nil && lst.Self.DirID != "" && !allowDir(lst.Self.DirID) {
							return sub, 403
						} else {
							exists = true
							sha = lst.Self.SHA256
						}
					}
					if exists && sha != "" && etagVal == sha {
						match = true
					}
				default:
					return sub, 400
				}
				if match == negated {
					listTrue = false
				}
			}
			if !termInList || len(p) == 0 || p[0] != ')' {
				return sub, 400
			}
			if listTrue {
				anyListTrue = true
			}
			p = strings.TrimLeft(p[1:], " \t")
		}
		if !tagged || p == "" {
			break
		}
	}
	if p != "" {
		return sub, 400
	}
	if lookupErr != 0 {
		return sub, lookupErr
	}
	if !anyListTrue {
		return sub, 412
	}
	return sub, 0
}

// CheckLocks evaluates the If header (if present) and verifies lock ownership for writes.
func (m *MetaStore) CheckLocks(r *http.Request, core itemLookup, path, dst string, allowDir func(string) bool) int {
	sub, st := m.evalIfHeader(r, core, path, allowDir)
	if st != 0 {
		return st
	}
	switch r.Method {
	case "OPTIONS", "PROPFIND", "HEAD", "GET", "UNLOCK":
		return 0
	case "LOCK":
		// Refreshing an existing lock requires submitting its token; creating a new lock
		// checks lock conflict inside HandleLock.
		return 0
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked(time.Now())

	checkTarget := func(target string, checkSubtree bool) bool {
		parent, hasParent := parentDAVPath(target)
		for _, l := range m.locks {
			affects := l.covers(target)
			if !affects && hasParent && l.Path == parent {
				// Creating/deleting/moving a direct child of a locked collection requires the parent's lock.
				if r.Method == "PUT" || r.Method == "MKCOL" || r.Method == "DELETE" || r.Method == "MOVE" || r.Method == "COPY" {
					affects = true
				}
			}
			if !affects && checkSubtree && pathWithin(l.Path, target) {
				affects = true
			}
			if affects && !sub.hasToken(l.Token) {
				return false
			}
		}
		return true
	}

	if r.Method == "COPY" {
		if dst != "" && !checkTarget(dst, true) {
			return 423
		}
		return 0
	}
	checkSub := r.Method == "DELETE" || r.Method == "MOVE"
	if !checkTarget(path, checkSub) {
		return 423
	}
	if dst != "" && !checkTarget(dst, true) {
		return 423
	}
	return 0
}

// AfterMutation keeps dead properties and locks coherent after DELETE, MOVE, or COPY.
func (m *MetaStore) AfterMutation(method, src, dst string, copyDepthZero bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch method {
	case "DELETE":
		for p, pm := range m.props {
			if pathWithin(p, src) {
				m.propCount -= len(pm)
				delete(m.props, p)
			}
		}
		for tok, l := range m.locks {
			if pathWithin(l.Path, src) {
				delete(m.locks, tok)
			}
		}
	case "MOVE":
		// Remove existing destination metadata and relocate source metadata.
		for p, pm := range m.props {
			if pathWithin(p, dst) {
				m.propCount -= len(pm)
				delete(m.props, p)
			}
		}
		moved := make(map[string]map[propKey]string)
		for p, pm := range m.props {
			if pathWithin(p, src) {
				newP := dst + p[len(src):]
				moved[newP] = pm
				delete(m.props, p)
			}
		}
		for p, pm := range moved {
			m.props[p] = pm
		}
		// RFC 4918: MOVE removes locks rooted under src (locks on destination stay if destination existed).
		for tok, l := range m.locks {
			if pathWithin(l.Path, src) {
				delete(m.locks, tok)
			}
		}
	case "COPY":
		for p, pm := range m.props {
			if pathWithin(p, dst) {
				m.propCount -= len(pm)
				delete(m.props, p)
			}
		}
		copied := make(map[string]map[propKey]string)
		for p, pm := range m.props {
			if (copyDepthZero && p == src) || (!copyDepthZero && pathWithin(p, src)) {
				newP := dst + p[len(src):]
				cp := make(map[propKey]string, len(pm))
				for k, v := range pm {
					if m.propCount >= maxProps {
						break
					}
					cp[k] = v
					m.propCount++
				}
				if len(cp) > 0 {
					copied[newP] = cp
				}
			}
		}
		for p, pm := range copied {
			m.props[p] = pm
		}
	}
}

// ---------------- XML validation, Tree helper & round-trip safety ----------------

func isXML10Rune(r rune) bool {
	return r == 0x9 || r == 0xA || r == 0xD ||
		(r >= 0x20 && r <= 0xD7FF) ||
		(r >= 0xE000 && r <= 0xFFFD) ||
		(r >= 0x10000 && r <= 0x10FFFF)
}

func isXMLNameStartChar(r rune) bool {
	return (r >= 'A' && r <= 'Z') || r == '_' || (r >= 'a' && r <= 'z') ||
		(r >= 0xC0 && r <= 0xD6) || (r >= 0xD8 && r <= 0xF6) || (r >= 0xF8 && r <= 0x2FF) ||
		(r >= 0x370 && r <= 0x37D) || (r >= 0x37F && r <= 0x1FFF) ||
		(r >= 0x200C && r <= 0x200D) || (r >= 0x2070 && r <= 0x218F) ||
		(r >= 0x2C00 && r <= 0x2FEF) || (r >= 0x3001 && r <= 0xD7FF) ||
		(r >= 0xF900 && r <= 0xFDCF) || (r >= 0xFDF0 && r <= 0xFFFD) ||
		(r >= 0x10000 && r <= 0xEFFFF)
}

func isXMLNameChar(r rune) bool {
	return isXMLNameStartChar(r) || r == '-' || r == '.' || (r >= '0' && r <= '9') ||
		r == 0xB7 || (r >= 0x0300 && r <= 0x036F) || (r >= 0x203F && r <= 0x2040)
}

func isValidXMLNCName(s string) bool {
	if s == "" || s == "xmlns" || !utf8.ValidString(s) {
		return false
	}
	for i, r := range s {
		if i == 0 {
			if !isXMLNameStartChar(r) {
				return false
			}
		} else if !isXMLNameChar(r) {
			return false
		}
	}
	return true
}

func isValidXMLText(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if !isXML10Rune(r) {
			return false
		}
	}
	return true
}

func isValidXMLNamespace(ns string) bool {
	return ns != xmlnsNS && isValidXMLText(ns)
}

// validateXMLInput rejects invalid UTF-8, NUL/control bytes, and illegal XML 1.0 numeric
// character references that Go's encoding/xml would otherwise silently replace with U+FFFD.
func validateXMLInput(data []byte) bool {
	if !utf8.Valid(data) {
		return false
	}
	for i := 0; i < len(data); {
		r, sz := utf8.DecodeRune(data[i:])
		if !isXML10Rune(r) {
			return false
		}
		i += sz
	}
	for i := 0; i+3 < len(data); i++ {
		if data[i] != '&' || data[i+1] != '#' {
			continue
		}
		j := i + 2
		hex := false
		if j < len(data) && (data[j] == 'x' || data[j] == 'X') {
			hex = true
			j++
		}
		start := j
		var val uint64
		for j < len(data) && data[j] != ';' {
			c := data[j]
			var d uint64
			if hex {
				hv := hexVal(c)
				if hv < 0 {
					return false
				}
				d = uint64(hv)
				val = val*16 + d
			} else {
				if c < '0' || c > '9' {
					return false
				}
				d = uint64(c - '0')
				val = val*10 + d
			}
			if val > 0x10FFFF {
				return false
			}
			j++
		}
		if j == start || j >= len(data) || data[j] != ';' || !isXML10Rune(rune(val)) {
			return false
		}
		i = j
	}
	return true
}

func validateXMLAttrs(attrs []xml.Attr) bool {
	for _, a := range attrs {
		if !isValidXMLText(a.Value) {
			return false
		}
		if a.Name.Space == "" && a.Name.Local == "xmlns" {
			if a.Value == xmlNS || a.Value == xmlnsNS {
				return false
			}
			continue
		}
		if a.Name.Space == "xmlns" {
			if !isValidXMLNCName(a.Name.Local) || a.Value == xmlnsNS {
				return false
			}
			if a.Name.Local == "xml" && a.Value != xmlNS {
				return false
			}
			if a.Name.Local != "xml" && a.Value == xmlNS {
				return false
			}
			continue
		}
		if !isValidXMLNCName(a.Name.Local) || !isValidXMLNamespace(a.Name.Space) {
			return false
		}
	}
	return true
}

type xmlElem struct {
	Name     xml.Name
	Attrs    []xml.Attr
	Children []*xmlElem
	Text     string // non-empty for text nodes (Name.Local == "")
}

func parseXMLTree(data []byte) (*xmlElem, int) {
	if len(data) == 0 {
		return nil, 400
	}
	if len(data) > xmlBodyCap {
		return nil, 413
	}
	if !validateXMLInput(data) {
		return nil, 400
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = true
	dec.Entity = map[string]string{} // disable external entities

	var stack []*xmlElem
	var root *xmlElem
	elems := 0
	nodes := 0

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, 400
		}
		switch t := tok.(type) {
		case xml.Directive:
			if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(string(t))), "DOCTYPE") {
				return nil, 400
			}
		case xml.StartElement:
			elems++
			nodes++
			if elems > 1024 || nodes > 2048 || len(stack) >= 32 {
				return nil, 400
			}
			if !isValidXMLNCName(t.Name.Local) || !isValidXMLNamespace(t.Name.Space) || !validateXMLAttrs(t.Attr) {
				return nil, 400
			}
			el := &xmlElem{Name: t.Name, Attrs: append([]xml.Attr(nil), t.Attr...)}
			if len(stack) == 0 {
				if root != nil {
					return nil, 400
				}
				root = el
			} else {
				parent := stack[len(stack)-1]
				parent.Children = append(parent.Children, el)
			}
			stack = append(stack, el)
		case xml.EndElement:
			if len(stack) == 0 {
				return nil, 400
			}
			stack = stack[:len(stack)-1]
		case xml.CharData:
			if len(stack) == 0 {
				if strings.TrimSpace(string(t)) != "" {
					return nil, 400
				}
				continue
			}
			if !isValidXMLText(string(t)) {
				return nil, 400
			}
			nodes++
			if nodes > 2048 {
				return nil, 400
			}
			parent := stack[len(stack)-1]
			if len(parent.Children) > 0 && parent.Children[len(parent.Children)-1].Name.Local == "" {
				parent.Children[len(parent.Children)-1].Text += string(t)
			} else {
				parent.Children = append(parent.Children, &xmlElem{Text: string(t)})
			}
		}
	}
	if root == nil || len(stack) != 0 {
		return nil, 400
	}
	return root, 0
}

func serializeXMLElem(b *strings.Builder, el *xmlElem, isRoot bool) bool {
	if el.Name.Local == "" {
		if !isValidXMLText(el.Text) {
			return false
		}
		writeXMLEscaped(b, el.Text, false)
		return true
	}
	if !isValidXMLNCName(el.Name.Local) || !isValidXMLNamespace(el.Name.Space) {
		return false
	}
	b.WriteByte('<')
	switch el.Name.Space {
	case davNS:
		b.WriteString("D:")
		b.WriteString(el.Name.Local)
		if isRoot {
			b.WriteString(` xmlns:D="DAV:"`)
		}
	case xmlNS:
		b.WriteString("xml:")
		b.WriteString(el.Name.Local)
	default:
		b.WriteString(el.Name.Local)
		b.WriteString(` xmlns="`)
		writeXMLEscaped(b, el.Name.Space, true)
		b.WriteByte('"')
	}

	// Detect local-name collisions across non-xml attributes so stripping prefixes never emits
	// duplicate attributes and poisons subsequent PROPFIND XML.
	localCount := make(map[string]int, len(el.Attrs))
	for _, a := range el.Attrs {
		if a.Name.Space == "xmlns" || (a.Name.Space == "" && a.Name.Local == "xmlns") {
			continue
		}
		if a.Name.Space != xmlNS {
			localCount[a.Name.Local]++
		}
	}
	nsPrefix := map[string]string{}
	usedAttr := map[string]bool{}
	nextNS := 0
	for _, a := range el.Attrs {
		if a.Name.Space == "xmlns" || (a.Name.Space == "" && a.Name.Local == "xmlns") {
			continue
		}
		if !isValidXMLNCName(a.Name.Local) || !isValidXMLNamespace(a.Name.Space) || !isValidXMLText(a.Value) {
			return false
		}
		var attrName string
		switch {
		case a.Name.Space == "":
			attrName = a.Name.Local
		case a.Name.Space == xmlNS:
			attrName = "xml:" + a.Name.Local
		case localCount[a.Name.Local] <= 1:
			attrName = a.Name.Local
		default:
			pfx, ok := nsPrefix[a.Name.Space]
			if !ok {
				pfx = fmt.Sprintf("p%d", nextNS)
				nextNS++
				nsPrefix[a.Name.Space] = pfx
				b.WriteString(" xmlns:")
				b.WriteString(pfx)
				b.WriteString(`="`)
				writeXMLEscaped(b, a.Name.Space, true)
				b.WriteByte('"')
			}
			attrName = pfx + ":" + a.Name.Local
		}
		if usedAttr[attrName] {
			return false
		}
		usedAttr[attrName] = true
		b.WriteByte(' ')
		b.WriteString(attrName)
		b.WriteString(`="`)
		writeXMLEscaped(b, a.Value, true)
		b.WriteByte('"')
	}
	if len(el.Children) == 0 {
		b.WriteString("/>")
		return true
	}
	b.WriteByte('>')
	for _, ch := range el.Children {
		if !serializeXMLElem(b, ch, false) {
			return false
		}
	}
	b.WriteString("</")
	switch el.Name.Space {
	case davNS:
		b.WriteString("D:")
	case xmlNS:
		b.WriteString("xml:")
	}
	b.WriteString(el.Name.Local)
	b.WriteByte('>')
	return true
}

// verifyXMLSnippet confirms a serialized dead property or lock owner round-trips through strict
// XML parsing inside a <D:prop xmlns:D="DAV:"> envelope so it can never poison later PROPFINDs.
func verifyXMLSnippet(snippet string) bool {
	wrapped := `<D:prop xmlns:D="DAV:">` + snippet + `</D:prop>`
	_, st := parseXMLTree([]byte(wrapped))
	return st == 0
}

func elemTextOnly(el *xmlElem) (string, bool) {
	var b strings.Builder
	for _, ch := range el.Children {
		if ch.Name.Local != "" {
			return "", false
		}
		b.WriteString(ch.Text)
	}
	return b.String(), true
}

func parseTimeoutHeader(hdr string) time.Duration {
	if hdr == "" {
		return lockDefSec * time.Second
	}
	for _, part := range strings.Split(hdr, ",") {
		p := strings.TrimSpace(part)
		if strings.EqualFold(p, "Infinite") {
			return lockMaxSec * time.Second
		}
		if len(p) > 7 && strings.EqualFold(p[:7], "Second-") {
			if n, err := strconv.Atoi(p[7:]); err == nil && n > 0 {
				if n > lockMaxSec {
					n = lockMaxSec
				}
				return time.Duration(n) * time.Second
			}
		}
	}
	return lockDefSec * time.Second
}

// ---------------- LOCK / UNLOCK / PROPPATCH handlers ----------------

func (m *MetaStore) HandleLock(w http.ResponseWriter, r *http.Request, body []byte, core itemLookup, path string, touchEmpty func(string) int, allowDir func(string) bool) {
	timeout := parseTimeoutHeader(r.Header.Get("Timeout"))
	now := time.Now()

	// Lock refresh (empty body with If header).
	if len(body) == 0 {
		sub, st := m.evalIfHeader(r, core, path, allowDir)
		if st != 0 {
			writeStatus(w, st)
			return
		}
		m.mu.Lock()
		m.pruneLocked(now)
		var target *davLock
		for _, tok := range sub.tokens {
			if l, ok := m.locks[tok.URI]; ok && l.covers(path) {
				target = l
				break
			}
		}
		if target == nil {
			m.mu.Unlock()
			writeStatus(w, 412)
			return
		}
		target.ExpiresAt = now.Add(timeout)
		var resp strings.Builder
		resp.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:prop xmlns:D="DAV:"><D:lockdiscovery>`)
		m.writeActiveLockXML(&resp, target, now)
		resp.WriteString(`</D:lockdiscovery></D:prop>`)
		m.mu.Unlock()
		writeXML(w, 200, resp.String())
		return
	}

	depthHdr := strings.TrimSpace(r.Header.Get("Depth"))
	infinite := true
	switch {
	case depthHdr == "" || strings.EqualFold(depthHdr, "infinity"):
		infinite = true
	case depthHdr == "0":
		infinite = false
	default:
		writeStatus(w, 400)
		return
	}

	root, st := parseXMLTree(body)
	if st != 0 {
		writeStatus(w, st)
		return
	}
	if root.Name.Space != davNS || root.Name.Local != "lockinfo" {
		writeStatus(w, 400)
		return
	}
	hasWrite := false
	hasScope := false
	shared := false
	ownerXML := ""
	for _, ch := range root.Children {
		if ch.Name.Local == "" {
			if strings.TrimSpace(ch.Text) != "" {
				writeStatus(w, 400)
				return
			}
			continue
		}
		if ch.Name.Space != davNS {
			continue
		}
		switch ch.Name.Local {
		case "locktype":
			for _, sub := range ch.Children {
				if sub.Name.Space == davNS && sub.Name.Local == "write" {
					hasWrite = true
				}
			}
		case "lockscope":
			for _, sub := range ch.Children {
				if sub.Name.Space == davNS && sub.Name.Local == "exclusive" {
					hasScope = true
					shared = false
				} else if sub.Name.Space == davNS && sub.Name.Local == "shared" {
					hasScope = true
					shared = true
				}
			}
		case "owner":
			var ob strings.Builder
			if !serializeXMLElem(&ob, ch, false) || !verifyXMLSnippet(ob.String()) {
				writeStatus(w, 400)
				return
			}
			ownerXML = ob.String()
		}
	}
	if !hasWrite || !hasScope {
		writeStatus(w, 400)
		return
	}

	// Check if resource exists; if 404, create empty file (RFC 4918 §7.3).
	created := false
	collection := false
	lst, err := core.Lookup(path, false)
	if err != nil {
		if httpStatusOf(err) != 404 {
			writeStatus(w, httpStatusOf(err))
			return
		}
		if rc := touchEmpty(path); rc != 0 {
			writeStatus(w, rc)
			return
		}
		created = true
	} else {
		collection = lst.Self.Collection
	}

	m.mu.Lock()
	m.pruneLocked(now)
	if len(m.locks) >= maxLocks {
		m.mu.Unlock()
		writeStatus(w, 507)
		return
	}
	for _, existing := range m.locks {
		conflict := existing.covers(path) || (infinite && collection && pathWithin(existing.Path, path))
		if conflict && (!shared || !existing.Shared) {
			m.mu.Unlock()
			writeStatus(w, 423)
			return
		}
	}
	tok, err := generateLockToken()
	if err != nil {
		m.mu.Unlock()
		writeStatus(w, 500)
		return
	}
	l := &davLock{
		Path:       path,
		OwnerXML:   ownerXML,
		Token:      tok,
		ExpiresAt:  now.Add(timeout),
		Shared:     shared,
		Infinite:   infinite,
		Collection: collection,
	}
	m.locks[tok] = l
	var resp strings.Builder
	resp.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:prop xmlns:D="DAV:"><D:lockdiscovery>`)
	m.writeActiveLockXML(&resp, l, now)
	resp.WriteString(`</D:lockdiscovery></D:prop>`)
	m.mu.Unlock()

	w.Header().Set("Lock-Token", "<"+tok+">")
	status := 200
	if created {
		status = 201
	}
	writeXML(w, status, resp.String())
}

func (m *MetaStore) HandleUnlock(w http.ResponseWriter, r *http.Request, path string) {
	hdr := strings.TrimSpace(r.Header.Get("Lock-Token"))
	if len(hdr) < 3 || hdr[0] != '<' || hdr[len(hdr)-1] != '>' {
		writeStatus(w, 400)
		return
	}
	tok := hdr[1 : len(hdr)-1]
	m.mu.Lock()
	m.pruneLocked(time.Now())
	l, ok := m.locks[tok]
	if !ok || !l.covers(path) {
		m.mu.Unlock()
		writeStatus(w, 409)
		return
	}
	delete(m.locks, tok)
	m.mu.Unlock()
	writeStatus(w, 204)
}

func isProtectedLiveProp(ns, local string) bool {
	if ns != davNS {
		return false
	}
	switch local {
	case "displayname", "resourcetype", "getcontentlength", "getcontenttype",
		"getetag", "supportedlock", "lockdiscovery", "current-user-privilege-set",
		"creationdate", "quota-available-bytes", "quota-used-bytes":
		return true
	}
	return false
}

func isMtimeAlias(ns, local string) bool {
	return (ns == davNS && local == "getlastmodified") ||
		(ns == winNS && local == "Win32LastModifiedTime")
}

type patchOp struct {
	remove   bool
	key      propKey
	valueXML string
	mtimeNS  *int64
	status   int
}

// HandleProppatch applies a PROPPATCH. setMtime writes a modification time to the looked-up item;
// the server passes the plain-directory writer, or the one that resolves the member of a shared
// directory first.
func (m *MetaStore) HandleProppatch(w http.ResponseWriter, r *http.Request, body []byte, core itemLookup, path string, setMtime func(it *Item, mtimeNS int64) error) {
	lst, err := core.Lookup(path, false)
	if err != nil {
		writeStatus(w, httpStatusOf(err))
		return
	}
	root, st := parseXMLTree(body)
	if st != 0 {
		writeStatus(w, st)
		return
	}
	if root.Name.Space != davNS || root.Name.Local != "propertyupdate" {
		writeStatus(w, 400)
		return
	}

	var ops []patchOp
	hasFailure := false
	var finalMtimeNS *int64

	for _, action := range root.Children {
		if action.Name.Local == "" {
			if strings.TrimSpace(action.Text) != "" {
				writeStatus(w, 400)
				return
			}
			continue
		}
		if action.Name.Space != davNS || (action.Name.Local != "set" && action.Name.Local != "remove") {
			writeStatus(w, 400)
			return
		}
		isRemove := action.Name.Local == "remove"
		var propEl *xmlElem
		for _, sub := range action.Children {
			if sub.Name.Local == "" {
				if strings.TrimSpace(sub.Text) != "" {
					writeStatus(w, 400)
					return
				}
				continue
			}
			if sub.Name.Space != davNS || sub.Name.Local != "prop" || propEl != nil {
				writeStatus(w, 400)
				return
			}
			propEl = sub
		}
		if propEl == nil {
			writeStatus(w, 400)
			return
		}
		for _, p := range propEl.Children {
			if p.Name.Local == "" {
				if strings.TrimSpace(p.Text) != "" {
					writeStatus(w, 400)
					return
				}
				continue
			}
			if len(ops) >= 128 {
				writeStatus(w, 413)
				return
			}
			op := patchOp{
				remove: isRemove,
				key:    propKey{NS: p.Name.Space, Local: p.Name.Local},
				status: 200,
			}
			if isProtectedLiveProp(p.Name.Space, p.Name.Local) {
				op.status = 403
				hasFailure = true
			} else if isMtimeAlias(p.Name.Space, p.Name.Local) {
				if isRemove || lst.Self.RelPath == "" {
					op.status = 403
					hasFailure = true
				} else {
					txt, ok := elemTextOnly(p)
					if !ok {
						op.status = 400
						hasFailure = true
					} else if nsVal, ok := parseMtime(txt, false); !ok {
						op.status = 400
						hasFailure = true
					} else {
						v := nsVal
						op.mtimeNS = &v
						finalMtimeNS = &v
					}
				}
			} else if !isRemove {
				var sb strings.Builder
				if !serializeXMLElem(&sb, p, true) || !verifyXMLSnippet(sb.String()) {
					writeStatus(w, 400)
					return
				}
				op.valueXML = sb.String()
			} else {
				var eb strings.Builder
				writePropNameEmpty(&eb, p.Name.Space, p.Name.Local)
				if !verifyXMLSnippet(eb.String()) {
					writeStatus(w, 400)
					return
				}
			}
			ops = append(ops, op)
		}
	}
	if len(ops) == 0 {
		writeStatus(w, 400)
		return
	}

	// Enforce maxProps cap before mutating anything.
	if !hasFailure {
		m.mu.RLock()
		pm := m.props[path]
		delta := 0
		sim := make(map[propKey]bool)
		for _, op := range ops {
			if isMtimeAlias(op.key.NS, op.key.Local) {
				continue
			}
			existed := pm != nil && pm[op.key] != ""
			if v, seen := sim[op.key]; seen {
				existed = v
			}
			if op.remove {
				if existed {
					delta--
					sim[op.key] = false
				}
			} else if !existed {
				delta++
				sim[op.key] = true
			}
		}
		over := m.propCount+delta > maxProps
		m.mu.RUnlock()
		if over {
			writeStatus(w, 507)
			return
		}
	}

	// Apply atomically only if every operation validated cleanly.
	if !hasFailure && finalMtimeNS != nil {
		if err := setMtime(&lst.Self, *finalMtimeNS); err != nil {
			errSt := httpStatusOf(err)
			for i := range ops {
				if ops[i].mtimeNS != nil {
					ops[i].status = errSt
				}
			}
			hasFailure = true
		}
	}

	if !hasFailure {
		m.mu.Lock()
		pm := m.props[path]
		for _, op := range ops {
			if isMtimeAlias(op.key.NS, op.key.Local) {
				continue // write alias, never stored as a fake dead property
			}
			if op.remove {
				if pm != nil {
					if _, existed := pm[op.key]; existed {
						delete(pm, op.key)
						m.propCount--
					}
				}
			} else {
				if pm == nil {
					pm = make(map[propKey]string)
					m.props[path] = pm
				}
				if _, existed := pm[op.key]; !existed {
					m.propCount++
				}
				pm[op.key] = op.valueXML
			}
		}
		if pm != nil && len(pm) == 0 {
			delete(m.props, path)
		}
		m.mu.Unlock()
	}

	// Build 207 Multi-Status preserving one final status per unique property key.
	// If any op failed, all ops that succeeded become 424 Failed Dependency.
	type resultEntry struct {
		key    propKey
		status int
	}
	var results []resultEntry
	seen := make(map[propKey]int)
	for _, op := range ops {
		stCode := op.status
		if hasFailure && stCode == 200 {
			stCode = 424
		}
		if idx, exists := seen[op.key]; exists {
			// Keep a non-200 failure status if a later duplicate op failed.
			if stCode != 200 && (results[idx].status == 200 || results[idx].status == 424) {
				results[idx].status = stCode
			}
		} else {
			seen[op.key] = len(results)
			results = append(results, resultEntry{key: op.key, status: stCode})
		}
	}

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>`)
	b.WriteString(m.encodeHref(path, lst.Self.Collection))
	b.WriteString("</D:href>")

	// Group by HTTP status code in order of appearance.
	emitted := make(map[int]bool)
	for _, res := range results {
		if emitted[res.status] {
			continue
		}
		emitted[res.status] = true
		b.WriteString("<D:propstat><D:prop>")
		for _, r2 := range results {
			if r2.status == res.status {
				writePropNameEmpty(&b, r2.key.NS, r2.key.Local)
			}
		}
		fmt.Fprintf(&b, "</D:prop><D:status>HTTP/1.1 %d %s</D:status></D:propstat>",
			res.status, http.StatusText(res.status))
	}
	b.WriteString("</D:response></D:multistatus>")
	writeXML(w, 207, b.String())
}
