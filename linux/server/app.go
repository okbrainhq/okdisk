package server

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

const ServiceMarker = ".okdisk-service"

type SetupError struct {
	Msg string
}

func (e *SetupError) Error() string { return e.Msg }

func evalRealPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	// Resolve symlinks on the longest existing prefix.
	cur := abs
	var tail []string
	for {
		real, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				real = filepath.Join(real, tail[i])
			}
			return real, nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

type pathKey struct {
	dev  uint64
	ino  uint64
	tail string
}

func macPathKey(p string) (pathKey, bool) {
	var tail []string
	cur := p
	for {
		var st syscall.Stat_t
		if err := syscall.Stat(cur, &st); err == nil {
			for i, j := 0, len(tail)-1; i < j; i, j = i+1, j-1 {
				tail[i], tail[j] = tail[j], tail[i]
			}
			return pathKey{
				dev:  uint64(st.Dev),
				ino:  uint64(st.Ino),
				tail: strings.Join(tail, "/"),
			}, true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return pathKey{}, false
		}
		tail = append(tail, strings.ToLower(filepath.Base(cur)))
		cur = parent
	}
}

func pathsOverlap(a, b string) bool {
	if a == b {
		return true
	}
	if strings.HasPrefix(a, b+string(filepath.Separator)) || strings.HasPrefix(b, a+string(filepath.Separator)) {
		return true
	}
	if runtime.GOOS == "darwin" {
		pairs := [][2]string{{a, b}, {b, a}}
		for _, pair := range pairs {
			outer, inner := pair[0], pair[1]
			kOuter, ok := macPathKey(outer)
			if !ok {
				continue
			}
			for {
				if kInner, ok := macPathKey(inner); ok && kInner == kOuter {
					return true
				}
				parent := filepath.Dir(inner)
				if parent == inner {
					break
				}
				inner = parent
			}
		}
	}
	return false
}

type ServiceOptions struct {
	Cli            *Cli
	ServiceDir     string
	AdminPort      int
	MaxTransfers   int
	MaxTempBytes   int64
	DiskReserve    int64
	MaxConnections int
	MaintTimeout   time.Duration
}

type Service struct {
	Cli            *Cli
	Config         *ServiceConfig
	ServiceDir     string
	AdminPort      int
	MaxConnections int
	MaintTimeout   time.Duration
	Jobs           *JobManager
	CandidatesDir  string
	TmpRoot        string
	UploadDir      string
	DownloadDir    string
	Budget         *TransferBudget
	Listener       *UserListener
	Share          *ShareListener
	// Pools is the shared-directory layer: the registry in <service-dir>/pools.json, the journal
	// in <service-dir>/pool-ops.json, pool creation, member hiding and pool serving.
	Pools *PoolManager

	lockFile           *os.File
	preflightMu        sync.Mutex
	preflightSupported bool
}

