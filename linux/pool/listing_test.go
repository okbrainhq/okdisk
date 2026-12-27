package pool

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func fileMeta(size int64) *FileMeta {
	return &FileMeta{Size: size, SHA256: strings.Repeat("cd", 32), Generation: 2, HasMtime: true, MtimeSec: 1700000000}
}

func fileAt(size int64) func(*MemberFacts) {
	return func(f *MemberFacts) { f.KindAtPath, f.File = KindFile, fileMeta(size) }
}

func explicitFolderHere(gen int64) func(*MemberFacts) {
	return func(f *MemberFacts) {
		f.KindAtPath, f.Folder = KindFolder, &FolderMeta{Explicit: true, Generation: gen, HasMtime: true, MtimeSec: 5}
	}
}

func impliedFolderHere(f *MemberFacts) { f.KindAtPath, f.Folder = KindFolder, &FolderMeta{} }

func TestLocate(t *testing.T) {
	cases := []struct {
		name    string
		path    string // default "shoot/IMG_1.CR3"
		members []Member
		facts   []MemberFacts

		wantKind      PathKind
		wantSeq       int
		wantAvailable bool
		wantHolders   int
		wantAway      int
		wantReadErr   error
		wantErr       error
	}{
		{name: "nobody holds the path",
			facts: []MemberFacts{fact(1, 5), fact(2, 5)}, wantKind: KindNone, wantReadErr: ErrNotFound},
		{name: "a file on the second member",
			facts: []MemberFacts{fact(1, 5), fact(2, 5, fileAt(10))}, wantKind: KindFile, wantSeq: 2, wantAvailable: true, wantHolders: 1},
		{name: "a file on an offline member is found, not available",
			facts: []MemberFacts{fact(1, 5), fact(2, 5, fileAt(10), offline)}, wantKind: KindFile, wantSeq: 2, wantHolders: 1, wantAway: 1, wantReadErr: ErrUnavailable},
		{name: "another member offline does not hurt a read",
			facts: []MemberFacts{fact(1, 5, fileAt(10)), fact(2, 5, offline)}, wantKind: KindFile, wantSeq: 1, wantAvailable: true, wantHolders: 1, wantAway: 1},
		{name: "not found although a member is offline: its index rows were read",
			facts: []MemberFacts{fact(1, 5), fact(2, 5, offline)}, wantKind: KindNone, wantAway: 1, wantReadErr: ErrNotFound},
		{name: "a folder spread over two members",
			facts: []MemberFacts{fact(1, 5, impliedFolderHere), fact(2, 5, explicitFolderHere(7))}, wantKind: KindFolder, wantSeq: 1, wantAvailable: true, wantHolders: 2},
		{name: "a folder that lives only on an offline member",
			facts: []MemberFacts{fact(1, 5), fact(2, 5, impliedFolderHere, offline)}, wantKind: KindFolder, wantSeq: 2, wantHolders: 1, wantAway: 1},
		{name: "broken invariant, the same file twice: the lowest seq wins",
			members: mems(2, 1), facts: []MemberFacts{fact(2, 5, fileAt(20)), fact(1, 5, fileAt(10))}, wantKind: KindFile, wantSeq: 1, wantAvailable: true, wantHolders: 2},
		{name: "broken invariant, file and folder: the lowest seq decides",
			facts: []MemberFacts{fact(1, 5, impliedFolderHere), fact(2, 5, fileAt(10))}, wantKind: KindFolder, wantSeq: 1, wantAvailable: true, wantHolders: 1},
		{name: "the pool root is a folder on every member",
			path: "ROOT", facts: []MemberFacts{fact(1, 5), fact(2, 5, offline)}, wantKind: KindFolder, wantSeq: 1, wantAvailable: true, wantHolders: 2, wantAway: 1},
		{name: "a hard proof error fails closed",
			facts: []MemberFacts{fact(1, 5, fileAt(10)), fact(2, 5, hardError("corrupt"))}, wantErr: ErrMemberFailed},
		{name: "a member without facts fails closed",
			members: mems(1, 2), facts: []MemberFacts{fact(1, 5, fileAt(10))}, wantErr: ErrMemberFailed},
		{name: "a file without its index row fails closed",
			facts: []MemberFacts{fact(1, 5, func(f *MemberFacts) { f.KindAtPath = KindFile })}, wantErr: ErrMemberFailed},
		{name: "an invalid path",
			path: "a//b", facts: []MemberFacts{fact(1, 5)}, wantErr: ErrInvalidArgument},
		{name: "a duplicate member",
			members: []Member{mem(1), mem(1)}, facts: []MemberFacts{fact(1, 5)}, wantErr: ErrInvalidArgument},
		{name: "no active member",
			members: []Member{{Seq: 1, DirID: dirOf(1), State: MemberActive, TrashID: testID(9)}}, facts: []MemberFacts{fact(1, 5)}, wantErr: ErrUnavailable},
		{name: "a binned member does not take part",
			members: []Member{{Seq: 1, DirID: dirOf(1), State: MemberActive, TrashID: testID(9)}, mem(2)},
			facts:   []MemberFacts{fact(2, 5, fileAt(10))}, wantKind: KindFile, wantSeq: 2, wantAvailable: true, wantHolders: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.path
			switch path {
			case "":
				path = "shoot/IMG_1.CR3"
			case "ROOT":
				path = ""
			}
			members := tc.members
			if members == nil {
				for _, f := range tc.facts {
					for seq := 1; seq <= 9; seq++ {
						if dirOf(seq) == f.DirID {
							members = append(members, mem(seq))
						}
					}
				}
			}
			loc, err := Locate(path, members, factsOf(tc.facts...))
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("error %v, want %v", err, tc.wantErr)
				}
				var pe *PlaceError
				if !errors.As(err, &pe) {
					t.Fatalf("error is not a *PlaceError: %T", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if loc.Kind != tc.wantKind || loc.Member.Seq != tc.wantSeq || loc.Available != tc.wantAvailable ||
				len(loc.Holders) != tc.wantHolders || len(loc.Unavailable) != tc.wantAway || loc.Degraded() != (tc.wantAway > 0) {
				t.Fatalf("located %+v", loc)
			}
			if rerr := loc.ReadError(path); (tc.wantReadErr == nil) != (rerr == nil) || (rerr != nil && !errors.Is(rerr, tc.wantReadErr)) {
				t.Fatalf("ReadError = %v, want %v", rerr, tc.wantReadErr)
			}
			if loc.Kind == KindFile && loc.File == nil {
				t.Fatal("a located file has no index row")
			}
		})
	}

	// The lowest explicit holder gives the folder its row; an unavailable file read is a 503.
	loc, err := Locate("shoot", mems(1, 2, 3), factsOf(fact(1, 5, impliedFolderHere), fact(2, 5, explicitFolderHere(7)), fact(3, 5, explicitFolderHere(9))))
	if err != nil || loc.Folder == nil || loc.Folder.Generation != 7 {
		t.Fatalf("folder row: %+v %v", loc.Folder, err)
	}
	loc, _ = Locate("a.bin", mems(1), factsOf(fact(1, 5, fileAt(1), offline)))
	if st, retry, ok := ErrorStatus(loc.ReadError("a.bin")); !ok || st != 503 || retry != RetryAfterSeconds {
		t.Fatalf("read of an offline file: %d %d %v", st, retry, ok)
	}
	if st, _, ok := ErrorStatus((Located{Kind: KindNone}).ReadError("x")); !ok || st != 404 {
		t.Fatalf("read of nothing: %d %v", st, ok)
	}
}

