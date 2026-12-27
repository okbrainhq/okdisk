package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	MaxCLIStdout = 64 * 1024 * 1024
	MaxCLIStderr = 64 * 1024
)

var (
	unavailableCodes = map[string]bool{
		"replica_unavailable": true,
		"replica_stale":       true,
		"insufficient_stores": true,
		"locked":              true,
		"in_doubt":            true,
		"frozen":              true,
		"read_only":           true,
		"not_initialized":     true,
		"timeout":             true,
		"cli_unavailable":     true,
		"busy":                true,
	}
	insufficientStorageCodes = map[string]bool{
		"no_space":      true,
		"staging_limit": true,
	}
	serviceUnavailableCodes = map[string]bool{
		"staging_unenforceable": true,
	}
	noRetryCodes = map[string]bool{
		"read_only":             true,
		"not_initialized":       true,
		"staging_unenforceable": true,
	}
	notFoundCodes = map[string]bool{
		"not_found": true,
	}
	conflictCodes = map[string]bool{
		"exists":               true,
		"not_empty":            true,
		"is_directory":         true,
		"not_directory":        true,
		"conflict":             true,
		"idempotency_conflict": true,
		"plan_invalid":         true,
		"plan_stale":           true,
		"candidate_invalid":    true,
		"regression_refused":   true,
		"unprovable":           true,
	}
	badRequestCodes = map[string]bool{
		"usage":            true,
		"invalid_argument": true,
		"invalid_path":     true,
		"unsafe_path":      true,
	}
	passthroughErrorFields = []string{"cause", "txid", "generation", "purged"}
)

type CliError struct {
	Code    string
	Payload map[string]any
	Msg     string
}

func (e *CliError) Error() string {
	if e.Msg != "" {
		return e.Msg
	}
	if e.Payload != nil {
		if m, ok := e.Payload["message"].(string); ok && m != "" {
			return m
		}
	}
	return e.Code
}

func (e *CliError) HTTPStatus() int {
	return HTTPStatusForCode(e.Code)
}

func HTTPStatusForCode(code string) int {
	if unavailableCodes[code] || serviceUnavailableCodes[code] {
		return 503
	}
	if insufficientStorageCodes[code] {
		return 507
	}
	if notFoundCodes[code] {
		return 404
	}
	if conflictCodes[code] {
		return 409
	}
	if code == "precondition_failed" || code == "not_sync" {
		return 412
	}
	if code == "too_large" {
		return 413
	}
	if badRequestCodes[code] {
		return 400
	}
	return 500
}

func CheckArg(value, what string) (string, error) {
	if value == "" {
		return "", &CliError{Code: "invalid_argument", Msg: what + " is required"}
	}
	if len(value) > 4096 {
		return "", &CliError{Code: "invalid_argument", Msg: what + " is too long"}
	}
	if strings.HasPrefix(value, "-") {
		return "", &CliError{Code: "invalid_argument", Msg: what + " must not start with '-'"}
	}
	for i := 0; i < len(value); i++ {
		b := value[i]
		if b < 0x20 || b == 0x7f {
			return "", &CliError{Code: "invalid_argument", Msg: what + " contains control characters"}
		}
	}
	return value, nil
}

func init() {
	if len(os.Args) >= 2 && os.Args[1] == "--internal-fsize-exec" {
		os.Exit(RunFsizeExec(os.Args[2:]))
	}
}

// RunFsizeExec implements the self-reexec RLIMIT_FSIZE launcher:
// okdiskd --internal-fsize-exec <limit> -- <argv...>
func RunFsizeExec(args []string) int {
	if len(args) < 3 {
		fmt.Println(`{"error":"staging_unenforceable","message":"invalid fsize-exec arguments"}`)
		return 1
	}
	limit, err := strconv.ParseUint(args[0], 10, 64)
	if err != nil || limit == 0 {
		fmt.Println(`{"error":"staging_unenforceable","message":"invalid download file-size limit"}`)
		return 1
	}
	if args[1] != "--" {
		fmt.Println(`{"error":"staging_unenforceable","message":"missing -- separator"}`)
		return 1
	}
	cmdArgv := args[2:]
	rl := syscall.Rlimit{Cur: limit, Max: limit}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &rl); err != nil {
		b, _ := json.Marshal(map[string]any{
			"error":   "staging_unenforceable",
			"message": fmt.Sprintf("cannot set download file-size limit: %v", err),
		})
		fmt.Println(string(b))
		return 1
	}
	signal.Reset(syscall.SIGPIPE, syscall.SIGXFSZ)
	if err := syscall.Exec(cmdArgv[0], cmdArgv, os.Environ()); err != nil {
		b, _ := json.Marshal(map[string]any{
			"error":   "cli_unavailable",
			"message": err.Error(),
		})
		fmt.Println(string(b))
		return 1
	}
	return 1
}

