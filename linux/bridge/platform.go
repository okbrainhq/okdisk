package bridge

/*
#include <stdlib.h>
#include "platform.h"
*/
import "C"

import (
	"syscall"
	"unsafe"
)

// RenameNoReplace renames from to to and fails with EEXIST instead of replacing anything.
func RenameNoReplace(from, to string) error {
	cFrom, cTo := C.CString(from), C.CString(to)
	defer C.free(unsafe.Pointer(cFrom))
	defer C.free(unsafe.Pointer(cTo))
	return errnoError(C.okd_rename_noreplace(cFrom, cTo))
}

// PublishNewFile creates dir/name (0600, fsynced) with exactly data in one step, so that a crash
// leaves dir either untouched or with the complete file. It fails with EEXIST when the name is
// taken. dir is an absolute path.
func PublishNewFile(dir, name string, data []byte) error {
	cDir, cName, cData := C.CString(dir), C.CString(name), C.CBytes(data)
	defer C.free(unsafe.Pointer(cDir))
	defer C.free(unsafe.Pointer(cName))
	defer C.free(cData)
	return errnoError(C.okd_publish_new_file(cDir, cName, cData, C.size_t(len(data))))
}

func errnoError(rc C.int) error {
	if rc == 0 {
		return nil
	}
	return syscall.Errno(rc)
}
