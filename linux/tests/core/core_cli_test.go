package core_test

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"okdisk/tests/testutil"
)

func binPattern(repeat int) []byte {
	out := make([]byte, 256*repeat)
	for i := range out {
		out[i] = byte(i % 256)
	}
	return out
}

func warningCodes(doc map[string]any) []string {
	ws := testutil.Slice(doc, "warnings")
	codes := make([]string, 0, len(ws))
	for _, w := range ws {
		if m, ok := w.(map[string]any); ok {
			codes = append(codes, testutil.Str(m, "code"))
		}
	}
	return codes
}

func containsStr(ss []string, target string) bool {
	for _, s := range ss {
		if s == target {
			return true
		}
	}
	return false
}

func sortedCopy(ss []string) []string {
	out := append([]string(nil), ss...)
	sort.Strings(out)
	return out
}

func mustSnapshot(t *testing.T, root string) map[string]testutil.TreeEntry {
	t.Helper()
	snap, err := testutil.TreeSnapshot(root)
	if err != nil {
		t.Fatalf("TreeSnapshot(%s): %v", root, err)
	}
	return snap
}

func assertEqualSnapshots(t *testing.T, got, want map[string]testutil.TreeEntry, msg string) {
	t.Helper()
	if !testutil.EqualTrees(got, want) {
		t.Fatalf("%s:\n%s", msg, testutil.DiffTrees(want, got))
	}
}

func mustMultiSnapshot(t *testing.T, roots []string) map[string]map[string]testutil.TreeEntry {
	t.Helper()
	out := make(map[string]map[string]testutil.TreeEntry, len(roots))
	for _, r := range roots {
		out[r] = mustSnapshot(t, r)
	}
	return out
}

func assertEqualMultiSnapshots(t *testing.T, got, want map[string]map[string]testutil.TreeEntry, msg string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: root count mismatch %d vs %d", msg, len(got), len(want))
	}
	for k, w := range want {
		g, ok := got[k]
		if !ok {
			t.Fatalf("%s: missing root %s", msg, k)
		}
		if !testutil.EqualTrees(g, w) {
			t.Fatalf("%s (%s):\n%s", msg, k, testutil.DiffTrees(w, g))
		}
	}
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	in, err := os.Open(src)
	if err != nil {
		t.Fatalf("open %s: %v", src, err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatalf("create %s: %v", dst, err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		t.Fatalf("copy %s -> %s: %v", src, dst, err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("close %s: %v", dst, err)
	}
}

func pathExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func fileSetFromList(doc map[string]any) map[string]bool {
	out := make(map[string]bool)
	for _, x := range testutil.Slice(doc, "files") {
		if m, ok := x.(map[string]any); ok {
			out[testutil.Str(m, "path")] = true
		}
	}
	return out
}

func findStoreByPath(t *testing.T, status map[string]any, path string) map[string]any {
	t.Helper()
	for _, x := range testutil.Slice(status, "stores") {
		if m, ok := x.(map[string]any); ok && testutil.Str(m, "path") == path {
			return m
		}
	}
	t.Fatalf("store path %q not found in status: %v", path, status)
	return nil
}

func findStoreByID(t *testing.T, status map[string]any, id string) map[string]any {
	t.Helper()
	for _, x := range testutil.Slice(status, "stores") {
		if m, ok := x.(map[string]any); ok && testutil.Str(m, "id") == id {
			return m
		}
	}
	t.Fatalf("store id %q not found in status: %v", id, status)
	return nil
}

func mustOpenSQLite(t *testing.T, path string) *testutil.DB {
	t.Helper()
	db, err := testutil.OpenSQLite(path)
	if err != nil {
		t.Fatalf("OpenSQLite(%s): %v", path, err)
	}
	return db
}

func mustExec(t *testing.T, db *testutil.DB, sql string, args ...any) {
	t.Helper()
	if err := db.Exec(sql, args...); err != nil {
		t.Fatalf("db.Exec(%q): %v", sql, err)
	}
}

func mustQuery(t *testing.T, db *testutil.DB, sql string, args ...any) [][]any {
	t.Helper()
	rows, err := db.Query(sql, args...)
	if err != nil {
		t.Fatalf("db.Query(%q): %v", sql, err)
	}
	return rows
}

func combinations(items []string, k int) [][]string {
	var res [][]string
	cur := make([]string, 0, k)
	var rec func(start int)
	rec = func(start int) {
		if len(cur) == k {
			cp := append([]string(nil), cur...)
			res = append(res, cp)
			return
		}
		for i := start; i <= len(items)-(k-len(cur)); i++ {
			cur = append(cur, items[i])
			rec(i + 1)
			cur = cur[:len(cur)-1]
		}
	}
	rec(0)
	return res
}

func reversedStrings(ss []string) []string {
	out := make([]string, len(ss))
	for i := range ss {
		out[i] = ss[len(ss)-1-i]
	}
	return out
}

// --- ContractTest (4 tests) ---

func TestContract_StatusUninitializedAndUsage(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	st := e.OK("status")
	if testutil.Bool(st, "initialized") {
		t.Fatalf("expected initialized=false, got %v", st)
	}
	e.Err("unknown_command", "frobnicate")
	e.Err("usage", "mkdir", "x")
	e.Err("not_initialized", "mkdir", "x", "2")
	empty := ""
	code, doc := e.Run(testutil.RunOpts{State: &empty}, "status")
	if code != 2 {
		t.Fatalf("expected rc=2, got %d (%v)", code, doc)
	}
	if testutil.Str(doc, "error") != "usage" {
		t.Fatalf("expected error=usage, got %v", doc)
	}
}

func TestContract_BasicFlowBinaryAndJson(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	if len(did) != 32 {
		t.Fatalf("expected len(did)=32, got %d", len(did))
	}
	if testutil.Int(d, "replicas") != 2 {
		t.Fatalf("expected replicas=2, got %v", d)
	}
	if len(testutil.StringSlice(d, "stores")) != 2 {
		t.Fatalf("expected 2 stores, got %v", d)
	}

	randBytes := make([]byte, 300000)
	if _, err := rand.Read(randBytes); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	data := append(randBytes, 0x00, 0x00, 0xff)

	doc := e.PutOK(did, "big/blob.bin", data)
	if testutil.Str(doc, "sha256") != testutil.SHA256Hex(data) {
		t.Fatalf("sha256 mismatch: %v", doc)
	}
	if testutil.Int(doc, "size") != len(data) {
		t.Fatalf("size mismatch: %v", doc)
	}

	code, g, got := e.Get(did, "big/blob.bin", testutil.RunOpts{})
	if code != 0 {
		t.Fatalf("get failed: rc=%d doc=%v", code, g)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("binary data mismatch (len %d vs %d)", len(got), len(data))
	}
	if testutil.Str(g, "sha256") != testutil.SHA256Hex(data) {
		t.Fatalf("get sha256 mismatch: %v", g)
	}
	if testutil.Bool(g, "degraded") {
		t.Fatalf("expected degraded=false, got %v", g)
	}

	files := fileSetFromList(e.OK("list", did))
	wantFiles := map[string]bool{"a.txt": true, "bin/b.dat": true, "big/blob.bin": true}
	if !reflect.DeepEqual(files, wantFiles) {
		t.Fatalf("files mismatch: got %v want %v", files, wantFiles)
	}

	// overwrite keeps exactly one current version
	e.PutOK(did, "a.txt", []byte("alpha v2"))
	_, _, gotA := e.Get(did, "a.txt", testutil.RunOpts{ExpectOK: true})
	if !bytes.Equal(gotA, []byte("alpha v2")) {
		t.Fatalf("got %q want alpha v2", gotA)
	}

	e.OK("delete", did, "a.txt")
	code, doc, _ = e.Get(did, "a.txt", testutil.RunOpts{})
	if code != 3 {
		t.Fatalf("expected rc=3, got %d (%v)", code, doc)
	}
	if testutil.Str(doc, "error") != "not_found" {
		t.Fatalf("expected error=not_found, got %v", doc)
	}

	e.Err("not_found", "delete", did, "a.txt")
	e.Err("not_found", "get", did, "nope", filepath.Join(e.Root, "o"))
	e.Err("not_found", "put", strings.Repeat("0", 32), "x", e.Write("x", []byte("x")))
	for _, bad := range []string{"../x", "/abs", "a//b", "a/./b", "a\nb", ""} {
		e.Err("invalid_path", "put", did, bad, e.Write("bad", []byte("x")))
	}
	e.Err("invalid_argument", "put", "NOT-AN-ID", "x", e.Write("x", []byte("x")))
	e.Err("invalid_argument", "put", did, "x", filepath.Join(e.Root, "missing-input"))

	// arguments after the command are literal, never options
	lit := e.PutOK(did, "--state", []byte("literal"))
	if testutil.Str(lit, "path") != "--state" {
		t.Fatalf("expected path=--state, got %v", lit)
	}
	_, _, gotLit := e.Get(did, "--state", testutil.RunOpts{ExpectOK: true})
	if !bytes.Equal(gotLit, []byte("literal")) {
		t.Fatalf("got %q want literal", gotLit)
	}
	e.OK("preflight", did)
}

func TestContract_Idempotency(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	d := e.SetupDir(2, map[string][]byte{})
	did := testutil.Str(d, "id")
	a := e.PutOK(did, "f", []byte("one"), "k-1")
	b := e.PutOK(did, "f", []byte("one"), "k-1")
	if !testutil.Bool(b, "replayed") {
		t.Fatalf("expected replayed=true, got %v", b)
	}
	if testutil.Int64(a, "generation") != testutil.Int64(b, "generation") {
		t.Fatalf("generation mismatch: a=%v b=%v", a, b)
	}
	if testutil.Int64(e.DirStatus(did), "generation") != testutil.Int64(a, "generation") {
		t.Fatalf("dir status generation mismatch")
	}
	e.Err("idempotency_conflict", "put", did, "f", e.Write("f2", []byte("two")), "k-1")
	e.Err("idempotency_conflict", "put", did, "g", e.Write("f3", []byte("one")), "k-1")
	e.Err("invalid_argument", "put", did, "f", e.Write("f4", []byte("one")), "bad key")
}

func TestContract_GetOutputProtection(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	p0 := e.StorePath(testutil.StringSlice(d, "stores")[0])
	e.Err("unsafe_path", "get", did, "a.txt", filepath.Join(p0, "leak"))
	e.Err("unsafe_path", "put", did, "x", filepath.Join(p0, "okdisk-store.json"))
}

// --- PlacementTest (3 tests) ---

func TestPlacement_ExactRAndInsufficient(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	e.RegisterAll()
	doc := e.Err("insufficient_stores", "mkdir", "big", "4")
	if testutil.Int(doc, "stores_available") != 3 {
		t.Fatalf("expected stores_available=3, got %v", doc)
	}
	one := e.Mkdir("single", 1)
	if !containsStr(warningCodes(one), "no_redundancy") {
		t.Fatalf("expected no_redundancy warning, got %v", one)
	}
	three := e.Mkdir("three", 3)
	if !reflect.DeepEqual(sortedCopy(testutil.StringSlice(three, "stores")), sortedCopy(e.IDs)) {
		t.Fatalf("expected all 3 stores, got %v vs %v", three["stores"], e.IDs)
	}
	if !containsStr(warningCodes(three), "stores_share_filesystem") {
		t.Fatalf("expected stores_share_filesystem warning, got %v", three)
	}
	e.Err("exists", "mkdir", "three", "2")
	e.Err("invalid_argument", "mkdir", "x", "0")
	e.Err("invalid_argument", "mkdir", "x", "17")

	// with one store offline R=3 is impossible, nothing is created
	e.Hide(e.Paths[2])
	e.Err("insufficient_stores", "mkdir", "later", "3")
	for _, x := range testutil.Slice(e.OK("status"), "dirs") {
		if m, ok := x.(map[string]any); ok && testutil.Str(m, "name") == "later" {
			t.Fatalf("unexpected dir 'later' created")
		}
	}
}

func TestPlacement_PinnedStores(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	ids := e.RegisterAll()

	// the pinned stores are used, in the order given, where the automatic choice would differ
	one := e.OK("mkdir", "one", "1", ids[2])
	if !reflect.DeepEqual(testutil.StringSlice(one, "stores"), []string{ids[2]}) {
		t.Fatalf("expected pinned store %s, got %v", ids[2], one)
	}
	if !containsStr(warningCodes(one), "no_redundancy") {
		t.Fatalf("expected no_redundancy warning, got %v", one)
	}
	two := e.OK("mkdir", "two", "2", ids[2], ids[1])
	if !reflect.DeepEqual(testutil.StringSlice(two, "stores"), []string{ids[2], ids[1]}) {
		t.Fatalf("expected pinned stores [%s %s], got %v", ids[2], ids[1], two)
	}
	pinned := map[string][]string{testutil.Str(one, "id"): {ids[2]}, testutil.Str(two, "id"): {ids[2], ids[1]}}
	for did, want := range pinned {
		if got := testutil.StringSlice(e.DirStatus(did), "stores"); !reflect.DeepEqual(got, want) {
			t.Fatalf("status stores for %s: got %v want %v", did, got, want)
		}
		e.PutOK(did, "f.txt", []byte("F-"+did))
		for i, sid := range ids {
			held := pathExists(filepath.Join(e.Paths[i], "dirs", did))
			if held != containsStr(want, sid) {
				t.Fatalf("dir %s on store %s: held=%v, pinned to %v", did, sid, held, want)
			}
		}
		if code, g, data := e.Get(did, "f.txt", testutil.RunOpts{}); code != 0 || string(data) != "F-"+did {
			t.Fatalf("get from pinned dir %s: (%d, %q, %v)", did, code, data, g)
		}
	}
	if pathExists(e.ObjPath(e.Paths[0], testutil.SHA256Hex([]byte("F-"+testutil.Str(one, "id"))))) {
		t.Fatalf("payload of a directory pinned to %s landed on %s", ids[2], ids[0])
	}

	// refusals write nothing: stores and catalog stay byte-identical, no directory appears
	unknown := strings.Repeat("ab", 16)
	roots := append([]string{e.State}, e.Paths...)
	before := mustMultiSnapshot(t, roots)
	e.Err("invalid_argument", "mkdir", "x", "2", ids[0])
	e.Err("invalid_argument", "mkdir", "x", "1", ids[0], ids[1])
	e.Err("invalid_argument", "mkdir", "x", "2", ids[0], ids[1], ids[2])
	e.Err("invalid_argument", "mkdir", "x", "2", ids[0], ids[0])
	e.Err("invalid_argument", "mkdir", "x", "1", "not-a-store-id")
	e.Err("invalid_argument", "mkdir", "x", "1", strings.ToUpper(ids[0]))
	e.Err("not_found", "mkdir", "x", "1", unknown)
	e.Err("not_found", "mkdir", "x", "2", ids[0], unknown)
	assertEqualMultiSnapshots(t, mustMultiSnapshot(t, roots), before, "refused pinned mkdir wrote something")

	// an offline pinned store is refused, never replaced by an online one
	e.Hide(e.Paths[1])
	online := []string{e.State, e.Paths[0], e.Paths[2]}
	before = mustMultiSnapshot(t, online)
	e.Err("replica_unavailable", "mkdir", "x", "1", ids[1])
	e.Err("replica_unavailable", "mkdir", "x", "2", ids[0], ids[1])
	assertEqualMultiSnapshots(t, mustMultiSnapshot(t, online), before, "pinned mkdir with an offline store wrote something")
	e.Unhide(e.Paths[1])
	for _, x := range testutil.Slice(e.OK("status"), "dirs") {
		if m, ok := x.(map[string]any); ok && testutil.Str(m, "name") == "x" {
			t.Fatalf("a refused pinned mkdir created a directory: %v", m)
		}
	}

	// without ids the automatic choice is unchanged: least loaded first (loads are now 0, 1, 2)
	auto := e.Mkdir("auto", 2)
	if !reflect.DeepEqual(testutil.StringSlice(auto, "stores"), []string{ids[0], ids[1]}) {
		t.Fatalf("expected automatic placement [%s %s], got %v", ids[0], ids[1], auto)
	}
	doc := e.Err("insufficient_stores", "mkdir", "big", "4")
	if testutil.Int(doc, "stores_available") != 3 {
		t.Fatalf("expected stores_available=3, got %v", doc)
	}
	e.Err("exists", "mkdir", "one", "1", ids[0])

	// a store-only rebuild reproduces the pinned assignments
	cand, rb := e.Rebuild("cand-pinned.db", e.Paths, testutil.RunOpts{ExpectOK: true})
	if !testutil.Bool(rb, "complete") {
		t.Fatalf("expected complete=true, got %v", rb)
	}
	st2 := filepath.Join(e.Root, "st-pinned")
	e.OKState(st2, "promote", cand)
	for did, want := range pinned {
		if got := testutil.StringSlice(e.DirStatus(did, st2), "stores"); !reflect.DeepEqual(got, want) {
			t.Fatalf("rebuilt stores for %s: got %v want %v", did, got, want)
		}
		if !reflect.DeepEqual(e.OKState(st2, "list", did)["files"], e.OK("list", did)["files"]) {
			t.Fatalf("rebuilt files mismatch for %s", did)
		}
	}
	// the R=1 directory rebuilds from its pinned store alone, and not at all without it
	_, alone := e.Rebuild("cand-alone.db", []string{e.Paths[2]}, testutil.RunOpts{ExpectOK: true})
	_, without := e.Rebuild("cand-without.db", []string{e.Paths[0], e.Paths[1]}, testutil.RunOpts{ExpectOK: true})
	state := func(doc map[string]any) string {
		for _, x := range testutil.Slice(doc, "dirs") {
			if m, ok := x.(map[string]any); ok && testutil.Str(m, "id") == testutil.Str(one, "id") {
				return testutil.Str(m, "state")
			}
		}
		return ""
	}
	if state(alone) != "ok" || state(without) != "unavailable" {
		t.Fatalf("rebuild of the pinned R=1 directory: alone=%q without=%q", state(alone), state(without))
	}
}

func TestPlacement_StoreRegistrationProtections(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	e.RegisterAll()
	s0 := e.Paths[0]
	e.Err("exists", "register", s0) // already a store with marker

	nested := filepath.Join(s0, "nested")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	e.Err("unsafe_path", "register", nested) // inside a registered store
	if err := os.Remove(nested); err != nil {
		t.Fatalf("rmdir nested: %v", err)
	}

	e.Err("unsafe_path", "register", e.Root) // contains stores, not empty
	e.Err("unsafe_path", "register", "/")
	e.Err("unsafe_path", "register", e.State)

	nonempty := e.AddStoreDir("nonempty")
	if err := os.WriteFile(filepath.Join(nonempty, "file"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write nonempty/file: %v", err)
	}
	e.Err("unsafe_path", "register", nonempty)

	link := filepath.Join(e.Root, "link")
	if err := os.Symlink(e.AddStoreDir("target"), link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	e.Err("unsafe_path", "register", link)
	e.Err("invalid_path", "register", filepath.Join(e.Root, "missing"))

	// a skeleton-looking directory that already holds user data is not a fresh store
	for _, sub := range []string{"tmp", "objects", "dirs", "catalog"} {
		pre := e.AddStoreDir("pre-" + sub)
		if err := os.Mkdir(filepath.Join(pre, sub), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", sub, err)
		}
		if err := os.WriteFile(filepath.Join(pre, sub, "user-file"), []byte("precious"), 0o600); err != nil {
			t.Fatalf("write user-file: %v", err)
		}
		before := mustSnapshot(t, pre)
		e.Err("unsafe_path", "register", pre)
		assertEqualSnapshots(t, mustSnapshot(t, pre), before, "pre-"+sub+" must not change")
		if pathExists(filepath.Join(pre, "okdisk-store.json")) {
			t.Fatalf("marker unexpectedly written in %s", pre)
		}
	}
	if len(testutil.Slice(e.OK("status"), "stores")) != len(e.IDs) {
		t.Fatalf("unexpected store count")
	}

	// without a marker even an empty skeleton entry or a lock file means "not fresh"
	for _, tc := range []struct {
		name string
		make func(string) error
	}{
		{"empty-tmp", func(p string) error { return os.Mkdir(filepath.Join(p, "tmp"), 0o700) }},
		{"lockfile", func(p string) error { return os.WriteFile(filepath.Join(p, "okdisk-store.lock"), nil, 0o600) }},
	} {
		pre := e.AddStoreDir("pre-" + tc.name)
		if err := tc.make(pre); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		before := mustSnapshot(t, pre)
		e.Err("unsafe_path", "register", pre)
		assertEqualSnapshots(t, mustSnapshot(t, pre), before, "pre-"+tc.name+" must not change")
	}
	if len(testutil.Slice(e.OK("status"), "stores")) != len(e.IDs) {
		t.Fatalf("unexpected store count")
	}

	lost := e.AddStoreDir("with-lost-found")
	if err := os.Mkdir(filepath.Join(lost, "lost+found"), 0o700); err != nil {
		t.Fatalf("mkdir lost+found: %v", err)
	}
	_ = testutil.Str(e.OK("register", lost), "id")

	lnk := e.AddStoreDir("pre-link")
	if err := os.Symlink(e.Root, filepath.Join(lnk, "objects")); err != nil {
		t.Fatalf("symlink objects: %v", err)
	}
	e.Err("unsafe_path", "register", lnk)

	// an interrupted registration (marker written, catalog row not) is adopted on retry
	retry := e.AddStoreDir("retry")
	code, _ := e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "register_after_marker"}}, "register", retry)
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	doc := e.OK("register", retry)
	if !testutil.Bool(doc, "adopted") {
		t.Fatalf("expected adopted=true, got %v", doc)
	}
	if !testutil.Bool(findStoreByID(t, e.OK("status"), testutil.Str(doc, "id")), "online") {
		t.Fatalf("expected adopted store online")
	}

	// clone: a byte copy of a store is refused at registration ...
	clone := filepath.Join(e.Root, "clone")
	if err := testutil.CopyTree(s0, clone); err != nil {
		t.Fatalf("CopyTree clone: %v", err)
	}
	e.Err("exists", "register", clone)

	// ... and when swapped in at the original path (different root inode) it is unavailable
	d := e.Mkdir("d", 3)
	if err := os.Rename(s0, s0+".orig"); err != nil {
		t.Fatalf("rename s0: %v", err)
	}
	if err := testutil.CopyTree(s0+".orig", s0); err != nil {
		t.Fatalf("CopyTree s0: %v", err)
	}
	st := findStoreByPath(t, e.OK("status"), s0)
	if testutil.Bool(st, "online") {
		t.Fatalf("expected swapped store offline, got %v", st)
	}
	if testutil.Str(st, "reason") != "identity_changed" {
		t.Fatalf("expected reason=identity_changed, got %v", st)
	}
	e.Err("replica_unavailable", "put", testutil.Str(d, "id"), "x", e.Write("x", []byte("x")))
}

// --- UnregisterTest (3 tests) ---

func TestUnregister_RemoveOfflineUnusedStoreAndInvalidateCleanupPlansAtomically(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	ids := e.RegisterAll()
	removed, keep, other := ids[0], ids[1], ids[2]
	applied := testutil.Str(e.OK("cleanup-plan"), "plan_id")
	e.OK("cleanup-apply", applied)
	plan := testutil.Str(e.OK("cleanup-plan"), "plan_id")
	e.Run(testutil.RunOpts{ExpectErr: "io_error", ExtraEnv: map[string]string{"OKDISK_FAIL": "db_commit"}}, "unregister", removed)

	path := e.Paths[0]
	db := mustOpenSQLite(t, filepath.Join(e.State, "okdisk.db"))
	defer db.Close()

	rows := mustQuery(t, db, "SELECT store_id FROM stores WHERE path=?", path)
	if len(rows) != 1 || rows[0][0] != removed {
		t.Fatalf("expected (%s), got %v", removed, rows)
	}
	rows = mustQuery(t, db, "SELECT state FROM cleanup_plans WHERE id=?", plan)
	if len(rows) != 1 || rows[0][0] != "planned" {
		t.Fatalf("expected (planned), got %v", rows)
	}

	before := mustSnapshot(t, path)
	offline := e.Hide(path)
	if testutil.Str(e.OK("unregister", removed), "id") != removed {
		t.Fatalf("unregister id mismatch")
	}
	rows = mustQuery(t, db, "SELECT store_id FROM stores WHERE path=?", path)
	if len(rows) != 0 {
		t.Fatalf("expected empty rows, got %v", rows)
	}
	rows = mustQuery(t, db, "SELECT id FROM cleanup_plans")
	if len(rows) != 1 || rows[0][0] != applied {
		t.Fatalf("expected [(%s)], got %v", applied, rows)
	}
	_ = db.Close()

	assertEqualSnapshots(t, mustSnapshot(t, offline), before, "offline store must be untouched")
	gotIDs := make(map[string]bool)
	for _, x := range testutil.Slice(e.OK("status"), "stores") {
		gotIDs[testutil.Str(x.(map[string]any), "id")] = true
	}
	if !reflect.DeepEqual(gotIDs, map[string]bool{keep: true, other: true}) {
		t.Fatalf("stores mismatch: got %v", gotIDs)
	}
	e.Err("not_found", "unregister", removed)
	e.Unhide(path)
	if testutil.Str(e.OK("register", path), "id") != removed {
		t.Fatalf("re-register id mismatch")
	}
	e.Err("plan_invalid", "cleanup-apply", plan)
}

func TestUnregister_RefusesLiveTrashedAndTransitionalReplicasThenPreservesHistory(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	stores := testutil.StringSlice(d, "stores")
	old, keep := stores[0], stores[1]
	var newStore string
	for _, s := range e.IDs {
		if s != old && s != keep {
			newStore = s
			break
		}
	}
	e.Err("conflict", "unregister", old)
	trashed := testutil.Str(e.OK("dir-delete", did), "trash_id")
	e.Err("conflict", "unregister", old)
	e.OK("trash-restore", trashed)

	code, _ := e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "rebalance_after_freeze"}}, "rebalance", did, old, newStore)
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	e.Err("conflict", "unregister", newStore)
	e.Err("conflict", "unregister", keep)

	e.OK("rebalance", did, old, newStore)
	path := e.StorePath(old)
	before := mustSnapshot(t, path)
	e.OK("unregister", old)
	assertEqualSnapshots(t, mustSnapshot(t, path), before, "unregistered store untouched")
	_, _, gotA := e.Get(did, "a.txt", testutil.RunOpts{ExpectOK: true})
	if !bytes.Equal(gotA, []byte("alpha\n")) {
		t.Fatalf("got %q", gotA)
	}
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy")
	}
	e.OK("cleanup-plan")

	db := mustOpenSQLite(t, filepath.Join(e.State, "okdisk.db"))
	defer db.Close()
	rows := mustQuery(t, db, "SELECT store_id FROM retired")
	if len(rows) != 1 || rows[0][0] != old {
		t.Fatalf("expected retired=[(old)], got %v", rows)
	}
	rows = mustQuery(t, db, "SELECT phase FROM transitions")
	if len(rows) != 1 || rows[0][0] != "done" {
		t.Fatalf("expected transitions=[(done)], got %v", rows)
	}
}

