// Durability fault matrix for the real v2 okdiskctl, against isolated disposable stores.
//
// Migrated faithfully from linux/tests/durability_fault_test.py.
// Every scenario creates its own temporary root (stores, STATE, inputs, outputs),
// injects ENOSPC/EDQUOT/EIO via the subprocess-local LD_PRELOAD shim (durability_fault_shim.c)
// for paths below one chosen directory, verifies that each injected fault actually fired,
// keeps external SHA-256 expectations outside the system under test, checks get output
// byte-for-byte, re-checks after subsequent writes, and re-checks after a fresh DB recovery.
package faultmatrix

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"okdisk/tests/faultutil"
	"okdisk/tests/testutil"
)

func TestMain(m *testing.M) {
	code := m.Run()
	if err := faultutil.FlushEvidence(); err != nil {
		fmt.Fprintf(os.Stderr, "FlushEvidence: %v\n", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

func intPtr(v int) *int       { return &v }
func strPtr(v string) *string { return &v }

func mustReadFile(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return b
}

func mustWriteFile(t *testing.T, p string, data []byte, perm os.FileMode) {
	t.Helper()
	if err := os.WriteFile(p, data, perm); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func mustMkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.Mkdir(p, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
}

func mustMkdirAll(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o700); err != nil {
		t.Fatalf("mkdirAll %s: %v", p, err)
	}
}

func mustRemove(t *testing.T, p string) {
	t.Helper()
	if err := os.Remove(p); err != nil {
		t.Fatalf("remove %s: %v", p, err)
	}
}

func mustChmod(t *testing.T, p string, perm os.FileMode) {
	t.Helper()
	if err := os.Chmod(p, perm); err != nil {
		t.Fatalf("chmod %s: %v", p, err)
	}
}

func mustListDirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

func listDirNamesIfExists(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("readdir %s: %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func isRegularFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func mustTree(t *testing.T, root string) map[string]testutil.TreeEntry {
	t.Helper()
	snap, err := testutil.TreeSnapshot(root)
	if err != nil {
		t.Fatalf("TreeSnapshot(%s): %v", root, err)
	}
	return snap
}

func assertEqualStoresTree(t *testing.T, got, want map[string]map[string]testutil.TreeEntry, msg string) {
	t.Helper()
	if !faultutil.EqualStoresTree(got, want) {
		t.Fatalf("%s: store trees differ", msg)
	}
}

func dirMapByID(rb map[string]any) map[string]map[string]any {
	out := make(map[string]map[string]any)
	for _, raw := range testutil.Slice(rb, "dirs") {
		if m, ok := raw.(map[string]any); ok {
			out[testutil.Str(m, "id")] = m
		}
	}
	return out
}

func dirStates(rb map[string]any) map[string]string {
	out := make(map[string]string)
	for _, raw := range testutil.Slice(rb, "dirs") {
		if m, ok := raw.(map[string]any); ok {
			out[testutil.Str(m, "id")] = testutil.Str(m, "state")
		}
	}
	return out
}

func truncStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return string(b)
}

func containsStr(ss []string, target string) bool {
	for _, s := range ss {
		if s == target {
			return true
		}
	}
	return false
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\r\n"), "\n")
	if len(lines) == 0 {
		return ""
	}
	return lines[len(lines)-1]
}

func dbPathOf(r *faultutil.Rig, state ...string) string {
	st := r.State
	if len(state) > 0 && state[0] != "" {
		st = state[0]
	}
	return filepath.Join(st, "okdisk.db")
}

func cloneFault(base faultutil.FaultSpec, extra faultutil.FaultSpec) faultutil.FaultSpec {
	out := make(faultutil.FaultSpec, len(base)+len(extra))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// ======================================================================================
// 1. Bitrot (one copy vs both copies), verified GET, scrub (check) and repair
// ======================================================================================

func TestBitrotOneCopyFlippedBitGetCheckRepair(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	big, small := r.Exp[d]["big.bin"], r.Exp[d]["small.txt"]

	// bit flip mid-file of big.bin on the FIRST member, last byte of small.txt on the second
	pBig := r.Obj(r.PathOf(m[0]), testutil.SHA256Hex(big))
	pSmall := r.Obj(r.PathOf(m[1]), testutil.SHA256Hex(small))
	r.Flip(pBig, intPtr(200*1024+3))
	r.Flip(pSmall, intPtr(-1))
	rotten := map[string]string{
		m[0]: testutil.SHA256Hex(mustReadFile(t, pBig)),
		m[1]: testutil.SHA256Hex(mustReadFile(t, pSmall)),
	}

	doc, data := r.Get(d, "big.bin", faultutil.RunOpts{})
	if !bytes.Equal(data, big) {
		t.Fatalf("get big.bin returned wrong bytes (len %d vs %d)", len(data), len(big))
	}
	if !testutil.Bool(doc, "degraded") {
		t.Fatalf("expected degraded read for big.bin: %v", doc)
	}
	failed := testutil.Slice(doc, "failed_replicas")
	if len(failed) != 1 {
		t.Fatalf("expected 1 failed_replica, got %v", doc)
	}
	fr, _ := failed[0].(map[string]any)
	if testutil.Str(fr, "store") != m[0] || testutil.Str(fr, "reason") != "hash_mismatch" {
		t.Fatalf("unexpected failed_replicas: %v", failed)
	}
	if testutil.Str(doc, "source_store") != m[1] {
		t.Fatalf("source_store=%q want %q", testutil.Str(doc, "source_store"), m[1])
	}

	doc, data = r.Get(d, "small.txt", faultutil.RunOpts{})
	if !bytes.Equal(data, small) {
		t.Fatalf("get small.txt returned wrong bytes")
	}
	if testutil.Bool(doc, "degraded") {
		t.Fatalf("first copy is fine: no fallback needed: %v", doc)
	}
	r.Evidence(map[string]any{"get_one_copy_rotten": doc})

	chk := r.CheckHealthy("", false)
	r.Evidence(map[string]any{"check_detects": truncStr(mustJSON(t, chk), 400)})

	rep := r.OK("repair", d)
	if !testutil.Bool(rep, "complete") {
		t.Fatalf("repair not complete: %v", rep)
	}
	if testutil.Int(rep, "objects_copied") != 2 {
		t.Fatalf("objects_copied=%d want 2: %v", testutil.Int(rep, "objects_copied"), rep)
	}

	// the damaged copies were quarantined, not destroyed
	for _, sid := range m {
		q := filepath.Join(r.PathOf(sid), "quarantine")
		names := mustListDirNames(t, q)
		var hashes []string
		for _, n := range names {
			hashes = append(hashes, testutil.SHA256Hex(mustReadFile(t, filepath.Join(q, n))))
		}
		if len(hashes) != 1 || hashes[0] != rotten[sid] {
			t.Fatalf("the damaged copy must be preserved byte-for-byte in quarantine/: got %v want [%s]", hashes, rotten[sid])
		}
	}

	r.CheckHealthy("", true)
	r.Verify(d, "", false, false)
	r.VerifyOnStores(d)
	r.PutOK(d, "after.txt", []byte("written after repair"))
	r.Verify(d, "", false, false)
	r.FreshRecovery(nil, "ok", false)
}

func TestBitrotOneCopyRottenDBLostRebuildThenRepair(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	r.Flip(r.Obj(r.PathOf(m[1]), testutil.SHA256Hex(r.Exp[d]["big.bin"])), nil)
	mustRemove(t, dbPathOf(r))

	cand, rb := r.Rebuild(r.Paths, faultutil.RunOpts{ExpectOK: true})
	st := dirStates(rb)
	if st[d] != "needs_repair" {
		t.Fatalf("rebuild state=%q want needs_repair: %v", st[d], rb)
	}
	r.OK("promote", cand)
	r.Verify(d, "", true, false)
	r.Put(d, "blocked", []byte("x"), "", faultutil.RunOpts{ExpectErr: []string{"replica_stale"}})
	r.OK("repair", d)
	r.CheckHealthy("", true)
	r.PutOK(d, "after", []byte("after rebuild+repair"))
	r.Verify(d, "", false, false)
	r.FreshRecovery(nil, "ok", false)
}

func TestBitrotOneCopyTruncatedOrMissing(t *testing.T) {
	for _, mode := range []string{"truncate0", "truncate_half", "unlink"} {
		t.Run(mode, func(t *testing.T) {
			r := faultutil.NewRig(t, 3)
			d := r.SetupDir(2, "docs", nil)
			m := r.Members(d)
			p := r.Obj(r.PathOf(m[0]), testutil.SHA256Hex(r.Exp[d]["big.bin"]))
			mustChmod(t, p, 0o600)
			if mode == "unlink" {
				mustRemove(t, p)
			} else {
				var sz int64
				if mode == "truncate_half" {
					st, err := os.Stat(p)
					if err != nil {
						t.Fatalf("stat %s: %v", p, err)
					}
					sz = st.Size() / 2
				}
				if err := os.Truncate(p, sz); err != nil {
					t.Fatalf("truncate %s: %v", p, err)
				}
			}
			doc, data := r.Get(d, "big.bin", faultutil.RunOpts{})
			if !bytes.Equal(data, r.Exp[d]["big.bin"]) {
				t.Fatalf("get big.bin returned wrong bytes")
			}
			if !testutil.Bool(doc, "degraded") {
				t.Fatalf("expected degraded read: %v", doc)
			}
			wantReason := "hash_mismatch"
			if mode == "unlink" {
				wantReason = "object_missing"
			}
			failed := testutil.Slice(doc, "failed_replicas")
			if len(failed) == 0 {
				t.Fatalf("expected failed_replicas: %v", doc)
			}
			fr, _ := failed[0].(map[string]any)
			if testutil.Str(fr, "reason") != wantReason {
				t.Fatalf("reason=%q want %q: %v", testutil.Str(fr, "reason"), wantReason, doc)
			}
			r.CheckHealthy("", false)
			rep := r.OK("repair", d)
			if !testutil.Bool(rep, "complete") {
				t.Fatalf("repair not complete: %v", rep)
			}
			r.Verify(d, "", false, false)
			r.VerifyOnStores(d)
			r.CheckHealthy("", true)
			r.Evidence(map[string]any{"mode": mode, "ok": true})
		})
	}
}

func TestBitrotBothCopiesRottenRefusedAndPreserved(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	big := r.Exp[d]["big.bin"]
	damaged := make(map[string]bool)
	for i, sid := range m {
		p := r.Obj(r.PathOf(sid), testutil.SHA256Hex(big))
		r.Flip(p, intPtr(1000+i))
		damaged[testutil.SHA256Hex(mustReadFile(t, p))] = true
	}

	// a pre-existing output file must survive a refused read untouched
	out := r.OutPath()
	mustWriteFile(t, out, []byte("precious user file"), 0o600)
	doc, _ := r.Get(d, "big.bin", faultutil.RunOpts{}, out)
	if testutil.Bool(doc, "ok") {
		t.Fatalf("expected failed get, got %v", doc)
	}
	if testutil.Str(doc, "error") != "replica_unavailable" {
		t.Fatalf("error=%q want replica_unavailable: %v", testutil.Str(doc, "error"), doc)
	}
	if got := mustReadFile(t, out); !bytes.Equal(got, []byte("precious user file")) {
		t.Fatalf("existing output file modified: %q", string(got))
	}
	outEntries := mustListDirNames(t, filepath.Dir(out))
	if len(outEntries) != 1 || outEntries[0] != filepath.Base(out) {
		t.Fatalf("tmp output left behind: %v", outEntries)
	}
	r.Evidence(map[string]any{"get_both_rotten": doc})

	// other files are unaffected
	for _, k := range []string{"small.txt", "dir/empty"} {
		_, data := r.Get(d, k, faultutil.RunOpts{})
		if !bytes.Equal(data, r.Exp[d][k]) {
			t.Fatalf("get %s returned wrong bytes", k)
		}
	}
	r.CheckHealthy("", false)
	rep := r.OK("repair", d)
	if testutil.Bool(rep, "complete") {
		t.Fatalf("repair unexpectedly complete: %v", rep)
	}
	r.Evidence(map[string]any{"repair_both_rotten": rep})

	// nothing destroyed: both damaged copies still exist somewhere on their stores
	found := make(map[string]bool)
	for _, sid := range m {
		for _, te := range mustTree(t, r.PathOf(sid)) {
			if damaged[te.Digest] {
				found[te.Digest] = true
			}
		}
	}
	if len(found) != len(damaged) {
		t.Fatalf("a damaged copy was deleted instead of preserved: found=%v damaged=%v", found, damaged)
	}

	// DB-less rebuild must not call the directory ok
	_, rb := r.Rebuild(r.Paths, faultutil.RunOpts{ExpectOK: true})
	if dirStates(rb)[d] != "needs_repair" {
		t.Fatalf("rebuild state=%q want needs_repair: %v", dirStates(rb)[d], rb)
	}

	// re-putting the known-good bytes heals the path; then everything verifies
	r.PutOK(d, "big.bin", big)
	r.Verify(d, "", false, false)
	r.VerifyOnStores(d)
	r.CheckHealthy("", true)
	r.FreshRecovery(nil, "ok", false)
}

// flipRecordField flips one bit inside the value of field of a commit record (deterministic placement).
// 'format': 'o'->'n' makes the record unparseable; 'time': a digit flips to another digit,
// so the record still parses and validates but no longer has its original hash.
func flipRecordField(t *testing.T, r *faultutil.Rig, path, field string) []byte {
	t.Helper()
	raw := mustReadFile(t, path)
	key := []byte(fmt.Sprintf(`"%s":`, field))
	idx := bytes.Index(raw, key)
	if idx < 0 {
		t.Fatalf("field %q not found in %s", field, path)
	}
	i := idx + len(key)
	if i < len(raw) && raw[i] == '"' {
		i++
	}
	if field == "time" {
		rel := bytes.IndexByte(raw[i:], '}')
		if rel < 0 {
			t.Fatalf("closing brace not found in %s", path)
		}
		i = i + rel - 1 // last digit of the time value
	}
	r.Flip(path, intPtr(i))
	return raw
}

func rotAndRepair(t *testing.T, r *faultutil.Rig, field, which string) (string, map[string]any, map[string]any) {
	t.Helper()
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	r.PutOK(d, "later.txt", []byte("one more generation"))
	g := r.DirStat(d)
	gen := testutil.Int(g, "generation")
	if which != "head" {
		gen = 2
	}
	rec := filepath.Join(r.PathOf(m[1]), "dirs", d, "commits", fmt.Sprintf("%020d.json", gen))
	flipRecordField(t, r, rec, field)
	r.CheckHealthy("", false)
	r.Verify(d, "", false, false) // reads are index-driven: still exact
	rotten := r.StoresTree()
	put := r.Put(d, "x", []byte("must not land"), "", faultutil.RunOpts{})
	if which == "head" {
		if testutil.Bool(put, "ok") {
			t.Fatalf("expected put to fail for head rot: %v", put)
		}
		assertEqualStoresTree(t, r.StoresTree(), rotten, "a refused write changed store bytes")
	} else if testutil.Bool(put, "ok") {
		r.Exp[d]["x"] = []byte("must not land")
	}

	// DB-less view of the same damage (copy of the stores; the originals stay untouched)
	copiesDir := filepath.Join(r.Root, "copies")
	mustMkdirAll(t, copiesDir)
	copies := make([]string, 0, len(r.Paths))
	for _, p := range r.Paths {
		c := filepath.Join(copiesDir, filepath.Base(p))
		if err := testutil.CopyTree(p, c); err != nil {
			t.Fatalf("CopyTree(%s, %s): %v", p, c, err)
		}
		copies = append(copies, c)
	}
	_, rb := r.Rebuild(copies, faultutil.RunOpts{})
	var rbState any = false
	if testutil.Bool(rb, "ok") {
		rbState = dirStates(rb)[d]
	}
	rep := r.OK("repair", d)
	putStatus := testutil.Str(put, "error")
	if putStatus == "" {
		putStatus = "ok"
	}
	var repairMembers [][]string
	for _, raw := range testutil.Slice(rep, "members") {
		xm, _ := raw.(map[string]any)
		repairMembers = append(repairMembers, []string{
			testutil.Str(xm, "result"),
			truncStr(testutil.Str(xm, "error"), 90),
		})
	}
	ev := map[string]any{
		"field":                field,
		"which":                which,
		"put":                  putStatus,
		"repair_complete":      testutil.Bool(rep, "complete"),
		"repair_members":       repairMembers,
		"dbless_rebuild_state": rbState,
	}
	r.Evidence(ev)
	return d, rep, ev
}

func TestBitrotCommitRecordRotUnparseableIsRepaired(t *testing.T) {
	for _, which := range []string{"old", "head"} {
		t.Run(which, func(t *testing.T) {
			r := faultutil.NewRig(t, 3)
			d, rep, ev := rotAndRepair(t, r, "format", which)
			if !testutil.Bool(rep, "complete") {
				t.Fatalf("repair not complete: %v", rep)
			}
			if testutil.Int(rep, "records_copied") < 1 {
				t.Fatalf("records_copied < 1: %v", rep)
			}
			if ev["dbless_rebuild_state"] != "needs_repair" {
				t.Fatalf("dbless_rebuild_state=%v want needs_repair: %v", ev["dbless_rebuild_state"], ev)
			}
			r.CheckHealthy("", true)
			r.PutOK(d, "after.txt", []byte("post repair"))
			r.Verify(d, "", false, false)
			r.VerifyOnStores(d)
			r.FreshRecovery(nil, "ok", false)
		})
	}
}

func TestBitrotCommitRecordRotParseableOneCopy(t *testing.T) {
	// One bit of rot inside a still-valid commit record on ONE replica: the other replica and
	// the authoritative index both hold the verified record, so repair should restore it.
	r := faultutil.NewRig(t, 3)
	type outcome struct {
		which   string
		ev      map[string]any
		healthy bool
	}
	var outcomes []outcome
	for i, which := range []string{"old", "head"} {
		if i > 0 {
			r.Reset(3)
		}
		d, _, ev := rotAndRepair(t, r, "time", which)
		r.Verify(d, "", false, false) // safety holds regardless: reads exact, nothing resurrected
		chk := r.OK("check")
		outcomes = append(outcomes, outcome{which: which, ev: ev, healthy: testutil.Bool(chk, "healthy")})
	}
	var parts []string
	for _, o := range outcomes {
		repComplete, _ := o.ev["repair_complete"].(bool)
		if !repComplete || !o.healthy {
			rm, _ := o.ev["repair_members"].([][]string)
			var m1 any
			if len(rm) > 1 {
				m1 = rm[1]
			}
			parts = append(parts, fmt.Sprintf("%s record -> put=%v, repair=%v, DB-less rebuild=%v",
				o.which, o.ev["put"], m1, o.ev["dbless_rebuild_state"]))
		}
	}
	if len(parts) > 0 {
		t.Fatalf("BLOCKER F3: a single bit flip inside a still-parseable commit record on one replica is treated as divergent history: %s",
			strings.Join(parts, "; "))
	}
}

func TestBitrotReadEIOOneAndBothCopies(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	big := r.Exp[d]["big.bin"]
	f0 := faultutil.FaultSpec{
		"prefix": filepath.Join(r.PathOf(m[0]), "objects"),
		"op":     "read",
		"errno":  "EIO",
	}
	doc, data := r.Get(d, "big.bin", faultutil.RunOpts{Fault: f0})
	r.AssertFired(1)
	if !bytes.Equal(data, big) {
		t.Fatalf("get big.bin returned wrong bytes")
	}
	failed := testutil.Slice(doc, "failed_replicas")
	if len(failed) != 1 {
		t.Fatalf("expected 1 failed_replica: %v", doc)
	}
	fr, _ := failed[0].(map[string]any)
	if testutil.Str(fr, "store") != m[0] || testutil.Str(fr, "reason") != "read_error" {
		t.Fatalf("unexpected failed_replicas: %v", failed)
	}

	// both copies unreadable -> refused, no output
	fAll := faultutil.FaultSpec{
		"prefix": r.Root,
		"match":  "/objects/",
		"op":     "read",
		"errno":  "EIO",
	}
	doc, _ = r.Get(d, "big.bin", faultutil.RunOpts{Fault: fAll})
	r.AssertFired(1)
	if testutil.Bool(doc, "ok") {
		t.Fatalf("expected get to fail: %v", doc)
	}
	if testutil.Str(doc, "error") != "replica_unavailable" {
		t.Fatalf("error=%q want replica_unavailable: %v", testutil.Str(doc, "error"), doc)
	}
	if leftover := mustListDirNames(t, filepath.Join(r.Root, "out")); len(leftover) != 0 {
		t.Fatalf("partial output left: %v", leftover)
	}

	// check under a transient read error reports, without changing bytes
	before := r.StoresTree()
	chk := r.OKOpts(faultutil.RunOpts{Fault: f0}, "check")
	r.AssertFired(1)
	if testutil.Bool(chk, "healthy") {
		t.Fatalf("expected check unhealthy under EIO: %v", chk)
	}
	assertEqualStoresTree(t, r.StoresTree(), before, "check under EIO changed store bytes")
	r.Verify(d, "", false, false)
}

func TestBitrotTransientReadEIOOnEveryCopyDuringRepair(t *testing.T) {
	// A transient EIO on every replica while repair runs must not make good data unreadable
	// once the fault clears.
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	fAll := faultutil.FaultSpec{
		"prefix": r.Root,
		"match":  "/objects/",
		"op":     "read",
		"errno":  "EIO",
	}
	rep := r.Run(faultutil.RunOpts{Fault: fAll}, "repair", d)
	r.AssertFired(1)
	r.Evidence(map[string]any{"repair_under_transient_eio": rep})

	// fault gone: the (never damaged) bytes must be readable again
	doc, _ := r.Get(d, "big.bin", faultutil.RunOpts{})
	if !testutil.Bool(doc, "ok") {
		q := 0
		for _, p := range r.Paths {
			q += len(listDirNamesIfExists(t, filepath.Join(p, "quarantine")))
		}
		r.Evidence(map[string]any{"get_after": doc, "quarantined_files": q})
		t.Fatalf("BLOCKER F2: after a transient read EIO during repair every intact copy of big.bin was moved to quarantine/ and get now fails with %s (%d files in quarantine, no CLI path restores them)",
			testutil.Str(doc, "error"), q)
	}
	r.Verify(d, "", false, false)
}

// ======================================================================================
// 2. Wrong / missing store marker
// ======================================================================================

func markerPath(p string) string {
	return filepath.Join(p, "okdisk-store.json")
}

func assertRefusedWithoutSideEffects(t *testing.T, r *faultutil.Rig, d, expectReason, badPath string) {
	t.Helper()
	st := r.OK("status")
	var bad map[string]any
	for _, raw := range testutil.Slice(st, "stores") {
		sm, _ := raw.(map[string]any)
		if testutil.Str(sm, "path") == badPath {
			bad = sm
			break
		}
	}
	if bad == nil {
		t.Fatalf("store %s not found in status: %v", badPath, st)
	}
	if testutil.Bool(bad, "online") {
		t.Fatalf("expected store %s offline: %v", badPath, bad)
	}
	if testutil.Str(bad, "reason") != expectReason {
		t.Fatalf("store reason=%q want %q: %v", testutil.Str(bad, "reason"), expectReason, bad)
	}
	before := r.StoresTree()
	doc := r.Put(d, "new.txt", []byte("must not land anywhere"), "", faultutil.RunOpts{ExpectErr: []string{"replica_unavailable"}})
	r.Run(faultutil.RunOpts{ExpectErr: []string{"replica_unavailable"}}, "delete", d, "small.txt")
	r.Run(faultutil.RunOpts{ExpectErr: []string{"replica_unavailable"}}, "preflight", d)
	r.Run(faultutil.RunOpts{ExpectErr: []string{"replica_unavailable", "refused", "conflict"}}, "cleanup-plan")
	assertEqualStoresTree(t, r.StoresTree(), before, "a refused write changed bytes on some store")
	r.Verify(d, "", true, false)
	r.Evidence(map[string]any{"reason": expectReason, "put": doc})
}

func TestMarkerMissing(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	p := r.PathOf(r.Members(d)[0])
	saved := mustReadFile(t, markerPath(p))
	mustRemove(t, markerPath(p))
	assertRefusedWithoutSideEffects(t, r, d, "marker_missing", p)
	if fileExists(markerPath(p)) {
		t.Fatalf("marker was silently re-created")
	}
	_, rb := r.Rebuild(r.Paths, faultutil.RunOpts{})
	if testutil.Bool(rb, "ok") {
		t.Fatalf("rebuild must refuse a store path without a marker: %v", rb)
	}
	r.Evidence(map[string]any{"rebuild_without_marker": testutil.Str(rb, "error")})
	mustWriteFile(t, markerPath(p), saved, 0o600)
	r.PutOK(d, "new.txt", []byte("lands once the marker is back"))
	r.Verify(d, "", false, false)
	r.FreshRecovery(nil, "ok", false)
}

func TestMarkerWrongVariants(t *testing.T) {
	variants := []string{"swapped", "foreign_catalog", "invalid_json", "empty_file"}
	for _, v := range variants {
		t.Run(v, func(t *testing.T) {
			r := faultutil.NewRig(t, 3)
			d := r.SetupDir(2, "docs", nil)
			m := r.Members(d)
			p0, p1 := r.PathOf(m[0]), r.PathOf(m[1])
			saved0 := mustReadFile(t, markerPath(p0))
			saved1 := mustReadFile(t, markerPath(p1))
			mustChmod(t, markerPath(p0), 0o600)
			mustChmod(t, markerPath(p1), 0o600)

			var reason string
			switch v {
			case "swapped":
				mustWriteFile(t, markerPath(p0), saved1, 0o600)
				mustWriteFile(t, markerPath(p1), saved0, 0o600)
				reason = "store_id_mismatch"
			case "foreign_catalog":
				other := faultutil.NewRig(t, 1)
				other.RegisterAll()
				foreignMarker := mustReadFile(t, markerPath(other.Paths[0]))
				other.Cleanup()
				mustWriteFile(t, markerPath(p0), foreignMarker, 0o600)
				reason = "catalog_mismatch" // store_id differs too; either reason is a refusal
			case "invalid_json":
				mustWriteFile(t, markerPath(p0), []byte("{not json"), 0o600)
				reason = "marker_invalid"
			case "empty_file":
				mustWriteFile(t, markerPath(p0), []byte{}, 0o600)
				reason = "marker_invalid"
			}

			st := make(map[string]map[string]any)
			for _, raw := range testutil.Slice(r.OK("status"), "stores") {
				sm, _ := raw.(map[string]any)
				st[testutil.Str(sm, "path")] = sm
			}
			if testutil.Bool(st[p0], "online") {
				t.Fatalf("expected %s offline: %v", p0, st[p0])
			}
			gotReason := testutil.Str(st[p0], "reason")
			allowed := []string{reason, "store_id_mismatch", "catalog_mismatch", "marker_invalid"}
			if !containsStr(allowed, gotReason) {
				t.Fatalf("unexpected reason %q (allowed %v): %v", gotReason, allowed, st[p0])
			}
			before := r.StoresTree()
			r.Put(d, "new.txt", []byte("no"), "", faultutil.RunOpts{ExpectErr: []string{"replica_unavailable"}})
			assertEqualStoresTree(t, r.StoresTree(), before, "refused put changed store bytes")
			if v == "swapped" {
				// both members wrong: nothing readable, nothing guessed
				doc, _ := r.Get(d, "small.txt", faultutil.RunOpts{})
				if testutil.Str(doc, "error") != "replica_unavailable" {
					t.Fatalf("expected replica_unavailable, got %v", doc)
				}
			} else {
				r.Verify(d, "", true, false)
			}
			mustWriteFile(t, markerPath(p0), saved0, 0o600)
			mustWriteFile(t, markerPath(p1), saved1, 0o600)
			r.PutOK(d, "new.txt", []byte("after marker restore"))
			r.Verify(d, "", false, false)
			r.FreshRecovery(nil, "ok", false)
			r.Evidence(map[string]any{"variant": v, "reason": gotReason})
		})
	}
}

func TestMarkerBareMountpointNeverWritten(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	p := r.PathOf(r.Members(d)[1])
	r.Hide(p)
	mustMkdir(t, p) // the unmounted mountpoint

	r.Put(d, "x", []byte("must not go to the root fs"), "", faultutil.RunOpts{ExpectErr: []string{"replica_unavailable"}})
	doc, data := r.Get(d, "big.bin", faultutil.RunOpts{})
	if !bytes.Equal(data, r.Exp[d]["big.bin"]) {
		t.Fatalf("get big.bin returned wrong bytes")
	}
	if !testutil.Bool(doc, "degraded") {
		t.Fatalf("expected degraded read: %v", doc)
	}
	rep := r.Run(faultutil.RunOpts{}, "repair", d)
	cp := r.Run(faultutil.RunOpts{}, "cleanup-plan")
	if testutil.Bool(cp, "ok") {
		t.Fatalf("cleanup must refuse a partial view: %v", cp)
	}
	var repEv any = testutil.Str(rep, "error")
	if testutil.HasKey(rep, "complete") {
		repEv = rep["complete"]
	}
	r.Evidence(map[string]any{
		"repair_with_bare_mountpoint": repEv,
		"cleanup":                     testutil.Str(cp, "error"),
	})
	if entries := mustListDirNames(t, p); len(entries) != 0 {
		t.Fatalf("something was written into the bare mountpoint: %v", entries)
	}
	mustRemove(t, p)
	r.Unhide(p)
	r.PutOK(d, "x", []byte("after remount"))
	r.Verify(d, "", false, false)
	r.FreshRecovery(nil, "ok", false)
}

// dir-forget drops a live directory only when every assigned store is missing from disk
// (path_missing / marker_missing). A marker that is wrong, foreign or unreadable is a damaged or
// swapped disk, not a lost one: refused, with the catalog and every store byte-identical.
func TestMarkerDirForgetOnlyWhenTheStoreIsMissingFromDisk(t *testing.T) {
	variants := []string{"swapped", "foreign_catalog", "invalid_json", "empty_file"}
	for _, v := range variants {
		t.Run(v, func(t *testing.T) {
			r := faultutil.NewRig(t, 3)
			keep := r.SetupDir(2, "docs", nil)
			var lostStore string
			for _, sid := range r.IDs {
				if !containsStr(r.Members(keep), sid) {
					lostStore = sid
				}
			}
			lost := testutil.Str(r.OK("mkdir", "lost", "1", lostStore), "id")
			r.PutOK(lost, "raw/a.bin", testutil.Blob("lost", 70*1024+3))
			r.PutOK(lost, "raw/a.xmp", []byte("sidecar\n"))
			p, p0 := r.PathOf(lostStore), r.PathOf(r.Members(keep)[0])
			saved := mustReadFile(t, markerPath(p))
			saved0 := mustReadFile(t, markerPath(p0))
			mustChmod(t, markerPath(p), 0o600)
			mustChmod(t, markerPath(p0), 0o600)

			switch v {
			case "swapped":
				mustWriteFile(t, markerPath(p), saved0, 0o600)
				mustWriteFile(t, markerPath(p0), saved, 0o600)
			case "foreign_catalog":
				other := faultutil.NewRig(t, 1)
				other.RegisterAll()
				foreignMarker := mustReadFile(t, markerPath(other.Paths[0]))
				other.Cleanup()
				mustWriteFile(t, markerPath(p), foreignMarker, 0o600)
			case "invalid_json":
				mustWriteFile(t, markerPath(p), []byte("{not json"), 0o600)
			case "empty_file":
				mustWriteFile(t, markerPath(p), []byte{}, 0o600)
			}
			var reason string
			for _, raw := range testutil.Slice(r.OK("status"), "stores") {
				if sm, _ := raw.(map[string]any); testutil.Str(sm, "id") == lostStore {
					reason = testutil.Str(sm, "reason")
				}
			}
			if !containsStr([]string{"store_id_mismatch", "catalog_mismatch", "marker_invalid"}, reason) {
				t.Fatalf("unexpected reason %q for the damaged marker", reason)
			}
			before, stateBefore := r.StoresTree(), mustTree(t, r.State)
			doc := r.Run(faultutil.RunOpts{ExpectErr: []string{"replica_unavailable"}}, "dir-forget", lost)
			r.Run(faultutil.RunOpts{ExpectErr: []string{"conflict"}}, "unregister", lostStore)
			assertEqualStoresTree(t, r.StoresTree(), before, "a refused dir-forget changed bytes on some store")
			if !testutil.EqualTrees(mustTree(t, r.State), stateBefore) {
				t.Fatalf("a refused dir-forget changed the catalog:\n%s", testutil.DiffTrees(stateBefore, mustTree(t, r.State)))
			}
			r.Evidence(map[string]any{"variant": v, "reason": reason, "dir_forget": testutil.Str(doc, "error")})

			// with the markers back the directory is exactly what it was
			mustWriteFile(t, markerPath(p), saved, 0o600)
			mustWriteFile(t, markerPath(p0), saved0, 0o600)
			r.Verify(lost, "", false, false)
			r.Verify(keep, "", false, false)
			r.CheckHealthy("", true)

			// the marker is gone (what an unmounted disk looks like): now it can be forgotten, and
			// the path is never re-initialised or written
			mustRemove(t, markerPath(p))
			before = r.StoresTree()
			forgot := r.OK("dir-forget", lost)
			assertEqualStoresTree(t, r.StoresTree(), before, "dir-forget changed bytes on some store")
			if fileExists(markerPath(p)) {
				t.Fatalf("marker was silently re-created")
			}
			r.Run(faultutil.RunOpts{ExpectErr: []string{"not_found"}}, "dir-forget", lost)
			r.Run(faultutil.RunOpts{ExpectErr: []string{"not_found"}}, "list", lost)
			r.OK("unregister", lostStore)
			delete(r.Exp, lost)
			r.Verify(keep, "", false, false)
			r.CheckHealthy("", true)

			// a rebuild of the remaining stores, promoted over this catalog, keeps it forgotten
			var remaining []string
			for _, sid := range r.Members(keep) {
				remaining = append(remaining, r.PathOf(sid))
			}
			cand, rb := r.Rebuild(remaining, faultutil.RunOpts{ExpectOK: true})
			r.OK("promote", cand)
			for _, raw := range testutil.Slice(r.OK("status"), "dirs") {
				if dm, _ := raw.(map[string]any); testutil.Str(dm, "id") == lost {
					t.Fatalf("promote brought the forgotten directory back: %v", dm)
				}
			}
			r.Run(faultutil.RunOpts{ExpectErr: []string{"not_found"}}, "dir-forget", lost)
			r.Verify(keep, "", false, false)
			r.CheckHealthy("", true)
			r.Evidence(map[string]any{
				"forgot":                 testutil.StringSlice(forgot, "stores"),
				"rebuild_lists_the_hint": dirStates(rb)[lost],
			})
		})
	}
}

// ======================================================================================
// 3. Stale replicas: after deletion, after rebalance
// ======================================================================================

func TestStaleSnapshotAfterDeleteCannotResurrect(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	sp := r.PathOf(m[1])
	snap := r.SnapshotStore(sp, "m1")
	_ = r.Exp[d]["small.txt"]
	r.DeleteOK(d, "small.txt")
	r.PutOK(d, "big.bin", testutil.Blob("big-v2", 70000))
	r.RestoreContents(sp, snap) // member 1 rolled back in place (same root inode)

	before := r.StoresTree()
	r.Put(d, "x", []byte("no"), "", faultutil.RunOpts{ExpectErr: []string{"replica_stale"}})
	assertEqualStoresTree(t, r.StoresTree(), before, "refused put changed store bytes")
	doc, _ := r.Get(d, "small.txt", faultutil.RunOpts{})
	if testutil.Str(doc, "error") != "not_found" {
		t.Fatalf("deleted file resurrected: %v", doc)
	}
	r.Verify(d, "", true, false)
	r.CheckHealthy("", false)

	// the stale store alone: a rebuild may only claim 'verified at G, latest unknown'
	cand, rb := r.Rebuild([]string{sp}, faultutil.RunOpts{ExpectOK: true})
	x := dirMapByID(rb)[d]
	if x == nil || testutil.Str(x, "state") != "partial" {
		t.Fatalf("expected partial state: %v", rb)
	}
	if !testutil.Bool(x, "latest_unknown") {
		t.Fatalf("expected latest_unknown=true: %v", x)
	}
	st := r.FreshState()
	r.OKOpts(faultutil.RunOpts{State: &st}, "promote", cand)
	lst := r.OKOpts(faultutil.RunOpts{State: &st}, "list", d)
	if !testutil.Bool(lst, "latest_unknown") {
		t.Fatalf("expected latest_unknown=true in list: %v", lst)
	}
	foundSmall := false
	for _, raw := range testutil.Slice(lst, "files") {
		fm, _ := raw.(map[string]any)
		if testutil.Str(fm, "path") == "small.txt" {
			foundSmall = true
			break
		}
	}
	if !foundSmall {
		t.Fatalf("small.txt should be visible (flagged unknown) on stale store alone: %v", lst)
	}
	r.Put(d, "y", []byte("no"), "", faultutil.RunOpts{State: &st, ExpectErr: []string{"read_only"}})
	r.Evidence(map[string]any{"stale_alone_rebuild": x})

	// all stores (stale one included): head wins, deletion holds
	r.OK("repair", d)
	r.CheckHealthy("", true)
	r.Verify(d, "", false, false)
	r.VerifyOnStores(d)
	r.FreshRecovery(nil, "ok", false)
	if _, ok := r.Exp[d]["small.txt"]; ok {
		t.Fatalf("small.txt unexpectedly in expectations")
	}
}

func rebalanceSetup(t *testing.T, r *faultutil.Rig) (string, []string, string) {
	t.Helper()
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	for _, s := range r.IDs {
		if !containsStr(m, s) {
			return d, m, s
		}
	}
	t.Fatalf("no spare store found among %v (members %v)", r.IDs, m)
	return "", nil, ""
}

func TestStaleOldStoreAfterRebalanceWhileMissing(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d, m, spare := rebalanceSetup(t, r)
	old := m[1]
	op := r.PathOf(old)
	r.Hide(op)
	rb := r.OK("rebalance", d, old, spare)
	if testutil.Bool(rb, "old_store_fenced") {
		t.Fatalf("expected old_store_fenced=false: %v", rb)
	}
	r.DeleteOK(d, "small.txt")
	r.PutOK(d, "big.bin", testutil.Blob("big-v2", 90000))
	r.Unhide(op) // stale, unfenced old replica comes back

	doc, _ := r.Get(d, "small.txt", faultutil.RunOpts{})
	if testutil.Str(doc, "error") != "not_found" {
		t.Fatalf("expected not_found for deleted small.txt: %v", doc)
	}
	r.Verify(d, "", false, false)

	// rebuilds that include the stale store but miss a current member cannot claim 'ok'
	subsets := []struct {
		paths []string
		label string
	}{
		{[]string{op}, "old only"},
		{[]string{r.PathOf(m[0]), op}, "survivor+old"},
		{[]string{op, r.PathOf(spare)}, "old+new"},
	}
	for _, tc := range subsets {
		_, rbd := r.Rebuild(tc.paths, faultutil.RunOpts{ExpectOK: true})
		got := dirMapByID(rbd)[d]
		var stateVal, genVal any
		if got != nil {
			stateVal = got["state"]
			genVal = got["generation"]
		}
		r.Evidence(map[string]any{"subset": tc.label, "state": stateVal, "gen": genVal})
		switch tc.label {
		case "old only":
			if got == nil {
				t.Fatalf("expected dir %s in rebuild: %v", d, rbd)
			}
			if testutil.Str(got, "state") == "ok" {
				t.Fatalf("old only claimed ok: %v", rbd)
			}
			if !testutil.Bool(got, "latest_unknown") {
				t.Fatalf("old only expected latest_unknown=true: %v", rbd)
			}
		case "survivor+old":
			if testutil.Str(got, "state") != "partial" {
				t.Fatalf("survivor+old state=%q want partial: %v", testutil.Str(got, "state"), rbd)
			}
		default:
			if testutil.Str(got, "state") != "partial" {
				t.Fatalf("old+new state=%q want partial: %v", testutil.Str(got, "state"), rbd)
			}
		}
	}

	chk := r.OK("check")
	r.Evidence(map[string]any{"check_unfenced": truncStr(mustJSON(t, chk), 300)})
	rep := r.OK("repair", d)
	if testutil.Int(rep, "retired_fenced") != 1 {
		t.Fatalf("retired_fenced=%d want 1: %v", testutil.Int(rep, "retired_fenced"), rep)
	}
	if !fileExists(filepath.Join(op, "dirs", d, "retired.json")) {
		t.Fatalf("retired.json not created on %s", op)
	}
	_, rbd := r.Rebuild([]string{op}, faultutil.RunOpts{ExpectOK: true})
	got := dirMapByID(rbd)[d]
	if got != nil && testutil.Str(got, "state") == "ok" {
		t.Fatalf("fenced old store alone claimed ok: %v", rbd)
	}
	r.CheckHealthy("", true)
	r.Verify(d, "", false, false)
	r.VerifyOnStores(d)
	r.FreshRecovery(nil, "ok", false)
}

func TestStaleOldStoreAfterRebalanceFenced(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d, m, spare := rebalanceSetup(t, r)
	old := m[0]
	snap := r.SnapshotStore(r.PathOf(old), "old")
	rb := r.OK("rebalance", d, old, spare)
	if !testutil.Bool(rb, "old_store_fenced") {
		t.Fatalf("expected old_store_fenced=true: %v", rb)
	}
	r.PutOK(d, "small.txt", []byte("v2 after rebalance"))
	r.Verify(d, "", false, false)

	op := r.PathOf(old)
	_, rbd := r.Rebuild([]string{op}, faultutil.RunOpts{ExpectOK: true})
	got := dirMapByID(rbd)[d]
	if got != nil && (testutil.Str(got, "state") == "ok" || !testutil.Bool(got, "latest_unknown")) {
		t.Fatalf("fenced old store alone should be absent or non-ok+latest_unknown: %v", rbd)
	}

	// old store rolled back to its pre-rebalance snapshot (fence lost) + one survivor missing:
	r.RestoreContents(op, snap)
	_, rbd = r.Rebuild([]string{op, r.PathOf(m[1])}, faultutil.RunOpts{ExpectOK: true})
	got = dirMapByID(rbd)[d]
	r.Evidence(map[string]any{"rolled_back_old_plus_survivor": got})
	if testutil.Str(got, "state") == "ok" {
		t.Fatalf("a rolled-back old store + survivor claimed 'ok' at a stale generation: %v", got)
	}

	// F4 (fixed): the live catalog recorded the retiree as fenced; its check must still notice that
	// the rolled-back store lost its retired.json (a fresh DB-less recovery notices it too).
	liveChk := r.OK("check")
	r.Evidence(map[string]any{"live_check_after_fence_lost": testutil.Bool(liveChk, "healthy")})
	if testutil.Bool(liveChk, "healthy") {
		t.Fatalf("live check missed the retiree's lost fence (F4): %v", liveChk)
	}
	var lost []map[string]any
	for _, rawDir := range testutil.Slice(liveChk, "dirs") {
		dm, _ := rawDir.(map[string]any)
		if testutil.Str(dm, "id") != d {
			continue
		}
		for _, rawRet := range testutil.Slice(dm, "retired") {
			rm, _ := rawRet.(map[string]any)
			if testutil.Str(rm, "store") == old {
				lost = append(lost, rm)
			}
		}
	}
	if len(lost) == 0 || !testutil.Bool(lost[0], "fenced") || testutil.Bool(lost[0], "fence_present") {
		t.Fatalf("expected fenced=true, fence_present=false for retiree %s, got %v", old, lost)
	}
	r.Verify(d, "", false, false)

	cand, _ := r.Rebuild(r.Paths, faultutil.RunOpts{ExpectOK: true})
	st := r.FreshState()
	r.OKOpts(faultutil.RunOpts{State: &st}, "promote", cand)
	freshChk := r.OKOpts(faultutil.RunOpts{State: &st}, "check")
	if testutil.Bool(freshChk, "healthy") {
		t.Fatalf("fresh recovery must flag the unfenced rolled-back retiree: %v", freshChk)
	}
	var allRetired []any
	for _, rawDir := range testutil.Slice(freshChk, "dirs") {
		dm, _ := rawDir.(map[string]any)
		allRetired = append(allRetired, testutil.Slice(dm, "retired")...)
	}
	r.Evidence(map[string]any{"fresh_check_flags_unfenced": allRetired})
	r.FreshRecovery([]string{r.PathOf(m[1]), r.PathOf(spare), op}, "ok", true)
	if !fileExists(filepath.Join(op, "dirs", d, "retired.json")) {
		t.Fatalf("repair did not re-fence the retiree")
	}
}

// ======================================================================================
// 4. DB loss and corruption
// ======================================================================================

func TestDatabaseCompleteDBLossRecoverByRebuild(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	k := r.PutOK(d, "keyed.txt", []byte("idempotent"), "key-1")
	mustRemove(t, dbPathOf(r))

	st := r.OK("status")
	if !testutil.HasKey(st, "initialized") || testutil.Bool(st, "initialized") {
		t.Fatalf("expected initialized=false after DB loss: %v", st)
	}
	r.Put(d, "x", []byte("no"), "", faultutil.RunOpts{ExpectErr: []string{"not_initialized", "not_found"}})

	before := r.StoresTree()
	for _, p := range r.Paths { // re-registering into a fresh catalog must be refused, bytes unchanged
		r.Run(faultutil.RunOpts{ExpectErr: []string{"exists", "unsafe_path", "conflict", "refused"}}, "register", p)
	}
	assertEqualStoresTree(t, r.StoresTree(), before, "refused register changed store bytes")

	// the empty catalog the register attempts may have created must not hide the stores
	if fileExists(dbPathOf(r)) {
		mustRemove(t, dbPathOf(r))
	}
	cand, rb := r.Rebuild(r.Paths, faultutil.RunOpts{ExpectOK: true})
	if !testutil.Bool(rb, "complete") {
		t.Fatalf("rebuild not complete: %v", rb)
	}
	r.OK("promote", cand)
	r.Verify(d, "", false, false)

	rep := r.OK("put", d, "keyed.txt", r.Inp([]byte("idempotent")), "key-1")
	if !testutil.Bool(rep, "replayed") {
		t.Fatalf("expected replayed=true: %v", rep)
	}
	if testutil.Int64(rep, "generation") != testutil.Int64(k, "generation") {
		t.Fatalf("replayed generation=%d want %d", testutil.Int64(rep, "generation"), testutil.Int64(k, "generation"))
	}
	g := testutil.Int64(r.DirStat(d), "generation")
	after := r.PutOK(d, "after", []byte("after recovery"))
	if testutil.Int64(after, "generation") != g+1 {
		t.Fatalf("generation=%d want %d", testutil.Int64(after, "generation"), g+1)
	}
	r.CheckHealthy("", true)
	r.Verify(d, "", false, false)
	r.FreshRecovery(nil, "ok", false)
}

func TestDatabaseDBLossWithMemberMissingIsStickyPartial(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	hp := r.PathOf(m[1])
	mustRemove(t, dbPathOf(r))
	r.Hide(hp)

	var avail []string
	for _, p := range r.Paths {
		if p != hp {
			avail = append(avail, p)
		}
	}
	cand, rb := r.Rebuild(avail, faultutil.RunOpts{ExpectOK: true})
	if dirStates(rb)[d] != "partial" {
		t.Fatalf("rebuild state=%q want partial: %v", dirStates(rb)[d], rb)
	}
	r.OK("promote", cand)
	r.Verify(d, "", true, true)
	r.Put(d, "x", []byte("no"), "", faultutil.RunOpts{ExpectErr: []string{"read_only"}})

	r.Unhide(hp)
	if testutil.Str(r.DirStat(d), "state") != "partial" {
		t.Fatalf("partial must be sticky: %v", r.DirStat(d))
	}
	r.Put(d, "x", []byte("no"), "", faultutil.RunOpts{ExpectErr: []string{"read_only"}})

	cand, _ = r.Rebuild(r.Paths, faultutil.RunOpts{ExpectOK: true})
	r.OK("promote", cand)
	if testutil.Str(r.DirStat(d), "state") != "ok" {
		t.Fatalf("expected state=ok after full rebuild: %v", r.DirStat(d))
	}
	r.PutOK(d, "x", []byte("after full rebuild"))
	r.Verify(d, "", false, false)
	r.FreshRecovery(nil, "ok", false)
}

type dbMutation struct {
	name string
	fn   func([]byte) []byte
}

func corruptDBMatrix(t *testing.T, r *faultutil.Rig, mutate func(int) []dbMutation, label string) []map[string]any {
	t.Helper()
	// Each case starts from the same pristine stores + DB (restored in place afterwards), so
	// cases are independent. Safety properties are asserted; availability is recorded.
	d := r.SetupDir(2, "docs", nil)
	r.PutOK(d, "more/one", testutil.Blob("one", 5000))
	r.DeleteOK(d, "dir/empty")
	goodDB := mustReadFile(t, dbPathOf(r))
	pristine := make(map[string]string, len(r.Paths))
	for _, p := range r.Paths {
		pristine[p] = r.SnapshotStore(p, "pristine-"+filepath.Base(p))
	}
	live := make(map[string]bool, len(r.Exp[d]))
	want := make(map[string]string, len(r.Exp[d]))
	expKeys := make([]string, 0, len(r.Exp[d]))
	for k, v := range r.Exp[d] {
		h := testutil.SHA256Hex(v)
		live[h] = true
		want[k] = h
		expKeys = append(expKeys, k)
	}
	sort.Strings(expKeys)

	var results []map[string]any
	var violations []string
	npages := len(goodDB) / 4096

	for _, mut := range mutate(npages) {
		mustWriteFile(t, dbPathOf(r), mut.fn(goodDB), 0o600)
		row := map[string]any{
			"case":      mut.name,
			"integrity": truncStr(lastLine(testutil.DBIntegrityCheck(dbPathOf(r))), 50),
		}
		// reads: either an error, or exactly the expected bytes; never a wrong success
		var gets []any
		for _, k := range expKeys {
			v := r.Exp[d][k]
			doc, data := r.Get(d, k, faultutil.RunOpts{})
			if testutil.Bool(doc, "ok") && !bytes.Equal(data, v) {
				violations = append(violations, fmt.Sprintf("%s: get %s returned wrong bytes", mut.name, k))
			}
			if testutil.Bool(doc, "ok") {
				gets = append(gets, true)
			} else {
				gets = append(gets, testutil.Str(doc, "error"))
			}
		}
		row["get"] = gets

		doc, _ := r.Get(d, "dir/empty", faultutil.RunOpts{})
		if testutil.Bool(doc, "ok") {
			violations = append(violations, fmt.Sprintf("%s: deleted dir/empty served as present", mut.name))
		}

		lst := r.Run(faultutil.RunOpts{}, "list", d)
		if testutil.Bool(lst, "ok") {
			row["list"] = true
			listed := make(map[string]string)
			for _, raw := range testutil.Slice(lst, "files") {
				fm, _ := raw.(map[string]any)
				listed[testutil.Str(fm, "path")] = testutil.Str(fm, "sha256")
			}
			mismatch := len(listed) != len(want)
			if !mismatch {
				for k, w := range want {
					if listed[k] != w {
						mismatch = true
						break
					}
				}
			}
			if mismatch {
				var missing, extra []string
				for k := range want {
					if _, ok := listed[k]; !ok {
						missing = append(missing, k)
					}
				}
				for k := range listed {
					if _, ok := want[k]; !ok {
						extra = append(extra, k)
					}
				}
				sort.Strings(missing)
				sort.Strings(extra)
				row["list_silently_wrong"] = map[string]any{"missing": missing, "extra": extra}
			}
		} else {
			row["list"] = testutil.Str(lst, "error")
		}

		st := r.Run(faultutil.RunOpts{}, "status")
		if testutil.Bool(st, "ok") {
			var states []string
			for _, raw := range testutil.Slice(st, "dirs") {
				dm, _ := raw.(map[string]any)
				states = append(states, testutil.Str(dm, "state"))
			}
			if len(states) > 0 {
				row["status"] = states
			} else {
				row["status"] = testutil.Str(st, "error")
			}
		} else {
			row["status"] = testutil.Str(st, "error")
		}

		put := r.Put(d, "probe", []byte("probe"), "", faultutil.RunOpts{})
		if testutil.Bool(put, "ok") {
			row["put"] = true
		} else {
			row["put"] = testutil.Str(put, "error")
		}

		chk := r.Run(faultutil.RunOpts{}, "check")
		if testutil.Bool(chk, "ok") {
			row["check"] = chk["healthy"]
		} else {
			row["check"] = testutil.Str(chk, "error")
		}

		cp := r.Run(faultutil.RunOpts{}, "cleanup-plan")
		if testutil.Bool(cp, "ok") {
			items := testutil.Slice(cp, "items")
			row["cleanup_plan"] = len(items)
			var plannedLive []string
			for _, raw := range items {
				im, _ := raw.(map[string]any)
				if testutil.Str(im, "kind") == "object" {
					base := filepath.Base(testutil.Str(im, "path"))
					if live[base] {
						plannedLive = append(plannedLive, base)
					}
				}
			}
			if len(plannedLive) > 0 {
				sort.Strings(plannedLive)
				violations = append(violations, fmt.Sprintf("%s: cleanup planned live objects %v", mut.name, plannedLive))
			}
			app := r.Run(faultutil.RunOpts{}, "cleanup-apply", testutil.Str(cp, "plan_id"))
			if testutil.Bool(app, "ok") {
				row["cleanup_apply"] = true
			} else {
				row["cleanup_apply"] = testutil.Str(app, "error")
			}
			// with the good DB back (stores as left by the corrupt-DB run): every live object present?
			mustWriteFile(t, dbPathOf(r), goodDB, 0o600)
			for _, sid := range r.Members(d) {
				for _, k := range expKeys {
					v := r.Exp[d][k]
					if !isRegularFile(r.Obj(r.PathOf(sid), testutil.SHA256Hex(v))) {
						violations = append(violations, fmt.Sprintf("%s: live object of %s gone from store %s after cleanup", mut.name, k, sid))
					}
				}
			}
		} else {
			row["cleanup_plan"] = testutil.Str(cp, "error")
		}
		results = append(results, row)

		// reset: pristine stores (same root inodes) and the good DB
		for p, snap := range pristine {
			r.RestoreContents(p, snap)
		}
		mustWriteFile(t, dbPathOf(r), goodDB, 0o600)
		_ = os.Remove(dbPathOf(r) + "-journal")
	}

	r.Evidence(map[string]any{
		"label":      label,
		"pages":      npages,
		"results":    results,
		"violations": violations,
	})
	if len(violations) > 0 {
		limit := len(violations)
		if limit > 4 {
			limit = 4
		}
		t.Fatalf("BLOCKER F5: safety violated under okdisk.db page corruption: %s", strings.Join(violations[:limit], "; "))
	}
	r.Verify(d, "", false, false)
	r.CheckHealthy("", true)
	// recovery from the stores alone always yields the external expectation
	mustRemove(t, dbPathOf(r))
	cand, _ := r.Rebuild(r.Paths, faultutil.RunOpts{ExpectOK: true})
	r.OK("promote", cand)
	r.Verify(d, "", false, false)
	r.CheckHealthy("", true)
	r.FreshRecovery(nil, "ok", false)
	return results
}

func TestDatabaseDBPartialCorruptionEveryPage(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	mutate := func(npages int) []dbMutation {
		var out []dbMutation
		out = append(out, dbMutation{
			name: "header",
			fn: func(db []byte) []byte {
				b := make([]byte, len(db))
				copy(b, db)
				n := 100
				if len(b) < n {
					n = len(b)
				}
				for i := 0; i < n; i++ {
					b[i] = 0
				}
				return b
			},
		})
		for i := 1; i < npages; i++ {
			page := i
			out = append(out, dbMutation{
				name: fmt.Sprintf("page%d_random", page),
				fn: func(db []byte) []byte {
					b := make([]byte, len(db))
					copy(b, db)
					copy(b[page*4096:(page+1)*4096], testutil.Blob(fmt.Sprintf("page%d", page), 4096))
					return b
				},
			})
		}
		for i := 1; i < npages; i++ {
			page := i
			out = append(out, dbMutation{
				name: fmt.Sprintf("page%d_zero_tail", page),
				fn: func(db []byte) []byte {
					b := make([]byte, len(db))
					copy(b, db)
					for j := page*4096 + 100; j < (page+1)*4096; j++ {
						b[j] = 0
					}
					return b
				},
			})
		}
		out = append(out,
			dbMutation{
				name: "truncated_half",
				fn: func(db []byte) []byte {
					n := (len(db) / 8192) * 4096
					b := make([]byte, n)
					copy(b, db[:n])
					return b
				},
			},
			dbMutation{
				name: "truncated_zero",
				fn:   func(db []byte) []byte { return []byte{} },
			},
		)
		return out
	}

	results := corruptDBMatrix(t, r, mutate, "page corruption")
	var silentlyWrong, putAccepted, cleanupRan []string
	for _, row := range results {
		c, _ := row["case"].(string)
		if _, ok := row["list_silently_wrong"]; ok {
			silentlyWrong = append(silentlyWrong, c)
		}
		if b, ok := row["put"].(bool); ok && b {
			putAccepted = append(putAccepted, c)
		}
		if _, ok := row["cleanup_plan"].(int); ok {
			cleanupRan = append(cleanupRan, c)
		}
	}
	r.Evidence(map[string]any{
		"silently_wrong_list_cases":  silentlyWrong,
		"put_accepted_on_corrupt_db": putAccepted,
		"cleanup_ran_on_corrupt_db":  cleanupRan,
	})
}

func tablePage(t *testing.T, r *faultutil.Rig, table string) int {
	t.Helper()
	cp := filepath.Join(r.Root, "pagemap.db")
	mustWriteFile(t, cp, mustReadFile(t, dbPathOf(r)), 0o600)
	defer os.Remove(cp)
	db, err := testutil.OpenSQLite(cp)
	if err != nil {
		t.Fatalf("OpenSQLite(%s): %v", cp, err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT rootpage FROM sqlite_master WHERE name=?", table)
	if err != nil {
		t.Fatalf("query rootpage for %s: %v", table, err)
	}
	if len(rows) == 0 || len(rows[0]) == 0 {
		t.Fatalf("table %s not found in sqlite_master", table)
	}
	rp, ok := rows[0][0].(int64)
	if !ok {
		t.Fatalf("unexpected rootpage type %T (%v)", rows[0][0], rows[0][0])
	}
	return int(rp)
}

func f5Scenario(t *testing.T, r *faultutil.Rig, variant string) (string, map[string]any) {
	t.Helper()
	r.RegisterAll()
	d := testutil.Str(r.OK("mkdir", "docs", "2"), "id")
	r.Exp[d] = make(map[string][]byte)
	page := tablePage(t, r, "sqlite_autoindex_entries_1") // PRIMARY KEY(dir_id, path) index
	dbBefore := mustReadFile(t, dbPathOf(r))
	oldPage := make([]byte, 4096)
	copy(oldPage, dbBefore[(page-1)*4096:page*4096]) // still empty: no files yet

	initialFiles := []struct {
		path string
		data []byte
	}{
		{"small.txt", []byte("alpha\n")},
		{"big.bin", testutil.Blob("big", 300*1024+17)},
		{"more/one", testutil.Blob("one", 5000)},
	}
	for _, f := range initialFiles {
		r.PutOK(d, f.path, f.data)
	}
	live := make(map[string]string, len(r.Exp[d]))
	for k, v := range r.Exp[d] {
		live[k] = testutil.SHA256Hex(v)
	}

	raw := mustReadFile(t, dbPathOf(r))
	if variant == "lost_write" { // the page silently reverts to its earlier (valid, empty) version
		copy(raw[(page-1)*4096:page*4096], oldPage)
	} else { // a zeroed run after the page header (torn / zeroed sectors)
		for i := (page-1)*4096 + 100; i < page*4096; i++ {
			raw[i] = 0
		}
	}
	mustWriteFile(t, dbPathOf(r), raw, 0o600)

	ev := map[string]any{
		"variant":        variant,
		"index_rootpage": page,
		"integrity":      truncStr(lastLine(testutil.DBIntegrityCheck(dbPathOf(r))), 80),
	}
	lst := r.Run(faultutil.RunOpts{}, "list", d)
	if testutil.Bool(lst, "ok") {
		var paths []string
		for _, rawF := range testutil.Slice(lst, "files") {
			fm, _ := rawF.(map[string]any)
			paths = append(paths, testutil.Str(fm, "path"))
		}
		ev["list"] = paths
	} else {
		ev["list"] = testutil.Str(lst, "error")
	}

	getSmallDoc, _ := r.Get(d, "small.txt", faultutil.RunOpts{})
	if errStr := testutil.Str(getSmallDoc, "error"); errStr != "" {
		ev["get_small"] = errStr
	} else {
		ev["get_small"] = "ok"
	}
	ev["status_state"] = testutil.Str(r.DirStat(d), "state")
	ev["check_healthy"] = r.Run(faultutil.RunOpts{}, "check")["healthy"]

	put := r.Put(d, "new.txt", []byte("written onto a corrupt index"), "", faultutil.RunOpts{})
	if testutil.Bool(put, "ok") {
		ev["put"] = true
		r.Exp[d]["new.txt"] = []byte("written onto a corrupt index")
	} else {
		ev["put"] = testutil.Str(put, "error")
	}

	plan := r.Run(faultutil.RunOpts{}, "cleanup-plan")
	if testutil.Bool(plan, "ok") {
		items := testutil.Slice(plan, "items")
		ev["plan"] = len(items)
		planned := make(map[string]bool)
		for _, rawI := range items {
			im, _ := rawI.(map[string]any)
			if testutil.Str(im, "kind") == "object" {
				planned[filepath.Base(testutil.Str(im, "path"))] = true
			}
		}
		var plannedLive []string
		for k, h := range live {
			if planned[h] {
				plannedLive = append(plannedLive, k)
			}
		}
		sort.Strings(plannedLive)
		ev["planned_live"] = plannedLive
		ev["apply"] = r.Run(faultutil.RunOpts{}, "cleanup-apply", testutil.Str(plan, "plan_id"))["moved_to_trash"]
		plan2 := r.Run(faultutil.RunOpts{}, "cleanup-plan") // second plan + apply purges the trash of the first
		if testutil.Bool(plan2, "ok") {
			ev["purge"] = r.Run(faultutil.RunOpts{}, "cleanup-apply", testutil.Str(plan2, "plan_id"))["purged"]
		}
	} else {
		ev["plan"] = fmt.Sprintf("%s: %s", testutil.Str(plan, "error"), truncStr(testutil.Str(plan, "message"), 120))
	}

	// recovery from the stores alone; then look for the expected bytes anywhere on any store
	mustRemove(t, dbPathOf(r))
	cand, rb := r.Rebuild(r.Paths, faultutil.RunOpts{ExpectOK: true})
	ev["rebuild_state"] = dirStates(rb)[d]
	r.OK("promote", cand)
	rep := r.Run(faultutil.RunOpts{}, "repair", d)
	if testutil.HasKey(rep, "complete") {
		ev["repair_complete"] = rep["complete"]
	} else {
		ev["repair_complete"] = testutil.Str(rep, "error")
	}

	var lost []string
	liveKeys := make([]string, 0, len(live))
	for k := range live {
		liveKeys = append(liveKeys, k)
	}
	sort.Strings(liveKeys)
	for _, k := range liveKeys {
		h := live[k]
		found := false
		for _, p := range r.Paths {
			for _, te := range mustTree(t, p) {
				if te.Digest == h {
					found = true
					break
				}
			}
			if found {
				break
			}
		}
		doc, data := r.Get(d, k, faultutil.RunOpts{})
		if !found || !testutil.Bool(doc, "ok") || !bytes.Equal(data, r.Exp[d][k]) {
			getRes := testutil.Str(doc, "error")
			if getRes == "" {
				getRes = "ok"
			}
			lost = append(lost, fmt.Sprintf("%s (bytes on any store: %v, get: %s)", k, found, getRes))
		}
	}
	ev["lost"] = lost
	r.Evidence(ev)
	return d, ev
}

func TestDatabaseDBEntriesIndexPageFaultCleanupDestroysLiveData(t *testing.T) {
	// One page of okdisk.db (the entries primary-key index) silently reverting to an older
	// version (lost/misdirected write, volatile write cache) or zeroed: SQLite has no page
	// checksums and the core runs no integrity check outside promote. Index-driven commands may
	// then miss live files; cleanup must still never trash and purge live objects.
	r := faultutil.NewRig(t, 3)
	var bad []map[string]any
	for _, variant := range []string{"lost_write", "zeroed"} {
		if len(r.IDs) > 0 {
			r.Reset(3)
		}
		d, ev := f5Scenario(t, r, variant)
		lost, _ := ev["lost"].([]string)
		if len(lost) > 0 {
			bad = append(bad, ev)
		} else {
			r.Verify(d, "", false, false)
		}
	}
	if len(bad) > 0 {
		var parts []string
		for _, ev := range bad {
			lost, _ := ev["lost"].([]string)
			parts = append(parts, fmt.Sprintf(
				"%v page %v of okdisk.db: list=%v, status=%v, check healthy=%v, put=%v, cleanup planned live %v, purged=%v; after DB-less recovery permanently lost: %s",
				ev["variant"], ev["index_rootpage"], ev["list"], ev["status_state"], ev["check_healthy"],
				ev["put"], ev["planned_live"], ev["purge"], strings.Join(lost, "; ")))
		}
		t.Fatalf("BLOCKER F5: %s", strings.Join(parts, " || "))
	}
}

func TestDatabaseDBRolledBackToOlderCopyServesStaleSuccess(t *testing.T) {
	// A STATE DB restored from an older copy (e.g. STATE/backups/ written by promote, or a
	// file-level backup) must not serve superseded bytes / deleted files as current.
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	oldDB := mustReadFile(t, dbPathOf(r))
	r.PutOK(d, "small.txt", []byte("v2: newer content"))
	r.DeleteOK(d, "big.bin")
	mustWriteFile(t, dbPathOf(r), oldDB, 0o600)

	// writes and cleanup are fenced (good)
	before := r.StoresTree()
	r.Put(d, "x", []byte("no"), "", faultutil.RunOpts{ExpectErr: []string{"conflict", "replica_stale"}})
	r.Run(faultutil.RunOpts{ExpectErr: []string{"conflict"}}, "cleanup-plan")
	assertEqualStoresTree(t, r.StoresTree(), before, "refused ops changed store bytes")
	chk := r.OK("check")
	if testutil.Bool(chk, "healthy") {
		t.Fatalf("expected check unhealthy on rolled-back DB: %v", chk)
	}

	// recovery path works: rebuild + promote over the stale DB
	docSmall, dataSmall := r.Get(d, "small.txt", faultutil.RunOpts{})
	docBig, _ := r.Get(d, "big.bin", faultutil.RunOpts{})
	statusDir := r.DirStat(d)
	r.Evidence(map[string]any{
		"stale_get_small": docSmall,
		"stale_get_big":   docBig,
		"status":          statusDir,
	})
	cand, _ := r.Rebuild(r.Paths, faultutil.RunOpts{ExpectOK: true})
	st := r.FreshState()
	r.OKOpts(faultutil.RunOpts{State: &st}, "promote", cand)
	r.Verify(d, st, false, false)

	// the property under test (asserted last so the evidence above is always collected)
	var stale []string
	if testutil.Bool(docSmall, "ok") && !bytes.Equal(dataSmall, r.Exp[d]["small.txt"]) && !testutil.Bool(docSmall, "latest_unknown") {
		stale = append(stale, fmt.Sprintf("small.txt served superseded bytes as current (ok, degraded=%v, latest_unknown=%v)",
			docSmall["degraded"], docSmall["latest_unknown"]))
	}
	if testutil.Bool(docBig, "ok") && !testutil.Bool(docBig, "latest_unknown") {
		stale = append(stale, "deleted big.bin served as present (ok, latest_unknown=false)")
	}
	if len(stale) > 0 {
		t.Fatalf("BLOCKER F1: rolled-back STATE DB: %s", strings.Join(stale, "; "))
	}
}

func TestDatabaseDBFromOtherCatalog(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	other := faultutil.NewRig(t, 1)
	other.RegisterAll()
	other.OK("mkdir", "docs", "1")
	otherDB := mustReadFile(t, dbPathOf(other))
	other.Cleanup()
	mustWriteFile(t, dbPathOf(r), otherDB, 0o600)

	before := r.StoresTree()
	r.Get(d, "small.txt", faultutil.RunOpts{}) // not_found in that catalog
	for _, p := range r.Paths {
		r.Run(faultutil.RunOpts{ExpectErr: []string{"exists", "unsafe_path", "conflict"}}, "register", p)
	}
	r.Run(faultutil.RunOpts{}, "cleanup-plan")
	assertEqualStoresTree(t, r.StoresTree(), before, "foreign DB ops changed store bytes")

	cand, _ := r.Rebuild(r.Paths, faultutil.RunOpts{ExpectOK: true})
	st := r.FreshState()
	r.OKOpts(faultutil.RunOpts{State: &st}, "promote", cand)
	r.Verify(d, st, false, false)
	// promoting over the foreign live DB is refused
	r.Run(faultutil.RunOpts{ExpectErr: []string{"regression_refused", "conflict", "refused", "candidate_invalid"}}, "promote", cand)
}

// ======================================================================================
// 5. Cleanup safety
// ======================================================================================

func planApply(t *testing.T, r *faultutil.Rig, state string) (map[string]any, map[string]any) {
	t.Helper()
	var opts faultutil.RunOpts
	if state != "" {
		opts.State = &state
	}
	plan := r.OKOpts(opts, "cleanup-plan")
	for _, raw := range testutil.Slice(plan, "items") {
		it, _ := raw.(map[string]any)
		p := testutil.Str(it, "path")
		kind := testutil.Str(it, "kind")
		first := strings.SplitN(p, "/", 2)[0]
		if kind == "object" {
			if first == "quarantine" || first == "dirs" {
				t.Fatalf("object item points to %q: %v", p, it)
			}
		} else if first == "quarantine" {
			t.Fatalf("item points to quarantine: %v", it)
		}
		if strings.HasPrefix(p, "quarantine/") || strings.HasPrefix(p, "okdisk-store") {
			t.Fatalf("cleanup planned forbidden path: %v", it)
		}
		if strings.Contains(p, "/commits/") {
			t.Fatalf("cleanup planned commit path: %v", it)
		}
	}
	app := r.OKOpts(opts, "cleanup-apply", testutil.Str(plan, "plan_id"))
	return plan, app
}

func TestCleanupAfterMixedFaultsKeepsEveryLiveByte(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	_ = r.SetupDir(1, "solo", map[string][]byte{"s.bin": testutil.Blob("solo", 100000)})
	m := r.Members(d)

	// superseded + deleted objects (legit garbage)
	r.PutOK(d, "small.txt", []byte("small v2"))
	r.DeleteOK(d, "dir/empty")
	// bitrot repaired -> quarantine
	r.Flip(r.Obj(r.PathOf(m[0]), testutil.SHA256Hex(r.Exp[d]["big.bin"])), nil)
	r.OK("repair", d)
	// an aborted put (ENOSPC on member 1 tmp) leaves leftovers on member 0
	r.Put(d, "aborted", testutil.Blob("aborted", 200000), "", faultutil.RunOpts{
		Fault: faultutil.FaultSpec{
			"prefix": filepath.Join(r.PathOf(m[1]), "tmp"),
			"op":     "write",
			"bytes":  "65536",
		},
	})
	r.AssertFired(1)

	live := make(map[string]bool)
	for _, dd := range r.Exp {
		for _, v := range dd {
			live[testutil.SHA256Hex(v)] = true
		}
	}
	quarantineBefore := make(map[string]map[string]testutil.TreeEntry)
	for _, p := range r.Paths {
		qp := filepath.Join(p, "quarantine")
		if isDir(qp) {
			quarantineBefore[p] = mustTree(t, qp)
		}
	}

	plan, app := planApply(t, r, "")
	planned := make(map[string]bool)
	kindsSet := make(map[string]bool)
	items := testutil.Slice(plan, "items")
	for _, raw := range items {
		it, _ := raw.(map[string]any)
		k := testutil.Str(it, "kind")
		kindsSet[k] = true
		if k == "object" {
			planned[filepath.Base(testutil.Str(it, "path"))] = true
		}
	}
	for h := range planned {
		if live[h] {
			t.Fatalf("cleanup planned a live object %s", h)
		}
	}
	if !planned[testutil.SHA256Hex([]byte("alpha\n"))] {
		t.Fatalf("superseded object should be garbage: planned=%v", planned)
	}
	var kinds []string
	for k := range kindsSet {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	r.Evidence(map[string]any{"plan_kinds": kinds, "n_items": len(items), "apply": app})

	for p, beforeQ := range quarantineBefore {
		gotQ := mustTree(t, filepath.Join(p, "quarantine"))
		if !testutil.EqualTrees(gotQ, beforeQ) {
			t.Fatalf("cleanup touched quarantine on %s:\n%s", p, testutil.DiffTrees(beforeQ, gotQ))
		}
	}

	// second plan purges trash; still nothing live
	planApply(t, r, "")
	for dd := range r.Exp {
		r.Verify(dd, "", false, false)
		r.VerifyOnStores(dd)
	}
	r.CheckHealthy("", true)
	r.FreshRecovery(nil, "ok", false)
}

func TestCleanupApplyRevalidatesObjectRevivedAfterPlan(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	old := r.Exp[d]["small.txt"]
	r.PutOK(d, "small.txt", []byte("replacement"))
	plan := r.OK("cleanup-plan")
	oldHash := testutil.SHA256Hex(old)
	found := false
	for _, raw := range testutil.Slice(plan, "items") {
		it, _ := raw.(map[string]any)
		if filepath.Base(testutil.Str(it, "path")) == oldHash {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected old small.txt hash %s in plan: %v", oldHash, plan)
	}
	r.PutOK(d, "revived.txt", old) // same content: object becomes live again
	app := r.Run(faultutil.RunOpts{}, "cleanup-apply", testutil.Str(plan, "plan_id"))
	r.Evidence(map[string]any{"apply_after_revival": app})
	r.Verify(d, "", false, false)
	r.VerifyOnStores(d)
	r.FreshRecovery(nil, "ok", false)
}

func TestCleanupWithStaleUnfencedRetireeKeepsItsObjects(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	var spare string
	for _, s := range r.IDs {
		if !containsStr(m, s) {
			spare = s
			break
		}
	}
	op := r.PathOf(m[1])
	r.Hide(op)
	r.OK("rebalance", d, m[1], spare)
	r.PutOK(d, "small.txt", []byte("v2"))
	// store offline -> cleanup refused (partial view)
	r.Run(faultutil.RunOpts{ExpectErr: []string{"replica_unavailable", "refused"}}, "cleanup-plan")
	r.Unhide(op)
	_ = mustTree(t, op)
	plan, _ := planApply(t, r, "")
	// the unfenced retiree's objects are not released before it is fenced
	var trashedFromOld []map[string]any
	for _, raw := range testutil.Slice(plan, "items") {
		it, _ := raw.(map[string]any)
		if testutil.Str(it, "store") == m[1] && testutil.Str(it, "kind") == "object" {
			trashedFromOld = append(trashedFromOld, it)
		}
	}
	if len(trashedFromOld) != 0 {
		t.Fatalf("objects of an unfenced retiree were planned: %v", trashedFromOld)
	}
	r.OK("repair", d)
	planApply(t, r, "")
	planApply(t, r, "")
	r.Verify(d, "", false, false)
	r.VerifyOnStores(d)
	r.CheckHealthy("", true)
	r.FreshRecovery(nil, "ok", false)
}

func TestCleanupRefusedWhenMarkerMissingOrDBStale(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	oldDB := mustReadFile(t, dbPathOf(r))
	r.PutOK(d, "small.txt", []byte("v2"))
	p := r.PathOf(r.Members(d)[0])
	mk := markerPath(p)
	saved := mustReadFile(t, mk)
	mustRemove(t, mk)
	r.Run(faultutil.RunOpts{ExpectErr: []string{"replica_unavailable", "refused"}}, "cleanup-plan")
	mustWriteFile(t, mk, saved, 0o600)

	plan := r.OK("cleanup-plan")
	good := mustReadFile(t, dbPathOf(r))
	mustWriteFile(t, dbPathOf(r), oldDB, 0o600)
	r.Run(faultutil.RunOpts{ExpectErr: []string{"conflict"}}, "cleanup-plan")
	r.Run(faultutil.RunOpts{ExpectErr: []string{"plan_stale", "plan_invalid", "conflict", "not_found"}},
		"cleanup-apply", testutil.Str(plan, "plan_id"))
	mustWriteFile(t, dbPathOf(r), good, 0o600)
	r.Verify(d, "", false, false)
	r.VerifyOnStores(d)
}

// ======================================================================================
// 6. Bounded ENOSPC / EIO injection (subprocess-local LD_PRELOAD shim)
// ======================================================================================

func storeTmp(r *faultutil.Rig, sid string) string {
	return filepath.Join(r.PathOf(sid), "tmp")
}

func visibleState(t *testing.T, r *faultutil.Rig, d string) (int64, string) {
	t.Helper()
	gen := testutil.Int64(r.DirStat(d), "generation")
	filesJSON := mustJSON(t, r.OK("list", d)["files"])
	return gen, filesJSON
}

func assertCleanRefusal(t *testing.T, r *faultutil.Rig, d string, beforeGen int64, beforeFiles string, doc map[string]any) {
	t.Helper()
	if testutil.Bool(doc, "ok") {
		t.Fatalf("expected failure, got %v", doc)
	}
	if testutil.Str(doc, "error") == "in_doubt" {
		t.Fatalf("expected clean refusal, not in_doubt: %v", doc)
	}
	gotGen, gotFiles := visibleState(t, r, d)
	if gotGen != beforeGen || gotFiles != beforeFiles {
		t.Fatalf("a refused write became visible: before=(%d, %s) after=(%d, %s)", beforeGen, beforeFiles, gotGen, gotFiles)
	}
	st := r.DirStat(d)
	if !testutil.Bool(st, "writable") {
		t.Fatalf("dir not writable after clean refusal: %v", st)
	}
	for _, p := range r.Paths {
		if leftover := listDirNamesIfExists(t, filepath.Join(p, "tmp")); len(leftover) != 0 {
			t.Fatalf("tmp leftovers on %s: %v", p, leftover)
		}
	}
}

func TestInjectedIOENOSPCMidStreamOneReplica(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	visGen, visFiles := visibleState(t, r, d)
	data := testutil.Blob("enospc", 400000)

	// F6: a full disk / quota is no_space, a device error replica_unavailable; both name the
	// store and keep the errno text (the old re-tagging produced an empty message)
	cases := []struct {
		errno string
		fault faultutil.FaultSpec
		code  string
		cause string
		text  string
	}{
		{"ENOSPC", faultutil.FaultSpec{"op": "write", "bytes": "100000"}, "no_space", "no_space", "No space left on device"},
		{"EDQUOT", faultutil.FaultSpec{"op": "write", "bytes": "0"}, "no_space", "no_space", "Disk quota exceeded"},
		{"EIO", faultutil.FaultSpec{"op": "fsync", "fds": "1"}, "replica_unavailable", "io_error", "Input/output error"},
	}
	for _, tc := range cases {
		t.Run(tc.errno, func(t *testing.T) {
			f := cloneFault(tc.fault, faultutil.FaultSpec{"prefix": storeTmp(r, m[1]), "errno": tc.errno})
			doc := r.Put(d, "big2.bin", data, "", faultutil.RunOpts{Fault: f})
			r.AssertFired(1)
			r.Evidence(map[string]any{"fault": f, "put": doc})
			assertCleanRefusal(t, r, d, visGen, visFiles, doc)
			if testutil.Str(doc, "error") != tc.code || testutil.Str(doc, "cause") != tc.cause {
				t.Fatalf("got (error=%q, cause=%q) want (%q, %q): %v",
					testutil.Str(doc, "error"), testutil.Str(doc, "cause"), tc.code, tc.cause, doc)
			}
			msg := testutil.Str(doc, "message")
			if !strings.Contains(msg, tc.text) {
				t.Fatalf("message %q missing %q: %v", msg, tc.text, doc)
			}
			if !strings.Contains(msg, m[1]) {
				t.Fatalf("message %q missing store %q: %v", msg, m[1], doc)
			}
		})
	}
	r.PutOK(d, "big2.bin", data)
	r.Verify(d, "", false, false)
	r.VerifyOnStores(d)
	r.FreshRecovery(nil, "ok", false)
}

func TestInjectedIOENOSPCPrepareCleanAndCommitInDoubtThenRepaired(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	// tmp files created on member 1 by a put: 1 = payload, 2 = prepare, 3 = commit record
	visGen, visFiles := visibleState(t, r, d)
	doc := r.Put(d, "p.txt", []byte("prepare fails"), "", faultutil.RunOpts{
		Fault: faultutil.FaultSpec{"prefix": storeTmp(r, m[1]), "op": "write", "fds": "2"},
	})
	r.AssertFired(1)
	assertCleanRefusal(t, r, d, visGen, visFiles, doc)

	data := testutil.Blob("commit-enospc", 12345)
	doc = r.Put(d, "c.bin", data, "key-c", faultutil.RunOpts{
		Fault: faultutil.FaultSpec{"prefix": storeTmp(r, m[1]), "op": "write", "fds": "3"},
	})
	r.AssertFired(1)
	if testutil.Str(doc, "error") != "in_doubt" {
		t.Fatalf("expected in_doubt, got %v", doc)
	}
	r.Evidence(map[string]any{"commit_enospc": doc})

	// in doubt: the directory refuses writes, old content still exact
	r.Put(d, "z", []byte("no"), "", faultutil.RunOpts{ExpectErr: []string{"in_doubt"}})
	r.Verify(d, "", false, false)
	// same-key retry before repair must not create a second generation
	r.Run(faultutil.RunOpts{ExpectErr: []string{"in_doubt"}}, "put", d, "c.bin", r.Inp(data), "key-c")

	rep := r.OK("repair", d)
	if !testutil.Bool(rep, "resolved_in_doubt") {
		t.Fatalf("expected resolved_in_doubt=true: %v", rep)
	}
	r.Exp[d]["c.bin"] = data
	retry := r.OK("put", d, "c.bin", r.Inp(data), "key-c")
	if !testutil.Bool(retry, "replayed") {
		t.Fatalf("expected replayed=true: %v", retry)
	}
	if testutil.Int64(retry, "generation") != testutil.Int64(doc, "generation") {
		t.Fatalf("retry generation=%d want %d", testutil.Int64(retry, "generation"), testutil.Int64(doc, "generation"))
	}
	r.Verify(d, "", false, false)
	r.VerifyOnStores(d)
	r.CheckHealthy("", true)
	r.PutOK(d, "after", []byte("after"))
	r.FreshRecovery(nil, "ok", false)
}

func TestInjectedIOEIODirFsyncAfterDecisionInDoubt(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	data := []byte("dir fsync EIO")
	doc := r.Put(d, "f.txt", data, "", faultutil.RunOpts{
		Fault: faultutil.FaultSpec{
			"prefix": filepath.Join(r.PathOf(m[0]), "dirs", d, "commits"),
			"op":     "fsync",
			"errno":  "EIO",
		},
	})
	r.AssertFired(1)
	if testutil.Str(doc, "error") != "in_doubt" {
		t.Fatalf("expected in_doubt, got %v", doc)
	}
	r.OK("repair", d)
	r.Exp[d]["f.txt"] = data
	r.Verify(d, "", false, false)
	r.VerifyOnStores(d)
	r.CheckHealthy("", true)
	r.FreshRecovery(nil, "ok", false)
}

func calibrateJournalOpens(t *testing.T, r *faultutil.Rig, d string) int {
	t.Helper()
	doc := r.Put(d, "calib", []byte("calibration"), "", faultutil.RunOpts{
		Fault: faultutil.FaultSpec{
			"prefix": r.State,
			"match":  "okdisk.db-journal",
			"op":     "write",
			"dryrun": "1",
		},
	})
	if !testutil.Bool(doc, "ok") {
		t.Fatalf("calibration put failed: %v", doc)
	}
	r.Exp[d]["calib"] = []byte("calibration")
	lines := r.FaultLines(true)
	opens := 0
	for _, l := range lines {
		if strings.HasPrefix(l, "open ") {
			opens++
		}
	}
	r.Evidence(map[string]any{
		"calibration_journal_opens": opens,
		"calibration_writes":        len(lines) - opens,
	})
	return opens
}

func TestInjectedIOMetadataENOSPCEIOSQLiteDecisionAndFinalize(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	n := calibrateJournalOpens(t, r, d)
	if n != 2 {
		t.Fatalf("expected two write transactions (decision, finalize) per put, got %d", n)
	}
	db := dbPathOf(r)

	// (a) decision transaction cannot be journaled -> clean refusal
	visGen, visFiles := visibleState(t, r, d)
	for _, errno := range []string{"ENOSPC", "EIO"} {
		doc := r.Put(d, "dec.txt", []byte("decision fails"), "", faultutil.RunOpts{
			Fault: faultutil.FaultSpec{
				"prefix": r.State,
				"match":  "okdisk.db",
				"op":     "write",
				"errno":  errno,
			},
		})
		r.AssertFired(1)
		assertCleanRefusal(t, r, d, visGen, visFiles, doc)
		if got := testutil.DBIntegrityCheck(db); got != "ok" {
			t.Fatalf("db integrity=%q want ok", got)
		}
	}

	// (b) fsync of the DB file fails during the decision commit -> clean refusal
	doc := r.Put(d, "dec2.txt", []byte("decision fsync fails"), "", faultutil.RunOpts{
		Fault: faultutil.FaultSpec{
			"prefix": r.State,
			"match":  "okdisk.db",
			"op":     "fsync",
			"errno":  "EIO",
			"count":  "1",
		},
	})
	r.AssertFired(1)
	r.Evidence(map[string]any{"decision_fsync_eio": doc})
	if testutil.Str(doc, "error") == "in_doubt" {
		t.Fatalf("decision fsync EIO should not be in_doubt: %v", doc)
	}
	gotGen, gotFiles := visibleState(t, r, d)
	if gotGen != visGen || gotFiles != visFiles {
		t.Fatalf("visible state changed after decision fsync EIO")
	}
	if got := testutil.DBIntegrityCheck(db); got != "ok" {
		t.Fatalf("db integrity=%q want ok", got)
	}

	// (c) finalize transaction (second journal) fails -> in_doubt, never rolled back
	data := []byte("finalize fails")
	doc = r.Put(d, "fin.txt", data, "", faultutil.RunOpts{
		Fault: faultutil.FaultSpec{
			"prefix": r.State,
			"match":  "okdisk.db-journal",
			"op":     "write",
			"fds":    "2",
		},
	})
	r.AssertFired(1)
	if testutil.Str(doc, "error") != "in_doubt" {
		t.Fatalf("expected in_doubt on finalize failure: %v", doc)
	}
	if got := testutil.DBIntegrityCheck(db); got != "ok" {
		t.Fatalf("db integrity=%q want ok", got)
	}
	r.Put(d, "z", []byte("no"), "", faultutil.RunOpts{ExpectErr: []string{"in_doubt"}})
	rep := r.OK("repair", d)
	if !testutil.Bool(rep, "resolved_in_doubt") {
		t.Fatalf("expected resolved_in_doubt=true: %v", rep)
	}
	r.Exp[d]["fin.txt"] = data
	r.Verify(d, "", false, false)
	r.VerifyOnStores(d)
	r.CheckHealthy("", true)
	r.PutOK(d, "after", []byte("after metadata faults"))
	r.Verify(d, "", false, false)
	r.FreshRecovery(nil, "ok", false)
}

func TestInjectedIOGetOutputENOSPCLeavesNoPartialFile(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	od := filepath.Join(r.Root, "out")
	mustMkdir(t, od)
	out := filepath.Join(od, "target")
	mustWriteFile(t, out, []byte("existing user file"), 0o600)
	before := r.StoresTree()

	faults := []struct {
		name  string
		fault faultutil.FaultSpec
	}{
		{"write_enospc", faultutil.FaultSpec{"op": "write", "bytes": "70000"}},
		{"fsync_eio", faultutil.FaultSpec{"op": "fsync", "errno": "EIO"}},
		{"create_enospc", faultutil.FaultSpec{"op": "create"}},
	}
	for _, tc := range faults {
		t.Run(tc.name, func(t *testing.T) {
			f := cloneFault(tc.fault, faultutil.FaultSpec{"prefix": od})
			doc, _ := r.Get(d, "big.bin", faultutil.RunOpts{Fault: f}, out)
			r.AssertFired(1)
			if testutil.Bool(doc, "ok") {
				t.Fatalf("expected get failure, got %v", doc)
			}
			if testutil.Str(doc, "error") != "io_error" {
				t.Fatalf("error=%q want io_error: %v", testutil.Str(doc, "error"), doc)
			}
			if got := mustReadFile(t, out); !bytes.Equal(got, []byte("existing user file")) {
				t.Fatalf("existing user file corrupted: %q", string(got))
			}
			entries := mustListDirNames(t, od)
			if len(entries) != 1 || entries[0] != "target" {
				t.Fatalf("partial tmp output left: %v", entries)
			}
		})
	}
	assertEqualStoresTree(t, r.StoresTree(), before, "an output-side failure touched the stores")
	r.Verify(d, "", false, false)
}

func TestInjectedIOENOSPCDuringRepairCopyThenRerun(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	big := r.Exp[d]["big.bin"]
	r.Flip(r.Obj(r.PathOf(m[1]), testutil.SHA256Hex(big)), nil)

	rep := r.Run(faultutil.RunOpts{
		Fault: faultutil.FaultSpec{"prefix": storeTmp(r, m[1]), "op": "write", "bytes": "4096"},
	}, "repair", d)
	r.AssertFired(1)
	r.Evidence(map[string]any{"repair_enospc": rep})
	if testutil.Bool(rep, "ok") && testutil.Bool(rep, "complete") {
		t.Fatalf("repair under ENOSPC should not be ok+complete: %v", rep)
	}
	// the good copy is untouched and still serves exact bytes
	if got := mustReadFile(t, r.Obj(r.PathOf(m[0]), testutil.SHA256Hex(big))); !bytes.Equal(got, big) {
		t.Fatalf("good copy modified")
	}
	r.Verify(d, "", true, false)

	rep = r.OK("repair", d)
	if !testutil.Bool(rep, "complete") {
		t.Fatalf("repair rerun not complete: %v", rep)
	}
	r.Verify(d, "", false, false)
	r.VerifyOnStores(d)
	r.CheckHealthy("", true)
	r.FreshRecovery(nil, "ok", false)
}

func TestInjectedIOENOSPCDuringRebalanceStageThenResume(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	var spare string
	for _, s := range r.IDs {
		if !containsStr(m, s) {
			spare = s
			break
		}
	}
	doc := r.Run(faultutil.RunOpts{
		Fault: faultutil.FaultSpec{"prefix": storeTmp(r, spare), "op": "write", "bytes": "100000"},
	}, "rebalance", d, m[1], spare)
	r.AssertFired(1)
	if testutil.Bool(doc, "ok") {
		t.Fatalf("expected rebalance failure under ENOSPC: %v", doc)
	}
	// F6: a full NEW store is no_space (was "unprovable" with a garbled, repeated message)
	if testutil.Str(doc, "error") != "no_space" || testutil.Str(doc, "cause") != "no_space" {
		t.Fatalf("got (error=%q, cause=%q) want (no_space, no_space): %v",
			testutil.Str(doc, "error"), testutil.Str(doc, "cause"), doc)
	}
	if strings.Count(testutil.Str(doc, "message"), "No space left on device") != 1 {
		t.Fatalf("unexpected message repetition: %v", doc)
	}
	r.Evidence(map[string]any{
		"rebalance_enospc": doc,
		"state":            testutil.Str(r.DirStat(d), "state"),
	})
	r.Verify(d, "", false, false) // reads keep working while frozen

	doc = r.OK("rebalance", d, m[1], spare)
	if !containsStr(testutil.StringSlice(doc, "stores"), spare) {
		t.Fatalf("spare %s not in stores: %v", spare, doc)
	}
	r.PutOK(d, "after", []byte("after rebalance resume"))
	r.Verify(d, "", false, false)
	r.VerifyOnStores(d)
	r.CheckHealthy("", true)
	r.FreshRecovery(nil, "ok", false)
}

func TestInjectedIOENOSPCPromoteAndRebuildCandidate(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	db := dbPathOf(r)
	live := mustReadFile(t, db)
	cand, _ := r.Rebuild(r.Paths, faultutil.RunOpts{ExpectOK: true})

	promoteFaults := []struct {
		name  string
		fault faultutil.FaultSpec
	}{
		{"promote_write", faultutil.FaultSpec{"match": "okdisk.db.promote", "op": "write", "bytes": "8192"}},
		{"backups_write", faultutil.FaultSpec{"match": "backups", "op": "write", "bytes": "4096"}},
		{"promote_fsync", faultutil.FaultSpec{"match": "okdisk.db.promote", "op": "fsync", "errno": "EIO"}},
	}
	for _, tc := range promoteFaults {
		t.Run(tc.name, func(t *testing.T) {
			f := cloneFault(tc.fault, faultutil.FaultSpec{"prefix": r.State})
			doc := r.Run(faultutil.RunOpts{Fault: f}, "promote", cand)
			r.AssertFired(1)
			r.Evidence(map[string]any{"promote_fault": tc.fault, "result": doc})
			if testutil.Bool(doc, "ok") {
				t.Fatalf("expected promote failure: %v", doc)
			}
			if got := mustReadFile(t, db); !bytes.Equal(got, live) {
				t.Fatalf("live DB changed by a failed promote")
			}
			r.Verify(d, "", false, false)
		})
	}

	// rebuild with a full candidate filesystem
	cdir := filepath.Join(r.Root, "cands")
	mustMkdir(t, cdir)
	c2 := filepath.Join(cdir, "c.db")
	empty := ""
	args := append([]string{"rebuild", c2}, r.Paths...)
	doc := r.Run(faultutil.RunOpts{
		State: &empty,
		Fault: faultutil.FaultSpec{"prefix": cdir, "op": "write", "bytes": "4096"},
	}, args...)
	r.AssertFired(1)
	if testutil.Bool(doc, "ok") {
		t.Fatalf("expected rebuild failure under ENOSPC: %v", doc)
	}
	leftBehind := fileExists(c2)
	r.Evidence(map[string]any{"rebuild_enospc": doc, "candidate_left_behind": leftBehind})
	if leftBehind {
		st := r.FreshState()
		p := r.Run(faultutil.RunOpts{State: &st}, "promote", c2)
		r.Evidence(map[string]any{"promote_of_failed_candidate": p})
		if testutil.Bool(p, "ok") {
			t.Fatalf("a candidate from a failed rebuild was promotable: %v", p)
		}
	}
	r.Verify(d, "", false, false)
	r.FreshRecovery(nil, "ok", false)
}
