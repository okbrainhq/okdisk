package core_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"okdisk/tests/testutil"
)

type nameKind struct {
	name string
	kind string
}

func entryNames(doc map[string]any) []nameKind {
	entries := testutil.Slice(doc, "entries")
	out := make([]nameKind, 0, len(entries))
	for _, x := range entries {
		m := x.(map[string]any)
		out = append(out, nameKind{
			name: testutil.Str(m, "name"),
			kind: testutil.Str(m, "kind"),
		})
	}
	return out
}

func setupTree(e *testutil.Env, r int) (string, map[string][]byte) {
	e.T.Helper()
	e.RegisterAll()
	d := e.Mkdir("docs", r)
	did := testutil.Str(d, "id")
	files := map[string][]byte{
		"a/b/c.txt":      []byte("c data\n"),
		"a/x.txt":        []byte("x data\n"),
		"a/b/deep/d.bin": binPattern(5),
		"top.txt":        []byte("top\n"),
	}
	// Put in deterministic order
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		e.PutOK(did, k, files[k])
	}
	e.OK("folder-create", did, "a/empty")
	e.OK("folder-create", did, "solo")
	return did, files
}

func dirGen(e *testutil.Env, did string) int64 {
	e.T.Helper()
	return testutil.Int64(e.DirStatus(did), "generation")
}

func getBytes(e *testutil.Env, did, path string, state ...string) []byte {
	e.T.Helper()
	opts := testutil.RunOpts{}
	if len(state) > 0 && state[0] != "" {
		st := state[0]
		opts.State = &st
	}
	code, doc, data := e.Get(did, path, opts)
	if code != 0 {
		e.T.Fatalf("get(%s, %s) failed: rc=%d doc=%v", did, path, code, doc)
	}
	return data
}

func binItems(e *testutil.Env, state ...string) map[string]map[string]any {
	e.T.Helper()
	var doc map[string]any
	if len(state) > 0 && state[0] != "" {
		doc = e.OKState(state[0], "trash-list")
	} else {
		doc = e.OK("trash-list")
	}
	out := make(map[string]map[string]any)
	for _, x := range testutil.Slice(doc, "items") {
		m := x.(map[string]any)
		out[testutil.Str(m, "id")] = m
	}
	return out
}

func keySet[V any](m map[string]V) map[string]bool {
	out := make(map[string]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}

func proofCacheHead(t *testing.T, e *testutil.Env, did string, state ...string) string {
	t.Helper()
	st := e.State
	if len(state) > 0 && state[0] != "" {
		st = state[0]
	}
	raw, err := os.ReadFile(filepath.Join(st, "proof", did))
	if err != nil {
		t.Fatalf("read proof cache: %v", err)
	}
	fields := strings.Fields(string(raw))
	if len(fields) < 4 {
		t.Fatalf("unexpected proof cache contents: %q", string(raw))
	}
	return fields[3]
}

func dbHead(t *testing.T, e *testutil.Env, did string, state ...string) string {
	t.Helper()
	st := e.State
	if len(state) > 0 && state[0] != "" {
		st = state[0]
	}
	con := mustOpenSQLite(t, filepath.Join(st, "okdisk.db"))
	defer con.Close()
	rows := mustQuery(t, con, "SELECT head_hash FROM dirs WHERE dir_id=?", did)
	if len(rows) == 0 {
		t.Fatalf("no head_hash row for %s", did)
	}
	return rows[0][0].(string)
}

func sqliteBackup(t *testing.T, srcPath, dstPath string) {
	t.Helper()
	_ = os.Remove(dstPath)
	db := mustOpenSQLite(t, srcPath)
	defer db.Close()
	mustExec(t, db, "VACUUM INTO ?", dstPath)
}

func sqliteRestore(t *testing.T, backupPath, dstPath string) {
	t.Helper()
	_ = os.Remove(dstPath + "-wal")
	_ = os.Remove(dstPath + "-shm")
	copyFile(t, backupPath, dstPath)
}

// --- FolderTest (4 tests) ---

func TestFolder_BrowseImpliedAndEmptyFolders(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, files := setupTree(e, 2)
	root := e.OK("browse", did)
	wantRoot := []nameKind{{"a", "folder"}, {"solo", "folder"}, {"top.txt", "file"}}
	if !reflect.DeepEqual(entryNames(root), wantRoot) {
		t.Fatalf("root entries: got %v want %v", entryNames(root), wantRoot)
	}
	if testutil.Bool(root, "latest_unknown") {
		t.Fatalf("expected latest_unknown=false")
	}
	if !testutil.Bool(root, "index_verified") || !testutil.Bool(root, "head_proven") {
		t.Fatalf("expected index_verified and head_proven: %v", root)
	}
	var top map[string]any
	for _, x := range testutil.Slice(root, "entries") {
		m := x.(map[string]any)
		if testutil.Str(m, "name") == "top.txt" {
			top = m
			break
		}
	}
	if testutil.Int(top, "size") != 4 || testutil.Str(top, "sha256") != testutil.SHA256Hex([]byte("top\n")) || testutil.Str(top, "path") != "top.txt" {
		t.Fatalf("top entry mismatch: %v", top)
	}

	a := e.OK("browse", did, "a")
	wantA := []nameKind{{"b", "folder"}, {"empty", "folder"}, {"x.txt", "file"}}
	if !reflect.DeepEqual(entryNames(a), wantA) {
		t.Fatalf("a entries: got %v want %v", entryNames(a), wantA)
	}
	var aPaths []string
	for _, x := range testutil.Slice(a, "entries") {
		aPaths = append(aPaths, testutil.Str(x.(map[string]any), "path"))
	}
	if !reflect.DeepEqual(aPaths, []string{"a/b", "a/empty", "a/x.txt"}) {
		t.Fatalf("a paths mismatch: %v", aPaths)
	}
	if len(testutil.Slice(e.OK("browse", did, "a/empty"), "entries")) != 0 {
		t.Fatalf("expected empty a/empty")
	}
	if len(testutil.Slice(e.OK("browse", did, "solo"), "entries")) != 0 {
		t.Fatalf("expected empty solo")
	}
	if !reflect.DeepEqual(entryNames(e.OK("browse", did, "a/b")), []nameKind{{"deep", "folder"}, {"c.txt", "file"}}) {
		t.Fatalf("a/b entries mismatch")
	}
	if !reflect.DeepEqual(e.OK("browse", did, "")["entries"], root["entries"]) {
		t.Fatalf("browse '' != browse root")
	}
	e.Err("not_found", "browse", did, "nope")
	e.Err("invalid_argument", "browse", did, "top.txt")
	e.Err("invalid_path", "browse", did, "a/../b")

	// list still lists files only, unchanged contract
	if !reflect.DeepEqual(fileSetFromList(e.OK("list", did)), keySet(files)) {
		t.Fatalf("list files mismatch")
	}
}

func TestFolder_CollisionsAreRefused(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, _ := setupTree(e, 2)
	g := dirGen(e, did)
	e.Err("exists", "folder-create", did, "a")       // implied folder
	e.Err("exists", "folder-create", did, "a/empty") // explicit folder
	e.Err("exists", "folder-create", did, "top.txt") // a file
	e.Err("conflict", "folder-create", did, "top.txt/sub")
	_, doc := e.Put(did, "a", []byte("x"), "", testutil.RunOpts{ExpectErr: "conflict"})
	if testutil.Str(doc, "error") != "conflict" {
		t.Fatalf("expected conflict, got %v", doc)
	}
	e.Put(did, "solo", []byte("x"), "", testutil.RunOpts{ExpectErr: "conflict"})
	e.Put(did, "top.txt/inner", []byte("x"), "", testutil.RunOpts{ExpectErr: "conflict"})
	e.Err("invalid_path", "folder-create", did, "/abs")
	if dirGen(e, did) != g {
		t.Fatalf("refusals record nothing: gen %d -> %d", g, dirGen(e, did))
	}
	// an overwrite of an existing file is still a plain put
	e.PutOK(did, "top.txt", []byte("top v2\n"))
}

func TestFolder_RenameMovesSubtreeInOneGeneration(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, files := setupTree(e, 2)
	g := dirGen(e, did)
	doc := e.OK("folder-rename", did, "a", "z/moved")
	if testutil.Int64(doc, "generation") != g+1 || dirGen(e, did) != g+1 {
		t.Fatalf("expected generation %d, got doc=%v dir=%d", g+1, doc, dirGen(e, did))
	}
	listed := make(map[string]string)
	for _, x := range testutil.Slice(e.OK("list", did), "files") {
		m := x.(map[string]any)
		listed[testutil.Str(m, "path")] = testutil.Str(m, "sha256")
	}
	want := make(map[string]string, len(files))
	for k, v := range files {
		dst := k
		if strings.HasPrefix(k, "a/") {
			dst = "z/moved/" + k[2:]
		}
		want[dst] = testutil.SHA256Hex(v)
	}
	if !reflect.DeepEqual(listed, want) {
		t.Fatalf("listed mismatch: got %v want %v", listed, want)
	}
	if !bytes.Equal(getBytes(e, did, "z/moved/b/deep/d.bin"), files["a/b/deep/d.bin"]) {
		t.Fatalf("d.bin mismatch")
	}
	_, gdoc, _ := e.Get(did, "a/x.txt", testutil.RunOpts{})
	if testutil.Str(gdoc, "error") != "not_found" {
		t.Fatalf("expected not_found for a/x.txt, got %v", gdoc)
	}
	if !reflect.DeepEqual(entryNames(e.OK("browse", did, "z/moved")), []nameKind{{"b", "folder"}, {"empty", "folder"}, {"x.txt", "file"}}) {
		t.Fatalf("z/moved entries mismatch")
	}
	if len(testutil.Slice(e.OK("browse", did, "z/moved/empty"), "entries")) != 0 {
		t.Fatalf("expected empty z/moved/empty")
	}
	e.Err("not_found", "browse", did, "a")

	// renaming an empty explicit folder; the parent of a moved folder stays
	e.OK("folder-rename", did, "z/moved/empty", "solo/empty2")
	if !reflect.DeepEqual(entryNames(e.OK("browse", did, "solo")), []nameKind{{"empty2", "folder"}}) {
		t.Fatalf("solo entries mismatch")
	}
	e.OK("folder-rename", did, "solo/empty2", "elsewhere")
	if len(testutil.Slice(e.OK("browse", did, "solo"), "entries")) != 0 {
		t.Fatalf("solo is kept, empty")
	}

	// refusals: into itself, onto an existing file/folder, a file source, a missing source
	g = dirGen(e, did)
	e.Err("invalid_argument", "folder-rename", did, "z", "z/inner")
	e.Err("invalid_argument", "folder-rename", did, "z/moved", "z")
	e.Err("conflict", "folder-rename", did, "z/moved", "top.txt")
	e.Err("conflict", "folder-rename", did, "z/moved", "solo")
	e.Err("conflict", "folder-rename", did, "z/moved", "top.txt/x")
	e.Err("invalid_argument", "folder-rename", did, "top.txt", "t2")
	e.Err("not_found", "folder-rename", did, "missing", "m2")
	if dirGen(e, did) != g {
		t.Fatalf("gen changed after refusals")
	}
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy")
	}
}

func TestFolder_ProofCoversTreeRowsAndCacheAdvances(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, _ := setupTree(e, 2)
	e.OK("folder-rename", did, "a", "b2")
	e.OK("delete", did, "top.txt")
	// the cached digest was derived for the new head without a replay
	if proofCacheHead(t, e, did) != dbHead(t, e, did) {
		t.Fatalf("proof cache head mismatch")
	}
	e.OK("browse", did)

	dbPath := filepath.Join(e.State, "okdisk.db")
	saved := filepath.Join(e.Root, "db.saved")
	sqls := []string{
		"DELETE FROM folders WHERE path='b2/empty'",
		fmt.Sprintf("UPDATE trash SET object='%s'", strings.Repeat("0", 64)),
		"DELETE FROM trash_items",
		"UPDATE dirs SET name='other'",
	}
	for _, sql := range sqls {
		copyFile(t, dbPath, saved)
		con := mustOpenSQLite(t, dbPath)
		mustExec(t, con, sql)
		_ = con.Close()
		e.Err("corrupt", "browse", did)
		e.Err("corrupt", "folder-create", did, "q")
		ch := e.OK("check")
		if testutil.Bool(ch, "healthy") {
			t.Fatalf("expected unhealthy for %s", sql)
		}
		d0 := testutil.Slice(ch, "dirs")[0].(map[string]any)
		if testutil.Bool(d0, "index_consistent") {
			t.Fatalf("expected index_consistent=false for %s", sql)
		}
		copyFile(t, saved, dbPath)
	}
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy")
	}
}

// --- BinTest (9 tests) ---

