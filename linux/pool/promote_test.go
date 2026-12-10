package pool

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// Transfers between top-level directories (promote.go) against the fake core. The same flows
// run against the real core in linux/dav and linux/server, and against a real daemon in
// linux/tests/nativedav.
//
// The rig is a pool "raw" over members 1 and 2, a second pool "alt" over members 3 and 4 and
// two plain directories (fake members 8 and 9, which stand for replicated directories: the
// transfer only ever sees them through the probe, the listing and the five commands).

// xferCore is the fake core with file contents, so that "the same bytes" means something.
type xferCore struct {
	*fakeCore
	cmu     sync.Mutex
	content map[string]string // "<dir id>:<path>" -> bytes
	// badPut makes the next CopyFile to this destination path store other bytes than it was
	// given (the core would never do that; the transfer must still notice).
	badPut map[string]bool
	// rot makes VerifyFile read other bytes than the catalog row says.
	rot map[string]bool
	// failPut makes CopyFile to this destination path fail.
	failPut map[string]error
	// tooBig makes CopyFile refuse a source path as over the surface's limit.
	tooBig map[string]bool
	// notWritable makes CheckWritable fail for a plain directory.
	notWritable map[string]error
}

func newXferCore(c *fakeCore) *xferCore {
	return &xferCore{fakeCore: c, content: map[string]string{}, badPut: map[string]bool{}, rot: map[string]bool{},
		failPut: map[string]error{}, tooBig: map[string]bool{}, notWritable: map[string]error{}}
}

func shaOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func metaOf(s string) FileMeta { return FileMeta{Size: int64(len(s)), SHA256: shaOf(s), Generation: 1} }

// seed stores content at path on a fake directory.
func (x *xferCore) seed(seq int, path, content string) {
	x.fakeCore.put(seq, path)
	x.cmu.Lock()
	x.content[dirOf(seq)+":"+path] = content
	x.cmu.Unlock()
}

func (x *xferCore) bytesAt(dirID, path string) (string, bool) {
	x.cmu.Lock()
	defer x.cmu.Unlock()
	s, ok := x.content[dirID+":"+path]
	return s, ok
}

// read returns the content of a live file, "" and false when the path is not a live file.
func (x *xferCore) read(seq int, path string) (string, bool) {
	x.fakeCore.mu.Lock()
	live := x.member(seq).isFile(path)
	x.fakeCore.mu.Unlock()
	if !live {
		return "", false
	}
	return x.bytesAt(dirOf(seq), path)
}

func (x *xferCore) fix(dirID, path string, f *FileMeta) {
	if f == nil {
		return
	}
	if s, ok := x.bytesAt(dirID, path); ok {
		f.Size, f.SHA256 = int64(len(s)), shaOf(s)
	}
}

func (x *xferCore) Probe(ctx context.Context, req ProbeRequest) (Facts, error) {
	facts, err := x.fakeCore.Probe(ctx, req)
	for i := range facts.Members {
		x.fix(facts.Members[i].DirID, req.Args.RelPath, facts.Members[i].File)
	}
	return facts, err
}

func (x *xferCore) ListFacts(ctx context.Context, ids []string, folder string) (ListFacts, error) {
	lf, err := x.fakeCore.ListFacts(ctx, ids, folder)
	for i := range lf.Members {
		for j := range lf.Members[i].Children {
			x.fix(lf.Members[i].DirID, joinPath(folder, lf.Members[i].Children[j].Name), lf.Members[i].Children[j].File)
		}
	}
	return lf, err
}

func (x *xferCore) CopyFile(ctx context.Context, src, dst FileRef, want FileMeta, createOnly bool) (FileMeta, error) {
	if x.tooBig[src.Path] {
		return FileMeta{}, &PlaceError{Kind: ErrTooLarge, Path: src.Path, Detail: "over the staging limit"}
	}
	x.fakeCore.mu.Lock()
	defer x.fakeCore.mu.Unlock()
	sm := x.members[src.DirID]
	if sm == nil || sm.away || !sm.isFile(src.Path) {
		return FileMeta{}, fmt.Errorf("%w: the source cannot be read", ErrUnavailable)
	}
	data, _ := x.bytesAt(src.DirID, src.Path)
	if shaOf(data) != want.SHA256 || int64(len(data)) != want.Size {
		return FileMeta{}, errors.New("conflict: the source is not the expected content")
	}
	dm, err := x.begin(dst.DirID, "put", dst.Path)
	if err != nil {
		return FileMeta{}, err
	}
	if err := x.failPut[dst.Path]; err != nil {
		return FileMeta{}, err
	}
	switch {
	case dm.isFolder(dst.Path):
		return FileMeta{}, errors.New("is_directory: a folder exists at that path")
	case createOnly && dm.isFile(dst.Path):
		return FileMeta{}, errors.New("precondition_failed: a file exists at that path")
	}
	if parent, _ := SplitPath(dst.Path); createOnly && parent != "" && !dm.isFolder(parent) {
		return FileMeta{}, fmt.Errorf("%w: parent folder does not exist", ErrNotFound)
	}
	if x.badPut[dst.Path] {
		delete(x.badPut, dst.Path)
		data += " (damaged)"
	}
	dm.files[dst.Path] = int64(len(data))
	x.cmu.Lock()
	x.content[dst.DirID+":"+dst.Path] = data
	x.cmu.Unlock()
	return metaOf(data), nil
}

func (x *xferCore) VerifyFile(ctx context.Context, ref FileRef) (FileMeta, error) {
	x.fakeCore.mu.Lock()
	defer x.fakeCore.mu.Unlock()
	m := x.members[ref.DirID]
	x.log = append(x.log, fmt.Sprintf("%d verify %s", m.seq, ref.Path))
	if m.away || !m.isFile(ref.Path) {
		return FileMeta{}, fmt.Errorf("%w: the file cannot be read", ErrUnavailable)
	}
	data, _ := x.bytesAt(ref.DirID, ref.Path)
	if x.rot[ref.Path] {
		data = "rotten " + data
	}
	return metaOf(data), nil
}

func (x *xferCore) CheckWritable(ctx context.Context, dirID string) error {
	return x.notWritable[dirID]
}

// xferRig is the two pools, the two plain directories and a Transfer over them.
type xferRig struct {
	*opsRig
	x     *xferCore
	alt   *Pool
	plain string // dir id of the plain directory "picks" (fake member 8)
	other string // dir id of a second plain directory (fake member 9)
	tr    *Transfer
}

func newXferRig(t *testing.T) *xferRig {
	t.Helper()
	r := newOpsRig(t, 1, 2)
	for _, s := range []int{3, 4, 8, 9} {
		r.core.members[dirOf(s)] = &fakeMember{seq: s, files: map[string]int64{}, folders: map[string]int64{},
			fail: map[string]error{}, failAlways: map[string]error{}}
	}
	alt, err := NewPool(testID(0xb), "alt", 1, Settings{ReserveBytes: reserve})
	if err != nil {
		t.Fatal(err)
	}
	alt.Members = []Member{mem(3), mem(4)}
	alt.NextSeq = 5
	if err := r.store.Update(func(reg *Registry) error { return reg.Add(alt) }); err != nil {
		t.Fatal(err)
	}
	xr := &xferRig{opsRig: r, x: newXferCore(r.core), alt: alt, plain: dirOf(8), other: dirOf(9)}
	xr.wire()
	return xr
}

// wire builds the engine and the transfer over the content-aware core (again after a reopen).
func (r *xferRig) wire() {
	r.eng.Ops = r.x
	r.tr = &Transfer{Engine: r.eng, IO: r.x}
}

// seedShoot spreads "shoot-a" over members 1 and 2 with a nested folder on each, an explicit
// empty folder, and files outside it.
func (r *xferRig) seedShoot() {
	r.x.seed(1, "shoot-a/IMG_1.CR3", "raw one")
	r.x.seed(1, "shoot-a/IMG_1.xmp", "sidecar one")
	r.x.seed(1, "shoot-a/sub/deep/IMG_3.CR3", "raw three")
	r.x.seed(2, "shoot-a/IMG_2.CR3", "raw two")
	r.x.seed(2, "shoot-a/sub/IMG_4.CR3", "raw four")
	r.core.mkdir(2, "shoot-a/empty", 0)
	r.x.seed(1, "root.txt", "root file")
	r.x.seed(2, "shoot-b/x.bin", "other shoot")
}

