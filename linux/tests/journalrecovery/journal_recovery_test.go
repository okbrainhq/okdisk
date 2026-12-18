// Hot-journal recovery of the live catalog (linux/testing/JOURNAL-FIX.md).
//
// A writer killed inside a SQLite transaction leaves STATE/okdisk.db-journal "hot". Read-only
// commands used to fail with a misleading `candidate_invalid` (CRASH.md F1) until a read-write
// command ran. ctx_open now recovers under the exclusive state lock, using SQLite's own rollback.
//
// Real C core (OKDISK_CLI, default build/okdiskctl) and a real SIGKILL from the test-only shim
// (durability_crash_shim.c, built into a temp dir). Everything runs in fresh temp dirs below the
// system temp dir.
package journalrecovery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"okdisk/tests/jlab"
	"okdisk/tests/testutil"
)

func requirePrereqs(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("must not run as root (permission checks are part of the test)")
	}
	if !testutil.IsExecutable(testutil.CLIPath()) {
		t.Skip("okdiskctl not built: make -f linux/core.mk core")
	}
	if _, err := testutil.BuildCrashShim(); err != nil {
		t.Fatalf("BuildCrashShim: %v", err)
	}
}

func requireDaemon(t *testing.T) {
	t.Helper()
	if !testutil.IsExecutable(testutil.DaemonPath()) {
		t.Skip("okdisk-native not built: make native")
	}
}

func pathExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read %s: %v", src, err)
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}
}

