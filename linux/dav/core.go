package dav

/*
#cgo CFLAGS: -std=c11 -O2 -Wall -Wextra -Wno-unused-parameter
#include <stdlib.h>
#include "core_bridge.h"
*/
import "C"

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

// Core wraps direct in-process calls to libokdisk.a.
// In-process readers run concurrently under RLock; writers take Lock so readers
// wake immediately instead of sleeping in flock() polls. Cross-process locking
// with okdiskctl is still enforced by libokdisk.a's own flock on okdisk.lock.
type Core struct {
	stateDir string
	mu       sync.RWMutex
}

type HTTPError struct {
	Status int
	Msg    string
}

func (e *HTTPError) Error() string {
	if e.Msg != "" {
		return fmt.Sprintf("HTTP %d: %s", e.Status, e.Msg)
	}
	return fmt.Sprintf("HTTP %d", e.Status)
}

func httpErr(status int, msg string) error {
	return &HTTPError{Status: status, Msg: msg}
}

func httpStatusOf(err error) int {
	if err == nil {
		return 200
	}
	var he *HTTPError
	if errors.As(err, &he) {
		return he.Status
	}
	return 500
}

type Item struct {
	Name       string
	Path       string // canonical DAV path, e.g. "/" or "/docs" or "/docs/a/b.txt"
	DirID      string // empty for "/"
	RelPath    string // path relative to top-level dir, empty for "/" and "/dir"
	Collection bool
	Size       uint64
	SHA256     string
	MtimeSec   int64 // -1 if absent
	HasMtime   bool
	Generation int64
}

type Listing struct {
	Self     Item
	Children []Item
}

func ValidateInheritedFDs(listenFD, controlFD int) error {
	return validateInheritedFDs(listenFD, controlFD)
}

func validateInheritedFDs(listenFD, controlFD int) error {
	var buf [256]C.char
	if C.okd_dav_validate_fds(C.int(listenFD), C.int(controlFD), &buf[0], C.size_t(len(buf))) != 0 {
		return errors.New(C.GoString(&buf[0]))
	}
	return nil
}

type coreStatusDoc struct {
	Dirs []struct {
		ID         string `json:"id"`
		Name       string `json:"name"`
		Generation int64  `json:"generation"`
	} `json:"dirs"`
}

func (c *Core) rawStatus() (*coreStatusDoc, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	cState := C.CString(c.stateDir)
	defer C.free(unsafe.Pointer(cState))
	var out *C.char
	rc := int(C.okd_dav_status(cState, &out))
	if out != nil {
		defer C.free(unsafe.Pointer(out))
	}
	if rc != 0 {
		return nil, httpErr(rc, "status failed")
	}
	var doc coreStatusDoc
	if err := json.Unmarshal([]byte(C.GoString(out)), &doc); err != nil {
		return nil, httpErr(500, "invalid status json")
	}
	return &doc, nil
}

// Quota returns best-effort available and used bytes across online stores.
func (c *Core) Quota() (avail, used uint64, ok bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	cState := C.CString(c.stateDir)
	defer C.free(unsafe.Pointer(cState))
	var a, u C.uint64_t
	if C.okd_dav_quota(cState, &a, &u) != 0 {
		return 0, 0, false
	}
	return uint64(a), uint64(u), true
}

func splitDAVPath(davPath string) (top string, rel string) {
	if davPath == "/" || davPath == "" {
		return "", ""
	}
	trimmed := strings.TrimPrefix(davPath, "/")
	if idx := strings.IndexByte(trimmed, '/'); idx >= 0 {
		return trimmed[:idx], trimmed[idx+1:]
	}
	return trimmed, ""
}

func joinDAVPath(base, name string) string {
	if base == "/" {
		return "/" + name
	}
	return base + "/" + name
}

type bridgeItemJSON struct {
	Name       string `json:"name"`
	DirID      string `json:"dir_id"`
	Rel        string `json:"rel"`
	Collection bool   `json:"collection"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256"`
	HasMtime   bool   `json:"has_mtime"`
	MtimeSec   int64  `json:"mtime_sec"`
	Generation int64  `json:"generation"`
}

type bridgeLookupJSON struct {
	Self     bridgeItemJSON   `json:"self"`
	Children []bridgeItemJSON `json:"children"`
}