func (r *xferRig) rawSide() TransferSide   { return TransferSide{Pool: r.pool} }
func (r *xferRig) altSide() TransferSide   { return TransferSide{Pool: r.alt} }
func (r *xferRig) picksSide() TransferSide { return TransferSide{DirID: r.plain} }

// run executes a transfer under the mutexes of its two directories, as a surface does.
func (r *xferRig) run(req TransferRequest) (*TransferResult, error) {
	unlock := LockPools(r.store, req.Src.ID(), req.Dst.ID())
	defer unlock()
	return r.tr.Run(r.ctx(), req)
}

func (r *xferRig) promote(from, to string, move, overwrite bool) (*TransferResult, error) {
	return r.run(TransferRequest{Src: r.rawSide(), Dst: r.picksSide(), From: from, To: to, Move: move, Overwrite: overwrite})
}

// files returns "path=content" of every live file on a fake directory, sorted.
func (r *xferRig) files(seq int) string {
	r.core.mu.Lock()
	var paths []string
	for p := range r.core.member(seq).files {
		paths = append(paths, p)
	}
	r.core.mu.Unlock()
	sort.Strings(paths)
	var out []string
	for _, p := range paths {
		data, _ := r.x.bytesAt(dirOf(seq), p)
		out = append(out, p+"="+data)
	}
	return strings.Join(out, " | ")
}

func (r *xferRig) state() string {
	var out []string
	for _, s := range []int{1, 2, 3, 4, 8, 9} {
		out = append(out, fmt.Sprintf("%d: %s [%s]", s, r.files(s), r.core.tree(s)))
	}
	return strings.Join(out, "\n")
}

func (r *xferRig) wantFile(seq int, path, content string) {
	r.t.Helper()
	if got, ok := r.x.read(seq, path); !ok || got != content {
		r.t.Fatalf("directory %d: %s = %q (live %v), want %q\n%s", seq, path, got, ok, content, r.state())
	}
}

func (r *xferRig) wantGone(seq int, path string) {
	r.t.Helper()
	if _, ok := r.x.read(seq, path); ok {
		r.t.Fatalf("directory %d still holds %s\n%s", seq, path, r.state())
	}
}

func commitsOf(c *fakeCore) string { return strings.Join(c.commits(), " | ") }

func TestTransferFileFromPoolToPlainDirectory(t *testing.T) {
	r := newXferRig(t)
	r.seedShoot()
	r.core.mkdir(8, "best", 0)

	// Copy: the source stays, the destination holds the same bytes, nothing is read back.
	res, err := r.promote("shoot-a/IMG_2.CR3", "best/IMG_2.CR3", false, false)
	if err != nil || res.Kind != KindFile || res.Copied != 1 || res.Deleted != 0 || res.DestExisted || !res.Complete() {
		t.Fatalf("copy: %+v %v", res, err)
	}
	r.wantFile(8, "best/IMG_2.CR3", "raw two")
	r.wantFile(2, "shoot-a/IMG_2.CR3", "raw two")
	if got := commitsOf(r.core); got != "8 put best/IMG_2.CR3" {
		t.Fatalf("a copy is one put: %s", got)
	}

	// Move: copy, read back, and only then delete, in that order.
	r.core.resetLog()
	res, err = r.promote("shoot-a/IMG_1.CR3", "best/pick.CR3", true, false)
	if err != nil || res.Copied != 1 || res.Deleted != 1 || res.Bytes != int64(len("raw one")) || res.DestExisted {
		t.Fatalf("move: %+v %v", res, err)
	}
	r.wantFile(8, "best/pick.CR3", "raw one")
	r.wantGone(1, "shoot-a/IMG_1.CR3")
	if got := commitsOf(r.core); got != "8 put best/pick.CR3 | 8 verify best/pick.CR3 | 1 delete shoot-a/IMG_1.CR3" {
		t.Fatalf("order of a move: %s", got)
	}
	// Nothing went through the journal and nothing else moved.
	if n := len(r.journal.Ops()); n != 0 {
		t.Fatalf("a file transfer needs no journal entry, got %d", n)
	}
	r.wantFile(1, "shoot-a/IMG_1.xmp", "sidecar one")

	// A file into the root of the destination, and a missing source.
	if res, err = r.promote("root.txt", "root.txt", true, false); err != nil || res.Deleted != 1 {
		t.Fatalf("move into the root: %+v %v", res, err)
	}
	r.wantFile(8, "root.txt", "root file")
	if _, err = r.promote("root.txt", "again.txt", true, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a missing source: %v", err)
	}
}

func TestTransferFolderSpreadOverTwoMembers(t *testing.T) {
	r := newXferRig(t)
	r.seedShoot()

	res, err := r.promote("shoot-a", "shoot-a", true, false)
	if err != nil || !res.Complete() {
		t.Fatalf("folder move: %+v %v\n%s", res, err, r.state())
	}
	if res.Kind != KindFolder || res.Files != 5 || res.Copied != 5 || res.Deleted != 5 || res.DestExisted || !res.SourceRemoved {
		t.Fatalf("result: %+v", res)
	}
	// "shoot-a", "empty", "sub" and "sub/deep" were created at the destination.
	if res.FoldersCreated != 4 {
		t.Fatalf("folders created: %d", res.FoldersCreated)
	}
	want := "shoot-a/IMG_1.CR3=raw one | shoot-a/IMG_1.xmp=sidecar one | shoot-a/IMG_2.CR3=raw two | " +
		"shoot-a/sub/IMG_4.CR3=raw four | shoot-a/sub/deep/IMG_3.CR3=raw three"
	if got := r.files(8); got != want {
		t.Fatalf("destination:\n got %s\nwant %s", got, want)
	}
	if !r.core.member(8).isFolder("shoot-a/empty") {
		t.Fatal("the explicit empty folder must exist at the destination")
	}
	// The source folder is gone on both members; the rest of the pool is untouched.
	if r.kind("shoot-a") != KindNone {
		t.Fatalf("the source folder must be gone: %s", r.state())
	}
	if r.files(1) != "root.txt=root file" || r.files(2) != "shoot-b/x.bin=other shoot" {
		t.Fatalf("the rest of the pool changed:\n%s", r.state())
	}
	// Every source delete came after the read-back of its own copy.
	seen := map[string]bool{}
	for _, c := range r.core.commits() {
		f := strings.Fields(c)
		switch f[1] {
		case "verify":
			seen[strings.TrimPrefix(f[2], "shoot-a/")] = true
		case "delete":
			if !seen[strings.TrimPrefix(f[2], "shoot-a/")] {
				t.Fatalf("%q ran before the copy was read back: %v", c, r.core.commits())
			}
		}
	}
	// The removal of the emptied source folder is the one journalled step.
	ops := r.journal.Ops()
	if len(ops) != 1 || ops[0].Kind != OpFolderDelete || !ops[0].Done() {
		t.Fatalf("journal: %+v", ops)
	}

	// A copy keeps the source and creates nothing in the journal.
	r2 := newXferRig(t)
	r2.seedShoot()
	before := r2.files(1) + r2.files(2)
	if res, err = r2.promote("shoot-a", "copy", false, false); err != nil || res.Copied != 5 || res.Deleted != 0 || res.SourceRemoved {
		t.Fatalf("folder copy: %+v %v", res, err)
	}
	if r2.files(1)+r2.files(2) != before || len(r2.journal.Ops()) != 0 {
		t.Fatalf("a copy changed the source:\n%s", r2.state())
	}
	r2.wantFile(8, "copy/sub/deep/IMG_3.CR3", "raw three")

	// Shallow: the folder itself only.
	if res, err = r2.run(TransferRequest{Src: r2.rawSide(), Dst: r2.picksSide(), From: "shoot-a", To: "shell", Shallow: true}); err != nil ||
		res.Files != 0 || res.FoldersCreated != 1 || !r2.core.member(8).isFolder("shell") {
		t.Fatalf("shallow copy: %+v %v", res, err)
	}
}

