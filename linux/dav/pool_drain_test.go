package dav

import (
	"strings"
	"testing"

	"okdisk/pool"
)

// A shared directory with a disk that is being drained, over WebDAV (SHARED-MODE-PLAN.md,
// Phase 5), against a real core. The drain itself runs in the daemon (linux/server); what the
// WebDAV server has to get right is what it reads from the journal: a member that is being
// drained takes nothing new, and the file a drain is moving is served from exactly one member.
// The layout is seedShoot's: member 1 holds most of shoot-a, root.txt and "empty"; member 2
// holds shoot-a/IMG_2.CR3, shoot-b/IMG_9.CR3 and top.bin.

// drainEntry writes the journal entry of a drain of the member with this seq, as
// pool.Engine.StartDrain does, without moving anything.
func (p *poolDAV) drainEntry(seq int) *pool.Op {
	p.t.Helper()
	id, err := pool.NewID()
	if err != nil {
		p.t.Fatal(err)
	}
	op := &pool.Op{ID: id, Kind: pool.OpMemberDrain, Pool: p.poolID, Created: 1, Ordered: true,
		Args: map[string]string{pool.ArgSeq: "1"},
		Steps: []pool.Step{
			{DirID: p.member(seq).DirID, Action: pool.ActDrainMove, State: pool.StepPending, Args: map[string]string{}},
			{DirID: p.member(seq).DirID, Action: pool.ActDrainRemove, State: pool.StepPending},
		}}
	if err := p.src.journal.Add(op); err != nil {
		p.t.Fatal(err)
	}
	return op
}

// transfer records the file a drain is moving, and how far it is.
func (p *poolDAV) transfer(op *pool.Op, path string, destSeq int, phase string) {
	p.t.Helper()
	_, err := p.src.journal.Update(op.ID, 2, func(o *pool.Op) error {
		o.Steps[0].Args = map[string]string{}
		if path != "" {
			o.Steps[0].Args = map[string]string{pool.ArgCurrent: path, pool.ArgDest: p.member(destSeq).DirID, pool.ArgPhase: phase, pool.ArgSize: "1"}
		}
		return nil
	})
	if err != nil {
		p.t.Fatal(err)
	}
}

func TestPoolWebDAVWritesDuringADrainAvoidTheDrainingMember(t *testing.T) {
	p := newPoolDAV(t, true, true)
	// Member 1 holds shoot-a and has the most room: without a drain everything new goes there.
	p.setAvail(map[int]int64{1: 80 * testGiB, 2: 50 * testGiB})
	p.put("/raw/shoot-a/before.CR3", "before", 201)
	p.wantOn("shoot-a/before.CR3", 1)

	op := p.drainEntry(1)
	// New files, a sidecar of a file the member holds, a new folder: none lands on member 1.
	for _, path := range []string{"shoot-a/IMG_77.CR3", "shoot-a/IMG_1.JPG", "fresh.bin", "empty/in-empty.bin"} {
		p.put("/raw/"+path, "new:"+path, 201)
		p.wantOn(path, 2)
		p.get("/raw/"+path, "new:"+path)
	}
	p.want("MKCOL", "/raw/shoot-a/sub", nil, 201)
	if p.folderOn(1, "shoot-a/sub") || !p.folderOn(2, "shoot-a/sub") {
		t.Fatal("MKCOL created the folder on the member that is being drained")
	}
	// What the member still holds is read, overwritten, renamed and deleted where it is.
	p.get("/raw/root.txt", "one:root.txt")
	p.put("/raw/root.txt", "root, new version", 204)
	p.wantOn("root.txt", 1)
	p.want("MOVE", "/raw/shoot-a/IMG_10.CR3", dest("/raw/shoot-a/IMG_11.CR3"), 201)
	p.wantOn("shoot-a/IMG_11.CR3", 1)
	p.want("DELETE", "/raw/shoot-a/.hidden", nil, 204)
	p.wantNowhere("shoot-a/.hidden")
	// A COPY writes a new file: it goes elsewhere although its source is on the member.
	p.want("COPY", "/raw/root.txt", dest("/raw/root-copy.txt"), 201)
	p.wantOn("root-copy.txt", 2)
	// Folder operations go on as well.
	p.want("MOVE", "/raw/shoot-b/", dest("/raw/shoot-z/"), 201)
	p.get("/raw/shoot-z/IMG_9.CR3", "two:shoot-b/IMG_9.CR3")

	// The drain is over (cancelled here): the member takes new files again.
	if _, err := p.src.journal.Cancel(op.ID, 3, "", nil); err != nil {
		t.Fatal(err)
	}
	p.put("/raw/shoot-a/after.CR3", "after", 201)
	p.wantOn("shoot-a/after.CR3", 1)
}

func TestPoolWebDAVServesAFileInTransferFromExactlyOneMember(t *testing.T) {
	p := newPoolDAV(t, true, true)
	op := p.drainEntry(1)
	const path = "shoot-a/IMG_1.CR3"

	// The drain has named the file and written its copy to member 2: both members hold it.
	// (The copy gets other bytes here, so the test can tell which member answered.)
	p.transfer(op, path, 2, pool.PhaseCopy)
	p.poolEnv.put(2, path, "the copy on member 2")
	if got := p.holders(path); len(got) != 2 {
		t.Fatalf("holders: %v", got)
	}
	listedOnce := func(when string) {
		t.Helper()
		if n := strings.Count(" "+p.listing("/raw/shoot-a/")+" ", " /raw/shoot-a/IMG_1.CR3 "); n != 1 {
			t.Fatalf("%s: the file is listed %d times: %s", when, n, p.listing("/raw/shoot-a/"))
		}
	}
	// Until the copy is verified, every read is answered by the source.
	p.get("/raw/"+path, "one:"+path)
	listedOnce("while the copy is written")
	if resp, _ := p.c.do("HEAD", "/raw/"+path, nil, ""); resp.StatusCode != 200 || resp.ContentLength != int64(len("one:"+path)) {
		t.Fatalf("HEAD while the copy is written: %d %d", resp.StatusCode, resp.ContentLength)
	}

	// The flip: from this one journal write on, every read is answered by the destination.
	p.transfer(op, path, 2, pool.PhaseDelete)
	p.get("/raw/"+path, "the copy on member 2")
	listedOnce("after the flip")

	// The source is deleted and the journal names no file any more: nothing changes for a reader.
	p.ctl("delete", p.member(1).DirID, path)
	p.get("/raw/"+path, "the copy on member 2")
	p.transfer(op, "", 0, "")
	p.get("/raw/"+path, "the copy on member 2")
	listedOnce("after the move")
	p.wantOn(path, 2)
}
