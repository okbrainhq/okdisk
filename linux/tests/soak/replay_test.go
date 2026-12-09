package soak

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	testD   = "dir1"
	testP   = "w0/日本/文件-45"
	testKey = "s4-w3-o99"
)

var (
	testBody = bytes.Repeat([]byte("payload-bytes"), 7)
	testSHA  = func() string {
		s := sha256.Sum256(testBody)
		return hex.EncodeToString(s[:])
	}()
	testSize = len(testBody)
	testHDR  = map[string]string{
		"Idempotency-Key":  testKey,
		"X-Content-SHA256": testSHA,
		"Content-Type":     "application/octet-stream",
	}
	testFirst = map[string]any{
		"id":         testD,
		"path":       testP,
		"generation": 17,
		"size":       testSize,
		"sha256":     testSHA,
		"replayed":   false,
	}
	dropErr    = &UncertainError{Msg: "RemoteDisconnected: Remote end closed connection without response"}
	refusedErr = &NotSentError{Msg: "[Errno 111] Connection refused"}
)

type fakeResp struct {
	status  int
	data    []byte
	headers map[string]string
	err     error
	fn      func() fakeResp
}

func goodResp(over map[string]any) fakeResp {
	o := map[string]any{
		"id":         testD,
		"path":       testP,
		"generation": 17,
		"size":       testSize,
		"sha256":     testSHA,
		"replayed":   true,
	}
	for k, v := range over {
		o[k] = v
	}
	b, _ := json.Marshal(o)
	return fakeResp{status: 200, data: b, headers: map[string]string{}}
}

func errResp(status int, code string) fakeResp {
	b, _ := json.Marshal(map[string]any{"error": code})
	return fakeResp{status: status, data: b, headers: map[string]string{}}
}

func errStep(err error) fakeResp {
	return fakeResp{err: err}
}

func fnStep(fn func() fakeResp) fakeResp {
	return fakeResp{fn: fn}
}

type recordedCall struct {
	method  string
	path    string
	body    []byte
	headers map[string]string
}

type repairRecord struct {
	dir     string
	timeout *float64
}

type adminCall struct {
	method  string
	path    string
	timeout float64
}

type replayFixture struct {
	t          *testing.T
	tmp        string
	ep         *Epoch
	w          *Worker
	before     string
	calls      []recordedCall
	repairs    []repairRecord
	repairHook func(d string, timeout *float64) error
	origHTTP   func(int, string, string, []byte, map[string]string, float64) (int, []byte, map[string]string, error)
	origSleep  func(time.Duration)
	origNow    func() float64
}

func newReplayFixture(t *testing.T) *replayFixture {
	t.Helper()
	tmp := t.TempDir()
	j, err := NewJournal(filepath.Join(tmp, "journal.jsonl"))
	if err != nil {
		t.Fatalf("NewJournal: %v", err)
	}
	run := &Run{
		Metrics:  NewMetrics(),
		Workload: NewActiveClock(),
		Failed:   NewEvent(),
		Journal:  j,
	}
	ep := &Epoch{
		Run:        run,
		Index:      4,
		UPort:      1,
		DaemonUp:   NewEvent(),
		Oracle:     NewOracle(),
		RepairLock: NewTimedLock(),
	}
	ep.DaemonUp.Set()

	f := &replayFixture{
		t:         t,
		tmp:       tmp,
		ep:        ep,
		origHTTP:  httpReqFn,
		origSleep: sleepFn,
		origNow:   nowS,
	}
	ep.RepairHook = func(d string, timeout *float64) error {
		var tCopy *float64
		if timeout != nil {
			v := *timeout
			tCopy = &v
		}
		f.repairs = append(f.repairs, repairRecord{dir: d, timeout: tCopy})
		if f.repairHook != nil {
			return f.repairHook(d, timeout)
		}
		return nil
	}

	// Oracle holds the checked, acknowledged entry exactly as Worker.Put recorded it.
	ep.Record(map[string]any{"t": "dir", "dir": testD, "name": "d", "replicas": 2, "stores": []string{"a", "b"}})
	for g := 0; g < 16; g++ {
		ep.Record(map[string]any{"t": "ack", "op": "delete", "dir": testD, "path": fmt.Sprintf("x%d", g), "gen": g + 2})
	}
	ep.Record(map[string]any{
		"t": "ack", "op": "put", "dir": testD, "path": testP,
		"sha": testSHA, "size": testSize, "cseed": 1,
		"gen": 17, "key": testKey, "replayed": false,
	})
	f.before = ep.Oracle.Snapshot()
	f.w = &Worker{
		Ep:             ep,
		Idx:            3,
		M:              ep.Run.Metrics,
		RNG:            rand.New(rand.NewSource(0)),
		ReplayDeadline: DefaultReplayDeadline,
	}

	sleepFn = func(time.Duration) {}
	t.Cleanup(func() {
		httpReqFn = f.origHTTP
		sleepFn = f.origSleep
		nowS = f.origNow
		_ = ep.Run.Journal.Close()
	})
	return f
}

