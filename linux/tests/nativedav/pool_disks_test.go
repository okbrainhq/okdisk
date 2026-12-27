package nativedav

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"okdisk/tests/testutil"
)

// Lost and shrinking disks of shared directories against the real okdiskd
// (linux/SHARED-MODE-PLAN.md, Phase 5): a disk is drained and the daemon is killed with SIGKILL
// in the middle of a file, and a disk whose store directory was removed is forgotten, again with
// a kill between the core's commit and the registry's.

// drainFiles are the files the drain tests put on member 2, by path.
func drainFiles() map[string][]byte {
	files := map[string][]byte{}
	for _, path := range []string{
		"shoot-a/IMG_1.CR3", "shoot-a/IMG_1.xmp", "shoot-a/IMG_2.CR3", "shoot-b/deep/x.bin", "top.bin",
	} {
		files[path] = testutil.Blob("two:"+path, 70_000+len(path))
	}
	return files
}

// liveMembers returns the member directories of the harness that are live in the catalog.
func (h *poolHarness) liveMembers() map[int]string {
	h.t.Helper()
	live := map[string]bool{}
	for _, d := range testutil.Slice(h.env.OK("status"), "dirs") {
		live[testutil.Str(d.(map[string]any), "id")] = true
	}
	out := map[int]string{}
	for seq, dir := range h.members {
		if live[dir] {
			out[seq] = dir
		}
	}
	return out
}

// holdersOf returns the seqs of the live members that hold a file at path with this content.
func (h *poolHarness) holdersOf(path string, content []byte) []int {
	h.t.Helper()
	var out []int
	for seq, dir := range h.liveMembers() {
		// A drain that is running may remove the member between the two commands.
		code, listed := h.env.Run(testutil.RunOpts{}, "list", dir)
		if code != 0 {
			if testutil.Str(listed, "error") != "not_found" {
				h.t.Fatalf("list of member %d: %v", seq, listed)
			}
			continue
		}
		for _, f := range testutil.Slice(listed, "files") {
			fm := f.(map[string]any)
			if testutil.Str(fm, "path") != path {
				continue
			}
			if testutil.Str(fm, "sha256") != testutil.SHA256Hex(content) {
				h.t.Fatalf("%s on member %d has other content", path, seq)
			}
			out = append(out, seq)
		}
	}
	sort.Ints(out)
	return out
}

// servedOnce checks what a WebDAV client sees: every file once, with its content.
func (h *poolHarness) servedOnce(when string, files map[string][]byte) {
	h.t.Helper()
	folders := map[string]bool{}
	for path, content := range files {
		if resp := h.req("GET", "/raw/"+path, 200, wireOpts{}); !bytes.Equal(resp.Body, content) {
			h.t.Fatalf("%s: GET %s returned other bytes (%d)", when, path, len(resp.Body))
		}
		folder := ""
		if i := strings.LastIndexByte(path, '/'); i >= 0 {
			folder = path[:i+1]
		}
		folders[folder] = true
	}
	for folder := range folders {
		resp := h.req("PROPFIND", "/raw/"+folder, 207, wireOpts{Headers: map[string]string{"Depth": "1"}})
		for path := range files {
			if strings.HasPrefix(path, folder) && !strings.Contains(path[len(folder):], "/") {
				if n := bytes.Count(resp.Body, []byte("/raw/"+path+"<")); n != 1 {
					h.t.Fatalf("%s: %s is listed %d times in /raw/%s", when, path, n, folder)
				}
			}
		}
	}
}

func (h *poolHarness) drain() map[string]any {
	h.t.Helper()
	st, doc := h.admin("GET", "/api/pools/"+h.poolID+"/drain", nil)
	if st != 200 {
		h.t.Fatalf("drain status: %d %v", st, doc)
	}
	return testutil.Map(doc, "drain")
}

func (h *poolHarness) waitMarker(marker string) {
	h.t.Helper()
	if !testutil.WaitFor(30*time.Second, func() bool { _, err := os.Stat(marker); return err == nil }) {
		raw, _ := os.ReadFile(h.logPath)
		h.t.Fatalf("the daemon did not reach the pause point:\n%s", raw)
	}
}