func TestUnregister_RefusesPendingDirectoryCreationWithoutMembers(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	stores := e.RegisterAll()
	code, _ := e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "after_pending"}}, "mkdir", "pending", "3")
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	e.Err("in_doubt", "unregister", stores[0])
	var got []string
	for _, x := range testutil.Slice(e.OK("status"), "stores") {
		got = append(got, testutil.Str(x.(map[string]any), "id"))
	}
	if !reflect.DeepEqual(got, stores) {
		t.Fatalf("stores mismatch: got %v want %v", got, stores)
	}
}

// --- FailClosedTest (4 tests) ---

func TestFailClosed_MissingStoreRefusesWriteWithoutFallback(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	stores := testutil.StringSlice(d, "stores")
	m0 := e.StorePath(stores[0])
	m1 := e.StorePath(stores[1])
	var spare string
	for _, p := range e.Paths {
		if p != m0 && p != m1 {
			spare = p
			break
		}
	}
	beforeSpare := mustSnapshot(t, spare)
	beforeM0 := mustSnapshot(t, m0)
	gen := testutil.Int64(e.DirStatus(did), "generation")

	e.Hide(m1)
	e.Err("replica_unavailable", "put", did, "new.txt", e.Write("n", []byte("new")))
	e.Err("replica_unavailable", "delete", did, "a.txt")
	e.Err("replica_unavailable", "preflight", did)
	assertEqualSnapshots(t, mustSnapshot(t, spare), beforeSpare, "no fallback writes to unassigned stores")
	assertEqualSnapshots(t, mustSnapshot(t, m0), beforeM0, "surviving member untouched by refused writes")
	if testutil.Int64(e.DirStatus(did), "generation") != gen {
		t.Fatalf("generation changed")
	}

	// reads still work from the surviving member and are reported degraded
	code, g, data := e.Get(did, "a.txt", testutil.RunOpts{})
	if code != 0 || !bytes.Equal(data, []byte("alpha\n")) {
		t.Fatalf("expected (0, alpha\\n), got (%d, %q, %v)", code, data, g)
	}
	if !testutil.Bool(g, "degraded") {
		t.Fatalf("expected degraded=true, got %v", g)
	}
	var failedStores []string
	for _, f := range testutil.Slice(g, "failed_replicas") {
		failedStores = append(failedStores, testutil.Str(f.(map[string]any), "store"))
	}
	if !reflect.DeepEqual(failedStores, []string{stores[1]}) {
		t.Fatalf("failed_replicas mismatch: got %v want [%s]", failedStores, stores[1])
	}
}

