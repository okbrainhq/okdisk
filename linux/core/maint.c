/* maint.c - read-only check, verified repair, explicit rebalance, gated two-phase cleanup. */
#include "okd.h"
#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

/* ---------------- chains ---------------- */

void free_chain(okd_record *chain, long long n) {
    if (!chain) return;
    for (long long i = 0; i < n; i++) record_free(&chain[i]);
    free(chain);
}

/* Load generations 1..head_gen from a store, verifying the hash links from the expected head
 * backwards. On success *out is an array indexed gen-1. */
int load_chain(okd_store *s, const char *dir_id, long long head_gen, const char *head_hash, okd_record **out,
               okd_err *e) {
    *out = NULL;
    if (head_gen < 1) return okd_fail(e, "invalid_argument", "empty chain");
    okd_record *chain = calloc((size_t)head_gen, sizeof *chain);
    if (!chain) return okd_fail(e, "internal", "out of memory");
    char expect[OKD_SHA_HEX + 1];
    snprintf(expect, sizeof expect, "%s", head_hash);
    for (long long g = head_gen; g >= 1; g--) {
        int rc = store_read_commit(s, dir_id, g, &chain[g - 1], e);
        if (rc != 1) {
            free_chain(chain, head_gen);
            if (rc == 0) okd_fail(e, "replica_stale", "store %s lacks generation %lld", s->id, g);
            return -1;
        }
        if (strcmp(chain[g - 1].hash, expect) != 0) {
            free_chain(chain, head_gen);
            return okd_fail(e, "conflict", "store %s generation %lld does not match the verified chain", s->id, g);
        }
        snprintf(expect, sizeof expect, "%s", chain[g - 1].parent);
    }
    *out = chain;
    return 0;
}

int rm_rf_at(int base, const char *rel) {
    struct stat st;
    if (fstatat(base, rel, &st, AT_SYMLINK_NOFOLLOW) != 0) return errno == ENOENT ? 0 : -1;
    if (!S_ISDIR(st.st_mode)) return unlinkat(base, rel, 0);
    int fd = openat(base, rel, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0) return -1;
    DIR *dh = fdopendir(fd);
    if (!dh) { close(fd); return -1; }
    struct dirent *de;
    int rc = 0;
    while ((de = readdir(dh)))
        if (strcmp(de->d_name, ".") && strcmp(de->d_name, "..") && rm_rf_at(dirfd(dh), de->d_name)) rc = -1;
    closedir(dh);
    if (unlinkat(base, rel, AT_REMOVEDIR) != 0) rc = -1;
    return rc;
}

/* ---------------- string sets ---------------- */

typedef struct {
    char **v;
    size_t n, cap;
    int sorted;
} strset;

static void ss_add(strset *s, const char *x) {
    if (s->n == s->cap) {
        s->cap = s->cap ? s->cap * 2 : 64;
        s->v = realloc(s->v, s->cap * sizeof *s->v);
    }
    s->v[s->n++] = strdup(x);
    s->sorted = 0;
}
static int cmpstr(const void *a, const void *b) { return strcmp(*(char *const *)a, *(char *const *)b); }
static int ss_has(strset *s, const char *x) {
    if (!s->sorted) { qsort(s->v, s->n, sizeof *s->v, cmpstr); s->sorted = 1; }
    return s->n && bsearch(&x, s->v, s->n, sizeof *s->v, cmpstr) != NULL;
}
static void ss_free(strset *s) {
    for (size_t i = 0; i < s->n; i++) free(s->v[i]);
    free(s->v);
    memset(s, 0, sizeof *s);
}

static int list_dir_ids(okd_ctx *c, strset *out) {
    sqlite3_stmt *st = db_prep(c, "SELECT dir_id FROM dirs ORDER BY name");
    if (!st) return -1;
    while (sqlite3_step(st) == SQLITE_ROW) ss_add(out, (const char *)sqlite3_column_text(st, 0));
    sqlite3_finalize(st);
    return 0;
}

static int is_member(okd_dir *d, const char *sid) {
    for (int i = 0; i < d->nmembers; i++)
        if (!strcmp(d->members[i], sid)) return 1;
    return 0;
}

/* ---------------- check (read-only) ---------------- */

static int verify_live_objects(okd_ctx *c, okd_dir *d, okd_store *s, long long *missing, long long *corrupt, okd_jw *w) {
    sqlite3_stmt *q = db_prep(c, "SELECT path, object, size FROM entries WHERE dir_id=? AND deleted=0 ORDER BY path");
    if (!q) return -1;
    sqlite3_bind_text(q, 1, d->id, -1, SQLITE_TRANSIENT);
    int listed = 0;
    while (sqlite3_step(q) == SQLITE_ROW) {
        okd_err e = {{0}, {0}};
        const char *obj = (const char *)sqlite3_column_text(q, 1);
        int v = store_verify_object(s, obj, sqlite3_column_int64(q, 2), &e);
        if (v == 1) continue;
        if (v == 0) (*missing)++;
        else (*corrupt)++;
        if (w && listed++ < 20) {
            jw_obj(w, NULL);
            jw_str(w, "path", (const char *)sqlite3_column_text(q, 0));
            jw_str(w, "problem", v == 0 ? "missing" : "corrupt");
            jw_end_obj(w);
        }
    }
    sqlite3_finalize(q);
    return 0;
}

