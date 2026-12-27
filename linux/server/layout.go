package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"okdisk/bridge"
	"okdisk/pool"
)

// The directories a daemon serves, and the checks before it writes into them.
//
// A daemon has a state directory (the catalog, owned by okdiskctl) and a private service directory
// (settings, job history, the files of shared directories, recovery candidates, staging). Before
// the first write everything in the service directory is looked at: the marker, the lock, every
// name in it, and that service.json, jobs.json and the pool files are ones this daemon can keep as
// they are. Then the catalog is read and every store path it lists is checked. A directory that
// fails any of this is refused with nothing changed (exit status 2).
//
// OpenLayout opens the directories of a normal start. With mayCreate a missing, empty or half made
// service directory gets the fresh layout first, and a missing state directory is created; without
// it (--existing) nothing is ever created. OpenFixture (fixture.go) opens a pilot fixture instead.

const (
	// ServiceMarker names the file that marks a service directory.
	ServiceMarker     = ".okdisk-service"
	serviceMarkerLine = "okdiskd service directory\n"

	// runMarker marks a staging directory tmp/run.XXXXXX as made by this daemon. The name predates
	// the Go daemon; keeping it lets either daemon clean up after a crash of the other.
	runMarker     = ".okdisk-native-run"
	runMarkerLine = "okdisk-native staging run\n"

	configFileMax = 1 << 20
	jobsFileMax   = 256 << 20
	poolFileMax   = 64 << 20
)

// SetupError is a refused start: the reason, in words for the operator.
type SetupError struct {
	Msg string
}

func (e *SetupError) Error() string { return e.Msg }

func setupErrorf(format string, args ...any) error {
	return &SetupError{Msg: fmt.Sprintf(format, args...)}
}

// fileID identifies a directory, so that one that is swapped while the daemon runs is noticed.
type fileID struct {
	dev, ino uint64
}

func statID(st *syscall.Stat_t) fileID { return fileID{uint64(st.Dev), uint64(st.Ino)} }

// Layout is an opened and locked set of directories.
type Layout struct {
	State   string // canonical state directory
	Service string // service directory: service.json and the files of shared directories
	Work    string // jobs.json, candidates/ and tmp/ (the service directory, or ROOT/native of a fixture)
	RunTmp  string // this run's staging directory, tmp/run.XXXXXX

	// Fixture is the root of a pilot fixture, or "".
	Fixture string
	// Created says that this start made the service directory's fresh layout.
	Created bool

	stateID, serviceID, rootID, workID fileID
	statePending                       bool // the state directory is made after every check passed

	locks  []*os.File
	runTop *os.File
}

// CandidatesDir holds the recovery candidates.
func (l *Layout) CandidatesDir() string { return filepath.Join(l.Work, "candidates") }

// UploadDir, DownloadDir and DavDir are the staging directories of this run.
func (l *Layout) UploadDir() string   { return filepath.Join(l.RunTmp, "files", "uploads") }
func (l *Layout) DownloadDir() string { return filepath.Join(l.RunTmp, "files", "downloads") }
func (l *Layout) DavDir() string      { return filepath.Join(l.RunTmp, "dav") }

// storesRoot is where a fixture's stores live.
func (l *Layout) storesRoot() string { return filepath.Join(l.Fixture, "stores") }

// ---------------- opening ----------------

