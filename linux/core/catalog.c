/* catalog.c - STATE directory, state lock and the SQLite index. */
#include "okd.h"
#include <errno.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdlib.h>
#include <string.h>
#include <sys/file.h>
#include <sys/stat.h>
#include <unistd.h>

/* schema v2 additions (also created by the v1 -> v2 migration) */
#define V2_TABLES                                                                                                 \
    "CREATE TABLE folders(dir_id TEXT NOT NULL, path TEXT NOT NULL, generation INTEGER NOT NULL,"               \
    " PRIMARY KEY(dir_id, path));"                                                                              \
    "CREATE TABLE trash(dir_id TEXT NOT NULL, trash_id TEXT NOT NULL, kind TEXT NOT NULL, path TEXT NOT NULL,"   \
    " generation INTEGER NOT NULL, object TEXT NOT NULL, size INTEGER NOT NULL,"                                \
    " PRIMARY KEY(dir_id, trash_id, kind, path));"                                                              \
    "CREATE TABLE trash_items(dir_id TEXT NOT NULL, trash_id TEXT NOT NULL, kind TEXT NOT NULL,"                 \
    " path TEXT NOT NULL, generation INTEGER NOT NULL, time INTEGER NOT NULL, PRIMARY KEY(dir_id, trash_id));"  \
    "CREATE INDEX trash_items_id ON trash_items(trash_id);"

#define ATTR_COLUMN "attrs TEXT NOT NULL DEFAULT ''"
static const char *MIGRATE_V2 =
    "ALTER TABLE entries ADD COLUMN " ATTR_COLUMN ";"
    "ALTER TABLE folders ADD COLUMN " ATTR_COLUMN ";"
    "ALTER TABLE trash ADD COLUMN " ATTR_COLUMN ";"
    "UPDATE meta SET value='3' WHERE key='schema_version';";

static const char *SCHEMA =
    "CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);"
    "CREATE TABLE stores(store_id TEXT PRIMARY KEY, path TEXT UNIQUE, root_ino INTEGER NOT NULL DEFAULT 0,"
    " root_dev INTEGER NOT NULL DEFAULT 0, registered_at INTEGER NOT NULL DEFAULT 0);"
    "CREATE TABLE dirs(dir_id TEXT PRIMARY KEY, name TEXT NOT NULL, replicas INTEGER NOT NULL,"
    " epoch INTEGER NOT NULL, head_gen INTEGER NOT NULL, head_hash TEXT NOT NULL, state TEXT NOT NULL,"
    " detail TEXT NOT NULL DEFAULT '', trash_id TEXT NOT NULL DEFAULT '', trashed_gen INTEGER NOT NULL DEFAULT 0,"
    " trashed_at INTEGER NOT NULL DEFAULT 0);"
    "CREATE INDEX dirs_name ON dirs(name);"
    "CREATE TABLE members(dir_id TEXT NOT NULL, pos INTEGER NOT NULL, store_id TEXT NOT NULL,"
    " PRIMARY KEY(dir_id, pos));"
    "CREATE TABLE retired(dir_id TEXT NOT NULL, store_id TEXT NOT NULL, epoch INTEGER NOT NULL,"
    " generation INTEGER NOT NULL, fenced INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(dir_id, store_id, epoch));"
    "CREATE TABLE entries(dir_id TEXT NOT NULL, path TEXT NOT NULL, generation INTEGER NOT NULL,"
    " object TEXT NOT NULL, size INTEGER NOT NULL, deleted INTEGER NOT NULL, PRIMARY KEY(dir_id, path));"
    "CREATE TABLE idem(dir_id TEXT NOT NULL, key TEXT NOT NULL, generation INTEGER NOT NULL, txid TEXT NOT NULL,"
    " op TEXT NOT NULL, path TEXT NOT NULL, object TEXT NOT NULL, size INTEGER NOT NULL,"
    " PRIMARY KEY(dir_id, key));"
    "CREATE TABLE pending(dir_id TEXT PRIMARY KEY, txid TEXT NOT NULL, generation INTEGER NOT NULL,"
    " record TEXT NOT NULL, record_hash TEXT NOT NULL, created_at INTEGER NOT NULL);"
    "CREATE TABLE transitions(id TEXT PRIMARY KEY, dir_id TEXT NOT NULL, old_store TEXT NOT NULL,"
    " new_store TEXT NOT NULL, phase TEXT NOT NULL, base_gen INTEGER NOT NULL, base_hash TEXT NOT NULL,"
    " old_available INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL);"
    "CREATE TABLE cleanup_plans(id TEXT PRIMARY KEY, created_at INTEGER NOT NULL, fingerprint TEXT NOT NULL,"
    " items TEXT NOT NULL, state TEXT NOT NULL);"
    "CREATE TABLE rebuild_report(dir_id TEXT PRIMARY KEY, report TEXT NOT NULL);"
    V2_TABLES;

void ctx_warn(okd_ctx *c, const char *code, const char *fmt, ...) {
    char msg[512];
    va_list ap;
    va_start(ap, fmt);
    vsnprintf(msg, sizeof msg, fmt, ap);
    va_end(ap);
    if (c->nwarn++) buf_put(&c->warnings, ",", 1);
    buf_puts(&c->warnings, "{\"code\":");
    json_escape(&c->warnings, code);
    buf_puts(&c->warnings, ",\"message\":");
    json_escape(&c->warnings, msg);
    buf_puts(&c->warnings, "}");
}

/* ---------------- sqlite helpers ---------------- */

int db_exec(okd_ctx *c, const char *sql) {
    char *msg = NULL;
    int rc = sqlite3_exec(c->db, sql, NULL, NULL, &msg);
    if (rc != SQLITE_OK) {
        /* SQLITE_FULL: the STATE filesystem is full (ENOSPC/EDQUOT on the db or its journal) */
        okd_fail(&c->err, (rc & 0xff) == SQLITE_FULL ? "no_space" : "io_error", "database: %s", msg ? msg : "error");
        sqlite3_free(msg);
        return -1;
    }
    return 0;
}
int db_begin(okd_ctx *c) { return db_exec(c, "BEGIN IMMEDIATE"); }
int db_commit(okd_ctx *c) {
    if (okd_failpoint("db_commit")) {
        db_rollback(c);
        return okd_fail(&c->err, "io_error", "database: injected commit failure");
    }
    return db_exec(c, "COMMIT");
}
void db_rollback(okd_ctx *c) { sqlite3_exec(c->db, "ROLLBACK", NULL, NULL, NULL); }

/* A write statement failed inside a transaction: capture SQLite's own message before the rollback
 * replaces it ("cannot rollback - no transaction is active"), roll back, and keep a full STATE
 * filesystem (SQLITE_FULL: ENOSPC/EDQUOT on the db or its journal) recognisable as no_space. */
int db_step_failed(okd_ctx *c, int rc, const char *what) {
    char msg[256];
    /* a later prepare/finalize may already have reset the connection's message: fall back to
     * the generic text of the failing statement's own code */
    snprintf(msg, sizeof msg, "%s",
             (sqlite3_errcode(c->db) & 0xff) == (rc & 0xff) ? sqlite3_errmsg(c->db) : sqlite3_errstr(rc));
    db_rollback(c);
    return okd_fail(&c->err, (rc & 0xff) == SQLITE_FULL ? "no_space" : "io_error", "%s: %s", what, msg);
}

/* One step of a read query: 1 = row, 0 = done, -1 = the read failed (c->err set). A failed read is
 * never an empty result: callers must not turn it into "absent" (not_found, no stores, no pending). */
int db_row(okd_ctx *c, sqlite3_stmt *st, const char *what) {
    int rc = sqlite3_step(st);
    if (rc == SQLITE_ROW) return 1;
    if (rc == SQLITE_DONE) return 0;
    db_fail(&c->err, c->db, rc, "catalog database read", what);
    return -1;
}

/* Did an OS read/write of db's main file fail in this process? SQLite's unix VFS turns EIO on a
 * page read into SQLITE_IOERR_CORRUPTFS and the b-tree layer then reports the page as malformed
 * (SQLITE_CORRUPT): without this, a transient media error would read as a damaged database. */
int db_os_error(sqlite3 *db) {
    int e = 0;
    return db && sqlite3_file_control(db, "main", SQLITE_FCNTL_LAST_ERRNO, &e) == SQLITE_OK && e != 0 ? e : 0;
}

/* The okdisk error code for a failed SQLite call on db: a damaged file is "corrupt", a lock
 * "locked", a full STATE filesystem "no_space"; every other failure (EIO, NOMEM, CANTOPEN, ...) is
 * "io_error", never a verdict about the data. "corrupt" is only reported when no OS error on the
 * database file explains it. */
const char *db_err_code(sqlite3 *db, int rc) {
    int primary = rc & 0xff;
    if (primary == SQLITE_CORRUPT || primary == SQLITE_NOTADB) return db_os_error(db) ? "io_error" : "corrupt";
    return primary == SQLITE_BUSY || primary == SQLITE_LOCKED ? "locked"
         : primary == SQLITE_FULL                             ? "no_space"
                                                              : "io_error";
}

/* Report a failed prepare/step of db with SQLite's own message (or the generic text of rc when
 * the connection's message already belongs to a later call). Always returns -1. */
int db_fail(okd_err *e, sqlite3 *db, int rc, const char *what, const char *detail) {
    const char *msg = db && (sqlite3_errcode(db) & 0xff) == (rc & 0xff) ? sqlite3_errmsg(db) : sqlite3_errstr(rc);
    const char *code = db_err_code(db, rc);
    int oe = (rc & 0xff) == SQLITE_CORRUPT || (rc & 0xff) == SQLITE_NOTADB ? db_os_error(db) : 0;
    if (oe)
        return okd_fail(e, code, "%s%s%s%s: %s (after an OS error on the database file: %s)", what, detail ? " (" : "",
                        detail ? detail : "", detail ? ")" : "", msg, strerror(oe));
    if (detail && *detail) return okd_fail(e, code, "%s (%s): %s", what, detail, msg);
    return okd_fail(e, code, "%s: %s", what, msg);
}

