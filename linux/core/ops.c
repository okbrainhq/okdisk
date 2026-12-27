/* ops.c - register, mkdir, put, get, delete, preflight, status and the publication protocol. */
#include "okd.h"
#include <errno.h>
#include <limits.h>
#include <fcntl.h>
#include <dirent.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

/* ---------------- shared helpers ---------------- */

int load_member_stores(okd_ctx *c, char ids[][OKD_ID_HEX + 1], int n, okd_store **out, int lock,
                              int require_all) {
    for (int i = 0; i < n; i++) out[i] = NULL;
    for (int i = 0; i < n; i++) {
        okd_store *s = ctx_store(c, ids[i]);
        out[i] = s;
        if (!s || !s->path) {
            if (require_all)
                return okd_fail(&c->err, "replica_unavailable", "assigned store %s has no known path", ids[i]);
            continue;
        }
        if (s->fd < 0 && store_open(s, c->catalog_id, 1) != 0) {
            if (require_all)
                return okd_fail(&c->err, "replica_unavailable", "assigned store %s is unavailable (%s)", s->id,
                                s->reason);
            continue;
        }
        if (lock && store_lock(s, 1, &c->err)) {
            if (!strcmp(c->err.code, "locked")) return -1;
            if (require_all) return okd_fail(&c->err, "replica_unavailable", "%s", c->err.msg);
            snprintf(s->reason, sizeof s->reason, "%s", c->err.code[0] ? c->err.code : "io_error");
            s->online = 0;
            store_close(s);
            c->err.code[0] = 0;
            continue;
        }
    }
    return 0;
}

int dir_members_missing_status(okd_ctx *c, const okd_dir *d) {
    int online = 0;
    for (int i = 0; i < d->nmembers; i++) {
        okd_store *s = ctx_store(c, d->members[i]);
        if (!s || !s->path) continue;
        if (s->fd >= 0 && s->online) { online++; continue; }
        if (store_open(s, c->catalog_id, 1) == 0) { online++; continue; }
        if (!store_reason_missing(s->reason))
            return okd_fail(&c->err, "replica_unavailable", "assigned store %s is unavailable (%s)", s->id, s->reason);
    }
    return online == 0 ? 1 : 0;
}

/*
 * A store read/write failed before any decision was recorded (nothing visible changed). Keep the
 * cause recognisable (FAULTS.md F6): a full store or exhausted quota stays no_space, any other
 * I/O failure is replica_unavailable (the store cannot take the write now), and the low-level
 * code is reported as "cause". Other codes become other_code when given, else are kept.
 * what (optional) prefixes the message, which always keeps the store's own error text.
 */
int report_store_failure(okd_ctx *c, const char *other_code, const char *what) {
    char code[sizeof c->err.code];
    int io = !strcmp(c->err.code, "io_error"), full = !strcmp(c->err.code, "no_space");
    if (io || full) {
        jw_str(&c->out, "cause", c->err.code);
        snprintf(code, sizeof code, "%s", full ? "no_space" : "replica_unavailable");
    } else {
        snprintf(code, sizeof code, "%s", other_code ? other_code : c->err.code[0] ? c->err.code : "internal");
    }
    if (what) return okd_fail(&c->err, code, "%s: %s", what, c->err.msg);
    return okd_fail(&c->err, code, "%s", c->err.msg);
}

/* post-decision failures stay in_doubt; this records what went wrong underneath */
static void note_cause(okd_ctx *c, const char *code) {
    if (!strcmp(code, "no_space") || !strcmp(code, "io_error")) jw_str(&c->out, "cause", code);
}

int transition_phase(okd_ctx *c, const char *tid, char phase[24]) {
    sqlite3_stmt *st = db_prep(c, "SELECT phase FROM transitions WHERE id=?");
    if (!st) return -1;
    sqlite3_bind_text(st, 1, tid, -1, SQLITE_TRANSIENT);
    int found = db_row(c, st, "transitions"); /* -1: unreadable (c->err set), never "no transition" */
    if (found == 1) snprintf(phase, 24, "%s", (const char *)sqlite3_column_text(st, 0));
    sqlite3_finalize(st);
    return found;
}

/*
 * The write fence for one member: its commit slot for the DB head must hold exactly the head
 * record, the next slot must be empty, and it must not be frozen by an unfinished rebalance or
 * retired from the directory. Any mismatch blocks the write (never a fallback to another store).
 */
int verify_member_fence_ex(okd_ctx *c, okd_dir *d, okd_store *s, okd_err *e, const char *allow_tid) {
    char rel[256];
    okd_buf b;
    snprintf(rel, sizeof rel, "dirs/%s/retired.json", d->id);
    if (store_exists(s, rel)) {
        /* a retirement fence from an older epoch is stale once the store was re-assigned later */
        buf_init(&b);
        long long ep = -1;
        if (read_file_at(s->fd, rel, 4096, &b, e) == 1) {
            jnode *j = json_parse(b.p, b.len, NULL);
            if (jint(j, "epoch", &ep)) ep = -1;
            json_free(j);
        }
        buf_free(&b);
        if (ep < 0 || ep >= d->epoch)
            return okd_fail(e, "conflict", "store %s carries a retirement fence for this directory", s->id);
    }
    snprintf(rel, sizeof rel, "dirs/%s/freeze.json", d->id);
    if (store_exists(s, rel)) {
        buf_init(&b);
        int ok = read_file_at(s->fd, rel, 4096, &b, e) == 1;
        jnode *j = ok ? json_parse(b.p, b.len, NULL) : NULL;
        buf_free(&b);
        const char *tid = jstr(j, "transition");
        char phase[24] = "";
        int found = tid ? transition_phase(c, tid, phase) : 0;
        int mine = tid && allow_tid && !strcmp(tid, allow_tid);
        json_free(j);
        if (found < 0 && !mine) {
            okd_err dbe = c->err;
            return okd_fail(e, dbe.code, "store %s is frozen and its transition cannot be read: %s", s->id, dbe.msg);
        }
        if (!mine && !(found == 1 && (!strcmp(phase, "done") || !strcmp(phase, "aborted"))))
            return okd_fail(e, "frozen", "store %s is frozen by a rebalance of this directory", s->id);
        /* else: our own freeze, or a leftover of a finished transition (removed by cleanup) */
    }
    okd_record r;
    int rc = store_read_commit(s, d->id, d->head_gen, &r, e);
    if (rc == 0) return okd_fail(e, "replica_stale", "store %s lacks generation %lld (run repair)", s->id, d->head_gen);
    if (rc < 0) return okd_fail(e, "replica_stale", "store %s: head record unreadable: %s", s->id, e->msg);
    int same = !strcmp(r.hash, d->head_hash);
    record_free(&r);
    if (!same) return okd_fail(e, "conflict", "store %s holds a different generation %lld", s->id, d->head_gen);
    commit_rel(d->id, d->head_gen + 1, rel);
    if (store_exists(s, rel))
        return okd_fail(e, "conflict", "store %s already holds generation %lld unknown to this catalog", s->id,
                        d->head_gen + 1);
    return 0;
}

int verify_member_fence(okd_ctx *c, okd_dir *d, okd_store *s, okd_err *e) {
    return verify_member_fence_ex(c, d, s, e, NULL);
}

int state_blocks_write(okd_ctx *c, okd_dir *d) {
    if (strcmp(c->kind, "authoritative") != 0)
        return okd_fail(&c->err, "read_only", "catalog is not authoritative (%s)", c->kind);
    if (d->has_pending) {
        jw_str(&c->out, "txid", d->pending_txid);
        jw_int(&c->out, "generation", d->pending_gen);
        return okd_fail(&c->err, "in_doubt", "generation %lld is in doubt; run repair", d->pending_gen);
    }
    if (!strcmp(d->state, "ok")) return 0;
    if (!strcmp(d->state, "frozen")) return okd_fail(&c->err, "frozen", "directory is frozen by a rebalance");
    if (!strcmp(d->state, "partial") || !strcmp(d->state, "unavailable"))
        return okd_fail(&c->err, "read_only", "latest generation unknown (verified at %lld); writes are blocked: %s",
                        d->head_gen, d->detail);
    if (!strcmp(d->state, "conflict")) return okd_fail(&c->err, "conflict", "directory has conflicting histories: %s", d->detail);
    if (!strcmp(d->state, "needs_repair"))
        return okd_fail(&c->err, "replica_stale", "directory needs repair before writes: %s", d->detail);
    return okd_fail(&c->err, "read_only", "directory state %s blocks writes", d->state);
}

/* Write the commit record to every target, then fold it into the index. After the pending row is
 * durable, every failure is reported as in_doubt (never rolled back); repair rolls forward. */
int finish_publication(okd_ctx *c, const okd_record *rec, okd_store **targets, int n) {
    char rel[256];
    commit_rel(rec->dir_id, rec->gen, rel);
    for (int i = 0; i < n; i++) {
        okd_err e = {{0}, {0}};
        if (store_publish(targets[i], rel, rec->raw, rec->rawlen, &e) < 0) {
            jw_str(&c->out, "txid", rec->txid);
            jw_int(&c->out, "generation", rec->gen);
            jw_str(&c->out, "id", rec->dir_id);
            note_cause(c, e.code);
            return okd_fail(&c->err, !strcmp(e.code, "conflict") ? "conflict" : "in_doubt",
                            "generation %lld published partially; store %s: %s", rec->gen, targets[i]->id, e.msg);
        }
        okd_crashpoint("after_commit_store");
    }
    okd_crashpoint("before_finalize");
    if (db_begin(c)) goto doubt;
    if (db_apply_record(c, rec)) { db_rollback(c); goto doubt; }
    sqlite3_stmt *st = db_prep(c, "DELETE FROM pending WHERE dir_id=?");
    if (!st) { db_rollback(c); goto doubt; }
    sqlite3_bind_text(st, 1, rec->dir_id, -1, SQLITE_TRANSIENT);
    int rc = sqlite3_step(st);
    sqlite3_finalize(st);
    if (rc != SQLITE_DONE) { db_step_failed(c, rc, "finalize"); goto doubt; }
    if (db_commit(c)) { db_rollback(c); goto doubt; }
    return 0;
doubt:
    jw_str(&c->out, "txid", rec->txid);
    jw_int(&c->out, "generation", rec->gen);
    jw_str(&c->out, "id", rec->dir_id);
    note_cause(c, c->err.code);
    return okd_fail(&c->err, "in_doubt", "generation %lld is on all replicas but the index update failed: %s", rec->gen,
                    c->err.msg);
}

