package pool

import (
	"sort"
	"strings"
	"testing"
)

func TestStem(t *testing.T) {
	cases := []struct{ name, want string }{
		// The examples of §3.4: all share one stem.
		{"IMG_1234.CR3", "IMG_1234"},
		{"IMG_1234.xmp", "IMG_1234"},
		{"IMG_1234.CR3.xmp", "IMG_1234"},
		{"IMG_1234.JPG", "IMG_1234"},
		{"IMG_1234", "IMG_1234"},
		// Multiple dots: only the first one counts.
		{"archive.tar.gz", "archive"},
		{"a.b.c.d", "a"},
		{"a..b", "a"},
		{"IMG_1234.", "IMG_1234"},
		{"a.", "a"},
		// A name starting with '.' is its own stem.
		{".DS_Store", ".DS_Store"},
		{".hidden.txt", ".hidden.txt"},
		{"._IMG_1234.CR3", "._IMG_1234.CR3"},
		{"...", "..."},
		{".a", ".a"},
		// Prefix is not stem.
		{"IMG_1", "IMG_1"},
		{"IMG_12.CR3", "IMG_12"},
		// Case and spaces are kept; nothing is normalised.
		{"img_1234.cr3", "img_1234"},
		{"My Photo 1.raw", "My Photo 1"},
		{" lead.txt", " lead"},
		// Unicode: bytes are kept, only the ASCII dot splits.
		{"写真.raw", "写真"},
		{"写真.raw.xmp", "写真"},
		{"café.jpg", "café"},
		{"café.jpg", "café"}, // NFD stays NFD
		{"名前．txt", "名前．txt"},   // fullwidth full stop is not a dot
		{"🎞.mov", "🎞"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := Stem(tc.name); got != tc.want {
			t.Errorf("Stem(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestSplitPathAndPathStem(t *testing.T) {
	cases := []struct{ path, folder, name, stem string }{
		{"IMG_1.CR3", "", "IMG_1.CR3", "IMG_1"},
		{"shoot-a/IMG_1.CR3", "shoot-a", "IMG_1.CR3", "IMG_1"},
		{"2026/shoot-a/raw/IMG_1.CR3.xmp", "2026/shoot-a/raw", "IMG_1.CR3.xmp", "IMG_1"},
		{"v1.2/notes.txt", "v1.2", "notes.txt", "notes"}, // a dot in a folder name is not a stem boundary
		{"a.b/c", "a.b", "c", "c"},
		{".config/.env", ".config", ".env", ".env"},
		{"写真/東京.raw", "写真", "東京.raw", "東京"},
	}
	for _, tc := range cases {
		folder, name := SplitPath(tc.path)
		if folder != tc.folder || name != tc.name {
			t.Errorf("SplitPath(%q) = %q, %q", tc.path, folder, name)
		}
		f2, stem := PathStem(tc.path)
		if f2 != tc.folder || stem != tc.stem {
			t.Errorf("PathStem(%q) = %q, %q", tc.path, f2, stem)
		}
	}
}

func TestSameStem(t *testing.T) {
	same := [][2]string{
		{"a/IMG_1234.CR3", "a/IMG_1234.xmp"},
		{"a/IMG_1234.CR3", "a/IMG_1234.CR3.xmp"},
		{"a/IMG_1234", "a/IMG_1234.JPG"},
		{"IMG_1234.CR3", "IMG_1234.JPG"}, // root level
		{"a/b/写真.raw", "a/b/写真.xmp"},
		{"a/.env", "a/.env"},
	}
	different := [][2]string{
		{"a/IMG_1.CR3", "a/IMG_12.CR3"},      // shared prefix, different stem
		{"a/IMG_1", "a/IMG_12"},              //
		{"a/IMG_1234.CR3", "b/IMG_1234.CR3"}, // same stem, other folder
		{"a/IMG_1234.CR3", "a/b/IMG_1234.xmp"},
		{"IMG_1234.CR3", "a/IMG_1234.CR3"},
		{"a/IMG_1234.CR3", "a/img_1234.CR3"}, // case matters
		{"a/.env", "a/.env.local"},           // dot names are their own stem
		{"a/.hidden.txt", "a/.hidden.bak"},
		{"a/café.jpg", "a/café.jpg"}, // NFC vs NFD: different bytes
	}
	for _, p := range same {
		if !SameStem(p[0], p[1]) || !SameStem(p[1], p[0]) {
			t.Errorf("SameStem(%q, %q) = false", p[0], p[1])
		}
	}
	for _, p := range different {
		if SameStem(p[0], p[1]) || SameStem(p[1], p[0]) {
			t.Errorf("SameStem(%q, %q) = true", p[0], p[1])
		}
	}
}

func TestGroupFolder(t *testing.T) {
	cases := []struct {
		path  string
		depth int
		want  string
	}{
		// depth 0: the parent folder.
		{"IMG.CR3", 0, ""},
		{"shoot/IMG.CR3", 0, "shoot"},
		{"shoot/raw/IMG.CR3", 0, "shoot/raw"},
		{"2026/shoot/raw/IMG.CR3", 0, "2026/shoot/raw"},
		// depth N: the first N segments of the parent path.
		{"shoot/raw/IMG.CR3", 1, "shoot"},
		{"shoot/jpg/IMG.JPG", 1, "shoot"},
		{"2026/shoot/raw/IMG.CR3", 1, "2026"},
		{"2026/shoot/raw/IMG.CR3", 2, "2026/shoot"},
		{"2026/shoot/raw/IMG.CR3", 3, "2026/shoot/raw"},
		// Fewer segments than N: the whole parent.
		{"2026/shoot/raw/IMG.CR3", 4, "2026/shoot/raw"},
		{"shoot/IMG.CR3", 2, "shoot"},
		{"shoot/IMG.CR3", MaxGroupDepth, "shoot"},
		// Root-level files: the pool root at every depth.
		{"IMG.CR3", 1, ""},
		{"IMG.CR3", 5, ""},
		// The file name is never part of the group, even when N reaches it.
		{"a/b", 2, "a"},
		// A negative depth behaves like 0 (Settings.Validate refuses it anyway).
		{"shoot/raw/IMG.CR3", -1, "shoot/raw"},
		// Unicode and dots in folder names.
		{"写真/東京/IMG.CR3", 1, "写真"},
		{"v1.2/a.b/IMG.CR3", 1, "v1.2"},
	}
	for _, tc := range cases {
		if got := GroupFolder(tc.path, tc.depth); got != tc.want {
			t.Errorf("GroupFolder(%q, %d) = %q, want %q", tc.path, tc.depth, got, tc.want)
		}
	}
}

func TestFolderGroup(t *testing.T) {
	cases := []struct {
		folder string
		depth  int
		want   string
	}{
		{"shoot", 0, "shoot"}, // depth 0: a new folder is its own, new group
		{"shoot/raw", 0, "shoot/raw"},
		{"shoot", 1, "shoot"},
		{"shoot/raw", 1, "shoot"}, // depth 1: sub-folders stay with the shoot
		{"shoot/raw/sub", 2, "shoot/raw"},
		{"shoot", 3, "shoot"},
	}
	for _, tc := range cases {
		got := FolderGroup(tc.folder, tc.depth)
		if got != tc.want {
			t.Errorf("FolderGroup(%q, %d) = %q, want %q", tc.folder, tc.depth, got, tc.want)
		}
		// A folder's group is the group of the files that will be put inside it.
		if viaFile := GroupFolder(tc.folder+"/file.bin", tc.depth); viaFile != got {
			t.Errorf("FolderGroup(%q, %d) = %q but a file inside has group %q", tc.folder, tc.depth, got, viaFile)
		}
	}
}

func TestStemBounds(t *testing.T) {
	cases := []struct {
		path     string
		folder   string
		stem     string
		point    string
		hasRange bool
		lo, hi   string
	}{
		{"shoot-a/IMG_1234.CR3", "shoot-a", "IMG_1234", "shoot-a/IMG_1234", true, "shoot-a/IMG_1234.", "shoot-a/IMG_1234/"},
		{"shoot-a/IMG_1234", "shoot-a", "IMG_1234", "shoot-a/IMG_1234", true, "shoot-a/IMG_1234.", "shoot-a/IMG_1234/"},
		{"shoot-a/IMG_1234.CR3.xmp", "shoot-a", "IMG_1234", "shoot-a/IMG_1234", true, "shoot-a/IMG_1234.", "shoot-a/IMG_1234/"},
		{"IMG_1234.CR3", "", "IMG_1234", "IMG_1234", true, "IMG_1234.", "IMG_1234/"}, // root level: no leading slash
		{"a/b/c/x.tar.gz", "a/b/c", "x", "a/b/c/x", true, "a/b/c/x.", "a/b/c/x/"},
		{"写真/東京.raw", "写真", "東京", "写真/東京", true, "写真/東京.", "写真/東京/"},
		// Dot names are their own stem: point lookup only.
		{"shoot-a/.DS_Store", "shoot-a", ".DS_Store", "shoot-a/.DS_Store", false, "", ""},
		{".hidden.txt", "", ".hidden.txt", ".hidden.txt", false, "", ""},
	}
	for _, tc := range cases {
		s := StemBounds(tc.path)
		if s.Folder != tc.folder || s.Stem != tc.stem || s.Point != tc.point || s.HasRange != tc.hasRange ||
			s.Range.Lo != tc.lo || s.Range.Hi != tc.hi || s.Range.Unbounded {
			t.Errorf("StemBounds(%q) = %+v", tc.path, s)
		}
	}
	// '/' is the byte right after '.', so [STEM., STEM/) is exactly "every key starting with STEM.".
	if '.'+1 != '/' || '/'+1 != '0' {
		t.Fatal("the range bounds rely on '.' < '/' < '0' being consecutive bytes")
	}
}

// index is a toy copy of the catalog index of one member: live file paths, byte-sorted.
type index []string

func newIndex(paths ...string) index {
	ix := append(index(nil), paths...)
	sort.Strings(ix) // Go compares strings byte-wise, like memcmp
	return ix
}

// scan returns the keys inside r, as an index range scan would.
func (ix index) scan(r KeyRange) []string {
	var out []string
	for _, k := range ix {
		if r.Contains(k) {
			out = append(out, k)
		}
	}
	return out
}

// stemFiles runs the scan of §3.5 the way the bridge has to: point lookup plus range scan,
// keeping only rows in the folder itself.
func (ix index) stemFiles(s StemScan) []string {
	var out []string
	for _, k := range ix {
		if k == s.Point || (s.HasRange && s.Range.Contains(k) && !strings.Contains(strings.TrimPrefix(k, s.Folder+"/"), "/")) {
			out = append(out, k)
		}
	}
	return out
}

func TestStemScanAgainstAnIndex(t *testing.T) {
	ix := newIndex(
		"shoot-a/IMG_1",
		"shoot-a/IMG_1.CR3",
		"shoot-a/IMG_1.CR3.xmp",
		"shoot-a/IMG_1.xmp",
		"shoot-a/IMG_1.",
		"shoot-a/IMG_1-edit.jpg", // '-' sorts before '.'
		"shoot-a/IMG_1 copy.CR3", // ' ' sorts before '.'
		"shoot-a/IMG_10.CR3",     // shares a prefix, not the stem
		"shoot-a/IMG_12.CR3",
		"shoot-a/IMG_12",
		"shoot-a/IMG_1_b.CR3",
		"shoot-a/IMG_1é.CR3",
		"shoot-a/IMG_1.d/inner.CR3", // inside a sub-folder named "IMG_1.d": not in this folder
		"shoot-a/IMG_1/inner.CR3",   // inside a sub-folder named "IMG_1"
		"shoot-a/IMG_2.CR3",
		"shoot-a/.IMG_1.CR3",
		"shoot-a/img_1.CR3",
		"shoot-b/IMG_1.CR3", // same stem, other folder
		"shoot-a2/IMG_1.CR3",
		"shoot-a",   // cannot coexist with shoot-a/... in a real index; harmless here
		"IMG_1.CR3", // root level
		"IMG_1",
		"IMG_12.CR3",
		"zz/shoot-a/IMG_1.CR3",
	)

	t.Run("folder stem", func(t *testing.T) {
		s := StemBounds("shoot-a/IMG_1.JPG")
		want := []string{"shoot-a/IMG_1", "shoot-a/IMG_1.", "shoot-a/IMG_1.CR3", "shoot-a/IMG_1.CR3.xmp", "shoot-a/IMG_1.xmp"}
		checkStemScan(t, ix, s, want)
		// The raw range also returns the sub-folder row, which the bridge has to skip.
		raw := ix.scan(s.Range)
		if !contains(raw, "shoot-a/IMG_1.d/inner.CR3") || contains(raw, "shoot-a/IMG_1/inner.CR3") ||
			contains(raw, "shoot-a/IMG_12.CR3") || contains(raw, "shoot-a/IMG_1") {
			t.Fatalf("raw range scan = %v", raw)
		}
	})

	t.Run("IMG_1 vs IMG_12", func(t *testing.T) {
		checkStemScan(t, ix, StemBounds("shoot-a/IMG_12.xmp"), []string{"shoot-a/IMG_12", "shoot-a/IMG_12.CR3"})
		checkStemScan(t, ix, StemBounds("shoot-a/IMG_10.xmp"), []string{"shoot-a/IMG_10.CR3"})
	})

	t.Run("root level", func(t *testing.T) {
		checkStemScan(t, ix, StemBounds("IMG_1.xmp"), []string{"IMG_1", "IMG_1.CR3"})
	})

	t.Run("dot name", func(t *testing.T) {
		checkStemScan(t, ix, StemBounds("shoot-a/.IMG_1.CR3"), []string{"shoot-a/.IMG_1.CR3"})
		checkStemScan(t, ix, StemBounds("shoot-a/.IMG_1"), nil)
	})

	t.Run("no match", func(t *testing.T) {
		checkStemScan(t, ix, StemBounds("shoot-a/IMG_3.CR3"), nil)
		checkStemScan(t, ix, StemBounds("shoot-c/IMG_1.CR3"), nil)
	})
}

// checkStemScan verifies the scan three ways: the bridge-style scan, StemScan.Matches, and the
// definition (same folder and same Stem).
func checkStemScan(t *testing.T, ix index, s StemScan, want []string) {
	t.Helper()
	sort.Strings(want)
	if got := ix.stemFiles(s); !equalStrings(got, want) {
		t.Fatalf("scan for stem %q in %q = %v, want %v", s.Stem, s.Folder, got, want)
	}
	var byMatch, byDefinition []string
	for _, k := range ix {
		if s.Matches(k) {
			byMatch = append(byMatch, k)
		}
		folder, stem := PathStem(k)
		if folder == s.Folder && stem == s.Stem {
			byDefinition = append(byDefinition, k)
		}
	}
	if !equalStrings(byMatch, want) {
		t.Fatalf("Matches for stem %q in %q = %v, want %v", s.Stem, s.Folder, byMatch, want)
	}
	// By definition the stem owner's sub-folder rows are files of another folder, and for a
	// plain index (no file/folder clash) the definition agrees with the scan.
	var def []string
	for _, k := range byDefinition {
		if k != "shoot-a" {
			def = append(def, k)
		}
	}
	if !equalStrings(def, want) {
		t.Fatalf("definition for stem %q in %q = %v, want %v", s.Stem, s.Folder, def, want)
	}
}

func TestGroupBounds(t *testing.T) {
	if r := GroupBounds("shoot-a"); r != (KeyRange{Lo: "shoot-a/", Hi: "shoot-a0"}) {
		t.Fatalf("GroupBounds(shoot-a) = %+v", r)
	}
	if r := GroupBounds("2026/shoot-a"); r != (KeyRange{Lo: "2026/shoot-a/", Hi: "2026/shoot-a0"}) {
		t.Fatalf("GroupBounds(2026/shoot-a) = %+v", r)
	}
	if r := GroupBounds("写真"); r != (KeyRange{Lo: "写真/", Hi: "写真0"}) {
		t.Fatalf("GroupBounds(unicode) = %+v", r)
	}
	if r := GroupBounds(""); r != (KeyRange{Unbounded: true}) {
		t.Fatalf("GroupBounds(root) = %+v", r)
	}

	ix := newIndex(
		"shoot-a/IMG_1.CR3",
		"shoot-a/raw/IMG_2.CR3",
		"shoot-a/raw/deep/IMG_3.CR3",
		"shoot-a/\xf4\x8f\xbf\xbf.CR3", // highest code point: still below "shoot-a0"
		"shoot-a/\x20low.CR3",
		"shoot-a",       // a file named like the folder is not under it
		"shoot-a.txt",   // '.' sorts before '/'
		"shoot-a-2/x",   // '-' sorts before '/'
		"shoot-a0",      // '0' is the first byte after '/'
		"shoot-a0/x",    //
		"shoot-a2/x",    // shares a prefix
		"shoot-ab/x",    //
		"shoot-b/x",     //
		"x/shoot-a/y",   // the group is anchored at the root
		"IMG_0.CR3",     // root-level file
		"写真/東京/IMG.raw", //
	)
	under := func(group string) []string { return ix.scan(GroupBounds(group)) }

	want := []string{"shoot-a/\x20low.CR3", "shoot-a/IMG_1.CR3", "shoot-a/raw/IMG_2.CR3", "shoot-a/raw/deep/IMG_3.CR3", "shoot-a/\xf4\x8f\xbf\xbf.CR3"}
	sort.Strings(want)
	if got := under("shoot-a"); !equalStrings(got, want) {
		t.Fatalf("group shoot-a = %q, want %q", got, want)
	}
	if got := under("shoot-a/raw"); !equalStrings(got, []string{"shoot-a/raw/IMG_2.CR3", "shoot-a/raw/deep/IMG_3.CR3"}) {
		t.Fatalf("group shoot-a/raw = %q", got)
	}
	if got := under("写真"); !equalStrings(got, []string{"写真/東京/IMG.raw"}) {
		t.Fatalf("group 写真 = %q", got)
	}
	if got := under("shoot"); len(got) != 0 {
		t.Fatalf("group shoot (a prefix of folder names only) = %q", got)
	}
	if got := under(""); len(got) != len(ix) {
		t.Fatalf("the root group holds %d of %d files", len(got), len(ix))
	}

	// The range is exactly "has the prefix group/".
	for _, group := range []string{"shoot-a", "shoot-a/raw", "x", "写真/東京", "IMG_0.CR3"} {
		r := GroupBounds(group)
		for _, k := range ix {
			if r.Contains(k) != strings.HasPrefix(k, group+"/") {
				t.Errorf("group %q, key %q: Contains = %v", group, k, r.Contains(k))
			}
		}
	}
}

func TestKeyRangeContains(t *testing.T) {
	r := KeyRange{Lo: "b", Hi: "d"}
	for key, want := range map[string]bool{"a": false, "b": true, "c": true, "czzz": true, "d": false, "e": false, "": false} {
		if r.Contains(key) != want {
			t.Errorf("[b,d).Contains(%q) = %v", key, !want)
		}
	}
	open := KeyRange{Lo: "b", Unbounded: true}
	if open.Contains("a") || !open.Contains("b") || !open.Contains("\xff\xff") {
		t.Error("unbounded range is wrong")
	}
	// Bytes, not runes or locale: 'Z' < 'a', and a high byte sorts after ASCII.
	if !(KeyRange{Lo: "Z", Hi: "a"}).Contains("Zebra") || (KeyRange{Lo: "a", Hi: "b"}).Contains("é") {
		t.Error("comparison is not byte-wise")
	}
}

func TestProbeArgs(t *testing.T) {
	s := Settings{GroupDepth: 1, ReserveBytes: 1}
	f := FileProbeArgs(s, "2026/shoot/IMG_1.CR3.xmp")
	if f.RelPath != "2026/shoot/IMG_1.CR3.xmp" || !f.HasStem || f.Stem.Point != "2026/shoot/IMG_1" ||
		f.Stem.Range != (KeyRange{Lo: "2026/shoot/IMG_1.", Hi: "2026/shoot/IMG_1/"}) ||
		f.GroupPrefix != "2026" || f.Group != (KeyRange{Lo: "2026/", Hi: "20260"}) {
		t.Fatalf("FileProbeArgs = %+v", f)
	}
	root := FileProbeArgs(Settings{}, "IMG_1.CR3")
	if root.GroupPrefix != "" || !root.Group.Unbounded || root.Stem.Point != "IMG_1" {
		t.Fatalf("FileProbeArgs at the root = %+v", root)
	}
	d := FolderProbeArgs(Settings{}, "2026/shoot")
	if d.RelPath != "2026/shoot" || d.HasStem || d.Stem != (StemScan{}) || d.GroupPrefix != "2026/shoot" ||
		d.Group != (KeyRange{Lo: "2026/shoot/", Hi: "2026/shoot0"}) {
		t.Fatalf("FolderProbeArgs depth 0 = %+v", d)
	}
	if d1 := FolderProbeArgs(s, "2026/shoot/raw"); d1.GroupPrefix != "2026" {
		t.Fatalf("FolderProbeArgs depth 1 = %+v", d1)
	}
}

func TestValidPath(t *testing.T) {
	valid := []string{
		"a",
		"a/b/c",
		"shoot-a/IMG_1234.CR3",
		".hidden",
		"...",
		"a/.../b",
		"写真/東京.raw",
		"with space/file name.txt",
		strings.Repeat("s", 255),
		strings.Repeat(strings.Repeat("s", 255)+"/", 3) + strings.Repeat("s", 127) + "/" + strings.Repeat("s", 128), // 1024 bytes
	}
	invalid := map[string]string{
		"empty":             "",
		"leading slash":     "/a",
		"trailing slash":    "a/",
		"double slash":      "a//b",
		"dot segment":       "a/./b",
		"dotdot segment":    "a/../b",
		"only dot":          ".",
		"only dotdot":       "..",
		"backslash":         `a\b`,
		"control character": "a/b\x01",
		"newline":           "a\nb",
		"DEL":               "a\x7f",
		"NUL":               "a\x00b",
		"segment too long":  "a/" + strings.Repeat("s", 256),
		"path too long":     strings.Repeat(strings.Repeat("s", 255)+"/", 3) + strings.Repeat("s", 255) + "/s",
	}
	for _, p := range valid {
		if !ValidPath(p) {
			t.Errorf("ValidPath(%q...) = false", head(p))
		}
	}
	for label, p := range invalid {
		if ValidPath(p) {
			t.Errorf("%s: ValidPath(%q...) = true", label, head(p))
		}
	}
}

func head(s string) string {
	if len(s) > 40 {
		return s[:40]
	}
	return s
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