sqlite3_stmt *db_prep(okd_ctx *c, const char *sql) {
    sqlite3_stmt *st = NULL;
    int rc = sqlite3_prepare_v2(c->db, sql, -1, &st, NULL);
    if (rc != SQLITE_OK) {
        db_fail(&c->err, c->db, rc, "database prepare", NULL);
        sqlite3_finalize(st);
        return NULL;
    }
    return st;
}

/* 0 found, -1 genuinely absent (no row), -2 the read failed (sqlite3_errcode(db) says why). */
int db_meta_get(sqlite3 *db, const char *key, char *out, size_t n) {
    sqlite3_stmt *st = NULL;
    if (sqlite3_prepare_v2(db, "SELECT value FROM meta WHERE key=?", -1, &st, NULL) != SQLITE_OK) {
        sqlite3_finalize(st);
        return -2;
    }
    sqlite3_bind_text(st, 1, key, -1, SQLITE_TRANSIENT);
    int step = sqlite3_step(st), rc = -2;
    if (step == SQLITE_ROW) {
        const unsigned char *v = sqlite3_column_text(st, 0);
        snprintf(out, n, "%s", v ? (const char *)v : "");
        rc = 0;
    } else if (step == SQLITE_DONE) {
        rc = -1;
    }
    sqlite3_finalize(st);
    return rc;
}

int db_meta_set(sqlite3 *db, const char *key, const char *val) {
    sqlite3_stmt *st = NULL;
    if (sqlite3_prepare_v2(db, "INSERT OR REPLACE INTO meta(key,value) VALUES(?,?)", -1, &st, NULL) != SQLITE_OK)
        return -1;
    sqlite3_bind_text(st, 1, key, -1, SQLITE_TRANSIENT);
    sqlite3_bind_text(st, 2, val, -1, SQLITE_TRANSIENT);
    int rc = sqlite3_step(st) == SQLITE_DONE ? 0 : -1;
    sqlite3_finalize(st);
    return rc;
}

int db_schema_create(sqlite3 *db, okd_err *e) {
    char *msg = NULL;
    char ver[16];
    snprintf(ver, sizeof ver, "%d", OKD_SCHEMA_VERSION);
    if (sqlite3_exec(db, "PRAGMA journal_mode=DELETE; PRAGMA synchronous=FULL; BEGIN;", NULL, NULL, &msg) != SQLITE_OK ||
        sqlite3_exec(db, SCHEMA, NULL, NULL, &msg) != SQLITE_OK ||
        sqlite3_exec(db, MIGRATE_V2, NULL, NULL, &msg) != SQLITE_OK || db_meta_set(db, "schema_version", ver) ||
        sqlite3_exec(db, "COMMIT", NULL, NULL, &msg) != SQLITE_OK) {
        okd_fail(e, "io_error", "create schema: %s", msg ? msg : sqlite3_errmsg(db));
        sqlite3_free(msg);
        return -1;
    }
    return 0;
}

static int db_configure(sqlite3 *db, int readonly) {
    sqlite3_busy_timeout(db, 10000);
    if (readonly) return 0;
    return sqlite3_exec(db, "PRAGMA journal_mode=DELETE; PRAGMA synchronous=FULL;", NULL, NULL, NULL) == SQLITE_OK
               ? 0
               : -1;
}

/* ---------------- state ---------------- */

/* flock the already-open state lock fd (LOCK_SH or LOCK_EX), polling up to OKDISK_LOCK_TIMEOUT_MS.
 * Converting an existing lock is not atomic on Linux: callers must re-check what they rely on. */
static int state_flock(okd_ctx *c, int mode) {
    const char *t = getenv("OKDISK_LOCK_TIMEOUT_MS");
    long timeout = t ? atol(t) : 30000;
    for (long waited = 0;; waited += 50) {
        if (flock(c->lock_fd, mode | LOCK_NB) == 0) return 0;
        if (errno != EWOULDBLOCK && errno != EINTR)
            return okd_fail(&c->err, "io_error", "flock state: %s", strerror(errno));
        if (waited >= timeout)
            return okd_fail(&c->err, "locked", "another okdisk process holds the state lock");
        usleep(50000);
    }
}

int ctx_lock_state(okd_ctx *c, int exclusive) {
    if (c->lock_fd < 0) {
        c->lock_fd = open(c->lock_path, O_RDWR | O_CREAT | O_NOFOLLOW | O_CLOEXEC, 0600);
        if (c->lock_fd < 0) return okd_fail(&c->err, "io_error", "open state lock: %s", strerror(errno));
    }
    if (state_flock(c, exclusive ? LOCK_EX : LOCK_SH)) return -1;
    /* test hook: hold the lock for a while to exercise competing writers */
    const char *hold = getenv("OKDISK_TEST_HOLD_LOCK_MS");
    if (hold && exclusive) usleep((useconds_t)atol(hold) * 1000);
    return 0;
}

/* Read the schema through db. Returns SQLITE_OK, or the extended result code of the failure. */
static int db_probe(sqlite3 *db) {
    sqlite3_stmt *st = NULL;
    int rc = sqlite3_prepare_v2(db, "SELECT count(*) FROM sqlite_master", -1, &st, NULL);
    if (rc == SQLITE_OK) rc = sqlite3_step(st);
    int ext = rc == SQLITE_OK || rc == SQLITE_ROW ? SQLITE_OK : sqlite3_extended_errcode(db);
    sqlite3_finalize(st);
    return ext;
}

/* Open path with flags and probe it. Returns the probe result; *out is the open handle (or NULL). */
static int open_probe(const char *path, int flags, sqlite3 **out) {
    *out = NULL;
    if (sqlite3_open_v2(path, out, flags | SQLITE_OPEN_NOFOLLOW, NULL) != SQLITE_OK) {
        int rc = *out ? sqlite3_extended_errcode(*out) : SQLITE_CANTOPEN;
        sqlite3_close(*out);
        *out = NULL;
        return rc ? rc : SQLITE_CANTOPEN;
    }
    sqlite3_busy_timeout(*out, 10000);
    return db_probe(*out);
}

static int sqlite_header_ok(const char *path) {
    char hdr[16];
    int fd = open(path, O_RDONLY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0) return 0;
    ssize_t n = read(fd, hdr, sizeof hdr);
    close(fd);
    return n == (ssize_t)sizeof hdr && memcmp(hdr, "SQLite format 3", 16) == 0;
}

/* Hot-journal recovery for the LIVE catalog only (c->db_path inside this STATE).
 *
 * A writer killed inside a SQLite transaction leaves STATE/okdisk.db-journal "hot". A read-only
 * connection cannot roll it back and fails with SQLITE_READONLY_ROLLBACK. Writers hold the state lock
 * exclusively for their whole run, so a hot journal seen under the shared lock always belongs to a
 * dead process. Recovery: give up the shared lock, take the state lock exclusively (so no okdisk
 * writer or reader runs), re-check on a fresh read-only connection, and only if the journal is still
 * hot, open a short-lived read-write connection (no CREATE, no FOLLOW, no PRAGMAs) and read the
 * schema. SQLite then performs its normal hot-journal rollback under its own file locks and deletes
 * the journal itself; nothing is deleted here. Then return to the caller's lock mode.
 *
 * Never used for candidates (rebuild/promote open those elsewhere). Refuses, without writing, when
 * the database is not a singly linked regular SQLite file, when the journal is not a singly linked
 * regular file, or when the database or the state directory is not writable. Returns 0 when the caller should re-open, -1 with c->err set. */
static int recover_hot_journal(okd_ctx *c, int held_exclusive) {
    int rc = -1;
    sqlite3 *db = NULL;
    if (!held_exclusive) {
        flock(c->lock_fd, LOCK_UN);
        if (state_flock(c, LOCK_EX)) return -1;
    }
    int probe = open_probe(c->db_path, SQLITE_OPEN_READONLY, &db);
    sqlite3_close(db);
    db = NULL;
    if (probe != SQLITE_READONLY_ROLLBACK) {
        rc = 0; /* recovered by another process meanwhile, or a different problem the caller reports */
        goto out;
    }
    struct stat st;
    size_t jn = strlen(c->db_path) + 16;
    char *journal = malloc(jn);
    snprintf(journal, jn, "%s-journal", c->db_path);
    int jl = lstat(journal, &st);
    int jmissing = jl != 0 && errno == ENOENT;
    int jok = jl == 0 && S_ISREG(st.st_mode) && st.st_nlink == 1;
    free(journal);
    if (jmissing) {
        rc = 0;
        goto out;
    }
    /* a hard link would let the rollback modify another catalog path as well */
    if (!jok || lstat(c->db_path, &st) != 0 || !S_ISREG(st.st_mode) || st.st_nlink != 1) {
        okd_fail(&c->err, "unsafe_path", "catalog database or its rollback journal is not a regular, singly linked "
                                         "file; interrupted transaction not rolled back");
        goto out;
    }
    if (!sqlite_header_ok(c->db_path)) {
        okd_fail(&c->err, "corrupt",
                 "catalog database is not a valid SQLite file; its interrupted transaction was not rolled back");
        goto out;
    }
    /* rollback rewrites the database and deletes the journal: both must be possible before we start */
    if (access(c->db_path, W_OK) != 0 || access(c->state_dir, W_OK) != 0) {
        okd_fail(&c->err, "io_error",
                 "catalog has an interrupted transaction that cannot be rolled back: %s is not writable",
                 access(c->db_path, W_OK) != 0 ? "the database" : "the state directory");
        goto out;
    }
    if (sqlite3_open_v2(c->db_path, &db, SQLITE_OPEN_READWRITE | SQLITE_OPEN_NOFOLLOW, NULL) != SQLITE_OK ||
        sqlite3_db_readonly(db, "main") != 0) {
        okd_fail(&c->err, "io_error",
                 "catalog has an interrupted transaction that cannot be rolled back: database is not writable (%s)",
                 db ? sqlite3_errmsg(db) : "open failed");
        goto out;
    }
    sqlite3_busy_timeout(db, 10000);
    probe = db_probe(db);
    if (probe != SQLITE_OK) {
        int primary = probe & 0xff;
        okd_fail(&c->err, primary == SQLITE_CORRUPT || primary == SQLITE_NOTADB ? "corrupt" : "io_error",
                 "roll back interrupted catalog transaction: %s", sqlite3_errmsg(db));
        goto out;
    }
    ctx_warn(c, "catalog_recovered",
             "rolled back an interrupted catalog transaction (hot journal) left by a killed process");
    rc = 0;
out:
    sqlite3_close(db);
    if (!held_exclusive && rc == 0 && state_flock(c, LOCK_SH)) return -1; /* "locked" */
    return rc; /* on failure the exclusive lock is simply released by ctx_close */
}

