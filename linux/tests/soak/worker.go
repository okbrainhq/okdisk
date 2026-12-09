package soak

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"runtime/debug"
	"sort"
	"strconv"
	"sync"
	"time"
)

const (
	WorkerPool            = 64
	DefaultReplayDeadline = 600.0
)

type Worker struct {
	Ep             *Epoch
	Idx            int
	RNG            *rand.Rand
	FRNG           *rand.Rand
	Slots          []PathKey
	Seq            int
	M              *Metrics
	ReplayDeadline float64
}

func NewWorker(ep *Epoch, idx int) *Worker {
	rng := rand.New(rand.NewSource(seedFromString(fmt.Sprintf("%s:w%d", ep.Seed, idx))))
	frng := rand.New(rand.NewSource(seedFromString(fmt.Sprintf("%s:w%d:filler", ep.Seed, idx))))

	ep.OLock.Lock()
	dirs := make([]string, 0, len(ep.Oracle.Dirs))
	for d := range ep.Oracle.Dirs {
		dirs = append(dirs, d)
	}
	sort.Slice(dirs, func(i, j int) bool {
		return ep.Oracle.Dirs[dirs[i]].Name < ep.Oracle.Dirs[dirs[j]].Name
	})
	ep.OLock.Unlock()

	patterns := []string{
		"plain/f%d.bin",
		"deep/a/b/c/d/f%d",
		"sp ace/ü-%d.dat",
		"dots/v1.2.%d.tar.gz",
		"x%d",
		"日本/文件-%d",
		"mixed/UPPER_%d.Txt",
		"pct/100%%-%d",
	}
	slots := make([]PathKey, 0, WorkerPool)
	for n := 0; n < WorkerPool; n++ {
		d := dirs[n%len(dirs)]
		p := fmt.Sprintf("w%d/", idx) + fmt.Sprintf(patterns[n%len(patterns)], n)
		slots = append(slots, PathKey{Dir: d, Path: p})
	}
	return &Worker{
		Ep:             ep,
		Idx:            idx,
		RNG:            rng,
		FRNG:           frng,
		Slots:          slots,
		M:              ep.Run.Metrics,
		ReplayDeadline: DefaultReplayDeadline,
	}
}

func (w *Worker) State(slot PathKey) *OraclePath {
	w.Ep.OLock.Lock()
	defer w.Ep.OLock.Unlock()
	p, ok := w.Ep.Oracle.Paths[slot]
	if !ok {
		return nil
	}
	cp := *p
	return &cp
}

func (w *Worker) Size() int {
	if w.RNG.Float64() < 0.06 {
		return BoundarySizes[w.RNG.Intn(len(BoundarySizes))]
	}
	totalW := 0
	for _, b := range SizeBuckets {
		totalW += b.Weight
	}
	r := w.RNG.Intn(totalW)
	for _, b := range SizeBuckets {
		if r < b.Weight {
			return b.Lo + w.RNG.Intn(b.Hi-b.Lo+1)
		}
		r -= b.Weight
	}
	panic("unreachable size bucket")
}

func (w *Worker) Run(wg *sync.WaitGroup) {
	defer wg.Done()
	ep := w.Ep
	defer func() {
		if r := recover(); r != nil {
			ep.Run.Fail(newSeriousFailure(fmt.Sprintf("worker panic: %v", r), map[string]any{
				"tb": string(debug.Stack()),
			}), map[string]any{"worker": w.Idx, "seq": w.Seq})
		}
	}()

	for !ep.StopWorkers.IsSet() && !ep.Run.Failed.IsSet() {
		ep.EnterOp()
		var err error
		if !ep.StopWorkers.IsSet() {
			err = w.One()
		}
		ep.ExitOp()
		if err != nil {
			var sf *SeriousFailure
			if errors.As(err, &sf) {
				ep.Run.Fail(sf, map[string]any{"worker": w.Idx, "seq": w.Seq})
			} else {
				ep.Run.Fail(newSeriousFailure(fmt.Sprintf("worker exception: %v", err), nil),
					map[string]any{"worker": w.Idx, "seq": w.Seq})
			}
			return
		}
	}
}

