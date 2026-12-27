package pool

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"
)

// The pending-operation journal (plan §3.3): <service-dir>/pool-ops.json.
//
// An operation that takes a commit on more than one member (a folder delete, a folder rename, a
// file move over a file on another disk) is not atomic: it is one commit per member. The journal
// makes it restartable. Its entry is written before the first member commit and updated after
// each one, so a daemon that dies in between finds, at its next start, exactly which members
// still owe a commit. The reconciler (engine.go) replays those.
//
// The format is self-describing: every step names the member, the action and its arguments, and
// the entry says whether its steps must run in order. Replay is driven by the steps alone, never
// by the entry's kind, so later kinds (pool_delete, pool_rename, pool_purge, drain, ...) only add
// actions; the file format stays as it is. A file that holds an action this build does not know
// is still valid: the entry is kept and reported as stuck.
//
//	{"version": 1, "ops": [{
//	  "id": "<32 hex>", "kind": "folder_delete", "pool": "<32 hex>", "args": {"path": "shoot-a"},
//	  "created": 1765324800, "finished": 0, "ordered": false,
//	  "steps": [
//	    {"dir_id": "<32 hex>", "action": "folder_delete", "args": {"path": "shoot-a"},
//	     "hide": "shoot-a", "state": "done", "trash_id": "<32 hex>", "result": "applied"},
//	    {"dir_id": "<32 hex>", "action": "folder_delete", "args": {"path": "shoot-a"},
//	     "hide": "shoot-a", "state": "pending", "error_code": "unavailable", "error": "..."}]
//	}]}
//
// Finished entries stay in the file as a short history for the admin (MaxFinishedOps); pending
// entries are never dropped.

const (
	// JournalVersion is the only pool-ops.json version this package reads and writes.
	JournalVersion = 1

	// JournalFileName is the journal's file name inside the service directory.
	JournalFileName = "pool-ops.json"

	// MaxFinishedOps is how many finished entries are kept as history. Older ones are dropped
	// when the file is written.
	MaxFinishedOps = 100

	// maxStepErrorBytes bounds the error text kept per step.
	maxStepErrorBytes = 500
)

// OpKind names a journalled operation. It is informative: replay looks at the steps.
type OpKind string

const (
	OpFolderDelete  OpKind = "folder_delete"  // delete of a folder with everything below it
	OpFolderRmdir   OpKind = "folder_rmdir"   // removal of an empty folder
	OpFolderRename  OpKind = "folder_rename"  // rename or move of a folder
	OpMoveOverwrite OpKind = "move_overwrite" // file move over a file that lives on another member

	// Whole-pool operations (plan §3.7). Their steps act on member directories as wholes.
	OpPoolRename  OpKind = "pool_rename"  // refresh of the pool name embedded in the member names
	OpPoolDelete  OpKind = "pool_delete"  // scheduled delete: every member goes into the bin
	OpPoolRestore OpKind = "pool_restore" // restore of the members a pool delete binned
	OpPoolPurge   OpKind = "pool_purge"   // permanent delete of every member
)

// StepAction is what one step does on one member directory.
type StepAction string

const (
	// ActFolderDelete: `folder-delete DIR path`. The member's part goes into its bin as one item.
	ActFolderDelete StepAction = "folder_delete"
	// ActFolderRmdir: `rmdir DIR path`, only if the member's part of the folder is empty.
	ActFolderRmdir StepAction = "rmdir"
	// ActFolderRename: `folder-rename DIR path new_path`.
	ActFolderRename StepAction = "folder_rename"
	// ActFileDelete: `delete DIR path`. The file goes into the member's bin.
	ActFileDelete StepAction = "file_delete"
	// ActFileMove: `move DIR path new_path` of a file, after making sure the parent folder of
	// new_path exists on the member.
	ActFileMove StepAction = "file_move"

	// The actions below work on a member directory as a whole ("directory-level"). They are
	// only run when the pool's state in the registry asks for them (Engine.apply), they never
	// hold up other writes to the pool, and the catalog (`status`) says whether a `not_found`
	// answer means "already applied".

	// ActDirRename: `dir-rename DIR NAME` to the member name of the pool's current name.
	ActDirRename StepAction = "dir_rename"
	// ActDirDelete: `dir-delete DIR`. The whole member goes into the bin as one item.
	ActDirDelete StepAction = "dir_delete"
	// ActTrashRestore: `trash-restore TRASH_ID` of a member a pool delete binned.
	ActTrashRestore StepAction = "trash_restore"
	// ActTrashPurge: `trash-purge TRASH_ID` of a binned member.
	ActTrashPurge StepAction = "trash_purge"
)

