package testutil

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
	"sync/atomic"
	"testing"
	"time"
)

// Env manages a disposable core test workspace (stores, state, CLI execution).
type Env struct {
	T      *testing.T
	Root   string
	State  string
	Paths  []string
	IDs    []string
	CLI    string
	outSeq atomic.Int64
}

// RunOpts customizes a CLI invocation on Env.
type RunOpts struct {
	State      *string           // nil -> e.State; pointer to "" -> omit --state
	ExtraEnv   map[string]string // extra environment variables
	ExpectOK   bool              // require ok == true
	ExpectErr  string            // require ok == false && error == ExpectErr
	Timeout    time.Duration     // default 60s
	AllowCrash bool              // return (CrashExit, nil) if process exits with 86
}

// NewEnv creates a disposable test root with nstores store directories and registers cleanup.
func NewEnv(t *testing.T, nstores int) *Env {
	t.Helper()
	root, err := RealTempDir("okdisk-core-test-")
	if err != nil {
		t.Fatalf("RealTempDir: %v", err)
	}
	e := &Env{
		T:     t,
		Root:  root,
		State: filepath.Join(root, "state"),
		CLI:   CLIPath(),
	}
	for i := 0; i < nstores; i++ {
		e.AddStoreDir(fmt.Sprintf("s%d", i))
	}
	t.Cleanup(e.Cleanup)
	return e
}

// AddStoreDir creates a new store directory inside the test root and appends it to e.Paths.
func (e *Env) AddStoreDir(name string) string {
	e.T.Helper()
	p := filepath.Join(e.Root, name)
	if err := os.Mkdir(p, 0o700); err != nil {
		e.T.Fatalf("mkdir %s: %v", p, err)
	}
	e.Paths = append(e.Paths, p)
	return p
}

// Cleanup restores permissions and deletes the temporary root.
func (e *Env) Cleanup() {
	if e.Root == "" {
		return
	}
	ChmodTree(e.Root)
	_ = os.RemoveAll(e.Root)
}

func (e *Env) buildEnv(extra map[string]string) []string {
	envMap := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			switch k {
			case "OKDISK_CRASH", "OKDISK_FAIL", "OKDISK_FAIL_STORE", "OKDISK_TEST_HOLD_LOCK_MS":
				continue
			}
			envMap[k] = v
		}
	}
	if _, ok := envMap["OKDISK_LOCK_TIMEOUT_MS"]; !ok {
		envMap["OKDISK_LOCK_TIMEOUT_MS"] = "5000"
	}
	for k, v := range extra {
		envMap[k] = v
	}
	out := make([]string, 0, len(envMap))
	for k, v := range envMap {
		out = append(out, k+"="+v)
	}
	return out
}

// Run executes okdiskctl with options and checks the single-line JSON contract.
func (e *Env) Run(opts RunOpts, args ...string) (int, map[string]any) {
	e.T.Helper()
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = 60 * time.Second
	}
	st := e.State
	if opts.State != nil {
		st = *opts.State
	}
	var argv []string
	if st != "" {
		argv = append(argv, "--state", st)
	}
	argv = append(argv, args...)

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, e.CLI, argv...)
	cmd.Env = e.buildEnv(opts.ExtraEnv)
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
			e.T.Fatalf("okdiskctl %v failed to run: %v (stderr=%q)", args, err, stderr.String())
		}
	}
	if rc == CrashExit {
		return rc, nil
	}

	var lines []string
	for _, l := range strings.Split(stdout.String(), "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) != 1 {
		e.T.Fatalf("stdout must be exactly one JSON line for %v: rc=%d stdout=%q stderr=%q",
			args, rc, stdout.String(), stderr.String())
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &doc); err != nil {
		e.T.Fatalf("invalid JSON from %v: %v (raw=%q)", args, err, lines[0])
	}
	okVal, hasOK := doc["ok"].(bool)
	if !hasOK {
		e.T.Fatalf("missing bool 'ok' in %v: %v", args, doc)
	}
	if okVal != (rc == 0) {
		e.T.Fatalf("doc[ok]=%v disagrees with rc=%d for %v: %v", okVal, rc, args, doc)
	}
	if !okVal {
		if !HasKey(doc, "error") || !HasKey(doc, "message") {
			e.T.Fatalf("error doc missing error/message for %v: %v", args, doc)
		}
	}
	if opts.ExpectOK && !okVal {
		e.T.Fatalf("expected ok for %v, got %v (stderr=%q)", args, doc, stderr.String())
	}
	if opts.ExpectErr != "" {
		if okVal {
			e.T.Fatalf("expected error %q for %v, got ok: %v", opts.ExpectErr, args, doc)
		}
		if Str(doc, "error") != opts.ExpectErr {
			e.T.Fatalf("expected error %q for %v, got %q: %v", opts.ExpectErr, args, Str(doc, "error"), doc)
		}
	}
	return rc, doc
}

func (e *Env) OK(args ...string) map[string]any {
	e.T.Helper()
	_, doc := e.Run(RunOpts{ExpectOK: true}, args...)
	return doc
}

func (e *Env) OKState(state string, args ...string) map[string]any {
	e.T.Helper()
	_, doc := e.Run(RunOpts{State: &state, ExpectOK: true}, args...)
	return doc
}