func TestFailClosed_EmptyMountpointIsNeverWritten(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	p1 := e.StorePath(testutil.StringSlice(d, "stores")[1])
	e.Hide(p1)
	if err := os.Mkdir(p1, 0o700); err != nil {
		t.Fatalf("mkdir bare mountpoint: %v", err)
	}
	e.Err("replica_unavailable", "put", did, "n", e.Write("n", []byte("n")))
	st := findStoreByPath(t, e.OK("status"), p1)
	if testutil.Str(st, "reason") != "marker_missing" {
		t.Fatalf("expected marker_missing, got %v", st)
	}
	e.OK("check")
	e.Run(testutil.RunOpts{}, "repair", did)
	entries, err := os.ReadDir(p1)
	if err != nil {
		t.Fatalf("readdir %s: %v", p1, err)
	}
	if len(entries) != 0 {
		t.Fatalf("nothing may be written into an unmarked directory, got %d entries", len(entries))
	}
}

func TestFailClosed_InjectedStoreFailureMakesNothingVisible(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	stores := testutil.StringSlice(d, "stores")
	gen := testutil.Int64(e.DirStatus(did), "generation")
	for _, point := range []string{"object_write", "store_write"} {
		e.Run(testutil.RunOpts{ExpectErr: "replica_unavailable", ExtraEnv: map[string]string{"OKDISK_FAIL": point + ":2"}},
			"put", did, "f-"+point, e.Write("f", []byte("data")))
	}
	e.Run(testutil.RunOpts{ExpectErr: "replica_unavailable", ExtraEnv: map[string]string{"OKDISK_FAIL_STORE": stores[1]}},
		"put", did, "g", e.Write("g", []byte("g")))
	st := e.DirStatus(did)
	if testutil.Int64(st, "generation") != gen {
		t.Fatalf("generation changed: got %v want %d", st["generation"], gen)
	}
	if testutil.Str(st, "state") != "ok" {
		t.Fatalf("expected state=ok, got %v", st)
	}
	if fileSetFromList(e.OK("list", did))["g"] {
		t.Fatalf("file 'g' should not be visible")
	}
	e.PutOK(did, "g", []byte("g"))
}

func TestFailClosed_CompetingWritersAndClonedCatalog(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")

	// Start holder with OKDISK_TEST_HOLD_LOCK_MS=2500
	cmd := exec.Command(e.CLI, "--state", e.State, "put", did, "slow", e.Write("slow", []byte("s")))
	var envList []string
	for _, kv := range os.Environ() {
		if k, _, ok := strings.Cut(kv, "="); ok {
			switch k {
			case "OKDISK_CRASH", "OKDISK_FAIL", "OKDISK_FAIL_STORE", "OKDISK_TEST_HOLD_LOCK_MS":
				continue
			}
		}
		envList = append(envList, kv)
	}
	envList = append(envList, "OKDISK_TEST_HOLD_LOCK_MS=2500")
	cmd.Env = envList
	var holderOut bytes.Buffer
	cmd.Stdout = &holderOut
	if err := cmd.Start(); err != nil {
		t.Fatalf("start holder: %v", err)
	}

	time.Sleep(600 * time.Millisecond)
	e.Run(testutil.RunOpts{
		ExpectErr: "locked",
		ExtraEnv:  map[string]string{"OKDISK_LOCK_TIMEOUT_MS": "200"},
	}, "put", did, "fast", e.Write("fast", []byte("f")))

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("holder failed: %v (out=%q)", err, holderOut.String())
		}
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("holder timed out")
	}
	var holderDoc map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(holderOut.Bytes()), &holderDoc); err != nil {
		t.Fatalf("holder json: %v (%q)", err, holderOut.String())
	}
	if !testutil.Bool(holderDoc, "ok") {
		t.Fatalf("expected holder ok=true, got %v", holderDoc)
	}

	// a copied state directory is a second writer for the same stores: fences stop it
	cloneState := filepath.Join(e.Root, "state-clone")
	if err := testutil.CopyTree(e.State, cloneState); err != nil {
		t.Fatalf("CopyTree state-clone: %v", err)
	}
	e.PutOK(did, "x", []byte("from original"))
	doc := e.ErrState(cloneState, "conflict", "put", did, "y", e.Write("y", []byte("from clone")))
	if !strings.Contains(testutil.Str(doc, "message"), "generation") {
		t.Fatalf("expected 'generation' in conflict message, got %v", doc)
	}
	_, _, data := e.Get(did, "x", testutil.RunOpts{ExpectOK: true})
	if !bytes.Equal(data, []byte("from original")) {
		t.Fatalf("got %q want 'from original'", data)
	}
}

// --- ReadRepairTest (3 tests) ---

func TestReadRepair_VerifiedDegradedReadCheckAndRepair(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	stores := testutil.StringSlice(d, "stores")
	p0 := e.StorePath(stores[0])
	e.Corrupt(e.ObjPath(p0, testutil.SHA256Hex([]byte("alpha\n"))))

	code, g, data := e.Get(did, "a.txt", testutil.RunOpts{})
	if code != 0 || !bytes.Equal(data, []byte("alpha\n")) {
		t.Fatalf("degraded get failed: rc=%d data=%q doc=%v", code, data, g)
	}
	if !testutil.Bool(g, "degraded") {
		t.Fatalf("expected degraded=true, got %v", g)
	}
	failed := testutil.Slice(g, "failed_replicas")
	if len(failed) == 0 || testutil.Str(failed[0].(map[string]any), "reason") != "hash_mismatch" {
		t.Fatalf("expected hash_mismatch, got %v", g)
	}

	// check is read-only and reports the problem
	roots := append(append([]string(nil), e.Paths...), e.State)
	before := mustMultiSnapshot(t, roots)
	ch := e.OK("check")
	after := mustMultiSnapshot(t, roots)
	assertEqualMultiSnapshots(t, after, before, "check must not modify stores or state")
	if testutil.Bool(ch, "healthy") {
		t.Fatalf("expected healthy=false, got %v", ch)
	}
	dirCheck := testutil.Slice(ch, "dirs")[0].(map[string]any)
	var mem map[string]any
	for _, x := range testutil.Slice(dirCheck, "members") {
		m := x.(map[string]any)
		if testutil.Str(m, "store") == stores[0] {
			mem = m
			break
		}
	}
	if testutil.Int(mem, "corrupt_objects") != 1 {
		t.Fatalf("expected corrupt_objects=1, got %v", mem)
	}

	// all copies corrupt -> unavailable, never wrong bytes
	p1 := e.StorePath(stores[1])
	e.Corrupt(e.ObjPath(p1, testutil.SHA256Hex([]byte("alpha\n"))))
	out := filepath.Join(e.Root, "never")
	e.Err("replica_unavailable", "get", did, "a.txt", out)
	if pathExists(out) {
		t.Fatalf("output file must not exist on failed get")
	}
	rep := e.OK("repair", did)
	if testutil.Bool(rep, "complete") {
		t.Fatalf("expected complete=false (no verified source for a.txt), got %v", rep)
	}

	// restore one good copy, repair the other from it
	e.PutOK(did, "restore", []byte("alpha\n")) // re-ingest quarantines the corrupt objects
	rep = e.OK("repair", did)
	if !testutil.Bool(rep, "complete") {
		t.Fatalf("expected complete=true, got %v", rep)
	}
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy=true")
	}
	_, _, got := e.Get(did, "a.txt", testutil.RunOpts{ExpectOK: true})
	if !bytes.Equal(got, []byte("alpha\n")) {
		t.Fatalf("got %q want alpha\\n", got)
	}
}

func TestReadRepair_RepairMissingHistoryAndObjects(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	p1 := e.StorePath(testutil.StringSlice(d, "stores")[1])
	if err := os.RemoveAll(filepath.Join(p1, "dirs", did)); err != nil {
		t.Fatalf("remove dirs/%s: %v", did, err)
	}
	objRoot := filepath.Join(p1, "objects")
	subs, err := os.ReadDir(objRoot)
	if err != nil {
		t.Fatalf("readdir objects: %v", err)
	}
	for _, sub := range subs {
		full := filepath.Join(objRoot, sub.Name())
		files, err := os.ReadDir(full)
		if err != nil {
			t.Fatalf("readdir %s: %v", full, err)
		}
		for _, f := range files {
			if err := os.Remove(filepath.Join(full, f.Name())); err != nil {
				t.Fatalf("remove object: %v", err)
			}
		}
	}

	e.Err("replica_stale", "put", did, "x", e.Write("x", []byte("x")))
	if testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected unhealthy")
	}
	rep := e.OK("repair", did)
	if !testutil.Bool(rep, "complete") {
		t.Fatalf("expected complete=true, got %v", rep)
	}
	if testutil.Int(rep, "records_copied") <= 0 {
		t.Fatalf("expected records_copied>0, got %v", rep)
	}
	if testutil.Int(rep, "objects_copied") <= 0 {
		t.Fatalf("expected objects_copied>0, got %v", rep)
	}
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy=true")
	}
	e.PutOK(did, "x", []byte("x"))
}

func TestReadRepair_RolledBackStoreCannotResurrectTombstone(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	stores := testutil.StringSlice(d, "stores")
	p0 := e.StorePath(stores[0])
	p1 := e.StorePath(stores[1])
	snap := filepath.Join(e.Root, "snapshot")
	if err := testutil.CopyTree(p1, snap); err != nil {
		t.Fatalf("CopyTree snapshot: %v", err)
	}
	e.OK("delete", did, "a.txt")

	// restore the store from an old snapshot in place (same root inode)
	if err := testutil.RestoreDirContents(p1, snap); err != nil {
		t.Fatalf("RestoreDirContents: %v", err)
	}
	e.Err("replica_stale", "put", did, "z", e.Write("z", []byte("z")))
	if rc, _, _ := e.Get(did, "a.txt", testutil.RunOpts{}); rc != 3 {
		t.Fatalf("expected rc=3 for deleted a.txt, got %d", rc)
	}

	// rebuild from the stale store and the current one: the tombstone wins (higher generation)
	_, doc := e.Rebuild("cand-ts.db", []string{p0, p1}, testutil.RunOpts{ExpectOK: true})
	dd := testutil.Slice(doc, "dirs")[0].(map[string]any)
	if testutil.Str(dd, "state") != "needs_repair" {
		t.Fatalf("expected state=needs_repair, got %v", dd)
	}
	if testutil.Bool(dd, "latest_unknown") {
		t.Fatalf("expected latest_unknown=false, got %v", dd)
	}
	e.OK("repair", did)
	e.PutOK(did, "z", []byte("z"))
	if rc, _, _ := e.Get(did, "a.txt", testutil.RunOpts{}); rc != 3 {
		t.Fatalf("expected rc=3 for deleted a.txt after repair, got %d", rc)
	}
}

// --- CrashTest (4 tests) ---

func TestCrash_CrashBeforeDecisionLeavesNothingVisible(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	gen := testutil.Int64(e.DirStatus(did), "generation")
	for _, point := range []string{"after_objects", "after_prepare"} {
		code, _ := e.Put(did, "c-"+point, []byte("crash"), "key-"+point, testutil.RunOpts{
			ExtraEnv: map[string]string{"OKDISK_CRASH": point},
		})
		if code != testutil.CrashExit {
			t.Fatalf("%s: expected crash exit 86, got %d", point, code)
		}
		st := e.DirStatus(did)
		if testutil.Int64(st, "generation") != gen || testutil.Str(st, "state") != "ok" {
			t.Fatalf("%s: unexpected status %v", point, st)
		}
		if rc, _, _ := e.Get(did, "c-"+point, testutil.RunOpts{}); rc != 3 {
			t.Fatalf("%s: expected rc=3, got %d", point, rc)
		}
		// retry with the same key commits exactly once
		doc := e.PutOK(did, "c-"+point, []byte("crash"), "key-"+point)
		gen++
		if testutil.Int64(doc, "generation") != gen {
			t.Fatalf("%s: expected gen %d, got %v", point, gen, doc)
		}
	}

	// register/mkdir crash
	code, _ := e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "after_commit_store"}}, "mkdir", "crashy", "2")
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	var crashy map[string]any
	for _, x := range testutil.Slice(e.OK("status"), "dirs") {
		m := x.(map[string]any)
		if testutil.Str(m, "name") == "crashy" {
			crashy = m
			break
		}
	}
	if crashy == nil || testutil.Str(crashy, "state") != "in_doubt" {
		t.Fatalf("expected crashy in_doubt, got %v", crashy)
	}
	e.OK("repair", testutil.Str(crashy, "id"))
	e.PutOK(testutil.Str(crashy, "id"), "f", []byte("f"))
}

func TestCrash_CrashAfterDecisionIsInDoubtThenRollsForward(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	points := []string{"after_pending", "after_commit_store", "after_commit_store:2", "before_finalize"}
	for i, point := range points {
		gen := testutil.Int64(e.DirStatus(did), "generation")
		key := fmt.Sprintf("idem-%d", i)
		data := []byte(fmt.Sprintf("payload %d", i))
		path := fmt.Sprintf("p%d", i)

		code, _ := e.Put(did, path, data, key, testutil.RunOpts{
			ExtraEnv: map[string]string{"OKDISK_CRASH": point},
		})
		if code != testutil.CrashExit {
			t.Fatalf("%s: expected crash exit 86, got %d", point, code)
		}
		st := e.DirStatus(did)
		if testutil.Str(st, "state") != "in_doubt" {
			t.Fatalf("%s: expected in_doubt, got %v", point, st)
		}
		if testutil.Bool(st, "writable") {
			t.Fatalf("%s: expected writable=false, got %v", point, st)
		}
		doc := e.Err("in_doubt", "put", did, path, e.Write("r", data), key)
		if !testutil.HasKey(doc, "txid") {
			t.Fatalf("%s: expected txid in error doc %v", point, doc)
		}
		e.Err("in_doubt", "delete", did, "a.txt")
		e.Err("in_doubt", "preflight", did)

		// reads of committed data keep working while in doubt
		_, _, gotA := e.Get(did, "a.txt", testutil.RunOpts{ExpectOK: true})
		if !bytes.Equal(gotA, []byte("alpha\n")) {
			t.Fatalf("%s: got %q want alpha\\n", point, gotA)
		}

		rep := e.OK("repair", did)
		if !testutil.Bool(rep, "resolved_in_doubt") {
			t.Fatalf("%s: expected resolved_in_doubt=true, got %v", point, rep)
		}
		st = e.DirStatus(did)
		if testutil.Str(st, "state") != "ok" || testutil.Int64(st, "generation") != gen+1 {
			t.Fatalf("%s: expected (ok, %d), got %v", point, gen+1, st)
		}
		again := e.PutOK(did, path, data, key)
		if !testutil.Bool(again, "replayed") {
			t.Fatalf("%s: expected replayed=true, got %v", point, again)
		}
		if testutil.Int64(again, "generation") != gen+1 {
			t.Fatalf("%s: no second generation on retry: got %v want %d", point, again, gen+1)
		}
		_, _, gotP := e.Get(did, path, testutil.RunOpts{ExpectOK: true})
		if !bytes.Equal(gotP, data) {
			t.Fatalf("%s: payload mismatch", point)
		}
	}
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy")
	}
}