func TestBin_GroupedFolderBrowseAndRestoreAfterRebuild(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, files := setupTree(e, 2)
	fileID := testutil.Str(e.OK("delete", did, "a/b/c.txt"), "trash_id")
	nestedID := testutil.Str(e.OK("folder-delete", did, "a/b/deep"), "trash_id")
	implied := "a/implied/empty/deep"
	e.OK("folder-create", did, implied)
	e.PutOK(did, "ab/outside", []byte("outside"))
	outside := testutil.Str(e.OK("delete", did, "ab/outside"), "trash_id")
	parent := testutil.Str(e.OK("folder-delete", did, "a"), "trash_id")

	items := binItems(e)
	if !reflect.DeepEqual(keySet(items), map[string]bool{outside: true, parent: true}) {
		t.Fatalf("unexpected bin items: %v", items)
	}
	if testutil.Int(items[parent], "files") != 3 {
		t.Fatalf("expected parent files=3, got %v", items[parent])
	}
	for _, gone := range []string{fileID, nestedID} {
		e.Err("not_found", "trash-restore", gone)
	}
	e.Err("invalid_path", "trash-browse", parent, "../ab")
	e.Err("not_found", "trash-browse", parent, "ab")
	e.Err("invalid_argument", "trash-browse", outside)

	candidate, _ := e.Rebuild("grouped.db", e.Paths, testutil.RunOpts{ExpectOK: true})
	state := filepath.Join(e.Root, "grouped-state")
	e.OKState(state, "promote", candidate)
	if !reflect.DeepEqual(binItems(e, state), items) {
		t.Fatalf("rebuilt bin items mismatch")
	}
	browse := func(sub ...string) map[string]any {
		args := append([]string{"trash-browse", parent}, sub...)
		return e.OKState(state, args...)
	}
	if !reflect.DeepEqual(entryNames(browse()), []nameKind{{"b", "folder"}, {"empty", "folder"}, {"implied", "folder"}, {"x.txt", "file"}}) {
		t.Fatalf("trash-browse root mismatch: %v", entryNames(browse()))
	}
	if len(testutil.Slice(browse("empty"), "entries")) != 0 {
		t.Fatalf("expected empty trash-browse empty")
	}
	if !reflect.DeepEqual(entryNames(browse("implied/empty")), []nameKind{{"deep", "folder"}}) {
		t.Fatalf("trash-browse implied/empty mismatch")
	}
	if !reflect.DeepEqual(entryNames(browse("b")), []nameKind{{"deep", "folder"}, {"c.txt", "file"}}) {
		t.Fatalf("trash-browse b mismatch")
	}
	deepEntries := testutil.Slice(browse("b/deep"), "entries")
	if len(deepEntries) != 1 {
		t.Fatalf("expected 1 entry in b/deep, got %v", deepEntries)
	}
	entry := deepEntries[0].(map[string]any)
	if testutil.Str(entry, "path") != "b/deep/d.bin" || testutil.Str(entry, "sha256") != testutil.SHA256Hex(files["a/b/deep/d.bin"]) {
		t.Fatalf("b/deep entry mismatch: %v", entry)
	}

	e.OKState(state, "trash-restore", parent)
	for p, data := range files {
		if !bytes.Equal(getBytes(e, did, p, state), data) {
			t.Fatalf("restored %s mismatch", p)
		}
	}
	if !reflect.DeepEqual(keySet(binItems(e, state)), map[string]bool{outside: true}) {
		t.Fatalf("expected only outside in bin")
	}
	if !testutil.Bool(e.OKState(state, "check"), "healthy") {
		t.Fatalf("expected healthy")
	}
}

func TestBin_RebuildPreservesLegacyFolderTrashSemantics(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, files := setupTree(e, 2)
	fileID := testutil.Str(e.OK("delete", did, "a/b/c.txt"), "trash_id")
	folder := e.OK("folder-delete", did, "a")
	folderGen := testutil.Int64(folder, "generation")
	folderTID := testutil.Str(folder, "trash_id")

	// Synthesize the historical spelling in the final committed record. Rebuild is
	// store-only: no live DB or proof digest from the new fold is used.
	for _, sid := range testutil.StringSlice(e.DirStatus(did), "stores") {
		commit := filepath.Join(e.StorePath(sid), "dirs", did, "commits", fmt.Sprintf("%020d.json", folderGen))
		raw, err := os.ReadFile(commit)
		if err != nil {
			t.Fatalf("read commit: %v", err)
		}
		if !bytes.Contains(raw, []byte(`"op":"trash_subtree"`)) {
			t.Fatalf("expected trash_subtree in commit: %s", raw)
		}
		if err := os.Chmod(commit, 0o600); err != nil {
			t.Fatalf("chmod commit: %v", err)
		}
		replaced := bytes.ReplaceAll(raw, []byte(`"op":"trash_subtree"`), []byte(`"op":"trash_folder"`))
		if err := os.WriteFile(commit, replaced, 0o600); err != nil {
			t.Fatalf("write commit: %v", err)
		}
	}
	candidate, _ := e.Rebuild("legacy-grouping.db", e.Paths, testutil.RunOpts{ExpectOK: true})
	state := filepath.Join(e.Root, "legacy-grouping-state")
	e.OKState(state, "promote", candidate)
	if !reflect.DeepEqual(keySet(binItems(e, state)), map[string]bool{fileID: true, folderTID: true}) {
		t.Fatalf("legacy grouping bin items mismatch")
	}
	e.OKState(state, "trash-restore", folderTID)
	e.Get(did, "a/b/c.txt", testutil.RunOpts{State: &state, ExpectErr: "not_found"})
	e.OKState(state, "trash-restore", fileID)
	if !bytes.Equal(getBytes(e, did, "a/b/c.txt", state), files["a/b/c.txt"]) {
		t.Fatalf("a/b/c.txt mismatch")
	}
}

func TestBin_GroupedFolderDeleteRollsForwardAtomically(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, files := setupTree(e, 2)
	fileID := testutil.Str(e.OK("delete", did, "a/b/c.txt"), "trash_id")
	code, _ := e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "after_prepare"}}, "folder-delete", did, "a")
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	if !reflect.DeepEqual(keySet(binItems(e)), map[string]bool{fileID: true}) {
		t.Fatalf("unexpected bin items after pre-decision crash")
	}
	code, _ = e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "before_finalize"}}, "folder-delete", did, "a")
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	if !testutil.Bool(e.OK("repair", did), "resolved_in_doubt") {
		t.Fatalf("expected resolved_in_doubt=true")
	}
	items := binItems(e)
	if len(items) != 1 {
		t.Fatalf("expected 1 bin item, got %v", items)
	}
	var item map[string]any
	for _, v := range items {
		item = v
	}
	if testutil.Str(item, "path") != "a" || testutil.Int(item, "files") != 3 {
		t.Fatalf("unexpected bin item: %v", item)
	}
	e.OK("trash-restore", testutil.Str(item, "id"))
	for p, data := range files {
		if !bytes.Equal(getBytes(e, did, p), data) {
			t.Fatalf("restored %s mismatch", p)
		}
	}
}

func TestBin_GroupedRmdirAndConflictsPreserveOtherVersions(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, _ := setupTree(e, 2)
	e.PutOK(did, "solo/old", []byte("old"))
	e.OK("delete", did, "solo/old")
	tid := testutil.Str(e.OK("rmdir", did, "solo"), "trash_id")
	if !reflect.DeepEqual(entryNames(e.OK("trash-browse", tid)), []nameKind{{"old", "file"}}) {
		t.Fatalf("trash-browse solo mismatch")
	}
	e.OK("trash-restore", tid)
	if !bytes.Equal(getBytes(e, did, "solo/old"), []byte("old")) {
		t.Fatalf("solo/old mismatch")
	}

	for _, p := range []string{"test/duplicate", "test/branch", "test/leaf/inner", "test/shared/old"} {
		e.PutOK(did, p, []byte(p))
	}
	dup := testutil.Str(e.OK("delete", did, "test/duplicate"), "trash_id")
	branch := testutil.Str(e.OK("delete", did, "test/branch"), "trash_id")
	leaf := testutil.Str(e.OK("folder-delete", did, "test/leaf"), "trash_id")
	e.OK("folder-delete", did, "test/shared")
	for _, p := range []string{"test/duplicate", "test/branch/new", "test/leaf", "test/shared/new"} {
		e.PutOK(did, p, []byte("new"))
	}
	parent := testutil.Str(e.OK("folder-delete", did, "test"), "trash_id")
	if !reflect.DeepEqual(keySet(binItems(e)), map[string]bool{dup: true, branch: true, leaf: true, parent: true}) {
		t.Fatalf("bin items mismatch: %v", binItems(e))
	}
	if !reflect.DeepEqual(entryNames(e.OK("trash-browse", parent, "shared")), []nameKind{{"new", "file"}, {"old", "file"}}) {
		t.Fatalf("trash-browse parent/shared mismatch")
	}
	e.OK("trash-restore", parent)
	if !bytes.Equal(getBytes(e, did, "test/shared/old"), []byte("test/shared/old")) {
		t.Fatalf("test/shared/old mismatch")
	}
	if !bytes.Equal(getBytes(e, did, "test/shared/new"), []byte("new")) {
		t.Fatalf("test/shared/new mismatch")
	}
	if !bytes.Equal(getBytes(e, did, "test/duplicate"), []byte("new")) {
		t.Fatalf("test/duplicate mismatch")
	}
	for _, tc := range []struct {
		item, target, original string
		isLeaf                 bool
	}{
		{dup, "older-duplicate", "test/duplicate", false},
		{branch, "older-branch", "test/branch", false},
		{leaf, "older-leaf", "test/leaf/inner", true},
	} {
		e.OK("trash-restore", tc.item, tc.target)
		checkPath := tc.target
		if tc.isLeaf {
			checkPath += "/inner"
		}
		if !bytes.Equal(getBytes(e, did, checkPath), []byte(tc.original)) {
			t.Fatalf("%s mismatch", checkPath)
		}
	}
	if len(binItems(e)) != 0 {
		t.Fatalf("expected empty bin, got %v", binItems(e))
	}
}

func TestBin_DeleteFileIntoBinAndRestore(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, files := setupTree(e, 2)
	doc := e.OK("delete", did, "a/x.txt")
	tid := testutil.Str(doc, "trash_id")
	_, gdoc, _ := e.Get(did, "a/x.txt", testutil.RunOpts{})
	if testutil.Str(gdoc, "error") != "not_found" {
		t.Fatalf("expected not_found, got %v", gdoc)
	}
	if !reflect.DeepEqual(entryNames(e.OK("browse", did, "a")), []nameKind{{"b", "folder"}, {"empty", "folder"}}) {
		t.Fatalf("browse a mismatch")
	}
	items := binItems(e)
	if !reflect.DeepEqual(keySet(items), map[string]bool{tid: true}) {
		t.Fatalf("bin items mismatch: %v", items)
	}
	it := items[tid]
	if testutil.Str(it, "dir") != did ||
		testutil.Str(it, "path") != "a/x.txt" ||
		testutil.Str(it, "kind") != "file" ||
		testutil.Int(it, "files") != 1 ||
		testutil.Int(it, "size") != len(files["a/x.txt"]) {
		t.Fatalf("bin item mismatch: %v", it)
	}
	if testutil.Str(it, "dir_name") != "docs" {
		t.Fatalf("expected dir_name=docs, got %v", it)
	}
	if testutil.Int64(it, "deleted_generation") != testutil.Int64(doc, "generation") {
		t.Fatalf("deleted_generation mismatch: %v vs %v", it, doc)
	}

	// the payload is still on every member
	for _, sid := range testutil.StringSlice(e.DirStatus(did), "stores") {
		if !pathExists(e.ObjPath(e.StorePath(sid), testutil.SHA256Hex(files["a/x.txt"]))) {
			t.Fatalf("payload missing on store %s", sid)
		}
	}
	r := e.OK("trash-restore", tid)
	if testutil.Str(r, "path") != "a/x.txt" || testutil.Str(r, "kind") != "file" {
		t.Fatalf("restore mismatch: %v", r)
	}
	if !bytes.Equal(getBytes(e, did, "a/x.txt"), files["a/x.txt"]) {
		t.Fatalf("restored bytes mismatch")
	}
	if len(binItems(e)) != 0 {
		t.Fatalf("expected empty bin")
	}
	e.Err("not_found", "trash-restore", tid)
	e.Err("invalid_argument", "trash-restore", "not-an-id")
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy")
	}
}

func TestBin_RestoreNeverOverwrites(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, files := setupTree(e, 2)
	tid := testutil.Str(e.OK("delete", did, "a/x.txt"), "trash_id")
	e.PutOK(did, "a/x.txt", []byte("newer content"))
	g := dirGen(e, did)
	e.Err("conflict", "trash-restore", tid)
	if dirGen(e, did) != g {
		t.Fatalf("gen changed on conflict")
	}
	if !bytes.Equal(getBytes(e, did, "a/x.txt"), []byte("newer content")) {
		t.Fatalf("newer content overwritten")
	}
	if _, ok := binItems(e)[tid]; !ok {
		t.Fatalf("tid missing from bin")
	}
	// a folder now occupying the target, or a file as its parent, also refuses
	e.Err("conflict", "trash-restore", tid, "a/b")
	e.Err("conflict", "trash-restore", tid, "top.txt/x.txt")

	// restore to another path instead
	r := e.OK("trash-restore", tid, "a/x (restored).txt")
	if testutil.Str(r, "original_path") != "a/x.txt" {
		t.Fatalf("expected original_path=a/x.txt, got %v", r)
	}
	if !bytes.Equal(getBytes(e, did, "a/x (restored).txt"), files["a/x.txt"]) {
		t.Fatalf("restored content mismatch")
	}
	if !bytes.Equal(getBytes(e, did, "a/x.txt"), []byte("newer content")) {
		t.Fatalf("newer content mismatch")
	}

	// folders: an existing folder at the target refuses, nothing is merged
	ftid := testutil.Str(e.OK("folder-delete", did, "a/b"), "trash_id")
	e.OK("folder-create", did, "a/b")
	e.Err("conflict", "trash-restore", ftid)
	e.OK("trash-restore", ftid, "a/b-old")
	if !bytes.Equal(getBytes(e, did, "a/b-old/deep/d.bin"), files["a/b/deep/d.bin"]) {
		t.Fatalf("a/b-old/deep/d.bin mismatch")
	}
	if len(testutil.Slice(e.OK("browse", did, "a/b"), "entries")) != 0 {
		t.Fatalf("expected a/b to remain empty")
	}
}

