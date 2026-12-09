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
