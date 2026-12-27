package pool

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// The placement group override of an upload (X-OkDisk-Group, plan §5 "Phase 6"): pure tests of
// PlaceInGroup and of the arguments its probe is made with.

func TestParseGroup(t *testing.T) {
	for _, ok := range []string{"shoot-a", "2026/shoot-a", "a/b/c", ".hidden", "with space/x"} {
		if got, err := ParseGroup(ok); err != nil || got != ok {
			t.Fatalf("ParseGroup(%q) = %q, %v", ok, got, err)
		}
	}
	bad := []string{"", "/", "/shoot-a", "shoot-a/", "a//b", ".", "..", "a/../b", "a/./b", "a\\b", "a\x00b", "a\nb",
		"\xff\xfe", strings.Repeat("x", MaxSegmentBytes+1), strings.Repeat("ab/", 400) + "c"}
	for _, v := range bad {
		if _, err := ParseGroup(v); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("ParseGroup(%q): %v, want ErrInvalidArgument", v, err)
		}
		if st, _, _ := ErrorStatus(func() error { _, err := ParseGroup(v); return err }()); st != 400 {
			t.Fatalf("ParseGroup(%q) maps to %d, want 400", v, st)
		}
	}
}

func TestFileProbeArgsInGroup(t *testing.T) {
	args := FileProbeArgsInGroup("2026/day-2/jpg/IMG_7.JPG", "2026/day-1")
	// The path and the stem are the file's own; only the group facts are counted elsewhere.
	if args.RelPath != "2026/day-2/jpg/IMG_7.JPG" || !args.HasStem || args.Stem.Folder != "2026/day-2/jpg" || args.Stem.Stem != "IMG_7" {
		t.Fatalf("path and stem must stay the file's own: %+v", args)
	}
	if !args.HasGroup || args.GroupPrefix != "2026/day-1" || args.Group != GroupBounds("2026/day-1") {
		t.Fatalf("group must be the override: %+v", args)
	}
	if !args.Group.Contains("2026/day-1/raw/IMG_1.CR3") || args.Group.Contains("2026/day-2/jpg/IMG_7.JPG") || args.Group.Contains("2026/day-10/x") {
		t.Fatalf("group range: %+v", args.Group)
	}
	// Without an override the group is the parent folder (group_depth 0).
	if def := FileProbeArgs(Settings{}, "2026/day-2/jpg/IMG_7.JPG"); def.GroupPrefix != "2026/day-2/jpg" {
		t.Fatalf("default group: %q", def.GroupPrefix)
	}
}

func TestPlaceInGroup(t *testing.T) {
	s := Settings{ReserveBytes: reserve}
	path := "day-2/IMG_7.JPG"
	cases := []struct {
		name        string
		facts       Facts
		wantSeq     int
		wantReason  Reason
		wantSpilled bool
		wantErr     error
	}{
		// The facts below are what a probe made with the override reports: group counts are
		// those of the override folder, not of day-2.
		{"the member holding most of the group", factsOf(fact(1, 90), fact(2, 10, group(40)), fact(3, 50, group(3))), 2, ReasonGroup, false, nil},
		{"ties go to the lower seq", factsOf(fact(1, 10, group(5)), fact(2, 90, group(5))), 1, ReasonGroup, false, nil},
		{"an explicit group folder counts when nobody holds files", factsOf(fact(1, 90), fact(2, 10, explicit)), 2, ReasonGroupFolder, false, nil},
		{"an unknown group is a new group: most room", factsOf(fact(1, 10), fact(2, 90)), 2, ReasonSpread, false, nil},
		{"the stem of the file's own folder still comes first", factsOf(fact(1, 10, stem(1)), fact(2, 90, group(40))), 1, ReasonStem, false, nil},
		{"an existing path is overwritten in place", factsOf(fact(1, 10, fileHere), fact(2, 90, group(40))), 1, ReasonExisting, false, nil},
		{"an existing path on an offline member is never written elsewhere", factsOf(fact(1, 10, fileHere, offline), fact(2, 90, group(40))), 0, "", false, ErrUnavailable},
		{"a folder at the path is a conflict whatever the group", factsOf(fact(1, 10, folderHere), fact(2, 90, group(40))), 0, "", false, ErrConflict},
		{"a file above the path is a conflict whatever the group", factsOf(fact(1, 10, fileAbove), fact(2, 90, group(40))), 0, "", false, ErrConflict},
		{"the group's member is full: spill", factsOf(fact(1, 90), fact(2, 1, group(40))), 1, ReasonSpread, true, nil},
		{"the group's member is offline: skipped", factsOf(fact(1, 90), fact(2, 10, group(40), offline)), 1, ReasonSpread, false, nil},
		{"nobody has room", factsOf(fact(1, 1), fact(2, 1, group(40))), 0, "", false, ErrNoSpace},
	}
	for _, tc := range cases {
		got, err := PlaceInGroup(s, path, 10, mems(1, 2, 3)[:len(tc.facts.Members)], tc.facts, "day-1")
		if tc.wantErr != nil {
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("%s: error %v, want %v", tc.name, err, tc.wantErr)
			}
			continue
		}
		if err != nil || got.Member.Seq != tc.wantSeq || got.Reason != tc.wantReason || got.Spilled != tc.wantSpilled {
			t.Fatalf("%s: got member %d (%s, spilled %v) %v, want member %d (%s, spilled %v)",
				tc.name, got.Member.Seq, got.Reason, got.Spilled, err, tc.wantSeq, tc.wantReason, tc.wantSpilled)
		}
	}
	if _, err := PlaceInGroup(s, path, 10, mems(1), factsOf(fact(1, 90)), "../x"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("an invalid group must be refused: %v", err)
	}
}