func TestTransferDestinationRules(t *testing.T) {
	r := newXferRig(t)
	r.seedShoot()
	r.x.seed(8, "best/IMG_1.CR3", "another photo")
	r.x.seed(8, "best/same.CR3", "raw two")
	r.x.seed(8, "afile", "a file")
	r.core.mkdir(8, "best/folder", 0)

	check := func(name string, from, to string, move, overwrite bool, kind error, clash Clash) {
		t.Helper()
		before := r.state()
		r.core.resetLog()
		res, err := r.promote(from, to, move, overwrite)
		pe := wantKind(t, name, err, kind)
		if pe.Clash != clash {
			t.Fatalf("%s: clash %q, want %q", name, pe.Clash, clash)
		}
		if after := r.state(); after != before {
			t.Fatalf("%s: a refused transfer changed something:\n%s\n--\n%s", name, before, after)
		}
		if got := commitsOf(r.core); got != "" {
			t.Fatalf("%s: a refused transfer ran commands: %s (%+v)", name, got, res)
		}
	}
	check("file exists, no overwrite", "shoot-a/IMG_1.CR3", "best/IMG_1.CR3", true, false, ErrExists, ClashFileAtPath)
	check("parent missing", "shoot-a/IMG_1.CR3", "nodir/IMG_1.CR3", true, true, ErrNotFound, ClashParentMissing)
	check("parent is a file", "shoot-a/IMG_1.CR3", "afile/IMG_1.CR3", true, true, ErrConflict, ClashFileAtAncestor)
	check("deeper below a file", "shoot-a/IMG_1.CR3", "afile/x/IMG_1.CR3", true, true, ErrConflict, ClashFileAtAncestor)
	check("file onto a folder", "shoot-a/IMG_1.CR3", "best/folder", true, true, ErrIsFolder, ClashFolderAtPath)
	check("file onto a folder, no overwrite", "shoot-a/IMG_1.CR3", "best", false, false, ErrIsFolder, ClashFolderAtPath)
	check("folder onto a file", "shoot-a", "afile", true, true, ErrNotDirectory, ClashFileAtPath)
	check("folder below a file", "shoot-a", "afile/shoot-a", true, true, ErrConflict, ClashFileAtAncestor)
	check("folder without a parent", "shoot-a", "nodir/shoot-a", false, true, ErrNotFound, ClashParentMissing)

	// With overwrite the other content is replaced in place.
	res, err := r.promote("shoot-a/IMG_1.CR3", "best/IMG_1.CR3", true, true)
	if err != nil || !res.DestExisted || res.Copied != 1 || res.Deleted != 1 {
		t.Fatalf("overwrite: %+v %v", res, err)
	}
	r.wantFile(8, "best/IMG_1.CR3", "raw one")
	r.wantGone(1, "shoot-a/IMG_1.CR3")

	// The same bytes at the destination are never a conflict: nothing is written, and a move
	// reads them back and deletes the source. With and without overwrite.
	r.core.resetLog()
	res, err = r.promote("shoot-a/IMG_2.CR3", "best/same.CR3", true, false)
	if err != nil || !res.DestExisted || res.Copied != 0 || res.AlreadyThere != 1 || res.Deleted != 1 {
		t.Fatalf("identical destination: %+v %v", res, err)
	}
	if got := commitsOf(r.core); got != "8 verify best/same.CR3 | 2 delete shoot-a/IMG_2.CR3" {
		t.Fatalf("identical destination: %s", got)
	}
	// A copy onto the same bytes does nothing at all.
	r.x.seed(8, "best/four.CR3", "raw four")
	r.core.resetLog()
	if res, err = r.promote("shoot-a/sub/IMG_4.CR3", "best/four.CR3", false, false); err != nil || res.AlreadyThere != 1 || commitsOf(r.core) != "" {
		t.Fatalf("copy onto identical bytes: %+v %v %s", res, err, commitsOf(r.core))
	}

	// Bad requests.
	bad := []TransferRequest{
		{Src: r.rawSide(), Dst: r.rawSide(), From: "root.txt", To: "x.txt"},
		{Src: r.picksSide(), Dst: r.picksSide(), From: "afile", To: "x.txt"},
		{Src: r.rawSide(), Dst: r.picksSide(), From: "", To: "x.txt"},
		{Src: r.rawSide(), Dst: r.picksSide(), From: "root.txt", To: "../x.txt"},
		{Src: r.rawSide(), Dst: TransferSide{DirID: "nope"}, From: "root.txt", To: "x.txt"},
	}
	for i, req := range bad {
		if _, err := r.run(req); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("bad request %d: %v", i, err)
		}
	}
	// Only a live pool takes part.
	dead := r.pool.Clone()
	dead.State = StateDeleted
	if _, err := r.tr.Run(r.ctx(), TransferRequest{Src: TransferSide{Pool: dead}, Dst: r.picksSide(), From: "root.txt", To: "x.txt"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a deleted pool as the source: %v", err)
	}
	if _, err := r.tr.Run(r.ctx(), TransferRequest{Src: r.picksSide(), Dst: TransferSide{Pool: dead}, From: "afile", To: "x.txt"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a deleted pool as the destination: %v", err)
	}
	// A plain directory the catalog does not know.
	if _, err := r.run(TransferRequest{Src: r.rawSide(), Dst: TransferSide{DirID: dirOf(60)}, From: "root.txt", To: "x.txt"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an unknown destination directory: %v", err)
	}
}

func TestTransferSourceOnAnOfflineMember(t *testing.T) {
	r := newXferRig(t)
	r.seedShoot()
	r.core.setAway(2, true)
	before := r.state()

	refused := func(name string, req TransferRequest) {
		t.Helper()
		r.core.resetLog()
		_, err := r.run(req)
		wantKind(t, name, err, ErrUnavailable)
		if st, retry, _ := ErrorStatus(err); st != 503 || retry != RetryAfterSeconds {
			t.Fatalf("%s: maps to %d (Retry-After %d)", name, st, retry)
		}
		if r.state() != before || commitsOf(r.core) != "" {
			t.Fatalf("%s: something changed: %s\n%s", name, commitsOf(r.core), r.state())
		}
	}
	side := func(move bool, from, to string) TransferRequest {
		return TransferRequest{Src: r.rawSide(), Dst: r.picksSide(), From: from, To: to, Move: move}
	}
	refused("move of a file on the offline member", side(true, "shoot-a/IMG_2.CR3", "IMG_2.CR3"))
	refused("copy of a file on the offline member", side(false, "shoot-a/IMG_2.CR3", "IMG_2.CR3"))
	// A folder is refused up front when any member holding part of it is away, although most of
	// it could be read.
	refused("move of a folder with a part offline", side(true, "shoot-a", "shoot-a"))
	refused("copy of a folder with a part offline", side(false, "shoot-a", "shoot-a"))
	refused("a nested folder with a part offline", side(true, "shoot-a/sub", "sub"))

	// What does not touch the offline member works.
	if res, err := r.promote("shoot-a/IMG_1.CR3", "IMG_1.CR3", true, false); err != nil || res.Deleted != 1 {
		t.Fatalf("a file on the member that is there: %+v %v", res, err)
	}
	if res, err := r.promote("shoot-a/sub/deep", "deep", true, false); err != nil || res.Deleted != 1 || !res.SourceRemoved {
		t.Fatalf("a folder held by the member that is there only: %+v %v\n%s", res, err, r.state())
	}

	// The store is back: the folder goes.
	r.core.setAway(2, false)
	if res, err := r.promote("shoot-a", "shoot-a", true, false); err != nil || !res.Complete() || !res.SourceRemoved {
		t.Fatalf("after the store came back: %+v %v", res, err)
	}

	// A member that is online but read-only can be copied from, not moved from.
	r2 := newXferRig(t)
	r2.seedShoot()
	ro := &readOnlyProbe{xferCore: r2.x, dirID: dirOf(2)}
	r2.eng.Ops = ro
	r2.tr = &Transfer{Engine: r2.eng, IO: ro}
	if _, err := r2.promote("shoot-a/IMG_2.CR3", "IMG_2.CR3", true, false); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("move from a read-only store: %v", err)
	}
	if _, err := r2.promote("shoot-a", "shoot-a", true, false); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("folder move with a read-only store: %v", err)
	}
	if res, err := r2.promote("shoot-a", "shoot-a", false, false); err != nil || res.Copied != 5 {
		t.Fatalf("folder copy from a read-only store: %+v %v", res, err)
	}
}

