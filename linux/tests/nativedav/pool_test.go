package nativedav

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"okdisk/tests/testutil"
)

// Shared directories ("pools", linux/SHARED-MODE-PLAN.md) over the wire. The standalone
// okdisk-dav serves no pools, so this harness runs the real okdiskd: it creates a shared
// directory through the admin API, turns the WebDAV share on and talks raw HTTP/1.1 to it.

type poolHarness struct {
	t         *testing.T
	env       *testutil.Env
	adminPort int
	sharePort int
	poolID    string
	members   map[int]string // seq -> member directory id
	stores    map[int]string // seq -> store path
	logPath   string

	cmd  *exec.Cmd
	done chan struct{}
}

// start runs okdiskd on the harness's state and service directory and waits until the admin
// listener answers. extraEnv are additional NAME=value settings of that one process.
func (h *poolHarness) start(extraEnv ...string) {
	h.t.Helper()
	logf, err := os.OpenFile(h.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		h.t.Fatal(err)
	}
	cmd := exec.Command(testutil.DaemonPath(),
		"--state", h.env.State, "--cli", testutil.CLIPath(), "--service-dir", filepath.Join(h.env.Root, "service"),
		"--admin-port", fmt.Sprint(h.adminPort), "--disk-reserve", "0")
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.Env = append(os.Environ(), extraEnv...)
	if err := cmd.Start(); err != nil {
		_ = logf.Close()
		h.t.Fatalf("start okdiskd: %v", err)
	}
	_ = logf.Close()
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	h.cmd, h.done = cmd, done
	if !testutil.WaitFor(20*time.Second, func() bool { return testutil.Connectable(h.adminPort) }) {
		raw, _ := os.ReadFile(h.logPath)
		h.t.Fatalf("okdiskd did not start:\n%s", raw)
	}
}

// kill ends the daemon with SIGKILL: no handler runs, nothing is flushed, exactly like a crash
// or a power cut of the service.
func (h *poolHarness) kill() {
	h.t.Helper()
	if h.cmd == nil {
		return
	}
	_ = h.cmd.Process.Kill()
	<-h.done
	h.cmd = nil
	if !testutil.WaitFor(10*time.Second, func() bool { return !testutil.Connectable(h.adminPort) }) {
		h.t.Fatal("the admin port is still open after the daemon was killed")
	}
}

// stop ends the daemon the polite way.
func (h *poolHarness) stop() {
	if h.cmd == nil {
		return
	}
	_ = h.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-h.done:
	case <-time.After(20 * time.Second):
		_ = h.cmd.Process.Kill()
		<-h.done
	}
	h.cmd = nil
}