// The group changes which member is chosen and nothing else: the same facts place differently
// with and without it, and the parent folder of the file is only taken as present on the member
// when the group that was counted is that parent.
func TestPlaceInGroupOnlyChangesTheMember(t *testing.T) {
	s := Settings{ReserveBytes: reserve}
	path := "day-2/IMG_7.JPG"
	facts := factsOf(fact(1, 90), fact(2, 10, group(40)))
	got, err := PlaceInGroup(s, path, 10, mems(1, 2), facts, "day-1")
	if err != nil || got.Member.Seq != 2 {
		t.Fatalf("with the group: %+v %v", got, err)
	}
	if got.ParentOnMember {
		t.Fatal("files under another folder do not prove that the file's parent exists on the member")
	}
	// The same counts under the file's own parent do prove it.
	if own, err := PlaceInGroup(s, path, 10, mems(1, 2), facts, "day-2"); err != nil || !own.ParentOnMember {
		t.Fatalf("group == parent: %+v %v", own, err)
	}
	// Without the group the files of a folder spread: the most room wins, and member 1 is not
	// known to hold the parent.
	if def, err := Place(s, path, 10, mems(1, 2), facts); err != nil || def.ParentOnMember || def.Member.Seq != 1 || def.Reason != ReasonSpread {
		t.Fatalf("Place must keep its meaning: %+v %v", def, err)
	}
}

// Planner.UploadInGroup probes with the override and falls back to Upload without one.
func TestPlannerUploadInGroup(t *testing.T) {
	core := newFakeCore(1, 2)
	// Member 2 holds the shoot of day 1; member 1 has started day 2.
	core.put(2, "day-1/IMG_1.CR3", "day-1/IMG_2.CR3", "day-1/IMG_3.CR3")
	core.put(1, "day-2/IMG_5.CR3")
	core.member(1).avail = 50 * gib // member 2 has the most room
	p := &Pool{ID: testID(1), Name: "raw", State: StateLive, Settings: Settings{ReserveBytes: reserve}, Members: mems(1, 2)}
	var probed []ProbeArgs
	pl := Planner{Pool: p, Probe: func(req ProbeRequest) (Facts, error) {
		probed = append(probed, req.Args)
		return core.Probe(context.Background(), req)
	}}

	got, err := pl.UploadInGroup("day-2/IMG_7.CR3", 10, "")
	if err != nil || got.Member.Seq != 2 || got.Reason != ReasonSpread {
		t.Fatalf("without a group the file goes where the room is: %+v %v", got, err)
	}
	got, err = pl.UploadInGroup("day-3/IMG_7.CR3", 10, "day-2")
	if err != nil || got.Member.Seq != 1 || got.Reason != ReasonGroup {
		t.Fatalf("with the group the file follows the group: %+v %v", got, err)
	}
	if len(probed) != 2 || probed[0].GroupPrefix != "day-2" || probed[1].GroupPrefix != "day-2" || probed[1].RelPath != "day-3/IMG_7.CR3" {
		t.Fatalf("probes: %+v", probed)
	}
	// The stem still wins: a sidecar goes with its raw file, whatever the group says.
	if got, err = pl.UploadInGroup("day-1/IMG_1.xmp", 10, "day-2"); err != nil || got.Member.Seq != 2 || got.Reason != ReasonStem {
		t.Fatalf("stem before group: %+v %v", got, err)
	}
	if _, err = pl.UploadInGroup("day-2/IMG_7.CR3", 10, "day-1/"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("invalid group: %v", err)
	}
}