// readOnlyProbe makes one member's store look read-only.
type readOnlyProbe struct {
	*xferCore
	dirID string
}

func (p *readOnlyProbe) Probe(ctx context.Context, req ProbeRequest) (Facts, error) {
	facts, err := p.xferCore.Probe(ctx, req)
	for i := range facts.Members {
		if facts.Members[i].DirID == p.dirID {
			facts.Members[i].Writable = false
		}
	}
	return facts, err
}

func TestTransferPlainSideMustBeProvenAndWritable(t *testing.T) {
	r := newXferRig(t)
	r.seedShoot()
	r.x.seed(8, "pick.CR3", "a pick")

	// The destination cannot take a commit: refused before anything is copied.
	r.x.notWritable[r.plain] = fmt.Errorf("%w: replica_unavailable", ErrUnavailable)
	r.core.resetLog()
	for _, from := range []string{"shoot-a/IMG_1.CR3", "shoot-a"} {
		if _, err := r.promote(from, "x", true, false); !errors.Is(err, ErrUnavailable) || commitsOf(r.core) != "" {
			t.Fatalf("%s into a directory that is not writable: %v %s", from, err, commitsOf(r.core))
		}
	}
	// A plain source of a move must be writable too; a copy only reads it.
	back := TransferRequest{Src: r.picksSide(), Dst: r.rawSide(), From: "pick.CR3", To: "pick.CR3", Move: true}
	if _, err := r.run(back); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("move out of a directory that is not writable: %v", err)
	}
	back.Move = false
	if res, err := r.run(back); err != nil || res.Copied != 1 {
		t.Fatalf("copy out of a directory that is not writable: %+v %v", res, err)
	}
	delete(r.x.notWritable, r.plain)

	// A plain directory whose proof is uncertain is neither read nor written.
	r.core.setAway(8, true)
	r.core.resetLog()
	if _, err := r.promote("shoot-a/IMG_1.CR3", "x.CR3", true, false); !errors.Is(err, ErrUnavailable) || commitsOf(r.core) != "" {
		t.Fatalf("into an unproven directory: %v %s", err, commitsOf(r.core))
	}
	if _, err := r.run(TransferRequest{Src: r.picksSide(), Dst: r.rawSide(), From: "pick.CR3", To: "p2.CR3"}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("out of an unproven directory: %v", err)
	}
}

var errKilled = errors.New("simulated daemon kill")

// killAt stops the run, like a daemon that died, the n-th time it passes point.
func (r *xferRig) killAt(point TransferPoint, n int) {
	seen := 0
	r.tr.Hook = func(p TransferPoint, path string) error {
		if p == point {
			if seen++; seen == n {
				return errKilled
			}
		}
		return nil
	}
}

func TestTransferKilledBetweenCopyAndDeleteLeavesBothAndARetryFinishes(t *testing.T) {
	for _, point := range []TransferPoint{TransferAfterCopy, TransferAfterVerify} {
		for _, overwrite := range []bool{false, true} {
			r := newXferRig(t)
			r.seedShoot()
			r.killAt(point, 1)
			res, err := r.promote("shoot-a/IMG_1.CR3", "pick.CR3", true, overwrite)
			if !errors.Is(err, errKilled) || res == nil || res.Copied != 1 || res.Deleted != 0 {
				t.Fatalf("%s: %+v %v", point, res, err)
			}
			// Both copies exist: never neither.
			r.wantFile(8, "pick.CR3", "raw one")
			r.wantFile(1, "shoot-a/IMG_1.CR3", "raw one")

			// The daemon restarts; the same request is sent again.
			r.reopen()
			r.wire()
			r.core.resetLog()
			res, err = r.promote("shoot-a/IMG_1.CR3", "pick.CR3", true, overwrite)
			if err != nil || res.Copied != 0 || res.AlreadyThere != 1 || res.Deleted != 1 || !res.DestExisted {
				t.Fatalf("%s retry (overwrite %v): %+v %v", point, overwrite, res, err)
			}
			if got := commitsOf(r.core); got != "8 verify pick.CR3 | 1 delete shoot-a/IMG_1.CR3" {
				t.Fatalf("%s retry: the bytes must not be written twice: %s", point, got)
			}
			r.wantFile(8, "pick.CR3", "raw one")
			r.wantGone(1, "shoot-a/IMG_1.CR3")
		}
	}

	// Killed right after the delete: only the destination holds the file, and the retry says
	// that the source is gone.
	r := newXferRig(t)
	r.seedShoot()
	r.killAt(TransferAfterDelete, 1)
	if _, err := r.promote("shoot-a/IMG_1.CR3", "pick.CR3", true, false); !errors.Is(err, errKilled) {
		t.Fatalf("kill after the delete: %v", err)
	}
	r.wantFile(8, "pick.CR3", "raw one")
	r.wantGone(1, "shoot-a/IMG_1.CR3")
	r.wire()
	if _, err := r.promote("shoot-a/IMG_1.CR3", "pick.CR3", true, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("retry after a finished move: %v", err)
	}
}

func TestTransferFolderKilledHalfWayIsFinishedByARetry(t *testing.T) {
	// Kill at every point of every file in turn. Whatever the point, no file is ever missing
	// from both sides, and the same request, sent again, completes the move.
	contents := map[string]string{"IMG_1.CR3": "raw one", "IMG_1.xmp": "sidecar one", "IMG_2.CR3": "raw two",
		"sub/IMG_4.CR3": "raw four", "sub/deep/IMG_3.CR3": "raw three"}
	for _, point := range []TransferPoint{TransferAfterCopy, TransferAfterVerify, TransferAfterDelete} {
		for n := 1; n <= len(contents); n++ {
			r := newXferRig(t)
			r.seedShoot()
			r.killAt(point, n)
			res, err := r.promote("shoot-a", "shoot-a", true, false)
			if !errors.Is(err, errKilled) || res == nil || res.SourceRemoved {
				t.Fatalf("%s #%d: %+v %v", point, n, res, err)
			}
			both := 0
			for rel, want := range contents {
				_, atDst := r.x.read(8, "shoot-a/"+rel)
				_, on1 := r.x.read(1, "shoot-a/"+rel)
				_, on2 := r.x.read(2, "shoot-a/"+rel)
				if !atDst && !on1 && !on2 {
					t.Fatalf("%s #%d: %s is on neither side\n%s", point, n, rel, r.state())
				}
				if atDst {
					r.wantFile(8, "shoot-a/"+rel, want)
					if on1 || on2 {
						both++
					}
				}
			}
			if want := map[TransferPoint]int{TransferAfterCopy: 1, TransferAfterVerify: 1, TransferAfterDelete: 0}[point]; both != want {
				t.Fatalf("%s #%d: %d files on both sides, want %d\n%s", point, n, both, want, r.state())
			}
			// What the result says is what happened: the file the run stopped at is listed as
			// still at the source, unless it had just been transferred completely.
			wantFailed := map[TransferPoint]int{TransferAfterCopy: 1, TransferAfterVerify: 1, TransferAfterDelete: 0}[point]
			if res.Deleted != res.Done()-both || len(res.Failed) != wantFailed || len(res.Remaining) != len(contents)-n {
				t.Fatalf("%s #%d: result %+v (both %d)", point, n, res, both)
			}

			r.reopen()
			r.wire()
			res, err = r.promote("shoot-a", "shoot-a", true, false)
			if err != nil || !res.Complete() || !res.SourceRemoved || !res.DestExisted {
				t.Fatalf("%s #%d retry: %+v %v\n%s", point, n, res, err, r.state())
			}
			if res.Copied+res.AlreadyThere != res.Files || res.Deleted != res.Files {
				t.Fatalf("%s #%d retry counts: %+v", point, n, res)
			}
			for rel, want := range contents {
				r.wantFile(8, "shoot-a/"+rel, want)
			}
			if r.kind("shoot-a") != KindNone || r.files(1) != "root.txt=root file" || r.files(2) != "shoot-b/x.bin=other shoot" {
				t.Fatalf("%s #%d: the source after the retry:\n%s", point, n, r.state())
			}
		}
	}
}

