package pool

import (
	"errors"
	"strings"
	"testing"
)

func TestValidID(t *testing.T) {
	valid := []string{
		"0123456789abcdef0123456789abcdef",
		strings.Repeat("0", 32),
		strings.Repeat("f", 32),
	}
	invalid := []string{
		"",
		strings.Repeat("a", 31),
		strings.Repeat("a", 33),
		"0123456789ABCDEF0123456789abcdef",  // uppercase
		"0123456789abcdeg0123456789abcdef",  // not hex
		"0123456789abcdef 123456789abcdef",  // space
		"0123456789abcdef0123456789abcde\n", // newline
		strings.Repeat("é", 16),             // 32 bytes, not hex
	}
	for _, s := range valid {
		if !ValidID(s) {
			t.Errorf("ValidID(%q) = false", s)
		}
	}
	for _, s := range invalid {
		if ValidID(s) {
			t.Errorf("ValidID(%q) = true", s)
		}
	}
}

func TestValidatePoolName(t *testing.T) {
	valid := []string{
		"raw",
		"Raw Photos 2026",
		".hidden",
		"...",
		"a~b",
		"raw~0123abcd",
		"写真",
		"🎞 film",
		strings.Repeat("n", 180),
		strings.Repeat("é", 90), // 180 bytes
		".okdisk-pool",          // only the prefix with the slash is reserved
	}
	invalid := map[string]string{
		"empty":             "",
		"181 bytes":         strings.Repeat("n", 181),
		"181 bytes unicode": strings.Repeat("é", 90) + "x",
		"dot":               ".",
		"dotdot":            "..",
		"slash":             "a/b",
		"reserved prefix":   ".okdisk-pool/x",
		"backslash":         `a\b`,
		"newline":           "a\nb",
		"tab":               "a\tb",
		"NUL":               "a\x00b",
		"DEL":               "a\x7fb",
		"invalid UTF-8":     "a\xffb",
		"truncated UTF-8":   "abc\xe5\x86",
		"non-character":     "a￿b",
	}
	for _, n := range valid {
		if err := ValidatePoolName(n); err != nil {
			t.Errorf("ValidatePoolName(%q) = %v", n, err)
		}
	}
	for label, n := range invalid {
		err := ValidatePoolName(n)
		if err == nil {
			t.Errorf("%s: ValidatePoolName(%q) accepted", label, n)
			continue
		}
		if !errors.Is(err, ErrInvalidName) {
			t.Errorf("%s: error %v does not match ErrInvalidName", label, err)
		}
	}
	if MaxPoolNameBytes != 180 {
		t.Fatalf("MaxPoolNameBytes = %d, the plan says 180", MaxPoolNameBytes)
	}
}

func TestIsReservedName(t *testing.T) {
	reserved := []string{
		".okdisk-pool/",
		".okdisk-pool/x",
		".okdisk-pool/" + testID(1) + "/1/raw",
		".okdisk-pool//",
	}
	free := []string{
		"",
		"raw",
		".okdisk-pool",   // no slash: an ordinary (if odd) name
		".okdisk-poolx/", // different first segment
		".okdisk-pools/a",
		".OKDISK-POOL/a", // the core compares bytes
		"x/.okdisk-pool/a",
		" .okdisk-pool/a",
		"okdisk-pool/a",
	}
	for _, n := range reserved {
		if !IsReservedName(n) {
			t.Errorf("IsReservedName(%q) = false", n)
		}
	}
	for _, n := range free {
		if IsReservedName(n) {
			t.Errorf("IsReservedName(%q) = true", n)
		}
	}
	if ReservedPrefix != ".okdisk-pool/" {
		t.Fatalf("ReservedPrefix = %q", ReservedPrefix)
	}
}