func writePrefixInPlace(t *testing.T, path string, data []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	if _, err := f.WriteAt(data, 0); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func findDir(t *testing.T, statusDoc map[string]any, dirID string) map[string]any {
	t.Helper()
	for _, x := range testutil.Slice(statusDoc, "dirs") {
		if m, ok := x.(map[string]any); ok && testutil.Str(m, "id") == dirID {
			return m
		}
	}
	t.Fatalf("dir %s missing in status: %v", dirID, statusDoc)
	return nil
}

func parseRes(cmd string, err error, stdout, stderr []byte) *jlab.Res {
	res := &jlab.Res{
		Cmd:    cmd,
		Raw:    string(stdout),
		Stderr: string(stderr),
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
	if json.Unmarshal(stdout, &doc) == nil {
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

// ----------------------------------------------------------------------------------------------
// ReadOnlyFirstCommandTest: each read-only command, run first after the kill, works and recovers
// ----------------------------------------------------------------------------------------------

func TestReadOnlyFirstCommand_EachReadOnlyCommandAfterKill(t *testing.T) {
	requirePrereqs(t)
	points := []string{"decision_db_write", "finalize_db_write", "finalize_before_unlink"}
	cmds := []string{"status", "list", "get", "get_inflight", "preflight", "check"}
	for _, point := range points {
		for _, cmd := range cmds {
			t.Run(point+"/"+cmd, func(t *testing.T) {
				lab := jlab.CrashedLab(t, point)
				var r *jlab.Res
				switch cmd {
				case "get":
					r = lab.Run("get", lab.Dir, "b.txt", lab.Outfile())
				case "get_inflight":
					r = lab.Run("get", lab.Dir, "c.txt", lab.Outfile())
				case "list", "preflight":
					r = lab.Run(cmd, lab.Dir)
				default:
					r = lab.Run(cmd)
				}
				if r.Error == "candidate_invalid" {
					t.Fatalf("got candidate_invalid: %s", r)
				}
				switch {
				case cmd == "preflight" && lab.Decided:
					if r.Error != "in_doubt" {
						t.Fatalf("expected in_doubt, got %s", r)
					}
				case cmd == "get_inflight":
					if r.Error != "not_found" {
						t.Fatalf("expected not_found (index is at G until roll-forward), got %s", r)
					}
				default:
					if r.RC != 0 {
						t.Fatalf("expected rc=0, got %s", r)
					}
				}
				if !slices.Contains(r.Warnings, "catalog_recovered") {
					t.Fatalf("expected catalog_recovered warning, got %v (%s)", r.Warnings, r)
				}
				if pathExists(lab.Journal()) {
					t.Fatalf("journal left after recovery: %s", lab.Journal())
				}
				if ig := lab.Integrity(t); ig != "ok" {
					t.Fatalf("integrity_check=%q", ig)
				}
				again := lab.OK(t, "status")
				if slices.Contains(again.Warnings, "catalog_recovered") {
					t.Fatalf("unexpected catalog_recovered on second status: %v", again.Warnings)
				}
				jlab.AssertAcknowledged(t, lab)
				jlab.FinishAndVerify(t, lab)
			})
		}
	}
}

func TestReadOnlyFirstCommand_EveryTransactionPointRecovers(t *testing.T) {
	requirePrereqs(t)
	pts := jlab.PutPoints(t)
	names := make([]string, 0, len(pts))
	for name := range pts {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, point := range names {
		t.Run(point, func(t *testing.T) {
			lab := jlab.CrashedLab(t, point)
			r := lab.Run("status")
			if r.RC != 0 {
				t.Fatalf("status failed: %s", r)
			}
			if strings.HasSuffix(point, "_journal_sync") {
				// Killed right after the first journal sync: SQLite does not consider this
				// journal hot (nothing to roll back yet), so read-only access works as is and
				// the stale journal is left for the next read-write open.
				if slices.Contains(r.Warnings, "catalog_recovered") {
					t.Fatalf("unexpected catalog_recovered for %s: %v", point, r.Warnings)
				}
			} else {
				if !slices.Contains(r.Warnings, "catalog_recovered") {
					t.Fatalf("missing catalog_recovered for %s: %v", point, r.Warnings)
				}
				if pathExists(lab.Journal()) {
					t.Fatalf("journal still exists after recovery for %s", point)
				}
			}
			d := findDir(t, r.Doc, lab.Dir)
			wantState := "ok"
			if lab.Decided {
				wantState = "in_doubt"
			}
			if testutil.Str(d, "state") != wantState {
				t.Fatalf("%s: expected state=%s, got %v", point, wantState, d)
			}
			if testutil.Int(d, "generation") != lab.Gen {
				t.Fatalf("%s: expected generation=%d, got %v", point, lab.Gen, d)
			}
			jlab.AssertAcknowledged(t, lab)
			jlab.FinishAndVerify(t, lab)
		})
	}
}

// ----------------------------------------------------------------------------------------------
// ConcurrentProcessesTest: many CLI processes (readers and writers) against one hot journal
// ----------------------------------------------------------------------------------------------

func TestConcurrentProcesses_ReadersAndWriters(t *testing.T) {
	requirePrereqs(t)
	points := []string{
		"decision_journal_sync",
		"decision_before_unlink",
		"finalize_db_write",
		"finalize_before_unlink",
	}
	readerCycle := []string{"status", "list", "get", "preflight", "check", "get"}

	type procSpec struct {
		kind string
		cmd  *exec.Cmd
		out  bytes.Buffer
		err  bytes.Buffer
	}

	for _, point := range points {
		for rep := 0; rep < 3; rep++ {
			t.Run(fmt.Sprintf("%s/rep%d", point, rep), func(t *testing.T) {
				lab := jlab.CrashedLab(t, point)
				var specs []*procSpec
				startProc := func(kind string, args ...string) {
					ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
					t.Cleanup(cancel)
					argv := append([]string{"--state", lab.State}, args...)
					cmd := exec.CommandContext(ctx, lab.CLI, argv...)
					env := lab.EnvMap(nil)
					envSlice := make([]string, 0, len(env))
					for k, v := range env {
						envSlice = append(envSlice, k+"="+v)
					}
					cmd.Env = envSlice
					ps := &procSpec{kind: kind, cmd: cmd}
					cmd.Stdout = &ps.out
					cmd.Stderr = &ps.err
					if err := cmd.Start(); err != nil {
						t.Fatalf("start %s: %v", kind, err)
					}
					specs = append(specs, ps)
				}

				for i := 0; i < 14; i++ {
					kind := readerCycle[i%len(readerCycle)]
					switch kind {
					case "get":
						startProc(kind, "get", lab.Dir, "a.txt", lab.Outfile())
					case "list", "preflight":
						startProc(kind, kind, lab.Dir)
					default:
						startProc(kind, kind)
					}
					if i == 6 {
						// writers in the middle of the burst
						startProc("put", "put", lab.Dir, "w.txt", lab.Infile(t, []byte("writer")), "k-w")
						startProc("delete", "delete", lab.Dir, "a.txt")
					}
				}

				type kindRes struct {
					kind string
					res  *jlab.Res
				}
				results := make([]kindRes, len(specs))
				for i, ps := range specs {
					waitErr := ps.cmd.Wait()
					results[i] = kindRes{
						kind: ps.kind,
						res:  parseRes(ps.kind, waitErr, ps.out.Bytes(), ps.err.Bytes()),
					}
				}

				recovered := 0
				byKind := make(map[string]*jlab.Res)
				for _, kr := range results {
					r := kr.res
					byKind[kr.kind] = r
					if r.Error == "candidate_invalid" {
						t.Fatalf("got candidate_invalid for %s: %s", kr.kind, r)
					}
					if slices.Contains(r.Warnings, "catalog_recovered") {
						recovered++
					}
					if kr.kind == "put" || kr.kind == "delete" || (kr.kind == "preflight" && lab.Decided) {
						ok := r.Error == "" || (lab.Decided && r.Error == "in_doubt")
						if !ok {
							t.Fatalf("unexpected error for %s (decided=%v): %s", kr.kind, lab.Decided, r)
						}
					} else if kr.kind == "get" {
						// the concurrent delete may run first; a.txt is then a tombstone
						if r.Error != "" && r.Error != "not_found" {
							t.Fatalf("unexpected get error: %s", r)
						}
					} else {
						if r.RC != 0 {
							t.Fatalf("unexpected failure for %s: %s", kr.kind, r)
						}
					}
				}
				if recovered > 1 {
					t.Fatalf("SQLite rolled back more than once: recovered=%d results=%v", recovered, results)
				}
				if pathExists(lab.Journal()) {
					t.Fatalf("journal still exists after concurrent burst")
				}
				if ig := lab.Integrity(t); ig != "ok" {
					t.Fatalf("integrity_check=%q", ig)
				}

				// Model what the writers did (they ran one at a time under the exclusive lock).
				if byKind["put"].RC == 0 {
					lab.Files["w.txt"] = []byte("writer")
					lab.Gen++
				}
				if byKind["delete"].RC == 0 {
					lab.Files["a.txt"] = nil
					lab.Gen++
				}
				if !lab.Decided {
					// the interrupted put never happened; generations moved on
					d := findDir(t, lab.OK(t, "status").Doc, lab.Dir)
					if testutil.Int(d, "generation") != lab.Gen {
						t.Fatalf("expected generation=%d, got %v", lab.Gen, d)
					}
					r := lab.OK(t, "put", lab.Dir, "c.txt", lab.Inflight, "k-c")
					if testutil.Bool(r.Doc, "replayed") {
						t.Fatalf("expected replayed=false: %s", r)
					}
					lab.Files["c.txt"] = []byte("charlie\n")
					jlab.AssertAcknowledged(t, lab)
					if !testutil.Bool(lab.OK(t, "check").Doc, "healthy") {
						t.Fatalf("check not healthy")
					}
				} else {
					if byKind["put"].Error != "in_doubt" {
						t.Fatalf("expected put error=in_doubt, got %s", byKind["put"])
					}
					jlab.FinishAndVerify(t, lab)
				}
			})
		}
	}
}

// ----------------------------------------------------------------------------------------------
// GuardsTest: recovery never writes to anything but the live, writable, regular catalog file
// ----------------------------------------------------------------------------------------------

func TestGuards_CorruptHeaderIsNotRewritten(t *testing.T) {
	requirePrereqs(t)
	lab := jlab.CrashedLab(t, "finalize_db_write")
	writePrefixInPlace(t, lab.DB(), bytes.Repeat([]byte("NOT A DATABASE!!"), 6))
	before := lab.Snapshot(lab.DB(), lab.Journal())

	cmds := [][]string{
		{"status"},
		{"list", lab.Dir},
		{"get", lab.Dir, "a.txt", lab.Outfile()},
		{"preflight", lab.Dir},
		{"check"},
	}
	for _, args := range cmds {
		r := lab.Run(args...)
		if r.RC == 0 {
			t.Fatalf("%v unexpectedly succeeded: %s", args, r)
		}
		if r.Error != "corrupt" {
			t.Fatalf("%v: expected error=corrupt, got %s", args, r)
		}
		if !mapsEqual(lab.Snapshot(lab.DB(), lab.Journal()), before) {
			t.Fatalf("bytes changed by %s", args[0])
		}
	}
}

func TestGuards_NonWritableDatabaseIsNotModified(t *testing.T) {
	requirePrereqs(t)
	lab := jlab.CrashedLab(t, "finalize_db_write")
	before := lab.Snapshot(lab.DB(), lab.Journal())

	if err := os.Chmod(lab.DB(), 0o444); err != nil {
		t.Fatalf("chmod db 0444: %v", err)
	}
	r := lab.Run("status")
	if r.RC != 1 || r.Error != "io_error" {
		t.Fatalf("expected (1, io_error), got %s", r)
	}
	if !strings.Contains(testutil.Str(r.Doc, "message"), "not writable") {
		t.Fatalf("expected 'not writable' in message, got %s", r)
	}
	if !mapsEqual(lab.Snapshot(lab.DB(), lab.Journal()), before) {
		t.Fatalf("db/journal changed while db non-writable")
	}

	if err := os.Chmod(lab.DB(), 0o600); err != nil {
		t.Fatalf("chmod db 0600: %v", err)
	}
	if err := os.Chmod(lab.State, 0o500); err != nil {
		t.Fatalf("chmod state 0500: %v", err)
	}
	r = lab.Run("get", lab.Dir, "a.txt", lab.Outfile())
	if r.Error != "io_error" {
		t.Fatalf("expected io_error when state dir non-writable, got %s", r)
	}
	if !mapsEqual(lab.Snapshot(lab.DB(), lab.Journal()), before) {
		t.Fatalf("db/journal changed while state dir non-writable")
	}

	if err := os.Chmod(lab.State, 0o700); err != nil {
		t.Fatalf("chmod state 0700: %v", err)
	}
	r = lab.Run("status")
	if r.RC != 0 {
		t.Fatalf("status after restoring perms failed: %s", r)
	}
	if !slices.Contains(r.Warnings, "catalog_recovered") {
		t.Fatalf("expected catalog_recovered warning: %v", r.Warnings)
	}
	jlab.FinishAndVerify(t, lab)
}

func TestGuards_SymlinkedJournalIsRefused(t *testing.T) {
	requirePrereqs(t)
	lab := jlab.CrashedLab(t, "finalize_db_write")
	elsewhere := filepath.Join(lab.Root, "elsewhere-journal")
	if err := os.Rename(lab.Journal(), elsewhere); err != nil {
		t.Fatalf("rename journal: %v", err)
	}
	if err := os.Symlink(elsewhere, lab.Journal()); err != nil {
		t.Fatalf("symlink journal: %v", err)
	}
	before := lab.Snapshot(lab.DB(), elsewhere)
	r := lab.Run("status")
	if r.Error != "unsafe_path" {
		t.Fatalf("expected unsafe_path, got %s", r)
	}
	if !mapsEqual(lab.Snapshot(lab.DB(), elsewhere), before) {
		t.Fatalf("db or symlink target modified")
	}
	st, err := os.Lstat(lab.Journal())
	if err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("journal symlink was removed or modified: err=%v mode=%v", err, st)
	}
}

func TestGuards_HardLinkedDatabaseOrJournalIsRefused(t *testing.T) {
	requirePrereqs(t)
	for _, which := range []string{"db", "journal"} {
		t.Run(which, func(t *testing.T) {
			lab := jlab.CrashedLab(t, "finalize_db_write")
			other := filepath.Join(lab.Root, "other-name-of-"+which)
			target := lab.DB()
			if which == "journal" {
				target = lab.Journal()
			}
			if err := os.Link(target, other); err != nil {
				t.Fatalf("hardlink %s -> %s: %v", target, other, err)
			}
			before := lab.Snapshot(lab.DB(), lab.Journal(), other)
			for _, args := range [][]string{{"status"}, {"get", lab.Dir, "a.txt", lab.Outfile()}} {
				r := lab.Run(args...)
				if r.Error != "unsafe_path" {
					t.Fatalf("%v: expected unsafe_path, got %s", args, r)
				}
				if !mapsEqual(lab.Snapshot(lab.DB(), lab.Journal(), other), before) {
					t.Fatalf("%v modified hardlinked files", args)
				}
			}
			if err := os.Remove(other); err != nil {
				t.Fatalf("unlink %s: %v", other, err)
			}
			r := lab.Run("status")
			if r.RC != 0 {
				t.Fatalf("status after unlinking hardlink failed: %s", r)
			}
			jlab.FinishAndVerify(t, lab)
		})
	}
}

func TestGuards_CandidateWithHotJournalIsUntouched(t *testing.T) {
	requirePrereqs(t)
	lab := jlab.CrashedLab(t, "finalize_db_write")
	donor := jlab.CrashedLab(t, "decision_db_write")
	cand := filepath.Join(lab.Root, "cand.db")
	copyFile(t, donor.DB(), cand)
	copyFile(t, donor.Journal(), cand+"-journal")
	before := lab.Snapshot(cand, cand+"-journal")

	for _, args := range [][]string{
		{"status"},
		{"list", lab.Dir},
		{"check"},
		{"get", lab.Dir, "a.txt", lab.Outfile()},
	} {
		r := lab.Run(args...)
		if r.RC != 0 {
			t.Fatalf("%v failed: %s", args, r)
		}
	}
	r := lab.Run("promote", cand)
	if r.RC == 0 {
		t.Fatalf("promote of non-candidate unexpectedly succeeded: %s", r)
	}
	if !mapsEqual(lab.Snapshot(cand, cand+"-journal"), before) {
		t.Fatalf("candidate or its hot journal was modified")
	}
	jlab.FinishAndVerify(t, lab)
}

func TestGuards_LockHolderYieldsLockedNotCandidateInvalid(t *testing.T) {
	requirePrereqs(t)
	lab := jlab.CrashedLab(t, "finalize_db_write")
	before := lab.Snapshot(lab.DB(), lab.Journal())

	lockPath := filepath.Join(lab.State, "okdisk.lock")
	fd, err := syscall.Open(lockPath, syscall.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open %s: %v", lockPath, err)
	}
	locked := true
	defer func() {
		if locked {
			_ = syscall.Close(fd)
		}
	}()
	if err := syscall.Flock(fd, syscall.LOCK_SH); err != nil {
		t.Fatalf("flock LOCK_SH: %v", err)
	}
	r := lab.RunEnv(lab.EnvMap(map[string]string{"OKDISK_LOCK_TIMEOUT_MS": "300"}), "status")
	if r.RC != 4 || r.Error != "locked" {
		t.Fatalf("expected (4, locked), got %s", r)
	}
	if !mapsEqual(lab.Snapshot(lab.DB(), lab.Journal()), before) {
		t.Fatalf("db/journal modified while lock held")
	}
	_ = syscall.Close(fd)
	locked = false

	r = lab.Run("status")
	if r.RC != 0 {
		t.Fatalf("status after unlock failed: %s", r)
	}
	jlab.FinishAndVerify(t, lab)
}

func TestGuards_GenuinelyCorruptDatabaseWithoutJournalUnchangedBehaviour(t *testing.T) {
	requirePrereqs(t)
	lab := jlab.NewLab(t)
	t.Cleanup(lab.Cleanup)
	writePrefixInPlace(t, lab.DB(), make([]byte, 100))
	before := lab.Snapshot(lab.DB())
	r := lab.Run("status")
	if r.RC == 0 {
		t.Fatalf("status on corrupt db unexpectedly succeeded: %s", r)
	}
	if slices.Contains(r.Warnings, "catalog_recovered") {
		t.Fatalf("unexpected catalog_recovered on corrupt db without journal: %v", r.Warnings)
	}
	if !mapsEqual(lab.Snapshot(lab.DB()), before) {
		t.Fatalf("corrupt db without journal was modified")
	}
}

// ----------------------------------------------------------------------------------------------
// HTTP: the daemon serves reads and answers retries correctly after a crashed child, adminless
// ----------------------------------------------------------------------------------------------

type jDaemon struct {
	lab        *jlab.Lab
	svc        string
	adminPort  int
	userPort   int
	cmd        *exec.Cmd
	done       chan struct{}
	waitErr    error
	adminCalls int
	client     *http.Client
}

func newJDaemon(t *testing.T, lab *jlab.Lab) *jDaemon {
	t.Helper()
	return &jDaemon{
		lab:       lab,
		svc:       filepath.Join(lab.Root, "service"),
		adminPort: testutil.FreePort(t),
		userPort:  testutil.FreePort(t),
		client:    &http.Client{Timeout: 60 * time.Second},
	}
}

func (d *jDaemon) start(t *testing.T) {
	t.Helper()
	logPath := filepath.Join(d.lab.Root, "daemon.log")
	logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open daemon.log: %v", err)
	}
	cmd := exec.Command(
		testutil.DaemonPath(),
		"--state", d.lab.State,
		"--cli", testutil.CLIPath(),
		"--service-dir", d.svc,
		"--admin-port", fmt.Sprintf("%d", d.adminPort),
		"--disk-reserve", "0",
		"--max-transfers", "32",
		"--log-level", "WARNING",
	)
	cmd.Stdout = logf
	cmd.Stderr = logf
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		_ = logf.Close()
		t.Fatalf("start okdisk-native: %v", err)
	}
	_ = logf.Close()
	d.cmd = cmd
	d.done = make(chan struct{})
	go func() {
		d.waitErr = cmd.Wait()
		close(d.done)
	}()

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-d.done:
			logBytes, _ := os.ReadFile(logPath)
			t.Fatalf("daemon exited prematurely (err=%v): %s", d.waitErr, string(logBytes))
		default:
		}
		if testutil.Connectable(d.adminPort) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !testutil.Connectable(d.adminPort) {
		t.Fatalf("daemon admin port %d never opened", d.adminPort)
	}

	payload, _ := json.Marshal(map[string]any{
		"enabled":          true,
		"host":             "127.0.0.1",
		"port":             d.userPort,
		"max_upload_bytes": 1 << 20,
	})
	st, body, _, err := d.req(d.adminPort, "PUT", "/api/listener", payload, map[string]string{
		"X-OKDisk-Admin": "1",
		"Content-Type":   "application/json",
	})
	if err != nil || st != 200 {
		t.Fatalf("enable listener failed: st=%d err=%v body=%s", st, err, string(body))
	}
	d.adminCalls = 0
}

func (d *jDaemon) req(port int, method, path string, body []byte, headers map[string]string) (int, []byte, http.Header, error) {
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	url := fmt.Sprintf("http://127.0.0.1:%d%s", port, path)
	req, err := http.NewRequest(method, url, bodyReader)
	if err != nil {
		return 0, nil, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, resp.Header, err
	}
	return resp.StatusCode, data, resp.Header, nil
}

func (d *jDaemon) user(method, path string, body []byte, headers map[string]string) (int, []byte, http.Header, error) {
	return d.req(d.userPort, method, path, body, headers)
}

func (d *jDaemon) admin(method, path string, body any) (int, []byte, http.Header, error) {
	d.adminCalls++
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			return 0, nil, nil, err
		}
	}
	return d.req(d.adminPort, method, path, raw, map[string]string{
		"X-OKDisk-Admin": "1",
		"Content-Type":   "application/json",
	})
}