type Cli struct {
	Binary  string
	State   string
	Timeout time.Duration

	slots chan struct{}
	env   []string
	self  string
}

func NewCli(binary, state string, timeout time.Duration, maxConcurrency int) (*Cli, error) {
	absBin, err := filepath.Abs(binary)
	if err != nil {
		return nil, err
	}
	absState, err := filepath.Abs(state)
	if err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = 600 * time.Second
	}
	if maxConcurrency <= 0 {
		maxConcurrency = 8
	}
	selfExe, _ := os.Executable()
	return &Cli{
		Binary:  absBin,
		State:   absState,
		Timeout: timeout,
		slots:   make(chan struct{}, maxConcurrency),
		env: []string{
			"PATH=/usr/bin:/bin",
			"LANG=C.UTF-8",
			"LC_ALL=C.UTF-8",
		},
		self: selfExe,
	}, nil
}

func (c *Cli) Available() bool {
	st, err := os.Stat(c.Binary)
	if err != nil {
		return false
	}
	return st.Mode().IsRegular() && (st.Mode().Perm()&0o111) != 0
}

type RunOptions struct {
	Ctx               context.Context
	Timeout           time.Duration
	NoTimeout         bool
	WatchDir          string
	WatchLimit        int64
	OnProgress        func(JobProgress)
	KillOnParentDeath bool // Linux PR_SET_PDEATHSIG=SIGKILL (maintenance jobs only)
}

func (c *Cli) Run(command string, args ...string) (map[string]any, error) {
	return c.RunWithOptions(RunOptions{}, command, args...)
}

