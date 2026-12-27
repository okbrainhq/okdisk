package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestJobPersistenceAndInterruptedRecovery(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.json")

	jm1, err := NewPersistentJobManager(path)
	if err != nil {
		t.Fatalf("NewPersistentJobManager(jm1): %v", err)
	}
	job, err := jm1.Submit("check", map[string]any{"note": "first"}, func(ctx context.Context, report func(JobProgress)) (any, error) {
		p := 50
		report(JobProgress{Phase: "Halfway", Percent: &p})
		return map[string]any{"healthy": true}, nil
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if !jm1.Wait(time.Now().Add(5 * time.Second)) {
		t.Fatal("job did not complete in time")
	}

	// Simulate an interrupted running job saved on disk
	block := make(chan struct{})
	started := make(chan struct{})
	runningJob, err := jm1.Submit("repair", map[string]any{"dir": "abc"}, func(ctx context.Context, report func(JobProgress)) (any, error) {
		close(started)
		select {
		case <-block:
		case <-ctx.Done():
		}
		return nil, ctx.Err()
	})
	if err != nil {
		t.Fatalf("submit running: %v", err)
	}
	<-started

	// Load from disk into a fresh JobManager (simulates daemon restart while job was running)
	jm2, err := NewPersistentJobManager(path)
	if err != nil {
		t.Fatalf("NewPersistentJobManager(jm2): %v", err)
	}
	close(block)
	jm1.Wait(time.Now().Add(5 * time.Second))

	j1, ok := jm2.Get(job.ID)
	if !ok || j1.State != "succeeded" {
		t.Fatalf("expected persisted succeeded job, got ok=%v job=%+v", ok, j1)
	}
	j2, ok := jm2.Get(runningJob.ID)
	if !ok || j2.State != "failed" || j2.Error["error"] != "interrupted" {
		t.Fatalf("expected interrupted job marked failed, got ok=%v job=%+v", ok, j2)
	}
}

func TestJobCancelAndDiscardBusyGuard(t *testing.T) {
	rig := newTestRig(t)

	// Create a dummy candidate file so /api/recovery/discard has a real target
	candName := "cand-20261209T000000Z-deadbeef.db"
	candPath := filepath.Join(rig.svc.CandidatesDir, candName)
	if err := os.WriteFile(candPath, []byte("not-a-db"), 0o600); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	job, err := rig.svc.Jobs.Submit("check", map[string]any{}, func(ctx context.Context, report func(JobProgress)) (any, error) {
		p := 33
		report(JobProgress{Phase: "Scanning", Detail: "Scanning test store", Percent: &p, Current: 1, Total: 3})
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	<-started

	// GET /api/status must expose running_job_info with progress
	st, statusDoc := rig.adminJSON("GET", "/api/status", nil)
	if st != 200 {
		t.Fatalf("status: %d %v", st, statusDoc)
	}
	svcDoc := statusDoc["service"].(map[string]any)
	info, _ := svcDoc["running_job_info"].(map[string]any)
	if info == nil || info["id"] != job.ID {
		t.Fatalf("expected running_job_info for %s, got %v", job.ID, svcDoc["running_job_info"])
	}
	prog, _ := info["progress"].(map[string]any)
	if prog == nil || prog["phase"] != "Scanning" || prog["percent"] != float64(33) {
		t.Fatalf("unexpected progress in running_job_info: %v", prog)
	}

	// POST /api/recovery/discard must be rejected with 409 busy while job is running
	st, disc := rig.adminJSON("POST", "/api/recovery/discard", map[string]any{"candidate": candName})
	if st != 409 || disc["error"] != "busy" {
		t.Fatalf("expected 409 busy on discard during running job, got %d %v", st, disc)
	}

	// Cancel unknown job -> 404
	st, _ = rig.adminJSON("POST", "/api/jobs/nonexistent/cancel", map[string]any{})
	if st != 404 {
		t.Fatalf("cancel unknown job: expected 404, got %d", st)
	}

	// Cancel running job -> 200 and state transitions to cancelled
	st, cancelRes := rig.adminJSON("POST", "/api/jobs/"+job.ID+"/cancel", map[string]any{})
	if st != 200 || cancelRes["id"] != job.ID {
		t.Fatalf("cancel running job: %d %v", st, cancelRes)
	}
	if !rig.svc.Jobs.Wait(time.Now().Add(5 * time.Second)) {
		t.Fatal("cancelled job did not terminate")
	}
	st, finalJob := rig.adminJSON("GET", "/api/jobs/"+job.ID, nil)
	if st != 200 || finalJob["state"] != "cancelled" {
		t.Fatalf("expected cancelled state, got %d %v", st, finalJob)
	}

	// Cancelling an already finished job -> 409
	st, _ = rig.adminJSON("POST", "/api/jobs/"+job.ID+"/cancel", map[string]any{})
	if st != 409 {
		t.Fatalf("cancel finished job: expected 409, got %d", st)
	}

	// Discard now succeeds once idle
	st, disc = rig.adminJSON("POST", "/api/recovery/discard", map[string]any{"candidate": candName})
	if st != 200 {
		t.Fatalf("discard when idle: %d %v", st, disc)
	}
}

func TestCandidateMetadataAndProgressEndToEnd(t *testing.T) {
	rig := newTestRig(t)

	// Register stores and create directory + file
	if st, res := rig.adminJSON("POST", "/api/stores", map[string]any{"path": rig.storeA}); st != 200 {
		t.Fatalf("register A: %d %v", st, res)
	}
	if st, res := rig.adminJSON("POST", "/api/stores", map[string]any{"path": rig.storeB}); st != 200 {
		t.Fatalf("register B: %d %v", st, res)
	}
	st, dirRes := rig.adminJSON("POST", "/api/dirs", map[string]any{"name": "photos", "replicas": 2})
	if st != 200 {
		t.Fatalf("mkdir: %d %v", st, dirRes)
	}

	// Trigger rebuild via admin API
	st, job := rig.adminJSON("POST", "/api/recovery/rebuild", map[string]any{
		"store_paths": []string{rig.storeA, rig.storeB},
	})
	if st != 202 {
		t.Fatalf("rebuild submit: %d %v", st, job)
	}
	jobID := job["id"].(string)

	deadline := time.Now().Add(15 * time.Second)
	var doneJob map[string]any
	for time.Now().Before(deadline) {
		st, j := rig.adminJSON("GET", "/api/jobs/"+jobID, nil)
		if st == 200 && j["state"] != "running" {
			doneJob = j
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if doneJob == nil || doneJob["state"] != "succeeded" {
		t.Fatalf("rebuild job did not succeed: %v", doneJob)
	}
	// Completed job should have 100% progress recorded
	prog, _ := doneJob["progress"].(map[string]any)
	if prog == nil || prog["percent"] != float64(100) {
		t.Fatalf("expected 100%% progress on completed job, got %v", prog)
	}

	// GET /api/recovery/candidates must expose parsed SQLite metadata
	st, candDoc := rig.adminJSON("GET", "/api/recovery/candidates", nil)
	if st != 200 {
		t.Fatalf("candidates: %d %v", st, candDoc)
	}
	cands, _ := candDoc["candidates"].([]any)
	if len(cands) != 1 {
		t.Fatalf("expected 1 candidate, got %v", cands)
	}
	c := cands[0].(map[string]any)
	if c["readable"] != true || c["complete"] != true {
		t.Fatalf("expected readable=true and complete=true, got %v", c)
	}
	if c["store_count"] != float64(2) || c["dir_count"] != float64(1) {
		t.Fatalf("unexpected counts in candidate metadata: %v", c)
	}
	states, _ := c["dir_states"].(map[string]any)
	if states == nil || states["ok"] != float64(1) {
		t.Fatalf("expected dir_states.ok=1, got %v", c["dir_states"])
	}
}