func TestTransferVerificationMismatchNeverDeletesTheSource(t *testing.T) {
	// The core stored other bytes than it was given.
	r := newXferRig(t)
	r.seedShoot()
	r.x.badPut["pick.CR3"] = true
	res, err := r.promote("shoot-a/IMG_1.CR3", "pick.CR3", true, true)
	wantKind(t, "damaged put", err, ErrVerify)
	if st, _, _ := ErrorStatus(err); st != 500 {
		t.Fatalf("ErrVerify maps to %d", st)
	}
	r.wantFile(1, "shoot-a/IMG_1.CR3", "raw one")
	if res.Deleted != 0 || strings.Contains(commitsOf(r.core), "delete") {
		t.Fatalf("the source was deleted: %+v %s", res, commitsOf(r.core))
	}

	// The destination holds the right row but does not read back as it.
	r = newXferRig(t)
	r.seedShoot()
	r.x.rot["pick.CR3"] = true
	res, err = r.promote("shoot-a/IMG_1.CR3", "pick.CR3", true, false)
	wantKind(t, "read-back mismatch", err, ErrVerify)
	r.wantFile(1, "shoot-a/IMG_1.CR3", "raw one")
	if res.Copied != 1 || res.Deleted != 0 || strings.Contains(commitsOf(r.core), "delete") {
		t.Fatalf("the source was deleted: %+v %s", res, commitsOf(r.core))
	}
	// Neither does the retry, which finds the same row already there.
	res, err = r.promote("shoot-a/IMG_1.CR3", "pick.CR3", true, false)
	wantKind(t, "read-back mismatch on the retry", err, ErrVerify)
	r.wantFile(1, "shoot-a/IMG_1.CR3", "raw one")
	if res.AlreadyThere != 1 || res.Deleted != 0 {
		t.Fatalf("retry: %+v", res)
	}

	// In a folder the mismatch stops the run: the file stays, and so does everything after it.
	r = newXferRig(t)
	r.seedShoot()
	r.x.rot["shoot-a/IMG_1.xmp"] = true
	res, err = r.promote("shoot-a", "shoot-a", true, false)
	wantKind(t, "mismatch inside a folder", err, ErrVerify)
	r.wantFile(1, "shoot-a/IMG_1.xmp", "sidecar one")
	if res.SourceRemoved || len(res.Failed) != 1 || res.Failed[0].Path != "shoot-a/IMG_1.xmp" || len(res.Remaining) == 0 {
		t.Fatalf("result: %+v", res)
	}
	for _, p := range res.Remaining {
		rel := strings.TrimPrefix(p, "shoot-a/")
		_, on1 := r.x.read(1, "shoot-a/"+rel)
		_, on2 := r.x.read(2, "shoot-a/"+rel)
		if !on1 && !on2 {
			t.Fatalf("%s is reported as remaining but is gone", p)
		}
	}

	// The source changed between the copy and the delete (a plain directory has no mutex of
	// ours): it is left alone.
	r = newXferRig(t)
	r.x.seed(8, "a.txt", "first version")
	r.tr.Hook = func(p TransferPoint, path string) error {
		if p == TransferAfterVerify {
			r.x.seed(8, "a.txt", "second version")
		}
		return nil
	}
	res, err = r.run(TransferRequest{Src: r.picksSide(), Dst: TransferSide{DirID: r.other}, From: "a.txt", To: "a.txt", Move: true})
	wantKind(t, "source changed", err, ErrConflict)
	r.wantFile(8, "a.txt", "second version")
	r.wantFile(9, "a.txt", "first version")
	if res.Deleted != 0 {
		t.Fatalf("result: %+v", res)
	}
}

func TestTransferFolderPartialFailureReportsWhatStayed(t *testing.T) {
	r := newXferRig(t)
	r.seedShoot()
	// At the destination: one file with other content, one name taken by a folder, and one
	// folder name taken by a file.
	r.x.seed(8, "shoot-a/IMG_1.CR3", "an older pick")
	r.core.mkdir(8, "shoot-a/IMG_2.CR3", 0)
	r.x.seed(8, "shoot-a/sub", "a file where a folder should go")

	res, err := r.promote("shoot-a", "shoot-a", true, false)
	// The error is the first failure in the order of the walk (folders before files).
	wantKind(t, "partial move", err, ErrNotDirectory)
	if res == nil || res.Complete() || res.SourceRemoved || !res.DestExisted {
		t.Fatalf("result: %+v", res)
	}
	failed := map[string]error{}
	for _, f := range res.Failed {
		failed[f.Path] = f.Err
	}
	wantFailed := map[string]error{
		"shoot-a/IMG_1.CR3":          ErrExists,
		"shoot-a/IMG_2.CR3":          ErrIsFolder,
		"shoot-a/sub":                ErrNotDirectory,
		"shoot-a/sub/IMG_4.CR3":      ErrNotDirectory,
		"shoot-a/sub/deep/IMG_3.CR3": ErrNotDirectory,
	}
	if len(failed) != len(wantFailed) {
		t.Fatalf("failed: %+v", res.Failed)
	}
	for p, kind := range wantFailed {
		if !errors.Is(failed[p], kind) {
			t.Fatalf("%s: %v, want %v", p, failed[p], kind)
		}
	}
	// What could go went; what was refused is still at the source and untouched at the
	// destination.
	if res.Files != 5 || res.Copied != 1 || res.Deleted != 1 || len(res.Remaining) != 0 {
		t.Fatalf("counts: %+v", res)
	}
	r.wantFile(8, "shoot-a/IMG_1.xmp", "sidecar one")
	r.wantGone(1, "shoot-a/IMG_1.xmp")
	r.wantFile(8, "shoot-a/IMG_1.CR3", "an older pick")
	r.wantFile(1, "shoot-a/IMG_1.CR3", "raw one")
	r.wantFile(2, "shoot-a/IMG_2.CR3", "raw two")
	r.wantFile(2, "shoot-a/sub/IMG_4.CR3", "raw four")
	r.wantFile(1, "shoot-a/sub/deep/IMG_3.CR3", "raw three")
	if r.kind("shoot-a") != KindFolder || len(r.journal.Ops()) != 0 {
		t.Fatal("the source folder must stay while files are left in it")
	}

	// With overwrite the differing file is replaced; the clashes of kind stay refused.
	res, err = r.promote("shoot-a", "shoot-a", true, true)
	wantKind(t, "second run", err, ErrNotDirectory)
	r.wantFile(8, "shoot-a/IMG_1.CR3", "raw one")
	r.wantGone(1, "shoot-a/IMG_1.CR3")
	if len(res.Failed) != 4 {
		t.Fatalf("second run: %+v", res.Failed)
	}

	// A failure that is not about one path stops the run: the rest is reported as remaining.
	r = newXferRig(t)
	r.seedShoot()
	r.x.failPut["shoot-a/IMG_2.CR3"] = &PlaceError{Kind: ErrNoSpace, Detail: "the destination is full"}
	res, err = r.promote("shoot-a", "shoot-a", true, false)
	wantKind(t, "destination full", err, ErrNoSpace)
	if res.Copied != 2 || res.Deleted != 2 || len(res.Failed) != 1 || res.Failed[0].Path != "shoot-a/IMG_2.CR3" {
		t.Fatalf("stopped run: %+v", res)
	}
	sort.Strings(res.Remaining)
	if got := strings.Join(res.Remaining, " "); got != "shoot-a/sub/IMG_4.CR3 shoot-a/sub/deep/IMG_3.CR3" {
		t.Fatalf("remaining: %s", got)
	}
	r.wantFile(2, "shoot-a/IMG_2.CR3", "raw two")
	r.wantFile(2, "shoot-a/sub/IMG_4.CR3", "raw four")
	r.wantFile(8, "shoot-a/IMG_1.CR3", "raw one")

	// A file over the surface's size limit is skipped and the others go on.
	r = newXferRig(t)
	r.seedShoot()
	r.x.tooBig["shoot-a/IMG_1.CR3"] = true
	res, err = r.promote("shoot-a", "shoot-a", true, false)
	wantKind(t, "one file too large", err, ErrTooLarge)
	if res.Copied != 4 || res.Deleted != 4 || len(res.Failed) != 1 || len(res.Remaining) != 0 {
		t.Fatalf("too large: %+v", res)
	}
	r.wantFile(1, "shoot-a/IMG_1.CR3", "raw one")

	// A request whose client went away stops between two files.
	r = newXferRig(t)
	r.seedShoot()
	ctx, cancel := context.WithCancel(context.Background())
	r.tr.Hook = func(p TransferPoint, path string) error {
		if p == TransferAfterDelete {
			cancel()
		}
		return nil
	}
	unlock := LockPools(r.store, r.pool.ID)
	res, err = r.tr.Run(ctx, TransferRequest{Src: r.rawSide(), Dst: r.picksSide(), From: "shoot-a", To: "shoot-a", Move: true})
	unlock()
	if !errors.Is(err, context.Canceled) || res.Deleted != 1 || len(res.Remaining) != 4 || len(res.Failed) != 0 {
		t.Fatalf("cancelled run: %+v %v", res, err)
	}

	// A folder with more entries than the limit is refused before anything is written.
	r = newXferRig(t)
	r.seedShoot()
	r.tr.MaxNodes = 3
	r.core.resetLog()
	if _, err = r.promote("shoot-a", "shoot-a", true, false); !errors.Is(err, ErrTooLarge) || commitsOf(r.core) != "" {
		t.Fatalf("over the entry limit: %v %s", err, commitsOf(r.core))
	}
}

