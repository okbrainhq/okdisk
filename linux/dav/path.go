package dav

import (
	"fmt"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	davTargetLimit = 4096
	maxAttrTimeNS  = int64(4294967295999999999)
	nsPerSecond    = int64(1000000000)
)

func isHexLen(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := 0; i < n; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func hexVal(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c - 'a' + 10)
	case c >= 'A' && c <= 'F':
		return int(c - 'A' + 10)
	default:
		return -1
	}
}

func isRawPchar(c byte) bool {
	if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c >= 128 {
		return true
	}
	return strings.IndexByte("-._~!$&'()*+,;=:@", c) >= 0
}

// isValidDAVSegment validates a decoded path segment: non-empty, <=255 bytes,
// not "." or "..", no control chars, no '/' or '\', valid shortest-form UTF-8
// representable in XML 1.0 (rejecting surrogates, 0xFFFE, 0xFFFF).
func isValidDAVSegment(s string) bool {
	if len(s) == 0 || len(s) > 255 || s == "." || s == ".." {
		return false
	}
	for i := 0; i < len(s); {
		c := s[i]
		if c < 0x80 {
			if c < 32 || c == 127 || c == '/' || c == '\\' {
				return false
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			return false
		}
		if r == 0xfffe || r == 0xffff {
			return false
		}
		i += size
	}
	return true
}

// decodeTarget decodes an origin-form path (with optional query) once per segment.
func decodeTarget(src string) (path string, trailing bool, status int) {
	if len(src) > davTargetLimit {
		return "", false, 414
	}
	if src == "" {
		return "/", false, 0
	}
	if src[0] != '/' {
		return "", false, 400
	}
	qIdx := strings.IndexByte(src, '?')
	rawPath := src
	rawQuery := ""
	if qIdx >= 0 {
		rawPath = src[:qIdx]
		rawQuery = src[qIdx:]
	}
	// Validate query escapes and reject fragments.
	for i := 0; i < len(rawQuery); i++ {
		c := rawQuery[i]
		if c == '%' {
			if i+2 >= len(rawQuery) || hexVal(rawQuery[i+1]) < 0 || hexVal(rawQuery[i+2]) < 0 {
				return "", false, 400
			}
			i += 2
		} else if !isRawPchar(c) && c != '?' && c != '/' {
			return "", false, 400
		}
	}

	trailing = len(rawPath) > 1 && rawPath[len(rawPath)-1] == '/'
	var b strings.Builder
	b.Grow(len(rawPath))
	b.WriteByte('/')

	var seg strings.Builder
	for i := 1; i < len(rawPath); i++ {
		c := rawPath[i]
		if c == '/' {
			s := seg.String()
			if !isValidDAVSegment(s) {
				return "", false, 400
			}
			b.WriteString(s)
			if i+1 < len(rawPath) {
				b.WriteByte('/')
			}
			seg.Reset()
			continue
		}
		if c == '%' {
			if i+2 >= len(rawPath) {
				return "", false, 400
			}
			hi, lo := hexVal(rawPath[i+1]), hexVal(rawPath[i+2])
			if hi < 0 || lo < 0 {
				return "", false, 400
			}
			seg.WriteByte(byte(hi*16 + lo))
			i += 2
		} else if !isRawPchar(c) {
			return "", false, 400
		} else {
			seg.WriteByte(c)
		}
	}
	if len(rawPath) > 1 && !trailing {
		s := seg.String()
		if !isValidDAVSegment(s) {
			return "", false, 400
		}
		b.WriteString(s)
	}
	res := b.String()
	if len(res) > davTargetLimit {
		return "", false, 414
	}
	return res, trailing, 0
}

type parsedAuthority struct {
	host      string
	ipv6      netip.Addr
	numericV6 bool
	port      uint16
}

func parseAuthority(s string, defaultPort uint16) (parsedAuthority, bool) {
	s = strings.Trim(s, " \t")
	if s == "" {
		return parsedAuthority{}, false
	}
	var a parsedAuthority
	a.port = defaultPort
	var rest string
	if s[0] == '[' {
		end := strings.IndexByte(s, ']')
		if end < 0 {
			return parsedAuthority{}, false
		}
		addr, err := netip.ParseAddr(s[1:end])
		if err != nil || !addr.Is6() || addr.Is4In6() {
			return parsedAuthority{}, false
		}
		a.ipv6 = addr
		a.numericV6 = true
		rest = s[end+1:]
	} else {
		colon := strings.IndexByte(s, ':')
		hostPart := s
		if colon >= 0 {
			hostPart = s[:colon]
			rest = s[colon:]
		}
		if hostPart == "" {
			return parsedAuthority{}, false
		}
		for i := 0; i < len(hostPart); i++ {
			c := hostPart[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
				(c >= '0' && c <= '9') || c == '-' || c == '.' || c == '_') {
				return parsedAuthority{}, false
			}
		}
		a.host = hostPart
	}
	if rest == "" {
		return a, true
	}
	if rest[0] != ':' || len(rest) == 1 || len(rest) > 6 {
		return parsedAuthority{}, false
	}
	var port uint32
	for i := 1; i < len(rest); i++ {
		if rest[i] < '0' || rest[i] > '9' {
			return parsedAuthority{}, false
		}
		port = port*10 + uint32(rest[i]-'0')
	}
	if port == 0 || port > 65535 {
		return parsedAuthority{}, false
	}
	a.port = uint16(port)
	return a, true
}

func sameOrigin(a, b parsedAuthority) bool {
	if a.port != b.port || a.numericV6 != b.numericV6 {
		return false
	}
	if a.numericV6 {
		return a.ipv6 == b.ipv6
	}
	return strings.EqualFold(a.host, b.host)
}

func isLoopbackHostHeader(host string) bool {
	a, ok := parseAuthority(host, 80)
	if !ok {
		return false
	}
	if a.numericV6 {
		return a.ipv6.IsLoopback()
	}
	if strings.EqualFold(a.host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(a.host)
	return err == nil && addr.Is4() && addr.IsLoopback()
}

// decodeDAVURI validates and decodes a request target or Destination / If tagged URI.
func decodeDAVURI(hostHeader, uri string) (path string, trailing bool, status int) {
	if uri == "" {
		return "", false, 400
	}
	if len(uri) > davTargetLimit {
		return "", false, 414
	}
	if uri[0] == '/' {
		return decodeTarget(uri)
	}
	lower := strings.ToLower(uri)
	var tls bool
	var after string
	switch {
	case strings.HasPrefix(lower, "http://"):
		after = uri[7:]
	case strings.HasPrefix(lower, "https://"):
		tls = true
		after = uri[8:]
	default:
		return "", false, 400
	}
	tailIdx := strings.IndexAny(after, "/?#")
	authStr := after
	tail := ""
	if tailIdx >= 0 {
		authStr = after[:tailIdx]
		tail = after[tailIdx:]
	}
	if strings.HasPrefix(tail, "#") {
		return "", false, 400
	}
	defPort := uint16(80)
	if tls {
		defPort = 443
	}
	supplied, ok1 := parseAuthority(authStr, defPort)
	local, ok2 := parseAuthority(hostHeader, 80)
	if !ok1 || !ok2 {
		return "", false, 400
	}
	if tls || !sameOrigin(supplied, local) {
		return "", false, 502
	}
	if tail == "" || tail[0] == '?' {
		return decodeTarget("/" + tail)
	}
	return decodeTarget(tail)
}

// encodeDAVHref percent-encodes a canonical DAV path for <D:href>.
func encodeDAVHref(path string, collection bool) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(path) + 8)
	for i := 0; i < len(path); i++ {
		c := path[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '.' || c == '_' || c == '~' || c == '/' {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
	}
	if collection && path != "/" {
		b.WriteByte('/')
	}
	return b.String()
}

func pathWithin(p, root string) bool {
	if root == "/" {
		return strings.HasPrefix(p, "/")
	}
	return p == root || (len(p) > len(root) && strings.HasPrefix(p, root) && p[len(root)] == '/')
}

func parentDAVPath(p string) (string, bool) {
	if p == "" || p == "/" {
		return "", false
	}
	idx := strings.LastIndexByte(p, '/')
	if idx <= 0 {
		return "/", true
	}
	return p[:idx], true
}

// ---------------- ETag, Dates, MIME, Preconditions, Range ----------------

func itemETag(it *Item) string {
	if it == nil || it.Collection || !isHexLen(it.SHA256, 64) {
		return ""
	}
	return `"` + it.SHA256 + `"`
}

var (
	weekdays = [7]string{"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"}
	months   = [12]string{"Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"}
	monDays  = [12]int{31, 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}
)

func formatHTTPDate(sec int64) string {
	if sec < 0 {
		return ""
	}
	t := time.Unix(sec, 0).UTC()
	if t.Year() < 1601 || t.Year() > 9999 {
		return ""
	}
	return fmt.Sprintf("%s, %02d %s %04d %02d:%02d:%02d GMT",
		weekdays[t.Weekday()], t.Day(), months[t.Month()-1], t.Year(),
		t.Hour(), t.Minute(), t.Second())
}

func formatISO8601Date(sec int64) string {
	if sec < 0 {
		return ""
	}
	t := time.Unix(sec, 0).UTC()
	if t.Year() < 1601 || t.Year() > 9999 {
		return ""
	}
	return t.Format("2006-01-02T15:04:05Z")
}

func isLeap(y int) bool {
	return y%4 == 0 && (y%100 != 0 || y%400 == 0)
}

// parseIMFDate strictly parses IMF-fixdate (and optionally RFC 822 numeric offset when allowOffset is true).
func parseIMFDate(s string, allowOffset bool) (int64, bool) {
	s = strings.Trim(s, " \t")
	if len(s) != 29 && (!allowOffset || len(s) != 31) {
		return 0, false
	}
	if s[3:5] != ", " || s[7] != ' ' || s[11] != ' ' || s[16] != ' ' ||
		s[19] != ':' || s[22] != ':' || s[25] != ' ' {
		return 0, false
	}
	day, ok1 := parseFixedUint(s[5:7])
	year, ok2 := parseFixedUint(s[12:16])
	hour, ok3 := parseFixedUint(s[17:19])
	minute, ok4 := parseFixedUint(s[20:22])
	second, ok5 := parseFixedUint(s[23:25])
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
		return 0, false
	}
	mon := -1
	for i := 0; i < 12; i++ {
		if s[8:11] == months[i] {
			mon = i
			break
		}
	}
	if mon < 0 || year < 1969 || year > 2106 {
		return 0, false
	}
	maxDay := monDays[mon]
	if mon == 1 && isLeap(year) {
		maxDay++
	}
	if day < 1 || day > maxDay || hour > 23 || minute > 59 || second > 59 {
		return 0, false
	}
	offset := 0
	if len(s) == 31 {
		sign := s[26]
		oh, okH := parseFixedUint(s[27:29])
		om, okM := parseFixedUint(s[29:31])
		if (sign != '+' && sign != '-') || !okH || !okM || oh > 23 || om > 59 {
			return 0, false
		}
		offset = (oh*60 + om) * 60
		if sign == '-' {
			offset = -offset
		}
	} else {
		tz := s[26:29]
		if tz != "GMT" && (!allowOffset || tz != "UTC") {
			return 0, false
		}
	}
	t := time.Date(year, time.Month(mon+1), day, hour, minute, second, 0, time.UTC)
	if weekdays[t.Weekday()] != s[0:3] {
		return 0, false
	}
	return t.Unix() - int64(offset), true
}

func parseFixedUint(s string) (int, bool) {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		n = n*10 + int(s[i]-'0')
	}
	return n, len(s) > 0
}