func (f *replayFixture) script(steps ...fakeResp) {
	queue := append([]fakeResp(nil), steps...)
	httpReqFn = func(port int, method, path string, body []byte, headers map[string]string, timeoutSec float64) (int, []byte, map[string]string, error) {
		hc := make(map[string]string, len(headers))
		for k, v := range headers {
			hc[k] = v
		}
		f.calls = append(f.calls, recordedCall{method: method, path: path, body: body, headers: hc})
		if len(queue) == 0 {
			f.t.Fatalf("unexpected extra HTTP call: %s %s", method, path)
		}
		step := queue[0]
		queue = queue[1:]
		if step.fn != nil {
			step = step.fn()
		}
		if step.err != nil {
			return 0, nil, nil, step.err
		}
		return step.status, step.data, step.headers, nil
	}
}

func (f *replayFixture) verify() (bool, error) {
	return f.w.VerifyReplay(testD, testP, testBody, testHDR, testSHA, testSize, testFirst)
}

func (f *replayFixture) ev(name string) int64 {
	return f.w.M.EventCount(name)
}

func (f *replayFixture) assertSameKeyAndBody() {
	f.t.Helper()
	p := testP
	wantPath := f.ep.UPath(testD, &p)
	for i, c := range f.calls {
		if c.method != "PUT" {
			f.t.Fatalf("call %d: method=%q want PUT", i, c.method)
		}
		if c.path != wantPath {
			f.t.Fatalf("call %d: path=%q want %q", i, c.path, wantPath)
		}
		if !bytes.Equal(c.body, testBody) {
			f.t.Fatalf("call %d: body mismatch", i)
		}
		if c.headers["Idempotency-Key"] != testKey {
			f.t.Fatalf("call %d: Idempotency-Key=%q want %q", i, c.headers["Idempotency-Key"], testKey)
		}
		if c.headers["X-Content-SHA256"] != testSHA {
			f.t.Fatalf("call %d: X-Content-SHA256=%q want %q", i, c.headers["X-Content-SHA256"], testSHA)
		}
	}
}

func (f *replayFixture) assertOracleUnchanged() {
	f.t.Helper()
	if got := f.ep.Oracle.Snapshot(); got != f.before {
		f.t.Fatalf("oracle changed:\ngot:  %s\nwant: %s", got, f.before)
	}
	entry := f.ep.Oracle.Paths[PathKey{Dir: testD, Path: testP}]
	if entry == nil || entry.Gen == nil || *entry.Gen != 17 {
		f.t.Fatalf("oracle gen mismatch: %+v", entry)
	}
}

func (f *replayFixture) fakeClock() *float64 {
	clk := 1000.0
	nowS = func() float64 { return clk }
	f.ep.DaemonUp.WaitHook = func(float64) bool { return true }
	return &clk
}

func assertSeriousFailure(t *testing.T, err error, wantSubstr string) *SeriousFailure {
	t.Helper()
	if err == nil {
		t.Fatalf("expected SeriousFailure containing %q, got nil", wantSubstr)
	}
	var sf *SeriousFailure
	if !errors.As(err, &sf) {
		t.Fatalf("expected *SeriousFailure, got %T: %v", err, err)
	}
	if wantSubstr != "" && !strings.Contains(sf.Error(), wantSubstr) {
		t.Fatalf("SeriousFailure %q does not contain %q", sf.Error(), wantSubstr)
	}
	return sf
}

// ---- baseline behaviour (unchanged)

