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

static const char *SCHEMA =
    "CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);"
    "CREATE TABLE stores(store_id TEXT PRIMARY KEY, path TEXT UNIQUE, root_ino INTEGER NOT NULL DEFAULT 0,"
    " root_dev INTEGER NOT NULL DEFAULT 0, registered_at INTEGER NOT NULL DEFAULT 0);"
    "CREATE TABLE dirs(dir_id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE, replicas INTEGER NOT NULL,"
    " epoch INTEGER NOT NULL, head_gen INTEGER NOT NULL, head_hash TEXT NOT NULL, state TEXT NOT NULL,"
    " detail TEXT NOT NULL DEFAULT '');"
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
    "CREATE TABLE rebuild_report(dir_id TEXT PRIMARY KEY, report TEXT NOT NULL);";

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

sqlite3_stmt *db_prep(okd_ctx *c, const char *sql) {
    sqlite3_stmt *st = NULL;
    if (sqlite3_prepare_v2(c->db, sql, -1, &st, NULL) != SQLITE_OK) {
        okd_fail(&c->err, "io_error", "database prepare: %s", sqlite3_errmsg(c->db));
        return NULL;
    }
    return st;
}

int db_meta_get(sqlite3 *db, const char *key, char *out, size_t n) {
    sqlite3_stmt *st = NULL;
    int found = 0;
    if (sqlite3_prepare_v2(db, "SELECT value FROM meta WHERE key=?", -1, &st, NULL) != SQLITE_OK) return -1;
    sqlite3_bind_text(st, 1, key, -1, SQLITE_TRANSIENT);
    if (sqlite3_step(st) == SQLITE_ROW) {
        snprintf(out, n, "%s", (const char *)sqlite3_column_text(st, 0));
        found = 1;
    }
    sqlite3_finalize(st);
    return found ? 0 : -1;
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
        sqlite3_exec(db, SCHEMA, NULL, NULL, &msg) != SQLITE_OK || db_meta_set(db, "schema_version", ver) ||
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

int ctx_lock_state(okd_ctx *c, int exclusive) {
    if (c->lock_fd < 0) {
        c->lock_fd = open(c->lock_path, O_RDWR | O_CREAT | O_NOFOLLOW | O_CLOEXEC, 0600);
        if (c->lock_fd < 0) return okd_fail(&c->err, "io_error", "open state lock: %s", strerror(errno));
    }
    const char *t = getenv("OKDISK_LOCK_TIMEOUT_MS");
    long timeout = t ? atol(t) : 30000;
    for (long waited = 0;; waited += 50) {
        if (flock(c->lock_fd, (exclusive ? LOCK_EX : LOCK_SH) | LOCK_NB) == 0) break;
        if (errno != EWOULDBLOCK && errno != EINTR)
            return okd_fail(&c->err, "io_error", "flock state: %s", strerror(errno));
        if (waited >= timeout)
            return okd_fail(&c->err, "locked", "another okdisk process holds the state lock");
        usleep(50000);
    }
    /* test hook: hold the lock for a while to exercise competing writers */
    const char *hold = getenv("OKDISK_TEST_HOLD_LOCK_MS");
    if (hold && exclusive) usleep((useconds_t)atol(hold) * 1000);
    return 0;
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
    if (ctx_lock_state(c, exclusive)) return -1;

    int exists = stat(c->db_path, &st) == 0;
    if (!exists && !create) return okd_fail(&c->err, "not_initialized", "no catalog database in state directory");
    int flags = readonly && exists ? SQLITE_OPEN_READONLY : SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE;
    if (sqlite3_open_v2(c->db_path, &c->db, flags | SQLITE_OPEN_NOFOLLOW, NULL) != SQLITE_OK)
        return okd_fail(&c->err, "io_error", "open database: %s", c->db ? sqlite3_errmsg(c->db) : "?");
    if (db_configure(c->db, flags == SQLITE_OPEN_READONLY))
        return okd_fail(&c->err, "io_error", "configure database: %s", sqlite3_errmsg(c->db));
    if (!exists) {
        char cat[OKD_ID_HEX + 1];
        if (okd_random_id(cat, &c->err) || db_schema_create(c->db, &c->err)) return -1;
        if (db_meta_set(c->db, "catalog_id", cat) || db_meta_set(c->db, "kind", "authoritative"))
            return okd_fail(&c->err, "io_error", "initialise catalog: %s", sqlite3_errmsg(c->db));
    }
    char ver[16];
    if (db_meta_get(c->db, "schema_version", ver, sizeof ver) || atoi(ver) != OKD_SCHEMA_VERSION)
        return okd_fail(&c->err, "candidate_invalid", "database schema version unsupported or unreadable");
    if (db_meta_get(c->db, "catalog_id", c->catalog_id, sizeof c->catalog_id) ||
        !is_hex_id(c->catalog_id, OKD_ID_HEX))
        return okd_fail(&c->err, "corrupt", "database has no valid catalog id");
    if (db_meta_get(c->db, "kind", c->kind, sizeof c->kind)) strcpy(c->kind, "authoritative");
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
    int cap = 0;
    while (sqlite3_step(st) == SQLITE_ROW) {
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
    return 0;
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
    sqlite3_stmt *st = db_prep(c, "SELECT name, replicas, epoch, head_gen, head_hash, state, detail FROM dirs WHERE dir_id=?");
    if (!st) return -1;
    sqlite3_bind_text(st, 1, dir_id, -1, SQLITE_TRANSIENT);
    if (sqlite3_step(st) != SQLITE_ROW) { sqlite3_finalize(st); return 0; }
    snprintf(d->id, sizeof d->id, "%s", dir_id);
    snprintf(d->name, sizeof d->name, "%s", (const char *)sqlite3_column_text(st, 0));
    d->replicas = sqlite3_column_int64(st, 1);
    d->epoch = sqlite3_column_int64(st, 2);
    d->head_gen = sqlite3_column_int64(st, 3);
    snprintf(d->head_hash, sizeof d->head_hash, "%s", (const char *)sqlite3_column_text(st, 4));
    snprintf(d->state, sizeof d->state, "%s", (const char *)sqlite3_column_text(st, 5));
    snprintf(d->detail, sizeof d->detail, "%s", (const char *)sqlite3_column_text(st, 6));
    sqlite3_finalize(st);
    st = db_prep(c, "SELECT store_id FROM members WHERE dir_id=? ORDER BY pos");
    if (!st) return -1;
    sqlite3_bind_text(st, 1, dir_id, -1, SQLITE_TRANSIENT);
    while (sqlite3_step(st) == SQLITE_ROW && d->nmembers < OKD_MAX_R)
        snprintf(d->members[d->nmembers++], OKD_ID_HEX + 1, "%s", (const char *)sqlite3_column_text(st, 0));
    sqlite3_finalize(st);
    st = db_prep(c, "SELECT txid, generation FROM pending WHERE dir_id=?");
    if (!st) return -1;
    sqlite3_bind_text(st, 1, dir_id, -1, SQLITE_TRANSIENT);
    if (sqlite3_step(st) == SQLITE_ROW) {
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

/* Fold one verified commit record into the index. Caller owns the transaction. */
int db_apply_record(okd_ctx *c, const okd_record *r) {
    sqlite3_stmt *st;
    long long head = 0;
    char head_hash[OKD_SHA_HEX + 1] = "";
    st = db_prep(c, "SELECT head_gen, head_hash FROM dirs WHERE dir_id=?");
    if (!st) return -1;
    sqlite3_bind_text(st, 1, r->dir_id, -1, SQLITE_TRANSIENT);
    int exists = sqlite3_step(st) == SQLITE_ROW;
    if (exists) {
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
    if (!strcmp(r->op, "put") || !strcmp(r->op, "delete")) {
        int del = !strcmp(r->op, "delete");
        st = db_prep(c, "INSERT OR REPLACE INTO entries(dir_id,path,generation,object,size,deleted) VALUES(?,?,?,?,?,?)");
        if (!st) return -1;
        sqlite3_bind_text(st, 1, r->dir_id, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(st, 2, r->path, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int64(st, 3, r->gen);
        sqlite3_bind_text(st, 4, del ? "" : r->object, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int64(st, 5, del ? 0 : r->size);
        sqlite3_bind_int(st, 6, del);
        if (step_done(c, st)) return -1;
    }
    if (r->idem && *r->idem) {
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