func TestCrash_InDoubtWithMemberMissingStaysInDoubt(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	code, _ := e.Put(did, "q", []byte("q"), "", testutil.RunOpts{
		ExtraEnv: map[string]string{"OKDISK_CRASH": "after_commit_store"},
	})
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	p1 := e.StorePath(testutil.StringSlice(d, "stores")[1])
	e.Hide(p1)
	e.Err("in_doubt", "repair", did)
	if testutil.Str(e.DirStatus(did), "state") != "in_doubt" {
		t.Fatalf("expected in_doubt")
	}
	e.Unhide(p1)
	e.OK("repair", did)
	_, _, got := e.Get(did, "q", testutil.RunOpts{ExpectOK: true})
	if !bytes.Equal(got, []byte("q")) {
		t.Fatalf("got %q want q", got)
	}
}

func TestCrash_DBCommitFailureAfterPublicationReportsInDoubt(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	_, doc := e.Run(testutil.RunOpts{
		ExpectErr: "in_doubt",
		ExtraEnv:  map[string]string{"OKDISK_FAIL": "db_commit:2"},
	}, "put", did, "w", e.Write("w", []byte("w")), "kw")
	if !testutil.HasKey(doc, "txid") {
		t.Fatalf("expected txid in %v", doc)
	}
	e.OK("repair", did)
	again := e.PutOK(did, "w", []byte("w"), "kw")
	if !testutil.Bool(again, "replayed") {
		t.Fatalf("expected replayed=true, got %v", again)
	}
}

// --- RebalanceTest (7 tests) ---

func TestRebalance_WithOldPresent(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	e.AddStoreDir("s3")
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	stores := testutil.StringSlice(d, "stores")
	old, keep := stores[0], stores[1]
	var newStore string
	for _, s := range e.IDs {
		if s != old && s != keep {
			newStore = s
			break
		}
	}

	doc := e.OK("rebalance", did, old, newStore)
	if !testutil.Bool(doc, "old_store_fenced") {
		t.Fatalf("expected old_store_fenced=true, got %v", doc)
	}
	if !reflect.DeepEqual(sortedCopy(testutil.StringSlice(doc, "stores")), sortedCopy([]string{keep, newStore})) {
		t.Fatalf("stores mismatch: %v", doc)
	}
	st := e.DirStatus(did)
	if testutil.Int(st, "epoch") != 2 {
		t.Fatalf("expected epoch=2, got %v", st)
	}
	_, _, gotB := e.Get(did, "bin/b.dat", testutil.RunOpts{ExpectOK: true})
	if !bytes.Equal(gotB, binPattern(9)) {
		t.Fatalf("bin/b.dat mismatch")
	}
	e.PutOK(did, "after", []byte("after"))
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy")
	}
	po := e.StorePath(old)
	if !pathExists(filepath.Join(po, "dirs", did, "retired.json")) {
		t.Fatalf("expected retired.json on old store")
	}

	// rebuilding from the retired store alone can never claim the latest state
	_, rb := e.Rebuild("cand-old.db", []string{po}, testutil.RunOpts{ExpectOK: true})
	rd := testutil.Slice(rb, "dirs")[0].(map[string]any)
	if testutil.Str(rd, "state") != "partial" || !testutil.Bool(rd, "latest_unknown") {
		t.Fatalf("expected partial + latest_unknown, got %v", rd)
	}
}

func TestRebalance_ReplaceMissingStoreAndReconnectRetired(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	e.AddStoreDir("s3")
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	stores := testutil.StringSlice(d, "stores")
	old, keep := stores[0], stores[1]
	var newStore string
	for _, s := range e.IDs {
		if s != old && s != keep {
			newStore = s
			break
		}
	}
	po := e.StorePath(old)
	e.Hide(po)
	doc := e.OK("rebalance", did, old, newStore)
	if testutil.Bool(doc, "old_store_fenced") {
		t.Fatalf("expected old_store_fenced=false, got %v", doc)
	}
	e.OK("delete", did, "a.txt")
	e.PutOK(did, "c.txt", []byte("c"))
	e.Unhide(po)

	// the returning store must not resurrect a.txt
	if rc, _, _ := e.Get(did, "a.txt", testutil.RunOpts{}); rc != 3 {
		t.Fatalf("expected rc=3 for deleted a.txt, got %d", rc)
	}
	ch := e.OK("check")
	if testutil.Bool(ch, "healthy") {
		t.Fatalf("expected unhealthy before fencing returned retired store")
	}
	dirCh := testutil.Slice(ch, "dirs")[0].(map[string]any)
	ret0 := testutil.Slice(dirCh, "retired")[0].(map[string]any)
	if testutil.Bool(ret0, "fenced") {
		t.Fatalf("expected retired[0].fenced=false, got %v", ret0)
	}
	rep := e.OK("repair", did)
	if testutil.Int(rep, "retired_fenced") != 1 {
		t.Fatalf("expected retired_fenced=1, got %v", rep)
	}
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy")
	}

	// rebuild from the retired store alone: read-only, latest unknown
	_, rb := e.Rebuild("cand-retired.db", []string{po}, testutil.RunOpts{ExpectOK: true})
	if testutil.Str(testutil.Slice(rb, "dirs")[0].(map[string]any), "state") != "partial" {
		t.Fatalf("expected partial, got %v", rb)
	}

	// rebuild from everything: a.txt stays deleted, retired store is just history
	allPaths := make([]string, len(e.IDs))
	for i, s := range e.IDs {
		allPaths[i] = e.StorePath(s)
	}
	cand2, rb2 := e.Rebuild("cand-all.db", allPaths, testutil.RunOpts{ExpectOK: true})
	if !testutil.Bool(rb2, "complete") {
		t.Fatalf("expected complete=true, got %v", rb2)
	}
	newstate := filepath.Join(e.Root, "state2")
	e.OKState(newstate, "promote", cand2)
	if rc, _, _ := e.Get(did, "a.txt", testutil.RunOpts{State: &newstate}); rc != 3 {
		t.Fatalf("expected rc=3 for a.txt in promoted state, got %d", rc)
	}
	_, _, gotC := e.Get(did, "c.txt", testutil.RunOpts{State: &newstate, ExpectOK: true})
	if !bytes.Equal(gotC, []byte("c")) {
		t.Fatalf("got %q want c", gotC)
	}
	e.Put(did, "d.txt", []byte("d"), "", testutil.RunOpts{State: &newstate, ExpectOK: true})
}

func TestRebalance_Refusals(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	e.AddStoreDir("s3")
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	stores := testutil.StringSlice(d, "stores")
	old, keep := stores[0], stores[1]
	var newStore string
	for _, s := range e.IDs {
		if s != old && s != keep {
			newStore = s
			break
		}
	}
	e.Err("invalid_argument", "rebalance", did, newStore, old) // new store already assigned
	e.Err("invalid_argument", "rebalance", did, old, old)
	e.Err("not_found", "rebalance", did, old, strings.Repeat("f", 32))

	// survivor missing -> unprovable, nothing frozen
	keepPath := e.StorePath(keep)
	e.Hide(keepPath)
	e.Err("unprovable", "rebalance", did, old, newStore)
	e.Unhide(keepPath)
	if testutil.Str(e.DirStatus(did), "state") != "ok" {
		t.Fatalf("expected state=ok after unprovable refusal")
	}

	// R=1 with its only replica missing cannot be replaced
	single := e.Mkdir("single", 1)
	only := testutil.StringSlice(single, "stores")[0]
	var other string
	for _, s := range e.IDs {
		if s != only {
			other = s
			break
		}
	}
	e.Hide(e.StorePath(only))
	e.Err("unprovable", "rebalance", testutil.Str(single, "id"), only, other)
}

func TestRebalance_InterruptedRebalanceResumes(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	e.AddStoreDir("s3")
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	stores := testutil.StringSlice(d, "stores")
	old, keep := stores[0], stores[1]
	var newStore string
	for _, s := range e.IDs {
		if s != old && s != keep {
			newStore = s
			break
		}
	}
	points := []string{
		"rebalance_after_freeze",
		"rebalance_after_stage",
		"rebalance_after_decision",
		"after_commit_store",
		"rebalance_after_publish",
	}
	for _, point := range points {
		code, _ := e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": point}}, "rebalance", did, old, newStore)
		if code != testutil.CrashExit {
			t.Fatalf("%s: expected crash exit 86, got %d", point, code)
		}
		st := e.DirStatus(did)
		if testutil.Bool(st, "writable") {
			t.Fatalf("%s: expected writable=false, got %v", point, st)
		}
		e.Run(testutil.RunOpts{}, "put", did, "blocked", e.Write("b", []byte("b")))
		_, _, gotA := e.Get(did, "a.txt", testutil.RunOpts{ExpectOK: true})
		if !bytes.Equal(gotA, []byte("alpha\n")) {
			t.Fatalf("%s: got %q want alpha\\n", point, gotA)
		}
		doc := e.OK("rebalance", did, old, newStore)
		if !reflect.DeepEqual(sortedCopy(testutil.StringSlice(doc, "stores")), sortedCopy([]string{keep, newStore})) {
			t.Fatalf("%s: stores mismatch: %v", point, doc)
		}
		if testutil.Str(e.DirStatus(did), "state") != "ok" {
			t.Fatalf("%s: expected state=ok", point)
		}
		e.PutOK(did, "after-"+point, []byte("x"))
		if !testutil.Bool(e.OK("check"), "healthy") {
			t.Fatalf("%s: expected healthy", point)
		}
		old, newStore = newStore, old // move back and forth
	}
}

func TestRebalance_SingleReplicaRebalanceAndFenceEvidence(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	e.AddStoreDir("s3")
	e.RegisterAll()
	d := e.Mkdir("one", 1)
	did := testutil.Str(d, "id")
	e.PutOK(did, "f", []byte("only copy"))
	old := testutil.StringSlice(d, "stores")[0]
	var newStore string
	for _, s := range e.IDs {
		if s != old {
			newStore = s
			break
		}
	}
	po, pn := e.StorePath(old), e.StorePath(newStore)

	// crash after the cutover decision, before anything is published: the freeze on the only
	// replica is the evidence that a newer generation may exist elsewhere
	code, _ := e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "rebalance_after_decision"}}, "rebalance", did, old, newStore)
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	_, rb := e.Rebuild("c1.db", []string{po}, testutil.RunOpts{ExpectOK: true})
	if testutil.Str(testutil.Slice(rb, "dirs")[0].(map[string]any), "state") != "partial" {
		t.Fatalf("expected partial, got %v", rb)
	}
	_, rb = e.Rebuild("c1b.db", []string{po, pn}, testutil.RunOpts{ExpectOK: true})
	if testutil.Str(testutil.Slice(rb, "dirs")[0].(map[string]any), "state") != "ok" {
		t.Fatalf("expected ok, got %v", rb)
	}

	// crash after the new store received the assignment (the old one got it first)
	code, _ = e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "after_commit_store"}}, "rebalance", did, old, newStore)
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	_, rb = e.Rebuild("c2.db", []string{po}, testutil.RunOpts{ExpectOK: true})
	if testutil.Str(testutil.Slice(rb, "dirs")[0].(map[string]any), "state") != "partial" {
		t.Fatalf("old replica alone must not claim the head: %v", rb)
	}
	_, rb = e.Rebuild("c3.db", []string{pn}, testutil.RunOpts{ExpectOK: true})
	if testutil.Str(testutil.Slice(rb, "dirs")[0].(map[string]any), "state") != "ok" {
		t.Fatalf("expected ok, got %v", rb)
	}

	doc := e.OK("rebalance", did, old, newStore)
	if !reflect.DeepEqual(testutil.StringSlice(doc, "stores"), []string{newStore}) {
		t.Fatalf("expected stores=[%s], got %v", newStore, doc)
	}
	if !testutil.Bool(doc, "old_store_fenced") {
		t.Fatalf("expected old_store_fenced=true, got %v", doc)
	}
	_, _, got := e.Get(did, "f", testutil.RunOpts{ExpectOK: true})
	if !bytes.Equal(got, []byte("only copy")) {
		t.Fatalf("got %q want 'only copy'", got)
	}
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy")
	}
}

func TestRebalance_StaleSingleReplicaCandidateNotPromotedAfterFreeze(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	e.AddStoreDir("s3")
	e.RegisterAll()
	d := e.Mkdir("one", 1)
	did := testutil.Str(d, "id")
	e.PutOK(did, "f", []byte("v1"))
	old := testutil.StringSlice(d, "stores")[0]
	var newStore string
	for _, s := range e.IDs {
		if s != old {
			newStore = s
			break
		}
	}
	po := e.StorePath(old)
	cand, rb := e.Rebuild("c-before.db", []string{po}, testutil.RunOpts{ExpectOK: true})
	if testutil.Str(testutil.Slice(rb, "dirs")[0].(map[string]any), "state") != "ok" {
		t.Fatalf("expected ok, got %v", rb)
	}
	code, _ := e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "rebalance_after_freeze"}}, "rebalance", did, old, newStore)
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	e.ErrState(filepath.Join(e.Root, "fresh"), "candidate_invalid", "promote", cand)
}

func TestRebalance_PreCutoverTransitionCanBeRedirected(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	e.AddStoreDir("s3")
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	stores := testutil.StringSlice(d, "stores")
	old, keep := stores[0], stores[1]
	var spare []string
	for _, s := range e.IDs {
		if s != old && s != keep {
			spare = append(spare, s)
		}
	}
	code, _ := e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "rebalance_after_stage"}}, "rebalance", did, old, spare[0])
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	e.Err("frozen", "put", did, "x", e.Write("x", []byte("x")))
	doc := e.OK("rebalance", did, old, spare[1])
	if !containsStr(warningCodes(doc), "transition_aborted") {
		t.Fatalf("expected transition_aborted warning, got %v", doc)
	}
	if !containsStr(testutil.StringSlice(doc, "stores"), spare[1]) {
		t.Fatalf("expected %s in stores, got %v", spare[1], doc)
	}
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy")
	}
}

// --- RebuildTest (5 tests) ---