func TestBin_FolderDeleteAndRestore(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, files := setupTree(e, 2)
	doc := e.OK("folder-delete", did, "a")
	tid := testutil.Str(doc, "trash_id")
	if !reflect.DeepEqual(entryNames(e.OK("browse", did)), []nameKind{{"solo", "folder"}, {"top.txt", "file"}}) {
		t.Fatalf("root browse mismatch")
	}
	if !reflect.DeepEqual(fileSetFromList(e.OK("list", did)), map[string]bool{"top.txt": true}) {
		t.Fatalf("list mismatch")
	}
	it := binItems(e)[tid]
	wantSize := 0
	for k, v := range files {
		if strings.HasPrefix(k, "a/") {
			wantSize += len(v)
		}
	}
	if testutil.Str(it, "kind") != "folder" || testutil.Str(it, "path") != "a" || testutil.Int(it, "files") != 3 || testutil.Int(it, "size") != wantSize {
		t.Fatalf("folder bin item mismatch: %v", it)
	}

	// deleting an empty explicit folder; its parent stays
	etid := testutil.Str(e.OK("folder-delete", did, "solo"), "trash_id")
	if testutil.Int(binItems(e)[etid], "files") != 0 {
		t.Fatalf("expected files=0 for solo")
	}
	e.Err("not_found", "folder-delete", did, "solo")
	e.Err("invalid_argument", "folder-delete", did, "top.txt")

	e.OK("trash-restore", tid)
	if !reflect.DeepEqual(fileSetFromList(e.OK("list", did)), keySet(files)) {
		t.Fatalf("files not restored")
	}
	if len(testutil.Slice(e.OK("browse", did, "a/empty"), "entries")) != 0 {
		t.Fatalf("empty subfolder restored")
	}
	for k, v := range files {
		if !bytes.Equal(getBytes(e, did, k), v) {
			t.Fatalf("%s bytes mismatch", k)
		}
	}
	e.OK("trash-restore", etid)
	if len(testutil.Slice(e.OK("browse", did, "solo"), "entries")) != 0 {
		t.Fatalf("solo not empty")
	}
	// deleting the last file keeps its folder
	e.OK("delete", did, "a/b/deep/d.bin")
	if len(testutil.Slice(e.OK("browse", did, "a/b/deep"), "entries")) != 0 {
		t.Fatalf("a/b/deep not empty")
	}
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy")
	}
}

func TestBin_CleanupKeepsBinPayload(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, files := setupTree(e, 2)
	t1 := testutil.Str(e.OK("delete", did, "top.txt"), "trash_id")
	t2 := testutil.Str(e.OK("folder-delete", did, "a"), "trash_id")
	e.PutOK(did, "solo/v", []byte("v1"))
	e.PutOK(did, "solo/v", []byte("v2")) // v1 is now garbage
	plan := e.OK("cleanup-plan")
	objs := make(map[string]bool)
	for _, x := range testutil.Slice(plan, "items") {
		it := x.(map[string]any)
		if testutil.Str(it, "kind") == "object" {
			objs[filepath.Base(testutil.Str(it, "path"))] = true
		}
	}
	if !objs[testutil.SHA256Hex([]byte("v1"))] {
		t.Fatalf("expected v1 in cleanup plan")
	}
	for _, v := range files {
		if objs[testutil.SHA256Hex(v)] {
			t.Fatalf("a bin payload must never be planned")
		}
	}
	e.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy")
	}
	e.OK("trash-restore", t1)
	e.OK("trash-restore", t2)
	for k, v := range files {
		if !bytes.Equal(getBytes(e, did, k), v) {
			t.Fatalf("%s mismatch", k)
		}
	}
}

func TestBin_BinOfOneDirectoryIsAdminGlobal(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, _ := setupTree(e, 2)
	other := testutil.Str(e.Mkdir("other", 1), "id")
	e.PutOK(other, "o.txt", []byte("o"))
	tOther := testutil.Str(e.OK("delete", other, "o.txt"), "trash_id")
	tDocs := testutil.Str(e.OK("delete", did, "top.txt"), "trash_id")
	items := binItems(e)
	gotDirs := make(map[string]string, len(items))
	for k, v := range items {
		gotDirs[k] = testutil.Str(v, "dir")
	}
	wantDirs := map[string]string{tOther: other, tDocs: did}
	if !reflect.DeepEqual(gotDirs, wantDirs) {
		t.Fatalf("bin dirs mismatch: got %v want %v", gotDirs, wantDirs)
	}
	e.OK("trash-restore", tOther)
	if !bytes.Equal(getBytes(e, other, "o.txt"), []byte("o")) {
		t.Fatalf("o.txt mismatch")
	}
}

// --- PurgeTest (8 tests) ---

func TestPurge_SinglePurgeCleanupRebuildAndUnregister(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	e.RegisterAll()
	a := testutil.Str(e.Mkdir("archive", 1), "id")
	b := testutil.Str(e.Mkdir("live", 1), "id")
	shared, unique := []byte("shared"), []byte("unique")
	e.PutOK(a, "group/shared", shared)
	e.PutOK(a, "group/unique", unique)
	e.PutOK(b, "replacement", shared)
	obsolete := testutil.Str(e.OK("delete", b, "replacement"), "trash_id")
	e.PutOK(b, "replacement", shared)
	e.OK("trash-purge", obsolete)
	if !bytes.Equal(getBytes(e, b, "replacement"), shared) {
		t.Fatalf("replacement mismatch")
	}

	nested := testutil.Str(e.OK("folder-delete", a, "group"), "trash_id")
	whole := testutil.Str(e.OK("dir-delete", a), "trash_id")
	e.Err("not_found", "trash-purge", nested)
	e.OK("trash-purge", whole)
	if len(binItems(e)) != 0 {
		t.Fatalf("expected empty bin")
	}
	e.Err("not_found", "browse", a)
	e.Err("not_found", "trash-browse", whole)
	for _, item := range []string{obsolete, nested, whole} {
		e.Err("not_found", "trash-restore", item)
	}
	status := e.OK("status")
	if len(testutil.Slice(status, "trashed_dirs")) != 0 {
		t.Fatalf("expected empty trashed_dirs, got %v", status["trashed_dirs"])
	}
	dead := testutil.Slice(status, "purged_dirs")[0].(map[string]any)
	if testutil.Str(dead, "id") != a {
		t.Fatalf("expected purged dir %s, got %v", a, dead)
	}

	for i := 0; i < 2; i++ { // normal cleanup quarantine, then physical purge
		plan := e.OK("cleanup-plan")
		e.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	}
	for _, p := range e.Paths {
		if pathExists(e.ObjPath(p, testutil.SHA256Hex(unique))) {
			t.Fatalf("unique object still exists on %s", p)
		}
	}
	if !bytes.Equal(getBytes(e, b, "replacement"), shared) {
		t.Fatalf("shared object damaged")
	}

	cand, _ := e.Rebuild("purged.db", e.Paths, testutil.RunOpts{ExpectOK: true})
	e.OK("promote", cand)
	if len(binItems(e)) != 0 {
		t.Fatalf("expected empty bin after promote")
	}
	e.Err("not_found", "browse", a)
	for _, item := range []string{obsolete, nested, whole} {
		e.Err("not_found", "trash-restore", item)
	}
	if !bytes.Equal(getBytes(e, b, "replacement"), shared) {
		t.Fatalf("shared object mismatch after promote")
	}

	old := testutil.StringSlice(dead, "stores")[0]
	path := e.StorePath(old)
	before := mustSnapshot(t, path)
	e.OK("unregister", old)
	assertEqualSnapshots(t, mustSnapshot(t, path), before, "unregistered store untouched")
	if len(binItems(e)) != 0 {
		t.Fatalf("expected empty bin")
	}
	purgedStores := testutil.StringSlice(testutil.Slice(e.OK("status"), "purged_dirs")[0].(map[string]any), "stores")
	if !reflect.DeepEqual(purgedStores, []string{old}) {
		t.Fatalf("expected purged_dirs[0].stores=[%s], got %v", old, purgedStores)
	}
	plan := e.OK("cleanup-plan")
	e.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	if !bytes.Equal(getBytes(e, b, "replacement"), shared) {
		t.Fatalf("shared object mismatch after unregister cleanup")
	}
}

func TestPurge_PurgedReplicasCanBeRemovedOneByOne(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	e.AddStoreDir("s3")
	e.RegisterAll()
	directory := e.Mkdir("archive", 2)
	did := testutil.Str(directory, "id")
	stores := testutil.StringSlice(directory, "stores")
	retired, survivor := stores[0], stores[1]
	var rest []string
	for _, s := range e.IDs {
		if s != retired && s != survivor {
			rest = append(rest, s)
		}
	}
	target, other := rest[0], rest[1]

	data := []byte("shared across directories")
	e.PutOK(did, "shared", data)
	e.OK("rebalance", did, retired, target)

	// Put a live reference on the unaffected store before releasing the archive's replicas.
	hidden := []string{e.StorePath(retired), e.StorePath(survivor), e.StorePath(target)}
	for _, p := range hidden {
		e.Hide(p)
	}
	live := testutil.Str(e.Mkdir("live", 1), "id")
	if !reflect.DeepEqual(testutil.StringSlice(e.DirStatus(live), "stores"), []string{other}) {
		t.Fatalf("expected live on [other]")
	}
	e.PutOK(live, "shared", data)
	for _, p := range hidden {
		e.Unhide(p)
	}

	deleted := testutil.Str(e.OK("dir-delete", did), "trash_id")
	e.Err("conflict", "unregister", survivor)
	e.OK("trash-purge", deleted)

	for _, sid := range []string{survivor, target} {
		e.OK("unregister", sid)
		plan := e.OK("cleanup-plan")
		e.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
		if !bytes.Equal(getBytes(e, live, "shared"), data) {
			t.Fatalf("live/shared damaged after unregister %s", sid)
		}
	}

	retiredPath := filepath.Join(e.StorePath(retired), "dirs", did, "commits")
	matches, _ := filepath.Glob(filepath.Join(retiredPath, "*.json"))
	if len(matches) == 0 {
		t.Fatalf("expected commits in retired store")
	}
	otherTmp := filepath.Join(e.StorePath(other), "tmp", "discard-me")
	if err := os.WriteFile(otherTmp, []byte("unused temp"), 0o600); err != nil {
		t.Fatalf("write otherTmp: %v", err)
	}
	plan := e.OK("cleanup-plan")
	e.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	if pathExists(otherTmp) {
		t.Fatalf("otherTmp should have been cleaned up")
	}
	matches, _ = filepath.Glob(filepath.Join(retiredPath, "*.json"))
	if len(matches) == 0 {
		t.Fatalf("retired commits should remain")
	}
	if !bytes.Equal(getBytes(e, live, "shared"), data) {
		t.Fatalf("live/shared mismatch")
	}

	// Losing the entire retired tree (including its fence) must not expose the
	// store's objects or quarantine. A store with only the broadcast hint is safe.
	if err := os.RemoveAll(filepath.Dir(retiredPath)); err != nil {
		t.Fatalf("remove retired dir tree: %v", err)
	}
	seeds := make(map[string][2]string)
	for _, sid := range []string{retired, other} {
		store := e.StorePath(sid)
		if !pathExists(filepath.Join(store, "catalog", did+".json")) {
			t.Fatalf("expected catalog hint on %s", sid)
		}
		if pathExists(filepath.Join(store, "dirs", did)) {
			t.Fatalf("expected no dirs/%s on %s", did, sid)
		}
		digest := testutil.SHA256Hex([]byte("unattributed after tree loss"))
		obj := e.ObjPath(store, digest)
		if err := os.MkdirAll(filepath.Dir(obj), 0o700); err != nil {
			t.Fatalf("mkdir obj parent: %v", err)
		}
		if err := os.WriteFile(obj, []byte("unattributed after tree loss"), 0o600); err != nil {
			t.Fatalf("write obj: %v", err)
		}
		q := filepath.Join(store, "trash", strings.Repeat("a", 32), fmt.Sprintf("objects_%s_%s", digest[:2], digest))
		if err := os.MkdirAll(filepath.Dir(q), 0o700); err != nil {
			t.Fatalf("mkdir trash parent: %v", err)
		}
		if err := os.WriteFile(q, []byte("unattributed after tree loss"), 0o600); err != nil {
			t.Fatalf("write trash item: %v", err)
		}
		seeds[sid] = [2]string{obj, q}
	}

	plan = e.OK("cleanup-plan")
	otherKinds := make(map[string]bool)
	for _, x := range testutil.Slice(plan, "items") {
		it := x.(map[string]any)
		st := testutil.Str(it, "store")
		k := testutil.Str(it, "kind")
		if st == retired && (k == "object" || k == "purge") {
			t.Fatalf("retired store must not expose object/purge: %v", it)
		}
		if st == other {
			otherKinds[k] = true
		}
	}
	if !reflect.DeepEqual(otherKinds, map[string]bool{"object": true, "purge": true}) {
		t.Fatalf("expected object+purge on other, got %v", otherKinds)
	}
	e.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	for _, p := range seeds[retired] {
		if !pathExists(p) {
			t.Fatalf("retired seed %s should still exist", p)
		}
	}
	for _, p := range seeds[other] {
		if pathExists(p) {
			t.Fatalf("other seed %s should be deleted", p)
		}
	}
	if !bytes.Equal(getBytes(e, live, "shared"), data) {
		t.Fatalf("live/shared damaged")
	}
}

