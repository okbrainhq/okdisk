// Deterministic process-crash and restart/recovery tests for the real C core and the daemon.
//
// Knobs (environment):
//   OKDISK_CLI            okdiskctl under test (default build/okdiskctl)
//   OKDISK_DAEMON         okdiskd under test (default build/okdiskd)
//   OKDCS_STRIDE=n        sweep every n-th syscall boundary instead of all (default 1 = exhaustive)
//   OKDCS_SEED=n          seed of the acknowledged-history test (default 20261206)
//   OKDCS_HISTORY_STEPS=n steps of the acknowledged-history test (default 40)
//   OKDCS_REPORT=path     write a JSON report (every exercised point, its label and outcome)
//   OKDCS_KEEP=1          keep disposable lab directories after runs (for debugging)
//   OKDCS_SCENARIO=substr only run scenarios whose name contains substr (case-insensitive)
//
// Only disposable directories below the system temp dir are used. No root, no mounts.
package crashmatrix

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"okdisk/tests/testutil"
)

const (
	crashExit     = testutil.CrashExit
	journalCommit = "unlink <STATE>/okdisk.db-journal"
)

var (
	reCommitName = regexp.MustCompile(`^(\d{20})\.json$`)
	reDBTemp     = regexp.MustCompile(`okdisk-\d+-[0-9a-f]+\.db`)
	reHex64      = regexp.MustCompile(`[0-9a-f]{64}`)
	reHex32      = regexp.MustCompile(`[0-9a-f]{32}`)

	reportMu sync.Mutex
	report   map[string]any
)

func cfgStride() int {
	if s := os.Getenv("OKDCS_STRIDE"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n >= 1 {
			return n
		}
	}
	return 1
}

func cfgSeed() int64 {
	if s := os.Getenv("OKDCS_SEED"); s != "" {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n
		}
	}
	return 20261206
}

func cfgHistorySteps() int {
	if s := os.Getenv("OKDCS_HISTORY_STEPS"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n >= 0 {
			return n
		}
	}
	return 40
}

func cfgKeep() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("OKDCS_KEEP")))
	return v == "1" || v == "true" || v == "yes"
}

func cfgScenarioFilter() string {
	return strings.TrimSpace(os.Getenv("OKDCS_SCENARIO"))
}

func checkScenarioFilter(t *testing.T, name string) {
	t.Helper()
	if f := cfgScenarioFilter(); f != "" {
		if !strings.Contains(strings.ToLower(name), strings.ToLower(f)) {
			t.Skipf("filtered out by OKDCS_SCENARIO=%q", f)
		}
	}
}

func TestMain(m *testing.M) {
	report = map[string]any{
		"cli":           testutil.CLIPath(),
		"stride":        cfgStride(),
		"seed":          cfgSeed(),
		"history_steps": cfgHistorySteps(),
		"tests":         map[string]any{},
	}
	code := m.Run()
	if rp := os.Getenv("OKDCS_REPORT"); rp != "" {
		reportMu.Lock()
		data, err := json.MarshalIndent(report, "", " ")
		reportMu.Unlock()
		if err == nil {
			_ = os.WriteFile(rp, data, 0o644)
		}
	}
	os.Exit(code)
}

func recordReport(name string, data map[string]any) {
	reportMu.Lock()
	defer reportMu.Unlock()
	tests := report["tests"].(map[string]any)
	tests[name] = data
}

func requireCLI(t *testing.T) {
	t.Helper()
	if !testutil.IsExecutable(testutil.CLIPath()) {
		t.Fatalf("okdiskctl not found at %s (make -f linux/core.mk core)", testutil.CLIPath())
	}
}

func requirePrereqs(t *testing.T) {
	t.Helper()
	requireCLI(t)
	if _, err := testutil.BuildCrashShim(); err != nil {
		t.Fatalf("BuildCrashShim: %v", err)
	}
}

func requireDaemon(t *testing.T) {
	t.Helper()
	if !testutil.IsExecutable(testutil.DaemonPath()) {
		t.Skipf("okdiskd not found at %s (make build-server)", testutil.DaemonPath())
	}
}

func boolPtr(b bool) *bool { return &b }
func strPtr(s string) *string { return &s }

func optBytesEqual(a, b []byte) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	return bytes.Equal(a, b)
}

func pathExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// ----------------------------------------------------------------------------------------------
// crashLab: one disposable catalog + stores, fresh okdiskctl process per command
// ----------------------------------------------------------------------------------------------

type cliRes struct {
	RC     int
	Killed bool
	Signal syscall.Signal
	Doc    map[string]any
	Out    string
	Err    string
}

func (r *cliRes) Error() string {
	if r.RC == 0 || r.Doc == nil {
		return ""
	}
	return testutil.Str(r.Doc, "error")
}

func (r *cliRes) String() string {
	docStr := "nil"
	if r.Doc != nil {
		b, _ := json.Marshal(r.Doc)
		if len(b) > 600 {
			b = b[:600]
		}
		docStr = string(b)
	}
	errTail := r.Err
	if len(errTail) > 300 {
		errTail = errTail[len(errTail)-300:]
	}
	return fmt.Sprintf("Res(rc=%d, sig=%v, doc=%s, err=%q)", r.RC, r.Signal, docStr, errTail)
}

type runOpts struct {
	state   *string
	env     map[string]string
	timeout time.Duration
}

type crashLab struct {
	root  string
	state string
	paths []string
	ids   map[string]string // store id -> path
	alias map[string]string // path -> stable alias for trace normalization
	seq   int
}

func newCrashLab(nstores int) (*crashLab, error) {
	root, err := testutil.RealTempDir("okdisk-crash-")
	if err != nil {
		return nil, err
	}
	lab := &crashLab{
		root:  root,
		state: filepath.Join(root, "state"),
		paths: make([]string, 0, nstores),
		ids:   make(map[string]string),
		alias: make(map[string]string),
	}
	for i := 0; i < nstores; i++ {
		p := filepath.Join(root, fmt.Sprintf("s%d", i))
		if err := os.Mkdir(p, 0o700); err != nil {
			lab.cleanup()
			return nil, err
		}
		lab.paths = append(lab.paths, p)
	}
	for _, sub := range []string{"in", "out", "logs"} {
		if err := os.Mkdir(filepath.Join(root, sub), 0o700); err != nil {
			lab.cleanup()
			return nil, err
		}
	}
	return lab, nil
}

func mustNewCrashLab(nstores int) *crashLab {
	lab, err := newCrashLab(nstores)
	if err != nil {
		panic(err)
	}
	return lab
}

func (l *crashLab) cleanup() {
	if l == nil || l.root == "" {
		return
	}
	if cfgKeep() {
		return
	}
	testutil.ChmodTree(l.root)
	_ = os.RemoveAll(l.root)
}

func (l *crashLab) nseq() int {
	l.seq++
	return l.seq
}

func (l *crashLab) baseEnv() map[string]string {
	e := make(map[string]string)
	for _, kv := range os.Environ() {
		idx := strings.IndexByte(kv, '=')
		if idx < 0 {
			continue
		}
		k, v := kv[:idx], kv[idx+1:]
		if strings.HasPrefix(k, "OKDISK_") || strings.HasPrefix(k, "OKDCS_") || k == "LD_PRELOAD" {
			continue
		}
		e[k] = v
	}
	e["OKDISK_LOCK_TIMEOUT_MS"] = "5000"
	return e
}

func envMapToSlice(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

func (l *crashLab) runOpts(opts runOpts, args ...string) *cliRes {
	timeout := opts.timeout
	if timeout == 0 {
		timeout = 120 * time.Second
	}
	env := l.baseEnv()
	for k, v := range opts.env {
		env[k] = v
	}
	var argv []string
	st := l.state
	if opts.state != nil {
		st = *opts.state
	}
	if st != "" {
		argv = append(argv, "--state", st)
	}
	argv = append(argv, args...)

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, testutil.CLIPath(), argv...)
	cmd.Env = envMapToSlice(env)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()

	res := &cliRes{
		Out: stdout.String(),
		Err: stderr.String(),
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
			res.Err += "\n" + err.Error()
		}
	}
	var lines []string
	for _, line := range strings.Split(res.Out, "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 1 {
		var doc map[string]any
		if json.Unmarshal([]byte(lines[0]), &doc) == nil {
			res.Doc = doc
		}
	}
	return res
}

func (l *crashLab) run(args ...string) *cliRes {
	return l.runOpts(runOpts{}, args...)
}

func (l *crashLab) ok(args ...string) map[string]any {
	r := l.run(args...)
	if r.RC != 0 || r.Doc == nil || !testutil.Bool(r.Doc, "ok") {
		panic(fmt.Sprintf("expected success: %v -> %s", args, r))
	}
	return r.Doc
}

func (l *crashLab) infile(data []byte) string {
	p := filepath.Join(l.root, "in", fmt.Sprintf("f%d", l.nseq()))
	if err := os.WriteFile(p, data, 0o600); err != nil {
		panic(err)
	}
	return p
}

func (l *crashLab) register(idx int, alias string) string {
	doc := l.ok("register", l.paths[idx])
	sid := testutil.Str(doc, "id")
	l.ids[sid] = l.paths[idx]
	if alias != "" {
		l.alias[l.paths[idx]] = alias
	}
	return sid
}

func (l *crashLab) get(did, path string, state *string, env map[string]string) (*cliRes, []byte) {
	out := filepath.Join(l.root, "out", fmt.Sprintf("o%d", l.nseq()))
	r := l.runOpts(runOpts{state: state, env: env}, "get", did, path, out)
	var data []byte
	if r.RC == 0 && pathExists(out) {
		b, err := os.ReadFile(out)
		if err == nil {
			if b == nil {
				b = []byte{}
			}
			data = b
		}
		_ = os.Remove(out)
	}
	return r, data
}

func (l *crashLab) statusDir(did string, state *string) (*cliRes, map[string]any) {
	r := l.runOpts(runOpts{state: state}, "status")
	if r.RC != 0 || r.Doc == nil {
		return r, nil
	}
	for _, x := range testutil.Slice(r.Doc, "dirs") {
		if m, ok := x.(map[string]any); ok && testutil.Str(m, "id") == did {
			return r, m
		}
	}
	return r, nil
}

func (l *crashLab) storesSnapshot() map[string]map[string]testutil.TreeEntry {
	out := make(map[string]map[string]testutil.TreeEntry)
	for _, p := range l.paths {
		if isDir(p) {
			snap, err := testutil.TreeSnapshot(p)
			if err != nil {
				panic(err)
			}
			out[p] = snap
		}
	}
	return out
}

func equalStoreSnapshots(a, b map[string]map[string]testutil.TreeEntry) bool {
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

func (l *crashLab) shimEnv(logPath string, k int, when string, extra map[string]string) map[string]string {
	shim, err := testutil.BuildCrashShim()
	if err != nil {
		panic(err)
	}
	e := map[string]string{
		"LD_PRELOAD": shim,
		"OKDCS_LOG":  logPath,
	}
	if k > 0 {
		e["OKDCS_AT"] = strconv.Itoa(k)
		e["OKDCS_WHEN"] = when
	}
	for ek, ev := range extra {
		e[ek] = ev
	}
	return e
}

func (l *crashLab) readTrace(logPath string) []string {
	raw, err := os.ReadFile(logPath)
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		idx := strings.IndexByte(line, ' ')
		if idx < 0 {
			continue
		}
		out = append(out, l.normalize(line[idx+1:]))
	}
	return out
}

func (l *crashLab) trace(args []string, state *string) (*cliRes, []string) {
	logPath := filepath.Join(l.root, "logs", fmt.Sprintf("trace%d", l.nseq()))
	r := l.runOpts(runOpts{state: state, env: l.shimEnv(logPath, 0, "", nil)}, args...)
	return r, l.readTrace(logPath)
}

func (l *crashLab) crash(args []string, k int, when string, state *string) (*cliRes, []string) {
	logPath := filepath.Join(l.root, "logs", fmt.Sprintf("crash%d", l.nseq()))
	r := l.runOpts(runOpts{state: state, env: l.shimEnv(logPath, k, when, nil)}, args...)
	return r, l.readTrace(logPath)
}

func (l *crashLab) normalize(s string) string {
	paths := make([]string, 0, len(l.alias))
	for p := range l.alias {
		paths = append(paths, p)
	}
	sort.Slice(paths, func(i, j int) bool { return len(paths[i]) > len(paths[j]) })
	for _, p := range paths {
		s = strings.ReplaceAll(s, p, "<"+l.alias[p]+">")
	}
	s = strings.ReplaceAll(s, l.root, "<ROOT>")
	s = reDBTemp.ReplaceAllString(s, "okdisk-<time>-<rand>.db")
	s = reHex64.ReplaceAllString(s, "<sha>")
	s = reHex32.ReplaceAllString(s, "<id>")
	return s
}

// ----------------------------------------------------------------------------------------------
// independent oracle: reads store files directly, never through okdiskctl
// ----------------------------------------------------------------------------------------------

type chainRec struct {
	doc  map[string]any
	raw  []byte
	hash string
}

func readChain(storePath, did string) ([]chainRec, []string) {
	cdir := filepath.Join(storePath, "dirs", did, "commits")
	var recs []chainRec
	var problems []string
	if !isDir(cdir) {
		return recs, problems
	}
	entries, err := os.ReadDir(cdir)
	if err != nil {
		problems = append(problems, fmt.Sprintf("readdir commits: %v", err))
		return recs, problems
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)

	var gens []int
	for _, n := range names {
		m := reCommitName.FindStringSubmatch(n)
		if m == nil {
			problems = append(problems, "stray entry in commits/: "+n)
			continue
		}
		g, _ := strconv.Atoi(m[1])
		gens = append(gens, g)
	}
	contiguous := true
	for i, g := range gens {
		if g != i+1 {
			contiguous = false
			break
		}
	}
	if !contiguous {
		show := gens
		if len(show) > 20 {
			show = show[:20]
		}
		problems = append(problems, fmt.Sprintf("non-contiguous generations %v", show))
	}

	sort.Ints(gens)
	var prev *chainRec
	for _, g := range gens {
		raw, err := os.ReadFile(filepath.Join(cdir, fmt.Sprintf("%020d.json", g)))
		if err != nil {
			problems = append(problems, fmt.Sprintf("generation %d read error: %v", g, err))
			break
		}
		if !bytes.HasSuffix(raw, []byte("\n")) || bytes.Count(raw, []byte("\n")) != 1 {
			snip := raw
			if len(snip) > 80 {
				snip = snip[:80]
			}
			problems = append(problems, fmt.Sprintf("generation %d unparsable (not a single line): %q", g, snip))
			break
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			snip := raw
			if len(snip) > 80 {
				snip = snip[:80]
			}
			problems = append(problems, fmt.Sprintf("generation %d unparsable (%v): %q", g, err, snip))
			break
		}
		rec := chainRec{
			doc:  doc,
			raw:  raw,
			hash: testutil.SHA256Hex(raw),
		}
		if testutil.Int(doc, "generation") != g || testutil.Str(doc, "dir_id") != did {
			problems = append(problems, fmt.Sprintf("generation %d: record names generation %v dir %v", g, doc["generation"], doc["dir_id"]))
		}
		wantParent := ""
		if prev != nil {
			wantParent = prev.hash
		}
		if testutil.Str(doc, "parent") != wantParent {
			problems = append(problems, fmt.Sprintf("generation %d: parent hash does not link", g))
		}
		if len(testutil.StringSlice(doc, "stores")) != testutil.Int(doc, "replicas") {
			problems = append(problems, fmt.Sprintf("generation %d: len(stores) != replicas", g))
		}
		recs = append(recs, rec)
		prev = &recs[len(recs)-1]
	}
	return recs, problems
}

// rop maps v2 "trash" to "delete" for the live file-set view.
func rop(r chainRec) string {
	op := testutil.Str(r.doc, "op")
	if op == "trash" {
		return "delete"
	}
	return op
}

type foldedFile struct {
	object  string
	size    int
	gen     int
	deleted bool
}

type foldedChain struct {
	files  map[string]foldedFile
	stores []string
	epoch  int
	keys   map[string][]int
}

