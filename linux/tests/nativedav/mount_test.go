package nativedav

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"okdisk/tests/testutil"
)

const (
	mountWebDAVBin = "/sbin/mount_webdav"
	diskutilBin    = "/usr/sbin/diskutil"
	umountBin      = "/sbin/umount"
	mountSaveName  = "Mount Save Report.txt"
)

func macosMountSupported() bool {
	if runtime.GOOS != "darwin" || os.Geteuid() == 0 {
		return false
	}
	for _, p := range []string{mountWebDAVBin, umountBin} {
		st, err := os.Stat(p)
		if err != nil || st.IsDir() {
			return false
		}
	}
	return true
}

type mountInfo struct {
	Source  string
	Options []string
}

func mountRecord(node string) (*mountInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/sbin/mount").Output()
	if err != nil {
		return nil, err
	}
	needle := " on " + node + " ("
	for _, line := range strings.Split(string(out), "\n") {
		if idx := strings.Index(line, needle); idx >= 0 && strings.HasSuffix(line, ")") {
			source := line[:idx]
			optStr := line[idx+len(needle) : len(line)-1]
			return &mountInfo{
				Source:  source,
				Options: strings.Split(optStr, ", "),
			}, nil
		}
	}
	return nil, nil
}

func unmountDAV(t *testing.T, node string) {
	t.Helper()
	if st, err := os.Stat(diskutilBin); err == nil && !st.IsDir() {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		cmd := exec.CommandContext(ctx, diskutilBin, "unmount", node)
		out, err := cmd.CombinedOutput()
		cancel()
		rec, _ := mountRecord(node)
		if err == nil || rec == nil {
			return
		}
		t.Logf("diskutil unmount %s: %s", node, strings.TrimSpace(string(out)))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, umountBin, node).CombinedOutput(); err != nil {
		t.Fatalf("umount %s failed: %v (%s)", node, err, strings.TrimSpace(string(out)))
	}
}

