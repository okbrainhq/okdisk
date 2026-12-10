package pool

import (
	"fmt"
	"sort"
)

// Rebuilding the registry from the catalog (plan §3.8 "Service directory lost").
//
// pools.json lives in the service directory, outside STATE. When it is lost, everything it held
// can be read back from the member directories: their reserved name carries the pool id, the
// member's seq and the pool's name (".okdisk-pool/<pool id>/<seq>/<pool name>"), and `status`
// says which of them are live and which are in the bin. What cannot be read back are the pool's
// settings (the defaults are used) and its creation time.

// RebuildNote is a remark about one rebuilt pool or one directory that was left out.
type RebuildNote struct {
	Pool   string `json:"pool,omitempty"`
	Dir    string `json:"dir,omitempty"`
	Detail string `json:"detail"`
}

// RebuildRegistry builds a registry from the directories of the catalog (plan §3.8):
//
//   - the live directories and those in the bin are grouped by the reserved name prefix; pool
//     id and seq come from the name; a permanently deleted directory is left out;
//   - the pool's name is the one in the name of the member with the highest generation (a
//     rename refreshes the member names one by one, so the newest commit knows the newest name);
//   - all members live: the pool is `live`; all in the bin: `deleted`, with the latest delete
//     time; some live and some in the bin: `needs_review`. Such a pool is hidden from the share
//     and the user API, and the admin decides: restore all, or delete all;
//   - a pool that would be live with fewer than MinStores members is `needs_review` as well: it
//     may be what a failed creation left behind, which nobody ever saw as a shared directory;
//   - two rebuilt pools that would be live under one name: the one with the smaller id keeps it
//     and the other is `needs_review` (the admin restores it under another name);
//   - next_seq is one above the highest seq found; the settings are the defaults.
//
// now is the creation time recorded for the rebuilt pools (the real one is lost). The result is
// valid (Validate) and in pool id order.
func RebuildRegistry(dirs []CatalogDir, now int64) (*Registry, []RebuildNote) {
	type found struct {
		dir CatalogDir
		mn  MemberName
	}
	byPool := map[string][]found{}
	var notes []RebuildNote
	for _, d := range dirs {
		if !IsReservedName(d.Name) || d.Purged {
			continue
		}
		mn, err := ParseMemberDirName(d.Name)
		if err != nil || !ValidID(d.ID) {
			notes = append(notes, RebuildNote{Dir: d.ID, Detail: fmt.Sprintf("directory %q has the reserved prefix but is not a member name; it was left out", d.Name)})
			continue
		}
		byPool[mn.PoolID] = append(byPool[mn.PoolID], found{dir: d, mn: mn})
	}
	ids := make([]string, 0, len(byPool))
	for id := range byPool {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	reg := NewRegistry()
	liveNames := map[string]string{}
	memberIDs := map[string]bool{}
	for _, id := range ids {
		members := byPool[id]
		// Deterministic: by seq, the newest generation first among equals.
		sort.SliceStable(members, func(a, b int) bool {
			if members[a].mn.Seq != members[b].mn.Seq {
				return members[a].mn.Seq < members[b].mn.Seq
			}
			if members[a].dir.Generation != members[b].dir.Generation {
				return members[a].dir.Generation > members[b].dir.Generation
			}
			return members[a].dir.ID < members[b].dir.ID
		})
		p := &Pool{ID: id, Created: now, Settings: DefaultSettings(), NextSeq: 1, Members: []Member{}}
		review := ""
		var best found
		haveBest := false
		live, binned := 0, 0
		var deletedAt int64
		seen := map[int]bool{}
		for _, f := range members {
			if !haveBest || f.dir.Generation > best.dir.Generation {
				best, haveBest = f, true
			}
			if seen[f.mn.Seq] {
				notes = append(notes, RebuildNote{Pool: id, Dir: f.dir.ID,
					Detail: fmt.Sprintf("two directories claim member %d; the older one was left out", f.mn.Seq)})
				review = "two directories claim one member seq"
				continue
			}
			if memberIDs[f.dir.ID] || byPool[f.dir.ID] != nil {
				notes = append(notes, RebuildNote{Pool: id, Dir: f.dir.ID, Detail: "the directory id is used twice; it was left out"})
				continue
			}
			seen[f.mn.Seq] = true
			memberIDs[f.dir.ID] = true
			m := Member{Seq: f.mn.Seq, DirID: f.dir.ID, State: MemberActive}
			if f.dir.Bin {
				binned++
				if ValidID(f.dir.TrashID) {
					m.TrashID = f.dir.TrashID
				}
				if f.dir.DeletedAt > deletedAt {
					deletedAt = f.dir.DeletedAt
				}
			} else {
				live++
			}
			p.Members = append(p.Members, m)
			if f.mn.Seq >= p.NextSeq {
				p.NextSeq = f.mn.Seq + 1
			}
		}
		if len(p.Members) == 0 {
			continue
		}
		p.Name = best.mn.PoolName
		switch {
		case live > 0 && binned > 0:
			review = fmt.Sprintf("%d members are live and %d are in the bin", live, binned)
		case binned > 0:
			p.State = StateDeleted
			if deletedAt <= 0 {
				deletedAt = now
			}
			p.DeletedAt = &deletedAt
		default:
			p.State = StateLive
			if live < MinStores {
				review = fmt.Sprintf("only %d member was found; a shared directory is created with at least %d", live, MinStores)
			} else if other, taken := liveNames[p.Name]; taken {
				review = fmt.Sprintf("the name %q is also the name of shared directory %s", p.Name, other)
			}
		}
		if review != "" {
			p.State, p.DeletedAt = StateNeedsReview, nil
			notes = append(notes, RebuildNote{Pool: id, Detail: "needs review: " + review})
		}
		if p.State == StateLive {
			liveNames[p.Name] = p.ID
		}
		if err := reg.Add(p); err != nil {
			notes = append(notes, RebuildNote{Pool: id, Detail: fmt.Sprintf("could not be rebuilt: %v", err)})
			continue
		}
		notes = append(notes, RebuildNote{Pool: id,
			Detail: fmt.Sprintf("rebuilt %q as %s with %d members; settings are the defaults", p.Name, p.State, len(p.Members))})
	}
	return reg, notes
}
