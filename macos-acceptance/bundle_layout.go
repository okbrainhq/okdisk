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

// ClientDirs and ClientFiles define the exact layout expected in the signed browser-only Client bundle.
var ClientDirs = map[string]struct{}{
	"Contents":                {},
	"Contents/MacOS":          {},
	"Contents/Helpers":        {},
	"Contents/Resources":      {},
	"Contents/_CodeSignature": {},
}

var ClientFiles = map[string]struct{}{
	"Contents/Info.plist":                   {},
	"Contents/MacOS/OKDiskClient":           {},
	"Contents/Helpers/okdisk-client":        {},
	"Contents/Resources/OKDiskClient.icns":  {},
	"Contents/_CodeSignature/CodeResources": {},
}

// VerifyClientLayout walks only expected real directories inside app without ever accepting or following symlinks.
func VerifyClientLayout(app string) error {
	pending := []string{app}
	seen := make(map[string]struct{}, len(ClientDirs)+len(ClientFiles))

	for len(pending) > 0 {
		dir := pending[len(pending)-1]
		pending = pending[:len(pending)-1]

		entries, err := os.ReadDir(dir)
		if err != nil {
			return fmt.Errorf("read Client bundle directory %s: %w", dir, err)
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

			if _, ok := ClientDirs[relPosix]; ok {
				if mode&os.ModeSymlink != 0 || !mode.IsDir() {
					return fmt.Errorf("expected a directory: %s", fullPath)
				}
				pending = append(pending, fullPath)
			} else if _, ok := ClientFiles[relPosix]; ok {
				if mode&os.ModeSymlink != 0 || !mode.IsRegular() {
					return fmt.Errorf("expected a regular file: %s", fullPath)
				}
			} else {
				return fmt.Errorf("unexpected Client bundle entry: %s", fullPath)
			}
			seen[relPosix] = struct{}{}
		}
	}

	var missing []string
	for p := range ClientDirs {
		if _, ok := seen[p]; !ok {
			missing = append(missing, p)
		}
	}
	for p := range ClientFiles {
		if _, ok := seen[p]; !ok {
			missing = append(missing, p)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("missing Client bundle entries in %s: %v", app, missing)
	}
	return nil
}

// VerifyClientLinks checks that the bundled okdisk-client helper links only against libSystem.B.dylib.
func VerifyClientLinks(app string) error {
	helper := filepath.Join(app, "Contents", "Helpers", "okdisk-client")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "/usr/bin/otool", "-L", helper)
	out, err := cmd.Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return fmt.Errorf("otool -L %s failed: %w: %s", helper, err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return fmt.Errorf("otool -L %s failed: %w", helper, err)
	}

	libraries := make(map[string]struct{})
	for _, line := range strings.Split(string(out), "\n") {
		if idx := strings.Index(line, " (compatibility version"); idx >= 0 {
			lib := strings.TrimSpace(line[:idx])
			libraries[lib] = struct{}{}
		}
	}

	if len(libraries) != 1 {
		return fmt.Errorf("unexpected Client helper libraries: %v", sortedKeys(libraries))
	}
	if _, ok := libraries["/usr/lib/libSystem.B.dylib"]; !ok {
		return fmt.Errorf("unexpected Client helper libraries: %v", sortedKeys(libraries))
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
