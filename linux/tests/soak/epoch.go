package soak

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"okdisk/tests/testutil"
)

type DirSpec struct {
	Name     string
	Replicas int
}

var DirLayout = []DirSpec{
	{"r1-a", 1},
	{"r1-b", 1},
	{"r2-a", 2},
	{"r2-b", 2},
	{"r2-c", 2},
	{"r3", 3},
}

type Epoch struct {
	Run        *Run
	Args       *Config
	Index      int
	Seed       string
	Root       string
	Stores     map[string]string
	StoreIDs   map[string]string
	State      string
	ServiceDir string
	Oracle     *Oracle
	OLock      sync.Mutex

	absentMu sync.RWMutex
	absent   string

	cvMu   sync.Mutex
	cv     *sync.Cond
	paused bool
	busy   int

	UPort       int
	Daemon      *Daemon
	DaemonUp    *Event
	StopWorkers *Event
	RepairLock  *TimedLock
	RepairHook  func(d string, timeout *float64) error

	LoadStartActive float64
	LastCleanup     float64
	JanitorRuns     int
	FinalStats      map[string]any

	workers []*Worker
}

func NewEpoch(run *Run, index int) *Epoch {
	root := filepath.Join(run.Root, fmt.Sprintf("epoch-%03d", index))
	stores := map[string]string{
		"A": filepath.Join(root, "A"),
		"B": filepath.Join(root, "B"),
		"C": filepath.Join(root, "C"),
	}
	ep := &Epoch{
		Run:         run,
		Args:        run.Args,
		Index:       index,
		Seed:        fmt.Sprintf("%s:e%d", run.Args.Seed, index),
		Root:        root,
		Stores:      stores,
		StoreIDs:    make(map[string]string),
		State:       filepath.Join(root, "state"),
		ServiceDir:  filepath.Join(root, "service"),
		Oracle:      NewOracle(),
		DaemonUp:    NewEvent(),
		StopWorkers: NewEvent(),
		RepairLock:  NewTimedLock(),
		LastCleanup: nowS(),
	}
	ep.cv = sync.NewCond(&ep.cvMu)
	return ep
}

func (e *Epoch) GetAbsent() string {
	e.absentMu.RLock()
	v := e.absent
	e.absentMu.RUnlock()
	return v
}

func (e *Epoch) SetAbsent(sid string) {
	e.absentMu.Lock()
	e.absent = sid
	e.absentMu.Unlock()
}

// Record appends to the external journal and applies dir/ack records to the in-memory oracle.
func (e *Epoch) Record(rec map[string]any) {
	rec["epoch"] = e.Index
	if err := e.Run.Journal.Append(rec); err != nil {
		e.Run.Fail(newSeriousFailure("journal append failed: "+err.Error(), nil), nil)
		return
	}
	t := strVal(rec["t"])
	if t == "dir" || t == "ack" {
		e.OLock.Lock()
		e.Oracle.Apply(rec)
		e.OLock.Unlock()
	}
}

// -- worker gate

func (e *Epoch) EnterOp() {
	e.cvMu.Lock()
	for e.paused && !e.StopWorkers.IsSet() {
		e.cv.Wait()
	}
	e.busy++
	e.cvMu.Unlock()
}

func (e *Epoch) ExitOp() {
	e.cvMu.Lock()
	e.busy--
	e.cv.Broadcast()
	e.cvMu.Unlock()
}

func (e *Epoch) Pause(timeoutSec float64) error {
	deadline := nowS() + timeoutSec
	done := make(chan struct{})
	defer close(done)
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				e.cvMu.Lock()
				e.cv.Broadcast()
				e.cvMu.Unlock()
			}
		}
	}()

	e.cvMu.Lock()
	defer e.cvMu.Unlock()
	e.paused = true
	for e.busy > 0 {
		if nowS() > deadline {
			return newSeriousFailure("workers did not quiesce (hung request?)", map[string]any{"busy": e.busy})
		}
		e.cv.Wait()
	}
	return nil
}

func (e *Epoch) Resume() {
	e.cvMu.Lock()
	e.paused = false
	e.cv.Broadcast()
	e.cvMu.Unlock()
}

// -- user API

func (e *Epoch) UHeaders(extra map[string]string) map[string]string {
	h := map[string]string{
		"Host": fmt.Sprintf("127.0.0.1:%d", e.UPort),
	}
	for k, v := range extra {
		h[k] = v
	}
	return h
}

func (e *Epoch) UPath(d string, p *string) string {
	if p == nil {
		return "/v1/dirs/" + d + "/files"
	}
	return "/v1/dirs/" + d + "/files/" + quotePath(*p)
}

func (e *Epoch) UReq(method, d string, p *string, body []byte, extra map[string]string, retryNotSent bool) (int, []byte, map[string]string, error) {
	deadline := nowS() + 600
	for {
		st, data, h, err := httpReqFn(e.UPort, method, e.UPath(d, p), body, e.UHeaders(extra), 300.0)
		if err != nil {
			var ns *NotSentError
			if errors.As(err, &ns) {
				if !retryNotSent || nowS() > deadline || e.Run.Failed.IsSet() {
					return 0, nil, nil, err
				}
				e.DaemonUp.Wait(1.0)
				sleepFn(50 * time.Millisecond)
				continue
			}
			return 0, nil, nil, err
		}
		return st, data, h, nil
	}
}

