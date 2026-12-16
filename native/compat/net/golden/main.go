// Golden generator for native/compat/net: runs every line of cases.txt through the real Go code
// (okdisk/dav ACL, okdisk/server listener/share validation and service.json) and prints one result
// line per case. golden.sh builds it in a scratch module under build/ (replace okdisk => linux/).
// The C side (net_unit.c) prints the same format; run.sh diffs the two.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"strings"

	"okdisk/dav"
	"okdisk/server"
)

const adminPort = 8770

func main() {
	log.SetOutput(io.Discard)
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<24)
	scratch, err := os.MkdirTemp("", "net-golden-")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(scratch)
	n := 0
	for in.Scan() {
		line := in.Text()
		tab := strings.IndexByte(line, '\t')
		kind, payload := line[:tab], line[tab+1:]
		n++
		var out string
		switch kind {
		case "ip":
			var s string
			must(json.Unmarshal([]byte(payload), &s))
			out = ipCase(s)
		case "prefix":
			var s string
			must(json.Unmarshal([]byte(payload), &s))
			p, err := netip.ParsePrefix(s)
			if err != nil {
				out = "err"
			} else {
				out = "ok " + p.Masked().String() + fmt.Sprintf(" 4in6=%v", p.Addr().Is4In6())
			}
		case "acl":
			out = aclCase(payload)
		case "listener", "listener_raw":
			raw := payload
			if kind == "listener_raw" {
				must(json.Unmarshal([]byte(payload), &raw))
			}
			m := decodeUseNumber(raw)
			cfg, lerr := server.ValidateListenerMap(m, adminPort)
			if lerr != nil {
				out = "err " + lerr.Code + " " + lerr.Message
			} else {
				out = "ok " + marshal(cfg)
			}
		case "share":
			m := decodeUseNumber(payload)
			cfg, lerr := server.ValidateShareMap(m, adminPort)
			if lerr != nil {
				out = "err " + lerr.Code + " " + lerr.Message
			} else {
				out = "ok " + marshal(cfg)
			}
		case "load":
			out = loadCase(filepath.Join(scratch, fmt.Sprint(n)), payload)
		default:
			panic("unknown case " + kind)
		}
		fmt.Printf("%d %s %s\n", n, kind, out)
	}
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func marshal(v any) string {
	b, err := json.Marshal(v)
	must(err)
	return string(b)
}

func decodeUseNumber(s string) map[string]any {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var m map[string]any
	must(dec.Decode(&m))
	return m
}

func ipCase(s string) string {
	a, err := netip.ParseAddr(s)
	if err != nil {
		return "err"
	}
	u := a.Unmap()
	return fmt.Sprintf("ok %s unmap=%s lo=%v unspec=%v 4in6=%v", a.String(), u.String(), u.IsLoopback(), u.IsUnspecified(), a.Is4In6())
}

func aclCase(payload string) string {
	var c struct {
		Rules   []dav.ACLRule `json:"rules"`
		Queries [][2]string   `json:"queries"`
		Live    []string      `json:"live"`
	}
	must(json.Unmarshal([]byte(payload), &c))
	acl, err := dav.ParseACL(c.Rules)
	if err != nil {
		return "err " + err.Error()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "ok len=%d write=%v rules=%s", acl.Len(), acl.HasAnyWrite(), marshal(acl.Rules()))
	for _, q := range c.Queries {
		ip := netip.MustParseAddr(q[0])
		r, w := acl.RootSummary(ip, c.Live)
		fmt.Fprintf(&b, " | %s %s=%s may=%v root=%v,%v", q[0], q[1], acl.Eval(ip, q[1]), acl.MayAccessAny(ip), r, w)
	}
	return b.String()
}

func loadCase(dir, payload string) string {
	var c struct {
		Text        string         `json:"text"`
		Token       bool           `json:"token"`
		Missing     bool           `json:"missing"`
		SetListener map[string]any `json:"set_listener"`
		SetShare    map[string]any `json:"set_share"`
	}
	dec := json.NewDecoder(strings.NewReader(payload))
	dec.UseNumber()
	must(dec.Decode(&c))
	must(os.MkdirAll(dir, 0o700))
	path := filepath.Join(dir, "service.json")
	if !c.Missing {
		must(os.WriteFile(path, []byte(c.Text), 0o600))
	}
	if c.Token {
		must(os.WriteFile(filepath.Join(dir, "admin.token"), []byte("t"), 0o600))
	}
	cfg, err := server.NewServiceConfig(dir)
	if err != nil {
		return "err"
	}
	var b strings.Builder
	extra := ""
	if c.SetListener != nil {
		lc, lerr := server.ValidateListenerMap(c.SetListener, adminPort)
		must(errOf(lerr))
		must(cfg.SetListener(lc))
		extra = " set_listener"
	}
	if c.SetShare != nil {
		sc, lerr := server.ValidateShareMap(c.SetShare, adminPort)
		must(errOf(lerr))
		must(cfg.SetShare(sc))
		extra += " set_share"
	}
	file, ferr := os.ReadFile(path)
	fileText := "<missing>"
	if ferr == nil {
		fileText = string(file)
	}
	_, tokErr := os.Lstat(filepath.Join(dir, "admin.token"))
	fmt.Fprintf(&b, "ok%s token=%v migration_error=%v notice=%s listener=%s share=%s file=%s", extra, tokErr == nil,
		cfg.MigrationError != "", marshal(cfg.Notice()), marshal(cfg.Listener()), marshal(cfg.Share()), marshal(fileText))
	return b.String()
}

func errOf(l *server.ListenerError) error {
	if l == nil {
		return nil
	}
	return l
}

