package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"os"
	"sync"
	"time"
)

const MaxJobHistory = 100

var ErrJobBusy = errors.New("job busy")
var ErrJobsClosed = errors.New("shutting down")
var ErrJobNotRunning = errors.New("job not running")

type JobProgress struct {
	Phase     string  `json:"phase"`
	Detail    string  `json:"detail,omitempty"`
	Percent   *int    `json:"percent,omitempty"`
	Current   int64   `json:"current,omitempty"`
	Total     int64   `json:"total,omitempty"`
	UpdatedAt float64 `json:"updated_at"`
}

func (p *JobProgress) clone() *JobProgress {
	if p == nil {
		return nil
	}
	cp := *p
	if p.Percent != nil {
		v := *p.Percent
		cp.Percent = &v
	}
	return &cp
}

type Job struct {
	ID         string         `json:"id"`
	Kind       string         `json:"kind"`
	Params     map[string]any `json:"params"`
	State      string         `json:"state"`
	StartedAt  float64        `json:"started_at"`
	FinishedAt *float64       `json:"finished_at"`
	Progress   *JobProgress   `json:"progress,omitempty"`
	Result     any            `json:"result"`
	Error      map[string]any `json:"error"`
}

func (j *Job) clone() Job {
	c := *j
	if j.FinishedAt != nil {
		v := *j.FinishedAt
		c.FinishedAt = &v
	}
	c.Progress = j.Progress.clone()
	return c
}

type JobManager struct {
	mu         sync.Mutex
	path       string
	jobs       map[string]*Job
	order      []string
	running    string
	cancelling bool
	cancelFn   context.CancelFunc
	closed     bool
	doneCh     chan struct{}
}

func NewJobManager() *JobManager {
	return &JobManager{
		jobs: make(map[string]*Job),
	}
}

func NewPersistentJobManager(path string) *JobManager {
	m := &JobManager{
		path: path,
		jobs: make(map[string]*Job),
	}
	m.loadLocked()
	return m
}

func (m *JobManager) loadLocked() {
	if m.path == "" {
		return
	}
	raw, err := os.ReadFile(m.path)
	if err != nil {
		return
	}
	var saved []Job
	if err := json.Unmarshal(raw, &saved); err != nil {
		log.Printf("WARNING okdisk.jobs: ignoring unreadable job history at %s: %v", m.path, err)
		return
	}
	if len(saved) > MaxJobHistory {
		saved = saved[len(saved)-MaxJobHistory:]
	}
	now := float64(time.Now().UnixNano()) / 1e9
	changed := false
	for i := range saved {
		j := saved[i]
		if j.ID == "" {
			continue
		}
		if j.Params == nil {
			j.Params = map[string]any{}
		}
		if j.State == "running" {
			j.State = "failed"
			t := now
			j.FinishedAt = &t
			j.Error = map[string]any{
				"error":   "interrupted",
				"message": "daemon restarted while operation was running",
			}
			changed = true
		}
		cp := j
		m.jobs[cp.ID] = &cp
		m.order = append(m.order, cp.ID)
	}
	if changed {
		m.persistLocked()
	}
}

func (m *JobManager) persistLocked() {
	if m.path == "" {
		return
	}
	out := make([]Job, 0, len(m.order))
	for _, id := range m.order {
		if j, ok := m.jobs[id]; ok {
			out = append(out, j.clone())
		}
	}
	data, err := json.Marshal(out)
	if err != nil {
		log.Printf("WARNING okdisk.jobs: marshal job history failed: %v", err)
		return
	}
	if err := AtomicWrite(m.path, data, 0o600); err != nil {
		log.Printf("WARNING okdisk.jobs: save job history failed: %v", err)
	}
}