// Repair submits an admin repair job. If timeout is nil, waits unboundedly on the repair lock.
// If timeout is non-nil, both the lock wait and the job share that deadline; expiry returns *TimeoutError.
func (e *Epoch) Repair(d string, timeout *float64) (map[string]any, error) {
	if e.RepairHook != nil {
		err := e.RepairHook(d, timeout)
		return nil, err
	}
	var job map[string]any
	var err error
	if timeout == nil {
		e.RepairLock.Lock()
		job, err = e.Daemon.Job("/api/repair", map[string]any{"dir": d}, 900.0)
		e.RepairLock.Unlock()
		if err != nil {
			return nil, err
		}
	} else {
		t := *timeout
		tEnd := nowS() + t
		if !e.RepairLock.Acquire(math.Max(0.0, t)) {
			return nil, &TimeoutError{Msg: fmt.Sprintf("repair %s: lock wait exceeded %.1fs", d, t)}
		}
		job, err = e.Daemon.Job("/api/repair", map[string]any{"dir": d}, math.Max(0.0, tEnd-nowS()))
		e.RepairLock.Unlock()
		if err != nil {
			var jt *JobTimeoutError
			if errors.As(err, &jt) || strings.Contains(err.Error(), "timed out") {
				return nil, &TimeoutError{Msg: fmt.Sprintf("repair %s: %v", d, err)}
			}
			var ue *UncertainError
			var ns *NotSentError
			if (errors.As(err, &ue) || errors.As(err, &ns)) && nowS() >= tEnd {
				return nil, &TimeoutError{Msg: fmt.Sprintf("repair %s: %v", d, err)}
			}
			return nil, err
		}
	}
	e.Run.Metrics.Event("repair_jobs", 1)
	if strVal(job["state"]) != "succeeded" {
		e.Run.Metrics.Anomaly(fmt.Sprintf("repair %s failed: %v", d, job["error"]))
	}
	return job, nil
}

// -- setup

func (e *Epoch) Setup() error {
	if err := os.MkdirAll(e.Root, 0o755); err != nil {
		return err
	}
	for _, n := range []string{"A", "B", "C"} {
		if err := os.MkdirAll(e.Stores[n], 0o755); err != nil {
			return err
		}
	}
	dmn, err := NewDaemon(e.Run.CLI, e.Run.DaemonBin, e.State, e.ServiceDir, filepath.Join(e.Root, "okdiskd.log"), e.Args)
	if err != nil {
		return err
	}
	e.Daemon = dmn
	if err := e.Daemon.Start(30.0); err != nil {
		return err
	}
	e.DaemonUp.Set()

	for _, n := range []string{"A", "B", "C"} {
		st, obj, err := e.Daemon.Admin("POST", "/api/stores", map[string]any{"path": e.Stores[n]}, 300.0)
		if err != nil {
			return fmt.Errorf("register %s: %w", n, err)
		}
		if st != 200 {
			return fmt.Errorf("register %s: %d %v", n, st, obj)
		}
		e.StoreIDs[n] = strVal(obj["id"])
	}

	uport, err := freePort()
	if err != nil {
		return err
	}
	e.UPort = uport
	st, obj, err := e.Daemon.Admin("PUT", "/api/listener", map[string]any{
		"enabled":          true,
		"host":             "127.0.0.1",
		"port":             e.UPort,
		"max_upload_bytes": e.Args.MaxUpload,
	}, 300.0)
	if err != nil {
		return fmt.Errorf("listener: %w", err)
	}
	statusMap, _ := obj["status"].(map[string]any)
	if st != 200 || !boolValExact(statusMap["running"]) {
		return fmt.Errorf("listener: %d %v", st, obj)
	}

	e.Record(map[string]any{
		"t":      "epoch",
		"seed":   e.Seed,
		"stores": e.StoreIDs,
	})

	for _, spec := range DirLayout {
		payload, _ := json.Marshal(map[string]any{
			"name":     fmt.Sprintf("e%d-%s", e.Index, spec.Name),
			"replicas": spec.Replicas,
		})
		st, data, _, err := httpReqFn(e.UPort, "POST", "/v1/dirs", payload, e.UHeaders(map[string]string{
			"Content-Type": "application/json",
		}), 300.0)
		if err != nil {
			return fmt.Errorf("mkdir %s: %w", spec.Name, err)
		}
		dobj := parseJSONLoose(data)
		stores := stringSliceAny(dobj["stores"])
		if st != 201 || !hasInt64(dobj, "generation", 1) || len(stores) != spec.Replicas {
			return fmt.Errorf("mkdir %s: %d %v", spec.Name, st, dobj)
		}
		e.Record(map[string]any{
			"t":        "dir",
			"dir":      strVal(dobj["id"]),
			"name":     strVal(dobj["name"]),
			"replicas": spec.Replicas,
			"stores":   stores,
		})
	}
	return nil
}

func stringSliceAny(v any) []string {
	switch s := v.(type) {
	case []string:
		return s
	case []any:
		out := make([]string, 0, len(s))
		for _, x := range s {
			if str, ok := x.(string); ok {
				out = append(out, str)
			}
		}
		return out
	}
	return nil
}

func (e *Epoch) MembersAbsent(d string) (int, int) {
	a := e.GetAbsent()
	e.OLock.Lock()
	stores := e.Oracle.Dirs[d].Stores
	e.OLock.Unlock()
	if a == "" {
		return 0, len(stores)
	}
	cnt := 0
	for _, s := range stores {
		if s == a {
			cnt++
		}
	}
	return cnt, len(stores)
}

type fileTuple struct {
	sha  string
	size int64
}

