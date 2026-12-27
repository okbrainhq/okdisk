package pool

import (
	"reflect"
	"testing"
)

func TestHidesCovers(t *testing.T) {
	h := Hides{dirOf(2): {"shoot-a", "b/c"}}
	for path, want := range map[string]bool{
		"shoot-a": true, "shoot-a/x.CR3": true, "shoot-a/sub/y": true,
		"shoot-ab": false, "shoot": false, "": false, "b": false, "b/c": true, "b/c/d": true, "b/cc": false,
	} {
		if got := h.Covers(dirOf(2), path); got != want {
			t.Errorf("Covers(member 2, %q) = %v, want %v", path, got, want)
		}
	}
	if h.Covers(dirOf(1), "shoot-a/x.CR3") {
		t.Error("a hide filter is about one member only")
	}
	var none Hides
	if none.Covers(dirOf(1), "x") {
		t.Error("no filters cover nothing")
	}
}

func TestHidesFilterFacts(t *testing.T) {
	h := Hides{dirOf(2): {"shoot-a"}}
	held := func(f *MemberFacts) { f.Held = true }

	// The probed path is below the hidden prefix: member 2 holds "nothing" and takes no new data
	// there; member 1 is untouched.
	args := FileProbeArgs(Settings{}, "shoot-a/IMG_1.CR3")
	facts := factsOf(fact(1, 10, stem(1), group(2)), fact(2, 10, fileHere, stem(3), group(40), explicit))
	h.FilterFacts(args, &facts)
	want := factsOf(fact(1, 10, stem(1), group(2)), fact(2, 10, held))
	if !reflect.DeepEqual(facts, want) {
		t.Fatalf("below the prefix:\n got %+v\nwant %+v", facts, want)
	}
	if facts.Members[1].Usable() || !facts.Members[0].Usable() {
		t.Fatal("the held member must not be usable for this path; the other one must be")
	}
	// Placement therefore goes to member 1, although member 2 held the whole group.
	if pl, err := Place(Settings{}, "shoot-a/IMG_1.CR3", 1, mems(1, 2), facts); err != nil || pl.Member.Seq != 1 {
		t.Fatalf("placement under a hidden prefix: %+v %v", pl, err)
	}

	// The probed path is the prefix itself: a file that shares its stem next to it still counts.
	args = FileProbeArgs(Settings{}, "shoot-a")
	facts = factsOf(fact(2, 10, folderHere, stem(1), group(5)))
	h.FilterFacts(args, &facts)
	if f := facts.Members[0]; f.KindAtPath != KindNone || !f.Held || f.StemFiles != 1 || f.GroupFiles != 5 {
		t.Fatalf("the prefix itself: %+v", f)
	}

	// A file above a hidden path is hidden with it.
	args = PathProbeArgs("shoot-a/x/y")
	facts = factsOf(fact(2, 10, fileAbove))
	h.FilterFacts(args, &facts)
	if f := facts.Members[0]; f.FileAtAncestor || !f.Held {
		t.Fatalf("file at a hidden ancestor: %+v", f)
	}

	// Outside the prefix nothing changes, also for an ancestor of it.
	for _, path := range []string{"shoot-b/x", "shoot-ab", ""} {
		args = PathProbeArgs(path)
		facts = factsOf(fact(2, 10, folderHere))
		h.FilterFacts(args, &facts)
		if f := facts.Members[0]; f.KindAtPath != KindFolder || f.Held {
			t.Fatalf("%q is not hidden: %+v", path, f)
		}
	}
}

func TestHidesFilterListFacts(t *testing.T) {
	h := Hides{dirOf(2): {"shoot-a", "keep/old"}}

	// The root: member 2's child "shoot-a" is hidden, everything else stays.
	lf := ListFacts{Members: []MemberListing{
		listing(1, []Child{dir("shoot-a"), child("root.txt", 1)}, impliedFolderHere),
		listing(2, []Child{dir("shoot-a"), dir("shoot-b"), dir("keep")}, impliedFolderHere),
	}}
	h.FilterListFacts("", &lf)
	l, err := MergeListing("", mems(1, 2), lf)
	if err != nil {
		t.Fatal(err)
	}
	if got := summary(l); got != "folder:keep@22 folder:shoot-a@11 folder:shoot-b@22 file:root.txt@1" {
		t.Fatalf("root listing: %s", got)
	}

	// A folder below the prefix: member 2 has nothing there at all.
	lf = ListFacts{Members: []MemberListing{
		{MemberFacts: fact(1, 5)},
		listing(2, []Child{child("IMG_1.CR3", 1)}, impliedFolderHere),
	}}
	h.FilterListFacts("shoot-a", &lf)
	if l, err = MergeListing("shoot-a", mems(1, 2), lf); err != nil || l.Self.Kind != KindNone {
		t.Fatalf("a folder that only a hidden member holds must be gone: %+v %v", l.Self, err)
	}

	// The parent of a hidden prefix stays a folder; only the hidden child goes.
	lf = ListFacts{Members: []MemberListing{
		{MemberFacts: fact(1, 5)},
		listing(2, []Child{dir("old"), child("new.txt", 1)}, impliedFolderHere),
	}}
	h.FilterListFacts("keep", &lf)
	if l, err = MergeListing("keep", mems(1, 2), lf); err != nil || summary(l) != "file:new.txt@2" {
		t.Fatalf("the parent of a hidden prefix: %s %v", summary(l), err)
	}
}