func TestActiveMembers(t *testing.T) {
	got := ActiveMembers([]Member{mem(3), {Seq: 2, DirID: dirOf(2), State: MemberActive, TrashID: testID(1)}, mem(1), {Seq: 4, DirID: dirOf(4), State: "retired"}})
	if len(got) != 2 || got[0].Seq != 1 || got[1].Seq != 3 {
		t.Fatalf("ActiveMembers = %+v", got)
	}
}

func child(name string, size int64) Child {
	return Child{Name: name, Kind: KindFile, File: fileMeta(size), Attrs: json.RawMessage(`{"mtime":{"seconds":1,"nanoseconds":0}}`)}
}

func dir(name string) Child { return Child{Name: name, Kind: KindFolder, Folder: &FolderMeta{}} }

func explicitDir(name string, gen int64) Child {
	return Child{Name: name, Kind: KindFolder, Folder: &FolderMeta{Explicit: true, Generation: gen}, Attrs: json.RawMessage(`{"mode":493}`)}
}

func listing(seq int, children []Child, opts ...func(*MemberFacts)) MemberListing {
	f := fact(seq, 5, opts...)
	if f.KindAtPath == KindNone && f.Error == "" {
		f.KindAtPath, f.Folder = KindFolder, &FolderMeta{}
	}
	f.StoreID = sid(seq)
	return MemberListing{MemberFacts: f, Children: children}
}

func summary(l Listing) string {
	var parts []string
	for _, e := range l.Entries {
		mark := ""
		if !e.Available {
			mark = "!"
		}
		holders := ""
		for _, id := range append([]string{e.DirID}, e.Members...) {
			for seq := 1; seq <= 9; seq++ {
				if dirOf(seq) == id {
					holders += fmt.Sprint(seq)
				}
			}
		}
		parts = append(parts, fmt.Sprintf("%s:%s%s@%s", e.Kind, e.Name, mark, holders))
	}
	return strings.Join(parts, " ")
}

