package pool

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeCore is a small model of the storage core for the journal and engine tests: one tree per
// member directory, with the core's tree rules that matter here (FORMAT.md §4b): a folder is
// explicit or implied; removing or moving something out of a folder keeps the folder (its
// parent becomes explicit); `folder-rename` never overwrites; `move` wants the destination's
// parent in the directory; a retried tree command answers `not_found`.
type fakeCore struct {
	MemberOps // nil: methods the engine must not call panic

	mu      sync.Mutex
	members map[string]*fakeMember
	log     []string // every member commit that was tried, "<seq> <command> <args>"
	nextID  int
}

type fakeMember struct {
	seq     int
	files   map[string]int64 // path -> size
	folders map[string]int64 // explicit folders: path -> mtime (0 = none)
	away    bool             // store offline: proof uncertain, commits refused
	missing bool             // not a live directory of the catalog
	// fail makes the next call of a command ("folder-delete", ...) return this error once.
	fail map[string]error
	// failAlways makes every call of a command fail.
	failAlways map[string]error
}

var (
	errFakeConflict = errors.New("conflict: the target already exists (never overwritten)")
	errFakeNotEmpty = errors.New("not_empty: folder is not empty")
	errFakeExists   = errors.New("exists: folder already exists")
	errFakeBroken   = errors.New("io_error: injected failure")
)

func newFakeCore(seqs ...int) *fakeCore {
	c := &fakeCore{members: map[string]*fakeMember{}}
	for _, s := range seqs {
		c.members[dirOf(s)] = &fakeMember{seq: s, files: map[string]int64{}, folders: map[string]int64{},
			fail: map[string]error{}, failAlways: map[string]error{}}
	}
	return c
}

func (c *fakeCore) member(seq int) *fakeMember { return c.members[dirOf(seq)] }

// put seeds live files on a member.
func (c *fakeCore) put(seq int, paths ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range paths {
		c.member(seq).files[p] = int64(len(p))
	}
}

// mkdir seeds an explicit folder on a member.
func (c *fakeCore) mkdir(seq int, path string, mtime int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.member(seq).folders[path] = mtime
}

func (c *fakeCore) setAway(seq int, away bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.member(seq).away = away
}

// tree returns everything live on a member: files, and explicit folders with a trailing slash.
func (c *fakeCore) tree(seq int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.member(seq)
	var out []string
	for p := range m.files {
		out = append(out, p)
	}
	for p := range m.folders {
		out = append(out, p+"/")
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

func (c *fakeCore) commits() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.log...)
}

func (c *fakeCore) resetLog() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.log = nil
}

func under(path, folder string) bool { return strings.HasPrefix(path, folder+"/") }

func (m *fakeMember) isFolder(p string) bool {
	if p == "" {
		return true
	}
	if _, ok := m.folders[p]; ok {
		return true
	}
	for f := range m.files {
		if under(f, p) {
			return true
		}
	}
	for f := range m.folders {
		if under(f, p) {
			return true
		}
	}
	return false
}

func (m *fakeMember) isFile(p string) bool { _, ok := m.files[p]; return ok }

// keepParent makes the parent of a removed path explicit, as the core does.
func (m *fakeMember) keepParent(p string) {
	if parent, _ := SplitPath(p); parent != "" {
		if _, ok := m.folders[parent]; !ok {
			m.folders[parent] = 0
		}
	}
}

func (m *fakeMember) facts(args ProbeArgs) MemberFacts {
	f := MemberFacts{DirID: dirOf(m.seq), KindAtPath: KindNone}
	switch {
	case m.missing:
		f.Error, f.ErrorMessage = "not_found", "directory not found"
		return f
	case m.away:
		f.Unavailable = true
	default:
		f.Proven, f.Online, f.Writable, f.AvailableBytes = true, true, true, 100*gib
	}
	path := args.RelPath
	switch {
	case m.isFile(path):
		f.KindAtPath = KindFile
		f.File = &FileMeta{Size: m.files[path], SHA256: strings.Repeat("ab", 32), Generation: 1}
	case m.isFolder(path):
		f.KindAtPath = KindFolder
		f.Folder = &FolderMeta{}
		if mtime, ok := m.folders[path]; ok {
			f.Folder.Explicit, f.Folder.Generation = true, 1
			f.Folder.HasMtime, f.Folder.MtimeSec = mtime != 0, mtime
		}
	}
	for i := 0; i < len(path); i++ {
		if path[i] == '/' && m.isFile(path[:i]) {
			f.FileAtAncestor = true
		}
	}
	for file := range m.files {
		if args.HasStem && file != path && args.Stem.Matches(file) {
			f.StemFiles++
		}
		if args.HasGroup && args.Group.Contains(file) {
			f.GroupFiles++
		}
	}
	if args.HasGroup {
		_, f.ExplicitGroupFolder = m.folders[args.GroupPrefix]
	}
	return f
}