/* v1 -> v2: directory names are no longer UNIQUE in the index (a directory in the bin keeps its name,
 * renames and restores are checked by the commands against live directories only), dirs gains the
 * bin columns, and the folder/bin tables are added. One transaction under the exclusive state lock on
 * a private read-write connection; a failure leaves the v1 catalog untouched. */
static const char *MIGRATE_V1 =
    "CREATE TABLE dirs_v2(dir_id TEXT PRIMARY KEY, name TEXT NOT NULL, replicas INTEGER NOT NULL,"
    " epoch INTEGER NOT NULL, head_gen INTEGER NOT NULL, head_hash TEXT NOT NULL, state TEXT NOT NULL,"
    " detail TEXT NOT NULL DEFAULT '', trash_id TEXT NOT NULL DEFAULT '', trashed_gen INTEGER NOT NULL DEFAULT 0,"
    " trashed_at INTEGER NOT NULL DEFAULT 0);"
    "INSERT INTO dirs_v2(dir_id,name,replicas,epoch,head_gen,head_hash,state,detail)"
    " SELECT dir_id,name,replicas,epoch,head_gen,head_hash,state,detail FROM dirs;"
    "DROP TABLE dirs;"
    "ALTER TABLE dirs_v2 RENAME TO dirs;"
    "CREATE INDEX dirs_name ON dirs(name);" V2_TABLES
    "UPDATE meta SET value='2' WHERE key='schema_version';";

static int migrate_catalog(okd_ctx *c, int held_exclusive) {
    int rc = -1;
    sqlite3 *db = NULL;
    if (!held_exclusive) {
        flock(c->lock_fd, LOCK_UN);
        if (state_flock(c, LOCK_EX)) return -1;
    }
    if (sqlite3_open_v2(c->db_path, &db, SQLITE_OPEN_READWRITE | SQLITE_OPEN_NOFOLLOW, NULL) != SQLITE_OK ||
        sqlite3_db_readonly(db, "main") != 0) {
        okd_fail(&c->err, "io_error", "catalog needs a one-time upgrade but the database is not writable (%s)",
                 db ? sqlite3_errmsg(db) : "open failed");
        goto out;
    }
    if (db_configure(db, 0)) {
        db_fail(&c->err, db, sqlite3_extended_errcode(db), "upgrade catalog schema", "configure");
        goto out;
    }
    char ver[16];
    int vr = db_meta_get(db, "schema_version", ver, sizeof ver);
    if (vr == -2) {
        db_fail(&c->err, db, sqlite3_extended_errcode(db), "upgrade catalog schema", "schema version");
        goto out;
    }
    if (vr == 0 && (!strcmp(ver, "1") || !strcmp(ver, "2"))) {
        char *msg = NULL;
        int erc = sqlite3_exec(db, "BEGIN IMMEDIATE", NULL, NULL, &msg);
        if (erc == SQLITE_OK && !strcmp(ver, "1")) erc = sqlite3_exec(db, MIGRATE_V1, NULL, NULL, &msg);
        if (erc == SQLITE_OK) erc = sqlite3_exec(db, MIGRATE_V2, NULL, NULL, &msg);
        if (erc == SQLITE_OK && okd_failpoint("migrate_commit")) erc = SQLITE_IOERR;
        if (erc == SQLITE_OK) erc = sqlite3_exec(db, "COMMIT", NULL, NULL, &msg);
        if (erc != SQLITE_OK) {
            sqlite3_exec(db, "ROLLBACK", NULL, NULL, NULL);
            okd_fail(&c->err, (erc & 0xff) == SQLITE_FULL ? "no_space" : (erc & 0xff) == SQLITE_BUSY ? "locked" : "io_error",
                     "upgrade catalog schema v%s -> v3 (nothing changed): %s", ver, msg ? msg : sqlite3_errstr(erc));
            sqlite3_free(msg);
            goto out;
        }
        ctx_warn(c, "catalog_upgraded", "catalog schema upgraded from v%s to v3", ver);
    }
    rc = 0;
out:
    sqlite3_close(db);
    if (!held_exclusive && rc == 0 && state_flock(c, LOCK_SH)) return -1;
    return rc;
}

int ctx_open(okd_ctx *c, const char *state_dir, int create, int exclusive, int readonly) {
    struct stat st;
    if (!state_dir || !*state_dir) return okd_fail(&c->err, "usage", "--state is required");
    if (lstat(state_dir, &st) != 0) {
        if (!create) return okd_fail(&c->err, "not_initialized", "state directory does not exist");
        if (mkdir(state_dir, 0700) != 0)
            return okd_fail(&c->err, "io_error", "create state directory: %s", strerror(errno));
    } else if (!S_ISDIR(st.st_mode)) {
        return okd_fail(&c->err, "unsafe_path", "state path is not a directory (symlinks are refused)");
    }
    c->state_dir = okd_realpath(state_dir);
    if (!c->state_dir) return okd_fail(&c->err, "io_error", "resolve state directory: %s", strerror(errno));
    size_t n = strlen(c->state_dir) + 32;
    c->db_path = malloc(n);
    c->lock_path = malloc(n);
    snprintf(c->db_path, n, "%s/okdisk.db", c->state_dir);
    snprintf(c->lock_path, n, "%s/okdisk.lock", c->state_dir);
    c->strict_readonly = readonly == DB_READ_STRICT;
    if (c->strict_readonly) {
        c->lock_fd = open(c->lock_path, O_RDONLY | O_NOFOLLOW | O_CLOEXEC);
        if (c->lock_fd < 0)
            return okd_fail(&c->err, errno == ENOENT ? "not_initialized" : "io_error", "state lock unavailable");
    }
    if (ctx_lock_state(c, exclusive)) return -1;

    int exists = stat(c->db_path, &st) == 0;
    if (!exists && !create) return okd_fail(&c->err, "not_initialized", "no catalog database in state directory");
    int flags = readonly && exists ? SQLITE_OPEN_READONLY : SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE;
    for (int attempt = 0;; attempt++) {
        if (sqlite3_open_v2(c->db_path, &c->db, flags | SQLITE_OPEN_NOFOLLOW, NULL) != SQLITE_OK)
            return okd_fail(&c->err, "io_error", "open database: %s", c->db ? sqlite3_errmsg(c->db) : "?");
        if (db_configure(c->db, flags == SQLITE_OPEN_READONLY))
            return okd_fail(&c->err, "io_error", "configure database: %s", sqlite3_errmsg(c->db));
        /* read-write connections roll a hot journal back themselves; read-only ones cannot */
        if (flags != SQLITE_OPEN_READONLY || db_probe(c->db) != SQLITE_READONLY_ROLLBACK) break;
        if (readonly == DB_READ_STRICT)
            return okd_fail(&c->err, "locked", "catalog needs journal recovery");
        sqlite3_close(c->db);
        c->db = NULL;
        if (attempt >= 3)
            return okd_fail(&c->err, "locked", "catalog keeps showing an interrupted transaction; retry later");
        if (recover_hot_journal(c, exclusive)) return -1;
    }
    if (!exists) {
        char cat[OKD_ID_HEX + 1];
        if (okd_random_id(cat, &c->err) || db_schema_create(c->db, &c->err)) return -1;
        if (db_meta_set(c->db, "catalog_id", cat) || db_meta_set(c->db, "kind", "authoritative"))
            return okd_fail(&c->err, "io_error", "initialise catalog: %s", sqlite3_errmsg(c->db));
    }
    char ver[16];
    int vr = db_meta_get(c->db, "schema_version", ver, sizeof ver);
    if (vr == -2) {
        /* A failure to READ the live catalog (EIO on the database or on a hot journal SQLite is
         * rolling back, a damaged page, a lock) is not evidence of an unsupported schema: report
         * what failed, so a transient media error is not a non-retryable candidate_invalid. */
        int ec = sqlite3_extended_errcode(c->db), primary = ec & 0xff;
        if (primary == SQLITE_IOERR || primary == SQLITE_CANTOPEN || primary == SQLITE_NOMEM)
            return okd_fail(&c->err, "io_error", "read catalog database: %s", sqlite3_errmsg(c->db));
        if (primary == SQLITE_CORRUPT || primary == SQLITE_NOTADB) {
            if (db_os_error(c->db)) return db_fail(&c->err, c->db, ec, "read catalog database", NULL);
            return okd_fail(&c->err, "corrupt", "catalog database is damaged: %s", sqlite3_errmsg(c->db));
        }
        if (primary == SQLITE_FULL)
            return okd_fail(&c->err, "no_space", "catalog database: %s", sqlite3_errmsg(c->db));
        if (primary == SQLITE_BUSY || primary == SQLITE_LOCKED)
            return okd_fail(&c->err, "locked", "catalog database is locked: %s", sqlite3_errmsg(c->db));
        return okd_fail(&c->err, "candidate_invalid", "database schema version unsupported or unreadable");
    }
    if (vr == 0 && (!strcmp(ver, "1") || !strcmp(ver, "2"))) {
        /* One-time upgrade, then open the catalog again. */
        sqlite3_close(c->db);
        c->db = NULL;
        if (migrate_catalog(c, exclusive)) return -1;
        if (sqlite3_open_v2(c->db_path, &c->db, flags | SQLITE_OPEN_NOFOLLOW, NULL) != SQLITE_OK)
            return okd_fail(&c->err, "io_error", "open database: %s", c->db ? sqlite3_errmsg(c->db) : "?");
        if (db_configure(c->db, flags == SQLITE_OPEN_READONLY))
            return okd_fail(&c->err, "io_error", "configure database: %s", sqlite3_errmsg(c->db));
        vr = db_meta_get(c->db, "schema_version", ver, sizeof ver);
        if (vr == -2) return db_fail(&c->err, c->db, sqlite3_extended_errcode(c->db), "read catalog database", NULL);
    }
    if (vr || atoi(ver) != OKD_SCHEMA_VERSION)
        return okd_fail(&c->err, "candidate_invalid", "database schema version unsupported or unreadable");
    int mr = db_meta_get(c->db, "catalog_id", c->catalog_id, sizeof c->catalog_id);
    if (mr == -2) return db_fail(&c->err, c->db, sqlite3_extended_errcode(c->db), "read catalog database", "catalog id");
    if (mr || !is_hex_id(c->catalog_id, OKD_ID_HEX)) return okd_fail(&c->err, "corrupt", "database has no valid catalog id");
    /* no kind row (older catalogs) means authoritative; a failed read is never that default */
    mr = db_meta_get(c->db, "kind", c->kind, sizeof c->kind);
    if (mr == -2) return db_fail(&c->err, c->db, sqlite3_extended_errcode(c->db), "read catalog database", "kind");
    if (mr) strcpy(c->kind, "authoritative");
    return db_load_stores(c);
}