// OpenLayout checks, locks and prepares the directories of a daemon start (see the top of the
// file). cli runs okdiskctl on the given state directory.
func OpenLayout(cli *Cli, stateArg, serviceArg string, mayCreate bool) (*Layout, error) {
	state, stateMissing, err := resolveDir(stateArg, mayCreate)
	if err != nil {
		return nil, setupErrorf("refusing --state %s: %s%s", stateArg, errText(err), missingHint(mayCreate))
	}
	service, _, err := resolveDir(serviceArg, mayCreate)
	if err != nil {
		if mayCreate {
			return nil, setupErrorf("refusing --service-dir %s: %s%s", serviceArg, errText(err), missingHint(true))
		}
		return nil, setupErrorf("refusing --service-dir %s: %s (--existing only opens a service directory "+
			"that is already there; it creates none)", serviceArg, errText(err))
	}
	if pathsOverlap(state, service) {
		return nil, setupErrorf("--service-dir and --state must not contain one another (state=%s, service-dir=%s)", state, service)
	}
	l := &Layout{State: state, Service: service, Work: service, statePending: stateMissing}
	c := *cli
	c.State = state
	if err := l.open(&c, mayCreate); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

func missingHint(mayCreate bool) string {
	if mayCreate {
		return " (only its last element may be missing)"
	}
	return ""
}

// errText is the bare reason of a path error.
func errText(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}

func (l *Layout) open(cli *Cli, mayCreate bool) error {
	if mayCreate {
		if err := l.initService(cli); err != nil {
			return err
		}
	}
	if err := l.Check(); err != nil {
		return err
	}
	if err := l.scanService(); err != nil {
		return err
	}
	if len(l.locks) == 0 {
		// The lock of an existing service directory is never created here: one that was made by this
		// daemon always has it.
		f, err := lockService(l.Service, false)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return setupErrorf("cannot open okdiskd's lock %s: %s", filepath.Join(l.Service, "service.lock"), errText(err))
			}
			return err
		}
		l.locks = append(l.locks, f)
	}
	// Under the lock nothing else writes here: read it all again before deciding.
	if err := l.scanService(); err != nil {
		return err
	}
	if err := l.checkConfigFile(); err != nil {
		return err
	}
	if err := l.checkJobsFile(); err != nil {
		return err
	}
	if !mayCreate {
		if err := l.checkPoolFiles(); err != nil {
			return err
		}
		if err := l.checkPoolsUsable(); err != nil {
			return err
		}
	}
	if why, err := l.CheckCatalog(cli); err != nil {
		return err
	} else if why != "" {
		return &SetupError{Msg: why}
	}
	if err := l.Check(); err != nil {
		return err
	}
	// Everything was accepted: the first writes.
	if l.statePending {
		if err := os.Mkdir(l.State, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return setupErrorf("cannot create the state directory %s: %s", l.State, errText(err))
		}
		l.statePending = false
		if err := l.Check(); err != nil {
			return err
		}
	}
	return l.prepareWork(true)
}

// prepareWork makes candidates/ and tmp/ when they are missing, removes what an earlier run of the
// daemon left in tmp/ after a crash, and makes this run's staging directory. The caller holds the
// lock.
func (l *Layout) prepareWork(marked bool) error {
	tmp := filepath.Join(l.Work, "tmp")
	for _, d := range []string{l.CandidatesDir(), tmp} {
		if err := privateDir(d); err != nil {
			return setupErrorf("cannot use %s (a private directory owned by this user): %s", d, errText(err))
		}
	}
	if marked {
		cleanStaleRuns(tmp)
	}
	run, err := makeRunDir(tmp)
	if err != nil {
		return setupErrorf("cannot create a staging directory in %s: %s", tmp, errText(err))
	}
	if marked {
		if err := os.WriteFile(filepath.Join(run, runMarker), []byte(runMarkerLine), 0o600); err != nil {
			_ = os.Remove(filepath.Join(run, runMarker))
			_ = os.Remove(run)
			return setupErrorf("cannot mark staging directory %s: %s", run, errText(err))
		}
	}
	l.RunTmp = run
	for _, d := range []string{l.UploadDir(), l.DownloadDir(), l.DavDir(), filepath.Join(run, "pool")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return setupErrorf("cannot create a staging directory in %s: %s", run, errText(err))
		}
	}
	return nil
}

// Close removes this run's staging directory, if nothing was left in it, and releases the locks.
// Files a failure left behind stay for a look; the next start removes them.
func (l *Layout) Close() {
	if l.RunTmp != "" {
		for _, d := range []string{l.UploadDir(), l.DownloadDir(), filepath.Join(l.RunTmp, "files"), l.DavDir(), filepath.Join(l.RunTmp, "pool")} {
			_ = os.Remove(d)
		}
		if entries, err := os.ReadDir(l.RunTmp); err == nil && len(entries) == 1 && entries[0].Name() == runMarker {
			if fileIs(filepath.Join(l.RunTmp, runMarker), runMarkerLine, true) {
				_ = os.Remove(filepath.Join(l.RunTmp, runMarker))
			}
		}
		_ = os.Remove(l.RunTmp)
		l.RunTmp = ""
	}
	for i := len(l.locks) - 1; i >= 0; i-- {
		_ = l.locks[i].Close()
	}
	l.locks = nil
}