func (w *Worker) One() error {
	ep := w.Ep
	w.Seq++
	ep.Run.OpsBucket.Take(1, ep.Run.Failed)
	slot := w.Slots[w.RNG.Intn(WorkerPool)]
	cur := w.State(slot)
	x := w.RNG.Float64()
	if cur == nil || !cur.Live {
		if cur != nil && x < 0.15 {
			return w.Get(slot, cur, "")
		}
		return w.Put(slot, cur)
	}
	if x < 0.40 {
		return w.Put(slot, cur)
	}
	if x < 0.55 {
		return w.Delete(slot, cur)
	}
	if x < 0.93 {
		return w.Get(slot, cur, "")
	}
	return w.List(slot.Dir)
}

func (w *Worker) rand62() int64 {
	return w.RNG.Int63() & ((int64(1) << 62) - 1)
}

func (w *Worker) Put(slot PathKey, cur *OraclePath) error {
	ep := w.Ep
	d, p := slot.Dir, slot.Path
	y := w.RNG.Float64()
	var cseed int64
	var size int
	if cur != nil && cur.Live && y < 0.05 {
		cseed, size = *cur.CSeed, int(*cur.Size)
	} else if y < 0.10 {
		other := w.State(w.Slots[w.RNG.Intn(WorkerPool)])
		if other != nil && other.Live {
			cseed, size = *other.CSeed, int(*other.Size)
		} else {
			cseed, size = w.rand62(), w.Size()
		}
	} else {
		cseed, size = w.rand62(), w.Size()
	}

	body := payloadFor(cseed, size)
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])
	key := fmt.Sprintf("s%d-w%d-o%d", ep.Index, w.Idx, w.Seq)
	affected, _ := ep.MembersAbsent(d)
	if affected == 0 {
		need := float64(size)
		if need < 1 {
			need = 1
		}
		for !ep.Run.UpBucket.TryTake(need) {
			if ep.Run.Failed.IsSet() {
				return newSeriousFailure("stopping: another failure", nil)
			}
			did, err := w.Filler()
			if err != nil {
				return err
			}
			if !did {
				sleepFn(50 * time.Millisecond)
			}
		}
	}

	var absentVal any
	if a := ep.GetAbsent(); a != "" {
		absentVal = a
	}
	ep.Record(map[string]any{
		"t":      "intent",
		"op":     "put",
		"dir":    d,
		"path":   p,
		"sha":    sha,
		"size":   size,
		"cseed":  cseed,
		"key":    key,
		"w":      w.Idx,
		"seq":    w.Seq,
		"absent": absentVal,
	})
	hdr := map[string]string{
		"Idempotency-Key":  key,
		"X-Content-SHA256": sha,
		"Content-Type":     "application/octet-stream",
	}
	st, obj, hasResp, err := w.Mutate("put", d, p, body, hdr, affected)
	if err != nil || !hasResp {
		return err
	}
	if st == 200 || st == 201 {
		if strVal(obj["sha256"]) != sha || !hasInt64(obj, "size", int64(size)) {
			return newSeriousFailure("put response describes different content", map[string]any{
				"dir": d, "path": p, "resp": obj, "sha": sha,
			})
		}
		gen, _ := int64FromAny(obj["generation"])
		ep.Record(map[string]any{
			"t":        "ack",
			"op":       "put",
			"dir":      d,
			"path":     p,
			"sha":      sha,
			"size":     size,
			"cseed":    cseed,
			"gen":      gen,
			"key":      key,
			"replayed": boolValExact(obj["replayed"]),
		})
		if w.RNG.Float64() < ep.Args.ReplayProbeRate && ep.GetAbsent() == "" {
			if _, err := w.VerifyReplay(d, p, body, hdr, sha, size, obj); err != nil {
				return err
			}
		}
	}
	return nil
}

