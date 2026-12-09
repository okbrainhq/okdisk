package testutil

/*
#cgo LDFLAGS: -lsqlite3
#include <sqlite3.h>
#include <stdlib.h>

static int bind_text_transient(sqlite3_stmt *stmt, int idx, const char *s, int n) {
	return sqlite3_bind_text(stmt, idx, s, n, SQLITE_TRANSIENT);
}
static int bind_blob_transient(sqlite3_stmt *stmt, int idx, const void *b, int n) {
	return sqlite3_bind_blob(stmt, idx, b, n, SQLITE_TRANSIENT);
}
*/
import "C"

import (
	"fmt"
	"io"
	"os"
	"unsafe"
)

// DB is a minimal CGo wrapper around libsqlite3 for test assertions and fault injection.
type DB struct {
	db *C.sqlite3
}

// OpenSQLite opens a read-write SQLite database.
func OpenSQLite(path string) (*DB, error) {
	return openSQLiteFlags(path, C.SQLITE_OPEN_READWRITE|C.SQLITE_OPEN_CREATE)
}

// OpenSQLiteRO opens a SQLite database read-only (URI mode=ro).
func OpenSQLiteRO(path string) (*DB, error) {
	uri := "file:" + path + "?mode=ro"
	return openSQLiteFlags(uri, C.SQLITE_OPEN_READONLY|C.SQLITE_OPEN_URI)
}

func openSQLiteFlags(name string, flags C.int) (*DB, error) {
	cname := C.CString(name)
	defer C.free(unsafe.Pointer(cname))
	var db *C.sqlite3
	rc := C.sqlite3_open_v2(cname, &db, flags, nil)
	if rc != C.SQLITE_OK {
		msg := ""
		if db != nil {
			msg = C.GoString(C.sqlite3_errmsg(db))
			C.sqlite3_close(db)
		}
		return nil, fmt.Errorf("sqlite3_open_v2(%q): rc=%d %s", name, int(rc), msg)
	}
	C.sqlite3_busy_timeout(db, 5000)
	return &DB{db: db}, nil
}

// Close closes the database handle.
func (d *DB) Close() error {
	if d == nil || d.db == nil {
		return nil
	}
	rc := C.sqlite3_close(d.db)
	d.db = nil
	if rc != C.SQLITE_OK {
		return fmt.Errorf("sqlite3_close: rc=%d", int(rc))
	}
	return nil
}

func (d *DB) bindArgs(stmt *C.sqlite3_stmt, args []any) error {
	for i, arg := range args {
		idx := C.int(i + 1)
		var rc C.int
		switch v := arg.(type) {
		case nil:
			rc = C.sqlite3_bind_null(stmt, idx)
		case int:
			rc = C.sqlite3_bind_int64(stmt, idx, C.sqlite3_int64(v))
		case int64:
			rc = C.sqlite3_bind_int64(stmt, idx, C.sqlite3_int64(v))
		case uint64:
			rc = C.sqlite3_bind_int64(stmt, idx, C.sqlite3_int64(v))
		case float64:
			rc = C.sqlite3_bind_double(stmt, idx, C.double(v))
		case bool:
			if v {
				rc = C.sqlite3_bind_int64(stmt, idx, 1)
			} else {
				rc = C.sqlite3_bind_int64(stmt, idx, 0)
			}
		case string:
			cs := C.CString(v)
			rc = C.bind_text_transient(stmt, idx, cs, C.int(len(v)))
			C.free(unsafe.Pointer(cs))
		case []byte:
			if len(v) == 0 {
				rc = C.bind_blob_transient(stmt, idx, unsafe.Pointer(&rc), 0)
			} else {
				rc = C.bind_blob_transient(stmt, idx, unsafe.Pointer(&v[0]), C.int(len(v)))
			}
		default:
			return fmt.Errorf("unsupported sqlite arg type %T", arg)
		}
		if rc != C.SQLITE_OK {
			return fmt.Errorf("sqlite3_bind(%d): rc=%d %s", i+1, int(rc), C.GoString(C.sqlite3_errmsg(d.db)))
		}
	}
	return nil
}

// Exec runs a single SQL statement with optional bound parameters.
func (d *DB) Exec(sql string, args ...any) error {
	if len(args) == 0 {
		csql := C.CString(sql)
		defer C.free(unsafe.Pointer(csql))
		var errmsg *C.char
		rc := C.sqlite3_exec(d.db, csql, nil, nil, &errmsg)
		if rc != C.SQLITE_OK {
			msg := ""
			if errmsg != nil {
				msg = C.GoString(errmsg)
				C.sqlite3_free(unsafe.Pointer(errmsg))
			}
			return fmt.Errorf("sqlite3_exec(%q): rc=%d %s", sql, int(rc), msg)
		}
		return nil
	}
	_, _, err := d.QueryCols(sql, args...)
	return err
}