func (m *JobManager) Submit(kind string, params map[string]any, fn func(ctx context.Context, report func(JobProgress)) (any, error)) (Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return Job{}, ErrJobsClosed
	}
	if m.running != "" {
		return Job{}, ErrJobBusy
	}
	var rb [8]byte
	_, _ = rand.Read(rb[:])
	id := hex.EncodeToString(rb[:])
	if params == nil {
		params = map[string]any{}
	}
	now := float64(time.Now().UnixNano()) / 1e9
	zero := 0
	j := &Job{
		ID:        id,
		Kind:      kind,
		Params:    params,
		State:     "running",
		StartedAt: now,
		Progress: &JobProgress{
			Phase:     "Starting",
			Detail:    "Starting operation",
			Percent:   &zero,
			UpdatedAt: now,
		},
	}
	m.jobs[id] = j
	m.order = append(m.order, id)
	for len(m.order) > MaxJobHistory {
		old := m.order[0]
		m.order = m.order[1:]
		if old != m.running {
			delete(m.jobs, old)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.running = id
	m.cancelling = false
	m.cancelFn = cancel
	done := make(chan struct{})
	m.doneCh = done
	m.persistLocked()
	snap := j.clone()

	report := func(p JobProgress) {
		if p.UpdatedAt == 0 {
			p.UpdatedAt = float64(time.Now().UnixNano()) / 1e9
		}
		m.mu.Lock()
		if j.State == "running" && (!m.cancelling || m.running != id) {
			j.Progress = p.clone()
		}
		m.mu.Unlock()
	}

	go func() {
		defer close(done)
		defer cancel()
		res, err := fn(ctx, report)
		finished := float64(time.Now().UnixNano()) / 1e9
		m.mu.Lock()
		defer m.mu.Unlock()
		j.FinishedAt = &finished
		if ctx.Err() != nil {
			j.State = "cancelled"
			j.Error = map[string]any{
				"error":   "cancelled",
				"message": "operation was cancelled",
			}
			j.Progress = &JobProgress{
				Phase:     "Cancelled",
				Detail:    "Operation was cancelled",
				UpdatedAt: finished,
			}
		} else if err != nil {
			j.State = "failed"
			var ce *CliError
			if errors.As(err, &ce) {
				j.Error = map[string]any{
					"error":   ce.Code,
					"message": ce.Error(),
					"payload": ce.Payload,
				}
			} else {
				log.Printf("ERROR okdisk.jobs: job %s (%s) crashed: %v", id, kind, err)
				j.Error = map[string]any{
					"error":   "internal_error",
					"message": err.Error(),
				}
			}
		} else {
			j.State = "succeeded"
			j.Result = res
			hundred := 100
			phase := "Completed"
			detail := ""
			if j.Progress != nil {
				if j.Progress.Phase != "" {
					phase = j.Progress.Phase
				}
				detail = j.Progress.Detail
			}
			j.Progress = &JobProgress{
				Phase:     phase,
				Detail:    detail,
				Percent:   &hundred,
				UpdatedAt: finished,
			}
		}
		if m.running == id {
			m.running = ""
			m.cancelling = false
			m.cancelFn = nil
		}
		m.persistLocked()
	}()

	return snap, nil
}

func (m *JobManager) Cancel(id string) (Job, bool, error) {
	m.mu.Lock()
	j, ok := m.jobs[id]
	if !ok {
		m.mu.Unlock()
		return Job{}, false, nil
	}
	if m.running != id || j.State != "running" || m.cancelFn == nil {
		snap := j.clone()
		m.mu.Unlock()
		return snap, true, ErrJobNotRunning
	}
	cancel := m.cancelFn
	m.cancelling = true
	j.Progress = &JobProgress{
		Phase:     "Cancelling",
		Detail:    "Stopping operation…",
		UpdatedAt: float64(time.Now().UnixNano()) / 1e9,
	}
	snap := j.clone()
	m.mu.Unlock()
	cancel()
	return snap, true, nil
}

func (m *JobManager) CancelRunning() {
	m.mu.Lock()
	cancel := m.cancelFn
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (m *JobManager) WithExclusiveMaintenance(fn func() error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrJobsClosed
	}
	if m.running != "" {
		return ErrJobBusy
	}
	return fn()
}

func (m *JobManager) Get(id string) (Job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok {
		return Job{}, false
	}
	return j.clone(), true
}

func (m *JobManager) List() []Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Job, 0, len(m.order))
	for i := len(m.order) - 1; i >= 0; i-- {
		if j, ok := m.jobs[m.order[i]]; ok {
			out = append(out, j.clone())
		}
	}
	return out
}

func (m *JobManager) RunningID() *string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running == "" {
		return nil
	}
	id := m.running
	return &id
}

func (m *JobManager) RunningJob() *Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running == "" {
		return nil
	}
	j, ok := m.jobs[m.running]
	if !ok {
		return nil
	}
	cp := j.clone()
	return &cp
}

func (m *JobManager) Close() {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
}

func (m *JobManager) Wait(deadline time.Time) bool {
	m.mu.Lock()
	done := m.doneCh
	running := m.running
	m.mu.Unlock()
	if running == "" || done == nil {
		return true
	}
	rem := time.Until(deadline)
	if rem <= 0 {
		return false
	}
	timer := time.NewTimer(rem)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}