func fold(chain []chainRec) foldedChain {
	files := make(map[string]foldedFile)
	keys := make(map[string][]int)
	var stores []string
	epoch := 0
	for _, r := range chain {
		stores = testutil.StringSlice(r.doc, "stores")
		epoch = testutil.Int(r.doc, "epoch")
		op := testutil.Str(r.doc, "op")
		gen := testutil.Int(r.doc, "generation")
		path := testutil.Str(r.doc, "path")
		switch {
		case op == "put":
			files[path] = foldedFile{
				object:  testutil.Str(r.doc, "object"),
				size:    testutil.Int(r.doc, "size"),
				gen:     gen,
				deleted: false,
			}
		case rop(r) == "delete":
			files[path] = foldedFile{object: "", size: 0, gen: gen, deleted: true}
		case op == "folder_rename" || op == "trash_folder" || op == "trash_subtree":
			pre := path + "/"
			type movedItem struct {
				p string
				e foldedFile
			}
			var moved []movedItem
			for p, e := range files {
				if strings.HasPrefix(p, pre) && !e.deleted {
					moved = append(moved, movedItem{p, e})
				}
			}
			for _, it := range moved {
				files[it.p] = foldedFile{object: "", size: 0, gen: gen, deleted: true}
			}
			if op == "folder_rename" {
				newPath := testutil.Str(r.doc, "new_path")
				for _, it := range moved {
					dst := newPath + it.p[len(path):]
					files[dst] = foldedFile{object: it.e.object, size: it.e.size, gen: gen, deleted: false}
				}
			}
		}
		if ik := testutil.Str(r.doc, "idempotency_key"); ik != "" {
			keys[ik] = append(keys[ik], gen)
		}
	}
	return foldedChain{files: files, stores: stores, epoch: epoch, keys: keys}
}

func objectVerified(storePath, digest string, size int) bool {
	if len(digest) < 2 {
		return false
	}
	p := filepath.Join(storePath, "objects", digest[:2], digest)
	data, err := os.ReadFile(p)
	if err != nil {
		return false
	}
	return len(data) == size && testutil.SHA256Hex(data) == digest
}

// ----------------------------------------------------------------------------------------------
// acknowledged model + violation collector
// ----------------------------------------------------------------------------------------------

type historyEntry struct {
	gen  int
	op   string
	path string
	sha  string // "" if deleted/tree op
}

type treeOp struct {
	kind string // "folder_rename" | "trash_subtree"
	path string
	newP string
}

type mutOp struct {
	kind string // "put" | "delete"
	path string
	data []byte // nil for delete
	key  string
}

type dirModel struct {
	id      string
	name    string
	stores  []string
	epoch   int
	gen     int
	files   map[string][]byte // nil = tombstone; non-nil (incl. len 0) = live bytes
	history []historyEntry
}

func newDirModel(did, name string, stores []string) *dirModel {
	return &dirModel{
		id:     did,
		name:   name,
		stores: slices.Clone(stores),
		epoch:  1,
		gen:    1,
		files:  make(map[string][]byte),
	}
}

func (m *dirModel) ack(gen int, op, path string, data []byte) {
	m.gen = gen
	m.files[path] = data
	h := ""
	if data != nil {
		h = testutil.SHA256Hex(data)
	}
	m.history = append(m.history, historyEntry{gen: gen, op: op, path: path, sha: h})
}

func (m *dirModel) treeImage(op treeOp) map[string][]byte {
	pre := op.path + "/"
	out := make(map[string][]byte)
	for p, v := range m.files {
		if v == nil {
			continue
		}
		if strings.HasPrefix(p, pre) {
			if op.kind == "folder_rename" {
				out[op.newP+p[len(op.path):]] = v
			}
		} else {
			out[p] = v
		}
	}
	return out
}

func (m *dirModel) ackTree(gen int, op treeOp) {
	after := m.treeImage(op)
	for p := range m.files {
		if _, ok := after[p]; !ok {
			m.files[p] = nil
		}
	}
	for p, v := range after {
		m.files[p] = v
	}
	m.gen = gen
	m.history = append(m.history, historyEntry{gen: gen, op: op.kind, path: op.path})
}

type violation struct {
	Point  string `json:"point"`
	Code   string `json:"code"`
	Detail string `json:"detail"`
}

type checker struct {
	point string
	v     []violation
	notes []string
}

func newChecker(point string) *checker {
	return &checker{point: point}
}

func (c *checker) expect(cond bool, code string, detail any) bool {
	if !cond {
		s := fmt.Sprint(detail)
		if len(s) > 900 {
			s = s[:900]
		}
		c.v = append(c.v, violation{Point: c.point, Code: code, Detail: s})
	}
	return cond
}

