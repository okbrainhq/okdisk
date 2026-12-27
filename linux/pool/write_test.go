package pool

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func wantKind(t *testing.T, name string, err error, kind error) *PlaceError {
	t.Helper()
	if kind == nil {
		if err != nil {
			t.Fatalf("%s: unexpected error %v", name, err)
		}
		return nil
	}
	if !errors.Is(err, kind) {
		t.Fatalf("%s: error %v, want %v", name, err, kind)
	}
	var pe *PlaceError
	if !errors.As(err, &pe) {
		t.Fatalf("%s: error %T is not a *PlaceError", name, err)
	}
	return pe
}

func TestResolveFile(t *testing.T) {
	s := Settings{ReserveBytes: reserve}
	cases := []struct {
		name    string
		facts   Facts
		want    int // seq, 0 = error
		wantErr error
	}{
		{"on member 2", factsOf(fact(1, 10), fact(2, 10, fileHere)), 2, nil},
		{"nothing there", factsOf(fact(1, 10), fact(2, 10)), 0, ErrNotFound},
		{"nothing there, one member away", factsOf(fact(1, 10), fact(2, 10, offline)), 0, ErrNotFound},
		{"a folder", factsOf(fact(1, 10, folderHere), fact(2, 10)), 0, ErrIsFolder},
		{"on an offline member", factsOf(fact(1, 10), fact(2, 10, fileHere, offline)), 0, ErrUnavailable},
		{"on a read-only store", factsOf(fact(1, 10), fact(2, 10, fileHere, readOnly)), 0, ErrUnavailable},
		{"store went away after the proof", factsOf(fact(1, 10, fileHere, storeOffline), fact(2, 10)), 0, ErrUnavailable},
		{"a full disk does not stop a change in place", factsOf(fact(1, 0, fileHere), fact(2, 10)), 1, nil},
		{"duplicate (broken invariant): lowest seq", factsOf(fact(1, 10, fileHere), fact(2, 10, fileHere)), 1, nil},
		{"file on 1, folder on 2 (broken invariant): lowest seq decides", factsOf(fact(1, 10, fileHere), fact(2, 10, folderHere)), 1, nil},
		{"a member failed its proof", factsOf(fact(1, 10, fileHere), fact(2, 10, hardError("corrupt"))), 0, ErrMemberFailed},
		{"a member has no facts", factsOf(fact(1, 10, fileHere)), 0, ErrMemberFailed},
	}
	for _, tc := range cases {
		got, err := ResolveFile(s, "a/b.txt", mems(1, 2), tc.facts)
		wantKind(t, tc.name, err, tc.wantErr)
		if tc.wantErr == nil && (got.Member.Seq != tc.want || got.File.Size != 10) {
			t.Fatalf("%s: got member %d %+v, want member %d", tc.name, got.Member.Seq, got.File, tc.want)
		}
	}

	// CheckRoom: the new version must fit above the reserve on the member holding the file.
	target, err := ResolveFile(s, "a/b.txt", mems(1, 2), factsOf(fact(1, 3, fileHere), fact(2, 100)))
	if err != nil {
		t.Fatal(err)
	}
	if err := target.CheckRoom("a/b.txt", 2*gib); err != nil {
		t.Fatalf("2 GiB fit into 3 GiB with a 1 GiB reserve: %v", err)
	}
	pe := wantKind(t, "no room", target.CheckRoom("a/b.txt", 2*gib+1), ErrNoSpace)
	if pe.Seq != 1 || pe.DirID != dirOf(1) {
		t.Fatalf("the error must name the member holding the file: %+v", pe)
	}
}

