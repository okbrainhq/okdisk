package pool

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

const (
	gib     = int64(1) << 30
	reserve = gib
)

// testID returns a well-formed 32-hex id that ends in n.
func testID(n int) string { return fmt.Sprintf("%032x", n) }

func dirOf(seq int) string { return testID(0xd00 + seq) }

// mem returns the active member with this seq.
func mem(seq int) Member { return Member{Seq: seq, DirID: dirOf(seq), State: MemberActive} }

func mems(seqs ...int) []Member {
	out := make([]Member, len(seqs))
	for i, s := range seqs {
		out[i] = mem(s)
	}
	return out
}

// fact starts from a healthy member (proven, online, writable, nothing at the path) with
// availGiB GiB available, then applies the options.
func fact(seq int, availGiB int64, opts ...func(*MemberFacts)) MemberFacts {
	f := MemberFacts{
		DirID: dirOf(seq), Proven: true, KindAtPath: KindNone,
		Online: true, Writable: true, AvailableBytes: availGiB * gib,
	}
	for _, o := range opts {
		o(&f)
	}
	return f
}

func stem(n int64) func(*MemberFacts)  { return func(f *MemberFacts) { f.StemFiles = n } }
func group(n int64) func(*MemberFacts) { return func(f *MemberFacts) { f.GroupFiles = n } }
func explicit(f *MemberFacts)          { f.ExplicitGroupFolder = true }
func fileHere(f *MemberFacts) {
	f.KindAtPath = KindFile
	f.File = &FileMeta{Size: 10, SHA256: strings.Repeat("ab", 32), Generation: 3}
}
func folderHere(f *MemberFacts)   { f.KindAtPath = KindFolder }
func fileAbove(f *MemberFacts)    { f.FileAtAncestor = true }
func readOnly(f *MemberFacts)     { f.Writable = false }
func storeOffline(f *MemberFacts) { f.Online = false }

// offline is a member whose proof is uncertain because its store is away: the path facts stay,
// read unproven from the index.
func offline(f *MemberFacts) {
	f.Proven, f.Unavailable, f.Online, f.Writable, f.AvailableBytes = false, true, false, false, 0
}
func hardError(code string) func(*MemberFacts) {
	return func(f *MemberFacts) { f.Proven, f.Unavailable, f.Error = false, false, code }
}

func factsOf(fs ...MemberFacts) Facts { return Facts{Members: fs} }

type placeCase struct {
	name    string
	depth   int
	path    string // default "shoot-a/IMG_1234.xmp"
	size    int64
	members []Member // default: one active member per fact, in fact order
	facts   []MemberFacts

	wantSeq     int
	wantReason  Reason
	wantSpilled bool
	wantErr     error // one of the Err* kinds; nil = success
	wantErrSeq  int
}

func (tc placeCase) run(t *testing.T, folder bool) {
	t.Helper()
	path := tc.path
	if path == "" {
		path = "shoot-a/IMG_1234.xmp"
	}
	members := tc.members
	if members == nil {
		for _, f := range tc.facts {
			for seq := 1; seq < 64; seq++ {
				if dirOf(seq) == f.DirID {
					members = append(members, mem(seq))
				}
			}
		}
	}
	s := Settings{GroupDepth: tc.depth, ReserveBytes: reserve}
	var got Placement
	var err error
	if folder {
		got, err = PlaceFolder(s, path, members, factsOf(tc.facts...))
	} else {
		got, err = Place(s, path, tc.size, members, factsOf(tc.facts...))
	}
	if tc.wantErr != nil {
		if !errors.Is(err, tc.wantErr) {
			t.Fatalf("error = %v, want %v", err, tc.wantErr)
		}
		var pe *PlaceError
		if !errors.As(err, &pe) {
			t.Fatalf("error %T is not a *PlaceError", err)
		}
		if pe.Seq != tc.wantErrSeq {
			t.Fatalf("error names member %d, want %d (%v)", pe.Seq, tc.wantErrSeq, err)
		}
		if got != (Placement{}) {
			t.Fatalf("placement %+v returned together with an error", got)
		}
		return
	}
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Member.Seq != tc.wantSeq || got.Reason != tc.wantReason || got.Spilled != tc.wantSpilled {
		t.Fatalf("got member %d reason %q spilled %v, want member %d reason %q spilled %v",
			got.Member.Seq, got.Reason, got.Spilled, tc.wantSeq, tc.wantReason, tc.wantSpilled)
	}
	if got.Member.DirID != dirOf(tc.wantSeq) {
		t.Fatalf("placement returned dir %s, want %s", got.Member.DirID, dirOf(tc.wantSeq))
	}
}

