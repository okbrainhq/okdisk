package pool

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func sampleOp(n int, steps ...Step) *Op {
	return &Op{ID: testID(0x100 + n), Kind: OpFolderDelete, Pool: testID(0xa), Args: map[string]string{ArgPath: "shoot-a"},
		Created: 1765324800, Steps: steps}
}

func delStep(seq int, state StepState) Step {
	path := "shoot-a"
	return Step{DirID: dirOf(seq), Action: ActFolderDelete, Args: map[string]string{ArgPath: path}, Hide: &path, State: state}
}

func TestJournalRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := JournalPath(dir)
	j := NewJournal(path, nil)

	// Nothing is written before a load, and a missing file is an empty journal.
	if err := j.Add(sampleOp(1, delStep(1, StepPending))); !errors.Is(err, ErrJournalNotLoaded) {
		t.Fatalf("Add before Load: %v", err)
	}
	if err := j.Load(); err != nil || !j.Loaded() || len(j.Ops()) != 0 {
		t.Fatalf("load of a missing file: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("loading must not create the file: %v", err)
	}

	op := sampleOp(1, delStep(1, StepPending), delStep(2, StepPending))
	if err := j.Add(op); err != nil {
		t.Fatal(err)
	}
	// The entry is on disk when Add returns, with mode 0600 and no temporary file left.
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("journal file: %v %v", info, err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".tmp-*")); len(left) != 0 {
		t.Fatalf("temporary files: %v", left)
	}
	disk, err := LoadJournal(path)
	if err != nil || len(disk) != 1 || !reflect.DeepEqual(disk[0], op) {
		t.Fatalf("on disk after Add: %+v %v", disk, err)
	}
	// The caller's value and the stored one are independent.
	op.Steps[0].State = StepDone
	if got := j.Ops()[0]; got.Steps[0].State != StepPending {
		t.Fatal("the journal kept a reference to the caller's entry")
	}

	// Update: one step done, with its bin item.
	updated, err := j.Update(op.ID, 1765324900, func(o *Op) error {
		o.Steps[0].State, o.Steps[0].TrashID, o.Steps[0].Result, o.Steps[0].Attempts = StepDone, testID(0x77), ResultApplied, 1
		return nil
	})
	if err != nil || updated.Done() || updated.Finished != 0 || updated.PendingSteps() != 1 {
		t.Fatalf("update: %+v %v", updated, err)
	}
	// A failed update changes neither memory nor the file.
	before, _ := os.ReadFile(path)
	if _, err := j.Update(op.ID, 1, func(o *Op) error { o.Steps[1].State = StepDone; return errors.New("no") }); err == nil {
		t.Fatal("a failing update must fail")
	}
	if _, err := j.Update(op.ID, 1, func(o *Op) error { o.Steps[1].TrashID = "nonsense"; return nil }); !errors.Is(err, ErrInvalidJournal) {
		t.Fatalf("an invalid update must be refused: %v", err)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) || j.Ops()[0].Steps[1].State != StepPending {
		t.Fatal("a refused update changed the journal")
	}
	if _, err := j.Update(testID(0x999), 1, func(o *Op) error { return nil }); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update of an unknown entry: %v", err)
	}

	// A second journal on the same file (a restart) sees exactly the same entries.
	j2 := NewJournal(path, nil)
	if err := j2.Load(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(j.Ops(), j2.Ops()) {
		t.Fatalf("reload differs:\n%+v\n%+v", j.Ops(), j2.Ops())
	}
	got := j2.Ops()[0]
	if got.Steps[0].TrashID != testID(0x77) || got.Steps[0].Result != ResultApplied || *got.Steps[1].Hide != "shoot-a" || got.Args[ArgPath] != "shoot-a" {
		t.Fatalf("reloaded entry: %+v", got)
	}

	// The last step: the entry is finished and stamped.
	done, err := j2.Update(op.ID, 1765325000, func(o *Op) error { o.Steps[1].State, o.Steps[1].Result = StepDone, ResultAlreadyApplied; return nil })
	if err != nil || !done.Done() || done.Finished != 1765325000 || done.Status() != OpDone {
		t.Fatalf("finishing update: %+v %v", done, err)
	}
	if j2.HasPending(op.Pool) || len(j2.Pending("")) != 0 || len(j2.Hides()) != 0 {
		t.Fatal("a finished entry must not count as pending or hide anything")
	}
	if ids := done.TrashIDs(); len(ids) != 1 || ids[0] != testID(0x77) {
		t.Fatalf("trash ids: %v", ids)
	}
}