void ctx_close(okd_ctx *c) {
    for (int i = 0; i < c->nstores; i++) {
        store_close(&c->stores[i]);
        free(c->stores[i].path);
    }
    free(c->stores);
    c->stores = NULL;
    c->nstores = 0;
    if (c->db) sqlite3_close(c->db);
    c->db = NULL;
    if (c->lock_fd >= 0) close(c->lock_fd);
    c->lock_fd = -1;
    free(c->state_dir);
    free(c->db_path);
    free(c->lock_path);
    c->state_dir = c->db_path = c->lock_path = NULL;
}

int db_load_stores(okd_ctx *c) {
    for (int i = 0; i < c->nstores; i++) {
        store_close(&c->stores[i]);
        free(c->stores[i].path);
    }
    free(c->stores);
    c->stores = NULL;
    c->nstores = 0;
    sqlite3_stmt *st = db_prep(c, "SELECT store_id, path, root_ino, root_dev FROM stores ORDER BY rowid");
    if (!st) return -1;
    int cap = 0, row;
    while ((row = db_row(c, st, "stores")) == 1) {
        if (c->nstores == cap) {
            cap = cap ? cap * 2 : 8;
            c->stores = realloc(c->stores, (size_t)cap * sizeof *c->stores);
        }
        okd_store *s = &c->stores[c->nstores++];
        memset(s, 0, sizeof *s);
        snprintf(s->id, sizeof s->id, "%s", (const char *)sqlite3_column_text(st, 0));
        const unsigned char *p = sqlite3_column_text(st, 1);
        s->path = p ? strdup((const char *)p) : NULL;
        s->ino = sqlite3_column_int64(st, 2);
        s->dev = sqlite3_column_int64(st, 3);
        s->fd = s->lock_fd = -1;
    }
    sqlite3_finalize(st);
    return row < 0 ? -1 : 0;
}

okd_store *ctx_store(okd_ctx *c, const char *id) {
    for (int i = 0; i < c->nstores; i++)
        if (!strcmp(c->stores[i].id, id)) return &c->stores[i];
    return NULL;
}

/* ---------------- directories ---------------- */

int dir_load(okd_ctx *c, const char *dir_id_in, okd_dir *d) {
    char dir_id[OKD_ID_HEX + 1];
    if (!is_hex_id(dir_id_in, OKD_ID_HEX)) return 0;
    memcpy(dir_id, dir_id_in, sizeof dir_id); /* dir_id_in may alias d->id */
    memset(d, 0, sizeof *d);
    sqlite3_stmt *st = db_prep(c, "SELECT name, replicas, epoch, head_gen, head_hash, state, detail, trash_id, trashed_gen,"
                                  " trashed_at FROM dirs WHERE dir_id=?");
    if (!st) return -1;
    sqlite3_bind_text(st, 1, dir_id, -1, SQLITE_TRANSIENT);
    int row = db_row(c, st, "dirs");
    if (row != 1) { sqlite3_finalize(st); return row; }
    snprintf(d->id, sizeof d->id, "%s", dir_id);
    snprintf(d->name, sizeof d->name, "%s", (const char *)sqlite3_column_text(st, 0));
    d->replicas = sqlite3_column_int64(st, 1);
    d->epoch = sqlite3_column_int64(st, 2);
    d->head_gen = sqlite3_column_int64(st, 3);
    snprintf(d->head_hash, sizeof d->head_hash, "%s", (const char *)sqlite3_column_text(st, 4));
    snprintf(d->state, sizeof d->state, "%s", (const char *)sqlite3_column_text(st, 5));
    snprintf(d->detail, sizeof d->detail, "%s", (const char *)sqlite3_column_text(st, 6));
    const unsigned char *tid = sqlite3_column_text(st, 7);
    snprintf(d->trash_id, sizeof d->trash_id, "%s", tid ? (const char *)tid : "");
    d->trashed_gen = sqlite3_column_int64(st, 8);
    d->trashed_at = sqlite3_column_int64(st, 9);
    sqlite3_finalize(st);
    st = db_prep(c, "SELECT store_id FROM members WHERE dir_id=? ORDER BY pos");
    if (!st) return -1;
    sqlite3_bind_text(st, 1, dir_id, -1, SQLITE_TRANSIENT);
    while (d->nmembers < OKD_MAX_R && (row = db_row(c, st, "members")) == 1)
        snprintf(d->members[d->nmembers++], OKD_ID_HEX + 1, "%s", (const char *)sqlite3_column_text(st, 0));
    sqlite3_finalize(st);
    if (row < 0) return -1;
    st = db_prep(c, "SELECT txid, generation FROM pending WHERE dir_id=?");
    if (!st) return -1;
    sqlite3_bind_text(st, 1, dir_id, -1, SQLITE_TRANSIENT);
    if ((row = db_row(c, st, "pending")) < 0) { sqlite3_finalize(st); return -1; }
    if (row == 1) {
        d->has_pending = 1;
        snprintf(d->pending_txid, sizeof d->pending_txid, "%s", (const char *)sqlite3_column_text(st, 0));
        d->pending_gen = sqlite3_column_int64(st, 1);
    }
    sqlite3_finalize(st);
    return 1;
}

static int step_done(okd_ctx *c, sqlite3_stmt *st) {
    int rc = sqlite3_step(st);
    sqlite3_finalize(st);
    if (rc != SQLITE_DONE)
        return okd_fail(&c->err, (rc & 0xff) == SQLITE_FULL ? "no_space" : "io_error", "database write: %s",
                        sqlite3_errmsg(c->db));
    return 0;
}

/* ---------------- folder / bin folding (schema v2) ----------------
 *
 * Every tree mutation is ONE commit record; its effect on the index is a pure function of the index
 * rows of that directory and the record, so the live index, the proof replay, rebuild and promote all
 * derive the same rows from the same history. Commands validate before deciding (no overwrite, no
 * file/folder collision); the fold itself never overwrites a live file either (a restore row that
 * would collide stays in the bin). Logical subtrees are byte ranges: every path below P sorts in
 * [P "/", P "0") because '0' is the byte after '/'. */

typedef struct {
    char *path;
    char object[OKD_SHA_HEX + 1];
    char kind[8];
    char attrs[OKD_ATTRS_CAP];
    long long size, gen;
} fold_row;

typedef struct {
    fold_row *v;
    size_t n, cap;
} fold_rows;

static void rows_free(fold_rows *rs) {
    for (size_t i = 0; i < rs->n; i++) free(rs->v[i].path);
    free(rs->v);
    memset(rs, 0, sizeof *rs);
}

static fold_row *rows_add(fold_rows *rs) {
    if (rs->n == rs->cap) {
        rs->cap = rs->cap ? rs->cap * 2 : 16;
        rs->v = realloc(rs->v, rs->cap * sizeof *rs->v);
    }
    fold_row *r = &rs->v[rs->n++];
    memset(r, 0, sizeof *r);
    return r;
}

static char *str_cat(const char *a, const char *b) {
    size_t la = strlen(a), lb = strlen(b);
    char *p = malloc(la + lb + 1);
    memcpy(p, a, la);
    memcpy(p + la, b, lb + 1);
    return p;
}

/* Collect rows of sql (binds: ?1 dir_id, ?2 lo, ?3 hi or exact path) into rs. Columns:
 * path, generation, object, size, kind, attrs. */
