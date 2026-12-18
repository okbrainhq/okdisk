package soak

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"okdisk/tests/testutil"
)

type Config struct {
	CLI              string  `json:"cli"`
	Daemon           string  `json:"daemon"`
	Duration         float64 `json:"duration"`
	Seed             string  `json:"seed"`
	Workers          int     `json:"workers"`
	EpochSeconds     float64 `json:"epoch_seconds"`
	EventInterval    float64 `json:"event_interval"`
	AbsenceSeconds   float64 `json:"absence_seconds"`
	CleanupInterval  float64 `json:"cleanup_interval"`
	MaxOpsPerSec     float64 `json:"max_ops_per_sec"`
	MaxUploadBPS     int64   `json:"max_upload_bps"`
	MaxUpload        int64   `json:"max_upload"`
	DiskRotate       int64   `json:"disk_rotate"`
	DiskHard         int64   `json:"disk_hard"`
	MinFree          int64   `json:"min_free"`
	RootParent       string  `json:"root_parent"`
	MaxEpochs        int     `json:"max_epochs"`
	ProgressInterval float64 `json:"progress_interval"`
	ReplayProbeRate  float64 `json:"replay_probe_rate"`
	SelfTestFault    bool    `json:"self_test_fault"`
	Keep             bool    `json:"keep"`
	KeepRunDir       bool    `json:"keep_run_dir"`
}

func DefaultConfig() *Config {
	return &Config{
		CLI:              testutil.CLIPath(),
		Daemon:           testutil.DaemonPath(),
		Duration:         1800,
		Seed:             "20261206",
		Workers:          4,
		EpochSeconds:     480,
		EventInterval:    40,
		AbsenceSeconds:   15,
		CleanupInterval:  15,
		MaxOpsPerSec:     60,
		MaxUploadBPS:     3 * MiB / 2,
		MaxUpload:        4 * MiB,
		DiskRotate:       320 * MiB,
		DiskHard:         480 * MiB,
		MinFree:          4 << 30,
		RootParent:       "/var/tmp",
		MaxEpochs:        0,
		ProgressInterval: 60,
		ReplayProbeRate:  0.04,
		SelfTestFault:    false,
		Keep:             false,
		KeepRunDir:       false,
	}
}

func ParseArgs(argv []string) (*Config, error) {
	cfg := DefaultConfig()
	fs := flag.NewFlagSet("durability-http-soak", flag.ContinueOnError)
	fs.StringVar(&cfg.CLI, "cli", cfg.CLI, "path to okdiskctl")
	fs.StringVar(&cfg.Daemon, "daemon", cfg.Daemon, "path to okdisk-native")
	fs.Float64Var(&cfg.Duration, "duration", cfg.Duration, "required workload-active seconds (default 1800)")
	fs.StringVar(&cfg.Seed, "seed", cfg.Seed, "deterministic seed")
	fs.IntVar(&cfg.Workers, "workers", cfg.Workers, "number of concurrent worker goroutines")
	fs.Float64Var(&cfg.EpochSeconds, "epoch-seconds", cfg.EpochSeconds, "workload-active seconds per epoch")
	fs.Float64Var(&cfg.EventInterval, "event-interval", cfg.EventInterval, "workload-active seconds between chaos events")
	fs.Float64Var(&cfg.AbsenceSeconds, "absence-seconds", cfg.AbsenceSeconds, "workload-active seconds with a store absent")
	fs.Float64Var(&cfg.CleanupInterval, "cleanup-interval", cfg.CleanupInterval, "wall seconds between cleanup cycles")
	fs.Float64Var(&cfg.MaxOpsPerSec, "max-ops-per-sec", cfg.MaxOpsPerSec, "aggregate operation rate limit")
	fs.Int64Var(&cfg.MaxUploadBPS, "max-upload-bps", cfg.MaxUploadBPS, "aggregate upload byte rate (pacing)")
	fs.Int64Var(&cfg.MaxUpload, "max-upload", cfg.MaxUpload, "listener max_upload_bytes")
	fs.Int64Var(&cfg.DiskRotate, "disk-rotate", cfg.DiskRotate, "end the epoch early above this many bytes")
	fs.Int64Var(&cfg.DiskHard, "disk-hard", cfg.DiskHard, "abort above this (must stay < 512 MiB)")
	fs.Int64Var(&cfg.MinFree, "min-free", cfg.MinFree, "abort if the filesystem has less free space")
	fs.StringVar(&cfg.RootParent, "root-parent", cfg.RootParent, "parent for the run dir (use a disk-backed fs)")
	fs.IntVar(&cfg.MaxEpochs, "max-epochs", cfg.MaxEpochs, "0 = until --duration")
	fs.Float64Var(&cfg.ProgressInterval, "progress-interval", cfg.ProgressInterval, "progress log interval in seconds")
	fs.Float64Var(&cfg.ReplayProbeRate, "replay-probe-rate", cfg.ReplayProbeRate, "fraction of acknowledged PUTs re-sent with the same Idempotency-Key")
	fs.BoolVar(&cfg.SelfTestFault, "self-test-fault", cfg.SelfTestFault, "negative control: corrupt every replica of one file; the run must FAIL")
	fs.BoolVar(&cfg.Keep, "keep", cfg.Keep, "keep passing epoch dirs (disk budget still applies)")
	fs.BoolVar(&cfg.KeepRunDir, "keep-run-dir", cfg.KeepRunDir, "keep the run dir (journal, logs) on success")

	if err := fs.Parse(argv); err != nil {
		return nil, err
	}
	if cfg.DiskHard >= 512*MiB {
		return nil, errors.New("--disk-hard must be below 512 MiB")
	}
	if cfg.DiskRotate >= cfg.DiskHard {
		return nil, errors.New("--disk-rotate must be below --disk-hard")
	}
	if cfg.MaxUpload < (5<<20)/2 {
		return nil, errors.New("--max-upload must be >= 2.5 MiB (largest generated file)")
	}
	return cfg, nil
}

