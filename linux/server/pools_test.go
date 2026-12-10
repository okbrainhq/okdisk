package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"okdisk/pool"
)

// poolRig is a daemon with two registered stores and the user listener on. The stores share the
// temp filesystem, so pools are created with the distinct-filesystem rule relaxed unless a test
// asks for the strict rule.
type poolRig struct {
	*testRig
	idA, idB string
	userBase string
}

func newPoolRig(t *testing.T) *poolRig {
	t.Helper()
	rig := newTestRig(t)
	rig.svc.Pools.allowSharedFS = true
	p := &poolRig{testRig: rig}
	p.idA = p.register(rig.storeA)
	p.idB = p.register(rig.storeB)
	port := freePort(t)
	if st, res := rig.adminJSON("PUT", "/api/listener", map[string]any{
		"enabled": true, "host": "127.0.0.1", "port": port, "max_upload_bytes": 16 << 20, "allowed_hosts": []string{},
	}); st != 200 {
		t.Fatalf("enable listener: %d %v", st, res)
	}
	p.userBase = fmt.Sprintf("http://127.0.0.1:%d", port)
	return p
}

func (p *poolRig) register(path string) string {
	p.t.Helper()
	st, res := p.adminJSON("POST", "/api/stores", map[string]any{"path": path})
	if st != 200 {
		p.t.Fatalf("register %s: %d %v", path, st, res)
	}
	return res["id"].(string)
}

// userJSON calls the user API; adminFiles the admin mirror of the same routes.
func (p *poolRig) userJSON(method, path string, payload any) (int, map[string]any, map[string][]string) {
	return p.jsonCall(method, p.userBase+path, payload, nil)
}

func (p *poolRig) adminFiles(method, path string, payload any) (int, map[string]any, map[string][]string) {
	return p.jsonCall(method, p.adminBase+FilesPrefix+path, payload, map[string]string{"X-OKDisk-Admin": "1"})
}

func (p *poolRig) jsonCall(method, url string, payload any, hdrs map[string]string) (int, map[string]any, map[string][]string) {
	p.t.Helper()
	headers := map[string]string{}
	for k, v := range hdrs {
		headers[k] = v
	}
	var body []byte
	if payload != nil {
		var err error
		if body, err = json.Marshal(payload); err != nil {
			p.t.Fatal(err)
		}
		headers["Content-Type"] = "application/json"
	}
	resp, raw := p.doReq(method, url, body, headers)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out, resp.Header
}

// cli runs okdiskctl directly, the way an operator would.
func (p *poolRig) cli(command string, args ...string) map[string]any {
	p.t.Helper()
	res, err := p.svc.Cli.Run(command, args...)
	if err != nil {
		p.t.Fatalf("okdiskctl %s %v: %v", command, args, err)
	}
	return res
}

func (p *poolRig) createPool(name string) (string, map[string]any) {
	p.t.Helper()
	st, res, _ := p.userJSON("POST", "/v1/dirs", map[string]any{"name": name, "mode": "shared"})
	if st != 201 {
		p.t.Fatalf("create shared directory %q: %d %v", name, st, res)
	}
	return res["id"].(string), res
}

// members returns the registry's members of a pool, in seq order.
func (p *poolRig) members(poolID string) []pool.Member {
	p.t.Helper()
	reg, err := p.svc.Pools.Store().Snapshot()
	if err != nil {
		p.t.Fatal(err)
	}
	pl := reg.Pool(poolID)
	if pl == nil {
		p.t.Fatalf("pool %s is not in the registry", poolID)
	}
	return pool.ActiveMembers(pl.Members)
}

// seed writes content straight into a member directory with okdiskctl. Phase 1 serves pools
// read-only, so this stands in for the upload path that does not exist yet.
func (p *poolRig) seed(dirID, path, content string) {
	p.t.Helper()
	src := filepath.Join(p.root, "seed.tmp")
	if err := os.WriteFile(src, []byte(content), 0o600); err != nil {
		p.t.Fatal(err)
	}
	p.cli("put", dirID, path, src)
}

// catalogDirs returns the live directories of the catalog by name, as the core reports them.
func (p *poolRig) catalogDirs() map[string]map[string]any {
	p.t.Helper()
	out := map[string]map[string]any{}
	for _, d := range asObjects(p.cli("status")["dirs"]) {
		out[d["name"].(string)] = d
	}
	return out
}

func dirNames(doc map[string]any) []string {
	var names []string
	for _, d := range asObjects(doc["dirs"]) {
		names = append(names, d["name"].(string))
	}
	return names
}

func dirByName(doc map[string]any, name string) map[string]any {
	for _, d := range asObjects(doc["dirs"]) {
		if d["name"] == name {
			return d
		}
	}
	return nil
}

func warningCodes(res map[string]any) string {
	var codes []string
	for _, w := range asObjects(res["warnings"]) {
		codes = append(codes, w["code"].(string))
	}
	sort.Strings(codes)
	return strings.Join(codes, ",")
}

