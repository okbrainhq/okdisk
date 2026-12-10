package pool

// CatalogDir is one directory of the catalog as `status` reports it.
type CatalogDir struct {
	ID   string
	Name string
	// Bin: the directory is in the bin (status.trashed_dirs), not live.
	Bin bool
	// Purged: the directory was permanently deleted (status.purged_dirs).
	Purged bool
	// TrashID is the bin item of a directory in the bin.
	TrashID string
	// Generation is the head generation: `generation` of a live directory, `deleted_generation`
	// of one in the bin (the commit that binned it is its head).
	Generation int64
	// DeletedAt is when a directory in the bin was deleted (Unix seconds).
	DeletedAt int64
	// State is the core's state of a live directory ("ok", "partial", "in_doubt", ...).
	State string
	// Stores are the stores of a live or purged directory; StoresOnline how many are online.
	// `status` does not report them for a directory in the bin.
	Stores       []string
	StoresOnline int
	// Writable and LatestUnknown are the flags of a live directory.
	Writable      bool
	LatestUnknown bool
}

// Where a member directory is, according to the catalog.
const (
	WhereLive   = "live"
	WhereBin    = "bin"
	WherePurged = "purged"
	WhereAbsent = "absent" // the catalog does not know the directory at all
)

// CatalogStore is one registered store as `status` reports it.
type CatalogStore struct {
	ID   string
	Path string
	// Online: the store passed its identity check. Reason says why it did not ("path_missing",
	// "marker_missing", "marker_invalid", ...).
	Online bool
	Reason string
}

// Missing reports whether the store is missing from disk (`path_missing` or `marker_missing`):
// the one state in which the core lets a live directory on it be forgotten (FORMAT.md §4b,
// "Forgetting a lost directory"). The core cannot tell an unplugged disk from a lost one.
func (s CatalogStore) Missing() bool {
	return !s.Online && (s.Reason == "path_missing" || s.Reason == "marker_missing")
}

// ForgottenDir is the receipt of a directory that was dropped with `dir-forget`
// (status.forgotten_dirs).
type ForgottenDir struct {
	ID          string
	Name        string
	Stores      []string
	Generation  int64
	ForgottenAt int64
}

// Catalog is the catalog's list of directories at one moment.
type Catalog struct {
	// Usable is false when the catalog is not initialised or not authoritative (STATE was lost
	// and a rebuilt candidate is not promoted yet). Nothing is decided on such a catalog: a
	// member that is missing from it may simply not be there yet.
	Usable bool
	Dirs   []CatalogDir
	// Stores are the registered stores. Forgotten are the directories dropped with `dir-forget`;
	// they are not in Dirs, so Where answers WhereAbsent for them.
	Stores    []CatalogStore
	Forgotten []ForgottenDir
}

// Store returns the registered store with this id.
func (c Catalog) Store(id string) (CatalogStore, bool) {
	for _, s := range c.Stores {
		if s.ID == id {
			return s, true
		}
	}
	return CatalogStore{}, false
}

// ForgottenDir returns the forget receipt of a directory.
func (c Catalog) ForgottenDir(id string) (ForgottenDir, bool) {
	for _, f := range c.Forgotten {
		if f.ID == id {
			return f, true
		}
	}
	return ForgottenDir{}, false
}

// Dir returns the catalog entry of a directory.
func (c Catalog) Dir(id string) (CatalogDir, bool) {
	for _, d := range c.Dirs {
		if d.ID == id {
			return d, true
		}
	}
	return CatalogDir{}, false
}

// Where says where a directory is: WhereLive, WhereBin, WherePurged or WhereAbsent.
func (c Catalog) Where(id string) string {
	d, ok := c.Dir(id)
	switch {
	case !ok:
		return WhereAbsent
	case d.Purged:
		return WherePurged
	case d.Bin:
		return WhereBin
	}
	return WhereLive
}

// Healthy says whether a live directory is fully there: state ok, its store online, its latest
// generation known.
func (d CatalogDir) Healthy() bool {
	return !d.Bin && !d.Purged && d.State == "ok" && d.StoresOnline >= 1 && !d.LatestUnknown
}
