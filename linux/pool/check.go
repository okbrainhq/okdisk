package pool

import (
	"fmt"
	"sort"
)

// `pool check` (plan §3.6): a read-only look for everything that breaks the rules the pool layer
// relies on. It changes nothing and repairs nothing.
//
// It reports:
//
//   - duplicate_file: one path is a live file on more than one member (reads use the lowest
//     seq);
//   - file_folder_clash: one path is a file on one member and a folder on another;
//   - member_missing: a member of the registry is not a live directory of the catalog;
//   - unregistered_member: a catalog directory carries the reserved member name but is in no
//     pool of the registry;
//   - stuck_operation: a journal entry whose pending step failed for a reason other than an
//     unavailable store, or cannot be replayed at all;
//   - member_unreadable: a member failed its proof, so its part of the tree could not be
//     compared;
//   - pool_needs_review: a pool the registry rebuild could not decide about (§3.8): some of its
//     members are live and some are in the bin. The admin restores or deletes it;
//   - member_state_mismatch: a member is not where the pool's state wants it (a live member of
//     a deleted pool, a member that was purged under a deleted pool, a member the registry holds
//     as binned although it is live) and no journal step is on its way to change that;
//   - member_unhealthy: a member of a live pool is a live directory but not `ok` (for example
//     `partial` after a rebuild that did not see all of its history);
//   - member_name_stale: the name embedded in a member directory is not the pool's name and no
//     rename step is pending for it. Serving does not use the name; a registry rebuild would;
//   - name_clash: a live pool has the name of a plain directory and is served under its
//     fallback name, or not at all;
//   - members_share_store: two members of one pool are on the same store (a `rebalance` by hand
//     can do that), so the pool no longer spreads over as many disks as it has members;
//   - members_below_minimum: a live pool has fewer members than a pool is created with (a disk
//     was forgotten or drained). It is served; with one member it no longer spreads over disks,
//     and with none it holds nothing and takes nothing until a disk is added;
//   - drain_unfinished: a disk of the pool is being drained. The finding says how far it is and,
//     when it cannot go on, why;
//   - forgotten_member_returned: a registered store holds the history of a member directory
//     that was forgotten (`dir-forget`): the lost disk is back. Nothing serves it and nothing
//     adopts it; the core's `check` reports it as an unknown directory.
//
// Entries that wait for a store that is away are counted (WaitingOps) but are not findings:
// that is the journal working as intended.

// Finding kinds.
const (
	FindDuplicateFile       = "duplicate_file"
	FindFileFolderClash     = "file_folder_clash"
	FindMemberMissing       = "member_missing"
	FindUnregisteredMember  = "unregistered_member"
	FindStuckOperation      = "stuck_operation"
	FindMemberUnreadable    = "member_unreadable"
	FindNeedsReview         = "pool_needs_review"
	FindMemberStateMismatch = "member_state_mismatch"
	FindMemberUnhealthy     = "member_unhealthy"
	FindMemberNameStale     = "member_name_stale"
	FindNameClash           = "name_clash"
	FindMembersShareStore   = "members_share_store"
	FindMembersBelowMinimum = "members_below_minimum"
	FindDrainUnfinished     = "drain_unfinished"
	FindForgottenReturned   = "forgotten_member_returned"
)

// ReturnedDir says that a registered store holds `dirs/<dir id>` of a directory the catalog
// dropped with `dir-forget`.
type ReturnedDir struct {
	DirID   string
	Name    string // the directory's name in the forget receipt
	StoreID string
}

// DefaultCheckMaxFolders bounds the tree walk of one check: every folder costs one listing of
// all members.
const DefaultCheckMaxFolders = 50000

// CheckInput is everything a check looks at.
type CheckInput struct {
	Registry *Registry
	// Dirs are the live and binned directories of the catalog.
	Dirs []CatalogDir
	// Ops are the journal entries.
	Ops []*Op
	// Hides are the hide filters of the pending journal steps. What they cover is about to be
	// removed and is not compared.
	Hides Hides
	// List returns the raw listing of one folder on the given members (MemberOps.ListFacts). A
	// nil List skips the comparison of the trees.
	List func(memberIDs []string, folder string) (ListFacts, error)
	// MaxFolders bounds the walk; 0 means DefaultCheckMaxFolders.
	MaxFolders int
	// Returned are the forgotten directories that a registered store holds again.
	Returned []ReturnedDir
}