func TestCleanReplayVerified(t *testing.T) {
	f := newReplayFixture(t)
	f.script(goodResp(nil))
	ok, err := f.verify()
	if err != nil || !ok {
		t.Fatalf("verify() = (%v, %v), want (true, nil)", ok, err)
	}
	if f.ev("idempotent_replays_verified") != 1 {
		t.Fatalf("idempotent_replays_verified=%d want 1", f.ev("idempotent_replays_verified"))
	}
	if f.ev("put_replay_uncertain") != 0 {
		t.Fatalf("put_replay_uncertain=%d want 0", f.ev("put_replay_uncertain"))
	}
	f.assertOracleUnchanged()
}

func TestWrongReplyWithoutDropFails(t *testing.T) {
	f := newReplayFixture(t)
	badCases := []fakeResp{
		goodResp(map[string]any{"generation": 18}),
		goodResp(map[string]any{"replayed": false}),
		goodResp(map[string]any{"sha256": strings.Repeat("0", 64)}),
		goodResp(map[string]any{"size": testSize - 1}),
		{status: 201, data: goodResp(map[string]any{"replayed": false}).data, headers: map[string]string{}},
		errResp(409, "idempotency_conflict"),
		errResp(404, "not_found"),
		errResp(507, "insufficient_storage"),
	}
	for i, bad := range badCases {
		f.calls = nil
		f.script(bad)
		_, err := f.verify()
		assertSeriousFailure(t, err, "idempotent replay mismatch")
		_ = i
	}
	if f.ev("idempotent_replays_verified") != 0 {
		t.Fatalf("idempotent_replays_verified=%d want 0", f.ev("idempotent_replays_verified"))
	}
	f.assertOracleUnchanged()
}

func TestTransientOnFirstTryIsNotAVerdict(t *testing.T) {
	f := newReplayFixture(t)
	f.script(errResp(503, "busy"))
	ok, err := f.verify()
	if err != nil || ok {
		t.Fatalf("verify() = (%v, %v), want (false, nil)", ok, err)
	}
	if f.w.M.ErrorCount("put_replay:busy") != 1 {
		t.Fatalf("put_replay:busy=%d want 1", f.w.M.ErrorCount("put_replay:busy"))
	}
	if f.ev("idempotent_replays_verified") != 0 {
		t.Fatalf("idempotent_replays_verified=%d want 0", f.ev("idempotent_replays_verified"))
	}
}

// ---- dropped response (the run-1 failure) is resolved, not fatal

func TestDroppedResponseThenSameKeyReplayResolves(t *testing.T) {
	f := newReplayFixture(t)
	f.script(errStep(dropErr), errStep(refusedErr), errStep(refusedErr), goodResp(nil))
	ok, err := f.verify()
	if err != nil || !ok {
		t.Fatalf("verify() = (%v, %v), want (true, nil)", ok, err)
	}
	if len(f.calls) != 4 {
		t.Fatalf("len(calls)=%d want 4", len(f.calls))
	}
	f.assertSameKeyAndBody()
	if f.ev("put_replay_uncertain") != 1 {
		t.Fatalf("put_replay_uncertain=%d want 1", f.ev("put_replay_uncertain"))
	}
	if f.ev("put_replay_uncertain_resolved") != 1 {
		t.Fatalf("put_replay_uncertain_resolved=%d want 1", f.ev("put_replay_uncertain_resolved"))
	}
	if f.ev("idempotent_replays_verified") != 1 {
		t.Fatalf("idempotent_replays_verified=%d want 1", f.ev("idempotent_replays_verified"))
	}
	f.assertOracleUnchanged()

	fh, err := os.Open(f.ep.Run.Journal.Path)
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	defer fh.Close()
	var unc []map[string]any
	sc := bufio.NewScanner(fh)
	for sc.Scan() {
		var rec map[string]any
		dec := json.NewDecoder(strings.NewReader(sc.Text()))
		dec.UseNumber()
		if err := dec.Decode(&rec); err != nil {
			t.Fatalf("decode journal line: %v", err)
		}
		if strVal(rec["t"]) == "uncertain" {
			unc = append(unc, rec)
		}
	}
	if len(unc) != 1 {
		t.Fatalf("len(unc)=%d want 1", len(unc))
	}
	if strVal(unc[0]["op"]) != "put_replay" || strVal(unc[0]["key"]) != testKey || !hasInt64(unc[0], "epoch", 4) {
		t.Fatalf("unexpected uncertain record: %v", unc[0])
	}
	// A journal replay ignores the uncertain record: oracle is identical.
	replayed, err := ReplayOracle(f.ep.Run.Journal.Path, 4)
	if err != nil {
		t.Fatalf("ReplayOracle: %v", err)
	}
	if replayed.Snapshot() != f.before {
		t.Fatalf("replayed oracle mismatch:\ngot:  %s\nwant: %s", replayed.Snapshot(), f.before)
	}
}