func TestRebuild_EverySubsetAndOrder(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	e.AddStoreDir("s3")
	ids := e.RegisterAll()
	r2 := e.Mkdir("two", 2)
	r3 := e.Mkdir("three", 3)
	dirs := []map[string]any{r2, r3}
	for _, d := range dirs {
		did := testutil.Str(d, "id")
		e.PutOK(did, "f.txt", []byte("F-"+testutil.Str(d, "name")))
		e.PutOK(did, "g.txt", []byte("G"))
		e.OK("delete", did, "g.txt")
	}
	live := make(map[string]map[string]any)
	for _, d := range dirs {
		did := testutil.Str(d, "id")
		live[did] = e.DirStatus(did)
	}
	paths := make([]string, len(ids))
	pathToID := make(map[string]string, len(ids))
	for i, s := range ids {
		p := e.StorePath(s)
		paths[i] = p
		pathToID[p] = s
	}

	type dirState struct {
		state  string
		hasGen bool
		gen    int64
	}
	n := 0
	for k := 1; k <= len(paths); k++ {
		for _, subset := range combinations(paths, k) {
			orders := [][]string{subset, reversedStrings(subset)}
			results := make([]map[string]dirState, 2)
			for oi, order := range orders {
				n++
				_, doc := e.Rebuild(fmt.Sprintf("cand-%d.db", n), order, testutil.RunOpts{ExpectOK: true})
				m := make(map[string]dirState)
				for _, x := range testutil.Slice(doc, "dirs") {
					dm := x.(map[string]any)
					ds := dirState{state: testutil.Str(dm, "state")}
					if testutil.HasKey(dm, "generation") && dm["generation"] != nil {
						ds.hasGen = true
						ds.gen = testutil.Int64(dm, "generation")
					}
					m[testutil.Str(dm, "id")] = ds
				}
				results[oi] = m
			}
			if !reflect.DeepEqual(results[0], results[1]) {
				t.Fatalf("scan order must not matter for %v: %v vs %v", subset, results[0], results[1])
			}
			subIDs := make(map[string]bool)
			for _, p := range subset {
				subIDs[pathToID[p]] = true
			}
			for _, d := range dirs {
				did := testutil.Str(d, "id")
				members := testutil.StringSlice(d, "stores")
				allIn := true
				anyIn := false
				for _, m := range members {
					if subIDs[m] {
						anyIn = true
					} else {
						allIn = false
					}
				}
				ds, ok := results[0][did]
				if !ok {
					ds = dirState{state: "unavailable"}
				}
				if allIn {
					if ds.state != "ok" {
						t.Fatalf("subset %v dir %s: expected ok, got %v", subset, testutil.Str(d, "name"), ds)
					}
					if !ds.hasGen || ds.gen != testutil.Int64(live[did], "generation") {
						t.Fatalf("subset %v dir %s: gen mismatch %v vs %v", subset, testutil.Str(d, "name"), ds, live[did]["generation"])
					}
				} else if anyIn {
					if ds.state != "partial" {
						t.Fatalf("subset %v dir %s: expected partial, got %v", subset, testutil.Str(d, "name"), ds)
					}
				} else {
					if ds.state != "unavailable" {
						t.Fatalf("subset %v dir %s: expected unavailable, got %v", subset, testutil.Str(d, "name"), ds)
					}
				}
			}
		}
	}

	// a full rebuild equals the live index
	cand, doc := e.Rebuild("cand-full.db", paths, testutil.RunOpts{ExpectOK: true})
	if !testutil.Bool(doc, "complete") {
		t.Fatalf("expected complete=true, got %v", doc)
	}
	st2 := filepath.Join(e.Root, "st-full")
	e.OKState(st2, "promote", cand)
	for _, d := range dirs {
		did := testutil.Str(d, "id")
		if !reflect.DeepEqual(e.OKState(st2, "list", did)["files"], e.OK("list", did)["files"]) {
			t.Fatalf("files mismatch for %s", did)
		}
		if testutil.Int64(e.DirStatus(did, st2), "generation") != testutil.Int64(live[did], "generation") {
			t.Fatalf("generation mismatch for %s", did)
		}
	}
}

func TestRebuild_PartialPromotionIsStickyReadOnly(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	stores := testutil.StringSlice(d, "stores")
	p0 := e.StorePath(stores[0])
	cand, doc := e.Rebuild("cand-p.db", []string{p0}, testutil.RunOpts{ExpectOK: true})
	if testutil.Bool(doc, "complete") {
		t.Fatalf("expected complete=false")
	}
	st2 := filepath.Join(e.Root, "st-partial")
	e.OKState(st2, "promote", cand)
	_, g, data := e.Get(did, "a.txt", testutil.RunOpts{State: &st2, ExpectOK: true})
	if !bytes.Equal(data, []byte("alpha\n")) {
		t.Fatalf("got %q want alpha\\n", data)
	}
	if !testutil.Bool(g, "latest_unknown") {
		t.Fatalf("expected latest_unknown=true, got %v", g)
	}
	e.ErrState(st2, "read_only", "put", did, "x", e.Write("x", []byte("x")))
	e.ErrState(st2, "read_only", "repair", did)
	e.ErrState(st2, "refused", "cleanup-plan")

	// the other store reappearing does not silently clear the state
	if testutil.Str(e.DirStatus(did, st2), "state") != "partial" {
		t.Fatalf("expected sticky partial state")
	}
	e.ErrState(st2, "read_only", "put", did, "x", e.Write("x", []byte("x")))

	// only a full rebuild + promotion does
	memberPaths := []string{e.StorePath(stores[0]), e.StorePath(stores[1])}
	cand2, _ := e.Rebuild("cand-p2.db", memberPaths, testutil.RunOpts{ExpectOK: true})
	e.OKState(st2, "promote", cand2)
	e.Put(did, "x", []byte("x"), "", testutil.RunOpts{State: &st2, ExpectOK: true})
}

func TestRebuild_ConflictingHistoriesAndClones(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	stores := testutil.StringSlice(d, "stores")
	p0, p1 := e.StorePath(stores[0]), e.StorePath(stores[1])

	// a store copied before divergence + a cloned catalog writing to it = diverging history
	cloneState := filepath.Join(e.Root, "state-clone")
	if err := testutil.CopyTree(e.State, cloneState); err != nil {
		t.Fatalf("CopyTree state-clone: %v", err)
	}
	e.PutOK(did, "main", []byte("main"))
	cp := filepath.Join(e.Root, "clone-of-s0")
	if err := testutil.CopyTree(p0, cp); err != nil {
		t.Fatalf("CopyTree clone-of-s0: %v", err)
	}
	_, doc := e.Rebuild("cand-dup.db", []string{p0, cp}, testutil.RunOpts{ExpectErr: "conflict"})
	if !strings.Contains(testutil.Str(doc, "message"), "clone") {
		t.Fatalf("expected 'clone' in message, got %v", doc)
	}

	// divergence: rewrite member 1's last commit with a different valid record
	g := testutil.Int64(e.DirStatus(did), "generation")
	last := filepath.Join(p1, "dirs", did, "commits", fmt.Sprintf("%020d.json", g))
	if err := os.Chmod(last, 0o600); err != nil {
		t.Fatalf("chmod %s: %v", last, err)
	}
	raw, err := os.ReadFile(last)
	if err != nil {
		t.Fatalf("read %s: %v", last, err)
	}
	var rec map[string]any
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("unmarshal %s: %v", last, err)
	}
	rec["path"] = "evil"
	enc, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(last, append(enc, '\n'), 0o600); err != nil {
		t.Fatalf("write %s: %v", last, err)
	}
	cand, doc := e.Rebuild("cand-conf.db", []string{p0, p1}, testutil.RunOpts{ExpectOK: true})
	if testutil.Str(testutil.Slice(doc, "dirs")[0].(map[string]any), "state") != "conflict" {
		t.Fatalf("expected conflict, got %v", doc)
	}
	st2 := filepath.Join(e.Root, "st-conf")
	e.OKState(st2, "promote", cand)
	e.ErrState(st2, "conflict", "put", did, "x", e.Write("x", []byte("x")))
}

func TestRebuild_UnreadableFencesMeanLatestUnknown(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	stores := testutil.StringSlice(d, "stores")
	members := []string{e.StorePath(stores[0]), e.StorePath(stores[1])}
	_, rb := e.Rebuild("c-ok.db", members, testutil.RunOpts{ExpectOK: true})
	if testutil.Str(testutil.Slice(rb, "dirs")[0].(map[string]any), "state") != "ok" {
		t.Fatalf("expected ok, got %v", rb)
	}

	badFreeze := filepath.Join(members[0], "dirs", did, "freeze.json")
	if err := os.Mkdir(badFreeze, 0o700); err != nil {
		t.Fatalf("mkdir freeze.json: %v", err)
	}
	_, rb = e.Rebuild("c-f.db", members, testutil.RunOpts{ExpectOK: true})
	rd := testutil.Slice(rb, "dirs")[0].(map[string]any)
	if testutil.Str(rd, "state") != "partial" || !testutil.Bool(rd, "latest_unknown") {
		t.Fatalf("expected partial + latest_unknown, got %v", rd)
	}
	e.Err("frozen", "put", did, "x", e.Write("x", []byte("x"))) // writers fail closed too
	if err := os.Remove(badFreeze); err != nil {
		t.Fatalf("rmdir freeze.json: %v", err)
	}

	if err := os.WriteFile(filepath.Join(members[1], "dirs", did, "retired.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write corrupt retired.json: %v", err)
	}
	_, rb = e.Rebuild("c-r.db", members, testutil.RunOpts{ExpectOK: true})
	if testutil.Str(testutil.Slice(rb, "dirs")[0].(map[string]any), "state") != "partial" {
		t.Fatalf("expected partial, got %v", rb)
	}
}

func TestRebuild_IsReadOnlyAndRefusesBadInputs(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	e.SetupDir(2, nil)
	before := mustMultiSnapshot(t, e.Paths)
	e.Rebuild("cand-ro.db", e.Paths, testutil.RunOpts{ExpectOK: true})
	assertEqualMultiSnapshots(t, mustMultiSnapshot(t, e.Paths), before, "rebuild must be read-only")
	e.Rebuild("cand-ro.db", e.Paths, testutil.RunOpts{ExpectErr: "exists"})
	emptyStore := e.AddStoreDir("empty")
	e.Rebuild("cand-x.db", []string{emptyStore}, testutil.RunOpts{ExpectErr: "invalid_argument"})
	noState := ""
	e.Run(testutil.RunOpts{State: &noState, ExpectErr: "unsafe_path"}, "rebuild", filepath.Join(e.Paths[0], "c.db"), e.Paths[0])
	e.Err("unsafe_path", "rebuild", filepath.Join(e.State, "c.db"), e.Paths[0])
}

// --- PromoteTest (3 tests) ---

func TestPromote_BackupRegressionAndIdentity(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	paths := make([]string, len(e.IDs))
	for i, s := range e.IDs {
		paths[i] = e.StorePath(s)
	}
	cand, _ := e.Rebuild("cand-1.db", paths, testutil.RunOpts{ExpectOK: true})
	doc := e.OK("promote", cand)
	backupPath := testutil.Str(doc, "backup")
	if !pathExists(backupPath) {
		t.Fatalf("expected backup file at %q", backupPath)
	}

	// the backup is a usable database of the previous state
	bstate := filepath.Join(e.Root, "from-backup")
	if err := os.Mkdir(bstate, 0o700); err != nil {
		t.Fatalf("mkdir bstate: %v", err)
	}
	copyFile(t, backupPath, filepath.Join(bstate, "okdisk.db"))
	if testutil.Int64(e.DirStatus(did, bstate), "generation") != testutil.Int64(e.DirStatus(did), "generation") {
		t.Fatalf("backup generation mismatch")
	}

	// live state moves on -> the old candidate would regress it
	e.PutOK(did, "newer", []byte("n"))
	e.Err("regression_refused", "promote", cand)

	// candidates must be candidates of this catalog
	e.Err("candidate_invalid", "promote", filepath.Join(e.State, "okdisk.db"))
	other := testutil.NewEnv(t, 1)
	other.RegisterAll()
	ocand, _ := other.Rebuild("o.db", other.Paths, testutil.RunOpts{ExpectOK: true})
	e.Err("candidate_invalid", "promote", ocand)

	// a store moved/replaced after the rebuild invalidates the candidate
	cand2, _ := e.Rebuild("cand-2.db", paths, testutil.RunOpts{ExpectOK: true})
	e.Hide(paths[0])
	e.Err("candidate_invalid", "promote", cand2)
	e.Unhide(paths[0])
	e.OK("promote", cand2)
	e.PutOK(did, "after-promote", []byte("p"))
}

func TestPromote_RefusesPendingTamperedAndNonAncestor(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	e.OK("delete", did, "a.txt")
	cand, _ := e.Rebuild("cand.db", e.Paths, testutil.RunOpts{ExpectOK: true})

	// tampered entries / resurrected tombstone in the candidate are caught by re-deriving history
	tamperSQLs := []string{
		fmt.Sprintf("UPDATE entries SET deleted=0, object='%s', size=6 WHERE path='a.txt'", testutil.SHA256Hex([]byte("alpha\n"))),
		"UPDATE entries SET size=size+1 WHERE path='bin/b.dat'",
		"DELETE FROM entries WHERE path='a.txt'",
	}
	for i, sql := range tamperSQLs {
		bad := filepath.Join(e.Root, fmt.Sprintf("bad-%d.db", i))
		copyFile(t, cand, bad)
		con := mustOpenSQLite(t, bad)
		mustExec(t, con, sql)
		_ = con.Close()
		e.Err("candidate_invalid", "promote", bad)
	}

	badIdem := filepath.Join(e.Root, "bad-idem.db")
	e.PutOK(did, "k", []byte("k"), "idem-k")
	candK, _ := e.Rebuild("cand-k.db", e.Paths, testutil.RunOpts{ExpectOK: true})
	copyFile(t, candK, badIdem)
	con := mustOpenSQLite(t, badIdem)
	mustExec(t, con, "UPDATE idem SET object=? WHERE key='idem-k'", strings.Repeat("0", 64))
	_ = con.Close()
	e.Err("candidate_invalid", "promote", badIdem)

	// stores moved on after the rebuild: promoting into a fresh state must not claim the old head
	fresh := filepath.Join(e.Root, "fresh-state")
	e.PutOK(did, "later", []byte("later"))
	e.ErrState(fresh, "candidate_invalid", "promote", candK)

	// a live head that is not an ancestor of the candidate's head is refused
	e.PutOK(did, "x", []byte("x"))
	cand2, _ := e.Rebuild("cand2.db", e.Paths, testutil.RunOpts{ExpectOK: true})
	live := filepath.Join(e.State, "okdisk.db")
	con = mustOpenSQLite(t, live)
	g := mustQuery(t, con, "SELECT head_gen FROM dirs WHERE dir_id=?", did)[0][0].(int64)
	realHash := mustQuery(t, con, "SELECT head_hash FROM dirs WHERE dir_id=?", did)[0][0].(string)
	mustExec(t, con, "UPDATE dirs SET head_gen=?, head_hash=? WHERE dir_id=?", g-1, strings.Repeat("f", 64), did)
	e.Err("regression_refused", "promote", cand2)
	mustExec(t, con, "UPDATE dirs SET head_gen=?, head_hash=? WHERE dir_id=?", g, realHash, did)
	_ = con.Close()

	// live in-doubt decisions must be resolved, not overwritten
	code, _ := e.Put(did, "q", []byte("q"), "", testutil.RunOpts{
		ExtraEnv: map[string]string{"OKDISK_CRASH": "after_pending"},
	})
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	e.Err("refused", "promote", cand2)
	e.OK("repair", did)
}