// ---------------- paths ----------------

// resolveDir returns the canonical path of p. With mayBeMissing its last element may be missing;
// the canonical path of its parent is then used and missing is true.
func resolveDir(p string, mayBeMissing bool) (real string, missing bool, err error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", false, err
	}
	real, err = filepath.EvalSymlinks(abs)
	if err == nil {
		return real, false, nil
	}
	if !mayBeMissing || !errors.Is(err, fs.ErrNotExist) {
		return "", false, err
	}
	if _, lerr := os.Lstat(abs); lerr == nil {
		return "", false, err // a dangling symlink is not a missing directory
	}
	parent, perr := filepath.EvalSymlinks(filepath.Dir(abs))
	if perr != nil {
		return "", false, perr
	}
	if st, serr := os.Stat(parent); serr != nil || !st.IsDir() {
		return "", false, syscall.ENOTDIR
	}
	return filepath.Join(parent, filepath.Base(abs)), true, nil
}

func lstat(p string) (*syscall.Stat_t, error) {
	var st syscall.Stat_t
	if err := syscall.Lstat(p, &st); err != nil {
		return nil, &fs.PathError{Op: "lstat", Path: p, Err: err}
	}
	return &st, nil
}

func isDir(st *syscall.Stat_t) bool     { return uint32(st.Mode)&syscall.S_IFMT == syscall.S_IFDIR }
func isRegular(st *syscall.Stat_t) bool { return uint32(st.Mode)&syscall.S_IFMT == syscall.S_IFREG }
func perm(st *syscall.Stat_t) uint32    { return uint32(st.Mode) & 0o777 }
func owned(st *syscall.Stat_t) bool     { return int(st.Uid) == os.Geteuid() }

// ownedDir returns the identity of a real directory (no symlink) of this user.
func ownedDir(p string) (*syscall.Stat_t, bool) {
	st, err := lstat(p)
	if err != nil || !isDir(st) || !owned(st) {
		return nil, false
	}
	return st, true
}

// privateDir makes p (0700), or accepts a directory of this user that nobody else can use.
func privateDir(p string) error {
	if err := os.Mkdir(p, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	st, ok := ownedDir(p)
	if !ok || perm(st)&0o077 != 0 {
		return syscall.ENOTDIR
	}
	return nil
}

// canonicalDir reports whether p is an absolute path in its shortest form whose every element is a
// real directory (no symlink).
func canonicalDir(p string) bool {
	ok, missing := realElements(p)
	return ok && !missing
}

// realElements walks a canonical absolute path. ok is false when p is not canonical or an element
// that exists is not a real directory; missing says that a tail of it does not exist.
func realElements(p string) (ok, missing bool) {
	if len(p) < 2 || p[0] != '/' || filepath.Clean(p) != p || strings.IndexByte(p, 0) >= 0 {
		return false, false
	}
	for i := 1; i <= len(p); i++ {
		if i < len(p) && p[i] != '/' {
			continue
		}
		st, err := lstat(p[:i])
		if errors.Is(err, fs.ErrNotExist) {
			return true, true
		}
		if err != nil || !isDir(st) {
			return false, false
		}
	}
	return true, false
}

// ---------------- the marker and the lock ----------------

// openOwned opens a regular file of this user without following a symlink.
func openOwned(p string) (*os.File, *syscall.Stat_t, error) {
	fd, err := syscall.Open(p, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, &fs.PathError{Op: "open", Path: p, Err: err}
	}
	f := os.NewFile(uintptr(fd), p)
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		_ = f.Close()
		return nil, nil, &fs.PathError{Op: "stat", Path: p, Err: err}
	}
	if !isRegular(&st) || !owned(&st) {
		_ = f.Close()
		return nil, nil, setupErrorf("%s is not a regular file owned by this user", p)
	}
	return f, &st, nil
}

// fileIs reports whether p is a regular file of this user with exactly this content.
func fileIs(p, content string, mayBeWritableByOthers bool) bool {
	f, st, err := openOwned(p)
	if err != nil {
		return false
	}
	defer f.Close()
	if st.Size != int64(len(content)) || (!mayBeWritableByOthers && perm(st)&0o022 != 0) {
		return false
	}
	buf := make([]byte, len(content)+1)
	n, err := io.ReadFull(f, buf)
	return errors.Is(err, io.ErrUnexpectedEOF) && string(buf[:n]) == content
}