// Step argument keys.
const (
	ArgPath    = "path"
	ArgNewPath = "new_path"
	// ArgName is the pool name a dir_rename step was written for. It is informative: the replay
	// renames to the name the registry holds at that moment.
	ArgName = "name"
	// ArgOldName is the previous pool name in the arguments of a pool_rename entry.
	ArgOldName = "old_name"
	// ArgTrashID is the bin item a trash_restore or trash_purge step works on.
	ArgTrashID = "trash_id"
)

// StepState is the state of one step.
type StepState string

const (
	StepPending StepState = "pending"
	StepDone    StepState = "done"
)

// Results of a finished step.
const (
	// ResultApplied: the member took the commit.
	ResultApplied = "applied"
	// ResultAlreadyApplied: the core answered `not_found` and the member no longer holds the
	// source path, so an earlier attempt had already been committed (§3.3: replays are
	// idempotent).
	ResultAlreadyApplied = "already_applied"
	// ResultMemberGone: the member directory is no longer a live directory of the catalog, so
	// there is nothing left to change.
	ResultMemberGone = "member_gone"
	// ResultCancelled: the step was closed without running (Journal.Cancel): a restore cancelled
	// a pending delete, a later rename replaced an earlier one, or the member was removed.
	ResultCancelled = "cancelled"
)

// Error codes of a step that is still pending.
const (
	// StepErrUnavailable: the member cannot take a commit now (store offline, proof uncertain).
	// The step waits for the store.
	StepErrUnavailable = "unavailable"
	// StepErrUnsupported: this build does not know the action.
	StepErrUnsupported = "unsupported"
	// StepErrFailed: the attempt failed for another reason. The entry is stuck until a later
	// attempt succeeds.
	StepErrFailed = "error"
	// StepErrPoolState: the step waits for the shared directory or its member to change state:
	// the member is in the bin until the pool is restored, or the pool is not in the state the
	// step belongs to. Like an unavailable store this is waiting, not a failure.
	StepErrPoolState = "pool_state"
	// StepErrMemberMissing: the member directory is not a live directory of the catalog.
	StepErrMemberMissing = "member_missing"
)

// Step is one member commit of a journalled operation.
type Step struct {
	DirID  string            `json:"dir_id"`
	Action StepAction        `json:"action"`
	Args   map[string]string `json:"args,omitempty"`
	// Hide, when set, is the hide filter of the step (§3.3): while the step is pending, entries
	// of this member at or below that path are not served on any surface. "" hides the whole
	// member. Only steps that delete carry one.
	Hide    *string   `json:"hide,omitempty"`
	State   StepState `json:"state"`
	TrashID string    `json:"trash_id,omitempty"` // bin item the step created
	Result  string    `json:"result,omitempty"`   // how a done step finished
	// Attempts counts the commits that were tried on the member.
	Attempts int `json:"attempts,omitempty"`
	// ErrorCode and Error describe why a pending step has not finished yet.
	ErrorCode string `json:"error_code,omitempty"`
	Error     string `json:"error,omitempty"`
	Updated   int64  `json:"updated,omitempty"` // Unix seconds of the last change
}

// Path returns the step's "path" argument.
func (s Step) Path() string { return s.Args[ArgPath] }

// NewPath returns the step's "new_path" argument.
func (s Step) NewPath() string { return s.Args[ArgNewPath] }

// Hides reports whether the step, while pending, hides part of its member.
func (s Step) Hides() bool { return s.State == StepPending && s.Hide != nil }

// OpStatus is the state of an entry as the admin sees it.
type OpStatus string

const (
	// OpDone: every step is done.
	OpDone OpStatus = "done"
	// OpRunning: steps are pending and none has failed yet (the operation is in progress, or
	// the daemon stopped before it tried them).
	OpRunning OpStatus = "pending"
	// OpWaiting: the pending steps wait for a store that is not available.
	OpWaiting OpStatus = "waiting"
	// OpStuck: a pending step failed for a reason other than an unavailable store. It is
	// retried, but somebody should look.
	OpStuck OpStatus = "stuck"
)