func TestPurge_EmptyAfterLastStoreRemovedRequiresDurablePurgeEvidence(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	e.RegisterAll()
	gone := e.Mkdir("z-archive", 1)
	live := e.Mkdir("a-live", 1)
	if reflect.DeepEqual(testutil.StringSlice(gone, "stores"), testutil.StringSlice(live, "stores")) {
		t.Fatalf("expected different stores for gone and live")
	}
	did := testutil.Str(gone, "id")
	e.OK("trash-purge", testutil.Str(e.OK("dir-delete", did), "trash_id"))
	e.OK("unregister", testutil.StringSlice(gone, "stores")[0])
	liveID := testutil.Str(live, "id")
	e.PutOK(liveID, "file", []byte("live"))
	item := testutil.Str(e.OK("delete", liveID, "file"), "trash_id")
	if err := os.RemoveAll(filepath.Join(e.State, "proof")); err != nil {
		t.Fatalf("remove proof dir: %v", err)
	}

	dbPath := filepath.Join(e.State, "okdisk.db")
	key := "detached_purge/" + did
	db := mustOpenSQLite(t, dbPath)
	receipt := mustQuery(t, db, "SELECT value FROM meta WHERE key=?", key)[0][0]
	mustExec(t, db, "DELETE FROM meta WHERE key=?", key)
	_ = db.Close()

	if testutil.Int(e.Err("corrupt", "trash-empty"), "purged") != 0 {
		t.Fatalf("expected purged=0")
	}
	if _, ok := binItems(e)[item]; !ok {
		t.Fatalf("expected item still in bin")
	}

	db = mustOpenSQLite(t, dbPath)
	mustExec(t, db, "INSERT INTO meta VALUES(?,?)", key, receipt)
	mustExec(t, db, "UPDATE dirs SET name='damaged' WHERE dir_id=?", did)
	_ = db.Close()

	if testutil.Int(e.Err("corrupt", "trash-empty"), "purged") != 0 {
		t.Fatalf("expected purged=0")
	}
	e.Err("corrupt", "cleanup-plan")
	if _, ok := binItems(e)[item]; !ok {
		t.Fatalf("expected item still in bin")
	}

	db = mustOpenSQLite(t, dbPath)
	mustExec(t, db, "UPDATE dirs SET name='z-archive' WHERE dir_id=?", did)
	_ = db.Close()

	if testutil.Int(e.OK("trash-empty"), "purged") != 1 {
		t.Fatalf("expected purged=1")
	}
	if len(binItems(e)) != 0 {
		t.Fatalf("expected empty bin")
	}
}

func TestPurge_CorruptPurgeFlagDoesNotReleaseLiveAssignment(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	e.RegisterAll()
	directory := e.Mkdir("live", 1)
	db := mustOpenSQLite(t, filepath.Join(e.State, "okdisk.db"))
	mustExec(t, db, "UPDATE dirs SET trash_id='purged' WHERE dir_id=?", testutil.Str(directory, "id"))
	_ = db.Close()
	e.Err("corrupt", "unregister", testutil.StringSlice(directory, "stores")[0])
}

func TestPurge_EmptyGroupsByDirectoryAndReportsPartialFailure(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	e.RegisterAll()
	a := testutil.Str(e.Mkdir("a-first", 1), "id")
	b := testutil.Str(e.Mkdir("b-second", 2), "id")
	for _, directory := range []string{a, b} {
		e.PutOK(directory, "file", []byte("data"))
		e.OK("delete", directory, "file")
		e.OK("folder-create", directory, "folder")
		e.OK("folder-delete", directory, "folder")
	}
	whole := testutil.Str(e.OK("dir-delete", b), "trash_id")
	if len(binItems(e)) != 3 {
		t.Fatalf("expected 3 bin items, got %d", len(binItems(e)))
	}
	member := testutil.StringSlice(e.DirStatus(a), "stores")[0]
	db := mustOpenSQLite(t, filepath.Join(e.State, "okdisk.db"))
	fail := mustQuery(t, db, "SELECT store_id FROM members WHERE dir_id=? AND store_id!=?", b, member)[0][0].(string)
	_ = db.Close()

	_, result := e.Run(testutil.RunOpts{
		ExpectErr: "replica_unavailable",
		ExtraEnv:  map[string]string{"OKDISK_FAIL_STORE": fail},
	}, "trash-empty")
	if testutil.Int(result, "purged") != 2 {
		t.Fatalf("expected purged=2, got %v", result)
	}
	if !reflect.DeepEqual(keySet(binItems(e)), map[string]bool{whole: true}) {
		t.Fatalf("expected only whole in bin, got %v", binItems(e))
	}
	if testutil.Int(e.OK("trash-empty"), "purged") != 1 {
		t.Fatalf("expected purged=1")
	}
	if testutil.Int(e.OK("trash-empty"), "purged") != 0 {
		t.Fatalf("expected purged=0")
	}
	if len(binItems(e)) != 0 {
		t.Fatalf("expected empty bin")
	}
}

func TestPurge_EmptyRecoversInDoubtAndReplaysFromStores(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, _ := setupTree(e, 2)
	f := testutil.Str(e.OK("delete", did, "top.txt"), "trash_id")
	group := testutil.Str(e.OK("folder-delete", did, "a"), "trash_id")
	code, _ := e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "after_pending"}}, "trash-empty")
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	errDoc := e.Err("in_doubt", "trash-empty")
	if testutil.Int(errDoc, "purged") != 0 {
		t.Fatalf("expected purged=0, got %v", errDoc)
	}
	if len(testutil.Str(errDoc, "txid")) != 32 {
		t.Fatalf("expected 32-char txid, got %v", errDoc)
	}
	e.OK("repair", did)
	if len(binItems(e)) != 0 {
		t.Fatalf("expected empty bin")
	}
	candidate, _ := e.Rebuild("empty.db", e.Paths, testutil.RunOpts{ExpectOK: true})
	e.OK("promote", candidate)
	if len(binItems(e)) != 0 {
		t.Fatalf("expected empty bin after promote")
	}
	for _, item := range []string{f, group} {
		e.Err("not_found", "trash-restore", item)
	}
	foundSolo := false
	for _, nk := range entryNames(e.OK("browse", did)) {
		if nk == (nameKind{"solo", "folder"}) {
			foundSolo = true
		}
	}
	if !foundSolo {
		t.Fatalf("expected solo folder in browse")
	}
}

func TestPurge_EmptyChecksMissingItemAndStaleHead(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	e.RegisterAll()
	d := testutil.Str(e.Mkdir("docs", 1), "id")
	e.PutOK(d, "file", []byte("data"))
	beforeDelete := filepath.Join(e.Root, "before-delete.db")
	dbPath := filepath.Join(e.State, "okdisk.db")
	sqliteBackup(t, dbPath, beforeDelete)

	item := testutil.Str(e.OK("delete", d, "file"), "trash_id")
	db := mustOpenSQLite(t, dbPath)
	mustExec(t, db, "DELETE FROM trash_items WHERE trash_id=?", item)
	_ = db.Close()
	if testutil.Int(e.Err("corrupt", "trash-empty"), "purged") != 0 {
		t.Fatalf("expected purged=0")
	}

	db = mustOpenSQLite(t, dbPath)
	mustExec(t, db, "DELETE FROM dirs WHERE dir_id=?", d)
	_ = db.Close()
	if testutil.Int(e.Err("conflict", "trash-empty"), "purged") != 0 {
		t.Fatalf("expected purged=0")
	}

	sqliteRestore(t, beforeDelete, dbPath)
	if testutil.Int(e.Err("conflict", "trash-empty"), "purged") != 0 {
		t.Fatalf("expected purged=0")
	}
}

func TestPurge_EmptyRefusesHintOnlyMissingDirectory(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	e.RegisterAll()
	missing := testutil.Str(e.Mkdir("missing", 1), "id")
	store := e.StorePath(testutil.StringSlice(e.DirStatus(missing), "stores")[0])
	e.OK("dir-delete", missing)
	if !pathExists(filepath.Join(store, "catalog", missing+".json")) {
		t.Fatalf("expected catalog hint file")
	}
	if err := os.RemoveAll(filepath.Join(store, "dirs", missing)); err != nil {
		t.Fatalf("remove dirs/missing: %v", err)
	}
	present := testutil.Str(e.Mkdir("present", 1), "id")
	e.OK("folder-create", present, "safe")
	keep := testutil.Str(e.OK("folder-delete", present, "safe"), "trash_id")

	db := mustOpenSQLite(t, filepath.Join(e.State, "okdisk.db"))
	mustExec(t, db, "DELETE FROM dirs WHERE dir_id=?", missing)
	_ = db.Close()
	if testutil.Int(e.Err("conflict", "trash-empty"), "purged") != 0 {
		t.Fatalf("expected purged=0")
	}
	if !reflect.DeepEqual(keySet(binItems(e)), map[string]bool{keep: true}) {
		t.Fatalf("expected only keep in bin")
	}
}

func TestPurge_EmptyBinAndFreeSpaceWithTwoMissingStores(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	ids := e.RegisterAll()
	s1, s2, s3 := ids[0], ids[1], ids[2]
	p1, p2, p3 := e.StorePath(s1), e.StorePath(s2), e.StorePath(s3)

	// Put dAllGone on [s1, s2] by hiding s3 during mkdir.
	e.Hide(p3)
	dAllGone := testutil.Str(e.Mkdir("gone-dir", 2), "id")
	e.PutOK(dAllGone, "a.bin", []byte("only-on-missing-stores"))
	e.Unhide(p3)

	// Put dMixed on [s1, s3] by hiding s2 during mkdir.
	e.Hide(p2)
	dMixed := testutil.Str(e.Mkdir("mixed-dir", 2), "id")
	mixedData := []byte("mixed-store-payload-to-free-on-s3")
	e.PutOK(dMixed, "m.bin", mixedData)
	e.Unhide(p2)

	// Put dLive on [s3] by hiding s1 and s2 during mkdir.
	e.Hide(p1)
	e.Hide(p2)
	dLive := testutil.Str(e.Mkdir("live-dir", 1), "id")
	liveKeep := []byte("live-keep-data")
	liveBin := []byte("live-bin-data-to-free")
	e.PutOK(dLive, "keep.txt", liveKeep)
	e.PutOK(dLive, "bin.txt", liveBin)
	e.Unhide(p1)
	e.Unhide(p2)

	// Move dAllGone, dMixed, and dLive/bin.txt into the Recycle Bin.
	e.OK("dir-delete", dAllGone)
	e.OK("dir-delete", dMixed)
	e.OK("delete", dLive, "bin.txt")
	if len(binItems(e)) != 3 {
		t.Fatalf("expected 3 bin items, got %d", len(binItems(e)))
	}

	// Simulate two stores missing from the filesystem.
	if err := os.RemoveAll(p1); err != nil {
		t.Fatalf("remove s1: %v", err)
	}
	if err := os.RemoveAll(p2); err != nil {
		t.Fatalf("remove s2: %v", err)
	}

	// Emptying the Recycle Bin must succeed despite missing stores.
	if got := testutil.Int(e.OK("trash-empty"), "purged"); got != 3 {
		t.Fatalf("expected purged=3, got %d", got)
	}
	if len(binItems(e)) != 0 {
		t.Fatalf("expected empty bin after trash-empty, got %v", binItems(e))
	}
	if got := testutil.Int(e.OK("trash-empty"), "purged"); got != 0 {
		t.Fatalf("expected purged=0 on repeat trash-empty, got %d", got)
	}

	// Both missing stores can now be unregistered.
	e.OK("unregister", s1)
	e.OK("unregister", s2)

	// Consistency check must be healthy.
	chk := e.OK("check")
	if !testutil.Bool(chk, "healthy") {
		t.Fatalf("expected healthy check after removing missing stores: %v", chk)
	}

	// Cleanup must reclaim the purged objects from the surviving online store s3.
	for i := 0; i < 2; i++ {
		plan := e.OK("cleanup-plan")
		e.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	}
	if pathExists(e.ObjPath(p3, testutil.SHA256Hex(mixedData))) {
		t.Fatalf("mixedData object should have been freed on s3")
	}
	if pathExists(e.ObjPath(p3, testutil.SHA256Hex(liveBin))) {
		t.Fatalf("liveBin object should have been freed on s3")
	}
	if !bytes.Equal(getBytes(e, dLive, "keep.txt"), liveKeep) {
		t.Fatalf("live keep.txt damaged")
	}
}

func TestPurge_UnregisterMissingStoresFirstBreaksDeadlock(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	ids := e.RegisterAll()
	s1, s2, s3 := ids[0], ids[1], ids[2]
	p1, p2, p3 := e.StorePath(s1), e.StorePath(s2), e.StorePath(s3)

	e.Hide(p3)
	dAllGone := testutil.Str(e.Mkdir("gone-dir", 2), "id")
	e.PutOK(dAllGone, "a.bin", []byte("gone-payload"))
	e.Unhide(p3)

	e.Hide(p2)
	dMixed := testutil.Str(e.Mkdir("mixed-dir", 2), "id")
	mixedData := []byte("mixed-payload-freed-via-unregister")
	e.PutOK(dMixed, "m.bin", mixedData)
	e.Unhide(p2)

	e.Hide(p1)
	e.Hide(p2)
	dLive := testutil.Str(e.Mkdir("live-dir", 1), "id")
	liveKeep := []byte("live-stays-safe")
	e.PutOK(dLive, "keep.txt", liveKeep)
	e.Unhide(p1)
	e.Unhide(p2)

	e.OK("dir-delete", dAllGone)
	e.OK("dir-delete", dMixed)

	// Remove s1 and s2 from disk and unregister them directly without emptying the bin first.
	if err := os.RemoveAll(p1); err != nil {
		t.Fatalf("remove s1: %v", err)
	}
	if err := os.RemoveAll(p2); err != nil {
		t.Fatalf("remove s2: %v", err)
	}

	e.OK("unregister", s1)
	e.OK("unregister", s2)

	if len(binItems(e)) != 0 {
		t.Fatalf("expected empty bin after removing missing stores, got %v", binItems(e))
	}
	chk := e.OK("check")
	if !testutil.Bool(chk, "healthy") {
		t.Fatalf("expected healthy check after removing missing stores: %v", chk)
	}

	for i := 0; i < 2; i++ {
		plan := e.OK("cleanup-plan")
		e.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	}
	if pathExists(e.ObjPath(p3, testutil.SHA256Hex(mixedData))) {
		t.Fatalf("mixedData object should have been freed on s3")
	}
	if !bytes.Equal(getBytes(e, dLive, "keep.txt"), liveKeep) {
		t.Fatalf("live keep.txt damaged")
	}
}