func TestMergeListing(t *testing.T) {
	// Entry holders read "@<file member>" for a file and "@<lowest><all members>" for a folder.
	cases := []struct {
		name    string
		members []Member
		parts   []MemberListing
		want    string
		away    int
	}{
		{name: "union, folders first, names byte-wise",
			parts: []MemberListing{
				listing(1, []Child{child("b.txt", 1), dir("zeta"), child("Z.txt", 1)}),
				listing(2, []Child{child("a.txt", 2), dir("alpha")}),
			},
			want: "folder:alpha@22 folder:zeta@11 file:Z.txt@1 file:a.txt@2 file:b.txt@1"},
		{name: "a folder on both members is one entry tagged with both",
			parts: []MemberListing{listing(1, []Child{dir("shoot")}), listing(2, []Child{dir("shoot"), dir("other")})},
			want:  "folder:other@22 folder:shoot@112"},
		{name: "files of an offline member are listed, not available",
			parts: []MemberListing{listing(1, []Child{child("a.txt", 1), dir("both")}), listing(2, []Child{child("b.txt", 1), dir("both"), dir("only2")}, offline)},
			want:  "folder:both@112 folder:only2!@22 file:a.txt@1 file:b.txt!@2", away: 1},
		{name: "a folder held only by offline members is not available",
			parts: []MemberListing{listing(1, nil), listing(2, []Child{dir("x")}, offline), listing(3, []Child{dir("x")}, offline)},
			want:  "folder:x!@223", away: 2},
		{name: "broken invariant, the same file on two members: the lowest seq wins",
			members: mems(2, 1),
			parts:   []MemberListing{listing(2, []Child{child("dup.bin", 20)}), listing(1, []Child{child("dup.bin", 10)})},
			want:    "file:dup.bin@1"},
		{name: "broken invariant, file against folder: the lowest seq wins",
			parts: []MemberListing{listing(1, []Child{child("x", 1), dir("y")}), listing(2, []Child{dir("x"), child("y", 1)})},
			want:  "folder:y@11 file:x@1"},
		{name: "one member reporting a folder twice (implied, then explicit) stays one entry",
			parts: []MemberListing{listing(1, []Child{dir("a"), explicitDir("a", 4)})},
			want:  "folder:a@11"},
		{name: "empty folder",
			parts: []MemberListing{listing(1, nil), listing(2, nil)}, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			members := tc.members
			if members == nil {
				for i := range tc.parts {
					members = append(members, mem(i+1))
				}
			}
			got, err := MergeListing("shoot", members, ListFacts{Members: tc.parts})
			if err != nil {
				t.Fatal(err)
			}
			if summary(got) != tc.want || len(got.UnavailableMembers) != tc.away || got.Degraded != (tc.away > 0) || got.Entries == nil {
				t.Fatalf("got  %q away=%v\nwant %q away=%d", summary(got), got.UnavailableMembers, tc.want, tc.away)
			}
			if got.Self.Kind != KindFolder || len(got.MemberStores) != len(members) {
				t.Fatalf("self=%+v stores=%v", got.Self, got.MemberStores)
			}
		})
	}

	// Details of the merged entries.
	got, err := MergeListing("", mems(1, 2), ListFacts{Members: []MemberListing{
		listing(1, []Child{dir("a"), child("dup.bin", 10)}),
		listing(2, []Child{explicitDir("a", 4), child("dup.bin", 20), child("f.bin", 7)}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	a, dup, f := got.Entries[0], got.Entries[1], got.Entries[2]
	if a.Folder == nil || !a.Folder.Explicit || a.Folder.Generation != 4 || string(a.Attrs) != `{"mode":493}` || a.File != nil {
		t.Fatalf("an explicit holder must give the merged folder its row: %+v", a)
	}
	if dup.File.Size != 10 || dup.DirID != dirOf(1) || len(dup.Members) != 0 {
		t.Fatalf("duplicate file entry: %+v", dup)
	}
	if f.File.Size != 7 || f.DirID != dirOf(2) || len(f.Attrs) == 0 || f.Folder != nil {
		t.Fatalf("file entry: %+v", f)
	}
	if got.MemberStores[dirOf(2)] != sid(2) {
		t.Fatalf("member stores: %v", got.MemberStores)
	}
	// Entries are copies: changing the result leaves the input alone.
	f.File.Size = 99

	// The listed path is a file, or nothing: no entries, Self says which.
	isFile, err := MergeListing("a.bin", mems(1, 2), ListFacts{Members: []MemberListing{
		{MemberFacts: fact(1, 5, fileAt(3))}, {MemberFacts: fact(2, 5)},
	}})
	if err != nil || isFile.Self.Kind != KindFile || len(isFile.Entries) != 0 {
		t.Fatalf("listing a file: %+v %v", isFile, err)
	}
	missing, err := MergeListing("nope", mems(1), ListFacts{Members: []MemberListing{{MemberFacts: fact(1, 5)}}})
	if err != nil || missing.Self.Kind != KindNone || len(missing.Entries) != 0 {
		t.Fatalf("listing nothing: %+v %v", missing, err)
	}

	// A member with a hard error, or without a listing, fails the whole listing.
	_, err = MergeListing("", mems(1, 2), ListFacts{Members: []MemberListing{listing(1, []Child{child("a", 1)}), listing(2, nil, hardError("conflict"))}})
	if !errors.Is(err, ErrMemberFailed) {
		t.Fatalf("hard error: %v", err)
	}
	if _, err = MergeListing("", mems(1, 2), ListFacts{Members: []MemberListing{listing(1, nil)}}); !errors.Is(err, ErrMemberFailed) {
		t.Fatalf("missing member: %v", err)
	}
}

func TestDecodeListFacts(t *testing.T) {
	good := fmt.Sprintf(`{"members":[{"dir_id":%q,"proven":true,"unavailable":false,"kind_at_path":"folder",
		"folder":{"explicit":true,"generation":4,"has_mtime":true,"mtime_sec":9},"store_id":%q,"online":true,"writable":true,"available_bytes":7,
		"children":[{"name":"a.bin","kind":"file","file":{"size":3,"sha256":"ab","generation":2,"has_mtime":false,"mtime_sec":-1},"attrs":{"mode":420}},
		            {"name":"sub","kind":"folder","folder":{"explicit":false,"generation":0,"has_mtime":false,"mtime_sec":-1}}]},
		{"dir_id":%q,"proven":false,"unavailable":false,"error":"not_found","error_message":"member directory is in the bin"}]}`,
		dirOf(1), sid(1), dirOf(2))
	lf, err := DecodeListFacts([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	m := lf.Members[0]
	if m.Proof() != ProofProven || m.Folder == nil || !m.Folder.Explicit || m.Folder.MtimeSec != 9 || m.StoreID != sid(1) || m.AvailableBytes != 7 ||
		len(m.Children) != 2 || m.Children[0].File.Size != 3 || string(m.Children[0].Attrs) != `{"mode":420}` || m.Children[1].Kind != KindFolder {
		t.Fatalf("decoded member: %+v", m)
	}
	if e := lf.Members[1]; e.Proof() != ProofError || e.Error != "not_found" || e.ErrorMessage == "" || e.KindAtPath != KindNone {
		t.Fatalf("decoded error member: %+v", e)
	}
	if f := lf.Facts(); len(f.Members) != 2 || f.Members[0].DirID != dirOf(1) {
		t.Fatalf("Facts(): %+v", f)
	}
	member := func(children string) string {
		return fmt.Sprintf(`{"members":[{"dir_id":%q,"proven":true,"kind_at_path":"folder","children":[%s]}]}`, dirOf(1), children)
	}
	for name, bad := range map[string]string{
		"not json":            `{`,
		"malformed dir_id":    `{"members":[{"dir_id":"x"}]}`,
		"member twice":        fmt.Sprintf(`{"members":[{"dir_id":%q},{"dir_id":%q}]}`, dirOf(1), dirOf(1)),
		"unknown kind":        fmt.Sprintf(`{"members":[{"dir_id":%q,"kind_at_path":"socket"}]}`, dirOf(1)),
		"empty child name":    member(`{"name":"","kind":"folder"}`),
		"child name with /":   member(`{"name":"a/b","kind":"folder"}`),
		"child named ..":      member(`{"name":"..","kind":"folder"}`),
		"file without a row":  member(`{"name":"a","kind":"file"}`),
		"negative size":       member(`{"name":"a","kind":"file","file":{"size":-1}}`),
		"unknown child kind":  member(`{"name":"a","kind":"link"}`),
		"child without kind":  member(`{"name":"a"}`),
		"overlong child name": member(fmt.Sprintf(`{"name":%q,"kind":"folder"}`, strings.Repeat("n", 256))),
	} {
		if _, err := DecodeListFacts([]byte(bad)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPathProbeArgsAsksForNoPlacementFacts(t *testing.T) {
	a := PathProbeArgs("shoot/IMG_1.CR3")
	if a.RelPath != "shoot/IMG_1.CR3" || a.HasStem || a.HasGroup {
		t.Fatalf("PathProbeArgs = %+v", a)
	}
	if f := FileProbeArgs(Settings{}, "a/b.c"); !f.HasStem || !f.HasGroup {
		t.Fatalf("FileProbeArgs = %+v", f)
	}
	if d := FolderProbeArgs(Settings{}, "a/b"); d.HasStem || !d.HasGroup {
		t.Fatalf("FolderProbeArgs = %+v", d)
	}
}
