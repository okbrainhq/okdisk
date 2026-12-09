package jlab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"okdisk/tests/testutil"
)

// Res holds the parsed outcome of a CLI invocation on Lab.
type Res struct {
	Cmd      string
	RC       int
	Killed   bool
	Signal   syscall.Signal
	Raw      string
	Stderr   string
	Doc      map[string]any
	Error    string
	Warnings []string
}

func (r *Res) String() string {
	msg := testutil.Str(r.Doc, "message")
	if msg == "" {
		raw := r.Raw
		if len(raw) > 200 {
			raw = raw[:200]
		}
		msg = raw
	}
	return fmt.Sprintf("<%s rc=%d sig=%v err=%s %s>", r.Cmd, r.RC, r.Signal, r.Error, msg)
}

// TraceEvent is one line logged by durability_crash_shim.c: (call, basename(target)).
type TraceEvent struct {
	Call string
	Base string
}

// KillPoint describes a calibrated SIGKILL boundary inside a SQLite transaction.
type KillPoint struct {
	K       int
	When    string
	Decided bool
}

// Lab provides two stores and one R=2 directory ("docs") with acknowledged files
// a.txt, b.txt, and a tombstone gone.txt (generation 5).
type Lab struct {
	Root     string
	State    string
	Stores   []string
	CLI      string
	Dir      string
	Files    map[string][]byte // nil value = tombstone
	Gen      int
	Inflight string
	Decided  bool
	seq      atomic.Int64
}

func NewLab(t testing.TB) *Lab {
	t.Helper()
	cli := testutil.CLIPath()
	if !testutil.IsExecutable(cli) {
		t.Fatalf("okdiskctl not built at %s", cli)
	}
	root, err := testutil.RealTempDir("okdisk-jfix-")
	if err != nil {
		t.Fatalf("RealTempDir: %v", err)
	}
	l := &Lab{
		Root:   root,
		State:  filepath.Join(root, "state"),
		Stores: []string{filepath.Join(root, "s0"), filepath.Join(root, "s1")},
		CLI:    cli,
		Files:  make(map[string][]byte),
	}
	for _, s := range l.Stores {
		if err := os.Mkdir(s, 0o700); err != nil {
			l.Cleanup()
			t.Fatalf("mkdir %s: %v", s, err)
		}
	}
	for _, s := range l.Stores {
		l.OK(t, "register", s)
	}
	l.Dir = testutil.Str(l.OK(t, "mkdir", "docs", "2").Doc, "id")
	bravo := bytes.Repeat([]byte("bravo"), 999)
	for _, item := range []struct {
		p string
		d []byte
	}{
		{"a.txt", []byte("alpha\n")},
		{"b.txt", bravo},
		{"gone.txt", []byte("x")},
	} {
		l.OK(t, "put", l.Dir, item.p, l.Infile(t, item.d), "k-"+item.p)
		l.Files[item.p] = item.d
	}
	l.OK(t, "delete", l.Dir, "gone.txt")
	l.Files["gone.txt"] = nil
	l.Gen = 5
	return l
}

func (l *Lab) DB() string      { return filepath.Join(l.State, "okdisk.db") }
func (l *Lab) Journal() string { return l.DB() + "-journal" }

func (l *Lab) Infile(t testing.TB, data []byte) string {
	t.Helper()
	n := l.seq.Add(1)
	p := filepath.Join(l.Root, fmt.Sprintf("in-%d", n))
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatalf("write infile %s: %v", p, err)
	}
	return p
}

func (l *Lab) Outfile() string {
	n := l.seq.Add(1)
	return filepath.Join(l.Root, fmt.Sprintf("out-%d", n))
}

func (l *Lab) NextSeq() int64 {
	return l.seq.Add(1)
}

func (l *Lab) EnvMap(extra map[string]string) map[string]string {
	e := map[string]string{
		"PATH": "/usr/bin:/bin",
		"LANG": "C.UTF-8",
	}
	for _, k := range []string{"ASAN_OPTIONS", "UBSAN_OPTIONS"} {
		if v, ok := os.LookupEnv(k); ok {
			e[k] = v
		}
	}
	for k, v := range extra {
		e[k] = v
	}
	return e
}

func mapToEnviron(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

func (l *Lab) RunEnv(env map[string]string, args ...string) *Res {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	argv := append([]string{"--state", l.State}, args...)
	cmd := exec.CommandContext(ctx, l.CLI, argv...)
	if env == nil {
		env = l.EnvMap(nil)
	}
	cmd.Env = mapToEnviron(env)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()

	res := &Res{
		Cmd:    args[0],
		Raw:    stdout.String(),
		Stderr: stderr.String(),
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				res.Killed = true
				res.Signal = ws.Signal()
				res.RC = -int(ws.Signal())
			} else {
				res.RC = ee.ExitCode()
			}
		} else {
			res.RC = -1
			res.Stderr += "\n" + err.Error()
		}
	}
	var doc map[string]any
	if json.Unmarshal(stdout.Bytes(), &doc) == nil {
		res.Doc = doc
		res.Error = testutil.Str(doc, "error")
		for _, w := range testutil.Slice(doc, "warnings") {
			if wm, ok := w.(map[string]any); ok {
				res.Warnings = append(res.Warnings, testutil.Str(wm, "code"))
			}
		}
	}
	return res
}