func (c *fakeCore) Probe(ctx context.Context, req ProbeRequest) (Facts, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out Facts
	for _, id := range req.MemberIDs {
		m := c.members[id]
		if m == nil {
			out.Members = append(out.Members, MemberFacts{DirID: id, Error: "not_found", KindAtPath: KindNone})
			continue
		}
		out.Members = append(out.Members, m.facts(req.Args))
	}
	return out, nil
}

func (c *fakeCore) ListFacts(ctx context.Context, memberIDs []string, folder string) (ListFacts, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out ListFacts
	for _, id := range memberIDs {
		m := c.members[id]
		if m == nil {
			out.Members = append(out.Members, MemberListing{MemberFacts: MemberFacts{DirID: id, Error: "not_found", KindAtPath: KindNone}})
			continue
		}
		ml := MemberListing{MemberFacts: m.facts(PathProbeArgs(folder))}
		if !m.missing && ml.KindAtPath == KindFolder {
			names := map[string]bool{}
			add := func(p string) {
				rest := p
				if folder != "" {
					if !under(p, folder) {
						return
					}
					rest = p[len(folder)+1:]
				}
				if i := strings.IndexByte(rest, '/'); i >= 0 {
					rest = rest[:i]
				}
				names[rest] = true
			}
			for p := range m.files {
				add(p)
			}
			for p := range m.folders {
				add(p)
			}
			var sorted []string
			for n := range names {
				sorted = append(sorted, n)
			}
			sort.Strings(sorted)
			for _, n := range sorted {
				p := joinPath(folder, n)
				if m.isFile(p) {
					ml.Children = append(ml.Children, Child{Name: n, Kind: KindFile, File: &FileMeta{Size: m.files[p], SHA256: strings.Repeat("ab", 32), Generation: 1}})
					continue
				}
				ch := Child{Name: n, Kind: KindFolder, Folder: &FolderMeta{}}
				if _, ok := m.folders[p]; ok {
					ch.Folder.Explicit, ch.Folder.Generation = true, 1
				}
				ml.Children = append(ml.Children, ch)
			}
		}
		out.Members = append(out.Members, ml)
	}
	return out, nil
}

// begin is the start of every member commit: it logs the attempt and applies the availability
// and the injected failures.
func (c *fakeCore) begin(dirID, command string, args ...string) (*fakeMember, error) {
	m := c.members[dirID]
	if m == nil {
		return nil, fmt.Errorf("%w: directory not found", ErrNotFound)
	}
	c.log = append(c.log, fmt.Sprintf("%d %s %s", m.seq, command, strings.Join(args, " ")))
	switch {
	case m.missing:
		return nil, fmt.Errorf("%w: directory not found", ErrNotFound)
	case m.away:
		return nil, fmt.Errorf("%w: replica_unavailable", ErrUnavailable)
	}
	if err := m.fail[command]; err != nil {
		delete(m.fail, command)
		return nil, err
	}
	if err := m.failAlways[command]; err != nil {
		return nil, err
	}
	return m, nil
}

func (c *fakeCore) trashID() string {
	c.nextID++
	return testID(0x7000 + c.nextID)
}

func (c *fakeCore) DeleteFolder(ctx context.Context, dirID, path string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, err := c.begin(dirID, "folder-delete", path)
	if err != nil {
		return "", err
	}
	if m.isFile(path) {
		return "", errors.New("invalid_argument: path is a file, not a folder")
	}
	if !m.isFolder(path) {
		return "", fmt.Errorf("%w: folder not found", ErrNotFound)
	}
	for p := range m.files {
		if under(p, path) {
			delete(m.files, p)
		}
	}
	for p := range m.folders {
		if p == path || under(p, path) {
			delete(m.folders, p)
		}
	}
	m.keepParent(path)
	return c.trashID(), nil
}

func (c *fakeCore) RemoveEmptyFolder(ctx context.Context, dirID, path string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, err := c.begin(dirID, "rmdir", path)
	if err != nil {
		return "", err
	}
	if !m.isFolder(path) {
		return "", fmt.Errorf("%w: folder not found", ErrNotFound)
	}
	for p := range m.files {
		if under(p, path) {
			return "", errFakeNotEmpty
		}
	}
	for p := range m.folders {
		if under(p, path) {
			return "", errFakeNotEmpty
		}
	}
	delete(m.folders, path)
	m.keepParent(path)
	return c.trashID(), nil
}

func (c *fakeCore) RenameFolder(ctx context.Context, dirID, from, to string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, err := c.begin(dirID, "folder-rename", from, to)
	if err != nil {
		return err
	}
	if !m.isFolder(from) || m.isFile(from) {
		return fmt.Errorf("%w: folder not found", ErrNotFound)
	}
	if m.isFile(to) || m.isFolder(to) {
		return errFakeConflict
	}
	for p, size := range m.files {
		if under(p, from) {
			delete(m.files, p)
			m.files[to+p[len(from):]] = size
		}
	}
	for p, mtime := range m.folders {
		if p == from || under(p, from) {
			delete(m.folders, p)
			m.folders[to+p[len(from):]] = mtime
		}
	}
	m.keepParent(from)
	return nil
}

