package pool

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// "Forget lost disk" (plan §3.8 "Disk lost for good", Phase 5).
//
// A member whose store is lost for good can never be deleted the ordinary way: `dir-delete` is a
// commit and needs the store. The core's `dir-forget` (FORMAT.md §4b) drops such a directory
// from the catalog, and with it the catalog's index of the directory: the only list of the files
// that were on the disk. So the order is fixed, and it is the order of the entry's steps:
//
//	1. lost_export       write the list of the member's files to <service-dir>/pool-lost/
//	2. dir_forget        `dir-forget` the member directory; the registry drops the member
//	3. store_unregister  `unregister` the store, when nothing else is on it
//
// The steps run in order, so the member is never forgotten before the list is safely on disk
// (step 2 looks for the file once more), and a daemon that dies after any step resumes at the
// next one. Nothing is forgotten twice: a repeated `dir-forget` answers `not_found` from the
// core's receipt, and the step then reads the catalog to see that the directory is gone.
//
// A refusal changes nothing. If the core refuses the forget, the entry is closed, the list is
// removed again and the member stays what it was. The daemon cannot tell an unplugged disk from
// a lost one any better than the core can; the admin's confirmation is the statement that the
// disk will not come back.
//
// Never resurrected. The forgotten directory is in no pool and in no catalog. If the disk is
// plugged in again, the core's `check` reports the directory as unknown (`"forgotten": true`)
// and nothing serves it; `pool check` reports it as forgotten_member_returned.
//
// The caller holds the pool's mutex.

// LostFilesFormat names the format of a list of lost files.
const LostFilesFormat = "okdisk-lost-files-v1"

// LostDirName is the directory of the lists inside the service directory.
const LostDirName = "pool-lost"

// LostDirPath returns the directory of the lists of lost files inside a service directory.
func LostDirPath(serviceDir string) string { return filepath.Join(serviceDir, LostDirName) }

// LostFileName is the name of the list a forget writes: one per journal entry, so a replay
// writes the same file again.
func LostFileName(poolID string, seq int, opID string) string {
	return fmt.Sprintf("lost-%s-m%d-%s.jsonl", poolID, seq, opID)
}

