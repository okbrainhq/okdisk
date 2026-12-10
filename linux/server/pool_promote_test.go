package server

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"okdisk/pool"
)

// Transfers between top-level directories on the user API and its admin mirror
// (SHARED-MODE-PLAN.md, Phase 6), against a real core. The shared directory "raw" has seedPool's
// layout over stores A and B: member 1 holds shoot-a/IMG_1.CR3 and root.txt; member 2 holds the
// explicit folders "empty" and "shoot-a", shoot-a/IMG_2.CR3 (with a modification time) and
// shoot-b/x.bin. "picks" is a plain directory with two replicas on two stores of its own (C and
// D), so that a store of the shared directory can go away without touching it.

type promoteRig struct {
	*poolWrites
	picks          string // id of the plain directory
	storeC, storeD string
}

func newPromoteRig(t *testing.T) *promoteRig {
	t.Helper()
	w := newPoolWrites(t)
	r := &promoteRig{poolWrites: w, storeC: filepath.Join(w.root, "store-c"), storeD: filepath.Join(w.root, "store-d")}
	var ids []string
	for _, s := range []string{r.storeC, r.storeD} {
		if err := os.MkdirAll(s, 0o700); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, w.register(s))
	}
	r.picks = w.cli("mkdir", "picks", "2", ids[0], ids[1])["id"].(string)
	// Nested folders on both members, so that a folder transfer has something to walk.
	w.seed(w.members[0].DirID, "shoot-a/sub/deep/IMG_3.CR3", "one:shoot-a/sub/deep/IMG_3.CR3")
	w.seed(w.members[1].DirID, "shoot-a/sub/IMG_4.CR3", "two:shoot-a/sub/IMG_4.CR3")
	t.Cleanup(func() { transferTestHook.Store(nil) })
	return r
}

func sumOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// plain returns "path:sha256" of every live file of a plain directory, through the core.
func (r *promoteRig) plain(dirID string) string {
	r.t.Helper()
	var out []string
	for _, f := range asObjects(r.cli("list", dirID)["files"]) {
		out = append(out, fmt.Sprintf("%v:%v", f["path"], f["sha256"]))
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

func (r *promoteRig) wantPlain(dirID, path, content string) {
	r.t.Helper()
	if !strings.Contains(" "+r.plain(dirID)+" ", " "+path+":"+sumOf(content)+" ") {
		r.t.Fatalf("%s is not %q in the plain directory: %s", path, content, r.plain(dirID))
	}
}

// everything is the state of both sides, to prove that a refusal changed nothing.
func (r *promoteRig) everything() string { return r.memberState() + "--\n" + r.plain(r.picks) }

// transfer posts to the transfer route of a directory on one surface.
func (r *promoteRig) transfer(surface, dirID string, body map[string]any) (int, map[string]any, http.Header) {
	r.t.Helper()
	return r.call("POST", surface+"/v1/dirs/"+dirID+"/transfer", body)
}

// promote moves or copies from the shared directory to the plain one.
func (r *promoteRig) promote(surface, path, newPath string, extra map[string]any) (int, map[string]any, http.Header) {
	r.t.Helper()
	body := map[string]any{"path": path, "to_dir": r.picks, "new_path": newPath}
	for k, v := range extra {
		body[k] = v
	}
	return r.transfer(surface, r.id, body)
}

func num(res map[string]any, key string) int {
	n, _ := res[key].(float64)
	return int(n)
}

func TestTransferFileFromSharedToReplicatedOnBothAPIs(t *testing.T) {
	for _, name := range []string{"user", "admin"} {
		t.Run(name, func(t *testing.T) {
			r := newPromoteRig(t)
			surface := r.surfaces()[name]
			bins := len(asObjects(r.cli("trash-list")["items"]))

			// Move: the destination holds the same bytes, the source is gone.
			st, res, _ := r.promote(surface, "shoot-a/IMG_2.CR3", "IMG_2.CR3", nil)
			if st != 200 || res["id"] != r.id || res["to_dir"] != r.picks || res["operation"] != "move" || res["kind"] != "file" ||
				res["complete"] != true || num(res, "copied") != 1 || num(res, "source_deleted") != 1 || res["dest_existed"] != false ||
				num(res, "bytes_copied") != len("two:shoot-a/IMG_2.CR3") {
				t.Fatalf("move: %d %v", st, res)
			}
			r.wantPlain(r.picks, "IMG_2.CR3", "two:shoot-a/IMG_2.CR3")
			r.wantNowhere("shoot-a/IMG_2.CR3")
			if resp, body := r.doReq("GET", r.userBase+"/v1/dirs/"+r.picks+"/files/IMG_2.CR3", nil, nil); resp.StatusCode != 200 ||
				string(body) != "two:shoot-a/IMG_2.CR3" || resp.Header.Get("X-Content-SHA256") != sumOf("two:shoot-a/IMG_2.CR3") {
				t.Fatalf("download of the promoted file: %d %q", resp.StatusCode, body)
			}
			if resp, _ := r.doReq("GET", r.userBase+r.base+"/files/shoot-a/IMG_2.CR3", nil, nil); resp.StatusCode != 404 {
				t.Fatalf("the source must be gone: %d", resp.StatusCode)
			}
			// The source went into the bin of its member, like a delete.
			if got := len(asObjects(r.cli("trash-list")["items"])); got != bins+1 {
				t.Fatalf("bin items: %d, want %d", got, bins+1)
			}
			// The modification time travelled with the file.
			_, browse, _ := r.call("GET", surface+"/v1/dirs/"+r.picks+"/browse", nil)
			if entries := asObjects(browse["entries"]); len(entries) != 1 || mtimeOf(entries[0]) != 1700000001 {
				t.Fatalf("browse of the destination: %v", browse)
			}
			// The destination has its two replicas as usual: either store alone serves the file.
			for _, s := range []string{r.storeC, r.storeD} {
				if err := os.Rename(s, s+".away"); err != nil {
					t.Fatal(err)
				}
				resp, body := r.doReq("GET", r.userBase+"/v1/dirs/"+r.picks+"/files/IMG_2.CR3", nil, nil)
				if err := os.Rename(s+".away", s); err != nil {
					t.Fatal(err)
				}
				if resp.StatusCode != 200 || string(body) != "two:shoot-a/IMG_2.CR3" {
					t.Fatalf("download with one replica away: %d %q", resp.StatusCode, body)
				}
			}

			// Copy keeps the source; new_path defaults to path.
			st, res, _ = r.transfer(surface, r.id, map[string]any{"path": "root.txt", "to_dir": r.picks, "copy": true})
			if st != 200 || res["operation"] != "copy" || res["new_path"] != "root.txt" || num(res, "copied") != 1 || num(res, "source_deleted") != 0 {
				t.Fatalf("copy: %d %v", st, res)
			}
			r.wantPlain(r.picks, "root.txt", "one:root.txt")
			r.wantOn("root.txt", 1)
			r.content("root.txt", "one:root.txt")

			// A missing source.
			st, res, _ = r.promote(surface, "nosuch.bin", "nosuch.bin", nil)
			wantError(t, "missing source", st, res, 404, "not_found")
		})
	}
}

func TestTransferFolderSpreadOverTwoMembersOnBothAPIs(t *testing.T) {
	for _, name := range []string{"user", "admin"} {
		t.Run(name, func(t *testing.T) {
			r := newPromoteRig(t)
			surface := r.surfaces()[name]
			want := map[string]string{
				"IMG_1.CR3":          "one:shoot-a/IMG_1.CR3",
				"IMG_2.CR3":          "two:shoot-a/IMG_2.CR3",
				"sub/IMG_4.CR3":      "two:shoot-a/sub/IMG_4.CR3",
				"sub/deep/IMG_3.CR3": "one:shoot-a/sub/deep/IMG_3.CR3",
			}
			st, res, _ := r.promote(surface, "shoot-a", "picked/shoot-a", nil)
			wantError(t, "no parent folder", st, res, 404, "not_found")

			st, res, _ = r.promote(surface, "shoot-a", "shoot-a", nil)
			if st != 200 || res["kind"] != "folder" || res["complete"] != true || num(res, "files") != 4 || num(res, "copied") != 4 ||
				num(res, "source_deleted") != 4 || num(res, "folders_created") != 3 || res["source_removed"] != true || res["dest_existed"] != false {
				t.Fatalf("folder move: %d %v", st, res)
			}
			for rel, content := range want {
				r.wantPlain(r.picks, "shoot-a/"+rel, content)
				r.wantNowhere("shoot-a/" + rel)
			}
			if got := strings.Count(r.plain(r.picks), "shoot-a/"); got != len(want) {
				t.Fatalf("destination: %s", r.plain(r.picks))
			}
			// The source folder is gone from the shared directory; the rest is untouched.
			if got := r.browse(""); strings.Contains(got, "shoot-a") {
				t.Fatalf("the source folder is still listed: %s", got)
			}
			r.wantOn("root.txt", 1)
			r.wantOn("shoot-b/x.bin", 2)
			// The removal of the emptied folder is the one journalled step of the transfer.
			ops := r.journal()
			if len(ops) != 1 || ops[0].Kind != pool.OpFolderDelete || !ops[0].Done() {
				t.Fatalf("journal: %+v", ops)
			}

			// A folder copy keeps the source.
			st, res, _ = r.promote(surface, "shoot-b", "b-copy", map[string]any{"copy": true})
			if st != 200 || num(res, "copied") != 1 || num(res, "source_deleted") != 0 {
				t.Fatalf("folder copy: %d %v", st, res)
			}
			if _, has := res["source_removed"]; has {
				t.Fatalf("a copy has no source_removed: %v", res)
			}
			r.wantPlain(r.picks, "b-copy/x.bin", "two:shoot-b/x.bin")
			r.wantOn("shoot-b/x.bin", 2)
		})
	}
}

func TestTransferDestinationRulesOnBothAPIs(t *testing.T) {
	for _, name := range []string{"user", "admin"} {
		t.Run(name, func(t *testing.T) {
			r := newPromoteRig(t)
			surface := r.surfaces()[name]
			r.seed(r.picks, "root.txt", "another root")
			r.seed(r.picks, "same.bin", "two:shoot-b/x.bin")
			r.seed(r.picks, "afile", "a file")
			r.cli("folder-create", r.picks, "folder")

			refused := func(what string, body map[string]any, status int, code string) {
				t.Helper()
				before := r.everything()
				body["to_dir"] = r.picks
				st, res, _ := r.transfer(surface, r.id, body)
				wantError(t, what, st, res, status, code)
				if after := r.everything(); after != before {
					t.Fatalf("%s changed something:\n%s\n--\n%s", what, before, after)
				}
			}
			refused("a file with other content, no overwrite", map[string]any{"path": "root.txt"}, 409, "exists")
			refused("the same for a copy", map[string]any{"path": "root.txt", "copy": true}, 409, "exists")
			refused("no parent folder", map[string]any{"path": "root.txt", "new_path": "nodir/root.txt", "overwrite": true}, 404, "not_found")
			refused("the parent is a file", map[string]any{"path": "root.txt", "new_path": "afile/root.txt", "overwrite": true}, 409, "conflict")
			refused("a file onto a folder", map[string]any{"path": "root.txt", "new_path": "folder", "overwrite": true}, 409, "is_directory")
			refused("a folder onto a file", map[string]any{"path": "shoot-b", "new_path": "afile", "overwrite": true}, 409, "not_directory")
			refused("a folder without a parent", map[string]any{"path": "shoot-b", "new_path": "nodir/shoot-b"}, 404, "not_found")

			// With overwrite the other content is replaced.
			st, res, _ := r.promote(surface, "root.txt", "root.txt", map[string]any{"overwrite": true})
			if st != 200 || res["dest_existed"] != true || num(res, "copied") != 1 || num(res, "source_deleted") != 1 {
				t.Fatalf("overwrite: %d %v", st, res)
			}
			r.wantPlain(r.picks, "root.txt", "one:root.txt")
			r.wantNowhere("root.txt")

			// The same bytes at the destination are never a conflict: nothing is written and the
			// source of a move is deleted, without "overwrite".
			st, res, _ = r.promote(surface, "shoot-b/x.bin", "same.bin", nil)
			if st != 200 || num(res, "copied") != 0 || num(res, "already_present") != 1 || num(res, "source_deleted") != 1 || res["dest_existed"] != true {
				t.Fatalf("identical destination: %d %v", st, res)
			}
			r.wantNowhere("shoot-b/x.bin")

			// A folder merges into a folder that is there; a file in it that differs is kept
			// and reported, the others go.
			r.cli("folder-create", r.picks, "shoot-a")
			r.seed(r.picks, "shoot-a/IMG_1.CR3", "an older pick")
			st, res, _ = r.promote(surface, "shoot-a", "shoot-a", nil)
			wantError(t, "merge with one differing file", st, res, 409, "exists")
			report, _ := res["transfer"].(map[string]any)
			failed := asObjects(report["failed"])
			if report["complete"] != false || num(report, "copied") != 3 || num(report, "source_deleted") != 3 || len(failed) != 1 ||
				failed[0]["path"] != "shoot-a/IMG_1.CR3" || failed[0]["error"] != "exists" || report["source_removed"] != false {
				t.Fatalf("report of the partial move: %v", res)
			}
			r.wantPlain(r.picks, "shoot-a/IMG_1.CR3", "an older pick")
			r.wantOn("shoot-a/IMG_1.CR3", 1)
			r.wantPlain(r.picks, "shoot-a/IMG_2.CR3", "two:shoot-a/IMG_2.CR3")
			// The same request with overwrite finishes it.
			st, res, _ = r.promote(surface, "shoot-a", "shoot-a", map[string]any{"overwrite": true})
			if st != 200 || res["complete"] != true || num(res, "copied") != 1 || res["source_removed"] != true || res["dest_existed"] != true {
				t.Fatalf("second run: %d %v", st, res)
			}
			r.wantPlain(r.picks, "shoot-a/IMG_1.CR3", "one:shoot-a/IMG_1.CR3")

			// Requests that are wrong in themselves.
			bad := []struct {
				what   string
				dir    string
				body   map[string]any
				status int
				code   string
			}{
				{"the same directory", r.id, map[string]any{"path": "root.txt", "to_dir": r.id}, 400, "invalid_argument"},
				{"no to_dir", r.id, map[string]any{"path": "root.txt"}, 400, "invalid_argument"},
				{"a malformed to_dir", r.id, map[string]any{"path": "root.txt", "to_dir": "picks"}, 400, "invalid_argument"},
				{"no path", r.id, map[string]any{"to_dir": r.picks}, 400, "invalid_argument"},
				{"a path with ..", r.id, map[string]any{"path": "a/../b", "to_dir": r.picks}, 400, "invalid_path"},
				{"an unknown field", r.id, map[string]any{"path": "root.txt", "to_dir": r.picks, "force": true}, 400, "invalid_argument"},
				{"overwrite that is not a boolean", r.id, map[string]any{"path": "root.txt", "to_dir": r.picks, "overwrite": "yes"}, 400, "invalid_argument"},
				{"an unknown destination", r.id, map[string]any{"path": "empty", "to_dir": strings.Repeat("0", 32)}, 404, "not_found"},
				{"an unknown source", strings.Repeat("0", 32), map[string]any{"path": "x", "to_dir": r.picks}, 404, "not_found"},
			}
			for _, tc := range bad {
				st, res, _ := r.transfer(surface, tc.dir, tc.body)
				wantError(t, tc.what, st, res, tc.status, tc.code)
			}
			if st, _, hdr := r.call("GET", surface+r.base+"/transfer", nil); st != 405 || hdr.Get("Allow") != "POST" {
				t.Fatalf("GET on the transfer route: %d Allow=%q", st, hdr.Get("Allow"))
			}
		})
	}
}

// A member directory is never addressable: not as the source and not as the destination.
func TestTransferNeverAddressesAMemberDirectory(t *testing.T) {
	r := newPromoteRig(t)
	before := r.everything()
	for name, surface := range r.surfaces() {
		for _, m := range r.members {
			// The answers must not be checked for member ids here: the request itself names one.
			resp, raw := r.doReq("POST", surface+"/v1/dirs/"+r.picks+"/transfer",
				mustJSON(t, map[string]any{"path": "x", "to_dir": m.DirID}), map[string]string{"Content-Type": "application/json", "X-OKDisk-Admin": "1"})
			if resp.StatusCode != 404 {
				t.Fatalf("%s: a member as the destination: %d %s", name, resp.StatusCode, raw)
			}
			resp, raw = r.doReq("POST", surface+"/v1/dirs/"+m.DirID+"/transfer",
				mustJSON(t, map[string]any{"path": "root.txt", "to_dir": r.picks}), map[string]string{"Content-Type": "application/json", "X-OKDisk-Admin": "1"})
			if resp.StatusCode != 404 {
				t.Fatalf("%s: a member as the source: %d %s", name, resp.StatusCode, raw)
			}
		}
	}
	if r.everything() != before {
		t.Fatal("a refused transfer changed something")
	}
}

func TestTransferSourceOnAnOfflineMemberOnBothAPIs(t *testing.T) {
	r := newPromoteRig(t)
	if err := os.Rename(r.storeB, r.storeB+".away"); err != nil { // the store of member 2
		t.Fatal(err)
	}
	restored := false
	restore := func() {
		if !restored {
			restored = true
			_ = os.Rename(r.storeB+".away", r.storeB)
		}
	}
	t.Cleanup(restore)
	member1 := fmt.Sprint(r.cli("list", r.members[0].DirID)["files"])

	for name, surface := range r.surfaces() {
		for _, tc := range []struct {
			what string
			body map[string]any
		}{
			{"move of a file on the offline member", map[string]any{"path": "shoot-a/IMG_2.CR3"}},
			{"copy of a file on the offline member", map[string]any{"path": "shoot-a/IMG_2.CR3", "copy": true}},
			// A folder with a part on the offline member is refused up front, although the
			// part on member 1 could be read.
			{"move of a folder with a part offline", map[string]any{"path": "shoot-a"}},
			{"copy of a folder with a part offline", map[string]any{"path": "shoot-a", "copy": true}},
			{"a nested folder with a part offline", map[string]any{"path": "shoot-a/sub"}},
		} {
			tc.body["to_dir"] = r.picks
			st, res, hdr := r.transfer(surface, r.id, tc.body)
			if st != 503 || res["error"] != "replica_unavailable" || hdr.Get("Retry-After") != "30" {
				t.Fatalf("%s: %s: %d %v Retry-After=%q", name, tc.what, st, res, hdr.Get("Retry-After"))
			}
		}
		// Nothing changed on either side.
		if got := fmt.Sprint(r.cli("list", r.members[0].DirID)["files"]); got != member1 || r.plain(r.picks) != "" {
			t.Fatalf("%s: a refused transfer changed something: %s / %s", name, got, r.plain(r.picks))
		}
		if entries := asObjects(r.cli("browse", r.picks)["entries"]); len(entries) != 0 {
			t.Fatalf("%s: nothing may be created at the destination: %v", name, entries)
		}
	}

	// What does not touch the offline member goes through.
	st, res, _ := r.promote(r.userBase, "shoot-a/sub/deep", "deep", nil)
	if st != 200 || res["complete"] != true || num(res, "source_deleted") != 1 {
		t.Fatalf("a folder held by the member that is there: %d %v", st, res)
	}
	r.wantPlain(r.picks, "deep/IMG_3.CR3", "one:shoot-a/sub/deep/IMG_3.CR3")

	// The store is back: the folder goes.
	restore()
	st, res, _ = r.promote(r.userBase, "shoot-a", "shoot-a", nil)
	if st != 200 || res["complete"] != true || res["source_removed"] != true {
		t.Fatalf("after the store came back: %d %v", st, res)
	}
}

func TestTransferDestinationNotWritableIsRefusedUpFront(t *testing.T) {
	r := newPromoteRig(t)
	// One of the two stores of the replicated destination is away: it cannot take a commit.
	if err := os.Rename(r.storeD, r.storeD+".away"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Rename(r.storeD+".away", r.storeD) })
	before := r.memberState()
	for name, surface := range r.surfaces() {
		for _, path := range []string{"root.txt", "shoot-a"} {
			st, res, hdr := r.promote(surface, path, path, nil)
			if st != 503 || hdr.Get("Retry-After") == "" {
				t.Fatalf("%s: %s into a directory with a replica away: %d %v", name, path, st, res)
			}
			if _, started := res["transfer"]; started {
				t.Fatalf("%s: the transfer of %s must not have started: %v", name, path, res)
			}
		}
	}
	if r.memberState() != before {
		t.Fatal("a refused transfer changed the source")
	}
}

var errKilledTransfer = errors.New("simulated daemon kill")

func TestTransferKilledBetweenCopyAndDeleteThenRetriedOnBothAPIs(t *testing.T) {
	for _, name := range []string{"user", "admin"} {
		for _, point := range []pool.TransferPoint{pool.TransferAfterCopy, pool.TransferAfterVerify} {
			t.Run(name+"/"+string(point), func(t *testing.T) {
				r := newPromoteRig(t)
				surface := r.surfaces()[name]
				hook := func(p pool.TransferPoint, path string) error {
					if p == point {
						return errKilledTransfer
					}
					return nil
				}
				transferTestHook.Store(&hook)
				st, res, _ := r.promote(surface, "root.txt", "root.txt", nil)
				report, _ := res["transfer"].(map[string]any)
				if st != 500 || num(report, "copied") != 1 || num(report, "source_deleted") != 0 || report["complete"] != false {
					t.Fatalf("killed move: %d %v", st, res)
				}
				// Both copies exist: never neither.
				r.wantPlain(r.picks, "root.txt", "one:root.txt")
				r.wantOn("root.txt", 1)

				// The daemon restarts and the same request is sent again: it finishes the move
				// without writing the bytes a second time.
				transferTestHook.Store(nil)
				r.restart()
				r.client.CloseIdleConnections()
				surface = r.adminBase + FilesPrefix // the rig's restart brings the admin site back
				gen := r.catalogDirs()["picks"]["generation"]
				st, res, _ = r.promote(surface, "root.txt", "root.txt", nil)
				if st != 200 || num(res, "copied") != 0 || num(res, "already_present") != 1 || num(res, "source_deleted") != 1 {
					t.Fatalf("retry: %d %v", st, res)
				}
				r.wantPlain(r.picks, "root.txt", "one:root.txt")
				r.wantNowhere("root.txt")
				if after := r.catalogDirs()["picks"]["generation"]; fmt.Sprint(after) != fmt.Sprint(gen) {
					t.Fatalf("the retry committed to the destination again: generation %v -> %v", gen, after)
				}
			})
		}
	}

	// A folder, killed after the copy of its second file: every file is on at least one side,
	// the report says what stayed, and the retry completes the move.
	r := newPromoteRig(t)
	n := 0
	hook := func(p pool.TransferPoint, path string) error {
		if p == pool.TransferAfterCopy {
			if n++; n == 2 {
				return errKilledTransfer
			}
		}
		return nil
	}
	transferTestHook.Store(&hook)
	st, res, _ := r.promote(r.userBase, "shoot-a", "shoot-a", nil)
	report, _ := res["transfer"].(map[string]any)
	if st != 500 || num(report, "files") != 4 || num(report, "copied") != 2 || num(report, "source_deleted") != 1 ||
		num(report, "failed_count") != 1 || num(report, "remaining_count") != 2 || report["source_removed"] != false {
		t.Fatalf("killed folder move: %d %v", st, res)
	}
	atDst := r.plain(r.picks)
	for _, rel := range []string{"IMG_1.CR3", "IMG_2.CR3", "sub/IMG_4.CR3", "sub/deep/IMG_3.CR3"} {
		if !strings.Contains(atDst, "shoot-a/"+rel+":") && len(r.holders("shoot-a/"+rel)) == 0 {
			t.Fatalf("%s is on neither side", rel)
		}
	}
	for _, p := range asStrings(report["remaining"]) {
		if len(r.holders(p)) != 1 {
			t.Fatalf("%s is reported as remaining but is not at the source", p)
		}
	}
	transferTestHook.Store(nil)
	r.restart()
	r.client.CloseIdleConnections()
	st, res, _ = r.promote(r.adminBase+FilesPrefix, "shoot-a", "shoot-a", nil)
	// One file had been moved completely, one was on both sides, two were still to go.
	if st != 200 || res["complete"] != true || num(res, "files") != 3 || num(res, "copied") != 2 || num(res, "already_present") != 1 ||
		num(res, "source_deleted") != 3 || res["source_removed"] != true {
		t.Fatalf("retry of the folder move: %d %v", st, res)
	}
	for _, rel := range []string{"IMG_1.CR3", "IMG_2.CR3", "sub/IMG_4.CR3", "sub/deep/IMG_3.CR3"} {
		r.wantNowhere("shoot-a/" + rel)
	}
	if strings.Count(r.plain(r.picks), "shoot-a/") != 4 {
		t.Fatalf("destination after the retry: %s", r.plain(r.picks))
	}
}

func TestTransferACopyThatDoesNotReadBackNeverDeletesTheSource(t *testing.T) {
	r := newPromoteRig(t)
	sum := sumOf("one:root.txt")
	// Both replicas of the copy are damaged after the core committed it and before it is read back.
	hook := func(p pool.TransferPoint, path string) error {
		if p == pool.TransferAfterCopy {
			for _, s := range []string{r.storeC, r.storeD} {
				obj := filepath.Join(s, "objects", sum[:2], sum)
				if err := os.Chmod(obj, 0o600); err != nil {
					t.Errorf("the object of the copy on %s: %v", s, err)
				}
				_ = os.WriteFile(obj, []byte(strings.Repeat("X", len("one:root.txt"))), 0o600)
			}
		}
		return nil
	}
	transferTestHook.Store(&hook)
	for _, surface := range []string{r.userBase, r.adminBase + FilesPrefix} {
		st, res, _ := r.promote(surface, "root.txt", "root.txt", nil)
		report, _ := res["transfer"].(map[string]any)
		if st < 500 || num(report, "source_deleted") != 0 {
			t.Fatalf("a copy that does not read back: %d %v", st, res)
		}
		r.wantOn("root.txt", 1)
		r.content("root.txt", "one:root.txt")
		// The second surface is the retry: the row of the same content is found at the
		// destination, it does not read back either, and the source stays again.
		transferTestHook.Store(nil)
	}
}

func TestTransferOtherDirectionsOnBothAPIs(t *testing.T) {
	r := newPromoteRig(t)
	alt, _ := r.createPool("alt")
	altMembers := r.members2(alt)
	docs := r.cli("mkdir", "docs", "2")["id"].(string)
	altHolders := func(path string) int {
		n := 0
		for _, m := range altMembers {
			for _, f := range asObjects(r.cli("list", m.DirID)["files"]) {
				if f["path"] == path {
					n++
				}
			}
		}
		return n
	}

	// Replicated to shared, through placement: a sidecar lands with its raw file, and a folder
	// lands on one member.
	r.seed(r.picks, "IMG_2.xmp", "sidecar of two")
	r.seed(r.picks, "day-1/a.CR3", "day one a")
	r.seed(r.picks, "day-1/b.CR3", "day one b")
	st, res, _ := r.transfer(r.userBase, r.picks, map[string]any{"path": "IMG_2.xmp", "to_dir": r.id, "new_path": "shoot-a/IMG_2.xmp"})
	if st != 200 || num(res, "source_deleted") != 1 || res["id"] != r.picks || res["to_dir"] != r.id {
		t.Fatalf("file into the shared directory: %d %v", st, res)
	}
	r.wantOn("shoot-a/IMG_2.xmp", 2)
	r.content("shoot-a/IMG_2.xmp", "sidecar of two")
	st, res, _ = r.transfer(r.adminBase+FilesPrefix, r.picks, map[string]any{"path": "day-1", "to_dir": r.id})
	if st != 200 || res["complete"] != true || num(res, "copied") != 2 || res["source_removed"] != true {
		t.Fatalf("folder into the shared directory: %d %v", st, res)
	}
	a, b := r.holders("day-1/a.CR3"), r.holders("day-1/b.CR3")
	if len(a) != 1 || len(b) != 1 || a[0] != b[0] {
		t.Fatalf("the folder must be on one member: %v %v", a, b)
	}
	if r.plain(r.picks) != "" {
		t.Fatalf("the plain source must be empty: %s", r.plain(r.picks))
	}
	// One path, one member: an existing path is replaced where it lives.
	r.seed(r.picks, "one.CR3", "one, edited")
	st, res, _ = r.transfer(r.userBase, r.picks, map[string]any{"path": "one.CR3", "to_dir": r.id, "new_path": "shoot-a/IMG_1.CR3", "copy": true})
	wantError(t, "existing path without overwrite", st, res, 409, "exists")
	st, res, _ = r.transfer(r.userBase, r.picks, map[string]any{"path": "one.CR3", "to_dir": r.id, "new_path": "shoot-a/IMG_1.CR3", "copy": true, "overwrite": true})
	if st != 200 || res["dest_existed"] != true {
		t.Fatalf("existing path with overwrite: %d %v", st, res)
	}
	r.wantOn("shoot-a/IMG_1.CR3", 1)
	r.content("shoot-a/IMG_1.CR3", "one, edited")

	// Shared to shared.
	st, res, _ = r.transfer(r.userBase, r.id, map[string]any{"path": "shoot-a", "to_dir": alt})
	if st != 200 || res["complete"] != true || num(res, "copied") != 5 || res["source_removed"] != true {
		t.Fatalf("shared to shared: %d %v", st, res)
	}
	for _, rel := range []string{"IMG_1.CR3", "IMG_2.CR3", "IMG_2.xmp", "sub/IMG_4.CR3", "sub/deep/IMG_3.CR3"} {
		if altHolders("shoot-a/"+rel) != 1 {
			t.Fatalf("shoot-a/%s is on %d members of the destination", rel, altHolders("shoot-a/"+rel))
		}
		r.wantNowhere("shoot-a/" + rel)
	}

	// Replicated to replicated.
	st, res, _ = r.transfer(r.adminBase+FilesPrefix, r.picks, map[string]any{"path": "one.CR3", "to_dir": docs, "new_path": "one.CR3"})
	if st != 200 || num(res, "source_deleted") != 1 {
		t.Fatalf("replicated to replicated: %d %v", st, res)
	}
	r.wantPlain(docs, "one.CR3", "one, edited")
	if r.plain(r.picks) != "" {
		t.Fatalf("picks must be empty: %s", r.plain(r.picks))
	}
}

func TestPoolUploadGroupHeaderOnBothAPIs(t *testing.T) {
	w := newPoolWrites(t)
	docs := w.cli("mkdir", "docs", "2")["id"].(string)
	group := func(g string) map[string]string { return map[string]string{pool.GroupHeader: g} }
	for name, surface := range w.surfaces() {
		day1, day2 := "day-1-"+name, "day-2-"+name
		// The first shoot starts on member 2, which has the most room; then member 1 has.
		w.setAvail(50*testGiB, 80*testGiB)
		w.mustUpload(surface, day1+"/IMG_1.CR3", "one of day 1", 2)
		w.setAvail(90*testGiB, 60*testGiB)
		w.mustUpload(surface, day2+"/IMG_5.CR3", "five of day 2", 1)

		// With the header the file follows the named group; its path is the one of the request.
		st, res, _ := w.upload(surface, day2+"/IMG_6.CR3", "six of day 2", group(day1))
		if st != 201 || res["id"] != w.id || res["path"] != day2+"/IMG_6.CR3" {
			t.Fatalf("%s: upload with a group: %d %v", name, st, res)
		}
		w.wantOn(day2+"/IMG_6.CR3", 2)
		w.content(day2+"/IMG_6.CR3", "six of day 2")
		// The stem still comes first, and an existing path stays where it is.
		if st, _, _ = w.upload(surface, day2+"/IMG_5.xmp", "sidecar", group(day1)); st != 201 {
			t.Fatalf("%s: sidecar with a group: %d", name, st)
		}
		w.wantOn(day2+"/IMG_5.xmp", 1)
		if st, _, _ = w.upload(surface, day2+"/IMG_5.CR3", "five, again", group(day1)); st != 201 {
			t.Fatalf("%s: overwrite with a group: %d", name, st)
		}
		w.wantOn(day2+"/IMG_5.CR3", 1)
		// An absent-only create with a group whose folder the member does not hold yet.
		hdrs := group(day1)
		hdrs["If-None-Match"] = "*"
		if st, res, _ = w.upload(surface, day2+"/IMG_7.CR3", "seven", hdrs); st != 201 {
			t.Fatalf("%s: absent-only create with a group: %d %v", name, st, res)
		}
		w.wantOn(day2+"/IMG_7.CR3", 2)

		// A value that is not a relative folder path is 400, and nothing is stored.
		before := w.memberState()
		for _, bad := range []string{"/" + day1, day1 + "/", "a//b", "../x", `a\b`} {
			st, res, _ := w.upload(surface, day2+"/bad.CR3", "bad", group(bad))
			wantError(t, name+": group "+bad, st, res, 400, "invalid_argument")
		}
		if w.memberState() != before {
			t.Fatalf("%s: a refused upload stored something", name)
		}
		// For a plain directory the header is ignored, whatever it holds.
		if st, res, _, _ := w.send("PUT", surface+"/v1/dirs/"+docs+"/files/grouped-"+name+".txt", []byte("x"), group("../x")); st != 201 {
			t.Fatalf("%s: the header on a plain directory: %d %v", name, st, res)
		}
	}
}

// Two moves of the same bytes between two plain directories in opposite directions, at the same
// time and on both surfaces: exactly one copy stays live.
func TestTransferOppositeMovesOfTheSameBytesKeepOneCopy(t *testing.T) {
	r := newPromoteRig(t)
	docs := r.cli("mkdir", "docs", "2")["id"].(string)
	for round := 0; round < 5; round++ {
		name := fmt.Sprintf("same-%d.bin", round)
		r.seed(r.picks, name, "the same bytes")
		r.seed(docs, name, "the same bytes")
		done := make(chan int, 2)
		go func() {
			st, _, _ := r.transfer(r.userBase, r.picks, map[string]any{"path": name, "to_dir": docs})
			done <- st
		}()
		go func() {
			st, _, _ := r.transfer(r.adminBase+FilesPrefix, docs, map[string]any{"path": name, "to_dir": r.picks})
			done <- st
		}()
		a, b := <-done, <-done
		inPicks := strings.Contains(r.plain(r.picks), name+":")
		inDocs := strings.Contains(r.plain(docs), name+":")
		if inPicks == inDocs {
			t.Fatalf("round %d: live in picks: %v, in docs: %v (statuses %d, %d)", round, inPicks, inDocs, a, b)
		}
		if a != 200 || b != 200 {
			t.Fatalf("round %d: statuses %d and %d", round, a, b)
		}
	}
}

// Every file of a folder was moved, but the emptied folder cannot be removed: member 2 holds a
// file where member 1 holds a folder (made by hand). The answer is a success that says so.
func TestTransferReportsASourceFolderThatWasLeft(t *testing.T) {
	r := newPromoteRig(t)
	r.seed(r.members[0].DirID, "odd/x/inner.CR3", "inner")
	r.seed(r.members[1].DirID, "odd/x", "a file where member 1 has a folder")
	st, res, _ := r.promote(r.userBase, "odd", "odd", nil)
	left, _ := res["source_left"].(string)
	if st != 200 || res["complete"] != true || num(res, "source_deleted") != 1 || res["source_removed"] != false || !strings.Contains(left, "still holds a file") {
		t.Fatalf("move: %d %v", st, res)
	}
	r.wantPlain(r.picks, "odd/x/inner.CR3", "inner")
	if got := fmt.Sprint(r.cli("list", r.members[1].DirID)["files"]); !strings.Contains(got, "odd/x") {
		t.Fatalf("the file the listing did not show must still be on member 2: %s", got)
	}
	if len(r.journal()) != 0 {
		t.Fatalf("nothing may be deleted at the source: %+v", r.journal())
	}
}

// Phase 4 gave a shared directory states. Only a live one is a source or a destination of a
// transfer; a deleted one (and one under review) answers 404 like on every files route, and a
// restored one with a member still in the bin is read-only.
func TestTransferOnlyTakesALiveSharedDirectoryThatIsWholeOnBothAPIs(t *testing.T) {
	r := newPromoteRig(t)
	r.seed(r.picks, "pick.bin", "pick")
	picks := r.plain(r.picks)
	unchanged := func(when string) {
		t.Helper()
		if got := r.plain(r.picks); got != picks {
			t.Fatalf("%s: the plain directory changed:\n%s\n--\n%s", when, picks, got)
		}
	}
	type tc struct {
		what string
		dir  string
		body map[string]any
	}
	notServed := func(when string) {
		t.Helper()
		for name, surface := range r.surfaces() {
			for _, c := range []tc{
				{"move out of it", r.id, map[string]any{"path": "root.txt", "to_dir": r.picks}},
				{"copy out of it", r.id, map[string]any{"path": "root.txt", "to_dir": r.picks, "copy": true}},
				{"folder copy out of it", r.id, map[string]any{"path": "shoot-a", "to_dir": r.picks, "copy": true}},
				{"copy into it", r.picks, map[string]any{"path": "pick.bin", "to_dir": r.id, "copy": true}},
				{"move into it", r.picks, map[string]any{"path": "pick.bin", "to_dir": r.id, "overwrite": true}},
				// Its members stay unaddressable, in the bin or not.
				{"out of a member", r.members[0].DirID, map[string]any{"path": "root.txt", "to_dir": r.picks, "copy": true}},
				{"into a member", r.picks, map[string]any{"path": "pick.bin", "to_dir": r.members[0].DirID, "copy": true}},
			} {
				st, res, _ := r.transfer(surface, c.dir, c.body)
				if st != 404 || res["error"] != "not_found" || res["transfer"] != nil {
					t.Fatalf("%s: %s: %s: %d %v, want 404 not_found", when, name, c.what, st, res)
				}
			}
		}
		unchanged(when)
	}

	// Deleted: every member is in the bin.
	if st, res := r.adminAPI("POST", "/api/pools/"+r.id+"/delete", nil); st != 200 || res["pending_members"] != float64(0) {
		t.Fatalf("delete: %d %v", st, res)
	}
	notServed("deleted")

	// Restored while the store of member 2 is away: member 1 is back, member 2 stays in the bin.
	r.away()
	away := true
	t.Cleanup(func() {
		if away {
			_ = os.Rename(r.storeB+".away", r.storeB)
		}
	})
	if st, res := r.adminAPI("POST", "/api/pools/"+r.id+"/restore", nil); st != 200 || res["state"] != "live" || res["pending_members"] != float64(1) {
		t.Fatalf("restore with a member away: %d %v", st, res)
	}
	if got := r.where(r.members); got != "live bin" {
		t.Fatalf("members: %s", got)
	}
	member1 := fmt.Sprint(r.cli("list", r.members[0].DirID)["files"])
	for name, surface := range r.surfaces() {
		for _, c := range []tc{
			// No destination: a new file could take a path that is live on the member in the bin.
			{"copy into it", r.picks, map[string]any{"path": "pick.bin", "to_dir": r.id, "copy": true}},
			{"move into it", r.picks, map[string]any{"path": "pick.bin", "to_dir": r.id}},
			// No source of a move: the delete at the source is a write.
			{"move of a file out of it", r.id, map[string]any{"path": "root.txt", "to_dir": r.picks}},
			{"move of a folder out of it", r.id, map[string]any{"path": "shoot-a", "to_dir": r.picks}},
			// No source of a folder copy: the part on the member in the bin would be left out.
			{"copy of a folder out of it", r.id, map[string]any{"path": "shoot-a", "to_dir": r.picks, "copy": true}},
		} {
			st, res, hdr := r.transfer(surface, c.dir, c.body)
			if st != 503 || res["error"] != "replica_unavailable" || hdr.Get("Retry-After") != "30" {
				t.Fatalf("%s: %s while a member is still in the bin: %d %v Retry-After=%q", name, c.what, st, res, hdr.Get("Retry-After"))
			}
		}
		// What the member in the bin holds is not there, as for a download.
		st, res, _ := r.promote(surface, "shoot-a/IMG_2.CR3", "IMG_2.CR3", map[string]any{"copy": true})
		if st != 404 || res["error"] != "not_found" {
			t.Fatalf("%s: copy of a file on the member in the bin: %d %v", name, st, res)
		}
		unchanged(name + ", a member still in the bin")
		if got := fmt.Sprint(r.cli("list", r.members[0].DirID)["files"]); got != member1 {
			t.Fatalf("%s: a refused transfer changed the member that is back: %s", name, got)
		}
		// A file on the member that is back is copied, like it is downloaded.
		st, res, _ = r.promote(surface, "root.txt", "root-"+name+".txt", map[string]any{"copy": true})
		if st != 200 || res["complete"] != true || num(res, "copied") != 1 || num(res, "source_deleted") != 0 {
			t.Fatalf("%s: copy of a file on the member that is back: %d %v", name, st, res)
		}
		r.wantPlain(r.picks, "root-"+name+".txt", "one:root.txt")
		picks = r.plain(r.picks)
	}
	r.content("root.txt", "one:root.txt")

	// The store returns: the member is restored, and the shared directory takes part again.
	r.back()
	away = false
	r.svc.Pools.reconcile("test")
	if got := r.where(r.members); got != "live live" || r.svc.Pools.journal.HasPending(r.id) {
		t.Fatalf("after the store returned: %s (%s)", got, r.journalKinds())
	}
	st, res, _ := r.transfer(r.userBase, r.picks, map[string]any{"path": "pick.bin", "to_dir": r.id, "copy": true})
	if st != 200 || res["complete"] != true || num(res, "copied") != 1 {
		t.Fatalf("copy into the restored shared directory: %d %v", st, res)
	}
	r.content("pick.bin", "pick")
	st, res, _ = r.promote(r.userBase, "shoot-a", "shoot-a", nil)
	if st != 200 || res["complete"] != true || res["source_removed"] != true {
		t.Fatalf("folder move out of the restored shared directory: %d %v", st, res)
	}
	r.wantPlain(r.picks, "shoot-a/IMG_2.CR3", "two:shoot-a/IMG_2.CR3")
	picks = r.plain(r.picks)

	// Under review (a registry rebuilt with mixed bin state): not served, so no transfer.
	if err := r.svc.Pools.store.Update(func(reg *pool.Registry) error {
		reg.Pool(r.id).State = pool.StateNeedsReview
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	notServed("under review")
}

// Shared to shared over the daemon's WebDAV share: the one combination of the four that the
// in-process WebDAV tests of linux/dav (one shared directory) do not reach.
func TestTransferSharedToSharedOverTheDaemonShare(t *testing.T) {
	r := newPromoteRig(t)
	share := r.share(nil)
	alt, _ := r.createPool("alt")
	altMembers := r.members2(alt)
	r.caps.mu.Lock()
	for _, m := range altMembers {
		r.caps.avail[m.DirID] = 40 * testGiB
	}
	r.caps.mu.Unlock()
	altHolders := func(path string) int {
		n := 0
		for _, m := range altMembers {
			for _, f := range asObjects(r.cli("list", m.DirID)["files"]) {
				if f["path"] == path {
					n++
				}
			}
		}
		return n
	}
	xfer := func(method, from, to string, want int) {
		t.Helper()
		if st, body := r.dav(method, share+from, map[string]string{"Destination": share + to}, ""); st != want {
			t.Fatalf("%s %s -> %s: %d, want %d\n%s", method, from, to, st, want, body)
		}
	}
	tree := map[string]string{
		"IMG_1.CR3": "one:shoot-a/IMG_1.CR3", "IMG_2.CR3": "two:shoot-a/IMG_2.CR3",
		"sub/IMG_4.CR3": "two:shoot-a/sub/IMG_4.CR3", "sub/deep/IMG_3.CR3": "one:shoot-a/sub/deep/IMG_3.CR3",
	}

	// A file.
	xfer("MOVE", "/raw/shoot-b/x.bin", "/alt/x.bin", 201)
	if altHolders("x.bin") != 1 {
		t.Fatalf("x.bin is on %d members of the destination", altHolders("x.bin"))
	}
	r.wantNowhere("shoot-b/x.bin")
	if st, body := r.dav("GET", share+"/alt/x.bin", nil, ""); st != 200 || body != "two:shoot-b/x.bin" {
		t.Fatalf("GET of the moved file: %d %q", st, body)
	}

	// A folder spread over both members of the source: COPY keeps it, MOVE removes it.
	xfer("COPY", "/raw/shoot-a", "/alt/shoot-a", 201)
	for rel, content := range tree {
		if altHolders("shoot-a/"+rel) != 1 || len(r.holders("shoot-a/"+rel)) != 1 {
			t.Fatalf("after COPY, shoot-a/%s: %d holders at the destination, %v at the source", rel, altHolders("shoot-a/"+rel), r.holders("shoot-a/"+rel))
		}
		if st, body := r.dav("GET", share+"/alt/shoot-a/"+rel, nil, ""); st != 200 || body != content {
			t.Fatalf("GET of the copy of shoot-a/%s: %d %q", rel, st, body)
		}
	}
	xfer("MOVE", "/raw/shoot-a", "/alt/moved", 201)
	for rel, content := range tree {
		if altHolders("moved/"+rel) != 1 {
			t.Fatalf("after MOVE, moved/%s is on %d members of the destination", rel, altHolders("moved/"+rel))
		}
		r.wantNowhere("shoot-a/" + rel)
		if st, body := r.dav("GET", share+"/alt/moved/"+rel, nil, ""); st != 200 || body != content {
			t.Fatalf("GET of moved/%s: %d %q", rel, st, body)
		}
	}
	if st, _ := r.dav("PROPFIND", share+"/raw/shoot-a", map[string]string{"Depth": "0"}, ""); st != 404 {
		t.Fatalf("the moved source folder is still there: %d", st)
	}
	if got := r.checkKinds(); got != "" {
		t.Fatalf("pool check after the transfers: %s", got)
	}
}