// parseMtime parses X-OC-Mtime (header=true: integer epoch seconds) or
// PROPPATCH getlastmodified / Win32LastModifiedTime (header=false: decimal seconds[.ns] or RFC1123/822 date).
func parseMtime(value string, header bool) (int64, bool) {
	ws := " \t\r\n"
	if header {
		ws = " \t"
	}
	s := strings.Trim(value, ws)
	if s == "" {
		return 0, false
	}
	maxSec := maxAttrTimeNS / nsPerSecond
	var sec, frac int64
	if s[0] >= '0' && s[0] <= '9' {
		dot := strings.IndexByte(s, '.')
		secStr := s
		if !header && dot >= 0 {
			secStr = s[:dot]
			fracStr := s[dot+1:]
			if len(fracStr) == 0 || len(fracStr) > 9 {
				return 0, false
			}
			for i := 0; i < len(fracStr); i++ {
				if fracStr[i] < '0' || fracStr[i] > '9' {
					return 0, false
				}
				frac = frac*10 + int64(fracStr[i]-'0')
			}
			for i := len(fracStr); i < 9; i++ {
				frac *= 10
			}
		}
		if secStr == "" {
			return 0, false
		}
		for i := 0; i < len(secStr); i++ {
			if secStr[i] < '0' || secStr[i] > '9' {
				return 0, false
			}
			d := int64(secStr[i] - '0')
			if sec > maxSec/10 || (sec == maxSec/10 && d > maxSec%10) {
				return 0, false
			}
			sec = sec*10 + d
		}
	} else {
		if header {
			return 0, false
		}
		var ok bool
		sec, ok = parseIMFDate(s, true)
		if !ok {
			return 0, false
		}
	}
	if sec < 0 || sec > maxSec || frac > maxAttrTimeNS-sec*nsPerSecond {
		return 0, false
	}
	return sec*nsPerSecond + frac, true
}