// Op is one journal entry.
type Op struct {
	ID       string            `json:"id"`
	Kind     OpKind            `json:"kind"`
	Pool     string            `json:"pool"`
	Args     map[string]string `json:"args,omitempty"`
	Created  int64             `json:"created"`            // Unix seconds
	Finished int64             `json:"finished,omitempty"` // Unix seconds; 0 while steps are pending
	// Ordered: a step runs only once every step before it is done. Without it the steps are
	// independent and a member that is away does not hold up the others.
	Ordered bool   `json:"ordered,omitempty"`
	Steps   []Step `json:"steps"`
}

// Done reports whether every step is done.
func (o *Op) Done() bool {
	for _, s := range o.Steps {
		if s.State != StepDone {
			return false
		}
	}
	return true
}

// PendingSteps counts the steps that are not done.
func (o *Op) PendingSteps() int {
	n := 0
	for _, s := range o.Steps {
		if s.State != StepDone {
			n++
		}
	}
	return n
}

// Blocking reports whether the entry holds up other writes to its pool: it has a pending step
// without a hide filter. Such a step leaves the pool half-changed in plain sight (a rename that
// reached one disk only), so nothing else may be written until it is done. A pending step behind
// a hide filter blocks nothing: what it will remove is already invisible. A directory-level step
// (DirLevel) blocks nothing either: member names are never used for serving, and whether a pool
// or a member is served at all is decided by the registry.
func (o *Op) Blocking() bool {
	for _, s := range o.Steps {
		if s.State != StepDone && s.Hide == nil && !DirLevel(s.Action) {
			return true
		}
	}
	return false
}

// Status classifies the entry (see OpStatus).
func (o *Op) Status() OpStatus {
	pending, waiting := false, false
	for _, s := range o.Steps {
		if s.State == StepDone {
			continue
		}
		pending = true
		switch s.ErrorCode {
		case "":
		case StepErrUnavailable, StepErrPoolState:
			waiting = true
		default:
			return OpStuck
		}
	}
	switch {
	case !pending:
		return OpDone
	case waiting:
		return OpWaiting
	}
	return OpRunning
}

// TrashIDs returns the bin items the done steps created, in step order.
func (o *Op) TrashIDs() []string {
	var ids []string
	for _, s := range o.Steps {
		if s.State == StepDone && s.TrashID != "" {
			ids = append(ids, s.TrashID)
		}
	}
	return ids
}

// Clone returns a deep copy.
func (o *Op) Clone() *Op {
	if o == nil {
		return nil
	}
	c := *o
	c.Args = cloneArgs(o.Args)
	c.Steps = make([]Step, len(o.Steps))
	for i, s := range o.Steps {
		c.Steps[i] = s
		c.Steps[i].Args = cloneArgs(s.Args)
		if s.Hide != nil {
			h := *s.Hide
			c.Steps[i].Hide = &h
		}
	}
	return &c
}

func cloneArgs(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	c := make(map[string]string, len(m))
	for k, v := range m {
		c[k] = v
	}
	return c
}

// journalFile is the content of pool-ops.json.
type journalFile struct {
	Version int   `json:"version"`
	Ops     []*Op `json:"ops"`
}

// ErrJournalCorrupt is matched (errors.Is) by every error that says pool-ops.json exists but
// cannot be used. Such a file is never replaced by this package.
var ErrJournalCorrupt = errors.New("pool journal is corrupt")

// ErrInvalidJournal is matched (errors.Is) by every validation error of the journal.
var ErrInvalidJournal = errors.New("invalid pool journal")

// ErrJournalNotLoaded is returned by Journal methods used before a successful Load.
var ErrJournalNotLoaded = errors.New("pool journal is not loaded")

// ErrJournalWrite is matched (errors.Is) by the error of a journal change that could not be
// written to the file. The journal is unchanged then. The wrapped error may name paths of the
// service directory; a surface logs it and answers without it.
var ErrJournalWrite = errors.New("the pool journal could not be written")

// JournalCorruptError reports an unusable journal file.
type JournalCorruptError struct {
	Path string
	Err  error
}