func TestResolveFolder(t *testing.T) {
	cases := []struct {
		name    string
		path    string
		facts   Facts
		want    int
		wantErr error
	}{
		{"implied everywhere: lowest seq", "a", factsOf(fact(1, 10, folderHere), fact(2, 10, folderHere)), 1, nil},
		{"explicit on member 2 wins over implied on member 1", "a", factsOf(fact(1, 10, folderHere), fact(2, 10, explicitFolderHere(5))), 2, nil},
		{"explicit on both: lowest seq", "a", factsOf(fact(1, 10, explicitFolderHere(5)), fact(2, 10, explicitFolderHere(5))), 1, nil},
		{"only on member 2", "a", factsOf(fact(1, 10), fact(2, 10, folderHere)), 2, nil},
		{"nothing there", "a", factsOf(fact(1, 10), fact(2, 10)), 0, ErrNotFound},
		{"a file", "a", factsOf(fact(1, 10, fileHere), fact(2, 10)), 0, ErrNotFound},
		{"the pool root has no attributes", "", factsOf(fact(1, 10, folderHere), fact(2, 10, folderHere)), 0, ErrNotFound},
		{"the explicit holder is away: never the implied one instead", "a", factsOf(fact(1, 10, folderHere), fact(2, 10, explicitFolderHere(5), offline)), 0, ErrUnavailable},
		{"a member failed its proof", "a", factsOf(fact(1, 10, folderHere), fact(2, 10, hardError("conflict"))), 0, ErrMemberFailed},
	}
	for _, tc := range cases {
		got, err := ResolveFolder(tc.path, mems(1, 2), tc.facts)
		wantKind(t, tc.name, err, tc.wantErr)
		if tc.wantErr == nil && got.Seq != tc.want {
			t.Fatalf("%s: got member %d, want %d", tc.name, got.Seq, tc.want)
		}
	}
}

func TestPlanMove(t *testing.T) {
	type tc struct {
		name       string
		src, dst   Facts
		overwrite  bool
		want       int
		destExists bool
		folder     bool // the source is a folder: nothing else is decided
		replace    int  // seq of the other member whose file at the destination is binned first
		wantErr    error
		wantClash  Clash
		errSeq     int
	}
	none := factsOf(fact(1, 10), fact(2, 10))
	onOne := factsOf(fact(1, 10, fileHere), fact(2, 10))
	cases := []tc{
		{name: "plain rename", src: onOne, dst: none, overwrite: true, want: 1},
		{name: "source on member 2 stays on member 2", src: factsOf(fact(1, 10), fact(2, 10, fileHere)), dst: none, overwrite: true, want: 2},
		{name: "a full disk does not stop a rename", src: factsOf(fact(1, 0, fileHere), fact(2, 10)), dst: none, overwrite: true, want: 1},
		{name: "missing source", src: none, dst: none, overwrite: true, wantErr: ErrNotFound},
		{name: "a folder source is left to the journal", src: factsOf(fact(1, 10, folderHere), fact(2, 10)), dst: none, overwrite: true, want: 1, folder: true},
		{name: "a folder source on an offline member is still only reported", src: factsOf(fact(1, 10), fact(2, 10, folderHere, offline)), dst: none, overwrite: true, want: 2, folder: true},
		{name: "source on an offline member", src: factsOf(fact(1, 10, fileHere, offline), fact(2, 10)), dst: none, overwrite: true, wantErr: ErrUnavailable, errSeq: 1},
		{name: "destination file on the same member is replaced", src: onOne, dst: onOne, overwrite: true, want: 1, destExists: true},
		{name: "destination file on the same member, no overwrite", src: onOne, dst: onOne, wantErr: ErrExists, wantClash: ClashFileAtPath, errSeq: 1},
		{name: "destination file on another member is replaced through the journal", src: onOne, dst: factsOf(fact(1, 10), fact(2, 10, fileHere)), overwrite: true,
			want: 1, replace: 2},
		{name: "destination file on another member, no overwrite", src: onOne, dst: factsOf(fact(1, 10), fact(2, 10, fileHere)),
			wantErr: ErrExists, wantClash: ClashFileAtPath, errSeq: 2},
		{name: "destination file on an offline member", src: onOne, dst: factsOf(fact(1, 10), fact(2, 10, fileHere, offline)), overwrite: true,
			wantErr: ErrUnavailable, wantClash: ClashFileAtPath, errSeq: 2},
		{name: "destination duplicated on both members (broken invariant)", src: onOne, dst: factsOf(fact(1, 10, fileHere), fact(2, 10, fileHere)), overwrite: true,
			want: 1, destExists: true, replace: 2},
		{name: "destination is a folder", src: onOne, dst: factsOf(fact(1, 10), fact(2, 10, folderHere)), overwrite: true,
			wantErr: ErrIsFolder, wantClash: ClashFolderAtPath, errSeq: 2},
		{name: "destination is a folder, no overwrite", src: onOne, dst: factsOf(fact(1, 10), fact(2, 10, folderHere)),
			wantErr: ErrExists, wantClash: ClashFolderAtPath, errSeq: 2},
		{name: "destination is a folder on an offline member", src: onOne, dst: factsOf(fact(1, 10), fact(2, 10, folderHere, offline)), overwrite: true,
			wantErr: ErrIsFolder, wantClash: ClashFolderAtPath, errSeq: 2},
		{name: "a parent of the destination is a file", src: onOne, dst: factsOf(fact(1, 10), fact(2, 10, fileAbove)), overwrite: true,
			wantErr: ErrConflict, wantClash: ClashFileAtAncestor, errSeq: 2},
		{name: "a parent of the destination is a file on an offline member", src: onOne, dst: factsOf(fact(1, 10), fact(2, 10, fileAbove, offline)), overwrite: true,
			wantErr: ErrConflict, wantClash: ClashFileAtAncestor, errSeq: 2},
		{name: "a member failed its proof at the destination", src: onOne, dst: factsOf(fact(1, 10), fact(2, 10, hardError("corrupt"))), overwrite: true,
			wantErr: ErrMemberFailed},
	}
	for _, c := range cases {
		plan, err := PlanMove("a/src.bin", "b/dst.bin", mems(1, 2), c.src, c.dst, c.overwrite)
		pe := wantKind(t, c.name, err, c.wantErr)
		if c.wantErr != nil {
			if c.wantClash != "" && pe.Clash != c.wantClash {
				t.Fatalf("%s: clash %q, want %q", c.name, pe.Clash, c.wantClash)
			}
			if c.errSeq != 0 && pe.Seq != c.errSeq {
				t.Fatalf("%s: error names member %d, want %d", c.name, pe.Seq, c.errSeq)
			}
			continue
		}
		if c.folder {
			if !plan.Folder || plan.Member.Seq != c.want || plan.Replace != nil {
				t.Fatalf("%s: plan %+v, want a folder plan on member %d", c.name, plan, c.want)
			}
			continue
		}
		replaced := 0
		if plan.Replace != nil {
			replaced = plan.Replace.Seq
		}
		if plan.Folder || plan.Member.Seq != c.want || plan.DestExists != c.destExists || plan.Source.Size != 10 || replaced != c.replace {
			t.Fatalf("%s: plan %+v, want member %d destExists %v replace %d", c.name, plan, c.want, c.destExists, c.replace)
		}
	}
	if _, err := PlanMove("a/src.bin", "b//dst", mems(1, 2), onOne, none, true); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("invalid destination: %v", err)
	}
}