func (c *checker) codes() []string {
	set := make(map[string]struct{})
	for _, x := range c.v {
		set[x.Code] = struct{}{}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func summarize(vs []violation, limit int) string {
	by := make(map[string][]violation)
	for _, v := range vs {
		by[v.Code] = append(by[v.Code], v)
	}
	codes := make([]string, 0, len(by))
	for k := range by {
		codes = append(codes, k)
	}
	sort.Slice(codes, func(i, j int) bool {
		if len(by[codes[i]]) != len(by[codes[j]]) {
			return len(by[codes[i]]) > len(by[codes[j]])
		}
		return codes[i] < codes[j]
	})
	lines := []string{fmt.Sprintf("%d violation(s) in %d class(es):", len(vs), len(by))}
	for _, code := range codes {
		list := by[code]
		ptSet := make(map[string]struct{})
		for _, v := range list {
			ptSet[v.Point] = struct{}{}
		}
		pts := make([]string, 0, len(ptSet))
		for p := range ptSet {
			pts = append(pts, p)
		}
		sort.Strings(pts)
		shown := pts
		suffix := ""
		if len(shown) > 12 {
			shown = shown[:12]
			suffix = " ..."
		}
		lines = append(lines, fmt.Sprintf("  [%s] x%d at %d point(s): %s%s", code, len(list), len(pts), strings.Join(shown, ", "), suffix))
		d := list[0].Detail
		if code == "exception" {
			if len(d) > 500 {
				d = d[len(d)-500:]
			}
		} else if len(d) > 400 {
			d = d[:400]
		}
		lines = append(lines, "      e.g. "+d)
	}
	if len(lines) > limit {
		lines = lines[:limit]
	}
	return strings.Join(lines, "\n")
}

// ----------------------------------------------------------------------------------------------
// shared checks
// ----------------------------------------------------------------------------------------------

func checkRead(lab *crashLab, ck *checker, did, path string, expected []byte, code string, state *string) bool {
	r, data := lab.get(did, path, state, nil)
	if expected == nil {
		snip := data
		if len(snip) > 40 {
			snip = snip[:40]
		}
		return ck.expect(r.RC == 3 && r.Error() == "not_found", code,
			fmt.Sprintf("%s: expected not_found, got %s data=%q", path, r, snip))
	}
	gotLen := "nil"
	if data != nil {
		gotLen = strconv.Itoa(len(data))
	}
	return ck.expect(r.RC == 0 && bytes.Equal(data, expected) && testutil.Str(r.Doc, "sha256") == testutil.SHA256Hex(expected),
		code, fmt.Sprintf("%s: expected %d bytes sha %s, got %s len=%s", path, len(expected), testutil.SHA256Hex(expected)[:12], r, gotLen))
}

func verifyAll(lab *crashLab, ck *checker, models []*dirModel, state *string, checkHealth bool, tag string) {
	st := lab.runOpts(runOpts{state: state}, "status")
	if !ck.expect(st.RC == 0 && st.Doc != nil, tag+":status_failed", st) {
		return
	}
	dirs := make(map[string]map[string]any)
	for _, x := range testutil.Slice(st.Doc, "dirs") {
		if m, ok := x.(map[string]any); ok {
			dirs[testutil.Str(m, "id")] = m
		}
	}
	for _, m := range models {
		d, ok := dirs[m.id]
		if !ck.expect(ok, tag+":dir_missing", m.name) {
			continue
		}
		dStores := testutil.StringSlice(d, "stores")
		dGen := testutil.Int(d, "generation")
		dEpoch := testutil.Int(d, "epoch")
		ck.expect(testutil.Str(d, "state") == "ok" && testutil.Bool(d, "writable"), tag+":dir_not_ok", d)
		ck.expect(slices.Equal(dStores, m.stores), tag+":assignment_mismatch", fmt.Sprintf("status %v model %v", dStores, m.stores))
		ck.expect(dGen == m.gen && dEpoch == m.epoch, tag+":generation_mismatch",
			fmt.Sprintf("status gen %d epoch %d, model gen %d epoch %d", dGen, dEpoch, m.gen, m.epoch))

		chains := make(map[string][]chainRec)
		var ref []chainRec
		hasRef := false
		for _, sid := range dStores {
			p, ok := lab.ids[sid]
			if !ck.expect(ok && isDir(p), tag+":assigned_store_missing", sid) {
				continue
			}
			recs, probs := readChain(p, m.id)
			ck.expect(len(probs) == 0, tag+":store_chain_invalid", fmt.Sprintf("%s: %v", sid, probs))
			chains[sid] = recs
			if !hasRef {
				ref = recs
				hasRef = true
			}
		}
		if !hasRef {
			continue
		}
		for sid, recs := range chains {
			same := len(recs) == len(ref)
			if same {
				for i := range recs {
					if !bytes.Equal(recs[i].raw, ref[i].raw) {
						same = false
						break
					}
				}
			}
			ck.expect(same, tag+":replicas_differ", fmt.Sprintf("%s has %d records, other %d", sid, len(recs), len(ref)))
		}
		ck.expect(len(ref) == dGen, tag+":store_head_mismatch", fmt.Sprintf("stores hold %d generations, index %d", len(ref), dGen))
		f := fold(ref)
		ck.expect(slices.Equal(f.stores, dStores) && f.epoch == dEpoch, tag+":chain_assignment_mismatch",
			fmt.Sprintf("chain %v/%d status %v/%d", f.stores, f.epoch, dStores, dEpoch))

		live := make(map[string]foldedFile)
		for p, e := range f.files {
			if !e.deleted {
				live[p] = e
			}
		}
		want := make(map[string][]byte)
		for p, v := range m.files {
			if v != nil {
				want[p] = v
			}
		}
		sameKeys := len(live) == len(want)
		if sameKeys {
			for p := range live {
				if _, ok := want[p]; !ok {
					sameKeys = false
					break
				}
			}
		}
		ck.expect(sameKeys, tag+":live_set_mismatch", fmt.Sprintf("chain %v model %v", sortedKeysFolded(live), sortedKeysBytes(want)))

		for p, v := range want {
			e, ok := live[p]
			h := testutil.SHA256Hex(v)
			ck.expect(ok && e.object == h && e.size == len(v), tag+":chain_entry_mismatch", p)
			for _, sid := range dStores {
				if sp, ok := lab.ids[sid]; ok {
					ck.expect(objectVerified(sp, h, len(v)), tag+":object_missing_or_corrupt", fmt.Sprintf("%s on %s", p, sid))
				}
			}
		}
		for p, v := range m.files {
			if v == nil {
				e, ok := f.files[p]
				ck.expect(ok && e.deleted, tag+":tombstone_missing", p)
			}
		}

		// history: every acknowledged mutation is at its acknowledged generation; nothing else wrote
		acked := make(map[int]historyEntry, len(m.history))
		for _, he := range m.history {
			acked[he.gen] = he
		}
		for g, he := range acked {
			ok := false
			if g >= 1 && g <= len(ref) {
				r := ref[g-1]
				ok = rop(r) == he.op && testutil.Str(r.doc, "path") == he.path && (he.op != "put" || testutil.Str(r.doc, "object") == he.sha)
			}
			ck.expect(ok, tag+":acknowledged_history_lost", fmt.Sprintf("gen %d %s %s", g, he.op, he.path))
		}
		for _, r := range ref {
			op := rop(r)
			if op == "put" || op == "delete" {
				g := testutil.Int(r.doc, "generation")
				_, exists := acked[g]
				ck.expect(exists, tag+":unacknowledged_generation", fmt.Sprintf("gen %d %s %s", g, testutil.Str(r.doc, "op"), testutil.Str(r.doc, "path")))
			}
		}
		for key, gens := range f.keys {
			ck.expect(len(gens) == 1, tag+":idempotency_key_duplicated", fmt.Sprintf("%s at %v", key, gens))
		}

		// fresh-process reads and list
		ls := lab.runOpts(runOpts{state: state}, "list", m.id)
		if ck.expect(ls.RC == 0, tag+":list_failed", ls) {
			type fileSig struct {
				sha  string
				size int
			}
			got := make(map[string]fileSig)
			for _, x := range testutil.Slice(ls.Doc, "files") {
				if fm, ok := x.(map[string]any); ok {
					got[testutil.Str(fm, "path")] = fileSig{sha: testutil.Str(fm, "sha256"), size: testutil.Int(fm, "size")}
				}
			}
			wantMap := make(map[string]fileSig, len(want))
			for p, v := range want {
				wantMap[p] = fileSig{sha: testutil.SHA256Hex(v), size: len(v)}
			}
			eq := len(got) == len(wantMap)
			if eq {
				for p, w := range wantMap {
					if g, ok := got[p]; !ok || g != w {
						eq = false
						break
					}
				}
			}
			ck.expect(eq, tag+":list_mismatch", fmt.Sprintf("%v vs %v", got, wantMap))
		}
		for p, v := range m.files {
			checkRead(lab, ck, m.id, p, v, tag+":read_mismatch", state)
		}
	}
	if checkHealth {
		ch := lab.runOpts(runOpts{state: state}, "check")
		ck.expect(ch.RC == 0 && ch.Doc != nil && testutil.Bool(ch.Doc, "healthy"), tag+":check_unhealthy", ch)
	}
	entries, _ := os.ReadDir(filepath.Join(lab.root, "out"))
	var leftovers []string
	for _, e := range entries {
		leftovers = append(leftovers, e.Name())
	}
	ck.expect(len(leftovers) == 0, tag+":get_output_leftovers", leftovers)
}

func sortedKeysFolded(m map[string]foldedFile) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedKeysBytes(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

type scenarioCtx struct {
	model  *dirModel
	spares []string
	extra  map[string]any
}

func bytesRange(n, repeat int) []byte {
	unit := make([]byte, n)
	for i := 0; i < n; i++ {
		unit[i] = byte(i)
	}
	return bytes.Repeat(unit, repeat)
}

func setupBasic(lab *crashLab) *scenarioCtx {
	lab.register(0, "")
	lab.register(1, "")
	doc := lab.ok("mkdir", "docs", "2")
	m := newDirModel(testutil.Str(doc, "id"), "docs", testutil.StringSlice(doc, "stores"))
	for i, sid := range m.stores {
		lab.alias[lab.ids[sid]] = fmt.Sprintf("A%d", i)
	}
	s2 := lab.register(2, "X0")
	s3 := lab.register(3, "X1")
	lab.alias[lab.state] = "STATE"

	seedFiles := []struct {
		path string
		data []byte
		key  string
	}{
		{"a.txt", []byte("alpha v1\n"), "ka1"},
		{"b.bin", bytesRange(256, 40), "kb"},
		{"a.txt", []byte("alpha v2 (overwrite)\n"), "ka2"},
		{"gone", []byte("to be deleted"), "kg"},
	}
	for _, f := range seedFiles {
		r := lab.ok("put", m.id, f.path, lab.infile(f.data), f.key)
		m.ack(testutil.Int(r, "generation"), "put", f.path, f.data)
	}
	r := lab.ok("delete", m.id, "gone")
	m.ack(testutil.Int(r, "generation"), "delete", "gone", nil)

	// preserve deterministic spare ordering (s2, s3)
	return &scenarioCtx{
		model:  m,
		spares: []string{s2, s3},
		extra:  make(map[string]any),
	}
}

func setupTree(lab *crashLab) *scenarioCtx {
	ctx := setupBasic(lab)
	m := ctx.model
	for _, item := range []struct {
		p string
		d []byte
	}{
		{"f/x.txt", []byte("folder file x\n")},
		{"f/sub/y.bin", bytesRange(200, 7)},
	} {
		r := lab.ok("put", m.id, item.p, lab.infile(item.d))
		m.ack(testutil.Int(r, "generation"), "put", item.p, item.d)
	}
	return ctx
}

// ----------------------------------------------------------------------------------------------
// recovery probes (one interrupted operation; then recover, retry, verify)
// ----------------------------------------------------------------------------------------------

func completedDBCommits(labels []string, k int, when string) int {
	end := k
	if when != "after" {
		end = k - 1
	}
	if end > len(labels) {
		end = len(labels)
	}
	if end < 0 {
		end = 0
	}
	count := 0
	for _, l := range labels[:end] {
		if l == journalCommit {
			count++
		}
	}
	return count
}

func readonlyProbe(lab *crashLab, ck *checker, state *string) map[string]any {
	st := lab.runOpts(runOpts{state: state}, "status")
	if st.RC == 0 && st.Doc != nil {
		return st.Doc
	}
	stDir := lab.state
	if state != nil && *state != "" {
		stDir = *state
	}
	hot := pathExists(filepath.Join(stDir, "okdisk.db-journal"))
	code := "readonly_refused_after_crash"
	hotSuffix := ""
	if hot {
		code += "(hot_journal)"
		hotSuffix = " [hot journal present]"
	}
	ck.expect(false, code, fmt.Sprintf("status -> rc %d %s%s", st.RC, st.Error(), hotSuffix))
	return nil
}

func dirByID(statusDoc map[string]any, did string) map[string]any {
	for _, x := range testutil.Slice(statusDoc, "dirs") {
		if m, ok := x.(map[string]any); ok && testutil.Str(m, "id") == did {
			return m
		}
	}
	return nil
}

func probeMutation(lab *crashLab, ck *checker, models []*dirModel, m *dirModel, op mutOp, decided *bool) string {
	G := m.gen
	path := op.path
	old := m.files[path] // nil if absent or tombstone
	var newData []byte
	if op.kind == "put" {
		newData = op.data
	}

	// 1. independent view of the stores
	heads := make(map[string]int)
	g1 := make(map[string]chainRec)
	for _, sid := range m.stores {
		recs, probs := readChain(lab.ids[sid], m.id)
		ck.expect(len(probs) == 0, "store_chain_invalid", fmt.Sprintf("%s: %v", sid, probs))
		heads[sid] = len(recs)
		if len(recs) == G+1 {
			g1[sid] = recs[G]
		}
	}
	allValidHeads := true
	for _, h := range heads {
		if h != G && h != G+1 {
			allValidHeads = false
			break
		}
	}
	ck.expect(allValidHeads, "unexpected_store_head", heads)
	evidence := len(g1) > 0
	if evidence {
		rawSet := make(map[string]struct{})
		var sample chainRec
		for _, r := range g1 {
			rawSet[string(r.raw)] = struct{}{}
			sample = r
		}
		ck.expect(len(rawSet) == 1, "divergent_inflight_record", g1)
		snip := sample.raw
		if len(snip) > 200 {
			snip = snip[:200]
		}
		ck.expect(
			rop(sample) == op.kind &&
				testutil.Str(sample.doc, "path") == path &&
				(newData == nil || testutil.Str(sample.doc, "object") == testutil.SHA256Hex(newData)) &&
				testutil.Str(sample.doc, "idempotency_key") == op.key,
			"foreign_inflight_record", string(snip),
		)
	}

	// 2. fresh read-only processes
	sdoc := readonlyProbe(lab, ck, nil)
	state0 := ""
	if sdoc != nil {
		d := dirByID(sdoc, m.id)
		if ck.expect(d != nil, "dir_vanished", m.id) {
			state0 = testutil.Str(d, "state")
			ck.expect(state0 == "ok" || state0 == "in_doubt", "unexpected_state", d)
			if state0 == "ok" {
				dGen := testutil.Int(d, "generation")
				ck.expect(dGen == G || dGen == G+1, "unexpected_generation", d)
				if dGen == G {
					ck.expect(!evidence, "decision_lost", "stores hold G+1 but index is ok at G")
				} else {
					allFull := true
					for _, h := range heads {
						if h != G+1 {
							allFull = false
							break
						}
					}
					ck.expect(allFull, "acknowledgeable_without_full_replication", heads)
				}
			}
			pf := lab.run("preflight", m.id)
			if state0 == "in_doubt" {
				ck.expect(pf.Error() == "in_doubt", "write_not_fenced_preflight", pf)
				snap := lab.storesSnapshot()
				w := lab.run("put", m.id, "probe-unrelated", lab.infile([]byte("must not land")))
				ck.expect(w.Error() == "in_doubt", "write_not_fenced", w)
				ck.expect(equalStoreSnapshots(lab.storesSnapshot(), snap), "refused_write_changed_stores", "")
			} else {
				ck.expect(pf.RC == 0, "wedged_after_crash", pf)
			}
			// acknowledged state readable, exact; the in-flight path is old or new, never mixed
			for p, v := range m.files {
				if p != path {
					checkRead(lab, ck, m.id, p, v, "acknowledged_read_wrong", nil)
				}
			}
			r, data := lab.get(m.id, path, nil, nil)
			var seenData []byte
			seenErr := ""
			if r.RC == 0 {
				seenData = data
			} else if r.Error() == "not_found" {
				seenData = nil
			} else {
				seenErr = "ERR:" + r.Error()
			}
			matchesOldOrNew := seenErr == "" && (optBytesEqual(seenData, old) || optBytesEqual(seenData, newData))
			detailSeen := seenErr
			if detailSeen == "" {
				if seenData == nil {
					detailSeen = "<nil>"
				} else if len(seenData) > 40 {
					detailSeen = fmt.Sprintf("%q", seenData[:40])
				} else {
					detailSeen = fmt.Sprintf("%q", seenData)
				}
			}
			ck.expect(matchesOldOrNew, "inflight_read_mixed", detailSeen)
			if state0 == "ok" {
				expectNow := old
				if testutil.Int(d, "generation") == G+1 {
					expectNow = newData
				}
				ck.expect(seenErr == "" && optBytesEqual(seenData, expectNow), "inflight_read_disagrees_with_index", detailSeen)
			}
		}
	}

	// 3. recovery: roll forward whatever was decided (never back)
	if state0 != "ok" {
		rep := lab.run("repair", m.id)
		ck.expect(rep.RC == 0, "repair_failed", rep)
		if state0 == "in_doubt" && rep.RC == 0 {
			ck.expect(testutil.Bool(rep.Doc, "resolved_in_doubt"), "in_doubt_not_resolved", rep)
		}
	}
	st, d := lab.statusDir(m.id, nil)
	if !ck.expect(d != nil && testutil.Str(d, "state") == "ok", "not_ok_after_recovery", st) {
		return "unrecovered"
	}
	dGen := testutil.Int(d, "generation")
	applied := dGen == G+1
	ck.expect(dGen == G || dGen == G+1, "unexpected_generation_after_recovery", d)
	if evidence {
		ck.expect(applied, "decision_rolled_back", "a store held G+1 but recovery ended at G")
	}
	if state0 == "in_doubt" {
		ck.expect(applied, "decision_rolled_back", "in_doubt resolved to G")
	}
	if decided != nil {
		if *decided {
			ck.expect(applied, "decision_rolled_back", "the kill point is after the durable decision, recovery ended at G")
		} else {
			ck.expect(!applied && !evidence, "undecided_operation_applied", "the kill point is before the decision, yet G+1 exists")
		}
	}
	var outcome string
	switch {
	case !applied:
		outcome = "not_applied"
	case state0 == "ok":
		outcome = "committed"
	case state0 == "in_doubt":
		outcome = "rolled_forward"
	default:
		outcome = "applied_after_readonly_refusal"
	}

	// 4. retry exactly as a client would after a lost acknowledgement
	if op.kind == "put" {
		args := []string{"put", m.id, path, lab.infile(newData)}
		if op.key != "" {
			args = append(args, op.key)
		}
		r := lab.run(args...)
		if ck.expect(r.RC == 0, "retry_failed", r) {
			ck.expect(testutil.Int(r.Doc, "generation") == G+1, "retry_duplicate_or_wrong_generation", r)
			if op.key != "" {
				ck.expect(testutil.Bool(r.Doc, "replayed") == applied, "retry_replay_mismatch", fmt.Sprintf("applied=%v %s", applied, r))
			}
		}
	} else {
		r := lab.run("delete", m.id, path)
		if applied {
			ck.expect(r.Error() == "not_found", "delete_retry_after_apply", r)
		} else {
			ck.expect(r.RC == 0 && testutil.Int(r.Doc, "generation") == G+1, "retry_failed", r)
		}
	}
	m.ack(G+1, op.kind, path, newData)
	verifyAll(lab, ck, models, nil, true, "final")
	return outcome
}

func treeArgs(m *dirModel, op treeOp) []string {
	if op.kind == "folder_rename" {
		return []string{"folder-rename", m.id, op.path, op.newP}
	}
	return []string{"folder-delete", m.id, op.path}
}

func stringMapsEqual(a, b map[string]string) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func probeTree(lab *crashLab, ck *checker, m *dirModel, op treeOp, decided *bool) string {
	G := m.gen
	before := make(map[string][]byte)
	for p, v := range m.files {
		if v != nil {
			before[p] = v
		}
	}
	after := m.treeImage(op)

	heads := make(map[string]int)
	g1 := make(map[string]chainRec)
	for _, sid := range m.stores {
		recs, probs := readChain(lab.ids[sid], m.id)
		ck.expect(len(probs) == 0, "store_chain_invalid", fmt.Sprintf("%s: %v", sid, probs))
		heads[sid] = len(recs)
		if len(recs) == G+1 {
			g1[sid] = recs[G]
		}
	}
	allValidHeads := true
	for _, h := range heads {
		if h != G && h != G+1 {
			allValidHeads = false
			break
		}
	}
	ck.expect(allValidHeads, "unexpected_store_head", heads)
	evidence := len(g1) > 0
	if evidence {
		rawSet := make(map[string]struct{})
		var sample chainRec
		for _, r := range g1 {
			rawSet[string(r.raw)] = struct{}{}
			sample = r
		}
		ck.expect(len(rawSet) == 1, "divergent_inflight_record", g1)
		snip := sample.raw
		if len(snip) > 200 {
			snip = snip[:200]
		}
		ck.expect(
			testutil.Str(sample.doc, "op") == op.kind &&
				testutil.Str(sample.doc, "path") == op.path &&
				testutil.Str(sample.doc, "new_path") == op.newP,
			"foreign_inflight_record", string(snip),
		)
	}

	image := func() map[string]string {
		ls := lab.run("list", m.id)
		if !ck.expect(ls.RC == 0, "list_failed", ls) {
			return nil
		}
		out := make(map[string]string)
		for _, x := range testutil.Slice(ls.Doc, "files") {
			if fm, ok := x.(map[string]any); ok {
				out[testutil.Str(fm, "path")] = testutil.Str(fm, "sha256")
			}
		}
		return out
	}

	wantBefore := make(map[string]string, len(before))
	for p, v := range before {
		wantBefore[p] = testutil.SHA256Hex(v)
	}
	wantAfter := make(map[string]string, len(after))
	for p, v := range after {
		wantAfter[p] = testutil.SHA256Hex(v)
	}

	sdoc := readonlyProbe(lab, ck, nil)
	state0 := ""
	if sdoc != nil {
		d := dirByID(sdoc, m.id)
		if ck.expect(d != nil, "dir_vanished", m.id) {
			state0 = testutil.Str(d, "state")
			ck.expect(state0 == "ok" || state0 == "in_doubt", "unexpected_state", d)
			img := image()
			ck.expect(stringMapsEqual(img, wantBefore) || stringMapsEqual(img, wantAfter), "tree_partially_applied", img)
			if state0 == "ok" {
				dGen := testutil.Int(d, "generation")
				ck.expect(dGen == G || dGen == G+1, "unexpected_generation", d)
				if dGen == G {
					ck.expect(!evidence, "decision_lost", "stores hold G+1 but index is ok at G")
					ck.expect(stringMapsEqual(img, wantBefore), "tree_disagrees_with_index", img)
				} else {
					allFull := true
					for _, h := range heads {
						if h != G+1 {
							allFull = false
							break
						}
					}
					ck.expect(allFull, "acknowledgeable_without_full_replication", heads)
					ck.expect(stringMapsEqual(img, wantAfter), "tree_disagrees_with_index", img)
				}
			} else {
				snap := lab.storesSnapshot()
				w := lab.run("folder-create", m.id, "probe-unrelated")
				ck.expect(w.Error() == "in_doubt", "write_not_fenced", w)
				ck.expect(equalStoreSnapshots(lab.storesSnapshot(), snap), "refused_write_changed_stores", "")
			}
		}
	}

	if state0 != "ok" {
		rep := lab.run("repair", m.id)
		ck.expect(rep.RC == 0, "repair_failed", rep)
		if state0 == "in_doubt" && rep.RC == 0 {
			ck.expect(testutil.Bool(rep.Doc, "resolved_in_doubt"), "in_doubt_not_resolved", rep)
		}
	}
	st, d := lab.statusDir(m.id, nil)
	if !ck.expect(d != nil && testutil.Str(d, "state") == "ok", "not_ok_after_recovery", st) {
		return "unrecovered"
	}
	dGen := testutil.Int(d, "generation")
	applied := dGen == G+1
	ck.expect(dGen == G || dGen == G+1, "unexpected_generation_after_recovery", d)
	if applied {
		ck.expect(stringMapsEqual(image(), wantAfter), "tree_after_recovery_mixed", "")
	} else {
		ck.expect(stringMapsEqual(image(), wantBefore), "tree_after_recovery_mixed", "")
	}
	if evidence || state0 == "in_doubt" {
		ck.expect(applied, "decision_rolled_back", "G+1 was decided but recovery ended at G")
	}
	if decided != nil {
		if *decided {
			ck.expect(applied, "decision_rolled_back", "the kill point is after the durable decision, recovery ended at G")
		} else {
			ck.expect(!applied && !evidence, "undecided_operation_applied", "the kill point is before the decision, yet G+1 exists")
		}
	}
	outcome := "rolled_forward"
	if !applied {
		outcome = "not_applied"
	} else if state0 == "ok" {
		outcome = "committed"
	}

	r := lab.run(treeArgs(m, op)...)
	if applied {
		ck.expect(r.Error() == "not_found", "tree_retry_after_apply", r)
	} else {
		ck.expect(r.RC == 0 && testutil.Int(r.Doc, "generation") == G+1, "retry_failed", r)
	}
	m.ackTree(G+1, op)
	verifyAll(lab, ck, []*dirModel{m}, nil, true, "final")
	if op.kind == "trash_subtree" {
		items := lab.run("trash-list")
		var its []map[string]any
		for _, x := range testutil.Slice(items.Doc, "items") {
			if im, ok := x.(map[string]any); ok && testutil.Str(im, "path") == op.path {
				its = append(its, im)
			}
		}
		if ck.expect(items.RC == 0 && len(its) == 1, "bin_item_missing", items) {
			rr := lab.run("trash-restore", testutil.Str(its[0], "id"))
			ck.expect(rr.RC == 0, "restore_failed", rr)
			ck.expect(stringMapsEqual(image(), wantBefore), "restore_mismatch", "")
		}
	}
	return outcome
}

func replaceStore(stores []string, old, replacement string) []string {
	out := make([]string, len(stores))
	for i, s := range stores {
		if s == old {
			out[i] = replacement
		} else {
			out[i] = s
		}
	}
	return out
}

func probeRebalance(lab *crashLab, ck *checker, models []*dirModel, m *dirModel, old, newStore, spare string, redirect bool, decidedKnown *bool) string {
	G := m.gen
	expectNewSet := replaceStore(m.stores, old, newStore)
	heads := make(map[string]int)
	assign := make(map[string]chainRec)
	for sid, p := range lab.ids {
		recs, probs := readChain(p, m.id)
		ck.expect(len(probs) == 0, "store_chain_invalid", fmt.Sprintf("%s: %v", sid, probs))
		heads[sid] = len(recs)
		if len(recs) > G {
			assign[sid] = recs[G]
		}
	}
	allLE := true
	for _, h := range heads {
		if h > G+1 {
			allLE = false
			break
		}
	}
	ck.expect(allLE, "unexpected_store_head", heads)
	for _, r := range assign {
		snip := r.raw
		if len(snip) > 200 {
			snip = snip[:200]
		}
		ck.expect(
			testutil.Str(r.doc, "op") == "assign" &&
				slices.Equal(testutil.StringSlice(r.doc, "stores"), expectNewSet) &&
				testutil.Int(r.doc, "epoch") == m.epoch+1,
			"foreign_assign_record", string(snip),
		)
	}
	evidence := len(assign) > 0
	sdoc := readonlyProbe(lab, ck, nil)
	state0 := ""
	if sdoc != nil {
		d := dirByID(sdoc, m.id)
		if d != nil {
			state0 = testutil.Str(d, "state")
			ck.expect(state0 == "ok" || state0 == "frozen" || state0 == "in_doubt", "unexpected_state", d)
			if state0 == "ok" {
				dStores := testutil.StringSlice(d, "stores")
				dGen := testutil.Int(d, "generation")
				ck.expect(
					(slices.Equal(dStores, m.stores) && dGen == G && !evidence) ||
						(slices.Equal(dStores, expectNewSet) && dGen == G+1),
					"ok_with_inconsistent_assignment", d,
				)
				if slices.Equal(dStores, expectNewSet) {
					allFull := true
					for _, s := range expectNewSet {
						if heads[s] != G+1 {
							allFull = false
							break
						}
					}
					ck.expect(allFull, "acknowledgeable_without_full_replication", heads)
				}
			} else {
				pf := lab.run("preflight", m.id)
				ck.expect(pf.RC != 0, "write_not_fenced_preflight", pf)
				snap := lab.storesSnapshot()
				w := lab.run("put", m.id, "probe-unrelated", lab.infile([]byte("must not land")))
				ck.expect(w.RC != 0 && (w.Error() == "frozen" || w.Error() == "in_doubt"), "write_not_fenced", w)
				ck.expect(equalStoreSnapshots(lab.storesSnapshot(), snap), "refused_write_changed_stores", "")
			}
		}
		for p, v := range m.files {
			checkRead(lab, ck, m.id, p, v, "acknowledged_read_wrong", nil)
		}
	}

	target := newStore
	if decidedKnown != nil {
		ck.expect(!(!*decidedKnown && evidence), "undecided_cutover_published", heads)
	}
	decided := evidence || state0 == "in_doubt" || (decidedKnown != nil && *decidedKnown)
	if redirect {
		r := lab.run("rebalance", m.id, old, spare)
		if decided {
			ck.expect(r.RC != 0, "decision_redirected", fmt.Sprintf("cutover was decided but redirect succeeded: %s", r))
		} else if decidedKnown != nil && !*decidedKnown {
			ck.expect(r.RC == 0, "pre_cutover_redirect_refused", r)
		}
		if !decided && r.RC == 0 {
			target = spare
			ck.expect(slices.Equal(testutil.StringSlice(r.Doc, "stores"), replaceStore(m.stores, old, spare)), "redirect_wrong_set", r)
		}
	}

	finalSet := replaceStore(m.stores, old, target)
	_, d := lab.statusDir(m.id, nil)
	if !(d != nil && testutil.Str(d, "state") == "ok" && slices.Equal(testutil.StringSlice(d, "stores"), finalSet)) {
		r := lab.run("rebalance", m.id, old, target)
		ck.expect(r.RC == 0, "resume_failed", r)
		if r.RC == 0 {
			ck.expect(slices.Equal(testutil.StringSlice(r.Doc, "stores"), finalSet), "resume_wrong_set", r)
		}
	} else {
		// finished enough to be ok; re-running must still converge (resume or refuse as done)
		r := lab.run("rebalance", m.id, old, target)
		ck.expect(r.RC == 0 || r.Error() == "invalid_argument", "rerun_after_done", r)
	}
	_, d = lab.statusDir(m.id, nil)
	if decided {
		var gotStores []string
		if d != nil {
			gotStores = testutil.StringSlice(d, "stores")
		}
		ck.expect(d != nil && slices.Equal(gotStores, expectNewSet), "decision_rolled_back",
			fmt.Sprintf("decided cutover to %v ended as %v", expectNewSet, gotStores))
	}

	outcome := "rolled_forward"
	if !decided {
		outcome = "pre_cutover"
	}
	if redirect && target == spare && spare != newStore {
		outcome = "redirected"
	}
	if state0 == "ok" && sdoc != nil && evidence {
		outcome = "completed_before_kill"
	}

	m.stores = finalSet
	m.epoch++
	m.gen = G + 1
	verifyAll(lab, ck, models, nil, true, "after_resume")

	// the replaced store is really gone from the data path: hide it, everything still reads
	hidden := lab.ids[old] + ".hidden"
	if err := os.Rename(lab.ids[old], hidden); err != nil {
		panic(err)
	}
	func() {
		defer func() { _ = os.Rename(hidden, lab.ids[old]) }()
		for p, v := range m.files {
			checkRead(lab, ck, m.id, p, v, "read_needs_retired_store", nil)
		}
		data := []byte(fmt.Sprintf("written after rebalance %d", G))
		r := lab.run("put", m.id, "after-rebalance", lab.infile(data), fmt.Sprintf("kafter%d", G))
		if ck.expect(r.RC == 0, "write_after_rebalance_failed", r) {
			m.ack(testutil.Int(r.Doc, "generation"), "put", "after-rebalance", data)
		}
	}()
	verifyAll(lab, ck, models, nil, true, "after_reconnect")
	return outcome
}

func probeMkdir(lab *crashLab, ck *checker, m *dirModel, decided *bool) string {
	find := func() (*cliRes, []map[string]any) {
		st := lab.run("status")
		if st.RC != 0 {
			return st, nil
		}
		var out []map[string]any
		for _, x := range testutil.Slice(st.Doc, "dirs") {
			if dm, ok := x.(map[string]any); ok && testutil.Str(dm, "name") == "second" {
				out = append(out, dm)
			}
		}
		return st, out
	}

	st, found := find()
	if st.RC != 0 {
		hot := pathExists(filepath.Join(lab.state, "okdisk.db-journal"))
		code := "readonly_refused_after_crash"
		if hot {
			code += "(hot_journal)"
		}
		ck.expect(false, code, st)
		lab.run("repair", m.id) // any read-write open recovers the journal
		st, found = find()
	}
	state0 := "absent"
	if len(found) > 0 {
		state0 = testutil.Str(found[0], "state")
	}
	if decided != nil {
		code := "undecided_operation_applied"
		if *decided {
			code = "decision_rolled_back"
		}
		ck.expect((len(found) > 0) == *decided, code, fmt.Sprintf("decided=%v, directory %s after crash", *decided, state0))
	}
	if len(found) > 0 && state0 == "in_doubt" {
		w := lab.run("put", testutil.Str(found[0], "id"), "f", lab.infile([]byte("f")))
		ck.expect(w.Error() == "in_doubt", "write_not_fenced", w)
		rep := lab.run("repair", testutil.Str(found[0], "id"))
		ck.expect(rep.RC == 0, "repair_failed", rep)
	}
	r := lab.run("mkdir", "second", "2")
	if len(found) > 0 {
		ck.expect(r.Error() == "exists", "mkdir_retry_after_apply", r)
	} else {
		ck.expect(r.RC == 0, "mkdir_retry_failed", r)
	}
	st, found2 := find()
	if !ck.expect(len(found2) == 1 && testutil.Str(found2[0], "state") == "ok", "mkdir_not_ok", st) {
		return "unrecovered"
	}
	d := found2[0]
	// no orphan directory records on any store
	known := make(map[string]bool)
	for _, x := range testutil.Slice(st.Doc, "dirs") {
		if dm, ok := x.(map[string]any); ok {
			known[testutil.Str(dm, "id")] = true
		}
	}
	for _, p := range lab.paths {
		dd := filepath.Join(p, "dirs")
		entries, err := os.ReadDir(dd)
		if err != nil {
			continue
		}
		for _, e := range entries {
			did := e.Name()
			cpath := filepath.Join(dd, did, "commits")
			if cents, err := os.ReadDir(cpath); err == nil && len(cents) > 0 {
				ck.expect(known[did], "orphan_directory_history", fmt.Sprintf("%s on %s", did, p))
			}
		}
	}
	m2 := newDirModel(testutil.Str(d, "id"), "second", testutil.StringSlice(d, "stores"))
	m2.gen = testutil.Int(d, "generation")
	data := []byte("in second")
	r = lab.run("put", testutil.Str(d, "id"), "f", lab.infile(data), "ks")
	if ck.expect(r.RC == 0, "write_after_mkdir_failed", r) {
		m2.ack(testutil.Int(r.Doc, "generation"), "put", "f", data)
	}
	verifyAll(lab, ck, []*dirModel{m, m2}, nil, true, "final")
	switch state0 {
	case "absent":
		return "not_applied"
	case "ok":
		return "committed"
	case "in_doubt":
		return "rolled_forward"
	default:
		return state0
	}
}

// ----------------------------------------------------------------------------------------------
// sweep driver
// ----------------------------------------------------------------------------------------------

type pointSpec struct {
	ID       string
	K        int
	When     string
	Label    string
	Op       string
	Point    string
	Redirect bool
	Stage    string
	Mode     string
}

func runPoints(t *testing.T, name string, points []pointSpec, trial func(spec pointSpec, ck *checker) string, extra map[string]any) {
	t.Helper()
	var results []map[string]any
	var allViolations []violation
	t0 := time.Now()
	for _, spec := range points {
		ck := newChecker(spec.ID)
		outcome := "error"
		func() {
			defer func() {
				if rec := recover(); rec != nil {
					ck.expect(false, "exception", fmt.Sprintf("%v\n%s", rec, string(debug.Stack())))
				}
			}()
			outcome = trial(spec, ck)
		}()
		rec := map[string]any{
			"id":         spec.ID,
			"outcome":    outcome,
			"violations": ck.codes(),
			"notes":      ck.notes,
		}
		if spec.K > 0 {
			rec["k"] = spec.K
			rec["when"] = spec.When
			rec["label"] = spec.Label
		}
		results = append(results, rec)
		allViolations = append(allViolations, ck.v...)
	}

	counts := make(map[string]int)
	for _, r := range results {
		o := r["outcome"].(string)
		counts[o]++
	}
	vcSet := make(map[string]struct{})
	for _, v := range allViolations {
		vcSet[v.Code] = struct{}{}
	}
	vclasses := make([]string, 0, len(vcSet))
	for k := range vcSet {
		vclasses = append(vclasses, k)
	}
	sort.Strings(vclasses)

	entry := map[string]any{
		"points":            len(results),
		"outcomes":          counts,
		"seconds":           math.Round(time.Since(t0).Seconds()*10) / 10,
		"violations":        len(allViolations),
		"violation_classes": vclasses,
		"results":           results,
	}
	for k, v := range extra {
		entry[k] = v
	}
	recordReport(name, entry)
	t.Logf("[%s] %d points, outcomes %v, %d violation(s)", name, len(results), counts, len(allViolations))
	if len(allViolations) > 0 {
		t.Fatal(summarize(allViolations, 60))
	}
}

func calibrate(t *testing.T, setup func(*crashLab) *scenarioCtx, makeArgs func(*crashLab, *scenarioCtx) []string, stateOf func(*crashLab, *scenarioCtx) *string) []string {
	t.Helper()
	lab := mustNewCrashLab(4)
	defer lab.cleanup()
	ctx := setup(lab)
	args := makeArgs(lab, ctx)
	var st *string
	if stateOf != nil {
		st = stateOf(lab, ctx)
	}
	r, labels := lab.trace(args, st)
	if r.RC != 0 {
		t.Fatalf("calibration run failed: %s", r)
	}
	// determinism of the trace itself: an identical second lab must give the same labels
	lab2 := mustNewCrashLab(4)
	defer lab2.cleanup()
	ctx2 := setup(lab2)
	var st2 *string
	if stateOf != nil {
		st2 = stateOf(lab2, ctx2)
	}
	r2, labels2 := lab2.trace(makeArgs(lab2, ctx2), st2)
	if r2.RC != 0 {
		t.Fatalf("second calibration run failed: %s", r2)
	}
	if !slices.Equal(labels, labels2) {
		t.Fatalf("operation trace is not deterministic between identical labs:\n%v\nvs\n%v", labels, labels2)
	}
	return labels
}

func shimPoints(labels []string, prefix string) []pointSpec {
	stride := cfgStride()
	var ks []int
	for k := 1; k <= len(labels); k += stride {
		ks = append(ks, k)
	}
	if len(labels) > 0 && (len(ks) == 0 || ks[len(ks)-1] != len(labels)) {
		ks = append(ks, len(labels))
	}
	out := make([]pointSpec, 0, len(ks)*2)
	for _, k := range ks {
		for _, w := range []string{"before", "after"} {
			out = append(out, pointSpec{
				ID:    fmt.Sprintf("%s@%d:%s", prefix, k, w),
				K:     k,
				When:  w,
				Label: labels[k-1],
			})
		}
	}
	return out
}

func firstDiffIdx(a, b []string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i + 1
		}
	}
	return n
}

func sweep(
	t *testing.T,
	name string,
	setup func(*crashLab) *scenarioCtx,
	makeArgs func(*crashLab, *scenarioCtx) []string,
	probe func(lab *crashLab, ctx *scenarioCtx, ck *checker, spec pointSpec) string,
	stateOf func(*crashLab, *scenarioCtx) *string,
) {
	t.Helper()
	checkScenarioFilter(t, name)
	labels := calibrate(t, setup, makeArgs, stateOf)

	trial := func(spec pointSpec, ck *checker) string {
		lab := mustNewCrashLab(4)
		defer lab.cleanup()
		ctx := setup(lab)
		args := makeArgs(lab, ctx)
		var st *string
		if stateOf != nil {
			st = stateOf(lab, ctx)
		}
		ctx.extra["_db_commits"] = completedDBCommits(labels, spec.K, spec.When)
		r, got := lab.crash(args, spec.K, spec.When, st)
		ck.expect(r.Killed && r.Signal == syscall.SIGKILL, "not_killed_at_point", r)
		ck.expect(slices.Equal(got, labels[:spec.K]), "trace_diverged_from_calibration",
			fmt.Sprintf("first difference at %d", firstDiffIdx(got, labels)))
		return probe(lab, ctx, ck, spec)
	}

	runPoints(t, name, shimPoints(labels, name), trial, map[string]any{
		"calibrated_events": len(labels),
		"labels":            labels,
	})
}

// ----------------------------------------------------------------------------------------------
// 1. named phase failpoints (existing OKDISK_CRASH hooks), with the same recovery oracle
// ----------------------------------------------------------------------------------------------

var (
	beforeDecision = map[string]bool{"after_objects": true, "after_prepare": true}
	beforeCutover  = map[string]bool{"rebalance_after_freeze": true, "rebalance_after_stage": true}
)

func TestNamedFailpoints_Mutations(t *testing.T) {
	requireCLI(t)
	checkScenarioFilter(t, "named_mutations")
	ops := []struct {
		name string
		op   mutOp
	}{
		{"put_new", mutOp{kind: "put", path: "new/file.dat", data: bytes.Repeat([]byte("N"), 5000), key: "kn"}},
		{"overwrite", mutOp{kind: "put", path: "a.txt", data: []byte("alpha v3\n"), key: "ka3"}},
		{"delete", mutOp{kind: "delete", path: "b.bin", data: nil, key: ""}},
	}
	names := []string{
		"after_objects", "after_prepare", "after_pending",
		"after_commit_store:1", "after_commit_store:2", "before_finalize",
	}
	opMap := make(map[string]mutOp, len(ops))
	var points []pointSpec
	for _, o := range ops {
		opMap[o.name] = o.op
		for _, n := range names {
			if o.name == "delete" && n == "after_objects" {
				continue
			}
			points = append(points, pointSpec{ID: o.name + "/" + n, Op: o.name, Point: n})
		}
	}

	trial := func(spec pointSpec, ck *checker) string {
		lab := mustNewCrashLab(4)
		defer lab.cleanup()
		ctx := setupBasic(lab)
		m := ctx.model
		op := opMap[spec.Op]
		var args []string
		if op.kind == "put" {
			args = []string{"put", m.id, op.path, lab.infile(op.data), op.key}
		} else {
			args = []string{"delete", m.id, op.path}
		}
		r := lab.runOpts(runOpts{env: map[string]string{"OKDISK_CRASH": spec.Point}}, args...)
		ck.expect(r.RC == crashExit, "failpoint_not_hit", r)
		return probeMutation(lab, ck, []*dirModel{m}, m, op, boolPtr(!beforeDecision[spec.Point]))
	}
	runPoints(t, "named_mutations", points, trial, nil)
}

func TestNamedFailpoints_MkdirRegister(t *testing.T) {
	requireCLI(t)
	checkScenarioFilter(t, "named_mkdir_register")
	var points []pointSpec
	for _, p := range []string{"after_pending", "after_commit_store:1", "after_commit_store:2", "before_finalize"} {
		points = append(points, pointSpec{ID: "mkdir/" + p, Point: p})
	}
	points = append(points, pointSpec{ID: "register/register_after_marker", Point: "register_after_marker"})

	trial := func(spec pointSpec, ck *checker) string {
		lab := mustNewCrashLab(4)
		defer lab.cleanup()
		ctx := setupBasic(lab)
		m := ctx.model
		if strings.HasPrefix(spec.ID, "register") {
			extra := filepath.Join(lab.root, "s-extra")
			if err := os.Mkdir(extra, 0o700); err != nil {
				panic(err)
			}
			r := lab.runOpts(runOpts{env: map[string]string{"OKDISK_CRASH": spec.Point}}, "register", extra)
			ck.expect(r.RC == crashExit, "failpoint_not_hit", r)
			r = lab.run("register", extra)
			ck.expect(r.RC == 0 && testutil.Bool(r.Doc, "adopted"), "register_not_adopted", r)
			verifyAll(lab, ck, []*dirModel{m}, nil, true, "final")
			if r.RC == 0 {
				return "adopted"
			}
			return "failed"
		}
		r := lab.runOpts(runOpts{env: map[string]string{"OKDISK_CRASH": spec.Point}}, "mkdir", "second", "2")
		ck.expect(r.RC == crashExit, "failpoint_not_hit", r)
		return probeMkdir(lab, ck, m, boolPtr(!beforeDecision[spec.Point]))
	}
	runPoints(t, "named_mkdir_register", points, trial, nil)
}

func TestNamedFailpoints_Rebalance(t *testing.T) {
	requireCLI(t)
	checkScenarioFilter(t, "named_rebalance")
	names := []string{
		"rebalance_after_freeze", "rebalance_after_stage", "rebalance_after_decision",
		"rebalance_after_old_record", "after_commit_store:1", "after_commit_store:2",
		"before_finalize", "rebalance_after_publish",
	}
	var points []pointSpec
	for _, mode := range []string{"resume", "redirect"} {
		for _, n := range names {
			points = append(points, pointSpec{
				ID:       mode + "/" + n,
				Point:    n,
				Redirect: mode == "redirect",
			})
		}
	}

	trial := func(spec pointSpec, ck *checker) string {
		lab := mustNewCrashLab(4)
		defer lab.cleanup()
		ctx := setupBasic(lab)
		m := ctx.model
		old, newStore, spare := m.stores[0], ctx.spares[0], ctx.spares[1]
		r := lab.runOpts(runOpts{env: map[string]string{"OKDISK_CRASH": spec.Point}}, "rebalance", m.id, old, newStore)
		ck.expect(r.RC == crashExit, "failpoint_not_hit", r)
		return probeRebalance(lab, ck, []*dirModel{m}, m, old, newStore, spare, spec.Redirect, boolPtr(!beforeCutover[spec.Point]))
	}
	runPoints(t, "named_rebalance", points, trial, nil)
}

func TestNamedFailpoint_CleanupApply(t *testing.T) {
	requireCLI(t)
	checkScenarioFilter(t, "named_cleanup")
	var points []pointSpec
	for _, n := range []int{1, 2, 3} {
		pt := fmt.Sprintf("cleanup_after_move:%d", n)
		points = append(points, pointSpec{ID: "cleanup/" + pt, Point: pt})
	}

	trial := func(spec pointSpec, ck *checker) string {
		lab := mustNewCrashLab(4)
		defer lab.cleanup()
		ctx := setupBasic(lab)
		m := ctx.model
		// garbage: an overwritten object and an undecided payload
		r := lab.runOpts(runOpts{env: map[string]string{"OKDISK_CRASH": "after_prepare"}},
			"put", m.id, "x", lab.infile([]byte("never decided")), "kx")
		ck.expect(r.RC == crashExit, "failpoint_not_hit", r)
		plan := lab.ok("cleanup-plan")
		ck.notes = append(ck.notes, fmt.Sprintf("plan items %d", len(testutil.Slice(plan, "items"))))
		planID := testutil.Str(plan, "plan_id")
		r = lab.runOpts(runOpts{env: map[string]string{"OKDISK_CRASH": spec.Point}}, "cleanup-apply", planID)
		ck.expect(r.RC == crashExit, "failpoint_not_hit", r)
		verifyAll(lab, ck, []*dirModel{m}, nil, true, "after_crash")
		r = lab.run("cleanup-apply", planID)
		if r.RC != 0 {
			plan = lab.ok("cleanup-plan")
			r = lab.run("cleanup-apply", testutil.Str(plan, "plan_id"))
		}
		ck.expect(r.RC == 0, "cleanup_retry_failed", r)
		verifyAll(lab, ck, []*dirModel{m}, nil, true, "final")
		return "ok"
	}
	runPoints(t, "named_cleanup", points, trial, nil)
}

// ----------------------------------------------------------------------------------------------
// 2. exhaustive SIGKILL sweeps at every durability boundary
// ----------------------------------------------------------------------------------------------

func mutationSweep(t *testing.T, name string, op mutOp) {
	t.Helper()
	makeArgs := func(lab *crashLab, ctx *scenarioCtx) []string {
		m := ctx.model
		if op.kind == "put" {
			return []string{"put", m.id, op.path, lab.infile(op.data), op.key}
		}
		return []string{"delete", m.id, op.path}
	}
	probe := func(lab *crashLab, ctx *scenarioCtx, ck *checker, spec pointSpec) string {
		m := ctx.model
		commits := ctx.extra["_db_commits"].(int)
		return probeMutation(lab, ck, []*dirModel{m}, m, op, boolPtr(commits >= 1))
	}
	sweep(t, name, setupBasic, makeArgs, probe, nil)
}

func TestSigkill_PutNewFile(t *testing.T) {
	requirePrereqs(t)
	mutationSweep(t, "sigkill_put_new", mutOp{kind: "put", path: "new/file.dat", data: bytes.Repeat([]byte("N"), 5000), key: "kn"})
}

func TestSigkill_PutOverwrite(t *testing.T) {
	requirePrereqs(t)
	mutationSweep(t, "sigkill_put_overwrite", mutOp{kind: "put", path: "a.txt", data: []byte("alpha v3\n"), key: "ka3"})
}

func TestSigkill_Delete(t *testing.T) {
	requirePrereqs(t)
	mutationSweep(t, "sigkill_delete", mutOp{kind: "delete", path: "b.bin", data: nil, key: ""})
}

func treeSweep(t *testing.T, name string, op treeOp) {
	t.Helper()
	probe := func(lab *crashLab, ctx *scenarioCtx, ck *checker, spec pointSpec) string {
		commits := ctx.extra["_db_commits"].(int)
		return probeTree(lab, ck, ctx.model, op, boolPtr(commits >= 1))
	}
	sweep(t, name, setupTree, func(lab *crashLab, ctx *scenarioCtx) []string { return treeArgs(ctx.model, op) }, probe, nil)
}

func TestSigkill_FolderRename(t *testing.T) {
	requirePrereqs(t)
	treeSweep(t, "sigkill_folder_rename", treeOp{kind: "folder_rename", path: "f", newP: "g/moved"})
}

func TestSigkill_FolderDelete(t *testing.T) {
	requirePrereqs(t)
	treeSweep(t, "sigkill_folder_delete", treeOp{kind: "trash_subtree", path: "f"})
}

func TestSigkill_Mkdir(t *testing.T) {
	requirePrereqs(t)
	probe := func(lab *crashLab, ctx *scenarioCtx, ck *checker, spec pointSpec) string {
		commits := ctx.extra["_db_commits"].(int)
		return probeMkdir(lab, ck, ctx.model, boolPtr(commits >= 1))
	}
	sweep(t, "sigkill_mkdir", setupBasic, func(lab *crashLab, ctx *scenarioCtx) []string { return []string{"mkdir", "second", "2"} }, probe, nil)
}

// ----------------------------------------------------------------------------------------------
// dir-forget: a live R=1 directory whose only store is gone. One catalog transaction, no store
// writes: after a kill anywhere the directory is either completely in the catalog or completely
// forgotten (with its receipt), and no store, present or absent, has changed.
// ----------------------------------------------------------------------------------------------

func forgetStores(lab *crashLab, ctx *scenarioCtx) map[string]map[string]testutil.TreeEntry {
	out := lab.storesSnapshot()
	gone := ctx.extra["gone"].(string)
	snap, err := testutil.TreeSnapshot(gone)
	if err != nil {
		panic(err)
	}
	out[gone] = snap
	return out
}

func setupForget(lab *crashLab) *scenarioCtx {
	ctx := setupBasic(lab)
	store := ctx.spares[1]
	lost := testutil.Str(lab.ok("mkdir", "lost", "1", store), "id")
	files := make(map[string]string)
	for _, f := range []struct {
		path string
		data []byte
	}{
		{"raw/a.bin", bytesRange(251, 9)},
		{"raw/b.txt", []byte("on the lost disk\n")},
		{"binned", []byte("in the bin of the lost directory")},
	} {
		lab.ok("put", lost, f.path, lab.infile(f.data), "k-"+f.path)
		files[f.path] = testutil.SHA256Hex(f.data)
	}
	gen := testutil.Int(lab.ok("delete", lost, "binned"), "generation")
	delete(files, "binned")
	// the disk is gone (path_missing); its bytes are kept aside to prove nobody touched them
	gone := lab.ids[store] + ".gone"
	if err := os.Rename(lab.ids[store], gone); err != nil {
		panic(err)
	}
	ctx.extra["lost"] = lost
	ctx.extra["lost_store"] = store
	ctx.extra["lost_gen"] = gen
	ctx.extra["lost_files"] = files
	ctx.extra["gone"] = gone
	ctx.extra["stores_before"] = forgetStores(lab, ctx)
	return ctx
}

// forgetCatalogLeft counts, straight from the catalog file, the rows the directory still has in
// the per-directory tables and its forget receipts.
func forgetCatalogLeft(lab *crashLab, did string) (rows, receipts int64, err error) {
	db, err := testutil.OpenSQLiteRO(filepath.Join(lab.state, "okdisk.db"))
	if err != nil {
		return 0, 0, err
	}
	defer db.Close()
	for _, table := range []string{"dirs", "members", "entries", "folders", "idem", "trash", "trash_items", "retired",
		"transitions", "pending"} {
		rs, qerr := db.Query("SELECT COUNT(*) FROM "+table+" WHERE dir_id=?", did)
		if qerr != nil {
			return 0, 0, qerr
		}
		rows += rs[0][0].(int64)
	}
	rs, qerr := db.Query("SELECT COUNT(*) FROM meta WHERE key=?", "forgotten_dir/"+did)
	if qerr != nil {
		return 0, 0, qerr
	}
	return rows, rs[0][0].(int64), nil
}

func probeForget(lab *crashLab, ck *checker, ctx *scenarioCtx, decided *bool) string {
	m := ctx.model
	lost := ctx.extra["lost"].(string)
	store := ctx.extra["lost_store"].(string)
	gen := ctx.extra["lost_gen"].(int)
	wantFiles := ctx.extra["lost_files"].(map[string]string)
	before := ctx.extra["stores_before"].(map[string]map[string]testutil.TreeEntry)
	listedIn := func(doc map[string]any, key string) map[string]any {
		for _, x := range testutil.Slice(doc, key) {
			if dm, ok := x.(map[string]any); ok && testutil.Str(dm, "id") == lost {
				return dm
			}
		}
		return nil
	}

	sdoc := readonlyProbe(lab, ck, nil)
	if sdoc == nil {
		lab.run("repair", m.id) // any read-write open recovers the journal
		sdoc = lab.run("status").Doc
	}
	live, forgotten := listedIn(sdoc, "dirs"), listedIn(sdoc, "forgotten_dirs")
	ck.expect((live != nil) != (forgotten != nil), "half_forgotten", fmt.Sprintf("dirs=%v forgotten_dirs=%v", live, forgotten))
	applied := live == nil
	if decided != nil {
		if *decided {
			ck.expect(applied, "decision_rolled_back", "the kill point is after the commit, the directory is back")
		} else {
			ck.expect(!applied, "undecided_operation_applied", "the kill point is before the commit, the directory is gone")
		}
	}
	ck.expect(equalStoreSnapshots(forgetStores(lab, ctx), before), "forget_changed_stores", "after the crash")
	if !applied {
		ck.expect(testutil.Str(live, "state") == "ok" && testutil.Int(live, "generation") == gen, "dir_not_intact", live)
		// every index row is still there (the listing is served from the index: the store is gone)
		ls := lab.run("list", lost)
		got := make(map[string]string)
		for _, x := range testutil.Slice(ls.Doc, "files") {
			if fm, ok := x.(map[string]any); ok {
				got[testutil.Str(fm, "path")] = testutil.Str(fm, "sha256")
			}
		}
		ck.expect(ls.RC == 0 && stringMapsEqual(got, wantFiles), "tree_partially_forgotten", ls)
		items := lab.run("trash-list")
		binned := 0
		for _, x := range testutil.Slice(items.Doc, "items") {
			if im, ok := x.(map[string]any); ok && testutil.Str(im, "dir") == lost {
				binned++
			}
		}
		ck.expect(items.RC == 0 && binned == 1, "bin_partially_forgotten", items)
		un := lab.run("unregister", store)
		ck.expect(un.Error() == "conflict", "store_released_without_forget", un)
	}

	r := lab.run("dir-forget", lost)
	if applied {
		ck.expect(r.Error() == "not_found", "forget_retry_after_apply", r)
	} else {
		ck.expect(r.RC == 0, "forget_retry_failed", r)
	}
	st := lab.run("status")
	ck.expect(st.RC == 0 && listedIn(st.Doc, "dirs") == nil && listedIn(st.Doc, "trashed_dirs") == nil &&
		listedIn(st.Doc, "purged_dirs") == nil && listedIn(st.Doc, "forgotten_dirs") != nil, "not_forgotten_after_retry", st)
	rows, receipts, err := forgetCatalogLeft(lab, lost)
	ck.expect(err == nil && rows == 0 && receipts == 1, "forget_rows_left", fmt.Sprintf("rows=%d receipts=%d err=%v", rows, receipts, err))
	r = lab.run("dir-forget", lost)
	ck.expect(r.Error() == "not_found", "forget_replay", r)
	un := lab.run("unregister", store)
	ck.expect(un.RC == 0, "unregister_after_forget_failed", un)
	ck.expect(equalStoreSnapshots(forgetStores(lab, ctx), before), "forget_changed_stores", "at the end")
	verifyAll(lab, ck, []*dirModel{m}, nil, true, "final")
	if applied {
		return "committed"
	}
	return "not_applied"
}

func TestNamedFailpoints_DirForget(t *testing.T) {
	requireCLI(t)
	checkScenarioFilter(t, "named_dir_forget")
	points := []pointSpec{
		{ID: "dir_forget/forget_before_commit", Point: "forget_before_commit"},
		{ID: "dir_forget/forget_after_commit", Point: "forget_after_commit"},
	}
	trial := func(spec pointSpec, ck *checker) string {
		lab := mustNewCrashLab(4)
		defer lab.cleanup()
		ctx := setupForget(lab)
		r := lab.runOpts(runOpts{env: map[string]string{"OKDISK_CRASH": spec.Point}}, "dir-forget", ctx.extra["lost"].(string))
		ck.expect(r.RC == crashExit, "failpoint_not_hit", r)
		return probeForget(lab, ck, ctx, boolPtr(spec.Point == "forget_after_commit"))
	}
	runPoints(t, "named_dir_forget", points, trial, nil)
}

func TestSigkill_DirForget(t *testing.T) {
	requirePrereqs(t)
	makeArgs := func(lab *crashLab, ctx *scenarioCtx) []string {
		return []string{"dir-forget", ctx.extra["lost"].(string)}
	}
	probe := func(lab *crashLab, ctx *scenarioCtx, ck *checker, spec pointSpec) string {
		commits := ctx.extra["_db_commits"].(int)
		return probeForget(lab, ck, ctx, boolPtr(commits >= 1))
	}
	sweep(t, "sigkill_dir_forget", setupForget, makeArgs, probe, nil)
}

func TestSigkill_Rebalance(t *testing.T) {
	requirePrereqs(t)
	makeArgs := func(lab *crashLab, ctx *scenarioCtx) []string {
		m := ctx.model
		return []string{"rebalance", m.id, m.stores[0], ctx.spares[0]}
	}
	probe := func(lab *crashLab, ctx *scenarioCtx, ck *checker, spec pointSpec) string {
		m := ctx.model
		commits := ctx.extra["_db_commits"].(int)
		// "after" points additionally try to redirect the transition to the other spare first
		// catalog transactions of rebalance: 1 transition+freeze, 2 staged, 3 cutover decision, ...
		return probeRebalance(lab, ck, []*dirModel{m}, m, m.stores[0], ctx.spares[0], ctx.spares[1],
			spec.When == "after", boolPtr(commits >= 3))
	}
	sweep(t, "sigkill_rebalance", setupBasic, makeArgs, probe, nil)
}

func TestSigkill_GetOutputIsAtomic(t *testing.T) {
	requirePrereqs(t)
	makeArgs := func(lab *crashLab, ctx *scenarioCtx) []string {
		out := filepath.Join(lab.root, "out", "final.bin")
		ctx.extra["out"] = out
		ctx.extra["snap"] = lab.storesSnapshot()
		return []string{"get", ctx.model.id, "b.bin", out}
	}
	probe := func(lab *crashLab, ctx *scenarioCtx, ck *checker, spec pointSpec) string {
		m := ctx.model
		want := m.files["b.bin"]
		out := ctx.extra["out"].(string)
		snap := ctx.extra["snap"].(map[string]map[string]testutil.TreeEntry)
		if pathExists(out) {
			data, err := os.ReadFile(out)
			ck.expect(err == nil && bytes.Equal(data, want), "get_output_partial", err)
			_ = os.Remove(out)
		}
		outDir := filepath.Dir(out)
		entries, _ := os.ReadDir(outDir)
		var tmp []string
		for _, e := range entries {
			if strings.Contains(e.Name(), ".okdisk-") {
				tmp = append(tmp, e.Name())
			}
		}
		if len(tmp) > 0 {
			ck.notes = append(ck.notes, fmt.Sprintf("temp left next to OUTPUTFILE: %d", len(tmp)))
			for _, n := range tmp {
				tp := filepath.Join(outDir, n)
				data, err := os.ReadFile(tp)
				ck.expect(err == nil && bytes.HasPrefix(want, data), "get_temp_not_prefix", n)
				_ = os.Remove(tp)
			}
		}
		ck.expect(equalStoreSnapshots(lab.storesSnapshot(), snap), "read_changed_stores", "")
		verifyAll(lab, ck, []*dirModel{m}, nil, true, "final")
		if len(tmp) > 0 {
			return "temp_left"
		}
		return "clean"
	}
	sweep(t, "sigkill_get", setupBasic, makeArgs, probe, nil)
}

// ----------------------------------------------------------------------------------------------
// 3. DB lost + in-doubt write: partial candidate, then all-store rebuild -> promote -> repair
// ----------------------------------------------------------------------------------------------

var dblessStages = []string{"rebuild_partial", "promote_partial", "rebuild_full", "promote_full", "repair"}

func setupDbless(lab *crashLab) *scenarioCtx {
	ctx := setupBasic(lab)
	m := ctx.model
	dData := []byte("decided but only on one replica")
	ctx.extra["d_data"] = dData
	r := lab.runOpts(runOpts{env: map[string]string{"OKDISK_CRASH": "after_commit_store:1"}},
		"put", m.id, "d.txt", lab.infile(dData), "kd")
	if r.RC != crashExit {
		panic(fmt.Sprintf("setup crash not hit: %s", r))
	}
	// the authoritative DB is lost; keep the old one aside (never used again)
	if err := os.Rename(lab.state, lab.state+".lost"); err != nil {
		panic(err)
	}
	state2 := filepath.Join(lab.root, "state2")
	ctx.extra["state2"] = state2
	lab.alias[state2] = "STATE2"
	lagging := lab.ids[m.stores[1]]
	ahead := lab.ids[m.stores[0]]
	ctx.extra["lagging"] = lagging
	ctx.extra["ahead"] = ahead
	ctx.extra["partial_paths"] = []string{lagging, lab.paths[2]}
	candP := filepath.Join(lab.root, "cand-partial.db")
	candF := filepath.Join(lab.root, "cand-full.db")
	ctx.extra["cand_p"] = candP
	ctx.extra["cand_f"] = candF
	lab.alias[candP] = "CAND_P"
	lab.alias[candF] = "CAND_F"
	return ctx
}

func dblessArgs(lab *crashLab, ctx *scenarioCtx, stage string) []string {
	m := ctx.model
	switch stage {
	case "rebuild_partial":
		return append([]string{"rebuild", ctx.extra["cand_p"].(string)}, ctx.extra["partial_paths"].([]string)...)
	case "promote_partial":
		return []string{"promote", ctx.extra["cand_p"].(string)}
	case "rebuild_full":
		return append([]string{"rebuild", ctx.extra["cand_f"].(string)}, lab.paths...)
	case "promote_full":
		return []string{"promote", ctx.extra["cand_f"].(string)}
	case "repair":
		return []string{"repair", m.id}
	default:
		panic("unknown stage: " + stage)
	}
}

func dblessState(ctx *scenarioCtx, stage string) *string {
	if strings.HasPrefix(stage, "rebuild") {
		return strPtr("")
	}
	return strPtr(ctx.extra["state2"].(string))
}

func dblessStage(lab *crashLab, ck *checker, ctx *scenarioCtx, stage string) {
	m := ctx.model
	G := m.gen
	s2 := strPtr(ctx.extra["state2"].(string))
	switch stage {
	case "rebuild_partial":
		snap := lab.storesSnapshot()
		r := lab.runOpts(runOpts{state: strPtr("")}, dblessArgs(lab, ctx, stage)...)
		ck.expect(equalStoreSnapshots(lab.storesSnapshot(), snap), "rebuild_changed_stores", "")
		if ck.expect(r.RC == 0, "rebuild_failed", r) {
			dirs := testutil.Slice(r.Doc, "dirs")
			d, _ := dirs[0].(map[string]any)
			ck.expect(testutil.Str(d, "state") == "partial" && testutil.Bool(d, "latest_unknown") && !testutil.Bool(r.Doc, "complete"),
				"partial_candidate_claims_latest", d)
			ck.expect(testutil.Int(d, "generation") == G, "partial_candidate_generation", d)
		}
	case "promote_partial":
		r := lab.runOpts(runOpts{state: s2}, dblessArgs(lab, ctx, stage)...)
		ck.expect(r.RC == 0, "promote_failed", r)
		checkPartialState(lab, ck, ctx)
	case "rebuild_full":
		snap := lab.storesSnapshot()
		r := lab.runOpts(runOpts{state: strPtr("")}, dblessArgs(lab, ctx, stage)...)
		ck.expect(equalStoreSnapshots(lab.storesSnapshot(), snap), "rebuild_changed_stores", "")
		if ck.expect(r.RC == 0, "rebuild_failed", r) {
			dirs := testutil.Slice(r.Doc, "dirs")
			d, _ := dirs[0].(map[string]any)
			ck.expect(testutil.Str(d, "state") == "needs_repair" && testutil.Int(d, "generation") == G+1, "full_candidate_wrong", d)
		}
	case "promote_full":
		r := lab.runOpts(runOpts{state: s2}, dblessArgs(lab, ctx, stage)...)
		ck.expect(r.RC == 0, "promote_failed", r)
	case "repair":
		r := lab.runOpts(runOpts{state: s2}, dblessArgs(lab, ctx, stage)...)
		ck.expect(r.RC == 0 && testutil.Bool(r.Doc, "complete"), "repair_failed", r)
	}
}

func checkPartialState(lab *crashLab, ck *checker, ctx *scenarioCtx) {
	m := ctx.model
	s2 := strPtr(ctx.extra["state2"].(string))
	st, d := lab.statusDir(m.id, s2)
	if !ck.expect(d != nil && testutil.Str(d, "state") == "partial" && testutil.Bool(d, "latest_unknown") && !testutil.Bool(d, "writable"),
		"partial_state_wrong", st) {
		return
	}
	for p, v := range m.files {
		r, data := lab.get(m.id, p, s2, nil)
		if v == nil {
			ck.expect(r.Error() == "not_found", "partial_tombstone_resurrected", r)
		} else {
			ck.expect(r.RC == 0 && bytes.Equal(data, v) && testutil.Bool(r.Doc, "latest_unknown"), "partial_read_wrong", r)
		}
	}
	r, _ := lab.get(m.id, "d.txt", s2, nil)
	ck.expect(r.Error() == "not_found", "partial_shows_unverified_generation", r)
	snap := lab.storesSnapshot()
	w := lab.runOpts(runOpts{state: s2}, "put", m.id, "x", lab.infile([]byte("x")))
	ck.expect(w.Error() == "read_only", "partial_accepts_write", w)
	w = lab.runOpts(runOpts{state: s2}, "delete", m.id, "a.txt")
	ck.expect(w.Error() == "read_only", "partial_accepts_delete", w)
	w = lab.runOpts(runOpts{state: s2}, "repair", m.id)
	ck.expect(w.RC != 0, "partial_accepts_repair", w)
	ck.expect(equalStoreSnapshots(lab.storesSnapshot(), snap), "refused_write_changed_stores", "")
}

func dblessFinish(lab *crashLab, ck *checker, ctx *scenarioCtx) {
	m := ctx.model
	s2 := strPtr(ctx.extra["state2"].(string))
	G := m.gen
	dData := ctx.extra["d_data"].([]byte)
	r := lab.runOpts(runOpts{state: s2}, "put", m.id, "d.txt", lab.infile(dData), "kd")
	if ck.expect(r.RC == 0, "retry_failed", r) {
		ck.expect(testutil.Bool(r.Doc, "replayed") && testutil.Int(r.Doc, "generation") == G+1, "retry_after_rebuild_not_replayed", r)
	}
	m.ack(G+1, "put", "d.txt", dData)
	verifyAll(lab, ck, []*dirModel{m}, s2, true, "final")
	data := []byte("new write after recovery")
	r = lab.runOpts(runOpts{state: s2}, "put", m.id, "e.txt", lab.infile(data), "ke")
	if ck.expect(r.RC == 0, "write_after_recovery_failed", r) {
		m.ack(testutil.Int(r.Doc, "generation"), "put", "e.txt", data)
	}
	verifyAll(lab, ck, []*dirModel{m}, s2, true, "after_new_write")
}

func inspectCandidateDB(cand string) (bool, string) {
	db, err := testutil.OpenSQLiteRO(cand)
	if err != nil {
		return false, err.Error()
	}
	defer db.Close()
	rows, err := db.Query("PRAGMA integrity_check")
	if err != nil || len(rows) == 0 || len(rows[0]) == 0 {
		return false, fmt.Sprintf("integrity_check err=%v", err)
	}
	ok := fmt.Sprint(rows[0][0]) == "ok"
	krows, err := db.Query("SELECT value FROM meta WHERE key='kind'")
	if err != nil {
		return false, err.Error()
	}
	kind := ""
	if len(krows) > 0 && len(krows[0]) > 0 {
		kind = fmt.Sprint(krows[0][0])
	}
	return ok, kind
}

func afterStageCrash(lab *crashLab, ck *checker, ctx *scenarioCtx, stage string) string {
	m := ctx.model
	s2 := strPtr(ctx.extra["state2"].(string))
	outcome := "retried"
	stageIdx := slices.Index(dblessStages, stage)

	if strings.HasPrefix(stage, "rebuild") {
		cand := ctx.extra["cand_f"].(string)
		if stage == "rebuild_partial" {
			cand = ctx.extra["cand_p"].(string)
		}
		if pathExists(cand) {
			ok, kind := inspectCandidateDB(cand)
			ck.expect(ok && kind == "candidate", "partial_candidate_published", kind)
			_ = os.Rename(cand, cand+".crashed")
			outcome = "candidate_published"
		}
		base := filepath.Base(cand)
		entries, _ := os.ReadDir(lab.root)
		var left []string
		for _, e := range entries {
			n := e.Name()
			if strings.HasPrefix(n, base) && n != base && !strings.HasSuffix(n, ".crashed") {
				left = append(left, n)
			}
		}
		if len(left) > 0 {
			ck.notes = append(ck.notes, fmt.Sprintf("rebuild leftovers: %v", left))
			if outcome == "retried" {
				outcome = "leftover_temp"
			}
		}
	} else {
		sdoc := readonlyProbe(lab, ck, s2)
		if sdoc != nil {
			d := dirByID(sdoc, m.id)
			switch stage {
			case "promote_partial":
				ck.expect(d == nil || testutil.Str(d, "state") == "partial", "promote_crash_wrong_state", d)
				if d != nil {
					outcome = "installed"
				} else {
					outcome = "not_installed"
				}
			case "promote_full":
				dState := testutil.Str(d, "state")
				ck.expect(d != nil && (dState == "partial" || (dState == "needs_repair" && testutil.Int(d, "generation") == m.gen+1)),
					"promote_crash_wrong_state", d)
				if d != nil && dState == "needs_repair" {
					outcome = "installed"
				} else {
					outcome = "not_installed"
				}
			default:
				dState := testutil.Str(d, "state")
				ck.expect(d != nil && (dState == "needs_repair" || dState == "ok"), "repair_crash_wrong_state", d)
				if d != nil {
					outcome = dState
				} else {
					outcome = "?"
				}
			}
			if d != nil && testutil.Str(d, "state") != "ok" {
				snap := lab.storesSnapshot()
				w := lab.runOpts(runOpts{state: s2}, "put", m.id, "x", lab.infile([]byte("x")))
				ck.expect(w.RC != 0, "write_not_fenced", w)
				ck.expect(equalStoreSnapshots(lab.storesSnapshot(), snap), "refused_write_changed_stores", "")
			}
			if d != nil && testutil.Str(d, "state") == "partial" {
				checkPartialState(lab, ck, ctx)
			}
		}
		if stage == "promote_full" && outcome == "installed" {
			// already installed: re-promoting the same candidate is allowed or refused, never harmful
			r := lab.runOpts(runOpts{state: s2}, "promote", ctx.extra["cand_f"].(string))
			note := "ok"
			if r.RC != 0 {
				note = r.Error()
			}
			ck.notes = append(ck.notes, "re-promote -> "+note)
			for _, st := range dblessStages[stageIdx+1:] {
				dblessStage(lab, ck, ctx, st)
			}
			dblessFinish(lab, ck, ctx)
			return outcome
		}
	}
	for _, st := range dblessStages[stageIdx:] {
		dblessStage(lab, ck, ctx, st)
	}
	dblessFinish(lab, ck, ctx)
	return outcome
}

func TestDbless_RecoveryWithoutCrash(t *testing.T) {
	requireCLI(t)
	checkScenarioFilter(t, "dbless_clean")
	lab := mustNewCrashLab(4)
	defer lab.cleanup()
	ck := newChecker("dbless/clean")
	ctx := setupDbless(lab)
	for _, stage := range dblessStages {
		dblessStage(lab, ck, ctx, stage)
	}
	dblessFinish(lab, ck, ctx)
	recordReport("dbless_clean", map[string]any{"violations": ck.v})
	if len(ck.v) > 0 {
		t.Fatal(summarize(ck.v, 60))
	}
}

func TestDbless_NamedPromoteFailpoint(t *testing.T) {
	requireCLI(t)
	checkScenarioFilter(t, "dbless_named")
	points := []pointSpec{
		{ID: "promote_partial/promote_before_rename", Stage: "promote_partial"},
		{ID: "promote_full/promote_before_rename", Stage: "promote_full"},
	}
	trial := func(spec pointSpec, ck *checker) string {
		lab := mustNewCrashLab(4)
		defer lab.cleanup()
		ctx := setupDbless(lab)
		for _, stage := range dblessStages {
			if stage == spec.Stage {
				r := lab.runOpts(runOpts{
					state: dblessState(ctx, stage),
					env:   map[string]string{"OKDISK_CRASH": "promote_before_rename"},
				}, dblessArgs(lab, ctx, stage)...)
				ck.expect(r.RC == crashExit, "failpoint_not_hit", r)
				return afterStageCrash(lab, ck, ctx, stage)
			}
			dblessStage(lab, ck, ctx, stage)
		}
		return "error"
	}
	runPoints(t, "dbless_named", points, trial, nil)
}

func dblessStageSweep(t *testing.T, stage string) {
	t.Helper()
	stageIdx := slices.Index(dblessStages, stage)
	setup := func(lab *crashLab) *scenarioCtx {
		ctx := setupDbless(lab)
		ck := newChecker("setup")
		for _, st := range dblessStages[:stageIdx] {
			dblessStage(lab, ck, ctx, st)
		}
		if len(ck.v) > 0 {
			panic(fmt.Sprintf("setup stages failed: %+v", ck.v))
		}
		return ctx
	}
	sweep(
		t,
		"dbless_"+stage,
		setup,
		func(lab *crashLab, ctx *scenarioCtx) []string { return dblessArgs(lab, ctx, stage) },
		func(lab *crashLab, ctx *scenarioCtx, ck *checker, spec pointSpec) string {
			return afterStageCrash(lab, ck, ctx, stage)
		},
		func(lab *crashLab, ctx *scenarioCtx) *string { return dblessState(ctx, stage) },
	)
}

func TestSigkill_DblessRebuildPartial(t *testing.T) {
	requirePrereqs(t)
	dblessStageSweep(t, "rebuild_partial")
}

func TestSigkill_DblessPromotePartial(t *testing.T) {
	requirePrereqs(t)
	dblessStageSweep(t, "promote_partial")
}

func TestSigkill_DblessRebuildFull(t *testing.T) {
	requirePrereqs(t)
	dblessStageSweep(t, "rebuild_full")
}

func TestSigkill_DblessPromoteFull(t *testing.T) {
	requirePrereqs(t)
	dblessStageSweep(t, "promote_full")
}

func TestSigkill_DblessRepair(t *testing.T) {
	requirePrereqs(t)
	dblessStageSweep(t, "repair")
}

func TestSigkill_PromotePartialThenPromoteOtherCandidate(t *testing.T) {
	requirePrereqs(t)
	setup := func(lab *crashLab) *scenarioCtx {
		ctx := setupDbless(lab)
		ck := newChecker("setup")
		dblessStage(lab, ck, ctx, "rebuild_partial")
		dblessStage(lab, ck, ctx, "rebuild_full")
		if len(ck.v) > 0 {
			panic(fmt.Sprintf("setup failed: %+v", ck.v))
		}
		return ctx
	}
	probe := func(lab *crashLab, ctx *scenarioCtx, ck *checker, spec pointSpec) string {
		s2Dir := ctx.extra["state2"].(string)
		s2 := strPtr(s2Dir)
		var left []string
		if isDir(s2Dir) {
			entries, _ := os.ReadDir(s2Dir)
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), "okdisk.db.promote") {
					left = append(left, e.Name())
				}
			}
			sort.Strings(left)
		}
		if len(left) > 0 {
			ck.notes = append(ck.notes, fmt.Sprintf("left in STATE: %v", left))
		}
		candF := ctx.extra["cand_f"].(string)
		r := lab.runOpts(runOpts{state: s2}, "promote", candF)
		ck.expect(r.RC == 0, "promote_after_crashed_promote_refused", r)
		if r.RC != 0 {
			r = lab.runOpts(runOpts{state: s2}, "promote", candF)
			ck.expect(r.RC == 0, "promote_retry_failed", r)
		}
		_, d := lab.statusDir(ctx.model.id, s2)
		ck.expect(d != nil && testutil.Str(d, "state") == "needs_repair" && testutil.Int(d, "generation") == ctx.model.gen+1,
			"hybrid_or_wrong_candidate_installed", d)
		dblessStage(lab, ck, ctx, "repair")
		dblessFinish(lab, ck, ctx)
		for _, n := range left {
			if strings.HasSuffix(n, "-journal") {
				return "stale_journal_left"
			}
		}
		if len(left) > 0 {
			return "stale_copy_left"
		}
		return "clean"
	}
	sweep(
		t,
		"dbless_promote_other_candidate",
		setup,
		func(lab *crashLab, ctx *scenarioCtx) []string { return []string{"promote", ctx.extra["cand_p"].(string)} },
		probe,
		func(lab *crashLab, ctx *scenarioCtx) *string { return strPtr(ctx.extra["state2"].(string)) },
	)
}

