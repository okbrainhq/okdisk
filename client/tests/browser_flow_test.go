package clienttests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func TestBrowserFlowSharedBrowser(t *testing.T) {
	webkitEnv := os.Getenv("OKDISK_TEST_BROWSER_WEBKIT")
	if webkitEnv == "" {
		t.Skip("set OKDISK_TEST_BROWSER_WEBKIT (or run make -f client/client.mk test-browser-flow)")
	}
	webkitBin, err := filepath.Abs(webkitEnv)
	if err != nil {
		t.Fatalf("abs webkit path: %v", err)
	}
	clientBin := clientBinaryPath()
	coreBin := resolveEnvPath("OKDISK_TEST_CORE", "../../build/okdiskctl")
	daemonBin := resolveEnvPath("OKDISK_TEST_DAEMON", "../../build/okdiskd")
	flowJS := filepath.Join(testDir(), "browser_flow.js")

	root := resolvedTempDir(t)

	launch := func(argv ...string) *managedProc {
		t.Helper()
		mp := startManagedProc(t, root, argv...)
		t.Cleanup(func() {
			mp.mu.Lock()
			if mp.stopped {
				mp.mu.Unlock()
				return
			}
			mp.stopped = true
			mp.mu.Unlock()
			if mp.cmd.Process != nil {
				_ = mp.cmd.Process.Signal(syscall.SIGTERM)
			}
			select {
			case <-mp.done:
			case <-time.After(16 * time.Second):
				if mp.cmd.Process != nil {
					_ = mp.cmd.Process.Kill()
				}
				<-mp.done
			}
		})
		return mp
	}

	req := func(port int, method, route string, body any, headers map[string]string) (int, []byte) {
		t.Helper()
		hdrs := make(map[string]string, len(headers)+1)
		for k, v := range headers {
			hdrs[k] = v
		}
		var payload []byte
		switch v := body.(type) {
		case nil:
		case map[string]any:
			raw, err := json.Marshal(v)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			payload = raw
			hdrs["Content-Type"] = "application/json"
		case []byte:
			payload = v
		case string:
			payload = []byte(v)
		default:
			t.Fatalf("unsupported body type %T", body)
		}
		resp, err := rawHTTPRequest(port, method, route, payload, mapToHeaderPairs(hdrs), 10*time.Second)
		if err != nil {
			t.Fatalf("%s http://127.0.0.1:%d%s failed: %v", method, port, route, err)
		}
		return resp.Status, resp.Body
	}

	waitReady := func(proc *managedProc, port int, route string) []byte {
		t.Helper()
		deadline := time.Now().Add(6 * time.Second)
		for time.Now().Before(deadline) {
			if exited, err := proc.exited(); exited {
				t.Fatalf("server startup failed (%v): err=%v stdout=%q stderr=%q", proc.cmd.Args, err, proc.stdout.String(), proc.stderr.String())
			}
			resp, err := rawHTTPRequest(port, "GET", route, nil, nil, 10*time.Second)
			if err == nil && resp.Status == 200 {
				return resp.Body
			}
			time.Sleep(30 * time.Millisecond)
		}
		t.Fatalf("server did not become ready: %v", proc.cmd.Args)
		return nil
	}

	adminPort := reservePort(t)
	daemon := launch(daemonBin, "--cli", coreBin, "--state", filepath.Join(root, "core-state"),
		"--admin-port", strconv.Itoa(adminPort), "--disk-reserve", "0")
	waitReady(daemon, adminPort, "/")

	adminHeaders := map[string]string{"X-OKDisk-Admin": "1"}
	for i := 0; i < 2; i++ {
		store := filepath.Join(root, fmt.Sprintf("store%d", i))
		if err := os.Mkdir(store, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", store, err)
		}
		status, raw := req(adminPort, "POST", "/api/stores", map[string]any{"path": store}, adminHeaders)
		if status != 200 {
			t.Fatalf("POST /api/stores status = %d, want 200 (%q)", status, raw)
		}
	}

	upstream := reservePort(t)
	for upstream == adminPort {
		upstream = reservePort(t)
	}
	status, raw := req(adminPort, "PUT", "/api/listener", map[string]any{
		"enabled":          true,
		"host":             "127.0.0.1",
		"port":             upstream,
		"max_upload_bytes": 16 << 20,
	}, adminHeaders)
	if status != 200 {
		t.Fatalf("PUT /api/listener status = %d, want 200 (%q)", status, raw)
	}

	seed := func(method, route string, body any, headers map[string]string) map[string]any {
		t.Helper()
		st, data := req(upstream, method, route, body, headers)
		if st != 201 {
			t.Fatalf("seed %s %s status = %d, want 201 (%q)", method, route, st, data)
		}
		var out map[string]any
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("decode seed %s %s: %v (%q)", method, route, err, data)
		}
		return out
	}

	samples := seed("POST", "/v1/dirs", map[string]any{"name": "Samples", "replicas": 2}, nil)["id"].(string)
	seed("POST", "/v1/dirs", map[string]any{"name": "Spare", "replicas": 2}, nil)
	seed("POST", fmt.Sprintf("/v1/dirs/%s/folders", samples), map[string]any{"path": "First folder"}, nil)
	seed("PUT", fmt.Sprintf("/v1/dirs/%s/files/First%%20folder/seed.bin", samples), []byte("seed"), map[string]string{"Content-Type": "application/octet-stream"})
	seed("PUT", fmt.Sprintf("/v1/dirs/%s/files/z.txt", samples), []byte("z"), map[string]string{"Content-Type": "application/octet-stream"})

	clientPort := reservePort(t)
	for clientPort == adminPort || clientPort == upstream {
		clientPort = reservePort(t)
	}
	localClient := filepath.Join(root, "okdisk-client")
	copyBinary(t, clientBin, localClient)
	clientProc := launch(localClient, "--port", strconv.Itoa(clientPort), "--state", filepath.Join(root, "client-state"))
	cfgRaw := waitReady(clientProc, clientPort, "/ui/config")
	var cfg map[string]any
	if err := json.Unmarshal(cfgRaw, &cfg); err != nil {
		t.Fatalf("decode /ui/config: %v (%q)", err, cfgRaw)
	}
	token := cfg["token"].(string)

	form := url.Values{}
	form.Set("host", "127.0.0.1")
	form.Set("port", strconv.Itoa(upstream))
	status, data := req(clientPort, "POST", "/ui/config", form.Encode(), map[string]string{
		"X-OKDisk-UI-Token": token,
		"Origin":            fmt.Sprintf("http://127.0.0.1:%d", clientPort),
		"Content-Type":      "application/x-www-form-urlencoded",
	})
	if status != 200 {
		t.Fatalf("POST /ui/config status = %d, want 200 (%q)", status, data)
	}

	reports := make(map[string]any, 2)
	for _, tc := range []struct {
		mode string
		url  string
	}{
		{"admin", fmt.Sprintf("http://127.0.0.1:%d/#files", adminPort)},
		{"client", fmt.Sprintf("http://127.0.0.1:%d/", clientPort)},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
		cmd := exec.CommandContext(ctx, webkitBin, tc.url, tc.mode, flowJS)
		cmd.Dir = root
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		cancel()
		if runErr != nil {
			t.Fatalf("%s webkit flow failed: %v\nstderr: %s\nstdout: %s", tc.mode, runErr, stderr.String(), stdout.String())
		}
		var parsed any
		if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
			t.Fatalf("%s invalid JSON report: %v\nstdout: %s", tc.mode, err, stdout.String())
		}
		reports[tc.mode] = parsed
	}
	if !reflect.DeepEqual(reports["admin"], reports["client"]) {
		t.Fatalf("admin and client browser reports differ:\nadmin:  %#v\nclient: %#v", reports["admin"], reports["client"])
	}
}
