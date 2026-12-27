package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"okdisk/pool"
)

// Transfers between top-level directories on the user API and its admin mirror ("server-side
// promote", linux/SHARED-MODE-PLAN.md, Phase 6):
//
//	POST /v1/dirs/<dir>/transfer  {"path", "to_dir", "new_path"?, "copy"?, "overwrite"?}
//
// moves (or, with "copy": true, copies) the file or folder at "path" of <dir> to "new_path" of
// the directory "to_dir", without the bytes passing through the client. Either directory may be
// a shared directory or a plain one. The workflow it is made for: move picks from a shared
// directory to a replicated directory.
//
// The rules are those of pool.Transfer (linux/pool/promote.go): every file is copied, read back
// and only then deleted at the source; a destination that already holds the same bytes counts as
// transferred, so a request that was cut short can simply be sent again; a folder merges into a
// folder that is there; nothing at the destination is removed.
//
// The files API has no access rules of its own (the listener's guards apply), so reading the
// source and writing the destination need nothing more here. Member directories and shared
// directories that are not live answer 404 like on every other files route.
//
// This file also holds the X-OkDisk-Group upload header of the files API (pool.ParseGroup).

// transferListLimit bounds the paths listed in the answer of a transfer that did not complete.
const transferListLimit = 200

// transferTestHook is the crash-test hook of transfers (pool.Transfer.Hook). Tests set it; in a
// daemon only EnvPoolTestPause does.
var transferTestHook atomic.Pointer[func(pool.TransferPoint, string) error]

var transferPauseOnce = sync.OnceValue(func() func(pool.TransferPoint, string) error {
	return transferPauseHook(os.Getenv(EnvPoolTestPause))
})

// transferPauseHook builds the hook of EnvPoolTestPause for the points of a transfer
// (promote_after_copy, promote_after_verify, promote_after_delete): at the N-th time the point
// is passed it creates the marker file and then never continues, so that a test can kill the
// daemon exactly there. nil for any other point and when the variable is unset.
func transferPauseHook(spec string) func(pool.TransferPoint, string) error {
	parts := strings.SplitN(spec, ":", 3)
	if len(parts) != 3 || parts[2] == "" || !strings.HasPrefix(parts[0], "promote_") {
		return nil
	}
	n, err := strconv.Atoi(parts[1])
	if err != nil || n < 1 {
		return nil
	}
	point, marker := pool.TransferPoint(parts[0]), parts[2]
	var seen atomic.Int64
	return func(p pool.TransferPoint, path string) error {
		if p != point || seen.Add(1) != int64(n) {
			return nil
		}
		_ = os.WriteFile(marker, []byte(fmt.Sprintf("%s %s\n", p, path)), 0o600)
		select {} // wait to be killed
	}
}

// transferHook returns the hook transfers run with on every surface of the daemon; nil in
// production.
func transferHook() func(pool.TransferPoint, string) error {
	if h := transferTestHook.Load(); h != nil {
		return *h
	}
	return transferPauseOnce()
}

// uploadGroup reads the optional X-OkDisk-Group header of an upload into a shared directory:
// the folder group placement uses instead of the file's own folder. "" means no override.
func uploadGroup(r *http.Request) (string, *HTTPError) {
	val, has, herr := oneHeader(r.Header, pool.GroupHeader)
	if herr != nil || !has {
		return "", herr
	}
	group, err := pool.ParseGroup(val)
	if err != nil {
		return "", NewHTTPError(400, "invalid_argument", pool.GroupHeader+" must be a relative folder path", nil)
	}
	return group, nil
}

// apiTransferIO is pool.TransferIO for the files API: probes, listings and verified reads
// through the in-process bridge, every commit through okdiskctl, like the daemon's MemberOps
// (whose Probe, ListFacts, DeleteFile, CreateFolder and RemoveEmptyFolder it uses as they are).
type apiTransferIO struct {
	pool.MemberOps
	fc *filesContext
}

// run executes one core command on a directory path. extra arguments (an attributes tuple, a
// generation) are the daemon's own and are passed as they are.
func (t *apiTransferIO) run(ctx context.Context, command, dirID, path string, extra ...string) (map[string]any, error) {
	for _, a := range []string{dirID, path} {
		if _, err := CheckArg(a, "argument"); err != nil {
			return nil, err
		}
	}
	res, err := t.fc.svc.Cli.RunWithOptions(RunOptions{Ctx: ctx}, command, append([]string{dirID, path}, extra...)...)
	if err != nil {
		return nil, opsError(err)
	}
	return res, nil
}

