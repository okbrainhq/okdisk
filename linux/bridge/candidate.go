package bridge

/*
#cgo LDFLAGS: -lsqlite3
#include <sqlite3.h>
#include <stdlib.h>

static int okd_open_candidate_ro(const char *path, sqlite3 **db) {
    int flags = SQLITE_OPEN_READONLY;
#ifdef SQLITE_OPEN_NOFOLLOW
    flags |= SQLITE_OPEN_NOFOLLOW;
#endif
    int rc = sqlite3_open_v2(path, db, flags, NULL);
    if (rc != SQLITE_OK) {
        if (*db) {
            sqlite3_close(*db);
            *db = NULL;
        }
        return rc;
    }
    sqlite3_busy_timeout(*db, 1000);
    sqlite3_exec(*db, "PRAGMA query_only = ON;", NULL, NULL, NULL);
    return SQLITE_OK;
}
*/
import "C"

import (
	"strconv"
	"unsafe"
)

// CandidateMeta is what the admin site shows about a recovery candidate.
type CandidateMeta struct {
	Readable   bool           `json:"readable"`
	CatalogID  string         `json:"catalog_id,omitempty"`
	Kind       string         `json:"kind,omitempty"`
	Complete   *bool          `json:"complete,omitempty"`
	RebuiltAt  *int64         `json:"rebuilt_at,omitempty"`
	StoreCount int            `json:"store_count"`
	DirCount   int            `json:"dir_count"`
	DirStates  map[string]int `json:"dir_states,omitempty"`
}

// InspectCandidate reads the summary of a recovery candidate. It never writes and never follows a
// symlink.
func InspectCandidate(path string) CandidateMeta {
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))

	var db *C.sqlite3
	if C.okd_open_candidate_ro(cpath, &db) != C.SQLITE_OK || db == nil {
		return CandidateMeta{Readable: false}
	}
	defer C.sqlite3_close(db)

	meta := CandidateMeta{
		Readable:  true,
		DirStates: map[string]int{},
	}

	// Read meta key/values
	if rows, ok := queryKeyValue(db, "SELECT key, value FROM meta WHERE key IN ('catalog_id','kind','rebuild_complete','rebuilt_at')"); ok {
		if v, exists := rows["catalog_id"]; exists {
			meta.CatalogID = v
		}
		if v, exists := rows["kind"]; exists {
			meta.Kind = v
		}
		if v, exists := rows["rebuild_complete"]; exists {
			b := v == "1"
			meta.Complete = &b
		}
		if v, exists := rows["rebuilt_at"]; exists {
			if ts, err := strconv.ParseInt(v, 10, 64); err == nil && ts > 0 {
				meta.RebuiltAt = &ts
			}
		}
	} else {
		return CandidateMeta{Readable: false}
	}

	if n, ok := queryCount(db, "SELECT COUNT(*) FROM stores"); ok {
		meta.StoreCount = n
	} else {
		return CandidateMeta{Readable: false}
	}

	if states, total, ok := queryDirStates(db); ok {
		meta.DirCount = total
		meta.DirStates = states
	} else {
		return CandidateMeta{Readable: false}
	}

	return meta
}

func queryKeyValue(db *C.sqlite3, sqlStr string) (map[string]string, bool) {
	csql := C.CString(sqlStr)
	defer C.free(unsafe.Pointer(csql))
	var st *C.sqlite3_stmt
	if C.sqlite3_prepare_v2(db, csql, -1, &st, nil) != C.SQLITE_OK {
		return nil, false
	}
	defer C.sqlite3_finalize(st)
	out := map[string]string{}
	for {
		rc := C.sqlite3_step(st)
		if rc == C.SQLITE_ROW {
			k := C.sqlite3_column_text(st, 0)
			v := C.sqlite3_column_text(st, 1)
			if k != nil && v != nil {
				out[C.GoString((*C.char)(unsafe.Pointer(k)))] = C.GoString((*C.char)(unsafe.Pointer(v)))
			}
			continue
		}
		if rc == C.SQLITE_DONE {
			return out, true
		}
		return nil, false
	}
}

func queryCount(db *C.sqlite3, sqlStr string) (int, bool) {
	csql := C.CString(sqlStr)
	defer C.free(unsafe.Pointer(csql))
	var st *C.sqlite3_stmt
	if C.sqlite3_prepare_v2(db, csql, -1, &st, nil) != C.SQLITE_OK {
		return 0, false
	}
	defer C.sqlite3_finalize(st)
	if C.sqlite3_step(st) == C.SQLITE_ROW {
		return int(C.sqlite3_column_int64(st, 0)), true
	}
	return 0, false
}

func queryDirStates(db *C.sqlite3) (map[string]int, int, bool) {
	csql := C.CString("SELECT state, COUNT(*) FROM dirs GROUP BY state")
	defer C.free(unsafe.Pointer(csql))
	var st *C.sqlite3_stmt
	if C.sqlite3_prepare_v2(db, csql, -1, &st, nil) != C.SQLITE_OK {
		return nil, 0, false
	}
	defer C.sqlite3_finalize(st)
	states := map[string]int{}
	total := 0
	for {
		rc := C.sqlite3_step(st)
		if rc == C.SQLITE_ROW {
			k := C.sqlite3_column_text(st, 0)
			n := int(C.sqlite3_column_int64(st, 1))
			name := "unknown"
			if k != nil {
				name = C.GoString((*C.char)(unsafe.Pointer(k)))
			}
			states[name] = n
			total += n
			continue
		}
		if rc == C.SQLITE_DONE {
			return states, total, true
		}
		return nil, 0, false
	}
}
