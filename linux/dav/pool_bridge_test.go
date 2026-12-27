package dav

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"okdisk/pool"
)

// poolEnv is a real core state with one pool built by hand through okdiskctl: one R=1 member
// directory per store, named like the daemon names them and pinned with `mkdir NAME 1 STORE`.
type poolEnv struct {
	t        *testing.T
	root     string
	state    string
	cli      string
	stores   []string // store paths
	storeIDs []string
	poolID   string
	name     string
	members  []pool.Member
	reg      *pool.Registry
}

func cliJSON(t testing.TB, cli, state string, args ...string) map[string]any {
	t.Helper()
	cmd := exec.Command(cli, append([]string{"--state", state}, args...)...)
	out, err := cmd.Output()
	var doc map[string]any
	if jerr := json.Unmarshal(out, &doc); jerr != nil {
		t.Fatalf("okdiskctl %v: %v (%v)\n%s", args, jerr, err, out)
	}
	if err != nil {
		t.Fatalf("okdiskctl %v failed: %v\n%s", args, err, out)
	}
	return doc
}

func newPoolEnv(t *testing.T, name string, nStores int) *poolEnv {
	t.Helper()
	root := t.TempDir()
	e := &poolEnv{t: t, root: root, state: filepath.Join(root, "state"), cli: testCLI(t), name: name}
	if _, err := os.Stat(e.cli); err != nil {
		t.Skipf("okdiskctl not built at %s", e.cli)
	}
	for i := 0; i < nStores; i++ {
		s := filepath.Join(root, fmt.Sprintf("store-%d", i))
		if err := os.Mkdir(s, 0o700); err != nil {
			t.Fatal(err)
		}
		e.stores = append(e.stores, s)
		e.storeIDs = append(e.storeIDs, e.ctl("register", s)["id"].(string))
	}
	id, err := pool.NewID()
	if err != nil {
		t.Fatal(err)
	}
	e.poolID = id
	p, err := pool.NewPool(id, name, 1765324800, pool.DefaultSettings())
	if err != nil {
		t.Fatal(err)
	}
	for _, storeID := range e.storeIDs {
		e.addMember(p, storeID)
	}
	e.reg = pool.NewRegistry()
	if err := e.reg.Add(p); err != nil {
		t.Fatal(err)
	}
	e.members = p.Members
	return e
}

func (e *poolEnv) addMember(p *pool.Pool, storeID string) pool.Member {
	e.t.Helper()
	seq, err := p.TakeSeq()
	if err != nil {
		e.t.Fatal(err)
	}
	dirName, err := p.MemberDirName(seq)
	if err != nil {
		e.t.Fatal(err)
	}
	dirID := e.ctl("mkdir", dirName, "1", storeID)["id"].(string)
	if err := p.AddMember(seq, dirID); err != nil {
		e.t.Fatal(err)
	}
	return p.Members[len(p.Members)-1]
}

func (e *poolEnv) ctl(args ...string) map[string]any {
	e.t.Helper()
	return cliJSON(e.t, e.cli, e.state, args...)
}

// put stores content at path on the member with this seq.
func (e *poolEnv) put(seq int, path, content string) {
	e.t.Helper()
	src := filepath.Join(e.root, "src.tmp")
	if err := os.WriteFile(src, []byte(content), 0o600); err != nil {
		e.t.Fatal(err)
	}
	e.ctl("put", e.member(seq).DirID, path, src)
}

func (e *poolEnv) member(seq int) pool.Member {
	for _, m := range e.members {
		if m.Seq == seq {
			return m
		}
	}
	e.t.Fatalf("no member %d", seq)
	return pool.Member{}
}

func (e *poolEnv) memberIDs() []string {
	ids := make([]string, len(e.members))
	for i, m := range e.members {
		ids[i] = m.DirID
	}
	return ids
}

// offline takes the store of one member away; online brings it back.
func (e *poolEnv) offline(i int) {
	e.t.Helper()
	if err := os.Rename(e.stores[i], e.stores[i]+".away"); err != nil {
		e.t.Fatal(err)
	}
}

