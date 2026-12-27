package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testCLIPath(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("OKDISK_TEST_CLI"); p != "" {
		return p
	}
	p, err := filepath.Abs("../../build/okdiskctl")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Skipf("okdiskctl not built at %s", p)
	}
	return p
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

type testRig struct {
	t         *testing.T
	root      string
	state     string
	svcDir    string
	storeA    string
	storeB    string
	svc       *Service
	admin     *AdminServer
	adminBase string
	client    *http.Client
}

func newTestRig(t *testing.T) *testRig {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(root, "state")
	svcDir := filepath.Join(root, "service")
	storeA := filepath.Join(root, "store-a")
	storeB := filepath.Join(root, "store-b")
	if err := os.MkdirAll(storeA, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(storeB, 0o700); err != nil {
		t.Fatal(err)
	}
	cli, err := NewCli(testCLIPath(t), state, 60*time.Second, 8)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(ServiceOptions{
		Cli:            cli,
		ServiceDir:     svcDir,
		AdminPort:      0,
		MaxTransfers:   8,
		MaxTempBytes:   64 << 20,
		DiskReserve:    0,
		MaxConnections: 64,
	})
	if err != nil {
		t.Fatal(err)
	}
	admin, err := NewAdminServer(svc, 0)
	if err != nil {
		svc.Close()
		t.Fatal(err)
	}
	admin.Start()
	rig := &testRig{
		t:         t,
		root:      root,
		state:     state,
		svcDir:    svcDir,
		storeA:    storeA,
		storeB:    storeB,
		svc:       svc,
		admin:     admin,
		adminBase: fmt.Sprintf("http://127.0.0.1:%d", admin.Port()),
		client:    &http.Client{Timeout: 15 * time.Second},
	}
	t.Cleanup(func() {
		admin.CloseNow()
		svc.Close()
	})
	return rig
}

func (r *testRig) doReq(method, urlStr string, body []byte, headers map[string]string) (*http.Response, []byte) {
	r.t.Helper()
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, urlStr, bodyReader)
	if err != nil {
		r.t.Fatal(err)
	}
	if body != nil {
		req.ContentLength = int64(len(body))
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		r.t.Fatal(err)
	}
	return resp, raw
}