func contentTypeForName(name string) string {
	dot := strings.LastIndexByte(name, '.')
	if dot < 0 || dot == len(name)-1 {
		return "application/octet-stream"
	}
	switch strings.ToLower(name[dot+1:]) {
	case "txt":
		return "text/plain"
	case "html", "htm":
		return "text/html"
	case "pdf":
		return "application/pdf"
	case "json":
		return "application/json"
	case "jpg", "jpeg":
		return "image/jpeg"
	case "png":
		return "image/png"
	case "gif":
		return "image/gif"
	case "heic":
		return "image/heic"
	case "webp":
		return "image/webp"
	case "mp4":
		return "video/mp4"
	case "mov":
		return "video/quicktime"
	case "mkv":
		return "video/x-matroska"
	case "mp3":
		return "audio/mpeg"
	case "m4a":
		return "audio/mp4"
	case "wav":
		return "audio/wav"
	case "flac":
		return "audio/flac"
	case "zip":
		return "application/zip"
	default:
		return "application/octet-stream"
	}
}

func matchETagList(headerVal, tag string, weakOK bool) bool {
	s := strings.Trim(headerVal, " \t")
	if s == "*" {
		return true
	}
	matched := false
	for len(s) > 0 {
		s = strings.TrimLeft(s, " \t")
		if len(s) == 0 {
			break
		}
		if s[0] == ',' {
			s = s[1:]
			continue
		}
		weak := false
		if strings.HasPrefix(s, "W/") {
			weak = true
			s = s[2:]
		}
		if len(s) == 0 || s[0] != '"' {
			return false
		}
		end := strings.IndexByte(s[1:], '"')
		if end < 0 {
			return false
		}
		tok := s[:end+2]
		if (weakOK || !weak) && tag != "" && tok == tag {
			matched = true
		}
		s = strings.TrimLeft(s[end+2:], " \t")
		if len(s) > 0 {
			if s[0] != ',' {
				return false
			}
			s = s[1:]
		}
	}
	return matched
}

