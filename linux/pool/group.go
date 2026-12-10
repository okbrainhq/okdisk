package pool

import "unicode/utf8"

// The optional placement group of an upload (plan §5 "Phase 6"): the X-OkDisk-Group header.
//
// Placement step 4 (§3.4) keeps the files of one folder group on one disk; the group is the
// file's parent folder, or its first group_depth segments. A custom client that knows better
// which files belong together (one shoot spread over several folders, say) names the group
// itself. The override replaces the group folder of step 4 and nothing else:
//
//   - the file's path is unchanged; the group is never created and need not exist;
//   - step 1 (an existing path is overwritten in place), step 2 (the conflict checks) and step 3
//     (a file goes with the files that share its stem in its own folder) work as without it;
//   - the member chosen is the usable member with room that holds the most live files under the
//     group folder, else one that holds that folder explicitly, else the one with the most room.

// GroupHeader is the name of the upload header that overrides the placement group.
const GroupHeader = "X-OkDisk-Group"

// ParseGroup validates the value of the group header. A group is written like a folder path
// relative to the shared directory: '/'-separated, no leading or trailing slash, no empty, "."
// or ".." segment, no control character or backslash, valid UTF-8, within the path limits
// (ValidPath). Anything else, the empty value included, is ErrInvalidArgument (400).
func ParseGroup(value string) (string, error) {
	if !utf8.ValidString(value) || !ValidPath(value) {
		return "", &PlaceError{Kind: ErrInvalidArgument, Detail: GroupHeader + " must be a relative folder path"}
	}
	return value, nil
}

// FileProbeArgsInGroup returns the probe arguments for placing a file at path with the folder
// group overridden. The stem facts are still those of the file's own folder.
func FileProbeArgsInGroup(path, group string) ProbeArgs {
	return ProbeArgs{RelPath: path, Stem: StemBounds(path), HasStem: true, HasGroup: true, GroupPrefix: group, Group: GroupBounds(group)}
}

// PlaceInGroup is Place with the folder group of step 4 overridden by group. facts must come
// from one probe made with FileProbeArgsInGroup(path, group).
func PlaceInGroup(s Settings, path string, size int64, members []Member, facts Facts, group string) (Placement, error) {
	if !ValidPath(group) {
		return Placement{}, &PlaceError{Kind: ErrInvalidArgument, Path: path, Detail: "invalid placement group"}
	}
	return placeIn(s, path, size, members, facts, group)
}

// UploadInGroup is Planner.Upload with an optional group override: group "" places by the
// file's own folder group, exactly like Upload.
func (pl Planner) UploadInGroup(path string, size int64, group string) (Placement, error) {
	if group == "" {
		return pl.Upload(path, size)
	}
	if !ValidPath(path) {
		return Placement{}, invalidPath(path)
	}
	if !ValidPath(group) {
		return Placement{}, &PlaceError{Kind: ErrInvalidArgument, Path: path, Detail: "invalid placement group"}
	}
	facts, err := pl.probe(FileProbeArgsInGroup(path, group))
	if err != nil {
		return Placement{}, err
	}
	return PlaceInGroup(pl.Pool.Settings, path, size, pl.Pool.Members, facts, group)
}
