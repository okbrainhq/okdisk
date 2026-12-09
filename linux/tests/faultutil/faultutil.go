package faultutil

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"okdisk/tests/testutil"
)

// Strict returns true unless DFAULT_STRICT=0.
func Strict() bool {
	return os.Getenv("DFAULT_STRICT") != "0"
}

var (
	evidenceMu sync.Mutex
	evidence   []map[string]any
)

// RecordEvidence appends a test evidence entry and writes DFAULT_EVIDENCE if configured.
func RecordEvidence(ev map[string]any) {
	evidenceMu.Lock()
	defer evidenceMu.Unlock()
	evidence = append(evidence, ev)
}

// FlushEvidence writes collected evidence JSONL to DFAULT_EVIDENCE (exclusive create) if set.
func FlushEvidence() error {
	path := os.Getenv("DFAULT_EVIDENCE")
	if path == "" {
		return nil
	}
	evidenceMu.Lock()
	defer evidenceMu.Unlock()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	for _, e := range evidence {
		b, err := json.Marshal(e)
		if err != nil {
			return err
		}
		if _, err := f.Write(append(b, '\n')); err != nil {
			return err
		}
	}
	return nil
}

// FaultSpec maps keys (lowercase, e.g. "prefix", "op", "match", "errno", "bytes", "skip", "count", "fds", "dryrun")
// to DFAULT_<KEY> environment variables for durability_fault_shim.c.
type FaultSpec map[string]string

// RunOpts configures a Rig.Run call.
type RunOpts struct {
	State     *string           // nil -> r.State; "" -> omit --state
	ExtraEnv  map[string]string // extra environment variables
	ExpectOK  bool              // require ok == true
	ExpectErr []string          // require ok == false && error in ExpectErr
	Fault     FaultSpec         // LD_PRELOAD fault injection spec
}

// Rig manages one disposable fault-test root (stores s0..sN, STATE, inputs, outputs, fault log).
type Rig struct {
	T      *testing.T
	Root   string
	State  string
	Paths  []string
	IDs    []string
	CLI    string
	FLog   string
	seq    atomic.Int64
	Exp    map[string]map[string][]byte
	EvStep []map[string]any
}

// NewRig creates a disposable fault-test Rig with nstores store dirs.
func NewRig(t *testing.T, nstores int) *Rig {
	t.Helper()
	cli := testutil.CLIPath()
	if !testutil.IsExecutable(cli) {
		if Strict() {
			t.Fatalf("okdiskctl not built: %s", cli)
		}
		t.Skipf("okdiskctl not built: %s", cli)
	}
	if os.Geteuid() == 0 {
		if Strict() {
			t.Fatalf("refusing to run as root")
		}
		t.Skip("refusing to run as root")
	}
	root, err := testutil.RealTempDir("okdisk-dfault-")
	if err != nil {
		t.Fatalf("RealTempDir: %v", err)
	}
	r := &Rig{
		T:     t,
		Root:  root,
		State: filepath.Join(root, "state"),
		CLI:   cli,
		FLog:  filepath.Join(root, "fault.log"),
		Exp:   make(map[string]map[string][]byte),
	}
	for i := 0; i < nstores; i++ {
		p := filepath.Join(root, fmt.Sprintf("s%d", i))
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
		r.Paths = append(r.Paths, p)
	}
	t.Cleanup(func() {
		RecordEvidence(map[string]any{
			"test":  t.Name(),
			"steps": r.EvStep,
		})
		r.Cleanup()
	})
	return r
}

// Cleanup restores permissions and removes r.Root.
func (r *Rig) Cleanup() {
	if r.Root == "" {
		return
	}
	testutil.ChmodTree(r.Root)
	_ = os.RemoveAll(r.Root)
}

// Reset recreates r.Root fresh with the same number of stores (used by sub-cases in loops).
func (r *Rig) Reset(nstores int) {
	r.T.Helper()
	r.Cleanup()
	root, err := testutil.RealTempDir("okdisk-dfault-")
	if err != nil {
		r.T.Fatalf("RealTempDir: %v", err)
	}
	r.Root = root
	r.State = filepath.Join(root, "state")
	r.FLog = filepath.Join(root, "fault.log")
	r.Paths = nil
	r.IDs = nil
	r.Exp = make(map[string]map[string][]byte)
	for i := 0; i < nstores; i++ {
		p := filepath.Join(root, fmt.Sprintf("s%d", i))
		if err := os.Mkdir(p, 0o700); err != nil {
			r.T.Fatalf("mkdir %s: %v", p, err)
		}
		r.Paths = append(r.Paths, p)
	}
}

