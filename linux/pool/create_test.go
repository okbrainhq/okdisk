package pool

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sid(n int) string { return testID(0x5000 + n) }

func store(n int, dev int64, opts ...func(*StoreInfo)) StoreInfo {
	s := StoreInfo{ID: sid(n), Online: true, FSDev: dev, HasFSDev: true}
	for _, o := range opts {
		o(&s)
	}
	return s
}

func away(s *StoreInfo)   { s.Online, s.HasFSDev, s.FSDev = false, false, 0 }
func shares(s *StoreInfo) { s.SharesFilesystem = true }
func noDev(s *StoreInfo)  { s.HasFSDev, s.FSDev = false, 0 }

func chosenIDs(stores []StoreInfo) string {
	ids := make([]string, len(stores))
	for i, s := range stores {
		ids[i] = s.ID[len(s.ID)-1:]
	}
	return strings.Join(ids, ",")
}

func TestChooseStores(t *testing.T) {
	cases := []struct {
		name      string
		all       []StoreInfo
		requested []string
		allow     bool
		want      string // last hex digit of each chosen id
		warnings  int
		err       error
	}{
		{name: "default is every online store, in order",
			all: []StoreInfo{store(1, 10), store(2, 20), store(3, 30, away), store(4, 40)}, want: "1,2,4"},
		{name: "explicit stores keep the caller's order",
			all: []StoreInfo{store(1, 10), store(2, 20), store(3, 30)}, requested: []string{sid(3), sid(1)}, want: "3,1"},
		{name: "one online store is not enough",
			all: []StoreInfo{store(1, 10), store(2, 20, away)}, err: ErrInsufficientStores},
		{name: "no store at all",
			err: ErrInsufficientStores},
		{name: "one requested store is an invalid request",
			all: []StoreInfo{store(1, 10), store(2, 20)}, requested: []string{sid(1)}, err: ErrInvalidArgument},
		{name: "a requested store twice",
			all: []StoreInfo{store(1, 10), store(2, 20)}, requested: []string{sid(1), sid(1)}, err: ErrInvalidArgument},
		{name: "a malformed requested id",
			all: []StoreInfo{store(1, 10), store(2, 20)}, requested: []string{sid(1), "xyz"}, err: ErrInvalidArgument},
		{name: "an unregistered requested store",
			all: []StoreInfo{store(1, 10), store(2, 20)}, requested: []string{sid(1), sid(9)}, err: ErrNotFound},
		{name: "an offline requested store",
			all: []StoreInfo{store(1, 10), store(2, 20, away)}, requested: []string{sid(1), sid(2)}, err: ErrUnavailable},
		{name: "all stores on one filesystem are refused",
			all: []StoreInfo{store(1, 10, shares), store(2, 10, shares)}, err: ErrInsufficientStores},
		{name: "requested stores on one filesystem are refused even if another filesystem exists",
			all: []StoreInfo{store(1, 10, shares), store(2, 10, shares), store(3, 30)}, requested: []string{sid(1), sid(2)}, err: ErrInsufficientStores},
		{name: "the testing override turns the refusal into warnings",
			all: []StoreInfo{store(1, 10, shares), store(2, 10, shares)}, allow: true, want: "1,2", warnings: 2},
		{name: "two filesystems with a shared one: allowed, the sharing stores are warned about",
			all: []StoreInfo{store(1, 10, shares), store(2, 10, shares), store(3, 30)}, want: "1,2,3", warnings: 2},
		{name: "a chosen store sharing with a store outside the pool is warned about",
			all: []StoreInfo{store(1, 10, shares), store(2, 10, shares), store(3, 30)}, requested: []string{sid(1), sid(3)}, want: "1,3", warnings: 1},
		{name: "a store without a reported device adds no filesystem",
			all: []StoreInfo{store(1, 10), store(2, 0, noDev)}, err: ErrInsufficientStores},
		{name: "two known filesystems next to an unknown one",
			all: []StoreInfo{store(1, 10), store(2, 0, noDev), store(3, 30)}, want: "1,2,3"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, warnings, err := ChooseStores(tc.all, tc.requested, tc.allow)
			if tc.err != nil {
				if !errors.Is(err, tc.err) || got != nil {
					t.Fatalf("got %v %v, want error %v", chosenIDs(got), err, tc.err)
				}
				return
			}
			if err != nil || chosenIDs(got) != tc.want || len(warnings) != tc.warnings {
				t.Fatalf("got %q warnings=%v err=%v, want %q with %d warnings", chosenIDs(got), warnings, err, tc.want, tc.warnings)
			}
			for _, w := range warnings {
				if w.Code != "stores_share_filesystem" || w.Message == "" {
					t.Fatalf("warning: %+v", w)
				}
			}
		})
	}
	// The insufficient-stores answers map to 503 with Retry-After, like the core's code.
	_, _, err := ChooseStores(nil, nil, false)
	if st, retry, ok := ErrorStatus(err); !ok || st != 503 || retry != RetryAfterSeconds {
		t.Fatalf("ErrorStatus(ErrInsufficientStores) = %d %d %v", st, retry, ok)
	}
}

