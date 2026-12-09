// Media-fault fixes (FAULTS.md F2, F3, F6) against the real v2 okdiskctl, synthetic data only.
//
// Migrated faithfully from linux/tests/media_fault_test.py.
// Reuses okdisk/tests/faultutil (fresh temp root per test, plain directory stores,
// LD_PRELOAD fault shim for one subprocess at a time, external SHA-256 expectations).
//
//   - EioRepair:  a read error (EIO) or fstat EIO is never evidence of corruption: nothing is
//                 quarantined, moved or rewritten, and the only (damaged) copy is kept until a
//                 verified replacement exists.
//   - Divergence: proven bitrot in a commit record is repaired from the authoritative chain;
//                 a genuine divergent history (real forks, both member orders, and a forged
//                 same-txid record that a successor builds on) is refused and left untouched.
//   - FullDisk:   ENOSPC/EDQUOT/EIO keep their meaning through put, prepare, commit (in_doubt
//                 after the decision, with cause/txid/generation), SQLite, repair and
//                 rebalance; non-empty messages; exit codes.
package mediafault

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

func intPtr(v int) *int { return &v }

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return b
}

func writeRO(t *testing.T, p string, data []byte) {
	t.Helper()
	if _, err := os.Stat(p); err == nil {
		if err := os.Chmod(p, 0o600); err != nil {
			t.Fatalf("chmod rw %s: %v", p, err)
		}
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	if err := os.Chmod(p, 0o400); err != nil {
		t.Fatalf("chmod ro %s: %v", p, err)
	}
}

func commitPath(store, d string, gen int) string {
	return filepath.Join(store, "dirs", d, "commits", fmt.Sprintf("%020d.json", gen))
}

func quarantined(t *testing.T, paths []string) []string {
	t.Helper()
	var out []string
	for _, p := range paths {
		q := filepath.Join(p, "quarantine")
		entries, err := os.ReadDir(q)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			t.Fatalf("readdir %s: %v", q, err)
		}
		for _, e := range entries {
			out = append(out, filepath.Join(q, e.Name()))
		}
	}
	sort.Strings(out)
	return out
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

func memberMap(rep map[string]any) map[string]map[string]any {
	out := make(map[string]map[string]any)
	for _, raw := range testutil.Slice(rep, "members") {
		if m, ok := raw.(map[string]any); ok {
			out[testutil.Str(m, "store")] = m
		}
	}
	return out
}

func reversedStrings(in []string) []string {
	out := make([]string, len(in))
	for i := range in {
		out[i] = in[len(in)-1-i]
	}
	return out
}

func containsStr(ss []string, target string) bool {
	for _, s := range ss {
		if s == target {
			return true
		}
	}
	return false
}

func assertEqualStoresTree(t *testing.T, got, want map[string]map[string]testutil.TreeEntry, msg string) {
	t.Helper()
	if !faultutil.EqualStoresTree(got, want) {
		t.Fatalf("%s: store trees differ", msg)
	}
}

func decodeRecordJSON(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("decode record JSON: %v", err)
	}
	return m
}

func encodeRecordJSON(t *testing.T, m map[string]any) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		t.Fatalf("encode record JSON: %v", err)
	}
	return buf.Bytes()
}

func recordInt64(t *testing.T, m map[string]any, key string) int64 {
	t.Helper()
	switch v := m[key].(type) {
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			t.Fatalf("parse %s=%v as int64: %v", key, v, err)
		}
		return n
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	default:
		t.Fatalf("unexpected type for %s: %T (%v)", key, m[key], m[key])
		return 0
	}
}