func TestPoolCreateListAndHideMembersOnBothAPIs(t *testing.T) {
	p := newPoolRig(t)

	// A plain replicated directory first: it must look exactly as it always did.
	st, docs, _ := p.userJSON("POST", "/v1/dirs", map[string]any{"name": "docs", "replicas": 2})
	if st != 201 {
		t.Fatalf("create docs: %d %v", st, docs)
	}
	docsID := docs["id"].(string)

	// Create a shared directory on the user API (stores default to all online stores).
	rawID, created := p.createPool("raw")
	if !coreIDRe.MatchString(rawID) || created["mode"] != "shared" || created["replicas"] != float64(1) ||
		created["members"] != float64(2) || created["state"] != "ok" || created["name"] != "raw" {
		t.Fatalf("create response: %v", created)
	}
	if got := warningCodes(created); got != "no_redundancy,stores_share_filesystem,stores_share_filesystem" {
		t.Fatalf("create warnings: %q (%v)", got, created["warnings"])
	}
	if stores := asStrings(created["stores"]); len(stores) != 2 || stores[0] != p.idA || stores[1] != p.idB {
		t.Fatalf("create stores: %v", created["stores"])
	}

	// One pinned R=1 member per store, named by the reserved scheme, and a registry entry.
	members := p.members(rawID)
	if len(members) != 2 || members[0].Seq != 1 || members[1].Seq != 2 {
		t.Fatalf("registry members: %+v", members)
	}
	catalog := p.catalogDirs()
	for i, m := range members {
		name, _ := pool.MemberDirName(rawID, m.Seq, "raw")
		d := catalog[name]
		if d == nil || d["id"] != m.DirID || d["replicas"] != json.Number("1") {
			t.Fatalf("member %d in the catalog: %v", m.Seq, d)
		}
		if stores := asStrings(d["stores"]); len(stores) != 1 || stores[0] != []string{p.idA, p.idB}[i] {
			t.Fatalf("member %d is not pinned to its store: %v", m.Seq, d["stores"])
		}
	}
	raw, err := os.ReadFile(filepath.Join(p.svcDir, pool.RegistryFileName))
	if err != nil || !bytes.Contains(raw, []byte(rawID)) || !bytes.Contains(raw, []byte(`"reserve_bytes": 1073741824`)) {
		t.Fatalf("pools.json: %v\n%s", err, raw)
	}

	// GET /v1/dirs on both surfaces: the pool once, no member, the plain directory unchanged.
	for surface, call := range map[string]func(string, string, any) (int, map[string]any, map[string][]string){"user": p.userJSON, "admin": p.adminFiles} {
		st, list, _ := call("GET", "/v1/dirs", nil)
		if st != 200 || strings.Join(dirNames(list), ",") != "docs,raw" {
			t.Fatalf("%s dir list: %d %v", surface, st, list)
		}
		body, _ := json.Marshal(list)
		for _, m := range members {
			if bytes.Contains(body, []byte(m.DirID)) || bytes.Contains(body, []byte("okdisk-pool")) {
				t.Fatalf("%s dir list leaks a member: %s", surface, body)
			}
		}
		plain := dirByName(list, "docs")
		if len(plain) != len(dirFields) || plain["id"] != docsID || plain["replicas"] != float64(2) || plain["state"] != "ok" || plain["latest_unknown"] != false {
			t.Fatalf("%s: the plain directory entry changed: %v", surface, plain)
		}
		shared := dirByName(list, "raw")
		if shared["id"] != rawID || shared["mode"] != "shared" || shared["replicas"] != float64(1) ||
			shared["members"] != float64(2) || shared["state"] != "ok" {
			t.Fatalf("%s: shared directory entry: %v", surface, shared)
		}
	}

	// Admin status: pool in dirs, members only under pool_members.
	st, status := p.adminJSON("GET", "/api/status", nil)
	if st != 200 {
		t.Fatalf("status: %d", st)
	}
	core := status["core"].(map[string]any)
	if strings.Join(dirNames(core), ",") != "docs,raw" {
		t.Fatalf("status dirs: %v", core["dirs"])
	}
	shared := dirByName(core, "raw")
	if shared["mode"] != "shared" || shared["members"] != float64(2) || shared["stores_online"] != float64(2) ||
		strings.Join(asStrings(shared["stores"]), ",") != p.idA+","+p.idB || shared["state"] != "ok" {
		t.Fatalf("status pool entry: %v", shared)
	}
	if plain := dirByName(core, "docs"); plain["id"] != docsID || plain["mode"] != nil || plain["epoch"] == nil {
		t.Fatalf("status plain entry changed: %v", plain)
	}
	pm := asObjects(core["pool_members"])
	if len(pm) != 2 || pm[0]["pool"] != rawID || pm[0]["seq"] != float64(1) || pm[1]["seq"] != float64(2) ||
		pm[0]["id"] != members[0].DirID || pm[0]["where"] != "live" || pm[0]["pool_name"] != "raw" {
		t.Fatalf("status pool_members: %v", pm)
	}
	if reg := status["service"].(map[string]any)["pool_registry"].(map[string]any); reg["loaded"] != true {
		t.Fatalf("status pool_registry: %v", reg)
	}

	// Insights: the pool once, as the sum of its members.
	p.seed(members[0].DirID, "shoot-a/IMG_1.CR3", strings.Repeat("a", 3000))
	p.seed(members[1].DirID, "shoot-a/IMG_2.CR3", strings.Repeat("b", 2000))
	p.seed(members[1].DirID, "shoot-b/IMG_9.CR3", strings.Repeat("c", 500))
	st, ins := p.adminJSON("GET", "/api/insights", nil)
	if st != 200 {
		t.Fatalf("insights: %d", st)
	}
	icore := ins["core"].(map[string]any)
	if strings.Join(dirNames(icore), ",") != "raw,docs" {
		t.Fatalf("insights dirs (largest first): %v", dirNames(icore))
	}
	ipool := dirByName(icore, "raw")
	if ipool["id"] != rawID || ipool["mode"] != "shared" || ipool["replicas"] != float64(1) || ipool["members"] != float64(2) ||
		ipool["size_bytes"] != float64(5500) || ipool["replicated_bytes"] != float64(5500) || ipool["file_count"] != float64(3) ||
		ipool["state"] != "ok" || len(asStrings(ipool["stores"])) != 2 {
		t.Fatalf("insights pool entry: %v", ipool)
	}
	tops := asObjects(ipool["top_entries"])
	if len(tops) != 2 || tops[0]["name"] != "shoot-a" || tops[0]["size_bytes"] != float64(5000) || tops[0]["file_count"] != float64(2) {
		t.Fatalf("insights top entries are not merged across members: %v", tops)
	}
	if lf := asObjects(ipool["largest_files"]); len(lf) != 3 || lf[0]["path"] != "shoot-a/IMG_1.CR3" {
		t.Fatalf("insights largest files of the pool: %v", lf)
	}
	for _, s := range asObjects(icore["stores"]) {
		sd := asObjects(s["dirs"])
		if len(sd) != 2 || s["dir_count"] != float64(2) {
			t.Fatalf("insights store dirs: %v", s["dirs"])
		}
		for _, d := range sd {
			if d["name"] != "raw" && d["name"] != "docs" {
				t.Fatalf("insights store lists a member: %v", d)
			}
			if d["name"] == "raw" && (d["id"] != rawID || d["mode"] != "shared") {
				t.Fatalf("insights store pool entry: %v", d)
			}
		}
	}
	for _, f := range asObjects(icore["largest_files"]) {
		if f["dir_id"] != rawID || f["dir_name"] != "raw" {
			t.Fatalf("insights largest file names a member: %v", f)
		}
	}
	if sum := icore["summary"].(map[string]any); sum["dir_count"] != float64(2) || sum["total_live_bytes"] != float64(5500) {
		t.Fatalf("insights summary: %v", sum)
	}
	ibody, _ := json.Marshal(ins)
	if bytes.Contains(ibody, []byte("okdisk-pool")) || bytes.Contains(ibody, []byte(members[0].DirID)) {
		t.Fatalf("insights leak a member: %s", ibody)
	}

	// Create on the admin API with explicit stores.
	st, raw2 := p.adminJSON("POST", "/api/dirs", map[string]any{"name": "raw2", "mode": "shared", "stores": []string{p.idB, p.idA}})
	if st != 200 || raw2["mode"] != "shared" || strings.Join(asStrings(raw2["stores"]), ",") != p.idB+","+p.idA {
		t.Fatalf("admin create: %d %v", st, raw2)
	}
	if ms := p.members(raw2["id"].(string)); len(ms) != 2 {
		t.Fatalf("admin-created pool members: %+v", ms)
	}
	if name, _ := pool.MemberDirName(raw2["id"].(string), 1, "raw2"); strings.Join(asStrings(p.catalogDirs()[name]["stores"]), ",") != p.idB {
		t.Fatal("explicit stores are not honoured in order")
	}

	// One namespace for pool names and plain directory names, checked on creation and rename.
	clashes := []struct {
		what string
		st   int
		res  map[string]any
	}{}
	add := func(what string, st int, res map[string]any) {
		clashes = append(clashes, struct {
			what string
			st   int
			res  map[string]any
		}{what, st, res})
	}
	st, res, _ := p.userJSON("POST", "/v1/dirs", map[string]any{"name": "raw", "mode": "shared"})
	add("second pool named raw", st, res)
	st, res, _ = p.userJSON("POST", "/v1/dirs", map[string]any{"name": "docs", "mode": "shared"})
	add("pool named like a plain directory", st, res)
	st, res, _ = p.userJSON("POST", "/v1/dirs", map[string]any{"name": "raw", "replicas": 1})
	add("plain directory named like a pool (user API)", st, res)
	st, res = p.adminJSON("POST", "/api/dirs", map[string]any{"name": "raw", "replicas": 1})
	add("plain directory named like a pool (admin API)", st, res)
	st, res, _ = p.userJSON("PATCH", "/v1/dirs/"+docsID, map[string]any{"name": "raw"})
	add("plain directory renamed to a pool name", st, res)
	for _, c := range clashes {
		if c.st != 409 || c.res["error"] != "exists" {
			t.Fatalf("%s: %d %v, want 409 exists", c.what, c.st, c.res)
		}
	}

	// Bad create requests.
	stranger := strings.Repeat("ab", 16)
	bad := []struct {
		body map[string]any
		st   int
		code string
	}{
		{map[string]any{"name": "x", "mode": "striped"}, 400, "invalid_argument"},
		{map[string]any{"name": "x", "mode": "shared", "replicas": 2}, 400, "invalid_argument"},
		{map[string]any{"name": "x", "replicas": 2, "stores": []string{p.idA, p.idB}}, 400, "invalid_argument"},
		{map[string]any{"name": "x", "mode": "shared", "stores": []string{p.idA}}, 400, "invalid_argument"},
		{map[string]any{"name": "x", "mode": "shared", "stores": []string{p.idA, p.idA}}, 400, "invalid_argument"},
		{map[string]any{"name": "x", "mode": "shared", "stores": []string{p.idA, "nope"}}, 400, "invalid_argument"},
		{map[string]any{"name": "x", "mode": "shared", "stores": "all"}, 400, "invalid_argument"},
		{map[string]any{"name": "x", "mode": "shared", "stores": []string{p.idA, stranger}}, 404, "not_found"},
		{map[string]any{"name": "a/b", "mode": "shared"}, 400, "invalid_argument"},
		{map[string]any{"name": "-x", "mode": "shared"}, 400, "invalid_argument"},
		{map[string]any{"name": strings.Repeat("n", 181), "mode": "shared"}, 400, "invalid_argument"},
		{map[string]any{"mode": "shared"}, 400, "invalid_argument"},
	}
	for _, c := range bad {
		st, res, _ := p.userJSON("POST", "/v1/dirs", c.body)
		if st != c.st || res["error"] != c.code {
			t.Fatalf("create %v: %d %v, want %d %s", c.body, st, res, c.st, c.code)
		}
		if st, res := p.adminJSON("POST", "/api/dirs", c.body); st != c.st || res["error"] != c.code {
			t.Fatalf("admin create %v: %d %v, want %d %s", c.body, st, res, c.st, c.code)
		}
	}
	if got := len(p.catalogDirs()); got != 5 { // docs + 2 members of raw + 2 members of raw2
		t.Fatalf("a refused create left something behind: %d live directories", got)
	}

	// A member directory id is not addressable on the files routes, whatever the method.
	for _, m := range members {
		for _, call := range []func(string, string, any) (int, map[string]any, map[string][]string){p.userJSON, p.adminFiles} {
			for _, req := range [][2]string{{"GET", "/browse"}, {"GET", "/files"}, {"GET", "/files/shoot-a/IMG_1.CR3"}, {"GET", "/capacity"}, {"DELETE", ""}, {"DELETE", "/files/shoot-a/IMG_1.CR3"}} {
				if st, res, _ := call(req[0], "/v1/dirs/"+m.DirID+req[1], nil); st != 404 || res["error"] != "not_found" {
					t.Fatalf("%s member%s: %d %v, want 404", req[0], req[1], st, res)
				}
			}
			if st, res, _ := call("PATCH", "/v1/dirs/"+m.DirID, map[string]any{"name": "stolen"}); st != 404 {
				t.Fatalf("rename of a member: %d %v", st, res)
			}
			if st, res, _ := call("POST", "/v1/dirs/"+m.DirID+"/folders", map[string]any{"path": "x"}); st != 404 {
				t.Fatalf("folder-create in a member: %d %v", st, res)
			}
		}
		resp, body := p.doReq("PUT", p.userBase+"/v1/dirs/"+m.DirID+"/files/direct.bin", []byte("x"), nil)
		if resp.StatusCode != 404 {
			t.Fatalf("upload into a member: %d %s", resp.StatusCode, body)
		}
	}
	if files := asObjects(p.cli("list", members[0].DirID)["files"]); len(files) != 1 {
		t.Fatalf("member 1 changed: %v", files)
	}

	// A directory with the reserved name that the registry does not list (a member left behind
	// by a failed roll-back, or made by hand) is just as hidden and just as unaddressable.
	orphanName, _ := pool.MemberDirName(rawID, 9, "raw")
	orphan := p.cli("mkdir", orphanName, "1", p.idA)["id"].(string)
	for _, call := range []func(string, string, any) (int, map[string]any, map[string][]string){p.userJSON, p.adminFiles} {
		for _, req := range [][2]string{{"GET", "/browse"}, {"GET", "/files"}, {"DELETE", ""}, {"DELETE", "/files/x.bin"}} {
			if st, res, _ := call(req[0], "/v1/dirs/"+orphan+req[1], nil); st != 404 || res["error"] != "not_found" {
				t.Fatalf("%s unregistered member%s: %d %v, want 404", req[0], req[1], st, res)
			}
		}
		if st, res, _ := call("POST", "/v1/dirs/"+orphan+"/folders", map[string]any{"path": "x"}); st != 404 {
			t.Fatalf("folder-create in an unregistered member: %d %v", st, res)
		}
	}
	for _, urlBase := range []string{p.userBase, p.adminBase + FilesPrefix} {
		resp, body := p.doReq("PUT", urlBase+"/v1/dirs/"+orphan+"/files/direct.bin", []byte("x"), map[string]string{"X-OKDisk-Admin": "1"})
		if resp.StatusCode != 404 {
			t.Fatalf("upload into an unregistered member: %d %s", resp.StatusCode, body)
		}
	}
	if files := asObjects(p.cli("list", orphan)["files"]); len(files) != 0 || p.catalogDirs()[orphanName] == nil {
		t.Fatalf("the unregistered member was written to or removed: %v", files)
	}
	if st, list, _ := p.userJSON("GET", "/v1/dirs", nil); st != 200 || strings.Join(dirNames(list), ",") != "docs,raw,raw2" {
		t.Fatalf("dir list with an unregistered member: %d %v", st, dirNames(list))
	}
	_, status = p.adminJSON("GET", "/api/status", nil)
	found := false
	for _, m := range asObjects(status["core"].(map[string]any)["pool_members"]) {
		if m["id"] == orphan {
			found = m["unregistered"] == true && m["seq"] == float64(9) && m["pool"] == rawID
		}
	}
	if !found {
		t.Fatalf("the unregistered member is not reported to the admin: %v", status["core"].(map[string]any)["pool_members"])
	}
	// A plain directory id and an unknown id still go to the core.
	if st, res, _ := p.userJSON("GET", "/v1/dirs/"+docsID+"/browse", nil); st != 200 {
		t.Fatalf("plain browse: %d %v", st, res)
	}
	if st, res, _ := p.userJSON("GET", "/v1/dirs/"+strings.Repeat("0f", 16)+"/browse", nil); st != 404 || res["error"] != "not_found" {
		t.Fatalf("unknown directory id: %d %v", st, res)
	}
}