func (r *Rig) Evidence(kv map[string]any) {
	r.EvStep = append(r.EvStep, kv)
}

// Run invokes okdiskctl with optional LD_PRELOAD fault injection.
func (r *Rig) Run(opts RunOpts, args ...string) map[string]any {
	r.T.Helper()
	envMap := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			if strings.HasPrefix(k, "OKDISK_") || strings.HasPrefix(k, "DFAULT_") || k == "LD_PRELOAD" {
				continue
			}
			envMap[k] = v
		}
	}
	envMap["OKDISK_LOCK_TIMEOUT_MS"] = "5000"
	if len(opts.Fault) > 0 {
		so, err := testutil.BuildFaultShim()
		if err != nil {
			if Strict() {
				r.T.Fatalf("fault shim unavailable: %v", err)
			}
			r.T.Skipf("fault shim unavailable: %v", err)
		}
		envMap["LD_PRELOAD"] = so
		envMap["DFAULT_LOG"] = r.FLog
		for k, v := range opts.Fault {
			envMap["DFAULT_"+strings.ToUpper(k)] = v
		}
	}
	for k, v := range opts.ExtraEnv {
		envMap[k] = v
	}
	env := make([]string, 0, len(envMap))
	for k, v := range envMap {
		env = append(env, k+"="+v)
	}

	st := r.State
	if opts.State != nil {
		st = *opts.State
	}
	var argv []string
	if st != "" {
		argv = append(argv, "--state", st)
	}
	argv = append(argv, args...)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.CLI, argv...)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()

	rc := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			rc = ee.ExitCode()
		} else {
			r.T.Fatalf("okdiskctl %v failed to execute: %v (stderr=%q)", args, err, stderr.String())
		}
	}

	var lines []string
	for _, l := range strings.Split(stdout.String(), "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) != 1 {
		r.T.Fatalf("one JSON line expected for %v: rc=%d out=%q err=%q", args, rc, stdout.String(), stderr.String())
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &doc); err != nil {
		r.T.Fatalf("invalid JSON for %v: %v (%q)", args, err, lines[0])
	}
	okVal, _ := doc["ok"].(bool)
	if okVal != (rc == 0) {
		r.T.Fatalf("doc[ok]=%v != (rc==0, rc=%d) for %v: %v", okVal, rc, args, doc)
	}
	if opts.ExpectOK && !okVal {
		r.T.Fatalf("expected ok for %v, got %v", args, doc)
	}
	if len(opts.ExpectErr) > 0 {
		if okVal {
			r.T.Fatalf("expected error in %v for %v, got ok: %v", opts.ExpectErr, args, doc)
		}
		got := testutil.Str(doc, "error")
		matched := false
		for _, want := range opts.ExpectErr {
			if got == want {
				matched = true
				break
			}
		}
		if !matched {
			r.T.Fatalf("expected error in %v for %v, got %q: %v", opts.ExpectErr, args, got, doc)
		}
	}
	return doc
}

// RunRaw runs okdiskctl and returns exit code + raw stdout/stderr (for crash/exit-code checks).
func (r *Rig) RunRaw(opts RunOpts, args ...string) (int, string, string) {
	r.T.Helper()
	envMap := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			if strings.HasPrefix(k, "OKDISK_") || strings.HasPrefix(k, "DFAULT_") || k == "LD_PRELOAD" {
				continue
			}
			envMap[k] = v
		}
	}
	envMap["OKDISK_LOCK_TIMEOUT_MS"] = "5000"
	if len(opts.Fault) > 0 {
		so, err := testutil.BuildFaultShim()
		if err != nil {
			if Strict() {
				r.T.Fatalf("fault shim unavailable: %v", err)
			}
			r.T.Skipf("fault shim unavailable: %v", err)
		}
		envMap["LD_PRELOAD"] = so
		envMap["DFAULT_LOG"] = r.FLog
		for k, v := range opts.Fault {
			envMap["DFAULT_"+strings.ToUpper(k)] = v
		}
	}
	for k, v := range opts.ExtraEnv {
		envMap[k] = v
	}
	env := make([]string, 0, len(envMap))
	for k, v := range envMap {
		env = append(env, k+"="+v)
	}
	st := r.State
	if opts.State != nil {
		st = *opts.State
	}
	var argv []string
	if st != "" {
		argv = append(argv, "--state", st)
	}
	argv = append(argv, args...)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.CLI, argv...)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	rc := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			rc = ee.ExitCode()
		} else {
			r.T.Fatalf("exec %v: %v", args, err)
		}
	}
	return rc, stdout.String(), stderr.String()
}