func (l *Lab) Run(args ...string) *Res {
	return l.RunEnv(nil, args...)
}

func (l *Lab) OK(t testing.TB, args ...string) *Res {
	t.Helper()
	r := l.Run(args...)
	if r.RC != 0 {
		t.Fatalf("Lab.OK(%v) failed: %s (stderr=%q)", args, r, r.Stderr)
	}
	return r
}

func (l *Lab) StartCmd(env map[string]string, args ...string) *exec.Cmd {
	argv := append([]string{"--state", l.State}, args...)
	cmd := exec.Command(l.CLI, argv...)
	if env == nil {
		env = l.EnvMap(nil)
	}
	cmd.Env = mapToEnviron(env)
	return cmd
}

func (l *Lab) Trace(t testing.TB, args []string) []TraceEvent {
	t.Helper()
	shim, err := testutil.BuildCrashShim()
	if err != nil {
		t.Fatalf("BuildCrashShim: %v", err)
	}
	logPath := filepath.Join(l.Root, fmt.Sprintf("trace-%d", l.seq.Add(1)))
	r := l.RunEnv(l.EnvMap(map[string]string{
		"LD_PRELOAD": shim,
		"OKDCS_LOG":  logPath,
	}), args...)
	if r.RC != 0 {
		t.Fatalf("Lab.Trace(%v) failed: %s", args, r)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read trace log %s: %v", logPath, err)
	}
	var events []TraceEvent
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 {
			events = append(events, TraceEvent{Call: fields[1], Base: filepath.Base(fields[2])})
		}
	}
	return events
}

func (l *Lab) Crash(t testing.TB, args []string, k int, when string) *Res {
	t.Helper()
	shim, err := testutil.BuildCrashShim()
	if err != nil {
		t.Fatalf("BuildCrashShim: %v", err)
	}
	r := l.RunEnv(l.EnvMap(map[string]string{
		"LD_PRELOAD": shim,
		"OKDCS_AT":   fmt.Sprintf("%d", k),
		"OKDCS_WHEN": when,
	}), args...)
	if !r.Killed || r.Signal != syscall.SIGKILL {
		t.Fatalf("not killed by SIGKILL at %d/%s: %s (stderr=%q)", k, when, r, r.Stderr)
	}
	return r
}

func (l *Lab) Snapshot(paths ...string) map[string]string {
	out := make(map[string]string, len(paths))
	for _, p := range paths {
		if dg, err := testutil.FileSHA256(p); err == nil {
			out[p] = dg
		} else {
			out[p] = ""
		}
	}
	return out
}

func (l *Lab) Integrity(t testing.TB) string {
	t.Helper()
	got, err := testutil.DBIntegrityCheckRO(l.DB())
	if err != nil {
		t.Fatalf("DBIntegrityCheckRO: %v", err)
	}
	return got
}

func (l *Lab) Cleanup() {
	if l.Root == "" {
		return
	}
	testutil.ChmodTree(l.Root)
	_ = os.RemoveAll(l.Root)
}

var (
	putPointsOnce sync.Once
	putPointsVal  map[string]KillPoint
	putPointsErr  error
)

// PutPoints calibrates kill points inside the two SQLite transactions of `put DIR c.txt ...`.
func PutPoints(t testing.TB) map[string]KillPoint {
	t.Helper()
	putPointsOnce.Do(func() {
		twin := NewLab(t)
		defer twin.Cleanup()
		labels := twin.Trace(t, []string{"put", twin.Dir, "c.txt", twin.Infile(t, []byte("charlie\n")), "k-c"})
		var j, dbw, unl []int
		for i, ev := range labels {
			k := i + 1
			if ev.Call == "fdatasync" && ev.Base == "okdisk.db-journal" {
				j = append(j, k)
			}
			if ev.Call == "pwrite" && ev.Base == "okdisk.db" {
				dbw = append(dbw, k)
			}
			if ev.Call == "unlink" && ev.Base == "okdisk.db-journal" {
				unl = append(unl, k)
			}
		}
		if len(unl) != 2 || len(j) < 2 {
			putPointsErr = fmt.Errorf("unexpected trace for put calibration: unl=%v j=%v labels=%v", unl, j, labels)
			return
		}
		firstDBWrite, finDBWrite, finJournalSync := -1, -1, -1
		for _, k := range dbw {
			if k < unl[0] && firstDBWrite < 0 {
				firstDBWrite = k
			}
			if k > unl[0] && finDBWrite < 0 {
				finDBWrite = k
			}
		}
		for _, k := range j {
			if k > unl[0] && finJournalSync < 0 {
				finJournalSync = k
			}
		}
		if firstDBWrite < 0 || finDBWrite < 0 || finJournalSync < 0 {
			putPointsErr = fmt.Errorf("incomplete put calibration: first=%d fin=%d j=%v unl=%v", firstDBWrite, finDBWrite, j, unl)
			return
		}
		putPointsVal = map[string]KillPoint{
			"decision_journal_sync":  {K: j[0], When: "after", Decided: false},
			"decision_db_write":      {K: firstDBWrite, When: "after", Decided: false},
			"decision_before_unlink": {K: unl[0], When: "before", Decided: false},
			"finalize_journal_sync":  {K: finJournalSync, When: "after", Decided: true},
			"finalize_db_write":      {K: finDBWrite, When: "after", Decided: true},
			"finalize_before_unlink": {K: unl[1], When: "before", Decided: true},
		}
	})
	if putPointsErr != nil {
		t.Fatalf("%v", putPointsErr)
	}
	return putPointsVal
}