// Lookup resolves a canonical DAV path and optionally its children in ONE SQLite open.
func (c *Core) Lookup(davPath string, includeChildren bool) (*Listing, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	cState := C.CString(c.stateDir)
	cPath := C.CString(davPath)
	defer C.free(unsafe.Pointer(cState))
	defer C.free(unsafe.Pointer(cPath))

	inc := C.int(0)
	if includeChildren {
		inc = 1
	}
	var out *C.char
	rc := int(C.okd_dav_lookup(cState, cPath, inc, &out))
	if out != nil {
		defer C.free(unsafe.Pointer(out))
	}
	if rc != 0 {
		return nil, httpErr(rc, "lookup failed")
	}

	var doc bridgeLookupJSON
	if err := json.Unmarshal([]byte(C.GoString(out)), &doc); err != nil {
		return nil, httpErr(500, "invalid lookup json")
	}

	toItem := func(b bridgeItemJSON, fullPath string) (Item, error) {
		if !b.Collection && (b.Size < 0 || !isHexLen(b.SHA256, 64)) {
			return Item{}, httpErr(500, "invalid file metadata")
		}
		return Item{
			Name:       b.Name,
			Path:       fullPath,
			DirID:      b.DirID,
			RelPath:    b.Rel,
			Collection: b.Collection,
			Size:       uint64(b.Size),
			SHA256:     b.SHA256,
			HasMtime:   b.HasMtime,
			MtimeSec:   b.MtimeSec,
			Generation: b.Generation,
		}, nil
	}

	self, err := toItem(doc.Self, davPath)
	if err != nil {
		return nil, err
	}
	lst := &Listing{Self: self}
	if includeChildren && len(doc.Children) > 0 {
		lst.Children = make([]Item, 0, len(doc.Children))
		for _, ch := range doc.Children {
			if !isValidDAVSegment(ch.Name) {
				return nil, httpErr(500, "invalid entry name")
			}
			it, err := toItem(ch, joinDAVPath(davPath, ch.Name))
			if err != nil {
				return nil, err
			}
			lst.Children = append(lst.Children, it)
		}
	}
	return lst, nil
}

// OpenedFile holds metadata + optional open replica fds fetched in a SINGLE SQLite open.
type OpenedFile struct {
	Item      Item
	CatalogID string
	fds       []int
}

func (o *OpenedFile) CloseFDs() {
	for _, fd := range o.fds {
		if fd >= 0 {
			_ = syscall.Close(fd)
		}
	}
	o.fds = nil
}

func (c *Core) OpenFile(davPath string, openFDs bool) (*OpenedFile, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	cState := C.CString(c.stateDir)
	cPath := C.CString(davPath)
	defer C.free(unsafe.Pointer(cState))
	defer C.free(unsafe.Pointer(cPath))

	of := C.int(0)
	if openFDs {
		of = 1
	}
	var res C.okd_dav_open_result
	rc := int(C.okd_dav_open_file(cState, cPath, of, &res))
	if rc != 0 {
		return nil, httpErr(rc, "open file failed")
	}

	_, rel := splitDAVPath(davPath)
	name := "OKDisk"
	if davPath != "/" {
		if idx := strings.LastIndexByte(davPath, '/'); idx >= 0 {
			name = davPath[idx+1:]
		}
	}
	opened := &OpenedFile{
		CatalogID: C.GoString(&res.catalog_id[0]),
		Item: Item{
			Name:       name,
			Path:       davPath,
			DirID:      C.GoString(&res.dir_id[0]),
			RelPath:    rel,
			Collection: res.is_collection != 0,
			Size:       uint64(res.size),
			SHA256:     C.GoString(&res.sha256[0]),
			HasMtime:   res.has_mtime != 0,
			MtimeSec:   int64(res.mtime_sec),
		},
	}
	if n := int(res.nfds); n > 0 {
		opened.fds = make([]int, n)
		for i := 0; i < n; i++ {
			opened.fds[i] = int(res.fds[i])
		}
	}
	return opened, nil
}

// FallbackStreamReader wraps the C fallback verifier for unindexed objects.
type FallbackStreamReader struct {
	handle *C.okd_dav_stream
	closed bool
}