// Sweep verifies every live file, every tombstone, and every listing over HTTP.
func (e *Epoch) Sweep(label string, port int, strictGen bool) (int, int, error) {
	if port == 0 {
		port = e.UPort
	}
	h := map[string]string{"Host": fmt.Sprintf("127.0.0.1:%d", port)}
	t0 := nowS()
	nlive, ndead := 0, 0
	var nbytes int64

	type pathItem struct {
		key PathKey
		val OraclePath
	}
	e.OLock.Lock()
	items := make([]pathItem, 0, len(e.Oracle.Paths))
	for k, v := range e.Oracle.Paths {
		cp := *v
		items = append(items, pathItem{key: k, val: cp})
	}
	dirs := make([]string, 0, len(e.Oracle.Dirs))
	for d := range e.Oracle.Dirs {
		dirs = append(dirs, d)
	}
	e.OLock.Unlock()

	sort.Slice(items, func(i, j int) bool {
		if items[i].key.Dir != items[j].key.Dir {
			return items[i].key.Dir < items[j].key.Dir
		}
		return items[i].key.Path < items[j].key.Path
	})
	sort.Strings(dirs)

	for _, d := range dirs {
		st, data, _, err := httpReqFn(port, "GET", e.UPath(d, nil), nil, h, 300.0)
		if err != nil {
			return 0, 0, newSeriousFailure(fmt.Sprintf("[%s] list %s transport error: %v", label, d, err), nil)
		}
		if st != 200 {
			return 0, 0, newSeriousFailure(fmt.Sprintf("[%s] list %s -> %d", label, d, st), map[string]any{"body": parseJSONLoose(data)})
		}
		bodyObj := parseJSONLoose(data)
		got := make(map[string]fileTuple)
		if files, ok := bodyObj["files"].([]any); ok {
			for _, f := range files {
				fm, _ := f.(map[string]any)
				sz, _ := int64FromAny(fm["size"])
				got[strVal(fm["path"])] = fileTuple{sha: strVal(fm["sha256"]), size: sz}
			}
		}
		want := make(map[string]fileTuple)
		for _, it := range items {
			if it.key.Dir == d && it.val.Live {
				want[it.key.Path] = fileTuple{sha: *it.val.SHA, size: *it.val.Size}
			}
		}
		if !equalFileMaps(got, want) {
			extra, missing, differ := diffFileMaps(got, want)
			return 0, 0, newSeriousFailure(fmt.Sprintf("[%s] listing mismatch in %s", label, d), map[string]any{
				"extra":   extra,
				"missing": missing,
				"differ":  differ,
			})
		}
	}

	for _, it := range items {
		d, p := it.key.Dir, it.key.Path
		v := it.val
		st, data, hdr, err := httpReqFn(port, "GET", e.UPath(d, &p), nil, h, 300.0)
		if err != nil {
			return 0, 0, newSeriousFailure(fmt.Sprintf("[%s] get %s/%s transport error: %v", label, d, p, err), nil)
		}
		if v.Live {
			sum := sha256.Sum256(data)
			sha := hex.EncodeToString(sum[:])
			if st != 200 || sha != *v.SHA || int64(len(data)) != *v.Size {
				var bodyStr any
				if st != 200 {
					bodyStr = truncStr(string(data), 300)
				}
				return 0, 0, newSeriousFailure(fmt.Sprintf("[%s] live file mismatch", label), map[string]any{
					"dir":       d,
					"path":      p,
					"status":    st,
					"want_sha":  *v.SHA,
					"got_sha":   sha,
					"want_size": *v.Size,
					"got_size":  len(data),
					"body":      bodyStr,
				})
			}
			if hdr["x-content-sha256"] != *v.SHA {
				return 0, 0, newSeriousFailure(fmt.Sprintf("[%s] header sha mismatch", label), map[string]any{"dir": d, "path": p})
			}
			if strictGen && v.Gen != nil {
				gotGen, gerr := strconv.ParseInt(hdr["x-okdisk-generation"], 10, 64)
				if gerr != nil {
					gotGen = -1
				}
				if gotGen != *v.Gen {
					return 0, 0, newSeriousFailure(fmt.Sprintf("[%s] generation mismatch", label), map[string]any{
						"dir":  d,
						"path": p,
						"want": *v.Gen,
						"got":  hdr["x-okdisk-generation"],
					})
				}
			}
			nlive++
			nbytes += int64(len(data))
		} else {
			if st != 404 {
				return 0, 0, newSeriousFailure(fmt.Sprintf("[%s] tombstone not 404 (resurrection?)", label), map[string]any{
					"dir":    d,
					"path":   p,
					"status": st,
					"body":   truncStr(string(data), 300),
				})
			}
			ndead++
		}
	}

	dt := nowS() - t0
	e.Run.Metrics.Event("sweeps", 1)
	e.Run.Metrics.Event("sweep_files_verified", int64(nlive))
	e.Run.Metrics.Event("sweep_tombstones_verified", int64(ndead))
	e.Run.Log(fmt.Sprintf("  sweep[%s] ok: %d live files (%.1f MiB) + %d tombstones + %d listings in %.1fs",
		label, nlive, float64(nbytes)/float64(MiB), ndead, len(dirs), dt))
	return nlive, ndead, nil
}

func equalFileMaps(a, b map[string]fileTuple) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || va != vb {
			return false
		}
	}
	return true
}

func diffFileMaps(got, want map[string]fileTuple) (extra, missing, differ []string) {
	for k, gv := range got {
		wv, ok := want[k]
		if !ok {
			extra = append(extra, k)
		} else if gv != wv {
			differ = append(differ, k)
		}
	}
	for k := range want {
		if _, ok := got[k]; !ok {
			missing = append(missing, k)
		}
	}
	sort.Strings(extra)
	sort.Strings(missing)
	sort.Strings(differ)
	if len(extra) > 10 {
		extra = extra[:10]
	}
	if len(missing) > 10 {
		missing = missing[:10]
	}
	if len(differ) > 10 {
		differ = differ[:10]
	}
	return extra, missing, differ
}

func (e *Epoch) CheckJob(label string) error {
	job, err := e.Daemon.Job("/api/check", nil, 900.0)
	if err != nil {
		return err
	}
	e.Run.Metrics.Event("check_jobs", 1)
	res, _ := job["result"].(map[string]any)
	if strVal(job["state"]) != "succeeded" || !boolValExact(res["healthy"]) {
		return newSeriousFailure(fmt.Sprintf("[%s] check not healthy", label), map[string]any{"job": job})
	}
	return nil
}