func TestParentOf(t *testing.T) {
	m1, m2 := mem(1), mem(2)
	// A path in the pool root always has its parent, and no facts are needed.
	if st, err := ParentOf("x.bin", m2, mems(1, 2), Facts{}); err != nil || !st.InPool || !st.OnMember || st.NeedsCreate() || st.Path != "" {
		t.Fatalf("root-level path: %+v %v", st, err)
	}
	cases := []struct {
		name             string
		member           Member
		facts            Facts
		inPool, onMember bool
		needsCreate      bool
		wantErr          error
	}{
		{"on the member", m1, factsOf(fact(1, 10, folderHere), fact(2, 10)), true, true, false, nil},
		{"on the other member only", m1, factsOf(fact(1, 10), fact(2, 10, folderHere)), true, false, true, nil},
		{"on an offline member only: still exists in the pool", m1, factsOf(fact(1, 10), fact(2, 10, folderHere, offline)), true, false, true, nil},
		{"on both", m2, factsOf(fact(1, 10, folderHere), fact(2, 10, explicitFolderHere(5))), true, true, false, nil},
		{"nowhere", m1, factsOf(fact(1, 10), fact(2, 10)), false, false, false, nil},
		{"the parent is a file: not a folder anywhere", m1, factsOf(fact(1, 10), fact(2, 10, fileHere)), false, false, false, nil},
		{"a member failed its proof", m1, factsOf(fact(1, 10, folderHere), fact(2, 10, hardError("corrupt"))), false, false, false, ErrMemberFailed},
	}
	for _, tc := range cases {
		st, err := ParentOf("a/b/x.bin", tc.member, mems(1, 2), tc.facts)
		wantKind(t, tc.name, err, tc.wantErr)
		if tc.wantErr != nil {
			continue
		}
		if st.Path != "a/b" || st.InPool != tc.inPool || st.OnMember != tc.onMember || st.NeedsCreate() != tc.needsCreate {
			t.Fatalf("%s: %+v", tc.name, st)
		}
	}
}