func TestPlace(t *testing.T) {
	cases := []placeCase{
		// ---- Step 1: existing path --------------------------------------------------------
		{
			name:    "step1: overwrite in place beats stem, group and free space elsewhere",
			facts:   []MemberFacts{fact(1, 500, stem(3), group(900)), fact(2, 5, fileHere)},
			size:    gib,
			wantSeq: 2, wantReason: ReasonExisting,
		},
		{
			name:    "step1: existing file on an offline member is 503, never written elsewhere",
			facts:   []MemberFacts{fact(1, 500), fact(2, 0, fileHere, offline)},
			wantErr: ErrUnavailable, wantErrSeq: 2,
		},
		{
			name:    "step1: existing file on a read-only store is 503",
			facts:   []MemberFacts{fact(1, 500), fact(2, 50, fileHere, readOnly)},
			wantErr: ErrUnavailable, wantErrSeq: 2,
		},
		{
			name:    "step1: existing file on a proven member whose store is reported offline is 503",
			facts:   []MemberFacts{fact(1, 500), fact(2, 50, fileHere, storeOffline)},
			wantErr: ErrUnavailable, wantErrSeq: 2,
		},
		{
			name:    "step1: existing file on a full member is 507, no spill",
			facts:   []MemberFacts{fact(1, 500), fact(2, 2, fileHere)},
			size:    2 * gib,
			wantErr: ErrNoSpace, wantErrSeq: 2,
		},
		{
			name:    "step1: wins over the conflict check (file here, folder on another member)",
			facts:   []MemberFacts{fact(1, 50, folderHere), fact(2, 50, fileHere)},
			wantSeq: 2, wantReason: ReasonExisting,
		},
		{
			name:    "step1: broken invariant, lowest seq is used like reads do",
			facts:   []MemberFacts{fact(3, 50, fileHere), fact(2, 50, fileHere), fact(1, 500)},
			wantSeq: 2, wantReason: ReasonExisting,
		},
		{
			name:    "step1: broken invariant, lowest seq offline is 503 even if a duplicate is online",
			facts:   []MemberFacts{fact(1, 0, fileHere, offline), fact(2, 50, fileHere)},
			wantErr: ErrUnavailable, wantErrSeq: 1,
		},

		// ---- Step 2: conflict check ------------------------------------------------------
		{
			name:    "step2: a folder at the path is 409",
			facts:   []MemberFacts{fact(1, 500), fact(2, 50, folderHere)},
			wantErr: ErrConflict, wantErrSeq: 2,
		},
		{
			name:    "step2: a file at an ancestor is 409",
			facts:   []MemberFacts{fact(1, 500, fileAbove), fact(2, 50)},
			wantErr: ErrConflict, wantErrSeq: 1,
		},
		{
			name:    "step2: unproven rows of an offline member still refuse the write",
			facts:   []MemberFacts{fact(1, 500), fact(2, 0, folderHere, offline)},
			wantErr: ErrConflict, wantErrSeq: 2,
		},
		{
			name:    "step2: file at an ancestor on an offline member is 409",
			facts:   []MemberFacts{fact(1, 500, stem(1)), fact(2, 0, fileAbove, offline)},
			wantErr: ErrConflict, wantErrSeq: 2,
		},

		// ---- Step 3: filename stem -------------------------------------------------------
		{
			name:    "step3: sidecar follows its raw file, against group and free space",
			facts:   []MemberFacts{fact(1, 500, group(900)), fact(2, 5, stem(1), group(1))},
			size:    gib,
			wantSeq: 2, wantReason: ReasonStem,
		},
		{
			name:    "step3: several stem holders, most files wins",
			facts:   []MemberFacts{fact(1, 50, stem(1)), fact(2, 50, stem(3)), fact(3, 500)},
			wantSeq: 2, wantReason: ReasonStem,
		},
		{
			name:    "step3: tie between stem holders is broken by seq",
			facts:   []MemberFacts{fact(3, 500, stem(2)), fact(2, 50, stem(2)), fact(4, 900, stem(2))},
			wantSeq: 2, wantReason: ReasonStem,
		},
		{
			name:    "step3: stem holder offline is skipped, file lands by group",
			depth:   1,
			facts:   []MemberFacts{fact(1, 0, stem(4), offline), fact(2, 50, group(7)), fact(3, 500)},
			wantSeq: 2, wantReason: ReasonGroup,
		},
		{
			name:    "step3: stem holder read-only is skipped",
			facts:   []MemberFacts{fact(1, 900, stem(4), readOnly), fact(2, 50)},
			wantSeq: 2, wantReason: ReasonSpread,
		},
		{
			name:    "step3: stem holder without room, another stem holder with room takes it (spill)",
			facts:   []MemberFacts{fact(1, 1, stem(5)), fact(2, 50, stem(1))},
			size:    gib,
			wantSeq: 2, wantReason: ReasonStem, wantSpilled: true,
		},
		{
			name:    "step3: stem holder without room falls to the group holder (spill)",
			depth:   1,
			facts:   []MemberFacts{fact(1, 1, stem(5), group(50)), fact(2, 50, group(3)), fact(3, 900)},
			size:    gib,
			wantSeq: 2, wantReason: ReasonGroup, wantSpilled: true,
		},

		// ---- Step 4: folder group (group_depth above 0) ----------------------------------
		{
			name:    "step4: with group_depth 0 the files of a folder are not kept together",
			facts:   []MemberFacts{fact(1, 900), fact(2, 20, group(4)), fact(3, 10, group(40), explicit)},
			size:    gib,
			wantSeq: 1, wantReason: ReasonSpread,
		},
		{
			name:    "step4: with group_depth 0 a full member holding the folder is no spill",
			facts:   []MemberFacts{fact(1, 1, group(500)), fact(2, 50)},
			size:    gib,
			wantSeq: 2, wantReason: ReasonSpread,
		},
		{
			name:    "step4: most live files under the group folder, against free space",
			depth:   1,
			facts:   []MemberFacts{fact(1, 900), fact(2, 20, group(4)), fact(3, 10, group(40))},
			size:    gib,
			wantSeq: 3, wantReason: ReasonGroup,
		},
		{
			name:    "step4: tie on the group count is broken by seq",
			depth:   1,
			facts:   []MemberFacts{fact(4, 900, group(9)), fact(2, 10, group(9)), fact(3, 10, group(9)), fact(1, 999)},
			wantSeq: 2, wantReason: ReasonGroup,
		},
		{
			name:    "step4: capped counts tie, seq decides",
			depth:   1,
			facts:   []MemberFacts{fact(2, 10, group(1000)), fact(1, 10, group(1000))},
			wantSeq: 1, wantReason: ReasonGroup,
		},
		{
			name:    "step4: no files there, the holder of the explicit folder is used",
			depth:   1,
			facts:   []MemberFacts{fact(1, 900), fact(2, 10, explicit)},
			size:    gib,
			wantSeq: 2, wantReason: ReasonGroupFolder,
		},
		{
			name:    "step4: files beat an explicit folder",
			depth:   1,
			facts:   []MemberFacts{fact(1, 900, explicit), fact(2, 10, group(1))},
			wantSeq: 2, wantReason: ReasonGroup,
		},
		{
			name:    "step4: two explicit folder holders, seq decides",
			depth:   1,
			facts:   []MemberFacts{fact(3, 900, explicit), fact(2, 10, explicit), fact(1, 999)},
			wantSeq: 2, wantReason: ReasonGroupFolder,
		},
		{
			name:    "step4: largest group holder has no room, next holder with room is used (spill)",
			depth:   1,
			facts:   []MemberFacts{fact(1, 2, group(500)), fact(2, 50, group(3)), fact(3, 900)},
			size:    2 * gib,
			wantSeq: 2, wantReason: ReasonGroup, wantSpilled: true,
		},
		{
			name:    "step4: group holder offline, uploads continue elsewhere",
			depth:   1,
			facts:   []MemberFacts{fact(1, 0, group(500), offline), fact(2, 50), fact(3, 60)},
			wantSeq: 3, wantReason: ReasonSpread,
		},
		{
			name:    "step4: explicit folder holder without room spills to step 5",
			depth:   1,
			facts:   []MemberFacts{fact(1, 1, explicit), fact(2, 50), fact(3, 60)},
			size:    gib,
			wantSeq: 3, wantReason: ReasonSpread, wantSpilled: true,
		},

		// ---- Step 5: spread (TestSpread covers members with the same room) -----------------
		{
			name:    "step5: a member with clearly more available bytes takes it",
			facts:   []MemberFacts{fact(1, 100), fact(2, 300), fact(3, 200)},
			wantSeq: 2, wantReason: ReasonSpread,
		},
		{
			name:    "step5: a member more than 10% below the most room takes nothing",
			facts:   []MemberFacts{fact(1, 899), fact(2, 1000)},
			wantSeq: 2, wantReason: ReasonSpread,
		},
		{
			name:    "step5: offline and read-only members are skipped however much space they have",
			facts:   []MemberFacts{fact(1, 900, readOnly), fact(2, 0, offline), fact(3, 900, storeOffline), fact(4, 5)},
			wantSeq: 4, wantReason: ReasonSpread,
		},
		{
			name:    "step5: a single member pool",
			facts:   []MemberFacts{fact(7, 100)},
			wantSeq: 7, wantReason: ReasonSpread,
		},

		// ---- Step 6: spill and full disks -------------------------------------------------
		{
			name:    "step6: group holder full, spill to the member with the most available bytes",
			depth:   1,
			facts:   []MemberFacts{fact(1, 1, group(500)), fact(2, 50), fact(3, 80)},
			size:    gib,
			wantSeq: 3, wantReason: ReasonSpread, wantSpilled: true,
		},
		{
			name:    "step6: stem holder full, spill to step 5",
			facts:   []MemberFacts{fact(1, 1, stem(2), group(2)), fact(2, 80), fact(3, 50)},
			size:    gib,
			wantSeq: 2, wantReason: ReasonSpread, wantSpilled: true,
		},
		{
			name:    "step6: has room exactly at the reserve boundary",
			depth:   1,
			facts:   []MemberFacts{fact(1, 3, group(5)), fact(2, 900)},
			size:    2 * gib, // 3 GiB available - 1 GiB reserve == 2 GiB
			wantSeq: 1, wantReason: ReasonGroup,
		},
		{
			name:    "step6: one byte over the reserve boundary spills",
			depth:   1,
			facts:   []MemberFacts{fact(1, 3, group(5)), fact(2, 900)},
			size:    2*gib + 1,
			wantSeq: 2, wantReason: ReasonSpread, wantSpilled: true,
		},
		{
			name:    "step6: a zero-byte file still needs the reserve to be free",
			depth:   1,
			facts:   []MemberFacts{fact(1, 0, group(5)), fact(2, 1)},
			size:    0,
			wantSeq: 2, wantReason: ReasonSpread, wantSpilled: true,
		},
		{
			name:    "step6: every disk full is 507",
			facts:   []MemberFacts{fact(1, 1, group(5)), fact(2, 1), fact(3, 0)},
			size:    1,
			wantErr: ErrNoSpace,
		},
		{
			name:    "step6: file larger than every member is 507",
			facts:   []MemberFacts{fact(1, 10), fact(2, 20)},
			size:    20 * gib,
			wantErr: ErrNoSpace,
		},
		{
			name:    "step6: only the offline member has space, the online one is full: 507",
			facts:   []MemberFacts{fact(1, 1), fact(2, 0, offline)},
			size:    gib,
			wantErr: ErrNoSpace,
		},
		{
			name:    "step6: every member offline is 503, not 507",
			facts:   []MemberFacts{fact(1, 0, offline), fact(2, 0, offline)},
			wantErr: ErrUnavailable,
		},
		{
			name:    "step6: every member read-only is 503",
			facts:   []MemberFacts{fact(1, 100, readOnly), fact(2, 100, readOnly)},
			wantErr: ErrUnavailable,
		},

		// ---- Fail closed and argument checks -----------------------------------------------
		{
			name:    "fail closed: a member with a hard proof error refuses every placement",
			facts:   []MemberFacts{fact(1, 500, group(9)), fact(2, 50, hardError("corrupt"))},
			wantErr: ErrMemberFailed, wantErrSeq: 2,
		},
		{
			name:    "fail closed: hard error wins even when the path exists elsewhere",
			facts:   []MemberFacts{fact(1, 500, fileHere), fact(2, 50, hardError("conflict"))},
			wantErr: ErrMemberFailed, wantErrSeq: 2,
		},
		{
			name: "fail closed: facts flagged both proven and unavailable",
			facts: []MemberFacts{fact(1, 500), fact(2, 50, func(f *MemberFacts) {
				f.Unavailable = true
			})},
			wantErr: ErrMemberFailed, wantErrSeq: 2,
		},
		{
			name: "fail closed: facts flagged neither proven nor unavailable",
			facts: []MemberFacts{fact(1, 500, func(f *MemberFacts) {
				f.Proven = false
			})},
			wantErr: ErrMemberFailed, wantErrSeq: 1,
		},
		{
			name:    "fail closed: a member without facts",
			members: mems(1, 2),
			facts:   []MemberFacts{fact(1, 500)},
			wantErr: ErrMemberFailed, wantErrSeq: 2,
		},
		{
			name:    "facts of directories that are not members are ignored",
			members: mems(1, 2),
			facts:   []MemberFacts{fact(1, 10), fact(2, 20), fact(9, 900, fileHere)},
			wantSeq: 2, wantReason: ReasonSpread,
		},
		{
			name: "a binned member takes no part",
			members: []Member{mem(1), {Seq: 2, DirID: dirOf(2), State: MemberActive, TrashID: testID(0x77)},
				mem(3)},
			facts:   []MemberFacts{fact(1, 10), fact(2, 900, fileHere), fact(3, 20)},
			wantSeq: 3, wantReason: ReasonSpread,
		},
		{
			name:    "no members is 503",
			members: []Member{},
			facts:   nil,
			wantErr: ErrUnavailable,
		},
		{
			name:    "duplicate member seq is refused",
			members: []Member{mem(1), {Seq: 1, DirID: dirOf(2), State: MemberActive}},
			facts:   []MemberFacts{fact(1, 10), fact(2, 10)},
			wantErr: ErrInvalidArgument, wantErrSeq: 1,
		},
		{
			name:    "negative size is refused",
			facts:   []MemberFacts{fact(1, 10)},
			size:    -1,
			wantErr: ErrInvalidArgument,
		},
		{
			name:    "invalid path is refused",
			path:    "shoot-a//IMG.CR3",
			facts:   []MemberFacts{fact(1, 10)},
			wantErr: ErrInvalidArgument,
		},
		{
			name:    "root-level file is placed like any other",
			depth:   1,
			path:    "IMG_0001.CR3",
			facts:   []MemberFacts{fact(1, 900), fact(2, 10, group(12))},
			wantSeq: 2, wantReason: ReasonGroup,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, false) })
	}
}