func TestMemberDirNameRoundTrip(t *testing.T) {
	id := "0123456789abcdef0123456789abcdef"
	cases := []struct {
		seq      int
		poolName string
		want     string
	}{
		{1, "raw", ".okdisk-pool/0123456789abcdef0123456789abcdef/1/raw"},
		{2, "Raw Photos", ".okdisk-pool/0123456789abcdef0123456789abcdef/2/Raw Photos"},
		{10, "写真", ".okdisk-pool/0123456789abcdef0123456789abcdef/10/写真"},
		{MaxSeq, strings.Repeat("n", 180), ".okdisk-pool/0123456789abcdef0123456789abcdef/2147483647/" + strings.Repeat("n", 180)},
		{7, ".dot", ".okdisk-pool/0123456789abcdef0123456789abcdef/7/.dot"},
	}
	for _, tc := range cases {
		got, err := MemberDirName(id, tc.seq, tc.poolName)
		if err != nil {
			t.Fatalf("MemberDirName(%d, %q): %v", tc.seq, tc.poolName, err)
		}
		if got != tc.want {
			t.Fatalf("MemberDirName = %q, want %q", got, tc.want)
		}
		if len(got) > 255 {
			t.Fatalf("member name is %d bytes, over the core's 255-byte limit", len(got))
		}
		if !IsReservedName(got) {
			t.Fatalf("%q is not reserved", got)
		}
		if !strings.Contains(got, "/") {
			t.Fatalf("%q has no slash; the WebDAV root would list it", got)
		}
		parsed, err := ParseMemberDirName(got)
		if err != nil {
			t.Fatalf("ParseMemberDirName(%q): %v", got, err)
		}
		if parsed != (MemberName{PoolID: id, Seq: tc.seq, PoolName: tc.poolName}) {
			t.Fatalf("parsed %+v", parsed)
		}
		if parsed.String() != got {
			t.Fatalf("String() = %q", parsed.String())
		}
	}
}

func TestMemberDirNameRejects(t *testing.T) {
	id := testID(0xa1)
	if _, err := MemberDirName("short", 1, "raw"); !errors.Is(err, ErrInvalidName) {
		t.Errorf("bad pool id: %v", err)
	}
	if _, err := MemberDirName(strings.ToUpper(testID(0xabc)), 1, "raw"); !errors.Is(err, ErrInvalidName) {
		t.Errorf("uppercase pool id: %v", err)
	}
	for _, seq := range []int{0, -1, MaxSeq + 1} {
		if _, err := MemberDirName(id, seq, "raw"); !errors.Is(err, ErrInvalidName) {
			t.Errorf("seq %d: %v", seq, err)
		}
	}
	for _, name := range []string{"", "a/b", strings.Repeat("n", 181), ".."} {
		if _, err := MemberDirName(id, 1, name); !errors.Is(err, ErrInvalidName) {
			t.Errorf("pool name %q: %v", name, err)
		}
	}
}

func TestParseMemberDirNameRejects(t *testing.T) {
	id := testID(0xa1)
	bad := map[string]string{
		"plain name":             "raw",
		"empty":                  "",
		"prefix only":            ".okdisk-pool/",
		"no seq":                 ".okdisk-pool/" + id,
		"no pool name":           ".okdisk-pool/" + id + "/1",
		"empty pool name":        ".okdisk-pool/" + id + "/1/",
		"empty seq":              ".okdisk-pool/" + id + "//raw",
		"seq 0":                  ".okdisk-pool/" + id + "/0/raw",
		"leading zero":           ".okdisk-pool/" + id + "/01/raw",
		"plus sign":              ".okdisk-pool/" + id + "/+1/raw",
		"negative seq":           ".okdisk-pool/" + id + "/-1/raw",
		"seq with space":         ".okdisk-pool/" + id + "/1 /raw",
		"hex seq":                ".okdisk-pool/" + id + "/a/raw",
		"seq over the limit":     ".okdisk-pool/" + id + "/2147483648/raw",
		"seq far over the limit": ".okdisk-pool/" + id + "/99999999999999999999999/raw",
		"short pool id":          ".okdisk-pool/" + id[:31] + "/1/raw",
		"uppercase pool id":      ".okdisk-pool/" + strings.ToUpper(testID(0xabc)) + "/1/raw",
		"slash in pool name":     ".okdisk-pool/" + id + "/1/raw/extra",
		"pool name too long":     ".okdisk-pool/" + id + "/1/" + strings.Repeat("n", 181),
		"wrong prefix":           ".okdisk-pools/" + id + "/1/raw",
		"leading slash":          "/.okdisk-pool/" + id + "/1/raw",
	}
	for label, name := range bad {
		if got, err := ParseMemberDirName(name); err == nil {
			t.Errorf("%s: ParseMemberDirName(%q) = %+v", label, name, got)
		} else if !errors.Is(err, ErrInvalidName) {
			t.Errorf("%s: error %v does not match ErrInvalidName", label, err)
		}
	}
}