// fakeOps records what CreatePool asks of the core and can be told to fail.
type fakeOps struct {
	MemberOps // nil: any method CreatePool must not call panics

	failCreateAt int   // fail the nth CreateMember (1-based), 0 = never
	failDelete   error // DeleteMember fails with this
	failPurge    error // PurgeTrash fails with this
	badID        bool  // CreateMember returns a malformed id

	next    int
	log     []string
	live    map[string]string // dir id -> name
	binned  map[string]string // trash id -> dir id
	stores  map[string]string // dir id -> store id
	cancels int               // roll-back calls made with a cancelled context
}

func newFakeOps() *fakeOps {
	return &fakeOps{live: map[string]string{}, binned: map[string]string{}, stores: map[string]string{}}
}

func (f *fakeOps) CreateMember(ctx context.Context, name, storeID string) (string, error) {
	f.next++
	f.log = append(f.log, "mkdir "+name+" 1 "+storeID)
	if f.failCreateAt != 0 && f.next == f.failCreateAt {
		return "", errors.New("mkdir failed")
	}
	if f.badID {
		return "not-an-id", nil
	}
	id := testID(0xd100 + f.next)
	f.live[id], f.stores[id] = name, storeID
	return id, nil
}

func (f *fakeOps) DeleteMember(ctx context.Context, dirID string) (string, error) {
	if ctx.Err() != nil {
		f.cancels++
	}
	f.log = append(f.log, "dir-delete "+dirID)
	if f.failDelete != nil {
		return "", f.failDelete
	}
	if _, ok := f.live[dirID]; !ok {
		return "", ErrNotFound
	}
	delete(f.live, dirID)
	trashID := testID(0x7000 + len(f.log))
	f.binned[trashID] = dirID
	return trashID, nil
}

func (f *fakeOps) PurgeTrash(ctx context.Context, trashID string) error {
	if ctx.Err() != nil {
		f.cancels++
	}
	f.log = append(f.log, "trash-purge "+trashID)
	if f.failPurge != nil {
		return f.failPurge
	}
	if _, ok := f.binned[trashID]; !ok {
		return ErrNotFound
	}
	delete(f.binned, trashID)
	return nil
}

func loadedStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), RegistryFileName)
	st := NewStore(path, nil)
	if err := st.Load(); err != nil {
		t.Fatal(err)
	}
	return st, path
}

func createReq(name string, stores ...int) CreateRequest {
	req := CreateRequest{Name: name, Created: 1765324800, Settings: DefaultSettings()}
	for _, s := range stores {
		req.StoreIDs = append(req.StoreIDs, sid(s))
	}
	return req
}