static int collect_rows(okd_ctx *c, const char *sql, const char *dir_id, const char *a2, const char *a3, fold_rows *rs) {
    sqlite3_stmt *st = db_prep(c, sql);
    if (!st) return -1;
    sqlite3_bind_text(st, 1, dir_id, -1, SQLITE_TRANSIENT);
    if (a2) sqlite3_bind_text(st, 2, a2, -1, SQLITE_TRANSIENT);
    if (a3) sqlite3_bind_text(st, 3, a3, -1, SQLITE_TRANSIENT);
    int row;
    while ((row = db_row(c, st, "fold")) == 1) {
        fold_row *r = rows_add(rs);
        const unsigned char *t = sqlite3_column_text(st, 0);
        r->path = strdup(t ? (const char *)t : "");
        r->gen = sqlite3_column_int64(st, 1);
        t = sqlite3_column_text(st, 2);
        snprintf(r->object, sizeof r->object, "%s", t ? (const char *)t : "");
        r->size = sqlite3_column_int64(st, 3);
        {
            t = sqlite3_column_text(st, 4);
            snprintf(r->kind, sizeof r->kind, "%s", t ? (const char *)t : "");
            snprintf(r->attrs, sizeof r->attrs, "%s", sqlite3_column_text(st, 5));
        }
    }
    sqlite3_finalize(st);
    return row < 0 ? -1 : 0;
}

static int exec_bind(okd_ctx *c, const char *sql, const char *dir_id, const char *t2, const char *t3, long long i4,
                     const char *t5, long long i6) {
    sqlite3_stmt *st = db_prep(c, sql);
    if (!st) return -1;
    int n = sqlite3_bind_parameter_count(st);
    sqlite3_bind_text(st, 1, dir_id, -1, SQLITE_TRANSIENT);
    if (n >= 2) sqlite3_bind_text(st, 2, t2, -1, SQLITE_TRANSIENT);
    if (n >= 3) sqlite3_bind_text(st, 3, t3, -1, SQLITE_TRANSIENT);
    if (n >= 4) sqlite3_bind_int64(st, 4, i4);
    if (n >= 5) sqlite3_bind_text(st, 5, t5, -1, SQLITE_TRANSIENT);
    if (n >= 6) sqlite3_bind_int64(st, 6, i6);
    return step_done(c, st);
}

static int live_file_at(okd_ctx *c, const char *dir_id, const char *path) {
    sqlite3_stmt *st = db_prep(c, "SELECT 1 FROM entries WHERE dir_id=? AND path=? AND deleted=0");
    if (!st) return -1;
    sqlite3_bind_text(st, 1, dir_id, -1, SQLITE_TRANSIENT);
    sqlite3_bind_text(st, 2, path, -1, SQLITE_TRANSIENT);
    int row = db_row(c, st, "entries");
    sqlite3_finalize(st);
    return row;
}

static int explicit_folder_at(okd_ctx *c, const char *dir_id, const char *path) {
    sqlite3_stmt *st = db_prep(c, "SELECT 1 FROM folders WHERE dir_id=? AND path=?");
    if (!st) return -1;
    sqlite3_bind_text(st, 1, dir_id, -1, SQLITE_TRANSIENT);
    sqlite3_bind_text(st, 2, path, -1, SQLITE_TRANSIENT);
    int row = db_row(c, st, "folders");
    sqlite3_finalize(st);
    return row;
}

/* Exclusive verifiers have two derived, proof-covered rows in idem: a permanent record of
 * each accepted (path,key), and a marker for the current incarnation at that path. Space-prefixed
 * keys cannot collide with user or old record keys (valid_idem_key). No schema migration needed. */
#define LIVE_EXCLUSIVE "' live-exclusive:'"

static void exclusive_history_key(const char *path, const char *key, char out[96]) {
    okd_sha sha;
    char digest[OKD_SHA_HEX + 1];
    sha_init(&sha);
    sha_update(&sha, path, strlen(path) + 1);
    sha_update(&sha, key, strlen(key));
    sha_final_hex(&sha, digest);
    snprintf(out, 96, " exclusive:%s", digest);
}

int db_exclusive_status(okd_ctx *c, const char *dir_id, const char *path, const char *key) {
    char history[96];
    exclusive_history_key(path, key, history);
    sqlite3_stmt *st = db_prep(c, "SELECT l.generation IS NOT NULL FROM idem h LEFT JOIN idem l"
                                  " ON l.dir_id=h.dir_id AND l.key=" LIVE_EXCLUSIVE "||?2 AND l.generation=h.generation"
                                  " WHERE h.dir_id=?1 AND h.key=?3");
    if (!st) return -1;
    sqlite3_bind_text(st, 1, dir_id, -1, SQLITE_STATIC);
    sqlite3_bind_text(st, 2, path, -1, SQLITE_STATIC);
    sqlite3_bind_text(st, 3, history, -1, SQLITE_STATIC);
    int rc = db_row(c, st, "exclusive create verifier");
    if (rc == 1) rc = sqlite3_column_int(st, 0) ? 1 : 2;
    sqlite3_finalize(st);
    return rc;
}

static int retire_exclusive(okd_ctx *c, const char *dir_id, const char *path) {
    return exec_bind(c, "DELETE FROM idem WHERE dir_id=?1 AND key=" LIVE_EXCLUSIVE "||?2", dir_id, path,
                     NULL, 0, NULL, 0);
}

static int fold_exclusive_create(okd_ctx *c, const okd_record *r) {
    int used = db_exclusive_status(c, r->dir_id, r->path, r->idem);
    if (used < 0) return -1;
    int file = live_file_at(c, r->dir_id, r->path);
    if (file < 0) return -1;
    int folder = tree_folder_exists(c, r->dir_id, r->path);
    if (folder < 0) return -1;
    if (tree_require_parent(c, r->dir_id, r->path)) return -1;
    if (used || file || folder)
        return okd_fail(&c->err, "corrupt", "exclusive create record violates its precondition");
    char history[96];
    exclusive_history_key(r->path, r->idem, history);
    return exec_bind(c, "INSERT INTO idem(dir_id,key,generation,txid,op,path,object,size)"
                        " VALUES(?1,?2,?4,?3,'exclusive_history',?5,'',0),"
                        " (?1," LIVE_EXCLUSIVE "||?5,?4,?3,'exclusive_live',?5,'',0)",
                     r->dir_id, history, r->txid, r->gen, r->path, 0);
}

static int tombstone(okd_ctx *c, const okd_record *r, const char *path) {
    if (retire_exclusive(c, r->dir_id, path)) return -1;
    return exec_bind(c, "INSERT OR REPLACE INTO entries(dir_id,path,generation,object,size,deleted) VALUES(?1,?2,?4,'',0,1)",
                     r->dir_id, path, NULL, r->gen, NULL, 0);
}

/* Removing something from a folder never removes the folder: its parent becomes an explicit folder
 * (unless a legacy file occupies that path). */
static int keep_parent(okd_ctx *c, const okd_record *r, const char *path) {
    const char *slash = strrchr(path, '/');
    if (!slash) return 0;
    char *parent = strndup(path, (size_t)(slash - path));
    int lf = live_file_at(c, r->dir_id, parent), rc = lf;
    if (lf == 0)
        rc = exec_bind(c, "INSERT OR IGNORE INTO folders(dir_id,path,generation) VALUES(?1,?2,?4)", r->dir_id, parent, "",
                       r->gen, NULL, 0);
    free(parent);
    return rc < 0 ? -1 : 0;
}

static const char *Q_LIVE_EXACT = "SELECT path, generation, object, size, 'file', attrs FROM entries WHERE dir_id=?1 AND path=?2 AND"
                                  " deleted=0";
static const char *Q_LIVE_BELOW = "SELECT path, generation, object, size, 'file', attrs FROM entries WHERE dir_id=?1 AND path>=?2 AND"
                                  " path<?3 AND deleted=0 ORDER BY path";
static const char *Q_FOLDERS_AT = "SELECT path, generation, attrs FROM folders WHERE dir_id=?1 AND (path=?2 OR"
                                  " (path>=?3 AND path<?4)) ORDER BY path";

static int collect_folders(okd_ctx *c, const char *dir_id, const char *p, fold_rows *rs) {
    sqlite3_stmt *st = db_prep(c, Q_FOLDERS_AT);
    if (!st) return -1;
    char *lo = str_cat(p, "/"), *hi = str_cat(p, "0");
    sqlite3_bind_text(st, 1, dir_id, -1, SQLITE_TRANSIENT);
    sqlite3_bind_text(st, 2, p, -1, SQLITE_TRANSIENT);
    sqlite3_bind_text(st, 3, lo, -1, SQLITE_TRANSIENT);
    sqlite3_bind_text(st, 4, hi, -1, SQLITE_TRANSIENT);
    free(lo);
    free(hi);
    int row;
    while ((row = db_row(c, st, "folders")) == 1) {
        fold_row *r = rows_add(rs);
        r->path = strdup((const char *)sqlite3_column_text(st, 0));
        r->gen = sqlite3_column_int64(st, 1);
        strcpy(r->kind, "folder");
        snprintf(r->attrs, sizeof r->attrs, "%s", sqlite3_column_text(st, 2));
    }
    sqlite3_finalize(st);
    return row < 0 ? -1 : 0;
}

/* Merge older bin items after taking the live snapshot. Keep a conflicting item intact under
 * its own ID (including older file versions), and allow shared folder paths without replacing
 * the newer metadata. All rows and item IDs change in the same catalog transaction. */