func cloneFault(base, extra faultutil.FaultSpec) faultutil.FaultSpec {
	out := make(faultutil.FaultSpec, len(base)+len(extra))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func storeIDForPath(t *testing.T, r *faultutil.Rig, p string) string {
	t.Helper()
	for i, rp := range r.Paths {
		if rp == p {
			return r.IDs[i]
		}
	}
	t.Fatalf("store path %q not found in %v", p, r.Paths)
	return ""
}

// ======================================================================================
// F2: transient read errors never quarantine intact bytes
// ======================================================================================

func TestEioRepairOnEveryObjectCopyChangesNothing(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	before := r.StoresTree()
	fAll := faultutil.FaultSpec{
		"prefix": r.Root,
		"match":  "/objects/",
		"op":     "read",
		"errno":  "EIO",
	}
	rep := r.OKOpts(faultutil.RunOpts{Fault: fAll}, "repair", d)
	r.AssertFired(1)
	r.Evidence(map[string]any{"repair_under_eio": rep})

	if testutil.Bool(rep, "complete") {
		t.Fatalf("repair under EIO unexpectedly complete: %v", rep)
	}
	for _, raw := range testutil.Slice(rep, "members") {
		m, _ := raw.(map[string]any)
		if testutil.Str(m, "result") != "incomplete" {
			t.Fatalf("member result=%q want incomplete: %v", testutil.Str(m, "result"), m)
		}
		if testutil.HasKey(m, "unrecoverable_objects") {
			t.Fatalf("a read error is not an unrecoverable object: %v", m)
		}
		if testutil.Int(m, "unreadable_objects") < 1 {
			t.Fatalf("expected unreadable_objects >= 1: %v", m)
		}
		if testutil.Str(m, "error_code") != "io_error" {
			t.Fatalf("error_code=%q want io_error: %v", testutil.Str(m, "error_code"), m)
		}
		errMsg := testutil.Str(m, "error")
		if !strings.Contains(errMsg, "Input/output error") {
			t.Fatalf("error missing 'Input/output error': %v", m)
		}
		if !strings.Contains(errMsg, "left in place") {
			t.Fatalf("error missing 'left in place': %v", m)
		}
	}
	if testutil.Int(rep, "objects_copied") != 0 {
		t.Fatalf("objects_copied=%d want 0: %v", testutil.Int(rep, "objects_copied"), rep)
	}
	if q := quarantined(t, r.Paths); len(q) != 0 {
		t.Fatalf("an intact copy was quarantined after EIO: %v", q)
	}
	assertEqualStoresTree(t, r.StoresTree(), before, "repair under EIO changed store bytes")

	// fault gone: everything exact, nothing to repair
	r.Verify(d, "", false, false)
	r.VerifyOnStores(d)
	rep = r.OK("repair", d)
	if !testutil.Bool(rep, "complete") {
		t.Fatalf("repair not complete after EIO cleared: %v", rep)
	}
	if testutil.Int(rep, "objects_copied") != 0 {
		t.Fatalf("objects_copied=%d want 0: %v", testutil.Int(rep, "objects_copied"), rep)
	}
	r.CheckHealthy("", true)
	r.FreshRecovery(nil, "ok", false)
}

func TestEioRepairOnGoodCopyKeepsDamagedLastCopyUntilVerifiedSource(t *testing.T) {
	// m0's copy is rotten, m1's (the only good one) is unreadable during repair: nothing moves.
	// Once m1 reads again, repair replaces m0's copy and preserves the damaged bytes.
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	big := r.Exp[d]["big.bin"]
	p0 := r.Obj(r.PathOf(m[0]), testutil.SHA256Hex(big))
	r.Flip(p0, intPtr(4097))
	rotten := testutil.SHA256Hex(mustRead(t, p0))
	before := r.StoresTree()

	f1 := faultutil.FaultSpec{
		"prefix": filepath.Join(r.PathOf(m[1]), "objects"),
		"op":     "read",
		"errno":  "EIO",
	}
	rep := r.OKOpts(faultutil.RunOpts{Fault: f1}, "repair", d)
	r.AssertFired(1)
	r.Evidence(map[string]any{"repair_good_copy_unreadable": rep})
	if testutil.Bool(rep, "complete") {
		t.Fatalf("repair unexpectedly complete: %v", rep)
	}
	assertEqualStoresTree(t, r.StoresTree(), before, "a change was made without a verified source")
	if q := quarantined(t, r.Paths); len(q) != 0 {
		t.Fatalf("expected empty quarantine, got %v", q)
	}
	mem := memberMap(rep)
	if testutil.Str(mem[m[0]], "error_code") != "io_error" {
		t.Fatalf("m0 error_code=%q want io_error: %v", testutil.Str(mem[m[0]], "error_code"), mem)
	}
	if testutil.Str(mem[m[1]], "error_code") != "io_error" {
		t.Fatalf("m1 error_code=%q want io_error: %v", testutil.Str(mem[m[1]], "error_code"), mem)
	}

	rep = r.OK("repair", d)
	if !testutil.Bool(rep, "complete") {
		t.Fatalf("repair not complete: %v", rep)
	}
	if testutil.Int(rep, "objects_copied") != 1 {
		t.Fatalf("objects_copied=%d want 1: %v", testutil.Int(rep, "objects_copied"), rep)
	}
	q := quarantined(t, []string{r.PathOf(m[0])})
	if len(q) != 1 || testutil.SHA256Hex(mustRead(t, q[0])) != rotten {
		t.Fatalf("damaged copy must be preserved in quarantine: got %v want sha %s", q, rotten)
	}
	r.Verify(d, "", false, false)
	r.VerifyOnStores(d)
	r.CheckHealthy("", true)
	r.FreshRecovery(nil, "ok", false)
}

func TestEioRepairReadingCommitRecordIsNotQuarantined(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	before := r.StoresTree()
	f := faultutil.FaultSpec{
		"prefix": filepath.Join(r.PathOf(m[1]), "dirs"),
		"match":  "/commits/",
		"op":     "read",
		"errno":  "EIO",
	}
	rep := r.OKOpts(faultutil.RunOpts{Fault: f}, "repair", d)
	r.AssertFired(1)
	r.Evidence(map[string]any{"repair_record_eio": rep})
	if testutil.Bool(rep, "complete") {
		t.Fatalf("repair unexpectedly complete: %v", rep)
	}
	mem := memberMap(rep)
	if testutil.Str(mem[m[1]], "result") != "failed" {
		t.Fatalf("m1 result=%q want failed: %v", testutil.Str(mem[m[1]], "result"), mem)
	}
	if testutil.Str(mem[m[1]], "error_code") != "io_error" {
		t.Fatalf("m1 error_code=%q want io_error: %v", testutil.Str(mem[m[1]], "error_code"), mem)
	}
	if q := quarantined(t, r.Paths); len(q) != 0 {
		t.Fatalf("expected empty quarantine, got %v", q)
	}
	assertEqualStoresTree(t, r.StoresTree(), before, "repair record EIO changed store bytes")
	if !testutil.Bool(r.OK("repair", d), "complete") {
		t.Fatalf("subsequent repair not complete")
	}
	r.Verify(d, "", false, false)
	r.CheckHealthy("", true)
}

func TestEioRepairFstatEIOOnIntactRecordAndObjectIsNotQuarantined(t *testing.T) {
	// A failing fstat says nothing about the content: neither an intact commit record nor an
	// intact object may be classified as corrupt and moved.
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	before := r.StoresTree()
	for _, match := range []string{"/commits/", "/objects/"} {
		t.Run(strings.Trim(match, "/"), func(t *testing.T) {
			f := faultutil.FaultSpec{
				"prefix": r.PathOf(m[1]),
				"match":  match,
				"op":     "fstat",
				"errno":  "EIO",
			}
			rep := r.OKOpts(faultutil.RunOpts{Fault: f}, "repair", d)
			r.AssertFired(1)
			r.Evidence(map[string]any{"match": match, "repair_fstat_eio": rep})
			if testutil.Bool(rep, "complete") {
				t.Fatalf("repair unexpectedly complete under fstat EIO: %v", rep)
			}
			mem := memberMap(rep)[m[1]]
			if testutil.Str(mem, "error_code") != "io_error" {
				t.Fatalf("error_code=%q want io_error: %v", testutil.Str(mem, "error_code"), mem)
			}
			if q := quarantined(t, r.Paths); len(q) != 0 {
				t.Fatalf("expected empty quarantine, got %v", q)
			}
			assertEqualStoresTree(t, r.StoresTree(), before, "fstat EIO changed store bytes")
		})
	}
	if !testutil.Bool(r.OK("repair", d), "complete") {
		t.Fatalf("subsequent repair not complete")
	}
	r.Verify(d, "", false, false)
	r.CheckHealthy("", true)
}

// ======================================================================================
// F3: proven bitrot vs genuine divergent history
// ======================================================================================

func flipTime(t *testing.T, r *faultutil.Rig, path string) {
	t.Helper()
	raw := mustRead(t, path)
	tIdx := bytes.Index(raw, []byte(`"time":`))
	if tIdx < 0 {
		t.Fatalf(`"time": not found in %s`, path)
	}
	rel := bytes.IndexByte(raw[tIdx:], '}')
	if rel < 0 {
		t.Fatalf("closing brace not found in %s", path)
	}
	r.Flip(path, intPtr(tIdx+rel-1))
}

func TestDivergenceParseableRotOldRecordRepairedAndDBLessNeedsRepair(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	r.PutOK(d, "later.txt", []byte("one more generation"))
	rec := commitPath(r.PathOf(m[1]), d, 2)
	good := mustRead(t, rec)
	flipTime(t, r, rec)
	rotten := mustRead(t, rec)

	// DB-less view (copies): the damaged record has an authentic successor -> needs_repair
	copies := make([]string, 0, len(r.Paths))
	for _, p := range r.Paths {
		c := filepath.Join(r.Root, "copy-"+filepath.Base(p))
		if err := testutil.CopyTree(p, c); err != nil {
			t.Fatalf("CopyTree(%s, %s): %v", p, c, err)
		}
		copies = append(copies, c)
	}
	for _, order := range [][]string{copies, reversedStrings(copies)} {
		_, rb := r.Rebuild(order, faultutil.RunOpts{ExpectOK: true})
		if dirStates(rb)[d] != "needs_repair" {
			t.Fatalf("rebuild state=%q want needs_repair: %v", dirStates(rb)[d], rb)
		}
	}

	rep := r.OK("repair", d)
	r.Evidence(map[string]any{"repair_old_rot": rep})
	if !testutil.Bool(rep, "complete") {
		t.Fatalf("repair not complete: %v", rep)
	}
	if testutil.Int(rep, "records_copied") != 1 {
		t.Fatalf("records_copied=%d want 1: %v", testutil.Int(rep, "records_copied"), rep)
	}
	if !bytes.Equal(mustRead(t, rec), good) {
		t.Fatalf("repaired record does not match original good bytes")
	}
	q := quarantined(t, []string{r.PathOf(m[1])})
	if len(q) != 1 || !bytes.Equal(mustRead(t, q[0]), rotten) {
		t.Fatalf("quarantined copy does not match rotten bytes: %v", q)
	}
	r.CheckHealthy("", true)
	r.PutOK(d, "after.txt", []byte("after"))
	r.Verify(d, "", false, false)
	r.VerifyOnStores(d)
	r.FreshRecovery(nil, "ok", false)
}

func TestDivergenceParseableRotHeadRecordRepairedButDBLessStaysConflict(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	g := testutil.Int(r.DirStat(d), "generation")
	rec := commitPath(r.PathOf(m[0]), d, g)
	good := mustRead(t, rec)
	flipTime(t, r, rec)
	r.Put(d, "x", []byte("blocked"), "", faultutil.RunOpts{ExpectErr: []string{"conflict"}})
	// without the catalog no copy of a damaged head can be proven: never pick one silently
	_, rb := r.Rebuild(r.Paths, faultutil.RunOpts{ExpectOK: true})
	if dirStates(rb)[d] != "conflict" {
		t.Fatalf("rebuild state=%q want conflict: %v", dirStates(rb)[d], rb)
	}
	rep := r.OK("repair", d)
	if !testutil.Bool(rep, "complete") {
		t.Fatalf("repair not complete: %v", rep)
	}
	if !bytes.Equal(mustRead(t, rec), good) {
		t.Fatalf("repaired head record does not match original good bytes")
	}
	r.CheckHealthy("", true)
	r.PutOK(d, "after.txt", []byte("after head repair"))
	r.Verify(d, "", false, false)
	r.FreshRecovery(nil, "ok", false)
}

func forgeSameTxidOldRecord(t *testing.T, d, store string) (string, []byte, string) {
	t.Helper()
	rec := commitPath(store, d, 2)
	j := decodeRecordJSON(t, mustRead(t, rec))
	j["time"] = recordInt64(t, j, "time") + 1
	forged := encodeRecordJSON(t, j)
	writeRO(t, rec, forged)
	return rec, forged, commitPath(store, d, 3)
}

func TestDivergenceSameTxidWithUnparseableSuccessorIsNotSelectedByRebuild(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	st := r.PathOf(m[1])
	_, _, nxt := forgeSameTxidOldRecord(t, d, st)
	writeRO(t, nxt, []byte("{not a record"))
	for _, order := range [][]string{r.Paths, reversedStrings(r.Paths)} {
		_, rb := r.Rebuild(order, faultutil.RunOpts{ExpectOK: true})
		r.Evidence(map[string]any{"rebuild": rb})
		if dirStates(rb)[d] != "conflict" {
			t.Fatalf("rebuild state=%q want conflict: %v", dirStates(rb)[d], rb)
		}
	}
}

func TestDivergenceSameTxidWithUnreadableSuccessorIsNotSelectedByRebuild(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	st := r.PathOf(m[1])
	_, _, nxt := forgeSameTxidOldRecord(t, d, st)
	f := faultutil.FaultSpec{
		"prefix": filepath.Dir(nxt),
		"match":  filepath.Base(nxt),
		"op":     "read",
		"errno":  "EIO",
	}
	for _, order := range [][]string{r.Paths, reversedStrings(r.Paths)} {
		_, rb := r.Rebuild(order, faultutil.RunOpts{Fault: f})
		r.AssertFired(1)
		r.Evidence(map[string]any{"rebuild_eio": rb})
		if !testutil.Bool(rb, "ok") {
			t.Fatalf("expected rebuild ok: %v", rb)
		}
		if dirStates(rb)[d] != "conflict" {
			t.Fatalf("rebuild state=%q want conflict: %v", dirStates(rb)[d], rb)
		}
	}
	// control: once the successor reads again it proves the damage -> needs_repair
	_, rb := r.Rebuild(r.Paths, faultutil.RunOpts{ExpectOK: true})
	if dirStates(rb)[d] != "needs_repair" {
		t.Fatalf("control rebuild state=%q want needs_repair: %v", dirStates(rb)[d], rb)
	}
}

func forkHistory(t *testing.T, r *faultutil.Rig, forkedIndex int) (string, []string, string, int, []byte) {
	t.Helper()
	// Real divergent history: store m[forkedIndex] holds a genuinely committed generation
	// N+1 (its own txid) that the catalog never saw; the catalog and the other member hold a
	// different N+1. Built with two real puts and snapshots (same root inodes).
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	forkStore := r.PathOf(m[forkedIndex])
	dbp := filepath.Join(r.State, "okdisk.db")
	db0 := mustRead(t, dbp)
	snaps := make(map[string]string, len(m))
	for _, sid := range m {
		snaps[sid] = r.SnapshotStore(r.PathOf(sid), "pre-"+sid)
	}
	r.OK("put", d, "fork.txt", r.Inp([]byte("fork side")))
	g := testutil.Int(r.DirStat(d), "generation")
	forkSnap := r.SnapshotStore(forkStore, "fork")
	forkRec := mustRead(t, commitPath(forkStore, d, g))

	if err := os.WriteFile(dbp, db0, 0o600); err != nil {
		t.Fatalf("restore db %s: %v", dbp, err)
	}
	for _, sid := range m {
		r.RestoreContents(r.PathOf(sid), snaps[sid])
	}
	r.PutOK(d, "fork.txt", []byte("catalog side"))
	r.RestoreContents(forkStore, forkSnap)

	forkTx := testutil.Str(decodeRecordJSON(t, forkRec), "txid")
	otherTx := testutil.Str(decodeRecordJSON(t, mustRead(t, commitPath(r.PathOf(m[1-forkedIndex]), d, g))), "txid")
	if forkTx == otherTx {
		t.Fatalf("expected distinct txids for fork, both=%q", forkTx)
	}
	return d, m, forkStore, g, forkRec
}

func assertForkRefused(t *testing.T, r *faultutil.Rig, d string, m []string, forkStore string, g int, forkRec []byte, beyondHead bool) {
	t.Helper()
	// beyondHead: the forked store also holds a generation past the catalog head. Since the
	// catalog proof (CATALOG-FIX.md) any such generation means the catalog may be behind, so
	// every command that answers from the index refuses at top level with `conflict` (reads
	// included; never downgraded to latest_unknown) instead of repair reporting a member.
	before := r.StoresTree()
	if beyondHead {
		rep := r.Run(faultutil.RunOpts{ExpectErr: []string{"conflict"}}, "repair", d)
		r.Evidence(map[string]any{"repair_fork": rep})
		if !strings.Contains(testutil.Str(rep, "message"), "newer than the catalog head") {
			t.Fatalf("expected 'newer than the catalog head' in message: %v", rep)
		}
	} else {
		rep := r.OK("repair", d)
		r.Evidence(map[string]any{"repair_fork": rep})
		if testutil.Bool(rep, "complete") {
			t.Fatalf("repair unexpectedly complete on fork: %v", rep)
		}
		forkSID := storeIDForPath(t, r, forkStore)
		bad := memberMap(rep)[forkSID]
		if testutil.Str(bad, "result") != "failed" || testutil.Str(bad, "error_code") != "conflict" {
			t.Fatalf("expected (failed, conflict) for forked member %s: %v", forkSID, bad)
		}
		if !strings.Contains(testutil.Str(bad, "error"), "divergent") {
			t.Fatalf("expected 'divergent' in member error: %v", bad)
		}
	}
	if !bytes.Equal(mustRead(t, commitPath(forkStore, d, g)), forkRec) {
		t.Fatalf("a forked record was overwritten")
	}
	if q := quarantined(t, r.Paths); len(q) != 0 {
		t.Fatalf("a forked record was moved to quarantine: %v", q)
	}
	assertEqualStoresTree(t, r.StoresTree(), before, "refused repair changed bytes")

	r.Put(d, "nope", []byte("no"), "", faultutil.RunOpts{ExpectErr: []string{"conflict"}})
	assertEqualStoresTree(t, r.StoresTree(), before, "refused put changed bytes")

	if beyondHead {
		// reads must not serve the index as current while a store holds unknown newer history
		r.Run(faultutil.RunOpts{ExpectErr: []string{"conflict"}}, "list", d)
		for k := range r.Exp[d] {
			doc, data := r.Get(d, k, faultutil.RunOpts{})
			if testutil.Str(doc, "error") != "conflict" || data != nil {
				t.Fatalf("get %s expected (conflict, nil), got (%v, len=%d)", k, doc, len(data))
			}
		}
		assertEqualStoresTree(t, r.StoresTree(), before, "refused reads changed bytes")
	} else {
		r.Verify(d, "", true, false) // reads stay index-driven and exact
	}
	for _, order := range [][]string{r.Paths, reversedStrings(r.Paths)} {
		_, rb := r.Rebuild(order, faultutil.RunOpts{ExpectOK: true})
		if dirStates(rb)[d] != "conflict" {
			t.Fatalf("rebuild state=%q want conflict: %v", dirStates(rb)[d], rb)
		}
	}
}

func TestDivergenceDamagedSharedRecordBeforeGenuineForkStaysConflict(t *testing.T) {
	// Two genuine branches share generation g-1; the forked store's copy of g-1 is damaged
	// while its own distinct g is intact. Damage variants: parseable (same txid, time flipped),
	// truncated (unparseable), and a read EIO during the rebuild. A successor proves at most which
	// record belongs at g-1, never which branch follows: never select a history.
	for _, variant := range []string{"time", "truncate", "eio"} {
		t.Run(variant, func(t *testing.T) {
			r := faultutil.NewRig(t, 3)
			d, m, forkStore, g, forkRec := forkHistory(t, r, 1)
			shared := commitPath(forkStore, d, g-1)
			var fault faultutil.FaultSpec
			switch variant {
			case "time":
				flipTime(t, r, shared)
			case "truncate":
				raw := mustRead(t, shared)
				writeRO(t, shared, raw[:len(raw)/2])
			case "eio":
				fault = faultutil.FaultSpec{
					"prefix": filepath.Dir(shared),
					"match":  filepath.Base(shared),
					"op":     "read",
					"errno":  "EIO",
				}
			}
			before := r.StoresTree()
			for _, order := range [][]string{r.Paths, reversedStrings(r.Paths)} {
				_, rb := r.Rebuild(order, faultutil.RunOpts{Fault: fault})
				if len(fault) > 0 {
					r.AssertFired(1)
				}
				r.Evidence(map[string]any{"variant": variant, "rebuild_damaged_before_fork": rb})
				if !testutil.Bool(rb, "ok") {
					t.Fatalf("expected rebuild ok: %v", rb)
				}
				if dirStates(rb)[d] != "conflict" {
					t.Fatalf("rebuild state=%q want conflict: %v", dirStates(rb)[d], rb)
				}
			}
			rep := r.OKOpts(faultutil.RunOpts{Fault: fault}, "repair", d)
			bad := memberMap(rep)[m[1]]
			if testutil.Str(bad, "result") != "failed" {
				t.Fatalf("expected failed for m[1]: %v", bad)
			}
			if ec := testutil.Str(bad, "error_code"); ec != "conflict" && ec != "io_error" {
				t.Fatalf("error_code=%q want conflict or io_error: %v", ec, bad)
			}
			if testutil.Bool(rep, "complete") {
				t.Fatalf("repair unexpectedly complete: %v", rep)
			}
			assertEqualStoresTree(t, r.StoresTree(), before, "store bytes changed")
			if !bytes.Equal(mustRead(t, commitPath(forkStore, d, g)), forkRec) {
				t.Fatalf("forked record modified")
			}
		})
	}
}

func TestDivergenceEIOOnForkedHeadNeverSelectsABranch(t *testing.T) {
	// The forked store's head (a genuine divergent generation g) is unreadable during the
	// DB-less rebuild: the other branch must not be reported as the current history. Once the
	// record reads again, the fork is visible: conflict.
	for _, forked := range []int{0, 1} {
		t.Run(fmt.Sprintf("forked_member=%d", forked), func(t *testing.T) {
			r := faultutil.NewRig(t, 3)
			d, _, forkStore, g, forkRec := forkHistory(t, r, forked)
			head := commitPath(forkStore, d, g)
			fault := faultutil.FaultSpec{
				"prefix": filepath.Dir(head),
				"match":  filepath.Base(head),
				"op":     "read",
				"errno":  "EIO",
			}
			before := r.StoresTree()
			for _, order := range [][]string{r.Paths, reversedStrings(r.Paths)} {
				_, rb := r.Rebuild(order, faultutil.RunOpts{Fault: fault})
				r.AssertFired(1)
				r.Evidence(map[string]any{"forked": forked, "rebuild_head_eio": rb})
				if !testutil.Bool(rb, "ok") {
					t.Fatalf("expected rebuild ok: %v", rb)
				}
				x := dirMapByID(rb)[d]
				st := testutil.Str(x, "state")
				if st == "ok" || st == "needs_repair" {
					t.Fatalf("rebuild selected a branch (%q): %v", st, x)
				}
				if st != "partial" {
					t.Fatalf("state=%q want partial: %v", st, x)
				}
				if !testutil.Bool(x, "latest_unknown") {
					t.Fatalf("expected latest_unknown=true: %v", x)
				}
			}
			assertEqualStoresTree(t, r.StoresTree(), before, "rebuild changed store bytes")
			for _, order := range [][]string{r.Paths, reversedStrings(r.Paths)} {
				_, rb := r.Rebuild(order, faultutil.RunOpts{ExpectOK: true})
				if dirStates(rb)[d] != "conflict" {
					t.Fatalf("rebuild state=%q want conflict: %v", dirStates(rb)[d], rb)
				}
			}
			if !bytes.Equal(mustRead(t, head), forkRec) {
				t.Fatalf("head record modified")
			}
		})
	}
}

func TestDivergenceEIOOnNewerGenerationWithEqualPrefixIsOrderIndependent(t *testing.T) {
	// Both stores verify through generation g; only one holds g+1 and it is unreadable during
	// the rebuild. Whichever store is listed first: latest unknown, never a current history.
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	r.PutOK(d, "newer.txt", []byte("generation only one store still has"))
	g1 := testutil.Int(r.DirStat(d), "generation")
	lag := commitPath(r.PathOf(m[0]), d, g1)
	if err := os.Chmod(lag, 0o600); err != nil {
		t.Fatalf("chmod %s: %v", lag, err)
	}
	if err := os.Remove(lag); err != nil {
		t.Fatalf("remove %s: %v", lag, err)
	} // m0 lags: it verifies only through g1-1

	newer := commitPath(r.PathOf(m[1]), d, g1)
	fault := faultutil.FaultSpec{
		"prefix": filepath.Dir(newer),
		"match":  filepath.Base(newer),
		"op":     "read",
		"errno":  "EIO",
	}
	before := r.StoresTree()
	for _, order := range [][]string{r.Paths, reversedStrings(r.Paths)} {
		_, rb := r.Rebuild(order, faultutil.RunOpts{Fault: fault})
		r.AssertFired(1)
		r.Evidence(map[string]any{"rebuild_newer_eio": rb})
		x := dirMapByID(rb)[d]
		if testutil.Str(x, "state") != "partial" || !testutil.Bool(x, "latest_unknown") {
			t.Fatalf("expected (partial, true), got (%q, %v): %v",
				testutil.Str(x, "state"), testutil.Bool(x, "latest_unknown"), x)
		}
	}
	assertEqualStoresTree(t, r.StoresTree(), before, "rebuild changed store bytes")
	for _, order := range [][]string{r.Paths, reversedStrings(r.Paths)} {
		_, rb := r.Rebuild(order, faultutil.RunOpts{ExpectOK: true})
		x := dirMapByID(rb)[d]
		if testutil.Str(x, "state") != "needs_repair" || testutil.Int(x, "generation") != g1 {
			t.Fatalf("expected (needs_repair, %d), got (%q, %d): %v",
				g1, testutil.Str(x, "state"), testutil.Int(x, "generation"), x)
		}
	}
}

func TestDivergenceUnparseableOldRecordWithMatchingSuffixNeedsRepair(t *testing.T) {
	// Control for the above: same damage, no fork after it -> needs_repair, then repaired.
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	r.PutOK(d, "later.txt", []byte("one more generation"))
	rec := commitPath(r.PathOf(m[1]), d, 2)
	good := mustRead(t, rec)
	writeRO(t, rec, good[:len(good)/2])
	for _, order := range [][]string{r.Paths, reversedStrings(r.Paths)} {
		_, rb := r.Rebuild(order, faultutil.RunOpts{ExpectOK: true})
		if dirStates(rb)[d] != "needs_repair" {
			t.Fatalf("rebuild state=%q want needs_repair: %v", dirStates(rb)[d], rb)
		}
	}
	if !testutil.Bool(r.OK("repair", d), "complete") {
		t.Fatalf("repair not complete")
	}
	if !bytes.Equal(mustRead(t, rec), good) {
		t.Fatalf("repaired record does not match original good bytes")
	}
	r.CheckHealthy("", true)
}

func TestDivergenceGenuineForkOnFirstMemberRefused(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d, m, forkStore, g, forkRec := forkHistory(t, r, 0)
	assertForkRefused(t, r, d, m, forkStore, g, forkRec, false)
}

func TestDivergenceGenuineForkOnSecondMemberRefused(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d, m, forkStore, g, forkRec := forkHistory(t, r, 1)
	assertForkRefused(t, r, d, m, forkStore, g, forkRec, false)
}

func TestDivergenceForgedSameTxidWithSuccessorBuildingOnItIsDivergent(t *testing.T) {
	// A record claiming the catalog's txid is still a fork when the store's next generation
	// links to it by hash: txid equality never overrides a successor.
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	g := testutil.Int(r.DirStat(d), "generation")
	st := r.PathOf(m[1])
	head := mustRead(t, commitPath(st, d, g))
	j := decodeRecordJSON(t, head)
	newTime := recordInt64(t, j, "time") + 1
	j["time"] = newTime
	forged := encodeRecordJSON(t, j)

	nxt := make(map[string]any, len(j)+8)
	for k, v := range j {
		nxt[k] = v
	}
	nxt["generation"] = int64(g + 1)
	nxt["parent"] = testutil.SHA256Hex(forged)
	nxt["txid"] = strings.Repeat("ab", 16)
	nxt["op"] = "delete"
	nxt["path"] = "small.txt"
	nxt["object"] = ""
	nxt["size"] = int64(0)
	nxt["prepare"] = ""
	nxt["time"] = newTime + 5
	nxtRaw := encodeRecordJSON(t, nxt)

	writeRO(t, commitPath(st, d, g), forged)
	writeRO(t, commitPath(st, d, g+1), nxtRaw)
	assertForkRefused(t, r, d, m, st, g, forged, true)
	if !bytes.Equal(mustRead(t, commitPath(st, d, g+1)), nxtRaw) {
		t.Fatalf("successor record modified")
	}
}

// ======================================================================================
// F6: full disk / I/O context through put, rebalance, repair and in_doubt
// ======================================================================================

func storeTmp(r *faultutil.Rig, sid string) string {
	return filepath.Join(r.PathOf(sid), "tmp")
}

func assertNoLeftovers(t *testing.T, r *faultutil.Rig) {
	t.Helper()
	for _, p := range r.Paths {
		tp := filepath.Join(p, "tmp")
		entries, err := os.ReadDir(tp)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			t.Fatalf("readdir %s: %v", tp, err)
		}
		if len(entries) != 0 {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Fatalf("tmp leftovers on %s: %v", p, names)
		}
	}
}