func TestRepeatedDropsThenTransientsThenOK(t *testing.T) {
	f := newReplayFixture(t)
	f.script(errStep(dropErr), errStep(dropErr), errResp(503, "locked"), errResp(503, "in_doubt"), goodResp(nil))
	ok, err := f.verify()
	if err != nil || !ok {
		t.Fatalf("verify() = (%v, %v), want (true, nil)", ok, err)
	}
	if f.ev("put_replay_uncertain") != 2 {
		t.Fatalf("put_replay_uncertain=%d want 2", f.ev("put_replay_uncertain"))
	}
	if f.ev("put_replay_uncertain_resolved") != 1 {
		t.Fatalf("put_replay_uncertain_resolved=%d want 1", f.ev("put_replay_uncertain_resolved"))
	}
	if len(f.repairs) != 1 || f.repairs[0].dir != testD {
		t.Fatalf("repairs=%+v want [{dir:%s}]", f.repairs, testD)
	}
	if f.repairs[0].timeout == nil {
		t.Fatalf("expected non-nil repair timeout")
	}
	f.assertSameKeyAndBody()
	f.assertOracleUnchanged()
}

// ---- dropped response followed by a wrong reply still fails

func TestDroppedResponseThenWrongReplyFails(t *testing.T) {
	f := newReplayFixture(t)
	otherSum := sha256.Sum256([]byte("other"))
	cases := []struct {
		name string
		bad  fakeResp
	}{
		{"new generation (replay applied as a new write)", fakeResp{status: 201, data: goodResp(map[string]any{"generation": 18, "replayed": false}).data, headers: map[string]string{}}},
		{"same status, other generation", goodResp(map[string]any{"generation": 16})},
		{"not marked replayed", goodResp(map[string]any{"replayed": false})},
		{"different hash", goodResp(map[string]any{"sha256": hex.EncodeToString(otherSum[:])})},
		{"different size", goodResp(map[string]any{"size": testSize + 1})},
		{"key forgotten / conflict", errResp(409, "idempotency_conflict")},
		{"path gone", errResp(404, "not_found")},
		{"garbage body", fakeResp{status: 200, data: []byte("<html>oops</html>"), headers: map[string]string{}}},
		{"507 is not a replay transient", errResp(507, "insufficient_storage")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f.calls = nil
			f.script(errStep(dropErr), tc.bad)
			_, err := f.verify()
			sf := assertSeriousFailure(t, err, "idempotent replay mismatch")
			if !boolValExact(sf.Detail["uncertain"]) {
				t.Fatalf("expected detail[uncertain]=true, got %v", sf.Detail["uncertain"])
			}
			first, _ := sf.Detail["first"].(map[string]any)
			if !hasInt64(first, "generation", 17) {
				t.Fatalf("expected detail[first][generation]=17, got %v", first)
			}
		})
	}
	if f.ev("idempotent_replays_verified") != 0 {
		t.Fatalf("idempotent_replays_verified=%d want 0", f.ev("idempotent_replays_verified"))
	}
	if f.ev("put_replay_uncertain_resolved") != 0 {
		t.Fatalf("put_replay_uncertain_resolved=%d want 0", f.ev("put_replay_uncertain_resolved"))
	}
	f.assertOracleUnchanged()
}

func TestUnresolvableTimesOut(t *testing.T) {
	f := newReplayFixture(t)
	f.w.ReplayDeadline = 0.2
	f.ep.DaemonUp.Clear()
	sleepFn = f.origSleep
	f.ep.DaemonUp.WaitHook = func(float64) bool {
		f.origSleep(10 * time.Millisecond)
		return false
	}
	httpReqFn = func(int, string, string, []byte, map[string]string, float64) (int, []byte, map[string]string, error) {
		return 0, nil, nil, dropErr
	}
	_, err := f.verify()
	assertSeriousFailure(t, err, "could not be resolved")
	if f.ev("idempotent_replays_verified") != 0 {
		t.Fatalf("idempotent_replays_verified=%d want 0", f.ev("idempotent_replays_verified"))
	}
}