type Run struct {
	Args        *Config
	RawArgs     []string
	CLI         string
	DaemonBin   string
	Root        string
	Journal     *Journal
	Metrics     *Metrics
	Workload    *ActiveClock
	Failed      *Event
	failMu      sync.Mutex
	Failure     map[string]any
	DiskSoft    *Event
	DiskHard    *Event
	diskMu      sync.Mutex
	DiskPeak    int64
	DiskSamples int64
	FSFreeMin   *uint64
	OpsBucket   *TokenBucket
	UpBucket    *TokenBucket
	logMu       sync.Mutex
	logFH       *os.File
	Epochs      []map[string]any
	TStart      float64
	StopMon     *Event
	SummaryData map[string]any
}

func NewRun(cfg *Config, rawArgs []string) (*Run, error) {
	cliAbs, err := filepath.Abs(cfg.CLI)
	if err != nil {
		return nil, err
	}
	daemonAbs, err := filepath.Abs(cfg.Daemon)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.RootParent, 0o755); err != nil {
		return nil, err
	}
	root, err := os.MkdirTemp(cfg.RootParent, "okdisk-http-soak-")
	if err != nil {
		return nil, err
	}
	journal, err := NewJournal(filepath.Join(root, "oracle-journal.jsonl"))
	if err != nil {
		return nil, err
	}
	logFH, err := os.OpenFile(filepath.Join(root, "soak.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		_ = journal.Close()
		return nil, err
	}

	opsBurst := math.Max(4.0, float64(cfg.Workers))
	upBurst := math.Max(float64(cfg.MaxUploadBPS), float64(3*MiB))
	return &Run{
		Args:      cfg,
		RawArgs:   append([]string(nil), rawArgs...),
		CLI:       cliAbs,
		DaemonBin: daemonAbs,
		Root:      root,
		Journal:   journal,
		Metrics:   NewMetrics(),
		Workload:  NewActiveClock(),
		Failed:    NewEvent(),
		DiskSoft:  NewEvent(),
		DiskHard:  NewEvent(),
		OpsBucket: NewTokenBucket(cfg.MaxOpsPerSec, opsBurst),
		UpBucket:  NewTokenBucket(float64(cfg.MaxUploadBPS), upBurst),
		logFH:     logFH,
		Epochs:    []map[string]any{},
		TStart:    nowS(),
		StopMon:   NewEvent(),
	}, nil
}

func (r *Run) Log(msg string) {
	line := fmt.Sprintf("[%8.1fs] %s", nowS()-r.TStart, msg)
	r.logMu.Lock()
	fmt.Println(line)
	if r.logFH != nil {
		_, _ = r.logFH.WriteString(line + "\n")
	}
	r.logMu.Unlock()
}