func (r *testRig) adminJSON(method, path string, payload any) (int, map[string]any) {
	r.t.Helper()
	var body []byte
	hdrs := map[string]string{"X-OKDisk-Admin": "1"}
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			r.t.Fatal(err)
		}
		hdrs["Content-Type"] = "application/json"
	}
	resp, raw := r.doReq(method, r.adminBase+path, body, hdrs)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func TestAdminRemoveStore(t *testing.T) {
	rig := newTestRig(t)
	const route = "/api/stores/remove"
	st, res := rig.adminJSON("POST", "/api/stores", map[string]any{"path": rig.storeA})
	if st != 200 {
		t.Fatalf("register: %d %v", st, res)
	}
	id := res["id"]
	valid := map[string]any{"id": id, "confirm": true}
	body, _ := json.Marshal(valid)
	resp, _ := rig.doReq("POST", rig.adminBase+route, body, map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode != 403 {
		t.Fatalf("remove without admin header: %d", resp.StatusCode)
	}
	for _, confirm := range []any{nil, false, "true"} {
		st, res = rig.adminJSON("POST", route, map[string]any{"id": id, "confirm": confirm})
		if st != 400 || res["error"] != "confirmation_required" {
			t.Fatalf("remove with confirm=%v: %d %v", confirm, st, res)
		}
	}
	st, res = rig.adminJSON("POST", route, map[string]any{"id": rig.storeA, "confirm": true})
	if st != 400 || res["error"] != "invalid_argument" {
		t.Fatalf("remove with path instead of id: %d %v", st, res)
	}
	st, res = rig.adminJSON("POST", route, valid)
	if st != 200 || res["id"] != id {
		t.Fatalf("confirmed removal: %d %v", st, res)
	}
	st, res = rig.adminJSON("GET", "/api/status", nil)
	core, _ := res["core"].(map[string]any)
	stores, listed := core["stores"].([]any)
	if st != 200 || !listed || len(stores) != 0 {
		t.Fatalf("status after removal: %d %v", st, res)
	}
	st, res = rig.adminJSON("POST", route, valid)
	if st != 404 || res["error"] != "not_found" {
		t.Fatalf("repeated removal: %d %v", st, res)
	}
	st, res = rig.adminJSON("POST", "/api/stores", map[string]any{"path": rig.storeB})
	if st != 200 {
		t.Fatalf("register second store: %d %v", st, res)
	}
	id = res["id"]
	st, res = rig.adminJSON("POST", "/api/dirs", map[string]any{"name": "docs", "replicas": 1})
	if st != 200 {
		t.Fatalf("create directory: %d %v", st, res)
	}
	dirID := res["id"].(string)
	st, res = rig.adminJSON("POST", route, map[string]any{"id": id, "confirm": true})
	if st != 409 || res["error"] != "conflict" || !strings.Contains(fmt.Sprint(res["message"]), "Rebalance") {
		t.Fatalf("remove assigned store: %d %v", st, res)
	}
	if _, err := rig.svc.Cli.Run("dir-delete", dirID); err != nil {
		t.Fatal(err)
	}
	st, res = rig.adminJSON("POST", route, map[string]any{"id": id, "confirm": true})
	if st != 409 || !strings.Contains(fmt.Sprint(res["message"]), "Recycle Bin") {
		t.Fatalf("remove with a restorable directory: %d %v", st, res)
	}
	st, res = rig.adminJSON("POST", "/admin/bin/empty", map[string]any{"confirm": true})
	if st != 200 || res["purged"] != float64(1) {
		t.Fatalf("empty bin: %d %v", st, res)
	}
	st, res = rig.adminJSON("POST", route, map[string]any{"id": id, "confirm": true})
	if st != 200 || res["id"] != id {
		t.Fatalf("remove after permanent directory deletion: %d %v", st, res)
	}
}

func TestAdminMissingStoreAndEmptyBinDeadlock(t *testing.T) {
	rig := newTestRig(t)
	st, res := rig.adminJSON("POST", "/api/stores", map[string]any{"path": rig.storeA})
	if st != 200 {
		t.Fatalf("register storeA: %d %v", st, res)
	}
	idA := res["id"].(string)
	st, res = rig.adminJSON("POST", "/api/stores", map[string]any{"path": rig.storeB})
	if st != 200 {
		t.Fatalf("register storeB: %d %v", st, res)
	}
	idB := res["id"].(string)

	st, res = rig.adminJSON("POST", "/api/dirs", map[string]any{"name": "shared", "replicas": 2})
	if st != 200 {
		t.Fatalf("mkdir shared: %d %v", st, res)
	}
	dirID := res["id"].(string)
	if _, err := rig.svc.Cli.Run("dir-delete", dirID); err != nil {
		t.Fatal(err)
	}

	// Delete storeA from disk so it is path_missing.
	if err := os.RemoveAll(rig.storeA); err != nil {
		t.Fatal(err)
	}

	// Emptying the Recycle Bin must succeed despite missing storeA.
	st, res = rig.adminJSON("POST", "/admin/bin/empty", map[string]any{"confirm": true})
	if st != 200 || res["purged"] != float64(1) {
		t.Fatalf("empty bin with missing store: %d %v", st, res)
	}

	// Removing missing storeA must succeed.
	st, res = rig.adminJSON("POST", "/api/stores/remove", map[string]any{"id": idA, "confirm": true})
	if st != 200 || res["id"] != idA {
		t.Fatalf("remove missing storeA: %d %v", st, res)
	}

	// Also test removing a missing store directly while it still holds a Recycle Bin directory.
	storeC := filepath.Join(rig.root, "store-c")
	if err := os.MkdirAll(storeC, 0o700); err != nil {
		t.Fatal(err)
	}
	st, res = rig.adminJSON("POST", "/api/stores", map[string]any{"path": storeC})
	if st != 200 {
		t.Fatalf("register storeC: %d %v", st, res)
	}
	idC := res["id"].(string)
	st, res = rig.adminJSON("POST", "/api/dirs", map[string]any{"name": "direct", "replicas": 2})
	if st != 200 {
		t.Fatalf("mkdir direct: %d %v", st, res)
	}
	dir2 := res["id"].(string)
	if _, err := rig.svc.Cli.Run("dir-delete", dir2); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(storeC); err != nil {
		t.Fatal(err)
	}
	st, res = rig.adminJSON("POST", "/api/stores/remove", map[string]any{"id": idC, "confirm": true})
	if st != 200 || res["id"] != idC {
		t.Fatalf("remove missing storeC with trashed dir: %d %v", st, res)
	}
	st, res = rig.adminJSON("GET", "/admin/bin", nil)
	if st != 200 {
		t.Fatalf("bin list: %d %v", st, res)
	}
	if items, _ := res["items"].([]any); len(items) != 0 {
		t.Fatalf("expected empty bin after removing missing storeC, got %v", items)
	}
	_ = idB
}

func TestAdminRegisterRejectsSymlinkedStorePath(t *testing.T) {
	rig := newTestRig(t)
	realDir := filepath.Join(rig.root, "store-real")
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(rig.root, "store-link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}

	st, res := rig.adminJSON("POST", "/api/stores", map[string]any{"path": linkDir})
	if st != 403 || res["error"] != "outside_fixture" {
		t.Fatalf("register symlinked store: got %d %v, want 403 outside_fixture", st, res)
	}

	st, res = rig.adminJSON("POST", "/api/stores", map[string]any{"path": realDir})
	if st != 200 {
		t.Fatalf("register canonical store: %d %v", st, res)
	}
}

func TestConfigMigrationAndTLSStrip(t *testing.T) {
	// 1. Token-era v1 config migration
	dir1 := t.TempDir()
	v1 := `{"version":1,"user_tokens":{"u":"hash"},"user_listener":{"enabled":true,"host":"0.0.0.0","port":8771}}`
	if err := os.WriteFile(filepath.Join(dir1, "service.json"), []byte(v1), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir1, LegacyAdminToken), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg1, err := NewServiceConfig(dir1)
	if err != nil {
		t.Fatal(err)
	}
	if cfg1.Listener().Enabled {
		t.Fatal("v1 enabled listener should be disabled on migration")
	}
	if cfg1.Notice() == "" {
		t.Fatal("expected migration notice")
	}
	if _, err := os.Stat(filepath.Join(dir1, LegacyAdminToken)); !os.IsNotExist(err) {
		t.Fatal("expected legacy admin.token to be deleted")
	}

	// 2. TLS-era v2 config strips tls_cert/tls_key while preserving enabled=true
	dir2 := t.TempDir()
	v2 := `{"version":2,"user_listener":{"enabled":true,"host":"127.0.0.1","port":8771,"tls_cert":"/nonexistent.pem","tls_key":"/nonexistent.key"}}`
	if err := os.WriteFile(filepath.Join(dir2, "service.json"), []byte(v2), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg2, err := NewServiceConfig(dir2)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg2.DroppedTLS {
		t.Fatal("expected DroppedTLS=true")
	}
	if !cfg2.Listener().Enabled {
		t.Fatal("v2 TLS config should keep listener enabled on plain HTTP")
	}
	raw, err := os.ReadFile(filepath.Join(dir2, "service.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "tls_cert") || strings.Contains(string(raw), "tls_key") {
		t.Fatalf("expected TLS keys stripped from disk: %s", string(raw))
	}

	// 3. Legacy python share backend migrates to native
	dir3 := t.TempDir()
	v3 := `{"version":2,"share":{"enabled":true,"host":"127.0.0.1","port":8773,"writable":true,"backend":"python"}}`
	if err := os.WriteFile(filepath.Join(dir3, "service.json"), []byte(v3), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg3, err := NewServiceConfig(dir3)
	if err != nil {
		t.Fatal(err)
	}
	if cfg3.Share().Backend != "native" {
		t.Fatalf("expected migrated backend=native, got %q", cfg3.Share().Backend)
	}
}

func TestServiceDirValidationAndFlock(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "state")
	cli, err := NewCli(testCLIPath(t), state, 30*time.Second, 4)
	if err != nil {
		t.Fatal(err)
	}

	// Overlap rejected
	if _, err := NewService(ServiceOptions{Cli: cli, ServiceDir: filepath.Join(state, "sub"), AdminPort: 0}); err == nil {
		t.Fatal("expected overlap error")
	}

	// Non-empty non-service dir rejected
	nonEmpty := filepath.Join(root, "other")
	_ = os.MkdirAll(nonEmpty, 0o700)
	_ = os.WriteFile(filepath.Join(nonEmpty, "foreign.txt"), []byte("hi"), 0o600)
	if _, err := NewService(ServiceOptions{Cli: cli, ServiceDir: nonEmpty, AdminPort: 0}); err == nil {
		t.Fatal("expected non-empty foreign dir error")
	}

	// Exclusive flock prevents second Service on same dir
	svcDir := filepath.Join(root, "svc")
	svc1, err := NewService(ServiceOptions{Cli: cli, ServiceDir: svcDir, AdminPort: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer svc1.Close()
	if _, err := NewService(ServiceOptions{Cli: cli, ServiceDir: svcDir, AdminPort: 0}); err == nil {
		t.Fatal("expected flock error for duplicate Service")
	}
}

func TestAdminGuardsAndStaticAssets(t *testing.T) {
	rig := newTestRig(t)

	// Static HTML/JS/CSS served with CSP and no admin header required
	for _, tc := range []struct {
		path  string
		ctype string
	}{
		{"/", "text/html"},
		{"/static/app.js", "text/javascript"},
		{"/static/browser.js", "text/javascript"},
		{"/static/app.css", "text/css"},
		{"/static/jetbrains-mono.woff2", "font/woff2"},
	} {
		resp, body := rig.doReq("GET", rig.adminBase+tc.path, nil, nil)
		if resp.StatusCode != 200 {
			t.Fatalf("%s: expected 200, got %d", tc.path, resp.StatusCode)
		}
		if !strings.HasPrefix(resp.Header.Get("Content-Type"), tc.ctype) {
			t.Fatalf("%s: bad content-type %q", tc.path, resp.Header.Get("Content-Type"))
		}
		if resp.Header.Get("Content-Security-Policy") == "" {
			t.Fatalf("%s: missing CSP header", tc.path)
		}
		if len(body) == 0 {
			t.Fatalf("%s: empty body", tc.path)
		}
		if tc.path == "/" {
			html := string(body)
			if strings.Contains(html, `data-nav="status"`) || strings.Contains(html, `data-panel="status"`) {
				t.Fatalf("index.html must not contain removed Status nav or panel")
			}
			if !strings.Contains(html, `<a class="brand" href="#insights">`) {
				t.Fatalf("index.html brand link must point to #insights")
			}
			if !strings.Contains(html, `<a href="#insights" data-nav="insights" aria-current="page">`) {
				t.Fatalf("index.html must make Insights the active top nav item")
			}
			if !strings.Contains(html, `<section data-panel="insights" aria-labelledby="insights-title">`) {
				t.Fatalf("index.html must show Insights panel by default")
			}
		}
		if tc.path == "/static/app.js" {
			js := string(body)
			if strings.Contains(js, "#status-snapshot") || strings.Contains(js, "#refresh-status") {
				t.Fatalf("app.js must not reference removed Status DOM elements")
			}
			if !strings.Contains(js, `return Object.hasOwn(loaders, part) ? part : "insights";`) {
				t.Fatalf("app.js router must default to insights")
			}
		}
	}

	// Missing X-OKDisk-Admin header rejected with 403
	resp, _ := rig.doReq("GET", rig.adminBase+"/api/status", nil, nil)
	if resp.StatusCode != 403 {
		t.Fatalf("expected 403 without admin header, got %d", resp.StatusCode)
	}

	// Foreign Origin rejected with 403
	resp, _ = rig.doReq("GET", rig.adminBase+"/api/status", nil, map[string]string{
		"X-OKDisk-Admin": "1",
		"Origin":         "http://evil.example",
	})
	if resp.StatusCode != 403 {
		t.Fatalf("expected 403 for foreign Origin, got %d", resp.StatusCode)
	}

	// Cross-site Sec-Fetch-Site rejected with 403
	resp, _ = rig.doReq("GET", rig.adminBase+"/api/status", nil, map[string]string{
		"X-OKDisk-Admin": "1",
		"Sec-Fetch-Site": "cross-site",
	})
	if resp.StatusCode != 403 {
		t.Fatalf("expected 403 for cross-site Sec-Fetch-Site, got %d", resp.StatusCode)
	}

	// OPTIONS returns 405
	resp, _ = rig.doReq("OPTIONS", rig.adminBase+"/api/status", nil, map[string]string{"X-OKDisk-Admin": "1"})
	if resp.StatusCode != 405 {
		t.Fatalf("expected 405 for OPTIONS, got %d", resp.StatusCode)
	}
}

func TestAdminBinPermanentDeletion(t *testing.T) {
	rig := newTestRig(t)
	must := func(method, path string, body any, status int) map[string]any {
		t.Helper()
		got, result := rig.adminJSON(method, path, body)
		if got != status {
			t.Fatalf("%s %s: got %d %v, want %d", method, path, got, result, status)
		}
		return result
	}
	core := func(op string, args ...string) map[string]any {
		t.Helper()
		res, err := rig.svc.Cli.Run(op, args...)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	core("register", rig.storeA)
	did := core("mkdir", "docs", "1")["id"].(string)
	core("folder-create", did, "first")
	core("folder-create", did, "second")
	first := core("folder-delete", did, "first")["trash_id"].(string)
	second := core("folder-delete", did, "second")["trash_id"].(string)
	payload := map[string]any{"id": first, "confirm": true}
	for _, endpoint := range []string{"purge", "empty"} {
		path := "/admin/bin/" + endpoint
		resp, _ := rig.doReq("POST", rig.adminBase+path, []byte(`{"confirm":true}`), map[string]string{"Content-Type": "application/json"})
		if resp.StatusCode != 403 {
			t.Fatalf("missing admin header on %s: %d", path, resp.StatusCode)
		}
		must("GET", path, nil, 405)
		res := must("POST", path, map[string]any{"id": first, "confirm": "true"}, 400)
		if res["error"] != "confirmation_required" {
			t.Fatal(res)
		}
	}
	must("POST", "/admin/bin/empty", payload, 400)
	if items := must("GET", "/admin/bin", nil, 200)["items"].([]any); len(items) != 2 {
		t.Fatalf("item-scoped body must not empty bin: %v", items)
	}
	must("POST", "/admin/bin/purge", map[string]any{"id": "not-a-bin-id", "confirm": true}, 400)
	must("POST", "/admin/bin/purge", payload, 200)
	must("POST", "/admin/bin/purge", payload, 404)
	must("POST", "/admin/bin/restore", map[string]any{"id": first}, 404)
	items := must("GET", "/admin/bin", nil, 200)["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["id"] != second {
		t.Fatal(items)
	}
	empty := map[string]any{"confirm": true}
	if res := must("POST", "/admin/bin/empty", empty, 200); res["purged"] != float64(1) {
		t.Fatal(res)
	}
	if res := must("POST", "/admin/bin/empty", empty, 200); res["purged"] != float64(0) {
		t.Fatal(res)
	}
	must("POST", "/admin/bin/restore", map[string]any{"id": second}, 404)
}

func TestEndToEndAdminUserFilesRangePatchAttrsBinJobsShare(t *testing.T) {
	rig := newTestRig(t)

	// 1. Register two stores
	st, res := rig.adminJSON("POST", "/api/stores", map[string]any{"path": rig.storeA})
	if st != 200 || res["id"] == "" {
		t.Fatalf("register store A: %d %v", st, res)
	}
	st, res = rig.adminJSON("POST", "/api/stores", map[string]any{"path": rig.storeB})
	if st != 200 || res["id"] == "" {
		t.Fatalf("register store B: %d %v", st, res)
	}

	// 2. Enable User API listener
	userPort := freePort(t)
	st, res = rig.adminJSON("PUT", "/api/listener", map[string]any{
		"enabled":          true,
		"host":             "127.0.0.1",
		"port":             userPort,
		"max_upload_bytes": 16 << 20,
		"allowed_hosts":    []string{},
	})
	if st != 200 {
		t.Fatalf("enable listener: %d %v", st, res)
	}
	userBase := fmt.Sprintf("http://127.0.0.1:%d", userPort)

	// Verify TLS keys refused
	st, _ = rig.adminJSON("PUT", "/api/listener", map[string]any{
		"enabled": true, "host": "127.0.0.1", "port": userPort, "tls_cert": "/tmp/a.pem",
	})
	if st != 400 {
		t.Fatalf("expected 400 for non-empty tls_cert, got %d", st)
	}

	// Health check on user API
	resp, raw := rig.doReq("GET", userBase+"/v1/health", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(raw), `"ok":true`) {
		t.Fatalf("health: %d %s", resp.StatusCode, string(raw))
	}
	// Browser Origin rejected on user API
	resp, _ = rig.doReq("GET", userBase+"/v1/health", nil, map[string]string{"Origin": "http://127.0.0.1"})
	if resp.StatusCode != 403 {
		t.Fatalf("expected 403 on user API with Origin, got %d", resp.StatusCode)
	}

	// 3. Create dir via user API, browse, capacity, folders, files
	resp, raw = rig.doReq("POST", userBase+"/v1/dirs", []byte(`{"name":"docs","replicas":2}`), map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode != 201 {
		t.Fatalf("create dir: %d %s", resp.StatusCode, string(raw))
	}
	var dirDoc map[string]any
	_ = json.Unmarshal(raw, &dirDoc)
	dirID := dirDoc["id"].(string)

	// Capacity
	resp, raw = rig.doReq("GET", userBase+"/v1/dirs/"+dirID+"/capacity", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("capacity: %d %s", resp.StatusCode, string(raw))
	}
	var capDoc map[string]any
	_ = json.Unmarshal(raw, &capDoc)
	if len(capDoc) != 6 {
		t.Fatalf("expected 6 capacity fields, got %v", capDoc)
	}

	// Folder create with attrs
	resp, raw = rig.doReq("POST", userBase+"/v1/dirs/"+dirID+"/folders",
		[]byte(`{"path":"sub","attrs":"493:-1:1700000000000000000"}`),
		map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode != 201 {
		t.Fatalf("folder-create: %d %s", resp.StatusCode, string(raw))
	}

	// PUT file with X-Content-SHA256 & conditional create
	payload := bytes.Repeat([]byte("hello-okdisk-go-"), 5000) // 80 KiB (>1 Merkle block)
	sum := sha256.Sum256(payload)
	hexSum := hex.EncodeToString(sum[:])

	resp, raw = rig.doReq("PUT", userBase+"/v1/dirs/"+dirID+"/files/sub/hello.bin", payload, map[string]string{
		"If-None-Match":    "*",
		"X-Content-SHA256": hexSum,
		"X-OKDisk-Attrs":   "420:-1:1700000001000000000",
	})
	if resp.StatusCode != 201 {
		t.Fatalf("PUT file: %d %s", resp.StatusCode, string(raw))
	}

	// GET full file via admin download link WITHOUT X-OKDisk-Admin header (explicitly allowed!)
	resp, gotBytes := rig.doReq("GET", rig.adminBase+"/admin/files/v1/dirs/"+dirID+"/files/sub/hello.bin", nil, nil)
	if resp.StatusCode != 200 || !bytes.Equal(gotBytes, payload) {
		t.Fatalf("admin link GET: status=%d len=%d", resp.StatusCode, len(gotBytes))
	}
	if resp.Header.Get("X-Content-SHA256") != hexSum {
		t.Fatalf("bad X-Content-SHA256: %q", resp.Header.Get("X-Content-SHA256"))
	}

	// GET byte range (206)
	resp, sliceBytes := rig.doReq("GET", userBase+"/v1/dirs/"+dirID+"/files/sub/hello.bin", nil, map[string]string{
		"Range": "bytes=100-199",
	})
	if resp.StatusCode != 206 || !bytes.Equal(sliceBytes, payload[100:200]) {
		t.Fatalf("range GET: status=%d len=%d", resp.StatusCode, len(sliceBytes))
	}
	if resp.Header.Get("Content-Range") != fmt.Sprintf("bytes 100-199/%d", len(payload)) {
		t.Fatalf("bad Content-Range: %q", resp.Header.Get("Content-Range"))
	}

	// PATCH write-at & resize
	resp, raw = rig.doReq("PATCH", userBase+"/v1/dirs/"+dirID+"/files/sub/hello.bin", []byte("PATCHED!"), map[string]string{
		"X-OKDisk-Offset": "0",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("PATCH write-at: %d %s", resp.StatusCode, string(raw))
	}
	resp, sliceBytes = rig.doReq("GET", userBase+"/v1/dirs/"+dirID+"/files/sub/hello.bin", nil, map[string]string{
		"Range": "bytes=0-7",
	})
	if resp.StatusCode != 206 || string(sliceBytes) != "PATCHED!" {
		t.Fatalf("post-PATCH GET: status=%d body=%q", resp.StatusCode, string(sliceBytes))
	}

	// DELETE file -> verify appears in /admin/bin -> restore via /admin/bin/restore
	resp, raw = rig.doReq("DELETE", userBase+"/v1/dirs/"+dirID+"/files/sub/hello.bin", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("DELETE file: %d %s", resp.StatusCode, string(raw))
	}
	st, binDoc := rig.adminJSON("GET", "/admin/bin", nil)
	if st != 200 {
		t.Fatalf("bin list: %d %v", st, binDoc)
	}
	items := binDoc["items"].([]any)
	if len(items) == 0 {
		t.Fatal("expected deleted file in recycle bin")
	}
	binID := items[0].(map[string]any)["id"].(string)
	st, res = rig.adminJSON("POST", "/admin/bin/restore", map[string]any{"id": binID})
	if st != 200 {
		t.Fatalf("bin restore: %d %v", st, res)
	}

	// Delete the file again, and then its parent folder. Only the folder should
	// be listed; its nested contents include the previously deleted file.
	member := "-nested & +"
	filesBase := userBase + "/v1/dirs/" + dirID
	jsonHeader := map[string]string{"Content-Type": "application/json"}
	resp, raw = rig.doReq("POST", filesBase+"/folders", []byte(`{"path":"sub/`+member+`"}`), jsonHeader)
	if resp.StatusCode != 201 {
		t.Fatalf("create nested folder: %d %s", resp.StatusCode, raw)
	}
	resp, raw = rig.doReq("DELETE", filesBase+"/files/sub/hello.bin", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("delete file before deleting folder: %d %s", resp.StatusCode, raw)
	}
	resp, raw = rig.doReq("DELETE", filesBase+"/folders", []byte(`{"path":"sub"}`), jsonHeader)
	if resp.StatusCode != 200 {
		t.Fatalf("delete folder: %d %s", resp.StatusCode, raw)
	}
	st, binDoc = rig.adminJSON("GET", "/admin/bin", nil)
	items, _ = binDoc["items"].([]any)
	if st != 200 || len(items) != 1 {
		t.Fatalf("expected a single grouped folder: %d %v", st, binDoc)
	}
	item := items[0].(map[string]any)
	if item["path"] != "sub" || item["kind"] != "folder" || item["files"] != float64(1) {
		t.Fatalf("wrong grouped folder: %v", item)
	}
	binID = item["id"].(string)
	binBrowse := "/admin/bin/" + binID + "/browse"
	resp, _ = rig.doReq("GET", rig.adminBase+binBrowse, nil, nil)
	if resp.StatusCode != 403 {
		t.Fatalf("bin browse without admin header: %d", resp.StatusCode)
	}
	resp, _ = rig.doReq("GET", userBase+binBrowse, nil, nil)
	if resp.StatusCode != 404 {
		t.Fatalf("bin browse on user listener: %d", resp.StatusCode)
	}
	st, res = rig.adminJSON("GET", binBrowse, nil)
	entries, _ := res["entries"].([]any)
	if st != 200 || res["original_path"] != "sub" || len(entries) != 2 || entries[1].(map[string]any)["path"] != "hello.bin" {
		t.Fatalf("browse grouped folder: %d %v", st, res)
	}
	st, res = rig.adminJSON("GET", binBrowse+"?path="+url.QueryEscape(member), nil)
	entries, _ = res["entries"].([]any)
	if st != 200 || res["path"] != member || entries == nil || len(entries) != 0 {
		t.Fatalf("browse empty nested folder: %d %v", st, res)
	}
	for query, want := range map[string]int{"?path=../other": 400, "?path=a&path=b": 400, "?path=missing": 404} {
		if st, res = rig.adminJSON("GET", binBrowse+query, nil); st != want {
			t.Fatalf("browse %s: got %d %v, want %d", query, st, res, want)
		}
	}
	if st, res = rig.adminJSON("POST", "/admin/bin/restore", map[string]any{"id": binID}); st != 200 {
		t.Fatalf("restore grouped folder: %d %v", st, res)
	}
	resp, raw = rig.doReq("GET", filesBase+"/files/sub/hello.bin", nil, map[string]string{"Range": "bytes=0-7"})
	if resp.StatusCode != 206 || string(raw) != "PATCHED!" {
		t.Fatalf("restored file: %d %q", resp.StatusCode, raw)
	}

	// 4. Maintenance job: /api/check
	st, job := rig.adminJSON("POST", "/api/check", map[string]any{})
	if st != 202 {
		t.Fatalf("submit check: %d %v", st, job)
	}
	jobID := job["id"].(string)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		st, j := rig.adminJSON("GET", "/api/jobs/"+jobID, nil)
		if st == 200 && j["state"] != "running" {
			if j["state"] != "succeeded" {
				t.Fatalf("check job failed: %v", j)
			}
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// 5. In-process Go WebDAV Share!
	sharePort := freePort(t)
	st, shareRes := rig.adminJSON("PUT", "/api/share", map[string]any{
		"enabled":  true,
		"host":     "127.0.0.1",
		"port":     sharePort,
		"writable": false,
		"backend":  "native",
	})
	if st != 200 {
		t.Fatalf("enable share: %d %v", st, shareRes)
	}
	shareBase := fmt.Sprintf("http://127.0.0.1:%d", sharePort)

	// Read file over WebDAV share
	resp, davBytes := rig.doReq("GET", shareBase+"/docs/sub/hello.bin", nil, nil)
	if resp.StatusCode != 200 || len(davBytes) != len(payload) || string(davBytes[:8]) != "PATCHED!" {
		t.Fatalf("WebDAV GET: status=%d len=%d", resp.StatusCode, len(davBytes))
	}

	// Read-only share refuses PUT with 405
	resp, _ = rig.doReq("PUT", shareBase+"/docs/sub/new.txt", []byte("hi"), nil)
	if resp.StatusCode != 405 {
		t.Fatalf("read-only WebDAV PUT expected 405, got %d", resp.StatusCode)
	}

	// Toggle share to writable in-place (same host:port)
	st, shareRes = rig.adminJSON("PUT", "/api/share", map[string]any{
		"enabled":  true,
		"host":     "127.0.0.1",
		"port":     sharePort,
		"writable": true,
		"backend":  "native",
	})
	if st != 200 {
		t.Fatalf("toggle writable: %d %v", st, shareRes)
	}
	resp, _ = rig.doReq("PUT", shareBase+"/docs/sub/new.txt", []byte("from-dav"), nil)
	if resp.StatusCode != 201 {
		t.Fatalf("writable WebDAV PUT expected 201, got %d", resp.StatusCode)
	}
	// Verify file written via WebDAV is readable via User API
	resp, raw = rig.doReq("GET", userBase+"/v1/dirs/"+dirID+"/files/sub/new.txt", nil, nil)
	if resp.StatusCode != 200 || string(raw) != "from-dav" {
		t.Fatalf("user API GET after WebDAV PUT: status=%d body=%q", resp.StatusCode, string(raw))
	}
}

func TestCLIHTTPErrorMapping(t *testing.T) {
	// no_space -> 507 with cause, no Retry-After
	he := CLIHTTPError(&CliError{
		Code:    "no_space",
		Payload: map[string]any{"ok": false, "error": "no_space", "cause": "no_space", "message": "No space left on device"},
	})
	if he.Status != 507 || he.Code != "no_space" || he.Extra["cause"] != "no_space" || he.Headers["Retry-After"] != "" {
		t.Fatalf("unexpected no_space mapping: %+v", he)
	}

	// in_doubt -> 503 + Retry-After + cause/txid/generation
	he = CLIHTTPError(&CliError{
		Code:    "in_doubt",
		Payload: map[string]any{"error": "in_doubt", "cause": "no_space", "txid": strings.Repeat("ab", 16), "generation": 7},
	})
	if he.Status != 503 || he.Headers["Retry-After"] != "30" || he.Extra["txid"] != strings.Repeat("ab", 16) || he.Extra["generation"] != 7 {
		t.Fatalf("unexpected in_doubt mapping: %+v", he)
	}

	// Unexpected or nested fields are never passed through
	he = CLIHTTPError(&CliError{
		Code:    "conflict",
		Payload: map[string]any{"error": "conflict", "secret": "x", "cause": map[string]any{"nested": 1}},
	})
	if he.Status != 409 {
		t.Fatalf("expected 409, got %d", he.Status)
	}
	if _, has := he.Extra["secret"]; has {
		t.Fatal("secret should not pass through")
	}
	if _, has := he.Extra["cause"]; has {
		t.Fatal("nested cause should not pass through")
	}
}

func TestUploadCutAtomicity(t *testing.T) {
	for _, order := range []string{"complete_first", "drain_first"} {
		t.Run(order, func(t *testing.T) {
			srv, err := NewBoundedHTTPServer("127.0.0.1", 0, 8, http.NotFoundHandler())
			if err != nil {
				t.Fatal(err)
			}
			defer srv.CloseNow()

			c1, c2 := net.Pipe()
			defer c1.Close()
			defer c2.Close()

			if !srv.BodyReceiving(c1) {
				t.Fatal("expected BodyReceiving=true")
			}
			if order == "complete_first" {
				if !srv.BodyReceived(c1) {
					t.Fatal("expected BodyReceived=true")
				}
				srv.BeginDrain()
			} else {
				srv.BeginDrain()
				if srv.BodyReceived(c1) {
					t.Fatal("expected BodyReceived=false after drain cut")
				}
			}
			if srv.BodyReceiving(c2) {
				t.Fatal("expected BodyReceiving=false while draining")
			}
		})
	}
}

func TestListenerReconfigureAndFramingAndMoveRmdirRange416(t *testing.T) {
	rig := newTestRig(t)
	st, _ := rig.adminJSON("POST", "/api/stores", map[string]any{"path": rig.storeA})
	if st != 200 {
		t.Fatalf("register: %d", st)
	}
	userPort := freePort(t)
	st, _ = rig.adminJSON("PUT", "/api/listener", map[string]any{
		"enabled":          true,
		"host":             "127.0.0.1",
		"port":             userPort,
		"max_upload_bytes": 1024,
		"allowed_hosts":    []string{},
	})
	if st != 200 {
		t.Fatalf("enable listener: %d", st)
	}
	userBase := fmt.Sprintf("http://127.0.0.1:%d", userPort)

	// Open persistent keep-alive client
	tr := &http.Transport{MaxIdleConnsPerHost: 1}
	defer tr.CloseIdleConnections()
	kc := &http.Client{Transport: tr, Timeout: 10 * time.Second}
	resp, err := kc.Get(userBase + "/v1/health")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("keepalive health: %v %v", resp, err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	// Updating only max_upload_bytes on the same address applies live without rebinding or
	// retiring keep-alive connections.
	st, _ = rig.adminJSON("PUT", "/api/listener", map[string]any{
		"enabled":          true,
		"host":             "127.0.0.1",
		"port":             userPort,
		"max_upload_bytes": 2048,
		"allowed_hosts":    []string{},
	})
	if st != 200 {
		t.Fatalf("reconfigure max_upload_bytes: %d", st)
	}
	resp, err = kc.Get(userBase + "/v1/health")
	if err != nil {
		t.Fatalf("post-limit-update health: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 on keep-alive after max_upload_bytes-only update, got %d %s", resp.StatusCode, string(raw))
	}

	// Reconfiguring allowed_hosts on the same address retires old keep-alive connections with 503.
	st, _ = rig.adminJSON("PUT", "/api/listener", map[string]any{
		"enabled":          true,
		"host":             "127.0.0.1",
		"port":             userPort,
		"max_upload_bytes": 2048,
		"allowed_hosts":    []string{"127.0.0.1", "okdisk.test"},
	})
	if st != 200 {
		t.Fatalf("reconfigure allowed_hosts: %d", st)
	}
	resp, err = kc.Get(userBase + "/v1/health")
	if err != nil {
		t.Fatalf("post-reconfigure health: %v", err)
	}
	raw, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 503 || !strings.Contains(string(raw), "listener_reconfigured") {
		t.Fatalf("expected 503 listener_reconfigured on old keep-alive, got %d %s", resp.StatusCode, string(raw))
	}

	// Create dir, folder, file, move, rmdir, setattrs, 416 range, If-Range fallback
	resp, raw = rig.doReq("POST", userBase+"/v1/dirs", []byte(`{"name":"t","replicas":1}`), map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode != 201 {
		t.Fatalf("mkdir: %d %s", resp.StatusCode, string(raw))
	}
	var dirDoc map[string]any
	_ = json.Unmarshal(raw, &dirDoc)
	dirID := dirDoc["id"].(string)

	// Oversized PUT rejected with 413
	resp, raw = rig.doReq("PUT", userBase+"/v1/dirs/"+dirID+"/files/big.bin", bytes.Repeat([]byte("a"), 3000), nil)
	if resp.StatusCode != 413 {
		t.Fatalf("expected 413 for oversized PUT, got %d %s", resp.StatusCode, string(raw))
	}

	// Normal PUT + Range 416 + If-Range mismatch -> 200
	resp, _ = rig.doReq("PUT", userBase+"/v1/dirs/"+dirID+"/files/a.txt", []byte("0123456789"), nil)
	if resp.StatusCode != 201 {
		t.Fatalf("PUT a.txt: %d", resp.StatusCode)
	}
	resp, _ = rig.doReq("GET", userBase+"/v1/dirs/"+dirID+"/files/a.txt", nil, map[string]string{"Range": "bytes=100-200"})
	if resp.StatusCode != 416 || resp.Header.Get("Content-Range") != "bytes */10" {
		t.Fatalf("expected 416 bytes */10, got %d %q", resp.StatusCode, resp.Header.Get("Content-Range"))
	}
	resp, raw = rig.doReq("GET", userBase+"/v1/dirs/"+dirID+"/files/a.txt", nil, map[string]string{
		"Range":    "bytes=0-3",
		"If-Range": `"0000000000000000000000000000000000000000000000000000000000000000"`,
	})
	if resp.StatusCode != 200 || string(raw) != "0123456789" {
		t.Fatalf("expected 200 full body on mismatched If-Range, got %d %q", resp.StatusCode, string(raw))
	}

	// Move file, create empty folder, rmdir empty folder
	resp, _ = rig.doReq("POST", userBase+"/v1/dirs/"+dirID+"/move",
		[]byte(`{"path":"a.txt","new_path":"b.txt"}`), map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode != 200 {
		t.Fatalf("move: %d", resp.StatusCode)
	}
	resp, _ = rig.doReq("POST", userBase+"/v1/dirs/"+dirID+"/folders",
		[]byte(`{"path":"empty"}`), map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode != 201 {
		t.Fatalf("folder create: %d", resp.StatusCode)
	}
	resp, _ = rig.doReq("POST", userBase+"/v1/dirs/"+dirID+"/rmdir",
		[]byte(`{"path":"empty"}`), map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode != 200 {
		t.Fatalf("rmdir: %d", resp.StatusCode)
	}

	// SETATTRS
	resp, _ = rig.doReq("POST", userBase+"/v1/dirs/"+dirID+"/attrs",
		[]byte(`{"path":"b.txt","kind":"file","attrs":"420:-1:1700000002000000000"}`),
		map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode != 200 {
		t.Fatalf("setattrs: %d", resp.StatusCode)
	}

	// DELETE file with unexpected body -> 400 unexpected_body
	resp, raw = rig.doReq("DELETE", userBase+"/v1/dirs/"+dirID+"/files/b.txt", []byte("nope"), nil)
	if resp.StatusCode != 400 || !strings.Contains(string(raw), "unexpected_body") {
		t.Fatalf("expected 400 unexpected_body on DELETE file with body, got %d %s", resp.StatusCode, string(raw))
	}
}

func TestAdminInsights(t *testing.T) {
	rig := newTestRig(t)

	// Guard: missing X-OKDisk-Admin header -> 403
	resp, _ := rig.doReq("GET", rig.adminBase+"/api/insights", nil, nil)
	if resp.StatusCode != 403 {
		t.Fatalf("expected 403 without admin header, got %d", resp.StatusCode)
	}

	// Before initialization: returns initialized: false with empty arrays
	st, res := rig.adminJSON("GET", "/api/insights", nil)
	if st != 200 {
		t.Fatalf("uninitialized insights: %d %v", st, res)
	}
	core, _ := res["core"].(map[string]any)
	if core == nil || core["initialized"] != false {
		t.Fatalf("expected initialized=false, got %v", res)
	}

	// Register two stores
	st, s1 := rig.adminJSON("POST", "/api/stores", map[string]any{"path": rig.storeA})
	if st != 200 {
		t.Fatalf("register storeA: %d %v", st, s1)
	}
	st, s2 := rig.adminJSON("POST", "/api/stores", map[string]any{"path": rig.storeB})
	if st != 200 {
		t.Fatalf("register storeB: %d %v", st, s2)
	}

	// Create two directories: Media (replicas=2) and Notes (replicas=1)
	st, dMedia := rig.adminJSON("POST", "/api/dirs", map[string]any{"name": "Media", "replicas": 2})
	if st != 200 {
		t.Fatalf("mkdir Media: %d %v", st, dMedia)
	}
	mediaID := dMedia["id"].(string)
	st, dNotes := rig.adminJSON("POST", "/api/dirs", map[string]any{"name": "Notes", "replicas": 1})
	if st != 200 {
		t.Fatalf("mkdir Notes: %d %v", st, dNotes)
	}
	notesID := dNotes["id"].(string)

	// Upload nested files and root files
	putFile := func(dirID, rel string, n int) {
		t.Helper()
		resp, body := rig.doReq("PUT", rig.adminBase+"/admin/files/v1/dirs/"+dirID+"/files/"+rel,
			bytes.Repeat([]byte("x"), n), map[string]string{
				"X-OKDisk-Admin": "1",
				"Content-Type":   "application/octet-stream",
			})
		if resp.StatusCode != 201 {
			t.Fatalf("PUT %s/%s: %d %s", dirID, rel, resp.StatusCode, string(body))
		}
	}
	putFile(mediaID, "2026/video.mov", 5000)
	putFile(mediaID, "2026/clip.mov", 3000)
	putFile(mediaID, "cover.jpg", 1200)
	putFile(mediaID, "trash-me.bin", 700)
	putFile(notesID, "todo.txt", 400)

	// Delete one file to verify trash bytes accounting
	resp, body := rig.doReq("DELETE", rig.adminBase+"/admin/files/v1/dirs/"+mediaID+"/files/trash-me.bin",
		nil, map[string]string{"X-OKDisk-Admin": "1"})
	if resp.StatusCode != 200 {
		t.Fatalf("DELETE trash-me.bin: %d %s", resp.StatusCode, string(body))
	}

	// Query insights
	st, res = rig.adminJSON("GET", "/api/insights", nil)
	if st != 200 {
		t.Fatalf("insights: %d %v", st, res)
	}
	core = res["core"].(map[string]any)
	if core["initialized"] != true {
		t.Fatalf("expected initialized=true, got %v", core)
	}

	summary := core["summary"].(map[string]any)
	// Media live = 5000 + 3000 + 1200 = 9200 (replicas=2 -> 18400), Notes live = 400 (replicas=1 -> 400)
	if int64(summary["total_live_bytes"].(float64)) != 9600 {
		t.Fatalf("expected total_live_bytes=9600, got %v", summary["total_live_bytes"])
	}
	if int64(summary["total_replicated_bytes"].(float64)) != 18800 {
		t.Fatalf("expected total_replicated_bytes=18800, got %v", summary["total_replicated_bytes"])
	}
	if int64(summary["total_live_files"].(float64)) != 4 {
		t.Fatalf("expected total_live_files=4, got %v", summary["total_live_files"])
	}
	if int64(summary["total_trash_bytes"].(float64)) != 700 {
		t.Fatalf("expected total_trash_bytes=700, got %v", summary["total_trash_bytes"])
	}

	// Dirs sorted descending by size_bytes: Media first, Notes second
	dirs := core["dirs"].([]any)
	if len(dirs) != 2 {
		t.Fatalf("expected 2 dirs, got %d", len(dirs))
	}
	firstDir := dirs[0].(map[string]any)
	if firstDir["name"] != "Media" || int64(firstDir["size_bytes"].(float64)) != 9200 {
		t.Fatalf("unexpected first dir: %v", firstDir)
	}
	topEntries := firstDir["top_entries"].([]any)
	if len(topEntries) != 2 {
		t.Fatalf("expected 2 top_entries in Media, got %v", topEntries)
	}
	top0 := topEntries[0].(map[string]any)
	if top0["name"] != "2026" || top0["kind"] != "folder" || int64(top0["size_bytes"].(float64)) != 8000 || int64(top0["file_count"].(float64)) != 2 {
		t.Fatalf("unexpected top_entries[0]: %v", top0)
	}

	// Largest files globally: 2026/video.mov (5000) first
	largest := core["largest_files"].([]any)
	if len(largest) != 4 {
		t.Fatalf("expected 4 largest_files, got %d", len(largest))
	}
	lf0 := largest[0].(map[string]any)
	if lf0["path"] != "2026/video.mov" || int64(lf0["size_bytes"].(float64)) != 5000 {
		t.Fatalf("unexpected largest_files[0]: %v", lf0)
	}

	// Stores: both online with disk capacity counters and per-store directory breakdown
	stores := core["stores"].([]any)
	if len(stores) != 2 {
		t.Fatalf("expected 2 stores, got %d", len(stores))
	}
	for _, rawStore := range stores {
		sm := rawStore.(map[string]any)
		if sm["online"] != true {
			t.Fatalf("expected store online: %v", sm)
		}
		if int64(sm["total_bytes"].(float64)) <= 0 {
			t.Fatalf("expected positive total_bytes on store: %v", sm)
		}
		sdirs := sm["dirs"].([]any)
		if len(sdirs) == 0 {
			t.Fatalf("expected at least 1 dir assigned to store: %v", sm)
		}
		if sdirs[0].(map[string]any)["name"] != "Media" {
			t.Fatalf("expected Media to be largest dir on store, got %v", sdirs[0])
		}
	}
}

func TestShareACLConfigAPIAndHotReload(t *testing.T) {
	rig := newTestRig(t)
	if st, res := rig.adminJSON("POST", "/api/stores", map[string]any{"path": rig.storeA}); st != 200 {
		t.Fatalf("register store: %d %v", st, res)
	}
	st, dirDocsRes := rig.adminJSON("POST", "/api/dirs", map[string]any{"name": "docs", "replicas": 1})
	if st != 200 {
		t.Fatalf("mkdir docs: %d %v", st, dirDocsRes)
	}
	dirDocs := dirDocsRes["id"].(string)
	st, dirPhotosRes := rig.adminJSON("POST", "/api/dirs", map[string]any{"name": "photos", "replicas": 1})
	if st != 200 {
		t.Fatalf("mkdir photos: %d %v", st, dirPhotosRes)
	}
	dirPhotos := dirPhotosRes["id"].(string)

	// Seed one file in each dir via admin files mirror
	resp, _ := rig.doReq("PUT", rig.adminBase+"/admin/files/v1/dirs/"+dirDocs+"/files/a.txt", []byte("alpha"), map[string]string{"X-OKDisk-Admin": "1"})
	if resp.StatusCode != 201 {
		t.Fatalf("seed docs/a.txt: %d", resp.StatusCode)
	}
	resp, _ = rig.doReq("PUT", rig.adminBase+"/admin/files/v1/dirs/"+dirPhotos+"/files/b.txt", []byte("beta"), map[string]string{"X-OKDisk-Admin": "1"})
	if resp.StatusCode != 201 {
		t.Fatalf("seed photos/b.txt: %d", resp.StatusCode)
	}

	sharePort := freePort(t)
	shareBase := fmt.Sprintf("http://127.0.0.1:%d", sharePort)

	// Invalid ACL rules must be rejected with 400 invalid_argument
	for _, bad := range []any{
		"not-a-list",
		[]any{map[string]any{"client": "bad-ip", "dir": "*", "access": "ro"}},
		[]any{map[string]any{"client": "*", "dir": "not-hex", "access": "ro"}},
		[]any{map[string]any{"client": "*", "dir": "*", "access": "write"}},
		[]any{map[string]any{"client": "*", "dir": "*", "access": "ro", "extra": 1}},
	} {
		st, errRes := rig.adminJSON("PUT", "/api/share", map[string]any{
			"enabled": true, "host": "127.0.0.1", "port": sharePort, "writable": false, "backend": "native", "acl": bad,
		})
		if st != 400 || errRes["error"] != "invalid_argument" {
			t.Fatalf("bad acl %v: got %d %v, want 400 invalid_argument", bad, st, errRes)
		}
	}

	// 1. Start share with deny-all ACL
	st, view := rig.adminJSON("PUT", "/api/share", map[string]any{
		"enabled": true, "host": "127.0.0.1", "port": sharePort, "writable": false, "backend": "native",
		"acl": []any{
			map[string]any{"client": "*", "dir": "*", "access": "none", "note": "Default deny"},
		},
	})
	if st != 200 {
		t.Fatalf("enable share with deny-all ACL: %d %v", st, view)
	}
	statusMap := view["status"].(map[string]any)
	if statusMap["acl_rules"] != float64(1) || statusMap["writable"] != false {
		t.Fatalf("unexpected deny-all share status: %v", statusMap)
	}
	resp, _ = rig.doReq("GET", shareBase+"/docs/a.txt", nil, nil)
	if resp.StatusCode != 403 {
		t.Fatalf("deny-all GET expected 403, got %d", resp.StatusCode)
	}

	// 2. Hot-reload ACL in-place: No access + Read ALL + 127.0.0.1 docs RW (with CIDR normalization check)
	st, view = rig.adminJSON("PUT", "/api/share", map[string]any{
		"enabled": true, "host": "127.0.0.1", "port": sharePort, "writable": false, "backend": "native",
		"acl": []any{
			map[string]any{"client": "*", "dir": "*", "access": "none"},
			map[string]any{"client": "*", "dir": "*", "access": "ro"},
			map[string]any{"client": "192.168.5.77/24", "dir": "*", "access": "rw", "note": "LAN"},
			map[string]any{"client": "127.0.0.1", "dir": dirDocs, "access": "rw", "note": "Local docs"},
		},
	})
	if st != 200 {
		t.Fatalf("hot-reload ACL: %d %v", st, view)
	}
	cfgMap := view["config"].(map[string]any)
	aclList := cfgMap["acl"].([]any)
	if len(aclList) != 4 || aclList[2].(map[string]any)["client"] != "192.168.5.0/24" {
		t.Fatalf("expected canonicalized CIDR in saved ACL, got %v", aclList)
	}
	statusMap = view["status"].(map[string]any)
	if statusMap["acl_rules"] != float64(4) || statusMap["writable"] != true {
		t.Fatalf("unexpected mixed ACL status: %v", statusMap)
	}

	// 127.0.0.1 can write to /docs, can read /photos, cannot write to /photos
	resp, _ = rig.doReq("PUT", shareBase+"/docs/new.txt", []byte("written"), nil)
	if resp.StatusCode != 201 {
		t.Fatalf("ACL docs PUT expected 201, got %d", resp.StatusCode)
	}
	resp, body := rig.doReq("GET", shareBase+"/photos/b.txt", nil, nil)
	if resp.StatusCode != 200 || string(body) != "beta" {
		t.Fatalf("ACL photos GET expected 200 beta, got %d %q", resp.StatusCode, string(body))
	}
	resp, _ = rig.doReq("PUT", shareBase+"/photos/no.txt", []byte("blocked"), nil)
	if resp.StatusCode != 403 {
		t.Fatalf("ACL photos PUT expected 403, got %d", resp.StatusCode)
	}

	// Verify persistence across ServiceConfig reload from service.json
	reloaded, err := NewServiceConfig(rig.svcDir)
	if err != nil {
		t.Fatal(err)
	}
	reloadedShare := reloaded.Share()
	if len(reloadedShare.ACL) != 4 || reloadedShare.ACL[3].Dir != dirDocs || reloadedShare.ACL[3].Access != "rw" || reloadedShare.ACL[3].Note != "Local docs" {
		t.Fatalf("reloaded share ACL mismatch: %+v", reloadedShare.ACL)
	}

	// 3. Hot-reload to hide /photos completely from 127.0.0.1
	st, _ = rig.adminJSON("PUT", "/api/share", map[string]any{
		"enabled": true, "host": "127.0.0.1", "port": sharePort, "writable": false, "backend": "native",
		"acl": []any{
			map[string]any{"client": "*", "dir": "*", "access": "none"},
			map[string]any{"client": "127.0.0.1", "dir": dirDocs, "access": "rw"},
		},
	})
	if st != 200 {
		t.Fatalf("narrow ACL: %d", st)
	}
	resp, _ = rig.doReq("GET", shareBase+"/photos/b.txt", nil, nil)
	if resp.StatusCode != 403 {
		t.Fatalf("hidden dir GET expected 403, got %d", resp.StatusCode)
	}
	resp, pfBody := rig.doReq("PROPFIND", shareBase+"/", nil, map[string]string{"Depth": "1"})
	if resp.StatusCode != 207 || !strings.Contains(string(pfBody), "/docs/") || strings.Contains(string(pfBody), "/photos/") {
		t.Fatalf("filtered root PROPFIND mismatch: %d %s", resp.StatusCode, string(pfBody))
	}

	// 4. Clear ACL (acl: []) -> reverts to legacy writable=false (RO everywhere, PUT => 405)
	st, view = rig.adminJSON("PUT", "/api/share", map[string]any{
		"enabled": true, "host": "127.0.0.1", "port": sharePort, "writable": false, "backend": "native",
		"acl": []any{},
	})
	if st != 200 {
		t.Fatalf("clear ACL: %d %v", st, view)
	}
	resp, body = rig.doReq("GET", shareBase+"/photos/b.txt", nil, nil)
	if resp.StatusCode != 200 || string(body) != "beta" {
		t.Fatalf("post-clear GET /photos/b.txt expected 200, got %d", resp.StatusCode)
	}
	resp, _ = rig.doReq("PUT", shareBase+"/docs/ro.txt", []byte("no"), nil)
	if resp.StatusCode != 405 {
		t.Fatalf("post-clear PUT with writable=false expected 405, got %d", resp.StatusCode)
	}
	_ = dirPhotos
}
