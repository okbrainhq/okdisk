package testutil

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
)

var (
	faultShimOnce sync.Once
	faultShimPath string
	faultShimErr  error

	crashShimOnce sync.Once
	crashShimPath string
	crashShimErr  error
)

func findCC() string {
	if cc := os.Getenv("CC"); cc != "" {
		if p, err := exec.LookPath(cc); err == nil {
			return p
		}
	}
	for _, name := range []string{"cc", "gcc", "clang"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

// BuildFaultShim compiles linux/tests/durability_fault_shim.c into a shared library once per process.
func BuildFaultShim() (string, error) {
	faultShimOnce.Do(func() {
		cc := findCC()
		if cc == "" {
			faultShimErr = fmt.Errorf("no C compiler found")
			return
		}
		dir, err := os.MkdirTemp("", "okdisk-dfault-shim-")
		if err != nil {
			faultShimErr = err
			return
		}
		src := filepath.Join(RepoRoot(), "linux", "tests", "durability_fault_shim.c")
		so := filepath.Join(dir, "shim.so")
		out, err := exec.Command(cc, "-shared", "-fPIC", "-O1", "-o", so, src, "-ldl").CombinedOutput()
		if err != nil {
			_ = os.RemoveAll(dir)
			faultShimErr = fmt.Errorf("compile fault shim: %v\n%s", err, string(out))
			return
		}
		faultShimPath = so
	})
	return faultShimPath, faultShimErr
}

// BuildCrashShim compiles linux/tests/durability_crash_shim.c into a shared library once per process.
func BuildCrashShim() (string, error) {
	crashShimOnce.Do(func() {
		cc := findCC()
		if cc == "" {
			crashShimErr = fmt.Errorf("no C compiler found")
			return
		}
		dir, err := os.MkdirTemp("", "okdisk-crash-shim-")
		if err != nil {
			crashShimErr = err
			return
		}
		src := filepath.Join(RepoRoot(), "linux", "tests", "durability_crash_shim.c")
		so := filepath.Join(dir, "durability_crash_shim.so")
		out, err := exec.Command(cc, "-shared", "-fPIC", "-O1", "-Wall", "-Wextra", "-o", so, src, "-ldl").CombinedOutput()
		if err != nil {
			_ = os.RemoveAll(dir)
			crashShimErr = fmt.Errorf("compile crash shim: %v\n%s", err, string(out))
			return
		}
		crashShimPath = so
	})
	return crashShimPath, crashShimErr
}