int op_check(okd_ctx *c) {
    int healthy = 1;
    jw_str(&c->out, "catalog_id", c->catalog_id);
    jw_str(&c->out, "kind", c->kind);
    if (strcmp(c->kind, "authoritative")) healthy = 0;
    jw_arr(&c->out, "stores");
    for (int i = 0; i < c->nstores; i++) {
        okd_store *s = &c->stores[i];
        if (s->path) store_open(s, c->catalog_id, 1);
        else snprintf(s->reason, sizeof s->reason, "path_unknown");
        jw_obj(&c->out, NULL);
        jw_str(&c->out, "id", s->id);
        jw_str(&c->out, "path", s->path);
        jw_bool(&c->out, "online", s->online);
        if (!s->online) { jw_str(&c->out, "reason", s->reason); healthy = 0; }
        jw_end_obj(&c->out);
    }
    jw_end_arr(&c->out);

    strset ids = {0};
    if (list_dir_ids(c, &ids)) return -1;
    jw_arr(&c->out, "dirs");
    for (size_t k = 0; k < ids.n; k++) {
        okd_dir d;
        if (dir_load(c, ids.v[k], &d) != 1) continue;
        int dir_ok = !d.has_pending && !strcmp(d.state, "ok");
        jw_obj(&c->out, NULL);
        jw_str(&c->out, "id", d.id);
        jw_str(&c->out, "name", d.name);
        jw_int(&c->out, "generation", d.head_gen);
        jw_str(&c->out, "state", d.has_pending ? "in_doubt" : d.state);
        if (d.has_pending) jw_str(&c->out, "pending_txid", d.pending_txid);
        jw_arr(&c->out, "members");
        for (int m = 0; m < d.nmembers; m++) {
            okd_store *s = ctx_store(c, d.members[m]);
            jw_obj(&c->out, NULL);
            jw_str(&c->out, "store", d.members[m]);
            if (!s || !s->online) {
                jw_bool(&c->out, "online", 0);
                dir_ok = 0;
                jw_end_obj(&c->out);
                continue;
            }
            jw_bool(&c->out, "online", 1);
            okd_err e = {{0}, {0}};
            okd_record *chain = NULL;
            int chain_ok = d.head_gen > 0 && load_chain(s, d.id, d.head_gen, d.head_hash, &chain, &e) == 0;
            free_chain(chain, d.head_gen);
            jw_bool(&c->out, "chain_ok", chain_ok);
            if (!chain_ok) { jw_str(&c->out, "chain_problem", e.msg); dir_ok = 0; }
            char rel[256];
            commit_rel(d.id, d.head_gen + 1, rel);
            int newer = store_exists(s, rel);
            jw_bool(&c->out, "unknown_newer_generation", newer);
            okd_err fe = {{0}, {0}};
            int fence_ok = chain_ok && verify_member_fence(c, &d, s, &fe) == 0;
            jw_bool(&c->out, "writable", fence_ok);
            if (!fence_ok && fe.code[0]) jw_str(&c->out, "fence_problem", fe.msg);
            if (newer || !fence_ok) dir_ok = 0;
            long long missing = 0, corrupt = 0;
            jw_arr(&c->out, "object_problems");
            verify_live_objects(c, &d, s, &missing, &corrupt, &c->out);
            jw_end_arr(&c->out);
            jw_int(&c->out, "missing_objects", missing);
            jw_int(&c->out, "corrupt_objects", corrupt);
            if (missing || corrupt) dir_ok = 0;
            jw_end_obj(&c->out);
        }
        jw_end_arr(&c->out);
        jw_arr(&c->out, "retired");
        sqlite3_stmt *q = db_prep(c, "SELECT store_id, epoch, fenced FROM retired WHERE dir_id=?");
        if (q) {
            sqlite3_bind_text(q, 1, d.id, -1, SQLITE_TRANSIENT);
            while (sqlite3_step(q) == SQLITE_ROW) {
                const char *sid = (const char *)sqlite3_column_text(q, 0);
                okd_store *s = ctx_store(c, sid);
                if (is_member(&d, sid)) continue;
                jw_obj(&c->out, NULL);
                jw_str(&c->out, "store", sid);
                jw_int(&c->out, "epoch", sqlite3_column_int64(q, 1));
                jw_bool(&c->out, "fenced", sqlite3_column_int(q, 2));
                jw_bool(&c->out, "online", s && s->online);
                if (!sqlite3_column_int(q, 2) && s && s->online) {
                    jw_str(&c->out, "action", "run repair to fence this retired store");
                    dir_ok = 0;
                }
                jw_end_obj(&c->out);
            }
            sqlite3_finalize(q);
        }
        jw_end_arr(&c->out);
        jw_bool(&c->out, "healthy", dir_ok);
        if (!dir_ok) healthy = 0;
        jw_end_obj(&c->out);
    }
    jw_end_arr(&c->out);

    /* directories found on stores that this catalog does not know */
    jw_arr(&c->out, "unknown_dirs");
    for (int i = 0; i < c->nstores; i++) {
        okd_store *s = &c->stores[i];
        if (!s->online) continue;
        int fd = openat(s->fd, "dirs", O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
        if (fd < 0) continue;
        DIR *dh = fdopendir(fd);
        if (!dh) { close(fd); continue; }
        struct dirent *de;
        while ((de = readdir(dh))) {
            if (!is_hex_id(de->d_name, OKD_ID_HEX) || ss_has(&ids, de->d_name)) continue;
            jw_obj(&c->out, NULL);
            jw_str(&c->out, "store", s->id);
            jw_str(&c->out, "dir_id", de->d_name);
            jw_end_obj(&c->out);
        }
        closedir(dh);
    }
    jw_end_arr(&c->out);
    ss_free(&ids);
    jw_bool(&c->out, "healthy", healthy);
    return 0;
}

/* ---------------- repair (verified, roll-forward only) ---------------- */

static int load_pending_record(okd_ctx *c, const char *dir_id, okd_record *r) {
    sqlite3_stmt *q = db_prep(c, "SELECT record FROM pending WHERE dir_id=?");
    if (!q) return -1;
    sqlite3_bind_text(q, 1, dir_id, -1, SQLITE_TRANSIENT);
    int rc = 0;
    if (sqlite3_step(q) == SQLITE_ROW) {
        const char *raw = (const char *)sqlite3_column_text(q, 0);
        int n = sqlite3_column_bytes(q, 0);
        rc = record_parse(raw, (size_t)n, r, &c->err) == 0 ? 1 : -1;
    }
    sqlite3_finalize(q);
    return rc;
}

/*
 * Make sure a verified copy of obj is on dst, copying from a verified source. dst's copy is only
 * ever moved aside when it is PROVEN corrupt (read completely, wrong hash/size) and a verified
 * replacement is already durable on dst (store_copy_object -> ingest quarantines after writing and
 * re-verifying the new bytes). A copy that merely could not be read (EIO) is left in place and
 * reported as io_error: the bytes may be intact once the fault clears (FAULTS.md F2). Without a
 * verified source nothing on dst changes, so the last (possibly damaged) copy is never moved.
 * On failure c->err carries the most specific cause (no_space / io_error from the copy).
 */
static int ensure_object(okd_ctx *c, okd_store *dst, okd_store **srcs, int nsrc, const char *obj, long long size,
                         long long *copied) {
    okd_err e = {{0}, {0}};
    int v = store_verify_object(dst, obj, size, &e);
    if (v == 1) return 0;
    if (v == -1)
        return okd_fail(&c->err, "io_error", "object %s on store %s could not be read (left in place): %s", obj,
                        dst->id, e.msg);
    okd_err copy_err = {{0}, {0}}, read_err = {{0}, {0}};
    for (int i = 0; i < nsrc; i++) {
        if (!srcs[i] || srcs[i] == dst || !srcs[i]->online) continue;
        okd_err se = {{0}, {0}};
        int sv = store_verify_object(srcs[i], obj, size, &se);
        if (sv == -1 && !read_err.code[0]) read_err = se;
        if (sv != 1) continue;
        if (store_copy_object(srcs[i], dst, obj, size, &se) == 0) {
            (*copied)++;
            return 0;
        }
        if (!copy_err.code[0]) copy_err = se;
    }
    const char *state = v == -2 ? "corrupt copy left in place" : "missing";
    if (copy_err.code[0])
        return okd_fail(&c->err, !strcmp(copy_err.code, "no_space") ? "no_space" : "io_error",
                        "object %s (%s on store %s): copy failed: %s", obj, state, dst->id, copy_err.msg);
    if (read_err.code[0])
        return okd_fail(&c->err, "io_error", "object %s (%s on store %s): no source could be read: %s", obj, state,
                        dst->id, read_err.msg);
    return okd_fail(&c->err, "replica_unavailable", "no verified source for object %s (%s on store %s)", obj, state,
                    dst->id);
}

/* Complete an in-doubt publication. All targets must be reachable; never rolls back. */
static int resolve_pending(okd_ctx *c, okd_dir *d, long long *copied) {
    okd_record rec;
    int rc = load_pending_record(c, d->id, &rec);
    if (rc <= 0) return rc;
    okd_store *t[OKD_MAX_R];
    if (load_member_stores(c, rec.stores, rec.nstores, t, 1, 1)) {
        record_free(&rec);
        jw_str(&c->out, "txid", d->pending_txid);
        return okd_fail(&c->err, "in_doubt", "cannot resolve generation %lld yet: %s", rec.gen, c->err.msg);
    }
    if (!strcmp(rec.op, "put"))
        for (int i = 0; i < rec.nstores; i++)
            if (ensure_object(c, t[i], t, rec.nstores, rec.object, rec.size, copied)) {
                record_free(&rec);
                return okd_fail(&c->err, "in_doubt", "cannot resolve: %s", c->err.msg);
            }
    rc = finish_publication(c, &rec, t, rec.nstores);
    record_free(&rec);
    return rc == 0 ? 1 : -1;
}

static int write_retired_fence(okd_ctx *c, okd_store *s, const char *dir_id, long long epoch, long long gen,
                               const char *tid, okd_err *e) {
    okd_buf b;
    buf_init(&b);
    buf_printf(&b,
               "{\"format\":\"okdisk-retired-v1\",\"catalog_id\":\"%s\",\"dir_id\":\"%s\",\"epoch\":%lld,"
               "\"generation\":%lld,\"transition\":\"%s\",\"time\":%lld}\n",
               c->catalog_id, dir_id, epoch, gen, tid ? tid : "", okd_now());
    char rel[256];
    snprintf(rel, sizeof rel, "dirs/%s/retired.json", dir_id);
    int rc = store_replace(s, rel, b.p, b.len, e);
    buf_free(&b);
    return rc;
}

enum { SLOT_SAME, SLOT_MISSING, SLOT_DAMAGED, SLOT_UNREADABLE, SLOT_DIVERGENT };

/*
 * Classify dst's commit slot g against the verified chain (chain[0..upto-1], proven from the
 * authoritative head). A different but valid record is only treated as damage (bitrot) when that
 * is proven; anything else is divergent history and is never overwritten:
 *   - if dst's own slot g+1 holds a valid record whose parent is the hash of dst's record g, then
 *     dst carries a history built on that record: divergent, whatever its txid says;
 *   - else it is damage when it claims the same transaction (catalog, dir, generation, txid) as the
 *     verified record (txids are random per sealed record, see record_same_transaction), or when
 *     dst's slot g+1 holds the verified record g+1 byte-for-byte (dst's history links to the
 *     verified record g, so its own copy of g no longer matches what it was built on).
 * An I/O error reading the slot proves nothing: unreadable, left alone.
 */
static int classify_slot(okd_store *dst, okd_record *chain, long long upto, long long g, okd_err *why) {
    okd_record r, next;
    okd_err re = {{0}, {0}};
    const char *dir = chain[g - 1].dir_id;
    int rc = store_read_commit(dst, dir, g, &r, &re);
    if (rc == 0) return SLOT_MISSING;
    if (rc < 0) {
        *why = re;
        /* read_file_at reports open/stat/read failures as io_error; only explicit content
         * problems (unparseable, wrong slot, not a regular file, oversized) are "corrupt" */
        return !strcmp(re.code, "corrupt") ? SLOT_DAMAGED : SLOT_UNREADABLE;
    }
    if (!strcmp(r.hash, chain[g - 1].hash)) { record_free(&r); return SLOT_SAME; }
    okd_err ne = {{0}, {0}};
    int nrc = store_read_commit(dst, dir, g + 1, &next, &ne);
    int built_on_it = nrc == 1 && !strcmp(next.parent, r.hash);
    int verified_next = nrc == 1 && g < upto && !strcmp(next.hash, chain[g].hash);
    int same_tx = record_same_transaction(&r, &chain[g - 1]);
    if (nrc == 1) record_free(&next);
    okd_fail(why, "conflict",
             "store %s holds a divergent generation %lld (txid %s, verified history has txid %s)%s", dst->id, g,
             r.txid, chain[g - 1].txid, built_on_it ? "; its next generation builds on it" : "");
    record_free(&r);
    if (built_on_it) return SLOT_DIVERGENT;
    if (nrc < 0 && !strcmp(ne.code, "io_error")) {
        /* the successor that could prove or disprove a fork cannot be read now: decide nothing */
        okd_fail(why, "io_error", "store %s generation %lld differs and generation %lld cannot be read: %s", dst->id,
                 g, g + 1, ne.msg);
        return SLOT_UNREADABLE;
    }
    if (same_tx || verified_next) {
        okd_fail(why, "corrupt", "store %s generation %lld is a damaged copy of the verified record", dst->id, g);
        return SLOT_DAMAGED;
    }
    return SLOT_DIVERGENT;
}

/*
 * Give dst the verified history 1..upto. Every slot is classified first (preflight) and nothing is
 * changed when any slot holds divergent history (code conflict). Proven-damaged records are moved
 * to quarantine/ (preserved) and replaced with the verified bytes; unreadable slots are left as
 * they are and reported (io_error) after the other slots were repaired.
 */
static int copy_chain_to(okd_store *dst, okd_record *chain, long long upto, long long *copied, okd_err *e) {
    char rel[256];
    unsigned char *cls = malloc((size_t)upto + 1);
    if (!cls) return okd_fail(e, "internal", "out of memory");
    okd_err unreadable = {{0}, {0}};
    for (long long g = 1; g <= upto; g++) {
        okd_err why = {{0}, {0}};
        cls[g] = (unsigned char)classify_slot(dst, chain, upto, g, &why);
        if (cls[g] == SLOT_DIVERGENT) {
            free(cls);
            return okd_fail(e, "conflict", "%s", why.msg);
        }
        if (cls[g] == SLOT_UNREADABLE && !unreadable.code[0]) unreadable = why;
    }
    for (long long g = 1; g <= upto; g++) {
        if (cls[g] != SLOT_MISSING && cls[g] != SLOT_DAMAGED) continue;
        commit_rel(chain[g - 1].dir_id, g, rel);
        /* the replacement bytes are chain[g-1]: hash-linked from the authoritative head */
        if (cls[g] == SLOT_DAMAGED && store_exists(dst, rel) && store_quarantine(dst, rel, e)) { free(cls); return -1; }
        if (store_publish(dst, rel, chain[g - 1].raw, chain[g - 1].rawlen, e) < 0) { free(cls); return -1; }
        (*copied)++;
    }
    free(cls);
    if (unreadable.code[0])
        return okd_fail(e, "io_error", "%s (left in place; rerun repair once the store reads cleanly)", unreadable.msg);
    return 0;
}

int op_repair(okd_ctx *c, const char *dir_id) {
    okd_dir d;
    if (lookup_dir(c, dir_id, &d)) return -1;
    if (strcmp(c->kind, "authoritative")) return okd_fail(&c->err, "read_only", "catalog is not authoritative");
    if (!strcmp(d.state, "conflict") || !strcmp(d.state, "partial") || !strcmp(d.state, "unavailable"))
        return okd_fail(&c->err, !strcmp(d.state, "conflict") ? "conflict" : "read_only",
                        "repair cannot prove the latest generation (state %s); rebuild from all stores", d.state);
    sqlite3_stmt *q = db_prep(c, "SELECT id FROM transitions WHERE dir_id=? AND phase IN ('frozen','staged','cutover')");
    if (!q) return -1;
    sqlite3_bind_text(q, 1, d.id, -1, SQLITE_TRANSIENT);
    int active = sqlite3_step(q) == SQLITE_ROW;
    sqlite3_finalize(q);
    if (active) return okd_fail(&c->err, "frozen", "a rebalance is in progress; resume it with rebalance");

    long long copied_objects = 0, copied_records = 0, fenced = 0;
    int resolved = 0;
    if (d.has_pending) {
        int r = resolve_pending(c, &d, &copied_objects);
        if (r < 0) return -1;
        resolved = r;
        if (dir_load(c, d.id, &d) != 1) return okd_fail(&c->err, "internal", "directory vanished");
    }
    okd_store *ms[OKD_MAX_R];
    load_member_stores(c, d.members, d.nmembers, ms, 1, 0);
    if (!strcmp(c->err.code, "locked")) return -1;
    c->err.code[0] = 0;
    /* find a member whose chain verifies against the authoritative head */
    okd_record *chain = NULL;
    okd_store *source = NULL;
    for (int i = 0; i < d.nmembers && !chain; i++) {
        if (!ms[i] || !ms[i]->online) continue;
        okd_err e = {{0}, {0}};
        if (load_chain(ms[i], d.id, d.head_gen, d.head_hash, &chain, &e) == 0) source = ms[i];
    }
    if (!chain) return okd_fail(&c->err, "replica_unavailable", "no reachable member holds the verified history");
    int complete = 1;
    jw_arr(&c->out, "members");
    for (int i = 0; i < d.nmembers; i++) {
        jw_obj(&c->out, NULL);
        jw_str(&c->out, "store", d.members[i]);
        if (!ms[i] || !ms[i]->online) {
            jw_str(&c->out, "result", "unavailable");
            complete = 0;
            jw_end_obj(&c->out);
            continue;
        }
        okd_err e = {{0}, {0}};
        long long before = copied_objects;
        if (ms[i] != source && copy_chain_to(ms[i], chain, d.head_gen, &copied_records, &e)) {
            jw_str(&c->out, "result", "failed");
            jw_str(&c->out, "error_code", e.code);
            jw_str(&c->out, "error", e.msg);
            complete = 0;
            jw_end_obj(&c->out);
            continue;
        }
        q = db_prep(c, "SELECT object, size FROM entries WHERE dir_id=? AND deleted=0");
        if (!q) { free_chain(chain, d.head_gen); return -1; }
        sqlite3_bind_text(q, 1, d.id, -1, SQLITE_TRANSIENT);
        int failed = 0, unreadable = 0;
        okd_err first = {{0}, {0}};
        while (sqlite3_step(q) == SQLITE_ROW) {
            if (ensure_object(c, ms[i], ms, d.nmembers, (const char *)sqlite3_column_text(q, 0),
                              sqlite3_column_int64(q, 1), &copied_objects)) {
                if (!first.code[0]) first = c->err;
                /* io_error: nothing proven lost, the copy is left in place; retry repair later */
                if (!strcmp(c->err.code, "io_error")) unreadable++;
                else failed++;
            }
        }
        sqlite3_finalize(q);
        c->err.code[0] = 0;
        okd_err fe = {{0}, {0}};
        int fence_ok = verify_member_fence(c, &d, ms[i], &fe) == 0;
        jw_str(&c->out, "result", failed || unreadable || !fence_ok ? "incomplete" : "ok");
        jw_int(&c->out, "objects_copied", copied_objects - before);
        if (failed) jw_int(&c->out, "unrecoverable_objects", failed);
        if (unreadable) jw_int(&c->out, "unreadable_objects", unreadable);
        if (first.code[0]) {
            jw_str(&c->out, "error_code", first.code);
            jw_str(&c->out, "error", first.msg);
        }
        if (!fence_ok) jw_str(&c->out, "fence_problem", fe.msg);
        if (failed || unreadable || !fence_ok) complete = 0;
        jw_end_obj(&c->out);
    }
    jw_end_arr(&c->out);

    /* fence retired stores that are reachable again: give them the history up to their retirement */
    q = db_prep(c, "SELECT store_id, epoch, generation FROM retired WHERE dir_id=? AND fenced=0");
    if (q) {
        sqlite3_bind_text(q, 1, d.id, -1, SQLITE_TRANSIENT);
        while (sqlite3_step(q) == SQLITE_ROW) {
            const char *sid = (const char *)sqlite3_column_text(q, 0);
            long long ep = sqlite3_column_int64(q, 1), gen = sqlite3_column_int64(q, 2);
            okd_store *s = ctx_store(c, sid);
            if (!s || !s->path || is_member(&d, sid) || gen > d.head_gen) continue;
            if (s->fd < 0 && store_open(s, c->catalog_id, 1) != 0) continue;
            okd_err e = {{0}, {0}};
            if (store_lock(s, 1, &e) || copy_chain_to(s, chain, gen, &copied_records, &e) ||
                write_retired_fence(c, s, d.id, ep, gen, NULL, &e)) {
                ctx_warn(c, "retired_fence_failed", "store %s: %s", sid, e.msg);
                continue;
            }
            sqlite3_stmt *u = db_prep(c, "UPDATE retired SET fenced=1 WHERE dir_id=? AND store_id=? AND epoch=?");
            if (u) {
                sqlite3_bind_text(u, 1, d.id, -1, SQLITE_TRANSIENT);
                sqlite3_bind_text(u, 2, sid, -1, SQLITE_TRANSIENT);
                sqlite3_bind_int64(u, 3, ep);
                sqlite3_step(u);
                sqlite3_finalize(u);
                fenced++;
            }
        }
        sqlite3_finalize(q);
    }
    free_chain(chain, d.head_gen);
    if (complete && !strcmp(d.state, "needs_repair")) {
        sqlite3_stmt *u = db_prep(c, "UPDATE dirs SET state='ok', detail='' WHERE dir_id=?");
        if (u) {
            sqlite3_bind_text(u, 1, d.id, -1, SQLITE_TRANSIENT);
            sqlite3_step(u);
            sqlite3_finalize(u);
        }
    }
    jw_str(&c->out, "id", d.id);
    jw_int(&c->out, "generation", d.head_gen);
    jw_bool(&c->out, "resolved_in_doubt", resolved);
    jw_int(&c->out, "records_copied", copied_records);
    jw_int(&c->out, "objects_copied", copied_objects);
    jw_int(&c->out, "retired_fenced", fenced);
    jw_bool(&c->out, "complete", complete);
    if (!complete) ctx_warn(c, "repair_incomplete", "some members are unavailable or could not be repaired");
    return 0;
}

/* ---------------- rebalance (explicit, restartable handoff) ---------------- */

typedef struct {
    char id[OKD_ID_HEX + 1];
    char old_store[OKD_ID_HEX + 1], new_store[OKD_ID_HEX + 1];
    char phase[24];
    long long base_gen;
    char base_hash[OKD_SHA_HEX + 1];
    int old_available;
} okd_transition;

static int load_active_transition(okd_ctx *c, const char *dir_id, okd_transition *t) {
    sqlite3_stmt *q = db_prep(c, "SELECT id, old_store, new_store, phase, base_gen, base_hash, old_available FROM transitions"
                                 " WHERE dir_id=? AND phase IN ('frozen','staged','cutover')");
    if (!q) return -1;
    sqlite3_bind_text(q, 1, dir_id, -1, SQLITE_TRANSIENT);
    int found = 0;
    if (sqlite3_step(q) == SQLITE_ROW) {
        found = 1;
        snprintf(t->id, sizeof t->id, "%s", (const char *)sqlite3_column_text(q, 0));
        snprintf(t->old_store, sizeof t->old_store, "%s", (const char *)sqlite3_column_text(q, 1));
        snprintf(t->new_store, sizeof t->new_store, "%s", (const char *)sqlite3_column_text(q, 2));
        snprintf(t->phase, sizeof t->phase, "%s", (const char *)sqlite3_column_text(q, 3));
        t->base_gen = sqlite3_column_int64(q, 4);
        snprintf(t->base_hash, sizeof t->base_hash, "%s", (const char *)sqlite3_column_text(q, 5));
        t->old_available = sqlite3_column_int(q, 6);
    }
    sqlite3_finalize(q);
    return found;
}

static int set_phase(okd_ctx *c, const char *tid, const char *phase, const char *dir_id, const char *dir_state) {
    if (db_begin(c)) return -1;
    sqlite3_stmt *u = db_prep(c, "UPDATE transitions SET phase=? WHERE id=?");
    if (!u) { db_rollback(c); return -1; }
    sqlite3_bind_text(u, 1, phase, -1, SQLITE_TRANSIENT);
    sqlite3_bind_text(u, 2, tid, -1, SQLITE_TRANSIENT);
    int rc = sqlite3_step(u);
    sqlite3_finalize(u);
    if (rc == SQLITE_DONE && dir_state) {
        u = db_prep(c, "UPDATE dirs SET state=? WHERE dir_id=?");
        if (!u) { db_rollback(c); return -1; }
        sqlite3_bind_text(u, 1, dir_state, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(u, 2, dir_id, -1, SQLITE_TRANSIENT);
        rc = sqlite3_step(u);
        sqlite3_finalize(u);
    }
    if (rc != SQLITE_DONE) return db_step_failed(c, rc, "database");
    return db_commit(c);
}

static void remove_freeze(okd_store *s, const char *dir_id) {
    if (!s || s->fd < 0) return;
    char rel[256], parent[256];
    snprintf(rel, sizeof rel, "dirs/%s/freeze.json", dir_id);
    snprintf(parent, sizeof parent, "dirs/%s", dir_id);
    if (unlinkat(s->fd, rel, 0) == 0) {
        okd_err e;
        fsync_dirfd_path(s->fd, parent, &e);
    }
}

static int abort_transition(okd_ctx *c, okd_dir *d, okd_transition *t) {
    for (int i = 0; i < c->nstores; i++) {
        okd_store *s = &c->stores[i];
        if (!is_member(d, s->id) && strcmp(s->id, t->new_store)) continue;
        if (s->path && (s->fd >= 0 || store_open(s, c->catalog_id, 1) == 0)) {
            okd_err e;
            if (store_lock(s, 1, &e) == 0) remove_freeze(s, d->id);
        }
    }
    return set_phase(c, t->id, "aborted", d->id, "ok");
}

int op_rebalance(okd_ctx *c, const char *dir_id, const char *old_id, const char *new_id) {
    okd_dir d;
    if (lookup_dir(c, dir_id, &d)) return -1;
    if (!is_hex_id(old_id, OKD_ID_HEX) || !is_hex_id(new_id, OKD_ID_HEX) || !strcmp(old_id, new_id))
        return okd_fail(&c->err, "invalid_argument", "OLD_STORE_ID and NEW_STORE_ID must be distinct store ids");
    if (strcmp(c->kind, "authoritative")) return okd_fail(&c->err, "read_only", "catalog is not authoritative");
    okd_transition t;
    memset(&t, 0, sizeof t);
    int act = load_active_transition(c, d.id, &t);
    if (act < 0) return -1;
    if (act && (strcmp(t.old_store, old_id) || strcmp(t.new_store, new_id))) {
        if (!strcmp(t.phase, "cutover"))
            return okd_fail(&c->err, "frozen", "transition %s (%s -> %s) passed its cutover decision; resume it first",
                            t.id, t.old_store, t.new_store);
        if (abort_transition(c, &d, &t)) return -1;
        ctx_warn(c, "transition_aborted", "aborted unfinished pre-cutover transition %s", t.id);
        if (dir_load(c, d.id, &d) != 1) return okd_fail(&c->err, "internal", "directory vanished");
        act = 0;
    }
    okd_store *newst = ctx_store(c, new_id);
    if (!newst || !newst->path) return okd_fail(&c->err, "not_found", "new store is not registered");

    int old_pos = -1;
    okd_store *surv[OKD_MAX_R];
    int nsurv = 0;
    if (!act) {
        if (state_blocks_write(c, &d)) return -1;
        for (int i = 0; i < d.nmembers; i++)
            if (!strcmp(d.members[i], old_id)) old_pos = i;
        if (old_pos < 0) return okd_fail(&c->err, "invalid_argument", "old store is not assigned to this directory");
        if (is_member(&d, new_id)) return okd_fail(&c->err, "invalid_argument", "new store is already assigned");
    } else if (!strcmp(t.phase, "cutover")) {
        goto cutover;
    } else {
        for (int i = 0; i < d.nmembers; i++)
            if (!strcmp(d.members[i], old_id)) old_pos = i;
        if (old_pos < 0) return okd_fail(&c->err, "internal", "transition does not match the assignment");
    }
    /* survivors: every other member must be present with exactly the authoritative head */
    char sids[OKD_MAX_R][OKD_ID_HEX + 1];
    for (int i = 0; i < d.nmembers; i++)
        if (i != old_pos) memcpy(sids[nsurv++], d.members[i], OKD_ID_HEX + 1);
    if (nsurv > 0 && load_member_stores(c, sids, nsurv, surv, 1, 1))
        return okd_fail(&c->err, "unprovable", "every surviving replica must be online to fence and prove the head: %s",
                        c->err.msg);
    for (int i = 0; i < nsurv; i++)
        if (verify_member_fence_ex(c, &d, surv[i], &c->err, act ? t.id : NULL))
            return okd_fail(&c->err, "unprovable", "survivor %s cannot prove the head: %s", surv[i]->id, c->err.msg);
    okd_store *oldst = ctx_store(c, old_id);
    int old_avail = 0;
    if (oldst && oldst->path && (oldst->fd >= 0 || store_open(oldst, c->catalog_id, 1) == 0)) {
        okd_err e = {{0}, {0}};
        if (store_lock(oldst, 1, &e) == 0 && verify_member_fence_ex(c, &d, oldst, &e, act ? t.id : NULL) == 0)
            old_avail = 1;
        else if (!strcmp(e.code, "conflict"))
            return okd_fail(&c->err, "conflict", "old store holds history unknown to this catalog: %s", e.msg);
    }
    if (nsurv == 0 && !old_avail)
        return okd_fail(&c->err, "unprovable",
                        "no surviving replica can prove the current state (R=1 and the old store is unavailable)");
    if (store_open(newst, c->catalog_id, 1) != 0)
        return okd_fail(&c->err, "replica_unavailable", "new store is unavailable (%s)", newst->reason);
    if (store_lock(newst, 1, &c->err)) return -1;

    if (!act) {
        if (okd_random_id(t.id, &c->err)) return -1;
        snprintf(t.old_store, sizeof t.old_store, "%s", old_id);
        snprintf(t.new_store, sizeof t.new_store, "%s", new_id);
        t.base_gen = d.head_gen;
        snprintf(t.base_hash, sizeof t.base_hash, "%s", d.head_hash);
        if (db_begin(c)) return -1;
        sqlite3_stmt *ins = db_prep(c, "INSERT INTO transitions(id,dir_id,old_store,new_store,phase,base_gen,base_hash,"
                                       "old_available,created_at) VALUES(?,?,?,?,'frozen',?,?,?,?)");
        if (!ins) { db_rollback(c); return -1; }
        sqlite3_bind_text(ins, 1, t.id, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(ins, 2, d.id, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(ins, 3, old_id, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(ins, 4, new_id, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int64(ins, 5, t.base_gen);
        sqlite3_bind_text(ins, 6, t.base_hash, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int(ins, 7, old_avail);
        sqlite3_bind_int64(ins, 8, okd_now());
        int rc = sqlite3_step(ins);
        sqlite3_finalize(ins);
        /* only after a successful insert: a failed statement (SQLITE_FULL) may already have rolled
         * the transaction back, and the update would then autocommit a 'frozen' state without
         * any transition row (a directory stuck frozen after a full STATE disk) */
        if (rc != SQLITE_DONE) return db_step_failed(c, rc, "record transition failed"); /* keeps no_space */
        sqlite3_stmt *u = db_prep(c, "UPDATE dirs SET state='frozen' WHERE dir_id=?");
        if (!u) { db_rollback(c); return -1; }
        sqlite3_bind_text(u, 1, d.id, -1, SQLITE_TRANSIENT);
        rc = sqlite3_step(u);
        sqlite3_finalize(u);
        if (rc != SQLITE_DONE) return db_step_failed(c, rc, "record transition failed");
        if (db_commit(c)) return -1;
        snprintf(t.phase, sizeof t.phase, "frozen");
    }
    if (d.head_gen != t.base_gen || strcmp(d.head_hash, t.base_hash))
        return okd_fail(&c->err, "conflict", "head moved since the transition started");

    /* 1. durable survivor fence (and old store when reachable) before anything else */
    {
        okd_buf fz;
        buf_init(&fz);
        buf_printf(&fz,
                   "{\"format\":\"okdisk-freeze-v1\",\"catalog_id\":\"%s\",\"dir_id\":\"%s\",\"transition\":\"%s\","
                   "\"epoch\":%lld,\"generation\":%lld,\"head\":\"%s\",\"old_store\":\"%s\",\"new_store\":\"%s\"}\n",
                   c->catalog_id, d.id, t.id, d.epoch, t.base_gen, t.base_hash, old_id, new_id);
        char rel[256];
        snprintf(rel, sizeof rel, "dirs/%s/freeze.json", d.id);
        for (int i = 0; i < nsurv; i++)
            if (store_replace(surv[i], rel, fz.p, fz.len, &c->err)) {
                buf_free(&fz);
                char what[160];
                snprintf(what, sizeof what, "cannot fence survivor %s (transition %s stays frozen)", surv[i]->id, t.id);
                return report_store_failure(c, "unprovable", what); /* a full survivor stays no_space */
            }
        if (old_avail) {
            okd_err e = {{0}, {0}};
            if (store_replace(oldst, rel, fz.p, fz.len, &e)) {
                old_avail = 0;
                if (nsurv == 0) {
                    buf_free(&fz);
                    char what[128];
                    snprintf(what, sizeof what, "cannot fence the only replica (transition %s stays frozen)", t.id);
                    c->err = e;
                    return report_store_failure(c, "unprovable", what);
                }
            }
        }
        buf_free(&fz);
    }
    okd_crashpoint("rebalance_after_freeze");

    /* 2. stage a verified copy of the committed history and live objects on the new store */
    if (strcmp(t.phase, "staged")) {
        okd_record *chain = NULL;
        okd_err e = {{0}, {0}};
        okd_store *srcs[OKD_MAX_R + 1];
        int nsrc = 0;
        for (int i = 0; i < nsurv; i++) srcs[nsrc++] = surv[i];
        if (old_avail) srcs[nsrc++] = oldst;
        for (int i = 0; i < nsrc && !chain; i++)
            if (load_chain(srcs[i], d.id, t.base_gen, t.base_hash, &chain, &e) != 0) chain = NULL;
        if (!chain) return okd_fail(&c->err, "unprovable", "no source holds the verified history: %s", e.msg);
        long long recs = 0, objs = 0;
        if (copy_chain_to(newst, chain, t.base_gen, &recs, &c->err)) {
            free_chain(chain, t.base_gen);
            char what[160];
            snprintf(what, sizeof what, "staging history on store %s failed, transition %s stays frozen", newst->id, t.id);
            return report_store_failure(c, NULL, what);
        }
        free_chain(chain, t.base_gen);
        sqlite3_stmt *q = db_prep(c, "SELECT object, size FROM entries WHERE dir_id=? AND deleted=0");
        if (!q) return -1;
        sqlite3_bind_text(q, 1, d.id, -1, SQLITE_TRANSIENT);
        int fail = 0;
        while (!fail && sqlite3_step(q) == SQLITE_ROW)
            if (ensure_object(c, newst, srcs, nsrc, (const char *)sqlite3_column_text(q, 0), sqlite3_column_int64(q, 1),
                              &objs))
                fail = 1;
        sqlite3_finalize(q);
        if (fail) {
            /* keep a full disk (no_space) or I/O failure recognisable; only a missing verified
             * source is "unprovable" */
            char what[96];
            snprintf(what, sizeof what, "staging failed, transition %s stays frozen", t.id);
            return report_store_failure(c, "unprovable", what);
        }
        /* verify the staged copy before it may count toward R */
        if (load_chain(newst, d.id, t.base_gen, t.base_hash, &chain, &c->err)) return -1;
        free_chain(chain, t.base_gen);
        jw_int(&c->out, "records_staged", recs);
        jw_int(&c->out, "objects_staged", objs);
        okd_crashpoint("rebalance_after_stage");
        if (set_phase(c, t.id, "staged", NULL, NULL)) return -1;
        snprintf(t.phase, sizeof t.phase, "staged");
    }

    /* 3. cutover decision: from here on we only roll forward */
    {
        okd_record draft, rec;
        memset(&draft, 0, sizeof draft);
        if (okd_random_id(draft.txid, &c->err)) return -1;
        memcpy(draft.catalog_id, c->catalog_id, sizeof draft.catalog_id);
        memcpy(draft.dir_id, d.id, sizeof draft.dir_id);
        draft.gen = d.head_gen + 1;
        memcpy(draft.parent, d.head_hash, sizeof draft.parent);
        draft.epoch = d.epoch + 1;
        draft.replicas = d.replicas;
        draft.nstores = d.nmembers;
        for (int i = 0; i < d.nmembers; i++)
            memcpy(draft.stores[i], i == old_pos ? new_id : d.members[i], OKD_ID_HEX + 1);
        strcpy(draft.op, "assign");
        memcpy(draft.old_store, old_id, OKD_ID_HEX + 1);
        memcpy(draft.new_store, new_id, OKD_ID_HEX + 1);
        memcpy(draft.transition, t.id, OKD_ID_HEX + 1);
        draft.time = okd_now();
        if (seal_record(c, &draft, &rec)) return -1;
        if (db_begin(c)) { record_free(&rec); return -1; }
        sqlite3_stmt *st = db_prep(c, "INSERT INTO pending(dir_id,txid,generation,record,record_hash,created_at) VALUES(?,?,?,?,?,?)");
        int rc = SQLITE_ERROR;
        if (st) {
            sqlite3_bind_text(st, 1, d.id, -1, SQLITE_TRANSIENT);
            sqlite3_bind_text(st, 2, rec.txid, -1, SQLITE_TRANSIENT);
            sqlite3_bind_int64(st, 3, rec.gen);
            sqlite3_bind_text(st, 4, rec.raw, (int)rec.rawlen, SQLITE_TRANSIENT);
            sqlite3_bind_text(st, 5, rec.hash, -1, SQLITE_TRANSIENT);
            sqlite3_bind_int64(st, 6, okd_now());
            rc = sqlite3_step(st);
            sqlite3_finalize(st);
        }
        st = rc == SQLITE_DONE ? db_prep(c, "UPDATE transitions SET phase='cutover', old_available=? WHERE id=?") : NULL;
        if (st) {
            sqlite3_bind_int(st, 1, old_avail);
            sqlite3_bind_text(st, 2, t.id, -1, SQLITE_TRANSIENT);
            rc = sqlite3_step(st);
            sqlite3_finalize(st);
        } else if (rc == SQLITE_DONE) rc = SQLITE_ERROR;
        record_free(&rec);
        if (rc != SQLITE_DONE) return db_step_failed(c, rc, "record cutover decision failed"); /* keeps no_space */
        if (db_commit(c)) return -1;
        okd_crashpoint("rebalance_after_decision");
        if (dir_load(c, d.id, &d) != 1) return okd_fail(&c->err, "internal", "directory vanished");
        snprintf(t.phase, sizeof t.phase, "cutover");
    }

cutover:
    /* roll forward: publish the assignment to the new set (survivors first), then fence old */
    if (d.has_pending || (dir_load(c, d.id, &d) == 1 && d.has_pending)) {
        okd_record rec;
        int lr = load_pending_record(c, d.id, &rec);
        if (lr <= 0) return lr < 0 ? -1 : okd_fail(&c->err, "internal", "pending decision missing");
        okd_store *tg[OKD_MAX_R];
        if (load_member_stores(c, rec.stores, rec.nstores, tg, 1, 1)) {
            record_free(&rec);
            jw_str(&c->out, "transition", t.id);
            return okd_fail(&c->err, "in_doubt", "cutover decided; new set incomplete, rerun rebalance: %s", c->err.msg);
        }
        /* the retiring store learns about its replacement first (best effort): a DB-less rebuild
         * from it alone then sees an assignment that excludes it and reports latest-unknown */
        okd_store *op = ctx_store(c, rec.old_store);
        if (op && op->path && (op->fd >= 0 || store_open(op, c->catalog_id, 1) == 0)) {
            okd_err e = {{0}, {0}};
            okd_record prev;
            if (store_lock(op, 1, &e) == 0 && store_read_commit(op, d.id, rec.gen - 1, &prev, &e) == 1) {
                if (!strcmp(prev.hash, rec.parent)) {
                    char rel[256];
                    commit_rel(d.id, rec.gen, rel);
                    if (store_publish(op, rel, rec.raw, rec.rawlen, &e) < 0)
                        ctx_warn(c, "old_store_not_updated", "old store %s: %s", op->id, e.msg);
                    else
                        okd_crashpoint("rebalance_after_old_record");
                }
                record_free(&prev);
            }
        }
        /* order targets: survivors (members of the previous set) first, the new store last */
        okd_store *ord[OKD_MAX_R];
        int no = 0;
        for (int i = 0; i < rec.nstores; i++)
            if (strcmp(rec.stores[i], rec.new_store)) ord[no++] = tg[i];
        for (int i = 0; i < rec.nstores; i++)
            if (!strcmp(rec.stores[i], rec.new_store)) ord[no++] = tg[i];
        int rc = finish_publication(c, &rec, ord, no);
        record_free(&rec);
        if (rc) { jw_str(&c->out, "transition", t.id); return -1; }
        if (dir_load(c, d.id, &d) != 1) return okd_fail(&c->err, "internal", "directory vanished");
    }
    okd_crashpoint("rebalance_after_publish");
    /* fence the retired store when reachable: assignment record + retirement fence */
    okd_store *oldp = ctx_store(c, t.old_store);
    int fenced = 0;
    if (oldp && oldp->path && (oldp->fd >= 0 || store_open(oldp, c->catalog_id, 1) == 0)) {
        okd_err e = {{0}, {0}};
        okd_record head;
        if (store_lock(oldp, 1, &e) == 0) {
            okd_store *src = NULL, *mem[OKD_MAX_R];
            load_member_stores(c, d.members, d.nmembers, mem, 1, 0);
            c->err.code[0] = 0;
            for (int i = 0; i < d.nmembers && !src; i++) {
                okd_store *m = ctx_store(c, d.members[i]);
                if (m && m->fd >= 0) src = m;
            }
            if (src && store_read_commit(src, d.id, d.head_gen, &head, &e) == 1) {
                char rel[256];
                commit_rel(d.id, d.head_gen, rel);
                okd_record prev;
                int prc = store_read_commit(oldp, d.id, d.head_gen - 1, &prev, &e);
                if (prc == 1 && !strcmp(prev.hash, head.parent) &&
                    store_publish(oldp, rel, head.raw, head.rawlen, &e) >= 0 &&
                    write_retired_fence(c, oldp, d.id, d.epoch, d.head_gen, t.id, &e) == 0)
                    fenced = 1;
                if (prc == 1) record_free(&prev);
                record_free(&head);
            }
        }
        if (!fenced) ctx_warn(c, "old_store_not_fenced", "old store %s could not be fenced: %s", t.old_store, e.msg);
    }
    if (fenced) {
        sqlite3_stmt *u = db_prep(c, "UPDATE retired SET fenced=1 WHERE dir_id=? AND store_id=? AND epoch=?");
        if (u) {
            sqlite3_bind_text(u, 1, d.id, -1, SQLITE_TRANSIENT);
            sqlite3_bind_text(u, 2, t.old_store, -1, SQLITE_TRANSIENT);
            sqlite3_bind_int64(u, 3, d.epoch);
            sqlite3_step(u);
            sqlite3_finalize(u);
        }
    } else {
        ctx_warn(c, "old_store_unfenced", "retired store %s is absent; run repair when it returns", t.old_store);
    }
    for (int i = 0; i < d.nmembers; i++) remove_freeze(ctx_store(c, d.members[i]), d.id);
    if (set_phase(c, t.id, "done", d.id, "ok")) return -1;
    jw_str(&c->out, "id", d.id);
    jw_str(&c->out, "transition", t.id);
    jw_int(&c->out, "generation", d.head_gen);
    jw_int(&c->out, "epoch", d.epoch);
    jw_arr(&c->out, "stores");
    for (int i = 0; i < d.nmembers; i++) jw_str(&c->out, NULL, d.members[i]);
    jw_end_arr(&c->out);
    jw_bool(&c->out, "old_store_fenced", fenced);
    return 0;
}

/* ---------------- cleanup: plan (dry run) and apply (revalidated, trash first) ---------------- */

static int cleanup_gate(okd_ctx *c) {
    if (strcmp(c->kind, "authoritative")) return okd_fail(&c->err, "read_only", "cleanup requires an authoritative catalog");
    sqlite3_stmt *q = db_prep(c, "SELECT (SELECT COUNT(*) FROM dirs WHERE state<>'ok'), (SELECT COUNT(*) FROM pending),"
                                 " (SELECT COUNT(*) FROM transitions WHERE phase IN ('frozen','staged','cutover'))");
    if (!q) return -1;
    long long bad = 0, pend = 0, tr = 0;
    if (sqlite3_step(q) == SQLITE_ROW) {
        bad = sqlite3_column_int64(q, 0);
        pend = sqlite3_column_int64(q, 1);
        tr = sqlite3_column_int64(q, 2);
    }
    sqlite3_finalize(q);
    if (bad || pend || tr)
        return okd_fail(&c->err, "refused", "cleanup refused: %lld non-ok dirs, %lld in-doubt, %lld active rebalances",
                        bad, pend, tr);
    /* every store online and locked before anything is decided */
    for (int i = 0; i < c->nstores; i++) {
        okd_store *s = &c->stores[i];
        if (!s->path || store_open(s, c->catalog_id, 1) != 0)
            return okd_fail(&c->err, "refused", "cleanup refused: store %s is unavailable (partial view)", s->id);
        if (store_lock(s, 1, &c->err)) return -1;
    }
    /* the on-store heads must match this catalog: an older or cloned catalog must never trash
     * objects that a newer catalog committed */
    strset ids = {0};
    if (list_dir_ids(c, &ids)) return -1;
    int rc = 0;
    for (size_t k = 0; k < ids.n && !rc; k++) {
        okd_dir d;
        if (dir_load(c, ids.v[k], &d) != 1) continue;
        char rel[256];
        for (int i = 0; i < c->nstores && !rc; i++) {
            okd_store *s = &c->stores[i];
            snprintf(rel, sizeof rel, "dirs/%s", d.id);
            if (!store_exists(s, rel)) {
                if (is_member(&d, s->id))
                    rc = okd_fail(&c->err, "refused", "cleanup refused: member %s lacks directory %s (run repair)", s->id, d.id);
                continue;
            }
            commit_rel(d.id, d.head_gen + 1, rel);
            if (store_exists(s, rel)) {
                rc = okd_fail(&c->err, "conflict", "cleanup refused: store %s holds generation %lld of %s unknown to this catalog",
                              s->id, d.head_gen + 1, d.id);
                break;
            }
            okd_err e = {{0}, {0}};
            if (is_member(&d, s->id)) {
                if (verify_member_fence(c, &d, s, &e))
                    rc = okd_fail(&c->err, "refused", "cleanup refused: %s", e.msg);
            } else {
                snprintf(rel, sizeof rel, "dirs/%s/freeze.json", d.id);
                okd_buf b;
                buf_init(&b);
                if (store_exists(s, rel)) {
                    char phase[24] = "";
                    int found = 0;
                    if (read_file_at(s->fd, rel, 4096, &b, &e) == 1) {
                        jnode *j = json_parse(b.p, b.len, NULL);
                        const char *tid = jstr(j, "transition");
                        found = tid ? transition_phase(c, tid, phase) : 0;
                        json_free(j);
                    }
                    if (found != 1 || (strcmp(phase, "done") && strcmp(phase, "aborted")))
                        rc = okd_fail(&c->err, "refused", "cleanup refused: store %s has an unmatched rebalance freeze", s->id);
                }
                buf_free(&b);
            }
        }
    }
    ss_free(&ids);
    return rc;
}

static void fingerprint(okd_ctx *c, char out[OKD_SHA_HEX + 1]) {
    okd_sha h;
    sha_init(&h);
    sqlite3_stmt *q = db_prep(c, "SELECT dir_id, head_gen, head_hash, epoch, state FROM dirs ORDER BY dir_id");
    while (q && sqlite3_step(q) == SQLITE_ROW) {
        char line[256];
        snprintf(line, sizeof line, "d:%s:%lld:%s:%lld:%s;", sqlite3_column_text(q, 0), sqlite3_column_int64(q, 1),
                 sqlite3_column_text(q, 2), sqlite3_column_int64(q, 3), sqlite3_column_text(q, 4));
        sha_update(&h, line, strlen(line));
    }
    if (q) sqlite3_finalize(q);
    q = db_prep(c, "SELECT store_id, IFNULL(path,'') FROM stores ORDER BY store_id");
    while (q && sqlite3_step(q) == SQLITE_ROW) {
        okd_buf b;
        buf_init(&b);
        buf_printf(&b, "s:%s:%s;", sqlite3_column_text(q, 0), sqlite3_column_text(q, 1));
        sha_update(&h, b.p, b.len);
        buf_free(&b);
    }
    if (q) sqlite3_finalize(q);
    sha_final_hex(&h, out);
}

/* Read all entry names of a directory under the store. Returns 0 ok (also when it does not exist:
 * *exists=0), -1 on any enumeration error (open, fdopendir or readdir). */
static int list_names(okd_store *s, const char *rel, strset *out, int *exists) {
    *exists = 0;
    int fd = openat(s->fd, rel, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0) return errno == ENOENT ? 0 : -1;
    DIR *dh = fdopendir(fd);
    if (!dh) { close(fd); return -1; }
    *exists = 1;
    for (;;) {
        errno = 0;
        struct dirent *de = readdir(dh);
        if (!de) break;
        if (strcmp(de->d_name, ".") && strcmp(de->d_name, "..")) ss_add(out, de->d_name);
    }
    int err = errno;
    closedir(dh);
    return err ? -1 : 0;
}

/* Objects that must be kept on store s. Any incomplete scan returns -1 ("refused"): cleanup must
 * never classify data as garbage from a partial view. */
static int collect_refs(okd_ctx *c, okd_store *s, strset *refs, strset *dir_ids, okd_jw *notes) {
    int incomplete = okd_failpoint("refs_scan");
    /* 1. live entries of directories this store is a member of */
    sqlite3_stmt *q = db_prep(c, "SELECT e.object FROM entries e JOIN members m ON m.dir_id=e.dir_id"
                                 " WHERE m.store_id=? AND e.deleted=0");
    if (!q) return -1;
    sqlite3_bind_text(q, 1, s->id, -1, SQLITE_TRANSIENT);
    int st;
    while ((st = sqlite3_step(q)) == SQLITE_ROW) ss_add(refs, (const char *)sqlite3_column_text(q, 0));
    sqlite3_finalize(q);
    if (st != SQLITE_DONE) incomplete = 1;
    /* Directories whose data on this store may be released: member dirs (entries above) and dirs it
     * was retired from with a durable fence. Every other directory found on the store (unknown,
     * unfenced retiree, staged leftovers) keeps every object its records reference. */
    strset releasable = {0};
    q = db_prep(c, "SELECT dir_id FROM members WHERE store_id=?"
                   " UNION SELECT dir_id FROM retired WHERE store_id=? AND fenced=1");
    if (!q) return -1;
    sqlite3_bind_text(q, 1, s->id, -1, SQLITE_TRANSIENT);
    sqlite3_bind_text(q, 2, s->id, -1, SQLITE_TRANSIENT);
    while ((st = sqlite3_step(q)) == SQLITE_ROW) {
        const char *did = (const char *)sqlite3_column_text(q, 0);
        char rel[256];
        okd_dir kd;
        snprintf(rel, sizeof rel, "dirs/%s/retired.json", did);
        int member = 0;
        if (dir_load(c, did, &kd) == 1)
            for (int i = 0; i < kd.nmembers; i++)
                if (!strcmp(kd.members[i], s->id)) member = 1;
        if (member || store_exists(s, rel)) ss_add(&releasable, did);
    }
    sqlite3_finalize(q);
    if (st != SQLITE_DONE) incomplete = 1;

    strset dnames = {0};
    int exists = 0;
    if (list_names(s, "dirs", &dnames, &exists)) incomplete = 1;
    for (size_t k = 0; k < dnames.n && !incomplete; k++) {
        const char *did = dnames.v[k];
        if (!is_hex_id(did, OKD_ID_HEX)) continue;
        int known = ss_has(dir_ids, did);
        long long hg = -1; /* unknown directory: every prepare counts as undecided */
        okd_dir kd;
        if (known && dir_load(c, did, &kd) == 1) hg = kd.head_gen;
        char rel[256];
        /* 2. payloads of prepares this catalog has not seen decided (maybe in doubt elsewhere) */
        strset pnames = {0};
        snprintf(rel, sizeof rel, "dirs/%s/prepare", did);
        if (list_names(s, rel, &pnames, &exists)) incomplete = 1;
        for (size_t p = 0; p < pnames.n && !incomplete; p++) {
            char prel[PATH_MAX];
            snprintf(prel, sizeof prel, "%s/%s", rel, pnames.v[p]);
            okd_buf b;
            buf_init(&b);
            okd_err e;
            long long base = -1;
            jnode *j = NULL;
            if (read_file_at(s->fd, prel, 65536, &b, &e) == 1) {
                j = json_parse(b.p, b.len, NULL);
                if (jint(j, "base_generation", &base)) base = -1;
            }
            const char *obj = jstr(j, "object");
            if (base < 0 || !obj) incomplete = 1;
            else if ((hg < 0 || base >= hg) && *obj) ss_add(refs, obj);
            json_free(j);
            buf_free(&b);
        }
        ss_free(&pnames);
        if (incomplete || (known && ss_has(&releasable, did))) continue;
        /* 3. non-releasable directory: keep everything its whole history references. The history
         * must be contiguous 1..max; a gap or unreadable record means the scan is incomplete. */
        if (notes && !known) {
            jw_obj(notes, NULL);
            jw_str(notes, "store", s->id);
            jw_str(notes, "dir_id", did);
            jw_str(notes, "note", "unknown directory: its objects are kept");
            jw_end_obj(notes);
        }
        strset cnames = {0};
        snprintf(rel, sizeof rel, "dirs/%s/commits", did);
        if (list_names(s, rel, &cnames, &exists)) incomplete = 1;
        long long maxg = 0;
        for (size_t p = 0; p < cnames.n; p++) {
            const char *nm = cnames.v[p];
            char *endp;
            long long g = strtoll(nm, &endp, 10);
            if (strlen(nm) != 25 || endp != nm + 20 || strcmp(endp, ".json") || g < 1) { incomplete = 1; break; }
            if (g > maxg) maxg = g;
        }
        if (!incomplete && (long long)cnames.n != maxg) incomplete = 1; /* gap in the history */
        for (long long g = 1; g <= maxg && !incomplete; g++) {
            okd_record r;
            okd_err e;
            if (store_read_commit(s, did, g, &r, &e) != 1) { incomplete = 1; break; }
            if (r.object[0]) ss_add(refs, r.object);
            record_free(&r);
        }
        ss_free(&cnames);
    }
    ss_free(&dnames);
    ss_free(&releasable);
    if (incomplete)
        return okd_fail(&c->err, "refused",
                        "cleanup refused: reference scan of store %s is incomplete (unreadable or missing history,"
                        " prepare records, or enumeration error)", s->id);
    return 0;
}

static void add_item(okd_jw *w, const char *store, const char *kind, const char *rel, int dirfd) {
    struct stat st;
    if (fstatat(dirfd, rel, &st, AT_SYMLINK_NOFOLLOW) != 0) return;
    jw_obj(w, NULL);
    jw_str(w, "store", store);
    jw_str(w, "kind", kind);
    jw_str(w, "path", rel);
    jw_int(w, "size", S_ISDIR(st.st_mode) ? 0 : (long long)st.st_size);
    jw_int(w, "ino", (long long)st.st_ino);
    jw_end_obj(w);
}

static int scan_store(okd_ctx *c, okd_store *s, strset *dir_ids, okd_jw *items, okd_jw *notes) {
    strset refs = {0};
    if (collect_refs(c, s, &refs, dir_ids, notes)) return -1;
    char rel[PATH_MAX];
    /* unreferenced objects */
    int ofd = openat(s->fd, "objects", O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (ofd >= 0) {
        DIR *oh = fdopendir(ofd);
        struct dirent *de;
        while (oh && (de = readdir(oh))) {
            /* only two-hex-digit fan-out dirs; never ".", ".." or anything else */
            if (!is_hex_id(de->d_name, 2) || de->d_type == DT_LNK) continue;
            snprintf(rel, sizeof rel, "objects/%s", de->d_name);
            int sfd = openat(s->fd, rel, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
            if (sfd < 0) continue;
            DIR *sh = fdopendir(sfd);
            struct dirent *fe;
            while (sh && (fe = readdir(sh))) {
                if (!strcmp(fe->d_name, ".") || !strcmp(fe->d_name, "..")) continue;
                if (is_hex_id(fe->d_name, OKD_SHA_HEX) && ss_has(&refs, fe->d_name)) continue;
                snprintf(rel, sizeof rel, "objects/%s/%s", de->d_name, fe->d_name);
                add_item(items, s->id, "object", rel, s->fd);
            }
            if (sh) closedir(sh); else close(sfd);
        }
        if (oh) closedir(oh); else close(ofd);
    }
    /* leftover tmp files (no writer can be active: we hold the exclusive state + store locks) */
    int tfd = openat(s->fd, "tmp", O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (tfd >= 0) {
        DIR *th = fdopendir(tfd);
        struct dirent *de;
        while (th && (de = readdir(th))) {
            if (!strcmp(de->d_name, ".") || !strcmp(de->d_name, "..")) continue;
            snprintf(rel, sizeof rel, "tmp/%s", de->d_name);
            add_item(items, s->id, "tmp", rel, s->fd);
        }
        if (th) closedir(th); else close(tfd);
    }
    /* prepare records of decided transactions, leftover freezes of finished transitions */
    for (size_t k = 0; k < dir_ids->n; k++) {
        okd_dir d;
        if (dir_load(c, dir_ids->v[k], &d) != 1) continue;
        snprintf(rel, sizeof rel, "dirs/%s/prepare", d.id);
        int pfd = openat(s->fd, rel, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
        if (pfd >= 0) {
            DIR *ph = fdopendir(pfd);
            struct dirent *de;
            while (ph && (de = readdir(ph))) {
                if (de->d_name[0] == '.') continue;
                char prel[PATH_MAX];
                snprintf(prel, sizeof prel, "dirs/%s/prepare/%s", d.id, de->d_name);
                okd_buf b;
                buf_init(&b);
                okd_err e;
                long long base = -1;
                if (read_file_at(s->fd, prel, 65536, &b, &e) == 1) {
                    jnode *j = json_parse(b.p, b.len, NULL);
                    if (jint(j, "base_generation", &base)) base = -1;
                    json_free(j);
                }
                buf_free(&b);
                if (base >= 0 && base < d.head_gen) add_item(items, s->id, "prepare", prel, s->fd);
            }
            if (ph) closedir(ph); else close(pfd);
        }
        snprintf(rel, sizeof rel, "dirs/%s/freeze.json", d.id);
        if (store_exists(s, rel)) add_item(items, s->id, "freeze", rel, s->fd);
    }
    /* trash of previously applied plans is purged by the next plan */
    int trfd = openat(s->fd, "trash", O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (trfd >= 0) {
        DIR *th = fdopendir(trfd);
        struct dirent *de;
        while (th && (de = readdir(th))) {
            if (!strcmp(de->d_name, ".") || !strcmp(de->d_name, "..")) continue;
            snprintf(rel, sizeof rel, "trash/%s", de->d_name);
            add_item(items, s->id, "purge", rel, s->fd);
        }
        if (th) closedir(th); else close(trfd);
    }
    ss_free(&refs);
    return 0;
}

int op_cleanup_plan(okd_ctx *c) {
    if (cleanup_gate(c)) return -1;
    strset ids = {0};
    if (list_dir_ids(c, &ids)) return -1;
    okd_jw items, notes;
    jw_init(&items);
    jw_init(&notes);
    jw_arr(&items, NULL);
    jw_arr(&notes, NULL);
    int rc = 0;
    for (int i = 0; i < c->nstores && !rc; i++) {
        okd_store *s = &c->stores[i];
        if (store_lock(s, 1, &c->err) || scan_store(c, s, &ids, &items, &notes)) rc = -1;
    }
    jw_end_arr(&items);
    jw_end_arr(&notes);
    ss_free(&ids);
    if (!rc) {
        char id[OKD_ID_HEX + 1], fp[OKD_SHA_HEX + 1];
        fingerprint(c, fp);
        rc = okd_random_id(id, &c->err);
        sqlite3_stmt *q = rc ? NULL : db_prep(c, "INSERT INTO cleanup_plans(id,created_at,fingerprint,items,state) VALUES(?,?,?,?,'planned')");
        if (q) {
            sqlite3_bind_text(q, 1, id, -1, SQLITE_TRANSIENT);
            sqlite3_bind_int64(q, 2, okd_now());
            sqlite3_bind_text(q, 3, fp, -1, SQLITE_TRANSIENT);
            sqlite3_bind_text(q, 4, buf_cstr(&items.b), -1, SQLITE_TRANSIENT);
            if (sqlite3_step(q) != SQLITE_DONE) rc = okd_fail(&c->err, "io_error", "store plan: %s", sqlite3_errmsg(c->db));
            sqlite3_finalize(q);
        } else rc = -1;
        if (!rc) {
            jw_str(&c->out, "plan_id", id);
            jw_int(&c->out, "expires_in_seconds", OKD_PLAN_TTL_SECONDS);
            jw_raw(&c->out, "items", buf_cstr(&items.b));
            jw_raw(&c->out, "notes", buf_cstr(&notes.b));
            jw_bool(&c->out, "dry_run", 1);
        }
    }
    jw_free(&items);
    jw_free(&notes);
    return rc;
}

int op_cleanup_apply(okd_ctx *c, const char *plan_id) {
    if (!is_hex_id(plan_id, OKD_ID_HEX)) return okd_fail(&c->err, "invalid_argument", "invalid plan id");
    sqlite3_stmt *q = db_prep(c, "SELECT created_at, fingerprint, items, state FROM cleanup_plans WHERE id=?");
    if (!q) return -1;
    sqlite3_bind_text(q, 1, plan_id, -1, SQLITE_TRANSIENT);
    if (sqlite3_step(q) != SQLITE_ROW) { sqlite3_finalize(q); return okd_fail(&c->err, "plan_invalid", "unknown plan"); }
    long long created = sqlite3_column_int64(q, 0);
    char fp[OKD_SHA_HEX + 1], state[24];
    snprintf(fp, sizeof fp, "%s", (const char *)sqlite3_column_text(q, 1));
    char *items = strdup((const char *)sqlite3_column_text(q, 2));
    snprintf(state, sizeof state, "%s", (const char *)sqlite3_column_text(q, 3));
    sqlite3_finalize(q);
    int rc = -1;
    jnode *arr = NULL;
    strset ids = {0};
    if (strcmp(state, "planned")) { okd_fail(&c->err, "plan_invalid", "plan already %s", state); goto out; }
    if (okd_now() - created > OKD_PLAN_TTL_SECONDS) { okd_fail(&c->err, "plan_stale", "plan expired; create a new plan"); goto out; }
    if (cleanup_gate(c)) goto out;
    char now_fp[OKD_SHA_HEX + 1];
    fingerprint(c, now_fp);
    if (strcmp(now_fp, fp)) { okd_fail(&c->err, "plan_stale", "catalog changed since the plan; create a new plan"); goto out; }
    arr = json_parse(items, strlen(items), &c->err);
    if (!arr || arr->t != JN_ARR) { okd_fail(&c->err, "plan_invalid", "plan items unreadable"); goto out; }
    if (list_dir_ids(c, &ids)) goto out;
    long long moved = 0, purged = 0, skipped = 0;
    jw_arr(&c->out, "skipped");
    for (int i = 0; i < c->nstores; i++) {
        okd_store *s = &c->stores[i];
        if (store_lock(s, 1, &c->err)) goto out;
        /* recompute what is deletable now; only items still deletable and unchanged are touched */
        okd_jw now;
        jw_init(&now);
        jw_arr(&now, NULL);
        if (scan_store(c, s, &ids, &now, NULL)) { jw_free(&now); goto out; }
        jw_end_arr(&now);
        jnode *cur = json_parse(now.b.p, now.b.len, &c->err);
        jw_free(&now);
        if (!cur) goto out;
        char trash[128];
        snprintf(trash, sizeof trash, "trash/%s", plan_id);
        int trash_ready = 0;
        for (const jnode *it = arr->kids; it; it = it->next) {
            const char *st = jstr(it, "store"), *kind = jstr(it, "kind"), *path = jstr(it, "path");
            long long ino = 0, size = 0;
            if (!st || strcmp(st, s->id) || !kind || !path || jint(it, "ino", &ino) || jint(it, "size", &size)) continue;
            int still = 0;
            for (const jnode *n = cur->kids; n; n = n->next) {
                long long ino2 = 0, size2 = 0;
                const char *p2 = jstr(n, "path"), *k2 = jstr(n, "kind");
                if (p2 && k2 && !strcmp(p2, path) && !strcmp(k2, kind) && !jint(n, "ino", &ino2) &&
                    !jint(n, "size", &size2) && ino2 == ino && size2 == size)
                    still = 1;
            }
            if (!still) {
                skipped++;
                jw_obj(&c->out, NULL);
                jw_str(&c->out, "store", s->id);
                jw_str(&c->out, "path", path);
                jw_str(&c->out, "reason", "changed or no longer deletable");
                jw_end_obj(&c->out);
                continue;
            }
            if (!strcmp(kind, "purge")) {
                if (rm_rf_at(s->fd, path) == 0) purged++;
                else skipped++;
                fsync_dirfd_path(s->fd, "trash", &c->err);
                continue;
            }
            if (!trash_ready) {
                if (mkdirs_at(s->fd, trash, &c->err)) { json_free(cur); goto out; }
                trash_ready = 1;
            }
            char dst[PATH_MAX], flat[PATH_MAX];
            snprintf(flat, sizeof flat, "%s", path);
            for (char *p = flat; *p; p++)
                if (*p == '/') *p = '_';
            snprintf(dst, sizeof dst, "%s/%s", trash, flat);
            if (renameat(s->fd, path, s->fd, dst) == 0) {
                moved++;
                okd_crashpoint("cleanup_after_move");
            } else skipped++;
        }
        json_free(cur);
        if (trash_ready) {
            okd_err e;
            fsync_dirfd_path(s->fd, trash, &e);
            fsync_dirfd_path(s->fd, "objects", &e);
        }
    }
    jw_end_arr(&c->out);
    q = db_prep(c, "UPDATE cleanup_plans SET state='applied' WHERE id=?");
    if (q) {
        sqlite3_bind_text(q, 1, plan_id, -1, SQLITE_TRANSIENT);
        sqlite3_step(q);
        sqlite3_finalize(q);
    }
    jw_str(&c->out, "plan_id", plan_id);
    jw_int(&c->out, "moved_to_trash", moved);
    jw_int(&c->out, "purged", purged);
    jw_int(&c->out, "skipped", skipped);
    rc = 0;
out:
    json_free(arr);
    ss_free(&ids);
    free(items);
    return rc;
}
