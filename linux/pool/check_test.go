package pool

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func findingSummary(rep CheckReport) string {
	var out []string
	for _, f := range rep.Findings {
		s := f.Kind
		if f.Path != "" {
			s += " " + f.Path
		}
		if len(f.Members) > 0 {
			s += " " + fmt.Sprint(f.Members)
		}
		out = append(out, s)
	}
	return strings.Join(out, "; ")
}

func (r *opsRig) check(extra ...CatalogDir) (CheckReport, error) {
	r.t.Helper()
	reg, err := r.store.Snapshot()
	if err != nil {
		r.t.Fatal(err)
	}
	dirs := append([]CatalogDir(nil), extra...)
	for _, m := range r.pool.Members {
		if fm := r.core.members[m.DirID]; fm != nil && !fm.missing {
			name, _ := r.pool.MemberDirName(m.Seq)
			dirs = append(dirs, CatalogDir{ID: m.DirID, Name: name})
		}
	}
	return Check(CheckInput{
		Registry: reg, Dirs: dirs, Ops: r.journal.Ops(), Hides: r.journal.Hides(),
		List: func(ids []string, folder string) (ListFacts, error) {
			return r.core.ListFacts(context.Background(), ids, folder)
		},
	})
}

func TestCheckOfAHealthyPool(t *testing.T) {
	r := newOpsRig(t, 1, 2)
	seedShootA(r)
	rep, err := r.check(CatalogDir{ID: testID(0x900), Name: "docs"})
	if err != nil || !rep.OK || len(rep.Findings) != 0 || rep.Pools != 1 || rep.Truncated {
		t.Fatalf("healthy pool: %+v %v", rep, err)
	}
	// Every folder of the union tree was compared: the root, shoot-a, shoot-a/sub, shoot-b.
	if rep.Folders != 4 {
		t.Fatalf("folders compared: %d, want 4", rep.Folders)
	}
	// A check changes nothing.
	if len(r.core.commits()) != 0 || len(r.onDisk()) != 0 {
		t.Fatal("check must be read-only")
	}
}

func TestCheckFindsEachClassOfProblem(t *testing.T) {
	r := newOpsRig(t, 1, 2, 3)
	seedShootA(r)

	// Duplicates: one path live on two members (also deep in the tree, also with one of the
	// members away, whose rows come from the index).
	r.core.put(2, "root.txt", "shoot-a/sub/IMG_3.CR3")
	// File/folder clashes: a file on one member where another has a folder, implied or explicit
	// and empty.
	r.core.put(3, "shoot-b")
	r.core.put(1, "clash")
	r.core.mkdir(3, "clash", 0)
	r.core.setAway(2, true)

	rep, err := r.check()
	if err != nil {
		t.Fatal(err)
	}
	want := "file_folder_clash clash [1 3]; duplicate_file root.txt [1 2]; file_folder_clash shoot-b [2 3]; duplicate_file shoot-a/sub/IMG_3.CR3 [1 2]"
	if got := findingSummary(rep); got != want || rep.OK {
		t.Fatalf("tree findings:\n got %s\nwant %s", got, want)
	}
	for _, f := range rep.Findings {
		if f.Kind == FindFileFolderClash && f.Path == "shoot-b" && (fmt.Sprint(f.Files) != "[3]" || fmt.Sprint(f.Folders) != "[2]") {
			t.Fatalf("a clash says who has the file and who the folder: %+v", f)
		}
		if f.Pool != r.pool.ID || f.PoolName != "raw" || f.Detail == "" {
			t.Fatalf("a finding names its pool: %+v", f)
		}
	}
	r.core.setAway(2, false)

	// A registry member that the catalog does not have; one that is in the bin.
	clean := newOpsRig(t, 1, 2, 3)
	seedShootA(clean)
	clean.core.member(3).missing = true
	rep, err = clean.check()
	if err != nil || findingSummary(rep) != "member_missing [3]" || !strings.Contains(rep.Findings[0].Detail, "not in the catalog") || rep.Findings[0].Dir != dirOf(3) {
		t.Fatalf("member missing from the catalog: %s %+v %v", findingSummary(rep), rep.Findings, err)
	}
	name3, _ := clean.pool.MemberDirName(3)
	rep, _ = clean.check(CatalogDir{ID: dirOf(3), Name: name3, Bin: true})
	if findingSummary(rep) != "member_missing [3]" || !strings.Contains(rep.Findings[0].Detail, "in the bin") {
		t.Fatalf("member in the bin: %+v", rep.Findings)
	}
	clean.core.member(3).missing = false

	// Catalog directories with the reserved name that no pool lists: a leftover of a failed
	// creation, live or in the bin. A plain directory is never reported.
	strayName, _ := MemberDirName(testID(0xdead), 4, "old")
	rep, _ = clean.check(
		CatalogDir{ID: testID(0x901), Name: strayName},
		CatalogDir{ID: testID(0x902), Name: ReservedPrefix + "garbage", Bin: true},
		CatalogDir{ID: testID(0x903), Name: "plain"},
	)
	if got := findingSummary(rep); got != "unregistered_member [4]; unregistered_member" {
		t.Fatalf("reserved names outside the registry: %s", got)
	}
	if f := rep.Findings[0]; f.Dir != testID(0x901) || f.Pool != testID(0xdead) || f.PoolName != "old" || f.DirName != strayName {
		t.Fatalf("the finding parses the member name: %+v", f)
	}
	if f := rep.Findings[1]; f.Dir != testID(0x902) || !strings.Contains(f.Detail, "in the bin") {
		t.Fatalf("a binned leftover: %+v", f)
	}

	// Journal entries: one that waits for a store is counted, not a finding; one that failed
	// hard is a finding.
	clean.core.setAway(2, true)
	if _, err := clean.deleteFolder("shoot-a"); err != nil {
		t.Fatal(err)
	}
	rep, _ = clean.check()
	if !rep.OK || rep.PendingOps != 1 || rep.WaitingOps != 1 || rep.StuckOps != 0 {
		t.Fatalf("a waiting entry is not a problem: %+v", rep)
	}
	clean.core.setAway(2, false)
	clean.core.member(2).failAlways["folder-delete"] = errFakeBroken
	clean.eng.Reconcile(clean.ctx())
	rep, _ = clean.check()
	if got := findingSummary(rep); got != "stuck_operation shoot-a [2]" || rep.StuckOps != 1 || rep.OK {
		t.Fatalf("a stuck entry: %s %+v", got, rep)
	}
	if f := rep.Findings[0]; f.Op != clean.journal.Ops()[0].ID || !strings.Contains(f.Detail, "injected failure") || !strings.Contains(f.Detail, "folder_delete") {
		t.Fatalf("the finding names the entry and the reason: %+v", f)
	}
	// What the pending delete hides is not compared: the part of shoot-a that member 2 still
	// holds is no clash with a file of that name written meanwhile on member 1.
	clean.core.put(1, "shoot-a")
	rep, _ = clean.check()
	if got := findingSummary(rep); got != "stuck_operation shoot-a [2]" {
		t.Fatalf("hidden entries must not be reported: %s", got)
	}
}

