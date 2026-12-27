package testutil

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

const CrashExit = 86

// RepoRoot returns the absolute path to the repository root.
func RepoRoot() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		panic("cannot determine caller path")
	}
	// file is <repo>/linux/tests/testutil/helpers.go
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
}

// CLIPath returns the resolved okdiskctl executable path.
func CLIPath() string {
	if p := os.Getenv("OKDISK_CLI"); p != "" {
		abs, err := filepath.Abs(p)
		if err == nil {
			return abs
		}
		return p
	}
	return filepath.Join(RepoRoot(), "build", "okdiskctl")
}

// DaemonPath returns the resolved okdiskd executable path.
func DaemonPath() string {
	if p := os.Getenv("OKDISK_DAEMON"); p != "" {
		abs, err := filepath.Abs(p)
		if err == nil {
			return abs
		}
		return p
	}
	return filepath.Join(RepoRoot(), "build", "okdiskd")
}

// DAVPath returns the resolved standalone okdisk-dav executable path.
func DAVPath() string {
	if p := os.Getenv("OKDISK_DAV"); p != "" {
		abs, err := filepath.Abs(p)
		if err == nil {
			return abs
		}
		return p
	}
	return filepath.Join(RepoRoot(), "build", "okdisk-dav")
}

// IsExecutable reports whether path exists and is an executable regular file.
func IsExecutable(path string) bool {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return false
	}
	return st.Mode()&0o111 != 0
}

// SHA256Hex computes the lowercase hex SHA-256 digest of b.
func SHA256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// FileSHA256 computes the lowercase hex SHA-256 digest of a file.
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Blob returns deterministic incompressible bytes of length n derived from seed.
func Blob(seed string, n int) []byte {
	out := make([]byte, 0, n+32)
	for i := 0; len(out) < n; i++ {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", seed, i)))
		out = append(out, sum[:]...)
	}
	return out[:n]
}

// TreeEntry describes one filesystem entry in a TreeSnapshot.
type TreeEntry struct {
	Type   os.FileMode
	Size   int64
	Digest string
}

// TreeSnapshot maps relative paths to (file type, size, sha256) for everything below root.
func TreeSnapshot(root string) (map[string]TreeEntry, error) {
	snap := make(map[string]TreeEntry)
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			// A directory a test made unlistable (chmod 0300) is recorded as an entry, but its
			// contents are left out of both the before and the after snapshot.
			if info != nil && info.IsDir() && errors.Is(err, fs.ErrPermission) {
				return nil
			}
			return err
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		st, err := os.Lstat(p)
		if err != nil {
			return err
		}
		te := TreeEntry{Type: st.Mode() & os.ModeType}
		if st.Mode().IsRegular() {
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			te.Size = int64(len(data))
			te.Digest = SHA256Hex(data)
		}
		snap[rel] = te
		return nil
	})
	return snap, err
}

// EqualTrees compares two TreeSnapshots.
func EqualTrees(a, b map[string]TreeEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || va != vb {
			return false
		}
	}
	return true
}

// DiffTrees returns a human-readable diff between two TreeSnapshots.
func DiffTrees(a, b map[string]TreeEntry) string {
	keys := make(map[string]struct{}, len(a)+len(b))
	for k := range a {
		keys[k] = struct{}{}
	}
	for k := range b {
		keys[k] = struct{}{}
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	var buf strings.Builder
	for _, k := range sorted {
		va, oka := a[k]
		vb, okb := b[k]
		if !oka {
			fmt.Fprintf(&buf, "+ %s: %+v\n", k, vb)
		} else if !okb {
			fmt.Fprintf(&buf, "- %s: %+v\n", k, va)
		} else if va != vb {
			fmt.Fprintf(&buf, "~ %s: %+v -> %+v\n", k, va, vb)
		}
	}
	return buf.String()
}

// ChmodTree recursively makes directories and regular files accessible (for cleanup).
func ChmodTree(root string) {
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		st, lerr := os.Lstat(p)
		if lerr != nil || st.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		_ = os.Chmod(p, 0o700)
		return nil
	})
	_ = os.Chmod(root, 0o700)
}

// CopyTree copies a directory tree (preserving symlinks and permissions).
func CopyTree(src, dst string) error {
	return filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		st, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		}
		if st.IsDir() {
			if err := os.MkdirAll(target, 0o700); err != nil {
				return err
			}
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := os.WriteFile(target, data, st.Mode().Perm()|0o200); err != nil {
			return err
		}
		return os.Chmod(target, st.Mode().Perm())
	})
}