// VerifyReplay proves that same-key replay of an already acknowledged PUT answers 200 replayed
// with the acknowledged generation, sha256 and size. The oracle entry of first is never changed here.
func (w *Worker) VerifyReplay(d, p string, body []byte, hdr map[string]string, sha string, size int, first map[string]any) (bool, error) {
	ep := w.Ep
	uncertain := false
	attempts := 0
	replayDeadline := w.ReplayDeadline
	if replayDeadline <= 0 {
		replayDeadline = DefaultReplayDeadline
	}
	deadline := nowS() + replayDeadline
	firstGen, hasFirstGen := int64FromAny(first["generation"])

	for {
		attempts++
		if ep.Run.Failed.IsSet() {
			return false, newSeriousFailure("stopping: another failure", nil)
		}
		if nowS() > deadline {
			return false, newSeriousFailure("idempotent replay could not be resolved", map[string]any{
				"dir": d, "path": p, "first": first, "attempts": attempts,
			})
		}
		reqTimeout := math.Min(300.0, math.Max(0.001, deadline-nowS()))
		st2, data2, _, err := w.Timed("put_replay", "PUT", d, &p, body, hdr, int64(size), reqTimeout)
		if err != nil {
			var ns *NotSentError
			if errors.As(err, &ns) {
				ep.DaemonUp.Wait(math.Max(0.0, math.Min(1.0, deadline-nowS())))
				sleepFn(50 * time.Millisecond)
				continue
			}
			var ue *UncertainError
			if errors.As(err, &ue) {
				uncertain = true
				w.M.Event("put_replay_uncertain", 1)
				ep.Record(map[string]any{
					"t":    "uncertain",
					"op":   "put_replay",
					"dir":  d,
					"path": p,
					"why":  truncStr(ue.Error(), 200),
					"key":  hdr["Idempotency-Key"],
				})
				ep.DaemonUp.Wait(math.Max(0.0, math.Min(5.0, deadline-nowS())))
				sleepFn(100 * time.Millisecond)
				continue
			}
			return false, err
		}
		if nowS() > deadline {
			return false, newSeriousFailure("idempotent replay could not be resolved (reply after deadline)", map[string]any{
				"dir": d, "path": p, "first": first, "status": st2, "attempts": attempts,
			})
		}
		o2 := parseJSONLoose(data2)
		code := strVal(o2["error"])
		if st2 == 200 && boolValExact(o2["replayed"]) && hasFirstGen && hasInt64(o2, "generation", firstGen) &&
			strVal(o2["sha256"]) == sha && hasInt64(o2, "size", int64(size)) {
			if uncertain {
				w.M.Event("put_replay_uncertain_resolved", 1)
			}
			w.M.Event("idempotent_replays_verified", 1)
			return true, nil
		}
		if st2 == 503 && code == "in_doubt" {
			w.M.Err("put_replay:in_doubt")
			rem := math.Max(0.0, deadline-nowS())
			_, rerr := ep.Repair(d, &rem)
			if rerr != nil {
				var te *TimeoutError
				if errors.As(rerr, &te) {
					return false, newSeriousFailure("idempotent replay could not be resolved (repair exceeded deadline)", map[string]any{
						"dir": d, "path": p, "first": first, "attempts": attempts, "why": te.Error(),
					})
				}
				return false, rerr
			}
			continue
		}
		if st2 == 503 && TransientCodes[code] {
			w.M.Err("put_replay:" + code)
			if !uncertain {
				return false, nil
			}
			sleepSec := math.Max(0.0, math.Min(2.0, math.Min(0.05*float64(attempts), deadline-nowS())))
			sleepFn(time.Duration(sleepSec * float64(time.Second)))
			continue
		}
		return false, newSeriousFailure("idempotent replay mismatch", map[string]any{
			"dir":       d,
			"path":      p,
			"first":     first,
			"status":    st2,
			"second":    o2,
			"uncertain": uncertain,
			"attempts":  attempts,
		})
	}
}

