package pool

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func int64p(v int64) *int64 { return &v }

// sampleRegistry holds one pool of every state.
func sampleRegistry() *Registry {
	return &Registry{Version: RegistryVersion, Pools: []*Pool{
		{
			ID: testID(0xa1), Name: "raw", Created: 1765324800, State: StateLive,
			Settings: Settings{GroupDepth: 0, ReserveBytes: DefaultReserveBytes}, NextSeq: 3,
			Members: []Member{
				{Seq: 1, DirID: testID(0xb1), State: MemberActive},
				{Seq: 2, DirID: testID(0xb2), State: MemberActive},
			},
		},
		{
			ID: testID(0xa2), Name: "raw", Created: 1765324801, State: StateDeleted, DeletedAt: int64p(1765411200),
			Settings: Settings{GroupDepth: 2, ReserveBytes: 0}, NextSeq: 5,
			Members: []Member{
				{Seq: 4, DirID: testID(0xb3), State: MemberActive, TrashID: testID(0xc1)},
				{Seq: 2, DirID: testID(0xb4), State: MemberActive},
			},
		},
		{
			ID: testID(0xa3), Name: "写真 2026", Created: 0, State: StatePurging, DeletedAt: int64p(5),
			Settings: DefaultSettings(), NextSeq: 1, Members: []Member{},
		},
		{
			ID: testID(0xa4), Name: "review me", Created: 7, State: StateNeedsReview,
			Settings: DefaultSettings(), NextSeq: 2,
			Members: []Member{{Seq: 1, DirID: testID(0xb5), State: MemberActive, TrashID: testID(0xc2)}},
		},
	}}
}

func TestRegistryRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), RegistryFileName)
	want := sampleRegistry()
	if err := Save(path, want, nil); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip changed the registry:\n got %s\nwant %s", mustJSON(t, got), mustJSON(t, want))
	}

	// A second save of the loaded registry writes the same bytes.
	first, _ := os.ReadFile(path)
	if err := Save(path, got, nil); err != nil {
		t.Fatal(err)
	}
	second, _ := os.ReadFile(path)
	if !bytes.Equal(first, second) {
		t.Fatal("saving a loaded registry changed the file")
	}

	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, want 0600", st.Mode().Perm())
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Fatalf("temporary files left behind: %v", entries)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The file must have exactly the shape of §3.2.
func TestRegistryFileShape(t *testing.T) {
	r := NewRegistry()
	p, err := NewPool(testID(0xa1), "raw", 1765324800, DefaultSettings())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{testID(0xb1), testID(0xb2)} {
		seq, err := p.TakeSeq()
		if err != nil {
			t.Fatal(err)
		}
		if err := p.AddMember(seq, dir); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Add(p); err != nil {
		t.Fatal(err)
	}
	data, err := Encode(r)
	if err != nil {
		t.Fatal(err)
	}
	var got any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	wantJSON := `{"version": 1, "pools": [{
	  "id": "` + testID(0xa1) + `", "name": "raw", "created": 1765324800,
	  "state": "live",
	  "deleted_at": null,
	  "settings": {"group_depth": 0, "reserve_bytes": 1073741824},
	  "next_seq": 3,
	  "members": [{"seq": 1, "dir_id": "` + testID(0xb1) + `", "state": "active", "trash_id": ""},
	              {"seq": 2, "dir_id": "` + testID(0xb2) + `", "state": "active", "trash_id": ""}]
	}]}`
	var want any
	if err := json.Unmarshal([]byte(wantJSON), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("file shape differs from the plan:\n got %s\nwant %s", data, wantJSON)
	}
	// The exact text of the plan loads, too.
	back, err := Decode([]byte(wantJSON))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back, r) {
		t.Fatalf("decoding the plan's example gave %s", mustJSON(t, back))
	}

	// Empty lists are written as [] and never as null.
	empty, err := Encode(&Registry{Version: 1})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(empty), "null") {
		t.Fatalf("empty registry encodes as %s", empty)
	}
	p2 := &Pool{ID: testID(0xa9), Name: "n", State: StateLive, Settings: DefaultSettings(), NextSeq: 1}
	noMembers, err := Encode(&Registry{Version: 1, Pools: []*Pool{p2}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(noMembers), `"members": []`) {
		t.Fatalf("nil members encode as %s", noMembers)
	}
}

