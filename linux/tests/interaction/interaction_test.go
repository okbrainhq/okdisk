package interaction

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"okdisk/tests/jlab"
	"okdisk/tests/testutil"
)

func TestMain(m *testing.M) {
	flag.Parse()
	listing := false
	if f := flag.Lookup("test.list"); f != nil && f.Value.String() != "" {
		listing = true
	}
	if !listing {
		if os.Geteuid() == 0 {
			fmt.Fprintln(os.Stderr, "must not run as root (permission checks are part of the tests)")
			os.Exit(1)
		}
		cli := testutil.CLIPath()
		if !testutil.IsExecutable(cli) {
			fmt.Fprintf(os.Stderr, "okdiskctl not built at %s\n", cli)
			os.Exit(1)
		}
		if _, err := testutil.BuildFaultShim(); err != nil {
			fmt.Fprintf(os.Stderr, "fault shim did not build: %v\n", err)
			os.Exit(1)
		}
		if _, err := testutil.BuildCrashShim(); err != nil {
			fmt.Fprintf(os.Stderr, "crash shim did not build: %v\n", err)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

func commitName(gen int) string {
	return fmt.Sprintf("%020d.json", gen)
}

func storeTrees(t *testing.T, paths []string) map[string]map[string]testutil.TreeEntry {
	t.Helper()
	out := make(map[string]map[string]testutil.TreeEntry, len(paths))
	for _, p := range paths {
		snap, err := testutil.TreeSnapshot(p)
		if err != nil {
			t.Fatalf("TreeSnapshot(%s): %v", p, err)
		}
		out[p] = snap
	}
	return out
}

func equalStoreTrees(a, b map[string]map[string]testutil.TreeEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for k, ta := range a {
		tb, ok := b[k]
		if !ok || !testutil.EqualTrees(ta, tb) {
			return false
		}
	}
	return true
}

func faultEnv(t *testing.T, lab *jlab.Lab, prefix, op, match, errno string, extra map[string]string) (map[string]string, string) {
	t.Helper()
	if errno == "" {
		errno = "EIO"
	}
	shim, err := testutil.BuildFaultShim()
	if err != nil {
		t.Fatalf("BuildFaultShim: %v", err)
	}
	logPath := filepath.Join(lab.Root, fmt.Sprintf("fault-%d.log", lab.NextSeq()))
	realPrefix, err := filepath.EvalSymlinks(prefix)
	if err != nil {
		realPrefix = prefix
	}
	overrides := map[string]string{
		"LD_PRELOAD":    shim,
		"DFAULT_PREFIX": realPrefix,
		"DFAULT_OP":     op,
		"DFAULT_ERRNO":  errno,
		"DFAULT_LOG":    logPath,
	}
	if match != "" {
		overrides["DFAULT_MATCH"] = match
	}
	for k, v := range extra {
		overrides["DFAULT_"+strings.ToUpper(k)] = v
	}
	return lab.EnvMap(overrides), logPath
}

func fired(logPath string) []string {
	raw, err := os.ReadFile(logPath)
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

func runFault(t *testing.T, lab *jlab.Lab, args []string, prefix, op, match, errno string, mustFire bool, extra map[string]string) *jlab.Res {
	t.Helper()
	env, logPath := faultEnv(t, lab, prefix, op, match, errno, extra)
	r := lab.RunEnv(env, args...)
	if mustFire && len(fired(logPath)) == 0 {
		t.Fatalf("fault did not fire: op=%s match=%s errno=%s extra=%v res=%s", op, match, errno, extra, r)
	}
	return r
}

func labGet(t *testing.T, lab *jlab.Lab, path string, env map[string]string) (*jlab.Res, []byte) {
	t.Helper()
	out := lab.Outfile()
	r := lab.RunEnv(env, "get", lab.Dir, path, out)
	var data []byte
	if r.RC == 0 {
		var err error
		data, err = os.ReadFile(out)
		if err != nil {
			t.Fatalf("read get output %s: %v", out, err)
		}
		_ = os.Remove(out)
	}
	return r, data
}

func sortedFileKeys(m map[string][]byte) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func containsString(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func listPaths(doc map[string]any) map[string]bool {
	out := make(map[string]bool)
	for _, raw := range testutil.Slice(doc, "files") {
		if m, ok := raw.(map[string]any); ok {
			out[testutil.Str(m, "path")] = true
		}
	}
	return out
}

func equalStringSets(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

func assertProvenCurrent(t *testing.T, lab *jlab.Lab) {
	t.Helper()
	lst := lab.OK(t, "list", lab.Dir).Doc
	if testutil.Bool(lst, "latest_unknown") || !testutil.Bool(lst, "index_verified") || !testutil.Bool(lst, "head_proven") {
		t.Fatalf("expected (latest_unknown=false, index_verified=true, head_proven=true), got %v", lst)
	}
	want := make(map[string]bool)
	for p, v := range lab.Files {
		if v != nil {
			want[p] = true
		}
	}
	got := listPaths(lst)
	if !equalStringSets(got, want) {
		t.Fatalf("list paths=%v want %v: %v", got, want, lst)
	}
	for _, p := range sortedFileKeys(lab.Files) {
		v := lab.Files[p]
		r, data := labGet(t, lab, p, nil)
		if v == nil {
			if r.Error != "not_found" {
				t.Fatalf("expected not_found for %s, got %s", p, r)
			}
		} else {
			if r.RC != 0 || !bytes.Equal(data, v) || testutil.Bool(r.Doc, "latest_unknown") {
				t.Fatalf("unexpected get for %s: rc=%d latest_unknown=%v res=%s", p, r.RC, testutil.Bool(r.Doc, "latest_unknown"), r)
			}
		}
	}
}

func newWarmedLab(t *testing.T) *jlab.Lab {
	t.Helper()
	lab := jlab.NewLab(t)
	t.Cleanup(lab.Cleanup)
	lab.OK(t, "list", lab.Dir) // warm the proof cache: the index is verified, only the head is read
	return lab
}

// ======================================================================================
// ProofEioTest
// ======================================================================================

func TestProofEIO_HeadRecordEIOOnEveryMemberIsNeverProvenCurrent(t *testing.T) {
	lab := newWarmedLab(t)
	head := commitName(lab.Gen)
	before := storeTrees(t, lab.Stores)

	for _, p := range sortedFileKeys(lab.Files) {
		v := lab.Files[p]
		env, logPath := faultEnv(t, lab, lab.Root, "read", head, "EIO", nil)
		r, data := labGet(t, lab, p, env)
		if len(fired(logPath)) == 0 {
			t.Fatalf("fault did not fire for get %s: %s", p, r)
		}
		if v == nil || r.RC != 0 {
			// an unproven head can never prove absence; a refusal is allowed, never not_found
			if r.RC == 0 {
				t.Fatalf("expected non-zero rc for %s, got %s", p, r)
			}
			if !containsString([]string{"replica_unavailable", "conflict", "io_error"}, r.Error) {
				t.Fatalf("unexpected error for %s: %s", p, r)
			}
		} else {
			if !bytes.Equal(data, v) {
				t.Fatalf("get %s returned wrong bytes", p)
			}
			if !testutil.Bool(r.Doc, "latest_unknown") || !testutil.Bool(r.Doc, "degraded") {
				t.Fatalf("expected latest_unknown && degraded for %s: %s", p, r)
			}
			if testutil.Bool(r.Doc, "head_proven") {
				t.Fatalf("expected head_proven=false for %s: %s", p, r)
			}
			if !containsString(r.Warnings, "currency_unproven") {
				t.Fatalf("expected currency_unproven warning for %s: %s", p, r)
			}
		}
	}

	r := runFault(t, lab, []string{"list", lab.Dir}, lab.Root, "read", head, "EIO", true, nil)
	if r.RC == 0 {
		if !testutil.Bool(r.Doc, "latest_unknown") {
			t.Fatalf("expected latest_unknown=true: %s", r)
		}
		want := map[string]bool{"a.txt": true, "b.txt": true}
		if !equalStringSets(listPaths(r.Doc), want) {
			t.Fatalf("list paths mismatch: %s", r)
		}
	} else if r.Error == "not_found" {
		t.Fatalf("list returned not_found under EIO: %s", r)
	}

	// writes are refused and change nothing
	for _, args := range [][]string{
		{"put", lab.Dir, "new.txt", lab.Infile(t, []byte("n")), "k-new"},
		{"delete", lab.Dir, "a.txt"},
		{"preflight", lab.Dir},
	} {
		r := runFault(t, lab, args, lab.Root, "read", head, "EIO", true, nil)
		if r.RC == 0 {
			t.Fatalf("expected %v to fail under head EIO: %s", args, r)
		}
		if r.Error == "not_found" {
			t.Fatalf("expected non-not_found error for %v: %s", args, r)
		}
	}
	if !equalStoreTrees(storeTrees(t, lab.Stores), before) {
		t.Fatalf("a refused command changed store bytes")
	}
	assertProvenCurrent(t, lab)
}

func TestProofEIO_HeadRecordEIOOnOneMemberIsStillProven(t *testing.T) {
	lab := newWarmedLab(t)
	r := runFault(t, lab, []string{"get", lab.Dir, "b.txt", lab.Outfile()}, lab.Stores[0], "read", commitName(lab.Gen), "EIO", true, nil)
	if r.RC != 0 {
		t.Fatalf("expected rc=0, got %s", r)
	}
	if testutil.Bool(r.Doc, "latest_unknown") {
		t.Fatalf("expected latest_unknown=false: %s", r)
	}
	if !testutil.Bool(r.Doc, "head_proven") {
		t.Fatalf("expected head_proven=true: %s", r)
	}
}

func TestProofEIO_ProofCacheErrorsAreAdvisory(t *testing.T) {
	lab := newWarmedLab(t)
	cacheDir := filepath.Join(lab.State, "proof")
	entries, err := os.ReadDir(cacheDir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("no proof cache was written in %s: %v", cacheDir, err)
	}
	// (the cache is advisory and deliberately not fsynced, so there is no fsync case)
	cases := []struct {
		op    string
		errno string
	}{
		{"read", "EIO"},
		{"fstat", "EIO"},
		{"write", "ENOSPC"},
		{"write", "EIO"},
		{"create", "ENOSPC"},
	}
	for _, tc := range cases {
		t.Run(tc.op+"_"+tc.errno, func(t *testing.T) {
			if tc.op == "write" || tc.op == "fsync" || tc.op == "create" {
				if err := os.RemoveAll(cacheDir); err != nil { // force a replay that wants to write a fresh cache
					t.Fatalf("RemoveAll cacheDir: %v", err)
				}
				if err := os.Mkdir(cacheDir, 0o700); err != nil {
					t.Fatalf("Mkdir cacheDir: %v", err)
				}
			}
			prefix := cacheDir
			if tc.op == "create" {
				prefix = lab.State
			}
			r := runFault(t, lab, []string{"get", lab.Dir, "b.txt", lab.Outfile()}, prefix, tc.op, "proof", tc.errno, true, nil)
			if r.RC != 0 {
				t.Fatalf("expected rc=0, got %s", r)
			}
			if testutil.Bool(r.Doc, "latest_unknown") || !testutil.Bool(r.Doc, "index_verified") {
				t.Fatalf("expected (latest_unknown=false, index_verified=true), got %s", r)
			}
			mustFire := tc.op == "read" || tc.op == "fstat"
			r = runFault(t, lab, []string{"list", lab.Dir}, lab.State, tc.op, "proof", tc.errno, mustFire, nil)
			if r.RC != 0 || testutil.Bool(r.Doc, "latest_unknown") {
				t.Fatalf("expected (rc=0, latest_unknown=false), got %s", r)
			}
		})
	}
	assertProvenCurrent(t, lab)
}

func TestProofEIO_DBReadEIOSweepNeverShortListOrFalseAbsence(t *testing.T) {
	lab := newWarmedLab(t)
	wantList := map[string]bool{"a.txt": true, "b.txt": true}

	for _, cmd := range []string{"list", "get", "get_gone"} {
		buildArgs := func() []string {
			switch cmd {
			case "list":
				return []string{"list", lab.Dir}
			case "get":
				return []string{"get", lab.Dir, "b.txt", lab.Outfile()}
			default:
				return []string{"get", lab.Dir, "gone.txt", lab.Outfile()}
			}
		}
		env, logPath := faultEnv(t, lab, lab.State, "read", "okdisk.db", "EIO", map[string]string{"dryrun": "1"})
		dry := lab.RunEnv(env, buildArgs()...)
		wantDryErr := ""
		if cmd == "get_gone" {
			wantDryErr = "not_found"
		}
		if dry.Error != wantDryErr {
			t.Fatalf("dryrun %s error=%q want %q: %s", cmd, dry.Error, wantDryErr, dry)
		}
		n := len(fired(logPath))
		if n <= 0 {
			t.Fatalf("dryrun %s found no DB reads", cmd)
		}
		outcomes := make(map[string]int)
		modes := []map[string]string{{"count": "1"}, {}}
		for _, mode := range modes {
			for k := 0; k < n; k++ {
				a := buildArgs()
				extra := map[string]string{"skip": fmt.Sprintf("%d", k)}
				for mk, mv := range mode {
					extra[mk] = mv
				}
				env, logPath := faultEnv(t, lab, lab.State, "read", "okdisk.db", "EIO", extra)
				r := lab.RunEnv(env, a...)
				if len(fired(logPath)) == 0 {
					continue
				}
				key := "ok"
				if r.RC != 0 {
					key = r.Error
				}
				outcomes[key]++
				if r.Error == "candidate_invalid" {
					t.Fatalf("unexpected candidate_invalid for %s (k=%d mode=%v): %s", cmd, k, mode, r)
				}
				if r.RC != 0 {
					// not_found only where it is the truth (the tombstone), never for live data
					if cmd != "get_gone" && r.Error == "not_found" {
						t.Fatalf("false not_found for %s (k=%d mode=%v): %s", cmd, k, mode, r)
					}
					continue
				}
				if cmd == "get_gone" {
					t.Fatalf("get_gone unexpectedly succeeded (k=%d): %s", k, r)
				}
				if cmd == "list" {
					if !equalStringSets(listPaths(r.Doc), wantList) {
						t.Fatalf("short/wrong list at k=%d: %s", k, r)
					}
				} else {
					got, err := os.ReadFile(a[3])
					if err != nil {
						t.Fatalf("read get output at k=%d: %v", k, err)
					}
					if !bytes.Equal(got, lab.Files["b.txt"]) {
						t.Fatalf("wrong bytes for get at k=%d: %s", k, r)
					}
				}
			}
		}
		hasNonOK := false
		for k := range outcomes {
			if k != "ok" {
				hasNonOK = true
				break
			}
		}
		if !hasNonOK {
			t.Fatalf("no injected DB read failed for %s: %v", cmd, outcomes)
		}
	}
	assertProvenCurrent(t, lab)
}

func dbSweep(t *testing.T, lab *jlab.Lab, makeArgs func() []string, judge func(k int, r *jlab.Res)) {
	t.Helper()
	env, logPath := faultEnv(t, lab, lab.State, "read", "okdisk.db", "EIO", map[string]string{"dryrun": "1"})
	lab.RunEnv(env, makeArgs()...)
	n := len(fired(logPath))
	if n <= 0 {
		t.Fatalf("dbSweep calibration found no reads")
	}
	modes := []map[string]string{{"count": "1"}, {}}
	for _, mode := range modes {
		failed := 0
		for k := 0; k < n; k++ {
			extra := map[string]string{"skip": fmt.Sprintf("%d", k)}
			for mk, mv := range mode {
				extra[mk] = mv
			}
			env, logPath := faultEnv(t, lab, lab.State, "read", "okdisk.db", "EIO", extra)
			r := lab.RunEnv(env, makeArgs()...)
			if len(fired(logPath)) == 0 {
				continue
			}
			if r.Error == "candidate_invalid" {
				t.Fatalf("unexpected candidate_invalid (k=%d mode=%v): %s", k, mode, r)
			}
			if r.RC != 0 {
				failed++
			}
			judge(k, r)
		}
		if failed == 0 {
			t.Fatalf("no injected read changed the outcome (mode=%v)", mode)
		}
	}
}

func dirGenFromStatus(t *testing.T, doc map[string]any, dirID string) int {
	t.Helper()
	for _, raw := range testutil.Slice(doc, "dirs") {
		if m, ok := raw.(map[string]any); ok && testutil.Str(m, "id") == dirID {
			return testutil.Int(m, "generation")
		}
	}
	t.Fatalf("dir %s not in status: %v", dirID, doc)
	return 0
}

func hasDirID(doc map[string]any, dirID string) bool {
	for _, raw := range testutil.Slice(doc, "dirs") {
		if m, ok := raw.(map[string]any); ok && testutil.Str(m, "id") == dirID {
			return true
		}
	}
	return false
}

func TestProofEIO_DBReadEIOSweepIdempotentReplayNeverReapplies(t *testing.T) {
	lab := newWarmedLab(t)
	st0 := lab.OK(t, "status").Doc
	gen := dirGenFromStatus(t, st0, lab.Dir)
	data := lab.Infile(t, lab.Files["a.txt"])

	dbSweep(t, lab, func() []string {
		return []string{"put", lab.Dir, "a.txt", data, "k-a.txt"}
	}, func(k int, r *jlab.Res) {
		if r.RC == 0 {
			if !testutil.Bool(r.Doc, "replayed") {
				t.Fatalf("expected replayed=true at k=%d: %s", k, r)
			}
			if testutil.Int(r.Doc, "generation") >= gen+1 {
				t.Fatalf("expected generation < %d at k=%d: %s", gen+1, k, r)
			}
		}
		now := dirGenFromStatus(t, lab.OK(t, "status").Doc, lab.Dir)
		if now != gen {
			t.Fatalf("an idempotent retry created a new generation at read %d: %s", k, r)
		}
	})
	assertProvenCurrent(t, lab)
}

func TestProofEIO_DBReadEIOSweepStatusAndCheckNeverHideADirectory(t *testing.T) {
	lab := newWarmedLab(t)

	dbSweep(t, lab, func() []string { return []string{"status"} }, func(k int, r *jlab.Res) {
		if r.RC == 0 {
			if !hasDirID(r.Doc, lab.Dir) {
				t.Fatalf("status hid directory at k=%d: %s", k, r)
			}
			if len(testutil.Slice(r.Doc, "stores")) != 2 {
				t.Fatalf("status store count != 2 at k=%d: %s", k, r)
			}
		}
	})
	dbSweep(t, lab, func() []string { return []string{"check"} }, func(k int, r *jlab.Res) {
		if r.RC == 0 && testutil.Bool(r.Doc, "healthy") {
			if !hasDirID(r.Doc, lab.Dir) {
				t.Fatalf("healthy check hid directory at k=%d: %s", k, r)
			}
		}
	})
	if !testutil.Bool(lab.OK(t, "check").Doc, "healthy") {
		t.Fatalf("expected healthy check at end")
	}
}

func TestProofEIO_CommitRecordEIORefusesCleanup(t *testing.T) {
	lab := newWarmedLab(t)
	lab.OK(t, "put", lab.Dir, "b.txt", lab.Infile(t, []byte("bravo v2")), "k-b2") // superseded object = garbage
	lab.Files["b.txt"] = []byte("bravo v2")
	lab.Gen++
	before := storeTrees(t, lab.Stores)

	for _, g := range []int{1, lab.Gen} {
		r := runFault(t, lab, []string{"cleanup-plan"}, lab.Stores[1], "read", commitName(g), "EIO", true, nil)
		if r.RC == 0 {
			t.Fatalf("expected cleanup-plan to fail on commit %d EIO: %s", g, r)
		}
		if !equalStoreTrees(storeTrees(t, lab.Stores), before) {
			t.Fatalf("refused cleanup-plan changed stores")
		}
	}
	plan := lab.OK(t, "cleanup-plan").Doc
	if len(testutil.Slice(plan, "items")) == 0 {
		t.Fatalf("expected cleanup-plan items: %v", plan)
	}
	planID := testutil.Str(plan, "plan_id")
	r := runFault(t, lab, []string{"cleanup-apply", planID}, lab.Stores[1], "read", commitName(1), "EIO", true, nil)
	if r.RC == 0 {
		t.Fatalf("expected cleanup-apply to fail on commit 1 EIO: %s", r)
	}
	if !equalStoreTrees(storeTrees(t, lab.Stores), before) {
		t.Fatalf("a refused apply moved bytes")
	}
	lab.OK(t, "cleanup-apply", planID)
	assertProvenCurrent(t, lab)
	if !testutil.Bool(lab.OK(t, "check").Doc, "healthy") {
		t.Fatalf("expected check healthy=true")
	}
}

// ======================================================================================
// JournalProofEioTest
// ======================================================================================

var (
	decidedPoints = []string{"finalize_db_write", "finalize_before_unlink"}
	allPoints     = []string{"decision_db_write", "decision_before_unlink", "finalize_db_write", "finalize_before_unlink"}
)

func TestJournalProofEIO_UnreadableInflightRecordAfterRecoveryIsNotCurrent(t *testing.T) {
	for _, point := range decidedPoints {
		t.Run(point, func(t *testing.T) {
			lab := jlab.CrashedLab(t, point)
			before := storeTrees(t, lab.Stores)
			inflightCommit := commitName(lab.Gen + 1)

			env, logPath := faultEnv(t, lab, lab.Root, "read", inflightCommit, "EIO", nil)
			r, data := labGet(t, lab, "b.txt", env)
			if len(fired(logPath)) == 0 {
				t.Fatalf("fault did not fire: %s", r)
			}
			if r.Error == "candidate_invalid" {
				t.Fatalf("unexpected candidate_invalid: %s", r)
			}
			if !containsString(r.Warnings, "catalog_recovered") {
				t.Fatalf("expected catalog_recovered warning: %s", r)
			}
			if pathExists(lab.Journal()) {
				t.Fatalf("journal still exists after recovery")
			}
			if r.RC == 0 {
				if !bytes.Equal(data, lab.Files["b.txt"]) {
					t.Fatalf("b.txt bytes mismatch")
				}
				if !testutil.Bool(r.Doc, "latest_unknown") {
					t.Fatalf("expected latest_unknown=true: %s", r)
				}
			} else if !containsString([]string{"conflict", "replica_unavailable", "io_error"}, r.Error) {
				t.Fatalf("unexpected error: %s", r)
			}

			r = runFault(t, lab, []string{"get", lab.Dir, "c.txt", lab.Outfile()}, lab.Root, "read", inflightCommit, "EIO", true, nil)
			if r.Error == "not_found" { // the decided put may exist
				t.Fatalf("c.txt falsely reported not_found: %s", r)
			}
			r = runFault(t, lab, []string{"put", lab.Dir, "c.txt", lab.Inflight, "k-c"}, lab.Root, "read", inflightCommit, "EIO", false, nil)
			if r.RC == 0 {
				t.Fatalf("expected put to fail while inflight record is unreadable: %s", r)
			}
			if !equalStoreTrees(storeTrees(t, lab.Stores), before) {
				t.Fatalf("refused operations modified store bytes")
			}
			if ig := lab.Integrity(t); ig != "ok" {
				t.Fatalf("sqlite integrity_check=%q", ig)
			}
			jlab.FinishAndVerify(t, lab)
		})
	}
}

func runRollbackFault(t *testing.T, op, match, errno string) {
	t.Helper()
	for _, point := range allPoints {
		t.Run(point+"_"+op, func(t *testing.T) {
			lab := jlab.CrashedLab(t, point)
			jBefore, err := testutil.FileSHA256(lab.Journal())
			if err != nil {
				t.Fatalf("FileSHA256(journal): %v", err)
			}
			cmds := [][]string{
				{"status"},
				{"get", lab.Dir, "b.txt", lab.Outfile()},
				{"put", lab.Dir, "c.txt", lab.Inflight, "k-c"},
			}
			for _, cmd := range cmds {
				r := runFault(t, lab, cmd, lab.State, op, match, errno, true, nil)
				if r.RC == 0 {
					t.Fatalf("expected %v to fail under rollback fault: %s", cmd, r)
				}
				if containsString([]string{"candidate_invalid", "not_found"}, r.Error) {
					t.Fatalf("unexpected error %q for %v: %s", r.Error, cmd, r)
				}
				if containsString(r.Warnings, "catalog_recovered") {
					t.Fatalf("unexpected catalog_recovered warning on failed rollback: %s", r)
				}
				if !pathExists(lab.Journal()) {
					t.Fatalf("journal lost after a failed rollback")
				}
				jAfter, err := testutil.FileSHA256(lab.Journal())
				if err != nil {
					t.Fatalf("FileSHA256(journal) after: %v", err)
				}
				if jAfter != jBefore {
					t.Fatalf("journal modified during failed rollback")
				}
			}
			// fault cleared: SQLite's own rollback completes and nothing acknowledged is lost
			r := lab.Run("status")
			if r.RC != 0 {
				t.Fatalf("status after fault cleared failed: %s", r)
			}
			if !containsString(r.Warnings, "catalog_recovered") {
				t.Fatalf("expected catalog_recovered warning: %s", r)
			}
			if pathExists(lab.Journal()) {
				t.Fatalf("journal still present after recovery")
			}
			if ig := lab.Integrity(t); ig != "ok" {
				t.Fatalf("sqlite integrity_check=%q", ig)
			}
			jlab.AssertAcknowledged(t, lab)
			jlab.FinishAndVerify(t, lab)
		})
	}
}

func TestJournalProofEIO_JournalReadEIODuringRollback(t *testing.T) {
	runRollbackFault(t, "read", "okdisk.db-journal", "EIO")
}

func TestJournalProofEIO_DBWriteEIODuringRollback(t *testing.T) {
	runRollbackFault(t, "write", "/okdisk.db", "EIO")
}

func TestJournalProofEIO_DBWriteENOSPCDuringRollback(t *testing.T) {
	runRollbackFault(t, "write", "/okdisk.db", "ENOSPC")
}