func markerOK(service string) bool {
	return fileIs(filepath.Join(service, ServiceMarker), serviceMarkerLine, true)
}

// lockService opens and locks DIR/service.lock. Without create a missing file is fs.ErrNotExist.
func lockService(service string, create bool) (*os.File, error) {
	return lockFile(filepath.Join(service, "service.lock"), create, "another okdiskd is already using "+service)
}

func lockFile(p string, create bool, busy string) (*os.File, error) {
	flags := syscall.O_RDWR | syscall.O_NOFOLLOW | syscall.O_CLOEXEC | syscall.O_NOCTTY
	if create {
		flags |= syscall.O_CREAT
	}
	fd, err := syscall.Open(p, flags, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, &fs.PathError{Op: "open", Path: p, Err: err}
		}
		return nil, setupErrorf("cannot open the lock %s: %s", p, err)
	}
	f := os.NewFile(uintptr(fd), p)
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil || !isRegular(&st) || !owned(&st) {
		_ = f.Close()
		return nil, setupErrorf("%s is not a regular file owned by this user", p)
	}
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, &SetupError{Msg: busy}
		}
		return nil, setupErrorf("cannot lock %s: %s", p, err)
	}
	return f, nil
}

// ---------------- the fresh layout ----------------

type serviceKind int

const (
	serviceMissing serviceKind = iota
	serviceEmpty
	serviceHalf         // only service.lock: an interrupted start of an older daemon
	serviceMarkedNoLock // only the marker: a crash between marker and lock
	serviceMarked       // has the marker: checked in full by open
	serviceForeign
)

// classifyService looks at a service directory without changing it. other says that it holds more
// than the marker, the lock and temporary files.
func classifyService(service string) (kind serviceKind, other bool, err error) {
	st, err := lstat(service)
	if errors.Is(err, fs.ErrNotExist) {
		return serviceMissing, false, nil
	}
	if err != nil {
		return 0, false, setupErrorf("cannot inspect the service directory %s: %s", service, errText(err))
	}
	if !isDir(st) || !owned(st) {
		return 0, false, setupErrorf("%s is not a directory owned by this user: not usable as a service directory (nothing was changed)", service)
	}
	entries, err := os.ReadDir(service)
	if err != nil {
		return 0, false, setupErrorf("cannot list the service directory %s: %s", service, errText(err))
	}
	var marker, lock bool
	for _, e := range entries {
		est, serr := lstat(filepath.Join(service, e.Name()))
		file := serr == nil && isRegular(est) && owned(est)
		switch {
		case e.Name() == ServiceMarker:
			marker = true
		case e.Name() == "service.lock" && file && est.Size == 0:
			lock = true
		case strings.HasPrefix(e.Name(), ".tmp-") && file:
		default:
			other = true
		}
	}
	switch {
	case marker && !lock && !other && markerOK(service):
		return serviceMarkedNoLock, other, nil
	case marker:
		return serviceMarked, other, nil
	case len(entries) == 0:
		return serviceEmpty, other, nil
	case lock && !other:
		return serviceHalf, other, nil
	}
	return serviceForeign, other, nil
}

// checkState looks at a state directory without changing it: missing, holding a catalog, or empty
// except for okdiskctl's lock. Anything else is not a state directory.
func (l *Layout) checkState() (catalog bool, err error) {
	if l.statePending {
		if _, err := os.Lstat(l.State); !errors.Is(err, fs.ErrNotExist) {
			return false, setupErrorf("the state directory %s appeared during startup; start again", l.State)
		}
		return false, nil
	}
	if _, ok := ownedDir(l.State); !ok {
		return false, setupErrorf("the state directory is not a directory owned by this user: %s", l.State)
	}
	entries, err := os.ReadDir(l.State)
	if err != nil {
		return false, setupErrorf("cannot list the state directory %s: %s", l.State, errText(err))
	}
	foreign := false
	for _, e := range entries {
		switch e.Name() {
		case "okdisk.db":
			catalog = true
		case "okdisk.lock":
			st, err := lstat(filepath.Join(l.State, e.Name()))
			foreign = foreign || err != nil || !isRegular(st) || !owned(st)
		default:
			foreign = true
		}
	}
	if foreign && !catalog {
		return false, setupErrorf("%s holds files but no OKDisk catalog (okdisk.db): not an OKDisk state directory; "+
			"choose an empty or new --state (nothing was changed)", l.State)
	}
	return catalog, nil
}