func (r *Rig) OK(args ...string) map[string]any {
	r.T.Helper()
	return r.Run(RunOpts{ExpectOK: true}, args...)
}

func (r *Rig) OKOpts(opts RunOpts, args ...string) map[string]any {
	r.T.Helper()
	opts.ExpectOK = true
	return r.Run(opts, args...)
}

func (r *Rig) FaultLines(reset bool) []string {
	raw, err := os.ReadFile(r.FLog)
	var lines []string
	if err == nil {
		for _, l := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
			if l != "" {
				lines = append(lines, l)
			}
		}
	}
	if reset {
		_ = os.Remove(r.FLog)
	}
	return lines
}

func (r *Rig) AssertFired(minimum int) []string {
	r.T.Helper()
	lines := r.FaultLines(true)
	if len(lines) < minimum {
		r.T.Fatalf("the injected fault never fired (got %d lines, want >= %d)", len(lines), minimum)
	}
	sample := lines
	if len(sample) > 6 {
		sample = sample[:6]
	}
	r.Evidence(map[string]any{"fault_fired": sample, "fault_count": len(lines)})
	return lines
}

func (r *Rig) RegisterAll() []string {
	r.T.Helper()
	r.IDs = make([]string, len(r.Paths))
	for i, p := range r.Paths {
		r.IDs[i] = testutil.Str(r.OK("register", p), "id")
	}
	return r.IDs
}

func (r *Rig) PathOf(sid string) string {
	r.T.Helper()
	for i, id := range r.IDs {
		if id == sid {
			return r.Paths[i]
		}
	}
	r.T.Fatalf("store id %q not found in %v", sid, r.IDs)
	return ""
}

func (r *Rig) Inp(data []byte) string {
	r.T.Helper()
	n := r.seq.Add(1)
	p := filepath.Join(r.Root, fmt.Sprintf("in-%d", n))
	if err := os.WriteFile(p, data, 0o600); err != nil {
		r.T.Fatalf("write input %s: %v", p, err)
	}
	return p
}

func (r *Rig) Put(d, path string, data []byte, key string, opts RunOpts) map[string]any {
	r.T.Helper()
	args := []string{"put", d, path, r.Inp(data)}
	if key != "" {
		args = append(args, key)
	}
	return r.Run(opts, args...)
}

func (r *Rig) OutPath() string {
	r.T.Helper()
	n := r.seq.Add(1)
	od := filepath.Join(r.Root, "out")
	if err := os.MkdirAll(od, 0o700); err != nil {
		r.T.Fatalf("mkdir %s: %v", od, err)
	}
	return filepath.Join(od, fmt.Sprintf("o-%d", n))
}

func (r *Rig) Get(d, path string, opts RunOpts, out ...string) (map[string]any, []byte) {
	r.T.Helper()
	o := ""
	if len(out) > 0 && out[0] != "" {
		o = out[0]
	} else {
		o = r.OutPath()
	}
	doc := r.Run(opts, "get", d, path, o)
	var data []byte
	if testutil.Bool(doc, "ok") {
		var err error
		data, err = os.ReadFile(o)
		if err != nil {
			r.T.Fatalf("read get output %s: %v", o, err)
		}
		_ = os.Remove(o)
	}
	return doc, data
}

func (r *Rig) DirStat(d string, state ...string) map[string]any {
	r.T.Helper()
	var opts RunOpts
	if len(state) > 0 && state[0] != "" {
		s := state[0]
		opts.State = &s
	}
	st := r.OKOpts(opts, "status")
	for _, x := range testutil.Slice(st, "dirs") {
		m, _ := x.(map[string]any)
		if testutil.Str(m, "id") == d {
			return m
		}
	}
	r.T.Fatalf("dir %q not found in status: %v", d, st)
	return nil
}

func (r *Rig) Members(d string, state ...string) []string {
	r.T.Helper()
	return testutil.StringSlice(r.DirStat(d, state...), "stores")
}

func (r *Rig) Obj(storePath, digest string) string {
	return filepath.Join(storePath, "objects", digest[:2], digest)
}