func TestTransferIntoAPoolGoesThroughPlacement(t *testing.T) {
	r := newXferRig(t)
	r.seedShoot()
	// The plain directory "picks" holds a folder that goes back into the pool.
	r.x.seed(8, "day-1/IMG_7.CR3", "raw seven")
	r.x.seed(8, "day-1/IMG_7.xmp", "sidecar seven")
	r.x.seed(8, "day-1/IMG_8.CR3", "raw eight")
	r.x.seed(8, "IMG_2.xmp", "sidecar two")
	in := func(from, to string, move, overwrite bool) (*TransferResult, error) {
		return r.run(TransferRequest{Src: r.picksSide(), Dst: r.rawSide(), From: from, To: to, Move: move, Overwrite: overwrite})
	}

	// A sidecar lands with its raw file (stem), on member 2.
	if res, err := in("IMG_2.xmp", "shoot-a/IMG_2.xmp", true, false); err != nil || res.Deleted != 1 {
		t.Fatalf("file into the pool: %+v %v", res, err)
	}
	r.wantFile(2, "shoot-a/IMG_2.xmp", "sidecar two")
	r.wantGone(8, "IMG_2.xmp")

	// A new folder starts on one member and its files follow it: one folder, one disk.
	res, err := in("day-1", "day-1", true, false)
	if err != nil || !res.Complete() || res.Copied != 3 || !res.SourceRemoved {
		t.Fatalf("folder into the pool: %+v %v\n%s", res, err, r.state())
	}
	on1, on2 := strings.Count(r.files(1), "day-1/"), strings.Count(r.files(2), "day-1/")
	if on1+on2 != 3 || (on1 != 0 && on2 != 0) {
		t.Fatalf("the folder must be on one member: %d / %d\n%s", on1, on2, r.state())
	}
	if r.files(8) != "" || r.core.member(8).isFolder("day-1") {
		t.Fatalf("the plain source must be empty: %s [%s]", r.files(8), r.core.tree(8))
	}

	// One path, one member: an existing path is replaced where it lives, and a path that lives
	// on a member that is away is never written elsewhere.
	r.x.seed(8, "IMG_1.CR3", "raw one, edited")
	if _, err = in("IMG_1.CR3", "shoot-a/IMG_1.CR3", false, false); !errors.Is(err, ErrExists) {
		t.Fatalf("existing path without overwrite: %v", err)
	}
	if res, err = in("IMG_1.CR3", "shoot-a/IMG_1.CR3", false, true); err != nil || !res.DestExisted {
		t.Fatalf("existing path with overwrite: %+v %v", res, err)
	}
	r.wantFile(1, "shoot-a/IMG_1.CR3", "raw one, edited")
	r.wantGone(2, "shoot-a/IMG_1.CR3")

	r.x.seed(8, "two.CR3", "raw two, edited")
	r.core.setAway(2, true)
	before := r.state()
	if _, err = in("two.CR3", "shoot-a/IMG_2.CR3", true, true); !errors.Is(err, ErrUnavailable) || r.state() != before {
		t.Fatalf("a path on the member that is away: %v\n%s", err, r.state())
	}
	// A folder merged into a destination folder with a part on the member that is away is
	// refused up front.
	r.x.seed(8, "shoot-a/new.CR3", "new")
	if _, err = in("shoot-a", "shoot-a", true, true); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("merge into a folder with a part away: %v", err)
	}
	if _, ok := r.x.read(1, "shoot-a/new.CR3"); ok {
		t.Fatal("nothing may be written into a folder with a part away")
	}
	// A new path still lands on the member that is there.
	if res, err = in("two.CR3", "fresh.CR3", true, false); err != nil || res.Deleted != 1 {
		t.Fatalf("new path with a member away: %+v %v", res, err)
	}
	r.wantFile(1, "fresh.CR3", "raw two, edited")
	r.core.setAway(2, false)

	// A file below a file of another member, and a file onto a folder of another member.
	r.x.seed(8, "c.bin", "c")
	if _, err = in("c.bin", "shoot-b/x.bin/c.bin", false, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("below a file: %v", err)
	}
	if _, err = in("c.bin", "shoot-b", false, true); !errors.Is(err, ErrIsFolder) {
		t.Fatalf("onto a folder: %v", err)
	}
}

func TestTransferBetweenPoolsAndBetweenPlainDirectories(t *testing.T) {
	r := newXferRig(t)
	r.seedShoot()

	// Pool to pool: read from the members of one, placed on the members of the other.
	res, err := r.run(TransferRequest{Src: r.rawSide(), Dst: r.altSide(), From: "shoot-a", To: "shoot-a", Move: true})
	if err != nil || !res.Complete() || res.Copied != 5 || !res.SourceRemoved {
		t.Fatalf("pool to pool: %+v %v\n%s", res, err, r.state())
	}
	if strings.Count(r.files(3)+r.files(4), "shoot-a/") != 5 || r.kind("shoot-a") != KindNone {
		t.Fatalf("pool to pool:\n%s", r.state())
	}
	// Every file is on exactly one member of the destination.
	for _, rel := range []string{"IMG_1.CR3", "IMG_1.xmp", "IMG_2.CR3", "sub/IMG_4.CR3", "sub/deep/IMG_3.CR3"} {
		_, on3 := r.x.read(3, "shoot-a/"+rel)
		_, on4 := r.x.read(4, "shoot-a/"+rel)
		if on3 == on4 {
			t.Fatalf("%s: on member 3 %v, on member 4 %v", rel, on3, on4)
		}
	}

	// Plain to plain, without any pool or engine.
	r.x.seed(8, "a/one.txt", "one")
	r.x.seed(8, "a/b/two.txt", "two")
	tr := &Transfer{IO: r.x}
	res, err = tr.Run(r.ctx(), TransferRequest{Src: r.picksSide(), Dst: TransferSide{DirID: r.other}, From: "a", To: "moved", Move: true})
	if err != nil || !res.Complete() || res.Deleted != 2 || !res.SourceRemoved {
		t.Fatalf("plain to plain: %+v %v\n%s", res, err, r.state())
	}
	if r.files(9) != "moved/b/two.txt=two | moved/one.txt=one" || r.files(8) != "" || r.core.member(8).isFolder("a") {
		t.Fatalf("plain to plain:\n%s", r.state())
	}
	// A pool without an engine is refused.
	if _, err = tr.Run(r.ctx(), TransferRequest{Src: r.rawSide(), Dst: r.picksSide(), From: "root.txt", To: "r.txt"}); err == nil {
		t.Fatal("a pool side needs the engine")
	}
}