func (t *apiTransferIO) CopyFile(ctx context.Context, src, dst pool.FileRef, want pool.FileMeta, createOnly bool) (pool.FileMeta, error) {
	fc := t.fc
	limit := fc.svc.EffectiveUploadLimit(fc.transferLimit)
	if want.Size < 0 || want.Size > limit {
		return pool.FileMeta{}, &pool.PlaceError{Kind: pool.ErrTooLarge, Path: src.Path,
			Detail: fmt.Sprintf("the file is larger than the transfer limit of %d bytes", limit)}
	}
	if herr := fc.svc.Budget.Acquire(want.Size); herr != nil {
		return pool.FileMeta{}, herr
	}
	defer fc.svc.Budget.Release(want.Size)

	tag, err := pool.NewID()
	if err != nil {
		return pool.FileMeta{}, NewHTTPError(500, "io_error", "could not stage the copy", nil)
	}
	tmpPath := filepath.Join(fc.svc.UploadDir, "xfer-"+tag)
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return pool.FileMeta{}, NewHTTPError(500, "io_error", "could not stage the copy", nil)
	}
	defer func() { _ = os.Remove(tmpPath) }()
	it, err := fc.svc.Pools.bridge().ReadVerified(src.DirID, src.Path, f)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	switch {
	case err != nil:
		return pool.FileMeta{}, err
	case closeErr != nil:
		return pool.FileMeta{}, NewHTTPError(500, "io_error", "could not stage the copy", nil)
	case it.SHA256 != want.SHA256 || it.Size != uint64(want.Size):
		return pool.FileMeta{}, &pool.PlaceError{Kind: pool.ErrConflict, Path: src.Path, Detail: "the source changed while it was read"}
	}

	// The modification time travels with the file: in the same commit for a new file, in a
	// second one, guarded by the generation of the first, when a file is replaced.
	attrs := ""
	if ns := it.MtimeNS(); ns != nil {
		attrs = "-1:-1:" + strconv.FormatInt(*ns, 10)
	}
	var res map[string]any
	switch {
	case createOnly && attrs != "":
		res, err = t.run(ctx, "create-with-attrs", dst.DirID, dst.Path, tmpPath, attrs)
	case createOnly:
		res, err = t.run(ctx, "put-if-absent", dst.DirID, dst.Path, tmpPath)
	default:
		res, err = t.run(ctx, "put", dst.DirID, dst.Path, tmpPath)
	}
	if err != nil {
		return pool.FileMeta{}, err
	}
	got := pool.FileMeta{}
	got.SHA256, _ = res["sha256"].(string)
	got.SHA256 = strings.ToLower(got.SHA256)
	got.Size, _ = jsonInt(res["size"])
	got.Generation, _ = jsonInt(res["generation"])
	if !createOnly && attrs != "" && got.Generation > 0 {
		if _, err := t.run(ctx, "setattrs", dst.DirID, dst.Path, "file", attrs, strconv.FormatInt(got.Generation, 10)); err != nil {
			log.Printf("WARNING okdisk.pools: transfer: the modification time of a replaced file was not carried over: %v", err)
		}
	}
	return got, nil
}

func (t *apiTransferIO) VerifyFile(ctx context.Context, ref pool.FileRef) (pool.FileMeta, error) {
	it, err := t.fc.svc.Pools.bridge().ReadVerified(ref.DirID, ref.Path, io.Discard)
	if err != nil {
		return pool.FileMeta{}, err
	}
	return pool.FileMeta{Size: int64(it.Size), SHA256: it.SHA256}, nil
}

// CheckWritable is the core's read-only write-readiness check of a plain directory.
func (t *apiTransferIO) CheckWritable(ctx context.Context, dirID string) error {
	if err := t.fc.svc.Preflight(dirID); err != nil {
		return opsError(err)
	}
	return nil
}

// transferRequest is a validated body of the transfer route.
type transferRequest struct {
	path, toDir, newPath string
	copy, overwrite      bool
}

func readTransferRequest(r *http.Request) (*transferRequest, *HTTPError) {
	body, herr := ReadJSONBody(r, false)
	if herr != nil {
		return nil, herr
	}
	for k := range body {
		switch k {
		case "path", "to_dir", "new_path", "copy", "overwrite":
		default:
			return nil, NewHTTPError(400, "invalid_argument", "unknown transfer field: "+k, nil)
		}
	}
	q := &transferRequest{}
	if q.path, herr = cleanPath(body["path"], "path", false); herr != nil {
		return nil, herr
	}
	toDir, _ := body["to_dir"].(string)
	if !dirIDRe.MatchString(toDir) {
		return nil, NewHTTPError(400, "invalid_argument", "to_dir must be a directory id", nil)
	}
	q.toDir = toDir
	q.newPath = q.path
	if raw, has := body["new_path"]; has {
		if q.newPath, herr = cleanPath(raw, "new_path", false); herr != nil {
			return nil, herr
		}
	}
	for key, dst := range map[string]*bool{"copy": &q.copy, "overwrite": &q.overwrite} {
		if raw, has := body[key]; has {
			b, ok := raw.(bool)
			if !ok {
				return nil, NewHTTPError(400, "invalid_argument", key+" must be true or false", nil)
			}
			*dst = b
		}
	}
	return q, nil
}

// transferEnd resolves a directory id of a transfer before any lock is taken: a live shared
// directory, or a plain directory (whose existence the transfer itself checks). Member
// directories and shared directories that are not served are 404, as on every files route.
func (fc *filesContext) transferEnd(dirID string) (*pool.Pool, *HTTPError) {
	class, p, herr := fc.svc.Pools.classify(dirID)
	switch {
	case herr != nil:
		return nil, herr
	case class == dirPlain:
		return nil, nil
	case class == dirPool:
		return p, nil
	}
	return nil, NewHTTPError(404, "not_found", "directory not found", nil)
}