func (r *Rig) Flip(path string, offset *int) {
	r.T.Helper()
	if err := os.Chmod(path, 0o600); err != nil {
		r.T.Fatalf("chmod %s: %v", path, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		r.T.Fatalf("read %s: %v", path, err)
	}
	off := len(data) / 2
	if offset != nil {
		if *offset < 0 {
			off = len(data) + *offset
		} else {
			off = *offset
		}
	}
	data[off] ^= 0x01
	if err := os.WriteFile(path, data, 0o600); err != nil {
		r.T.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chmod(path, 0o400); err != nil {
		r.T.Fatalf("chmod ro %s: %v", path, err)
	}
}

func (r *Rig) Hide(p string) {
	r.T.Helper()
	if err := os.Rename(p, p+".hidden"); err != nil {
		r.T.Fatalf("hide %s: %v", p, err)
	}
}

func (r *Rig) Unhide(p string) {
	r.T.Helper()
	if err := os.Rename(p+".hidden", p); err != nil {
		r.T.Fatalf("unhide %s: %v", p, err)
	}
}

func (r *Rig) SnapshotStore(p, name string) string {
	r.T.Helper()
	dst := filepath.Join(r.Root, "snap-"+name)
	if err := testutil.CopyTree(p, dst); err != nil {
		r.T.Fatalf("SnapshotStore(%s): %v", p, err)
	}
	return dst
}

func (r *Rig) RestoreContents(dst, src string) {
	r.T.Helper()
	if err := testutil.RestoreDirContents(dst, src); err != nil {
		r.T.Fatalf("RestoreContents(%s, %s): %v", dst, src, err)
	}
}

func (r *Rig) StoresTree(paths ...string) map[string]map[string]testutil.TreeEntry {
	r.T.Helper()
	if len(paths) == 0 {
		paths = r.Paths
	}
	out := make(map[string]map[string]testutil.TreeEntry, len(paths))
	for _, p := range paths {
		snap, err := testutil.TreeSnapshot(p)
		if err != nil {
			r.T.Fatalf("TreeSnapshot(%s): %v", p, err)
		}
		out[p] = snap
	}
	return out
}

func EqualStoresTree(a, b map[string]map[string]testutil.TreeEntry) bool {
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

func (r *Rig) Rebuild(paths []string, opts RunOpts) (string, map[string]any) {
	r.T.Helper()
	n := r.seq.Add(1)
	cand := filepath.Join(r.Root, fmt.Sprintf("cand-%d.db", n))
	empty := ""
	opts.State = &empty
	args := append([]string{"rebuild", cand}, paths...)
	return cand, r.Run(opts, args...)
}

func (r *Rig) FreshState() string {
	n := r.seq.Add(1)
	return filepath.Join(r.Root, fmt.Sprintf("fresh-state-%d", n))
}

func (r *Rig) SetupDir(replicas int, name string, files map[string][]byte) string {
	r.T.Helper()
	if len(r.IDs) == 0 {
		r.RegisterAll()
	}
	if name == "" {
		name = "docs"
	}
	d := testutil.Str(r.OK("mkdir", name, fmt.Sprintf("%d", replicas)), "id")
	if files == nil {
		files = map[string][]byte{
			"small.txt": []byte("alpha\n"),
			"big.bin":   testutil.Blob("big", 300*1024+17),
			"dir/empty": []byte{},
		}
	}
	r.Exp[d] = make(map[string][]byte)
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := files[k]
		r.OK("put", d, k, r.Inp(v))
		r.Exp[d][k] = v
	}
	return d
}

func (r *Rig) PutOK(d, path string, data []byte, key ...string) map[string]any {
	r.T.Helper()
	k := ""
	if len(key) > 0 {
		k = key[0]
	}
	doc := r.Put(d, path, data, k, RunOpts{ExpectOK: true})
	if testutil.Str(doc, "sha256") != testutil.SHA256Hex(data) {
		r.T.Fatalf("put %s sha256 mismatch: got %s want %s", path, testutil.Str(doc, "sha256"), testutil.SHA256Hex(data))
	}
	if r.Exp[d] == nil {
		r.Exp[d] = make(map[string][]byte)
	}
	r.Exp[d][path] = data
	return doc
}

func (r *Rig) DeleteOK(d, path string) map[string]any {
	r.T.Helper()
	doc := r.OK("delete", d, path)
	delete(r.Exp[d], path)
	return doc
}

func (r *Rig) Verify(d string, state string, allowDegraded bool, latestUnknown bool) map[string]any {
	r.T.Helper()
	var opts RunOpts
	if state != "" {
		opts.State = &state
	}
	lst := r.OKOpts(opts, "list", d)
	listed := make(map[string]string)
	for _, raw := range testutil.Slice(lst, "files") {
		m, _ := raw.(map[string]any)
		listed[testutil.Str(m, "path")] = testutil.Str(m, "sha256")
	}
	want := make(map[string]string, len(r.Exp[d]))
	for k, v := range r.Exp[d] {
		want[k] = testutil.SHA256Hex(v)
	}
	if len(listed) != len(want) {
		r.T.Fatalf("list does not match expectation: got %v want %v", listed, want)
	}
	for k, w := range want {
		if listed[k] != w {
			r.T.Fatalf("list mismatch for %s: got %q want %q", k, listed[k], w)
		}
	}
	if testutil.Bool(lst, "latest_unknown") != latestUnknown {
		r.T.Fatalf("list latest_unknown=%v want %v: %v", testutil.Bool(lst, "latest_unknown"), latestUnknown, lst)
	}
	for k, v := range r.Exp[d] {
		doc, data := r.Get(d, k, opts)
		if !testutil.Bool(doc, "ok") {
			r.T.Fatalf("get %s failed: %v", k, doc)
		}
		if !bytes.Equal(data, v) {
			r.T.Fatalf("get %s returned wrong bytes (len %d vs %d)", k, len(data), len(v))
		}
		if testutil.Str(doc, "sha256") != testutil.SHA256Hex(v) {
			r.T.Fatalf("get %s sha256 mismatch: %v", k, doc)
		}
		if !allowDegraded && testutil.Bool(doc, "degraded") {
			r.T.Fatalf("unexpected degraded read for %s: %v", k, doc)
		}
	}
	return lst
}

func (r *Rig) VerifyOnStores(d string, state ...string) {
	r.T.Helper()
	for _, sid := range r.Members(d, state...) {
		sp := r.PathOf(sid)
		for k, v := range r.Exp[d] {
			p := r.Obj(sp, testutil.SHA256Hex(v))
			data, err := os.ReadFile(p)
			if err != nil {
				r.T.Fatalf("store %s lacks object of %s (%s): %v", sid, k, p, err)
			}
			if testutil.SHA256Hex(data) != testutil.SHA256Hex(v) {
				r.T.Fatalf("store %s object of %s is not exact", sid, k)
			}
		}
	}
}

func (r *Rig) CheckHealthy(state string, healthy bool) map[string]any {
	r.T.Helper()
	var opts RunOpts
	if state != "" {
		opts.State = &state
	}
	doc := r.OKOpts(opts, "check")
	if testutil.Bool(doc, "healthy") != healthy {
		r.T.Fatalf("check healthy=%v want %v: %v", testutil.Bool(doc, "healthy"), healthy, doc)
	}
	return doc
}

func (r *Rig) FreshRecovery(paths []string, wantState string, repair bool) string {
	r.T.Helper()
	if len(paths) == 0 {
		paths = r.Paths
	}
	if wantState == "" {
		wantState = "ok"
	}
	cand, rb := r.Rebuild(paths, RunOpts{ExpectOK: true})
	states := make(map[string]string)
	for _, raw := range testutil.Slice(rb, "dirs") {
		m, _ := raw.(map[string]any)
		states[testutil.Str(m, "id")] = testutil.Str(m, "state")
	}
	for d := range r.Exp {
		if states[d] != wantState {
			r.T.Fatalf("rebuild dir %s state=%q want %q: %v", d, states[d], wantState, rb)
		}
	}
	st := r.FreshState()
	r.OKOpts(RunOpts{State: &st}, "promote", cand)
	if repair {
		for d := range r.Exp {
			r.OKOpts(RunOpts{State: &st}, "repair", d)
		}
	}
	for d := range r.Exp {
		r.Verify(d, st, false, wantState == "partial")
	}
	if wantState == "ok" {
		r.CheckHealthy(st, true)
	}
	vals := make([]string, 0, len(states))
	for _, v := range states {
		vals = append(vals, v)
	}
	sort.Strings(vals)
	r.Evidence(map[string]any{"fresh_recovery": wantState, "dirs": vals})
	return st
}