func (e *JournalCorruptError) Error() string {
	return fmt.Sprintf("pool journal %s is corrupt: %v", e.Path, e.Err)
}
func (e *JournalCorruptError) Unwrap() error        { return e.Err }
func (e *JournalCorruptError) Is(target error) bool { return target == ErrJournalCorrupt }

// validToken reports whether s can be a kind, an action or a result: a short lowercase
// identifier. Unknown values are accepted so that a newer build's entries survive.
func validToken(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

// actionArgs lists the path arguments the known actions require.
var actionArgs = map[StepAction][]string{
	ActFolderDelete: {ArgPath},
	ActFolderRmdir:  {ArgPath},
	ActFolderRename: {ArgPath, ArgNewPath},
	ActFileDelete:   {ArgPath},
	ActFileMove:     {ArgPath, ArgNewPath},
}

// dirActions are the actions on a member directory as a whole, with the check of their
// arguments.
var dirActions = map[StepAction]func(args map[string]string) error{
	ActDirRename: func(args map[string]string) error {
		if err := ValidatePoolName(args[ArgName]); err != nil {
			return fmt.Errorf("action %s needs a valid %q argument", ActDirRename, ArgName)
		}
		return nil
	},
	ActDirDelete:    func(map[string]string) error { return nil },
	ActTrashRestore: needTrashID(ActTrashRestore),
	ActTrashPurge:   needTrashID(ActTrashPurge),
}

func needTrashID(a StepAction) func(args map[string]string) error {
	return func(args map[string]string) error {
		if !ValidID(args[ArgTrashID]) {
			return fmt.Errorf("action %s needs a valid %q argument", a, ArgTrashID)
		}
		return nil
	}
}

// DirLevel reports whether the action works on a member directory as a whole (dir_rename,
// dir_delete, trash_restore, trash_purge) and not on a path inside it.
func DirLevel(a StepAction) bool {
	_, ok := dirActions[a]
	return ok
}

// KnownAction reports whether this build can replay the action.
func KnownAction(a StepAction) bool {
	if _, ok := actionArgs[a]; ok {
		return true
	}
	return DirLevel(a)
}

func (s Step) validate() error {
	if !ValidID(s.DirID) {
		return fmt.Errorf("dir_id %q is not %d lowercase hex characters", s.DirID, IDLen)
	}
	if !validToken(string(s.Action)) {
		return fmt.Errorf("invalid action %q", s.Action)
	}
	if s.State != StepPending && s.State != StepDone {
		return fmt.Errorf("unknown state %q", s.State)
	}
	if s.TrashID != "" && !ValidID(s.TrashID) {
		return fmt.Errorf("trash_id %q is malformed", s.TrashID)
	}
	if s.Result != "" && !validToken(s.Result) {
		return fmt.Errorf("invalid result %q", s.Result)
	}
	if s.ErrorCode != "" && !validToken(s.ErrorCode) {
		return fmt.Errorf("invalid error_code %q", s.ErrorCode)
	}
	if s.Attempts < 0 || s.Updated < 0 {
		return errors.New("negative attempts or updated")
	}
	if s.Hide != nil && *s.Hide != "" && !ValidPath(*s.Hide) {
		return fmt.Errorf("hide %q is not a valid path", *s.Hide)
	}
	for _, key := range actionArgs[s.Action] {
		if !ValidPath(s.Args[key]) {
			return fmt.Errorf("action %s needs a valid %q argument", s.Action, key)
		}
	}
	if check := dirActions[s.Action]; check != nil {
		return check(s.Args)
	}
	return nil
}

func (o *Op) validate() error {
	if o == nil {
		return errors.New("entry is null")
	}
	if !ValidID(o.ID) {
		return fmt.Errorf("id %q is not %d lowercase hex characters", o.ID, IDLen)
	}
	if !validToken(string(o.Kind)) {
		return fmt.Errorf("entry %s: invalid kind %q", o.ID, o.Kind)
	}
	if !ValidID(o.Pool) {
		return fmt.Errorf("entry %s: pool %q is malformed", o.ID, o.Pool)
	}
	if o.Created < 0 || o.Finished < 0 {
		return fmt.Errorf("entry %s: negative time", o.ID)
	}
	if len(o.Steps) == 0 {
		return fmt.Errorf("entry %s: no steps", o.ID)
	}
	for i, s := range o.Steps {
		if err := s.validate(); err != nil {
			return fmt.Errorf("entry %s: steps[%d]: %v", o.ID, i, err)
		}
	}
	return nil
}

func validateOps(ops []*Op) error {
	seen := make(map[string]bool, len(ops))
	for i, o := range ops {
		if err := o.validate(); err != nil {
			return fmt.Errorf("%w: ops[%d]: %v", ErrInvalidJournal, i, err)
		}
		if seen[o.ID] {
			return fmt.Errorf("%w: ops[%d]: duplicate id %s", ErrInvalidJournal, i, o.ID)
		}
		seen[o.ID] = true
	}
	return nil
}

// DecodeJournal parses and validates the bytes of a pool-ops.json file. Unknown keys are refused
// (a load followed by a save would drop them); unknown kinds and actions are kept.
func DecodeJournal(data []byte) ([]*Op, error) {
	if trimmed := bytes.TrimSpace(data); len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("not a JSON object")
	}
	var f journalFile
	if err := decodeStrict(data, &f); err != nil {
		return nil, err
	}
	if f.Version != JournalVersion {
		return nil, fmt.Errorf("%w: unsupported version %d (this build reads version %d)", ErrInvalidJournal, f.Version, JournalVersion)
	}
	if err := validateOps(f.Ops); err != nil {
		return nil, err
	}
	if f.Ops == nil {
		f.Ops = []*Op{}
	}
	return f.Ops, nil
}