func TestFullDiskPayloadENOSPCEdquotEIOCodesMessagesExit(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	data := testutil.Blob("full", 200000)

	cases := []struct {
		errno string
		fault faultutil.FaultSpec
		code  string
		text  string
	}{
		{"ENOSPC", faultutil.FaultSpec{"op": "write", "bytes": "100000"}, "no_space", "No space left on device"},
		{"EDQUOT", faultutil.FaultSpec{"op": "write", "bytes": "0"}, "no_space", "Disk quota exceeded"},
		{"EIO", faultutil.FaultSpec{"op": "fsync", "fds": "1"}, "replica_unavailable", "Input/output error"},
	}
	for _, tc := range cases {
		t.Run(tc.errno, func(t *testing.T) {
			fault := cloneFault(tc.fault, faultutil.FaultSpec{"prefix": storeTmp(r, m[1]), "errno": tc.errno})
			doc := r.Put(d, "big2.bin", data, "", faultutil.RunOpts{
				ExpectErr: []string{tc.code},
				Fault:     fault,
			})
			r.AssertFired(1)
			r.Evidence(map[string]any{"errno": tc.errno, "put": doc})
			wantCause := "io_error"
			if tc.code == "no_space" {
				wantCause = "no_space"
			}
			if testutil.Str(doc, "cause") != wantCause {
				t.Fatalf("cause=%q want %q: %v", testutil.Str(doc, "cause"), wantCause, doc)
			}
			msg := testutil.Str(doc, "message")
			if !strings.Contains(msg, tc.text) {
				t.Fatalf("message %q missing %q: %v", msg, tc.text, doc)
			}
			if !strings.Contains(msg, m[1]) {
				t.Fatalf("the failing store %q must be named in message: %v", m[1], doc)
			}
			assertNoLeftovers(t, r)
			rc, _, _ := r.RunRaw(faultutil.RunOpts{Fault: fault}, "put", d, "big2.bin", r.Inp(data))
			r.FaultLines(true)
			if rc != 4 {
				t.Fatalf("no_space/replica_unavailable exit code=%d want 4 (OKD_EXIT_UNAVAILABLE)", rc)
			}
		})
	}
	r.PutOK(d, "big2.bin", data)
	r.Verify(d, "", false, false)
}