// ----------------------------------------------------------------------------------------------
// MinimalReproTest: smallest reproduction of the read-availability finding (CRASH.md, F1)
// ----------------------------------------------------------------------------------------------

func TestMinimalRepro_ReadOnlyCommandsAfterKillInsideFinalizeTransaction(t *testing.T) {
	requirePrereqs(t)
	checkScenarioFilter(t, "minimal_repro_F1")
	lab := mustNewCrashLab(4)
	defer lab.cleanup()
	ck := newChecker("minimal/finalize-journal")

	ctx := setupBasic(lab)
	m := ctx.model
	args := []string{"put", m.id, "n.txt", lab.infile([]byte("n")), "kn"}

	// calibrate on this lab's twin: find the finalize transaction's journal sync
	twin := mustNewCrashLab(4)
	tctx := setupBasic(twin)
	_, labels := twin.trace([]string{"put", tctx.model.id, "n.txt", twin.infile([]byte("n")), "kn"}, nil)
	twin.cleanup()

	var syncs []int
	for i, l := range labels {
		if l == "fdatasync <STATE>/okdisk.db-journal" {
			syncs = append(syncs, i+1)
		}
	}
	if len(syncs) == 0 {
		t.Fatalf("no fdatasync <STATE>/okdisk.db-journal in calibration trace: %v", labels)
	}
	k := syncs[len(syncs)-1] // last journal sync: finalize transaction (decision already durable)
	r, _ := lab.crash(args, k, "after", nil)
	ck.expect(r.Killed && r.Signal == syscall.SIGKILL, "not_killed_at_point", r)
	ck.notes = append(ck.notes, fmt.Sprintf("killed after event %d: %s", k, labels[k-1]))
	ck.expect(pathExists(filepath.Join(lab.state, "okdisk.db-journal")), "no_hot_journal", "")

	out := filepath.Join(lab.root, "out", "a")
	for _, cmd := range [][]string{
		{"status"},
		{"list", m.id},
		{"get", m.id, "a.txt", out},
		{"preflight", m.id},
		{"check"},
	} {
		r := lab.run(cmd...)
		ck.expect((r.RC == 0 || r.RC == 5) && (r.Error() == "" || r.Error() == "in_doubt"),
			"readonly_refused_after_crash(hot_journal)",
			fmt.Sprintf("%s -> rc %d %s: %s", cmd[0], r.RC, r.Error(), testutil.Str(r.Doc, "message")))
		_ = os.Remove(out)
	}
	// nothing acknowledged is lost: one read-write open recovers, the decision rolls forward
	rep := lab.run("repair", m.id)
	ck.expect(rep.RC == 0 && testutil.Bool(rep.Doc, "resolved_in_doubt"), "repair_failed", rep)
	r = lab.run(args[0], args[1], args[2], lab.infile([]byte("n")), "kn")
	ck.expect(r.RC == 0 && testutil.Bool(r.Doc, "replayed"), "retry_not_replayed", r)
	m.ack(testutil.Int(r.Doc, "generation"), "put", "n.txt", []byte("n"))
	verifyAll(lab, ck, []*dirModel{m}, nil, true, "final")

	recordReport("minimal_repro_F1", map[string]any{
		"point":      ck.point,
		"notes":      ck.notes,
		"violations": ck.v,
	})
	if len(ck.v) > 0 {
		t.Fatal(summarize(ck.v, 60))
	}
}