func (e *poolEnv) online(i int) {
	e.t.Helper()
	if err := os.Rename(e.stores[i]+".away", e.stores[i]); err != nil {
		e.t.Fatal(err)
	}
}

// fixedPools is a PoolSource over a registry that never changes, with a journal of its own and
// member operations that run okdiskctl, the way the daemon's do.
type fixedPools struct {
	mu      sync.Mutex
	reg     *pool.Registry
	locks   *pool.Locks
	journal *pool.Journal
	ops     pool.MemberOps
	// hook is the engine's crash hook; tests set it to stop an operation half way.
	hook func(point pool.HookPoint, op *pool.Op, step int) error
}

// source returns a pool source for the environment's pool over the given bridge.
func (e *poolEnv) source(core *Core) *fixedPools {
	e.t.Helper()
	j := pool.NewJournal(pool.JournalPath(e.root), nil)
	if err := j.Load(); err != nil {
		e.t.Fatal(err)
	}
	return &fixedPools{reg: e.reg, locks: new(pool.Locks), journal: j, ops: &cliOps{e: e, core: core}}
}

func (f *fixedPools) Snapshot() (*pool.Registry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reg.Clone(), nil
}
func (f *fixedPools) Lock(poolID string) func() { return f.locks.Lock(poolID) }

// Update changes the registry in memory, validated like the daemon's store validates its file.
func (f *fixedPools) Update(fn func(r *pool.Registry) error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	next := f.reg.Clone()
	if err := fn(next); err != nil {
		return err
	}
	if err := next.Validate(); err != nil {
		return err
	}
	f.reg = next
	return nil
}
func (f *fixedPools) Engine() *pool.Engine {
	return &pool.Engine{Pools: f, Journal: f.journal, Ops: f.ops, RetryAfter: -1,
		Hook: func(point pool.HookPoint, op *pool.Op, step int) error {
			if f.hook != nil {
				return f.hook(point, op, step)
			}
			return nil
		}}
}

// cliOps implements pool.MemberOps for the tests: probes and listings through the in-process
// bridge, every commit through okdiskctl.
type cliOps struct {
	pool.MemberOps // nil: whole-pool operations are not used here
	e              *poolEnv
	core           *Core
}

func (o *cliOps) run(args ...string) (map[string]any, error) {
	cmd := exec.Command(o.e.cli, append([]string{"--state", o.e.state}, args...)...)
	out, runErr := cmd.Output()
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		return nil, fmt.Errorf("okdiskctl %v: %v (%v)", args, err, runErr)
	}
	if runErr == nil {
		return doc, nil
	}
	code, _ := doc["error"].(string)
	msg, _ := doc["message"].(string)
	switch code {
	case "not_found":
		return nil, fmt.Errorf("%w: %s", pool.ErrNotFound, msg)
	case "replica_unavailable", "replica_stale", "read_only", "in_doubt", "frozen":
		return nil, fmt.Errorf("%w: %s: %s", pool.ErrUnavailable, code, msg)
	}
	return nil, fmt.Errorf("%s: %s", code, msg)
}

func (o *cliOps) runID(args ...string) (string, error) {
	doc, err := o.run(args...)
	if err != nil {
		return "", err
	}
	id, _ := doc["trash_id"].(string)
	return id, nil
}