func TestPurge_SinglePurgeLiveDirAndCrashRecoveryWithMissingStore(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	ids := e.RegisterAll()
	s1, s2, s3 := ids[0], ids[1], ids[2]
	p1, p2, p3 := e.StorePath(s1), e.StorePath(s2), e.StorePath(s3)

	// Live directory on [s1, s3] with deleted files.
	e.Hide(p2)
	dLive := testutil.Str(e.Mkdir("live-r2", 2), "id")
	e.PutOK(dLive, "keep.txt", []byte("keep"))
	e.PutOK(dLive, "del1.txt", []byte("del1"))
	e.PutOK(dLive, "del2.txt", []byte("del2"))
	e.PutOK(dLive, "del3.txt", []byte("del3"))
	t1 := testutil.Str(e.OK("delete", dLive, "del1.txt"), "trash_id")
	e.OK("delete", dLive, "del2.txt")
	t3 := testutil.Str(e.OK("delete", dLive, "del3.txt"), "trash_id")
	e.Unhide(p2)

	// Live directory on [s2] only with a deleted file.
	e.Hide(p1)
	e.Hide(p3)
	dGoneLive := testutil.Str(e.Mkdir("gone-live", 1), "id")
	e.PutOK(dGoneLive, "x.txt", []byte("x"))
	e.OK("delete", dGoneLive, "x.txt")
	e.Unhide(p1)
	e.Unhide(p3)

	// Hide s1 and s2 (path_missing).
	e.Hide(p1)
	e.Hide(p2)

	// Removing a missing store with an ACTIVE directory must still be refused.
	e.Err("conflict", "unregister", s1)

	// Single-item trash-purge commits onto available online member s3.
	e.OK("trash-purge", t1)
	if _, ok := binItems(e)[t1]; ok {
		t.Fatalf("t1 should be purged")
	}

	// Crash after_pending during single-item purge with s1 missing; repair must roll it forward onto s3.
	code, _ := e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "after_pending"}}, "trash-purge", t3)
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	e.Err("in_doubt", "trash-empty")
	e.OK("repair", dLive)
	if _, ok := binItems(e)[t3]; ok {
		t.Fatalf("t3 should be purged after repair")
	}

	// trash-empty purges remaining items (del2 on s3 and x.txt in catalog-only for dGoneLive).
	if got := testutil.Int(e.OK("trash-empty"), "purged"); got != 2 {
		t.Fatalf("expected purged=2, got %d", got)
	}
	if len(binItems(e)) != 0 {
		t.Fatalf("expected empty bin, got %v", binItems(e))
	}

	// When s1 returns, repair catches s1 up with the purge commits from s3.
	e.Unhide(p1)
	rep := e.OK("repair", dLive)
	if !testutil.Bool(rep, "complete") {
		t.Fatalf("expected complete repair after s1 returns: %v", rep)
	}
	if !bytes.Equal(getBytes(e, dLive, "keep.txt"), []byte("keep")) {
		t.Fatalf("keep.txt mismatch")
	}
}

func TestPurge_MarkerMissingAllowedButNonMissingFaultRefused(t *testing.T) {
	e := testutil.NewEnv(t, 2)
	ids := e.RegisterAll()
	s1, s2 := ids[0], ids[1]
	p1, p2 := e.StorePath(s1), e.StorePath(s2)

	// d1 on s1 only -> dir-delete -> purge while online -> then s1 becomes marker_missing (empty mountpoint).
	e.Hide(p2)
	d1 := testutil.Str(e.Mkdir("d1", 1), "id")
	e.PutOK(d1, "f", []byte("one"))
	e.Unhide(p2)
	e.OK("trash-purge", testutil.Str(e.OK("dir-delete", d1), "trash_id"))

	// Wipe s1 contents, leaving empty directory (marker_missing).
	entries, err := os.ReadDir(p1)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		if err := os.RemoveAll(filepath.Join(p1, ent.Name())); err != nil {
			t.Fatal(err)
		}
	}
	e.OK("unregister", s1)
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy check after removing marker_missing store")
	}

	// d2 on s2 -> dir-delete -> corrupt s2 marker (store_id_mismatch, NOT missing) -> must fail closed.
	d2 := testutil.Str(e.Mkdir("d2", 1), "id")
	e.OK("dir-delete", d2)
	marker := filepath.Join(p2, "okdisk-store.json")
	if err := os.Chmod(marker, 0o600); err != nil {
		t.Fatal(err)
	}
	badMarker := fmt.Sprintf("{\"format\":\"okdisk-store-v1\",\"store_id\":\"%s\",\"catalog_id\":\"%s\",\"created\":1}\n",
		strings.Repeat("0", 32), testutil.Str(e.OK("status"), "catalog_id"))
	if err := os.WriteFile(marker, []byte(badMarker), 0o600); err != nil {
		t.Fatal(err)
	}
	e.Err("replica_unavailable", "trash-empty")
	e.Err("conflict", "unregister", s2)
}

// --- DirectoryTest (3 tests) ---

func TestDirectory_RenameTrashRestoreDirectory(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, files := setupTree(e, 2)
	e.OK("dir-rename", did, "Papers")
	if testutil.Str(e.DirStatus(did), "name") != "Papers" {
		t.Fatalf("expected name=Papers")
	}
	if !testutil.Bool(e.OK("dir-rename", did, "Papers"), "unchanged") {
		t.Fatalf("expected unchanged=true")
	}
	other := testutil.Str(e.Mkdir("docs", 1), "id") // the old name is free again
	e.Err("exists", "dir-rename", did, "docs")
	e.Err("exists", "mkdir", "Papers", "1")
	e.Err("invalid_argument", "dir-rename", did, "bad\nname")

	doc := e.OK("dir-delete", did)
	tid := testutil.Str(doc, "trash_id")
	st := e.OK("status")
	for _, x := range testutil.Slice(st, "dirs") {
		if testutil.Str(x.(map[string]any), "id") == did {
			t.Fatalf("trashed dir still in dirs")
		}
	}
	trashed := testutil.Slice(st, "trashed_dirs")
	if len(trashed) != 1 {
		t.Fatalf("expected 1 trashed dir, got %v", trashed)
	}
	td := trashed[0].(map[string]any)
	if testutil.Str(td, "id") != did || testutil.Str(td, "name") != "Papers" || testutil.Str(td, "trash_id") != tid {
		t.Fatalf("trashed dir mismatch: %v", td)
	}

	for _, args := range [][]string{
		{"list", did},
		{"browse", did},
		{"delete", did, "top.txt"},
		{"folder-create", did, "q"},
		{"dir-rename", did, "x"},
		{"dir-delete", did},
		{"preflight", did},
	} {
		e.Err("not_found", args...)
	}
	_, gdoc, _ := e.Get(did, "top.txt", testutil.RunOpts{})
	if testutil.Str(gdoc, "error") != "not_found" {
		t.Fatalf("expected not_found, got %v", gdoc)
	}
	e.Put(did, "new", []byte("n"), "", testutil.RunOpts{ExpectErr: "not_found"})

	it := binItems(e)[tid]
	if testutil.Str(it, "kind") != "dir" || testutil.Str(it, "dir") != did ||
		testutil.Str(it, "dir_name") != "Papers" || testutil.Int(it, "files") != len(files) {
		t.Fatalf("dir bin item mismatch: %v", it)
	}

	// the name of a directory in the bin is free; a restore never takes a used name
	e.OK("dir-rename", other, "Papers")
	e.Err("conflict", "trash-restore", tid)
	e.OK("trash-restore", tid, "Papers (restored)")
	if testutil.Str(e.DirStatus(did), "name") != "Papers (restored)" {
		t.Fatalf("expected name='Papers (restored)'")
	}
	if len(testutil.Slice(e.OK("status"), "trashed_dirs")) != 0 {
		t.Fatalf("expected empty trashed_dirs")
	}
	for k, v := range files {
		if !bytes.Equal(getBytes(e, did, k), v) {
			t.Fatalf("%s mismatch", k)
		}
	}
	e.PutOK(did, "after", []byte("writable again"))
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy")
	}
}

func TestDirectory_DirectoryTrashAndRestoreRollForwardAfterCrash(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, _ := setupTree(e, 2)
	code, _ := e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "before_finalize"}}, "dir-delete", did)
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	if !testutil.Bool(e.OK("repair", did), "resolved_in_doubt") {
		t.Fatalf("expected resolved_in_doubt=true")
	}
	tid := testutil.Str(testutil.Slice(e.OK("status"), "trashed_dirs")[0].(map[string]any), "trash_id")
	code, _ = e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "after_pending"}}, "trash-restore", tid)
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	if !testutil.Bool(e.OK("repair", did), "resolved_in_doubt") {
		t.Fatalf("expected resolved_in_doubt=true")
	}
	if len(testutil.Slice(e.OK("status"), "trashed_dirs")) != 0 {
		t.Fatalf("expected empty trashed_dirs")
	}
	if !bytes.Equal(getBytes(e, did, "top.txt"), []byte("top\n")) {
		t.Fatalf("top.txt mismatch")
	}
}

func TestDirectory_ItemsInsideATrashedDirectoryWaitForIt(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, _ := setupTree(e, 2)
	tFile := testutil.Str(e.OK("delete", did, "top.txt"), "trash_id")
	tDir := testutil.Str(e.OK("dir-delete", did), "trash_id")
	if !reflect.DeepEqual(keySet(binItems(e)), map[string]bool{tDir: true}) {
		t.Fatalf("expected only tDir in bin")
	}
	e.Err("refused", "trash-restore", tFile)
	e.OK("trash-restore", tDir)
	if !reflect.DeepEqual(keySet(binItems(e)), map[string]bool{tFile: true}) {
		t.Fatalf("expected only tFile in bin")
	}
	e.OK("trash-restore", tFile)
	if !bytes.Equal(getBytes(e, did, "top.txt"), []byte("top\n")) {
		t.Fatalf("top.txt mismatch")
	}
}

// --- FenceTest (3 tests) ---

func TestFence_OfflineMemberRefusesEveryTreeMutation(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, _ := setupTree(e, 2)
	ftid := testutil.Str(e.OK("folder-delete", did, "solo"), "trash_id")
	members := testutil.StringSlice(e.DirStatus(did), "stores")
	gone := e.StorePath(members[0])
	var others []string
	for _, p := range e.Paths {
		if p != gone {
			others = append(others, p)
		}
	}
	before := mustMultiSnapshot(t, others)
	dbBefore := mustSnapshot(t, e.State)
	e.Hide(gone)

	mutations := [][]string{
		{"folder-create", did, "n"},
		{"folder-rename", did, "a", "n"},
		{"folder-delete", did, "a"},
		{"delete", did, "top.txt"},
		{"trash-restore", ftid},
		{"dir-rename", did, "nn"},
		{"dir-delete", did},
	}
	for _, args := range mutations {
		doc := e.Err("replica_unavailable", args...)
		if testutil.HasKey(doc, "txid") {
			t.Fatalf("unexpected txid in %v", doc)
		}
	}
	assertEqualMultiSnapshots(t, mustMultiSnapshot(t, others), before, "no fallback writes to the surviving or unassigned stores")
	dbAfter := mustSnapshot(t, e.State)
	filterNonProof := func(s map[string]testutil.TreeEntry) map[string]testutil.TreeEntry {
		out := make(map[string]testutil.TreeEntry)
		for k, v := range s {
			if !strings.HasPrefix(k, "proof") {
				out[k] = v
			}
		}
		return out
	}
	assertEqualSnapshots(t, filterNonProof(dbAfter), filterNonProof(dbBefore), "state db untouched")
	e.Unhide(gone)
	e.OK("folder-rename", did, "a", "n")
}

func TestFence_InjectedStoreFailureBeforeDecisionChangesNothing(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, _ := setupTree(e, 2)
	ftid := testutil.Str(e.OK("folder-delete", did, "solo"), "trash_id")
	g := dirGen(e, did)
	viewBrowse := e.OK("browse", did)["entries"]
	viewList := e.OK("list", did)["files"]
	viewBin := binItems(e)
	bad := testutil.StringSlice(e.DirStatus(did), "stores")[1]

	mutations := [][]string{
		{"folder-create", did, "n"},
		{"folder-rename", did, "a", "n"},
		{"folder-delete", did, "a"},
		{"delete", did, "top.txt"},
		{"trash-restore", ftid},
		{"dir-rename", did, "nn"},
		{"dir-delete", did},
	}
	for _, args := range mutations {
		_, doc := e.Run(testutil.RunOpts{
			ExpectErr: "replica_unavailable",
			ExtraEnv:  map[string]string{"OKDISK_FAIL_STORE": bad},
		}, args...)
		if testutil.Str(doc, "cause") != "io_error" {
			t.Fatalf("expected cause=io_error, got %v", doc)
		}
	}
	if dirGen(e, did) != g {
		t.Fatalf("gen changed")
	}
	if !reflect.DeepEqual(e.OK("browse", did)["entries"], viewBrowse) ||
		!reflect.DeepEqual(e.OK("list", did)["files"], viewList) ||
		!reflect.DeepEqual(binItems(e), viewBin) {
		t.Fatalf("view changed after injected store failure")
	}
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy")
	}
}

func TestFence_PartialAfterRebuildIsReadOnly(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, _ := setupTree(e, 2)
	members := testutil.StringSlice(e.DirStatus(did), "stores")
	keep := e.StorePath(members[1])
	cand, rb := e.Rebuild("partial.db", []string{keep}, testutil.RunOpts{ExpectOK: true})
	if testutil.Str(testutil.Slice(rb, "dirs")[0].(map[string]any), "state") != "partial" {
		t.Fatalf("expected partial, got %v", rb)
	}
	st2 := filepath.Join(e.Root, "state-partial")
	e.OKState(st2, "promote", cand)
	if !testutil.Bool(e.OKState(st2, "browse", did), "latest_unknown") {
		t.Fatalf("expected latest_unknown=true")
	}
	for _, args := range [][]string{
		{"folder-create", did, "n"},
		{"folder-delete", did, "a"},
		{"dir-rename", did, "x"},
		{"dir-delete", did},
	} {
		e.ErrState(st2, "read_only", args...)
	}
}