func TestTransferPassesTheWriteGateOfEveryPoolItWritesTo(t *testing.T) {
	r := newXferRig(t)
	r.seedShoot()
	r.x.seed(8, "p.CR3", "a pick")
	// A folder rename of "raw" is half applied: member 2 has not taken its step.
	r.core.member(2).failAlways["folder-rename"] = errFakeBroken
	if _, err := r.moveFolder("shoot-a", "shoot-z", FolderMove{}); err == nil {
		t.Fatal("the rename should have stayed half applied")
	}
	if !r.journal.Blocking(r.pool.ID) {
		t.Fatal("test setup: the rename must block writes")
	}
	// Into the pool, and a move out of it, are writes: refused. A copy out of it is a read.
	if _, err := r.run(TransferRequest{Src: r.picksSide(), Dst: r.rawSide(), From: "p.CR3", To: "p.CR3"}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("copy into a pool with a half-applied rename: %v", err)
	}
	if _, err := r.promote("root.txt", "root.txt", true, false); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("move out of a pool with a half-applied rename: %v", err)
	}
	if res, err := r.promote("root.txt", "root.txt", false, false); err != nil || res.Copied != 1 {
		t.Fatalf("copy out of a pool with a half-applied rename: %+v %v", res, err)
	}
	// Another pool is not held up.
	if res, err := r.run(TransferRequest{Src: r.picksSide(), Dst: r.altSide(), From: "p.CR3", To: "p.CR3", Move: true}); err != nil || res.Deleted != 1 {
		t.Fatalf("into another pool: %+v %v", res, err)
	}

	// A member that still owes a delete takes no part in a folder move.
	r2 := newXferRig(t)
	r2.seedShoot()
	r2.core.setAway(2, true)
	if _, err := r2.deleteFolder("shoot-b"); err != nil {
		t.Fatal(err)
	}
	r2.core.setAway(2, false)
	r2.core.member(2).failAlways["folder-delete"] = errFakeBroken
	if _, err := r2.promote("shoot-a", "shoot-a", true, false); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("folder move with a holder that owes a step: %v", err)
	}
	// What the pending delete hides is not there for a transfer either.
	if _, err := r2.promote("shoot-b/x.bin", "x.bin", false, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a file behind a hide filter: %v", err)
	}
}

// recLocks records the order in which pool mutexes are taken.
type recLocks struct {
	Locks
	mu    sync.Mutex
	order []string
}

func (l *recLocks) Lock(id string) func() {
	l.mu.Lock()
	l.order = append(l.order, id)
	l.mu.Unlock()
	return l.Locks.Lock(id)
}

func TestLockPoolsUsesAFixedOrder(t *testing.T) {
	a, b := testID(0xa), testID(0xb)
	l := &recLocks{}
	LockPools(l, b, "", a, b)()
	LockPools(l, a, b)()
	if got := strings.Join(l.order, " "); got != a+" "+b+" "+a+" "+b {
		t.Fatalf("lock order: %s", got)
	}
	LockPools(l)() // nothing to lock

	// Two transfers between the same two pools in opposite directions do not wait for each
	// other for ever.
	r := newXferRig(t)
	for i := 0; i < 20; i++ {
		r.x.seed(1, fmt.Sprintf("a/%d.bin", i), fmt.Sprintf("a%d", i))
		r.x.seed(3, fmt.Sprintf("b/%d.bin", i), fmt.Sprintf("b%d", i))
	}
	done := make(chan error, 2)
	go func() {
		_, err := r.run(TransferRequest{Src: r.rawSide(), Dst: r.altSide(), From: "a", To: "a", Move: true})
		done <- err
	}()
	go func() {
		_, err := r.run(TransferRequest{Src: r.altSide(), Dst: r.rawSide(), From: "b", To: "b", Move: true})
		done <- err
	}()
	for i := 0; i < 2; i++ {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("crossing transfers: %v", err)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("two crossing transfers are stuck")
		}
	}
	if strings.Count(r.files(3)+r.files(4), "a/") != 20 || strings.Count(r.files(1)+r.files(2), "b/") != 20 {
		t.Fatalf("after the crossing transfers:\n%s", r.state())
	}
}

// A pool whose one-path-one-member rule is broken (possible only with okdiskctl by hand): member
// 1 holds a folder where member 2 holds a file. The merged listing shows the folder, so the file
// is not transferred. The move must then leave the source folder alone instead of deleting it on
// every member, which would take that file along.
func TestTransferNeverDeletesAFileTheListingDidNotShow(t *testing.T) {
	r := newXferRig(t)
	r.x.seed(1, "shoot/x/inner.CR3", "inner")
	r.x.seed(1, "shoot/a.CR3", "a")
	r.x.seed(2, "shoot/x", "a file where member 1 has a folder")

	res, err := r.promote("shoot", "shoot", true, false)
	if err != nil || !res.Complete() || res.Copied != 2 || res.Deleted != 2 {
		t.Fatalf("move: %+v %v", res, err)
	}
	if res.SourceRemoved || !errors.Is(res.SourceLeft, ErrConflict) {
		t.Fatalf("the source folder must be left, with the reason: removed %v, left %v", res.SourceRemoved, res.SourceLeft)
	}
	var pe *PlaceError
	if !errors.As(res.SourceLeft, &pe) || pe.Path != "shoot/x" || pe.Seq != 2 {
		t.Fatalf("the reason must name the file and its member: %+v", res.SourceLeft)
	}
	r.wantFile(2, "shoot/x", "a file where member 1 has a folder")
	if strings.Contains(commitsOf(r.core), "folder-delete") || len(r.journal.Ops()) != 0 {
		t.Fatalf("nothing may be deleted at the source: %s", commitsOf(r.core))
	}
	r.wantFile(8, "shoot/a.CR3", "a")
	r.wantFile(8, "shoot/x/inner.CR3", "inner")

	// A member holding part of the folder that goes away at the very end cannot be looked
	// through: the folder stays as well.
	r2 := newXferRig(t)
	r2.seedShoot()
	r2.tr.Hook = func(p TransferPoint, path string) error {
		if p == TransferAfterDelete && path == "shoot-b/x.bin" {
			r2.core.setAway(2, true) // the member that held the file and still holds the folder
		}
		return nil
	}
	res, err = r2.promote("shoot-b", "shoot-b", true, false)
	if err != nil || !res.Complete() || res.Deleted != 1 || res.SourceRemoved || !errors.Is(res.SourceLeft, ErrUnavailable) {
		t.Fatalf("a member away at the end: %+v %v (left: %v)", res, err, res.SourceLeft)
	}
	r2.wantFile(8, "shoot-b/x.bin", "other shoot")
	// Sent again with the member back, the emptied folder goes.
	r2.core.setAway(2, false)
	r2.tr.Hook = nil
	if res, err = r2.promote("shoot-b", "shoot-b", true, false); err != nil || res.Files != 0 || !res.SourceRemoved || res.SourceLeft != nil {
		t.Fatalf("second run: %+v %v", res, err)
	}

	// What a pending delete hides on a member does not keep the folder: it is going away anyway.
	r3 := newXferRig(t)
	r3.seedShoot()
	r3.core.setAway(2, true)
	if _, err := r3.deleteFolder("shoot-b"); err != nil { // stays pending on member 2, hidden
		t.Fatal(err)
	}
	r3.x.seed(1, "shoot-b/new.CR3", "new after the delete")
	res, err = r3.promote("shoot-b", "shoot-b", true, false)
	if err != nil || res.Copied != 1 || !res.SourceRemoved || res.SourceLeft != nil {
		t.Fatalf("a folder with a hidden part: %+v %v (left: %v)", res, err, res.SourceLeft)
	}
	r3.wantFile(8, "shoot-b/new.CR3", "new after the delete")
}