func TestPoolDrainSurvivesAKilledDaemon(t *testing.T) {
	// Where the daemon is stopped and killed: with the copy of the second file committed on the
	// destination and not yet verified (the file is on both members); after the journal flipped
	// to the destination, with the source's copy still there; and at the very end, with the
	// emptied member directory in the bin and not yet purged.
	for _, pause := range []string{"drain_copied:2", "drain_flipped:3", "drain_deleted:1", "drain_binned:1"} {
		t.Run(pause, func(t *testing.T) {
			h := newPoolHarness(t)
			files := drainFiles()
			for path, content := range files {
				h.env.PutOK(h.members[2], path, content)
			}
			h.env.OK("folder-create", h.members[2], "empty")
			kept := map[string][]byte{"shoot-a/IMG_0.CR3": testutil.Blob("one", 50_000), "one.bin": []byte("on member one")}
			for path, content := range kept {
				h.env.PutOK(h.members[1], path, content)
				files[path] = content
			}
			h.stop()
			marker := filepath.Join(h.env.Root, "paused")
			h.start("OKDISK_POOL_TEST_PAUSE="+pause+":"+marker, "OKDISK_POOL_DRAIN_RETRY_SECONDS=1")
			h.waitShare()

			st, res := h.admin("POST", "/api/pools/"+h.poolID+"/drain", map[string]any{"member": 2})
			if st != 202 {
				t.Fatalf("start the drain: %d %v", st, res)
			}
			h.waitMarker(marker)
			// The daemon stands still inside the move of one file, holding the pool's mutex.
			// Reads take no mutex: a client sees every file once, with its content.
			moving := strings.HasPrefix(pause, "drain_copied") || strings.HasPrefix(pause, "drain_flipped") || strings.HasPrefix(pause, "drain_deleted")
			if moving {
				h.servedOnce("while the daemon is paused", files)
				d := h.drain()
				current := testutil.Str(d, "current")
				if testutil.Str(d, "state") != "moving" || current == "" {
					t.Fatalf("drain while paused: %v", d)
				}
				// The file in transfer really is on both disks in the first two cases, and on
				// the destination only in the third.
				want := 2
				if strings.HasPrefix(pause, "drain_deleted") {
					want = 1
				}
				if got := h.holdersOf(current, files[current]); len(got) != want {
					t.Fatalf("%s is stored on members %v at the pause", current, got)
				}
			}
			h.kill()

			// The new daemon settles the file in transfer before it serves, and goes on.
			h.start("OKDISK_POOL_DRAIN_RETRY_SECONDS=1")
			h.waitShare()
			h.servedOnce("right after the restart", files)
			if !testutil.WaitFor(60*time.Second, func() bool { return testutil.Str(h.drain(), "state") == "done" }) {
				raw, _ := os.ReadFile(h.logPath)
				t.Fatalf("the drain did not finish after the restart: %v\n%s", h.drain(), raw)
			}

			// Every file is on member 1, once, with its content; member 2 is gone from the
			// shared directory and from the catalog, and its store is still registered.
			if got := h.where(); got != "live purged" {
				t.Fatalf("members after the drain: %s", got)
			}
			for path, content := range files {
				if got := h.holdersOf(path, content); len(got) != 1 || got[0] != 1 {
					t.Fatalf("%s is stored on members %v", path, got)
				}
			}
			h.servedOnce("after the drain", files)
			if tree := h.memberTree(1); !strings.Contains(tree, "empty/") {
				t.Fatalf("the empty folder of member 2 was not carried over: %s", tree)
			}
			d := h.drain()
			if testutil.Int(d, "files_done") != len(drainFiles()) || testutil.Int(d, "files_remaining") != 0 {
				t.Fatalf("drain at the end: %v", d)
			}
			if p := h.pool(); p == nil || testutil.Int(p, "members") != 1 || testutil.Str(p, "state") != "live" {
				t.Fatalf("the shared directory after the drain: %v", p)
			}
			if stores := testutil.Slice(h.env.OK("status"), "stores"); len(stores) != 2 {
				t.Fatalf("a drain must not unregister a store: %v", stores)
			}
			st, bin := h.admin("GET", "/admin/bin", nil)
			if st != 200 || len(testutil.Slice(bin, "items")) != 0 {
				t.Fatalf("bin after the drain: %d %v", st, bin)
			}
			// The shared directory goes on, on the disk that is left.
			h.req("PUT", "/raw/shoot-a/after.bin", 201, wireOpts{Body: []byte("after the drain")})
			h.contents("/raw/shoot-a/after.bin", []byte("after the drain"))
		})
	}
}