func NewService(opts ServiceOptions) (*Service, error) {
	if opts.MaxTransfers <= 0 {
		opts.MaxTransfers = 8
	}
	if opts.MaxTempBytes <= 0 {
		opts.MaxTempBytes = 8 << 30
	}
	if opts.MaxConnections <= 0 {
		opts.MaxConnections = 64
	}
	stateReal, err := evalRealPath(opts.Cli.State)
	if err != nil {
		return nil, &SetupError{Msg: err.Error()}
	}
	svcReal, err := evalRealPath(opts.ServiceDir)
	if err != nil {
		return nil, &SetupError{Msg: err.Error()}
	}
	if pathsOverlap(stateReal, svcReal) {
		return nil, &SetupError{
			Msg: fmt.Sprintf("--service-dir and --state must not contain one another (state=%s, service-dir=%s)", stateReal, svcReal),
		}
	}

	marker := filepath.Join(svcReal, ServiceMarker)
	if info, err := os.Stat(svcReal); err == nil && info.IsDir() {
		entries, err := os.ReadDir(svcReal)
		if err != nil {
			return nil, &SetupError{Msg: err.Error()}
		}
		_, mErr := os.Stat(marker)
		if len(entries) > 0 && mErr != nil {
			return nil, &SetupError{
				Msg: fmt.Sprintf("%s is not empty and is not an okdiskd service dir (missing %s); choose an empty or new --service-dir", svcReal, ServiceMarker),
			}
		}
	} else {
		if err := os.MkdirAll(svcReal, 0o700); err != nil {
			return nil, &SetupError{Msg: err.Error()}
		}
	}
	if _, err := os.Stat(marker); err != nil {
		if err := AtomicWrite(marker, []byte("okdiskd service directory\n"), 0o600); err != nil {
			return nil, &SetupError{Msg: err.Error()}
		}
	}

	lockPath := filepath.Join(svcReal, "service.lock")
	fd, err := syscall.Open(lockPath, syscall.O_RDWR|syscall.O_CREAT|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, &SetupError{Msg: err.Error()}
	}
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = syscall.Close(fd)
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, &SetupError{Msg: fmt.Sprintf("another okdiskd is already using %s", svcReal)}
		}
		return nil, &SetupError{Msg: err.Error()}
	}
	lockFile := os.NewFile(uintptr(fd), lockPath)

	cfg, err := NewServiceConfig(svcReal)
	if err != nil {
		_ = lockFile.Close()
		return nil, &SetupError{Msg: err.Error()}
	}

	candidatesDir := filepath.Join(cfg.Dir, "candidates")
	tmpRoot := filepath.Join(cfg.Dir, "tmp")
	if fi, err := os.Lstat(tmpRoot); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		_ = os.Remove(tmpRoot)
	}
	_ = os.RemoveAll(tmpRoot)
	uploadDir := filepath.Join(tmpRoot, "uploads")
	downloadDir := filepath.Join(tmpRoot, "downloads")
	for _, d := range []string{candidatesDir, tmpRoot, uploadDir, downloadDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			_ = lockFile.Close()
			return nil, &SetupError{Msg: err.Error()}
		}
		if err := os.Chmod(d, 0o700); err != nil {
			_ = lockFile.Close()
			return nil, &SetupError{Msg: err.Error()}
		}
	}

	svc := &Service{
		Cli:                opts.Cli,
		Config:             cfg,
		ServiceDir:         cfg.Dir,
		AdminPort:          opts.AdminPort,
		MaxConnections:     opts.MaxConnections,
		MaintTimeout:       opts.MaintTimeout,
		Jobs:               NewPersistentJobManager(filepath.Join(cfg.Dir, "jobs.json")),
		CandidatesDir:      candidatesDir,
		TmpRoot:            tmpRoot,
		UploadDir:          uploadDir,
		DownloadDir:        downloadDir,
		Budget:             NewTransferBudget(tmpRoot, opts.MaxTransfers, opts.MaxTempBytes, opts.DiskReserve),
		lockFile:           lockFile,
		preflightSupported: true,
	}
	svc.Pools = newPoolManager(svc)
	svc.Listener = NewUserListener(svc, opts.AdminPort)
	svc.Share = NewShareListener(svc, opts.AdminPort)
	// Replay the journal of shared directories before any listener serves a request, then keep
	// replaying on a timer.
	svc.Pools.Start()
	return svc, nil
}

func (s *Service) Preflight(dirID string) error {
	s.preflightMu.Lock()
	supported := s.preflightSupported
	s.preflightMu.Unlock()
	if !supported {
		return nil
	}
	if _, err := CheckArg(dirID, "dir"); err != nil {
		return err
	}
	_, err := s.Cli.RunWithOptions(RunOptions{Timeout: 30 * time.Second}, "preflight", dirID)
	if err != nil {
		var ce *CliError
		if errors.As(err, &ce) && (ce.Code == "unknown_command" || (ce.Code == "usage" && strings.Contains(strings.ToLower(ce.Error()), "command"))) {
			log.Printf("WARNING okdisk.app: okdiskctl has no preflight command; skipping upload preflight")
			s.preflightMu.Lock()
			s.preflightSupported = false
			s.preflightMu.Unlock()
			return nil
		}
		return err
	}
	return nil
}

func (s *Service) Close() {
	if s.Listener != nil {
		s.Listener.Stop()
	}
	if s.Share != nil {
		s.Share.Stop()
	}
	if s.Pools != nil {
		s.Pools.Stop()
	}
	if s.lockFile != nil {
		_ = s.lockFile.Close()
		s.lockFile = nil
	}
}