func (w *Worker) Delete(slot PathKey, cur *OraclePath) error {
	ep := w.Ep
	d, p := slot.Dir, slot.Path
	affected, _ := ep.MembersAbsent(d)
	var absentVal any
	if a := ep.GetAbsent(); a != "" {
		absentVal = a
	}
	ep.Record(map[string]any{
		"t":      "intent",
		"op":     "delete",
		"dir":    d,
		"path":   p,
		"w":      w.Idx,
		"seq":    w.Seq,
		"absent": absentVal,
	})
	st, obj, hasResp, err := w.Mutate("delete", d, p, nil, map[string]string{}, affected)
	if err != nil || !hasResp {
		return err
	}
	if st == 200 {
		var genVal any
		if g, ok := int64FromAny(obj["generation"]); ok {
			genVal = g
		}
		ep.Record(map[string]any{
			"t":    "ack",
			"op":   "delete",
			"dir":  d,
			"path": p,
			"gen":  genVal,
		})
	} else if st == 404 {
		ep.Record(map[string]any{
			"t":            "ack",
			"op":           "delete",
			"dir":          d,
			"path":         p,
			"gen":          nil,
			"resolved_404": true,
		})
	}
	return nil
}

func (w *Worker) Timed(name, method, d string, p *string, body []byte, hdr map[string]string, up int64, timeoutSec float64) (int, []byte, map[string]string, error) {
	ep := w.Ep
	t0 := nowS()
	ep.Run.Workload.Enter()
	st, data, h, err := httpReqFn(ep.UPort, method, ep.UPath(d, p), body, ep.UHeaders(hdr), timeoutSec)
	ep.Run.Workload.Exit()
	if err != nil {
		return 0, nil, nil, err
	}
	dt := nowS() - t0
	var outcome string
	if st < 300 {
		outcome = "ok"
	} else {
		errObj := parseJSONLoose(data)
		var errField any = errObj["error"]
		if errField == nil {
			outcome = fmt.Sprintf("%d:None", st)
		} else {
			outcome = fmt.Sprintf("%d:%v", st, errField)
		}
	}
	var upBytes, downBytes int64
	if st < 300 {
		upBytes = up
	}
	if method == "GET" {
		downBytes = int64(len(data))
	}
	w.M.Op(name, outcome, &dt, upBytes, downBytes)
	return st, data, h, nil
}

