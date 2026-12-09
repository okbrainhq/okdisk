package dav

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"unicode/utf8"
)

const (
	MaxACLRules    = 256
	MaxACLNoteRune = 120
)

type AccessLevel int

const (
	AccessNone AccessLevel = iota
	AccessRO
	AccessRW
)

func (a AccessLevel) String() string {
	switch a {
	case AccessRO:
		return "ro"
	case AccessRW:
		return "rw"
	default:
		return "none"
	}
}

// ACLRule is a single ordered WebDAV access control rule.
// Rules are evaluated top-to-bottom and the last matching rule wins.
type ACLRule struct {
	Client string `json:"client"`         // "*" or canonical IP literal or CIDR prefix
	Dir    string `json:"dir"`            // "*" or 32-char lowercase hex directory ID
	Access string `json:"access"`         // "none", "ro", "rw"
	Note   string `json:"note,omitempty"` // optional human label
}

type compiledRule struct {
	raw       ACLRule
	anyClient bool
	prefix    netip.Prefix
	anyDir    bool
	dir       string
	level     AccessLevel
}

// ACL is an immutable, compiled list of ordered WebDAV access rules.
// A nil *ACL means ACL is inactive and the server falls back to its global writable flag.
type ACL struct {
	rules        []compiledRule
	specificDirs []string
	hasWrite     bool
}

func ParseACL(rules []ACLRule) (*ACL, error) {
	if len(rules) == 0 {
		return nil, nil
	}
	if len(rules) > MaxACLRules {
		return nil, fmt.Errorf("too many ACL rules (max %d)", MaxACLRules)
	}

	compiled := make([]compiledRule, 0, len(rules))
	dirSet := make(map[string]struct{})
	var specificDirs []string

	for i, r := range rules {
		idx := i + 1

		client := strings.TrimSpace(r.Client)
		if client == "" {
			return nil, fmt.Errorf("ACL rule %d: client is required (use '*' or an IP/CIDR)", idx)
		}
		var cr compiledRule
		if client == "*" {
			cr.anyClient = true
		} else if strings.Contains(client, "/") {
			p, err := netip.ParsePrefix(client)
			if err != nil {
				return nil, fmt.Errorf("ACL rule %d: invalid CIDR %q", idx, client)
			}
			if p.Addr().Zone() != "" {
				return nil, fmt.Errorf("ACL rule %d: IPv6 zone is not allowed in %q", idx, client)
			}
			if p.Addr().Is4In6() {
				return nil, fmt.Errorf("ACL rule %d: use IPv4 CIDR notation instead of %q", idx, client)
			}
			p = p.Masked()
			cr.prefix = p
			client = p.String()
		} else {
			addr, err := netip.ParseAddr(client)
			if err != nil {
				return nil, fmt.Errorf("ACL rule %d: invalid IP address %q", idx, client)
			}
			if addr.Zone() != "" {
				return nil, fmt.Errorf("ACL rule %d: IPv6 zone is not allowed in %q", idx, client)
			}
			addr = addr.Unmap()
			cr.prefix = netip.PrefixFrom(addr, addr.BitLen())
			client = addr.String()
		}

		dir := strings.TrimSpace(r.Dir)
		if dir == "" {
			return nil, fmt.Errorf("ACL rule %d: directory is required (use '*' or a directory id)", idx)
		}
		if dir == "*" {
			cr.anyDir = true
		} else {
			if !isHexLen(dir, 32) {
				return nil, fmt.Errorf("ACL rule %d: directory must be '*' or a 32-character lowercase hex id", idx)
			}
			cr.dir = dir
			if _, seen := dirSet[dir]; !seen {
				dirSet[dir] = struct{}{}
				specificDirs = append(specificDirs, dir)
			}
		}

		access := strings.ToLower(strings.TrimSpace(r.Access))
		switch access {
		case "none":
			cr.level = AccessNone
		case "ro":
			cr.level = AccessRO
		case "rw":
			cr.level = AccessRW
		default:
			return nil, fmt.Errorf("ACL rule %d: access must be 'none', 'ro', or 'rw'", idx)
		}

		note := strings.TrimSpace(r.Note)
		if note != "" {
			if !utf8.ValidString(note) || utf8.RuneCountInString(note) > MaxACLNoteRune {
				return nil, fmt.Errorf("ACL rule %d: note must be valid UTF-8 and at most %d characters", idx, MaxACLNoteRune)
			}
			for j := 0; j < len(note); j++ {
				if note[j] < 32 || note[j] == 127 {
					return nil, fmt.Errorf("ACL rule %d: note must not contain control characters", idx)
				}
			}
		}

		cr.raw = ACLRule{
			Client: client,
			Dir:    dir,
			Access: access,
			Note:   note,
		}
		compiled = append(compiled, cr)
	}

	hasWrite := false
	for i := len(compiled) - 1; i >= 0; i-- {
		cr := compiled[i]
		if cr.level == AccessRW {
			hasWrite = true
			break
		}
		if cr.anyClient && cr.anyDir {
			// A catch-all non-RW rule overrides all earlier rules.
			break
		}
	}

	return &ACL{
		rules:        compiled,
		specificDirs: specificDirs,
		hasWrite:     hasWrite,
	}, nil
}