func TestPlaceFolder(t *testing.T) {
	cases := []placeCase{
		{
			name:    "step4: the new folder joins the member with the most files in its group",
			depth:   1,
			path:    "shoot-a/edited",
			facts:   []MemberFacts{fact(1, 900), fact(2, 10, group(40)), fact(3, 10, group(4))},
			wantSeq: 2, wantReason: ReasonGroup,
		},
		{
			name:    "step4: explicit group folder holder",
			depth:   1,
			path:    "shoot-a/edited",
			facts:   []MemberFacts{fact(1, 900), fact(2, 10, explicit)},
			wantSeq: 2, wantReason: ReasonGroupFolder,
		},
		{
			name:    "step4: stem counts are not used for folders",
			path:    "shoot-b",
			facts:   []MemberFacts{fact(1, 10, stem(9)), fact(2, 900)},
			wantSeq: 2, wantReason: ReasonSpread,
		},
		{
			name:    "step5: a new folder goes to the most available bytes",
			path:    "shoot-b",
			facts:   []MemberFacts{fact(1, 100), fact(2, 300), fact(3, 200)},
			wantSeq: 2, wantReason: ReasonSpread,
		},
		{
			name:    "step4: with group_depth 0 the folder's group is not used",
			path:    "shoot-a/edited",
			facts:   []MemberFacts{fact(1, 900), fact(2, 10, group(40), explicit)},
			wantSeq: 1, wantReason: ReasonSpread,
		},
		{
			name:    "offline members are skipped",
			depth:   1,
			path:    "shoot-a/edited",
			facts:   []MemberFacts{fact(1, 0, group(40), offline), fact(2, 10), fact(3, 20)},
			wantSeq: 3, wantReason: ReasonSpread,
		},
		{
			name:    "group holder inside its reserve spills",
			depth:   1,
			path:    "shoot-a/edited",
			facts:   []MemberFacts{fact(1, 0, group(40)), fact(2, 10)},
			wantSeq: 2, wantReason: ReasonSpread, wantSpilled: true,
		},
		{
			name:    "folder exists on a member: exists",
			path:    "shoot-a",
			facts:   []MemberFacts{fact(1, 100), fact(2, 100, folderHere)},
			wantErr: ErrExists, wantErrSeq: 2,
		},
		{
			name:    "folder exists on an offline member: exists",
			path:    "shoot-a",
			facts:   []MemberFacts{fact(1, 100), fact(2, 0, folderHere, offline)},
			wantErr: ErrExists, wantErrSeq: 2,
		},
		{
			name:    "a file is at the path: exists",
			path:    "shoot-a",
			facts:   []MemberFacts{fact(1, 100, fileHere), fact(2, 100)},
			wantErr: ErrExists, wantErrSeq: 1,
		},
		{
			name:    "a parent is a file: conflict",
			path:    "shoot-a/edited",
			facts:   []MemberFacts{fact(1, 100), fact(2, 100, fileAbove)},
			wantErr: ErrConflict, wantErrSeq: 2,
		},
		{
			name:    "every member inside its reserve: 507",
			path:    "shoot-b",
			facts:   []MemberFacts{fact(1, 1, func(f *MemberFacts) { f.AvailableBytes-- }), fact(2, 0)},
			wantErr: ErrNoSpace,
		},
		{
			name:    "every member offline: 503",
			path:    "shoot-b",
			facts:   []MemberFacts{fact(1, 0, offline), fact(2, 0, offline)},
			wantErr: ErrUnavailable,
		},
		{
			name:    "hard proof error fails closed",
			path:    "shoot-b",
			facts:   []MemberFacts{fact(1, 100), fact(2, 100, hardError("corrupt"))},
			wantErr: ErrMemberFailed, wantErrSeq: 2,
		},
		{
			name:    "invalid path",
			path:    "shoot-b/",
			facts:   []MemberFacts{fact(1, 100)},
			wantErr: ErrInvalidArgument,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, true) })
	}
}