// ValidLostFileName reports whether name can be the name of a list of lost files. It is what a
// download route may open: lowercase letters, digits and '-', between "lost-" and ".jsonl".
func ValidLostFileName(name string) bool {
	if len(name) > 160 || !strings.HasPrefix(name, "lost-") || !strings.HasSuffix(name, ".jsonl") {
		return false
	}
	mid := name[len("lost-") : len(name)-len(".jsonl")]
	if mid == "" {
		return false
	}
	for i := 0; i < len(mid); i++ {
		c := mid[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// The lines of a list of lost files (JSON Lines, one object per line).
//
//	{"type":"header","format":"okdisk-lost-files-v1","pool":"<id>","pool_name":"raw","member":2,
//	 "dir":"<member directory id>","store":"<store id>","store_path":"/mnt/b","created":1765324800,
//	 "operation":"<journal entry id>","index_available":true}
//	{"type":"file","path":"shoot-a/IMG_1.CR3","size":1,"sha256":"…","generation":7,"mtime":1765324800}
//	…
//	{"type":"summary","files":2,"bytes":3,"complete":true}
//
// "mtime" (Unix seconds) is present when the index has a modification time for the file.
// "pending_delete": true marks a file a client had already deleted while the disk was away (the
// delete was still waiting for the disk). The summary is the last line; a file without it was
// not written completely and is never left under its final name.
type lostHeader struct {
	Type           string `json:"type"`
	Format         string `json:"format"`
	Pool           string `json:"pool"`
	PoolName       string `json:"pool_name"`
	Member         int    `json:"member"`
	Dir            string `json:"dir"`
	Store          string `json:"store,omitempty"`
	StorePath      string `json:"store_path,omitempty"`
	Created        int64  `json:"created"`
	Operation      string `json:"operation"`
	IndexAvailable bool   `json:"index_available"`
	Note           string `json:"note,omitempty"`
}

type lostFile struct {
	Type          string `json:"type"`
	Path          string `json:"path"`
	Size          int64  `json:"size"`
	SHA256        string `json:"sha256,omitempty"`
	Generation    int64  `json:"generation,omitempty"`
	Mtime         *int64 `json:"mtime,omitempty"`
	PendingDelete bool   `json:"pending_delete,omitempty"`
}

type lostSummary struct {
	Type     string `json:"type"`
	Files    int64  `json:"files"`
	Bytes    int64  `json:"bytes"`
	Complete bool   `json:"complete"`
}

// LostFileInfo describes one list of lost files: its header and its summary.
type LostFileInfo struct {
	Name           string `json:"name"`
	Pool           string `json:"pool"`
	PoolName       string `json:"pool_name"`
	Member         int    `json:"member"`
	Dir            string `json:"dir"`
	Store          string `json:"store,omitempty"`
	StorePath      string `json:"store_path,omitempty"`
	Created        int64  `json:"created"`
	Operation      string `json:"operation"`
	IndexAvailable bool   `json:"index_available"`
	Files          int64  `json:"files"`
	Bytes          int64  `json:"bytes"`
	// Complete: the summary line is there. Lists are written under a temporary name and renamed
	// when complete, so this is false only for a file somebody changed by hand.
	Complete  bool  `json:"complete"`
	SizeBytes int64 `json:"size_bytes"` // size of the list itself
}

// ReadLostFileInfo reads the header and the summary of a list of lost files.
func ReadLostFileInfo(path string) (LostFileInfo, error) {
	info := LostFileInfo{Name: filepath.Base(path)}
	f, err := os.Open(path)
	if err != nil {
		return info, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return info, err
	}
	info.SizeBytes = st.Size()
	first, err := bufio.NewReaderSize(f, 64<<10).ReadBytes('\n')
	if err != nil && err != io.EOF {
		return info, err
	}
	var h lostHeader
	if json.Unmarshal(first, &h) != nil || h.Type != "header" || h.Format != LostFilesFormat {
		return info, fmt.Errorf("%s is not a list of lost files", info.Name)
	}
	info.Pool, info.PoolName, info.Member, info.Dir = h.Pool, h.PoolName, h.Member, h.Dir
	info.Store, info.StorePath, info.Created, info.Operation, info.IndexAvailable = h.Store, h.StorePath, h.Created, h.Operation, h.IndexAvailable
	// The summary is the last line.
	const tail = 4096
	off := st.Size() - tail
	if off < 0 {
		off = 0
	}
	buf := make([]byte, st.Size()-off)
	if _, err := f.ReadAt(buf, off); err != nil && err != io.EOF {
		return info, err
	}
	buf = bytes.TrimRight(buf, "\n")
	if i := bytes.LastIndexByte(buf, '\n'); i >= 0 {
		buf = buf[i+1:]
	}
	var s lostSummary
	if json.Unmarshal(buf, &s) == nil && s.Type == "summary" {
		info.Files, info.Bytes, info.Complete = s.Files, s.Bytes, s.Complete
	}
	return info, nil
}

// ListLostFiles returns the lists of lost files in dir, newest first. A missing directory is an
// empty list; a file that is not a list is left out.
func ListLostFiles(dir string) ([]LostFileInfo, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []LostFileInfo{}, nil
		}
		return nil, err
	}
	out := []LostFileInfo{}
	for _, ent := range entries {
		if ent.IsDir() || !ValidLostFileName(ent.Name()) {
			continue
		}
		info, err := ReadLostFileInfo(filepath.Join(dir, ent.Name()))
		if err != nil {
			continue
		}
		out = append(out, info)
	}
	sort.SliceStable(out, func(a, b int) bool {
		if out[a].Created != out[b].Created {
			return out[a].Created > out[b].Created
		}
		return out[a].Name < out[b].Name
	})
	return out, nil
}

// lostWriter writes a list under a temporary name; commit makes it durable under its own.
type lostWriter struct {
	path string
	tmp  *os.File
	buf  *bufio.Writer
	enc  *json.Encoder
	sum  lostSummary
}

func newLostWriter(dir, name string) (*lostWriter, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-lost-*")
	if err != nil {
		return nil, err
	}
	w := &lostWriter{path: filepath.Join(dir, name), tmp: tmp, buf: bufio.NewWriterSize(tmp, 256<<10)}
	w.enc = json.NewEncoder(w.buf)
	w.enc.SetEscapeHTML(false)
	return w, nil
}

func (w *lostWriter) abort() {
	_ = w.tmp.Close()
	_ = os.Remove(w.tmp.Name())
}

// commit writes the summary and makes the file durable: flush, fsync, rename, fsync of the
// directory. Only then does the list exist under its name.
func (w *lostWriter) commit() error {
	w.sum.Type, w.sum.Complete = "summary", true
	if err := w.enc.Encode(w.sum); err != nil {
		return err
	}
	if err := w.buf.Flush(); err != nil {
		return err
	}
	if err := w.tmp.Chmod(registryFileMode); err != nil {
		return err
	}
	if err := w.tmp.Sync(); err != nil {
		return err
	}
	if err := w.tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(w.tmp.Name(), w.path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(w.path))
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// removeLostFile removes a list whose forget did not happen.
func (e *Engine) removeLostFile(name string) {
	if e.LostDir == "" || !ValidLostFileName(name) {
		return
	}
	if err := os.Remove(filepath.Join(e.LostDir, name)); err == nil {
		_ = syncDir(e.LostDir)
	}
}

// usableCatalog reads the catalog for a step; a catalog nothing can be decided on makes the step
// wait.
func (e *Engine) usableCatalog(ctx context.Context) (Catalog, error) {
	cat, err := e.Ops.Catalog(ctx)
	if err != nil {
		return Catalog{}, fmt.Errorf("the catalog could not be read: %w", err)
	}
	if !cat.Usable {
		return Catalog{}, fmt.Errorf("%w: the catalog is not usable now", errStepWaits)
	}
	return cat, nil
}

// applyLostExport writes the list of the member's files. The catalog still has the directory
// (the forget is the next step), and its index lists the files also while the store is away.
func (e *Engine) applyLostExport(ctx context.Context, op *Op, s Step) (string, error) {
	name := s.Args[ArgFile]
	if e.LostDir == "" || !ValidLostFileName(name) {
		return "", errors.New("there is no place to write the list of lost files to")
	}
	cat, err := e.usableCatalog(ctx)
	if err != nil {
		return "", err
	}
	path := filepath.Join(e.LostDir, name)
	live := cat.Where(s.DirID) == WhereLive
	if !live {
		if _, err := os.Stat(path); err == nil {
			return ResultAlreadyApplied, nil // written before the directory left the catalog
		}
	}
	head := lostHeader{Type: "header", Format: LostFilesFormat, Pool: op.Pool, Dir: s.DirID, Created: e.now().Unix(),
		Operation: op.ID, IndexAvailable: live, Member: int(argInt(op.Args, ArgSeq)), Store: op.Args[ArgStore]}
	if p := e.pool(op.Pool); p != nil {
		head.PoolName = p.Name
	}
	if st, ok := cat.Store(head.Store); ok {
		head.StorePath = st.Path
	}
	if !live {
		head.Note = "the catalog no longer holds this directory, so its file list could not be exported"
	}
	w, err := newLostWriter(e.LostDir, name)
	if err != nil {
		return "", fmt.Errorf("the list of lost files could not be written: %w", err)
	}
	if err := w.enc.Encode(head); err != nil {
		w.abort()
		return "", err
	}
	if live {
		// Files a pending delete was about to remove are lost too; they are listed and marked.
		hides := e.Hides()
		queue := []string{""}
		for len(queue) > 0 {
			if err := ctx.Err(); err != nil {
				w.abort()
				return "", err
			}
			folder := queue[0]
			queue = queue[1:]
			ml, err := e.listMember(ctx, s.DirID, folder, nil)
			if err != nil {
				w.abort()
				return "", fmt.Errorf("the member's file list could not be read: %w", err)
			}
			for _, ch := range ml.Children {
				p := joinPath(folder, ch.Name)
				if ch.Kind == KindFolder {
					queue = append(queue, p)
					continue
				}
				rec := lostFile{Type: "file", Path: p, PendingDelete: hides.Covers(s.DirID, p)}
				if ch.File != nil {
					rec.Size, rec.SHA256, rec.Generation = ch.File.Size, ch.File.SHA256, ch.File.Generation
					if ch.File.HasMtime {
						mt := ch.File.MtimeSec
						rec.Mtime = &mt
					}
				}
				if err := w.enc.Encode(rec); err != nil {
					w.abort()
					return "", fmt.Errorf("the list of lost files could not be written: %w", err)
				}
				w.sum.Files++
				w.sum.Bytes = satAdd(w.sum.Bytes, rec.Size)
			}
		}
	}
	if err := w.commit(); err != nil {
		w.abort()
		return "", fmt.Errorf("the list of lost files could not be written: %w", err)
	}
	if _, err := e.setOpArgs(op.ID, map[string]string{
		ArgLostFiles: strconv.FormatInt(w.sum.Files, 10), ArgLostBytes: strconv.FormatInt(w.sum.Bytes, 10)}); err != nil {
		return "", err
	}
	e.logf("INFO okdisk.pools: journal entry %s: wrote the list of %d lost files (%d bytes) of member %d to %s",
		op.ID, w.sum.Files, w.sum.Bytes, head.Member, path)
	return ResultApplied, nil
}

// HookForgotten: the core has dropped the member directory; the registry still lists the member.
const HookForgotten HookPoint = "forget_forgotten"

// applyDirForget forgets the member directory in the core and takes the member out of the
// registry.
func (e *Engine) applyDirForget(ctx context.Context, op *Op, s Step) (string, error) {
	if e.Disk == nil {
		return "", errors.New("forgetting a member is not available")
	}
	// Never forget before the list of what is lost is on disk.
	name := s.Args[ArgFile]
	if _, err := os.Stat(filepath.Join(e.LostDir, name)); e.LostDir == "" || err != nil {
		return "", fmt.Errorf("the list of lost files %s is not there; the member is not forgotten without it", name)
	}
	result := ResultApplied
	err := e.Disk.ForgetMember(ctx, s.DirID)
	switch {
	case err == nil:
	case errors.Is(err, ErrNotFound):
		cat, cerr := e.usableCatalog(ctx)
		if cerr != nil {
			return "", cerr
		}
		if where := cat.Where(s.DirID); where == WhereLive || where == WhereBin {
			return "", err
		}
		// Not a directory of the catalog any more: an earlier attempt forgot it.
		result = ResultAlreadyApplied
	case errors.Is(err, ErrForgetRefused):
		// The directory is not lost (its store, or a copy of it, can be reached). Nothing was
		// forgotten and nothing will be: the entry is closed and the list removed.
		e.removeLostFile(name)
		if _, uerr := e.setOpArgs(op.ID, map[string]string{ArgRefused: clipError(err.Error()), ArgFile: "", ArgLostFiles: "", ArgLostBytes: ""}); uerr != nil {
			return "", uerr
		}
		e.logf("WARNING okdisk.pools: journal entry %s: the core refused to forget member directory %s, nothing was forgotten: %v", op.ID, s.DirID, err)
		return ResultCancelled, nil
	default:
		return "", err
	}
	if err := e.stopAt(HookForgotten, op, 1); err != nil {
		return "", err
	}
	if err := e.dropMember(op.Pool, s.DirID, op.ID); err != nil {
		return "", err
	}
	e.logf("INFO okdisk.pools: member %s of shared directory %s was forgotten; its files are listed in %s", op.Args[ArgSeq], op.Pool, name)
	return result, nil
}

// applyStoreUnregister removes the lost store from the catalog when nothing else is on it.
func (e *Engine) applyStoreUnregister(ctx context.Context, op *Op, s Step) (string, error) {
	for _, prev := range op.Steps {
		if prev.Action == ActDirForget && prev.Result == ResultCancelled {
			return ResultCancelled, nil // nothing was forgotten
		}
	}
	keep := func(reason string) (string, error) {
		if _, err := e.setOpArgs(op.ID, map[string]string{ArgStoreKept: reason}); err != nil {
			return "", err
		}
		e.logf("INFO okdisk.pools: journal entry %s: store %s stays registered: %s", op.ID, s.Args[ArgStore], reason)
		return ResultSkipped, nil
	}
	storeID := s.Args[ArgStore]
	if storeID == "" {
		return keep("the catalog did not say which store the member was on")
	}
	if e.Disk == nil {
		return "", errors.New("unregistering a store is not available")
	}
	cat, err := e.usableCatalog(ctx)
	if err != nil {
		return "", err
	}
	st, registered := cat.Store(storeID)
	if !registered {
		return ResultAlreadyApplied, nil
	}
	live, binned := 0, 0
	for _, d := range cat.Dirs {
		switch {
		case d.Purged:
		case d.Bin:
			binned++
		default:
			for _, sid := range d.Stores {
				if sid == storeID {
					live++
				}
			}
		}
	}
	switch {
	case live > 0:
		return keep(fmt.Sprintf("%d other directories still live on it", live))
	case !st.Missing():
		return keep("the store can be reached again")
	case binned > 0:
		// The core's `unregister` of a store that is missing from disk permanently deletes the
		// directories in the bin that are assigned to it, and `status` does not say which those
		// are. That decision is not taken here.
		return keep(fmt.Sprintf("%d directories are in the bin, and removing a lost store permanently deletes those of them that are on it; "+
			"restore or purge them, then remove the store", binned))
	}
	err = e.Disk.UnregisterStore(ctx, storeID)
	switch {
	case err == nil:
		e.logf("INFO okdisk.pools: journal entry %s: store %s was unregistered", op.ID, storeID)
		return ResultApplied, nil
	case errors.Is(err, ErrNotFound):
		return ResultAlreadyApplied, nil
	case errors.Is(err, ErrStoreInUse):
		return keep(clipError(err.Error()))
	}
	return "", err
}

// ForgetResult is the outcome of ForgetMember.
type ForgetResult struct {
	// Pool is the registry entry afterwards; nil when the pool itself is gone (it was being
	// deleted permanently and this was its last member).
	Pool    *Pool
	Removed bool
	// Member is the member that was forgotten.
	Member Member
	// Op is the journal entry as stored.
	Op *Op
	// File is the name of the list of lost files in Engine.LostDir; LostFiles and LostBytes
	// what it lists.
	File                 string
	LostFiles, LostBytes int64
	// StoreID is the store the member was on ("" when the catalog no longer knew).
	// StoreUnregistered: it was removed from the catalog. Otherwise StoreKept says why it stays
	// registered, or StorePending is set: the removal could not run now and is retried.
	StoreID           string
	StoreUnregistered bool
	StoreKept         string
	StorePending      bool
}

// ForgetMember forgets the member seq of a pool whose store is lost for good (see the top of
// this file). The pool may be in any state: a pool that is being deleted permanently waits for
// a member on a lost disk until that member is forgotten.
//
// Refusals, with nothing changed (*DiskError):
//
//   - CodeNoMember (404): the pool has no such member;
//   - CodeOpInProgress (409): another forget of this pool has not finished (a drain does not
//     refuse a forget: see below);
//   - CodeStoreReachable (409): the member's store is online. The member is not lost: drain it,
//     or delete what is on it;
//   - CodeStoreNotMissing (409): the store is away for another reason than being missing from
//     disk (a damaged or swapped disk). The core forgets only what is `path_missing` or
//     `marker_missing`;
//   - CodeMemberInBin (409): the member directory is in the bin (its pool is deleted). Delete
//     the pool permanently: the core purges a binned directory on a missing store by itself;
//   - CodeForgetRefused (409): the core refused `dir-forget` for a reason only it can see (for
//     example another store holds a retired copy of the directory).
//
// Any other failure of the export or of the forget closes the entry as well and is returned as
// it is; the admin tries again. Once the member is forgotten the call succeeds, also when the
// store could not be unregistered now (ForgetResult.StorePending).
//
// A member that the catalog no longer knows at all (it vanished under the pool) is taken out of
// the registry the same way; its list says that no file list could be exported.
func (e *Engine) ForgetMember(ctx context.Context, poolID string, seq int) (*ForgetResult, error) {
	if e.Disk == nil || e.LostDir == "" {
		return nil, errors.New("forgetting a member is not available")
	}
	p := e.pool(poolID)
	if p == nil {
		return nil, poolNotFound()
	}
	m, ok := memberBySeq(p, seq)
	if !ok {
		return nil, noMember(seq)
	}
	// Another forget must finish first. A drain does not stand in the way: a disk that is lost
	// while the pool is being drained (the drained one, or the one a file was being moved to)
	// has to be forgotten before the drain can go on or be cancelled. Forgetting the drained
	// member ends the drain (dropMember); forgetting another one drops the move that was on its
	// way to it (settleTransfer).
	if busy := e.PendingDiskOp(poolID); busy != nil && busy.Kind != OpMemberDrain {
		return nil, opInProgress(busy)
	}
	ctx = context.WithoutCancel(ctx)
	cat, err := e.Ops.Catalog(ctx)
	if err != nil {
		return nil, fmt.Errorf("the catalog could not be read: %w", err)
	}
	if !cat.Usable {
		return nil, &PlaceError{Kind: ErrUnavailable, Detail: "the catalog is not usable now (not initialised or not authoritative)"}
	}
	storeID := ""
	switch cat.Where(m.DirID) {
	case WhereBin:
		return nil, &DiskError{Code: CodeMemberInBin, Kind: ErrPoolState,
			Detail: fmt.Sprintf("member %d is in the bin, and a member directory in the bin is not forgotten. If its shared directory is deleted, "+
				"delete it permanently: the core removes a binned directory on a missing store by itself", seq)}
	case WhereLive:
		d, _ := cat.Dir(m.DirID)
		if len(d.Stores) == 0 {
			return nil, &PlaceError{Kind: ErrMemberFailed, Seq: seq, DirID: m.DirID, Detail: "the catalog does not say which store the member is on"}
		}
		for _, sid := range d.Stores {
			st, known := cat.Store(sid)
			switch {
			case !known:
				return nil, &PlaceError{Kind: ErrMemberFailed, Seq: seq, DirID: m.DirID, Detail: "the member's store " + sid + " is not registered"}
			case st.Online:
				return nil, &DiskError{Code: CodeStoreReachable, Kind: ErrPoolState, Fields: map[string]any{"store": sid, "store_path": st.Path},
					Detail: fmt.Sprintf("member %d is not lost: its store %s is online. Drain the disk to take it out of the shared directory", seq, sid)}
			case !st.Missing():
				return nil, &DiskError{Code: CodeStoreNotMissing, Kind: ErrPoolState, Fields: map[string]any{"store": sid, "store_path": st.Path, "reason": st.Reason},
					Detail: fmt.Sprintf("the store %s of member %d is unavailable (%s) but not missing from disk; only a disk that is gone can be forgotten", sid, seq, st.Reason)}
			}
		}
		storeID = d.Stores[0]
	}

	op, err := e.newOp(OpMemberForget, p, nil, true)
	if err != nil {
		return nil, err
	}
	file := LostFileName(p.ID, m.Seq, op.ID)
	op.Args = map[string]string{ArgSeq: strconv.Itoa(m.Seq), ArgFile: file}
	if storeID != "" {
		op.Args[ArgStore] = storeID
	}
	op.Steps = []Step{
		{DirID: m.DirID, Action: ActLostExport, Args: map[string]string{ArgFile: file}, State: StepPending},
		{DirID: m.DirID, Action: ActDirForget, Args: map[string]string{ArgFile: file}, State: StepPending},
		{DirID: m.DirID, Action: ActStoreUnregister, Args: map[string]string{ArgStore: storeID}, State: StepPending},
	}
	if storeID == "" {
		delete(op.Steps[2].Args, ArgStore)
	}
	if err := e.Journal.Add(op); err != nil {
		return nil, fmt.Errorf("the operation was not started: %w", err)
	}
	e.logf("INFO okdisk.pools: forgetting member %d (%s) of shared directory %q (%s), journal entry %s", m.Seq, m.DirID, p.Name, p.ID, op.ID)

	// Run the steps, keeping the typed error of one that fails.
	var stepErr error
	run := e.stepRunner(func(err error) { stepErr = err })
	stored, err := run.runSteps(ctx, op, memberStates{}, true)
	if err != nil {
		// The run was cut short (the journal could not be written, or a crash-test hook): the
		// entry is in the journal and the reconciler carries it on.
		return nil, err
	}
	res := &ForgetResult{Member: m, Op: stored, StoreID: storeID}
	forgot := stored.Steps[1]
	if forgot.State != StepDone || forgot.Result == ResultCancelled {
		// Nothing was forgotten. Close what is left of the entry and take the list away.
		if stored, err = e.Journal.Cancel(op.ID, e.now().Unix(), "", nil); err != nil {
			return nil, err
		}
		e.removeLostFile(file)
		if refused := stored.Args[ArgRefused]; refused != "" {
			return nil, &DiskError{Code: CodeForgetRefused, Kind: ErrPoolState, Detail: "the core refused to forget the member: " + refused}
		}
		if stepErr != nil {
			return nil, stepErr
		}
		return nil, errors.New("the member could not be forgotten")
	}
	res.File = file
	res.LostFiles, res.LostBytes = argInt(stored.Args, ArgLostFiles), argInt(stored.Args, ArgLostBytes)
	switch unreg := stored.Steps[2]; {
	case unreg.State != StepDone:
		res.StorePending = true
	case unreg.Result == ResultApplied || unreg.Result == ResultAlreadyApplied:
		res.StoreUnregistered = storeID != ""
	}
	res.StoreKept = stored.Args[ArgStoreKept]
	res.Pool = e.pool(poolID)
	if res.Pool != nil && res.Pool.State != StateLive {
		// A pool that is deleted, or being deleted permanently, may have waited for exactly this
		// member (plan, Phase 4 "For Phase 5").
		c, cerr := e.convergeLocked(ctx, poolID, nil, true)
		if cerr != nil {
			e.logf("WARNING okdisk.pools: shared directory %s could not be brought in line after the forget: %v", poolID, cerr)
		}
		res.Pool, res.Removed = c.Pool, c.Removed
		if res.Pool == nil && !res.Removed {
			res.Pool = e.pool(poolID)
		}
	}
	if latest := e.Journal.Get(op.ID); latest != nil {
		res.Op = latest
	}
	return res, nil
}
