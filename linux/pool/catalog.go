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

// Catalog is the catalog's list of directories at one moment.
type Catalog struct {
	// Usable is false when the catalog is not initialised or not authoritative (STATE was lost
	// and a rebuilt candidate is not promoted yet). Nothing is decided on such a catalog: a
	// member that is missing from it may simply not be there yet.
	Usable bool
	Dirs   []CatalogDir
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