// -- chaos events

func (e *Epoch) EvRestart() error {
	if err := e.Pause(900.0); err != nil {
		return err
	}
	e.DaemonUp.Clear()
	rc, killed := e.Daemon.Stop(60.0)
	if killed || rc != 0 {
		msg := fmt.Sprintf("daemon graceful stop returned %d", rc)
		if killed {
			msg = "daemon graceful stop returned killed_after_timeout"
		}
		return newSeriousFailure(msg, nil)
	}
	if err := e.Daemon.Start(30.0); err != nil {
		return err
	}
	e.DaemonUp.Set()
	e.Run.Metrics.Event("restarts_graceful", 1)
	if _, _, err := e.Sweep("after graceful restart", 0, true); err != nil {
		return err
	}
	e.Resume()
	return nil
}

func (e *Epoch) EvKill(group bool) error {
	name := "kill_daemon"
	if group {
		name = "kill_group"
	}
	t0 := nowS()
	hit := false
	for nowS()-t0 < 10.0 {
		if len(orphanCLIPIDs(e.State)) > 0 {
			hit = true
			break
		}
		sleepFn(2 * time.Millisecond)
	}
	e.DaemonUp.Clear()
	e.Daemon.Kill(group)
	if hit {
		e.Run.Metrics.Event(name+"_with_cli_in_flight", 1)
	} else {
		e.Run.Metrics.Event(name+"_idle_cli", 1)
	}
	t0 = nowS()
	for len(orphanCLIPIDs(e.State)) > 0 {
		if nowS()-t0 > 300.0 {
			return newSeriousFailure("orphaned okdiskctl did not exit", map[string]any{"pids": orphanCLIPIDs(e.State)})
		}
		sleepFn(50 * time.Millisecond)
	}
	drained := nowS() - t0
	if err := e.Daemon.Start(30.0); err != nil {
		return err
	}
	e.DaemonUp.Set()
	e.Run.Metrics.Event(name, 1)
	if err := e.Pause(900.0); err != nil {
		return err
	}
	if err := e.ResolveInDoubt("after " + name); err != nil {
		return err
	}
	if _, _, err := e.Sweep("after "+name, 0, true); err != nil {
		return err
	}
	e.Run.Log(fmt.Sprintf("  %s: orphan drain %.2fs", name, drained))
	e.Resume()
	return nil
}

func (e *Epoch) ResolveInDoubt(label string) error {
	_, st, err := runCLI(e.Run.CLI, e.State, true, "status")
	if err != nil {
		return err
	}
	if dirs, ok := st["dirs"].([]any); ok {
		for _, item := range dirs {
			d, _ := item.(map[string]any)
			pending := strVal(d["pending_txid"])
			state := strVal(d["state"])
			if pending != "" || state != "ok" {
				e.Run.Metrics.Anomaly(fmt.Sprintf("[%s] dir %s state=%s pending=%v", label, strVal(d["id"]), state, d["pending_txid"]))
				if _, err := e.Repair(strVal(d["id"]), nil); err != nil {
					return err
				}
			}
		}
	}
	_, st, err = runCLI(e.Run.CLI, e.State, true, "status")
	if err != nil {
		return err
	}
	var bad []map[string]any
	if dirs, ok := st["dirs"].([]any); ok {
		for _, item := range dirs {
			d, _ := item.(map[string]any)
			if strVal(d["pending_txid"]) != "" || strVal(d["state"]) != "ok" {
				bad = append(bad, d)
			}
		}
	}
	if len(bad) > 0 {
		return newSeriousFailure(fmt.Sprintf("[%s] dirs not ok after repair", label), map[string]any{"dirs": bad})
	}
	return nil
}

func (e *Epoch) EvAbsence(name string, seconds float64) error {
	sid := e.StoreIDs[name]
	src := e.Stores[name]
	away := src + ".absent"
	if err := e.Pause(900.0); err != nil {
		return err
	}
	if err := os.Rename(src, away); err != nil {
		return err
	}
	e.SetAbsent(sid)
	e.Resume()
	e.Run.Metrics.Event("absences", 1)

	_, obj, err := e.Daemon.Admin("GET", "/api/status", nil, 300.0)
	if err != nil {
		return err
	}
	coreMap, _ := obj["core"].(map[string]any)
	var rec []map[string]any
	if stores, ok := coreMap["stores"].([]any); ok {
		for _, item := range stores {
			sm, _ := item.(map[string]any)
			if strVal(sm["id"]) == sid {
				rec = append(rec, sm)
			}
		}
	}
	if len(rec) == 0 || boolValExact(rec[0]["online"]) {
		return newSeriousFailure("absent store still reported online", map[string]any{"store": rec})
	}
	if err := e.LoadFor(seconds); err != nil {
		return err
	}
	if err := e.Pause(900.0); err != nil {
		return err
	}
	if err := os.Rename(away, src); err != nil {
		return err
	}
	e.SetAbsent("")
	if _, _, err := e.Sweep(fmt.Sprintf("after store %s returned", name), 0, true); err != nil {
		return err
	}
	e.Resume()
	return nil
}