func TestPromote_CrashKeepsOldDatabase(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	e.SetupDir(2, nil)
	cand, _ := e.Rebuild("cand.db", e.Paths, testutil.RunOpts{ExpectOK: true})
	code, _ := e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "promote_before_rename"}}, "promote", cand)
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	if testutil.Str(e.OK("status"), "kind") != "authoritative" {
		t.Fatalf("expected kind=authoritative")
	}
	e.OK("promote", cand)
}

// --- CleanupTest (6 tests) ---

func TestCleanup_PlanApplyTrashPurge(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	e.PutOK(did, "a.txt", []byte("alpha v2\n")) // old object now unreferenced
	code, _ := e.Put(did, "orphan", []byte("orphan bytes"), "", testutil.RunOpts{
		ExtraEnv: map[string]string{"OKDISK_CRASH": "after_objects"},
	})
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	before := mustMultiSnapshot(t, e.Paths)
	plan := e.OK("cleanup-plan")
	assertEqualMultiSnapshots(t, mustMultiSnapshot(t, e.Paths), before, "plan is a dry run")

	kinds := make(map[string]map[string]bool)
	for _, x := range testutil.Slice(plan, "items") {
		it := x.(map[string]any)
		k := testutil.Str(it, "kind")
		if kinds[k] == nil {
			kinds[k] = make(map[string]bool)
		}
		kinds[k][filepath.Base(testutil.Str(it, "path"))] = true
	}
	if !kinds["object"][testutil.SHA256Hex([]byte("alpha\n"))] {
		t.Fatalf("expected old alpha object in plan: %v", kinds)
	}
	if !kinds["object"][testutil.SHA256Hex([]byte("orphan bytes"))] {
		t.Fatalf("expected orphan object in plan: %v", kinds)
	}
	if kinds["object"][testutil.SHA256Hex([]byte("alpha v2\n"))] {
		t.Fatalf("alpha v2 must not be in plan")
	}
	if kinds["prepare"] == nil {
		t.Fatalf("expected prepare items in plan: %v", kinds)
	}

	planID := testutil.Str(plan, "plan_id")
	res := e.OK("cleanup-apply", planID)
	if testutil.Int(res, "moved_to_trash") <= 0 {
		t.Fatalf("expected moved_to_trash>0, got %v", res)
	}
	if testutil.Int(res, "skipped") != 0 {
		t.Fatalf("expected skipped=0, got %v", res)
	}
	e.Err("plan_invalid", "cleanup-apply", planID)
	_, _, gotA := e.Get(did, "a.txt", testutil.RunOpts{ExpectOK: true})
	if !bytes.Equal(gotA, []byte("alpha v2\n")) {
		t.Fatalf("got %q", gotA)
	}
	_, _, gotB := e.Get(did, "bin/b.dat", testutil.RunOpts{ExpectOK: true})
	if !bytes.Equal(gotB, binPattern(9)) {
		t.Fatalf("bin/b.dat mismatch")
	}
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy")
	}

	// history and tombstones are retained: a full rebuild still matches
	_, doc := e.Rebuild("cand-c.db", e.Paths, testutil.RunOpts{ExpectOK: true})
	if !testutil.Bool(doc, "complete") {
		t.Fatalf("expected complete=true")
	}
	plan2 := e.OK("cleanup-plan")
	hasPurge := false
	for _, x := range testutil.Slice(plan2, "items") {
		if testutil.Str(x.(map[string]any), "kind") == "purge" {
			hasPurge = true
		}
	}
	if !hasPurge {
		t.Fatalf("expected purge item in plan2: %v", plan2)
	}
	res2 := e.OK("cleanup-apply", testutil.Str(plan2, "plan_id"))
	if testutil.Int(res2, "purged") <= 0 {
		t.Fatalf("expected purged>0, got %v", res2)
	}
	for _, p := range e.Paths {
		trashDir := filepath.Join(p, "trash")
		if pathExists(trashDir) {
			entries, err := os.ReadDir(trashDir)
			if err != nil {
				t.Fatalf("readdir %s: %v", trashDir, err)
			}
			if len(entries) != 0 {
				t.Fatalf("expected empty trash in %s, got %d", p, len(entries))
			}
		}
	}
}

func TestCleanup_PlanNeverTouchesStoreIdentity(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	e.SetupDir(2, nil)
	plan := e.OK("cleanup-plan")
	objRe := regexp.MustCompile(`^objects/[0-9a-f]{2}/[^/]+$`)
	for _, x := range testutil.Slice(plan, "items") {
		it := x.(map[string]any)
		p := testutil.Str(it, "path")
		for _, part := range strings.Split(p, "/") {
			if part == ".." {
				t.Fatalf("unsafe '..' in plan item %v", it)
			}
		}
		base := filepath.Base(p)
		if base == "okdisk-store.json" || base == "okdisk-store.lock" {
			t.Fatalf("plan touches store identity: %v", it)
		}
		if testutil.Str(it, "kind") == "object" && !objRe.MatchString(p) {
			t.Fatalf("unexpected object path %q", p)
		}
	}
	e.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	for _, p := range e.Paths {
		if !pathExists(filepath.Join(p, "okdisk-store.json")) {
			t.Fatalf("marker missing on %s", p)
		}
	}
	for _, x := range testutil.Slice(e.OK("status"), "stores") {
		if !testutil.Bool(x.(map[string]any), "online") {
			t.Fatalf("store offline: %v", x)
		}
	}
}

func TestCleanup_OlderCatalogCannotTrashNewerObjects(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	oldState := filepath.Join(e.Root, "state-old")
	if err := testutil.CopyTree(e.State, oldState); err != nil {
		t.Fatalf("CopyTree state-old: %v", err)
	}
	e.PutOK(did, "new.bin", []byte("committed by the newer catalog"))
	e.ErrState(oldState, "conflict", "cleanup-plan")
	_, _, got := e.Get(did, "new.bin", testutil.RunOpts{ExpectOK: true})
	if !bytes.Equal(got, []byte("committed by the newer catalog")) {
		t.Fatalf("got %q", got)
	}
}

func TestCleanup_KeepsUndecidedPayloadForRepair(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	e.RegisterAll()
	oldState := filepath.Join(e.Root, "state-old")
	if err := testutil.CopyTree(e.State, oldState); err != nil {
		t.Fatalf("CopyTree state-old: %v", err)
	}
	d := e.Mkdir("docs", 2)
	did := testutil.Str(d, "id")
	payload := []byte("decided by the newer catalog only")
	code, _ := e.Put(did, "undecided", payload, "u1", testutil.RunOpts{
		ExtraEnv: map[string]string{"OKDISK_CRASH": "after_pending"},
	})
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	plan := e.OKState(oldState, "cleanup-plan")
	wantHash := testutil.SHA256Hex(payload)
	for _, x := range testutil.Slice(plan, "items") {
		if filepath.Base(testutil.Str(x.(map[string]any), "path")) == wantHash {
			t.Fatalf("undecided payload planned for cleanup: %v", plan)
		}
	}
	e.OKState(oldState, "cleanup-apply", testutil.Str(plan, "plan_id"))
	e.OK("repair", did)
	_, _, got := e.Get(did, "undecided", testutil.RunOpts{ExpectOK: true})
	if !bytes.Equal(got, payload) {
		t.Fatalf("got %q", got)
	}
	again := e.PutOK(did, "undecided", payload, "u1")
	if !testutil.Bool(again, "replayed") {
		t.Fatalf("expected replayed=true, got %v", again)
	}
}

func TestCleanup_IncompleteReferenceScanRefuses(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	e.RegisterAll()
	oldState := filepath.Join(e.Root, "state-old")
	if err := testutil.CopyTree(e.State, oldState); err != nil {
		t.Fatalf("CopyTree state-old: %v", err)
	}
	d := e.Mkdir("docs", 2) // unknown to the old catalog
	did := testutil.Str(d, "id")
	for i := 0; i < 3; i++ {
		e.PutOK(did, fmt.Sprintf("f%d", i), []byte(fmt.Sprintf("payload %d", i)))
	}
	// injected partial scan
	e.Run(testutil.RunOpts{ExpectErr: "refused", ExtraEnv: map[string]string{"OKDISK_FAIL": "refs_scan"}}, "cleanup-plan")

	// a gap in an unknown directory's history: the later payload must stay in place
	p0 := e.StorePath(testutil.StringSlice(d, "stores")[0])
	commits := filepath.Join(p0, "dirs", did, "commits")
	hidden := filepath.Join(e.Root, "hidden-commit")
	c2 := filepath.Join(commits, fmt.Sprintf("%020d.json", 2))
	if err := os.Rename(c2, hidden); err != nil {
		t.Fatalf("rename commit 2: %v", err)
	}
	e.ErrState(oldState, "refused", "cleanup-plan")
	if !pathExists(e.ObjPath(p0, testutil.SHA256Hex([]byte("payload 2")))) {
		t.Fatalf("payload 2 missing")
	}
	if err := os.Rename(hidden, c2); err != nil {
		t.Fatalf("restore commit 2: %v", err)
	}

	// with the history intact the old catalog keeps every object of the unknown directory
	plan := e.OKState(oldState, "cleanup-plan")
	objs := make(map[string]bool)
	for _, x := range testutil.Slice(plan, "items") {
		it := x.(map[string]any)
		if testutil.Str(it, "kind") == "object" {
			objs[filepath.Base(testutil.Str(it, "path"))] = true
		}
	}
	for i := 0; i < 3; i++ {
		if objs[testutil.SHA256Hex([]byte(fmt.Sprintf("payload %d", i)))] {
			t.Fatalf("payload %d planned for cleanup", i)
		}
	}
	e.OKState(oldState, "cleanup-apply", testutil.Str(plan, "plan_id"))
	for i := 0; i < 3; i++ {
		_, _, got := e.Get(did, fmt.Sprintf("f%d", i), testutil.RunOpts{ExpectOK: true})
		want := []byte(fmt.Sprintf("payload %d", i))
		if !bytes.Equal(got, want) {
			t.Fatalf("f%d mismatch: got %q want %q", i, got, want)
		}
	}
}

func TestCleanup_StalePlanAndGates(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	d := e.SetupDir(2, nil)
	did := testutil.Str(d, "id")
	e.PutOK(did, "a.txt", []byte("v2"))
	plan := e.OK("cleanup-plan")
	e.PutOK(did, "b.txt", []byte("b"))
	e.Err("plan_stale", "cleanup-apply", testutil.Str(plan, "plan_id"))
	e.Err("plan_invalid", "cleanup-apply", strings.Repeat("0", 32))

	// offline store -> partial view -> refused
	e.Hide(e.Paths[2])
	e.Err("refused", "cleanup-plan")
	e.Unhide(e.Paths[2])

	// in-doubt -> refused
	code, _ := e.Put(did, "q", []byte("q"), "", testutil.RunOpts{
		ExtraEnv: map[string]string{"OKDISK_CRASH": "after_pending"},
	})
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	e.Err("refused", "cleanup-plan")
	e.OK("repair", did)

	// object re-referenced between plan and apply is skipped, not deleted
	e.PutOK(did, "c.txt", []byte("c1"))
	e.PutOK(did, "c.txt", []byte("c2"))
	plan = e.OK("cleanup-plan")
	foundC1 := false
	for _, x := range testutil.Slice(plan, "items") {
		if filepath.Base(testutil.Str(x.(map[string]any), "path")) == testutil.SHA256Hex([]byte("c1")) {
			foundC1 = true
		}
	}
	if !foundC1 {
		t.Fatalf("expected c1 in plan: %v", plan)
	}

	// items are revalidated one by one at apply time: an item that changed is skipped
	tmpf := filepath.Join(e.Paths[0], "tmp", "leftover.tmp")
	if err := os.WriteFile(tmpf, []byte("partial"), 0o600); err != nil {
		t.Fatalf("write leftover.tmp: %v", err)
	}
	plan = e.OK("cleanup-plan")
	foundTmp := false
	for _, x := range testutil.Slice(plan, "items") {
		if testutil.Str(x.(map[string]any), "path") == "tmp/leftover.tmp" {
			foundTmp = true
		}
	}
	if !foundTmp {
		t.Fatalf("expected tmp/leftover.tmp in plan: %v", plan)
	}
	if err := os.Remove(tmpf); err != nil {
		t.Fatalf("unlink leftover.tmp: %v", err)
	}
	if err := os.WriteFile(tmpf, []byte("a different file now"), 0o600); err != nil {
		t.Fatalf("rewrite leftover.tmp: %v", err)
	}
	res := e.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	if testutil.Int(res, "skipped") != 1 {
		t.Fatalf("expected skipped=1, got %v", res)
	}
	if !pathExists(tmpf) {
		t.Fatalf("replaced tmpf should still exist")
	}
	_, _, gotC := e.Get(did, "c.txt", testutil.RunOpts{ExpectOK: true})
	if !bytes.Equal(gotC, []byte("c2")) {
		t.Fatalf("got %q want c2", gotC)
	}
}

// --- ForgetTest (7 tests): dir-forget, a live directory whose stores are gone for good ---

// forgetCatalogRows counts the rows a directory has in every per-directory table of the catalog.
func forgetCatalogRows(t *testing.T, e *testutil.Env, did string) map[string]int64 {
	t.Helper()
	db := mustOpenSQLite(t, filepath.Join(e.State, "okdisk.db"))
	defer db.Close()
	out := make(map[string]int64)
	for _, table := range []string{"dirs", "members", "entries", "folders", "idem", "trash", "trash_items", "retired",
		"transitions", "pending", "rebuild_report"} {
		rows := mustQuery(t, db, "SELECT COUNT(*) FROM "+table+" WHERE dir_id=?", did)
		out[table] = rows[0][0].(int64)
	}
	return out
}

func forgetReceipt(t *testing.T, e *testutil.Env, did string, state ...string) map[string]any {
	t.Helper()
	st := e.State
	if len(state) > 0 {
		st = state[0]
	}
	db := mustOpenSQLite(t, filepath.Join(st, "okdisk.db"))
	defer db.Close()
	rows := mustQuery(t, db, "SELECT value FROM meta WHERE key=?", "forgotten_dir/"+did)
	if len(rows) == 0 {
		return nil
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(rows[0][0].(string)), &doc); err != nil {
		t.Fatalf("forget receipt of %s is not JSON: %v", did, err)
	}
	return doc
}

// statusLists reports under which status lists a directory id appears.
func statusLists(e *testutil.Env, did string, state ...string) []string {
	e.T.Helper()
	var st map[string]any
	if len(state) > 0 {
		st = e.OKState(state[0], "status")
	} else {
		st = e.OK("status")
	}
	var out []string
	for _, key := range []string{"dirs", "trashed_dirs", "purged_dirs", "forgotten_dirs"} {
		for _, x := range testutil.Slice(st, key) {
			if m, ok := x.(map[string]any); ok && testutil.Str(m, "id") == did {
				out = append(out, key)
			}
		}
	}
	return out
}