// Query executes a SQL query and returns all rows.
func (d *DB) Query(sql string, args ...any) ([][]any, error) {
	_, rows, err := d.QueryCols(sql, args...)
	return rows, err
}

// QueryCols executes a SQL query and returns column names and rows.
func (d *DB) QueryCols(sql string, args ...any) ([]string, [][]any, error) {
	csql := C.CString(sql)
	defer C.free(unsafe.Pointer(csql))
	var stmt *C.sqlite3_stmt
	rc := C.sqlite3_prepare_v2(d.db, csql, C.int(len(sql)), &stmt, nil)
	if rc != C.SQLITE_OK {
		return nil, nil, fmt.Errorf("sqlite3_prepare_v2(%q): rc=%d %s", sql, int(rc), C.GoString(C.sqlite3_errmsg(d.db)))
	}
	defer C.sqlite3_finalize(stmt)

	if err := d.bindArgs(stmt, args); err != nil {
		return nil, nil, err
	}

	ncol := int(C.sqlite3_column_count(stmt))
	cols := make([]string, ncol)
	for i := 0; i < ncol; i++ {
		cols[i] = C.GoString(C.sqlite3_column_name(stmt, C.int(i)))
	}

	var rows [][]any
	for {
		step := C.sqlite3_step(stmt)
		if step == C.SQLITE_DONE {
			break
		}
		if step != C.SQLITE_ROW {
			return nil, nil, fmt.Errorf("sqlite3_step(%q): rc=%d %s", sql, int(step), C.GoString(C.sqlite3_errmsg(d.db)))
		}
		row := make([]any, ncol)
		for i := 0; i < ncol; i++ {
			ci := C.int(i)
			switch C.sqlite3_column_type(stmt, ci) {
			case C.SQLITE_NULL:
				row[i] = nil
			case C.SQLITE_INTEGER:
				row[i] = int64(C.sqlite3_column_int64(stmt, ci))
			case C.SQLITE_FLOAT:
				row[i] = float64(C.sqlite3_column_double(stmt, ci))
			case C.SQLITE_TEXT:
				n := C.sqlite3_column_bytes(stmt, ci)
				p := C.sqlite3_column_text(stmt, ci)
				if p == nil || n == 0 {
					row[i] = ""
				} else {
					row[i] = C.GoStringN((*C.char)(unsafe.Pointer(p)), n)
				}
			case C.SQLITE_BLOB:
				n := C.sqlite3_column_bytes(stmt, ci)
				p := C.sqlite3_column_blob(stmt, ci)
				if p == nil || n == 0 {
					row[i] = []byte{}
				} else {
					row[i] = C.GoBytes(p, n)
				}
			}
		}
		rows = append(rows, row)
	}
	return cols, rows, nil
}

// IntegrityCheck copies the database to a temporary file and runs PRAGMA integrity_check.
func DBIntegrityCheck(dbPath string) string {
	tmp, err := os.CreateTemp("", "okdisk-dbcheck-*.db")
	if err != nil {
		return fmt.Sprintf("error: %v", err)
	}
	cp := tmp.Name()
	defer os.Remove(cp)

	src, err := os.Open(dbPath)
	if err != nil {
		_ = tmp.Close()
		return fmt.Sprintf("error: %v", err)
	}
	_, copyErr := io.Copy(tmp, src)
	_ = src.Close()
	_ = tmp.Close()
	if copyErr != nil {
		return fmt.Sprintf("error: %v", copyErr)
	}

	db, err := OpenSQLite(cp)
	if err != nil {
		return fmt.Sprintf("error: %v", err)
	}
	defer db.Close()
	rows, err := db.Query("PRAGMA integrity_check")
	if err != nil {
		return fmt.Sprintf("error: %v", err)
	}
	if len(rows) == 0 || len(rows[0]) == 0 {
		return "error: empty integrity_check"
	}
	return fmt.Sprint(rows[0][0])
}

// DBIntegrityCheckRO runs PRAGMA integrity_check directly via read-only URI open.
func DBIntegrityCheckRO(dbPath string) (string, error) {
	db, err := OpenSQLiteRO(dbPath)
	if err != nil {
		return "", err
	}
	defer db.Close()
	rows, err := db.Query("PRAGMA integrity_check")
	if err != nil {
		return "", err
	}
	if len(rows) == 0 || len(rows[0]) == 0 {
		return "", fmt.Errorf("empty integrity_check")
	}
	return fmt.Sprint(rows[0][0]), nil
}
