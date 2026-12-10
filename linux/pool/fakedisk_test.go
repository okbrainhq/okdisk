package pool

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// The part of the fake core that "forget lost disk" and "drain disk" need: stores that can be
// lost and unregistered, `dir-forget`, and the copy of a file from one member to another.

// shaFor is the SHA-256 a test file gets from its content tag.
func shaFor(tag string) string {
	sum := sha256.Sum256([]byte(tag))
	return hex.EncodeToString(sum[:])
}

func (m *fakeMember) shaOf(path string) string {
	if s, ok := m.sha[path]; ok {
		return s
	}
	return strings.Repeat("ab", 32)
}

// attrsJSON renders the attribute tuple of a path the way the core's browse does.
func (m *fakeMember) attrsJSON(path string) json.RawMessage {
	tuple, ok := m.attrs[path]
	if !ok || tuple == "" {
		return nil
	}
	parts := strings.Split(tuple, ":")
	if len(parts) != 3 {
		return nil
	}
	out := map[string]any{}
	if mode, _ := strconv.ParseInt(parts[0], 10, 64); mode >= 0 {
		out["mode"] = mode
	}
	for i, key := range []string{"atime", "mtime"} {
		if ns, _ := strconv.ParseInt(parts[i+1], 10, 64); ns >= 0 {
			out[key] = map[string]int64{"seconds": ns / 1_000_000_000, "nanoseconds": ns % 1_000_000_000}
		}
	}
	raw, _ := json.Marshal(out)
	return raw
}

// putFile seeds a live file with its own size, content tag and attributes.
func (c *fakeCore) putFile(seq int, path string, size int64, tag, attrs string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.member(seq)
	m.files[path] = size
	if m.sha == nil {
		m.sha, m.attrs = map[string]string{}, map[string]string{}
	}
	m.sha[path] = shaFor(tag)
	if attrs != "" {
		m.attrs[path] = attrs
	}
}

func (c *fakeCore) setLost(seq int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.member(seq).away, c.member(seq).lost = true, true
}

// catalogStores fills in the registered stores: one per member directory that ever was, unless
// it was unregistered.
func (c *fakeCore) catalogStores(cat *Catalog) {
	seen := map[string]*CatalogStore{}
	var ids []string
	for id := range c.members {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		m := c.members[id]
		if m.forgotten {
			cat.Forgotten = append(cat.Forgotten, ForgottenDir{ID: id, Name: m.name, Stores: []string{m.store}})
		}
		if m.store == "" || c.unregistered[m.store] {
			continue
		}
		st := seen[m.store]
		if st == nil {
			cat.Stores = append(cat.Stores, CatalogStore{ID: m.store, Path: "/stores/" + m.store[len(m.store)-4:], Online: true})
			st = &cat.Stores[len(cat.Stores)-1]
			seen[m.store] = st
		}
		switch {
		case m.lost:
			st.Online, st.Reason = false, "path_missing"
		case m.away && st.Reason == "":
			st.Online, st.Reason = false, "marker_invalid"
		}
	}
}

var errFakeRefused = fmt.Errorf("%w: refused: assigned store is online", ErrForgetRefused)

func (c *fakeCore) ForgetMember(ctx context.Context, dirID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.members[dirID]
	if m == nil || m.missing || m.trash != "" || m.purged || m.gone {
		return fmt.Errorf("%w: directory not found", ErrNotFound)
	}
	c.log = append(c.log, fmt.Sprintf("%d dir-forget", m.seq))
	if err := m.fail["dir-forget"]; err != nil {
		delete(m.fail, "dir-forget")
		return err
	}
	if err := m.failAlways["dir-forget"]; err != nil {
		return err
	}
	switch {
	case !m.away:
		return errFakeRefused
	case !m.lost:
		return fmt.Errorf("%w: replica_unavailable: assigned store is unavailable (marker_invalid)", ErrUnavailable)
	}
	m.gone, m.forgotten = true, true
	return nil
}