func (c *Cli) RunWithOptions(opts RunOptions, command string, args ...string) (map[string]any, error) {
	argv := make([]string, 0, 4+len(args))
	argv = append(argv, c.Binary, "--state", c.State, command)
	for _, a := range args {
		if strings.IndexByte(a, 0) >= 0 {
			return nil, &CliError{Code: "invalid_argument", Msg: "bad argument"}
		}
		argv = append(argv, a)
	}
	if !c.Available() {
		return nil, &CliError{Code: "cli_unavailable", Msg: fmt.Sprintf("okdiskctl not found at %s", c.Binary)}
	}

	var limit int64
	execPath := argv[0]
	execArgs := argv[1:]
	if opts.WatchDir != "" {
		limit = opts.WatchLimit
		if limit < 1 {
			limit = 1
		}
		if c.self != "" {
			execPath = c.self
			execArgs = append([]string{"--internal-fsize-exec", strconv.FormatInt(limit, 10), "--"}, argv...)
		} else if prlimit, err := exec.LookPath("prlimit"); err == nil {
			execPath = prlimit
			execArgs = append([]string{fmt.Sprintf("--fsize=%d", limit), "--"}, argv...)
		} else {
			return nil, &CliError{Code: "staging_unenforceable", Msg: "download file-size limiter is unavailable"}
		}
	}

	timeout := opts.Timeout
	if timeout <= 0 && !opts.NoTimeout {
		timeout = c.Timeout
	}

	if opts.Ctx != nil {
		select {
		case c.slots <- struct{}{}:
		case <-opts.Ctx.Done():
			return nil, &CliError{Code: "cancelled", Msg: fmt.Sprintf("okdiskctl %s cancelled", command)}
		}
	} else {
		c.slots <- struct{}{}
	}
	defer func() { <-c.slots }()

	cmd := exec.Command(execPath, execArgs...)
	env := make([]string, len(c.env), len(c.env)+1)
	copy(env, c.env)
	if opts.OnProgress != nil {
		env = append(env, "OKDISK_PROGRESS=1")
	}
	cmd.Env = env
	cmd.Stdin = nil
	configureProcAttr(cmd, opts.KillOnParentDeath)
	// Own both pipes instead of using StdoutPipe/StderrPipe: cmd.Wait closes those as soon as
	// the process exits, and it runs concurrently with the readers below, so a fast CLI call
	// could lose its whole reply (seen on Linux as "CLI did not print a JSON object").
	stdoutPipe, stdoutW, err := os.Pipe()
	if err != nil {
		return nil, &CliError{Code: "cli_unavailable", Msg: err.Error()}
	}
	stderrPipe, stderrW, err := os.Pipe()
	if err != nil {
		stdoutPipe.Close()
		stdoutW.Close()
		return nil, &CliError{Code: "cli_unavailable", Msg: err.Error()}
	}
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW

	waitCh := make(chan error, 1)
	if opts.KillOnParentDeath {
		// On Linux, PR_SET_PDEATHSIG fires when the parent OS thread exits, so pin one
		// goroutine to its OS thread for the full Start()..Wait() lifetime of the child.
		startCh := make(chan error, 1)
		go func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			serr := cmd.Start()
			startCh <- serr
			if serr == nil {
				waitCh <- cmd.Wait()
			}
		}()
		err = <-startCh
	} else {
		err = cmd.Start()
		if err == nil {
			go func() {
				waitCh <- cmd.Wait()
			}()
		}
	}
	// The child holds the only write ends now, so the readers see EOF when it exits.
	stdoutW.Close()
	stderrW.Close()
	if err != nil {
		stdoutPipe.Close()
		stderrPipe.Close()
		return nil, &CliError{Code: "cli_unavailable", Msg: err.Error()}
	}

	outBuf := newBoundedReader(stdoutPipe, MaxCLIStdout, false, nil)
	var errLineHandler func(string) bool
	if opts.OnProgress != nil {
		onProg := opts.OnProgress
		errLineHandler = func(line string) bool {
			const prefix = "@OKD_PROGRESS "
			if !strings.HasPrefix(line, prefix) {
				return false
			}
			var p JobProgress
			if err := json.Unmarshal([]byte(line[len(prefix):]), &p); err == nil {
				p.UpdatedAt = float64(time.Now().UnixNano()) / 1e9
				onProg(p)
			}
			return true
		}
	}
	errBuf := newBoundedReader(stderrPipe, MaxCLIStderr, true, errLineHandler)

	var deadlineCh <-chan time.Time
	if timeout > 0 {
		deadline := time.NewTimer(timeout)
		defer deadline.Stop()
		deadlineCh = deadline.C
	}
	var ctxDone <-chan struct{}
	if opts.Ctx != nil {
		ctxDone = opts.Ctx.Done()
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	var waitErr error
	var runErr *CliError
	var gracefulStop bool

loop:
	for {
		select {
		case waitErr = <-waitCh:
			break loop
		case <-ctxDone:
			runErr = &CliError{Code: "cancelled", Msg: fmt.Sprintf("okdiskctl %s cancelled", command)}
			gracefulStop = true
			break loop
		case <-deadlineCh:
			runErr = &CliError{Code: "timeout", Msg: fmt.Sprintf("okdiskctl %s timed out", command)}
			break loop
		case <-ticker.C:
			if outBuf.Overflow() {
				runErr = &CliError{Code: "cli_output_too_large", Msg: "CLI output exceeded the limit"}
				break loop
			}
			if limit > 0 && dirSize(opts.WatchDir) > limit {
				runErr = &CliError{Code: "staging_limit", Msg: "output exceeds the staging limit"}
				break loop
			}
		}
	}

	pgid := 0
	if cmd.Process != nil {
		pgid = cmd.Process.Pid
	}
	signalGroup := func(sig syscall.Signal) {
		if pgid > 0 {
			if opts.KillOnParentDeath {
				_ = syscall.Kill(-pgid, sig)
			} else {
				_ = syscall.Kill(pgid, sig)
			}
		} else if cmd.Process != nil {
			_ = cmd.Process.Signal(sig)
		}
	}

	if runErr != nil {
		if cmd.Process != nil {
			if gracefulStop {
				// Keep draining stdout/stderr during the 2s SIGTERM grace window: if the
				// CLI already committed and exits 0 with valid JSON, that wins over cancel.
				signalGroup(syscall.SIGTERM)
				select {
				case waitErr = <-waitCh:
					signalGroup(syscall.SIGKILL)
					if waitErr == nil {
						outBuf.Wait()
						errBuf.Wait()
						if !outBuf.Overflow() {
							if payload := parseCLIOutput(outBuf.Bytes()); payload != nil {
								if code, _ := payload["error"].(string); code == "" {
									return payload, nil
								}
							}
						}
						return nil, runErr
					}
					goto drained
				case <-time.After(2 * time.Second):
				}
			}
			signalGroup(syscall.SIGKILL)
		}
		select {
		case <-waitCh:
		case <-time.After(10 * time.Second):
		}
		signalGroup(syscall.SIGKILL)
	drained:
		// The reply is discarded on this path: unblock the readers even if the process (or
		// something it started) still holds a write end.
		stdoutPipe.Close()
		stderrPipe.Close()
		outBuf.Wait()
		errBuf.Wait()
		return nil, runErr
	}

	outBuf.Wait()
	errBuf.Wait()

	if outBuf.Overflow() {
		return nil, &CliError{Code: "cli_output_too_large", Msg: "CLI output exceeded the limit"}
	}

	exitCode := 0
	var sig syscall.Signal
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok {
				if ws.Signaled() {
					sig = ws.Signal()
					exitCode = -int(sig)
				} else {
					exitCode = ws.ExitStatus()
				}
			} else {
				exitCode = 1
			}
		} else {
			exitCode = 1
		}
	}

	if limit > 0 {
		sz := dirSize(opts.WatchDir)
		if sz > limit || sig == syscall.SIGXFSZ || (exitCode != 0 && sz >= limit) {
			return nil, &CliError{Code: "staging_limit", Msg: "output exceeds the staging limit"}
		}
	}

	payload := parseCLIOutput(outBuf.Bytes())
	if exitCode != 0 {
		if payload != nil {
			if code, ok := payload["error"].(string); ok && code != "" {
				return nil, &CliError{Code: code, Payload: payload}
			}
		}
		detail := strings.TrimSpace(string(errBuf.Bytes()))
		if len(detail) > 500 {
			detail = detail[len(detail)-500:]
		}
		return nil, &CliError{
			Code: "cli_failed",
			Payload: map[string]any{
				"error":     "cli_failed",
				"exit_code": exitCode,
				"message":   detail,
			},
			Msg: detail,
		}
	}

	if payload == nil {
		return nil, &CliError{
			Code:    "cli_bad_output",
			Payload: map[string]any{"error": "cli_bad_output", "message": "CLI did not print a JSON object"},
			Msg:     "CLI did not print a JSON object",
		}
	}
	if code, ok := payload["error"].(string); ok && code != "" {
		return nil, &CliError{Code: code, Payload: payload}
	}
	return payload, nil
}

