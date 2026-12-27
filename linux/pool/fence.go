package pool

import (
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	// ErrInDoubt is matched by ReplacedError when an atomic write succeeded at rename(2)
	// but the following directory fsync failed. The new file is already on disk, so memory
	// adopts it and writes are fenced until the daemon restarts.
	ErrInDoubt = errors.New("file replaced on disk, durability in doubt")

	// ErrFenced means a previous registry or journal write replaced the file on disk without
	// a durable directory fsync; all further shared-directory writes are refused until restart.
	ErrFenced = errors.New("shared-directory writes refused after an in-doubt save")
)

// ReplacedError records that path was already replaced by rename(2), but syncing its parent
// directory failed. Callers must NOT roll back state that the replaced file now describes.
type ReplacedError struct {
	Path string
	Err  error
}

func (e *ReplacedError) Error() string {
	return fmt.Sprintf("%s replaced, but its directory could not be synced: %v", e.Path, e.Err)
}

func (e *ReplacedError) Unwrap() error        { return e.Err }
func (e *ReplacedError) Is(target error) bool { return target == ErrInDoubt }

// IsReplaced reports whether err indicates an atomic write whose rename(2) already succeeded
// while the post-rename directory fsync failed.
func IsReplaced(err error) bool { return errors.Is(err, ErrInDoubt) }

// Fence coordinates the write fence shared between Store (pools.json) and Journal
// (pool-ops.json). Once tripped by an in-doubt write, every shared-directory write is refused
// until the daemon restarts, while reads continue from the adopted in-memory state.
type Fence struct {
	mu  sync.RWMutex
	err string
}

// Trip activates the write fence if not already active. what is "registry" or "journal".
func (f *Fence) Trip(what string) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != "" {
		return
	}
	f.err = fmt.Sprintf("the %s of shared directories was replaced but could not be made durable; "+
		"changes to shared directories are refused until the daemon is restarted", what)
}

// Tripped reports whether writes are fenced and the operator message explaining why.
func (f *Fence) Tripped() (string, bool) {
	if f == nil {
		return "", false
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.err, f.err != ""
}

// Reset clears the fence (used on fresh startup/reload in tests).
func (f *Fence) Reset() {
	if f == nil {
		return
	}
	f.mu.Lock()
	f.err = ""
	f.mu.Unlock()
}

// ---------------- fault / hold hooks for crash & safety testing ----------------
//
// OKDISK_POOL_TEST_FAULT=POINT:N         fails the Nth (1-based) hit of POINT
// OKDISK_POOL_TEST_HOLD=POINT:N:MARKER   writes MARKER on Nth hit and waits until MARKER is removed
//
// Counters are keyed by the raw env value so changing the env var in tests starts fresh.

var (
	testHookMu   sync.Mutex
	faultSpec    string
	faultCounts  = map[string]int{}
	holdSpec     string
	holdCounts   = map[string]int{}
)

// ResetTestHooks clears the hit counters of OKDISK_POOL_TEST_FAULT and OKDISK_POOL_TEST_HOLD.
func ResetTestHooks() {
	testHookMu.Lock()
	faultSpec = ""
	faultCounts = map[string]int{}
	holdSpec = ""
	holdCounts = map[string]int{}
	testHookMu.Unlock()
}

func parseFaultSpec(spec string) (point string, n int, ok bool) {
	if spec == "" {
		return "", 0, false
	}
	p, numStr, found := strings.Cut(spec, ":")
	if !found || p == "" {
		return "", 0, false
	}
	v, err := strconv.Atoi(numStr)
	if err != nil || v < 1 {
		return "", 0, false
	}
	return p, v, true
}

func parseHoldSpec(spec string) (point string, n int, marker string, ok bool) {
	if spec == "" {
		return "", 0, "", false
	}
	parts := strings.SplitN(spec, ":", 3)
	if len(parts) != 3 || parts[0] == "" || parts[2] == "" {
		return "", 0, "", false
	}
	v, err := strconv.Atoi(parts[1])
	if err != nil || v < 1 {
		return "", 0, "", false
	}
	return parts[0], v, parts[2], true
}

// TestFault reports whether OKDISK_POOL_TEST_FAULT requests an injected failure at point now.
func TestFault(point string) bool {
	spec := os.Getenv("OKDISK_POOL_TEST_FAULT")
	if spec == "" {
		return false
	}
	want, n, ok := parseFaultSpec(spec)
	if !ok || want != point {
		return false
	}
	testHookMu.Lock()
	if faultSpec != spec {
		faultSpec = spec
		faultCounts = map[string]int{}
	}
	faultCounts[point]++
	seen := faultCounts[point]
	testHookMu.Unlock()
	if seen != n {
		return false
	}
	log.Printf("WARNING okdisk.pools: OKDISK_POOL_TEST_FAULT: %s fails here (testing only)", point)
	return true
}

// TestHold blocks at point when OKDISK_POOL_TEST_HOLD matches, creating the marker file and
// waiting until the test removes it (at most 120 seconds).
func TestHold(point, opID string, step int) {
	spec := os.Getenv("OKDISK_POOL_TEST_HOLD")
	if spec == "" {
		return
	}
	want, n, marker, ok := parseHoldSpec(spec)
	if !ok || want != point {
		return
	}
	testHookMu.Lock()
	if holdSpec != spec {
		holdSpec = spec
		holdCounts = map[string]int{}
	}
	holdCounts[point]++
	seen := holdCounts[point]
	testHookMu.Unlock()
	if seen != n {
		return
	}
	if opID == "" {
		opID = "-"
	}
	line := fmt.Sprintf("%s %s step %d\n", point, opID, step)
	if fd, err := syscall.Open(marker, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_TRUNC|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0o600); err == nil {
		_, _ = syscall.Write(fd, []byte(line))
		_ = syscall.Close(fd)
	}
	log.Printf("WARNING okdisk.pools: OKDISK_POOL_TEST_HOLD: holding at %s until %s is removed", point, marker)
	deadline := time.Now().Add(120 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Lstat(marker); err != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	log.Printf("WARNING okdisk.pools: OKDISK_POOL_TEST_HOLD: going on after %s", point)
}