func headerJoined(h http.Header, name string) (string, bool) {
	vals := h.Values(name)
	if len(vals) == 0 {
		return "", false
	}
	if len(vals) == 1 {
		return vals[0], true
	}
	return strings.Join(vals, ", "), true
}

func hasHTTPConditions(h http.Header) bool {
	if _, ok := headerJoined(h, "If-Match"); ok {
		return true
	}
	if _, ok := headerJoined(h, "If-None-Match"); ok {
		return true
	}
	if ius, ok := headerJoined(h, "If-Unmodified-Since"); ok {
		if _, valid := parseIMFDate(ius, false); valid {
			return true
		}
	}
	return false
}

func evalHTTPConditions(h http.Header, it *Item, cacheRead bool) int {
	match, hasMatch := headerJoined(h, "If-Match")
	none, hasNone := headerJoined(h, "If-None-Match")
	ius, hasIUS := "", false
	if !hasMatch {
		ius, hasIUS = headerJoined(h, "If-Unmodified-Since")
	}
	ims, hasIMS := "", false
	if cacheRead && !hasNone {
		ims, hasIMS = headerJoined(h, "If-Modified-Since")
	}

	tag := itemETag(it)
	hasDate := it != nil && it.HasMtime && formatHTTPDate(it.MtimeSec) != ""

	if hasMatch {
		if it == nil || !matchETagList(match, tag, false) {
			return 412
		}
	}
	if hasIUS && hasDate {
		if when, ok := parseIMFDate(ius, false); ok && it.MtimeSec > when {
			return 412
		}
	}
	if hasNone && it != nil && matchETagList(none, tag, true) {
		if cacheRead {
			return 304
		}
		return 412
	}
	if hasIMS && hasDate {
		if when, ok := parseIMFDate(ims, false); ok && it.MtimeSec <= when {
			return 304
		}
	}
	return 0
}

