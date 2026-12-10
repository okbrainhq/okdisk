package maintdbfault

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"okdisk/tests/jlab"
	"okdisk/tests/testutil"
)

type faultSpec struct {
	op    string
	errno string
}

var (
	stride        = 1
	dbErrors      = []string{"io_error", "no_space", "locked"}
	falseVerdicts = []string{
		"exists", "not_found", "plan_invalid", "frozen", "conflict", "corrupt",
		"candidate_invalid", "regression_refused", "refused", "internal", "replica_stale",
	}
	allFaults = []faultSpec{
		{op: "read", errno: "EIO"},
		{op: "write", errno: "EIO"},
		{op: "write", errno: "ENOSPC"},
		{op: "fsync", errno: "EIO"},
	}
)

func initConfig() {
	if s := os.Getenv("MAINT_STRIDE"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 1 {
			stride = n
		}
	}
	// Negative-control aid only (never in a gate): MAINT_ACCEPT_CORRUPT=1 accepts SQLite's own
	// "malformed" verdict for an EIO-failed page read as a DB error.
	if os.Getenv("MAINT_ACCEPT_CORRUPT") == "1" {
		dbErrors = append(dbErrors, "corrupt")
		filtered := make([]string, 0, len(falseVerdicts))
		for _, v := range falseVerdicts {
			if v != "corrupt" {
				filtered = append(filtered, v)
			}
		}
		falseVerdicts = filtered
	}
}