// The order of the members and of the facts must not change the result.
func TestPlaceIsOrderIndependent(t *testing.T) {
	facts := []MemberFacts{fact(1, 40, group(7)), fact(2, 90, group(7)), fact(3, 90), fact(4, 10, stem(1))}
	members := mems(1, 2, 3, 4)
	perms := [][]int{{0, 1, 2, 3}, {3, 2, 1, 0}, {1, 3, 0, 2}, {2, 0, 3, 1}}
	for _, tc := range []struct {
		depth    int
		withStem bool
		want     []int // any of these, the same one for every order
	}{
		{0, true, []int{4}}, {1, true, []int{4}}, {1, false, []int{1}}, {0, false, []int{2, 3}},
	} {
		s := Settings{GroupDepth: tc.depth, ReserveBytes: reserve}
		withStem := tc.withStem
		want := -1
		for _, mp := range perms {
			for _, fp := range perms {
				var ms []Member
				var fs []MemberFacts
				for _, i := range mp {
					ms = append(ms, members[i])
				}
				for _, i := range fp {
					f := facts[i]
					if !withStem {
						f.StemFiles = 0
					}
					fs = append(fs, f)
				}
				got, err := Place(s, "shoot-a/IMG_1.xmp", gib, ms, factsOf(fs...))
				if err != nil {
					t.Fatal(err)
				}
				if want == -1 {
					want = got.Member.Seq
				}
				if got.Member.Seq != want {
					t.Fatalf("stem=%v members %v facts %v: member %d, want %d", withStem, mp, fp, got.Member.Seq, want)
				}
			}
		}
		if !slices.Contains(tc.want, want) {
			t.Fatalf("depth=%d stem=%v: chose member %d, want one of %v", tc.depth, withStem, want, tc.want)
		}
	}
}