// --- AtomicityTest (2 tests) ---

func TestAtomicity_CrashBeforeDecisionChangesNothing(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, _ := setupTree(e, 2)
	g := dirGen(e, did)
	listing := e.OK("list", did)["files"]
	for _, point := range []string{"after_prepare"} {
		for _, args := range [][]string{
			{"folder-rename", did, "a", "z"},
			{"folder-delete", did, "a"},
			{"dir-delete", did},
			{"dir-rename", did, "nn"},
		} {
			code, _ := e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": point}}, args...)
			if code != testutil.CrashExit {
				t.Fatalf("%v: expected crash exit 86, got %d", args, code)
			}
			if dirGen(e, did) != g {
				t.Fatalf("%v: gen changed", args)
			}
			if !reflect.DeepEqual(e.OK("list", did)["files"], listing) {
				t.Fatalf("%v: listing changed", args)
			}
		}
	}
	if len(binItems(e)) != 0 {
		t.Fatalf("expected empty bin")
	}
}

func TestAtomicity_CrashAfterDecisionRollsForward(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, files := setupTree(e, 2)
	cases := []struct {
		point  string
		args   []string
		verify func()
	}{
		{
			point: "after_pending",
			args:  []string{"folder-rename", did, "a", "z"},
			verify: func() {
				if !bytes.Equal(getBytes(e, did, "z/b/c.txt"), []byte("c data\n")) {
					t.Fatalf("z/b/c.txt mismatch")
				}
			},
		},
		{
			point: "after_commit_store:1",
			args:  []string{"folder-delete", did, "z"},
			verify: func() {
				if len(binItems(e)) != 1 {
					t.Fatalf("expected 1 bin item")
				}
			},
		},
		{
			point: "before_finalize",
			args:  []string{"dir-rename", did, "renamed"},
			verify: func() {
				if testutil.Str(e.DirStatus(did), "name") != "renamed" {
					t.Fatalf("expected name=renamed")
				}
			},
		},
	}
	for _, tc := range cases {
		g := dirGen(e, did)
		code, _ := e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": tc.point}}, tc.args...)
		if code != testutil.CrashExit {
			t.Fatalf("%s: expected crash exit 86, got %d", tc.point, code)
		}
		// in doubt: blocks writes, never half applied
		e.Err("in_doubt", "folder-create", did, "blocked")
		rep := e.OK("repair", did)
		if !testutil.Bool(rep, "resolved_in_doubt") {
			t.Fatalf("%s: expected resolved_in_doubt=true, got %v", tc.point, rep)
		}
		if dirGen(e, did) != g+1 {
			t.Fatalf("%s: expected gen %d, got %d", tc.point, g+1, dirGen(e, did))
		}
		tc.verify()
	}

	// the bin item created by a rolled-forward folder-delete restores everything, and a restore
	// that crashed after its decision rolls forward too
	var tid string
	for k := range binItems(e) {
		tid = k
		break
	}
	code, _ := e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "after_commit_store:1"}}, "trash-restore", tid)
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	e.Err("in_doubt", "trash-restore", tid)
	if !testutil.Bool(e.OK("repair", did), "resolved_in_doubt") {
		t.Fatalf("expected resolved_in_doubt=true")
	}
	if len(binItems(e)) != 0 {
		t.Fatalf("expected empty bin")
	}
	for k, v := range files {
		if strings.HasPrefix(k, "a/") {
			if !bytes.Equal(getBytes(e, did, "z/"+k[2:]), v) {
				t.Fatalf("z/%s mismatch", k[2:])
			}
		}
	}
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy")
	}
}

// --- NativeWriteTest (7 tests) ---

type nativeWriteFixture struct {
	t       *testing.T
	e       *testutil.Env
	did     string
	scratch string
}

func newNativeWriteFixture(t *testing.T) *nativeWriteFixture {
	t.Helper()
	e := testutil.NewEnv(t, 2)
	e.RegisterAll()
	did := testutil.Str(e.Mkdir("native", 2), "id")
	scratch := filepath.Join(e.Root, "scratch")
	if err := os.Mkdir(scratch, 0o700); err != nil {
		t.Fatalf("mkdir scratch: %v", err)
	}
	e.PutOK(did, "f", []byte("abcdefgh"))
	return &nativeWriteFixture{t: t, e: e, did: did, scratch: scratch}
}

func (f *nativeWriteFixture) writeArgs(path string, offset int, body []byte, capOpt ...int) []string {
	f.t.Helper()
	capVal := 1 << 20
	if len(capOpt) > 0 {
		capVal = capOpt[0]
	}
	return []string{
		"write-at", f.did, path, strconv.Itoa(offset), strconv.Itoa(capVal),
		f.scratch, f.e.Write(fmt.Sprintf("patch-%d", offset), body),
	}
}

func (f *nativeWriteFixture) resizeArgs(path string, n int, capOpt ...int) []string {
	f.t.Helper()
	capVal := 1 << 20
	if len(capOpt) > 0 {
		capVal = capOpt[0]
	}
	return []string{"resize", f.did, path, strconv.Itoa(n), strconv.Itoa(capVal), f.scratch}
}

func (f *nativeWriteFixture) assertReplicated(path string, data []byte, generation int64) {
	f.t.Helper()
	digest := testutil.SHA256Hex(data)
	for _, store := range f.e.Paths {
		got, err := os.ReadFile(f.e.ObjPath(store, digest))
		if err != nil {
			f.t.Fatalf("read obj on %s: %v", store, err)
		}
		if !bytes.Equal(got, data) {
			f.t.Fatalf("obj content mismatch on %s", store)
		}
		commit := filepath.Join(store, "dirs", f.did, "commits", fmt.Sprintf("%020d.json", generation))
		st, err := os.Stat(commit)
		if err != nil || !st.Mode().IsRegular() {
			f.t.Fatalf("expected commit file %s", commit)
		}
	}
	if !bytes.Equal(getBytes(f.e, f.did, path), data) {
		f.t.Fatalf("get(%s) mismatch", path)
	}
	entries, err := os.ReadDir(f.scratch)
	if err != nil {
		f.t.Fatalf("readdir scratch: %v", err)
	}
	if len(entries) != 0 {
		f.t.Fatalf("expected empty scratch dir, got %d entries", len(entries))
	}
}

func (f *nativeWriteFixture) assertSparseObjects(digest string) {
	f.t.Helper()
	// Physical hole reporting/allocation is filesystem-specific. Check it on filesystems
	// that preserve holes created by seek/write through fsync (as ext4 and XFS do).
	probe := filepath.Join(f.scratch, "sparse-probe")
	pf, err := os.OpenFile(probe, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		f.t.Fatalf("create sparse-probe: %v", err)
	}
	if _, err := pf.Write([]byte("x")); err != nil {
		_ = pf.Close()
		f.t.Fatalf("write probe 1: %v", err)
	}
	if _, err := pf.Seek(1<<18, 0); err != nil {
		_ = pf.Close()
		f.t.Fatalf("seek probe: %v", err)
	}
	if _, err := pf.Write([]byte("x")); err != nil {
		_ = pf.Close()
		f.t.Fatalf("write probe 2: %v", err)
	}
	if err := pf.Sync(); err != nil {
		_ = pf.Close()
		f.t.Fatalf("sync probe: %v", err)
	}
	fi, err := pf.Stat()
	_ = pf.Close()
	_ = os.Remove(probe)
	if err != nil {
		f.t.Fatalf("stat probe: %v", err)
	}
	probeSt := fi.Sys().(*syscall.Stat_t)
	if probeSt.Blocks*512 < probeSt.Size {
		for _, store := range f.e.Paths {
			ofi, err := os.Stat(f.e.ObjPath(store, digest))
			if err != nil {
				f.t.Fatalf("stat obj on %s: %v", store, err)
			}
			ost := ofi.Sys().(*syscall.Stat_t)
			if !(ost.Blocks*512 < ost.Size) {
				f.t.Fatalf("expected sparse object on %s: blocks*512=%d size=%d", store, ost.Blocks*512, ost.Size)
			}
		}
	}
}

func TestNativeWrite_ConcurrentDisjointWritesAndSparseResize(t *testing.T) {
	f := newNativeWriteFixture(t)
	d := f.did
	argList := [][]string{
		f.writeArgs("f", 1, []byte("AA")),
		f.writeArgs("f", 5, []byte("ZZ")),
	}
	g := dirGen(f.e, d)

	ready := make(chan struct{}, 2)
	start := make(chan struct{})
	results := make([]map[string]any, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ready <- struct{}{}
			<-start
			results[idx] = f.e.OK(argList[idx]...)
		}(i)
	}
	<-ready
	<-ready
	close(start)
	wg.Wait()

	gens := []int64{testutil.Int64(results[0], "generation"), testutil.Int64(results[1], "generation")}
	sort.Slice(gens, func(i, j int) bool { return gens[i] < gens[j] })
	if !reflect.DeepEqual(gens, []int64{g + 1, g + 2}) {
		t.Fatalf("expected generations [%d, %d], got %v", g+1, g+2, gens)
	}
	f.assertReplicated("f", []byte("aAAdeZZh"), g+2)

	sparseEnd := 1 << 18
	r := f.e.OK(f.writeArgs("f", sparseEnd, []byte("!"))...)
	data := make([]byte, sparseEnd+1)
	copy(data, []byte("aAAdeZZh"))
	data[sparseEnd] = '!'
	if testutil.Int(r, "size") != len(data) || testutil.Str(r, "sha256") != testutil.SHA256Hex(data) {
		t.Fatalf("sparse write result mismatch: %v", r)
	}
	f.assertReplicated("f", data, g+3)
	f.assertSparseObjects(testutil.SHA256Hex(data))

	r = f.e.OK(f.resizeArgs("f", 2)...)
	f.assertReplicated("f", []byte("aA"), testutil.Int64(r, "generation"))

	r = f.e.OK(f.resizeArgs("f", sparseEnd)...)
	grown := make([]byte, sparseEnd)
	copy(grown, []byte("aA"))
	f.assertReplicated("f", grown, testutil.Int64(r, "generation"))
	f.assertSparseObjects(testutil.Str(r, "sha256"))

	if testutil.Int64(f.e.OK(f.writeArgs("f", sparseEnd+1, nil)...), "generation") != testutil.Int64(r, "generation") {
		t.Fatalf("empty write should be no-op")
	}
	if testutil.Int64(f.e.OK(f.resizeArgs("f", sparseEnd)...), "generation") != testutil.Int64(r, "generation") {
		t.Fatalf("same-size resize should be no-op")
	}
	if dirGen(f.e, d) != testutil.Int64(r, "generation") {
		t.Fatalf("dir gen changed on no-ops")
	}
}

func TestNativeWrite_CreateMoveReplacementAndRebuild(t *testing.T) {
	f := newNativeWriteFixture(t)
	d := f.did
	inputFile := f.e.Write("new", []byte("new"))
	f.e.Err("precondition_failed", "put-if-absent", d, "f", inputFile)
	f.e.OK("folder-create", d, "parent")
	f.e.OK("put-if-absent", d, "parent/source", inputFile)
	f.e.OK("folder-create", d, "empty")
	f.e.OK("folder-create", d, "busy/empty-child")
	f.e.PutOK(d, "branch/sub/x", []byte("x"))
	f.e.OK("folder-create", d, "branch/kept")
	g := dirGen(f.e, d)

	for _, tc := range []struct{ code, oldPath, newPath string }{
		{"not_found", "missing", "f"},
		{"not_found", "f", "nonexistent/f"},
		{"not_empty", "branch", "busy"},
		{"is_directory", "f", "empty"},
		{"not_directory", "branch", "f"},
		{"invalid_argument", "branch", "branch/new"},
		{"not_empty", "branch/sub", "branch"},
		{"not_directory", "branch", "f/new"},
	} {
		f.e.Err(tc.code, "move", d, tc.oldPath, tc.newPath)
	}

	seg := strings.Repeat("\u00e9", 127)
	longer := strings.Join([]string{seg, seg, seg, seg}, "/")
	longerParent := strings.Join([]string{seg, seg, seg}, "/")
	f.e.OK("folder-create", d, longerParent)
	g++
	f.e.Err("invalid_path", "move", d, "branch", longer)
	if testutil.Int64(f.e.OK("move", d, "f", "f"), "generation") != g {
		t.Fatalf("self move should not bump generation")
	}

	objRoots := make([]string, len(f.e.Paths))
	for i, s := range f.e.Paths {
		objRoots[i] = filepath.Join(s, "objects")
	}
	before := mustMultiSnapshot(t, objRoots)

	r := f.e.OK("move", d, "parent/source", "f")
	if testutil.Str(r, "kind") != "file" || testutil.Int64(r, "generation") != g+1 {
		t.Fatalf("move file mismatch: %v", r)
	}
	r = f.e.OK("move", d, "branch", "empty")
	if testutil.Str(r, "kind") != "folder" || testutil.Int64(r, "generation") != g+2 {
		t.Fatalf("move folder mismatch: %v", r)
	}
	assertEqualMultiSnapshots(t, mustMultiSnapshot(t, objRoots), before, "move must not modify objects")
	if !bytes.Equal(getBytes(f.e, d, "f"), []byte("new")) {
		t.Fatalf("f mismatch")
	}
	if !bytes.Equal(getBytes(f.e, d, "empty/sub/x"), []byte("x")) {
		t.Fatalf("empty/sub/x mismatch")
	}
	_, gdoc, _ := f.e.Get(d, "parent/source", testutil.RunOpts{})
	if testutil.Str(gdoc, "error") != "not_found" {
		t.Fatalf("expected parent/source not_found, got %v", gdoc)
	}
	if len(entryNames(f.e.OK("browse", d, "parent"))) != 0 {
		t.Fatalf("expected empty parent")
	}
	if !reflect.DeepEqual(entryNames(f.e.OK("browse", d, "empty")), []nameKind{{"kept", "folder"}, {"sub", "folder"}}) {
		t.Fatalf("browse empty mismatch")
	}
	if len(binItems(f.e)) != 0 {
		t.Fatalf("expected empty bin")
	}

	candidate, _ := f.e.Rebuild("candidate.db", f.e.Paths, testutil.RunOpts{ExpectOK: true})
	state := filepath.Join(f.e.Root, "rebuilt")
	f.e.OKState(state, "promote", candidate)
	if !bytes.Equal(getBytes(f.e, d, "f", state), []byte("new")) {
		t.Fatalf("rebuilt f mismatch")
	}
	if !bytes.Equal(getBytes(f.e, d, "empty/sub/x", state), []byte("x")) {
		t.Fatalf("rebuilt empty/sub/x mismatch")
	}
	if !testutil.Bool(f.e.OKState(state, "check"), "healthy") {
		t.Fatalf("expected healthy")
	}
}

