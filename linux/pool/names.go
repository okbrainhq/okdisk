package pool

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// IDLen is the length of a pool id, a directory id and a bin item id: 32 lowercase hex.
	IDLen = 32

	// MaxPoolNameBytes is the pool name limit (§3.2). It keeps the member directory name
	// (reserved prefix + pool id + seq + pool name) inside the core's 255-byte name limit.
	MaxPoolNameBytes = 180

	// ReservedPrefix starts every member directory name. The daemon refuses user directory names
	// with this prefix (see IsReservedName).
	ReservedPrefix = ".okdisk-pool/"

	// MaxSeq is the largest member sequence number.
	MaxSeq = 1<<31 - 1

	// FallbackIDChars is how many leading characters of the pool id the clash fallback name uses.
	FallbackIDChars = 8

	// maxCoreNameBytes mirrors OKD_MAX_NAME (linux/core/okd.h).
	maxCoreNameBytes = 255
)

// ErrInvalidName is matched (errors.Is) by every name-rule error of this package.
var ErrInvalidName = errors.New("invalid name")

// ErrNameClash is matched (errors.Is) by *NameClashError.
var ErrNameClash = errors.New("name already in use")

// ValidID reports whether s has the shape of a pool id, directory id or bin item id:
// exactly 32 lowercase hex characters.
func ValidID(s string) bool {
	if len(s) != IDLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// ValidatePoolName checks a pool name. A pool is served as a top-level directory, so its name must
// be usable as one path segment on every surface: not empty, at most MaxPoolNameBytes bytes, valid
// UTF-8, not "." or "..", and free of '/', '\' and control characters.
func ValidatePoolName(name string) error {
	switch {
	case name == "":
		return fmt.Errorf("%w: pool name is empty", ErrInvalidName)
	case len(name) > MaxPoolNameBytes:
		return fmt.Errorf("%w: pool name is longer than %d bytes", ErrInvalidName, MaxPoolNameBytes)
	case name == "." || name == "..":
		return fmt.Errorf("%w: pool name must not be %q", ErrInvalidName, name)
	case !utf8.ValidString(name):
		return fmt.Errorf("%w: pool name is not valid UTF-8", ErrInvalidName)
	}
	for _, r := range name {
		switch {
		case r < 0x20 || r == 0x7f:
			return fmt.Errorf("%w: pool name contains a control character", ErrInvalidName)
		case r == '/' || r == '\\':
			return fmt.Errorf("%w: pool name contains %q", ErrInvalidName, string(r))
		case r == 0xfffe || r == 0xffff:
			return fmt.Errorf("%w: pool name contains a non-character", ErrInvalidName)
		}
	}
	return nil
}

// IsReservedName reports whether a directory name lies in the namespace reserved for member
// directories (it starts with ".okdisk-pool/"). The daemon uses it to refuse such names in
// handleMkdir, handleRenameDir and apiMkdir, and to hide member directories from listings.
func IsReservedName(name string) bool {
	return strings.HasPrefix(name, ReservedPrefix)
}

// MemberName is a parsed member directory name.
type MemberName struct {
	PoolID   string
	Seq      int
	PoolName string
}

// String builds the directory name. It does not validate; use MemberDirName for that.
func (m MemberName) String() string {
	return ReservedPrefix + m.PoolID + "/" + strconv.Itoa(m.Seq) + "/" + m.PoolName
}

// MemberDirName builds the core directory name of a pool member:
// ".okdisk-pool/<pool_id>/<seq>/<pool name>".
func MemberDirName(poolID string, seq int, poolName string) (string, error) {
	if !ValidID(poolID) {
		return "", fmt.Errorf("%w: pool id must be %d lowercase hex characters", ErrInvalidName, IDLen)
	}
	if seq < 1 || seq > MaxSeq {
		return "", fmt.Errorf("%w: member seq %d is out of range", ErrInvalidName, seq)
	}
	if err := ValidatePoolName(poolName); err != nil {
		return "", err
	}
	name := MemberName{PoolID: poolID, Seq: seq, PoolName: poolName}.String()
	if len(name) > maxCoreNameBytes {
		// Unreachable with the limits above; kept so a changed limit cannot produce a name
		// the core refuses.
		return "", fmt.Errorf("%w: member directory name is longer than %d bytes", ErrInvalidName, maxCoreNameBytes)
	}
	return name, nil
}

// ParseMemberDirName is the inverse of MemberDirName. It accepts only names MemberDirName can
// produce (canonical seq without sign or leading zeros, valid pool id, valid pool name), so
// parse followed by build returns the input unchanged.
func ParseMemberDirName(name string) (MemberName, error) {
	if !IsReservedName(name) {
		return MemberName{}, fmt.Errorf("%w: not a member directory name", ErrInvalidName)
	}
	parts := strings.SplitN(name[len(ReservedPrefix):], "/", 3)
	if len(parts) != 3 {
		return MemberName{}, fmt.Errorf("%w: member directory name needs <pool_id>/<seq>/<pool name>", ErrInvalidName)
	}
	id, seqText, poolName := parts[0], parts[1], parts[2]
	if !ValidID(id) {
		return MemberName{}, fmt.Errorf("%w: member directory name has a malformed pool id", ErrInvalidName)
	}
	seq, ok := parseSeq(seqText)
	if !ok {
		return MemberName{}, fmt.Errorf("%w: member directory name has a malformed seq", ErrInvalidName)
	}
	if err := ValidatePoolName(poolName); err != nil {
		return MemberName{}, err
	}
	return MemberName{PoolID: id, Seq: seq, PoolName: poolName}, nil
}

// parseSeq accepts a canonical decimal in 1..MaxSeq: digits only, no leading zero.
func parseSeq(s string) (int, bool) {
	if s == "" || len(s) > 10 || s[0] == '0' {
		return 0, false
	}
	n := int64(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int64(c-'0')
	}
	if n < 1 || n > MaxSeq {
		return 0, false
	}
	return int(n), true
}

// FallbackName is the name a pool is served under when its own name clashes with a plain
// directory at load time (§3.2): "<name>~<first 8 of pool id>".
func FallbackName(name, poolID string) string {
	id := poolID
	if len(id) > FallbackIDChars {
		id = id[:FallbackIDChars]
	}
	return name + "~" + id
}

// NameClashError says which object already uses a name in the namespace shared by pool names
// and plain directory names.
type NameClashError struct {
	Name   string
	With   string // "pool" or "directory"
	PoolID string // set when With == "pool"
}

func (e *NameClashError) Error() string {
	if e.With == "pool" {
		return fmt.Sprintf("name %q is already used by shared directory %s", e.Name, e.PoolID)
	}
	return fmt.Sprintf("name %q is already used by a directory", e.Name)
}

// Is makes errors.Is(err, ErrNameClash) true.
func (e *NameClashError) Is(target error) bool { return target == ErrNameClash }

// LivePoolByName returns the live pool with exactly this name, or nil. Only live pools occupy the
// namespace: the name of a deleted pool is free for reuse at once (§3.7).
func (r *Registry) LivePoolByName(name string) *Pool {
	if r == nil {
		return nil
	}
	for _, p := range r.Pools {
		if p != nil && p.State == StateLive && p.Name == name {
			return p
		}
	}
	return nil
}

// CheckNameFree is the creation and rename check for the shared namespace. It returns a
// *NameClashError when name is used by a live pool other than exceptPoolID or by a plain
// directory. plainDirNames are the names of the live core directories; member directory names
// (reserved prefix) in that list are ignored, so status.dirs can be passed as it is.
//
// Use it with exceptPoolID = "" before creating a pool or a plain directory and before renaming a
// plain directory (drop that directory's own name from plainDirNames first), and with the pool's
// id before renaming a pool. Names are compared byte for byte, like the core does.
func (r *Registry) CheckNameFree(name string, plainDirNames []string, exceptPoolID string) error {
	if p := r.LivePoolByName(name); p != nil && p.ID != exceptPoolID {
		return &NameClashError{Name: name, With: "pool", PoolID: p.ID}
	}
	for _, d := range plainDirNames {
		if d == name && !IsReservedName(d) {
			return &NameClashError{Name: name, With: "directory"}
		}
	}
	return nil
}

// ServedPool is how one live pool appears in the top-level namespace.
type ServedPool struct {
	Pool *Pool
	// Name is the name the pool is served under. Empty when Hidden.
	Name string
	// Fallback is true when Name is FallbackName because the pool's own name is taken. The
	// caller should log a warning (§3.2).
	Fallback bool
	// Hidden is true when the fallback name is taken as well, so the pool cannot be served
	// under any name until the clash is resolved.
	Hidden bool
}

// ServedNames resolves the load-time name clashes of §3.2 for every live pool. A pool whose name
// is also the name of a plain directory is served as "<name>~<first 8 of pool id>". Pools that
// are not live are not served and are not returned.
//
// Validate refuses two live pools with one name, but ServedNames stays deterministic even then:
// the pool that comes first in the registry keeps the name, the others fall back. The result is
// in registry order. plainDirNames is treated as in CheckNameFree.
func (r *Registry) ServedNames(plainDirNames []string) []ServedPool {
	if r == nil {
		return nil
	}
	taken := make(map[string]bool, len(plainDirNames))
	for _, d := range plainDirNames {
		if !IsReservedName(d) {
			taken[d] = true
		}
	}
	var out []ServedPool
	var clashed []int
	for _, p := range r.Pools {
		if p == nil || p.State != StateLive {
			continue
		}
		sp := ServedPool{Pool: p}
		if taken[p.Name] {
			clashed = append(clashed, len(out))
		} else {
			sp.Name = p.Name
			taken[p.Name] = true
		}
		out = append(out, sp)
	}
	// Fallback names are handed out after every clash-free pool has its own name, in pool id
	// order, so the outcome does not depend on the order of the registry.
	sort.SliceStable(clashed, func(a, b int) bool { return out[clashed[a]].Pool.ID < out[clashed[b]].Pool.ID })
	for _, i := range clashed {
		fb := FallbackName(out[i].Pool.Name, out[i].Pool.ID)
		if taken[fb] {
			out[i].Hidden = true
			continue
		}
		taken[fb] = true
		out[i].Name = fb
		out[i].Fallback = true
	}
	return out
}