func TestRequestTimeoutBoundedByDeadline(t *testing.T) {
	f := newReplayFixture(t)
	var seen []float64
	httpReqFn = func(port int, method, path string, body []byte, headers map[string]string, timeoutSec float64) (int, []byte, map[string]string, error) {
		seen = append(seen, timeoutSec)
		if len(seen) == 1 {
			return 0, nil, nil, dropErr
		}
		g := goodResp(nil)
		return g.status, g.data, g.headers, nil
	}
	f.w.ReplayDeadline = 30.0
	ok, err := f.verify()
	if err != nil || !ok {
		t.Fatalf("verify() = (%v, %v), want (true, nil)", ok, err)
	}
	if len(seen) != 2 {
		t.Fatalf("len(seen)=%d want 2 (%v)", len(seen), seen)
	}
	for _, s := range seen {
		if !(s > 0 && s <= 30.0) {
			t.Fatalf("timeout out of bounds (0, 30]: %v", seen)
		}
	}
}

func TestValidReplyAfterDeadlineIsNotVerified(t *testing.T) {
	f := newReplayFixture(t)
	clk := f.fakeClock()
	f.w.ReplayDeadline = 10.0
	var timeouts []float64
	httpReqFn = func(port int, method, path string, body []byte, headers map[string]string, timeoutSec float64) (int, []byte, map[string]string, error) {
		timeouts = append(timeouts, timeoutSec)
		if len(timeouts) == 1 {
			*clk += 4.0
			return 0, nil, nil, dropErr
		}
		*clk += 7.0 // a correct reply that arrives 1 s after the deadline
		g := goodResp(nil)
		return g.status, g.data, g.headers, nil
	}
	_, err := f.verify()
	assertSeriousFailure(t, err, "could not be resolved")
	if len(timeouts) != 2 || timeouts[0] != 10.0 || timeouts[1] != 6.0 {
		t.Fatalf("timeouts=%v want [10 6]", timeouts)
	}
	if f.ev("idempotent_replays_verified") != 0 {
		t.Fatalf("idempotent_replays_verified=%d want 0", f.ev("idempotent_replays_verified"))
	}
	if f.ev("put_replay_uncertain_resolved") != 0 {
		t.Fatalf("put_replay_uncertain_resolved=%d want 0", f.ev("put_replay_uncertain_resolved"))
	}
}

func TestInDoubtRepairBoundedByDeadline(t *testing.T) {
	f := newReplayFixture(t)
	clk := f.fakeClock()
	f.w.ReplayDeadline = 10.0
	f.repairHook = func(d string, timeout *float64) error {
		if timeout == nil || *timeout != 7.0 {
			t.Fatalf("repair timeout=%v want 7.0", timeout)
		}
		*clk += *timeout
		return &TimeoutError{Msg: "repair: lock wait exceeded"}
	}
	f.script(
		fnStep(func() fakeResp {
			*clk += 3.0
			return errStep(dropErr)
		}),
		errResp(503, "in_doubt"),
		goodResp(nil),
	)
	_, err := f.verify()
	assertSeriousFailure(t, err, "repair exceeded deadline")
	if len(f.calls) != 2 {
		t.Fatalf("len(calls)=%d want 2 (no further PUT after repair expired)", len(f.calls))
	}
	if f.ev("idempotent_replays_verified") != 0 {
		t.Fatalf("idempotent_replays_verified=%d want 0", f.ev("idempotent_replays_verified"))
	}
	if f.ev("put_replay_uncertain_resolved") != 0 {
		t.Fatalf("put_replay_uncertain_resolved=%d want 0", f.ev("put_replay_uncertain_resolved"))
	}
}

func TestSlowRepairThenNoFurtherPut(t *testing.T) {
	f := newReplayFixture(t)
	clk := f.fakeClock()
	f.w.ReplayDeadline = 10.0
	f.repairHook = func(d string, timeout *float64) error {
		*clk += 11.0
		return nil
	}
	f.script(errStep(dropErr), errResp(503, "in_doubt"), goodResp(nil))
	_, err := f.verify()
	assertSeriousFailure(t, err, "could not be resolved")
	if len(f.calls) != 2 {
		t.Fatalf("len(calls)=%d want 2", len(f.calls))
	}
	if f.ev("idempotent_replays_verified") != 0 {
		t.Fatalf("idempotent_replays_verified=%d want 0", f.ev("idempotent_replays_verified"))
	}
	if f.ev("put_replay_uncertain_resolved") != 0 {
		t.Fatalf("put_replay_uncertain_resolved=%d want 0", f.ev("put_replay_uncertain_resolved"))
	}
}