// Finding is one problem.
type Finding struct {
	Kind     string `json:"kind"`
	Pool     string `json:"pool,omitempty"`
	PoolName string `json:"pool_name,omitempty"`
	// Path is the logical path inside the pool (tree findings).
	Path string `json:"path,omitempty"`
	// Members are the seqs of the members involved, in seq order.
	Members []int `json:"members,omitempty"`
	// Files and Folders split Members for a file_folder_clash.
	Files   []int `json:"files,omitempty"`
	Folders []int `json:"folders,omitempty"`
	// Dir is the catalog directory a registry finding is about; DirName its name.
	Dir     string `json:"dir,omitempty"`
	DirName string `json:"dir_name,omitempty"`
	// Op is the journal entry of a stuck_operation.
	Op     string `json:"op,omitempty"`
	Detail string `json:"detail"`
}

// CheckReport is the result of one check.
type CheckReport struct {
	// OK is true when there are no findings and the walk was complete.
	OK       bool      `json:"ok"`
	Pools    int       `json:"pools"`   // live pools looked at
	Folders  int       `json:"folders"` // folders compared across members
	Findings []Finding `json:"findings"`
	// Truncated: the walk stopped at MaxFolders; the trees were not compared completely.
	Truncated bool `json:"truncated"`
	// PendingOps counts the journal entries with pending steps; WaitingOps those that only wait
	// for a store, StuckOps those reported as stuck_operation.
	PendingOps int `json:"pending_ops"`
	WaitingOps int `json:"waiting_ops"`
	StuckOps   int `json:"stuck_ops"`
}