func TestFallbackName(t *testing.T) {
	id := "0123456789abcdef0123456789abcdef"
	if got := FallbackName("raw", id); got != "raw~01234567" {
		t.Fatalf("FallbackName = %q", got)
	}
	if got := FallbackName("写真", id); got != "写真~01234567" {
		t.Fatalf("FallbackName = %q", got)
	}
	// The longest pool name still gives a name the core accepts.
	if got := FallbackName(strings.Repeat("n", 180), id); len(got) != 189 {
		t.Fatalf("fallback of the longest name is %d bytes", len(got))
	}
	if got := FallbackName("raw", "abc"); got != "raw~abc" {
		t.Fatalf("short id: %q", got)
	}
}

// namesRegistry: live pools "raw" and "video", a deleted pool "old" and a needs_review pool
// "odd".
func namesRegistry() *Registry {
	mk := func(n int, name string, state PoolState) *Pool {
		p := &Pool{ID: testID(n), Name: name, State: state, Settings: DefaultSettings(), NextSeq: 1, Members: []Member{}}
		if state == StateDeleted {
			p.DeletedAt = int64p(1)
		}
		return p
	}
	return &Registry{Version: 1, Pools: []*Pool{
		mk(0xa1, "raw", StateLive),
		mk(0xa2, "video", StateLive),
		mk(0xa3, "old", StateDeleted),
		mk(0xa4, "odd", StateNeedsReview),
		mk(0xa5, "gone", StatePurging),
	}}
}

func TestCheckNameFree(t *testing.T) {
	r := namesRegistry()
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	plain := []string{"docs", "Photos", ".okdisk-pool/" + testID(0xa1) + "/1/raw", ".okdisk-pool/" + testID(0xa3) + "/1/old"}

	free := []struct{ name, except string }{
		{"new", ""},
		{"old", ""},             // name of a deleted pool is free at once
		{"odd", ""},             // needs_review pools are hidden and hold no name
		{"gone", ""},            // purging
		{"Raw", ""},             // byte-exact comparison, like the core
		{"photos", ""},          //
		{"raw", testID(0xa1)},   // renaming a pool to its own name
		{"brand", testID(0xa1)}, //
		{"raw ", ""},            // a trailing space is a different name
	}
	for _, tc := range free {
		if err := r.CheckNameFree(tc.name, plain, tc.except); err != nil {
			t.Errorf("CheckNameFree(%q, except %q) = %v", tc.name, tc.except, err)
		}
	}

	taken := []struct{ name, except, with, poolID string }{
		{"raw", "", "pool", testID(0xa1)},             // new pool or plain directory vs live pool
		{"video", testID(0xa1), "pool", testID(0xa2)}, // pool rename onto another pool
		{"docs", "", "directory", ""},                 // new pool vs plain directory
		{"docs", testID(0xa1), "directory", ""},       // pool rename onto a plain directory
		{"Photos", "", "directory", ""},
	}
	for _, tc := range taken {
		err := r.CheckNameFree(tc.name, plain, tc.except)
		var ce *NameClashError
		if !errors.As(err, &ce) || !errors.Is(err, ErrNameClash) {
			t.Errorf("CheckNameFree(%q, except %q) = %v, want a clash", tc.name, tc.except, err)
			continue
		}
		if ce.Name != tc.name || ce.With != tc.with || ce.PoolID != tc.poolID {
			t.Errorf("clash for %q = %+v", tc.name, ce)
		}
		if ce.Error() == "" {
			t.Errorf("empty clash message")
		}
	}

	// Member directory names in the plain list never count as a clash.
	member := ".okdisk-pool/" + testID(0xa1) + "/1/raw"
	if err := r.CheckNameFree(member, plain, ""); err != nil {
		t.Errorf("a member directory name counted as a plain directory: %v", err)
	}

	if p := r.LivePoolByName("raw"); p == nil || p.ID != testID(0xa1) {
		t.Errorf("LivePoolByName(raw) = %+v", p)
	}
	if p := r.LivePoolByName("old"); p != nil {
		t.Errorf("LivePoolByName found a deleted pool")
	}

	// An empty registry checks plain directories only.
	if err := NewRegistry().CheckNameFree("docs", plain, ""); !errors.Is(err, ErrNameClash) {
		t.Errorf("empty registry: %v", err)
	}
	var nilRegistry *Registry
	if err := nilRegistry.CheckNameFree("anything", nil, ""); err != nil {
		t.Errorf("nil registry: %v", err)
	}
}