func (r *Run) Fail(err error, ctx map[string]any) {
	r.failMu.Lock()
	defer r.failMu.Unlock()
	if r.Failed.IsSet() {
		return
	}
	detail := map[string]any{}
	var sf *SeriousFailure
	if errors.As(err, &sf) && sf.Detail != nil {
		detail = sf.Detail
	}
	f := map[string]any{
		"message": err.Error(),
		"detail":  detail,
	}
	for k, v := range ctx {
		f[k] = v
	}
	r.Failure = f
	r.Failed.Set()
}

func (r *Run) GetDiskPeak() int64 {
	r.diskMu.Lock()
	v := r.DiskPeak
	r.diskMu.Unlock()
	return v
}

func (r *Run) Monitor(done chan struct{}) {
	defer close(done)
	last := 0.0
	for !r.StopMon.IsSet() {
		b := treeBytes(r.Root)
		free, ferr := diskFree(r.Root)
		r.diskMu.Lock()
		if b > r.DiskPeak {
			r.DiskPeak = b
		}
		peak := r.DiskPeak
		r.DiskSamples++
		if ferr == nil {
			if r.FSFreeMin == nil || free < *r.FSFreeMin {
				fv := free
				r.FSFreeMin = &fv
			}
		}
		r.diskMu.Unlock()

		if b >= r.Args.DiskRotate {
			r.DiskSoft.Set()
		}
		if b >= r.Args.DiskHard || (ferr == nil && free < uint64(r.Args.MinFree)) {
			r.DiskHard.Set()
		}
		if nowS()-last >= r.Args.ProgressInterval {
			last = nowS()
			ops := r.Metrics.TotalOps()
			up, down := r.Metrics.BytesSnapshot()
			r.Log(fmt.Sprintf("progress: workload-active %.0f/%.0fs, ops %d, up %.0f MiB, down %.0f MiB, disk %.0f MiB (peak %.0f), journal %d",
				r.Workload.Value(), r.Args.Duration, ops,
				float64(up)/float64(MiB), float64(down)/float64(MiB),
				float64(b)/float64(MiB), float64(peak)/float64(MiB),
				r.Journal.RecordCount()))
		}
		r.StopMon.Wait(1.0)
	}
}

func (r *Run) Execute() int {
	a := r.Args
	r.Log(fmt.Sprintf("run dir %s; seed %s; workers %d; duration %.0fs (workload-active); epoch<= %.0fs; disk rotate %d MiB, hard %d MiB; ops<= %.0f/s; upload<= %.2f MiB/s",
		r.Root, a.Seed, a.Workers, a.Duration, a.EpochSeconds,
		a.DiskRotate/MiB, a.DiskHard/MiB, a.MaxOpsPerSec, float64(a.MaxUploadBPS)/float64(MiB)))

	monDone := make(chan struct{})
	go r.Monitor(monDone)

	var ep *Epoch
	defer func() {
		r.StopMon.Set()
		<-monDone
		r.Summary()
		r.logMu.Lock()
		if r.logFH != nil {
			_ = r.logFH.Close()
			r.logFH = nil
		}
		r.logMu.Unlock()
	}()

	handleErr := func(err error) int {
		var sf *SeriousFailure
		if errors.As(err, &sf) {
			r.failMu.Lock()
			hasFailure := r.Failure != nil
			if hasFailure && len(sf.Detail) > 0 {
				if _, exists := r.Failure["controller"]; !exists {
					r.Failure["controller"] = map[string]any{
						"message": sf.Error(),
						"detail":  sf.Detail,
					}
				}
			}
			r.failMu.Unlock()
			if !hasFailure {
				r.Fail(sf, nil)
			}
		} else {
			r.Fail(newSeriousFailure(fmt.Sprintf("harness error: %v", err), nil), nil)
		}
		return r.Preserve(ep)
	}

	idx := 0
	for r.Workload.Value() < a.Duration && (a.MaxEpochs == 0 || idx < a.MaxEpochs) {
		idx++
		r.DiskSoft.Clear()
		ep = NewEpoch(r, idx)
		t0 := nowS()
		w0 := r.Workload.Value()
		r.Log(fmt.Sprintf("epoch %d: setup (%s)", idx, ep.Seed))
		if err := ep.Setup(); err != nil {
			return handleErr(err)
		}
		if err := ep.RunLoad(); err != nil {
			return handleErr(err)
		}
		if r.Failed.IsSet() {
			r.failMu.Lock()
			msg := strVal(r.Failure["message"])
			r.failMu.Unlock()
			return handleErr(newSeriousFailure(msg, nil))
		}
		wl := r.Workload.Value() - w0
		r.Log(fmt.Sprintf("epoch %d: load done (%.0fs workload-active; disk soft=%v); final verification",
			idx, wl, r.DiskSoft.IsSet()))
		if err := ep.Final(); err != nil {
			return handleErr(err)
		}
		info := map[string]any{
			"epoch":             idx,
			"seed":              ep.Seed,
			"workload_active_s": round1(wl),
			"wall_s":            round1(nowS() - t0),
			"stores":            ep.StoreIDs,
		}
		for k, v := range ep.FinalStats {
			info[k] = v
		}
		r.Epochs = append(r.Epochs, info)
		if !a.Keep {
			if err := ep.CleanupDir(); err != nil {
				return handleErr(err)
			}
		}
		ep = nil
	}
	return 0
}

