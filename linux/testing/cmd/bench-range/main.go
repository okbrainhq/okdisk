package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const mib = 1 << 20

func repoRoot() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "."
	}
	// file is <repo>/linux/testing/cmd/bench-range/main.go
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", "..", ".."))
}

func defaultCLI() string {
	if p := os.Getenv("OKDISK_CLI"); p != "" {
		return p
	}
	return filepath.Join(repoRoot(), "build", "okdiskctl")
}

func defaultDaemon() string {
	if p := os.Getenv("OKDISK_DAEMON"); p != "" {
		return p
	}
	return filepath.Join(repoRoot(), "build", "okdisk-native")
}

func requireExecutable(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(abs)
	if err != nil || st.IsDir() || st.Mode()&0o111 == 0 {
		return "", fmt.Errorf("missing executable: %s", abs)
	}
	return abs, nil
}

// observeCLIMode runs when bench-range is invoked by its own thin /bin/sh wrapper
// passed to okdiskd --cli, capturing staged_bytes and CLI JSON report for get / get-range.
func observeCLIMode(args []string) int {
	if len(args) < 3 || args[2] != "--" {
		fmt.Fprintf(os.Stderr, "usage: --observe-cli <real-cli> <log-path> -- <args...>\n")
		return 2
	}
	realCLI := args[0]
	logPath := args[1]
	cliArgs := args[3:]

	cmd := exec.Command(realCLI, cliArgs...)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = os.Stderr
	err := cmd.Run()

	rc := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			rc = ee.ExitCode()
		} else {
			fmt.Fprintf(os.Stderr, "observe-cli exec failed: %v\n", err)
			rc = 1
		}
	}

	if rc == 0 && len(cliArgs) >= 6 && (cliArgs[2] == "get" || cliArgs[2] == "get-range") {
		var report map[string]any
		if json.Unmarshal(stdout.Bytes(), &report) == nil {
			if st, serr := os.Stat(cliArgs[5]); serr == nil && st.Mode().IsRegular() {
				report["staged_bytes"] = st.Size()
			}
			if encoded, merr := json.Marshal(report); merr == nil {
				_ = os.WriteFile(logPath, encoded, 0o600)
			}
		}
	}

	_, _ = os.Stdout.Write(stdout.Bytes())
	return rc
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func runCore(binary, state string, args ...string) (map[string]any, error) {
	argv := append([]string{"--state", state}, args...)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, argv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s %v: %w stderr=%q", binary, args, err, stderr.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		return nil, fmt.Errorf("invalid JSON from %s %v: %w", binary, args, err)
	}
	return doc, nil
}

func writeRandomWAV(path string, framesMiB int) error {
	dataSize := int64(framesMiB) * mib
	totalSize := dataSize + 44
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()

	var hdr [44]byte
	copy(hdr[0:4], "RIFF")
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(totalSize-8))
	copy(hdr[8:12], "WAVE")
	copy(hdr[12:16], "fmt ")
	binary.LittleEndian.PutUint32(hdr[16:20], 16)
	binary.LittleEndian.PutUint16(hdr[20:22], 1)
	binary.LittleEndian.PutUint16(hdr[22:24], 2)
	binary.LittleEndian.PutUint32(hdr[24:28], 48000)
	binary.LittleEndian.PutUint32(hdr[28:32], 48000*4)
	binary.LittleEndian.PutUint16(hdr[32:34], 4)
	binary.LittleEndian.PutUint16(hdr[34:36], 16)
	copy(hdr[36:40], "data")
	binary.LittleEndian.PutUint32(hdr[40:44], uint32(dataSize))
	if _, err := f.Write(hdr[:]); err != nil {
		return err
	}

	buf := make([]byte, mib)
	for i := 0; i < framesMiB; i++ {
		if _, err := rand.Read(buf); err != nil {
			return err
		}
		if _, err := f.Write(buf); err != nil {
			return err
		}
	}
	return f.Close()
}

func freePort() (int, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port, nil
}