// Check runs the checks. An error is returned only when the trees could not be read at all (the
// catalog is not available); everything else is a finding.
func Check(in CheckInput) (CheckReport, error) {
	rep := CheckReport{Findings: []Finding{}}
	reg := in.Registry
	if reg == nil {
		reg = NewRegistry()
	}
	live := map[string]CatalogDir{}
	binned := map[string]CatalogDir{}
	for _, d := range in.Dirs {
		switch {
		case d.Purged:
		case d.Bin:
			binned[d.ID] = d
		default:
			live[d.ID] = d
		}
	}

	// Directory-level journal steps that are on their way, by member and action.
	owed := map[string]bool{}
	for _, op := range in.Ops {
		if op == nil {
			continue
		}
		for _, s := range op.Steps {
			if s.State != StepDone && DirLevel(s.Action) {
				owed[s.DirID+" "+string(s.Action)] = true
			}
		}
	}
	plainNames := map[string]bool{}
	for _, d := range in.Dirs {
		if !d.Bin && !d.Purged && !IsReservedName(d.Name) {
			plainNames[d.Name] = true
		}
	}

	// The members of every pool against the catalog.
	for _, p := range reg.Pools {
		if p == nil {
			continue
		}
		at := func(m Member, kind, detail string) {
			rep.Findings = append(rep.Findings, Finding{Kind: kind, Pool: p.ID, PoolName: p.Name,
				Members: []int{m.Seq}, Dir: m.DirID, Detail: detail})
		}
		switch p.State {
		case StateNeedsReview:
			rep.Findings = append(rep.Findings, Finding{Kind: FindNeedsReview, Pool: p.ID, PoolName: p.Name,
				Detail: "the shared directory was rebuilt from the catalog and needs a decision: restore all of it or delete all of it"})
		case StateDeleted:
			for _, m := range sortedBySeq(p.Members) {
				_, isLive := live[m.DirID]
				_, inBin := binned[m.DirID]
				switch {
				case isLive && !owed[m.DirID+" "+string(ActDirDelete)]:
					at(m, FindMemberStateMismatch, "the shared directory is deleted, but this member is a live directory and no delete step is pending for it")
				case !isLive && !inBin:
					at(m, FindMemberStateMismatch, "the shared directory is in the bin, but this member is not in the catalog any more (it was purged)")
				}
			}
		case StateLive:
			if plainNames[p.Name] {
				rep.Findings = append(rep.Findings, Finding{Kind: FindNameClash, Pool: p.ID, PoolName: p.Name,
					Detail: fmt.Sprintf("a plain directory is also named %q; the shared directory is served as %q", p.Name, FallbackName(p.Name, p.ID))})
			}
			if n := len(p.Members); n < MinStores {
				detail := fmt.Sprintf("the shared directory has %d member; one is created with at least %d. It is served, on one disk", n, MinStores)
				if n == 0 {
					detail = "the shared directory has no member left: it holds nothing and takes nothing until a disk is added"
				}
				rep.Findings = append(rep.Findings, Finding{Kind: FindMembersBelowMinimum, Pool: p.ID, PoolName: p.Name, Detail: detail})
			}
			stores := map[string]int{}
			for _, m := range sortedBySeq(p.Members) {
				d, isLive := live[m.DirID]
				_, inBin := binned[m.DirID]
				switch {
				case isLive && m.TrashID != "":
					at(m, FindMemberStateMismatch, "the registry holds this member as binned, but it is a live directory")
				case isLive:
				case inBin && owed[m.DirID+" "+string(ActTrashRestore)]:
					continue // a restore is on its way (counted with the waiting operations)
				case inBin:
					at(m, FindMemberMissing, "the member directory is in the bin")
					continue
				default:
					at(m, FindMemberMissing, "the member directory is not in the catalog")
					continue
				}
				if d.State != "" && d.State != "ok" {
					at(m, FindMemberUnhealthy, fmt.Sprintf("the member directory is in state %q", d.State))
				}
				if mn, err := ParseMemberDirName(d.Name); d.Name != "" && !owed[m.DirID+" "+string(ActDirRename)] &&
					(err != nil || mn.PoolID != p.ID || mn.Seq != m.Seq || mn.PoolName != p.Name) {
					f := Finding{Kind: FindMemberNameStale, Pool: p.ID, PoolName: p.Name, Members: []int{m.Seq}, Dir: m.DirID, DirName: d.Name,
						Detail: "the name of the member directory does not carry the shared directory's id, seq and current name"}
					rep.Findings = append(rep.Findings, f)
				}
				for _, sid := range d.Stores {
					if other, dup := stores[sid]; dup {
						rep.Findings = append(rep.Findings, Finding{Kind: FindMembersShareStore, Pool: p.ID, PoolName: p.Name,
							Members: []int{other, m.Seq}, Detail: fmt.Sprintf("members %d and %d are both on store %s", other, m.Seq, sid)})
					} else {
						stores[sid] = m.Seq
					}
				}
			}
		}
	}

	// Catalog directories with the reserved name that no pool lists.
	dirs := append([]CatalogDir(nil), in.Dirs...)
	sort.SliceStable(dirs, func(a, b int) bool { return dirs[a].Name < dirs[b].Name })
	for _, d := range dirs {
		if !IsReservedName(d.Name) || d.Purged {
			continue
		}
		if _, _, ok := reg.PoolByMember(d.ID); ok {
			continue
		}
		f := Finding{Kind: FindUnregisteredMember, Dir: d.ID, DirName: d.Name,
			Detail: "a directory with the reserved member name is not part of any shared directory in the registry"}
		if d.Bin {
			f.Detail += " (it is in the bin)"
		}
		if mn, err := ParseMemberDirName(d.Name); err == nil {
			f.Pool, f.PoolName, f.Members = mn.PoolID, mn.PoolName, []int{mn.Seq}
		}
		rep.Findings = append(rep.Findings, f)
	}

	// Forgotten member directories that are back on a registered store.
	for _, r := range in.Returned {
		mn, err := ParseMemberDirName(r.Name)
		if err != nil {
			continue // not a member of a shared directory: the core's `check` reports it
		}
		f := Finding{Kind: FindForgottenReturned, Pool: mn.PoolID, PoolName: mn.PoolName, Members: []int{mn.Seq}, Dir: r.DirID, DirName: r.Name,
			Detail: fmt.Sprintf("store %s holds the history of this member again, which was forgotten as lost. It is not part of the shared "+
				"directory and is never brought back by itself; the core's check reports it as an unknown directory", r.StoreID)}
		if p := reg.Pool(mn.PoolID); p != nil {
			f.PoolName = p.Name
		}
		rep.Findings = append(rep.Findings, f)
	}

	// The journal.
	for _, op := range in.Ops {
		if op == nil || op.Done() {
			continue
		}
		if st, ok := DrainStatusOf(op); ok {
			f := Finding{Kind: FindDrainUnfinished, Pool: op.Pool, Op: op.ID, Members: []int{st.Seq},
				Detail: fmt.Sprintf("member %d is being drained (%s): %d of %d files moved", st.Seq, st.State, st.FilesDone, st.FilesTotal)}
			if st.Error != "" {
				f.Detail += ": " + st.Error
			}
			if p := reg.Pool(op.Pool); p != nil {
				f.PoolName = p.Name
			}
			rep.Findings = append(rep.Findings, f)
		}
		rep.PendingOps++
		switch op.Status() {
		case OpWaiting:
			rep.WaitingOps++
		case OpStuck:
			rep.StuckOps++
			f := Finding{Kind: FindStuckOperation, Pool: op.Pool, Op: op.ID, Path: op.Args[ArgPath]}
			if p := reg.Pool(op.Pool); p != nil {
				f.PoolName = p.Name
			}
			for _, s := range op.Steps {
				if s.State == StepDone || s.ErrorCode == "" || s.ErrorCode == StepErrUnavailable {
					continue
				}
				if p := reg.Pool(op.Pool); p != nil {
					if m, ok := p.MemberByDirID(s.DirID); ok {
						f.Members = append(f.Members, m.Seq)
					}
				}
				if f.Detail == "" {
					f.Detail = fmt.Sprintf("%s: step %s is pending after %d attempts: %s: %s", op.Kind, s.Action, s.Attempts, s.ErrorCode, s.Error)
				}
			}
			rep.Findings = append(rep.Findings, f)
		}
	}

	// The trees.
	if in.List != nil {
		max := in.MaxFolders
		if max <= 0 {
			max = DefaultCheckMaxFolders
		}
		for _, p := range reg.Pools {
			if p == nil || p.State != StateLive {
				continue
			}
			rep.Pools++
			if err := checkTree(in, p, live, max, &rep); err != nil {
				return rep, err
			}
		}
	}
	rep.OK = len(rep.Findings) == 0 && !rep.Truncated
	return rep, nil
}