func TestFullDiskPrepareENOSPCIsNoSpace(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	doc := r.Put(d, "p.txt", []byte("prepare"), "", faultutil.RunOpts{
		ExpectErr: []string{"no_space"},
		Fault:     faultutil.FaultSpec{"prefix": storeTmp(r, m[1]), "op": "write", "fds": "2"},
	})
	r.AssertFired(1)
	if testutil.Str(doc, "cause") != "no_space" {
		t.Fatalf("cause=%q want no_space: %v", testutil.Str(doc, "cause"), doc)
	}
	msg := testutil.Str(doc, "message")
	if !strings.Contains(msg, fmt.Sprintf("prepare on store %s failed", m[1])) {
		t.Fatalf("message missing prepare store context: %v", doc)
	}
	if !strings.Contains(msg, "No space left on device") {
		t.Fatalf("message missing ENOSPC text: %v", doc)
	}
	r.Verify(d, "", false, false)
}

func TestFullDiskCommitENOSPCAfterDecisionIsInDoubtWithCause(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	data := []byte("decided, then the disk filled")
	doc := r.Put(d, "c.txt", data, "key-c", faultutil.RunOpts{
		ExpectErr: []string{"in_doubt"},
		Fault:     faultutil.FaultSpec{"prefix": storeTmp(r, m[1]), "op": "write", "fds": "3"},
	})
	r.AssertFired(1)
	r.Evidence(map[string]any{"in_doubt": doc})
	if testutil.Str(doc, "cause") != "no_space" {
		t.Fatalf("cause=%q want no_space: %v", testutil.Str(doc, "cause"), doc)
	}
	if len(testutil.Str(doc, "txid")) != 32 {
		t.Fatalf("expected 32-char txid: %v", doc)
	}
	genVal, ok := doc["generation"].(float64)
	if !ok || genVal != float64(int64(genVal)) {
		t.Fatalf("expected integer generation, got %T (%v): %v", doc["generation"], doc["generation"], doc)
	}
	msg := testutil.Str(doc, "message")
	if !strings.Contains(msg, "No space left on device") {
		t.Fatalf("message missing ENOSPC text: %v", doc)
	}
	if !strings.Contains(msg, m[1]) {
		t.Fatalf("message missing store %q: %v", m[1], doc)
	}

	rep := r.OK("repair", d)
	if !testutil.Bool(rep, "resolved_in_doubt") {
		t.Fatalf("expected resolved_in_doubt=true: %v", rep)
	}
	r.Exp[d]["c.txt"] = data
	retry := r.OK("put", d, "c.txt", r.Inp(data), "key-c")
	if !testutil.Bool(retry, "replayed") {
		t.Fatalf("expected replayed=true: %v", retry)
	}
	if testutil.Int64(retry, "generation") != testutil.Int64(doc, "generation") {
		t.Fatalf("retry generation=%d want %d", testutil.Int64(retry, "generation"), testutil.Int64(doc, "generation"))
	}
	r.Verify(d, "", false, false)
}