func (r *Run) Preserve(ep *Epoch) int {
	r.failMu.Lock()
	if r.Failure == nil {
		r.Failure = map[string]any{"message": "unknown failure", "detail": map[string]any{}}
	}
	if ep != nil {
		ep.StopWorkers.Set()
		ep.Resume()
		if ep.Daemon != nil && ep.Daemon.HasProc() {
			ep.Daemon.Stop(30.0)
		}
		r.Failure["epoch"] = ep.Index
		r.Failure["epoch_dir"] = ep.Root
		r.Failure["epoch_seed"] = ep.Seed
	}
	r.Failure["journal"] = r.Journal.Path
	reproParts := append([]string{"go", "run", "-C", "linux", "./tests/soak/cmd"}, r.RawArgs...)
	r.Failure["repro"] = strings.Join(reproParts, " ")
	failCopy := r.Failure
	r.failMu.Unlock()

	if b, err := json.MarshalIndent(failCopy, "", "  "); err == nil {
		_ = os.WriteFile(filepath.Join(r.Root, "failure.json"), b, 0o644)
	}
	r.Log(fmt.Sprintf("SERIOUS FAILURE: %s", strVal(failCopy["message"])))
	detailBytes, _ := json.Marshal(failCopy["detail"])
	r.Log(fmt.Sprintf("  detail: %s", truncStr(string(detailBytes), 2000)))
	r.Log(fmt.Sprintf("  evidence preserved in %s (failure.json, journal, epoch dir)", r.Root))
	return 1
}

