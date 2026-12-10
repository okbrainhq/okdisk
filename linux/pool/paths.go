package pool

import "strings"

const (
	// MaxPathBytes and MaxSegmentBytes mirror the core's logical path limits
	// (OKD_MAX_PATH, valid_logical_path in linux/core/util.c).
	MaxPathBytes    = 1024
	MaxSegmentBytes = 255
)

// ValidPath reports whether p is a valid logical path inside a pool: relative, '/'-separated,
// no empty, "." or ".." segment, no control character or backslash, at most 1024 bytes with
// segments of at most 255 bytes. It is the same rule as the core's valid_logical_path.
func ValidPath(p string) bool {
	if p == "" || len(p) > MaxPathBytes {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." || len(seg) > MaxSegmentBytes {
			return false
		}
	}
	for i := 0; i < len(p); i++ {
		if c := p[i]; c < 0x20 || c == 0x7f || c == '\\' {
			return false
		}
	}
	return true
}

// SplitPath splits a logical path into its parent folder and its last segment. The parent of a
// root-level entry is "" (the pool root).
func SplitPath(p string) (folder, name string) {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i], p[i+1:]
	}
	return "", p
}

// joinPath is the inverse of SplitPath.
func joinPath(folder, name string) string {
	if folder == "" {
		return name
	}
	return folder + "/" + name
}

// Stem returns the placement stem of a file name (§3.4 step 3): the name up to its first '.'.
// A name that starts with '.' is its own stem. "IMG_1234.CR3", "IMG_1234.xmp",
// "IMG_1234.CR3.xmp" and "IMG_1234" all have the stem "IMG_1234"; ".DS_Store" has the stem
// ".DS_Store". The split is on the ASCII dot only and works on bytes; names are not normalised.
func Stem(name string) string {
	if i := strings.IndexByte(name, '.'); i > 0 {
		return name[:i]
	}
	return name
}

// PathStem returns the parent folder and the stem of a file path.
func PathStem(path string) (folder, stem string) {
	folder, name := SplitPath(path)
	return folder, Stem(name)
}

// SameStem reports whether two file paths are in the same folder and share a stem, that is,
// whether placement step 3 treats them as belonging together.
func SameStem(a, b string) bool {
	fa, sa := PathStem(a)
	fb, sb := PathStem(b)
	return fa == fb && sa == sb
}

// firstSegments returns the first n segments of folder, or all of it when it has fewer.
func firstSegments(folder string, n int) string {
	if n <= 0 {
		return folder
	}
	for i := 0; i < len(folder); i++ {
		if folder[i] == '/' {
			n--
			if n == 0 {
				return folder[:i]
			}
		}
	}
	return folder
}

// GroupFolder returns the placement group of a file path (§3.4 step 4): the file's parent
// folder, or with groupDepth = N > 0 the first N segments of the parent path (the whole parent
// when it has fewer). The group of a root-level file is "" (the pool root).
func GroupFolder(path string, groupDepth int) string {
	folder, _ := SplitPath(path)
	return firstSegments(folder, groupDepth)
}

// FolderGroup returns the placement group of a folder that is about to be created (MKCOL): the
// group the files inside it will have. That is the folder itself, or with groupDepth = N > 0 its
// first N segments. With group_depth 0 a new folder is therefore a new group.
func FolderGroup(folder string, groupDepth int) string {
	return firstSegments(folder, groupDepth)
}

// KeyRange is a half-open range [Lo, Hi) of index paths, compared byte for byte (the index key
// is (dir_id, path) and SQLite compares TEXT with memcmp). When Unbounded is true there is no
// upper bound and Hi is "".
type KeyRange struct {
	Lo        string `json:"lo"`
	Hi        string `json:"hi"`
	Unbounded bool   `json:"unbounded,omitempty"`
}

// Contains reports whether key lies in the range.
func (r KeyRange) Contains(key string) bool {
	return key >= r.Lo && (r.Unbounded || key < r.Hi)
}

// StemScan describes the index reads that find the live files sharing a stem (§3.5).
type StemScan struct {
	Folder string // parent folder, "" at the pool root
	Stem   string
	// Point is "folder/STEM": the file whose whole name is the stem. Point lookup.
	Point string
	// Range is [folder/STEM., folder/STEM/): every key with the prefix "folder/STEM." ('/' is
	// the byte after '.'). Only valid when HasRange is true.
	Range KeyRange
	// HasRange is false for a stem that starts with '.'. Such a name is its own stem, so the
	// only file sharing it is Point; a range scan would wrongly match ".name.bak".
	HasRange bool
}

// StemBounds returns the stem scan for a file path.
//
// The range also covers keys below a sub-folder whose name starts with "STEM." (for example
// "folder/STEM.d/x"). Those are not in the same folder: a scan must skip rows whose remainder
// after "folder/" contains a '/', and Point must be a file, not a folder. Matches applies
// exactly that rule.
func StemBounds(path string) StemScan {
	folder, stem := PathStem(path)
	point := joinPath(folder, stem)
	s := StemScan{Folder: folder, Stem: stem, Point: point}
	if !strings.HasPrefix(stem, ".") {
		s.HasRange = true
		s.Range = KeyRange{Lo: point + ".", Hi: point + "/"}
	}
	return s
}

// Matches reports whether the live file at filePath counts for this stem scan: it is in the same
// folder and has the same stem.
func (s StemScan) Matches(filePath string) bool {
	if filePath == s.Point {
		return true
	}
	if !s.HasRange || !s.Range.Contains(filePath) {
		return false
	}
	rest := filePath
	if s.Folder != "" {
		rest = filePath[len(s.Folder)+1:]
	}
	return !strings.Contains(rest, "/")
}

// GroupBounds returns the index range that holds everything under a group folder (§3.5):
// [group/, group0), where '0' is the byte after '/'. The pool root ("") is the whole member:
// an unbounded range starting at "".
func GroupBounds(group string) KeyRange {
	if group == "" {
		return KeyRange{Unbounded: true}
	}
	return KeyRange{Lo: group + "/", Hi: group + "0"}
}

// ProbeArgs are the path arguments of the pool probe (§3.5).
type ProbeArgs struct {
	RelPath     string   // the path the operation is about
	Stem        StemScan // zero value for a folder probe
	HasStem     bool     // false for a folder probe: no stem facts are needed
	HasGroup    bool     // false for a read probe: no group facts are needed
	GroupPrefix string   // group folder, "" = pool root
	Group       KeyRange // GroupBounds(GroupPrefix)
}

// PathProbeArgs returns the probe arguments for looking at path without placing anything: a
// read, a stat or the resolution of a member. No stem or group facts are requested. path may be
// "" for the pool root.
func PathProbeArgs(path string) ProbeArgs {
	return ProbeArgs{RelPath: path}
}

// FileProbeArgs returns the probe arguments for placing a file at path.
func FileProbeArgs(s Settings, path string) ProbeArgs {
	group := GroupFolder(path, s.GroupDepth)
	return ProbeArgs{RelPath: path, Stem: StemBounds(path), HasStem: true, HasGroup: true, GroupPrefix: group, Group: GroupBounds(group)}
}

// FolderProbeArgs returns the probe arguments for creating the folder at path (MKCOL).
func FolderProbeArgs(s Settings, path string) ProbeArgs {
	group := FolderGroup(path, s.GroupDepth)
	return ProbeArgs{RelPath: path, HasGroup: true, GroupPrefix: group, Group: GroupBounds(group)}
}