// RestoreDirContents replaces contents of dst with src while preserving dst's inode.
func RestoreDirContents(dst, src string) error {
	entries, err := os.ReadDir(dst)
	if err != nil {
		return err
	}
	for _, e := range entries {
		q := filepath.Join(dst, e.Name())
		st, lerr := os.Lstat(q)
		if lerr != nil {
			return lerr
		}
		if st.IsDir() && st.Mode()&os.ModeSymlink == 0 {
			ChmodTree(q)
			if err := os.RemoveAll(q); err != nil {
				return err
			}
		} else {
			if err := os.Remove(q); err != nil {
				return err
			}
		}
	}
	srcEntries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range srcEntries {
		s := filepath.Join(src, e.Name())
		t := filepath.Join(dst, e.Name())
		st, err := os.Lstat(s)
		if err != nil {
			return err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(s)
			if err != nil {
				return err
			}
			if err := os.Symlink(link, t); err != nil {
				return err
			}
		} else if st.IsDir() {
			if err := CopyTree(s, t); err != nil {
				return err
			}
		} else {
			data, err := os.ReadFile(s)
			if err != nil {
				return err
			}
			if err := os.WriteFile(t, data, st.Mode().Perm()|0o200); err != nil {
				return err
			}
			if err := os.Chmod(t, st.Mode().Perm()); err != nil {
				return err
			}
		}
	}
	return nil
}

// FreePort reserves and releases an ephemeral IPv4 loopback port.
func FreePort(t testing.TB) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("FreePort: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

// Connectable returns true if 127.0.0.1:port accepts a TCP connection within 200ms.
func Connectable(port int) bool {
	c, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// WaitFor polls fn until it returns true or timeout expires.
func WaitFor(timeout time.Duration, fn func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return fn()
}

// RealTempDir creates a canonicalized temporary directory (resolving /var -> /private/var on macOS).
func RealTempDir(prefix string) (string, error) {
	d, err := os.MkdirTemp("", prefix)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(d)
	if err != nil {
		return d, nil
	}
	return real, nil
}

// JSON helpers for working cleanly with dynamic CLI JSON objects.

func Str(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, _ := m[key].(string)
	return v
}

func Bool(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	v, _ := m[key].(bool)
	return v
}

func Int(m map[string]any, key string) int {
	return int(Int64(m, key))
}

func Int64(m map[string]any, key string) int64 {
	if m == nil {
		return 0
	}
	switch v := m[key].(type) {
	case float64:
		return int64(v)
	case json.Number:
		n, _ := v.Int64()
		return n
	case int:
		return int64(v)
	case int64:
		return v
	}
	return 0
}

func Map(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	v, _ := m[key].(map[string]any)
	return v
}

func Slice(m map[string]any, key string) []any {
	if m == nil {
		return nil
	}
	v, _ := m[key].([]any)
	return v
}

func StringSlice(m map[string]any, key string) []string {
	s := Slice(m, key)
	out := make([]string, 0, len(s))
	for _, x := range s {
		if str, ok := x.(string); ok {
			out = append(out, str)
		}
	}
	return out
}

func HasKey(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	_, ok := m[key]
	return ok
}

// ParseJSONNoDupKeys decodes JSON and returns an error if any object has duplicate keys.
func ParseJSONNoDupKeys(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := decodeStrictValue(dec)
	if err != nil {
		return nil, err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("trailing JSON data")
	}
	return v, nil
}

func decodeStrictValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch d := tok.(type) {
	case json.Delim:
		switch d {
		case '{':
			obj := make(map[string]any)
			for dec.More() {
				ktok, err := dec.Token()
				if err != nil {
					return nil, err
				}
				k, ok := ktok.(string)
				if !ok {
					return nil, fmt.Errorf("non-string key %v", ktok)
				}
				if _, dup := obj[k]; dup {
					return nil, fmt.Errorf("duplicate JSON key: %s", k)
				}
				val, err := decodeStrictValue(dec)
				if err != nil {
					return nil, err
				}
				obj[k] = val
			}
			end, err := dec.Token()
			if err != nil || end != json.Delim('}') {
				return nil, fmt.Errorf("expected '}'")
			}
			return obj, nil
		case '[':
			var arr []any
			for dec.More() {
				val, err := decodeStrictValue(dec)
				if err != nil {
					return nil, err
				}
				arr = append(arr, val)
			}
			end, err := dec.Token()
			if err != nil || end != json.Delim(']') {
				return nil, fmt.Errorf("expected ']'")
			}
			return arr, nil
		}
	case json.Number:
		if i, err := strconv.ParseInt(d.String(), 10, 64); err == nil {
			return float64(i), nil
		}
		f, err := d.Float64()
		return f, err
	}
	return tok, nil
}