func TestLoadMissingFileIsEmptyRegistry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, RegistryFileName)
	r, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if r.Version != RegistryVersion || r.Pools == nil || len(r.Pools) != 0 {
		t.Fatalf("missing file loaded as %+v", r)
	}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Load created the file: %v", err)
	}
	if RegistryPath(dir) != path {
		t.Fatalf("RegistryPath = %q", RegistryPath(dir))
	}
}

func TestLoadUnreadableFileIsAnErrorNotEmpty(t *testing.T) {
	// The path exists but cannot be read as a file: this must not look like "no registry".
	path := filepath.Join(t.TempDir(), RegistryFileName)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	r, err := Load(path)
	if err == nil || r != nil {
		t.Fatalf("Load of a directory returned %+v, %v", r, err)
	}
}

func validPoolJSON(extra string) string {
	return `{"version":1,"pools":[{"id":"` + testID(0xa1) + `","name":"raw","created":1,"state":"live","deleted_at":null,` +
		`"settings":{"group_depth":0,"reserve_bytes":1},"next_seq":2,` +
		`"members":[{"seq":1,"dir_id":"` + testID(0xb1) + `","state":"active","trash_id":""}]` + extra + `}]}`
}

func TestCorruptFileIsReportedAndNeverOverwritten(t *testing.T) {
	if _, err := Decode([]byte(validPoolJSON(""))); err != nil {
		t.Fatalf("the base document of this test is invalid: %v", err)
	}
	hex := testID(0xa1)
	cases := map[string]string{
		"empty file":               ``,
		"whitespace only":          "  \n",
		"truncated":                validPoolJSON("")[:60],
		"garbage":                  "\x00\x01\x02 not json",
		"json null":                `null`,
		"json array":               `[]`,
		"json string":              `"pools"`,
		"trailing data":            validPoolJSON("") + `{"version":1}`,
		"trailing garbage":         validPoolJSON("") + ` x`,
		"missing version":          `{"pools":[]}`,
		"version 0":                `{"version":0,"pools":[]}`,
		"future version":           `{"version":2,"pools":[]}`,
		"version as string":        `{"version":"1","pools":[]}`,
		"unknown top-level key":    `{"version":1,"pools":[],"journal":[]}`,
		"unknown pool key":         validPoolJSON(`,"color":"red"`),
		"unknown settings key":     strings.Replace(validPoolJSON(""), `"group_depth":0,`, `"group_depth":0,"stripe":1,`, 1),
		"unknown member key":       strings.Replace(validPoolJSON(""), `"trash_id":""`, `"trash_id":"","store":"x"`, 1),
		"null pool":                `{"version":1,"pools":[null]}`,
		"pools is an object":       `{"version":1,"pools":{}}`,
		"uppercase pool id":        strings.Replace(validPoolJSON(""), hex, strings.ToUpper(testID(0xa1)), 1),
		"short pool id":            strings.Replace(validPoolJSON(""), hex, hex[:31], 1),
		"empty name":               strings.Replace(validPoolJSON(""), `"name":"raw"`, `"name":""`, 1),
		"name with slash":          strings.Replace(validPoolJSON(""), `"name":"raw"`, `"name":"a/b"`, 1),
		"name too long":            strings.Replace(validPoolJSON(""), `"name":"raw"`, `"name":"`+strings.Repeat("n", 181)+`"`, 1),
		"unknown state":            strings.Replace(validPoolJSON(""), `"state":"live"`, `"state":"archived"`, 1),
		"missing state":            strings.Replace(validPoolJSON(""), `"state":"live",`, ``, 1),
		"live with deleted_at":     strings.Replace(validPoolJSON(""), `"deleted_at":null`, `"deleted_at":5`, 1),
		"deleted without time":     strings.Replace(validPoolJSON(""), `"state":"live"`, `"state":"deleted"`, 1),
		"negative created":         strings.Replace(validPoolJSON(""), `"created":1`, `"created":-1`, 1),
		"negative group_depth":     strings.Replace(validPoolJSON(""), `"group_depth":0`, `"group_depth":-1`, 1),
		"negative reserve":         strings.Replace(validPoolJSON(""), `"reserve_bytes":1`, `"reserve_bytes":-1`, 1),
		"fractional reserve":       strings.Replace(validPoolJSON(""), `"reserve_bytes":1`, `"reserve_bytes":1.5`, 1),
		"next_seq 0":               strings.Replace(validPoolJSON(""), `"next_seq":2`, `"next_seq":0`, 1),
		"missing next_seq":         strings.Replace(validPoolJSON(""), `"next_seq":2,`, ``, 1),
		"seq not below next_seq":   strings.Replace(validPoolJSON(""), `"next_seq":2`, `"next_seq":1`, 1),
		"seq 0":                    strings.Replace(validPoolJSON(""), `"seq":1`, `"seq":0`, 1),
		"bad member dir_id":        strings.Replace(validPoolJSON(""), testID(0xb1), "zz", 1),
		"unknown member state":     strings.Replace(validPoolJSON(""), `"state":"active"`, `"state":"gone"`, 1),
		"bad trash_id":             strings.Replace(validPoolJSON(""), `"trash_id":""`, `"trash_id":"1234"`, 1),
		"member dir_id is pool id": strings.Replace(validPoolJSON(""), testID(0xb1), hex, 1),
		"duplicate member seq": strings.Replace(validPoolJSON(""), `"members":[`,
			`"members":[{"seq":1,"dir_id":"`+testID(0xb2)+`","state":"active","trash_id":""},`, 1),
		"duplicate member dir_id": strings.Replace(strings.Replace(validPoolJSON(""), `"next_seq":2`, `"next_seq":3`, 1), `"members":[`,
			`"members":[{"seq":2,"dir_id":"`+testID(0xb1)+`","state":"active","trash_id":""},`, 1),
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), RegistryFileName)
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}

			r, err := Load(path)
			if err == nil {
				t.Fatalf("Load accepted the file: %+v", r)
			}
			if r != nil {
				t.Fatalf("Load returned a registry together with error %v", err)
			}
			if !errors.Is(err, ErrCorrupt) {
				t.Fatalf("error %v does not match ErrCorrupt", err)
			}
			var ce *CorruptError
			if !errors.As(err, &ce) || ce.Path != path {
				t.Fatalf("error %v is not a CorruptError for %s", err, path)
			}

			// A store on this file refuses every write and leaves the bytes alone.
			writes := 0
			s := NewStore(path, func(p string, d []byte, m os.FileMode) error {
				writes++
				return AtomicWrite(p, d, m)
			})
			if err := s.Load(); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("Store.Load error = %v", err)
			}
			if _, err := s.Snapshot(); !errors.Is(err, ErrNotLoaded) {
				t.Fatalf("Snapshot error = %v", err)
			}
			called := false
			err = s.Update(func(r *Registry) error { called = true; return nil })
			if !errors.Is(err, ErrNotLoaded) || called || writes != 0 {
				t.Fatalf("Update on a corrupt registry: err %v, fn called %v, writes %d", err, called, writes)
			}
			after, rerr := os.ReadFile(path)
			if rerr != nil || !bytes.Equal(after, []byte(content)) {
				t.Fatalf("the corrupt file was changed (%v): %q", rerr, after)
			}
			entries, _ := os.ReadDir(filepath.Dir(path))
			if len(entries) != 1 {
				t.Fatalf("extra files next to the corrupt registry: %v", entries)
			}
		})
	}
}

