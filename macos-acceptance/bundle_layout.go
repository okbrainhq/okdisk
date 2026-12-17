package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ServerDirs and ServerFiles define the exact layout expected in the signed Server bundle.
var ServerDirs = map[string]struct{}{
	"Contents":                {},
	"Contents/MacOS":          {},
	"Contents/Helpers":        {},
	"Contents/Resources":      {},
	"Contents/_CodeSignature": {},
}

var ServerFiles = map[string]struct{}{
	"Contents/Info.plist":                   {},
	"Contents/MacOS/OKDiskServer":           {},
	"Contents/Helpers/okdiskctl":            {},
	"Contents/Helpers/okdiskd":              {},
	"Contents/Helpers/okdisk-native":        {},
	"Contents/Resources/OKDiskServer.icns":  {},
	"Contents/_CodeSignature/CodeResources": {},
}

// VerifyServerLayout walks only expected real directories inside app without ever accepting or following symlinks.
func VerifyServerLayout(app string) error {
	pending := []string{app}
	seen := make(map[string]struct{}, len(ServerDirs)+len(ServerFiles))

	for len(pending) > 0 {
		dir := pending[len(pending)-1]
		pending = pending[:len(pending)-1]

		entries, err := os.ReadDir(dir)
		if err != nil {
			return fmt.Errorf("read Server bundle directory %s: %w", dir, err)
		}
		for _, entry := range entries {
			fullPath := filepath.Join(dir, entry.Name())
			rel, err := filepath.Rel(app, fullPath)
			if err != nil {
				return fmt.Errorf("compute relative path for %s: %w", fullPath, err)
			}
			relPosix := filepath.ToSlash(rel)

			info, err := os.Lstat(fullPath)
			if err != nil {
				return fmt.Errorf("lstat %s: %w", fullPath, err)
			}
			mode := info.Mode()

			if _, ok := ServerDirs[relPosix]; ok {
				if mode&os.ModeSymlink != 0 || !mode.IsDir() {
					return fmt.Errorf("expected a directory: %s", fullPath)
				}
				pending = append(pending, fullPath)
			} else if _, ok := ServerFiles[relPosix]; ok {
				if mode&os.ModeSymlink != 0 || !mode.IsRegular() {
					return fmt.Errorf("expected a regular file: %s", fullPath)
				}
			} else {
				return fmt.Errorf("unexpected Server bundle entry: %s", fullPath)
			}
			seen[relPosix] = struct{}{}
		}
	}

	var missing []string
	for p := range ServerDirs {
		if _, ok := seen[p]; !ok {
			missing = append(missing, p)
		}
	}
	for p := range ServerFiles {
		if _, ok := seen[p]; !ok {
			missing = append(missing, p)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("missing Server bundle entries in %s: %v", app, missing)
	}
	return nil
}

// VerifyServerLinks checks that the bundled Server helpers link only against Apple system libraries.
func VerifyServerLinks(app string) error {
	for _, name := range []string{"okdiskctl", "okdiskd", "okdisk-native"} {
		helper := filepath.Join(app, "Contents", "Helpers", name)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		cmd := exec.CommandContext(ctx, "/usr/bin/otool", "-L", helper)
		out, err := cmd.Output()
		cancel()
		if err != nil {
			if exitErr, ok := err.(*exec.ExitError); ok {
				return fmt.Errorf("otool -L %s failed: %w: %s", helper, err, strings.TrimSpace(string(exitErr.Stderr)))
			}
			return fmt.Errorf("otool -L %s failed: %w", helper, err)
		}

		var bad []string
		for _, line := range strings.Split(string(out), "\n") {
			if idx := strings.Index(line, " (compatibility version"); idx >= 0 {
				lib := strings.TrimSpace(line[:idx])
				if !strings.HasPrefix(lib, "/usr/lib/") && !strings.HasPrefix(lib, "/System/Library/") {
					bad = append(bad, lib)
				}
			}
		}
		if len(bad) > 0 {
			sort.Strings(bad)
			return fmt.Errorf("unexpected %s libraries: %v", name, bad)
		}
	}
	return nil
}

func sortedKeys(m map[string]struct{}) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