// EncodeJournal validates the entries and returns the bytes to store.
func EncodeJournal(ops []*Op) ([]byte, error) {
	if err := validateOps(ops); err != nil {
		return nil, err
	}
	if ops == nil {
		ops = []*Op{}
	}
	data, err := json.MarshalIndent(journalFile{Version: JournalVersion, Ops: ops}, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// LoadJournal reads pool-ops.json. A missing file is an empty journal. A file that exists but
// cannot be used is a *JournalCorruptError matching ErrJournalCorrupt; it is left as it is.
func LoadJournal(path string) ([]*Op, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return []*Op{}, nil
		}
		return nil, fmt.Errorf("read pool journal: %w", err)
	}
	ops, err := DecodeJournal(data)
	if err != nil {
		return nil, &JournalCorruptError{Path: path, Err: err}
	}
	return ops, nil
}

// JournalPath returns the journal path inside a service directory.
func JournalPath(serviceDir string) string {
	return filepath.Join(serviceDir, JournalFileName)
}

// Journal is the daemon's handle on pool-ops.json. It is safe for concurrent use.
//
// Like the registry Store it never writes before a successful Load, so a corrupt file is never
// overwritten: Load fails and every later Add or Update fails with ErrJournalNotLoaded. Every
// change is written to the file (atomically, fsynced) before it becomes visible to readers.
type Journal struct {
	path  string
	write WriteFunc

	mu     sync.Mutex
	loaded bool
	ops    []*Op // in the order they were added
	fence  *Fence
	// seq counts the changes of the journal in this process (every write of the file, and every
	// load). A reader that takes no pool mutex uses it to know that the hide filters did not
	// change while it looked at the members (Engine.StableHides).
	seq uint64

	// failed remembers, in memory only, when a step of an entry last failed for a reason other
	// than an unavailable store. Request-driven replays use it to leave a stuck entry alone for
	// a moment instead of running a failing command on every request.
	failed map[string]time.Time
}

// NewJournal returns a journal for the file at path. A nil write uses AtomicWrite.
func NewJournal(path string, write WriteFunc) *Journal {
	if write == nil {
		write = AtomicWrite
	}
	return &Journal{path: path, write: write, fence: &Fence{}, failed: map[string]time.Time{}}
}

// SetFence attaches a shared write fence (also used by Store).
func (j *Journal) SetFence(f *Fence) {
	j.mu.Lock()
	j.fence = f
	j.mu.Unlock()
}

// Fenced reports whether writes are refused after an in-doubt registry or journal save.
func (j *Journal) Fenced() (string, bool) {
	j.mu.Lock()
	f := j.fence
	j.mu.Unlock()
	return f.Tripped()
}

// Path returns the journal file path.
func (j *Journal) Path() string { return j.path }