// lostFile downloads a list of lost files and returns its file lines by path.
func (h *poolHarness) lostFile(name string) map[string]map[string]any {
	h.t.Helper()
	req, err := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/api/pools/lost-files/%s", h.adminPort, name), nil)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("X-OKDisk-Admin", "1")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		h.t.Fatalf("download %s: %d %s", name, resp.StatusCode, raw)
	}
	files := map[string]map[string]any{}
	complete := false
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		var line map[string]any
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			h.t.Fatalf("line %q: %v", sc.Text(), err)
		}
		switch line["type"] {
		case "file":
			files[testutil.Str(line, "path")] = line
		case "summary":
			complete = testutil.Bool(line, "complete")
		}
	}
	if !complete {
		h.t.Fatalf("the list %s has no summary:\n%s", name, raw)
	}
	return files
}

func TestPoolForgetOfARemovedStoreDirectory(t *testing.T) {
	h := newPoolHarness(t)
	lost := drainFiles()
	for path, content := range lost {
		h.env.PutOK(h.members[2], path, content)
	}
	kept := map[string][]byte{"shoot-a/IMG_0.CR3": testutil.Blob("one", 50_000), "one.bin": []byte("on member one")}
	for path, content := range kept {
		h.env.PutOK(h.members[1], path, content)
	}
	lostDir, lostStore := h.members[2], h.stores[2]
	api := "/api/pools/" + h.poolID

	// While the disk is there the member cannot be forgotten.
	if st, res := h.admin("POST", api+"/forget", map[string]any{"member": 2, "confirm": true}); st != 409 || testutil.Str(res, "error") != "store_reachable" {
		t.Fatalf("forget of a reachable store: %d %v", st, res)
	}
	// The disk dies: its store directory is gone, with everything on it.
	if err := os.RemoveAll(lostStore); err != nil {
		t.Fatal(err)
	}
	h.req("GET", "/raw/top.bin", 503, wireOpts{})
	if resp := h.req("PROPFIND", "/raw/", 207, wireOpts{Headers: map[string]string{"Depth": "1"}}); !bytes.Contains(resp.Body, []byte("/raw/top.bin<")) {
		t.Fatalf("a file on the lost disk should still be listed:\n%s", resp.Body)
	}
	if st, res := h.admin("POST", api+"/forget", map[string]any{"member": 2}); st != 400 || testutil.Str(res, "error") != "confirmation_required" {
		t.Fatalf("forget without confirm: %d %v", st, res)
	}

	// The daemon is stopped right after the core dropped the directory, before the registry
	// dropped the member, and killed there.
	h.stop()
	marker := filepath.Join(h.env.Root, "paused")
	h.start("OKDISK_POOL_TEST_PAUSE=forget_forgotten:1:" + marker)
	h.waitShare()
	hung := pausedRequest(t, "POST", fmt.Sprintf("http://127.0.0.1:%d%s/forget", h.adminPort, api),
		map[string]string{"X-OKDisk-Admin": "1", "Content-Type": "application/json"}, []byte(`{"member":2,"confirm":true}`))
	h.waitMarker(marker)
	status := h.env.OK("status")
	if f := testutil.Slice(status, "forgotten_dirs"); len(f) != 1 || testutil.Str(f[0].(map[string]any), "id") != lostDir {
		t.Fatalf("forgotten_dirs at the pause: %v", f)
	}
	// The list was written before the core was asked.
	lists, err := filepath.Glob(filepath.Join(h.env.Root, "service", "pool-lost", "lost-*.jsonl"))
	if err != nil || len(lists) != 1 {
		t.Fatalf("lists of lost files at the pause: %v %v", lists, err)
	}
	raw, _ := os.ReadFile(filepath.Join(h.env.Root, "service", "pools.json"))
	if !bytes.Contains(raw, []byte(lostDir)) {
		t.Fatal("the registry should still list the member at the pause")
	}
	// A reader is not served an error in this moment, in which the catalog has dropped the
	// directory and the registry still lists the member: the member is read as away and empty.
	if resp := h.req("PROPFIND", "/raw/", 207, wireOpts{Headers: map[string]string{"Depth": "1"}}); bytes.Contains(resp.Body, []byte("/raw/top.bin<")) {
		t.Fatalf("a forgotten file is listed:\n%s", resp.Body)
	}
	h.contents("/raw/one.bin", kept["one.bin"])
	h.req("GET", "/raw/top.bin", 404, wireOpts{})
	h.kill()
	<-hung
	h.start()
	h.waitShare()

	// The new daemon finished the forget before it served: the member is out of the registry,
	// the store out of the catalog, and the core was not asked to forget a second time.
	raw, _ = os.ReadFile(filepath.Join(h.env.Root, "service", "pools.json"))
	if bytes.Contains(raw, []byte(lostDir)) {
		t.Fatalf("pools.json still lists the forgotten member:\n%s", raw)
	}
	status = h.env.OK("status")
	if f := testutil.Slice(status, "forgotten_dirs"); len(f) != 1 {
		t.Fatalf("forgotten_dirs after the restart: %v", f)
	}
	if stores := testutil.Slice(status, "stores"); len(stores) != 1 {
		t.Fatalf("the lost store should be unregistered: %v", stores)
	}
	var forget map[string]any
	for _, op := range h.journal() {
		if testutil.Str(op, "kind") == "member_forget" {
			forget = op
		}
	}
	if forget == nil || testutil.Str(forget, "state") != "done" {
		t.Fatalf("journal after the restart: %v", h.journal())
	}
	if steps := testutil.Slice(forget, "members"); testutil.Str(steps[1].(map[string]any), "result") != "already_applied" {
		t.Fatalf("how the forget step finished: %v", steps)
	}

	// The list of what was lost: listed, downloadable, complete, with size and SHA-256.
	st, list := h.admin("GET", "/api/pools/lost-files", nil)
	items := testutil.Slice(list, "files")
	if st != 200 || len(items) != 1 {
		t.Fatalf("lost-files: %d %v", st, list)
	}
	item := items[0].(map[string]any)
	if testutil.Int(item, "files") != len(lost) || testutil.Int(item, "member") != 2 || testutil.Str(item, "pool") != h.poolID || testutil.Str(item, "store_path") != lostStore {
		t.Fatalf("the list: %v", item)
	}
	lines := h.lostFile(testutil.Str(item, "name"))
	if len(lines) != len(lost) {
		t.Fatalf("file lines: %v", lines)
	}
	for path, content := range lost {
		line := lines[path]
		if line == nil || testutil.Str(line, "sha256") != testutil.SHA256Hex(content) || testutil.Int(line, "size") != len(content) {
			t.Fatalf("line of %s: %v", path, line)
		}
	}

	// The shared directory is served from the disk that is left: nothing of the lost one is
	// listed, nothing answers 503, and writes work, also to a path that was lost.
	if resp := h.req("PROPFIND", "/raw/", 207, wireOpts{Headers: map[string]string{"Depth": "1"}}); bytes.Contains(resp.Body, []byte("top.bin")) || bytes.Contains(resp.Body, []byte("shoot-b")) {
		t.Fatalf("listing after the forget:\n%s", resp.Body)
	}
	h.req("GET", "/raw/top.bin", 404, wireOpts{})
	for path, content := range kept {
		h.contents("/raw/"+path, content)
	}
	h.req("PUT", "/raw/top.bin", 201, wireOpts{Body: []byte("a new top.bin")})
	h.contents("/raw/top.bin", []byte("a new top.bin"))
	if p := h.pool(); p == nil || testutil.Int(p, "members") != 1 || testutil.Str(p, "health") != "ok" {
		t.Fatalf("the shared directory after the forget: %v", p)
	}
	if st, res := h.admin("POST", api+"/forget", map[string]any{"member": 2, "confirm": true}); st != 404 {
		t.Fatalf("a second forget: %d %v", st, res)
	}
}
