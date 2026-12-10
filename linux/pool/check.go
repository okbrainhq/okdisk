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
//     compared.
//
// Entries that wait for a store that is away are counted (WaitingOps) but are not findings:
// that is the journal working as intended.

// Finding kinds.
const (
	FindDuplicateFile      = "duplicate_file"
	FindFileFolderClash    = "file_folder_clash"
	FindMemberMissing      = "member_missing"
	FindUnregisteredMember = "unregistered_member"
	FindStuckOperation     = "stuck_operation"
	FindMemberUnreadable   = "member_unreadable"
)

// DefaultCheckMaxFolders bounds the tree walk of one check: every folder costs one listing of
// all members.
const DefaultCheckMaxFolders = 50000

// CatalogDir is one directory of the catalog as `status` reports it.
type CatalogDir struct {
	ID   string
	Name string
	// Bin: the directory is in the bin (status.trashed_dirs), not live.
	Bin bool
}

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
		if d.Bin {
			binned[d.ID] = d
		} else {
			live[d.ID] = d
		}
	}

	// Registry members that the catalog does not have as live directories.
	for _, p := range reg.Pools {
		if p == nil || p.State != StateLive {
			continue
		}
		for _, m := range ActiveMembers(p.Members) {
			if _, ok := live[m.DirID]; ok {
				continue
			}
			detail := "the member directory is not in the catalog"
			if _, inBin := binned[m.DirID]; inBin {
				detail = "the member directory is in the bin"
			}
			rep.Findings = append(rep.Findings, Finding{Kind: FindMemberMissing, Pool: p.ID, PoolName: p.Name,
				Members: []int{m.Seq}, Dir: m.DirID, Detail: detail})
		}
	}

	// Catalog directories with the reserved name that no pool lists.
	dirs := append([]CatalogDir(nil), in.Dirs...)
	sort.SliceStable(dirs, func(a, b int) bool { return dirs[a].Name < dirs[b].Name })
	for _, d := range dirs {
		if !IsReservedName(d.Name) {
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

	// The journal.
	for _, op := range in.Ops {
		if op == nil || op.Done() {
			continue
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