// errChanged: the service directory changed between two looks; classify it again.
var errChanged = errors.New("the service directory changed")

// initService gives a missing, empty or half made service directory the fresh layout and keeps its
// lock. A directory that has the marker is left to the checks of open; any other is refused.
func (l *Layout) initService(cli *Cli) error {
	catalog, err := l.checkState()
	if err != nil {
		return err
	}
	for round := 0; round < 3; round++ {
		kind, _, err := classifyService(l.Service)
		if err != nil {
			return err
		}
		switch kind {
		case serviceForeign:
			return setupErrorf("%s is not empty and is not an okdiskd service directory (no %s); "+
				"choose an empty or new --service-dir (nothing was changed)", l.Service, ServiceMarker)
		case serviceMarked:
			return nil
		}
		if round == 0 && catalog {
			if err := l.checkCatalogForNewService(cli); err != nil {
				return err
			}
		}
		switch err := l.makeService(kind); {
		case err == nil:
			return nil
		case !errors.Is(err, errChanged):
			return err
		}
	}
	return setupErrorf("the service directory %s keeps changing during startup", l.Service)
}

// checkCatalogForNewService refuses a new service directory for a catalog that has shared
// directories: what they are is kept in the service directory they were made with.
func (l *Layout) checkCatalogForNewService(cli *Cli) error {
	status, err := cli.Run("status")
	if err != nil {
		return setupErrorf("cannot read the catalog: %v", err)
	}
	if why := l.storesProblem(status); why != "" {
		return &SetupError{Msg: why}
	}
	for _, key := range []string{"dirs", "trashed_dirs"} {
		for _, d := range asObjects(status[key]) {
			if name, _ := d["name"].(string); pool.IsReservedName(name) {
				return setupErrorf("the catalog in %s holds shared directories whose registry is in another service directory: "+
					"pass the --service-dir it was used with (nothing was changed)", l.State)
			}
		}
	}
	return nil
}

// makeService makes the fresh layout and keeps the lock in l.locks.
func (l *Layout) makeService(kind serviceKind) error {
	if kind == serviceMissing {
		return l.makeMissingService()
	}
	if kind == serviceEmpty {
		// The marker comes first and in one step: a crash never leaves a directory that is neither
		// empty nor marked.
		if err := os.Chmod(l.Service, 0o700); err != nil {
			return setupErrorf("cannot make %s private (0700): %s", l.Service, errText(err))
		}
		err := bridge.PublishNewFile(l.Service, ServiceMarker, []byte(serviceMarkerLine))
		if err != nil && !(errors.Is(err, fs.ErrExist) && markerOK(l.Service)) {
			return setupErrorf("cannot write the service marker in %s: %s", l.Service, err)
		}
		if err := syncDir(l.Service); err != nil {
			return setupErrorf("cannot sync the service directory %s: %s", l.Service, errText(err))
		}
	}
	// A half made directory has its lock already: taken before anything is written there.
	f, err := lockService(l.Service, kind != serviceHalf)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return errChanged
		}
		return err
	}
	now, other, err := classifyService(l.Service)
	if err != nil {
		_ = f.Close()
		return err
	}
	if kind == serviceHalf && now == serviceHalf {
		if err := AtomicWrite(filepath.Join(l.Service, ServiceMarker), []byte(serviceMarkerLine), 0o600); err != nil {
			_ = f.Close()
			return setupErrorf("cannot write the service marker in %s: %s", l.Service, errText(err))
		}
	} else if now != serviceMarked {
		_ = f.Close()
		return setupErrorf("%s changed during startup and is not an okdiskd service directory (nothing more was changed)", l.Service)
	}
	if !other && markerOK(l.Service) {
		if err := os.Chmod(l.Service, 0o700); err != nil {
			_ = f.Close()
			return setupErrorf("cannot make %s private (0700): %s", l.Service, errText(err))
		}
		if err := makeServiceDirs(l.Service); err != nil {
			_ = f.Close()
			return err
		}
		l.Created = true
	}
	l.locks = append(l.locks, f)
	return nil
}