func TestFullDiskSQLiteFullDecisionAndFinalize(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	doc := r.Put(d, "dec.txt", []byte("decision"), "", faultutil.RunOpts{
		ExpectErr: []string{"no_space"},
		Fault: faultutil.FaultSpec{
			"prefix": r.State,
			"match":  "okdisk.db",
			"op":     "write",
			"errno":  "ENOSPC",
		},
	})
	r.AssertFired(1)
	if !strings.Contains(testutil.Str(doc, "message"), "full") {
		t.Fatalf("expected 'full' in message: %v", doc)
	}

	doc = r.Put(d, "fin.txt", []byte("finalize"), "", faultutil.RunOpts{
		ExpectErr: []string{"in_doubt"},
		Fault: faultutil.FaultSpec{
			"prefix": r.State,
			"match":  "okdisk.db-journal",
			"op":     "write",
			"fds":    "2",
		},
	})
	r.AssertFired(1)
	if testutil.Str(doc, "cause") != "no_space" {
		t.Fatalf("cause=%q want no_space: %v", testutil.Str(doc, "cause"), doc)
	}
	if !testutil.Bool(r.OK("repair", d), "resolved_in_doubt") {
		t.Fatalf("expected resolved_in_doubt=true")
	}
	r.Exp[d]["fin.txt"] = []byte("finalize")
	r.Verify(d, "", false, false)
}