func TestPoolReservedNamesAreRefused(t *testing.T) {
	p := newPoolRig(t)
	st, docs, _ := p.userJSON("POST", "/v1/dirs", map[string]any{"name": "docs", "replicas": 1})
	if st != 201 {
		t.Fatalf("create docs: %d %v", st, docs)
	}
	docsID := docs["id"].(string)
	for _, name := range []string{".okdisk-pool/x", ".okdisk-pool/" + strings.Repeat("ab", 16) + "/1/raw", ".okdisk-pool/"} {
		for what, call := range map[string]func() (int, map[string]any){
			"handleMkdir (user)": func() (int, map[string]any) {
				s, r, _ := p.userJSON("POST", "/v1/dirs", map[string]any{"name": name, "replicas": 1})
				return s, r
			},
			"handleMkdir (admin)": func() (int, map[string]any) {
				s, r, _ := p.adminFiles("POST", "/v1/dirs", map[string]any{"name": name, "replicas": 1})
				return s, r
			},
			"apiMkdir": func() (int, map[string]any) {
				return p.adminJSON("POST", "/api/dirs", map[string]any{"name": name, "replicas": 1})
			},
			"handleRenameDir": func() (int, map[string]any) {
				s, r, _ := p.userJSON("PATCH", "/v1/dirs/"+docsID, map[string]any{"name": name})
				return s, r
			},
			"handleRenameDir (admin)": func() (int, map[string]any) {
				s, r, _ := p.adminFiles("PATCH", "/v1/dirs/"+docsID, map[string]any{"name": name})
				return s, r
			},
		} {
			st, res := call()
			if st != 400 || res["error"] != "invalid_argument" || !strings.Contains(fmt.Sprint(res["message"]), "reserved") {
				t.Fatalf("%s with %q: %d %v, want 400 naming the reserved prefix", what, name, st, res)
			}
		}
	}
	if dirs := p.catalogDirs(); len(dirs) != 1 || dirs["docs"] == nil {
		t.Fatalf("a reserved name got through: %v", dirs)
	}
	// Names that merely look similar are ordinary names.
	if st, res, _ := p.userJSON("POST", "/v1/dirs", map[string]any{"name": ".okdisk-pool", "replicas": 1}); st != 201 {
		t.Fatalf("a name without the reserved prefix must be accepted: %d %v", st, res)
	}
}