func TestNativeWrite_ExclusiveVerifierSurvivesRepairAndRebuildButNotReplacement(t *testing.T) {
	f := newNativeWriteFixture(t)
	d := f.did
	empty := f.e.Write("empty", nil)
	args := []string{"put-if-absent", d, "exclusive", empty, "verifier"}
	g := dirGen(f.e, d)
	f.e.Run(testutil.RunOpts{ExpectErr: "replica_unavailable", ExtraEnv: map[string]string{"OKDISK_FAIL_STORE": f.e.IDs[1]}}, args...)
	if dirGen(f.e, d) != g {
		t.Fatalf("gen changed")
	}
	code, _ := f.e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "after_pending"}}, args...)
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	f.e.Err("in_doubt", args...)
	// Pending repair must know exclusive records carry a payload, even for an empty file.
	if err := os.Remove(f.e.ObjPath(f.e.Paths[1], testutil.SHA256Hex(nil))); err != nil {
		t.Fatalf("unlink empty obj: %v", err)
	}
	if !testutil.Bool(f.e.OK("repair", d), "resolved_in_doubt") {
		t.Fatalf("expected resolved_in_doubt=true")
	}
	if !testutil.Bool(f.e.OK(args...), "replayed") {
		t.Fatalf("expected replayed=true")
	}
	w := f.e.OK(f.writeArgs("exclusive", 0, []byte("changed"))...)
	replay := f.e.OK(args...)
	if testutil.Int64(replay, "generation") != testutil.Int64(w, "generation") ||
		testutil.Str(replay, "sha256") != testutil.SHA256Hex([]byte("changed")) ||
		testutil.Int(replay, "size") != 7 ||
		!testutil.Bool(replay, "replayed") {
		t.Fatalf("replay mismatch: %v vs %v", replay, w)
	}
	if dirGen(f.e, d) != testutil.Int64(w, "generation") {
		t.Fatalf("dir gen changed on replay")
	}
	f.e.Err("precondition_failed", "put-if-absent", d, "exclusive", empty, "different")
	other := []string{"put-if-absent", d, "other", empty, "verifier"}
	if testutil.Bool(f.e.OK(other...), "replayed") {
		t.Fatalf("verifiers are scoped to a path")
	}
	f.e.OK("move", d, "f", "exclusive")
	f.e.Err("precondition_failed", args...)
	f.e.OK("delete", d, "exclusive")
	f.e.Err("precondition_failed", args...)
	_, gdoc, _ := f.e.Get(d, "exclusive", testutil.RunOpts{})
	if testutil.Str(gdoc, "error") != "not_found" {
		t.Fatalf("expected not_found, got %v", gdoc)
	}
	candidate, _ := f.e.Rebuild("exclusive.db", f.e.Paths, testutil.RunOpts{ExpectOK: true})
	state := filepath.Join(f.e.Root, "replayed")
	f.e.OKState(state, "promote", candidate)
	f.e.ErrState(state, "precondition_failed", args...)
	if !testutil.Bool(f.e.OKState(state, other...), "replayed") {
		t.Fatalf("expected other replayed=true after rebuild")
	}
	if !testutil.Bool(f.e.OKState(state, "check"), "healthy") {
		t.Fatalf("expected healthy")
	}
}

func TestNativeWrite_RmdirEmptinessRaceAndPendingRecovery(t *testing.T) {
	f := newNativeWriteFixture(t)
	d := f.did
	f.e.OK("folder-create", d, "parent/child")
	f.e.Err("not_empty", "rmdir", d, "parent")
	f.e.Err("not_directory", "rmdir", d, "f")
	f.e.OK("rmdir", d, "parent/child")
	if len(entryNames(f.e.OK("browse", d, "parent"))) != 0 {
		t.Fatalf("expected empty parent")
	}
	before := dirGen(f.e, d)
	code, _ := f.e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "after_prepare"}}, "rmdir", d, "parent")
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	if dirGen(f.e, d) != before {
		t.Fatalf("gen changed")
	}
	if len(entryNames(f.e.OK("browse", d, "parent"))) != 0 {
		t.Fatalf("expected empty parent")
	}

	empty := f.e.Write("child", nil)
	ready := make(chan struct{}, 2)
	start := make(chan struct{})
	var removeDoc, createDoc map[string]any
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		ready <- struct{}{}
		<-start
		_, removeDoc = f.e.Run(testutil.RunOpts{}, "rmdir", d, "parent")
	}()
	go func() {
		defer wg.Done()
		ready <- struct{}{}
		<-start
		_, createDoc = f.e.Run(testutil.RunOpts{}, "put-if-absent", d, "parent/file", empty, "verifier")
	}()
	<-ready
	<-ready
	close(start)
	wg.Wait()

	remOK := testutil.Bool(removeDoc, "ok")
	creOK := testutil.Bool(createDoc, "ok")
	if remOK == creOK {
		t.Fatalf("expected exactly one race winner: remove=%v create=%v", removeDoc, createDoc)
	}
	if remOK {
		if testutil.Str(createDoc, "error") != "not_found" {
			t.Fatalf("expected create error=not_found, got %v", createDoc)
		}
		f.e.Err("not_found", "browse", d, "parent")
		f.e.OK("folder-create", d, "parent")
	} else {
		if testutil.Str(removeDoc, "error") != "not_empty" {
			t.Fatalf("expected remove error=not_empty, got %v", removeDoc)
		}
		if len(getBytes(f.e, d, "parent/file")) != 0 {
			t.Fatalf("expected empty parent/file")
		}
		f.e.OK("delete", d, "parent/file")
	}

	code, _ = f.e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "after_commit_store:1"}}, "rmdir", d, "parent")
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	f.e.Err("in_doubt", "rmdir", d, "parent")
	if !testutil.Bool(f.e.OK("repair", d), "resolved_in_doubt") {
		t.Fatalf("expected resolved_in_doubt=true")
	}
	f.e.Err("not_found", "browse", d, "parent")
	if !testutil.Bool(f.e.OK("check"), "healthy") {
		t.Fatalf("expected healthy")
	}
}

func TestNativeWrite_PatchOverlayPreservesOldObjects(t *testing.T) {
	f := newNativeWriteFixture(t)
	d := f.did
	data := testutil.Blob("dense PATCH base", 3*65536)
	f.e.PutOK(d, "f", data)

	type savedObj struct {
		data   []byte
		inodes []uint64
	}
	var old []savedObj
	type op struct {
		isWrite bool
		offset  int
		payload []byte
		size    int
	}
	ops := []op{
		{isWrite: true, offset: 65527, payload: make([]byte, 65557)}, // overwrite with zeros across two stream boundaries
		{isWrite: true, offset: len(data), payload: []byte("append")},
		{isWrite: false, size: 100003}, // truncate through a block
		{isWrite: false, size: 270012}, // grow without resurrecting truncated data
	}
	for _, o := range ops {
		inodes := make([]uint64, len(f.e.Paths))
		for i, s := range f.e.Paths {
			fi, err := os.Stat(f.e.ObjPath(s, testutil.SHA256Hex(data)))
			if err != nil {
				t.Fatalf("stat old obj: %v", err)
			}
			inodes[i] = fi.Sys().(*syscall.Stat_t).Ino
		}
		old = append(old, savedObj{data: append([]byte(nil), data...), inodes: inodes})

		var result map[string]any
		if o.isWrite {
			result = f.e.OK(f.writeArgs("f", o.offset, o.payload)...)
			end := o.offset + len(o.payload)
			nextLen := len(data)
			if end > nextLen {
				nextLen = end
			}
			next := make([]byte, nextLen)
			copy(next, data)
			copy(next[o.offset:], o.payload)
			data = next
		} else {
			result = f.e.OK(f.resizeArgs("f", o.size)...)
			next := make([]byte, o.size)
			copy(next, data)
			data = next
		}
		if testutil.Int(result, "size") != len(data) || testutil.Str(result, "sha256") != testutil.SHA256Hex(data) {
			t.Fatalf("result mismatch: %v (want len=%d sha=%s)", result, len(data), testutil.SHA256Hex(data))
		}
		f.assertReplicated("f", data, testutil.Int64(result, "generation"))
	}

	for _, s := range old {
		for i, store := range f.e.Paths {
			p := f.e.ObjPath(store, testutil.SHA256Hex(s.data))
			fi, err := os.Stat(p)
			if err != nil {
				t.Fatalf("stat preserved obj: %v", err)
			}
			st := fi.Sys().(*syscall.Stat_t)
			if st.Ino != s.inodes[i] || fi.Mode().Perm() != 0o400 || uint64(st.Nlink) != 1 {
				t.Fatalf("old obj metadata changed on %s: ino=%d (want %d) mode=%o nlink=%d",
					store, st.Ino, s.inodes[i], fi.Mode().Perm(), st.Nlink)
			}
			got, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("read preserved obj: %v", err)
			}
			if !bytes.Equal(got, s.data) {
				t.Fatalf("preserved obj bytes mutated on %s", store)
			}
		}
	}
}

func TestNativeWrite_PatchUsesVerifiedReplicaWhenAnotherBaseIsBad(t *testing.T) {
	f := newNativeWriteFixture(t)
	cases := []struct {
		badIndex int
		corrupt  bool
	}{
		{0, false},
		{1, true},
		{1, false},
		{0, true},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("bad=%d_corrupt=%v", tc.badIndex, tc.corrupt), func(t *testing.T) {
			original := bytes.Repeat([]byte(fmt.Sprintf("%d %v ", tc.badIndex, tc.corrupt)), 4096)
			f.e.PutOK(f.did, "f", original)
			good := f.e.ObjPath(f.e.Paths[1-tc.badIndex], testutil.SHA256Hex(original))
			bad := f.e.ObjPath(f.e.Paths[tc.badIndex], testutil.SHA256Hex(original))
			var damaged []byte
			if tc.corrupt {
				f.e.Corrupt(bad)
				var err error
				damaged, err = os.ReadFile(bad)
				if err != nil {
					t.Fatalf("read damaged: %v", err)
				}
			} else {
				if err := os.Remove(bad); err != nil {
					t.Fatalf("unlink bad: %v", err)
				}
			}
			// Do not bless a no-op when it would still reference an invalid current copy.
			wantErr := "replica_unavailable"
			if tc.corrupt {
				wantErr = "corrupt"
			}
			f.e.Err(wantErr, f.resizeArgs("f", len(original))...)
			r := f.e.OK(f.writeArgs("f", 8, []byte("replacement"))...)
			want := append(append([]byte(nil), original[:8]...), []byte("replacement")...)
			want = append(want, original[19:]...)
			f.assertReplicated("f", want, testutil.Int64(r, "generation"))

			gotGood, err := os.ReadFile(good)
			if err != nil || !bytes.Equal(gotGood, original) {
				t.Fatalf("good base changed")
			}
			if tc.corrupt {
				gotBad, err := os.ReadFile(bad)
				if err != nil || !bytes.Equal(gotBad, damaged) {
					t.Fatalf("corrupt base changed")
				}
			} else {
				if pathExists(bad) {
					t.Fatalf("deleted bad base unexpectedly reappeared")
				}
			}
		})
	}
}