static int absorb_trash(okd_ctx *c, const okd_record *r, const char *lo, const char *hi) {
    sqlite3_stmt *st = db_prep(c, "SELECT trash_id FROM trash_items WHERE dir_id=?1 AND path>=?2 AND path<?3"
                                  " ORDER BY generation DESC, trash_id");
    if (!st) return -1;
    sqlite3_bind_text(st, 1, r->dir_id, -1, SQLITE_STATIC);
    sqlite3_bind_text(st, 2, lo, -1, SQLITE_STATIC);
    sqlite3_bind_text(st, 3, hi, -1, SQLITE_STATIC);
    char (*ids)[OKD_ID_HEX + 1] = NULL;
    size_t n = 0, cap = 0;
    int row;
    while ((row = db_row(c, st, "nested bin items")) == 1) {
        if (n == cap) {
            cap = cap ? cap * 2 : 16;
            ids = realloc(ids, cap * sizeof *ids);
        }
        snprintf(ids[n++], OKD_ID_HEX + 1, "%s", sqlite3_column_text(st, 0));
    }
    sqlite3_finalize(st);
    if (row < 0) { free(ids); return -1; }

    /* Test exact file collisions, an incoming file replacing a subtree, and any file on
     * an incoming row's ancestor chain (including ancestors of implied folders). */
    const char *conflict =
        "WITH RECURSIVE incoming AS (SELECT path, kind FROM trash WHERE dir_id=?1 AND trash_id=?2),"
        " parents(path, rest) AS (SELECT '', path FROM incoming UNION ALL"
        " SELECT path||substr(rest,1,instr(rest,'/')), substr(rest,instr(rest,'/')+1)"
        " FROM parents WHERE instr(rest,'/')>0)"
        " SELECT 1 FROM incoming i WHERE EXISTS (SELECT 1 FROM trash t"
        " WHERE t.dir_id=?1 AND t.trash_id=?3 AND t.kind IN ('file','folder') AND t.path=i.path"
        " AND (i.kind='file' OR t.kind='file'))"
        " OR (i.kind='file' AND EXISTS (SELECT 1 FROM trash t"
        " WHERE t.dir_id=?1 AND t.trash_id=?3 AND t.kind IN ('file','folder')"
        " AND t.path>=i.path||'/' AND t.path<i.path||'0'))"
        " UNION ALL SELECT 1 FROM parents p WHERE p.path!='' AND EXISTS (SELECT 1 FROM trash t"
        " WHERE t.dir_id=?1 AND t.trash_id=?3 AND t.kind='file' AND t.path=substr(p.path,1,length(p.path)-1))"
        " LIMIT 1";
    int rc = 0;
    for (size_t i = 0; i < n; i++) {
        st = db_prep(c, conflict);
        if (!st) { rc = -1; break; }
        sqlite3_bind_text(st, 1, r->dir_id, -1, SQLITE_STATIC);
        sqlite3_bind_text(st, 2, ids[i], -1, SQLITE_STATIC);
        sqlite3_bind_text(st, 3, r->txid, -1, SQLITE_STATIC);
        row = db_row(c, st, "bin item conflicts");
        sqlite3_finalize(st);
        if (row == 1) continue;
        if (row < 0 ||
            exec_bind(c, "INSERT OR IGNORE INTO trash(dir_id,trash_id,kind,path,generation,object,size,attrs)"
                         " SELECT dir_id,?3,kind,path,generation,object,size,attrs FROM trash WHERE dir_id=?1 AND trash_id=?2",
                      r->dir_id, ids[i], r->txid, 0, NULL, 0) ||
            exec_bind(c, "DELETE FROM trash WHERE dir_id=?1 AND trash_id=?2", r->dir_id, ids[i], NULL, 0, NULL, 0) ||
            exec_bind(c, "DELETE FROM trash_items WHERE dir_id=?1 AND trash_id=?2", r->dir_id, ids[i], NULL, 0, NULL, 0)) {
            rc = -1;
            break;
        }
    }
    free(ids);
    return rc;
}