func (c *fakeCore) DeleteFile(ctx context.Context, dirID, path string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, err := c.begin(dirID, "delete", path)
	if err != nil {
		return "", err
	}
	if !m.isFile(path) {
		return "", fmt.Errorf("%w: file not found", ErrNotFound)
	}
	delete(m.files, path)
	m.keepParent(path)
	return c.trashID(), nil
}

func (c *fakeCore) MoveFile(ctx context.Context, dirID, from, to string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, err := c.begin(dirID, "move", from, to)
	if err != nil {
		return err
	}
	if !m.isFile(from) {
		return fmt.Errorf("%w: move source does not exist", ErrNotFound)
	}
	if parent, _ := SplitPath(to); parent != "" && !m.isFolder(parent) {
		return fmt.Errorf("%w: parent folder does not exist", ErrNotFound)
	}
	if m.isFolder(to) {
		return errors.New("is_directory: a file cannot replace a folder")
	}
	m.files[to] = m.files[from]
	delete(m.files, from)
	m.keepParent(from)
	return nil
}

func (c *fakeCore) CreateFolder(ctx context.Context, dirID, path string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, err := c.begin(dirID, "folder-create", path)
	if err != nil {
		return err
	}
	if m.isFile(path) || m.isFolder(path) {
		return errFakeExists
	}
	m.folders[path] = 0
	return nil
}

// opsRig is a pool of fake members with a registry and a journal on disk.
type opsRig struct {
	t       *testing.T
	dir     string
	core    *fakeCore
	store   *Store
	journal *Journal
	eng     *Engine
	pool    *Pool
	clock   time.Time
}

func newOpsRig(t *testing.T, seqs ...int) *opsRig {
	t.Helper()
	r := &opsRig{t: t, dir: t.TempDir(), core: newFakeCore(seqs...), clock: time.Unix(1765324800, 0)}
	r.store = NewStore(RegistryPath(r.dir), nil)
	if err := r.store.Load(); err != nil {
		t.Fatal(err)
	}
	p, err := NewPool(testID(0xa), "raw", 1, Settings{ReserveBytes: reserve})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range seqs {
		for p.NextSeq <= s {
			if _, err := p.TakeSeq(); err != nil {
				t.Fatal(err)
			}
		}
		if err := p.AddMember(s, dirOf(s)); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.store.Update(func(reg *Registry) error { return reg.Add(p) }); err != nil {
		t.Fatal(err)
	}
	r.pool = p
	r.reopen()
	return r
}

// reopen is a daemon restart: the journal is read from disk again and a new engine is built.
// The members keep what they hold.
func (r *opsRig) reopen() {
	r.t.Helper()
	r.journal = NewJournal(JournalPath(r.dir), nil)
	if err := r.journal.Load(); err != nil {
		r.t.Fatal(err)
	}
	r.eng = &Engine{Pools: r.store, Journal: r.journal, Ops: r.core, Now: func() time.Time { return r.clock }}
}

// locked runs fn under the pool's mutex, the way a surface runs a write.
func (r *opsRig) locked(fn func()) {
	unlock := r.store.Lock(r.pool.ID)
	defer unlock()
	fn()
}

func (r *opsRig) ctx() context.Context { return context.Background() }

// names lists a folder of the pool as the surfaces see it.
func (r *opsRig) names(folder string) string {
	r.t.Helper()
	l, err := r.eng.List(r.ctx(), r.pool.Members, folder)
	if err != nil {
		r.t.Fatalf("list %q: %v", folder, err)
	}
	if l.Self.Kind != KindFolder {
		return "<" + string(l.Self.Kind) + ">"
	}
	var out []string
	for _, e := range l.Entries {
		n := e.Name
		if e.Kind == KindFolder {
			n += "/"
		}
		if !e.Available {
			n += "!"
		}
		out = append(out, n)
	}
	return strings.Join(out, " ")
}

func (r *opsRig) kind(path string) PathKind {
	r.t.Helper()
	loc, err := r.eng.Planner(r.ctx(), r.pool).Locate(path)
	if err != nil {
		r.t.Fatalf("locate %q: %v", path, err)
	}
	return loc.Kind
}

// onDisk returns the journal entries as the file holds them now.
func (r *opsRig) onDisk() []*Op {
	r.t.Helper()
	ops, err := LoadJournal(filepath.Join(r.dir, JournalFileName))
	if err != nil {
		r.t.Fatal(err)
	}
	return ops
}

func stepStates(op *Op) string {
	var out []string
	for _, s := range op.Steps {
		st := string(s.State)
		if s.State == StepDone {
			st = s.Result
		} else if s.ErrorCode != "" {
			st += ":" + s.ErrorCode
		}
		out = append(out, st)
	}
	return strings.Join(out, " ")
}