func TestCorruptCrossPoolContent(t *testing.T) {
	base := sampleRegistry()
	mutations := map[string]func(r *Registry){
		"duplicate pool id":              func(r *Registry) { r.Pools[1].ID = r.Pools[0].ID },
		"two live pools with one name":   func(r *Registry) { r.Pools[1].State, r.Pools[1].DeletedAt = StateLive, nil },
		"dir_id in two pools":            func(r *Registry) { r.Pools[1].Members[0].DirID = r.Pools[0].Members[0].DirID },
		"member dir_id is another pool":  func(r *Registry) { r.Pools[0].Members[0].DirID = r.Pools[3].ID },
		"negative deleted_at":            func(r *Registry) { r.Pools[1].DeletedAt = int64p(-1) },
		"next_seq beyond the seq limit":  func(r *Registry) { r.Pools[0].NextSeq = MaxSeq + 2 },
		"group_depth beyond the maximum": func(r *Registry) { r.Pools[0].Settings.GroupDepth = MaxGroupDepth + 1 },
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("sample registry is invalid: %v", err)
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			r := base.Clone()
			mutate(r)
			err := r.Validate()
			if !errors.Is(err, ErrInvalidRegistry) {
				t.Fatalf("Validate error = %v", err)
			}
			// An invalid registry is never written, by either writer.
			path := filepath.Join(t.TempDir(), RegistryFileName)
			if err := Save(path, r, nil); !errors.Is(err, ErrInvalidRegistry) {
				t.Fatalf("Save error = %v", err)
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("Save wrote an invalid registry")
			}
			// And it is corrupt when found on disk.
			data, _ := json.Marshal(r)
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(path); !errors.Is(err, ErrCorrupt) || !errors.Is(err, ErrInvalidRegistry) {
				t.Fatalf("Load error = %v", err)
			}
		})
	}
	var nilRegistry *Registry
	if err := nilRegistry.Validate(); !errors.Is(err, ErrInvalidRegistry) {
		t.Fatalf("nil registry: %v", err)
	}
	// Deleted pools may share a name with a live pool and with each other (the name of a
	// deleted pool is free at once).
	r := base.Clone()
	r.Pools[2].Name = "raw"
	if err := r.Validate(); err != nil {
		t.Fatalf("name reuse by a non-live pool was refused: %v", err)
	}
}