func (r *Run) Summary() {
	m := r.Metrics
	wall := nowS() - r.TStart
	active := r.Workload.Value()

	m.mu.Lock()
	lat := make(map[string]any)
	latKeys := make([]string, 0, len(m.Lat))
	for k := range m.Lat {
		latKeys = append(latKeys, k)
	}
	sort.Strings(latKeys)
	for _, k := range latKeys {
		v := m.Lat[k]
		if len(v) == 0 {
			continue
		}
		maxV := v[0]
		for _, x := range v[1:] {
			if x > maxV {
				maxV = x
			}
		}
		lat[k] = map[string]any{
			"n":      len(v),
			"p50_ms": round1(*pct(v, 50) * 1000),
			"p95_ms": round1(*pct(v, 95) * 1000),
			"p99_ms": round1(*pct(v, 99) * 1000),
			"max_ms": round1(maxV * 1000),
		}
	}
	var totalOps, okOps int64
	opsCopy := make(map[string]int64, len(m.Ops))
	for k, v := range m.Ops {
		opsCopy[k] = v
		totalOps += v
		if strings.HasSuffix(k, ":ok") {
			okOps += v
		}
	}
	eventsCopy := make(map[string]int64, len(m.Events))
	for k, v := range m.Events {
		eventsCopy[k] = v
	}
	errorsCopy := make(map[string]int64, len(m.Errors))
	for k, v := range m.Errors {
		errorsCopy[k] = v
	}
	anomaliesCopy := append([]string(nil), m.Anomalies...)
	bytesUp := m.BytesUp
	bytesDown := m.BytesDown
	m.mu.Unlock()

	r.diskMu.Lock()
	diskPeak := r.DiskPeak
	diskSamples := r.DiskSamples
	var fsFreeMin uint64
	if r.FSFreeMin != nil {
		fsFreeMin = *r.FSFreeMin
	}
	r.diskMu.Unlock()

	result := "INCOMPLETE"
	if r.Failed.IsSet() {
		result = "FAIL"
	} else if active >= r.Args.Duration {
		result = "PASS"
	}
	intMismatches := 0
	if r.Failed.IsSet() {
		intMismatches = 1
	}

	var reqPerActive, upPerActive, downPerActive float64
	if active > 0 {
		reqPerActive = round2(float64(totalOps) / active)
		upPerActive = round3(float64(bytesUp) / float64(MiB) / active)
		downPerActive = round3(float64(bytesDown) / float64(MiB) / active)
	}

	r.failMu.Lock()
	failure := r.Failure
	r.failMu.Unlock()

	s := map[string]any{
		"result":                    result,
		"seed":                      r.Args.Seed,
		"args":                      r.Args,
		"run_dir":                   r.Root,
		"wall_s":                    round1(wall),
		"workload_active_s":         round1(active),
		"requests_total":            totalOps,
		"requests_2xx_or_expected":  okOps,
		"requests_per_active_s":     reqPerActive,
		"upload_mib":                round1(float64(bytesUp) / float64(MiB)),
		"download_mib":              round1(float64(bytesDown) / float64(MiB)),
		"upload_mib_per_active_s":   upPerActive,
		"download_mib_per_active_s": downPerActive,
		"ops":                       opsCopy,
		"latency":                   lat,
		"events":                    eventsCopy,
		"transient_errors_retried":  errorsCopy,
		"anomalies":                 anomaliesCopy,
		"integrity_mismatches":      intMismatches,
		"disk_peak_mib":             round1(float64(diskPeak) / float64(MiB)),
		"disk_samples":              diskSamples,
		"fs_free_min_gib":           round1(float64(fsFreeMin) / float64(1<<30)),
		"journal_records":           r.Journal.RecordCount(),
		"epochs":                    r.Epochs,
		"failure":                   failure,
	}
	_ = r.Journal.Close()

	summaryPath := filepath.Join(r.Root, "summary.json")
	if b, err := json.MarshalIndent(s, "", "  "); err == nil {
		_ = os.WriteFile(summaryPath, b, 0o644)
	}
	brief := map[string]any{
		"result":                s["result"],
		"seed":                  s["seed"],
		"wall_s":                s["wall_s"],
		"workload_active_s":     s["workload_active_s"],
		"requests_total":        s["requests_total"],
		"requests_per_active_s": s["requests_per_active_s"],
		"upload_mib":            s["upload_mib"],
		"download_mib":          s["download_mib"],
		"disk_peak_mib":         s["disk_peak_mib"],
		"integrity_mismatches":  s["integrity_mismatches"],
	}
	briefBytes, _ := json.Marshal(brief)
	r.Log("SUMMARY " + string(briefBytes))
	r.Log("summary: " + summaryPath)
	r.SummaryData = s
}

func Main(argv []string) int {
	cfg, err := ParseArgs(argv)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if os.Geteuid() == 0 {
		fmt.Fprintln(os.Stderr, "refusing to run as root")
		return 2
	}
	if !testutil.IsExecutable(cfg.CLI) {
		fmt.Fprintf(os.Stderr, "okdiskctl not found at %s; run: make -f linux/core.mk core\n", cfg.CLI)
		return 2
	}
	if !testutil.IsExecutable(cfg.Daemon) {
		fmt.Fprintf(os.Stderr, "okdisk-native not found at %s\n", cfg.Daemon)
		return 2
	}
	if err := os.MkdirAll(cfg.RootParent, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "cannot access --root-parent %s: %v\n", cfg.RootParent, err)
		return 2
	}
	free, err := diskFree(cfg.RootParent)
	if err != nil || free < uint64(cfg.MinFree+cfg.DiskHard) {
		fmt.Fprintln(os.Stderr, "not enough free space under --root-parent")
		return 2
	}
	run, err := NewRun(cfg, argv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to initialize run: %v\n", err)
		return 2
	}
	rc := run.Execute()
	if rc == 0 && strVal(run.SummaryData["result"]) != "PASS" {
		rc = 3
	}
	if rc == 0 && !cfg.KeepRunDir {
		_ = os.Remove(run.Journal.Path)
		fmt.Printf("passed: journal removed; summary and log kept in %s\n", run.Root)
	}
	return rc
}