// stop sends SIGTERM and returns exit code (0 = clean exit, -1 = killed on timeout).
func (d *jDaemon) stop() int {
	if d.cmd == nil || d.done == nil {
		return 0
	}
	select {
	case <-d.done:
		return exitCodeFromErr(d.waitErr)
	default:
	}
	_ = d.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-d.done:
		return exitCodeFromErr(d.waitErr)
	case <-time.After(60 * time.Second):
		_ = syscall.Kill(-d.cmd.Process.Pid, syscall.SIGKILL)
		<-d.done
		return -1
	}
}

func exitCodeFromErr(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

func runAdminlessScenario(t *testing.T, point string) {
	t.Helper()
	lab := jlab.CrashedLab(t, point)
	dm := newJDaemon(t, lab)
	t.Cleanup(func() { dm.stop() })
	dm.start(t)
	adminBefore := dm.adminCalls

	fpath := func(p string) string {
		return fmt.Sprintf("/v1/dirs/%s/files/%s", lab.Dir, p)
	}

	// concurrent reads of acknowledged files, the very first catalog access after the crash
	var (
		mu   sync.Mutex
		errs []string
		wg   sync.WaitGroup
	)
	for rep := 0; rep < 3; rep++ {
		for p, data := range lab.Files {
			p, data := p, data
			wg.Add(1)
			go func() {
				defer wg.Done()
				st, body, _, err := dm.user("GET", fpath(p), nil, nil)
				if err != nil {
					mu.Lock()
					errs = append(errs, fmt.Sprintf("%s: %v", p, err))
					mu.Unlock()
					return
				}
				if data == nil {
					if st != 404 {
						mu.Lock()
						errs = append(errs, fmt.Sprintf("%s: want 404 got %d %q", p, st, truncateBytes(body, 200)))
						mu.Unlock()
					}
				} else if st != 200 || !bytes.Equal(body, data) {
					mu.Lock()
					errs = append(errs, fmt.Sprintf("%s: want 200+exact got %d %q", p, st, truncateBytes(body, 200)))
					mu.Unlock()
				}
			}()
		}
	}
	wg.Wait()
	if len(errs) != 0 {
		t.Fatalf("concurrent reader errors: %v", errs)
	}

	st, body, _, err := dm.user("GET", fmt.Sprintf("/v1/dirs/%s/files", lab.Dir), nil, nil)
	if err != nil || st != 200 {
		t.Fatalf("list failed: st=%d err=%v body=%s", st, err, string(body))
	}
	var listDoc map[string]any
	if err := json.Unmarshal(body, &listDoc); err != nil {
		t.Fatalf("parse list json: %v", err)
	}
	listed := make(map[string]string)
	for _, x := range testutil.Slice(listDoc, "files") {
		if fm, ok := x.(map[string]any); ok {
			listed[testutil.Str(fm, "path")] = testutil.Str(fm, "sha256")
		}
	}
	wantListed := make(map[string]string)
	for p, d := range lab.Files {
		if d != nil {
			wantListed[p] = testutil.SHA256Hex(d)
		}
	}
	if !mapsEqual(listed, wantListed) {
		t.Fatalf("listed mismatch: got %v want %v", listed, wantListed)
	}

	st, body, _, err = dm.user("GET", fpath("c.txt"), nil, nil)
	if err != nil || st != 404 {
		t.Fatalf("GET c.txt: expected 404, got st=%d err=%v body=%s", st, err, string(body))
	}

	// the client retries its lost upload with the same key, several times, with no operator
	for attempt := 0; attempt < 3; attempt++ {
		st, body, hdr, err := dm.user("PUT", fpath("c.txt"), []byte("charlie\n"), map[string]string{
			"Idempotency-Key": "k-c",
		})
		if err != nil {
			t.Fatalf("PUT c.txt attempt %d err: %v", attempt, err)
		}
		if st == 409 {
			t.Fatalf("PUT c.txt attempt %d got 409: %s", attempt, string(body))
		}
		var doc map[string]any
		_ = json.Unmarshal(body, &doc)
		if lab.Decided {
			if st != 503 {
				t.Fatalf("decided PUT attempt %d: expected 503, got %d %s", attempt, st, string(body))
			}
			if testutil.Str(doc, "error") != "in_doubt" {
				t.Fatalf("decided PUT attempt %d: expected in_doubt, got %s", attempt, string(body))
			}
			if hdr.Get("Retry-After") == "" {
				t.Fatalf("decided PUT attempt %d: missing Retry-After header: %v", attempt, hdr)
			}
		} else {
			if st != 200 && st != 201 {
				t.Fatalf("undecided PUT attempt %d: expected 200/201, got %d %s", attempt, st, string(body))
			}
			if testutil.Int(doc, "generation") != lab.Gen+1 {
				t.Fatalf("PUT attempt %d: expected gen %d, got %v", attempt, lab.Gen+1, doc)
			}
			if testutil.Bool(doc, "replayed") != (attempt > 0) {
				t.Fatalf("PUT attempt %d: expected replayed=%v, got %v", attempt, attempt > 0, doc)
			}
		}
	}
	if dm.adminCalls != adminBefore {
		t.Fatalf("no admin call may be needed for reads/retries: before=%d after=%d", adminBefore, dm.adminCalls)
	}

	if lab.Decided {
		// by design (FORMAT.md section 4) an in-doubt decision needs repair; prove nothing was lost
		st, jobRaw, _, err := dm.admin("POST", "/api/repair", map[string]any{"dir": lab.Dir})
		if err != nil || st != 202 {
			t.Fatalf("POST /api/repair: st=%d err=%v body=%s", st, err, string(jobRaw))
		}
		var job map[string]any
		_ = json.Unmarshal(jobRaw, &job)
		jid := testutil.Str(job, "id")
		for i := 0; i < 200; i++ {
			_, jobRaw, _, err = dm.admin("GET", "/api/jobs/"+jid, nil)
			if err != nil {
				t.Fatalf("GET /api/jobs/%s: %v", jid, err)
			}
			job = nil
			_ = json.Unmarshal(jobRaw, &job)
			if testutil.Str(job, "state") != "running" {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if testutil.Str(job, "state") != "succeeded" {
			t.Fatalf("repair job did not succeed: %s", string(jobRaw))
		}
		st, body, _, err = dm.user("PUT", fpath("c.txt"), []byte("charlie\n"), map[string]string{
			"Idempotency-Key": "k-c",
		})
		if err != nil || st != 200 {
			t.Fatalf("retry after repair: st=%d err=%v body=%s", st, err, string(body))
		}
		var doc map[string]any
		_ = json.Unmarshal(body, &doc)
		if !testutil.Bool(doc, "replayed") {
			t.Fatalf("expected replayed=true after repair: %s", string(body))
		}
	}

	st, body, _, err = dm.user("GET", fpath("c.txt"), nil, nil)
	if err != nil || st != 200 || !bytes.Equal(body, []byte("charlie\n")) {
		t.Fatalf("GET c.txt after retry: st=%d err=%v body=%q", st, err, string(body))
	}
	if rc := dm.stop(); rc != 0 {
		t.Fatalf("daemon stop rc=%d", rc)
	}
	lab.Files["c.txt"] = []byte("charlie\n")
	jlab.AssertAcknowledged(t, lab)
	if !testutil.Bool(lab.OK(t, "check").Doc, "healthy") {
		t.Fatalf("check not healthy")
	}
}

func truncateBytes(b []byte, n int) []byte {
	if len(b) > n {
		return b[:n]
	}
	return b
}

func TestAdminlessHttpRecovery_ReadsAndRetriesWithoutAdmin(t *testing.T) {
	requirePrereqs(t)
	requireDaemon(t)
	points := []string{
		"decision_journal_sync",
		"decision_before_unlink",
		"finalize_db_write",
		"finalize_before_unlink",
	}
	for _, point := range points {
		t.Run(point, func(t *testing.T) {
			runAdminlessScenario(t, point)
		})
	}
}

func TestAdminlessHttpRecovery_CrashWhileDaemonRunning(t *testing.T) {
	requirePrereqs(t)
	requireDaemon(t)
	pts := jlab.PutPoints(t)
	for _, point := range []string{"decision_db_write", "finalize_db_write"} {
		t.Run(point, func(t *testing.T) {
			pt := pts[point]
			lab := jlab.NewLab(t)
			t.Cleanup(lab.Cleanup)
			dm := newJDaemon(t, lab)
			t.Cleanup(func() { dm.stop() })
			dm.start(t)
			lab.Inflight = lab.Infile(t, []byte("charlie\n"))
			lab.Decided = pt.Decided
			lab.Crash(t, []string{"put", lab.Dir, "c.txt", lab.Inflight, "k-c"}, pt.K, pt.When)
			if !pathExists(lab.Journal()) {
				t.Fatalf("expected hot journal at %s", lab.Journal())
			}
			st, body, _, err := dm.user("GET", fmt.Sprintf("/v1/dirs/%s/files/b.txt", lab.Dir), nil, nil)
			if err != nil || st != 200 || !bytes.Equal(body, lab.Files["b.txt"]) {
				t.Fatalf("GET b.txt failed: st=%d err=%v len=%d", st, err, len(body))
			}
			if pathExists(lab.Journal()) {
				t.Fatalf("journal not recovered after GET b.txt")
			}
			st, body, _, err = dm.user("PUT", fmt.Sprintf("/v1/dirs/%s/files/c.txt", lab.Dir), []byte("charlie\n"), map[string]string{
				"Idempotency-Key": "k-c",
			})
			wantStatus := 201
			if pt.Decided {
				wantStatus = 503
			}
			if err != nil || st != wantStatus {
				t.Fatalf("PUT c.txt: want %d got %d err=%v body=%s", wantStatus, st, err, string(body))
			}
			if rc := dm.stop(); rc != 0 {
				t.Fatalf("daemon stop rc=%d", rc)
			}
		})
	}
}