// ----------------------------------------------------------------------------------------------
// 4. seeded acknowledged history across many interrupted mutations in one catalog
// ----------------------------------------------------------------------------------------------

func TestAcknowledgedHistory_UnderInterruptions(t *testing.T) {
	requirePrereqs(t)
	checkScenarioFilter(t, "acknowledged_history")
	seed := cfgSeed()
	historySteps := cfgHistorySteps()
	rng := rand.New(rand.NewSource(seed))
	lab := mustNewCrashLab(4)
	defer lab.cleanup()

	var allViolations []violation
	var steps []map[string]any

	lab.alias[lab.state] = "STATE"
	for i := 0; i < 4; i++ {
		lab.register(i, "")
	}
	var models []*dirModel
	for _, spec := range []struct {
		name string
		r    string
	}{{"docs", "2"}, {"triple", "3"}} {
		d := lab.ok("mkdir", spec.name, spec.r)
		models = append(models, newDirModel(testutil.Str(d, "id"), spec.name, testutil.StringSlice(d, "stores")))
	}

	pickKind := func() string {
		// weights [4, 3, 2, 1, 1] -> put_new, overwrite, delete, rebalance, lost_ack
		w := rng.Intn(11)
		switch {
		case w < 4:
			return "put_new"
		case w < 7:
			return "overwrite"
		case w < 9:
			return "delete"
		case w < 10:
			return "rebalance"
		default:
			return "lost_ack"
		}
	}
	sizes := []int{0, 1, 100, 5000, 70000}
	letters := []string{"a", "b", "c"}
	whenChoices := []string{"before", "after"}

	n := 0
	for step := 0; step < historySteps; step++ {
		m := models[rng.Intn(len(models))]
		var live []string
		for p, v := range m.files {
			if v != nil {
				live = append(live, p)
			}
		}
		sort.Strings(live)
		kind := pickKind()
		if (kind == "overwrite" || kind == "delete") && len(live) == 0 {
			kind = "put_new"
		}
		when := whenChoices[rng.Intn(len(whenChoices))]
		maxK := 130
		if kind == "rebalance" {
			maxK = 260
		}
		k := rng.Intn(maxK) + 1
		ck := newChecker(fmt.Sprintf("history#%d:%s/%s@%d:%s", step, m.name, kind, k, when))
		outcome := "error"

		func() {
			defer func() {
				if rec := recover(); rec != nil {
					ck.expect(false, "exception", fmt.Sprintf("%v\n%s", rec, string(debug.Stack())))
				}
			}()
			if kind == "rebalance" {
				curStores := slices.Clone(m.stores)
				sort.Slice(curStores, func(i, j int) bool { return lab.ids[curStores[i]] < lab.ids[curStores[j]] })
				old := curStores[rng.Intn(len(curStores))]
				var cands []string
				for sid := range lab.ids {
					if !slices.Contains(m.stores, sid) {
						cands = append(cands, sid)
					}
				}
				sort.Slice(cands, func(i, j int) bool { return lab.ids[cands[i]] < lab.ids[cands[j]] })
				if len(cands) == 0 {
					outcome = "skipped"
					return
				}
				newStore := cands[rng.Intn(len(cands))]
				spare := newStore
				for _, s := range cands {
					if s != newStore {
						spare = s
						break
					}
				}
				r, got := lab.crash([]string{"rebalance", m.id, old, newStore}, k, when, nil)
				if r.RC == 0 {
					m.stores = testutil.StringSlice(r.Doc, "stores")
					m.epoch++
					m.gen = testutil.Int(r.Doc, "generation")
					outcome = "acknowledged"
					verifyAll(lab, ck, models, nil, true, "final")
				} else {
					ck.expect(r.Killed && r.Signal == syscall.SIGKILL, "unexpected_exit", r)
					outcome = probeRebalance(lab, ck, models, m, old, newStore, spare, false,
						boolPtr(completedDBCommits(got, len(got), when) >= 3))
				}
			} else {
				n++
				var op mutOp
				if kind == "delete" {
					op = mutOp{kind: "delete", path: live[rng.Intn(len(live))], data: nil, key: ""}
				} else {
					var path string
					if kind == "overwrite" {
						path = live[rng.Intn(len(live))]
					} else {
						path = fmt.Sprintf("f%03d/%s", n, letters[rng.Intn(len(letters))])
					}
					sz := sizes[rng.Intn(len(sizes))]
					data := make([]byte, sz)
					_, _ = rng.Read(data)
					op = mutOp{kind: "put", path: path, data: data, key: fmt.Sprintf("h%04d", n)}
				}
				var args []string
				if op.kind == "put" {
					args = []string{"put", m.id, op.path, lab.infile(op.data), op.key}
				} else {
					args = []string{"delete", m.id, op.path}
				}
				if kind == "lost_ack" {
					r := lab.run(args...)
					ck.expect(r.RC == 0, "op_failed", r)
					r2 := lab.run(args[0], args[1], args[2], lab.infile(op.data), op.key)
					ck.expect(r2.RC == 0 && testutil.Bool(r2.Doc, "replayed") &&
						testutil.Int(r2.Doc, "generation") == testutil.Int(r.Doc, "generation"),
						"lost_ack_retry_not_replayed", r2)
					m.ack(testutil.Int(r.Doc, "generation"), "put", op.path, op.data)
					outcome = "replayed"
					verifyAll(lab, ck, models, nil, true, "final")
				} else {
					r, got := lab.crash(args, k, when, nil)
					if r.RC == 0 {
						m.ack(testutil.Int(r.Doc, "generation"), op.kind, op.path, op.data)
						outcome = "acknowledged"
						verifyAll(lab, ck, models, nil, true, "final")
					} else {
						ck.expect(r.Killed && r.Signal == syscall.SIGKILL, "unexpected_exit", r)
						outcome = probeMutation(lab, ck, models, m, op,
							boolPtr(completedDBCommits(got, len(got), when) >= 1))
					}
				}
			}
		}()

		steps = append(steps, map[string]any{
			"id":         ck.point,
			"outcome":    outcome,
			"violations": ck.codes(),
		})
		allViolations = append(allViolations, ck.v...)
	}

	// end: every acknowledged version survives a DB-less rebuild from all stores
	ck := newChecker("history#final-rebuild")
	cand := filepath.Join(lab.root, "cand-history.db")
	r := lab.runOpts(runOpts{state: strPtr("")}, append([]string{"rebuild", cand}, lab.paths...)...)
	if ck.expect(r.RC == 0 && testutil.Bool(r.Doc, "complete"), "final_rebuild_failed", r) {
		fresh := strPtr(filepath.Join(lab.root, "state-fresh"))
		r = lab.runOpts(runOpts{state: fresh}, "promote", cand)
		if ck.expect(r.RC == 0, "final_promote_failed", r) {
			verifyAll(lab, ck, models, fresh, true, "rebuilt")
		}
	}
	allViolations = append(allViolations, ck.v...)

	counts := make(map[string]int)
	for _, s := range steps {
		o := s["outcome"].(string)
		counts[o]++
	}
	vcSet := make(map[string]struct{})
	for _, v := range allViolations {
		vcSet[v.Code] = struct{}{}
	}
	vclasses := make([]string, 0, len(vcSet))
	for k := range vcSet {
		vclasses = append(vclasses, k)
	}
	sort.Strings(vclasses)

	recordReport("acknowledged_history", map[string]any{
		"seed":              seed,
		"steps":             steps,
		"outcomes":          counts,
		"violations":        len(allViolations),
		"violation_classes": vclasses,
	})
	t.Logf("[acknowledged_history] seed %d, %d steps, outcomes %v, %d violation(s)", seed, len(steps), counts, len(allViolations))
	if len(allViolations) > 0 {
		t.Fatal(summarize(allViolations, 60))
	}
}

