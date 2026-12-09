package core_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"okdisk/tests/testutil"
)

func TestMaintAudit_CheckDetachedPurgeIsHealthy(t *testing.T) {
	e := testutil.NewEnv(t, 2)
	e.RegisterAll()
	d := e.OK("mkdir", "temp", "1")
	dirID := testutil.Str(d, "id")
	e.PutOK(dirID, "a.txt", []byte("hello"))

	assigned := testutil.StringSlice(d, "stores")[0]

	// Delete directory and empty recycle bin -> purged
	e.OK("dir-delete", dirID)
	e.OK("trash-empty")

	// Unregister the store that held the purged directory (writes detached_purge receipt)
	e.OK("unregister", assigned)

	// Consistency check must report healthy: true (detached purge is legitimate)
	chk := e.OK("check")
	if !testutil.Bool(chk, "healthy") {
		t.Fatalf("check should be healthy after unregistering purged directory store: %v", chk)
	}
}

func TestMaintAudit_CheckDetectsUnknownCatalogHint(t *testing.T) {
	e := testutil.NewEnv(t, 1)
	d := e.SetupDir(1, nil)
	dirID := testutil.Str(d, "id")
	e.PutOK(dirID, "x.txt", []byte("data"))

	// Drop a fake catalog hint for an unknown dir ID on store 0
	fakeID := strings.Repeat("ab", 16)
	hintPath := filepath.Join(e.Paths[0], "catalog", fakeID+".json")
	if err := os.MkdirAll(filepath.Dir(hintPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hintPath, []byte(`{"dir_id":"`+fakeID+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	chk := e.OK("check")
	if testutil.Bool(chk, "healthy") {
		t.Fatalf("check should detect unknown catalog hint as unhealthy: %v", chk)
	}
	unknown := testutil.Slice(chk, "unknown_dirs")
	found := false
	for _, u := range unknown {
		m := u.(map[string]any)
		if testutil.Str(m, "dir_id") == fakeID && testutil.Str(m, "source") == "catalog_hint" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected unknown catalog_hint for %s, got %v", fakeID, unknown)
	}
}

func TestMaintAudit_RepairHandlesUnreadableStoreLockWithoutCrash(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses chmod read-only")
	}
	e := testutil.NewEnv(t, 2)
	d := e.SetupDir(2, nil)
	dirID := testutil.Str(d, "id")
	e.PutOK(dirID, "f.txt", []byte("payload"))

	// Make store 0's lock file unwritable and directory read-only so store_lock fails with EACCES
	lockPath := filepath.Join(e.Paths[0], "okdisk-store.lock")
	_ = os.WriteFile(lockPath, nil, 0o400)
	_ = os.Chmod(lockPath, 0o400)
	_ = os.Chmod(e.Paths[0], 0o500)
	t.Cleanup(func() {
		_ = os.Chmod(e.Paths[0], 0o700)
		_ = os.Chmod(lockPath, 0o600)
	})

	// Repair must not segfault or fail with internal error; it should report incomplete
	res := e.OK("repair", dirID)
	if testutil.Bool(res, "complete") {
		t.Fatalf("expected complete=false when one store cannot be locked: %v", res)
	}
}

func TestMaintAudit_RebuildHandlesAbsurdCommitFilenameWithoutOOM(t *testing.T) {
	e := testutil.NewEnv(t, 2)
	d := e.SetupDir(2, nil)
	dirID := testutil.Str(d, "id")
	e.PutOK(dirID, "a.txt", []byte("hello"))

	// Create an absurdly high-numbered commit filename on store 0
	badCommit := filepath.Join(e.Paths[0], "dirs", dirID, "commits", "00000000009999999999.json")
	if err := os.WriteFile(badCommit, []byte(`not-valid-json`), 0o600); err != nil {
		t.Fatal(err)
	}

	cand := filepath.Join(e.Root, "cand.db")
	// Must complete quickly without OOM or crash
	res := e.OK("rebuild", cand, e.Paths[0], e.Paths[1])
	dirs := testutil.Slice(res, "dirs")
	if len(dirs) != 1 {
		t.Fatalf("expected 1 dir in rebuild output, got %v", res)
	}
}

func TestMaintAudit_CleanupSkipsUnrecognizedEntriesAndDoesNotPoisonTrash(t *testing.T) {
	e := testutil.NewEnv(t, 1)
	d := e.SetupDir(1, nil)
	dirID := testutil.Str(d, "id")
	e.PutOK(dirID, "a.txt", []byte("one"))
	e.PutOK(dirID, "a.txt", []byte("two")) // leaves an unreferenced object

	// Drop a non-hex junk file in objects/aa/ and a subdirectory in tmp/
	objDir := filepath.Join(e.Paths[0], "objects", "aa")
	if err := os.MkdirAll(objDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(objDir, "not-a-sha.txt"), []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	tmpSub := filepath.Join(e.Paths[0], "tmp", "stray-dir")
	if err := os.MkdirAll(tmpSub, 0o700); err != nil {
		t.Fatal(err)
	}

	plan1 := e.OK("cleanup-plan")
	items1 := testutil.Slice(plan1, "items")
	for _, it := range items1 {
		p := testutil.Str(it.(map[string]any), "path")
		if strings.Contains(p, "not-a-sha.txt") || strings.Contains(p, "stray-dir") {
			t.Fatalf("cleanup-plan should not plan unrecognized/non-regular entries: %v", it)
		}
	}
	notes := testutil.Slice(plan1, "notes")
	if len(notes) < 2 {
		t.Fatalf("expected notes about skipped unrecognized/non-regular entries, got %v", notes)
	}

	// Apply plan1, then generate and apply plan2 -> trash from plan1 must be cleanly purgeable
	planID1 := testutil.Str(plan1, "plan_id")
	ap1 := e.OK("cleanup-apply", planID1)
	if testutil.Int(ap1, "moved_to_trash") < 1 {
		t.Fatalf("expected at least 1 unreferenced object moved to trash: %v", ap1)
	}
	plan2 := e.OK("cleanup-plan")
	planID2 := testutil.Str(plan2, "plan_id")
	ap2 := e.OK("cleanup-apply", planID2)
	if testutil.Int(ap2, "purged") < 1 {
		t.Fatalf("expected prior trash batch to be purged cleanly: %v", ap2)
	}
}

func TestMaintAudit_ProgressStderrProtocol(t *testing.T) {
	e := testutil.NewEnv(t, 1)
	d := e.SetupDir(1, nil)
	dirID := testutil.Str(d, "id")
	e.PutOK(dirID, "a.txt", []byte("hello"))

	cmd := exec.Command(e.CLI, "--state", e.State, "check")
	cmd.Env = append(os.Environ(), "OKDISK_PROGRESS=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("check failed: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
	}
	// stdout must remain clean JSON
	var doc map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatalf("stdout not valid JSON: %v\n%s", err, stdout.String())
	}
	if !testutil.Bool(doc, "healthy") {
		t.Fatalf("expected healthy=true: %v", doc)
	}
	// stderr must contain @OKD_PROGRESS JSON lines reaching 100%
	saw100 := false
	count := 0
	for _, line := range strings.Split(stderr.String(), "\n") {
		if !strings.HasPrefix(line, "@OKD_PROGRESS ") {
			continue
		}
		var p struct {
			Phase   string `json:"phase"`
			Percent *int   `json:"percent"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "@OKD_PROGRESS ")), &p); err != nil {
			t.Fatalf("invalid progress JSON line %q: %v", line, err)
		}
		if p.Phase == "" {
			t.Fatalf("progress line missing phase: %q", line)
		}
		count++
		if p.Percent != nil && *p.Percent == 100 {
			saw100 = true
		}
	}
	if count == 0 || !saw100 {
		t.Fatalf("expected structured progress lines reaching 100%%, got count=%d saw100=%v stderr=%q", count, saw100, stderr.String())
	}
}