func TestStopsWhenRunAlreadyFailed(t *testing.T) {
	f := newReplayFixture(t)
	f.script(errStep(dropErr), goodResp(nil))
	f.ep.Run.Failed.Set()
	_, err := f.verify()
	assertSeriousFailure(t, err, "")
	if len(f.calls) != 0 {
		t.Fatalf("len(calls)=%d want 0", len(f.calls))
	}
}

// ---- RealRepairDeadlineTest: uses the real Epoch.Repair and Daemon.Job loops; only transport and clock are fake.

type realRepairFixture struct {
	*replayFixture
	clock      *float64
	adminCalls []adminCall
}

func newRealRepairFixture(t *testing.T) *realRepairFixture {
	t.Helper()
	base := newReplayFixture(t)
	clk := base.fakeClock()
	dmn := &Daemon{
		AdminPort: 2,
		alock:     NewTimedLock(),
	}
	base.ep.Daemon = dmn
	base.ep.RepairLock = NewTimedLock()
	base.ep.RepairHook = nil // use real Epoch.Repair!
	return &realRepairFixture{
		replayFixture: base,
		clock:         clk,
	}
}

func (rf *realRepairFixture) transport(userSteps []fakeResp, adminFn func(method, path string, timeout float64) fakeResp) {
	queue := append([]fakeResp(nil), userSteps...)
	httpReqFn = func(port int, method, path string, body []byte, headers map[string]string, timeoutSec float64) (int, []byte, map[string]string, error) {
		if port == 2 {
			rf.adminCalls = append(rf.adminCalls, adminCall{method: method, path: path, timeout: timeoutSec})
			r := adminFn(method, path, timeoutSec)
			if r.err != nil {
				return 0, nil, nil, r.err
			}
			return r.status, r.data, r.headers, nil
		}
		hc := make(map[string]string, len(headers))
		for k, v := range headers {
			hc[k] = v
		}
		rf.calls = append(rf.calls, recordedCall{method: method, path: path, body: body, headers: hc})
		if len(queue) == 0 {
			rf.t.Fatalf("unexpected extra user HTTP call: %s %s", method, path)
		}
		step := queue[0]
		queue = queue[1:]
		if step.fn != nil {
			step = step.fn()
		}
		if step.err != nil {
			return 0, nil, nil, step.err
		}
		return step.status, step.data, step.headers, nil
	}
}

func TestDaemonJobBusyExhaustsBudgetNoResubmit(t *testing.T) {
	rf := newRealRepairFixture(t)
	rf.transport(nil, func(method, path string, timeout float64) fakeResp {
		*rf.clock += 5.0 // busy answer arrives after the whole budget
		return errResp(409, "busy")
	})
	_, err := rf.ep.Daemon.Job("/api/repair", map[string]any{"dir": testD}, 4.0)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout error, got %v", err)
	}
	want := []adminCall{{method: "POST", path: "/api/repair", timeout: 4.0}}
	if len(rf.adminCalls) != len(want) || rf.adminCalls[0] != want[0] {
		t.Fatalf("adminCalls=%+v want %+v", rf.adminCalls, want)
	}
}

func TestDaemonJobPollBounded(t *testing.T) {
	rf := newRealRepairFixture(t)
	rf.transport(nil, func(method, path string, timeout float64) fakeResp {
		*rf.clock += 2.0
		if method == "POST" {
			b, _ := json.Marshal(map[string]any{"id": "j1"})
			return fakeResp{status: 202, data: b, headers: map[string]string{}}
		}
		b, _ := json.Marshal(map[string]any{"state": "running"})
		return fakeResp{status: 200, data: b, headers: map[string]string{}}
	})
	_, err := rf.ep.Daemon.Job("/api/repair", map[string]any{"dir": testD}, 5.0)
	if err == nil {
		t.Fatalf("expected timeout error, got nil")
	}
	wantTimeouts := []float64{5.0, 3.0, 1.0}
	if len(rf.adminCalls) != len(wantTimeouts) {
		t.Fatalf("adminCalls=%+v want timeouts %v", rf.adminCalls, wantTimeouts)
	}
	for i, wt := range wantTimeouts {
		if rf.adminCalls[i].timeout != wt {
			t.Fatalf("call %d timeout=%v want %v (all=%+v)", i, rf.adminCalls[i].timeout, wt, rf.adminCalls)
		}
	}
}