type boundedReader struct {
	data     []byte
	overflow atomic.Bool
	done     chan struct{}
}

func newBoundedReader(r io.ReadCloser, limit int, keepTail bool, onLine func(string) bool) *boundedReader {
	br := &boundedReader{done: make(chan struct{})}
	appendBytes := func(chunk []byte) {
		if len(chunk) == 0 {
			return
		}
		if !br.overflow.Load() || keepTail {
			br.data = append(br.data, chunk...)
			if len(br.data) > limit {
				if keepTail {
					br.data = append([]byte(nil), br.data[len(br.data)-limit:]...)
				} else {
					br.overflow.Store(true)
					br.data = br.data[:limit]
				}
			}
		}
	}
	go func() {
		defer close(br.done)
		defer r.Close()
		buf := make([]byte, 64*1024)
		var pending []byte
		for {
			n, err := r.Read(buf)
			if n > 0 {
				if onLine == nil {
					appendBytes(buf[:n])
				} else {
					pending = append(pending, buf[:n]...)
					for {
						idx := bytes.IndexByte(pending, '\n')
						if idx < 0 {
							break
						}
						line := string(bytes.TrimRight(pending[:idx], "\r"))
						if !onLine(line) {
							appendBytes(pending[:idx+1])
						}
						pending = pending[idx+1:]
					}
					if len(pending) > limit {
						appendBytes(pending)
						pending = nil
					}
				}
			}
			if err != nil {
				if len(pending) > 0 {
					line := string(bytes.TrimRight(pending, "\r"))
					if onLine == nil || !onLine(line) {
						appendBytes(pending)
					}
				}
				return
			}
		}
	}()
	return br
}

func (b *boundedReader) Overflow() bool { return b.overflow.Load() }
func (b *boundedReader) Wait()          { <-b.done }
func (b *boundedReader) Bytes() []byte  { return b.data }

func dirSize(dir string) int64 {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	var total int64
	for _, e := range entries {
		if e.Type().IsRegular() {
			if info, err := e.Info(); err == nil {
				total += info.Size()
			}
		}
	}
	return total
}

func parseCLIOutput(raw []byte) map[string]any {
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err == nil && obj != nil {
		return obj
	}
	lines := strings.Split(text, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if strings.HasPrefix(line, "{") {
			dec = json.NewDecoder(strings.NewReader(line))
			dec.UseNumber()
			obj = nil
			if err := dec.Decode(&obj); err == nil && obj != nil {
				return obj
			}
		}
	}
	return nil
}

// CLIHTTPError converts a CliError to an HttpError matching the API error contract.
func CLIHTTPError(err error) *HTTPError {
	var ce *CliError
	if !errors.As(err, &ce) {
		return NewHTTPError(500, "internal_error", err.Error(), nil)
	}
	status := ce.HTTPStatus()
	var headers map[string]string
	if status == 503 && !noRetryCodes[ce.Code] {
		headers = map[string]string{"Retry-After": "30"}
	}
	he := NewHTTPError(status, ce.Code, ce.Error(), headers)
	if ce.Payload != nil {
		for _, k := range passthroughErrorFields {
			if v, ok := ce.Payload[k]; ok {
				switch val := v.(type) {
				case string:
					he.Extra[k] = val
				case int, int64, float64, json.Number:
					he.Extra[k] = val
				}
			}
		}
	}
	return he
}

// Suppress unused import warnings when context is used later.
var _ = bytes.Compare
var _ = context.Background