func TestMain(m *testing.M) {
	flag.Parse()
	initConfig()

	listing := false
	if f := flag.Lookup("test.list"); f != nil && f.Value.String() != "" {
		listing = true
	}
	if !listing {
		if os.Getenv("DFAULT_STRICT") == "1" && (stride != 1 || os.Getenv("MAINT_ACCEPT_CORRUPT") == "1") {
			fmt.Fprintln(os.Stderr, "the gate (DFAULT_STRICT=1) refuses MAINT_STRIDE / MAINT_ACCEPT_CORRUPT")
			os.Exit(1)
		}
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

// ======================================================================================
// Local helpers
// ======================================================================================

func objects(t *testing.T, store string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	base := filepath.Join(store, "objects")
	err := filepath.Walk(base, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if !info.IsDir() && len(info.Name()) == 64 {
			out[info.Name()] = p
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk objects %s: %v", base, err)
	}
	return out
}

func valTypeOrder(v any) int {
	switch v.(type) {
	case nil:
		return 0
	case int64:
		return 1
	case float64:
		return 2
	case string:
		return 3
	case []byte:
		return 4
	default:
		return 5
	}
}

func cmpSQLiteVal(a, b any) int {
	ta, tb := valTypeOrder(a), valTypeOrder(b)
	if ta != tb {
		if ta < tb {
			return -1
		}
		return 1
	}
	switch va := a.(type) {
	case nil:
		return 0
	case int64:
		vb := b.(int64)
		if va < vb {
			return -1
		}
		if va > vb {
			return 1
		}
		return 0
	case float64:
		vb := b.(float64)
		if va < vb {
			return -1
		}
		if va > vb {
			return 1
		}
		return 0
	case string:
		vb := b.(string)
		return strings.Compare(va, vb)
	case []byte:
		return bytes.Compare(va, b.([]byte))
	default:
		return strings.Compare(fmt.Sprint(a), fmt.Sprint(b))
	}
}

func cmpRows(a, b []any) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if c := cmpSQLiteVal(a[i], b[i]); c != 0 {
			return c
		}
	}
	if len(a) < len(b) {
		return -1
	}
	if len(a) > len(b) {
		return 1
	}
	return 0
}

func queryRows(t *testing.T, dbPath, sql string, args ...any) [][]any {
	t.Helper()
	db, err := testutil.OpenSQLiteRO(dbPath)
	if err != nil {
		t.Fatalf("OpenSQLiteRO(%s): %v", dbPath, err)
	}
	defer db.Close()
	rs, err := db.Query(sql, args...)
	if err != nil {
		t.Fatalf("Query(%s, %q): %v", dbPath, sql, err)
	}
	sort.Slice(rs, func(i, j int) bool {
		return cmpRows(rs[i], rs[j]) < 0
	})
	return rs
}

func fileSHA(t *testing.T, p string) string {
	t.Helper()
	if _, err := os.Stat(p); err != nil {
		return ""
	}
	h, err := testutil.FileSHA256(p)
	if err != nil {
		t.Fatalf("FileSHA256(%s): %v", p, err)
	}
	return h
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func containsString(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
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

func assertFilesExact(t *testing.T, lab *maintLab) {
	t.Helper()
	lst := lab.OK(t, "list", lab.Dir).Doc
	got := make(map[string]bool)
	for _, raw := range testutil.Slice(lst, "files") {
		if m, ok := raw.(map[string]any); ok {
			got[testutil.Str(m, "path")] = true
		}
	}
	want := make(map[string]bool)
	for p, v := range lab.Files {
		if v != nil {
			want[p] = true
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("list paths=%v want %v: %v", got, want, lst)
	}
	keys := make([]string, 0, len(lab.Files))
	for p := range lab.Files {
		keys = append(keys, p)
	}
	sort.Strings(keys)
	for _, p := range keys {
		v := lab.Files[p]
		out := lab.Outfile()
		r := lab.Run("get", lab.Dir, p, out)
		if v == nil {
			if r.Error != "not_found" {
				t.Fatalf("expected not_found for %s, got %s", p, r)
			}
		} else {
			if r.RC != 0 {
				t.Fatalf("get %s failed: %s", p, r)
			}
			data, err := os.ReadFile(out)
			if err != nil {
				t.Fatalf("read %s: %v", out, err)
			}
			if !bytes.Equal(data, v) {
				t.Fatalf("get %s returned wrong bytes", p)
			}
		}
	}
}

// ======================================================================================
// maintLab and sweep harness
// ======================================================================================

type maintLab struct {
	*jlab.Lab
	ids []string
}

func newMaintLab(t *testing.T, thirdStore bool) *maintLab {
	t.Helper()
	base := jlab.NewLab(t)
	ml := &maintLab{Lab: base}
	st := base.OK(t, "status").Doc
	for _, raw := range testutil.Slice(st, "stores") {
		if m, ok := raw.(map[string]any); ok {
			ml.ids = append(ml.ids, testutil.Str(m, "id"))
		}
	}
	if thirdStore {
		s2 := filepath.Join(base.Root, "s2")
		if err := os.Mkdir(s2, 0o700); err != nil {
			base.Cleanup()
			t.Fatalf("mkdir s2: %v", err)
		}
		ml.ids = append(ml.ids, testutil.Str(base.OK(t, "register", s2).Doc, "id"))
		base.Stores = append(base.Stores, s2)
	}
	return ml
}

func (l *maintLab) rows(t *testing.T, sql string, args ...any) [][]any {
	t.Helper()
	// Read the live catalog directly, after a CLI open: a command whose write failed may have
	// left a hot journal, which only the core recovers (JOURNAL-FIX.md).
	l.OK(t, "status")
	return queryRows(t, l.DB(), sql, args...)
}

func (l *maintLab) members(t *testing.T, name string) map[string]any {
	t.Helper()
	if name == "" {
		name = "docs"
	}
	for _, raw := range testutil.Slice(l.OK(t, "status").Doc, "dirs") {
		if m, ok := raw.(map[string]any); ok && testutil.Str(m, "name") == name {
			return m
		}
	}
	return nil
}

func faultEnv(t *testing.T, lab *maintLab, prefix, op, match, errno string, extra map[string]string) (map[string]string, string) {
	t.Helper()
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
		"DFAULT_MATCH":  match,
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
	for _, l := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

type sweepOpts struct {
	faults       []faultSpec
	where        func(*maintLab) (string, string)
	minPoints    int
	trueVerdicts []string
	maySucceed   []string
}

type sweepStat struct {
	total    int
	fired    int
	outcomes map[string]int
}

func runSweep(
	t *testing.T,
	makeFixture func() (*maintLab, []string, any),
	judge func(lab *maintLab, ctx any, r *jlab.Res, why string),
	opts sweepOpts,
) map[string]sweepStat {
	t.Helper()
	faults := opts.faults
	if len(faults) == 0 {
		faults = []faultSpec{{op: "read", errno: "EIO"}}
	}
	where := opts.where
	if where == nil {
		where = func(lab *maintLab) (string, string) {
			return lab.State, "okdisk.db"
		}
	}
	minPoints := opts.minPoints
	if minPoints <= 0 {
		minPoints = 1
	}

	var forbidden []string
	for _, v := range falseVerdicts {
		if !containsString(opts.trueVerdicts, v) {
			forbidden = append(forbidden, v)
		}
	}

	stats := make(map[string]sweepStat)
	for _, fs := range faults {
		lab, args, _ := makeFixture()
		prefix, match := where(lab)
		env, logPath := faultEnv(t, lab, prefix, fs.op, match, fs.errno, map[string]string{"dryrun": "1"})
		dry := lab.RunEnv(env, args...)
		n := len(fired(logPath))
		lab.Cleanup()
		if n < minPoints {
			t.Fatalf("calibration found no %s calls (n=%d < %d): %s", fs.op, n, minPoints, dry)
		}

		firedCount := 0
		failedCount := 0
		outcomes := make(map[string]int)

		type modeSpec struct {
			name  string
			extra map[string]string
		}
		modes := []modeSpec{
			{name: "once", extra: map[string]string{"count": "1"}},
			{name: "persistent", extra: nil},
		}

		for _, mode := range modes {
			for k := 0; k < n; k += stride {
				func() {
					lab, args, ctx := makeFixture()
					defer lab.Cleanup()
					prefix, match := where(lab)
					extra := map[string]string{"skip": fmt.Sprintf("%d", k)}
					for ek, ev := range mode.extra {
						extra[ek] = ev
					}
					env, logPath := faultEnv(t, lab, prefix, fs.op, match, fs.errno, extra)
					r := lab.RunEnv(env, args...)
					if len(fired(logPath)) == 0 {
						return
					}
					firedCount++
					if r.RC != 0 {
						failedCount++
					}
					key := r.Error
					if r.RC == 0 {
						ws := append([]string(nil), r.Warnings...)
						sort.Strings(ws)
						var sb strings.Builder
						sb.WriteString("ok")
						for _, w := range ws {
							sb.WriteByte('+')
							sb.WriteString(w)
						}
						key = sb.String()
					}
					outcomes[key]++
					why := fmt.Sprintf("(%s, %s, k=%d, %s, %s)", fs.op, fs.errno, k, mode.name, r)
					if r.Doc == nil {
						t.Fatalf("expected JSON doc: %s", why)
					}
					if r.RC != 0 && containsString(forbidden, r.Error) {
						t.Fatalf("forbidden false verdict %q: %s", r.Error, why)
					}
					judge(lab, ctx, r, why)
				}()
			}
		}
		if firedCount == 0 {
			t.Fatalf("no %s fault fired", fs.op)
		}
		if !containsString(opts.maySucceed, fs.op) && failedCount == 0 {
			t.Fatalf("no injected %s %s changed the outcome: %v", fs.op, fs.errno, outcomes)
		}
		stats[fs.op+"/"+fs.errno] = sweepStat{total: n, fired: firedCount, outcomes: outcomes}
	}
	t.Logf("%s: %+v", t.Name(), stats)
	return stats
}

// ======================================================================================
// MkdirTest
// ======================================================================================

func TestMkdir_PlacementAndDuplicateCheckNeverGuess(t *testing.T) {
	sweepMkdirPlacement(t, false)
}

// The pinned form (mkdir NAME R STORE_ID...) asks for an assignment the automatic choice would
// never make here: a DB fault may refuse it, but never place the directory anywhere else.
func TestMkdir_PinnedPlacementNeverGuess(t *testing.T) {
	sweepMkdirPlacement(t, true)
}

func sweepMkdirPlacement(t *testing.T, pinned bool) {
	placement := func(lab *maintLab) ([]string, []string) {
		if pinned {
			expect := []string{lab.ids[1], lab.ids[0]}
			return append([]string{"mkdir", "new", "2"}, expect...), expect
		}
		return []string{"mkdir", "new", "2"}, []string{lab.ids[2], lab.ids[0]}
	}
	makeFixture := func() (*maintLab, []string, any) {
		lab := newMaintLab(t, true)
		args, _ := placement(lab)
		return lab, args, nil
	}

	// Control run
	{
		lab, args, _ := makeFixture()
		defer lab.Cleanup()
		r := lab.OK(t, args...)
		_, expect := placement(lab)
		if !reflect.DeepEqual(testutil.StringSlice(r.Doc, "stores"), expect) {
			t.Fatalf("expected placement %v, got %s", expect, r)
		}
		if got := lab.Run("mkdir", "docs", "2").Error; got != "exists" {
			t.Fatalf("control duplicate mkdir error=%q want exists", got)
		}
	}

	judge := func(lab *maintLab, ctx any, r *jlab.Res, why string) {
		newDir := lab.members(t, "new")
		args, expect := placement(lab)
		if r.RC == 0 {
			if !reflect.DeepEqual(testutil.StringSlice(r.Doc, "stores"), expect) {
				t.Fatalf("wrong placement %v want %v: %s", testutil.StringSlice(r.Doc, "stores"), expect, why)
			}
			if testutil.Str(newDir, "state") != "ok" {
				t.Fatalf("expected state=ok: %v (%s)", newDir, why)
			}
		} else if r.Error == "in_doubt" {
			if newDir == nil {
				t.Fatalf("expected new dir to exist on in_doubt: %s", why)
			}
			rr := lab.Run("repair", testutil.Str(newDir, "id"))
			if rr.RC != 0 {
				t.Fatalf("repair failed after in_doubt: %s (%s)", rr, why)
			}
			if testutil.Str(lab.members(t, "new"), "state") != "ok" {
				t.Fatalf("expected state=ok after repair: %s", why)
			}
		} else {
			if !containsString(dbErrors, r.Error) {
				t.Fatalf("expected error in %v, got %q: %s", dbErrors, r.Error, why)
			}
			if newDir != nil {
				t.Fatalf("a failed mkdir left a directory: %s", why)
			}
			retry := lab.OK(t, args...)
			if !reflect.DeepEqual(testutil.StringSlice(retry.Doc, "stores"), expect) {
				t.Fatalf("retry placement mismatch: %s (%s)", retry, why)
			}
		}
		count := 0
		for _, raw := range testutil.Slice(lab.OK(t, "status").Doc, "dirs") {
			if m, ok := raw.(map[string]any); ok && testutil.Str(m, "name") == "new" {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("expected exactly 1 'new' dir, got %d: %s", count, why)
		}
		if got := testutil.StringSlice(lab.members(t, "new"), "stores"); !reflect.DeepEqual(got, expect) {
			t.Fatalf("directory assigned to %v want %v: %s", got, expect, why)
		}
		if !testutil.Bool(lab.OK(t, "check").Doc, "healthy") {
			t.Fatalf("check not healthy: %s", why)
		}
	}

	runSweep(t, makeFixture, judge, sweepOpts{faults: allFaults})
}

func TestMkdir_DuplicateNameIsNeverCreated(t *testing.T) {
	makeFixture := func() (*maintLab, []string, any) {
		lab := newMaintLab(t, false)
		return lab, []string{"mkdir", "docs", "2"}, nil
	}
	judge := func(lab *maintLab, ctx any, r *jlab.Res, why string) {
		if r.RC == 0 {
			t.Fatalf("duplicate mkdir unexpectedly succeeded: %s", why)
		}
		var names []string
		for _, raw := range testutil.Slice(lab.OK(t, "status").Doc, "dirs") {
			if m, ok := raw.(map[string]any); ok {
				names = append(names, testutil.Str(m, "name"))
			}
		}
		if !reflect.DeepEqual(names, []string{"docs"}) {
			t.Fatalf("expected dirs=[docs], got %v: %s", names, why)
		}
		if got := lab.Run("mkdir", "docs", "2").Error; got != "exists" {
			t.Fatalf("expected exists on retry, got %q: %s", got, why)
		}
	}
	runSweep(t, makeFixture, judge, sweepOpts{trueVerdicts: []string{"exists"}})
}

// ======================================================================================
// RepairTest
// ======================================================================================

func TestRepair_NeverReportsAnUnrepairedMemberComplete(t *testing.T) {
	want := testutil.SHA256Hex(bytes.Repeat([]byte("bravo"), 999))

	makeFixture := func() (*maintLab, []string, any) {
		lab := newMaintLab(t, false)
		obj := objects(t, lab.Stores[1])[testutil.SHA256Hex(lab.Files["b.txt"])]
		if err := os.Remove(obj); err != nil {
			lab.Cleanup()
			t.Fatalf("remove object %s: %v", obj, err)
		}
		return lab, []string{"repair", lab.Dir}, nil
	}

	judge := func(lab *maintLab, ctx any, r *jlab.Res, why string) {
		if r.RC == 0 && testutil.Bool(r.Doc, "complete") {
			if _, ok := objects(t, lab.Stores[1])[want]; !ok {
				t.Fatalf("repair answered complete, object not restored: %s", why)
			}
			if !testutil.Bool(lab.OK(t, "check").Doc, "healthy") {
				t.Fatalf("check not healthy after complete repair: %s", why)
			}
		} else if r.RC != 0 {
			if !containsString(dbErrors, r.Error) {
				t.Fatalf("expected error in %v, got %q: %s", dbErrors, r.Error, why)
			}
		}
		rr := lab.Run("repair", lab.Dir) // converges once the fault is gone
		if rr.RC != 0 || !testutil.Bool(rr.Doc, "complete") {
			t.Fatalf("clean repair did not complete: %s (%s)", rr, why)
		}
		if _, ok := objects(t, lab.Stores[1])[want]; !ok {
			t.Fatalf("object still missing on s1 after clean repair: %s", why)
		}
		if !testutil.Bool(lab.OK(t, "check").Doc, "healthy") {
			t.Fatalf("check not healthy after clean repair: %s", why)
		}
		assertFilesExact(t, lab)
	}

	// repair of a lost object writes nothing to the catalog (the state is already ok): reads only
	runSweep(t, makeFixture, judge, sweepOpts{})
}

func TestRepair_NeverRunsDuringARebalance(t *testing.T) {
	makeFixture := func() (*maintLab, []string, any) {
		lab := newMaintLab(t, true)
		r := lab.RunEnv(
			lab.EnvMap(map[string]string{"OKDISK_CRASH": "rebalance_after_freeze"}),
			"rebalance", lab.Dir, lab.ids[1], lab.ids[2],
		)
		if r.RC != testutil.CrashExit {
			lab.Cleanup()
			t.Fatalf("expected crash exit %d, got %s", testutil.CrashExit, r)
		}
		before, err := testutil.TreeSnapshot(lab.Root)
		if err != nil {
			lab.Cleanup()
			t.Fatalf("TreeSnapshot: %v", err)
		}
		return lab, []string{"repair", lab.Dir}, before
	}

	// Control
	{
		lab, args, _ := makeFixture()
		defer lab.Cleanup()
		if got := lab.Run(args...).Error; got != "frozen" {
			t.Fatalf("control repair during rebalance error=%q want frozen", got)
		}
	}

	allowed := append(append([]string(nil), dbErrors...), "frozen")
	judge := func(lab *maintLab, ctx any, r *jlab.Res, why string) {
		if r.RC == 0 {
			t.Fatalf("repair ran during a rebalance: %s", why)
		}
		if !containsString(allowed, r.Error) {
			t.Fatalf("expected error in %v, got %q: %s", allowed, r.Error, why)
		}
		if got := lab.Run("repair", lab.Dir).Error; got != "frozen" {
			t.Fatalf("clean repair error=%q want frozen: %s", got, why)
		}
		if rr := lab.Run("rebalance", lab.Dir, lab.ids[1], lab.ids[2]); rr.RC != 0 {
			t.Fatalf("resume rebalance failed: %s (%s)", rr, why)
		}
		if !testutil.Bool(lab.OK(t, "check").Doc, "healthy") {
			t.Fatalf("check not healthy after rebalance resume: %s", why)
		}
	}

	runSweep(t, makeFixture, judge, sweepOpts{trueVerdicts: []string{"frozen"}})
}

func TestRepair_RetiredFenceIsRecordedOnlyWhenWritten(t *testing.T) {
	makeFixture := func() (*maintLab, []string, any) {
		lab := newMaintLab(t, true)
		away := lab.Stores[1] + ".away"
		if err := os.Rename(lab.Stores[1], away); err != nil {
			lab.Cleanup()
			t.Fatalf("hide s1: %v", err)
		}
		r := lab.Run("rebalance", lab.Dir, lab.ids[1], lab.ids[2])
		if r.RC != 0 || !containsString(r.Warnings, "old_store_unfenced") {
			lab.Cleanup()
			t.Fatalf("expected rebalance ok + old_store_unfenced, got %s", r)
		}
		if err := os.Rename(away, lab.Stores[1]); err != nil {
			lab.Cleanup()
			t.Fatalf("unhide s1: %v", err)
		}
		if testutil.Bool(lab.OK(t, "check").Doc, "healthy") {
			lab.Cleanup()
			t.Fatalf("expected unhealthy check before repair fences retiree")
		}
		return lab, []string{"repair", lab.Dir}, nil
	}

	fencedRow := func(lab *maintLab) [][]any {
		return lab.rows(t, "SELECT store_id, fenced FROM retired")
	}

	judge := func(lab *maintLab, ctx any, r *jlab.Res, why string) {
		onStore := pathExists(filepath.Join(lab.Stores[1], "dirs", lab.Dir, "retired.json"))
		wantRow := [][]any{{lab.ids[1], int64(1)}}
		if r.RC == 0 {
			if testutil.Int(r.Doc, "retired_fenced") != 1 {
				t.Fatalf("expected retired_fenced=1: %s", why)
			}
			if !reflect.DeepEqual(fencedRow(lab), wantRow) {
				t.Fatalf("retired row=%v want %v: %s", fencedRow(lab), wantRow, why)
			}
			if !onStore {
				t.Fatalf("expected retired.json on store: %s", why)
			}
			if !testutil.Bool(lab.OK(t, "check").Doc, "healthy") {
				t.Fatalf("check not healthy: %s", why)
			}
		} else {
			if !containsString(dbErrors, r.Error) {
				t.Fatalf("expected error in %v, got %q: %s", dbErrors, r.Error, why)
			}
		}
		rr := lab.Run("repair", lab.Dir)
		if rr.RC != 0 {
			t.Fatalf("clean repair failed: %s (%s)", rr, why)
		}
		if !reflect.DeepEqual(fencedRow(lab), wantRow) {
			t.Fatalf("retired row after clean repair=%v want %v: %s", fencedRow(lab), wantRow, why)
		}
		if !testutil.Bool(lab.OK(t, "check").Doc, "healthy") {
			t.Fatalf("check not healthy after clean repair: %s", why)
		}
		assertFilesExact(t, lab)
	}

	runSweep(t, makeFixture, judge, sweepOpts{faults: allFaults})
}

// ======================================================================================
// RebalanceTest
// ======================================================================================

func TestRebalance_NeverCutsOverToAnIncompleteCopy(t *testing.T) {
	live := []string{
		testutil.SHA256Hex([]byte("alpha\n")),
		testutil.SHA256Hex(bytes.Repeat([]byte("bravo"), 999)),
	}

	makeFixture := func() (*maintLab, []string, any) {
		lab := newMaintLab(t, true)
		return lab, []string{"rebalance", lab.Dir, lab.ids[1], lab.ids[2]}, nil
	}

	hasAllLive := func(store string) bool {
		objs := objects(t, store)
		for _, h := range live {
			if _, ok := objs[h]; !ok {
				return false
			}
		}
		return true
	}

	allowed := append(append([]string(nil), dbErrors...), "in_doubt")
	judge := func(lab *maintLab, ctx any, r *jlab.Res, why string) {
		if r.RC == 0 {
			if !hasAllLive(lab.Stores[2]) {
				t.Fatalf("cut over to an incomplete copy: %s", why)
			}
		} else {
			if !containsString(allowed, r.Error) {
				t.Fatalf("expected error in %v, got %q: %s", allowed, r.Error, why)
			}
			rr := lab.Run("rebalance", lab.Dir, lab.ids[1], lab.ids[2])
			if rr.RC != 0 {
				t.Fatalf("resume rebalance failed: %s (%s)", rr, why)
			}
		}
		if !hasAllLive(lab.Stores[2]) {
			t.Fatalf("s2 missing live objects: %s", why)
		}
		ck := lab.OK(t, "check").Doc
		if !testutil.Bool(ck, "healthy") {
			// only an unrecorded retirement fence may remain (reported by a warning); repair records it
			if r.RC == 0 && !containsString(r.Warnings, "retired_fence_not_recorded") {
				t.Fatalf("unhealthy after ok rebalance without retired_fence_not_recorded warning: %s (%v)", why, ck)
			}
			lab.OK(t, "repair", lab.Dir)
			ck = lab.OK(t, "check").Doc
		}
		if !testutil.Bool(ck, "healthy") {
			t.Fatalf("check still unhealthy: %s (%v)", why, ck)
		}
		assertFilesExact(t, lab)
	}

	runSweep(t, makeFixture, judge, sweepOpts{faults: allFaults})
}

// ======================================================================================
// CleanupTest
// ======================================================================================

func newGarbageLab(t *testing.T) *maintLab {
	t.Helper()
	lab := newMaintLab(t, false)
	lab.OK(t, "put", lab.Dir, "b.txt", lab.Infile(t, []byte("bravo v2")), "k-b2") // the old object is garbage
	lab.Files["b.txt"] = []byte("bravo v2")
	return lab
}

type cleanupItem struct {
	store string
	kind  string
	path  string
}

func sortedCleanupItems(doc map[string]any) []cleanupItem {
	var out []cleanupItem
	for _, raw := range testutil.Slice(doc, "items") {
		if m, ok := raw.(map[string]any); ok {
			out = append(out, cleanupItem{
				store: testutil.Str(m, "store"),
				kind:  testutil.Str(m, "kind"),
				path:  testutil.Str(m, "path"),
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].store != out[j].store {
			return out[i].store < out[j].store
		}
		if out[i].kind != out[j].kind {
			return out[i].kind < out[j].kind
		}
		return out[i].path < out[j].path
	})
	return out
}

func TestCleanup_Plan(t *testing.T) {
	makeFixture := func() (*maintLab, []string, any) {
		lab := newGarbageLab(t)
		return lab, []string{"cleanup-plan"}, storeTrees(t, lab.Stores)
	}

	judge := func(lab *maintLab, ctx any, r *jlab.Res, why string) {
		before := ctx.(map[string]map[string]testutil.TreeEntry)
		if !equalStoreTrees(storeTrees(t, lab.Stores), before) {
			t.Fatalf("a cleanup plan changed store bytes: %s", why)
		}
		if r.RC == 0 { // the full plan: the same items as a fault-free plan of the same lab
			got := sortedCleanupItems(r.Doc)
			want := sortedCleanupItems(lab.OK(t, "cleanup-plan").Doc)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("cleanup-plan items mismatch: got %v want %v (%s)", got, want, why)
			}
		} else if !containsString(dbErrors, r.Error) {
			t.Fatalf("expected error in %v, got %q: %s", dbErrors, r.Error, why)
		}
	}

	runSweep(t, makeFixture, judge, sweepOpts{faults: allFaults})
}

func TestCleanup_Apply(t *testing.T) {
	type applyCtx struct {
		before map[string]map[string]testutil.TreeEntry
		nitems int
		planID string
	}

	makeFixture := func() (*maintLab, []string, any) {
		lab := newGarbageLab(t)
		plan := lab.OK(t, "cleanup-plan").Doc
		planID := testutil.Str(plan, "plan_id")
		return lab, []string{"cleanup-apply", planID}, applyCtx{
			before: storeTrees(t, lab.Stores),
			nitems: len(testutil.Slice(plan, "items")),
			planID: planID,
		}
	}

	// Control: genuinely unknown plan
	{
		lab, _, _ := makeFixture()
		defer lab.Cleanup()
		if got := lab.Run("cleanup-apply", strings.Repeat("0", 32)).Error; got != "plan_invalid" {
			t.Fatalf("control unknown plan error=%q want plan_invalid", got)
		}
	}

	judge := func(lab *maintLab, ctx any, r *jlab.Res, why string) {
		c := ctx.(applyCtx)
		if r.RC != 0 {
			if !containsString(dbErrors, r.Error) {
				t.Fatalf("expected error in %v, got %q: %s", dbErrors, r.Error, why)
			}
			if !equalStoreTrees(storeTrees(t, lab.Stores), c.before) {
				t.Fatalf("a failed apply moved bytes: %s", why)
			}
			rr := lab.Run("cleanup-apply", c.planID)
			moved := testutil.Int(rr.Doc, "moved_to_trash") + testutil.Int(rr.Doc, "purged")
			if rr.RC != 0 || moved != c.nitems {
				t.Fatalf("retry cleanup-apply failed or moved %d != %d: %s (%s)", moved, c.nitems, rr, why)
			}
		} else {
			moved := testutil.Int(r.Doc, "moved_to_trash") + testutil.Int(r.Doc, "purged")
			if moved != c.nitems {
				t.Fatalf("moved %d != %d: %s", moved, c.nitems, why)
			}
			state := lab.rows(t, "SELECT state FROM cleanup_plans WHERE id=?", c.planID)
			planRecorded := true
			if testutil.HasKey(r.Doc, "plan_recorded") {
				planRecorded = testutil.Bool(r.Doc, "plan_recorded")
			}
			if planRecorded {
				if !reflect.DeepEqual(state, [][]any{{"applied"}}) {
					t.Fatalf("expected plan state applied, got %v: %s", state, why)
				}
			} else {
				if !containsString(r.Warnings, "plan_state_not_recorded") {
					t.Fatalf("expected plan_state_not_recorded warning: %s", why)
				}
				if !reflect.DeepEqual(state, [][]any{{"planned"}}) {
					t.Fatalf("expected plan state planned, got %v: %s", state, why)
				}
				rr := lab.Run("cleanup-apply", c.planID) // revalidated: nothing more to move
				if rr.RC != 0 || testutil.Int(rr.Doc, "moved_to_trash") != 0 || testutil.Int(rr.Doc, "purged") != 0 {
					t.Fatalf("re-apply after unrecorded state moved more items: %s (%s)", rr, why)
				}
			}
		}
		assertFilesExact(t, lab)
		if !testutil.Bool(lab.OK(t, "check").Doc, "healthy") {
			t.Fatalf("check not healthy: %s", why)
		}
	}

	// after the moves only the plan's own state is written: a failed write there is reported
	// (plan_recorded:false + warning), the moves stand and a re-apply moves nothing more
	runSweep(t, makeFixture, judge, sweepOpts{
		faults:     allFaults,
		maySucceed: []string{"write", "fsync"},
	})
}

// ======================================================================================
// RebuildTest
// ======================================================================================

var candTables = map[string]string{
	"dirs":    "SELECT dir_id, name, replicas, epoch, head_gen, head_hash, state, detail FROM dirs",
	"members": "SELECT dir_id, pos, store_id FROM members",
	"entries": "SELECT dir_id, path, generation, object, size, deleted FROM entries",
	"idem":    "SELECT dir_id, key, generation, txid, op, path, object, size FROM idem",
	"retired": "SELECT dir_id, store_id, epoch, generation, fenced FROM retired",
	"stores":  "SELECT store_id, path, root_ino, root_dev FROM stores",
	"report":  "SELECT dir_id, report FROM rebuild_report",
	"meta":    "SELECT key, value FROM meta WHERE key IN ('catalog_id','kind','schema_version','rebuild_complete')",
}

func candDump(t *testing.T, dbPath string) map[string][][]any {
	t.Helper()
	out := make(map[string][][]any, len(candTables))
	for k, q := range candTables {
		out[k] = queryRows(t, dbPath, q)
	}
	return out
}

func dumpWithoutMeta(d map[string][][]any) map[string][][]any {
	out := make(map[string][][]any, len(d))
	for k, v := range d {
		if k != "meta" {
			out[k] = v
		}
	}
	return out
}

func runRebuildSweep(t *testing.T, partial bool) {
	t.Helper()

	storesFor := func(lab *maintLab) []string {
		if partial {
			return lab.Stores[:1]
		}
		return lab.Stores
	}

	makeFixture := func() (*maintLab, []string, any) {
		lab := newMaintLab(t, false)
		cand := filepath.Join(lab.Root, "cand.db")
		args := append([]string{"rebuild", cand}, storesFor(lab)...)
		return lab, args, cand
	}

	wantState := "ok"
	if partial {
		wantState = "partial"
	}

	// Baseline verification
	{
		lab, args, ctx := makeFixture()
		defer lab.Cleanup()
		cand := ctx.(string)
		lab.OK(t, args...)
		dump := candDump(t, cand)
		states := make(map[string]bool)
		for _, row := range dump["dirs"] {
			states[fmt.Sprint(row[6])] = true
		}
		if !reflect.DeepEqual(states, map[string]bool{wantState: true}) {
			t.Fatalf("baseline rebuild dir states=%v want {%s}", states, wantState)
		}
	}

	judge := func(lab *maintLab, ctx any, r *jlab.Res, why string) {
		cand := ctx.(string)
		if r.RC != 0 {
			if !containsString(dbErrors, r.Error) {
				t.Fatalf("expected error in %v, got %q: %s", dbErrors, r.Error, why)
			}
			if pathExists(cand) {
				t.Fatalf("a failed rebuild published a candidate: %s", why)
			}
			if pathExists(cand + ".building") {
				t.Fatalf("leftover .building file: %s", why)
			}
			if pathExists(cand + ".building-journal") {
				t.Fatalf("leftover .building-journal file: %s", why)
			}
		} else {
			// Compare published candidate against a clean rebuild of the same lab.
			candClean := filepath.Join(lab.Root, "cand-clean.db")
			cleanArgs := append([]string{"rebuild", candClean}, storesFor(lab)...)
			lab.OK(t, cleanArgs...)
			got := candDump(t, cand)
			want := candDump(t, candClean)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("published candidate differs: got %v want %v (%s)", got, want, why)
			}
		}
	}

	// the candidate is built under lab.Root (outside STATE): fault its files only
	runSweep(t, makeFixture, judge, sweepOpts{
		faults: allFaults,
		where: func(lab *maintLab) (string, string) {
			return lab.Root, "cand.db"
		},
	})
}

func TestRebuild_Complete(t *testing.T) {
	runRebuildSweep(t, false)
}

func TestRebuild_Partial(t *testing.T) {
	runRebuildSweep(t, true)
}

// ======================================================================================
// PromoteTest
// ======================================================================================

func newCandidateLab(t *testing.T) (*maintLab, string) {
	t.Helper()
	lab := newMaintLab(t, false)
	cand := filepath.Join(lab.Root, "cand.db")
	args := append([]string{"rebuild", cand}, lab.Stores...)
	rb := lab.OK(t, args...)
	if !testutil.Bool(rb.Doc, "complete") {
		lab.Cleanup()
		t.Fatalf("expected rebuild complete=true: %s", rb)
	}
	return lab, cand
}

func hasMetaPair(meta [][]any, key, val string) bool {
	for _, row := range meta {
		if len(row) >= 2 && fmt.Sprint(row[0]) == key && fmt.Sprint(row[1]) == val {
			return true
		}
	}
	return false
}

func TestPromote_ValidCandidate(t *testing.T) {
	type promoteCtx struct {
		cand    string
		liveSHA string
		dump    map[string][][]any
	}

	makeFixture := func() (*maintLab, []string, any) {
		lab, cand := newCandidateLab(t)
		return lab, []string{"promote", cand}, promoteCtx{
			cand:    cand,
			liveSHA: fileSHA(t, lab.DB()),
			dump:    candDump(t, cand),
		}
	}

	judge := func(lab *maintLab, ctx any, r *jlab.Res, why string) {
		c := ctx.(promoteCtx)
		if pathExists(filepath.Join(lab.State, "okdisk.db.promote")) {
			t.Fatalf("leftover okdisk.db.promote: %s", why)
		}
		if r.RC != 0 {
			if !containsString(dbErrors, r.Error) {
				t.Fatalf("expected error in %v, got %q: %s", dbErrors, r.Error, why)
			}
			if fileSHA(t, lab.DB()) != c.liveSHA {
				t.Fatalf("a failed promote changed the live database: %s", why)
			}
			if rr := lab.Run("promote", c.cand); rr.RC != 0 {
				t.Fatalf("clean promote failed: %s (%s)", rr, why)
			}
		}
		lab.OK(t, "status")
		got := candDump(t, lab.DB())
		if !reflect.DeepEqual(dumpWithoutMeta(got), dumpWithoutMeta(c.dump)) {
			t.Fatalf("promoted DB tables differ from candidate: %s", why)
		}
		if !hasMetaPair(got["meta"], "kind", "authoritative") {
			t.Fatalf("expected (kind, authoritative) in meta %v: %s", got["meta"], why)
		}
		assertFilesExact(t, lab)
		if !testutil.Bool(lab.OK(t, "check").Doc, "healthy") {
			t.Fatalf("check not healthy: %s", why)
		}
	}

	runSweep(t, makeFixture, judge, sweepOpts{faults: allFaults})
}

func TestPromote_StaleCandidateNeverInstalls(t *testing.T) {
	makeFixture := func() (*maintLab, []string, any) {
		lab, cand := newCandidateLab(t)
		lab.OK(t, "put", lab.Dir, "c.txt", lab.Infile(t, []byte("charlie")), "k-c")
		lab.Files["c.txt"] = []byte("charlie")
		return lab, []string{"promote", cand}, fileSHA(t, lab.DB())
	}

	// Control
	{
		lab, args, _ := makeFixture()
		defer lab.Cleanup()
		if got := lab.Run(args...).Error; got != "regression_refused" {
			t.Fatalf("control stale promote error=%q want regression_refused", got)
		}
	}

	allowed := append(append([]string(nil), dbErrors...), "regression_refused", "candidate_invalid")
	judge := func(lab *maintLab, ctx any, r *jlab.Res, why string) {
		liveSHA := ctx.(string)
		if r.RC == 0 {
			t.Fatalf("a stale candidate was installed: %s", why)
		}
		if !containsString(allowed, r.Error) {
			t.Fatalf("expected error in %v, got %q: %s", allowed, r.Error, why)
		}
		if fileSHA(t, lab.DB()) != liveSHA {
			t.Fatalf("stale promote modified live DB: %s", why)
		}
		assertFilesExact(t, lab)
	}

	runSweep(t, makeFixture, judge, sweepOpts{
		faults:       allFaults,
		trueVerdicts: []string{"regression_refused", "candidate_invalid"},
	})
}

func TestPromote_NeverDiscardsALiveInDoubtDecision(t *testing.T) {
	makeFixture := func() (*maintLab, []string, any) {
		lab, cand := newCandidateLab(t)
		r := lab.RunEnv(
			lab.EnvMap(map[string]string{"OKDISK_CRASH": "after_pending"}),
			"put", lab.Dir, "c.txt", lab.Infile(t, []byte("charlie")), "k-c",
		)
		if r.RC != testutil.CrashExit {
			lab.Cleanup()
			t.Fatalf("expected crash exit %d, got %s", testutil.CrashExit, r)
		}
		if got := queryRows(t, lab.DB(), "SELECT COUNT(*) FROM pending"); !reflect.DeepEqual(got, [][]any{{int64(1)}}) {
			lab.Cleanup()
			t.Fatalf("expected 1 pending row, got %v", got)
		}
		return lab, []string{"promote", cand}, fileSHA(t, lab.DB())
	}

	// Control
	{
		lab, args, _ := makeFixture()
		defer lab.Cleanup()
		if got := lab.Run(args...).Error; got != "refused" {
			t.Fatalf("control in-doubt promote error=%q want refused", got)
		}
	}

	allowed := append(append([]string(nil), dbErrors...), "refused")
	judge := func(lab *maintLab, ctx any, r *jlab.Res, why string) {
		liveSHA := ctx.(string)
		if r.RC == 0 {
			t.Fatalf("promote replaced a catalog holding an in-doubt decision: %s", why)
		}
		if !containsString(allowed, r.Error) {
			t.Fatalf("expected error in %v, got %q: %s", allowed, r.Error, why)
		}
		if fileSHA(t, lab.DB()) != liveSHA {
			t.Fatalf("refused promote modified live DB: %s", why)
		}
		if got := lab.rows(t, "SELECT COUNT(*) FROM pending"); !reflect.DeepEqual(got, [][]any{{int64(1)}}) {
			t.Fatalf("pending row lost: %v (%s)", got, why)
		}
	}

	runSweep(t, makeFixture, judge, sweepOpts{
		faults:       allFaults,
		trueVerdicts: []string{"refused"},
	})
}

// ======================================================================================
// ForgetTest (dir-forget: a live directory whose stores are missing from disk)
// ======================================================================================

var forgetTables = []string{
	"dirs", "members", "entries", "folders", "idem", "trash", "trash_items", "retired", "transitions", "pending",
}

type forgetCtx struct {
	lost   string   // the R=1 directory on the missing store
	store  string   // id of the missing store
	gone   string   // where the missing store's bytes are kept
	roots  []string // every store tree, present or not
	before map[string]map[string]testutil.TreeEntry
	rows   map[string]int64 // catalog rows of the directory per table, before
	gen    int
}

func forgetRowCounts(t *testing.T, lab *maintLab, did string) map[string]int64 {
	t.Helper()
	out := make(map[string]int64, len(forgetTables))
	for _, table := range forgetTables {
		rs := lab.rows(t, "SELECT COUNT(*) FROM "+table+" WHERE dir_id=?", did)
		out[table] = rs[0][0].(int64)
	}
	return out
}

func forgetReceipts(t *testing.T, lab *maintLab, did string) [][]any {
	t.Helper()
	return lab.rows(t, "SELECT value FROM meta WHERE key=?", "forgotten_dir/"+did)
}

// newForgetLab adds, to the usual lab, a third store that holds one R=1 directory ("lost": two
// files, a bin item, an idempotency row), and then takes that store away (path_missing).
func newForgetLab(t *testing.T) (*maintLab, forgetCtx) {
	t.Helper()
	lab := newMaintLab(t, true)
	c := forgetCtx{store: lab.ids[2], gone: lab.Stores[2] + ".gone"}
	c.lost = testutil.Str(lab.OK(t, "mkdir", "lost", "1", c.store).Doc, "id")
	lab.OK(t, "put", c.lost, "x.bin", lab.Infile(t, bytes.Repeat([]byte("lost"), 4096)), "k-x")
	lab.OK(t, "put", c.lost, "y.txt", lab.Infile(t, []byte("binned")))
	lab.OK(t, "delete", c.lost, "y.txt")
	c.gen = testutil.Int(lab.members(t, "lost"), "generation")
	c.rows = forgetRowCounts(t, lab, c.lost)
	if err := os.Rename(lab.Stores[2], c.gone); err != nil {
		lab.Cleanup()
		t.Fatalf("take the store away: %v", err)
	}
	c.roots = []string{lab.Stores[0], lab.Stores[1], c.gone}
	c.before = storeTrees(t, c.roots)
	return lab, c
}

// assertForgetState: the directory is either completely in the catalog or completely forgotten.
func assertForgetState(t *testing.T, lab *maintLab, c forgetCtx, forgotten bool, why string) {
	t.Helper()
	rows := forgetRowCounts(t, lab, c.lost)
	receipts := forgetReceipts(t, lab, c.lost)
	d := lab.members(t, "lost")
	if forgotten {
		for table, n := range rows {
			if n != 0 {
				t.Fatalf("%d row(s) of the forgotten directory left in %s: %s", n, table, why)
			}
		}
		if len(receipts) != 1 {
			t.Fatalf("expected exactly one forget receipt, got %v: %s", receipts, why)
		}
		if d != nil {
			t.Fatalf("the forgotten directory is still in status: %v (%s)", d, why)
		}
		return
	}
	if !reflect.DeepEqual(rows, c.rows) {
		t.Fatalf("catalog rows of the directory changed without a forget: %v want %v (%s)", rows, c.rows, why)
	}
	if len(receipts) != 0 {
		t.Fatalf("a forget receipt exists for a directory that is still in the catalog: %s", why)
	}
	if d == nil || testutil.Str(d, "id") != c.lost || testutil.Str(d, "state") != "ok" || testutil.Int(d, "generation") != c.gen {
		t.Fatalf("expected the directory untouched (ok, generation %d), got %v: %s", c.gen, d, why)
	}
}

func TestForget_NeverHalfForgetsADirectory(t *testing.T) {
	makeFixture := func() (*maintLab, []string, any) {
		lab, c := newForgetLab(t)
		return lab, []string{"dir-forget", c.lost}, c
	}

	// Control: the fault-free command forgets, a replay is not_found, the store can be removed
	{
		lab, args, ctx := makeFixture()
		defer lab.Cleanup()
		c := ctx.(forgetCtx)
		assertForgetState(t, lab, c, false, "control, before")
		if got := lab.Run("unregister", c.store).Error; got != "conflict" {
			t.Fatalf("control unregister before forget error=%q want conflict", got)
		}
		lab.OK(t, args...)
		assertForgetState(t, lab, c, true, "control, after")
		if got := lab.Run(args...).Error; got != "not_found" {
			t.Fatalf("control replay error=%q want not_found", got)
		}
		lab.OK(t, "unregister", c.store)
	}

	judge := func(lab *maintLab, ctx any, r *jlab.Res, why string) {
		c := ctx.(forgetCtx)
		if r.RC != 0 {
			if !containsString(dbErrors, r.Error) {
				t.Fatalf("expected error in %v, got %q: %s", dbErrors, r.Error, why)
			}
			// a failed forget forgot nothing, and left no receipt for a directory it kept
			assertForgetState(t, lab, c, false, why)
			if rr := lab.Run("dir-forget", c.lost); rr.RC != 0 {
				t.Fatalf("clean retry failed: %s (%s)", rr, why)
			}
		}
		assertForgetState(t, lab, c, true, why)
		if !equalStoreTrees(storeTrees(t, c.roots), c.before) {
			t.Fatalf("dir-forget changed store bytes: %s", why)
		}
		if got := lab.Run("dir-forget", c.lost).Error; got != "not_found" {
			t.Fatalf("replay after forget error=%q want not_found: %s", got, why)
		}
		if rr := lab.Run("unregister", c.store); rr.RC != 0 {
			t.Fatalf("unregister after forget failed: %s (%s)", rr, why)
		}
		assertFilesExact(t, lab)
		if !testutil.Bool(lab.OK(t, "check").Doc, "healthy") {
			t.Fatalf("check not healthy: %s", why)
		}
		if ig := lab.Integrity(t); ig != "ok" {
			t.Fatalf("sqlite integrity_check=%q: %s", ig, why)
		}
	}

	runSweep(t, makeFixture, judge, sweepOpts{faults: allFaults})
}

// A replay answers from the receipt. A receipt that cannot be read is a DB error: it is never
// taken as "not forgotten", which would turn the hints on the other stores into a conflict.
func TestForget_ReplayNeverGuesses(t *testing.T) {
	makeFixture := func() (*maintLab, []string, any) {
		lab, c := newForgetLab(t)
		lab.OK(t, "dir-forget", c.lost)
		return lab, []string{"dir-forget", c.lost}, c
	}

	// Control
	{
		lab, args, _ := makeFixture()
		defer lab.Cleanup()
		if got := lab.Run(args...).Error; got != "not_found" {
			t.Fatalf("control replay error=%q want not_found", got)
		}
	}

	allowed := append(append([]string(nil), dbErrors...), "not_found")
	judge := func(lab *maintLab, ctx any, r *jlab.Res, why string) {
		c := ctx.(forgetCtx)
		if r.RC == 0 {
			t.Fatalf("a replayed dir-forget succeeded: %s", why)
		}
		if !containsString(allowed, r.Error) {
			t.Fatalf("expected error in %v, got %q: %s", allowed, r.Error, why)
		}
		assertForgetState(t, lab, c, true, why)
		if got := lab.Run("dir-forget", c.lost).Error; got != "not_found" {
			t.Fatalf("fault-free replay error=%q want not_found: %s", got, why)
		}
	}

	// a replay only reads the catalog
	runSweep(t, makeFixture, judge, sweepOpts{trueVerdicts: []string{"not_found"}})
}

// check reads the receipts to tell the expected hint of a forgotten directory from a lost index
// row. If they cannot be read it fails; it never reports the hint, and never calls the catalog
// healthy on a partial read.
func TestForget_CheckNeverMisreadsTheReceipt(t *testing.T) {
	makeFixture := func() (*maintLab, []string, any) {
		lab, c := newForgetLab(t)
		lab.OK(t, "dir-forget", c.lost)
		lab.OK(t, "unregister", c.store)
		return lab, []string{"check"}, c
	}

	// Control: healthy, and the hints are there to be misread
	{
		lab, args, ctx := makeFixture()
		defer lab.Cleanup()
		c := ctx.(forgetCtx)
		doc := lab.OK(t, args...).Doc
		if !testutil.Bool(doc, "healthy") || len(testutil.Slice(doc, "unknown_dirs")) != 0 {
			t.Fatalf("control check after forget: %v", doc)
		}
		for _, s := range lab.Stores[:2] {
			if !pathExists(filepath.Join(s, "catalog", c.lost+".json")) {
				t.Fatalf("control: no hint of the forgotten directory on %s", s)
			}
		}
	}

	judge := func(lab *maintLab, ctx any, r *jlab.Res, why string) {
		if r.RC != 0 {
			if !containsString(dbErrors, r.Error) {
				t.Fatalf("expected error in %v, got %q: %s", dbErrors, r.Error, why)
			}
		} else if n := len(testutil.Slice(r.Doc, "unknown_dirs")); n != 0 {
			t.Fatalf("check reported %d unknown directories for the expected hint: %s", n, why)
		}
		doc := lab.OK(t, "check").Doc
		if !testutil.Bool(doc, "healthy") {
			t.Fatalf("fault-free check not healthy: %v (%s)", doc, why)
		}
	}

	runSweep(t, makeFixture, judge, sweepOpts{})
}

// A promotion carries the receipts: the directory the candidate knows only from a hint is left
// out of the installed catalog, whatever fails on the way.
func TestForget_PromoteKeepsItForgotten(t *testing.T) {
	type promoteCtx struct {
		forgetCtx
		cand    string
		liveSHA string
		receipt [][]any
	}

	makeFixture := func() (*maintLab, []string, any) {
		lab, c := newForgetLab(t)
		lab.OK(t, "dir-forget", c.lost)
		lab.OK(t, "unregister", c.store)
		cand := filepath.Join(lab.Root, "cand.db")
		rb := lab.OK(t, "rebuild", cand, lab.Stores[0], lab.Stores[1])
		hinted := false
		for _, raw := range testutil.Slice(rb.Doc, "dirs") {
			if m, ok := raw.(map[string]any); ok && testutil.Str(m, "id") == c.lost {
				hinted = testutil.Str(m, "state") == "unavailable"
			}
		}
		if !hinted {
			lab.Cleanup()
			t.Fatalf("expected the candidate to list the forgotten directory from its hint: %s", rb)
		}
		return lab, []string{"promote", cand}, promoteCtx{
			forgetCtx: c,
			cand:      cand,
			liveSHA:   fileSHA(t, lab.DB()),
			receipt:   forgetReceipts(t, lab, c.lost),
		}
	}

	judge := func(lab *maintLab, ctx any, r *jlab.Res, why string) {
		c := ctx.(promoteCtx)
		if pathExists(filepath.Join(lab.State, "okdisk.db.promote")) {
			t.Fatalf("leftover okdisk.db.promote: %s", why)
		}
		if r.RC != 0 {
			if !containsString(dbErrors, r.Error) {
				t.Fatalf("expected error in %v, got %q: %s", dbErrors, r.Error, why)
			}
			if fileSHA(t, lab.DB()) != c.liveSHA {
				t.Fatalf("a failed promote changed the live database: %s", why)
			}
			if rr := lab.Run("promote", c.cand); rr.RC != 0 {
				t.Fatalf("clean promote failed: %s (%s)", rr, why)
			}
		}
		assertForgetState(t, lab, c.forgetCtx, true, why)
		if got := forgetReceipts(t, lab, c.lost); !reflect.DeepEqual(got, c.receipt) {
			t.Fatalf("the receipt was not carried unchanged: %v want %v (%s)", got, c.receipt, why)
		}
		if got := lab.Run("dir-forget", c.lost).Error; got != "not_found" {
			t.Fatalf("replay after promote error=%q want not_found: %s", got, why)
		}
		assertFilesExact(t, lab)
		if !testutil.Bool(lab.OK(t, "check").Doc, "healthy") {
			t.Fatalf("check not healthy: %s", why)
		}
	}

	runSweep(t, makeFixture, judge, sweepOpts{faults: allFaults})
}

// The lost disk came back and was supplied to a rebuild: no fault makes promote install the
// candidate that holds the forgotten directory.
func TestForget_PromoteNeverResurrects(t *testing.T) {
	type promoteCtx struct {
		forgetCtx
		liveSHA string
	}

	makeFixture := func() (*maintLab, []string, any) {
		lab, c := newForgetLab(t)
		lab.OK(t, "dir-forget", c.lost)
		if err := os.Rename(c.gone, lab.Stores[2]); err != nil {
			lab.Cleanup()
			t.Fatalf("bring the store back: %v", err)
		}
		cand := filepath.Join(lab.Root, "cand.db")
		rb := lab.OK(t, append([]string{"rebuild", cand}, lab.Stores...)...)
		found := false
		for _, raw := range testutil.Slice(rb.Doc, "dirs") {
			if m, ok := raw.(map[string]any); ok && testutil.Str(m, "id") == c.lost {
				found = testutil.Str(m, "state") == "ok"
			}
		}
		if !found {
			lab.Cleanup()
			t.Fatalf("expected the candidate to hold the returned directory: %s", rb)
		}
		return lab, []string{"promote", cand}, promoteCtx{forgetCtx: c, liveSHA: fileSHA(t, lab.DB())}
	}

	// Control
	{
		lab, args, _ := makeFixture()
		defer lab.Cleanup()
		if got := lab.Run(args...).Error; got != "refused" {
			t.Fatalf("control promote of a candidate with the forgotten directory error=%q want refused", got)
		}
	}

	allowed := append(append([]string(nil), dbErrors...), "refused")
	judge := func(lab *maintLab, ctx any, r *jlab.Res, why string) {
		c := ctx.(promoteCtx)
		if r.RC == 0 {
			t.Fatalf("promote installed a candidate that holds a forgotten directory: %s", why)
		}
		if !containsString(allowed, r.Error) {
			t.Fatalf("expected error in %v, got %q: %s", allowed, r.Error, why)
		}
		if fileSHA(t, lab.DB()) != c.liveSHA {
			t.Fatalf("a refused promote changed the live database: %s", why)
		}
		assertForgetState(t, lab, c.forgetCtx, true, why)
		assertFilesExact(t, lab)
	}

	runSweep(t, makeFixture, judge, sweepOpts{faults: allFaults, trueVerdicts: []string{"refused"}})
}