func (a *ACL) Len() int {
	if a == nil {
		return 0
	}
	return len(a.rules)
}

func (a *ACL) Rules() []ACLRule {
	if a == nil || len(a.rules) == 0 {
		return nil
	}
	out := make([]ACLRule, len(a.rules))
	for i, cr := range a.rules {
		out[i] = cr.raw
	}
	return out
}

func (a *ACL) HasAnyWrite() bool {
	if a == nil {
		return false
	}
	return a.hasWrite
}

func (a *ACL) Equal(other *ACL) bool {
	if a == nil && other == nil {
		return true
	}
	if a == nil || other == nil || len(a.rules) != len(other.rules) {
		return false
	}
	for i := range a.rules {
		if a.rules[i].raw != other.rules[i].raw {
			return false
		}
	}
	return true
}

// Eval evaluates the effective AccessLevel for (clientIP, dirID).
// Pass dirID == "*" to evaluate default access for unspecified/future directories.
// Rules apply top-to-bottom; last matching rule wins; unmatched defaults to AccessNone.
func (a *ACL) Eval(clientIP netip.Addr, dirID string) AccessLevel {
	if a == nil {
		return AccessNone
	}
	if !clientIP.IsValid() {
		return AccessNone
	}
	ip := clientIP.Unmap()
	level := AccessNone
	for i := range a.rules {
		cr := &a.rules[i]
		if !cr.anyClient && !cr.prefix.Contains(ip) {
			continue
		}
		if !cr.anyDir {
			if dirID == "*" || cr.dir != dirID {
				continue
			}
		}
		level = cr.level
	}
	return level
}

// MayAccessAny reports whether clientIP could possibly be granted at least read access
// to either all directories ("*") or any specific directory referenced in the ACL.
func (a *ACL) MayAccessAny(clientIP netip.Addr) bool {
	if a == nil {
		return true
	}
	if !clientIP.IsValid() {
		return false
	}
	if a.Eval(clientIP, "*") >= AccessRO {
		return true
	}
	for _, id := range a.specificDirs {
		if a.Eval(clientIP, id) >= AccessRO {
			return true
		}
	}
	return false
}

// RootSummary computes whether clientIP can read (mount/list) the share root "/"
// and whether clientIP has write access to at least one accessible directory.
func (a *ACL) RootSummary(clientIP netip.Addr, liveDirIDs []string) (canRead bool, canWrite bool) {
	if a == nil || !clientIP.IsValid() {
		return false, false
	}
	if def := a.Eval(clientIP, "*"); def >= AccessRO {
		canRead = true
		if def == AccessRW {
			canWrite = true
		}
	}
	for _, id := range liveDirIDs {
		lvl := a.Eval(clientIP, id)
		if lvl >= AccessRO {
			canRead = true
		}
		if lvl == AccessRW {
			canWrite = true
		}
	}
	return canRead, canWrite
}

// remoteIP extracts the direct TCP peer IP from r.RemoteAddr (never trusting forwarded headers).
func remoteIP(r *http.Request) (netip.Addr, bool) {
	if r == nil || r.RemoteAddr == "" {
		return netip.Addr{}, false
	}
	raw := strings.TrimSpace(r.RemoteAddr)
	if ap, err := netip.ParseAddrPort(raw); err == nil {
		return ap.Addr().Unmap(), true
	}
	host := raw
	if h, _, err := net.SplitHostPort(raw); err == nil {
		host = h
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}