// makeMissingService builds the whole layout, locked, in a private directory next to the service
// directory and renames it into place without replacing anything. A crash before the rename leaves
// the service directory missing; after it, complete.
func (l *Layout) makeMissingService() error {
	parent := filepath.Dir(l.Service)
	stage, err := os.MkdirTemp(parent, ".okdisk-init-*")
	if err != nil {
		return setupErrorf("cannot create the service directory %s: %s", l.Service, errText(err))
	}
	drop := func(f *os.File) {
		if f != nil {
			_ = f.Close()
		}
		// Only what was made here.
		for _, name := range []string{ServiceMarker, "service.lock", "tmp/uploads", "tmp/downloads", "tmp", "candidates", ""} {
			_ = os.Remove(filepath.Join(stage, name))
		}
	}
	f, err := lockService(stage, true)
	if err != nil {
		drop(nil)
		return err
	}
	if err := bridge.PublishNewFile(stage, ServiceMarker, []byte(serviceMarkerLine)); err != nil {
		drop(f)
		return setupErrorf("cannot write the service marker in %s: %s", stage, err)
	}
	if err := makeServiceDirs(stage); err != nil {
		drop(f)
		return err
	}
	if err := bridge.RenameNoReplace(stage, l.Service); err != nil {
		drop(f)
		if errors.Is(err, fs.ErrExist) {
			return errChanged
		}
		return setupErrorf("cannot create the service directory %s: %s", l.Service, err)
	}
	if err := syncDir(parent); err != nil {
		_ = f.Close()
		return setupErrorf("cannot sync the parent of %s: %s", l.Service, errText(err))
	}
	l.Created = true
	l.locks = append(l.locks, f)
	return nil
}

func makeServiceDirs(service string) error {
	for _, name := range []string{"candidates", "tmp", "tmp/uploads", "tmp/downloads"} {
		if err := privateDir(filepath.Join(service, name)); err != nil {
			return setupErrorf("cannot create %s (a private directory owned by this user): %s", filepath.Join(service, name), errText(err))
		}
	}
	for _, d := range []string{filepath.Join(service, "tmp"), service} {
		if err := syncDir(d); err != nil {
			return setupErrorf("cannot sync the service directory %s: %s", service, errText(err))
		}
	}
	return nil
}

func syncDir(p string) error {
	d, err := os.Open(p)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// ---------------- what the service directory holds ----------------

// serviceEntries are the names the daemon keeps in its service directory; true for a directory.
var serviceEntries = map[string]bool{
	ServiceMarker: false, "service.lock": false, "service.json": false, "jobs.json": false,
	pool.RegistryFileName: false, pool.JournalFileName: false, pool.BinGroupsFileName: false,
	pool.LostDirName: true, "candidates": true, "tmp": true,
}

// scanService refuses a service directory with anything in it this daemon does not keep there.
func (l *Layout) scanService() error {
	entries, err := os.ReadDir(l.Service)
	if err != nil {
		return setupErrorf("cannot list the service directory %s: %s", l.Service, errText(err))
	}
	for _, e := range entries {
		p := filepath.Join(l.Service, e.Name())
		st, err := lstat(p)
		if err != nil {
			return setupErrorf("cannot inspect %s", p)
		}
		if e.Name() == LegacyAdminToken {
			return setupErrorf("%s holds admin.token from an earlier okdiskd, which that version would migrate: "+
				"this daemon does not (remove the obsolete admin.token, then start again)", l.Service)
		}
		file := isRegular(st) && owned(st)
		// Leftovers of an interrupted write. They are never read.
		if file && (strings.HasPrefix(e.Name(), ".tmp-") || e.Name() == "jobs.json.tmp") {
			continue
		}
		wantDir, known := serviceEntries[e.Name()]
		if !known {
			return setupErrorf("the service directory holds %s, which okdiskd does not keep there: unsupported layout", p)
		}
		if wantDir && (!isDir(st) || !owned(st)) {
			return setupErrorf("%s is not a directory owned by this user (a symlink is refused)", p)
		}
		if !wantDir && !file {
			return setupErrorf("%s is not a regular file owned by this user (a symlink is refused)", p)
		}
	}
	return nil
}

// readServiceFile reads one JSON file of the service directory. found is false when it is missing.
func (l *Layout) readServiceFile(name string, limit int64, v any) (found bool, err error) {
	p := filepath.Join(l.Service, name)
	f, st, err := openOwned(p)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, setupErrorf("cannot open %s: %s", p, errText(err))
	}
	defer f.Close()
	if st.Size > limit {
		return false, setupErrorf("%s is larger than this daemon reads", p)
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return false, setupErrorf("cannot read %s: %s", p, errText(err))
	}
	if !json.Valid(raw) {
		return false, setupErrorf("%s is not valid JSON (left untouched)", p)
	}
	return true, json.Unmarshal(raw, v)
}