func withMountedDAV(t *testing.T, port int, label string, writable bool, fn func(node string)) {
	t.Helper()
	if !macosMountSupported() {
		t.Fatalf("requires unprivileged macOS with mount_webdav and umount")
	}
	if port <= 0 || port > 65535 {
		t.Fatalf("expected loopback fixture port, got %d", port)
	}
	url := fmt.Sprintf("http://%s:%d/", davHost, port)

	// Not inside any recursively cleaned directory. Use only rmdir after the mount
	// table confirms this exact path is not mounted.
	node, err := testutil.RealTempDir("okd-dav-mount-")
	if err != nil {
		t.Fatalf("RealTempDir: %v", err)
	}

	defer func() {
		rec, err := mountRecord(node)
		if err != nil {
			t.Errorf("mountRecord cleanup failed for %s: %v", node, err)
			return
		}
		if rec != nil {
			if rec.Source != url || len(rec.Options) == 0 || rec.Options[0] != "webdav" {
				t.Errorf("refusing to unmount unexpected volume at %s: %+v", node, rec)
				return
			}
			unmountDAV(t, node)
			rec2, _ := mountRecord(node)
			if rec2 != nil {
				t.Errorf("mount still present at %s; leaving it untouched", node)
				return
			}
			t.Logf("UNMOUNTED %s", label)
		}
		if err := os.Remove(node); err != nil {
			t.Errorf("rmdir %s: %v", node, err)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	cmd := exec.CommandContext(ctx, mountWebDAVBin, "-S", "-v", filepath.Base(node),
		"-o", "nodev,nosuid,noexec", url, node)
	out, err := cmd.CombinedOutput()
	cancel()

	rec, rerr := mountRecord(node)
	if rerr != nil {
		t.Fatalf("%s: mountRecord: %v", label, rerr)
	}
	if rec == nil || err != nil {
		t.Fatalf("%s: mount_webdav failed (%v); mounted=%v; %s",
			label, err, rec != nil, strings.TrimSpace(string(out)))
	}
	if rec.Source != url || len(rec.Options) == 0 || rec.Options[0] != "webdav" {
		t.Fatalf("%s: unexpected mount at %s: %+v", label, node, rec)
	}

	isRO := false
	for _, opt := range rec.Options {
		if opt == "read-only" {
			isRO = true
			break
		}
	}
	mode := "read-write"
	if isRO {
		mode = "read-only"
	}
	t.Logf("MOUNTED %s: stock webdav, uid=%d, %s", label, os.Geteuid(), mode)
	if (mode == "read-write") != writable {
		t.Fatalf("%s: unexpected %s mount (want writable=%v)", label, mode, writable)
	}

	fn(node)
}

func runMountHelper(t *testing.T, timeout time.Duration, envVars map[string]string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.v", "-test.run=^TestHelperMountIO$")
	env := os.Environ()
	for k, v := range envVars {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("mount helper failed (%v):\n%s", err, string(out))
	}
	return string(out)
}

// TestHelperMountIO runs inside a bounded child Go test process so the parent
// test never traverses a live WebDAV mount directly.
func TestHelperMountIO(t *testing.T) {
	mode := os.Getenv("OKDISK_DAV_MOUNT_HELPER")
	if mode == "" {
		t.Skip("helper subprocess invoked only by mount tests")
	}

	switch mode {
	case "readonly":
		folder := os.Getenv("OKDISK_MOUNT_FOLDER")
		name := os.Getenv("OKDISK_MOUNT_MEDIA")
		first, err := strconv.ParseInt(os.Getenv("OKDISK_MOUNT_OFFSET"), 10, 64)
		if err != nil {
			t.Fatalf("bad offset: %v", err)
		}
		size, err := strconv.Atoi(os.Getenv("OKDISK_MOUNT_SIZE"))
		if err != nil {
			t.Fatalf("bad size: %v", err)
		}
		wantSHA := os.Getenv("OKDISK_MOUNT_SHA")

		entries, err := os.ReadDir(folder)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", folder, err)
		}
		found := false
		for _, e := range entries {
			if e.Name() == name {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("mounted list is missing media %q", name)
		}
		f, err := os.Open(filepath.Join(folder, name))
		if err != nil {
			t.Fatalf("open media: %v", err)
		}
		defer f.Close()
		if _, err := f.Seek(first, io.SeekStart); err != nil {
			t.Fatalf("seek: %v", err)
		}
		buf := make([]byte, size)
		if _, err := io.ReadFull(f, buf); err != nil {
			t.Fatalf("read: %v", err)
		}
		if got := testutil.SHA256Hex(buf); got != wantSHA {
			t.Fatalf("mounted seek returned wrong bytes: got sha=%s want=%s", got, wantSHA)
		}

	case "writable":
		phase := os.Getenv("OKDISK_MOUNT_PHASE")
		node := os.Getenv("OKDISK_MOUNT_NODE")
		dir := os.Getenv("OKDISK_MOUNT_DIR")
		folder := os.Getenv("OKDISK_MOUNT_FOLDER")
		media := os.Getenv("OKDISK_MOUNT_MEDIA")
		offset, err := strconv.ParseInt(os.Getenv("OKDISK_MOUNT_OFFSET"), 10, 64)
		if err != nil {
			t.Fatalf("bad offset: %v", err)
		}
		spanPath := os.Getenv("OKDISK_MOUNT_SPAN")
		oldPath := os.Getenv("OKDISK_MOUNT_OLD")
		payloadPath := os.Getenv("OKDISK_MOUNT_PAYLOAD")

		base := filepath.Join(node, dir, folder)
		finalPath := filepath.Join(base, mountSaveName)
		tempPath := filepath.Join(base, ".Mount Save Report.tmp")

		expected, err := os.ReadFile(payloadPath)
		if err != nil {
			t.Fatalf("read payload: %v", err)
		}
		wantedSpan, err := os.ReadFile(spanPath)
		if err != nil {
			t.Fatalf("read span: %v", err)
		}
		oldBytes, err := os.ReadFile(oldPath)
		if err != nil {
			t.Fatalf("read old: %v", err)
		}

		volEntries, err := os.ReadDir(node)
		if err != nil {
			t.Fatalf("%s: ReadDir(%s): %v", phase, node, err)
		}
		hasDir := false
		for _, e := range volEntries {
			if e.Name() == dir {
				hasDir = true
				break
			}
		}
		if !hasDir {
			t.Fatalf("%s: missing fixture directory %q", phase, dir)
		}

		baseEntries, err := os.ReadDir(base)
		if err != nil {
			t.Fatalf("%s: ReadDir(%s): %v", phase, base, err)
		}
		names := make(map[string]bool, len(baseEntries))
		for _, e := range baseEntries {
			names[e.Name()] = true
		}
		if !names[media] || !names[mountSaveName] {
			t.Fatalf("%s: missing media or save destination in %v", phase, names)
		}
		if names[filepath.Base(tempPath)] {
			t.Fatalf("%s: temporary save unexpectedly exists", phase)
		}

		mf, err := os.Open(filepath.Join(base, media))
		if err != nil {
			t.Fatalf("%s: open media: %v", phase, err)
		}
		if _, err := mf.Seek(offset, io.SeekStart); err != nil {
			_ = mf.Close()
			t.Fatalf("%s: seek media: %v", phase, err)
		}
		gotSpan := make([]byte, len(wantedSpan))
		if _, err := io.ReadFull(mf, gotSpan); err != nil {
			_ = mf.Close()
			t.Fatalf("%s: read media span: %v", phase, err)
		}
		_ = mf.Close()
		if !bytes.Equal(gotSpan, wantedSpan) {
			t.Fatalf("%s: mounted seek returned wrong bytes", phase)
		}

		if phase == "save" {
			gotOld, err := os.ReadFile(finalPath)
			if err != nil || !bytes.Equal(gotOld, oldBytes) {
				t.Fatalf("wrong original contents: err=%v", err)
			}
			tf, err := os.OpenFile(tempPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				t.Fatalf("create temp sibling: %v", err)
			}
			n, werr := tf.Write(expected)
			cerr := tf.Close()
			if werr != nil || cerr != nil || n != len(expected) {
				t.Fatalf("short mounted write: n=%d/%d werr=%v cerr=%v", n, len(expected), werr, cerr)
			}
			gotTemp, err := os.ReadFile(tempPath)
			if err != nil || !bytes.Equal(gotTemp, expected) {
				t.Fatalf("wrong temp bytes after close: err=%v", err)
			}
			gotFinalStill, err := os.ReadFile(finalPath)
			if err != nil || !bytes.Equal(gotFinalStill, oldBytes) {
				t.Fatalf("temp write changed destination: err=%v", err)
			}
			if err := os.Rename(tempPath, finalPath); err != nil {
				t.Fatalf("rename temp over final: %v", err)
			}
			afterEntries, err := os.ReadDir(base)
			if err != nil {
				t.Fatalf("ReadDir after rename: %v", err)
			}
			for _, e := range afterEntries {
				if e.Name() == filepath.Base(tempPath) {
					t.Fatalf("temporary save remains after rename")
				}
			}
		}

		gotFinal, err := os.ReadFile(finalPath)
		if err != nil || !bytes.Equal(gotFinal, expected) {
			t.Fatalf("%s: wrong saved bytes on mounted readback: err=%v", phase, err)
		}

	case "shared":
		phase := os.Getenv("OKDISK_MOUNT_PHASE")
		node := os.Getenv("OKDISK_MOUNT_NODE")

		volEntries, err := os.ReadDir(node)
		if err != nil {
			t.Fatalf("%s: ReadDir(%s): %v", phase, node, err)
		}
		topNames := map[string]bool{}
		for _, e := range volEntries {
			if strings.HasPrefix(e.Name(), ".okdisk-pool") {
				t.Fatalf("%s: hidden pool member exposed at mount root: %q", phase, e.Name())
			}
			topNames[e.Name()] = true
		}
		if !topNames["raw"] || !topNames["picks"] {
			t.Fatalf("%s: expected raw and picks at mount root, got %v", phase, topNames)
		}

		rawRoot := filepath.Join(node, "raw")
		picksRoot := filepath.Join(node, "picks")
		renamedDir := filepath.Join(rawRoot, "shoot-renamed")
		img01Final := testutil.Blob("shared-img-01-updated", 32*1024+17)
		img03Sidecar := []byte("<xmp>rating=5</xmp>\n")
		img02Data := testutil.Blob("shared-img-02-promoted", 24*1024+9)

		if phase == "write" {
			shootDir := filepath.Join(rawRoot, "shoot-a")
			if err := os.Mkdir(shootDir, 0o755); err != nil {
				t.Fatalf("mkdir shoot-a: %v", err)
			}
			for i := 1; i <= 8; i++ {
				name := fmt.Sprintf("IMG_%02d.CR3", i)
				data := testutil.Blob(fmt.Sprintf("shared-img-%02d", i), 16*1024+i)
				if i == 2 {
					data = img02Data
				}
				if err := os.WriteFile(filepath.Join(shootDir, name), data, 0o600); err != nil {
					t.Fatalf("write %s: %v", name, err)
				}
			}
			if err := os.WriteFile(filepath.Join(shootDir, "IMG_03.xmp"), img03Sidecar, 0o600); err != nil {
				t.Fatalf("write IMG_03.xmp: %v", err)
			}

			// Atomic temp-file + rename overwrite (macOS document-save pattern; may cross members).
			tmpPath := filepath.Join(shootDir, ".IMG_01.CR3.tmp")
			if err := os.WriteFile(tmpPath, img01Final, 0o600); err != nil {
				t.Fatalf("write temp sibling: %v", err)
			}
			if err := os.Rename(tmpPath, filepath.Join(shootDir, "IMG_01.CR3")); err != nil {
				t.Fatalf("rename temp over IMG_01.CR3: %v", err)
			}

			// Folder spanning both disks: create and recursively delete.
			delDir := filepath.Join(rawRoot, "to-delete")
			if err := os.Mkdir(delDir, 0o755); err != nil {
				t.Fatalf("mkdir to-delete: %v", err)
			}
			for i := 1; i <= 6; i++ {
				p := filepath.Join(delDir, fmt.Sprintf("drop_%02d.bin", i))
				if err := os.WriteFile(p, testutil.Blob(fmt.Sprintf("drop-%02d", i), 4096+i), 0o600); err != nil {
					t.Fatalf("write %s: %v", p, err)
				}
			}
			if err := os.RemoveAll(delDir); err != nil {
				t.Fatalf("RemoveAll to-delete: %v", err)
			}

			// Rename folder spanning both disks.
			if err := os.Rename(shootDir, renamedDir); err != nil {
				t.Fatalf("rename shoot-a -> shoot-renamed: %v", err)
			}

			// Promote a file from shared directory into replicated directory.
			if err := os.Rename(filepath.Join(renamedDir, "IMG_02.CR3"), filepath.Join(picksRoot, "IMG_02.CR3")); err != nil {
				t.Fatalf("promote IMG_02.CR3 to picks: %v", err)
			}

			// Promote a folder spanning both disks from shared directory into replicated directory.
			promDir := filepath.Join(rawRoot, "promote-dir")
			if err := os.Mkdir(promDir, 0o755); err != nil {
				t.Fatalf("mkdir promote-dir: %v", err)
			}
			for i := 1; i <= 6; i++ {
				p := filepath.Join(promDir, fmt.Sprintf("pick_%02d.CR3", i))
				if err := os.WriteFile(p, testutil.Blob(fmt.Sprintf("pick-%02d", i), 8192+i), 0o600); err != nil {
					t.Fatalf("write %s: %v", p, err)
				}
			}
			if err := os.Rename(promDir, filepath.Join(picksRoot, "promote-dir")); err != nil {
				t.Fatalf("promote folder promote-dir to picks: %v", err)
			}
		}

		if phase == "degraded" {
			onlineRel := os.Getenv("OKDISK_MOUNT_ONLINE_FILE")
			onlineData := testutil.Blob(os.Getenv("OKDISK_MOUNT_ONLINE_SEED"), mustInt(t, os.Getenv("OKDISK_MOUNT_ONLINE_LEN")))
			gotOnline, err := os.ReadFile(filepath.Join(rawRoot, onlineRel))
			if err != nil || !bytes.Equal(gotOnline, onlineData) {
				t.Fatalf("degraded read of %s failed: err=%v match=%v", onlineRel, err, bytes.Equal(gotOnline, onlineData))
			}
			degradedNew := []byte("written while member 2 was offline\n")
			if err := os.WriteFile(filepath.Join(rawRoot, "degraded-new.txt"), degradedNew, 0o600); err != nil {
				t.Fatalf("degraded write failed: %v", err)
			}
			gotNew, err := os.ReadFile(filepath.Join(rawRoot, "degraded-new.txt"))
			if err != nil || !bytes.Equal(gotNew, degradedNew) {
				t.Fatalf("degraded readback of new file failed: err=%v", err)
			}
			return
		}

		got01, err := os.ReadFile(filepath.Join(renamedDir, "IMG_01.CR3"))
		if err != nil || !bytes.Equal(got01, img01Final) {
			t.Fatalf("%s: read IMG_01.CR3: err=%v match=%v", phase, err, bytes.Equal(got01, img01Final))
		}
		gotXMP, err := os.ReadFile(filepath.Join(renamedDir, "IMG_03.xmp"))
		if err != nil || !bytes.Equal(gotXMP, img03Sidecar) {
			t.Fatalf("%s: read IMG_03.xmp: err=%v match=%v", phase, err, bytes.Equal(gotXMP, img03Sidecar))
		}
		gotPromoted, err := os.ReadFile(filepath.Join(picksRoot, "IMG_02.CR3"))
		if err != nil || !bytes.Equal(gotPromoted, img02Data) {
			t.Fatalf("%s: read promoted picks/IMG_02.CR3: err=%v match=%v", phase, err, bytes.Equal(gotPromoted, img02Data))
		}
		for i := 1; i <= 6; i++ {
			want := testutil.Blob(fmt.Sprintf("pick-%02d", i), 8192+i)
			got, err := os.ReadFile(filepath.Join(picksRoot, "promote-dir", fmt.Sprintf("pick_%02d.CR3", i)))
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("%s: read promoted picks/promote-dir/pick_%02d.CR3: err=%v match=%v", phase, i, err, bytes.Equal(got, want))
			}
		}
		if _, err := os.Stat(filepath.Join(renamedDir, "IMG_02.CR3")); !os.IsNotExist(err) {
			t.Fatalf("%s: promoted source still exists in raw: err=%v", phase, err)
		}
		if _, err := os.Stat(filepath.Join(rawRoot, "promote-dir")); !os.IsNotExist(err) {
			t.Fatalf("%s: promoted folder still exists in raw: err=%v", phase, err)
		}
		if _, err := os.Stat(filepath.Join(rawRoot, "to-delete")); !os.IsNotExist(err) {
			t.Fatalf("%s: deleted folder still exists in raw: err=%v", phase, err)
		}
		if phase == "remount" {
			gotNew, err := os.ReadFile(filepath.Join(rawRoot, "degraded-new.txt"))
			if err != nil || string(gotNew) != "written while member 2 was offline\n" {
				t.Fatalf("remount readback of degraded-new.txt failed: err=%v got=%q", err, string(gotNew))
			}
		}

	default:
		t.Fatalf("unknown OKDISK_DAV_MOUNT_HELPER=%q", mode)
	}
}

func requireMacOSMountOptIn(t *testing.T) {
	t.Helper()
	if os.Getenv("OKDISK_DAV_MACOS_MOUNT") != "1" {
		t.Skip("macOS mount test is opt-in via OKDISK_DAV_MACOS_MOUNT=1")
	}
	if !macosMountSupported() {
		t.Skip("requires unprivileged macOS with /sbin/mount_webdav and /sbin/umount")
	}
}

func TestMacOSMountReadOnly(t *testing.T) {
	requireMacOSMountOptIn(t)
	fixture := newDAVFixture(t, 16, davMediaMiB())
	srv := startDAVServer(t, fixture.Root, fixture.State, davServerOpts{Label: "native-ro-mount"})
	span := fixture.span(crossStart, crossEnd)

	withMountedDAV(t, srv.Port, "native", false, func(node string) {
		runMountHelper(t, 35*time.Second, map[string]string{
			"OKDISK_DAV_MOUNT_HELPER": "readonly",
			"OKDISK_MOUNT_FOLDER":     filepath.Join(node, fixtureDir, fixtureFolder),
			"OKDISK_MOUNT_MEDIA":      fixtureMedia,
			"OKDISK_MOUNT_OFFSET":     strconv.FormatInt(crossStart, 10),
			"OKDISK_MOUNT_SIZE":       strconv.Itoa(len(span)),
			"OKDISK_MOUNT_SHA":        testutil.SHA256Hex(span),
		})
	})
}

func TestMacOSMountWritable(t *testing.T) {
	requireMacOSMountOptIn(t)
	fixture := newDAVFixture(t, 16, davMediaMiB())

	originalPath := filepath.Join(fixture.Root, "original.src")
	payloadPath := filepath.Join(fixture.Root, "save.src")
	spanPath := filepath.Join(fixture.Root, "span.src")

	if err := os.WriteFile(originalPath, []byte("previous document\n"), 0o600); err != nil {
		t.Fatalf("write original.src: %v", err)
	}
	expected := testutil.Blob("OKDisk scratch mounted save", mib+8193)
	if err := os.WriteFile(payloadPath, expected, 0o600); err != nil {
		t.Fatalf("write save.src: %v", err)
	}
	if err := os.WriteFile(spanPath, fixture.span(crossStart, crossEnd), 0o600); err != nil {
		t.Fatalf("write span.src: %v", err)
	}

	destination := fixtureFolder + "/" + mountSaveName
	fixture.core("put", fixture.DirID, destination, originalPath)

	for _, phase := range []string{"save", "remount"} {
		label := "native-" + phase
		srv := startDAVServer(t, fixture.Root, fixture.State, davServerOpts{
			Label:    label,
			Writable: true,
		})
		withMountedDAV(t, srv.Port, label, true, func(node string) {
			runMountHelper(t, 90*time.Second, map[string]string{
				"OKDISK_DAV_MOUNT_HELPER": "writable",
				"OKDISK_MOUNT_PHASE":      phase,
				"OKDISK_MOUNT_NODE":       node,
				"OKDISK_MOUNT_DIR":        fixtureDir,
				"OKDISK_MOUNT_FOLDER":     fixtureFolder,
				"OKDISK_MOUNT_MEDIA":      fixtureMedia,
				"OKDISK_MOUNT_OFFSET":     strconv.FormatInt(crossStart, 10),
				"OKDISK_MOUNT_SPAN":       spanPath,
				"OKDISK_MOUNT_OLD":        originalPath,
				"OKDISK_MOUNT_PAYLOAD":    payloadPath,
			})
		})
		srv.Stop()
	}

	recoveredPath := filepath.Join(fixture.Root, "recovered.src")
	fixture.core("get", fixture.DirID, destination, recoveredPath)
	recovered, err := os.ReadFile(recoveredPath)
	if err != nil || !bytes.Equal(recovered, expected) {
		t.Fatalf("core readback did not match the mounted save: err=%v", err)
	}
	sha := testutil.SHA256Hex(expected)
	for i := 0; i < 2; i++ {
		replica := filepath.Join(fixture.Root, fmt.Sprintf("replica-%d", i), "objects", sha[:2], sha)
		got, err := os.ReadFile(replica)
		if err != nil || !bytes.Equal(got, expected) {
			t.Fatalf("saved object mismatch on replica %d: err=%v", i, err)
		}
	}
}

func mustInt(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatalf("atoi(%q): %v", s, err)
	}
	return n
}