// Load reads the journal file (see LoadJournal). On error the journal stays, or becomes,
// unloaded.
func (j *Journal) Load() error {
	ops, err := LoadJournal(j.path)
	j.mu.Lock()
	defer j.mu.Unlock()
	if err != nil {
		j.loaded, j.ops = false, nil
		j.seq++
		return err
	}
	j.loaded, j.ops = true, ops
	j.seq++
	return nil
}

// Loaded reports whether the last Load succeeded.
func (j *Journal) Loaded() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.loaded
}

// pruned returns ops without the oldest finished entries beyond MaxFinishedOps.
func pruned(ops []*Op) []*Op {
	var finished []*Op
	for _, o := range ops {
		if o.Done() {
			finished = append(finished, o)
		}
	}
	if len(finished) <= MaxFinishedOps {
		return ops
	}
	sort.SliceStable(finished, func(a, b int) bool { return finished[a].Finished < finished[b].Finished })
	drop := make(map[string]bool, len(finished)-MaxFinishedOps)
	for _, o := range finished[:len(finished)-MaxFinishedOps] {
		drop[o.ID] = true
	}
	out := make([]*Op, 0, len(ops)-len(drop))
	for _, o := range ops {
		if !drop[o.ID] {
			out = append(out, o)
		}
	}
	return out
}

// save writes next and makes it current. The caller holds j.mu.
func (j *Journal) save(next []*Op) error {
	if msg, fenced := j.fence.Tripped(); fenced {
		return fmt.Errorf("%w: %s", ErrFenced, msg)
	}
	next = pruned(next)
	data, err := EncodeJournal(next)
	if err != nil {
		return err
	}
	err = j.write(j.path, data, registryFileMode)
	if err == nil && TestFault("jr_dirsync") {
		err = &ReplacedError{Path: j.path, Err: syscall.EIO}
	}
	if err != nil {
		if IsReplaced(err) {
			j.ops = next
			j.seq++
			j.fence.Trip("journal")
		}
		return fmt.Errorf("%w: %w", ErrJournalWrite, err)
	}
	j.ops = next
	j.seq++
	return nil
}

// Add appends an entry and writes the file. When it returns nil the entry is durable: this is
// the write that must precede the first member commit of the operation.
func (j *Journal) Add(op *Op) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.loaded {
		return ErrJournalNotLoaded
	}
	next := make([]*Op, 0, len(j.ops)+1)
	next = append(next, j.ops...)
	next = append(next, op.Clone())
	return j.save(next)
}

// Update applies fn to a copy of the entry with this id, writes the file and returns a copy of
// the stored entry. If fn or the write fails the journal is unchanged. now stamps Finished when
// the last step became done.
func (j *Journal) Update(id string, now int64, fn func(op *Op) error) (*Op, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.loaded {
		return nil, ErrJournalNotLoaded
	}
	next := make([]*Op, len(j.ops))
	copy(next, j.ops)
	for i, o := range next {
		if o.ID != id {
			continue
		}
		c := o.Clone()
		if err := fn(c); err != nil {
			return nil, err
		}
		if c.Done() && c.Finished == 0 {
			c.Finished = now
			delete(j.failed, id)
		}
		next[i] = c
		if err := j.save(next); err != nil {
			return nil, err
		}
		return c.Clone(), nil
	}
	return nil, fmt.Errorf("%w: journal entry %s", ErrNotFound, id)
}

// Cancel closes pending steps of an entry without running them (plan §3.7: a restore cancels
// the pending delete steps; the members they name were never changed and simply stay as they
// are). match selects the steps; nil means every pending step. A cancelled step is recorded as
// done with the given result ("" means ResultCancelled), so the file format does not change. An
// entry without a matching pending step is returned as it is, without a write. If the write
// fails the journal is unchanged.
func (j *Journal) Cancel(id string, now int64, result string, match func(s Step) bool) (*Op, error) {
	if result == "" {
		result = ResultCancelled
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.loaded {
		return nil, ErrJournalNotLoaded
	}
	for i, o := range j.ops {
		if o.ID != id {
			continue
		}
		c := o.Clone()
		changed := false
		for k := range c.Steps {
			st := &c.Steps[k]
			if st.State == StepDone || (match != nil && !match(*st)) {
				continue
			}
			st.State, st.Result = StepDone, result
			st.ErrorCode, st.Error, st.Updated = "", "", now
			changed = true
		}
		if !changed {
			return c, nil
		}
		if c.Done() && c.Finished == 0 {
			c.Finished = now
			delete(j.failed, id)
		}
		next := make([]*Op, len(j.ops))
		copy(next, j.ops)
		next[i] = c
		if err := j.save(next); err != nil {
			return nil, err
		}
		return c.Clone(), nil
	}
	return nil, fmt.Errorf("%w: journal entry %s", ErrNotFound, id)
}

// Get returns a copy of the entry with this id, or nil. Finished entries are found only while
// they are among the MaxFinishedOps kept as history.
func (j *Journal) Get(id string) *Op {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, o := range j.ops {
		if o.ID == id {
			return o.Clone()
		}
	}
	return nil
}

// Ops returns a copy of every entry, pending and finished, in the order they were added.
func (j *Journal) Ops() []*Op {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]*Op, len(j.ops))
	for i, o := range j.ops {
		out[i] = o.Clone()
	}
	return out
}