func unknownDirs(doc map[string]any) []map[string]any {
	var out []map[string]any
	for _, x := range testutil.Slice(doc, "unknown_dirs") {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// forgetLab: "lost" (R=1, pinned to the last store) with files, a folder, a bin item and an
// idempotency row, and "keep" (R=2) on the other two stores.
func forgetLab(t *testing.T) (e *testutil.Env, lost, keep, lostStore string) {
	t.Helper()
	e = testutil.NewEnv(t, 3)
	ids := e.RegisterAll()
	lostStore = ids[2]
	lost = testutil.Str(e.OK("mkdir", "lost", "1", lostStore), "id")
	keep = testutil.Str(e.OK("mkdir", "keep", "2", ids[0], ids[1]), "id")
	e.PutOK(lost, "raw/IMG_1.CR3", binPattern(5), "k-img1")
	e.PutOK(lost, "raw/IMG_1.xmp", []byte("sidecar"))
	e.PutOK(lost, "binned.txt", []byte("goes to the bin"))
	e.OK("delete", lost, "binned.txt")
	e.OK("folder-create", lost, "empty")
	e.PutOK(keep, "k.txt", []byte("kept"))
	return e, lost, keep, lostStore
}

func TestForget_DropsLiveDirWhenEveryMemberIsMissingThenUnregister(t *testing.T) {
	e, lost, keep, lostStore := forgetLab(t)
	lostPath := e.StorePath(lostStore)
	gen := testutil.Int(e.DirStatus(lost), "generation")
	for _, p := range e.Paths[:2] {
		if !pathExists(filepath.Join(p, "catalog", lost+".json")) {
			t.Fatalf("expected the broadcast hint of %s on %s", lost, p)
		}
	}

	// the gap this command closes: with the store gone, neither dir-delete nor unregister can act
	hidden := e.Hide(lostPath)
	e.Err("replica_unavailable", "dir-delete", lost)
	e.Err("conflict", "unregister", lostStore)
	roots := []string{e.Paths[0], e.Paths[1], hidden}
	before := mustMultiSnapshot(t, roots)

	doc := e.OK("dir-forget", lost)
	want := map[string]any{"id": lost, "name": "lost", "replicas": float64(1), "generation": float64(gen),
		"stores": []any{lostStore}}
	for k, v := range want {
		if !reflect.DeepEqual(doc[k], v) {
			t.Fatalf("dir-forget %s: got %v want %v (%v)", k, doc[k], v, doc)
		}
	}
	if !reflect.DeepEqual(warningCodes(doc), []string{"store_missing"}) {
		t.Fatalf("expected the store_missing warning, got %v", doc)
	}
	// catalog only: no store, present or absent, was touched
	assertEqualMultiSnapshots(t, mustMultiSnapshot(t, roots), before, "dir-forget wrote to a store")

	// gone from the catalog, with a receipt as the only trace
	if got := statusLists(e, lost); !reflect.DeepEqual(got, []string{"forgotten_dirs"}) {
		t.Fatalf("forgotten directory is listed under %v", got)
	}
	for table, n := range forgetCatalogRows(t, e, lost) {
		if n != 0 {
			t.Fatalf("%d row(s) of the forgotten directory left in %s", n, table)
		}
	}
	rec := forgetReceipt(t, e, lost)
	if testutil.Str(rec, "format") != "okdisk-forget-v1" || testutil.Str(rec, "dir_id") != lost ||
		testutil.Str(rec, "name") != "lost" || testutil.Int(rec, "generation") != gen ||
		!reflect.DeepEqual(testutil.StringSlice(rec, "stores"), []string{lostStore}) ||
		!strings.HasPrefix(testutil.Str(rec, "digest"), "okdisk-proof-v3 "+lost+" ") {
		t.Fatalf("unexpected forget receipt: %v", rec)
	}
	for _, x := range testutil.Slice(e.OK("trash-list"), "items") {
		if testutil.Str(x.(map[string]any), "dir") == lost {
			t.Fatalf("bin item of the forgotten directory is still listed: %v", x)
		}
	}

	// a replay, and every other command on the id, is not_found (from the receipt, although the
	// lost store cannot be asked and the other stores still hold the hint)
	stateBefore := mustSnapshot(t, e.State)
	for i := 0; i < 2; i++ {
		e.Err("not_found", "dir-forget", lost)
	}
	e.Err("not_found", "browse", lost)
	e.Err("not_found", "list", lost)
	e.Err("not_found", "dir-delete", lost)
	e.Err("not_found", "repair", lost)
	e.Run(testutil.RunOpts{ExpectErr: "not_found"}, "put", lost, "x", e.Write("x", []byte("x")))
	assertEqualSnapshots(t, mustSnapshot(t, e.State), stateBefore, "a replayed dir-forget changed the catalog")
	assertEqualMultiSnapshots(t, mustMultiSnapshot(t, roots), before, "a refused command wrote to a store")

	// the lost store can now be removed, and the catalog is healthy without it
	if testutil.Int(e.OK("trash-empty"), "purged") != 0 {
		t.Fatalf("expected nothing to purge")
	}
	if testutil.Str(e.OK("unregister", lostStore), "id") != lostStore {
		t.Fatalf("unregister id mismatch")
	}
	st := e.OK("status")
	if len(testutil.Slice(st, "stores")) != 2 {
		t.Fatalf("expected 2 stores after unregister: %v", st["stores"])
	}
	chk := e.OK("check")
	if !testutil.Bool(chk, "healthy") || len(unknownDirs(chk)) != 0 {
		t.Fatalf("expected a healthy check without unknown directories: %v", chk)
	}
	for i := 0; i < 2; i++ {
		plan := e.OK("cleanup-plan")
		e.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	}
	if _, _, got := e.Get(keep, "k.txt", testutil.RunOpts{ExpectOK: true}); !bytes.Equal(got, []byte("kept")) {
		t.Fatalf("keep/k.txt damaged: %q", got)
	}
	e.Err("not_found", "dir-forget", lost)
	assertEqualSnapshots(t, mustSnapshot(t, hidden), before[hidden], "the lost store was touched")

	// the name is free again
	again := testutil.Str(e.OK("mkdir", "lost", "1"), "id")
	if again == lost {
		t.Fatalf("a new directory reused the forgotten id")
	}
	e.PutOK(again, "new.txt", []byte("new"))
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy after reusing the name")
	}
}

func TestForget_BareMountpointAndReplicatedDirectory(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	ids := e.RegisterAll()
	r2 := testutil.Str(e.OK("mkdir", "pair", "2", ids[1], ids[2]), "id")
	keep := testutil.Str(e.OK("mkdir", "keep", "1", ids[0]), "id")
	e.PutOK(r2, "f", []byte("two copies"))
	e.PutOK(keep, "k", []byte("kept"))

	// one member gone (path_missing), the other still there: refused, nothing written
	e.Hide(e.Paths[1])
	roots := []string{e.State, e.Paths[0], e.Paths[2]}
	before := mustMultiSnapshot(t, roots)
	doc := e.Err("refused", "dir-forget", r2)
	if testutil.Str(doc, "store") != ids[2] {
		t.Fatalf("expected the online member in the refusal: %v", doc)
	}
	assertEqualMultiSnapshots(t, mustMultiSnapshot(t, roots), before, "refused dir-forget wrote something")
	if _, _, got := e.Get(r2, "f", testutil.RunOpts{ExpectOK: true}); !bytes.Equal(got, []byte("two copies")) {
		t.Fatalf("pair/f damaged")
	}

	// the other member becomes a bare mountpoint (marker_missing): now every member is missing
	e.Hide(e.Paths[2])
	if err := os.Mkdir(e.Paths[2], 0o700); err != nil {
		t.Fatal(err)
	}
	st := e.OK("status")
	if got := testutil.Str(findStoreByID(t, st, ids[1]), "reason"); got != "path_missing" {
		t.Fatalf("expected path_missing, got %q", got)
	}
	if got := testutil.Str(findStoreByID(t, st, ids[2]), "reason"); got != "marker_missing" {
		t.Fatalf("expected marker_missing, got %q", got)
	}
	doc = e.OK("dir-forget", r2)
	if !reflect.DeepEqual(testutil.StringSlice(doc, "stores"), []string{ids[1], ids[2]}) || testutil.Int(doc, "replicas") != 2 {
		t.Fatalf("unexpected dir-forget result: %v", doc)
	}
	if entries, err := os.ReadDir(e.Paths[2]); err != nil || len(entries) != 0 {
		t.Fatalf("the bare mountpoint was written: %v %v", entries, err)
	}
	if got := statusLists(e, r2); !reflect.DeepEqual(got, []string{"forgotten_dirs"}) {
		t.Fatalf("forgotten directory is listed under %v", got)
	}
	e.Err("not_found", "dir-forget", r2)
	e.OK("unregister", ids[1])
	e.OK("unregister", ids[2])
	chk := e.OK("check")
	if !testutil.Bool(chk, "healthy") {
		t.Fatalf("expected healthy: %v", chk)
	}
	if _, _, got := e.Get(keep, "k", testutil.RunOpts{ExpectOK: true}); !bytes.Equal(got, []byte("kept")) {
		t.Fatalf("keep/k damaged")
	}
}

func TestForget_RefusedWhileAnythingIsReachable(t *testing.T) {
	// every case ends in a refusal that leaves the catalog and all stores byte-identical, and the
	// directory live with its files
	type lab struct {
		e     *testutil.Env
		did   string
		ids   []string
		roots []string
	}
	mk := func(t *testing.T, r int) *lab {
		e := testutil.NewEnv(t, 3)
		ids := e.RegisterAll()
		args := []string{"mkdir", "docs", fmt.Sprintf("%d", r)}
		args = append(args, ids[3-r:]...)
		did := testutil.Str(e.OK(args...), "id")
		e.PutOK(did, "f.txt", []byte("still here"), "kf")
		return &lab{e: e, did: did, ids: ids}
	}
	refuse := func(t *testing.T, l *lab, code string) map[string]any {
		t.Helper()
		var roots []string
		for _, p := range append([]string{l.e.State}, l.e.Paths...) {
			if st, err := os.Stat(p); err == nil && st.IsDir() && st.Mode().Perm()&0o400 != 0 {
				roots = append(roots, p)
			}
		}
		before := mustMultiSnapshot(t, roots)
		doc := l.e.Err(code, "dir-forget", l.did)
		assertEqualMultiSnapshots(t, mustMultiSnapshot(t, roots), before, "refused dir-forget wrote something")
		if forgetReceipt(t, l.e, l.did) != nil {
			t.Fatalf("a refused dir-forget left a receipt")
		}
		return doc
	}
	alive := func(t *testing.T, l *lab) {
		t.Helper()
		if got := statusLists(l.e, l.did); !reflect.DeepEqual(got, []string{"dirs"}) {
			t.Fatalf("directory is listed under %v after refusals", got)
		}
		if _, _, got := l.e.Get(l.did, "f.txt", testutil.RunOpts{ExpectOK: true}); !bytes.Equal(got, []byte("still here")) {
			t.Fatalf("f.txt damaged: %q", got)
		}
		if !testutil.Bool(l.e.OK("check"), "healthy") {
			t.Fatalf("expected a healthy catalog after the refusals")
		}
	}
	marker := func(p string) string { return filepath.Join(p, "okdisk-store.json") }
	writeMarker := func(t *testing.T, p string, data []byte) {
		t.Helper()
		if err := os.Chmod(marker(p), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(marker(p), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("r1_member_online", func(t *testing.T) {
		l := mk(t, 1)
		if doc := refuse(t, l, "refused"); testutil.Str(doc, "store") != l.ids[2] {
			t.Fatalf("expected the online store in the refusal: %v", doc)
		}
		alive(t, l)
	})
	t.Run("r2_members_online_or_partly_missing", func(t *testing.T) {
		l := mk(t, 2)
		refuse(t, l, "refused")
		for _, i := range []int{1, 2} { // either member alone keeps the directory reachable
			l.e.Hide(l.e.Paths[i])
			if doc := refuse(t, l, "refused"); testutil.Str(doc, "store") != l.ids[3-i] {
				t.Fatalf("expected the remaining online member in the refusal: %v", doc)
			}
			l.e.Unhide(l.e.Paths[i])
		}
		alive(t, l)
	})
	t.Run("member_unavailable_for_another_reason", func(t *testing.T) {
		l := mk(t, 1)
		p := l.e.Paths[2]
		saved, err := os.ReadFile(marker(p))
		if err != nil {
			t.Fatal(err)
		}
		other, err := os.ReadFile(marker(l.e.Paths[0]))
		if err != nil {
			t.Fatal(err)
		}
		for reason, data := range map[string][]byte{
			"marker_invalid":    []byte("{not json"),
			"store_id_mismatch": other,
		} {
			writeMarker(t, p, data)
			if got := testutil.Str(findStoreByID(t, l.e.OK("status"), l.ids[2]), "reason"); got != reason {
				t.Fatalf("expected reason %s, got %q", reason, got)
			}
			refuse(t, l, "replica_unavailable")
		}
		writeMarker(t, p, saved)
		// a byte copy in place of the original (identity_changed)
		if err := testutil.CopyTree(p, p+".copy"); err != nil {
			t.Fatal(err)
		}
		l.e.Hide(p)
		if err := os.Rename(p+".copy", p); err != nil {
			t.Fatal(err)
		}
		if got := testutil.Str(findStoreByID(t, l.e.OK("status"), l.ids[2]), "reason"); got != "identity_changed" {
			t.Fatalf("expected identity_changed, got %q", got)
		}
		refuse(t, l, "replica_unavailable")
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
		l.e.Unhide(p)
		// a path that exists but cannot be opened
		if err := os.Chmod(p, 0); err != nil {
			t.Fatal(err)
		}
		if got := testutil.Str(findStoreByID(t, l.e.OK("status"), l.ids[2]), "reason"); got != "path_unreadable" {
			t.Fatalf("expected path_unreadable, got %q", got)
		}
		refuse(t, l, "replica_unavailable")
		if err := os.Chmod(p, 0o700); err != nil {
			t.Fatal(err)
		}
		alive(t, l)
	})
	t.Run("another_store_unverifiable_or_holding_history", func(t *testing.T) {
		l := mk(t, 1)
		e := l.e
		// the directory moves from ids[2] to ids[1]: ids[2] keeps its retired copy
		e.OK("rebalance", l.did, l.ids[2], l.ids[1])
		e.Hide(e.Paths[1])
		if doc := refuse(t, l, "refused"); testutil.Str(doc, "store") != l.ids[2] {
			t.Fatalf("expected the store with the retired copy in the refusal: %v", doc)
		}
		// that store cannot be asked for a reason other than being missing: still refused
		saved, err := os.ReadFile(marker(e.Paths[2]))
		if err != nil {
			t.Fatal(err)
		}
		writeMarker(t, e.Paths[2], []byte("{not json"))
		refuse(t, l, "replica_unavailable")
		writeMarker(t, e.Paths[2], saved)
		e.Unhide(e.Paths[1])
		alive(t, l)
	})
	t.Run("in_the_bin_in_doubt_or_frozen", func(t *testing.T) {
		l := mk(t, 1)
		e := l.e
		p := e.Paths[2]
		// in the bin: not a live directory (the bin has its own all-members-missing purge)
		tid := testutil.Str(e.OK("dir-delete", l.did), "trash_id")
		e.Hide(p)
		refuse(t, l, "replica_unavailable")
		e.Unhide(p)
		e.OK("trash-restore", tid)
		// an in-doubt write is never dropped along with its directory
		code, _ := e.Put(l.did, "q", []byte("q"), "", testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "after_pending"}})
		if code != testutil.CrashExit {
			t.Fatalf("expected crash exit 86, got %d", code)
		}
		e.Hide(p)
		refuse(t, l, "in_doubt")
		e.Unhide(p)
		e.OK("repair", l.did)
		// an unfinished rebalance
		code, _ = e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "rebalance_after_freeze"}},
			"rebalance", l.did, l.ids[2], l.ids[1])
		if code != testutil.CrashExit {
			t.Fatalf("expected crash exit 86, got %d", code)
		}
		e.Hide(p)
		refuse(t, l, "frozen")
		e.Unhide(p)
		e.OK("rebalance", l.did, l.ids[2], l.ids[1])
		if got := statusLists(e, l.did); !reflect.DeepEqual(got, []string{"dirs"}) {
			t.Fatalf("directory is listed under %v", got)
		}
	})
	t.Run("arguments", func(t *testing.T) {
		l := mk(t, 1)
		e := l.e
		before := mustSnapshot(t, e.State)
		e.Err("usage", "dir-forget")
		e.Err("usage", "dir-forget", l.did, "extra")
		e.Err("invalid_argument", "dir-forget", "docs")
		e.Err("invalid_argument", "dir-forget", strings.ToUpper(l.did))
		e.Err("not_found", "dir-forget", strings.Repeat("ab", 16))
		assertEqualSnapshots(t, mustSnapshot(t, e.State), before, "a refused dir-forget changed the catalog")
		alive(t, l)
	})
}