// handleTransfer is POST …/transfer.
func (fc *filesContext) handleTransfer(w http.ResponseWriter, r *http.Request, srcID string) {
	q, herr := readTransferRequest(r)
	if herr == nil && q.toDir == srcID {
		herr = NewHTTPError(400, "invalid_argument", "to_dir is the directory of the request; use move inside one directory", nil)
	}
	var srcPool, dstPool *pool.Pool
	if herr == nil {
		srcPool, herr = fc.transferEnd(srcID)
	}
	if herr == nil {
		dstPool, herr = fc.transferEnd(q.toDir)
	}
	if herr != nil {
		WriteHTTPError(w, herr, fc.baseHeaders)
		return
	}
	pm := fc.svc.Pools
	for _, p := range []*pool.Pool{srcPool, dstPool} {
		if p != nil {
			// Pending journal steps whose store came back are replayed before the pool is used.
			pm.Engine().BeforeRequest(r.Context(), p.ID)
		}
	}

	// The transfer runs under the mutexes of both directories, taken in a fixed order: for a
	// shared directory the mutex of all its writes, for a plain one a mutex that orders
	// transfers among themselves. The answer is written after they are released.
	res, err := func() (*pool.TransferResult, error) {
		unlock := pool.LockPools(pm.store, srcID, q.toDir)
		defer unlock()
		side := func(p *pool.Pool, dirID string) (pool.TransferSide, error) {
			if p == nil {
				return pool.TransferSide{DirID: dirID}, nil
			}
			// The pool as it is now, under its mutex.
			cur, herr := pm.livePool(p.ID)
			if herr != nil {
				return pool.TransferSide{}, herr
			}
			return pool.TransferSide{Pool: cur}, nil
		}
		src, err := side(srcPool, srcID)
		if err != nil {
			return nil, err
		}
		dst, err := side(dstPool, q.toDir)
		if err != nil {
			return nil, err
		}
		tr := &pool.Transfer{Engine: pm.Engine(), IO: &apiTransferIO{MemberOps: pm.ops, fc: fc}, Hook: transferHook()}
		return tr.Run(r.Context(), pool.TransferRequest{
			Src: src, Dst: dst, From: q.path, To: q.newPath, Move: !q.copy, Overwrite: q.overwrite,
		})
	}()
	if err != nil {
		he := transferHTTPError(err)
		if res != nil {
			he.Extra["transfer"] = transferView(srcID, q, res)
		}
		WriteHTTPError(w, he, fc.baseHeaders)
		return
	}
	WriteJSON(w, 200, transferView(srcID, q, res), nil, fc.baseHeaders)
}

// transferHTTPError maps the error of a transfer to the API error contract.
func transferHTTPError(err error) *HTTPError {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return NewHTTPError(503, "cancelled", "the request ended before the transfer was complete; send it again to finish it",
			map[string]string{"Retry-After": "5"})
	}
	he := poolHTTPError(err)
	// A private copy: the caller adds the transfer report to Extra.
	out := NewHTTPError(he.Status, he.Code, he.Message, he.Headers)
	for k, v := range he.Extra {
		out.Extra[k] = v
	}
	return out
}

// transferView is the answer of a transfer: what was asked and what was done. After an error it
// is the "transfer" member of the error body and says what is still at the source.
func transferView(srcID string, q *transferRequest, res *pool.TransferResult) map[string]any {
	op := "move"
	if q.copy {
		op = "copy"
	}
	out := map[string]any{
		"id": srcID, "to_dir": q.toDir, "path": q.path, "new_path": q.newPath, "operation": op,
		"kind":            string(res.Kind),
		"complete":        res.Complete(),
		"files":           res.Files,
		"copied":          res.Copied,
		"bytes_copied":    res.Bytes,
		"already_present": res.AlreadyThere,
		"source_deleted":  res.Deleted,
		"folders_created": res.FoldersCreated,
		"dest_existed":    res.DestExisted,
	}
	if res.Kind == pool.KindFolder && !q.copy {
		out["source_removed"] = res.SourceRemoved
		if res.SourceLeft != nil {
			// Everything is at the destination; only the emptied folder is still at the source.
			out["source_left"] = transferHTTPError(res.SourceLeft).Message
		}
	}
	if len(res.Failed) > 0 {
		failed := make([]map[string]any, 0, min(len(res.Failed), transferListLimit))
		for _, f := range res.Failed {
			if len(failed) == transferListLimit {
				break
			}
			he := transferHTTPError(f.Err)
			failed = append(failed, map[string]any{"path": f.Path, "new_path": f.To, "error": he.Code, "message": he.Message})
		}
		out["failed"] = failed
		out["failed_count"] = len(res.Failed)
	}
	if len(res.Remaining) > 0 {
		out["remaining"] = res.Remaining[:min(len(res.Remaining), transferListLimit)]
		out["remaining_count"] = len(res.Remaining)
	}
	return out
}