func (c *fakeCore) UnregisterStore(ctx context.Context, storeID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	known := false
	for _, m := range c.members {
		if m.store != storeID {
			continue
		}
		known = true
		if !m.gone && !m.purged && !m.missing {
			return fmt.Errorf("%w: conflict: this store still holds assigned replicas of active directories", ErrStoreInUse)
		}
	}
	if !known || c.unregistered[storeID] {
		return fmt.Errorf("%w: store is not registered", ErrNotFound)
	}
	c.log = append(c.log, "unregister "+storeID)
	if err := c.unregisterErr; err != nil {
		return err
	}
	if c.unregistered == nil {
		c.unregistered = map[string]bool{}
	}
	c.unregistered[storeID] = true
	return nil
}

func (c *fakeCore) CopyFile(ctx context.Context, srcDirID, dstDirID, path string, want FileMeta, attrs string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	src := c.members[srcDirID]
	if src == nil || src.away || src.gone || src.trash != "" {
		return fmt.Errorf("%w: replica_unavailable", ErrUnavailable)
	}
	if !src.isFile(path) || src.shaOf(path) != want.SHA256 || src.files[path] != want.Size {
		return errors.New("corrupt: the source does not hold the file with that size and SHA-256")
	}
	if src.badBytes[path] {
		return errors.New("replica_unavailable: no verified copy of the source exists")
	}
	dst, err := c.begin(dstDirID, "copy", path)
	if err != nil {
		return err
	}
	if dst.isFile(path) || dst.isFolder(path) {
		return errFakeExists
	}
	if parent, _ := SplitPath(path); parent != "" && !dst.isFolder(parent) {
		return fmt.Errorf("%w: parent folder does not exist", ErrNotFound)
	}
	dst.files[path] = want.Size
	if dst.sha == nil {
		dst.sha, dst.attrs = map[string]string{}, map[string]string{}
	}
	dst.sha[path] = want.SHA256
	if attrs != "" {
		dst.attrs[path] = attrs
	}
	if c.corruptCopies {
		if dst.badBytes == nil {
			dst.badBytes = map[string]bool{}
		}
		dst.badBytes[path] = true
	}
	if err := c.copyLandsThenFails; err != nil {
		c.copyLandsThenFails = nil
		return err
	}
	return nil
}

func (c *fakeCore) VerifyFile(ctx context.Context, dirID, path string, want FileMeta) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.members[dirID]
	if m == nil || m.away || m.gone || m.trash != "" {
		return fmt.Errorf("%w: replica_unavailable", ErrUnavailable)
	}
	c.log = append(c.log, fmt.Sprintf("%d verify %s", m.seq, path))
	if !m.isFile(path) || m.shaOf(path) != want.SHA256 || m.files[path] != want.Size || m.badBytes[path] {
		return errors.New("the bytes on the disk do not have the SHA-256 of the index")
	}
	return nil
}

func (c *fakeCore) CreateFolderWithAttrs(ctx context.Context, dirID, path, attrs string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, err := c.begin(dirID, "folder-create", path, attrs)
	if err != nil {
		return err
	}
	if m.isFile(path) || m.isFolder(path) {
		return errFakeExists
	}
	m.folders[path] = 0
	if attrs != "" {
		if m.attrs == nil {
			m.sha, m.attrs = map[string]string{}, map[string]string{}
		}
		m.attrs[path] = attrs
	}
	return nil
}

// holders returns the seqs of the members that hold a live file at path.
func (c *fakeCore) holders(path string) []int {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []int
	for _, m := range c.members {
		if m.isFile(path) && !m.gone && !m.purged && m.trash == "" {
			out = append(out, m.seq)
		}
	}
	sort.Ints(out)
	return out
}

func (c *fakeCore) MemberBinItems(ctx context.Context, dirID string) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := int64(0)
	for _, item := range c.items {
		if item.dir == dirID {
			n++
		}
	}
	return n, nil
}

func (c *fakeCore) PurgeDeletedFile(ctx context.Context, dirID, path string, size, afterGeneration int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, item := range c.items {
		if item.dir == dirID && item.path == path && item.files[path] == size && !item.old {
			delete(c.items, id)
			c.log = append(c.log, fmt.Sprintf("%d purge-deleted %s", c.members[dirID].seq, path))
			return nil
		}
	}
	return nil
}
