//go:build linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

const (
	evictionMethod    = "POSIX_FADV_DONTNEED"
	posixFadvDontNeed = 4
)

func makeCold(paths []string) error {
	pageSize := int64(os.Getpagesize())
	if pageSize <= 0 {
		pageSize = 4096
	}
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		st, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return err
		}
		size := st.Size()
		if size == 0 {
			_ = f.Close()
			continue
		}
		_, _, errno := syscall.Syscall6(syscall.SYS_FADVISE64, f.Fd(), 0, 0, posixFadvDontNeed, 0, 0)
		if errno != 0 {
			_ = f.Close()
			return fmt.Errorf("fadvise64(%s): %w", filepath.Base(p), errno)
		}
		mapped, err := syscall.Mmap(int(f.Fd()), 0, int(size), syscall.PROT_READ, syscall.MAP_SHARED)
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("mmap(%s): %w", filepath.Base(p), err)
		}
		npages := (size + pageSize - 1) / pageSize
		pages := make([]byte, npages)
		_, _, errno = syscall.Syscall(
			syscall.SYS_MINCORE,
			uintptr(unsafe.Pointer(&mapped[0])),
			uintptr(size),
			uintptr(unsafe.Pointer(&pages[0])),
		)
		_ = syscall.Munmap(mapped)
		if errno != 0 {
			return fmt.Errorf("mincore(%s): %w", filepath.Base(p), errno)
		}
		resident := 0
		for _, b := range pages {
			if b&1 != 0 {
				resident++
			}
		}
		if resident != 0 {
			return fmt.Errorf("%d/%d pages still cached for %s", resident, len(pages), filepath.Base(p))
		}
	}
	return nil
}
