package bridge

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"unicode/utf8"
)

// IsHexLen reports whether s is n lowercase hexadecimal digits.
func IsHexLen(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := 0; i < n; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// isValidDAVSegment validates a decoded path segment: non-empty, <=255 bytes,
// not "." or "..", no control chars, no '/' or '\', valid shortest-form UTF-8
// representable in XML 1.0 (rejecting surrogates, 0xFFFE, 0xFFFF).
func ValidSegment(s string) bool {
	if len(s) == 0 || len(s) > 255 || s == "." || s == ".." {
		return false
	}
	for i := 0; i < len(s); {
		c := s[i]
		if c < 0x80 {
			if c < 32 || c == 127 || c == '/' || c == '\\' {
				return false
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			return false
		}
		if r == 0xfffe || r == 0xffff {
			return false
		}
		i += size
	}
	return true
}

// ReadVerified streams the whole file at rel of the directory dirID through the verified read
// into w, and checks that the bytes it wrote are the ones the catalog row names (sha256 and
// size). It returns that row. The directory must be proven (503 otherwise); nothing is served
// from an unproven one.
func (c *Core) ReadVerified(dirID, rel string, w io.Writer) (Item, error) {
	opened, err := c.OpenFileIn(dirID, rel, "/"+rel, true)
	if err != nil {
		return Item{}, err
	}
	defer opened.CloseFDs()
	it := opened.Item
	if it.Collection || !IsHexLen(it.SHA256, 64) {
		return Item{}, Err(409, "not a readable file")
	}
	stream, err := c.OpenVerifiedStream(opened, 0, it.Size)
	if err != nil {
		return Item{}, err
	}
	defer stream.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, h), stream)
	if err != nil {
		return Item{}, Err(500, "verified read failed")
	}
	if uint64(n) != it.Size || hex.EncodeToString(h.Sum(nil)) != it.SHA256 {
		return Item{}, Err(500, "the file does not read back as its catalog row")
	}
	return it, nil
}

// MtimeNS returns the modification time of an item in nanoseconds for Core.Put, or nil when the
// item has none.
func (it *Item) MtimeNS() *int64 {
	if !it.HasMtime || it.MtimeSec < 0 || it.MtimeSec >= 1<<32 {
		return nil
	}
	ns := it.MtimeSec * 1_000_000_000
	return &ns
}
