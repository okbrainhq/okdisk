package server

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log"
	"sync"
	"time"
)

const MaxJobHistory = 100

var ErrJobBusy = errors.New("job busy")
var ErrJobsClosed = errors.New("shutting down")

type Job struct {
	ID         string         `json:"id"`
	Kind       string         `json:"kind"`
	Params     map[string]any `json:"params"`
	State      string         `json:"state"`
	StartedAt  float64        `json:"started_at"`
	FinishedAt *float64       `json:"finished_at"`
	Result     any            `json:"result"`
	Error      map[string]any `json:"error"`
}

func (j *Job) clone() Job {
	c := *j
	if j.FinishedAt != nil {
		v := *j.FinishedAt
		c.FinishedAt = &v
	}
	return c
}

type JobManager struct {
	mu      sync.Mutex
	jobs    map[string]*Job
	order   []string
	running string
	closed  bool
	doneCh  chan struct{}
}

func NewJobManager() *JobManager {
	return &JobManager{
		jobs: make(map[string]*Job),
	}
}

func (m *JobManager) Submit(kind string, params map[string]any, fn func() (any, error)) (Job, error) {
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
	j := &Job{
		ID:        id,
		Kind:      kind,
		Params:    params,
		State:     "running",
		StartedAt: float64(time.Now().UnixNano()) / 1e9,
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
	m.running = id
	done := make(chan struct{})
	m.doneCh = done
	snap := j.clone()

	go func() {
		defer close(done)
		res, err := fn()
		now := float64(time.Now().UnixNano()) / 1e9
		m.mu.Lock()
		defer m.mu.Unlock()
		j.FinishedAt = &now
		if err != nil {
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
		}
		if m.running == id {
			m.running = ""
		}
	}()

	return snap, nil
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