func TestFullDiskRepairCopyENOSPCReportsNoSpace(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	big := r.Exp[d]["big.bin"]
	r.Flip(r.Obj(r.PathOf(m[1]), testutil.SHA256Hex(big)), nil)

	rep := r.OKOpts(faultutil.RunOpts{
		Fault: faultutil.FaultSpec{"prefix": storeTmp(r, m[1]), "op": "write", "bytes": "4096"},
	}, "repair", d)
	r.AssertFired(1)
	mem := memberMap(rep)[m[1]]
	if testutil.Str(mem, "error_code") != "no_space" {
		t.Fatalf("error_code=%q want no_space: %v", testutil.Str(mem, "error_code"), mem)
	}
	if !strings.Contains(testutil.Str(mem, "error"), "No space left on device") {
		t.Fatalf("error missing ENOSPC text: %v", mem)
	}
	if testutil.Bool(rep, "complete") {
		t.Fatalf("repair unexpectedly complete: %v", rep)
	}
	if !testutil.Bool(r.OK("repair", d), "complete") {
		t.Fatalf("repair rerun not complete")
	}
	r.Verify(d, "", false, false)
	r.VerifyOnStores(d)
}

func findSpare(t *testing.T, r *faultutil.Rig, members []string) string {
	t.Helper()
	for _, s := range r.IDs {
		if !containsStr(members, s) {
			return s
		}
	}
	t.Fatalf("no spare store found among %v (members %v)", r.IDs, members)
	return ""
}

