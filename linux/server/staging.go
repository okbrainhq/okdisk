package server

import (
	"crypto/rand"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
)

// Staging: every run of the daemon has its own directory tmp/run.XXXXXX (Layout.RunTmp) with
// files/uploads, files/downloads and dav below it. Everything staged there has one of the names
// below, so that the start after a crash can remove exactly what a daemon left behind and nothing
// else: only private directories of this user that carry the run marker are looked at, symlinks
// are never followed, and a file with another name, another owner or a second hard link stays.

var (
	runDirRe      = regexp.MustCompile(`^run\.[A-Za-z0-9_-]{6}$`)
	stageFileRe   = regexp.MustCompile(`^(up-[A-Za-z0-9_-]{6}|i\.[A-Za-z0-9_-]{6}|o\.[0-9]+\.[0-9]+\.[0-9]+|(patch|x|get|xfer|drain)-[0-9a-f]{32})$`)
	stageDirRe    = regexp.MustCompile(`^(dl|xf)-[A-Za-z0-9_-]{6}$`)
	stageOutTmpRe = regexp.MustCompile(`^out\.okdisk-[0-9a-f]{32}\.tmp$`)
)

// stageOut is the only file inside a dl-XXXXXX or xf-XXXXXX directory.
const stageOut = "out"

func randomName(n int) string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, n)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = chars[int(b[i])%len(chars)]
	}
	return string(b)
}

// newName calls make with fresh random names until one is not taken.
func newName(prefix string, make func(name string) error) error {
	for try := 0; ; try++ {
		err := make(prefix + randomName(6))
		if !errors.Is(err, fs.ErrExist) || try >= 100 {
			return err
		}
	}
}

func makeRunDir(tmp string) (string, error) {
	var run string
	err := newName("run.", func(name string) error {
		run = filepath.Join(tmp, name)
		return os.Mkdir(run, 0o700)
	})
	return run, err
}

// createStaged creates a new staging file up-XXXXXX in dir.
func createStaged(dir string) (*os.File, error) {
	var f *os.File
	err := newName("up-", func(name string) (err error) {
		f, err = os.OpenFile(filepath.Join(dir, name), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		return err
	})
	return f, err
}

// makeStageDir creates a staging directory for one output file (stageOut) in dir.
func makeStageDir(dir string) (string, error) {
	var p string
	err := newName("dl-", func(name string) error {
		p = filepath.Join(dir, name)
		return os.Mkdir(p, 0o700)
	})
	return p, err
}

// dropStageDir removes a directory made by makeStageDir, including any out.okdisk-*.tmp left
// behind if okdiskctl get was stopped by RLIMIT_FSIZE / WatchLimit before renaming to out.
func dropStageDir(p string) {
	if entries, err := os.ReadDir(p); err == nil {
		for _, e := range entries {
			if e.Name() == stageOut || stageOutTmpRe.MatchString(e.Name()) {
				_ = os.Remove(filepath.Join(p, e.Name()))
			}
		}
	}
	_ = os.Remove(p)
}

// ---------------- after a crash ----------------

// cleanStaleRuns removes what earlier runs left in tmp. The caller holds the service lock, so no
// other daemon is running.
func cleanStaleRuns(tmp string) {
	st, ok := ownedDir(tmp)
	if !ok || perm(st)&0o077 != 0 {
		return
	}
	dev := uint64(st.Dev)
	entries, _ := os.ReadDir(tmp)
	for _, e := range entries {
		if !runDirRe.MatchString(e.Name()) {
			continue
		}
		run := filepath.Join(tmp, e.Name())
		marker := filepath.Join(run, runMarker)
		if !ownPrivateDir(run, dev) || !fileIs(marker, runMarkerLine, true) || !singleFile(marker, dev) {
			continue
		}
		for _, sub := range []string{"files/uploads", "files/downloads", "files", "dav", "pool"} {
			d := filepath.Join(run, sub)
			if ownPrivateDir(d, dev) && (sub == "files" || ownPrivateDir(filepath.Dir(d), dev)) {
				cleanStageDir(d, dev)
				_ = os.Remove(d)
			}
		}
		if left, err := os.ReadDir(run); err == nil && len(left) == 1 && left[0].Name() == runMarker {
			_ = os.Remove(marker)
			_ = os.Remove(run)
		}
	}
}

func ownPrivateDir(p string, dev uint64) bool {
	st, ok := ownedDir(p)
	return ok && perm(st) == 0o700 && uint64(st.Dev) == dev
}

// singleFile reports whether p is a regular file of this user without another hard link.
func singleFile(p string, dev uint64) bool {
	var st syscall.Stat_t
	return syscall.Lstat(p, &st) == nil && isRegular(&st) && owned(&st) && uint64(st.Dev) == dev && st.Nlink == 1
}

func cleanStageDir(dir string, dev uint64) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		switch {
		case stageFileRe.MatchString(e.Name()) && singleFile(p, dev):
			_ = os.Remove(p)
		case stageDirRe.MatchString(e.Name()) && ownPrivateDir(p, dev):
			if subs, err := os.ReadDir(p); err == nil {
				for _, se := range subs {
					if se.Name() == stageOut || stageOutTmpRe.MatchString(se.Name()) {
						sp := filepath.Join(p, se.Name())
						if singleFile(sp, dev) {
							_ = os.Remove(sp)
						}
					}
				}
			}
			_ = os.Remove(p)
		}
	}
}
