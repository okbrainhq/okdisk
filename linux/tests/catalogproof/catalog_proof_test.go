package catalogproof

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"okdisk/tests/faultutil"
	"okdisk/tests/testutil"
)

func TestMain(m *testing.M) {
	code := m.Run()
	if err := faultutil.FlushEvidence(); err != nil {
		fmt.Fprintf(os.Stderr, "FlushEvidence failed: %v\n", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

type proofRig struct {
	*faultutil.Rig
}

func newProofRig(t *testing.T) *proofRig {
	t.Helper()
	return &proofRig{Rig: faultutil.NewRig(t, 3)}
}

func (p *proofRig) dbPath(state string) string {
	if state == "" {
		state = p.State
	}
	return filepath.Join(state, "okdisk.db")
}

type sqlStmt struct {
	query string
	args  []any
}

func (p *proofRig) sql(state string, stmts ...sqlStmt) {
	p.T.Helper()
	db, err := testutil.OpenSQLite(p.dbPath(state))
	if err != nil {
		p.T.Fatalf("OpenSQLite: %v", err)
	}
	defer db.Close()
	if err := db.Exec("BEGIN"); err != nil {
		p.T.Fatalf("BEGIN: %v", err)
	}
	for _, s := range stmts {
		if err := db.Exec(s.query, s.args...); err != nil {
			_ = db.Exec("ROLLBACK")
			p.T.Fatalf("SQL %q (%v): %v", s.query, s.args, err)
		}
	}
	if err := db.Exec("COMMIT"); err != nil {
		p.T.Fatalf("COMMIT: %v", err)
	}
}

func (p *proofRig) query(state, q string, args ...any) [][]any {
	p.T.Helper()
	db, err := testutil.OpenSQLiteRO(p.dbPath(state))
	if err != nil {
		p.T.Fatalf("OpenSQLiteRO: %v", err)
	}
	defer db.Close()
	rows, err := db.Query(q, args...)
	if err != nil {
		p.T.Fatalf("Query %q: %v", q, err)
	}
	return rows
}

func (p *proofRig) cachePath(d, state string) string {
	if state == "" {
		state = p.State
	}
	return filepath.Join(state, "proof", d)
}

func (p *proofRig) coherent(stmts ...sqlStmt) {
	p.T.Helper()
	p.sql("", stmts...)
	db, err := testutil.OpenSQLite(p.dbPath(""))
	if err != nil {
		p.T.Fatalf("OpenSQLite integrity: %v", err)
	}
	defer db.Close()
	rows, err := db.Query("PRAGMA integrity_check")
	if err != nil || len(rows) == 0 || fmt.Sprint(rows[0][0]) != "ok" {
		p.T.Fatalf("PRAGMA integrity_check failed: rows=%v err=%v", rows, err)
	}
}

func (p *proofRig) refusedEverywhere(d string, readCodes, paths, writeCodes, cleanupCodes []string) (map[string]any, map[string]any) {
	p.T.Helper()
	before := p.StoresTree()
	if len(writeCodes) == 0 {
		writeCodes = readCodes
	}
	if len(cleanupCodes) == 0 {
		cleanupCodes = []string{"refused", "conflict", "corrupt"}
	}
	for _, path := range paths {
		doc, _ := p.Get(d, path, faultutil.RunOpts{})
		if testutil.Bool(doc, "ok") {
			p.T.Fatalf("get %s answered from a bad index: %v", path, doc)
		}
		assertInStrings(p.T, testutil.Str(doc, "error"), readCodes, "get %s: %v", path, doc)
	}
	lst := p.Run(faultutil.RunOpts{}, "list", d)
	if testutil.Bool(lst, "ok") {
		p.T.Fatalf("list answered from a bad index: %v", lst)
	}
	assertInStrings(p.T, testutil.Str(lst, "error"), readCodes, "list %s: %v", d, lst)
	p.Put(d, "probe.txt", []byte("must not be written"), "", faultutil.RunOpts{ExpectErr: writeCodes})
	p.Run(faultutil.RunOpts{ExpectErr: writeCodes}, "delete", d, "small.txt")
	p.Run(faultutil.RunOpts{ExpectErr: writeCodes}, "preflight", d)
	plan := p.Run(faultutil.RunOpts{ExpectErr: cleanupCodes}, "cleanup-plan")
	chk := p.OK("check")
	if testutil.Bool(chk, "healthy") {
		p.T.Fatalf("expected check healthy=false, got %v", chk)
	}
	after := p.StoresTree()
	if !faultutil.EqualStoresTree(after, before) {
		p.T.Fatalf("a refused command changed store bytes")
	}
	return chk, plan
}

func (p *proofRig) recoverAndVerify() string {
	p.T.Helper()
	cand, _ := p.Rebuild(p.Paths, faultutil.RunOpts{ExpectOK: true})
	st := p.FreshState()
	p.OKOpts(faultutil.RunOpts{State: &st}, "promote", cand)
	for d := range p.Exp {
		p.Verify(d, st, false, false)
		p.VerifyOnStores(d, st)
	}
	p.CheckHealthy(st, true)
	return st
}

func (p *proofRig) rolledBack() string {
	p.T.Helper()
	d := p.SetupDir(2, "docs", nil)
	oldDB := mustReadFile(p.T, p.dbPath(""))
	p.PutOK(d, "small.txt", []byte("v2: newer content"))
	p.DeleteOK(d, "big.bin")
	p.PutOK(d, "new.txt", []byte("created after the copy"))
	mustWriteFile(p.T, p.dbPath(""), oldDB, 0o600)
	return d
}

func (p *proofRig) rootPage(name string) int {
	p.T.Helper()
	cp := filepath.Join(p.Root, "pagemap.db")
	copyFile(p.T, p.dbPath(""), cp)
	defer os.Remove(cp)
	db, err := testutil.OpenSQLite(cp)
	if err != nil {
		p.T.Fatalf("OpenSQLite pagemap: %v", err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT rootpage FROM sqlite_master WHERE name=?", name)
	if err != nil || len(rows) == 0 {
		p.T.Fatalf("rootpage for %s failed: rows=%v err=%v", name, rows, err)
	}
	return int(rows[0][0].(int64))
}

// ======================================================================================
// Small local helpers
// ======================================================================================

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

func mustWriteFile(t *testing.T, path string, data []byte, perm os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, perm); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	mustWriteFile(t, dst, mustReadFile(t, src), 0o600)
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func dirExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

func assertInStrings(t *testing.T, got string, allowed []string, format string, args ...any) {
	t.Helper()
	for _, a := range allowed {
		if got == a {
			return
		}
	}
	t.Fatalf("expected %q in %v: "+format, append([]any{got, allowed}, args...)...)
}

func findDir(t *testing.T, doc map[string]any, id string) map[string]any {
	t.Helper()
	for _, raw := range testutil.Slice(doc, "dirs") {
		if m, ok := raw.(map[string]any); ok && testutil.Str(m, "id") == id {
			return m
		}
	}
	t.Fatalf("dir %s not found in %v", id, doc)
	return nil
}

func hasIndexProblem(problems []any, table, key, problem string) bool {
	for _, raw := range problems {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if testutil.Str(m, "table") == table && testutil.Str(m, "key") == key && testutil.Str(m, "problem") == problem {
			return true
		}
	}
	return false
}

func containsString(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

func cleanEnv(dropPrefixes []string, dropExact []string, extra map[string]string) []string {
	m := make(map[string]string)
	for _, kv := range os.Environ() {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		skip := false
		for _, pref := range dropPrefixes {
			if strings.HasPrefix(k, pref) {
				skip = true
				break
			}
		}
		if !skip {
			for _, ex := range dropExact {
				if k == ex {
					skip = true
					break
				}
			}
		}
		if !skip {
			m[k] = v
		}
	}
	for k, v := range extra {
		m[k] = v
	}
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

func findCCompiler() string {
	if cc := os.Getenv("CC"); cc != "" {
		if p, err := exec.LookPath(cc); err == nil {
			return p
		}
	}
	for _, name := range []string{"cc", "gcc", "clang"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

// ======================================================================================
// F1: a rolled-back (older) STATE database
// ======================================================================================

func TestRolledBackCatalog_EveryReadRefusedNotJustChangedFiles(t *testing.T) {
	p := newProofRig(t)
	d := p.rolledBack()
	// changed, deleted, unchanged and newer-than-the-copy files: all refused, never "not_found"
	chk, _ := p.refusedEverywhere(
		d,
		[]string{"conflict"},
		[]string{"small.txt", "big.bin", "dir/empty", "new.txt"},
		[]string{"conflict", "replica_stale"},
		[]string{"conflict"},
	)
	dd := findDir(t, chk, d)
	if !testutil.Bool(dd, "catalog_behind") {
		t.Fatalf("expected catalog_behind=true, got %v", dd)
	}
	st := p.DirStat(d)
	if !testutil.Bool(st, "catalog_behind") {
		t.Fatalf("expected status catalog_behind=true, got %v", st)
	}
	if testutil.Bool(st, "writable") {
		t.Fatalf("expected status writable=false, got %v", st)
	}
	if !testutil.Bool(st, "latest_unknown") {
		t.Fatalf("expected status latest_unknown=true, got %v", st)
	}
	p.Evidence(map[string]any{"status": st})
	// the documented recovery: rebuild from all stores and promote over the stale DB
	cand, _ := p.Rebuild(p.Paths, faultutil.RunOpts{ExpectOK: true})
	p.OK("promote", cand)
	p.Verify(d, "", false, false)
	p.CheckHealthy("", true)
	p.PutOK(d, "after.txt", []byte("after recovery"))
	p.Verify(d, "", false, false)
	p.recoverAndVerify()
}

func TestRolledBackCatalog_PromoteBackupRestoredInPlace(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", nil)
	cand, _ := p.Rebuild(p.Paths, faultutil.RunOpts{ExpectOK: true})
	p.OK("promote", cand) // leaves STATE/backups/okdisk-*.db
	p.PutOK(d, "small.txt", []byte("newer than the backup"))
	p.DeleteOK(d, "dir/empty")
	bdir := filepath.Join(p.State, "backups")
	entries, err := os.ReadDir(bdir)
	if err != nil {
		t.Fatalf("readdir %s: %v", bdir, err)
	}
	var backups []string
	for _, e := range entries {
		backups = append(backups, e.Name())
	}
	sort.Strings(backups)
	if len(backups) == 0 {
		t.Fatalf("no backups found in %s", bdir)
	}
	copyFile(t, filepath.Join(bdir, backups[len(backups)-1]), p.dbPath(""))
	doc, _ := p.Get(d, "small.txt", faultutil.RunOpts{})
	if testutil.Str(doc, "error") != "conflict" {
		t.Fatalf("expected conflict for small.txt, got %v", doc)
	}
	doc, _ = p.Get(d, "dir/empty", faultutil.RunOpts{})
	if testutil.Str(doc, "error") != "conflict" {
		t.Fatalf("deleted file served from a restored backup: %v", doc)
	}
}

func TestRolledBackCatalog_GapBeyondHeadStillDetected(t *testing.T) {
	p := newProofRig(t)
	d := p.rolledBack()
	head := testutil.Int(p.DirStat(d), "generation")
	for _, sid := range p.Members(d) {
		commitPath := filepath.Join(p.PathOf(sid), "dirs", d, "commits", fmt.Sprintf("%020d.json", head+1))
		if err := os.Chmod(filepath.Dir(commitPath), 0o700); err != nil {
			t.Fatalf("chmod commits dir: %v", err)
		}
		p.Hide(commitPath)
	}
	doc, _ := p.Get(d, "small.txt", faultutil.RunOpts{})
	if testutil.Str(doc, "error") != "conflict" {
		t.Fatalf("expected conflict, got %v", doc)
	}
	p.Run(faultutil.RunOpts{ExpectErr: []string{"conflict"}}, "list", d)
	p.Run(faultutil.RunOpts{ExpectErr: []string{"conflict"}}, "cleanup-plan")
	if testutil.Bool(p.OK("check"), "healthy") {
		t.Fatalf("expected check healthy=false")
	}
}

// ======================================================================================
// F5: damaged or coherently stale index rows
// ======================================================================================

func TestIndexDisagreement_EntriesIndexPageLostWriteAndZeroed(t *testing.T) {
	for _, variant := range []string{"lost_write", "zeroed"} {
		t.Run(variant, func(t *testing.T) {
			p := newProofRig(t)
			p.RegisterAll()
			d := testutil.Str(p.OK("mkdir", "docs", "2"), "id")
			p.Exp[d] = make(map[string][]byte)
			page := p.rootPage("sqlite_autoindex_entries_1")
			dbBytes := mustReadFile(t, p.dbPath(""))
			oldPage := append([]byte(nil), dbBytes[(page-1)*4096:page*4096]...)
			for _, item := range []struct {
				k string
				v []byte
			}{
				{"small.txt", []byte("alpha\n")},
				{"big.bin", testutil.Blob("big", 300*1024+17)},
				{"more/one", testutil.Blob("one", 5000)},
			} {
				p.PutOK(d, item.k, item.v)
			}
			good := mustReadFile(t, p.dbPath(""))
			raw := append([]byte(nil), good...)
			if variant == "lost_write" {
				copy(raw[(page-1)*4096:page*4096], oldPage)
			} else {
				for i := (page-1)*4096 + 100; i < page*4096; i++ {
					raw[i] = 0
				}
			}
			mustWriteFile(t, p.dbPath(""), raw, 0o600)
			chk, _ := p.refusedEverywhere(
				d,
				[]string{"corrupt", "io_error"},
				[]string{"small.txt", "more/one", "nope"},
				[]string{"corrupt", "io_error", "replica_stale"},
				nil,
			)
			if testutil.Str(chk, "database_integrity") == "ok" {
				t.Fatalf("expected database_integrity != ok, got %v", chk)
			}
			p.Evidence(map[string]any{"variant": variant, "integrity": testutil.Str(chk, "database_integrity")})
			// every live byte is still on every member; the stores alone recover everything
			p.VerifyOnStores(d)
			mustWriteFile(t, p.dbPath(""), good, 0o600)
			p.Verify(d, "", false, false)
			p.recoverAndVerify()
		})
	}
}

func TestIndexDisagreement_CoherentStaleEntryRow(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", nil)
	old := append([]byte(nil), p.Exp[d]["small.txt"]...)
	rows := p.query("", "SELECT generation, object, size FROM entries WHERE dir_id=? AND path='small.txt'", d)
	if len(rows) == 0 {
		t.Fatalf("small.txt row not found")
	}
	row := rows[0]
	p.PutOK(d, "small.txt", []byte("v2 small"))
	// the row reverts to its older (valid, consistent) content while the head row stays current
	p.coherent(sqlStmt{
		query: "UPDATE entries SET generation=?, object=?, size=? WHERE dir_id=? AND path='small.txt'",
		args:  []any{row[0], row[1], row[2], d},
	})
	chk, _ := p.refusedEverywhere(d, []string{"corrupt"}, []string{"small.txt", "big.bin"}, nil, nil)
	dd := findDir(t, chk, d)
	if testutil.Bool(dd, "index_consistent") {
		t.Fatalf("expected index_consistent=false, got %v", dd)
	}
	if !hasIndexProblem(testutil.Slice(dd, "index_problems"), "entries", "small.txt", "differs_from_history") {
		t.Fatalf("expected differs_from_history problem in %v", dd)
	}
	if testutil.Str(chk, "database_integrity") != "ok" {
		t.Fatalf("expected database_integrity=ok, got %v", chk)
	}
	if bytes.Equal(old, p.Exp[d]["small.txt"]) {
		t.Fatalf("expected updated small.txt to differ from old")
	}
	p.recoverAndVerify()
}

func TestIndexDisagreement_MissingEntryRowIsNotNotFound(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", nil)
	p.coherent(sqlStmt{query: "DELETE FROM entries WHERE dir_id=? AND path='big.bin'", args: []any{d}})
	doc, _ := p.Get(d, "big.bin", faultutil.RunOpts{})
	if testutil.Str(doc, "error") != "corrupt" {
		t.Fatalf("a lost row was reported as %v", doc)
	}
	chk, _ := p.refusedEverywhere(d, []string{"corrupt"}, []string{"big.bin", "small.txt"}, nil, nil)
	dd := findDir(t, chk, d)
	if !hasIndexProblem(testutil.Slice(dd, "index_problems"), "entries", "big.bin", "missing_from_index") {
		t.Fatalf("expected missing_from_index problem in %v", dd)
	}
	// check verified the objects from the history, not from the damaged index
	for _, raw := range testutil.Slice(dd, "members") {
		m, _ := raw.(map[string]any)
		if testutil.Int(m, "missing_objects") != 0 {
			t.Fatalf("expected missing_objects=0, got %v", m)
		}
	}
	p.recoverAndVerify()
}

func TestIndexDisagreement_ResurrectedTombstoneRefused(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", nil)
	p.DeleteOK(d, "small.txt")
	p.coherent(sqlStmt{
		query: "UPDATE entries SET deleted=0, object=?, size=6 WHERE dir_id=? AND path='small.txt'",
		args:  []any{testutil.SHA256Hex([]byte("alpha\n")), d},
	})
	p.refusedEverywhere(d, []string{"corrupt"}, []string{"small.txt"}, nil, nil)
	p.recoverAndVerify()
}

func TestIndexDisagreement_LostMembersIdemAndRetiredRows(t *testing.T) {
	cases := []struct {
		label string
		stmt  string
	}{
		{"members", "DELETE FROM members WHERE dir_id=? AND pos=1"},
		{"idem", "DELETE FROM idem WHERE dir_id=?"},
		{"dirs_epoch", "UPDATE dirs SET epoch=epoch+1 WHERE dir_id=?"},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			p := newProofRig(t)
			d := p.SetupDir(2, "docs", nil)
			p.PutOK(d, "keyed", []byte("keyed payload"), "k-1")
			p.coherent(sqlStmt{query: tc.stmt, args: []any{d}})
			p.refusedEverywhere(
				d,
				[]string{"corrupt", "replica_unavailable"},
				[]string{"small.txt"},
				[]string{"corrupt", "replica_unavailable", "conflict"},
				nil,
			)
			// an idempotent replay must not be answered from the bad index either
			rep := p.Run(faultutil.RunOpts{}, "put", d, "keyed", p.Inp([]byte("keyed payload")), "k-1")
			if testutil.Bool(rep, "ok") && (!testutil.HasKey(rep, "replayed") || rep["replayed"] == nil) {
				t.Fatalf("idempotent replay answered unexpectedly from bad index: %v", rep)
			}
			p.recoverAndVerify()
		})
	}
}

func TestIndexDisagreement_WholeDirectoryLostFromIndex(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", nil)
	d2 := p.SetupDir(2, "other", map[string][]byte{"o.txt": []byte("other dir")})
	live := make(map[string]bool)
	for _, v := range p.Exp[d] {
		live[testutil.SHA256Hex(v)] = true
	}
	members := p.Members(d)
	var stmts []sqlStmt
	for _, tbl := range []string{"entries", "members", "idem", "retired", "dirs"} {
		stmts = append(stmts, sqlStmt{query: fmt.Sprintf("DELETE FROM %s WHERE dir_id=?", tbl), args: []any{d}})
	}
	p.coherent(stmts...)
	for _, args := range [][]string{
		{"get", d, "small.txt", filepath.Join(p.Root, "x")},
		{"list", d},
	} {
		doc := p.Run(faultutil.RunOpts{}, args...)
		if testutil.Str(doc, "error") != "conflict" {
			t.Fatalf("lost directory answered as %v", doc)
		}
	}
	chk := p.OK("check")
	if testutil.Bool(chk, "healthy") {
		t.Fatalf("expected healthy=false, got %v", chk)
	}
	foundUnknown := false
	for _, raw := range testutil.Slice(chk, "unknown_dirs") {
		if m, ok := raw.(map[string]any); ok && testutil.Str(m, "dir_id") == d {
			foundUnknown = true
			break
		}
	}
	if !foundUnknown {
		t.Fatalf("expected %s in unknown_dirs: %v", d, chk)
	}
	// cleanup keeps every object of a directory the index does not know
	plan := p.OK("cleanup-plan")
	for _, raw := range testutil.Slice(plan, "items") {
		item, _ := raw.(map[string]any)
		if testutil.Str(item, "kind") == "object" && live[filepath.Base(testutil.Str(item, "path"))] {
			t.Fatalf("objects of the lost directory were planned: %v", item)
		}
	}
	p.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	p.Verify(d2, "", false, false)
	for _, sid := range members {
		for _, v := range p.Exp[d] {
			if !fileExists(p.Obj(p.PathOf(sid), testutil.SHA256Hex(v))) {
				t.Fatalf("missing object on store %s", sid)
			}
		}
	}
	p.recoverAndVerify()
}

func TestIndexDisagreement_DirsRowLostButRowsLeft(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", nil)
	p.coherent(sqlStmt{query: "DELETE FROM dirs WHERE dir_id=?", args: []any{d}})
	chk := p.OK("check")
	if testutil.Bool(chk, "healthy") {
		t.Fatalf("expected healthy=false, got %v", chk)
	}
	if !containsString(testutil.StringSlice(chk, "orphan_rows"), d) {
		t.Fatalf("expected %s in orphan_rows: %v", d, chk)
	}
	before := p.StoresTree()
	p.Run(faultutil.RunOpts{ExpectErr: []string{"refused"}}, "cleanup-plan")
	if !faultutil.EqualStoresTree(p.StoresTree(), before) {
		t.Fatalf("refused cleanup-plan changed stores")
	}
	p.Run(faultutil.RunOpts{ExpectErr: []string{"conflict"}}, "list", d)
}

func TestIndexDisagreement_CorruptionBetweenPlanAndApply(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", nil)
	p.PutOK(d, "small.txt", []byte("v2")) // alpha becomes garbage
	plan := p.OK("cleanup-plan")
	alphaHash := testutil.SHA256Hex([]byte("alpha\n"))
	foundAlpha := false
	for _, raw := range testutil.Slice(plan, "items") {
		item, _ := raw.(map[string]any)
		if filepath.Base(testutil.Str(item, "path")) == alphaHash {
			foundAlpha = true
			break
		}
	}
	if !foundAlpha {
		t.Fatalf("expected %s in cleanup-plan items: %v", alphaHash, plan)
	}
	p.coherent(sqlStmt{query: "DELETE FROM entries WHERE dir_id=? AND path='big.bin'", args: []any{d}})
	before := p.StoresTree()
	app := p.Run(faultutil.RunOpts{}, "cleanup-apply", testutil.Str(plan, "plan_id"))
	if testutil.Bool(app, "ok") {
		t.Fatalf("expected cleanup-apply failure, got %v", app)
	}
	assertInStrings(t, testutil.Str(app, "error"), []string{"corrupt", "refused", "plan_stale"}, "cleanup-apply: %v", app)
	if !faultutil.EqualStoresTree(p.StoresTree(), before) {
		t.Fatalf("apply touched a store after the index went bad")
	}
}

func TestIndexDisagreement_LogicallyConsistentStaleEntriesTable(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", nil)
	old := filepath.Join(p.Root, "older.db")
	copyFile(t, p.dbPath(""), old)
	p.PutOK(d, "small.txt", []byte("newer"))
	p.DeleteOK(d, "dir/empty")

	db, err := testutil.OpenSQLite(p.dbPath(""))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	if err := db.Exec("ATTACH DATABASE ? AS o", old); err != nil {
		db.Close()
		t.Fatalf("ATTACH: %v", err)
	}
	if err := db.Exec("BEGIN"); err != nil {
		db.Close()
		t.Fatalf("BEGIN: %v", err)
	}
	if err := db.Exec("DELETE FROM entries WHERE dir_id=?", d); err != nil {
		db.Close()
		t.Fatalf("DELETE: %v", err)
	}
	if err := db.Exec("INSERT INTO entries SELECT * FROM o.entries WHERE dir_id=?", d); err != nil {
		db.Close()
		t.Fatalf("INSERT: %v", err)
	}
	if err := db.Exec("COMMIT"); err != nil {
		db.Close()
		t.Fatalf("COMMIT: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	p.refusedEverywhere(d, []string{"corrupt"}, []string{"small.txt", "dir/empty", "big.bin"}, nil, nil)
	p.recoverAndVerify()
}

// ======================================================================================
// Proof cache: advisory only
// ======================================================================================

func TestProofCache_ColdWarmAndDamagedCache(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", nil)
	p.Verify(d, "", false, false)
	cp := p.cachePath(d, "")
	if !fileExists(cp) {
		t.Fatalf("a verified read records its proof: %s missing", cp)
	}
	if err := os.Remove(cp); err != nil { // cold: replay from a member
		t.Fatalf("remove cache: %v", err)
	}
	p.Verify(d, "", false, false)
	// damaged: checksum rejects it, replay again
	b := mustReadFile(t, cp)
	b[40] ^= 1
	mustWriteFile(t, cp, b, 0o600)
	p.Verify(d, "", false, false)
	mustWriteFile(t, cp, []byte("garbage\n"), 0o600)
	p.Verify(d, "", false, false)
	// a damaged cache never lets a disagreeing index pass
	p.sql("", sqlStmt{query: "DELETE FROM entries WHERE dir_id=? AND path='small.txt'", args: []any{d}})
	doc, _ := p.Get(d, "big.bin", faultutil.RunOpts{})
	if testutil.Str(doc, "error") != "corrupt" {
		t.Fatalf("expected corrupt, got %v", doc)
	}
}

func TestProofCache_CacheOfOtherHeadIsNotUsed(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", nil)
	p.Verify(d, "", false, false)
	cp := p.cachePath(d, "")
	stale := mustReadFile(t, cp)
	p.PutOK(d, "small.txt", []byte("v2"))
	mustWriteFile(t, cp, stale, 0o600)
	p.Verify(d, "", false, false)
	p.PutOK(d, "x", []byte("x"))
	p.Verify(d, "", false, false)
}

func TestProofCache_UnprovableReadsAreExplicit(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", nil)
	members := p.Members(d)
	for _, sid := range members {
		p.Hide(p.PathOf(sid))
	}
	if err := os.Remove(p.cachePath(d, "")); err != nil {
		t.Fatalf("remove cache: %v", err)
	}
	lst := p.OK("list", d)
	if !testutil.Bool(lst, "latest_unknown") {
		t.Fatalf("expected latest_unknown=true, got %v", lst)
	}
	if testutil.Bool(lst, "index_verified") {
		t.Fatalf("expected index_verified=false, got %v", lst)
	}
	hasCurrencyUnproven := false
	for _, raw := range testutil.Slice(lst, "warnings") {
		if m, ok := raw.(map[string]any); ok && testutil.Str(m, "code") == "currency_unproven" {
			hasCurrencyUnproven = true
			break
		}
	}
	if !hasCurrencyUnproven {
		t.Fatalf("expected currency_unproven warning in %v", lst)
	}
	doc, _ := p.Get(d, "nope", faultutil.RunOpts{})
	if testutil.Str(doc, "error") != "replica_unavailable" {
		t.Fatalf("absence asserted without proof: %v", doc)
	}
	for _, sid := range members {
		p.Unhide(p.PathOf(sid))
	}
	p.Verify(d, "", false, false)
}

// ======================================================================================
// F4: a fenced retiree rolled back to its pre-rebalance snapshot
// ======================================================================================

func TestRetiredRollback_CheckFlagsAndRepairRefences(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", nil)
	m := p.Members(d)
	var spare string
	for _, s := range p.IDs {
		if !containsString(m, s) {
			spare = s
			break
		}
	}
	old := m[0]
	op := p.PathOf(old)
	snap := p.SnapshotStore(op, "old")
	rb := p.OK("rebalance", d, old, spare)
	if !testutil.Bool(rb, "old_store_fenced") {
		t.Fatalf("expected old_store_fenced=true, got %v", rb)
	}
	p.PutOK(d, "small.txt", []byte("v2 after rebalance"))
	p.CheckHealthy("", true)
	p.RestoreContents(op, snap) // fence lost (same root inode)
	chk := p.CheckHealthy("", false)
	dd := findDir(t, chk, d)
	var ret map[string]any
	for _, raw := range testutil.Slice(dd, "retired") {
		if r, ok := raw.(map[string]any); ok && testutil.Str(r, "store") == old {
			ret = r
			break
		}
	}
	if ret == nil {
		t.Fatalf("retired entry for %s not found in %v", old, dd)
	}
	if !testutil.Bool(ret, "fenced") {
		t.Fatalf("expected fenced=true: %v", ret)
	}
	if testutil.Bool(ret, "fence_present") {
		t.Fatalf("expected fence_present=false: %v", ret)
	}
	if !strings.Contains(testutil.Str(ret, "action"), "re-fence") {
		t.Fatalf("expected re-fence in action: %v", ret)
	}
	p.Evidence(map[string]any{"retired": ret})
	// cleanup does not release the rolled-back retiree's objects while it lacks its fence
	opTree, err := testutil.TreeSnapshot(op)
	if err != nil {
		t.Fatalf("TreeSnapshot: %v", err)
	}
	oldObjs := make(map[string]bool)
	for k, v := range opTree {
		if strings.HasPrefix(k, "objects/") && v.Digest != "" {
			oldObjs[filepath.Base(k)] = true
		}
	}
	plan := p.OK("cleanup-plan")
	for _, raw := range testutil.Slice(plan, "items") {
		item, _ := raw.(map[string]any)
		if testutil.Str(item, "store") == old && testutil.Str(item, "kind") == "object" {
			t.Fatalf("objects of a retiree that lost its fence were planned: %v", item)
		}
	}
	hasNote := false
	for _, raw := range testutil.Slice(plan, "notes") {
		if n, ok := raw.(map[string]any); ok && testutil.Str(n, "dir_id") == d && testutil.Str(n, "store") == old {
			hasNote = true
			break
		}
	}
	if !hasNote {
		t.Fatalf("expected note for (%s, %s) in %v", d, old, plan["notes"])
	}
	p.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	rep := p.OK("repair", d)
	if testutil.Int(rep, "retired_fenced") < 1 {
		t.Fatalf("expected retired_fenced >= 1: %v", rep)
	}
	if !pathExists(filepath.Join(op, "dirs", d, "retired.json")) {
		t.Fatalf("expected retired.json to exist after repair")
	}
	p.CheckHealthy("", true)
	// once re-fenced its copies are real garbage and are collected
	plan = p.OK("cleanup-plan")
	fromOld := make(map[string]bool)
	for _, raw := range testutil.Slice(plan, "items") {
		item, _ := raw.(map[string]any)
		if testutil.Str(item, "store") == old && testutil.Str(item, "kind") == "object" {
			fromOld[filepath.Base(testutil.Str(item, "path"))] = true
		}
	}
	if len(fromOld) == 0 {
		t.Fatalf("expected objects from old store to be planned: %v", plan["items"])
	}
	for obj := range fromOld {
		if !oldObjs[obj] {
			t.Fatalf("unexpected object %s planned from old store: %v", obj, plan["items"])
		}
	}
	p.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	p.Verify(d, "", false, false)
	p.VerifyOnStores(d)
	// a DB-less rebuild from the re-fenced retiree alone cannot claim the directory
	_, rbd := p.Rebuild([]string{op}, faultutil.RunOpts{ExpectOK: true})
	var got map[string]any
	for _, raw := range testutil.Slice(rbd, "dirs") {
		if m, ok := raw.(map[string]any); ok && testutil.Str(m, "id") == d {
			got = m
			break
		}
	}
	if got != nil && testutil.Str(got, "state") == "ok" {
		t.Fatalf("re-fenced retiree alone claimed dir ok: %v", rbd)
	}
	p.recoverAndVerify()
}

// ======================================================================================
// F7: duplicate JSON key; UB sort of an empty set
// ======================================================================================

func TestHygiene_CleanupApplyJSONHasUniqueKeys(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", nil)
	p.PutOK(d, "small.txt", []byte("v2"))
	plan := p.OK("cleanup-plan")

	runStrict := func(args ...string) map[string]any {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		argv := append([]string{"--state", p.State}, args...)
		cmd := exec.CommandContext(ctx, p.CLI, argv...)
		cmd.Env = cleanEnv([]string{"OKDISK_"}, nil, nil)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("exec %v: %v", args, err)
		}
		v, err := testutil.ParseJSONNoDupKeys(out)
		if err != nil {
			t.Fatalf("ParseJSONNoDupKeys(%v): %v\nraw=%s", args, err, string(out))
		}
		doc, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("expected JSON object for %v, got %T", args, v)
		}
		return doc
	}

	doc := runStrict("cleanup-apply", testutil.Str(plan, "plan_id"))
	if !testutil.Bool(doc, "ok") {
		t.Fatalf("expected ok=true, got %v", doc)
	}
	skVal, ok := doc["skipped"].(float64)
	if !ok || math.Trunc(skVal) != skVal {
		t.Fatalf("expected integer skipped, got %T (%v)", doc["skipped"], doc["skipped"])
	}
	if _, ok := doc["skipped_items"].([]any); !ok {
		t.Fatalf("expected array skipped_items, got %T (%v)", doc["skipped_items"], doc["skipped_items"])
	}
	for _, cmd := range [][]string{{"check"}, {"status"}, {"list", d}, {"cleanup-plan"}} {
		_ = runStrict(cmd...)
	}
}

func TestHygiene_UBSanEmptySetsHaltOnError(t *testing.T) {
	p := newProofRig(t)
	cc := findCCompiler()
	if cc == "" {
		if faultutil.Strict() {
			t.Fatalf("no C compiler for the UBSan build")
		}
		t.Skip("no C compiler for the UBSan build")
	}
	bdir, err := os.MkdirTemp("", "okdisk-ubsan-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	defer os.RemoveAll(bdir)

	buildCtx, buildCancel := context.WithTimeout(context.Background(), 600*time.Second)
	defer buildCancel()
	makeCmd := exec.CommandContext(
		buildCtx, "make", "-s", "-f", "linux/core.mk", "core",
		"BUILD="+bdir,
		"OPT=-O1 -g",
		"EXTRA_CFLAGS=-fsanitize=undefined -fno-sanitize-recover=undefined",
	)
	makeCmd.Dir = testutil.RepoRoot()
	var makeStderr bytes.Buffer
	makeCmd.Stderr = &makeStderr
	if err := makeCmd.Run(); err != nil {
		msg := makeStderr.String()
		if len(msg) > 400 {
			msg = msg[len(msg)-400:]
		}
		if faultutil.Strict() {
			t.Fatalf("UBSan build failed: %v\n%s", err, msg)
		}
		t.Skipf("UBSan build failed: %v\n%s", err, msg)
	}

	ub := filepath.Join(bdir, "okdiskctl")
	baseEnv := cleanEnv([]string{"OKDISK_"}, nil, map[string]string{
		"UBSAN_OPTIONS": "halt_on_error=1:print_stacktrace=1",
	})
	p.RegisterAll()

	runUB := func(args ...string) map[string]any {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		argv := append([]string{"--state", p.State}, args...)
		cmd := exec.CommandContext(ctx, ub, argv...)
		cmd.Env = baseEnv
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		rc := 0
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				rc = ee.ExitCode()
			} else {
				t.Fatalf("exec %v: %v", args, err)
			}
		}
		if bytes.Contains(stderr.Bytes(), []byte("runtime error")) {
			s := stderr.String()
			if len(s) > 800 {
				s = s[len(s)-800:]
			}
			t.Fatalf("UBSan runtime error for %v: %s", args, s)
		}
		var lines []string
		for _, l := range strings.Split(stdout.String(), "\n") {
			if strings.TrimSpace(l) != "" {
				lines = append(lines, l)
			}
		}
		if len(lines) != 1 {
			s := stderr.String()
			if len(s) > 400 {
				s = s[len(s)-400:]
			}
			t.Fatalf("expected 1 JSON line for %v (rc=%d): out=%q err=%s", args, rc, stdout.String(), s)
		}
		v, perr := testutil.ParseJSONNoDupKeys([]byte(lines[0]))
		if perr != nil {
			t.Fatalf("ParseJSONNoDupKeys(%v): %v", args, perr)
		}
		return v.(map[string]any)
	}

	// empty catalog (stores, no directories): empty sets everywhere
	if !testutil.Bool(runUB("check"), "ok") {
		t.Fatalf("check failed on empty catalog")
	}
	pl := runUB("cleanup-plan")
	if !testutil.Bool(pl, "ok") {
		t.Fatalf("cleanup-plan failed: %v", pl)
	}
	if !testutil.Bool(runUB("cleanup-apply", testutil.Str(pl, "plan_id")), "ok") {
		t.Fatalf("cleanup-apply failed")
	}

	// a store whose only object is garbage: its keep-set is empty while objects/ is not
	solo := testutil.Str(runUB("mkdir", "solo", "1"), "id")
	// (a deleted file's payload stays in the bin since schema v2, so the garbage is the
	// payload of a put that crashed before its decision; the next commit decides it)
	{
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, ub, "--state", p.State, "put", solo, "gone", p.Inp([]byte("deleted payload")))
		cmd.Env = append(append([]string(nil), baseEnv...), "OKDISK_CRASH=after_prepare")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := cmd.Run()
		rc := 0
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				rc = ee.ExitCode()
			} else {
				t.Fatalf("exec crash put: %v", err)
			}
		}
		if bytes.Contains(stderr.Bytes(), []byte("runtime error")) {
			t.Fatalf("UBSan runtime error: %s", stderr.String())
		}
		if rc != testutil.CrashExit {
			t.Fatalf("expected crash exit %d, got %d (stderr=%s)", testutil.CrashExit, rc, stderr.String())
		}
	}
	if !testutil.Bool(runUB("folder-create", solo, "empty"), "ok") {
		t.Fatalf("folder-create failed")
	}
	if !testutil.Bool(runUB("check"), "healthy") {
		t.Fatalf("check not healthy")
	}
	pl = runUB("cleanup-plan")
	wantHash := testutil.SHA256Hex([]byte("deleted payload"))
	found := false
	for _, raw := range testutil.Slice(pl, "items") {
		item, _ := raw.(map[string]any)
		if filepath.Base(testutil.Str(item, "path")) == wantHash {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected %s in cleanup-plan items: %v", wantHash, pl)
	}
	if !testutil.Bool(runUB("cleanup-apply", testutil.Str(pl, "plan_id")), "ok") {
		t.Fatalf("cleanup-apply failed")
	}
	pl = runUB("cleanup-plan") // purges the trash of a store with an empty keep-set
	if !testutil.Bool(runUB("cleanup-apply", testutil.Str(pl, "plan_id")), "ok") {
		t.Fatalf("cleanup-apply purge failed")
	}

	d := testutil.Str(runUB("mkdir", "docs", "2"), "id")
	inp := p.Inp([]byte("ub"))
	if !testutil.Bool(runUB("put", d, "f", inp), "ok") {
		t.Fatalf("put f failed")
	}
	if !testutil.Bool(runUB("put", d, "f", p.Inp([]byte("ub2"))), "ok") {
		t.Fatalf("put f ub2 failed")
	}
	if !testutil.Bool(runUB("list", d), "ok") {
		t.Fatalf("list failed")
	}
	if !testutil.Bool(runUB("check"), "healthy") {
		t.Fatalf("check failed")
	}
	pl = runUB("cleanup-plan")
	if !testutil.Bool(runUB("cleanup-apply", testutil.Str(pl, "plan_id")), "ok") {
		t.Fatalf("cleanup-apply failed")
	}
	// an absurd generation number in a commit file name: no overflow, treated as newer history
	stDoc := runUB("status")
	dd := findDir(t, stDoc, d)
	mp := p.PathOf(testutil.StringSlice(dd, "stores")[0])
	huge := filepath.Join(mp, "dirs", d, "commits", strings.Repeat("9", 20)+".json")
	mustWriteFile(t, huge, []byte("{}\n"), 0o600)
	defer os.Remove(huge)
	if got := testutil.Str(runUB("get", d, "f", filepath.Join(p.Root, "ub-out")), "error"); got != "conflict" {
		t.Fatalf("expected conflict, got %q", got)
	}
	if testutil.Bool(runUB("check"), "healthy") {
		t.Fatalf("expected check healthy=false")
	}
	if testutil.Bool(runUB("cleanup-plan"), "ok") {
		t.Fatalf("expected cleanup-plan ok=false")
	}
}

// ======================================================================================
// Cleanup: incomplete evidence is never an empty keep-set
// ======================================================================================

func TestCleanupEvidence_InjectedReplayFailureRefusesPlanAndApply(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", nil)
	p.PutOK(d, "small.txt", []byte("v2"))
	before := p.StoresTree()
	p.Run(faultutil.RunOpts{
		ExtraEnv:  map[string]string{"OKDISK_FAIL": "cleanup_replay"},
		ExpectErr: []string{"refused"},
	}, "cleanup-plan")
	plan := p.OK("cleanup-plan")
	p.Run(faultutil.RunOpts{
		ExtraEnv:  map[string]string{"OKDISK_FAIL": "cleanup_replay"},
		ExpectErr: []string{"refused"},
	}, "cleanup-apply", testutil.Str(plan, "plan_id"))
	if !faultutil.EqualStoresTree(p.StoresTree(), before) {
		t.Fatalf("a refused cleanup changed store bytes")
	}
	p.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	p.Verify(d, "", false, false)
	p.VerifyOnStores(d)
}

func (p *proofRig) unknownDir() (string, string) {
	p.T.Helper()
	p.RegisterAll()
	oldState := filepath.Join(p.Root, "state-old")
	if err := testutil.CopyTree(p.State, oldState); err != nil {
		p.T.Fatalf("CopyTree state: %v", err)
	}
	d := p.SetupDir(2, "newer", nil)
	for i := 0; i < 3; i++ {
		p.PutOK(d, fmt.Sprintf("f%d", i), testutil.Blob(fmt.Sprintf("u%d", i), 2000+i))
	}
	return d, oldState
}

func (p *proofRig) dropPrepares(d, sid string) {
	p.T.Helper()
	pdir := filepath.Join(p.PathOf(sid), "dirs", d, "prepare")
	if dirExists(pdir) {
		if err := os.Rename(pdir, filepath.Join(p.Root, "prepare-hidden-"+sid)); err != nil {
			p.T.Fatalf("move prepare dir: %v", err)
		}
	}
}

func (p *proofRig) assertKept(d, oldState, sid string) {
	p.T.Helper()
	live := make(map[string]bool)
	for _, v := range p.Exp[d] {
		live[testutil.SHA256Hex(v)] = true
	}
	plan := p.OKOpts(faultutil.RunOpts{State: &oldState}, "cleanup-plan")
	for _, raw := range testutil.Slice(plan, "items") {
		item, _ := raw.(map[string]any)
		if testutil.Str(item, "kind") == "object" && testutil.Str(item, "store") == sid {
			if live[filepath.Base(testutil.Str(item, "path"))] {
				p.T.Fatalf("objects of an unknown directory were planned on %s: %v", sid, item)
			}
		}
	}
	p.OKOpts(faultutil.RunOpts{State: &oldState}, "cleanup-apply", testutil.Str(plan, "plan_id"))
	for _, v := range p.Exp[d] {
		if !fileExists(p.Obj(p.PathOf(sid), testutil.SHA256Hex(v))) {
			p.T.Fatalf("live object missing on %s after cleanup", sid)
		}
	}
}

func TestCleanupEvidence_UnknownDirMissingTailOnOneStore(t *testing.T) {
	p := newProofRig(t)
	d, oldState := p.unknownDir()
	m := p.Members(d)
	head := testutil.Int(p.DirStat(d), "generation")
	tail := filepath.Join(p.PathOf(m[0]), "dirs", d, "commits", fmt.Sprintf("%020d.json", head))
	if err := os.Rename(tail, filepath.Join(p.Root, "tail-hidden")); err != nil {
		t.Fatalf("rename tail: %v", err)
	}
	p.dropPrepares(d, m[0]) // decided prepares were cleaned by the newer catalog
	p.assertKept(d, oldState, m[0])
}

func TestCleanupEvidence_UnknownDirMissingCommitsDirectoryOnOneStore(t *testing.T) {
	p := newProofRig(t)
	d, oldState := p.unknownDir()
	m := p.Members(d)
	cdir := filepath.Join(p.PathOf(m[0]), "dirs", d, "commits")
	if err := os.Rename(cdir, filepath.Join(p.Root, "commits-hidden")); err != nil {
		t.Fatalf("move commits: %v", err)
	}
	p.dropPrepares(d, m[0])
	p.assertKept(d, oldState, m[0])
}

func TestCleanupEvidence_UnknownDirHintOnlyOnOneStore(t *testing.T) {
	p := newProofRig(t)
	d, oldState := p.unknownDir()
	m := p.Members(d)
	ddir := filepath.Join(p.PathOf(m[0]), "dirs", d)
	if err := os.Rename(ddir, filepath.Join(p.Root, "dir-hidden")); err != nil {
		t.Fatalf("move dir: %v", err)
	}
	p.assertKept(d, oldState, m[0])
}

func TestCleanupEvidence_UnknownDirWithNoHistoryAnywhereRefuses(t *testing.T) {
	p := newProofRig(t)
	d, oldState := p.unknownDir()
	for _, sp := range p.Paths {
		q := filepath.Join(sp, "dirs", d)
		if dirExists(q) {
			if err := os.Rename(q, filepath.Join(p.Root, "gone-"+filepath.Base(sp))); err != nil {
				t.Fatalf("move %s: %v", q, err)
			}
		}
	}
	before := p.StoresTree()
	p.Run(faultutil.RunOpts{State: &oldState, ExpectErr: []string{"refused"}}, "cleanup-plan")
	if !faultutil.EqualStoresTree(p.StoresTree(), before) {
		t.Fatalf("refused cleanup-plan changed stores")
	}
}

// ======================================================================================
// Unproven store cleanup
// ======================================================================================

func TestUnprovenStoreCleanup_R1UnknownDirLostTailKeepsObjectsAndTrash(t *testing.T) {
	p := newProofRig(t)
	p.RegisterAll()
	known := p.OK("mkdir", "known", "1")
	kd := testutil.Str(known, "id")
	ks := testutil.StringSlice(known, "stores")[0]
	p.Exp[kd] = make(map[string][]byte)
	p.PutOK(kd, "k", []byte("known v1"))
	p.PutOK(kd, "k", []byte("known v2")) // v1 is real garbage on the known store
	oldState := filepath.Join(p.Root, "state-old")
	if err := testutil.CopyTree(p.State, oldState); err != nil {
		t.Fatalf("CopyTree: %v", err)
	}
	p.Hide(p.PathOf(ks))
	solo := p.OK("mkdir", "solo", "1")
	sd := testutil.Str(solo, "id")
	ss := testutil.StringSlice(solo, "stores")[0]
	p.Exp[sd] = make(map[string][]byte)
	p.PutOK(sd, "p1", []byte("first payload"))
	p.PutOK(sd, "p2", []byte("final payload"))
	p.Unhide(p.PathOf(ks))
	sp := p.PathOf(ss)
	head := testutil.Int(p.DirStat(sd), "generation")
	if err := os.Rename(
		filepath.Join(sp, "dirs", sd, "commits", fmt.Sprintf("%020d.json", head)),
		filepath.Join(p.Root, "lost-tail"),
	); err != nil {
		t.Fatalf("rename tail: %v", err)
	}
	if err := os.Rename(
		filepath.Join(sp, "dirs", sd, "prepare"),
		filepath.Join(p.Root, "lost-prepares"),
	); err != nil {
		t.Fatalf("rename prepare: %v", err)
	}
	// an earlier plan's trash on the affected store
	tdir := filepath.Join(sp, "trash", strings.Repeat("1", 32))
	if err := os.MkdirAll(tdir, 0o700); err != nil {
		t.Fatalf("mkdir trash: %v", err)
	}
	mustWriteFile(t, filepath.Join(tdir, "tmp_leftover"), []byte("old tmp"), 0o600)

	plan := p.OKOpts(faultutil.RunOpts{State: &oldState}, "cleanup-plan")
	objsOn := func(sid string) []map[string]any {
		var out []map[string]any
		for _, raw := range testutil.Slice(plan, "items") {
			item, _ := raw.(map[string]any)
			k := testutil.Str(item, "kind")
			if testutil.Str(item, "store") == sid && (k == "object" || k == "purge") {
				out = append(out, item)
			}
		}
		return out
	}
	if len(objsOn(ss)) != 0 {
		t.Fatalf("objects or trash released on a store with unprovable history: %v", objsOn(ss))
	}
	knownV1Hash := testutil.SHA256Hex([]byte("known v1"))
	foundKnown := false
	for _, item := range objsOn(ks) {
		if filepath.Base(testutil.Str(item, "path")) == knownV1Hash {
			foundKnown = true
			break
		}
	}
	if !foundKnown {
		t.Fatalf("a store without unknown data is still cleaned: want %s in %v", knownV1Hash, objsOn(ks))
	}
	hasUnknownNote := false
	for _, raw := range testutil.Slice(plan, "notes") {
		if n, ok := raw.(map[string]any); ok && testutil.Str(n, "store") == ss && strings.Contains(testutil.Str(n, "note"), "unknown") {
			hasUnknownNote = true
			break
		}
	}
	if !hasUnknownNote {
		t.Fatalf("expected unknown note for %s in %v", ss, plan["notes"])
	}
	p.OKOpts(faultutil.RunOpts{State: &oldState}, "cleanup-apply", testutil.Str(plan, "plan_id"))
	if !fileExists(p.Obj(sp, testutil.SHA256Hex([]byte("final payload")))) {
		t.Fatalf("the final payload was trashed")
	}
	if !fileExists(filepath.Join(tdir, "tmp_leftover")) {
		t.Fatalf("tmp_leftover was purged")
	}
	if fileExists(p.Obj(p.PathOf(ks), knownV1Hash)) {
		t.Fatalf("known v1 should have been cleaned on %s", ks)
	}
}

func TestUnprovenStoreCleanup_UnexpectedTrashEntryIsNeverPurged(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", nil)
	p.PutOK(d, "small.txt", []byte("v2"))
	plan := p.OK("cleanup-plan")
	p.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	tp := "trash/" + testutil.Str(plan, "plan_id")
	plan2 := p.OK("cleanup-plan")
	var purge []map[string]any
	for _, raw := range testutil.Slice(plan2, "items") {
		item, _ := raw.(map[string]any)
		if testutil.Str(item, "kind") == "purge" && testutil.Str(item, "path") == tp {
			purge = append(purge, item)
		}
	}
	if len(purge) == 0 {
		t.Fatalf("expected purge item for %s in %v", tp, plan2)
	}
	purgeStore := testutil.Str(purge[0], "store")
	// something that cleanup did not put there appears between plan and apply
	victim := filepath.Join(p.PathOf(purgeStore), tp, "user-notes.txt")
	if err := os.Chmod(filepath.Dir(victim), 0o700); err != nil {
		t.Fatalf("chmod trash dir: %v", err)
	}
	mustWriteFile(t, victim, []byte("not cleanup's"), 0o600)
	app := p.OK("cleanup-apply", testutil.Str(plan2, "plan_id"))
	if testutil.Int(app, "skipped") < 1 {
		t.Fatalf("expected skipped >= 1: %v", app)
	}
	if !fileExists(victim) {
		t.Fatalf("an unrecognized trash entry was purged")
	}
	if err := os.Remove(victim); err != nil {
		t.Fatalf("remove victim: %v", err)
	}
	if err := os.Mkdir(victim, 0o700); err != nil { // a nested directory is not ours either
		t.Fatalf("mkdir victim: %v", err)
	}
	plan3 := p.OK("cleanup-plan")
	for _, raw := range testutil.Slice(plan3, "items") {
		item, _ := raw.(map[string]any)
		if testutil.Str(item, "store") == purgeStore && testutil.Str(item, "path") == tp {
			t.Fatalf("trash with nested dir should not be planned: %v", item)
		}
	}
	p.OK("cleanup-apply", testutil.Str(plan3, "plan_id"))
	if !dirExists(victim) {
		t.Fatalf("nested directory in trash was removed")
	}
	p.Verify(d, "", false, false)
}

// ======================================================================================
// A fenced retiree may hold the last good copy of a live object
// ======================================================================================

func (p *proofRig) rebalancedR1() (string, string, string) {
	p.T.Helper()
	d := p.SetupDir(1, "solo1", nil)
	old := p.Members(d)[0]
	var spare string
	for _, s := range p.IDs {
		if s != old {
			spare = s
			break
		}
	}
	rb := p.OK("rebalance", d, old, spare)
	if !testutil.Bool(rb, "old_store_fenced") {
		p.T.Fatalf("expected old_store_fenced=true: %v", rb)
	}
	members := p.Members(d)
	if len(members) != 1 || members[0] != spare {
		p.T.Fatalf("expected members=[%s], got %v", spare, members)
	}
	return d, old, spare
}

func TestRetireeLastCopy_DamagedReplacementBetweenPlanAndApplyKeepsRetiredCopy(t *testing.T) {
	p := newProofRig(t)
	d, old, spare := p.rebalancedR1()
	h := testutil.SHA256Hex(p.Exp[d]["big.bin"])
	op, spp := p.PathOf(old), p.PathOf(spare)
	objRel := fmt.Sprintf("objects/%s/%s", h[:2], h)

	plan := p.OK("cleanup-plan")
	planned := make(map[string]bool)
	for _, raw := range testutil.Slice(plan, "items") {
		item, _ := raw.(map[string]any)
		if testutil.Str(item, "store") == old && testutil.Str(item, "kind") == "object" {
			planned[testutil.Str(item, "path")] = true
		}
	}
	if !planned[objRel] {
		t.Fatalf("healthy replacement: retiree copy is garbage: want %s in %v", objRel, planned)
	}
	p.Flip(p.Obj(spp, h), nil) // the replacement's only copy rots before apply
	app := p.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	if testutil.Int(app, "skipped") < 1 {
		t.Fatalf("expected skipped >= 1: %v", app)
	}
	if !fileExists(p.Obj(op, h)) {
		t.Fatalf("the last good copy was trashed")
	}
	if testutil.SHA256Hex(mustReadFile(t, p.Obj(op, h))) != h {
		t.Fatalf("retained copy hash mismatch")
	}
	// a fresh plan keeps it too, and says why
	plan = p.OK("cleanup-plan")
	for _, raw := range testutil.Slice(plan, "items") {
		item, _ := raw.(map[string]any)
		if testutil.Str(item, "store") == old && testutil.Str(item, "path") == objRel {
			t.Fatalf("last good copy planned on fresh plan: %v", item)
		}
	}
	hasNote := false
	for _, raw := range testutil.Slice(plan, "notes") {
		if n, ok := raw.(map[string]any); ok && testutil.Str(n, "object") == h && testutil.Str(n, "store") == old {
			hasNote = true
			break
		}
	}
	if !hasNote {
		t.Fatalf("expected note for (%s, %s) in %v", h, old, plan["notes"])
	}
	// the other retired copies (replacement healthy) were real garbage and were collected
	small := testutil.SHA256Hex(p.Exp[d]["small.txt"])
	if pathExists(p.Obj(op, small)) {
		t.Fatalf("expected healthy retired copy %s to be collected", small)
	}
	// once the replacement is repaired from the retained copy's bytes, it is garbage again
	good := mustReadFile(t, p.Obj(op, h))
	if err := os.Chmod(p.Obj(spp, h), 0o600); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	mustWriteFile(t, p.Obj(spp, h), good, 0o600)
	plan = p.OK("cleanup-plan")
	foundAgain := false
	for _, raw := range testutil.Slice(plan, "items") {
		item, _ := raw.(map[string]any)
		if testutil.Str(item, "store") == old && testutil.Str(item, "kind") == "object" && testutil.Str(item, "path") == objRel {
			foundAgain = true
			break
		}
	}
	if !foundAgain {
		t.Fatalf("expected repaired retiree copy to be planned again: %v", plan)
	}
	p.Verify(d, "", false, false)
}

func TestRetireeLastCopy_RetiredCopyInTrashNotPurgedWhenReplacementDamaged(t *testing.T) {
	p := newProofRig(t)
	d, old, spare := p.rebalancedR1()
	h := testutil.SHA256Hex(p.Exp[d]["big.bin"])
	op, spp := p.PathOf(old), p.PathOf(spare)
	plan := p.OK("cleanup-plan")
	planID := testutil.Str(plan, "plan_id")
	p.OK("cleanup-apply", planID) // healthy: retiree copies go to trash
	trashed := filepath.Join(op, "trash", planID, fmt.Sprintf("objects_%s_%s", h[:2], h))
	if !fileExists(trashed) {
		t.Fatalf("expected trashed file %s", trashed)
	}
	if pathExists(p.Obj(op, h)) {
		t.Fatalf("expected original object on %s to be moved to trash", old)
	}
	// (a) damaged before the purge is planned
	good := mustReadFile(t, p.Obj(spp, h))
	p.Flip(p.Obj(spp, h), nil)
	plan2 := p.OK("cleanup-plan")
	tp := "trash/" + planID
	for _, raw := range testutil.Slice(plan2, "items") {
		item, _ := raw.(map[string]any)
		if testutil.Str(item, "store") == old && testutil.Str(item, "path") == tp {
			t.Fatalf("trash containing last good copy was planned: %v", plan2)
		}
	}
	hasNote := false
	for _, raw := range testutil.Slice(plan2, "notes") {
		if n, ok := raw.(map[string]any); ok && testutil.Str(n, "object") == h && testutil.Str(n, "path") == tp {
			hasNote = true
			break
		}
	}
	if !hasNote {
		t.Fatalf("expected note for (%s, %s) in %v", h, tp, plan2["notes"])
	}
	p.OK("cleanup-apply", testutil.Str(plan2, "plan_id"))
	if !fileExists(trashed) {
		t.Fatalf("the last good copy was purged")
	}
	// (b) healthy when planned, damaged between plan and apply
	if err := os.Chmod(p.Obj(spp, h), 0o600); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	mustWriteFile(t, p.Obj(spp, h), good, 0o600)
	plan3 := p.OK("cleanup-plan")
	foundPurge := false
	for _, raw := range testutil.Slice(plan3, "items") {
		item, _ := raw.(map[string]any)
		if testutil.Str(item, "store") == old && testutil.Str(item, "kind") == "purge" && testutil.Str(item, "path") == tp {
			foundPurge = true
			break
		}
	}
	if !foundPurge {
		t.Fatalf("expected purge of %s in %v", tp, plan3)
	}
	p.Flip(p.Obj(spp, h), nil)
	app := p.OK("cleanup-apply", testutil.Str(plan3, "plan_id"))
	if testutil.Int(app, "skipped") < 1 {
		t.Fatalf("expected skipped >= 1: %v", app)
	}
	if !fileExists(trashed) {
		t.Fatalf("the last good copy was purged")
	}
	if testutil.SHA256Hex(mustReadFile(t, trashed)) != h {
		t.Fatalf("trashed copy hash mismatch")
	}
	// healthy again: the trash is real garbage and is purged
	if err := os.Chmod(p.Obj(spp, h), 0o600); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	mustWriteFile(t, p.Obj(spp, h), good, 0o600)
	plan4 := p.OK("cleanup-plan")
	app = p.OK("cleanup-apply", testutil.Str(plan4, "plan_id"))
	if testutil.Int(app, "purged") < 1 {
		t.Fatalf("expected purged >= 1: %v", app)
	}
	if pathExists(trashed) {
		t.Fatalf("trashed file still exists after purge")
	}
	p.Verify(d, "", false, false)
	p.VerifyOnStores(d)
}

// ======================================================================================
// Uncertain or divergent currency evidence
// ======================================================================================

func TestCurrencyEvidence_UnlistableHistoryIsNeverAProof(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", nil)
	m := p.Members(d)
	for _, sid := range m {
		if err := os.Chmod(filepath.Join(p.PathOf(sid), "dirs", d, "commits"), 0o300); err != nil {
			t.Fatalf("chmod 0300: %v", err)
		}
	}
	restore := func() {
		for _, sid := range m {
			_ = os.Chmod(filepath.Join(p.PathOf(sid), "dirs", d, "commits"), 0o700)
		}
	}
	defer restore()

	doc, data := p.Get(d, "small.txt", faultutil.RunOpts{})
	if !testutil.Bool(doc, "ok") {
		t.Fatalf("expected ok get: %v", doc)
	}
	if !bytes.Equal(data, p.Exp[d]["small.txt"]) {
		t.Fatalf("data mismatch")
	}
	if !testutil.Bool(doc, "latest_unknown") {
		t.Fatalf("currency asserted without evidence: %v", doc)
	}
	doc, _ = p.Get(d, "nope", faultutil.RunOpts{})
	if testutil.Str(doc, "error") != "replica_unavailable" {
		t.Fatalf("expected replica_unavailable, got %v", doc)
	}
	p.Run(faultutil.RunOpts{ExpectErr: []string{"replica_unavailable"}}, "delete", d, "nope")
	before := p.StoresTree()
	p.Put(d, "x", []byte("x"), "", faultutil.RunOpts{ExpectErr: []string{"replica_stale", "replica_unavailable", "conflict"}})
	if !faultutil.EqualStoresTree(p.StoresTree(), before) {
		t.Fatalf("refused put modified stores")
	}

	restore()
	p.Verify(d, "", false, false)
}

func TestCurrencyEvidence_UnreadableProbeIsNotAbsence(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", nil)
	m := p.Members(d)
	memberPaths := make(map[string]bool)
	for _, sid := range m {
		memberPaths[p.PathOf(sid)] = true
	}
	var other string
	for _, sp := range p.Paths {
		if !memberPaths[sp] {
			other = sp
			break
		}
	}
	bogus := strings.Repeat("ab", 16)
	p.Run(faultutil.RunOpts{ExpectErr: []string{"not_found"}}, "list", bogus) // every store answers: really absent

	if err := os.Chmod(filepath.Join(other, "catalog"), 0); err != nil {
		t.Fatalf("chmod catalog: %v", err)
	}
	if err := os.Chmod(filepath.Join(other, "dirs"), 0); err != nil {
		t.Fatalf("chmod dirs: %v", err)
	}
	restore := func() {
		_ = os.Chmod(filepath.Join(other, "catalog"), 0o700)
		_ = os.Chmod(filepath.Join(other, "dirs"), 0o700)
	}
	defer restore()

	// an unreadable hint/dir listing cannot prove a directory absent
	p.Run(faultutil.RunOpts{ExpectErr: []string{"replica_unavailable"}}, "list", bogus)
	// an unreadable non-member copy might hold newer history: reads flagged, absence refused
	doc, _ := p.Get(d, "small.txt", faultutil.RunOpts{})
	if !testutil.Bool(doc, "ok") || !testutil.Bool(doc, "latest_unknown") {
		t.Fatalf("expected ok && latest_unknown: %v", doc)
	}
	docNope, _ := p.Get(d, "nope", faultutil.RunOpts{})
	if testutil.Str(docNope, "error") != "replica_unavailable" {
		t.Fatalf("expected replica_unavailable, got %v", docNope)
	}

	restore()
	p.Hide(other)
	p.Run(faultutil.RunOpts{ExpectErr: []string{"replica_unavailable"}}, "list", bogus) // an offline store cannot answer
	p.Unhide(other)
	p.Verify(d, "", false, false)
}

func TestCurrencyEvidence_FileInPlaceOfLayoutDirIsNotAbsence(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", nil)
	m := p.Members(d)
	memberPaths := make(map[string]bool)
	for _, sid := range m {
		memberPaths[p.PathOf(sid)] = true
	}
	var other string
	for _, sp := range p.Paths {
		if !memberPaths[sp] {
			other = sp
			break
		}
	}
	bogus := strings.Repeat("cd", 16)
	p.Run(faultutil.RunOpts{ExpectErr: []string{"not_found"}}, "list", bogus)

	for _, sub := range []string{"dirs", "catalog"} {
		if err := os.Rename(filepath.Join(other, sub), filepath.Join(other, sub+".moved")); err != nil {
			t.Fatalf("rename %s: %v", sub, err)
		}
		mustWriteFile(t, filepath.Join(other, sub), []byte("not a directory"), 0o600)
	}
	restored := false
	restore := func() {
		if restored {
			return
		}
		restored = true
		for _, sub := range []string{"dirs", "catalog"} {
			_ = os.Remove(filepath.Join(other, sub))
			_ = os.Rename(filepath.Join(other, sub+".moved"), filepath.Join(other, sub))
		}
	}
	defer restore()

	p.Run(faultutil.RunOpts{ExpectErr: []string{"replica_unavailable"}}, "list", bogus)
	docBogus, _ := p.Get(bogus, "x", faultutil.RunOpts{})
	if testutil.Str(docBogus, "error") != "replica_unavailable" {
		t.Fatalf("expected replica_unavailable, got %v", docBogus)
	}
	doc, data := p.Get(d, "small.txt", faultutil.RunOpts{})
	if !testutil.Bool(doc, "ok") || !testutil.Bool(doc, "latest_unknown") {
		t.Fatalf("expected ok && latest_unknown, got %v", doc)
	}
	if !bytes.Equal(data, p.Exp[d]["small.txt"]) {
		t.Fatalf("data mismatch")
	}
	docNope, _ := p.Get(d, "nope", faultutil.RunOpts{})
	if testutil.Str(docNope, "error") != "replica_unavailable" {
		t.Fatalf("expected replica_unavailable, got %v", docNope)
	}

	restore()
	p.Run(faultutil.RunOpts{ExpectErr: []string{"not_found"}}, "list", bogus)
	p.Verify(d, "", false, false)
}

func TestCurrencyEvidence_DivergentHeadOnEveryReachableMemberRefuses(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", nil)
	m := p.Members(d)
	head := testutil.Int(p.DirStat(d), "generation")
	p.Hide(p.PathOf(m[0]))
	rec := filepath.Join(p.PathOf(m[1]), "dirs", d, "commits", fmt.Sprintf("%020d.json", head))
	raw := mustReadFile(t, rec)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal commit: %v", err)
	}
	origTime := testutil.Int64(doc, "time")
	newTime := origTime + 1
	if err := os.Chmod(rec, 0o600); err != nil {
		t.Fatalf("chmod commit: %v", err)
	}
	modified := bytes.Replace(
		raw,
		[]byte(fmt.Sprintf(`"time":%d`, origTime)),
		[]byte(fmt.Sprintf(`"time":%d`, newTime)),
		-1,
	)
	mustWriteFile(t, rec, modified, 0o600)
	if bytes.Equal(mustReadFile(t, rec), raw) {
		t.Fatalf("commit record was not modified")
	}
	g, _ := p.Get(d, "small.txt", faultutil.RunOpts{})
	if testutil.Str(g, "error") != "conflict" {
		t.Fatalf("observed divergence downgraded: %v", g)
	}
	p.Run(faultutil.RunOpts{ExpectErr: []string{"conflict"}}, "list", d)
	mustWriteFile(t, rec, raw, 0o600)
	p.Unhide(p.PathOf(m[0]))
	p.Verify(d, "", false, false)
}

// ======================================================================================
// No false negatives: legitimate operation, degraded reads and real garbage collection
// ======================================================================================

func TestNoFalseRefusal_LongHistoryEverythingProvenAndGarbageCollected(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", nil)
	d3 := p.SetupDir(3, "triple", map[string][]byte{"t.bin": testutil.Blob("t", 70000)})
	superseded := make(map[string]bool)
	for i := 0; i < 12; i++ {
		superseded[testutil.SHA256Hex(p.Exp[d]["small.txt"])] = true
		p.PutOK(d, "small.txt", []byte(fmt.Sprintf("small v%d", i)))
		p.PutOK(d, fmt.Sprintf("f%d", i), testutil.Blob(fmt.Sprintf("f%d", i), 1000+i), fmt.Sprintf("key-%d", i))
		if i%3 == 2 {
			p.DeleteOK(d, fmt.Sprintf("f%d", i-1))
		}
	}
	rep := p.OK("put", d, "f0", p.Inp(testutil.Blob("f0", 1000)), "key-0")
	if !testutil.Bool(rep, "replayed") {
		t.Fatalf("expected replayed=true, got %v", rep)
	}
	// bitrot repaired, a rebalance with the old store present, more writes
	m := p.Members(d)
	p.Flip(p.Obj(p.PathOf(m[0]), testutil.SHA256Hex(p.Exp[d]["big.bin"])), nil)
	p.OK("repair", d)
	var spare string
	for _, s := range p.IDs {
		if !containsString(m, s) {
			spare = s
			break
		}
	}
	p.OK("rebalance", d, m[1], spare)
	p.PutOK(d, "after-rebalance", []byte("after"))
	for _, dd := range []string{d, d3} {
		p.OK("preflight", dd)
		lst := p.Verify(dd, "", false, false)
		if !testutil.Bool(lst, "index_verified") || !testutil.Bool(lst, "head_proven") {
			t.Fatalf("expected index_verified && head_proven: %v", lst)
		}
	}
	chk := p.CheckHealthy("", true)
	if testutil.Str(chk, "database_integrity") != "ok" {
		t.Fatalf("expected database_integrity=ok: %v", chk)
	}
	for _, raw := range testutil.Slice(chk, "dirs") {
		x, _ := raw.(map[string]any)
		if !testutil.Bool(x, "index_consistent") {
			t.Fatalf("expected index_consistent=true: %v", x)
		}
		if len(testutil.Slice(x, "index_problems")) != 0 {
			t.Fatalf("expected empty index_problems: %v", x)
		}
	}

	live := make(map[string]bool)
	for _, files := range p.Exp {
		for _, v := range files {
			live[testutil.SHA256Hex(v)] = true
		}
	}
	need := make(map[string]map[string]bool)
	for _, sid := range p.IDs {
		need[sid] = make(map[string]bool)
	}
	for dd, files := range p.Exp {
		ms := p.Members(dd)
		for _, sid := range ms {
			for _, v := range files {
				need[sid][testutil.SHA256Hex(v)] = true
			}
		}
	}

	plan := p.OK("cleanup-plan")
	planned := make(map[string]bool)
	retiree := make(map[string]bool)
	for _, raw := range testutil.Slice(plan, "items") {
		item, _ := raw.(map[string]any)
		if testutil.Str(item, "kind") == "object" {
			base := filepath.Base(testutil.Str(item, "path"))
			store := testutil.Str(item, "store")
			if need[store][base] {
				t.Fatalf("live object planned: %v", item)
			}
			planned[base] = true
			if store == m[1] {
				retiree[base] = true
			}
		}
	}
	hasSupersededGarbage := false
	for h := range superseded {
		if !live[h] && planned[h] {
			hasSupersededGarbage = true
			break
		}
	}
	if !hasSupersededGarbage {
		t.Fatalf("superseded objects are real garbage")
	}
	hasRetireeLive := false
	for h := range retiree {
		if live[h] {
			hasRetireeLive = true
			break
		}
	}
	if !hasRetireeLive {
		t.Fatalf("a fenced retiree's copies are released")
	}
	p.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	plan2 := p.OK("cleanup-plan")
	hasPurge := false
	for _, raw := range testutil.Slice(plan2, "items") {
		if item, ok := raw.(map[string]any); ok && testutil.Str(item, "kind") == "purge" {
			hasPurge = true
			break
		}
	}
	if !hasPurge {
		t.Fatalf("expected purge item in %v", plan2)
	}
	app := p.OK("cleanup-apply", testutil.Str(plan2, "plan_id"))
	if testutil.Int(app, "purged") < 1 {
		t.Fatalf("expected purged >= 1: %v", app)
	}
	for dd := range p.Exp {
		p.Verify(dd, "", false, false)
		p.VerifyOnStores(dd)
	}
	p.FreshRecovery(nil, "ok", false)
}

func TestNoFalseRefusal_DegradedAndInDoubtReadsStayAvailable(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", nil)
	m := p.Members(d)
	p.Hide(p.PathOf(m[0]))
	doc, data := p.Get(d, "big.bin", faultutil.RunOpts{})
	if !testutil.Bool(doc, "ok") {
		t.Fatalf("expected ok get: %v", doc)
	}
	if !bytes.Equal(data, p.Exp[d]["big.bin"]) {
		t.Fatalf("data mismatch")
	}
	if !testutil.Bool(doc, "degraded") {
		t.Fatalf("expected degraded=true: %v", doc)
	}
	if testutil.Bool(doc, "latest_unknown") {
		t.Fatalf("expected latest_unknown=false: %v", doc)
	}
	p.Verify(d, "", true, false)
	p.Unhide(p.PathOf(m[0]))

	// the record lands on the first member, then the process dies
	rc, out, stderr := p.RunRaw(
		faultutil.RunOpts{ExtraEnv: map[string]string{"OKDISK_CRASH": "after_commit_store"}},
		"put", d, "q.txt", p.Inp([]byte("in doubt")),
	)
	if rc != testutil.CrashExit {
		t.Fatalf("expected crash exit %d, got %d (out=%q err=%q)", testutil.CrashExit, rc, out, stderr)
	}
	if testutil.Str(p.DirStat(d), "state") != "in_doubt" {
		t.Fatalf("expected state=in_doubt, got %v", p.DirStat(d))
	}
	p.Verify(d, "", false, false) // in doubt: the catalog's own decision on the stores is not "newer history"
	p.OK("repair", d)
	p.Exp[d]["q.txt"] = []byte("in doubt")
	p.Verify(d, "", false, false)
	p.CheckHealthy("", true)
}

func TestNoFalseRefusal_LiveObjectInTrashIsNotPurgedUntilRestored(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", nil)
	p.PutOK(d, "small.txt", []byte("v2"))
	plan := p.OK("cleanup-plan")
	p.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	// simulate a live object that ended up in trash (e.g. trashed by an older, buggy version)
	m := p.Members(d)
	sp := p.PathOf(m[0])
	h := testutil.SHA256Hex(p.Exp[d]["big.bin"])
	zeroID := strings.Repeat("0", 32)
	tdir := filepath.Join(sp, "trash", zeroID)
	if err := os.MkdirAll(tdir, 0o700); err != nil {
		t.Fatalf("mkdir trash: %v", err)
	}
	trashed := filepath.Join(tdir, fmt.Sprintf("objects_%s_%s", h[:2], h))
	if err := os.Rename(p.Obj(sp, h), trashed); err != nil {
		t.Fatalf("rename object to trash: %v", err)
	}
	plan = p.OK("cleanup-plan")
	tp := "trash/" + zeroID
	for _, raw := range testutil.Slice(plan, "items") {
		item, _ := raw.(map[string]any)
		if testutil.Str(item, "store") == m[0] && testutil.Str(item, "path") == tp {
			t.Fatalf("trash containing live object was planned: %v", item)
		}
	}
	hasNote := false
	for _, raw := range testutil.Slice(plan, "notes") {
		if n, ok := raw.(map[string]any); ok && testutil.Str(n, "object") == h {
			hasNote = true
			break
		}
	}
	if !hasNote {
		t.Fatalf("expected note for object %s in %v", h, plan["notes"])
	}
	p.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	if !pathExists(trashed) {
		t.Fatalf("live object in trash was purged")
	}
	p.Verify(d, "", true, false)
	p.OK("repair", d) // restores objects/ from the other member
	plan = p.OK("cleanup-plan")
	foundTrash := false
	for _, raw := range testutil.Slice(plan, "items") {
		item, _ := raw.(map[string]any)
		if testutil.Str(item, "store") == m[0] && testutil.Str(item, "path") == tp {
			foundTrash = true
			break
		}
	}
	if !foundTrash {
		t.Fatalf("expected %s to be planned after repair: %v", tp, plan)
	}
	p.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	p.Verify(d, "", false, false)
	p.VerifyOnStores(d)
}

func TestNoFalseRefusal_RevivedObjectTrashIsPurged(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", nil)
	old := append([]byte(nil), p.Exp[d]["small.txt"]...)
	p.PutOK(d, "small.txt", []byte("v2"))
	plan := p.OK("cleanup-plan")
	p.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	p.PutOK(d, "revived.txt", old) // same bytes are live again; objects/ has a fresh copy
	plan = p.OK("cleanup-plan")
	hasPurge := false
	for _, raw := range testutil.Slice(plan, "items") {
		if item, ok := raw.(map[string]any); ok && testutil.Str(item, "kind") == "purge" {
			hasPurge = true
			break
		}
	}
	if !hasPurge {
		t.Fatalf("expected purge item in %v", plan)
	}
	app := p.OK("cleanup-apply", testutil.Str(plan, "plan_id"))
	if testutil.Int(app, "purged") < 1 {
		t.Fatalf("expected purged >= 1: %v", app)
	}
	p.Verify(d, "", false, false)
	p.VerifyOnStores(d)
}

func TestNoFalseRefusal_ReadsStayFastOnALongerHistory(t *testing.T) {
	p := newProofRig(t)
	d := p.SetupDir(2, "docs", map[string][]byte{})
	n := 150
	if envN := os.Getenv("OKDISK_PROOF_PERF_N"); envN != "" {
		if parsed, err := strconv.Atoi(envN); err == nil {
			n = parsed
		}
	}
	for i := 0; i < n; i++ {
		p.PutOK(d, fmt.Sprintf("p/%04d", i%60), []byte(fmt.Sprintf("%d", i)))
	}
	if err := os.Remove(p.cachePath(d, "")); err != nil {
		t.Fatalf("remove cache: %v", err)
	}
	t0 := time.Now()
	p.OK("list", d) // cold: one replay of the whole history
	cold := time.Since(t0).Seconds()

	t0 = time.Now()
	for i := 0; i < 5; i++ {
		p.OK("list", d)
	}
	warm := time.Since(t0).Seconds() / 5.0

	t0 = time.Now()
	p.PutOK(d, "p/0000", []byte("one more")) // derives the next proof, no replay
	putDur := time.Since(t0).Seconds()

	t0 = time.Now()
	p.OK("list", d)
	after := time.Since(t0).Seconds()

	p.Evidence(map[string]any{
		"generations":    n + 1,
		"cold_list":      cold,
		"warm_list":      warm,
		"put":            putDur,
		"list_after_put": after,
	})
	if warm >= 2.0 {
		t.Fatalf("warm list too slow: %.3fs", warm)
	}
	if after >= 2.0 {
		t.Fatalf("list after put too slow: %.3fs", after)
	}
	p.Verify(d, "", false, false)
}