func TestJournalViews(t *testing.T) {
	j := NewJournal(JournalPath(t.TempDir()), nil)
	if err := j.Load(); err != nil {
		t.Fatal(err)
	}
	other := testID(0xb)
	waiting := sampleOp(1, delStep(1, StepDone), delStep(2, StepPending))
	waiting.Steps[1].ErrorCode = StepErrUnavailable
	rename := &Op{ID: testID(0x102), Kind: OpFolderRename, Pool: other, Ordered: true, Created: 5,
		Steps: []Step{{DirID: dirOf(3), Action: ActFolderRename, Args: map[string]string{ArgPath: "a", ArgNewPath: "b"}, State: StepPending, ErrorCode: StepErrFailed, Error: "boom"}}}
	fresh := sampleOp(3, delStep(1, StepPending))
	for _, op := range []*Op{waiting, rename, fresh} {
		if err := j.Add(op); err != nil {
			t.Fatal(err)
		}
	}
	if err := j.Add(waiting); !errors.Is(err, ErrInvalidJournal) {
		t.Fatalf("a duplicate id must be refused: %v", err)
	}
	if waiting.Status() != OpWaiting || rename.Status() != OpStuck || fresh.Status() != OpRunning {
		t.Fatalf("status: %s %s %s", waiting.Status(), rename.Status(), fresh.Status())
	}
	if waiting.Blocking() || !rename.Blocking() {
		t.Fatal("a pending delete behind a hide filter blocks nothing; a pending rename does")
	}
	if !j.Blocking(other) || j.Blocking(testID(0xa)) {
		t.Fatal("Blocking per pool")
	}
	if got := j.PendingPools(); len(got) != 2 {
		t.Fatalf("pending pools: %v", got)
	}
	if got := j.Pending(testID(0xa)); len(got) != 2 || got[0].ID != waiting.ID || got[1].ID != fresh.ID {
		t.Fatalf("pending of one pool, oldest first: %+v", got)
	}
	h := j.Hides()
	if !reflect.DeepEqual(h, Hides{dirOf(2): {"shoot-a"}, dirOf(1): {"shoot-a"}}) {
		t.Fatalf("hides: %v", h)
	}
	if pm := j.PendingMembers(testID(0xa)); !pm[dirOf(1)] || !pm[dirOf(2)] || pm[dirOf(3)] {
		t.Fatalf("pending members: %v", pm)
	}
}

func TestJournalKeepsUnknownKindsAndActions(t *testing.T) {
	// A later build's entry (pool_delete with a dir_delete step and a whole-member hide filter)
	// loads, survives a save and is reported as it is.
	raw := `{"version": 1, "ops": [{"id": "` + testID(0x1) + `", "kind": "pool_delete", "pool": "` + testID(0xa) + `",
	  "created": 7, "steps": [{"dir_id": "` + dirOf(1) + `", "action": "dir_delete", "hide": "", "state": "pending"}]}]}`
	dir := t.TempDir()
	path := JournalPath(dir)
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	j := NewJournal(path, nil)
	if err := j.Load(); err != nil {
		t.Fatal(err)
	}
	op := j.Ops()[0]
	if op.Kind != "pool_delete" || op.Steps[0].Action != "dir_delete" || KnownAction(op.Steps[0].Action) || op.Steps[0].Hide == nil || *op.Steps[0].Hide != "" {
		t.Fatalf("loaded: %+v", op)
	}
	if h := j.Hides(); !h.Covers(dirOf(1), "anything/below") || !h.Covers(dirOf(1), "") || h.Covers(dirOf(2), "anything") {
		t.Fatalf("a hide filter of \"\" hides the whole member: %v", h)
	}
	if err := j.Add(sampleOp(2, delStep(2, StepPending))); err != nil {
		t.Fatal(err)
	}
	again, err := LoadJournal(path)
	if err != nil || len(again) != 2 || again[0].Kind != "pool_delete" || again[0].Steps[0].Action != "dir_delete" || again[0].Steps[0].Hide == nil {
		t.Fatalf("after a save: %+v %v", again, err)
	}
}

