//go:build darwin

package main

/*
#include <errno.h>
#include <stdlib.h>
#include <sys/mman.h>
#include <unistd.h>

static int evict_and_check_darwin(int fd, size_t size, size_t *out_resident, size_t *out_pages, int *out_errno) {
	if (size == 0) {
		*out_resident = 0;
		*out_pages = 0;
		return 0;
	}
	long page_size = sysconf(_SC_PAGESIZE);
	if (page_size <= 0) {
		page_size = 4096;
	}
	size_t npages = (size + (size_t)page_size - 1) / (size_t)page_size;
	char *pages = (char *)calloc(npages, 1);
	if (!pages) {
		*out_errno = ENOMEM;
		return -1;
	}
	void *addr = mmap(NULL, size, PROT_READ, MAP_SHARED, fd, 0);
	if (addr == MAP_FAILED) {
		*out_errno = errno;
		free(pages);
		return -2;
	}
	int rc = 0;
	if (msync(addr, size, MS_SYNC | MS_INVALIDATE) != 0) {
		*out_errno = errno;
		rc = -3;
	} else if (mincore(addr, size, pages) != 0) {
		*out_errno = errno;
		rc = -4;
	} else {
		size_t resident = 0;
		for (size_t i = 0; i < npages; i++) {
			if (pages[i] & 1) {
				resident++;
			}
		}
		*out_resident = resident;
		*out_pages = npages;
	}
	munmap(addr, size);
	free(pages);
	return rc;
}
*/
import "C"

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

const evictionMethod = "msync(MS_SYNC | MS_INVALIDATE)"

func makeCold(paths []string) error {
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
		var resident, npages C.size_t
		var cerr C.int
		rc := C.evict_and_check_darwin(C.int(f.Fd()), C.size_t(st.Size()), &resident, &npages, &cerr)
		_ = f.Close()
		if rc != 0 {
			return fmt.Errorf("makeCold(%s) rc=%d: %w", filepath.Base(p), int(rc), syscall.Errno(cerr))
		}
		if resident != 0 {
			return fmt.Errorf("%d/%d pages still cached for %s", uint64(resident), uint64(npages), filepath.Base(p))
		}
	}
	return nil
}