func TestDaemonJobAdminRequestCutOff(t *testing.T) {
	rf := newRealRepairFixture(t)
	rf.transport(nil, func(method, path string, timeout float64) fakeResp {
		*rf.clock += timeout // socket timeout = remaining budget
		return errStep(&UncertainError{Msg: "timed out"})
	})
	to := 6.0
	_, err := rf.ep.Repair(testD, &to)
	var te *TimeoutError
	if !errors.As(err, &te) {
		t.Fatalf("expected *TimeoutError, got %T: %v", err, err)
	}
	want := []adminCall{{method: "POST", path: "/api/repair", timeout: 6.0}}
	if len(rf.adminCalls) != 1 || rf.adminCalls[0] != want[0] {
		t.Fatalf("adminCalls=%+v want %+v", rf.adminCalls, want)
	}
}

func TestReplayInDoubtRealRepairBusyPastDeadline(t *testing.T) {
	rf := newRealRepairFixture(t)
	rf.w.ReplayDeadline = 10.0
	rf.transport([]fakeResp{
		fnStep(func() fakeResp {
			*rf.clock += 3.0
			return errStep(dropErr)
		}),
		errResp(503, "in_doubt"),
		goodResp(nil),
	}, func(method, path string, timeout float64) fakeResp {
		*rf.clock += 4.0
		return errResp(409, "busy")
	})
	_, err := rf.verify()
	assertSeriousFailure(t, err, "repair exceeded deadline")
	if len(rf.adminCalls) != 2 || rf.adminCalls[0].method != "POST" || rf.adminCalls[1].method != "POST" {
		t.Fatalf("adminCalls=%+v want two POSTs", rf.adminCalls)
	}
	if rf.adminCalls[0].timeout != 7.0 || rf.adminCalls[1].timeout != 3.0 {
		t.Fatalf("adminCall timeouts=[%v, %v] want [7, 3]", rf.adminCalls[0].timeout, rf.adminCalls[1].timeout)
	}
	if len(rf.calls) != 2 {
		t.Fatalf("len(calls)=%d want 2 (no PUT after expired repair)", len(rf.calls))
	}
	if rf.ev("idempotent_replays_verified") != 0 {
		t.Fatalf("idempotent_replays_verified=%d want 0", rf.ev("idempotent_replays_verified"))
	}
	if rf.ev("put_replay_uncertain_resolved") != 0 {
		t.Fatalf("put_replay_uncertain_resolved=%d want 0", rf.ev("put_replay_uncertain_resolved"))
	}
}

func TestReplayInDoubtRealRepairSucceeds(t *testing.T) {
	rf := newRealRepairFixture(t)
	rf.w.ReplayDeadline = 60.0
	rf.transport([]fakeResp{
		errStep(dropErr),
		errResp(503, "in_doubt"),
		goodResp(nil),
	}, func(method, path string, timeout float64) fakeResp {
		*rf.clock += 1.0
		if method == "POST" {
			b, _ := json.Marshal(map[string]any{"id": "j1"})
			return fakeResp{status: 202, data: b, headers: map[string]string{}}
		}
		b, _ := json.Marshal(map[string]any{"state": "succeeded", "result": map[string]any{}})
		return fakeResp{status: 200, data: b, headers: map[string]string{}}
	})
	ok, err := rf.verify()
	if err != nil || !ok {
		t.Fatalf("verify() = (%v, %v), want (true, nil)", ok, err)
	}
	if rf.ev("repair_jobs") != 1 {
		t.Fatalf("repair_jobs=%d want 1", rf.ev("repair_jobs"))
	}
	if rf.ev("put_replay_uncertain_resolved") != 1 {
		t.Fatalf("put_replay_uncertain_resolved=%d want 1", rf.ev("put_replay_uncertain_resolved"))
	}
	rf.assertOracleUnchanged()
}