func TestCheckReportsUnreadableMembersAndStopsAtTheLimit(t *testing.T) {
	r := newOpsRig(t, 1, 2, 3)
	seedShootA(r)
	reg, _ := r.store.Snapshot()
	var dirs []CatalogDir
	for _, m := range r.pool.Members {
		name, _ := r.pool.MemberDirName(m.Seq)
		dirs = append(dirs, CatalogDir{ID: m.DirID, Name: name})
	}
	list := func(ids []string, folder string) (ListFacts, error) {
		lf, err := r.core.ListFacts(context.Background(), ids, folder)
		for i := range lf.Members {
			if lf.Members[i].DirID == dirOf(3) {
				lf.Members[i].MemberFacts = MemberFacts{DirID: dirOf(3), Error: "corrupt", KindAtPath: KindNone}
				lf.Members[i].Children = nil
			}
		}
		return lf, err
	}
	rep, err := Check(CheckInput{Registry: reg, Dirs: dirs, List: list})
	if err != nil || findingSummary(rep) != "member_unreadable [3]" || rep.OK {
		t.Fatalf("a member that fails its proof is reported once: %s %v", findingSummary(rep), err)
	}

	// The walk is bounded; a cut-short check is not "ok".
	rep, err = Check(CheckInput{Registry: reg, Dirs: dirs, MaxFolders: 2,
		List: func(ids []string, folder string) (ListFacts, error) {
			return r.core.ListFacts(context.Background(), ids, folder)
		}})
	if err != nil || !rep.Truncated || rep.OK || rep.Folders != 2 {
		t.Fatalf("bounded walk: %+v %v", rep, err)
	}

	// A catalog that cannot be read is an error, not a clean report.
	boom := errors.New("catalog unavailable")
	if _, err = Check(CheckInput{Registry: reg, Dirs: dirs, List: func([]string, string) (ListFacts, error) { return ListFacts{}, boom }}); !errors.Is(err, boom) {
		t.Fatalf("listing error: %v", err)
	}
	// Without a lister only the registry and the journal are checked.
	if rep, err = Check(CheckInput{Registry: reg, Dirs: dirs}); err != nil || !rep.OK || rep.Folders != 0 {
		t.Fatalf("registry-only check: %+v %v", rep, err)
	}
}