func TestPlaceReportsTheExistingFileAndClash(t *testing.T) {
	s := Settings{ReserveBytes: reserve}
	pl, err := Place(s, "a/b.txt", 1, mems(1, 2), factsOf(fact(1, 10), fact(2, 10, fileHere)))
	if err != nil || !pl.Existing() || pl.Member.Seq != 2 || pl.File == nil || pl.File.Size != 10 {
		t.Fatalf("existing file: %+v %v", pl, err)
	}
	pl, err = Place(s, "a/b.txt", 1, mems(1, 2), factsOf(fact(1, 10), fact(2, 10)))
	if err != nil || pl.Existing() || pl.File != nil {
		t.Fatalf("new file: %+v %v", pl, err)
	}
	for _, tc := range []struct {
		name  string
		facts Facts
		kind  error
		clash Clash
	}{
		{"folder at the path", factsOf(fact(1, 10, folderHere), fact(2, 10)), ErrConflict, ClashFolderAtPath},
		{"file above the path", factsOf(fact(1, 10), fact(2, 10, fileAbove)), ErrConflict, ClashFileAtAncestor},
		{"existing file, member full", factsOf(fact(1, 10), fact(2, 1, fileHere)), ErrNoSpace, ClashFileAtPath},
		{"existing file, member away", factsOf(fact(1, 10), fact(2, 10, fileHere, offline)), ErrUnavailable, ClashFileAtPath},
		{"new file, every member full", factsOf(fact(1, 1), fact(2, 1)), ErrNoSpace, ClashNone},
	} {
		_, err := Place(s, "a/b.txt", 1, mems(1, 2), tc.facts)
		if pe := wantKind(t, tc.name, err, tc.kind); pe.Clash != tc.clash {
			t.Fatalf("%s: clash %q, want %q", tc.name, pe.Clash, tc.clash)
		}
	}
	_, err = PlaceFolder(s, "a/b", mems(1, 2), factsOf(fact(1, 10), fact(2, 10, fileHere, offline)))
	if pe := wantKind(t, "folder over a file", err, ErrExists); pe.Clash != ClashFileAtPath {
		t.Fatalf("folder over a file: clash %q", pe.Clash)
	}
	_, err = PlaceFolder(s, "a/b", mems(1, 2), factsOf(fact(1, 10), fact(2, 10, folderHere, offline)))
	if pe := wantKind(t, "folder over a folder", err, ErrExists); pe.Clash != ClashFolderAtPath {
		t.Fatalf("folder over a folder: clash %q", pe.Clash)
	}
}

// With group_depth > 0 the placement group can be an ancestor of the parent folder. Files under
// the group then say nothing about the parent itself.
func TestPlaceParentHintNeedsTheGroupToBeTheParent(t *testing.T) {
	facts := factsOf(fact(1, 10, group(5)), fact(2, 10))
	deep := Settings{GroupDepth: 1, ReserveBytes: reserve}
	if pl, err := Place(deep, "shoot/raw/IMG_1.CR3", 1, mems(1, 2), facts); err != nil || pl.Member.Seq != 1 || pl.ParentOnMember {
		t.Fatalf("group is an ancestor of the parent: %+v %v", pl, err)
	}
	if pl, err := Place(deep, "shoot/IMG_1.CR3", 1, mems(1, 2), facts); err != nil || !pl.ParentOnMember {
		t.Fatalf("group is the parent: %+v %v", pl, err)
	}
	// With group_depth 0 the group facts do not choose the member, but they still say whether
	// the member that free space chose holds the parent.
	flat := Settings{ReserveBytes: reserve}
	if pl, err := Place(flat, "shoot/raw/IMG_1.CR3", 1, mems(1, 2), factsOf(fact(1, 20, group(5)), fact(2, 10))); err != nil || pl.Member.Seq != 1 || !pl.ParentOnMember {
		t.Fatalf("group_depth 0, files of the parent there: %+v %v", pl, err)
	}
	if pl, err := Place(flat, "shoot/raw/IMG_1.CR3", 1, mems(1, 2), factsOf(fact(1, 20, explicit), fact(2, 10))); err != nil || pl.Member.Seq != 1 || !pl.ParentOnMember {
		t.Fatalf("explicit parent folder there: %+v %v", pl, err)
	}
	if pl, err := Place(flat, "shoot/raw/IMG_1.CR3", 1, mems(1, 2), factsOf(fact(1, 10, group(5), explicit), fact(2, 20))); err != nil || pl.Member.Seq != 2 || pl.ParentOnMember {
		t.Fatalf("the parent is on the other member: %+v %v", pl, err)
	}
	if pl, err := Place(flat, "shoot/raw/IMG_1.CR3", 1, mems(1, 2), factsOf(fact(1, 10), fact(2, 20))); err != nil || pl.Member.Seq != 2 || pl.ParentOnMember {
		t.Fatalf("new folder: %+v %v", pl, err)
	}
}