// CrashedLab creates a Lab, kills `put c.txt` at the calibrated point, and asserts a hot journal exists.
func CrashedLab(t testing.TB, point string) *Lab {
	t.Helper()
	pts := PutPoints(t)
	pt, ok := pts[point]
	if !ok {
		t.Fatalf("unknown kill point %q", point)
	}
	lab := NewLab(t)
	t.Cleanup(lab.Cleanup)
	lab.Inflight = lab.Infile(t, []byte("charlie\n"))
	lab.Crash(t, []string{"put", lab.Dir, "c.txt", lab.Inflight, "k-c"}, pt.K, pt.When)
	if _, err := os.Stat(lab.Journal()); err != nil {
		t.Fatalf("no hot journal after kill at %s: %v", point, err)
	}
	lab.Decided = pt.Decided
	return lab
}

// AssertAcknowledged verifies every file in lab.Files matches get output (or not_found for tombstones).
func AssertAcknowledged(t testing.TB, lab *Lab) {
	t.Helper()
	for p, data := range lab.Files {
		out := lab.Outfile()
		r := lab.Run("get", lab.Dir, p, out)
		if data == nil {
			if r.Error != "not_found" {
				t.Fatalf("expected not_found for %s, got %s", p, r)
			}
		} else {
			if r.RC != 0 {
				t.Fatalf("get %s failed: %s", p, r)
			}
			got, err := os.ReadFile(out)
			if err != nil {
				t.Fatalf("read %s: %v", out, err)
			}
			if !bytes.Equal(got, data) {
				t.Fatalf("get %s returned wrong bytes", p)
			}
		}
	}
}

// FinishAndVerify rolls forward what was decided (repair only if in_doubt), retries, and verifies.
func FinishAndVerify(t testing.TB, lab *Lab) {
	t.Helper()
	st := lab.OK(t, "status").Doc
	var dir map[string]any
	for _, x := range testutil.Slice(st, "dirs") {
		if m, ok := x.(map[string]any); ok && testutil.Str(m, "id") == lab.Dir {
			dir = m
			break
		}
	}
	if dir == nil {
		t.Fatalf("dir %s missing in status: %v", lab.Dir, st)
	}
	if lab.Decided {
		if testutil.Str(dir, "state") != "in_doubt" {
			t.Fatalf("expected in_doubt, got %v", dir)
		}
		rep := lab.OK(t, "repair", lab.Dir)
		if !testutil.Bool(rep.Doc, "resolved_in_doubt") {
			t.Fatalf("expected resolved_in_doubt=true: %s", rep)
		}
	} else {
		if testutil.Str(dir, "state") != "ok" || testutil.Int(dir, "generation") != lab.Gen {
			t.Fatalf("expected (ok, %d), got (%s, %d): %v", lab.Gen, testutil.Str(dir, "state"), testutil.Int(dir, "generation"), dir)
		}
	}
	r := lab.OK(t, "put", lab.Dir, "c.txt", lab.Inflight, "k-c")
	if testutil.Int(r.Doc, "generation") != lab.Gen+1 {
		t.Fatalf("expected gen %d, got %s", lab.Gen+1, r)
	}
	if testutil.Bool(r.Doc, "replayed") != lab.Decided {
		t.Fatalf("expected replayed=%v, got %s", lab.Decided, r)
	}
	lab.Files["c.txt"] = []byte("charlie\n")
	AssertAcknowledged(t, lab)
	chk := lab.OK(t, "check")
	if !testutil.Bool(chk.Doc, "healthy") {
		t.Fatalf("check not healthy: %s", chk)
	}
	if ig := lab.Integrity(t); ig != "ok" {
		t.Fatalf("sqlite integrity_check=%q", ig)
	}
}