func TestCreatePool(t *testing.T) {
	st, path := loadedStore(t)
	ops := newFakeOps()
	p, err := CreatePool(context.Background(), ops, st, createReq("raw", 1, 2, 3))
	if err != nil {
		t.Fatal(err)
	}
	if !ValidID(p.ID) || p.Name != "raw" || p.State != StateLive || p.NextSeq != 4 || len(p.Members) != 3 || p.Settings != DefaultSettings() {
		t.Fatalf("pool: %+v", p)
	}
	// One pinned member per store, in order, named by the reserved scheme.
	for i, m := range p.Members {
		wantName, _ := MemberDirName(p.ID, i+1, "raw")
		if m.Seq != i+1 || m.State != MemberActive || ops.live[m.DirID] != wantName || ops.stores[m.DirID] != sid(i+1) {
			t.Fatalf("member %d: %+v (%q on %s)", i+1, m, ops.live[m.DirID], ops.stores[m.DirID])
		}
	}
	if len(ops.log) != 3 {
		t.Fatalf("core calls: %v", ops.log)
	}
	// The registry holds it, in memory and on disk.
	reloaded, err := Load(path)
	if err != nil || reloaded.Pool(p.ID) == nil || len(reloaded.Pool(p.ID).Members) != 3 {
		t.Fatalf("registry on disk: %+v %v", reloaded, err)
	}
	if err := st.View(func(r *Registry) {
		if r.LivePoolByName("raw") == nil {
			t.Error("the pool is not in the store")
		}
	}); err != nil {
		t.Fatal(err)
	}

	// The shared namespace: a second pool or a pool named like a plain directory is refused
	// before anything is created.
	before := len(ops.log)
	if _, err := CreatePool(context.Background(), ops, st, createReq("raw", 1, 2)); !errors.Is(err, ErrNameClash) {
		t.Fatalf("second pool with the name: %v", err)
	}
	req := createReq("docs", 1, 2)
	req.PlainDirNames = []string{"docs", p.Members[0].DirID}
	if _, err := CreatePool(context.Background(), ops, st, req); !errors.Is(err, ErrNameClash) {
		t.Fatalf("pool named like a plain directory: %v", err)
	}
	for name, bad := range map[string]CreateRequest{
		"invalid name":   createReq("a/b", 1, 2),
		"one store":      createReq("x", 1),
		"duplicate":      createReq("x", 1, 1),
		"malformed":      {Name: "x", StoreIDs: []string{sid(1), "zz"}, Settings: DefaultSettings()},
		"bad settings":   {Name: "x", StoreIDs: []string{sid(1), sid(2)}, Settings: Settings{GroupDepth: -1}},
		"taken pool id":  {ID: p.ID, Name: "x", StoreIDs: []string{sid(1), sid(2)}, Settings: DefaultSettings()},
		"malformed pool": {ID: "short", Name: "x", StoreIDs: []string{sid(1), sid(2)}, Settings: DefaultSettings()},
	} {
		if _, err := CreatePool(context.Background(), ops, st, bad); err == nil {
			t.Fatalf("%s: accepted", name)
		}
		var ce *CreateError
		if _, err := CreatePool(context.Background(), ops, st, bad); errors.As(err, &ce) {
			t.Fatalf("%s: a validation error must not be a CreateError: %v", name, err)
		}
	}
	if len(ops.log) != before {
		t.Fatalf("a refused create touched the core: %v", ops.log[before:])
	}
}