static int fold_trash(okd_ctx *c, const okd_record *r, int folder, int grouped) {
    fold_rows files = {0}, dirs = {0};
    int rc = -1;
    char *lo = str_cat(r->path, "/"), *hi = str_cat(r->path, "0");
    if (collect_rows(c, folder ? Q_LIVE_BELOW : Q_LIVE_EXACT, r->dir_id, folder ? lo : r->path, folder ? hi : NULL,
                     &files))
        goto out;
    if (folder && collect_folders(c, r->dir_id, r->path, &dirs)) goto out;
    if (!folder && files.n == 0) { rc = 0; goto out; } /* nothing live there: no bin item */
    if (exec_bind(c, "INSERT OR REPLACE INTO trash_items(dir_id,trash_id,kind,path,generation,time) VALUES(?1,?2,?3,?5,?4,?6)",
                  r->dir_id, r->txid, folder ? "folder" : "file", r->gen, r->path, r->time))
        goto out;
    for (size_t i = 0; i < files.n; i++) {
        fold_row *f = &files.v[i];
        sqlite3_stmt *st = db_prep(c, "INSERT OR REPLACE INTO trash(dir_id,trash_id,kind,path,generation,object,size,attrs)"
                                      " VALUES(?,?,'file',?,?,?,?,?)");
        if (!st) goto out;
        sqlite3_bind_text(st, 1, r->dir_id, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(st, 2, r->txid, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(st, 3, f->path, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int64(st, 4, f->gen);
        sqlite3_bind_text(st, 5, f->object, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int64(st, 6, f->size);
        sqlite3_bind_text(st, 7, f->attrs, -1, SQLITE_TRANSIENT);
        if (step_done(c, st) || tombstone(c, r, f->path)) goto out;
    }
    if (folder) {
        /* the folder itself (explicit or implied) and every explicit folder below it */
        if (exec_bind(c, "INSERT OR IGNORE INTO trash(dir_id,trash_id,kind,path,generation,object,size)"
                         " VALUES(?1,?2,'folder',?3,?4,'',0)",
                      r->dir_id, r->txid, r->path, r->gen, NULL, 0))
            goto out;
        for (size_t i = 0; i < dirs.n; i++) {
            if (exec_bind(c, "INSERT OR REPLACE INTO trash(dir_id,trash_id,kind,path,generation,object,size,attrs)"
                             " VALUES(?1,?2,'folder',?3,?4,'',0,?5)",
                          r->dir_id, r->txid, dirs.v[i].path, dirs.v[i].gen, dirs.v[i].attrs, 0) ||
                exec_bind(c, "DELETE FROM folders WHERE dir_id=?1 AND path=?2", r->dir_id, dirs.v[i].path, NULL, 0, NULL,
                          0))
                goto out;
        }
    }
    if (grouped && absorb_trash(c, r, lo, hi)) goto out;
    rc = keep_parent(c, r, r->path);
out:
    free(lo);
    free(hi);
    rows_free(&files);
    rows_free(&dirs);
    return rc;
}

static int fold_folder_rename(okd_ctx *c, const okd_record *r) {
    fold_rows files = {0}, dirs = {0};
    int rc = -1;
    size_t pl = strlen(r->path);
    char *lo = str_cat(r->path, "/"), *hi = str_cat(r->path, "0");
    if (collect_rows(c, Q_LIVE_BELOW, r->dir_id, lo, hi, &files) || collect_folders(c, r->dir_id, r->path, &dirs)) goto out;
    for (size_t i = 0; i < files.n; i++) {
        fold_row *f = &files.v[i];
        char *np = str_cat(r->new_path, f->path + pl);
        sqlite3_stmt *st = db_prep(c, "INSERT OR REPLACE INTO entries(dir_id,path,generation,object,size,deleted,attrs)"
                                      " VALUES(?,?,?,?,?,0,?)");
        if (!st) { free(np); goto out; }
        sqlite3_bind_text(st, 1, r->dir_id, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(st, 2, np, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int64(st, 3, r->gen);
        sqlite3_bind_text(st, 4, f->object, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int64(st, 5, f->size);
        sqlite3_bind_text(st, 6, f->attrs, -1, SQLITE_TRANSIENT);
        free(np);
        if (step_done(c, st) || tombstone(c, r, f->path)) goto out;
    }
    for (size_t i = 0; i < dirs.n; i++) {
        char *np = str_cat(r->new_path, dirs.v[i].path + pl);
        int bad = exec_bind(c, "DELETE FROM folders WHERE dir_id=?1 AND path=?2", r->dir_id, dirs.v[i].path, NULL, 0, NULL,
                            0) ||
                  exec_bind(c, "INSERT OR REPLACE INTO folders(dir_id,path,generation,attrs) VALUES(?1,?2,?4,?5)",
                            r->dir_id, np, "", r->gen, dirs.v[i].attrs, 0);
        free(np);
        if (bad) goto out;
    }
    rc = (files.n || dirs.n) ? keep_parent(c, r, r->path) : 0;
out:
    free(lo);
    free(hi);
    rows_free(&files);
    rows_free(&dirs);
    return rc;
}

/* One commit, one index transaction. Objects stay immutable in place; the replaced entry
 * becomes unreferenced (unless retained elsewhere), just like an overwriting put. */
static int fold_move(okd_ctx *c, const okd_record *r) {
    int file;
    int rc = tree_validate_move(c, r->dir_id, r->path, r->new_path, &file);
    if (rc < 0) return -1;
    if (rc > 0) return okd_fail(&c->err, "corrupt", "a move record cannot be a no-op");
    if (!file) {
        if (fold_folder_rename(c, r)) return -1;
        /* Explicit source already carries its attrs. For an implied source,
         * replace the empty destination with a fresh explicit folder. */
        return exec_bind(c, "INSERT INTO folders(dir_id,path,generation) VALUES(?1,?2,?4)"
                            " ON CONFLICT(dir_id,path) DO UPDATE SET generation=excluded.generation,attrs=''"
                            " WHERE folders.generation!=excluded.generation",
                         r->dir_id, r->new_path, NULL, r->gen, NULL, 0);
    }
    if (retire_exclusive(c, r->dir_id, r->new_path)) return -1;
    if (exec_bind(c, "INSERT OR REPLACE INTO entries(dir_id,path,generation,object,size,deleted,attrs)"
                     " SELECT dir_id,?3,?4,object,size,0,attrs FROM entries WHERE dir_id=?1 AND path=?2 AND deleted=0",
                  r->dir_id, r->path, r->new_path, r->gen, NULL, 0) || tombstone(c, r, r->path)) return -1;
    return keep_parent(c, r, r->path);
}

static int fold_restore(okd_ctx *c, const okd_record *r) {
    sqlite3_stmt *st = db_prep(c, "SELECT path FROM trash_items WHERE dir_id=? AND trash_id=?");
    if (!st) return -1;
    sqlite3_bind_text(st, 1, r->dir_id, -1, SQLITE_TRANSIENT);
    sqlite3_bind_text(st, 2, r->trash, -1, SQLITE_TRANSIENT);
    int row = db_row(c, st, "trash_items");
    char *root = row == 1 ? strdup((const char *)sqlite3_column_text(st, 0)) : NULL;
    sqlite3_finalize(st);
    if (row <= 0) return row; /* no such bin item: nothing to restore */
    fold_rows rows = {0};
    int rc = -1;
    size_t rl = strlen(root);
    if (collect_rows(c, "SELECT path, generation, object, size, kind, attrs FROM trash WHERE dir_id=?1 AND trash_id=?2"
                        " ORDER BY kind, path",
                     r->dir_id, r->trash, NULL, &rows))
        goto out;
    long long left = 0;
    for (size_t i = 0; i < rows.n; i++) {
        fold_row *t = &rows.v[i];
        char *np = str_cat(r->path, t->path + rl);
        int file = !strcmp(t->kind, "file");
        int lf = live_file_at(c, r->dir_id, np), ef = lf == 0 && file ? explicit_folder_at(c, r->dir_id, np) : 0;
        if (lf < 0 || ef < 0) { free(np); goto out; }
        if (lf || ef) { left++; free(np); continue; } /* never overwrite: stays in the bin */
        int bad;
        if (file) {
            st = db_prep(c, "INSERT OR REPLACE INTO entries(dir_id,path,generation,object,size,deleted,attrs) VALUES(?,?,?,?,?,0,?)");
            bad = !st;
            if (st) {
                sqlite3_bind_text(st, 1, r->dir_id, -1, SQLITE_TRANSIENT);
                sqlite3_bind_text(st, 2, np, -1, SQLITE_TRANSIENT);
                sqlite3_bind_int64(st, 3, r->gen);
                sqlite3_bind_text(st, 4, t->object, -1, SQLITE_TRANSIENT);
                sqlite3_bind_int64(st, 5, t->size);
                sqlite3_bind_text(st, 6, t->attrs, -1, SQLITE_TRANSIENT);
                bad = step_done(c, st);
            }
        } else {
            bad = exec_bind(c, "INSERT OR IGNORE INTO folders(dir_id,path,generation,attrs) VALUES(?1,?2,?4,?5)",
                            r->dir_id, np, "", r->gen, t->attrs, 0);
        }
        free(np);
        if (bad || exec_bind(c, "DELETE FROM trash WHERE dir_id=?1 AND trash_id=?2 AND kind=?3 AND path=?5", r->dir_id,
                             r->trash, t->kind, 0, t->path, 0))
            goto out;
    }
    rc = left ? 0 : exec_bind(c, "DELETE FROM trash_items WHERE dir_id=?1 AND trash_id=?2", r->dir_id, r->trash, NULL, 0,
                              NULL, 0);
out:
    free(root);
    rows_free(&rows);
    return rc;
}

int db_purge_dir_rows(okd_ctx *c, const char *dir_id, const char *trash_id, int again) {
    if (exec_bind(c, "UPDATE dirs SET trash_id='" OKD_PURGED_DIR "', trashed_gen=0, trashed_at=0"
                     " WHERE dir_id=?1 AND (trash_id=?2 OR (?4 AND trash_id='" OKD_PURGED_DIR "'))",
                  dir_id, trash_id, NULL, again, NULL, 0))
        return -1;
    if (sqlite3_changes(c->db) != 1)
        return okd_fail(&c->err, "conflict", "directory purge does not match the current bin item");
    return exec_bind(c, "DELETE FROM entries WHERE dir_id=?1", dir_id, NULL, NULL, 0, NULL, 0) ||
           exec_bind(c, "DELETE FROM folders WHERE dir_id=?1", dir_id, NULL, NULL, 0, NULL, 0) ||
           exec_bind(c, "DELETE FROM idem WHERE dir_id=?1", dir_id, NULL, NULL, 0, NULL, 0) ||
           exec_bind(c, "DELETE FROM trash_items WHERE dir_id=?1", dir_id, NULL, NULL, 0, NULL, 0) ||
           exec_bind(c, "DELETE FROM trash WHERE dir_id=?1", dir_id, NULL, NULL, 0, NULL, 0) ? -1 : 0;
}

static int fold_purge(okd_ctx *c, const okd_record *r) {
    if (!strcmp(r->op, "dir_purge")) {
        /* a receipt means that this catalog already purged the directory while the stores were away
         * (never present in a replay); publishing the purge replaces it */
        if (exec_bind(c, "DELETE FROM meta WHERE key='" OKD_DETACHED_PREFIX "'||?1", r->dir_id, NULL, NULL, 0, NULL, 0))
            return -1;
        return db_purge_dir_rows(c, r->dir_id, r->trash, sqlite3_changes(c->db) == 1);
    } else {
        /* items this catalog already purged while the stores were away (never present in a replay) */
        if (exec_bind(c, "DELETE FROM meta WHERE " OKD_DETACHED_ITEMS
                         " AND (?2='' OR key='" OKD_DETACHED_PREFIX "'||?1||'/'||?2)"
                         " AND EXISTS(SELECT 1 FROM dirs WHERE dir_id=?1 AND trash_id='')",
                      r->dir_id, r->trash, NULL, 0, NULL, 0))
            return -1;
        int settled = sqlite3_changes(c->db);
        if (exec_bind(c, "DELETE FROM trash_items WHERE dir_id=?1 AND (?2='' OR trash_id=?2)"
                         " AND EXISTS(SELECT 1 FROM dirs WHERE dir_id=?1 AND trash_id='')",
                      r->dir_id, r->trash, NULL, 0, NULL, 0))
            return -1;
        if (!sqlite3_changes(c->db) && !settled)
            return okd_fail(&c->err, "conflict", "purge does not match the current bin contents");
        return exec_bind(c, "DELETE FROM trash WHERE dir_id=?1 AND (?2='' OR trash_id=?2)",
                         r->dir_id, r->trash, NULL, 0, NULL, 0);
    }
}

static int fold_tree(okd_ctx *c, const okd_record *r) {
    const char *op = r->op;
    if (!strcmp(op, "trash")) return fold_trash(c, r, 0, 0);
    if (!strcmp(op, "trash_folder")) return fold_trash(c, r, 1, 0);
    if (!strcmp(op, "trash_subtree")) return fold_trash(c, r, 1, 1);
    if (!strcmp(op, "rmdir") || !strcmp(op, "rmdir_grouped")) {
        if (tree_validate_rmdir(c, r->dir_id, r->path)) return -1;
        return fold_trash(c, r, 1, !strcmp(op, "rmdir_grouped"));
    }
    if (!strcmp(op, "folder_rename")) return fold_folder_rename(c, r);
    if (!strcmp(op, "move")) return fold_move(c, r);
    if (!strcmp(op, "restore")) return fold_restore(c, r);
    if (!strcmp(op, "trash_purge") || !strcmp(op, "dir_purge") || !strcmp(op, "trash_empty"))
        return fold_purge(c, r);
    if (!strcmp(op, "file_attrs")) {
        int f = live_file_at(c, r->dir_id, r->path);
        if (f <= 0) return f < 0 ? -1 : okd_fail(&c->err, "corrupt", "metadata target file is missing");
        return exec_bind(c, "UPDATE entries SET generation=?4,attrs=?5 WHERE dir_id=?1 AND path=?2 AND deleted=0",
                         r->dir_id, r->path, NULL, r->gen, r->attrs, 0);
    }
    if (!strcmp(op, "folder_attrs")) {
        int f = tree_folder_exists(c, r->dir_id, r->path);
        if (f <= 0) return f < 0 ? -1 : okd_fail(&c->err, "corrupt", "metadata target folder is missing");
        return exec_bind(c, "INSERT INTO folders(dir_id,path,generation,attrs) VALUES(?1,?2,?4,?5)"
                            " ON CONFLICT(dir_id,path) DO UPDATE SET generation=excluded.generation,attrs=excluded.attrs",
                         r->dir_id, r->path, NULL, r->gen, r->attrs, 0);
    }
    if (!strcmp(op, "folder_create")) {
        int lf = live_file_at(c, r->dir_id, r->path);
        if (lf) return lf < 0 ? -1 : 0;
        return exec_bind(c, "INSERT OR IGNORE INTO folders(dir_id,path,generation,attrs) VALUES(?1,?2,?4,?5)", r->dir_id, r->path, "",
                         r->gen, r->attrs, 0);
    }
    if (!strcmp(op, "dir_rename"))
        return exec_bind(c, "UPDATE dirs SET name=?2 WHERE dir_id=?1", r->dir_id, r->name, NULL, 0, NULL, 0);
    if (!strcmp(op, "dir_trash")) {
        if (exec_bind(c, "DELETE FROM idem WHERE dir_id=?1 AND op='exclusive_live'", r->dir_id, NULL, NULL, 0, NULL, 0))
            return -1;
        return exec_bind(c, "UPDATE dirs SET trash_id=?2, trashed_gen=?4, trashed_at=?6 WHERE dir_id=?1", r->dir_id,
                         r->txid, NULL, r->gen, NULL, r->time);
    }
    if (!strcmp(op, "dir_restore"))
        return exec_bind(c, "UPDATE dirs SET trash_id='', trashed_gen=0, trashed_at=0, name=?3 WHERE dir_id=?1 AND"
                            " trash_id=?2",
                         r->dir_id, r->trash, r->name, 0, NULL, 0);
    return 0;
}

int db_put_touches_parent(okd_ctx *c, const char *dir, const char *path) {
    const char *slash = strrchr(path, '/');
    if (!slash) return 0;
    sqlite3_stmt *st = db_prep(c, "SELECT 1 FROM folders WHERE dir_id=?1 AND path=?2 AND attrs!='' AND NOT EXISTS"
                                 " (SELECT 1 FROM entries WHERE dir_id=?1 AND path=?3 AND deleted=0)");
    if (!st) return -1;
    sqlite3_bind_text(st, 1, dir, -1, SQLITE_TRANSIENT);
    sqlite3_bind_text(st, 2, path, (int)(slash - path), SQLITE_TRANSIENT);
    sqlite3_bind_text(st, 3, path, -1, SQLITE_TRANSIENT);
    int row = db_row(c, st, "put parent metadata");
    sqlite3_finalize(st);
    return row;
}

/* Managed folders track namespace changes in the same commit; an explicit
 * mtime is never hidden by a bridge-local timestamp. Legacy/implied folders
 * keep their old behavior until metadata is assigned. */
static int touch_parent(okd_ctx *c, const okd_record *r, const char *path) {
    const char *slash = strrchr(path, '/');
    if (!slash) return 0;
    char parent[OKD_MAX_PATH + 1];
    size_t len = (size_t)(slash - path);
    memcpy(parent, path, len);
    parent[len] = 0;
    sqlite3_stmt *st = db_prep(c, "SELECT attrs,generation FROM folders WHERE dir_id=? AND path=? AND attrs!=''");
    if (!st) return -1;
    sqlite3_bind_text(st, 1, r->dir_id, -1, SQLITE_TRANSIENT);
    sqlite3_bind_text(st, 2, parent, -1, SQLITE_TRANSIENT);
    int row = db_row(c, st, "parent metadata");
    long long a[4];
    if (row > 0 && sqlite3_column_int64(st, 1) == r->gen) row = 0; /* rename within one folder */
    if (row > 0 && attrs_parse((const char *)sqlite3_column_text(st, 0), a, 0)) {
        sqlite3_finalize(st);
        return okd_fail(&c->err, "corrupt", "invalid parent metadata");
    }
    sqlite3_finalize(st);
    if (row <= 0) return row;
    if (r->time < 0 || r->time > 4294967295LL)
        return okd_fail(&c->err, "corrupt", "invalid commit time for parent metadata");
    long long now = r->time * 1000000000LL;
    if (now <= a[3]) now = a[3] < OKD_MAX_ATTR_TIME ? a[3] + 1 : a[3];
    char attrs[OKD_ATTRS_CAP];
    snprintf(attrs, sizeof attrs, "%lld:%lld:%lld:%lld", a[0], a[1], now, now);
    return exec_bind(c, "UPDATE folders SET generation=?4,attrs=?5 WHERE dir_id=?1 AND path=?2",
                     r->dir_id, parent, NULL, r->gen, attrs, 0);
}

/* Fold one verified commit record into the index. Caller owns the transaction. */
int db_apply_record(okd_ctx *c, const okd_record *r) {
    sqlite3_stmt *st;
    long long head = 0;
    char head_hash[OKD_SHA_HEX + 1] = "";
    st = db_prep(c, "SELECT head_gen, head_hash, trash_id='" OKD_PURGED_DIR "' FROM dirs WHERE dir_id=?");
    if (!st) return -1;
    sqlite3_bind_text(st, 1, r->dir_id, -1, SQLITE_TRANSIENT);
    int exists = db_row(c, st, "dirs head");
    if (exists < 0) { sqlite3_finalize(st); return -1; } /* never folded against an assumed empty head */
    if (exists) {
        /* dir_purge: fold_purge decides (only the publication of a catalog-only purge may follow) */
        if (sqlite3_column_int(st, 2) && strcmp(r->op, "assign") && strcmp(r->op, "dir_purge")) {
            sqlite3_finalize(st);
            return okd_fail(&c->err, "conflict", "content operation after permanent directory deletion");
        }
        head = sqlite3_column_int64(st, 0);
        snprintf(head_hash, sizeof head_hash, "%s", (const char *)sqlite3_column_text(st, 1));
    }
    sqlite3_finalize(st);
    if (r->gen != head + 1 || (r->gen > 1 && strcmp(r->parent, head_hash) != 0))
        return okd_fail(&c->err, "conflict", "commit %lld of %s does not extend head %lld", r->gen, r->dir_id, head);

    if (!strcmp(r->op, "create")) {
        st = db_prep(c, "INSERT INTO dirs(dir_id,name,replicas,epoch,head_gen,head_hash,state) VALUES(?,?,?,?,0,'','ok')"
                        " ON CONFLICT(dir_id) DO UPDATE SET name=excluded.name, replicas=excluded.replicas");
        if (!st) return -1;
        sqlite3_bind_text(st, 1, r->dir_id, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(st, 2, r->name, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int64(st, 3, r->replicas);
        sqlite3_bind_int64(st, 4, r->epoch);
        if (step_done(c, st)) return -1;
    }
    if (!strcmp(r->op, "create") || !strcmp(r->op, "assign")) {
        st = db_prep(c, "DELETE FROM members WHERE dir_id=?");
        if (!st) return -1;
        sqlite3_bind_text(st, 1, r->dir_id, -1, SQLITE_TRANSIENT);
        if (step_done(c, st)) return -1;
        for (int i = 0; i < r->nstores; i++) {
            st = db_prep(c, "INSERT INTO members(dir_id,pos,store_id) VALUES(?,?,?)");
            if (!st) return -1;
            sqlite3_bind_text(st, 1, r->dir_id, -1, SQLITE_TRANSIENT);
            sqlite3_bind_int(st, 2, i);
            sqlite3_bind_text(st, 3, r->stores[i], -1, SQLITE_TRANSIENT);
            if (step_done(c, st)) return -1;
            st = db_prep(c, "INSERT OR IGNORE INTO stores(store_id, path) VALUES(?, NULL)");
            if (!st) return -1;
            sqlite3_bind_text(st, 1, r->stores[i], -1, SQLITE_TRANSIENT);
            if (step_done(c, st)) return -1;
        }
    }
    if (!strcmp(r->op, "assign")) {
        st = db_prep(c, "INSERT OR REPLACE INTO retired(dir_id,store_id,epoch,generation,fenced) VALUES(?,?,?,?,0)");
        if (!st) return -1;
        sqlite3_bind_text(st, 1, r->dir_id, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(st, 2, r->old_store, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int64(st, 3, r->epoch);
        sqlite3_bind_int64(st, 4, r->gen);
        if (step_done(c, st)) return -1;
    }
    int exclusive = !strcmp(r->op, "put_excl");
    int put = exclusive || !strcmp(r->op, "put");
    int touch = put ? db_put_touches_parent(c, r->dir_id, r->path) : 0;
    if (touch < 0) return -1;
    if (exclusive && fold_exclusive_create(c, r)) return -1;
    if (exclusive || !strcmp(r->op, "put") || !strcmp(r->op, "delete")) {
        int del = !strcmp(r->op, "delete");
        if (del && retire_exclusive(c, r->dir_id, r->path)) return -1;
        st = db_prep(c, "INSERT OR REPLACE INTO entries(dir_id,path,generation,object,size,deleted,attrs) VALUES(?,?,?,?,?,?,?)");
        if (!st) return -1;
        sqlite3_bind_text(st, 1, r->dir_id, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(st, 2, r->path, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int64(st, 3, r->gen);
        sqlite3_bind_text(st, 4, del ? "" : r->object, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int64(st, 5, del ? 0 : r->size);
        sqlite3_bind_int(st, 6, del);
        sqlite3_bind_text(st, 7, r->attrs, -1, SQLITE_TRANSIENT);
        if (step_done(c, st)) return -1;
    }
    if (fold_tree(c, r)) return -1;
    if ((touch || !strcmp(r->op, "folder_create") || !strcmp(r->op, "trash") ||
         !strcmp(r->op, "trash_folder") || !strcmp(r->op, "rmdir") ||
         !strcmp(r->op, "trash_subtree") || !strcmp(r->op, "rmdir_grouped") ||
         !strcmp(r->op, "move") || !strcmp(r->op, "folder_rename") || !strcmp(r->op, "restore")) &&
        touch_parent(c, r, r->path)) return -1;
    if (r->new_path && *r->new_path && touch_parent(c, r, r->new_path)) return -1;
    if (!exclusive && r->idem && *r->idem) {
        st = db_prep(c, "INSERT OR REPLACE INTO idem(dir_id,key,generation,txid,op,path,object,size) VALUES(?,?,?,?,?,?,?,?)");
        if (!st) return -1;
        sqlite3_bind_text(st, 1, r->dir_id, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(st, 2, r->idem, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int64(st, 3, r->gen);
        sqlite3_bind_text(st, 4, r->txid, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(st, 5, r->op, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(st, 6, r->path ? r->path : "", -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(st, 7, r->object, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int64(st, 8, r->size);
        if (step_done(c, st)) return -1;
    }
    st = db_prep(c, "UPDATE dirs SET head_gen=?, head_hash=?, epoch=?, replicas=? WHERE dir_id=?");
    if (!st) return -1;
    sqlite3_bind_int64(st, 1, r->gen);
    sqlite3_bind_text(st, 2, r->hash, -1, SQLITE_TRANSIENT);
    sqlite3_bind_int64(st, 3, r->epoch);
    sqlite3_bind_int64(st, 4, r->replicas);
    sqlite3_bind_text(st, 5, r->dir_id, -1, SQLITE_TRANSIENT);
    return step_done(c, st);
}
