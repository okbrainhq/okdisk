package pool

// Located is what a pool holds at one logical path, resolved from one probe (Locate).
type Located struct {
	Kind PathKind `json:"kind"` // none, file or folder
	// Member is the member a read is delegated to: the holder of the file, or for a folder the
	// lowest-seq member holding part of it. Zero when Kind is none.
	Member Member `json:"member"`
	// Available is false for a file on a member whose proof is uncertain: its index row is
	// listed, but no bytes are served (§3.5). A folder is available when at least one of the
	// members holding part of it is proven.
	Available bool        `json:"available"`
	File      *FileMeta   `json:"file,omitempty"`
	Folder    *FolderMeta `json:"folder,omitempty"` // the lowest-seq explicit holder's row, if any
	// Holders are, for a folder, all members holding part of it and, for a file, every member
	// with a file at the path, in seq order. More than one holder of a file means the
	// one-path-one-member rule is broken; reads use the lowest seq (§3.6).
	Holders []Member `json:"holders,omitempty"`
	// Unavailable are the participating members whose proof is uncertain, in seq order.
	Unavailable []Member `json:"unavailable,omitempty"`
}

// Degraded reports whether at least one participating member was unavailable.
func (l Located) Degraded() bool { return len(l.Unavailable) > 0 }

// ReadError is the error a read of the located path must answer instead of serving bytes: nil
// for a file on a proven member, ErrNotFound when nothing is there and ErrUnavailable (503 with
// Retry-After) for a file on an unavailable member. A folder has no bytes; the caller decides
// what a read of a folder means on its surface.
func (l Located) ReadError(path string) error {
	switch {
	case l.Kind == KindNone:
		return &PlaceError{Kind: ErrNotFound, Path: path}
	case l.Kind == KindFile && !l.Available:
		return &PlaceError{Kind: ErrUnavailable, Path: path, Seq: l.Member.Seq, DirID: l.Member.DirID,
			Detail: "the file is on a member that is not available now"}
	}
	return nil
}

// ActiveMembers returns the members that take part in serving and placement: active and not in
// the bin, in seq order.
func ActiveMembers(members []Member) []Member {
	var out []Member
	for _, m := range sortedBySeq(members) {
		if m.State == MemberActive && m.TrashID == "" {
			out = append(out, m)
		}
	}
	return out
}

// Locate resolves a logical path ("" = pool root) from the facts of one probe.
//
// The lowest-seq member that holds something at the path decides what the path is, so the
// answer stays deterministic even if the one-path-one-member rule is broken (§3.6). Rows of an
// unavailable member count: they are what makes a file on an offline disk appear, flagged as
// not available. Members with a hard proof error, or without facts, make the whole resolution
// fail with ErrMemberFailed: without their rows nobody can say where the path lives.
//
// A path nobody holds is Kind == KindNone with a nil error.
func Locate(path string, members []Member, facts Facts) (Located, error) {
	if path != "" && !ValidPath(path) {
		return Located{}, &PlaceError{Kind: ErrInvalidArgument, Path: path, Detail: "invalid path"}
	}
	cands, err := participants(path, members, facts)
	if err != nil {
		return Located{}, err
	}
	loc := Located{Kind: KindNone}
	for _, c := range cands {
		if c.f.Proof() == ProofUnavailable {
			loc.Unavailable = append(loc.Unavailable, c.m)
		}
	}
	if path == "" {
		// The root exists on every member.
		loc.Kind = KindFolder
		loc.Member = cands[0].m
		for _, c := range cands {
			loc.Holders = append(loc.Holders, c.m)
			loc.Available = loc.Available || c.f.CanServe()
		}
		return loc, nil
	}
	for _, c := range cands {
		kind := c.f.KindAtPath
		if kind != KindFile && kind != KindFolder {
			continue
		}
		if loc.Kind == KindNone {
			loc.Kind = kind
			loc.Member = c.m
			if kind == KindFile {
				loc.Available = c.f.CanServe()
				if c.f.File != nil {
					meta := *c.f.File
					loc.File = &meta
				}
			}
		}
		if kind != loc.Kind {
			continue // file on one member, folder on another: the lowest seq decided
		}
		loc.Holders = append(loc.Holders, c.m)
		if kind == KindFolder {
			loc.Available = loc.Available || c.f.CanServe()
			if loc.Folder == nil && c.f.Folder != nil && c.f.Folder.Explicit {
				meta := *c.f.Folder
				loc.Folder = &meta
			}
		}
	}
	if loc.Kind == KindFile && loc.File == nil {
		return Located{}, memberError(ErrMemberFailed, path, candidate{m: loc.Member}, "the probe returned a file without its index row")
	}
	return loc, nil
}

// participants pairs every active member with its facts, in seq order, and fails closed when a
// member has no facts or a hard proof error. It is the read-side twin of candidates.
func participants(path string, members []Member, facts Facts) ([]candidate, error) {
	seqs := make(map[int]bool, len(members))
	dirs := make(map[string]bool, len(members))
	for _, m := range members {
		if seqs[m.Seq] || dirs[m.DirID] {
			return nil, &PlaceError{Kind: ErrInvalidArgument, Path: path, Seq: m.Seq, DirID: m.DirID, Detail: "duplicate member"}
		}
		seqs[m.Seq], dirs[m.DirID] = true, true
	}
	var cands []candidate
	for _, m := range ActiveMembers(members) {
		c := candidate{m: m}
		f, ok := facts.For(m.DirID)
		if !ok {
			return nil, memberError(ErrMemberFailed, path, c, "the probe returned no facts for the member")
		}
		c.f = f
		if f.Proof() == ProofError {
			detail := f.Error
			if detail == "" {
				detail = "inconsistent proof flags"
			}
			if f.ErrorMessage != "" {
				detail += ": " + f.ErrorMessage
			}
			return nil, memberError(ErrMemberFailed, path, c, detail)
		}
		cands = append(cands, c)
	}
	if len(cands) == 0 {
		return nil, &PlaceError{Kind: ErrUnavailable, Path: path, Detail: "the pool has no active member"}
	}
	return cands, nil
}