// checkTree walks the union tree of one pool, folder by folder, and compares what the members
// hold under each name.
func checkTree(in CheckInput, p *Pool, live map[string]CatalogDir, max int, rep *CheckReport) error {
	seqOf := map[string]int{}
	var ids []string
	for _, m := range ActiveMembers(p.Members) {
		if _, ok := live[m.DirID]; !ok {
			continue // reported as member_missing
		}
		seqOf[m.DirID] = m.Seq
		ids = append(ids, m.DirID)
	}
	if len(ids) < 2 {
		return nil // nothing to compare
	}
	unreadable := map[string]bool{}
	queue := []string{""}
	for len(queue) > 0 {
		if rep.Folders >= max {
			rep.Truncated = true
			return nil
		}
		folder := queue[0]
		queue = queue[1:]
		lf, err := in.List(ids, folder)
		if err != nil {
			return fmt.Errorf("pool %s: listing %q: %w", p.ID, folder, err)
		}
		rep.Folders++
		in.Hides.FilterListFacts(folder, &lf)
		files := map[string][]int{}
		folders := map[string][]int{}
		var names []string
		for _, ml := range lf.Members {
			seq, ok := seqOf[ml.DirID]
			if !ok {
				continue
			}
			if ml.Proof() == ProofError {
				if !unreadable[ml.DirID] {
					unreadable[ml.DirID] = true
					detail := ml.Error
					if detail == "" {
						detail = "inconsistent proof flags"
					}
					rep.Findings = append(rep.Findings, Finding{Kind: FindMemberUnreadable, Pool: p.ID, PoolName: p.Name,
						Members: []int{seq}, Dir: ml.DirID, Detail: "the member failed its proof and was not compared: " + detail})
				}
				continue
			}
			for _, ch := range ml.Children {
				if len(files[ch.Name]) == 0 && len(folders[ch.Name]) == 0 {
					names = append(names, ch.Name)
				}
				if ch.Kind == KindFile {
					files[ch.Name] = append(files[ch.Name], seq)
				} else {
					folders[ch.Name] = append(folders[ch.Name], seq)
				}
			}
		}
		sort.Strings(names)
		for _, name := range names {
			path := joinPath(folder, name)
			fs, ds := files[name], folders[name]
			sort.Ints(fs)
			sort.Ints(ds)
			if len(fs) > 1 {
				rep.Findings = append(rep.Findings, Finding{Kind: FindDuplicateFile, Pool: p.ID, PoolName: p.Name, Path: path,
					Members: fs, Detail: fmt.Sprintf("the file is live on %d members; reads use member %d", len(fs), fs[0])})
			}
			if len(fs) > 0 && len(ds) > 0 {
				all := append(append([]int(nil), fs...), ds...)
				sort.Ints(all)
				rep.Findings = append(rep.Findings, Finding{Kind: FindFileFolderClash, Pool: p.ID, PoolName: p.Name, Path: path,
					Members: all, Files: fs, Folders: ds, Detail: "the path is a file on one member and a folder on another"})
			}
			if len(ds) > 0 {
				queue = append(queue, path)
			}
		}
	}
	return nil
}