func TestWriteErrorStatusAndCodes(t *testing.T) {
	for _, tc := range []struct {
		kind   error
		status int
		code   string
	}{
		{ErrIsFolder, 409, "is_directory"},
		{ErrNotEmpty, 409, "not_empty"},
		{ErrNotDirectory, 409, "not_directory"},
	} {
		err := &PlaceError{Kind: tc.kind, Path: "x"}
		status, retry, ok := ErrorStatus(err)
		if !ok || status != tc.status || retry != 0 || err.Code() != tc.code {
			t.Fatalf("%v: %d %d %v %q", tc.kind, status, retry, ok, err.Code())
		}
	}
}

// fakeIndex answers probes from a fixed set of live files and explicit folders per member, the
// way the bridge would, so the planner is exercised end to end without a core.
type fakeIndex struct {
	files   map[int]map[string]bool
	folders map[int]map[string]bool
	avail   map[int]int64
	away    map[int]bool
	probes  int
	last    []ProbeArgs
}

func (ix *fakeIndex) probe(req ProbeRequest) (Facts, error) {
	ix.probes++
	ix.last = append(ix.last, req.Args)
	var out Facts
	for _, id := range req.MemberIDs {
		seq := 0
		for s := 1; s <= 4; s++ {
			if dirOf(s) == id {
				seq = s
			}
		}
		f := MemberFacts{DirID: id, Proven: true, Online: true, Writable: true, AvailableBytes: ix.avail[seq], KindAtPath: KindNone}
		if ix.away[seq] {
			f.Proven, f.Unavailable, f.Online, f.Writable, f.AvailableBytes = false, true, false, false, 0
		}
		path := req.Args.RelPath
		isFolder := func(p string) bool {
			if ix.folders[seq][p] {
				return true
			}
			for file := range ix.files[seq] {
				if len(file) > len(p) && file[:len(p)+1] == p+"/" {
					return true
				}
			}
			for folder := range ix.folders[seq] {
				if len(folder) > len(p) && folder[:len(p)+1] == p+"/" {
					return true
				}
			}
			return false
		}
		switch {
		case ix.files[seq][path]:
			f.KindAtPath = KindFile
			f.File = &FileMeta{Size: 7, SHA256: "s", Generation: 1}
		case path == "" || isFolder(path):
			f.KindAtPath = KindFolder
			f.Folder = &FolderMeta{Explicit: ix.folders[seq][path]}
		}
		for i := 0; i < len(path); i++ {
			if path[i] == '/' && ix.files[seq][path[:i]] {
				f.FileAtAncestor = true
			}
		}
		for file := range ix.files[seq] {
			if req.Args.HasStem && file != path && req.Args.Stem.Matches(file) {
				f.StemFiles++
			}
			if req.Args.HasGroup && req.Args.Group.Contains(file) {
				f.GroupFiles++
			}
		}
		if req.Args.HasGroup {
			f.ExplicitGroupFolder = ix.folders[seq][req.Args.GroupPrefix]
		}
		out.Members = append(out.Members, f)
	}
	return out, nil
}

func newFakePool(t *testing.T, ix *fakeIndex) Planner {
	t.Helper()
	p, err := NewPool(testID(0xa), "raw", 1, Settings{ReserveBytes: reserve})
	if err != nil {
		t.Fatal(err)
	}
	for seq := 1; seq <= 2; seq++ {
		if _, err := p.TakeSeq(); err != nil {
			t.Fatal(err)
		}
		if err := p.AddMember(seq, dirOf(seq)); err != nil {
			t.Fatal(err)
		}
	}
	return Planner{Pool: p, Probe: ix.probe}
}