func (w *Worker) Mutate(op, d, p string, body []byte, hdr map[string]string, affected int) (int, map[string]any, bool, error) {
	ep := w.Ep
	method := "DELETE"
	if op == "put" {
		method = "PUT"
	}
	uncertain := false
	attempts := 0
	deadline := nowS() + 900.0
	for {
		attempts++
		if nowS() > deadline || ep.Run.Failed.IsSet() {
			return 0, nil, false, newSeriousFailure(fmt.Sprintf("%s could not be resolved", op), map[string]any{
				"dir": d, "path": p, "attempts": attempts,
			})
		}
		st, data, _, err := w.Timed(op, method, d, &p, body, hdr, int64(len(body)), 300.0)
		if err != nil {
			var ns *NotSentError
			if errors.As(err, &ns) {
				ep.DaemonUp.Wait(1.0)
				sleepFn(50 * time.Millisecond)
				continue
			}
			var ue *UncertainError
			if errors.As(err, &ue) {
				uncertain = true
				w.M.Event(op+"_uncertain", 1)
				var keyVal any
				if k, ok := hdr["Idempotency-Key"]; ok {
					keyVal = k
				}
				ep.Record(map[string]any{
					"t":    "uncertain",
					"op":   op,
					"dir":  d,
					"path": p,
					"why":  truncStr(ue.Error(), 200),
					"key":  keyVal,
				})
				ep.DaemonUp.Wait(5.0)
				sleepFn(100 * time.Millisecond)
				continue
			}
			return 0, nil, false, err
		}
		obj := parseJSONLoose(data)
		code := strVal(obj["error"])
		if affected > 0 {
			if st < 300 {
				return 0, nil, false, newSeriousFailure(fmt.Sprintf("%s succeeded while an assigned replica was absent", op), map[string]any{
					"dir": d, "path": p, "absent": ep.GetAbsent(), "resp": obj,
				})
			}
			if st == 503 && code == "replica_unavailable" {
				w.M.Event("writes_refused_absent", 1)
				ep.Record(map[string]any{
					"t":    "refused",
					"op":   op,
					"dir":  d,
					"path": p,
					"code": code,
				})
				if uncertain {
					return 0, nil, false, newSeriousFailure("uncertain op met absence (harness ordering)", map[string]any{
						"dir": d, "path": p,
					})
				}
				return 0, nil, false, nil
			}
			return 0, nil, false, newSeriousFailure(fmt.Sprintf("%s with absent replica: unexpected answer", op), map[string]any{
				"status": st, "resp": obj,
			})
		}
		if st < 300 {
			if uncertain {
				w.M.Event(op+"_uncertain_resolved", 1)
			}
			return st, obj, true, nil
		}
		if op == "delete" && st == 404 && uncertain {
			w.M.Event("delete_uncertain_resolved", 1)
			return st, obj, true, nil
		}
		if st == 503 && code == "in_doubt" {
			w.M.Err(op + ":in_doubt")
			if _, err := ep.Repair(d, nil); err != nil {
				return 0, nil, false, err
			}
			continue
		}
		if (st == 503 || st == 507) && TransientCodes[code] {
			w.M.Err(op + ":" + code)
			sleepSec := math.Min(2.0, 0.05*float64(attempts))
			sleepFn(time.Duration(sleepSec * float64(time.Second)))
			continue
		}
		return 0, nil, false, newSeriousFailure(fmt.Sprintf("%s unexpected response", op), map[string]any{
			"dir": d, "path": p, "status": st, "resp": obj, "uncertain": uncertain,
		})
	}
}

func (w *Worker) Filler() (bool, error) {
	var live []PathKey
	for _, s := range w.Slots {
		if st := w.State(s); st != nil && st.Live {
			live = append(live, s)
		}
	}
	if len(live) == 0 {
		return false, nil
	}
	slot := live[w.FRNG.Intn(len(live))]
	w.Ep.Run.OpsBucket.Take(1, w.Ep.Run.Failed)
	if err := w.Get(slot, w.State(slot), "get_filler"); err != nil {
		return false, err
	}
	return true, nil
}