// Step 5 with members of about the same room: the files spread over all of them, every file of
// one stem picks the same member, and the pick does not depend on the order of the members.
func TestSpread(t *testing.T) {
	s := DefaultSettings()
	// Member 3 is just inside the 10% of the most room, member 4 just outside it.
	members := mems(1, 2, 3, 4)
	facts := factsOf(fact(1, 1000), fact(2, 1000), fact(3, 901), fact(4, 899))
	reversed := mems(4, 3, 2, 1)
	reversedFacts := factsOf(fact(4, 899), fact(3, 901), fact(2, 1000), fact(1, 1000))
	counts := map[int]int{}
	const n = 3000
	for i := range n {
		folder := fmt.Sprintf("shoot-%d", i%7)
		got, err := Place(s, fmt.Sprintf("%s/IMG_%04d.CR3", folder, i), gib, members, facts)
		if err != nil || got.Reason != ReasonSpread || got.Spilled {
			t.Fatalf("file %d: %+v %v", i, got, err)
		}
		counts[got.Member.Seq]++
		// The other files of the stem, placed before this one is committed (so step 3 cannot
		// see it), with the members in another order.
		for _, ext := range []string{"jpg", "CR3.xmp", "dop"} {
			again, err := Place(s, fmt.Sprintf("%s/IMG_%04d.%s", folder, i, ext), 1, reversed, reversedFacts)
			if err != nil || again.Member.Seq != got.Member.Seq {
				t.Fatalf("file %d .%s: member %d %v, want %d with the rest of its stem", i, ext, again.Member.Seq, err, got.Member.Seq)
			}
		}
	}
	if counts[4] != 0 {
		t.Fatalf("a member more than 10%% below the most room got %d files", counts[4])
	}
	for seq := 1; seq <= 3; seq++ {
		if counts[seq] < n/3*8/10 || counts[seq] > n/3*12/10 {
			t.Fatalf("files per member %v, want about %d each on members 1 to 3", counts, n/3)
		}
	}
}