func TestMacOSMountSharedDirectory(t *testing.T) {
	requireMacOSMountOptIn(t)
	h := newPoolHarness(t)

	st, created := h.admin("POST", "/api/dirs", map[string]any{"name": "picks", "replicas": 2})
	if st != 200 {
		t.Fatalf("create picks dir: %d %v", st, created)
	}
	picksID := testutil.Str(created, "id")

	withMountedDAV(t, h.sharePort, "pool-write", true, func(node string) {
		runMountHelper(t, 90*time.Second, map[string]string{
			"OKDISK_DAV_MOUNT_HELPER": "shared",
			"OKDISK_MOUNT_PHASE":      "write",
			"OKDISK_MOUNT_NODE":       node,
		})
	})

	// Verify distribution across both members and stem co-location.
	seenMembers := map[int]int{}
	onlineRel := ""
	onlineSeed := ""
	onlineLen := 0
	for i := 1; i <= 8; i++ {
		if i == 2 {
			continue // promoted to picks
		}
		rel := fmt.Sprintf("shoot-renamed/IMG_%02d.CR3", i)
		seq := h.holder(rel)
		seenMembers[seq]++
		if seq == 1 && i != 1 && onlineRel == "" {
			onlineRel = rel
			onlineSeed = fmt.Sprintf("shared-img-%02d", i)
			onlineLen = 16*1024 + i
		}
	}
	if seenMembers[1] == 0 || seenMembers[2] == 0 {
		t.Fatalf("expected files spread across both members, got counts=%v", seenMembers)
	}
	if onlineRel == "" {
		onlineRel = "shoot-renamed/IMG_01.CR3"
		onlineSeed = "shared-img-01-updated"
		onlineLen = 32*1024 + 17
	}
	if h.holder("shoot-renamed/IMG_03.CR3") != h.holder("shoot-renamed/IMG_03.xmp") {
		t.Fatalf("stem siblings landed on different members: raw=%d xmp=%d",
			h.holder("shoot-renamed/IMG_03.CR3"), h.holder("shoot-renamed/IMG_03.xmp"))
	}

	// Verify promoted file and folder are stored on both replicas of picks.
	img02Data := testutil.Blob("shared-img-02-promoted", 24*1024+9)
	img02SHA := testutil.SHA256Hex(img02Data)
	outPath := filepath.Join(h.env.Root, "promoted.bin")
	h.env.OK("get", picksID, "IMG_02.CR3", outPath)
	got, err := os.ReadFile(outPath)
	if err != nil || !bytes.Equal(got, img02Data) {
		t.Fatalf("core readback of promoted file failed: err=%v", err)
	}
	for seq := 1; seq <= 2; seq++ {
		obj := filepath.Join(h.stores[seq], "objects", img02SHA[:2], img02SHA)
		if _, err := os.Stat(obj); err != nil {
			t.Fatalf("promoted object missing on store %d: %v", seq, err)
		}
	}
	for i := 1; i <= 6; i++ {
		want := testutil.Blob(fmt.Sprintf("pick-%02d", i), 8192+i)
		sha := testutil.SHA256Hex(want)
		for seq := 1; seq <= 2; seq++ {
			obj := filepath.Join(h.stores[seq], "objects", sha[:2], sha)
			if _, err := os.Stat(obj); err != nil {
				t.Fatalf("promoted folder object pick_%02d missing on store %d: %v", i, seq, err)
			}
		}
	}

	// Degraded pool: hide member 2, mount, verify online-member read and new write succeed.
	away := h.stores[2] + ".away"
	if err := os.Rename(h.stores[2], away); err != nil {
		t.Fatalf("hide store 2: %v", err)
	}
	t.Cleanup(func() {
		if _, err := os.Stat(away); err == nil {
			_ = os.Rename(away, h.stores[2])
		}
	})
	withMountedDAV(t, h.sharePort, "pool-degraded", true, func(node string) {
		runMountHelper(t, 60*time.Second, map[string]string{
			"OKDISK_DAV_MOUNT_HELPER":  "shared",
			"OKDISK_MOUNT_PHASE":       "degraded",
			"OKDISK_MOUNT_NODE":        node,
			"OKDISK_MOUNT_ONLINE_FILE": onlineRel,
			"OKDISK_MOUNT_ONLINE_SEED": onlineSeed,
			"OKDISK_MOUNT_ONLINE_LEN":  strconv.Itoa(onlineLen),
		})
	})
	if err := os.Rename(away, h.stores[2]); err != nil {
		t.Fatalf("restore store 2: %v", err)
	}

	// Restart daemon and remount to confirm durability across restarts.
	h.stop()
	h.start()
	if !testutil.WaitFor(15*time.Second, func() bool { return testutil.Connectable(h.sharePort) }) {
		t.Fatalf("share port did not come back after restart")
	}
	withMountedDAV(t, h.sharePort, "pool-remount", true, func(node string) {
		runMountHelper(t, 60*time.Second, map[string]string{
			"OKDISK_DAV_MOUNT_HELPER": "shared",
			"OKDISK_MOUNT_PHASE":      "remount",
			"OKDISK_MOUNT_NODE":       node,
		})
	})
}
