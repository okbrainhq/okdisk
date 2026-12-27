package dav

import "okdisk/bridge"

// The storage core is reached through linux/bridge, the only cgo package. These names are the ones
// the share uses for it.
type (
	Core       = bridge.Core
	HTTPError  = bridge.HTTPError
	Item       = bridge.Item
	Listing    = bridge.Listing
	OpenedFile = bridge.OpenedFile
)

// NewCore returns a handle on the catalog in stateDir (see bridge.NewCore).
func NewCore(stateDir string) *Core { return bridge.NewCore(stateDir) }

var ValidateInheritedFDs = bridge.ValidateInheritedFDs

func httpErr(status int, msg string) error { return bridge.Err(status, msg) }

func httpStatusOf(err error) int { return bridge.StatusOf(err) }

func splitDAVPath(p string) (top, rel string) { return bridge.SplitPath(p) }

func joinDAVPath(base, name string) string { return bridge.JoinPath(base, name) }

func isHexLen(s string, n int) bool { return bridge.IsHexLen(s, n) }

func isValidDAVSegment(s string) bool { return bridge.ValidSegment(s) }