// InjectFault is a NEGATIVE CONTROL ONLY (--self-test-fault): overwrite every replica of one live object
// behind the daemon's back; the next sweep must flag it as an integrity failure.
func (e *Epoch) InjectFault() error {
	if err := e.Pause(900.0); err != nil {
		return err
	}
	type liveItem struct {
		key PathKey
		val OraclePath
	}
	e.OLock.Lock()
	var live []liveItem
	for k, v := range e.Oracle.Paths {
		if v.Live && v.Size != nil && *v.Size > 0 {
			live = append(live, liveItem{key: k, val: *v})
		}
	}
	e.OLock.Unlock()
	if len(live) == 0 {
		return newSeriousFailure("self-test fault: no non-empty live file to corrupt", nil)
	}
	sort.Slice(live, func(i, j int) bool {
		if live[i].key.Dir != live[j].key.Dir {
			return live[i].key.Dir < live[j].key.Dir
		}
		return live[i].key.Path < live[j].key.Path
	})
	chosen := live[0]
	sha := *chosen.val.SHA
	n := 0
	for _, root := range e.Stores {
		obj := filepath.Join(root, "objects", sha[:2], sha)
		if _, err := os.Stat(obj); err == nil {
			if err := os.Chmod(obj, 0o600); err != nil {
				return err
			}
			fh, err := os.OpenFile(obj, os.O_RDWR, 0)
			if err != nil {
				return err
			}
			buf := make([]byte, 1)
			if _, err := fh.ReadAt(buf, 0); err != nil {
				_ = fh.Close()
				return err
			}
			buf[0] ^= 0xff
			if _, err := fh.WriteAt(buf, 0); err != nil {
				_ = fh.Close()
				return err
			}
			_ = fh.Close()
			n++
		}
	}
	e.Run.Log(fmt.Sprintf("  SELF-TEST: corrupted %d replica(s) of %s/%s (%s); expecting failure",
		n, chosen.key.Dir, chosen.key.Path, sha[:12]))
	if _, _, err := e.Sweep("self-test fault", 0, true); err != nil {
		return err
	}
	e.Resume()
	return nil
}

func (e *Epoch) Janitor() error {
	e.JanitorRuns++
	if err := e.Pause(900.0); err != nil {
		return err
	}
	defer e.Resume()
	return e.EvCleanup(e.JanitorRuns%4 == 0, 2, "janitor")
}

func (e *Epoch) EvCleanup(check bool, attempts int, label string) error {
	succeeded := false
	for attempt := 0; attempt < attempts; attempt++ {
		job, err := e.Daemon.Job("/api/cleanup/plan", nil, 900.0)
		if err != nil {
			return err
		}
		if strVal(job["state"]) != "succeeded" {
			errMap, _ := job["error"].(map[string]any)
			e.Run.Metrics.Err("cleanup_plan:" + fmt.Sprint(errMap["error"]))
			sleepFn(500 * time.Millisecond)
			continue
		}
		plan, _ := job["result"].(map[string]any)
		job, err = e.Daemon.Job("/api/cleanup/apply", map[string]any{
			"plan_id": strVal(plan["plan_id"]),
			"confirm": true,
		}, 900.0)
		if err != nil {
			return err
		}
		if strVal(job["state"]) != "succeeded" {
			errMap, _ := job["error"].(map[string]any)
			e.Run.Metrics.Err("cleanup_apply:" + fmt.Sprint(errMap["error"]))
			sleepFn(500 * time.Millisecond)
			continue
		}
		r, _ := job["result"].(map[string]any)
		moved := countField(r, "moved_to_trash")
		purged := countField(r, "purged")
		skipped := countField(r, "skipped")
		tag := strings.ReplaceAll(label, " ", "_")
		e.Run.Metrics.Event("cleanups_"+tag, 1)
		e.Run.Metrics.Event("cleanup_items_moved", moved)
		e.Run.Metrics.Event("cleanup_items_purged", purged)
		e.Run.Metrics.Event("cleanup_items_skipped", skipped)
		succeeded = true
		break
	}
	if !succeeded {
		e.Run.Metrics.Event("cleanup_gave_up_"+strings.ReplaceAll(label, " ", "_"), 1)
	}
	e.LastCleanup = nowS()
	if check {
		return e.CheckJob(fmt.Sprintf("after cleanup (%s)", label))
	}
	return nil
}

// -- load

func (e *Epoch) LoadFor(seconds float64) error {
	target := e.Run.Workload.Value() + seconds
	for e.Run.Workload.Value() < target {
		if e.GetAbsent() == "" && nowS()-e.LastCleanup >= e.Args.CleanupInterval {
			if err := e.Janitor(); err != nil {
				return err
			}
		}
		if e.Run.Failed.IsSet() {
			return newSeriousFailure("worker reported failure", nil)
		}
		if e.Run.DiskHard.IsSet() {
			return newSeriousFailure("disk hard bound exceeded", map[string]any{"peak": e.Run.GetDiskPeak()})
		}
		if e.Run.DiskSoft.IsSet() || e.Run.Workload.Value() >= e.Args.Duration {
			return nil
		}
		sleepFn(200 * time.Millisecond)
	}
	return nil
}

func (e *Epoch) RunLoad() (retErr error) {
	e.workers = make([]*Worker, e.Args.Workers)
	var wg sync.WaitGroup
	for i := 0; i < e.Args.Workers; i++ {
		w := NewWorker(e, i)
		e.workers[i] = w
		wg.Add(1)
		go w.Run(&wg)
	}

	rng := rand.New(rand.NewSource(seedFromString(e.Seed + ":events")))
	schedule := []string{"cleanup", "restart", "absent", "cleanup", "kill_daemon", "absent", "cleanup",
		"kill_group", "absent", "restart"}
	off := rng.Intn(len(schedule))
	epochStart := e.Run.Workload.Value()
	i := 0

	defer func() {
		if perr := e.Pause(900.0); perr != nil && retErr == nil {
			retErr = perr
		}
		e.StopWorkers.Set()
		e.Resume()
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(900 * time.Second):
		}
	}()

	for {
		elapsed := e.Run.Workload.Value() - epochStart
		if elapsed >= e.Args.EpochSeconds || e.Run.DiskSoft.IsSet() || e.Run.Workload.Value() >= e.Args.Duration {
			break
		}
		step := math.Min(e.Args.EventInterval, e.Args.EpochSeconds-elapsed)
		if err := e.LoadFor(step); err != nil {
			return err
		}
		if e.Run.DiskSoft.IsSet() || e.Run.Workload.Value() >= e.Args.Duration {
			break
		}
		ev := schedule[(off+i)%len(schedule)]
		if e.Args.SelfTestFault && i == 0 {
			ev = "self_test_fault"
		}
		i++
		t0 := nowS()
		var err error
		switch ev {
		case "self_test_fault":
			err = e.InjectFault()
		case "cleanup":
			err = e.EvCleanup(true, 4, "under load")
		case "restart":
			err = e.EvRestart()
		case "kill_daemon":
			err = e.EvKill(false)
		case "kill_group":
			err = e.EvKill(true)
		case "absent":
			name := []string{"A", "B", "C"}[rng.Intn(3)]
			e.Run.Log(fmt.Sprintf("  store %s absent for %.0fs of load", name, e.Args.AbsenceSeconds))
			err = e.EvAbsence(name, e.Args.AbsenceSeconds)
		}
		if err != nil {
			return err
		}
		e.Run.Log(fmt.Sprintf("  event %s done in %.1fs; workload-active %.0fs",
			ev, nowS()-t0, e.Run.Workload.Value()))
	}
	return nil
}