func (h *poolHarness) admin(method, path string, payload any) (int, map[string]any) {
	h.t.Helper()
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			h.t.Fatal(err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", h.adminPort, path), body)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("X-OKDisk-Admin", "1")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		h.t.Fatalf("admin %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var doc map[string]any
	_ = json.Unmarshal(raw, &doc)
	return resp.StatusCode, doc
}

func newPoolHarness(t *testing.T) *poolHarness {
	t.Helper()
	requireBinaries(t, false, true)
	env := testutil.NewEnv(t, 2)
	env.RegisterAll()
	h := &poolHarness{
		t: t, env: env, adminPort: testutil.FreePort(t), sharePort: testutil.FreePort(t),
		members: map[int]string{}, stores: map[int]string{}, logPath: filepath.Join(env.Root, "okdiskd.log"),
	}
	h.start()
	t.Cleanup(h.stop)

	st, created := h.admin("POST", "/api/dirs", map[string]any{"name": "raw", "mode": "shared"})
	if st != 200 {
		t.Fatalf("create shared directory: %d %v", st, created)
	}
	h.poolID = testutil.Str(created, "id")
	if st, res := h.admin("PUT", "/api/share", map[string]any{
		"enabled": true, "host": "127.0.0.1", "port": h.sharePort, "writable": true, "backend": "native",
	}); st != 200 {
		t.Fatalf("enable share: %d %v", st, res)
	}
	st, status := h.admin("GET", "/api/status", nil)
	if st != 200 {
		t.Fatalf("status: %d", st)
	}
	core := testutil.Map(status, "core")
	storePaths := map[string]string{}
	for _, s := range testutil.Slice(core, "stores") {
		sm := s.(map[string]any)
		storePaths[testutil.Str(sm, "id")] = testutil.Str(sm, "path")
	}
	for _, m := range testutil.Slice(core, "pool_members") {
		mm := m.(map[string]any)
		seq := testutil.Int(mm, "seq")
		h.members[seq] = testutil.Str(mm, "id")
		if ids := testutil.StringSlice(mm, "stores"); len(ids) == 1 {
			h.stores[seq] = storePaths[ids[0]]
		}
	}
	if len(h.members) != 2 || h.stores[1] == "" || h.stores[2] == "" {
		t.Fatalf("members of the shared directory: %v %v", h.members, h.stores)
	}
	return h
}

func (h *poolHarness) req(method, path string, want int, opts wireOpts) *rawReply {
	h.t.Helper()
	return expectStatus(h.t, wireExchange(h.t, h.sharePort, method, path, opts), want)
}

func (h *poolHarness) url(path string) string {
	return fmt.Sprintf("http://%s:%d%s", davHost, h.sharePort, path)
}

// holder returns the seq of the one member that holds a live file at path.
func (h *poolHarness) holder(path string) int {
	h.t.Helper()
	found := 0
	for seq, dir := range h.members {
		for _, f := range testutil.Slice(h.env.OK("list", dir), "files") {
			if testutil.Str(f.(map[string]any), "path") == path {
				if found != 0 {
					h.t.Fatalf("%s is live on members %d and %d", path, found, seq)
				}
				found = seq
			}
		}
	}
	if found == 0 {
		h.t.Fatalf("%s is live on no member", path)
	}
	return found
}

func (h *poolHarness) contents(path string, want []byte) {
	h.t.Helper()
	if resp := h.req("GET", path, 200, wireOpts{}); !bytes.Equal(resp.Body, want) {
		h.t.Fatalf("GET %s: got %q want %q", path, truncateBytes(resp.Body, 80), truncateBytes(want, 80))
	}
}

func TestPoolWritesOverTheWire(t *testing.T) {
	h := newPoolHarness(t)

	// The shared directory is one collection and advertises class 2 like any writable path.
	if probe := h.req("OPTIONS", "/raw/", 200, wireOpts{}); !headerHasToken(probe.Header("DAV"), "2") || !headerHasToken(probe.Header("Allow"), "PUT") {
		t.Fatalf("OPTIONS on the shared directory: DAV=%q Allow=%q", probe.Header("DAV"), probe.Header("Allow"))
	}
	h.req("MKCOL", "/raw/shoot-a", 201, wireOpts{})
	h.req("MKCOL", "/raw/shoot-a", 405, wireOpts{})
	h.req("MKCOL", "/raw/nodir/sub", 409, wireOpts{})

	// A raw file with Content-Length and Expect, its sidecars chunked: all on one member.
	raw := testutil.Blob("raw", 300*1024)
	h.req("PUT", "/raw/shoot-a/IMG_1.CR3", 201, wireOpts{Body: raw, Interim: boolPtr(true)})
	home := h.holder("shoot-a/IMG_1.CR3")
	h.req("PUT", "/raw/shoot-a/IMG_1.xmp", 201, wireOpts{Chunks: [][]byte{[]byte("<xmp>"), []byte("sidecar"), []byte("</xmp>")}, Interim: boolPtr(true)})
	h.req("PUT", "/raw/shoot-a/IMG_1.CR3.xmp", 201, wireOpts{Body: []byte("second sidecar")})
	for _, p := range []string{"shoot-a/IMG_1.xmp", "shoot-a/IMG_1.CR3.xmp"} {
		if got := h.holder(p); got != home {
			t.Fatalf("%s is on member %d, its raw file on member %d", p, got, home)
		}
	}
	// Another name of the folder is placed on its own (by free space): either member.
	h.req("PUT", "/raw/shoot-a/IMG_2.CR3", 201, wireOpts{Body: []byte("another raw of the folder")})
	img2Home := h.holder("shoot-a/IMG_2.CR3")
	h.contents("/raw/shoot-a/IMG_1.CR3", raw)
	h.contents("/raw/shoot-a/IMG_1.xmp", []byte("<xmp>sidecar</xmp>"))

	// Overwrite in place; conditional requests see the pool's file.
	h.req("PUT", "/raw/shoot-a/IMG_1.xmp", 204, wireOpts{Body: []byte("edited sidecar")})
	if got := h.holder("shoot-a/IMG_1.xmp"); got != home {
		t.Fatalf("the overwrite moved the file to member %d", got)
	}
	h.req("PUT", "/raw/shoot-a/IMG_1.xmp", 412, wireOpts{Headers: map[string]string{"If-None-Match": "*"}, Body: []byte("withheld"), Interim: boolPtr(false)})
	h.contents("/raw/shoot-a/IMG_1.xmp", []byte("edited sidecar"))

	// A large PUT that cannot be stored is refused before its body is sent.
	h.req("PUT", "/raw/shoot-a", 405, wireOpts{Body: testutil.Blob("big", 2<<20), Interim: boolPtr(false)})
	h.req("PUT", "/raw/shoot-a/IMG_1.CR3/below.bin", 409, wireOpts{Body: testutil.Blob("big", 2<<20), Interim: boolPtr(false)})

	// MOVE is a rename on the member; COPY stores the bytes through placement.
	move := func(method, src, dst string, want int, overwrite string) *rawReply {
		t.Helper()
		hdrs := map[string]string{"Destination": h.url(dst)}
		if overwrite != "" {
			hdrs["Overwrite"] = overwrite
		}
		return h.req(method, src, want, wireOpts{Headers: hdrs})
	}
	move("MOVE", "/raw/shoot-a/IMG_2.CR3", "/raw/shoot-a/IMG_3.CR3", 201, "")
	h.req("GET", "/raw/shoot-a/IMG_2.CR3", 404, wireOpts{})
	if got := h.holder("shoot-a/IMG_3.CR3"); got != img2Home {
		t.Fatalf("the moved file changed member: %d, was %d", got, img2Home)
	}
	move("COPY", "/raw/shoot-a/IMG_1.CR3", "/raw/shoot-a/IMG_3.JPG", 201, "")
	h.contents("/raw/shoot-a/IMG_3.JPG", raw)
	if got := h.holder("shoot-a/IMG_3.JPG"); got != img2Home {
		t.Fatalf("the copy next to IMG_3.CR3 (member %d) is on member %d", img2Home, got)
	}
	move("COPY", "/raw/shoot-a/IMG_1.CR3", "/raw/shoot-a/IMG_3.JPG", 412, "F")
	move("MOVE", "/raw/shoot-a/IMG_3.JPG", "/raw/shoot-a/IMG_1.xmp", 204, "T")
	h.contents("/raw/shoot-a/IMG_1.xmp", raw)
	move("MOVE", "/raw/shoot-a/IMG_1.xmp", "/raw/nodir/x.bin", 409, "")
	if cross := move("MOVE", "/raw/shoot-a/IMG_1.xmp", "/docs/x.bin", 405, ""); cross.Header("Allow") == "" {
		t.Fatalf("cross-dir MOVE from shared dir returned 405 without Allow")
	}

	// DELETE of a file goes to the bin. COPY of a collection is not available in a shared
	// directory; DELETE and MOVE of a collection are (TestPoolFolderOperationsOverTheWire).
	bin := len(testutil.Slice(h.env.OK("trash-list"), "items"))
	h.req("DELETE", "/raw/shoot-a/IMG_1.xmp", 204, wireOpts{})
	h.req("DELETE", "/raw/shoot-a/IMG_1.xmp", 404, wireOpts{})
	if got := len(testutil.Slice(h.env.OK("trash-list"), "items")); got != bin+1 {
		t.Fatalf("DELETE must add one bin item: %d -> %d", bin, got)
	}
	refused := move("COPY", "/raw/shoot-a/", "/raw/shoot-y/", 405, "")
	if allow := refused.Header("Allow"); headerHasToken(allow, "COPY") || !headerHasToken(allow, "DELETE") || !headerHasToken(allow, "MOVE") || !headerHasToken(allow, "PUT") {
		t.Fatalf("Allow of a refused collection COPY: %q", allow)
	}
	h.req("DELETE", "/raw/", 403, wireOpts{})
	h.contents("/raw/shoot-a/IMG_1.CR3", raw)

	// LOCK of an unmapped name creates it through placement; the token gates the PUT.
	lockBody := []byte(`<?xml version="1.0" encoding="utf-8"?><D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockinfo>`)
	lock := h.req("LOCK", "/raw/shoot-a/IMG_1.pp3", 201, wireOpts{Body: lockBody, Headers: map[string]string{"Content-Type": "application/xml"}})
	token := lock.Header("Lock-Token")
	if token == "" {
		t.Fatal("LOCK returned no token")
	}
	if got := h.holder("shoot-a/IMG_1.pp3"); got != home {
		t.Fatalf("the locked new file is on member %d", got)
	}
	h.req("PUT", "/raw/shoot-a/IMG_1.pp3", 423, wireOpts{Body: []byte("no token")})
	h.req("PUT", "/raw/shoot-a/IMG_1.pp3", 204, wireOpts{Body: []byte("with token"), Headers: map[string]string{"If": "(" + token + ")"}})
	h.req("UNLOCK", "/raw/shoot-a/IMG_1.pp3", 204, wireOpts{Headers: map[string]string{"Lock-Token": token}})

	// PROPPATCH of the modification time reaches the member.
	patched := h.req("PROPPATCH", "/raw/shoot-a/IMG_1.CR3", 207, wireOpts{
		Body:    propPatchBody(`<D:set><D:prop><D:getlastmodified>Tue, 14 Nov 2023 22:13:20 GMT</D:getlastmodified></D:prop></D:set>`),
		Headers: map[string]string{"Content-Type": "application/xml"},
	})
	if !bytes.Contains(patched.Body, []byte(" 200 ")) {
		t.Fatalf("PROPPATCH: %s", patched.Body)
	}
	if head := h.req("HEAD", "/raw/shoot-a/IMG_1.CR3", 200, wireOpts{}); head.Header("Last-Modified") != "Tue, 14 Nov 2023 22:13:20 GMT" {
		t.Fatalf("Last-Modified after PROPPATCH: %q", head.Header("Last-Modified"))
	}

	// The store of IMG_1's member goes away: its paths answer 503 with Retry-After and are
	// written nowhere else; new paths land on the other member.
	away := h.stores[home] + ".away"
	if err := os.Rename(h.stores[home], away); err != nil {
		t.Fatal(err)
	}
	restored := false
	t.Cleanup(func() {
		if !restored {
			_ = os.Rename(away, h.stores[home])
		}
	})
	for _, opts := range []wireOpts{
		{Body: []byte("must not land elsewhere")},
		{Chunks: [][]byte{[]byte("must not "), []byte("land elsewhere")}},
		{Body: testutil.Blob("big", 2<<20), Interim: boolPtr(false)},
	} {
		if resp := h.req("PUT", "/raw/shoot-a/IMG_1.CR3", 503, opts); resp.Header("Retry-After") != "30" {
			t.Fatalf("503 without Retry-After: %v", resp.Headers)
		}
	}
	h.req("DELETE", "/raw/shoot-a/IMG_1.CR3", 503, wireOpts{})
	other := 3 - home
	for _, f := range testutil.Slice(h.env.OK("list", h.members[other]), "files") {
		if strings.HasPrefix(testutil.Str(f.(map[string]any), "path"), "shoot-a/IMG_1.CR3") {
			t.Fatalf("a refused upload reached the other member: %v", f)
		}
	}
	h.req("PUT", "/raw/shoot-a/IMG_9.CR3", 201, wireOpts{Body: []byte("new while a disk is away")})
	h.req("PUT", "/raw/fresh.bin", 201, wireOpts{Body: []byte("fresh")})
	listing := h.req("PROPFIND", "/raw/shoot-a/", 207, wireOpts{Headers: map[string]string{"Depth": "1"}})
	for _, name := range []string{"IMG_1.CR3", "IMG_3.CR3", "IMG_9.CR3"} {
		if !bytes.Contains(listing.Body, []byte("/raw/shoot-a/"+name+"<")) {
			t.Fatalf("%s is missing from the degraded listing:\n%s", name, listing.Body)
		}
	}
	if err := os.Rename(away, h.stores[home]); err != nil {
		t.Fatal(err)
	}
	restored = true
	if got := h.holder("shoot-a/IMG_9.CR3"); got != other {
		t.Fatalf("the upload made while member %d was away is on member %d", home, got)
	}
	if got := h.holder("shoot-a/IMG_1.CR3"); got != home {
		t.Fatalf("IMG_1.CR3 is on member %d", got)
	}
	h.contents("/raw/shoot-a/IMG_1.CR3", raw)
	h.contents("/raw/shoot-a/IMG_9.CR3", []byte("new while a disk is away"))
}