func (s *FallbackStreamReader) Read(p []byte) (int, error) {
	if s.closed || s.handle == nil {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	n := C.okd_dav_stream_read(s.handle, unsafe.Pointer(&p[0]), C.size_t(len(p)))
	if n > 0 {
		return int(n), nil
	}
	if n == 0 {
		return 0, io.EOF
	}
	return 0, errors.New("verified stream read failed")
}

func (s *FallbackStreamReader) Close() error {
	if !s.closed && s.handle != nil {
		C.okd_dav_stream_close(s.handle)
		s.handle = nil
		s.closed = true
	}
	return nil
}

// OpenVerifiedStream returns a verified io.ReadCloser for [start, start+length).
// Uses Go's hardware-accelerated Merkle block streamer when blocks-v1 exists,
// otherwise falls back to single-pass whole-file verification + lazy index publish.
func (c *Core) OpenVerifiedStream(opened *OpenedFile, start, length uint64) (io.ReadCloser, error) {
	if length == 0 {
		opened.CloseFDs()
		return emptyStream{}, nil
	}
	if len(opened.fds) == 0 {
		return nil, httpErr(503, "no readable replica available")
	}

	// Fast path: hardware-accelerated Go Merkle streaming directly from replica fds.
	if ms, ok := openMerkleStream(c.stateDir, opened.CatalogID, opened.Item.SHA256,
		opened.Item.Size, start, length, opened.fds); ok {
		opened.fds = nil // ownership transferred to ms
		return ms, nil
	}

	// Fallback: unindexed or corrupt sidecar -> verify whole object once and lazily publish index.
	opened.CloseFDs()
	return c.openFallbackStream(&opened.Item, start, length)
}

func (c *Core) OpenStream(it *Item, start, length uint64) (io.ReadCloser, error) {
	if it == nil || it.Collection || !isHexLen(it.DirID, 32) || !isHexLen(it.SHA256, 64) || it.RelPath == "" {
		return nil, httpErr(409, "not a readable file")
	}
	opened, err := c.OpenFile(it.Path, true)
	if err != nil {
		return nil, err
	}
	if opened.Item.Collection || opened.Item.SHA256 != it.SHA256 || opened.Item.Size != it.Size {
		opened.CloseFDs()
		return nil, httpErr(409, "file changed")
	}
	return c.OpenVerifiedStream(opened, start, length)
}

func (c *Core) openFallbackStream(it *Item, start, length uint64) (*FallbackStreamReader, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	cState := C.CString(c.stateDir)
	cDir := C.CString(it.DirID)
	cRel := C.CString(it.RelPath)
	cSHA := C.CString(it.SHA256)
	defer C.free(unsafe.Pointer(cState))
	defer C.free(unsafe.Pointer(cDir))
	defer C.free(unsafe.Pointer(cRel))
	defer C.free(unsafe.Pointer(cSHA))

	var handle *C.okd_dav_stream
	rc := int(C.okd_dav_stream_open(
		cState, cDir, cRel, cSHA,
		C.uint64_t(it.Size), C.uint64_t(start), C.uint64_t(length),
		&handle,
	))
	if rc != 0 {
		return nil, httpErr(rc, "stream open failed")
	}
	return &FallbackStreamReader{handle: handle}, nil
}

// ---------------- write operations ----------------

type PutResult struct {
	Path       string `json:"path"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
	Generation int64  `json:"generation"`
}

func (c *Core) Put(dirID, relPath, inputPath string, createOnly bool, mtimeNS *int64) (*PutResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	attrs := ""
	if createOnly && mtimeNS != nil {
		attrs = fmt.Sprintf("-1:-1:%d", *mtimeNS)
	}
	cState := C.CString(c.stateDir)
	cDir := C.CString(dirID)
	cRel := C.CString(relPath)
	cIn := C.CString(inputPath)
	cAttrs := C.CString(attrs)
	defer C.free(unsafe.Pointer(cState))
	defer C.free(unsafe.Pointer(cDir))
	defer C.free(unsafe.Pointer(cRel))
	defer C.free(unsafe.Pointer(cIn))
	defer C.free(unsafe.Pointer(cAttrs))

	var out *C.char
	co := C.int(0)
	if createOnly {
		co = 1
	}
	rc := int(C.okd_dav_put(cState, cDir, cRel, cIn, co, cAttrs, &out))
	if out != nil {
		defer C.free(unsafe.Pointer(out))
	}
	if rc != 0 {
		return nil, httpErr(rc, "put failed")
	}
	var res PutResult
	if err := json.Unmarshal([]byte(C.GoString(out)), &res); err != nil {
		return nil, httpErr(500, "invalid put response")
	}
	if !createOnly && mtimeNS != nil {
		if err := c.setAttrsLocked(dirID, relPath, false, *mtimeNS, res.Generation); err != nil {
			return nil, err
		}
	}
	return &res, nil
}

func (c *Core) FolderCreate(dirID, relPath string, mtimeNS *int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	attrs := ""
	if mtimeNS != nil {
		attrs = fmt.Sprintf("-1:-1:%d", *mtimeNS)
	}
	cState := C.CString(c.stateDir)
	cDir := C.CString(dirID)
	cRel := C.CString(relPath)
	cAttrs := C.CString(attrs)
	defer C.free(unsafe.Pointer(cState))
	defer C.free(unsafe.Pointer(cDir))
	defer C.free(unsafe.Pointer(cRel))
	defer C.free(unsafe.Pointer(cAttrs))

	var out *C.char
	rc := int(C.okd_dav_folder_create(cState, cDir, cRel, cAttrs, &out))
	if out != nil {
		defer C.free(unsafe.Pointer(out))
	}
	if rc != 0 {
		return httpErr(rc, "folder-create failed")
	}
	return nil
}

func (c *Core) Delete(dirID, relPath string, isFolder bool) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	cState := C.CString(c.stateDir)
	cDir := C.CString(dirID)
	cRel := C.CString(relPath)
	defer C.free(unsafe.Pointer(cState))
	defer C.free(unsafe.Pointer(cDir))
	defer C.free(unsafe.Pointer(cRel))

	f := C.int(0)
	if isFolder {
		f = 1
	}
	var out *C.char
	rc := int(C.okd_dav_delete(cState, cDir, cRel, f, &out))
	if out != nil {
		defer C.free(unsafe.Pointer(out))
	}
	if rc != 0 {
		return "", httpErr(rc, "delete failed")
	}
	var res struct {
		TrashID string `json:"trash_id"`
	}
	if err := json.Unmarshal([]byte(C.GoString(out)), &res); err != nil {
		return "", httpErr(500, "invalid delete response")
	}
	return res.TrashID, nil
}

func (c *Core) Move(dirID, srcRel, dstRel string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	cState := C.CString(c.stateDir)
	cDir := C.CString(dirID)
	cSrc := C.CString(srcRel)
	cDst := C.CString(dstRel)
	defer C.free(unsafe.Pointer(cState))
	defer C.free(unsafe.Pointer(cDir))
	defer C.free(unsafe.Pointer(cSrc))
	defer C.free(unsafe.Pointer(cDst))

	var out *C.char
	rc := int(C.okd_dav_move(cState, cDir, cSrc, cDst, &out))
	if out != nil {
		defer C.free(unsafe.Pointer(out))
	}
	if rc != 0 {
		return httpErr(rc, "move failed")
	}
	return nil
}

func (c *Core) SetMtime(dirID, relPath string, isFolder bool, mtimeNS int64, guardGen int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.setAttrsLocked(dirID, relPath, isFolder, mtimeNS, guardGen)
}

func (c *Core) setAttrsLocked(dirID, relPath string, isFolder bool, mtimeNS int64, guardGen int64) error {
	attrs := fmt.Sprintf("-1:-1:%d", mtimeNS)
	guard := ""
	if guardGen > 0 {
		guard = strconv.FormatInt(guardGen, 10)
	}
	cState := C.CString(c.stateDir)
	cDir := C.CString(dirID)
	cRel := C.CString(relPath)
	cAttrs := C.CString(attrs)
	cGuard := C.CString(guard)
	defer C.free(unsafe.Pointer(cState))
	defer C.free(unsafe.Pointer(cDir))
	defer C.free(unsafe.Pointer(cRel))
	defer C.free(unsafe.Pointer(cAttrs))
	defer C.free(unsafe.Pointer(cGuard))

	f := C.int(0)
	if isFolder {
		f = 1
	}
	var out *C.char
	rc := int(C.okd_dav_setattrs(cState, cDir, cRel, f, cAttrs, cGuard, &out))
	if out != nil {
		defer C.free(unsafe.Pointer(out))
	}
	if rc != 0 {
		return httpErr(rc, "setattrs failed")
	}
	return nil
}

func (c *Core) TrashRestore(trashID, targetRel string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	cState := C.CString(c.stateDir)
	cID := C.CString(trashID)
	cTarget := C.CString(targetRel)
	defer C.free(unsafe.Pointer(cState))
	defer C.free(unsafe.Pointer(cID))
	defer C.free(unsafe.Pointer(cTarget))

	var out *C.char
	rc := int(C.okd_dav_trash_restore(cState, cID, cTarget, &out))
	if out != nil {
		defer C.free(unsafe.Pointer(out))
	}
	if rc != 0 {
		return httpErr(rc, "trash-restore failed")
	}
	return nil
}