// -- final DB-less rebuild and comparison

func (e *Epoch) Final() error {
	m := e.Run.Metrics
	t0 := nowS()
	if err := e.ResolveInDoubt("epoch end"); err != nil {
		return err
	}
	if _, _, err := e.Sweep("epoch end, live DB", 0, true); err != nil {
		return err
	}
	if err := e.CheckJob("epoch end"); err != nil {
		return err
	}
	// Journal replay must reproduce the in-memory oracle exactly.
	replayed, err := ReplayOracle(e.Run.Journal.Path, e.Index)
	if err != nil {
		return err
	}
	e.OLock.Lock()
	memSnap := e.Oracle.Snapshot()
	e.OLock.Unlock()
	if replayed.Snapshot() != memSnap {
		return newSeriousFailure("journal replay differs from in-memory oracle", nil)
	}
	oracle := replayed
	for d := range oracle.Dirs {
		if oracle.MaxGen[d] > oracle.ExpectedGen(d) {
			return newSeriousFailure("acknowledged generation beyond expected head", map[string]any{"dir": d})
		}
	}
	_, live, err := runCLI(e.Run.CLI, e.State, true, "status")
	if err != nil {
		return err
	}
	liveGen := make(map[string]int64)
	if dirs, ok := live["dirs"].([]any); ok {
		for _, item := range dirs {
			dm, _ := item.(map[string]any)
			g, _ := int64FromAny(dm["generation"])
			liveGen[strVal(dm["id"])] = g
		}
	}
	for d := range oracle.Dirs {
		if liveGen[d] != oracle.ExpectedGen(d) {
			return newSeriousFailure("live head generation != oracle", map[string]any{
				"dir":  d,
				"live": liveGen[d],
				"want": oracle.ExpectedGen(d),
			})
		}
	}
	rc, killed := e.Daemon.Stop(60.0)
	e.DaemonUp.Clear()
	if killed || rc != 0 {
		msg := fmt.Sprintf("daemon graceful stop returned %d", rc)
		if killed {
			msg = "daemon graceful stop returned killed_after_timeout"
		}
		return newSeriousFailure(msg, nil)
	}
	liveDB := filepath.Join(e.State, "okdisk.db")
	if err := e.CompareDB(liveDB, oracle, "live DB"); err != nil {
		return err
	}
	liveHeads, err := DBHeads(liveDB)
	if err != nil {
		return err
	}

	rb := filepath.Join(e.Root, "rebuild")
	if err := os.MkdirAll(rb, 0o755); err != nil {
		return err
	}

	// 1) partial rebuilds: each 2-store subset (one replica absent)
	for _, missing := range []string{"A", "B", "C"} {
		var supplied []string
		for _, n := range []string{"A", "B", "C"} {
			if n != missing {
				supplied = append(supplied, n)
			}
		}
		cand := filepath.Join(rb, fmt.Sprintf("partial-no%s.db", missing))
		args := []string{"rebuild", cand}
		supIDs := make(map[string]bool)
		for _, n := range supplied {
			args = append(args, e.Stores[n])
			supIDs[e.StoreIDs[n]] = true
		}
		_, res, err := runCLI(e.Run.CLI, "", true, args...)
		if err != nil {
			return err
		}
		by := make(map[string]map[string]any)
		if dirs, ok := res["dirs"].([]any); ok {
			for _, item := range dirs {
				dm, _ := item.(map[string]any)
				by[strVal(dm["id"])] = dm
			}
		}
		for d, info := range oracle.Dirs {
			allSup := true
			anySup := false
			for _, s := range info.Stores {
				if supIDs[s] {
					anySup = true
				} else {
					allSup = false
				}
			}
			got := by[d]
			if allSup {
				if got == nil || strVal(got["state"]) != "ok" || !hasInt64(got, "generation", oracle.ExpectedGen(d)) {
					return newSeriousFailure("partial rebuild: fully supplied dir not ok at head", map[string]any{
						"missing": missing, "dir": d, "got": got,
					})
				}
			} else if anySup {
				if got == nil || strVal(got["state"]) != "partial" || !boolValExact(got["latest_unknown"]) ||
					!hasInt64(got, "generation", oracle.ExpectedGen(d)) {
					return newSeriousFailure("partial rebuild: dir with absent member not partial@head", map[string]any{
						"missing": missing, "dir": d, "got": got,
					})
				}
			} else {
				if got != nil && strVal(got["state"]) != "unavailable" {
					return newSeriousFailure("partial rebuild: dir with no supplied member claims state", map[string]any{
						"missing": missing, "dir": d, "got": got,
					})
				}
			}
		}
		if boolValExact(res["complete"]) {
			return newSeriousFailure("partial rebuild reported complete", map[string]any{"missing": missing})
		}
		if err := os.Remove(cand); err != nil {
			return err
		}
		m.Event("partial_rebuilds", 1)
	}

	// 2) DB-less: move the whole STATE aside; rebuild from A/B/C only (shuffled order)
	retired := e.State + ".retired"
	if err := os.Rename(e.State, retired); err != nil {
		return err
	}
	order := []string{"A", "B", "C"}
	ordRNG := rand.New(rand.NewSource(seedFromString(e.Seed + ":order")))
	ordRNG.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
	cand := filepath.Join(rb, "full.db")
	args := []string{"rebuild", cand}
	for _, n := range order {
		args = append(args, e.Stores[n])
	}
	_, res, err := runCLI(e.Run.CLI, "", true, args...)
	if err != nil {
		return err
	}
	if !boolValExact(res["complete"]) {
		return newSeriousFailure("full rebuild not complete", map[string]any{"res": res})
	}
	by := make(map[string]map[string]any)
	if dirs, ok := res["dirs"].([]any); ok {
		for _, item := range dirs {
			dm, _ := item.(map[string]any)
			by[strVal(dm["id"])] = dm
		}
	}
	if len(by) != len(oracle.Dirs) {
		return newSeriousFailure("full rebuild dir set differs", map[string]any{
			"got":  sortedMapKeys(by),
			"want": sortedOracleDirs(oracle.Dirs),
		})
	}
	for d := range oracle.Dirs {
		g, ok := by[d]
		if !ok {
			return newSeriousFailure("full rebuild dir set differs", map[string]any{
				"got":  sortedMapKeys(by),
				"want": sortedOracleDirs(oracle.Dirs),
			})
		}
		if strVal(g["state"]) != "ok" || !hasInt64(g, "generation", oracle.ExpectedGen(d)) || strVal(g["head"]) != liveHeads[d] {
			return newSeriousFailure("full rebuild dir mismatch", map[string]any{
				"dir":       d,
				"got":       g,
				"want_gen":  oracle.ExpectedGen(d),
				"live_head": liveHeads[d],
			})
		}
	}
	if err := e.CompareDB(cand, oracle, "DB-less rebuild candidate"); err != nil {
		return err
	}

	// 3) promote into an EMPTY state, serve with a fresh daemon, verify everything over HTTP
	state2 := filepath.Join(e.Root, "state2")
	if err := os.MkdirAll(state2, 0o755); err != nil {
		return err
	}
	if _, _, err := runCLI(e.Run.CLI, state2, true, "promote", cand); err != nil {
		return err
	}
	d2, err := NewDaemon(e.Run.CLI, e.Run.DaemonBin, state2, filepath.Join(e.Root, "service2"),
		filepath.Join(e.Root, "okdiskd2.log"), e.Args)
	if err != nil {
		return err
	}
	if err := d2.Start(30.0); err != nil {
		return err
	}
	var nlive, ndead int
	var verifyErr error
	func() {
		defer func() {
			rc2, killed2 := d2.Stop(60.0)
			if verifyErr == nil && (killed2 || rc2 != 0) {
				msg := fmt.Sprintf("verify daemon stop returned %d", rc2)
				if killed2 {
					msg = "verify daemon stop returned killed_after_timeout"
				}
				verifyErr = newSeriousFailure(msg, nil)
			}
		}()
		port2, perr := freePort()
		if perr != nil {
			verifyErr = perr
			return
		}
		st, obj, perr := d2.Admin("PUT", "/api/listener", map[string]any{
			"enabled":          true,
			"host":             "127.0.0.1",
			"port":             port2,
			"max_upload_bytes": e.Args.MaxUpload,
		}, 300.0)
		if perr != nil {
			verifyErr = perr
			return
		}
		if st != 200 {
			verifyErr = fmt.Errorf("listener2 %d %v", st, obj)
			return
		}
		nlive, ndead, verifyErr = e.Sweep("rebuilt+promoted, fresh daemon", port2, true)
		if verifyErr != nil {
			return
		}
		job, jerr := d2.Job("/api/check", nil, 900.0)
		if jerr != nil {
			verifyErr = jerr
			return
		}
		resMap, _ := job["result"].(map[string]any)
		if strVal(job["state"]) != "succeeded" || !boolValExact(resMap["healthy"]) {
			verifyErr = newSeriousFailure("check after promote not healthy", map[string]any{"job": job})
			return
		}
		// rebuilt catalog is writable again
		sortedDirs := sortedOracleDirs(oracle.Dirs)
		d := sortedDirs[0]
		probePath := "post-promote/probe"
		body := []byte("post-promote write " + e.Seed)
		h2 := map[string]string{"Host": fmt.Sprintf("127.0.0.1:%d", port2)}
		st, data, _, perr := httpReqFn(port2, "PUT", e.UPath(d, &probePath), body, h2, 300.0)
		if perr != nil {
			verifyErr = perr
			return
		}
		if st != 201 || !hasInt64(parseJSONLoose(data), "generation", oracle.ExpectedGen(d)+1) {
			verifyErr = newSeriousFailure("post-promote write failed", map[string]any{
				"status": st,
				"body":   parseJSONLoose(data),
			})
			return
		}
		st, data, _, perr = httpReqFn(port2, "GET", e.UPath(d, &probePath), nil, h2, 300.0)
		if perr != nil {
			verifyErr = perr
			return
		}
		if st != 200 || string(data) != string(body) {
			verifyErr = newSeriousFailure("post-promote read-back failed", map[string]any{"status": st})
			return
		}
	}()
	if verifyErr != nil {
		return verifyErr
	}

	m.Event("full_rebuilds_verified", 1)
	gens := make(map[string]int64, len(oracle.Dirs))
	for d, info := range oracle.Dirs {
		gens[info.Name] = oracle.ExpectedGen(d)
	}
	e.FinalStats = map[string]any{
		"live_files":    nlive,
		"tombstones":    ndead,
		"dirs":          len(oracle.Dirs),
		"generations":   gens,
		"final_seconds": round1(nowS() - t0),
	}
	e.Run.Log(fmt.Sprintf("  epoch %d final: DB-less rebuild of %d dirs matched oracle (%d files, %d tombstones) in %.1fs",
		e.Index, len(oracle.Dirs), nlive, ndead, nowS()-t0))
	return nil
}