// parseByteRange parses a single HTTP Range header.
// Returns status 0 (unknown unit, ignore), 206 (valid interval), or 416 (unsatisfiable/invalid).
func parseByteRange(hdr string, size uint64) (start, length uint64, status int) {
	s := strings.Trim(hdr, " \t")
	if len(s) < 6 || !strings.EqualFold(s[:6], "bytes=") {
		return 0, 0, 0
	}
	s = s[6:]
	if size == 0 {
		return 0, 0, 416
	}
	// Multi-range or invalid syntax -> 416 (matching existing contract).
	if strings.ContainsRune(s, ',') {
		return 0, 0, 416
	}
	dash := strings.IndexByte(s, '-')
	if dash < 0 {
		return 0, 0, 416
	}
	left := s[:dash]
	right := strings.TrimRight(s[dash+1:], " \t")

	if left == "" {
		// Suffix range: bytes=-N
		suffix, ok := parseSaturatingUint64(right)
		if !ok || suffix == 0 {
			return 0, 0, 416
		}
		if suffix >= size {
			return 0, size, 206
		}
		return size - suffix, suffix, 206
	}
	first, ok := parseSaturatingUint64(left)
	if !ok || first >= size {
		return 0, 0, 416
	}
	last := size - 1
	if right != "" {
		v, ok2 := parseSaturatingUint64(right)
		if !ok2 || v < first {
			return 0, 0, 416
		}
		if v < last {
			last = v
		}
	}
	return first, last - first + 1, 206
}

func parseSaturatingUint64(s string) (uint64, bool) {
	if s == "" {
		return 0, false
	}
	var v uint64
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		d := uint64(s[i] - '0')
		if v > (^uint64(0)-d)/10 {
			v = ^uint64(0)
		} else {
			v = v*10 + d
		}
	}
	return v, true
}

func ParseStrictUint64(s string, maxVal uint64) (uint64, bool) {
	return parseStrictUint64(s, maxVal)
}

func parseStrictUint64(s string, maxVal uint64) (uint64, bool) {
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil || v > maxVal {
		return 0, false
	}
	return v, true
}