func TestPlannerEndToEnd(t *testing.T) {
	ix := &fakeIndex{
		files: map[int]map[string]bool{
			1: {"shoot-a/IMG_1.CR3": true, "shoot-a/IMG_3.CR3": true, "root.txt": true},
			2: {"shoot-a/IMG_2.CR3": true, "shoot-b/IMG_9.CR3": true},
		},
		folders: map[int]map[string]bool{1: {"empty": true}, 2: {}},
		avail:   map[int]int64{1: 50 * gib, 2: 80 * gib},
		away:    map[int]bool{},
	}
	pl := newFakePool(t, ix)

	// Upload: stem, then free space (the folder does not matter); existing paths in place.
	for path, want := range map[string]int{
		"shoot-a/IMG_2.xmp": 2, // stem
		"shoot-a/IMG_1.xmp": 1, // stem
		"shoot-a/IMG_3.jpg": 1, // stem
		"shoot-a/IMG_7.CR3": 2, // most room, though member 1 holds more of shoot-a
		"shoot-b/IMG_7.CR3": 2, // most room
		"empty/IMG_1.CR3":   2, // most room, though member 1 holds the explicit folder
		"new/IMG_1.CR3":     2, // most room
		"shoot-a/IMG_2.CR3": 2, // existing
		"root.txt":          1, // existing
	} {
		got, err := pl.Upload(path, 1)
		if err != nil || got.Member.Seq != want {
			t.Fatalf("Upload(%s): member %d %v, want %d", path, got.Member.Seq, err, want)
		}
	}
	// Each decision is one probe with the placement arguments of that path.
	ix.probes, ix.last = 0, nil
	if _, err := pl.Upload("shoot-a/IMG_2.xmp", 1); err != nil {
		t.Fatal(err)
	}
	if ix.probes != 1 || !ix.last[0].HasStem || !ix.last[0].HasGroup || ix.last[0].GroupPrefix != "shoot-a" {
		t.Fatalf("Upload probes: %d %+v", ix.probes, ix.last)
	}

	// The placement probe usually shows that the parent folder is on the chosen member (it holds
	// files of the folder, or its explicit row, or the path itself): no second probe then.
	for path, want := range map[string]struct{ known, inPool bool }{
		"shoot-a/IMG_2.xmp": {true, true},   // member 2 holds a file of shoot-a
		"shoot-a/IMG_3.xmp": {true, true},   // member 1 holds a file of shoot-a
		"shoot-b/IMG_5.CR3": {true, true},   // member 2 holds a file of shoot-b
		"root.txt":          {true, true},   // the path is live there
		"loose.bin":         {true, true},   // the pool root
		"empty/IMG_1.CR3":   {false, true},  // only member 1 holds the folder; member 2 has more room
		"new/IMG_1.CR3":     {false, false}, // nobody holds the folder
	} {
		known := want.known
		place, err := pl.Upload(path, 1)
		if err != nil || place.ParentOnMember != known {
			t.Fatalf("Upload(%s): ParentOnMember %v %v, want %v", path, place.ParentOnMember, err, known)
		}
		ix.probes = 0
		st, err := pl.UploadParent(path, place)
		wantProbes := 1
		if known {
			wantProbes = 0
		}
		if err != nil || ix.probes != wantProbes || st.OnMember != known || st.InPool != want.inPool {
			t.Fatalf("UploadParent(%s): %+v %v with %d probes, want %d", path, st, err, ix.probes, wantProbes)
		}
	}

	// The parent of a spilled or stem-placed file may live on the other member only.
	st, err := pl.Parent("shoot-b/IMG_7.CR3", mem(1))
	if err != nil || !st.NeedsCreate() || st.Path != "shoot-b" {
		t.Fatalf("Parent on the member without the folder: %+v %v", st, err)
	}
	if st, err = pl.Parent("shoot-b/IMG_7.CR3", mem(2)); err != nil || st.NeedsCreate() || !st.OnMember {
		t.Fatalf("Parent on the member with the folder: %+v %v", st, err)
	}
	if st, err = pl.Parent("nowhere/x", mem(1)); err != nil || st.InPool || st.NeedsCreate() {
		t.Fatalf("Parent that does not exist: %+v %v", st, err)
	}
	ix.probes = 0
	if st, err = pl.Parent("x.bin", mem(1)); err != nil || !st.InPool || ix.probes != 0 {
		t.Fatalf("Parent of a root-level path must not probe: %+v %v (%d probes)", st, err, ix.probes)
	}

	// Conflicts across members.
	if _, err := pl.Upload("shoot-b", 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("a file over a folder of member 2: %v", err)
	}
	if _, err := pl.Upload("root.txt/x", 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("a file below a file: %v", err)
	}
	if _, err := pl.NewFolder("shoot-b"); !errors.Is(err, ErrExists) {
		t.Fatalf("a folder that exists on member 2: %v", err)
	}
	if _, err := pl.NewFolder("root.txt"); !errors.Is(err, ErrExists) {
		t.Fatalf("a folder over a file: %v", err)
	}
	if got, err := pl.NewFolder("shoot-c"); err != nil || got.Member.Seq != 2 {
		t.Fatalf("a new folder goes to the member with the most room: %+v %v", got, err)
	}

	// Changes in place.
	if got, err := pl.File("shoot-a/IMG_2.CR3"); err != nil || got.Member.Seq != 2 {
		t.Fatalf("File: %+v %v", got, err)
	}
	if _, err := pl.File("shoot-a"); !errors.Is(err, ErrIsFolder) {
		t.Fatalf("File of a folder: %v", err)
	}
	if got, err := pl.Folder("empty"); err != nil || got.Seq != 1 {
		t.Fatalf("Folder: %+v %v", got, err)
	}
	if got, err := pl.Folder("shoot-a"); err != nil || got.Seq != 1 {
		t.Fatalf("Folder implied on both: %+v %v", got, err)
	}
	if plan, err := pl.Move("shoot-a/IMG_2.CR3", "shoot-b/IMG_2.CR3", true); err != nil || plan.Member.Seq != 2 || plan.DestExists {
		t.Fatalf("Move: %+v %v", plan, err)
	}
	if plan, err := pl.Move("shoot-a/IMG_1.CR3", "shoot-a/IMG_2.CR3", true); err != nil || plan.Replace == nil || plan.Replace.Seq != 2 || plan.Member.Seq != 1 {
		t.Fatalf("Move over a file of the other member: %+v %v", plan, err)
	}
	if plan, err := pl.Move("shoot-a/IMG_1.CR3", "shoot-a/IMG_3.CR3", true); err != nil || !plan.DestExists {
		t.Fatalf("Move over a file of the same member: %+v %v", plan, err)
	}
	if plan, err := pl.Move("shoot-a", "shoot-z", true); err != nil || !plan.Folder {
		t.Fatalf("Move of a folder: %+v %v", plan, err)
	}

	// Full disks: spill, then 507; an existing path never moves.
	ix.avail[2] = gib // nothing above the reserve
	spilled, err := pl.Upload("shoot-b/IMG_9.xmp", 1)
	if err != nil || spilled.Member.Seq != 1 || !spilled.Spilled || spilled.ParentOnMember {
		t.Fatalf("spill: %+v %v", spilled, err)
	}
	// The member the file spilled to does not have the folder: it must be created there.
	if st, err := pl.UploadParent("shoot-b/IMG_9.xmp", spilled); err != nil || !st.NeedsCreate() {
		t.Fatalf("parent of the spilled file: %+v %v", st, err)
	}
	if got, err := pl.Upload("shoot-b/IMG_8.CR3", 1); err != nil || got.Member.Seq != 1 || got.Spilled {
		t.Fatalf("a new stem on the only member with room is no spill: %+v %v", got, err)
	}
	if _, err := pl.Upload("shoot-a/IMG_2.CR3", 1); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("overwrite on the full member: %v", err)
	}
	ix.avail[1] = 0
	if _, err := pl.Upload("shoot-b/IMG_8.CR3", 1); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("every member full: %v", err)
	}
	if got, err := pl.NewFolder("shoot-d"); err != nil || got.Member.Seq != 2 {
		t.Fatalf("a folder needs no room above the reserve: %+v %v", got, err)
	}
	ix.avail = map[int]int64{1: 50 * gib, 2: 80 * gib}

	// One member away: its paths are refused, new paths go to the other member.
	ix.away[2] = true
	for _, path := range []string{"shoot-a/IMG_2.CR3", "shoot-b/IMG_9.CR3"} {
		if _, err := pl.Upload(path, 1); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("Upload(%s) with its member away: %v", path, err)
		}
		if _, err := pl.File(path); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("File(%s) with its member away: %v", path, err)
		}
	}
	for _, path := range []string{"shoot-a/IMG_2.xmp", "shoot-b/IMG_7.CR3", "new/IMG_1.CR3"} {
		if got, err := pl.Upload(path, 1); err != nil || got.Member.Seq != 1 {
			t.Fatalf("Upload(%s) with member 2 away: %+v %v", path, got, err)
		}
	}
	if _, err := pl.NewFolder("shoot-b"); !errors.Is(err, ErrExists) {
		t.Fatalf("a folder that exists on the member that is away: %v", err)
	}
	if _, err := pl.Move("root.txt", "shoot-b/IMG_9.CR3", true); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Move over a file of the member that is away: %v", err)
	}
	ix.away[1] = true
	if _, err := pl.Upload("new/IMG_1.CR3", 1); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("no member available: %v", err)
	}

	// Invalid paths are refused before any probe.
	ix.probes = 0
	for _, bad := range []string{"", "a//b", "../x", "a/./b"} {
		if _, err := pl.Upload(bad, 1); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("Upload(%q): %v", bad, err)
		}
		if _, err := pl.File(bad); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("File(%q): %v", bad, err)
		}
		if _, err := pl.NewFolder(bad); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("NewFolder(%q): %v", bad, err)
		}
		if _, err := pl.Move("root.txt", bad, true); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("Move(to %q): %v", bad, err)
		}
	}
	if ix.probes != 0 {
		t.Fatalf("an invalid path was probed %d times", ix.probes)
	}

	// A probe failure is passed on untouched, and a pool without members is unavailable.
	boom := errors.New("catalog unreadable")
	broken := Planner{Pool: pl.Pool, Probe: func(ProbeRequest) (Facts, error) { return Facts{}, boom }}
	if _, err := broken.Upload("x", 1); !errors.Is(err, boom) {
		t.Fatalf("probe error: %v", err)
	}
	empty := Planner{Pool: &Pool{ID: testID(1), Settings: pl.Pool.Settings}, Probe: ix.probe}
	if _, err := empty.Upload("x", 1); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("a pool without members: %v", err)
	}
}