type daemonHandle struct {
	port    int
	logPath string
	cmd     *exec.Cmd
	done    chan error
}

func startDaemon(daemonBin, cliBin, workRoot, state string) (*daemonHandle, error) {
	selfExe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	logPath := filepath.Join(workRoot, "io.json")
	wrapper := filepath.Join(workRoot, "cli")
	script := fmt.Sprintf("#!/bin/sh\nexec %s --observe-cli %s %s -- \"$@\"\n",
		shellQuote(selfExe), shellQuote(cliBin), shellQuote(logPath))
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		return nil, err
	}

	port, err := freePort()
	if err != nil {
		return nil, err
	}
	serviceDir := filepath.Join(workRoot, "service")
	cmd := exec.Command(daemonBin,
		"--cli", wrapper,
		"--state", state,
		"--service-dir", serviceDir,
		"--admin-port", strconv.Itoa(port),
		"--disk-reserve", "0",
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			return nil, fmt.Errorf("benchmark daemon exited early (%v): %s", err, stderr.String())
		default:
		}
		c, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", port), 250*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return &daemonHandle{
				port:    port,
				logPath: logPath,
				cmd:     cmd,
				done:    done,
			}, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	<-done
	return nil, fmt.Errorf("benchmark daemon did not start: %s", stderr.String())
}

func (d *daemonHandle) stop() {
	if d == nil || d.cmd == nil || d.cmd.Process == nil {
		return
	}
	_ = d.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-d.done:
	case <-time.After(10 * time.Second):
		_ = d.cmd.Process.Kill()
		<-d.done
	}
}

type byteSpan struct {
	start int64
	end   int64
}

func doRequest(port int, reqPath string, span *byteSpan, mediaPath, digest string, size int64) (firstSec, totalSec float64, sent int64, mode string, err error) {
	var start, end int64
	var expected string
	if span != nil {
		start, end = span.start, span.end
		f, err := os.Open(mediaPath)
		if err != nil {
			return 0, 0, 0, "", err
		}
		buf := make([]byte, end-start+1)
		_, rerr := f.ReadAt(buf, start)
		_ = f.Close()
		if rerr != nil {
			return 0, 0, 0, "", rerr
		}
		sum := sha256.Sum256(buf)
		expected = hex.EncodeToString(sum[:])
	} else {
		start, end = 0, size-1
		expected = digest
	}

	url := fmt.Sprintf("http://127.0.0.1:%d%s", port, reqPath)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return 0, 0, 0, "", err
	}
	req.Header.Set("X-OKDisk-Admin", "1")
	if span != nil {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	}

	client := &http.Client{
		Timeout:   25 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	started := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return 0, 0, 0, "", err
	}
	defer resp.Body.Close()
	firstSec = time.Since(started).Seconds()

	wantStatus := 200
	if span != nil {
		wantStatus = 206
	}
	if resp.StatusCode != wantStatus {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return 0, 0, 0, "", fmt.Errorf("expected HTTP %d, got %d: %q", wantStatus, resp.StatusCode, body)
	}
	if got := resp.Header.Get("ETag"); got != `"`+digest+`"` {
		return 0, 0, 0, "", fmt.Errorf("wrong ETag: %q", got)
	}
	if span != nil {
		wantCR := fmt.Sprintf("bytes %d-%d/%d", start, end, size)
		if got := resp.Header.Get("Content-Range"); got != wantCR {
			return 0, 0, 0, "", fmt.Errorf("wrong Content-Range: got %q want %q", got, wantCR)
		}
	}

	h := sha256.New()
	buf := make([]byte, mib)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
			sent += int64(n)
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return 0, 0, 0, "", rerr
		}
	}
	totalSec = time.Since(started).Seconds()

	if sent != end-start+1 {
		return 0, 0, 0, "", fmt.Errorf("byte count mismatch: sent=%d want=%d", sent, end-start+1)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != expected {
		return 0, 0, 0, "", fmt.Errorf("SHA-256 mismatch: got %s want %s", got, expected)
	}
	return firstSec, totalSec, sent, resp.Header.Get("X-OKDisk-Range-Verification"), nil
}

