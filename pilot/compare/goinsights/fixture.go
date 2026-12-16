package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Same checks as pilot/insights/main.c (check_fixture): the Go baseline serves only a pilot
// fixture made by pilot/fixture.sh, never an arbitrary okdiskctl state.
const (
	fixtureMarker = "/.okdisk-insights-pilot"
	fixtureMagic  = "okdisk-insights-pilot-fixture 1\n"
)

type fixture struct {
	root, state, marker string
	rootID, stateID     [2]uint64 // dev, ino recorded by the first check
	checked             bool
}

func newFixture(root string) *fixture {
	return &fixture{root: root, state: root + "/state", marker: root + fixtureMarker}
}

// canonicalNoFollow: absolute, "/"-separated names with no "", "." or ".." component and no
// trailing "/", and every prefix is a real directory (lstat), so no symlink is ever followed.
func canonicalNoFollow(p string) error {
	if len(p) < 2 || p[0] != '/' {
		return errors.New("not an absolute path")
	}
	for _, name := range strings.Split(p[1:], "/") {
		if name == "" || name == "." || name == ".." {
			return errors.New("not a canonical path")
		}
	}
	for i := 1; i <= len(p); i++ {
		if i < len(p) && p[i] != '/' {
			continue
		}
		var st syscall.Stat_t
		if err := syscall.Lstat(p[:i], &st); err != nil || st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
			return fmt.Errorf("%s is not a directory (or is a symlink)", p[:i])
		}
	}
	return nil
}

// privateDir: a real directory owned by this user and not group/other writable.
func privateDir(p string) ([2]uint64, error) {
	var st syscall.Stat_t
	if err := syscall.Lstat(p, &st); err != nil {
		return [2]uint64{}, err
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFDIR || int(st.Uid) != os.Geteuid() || st.Mode&0o022 != 0 {
		return [2]uint64{}, errors.New("not a private directory owned by this user")
	}
	return [2]uint64{uint64(st.Dev), uint64(st.Ino)}, nil
}

// check validates the fixture. The first call records the identity of ROOT and ROOT/state;
// later calls (one per /api/insights request, as in the C pilot) require the same directories.
func (f *fixture) check() error {
	if err := canonicalNoFollow(f.root); err != nil {
		return fmt.Errorf("fixture root %s: %v", f.root, err)
	}
	rid, err := privateDir(f.root)
	if err != nil {
		return fmt.Errorf("fixture root %s: %v", f.root, err)
	}
	sid, err := privateDir(f.state)
	if err != nil {
		return fmt.Errorf("fixture state %s: %v", f.state, err)
	}
	fd, err := syscall.Open(f.marker, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("not a pilot fixture (missing marker): %s", f.marker)
	}
	var st syscall.Stat_t
	buf := make([]byte, len(fixtureMagic)+1)
	n := -1
	if syscall.Fstat(fd, &st) == nil && st.Mode&syscall.S_IFMT == syscall.S_IFREG && st.Size == int64(len(fixtureMagic)) {
		n, _ = syscall.Read(fd, buf)
	}
	syscall.Close(fd)
	if n != len(fixtureMagic) || !bytes.Equal(buf[:n], []byte(fixtureMagic)) {
		return fmt.Errorf("not a pilot fixture (bad marker): %s", f.marker)
	}
	if !f.checked {
		f.rootID, f.stateID, f.checked = rid, sid, true
	} else if rid != f.rootID || sid != f.stateID {
		return fmt.Errorf("fixture was replaced after startup: %s", f.root)
	}
	return nil
}

// isWithin reports whether p is dir or below it (both already absolute and clean).
func isWithin(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, dir+"/")
}

// realParent resolves the parent of p (p itself need not exist) so overlap checks see through
// symlinks in the service-dir path.
func realParent(p string) (string, error) {
	parent, err := filepath.EvalSymlinks(filepath.Dir(p))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(p)), nil
}