// ----------------------------------------------------------------------------------------------
// 5. daemon + child: kill the process group, the daemon only, or the child only
// ----------------------------------------------------------------------------------------------

func pgrpMembers(pgid int) []int {
	var out []int
	if isDir("/proc") {
		entries, err := os.ReadDir("/proc")
		if err != nil {
			return out
		}
		for _, e := range entries {
			pid, err := strconv.Atoi(e.Name())
			if err != nil {
				continue
			}
			raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "stat"))
			if err != nil {
				continue
			}
			s := string(raw)
			idx := strings.LastIndexByte(s, ')')
			if idx < 0 {
				continue
			}
			fields := strings.Fields(s[idx+1:])
			if len(fields) >= 3 && fields[0] != "Z" {
				if p, err := strconv.Atoi(fields[2]); err == nil && p == pgid {
					out = append(out, pid)
				}
			}
		}
		return out
	}

	// macOS fallback via ps
	raw, _ := exec.Command("/bin/ps", "-eo", "pid=,pgid=,stat=").Output()
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		p, err2 := strconv.Atoi(fields[1])
		if err1 == nil && err2 == nil && p == pgid && !strings.HasPrefix(fields[2], "Z") {
			out = append(out, pid)
		}
	}
	return out
}

func pidAlive(pid int) bool {
	if isDir("/proc") {
		raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			return false
		}
		s := string(raw)
		idx := strings.LastIndexByte(s, ')')
		if idx < 0 {
			return false
		}
		fields := strings.Fields(s[idx+1:])
		return len(fields) > 0 && fields[0] != "Z"
	}
	raw, err := exec.Command("/bin/ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return false
	}
	st := strings.TrimSpace(string(raw))
	return st != "" && !strings.HasPrefix(st, "Z")
}