func (w *Worker) Get(slot PathKey, cur *OraclePath, label string) error {
	ep := w.Ep
	d, p := slot.Dir, slot.Path
	absent := ep.GetAbsent()
	allAbsent := false
	if absent != "" {
		ep.OLock.Lock()
		stores := ep.Oracle.Dirs[d].Stores
		ep.OLock.Unlock()
		allAbsent = len(stores) > 0
		for _, s := range stores {
			if s != absent {
				allAbsent = false
				break
			}
		}
	}

	opName := label
	if opName == "" {
		if cur.Live {
			opName = "get"
		} else {
			opName = "get_deleted"
		}
	}

	for attempt := 0; attempt < 60; attempt++ {
		st, data, h, err := w.Timed(opName, "GET", d, &p, nil, map[string]string{}, 0, 300.0)
		if err != nil {
			var ns *NotSentError
			var ue *UncertainError
			if errors.As(err, &ns) || errors.As(err, &ue) {
				ep.DaemonUp.Wait(2.0)
				sleepFn(100 * time.Millisecond)
				continue
			}
			return err
		}
		var code string
		if cur.Live {
			if st == 200 {
				sum := sha256.Sum256(data)
				sha := hex.EncodeToString(sum[:])
				if sha != *cur.SHA || int64(len(data)) != *cur.Size || h["x-content-sha256"] != *cur.SHA {
					return newSeriousFailure("download content mismatch", map[string]any{
						"dir": d, "path": p, "want": cur, "got_sha": sha, "got_size": len(data),
					})
				}
				if cur.Gen != nil {
					gotGen, gerr := strconv.ParseInt(h["x-okdisk-generation"], 10, 64)
					if gerr != nil {
						gotGen = -1
					}
					if gotGen != *cur.Gen {
						return newSeriousFailure("download generation mismatch", map[string]any{
							"dir": d, "path": p, "want": *cur.Gen, "got": h["x-okdisk-generation"],
						})
					}
				}
				if h["x-okdisk-degraded"] != "" {
					w.M.Event("degraded_reads_verified", 1)
				}
				if allAbsent {
					return newSeriousFailure("read served although every replica is absent", map[string]any{
						"dir": d, "path": p,
					})
				}
				return nil
			}
			code = strVal(parseJSONLoose(data)["error"])
			if st == 404 {
				return newSeriousFailure("acknowledged file missing (lost write)", map[string]any{
					"dir": d, "path": p, "want": cur,
				})
			}
			if allAbsent && st == 503 && code == "replica_unavailable" {
				w.M.Event("reads_refused_all_absent", 1)
				return nil
			}
		} else {
			if st == 404 {
				return nil
			}
			if st == 200 {
				sum := sha256.Sum256(data)
				return newSeriousFailure("deleted file readable (resurrection)", map[string]any{
					"dir": d, "path": p, "got_sha": hex.EncodeToString(sum[:]),
				})
			}
			code = strVal(parseJSONLoose(data)["error"])
			if allAbsent && st == 503 {
				return nil
			}
		}
		if (st == 503 || st == 507) && TransientCodes[code] {
			w.M.Err("get:" + code)
			sleepFn(200 * time.Millisecond)
			continue
		}
		return newSeriousFailure("get unexpected response", map[string]any{
			"dir": d, "path": p, "status": st, "body": parseJSONLoose(data), "absent": ep.GetAbsent(),
		})
	}
	return newSeriousFailure("get never succeeded", map[string]any{"dir": d, "path": p})
}

func (w *Worker) List(d string) error {
	st, data, _, err := w.Timed("list", "GET", d, nil, nil, map[string]string{}, 0, 300.0)
	if err != nil {
		var ns *NotSentError
		var ue *UncertainError
		if errors.As(err, &ns) || errors.As(err, &ue) {
			return nil
		}
		return err
	}
	if st != 200 {
		code := strVal(parseJSONLoose(data)["error"])
		if (st == 503 || st == 507) && (TransientCodes[code] || code == "replica_unavailable") {
			w.M.Err("list:" + code)
			return nil
		}
		return newSeriousFailure("list unexpected response", map[string]any{
			"dir": d, "status": st, "body": parseJSONLoose(data),
		})
	}
	obj := parseJSONLoose(data)
	got := make(map[string]fileTuple)
	if files, ok := obj["files"].([]any); ok {
		for _, f := range files {
			fm, _ := f.(map[string]any)
			sz, _ := int64FromAny(fm["size"])
			got[strVal(fm["path"])] = fileTuple{sha: strVal(fm["sha256"]), size: sz}
		}
	}
	for _, slot := range w.Slots {
		if slot.Dir != d {
			continue
		}
		cur := w.State(slot)
		gotTuple, hasGot := got[slot.Path]
		if cur != nil && cur.Live {
			want := fileTuple{sha: *cur.SHA, size: *cur.Size}
			if !hasGot || gotTuple != want {
				return newSeriousFailure("listing disagrees with oracle", map[string]any{
					"dir": d, "path": slot.Path, "want": want, "got": gotTuple,
				})
			}
		} else if hasGot {
			return newSeriousFailure("listing disagrees with oracle", map[string]any{
				"dir": d, "path": slot.Path, "want": nil, "got": gotTuple,
			})
		}
	}
	return nil
}