func TestNativeWrite_PatchFailuresAndInDoubtMove(t *testing.T) {
	f := newNativeWriteFixture(t)
	d := f.did
	g := dirGen(f.e, d)
	arg := f.writeArgs("f", 3, []byte("XY"))
	original := []byte("abcdefgh")
	bases := make([]string, len(f.e.Paths))
	for i, s := range f.e.Paths {
		bases[i] = f.e.ObjPath(s, testutil.SHA256Hex(original))
	}
	for _, b := range bases {
		if err := os.Rename(b, b+".saved"); err != nil {
			t.Fatalf("rename base: %v", err)
		}
	}
	f.e.Err("replica_unavailable", arg...)
	for _, b := range bases {
		if err := os.Rename(b+".saved", b); err != nil {
			t.Fatalf("restore base: %v", err)
		}
		f.e.Corrupt(b)
	}
	f.e.Err("corrupt", f.resizeArgs("f", 0)...)
	f.e.Err("corrupt", f.writeArgs("f", 0, []byte("a"))...) // even if the bad byte would be overwritten
	if dirGen(f.e, d) != g {
		t.Fatalf("gen changed")
	}
	for _, b := range bases {
		if err := os.WriteFile(b, original, 0o600); err != nil {
			t.Fatalf("restore bytes: %v", err)
		}
		if err := os.Chmod(b, 0o400); err != nil {
			t.Fatalf("chmod 0400: %v", err)
		}
	}
	f.e.Err("too_large", f.resizeArgs("f", 0, 4)...)
	f.e.Err("too_large", f.writeArgs("f", 7, []byte("too long"), 8)...)
	_, failure := f.e.Run(testutil.RunOpts{
		ExpectErr: "replica_unavailable",
		ExtraEnv:  map[string]string{"OKDISK_FAIL_STORE": f.e.IDs[1]},
	}, arg...)
	if testutil.Str(failure, "cause") != "io_error" {
		t.Fatalf("expected cause=io_error, got %v", failure)
	}

	code, _ := f.e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "after_objects"}}, arg...)
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	if dirGen(f.e, d) != g {
		t.Fatalf("gen changed after_objects")
	}
	f.assertReplicated("f", []byte("abcdefgh"), g)

	r := f.e.OK(arg...)
	f.assertReplicated("f", []byte("abcXYfgh"), testutil.Int64(r, "generation"))
	g = testutil.Int64(r, "generation")

	code, _ = f.e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "after_commit_store:1"}}, f.writeArgs("f", 8, []byte("!"))...)
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	f.e.Err("in_doubt", arg...)
	if !testutil.Bool(f.e.OK("repair", d), "resolved_in_doubt") {
		t.Fatalf("expected resolved_in_doubt=true")
	}
	f.assertReplicated("f", []byte("abcXYfgh!"), g+1)

	f.e.PutOK(d, "replacement", []byte("different"))
	g = dirGen(f.e, d)
	code, _ = f.e.Run(testutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "after_commit_store:1"}}, "move", d, "f", "replacement")
	if code != testutil.CrashExit {
		t.Fatalf("expected crash exit 86, got %d", code)
	}
	f.e.Err("in_doubt", f.resizeArgs("replacement", 0)...)
	if !testutil.Bool(f.e.OK("repair", d), "resolved_in_doubt") {
		t.Fatalf("expected resolved_in_doubt=true")
	}
	if dirGen(f.e, d) != g+1 {
		t.Fatalf("expected gen %d, got %d", g+1, dirGen(f.e, d))
	}
	_, gdoc, _ := f.e.Get(d, "f", testutil.RunOpts{})
	if testutil.Str(gdoc, "error") != "not_found" {
		t.Fatalf("expected f not_found, got %v", gdoc)
	}
	f.assertReplicated("replacement", []byte("abcXYfgh!"), g+1)
}

// --- Tree RebuildTest (2 tests) ---

type treeView struct {
	names   []string
	trashed [][3]string
	bin     map[string][5]string
	root    any
	za      any
	files   any
}

func exerciseTree(e *testutil.Env) (string, string, map[string][]byte, map[string]string) {
	did, files := setupTree(e, 2)
	other := testutil.Str(e.Mkdir("other", 2), "id")
	e.PutOK(other, "o/p.txt", []byte("other file"))
	e.OK("folder-rename", did, "a", "z/a")
	tFile := testutil.Str(e.OK("delete", did, "top.txt"), "trash_id")
	tFolder := testutil.Str(e.OK("folder-delete", did, "z/a/b"), "trash_id")
	e.OK("dir-rename", did, "Renamed")
	tDir := testutil.Str(e.OK("dir-delete", other), "trash_id")
	e.OK("mkdir", "other", "1") // takes the trashed directory's name
	return did, other, files, map[string]string{"file": tFile, "folder": tFolder, "dir": tDir}
}

func captureTreeView(e *testutil.Env, did string, state ...string) treeView {
	var st map[string]any
	if len(state) > 0 && state[0] != "" {
		st = e.OKState(state[0], "status")
	} else {
		st = e.OK("status")
	}
	var names []string
	for _, x := range testutil.Slice(st, "dirs") {
		m := x.(map[string]any)
		names = append(names, fmt.Sprintf("%s:%d", testutil.Str(m, "name"), testutil.Int64(m, "generation")))
	}
	sort.Strings(names)
	var trashed [][3]string
	for _, x := range testutil.Slice(st, "trashed_dirs") {
		m := x.(map[string]any)
		trashed = append(trashed, [3]string{testutil.Str(m, "id"), testutil.Str(m, "name"), testutil.Str(m, "trash_id")})
	}
	binMap := make(map[string][5]string)
	for k, v := range binItems(e, state...) {
		binMap[k] = [5]string{
			testutil.Str(v, "dir"),
			testutil.Str(v, "path"),
			testutil.Str(v, "kind"),
			strconv.Itoa(testutil.Int(v, "files")),
			strconv.FormatInt(testutil.Int64(v, "size"), 10),
		}
	}
	var root, za, files any
	if len(state) > 0 && state[0] != "" {
		root = e.OKState(state[0], "browse", did)["entries"]
		za = e.OKState(state[0], "browse", did, "z/a")["entries"]
		files = e.OKState(state[0], "list", did)["files"]
	} else {
		root = e.OK("browse", did)["entries"]
		za = e.OK("browse", did, "z/a")["entries"]
		files = e.OK("list", did)["files"]
	}
	return treeView{names: names, trashed: trashed, bin: binMap, root: root, za: za, files: files}
}

func TestTreeRebuild_StoreOnlyRebuildAfterDBLoss(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, other, files, tids := exerciseTree(e)
	want := captureTreeView(e, did)

	// lose the catalog entirely
	if err := os.RemoveAll(e.State); err != nil {
		t.Fatalf("remove state: %v", err)
	}
	cand, rb := e.Rebuild("cand.db", e.Paths, testutil.RunOpts{ExpectOK: true})
	if !testutil.Bool(rb, "complete") {
		t.Fatalf("expected complete=true, got %v", rb)
	}
	byID := make(map[string]map[string]any)
	for _, x := range testutil.Slice(rb, "dirs") {
		m := x.(map[string]any)
		if testutil.Str(m, "state") != "ok" {
			t.Fatalf("expected all dirs ok, got %v", m)
		}
		byID[testutil.Str(m, "id")] = m
	}
	if testutil.Str(byID[did], "name") != "Renamed" {
		t.Fatalf("expected Renamed, got %v", byID[did])
	}
	if testutil.Str(byID[other], "trash_id") != tids["dir"] {
		t.Fatalf("expected trash_id=%s, got %v", tids["dir"], byID[other])
	}
	e.OK("promote", cand)
	if !reflect.DeepEqual(captureTreeView(e, did), want) {
		t.Fatalf("rebuilt view mismatch")
	}
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy")
	}

	// cleanup on the rebuilt catalog keeps every bin payload
	plan := e.OK("cleanup-plan")
	objs := make(map[string]bool)
	for _, x := range testutil.Slice(plan, "items") {
		it := x.(map[string]any)
		if testutil.Str(it, "kind") == "object" {
			objs[filepath.Base(testutil.Str(it, "path"))] = true
		}
	}
	for _, v := range files {
		if objs[testutil.SHA256Hex(v)] {
			t.Fatalf("bin payload planned for cleanup")
		}
	}
	if objs[testutil.SHA256Hex([]byte("other file"))] {
		t.Fatalf("other file bin payload planned for cleanup")
	}
	e.OK("cleanup-apply", testutil.Str(plan, "plan_id"))

	// everything restores from the rebuilt catalog
	e.Err("conflict", "trash-restore", tids["dir"]) // "other" is taken by the new directory
	e.OK("trash-restore", tids["dir"], "other-old")
	if !bytes.Equal(getBytes(e, other, "o/p.txt"), []byte("other file")) {
		t.Fatalf("o/p.txt mismatch")
	}
	e.OK("trash-restore", tids["file"])
	e.OK("trash-restore", tids["folder"])
	if !bytes.Equal(getBytes(e, did, "top.txt"), []byte("top\n")) {
		t.Fatalf("top.txt mismatch")
	}
	if !bytes.Equal(getBytes(e, did, "z/a/b/deep/d.bin"), files["a/b/deep/d.bin"]) {
		t.Fatalf("d.bin mismatch")
	}
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy")
	}

	// and a second rebuild of the new state still equals the index
	_, rb2 := e.Rebuild("cand2.db", e.Paths, testutil.RunOpts{ExpectOK: true})
	if !testutil.Bool(rb2, "complete") {
		t.Fatalf("expected complete=true on second rebuild, got %v", rb2)
	}
}

func TestTreeRebuild_RebuildReportsMissingBinPayload(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, _, _, _ := exerciseTree(e)
	members := testutil.StringSlice(e.DirStatus(did), "stores")
	// damage the bin payload on one member: rebuild needs repair, repair restores it
	p := e.ObjPath(e.StorePath(members[0]), testutil.SHA256Hex([]byte("top\n")))
	e.Corrupt(p)
	_, rb := e.Rebuild("cand.db", e.Paths, testutil.RunOpts{ExpectOK: true})
	var state string
	for _, x := range testutil.Slice(rb, "dirs") {
		m := x.(map[string]any)
		if testutil.Str(m, "id") == did {
			state = testutil.Str(m, "state")
			break
		}
	}
	if state != "needs_repair" {
		t.Fatalf("expected needs_repair, got %q (%v)", state, rb)
	}
	if testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected unhealthy")
	}
	rep := e.OK("repair", did)
	if !testutil.Bool(rep, "complete") {
		t.Fatalf("expected complete=true, got %v", rep)
	}
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy")
	}
}

// --- Tree RebalanceTest (1 test) ---

func TestTreeRebalance_RebalanceCopiesBinPayload(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	did, files := setupTree(e, 2)
	tfolder := testutil.Str(e.OK("folder-delete", did, "a"), "trash_id")
	tfile := testutil.Str(e.OK("delete", did, "top.txt"), "trash_id")
	stores := testutil.StringSlice(e.DirStatus(did), "stores")
	old, keep := stores[0], stores[1]
	var newStore string
	for _, s := range e.IDs {
		if s != old && s != keep {
			newStore = s
			break
		}
	}
	newp := e.StorePath(newStore)
	e.OK("rebalance", did, old, newStore)
	for k, v := range files {
		if !pathExists(e.ObjPath(newp, testutil.SHA256Hex(v))) {
			t.Fatalf("missing bin object %s on new store", k)
		}
	}

	// the old store leaves; the new member alone serves restored files
	e.Hide(e.StorePath(old))
	e.OK("trash-restore", tfolder)
	e.OK("trash-restore", tfile)
	e.Hide(e.StorePath(keep))
	for k, v := range files {
		code, doc, data := e.Get(did, k, testutil.RunOpts{})
		if code != 0 || !bytes.Equal(data, v) {
			t.Fatalf("get(%s) failed: rc=%d doc=%v", k, code, doc)
		}
		if testutil.Str(doc, "source_store") != newStore {
			t.Fatalf("expected source_store=%s, got %v", newStore, doc)
		}
	}
}

// --- MigrationTest (1 test) ---

func makeV1DB(t *testing.T, e *testutil.Env) string {
	t.Helper()
	dbPath := filepath.Join(e.State, "okdisk.db")
	con := mustOpenSQLite(t, dbPath)
	mustExec(t, con, `
		CREATE TABLE dirs_v1(dir_id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE, replicas INTEGER NOT NULL,
		  epoch INTEGER NOT NULL, head_gen INTEGER NOT NULL, head_hash TEXT NOT NULL, state TEXT NOT NULL,
		  detail TEXT NOT NULL DEFAULT '');
		INSERT INTO dirs_v1 SELECT dir_id,name,replicas,epoch,head_gen,head_hash,state,detail FROM dirs;
		DROP TABLE dirs; ALTER TABLE dirs_v1 RENAME TO dirs;
		ALTER TABLE entries DROP COLUMN attrs;
		DROP TABLE folders; DROP TABLE trash; DROP TABLE trash_items;
		UPDATE meta SET value='1' WHERE key='schema_version';
	`)
	_ = con.Close()
	_ = os.RemoveAll(filepath.Join(e.State, "proof"))
	return dbPath
}

func TestMigration_V1CatalogIsUpgradedOnce(t *testing.T) {
	e := testutil.NewEnv(t, 3)
	e.RegisterAll()
	did := testutil.Str(e.Mkdir("docs", 2), "id")
	e.PutOK(did, "a.txt", []byte("a"))
	dbPath := makeV1DB(t, e)

	// an injected failure of the upgrade leaves the v1 catalog exactly as it was
	before, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read v1 db: %v", err)
	}
	e.Run(testutil.RunOpts{ExpectErr: "io_error", ExtraEnv: map[string]string{"OKDISK_FAIL": "migrate_commit"}}, "status")
	after, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read v1 db after failed upgrade: %v", err)
	}
	if !bytes.Equal(after, before) {
		t.Fatalf("v1 db bytes changed after failed upgrade")
	}

	// a writer opening a v1 catalog upgrades it, then proceeds
	doc := e.PutOK(did, "b.txt", []byte("b"))
	if !containsStr(warningCodes(doc), "catalog_upgraded") {
		t.Fatalf("expected catalog_upgraded warning, got %v", doc)
	}

	// a read-only command upgrades under the exclusive lock, then reopens read-only
	makeV1DB(t, e)
	st := e.OK("status")
	if !containsStr(warningCodes(st), "catalog_upgraded") {
		t.Fatalf("expected catalog_upgraded warning on status, got %v", st)
	}
	if containsStr(warningCodes(e.OK("status")), "catalog_upgraded") {
		t.Fatalf("unexpected catalog_upgraded warning on second status")
	}
	con := mustOpenSQLite(t, dbPath)
	ver := mustQuery(t, con, "SELECT value FROM meta WHERE key='schema_version'")[0][0].(string)
	_ = con.Close()
	if ver != "3" {
		t.Fatalf("expected schema_version=3, got %q", ver)
	}
	if !bytes.Equal(getBytes(e, did, "a.txt"), []byte("a")) {
		t.Fatalf("a.txt mismatch")
	}
	e.OK("folder-create", did, "f")
	e.OK("delete", did, "a.txt")
	if !reflect.DeepEqual(entryNames(e.OK("browse", did)), []nameKind{{"f", "folder"}, {"b.txt", "file"}}) {
		t.Fatalf("browse mismatch")
	}
	if !testutil.Bool(e.OK("check"), "healthy") {
		t.Fatalf("expected healthy")
	}
}