// checkConfigFile refuses a service.json that an earlier version wrote: that version's successor
// would have rewritten it, and this daemon writes it only when a listener or the share is changed.
func (l *Layout) checkConfigFile() error {
	p := filepath.Join(l.Service, "service.json")
	var doc map[string]json.RawMessage
	found, err := l.readServiceFile("service.json", configFileMax, &doc)
	if !found && err == nil {
		return nil
	}
	var se *SetupError
	if errors.As(err, &se) {
		return err
	}
	if err != nil || doc == nil {
		return setupErrorf("%s is not a JSON object", p)
	}
	_, tokens := doc["user_tokens"]
	if string(bytes.TrimSpace(doc["version"])) != fmt.Sprint(ConfigVersion) || tokens {
		return setupErrorf("%s is from an earlier okdiskd (not version %d), which that version would migrate: "+
			"this daemon does not", p, ConfigVersion)
	}
	var listener map[string]json.RawMessage
	if json.Unmarshal(doc["user_listener"], &listener) == nil {
		_, cert := listener["tls_cert"]
		_, key := listener["tls_key"]
		if cert || key {
			return setupErrorf("%s holds obsolete TLS settings (user_listener.tls_cert, tls_key), which this daemon does not serve: "+
				"remove them, then start again", p)
		}
	}
	return nil
}

// checkJobsFile refuses a job history that would lose an entry at the next save (jobs.go).
func (l *Layout) checkJobsFile() error {
	p := filepath.Join(l.Work, "jobs.json")
	f, st, err := openOwned(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return setupErrorf("cannot open %s: %s", p, errText(err))
	}
	defer f.Close()
	if st.Size > jobsFileMax {
		return setupErrorf("%s is larger than this daemon reads", p)
	}
	raw, err := io.ReadAll(io.LimitReader(f, jobsFileMax+1))
	if err != nil {
		return setupErrorf("cannot read %s: %s", p, errText(err))
	}
	_, err = validateJobsData(raw, p)
	return err
}

// checkPoolsUsable verifies in --existing mode that pools.json and pool-ops.json parse cleanly
// before any write happens (leaving the directory byte-identical on failure).
func (l *Layout) checkPoolsUsable() error {
	if _, err := pool.Load(pool.RegistryPath(l.Service)); err != nil {
		return setupErrorf("refusing --existing: the shared directories of this service directory cannot be served (%v)", err)
	}
	if _, err := pool.LoadJournal(pool.JournalPath(l.Service)); err != nil {
		return setupErrorf("refusing --existing: the shared directories of this service directory cannot be served (%v)", err)
	}
	return nil
}

// checkPoolFiles refuses pool files of another version. The pool layer checks them in full when it
// loads them.
func (l *Layout) checkPoolFiles() error {
	for _, f := range []struct{ name, list, what string }{
		{pool.RegistryFileName, "pools", "registry"},
		{pool.JournalFileName, "ops", "journal"},
		{pool.BinGroupsFileName, "groups", "bin group file"},
	} {
		var doc map[string]json.RawMessage
		found, err := l.readServiceFile(f.name, poolFileMax, &doc)
		if !found && err == nil {
			continue
		}
		var se *SetupError
		if errors.As(err, &se) {
			return err
		}
		var list []json.RawMessage
		if err != nil || doc == nil || string(bytes.TrimSpace(doc["version"])) != "1" ||
			(doc[f.list] != nil && json.Unmarshal(doc[f.list], &list) != nil) {
			return setupErrorf("%s is not a version 1 %s (left untouched)", filepath.Join(l.Service, f.name), f.what)
		}
	}
	return nil
}

// ---------------- checks while serving ----------------