func TestCreatePoolRollsBack(t *testing.T) {
	// The third mkdir fails: members 1 and 2 are removed again, newest first, and the registry
	// is never written.
	st, path := loadedStore(t)
	ops := newFakeOps()
	ops.failCreateAt = 3
	_, err := CreatePool(context.Background(), ops, st, createReq("raw", 1, 2, 3))
	var ce *CreateError
	if !errors.As(err, &ce) || ce.Seq != 3 || ce.StoreID != sid(3) || len(ce.Leftovers) != 0 || !strings.Contains(err.Error(), "mkdir failed") {
		t.Fatalf("error: %#v", err)
	}
	if len(ops.live) != 0 || len(ops.binned) != 0 {
		t.Fatalf("members survived the roll-back: live=%v bin=%v", ops.live, ops.binned)
	}
	if len(ops.log) != 7 || !strings.HasPrefix(ops.log[3], "dir-delete "+testID(0xd102)) || !strings.HasPrefix(ops.log[4], "trash-purge ") ||
		!strings.HasPrefix(ops.log[5], "dir-delete "+testID(0xd101)) || !strings.HasPrefix(ops.log[6], "trash-purge ") {
		t.Fatalf("roll-back calls: %v", ops.log)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the registry file was written: %v", err)
	}
	if reg, _ := st.Snapshot(); len(reg.Pools) != 0 {
		t.Fatalf("registry: %+v", reg.Pools)
	}

	// The first mkdir fails: nothing to roll back.
	ops = newFakeOps()
	ops.failCreateAt = 1
	if _, err := CreatePool(context.Background(), ops, st, createReq("raw", 1, 2)); !errors.As(err, &ce) || ce.Seq != 1 || len(ops.log) != 1 {
		t.Fatalf("first mkdir failing: %v %v", err, ops.log)
	}

	// The roll-back runs with a cancelled request context too.
	ops = newFakeOps()
	ops.failCreateAt = 2
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := CreatePool(ctx, ops, st, createReq("raw", 1, 2)); !errors.As(err, &ce) || len(ops.live) != 0 || len(ops.binned) != 0 || ops.cancels != 0 {
		t.Fatalf("roll-back under a cancelled context: %v live=%v cancels=%d", err, ops.live, ops.cancels)
	}

	// What cannot be removed is reported, not hidden.
	ops = newFakeOps()
	ops.failCreateAt = 3
	ops.failPurge = errors.New("purge refused")
	_, err = CreatePool(context.Background(), ops, st, createReq("raw", 1, 2, 3))
	if !errors.As(err, &ce) || len(ce.Leftovers) != 2 || ce.Leftovers[0].TrashID == "" || !strings.Contains(err.Error(), "could not be removed again") {
		t.Fatalf("leftovers after a failed purge: %v", err)
	}
	ops = newFakeOps()
	ops.failCreateAt = 2
	ops.failDelete = errors.New("store went away")
	_, err = CreatePool(context.Background(), ops, st, createReq("raw", 1, 2))
	if !errors.As(err, &ce) || len(ce.Leftovers) != 1 || ce.Leftovers[0].DirID != testID(0xd101) || ce.Leftovers[0].TrashID != "" {
		t.Fatalf("leftovers after a failed dir-delete: %v", err)
	}

	// A core that answers with a malformed directory id fails the creation.
	ops = newFakeOps()
	ops.badID = true
	if _, err := CreatePool(context.Background(), ops, st, createReq("raw", 1, 2)); !errors.As(err, &ce) {
		t.Fatalf("malformed member id: %v", err)
	}

	// A registry that cannot be written: every member is removed again.
	failing := NewStore(path, func(string, []byte, os.FileMode) error { return errors.New("disk full") })
	if err := failing.Load(); err != nil {
		t.Fatal(err)
	}
	ops = newFakeOps()
	_, err = CreatePool(context.Background(), ops, failing, createReq("raw", 1, 2))
	if !errors.As(err, &ce) || ce.Seq != 0 || !strings.Contains(err.Error(), "disk full") || len(ops.live) != 0 || len(ops.binned) != 0 {
		t.Fatalf("failed registry write: %v live=%v", err, ops.live)
	}
	if reg, _ := failing.Snapshot(); len(reg.Pools) != 0 {
		t.Fatalf("a failed write changed the store: %+v", reg.Pools)
	}

	// A registry that was never loaded (corrupt file): refused before any member is created,
	// and the file stays as it is.
	corrupt := filepath.Join(t.TempDir(), RegistryFileName)
	if err := os.WriteFile(corrupt, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	bad := NewStore(corrupt, nil)
	if err := bad.Load(); !errors.Is(err, ErrCorrupt) || bad.Loaded() {
		t.Fatalf("Load of a corrupt file: %v", err)
	}
	ops = newFakeOps()
	if _, err := CreatePool(context.Background(), ops, bad, createReq("raw", 1, 2)); !errors.Is(err, ErrNotLoaded) || len(ops.log) != 0 {
		t.Fatalf("create on an unloaded registry: %v %v", err, ops.log)
	}
	if err := bad.View(func(*Registry) { t.Error("View ran on an unloaded store") }); !errors.Is(err, ErrNotLoaded) {
		t.Fatalf("View on an unloaded store: %v", err)
	}
	if data, _ := os.ReadFile(corrupt); string(data) != "{not json" {
		t.Fatalf("the corrupt file was touched: %q", data)
	}
}

func TestNewID(t *testing.T) {
	a, err := NewID()
	b, err2 := NewID()
	if err != nil || err2 != nil || !ValidID(a) || !ValidID(b) || a == b {
		t.Fatalf("NewID: %q %q %v %v", a, b, err, err2)
	}
}
