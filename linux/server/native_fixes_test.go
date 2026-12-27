package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestStrictJobsJSONValidationAndDurableSubmit(t *testing.T) {
	dir := t.TempDir()

	// Invalid JSON, foreign job ID, and invalid state must all fail without modifying the file.
	cases := []struct {
		name string
		body string
	}{
		{"invalid_json", `[{`},
		{"not_array", `{"id":"0123456789abcdef"}`},
		{"foreign_id", `[{"id":"BAD","kind":"check","state":"failed"}]`},
		{"bad_state", `[{"id":"0123456789abcdef","kind":"check","state":"mystery"}]`},
		{"bad_kind", `[{"id":"0123456789abcdef","kind":"","state":"failed"}]`},
	}
	for _, tc := range cases {
		p := filepath.Join(dir, tc.name+".json")
		if err := os.WriteFile(p, []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		before, _ := os.ReadFile(p)
		if _, err := NewPersistentJobManager(p); err == nil {
			t.Fatalf("%s: expected validation error, got nil", tc.name)
		}
		after, _ := os.ReadFile(p)
		if string(after) != string(before) {
			t.Fatalf("%s: file was modified on validation failure", tc.name)
		}
	}

	// Durable Submit rolls back in-memory state when persisting jobs.json fails.
	roDir := filepath.Join(dir, "ro")
	if err := os.Mkdir(roDir, 0o700); err != nil {
		t.Fatal(err)
	}
	jm, err := NewPersistentJobManager(filepath.Join(roDir, "jobs.json"))
	if err != nil {
		t.Fatalf("empty dir load: %v", err)
	}
	if err := os.Chmod(roDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })
	ran := make(chan struct{}, 1)
	if _, err := jm.Submit("check", nil, func(ctx context.Context, report func(JobProgress)) (any, error) {
		ran <- struct{}{}
		return map[string]any{"ok": true}, nil
	}); err == nil {
		t.Fatal("expected Submit to fail when jobs.json cannot be persisted")
	}
	if jm.RunningID() != nil || len(jm.List()) != 0 {
		t.Fatalf("Submit did not roll back: running=%v list=%d", jm.RunningID(), len(jm.List()))
	}
	select {
	case <-ran:
		t.Fatal("worker ran despite persist failure")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestLateCancellationCommittedSucceeds(t *testing.T) {
	dir := t.TempDir()
	fakeCLI := filepath.Join(dir, "fake-cli.sh")
	marker := filepath.Join(dir, "started")
	script := fmt.Sprintf(`#!/bin/sh
trap 'printf "{\"committed\":true}\n"; exit 0' TERM
: > %q
sleep 10 &
wait $!
`, marker)
	if err := os.WriteFile(fakeCLI, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	cli, err := NewCli(fakeCLI, filepath.Join(dir, "state"), 10*time.Second, 4)
	if err != nil {
		t.Fatal(err)
	}
	jm, err := NewPersistentJobManager(filepath.Join(dir, "jobs.json"))
	if err != nil {
		t.Fatal(err)
	}
	job, err := jm.Submit("check", nil, func(ctx context.Context, report func(JobProgress)) (any, error) {
		return cli.RunWithOptions(RunOptions{
			Ctx:               ctx,
			OnProgress:        report,
			KillOnParentDeath: true,
		}, "check")
	})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("fake CLI did not start")
	}
	if _, ok, err := jm.Cancel(job.ID); !ok || err != nil {
		t.Fatalf("Cancel: ok=%v err=%v", ok, err)
	}
	if !jm.Wait(time.Now().Add(5 * time.Second)) {
		t.Fatal("job did not finish")
	}
	got, ok := jm.Get(job.ID)
	if !ok {
		t.Fatal("job missing")
	}
	if got.State != "succeeded" {
		t.Fatalf("expected late-cancelled committed job to succeed, got state=%s err=%v", got.State, got.Error)
	}
	if got.Progress == nil || got.Progress.Phase != "Completed" || !strings.Contains(got.Progress.Detail, "Finished before the cancel took effect") {
		t.Fatalf("unexpected progress on late-cancelled committed job: %+v", got.Progress)
	}
	resMap, _ := got.Result.(map[string]any)
	if resMap == nil || resMap["committed"] != true {
		t.Fatalf("expected committed result preserved, got %#v", got.Result)
	}
}

func TestCLIProcessGroupTerminationKillsGrandchild(t *testing.T) {
	dir := t.TempDir()
	childPIDFile := filepath.Join(dir, "grandchild.pid")
	fakeCLI := filepath.Join(dir, "spawn-child.sh")
	script := fmt.Sprintf(`#!/bin/sh
sleep 30 &
echo $! > %q
wait
`, childPIDFile)
	if err := os.WriteFile(fakeCLI, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cli, err := NewCli(fakeCLI, filepath.Join(dir, "state"), 10*time.Second, 4)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := cli.RunWithOptions(RunOptions{Ctx: ctx, KillOnParentDeath: true}, "check")
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	var childPID int
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(childPIDFile); err == nil {
			if _, scanErr := fmt.Sscanf(strings.TrimSpace(string(raw)), "%d", &childPID); scanErr == nil && childPID > 0 {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if childPID <= 0 {
		cancel()
		t.Fatal("grandchild PID not recorded")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("CLI run did not exit after cancel")
	}
	// Grandchild in the same process group must be terminated (gone or defunct zombie).
	gone := false
	for i := 0; i < 40; i++ {
		if err := syscall.Kill(childPID, 0); err != nil {
			gone = true
			break
		}
		if raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", childPID)); err == nil {
			if strings.Contains(string(raw), "State:\tZ") {
				gone = true
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !gone {
		_ = syscall.Kill(childPID, syscall.SIGKILL)
		t.Fatalf("grandchild PID %d survived process-group termination", childPID)
	}
}

func TestLiveUploadLimit1TiBAndGuardedWriteLimit(t *testing.T) {
	rig := newTestRig(t)
	// Tighten max_temp_bytes in-memory to verify clamping math against 1 TiB configured limit.
	rig.svc.Budget.maxTempBytes = 4 << 20 // 4 MiB

	st, res := rig.adminJSON("PUT", "/api/listener", map[string]any{
		"enabled":          false,
		"host":             "127.0.0.1",
		"port":             8771,
		"max_upload_bytes": MaxUploadCap, // 1 TiB
		"allowed_hosts":    []string{},
	})
	if st != 200 {
		t.Fatalf("PUT /api/listener 1 TiB: %d %v", st, res)
	}
	// Raw saved value must be preserved verbatim in GET /api/listener and service.json.
	st, got := rig.adminJSON("GET", "/api/listener", nil)
	if st != 200 {
		t.Fatalf("GET /api/listener: %d", st)
	}
	cfg := got["config"].(map[string]any)
	if int64(cfg["max_upload_bytes"].(float64)) != MaxUploadCap {
		t.Fatalf("saved max_upload_bytes = %v, want %d", cfg["max_upload_bytes"], MaxUploadCap)
	}
	rawJSON, err := os.ReadFile(filepath.Join(rig.svc.ServiceDir, "service.json"))
	if err != nil {
		t.Fatal(err)
	}
	var diskDoc map[string]any
	if err := json.Unmarshal(rawJSON, &diskDoc); err != nil {
		t.Fatal(err)
	}
	ul := diskDoc["user_listener"].(map[string]any)
	if int64(ul["max_upload_bytes"].(float64)) != MaxUploadCap {
		t.Fatalf("service.json max_upload_bytes = %v, want %d", ul["max_upload_bytes"], MaxUploadCap)
	}
	// Effective limit clamped by max_temp_bytes; guarded_write_limit is max_temp_bytes/2.
	if eff := rig.svc.EffectiveUploadLimit(MaxUploadCap); eff != 4<<20 {
		t.Fatalf("EffectiveUploadLimit = %d, want %d", eff, 4<<20)
	}
	if gw := rig.svc.GuardedWriteLimit(MaxUploadCap); gw != 2<<20 {
		t.Fatalf("GuardedWriteLimit = %d, want %d", gw, 2<<20)
	}
}

func TestBinFailsClosedWhileRegistryCorrupt(t *testing.T) {
	rig := newTestRig(t)
	// Register stores and create a plain dir, delete a file into bin, then corrupt pools.json and reopen.
	if st, _ := rig.adminJSON("POST", "/api/stores", map[string]any{"path": rig.storeA}); st != 200 {
		t.Fatalf("register storeA: %d", st)
	}
	st, dirRes := rig.adminJSON("POST", "/api/dirs", map[string]any{"name": "plain", "replicas": 1})
	if st != 200 {
		t.Fatalf("mkdir: %d", st)
	}
	dirID := dirRes["id"].(string)
	resp, _ := rig.doReq("PUT", rig.adminBase+"/admin/files/v1/dirs/"+dirID+"/files/a.txt", []byte("hi"), map[string]string{"X-OKDisk-Admin": "1"})
	if resp.StatusCode != 201 {
		t.Fatalf("PUT: %d", resp.StatusCode)
	}
	resp, _ = rig.doReq("DELETE", rig.adminBase+"/admin/files/v1/dirs/"+dirID+"/files/a.txt", nil, map[string]string{"X-OKDisk-Admin": "1"})
	if resp.StatusCode != 200 {
		t.Fatalf("DELETE: %d", resp.StatusCode)
	}
	st, binDoc := rig.adminJSON("GET", "/admin/bin", nil)
	if st != 200 {
		t.Fatalf("GET /admin/bin: %d", st)
	}
	items := binDoc["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("expected 1 bin item, got %d", len(items))
	}
	itemID := items[0].(map[string]any)["id"].(string)

	// Corrupt pools.json and restart a Service on the same state/service dir.
	rig.admin.CloseNow()
	rig.svc.Close()
	if err := os.WriteFile(filepath.Join(rig.svc.ServiceDir, "pools.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	svc2, err := NewService(ServiceOptions{
		Cli:            rig.svc.Cli,
		ServiceDir:     rig.svc.ServiceDir,
		AdminPort:      0,
		MaxTransfers:   4,
		MaxTempBytes:   16 << 20,
		DiskReserve:    0,
		MaxConnections: 32,
	})
	if err != nil {
		t.Fatalf("reopen service with corrupt pools.json: %v", err)
	}
	defer svc2.Close()
	admin2, err := NewAdminServer(svc2, 0)
	if err != nil {
		t.Fatal(err)
	}
	admin2.Start()
	defer admin2.CloseNow()
	rig.svc = svc2
	rig.admin = admin2
	rig.adminBase = fmt.Sprintf("http://127.0.0.1:%d", admin2.Port())

	// Every bin mutation must fail closed with 500 pool_registry_unavailable.
	for _, ep := range []struct {
		path string
		body map[string]any
	}{
		{"/admin/bin/restore", map[string]any{"id": itemID}},
		{"/admin/bin/purge", map[string]any{"id": itemID, "confirm": true}},
		{"/admin/bin/empty", map[string]any{"confirm": true}},
	} {
		st, doc := rig.adminJSON("POST", ep.path, ep.body)
		if st != 500 || doc["error"] != "pool_registry_unavailable" {
			t.Fatalf("POST %s with corrupt pools.json: got %d %v, want 500 pool_registry_unavailable", ep.path, st, doc)
		}
	}
}
