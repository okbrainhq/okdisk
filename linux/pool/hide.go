package pool

import "strings"

// Hides are the hide filters of the pending journal steps (plan §3.3): for a member directory,
// the path prefixes whose entries must not be served. A pending delete step carries one: the
// folder is gone for every client from the moment the journal entry is written, also the part
// on a disk that is away, and stays gone until the step has run there.
//
// The filters are applied to the raw facts of a probe or a listing before anything is decided
// on them, so every surface and every decision sees the same thing: reads and listings do not
// find the hidden entries, and placement and conflict checks do not count them. "" as a prefix
// hides the whole member.
//
// An ancestor of a hidden prefix stays a folder on the member: the core keeps the parent of a
// removed folder as an explicit folder (FORMAT.md §4b), so that is also what the member will
// show once the step has run.
type Hides map[string][]string

func prefixCovers(prefix, path string) bool {
	return prefix == "" || path == prefix || strings.HasPrefix(path, prefix+"/")
}

// Covers reports whether path on the member is hidden: it is a hidden prefix or lies below one.
func (h Hides) Covers(dirID, path string) bool {
	for _, prefix := range h[dirID] {
		if prefixCovers(prefix, path) {
			return true
		}
	}
	return false
}

// FilterFacts blanks, in the facts of one probe, what the hide filters cover. For a member whose
// probed path is hidden the path facts become "nothing there" and the member is marked Held: it
// takes no new data at that path until the pending step is done (the replay of the step would
// remove it again).
func (h Hides) FilterFacts(args ProbeArgs, f *Facts) {
	if len(h) == 0 || f == nil {
		return
	}
	for i := range f.Members {
		h.filterMember(args, &f.Members[i])
	}
}

func (h Hides) filterMember(args ProbeArgs, m *MemberFacts) {
	if len(h[m.DirID]) == 0 {
		return
	}
	if h.Covers(m.DirID, args.RelPath) {
		m.KindAtPath, m.File, m.Folder = KindNone, nil, nil
		m.FileAtAncestor = false
		m.Held = true
	}
	if args.HasStem && h.Covers(m.DirID, args.Stem.Folder) {
		m.StemFiles = 0
	}
	if args.HasGroup && h.Covers(m.DirID, args.GroupPrefix) {
		m.GroupFiles, m.ExplicitGroupFolder = 0, false
	}
}

// FilterListFacts removes, from the raw listing of folder, the children the hide filters cover,
// and blanks the facts about the folder itself like FilterFacts does.
func (h Hides) FilterListFacts(folder string, lf *ListFacts) {
	if len(h) == 0 || lf == nil {
		return
	}
	args := PathProbeArgs(folder)
	for i := range lf.Members {
		m := &lf.Members[i]
		if len(h[m.DirID]) == 0 {
			continue
		}
		h.filterMember(args, &m.MemberFacts)
		if m.Held {
			m.Children = nil
			continue
		}
		kept := m.Children[:0:0]
		for _, ch := range m.Children {
			if !h.Covers(m.DirID, joinPath(folder, ch.Name)) {
				kept = append(kept, ch)
			}
		}
		m.Children = kept
	}
}