func TestJournalCorruptFileIsNeverOverwritten(t *testing.T) {
	good := `{"version": 1, "ops": [{"id": "` + testID(1) + `", "kind": "folder_delete", "pool": "` + testID(0xa) + `", "created": 1,
	  "steps": [{"dir_id": "` + dirOf(1) + `", "action": "folder_delete", "args": {"path": "a"}, "state": "pending"}]}]}`
	if _, err := DecodeJournal([]byte(good)); err != nil {
		t.Fatalf("the reference document must be valid: %v", err)
	}
	cases := map[string]string{
		"empty file":          "",
		"truncated":           good[:len(good)/2],
		"not an object":       "[]",
		"null":                "null",
		"trailing data":       good + "{}",
		"unsupported version": strings.Replace(good, `"version": 1`, `"version": 2`, 1),
		"unknown key":         strings.Replace(good, `"created": 1`, `"created": 1, "surprise": true`, 1),
		"unknown step key":    strings.Replace(good, `"state": "pending"`, `"state": "pending", "extra": 1`, 1),
		"malformed id":        strings.Replace(good, testID(1), "nothex", 1),
		"malformed pool":      strings.Replace(good, testID(0xa), "short", 1),
		"malformed dir_id":    strings.Replace(good, dirOf(1), "x", 1),
		"unknown state":       strings.Replace(good, `"state": "pending"`, `"state": "maybe"`, 1),
		"no steps":            strings.Replace(good, good[strings.Index(good, `"steps"`):], `"steps": []}]}`, 1),
		"missing path arg":    strings.Replace(good, `"args": {"path": "a"}, `, ``, 1),
		"invalid path arg":    strings.Replace(good, `{"path": "a"}`, `{"path": "a//b"}`, 1),
		"invalid hide":        strings.Replace(good, `"state": "pending"`, `"hide": "../x", "state": "pending"`, 1),
		"invalid action":      strings.Replace(good, `"action": "folder_delete"`, `"action": "Folder Delete"`, 1),
		"invalid trash_id":    strings.Replace(good, `"state": "pending"`, `"state": "done", "trash_id": "zz"`, 1),
		"negative created":    strings.Replace(good, `"created": 1`, `"created": -1`, 1),
		"duplicate entry id":  dupOps(good),
	}
	for name, content := range cases {
		dir := t.TempDir()
		path := JournalPath(dir)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		j := NewJournal(path, nil)
		err := j.Load()
		var ce *JournalCorruptError
		if !errors.Is(err, ErrJournalCorrupt) || !errors.As(err, &ce) || ce.Path != path || !strings.Contains(err.Error(), path) {
			t.Fatalf("%s: Load = %v, want a JournalCorruptError naming the file", name, err)
		}
		if j.Loaded() || len(j.Ops()) != 0 || j.HasPending(testID(0xa)) {
			t.Fatalf("%s: a corrupt journal must stay unloaded and empty", name)
		}
		// Nothing can be written through the unloaded journal, so the file stays as it is.
		if err := j.Add(sampleOp(9, delStep(1, StepPending))); !errors.Is(err, ErrJournalNotLoaded) {
			t.Fatalf("%s: Add on a corrupt journal: %v", name, err)
		}
		if _, err := j.Update(testID(1), 1, func(*Op) error { return nil }); !errors.Is(err, ErrJournalNotLoaded) {
			t.Fatalf("%s: Update on a corrupt journal: %v", name, err)
		}
		if got, _ := os.ReadFile(path); string(got) != content {
			t.Fatalf("%s: the corrupt file was touched", name)
		}
		if left, _ := filepath.Glob(filepath.Join(dir, ".tmp-*")); len(left) != 0 {
			t.Fatalf("%s: temporary files: %v", name, left)
		}
	}
}

// dupOps returns a journal document that lists the entry of good twice.
func dupOps(good string) string {
	start := strings.Index(good, `[{`) + 1
	end := strings.LastIndex(good, `]}`)
	entry := good[start:end]
	return good[:start] + entry + "," + entry + good[end:]
}

func TestJournalWriteFailureKeepsTheOldState(t *testing.T) {
	dir := t.TempDir()
	fail := false
	j := NewJournal(JournalPath(dir), func(path string, data []byte, mode os.FileMode) error {
		if fail {
			return errors.New("disk full")
		}
		return AtomicWrite(path, data, mode)
	})
	if err := j.Load(); err != nil {
		t.Fatal(err)
	}
	if err := j.Add(sampleOp(1, delStep(1, StepPending))); err != nil {
		t.Fatal(err)
	}
	fail = true
	if err := j.Add(sampleOp(2, delStep(1, StepPending))); !errors.Is(err, ErrJournalWrite) {
		t.Fatalf("Add must fail when the file cannot be written: %v", err)
	}
	if _, err := j.Update(testID(0x101), 1, func(o *Op) error { o.Steps[0].State = StepDone; return nil }); !errors.Is(err, ErrJournalWrite) {
		t.Fatalf("Update must fail when the file cannot be written: %v", err)
	}
	if ops := j.Ops(); len(ops) != 1 || ops[0].Steps[0].State != StepPending {
		t.Fatalf("a failed write must not change what readers see: %+v", ops)
	}
}

func TestJournalPrunesOnlyFinishedEntries(t *testing.T) {
	j := NewJournal(JournalPath(t.TempDir()), nil)
	if err := j.Load(); err != nil {
		t.Fatal(err)
	}
	pending := sampleOp(0, delStep(1, StepPending))
	if err := j.Add(pending); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= MaxFinishedOps+5; i++ {
		op := sampleOp(i, delStep(1, StepDone))
		op.Finished = int64(1000 + i)
		if err := j.Add(op); err != nil {
			t.Fatal(err)
		}
	}
	ops := j.Ops()
	if len(ops) != MaxFinishedOps+1 || ops[0].ID != pending.ID {
		t.Fatalf("%d entries kept, first %s; want the pending one and %d finished", len(ops), ops[0].ID, MaxFinishedOps)
	}
	// The oldest finished entries went, the newest stayed.
	if ops[1].Finished != 1006 || ops[len(ops)-1].Finished != int64(1000+MaxFinishedOps+5) {
		t.Fatalf("history window: %d .. %d", ops[1].Finished, ops[len(ops)-1].Finished)
	}
}
