package server

import (
	"errors"
	"io/fs"
	"path/filepath"
	"syscall"
)

// A pilot fixture (pilot/fixture.sh) is a disposable root with a catalog, stores and a marker. The
// daemon serves one with `--fixture ROOT`: everything it keeps lies below ROOT, stores outside
// ROOT/stores are refused, and the admin site, /v1, WebDAV (/dav) and the direct API share one
// loopback port. Tests and the bundled demo use it; it never touches real data.

const (
	fixtureMarker     = ".okdisk-insights-pilot"
	fixtureMarkerLine = "okdisk-insights-pilot-fixture 1\n"

	// fixtureWritable is the opt-in for changes through /v1, WebDAV and the direct API of a fixture.
	fixtureWritable     = ".okdisk-dav-writable"
	fixtureWritableLine = "okdisk-dav-writable-fixture 1\n"
)

// OpenFixture checks and locks a fixture. Nothing is created in a directory that is not one.
func OpenFixture(cli *Cli, root string) (*Layout, error) {
	l := &Layout{
		Fixture: root,
		State:   filepath.Join(root, "state"),
		Service: filepath.Join(root, "service"),
		Work:    filepath.Join(root, "native"),
	}
	c := *cli
	c.State = l.State
	if err := l.openFixture(&c); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

func (l *Layout) openFixture(cli *Cli) error {
	if err := l.checkFixture(); err != nil {
		return err
	}
	if !canonicalDir(l.storesRoot()) {
		return setupErrorf("no stores directory: %s", l.storesRoot())
	}
	if err := fixtureDir(l.Work); err != nil {
		return setupErrorf("cannot use the daemon directory: %s", l.Work)
	}
	if err := l.checkFixture(); err != nil {
		return err
	}
	f, err := lockFile(filepath.Join(l.Work, "daemon.lock"), true, "another daemon is already serving this fixture: "+l.Fixture)
	if err != nil {
		return err
	}
	l.locks = append(l.locks, f)
	// The files of shared directories live in ROOT/service, as in the service directory of a normal
	// start: hold that directory's own lock too.
	if err := fixtureDir(l.Service); err != nil {
		return setupErrorf("cannot use the service directory: %s", l.Service)
	}
	if f, err = lockFile(filepath.Join(l.Service, "service.lock"), true,
		"another okdiskd is using the service directory: "+l.Service); err != nil {
		return err
	}
	l.locks = append(l.locks, f)
	if why, err := l.CheckCatalog(cli); err != nil {
		return err
	} else if why != "" {
		return &SetupError{Msg: why}
	}
	return l.prepareWork(false)
}

// fixtureDir makes p (0700) or accepts a directory of this user that others cannot write to.
func fixtureDir(p string) error {
	if err := syscall.Mkdir(p, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if _, ok := notWritableByOthers(p); !ok {
		return syscall.ENOTDIR
	}
	return nil
}

func notWritableByOthers(p string) (*syscall.Stat_t, bool) {
	st, ok := ownedDir(p)
	return st, ok && perm(st)&0o022 == 0
}

// checkFixture is Layout.Check for a fixture.
func (l *Layout) checkFixture() error {
	if !canonicalDir(l.Fixture) {
		return setupErrorf("fixture root is not a canonical path without symlinks: %s", l.Fixture)
	}
	root, ok := notWritableByOthers(l.Fixture)
	if !ok {
		return setupErrorf("fixture root is not a private directory owned by this user: %s", l.Fixture)
	}
	state, ok := notWritableByOthers(l.State)
	if !ok {
		return setupErrorf("fixture state is not a private directory owned by this user: %s", l.State)
	}
	opened := len(l.locks) > 0
	var work fileID
	if opened {
		st, ok := notWritableByOthers(l.Work)
		if !ok {
			return setupErrorf("daemon directory is not a private directory owned by this user: %s", l.Work)
		}
		work = statID(st)
	}
	marker := filepath.Join(l.Fixture, fixtureMarker)
	if _, err := lstat(marker); err != nil {
		return setupErrorf("not a pilot fixture (missing marker): %s", marker)
	}
	if !fileIs(marker, fixtureMarkerLine, true) {
		return setupErrorf("not a pilot fixture (bad marker): %s", marker)
	}
	for _, id := range []struct {
		seen *fileID
		now  fileID
		set  bool
	}{{&l.rootID, statID(root), true}, {&l.stateID, statID(state), true}, {&l.workID, work, opened}} {
		if !id.set {
			continue
		}
		if *id.seen == (fileID{}) {
			*id.seen = id.now
		} else if *id.seen != id.now {
			return setupErrorf("fixture was replaced after startup: %s", l.Fixture)
		}
	}
	return nil
}

// WritesAllowed reports whether changes through /v1, WebDAV and the direct API are allowed. A
// normal daemon leaves that to its listener and share settings; a fixture needs its opt-in file,
// looked at for every request.
func (l *Layout) WritesAllowed() bool {
	if l.Fixture == "" {
		return true
	}
	return l.checkFixture() == nil && fileIs(filepath.Join(l.Fixture, fixtureWritable), fixtureWritableLine, false)
}