func waitUntil(timeout time.Duration, what string, cond func() bool) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	if cond() {
		return
	}
	panic("timed out waiting for " + what)
}

type daemonProc struct {
	cmd     *exec.Cmd
	done    chan struct{}
	waitErr error
}

func (p *daemonProc) exited() bool {
	if p == nil || p.done == nil {
		return true
	}
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *daemonProc) waitTimeout(timeout time.Duration) bool {
	select {
	case <-p.done:
		return true
	case <-time.After(timeout):
		return false
	}
}

func (p *daemonProc) killedBy(sig syscall.Signal) bool {
	if p.waitErr == nil {
		return false
	}
	var ee *exec.ExitError
	if errors.As(p.waitErr, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return ws.Signal() == sig
		}
	}
	return false
}

type crashDaemon struct {
	lab        *crashLab
	svc        string
	ctl        string
	wrapper    string
	adminPort  int
	userPort   int
	proc       *daemonProc
	pgid       int
	listenerOn bool
	pause      string
	release    string
}

func newCrashDaemon(t *testing.T, lab *crashLab) *crashDaemon {
	t.Helper()
	shim, err := testutil.BuildCrashShim()
	if err != nil {
		panic(err)
	}
	d := &crashDaemon{
		lab:       lab,
		svc:       filepath.Join(lab.root, "service"),
		ctl:       filepath.Join(lab.root, "shim-ctl"),
		wrapper:   filepath.Join(lab.root, "okdiskctl-wrapper"),
		adminPort: testutil.FreePort(t),
		userPort:  testutil.FreePort(t),
	}
	script := fmt.Sprintf("#!/bin/sh\n"+
		"# test-only: arm the crash shim for exactly one 'put' child, then exec the real CLI\n"+
		"if [ \"$3\" = put ] && mv -f '%s' '%s.taken' 2>/dev/null; then\n"+
		"  . '%s.taken'\n"+
		"  export LD_PRELOAD='%s' OKDCS_AT OKDCS_WHEN OKDCS_PAUSE_FILE OKDCS_RELEASE_FILE OKDCS_LOG\n"+
		"fi\n"+
		"exec '%s' \"$@\"\n", d.ctl, d.ctl, d.ctl, shim, testutil.CLIPath())
	if err := os.WriteFile(d.wrapper, []byte(script), 0o700); err != nil {
		panic(err)
	}
	return d
}