func TestSettingsDefaults(t *testing.T) {
	if d := DefaultSettings(); d.GroupDepth != 0 || d.ReserveBytes != 1<<30 || DefaultReserveBytes != 1073741824 {
		t.Fatalf("defaults = %+v", d)
	}
	doc := func(settings string) string {
		return `{"version":1,"pools":[{"id":"` + testID(0xa1) + `","name":"raw","created":1,"state":"live","deleted_at":null,` +
			settings + `"next_seq":1,"members":[]}]}`
	}
	cases := []struct {
		name, settings string
		want           Settings
	}{
		{"both keys", `"settings":{"group_depth":3,"reserve_bytes":5},`, Settings{3, 5}},
		{"explicit zero reserve is kept", `"settings":{"group_depth":0,"reserve_bytes":0},`, Settings{0, 0}},
		{"missing reserve_bytes gets 1 GiB", `"settings":{"group_depth":2},`, Settings{2, DefaultReserveBytes}},
		{"missing group_depth gets 0", `"settings":{"reserve_bytes":7},`, Settings{0, 7}},
		{"empty settings object", `"settings":{},`, DefaultSettings()},
		{"missing settings key", ``, DefaultSettings()},
	}
	for _, tc := range cases {
		r, err := Decode([]byte(doc(tc.settings)))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := r.Pools[0].Settings; got != tc.want {
			t.Errorf("%s: settings = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestSaveUsesTheInjectedWriter(t *testing.T) {
	var gotPath string
	var gotData []byte
	var gotMode os.FileMode
	write := func(path string, data []byte, mode os.FileMode) error {
		gotPath, gotData, gotMode = path, data, mode
		return nil
	}
	if err := Save("/service/pools.json", sampleRegistry(), write); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/service/pools.json" || gotMode != 0o600 {
		t.Fatalf("writer called with %q %v", gotPath, gotMode)
	}
	back, err := Decode(gotData)
	if err != nil || !reflect.DeepEqual(back, sampleRegistry()) {
		t.Fatalf("writer received bytes that do not decode to the registry: %v", err)
	}

	boom := errors.New("disk on fire")
	if err := Save("/x", sampleRegistry(), func(string, []byte, os.FileMode) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("writer error was not returned: %v", err)
	}
}

func TestAtomicWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f.json")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := AtomicWrite(path, []byte("new content"), 0o600); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	st, _ := os.Stat(path)
	if string(data) != "new content" || st.Mode().Perm() != 0o600 {
		t.Fatalf("content %q mode %v", data, st.Mode().Perm())
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("temporary file left behind: %v", entries)
	}

	// A failed write keeps the old file and leaves no temporary file.
	if err := AtomicWrite(filepath.Join(dir, "missing-dir", "f.json"), []byte("x"), 0o600); err == nil {
		t.Fatal("write into a missing directory succeeded")
	}
	// The rename fails when the target is a non-empty directory.
	target := filepath.Join(dir, "is-a-dir")
	if err := os.MkdirAll(filepath.Join(target, "child"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := AtomicWrite(target, []byte("x"), 0o600); err == nil {
		t.Fatal("rename over a non-empty directory succeeded")
	}
	entries, _ = os.ReadDir(dir)
	if len(entries) != 2 {
		t.Fatalf("temporary file left behind after a failed rename: %v", entries)
	}
	data, _ = os.ReadFile(path)
	if string(data) != "new content" {
		t.Fatalf("unrelated file changed: %q", data)
	}
}

func TestStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), RegistryFileName)
	s := NewStore(path, nil)
	if s.Path() != path {
		t.Fatalf("Path = %q", s.Path())
	}

	// Nothing works before Load.
	if _, err := s.Snapshot(); !errors.Is(err, ErrNotLoaded) {
		t.Fatalf("Snapshot before Load: %v", err)
	}
	if err := s.Update(func(*Registry) error { return nil }); !errors.Is(err, ErrNotLoaded) {
		t.Fatalf("Update before Load: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the store wrote before Load")
	}

	// Missing file: empty registry, and the first Update creates the file.
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	pool, err := NewPool(testID(0xa1), "raw", 10, DefaultSettings())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Update(func(r *Registry) error { return r.Add(pool) }); err != nil {
		t.Fatal(err)
	}
	onDisk, err := Load(path)
	if err != nil || onDisk.Pool(testID(0xa1)) == nil {
		t.Fatalf("update not on disk: %v", err)
	}

	// Snapshots are private copies.
	snap, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	snap.Pools[0].Name = "changed"
	snap.Pools = nil
	if again, _ := s.Snapshot(); len(again.Pools) != 1 || again.Pools[0].Name != "raw" {
		t.Fatalf("a snapshot shares state with the store: %s", mustJSON(t, again))
	}

	// A failing fn changes nothing, in memory or on disk.
	before, _ := os.ReadFile(path)
	boom := errors.New("no")
	err = s.Update(func(r *Registry) error {
		r.Pools[0].Name = "half done"
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("fn error not returned: %v", err)
	}
	// An update that makes the registry invalid is refused the same way.
	err = s.Update(func(r *Registry) error {
		r.Pools[0].State = "bogus"
		return nil
	})
	if !errors.Is(err, ErrInvalidRegistry) {
		t.Fatalf("invalid update: %v", err)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatal("a failed update changed the file")
	}
	if cur, _ := s.Snapshot(); cur.Pools[0].Name != "raw" || cur.Pools[0].State != StateLive {
		t.Fatalf("a failed update changed the store: %s", mustJSON(t, cur))
	}

	// A failing writer keeps the old registry current.
	failing := NewStore(path, func(string, []byte, os.FileMode) error { return boom })
	if err := failing.Load(); err != nil {
		t.Fatal(err)
	}
	if err := failing.Update(func(r *Registry) error { r.Pools[0].Name = "new"; return nil }); !errors.Is(err, boom) {
		t.Fatalf("writer error not returned: %v", err)
	}
	if cur, _ := failing.Snapshot(); cur.Pools[0].Name != "raw" {
		t.Fatal("a failed write became current")
	}

	// A registry that turns corrupt is noticed by the next Load, which unloads the store.
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Load(); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("reload of a corrupt file: %v", err)
	}
	if err := s.Update(func(*Registry) error { return nil }); !errors.Is(err, ErrNotLoaded) {
		t.Fatalf("Update after a failed reload: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "{" {
		t.Fatalf("corrupt file was overwritten: %q", data)
	}
}

func TestStoreConcurrentUpdates(t *testing.T) {
	path := filepath.Join(t.TempDir(), RegistryFileName)
	s := NewStore(path, nil)
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	const n = 24
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs <- s.Update(func(r *Registry) error {
				p, err := NewPool(testID(0x1000+i), "pool-"+testID(i)[24:], int64(i), DefaultSettings())
				if err != nil {
					return err
				}
				return r.Add(p)
			})
			_, _ = s.Snapshot()
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	r, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Pools) != n {
		t.Fatalf("%d pools on disk, want %d", len(r.Pools), n)
	}
}

func TestPoolMembersAndLookups(t *testing.T) {
	if _, err := NewPool("nope", "raw", 1, DefaultSettings()); !errors.Is(err, ErrInvalidRegistry) {
		t.Fatalf("bad id: %v", err)
	}
	if _, err := NewPool(testID(1), "a/b", 1, DefaultSettings()); !errors.Is(err, ErrInvalidRegistry) {
		t.Fatalf("bad name: %v", err)
	}
	if _, err := NewPool(testID(1), "raw", 1, Settings{GroupDepth: -1}); !errors.Is(err, ErrInvalidRegistry) {
		t.Fatalf("bad settings: %v", err)
	}

	p, err := NewPool(testID(0xa1), "raw", 1, DefaultSettings())
	if err != nil {
		t.Fatal(err)
	}
	if err := p.AddMember(1, testID(0xb1)); err == nil {
		t.Fatal("AddMember accepted a seq that was never taken")
	}
	s1, _ := p.TakeSeq()
	s2, _ := p.TakeSeq()
	if s1 != 1 || s2 != 2 || p.NextSeq != 3 {
		t.Fatalf("seqs %d %d next %d", s1, s2, p.NextSeq)
	}
	// Members may be recorded in any order; a failed mkdir simply leaves a gap.
	if err := p.AddMember(s2, testID(0xb2)); err != nil {
		t.Fatal(err)
	}
	if err := p.AddMember(s2, testID(0xb3)); err == nil {
		t.Fatal("duplicate seq accepted")
	}
	if err := p.AddMember(s1, testID(0xb2)); err == nil {
		t.Fatal("duplicate dir_id accepted")
	}
	if err := p.AddMember(s1, "short"); err == nil {
		t.Fatal("malformed dir_id accepted")
	}
	if err := p.AddMember(s1, testID(0xb1)); err != nil {
		t.Fatal(err)
	}
	if got := p.MemberDirIDs(); !reflect.DeepEqual(got, []string{testID(0xb1), testID(0xb2)}) {
		t.Fatalf("MemberDirIDs = %v (want seq order)", got)
	}
	name, err := p.MemberDirName(2)
	if err != nil || name != ".okdisk-pool/"+testID(0xa1)+"/2/raw" {
		t.Fatalf("MemberDirName = %q, %v", name, err)
	}
	full := &Pool{NextSeq: MaxSeq + 1}
	if _, err := full.TakeSeq(); err == nil {
		t.Fatal("TakeSeq went past MaxSeq")
	}

	r := NewRegistry()
	if err := r.Add(p); err != nil {
		t.Fatal(err)
	}
	dup, _ := NewPool(testID(0xa1), "other", 1, DefaultSettings())
	if err := r.Add(dup); !errors.Is(err, ErrInvalidRegistry) || len(r.Pools) != 1 {
		t.Fatalf("duplicate pool: err %v, %d pools", err, len(r.Pools))
	}
	if r.Pool(testID(0xa1)) != p || r.Pool(testID(0xff)) != nil {
		t.Fatal("Pool lookup is wrong")
	}
	owner, m, ok := r.PoolByMember(testID(0xb2))
	if !ok || owner != p || m.Seq != 2 {
		t.Fatalf("PoolByMember = %v %+v %v", owner, m, ok)
	}
	if _, _, ok := r.PoolByMember(testID(0xa1)); ok {
		t.Fatal("a pool id was found as a member")
	}
	if _, ok := p.MemberByDirID(testID(0xb9)); ok {
		t.Fatal("unknown member found")
	}

	// Clone is deep.
	c := sampleRegistry()
	d := c.Clone()
	d.Pools[0].Members[0].TrashID = testID(0xee)
	*d.Pools[1].DeletedAt = 99
	d.Pools[0].Name = "x"
	if !reflect.DeepEqual(c, sampleRegistry()) {
		t.Fatal("Clone shares state with its source")
	}

	if !r.Remove(testID(0xa1)) || r.Remove(testID(0xa1)) || len(r.Pools) != 0 {
		t.Fatal("Remove is wrong")
	}

	var nilRegistry *Registry
	if nilRegistry.Pool(testID(1)) != nil || nilRegistry.Clone() != nil || nilRegistry.LivePoolByName("x") != nil {
		t.Fatal("nil registry lookups must be empty")
	}
	if _, _, ok := nilRegistry.PoolByMember(testID(1)); ok {
		t.Fatal("nil registry has a member")
	}
}

func TestStateValidity(t *testing.T) {
	for _, s := range []PoolState{StateLive, StateDeleted, StatePurging, StateNeedsReview} {
		if !s.Valid() {
			t.Errorf("%q should be valid", s)
		}
	}
	for _, s := range []PoolState{"", "Live", "active"} {
		if s.Valid() {
			t.Errorf("%q should be invalid", s)
		}
	}
	if !MemberActive.Valid() || MemberState("").Valid() || MemberState("live").Valid() {
		t.Error("member state validity is wrong")
	}
	if string(StateLive) != "live" || string(StateDeleted) != "deleted" || string(StatePurging) != "purging" ||
		string(StateNeedsReview) != "needs_review" || string(MemberActive) != "active" {
		t.Error("state strings differ from the plan")
	}
}