func devOf(t *testing.T, path string) uint64 {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		t.Fatal(err)
	}
	return uint64(st.Dev)
}

func TestPoolCreateNeedsTwoFilesystems(t *testing.T) {
	p := newPoolRig(t)
	p.svc.Pools.allowSharedFS = false // the production rule

	// Both stores are on the temp filesystem: refused, and nothing is created.
	for _, body := range []map[string]any{
		{"name": "raw", "mode": "shared"},
		{"name": "raw", "mode": "shared", "stores": []string{p.idA, p.idB}},
	} {
		st, res, hdr := p.userJSON("POST", "/v1/dirs", body)
		if st != 503 || res["error"] != "insufficient_stores" || !strings.Contains(fmt.Sprint(res["message"]), "distinct filesystems") || len(hdr["Retry-After"]) == 0 {
			t.Fatalf("create on one filesystem: %d %v", st, res)
		}
	}
	if len(p.catalogDirs()) != 0 {
		t.Fatal("a refused create left a directory behind")
	}
	if _, err := os.Stat(filepath.Join(p.svcDir, pool.RegistryFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused create wrote the registry: %v", err)
	}

	// With a store on a second filesystem the same request goes through, when this machine has
	// one to offer.
	other := ""
	for _, base := range []string{"/dev/shm", "/var/tmp"} {
		if fi, err := os.Stat(base); err != nil || !fi.IsDir() || devOf(t, base) == devOf(t, p.root) {
			continue
		}
		dir, err := os.MkdirTemp(base, "okdisk-pool-test-")
		if err != nil {
			continue
		}
		other = dir
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		break
	}
	if other == "" {
		t.Log("no second filesystem here: the positive half of the distinct-filesystem rule is covered by pool.ChooseStores tests only")
		return
	}
	storeC := filepath.Join(other, "store-c")
	if err := os.MkdirAll(storeC, 0o700); err != nil {
		t.Fatal(err)
	}
	idC := p.register(storeC)
	// All online stores: two filesystems, and the two stores that share one are pointed out.
	st, res, _ := p.userJSON("POST", "/v1/dirs", map[string]any{"name": "raw", "mode": "shared"})
	if st != 201 || res["members"] != float64(3) || warningCodes(res) != "no_redundancy,stores_share_filesystem,stores_share_filesystem" {
		t.Fatalf("create over two filesystems: %d %v", st, res)
	}
	// Two stores on two filesystems. Store A still shares its filesystem with a store outside
	// the pool, which the core's shares_filesystem flag reports: one warning, none for store C.
	st, res, _ = p.userJSON("POST", "/v1/dirs", map[string]any{"name": "raw2", "mode": "shared", "stores": []string{p.idA, idC}})
	if st != 201 || res["members"] != float64(2) || warningCodes(res) != "no_redundancy,stores_share_filesystem" {
		t.Fatalf("create over two stores on two filesystems: %d %v", st, res)
	}
	for _, w := range asObjects(res["warnings"]) {
		if w["code"] == "stores_share_filesystem" && !strings.Contains(fmt.Sprint(w["message"]), p.idA) {
			t.Fatalf("the filesystem warning names the wrong store: %v", w)
		}
	}
	// Two stores on the same filesystem stay refused even though a third filesystem exists.
	st, res, _ = p.userJSON("POST", "/v1/dirs", map[string]any{"name": "raw3", "mode": "shared", "stores": []string{p.idA, p.idB}})
	if st != 503 || res["error"] != "insufficient_stores" {
		t.Fatalf("create on one filesystem next to another: %d %v", st, res)
	}
}

// failingOps fails CreateMember from the nth call on, without touching the core for that call.
type failingOps struct {
	pool.MemberOps
	failFrom int
	calls    int
	created  []string
}

func (f *failingOps) CreateMember(ctx context.Context, name, storeID string) (string, error) {
	f.calls++
	if f.calls >= f.failFrom {
		return "", &CliError{Code: "io_error", Msg: "injected mkdir failure"}
	}
	id, err := f.MemberOps.CreateMember(ctx, name, storeID)
	if err == nil {
		f.created = append(f.created, id)
	}
	return id, err
}

func TestPoolCreateRollsBackWhenAMemberMkdirFails(t *testing.T) {
	p := newPoolRig(t)
	idC := p.register(func() string {
		c := filepath.Join(p.root, "store-c")
		if err := os.MkdirAll(c, 0o700); err != nil {
			t.Fatal(err)
		}
		return c
	}())
	_ = idC
	real := p.svc.Pools.ops
	inject := &failingOps{MemberOps: real, failFrom: 3}
	p.svc.Pools.ops = inject

	// Members 1 and 2 are really created, the third mkdir fails.
	st, res, _ := p.userJSON("POST", "/v1/dirs", map[string]any{"name": "raw", "mode": "shared"})
	if st != 500 || res["error"] != "io_error" || res["rolled_back"] != true ||
		!strings.Contains(fmt.Sprint(res["message"]), "injected mkdir failure") {
		t.Fatalf("failed create: %d %v", st, res)
	}
	if fm, _ := res["failed_member"].(map[string]any); fm["seq"] != float64(3) || fm["store"] != idC {
		t.Fatalf("failed member: %v", res["failed_member"])
	}
	if len(inject.created) != 2 {
		t.Fatalf("the first two members should have been created for real: %v", inject.created)
	}
	// dir-delete + trash-purge: no live member, nothing in the bin, both recorded as purged.
	status := p.cli("status")
	if dirs := asObjects(status["dirs"]); len(dirs) != 0 {
		t.Fatalf("live directories after the roll-back: %v", dirs)
	}
	if binned := asObjects(status["trashed_dirs"]); len(binned) != 0 {
		t.Fatalf("members left in the bin: %v", binned)
	}
	purged := map[string]bool{}
	for _, d := range asObjects(status["purged_dirs"]) {
		purged[d["id"].(string)] = true
	}
	for _, id := range inject.created {
		if !purged[id] {
			t.Fatalf("member %s was not purged: %v", id, status["purged_dirs"])
		}
	}
	// The registry was never written and no pool is listed.
	if _, err := os.Stat(filepath.Join(p.svcDir, pool.RegistryFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the registry was written for a failed create: %v", err)
	}
	if reg, _ := p.svc.Pools.Store().Snapshot(); len(reg.Pools) != 0 {
		t.Fatalf("registry after a failed create: %+v", reg.Pools)
	}
	if st, list, _ := p.userJSON("GET", "/v1/dirs", nil); st != 200 || len(asObjects(list["dirs"])) != 0 {
		t.Fatalf("dir list after a failed create: %d %v", st, list)
	}
	// The admin status hides the purged members as well.
	_, adminStatus := p.adminJSON("GET", "/api/status", nil)
	acore := adminStatus["core"].(map[string]any)
	if len(asObjects(acore["purged_dirs"])) != 0 || len(asObjects(acore["pool_members"])) != 2 {
		t.Fatalf("admin status after the roll-back: purged=%v members=%v", acore["purged_dirs"], acore["pool_members"])
	}

	// A registry that cannot be written rolls every member back too.
	p.svc.Pools.ops = real
	goodStore := p.svc.Pools.store
	broken := pool.NewStore(goodStore.Path(), func(string, []byte, os.FileMode) error { return errors.New("injected write failure") })
	if err := broken.Load(); err != nil {
		t.Fatal(err)
	}
	p.svc.Pools.store = broken
	st, res, _ = p.userJSON("POST", "/v1/dirs", map[string]any{"name": "raw", "mode": "shared"})
	if st != 500 || res["rolled_back"] != true || !strings.Contains(fmt.Sprint(res["message"]), "injected write failure") {
		t.Fatalf("create with a failing registry write: %d %v", st, res)
	}
	if dirs := p.catalogDirs(); len(dirs) != 0 {
		t.Fatalf("members survived a failed registry write: %v", dirs)
	}
	p.svc.Pools.store = goodStore

	// Nothing is burnt: the same name can be created afterwards.
	id, _ := p.createPool("raw")
	if ms := p.members(id); len(ms) != 3 {
		t.Fatalf("members after the retry: %+v", ms)
	}
	if st, list, _ := p.userJSON("GET", "/v1/dirs", nil); st != 200 || strings.Join(dirNames(list), ",") != "raw" {
		t.Fatalf("dir list after the retry: %v", list)
	}
}

// seedPool creates a pool and the layout the serving tests share.
func seedPool(p *poolRig) (string, []pool.Member) {
	id, _ := p.createPool("raw")
	ms := p.members(id)
	p.seed(ms[0].DirID, "shoot-a/IMG_1.CR3", "one:shoot-a/IMG_1.CR3")
	p.seed(ms[0].DirID, "root.txt", "one:root.txt")
	p.cli("folder-create", ms[1].DirID, "empty", "-1:-1:1700000000000000000")
	// One file with a modification time, the way an upload with attributes stores it.
	src := filepath.Join(p.root, "seed-attrs.tmp")
	if err := os.WriteFile(src, []byte("two:shoot-a/IMG_2.CR3"), 0o600); err != nil {
		p.t.Fatal(err)
	}
	p.cli("folder-create", ms[1].DirID, "shoot-a") // create-with-attrs wants its parent folder
	p.cli("create-with-attrs", ms[1].DirID, "shoot-a/IMG_2.CR3", src, "420:-1:1700000001000000000")
	p.seed(ms[1].DirID, "shoot-b/x.bin", "two:shoot-b/x.bin")
	return id, ms
}

func entrySummary(doc map[string]any) string {
	var parts []string
	for _, e := range asObjects(doc["entries"]) {
		mark := ""
		if e["available"] != true {
			mark = "!"
		}
		parts = append(parts, fmt.Sprintf("%s:%s%s", e["kind"], e["name"], mark))
	}
	return strings.Join(parts, " ")
}

func TestPoolReadOnlyServingOnUserAndAdminAPI(t *testing.T) {
	p := newPoolRig(t)
	st, docs, _ := p.userJSON("POST", "/v1/dirs", map[string]any{"name": "docs", "replicas": 2})
	if st != 201 {
		t.Fatalf("create docs: %d %v", st, docs)
	}
	docsID := docs["id"].(string)
	rawID, members := seedPool(p)
	base := "/v1/dirs/" + rawID

	for surface, call := range map[string]func(string, string, any) (int, map[string]any, map[string][]string){"user": p.userJSON, "admin": p.adminFiles} {
		// Union listing with merged folders.
		st, root, _ := call("GET", base+"/browse", nil)
		if st != 200 || entrySummary(root) != "folder:empty folder:shoot-a folder:shoot-b file:root.txt" {
			t.Fatalf("%s browse root: %d %v", surface, st, root)
		}
		if root["dir"] != rawID || root["mode"] != "shared" || root["degraded"] != false || root["path"] != "" ||
			len(asObjects(root["unavailable_members"])) != 0 || root["unavailable_members"] == nil {
			t.Fatalf("%s browse top fields: %v", surface, root)
		}
		for _, e := range asObjects(root["entries"]) {
			switch e["name"] {
			case "root.txt":
				if e["size"] != float64(12) || len(fmt.Sprint(e["sha256"])) != 64 || e["path"] != "root.txt" || e["generation"] == nil {
					t.Fatalf("%s file entry: %v", surface, e)
				}
			case "empty":
				attrs, _ := e["attrs"].(map[string]any)
				mtime, _ := attrs["mtime"].(map[string]any)
				if mtime["seconds"] != float64(1700000000) || e["generation"] == nil {
					t.Fatalf("%s explicit folder entry: %v", surface, e)
				}
			}
		}
		st, sub, _ := call("GET", base+"/browse?path=shoot-a", nil)
		if st != 200 || entrySummary(sub) != "file:IMG_1.CR3 file:IMG_2.CR3" || sub["path"] != "shoot-a" {
			t.Fatalf("%s browse shoot-a: %d %v", surface, st, sub)
		}
		if e := asObjects(sub["entries"])[1]; e["path"] != "shoot-a/IMG_2.CR3" {
			t.Fatalf("%s entry path: %v", surface, e)
		}
		if st, res, _ := call("GET", base+"/browse?path=root.txt", nil); st != 400 || res["error"] != "invalid_argument" {
			t.Fatalf("%s browse of a file: %d %v", surface, st, res)
		}
		if st, res, _ := call("GET", base+"/browse?path=nope", nil); st != 404 || res["error"] != "not_found" {
			t.Fatalf("%s browse of a missing folder: %d %v", surface, st, res)
		}

		// The flat file list.
		st, list, _ := call("GET", base+"/files", nil)
		var paths []string
		for _, f := range asObjects(list["files"]) {
			if f["available"] != true || f["sha256"] == nil {
				t.Fatalf("%s list entry: %v", surface, f)
			}
			paths = append(paths, f["path"].(string))
		}
		if st != 200 || strings.Join(paths, ",") != "root.txt,shoot-a/IMG_1.CR3,shoot-a/IMG_2.CR3,shoot-b/x.bin" ||
			list["id"] != rawID || list["name"] != "raw" || list["mode"] != "shared" || list["degraded"] != false {
			t.Fatalf("%s list: %d %v", surface, st, list)
		}

		// Capacity is not offered for a shared directory yet.
		if st, res, _ := call("GET", base+"/capacity", nil); st != 501 || res["error"] != "not_supported" {
			t.Fatalf("%s capacity: %d %v", surface, st, res)
		}
	}

	// Downloads resolve the member and go through the ordinary download handler.
	for _, urlBase := range []string{p.userBase, p.adminBase + FilesPrefix} {
		resp, body := p.doReq("GET", urlBase+base+"/files/root.txt", nil, nil)
		if resp.StatusCode != 200 || string(body) != "one:root.txt" || resp.Header.Get("ETag") == "" || resp.Header.Get("X-Content-SHA256") == "" {
			t.Fatalf("download from member 1: %d %q", resp.StatusCode, body)
		}
		resp, body = p.doReq("GET", urlBase+base+"/files/shoot-a/IMG_2.CR3", nil, nil)
		if resp.StatusCode != 200 || string(body) != "two:shoot-a/IMG_2.CR3" {
			t.Fatalf("download from member 2: %d %q", resp.StatusCode, body)
		}
		resp, body = p.doReq("GET", urlBase+base+"/files/shoot-b/x.bin", nil, map[string]string{"Range": "bytes=4-10"})
		if resp.StatusCode != 206 || string(body) != "shoot-b" || resp.Header.Get("Content-Range") != "bytes 4-10/17" {
			t.Fatalf("range download: %d %q %q", resp.StatusCode, body, resp.Header.Get("Content-Range"))
		}
		for _, path := range []string{"missing.bin", "shoot-a", "root.txt/below"} {
			resp, body = p.doReq("GET", urlBase+base+"/files/"+path, nil, nil)
			if resp.StatusCode != 404 || !bytes.Contains(body, []byte(`"not_found"`)) {
				t.Fatalf("download of %s: %d %s", path, resp.StatusCode, body)
			}
		}
	}

	// Every write is refused, explicitly, on both surfaces, and nothing reaches a member.
	before := fmt.Sprint(p.cli("list", members[0].DirID)["files"], p.cli("list", members[1].DirID)["files"])
	for surface, call := range map[string]func(string, string, any) (int, map[string]any, map[string][]string){"user": p.userJSON, "admin": p.adminFiles} {
		writes := []struct {
			method, path string
			body         any
		}{
			{"PATCH", base, map[string]any{"name": "renamed"}},
			{"DELETE", base, nil},
			{"POST", base + "/folders", map[string]any{"path": "newdir"}},
			{"PATCH", base + "/folders", map[string]any{"path": "shoot-a", "new_path": "shoot-z"}},
			{"DELETE", base + "/folders", map[string]any{"path": "shoot-a"}},
			{"POST", base + "/move", map[string]any{"path": "root.txt", "new_path": "moved.txt"}},
			{"POST", base + "/rmdir", map[string]any{"path": "empty"}},
			{"POST", base + "/attrs", map[string]any{"path": "root.txt", "kind": "file", "attrs": "420:-1:-1"}},
			{"DELETE", base + "/files/root.txt", nil},
		}
		for _, wr := range writes {
			st, res, _ := call(wr.method, wr.path, wr.body)
			if st != 403 || res["error"] != "pool_read_only" || !strings.Contains(fmt.Sprint(res["message"]), "read-only") {
				t.Fatalf("%s %s %s: %d %v, want 403 pool_read_only", surface, wr.method, wr.path, st, res)
			}
		}
	}
	for _, urlBase := range []string{p.userBase, p.adminBase + FilesPrefix} {
		for _, up := range []struct {
			method string
			hdr    map[string]string
		}{
			{"PUT", map[string]string{"X-OKDisk-Admin": "1"}},
			{"PUT", map[string]string{"X-OKDisk-Admin": "1", "If-None-Match": "*"}},
			{"PATCH", map[string]string{"X-OKDisk-Admin": "1", "X-OKDisk-Offset": "0"}},
		} {
			for _, path := range []string{"/files/new.bin", "/files/root.txt", "/files/shoot-a/IMG_3.CR3"} {
				resp, body := p.doReq(up.method, urlBase+base+path, []byte("payload"), up.hdr)
				if resp.StatusCode != 403 || !bytes.Contains(body, []byte(`"pool_read_only"`)) {
					t.Fatalf("%s %s: %d %s, want 403 pool_read_only", up.method, path, resp.StatusCode, body)
				}
			}
		}
	}
	if after := fmt.Sprint(p.cli("list", members[0].DirID)["files"], p.cli("list", members[1].DirID)["files"]); after != before {
		t.Fatalf("a refused write changed a member:\n%s\n%s", before, after)
	}
	if st, list, _ := p.userJSON("GET", "/v1/dirs", nil); st != 200 || strings.Join(dirNames(list), ",") != "docs,raw" {
		t.Fatalf("dir list after the refused writes: %v", list)
	}

	// The replicated directory next to it behaves exactly as before.
	dbase := "/v1/dirs/" + docsID
	resp, body := p.doReq("PUT", p.userBase+dbase+"/files/sub/a.txt", []byte("plain"), nil)
	if resp.StatusCode != 201 {
		t.Fatalf("upload into the plain directory: %d %s", resp.StatusCode, body)
	}
	st, plain, _ := p.userJSON("GET", dbase+"/browse?path=sub", nil)
	entries := asObjects(plain["entries"])
	if st != 200 || len(entries) != 1 || plain["mode"] != nil || plain["unavailable_members"] != nil || plain["guarded_write_limit"] == nil {
		t.Fatalf("plain browse changed: %d %v", st, plain)
	}
	if _, has := entries[0]["available"]; has {
		t.Fatalf("plain browse entries gained a field: %v", entries[0])
	}
	if st, res, _ := p.userJSON("POST", dbase+"/move", map[string]any{"path": "sub/a.txt", "new_path": "b.txt"}); st != 200 {
		t.Fatalf("move in the plain directory: %d %v", st, res)
	}
	if resp, body = p.doReq("GET", p.userBase+dbase+"/files/b.txt", nil, nil); resp.StatusCode != 200 || string(body) != "plain" {
		t.Fatalf("download from the plain directory: %d %q", resp.StatusCode, body)
	}
	if st, capDoc, _ := p.userJSON("GET", dbase+"/capacity", nil); st != 200 || len(capDoc) != 6 {
		t.Fatalf("capacity of the plain directory: %d %v", st, capDoc)
	}
	if st, res, _ := p.userJSON("DELETE", dbase+"/files/b.txt", nil); st != 200 {
		t.Fatalf("delete in the plain directory: %d %v", st, res)
	}
	if st, res, _ := p.userJSON("PATCH", dbase, map[string]any{"name": "documents"}); st != 200 {
		t.Fatalf("rename of the plain directory: %d %v", st, res)
	}
}

func TestPoolWithOneStoreOffline(t *testing.T) {
	p := newPoolRig(t)
	rawID, members := seedPool(p)
	base := "/v1/dirs/" + rawID

	// The WebDAV share of the daemon serves the pool from the same registry.
	sharePort := freePort(t)
	if st, res := p.adminJSON("PUT", "/api/share", map[string]any{
		"enabled": true, "host": "127.0.0.1", "port": sharePort, "writable": true, "backend": "native",
	}); st != 200 {
		t.Fatalf("enable share: %d %v", st, res)
	}
	share := fmt.Sprintf("http://127.0.0.1:%d", sharePort)
	propfind := func(path string) (int, string) {
		resp, body := p.doReq("PROPFIND", share+path, nil, map[string]string{"Depth": "1"})
		return resp.StatusCode, string(body)
	}
	if st, body := propfind("/"); st != 207 || !strings.Contains(body, "<D:href>/raw/</D:href>") || strings.Contains(body, "okdisk-pool") {
		t.Fatalf("share root: %d\n%s", st, body)
	}
	if resp, body := p.doReq("GET", share+"/raw/shoot-b/x.bin", nil, nil); resp.StatusCode != 200 || string(body) != "two:shoot-b/x.bin" {
		t.Fatalf("share GET: %d %q", resp.StatusCode, body)
	}
	if resp, _ := p.doReq("PUT", share+"/raw/new.bin", []byte("x"), nil); resp.StatusCode != 405 {
		t.Fatalf("share PUT into the pool: %d, want 405", resp.StatusCode)
	}

	// Take the store of member 2 away.
	if err := os.Rename(p.storeB, p.storeB+".away"); err != nil {
		t.Fatal(err)
	}

	// The pool is listed as degraded; nothing else about the list changes.
	st, list, _ := p.userJSON("GET", "/v1/dirs", nil)
	if shared := dirByName(list, "raw"); st != 200 || shared["state"] != "degraded" || shared["members"] != float64(2) || shared["mode"] != "shared" {
		t.Fatalf("dir list with a store offline: %d %v", st, list)
	}

	for surface, call := range map[string]func(string, string, any) (int, map[string]any, map[string][]string){"user": p.userJSON, "admin": p.adminFiles} {
		// Listed from the index, flagged per entry, with the missing member named at the top.
		st, root, _ := call("GET", base+"/browse", nil)
		if st != 200 || entrySummary(root) != "folder:empty! folder:shoot-a folder:shoot-b! file:root.txt" || root["degraded"] != true {
			t.Fatalf("%s degraded browse: %d %v", surface, st, root)
		}
		away := asObjects(root["unavailable_members"])
		if len(away) != 1 || away[0]["seq"] != float64(2) || away[0]["store"] != p.idB {
			t.Fatalf("%s unavailable_members: %v", surface, root["unavailable_members"])
		}
		st, sub, _ := call("GET", base+"/browse?path=shoot-a", nil)
		if st != 200 || entrySummary(sub) != "file:IMG_1.CR3 file:IMG_2.CR3!" {
			t.Fatalf("%s degraded browse of shoot-a: %d %v", surface, st, sub)
		}
		for _, e := range asObjects(sub["entries"]) {
			if e["name"] == "IMG_2.CR3" {
				attrs, _ := e["attrs"].(map[string]any)
				mtime, _ := attrs["mtime"].(map[string]any)
				if e["available"] != false || e["size"] != float64(len("two:shoot-a/IMG_2.CR3")) || mtime["seconds"] != float64(1700000001) {
					t.Fatalf("%s offline entry must keep name, size and mtime from the index: %v", surface, e)
				}
			}
			if e["name"] == "IMG_1.CR3" && e["available"] != true {
				t.Fatalf("%s online entry: %v", surface, e)
			}
		}
		st, files, _ := call("GET", base+"/files", nil)
		flagged := map[string]any{}
		for _, f := range asObjects(files["files"]) {
			flagged[f["path"].(string)] = f["available"]
		}
		if st != 200 || files["degraded"] != true || flagged["root.txt"] != true || flagged["shoot-a/IMG_2.CR3"] != false ||
			flagged["shoot-b/x.bin"] != false || len(flagged) != 4 || len(asObjects(files["unavailable_members"])) != 1 {
			t.Fatalf("%s degraded list: %d %v", surface, st, files)
		}
	}

	// Reads of a file on the missing store: 503 with Retry-After. The rest reads normally.
	for _, urlBase := range []string{p.userBase, p.adminBase + FilesPrefix} {
		for _, path := range []string{"/files/shoot-a/IMG_2.CR3", "/files/shoot-b/x.bin"} {
			resp, body := p.doReq("GET", urlBase+base+path, nil, map[string]string{"Range": "bytes=0-3"})
			if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "30" || !bytes.Contains(body, []byte(`"replica_unavailable"`)) {
				t.Fatalf("download of %s with its store offline: %d Retry-After=%q %s", path, resp.StatusCode, resp.Header.Get("Retry-After"), body)
			}
		}
		if resp, body := p.doReq("GET", urlBase+base+"/files/shoot-a/IMG_1.CR3", nil, nil); resp.StatusCode != 200 || string(body) != "one:shoot-a/IMG_1.CR3" {
			t.Fatalf("download from the online member: %d %q", resp.StatusCode, body)
		}
	}

	// The same over WebDAV.
	if st, body := propfind("/raw/shoot-b/"); st != 207 || !strings.Contains(body, "/raw/shoot-b/x.bin</D:href>") ||
		!strings.Contains(body, "<D:getcontentlength>17</D:getcontentlength>") {
		t.Fatalf("share PROPFIND with a store offline: %d\n%s", st, body)
	}
	for _, m := range []string{"GET", "HEAD"} {
		resp, body := p.doReq(m, share+"/raw/shoot-b/x.bin", nil, nil)
		if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "30" || len(body) != 0 {
			t.Fatalf("share %s with a store offline: %d Retry-After=%q", m, resp.StatusCode, resp.Header.Get("Retry-After"))
		}
	}
	if resp, body := p.doReq("GET", share+"/raw/root.txt", nil, nil); resp.StatusCode != 200 || string(body) != "one:root.txt" {
		t.Fatalf("share GET from the online member: %d %q", resp.StatusCode, body)
	}

	// Insights and status keep showing the pool once.
	_, status := p.adminJSON("GET", "/api/status", nil)
	if shared := dirByName(status["core"].(map[string]any), "raw"); shared["state"] != "degraded" || shared["stores_online"] != float64(1) {
		t.Fatalf("status pool entry with a store offline: %v", shared)
	}
	_, ins := p.adminJSON("GET", "/api/insights", nil)
	if shared := dirByName(ins["core"].(map[string]any), "raw"); shared["state"] != "degraded" || shared["file_count"] != float64(4) {
		t.Fatalf("insights pool entry with a store offline: %v", shared)
	}

	// The store returns: everything is served again.
	if err := os.Rename(p.storeB+".away", p.storeB); err != nil {
		t.Fatal(err)
	}
	if resp, body := p.doReq("GET", p.userBase+base+"/files/shoot-b/x.bin", nil, nil); resp.StatusCode != 200 || string(body) != "two:shoot-b/x.bin" {
		t.Fatalf("download after the store returned: %d %q", resp.StatusCode, body)
	}
	if st, root, _ := p.userJSON("GET", base+"/browse", nil); st != 200 || root["degraded"] != false {
		t.Fatalf("browse after the store returned: %d %v", st, root)
	}
	if st, list, _ := p.userJSON("GET", "/v1/dirs", nil); st != 200 || dirByName(list, "raw")["state"] != "ok" {
		t.Fatalf("dir list after the store returned: %v", list)
	}
	_ = members
}

// restart stops the daemon of the rig and starts a new one on the same directories.
func (p *poolRig) restart() {
	p.t.Helper()
	p.admin.CloseNow()
	p.svc.Close()
	cli, err := NewCli(testCLIPath(p.t), p.state, 60*time.Second, 8)
	if err != nil {
		p.t.Fatal(err)
	}
	svc, err := NewService(ServiceOptions{Cli: cli, ServiceDir: p.svcDir, MaxTransfers: 8, MaxTempBytes: 64 << 20, MaxConnections: 64})
	if err != nil {
		p.t.Fatal(err)
	}
	svc.Pools.allowSharedFS = true
	admin, err := NewAdminServer(svc, 0)
	if err != nil {
		svc.Close()
		p.t.Fatal(err)
	}
	admin.Start()
	p.svc, p.admin = svc, admin
	p.adminBase = fmt.Sprintf("http://127.0.0.1:%d", admin.Port())
	p.t.Cleanup(func() {
		admin.CloseNow()
		svc.Close()
	})
}

func TestPoolRegistryLoadedAtStartAndCorruptFileNeverOverwritten(t *testing.T) {
	p := newPoolRig(t)
	if st, res := p.adminJSON("POST", "/api/dirs", map[string]any{"name": "docs", "replicas": 1}); st != 200 {
		t.Fatalf("create docs: %d %v", st, res)
	}
	rawID, members := seedPool(p)
	regPath := filepath.Join(p.svcDir, pool.RegistryFileName)

	// A restart loads the registry: the pool is served again.
	p.restart()
	st, list := p.adminJSON("GET", "/admin/files/v1/dirs", nil)
	if st != 200 || strings.Join(dirNames(list), ",") != "docs,raw" || dirByName(list, "raw")["id"] != rawID {
		t.Fatalf("dir list after a restart: %d %v", st, list)
	}
	if st, root := p.adminJSON("GET", "/admin/files/v1/dirs/"+rawID+"/browse", nil); st != 200 || len(asObjects(root["entries"])) != 4 {
		t.Fatalf("browse after a restart: %d %v", st, root)
	}

	// Corrupt the file and restart.
	corrupt := []byte(`{"version": 1, "pools": [{"id": "broken"`)
	if err := os.WriteFile(regPath, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	p.restart()

	// Surfaced on the admin status...
	st, status := p.adminJSON("GET", "/api/status", nil)
	reg := status["service"].(map[string]any)["pool_registry"].(map[string]any)
	if st != 200 || reg["loaded"] != false || reg["corrupt"] != true || !strings.Contains(fmt.Sprint(reg["error"]), regPath) {
		t.Fatalf("status with a corrupt registry: %v", reg)
	}
	// ...and by every pool operation.
	for _, body := range []map[string]any{{"name": "another", "mode": "shared"}, {"name": "raw", "mode": "shared"}} {
		st, res := p.adminJSON("POST", "/api/dirs", body)
		if st != 500 || res["error"] != "pool_registry_unavailable" || !strings.Contains(fmt.Sprint(res["message"]), "corrupt") {
			t.Fatalf("create with a corrupt registry: %d %v", st, res)
		}
		if st, res = p.adminJSON("POST", "/admin/files/v1/dirs", body); st != 500 || res["error"] != "pool_registry_unavailable" {
			t.Fatalf("files-API create with a corrupt registry: %d %v", st, res)
		}
	}
	// Members stay hidden (their reserved name gives them away) and unaddressable; pools are
	// simply not served; plain directories work.
	st, list = p.adminJSON("GET", "/admin/files/v1/dirs", nil)
	if st != 200 || strings.Join(dirNames(list), ",") != "docs" {
		t.Fatalf("dir list with a corrupt registry: %d %v", st, list)
	}
	acore := status["core"].(map[string]any)
	if strings.Join(dirNames(acore), ",") != "docs" || len(asObjects(acore["pool_members"])) != 2 {
		t.Fatalf("status dirs with a corrupt registry: %v / %v", acore["dirs"], acore["pool_members"])
	}
	if st, res := p.adminJSON("GET", "/admin/files/v1/dirs/"+members[0].DirID+"/browse", nil); st != 404 {
		t.Fatalf("member browse with a corrupt registry: %d %v", st, res)
	}
	resp, body := p.doReq("PUT", p.adminBase+"/admin/files/v1/dirs/"+members[0].DirID+"/files/x.bin", []byte("x"), map[string]string{"X-OKDisk-Admin": "1"})
	if resp.StatusCode != 404 {
		t.Fatalf("upload into a member with a corrupt registry: %d %s", resp.StatusCode, body)
	}
	if st, res := p.adminJSON("POST", "/api/dirs", map[string]any{"name": "notes", "replicas": 1}); st != 200 {
		t.Fatalf("plain mkdir with a corrupt registry: %d %v", st, res)
	}
	if st, res := p.adminJSON("POST", "/api/dirs", map[string]any{"name": ".okdisk-pool/x", "replicas": 1}); st != 400 {
		t.Fatalf("reserved name with a corrupt registry: %d %v", st, res)
	}

	// The file is byte for byte what the operator left there.
	if got, err := os.ReadFile(regPath); err != nil || !bytes.Equal(got, corrupt) {
		t.Fatalf("the corrupt registry was touched: %v %q", err, got)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(p.svcDir, ".tmp-*")); len(leftovers) != 0 {
		t.Fatalf("temporary registry files: %v", leftovers)
	}
}

func TestPoolNameClashAtLoadIsServedUnderTheFallbackName(t *testing.T) {
	p := newPoolRig(t)
	rawID, _ := seedPool(p)
	// Someone creates a plain directory with the pool's name by hand (okdiskctl bypasses the
	// daemon's namespace check).
	plainID := p.cli("mkdir", "raw", "1")["id"].(string)

	fallback := pool.FallbackName("raw", rawID)
	st, list, _ := p.userJSON("GET", "/v1/dirs", nil)
	if st != 200 || strings.Join(dirNames(list), ",") != "raw,"+fallback {
		t.Fatalf("dir list with a name clash: %d %v", st, dirNames(list))
	}
	if plain := dirByName(list, "raw"); plain["id"] != plainID || plain["mode"] != nil {
		t.Fatalf("the plain directory must keep the name: %v", plain)
	}
	if shared := dirByName(list, fallback); shared["id"] != rawID || shared["mode"] != "shared" {
		t.Fatalf("the pool under its fallback name: %v", shared)
	}
	// By id both keep working.
	if st, root, _ := p.userJSON("GET", "/v1/dirs/"+rawID+"/browse", nil); st != 200 || len(asObjects(root["entries"])) != 4 {
		t.Fatalf("pool browse with a name clash: %d %v", st, root)
	}
	if st, files, _ := p.userJSON("GET", "/v1/dirs/"+rawID+"/files", nil); st != 200 || files["name"] != fallback {
		t.Fatalf("pool list with a name clash: %d %v", st, files)
	}
	if st, root, _ := p.userJSON("GET", "/v1/dirs/"+plainID+"/browse", nil); st != 200 || root["mode"] != nil {
		t.Fatalf("plain browse with a name clash: %d %v", st, root)
	}
}

func TestPoolNeverServesBytesFromAnUnprovenMember(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs file permissions to take effect")
	}
	p := newPoolRig(t)
	rawID, members := seedPool(p)
	sharePort := freePort(t)
	if st, res := p.adminJSON("PUT", "/api/share", map[string]any{
		"enabled": true, "host": "127.0.0.1", "port": sharePort, "writable": false, "backend": "native",
	}); st != 200 {
		t.Fatalf("enable share: %d %v", st, res)
	}
	share := fmt.Sprintf("http://127.0.0.1:%d", sharePort)

	// Store B stays mounted but its history cannot be listed. No proof of any directory is
	// certain then, although the bytes of member 1 (on store A) are perfectly readable: the
	// core's own `get` serves them, flagged as degraded.
	history := filepath.Join(p.storeB, "dirs")
	if err := os.Chmod(history, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(history, 0o700) })
	direct := p.cli("get", members[0].DirID, "root.txt", filepath.Join(p.root, "direct.out"))
	if direct["head_proven"] != false || direct["degraded"] != true {
		t.Skipf("this setup does not produce an unproven read: %v", direct)
	}

	base := "/v1/dirs/" + rawID
	st, root, _ := p.userJSON("GET", base+"/browse", nil)
	if st != 200 || root["degraded"] != true || len(asObjects(root["unavailable_members"])) != 2 ||
		entrySummary(root) != "folder:empty! folder:shoot-a! folder:shoot-b! file:root.txt!" {
		t.Fatalf("browse with unproven members: %d %v", st, root)
	}
	for _, url := range []string{p.userBase + base + "/files/root.txt", p.adminBase + FilesPrefix + base + "/files/root.txt", share + "/raw/root.txt"} {
		resp, body := p.doReq("GET", url, nil, nil)
		if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "30" || bytes.Contains(body, []byte("one:root.txt")) {
			t.Fatalf("GET %s from an unproven member: %d Retry-After=%q %q", url, resp.StatusCode, resp.Header.Get("Retry-After"), body)
		}
	}

	// The download handler itself refuses an unproven result when a shared directory asks, even
	// if the probe before it had found the member proven. A plain directory keeps its degraded
	// read.
	fc := &filesContext{svc: p.svc, srv: p.admin.BoundedHTTPServer, transferLimit: 16 << 20, baseHeaders: userBaseHeaders}
	rec := httptest.NewRecorder()
	fc.download(rec, httptest.NewRequest("GET", "/x", nil), members[0].DirID, "root.txt", true)
	if rec.Code != 503 || rec.Header().Get("Retry-After") != "30" || strings.Contains(rec.Body.String(), "one:root.txt") {
		t.Fatalf("download requiring a proof: %d %q", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	fc.download(rec, httptest.NewRequest("GET", "/x", nil), members[0].DirID, "root.txt", false)
	if rec.Code != 200 || rec.Body.String() != "one:root.txt" || rec.Header().Get("X-OKDisk-Degraded") != "1" {
		t.Fatalf("degraded read of a plain directory changed: %d %q %v", rec.Code, rec.Body.String(), rec.Header())
	}
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/x", nil)
	req.Header.Set("Range", "bytes=0-2")
	fc.download(rec, req, members[0].DirID, "root.txt", true)
	if rec.Code != 503 || strings.Contains(rec.Body.String(), "one") {
		t.Fatalf("range download requiring a proof: %d %q", rec.Code, rec.Body.String())
	}

	// Proofs are certain again: everything is served.
	if err := os.Chmod(history, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{p.userBase + base + "/files/root.txt", share + "/raw/root.txt"} {
		if resp, body := p.doReq("GET", url, nil, nil); resp.StatusCode != 200 || string(body) != "one:root.txt" {
			t.Fatalf("GET %s after the proof returned: %d %q", url, resp.StatusCode, body)
		}
	}
}