func (d *crashDaemon) start() {
	logPath := filepath.Join(d.lab.root, "daemon.log")
	logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		panic(err)
	}
	cmd := exec.Command(
		testutil.DaemonPath(),
		"--state", d.lab.state,
		"--cli", d.wrapper,
		"--service-dir", d.svc,
		"--admin-port", strconv.Itoa(d.adminPort),
		"--disk-reserve", "0",
		"--log-level", "WARNING",
		"--cli-timeout", "60",
	)
	cmd.Stdout = logf
	cmd.Stderr = logf
	cmd.Stdin = nil
	cmd.Env = envMapToSlice(d.lab.baseEnv())
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		_ = logf.Close()
		panic(err)
	}
	_ = logf.Close()
	dp := &daemonProc{cmd: cmd, done: make(chan struct{})}
	go func() {
		dp.waitErr = cmd.Wait()
		close(dp.done)
	}()
	d.proc = dp
	d.pgid = cmd.Process.Pid

	connectableOrDie := func(port int) bool {
		if d.proc.exited() {
			logBytes, _ := os.ReadFile(logPath)
			tail := string(logBytes)
			if len(tail) > 800 {
				tail = tail[len(tail)-800:]
			}
			panic("daemon exited: " + tail)
		}
		return testutil.Connectable(port)
	}

	waitUntil(30*time.Second, "admin port", func() bool { return connectableOrDie(d.adminPort) })
	if !d.listenerOn {
		st, obj := d.admin("PUT", "/api/listener", map[string]any{
			"enabled":          true,
			"host":             "127.0.0.1",
			"port":             d.userPort,
			"max_upload_bytes": 1 << 20,
		})
		if st != 200 {
			panic(fmt.Sprintf("enable listener failed: st=%d obj=%v", st, obj))
		}
		d.listenerOn = true
	}
	waitUntil(30*time.Second, "user port", func() bool { return connectableOrDie(d.userPort) })
}

func (d *crashDaemon) admin(method, path string, body any) (int, map[string]any) {
	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	client := &http.Client{Timeout: 30 * time.Second, Transport: tr}
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			panic(err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", d.adminPort, path), reader)
	if err != nil {
		panic(err)
	}
	req.Header.Set("X-OKDisk-Admin", "1")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		panic(err)
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		panic(err)
	}
	var doc map[string]any
	_ = json.Unmarshal(payload, &doc)
	return resp.StatusCode, doc
}

func (d *crashDaemon) repair(did string) map[string]any {
	st, job := d.admin("POST", "/api/repair", map[string]any{"dir": did})
	if st != 200 && st != 201 && st != 202 {
		panic(fmt.Sprintf("POST /api/repair failed: st=%d job=%v", st, job))
	}
	jid := testutil.Str(job, "id")
	if jid == "" {
		jid = testutil.Str(testutil.Map(job, "job"), "id")
	}
	var finalJob map[string]any
	waitUntil(30*time.Second, "repair job", func() bool {
		_, j := d.admin("GET", "/api/jobs/"+jid, nil)
		if testutil.Str(j, "state") != "running" {
			finalJob = j
			return true
		}
		return false
	})
	return finalJob
}

func (d *crashDaemon) user(method, path string, body []byte, headers map[string]string, timeout time.Duration) (int, []byte, error) {
	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	client := &http.Client{Timeout: timeout, Transport: tr}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", d.userPort, path), reader)
	if err != nil {
		return 0, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return resp.StatusCode, data, err
}

func (d *crashDaemon) arm(k int, when string) {
	d.pause = filepath.Join(d.lab.root, fmt.Sprintf("paused-%d", d.lab.nseq()))
	d.release = d.pause + ".release"
	content := fmt.Sprintf("OKDCS_AT=%d\nOKDCS_WHEN=%s\nOKDCS_PAUSE_FILE='%s'\nOKDCS_RELEASE_FILE='%s'\nOKDCS_LOG='%s'\n",
		k, when, d.pause, d.release, filepath.Join(d.lab.root, "logs", "daemon-child"))
	if err := os.WriteFile(d.ctl+".tmp", []byte(content), 0o600); err != nil {
		panic(err)
	}
	if err := os.Rename(d.ctl+".tmp", d.ctl); err != nil {
		panic(err)
	}
}

func (d *crashDaemon) stop() {
	if d.proc != nil && !d.proc.exited() {
		_ = syscall.Kill(-d.pgid, syscall.SIGKILL)
		_ = d.proc.waitTimeout(10 * time.Second)
	}
	if d.pgid > 0 {
		for _, pid := range pgrpMembers(d.pgid) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

func findLabelEvent(t *testing.T, labels []string, pattern string, nth int) int {
	t.Helper()
	re := regexp.MustCompile(pattern)
	var hits []int
	for i, l := range labels {
		if re.MatchString(l) {
			hits = append(hits, i+1)
		}
	}
	if len(hits) < nth {
		t.Fatalf("no event matching %q (nth=%d, found=%d)", pattern, nth, len(hits))
	}
	return hits[nth-1]
}

func TestDaemonCrash_DaemonAndChildKills(t *testing.T) {
	requirePrereqs(t)
	requireDaemon(t)
	checkScenarioFilter(t, "daemon")

	setupDaemonLab := func(lab *crashLab) *scenarioCtx {
		ctx := setupBasic(lab)
		ctx.extra["data"] = bytesRange(251, 97)
		return ctx
	}

	labels := calibrate(
		t,
		setupDaemonLab,
		func(lab *crashLab, ctx *scenarioCtx) []string {
			return []string{"put", ctx.model.id, "up.bin", lab.infile(ctx.extra["data"].([]byte)), "kup"}
		},
		nil,
	)

	type namedPt struct {
		name string
		k    int
	}
	pts := []namedPt{
		{"object_payload", findLabelEvent(t, labels, `^write <A0>/tmp/`, 1)},
		{"prepare_link", findLabelEvent(t, labels, `^linkat .*/prepare/`, 1)},
		{"decision_txn_journal", findLabelEvent(t, labels, `^fdatasync <STATE>/okdisk\.db-journal$`, 1)},
		{"commit_on_second_store", findLabelEvent(t, labels, `^linkat <A1>/tmp/.* -> <A1>/dirs/.*/commits/`, 1)},
		{"finalize_txn_db_write", findLabelEvent(t, labels, `^pwrite <STATE>/okdisk\.db$`, 4)},
		{"finalize_journal_delete", len(labels)},
	}

	var points []pointSpec
	for _, mode := range []string{"group", "daemon_only", "child_only"} {
		for _, pt := range pts {
			points = append(points, pointSpec{
				ID:    fmt.Sprintf("%s/%s@%d", mode, pt.name, pt.k),
				Mode:  mode,
				K:     pt.k,
				Label: labels[pt.k-1],
			})
		}
	}

	scenario := func(spec pointSpec, ck *checker) string {
		lab := mustNewCrashLab(4)
		var dm *crashDaemon
		defer func() {
			if dm != nil {
				dm.stop()
			}
			lab.cleanup()
		}()
		outcome := "error"
		ctx := setupDaemonLab(lab)
		m := ctx.model
		data := ctx.extra["data"].([]byte)
		dm = newCrashDaemon(t, lab)
		dm.start()

		fpath := fmt.Sprintf("/v1/dirs/%s/files/up.bin", m.id)
		when := "pause"
		if spec.Mode == "daemon_only" {
			when = "hold"
		}
		dm.arm(spec.K, when)

		type clientRes struct {
			hasResp bool
			status  int
			body    []byte
			err     error
		}
		ch := make(chan clientRes, 1)
		go func() {
			st, body, err := dm.user("PUT", fpath, data, map[string]string{"Idempotency-Key": "kup"}, 60*time.Second)
			if err != nil {
				ch <- clientRes{err: err}
			} else {
				ch <- clientRes{hasResp: true, status: st, body: body}
			}
		}()

		waitUntil(30*time.Second, fmt.Sprintf("child parked at boundary %d", spec.K), func() bool {
			return pathExists(dm.pause)
		})
		pauseRaw, err := os.ReadFile(dm.pause)
		if err != nil {
			panic(err)
		}
		pFields := strings.Fields(string(pauseRaw))
		child, _ := strconv.Atoi(pFields[0])
		parkedAt, _ := strconv.Atoi(pFields[1])

		// hard guards before any signal: the parked process is the daemon's child, in its group,
		// parked at exactly the calibrated boundary
		got := lab.readTrace(filepath.Join(lab.root, "logs", "daemon-child"))
		childPGID, pgErr := syscall.Getpgid(child)
		inGroup := pgErr == nil && childPGID == dm.pgid && child != dm.proc.cmd.Process.Pid
		atPoint := parkedAt == spec.K && slices.Equal(got, labels[:spec.K])
		ck.expect(inGroup, "child_not_in_daemon_group", child)
		ck.expect(atPoint, "child_trace_diverged_from_calibration",
			fmt.Sprintf("parked at %d, first difference at %d", parkedAt, firstDiffIdx(got, labels)))
		if !(inGroup && atPoint) {
			return "aborted"
		}

		switch spec.Mode {
		case "group":
			_ = syscall.Kill(-dm.pgid, syscall.SIGKILL)
			_ = dm.proc.waitTimeout(10 * time.Second)
			waitUntil(30*time.Second, "process group gone", func() bool { return len(pgrpMembers(dm.pgid)) == 0 })
		case "daemon_only":
			_ = syscall.Kill(dm.proc.cmd.Process.Pid, syscall.SIGKILL)
			_ = dm.proc.waitTimeout(10 * time.Second)
			ck.expect(dm.proc.killedBy(syscall.SIGKILL), "daemon_not_killed", dm.proc.waitErr)
			ck.expect(pidAlive(child), "child_died_with_daemon", "")
			// handshake: the daemon is confirmed dead, now let the child run on
			if err := os.WriteFile(dm.release, nil, 0o600); err != nil {
				panic(err)
			}
			waitUntil(30*time.Second, "orphaned child exit", func() bool { return !pidAlive(child) })
		case "child_only":
			_ = syscall.Kill(child, syscall.SIGKILL)
		}

		var res clientRes
		select {
		case res = <-ch:
		case <-time.After(60 * time.Second):
			panic("timed out waiting for client goroutine")
		}
		if spec.Mode == "child_only" {
			ck.expect(!dm.proc.exited(), "daemon_died_with_child", "")
			ck.expect(res.hasResp && res.status >= 500, "killed_child_reported_success", res)
		} else {
			ck.expect(!res.hasResp, "response_after_daemon_death", res)
		}

		// independent store view right after the crash
		G := m.gen
		heads := make(map[string]int)
		evidence := false
		for _, sid := range m.stores {
			recs, _ := readChain(lab.ids[sid], m.id)
			heads[sid] = len(recs)
			if len(recs) == G+1 {
				evidence = true
			}
		}
		if spec.Mode == "daemon_only" {
			allFull := true
			for _, h := range heads {
				if h != G+1 {
					allFull = false
					break
				}
			}
			ck.expect(allFull, "orphan_child_did_not_finish", heads)
		}

		// fresh CLI reads before anything read-write touches the catalog
		sdoc := readonlyProbe(lab, ck, nil)
		if sdoc != nil {
			for p, v := range m.files {
				checkRead(lab, ck, m.id, p, v, "acknowledged_read_wrong", nil)
			}
		}
		if spec.Mode != "child_only" {
			dm.proc = nil
			dm.start()
		}

		// reads through the (restarted) daemon
		for p, v := range m.files {
			st, body, err := dm.user("GET", fmt.Sprintf("/v1/dirs/%s/files/%s", m.id, p), nil, nil, 60*time.Second)
			if err != nil {
				ck.expect(false, "daemon_acknowledged_read_wrong", fmt.Sprintf("%s -> err %v", p, err))
				continue
			}
			if v == nil {
				ck.expect(st == 404, "daemon_tombstone_read", st)
			} else {
				snip := body
				if len(snip) > 120 {
					snip = snip[:120]
				}
				ck.expect(st == 200 && bytes.Equal(body, v), "daemon_acknowledged_read_wrong", fmt.Sprintf("%s -> %d %q", p, st, snip))
			}
		}

		// client retry with the same key
		st, body, err := dm.user("PUT", fpath, data, map[string]string{"Idempotency-Key": "kup"}, 60*time.Second)
		if err != nil {
			ck.expect(false, "daemon_retry_failed", err)
			return "error"
		}
		first := st
		if st != 200 && st != 201 && st != 503 {
			snip := body
			if len(snip) > 200 {
				snip = snip[:200]
			}
			ck.expect(false, "daemon_retry_refused", fmt.Sprintf("%d %q", st, snip))
			st = 503
		}
		if st == 503 {
			job := dm.repair(m.id)
			jState := testutil.Str(job, "state")
			ck.expect(jState == "done" || jState == "succeeded" || jState == "ok" || jState == "finished", "daemon_repair_failed", job)
			st, body, err = dm.user("PUT", fpath, data, map[string]string{"Idempotency-Key": "kup"}, 60*time.Second)
			if err != nil {
				ck.expect(false, "daemon_retry_failed", err)
				return "error"
			}
		}
		snip := body
		if len(snip) > 300 {
			snip = snip[:300]
		}
		if ck.expect(st == 200 || st == 201, "daemon_retry_failed", fmt.Sprintf("%d %q", st, snip)) {
			var doc map[string]any
			_ = json.Unmarshal(body, &doc)
			ck.expect(testutil.Int(doc, "generation") == G+1, "daemon_retry_duplicate_generation", doc)
			if evidence {
				ck.expect(testutil.Bool(doc, "replayed"), "decision_rolled_back", doc)
			}
			if testutil.Bool(doc, "replayed") {
				outcome = "replayed"
			} else {
				outcome = "applied_on_retry"
			}
			if first == 503 {
				outcome = "in_doubt_repaired_" + outcome
			} else if first != 200 && first != 201 {
				outcome = "operator_repaired_" + outcome
			}
		}
		m.ack(G+1, "put", "up.bin", data)
		st, body, err = dm.user("GET", fpath, nil, nil, 60*time.Second)
		ck.expect(err == nil && st == 200 && bytes.Equal(body, data), "daemon_read_after_retry", st)
		dm.stop()
		dm = nil
		verifyAll(lab, ck, []*dirModel{m}, nil, true, "final")
		return outcome
	}

	runPoints(t, "daemon", points, scenario, nil)
}
