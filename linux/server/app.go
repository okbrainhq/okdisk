package server

import (
	"errors"
	"log"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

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
	Cli              *Cli
	ServiceDir       string
	FixtureRoot      string
	ExistingMode     bool
	FixtureMaxUpload int64
	AdminPort        int
	MaxTransfers     int
	MaxTempBytes     int64
	DiskReserve      int64
	MaxConnections   int
	MaintTimeout     time.Duration
}

type Service struct {
	Cli              *Cli
	Layout           *Layout
	Config           *ServiceConfig
	ServiceDir       string
	WorkDir          string
	FixtureMode      bool
	FixtureMaxUpload int64
	AdminPort        int
	MaxConnections   int
	MaintTimeout     time.Duration
	Jobs             *JobManager
	CandidatesDir    string
	TmpRoot          string
	UploadDir        string
	DownloadDir      string
	DavDir           string
	Budget           *TransferBudget
	Listener         *UserListener
	Share            *ShareListener
	// Pools is the shared-directory layer: the registry in <service-dir>/pools.json, the journal
	// in <service-dir>/pool-ops.json, pool creation, member hiding and pool serving.
	Pools *PoolManager

	// dataMu serializes catalog-modifying commits across plain files, bin mutations, pool
	// operations/drains, and WebDAV commits (matching native a->data_mu).
	dataMu sync.Mutex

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

	var layout *Layout
	var err error
	if opts.FixtureRoot != "" {
		layout, err = OpenFixture(opts.Cli, opts.FixtureRoot)
	} else {
		layout, err = OpenLayout(opts.Cli, opts.Cli.State, opts.ServiceDir, !opts.ExistingMode)
	}
	if err != nil {
		return nil, err
	}
	cleanupLayout := true
	defer func() {
		if cleanupLayout {
			layout.Close()
		}
	}()

	// Point CLI at canonical resolved state directory.
	opts.Cli.State = layout.State

	cfg, err := NewServiceConfig(layout.Service)
	if err != nil {
		return nil, &SetupError{Msg: err.Error()}
	}

	jobs, err := NewPersistentJobManager(filepath.Join(layout.Work, "jobs.json"))
	if err != nil {
		return nil, err
	}

	tmpRoot := filepath.Join(layout.Work, "tmp")
	svc := &Service{
		Cli:                opts.Cli,
		Layout:             layout,
		Config:             cfg,
		ServiceDir:         layout.Service,
		WorkDir:            layout.Work,
		FixtureMode:        opts.FixtureRoot != "",
		FixtureMaxUpload:   opts.FixtureMaxUpload,
		AdminPort:          opts.AdminPort,
		MaxConnections:     opts.MaxConnections,
		MaintTimeout:       opts.MaintTimeout,
		Jobs:               jobs,
		CandidatesDir:      layout.CandidatesDir(),
		TmpRoot:            tmpRoot,
		UploadDir:          layout.UploadDir(),
		DownloadDir:        layout.DownloadDir(),
		DavDir:             layout.DavDir(),
		Budget:             NewTransferBudget(tmpRoot, opts.MaxTransfers, opts.MaxTempBytes, opts.DiskReserve),
		preflightSupported: true,
	}
	svc.Pools = newPoolManager(svc)
	svc.Listener = NewUserListener(svc, opts.AdminPort)
	svc.Share = NewShareListener(svc, opts.AdminPort)
	// Replay the journal of shared directories before any listener serves a request, then keep
	// replaying on a timer.
	svc.Pools.Start()
	cleanupLayout = false
	return svc, nil
}

// EffectiveUploadLimit returns the active per-file transfer limit clamped by --max-temp-bytes
// (and --max-upload in fixture mode). The raw saved value in service.json is preserved untouched.
func (s *Service) EffectiveUploadLimit(configured int64) int64 {
	lim := configured
	if s.FixtureMode && s.FixtureMaxUpload > 0 {
		lim = s.FixtureMaxUpload
	}
	if lim <= 0 {
		lim = DefaultMaxUpload
	}
	if s.Budget != nil && s.Budget.maxTempBytes > 0 && lim > s.Budget.maxTempBytes {
		lim = s.Budget.maxTempBytes
	}
	if lim > MaxInt63 {
		lim = MaxInt63
	}
	return lim
}

// GuardedWriteLimit returns min(effective upload limit, max_temp_bytes/2), matching the native
// server's guarded_write_limit (PATCH write-at needs both the body and full target file staged).
func (s *Service) GuardedWriteLimit(configured int64) int64 {
	lim := s.EffectiveUploadLimit(configured)
	if s.Budget != nil && s.Budget.maxTempBytes > 0 {
		half := s.Budget.maxTempBytes / 2
		if half < 1 {
			half = 1
		}
		if lim > half {
			lim = half
		}
	}
	return lim
}

// ShareMaxBytes returns the live max file size for WebDAV and /_okdisk/v1/.
func (s *Service) ShareMaxBytes() uint64 {
	if s.FixtureMode && s.FixtureMaxUpload > 0 {
		lim := s.EffectiveUploadLimit(s.FixtureMaxUpload)
		if lim > 0 {
			return uint64(lim)
		}
	}
	if s.Budget != nil && s.Budget.maxTempBytes > 0 {
		return uint64(s.Budget.maxTempBytes)
	}
	return uint64(DefaultMaxUpload)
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
	if s.Layout != nil {
		s.Layout.Close()
		s.Layout = nil
	}
}