func TestFullDiskRebalanceStagingENOSPCAndEIO(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	spare := findSpare(t, r, m)

	doc := r.Run(faultutil.RunOpts{
		ExpectErr: []string{"no_space"},
		Fault:     faultutil.FaultSpec{"prefix": storeTmp(r, spare), "op": "write", "bytes": "100000"},
	}, "rebalance", d, m[1], spare)
	r.AssertFired(1)
	r.Evidence(map[string]any{"rebalance_enospc": doc})
	if testutil.Str(doc, "cause") != "no_space" {
		t.Fatalf("cause=%q want no_space: %v", testutil.Str(doc, "cause"), doc)
	}
	msg := testutil.Str(doc, "message")
	if !strings.Contains(msg, "stays frozen") {
		t.Fatalf("message missing 'stays frozen': %v", doc)
	}
	if !strings.Contains(msg, "No space left on device") {
		t.Fatalf("message missing ENOSPC text: %v", doc)
	}
	if strings.Count(msg, "No space left on device") != 1 {
		t.Fatalf("garbled/repeated message: %v", doc)
	}

	doc = r.Run(faultutil.RunOpts{
		ExpectErr: []string{"replica_unavailable"},
		Fault:     faultutil.FaultSpec{"prefix": storeTmp(r, spare), "op": "fsync", "errno": "EIO"},
	}, "rebalance", d, m[1], spare)
	r.AssertFired(1)
	if testutil.Str(doc, "cause") != "io_error" {
		t.Fatalf("cause=%q want io_error: %v", testutil.Str(doc, "cause"), doc)
	}
	if !strings.Contains(testutil.Str(doc, "message"), "Input/output error") {
		t.Fatalf("message missing EIO text: %v", doc)
	}
	r.Verify(d, "", false, false)

	doc = r.OK("rebalance", d, m[1], spare)
	if !containsStr(testutil.StringSlice(doc, "stores"), spare) {
		t.Fatalf("spare %s not in stores: %v", spare, doc)
	}
	r.Verify(d, "", false, false)
	r.VerifyOnStores(d)
	r.FreshRecovery(nil, "ok", false)
}