func TestForget_IsAtomicUnderCommitFailureAndCrash(t *testing.T) {
	e, lost, _, lostStore := forgetLab(t)
	e.Hide(e.StorePath(lostStore))
	rowsBefore := forgetCatalogRows(t, e, lost)
	intact := func(why string) {
		t.Helper()
		if got := statusLists(e, lost); !reflect.DeepEqual(got, []string{"dirs"}) {
			t.Fatalf("%s: directory is listed under %v", why, got)
		}
		if got := forgetCatalogRows(t, e, lost); !reflect.DeepEqual(got, rowsBefore) {
			t.Fatalf("%s: catalog rows changed: %v want %v", why, got, rowsBefore)
		}
		if forgetReceipt(t, e, lost) != nil {
			t.Fatalf("%s: a receipt exists for a directory that was not forgotten", why)
		}
	}
	// a commit that fails, and a kill inside the transaction, change nothing
	e.Run(testutil.RunOpts{ExpectErr: "io_error", ExtraEnv: map[string]string{"OKDISK_FAIL": "db_commit"}}, "dir-forget", lost)
	intact("failed commit")
	code, _ := e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "forget_before_commit"}}, "dir-forget", lost)
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	intact("crash before the commit")
	e.Err("conflict", "unregister", lostStore)
	// a kill right after the commit: the directory is forgotten, completely
	code, _ = e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "forget_after_commit"}}, "dir-forget", lost)
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	if got := statusLists(e, lost); !reflect.DeepEqual(got, []string{"forgotten_dirs"}) {
		t.Fatalf("after the commit the directory is listed under %v", got)
	}
	for table, n := range forgetCatalogRows(t, e, lost) {
		if n != 0 {
			t.Fatalf("%d row(s) left in %s", n, table)
		}
	}
	if forgetReceipt(t, e, lost) == nil {
		t.Fatalf("no receipt after the commit")
	}
	e.Err("not_found", "dir-forget", lost)
	e.OK("unregister", lostStore)
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy")
	}
}

func TestForget_RebuildAndPromoteDoNotResurrect(t *testing.T) {
	e, lost, keep, lostStore := forgetLab(t)
	e.Hide(e.StorePath(lostStore))
	e.OK("dir-forget", lost)
	e.OK("unregister", lostStore)
	remaining := e.Paths[:2]

	// rebuild never reads the catalog: the hint on the remaining stores still names the directory.
	// promote, which does, keeps it out while the receipt exists, and carries the receipt along.
	cand, rb := e.Rebuild("after-forget.db", remaining, testutil.RunOpts{ExpectOK: true})
	hinted := ""
	for _, x := range testutil.Slice(rb, "dirs") {
		if m := x.(map[string]any); testutil.Str(m, "id") == lost {
			hinted = testutil.Str(m, "state")
		}
	}
	if hinted != "unavailable" {
		t.Fatalf("expected the candidate to list the hinted directory as unavailable, got %q: %v", hinted, rb)
	}
	receipt := forgetReceipt(t, e, lost)
	e.OK("promote", cand)
	if got := statusLists(e, lost); !reflect.DeepEqual(got, []string{"forgotten_dirs"}) {
		t.Fatalf("after promote the forgotten directory is listed under %v", got)
	}
	for table, n := range forgetCatalogRows(t, e, lost) {
		if n != 0 {
			t.Fatalf("promote brought back %d row(s) in %s", n, table)
		}
	}
	if got := forgetReceipt(t, e, lost); !reflect.DeepEqual(got, receipt) {
		t.Fatalf("receipt changed across promote: %v want %v", got, receipt)
	}
	e.Err("not_found", "dir-forget", lost)
	e.Err("not_found", "browse", lost)
	chk := e.OK("check")
	if !testutil.Bool(chk, "healthy") || len(unknownDirs(chk)) != 0 {
		t.Fatalf("expected healthy after promote: %v", chk)
	}
	if _, _, got := e.Get(keep, "k.txt", testutil.RunOpts{ExpectOK: true}); !bytes.Equal(got, []byte("kept")) {
		t.Fatalf("keep/k.txt damaged")
	}
	e.PutOK(keep, "after.txt", []byte("writable"))
	plan := e.OK("cleanup-plan")
	e.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	// a second round, from the promoted catalog
	cand2, _ := e.Rebuild("after-forget-2.db", remaining, testutil.RunOpts{ExpectOK: true})
	e.OK("promote", cand2)
	if got := statusLists(e, lost); !reflect.DeepEqual(got, []string{"forgotten_dirs"}) {
		t.Fatalf("after the second promote the forgotten directory is listed under %v", got)
	}

	// the receipt lives in the catalog: without it (a state directory lost with it) the hint is
	// all a rebuild has, and the directory shows up as a read-only "unavailable" entry (FORMAT §9)
	fresh := filepath.Join(e.Root, "fresh-state")
	cand3, _ := e.Rebuild("after-forget-3.db", remaining, testutil.RunOpts{ExpectOK: true})
	e.OKState(fresh, "promote", cand3)
	if got := statusLists(e, lost, fresh); !reflect.DeepEqual(got, []string{"dirs"}) {
		t.Fatalf("without the receipt the hinted directory is listed under %v", got)
	}
	if got := testutil.Str(e.DirStatus(lost, fresh), "state"); got != "unavailable" {
		t.Fatalf("expected unavailable without the receipt, got %q", got)
	}
}

func TestForget_ReturningLostDiskIsUnknownAndNeverResurrected(t *testing.T) {
	e, lost, keep, lostStore := forgetLab(t)
	lostPath := e.StorePath(lostStore)
	disk := mustSnapshot(t, lostPath)
	payload := e.ObjPath(lostPath, testutil.SHA256Hex(binPattern(5)))
	e.Hide(lostPath)
	e.OK("dir-forget", lost)

	// the disk was not lost after all: it comes back with the whole history of the directory
	e.Unhide(lostPath)
	if !testutil.Bool(findStoreByID(t, e.OK("status"), lostStore), "online") {
		t.Fatalf("expected the returned store online")
	}
	stateBefore := mustSnapshot(t, e.State)
	chk := e.OK("check")
	want := []map[string]any{{"store": lostStore, "dir_id": lost, "forgotten": true}}
	if testutil.Bool(chk, "healthy") || !reflect.DeepEqual(unknownDirs(chk), want) {
		t.Fatalf("expected the returned history as an unknown directory, got healthy=%v unknown=%v",
			chk["healthy"], chk["unknown_dirs"])
	}
	for _, x := range testutil.Slice(chk, "dirs") {
		if testutil.Str(x.(map[string]any), "id") == lost {
			t.Fatalf("check lists the forgotten directory as a catalog directory: %v", x)
		}
	}
	notBack := func(why string) {
		t.Helper()
		if got := statusLists(e, lost); !reflect.DeepEqual(got, []string{"forgotten_dirs"}) {
			t.Fatalf("%s: the forgotten directory is listed under %v", why, got)
		}
		for table, n := range forgetCatalogRows(t, e, lost) {
			if n != 0 {
				t.Fatalf("%s: %d row(s) in %s", why, n, table)
			}
		}
		assertEqualSnapshots(t, mustSnapshot(t, lostPath), disk, why+": the returned disk was modified")
	}
	// no command adopts it
	e.Err("not_found", "dir-forget", lost)
	e.Err("not_found", "browse", lost)
	e.Err("not_found", "list", lost)
	e.Err("not_found", "repair", lost)
	e.Run(testutil.RunOpts{ExpectErr: "not_found"}, "get", lost, "raw/IMG_1.CR3", filepath.Join(e.Root, "out-lost"))
	e.Run(testutil.RunOpts{ExpectErr: "not_found"}, "put", lost, "x", e.Write("x", []byte("x")))
	assertEqualSnapshots(t, mustSnapshot(t, e.State), stateBefore, "a refused command changed the catalog")
	notBack("after the refused commands")
	// the bin inventory fails closed while the leftover is on a registered store
	doc := e.Err("conflict", "trash-empty")
	if !strings.Contains(testutil.Str(doc, "message"), "forgotten") {
		t.Fatalf("expected the refusal to name the forgotten directory: %v", doc)
	}
	// cleanup treats it like any unknown directory: its payload is kept
	plan := e.OK("cleanup-plan")
	for _, x := range testutil.Slice(plan, "items") {
		it := x.(map[string]any)
		if testutil.Str(it, "store") == lostStore && testutil.Str(it, "kind") == "object" {
			t.Fatalf("cleanup planned an object on the returned disk: %v", it)
		}
	}
	e.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	if !pathExists(payload) {
		t.Fatalf("cleanup removed a payload of the returned directory")
	}
	notBack("after cleanup")

	// a rebuild that is given the returned disk finds the directory; promote refuses to bring it back
	cand, rb := e.Rebuild("with-returned.db", e.Paths, testutil.RunOpts{ExpectOK: true})
	found := ""
	for _, x := range testutil.Slice(rb, "dirs") {
		if m := x.(map[string]any); testutil.Str(m, "id") == lost {
			found = testutil.Str(m, "state")
		}
	}
	if found != "ok" {
		t.Fatalf("expected the candidate to hold the returned directory, got %q", found)
	}
	dbBefore := mustSnapshot(t, e.State)
	doc = e.Err("refused", "promote", cand)
	if !strings.Contains(testutil.Str(doc, "message"), lost) {
		t.Fatalf("expected the refusal to name the directory: %v", doc)
	}
	assertEqualSnapshots(t, mustSnapshot(t, e.State), dbBefore, "a refused promote changed the state directory")
	notBack("after the refused promote")

	// the way out: remove the store from the catalog (its bytes stay), then everything is clean
	e.OK("unregister", lostStore)
	chk = e.OK("check")
	if !testutil.Bool(chk, "healthy") || len(unknownDirs(chk)) != 0 {
		t.Fatalf("expected healthy after unregistering the returned store: %v", chk)
	}
	if testutil.Int(e.OK("trash-empty"), "purged") != 0 {
		t.Fatalf("expected nothing to purge")
	}
	e.Err("exists", "register", lostPath) // a store with data is never registered again
	cand2, _ := e.Rebuild("without-returned.db", e.Paths[:2], testutil.RunOpts{ExpectOK: true})
	e.OK("promote", cand2)
	notBack("after promoting a rebuild of the remaining stores")
	if _, _, got := e.Get(keep, "k.txt", testutil.RunOpts{ExpectOK: true}); !bytes.Equal(got, []byte("kept")) {
		t.Fatalf("keep/k.txt damaged")
	}
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy at the end")
	}
}

func TestForget_LostOrDamagedReceiptFailsClosed(t *testing.T) {
	e, lost, _, lostStore := forgetLab(t)
	e.Hide(e.StorePath(lostStore))
	e.OK("dir-forget", lost)
	e.OK("unregister", lostStore)
	dbPath := filepath.Join(e.State, "okdisk.db")
	key := "forgotten_dir/" + lost
	db := mustOpenSQLite(t, dbPath)
	receipt := mustQuery(t, db, "SELECT value FROM meta WHERE key=?", key)[0][0]

	// a receipt that does not parse, or names another directory, is never read as "not forgotten"
	other := strings.Replace(receipt.(string), lost, strings.Repeat("0", 32), -1)
	for _, bad := range []string{"{not json", "[]", `{"format":"okdisk-forget-v1"}`, other} {
		mustExec(t, db, "UPDATE meta SET value=? WHERE key=?", bad, key)
		for _, cmd := range [][]string{{"status"}, {"check"}, {"cleanup-plan"}, {"dir-forget", lost}, {"browse", lost}} {
			e.Err("corrupt", cmd...)
		}
	}
	// without the receipt the hints are unexplained again: reported, and cleanup refuses
	mustExec(t, db, "DELETE FROM meta WHERE key=?", key)
	chk := e.OK("check")
	hinted := unknownDirs(chk)
	if testutil.Bool(chk, "healthy") || len(hinted) == 0 || testutil.Str(hinted[0], "dir_id") != lost ||
		testutil.Str(hinted[0], "source") != "catalog_hint" {
		t.Fatalf("expected the unexplained hint to be reported: %v", chk)
	}
	e.Err("refused", "cleanup-plan")
	e.Err("conflict", "trash-empty")
	e.Err("conflict", "dir-forget", lost)
	mustExec(t, db, "INSERT INTO meta VALUES(?,?)", key, receipt)
	_ = db.Close()
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy with the receipt back")
	}
	e.OK("cleanup-plan")
	e.Err("not_found", "dir-forget", lost)
}