// Two writers that both probe and then commit must not interleave: with the pool's mutex around
// the pair, a path never lands on two members.
func TestLocksSerialiseProbeAndCommit(t *testing.T) {
	var locks Locks
	ix := &fakeIndex{
		files:   map[int]map[string]bool{1: {}, 2: {}},
		folders: map[int]map[string]bool{1: {}, 2: {}},
		avail:   map[int]int64{1: 50 * gib, 2: 50 * gib},
		away:    map[int]bool{},
	}
	pl := newFakePool(t, ix)
	var mu sync.Mutex // guards the fake index itself, not the decision
	probe := func(req ProbeRequest) (Facts, error) {
		mu.Lock()
		defer mu.Unlock()
		return ix.probe(req)
	}
	pl.Probe = probe

	var wg sync.WaitGroup
	for w := 0; w < 16; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				path := fmt.Sprintf("race/IMG_%d.CR3", i)
				unlock := locks.Lock(pl.Pool.ID)
				place, err := pl.Upload(path, 1)
				if err != nil {
					unlock()
					t.Errorf("Upload: %v", err)
					return
				}
				// Make the free space flip between the members so that, without the mutex,
				// two writers of one path would choose different members.
				mu.Lock()
				ix.avail[1], ix.avail[2] = ix.avail[2]+gib, ix.avail[1]
				ix.files[place.Member.Seq][path] = true
				mu.Unlock()
				unlock()
			}
		}(w)
	}
	wg.Wait()
	for i := 0; i < 20; i++ {
		path := fmt.Sprintf("race/IMG_%d.CR3", i)
		if ix.files[1][path] == ix.files[2][path] {
			t.Fatalf("%s is live on both members or on none", path)
		}
	}
}

func TestLocksArePerPool(t *testing.T) {
	var locks Locks
	unlockA := locks.Lock("a")
	// Another pool is not blocked.
	done := make(chan struct{})
	go func() {
		locks.Lock("b")()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the mutex of pool a blocked pool b")
	}
	// The same pool is.
	var entered atomic.Bool
	second := make(chan struct{})
	go func() {
		unlock := locks.Lock("a")
		entered.Store(true)
		unlock()
		close(second)
	}()
	time.Sleep(50 * time.Millisecond)
	if entered.Load() {
		t.Fatal("two holders of the mutex of one pool")
	}
	unlockA()
	select {
	case <-second:
	case <-time.After(5 * time.Second):
		t.Fatal("the mutex was not released")
	}
	// A Store hands out the same mutexes on every call.
	st := NewStore("unused", nil)
	unlock := st.Lock("a")
	got := make(chan struct{})
	go func() {
		st.Lock("a")()
		close(got)
	}()
	select {
	case <-got:
		t.Fatal("Store.Lock did not exclude a second holder")
	case <-time.After(50 * time.Millisecond):
	}
	unlock()
	<-got
}