func TestPlaceDoesNotModifyItsArguments(t *testing.T) {
	members := mems(3, 1, 2)
	facts := factsOf(fact(3, 10), fact(1, 20), fact(2, 30))
	if _, err := Place(DefaultSettings(), "a/b.txt", 1, members, facts); err != nil {
		t.Fatal(err)
	}
	if members[0].Seq != 3 || members[1].Seq != 1 || members[2].Seq != 2 {
		t.Fatalf("members were reordered: %+v", members)
	}
	if facts.Members[0].DirID != dirOf(3) {
		t.Fatalf("facts were reordered")
	}
}

func TestPlaceRejectsInvalidSettings(t *testing.T) {
	for _, s := range []Settings{{GroupDepth: -1}, {ReserveBytes: -1}, {GroupDepth: MaxGroupDepth + 1}} {
		if _, err := Place(s, "a/b", 1, mems(1), factsOf(fact(1, 10))); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("settings %+v: error = %v", s, err)
		}
	}
}

func TestErrorStatus(t *testing.T) {
	cases := []struct {
		err        error
		status     int
		retryAfter int
		code       string
	}{
		{ErrUnavailable, 503, RetryAfterSeconds, "replica_unavailable"},
		{ErrConflict, 409, 0, "conflict"},
		{ErrNoSpace, 507, 0, "no_space"},
		{ErrExists, 409, 0, "exists"},
		{ErrMemberFailed, 500, 0, "member_error"},
		{ErrInvalidArgument, 400, 0, "invalid_argument"},
	}
	for _, tc := range cases {
		pe := &PlaceError{Kind: tc.err, Path: "a/b", Seq: 2, DirID: dirOf(2), Detail: "detail"}
		wrapped := fmt.Errorf("upload: %w", pe)
		status, retry, ok := ErrorStatus(wrapped)
		if !ok || status != tc.status || retry != tc.retryAfter {
			t.Errorf("%v: status %d retry %d ok %v, want %d %d", tc.err, status, retry, ok, tc.status, tc.retryAfter)
		}
		if pe.Code() != tc.code {
			t.Errorf("%v: code %q, want %q", tc.err, pe.Code(), tc.code)
		}
		if msg := pe.Error(); !strings.Contains(msg, "detail") || !strings.Contains(msg, "member 2") {
			t.Errorf("%v: message %q lacks detail or member", tc.err, msg)
		}
	}
	if status, _, ok := ErrorStatus(fmt.Errorf("x: %w", ErrNotFound)); !ok || status != 404 {
		t.Errorf("ErrNotFound: status %d ok %v", status, ok)
	}
	if _, _, ok := ErrorStatus(errors.New("something else")); ok {
		t.Error("an unknown error was mapped")
	}
	if _, _, ok := ErrorStatus(nil); ok {
		t.Error("nil was mapped")
	}
}