func TestServedNames(t *testing.T) {
	served := func(r *Registry, plain ...string) map[string]ServedPool {
		out := map[string]ServedPool{}
		for _, sp := range r.ServedNames(plain) {
			out[sp.Pool.ID] = sp
		}
		return out
	}
	rawID, videoID := testID(0xa1), testID(0xa2)

	t.Run("no clash", func(t *testing.T) {
		r := namesRegistry()
		list := r.ServedNames([]string{"docs", ".okdisk-pool/" + rawID + "/1/raw"})
		if len(list) != 2 || list[0].Pool.ID != rawID || list[1].Pool.ID != videoID {
			t.Fatalf("served pools: %+v (only live pools, in registry order)", list)
		}
		for _, sp := range list {
			if sp.Name != sp.Pool.Name || sp.Fallback || sp.Hidden {
				t.Fatalf("pool %s served as %+v", sp.Pool.ID, sp)
			}
		}
	})

	t.Run("clash with a plain directory uses the fallback name", func(t *testing.T) {
		got := served(namesRegistry(), "raw", "docs")
		want := "raw~" + rawID[:8]
		if sp := got[rawID]; sp.Name != want || !sp.Fallback || sp.Hidden {
			t.Fatalf("raw served as %+v, want %q", sp, want)
		}
		if sp := got[videoID]; sp.Name != "video" || sp.Fallback {
			t.Fatalf("video served as %+v", sp)
		}
	})

	t.Run("a deleted pool never clashes", func(t *testing.T) {
		got := served(namesRegistry(), "old", "odd", "gone")
		if len(got) != 2 || got[rawID].Fallback || got[videoID].Fallback {
			t.Fatalf("served: %+v", got)
		}
	})

	t.Run("fallback name taken as well: hidden", func(t *testing.T) {
		got := served(namesRegistry(), "raw", "raw~"+rawID[:8])
		if sp := got[rawID]; !sp.Hidden || sp.Name != "" || sp.Fallback {
			t.Fatalf("raw served as %+v", sp)
		}
	})

	t.Run("a pool keeps its own name against another pool's fallback", func(t *testing.T) {
		r := namesRegistry()
		// video is renamed to exactly the fallback name of raw; raw clashes with a directory.
		r.Pools[1].Name = "raw~" + rawID[:8]
		got := served(r, "raw")
		if sp := got[videoID]; sp.Name != "raw~"+rawID[:8] || sp.Fallback || sp.Hidden {
			t.Fatalf("video served as %+v", sp)
		}
		if sp := got[rawID]; !sp.Hidden {
			t.Fatalf("raw served as %+v", sp)
		}
	})

	t.Run("two live pools with one name stay deterministic", func(t *testing.T) {
		r := namesRegistry()
		r.Pools[1].Name = "raw" // Validate would refuse this; ServedNames must still not serve one name twice
		for i := 0; i < 2; i++ {
			got := served(r)
			if sp := got[rawID]; sp.Name != "raw" || sp.Fallback {
				t.Fatalf("first pool served as %+v", sp)
			}
			if sp := got[videoID]; sp.Name != "raw~"+videoID[:8] || !sp.Fallback {
				t.Fatalf("second pool served as %+v", sp)
			}
		}
	})

	t.Run("served names are unique", func(t *testing.T) {
		r := namesRegistry()
		r.Pools[1].Name = "raw"
		seen := map[string]bool{"raw": true, "docs": true}
		for _, sp := range r.ServedNames([]string{"raw", "docs"}) {
			if sp.Hidden {
				continue
			}
			if seen[sp.Name] {
				t.Fatalf("name %q is served twice", sp.Name)
			}
			seen[sp.Name] = true
		}
	})

	var nilRegistry *Registry
	if nilRegistry.ServedNames(nil) != nil {
		t.Fatal("nil registry serves pools")
	}
}
