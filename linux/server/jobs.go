package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"regexp"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"
)

const MaxJobHistory = 100

var (
	jobIDRe = regexp.MustCompile(`^[0-9a-f]{16}$`)

	ErrJobBusy       = errors.New("job busy")
	ErrJobsClosed    = errors.New("shutting down")
	ErrJobNotRunning = errors.New("job not running")
	ErrJobPersist    = errors.New("could not save job history")
)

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

func validJobState(s string) bool {
	switch s {
	case "running", "succeeded", "failed", "cancelled":
		return true
	}
	return false
}

func validFiniteFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

// validateJobsData strictly parses and validates a jobs.json file. Any malformed JSON, non-array,
// invalid/duplicate ID, empty or >24-byte kind, unknown state, wrong field type, or non-finite
// timestamp returns a *SetupError without modifying the file.
func validateJobsData(raw []byte, path string) ([]Job, error) {
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return nil, setupErrorf("job history %s is not valid JSON (not a JSON array; left untouched)", path)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var arr []any
	if err := dec.Decode(&arr); err != nil || arr == nil {
		return nil, setupErrorf("job history %s is not valid JSON (not a JSON array; left untouched)", path)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, setupErrorf("job history %s is not valid JSON (not a JSON array; left untouched)", path)
	}
	seen := make(map[string]bool, len(arr))
	out := make([]Job, 0, len(arr))
	for i, item := range arr {
		obj, ok := item.(map[string]any)
		if !ok || obj == nil {
			return nil, setupErrorf("job history %s holds an entry this daemon cannot keep (entry %d is not an object, left untouched)", path, i)
		}
		id, ok := obj["id"].(string)
		if !ok || !jobIDRe.MatchString(id) {
			return nil, setupErrorf("job history %s holds an entry this daemon cannot keep (invalid id, left untouched)", path)
		}
		if seen[id] {
			return nil, setupErrorf("job history %s holds the same job id twice (%s, left untouched)", path, id)
		}
		seen[id] = true

		kind, ok := obj["kind"].(string)
		if !ok || kind == "" || len(kind) > 24 {
			return nil, setupErrorf("job history %s holds an entry this daemon cannot keep (invalid kind, left untouched)", path)
		}
		state, ok := obj["state"].(string)
		if !ok || !validJobState(state) {
			return nil, setupErrorf("job history %s holds an entry this daemon cannot keep (invalid state, left untouched)", path)
		}
		if rawParams, has := obj["params"]; has && rawParams != nil {
			if _, ok := rawParams.(map[string]any); !ok {
				return nil, setupErrorf("job history %s holds an entry this daemon cannot keep (params must be an object, left untouched)", path)
			}
		}
		if rawStart, has := obj["started_at"]; has {
			if _, ok := validFiniteFloat(rawStart); !ok {
				return nil, setupErrorf("job history %s holds an entry this daemon cannot keep (invalid started_at, left untouched)", path)
			}
		}
		if rawFin, has := obj["finished_at"]; has && rawFin != nil {
			if _, ok := validFiniteFloat(rawFin); !ok {
				return nil, setupErrorf("job history %s holds an entry this daemon cannot keep (invalid finished_at, left untouched)", path)
			}
		}
		if rawErr, has := obj["error"]; has && rawErr != nil {
			if _, ok := rawErr.(map[string]any); !ok {
				return nil, setupErrorf("job history %s holds an entry this daemon cannot keep (error must be an object, left untouched)", path)
			}
		}
		if rawProg, has := obj["progress"]; has && rawProg != nil {
			pm, ok := rawProg.(map[string]any)
			if !ok {
				return nil, setupErrorf("job history %s holds an entry this daemon cannot keep (progress must be an object, left untouched)", path)
			}
			if ph, hasPh := pm["phase"]; hasPh {
				if _, ok := ph.(string); !ok {
					return nil, setupErrorf("job history %s holds an entry this daemon cannot keep (progress.phase must be a string, left untouched)", path)
				}
			}
			if dt, hasDt := pm["detail"]; hasDt && dt != nil {
				if _, ok := dt.(string); !ok {
					return nil, setupErrorf("job history %s holds an entry this daemon cannot keep (progress.detail must be a string, left untouched)", path)
				}
			}
			if pct, hasPct := pm["percent"]; hasPct && pct != nil {
				n, ok := pct.(json.Number)
				if !ok {
					return nil, setupErrorf("job history %s holds an entry this daemon cannot keep (progress.percent must be an integer, left untouched)", path)
				}
				if _, perr := strconv.ParseInt(n.String(), 10, 64); perr != nil {
					return nil, setupErrorf("job history %s holds an entry this daemon cannot keep (progress.percent must be an integer, left untouched)", path)
				}
			}
			if ua, hasUa := pm["updated_at"]; hasUa {
				if _, ok := validFiniteFloat(ua); !ok {
					return nil, setupErrorf("job history %s holds an entry this daemon cannot keep (invalid progress.updated_at, left untouched)", path)
				}
			}
		}

		// Decode cleanly into typed Job.
		entryBytes, err := json.Marshal(obj)
		if err != nil {
			return nil, setupErrorf("job history %s holds an entry this daemon cannot keep (left untouched)", path)
		}
		var j Job
		if err := json.Unmarshal(entryBytes, &j); err != nil {
			return nil, setupErrorf("job history %s holds an entry this daemon cannot keep (left untouched)", path)
		}
		if j.Params == nil {
			j.Params = map[string]any{}
		}
		out = append(out, j)
	}
	return out, nil
}