// Check reports whether the directories are still the private, marked directories seen at startup.
// Every request asks before it reads or writes anything in them.
func (l *Layout) Check() error {
	if l.Fixture != "" {
		return l.checkFixture()
	}
	st := &syscall.Stat_t{}
	if !l.statePending {
		var ok bool
		if st, ok = ownedDir(l.State); !ok {
			return setupErrorf("the state directory is not a directory owned by this user: %s", l.State)
		}
	}
	sv, ok := ownedDir(l.Service)
	if !ok || perm(sv) != 0o700 {
		return setupErrorf("the service directory is not a private (0700) directory owned by this user: %s", l.Service)
	}
	if !markerOK(l.Service) {
		return setupErrorf("%s is not an okdiskd service directory (missing or unexpected %s)", l.Service, ServiceMarker)
	}
	if !l.statePending {
		if l.stateID == (fileID{}) {
			l.stateID = statID(st)
		} else if l.stateID != statID(st) {
			return setupErrorf("the state or service directory was replaced after startup: %s", l.State)
		}
	}
	if l.serviceID == (fileID{}) {
		l.serviceID = statID(sv)
	} else if l.serviceID != statID(sv) {
		return setupErrorf("the state or service directory was replaced after startup: %s", l.Service)
	}
	return nil
}

// InvalidCode is the error code of a request refused by Check.
func (l *Layout) InvalidCode() string {
	if l.Fixture != "" {
		return "fixture_invalid"
	}
	return "layout_invalid"
}

// StoreRegistrable reports whether a directory may be registered as a store: it exists, its path is
// canonical without a symlink, and it neither contains nor lies in the daemon's own directories (or,
// for a fixture, it lies below ROOT/stores).
func (l *Layout) StoreRegistrable(p string) bool {
	return canonicalDir(p) && l.storeAllowed(p)
}

// StoreRegistrableOrMissing allows either a registrable existing directory or a canonical
// non-existent leaf under a registrable parent so the core returns its exact missing-path error.
func (l *Layout) StoreRegistrableOrMissing(p string) bool {
	if l.StoreRegistrable(p) {
		return true
	}
	if len(p) < 2 || p[0] != '/' || filepath.Clean(p) != p || strings.IndexByte(p, 0) >= 0 {
		return false
	}
	if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	parent := filepath.Dir(p)
	base := filepath.Base(p)
	if base == "" || base == "." || base == ".." {
		return false
	}
	if !canonicalDir(parent) {
		return false
	}
	if l.Fixture != "" {
		sr := l.storesRoot()
		return (parent == sr || strings.HasPrefix(parent, sr+"/")) && strings.HasPrefix(p, sr+"/")
	}
	return l.storeAllowed(p)
}

func (l *Layout) storeAllowed(p string) bool {
	if l.Fixture != "" {
		return strings.HasPrefix(p, l.storesRoot()+"/")
	}
	return !pathsOverlap(p, l.State) && !pathsOverlap(p, l.Service)
}

// storeListable is StoreRegistrable for a store the catalog lists: it may be offline, so a tail of
// its path may be missing.
func (l *Layout) storeListable(p string) bool {
	ok, _ := realElements(p)
	return ok && l.storeAllowed(p)
}

// storesProblem checks every store of a `status` answer and returns what is wrong, or "".
func (l *Layout) storesProblem(status map[string]any) string {
	stores, ok := status["stores"].([]any)
	if !ok {
		return "okdiskctl status did not list the stores"
	}
	for _, s := range stores {
		m, _ := s.(map[string]any)
		p, _ := m["path"].(string)
		if p != "" && l.storeListable(p) {
			continue
		}
		if p == "" {
			p = "(no path)"
		}
		if l.Fixture != "" {
			return fmt.Sprintf("the catalog references a store outside %s: %s", l.storesRoot(), p)
		}
		return "the catalog references a store this daemon does not accept (not canonical, a symlink component, " +
			"or overlapping the state or service directory): " + p
	}
	return ""
}

// CheckCatalog reads the catalog and checks every store it lists. why says what is wrong with a
// store; err is a catalog that cannot be read.
func (l *Layout) CheckCatalog(cli *Cli) (why string, err error) {
	if l.statePending {
		return "", nil
	}
	status, err := cli.Run("status")
	if err != nil {
		var ce *CliError
		if errors.As(err, &ce) {
			return "", fmt.Errorf("cannot read the catalog (%s): %w", ce.Code, err)
		}
		return "", fmt.Errorf("cannot read the catalog: %w", err)
	}
	return l.storesProblem(status), nil
}