func TestHasRoom(t *testing.T) {
	cases := []struct {
		avail, reserve, size int64
		want                 bool
	}{
		{10, 4, 6, true},
		{10, 4, 7, false},
		{10, 10, 0, true},
		{9, 10, 0, false},
		{0, 0, 0, true},
		{-5, 0, 0, true},  // a negative reading counts as zero available
		{-5, 0, 1, false}, //
		{10, -3, 10, true},
		{10, 0, -1, false},
		{1<<63 - 1, 0, 1<<63 - 1, true},
		{1<<63 - 1, 1<<63 - 1, 1, false},
	}
	for _, tc := range cases {
		f := MemberFacts{AvailableBytes: tc.avail}
		if got := f.HasRoom(tc.size, tc.reserve); got != tc.want {
			t.Errorf("avail %d reserve %d size %d: %v, want %v", tc.avail, tc.reserve, tc.size, got, tc.want)
		}
	}
}

func TestDecodeFacts(t *testing.T) {
	js := `{"members": [
	  {"dir_id": "` + dirOf(1) + `", "proven": true, "unavailable": false,
	   "kind_at_path": "file",
	   "file": {"size": 42, "sha256": "` + strings.Repeat("0f", 32) + `", "generation": 7, "has_mtime": true, "mtime_sec": 1765324800},
	   "file_at_ancestor": false, "stem_files": 2, "group_files": 1000, "explicit_group_folder": true,
	   "store_id": "` + testID(0x51) + `", "online": true, "writable": true, "available_bytes": 123456789012},
	  {"dir_id": "` + dirOf(2) + `", "proven": false, "unavailable": true, "kind_at_path": "folder",
	   "file_at_ancestor": true, "stem_files": 0, "group_files": 3, "explicit_group_folder": false},
	  {"dir_id": "` + dirOf(3) + `", "proven": false, "unavailable": false, "error": "corrupt"}
	]}`
	f, err := DecodeFacts([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	a, ok := f.For(dirOf(1))
	if !ok || a.Proof() != ProofProven || !a.Usable() || !a.CanServe() || a.KindAtPath != KindFile ||
		a.File == nil || a.File.Size != 42 || a.File.Generation != 7 || !a.File.HasMtime || a.File.MtimeSec != 1765324800 ||
		a.StemFiles != 2 || a.GroupFiles != 1000 || !a.ExplicitGroupFolder || a.AvailableBytes != 123456789012 ||
		a.StoreID != testID(0x51) {
		t.Fatalf("member 1 decoded as %+v", a)
	}
	b, _ := f.For(dirOf(2))
	if b.Proof() != ProofUnavailable || b.Usable() || b.CanServe() || b.KindAtPath != KindFolder || !b.FileAtAncestor || b.GroupFiles != 3 {
		t.Fatalf("member 2 decoded as %+v", b)
	}
	c, _ := f.For(dirOf(3))
	if c.Proof() != ProofError || c.Error != "corrupt" || c.KindAtPath != KindNone || c.Usable() || c.CanServe() {
		t.Fatalf("member 3 decoded as %+v", c)
	}
	if _, ok := f.For(dirOf(4)); ok {
		t.Fatal("unknown member found")
	}

	// Capacity is joined in from insights.
	if !f.SetStore(dirOf(2), testID(0x52), true, false, 99) {
		t.Fatal("SetStore did not find member 2")
	}
	if b, _ := f.For(dirOf(2)); b.StoreID != testID(0x52) || !b.Online || b.Writable || b.AvailableBytes != 99 {
		t.Fatalf("SetStore result %+v", b)
	}
	if f.SetStore(dirOf(9), "", true, true, 1) {
		t.Fatal("SetStore found a member that is not there")
	}

	// The decoded facts drive placement directly.
	got, err := Place(Settings{ReserveBytes: reserve}, "a/b.CR3", 1, mems(1), Facts{Members: f.Members[:1]})
	if err != nil || got.Member.Seq != 1 || got.Reason != ReasonExisting {
		t.Fatalf("Place on decoded facts: %+v, %v", got, err)
	}

	bad := map[string]string{
		"not json":      `{"members": [`,
		"bad dir_id":    `{"members": [{"dir_id": "xyz", "proven": true}]}`,
		"duplicate":     `{"members": [{"dir_id": "` + dirOf(1) + `"}, {"dir_id": "` + dirOf(1) + `"}]}`,
		"unknown kind":  `{"members": [{"dir_id": "` + dirOf(1) + `", "kind_at_path": "symlink"}]}`,
		"negative stem": `{"members": [{"dir_id": "` + dirOf(1) + `", "stem_files": -1}]}`,
	}
	for name, js := range bad {
		if _, err := DecodeFacts([]byte(js)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestProofStateString(t *testing.T) {
	if ProofProven.String() != "proven" || ProofUnavailable.String() != "unavailable" || ProofError.String() != "error" {
		t.Fatal("unexpected ProofState names")
	}
}