func (e *Env) Err(code string, args ...string) map[string]any {
	e.T.Helper()
	_, doc := e.Run(RunOpts{ExpectErr: code}, args...)
	return doc
}

func (e *Env) ErrState(state, code string, args ...string) map[string]any {
	e.T.Helper()
	_, doc := e.Run(RunOpts{State: &state, ExpectErr: code}, args...)
	return doc
}

func (e *Env) RegisterAll() []string {
	e.T.Helper()
	e.IDs = make([]string, len(e.Paths))
	for i, p := range e.Paths {
		e.IDs[i] = Str(e.OK("register", p), "id")
	}
	return e.IDs
}

func (e *Env) Mkdir(name string, r int) map[string]any {
	e.T.Helper()
	return e.OK("mkdir", name, fmt.Sprintf("%d", r))
}

func (e *Env) Write(name string, data []byte) string {
	e.T.Helper()
	p := filepath.Join(e.Root, "in-"+strings.ReplaceAll(name, "/", "_"))
	if err := os.WriteFile(p, data, 0o600); err != nil {
		e.T.Fatalf("Write(%s): %v", p, err)
	}
	return p
}

func (e *Env) Put(d, path string, data []byte, key string, opts RunOpts) (int, map[string]any) {
	e.T.Helper()
	args := []string{"put", d, path, e.Write(path, data)}
	if key != "" {
		args = append(args, key)
	}
	return e.Run(opts, args...)
}

func (e *Env) PutOK(d, path string, data []byte, key ...string) map[string]any {
	e.T.Helper()
	k := ""
	if len(key) > 0 {
		k = key[0]
	}
	_, doc := e.Put(d, path, data, k, RunOpts{ExpectOK: true})
	return doc
}

func (e *Env) Get(d, path string, opts RunOpts) (int, map[string]any, []byte) {
	e.T.Helper()
	out := filepath.Join(e.Root, fmt.Sprintf("out-%d-%d", time.Now().UnixNano(), e.outSeq.Add(1)))
	rc, doc := e.Run(opts, "get", d, path, out)
	var data []byte
	if rc == 0 {
		var err error
		data, err = os.ReadFile(out)
		if err != nil {
			e.T.Fatalf("read get output %s: %v", out, err)
		}
		_ = os.Remove(out)
	}
	return rc, doc, data
}

func (e *Env) StorePath(sid string) string {
	e.T.Helper()
	for _, p := range e.Paths {
		raw, err := os.ReadFile(filepath.Join(p, "okdisk-store.json"))
		if err != nil {
			continue
		}
		var doc map[string]any
		if json.Unmarshal(raw, &doc) == nil && Str(doc, "store_id") == sid {
			return p
		}
	}
	e.T.Fatalf("store id %q not found among %v", sid, e.Paths)
	return ""
}

func (e *Env) DirStatus(d string, state ...string) map[string]any {
	e.T.Helper()
	var st map[string]any
	if len(state) > 0 {
		st = e.OKState(state[0], "status")
	} else {
		st = e.OK("status")
	}
	for _, x := range Slice(st, "dirs") {
		m, _ := x.(map[string]any)
		if Str(m, "id") == d {
			return m
		}
	}
	e.T.Fatalf("dir %q not found in status: %v", d, st)
	return nil
}

func (e *Env) ObjPath(storePath, digest string) string {
	return filepath.Join(storePath, "objects", digest[:2], digest)
}

func (e *Env) Corrupt(path string) {
	e.T.Helper()
	if err := os.Chmod(path, 0o600); err != nil {
		e.T.Fatalf("chmod %s: %v", path, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		e.T.Fatalf("read %s: %v", path, err)
	}
	if len(data) == 0 {
		data = []byte("x")
	} else {
		data[0] ^= 0xff
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		e.T.Fatalf("write %s: %v", path, err)
	}
}

func (e *Env) Hide(path string) string {
	e.T.Helper()
	hidden := path + ".hidden"
	if err := os.Rename(path, hidden); err != nil {
		e.T.Fatalf("hide %s: %v", path, err)
	}
	return hidden
}

func (e *Env) Unhide(path string) {
	e.T.Helper()
	if err := os.Rename(path+".hidden", path); err != nil {
		e.T.Fatalf("unhide %s: %v", path, err)
	}
}

func (e *Env) Rebuild(candName string, paths []string, opts RunOpts) (string, map[string]any) {
	e.T.Helper()
	cand := filepath.Join(e.Root, candName)
	empty := ""
	opts.State = &empty
	args := append([]string{"rebuild", cand}, paths...)
	_, doc := e.Run(opts, args...)
	return cand, doc
}

// SetupDir registers all stores, creates "docs" with replica count r, and writes initial files.
func (e *Env) SetupDir(r int, files map[string][]byte) map[string]any {
	e.T.Helper()
	e.RegisterAll()
	d := e.Mkdir("docs", r)
	if files == nil {
		bin := make([]byte, 256*9)
		for i := range bin {
			bin[i] = byte(i % 256)
		}
		files = map[string][]byte{
			"a.txt":     []byte("alpha\n"),
			"bin/b.dat": bin,
		}
	}
	for k, v := range files {
		e.PutOK(Str(d, "id"), k, v)
	}
	return d
}
