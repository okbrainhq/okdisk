package dav

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func testCLI(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("OKDISK_TEST_CLI"); p != "" {
		return p
	}
	p, err := filepath.Abs("../../build/okdiskctl")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func testDAVBin(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("OKDISK_TEST_DAV"); p != "" {
		return p
	}
	p, err := filepath.Abs("../../build/okdisk-dav")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

type testEnv struct {
	root   string
	state  string
	stores []string
	cli    string
	dirID  string
}

func newTestEnv(t *testing.T, replicas int) *testEnv {
	t.Helper()
	root := t.TempDir()
	state := filepath.Join(root, "state")
	cli := testCLI(t)
	e := &testEnv{root: root, state: state, cli: cli}
	for i := 0; i < replicas; i++ {
		s := filepath.Join(root, fmt.Sprintf("store-%d", i))
		if err := os.Mkdir(s, 0o700); err != nil {
			t.Fatal(err)
		}
		e.stores = append(e.stores, s)
		e.run(t, "register", s)
	}
	out := e.run(t, "mkdir", "docs", fmt.Sprintf("%d", replicas))
	// Extract dir id from JSON output
	idx := strings.Index(out, `"id":"`)
	if idx < 0 {
		t.Fatalf("unexpected mkdir output: %s", out)
	}
	e.dirID = out[idx+6 : idx+6+32]
	return e
}

func (e *testEnv) run(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command(e.cli, append([]string{"--state", e.state}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("okdiskctl %v failed: %v\n%s", args, err, string(out))
	}
	return string(out)
}

func TestHighConcurrencyReadsAndKeepAlive(t *testing.T) {
	env := newTestEnv(t, 2)
	payload := make([]byte, 256*1024)
	_, _ = rand.Read(payload)
	srcFile := filepath.Join(env.root, "big.bin")
	if err := os.WriteFile(srcFile, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	env.run(t, "put", env.dirID, "big.bin", srcFile)

	srv, err := newServer(env.state, true, 64<<20, false)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.cleanup()

	ts := httptest.NewServer(srv)
	defer ts.Close()

	// 32 concurrent workers each doing PROPFIND + HEAD + ranged GET + full GET on persistent connections.
	// The old C server failed at 3 concurrent lookups (LANES=2) and 9 connections (WORKERS=8).
	const workers = 32
	client := &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:        workers,
			MaxIdleConnsPerHost: workers,
			MaxConnsPerHost:     workers,
		},
		Timeout: 30 * time.Second,
	}
	defer client.CloseIdleConnections()

	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for round := 0; round < 4; round++ {
				// PROPFIND Depth 1
				req, _ := http.NewRequest("PROPFIND", ts.URL+"/docs/", nil)
				req.Header.Set("Depth", "1")
				// Send duplicate headers (valid HTTP; old C server rejected with 400).
				req.Header.Add("Accept", "application/xml")
				req.Header.Add("Accept", "*/*")
				resp, err := client.Do(req)
				if err != nil {
					errCh <- fmt.Errorf("worker %d propfind: %w", id, err)
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != 207 {
					errCh <- fmt.Errorf("worker %d propfind status=%d", id, resp.StatusCode)
					return
				}

				// Range GET crossing 64 KiB boundary
				req, _ = http.NewRequest("GET", ts.URL+"/docs/big.bin", nil)
				req.Header.Set("Range", "bytes=65000-66000")
				resp, err = client.Do(req)
				if err != nil {
					errCh <- fmt.Errorf("worker %d range: %w", id, err)
					return
				}
				got, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != 206 || !bytes.Equal(got, payload[65000:66001]) {
					errCh <- fmt.Errorf("worker %d range mismatch: status=%d len=%d", id, resp.StatusCode, len(got))
					return
				}

				// Full GET
				resp, err = client.Get(ts.URL + "/docs/big.bin")
				if err != nil {
					errCh <- fmt.Errorf("worker %d get: %w", id, err)
					return
				}
				full, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != 200 || !bytes.Equal(full, payload) {
					errCh <- fmt.Errorf("worker %d full get mismatch: status=%d len=%d", id, resp.StatusCode, len(full))
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestReplicaFailoverDuringMerkleStream(t *testing.T) {
	env := newTestEnv(t, 2)
	payload := make([]byte, 512*1024+123) // >8 blocks
	_, _ = rand.Read(payload)
	srcFile := filepath.Join(env.root, "media.bin")
	if err := os.WriteFile(srcFile, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	env.run(t, "put", env.dirID, "media.bin", srcFile)

	// Corrupt a middle block (block 4) in replica 0 ONLY.
	sum := sha256.Sum256(payload)
	shaHex := hex.EncodeToString(sum[:])
	obj0 := filepath.Join(env.stores[0], "objects", shaHex[:2], shaHex)
	if err := os.Chmod(obj0, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(obj0, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("CORRUPTED-BLOCK"), 4*65536+10); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	srv, err := newServer(env.state, true, 64<<20, false)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.cleanup()

	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Streaming GET must seamlessly fail over to replica 1 mid-stream and deliver exact bytes.
	resp, err := http.Get(ts.URL + "/docs/media.bin")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || !bytes.Equal(got, payload) {
		t.Fatalf("failover GET failed: status=%d len=%d want=%d", resp.StatusCode, len(got), len(payload))
	}
}

func TestManagedControlProtocolAndModeGuard(t *testing.T) {
	env := newTestEnv(t, 1)
	davBin := testDAVBin(t)

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcpLn := ln.(*net.TCPListener)
	lnFile, err := tcpLn.File()
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close()
	defer lnFile.Close()

	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	parentCtrl := os.NewFile(uintptr(fds[0]), "parent-ctrl")
	childCtrl := os.NewFile(uintptr(fds[1]), "child-ctrl")
	defer parentCtrl.Close()

	scratch := t.TempDir()
	cmd := exec.Command(davBin,
		"--state", env.state,
		"--ctl", env.cli,
		"--max-bytes", "65536",
		"--listen-fd", "3",
		"--control-fd", "4",
	)
	cmd.ExtraFiles = []*os.File{lnFile, childCtrl}
	cmd.Env = append(os.Environ(), "TMPDIR="+scratch)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = childCtrl.Close()

	defer func() {
		if cmd.Process != nil && cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()

	// Expect READY byte '!'
	var b [1]byte
	if _, err := io.ReadFull(parentCtrl, b[:]); err != nil || b[0] != '!' {
		t.Fatalf("expected READY '!', got %q err=%v stderr=%s", b[:], err, stderr.String())
	}

	port := tcpLn.Addr().(*net.TCPAddr).Port
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)

	// Starts read-only: PUT must fail with 405
	req, _ := http.NewRequest("PUT", baseURL+"/docs/test.txt", strings.NewReader("hi"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 405 {
		t.Fatalf("expected 405 in read-only mode, got %d", resp.StatusCode)
	}

	// Switch to writable ('W' -> '=')
	if _, err := parentCtrl.Write([]byte{'W'}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(parentCtrl, b[:]); err != nil || b[0] != '=' {
		t.Fatalf("expected '=' after W, got %q err=%v", b[:], err)
	}

	req, _ = http.NewRequest("PUT", baseURL+"/docs/test.txt", strings.NewReader("hello go dav"))
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 201 {
		t.Fatalf("expected 201 in writable mode, got %d", resp.StatusCode)
	}

	// Verify quota properties return 404 (returning numeric quota-available-bytes
	// causes macOS webdavfs_agent to stall inside mount() during NetFSMountURLSync).
	qReq, _ := http.NewRequest("PROPFIND", baseURL+"/docs/",
		strings.NewReader(`<D:propfind xmlns:D="DAV:"><D:prop><D:quota-available-bytes/><D:quota-used-bytes/></D:prop></D:propfind>`))
	qReq.Header.Set("Depth", "0")
	resp, err = http.DefaultClient.Do(qReq)
	if err != nil {
		t.Fatal(err)
	}
	qBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 207 || !strings.Contains(string(qBody), "404 Not Found") {
		t.Fatalf("expected 404 propstat for quota properties, got %d: %s", resp.StatusCode, string(qBody))
	}

	// Drain ('D' -> '=')
	if _, err := parentCtrl.Write([]byte{'D'}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(parentCtrl, b[:]); err != nil || b[0] != '=' {
		t.Fatalf("expected '=' after D, got %q err=%v", b[:], err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("expected clean exit after drain, got %v stderr=%s", err, stderr.String())
	}

	// Scratch dir must be removed on clean exit.
	entries, _ := filepath.Glob(filepath.Join(scratch, "okdisk-dav.*"))
	if len(entries) != 0 {
		t.Fatalf("scratch directory leaked: %v", entries)
	}
}