func TestFullDiskRebalanceSurvivorFenceENOSPCIsNoSpace(t *testing.T) {
	r := faultutil.NewRig(t, 3)
	d := r.SetupDir(2, "docs", nil)
	m := r.Members(d)
	spare := findSpare(t, r, m)

	doc := r.Run(faultutil.RunOpts{
		ExpectErr: []string{"no_space"},
		Fault:     faultutil.FaultSpec{"prefix": storeTmp(r, m[0]), "op": "create"},
	}, "rebalance", d, m[1], spare)
	r.AssertFired(1)
	r.Evidence(map[string]any{"fence_enospc": doc})
	if testutil.Str(doc, "cause") != "no_space" {
		t.Fatalf("cause=%q want no_space: %v", testutil.Str(doc, "cause"), doc)
	}
	msg := testutil.Str(doc, "message")
	if !strings.Contains(msg, fmt.Sprintf("cannot fence survivor %s", m[0])) {
		t.Fatalf("message missing survivor fence context: %v", doc)
	}
	if !strings.Contains(msg, "No space left on device") {
		t.Fatalf("message missing ENOSPC text: %v", doc)
	}
	r.Verify(d, "", false, false)
	if !containsStr(testutil.StringSlice(r.OK("rebalance", d, m[1], spare), "stores"), spare) {
		t.Fatalf("spare %s not in stores after rebalance", spare)
	}
	r.Verify(d, "", false, false)
	r.VerifyOnStores(d)
}

func TestFullDiskRebalanceSQLiteFullInEachTransactionIsNoSpace(t *testing.T) {
	// Journal ENOSPC in the transition insert (1st write txn), the staged phase (2nd) and the
	// cutover decision (3rd): each is no_space with SQLite's own message, and the rebalance
	// can be resumed afterwards.
	for _, k := range []string{"1", "2", "3"} {
		t.Run("journal="+k, func(t *testing.T) {
			r := faultutil.NewRig(t, 3)
			d := r.SetupDir(2, "docs", nil)
			m := r.Members(d)
			spare := findSpare(t, r, m)

			doc := r.Run(faultutil.RunOpts{
				ExpectErr: []string{"no_space"},
				Fault: faultutil.FaultSpec{
					"prefix": r.State,
					"match":  "okdisk.db-journal",
					"op":     "write",
					"fds":    k,
				},
			}, "rebalance", d, m[1], spare)
			r.AssertFired(1)
			r.Evidence(map[string]any{"journal": k, "rebalance": doc})
			msg := testutil.Str(doc, "message")
			if !strings.Contains(msg, "full") {
				t.Fatalf("expected 'full' in message: %v", doc)
			}
			if strings.Contains(msg, "cannot rollback") {
				t.Fatalf("unexpected 'cannot rollback' in message: %v", doc)
			}
			r.Verify(d, "", false, false)
			if !containsStr(testutil.StringSlice(r.OK("rebalance", d, m[1], spare), "stores"), spare) {
				t.Fatalf("spare %s not in stores after rebalance", spare)
			}
			r.Verify(d, "", false, false)
			r.VerifyOnStores(d)
			r.CheckHealthy("", true)
		})
	}
}