// Pending returns a copy of the entries that have pending steps, oldest first. poolID "" means
// every pool.
func (j *Journal) Pending(poolID string) []*Op {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []*Op
	for _, o := range j.ops {
		if (poolID == "" || o.Pool == poolID) && !o.Done() {
			out = append(out, o.Clone())
		}
	}
	return out
}

// HasPending reports whether a pool has an entry with pending steps. It does no I/O.
func (j *Journal) HasPending(poolID string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, o := range j.ops {
		if o.Pool == poolID && !o.Done() {
			return true
		}
	}
	return false
}

// PendingPools returns the ids of the pools that have pending steps.
func (j *Journal) PendingPools() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	seen := map[string]bool{}
	var out []string
	for _, o := range j.ops {
		if !o.Done() && !seen[o.Pool] {
			seen[o.Pool] = true
			out = append(out, o.Pool)
		}
	}
	return out
}

// Blocking reports whether a pool has a pending step without a hide filter (Op.Blocking).
func (j *Journal) Blocking(poolID string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, o := range j.ops {
		if o.Pool == poolID && o.Blocking() {
			return true
		}
	}
	return false
}

// PendingMembers returns the member directories of a pool that have a pending step on a path.
// Directory-level steps (DirLevel) do not count: they name no path a folder operation could
// move.
func (j *Journal) PendingMembers(poolID string) map[string]bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := map[string]bool{}
	for _, o := range j.ops {
		if o.Pool != poolID {
			continue
		}
		for _, s := range o.Steps {
			if s.State != StepDone && !DirLevel(s.Action) {
				out[s.DirID] = true
			}
		}
	}
	return out
}

// Hides returns the hide filters of every pending step (§3.3), by member directory.
func (j *Journal) Hides() Hides {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.hidesLocked()
}

// Seq returns the change counter of the journal.
func (j *Journal) Seq() uint64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.seq
}

// HidesSeq returns the hide filters and the change counter they belong to, read together.
func (j *Journal) HidesSeq() (Hides, uint64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.hidesLocked(), j.seq
}

func (j *Journal) hidesLocked() Hides {
	var h Hides
	for _, o := range j.ops {
		for _, s := range o.Steps {
			if s.State == StepPending && diskAction(s.Action) {
				// A member that is being drained takes nothing new, the file a drain is moving
				// right now is visible on exactly one member, and a member that is being
				// forgotten is read as away (disks.go).
				if h == nil {
					h = Hides{}
				}
				s.diskHides(h)
			}
			if s.memberLeft() {
				// A request that read the registry a moment before the member left it still
				// names the member directory, which the catalog no longer knows. As long as the
				// entry is kept, that directory is read as away and empty (a directory id is
				// never used again), not as a member that failed its proof.
				if h == nil {
					h = Hides{}
				}
				h.mark(s.DirID, leavingMark)
			}
			if !s.Hides() {
				continue
			}
			if h == nil {
				h = Hides{}
			}
			h[s.DirID] = append(h[s.DirID], *s.Hide)
		}
	}
	return h
}

// noteFailure and lastFailure keep the in-memory time of an entry's last hard failure.
func (j *Journal) noteFailure(id string, at time.Time) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.failed[id] = at
}

func (j *Journal) lastFailure(id string) (time.Time, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	t, ok := j.failed[id]
	return t, ok
}