/* Durably record the decision (pending row), then publish. extra_sql runs inside the decision txn. */
static int decide_and_publish(okd_ctx *c, const okd_record *rec, okd_store **targets, int n, const char *insert_dir_name,
                              long long insert_replicas) {
    if (db_begin(c)) return -1;
    sqlite3_stmt *st;
    if (insert_dir_name) {
        st = db_prep(c, "INSERT INTO dirs(dir_id,name,replicas,epoch,head_gen,head_hash,state) VALUES(?,?,?,1,0,'','ok')");
        if (!st) { db_rollback(c); return -1; }
        sqlite3_bind_text(st, 1, rec->dir_id, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(st, 2, insert_dir_name, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int64(st, 3, insert_replicas);
        int rc = sqlite3_step(st);
        sqlite3_finalize(st);
        if (rc != SQLITE_DONE) {
            if (rc == SQLITE_CONSTRAINT) {
                db_rollback(c);
                return okd_fail(&c->err, "exists", "a directory with that name exists");
            }
            return db_step_failed(c, rc, "database");
        }
    }
    st = db_prep(c, "INSERT INTO pending(dir_id,txid,generation,record,record_hash,created_at) VALUES(?,?,?,?,?,?)");
    if (!st) { db_rollback(c); return -1; }
    sqlite3_bind_text(st, 1, rec->dir_id, -1, SQLITE_TRANSIENT);
    sqlite3_bind_text(st, 2, rec->txid, -1, SQLITE_TRANSIENT);
    sqlite3_bind_int64(st, 3, rec->gen);
    sqlite3_bind_text(st, 4, rec->raw, (int)rec->rawlen, SQLITE_TRANSIENT);
    sqlite3_bind_text(st, 5, rec->hash, -1, SQLITE_TRANSIENT);
    sqlite3_bind_int64(st, 6, okd_now());
    int rc = sqlite3_step(st);
    sqlite3_finalize(st);
    if (rc != SQLITE_DONE) return db_step_failed(c, rc, "database");
    if (db_commit(c)) return -1; /* nothing published: a clean failure */
    okd_crashpoint("after_pending");
    return finish_publication(c, rec, targets, n);
}

/* Build and parse-back a record so that rec->raw/hash are exactly what goes on disk. */
int seal_record(okd_ctx *c, okd_record *draft, okd_record *sealed) {
    okd_buf b;
    buf_init(&b);
    record_serialize(draft, &b);
    int rc = record_parse(b.p, b.len, sealed, &c->err);
    buf_free(&b);
    if (rc) return okd_fail(&c->err, "internal", "self-check of commit record failed: %s", c->err.msg);
    return 0;
}

static int store_path_conflict(okd_ctx *c, const char *real) {
    for (int i = 0; i < c->nstores; i++)
        if (c->stores[i].path && (path_is_within(real, c->stores[i].path) || path_is_within(c->stores[i].path, real)))
            return 1;
    return 0;
}

static void emit_dir_brief(okd_ctx *c, okd_dir *d) {
    jw_str(&c->out, "id", d->id);
    jw_str(&c->out, "name", d->name);
    jw_int(&c->out, "replicas", d->replicas);
}

/* ---------------- status ---------------- */

typedef struct {
    okd_jw w;
    int n;
} forgotten_list;

/* one dir-forget receipt as a status entry */
static int emit_forgotten(void *arg, const char *dir_id, const char *raw, const jnode *receipt) {
    forgotten_list *fl = arg;
    okd_jw *w = &fl->w;
    long long v;
    jw_obj(w, NULL);
    jw_str(w, "id", dir_id);
    jw_str(w, "name", jstr(receipt, "name"));
    if (!jint(receipt, "replicas", &v)) jw_int(w, "replicas", v);
    if (!jint(receipt, "generation", &v)) jw_int(w, "generation", v);
    jw_arr(w, "stores");
    const jnode *st = jget(receipt, "stores");
    for (const jnode *k = st && st->t == JN_ARR ? st->kids : NULL; k; k = k->next)
        if (k->t == JN_STR) jw_str(w, NULL, k->s);
    jw_end_arr(w);
    if (!jint(receipt, "time", &v)) jw_int(w, "forgotten_at", v);
    jw_end_obj(w);
    fl->n++;
    return 0;
}

int op_status(okd_ctx *c) {
    jw_bool(&c->out, "initialized", 1);
    jw_str(&c->out, "catalog_id", c->catalog_id);
    jw_str(&c->out, "kind", c->kind);
    jw_str(&c->out, "state_dir", c->state_dir);
    jw_arr(&c->out, "stores");
    for (int i = 0; i < c->nstores; i++) {
        okd_store *s = &c->stores[i];
        if (s->path) store_open(s, c->catalog_id, 1);
        else snprintf(s->reason, sizeof s->reason, "path_unknown");
        jw_obj(&c->out, NULL);
        jw_str(&c->out, "id", s->id);
        jw_str(&c->out, "path", s->path);
        jw_bool(&c->out, "online", s->online);
        if (!s->online) jw_str(&c->out, "reason", s->reason);
        int shared = 0;
        for (int k = 0; k < c->nstores; k++)
            if (k != i && c->stores[k].online && s->online && c->stores[k].cur_dev == s->cur_dev) shared = 1;
        jw_bool(&c->out, "shares_filesystem", shared);
        jw_end_obj(&c->out);
    }
    jw_end_arr(&c->out);
    jw_arr(&c->out, "dirs");
    sqlite3_stmt *st = db_prep(c, "SELECT dir_id FROM dirs ORDER BY name");
    if (!st) return -1;
    int row;
    while ((row = db_row(c, st, "dirs")) == 1) {
        okd_dir d;
        char id[OKD_ID_HEX + 1];
        snprintf(id, sizeof id, "%s", (const char *)sqlite3_column_text(st, 0));
        int lr = dir_load(c, id, &d);
        if (lr < 0) { sqlite3_finalize(st); return -1; } /* a read error never hides a directory */
        if (lr != 1) continue;
        if (d.trash_id[0]) continue; /* listed under trashed_dirs or purged_dirs */
        jw_obj(&c->out, NULL);
        emit_dir_brief(c, &d);
        jw_int(&c->out, "generation", d.head_gen);
        jw_int(&c->out, "epoch", d.epoch);
        jw_str(&c->out, "state", d.has_pending ? "in_doubt" : d.state);
        if (*d.detail) jw_str(&c->out, "detail", d.detail);
        /* the catalog is behind when any online member holds a newer generation (F1) */
        long long behind = 0;
        for (int k = 0; k < d.nmembers && !behind; k++) {
            okd_store *s = ctx_store(c, d.members[k]);
            long long nw = 0;
            if (s && s->online && proof_store_newer(c, &d, s, &nw) == 1) behind = nw;
        }
        jw_bool(&c->out, "catalog_behind", behind > 0);
        if (behind) jw_int(&c->out, "newer_generation_seen", behind);
        jw_bool(&c->out, "latest_unknown",
                behind || !strcmp(d.state, "partial") || !strcmp(d.state, "unavailable"));
        jw_bool(&c->out, "writable",
                !behind && !d.has_pending && !strcmp(d.state, "ok") && !strcmp(c->kind, "authoritative"));
        if (d.has_pending) jw_str(&c->out, "pending_txid", d.pending_txid);
        jw_arr(&c->out, "stores");
        int online = 0;
        for (int k = 0; k < d.nmembers; k++) {
            jw_str(&c->out, NULL, d.members[k]);
            okd_store *s = ctx_store(c, d.members[k]);
            if (s && s->online) online++;
        }
        jw_end_arr(&c->out);
        jw_int(&c->out, "stores_online", online);
        sqlite3_stmt *tq = db_prep(c, "SELECT id, old_store, new_store, phase FROM transitions"
                                      " WHERE dir_id=? AND phase IN ('frozen','staged','cutover') LIMIT 1");
        if (!tq) { sqlite3_finalize(st); return -1; }
        sqlite3_bind_text(tq, 1, d.id, -1, SQLITE_TRANSIENT);
        int trow = db_row(c, tq, "transitions");
        if (trow == 1) {
            jw_obj(&c->out, "active_transition");
            jw_str(&c->out, "id", (const char *)sqlite3_column_text(tq, 0));
            jw_str(&c->out, "old_store", (const char *)sqlite3_column_text(tq, 1));
            jw_str(&c->out, "new_store", (const char *)sqlite3_column_text(tq, 2));
            jw_str(&c->out, "phase", (const char *)sqlite3_column_text(tq, 3));
            jw_end_obj(&c->out);
        }
        sqlite3_finalize(tq);
        if (trow < 0) { sqlite3_finalize(st); return -1; }
        jw_end_obj(&c->out);
    }
    sqlite3_finalize(st);
    jw_end_arr(&c->out);
    if (row < 0) return -1; /* a short directory list is never reported as the whole catalog */
    /* directories in the bin (dir-delete): restorable with trash-restore TRASH_ID */
    jw_arr(&c->out, "trashed_dirs");
    st = db_prep(c, "SELECT dir_id, name, trash_id, trashed_gen, trashed_at, replicas FROM dirs"
                    " WHERE trash_id!='' AND trash_id!='" OKD_PURGED_DIR "' ORDER BY trashed_at DESC, dir_id");
    if (!st) return -1;
    while ((row = db_row(c, st, "dirs")) == 1) {
        jw_obj(&c->out, NULL);
        jw_str(&c->out, "id", (const char *)sqlite3_column_text(st, 0));
        jw_str(&c->out, "name", (const char *)sqlite3_column_text(st, 1));
        jw_str(&c->out, "trash_id", (const char *)sqlite3_column_text(st, 2));
        jw_int(&c->out, "deleted_generation", sqlite3_column_int64(st, 3));
        jw_int(&c->out, "deleted_at", sqlite3_column_int64(st, 4));
        jw_int(&c->out, "replicas", sqlite3_column_int64(st, 5));
        jw_end_obj(&c->out);
    }
    sqlite3_finalize(st);
    jw_end_arr(&c->out);
    if (row < 0) return -1;
    jw_arr(&c->out, "purged_dirs");
    st = db_prep(c, "SELECT dir_id FROM dirs WHERE trash_id='" OKD_PURGED_DIR "' ORDER BY name, dir_id");
    if (!st) return -1;
    while ((row = db_row(c, st, "purged directories")) == 1) {
        okd_dir d;
        if (lookup_dir(c, (const char *)sqlite3_column_text(st, 0), &d)) { row = -1; break; }
        jw_obj(&c->out, NULL);
        jw_str(&c->out, "id", d.id);
        jw_str(&c->out, "name", d.name);
        jw_str(&c->out, "state", d.has_pending ? "in_doubt" : d.state);
        jw_arr(&c->out, "stores");
        for (int i = 0; i < d.nmembers; i++) jw_str(&c->out, NULL, d.members[i]);
        jw_end_arr(&c->out);
        jw_end_obj(&c->out);
    }
    sqlite3_finalize(st);
    jw_end_arr(&c->out);
    if (row < 0) return -1;
    /* directories dropped with dir-forget. The field appears only once there is one, so the
     * output for a catalog that never forgot a directory is unchanged. */
    forgotten_list fl;
    jw_init(&fl.w);
    fl.n = 0;
    jw_arr(&fl.w, NULL);
    int frc = proof_forgotten_each(c->db, &c->err, emit_forgotten, &fl);
    jw_end_arr(&fl.w);
    if (!frc && fl.n) jw_raw(&c->out, "forgotten_dirs", buf_cstr(&fl.w.b));
    jw_free(&fl.w);
    return frc; /* an unreadable receipt list is never "nothing forgotten" */
}

/* ---------------- store registration ---------------- */

static int subdir_is_empty(int fd, const char *name) {
    struct stat st;
    if (fstatat(fd, name, &st, AT_SYMLINK_NOFOLLOW) != 0 || !S_ISDIR(st.st_mode)) return 0;
    int sfd = openat(fd, name, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (sfd < 0) return 0;
    DIR *dh = fdopendir(sfd);
    if (!dh) { close(sfd); return 0; }
    int empty = 1;
    struct dirent *de;
    errno = 0;
    while ((de = readdir(dh)))
        if (strcmp(de->d_name, ".") && strcmp(de->d_name, "..")) { empty = 0; break; }
    if (errno) empty = 0;
    closedir(dh);
    return empty;
}

/* A directory may become a store only if it is empty, apart from filesystem metadata (lost+found)
 * and -- only for a verified retry of an interrupted registration of this catalog (its marker
 * is present) -- our own skeleton: empty real directories tmp, objects, dirs, catalog and regular
 * lock/marker files. Anything else (including a pre-existing
 * file inside tmp/ or objects/) is refused so cleanup can never treat user data as garbage. */
static int dir_is_registrable(int fd, int allow_skeleton) {
    int dfd = dup(fd);
    if (dfd < 0) return 0;
    DIR *dh = fdopendir(dfd);
    if (!dh) { close(dfd); return 0; }
    struct dirent *de;
    int ok = 1;
    errno = 0;
    while ((de = readdir(dh))) {
        const char *n = de->d_name;
        struct stat st;
        if (!strcmp(n, ".") || !strcmp(n, "..")) continue;
        if (!strcmp(n, "lost+found")) {
            if (fstatat(fd, n, &st, AT_SYMLINK_NOFOLLOW) != 0 || !S_ISDIR(st.st_mode)) ok = 0;
            continue;
        }
        if (allow_skeleton &&
            (!strcmp(n, "tmp") || !strcmp(n, "objects") || !strcmp(n, "dirs") || !strcmp(n, "catalog"))) {
            if (!subdir_is_empty(fd, n)) ok = 0;
            continue;
        }
        if (allow_skeleton && (!strcmp(n, "okdisk-store.lock") || !strcmp(n, "okdisk-store.json"))) {
            if (fstatat(fd, n, &st, AT_SYMLINK_NOFOLLOW) != 0 || !S_ISREG(st.st_mode)) ok = 0;
            continue;
        }
        ok = 0;
    }
    if (errno) ok = 0;
    closedir(dh);
    return ok;
}

int op_register(okd_ctx *c, const char *path) {
    struct stat st;
    if (lstat(path, &st) != 0) return okd_fail(&c->err, "invalid_path", "store path does not exist: %s", strerror(errno));
    if (S_ISLNK(st.st_mode)) return okd_fail(&c->err, "unsafe_path", "store path is a symlink");
    if (!S_ISDIR(st.st_mode)) return okd_fail(&c->err, "invalid_path", "store path is not a directory");
    char *real = okd_realpath(path);
    if (!real) return okd_fail(&c->err, "io_error", "resolve store path: %s", strerror(errno));
    int rc = -1;
    int fd = -1;
    if (!strcmp(real, "/")) { okd_fail(&c->err, "unsafe_path", "refusing the filesystem root"); goto out; }
    if (path_is_within(real, c->state_dir) || path_is_within(c->state_dir, real)) {
        okd_fail(&c->err, "unsafe_path", "store and state directory must not contain each other");
        goto out;
    }
    for (int i = 0; i < c->nstores; i++)
        if (c->stores[i].path && !strcmp(c->stores[i].path, real)) {
            okd_fail(&c->err, "exists", "path is already registered as store %s", c->stores[i].id);
            goto out;
        }
    if (store_path_conflict(c, real)) {
        okd_fail(&c->err, "unsafe_path", "store path contains or is inside an already registered store");
        goto out;
    }
    fd = open(real, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0) { okd_fail(&c->err, "io_error", "open store: %s", strerror(errno)); goto out; }
    fstat(fd, &st);
    char sid[OKD_ID_HEX + 1], scat[OKD_ID_HEX + 1];
    okd_err me = {{0}, {0}};
    int has_marker = store_read_marker(fd, sid, scat, &me) == 0;
    if (!has_marker && strcmp(me.code, "marker_missing") != 0) {
        okd_fail(&c->err, "exists", "path holds an unreadable store marker (%s); refusing", me.code);
        goto out;
    }
    if (has_marker && (strcmp(scat, c->catalog_id) != 0 || ctx_store(c, sid))) {
        /* only an interrupted registration of this catalog may be adopted */
        okd_fail(&c->err, "exists", "path already carries a store marker (store %s); use rebuild to recover it", sid);
        goto out;
    }
    if (!dir_is_registrable(fd, has_marker)) {
        okd_fail(&c->err, has_marker ? "exists" : "unsafe_path",
                 has_marker ? "path is already an OKDisk store with data; use rebuild to recover it"
                            : "store directory must be empty (only lost+found is allowed); remove any partial "
                              "skeleton left by an interrupted registration");
        goto out;
    }
    if (!has_marker && okd_random_id(sid, &c->err)) goto out;

    okd_store s;
    memset(&s, 0, sizeof s);
    memcpy(s.id, sid, sizeof sid);
    s.fd = fd;
    s.lock_fd = -1;
    if (mkdirs_at(fd, "tmp", &c->err) || mkdirs_at(fd, "objects", &c->err) || mkdirs_at(fd, "dirs", &c->err) ||
        mkdirs_at(fd, "catalog", &c->err))
        goto out;
    if (store_lock(&s, 1, &c->err)) goto out;
    if (!has_marker) {
        okd_buf m;
        buf_init(&m);
        buf_printf(&m, "{\"format\":\"okdisk-store-v1\",\"store_id\":\"%s\",\"catalog_id\":\"%s\",\"created\":%lld}\n",
                   sid, c->catalog_id, okd_now());
        int prc = store_publish(&s, "okdisk-store.json", m.p, m.len, &c->err);
        buf_free(&m);
        if (prc < 0) { close(s.lock_fd); goto out; }
    }
    close(s.lock_fd);
    okd_crashpoint("register_after_marker");
    sqlite3_stmt *q = db_prep(c, "INSERT INTO stores(store_id,path,root_ino,root_dev,registered_at) VALUES(?,?,?,?,?)");
    if (!q) goto out;
    sqlite3_bind_text(q, 1, sid, -1, SQLITE_TRANSIENT);
    sqlite3_bind_text(q, 2, real, -1, SQLITE_TRANSIENT);
    sqlite3_bind_int64(q, 3, (long long)st.st_ino);
    sqlite3_bind_int64(q, 4, (long long)st.st_dev);
    sqlite3_bind_int64(q, 5, okd_now());
    int sr = sqlite3_step(q);
    sqlite3_finalize(q);
    if (sr != SQLITE_DONE) {
        okd_fail(&c->err, sr == SQLITE_CONSTRAINT ? "exists" : "io_error", "record store: %s", sqlite3_errmsg(c->db));
        goto out;
    }
    struct stat sst;
    if (stat(c->state_dir, &sst) == 0 && sst.st_dev == st.st_dev)
        ctx_warn(c, "store_shares_state_filesystem", "store is on the same filesystem as the state directory");
    for (int i = 0; i < c->nstores; i++) {
        okd_store *o = &c->stores[i];
        if (o->path && store_open(o, c->catalog_id, 1) == 0 && o->cur_dev == (long long)st.st_dev)
            ctx_warn(c, "stores_share_filesystem", "store shares a filesystem with store %s", o->id);
    }
    jw_str(&c->out, "id", sid);
    jw_str(&c->out, "path", real);
    jw_bool(&c->out, "adopted", has_marker);
    rc = 0;
out:
    if (fd >= 0) close(fd);
    free(real);
    return rc;
}

/* Directories assigned to a store (placement load); -1 when the count cannot be read (c->err set):
 * an unreadable count is never 0, which would steer new directories onto a loaded store. */
static long long member_count(okd_ctx *c, const char *sid) {
    sqlite3_stmt *st = db_prep(c, "SELECT COUNT(*) FROM members WHERE store_id=?");
    if (!st) return -1;
    sqlite3_bind_text(st, 1, sid, -1, SQLITE_TRANSIENT);
    int row = db_row(c, st, "members count");
    long long n = row == 1 ? sqlite3_column_int64(st, 0) : -1;
    if (row == 0) okd_fail(&c->err, "corrupt", "catalog database read (members count): no result row");
    sqlite3_finalize(st);
    return n;
}

int op_unregister(okd_ctx *c, const char *sid) {
    if (!is_hex_id(sid, OKD_ID_HEX)) return okd_fail(&c->err, "invalid_argument", "invalid store id");
    if (strcmp(c->kind, "authoritative")) return okd_fail(&c->err, "read_only", "catalog is not authoritative");
    okd_store *target = ctx_store(c, sid);
    if (!target) return okd_fail(&c->err, "not_found", "store is not registered");

    /* The exclusive STATE lock serializes these checks with directory writers. A missing
     * directory row is not evidence that its assignment can be released. */
    sqlite3_stmt *q = db_prep(c,
        "SELECT EXISTS(SELECT 1 FROM pending),"
        " EXISTS(SELECT 1 FROM transitions t WHERE phase NOT IN ('done','aborted')"
        " AND (old_store=?1 OR new_store=?1 OR EXISTS(SELECT 1 FROM members m"
        " WHERE m.dir_id=t.dir_id AND m.store_id=?1))),"
        " EXISTS(SELECT 1 FROM members m LEFT JOIN dirs d ON d.dir_id=m.dir_id WHERE m.store_id=?1"
        " AND (d.dir_id IS NULL OR d.trash_id='')),"
        " EXISTS(SELECT 1 FROM members m JOIN dirs d ON d.dir_id=m.dir_id WHERE m.store_id=?1"
        " AND d.trash_id NOT IN ('','" OKD_PURGED_DIR "'))");
    if (!q) return -1;
    int sr = sqlite3_bind_text(q, 1, sid, -1, SQLITE_STATIC);
    if (sr != SQLITE_OK) {
        db_fail(&c->err, c->db, sr, "bind store id", NULL);
        sqlite3_finalize(q);
        return -1;
    }
    int row = db_row(c, q, "store removal preconditions");
    int pending = row == 1 && sqlite3_column_int(q, 0);
    int rebalancing = row == 1 && sqlite3_column_int(q, 1);
    int live = row == 1 && sqlite3_column_int(q, 2);
    int trashed = row == 1 && sqlite3_column_int(q, 3);
    sqlite3_finalize(q);
    if (row < 0) return -1;
    if (!row) return okd_fail(&c->err, "corrupt", "missing store removal preconditions");
    if (rebalancing) return okd_fail(&c->err, "conflict", "Finish the rebalance involving this store before removing it.");
    if (live) return okd_fail(&c->err, "conflict", "This store still holds assigned replicas of active directories. Rebalance them to another store first.");
    int missing = store_probe_missing(target, c->catalog_id);
    if (trashed && !missing)
        return okd_fail(&c->err, "conflict", "This store still holds directories in the Recycle Bin. Restore them before rebalancing, or permanently delete them before removing the store.");
    /* A pending directory creation can reference a store before any member rows exist. */
    if (pending) return okd_fail(&c->err, "in_doubt", "Resolve pending directory operations with repair before removing a store.");

    /* When the store is absent from disk, permanently delete any Recycle Bin directories assigned
     * to it first (publishing dir_purge to any remaining online members, or detaching in the
     * catalog when all members are missing) so removal does not deadlock with the Recycle Bin.
     * A purge that only the catalog knows is published first: the store must not leave with a
     * history that still lists the directory. */
    {
        q = db_prep(c, "SELECT d.dir_id FROM members m JOIN dirs d ON d.dir_id=m.dir_id"
                       " WHERE m.store_id=?1 AND d.trash_id!='' ORDER BY d.name, d.dir_id");
        if (!q) return -1;
        sr = sqlite3_bind_text(q, 1, sid, -1, SQLITE_STATIC);
        if (sr != SQLITE_OK) {
            db_fail(&c->err, c->db, sr, "bind store id", NULL);
            sqlite3_finalize(q);
            return -1;
        }
        char (*tids)[OKD_ID_HEX + 1] = NULL;
        size_t nt = 0, cap = 0;
        while ((row = db_row(c, q, "trashed store assignments")) == 1) {
            if (nt == cap) {
                size_t next = cap ? cap * 2 : 8;
                char (*p)[OKD_ID_HEX + 1] = realloc(tids, next * sizeof *tids);
                if (!p) {
                    sqlite3_finalize(q);
                    free(tids);
                    return okd_fail(&c->err, "internal", "allocate trashed directory list");
                }
                tids = p;
                cap = next;
            }
            snprintf(tids[nt++], OKD_ID_HEX + 1, "%s", (const char *)sqlite3_column_text(q, 0));
        }
        sqlite3_finalize(q);
        if (row < 0) { free(tids); return -1; }
        for (size_t i = 0; i < nt; i++) {
            okd_dir d;
            if (lookup_dir(c, tids[i], &d) || state_blocks_write(c, &d) ||
                (strcmp(d.trash_id, OKD_PURGED_DIR) ? purge_dir(c, &d, "dir_purge", d.trash_id)
                                                    : settle_detached_purges(c, &d))) {
                free(tids);
                return -1;
            }
            jw_free(&c->out);
            jw_init(&c->out);
        }
        free(tids);
    }

    /* A catalog flag alone does not prove permanent deletion. Verify each retained assignment
     * against its history before removing the registration; never change the historical members. */
    if (db_begin(c)) return -1;
    q = db_prep(c, "SELECT dir_id FROM members WHERE store_id=?");
    if (!q) goto rollback;
    sr = sqlite3_bind_text(q, 1, sid, -1, SQLITE_STATIC);
    if (sr != SQLITE_OK) {
        db_fail(&c->err, c->db, sr, "bind store id", NULL);
        sqlite3_finalize(q);
        goto rollback;
    }
    while ((row = db_row(c, q, "store removal assignments")) == 1) {
        const char *id = (const char *)sqlite3_column_text(q, 0);
        okd_dir d;
        okd_proof proof;
        if (lookup_dir(c, id, &d) || state_blocks_write(c, &d)) {
            sqlite3_finalize(q);
            goto rollback;
        }
        int last = 1;
        for (int m = 0; m < d.nmembers; m++)
            if (strcmp(d.members[m], sid) && ctx_store(c, d.members[m])) last = 0;
        okd_dirsum sum;
        int all_missing = missing ? dir_members_missing_status(c, &d) : 0;
        if (all_missing < 0) {
            sqlite3_finalize(q);
            goto rollback;
        }
        if (all_missing) {
            if (strcmp(d.trash_id, OKD_PURGED_DIR)) {
                okd_fail(&c->err, "corrupt", "assigned directory %s is not permanently deleted", d.id);
                sqlite3_finalize(q);
                goto rollback;
            }
            if (proof_dir(c, &d, PROOF_READ, &proof)) {
                sqlite3_finalize(q);
                goto rollback;
            }
            if (proof.uncertain) {
                okd_fail(&c->err, "replica_unavailable", "cannot verify directory %s: %s", d.id,
                         proof.note[0] ? proof.note : "store listing failed");
                sqlite3_finalize(q);
                goto rollback;
            }
            if (proof_db_sum(c->db, d.id, &sum, &c->err) || proof_check_detached_receipt(c, d.id, &sum) < 0) {
                sqlite3_finalize(q);
                goto rollback;
            }
        } else {
            if (proof_dir(c, &d, PROOF_WRITE, &proof)) {
                sqlite3_finalize(q);
                goto rollback;
            }
            sum = proof.sum;
        }
        if (last && proof_record_detached_purge(c, &sum)) {
            sqlite3_finalize(q);
            goto rollback;
        }
    }
    sqlite3_finalize(q);
    if (row < 0) goto rollback;

    /* Retired rows are part of the catalog proof. Completed transitions may explain durable
     * freeze records on remaining stores. Neither is disposable registration metadata. */
    q = db_prep(c, "DELETE FROM stores WHERE store_id=?");
    if (!q) goto rollback;
    sr = sqlite3_bind_text(q, 1, sid, -1, SQLITE_STATIC);
    if (sr == SQLITE_OK) sr = sqlite3_step(q);
    if (sr != SQLITE_DONE) db_fail(&c->err, c->db, sr, "remove store registration", NULL);
    sqlite3_finalize(q);
    if (sr != SQLITE_DONE) goto rollback;
    if (sqlite3_changes(c->db) != 1) {
        okd_fail(&c->err, "conflict", "store registration changed during removal");
        goto rollback;
    }
    /* Invalidate all unapplied plans, even if an empty store is later re-registered with the
     * same ID and path (which would otherwise reproduce the original fingerprint). */
    if (db_exec(c, "DELETE FROM cleanup_plans WHERE state='planned'") || db_commit(c)) goto rollback;
    jw_str(&c->out, "id", sid);
    return 0;
rollback:
    db_rollback(c);
    return -1;
}

/* ---------------- mkdir ---------------- */

/* With nids > 0 the caller pins the assignment: exactly R distinct store ids, each registered and
 * online, used in the order given; the automatic choice is skipped. */
int op_mkdir(okd_ctx *c, const char *name, const char *rstr, int nids, char **ids) {
    if (!valid_name(name)) return okd_fail(&c->err, "invalid_argument", "invalid directory name");
    char *end = NULL;
    long r = strtol(rstr, &end, 10);
    if (!end || *end || r < 1 || r > OKD_MAX_R) return okd_fail(&c->err, "invalid_argument", "R must be 1..%d", OKD_MAX_R);
    if (nids) {
        if (nids != r) return okd_fail(&c->err, "invalid_argument", "need exactly %ld store ids, got %d", r, nids);
        for (int i = 0; i < nids; i++) {
            if (!is_hex_id(ids[i], OKD_ID_HEX)) return okd_fail(&c->err, "invalid_argument", "invalid store id");
            for (int j = 0; j < i; j++)
                if (!strcmp(ids[i], ids[j])) return okd_fail(&c->err, "invalid_argument", "store %s is listed twice", ids[i]);
        }
    }
    if (strcmp(c->kind, "authoritative")) return okd_fail(&c->err, "read_only", "catalog is not authoritative");
    sqlite3_stmt *st = db_prep(c, "SELECT 1 FROM dirs WHERE name=? AND trash_id=''");
    if (!st) return -1;
    sqlite3_bind_text(st, 1, name, -1, SQLITE_TRANSIENT);
    /* names are unique among live directories (the bin excluded); an unreadable name check is not
     * "no duplicate" */
    int dup = db_row(c, st, "dirs by name");
    sqlite3_finalize(st);
    if (dup < 0) return -1;
    if (dup) return okd_fail(&c->err, "exists", "a directory named that already exists");

    okd_store *avail[256];
    long long load[256];
    int navail = 0;
    for (int i = 0; i < c->nstores && navail < 256; i++) {
        okd_store *s = &c->stores[i];
        if (!s->path || store_open(s, c->catalog_id, 1) != 0) continue;
        if (!nids && (load[navail] = member_count(c, s->id)) < 0) return -1;
        avail[navail++] = s;
    }
    okd_store *chosen[OKD_MAX_R];
    for (int k = 0; k < nids; k++) {
        okd_store *s = ctx_store(c, ids[k]);
        if (!s) return okd_fail(&c->err, "not_found", "store %s is not registered", ids[k]);
        if (s->fd < 0 && store_open(s, c->catalog_id, 1) != 0)
            return okd_fail(&c->err, "replica_unavailable", "store %s is unavailable (%s)", s->id, s->reason);
        chosen[k] = s;
    }
    if (!nids && navail < r) {
        jw_int(&c->out, "stores_available", navail);
        return okd_fail(&c->err, "insufficient_stores", "need %ld available stores, have %d", r, navail);
    }
    /* deterministic choice: prefer distinct filesystems, then least-loaded, then registration order */
    int used[256] = {0};
    for (int k = nids; k < r; k++) {
        int best = -1;
        long long bkey = 0;
        for (int i = 0; i < navail; i++) {
            if (used[i]) continue;
            int shares = 0;
            for (int j = 0; j < k; j++)
                if (chosen[j]->cur_dev == avail[i]->cur_dev) shares = 1;
            long long key = (long long)shares * 1000000000LL + load[i];
            if (best < 0 || key < bkey) { best = i; bkey = key; }
        }
        used[best] = 1;
        chosen[k] = avail[best];
    }
    for (int i = 0; i < r; i++)
        for (int j = i + 1; j < r; j++)
            if (chosen[i]->cur_dev == chosen[j]->cur_dev)
                ctx_warn(c, "stores_share_filesystem", "stores %s and %s are on the same filesystem", chosen[i]->id,
                         chosen[j]->id);
    if (r == 1) ctx_warn(c, "no_redundancy", "R=1 keeps a single copy");
    for (int i = 0; i < r; i++)
        if (store_lock(chosen[i], 1, &c->err)) return -1;

    okd_record draft, rec;
    memset(&draft, 0, sizeof draft);
    if (okd_random_id(draft.dir_id, &c->err) || okd_random_id(draft.txid, &c->err)) return -1;
    memcpy(draft.catalog_id, c->catalog_id, sizeof draft.catalog_id);
    draft.gen = 1;
    draft.epoch = 1;
    draft.replicas = r;
    draft.nstores = (int)r;
    for (int i = 0; i < r; i++) memcpy(draft.stores[i], chosen[i]->id, OKD_ID_HEX + 1);
    strcpy(draft.op, "create");
    draft.name = (char *)name;
    draft.time = okd_now();
    if (seal_record(c, &draft, &rec)) return -1;
    jw_str(&c->out, "id", rec.dir_id);
    int prc = decide_and_publish(c, &rec, chosen, (int)r, name, r);
    if (prc == 0) {
        sqlite3 *mem = NULL;
        okd_err pe = {{0}, {0}};
        okd_dirsum ps;
        if (proof_fold(&rec, 1, &mem, &pe) == 0 && proof_db_sum(mem, rec.dir_id, &ps, &pe) == 0) proof_cache_store(c, &ps);
        if (mem) sqlite3_close(mem);
        jw_str(&c->out, "name", name);
        jw_int(&c->out, "replicas", r);
        jw_int(&c->out, "generation", 1);
        jw_arr(&c->out, "stores");
        for (int i = 0; i < r; i++) jw_str(&c->out, NULL, chosen[i]->id);
        jw_end_arr(&c->out);
        /* advisory catalog hints so a rebuild can report directories whose stores are all absent */
        okd_buf h;
        buf_init(&h);
        okd_jw w;
        jw_init(&w);
        jw_obj(&w, NULL);
        jw_str(&w, "format", "okdisk-dirhint-v1");
        jw_str(&w, "catalog_id", c->catalog_id);
        jw_str(&w, "dir_id", rec.dir_id);
        jw_str(&w, "name", name);
        jw_int(&w, "replicas", r);
        jw_arr(&w, "stores");
        for (int i = 0; i < r; i++) jw_str(&w, NULL, chosen[i]->id);
        jw_end_arr(&w);
        jw_end_obj(&w);
        buf_put(&h, w.b.p, w.b.len);
        buf_put(&h, "\n", 1);
        jw_free(&w);
        char rel[128];
        snprintf(rel, sizeof rel, "catalog/%s.json", rec.dir_id);
        for (int i = 0; i < navail; i++) {
            okd_err e = {{0}, {0}};
            if (store_publish(avail[i], rel, h.p, h.len, &e) < 0)
                ctx_warn(c, "hint_write_failed", "store %s: %s", avail[i]->id, e.msg);
        }
        buf_free(&h);
    }
    record_free(&rec);
    return prc;
}

/* ---------------- put / delete ---------------- */

int lookup_dir(okd_ctx *c, const char *dir_id, okd_dir *d) {
    if (!is_hex_id(dir_id, OKD_ID_HEX)) return okd_fail(&c->err, "invalid_argument", "directory id must be 32 hex chars");
    int rc = dir_load(c, dir_id, d);
    if (rc < 0) return -1;
    if (rc == 0) {
        /* dropped on purpose (dir-forget): its receipt answers, whatever hints the stores still hold */
        int forgotten = proof_forgotten(c, dir_id);
        if (forgotten < 0) return -1;
        if (forgotten) return okd_fail(&c->err, "not_found", "directory was forgotten (dir-forget)");
        if (proof_dir_absent(c, dir_id)) return -1;
        return okd_fail(&c->err, "not_found", "directory not found");
    }
    return 0;
}

int lookup_live_dir(okd_ctx *c, const char *dir_id, okd_dir *d) {
    if (lookup_dir(c, dir_id, d)) return -1;
    if (!d->trash_id[0]) return 0;
    /* in the bin: "not found" for users, answered only from an index proven current */
    okd_proof pf;
    if (proof_dir(c, d, PROOF_READ, &pf)) return -1;
    if (!pf.index_verified || !pf.head_proven)
        return okd_fail(&c->err, "replica_unavailable", "cannot prove the directory state: %s",
                        pf.note[0] ? pf.note : "no reachable member holds the catalog head");
    if (!strcmp(d->trash_id, OKD_PURGED_DIR))
        return okd_fail(&c->err, "not_found", "directory was permanently deleted");
    jw_str(&c->out, "trash_id", d->trash_id);
    return okd_fail(&c->err, "not_found", "directory is in the bin (restore it with trash-restore)");
}

static int write_prepare(okd_ctx *c, okd_dir *d, okd_store **ms, int nms, const okd_record *draft, char out_hash[OKD_SHA_HEX + 1]) {
    okd_jw w;
    jw_init(&w);
    jw_obj(&w, NULL);
    jw_str(&w, "format", "okdisk-prepare-v1");
    jw_str(&w, "catalog_id", c->catalog_id);
    jw_str(&w, "dir_id", d->id);
    jw_str(&w, "txid", draft->txid);
    jw_int(&w, "base_generation", d->head_gen);
    jw_str(&w, "base", d->head_hash);
    jw_int(&w, "epoch", d->epoch);
    jw_str(&w, "op", draft->op);
    jw_str(&w, "path", draft->path ? draft->path : "");
    if (draft->new_path) jw_str(&w, "new_path", draft->new_path);
    jw_str(&w, "object", draft->object);
    jw_int(&w, "size", draft->size);
    jw_str(&w, "idempotency_key", draft->idem ? draft->idem : "");
    jw_int(&w, "time", draft->time);
    if (draft->attrs[0]) jw_str(&w, "attrs", draft->attrs);
    jw_end_obj(&w);
    buf_put(&w.b, "\n", 1);
    sha_hex(w.b.p, w.b.len, out_hash);
    char rel[256];
    snprintf(rel, sizeof rel, "dirs/%s/prepare/%s.json", d->id, draft->txid);
    for (int i = 0; i < nms; i++)
        if (store_publish(ms[i], rel, w.b.p, w.b.len, &c->err) < 0) {
            jw_free(&w);
            char what[96];
            snprintf(what, sizeof what, "prepare on store %s failed", ms[i]->id);
            return report_store_failure(c, NULL, what);
        }
    jw_free(&w);
    return 0;
}

/* The payload builder, like validation, may return 1 for a proven no-op. In particular, the
 * PATCH read and synthesis happen here, not in a separate CLI invocation or before proof. */
typedef int (*payload_fn)(okd_ctx *, okd_dir *, okd_record *, okd_store **, void *, int *, okd_object_overlay *);
static int mutate_with_payload(okd_ctx *c, okd_dir *d, okd_record *tmpl, int infd, const char *key,
                               okd_validate_fn validate, payload_fn payload, void *arg, okd_record *sealed_out) {
    okd_store *ms[OKD_MAX_R];
    if (sealed_out) memset(sealed_out, 0, sizeof *sealed_out);
    if (load_member_stores(c, d->members, d->nmembers, ms, 1, 1)) return -1;
    if (d->nmembers != d->replicas)
        return okd_fail(&c->err, "conflict", "assignment has %d stores but R=%lld", d->nmembers, d->replicas);
    /* no new history on top of a purge that only the catalog knows about */
    if (settle_detached_purges(c, d)) return -1;
    for (int i = 0; i < d->nmembers; i++)
        if (verify_member_fence(c, d, ms[i], &c->err)) return -1;
    /* the index must agree with the verified history before it decides anything (F5) */
    okd_proof pf;
    if (proof_dir(c, d, PROOF_WRITE, &pf)) return -1;
    /* tree checks run against the index just proven equal to the verified, current history */
    int check = validate ? validate(c, d, tmpl, arg) : 0;
    if (check) return check < 0 ? -1 : 0;
    okd_object_overlay overlay = {0};
    if (payload) {
        check = payload(c, d, tmpl, ms, arg, &infd, &overlay);
        if (check) return check < 0 ? -1 : 0;
    }
    int simple = !strcmp(tmpl->op, "put");
    /* Create under a managed parent updates two rows. Range writes always
     * target an existing entry and retain the one-row fast path. */
    if (simple && !payload) {
        int touches = db_put_touches_parent(c, d->id, tmpl->path);
        if (touches < 0) return -1;
        if (touches) simple = 0;
    }
    unsigned long long old_entry[4], old_idem[4];
    int has_entry = 0, has_idem = 0;
    sqlite3 *snap = NULL;
    if (simple) {
        if (proof_row_digest(c->db, 0, d->id, tmpl->path, old_entry, &has_entry, &c->err)) return -1;
        if (key && *key && proof_row_digest(c->db, 1, d->id, key, old_idem, &has_idem, &c->err)) return -1;
    } else {
        snap = proof_snapshot(c, d->id); /* advisory: NULL only costs a replay later */
    }

    okd_record draft, rec;
    memset(&draft, 0, sizeof draft);
    memset(&rec, 0, sizeof rec);
    int rc = -1;
    if (okd_random_id(draft.txid, &c->err)) goto out;
    memcpy(draft.catalog_id, c->catalog_id, sizeof draft.catalog_id);
    memcpy(draft.dir_id, d->id, sizeof draft.dir_id);
    draft.gen = d->head_gen + 1;
    memcpy(draft.parent, d->head_hash, sizeof draft.parent);
    draft.epoch = d->epoch;
    draft.replicas = d->replicas;
    draft.nstores = d->nmembers;
    for (int i = 0; i < d->nmembers; i++) memcpy(draft.stores[i], d->members[i], OKD_ID_HEX + 1);
    snprintf(draft.op, sizeof draft.op, "%s", tmpl->op);
    draft.path = tmpl->path;
    draft.name = tmpl->name;
    draft.new_path = tmpl->new_path;
    memcpy(draft.trash, tmpl->trash, sizeof draft.trash);
    draft.idem = (char *)(key ? key : "");
    draft.time = okd_now();
    memcpy(draft.attrs, tmpl->attrs, sizeof draft.attrs);
    if (infd >= 0) {
        okd_range_builder range = {.limit = LLONG_MAX};
        if (store_put_object_from_fd(ms, d->nmembers, infd, overlay.base_fds ? &overlay : NULL,
                                     draft.object, &draft.size, &range, &c->err)) {
            range_discard(&range);
            rc = report_store_failure(c, NULL, NULL);
            goto out;
        }
        range_publish(&range, c->state_dir, c->catalog_id, draft.object, draft.size, LLONG_MAX);
        range_discard(&range);
        okd_crashpoint("after_objects");
    }
    if (write_prepare(c, d, ms, d->nmembers, &draft, draft.prepare)) goto out;
    okd_crashpoint("after_prepare");
    if (seal_record(c, &draft, &rec)) goto out;
    rc = decide_and_publish(c, &rec, ms, d->nmembers, NULL, 0);
    if (rc == 0) {
        if (simple) proof_advance(c, &pf.sum, &rec, has_entry ? old_entry : NULL, has_idem ? old_idem : NULL);
        else proof_advance_snapshot(c, snap, &rec);
        snap = NULL;
        jw_str(&c->out, "id", d->id);
        jw_int(&c->out, "generation", rec.gen);
        jw_str(&c->out, "txid", rec.txid);
    }
out:
    if (snap) sqlite3_close(snap);
    if (rc == 0 && sealed_out) *sealed_out = rec;
    else record_free(&rec);
    return rc;
}

int mutate_purge_stores(okd_ctx *c, okd_dir *d, okd_record *tmpl, okd_validate_fn validate, void *arg) {
    if (d->nmembers != d->replicas)
        return okd_fail(&c->err, "conflict", "assignment has %d stores but R=%lld", d->nmembers, d->replicas);
    okd_store *online[OKD_MAX_R];
    int n_online = 0, n_missing = 0;
    for (int i = 0; i < d->nmembers; i++) {
        okd_store *s = ctx_store(c, d->members[i]);
        if (!s || !s->path) { n_missing++; continue; }
        if (s->fd < 0 && store_open(s, c->catalog_id, 1) != 0) {
            if (store_reason_missing(s->reason)) { n_missing++; continue; }
            return okd_fail(&c->err, "replica_unavailable", "assigned store %s is unavailable (%s)", s->id, s->reason);
        }
        if (store_lock(s, 1, &c->err)) {
            if (!strcmp(c->err.code, "locked")) return -1;
            return okd_fail(&c->err, "replica_unavailable", "%s", c->err.msg);
        }
        online[n_online++] = s;
    }
    if (n_online == 0) {
        okd_proof pf;
        if (proof_dir(c, d, PROOF_READ, &pf)) return -1;
        if (pf.uncertain)
            return okd_fail(&c->err, "replica_unavailable", "cannot verify directory %s: %s", d->id,
                            pf.note[0] ? pf.note : "store listing failed");
        int check = validate ? validate(c, d, tmpl, arg) : 0;
        if (check) return check < 0 ? -1 : 0;
        return 2;
    }
    for (int i = 0; i < n_online; i++)
        if (verify_member_fence(c, d, online[i], &c->err)) return -1;
    okd_proof pf;
    if (proof_dir(c, d, PROOF_WRITE, &pf)) return -1;
    int check = validate ? validate(c, d, tmpl, arg) : 0;
    if (check) return check < 0 ? -1 : 0;
    sqlite3 *snap = proof_snapshot(c, d->id);

    okd_record draft, rec;
    memset(&draft, 0, sizeof draft);
    memset(&rec, 0, sizeof rec);
    int rc = -1;
    if (okd_random_id(draft.txid, &c->err)) goto out;
    memcpy(draft.catalog_id, c->catalog_id, sizeof draft.catalog_id);
    memcpy(draft.dir_id, d->id, sizeof draft.dir_id);
    draft.gen = d->head_gen + 1;
    memcpy(draft.parent, d->head_hash, sizeof draft.parent);
    draft.epoch = d->epoch;
    draft.replicas = d->replicas;
    draft.nstores = d->nmembers;
    for (int i = 0; i < d->nmembers; i++) memcpy(draft.stores[i], d->members[i], OKD_ID_HEX + 1);
    snprintf(draft.op, sizeof draft.op, "%s", tmpl->op);
    draft.path = tmpl->path;
    draft.name = tmpl->name;
    draft.new_path = tmpl->new_path;
    memcpy(draft.trash, tmpl->trash, sizeof draft.trash);
    draft.idem = (char *)"";
    draft.time = okd_now();
    memcpy(draft.attrs, tmpl->attrs, sizeof draft.attrs);
    if (write_prepare(c, d, online, n_online, &draft, draft.prepare)) goto out;
    okd_crashpoint("after_prepare");
    if (seal_record(c, &draft, &rec)) goto out;
    rc = decide_and_publish(c, &rec, online, n_online, NULL, 0);
    if (rc == 0) {
        proof_advance_snapshot(c, snap, &rec);
        snap = NULL;
        if (n_missing > 0)
            ctx_warn(c, "store_missing", "purged directory %s on %d available store(s); %d missing store(s) skipped",
                     d->id, n_online, n_missing);
        jw_str(&c->out, "id", d->id);
        jw_int(&c->out, "generation", rec.gen);
        jw_str(&c->out, "txid", rec.txid);
    }
out:
    if (snap) sqlite3_close(snap);
    record_free(&rec);
    return rc;
}

int mutate_ex(okd_ctx *c, okd_dir *d, okd_record *tmpl, int infd, const char *key, okd_validate_fn validate,
              void *arg, okd_record *sealed_out) {
    return mutate_with_payload(c, d, tmpl, infd, key, validate, NULL, arg, sealed_out);
}

static int mutate(okd_ctx *c, okd_dir *d, const char *op, const char *path, int infd, const char *key,
                  okd_validate_fn validate, void *arg, const char *attrs) {
    okd_record t, rec;
    memset(&t, 0, sizeof t);
    snprintf(t.op, sizeof t.op, "%s", op);
    t.path = (char *)path;
    if (attrs_resolve(&c->err, t.attrs, NULL, attrs, 0)) return -1;
    int rc = mutate_ex(c, d, &t, infd, key, validate, arg, &rec);
    if (rc == 0 && rec.gen) {
        jw_str(&c->out, "path", path);
        if (infd >= 0) {
            jw_int(&c->out, "size", rec.size);
            jw_str(&c->out, "sha256", rec.object);
            jw_bool(&c->out, "replayed", 0);
        }
        if (!strcmp(op, "trash")) jw_str(&c->out, "trash_id", rec.txid);
    }
    record_free(&rec);
    return rc;
}

/* put: a file never replaces a folder, and never lives below a file (schema v2 tree rules) */
static int validate_put(okd_ctx *c, okd_dir *d, okd_record *t, void *arg) {
    int over = tree_is_file(c, d->id, t->path);
    if (over < 0) return -1;
    if (over) return arg ? okd_fail(&c->err, "precondition_failed", "a file exists at that path") : 0;
    int f = tree_folder_exists(c, d->id, t->path);
    if (f < 0) return -1;
    if (f) return okd_fail(&c->err, arg ? "precondition_failed" : "conflict", "a folder exists at that path");
    int a = tree_ancestor_file(c, d->id, t->path);
    if (a < 0) return -1;
    if (a) return okd_fail(&c->err, arg ? "not_directory" : "conflict", "a parent folder of that path is a file");
    return 0;
}

static int lookup_entry(okd_ctx *c, okd_dir *d, const char *path, char obj[OKD_SHA_HEX + 1], long long *size,
                        long long *gen);

static int validate_exclusive(okd_ctx *c, okd_dir *d, okd_record *t, void *arg) {
    int used = arg ? db_exclusive_status(c, d->id, t->path, arg) : 0;
    if (used < 0) return -1;
    if (used == 2) return okd_fail(&c->err, "precondition_failed", "this verifier belongs to a retired creation");
    if (!used) {
        if (tree_require_parent(c, d->id, t->path)) return -1;
        return validate_put(c, d, t, &used); /* absent only, even without a verifier */
    }
    long long size, gen;
    char obj[OKD_SHA_HEX + 1];
    int f = lookup_entry(c, d, t->path, obj, &size, &gen);
    if (f < 0) return -1;
    if (!f) return okd_fail(&c->err, "corrupt", "live exclusive verifier has no file");
    jw_str(&c->out, "id", d->id);
    jw_str(&c->out, "path", t->path);
    jw_int(&c->out, "generation", gen);
    jw_int(&c->out, "size", size);
    jw_str(&c->out, "sha256", obj);
    jw_bool(&c->out, "replayed", 1);
    return 1;
}

static int put_from_open_fd(okd_ctx *c, okd_dir *d, const char *path, int fd, const char *key, int create_only,
                            const char *attrs) {
    if (lseek(fd, 0, SEEK_SET) < 0)
        return okd_fail(&c->err, "io_error", "seek input: %s", strerror(errno));
    if (key && !create_only) {
        sqlite3_stmt *q = db_prep(c, "SELECT generation, op, path, object, size FROM idem WHERE dir_id=? AND key=?");
        if (!q) return -1;
        sqlite3_bind_text(q, 1, d->id, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(q, 2, key, -1, SQLITE_TRANSIENT);
        int irow = db_row(c, q, "idempotency");
        if (irow < 0) { sqlite3_finalize(q); return -1; } /* never re-apply a key we could not look up */
        if (irow == 1) {
            okd_proof pf;
            if (proof_dir(c, d, PROOF_READ, &pf)) { sqlite3_finalize(q); return -1; }
            if (!pf.index_verified) {
                sqlite3_finalize(q);
                return okd_fail(&c->err, "replica_unavailable", "cannot verify the idempotency record: %s", pf.note);
            }
            long long gen = sqlite3_column_int64(q, 0), size = sqlite3_column_int64(q, 4);
            char kop[16], kpath[OKD_MAX_PATH + 1], kobj[OKD_SHA_HEX + 1], sha[OKD_SHA_HEX + 1];
            snprintf(kop, sizeof kop, "%s", (const char *)sqlite3_column_text(q, 1));
            snprintf(kpath, sizeof kpath, "%s", (const char *)sqlite3_column_text(q, 2));
            snprintf(kobj, sizeof kobj, "%s", (const char *)sqlite3_column_text(q, 3));
            sqlite3_finalize(q);
            okd_sha h;
            sha_init(&h);
            char buf[65536];
            ssize_t n;
            while ((n = read(fd, buf, sizeof buf)) > 0) sha_update(&h, buf, (size_t)n);
            sha_final_hex(&h, sha);
            if (n < 0) return okd_fail(&c->err, "io_error", "read input: %s", strerror(errno));
            if (strcmp(kop, "put") || strcmp(kpath, path) || strcmp(kobj, sha))
                return okd_fail(&c->err, "idempotency_conflict", "idempotency key was used for a different request");
            jw_str(&c->out, "id", d->id);
            jw_str(&c->out, "path", path);
            jw_int(&c->out, "generation", gen);
            jw_int(&c->out, "size", size);
            jw_str(&c->out, "sha256", sha);
            jw_bool(&c->out, "replayed", 1);
            return 0;
        }
        sqlite3_finalize(q);
    }
    if (state_blocks_write(c, d)) return -1;
    return mutate(c, d, create_only && key ? "put_excl" : "put", path, fd, key,
                  create_only ? validate_exclusive : validate_put, create_only ? (void *)key : NULL, attrs);
}

int op_put_fd(okd_ctx *c, const char *dir_id, const char *path, int fd, const char *key, int create_only,
              const char *attrs) {
    if (attrs && (!create_only || key))
        return okd_fail(&c->err, "invalid_argument", "create metadata requires absent-only PUT without a verifier");
    okd_dir d;
    if (lookup_live_dir(c, dir_id, &d)) return -1;
    if (!valid_logical_path(path)) return okd_fail(&c->err, "invalid_path", "invalid file path");
    if (key && !valid_idem_key(key)) return okd_fail(&c->err, "invalid_argument", "invalid idempotency key");
    struct stat st;
    if (fd < 0 || fstat(fd, &st) != 0 || !S_ISREG(st.st_mode))
        return okd_fail(&c->err, "invalid_argument", "input must be a regular file");
    return put_from_open_fd(c, &d, path, fd, key, create_only, attrs);
}

int op_put(okd_ctx *c, const char *dir_id, const char *path, const char *input, const char *key, int create_only,
           const char *attrs) {
    if (attrs && (!create_only || key))
        return okd_fail(&c->err, "invalid_argument", "create metadata requires absent-only PUT without a verifier");
    okd_dir d;
    if (lookup_live_dir(c, dir_id, &d)) return -1;
    if (!valid_logical_path(path)) return okd_fail(&c->err, "invalid_path", "invalid file path");
    if (key && !valid_idem_key(key)) return okd_fail(&c->err, "invalid_argument", "invalid idempotency key");
    int fd = open(input, O_RDONLY | O_CLOEXEC);
    if (fd < 0) return okd_fail(&c->err, "invalid_argument", "cannot open input file: %s", strerror(errno));
    struct stat st;
    if (fstat(fd, &st) != 0 || !S_ISREG(st.st_mode)) {
        close(fd);
        return okd_fail(&c->err, "invalid_argument", "input must be a regular file");
    }
    char *real = okd_realpath(input);
    if (real && store_path_conflict(c, real)) {
        free(real);
        close(fd);
        return okd_fail(&c->err, "unsafe_path", "input file lies inside a store");
    }
    free(real);
    int rc = put_from_open_fd(c, &d, path, fd, key, create_only, attrs);
    close(fd);
    return rc;
}

static int lookup_entry(okd_ctx *c, okd_dir *d, const char *path, char obj[OKD_SHA_HEX + 1], long long *size,
                        long long *gen) {
    sqlite3_stmt *q = db_prep(c, "SELECT object, size, generation, deleted FROM entries WHERE dir_id=? AND path=?");
    if (!q) return -1;
    sqlite3_bind_text(q, 1, d->id, -1, SQLITE_TRANSIENT);
    sqlite3_bind_text(q, 2, path, -1, SQLITE_TRANSIENT);
    int found = 0;
    int step = sqlite3_step(q);
    if (step == SQLITE_ROW && !sqlite3_column_int(q, 3)) {
        snprintf(obj, OKD_SHA_HEX + 1, "%s", (const char *)sqlite3_column_text(q, 0));
        *size = sqlite3_column_int64(q, 1);
        *gen = sqlite3_column_int64(q, 2);
        found = 1;
    }
    sqlite3_finalize(q);
    if (step != SQLITE_ROW && step != SQLITE_DONE) return db_fail(&c->err, c->db, step, "catalog index unreadable", "entries");
    return found;
}

/* ---------------- native mount offset write / resize ---------------- */

typedef struct {
    const char *scratch_dir;
    int input, scratch, base_fds[OKD_MAX_R];
    long long number, cap, length, base_size, base_gen, expected_gen;
    char base_sha[OKD_SHA_HEX + 1];
} patch_args;

static int decimal_size(const char *s, long long *out) {
    long long n = 0;
    if (!*s) return -1;
    for (; *s; s++) {
        if (*s < '0' || *s > '9' || n > (LLONG_MAX - (*s - '0')) / 10) return -1;
        n = n * 10 + (*s - '0');
    }
    *out = n;
    return 0;
}

static int patch_io_error(okd_ctx *c, const char *action, int er) {
    return okd_fail(&c->err, okd_errno_code(er), "%s: %s", action, strerror(er));
}

static int open_patch_scratch(okd_ctx *c, const char *dir) {
    char *real = okd_realpath(dir);
    if (!real) return patch_io_error(c, "resolve PATCH scratch directory", errno);
    if (store_path_conflict(c, real) || path_is_within(real, c->state_dir)) {
        free(real);
        return okd_fail(&c->err, "unsafe_path", "PATCH scratch must be outside stores and state");
    }
    int dfd = open(real, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    int er = errno;
    free(real);
    if (dfd < 0) return patch_io_error(c, "open PATCH scratch directory", er);
    char id[OKD_ID_HEX + 1], name[64];
    if (okd_random_id(id, &c->err)) { close(dfd); return -1; }
    snprintf(name, sizeof name, "patch-%s", id);
    int fd = openat(dfd, name, O_RDWR | O_CREAT | O_EXCL | O_NOFOLLOW | O_CLOEXEC, 0600);
    er = errno;
    if (fd >= 0 && unlinkat(dfd, name, 0) != 0) {
        er = errno;
        close(fd);
        fd = -1;
    }
    close(dfd);
    return fd < 0 ? patch_io_error(c, "create anonymous PATCH scratch", er) : fd;
}

/* Verify even bytes that will be overwritten/truncated, and return the same open fd
 * for cloning. If staging, copy the exact bytes being hashed (not a second open/read).
 * -1 means this base can't be used; -2 means writing the authoritative scratch failed. */
static int read_patch_base(okd_ctx *c, okd_store *s, patch_args *a, long long keep, okd_err *e) {
    char rel[128];
    object_rel(a->base_sha, rel);
    int fd = openat(s->fd, rel, O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC);
    if (fd < 0) {
        int er = errno;
        if (er == ENOENT) return okd_fail(e, "replica_unavailable", "store %s: PATCH base is missing", s->id);
        if (er == ELOOP) return okd_fail(e, "corrupt", "store %s: PATCH base is a symlink", s->id);
        return okd_fail(e, "io_error", "store %s: cannot open PATCH base: %s", s->id, strerror(er));
    }
    struct stat st;
    int rc = -1;
    if (fstat(fd, &st) != 0) goto read_error;
    if (!S_ISREG(st.st_mode) || st.st_size != a->base_size) goto corrupt;
    okd_sha hash;
    sha_init(&hash);
    char buf[65536], got[OKD_SHA_HEX + 1];
    long long left = a->base_size;
    for (;;) {
        /* The final byte probe detects growth without reading past the verified size limit. */
        size_t want = left > sizeof buf ? sizeof buf : left ? (size_t)left : 1;
        ssize_t n = read(fd, buf, want);
        if (n < 0) {
            if (errno == EINTR) continue;
            goto read_error;
        }
        if (!left) { if (n) goto corrupt; break; }
        if (!n) goto corrupt;
        left -= n;
        sha_update(&hash, buf, (size_t)n);
        if (keep) {
            size_t count = keep < n ? (size_t)keep : (size_t)n;
            if (write_sparse(a->scratch, buf, count)) {
                patch_io_error(c, "write PATCH scratch", errno);
                rc = -2;
                goto out;
            }
            keep -= (long long)count;
        }
    }
    sha_final_hex(&hash, got);
    if (strcmp(got, a->base_sha)) goto corrupt;
    return fd;
corrupt:
    okd_fail(e, "corrupt", "store %s: PATCH base does not match its type, size or hash", s->id);
    goto out;
read_error:
    okd_fail(e, "io_error", "store %s: cannot read PATCH base: %s", s->id, strerror(errno));
out:
    close(fd);
    return rc;
}

static int patch_base_error(okd_ctx *c, const okd_err *e) {
    if (strcmp(e->code, "io_error")) return okd_fail(&c->err, e->code, "%s", e->msg);
    jw_str(&c->out, "cause", "io_error");
    return okd_fail(&c->err, "replica_unavailable", "%s", e->msg);
}

static int path_attrs(okd_ctx *c, okd_dir *d, const char *path, int dir, char attrs[OKD_ATTRS_CAP], long long *gen) {
    sqlite3_stmt *q = db_prep(c, dir ? "SELECT attrs,generation FROM folders WHERE dir_id=? AND path=?" :
                                   "SELECT attrs,generation FROM entries WHERE dir_id=? AND path=? AND deleted=0");
    if (!q) return -1;
    sqlite3_bind_text(q, 1, d->id, -1, SQLITE_TRANSIENT);
    sqlite3_bind_text(q, 2, path, -1, SQLITE_TRANSIENT);
    int found = db_row(c, q, "path metadata");
    if (found > 0) {
        snprintf(attrs, OKD_ATTRS_CAP, "%s", sqlite3_column_text(q, 0));
        *gen = sqlite3_column_int64(q, 1);
    }
    sqlite3_finalize(q);
    return found;
}

typedef struct {
    const char *request;
    long long guard; /* -1: absent */
    int dir;
} attr_args;

static int prepare_attrs(okd_ctx *c, okd_dir *d, okd_record *t, void *arg) {
    attr_args *a = arg;
    long long gen = 0;
    char old[OKD_ATTRS_CAP] = "";
    int found = path_attrs(c, d, t->path, a->dir, old, &gen);
    if (found < 0) return -1;
    if (!found && a->dir) found = tree_folder_exists(c, d->id, t->path);
    if (found < 0) return -1;
    if (!found) return okd_fail(&c->err, "not_found", "metadata target is missing");
    if (a->guard >= 0 && gen != a->guard) return okd_fail(&c->err, "not_sync", "target generation changed");
    return attrs_resolve(&c->err, t->attrs, old, a->request, 0);
}

typedef struct { patch_args patch; attr_args attrs; } patch_request;

static int prepare_patch(okd_ctx *c, okd_dir *d, okd_record *t, okd_store **ms, void *arg, int *infd,
                         okd_object_overlay *overlay) {
    patch_request *request = arg;
    patch_args *a = &request->patch;
    int ancestor = tree_ancestor_file(c, d->id, t->path);
    if (ancestor < 0) return -1;
    if (ancestor) return okd_fail(&c->err, "not_directory", "a parent of the PATCH path is a file");
    int f = lookup_entry(c, d, t->path, a->base_sha, &a->base_size, &a->base_gen);
    if (f < 0) return -1;
    int folder = tree_folder_exists(c, d->id, t->path);
    if (folder < 0) return -1;
    /* This check and publication run under the same exclusive mutation lock. */
    if (a->expected_gen && (!f || folder || a->base_gen != a->expected_gen))
        return okd_fail(&c->err, "precondition_failed", "PATCH base generation changed");
    if (f && folder) return okd_fail(&c->err, "conflict", "PATCH path is both a file and a folder");
    if (folder) return okd_fail(&c->err, "is_directory", "PATCH path is a folder");
    if (!f) return okd_fail(&c->err, "not_found", "file not found");
    if (request->attrs.guard >= 0 && a->base_gen != request->attrs.guard)
        return okd_fail(&c->err, "not_sync", "target generation changed");
    if (!is_hex_id(a->base_sha, OKD_SHA_HEX) || a->base_size < 0)
        return okd_fail(&c->err, "corrupt", "invalid PATCH base metadata");
    if (a->base_size > a->cap) return okd_fail(&c->err, "too_large", "existing file exceeds the PATCH size limit");
    int offset_write = a->input >= 0;
    int noop = offset_write ? a->length == 0 : a->number == a->base_size;
    long long size = offset_write ? a->number + a->length : a->number;
    if (offset_write && size < a->base_size) size = a->base_size;
    long long keep = size < a->base_size ? size : a->base_size;
    if (!noop && (a->scratch = open_patch_scratch(c, a->scratch_dir)) < 0) return -1;
    int have_source = 0;
    okd_err first = {0};
    for (int i = 0; i < d->nmembers; i++) {
        okd_err e = {0};
        long long stage = !noop && !have_source ? keep : 0;
        int fd = read_patch_base(c, ms[i], a, stage, &e);
        if (fd >= 0) {
            a->base_fds[i] = fd;
            have_source = 1;
        } else {
            if (fd == -2) return -1;
            if (noop) return patch_base_error(c, &e);
            if (!first.code[0]) first = e;
            /* Discard any partial/unverified source before trying another replica. */
            if (stage && (ftruncate(a->scratch, 0) || lseek(a->scratch, 0, SEEK_SET) < 0))
                return patch_io_error(c, "reset PATCH scratch", errno);
        }
    }
    if (noop && !request->attrs.request) return 1;
    char old[OKD_ATTRS_CAP] = "";
    long long gen;
    if (path_attrs(c, d, t->path, 0, old, &gen) != 1) return -1;
    if (attrs_resolve(&c->err, t->attrs, old, request->attrs.request, !noop)) return -1;
    if (noop) {
        strcpy(t->op, "file_attrs");
        return 0;
    }
    if (!have_source) return patch_base_error(c, &first);
    if (offset_write) {
        char buf[65536];
        if (lseek(a->scratch, (off_t)a->number, SEEK_SET) < 0) return patch_io_error(c, "seek PATCH scratch", errno);
        for (long long left = a->length; left;) {
            ssize_t n = read(a->input, buf, left > sizeof buf ? sizeof buf : (size_t)left);
            if (n < 0 && errno == EINTR) continue;
            if (n <= 0) return patch_io_error(c, "read PATCH input", n < 0 ? errno : EIO);
            /* This write can overlap non-zero bytes: do not skip zero blocks here. */
            if (write_all(a->scratch, buf, (size_t)n)) return patch_io_error(c, "write PATCH scratch", errno);
            left -= n;
        }
    }
    if (set_sparse_size(a->scratch, (off_t)size) != 0 || lseek(a->scratch, 0, SEEK_SET) < 0)
        return patch_io_error(c, "finalize PATCH scratch", errno);
    *infd = a->scratch;
    /* No benefit in cloning if the result retains none of the original bytes. */
    if (keep && (!offset_write || a->number || a->length < a->base_size)) {
        overlay->base_fds = a->base_fds;
        overlay->offset = offset_write ? a->number : 0;
        overlay->length = offset_write ? a->length : 0;
    }
    return 0;
}

int op_patch(okd_ctx *c, const char *dir_id, const char *path, const char *number, const char *cap,
             const char *scratch_dir, const char *input, const char *if_generation, const char *attrs, long long guard) {
    patch_request request = {.patch = {.scratch_dir = scratch_dir, .input = -1, .scratch = -1},
                             .attrs = {.request = attrs, .guard = guard}};
    patch_args *a = &request.patch;
    for (int i = 0; i < OKD_MAX_R; i++) a->base_fds[i] = -1;
    if (!valid_logical_path(path)) return okd_fail(&c->err, "invalid_path", "invalid file path");
    if (decimal_size(number, &a->number) || decimal_size(cap, &a->cap) || (off_t)a->cap != a->cap)
        return okd_fail(&c->err, "invalid_argument", "offset, size and limit must be representable decimal byte counts");
    if (if_generation && (!input || decimal_size(if_generation, &a->expected_gen) || !a->expected_gen))
        return okd_fail(&c->err, "invalid_argument", "expected generation must be a positive decimal revision");
    if (a->number > a->cap) return okd_fail(&c->err, "too_large", "offset or size exceeds the PATCH size limit");
    okd_dir d;
    if (lookup_live_dir(c, dir_id, &d) || state_blocks_write(c, &d)) return -1;
    int rc = -1;
    if (input) {
        a->input = open(input, O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC);
        if (a->input < 0) return patch_io_error(c, "open PATCH input", errno);
        struct stat st;
        if (fstat(a->input, &st) != 0) { patch_io_error(c, "stat PATCH input", errno); goto close_files; }
        if (!S_ISREG(st.st_mode)) {
            okd_fail(&c->err, "invalid_argument", "PATCH input must be a regular file");
            goto close_files;
        }
        a->length = st.st_size;
        if (a->length > a->cap - a->number) {
            okd_fail(&c->err, "too_large", "write end exceeds the PATCH size limit");
            goto close_files;
        }
    }
    okd_record t = {.op = "put", .path = (char *)path}, rec;
    rc = mutate_with_payload(c, &d, &t, -1, NULL, NULL, prepare_patch, &request, &rec);
    if (rc == 0) {
        jw_str(&c->out, "path", path);
        if (!rec.gen) {
            jw_str(&c->out, "id", d.id);
            jw_int(&c->out, "generation", a->base_gen);
        }
        jw_int(&c->out, "size", rec.object[0] ? rec.size : a->base_size);
        jw_str(&c->out, "sha256", rec.object[0] ? rec.object : a->base_sha);
    }
    record_free(&rec);
close_files:
    if (a->input >= 0) close(a->input);
    if (a->scratch >= 0) close(a->scratch);
    for (int i = 0; i < OKD_MAX_R; i++) if (a->base_fds[i] >= 0) close(a->base_fds[i]);
    return rc;
}

int op_setattrs(okd_ctx *c, const char *dir_id, const char *path, const char *kind, const char *attrs,
                const char *guard, const char *size, const char *cap, const char *scratch) {
    attr_args a = {.request = attrs, .guard = -1, .dir = !strcmp(kind, "folder")};
    long long values[4];
    if ((!a.dir && strcmp(kind, "file")) || (guard[0] && (decimal_size(guard, &a.guard) || !a.guard)) ||
        attrs_parse(attrs, values, 1) || (!attrs[0] && !size) || (a.dir && size))
        return okd_fail(&c->err, "invalid_argument", "invalid SETATTR request");
    if (size) return op_patch(c, dir_id, path, size, cap, scratch, NULL, NULL, attrs[0] ? attrs : NULL, a.guard);
    if (!valid_logical_path(path)) return okd_fail(&c->err, "invalid_path", "invalid metadata path");
    okd_dir d;
    if (lookup_live_dir(c, dir_id, &d) || state_blocks_write(c, &d)) return -1;
    return mutate(c, &d, a.dir ? "folder_attrs" : "file_attrs", path, -1, NULL, prepare_attrs, &a, NULL);
}

int op_delete(okd_ctx *c, const char *dir_id, const char *path) {
    okd_dir d;
    if (lookup_live_dir(c, dir_id, &d)) return -1;
    if (!valid_logical_path(path)) return okd_fail(&c->err, "invalid_path", "invalid file path");
    char obj[OKD_SHA_HEX + 1];
    long long size, gen;
    int f = lookup_entry(c, &d, path, obj, &size, &gen);
    if (f < 0) return -1;
    if (state_blocks_write(c, &d)) return -1;
    if (!f) {
        okd_proof pf;
        if (proof_dir(c, &d, PROOF_READ, &pf)) return -1;
        if (!pf.index_verified || !pf.head_proven)
            return okd_fail(&c->err, "replica_unavailable", "cannot prove the file is absent: %s",
                            pf.note[0] ? pf.note : "no reachable member holds the catalog head");
        return okd_fail(&c->err, "not_found", "file not found");
    }
    /* files go to the bin (recoverable by trash-restore); the payload stays referenced */
    return mutate(c, &d, "trash", path, -1, NULL, NULL, NULL, NULL);
}

int op_preflight(okd_ctx *c, const char *dir_id) {
    okd_dir d;
    if (lookup_live_dir(c, dir_id, &d)) return -1;
    if (state_blocks_write(c, &d)) return -1;
    okd_store *ms[OKD_MAX_R];
    if (load_member_stores(c, d.members, d.nmembers, ms, 0, 1)) return -1;
    for (int i = 0; i < d.nmembers; i++)
        if (verify_member_fence(c, &d, ms[i], &c->err)) return -1;
    okd_proof pf;
    if (proof_dir(c, &d, PROOF_WRITE, &pf)) return -1;
    emit_dir_brief(c, &d);
    jw_int(&c->out, "generation", d.head_gen);
    return 0;
}

/* ---------------- get (verified, degraded-capable) ---------------- */

typedef struct {
    long long first, last, cap;
    const char *if_sha;
} get_range_args;

static void count_bytes(long long *total, ssize_t n) {
    *total = *total > LLONG_MAX - n ? LLONG_MAX : *total + n;
}

/* Hash the exact bytes written into the private stage, never a second read from the store. */
static int stage_intersection(int fd, okd_sha *slice, const char *buf, long long pos, ssize_t n,
                              long long start, long long stop) {
    long long lo = pos < start ? start : pos;
    long long hi = pos + n > stop ? stop : pos + n;
    if (lo >= hi) return 0;
    const char *p = buf + (size_t)(lo - pos);
    size_t len = (size_t)(hi - lo);
    if (slice) sha_update(slice, p, len);
    return write_all(fd, p, len);
}

enum { READ_OK, READ_HASH, READ_IO, READ_INDEX, READ_OUTPUT };

static int read_whole(int in, int out, const char *obj, long long size, long long start, long long stop,
                      okd_sha *slice, okd_range_builder *build, long long *bytes) {
    okd_sha h;
    sha_init(&h);
    char buf[OKD_BLOCK_BYTES];
    long long pos = 0;
    for (;;) {
        size_t want = size - pos >= (long long)sizeof buf ? sizeof buf : (size_t)(size - pos) + 1;
        ssize_t n = read(in, buf, want);
        if (n < 0 && errno == EINTR) continue;
        if (n < 0) return READ_IO;
        if (!n) break;
        count_bytes(bytes, n);
        if (n > size - pos) return READ_HASH;
        sha_update(&h, buf, (size_t)n);
        if (build) range_feed(build, buf, (size_t)n);
        if (stage_intersection(out, slice, buf, pos, n, start, stop)) return READ_OUTPUT;
        pos += n;
    }
    char got[OKD_SHA_HEX + 1];
    sha_final_hex(&h, got);
    return pos == size && !strcmp(got, obj) ? READ_OK : READ_HASH;
}

static void read_ahead(int fd, int enabled) {
#ifdef __linux__
    (void)posix_fadvise(fd, 0, 0, enabled ? POSIX_FADV_NORMAL : POSIX_FADV_RANDOM);
#elif defined(F_RDAHEAD)
    (void)fcntl(fd, F_RDAHEAD, enabled);
#endif
}

static int read_blocks(int in, int out, okd_range_index *index, long long size, long long start, long long stop,
                       okd_sha *slice, long long *bytes) {
    read_ahead(in, stop - start >= 4 * 1024 * 1024);
    char buf[OKD_BLOCK_BYTES];
    for (long long pos = start - start % OKD_BLOCK_BYTES; pos < stop;) {
        unsigned char leaf[32];
        if (range_leaf(index, (size_t)(pos / OKD_BLOCK_BYTES), leaf)) return READ_INDEX;
        size_t len = size - pos < (long long)sizeof buf ? (size_t)(size - pos) : sizeof buf;
        for (size_t done = 0; done < len;) {
            ssize_t n = pread(in, buf + done, len - done, (off_t)(pos + (long long)done));
            if (n < 0 && errno == EINTR) continue;
            if (n <= 0) return READ_IO;
            count_bytes(bytes, n);
            done += (size_t)n;
        }
        if (!range_block_matches(buf, len, leaf)) return READ_HASH;
        if (stage_intersection(out, slice, buf, pos, (ssize_t)len, start, stop)) return READ_OUTPUT;
        pos += (long long)len;
    }
    return READ_OK;
}

static int get_verified(okd_ctx *c, const char *dir_id, const char *path, const char *output,
                        const get_range_args *range) {
    okd_dir d;
    if (lookup_live_dir(c, dir_id, &d)) return -1;
    if (!valid_logical_path(path)) return okd_fail(&c->err, "invalid_path", "invalid file path");
    /* never answer from an index that is behind the stores or disagrees with the history (F1/F5) */
    okd_proof pf;
    if (proof_dir(c, &d, PROOF_READ, &pf)) return -1;
    int unproven = !pf.index_verified || !pf.head_proven;
    char obj[OKD_SHA_HEX + 1];
    long long size = 0, gen = 0;
    int f = lookup_entry(c, &d, path, obj, &size, &gen);
    if (f < 0) return -1;
    if (!f) {
        /* a definitive "not found" needs both: the index agrees with the history, and a reachable
         * member proves that history is current (a cached digest alone is not enough) */
        if (!pf.index_verified || !pf.head_proven)
            return okd_fail(&c->err, "replica_unavailable", "cannot prove the file is absent: %s",
                            pf.note[0] ? pf.note : "no reachable member holds the catalog head");
        return okd_fail(&c->err, "not_found", "file not found");
    }
    if (size < 0 || (off_t)size != size || strlen(obj) != OKD_SHA_HEX || strspn(obj, "0123456789abcdef") != OKD_SHA_HEX)
        return okd_fail(&c->err, "corrupt", "invalid catalog object identity");
    long long start = 0, stop = size;
    if (range) {
        if (range->first < 0) start = range->last >= size ? 0 : size - range->last;
        else {
            start = range->first;
            if (range->last >= 0 && range->last < size) stop = range->last + 1;
        }
        if ((*range->if_sha && strcmp(range->if_sha, obj)) || start >= stop) {
            /* The daemon must run ordinary get and evaluate its verified snapshot for 200/416. */
            jw_str(&c->out, "range_status", "full");
            return 0;
        }
        if (size > range->cap) return okd_fail(&c->err, "staging_limit", "object exceeds the download size limit");
    }
    char *out_real = okd_realpath_parent(output);
    if (!out_real) return okd_fail(&c->err, "invalid_path", "output directory does not exist");
    if (store_path_conflict(c, out_real) || path_is_within(out_real, c->state_dir)) {
        free(out_real);
        return okd_fail(&c->err, "unsafe_path", "output must not be inside a store or the state directory");
    }
    size_t tl = strlen(out_real) + 64;
    char *tmp = malloc(tl);
    if (!tmp) { free(out_real); return okd_fail(&c->err, "internal", "allocating output path"); }
    char tid[OKD_ID_HEX + 1];
    if (okd_random_id(tid, &c->err)) { free(tmp); free(out_real); return -1; }
    snprintf(tmp, tl, "%s.okdisk-%s.tmp", out_real, tid);
    int rc = -1, degraded = 0, tried = 0, src_idx = -1;
    long long bytes_read = 0;
    char slice_sha[OKD_SHA_HEX + 1];
    okd_range_index index = {.fd = -1};
    if (range) range_open(&index, c->state_dir, c->catalog_id, obj, size);
    const char *source = NULL;
    jw_arr(&c->out, "failed_replicas");
    for (int i = 0; i < d.nmembers && !source; i++) {
        okd_store *s = ctx_store(c, d.members[i]);
        const char *why = NULL;
        if (!s || !s->path) why = "path_unknown";
        else if (store_open(s, c->catalog_id, 1) != 0) why = s->reason;
        int ofd = -1, tfd = -1;
        if (!why) {
            char rel[128];
            object_rel(obj, rel);
            ofd = openat(s->fd, rel, O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC);
            if (ofd < 0) why = "object_missing";
            else {
                struct stat st;
                if (fstat(ofd, &st)) why = "read_error";
                else if (!S_ISREG(st.st_mode) || st.st_size != size) why = "hash_mismatch";
            }
        }
        if (!why) {
            tried++;
            tfd = open(tmp, O_WRONLY | O_CREAT | O_TRUNC | O_NOFOLLOW | O_CLOEXEC, 0600);
            if (tfd < 0) {
                close(ofd);
                okd_fail(&c->err, "io_error", "create output: %s", strerror(errno));
                break;
            }
            okd_sha slice;
            sha_init(&slice);
            okd_range_builder build = {.limit = range && size <= OKD_RANGE_LAZY_LIMIT ? size : 0};
            int read_result = READ_INDEX;
            if (index.fd >= 0) {
                read_result = read_blocks(ofd, tfd, &index, size, start, stop, &slice, &bytes_read);
                if (read_result == READ_INDEX) {
                    /* The sidecar is shared, not a replica fault. Retry this candidate from
                     * scratch with whole SHA verification; pread didn't move its offset. */
                    range_close(&index);
                    read_ahead(ofd, 1);
                    if (ftruncate(tfd, 0) || lseek(tfd, 0, SEEK_SET) < 0) read_result = READ_OUTPUT;
                    sha_init(&slice);
                }
            }
            if (read_result == READ_INDEX)
                read_result = read_whole(ofd, tfd, obj, size, start, stop, range ? &slice : NULL,
                                         range ? &build : NULL, &bytes_read);
            int werr = read_result == READ_OUTPUT || (read_result == READ_OK && fsync(tfd));
            int saved = errno;
            close(tfd);
            if (!werr && read_result == READ_OK && range) {
                sha_final_hex(&slice, slice_sha);
                if (index.fd < 0)
                    range_publish(&build, c->state_dir, c->catalog_id, obj, size, range->cap);
            }
            range_discard(&build);
            if (werr) {
                close(ofd);
                okd_fail(&c->err, "io_error", "write output: %s", strerror(saved));
                break;
            }
            if (read_result == READ_IO) why = "read_error";
            else if (read_result != READ_OK) why = "hash_mismatch";
            else { source = s->id; src_idx = i; }
        }
        if (ofd >= 0) close(ofd);
        if (why) {
            degraded = 1;
            jw_obj(&c->out, NULL);
            jw_str(&c->out, "store", d.members[i]);
            jw_str(&c->out, "reason", why);
            jw_end_obj(&c->out);
        }
    }
    /* a read served while another assigned replica is unreachable is still degraded */
    for (int i = src_idx + 1; source && i < d.nmembers; i++) {
        okd_store *s = ctx_store(c, d.members[i]);
        if (s && s->path && store_open(s, c->catalog_id, 1) == 0) continue;
        degraded = 1;
        jw_obj(&c->out, NULL);
        jw_str(&c->out, "store", d.members[i]);
        jw_str(&c->out, "reason", s && s->reason[0] ? s->reason : "path_unknown");
        jw_end_obj(&c->out);
    }
    jw_end_arr(&c->out);
    jw_int(&c->out, "object_bytes_read", bytes_read);
    if (range) jw_int(&c->out, "range_index_bytes_read", index.bytes_read);
    if (source) {
        if (rename(tmp, out_real) != 0) {
            okd_fail(&c->err, "io_error", "publish output: %s", strerror(errno));
        } else {
            char *slash = strrchr(out_real, '/');
            if (slash) {
                *slash = 0;
                int dfd = open(*out_real ? out_real : "/", O_RDONLY | O_DIRECTORY | O_CLOEXEC);
                if (dfd >= 0) { fsync(dfd); close(dfd); }
                *slash = '/';
            }
            emit_dir_brief(c, &d);
            jw_str(&c->out, "path", path);
            jw_int(&c->out, "size", size);
            jw_str(&c->out, "sha256", obj);
            jw_int(&c->out, "generation", gen);
            jw_int(&c->out, "verified_at_generation", d.head_gen);
            jw_bool(&c->out, "degraded", degraded || unproven);
            jw_bool(&c->out, "latest_unknown",
                    unproven || !strcmp(d.state, "partial") || !strcmp(d.state, "unavailable"));
            jw_bool(&c->out, "index_verified", pf.index_verified);
            jw_bool(&c->out, "head_proven", pf.head_proven);
            if (unproven)
                ctx_warn(c, "currency_unproven", "served from an index that could not be proven current: %s",
                         pf.note[0] ? pf.note : "no reachable member holds the catalog head");
            if (range) {
                jw_int(&c->out, "range_start", start);
                jw_int(&c->out, "range_end", stop - 1);
                jw_str(&c->out, "slice_sha256", slice_sha);
                jw_str(&c->out, "range_verification", index.fd >= 0 ? "blocks-v1" : "whole-sha256");
            }
            jw_str(&c->out, "source_store", source);
            rc = 0;
        }
    } else if (!c->err.code[0]) {
        okd_fail(&c->err, "replica_unavailable",
                 tried ? "no replica produced verified bytes (corrupt or unreadable copies)"
                       : "no replica of the file is reachable");
    }
    range_close(&index);
    unlink(tmp);
    free(tmp);
    free(out_real);
    return rc;
}

int op_get(okd_ctx *c, const char *dir_id, const char *path, const char *output) {
    return get_verified(c, dir_id, path, output, NULL);
}

int op_get_range(okd_ctx *c, const char *dir_id, const char *path, const char *output, const char *first,
                 const char *last, const char *if_sha, const char *cap) {
    get_range_args range = {.first = -1, .last = -1, .if_sha = if_sha};
    if ((!*first && !*last) || (*first && decimal_size(first, &range.first)) ||
        (*last && decimal_size(last, &range.last)) || decimal_size(cap, &range.cap) ||
        (*if_sha && (strlen(if_sha) != OKD_SHA_HEX || strspn(if_sha, "0123456789abcdef") != OKD_SHA_HEX)))
        return okd_fail(&c->err, "invalid_argument", "invalid range arguments");
    return get_verified(c, dir_id, path, output, &range);
}

/* ---------------- list (helper for UIs / tests) ---------------- */

int op_list(okd_ctx *c, const char *dir_id) {
    okd_dir d;
    if (lookup_live_dir(c, dir_id, &d)) return -1;
    okd_proof pf;
    if (proof_dir(c, &d, PROOF_READ, &pf)) return -1;
    int unproven = !pf.index_verified || !pf.head_proven;
    emit_dir_brief(c, &d);
    jw_int(&c->out, "generation", d.head_gen);
    jw_bool(&c->out, "latest_unknown", unproven || !strcmp(d.state, "partial") || !strcmp(d.state, "unavailable"));
    jw_bool(&c->out, "index_verified", pf.index_verified);
    jw_bool(&c->out, "head_proven", pf.head_proven);
    if (unproven)
        ctx_warn(c, "currency_unproven", "listed from an index that could not be proven current: %s",
                 pf.note[0] ? pf.note : "no reachable member holds the catalog head");
    sqlite3_stmt *q = db_prep(c, "SELECT path, size, object, generation FROM entries WHERE dir_id=? AND deleted=0 ORDER BY path");
    if (!q) return -1;
    jw_arr(&c->out, "files");
    sqlite3_bind_text(q, 1, d.id, -1, SQLITE_TRANSIENT);
    int step;
    while ((step = sqlite3_step(q)) == SQLITE_ROW) {
        jw_obj(&c->out, NULL);
        jw_str(&c->out, "path", (const char *)sqlite3_column_text(q, 0));
        jw_int(&c->out, "size", sqlite3_column_int64(q, 1));
        jw_str(&c->out, "sha256", (const char *)sqlite3_column_text(q, 2));
        jw_int(&c->out, "generation", sqlite3_column_int64(q, 3));
        jw_end_obj(&c->out);
    }
    sqlite3_finalize(q);
    jw_end_arr(&c->out);
    if (step != SQLITE_DONE) return db_fail(&c->err, c->db, step, "catalog index unreadable", "entries");
    return 0;
}