// Two moves of the same bytes between two plain directories, in opposite directions and at the
// same time. Each finds its file "already there". Without a common mutex both would verify and
// both would delete their source, and the file would be live in neither directory.
func TestTransferOppositeMovesOfTheSameBytesKeepOneCopy(t *testing.T) {
	for i := 0; i < 50; i++ {
		r := newXferRig(t)
		r.x.seed(8, "f.bin", "the same bytes")
		r.x.seed(9, "f.bin", "the same bytes")
		a, b := TransferSide{DirID: r.plain}, TransferSide{DirID: r.other}
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for j, req := range []TransferRequest{
			{Src: a, Dst: b, From: "f.bin", To: "f.bin", Move: true},
			{Src: b, Dst: a, From: "f.bin", To: "f.bin", Move: true},
		} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[j] = r.run(req)
			}()
		}
		wg.Wait()
		_, on8 := r.x.read(8, "f.bin")
		_, on9 := r.x.read(9, "f.bin")
		if on8 == on9 {
			t.Fatalf("round %d: the file is live in directory 8: %v, in directory 9: %v (%v)", i, on8, on9, errs)
		}
		if errs[0] != nil || errs[1] != nil {
			t.Fatalf("round %d: %v", i, errs)
		}
	}
}

func TestTransferReportsEveryPathThatArrived(t *testing.T) {
	r := newXferRig(t)
	r.seedShoot()
	r.x.seed(8, "shoot-a/IMG_1.CR3", "another photo") // refused without overwrite
	var got []string
	r.tr.OnTransferred = func(from, to string, folder bool) {
		kind := "file"
		if folder {
			kind = "folder"
		}
		got = append(got, kind+" "+from+" -> "+to)
	}
	res, err := r.promote("shoot-a", "shoot-a", true, false)
	wantKind(t, "partial move", err, ErrExists)
	sort.Strings(got)
	want := []string{
		"file shoot-a/IMG_1.xmp -> shoot-a/IMG_1.xmp", "file shoot-a/IMG_2.CR3 -> shoot-a/IMG_2.CR3",
		"file shoot-a/sub/IMG_4.CR3 -> shoot-a/sub/IMG_4.CR3", "file shoot-a/sub/deep/IMG_3.CR3 -> shoot-a/sub/deep/IMG_3.CR3",
		"folder shoot-a -> shoot-a", "folder shoot-a/empty -> shoot-a/empty", "folder shoot-a/sub -> shoot-a/sub", "folder shoot-a/sub/deep -> shoot-a/sub/deep",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") || res.Deleted != 4 {
		t.Fatalf("paths reported as arrived:\n got %v\nwant %v", got, want)
	}
}

// Only a live pool takes part in a transfer, and a live pool with a member that a restore has
// not brought back from the bin yet is read-only (plan §3.7, Phase 4).
func TestTransferOnlyTakesLivePoolsThatAreWhole(t *testing.T) {
	// with returns the pool "raw" as the registry would hold it in another state.
	with := func(r *xferRig, change func(p *Pool)) TransferSide {
		p := *r.pool
		p.Members = append([]Member(nil), r.pool.Members...)
		change(&p)
		return TransferSide{Pool: &p}
	}
	for _, state := range []PoolState{StateDeleted, StatePurging, StateNeedsReview} {
		r := newXferRig(t)
		r.seedShoot()
		r.x.seed(8, "p.CR3", "a pick")
		raw := with(r, func(p *Pool) { p.State = state })
		before := r.state()
		for name, req := range map[string]TransferRequest{
			"move out of it":        {Src: raw, Dst: r.picksSide(), From: "root.txt", To: "root.txt", Move: true},
			"copy out of it":        {Src: raw, Dst: r.picksSide(), From: "root.txt", To: "root.txt"},
			"folder copy out of it": {Src: raw, Dst: r.picksSide(), From: "shoot-a", To: "shoot-a"},
			"copy into it":          {Src: r.picksSide(), Dst: raw, From: "p.CR3", To: "p.CR3"},
			"move into it":          {Src: r.picksSide(), Dst: raw, From: "p.CR3", To: "p.CR3", Move: true, Overwrite: true},
			"from another pool":     {Src: r.altSide(), Dst: raw, From: "p.CR3", To: "p.CR3"},
		} {
			if res, err := r.run(req); !errors.Is(err, ErrNotFound) || res != nil {
				t.Fatalf("%s pool, %s: %+v %v, want ErrNotFound", state, name, res, err)
			}
		}
		if after := r.state(); after != before {
			t.Fatalf("%s pool: a refused transfer changed something:\n%s\n--\n%s", state, before, after)
		}
		if c := commitsOf(r.core); c != "" {
			t.Fatalf("%s pool: commits were made: %s", state, c)
		}
	}

	// Restored, but member 2 is still in the bin: served without it, and no write is taken.
	r := newXferRig(t)
	r.seedShoot()
	r.x.seed(8, "p.CR3", "a pick")
	raw := with(r, func(p *Pool) { p.Members[1].TrashID = testID(0x7e) })
	before := r.state()
	for name, req := range map[string]TransferRequest{
		// As a destination: a new file could take a path that is live on the member in the bin.
		"copy into it": {Src: r.picksSide(), Dst: raw, From: "p.CR3", To: "p.CR3"},
		"move into it": {Src: r.picksSide(), Dst: raw, From: "p.CR3", To: "p.CR3", Move: true},
		// As the source of a move: the delete at the source is a write.
		"move out of it":        {Src: raw, Dst: r.picksSide(), From: "root.txt", To: "root.txt", Move: true},
		"folder move out of it": {Src: raw, Dst: r.picksSide(), From: "shoot-a", To: "shoot-a", Move: true},
		// A folder copy would silently leave out what the member in the bin holds.
		"folder copy out of it": {Src: raw, Dst: r.picksSide(), From: "shoot-a", To: "shoot-a"},
		"shallow folder copy":   {Src: raw, Dst: r.picksSide(), From: "shoot-a", To: "shoot-a", Shallow: true},
	} {
		res, err := r.run(req)
		if !errors.Is(err, ErrUnavailable) || res != nil {
			t.Fatalf("member in the bin, %s: %+v %v, want ErrUnavailable", name, res, err)
		}
		if st, retry, ok := ErrorStatus(err); !ok || st != 503 || retry != RetryAfterSeconds {
			t.Fatalf("member in the bin, %s: status %d retry %d", name, st, retry)
		}
	}
	// A file on the member in the bin is not there, like for a read.
	if _, err := r.run(TransferRequest{Src: raw, Dst: r.picksSide(), From: "shoot-a/IMG_2.CR3", To: "IMG_2.CR3"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("copy of a file on the member in the bin: %v, want ErrNotFound", err)
	}
	if after := r.state(); after != before {
		t.Fatalf("a refused transfer changed something:\n%s\n--\n%s", before, after)
	}
	// A file on a member that is there is copied, like it is read; the source stays.
	res, err := r.run(TransferRequest{Src: raw, Dst: r.picksSide(), From: "root.txt", To: "root.txt"})
	if err != nil || res.Copied != 1 || res.Deleted != 0 {
		t.Fatalf("copy of a file on the member that is there: %+v %v", res, err)
	}
	r.wantFile(8, "root.txt", "root file")
	r.wantFile(1, "root.txt", "root file")
	// The other pool is not held up, and once the member is back the pool is whole again.
	if res, err := r.run(TransferRequest{Src: r.picksSide(), Dst: r.altSide(), From: "p.CR3", To: "p.CR3"}); err != nil || res.Copied != 1 {
		t.Fatalf("into another pool: %+v %v", res, err)
	}
	if res, err := r.promote("shoot-a", "shoot-a", true, false); err != nil || !res.Complete() {
		t.Fatalf("folder move once the member is back: %+v %v", res, err)
	}
}