func (o *cliOps) Probe(ctx context.Context, req pool.ProbeRequest) (pool.Facts, error) {
	return o.core.PoolProbe(req.MemberIDs, req.Args)
}
func (o *cliOps) ListFacts(ctx context.Context, ids []string, folder string) (pool.ListFacts, error) {
	return o.core.PoolListFacts(ids, folder)
}
func (o *cliOps) DeleteFile(ctx context.Context, dirID, path string) (string, error) {
	return o.runID("delete", dirID, path)
}
func (o *cliOps) DeleteFolder(ctx context.Context, dirID, path string) (string, error) {
	return o.runID("folder-delete", dirID, path)
}
func (o *cliOps) RemoveEmptyFolder(ctx context.Context, dirID, path string) (string, error) {
	return o.runID("rmdir", dirID, path)
}
func (o *cliOps) RenameFolder(ctx context.Context, dirID, from, to string) error {
	_, err := o.run("folder-rename", dirID, from, to)
	return err
}
func (o *cliOps) MoveFile(ctx context.Context, dirID, from, to string) error {
	_, err := o.run("move", dirID, from, to)
	return err
}
func (o *cliOps) CreateFolder(ctx context.Context, dirID, path string) error {
	_, err := o.run("folder-create", dirID, path)
	return err
}
func (o *cliOps) RenameMember(ctx context.Context, dirID, name string) error {
	_, err := o.run("dir-rename", dirID, name)
	return err
}
func (o *cliOps) DeleteMember(ctx context.Context, dirID string) (string, error) {
	return o.runID("dir-delete", dirID)
}
func (o *cliOps) RestoreTrash(ctx context.Context, trashID string) error {
	_, err := o.run("trash-restore", trashID)
	return err
}
func (o *cliOps) PurgeTrash(ctx context.Context, trashID string) error {
	_, err := o.run("trash-purge", trashID)
	return err
}