func jsonInt64(m map[string]any, key string, fallback int64) int64 {
	v, ok := m[key]
	if !ok {
		return fallback
	}
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	}
	return fallback
}

func median(vals []float64) float64 {
	cp := slices.Clone(vals)
	sort.Float64s(cp)
	n := len(cp)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return cp[n/2]
	}
	return (cp[n/2-1] + cp[n/2]) / 2
}

func run() error {
	cliFlag := flag.String("cli", defaultCLI(), "path to okdiskctl")
	daemonFlag := flag.String("daemon", defaultDaemon(), "path to okdisk-native")
	baselineCLIFlag := flag.String("baseline-cli", "", "optional baseline okdiskctl path")
	baselineDaemonFlag := flag.String("baseline-daemon", "", "optional baseline okdisk-native path")
	trialsFlag := flag.Int("trials", 3, "cold trials per span")
	flag.Parse()

	if *trialsFlag < 1 {
		return fmt.Errorf("--trials must be positive")
	}
	cliBin, err := requireExecutable(*cliFlag)
	if err != nil {
		return err
	}
	daemonBin, err := requireExecutable(*daemonFlag)
	if err != nil {
		return err
	}

	type targetPair struct {
		label  string
		cli    string
		daemon string
	}
	var pairs []targetPair
	if *baselineCLIFlag != "" || *baselineDaemonFlag != "" {
		bCLI := *baselineCLIFlag
		if bCLI == "" {
			bCLI = cliBin
		}
		bDaemon := *baselineDaemonFlag
		if bDaemon == "" {
			bDaemon = daemonBin
		}
		bCLI, err = requireExecutable(bCLI)
		if err != nil {
			return err
		}
		bDaemon, err = requireExecutable(bDaemon)
		if err != nil {
			return err
		}
		pairs = append(pairs, targetPair{"baseline", bCLI, bDaemon})
	}
	pairs = append(pairs, targetPair{"new", cliBin, daemonBin})

	tmpDir, err := os.MkdirTemp("", "okd-range-bench-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	root, err := filepath.EvalSymlinks(tmpDir)
	if err != nil {
		root = tmpDir
	}

	state := filepath.Join(root, "state")
	store := filepath.Join(root, "store")
	media := filepath.Join(root, "media.wav")
	if err := os.Mkdir(store, 0o700); err != nil {
		return err
	}
	if err := writeRandomWAV(media, 96); err != nil {
		return err
	}
	if _, err := runCore(cliBin, state, "register", store); err != nil {
		return err
	}
	dirDoc, err := runCore(cliBin, state, "mkdir", "bench", "1")
	if err != nil {
		return err
	}
	dirID, _ := dirDoc["id"].(string)
	pub, err := runCore(cliBin, state, "put", dirID, filepath.Base(media), media)
	if err != nil {
		return err
	}
	size := jsonInt64(pub, "size", 0)
	digest, _ := pub["sha256"].(string)
	if size <= 0 || len(digest) < 4 {
		return fmt.Errorf("unexpected put result: %v", pub)
	}

	obj := filepath.Join(store, "objects", digest[:2], digest)
	trees, err := filepath.Glob(filepath.Join(state, "range-v1", "*", digest[:2], digest+".tree"))
	if err != nil || len(trees) != 1 {
		return fmt.Errorf("missing range index tree: %v", trees)
	}
	tree := trees[0]
	rootIdx := strings.TrimSuffix(tree, ".tree") + ".root"

	objStat, err := os.Stat(obj)
	if err != nil {
		return err
	}
	allocated := int64(0)
	if st, ok := objStat.Sys().(*syscall.Stat_t); ok {
		allocated = st.Blocks * 512
	}

	fmt.Printf("file=%d bytes, allocated=%d bytes, trials=%d\n", size, allocated, *trialsFlag)
	fmt.Printf("OS file-cache eviction: %s + mincore (object and index only; metadata may be warm)\n", evictionMethod)
	fmt.Println("version request   headers_ms   complete_ms   object_read   index_read   staged   stage_verify   sent  mode")

	reqPath := fmt.Sprintf("/admin/files/v1/dirs/%s/files/%s", dirID, filepath.Base(media))
	spans := []struct {
		name string
		span *byteSpan
	}{
		{"header", &byteSpan{0, 4095}},
		{"tail", &byteSpan{size - 4096, size - 1}},
		{"full", nil},
	}

	coldPaths := []string{obj, tree, rootIdx}

	for _, pair := range pairs {
		for _, sp := range spans {
			work := filepath.Join(root, fmt.Sprintf("%s-%s", pair.label, sp.name))
			if err := os.Mkdir(work, 0o700); err != nil {
				return err
			}
			d, err := startDaemon(pair.daemon, pair.cli, work, state)
			if err != nil {
				return err
			}

			firsts := make([]float64, 0, *trialsFlag)
			totals := make([]float64, 0, *trialsFlag)
			var lastRead, lastIndex, lastStage, lastSent int64
			var lastMode string

			for trial := 0; trial < *trialsFlag; trial++ {
				if err := makeCold(coldPaths); err != nil {
					d.stop()
					return err
				}
				_ = os.Remove(d.logPath)

				firstSec, totalSec, sent, mode, err := doRequest(d.port, reqPath, sp.span, media, digest, size)
				if err != nil {
					d.stop()
					return fmt.Errorf("%s/%s trial %d: %w", pair.label, sp.name, trial, err)
				}
				rawLog, err := os.ReadFile(d.logPath)
				if err != nil {
					d.stop()
					return fmt.Errorf("%s/%s missing io.json: %w", pair.label, sp.name, err)
				}
				var result map[string]any
				if err := json.Unmarshal(rawLog, &result); err != nil {
					d.stop()
					return fmt.Errorf("%s/%s invalid io.json: %w", pair.label, sp.name, err)
				}

				stage := jsonInt64(result, "staged_bytes", -1)
				readBytes := jsonInt64(result, "object_bytes_read", size)
				indexBytes := jsonInt64(result, "range_index_bytes_read", 0)

				wantStage := size
				if pair.label == "new" && sp.span != nil {
					wantStage = sent
				}
				if stage != wantStage {
					d.stop()
					return fmt.Errorf("%s/%s staged_bytes=%d want=%d", pair.label, sp.name, stage, wantStage)
				}
				if pair.label == "new" {
					wantRead := size
					if sp.span != nil {
						blkEnd := min(size, (sp.span.end/65536+1)*65536)
						blkStart := (sp.span.start / 65536) * 65536
						wantRead = blkEnd - blkStart
					}
					if readBytes != wantRead {
						d.stop()
						return fmt.Errorf("%s/%s object_bytes_read=%d want=%d", pair.label, sp.name, readBytes, wantRead)
					}
					wantMode := ""
					if sp.span != nil {
						wantMode = "blocks-v1"
					}
					if mode != wantMode {
						d.stop()
						return fmt.Errorf("%s/%s mode=%q want=%q", pair.label, sp.name, mode, wantMode)
					}
				}

				firsts = append(firsts, firstSec*1000)
				totals = append(totals, totalSec*1000)
				lastRead, lastIndex, lastStage, lastSent, lastMode = readBytes, indexBytes, stage, sent, mode
			}
			d.stop()

			modeOut := lastMode
			if modeOut == "" {
				modeOut = "-"
			}
			fmt.Printf("%-8s %-7s %10.2f %13.2f %13d %12d %9d %14d %9d  %s\n",
				pair.label, sp.name, median(firsts), median(totals),
				lastRead, lastIndex, lastStage, lastStage, lastSent, modeOut)
		}
	}
	return nil
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--observe-cli" {
		os.Exit(observeCLIMode(os.Args[2:]))
	}
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