// NewPersistentJobManager strictly loads jobs.json if present (refusing symlinks, directories,
// unreadable, or invalid files with *SetupError without modifying anything). Running jobs from a
// previous process are marked failed/interrupted and persisted atomically.
func NewPersistentJobManager(path string) (*JobManager, error) {
	m := &JobManager{
		path: path,
		jobs: make(map[string]*Job),
	}
	if err := m.loadLocked(); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *JobManager) loadLocked() error {
	if m.path == "" {
		return nil
	}
	f, st, err := openOwned(m.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return setupErrorf("cannot open job history %s: %s", m.path, errText(err))
	}
	defer f.Close()
	if st.Size > jobsFileMax {
		return setupErrorf("job history %s is larger than this daemon reads", m.path)
	}
	raw, err := io.ReadAll(io.LimitReader(f, jobsFileMax+1))
	if err != nil {
		return setupErrorf("cannot read job history %s: %s", m.path, errText(err))
	}
	saved, err := validateJobsData(raw, m.path)
	if err != nil {
		return err
	}
	if len(saved) > MaxJobHistory {
		saved = saved[len(saved)-MaxJobHistory:]
	}
	now := float64(time.Now().UnixNano()) / 1e9
	changed := false
	for i := range saved {
		j := saved[i]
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
		if err := m.persistLocked(); err != nil {
			return setupErrorf("job history %s: cannot record interrupted jobs: %v", m.path, err)
		}
	}
	return nil
}

func (m *JobManager) persistLocked() error {
	if m.path == "" {
		return nil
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
		return fmt.Errorf("%w: %v", ErrJobPersist, err)
	}
	if err := AtomicWrite(m.path, data, 0o600); err != nil {
		log.Printf("WARNING okdisk.jobs: save job history failed: %v", err)
		return fmt.Errorf("%w: %v", ErrJobPersist, err)
	}
	return nil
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

	// Snapshot order/evictions so a failed durable persist rolls back cleanly before starting fn.
	prevOrder := append([]string(nil), m.order...)
	var evicted []*Job
	m.jobs[id] = j
	m.order = append(m.order, id)
	for len(m.order) > MaxJobHistory {
		old := m.order[0]
		m.order = m.order[1:]
		if old != m.running {
			if oj, ok := m.jobs[old]; ok {
				evicted = append(evicted, oj)
				delete(m.jobs, old)
			}
		}
	}
	if err := m.persistLocked(); err != nil {
		delete(m.jobs, id)
		m.order = prevOrder
		for _, oj := range evicted {
			m.jobs[oj.ID] = oj
		}
		return Job{}, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	m.running = id
	m.cancelling = false
	m.cancelFn = cancel
	done := make(chan struct{})
	m.doneCh = done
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
		if err == nil {
			// A command that already committed and exited 0 before cancel took effect wins over cancel.
			j.State = "succeeded"
			j.Result = res
			hundred := 100
			phase := "Completed"
			detail := ""
			if ctx.Err() != nil {
				detail = "Finished before the cancel took effect"
			} else if j.Progress != nil {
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
		} else if ctx.Err() != nil {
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
		} else {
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
		}
		if m.running == id {
			m.running = ""
			m.cancelling = false
			m.cancelFn = nil
		}
		_ = m.persistLocked()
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