func sortedMapKeys(m map[string]map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedOracleDirs(m map[string]*OracleDir) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func DBHeads(path string) (map[string]string, error) {
	db, err := testutil.OpenSQLiteRO(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query("SELECT dir_id, head_hash FROM dirs")
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for _, r := range rows {
		out[strVal(r[0])] = strVal(r[1])
	}
	return out, nil
}

type dbEntryRow struct {
	gen     int64
	obj     string
	hasObj  bool
	size    int64
	hasSize bool
	deleted bool
}

type dbDirRow struct {
	headGen int64
	state   string
}

func (e *Epoch) CompareDB(path string, oracle *Oracle, label string) error {
	if _, err := os.Stat(path + "-journal"); err == nil {
		return newSeriousFailure(fmt.Sprintf("[%s] hot journal next to %s", label, path), nil)
	}
	if _, err := os.Stat(path + "-wal"); err == nil {
		return newSeriousFailure(fmt.Sprintf("[%s] hot journal next to %s", label, path), nil)
	}
	db, err := testutil.OpenSQLiteRO(path)
	if err != nil {
		return err
	}
	defer db.Close()

	entryRows, err := db.Query("SELECT dir_id, path, generation, object, size, deleted FROM entries")
	if err != nil {
		return err
	}
	rows := make(map[PathKey]dbEntryRow, len(entryRows))
	for _, r := range entryRows {
		k := PathKey{Dir: strVal(r[0]), Path: strVal(r[1])}
		gen, _ := int64FromAny(r[2])
		obj, hasObj := r[3].(string)
		sz, hasSize := int64FromAny(r[4])
		delInt, _ := int64FromAny(r[5])
		rows[k] = dbEntryRow{
			gen:     gen,
			obj:     obj,
			hasObj:  hasObj,
			size:    sz,
			hasSize: hasSize,
			deleted: delInt != 0,
		}
	}

	dirRows, err := db.Query("SELECT dir_id, head_gen, state FROM dirs")
	if err != nil {
		return err
	}
	dirs := make(map[string]dbDirRow, len(dirRows))
	for _, r := range dirRows {
		hg, _ := int64FromAny(r[1])
		dirs[strVal(r[0])] = dbDirRow{headGen: hg, state: strVal(r[2])}
	}

	memRows, err := db.Query("SELECT dir_id, pos, store_id FROM members ORDER BY dir_id, pos")
	if err != nil {
		return err
	}
	members := make(map[string][]string)
	for _, r := range memRows {
		d := strVal(r[0])
		members[d] = append(members[d], strVal(r[2]))
	}

	if len(rows) != len(oracle.Paths) {
		extra, missing := diffPathKeySets(rows, oracle.Paths)
		return newSeriousFailure(fmt.Sprintf("[%s] entry set differs", label), map[string]any{
			"extra":   extra,
			"missing": missing,
		})
	}
	for k := range rows {
		if _, ok := oracle.Paths[k]; !ok {
			extra, missing := diffPathKeySets(rows, oracle.Paths)
			return newSeriousFailure(fmt.Sprintf("[%s] entry set differs", label), map[string]any{
				"extra":   extra,
				"missing": missing,
			})
		}
	}

	for k, v := range oracle.Paths {
		row := rows[k]
		var ok bool
		if v.Live {
			ok = !row.deleted && row.hasObj && row.obj == *v.SHA && row.hasSize && row.size == *v.Size
		} else {
			ok = row.deleted
		}
		if ok && v.Gen != nil {
			ok = row.gen == *v.Gen
		}
		if !ok {
			return newSeriousFailure(fmt.Sprintf("[%s] entry mismatch", label), map[string]any{
				"dir":  k.Dir,
				"path": k.Path,
				"row":  row,
				"want": v,
			})
		}
	}

	for d, info := range oracle.Dirs {
		dr, ok := dirs[d]
		if !ok || dr.headGen != oracle.ExpectedGen(d) || !equalStringSlices(members[d], info.Stores) {
			return newSeriousFailure(fmt.Sprintf("[%s] dir head/members mismatch", label), map[string]any{
				"dir":     d,
				"got":     dr,
				"members": members[d],
				"want":    oracle.ExpectedGen(d),
			})
		}
	}
	e.Run.Metrics.Event("db_comparisons", 1)
	return nil
}

func diffPathKeySets(got map[PathKey]dbEntryRow, want map[PathKey]*OraclePath) ([][]string, [][]string) {
	var extra, missing [][]string
	for k := range got {
		if _, ok := want[k]; !ok {
			extra = append(extra, []string{k.Dir, k.Path})
		}
	}
	for k := range want {
		if _, ok := got[k]; !ok {
			missing = append(missing, []string{k.Dir, k.Path})
		}
	}
	sortPair := func(s [][]string) {
		sort.Slice(s, func(i, j int) bool {
			if s[i][0] != s[j][0] {
				return s[i][0] < s[j][0]
			}
			return s[i][1] < s[j][1]
		})
	}
	sortPair(extra)
	sortPair(missing)
	if len(extra) > 10 {
		extra = extra[:10]
	}
	if len(missing) > 10 {
		missing = missing[:10]
	}
	return extra, missing
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (e *Epoch) CleanupDir() error {
	testutil.ChmodTree(e.Root)
	return os.RemoveAll(e.Root)
}