// Catalog reads `status` the way the daemon does.
func (o *cliOps) Catalog(ctx context.Context) (pool.Catalog, error) {
	doc, err := o.run("status")
	if err != nil {
		return pool.Catalog{}, err
	}
	cat := pool.Catalog{Usable: doc["initialized"] == true && doc["kind"] == "authoritative"}
	list := func(key string) []map[string]any {
		var out []map[string]any
		arr, _ := doc[key].([]any)
		for _, v := range arr {
			if m, ok := v.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	num := func(v any) int64 { f, _ := v.(float64); return int64(f) }
	for _, d := range list("dirs") {
		cd := pool.CatalogDir{Generation: num(d["generation"]), StoresOnline: int(num(d["stores_online"]))}
		cd.ID, _ = d["id"].(string)
		cd.Name, _ = d["name"].(string)
		cd.State, _ = d["state"].(string)
		cat.Dirs = append(cat.Dirs, cd)
	}
	for _, d := range list("trashed_dirs") {
		cd := pool.CatalogDir{Bin: true, Generation: num(d["deleted_generation"]), DeletedAt: num(d["deleted_at"])}
		cd.ID, _ = d["id"].(string)
		cd.Name, _ = d["name"].(string)
		cd.TrashID, _ = d["trash_id"].(string)
		cat.Dirs = append(cat.Dirs, cd)
	}
	for _, d := range list("purged_dirs") {
		cd := pool.CatalogDir{Purged: true}
		cd.ID, _ = d["id"].(string)
		cd.Name, _ = d["name"].(string)
		cat.Dirs = append(cat.Dirs, cd)
	}
	return cat, nil
}

// seedShoot fills the two members with the layout the bridge tests share.
func seedShoot(e *poolEnv) (m1Paths []string) {
	m1Paths = []string{
		"shoot-a/IMG_1.CR3", "shoot-a/IMG_1.xmp", "shoot-a/IMG_1.CR3.xmp", "shoot-a/IMG_1",
		"shoot-a/IMG_10.CR3", "shoot-a/IMG_1.d/x.bin", "shoot-a/.hidden", "shoot-a/.hidden.bak", "root.txt",
	}
	for _, p := range m1Paths {
		e.put(1, p, "one:"+p)
	}
	e.ctl("folder-create", e.member(1).DirID, "empty", "-1:-1:1700000000000000000")
	// Explicit on member 2 (created before anything lives in it), implied on member 1.
	e.ctl("folder-create", e.member(2).DirID, "shoot-a")
	e.put(2, "shoot-b/IMG_9.CR3", "two:shoot-b/IMG_9.CR3")
	e.put(2, "shoot-a/IMG_2.CR3", "two:shoot-a/IMG_2.CR3")
	e.put(2, "top.bin", "two:top.bin")
	return m1Paths
}

func TestPoolProbeFactsAgainstRealCore(t *testing.T) {
	e := newPoolEnv(t, "raw", 2)
	m1Paths := seedShoot(e)
	core := NewCore(e.state)
	settings := pool.DefaultSettings()
	m1, m2 := e.member(1), e.member(2)

	probe := func(args pool.ProbeArgs) (pool.MemberFacts, pool.MemberFacts) {
		t.Helper()
		facts, err := core.PoolProbe(e.memberIDs(), args)
		if err != nil {
			t.Fatalf("probe %q: %v", args.RelPath, err)
		}
		a, ok1 := facts.For(m1.DirID)
		b, ok2 := facts.For(m2.DirID)
		if !ok1 || !ok2 {
			t.Fatalf("probe %q: a member is missing: %+v", args.RelPath, facts)
		}
		return a, b
	}

	// A new sidecar next to existing files: stem and group counts, checked against the pure
	// stem rule so the SQL range and pool.StemScan cannot drift apart.
	args := pool.FileProbeArgs(settings, "shoot-a/IMG_1.jpg")
	a, b := probe(args)
	wantStem := int64(0)
	for _, p := range m1Paths {
		if args.Stem.Matches(p) {
			wantStem++
		}
	}
	if wantStem != 4 {
		t.Fatalf("test layout: want 4 files with the stem, the rule says %d", wantStem)
	}
	if a.Proof() != pool.ProofProven || a.KindAtPath != pool.KindNone || a.FileAtAncestor ||
		a.StemFiles != wantStem || a.GroupFiles != 8 || a.ExplicitGroupFolder {
		t.Fatalf("member 1 facts: %+v", a)
	}
	if b.Proof() != pool.ProofProven || b.KindAtPath != pool.KindNone || b.StemFiles != 0 ||
		b.GroupFiles != 1 || !b.ExplicitGroupFolder {
		t.Fatalf("member 2 facts: %+v", b)
	}
	for i, f := range []pool.MemberFacts{a, b} {
		if f.StoreID != e.storeIDs[i] || !f.Online || !f.Writable || f.AvailableBytes <= 0 {
			t.Fatalf("member %d store facts: %+v", i+1, f)
		}
	}
	// The facts place the sidecar with its raw file.
	pl, err := pool.Place(pool.Settings{}, "shoot-a/IMG_1.jpg", 10, e.members, pool.Facts{Members: []pool.MemberFacts{a, b}})
	if err != nil || pl.Member.Seq != 1 || pl.Reason != pool.ReasonStem {
		t.Fatalf("placement from real facts: %+v %v", pl, err)
	}

	// An existing file: its index row, and the stem count without the file itself.
	a, b = probe(pool.FileProbeArgs(settings, "shoot-a/IMG_1.CR3"))
	want := "one:shoot-a/IMG_1.CR3"
	if a.KindAtPath != pool.KindFile || a.File == nil || a.File.Size != int64(len(want)) ||
		len(a.File.SHA256) != 64 || a.File.Generation < 1 || a.StemFiles != 3 {
		t.Fatalf("existing file facts: %+v file=%+v", a, a.File)
	}
	if b.KindAtPath != pool.KindNone || b.File != nil {
		t.Fatalf("member 2 must not hold the file: %+v", b)
	}

	// A name starting with '.' is its own stem: ".hidden.bak" does not share ".hidden".
	if a, _ = probe(pool.FileProbeArgs(settings, "shoot-a/.hidden")); a.KindAtPath != pool.KindFile || a.StemFiles != 0 {
		t.Fatalf(".hidden facts: %+v", a)
	}
	if a, _ = probe(pool.FileProbeArgs(settings, "shoot-a/.hidden.new")); a.StemFiles != 0 {
		t.Fatalf(".hidden.new must find no stem sibling: %+v", a)
	}

	// A file at an ancestor of the path.
	a, b = probe(pool.FileProbeArgs(settings, "root.txt/below.bin"))
	if !a.FileAtAncestor || b.FileAtAncestor || a.KindAtPath != pool.KindNone {
		t.Fatalf("ancestor facts: %+v / %+v", a, b)
	}
	if _, err := pool.Place(pool.Settings{}, "root.txt/below.bin", 1, e.members, pool.Facts{Members: []pool.MemberFacts{a, b}}); !errors.Is(err, pool.ErrConflict) {
		t.Fatalf("a file at an ancestor must be a conflict, got %v", err)
	}

	// Folders: implied on member 1, explicit (with its mtime) on member 2; explicit and empty.
	a, b = probe(pool.FolderProbeArgs(settings, "shoot-a"))
	if a.KindAtPath != pool.KindFolder || a.Folder == nil || a.Folder.Explicit {
		t.Fatalf("implied folder facts: %+v folder=%+v", a, a.Folder)
	}
	if b.KindAtPath != pool.KindFolder || b.Folder == nil || !b.Folder.Explicit || b.Folder.Generation < 1 {
		t.Fatalf("explicit folder facts: %+v folder=%+v", b, b.Folder)
	}
	if a, b = probe(pool.FolderProbeArgs(settings, "empty")); a.KindAtPath != pool.KindFolder || !a.Folder.Explicit ||
		!a.Folder.HasMtime || a.Folder.MtimeSec != 1700000000 || b.KindAtPath != pool.KindNone {
		t.Fatalf("empty explicit folder: %+v folder=%+v / %+v", a, a.Folder, b)
	}

	// The pool root is a folder everywhere, and its group is the whole member.
	a, b = probe(pool.FileProbeArgs(settings, "new-at-root.bin"))
	if a.GroupFiles != int64(len(m1Paths)) || b.GroupFiles != 3 || a.ExplicitGroupFolder {
		t.Fatalf("root group facts: %+v / %+v", a, b)
	}
	if a, _ = probe(pool.PathProbeArgs("")); a.KindAtPath != pool.KindFolder {
		t.Fatalf("root facts: %+v", a)
	}
	// A read probe asks for no placement facts.
	if a, _ = probe(pool.PathProbeArgs("shoot-a/IMG_1.CR3")); a.KindAtPath != pool.KindFile || a.StemFiles != 0 || a.GroupFiles != 0 {
		t.Fatalf("read probe: %+v", a)
	}

	// A directory id the catalog does not know, and a member in the bin: hard errors, and the
	// pool layer fails closed on them.
	stranger, _ := pool.NewID()
	facts, err := core.PoolProbe([]string{m1.DirID, stranger}, pool.PathProbeArgs("root.txt"))
	if err != nil {
		t.Fatal(err)
	}
	sf, _ := facts.For(stranger)
	if sf.Proof() != pool.ProofError || sf.Error != "not_found" || sf.ErrorMessage == "" {
		t.Fatalf("unknown member facts: %+v", sf)
	}
	withStranger := []pool.Member{m1, {Seq: 9, DirID: stranger, State: pool.MemberActive}}
	if _, err := pool.Locate("root.txt", withStranger, facts); !errors.Is(err, pool.ErrMemberFailed) {
		t.Fatalf("Locate must fail closed on a missing member, got %v", err)
	}
	if _, err := pool.Place(pool.Settings{}, "x.bin", 1, withStranger, facts); !errors.Is(err, pool.ErrMemberFailed) {
		t.Fatalf("Place must fail closed on a missing member, got %v", err)
	}

	// Bad arguments are refused before the catalog is touched.
	if _, err := core.PoolProbe([]string{"nothex"}, pool.PathProbeArgs("a")); httpStatusOf(err) != 400 {
		t.Fatalf("malformed member id: %v", err)
	}
	if _, err := core.PoolProbe(e.memberIDs(), pool.PathProbeArgs("a/../b")); httpStatusOf(err) != 400 {
		t.Fatalf("invalid path: %v", err)
	}

	// One store away: that member is unavailable, and its facts are still read from the index.
	e.offline(1)
	a, b = probe(pool.FileProbeArgs(settings, "shoot-b/IMG_9.CR3"))
	if a.Proof() != pool.ProofProven || !a.Online {
		t.Fatalf("member 1 must stay proven: %+v", a)
	}
	if b.Proof() != pool.ProofUnavailable || b.Online || b.Writable || b.CanServe() || b.Usable() {
		t.Fatalf("member 2 must be unavailable: %+v", b)
	}
	if b.KindAtPath != pool.KindFile || b.File == nil || b.File.Size != int64(len("two:shoot-b/IMG_9.CR3")) || b.StoreID != e.storeIDs[1] {
		t.Fatalf("unproven index row of the offline member: %+v file=%+v", b, b.File)
	}
	facts2 := pool.Facts{Members: []pool.MemberFacts{a, b}}
	// Its rows refuse a write to the path it holds...
	if _, err := pool.Place(pool.Settings{}, "shoot-b/IMG_9.CR3", 1, e.members, facts2); !errors.Is(err, pool.ErrUnavailable) {
		t.Fatalf("overwrite of a file on an offline member must be unavailable, got %v", err)
	}
	// ...and a read resolves to it, not available.
	loc, err := pool.Locate("shoot-b/IMG_9.CR3", e.members, facts2)
	if err != nil || loc.Kind != pool.KindFile || loc.Member.Seq != 2 || loc.Available || !errors.Is(loc.ReadError("shoot-b/IMG_9.CR3"), pool.ErrUnavailable) {
		t.Fatalf("Locate on the offline member: %+v %v", loc, err)
	}
	e.online(1)
	if _, b = probe(pool.PathProbeArgs("shoot-b/IMG_9.CR3")); b.Proof() != pool.ProofProven || !b.Online {
		t.Fatalf("member 2 must be proven again: %+v", b)
	}

	// A member in the bin is not a live directory.
	e.ctl("dir-delete", m2.DirID)
	if _, b = probe(pool.PathProbeArgs("top.bin")); b.Proof() != pool.ProofError || b.Error != "not_found" {
		t.Fatalf("binned member facts: %+v", b)
	}
}

func entryNames(l pool.Listing) string {
	var parts []string
	for _, e := range l.Entries {
		mark := ""
		if !e.Available {
			mark = "!"
		}
		parts = append(parts, fmt.Sprintf("%s:%s%s", e.Kind, e.Name, mark))
	}
	return strings.Join(parts, " ")
}

func TestPoolListMergeAcrossMembersAgainstRealCore(t *testing.T) {
	e := newPoolEnv(t, "raw", 2)
	seedShoot(e)
	core := NewCore(e.state)
	m1, m2 := e.member(1), e.member(2)

	root, err := core.PoolList(e.members, "")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := entryNames(root), "folder:empty folder:shoot-a folder:shoot-b file:root.txt file:top.bin"; got != want {
		t.Fatalf("root listing:\n got %s\nwant %s", got, want)
	}
	if root.Degraded || len(root.UnavailableMembers) != 0 || root.Self.Kind != pool.KindFolder {
		t.Fatalf("root listing state: %+v", root)
	}
	byName := map[string]pool.Entry{}
	for _, en := range root.Entries {
		byName[en.Name] = en
	}
	if sa := byName["shoot-a"]; len(sa.Members) != 2 || sa.Members[0] != m1.DirID || sa.Members[1] != m2.DirID ||
		sa.DirID != m1.DirID || sa.Folder == nil || !sa.Folder.Explicit || !sa.Available {
		t.Fatalf("merged folder: %+v folder=%+v", sa, sa.Folder)
	}
	if em := byName["empty"]; len(em.Members) != 1 || em.Folder == nil || !em.Folder.Explicit || em.Folder.MtimeSec != 1700000000 ||
		!strings.Contains(string(em.Attrs), `"seconds":1700000000`) {
		t.Fatalf("explicit folder: %+v folder=%+v", em, em.Folder)
	}
	if sb := byName["shoot-b"]; len(sb.Members) != 1 || sb.Members[0] != m2.DirID || sb.Folder != nil {
		t.Fatalf("implied folder on member 2: %+v", sb)
	}
	if tb := byName["top.bin"]; tb.DirID != m2.DirID || tb.File == nil || tb.File.Size != int64(len("two:top.bin")) || !tb.Available || len(tb.Members) != 0 {
		t.Fatalf("file entry: %+v", tb)
	}

	sub, err := core.PoolList(e.members, "shoot-a")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := entryNames(sub), "folder:IMG_1.d file:.hidden file:.hidden.bak file:IMG_1 file:IMG_1.CR3 file:IMG_1.CR3.xmp file:IMG_1.xmp file:IMG_10.CR3 file:IMG_2.CR3"; got != want {
		t.Fatalf("shoot-a listing:\n got %s\nwant %s", got, want)
	}
	if sub.Self.Kind != pool.KindFolder || len(sub.Self.Holders) != 2 || sub.Self.Folder == nil {
		t.Fatalf("shoot-a self: %+v", sub.Self)
	}

	// A file and a missing path are not folders.
	if l, err := core.PoolList(e.members, "root.txt"); err != nil || l.Self.Kind != pool.KindFile || l.Self.Member.Seq != 1 || len(l.Entries) != 0 {
		t.Fatalf("listing a file: %+v %v", l, err)
	}
	if l, err := core.PoolList(e.members, "nope/deeper"); err != nil || l.Self.Kind != pool.KindNone {
		t.Fatalf("listing a missing folder: %+v %v", l, err)
	}

	// Store of member 2 away: its entries are listed from the index, flagged unavailable.
	e.offline(1)
	root, err = core.PoolList(e.members, "")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := entryNames(root), "folder:empty folder:shoot-a folder:shoot-b! file:root.txt file:top.bin!"; got != want {
		t.Fatalf("degraded root listing:\n got %s\nwant %s", got, want)
	}
	if !root.Degraded || len(root.UnavailableMembers) != 1 || root.UnavailableMembers[0] != m2.DirID {
		t.Fatalf("degraded flags: %+v", root)
	}
	sub, err = core.PoolList(e.members, "shoot-a")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(entryNames(sub), "file:IMG_2.CR3!") || strings.Contains(entryNames(sub), "IMG_1.CR3!") {
		t.Fatalf("degraded shoot-a listing: %s", entryNames(sub))
	}

	// Bytes come from a proven member only.
	opened, err := core.OpenFileIn(m1.DirID, "root.txt", "/raw/root.txt", true)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := core.OpenVerifiedStream(opened, 0, opened.Item.Size)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(stream)
	_ = stream.Close()
	if string(data) != "one:root.txt" || opened.Item.Name != "root.txt" || opened.Item.DirID != m1.DirID {
		t.Fatalf("read through the member: %q %+v", data, opened.Item)
	}
	if _, err := core.OpenFileIn(m2.DirID, "top.bin", "/raw/top.bin", true); httpStatusOf(err) != 503 {
		t.Fatalf("a file on the offline member must not be opened, got %v", err)
	}
	if _, err := core.OpenFileIn(m1.DirID, "missing.bin", "/raw/missing.bin", false); httpStatusOf(err) != 404 {
		t.Fatalf("missing file: %v", err)
	}
	e.online(1)

	// A broken invariant (the same path on two members, written by hand): the lowest seq wins
	// in the listing and for the read.
	e.put(2, "root.txt", "two:root.txt-duplicate")
	root, err = core.PoolList(e.members, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, en := range root.Entries {
		if en.Name == "root.txt" && (en.DirID != m1.DirID || en.File.Size != int64(len("one:root.txt"))) {
			t.Fatalf("duplicate path must resolve to member 1: %+v", en)
		}
	}
	facts, err := core.PoolProbe(e.memberIDs(), pool.PathProbeArgs("root.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if loc, err := pool.Locate("root.txt", e.members, facts); err != nil || loc.Member.Seq != 1 || len(loc.Holders) != 2 {
		t.Fatalf("Locate on a duplicate: %+v %v", loc, err)
	}
}

// The group count is capped: only the largest holder matters for placement, so the probe must
// not count a huge folder to the end (plan §3.5).
func TestPoolProbeGroupCountIsCapped(t *testing.T) {
	if testing.Short() {
		t.Skip("writes about a thousand files")
	}
	e := newPoolEnv(t, "raw", 2)
	const groupCap = 1000 // OKD_DAV_POOL_GROUP_CAP
	src := filepath.Join(e.root, "one.bin")
	if err := os.WriteFile(src, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	m1 := e.member(1)
	for i := 0; i < groupCap+7; i++ {
		cmd := exec.Command(e.cli, "--state", e.state, "put", m1.DirID, fmt.Sprintf("bulk/IMG_%04d.CR3", i), src)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("put %d: %v\n%s", i, err, out)
		}
	}
	e.put(2, "bulk/other.bin", "y")
	core := NewCore(e.state)
	for _, path := range []string{"bulk/new.jpg", "new-at-root.jpg"} {
		facts, err := core.PoolProbe(e.memberIDs(), pool.FileProbeArgs(pool.DefaultSettings(), path))
		if err != nil {
			t.Fatal(err)
		}
		a, _ := facts.For(m1.DirID)
		b, _ := facts.For(e.member(2).DirID)
		if a.GroupFiles != groupCap || b.GroupFiles != 1 {
			t.Fatalf("probe %s: group_files = %d / %d, want %d / 1", path, a.GroupFiles, b.GroupFiles, groupCap)
		}
		// When folder groups are used (group_depth above 0; depth 1 gives these two paths the
		// same group as the probe), the capped count still puts the file with the largest holder.
		if pl, err := pool.Place(pool.Settings{GroupDepth: 1}, path, 1, e.members, facts); err != nil || pl.Member.Seq != 1 || pl.Reason != pool.ReasonGroup {
			t.Fatalf("placement of %s: %+v %v", path, pl, err)
		}
	}
	// The stem scan is not capped and stays exact next to many siblings.
	facts, err := core.PoolProbe(e.memberIDs(), pool.FileProbeArgs(pool.DefaultSettings(), "bulk/IMG_0500.xmp"))
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := facts.For(m1.DirID); a.StemFiles != 1 {
		t.Fatalf("stem_files next to many files: %d", a.StemFiles)
	}
	// A listing is never capped.
	l, err := core.PoolList(e.members, "bulk")
	if err != nil || len(l.Entries) != groupCap+8 {
		t.Fatalf("listing of the big folder: %d entries, %v", len(l.Entries), err)
	}
}

func TestDirNameLookup(t *testing.T) {
	e := newPoolEnv(t, "raw", 2)
	core := NewCore(e.state)
	want, _ := pool.MemberDirName(e.poolID, 2, "raw")
	if name, found, err := core.DirName(e.member(2).DirID); err != nil || !found || name != want || !pool.IsReservedName(name) {
		t.Fatalf("member name: %q %v %v", name, found, err)
	}
	plain := e.ctl("mkdir", "docs", "1")["id"].(string)
	if name, found, err := core.DirName(plain); err != nil || !found || name != "docs" {
		t.Fatalf("plain name: %q %v %v", name, found, err)
	}
	// A directory in the bin keeps its name; an unknown id is simply not found.
	e.ctl("dir-delete", e.member(2).DirID)
	if name, found, err := core.DirName(e.member(2).DirID); err != nil || !found || name != want {
		t.Fatalf("binned member name: %q %v %v", name, found, err)
	}
	stranger, _ := pool.NewID()
	if _, found, err := core.DirName(stranger); err != nil || found {
		t.Fatalf("unknown id: %v %v", found, err)
	}
	if _, _, err := core.DirName("not-an-id"); httpStatusOf(err) != 400 {
		t.Fatalf("malformed id: %v", err)
	}
	// No catalog at all is an error, not "not found".
	if _, _, err := NewCore(filepath.Join(e.root, "no-state")).DirName(plain); err == nil {
		t.Fatal("a missing catalog must be an error")
	}
}
