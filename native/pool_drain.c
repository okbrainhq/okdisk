/* pool_drain.c - "drain disk" (linux/pool/drain.go): a member whose store works leaves the pool,
 * its files moved one by one to the other members, without ever losing the last copy.
 *
 * The entry (kind member_drain, ordered) has two steps: drain_move (every file of the member is
 * moved to the member placement chooses among the others; folders only it holds are created
 * elsewhere) and drain_remove (the emptied member directory is deleted and purged, the registry
 * drops the member; its store stays registered).
 *
 * Moving one file is copy, verify, delete, and at every moment every surface sees the file on
 * exactly one member, through the hide filters of the journal:
 *   a. the journal records the file and its destination (phase "copy"): the destination's copy
 *      is hidden, the file is read from the source;
 *   b. `get` from the source (verified read) into the service's staging directory, then an
 *      absent-only create on the destination with the source's attributes; the copy is read back
 *      from the destination's store (`get`) and its SHA-256 recomputed here;
 *   c. the journal flips to phase "delete": the source's copy is hidden;
 *   d. the source's copy is deleted and its bin item purged.
 * Each file moves under a->data_mu, which is released between files. A restarted server settles the
 * file in transfer before anything is served: a copy that never landed is forgotten, one that
 * landed is verified and the move completed, one that does not verify is removed; past the flip
 * the move is completed. A file is never deleted from the source before its copy was read back. */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "pool_int.h"

#include <errno.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#include <unistd.h>

int engine_write_gate_nosettle(pool_def *p, perr *e);

static int disk_err(perr *e, perr_kind kind, const char *code, const char *fmt, ...) __attribute__((format(printf, 4, 5)));
static int disk_err(perr *e, perr_kind kind, const char *code, const char *fmt, ...)
{
    char msg[700];
    va_list ap;
    va_start(ap, fmt);
    vsnprintf(msg, sizeof msg, fmt, ap);
    va_end(ap);
    perr_set(e, kind, "%s", msg);
    snprintf(e->code, sizeof e->code, "%s", code);
    return -1;
}

int drain_is_op(const pool_op *op)
{
    return op && op->kind && !strcmp(op->kind, "member_drain") && op->ns >= 2 && !strcmp(op->s[0].action, ACT_DRAIN_MOVE);
}

static void lock(void) { pthread_mutex_lock(&S.a->data_mu); }
static void unlock(void) { pthread_mutex_unlock(&S.a->data_mu); }

/* ---------------- helpers ---------------- */

static int view_dir(pview *v, const char *dir, int mode, int stores, int raw, perr *e)
{
    const char *dirs[1] = { dir };
    return view_open_dirs(v, dirs, 1, mode, stores, raw, e);
}

/* Live files of one member (hide filters applied unless raw). */
static int member_usage(const char *dir, int raw, long long *files, long long *bytes, long long *largest, perr *e)
{
    pview v;
    if (view_dir(&v, dir, VIEW_LIST, STORES_NONE, raw, e) != 0) return -1;
    pmem *m = &v.m[0];
    if (m->proof == PF_ERROR) {
        perr_set(e, PK_MEMBER_FAILED, "pool member failed its proof: the member could not be listed: %s%s%s", m->err,
                 m->errmsg[0] ? ": " : "", m->errmsg);
        view_close(&v);
        return -1;
    }
    *files = *bytes = 0;
    if (largest) *largest = 0;
    for (size_t i = 0; i < m->nfiles; i++) {
        (*files)++;
        *bytes += m->files[i].size;
        if (largest && m->files[i].size > *largest) *largest = m->files[i].size;
    }
    view_close(&v);
    return 0;
}

static int bin_items(const char *dir, long long *n, perr *e)
{
    pcli_res r;
    const char *args[] = { "trash-list", NULL };
    *n = 0;
    if (core_do(&r, e, args) != 0) {
        pcli_free(&r);
        return -1;
    }
    const pj_val *items = pj_get(r.doc, "items");
    for (size_t i = 0; items && items->t == PJ_ARR && i < items->n; i++) {
        const char *d = pj_gets(items->items[i], "dir", ""), *k = pj_gets(items->items[i], "kind", "");
        if (!strcmp(d, dir) && (!strcmp(k, "file") || !strcmp(k, "folder"))) (*n)++;
    }
    pcli_free(&r);
    return 0;
}

static int bin_must_be_empty(const char *dir, int seq, perr *e)
{
    long long n;
    if (bin_items(dir, &n, e) != 0) return -1;
    if (n > 0) {
        disk_err(e, PK_POOL_STATE, "bin_not_empty",
                 "the bin of member %d holds %lld items; they cannot be moved and are deleted for good with the member. "
                 "Restore what is needed (it is then moved with the rest) or purge them, or set discard_bin",
                 seq, n);
        char buf[64];
        snprintf(buf, sizeof buf, "%lld", n);
        perr_extra(e, "bin_items", buf);
        snprintf(buf, sizeof buf, "%d", seq);
        perr_extra(e, "member", buf);
        return -1;
    }
    return 0;
}

/* A forget or a drain of the pool that is still on its way. */
int pool_pending_disk_op(const char *pool_id, char id[POOL_ID_LEN + 1], char kind[32])
{
    pool_jr pend;
    int found = 0;
    if (sys_jr_pending(pool_id, &pend) != 0) return 0;
    for (size_t i = 0; i < pend.n && !found; i++) {
        const pool_op *o = &pend.ops[i];
        if (strcmp(o->kind, "member_forget") && strcmp(o->kind, "member_drain")) continue;
        for (size_t k = 0; k < o->ns; k++)
            if (!o->s[k].done && strcmp(o->s[k].action, ACT_STORE_UNREGISTER)) {
                found = 1;
                pool_cpy(id, POOL_ID_LEN + 1, o->id);
                snprintf(kind, 32, "%s", o->kind);
                break;
            }
    }
    jr_free(&pend);
    return found;
}

static int pending_drain(const char *pool_id, pool_op *out)
{
    pool_jr pend;
    int found = 0;
    if (sys_jr_pending(pool_id, &pend) != 0) return 0;
    for (size_t i = 0; i < pend.n && !found; i++)
        if (!strcmp(pend.ops[i].kind, "member_drain")) {
            found = op_clone(&pend.ops[i], out) == 0;
        }
    jr_free(&pend);
    return found;
}

/* The request tuple "mode:atime:mtime" of an attribute object, "" when it has none. */
static void attrs_tuple(const char *json, char *out, size_t cap)
{
    out[0] = '\0';
    if (!json) return;
    pj_val *a = pj_parse(json, strlen(json), NULL, 0);
    if (!a || a->t != PJ_OBJ) {
        pj_free(a);
        return;
    }
    long long mode = -1, v;
    if (pj_int(pj_get(a, "mode"), &v) && v >= 0 && v <= 0777) mode = v;
    long long t[2] = { -1, -1 };
    const char *keys[2] = { "atime", "mtime" };
    for (int i = 0; i < 2; i++) {
        const pj_val *ts = pj_get(a, keys[i]);
        long long sec, ns = 0;
        if (!ts || !pj_int(pj_get(ts, "seconds"), &sec) || sec < 0) continue;
        const pj_val *nsv = pj_get(ts, "nanoseconds");
        if (nsv && !pj_int(nsv, &ns)) continue;
        if (ns < 0 || ns > 999999999) continue;
        t[i] = sec * 1000000000LL + ns;
    }
    pj_free(a);
    if (mode == -1 && t[0] == -1 && t[1] == -1) return;
    snprintf(out, cap, "%lld:%lld:%lld", mode, t[0], t[1]);
}

/* ---------------- start ---------------- */

int drain_start(const char *pool_id, int seq, int discard_bin, pool_op *op, perr *e)
{
    pool_def p;
    char busy[POOL_ID_LEN + 1], busy_kind[32];
    memset(op, 0, sizeof *op);
    if (sys_pool(pool_id, &p) != 0) return perr_set(e, PK_NOT_FOUND, "not found: shared directory not found");
    int rc = -1;
    pview v = { 0 };
    if (p.state != PS_LIVE) {
        perr_set(e, PK_NOT_FOUND, "not found: shared directory not found");
        goto out;
    }
    if (!pool_member_by_seq(&p, seq)) {
        disk_err(e, PK_NOT_FOUND, "not_found", "the shared directory has no member %d", seq);
        goto out;
    }
    if (pool_pending_disk_op(pool_id, busy, busy_kind)) {
        disk_err(e, PK_POOL_STATE, "operation_in_progress",
                 "%s of a disk of this shared directory has not finished yet; one disk leaves at a time",
                 !strcmp(busy_kind, "member_forget") ? "a forget" : "a drain");
        char buf[80];
        snprintf(buf, sizeof buf, "\"%s\"", busy);
        perr_extra(e, "operation", buf);
        snprintf(buf, sizeof buf, "\"%s\"", busy_kind);
        perr_extra(e, "kind", buf);
        goto out;
    }
    if (engine_write_gate(&p, e) != 0) goto out;
    const pool_member *pm = pool_member_by_seq(&p, seq);
    if (!pm) {
        disk_err(e, PK_NOT_FOUND, "not_found", "the shared directory has no member %d", seq);
        goto out;
    }
    pool_member m = *pm;
    size_t idx[256];
    if (pool_active(&p, idx, 256) < 2) {
        disk_err(e, PK_POOL_STATE, "last_member",
                 "the shared directory has no other disk to move the files to: add a disk first, or delete the shared directory");
        goto out;
    }
    if (sys_jr_member_owes(pool_id, m.dir_id)) {
        disk_err(e, PK_UNAVAILABLE, "replica_unavailable", "member %d cannot be drained now: an earlier operation is still pending on its disk",
                 m.seq);
        goto out;
    }
    if (view_open(&v, &p, NULL, 0, VIEW_ROOT, STORES_INSIGHTS, 1, e) != 0) goto out;
    pmem *src = view_member(&v, m.dir_id);
    if (!src || src->proof == PF_ERROR) {
        perr_set(e, PK_MEMBER_FAILED, "pool member failed its proof: the member could not be checked: %s (member %d)",
                 src ? src->err : "missing", m.seq);
        goto out;
    }
    if (src->proof != PF_PROVEN || !src->online) {
        disk_err(e, PK_UNAVAILABLE, "replica_unavailable",
                 "member %d cannot be drained now: its store is offline, so its files cannot be read (a disk that is gone for good is forgotten, not drained)",
                 m.seq);
        goto out;
    }
    if (!src->writable) {
        disk_err(e, PK_UNAVAILABLE, "replica_unavailable",
                 "member %d cannot be drained now: its store is read-only, so its files cannot be removed from it", m.seq);
        goto out;
    }
    long long files, bytes, largest, room = 0, largest_room = 0;
    int usable = 0;
    if (member_usage(m.dir_id, 0, &files, &bytes, &largest, e) != 0) goto out;
    for (size_t i = 0; i < v.n; i++) {
        pmem *o = &v.m[i];
        if (o == src || !mem_usable(o, NULL)) continue;
        usable++;
        long long r = o->avail - p.reserve_bytes;
        if (r < 0) r = 0;
        room += r;
        if (r > largest_room) largest_room = r;
    }
    if (bytes > room || largest > largest_room) {
        if (bytes > room)
            disk_err(e, PK_NOSPACE, "no_space",
                     "not enough room to drain the disk: member %d holds %lld bytes in %lld files, and the %d other disks that are available have room for %lld bytes (after the reserve of %lld bytes per disk)",
                     m.seq, bytes, files, usable, room, p.reserve_bytes);
        else
            disk_err(e, PK_NOSPACE, "no_space",
                     "not enough room to drain the disk: the largest file of member %d has %lld bytes, and no other disk has room for more than %lld bytes (after the reserve of %lld bytes per disk)",
                     m.seq, largest, largest_room, p.reserve_bytes);
        char buf[48];
        const char *keys[] = { "needed_bytes", "available_bytes", "files", "largest_file_bytes", "largest_room_bytes", "reserve_bytes" };
        long long vals[] = { bytes, room, files, largest, largest_room, p.reserve_bytes };
        for (int i = 0; i < 6; i++) {
            snprintf(buf, sizeof buf, "%lld", vals[i]);
            perr_extra(e, keys[i], buf);
        }
        snprintf(buf, sizeof buf, "%d", usable);
        perr_extra(e, "members_available", buf);
        goto out;
    }
    if (!discard_bin && bin_must_be_empty(m.dir_id, m.seq, e) != 0) goto out;
    char seqs[24], ft[24], bt[24];
    snprintf(seqs, sizeof seqs, "%d", m.seq);
    snprintf(ft, sizeof ft, "%lld", files);
    snprintf(bt, sizeof bt, "%lld", bytes);
    const char *kv[] = { "seq", seqs, "files_total", ft, "bytes_total", bt, "store", src->store[0] ? src->store : NULL,
                         "discard_bin", discard_bin ? "1" : NULL, NULL };
    if (op_new(op, "member_drain", pool_id, 1, kv) != 0) {
        perr_set(e, PK_INTERNAL, "out of memory");
        goto out;
    }
    pool_step s1, s2;
    const char *mkv[] = { "files_done", "0", "bytes_done", "0", NULL };
    if (step_init(&s1, m.dir_id, ACT_DRAIN_MOVE, NULL, mkv) != 0 || op_add_step(op, &s1) != 0 ||
        step_init(&s2, m.dir_id, ACT_DRAIN_REMOVE, NULL, NULL) != 0 || op_add_step(op, &s2) != 0) {
        op_free(op);
        perr_set(e, PK_INTERNAL, "out of memory");
        goto out;
    }
    if (sys_jr_add(op, e) != 0) {
        op_free(op);
        size_t l = strlen(e->msg);
        snprintf(e->msg + l, sizeof e->msg - l, "%s", e->in_doubt ? " (it is recorded and runs after a restart)" : " (the drain was not started)");
        goto out;
    }
    pool_log("INFO", "draining member %d (%s) of shared directory \"%s\" (%s): %lld files, %lld bytes, journal entry %s", m.seq,
             m.dir_id, p.name, p.id, files, bytes, op->id);
    rc = 0;
out:
    view_close(&v);
    pool_def_free(&p);
    return rc;
}

/* ---------------- the gate ---------------- */

static int match_all(const pool_step *s, void *arg)
{
    (void)s, (void)arg;
    return 1;
}

static int drain_gate(const char *op_id, pool_op *op, pool_def *p, pool_member *src, perr *e)
{
    memset(op, 0, sizeof *op);
    memset(p, 0, sizeof *p);
    if (sys_jr_get(op_id, op) != 0 || op_done(op)) {
        op_free(op);
        return perr_set(e, PK_DRAIN_OVER, "the drain is over");
    }
    if (sys_pool(op->pool, p) != 0) {
        memset(p, 0, sizeof *p);
        op_free(op);
        return perr_set(e, PK_MEMBER_MISSING, "the shared directory is not in the registry");
    }
    if (p->state != PS_LIVE) {
        op_free(op);
        pool_def_free(p);
        return perr_set(e, PK_STEP_WAITS, "the step waits: the shared directory is not live; the drain goes on when it is restored");
    }
    if (!pool_member_by_dir(p, op->s[0].dir_id)) {
        sys_jr_cancel(op->id, RES_MEMBER_GONE, match_all, NULL, NULL, e);
        op_free(op);
        pool_def_free(p);
        return perr_set(e, PK_DRAIN_OVER, "the drain is over");
    }
    if (engine_write_gate_nosettle(p, e) != 0) {
        op_free(op);
        pool_def_free(p);
        return -1;
    }
    op_free(op);
    if (sys_jr_get(op_id, op) != 0 || op_done(op)) {
        op_free(op);
        pool_def_free(p);
        return perr_set(e, PK_DRAIN_OVER, "the drain is over");
    }
    const pool_member *m = pool_member_by_dir(p, op->s[0].dir_id);
    if (!m || m->trash_id[0]) {
        op_free(op);
        pool_def_free(p);
        return perr_set(e, PK_STEP_WAITS, "the step waits: the member is in the bin");
    }
    *src = *m;
    return 0;
}

/* ---------------- the file in transfer ---------------- */

typedef struct {
    const char *path, *dest, *phase;
    long long size, gen;
    int done;
} transfer_arg;

static int transfer_fn(pool_op *o, void *arg, perr *e)
{
    transfer_arg *t = arg;
    pool_step *s = &o->s[0];
    char buf[32];
    if (s->done) return perr_set(e, PK_DRAIN_OVER, "the drain is over");
    if (!t->path) {
        args_set(&s->args, "current", NULL);
        args_set(&s->args, "dest", NULL);
        args_set(&s->args, "phase", NULL);
        args_set(&s->args, "size", NULL);
        args_set(&s->args, "generation", NULL);
    } else {
        args_set(&s->args, "current", t->path);
        args_set(&s->args, "dest", t->dest);
        args_set(&s->args, "phase", t->phase);
        snprintf(buf, sizeof buf, "%lld", t->size);
        args_set(&s->args, "size", buf);
        snprintf(buf, sizeof buf, "%lld", t->gen);
        args_set(&s->args, "generation", buf);
    }
    if (t->done) {
        snprintf(buf, sizeof buf, "%lld", args_int(&s->args, "files_done") + 1);
        args_set(&s->args, "files_done", buf);
        snprintf(buf, sizeof buf, "%lld", args_int(&s->args, "bytes_done") + t->size);
        args_set(&s->args, "bytes_done", buf);
    }
    free(s->error_code);
    free(s->error);
    s->error_code = s->error = NULL;
    s->updated = pool_now();
    return 0;
}

static int set_transfer(const char *op_id, const char *path, const char *dest, const char *phase, long long size, long long gen,
                        int done, pool_op *out, perr *e)
{
    transfer_arg t = { path, dest, phase, size, gen, done };
    return sys_jr_update(op_id, transfer_fn, &t, out, e);
}

/* Facts of path on one member, raw: (-1 error, else proven flag). */
static int probe_one(const char *dir, const char *path, pfacts *f, int *proven, const prow **row, prow *copy, perr *e)
{
    pview v;
    if (view_dir(&v, dir, VIEW_LIST, STORES_NONE, 1, e) != 0) return -1;
    pmem *m = &v.m[0];
    if (m->proof == PF_ERROR) {
        perr_set(e, PK_MEMBER_FAILED, "pool member failed its proof: a member of the transfer could not be checked: %s", m->err);
        view_close(&v);
        return -1;
    }
    if (view_facts(&v, m, path, 0, NULL, f, e) != 0) {
        view_close(&v);
        return -1;
    }
    *proven = m->proof == PF_PROVEN;
    if (row) *row = NULL;
    if (f->kind == K_FILE && f->file && copy) {
        copy->path = NULL;
        copy->size = f->file->size;
        copy->gen = f->file->gen;
        memcpy(copy->sha, f->file->sha, sizeof copy->sha);
        if (row) *row = copy;
    }
    f->file = NULL;
    view_close(&v);
    return 0;
}

static int same_file(const prow *a, const prow *b) { return a && b && a->size == b->size && a->sha[0] && !strcmp(a->sha, b->sha); }

static int purge_item(const char *trash, perr *e)
{
    const char *args[] = { "trash-purge", trash, NULL };
    pcli_res r;
    if (core_run(&r, args) != 0 && strcmp(r.code, "not_found") != 0) {
        perr_cli(e, &r, "trash-purge");
        pcli_free(&r);
        return -1;
    }
    pcli_free(&r);
    return 0;
}

/* Deletes one file from one member for good (into its bin, then out of it). Absent is fine. */
/* Deletes one copy. purge: the bin item the delete made is purged too (the source of a finished
 * move); a rollback of a destination copy keeps its bin item, so nothing is ever lost there. */
static int remove_copy(const char *dir, const char *path, const pool_op *hook_op, int purge, perr *e)
{
    pcli_res r;
    const char *args[] = { "delete", dir, path, NULL };
    if (core_run(&r, args) != 0) {
        if (strcmp(r.code, "not_found") != 0) {
            perr_cli(e, &r, "delete");
            pcli_free(&r);
            return -1;
        }
        pcli_free(&r);
        pfacts f;
        int proven;
        if (probe_one(dir, path, &f, &proven, NULL, NULL, e) != 0) return -1;
        if (!proven || f.kind != K_NONE) return perr_set(e, PK_UNAVAILABLE, "pool member unavailable: the copy could not be removed now");
        return 0;
    }
    char trash[POOL_ID_LEN + 1];
    pool_cpy(trash, sizeof trash, pj_gets(r.doc, "trash_id", ""));
    pcli_free(&r);
    if (hook_op) pool_hook("drain_deleted", hook_op, 0);
    if (purge && pool_valid_id(trash)) {
        perr pe = { 0 };
        if (purge_item(trash, &pe) != 0) pool_log("WARNING", "bin item %s of \"%s\" could not be purged: %s", trash, path, pe.msg);
        perr_clear(&pe);
    }
    return 0;
}

/* The source copy a drain deleted just before it was interrupted: its bin item, found by path,
 * size and a delete generation above the file's own. */
static void purge_deleted_file(const char *dir, const char *path, long long size, long long after_gen)
{
    pcli_res r;
    const char *args[] = { "trash-list", NULL };
    if (core_run(&r, args) != 0) {
        pool_log("WARNING", "the bin item of the moved file \"%s\" could not be looked up: %s", path, r.msg);
        pcli_free(&r);
        return;
    }
    const pj_val *items = pj_get(r.doc, "items");
    for (size_t i = 0; items && items->t == PJ_ARR && i < items->n; i++) {
        const pj_val *it = items->items[i];
        if (strcmp(pj_gets(it, "dir", ""), dir) || strcmp(pj_gets(it, "path", ""), path) || strcmp(pj_gets(it, "kind", ""), "file") ||
            pj_geti(it, "size", -1) != size || pj_geti(it, "deleted_generation", 0) <= after_gen)
            continue;
        const char *id = pj_gets(it, "id", "");
        perr pe = { 0 };
        if (pool_valid_id(id) && purge_item(id, &pe) != 0)
            pool_log("WARNING", "the bin item of the moved file \"%s\" could not be purged: %s", path, pe.msg);
        perr_clear(&pe);
    }
    pcli_free(&r);
}

/* A private staging file in the service directory. */
static int stage_path(char *out, size_t cap)
{
    char id[POOL_ID_LEN + 1];
    if (pool_new_id(id) != 0) return -1;
    return snprintf(out, cap, "%s/drain-%s", S.tmp, id) < (int)cap ? 0 : -1;
}

/* Verified read of a member's copy into a staging file; checks the core's answer and recomputes
 * the SHA-256 of the bytes. */
static int read_back(const char *dir, const char *path, const prow *want, char *staged, size_t cap, perr *e)
{
    pcli_res r;
    if (!sys_staging_room(want->size))
        return perr_set(e, PK_NOSPACE, "no member has room: the staging directory of the service has no room for a copy of %lld bytes",
                        want->size);
    if (stage_path(staged, cap) != 0) return perr_set(e, PK_INTERNAL, "no staging file name");
    const char *args[] = { "get", dir, path, staged, NULL };
    if (core_run(&r, args) != 0) {
        perr_cli(e, &r, "reading the file back");
        pcli_free(&r);
        unlink(staged);
        return -1;
    }
    int proven = pj_getb(r.doc, "index_verified") && pj_getb(r.doc, "head_proven");
    int same = !strcmp(pj_gets(r.doc, "sha256", ""), want->sha) && pj_geti(r.doc, "size", -1) == want->size;
    pcli_free(&r);
    if (!proven) {
        unlink(staged);
        return perr_set(e, PK_UNAVAILABLE, "pool member unavailable: the member could not be proven current");
    }
    if (!same) {
        unlink(staged);
        return perr_set(e, PK_VERIFY, "verification failed: the copy does not have the size and SHA-256 of the source");
    }
    char hex[65];
    long long size;
    int fd = open(staged, O_RDONLY | O_CLOEXEC);
    if (fd < 0 || pool_sha256_fd(fd, hex, &size) != 0) {
        if (fd >= 0) close(fd);
        unlink(staged);
        return perr_set(e, PK_INTERNAL, "the staged copy could not be read");
    }
    close(fd);
    if (size != want->size || strcmp(hex, want->sha) != 0) {
        unlink(staged);
        return perr_set(e, PK_VERIFY, "verification failed: the bytes read back do not have the size and SHA-256 of the source");
    }
    return 0;
}

static int copy_file(const char *src, const char *dest, const char *path, const prow *want, const char *attrs, perr *e)
{
    char staged[POOL_PATHBUF];
    if (read_back(src, path, want, staged, sizeof staged, e) != 0) return -1;
    pcli_res r;
    const char *a1[] = { "create-with-attrs", dest, path, staged, attrs, NULL };
    const char *a2[] = { "put-if-absent", dest, path, staged, NULL };
    int rc = core_run(&r, attrs && *attrs ? a1 : a2);
    unlink(staged);
    if (rc != 0) {
        perr_cli(e, &r, "writing the destination");
        pcli_free(&r);
        return -1;
    }
    int same = !strcmp(pj_gets(r.doc, "sha256", ""), want->sha) && pj_geti(r.doc, "size", -1) == want->size;
    pcli_free(&r);
    if (!same) return perr_set(e, PK_VERIFY, "verification failed: the destination did not store the size and SHA-256 of the source");
    return 0;
}

static int verify_copy(const char *dest, const char *path, const prow *want, perr *e)
{
    pfacts f;
    int proven;
    prow row;
    const prow *got;
    if (probe_one(dest, path, &f, &proven, &got, &row, e) != 0) return -1;
    if (!proven) return perr_set(e, PK_UNAVAILABLE, "pool member unavailable: the destination could not be proven after the copy");
    if (f.kind != K_FILE || !same_file(got, want))
        return perr_set(e, PK_VERIFY, "the copy on the destination does not have the size and SHA-256 of the source");
    char staged[POOL_PATHBUF];
    if (read_back(dest, path, want, staged, sizeof staged, e) != 0) return -1;
    unlink(staged);
    return 0;
}

int drain_settle_transfer(const char *op_id, perr *e)
{
    pool_op op;
    if (sys_jr_get(op_id, &op) != 0) return 0;
    int rc = 0;
    if (op_done(&op) || op.s[0].done) goto out;
    const pool_step *mv = &op.s[0];
    const char *path = args_get(&mv->args, "current"), *dest = args_get(&mv->args, "dest"), *src = mv->dir_id;
    if (!path || !*path) goto out;
    char pathb[POOL_MAX_PATH + 1], destb[POOL_ID_LEN + 1], srcb[POOL_ID_LEN + 1], phase[16];
    pool_cpy(pathb, sizeof pathb, path);
    pool_cpy(destb, sizeof destb, dest ? dest : "");
    pool_cpy(srcb, sizeof srcb, src);
    pool_cpy(phase, sizeof phase, args_get(&mv->args, "phase") ? args_get(&mv->args, "phase") : "");
    long long size = args_int(&mv->args, "size"), gen = args_int(&mv->args, "generation");
    pool_def p;
    if (sys_pool(op.pool, &p) == 0) {
        int member = pool_member_by_dir(&p, destb) != NULL;
        pool_def_free(&p);
        if (!member) {
            pool_log("WARNING", "drain %s: the destination of the file in transfer (\"%s\") is no longer a member; the move is dropped", op_id, pathb);
            rc = set_transfer(op_id, NULL, NULL, NULL, 0, 0, 0, NULL, e);
            goto out;
        }
    }
    pfacts sf, df;
    int sproven, dproven;
    prow srow, drow;
    const prow *sgot, *dgot;
    if (strcmp(phase, PHASE_DELETE) != 0) {
        if (probe_one(destb, pathb, &df, &dproven, &dgot, &drow, e) != 0) {
            rc = -1;
            goto out;
        }
        if (dproven && df.kind != K_FILE) {
            rc = set_transfer(op_id, NULL, NULL, NULL, 0, 0, 0, NULL, e); /* the copy never landed */
            goto out;
        }
    }
    if (probe_one(srcb, pathb, &sf, &sproven, &sgot, &srow, e) != 0 || probe_one(destb, pathb, &df, &dproven, &dgot, &drow, e) != 0) {
        rc = -1;
        goto out;
    }
    if (!sproven || !dproven) {
        rc = perr_set(e, PK_UNAVAILABLE, "pool member unavailable: a member of the transfer is not available now");
        goto out;
    }
    int src_has = sf.kind == K_FILE, dest_has = df.kind == K_FILE;
    if (!strcmp(phase, PHASE_DELETE)) {
        if (!dest_has) {
            pool_log("ERROR", "drain %s: \"%s\" is not on its destination although its copy was verified; the source keeps it", op_id, pathb);
        } else if (src_has) {
            if (remove_copy(srcb, pathb, NULL, 1, e) != 0) {
                rc = -1;
                goto out;
            }
        } else {
            purge_deleted_file(srcb, pathb, size, gen);
        }
        rc = set_transfer(op_id, NULL, NULL, NULL, 0, 0, 0, NULL, e);
        goto out;
    }
    if (!dest_has || !src_has) {
        rc = set_transfer(op_id, NULL, NULL, NULL, 0, 0, 0, NULL, e);
        goto out;
    }
    if (!same_file(sgot, dgot)) {
        if (remove_copy(destb, pathb, NULL, 0, e) != 0) {
            rc = -1;
            goto out;
        }
        rc = set_transfer(op_id, NULL, NULL, NULL, 0, 0, 0, NULL, e);
        goto out;
    }
    perr ve = { 0 };
    if (verify_copy(destb, pathb, sgot, &ve) != 0) {
        if (perr_unavailable(&ve)) {
            perr_move(e, &ve);
            rc = -1;
            goto out;
        }
        pool_log("WARNING", "drain %s: the copy of \"%s\" did not verify and is removed: %s", op_id, pathb, ve.msg);
        perr_clear(&ve);
        if (remove_copy(destb, pathb, NULL, 0, e) != 0) {
            rc = -1;
            goto out;
        }
        rc = set_transfer(op_id, NULL, NULL, NULL, 0, 0, 0, NULL, e);
        goto out;
    }
    if (set_transfer(op_id, pathb, destb, PHASE_DELETE, sgot->size, sgot->gen, 1, NULL, e) != 0 || remove_copy(srcb, pathb, NULL, 1, e) != 0) {
        rc = -1;
        goto out;
    }
    rc = set_transfer(op_id, NULL, NULL, NULL, 0, 0, 0, NULL, e);
out:
    op_free(&op);
    return rc;
}

int drain_settle_interrupted(const char *pool_id, perr *e)
{
    pool_op op;
    if (!pending_drain(pool_id, &op)) return 0;
    const char *cur = op.s[0].done ? NULL : args_get(&op.s[0].args, "current");
    if (!cur || !*cur) {
        op_free(&op);
        return 0;
    }
    char path[POOL_MAX_PATH + 1];
    pool_cpy(path, sizeof path, cur);
    perr se = { 0 };
    int rc = drain_settle_transfer(op.id, &se);
    op_free(&op);
    if (rc == 0) return 0;
    perr_set(e, PK_UNAVAILABLE,
             "pool member unavailable: a disk of this shared directory is being drained and the move of one file was interrupted; it could not be completed yet (%.400s). It is retried automatically",
             se.msg);
    perr_clear(&se);
    return -1;
}

void drain_settle_all(void)
{
    pool_jr pend;
    if (sys_jr_pending(NULL, &pend) != 0) return;
    for (size_t i = 0; i < pend.n; i++) {
        const pool_op *o = &pend.ops[i];
        const char *cur = drain_is_op(o) && !o->s[0].done ? args_get(&o->s[0].args, "current") : NULL;
        if (!cur || !*cur) continue;
        perr e = { 0 };
        lock();
        if (drain_settle_transfer(o->id, &e) != 0)
            pool_log("WARNING", "drain %s: the file in transfer (\"%s\") could not be settled yet: %s", o->id, cur, e.msg);
        unlock();
        perr_clear(&e);
    }
    jr_free(&pend);
}

/* ---------------- moving ---------------- */

typedef struct drain_ctl {
    int (*cancelled)(void *);
    void *ctx;
    void (*progress)(void *, const pool_op *);
} drain_ctl;

typedef struct drain_state {
    char op[POOL_ID_LEN + 1], pool[POOL_ID_LEN + 1], src[POOL_ID_LEN + 1];
    char **fpath, **fattrs; /* explicit folders of the source and their attribute tuples */
    size_t nf;
    int moved;
    perr file_err;
    int have_file_err;
    const drain_ctl *ctl;
} drain_state;

static void st_note_attrs(drain_state *st, const char *path, const char *tuple)
{
    for (size_t i = 0; i < st->nf; i++)
        if (!strcmp(st->fpath[i], path)) return;
    char **np = realloc(st->fpath, (st->nf + 1) * sizeof *np), **na;
    if (!np) return;
    st->fpath = np;
    if (!(na = realloc(st->fattrs, (st->nf + 1) * sizeof *na))) return;
    st->fattrs = na;
    st->fpath[st->nf] = strdup(path);
    st->fattrs[st->nf] = strdup(tuple);
    if (st->fpath[st->nf] && st->fattrs[st->nf]) st->nf++;
}

static const char *st_attrs(const drain_state *st, const char *path)
{
    for (size_t i = 0; i < st->nf; i++)
        if (!strcmp(st->fpath[i], path)) return st->fattrs[i];
    return "";
}

static void st_free(drain_state *st)
{
    for (size_t i = 0; i < st->nf; i++) {
        free(st->fpath[i]);
        free(st->fattrs[i]);
    }
    free(st->fpath);
    free(st->fattrs);
    perr_clear(&st->file_err);
}

static int create_folder_attrs(const char *dir, const char *path, const char *attrs, perr *e)
{
    pcli_res r;
    const char *args[] = { "folder-create", dir, path, attrs && *attrs ? attrs : NULL, NULL };
    if (core_run(&r, args) != 0 && strcmp(r.code, "exists") != 0) {
        perr_cli(e, &r, "folder-create");
        pcli_free(&r);
        return -1;
    }
    pcli_free(&r);
    return 0;
}

static int folders_fn(pool_op *o, void *arg, perr *e)
{
    char buf[32];
    (void)arg, (void)e;
    if (o->s[0].done) return 0;
    snprintf(buf, sizeof buf, "%lld", args_int(&o->s[0].args, "folders_created") + 1);
    args_set(&o->s[0].args, "folders_created", buf);
    return 0;
}

/* A folder the drained member holds exists on another member afterwards. */
static int carry_folder(const pool_def *p, const pool_member *src, const char *folder, const char *attrs, const char *op_id, perr *e)
{
    pview v;
    pfacts f;
    pplace pl;
    if (view_open(&v, p, NULL, 0, VIEW_LIST, STORES_INSIGHTS, 0, e) != 0) return -1;
    int rc = -1;
    pmem *sm = view_member(&v, src->dir_id);
    if (!sm) {
        rc = 0;
        goto out;
    }
    if (view_facts(&v, sm, folder, 0, NULL, &f, e) != 0) goto out;
    if (f.kind != K_FOLDER) {
        rc = 0;
        goto out;
    }
    for (size_t i = 0; i < v.n; i++) {
        if (&v.m[i] == sm || v.m[i].proof == PF_ERROR) continue;
        if (view_facts(&v, &v.m[i], folder, 0, NULL, &f, e) != 0) goto out;
        if (f.kind != K_NONE) {
            rc = 0; /* another member holds it */
            goto out;
        }
    }
    view_exclude(&v, src->dir_id);
    if (view_place_folder(&v, folder, &pl, e) != 0) {
        if (e->kind == PK_EXISTS) {
            perr_clear(e);
            rc = 0;
        }
        goto out;
    }
    if (create_folder_attrs(pl.member->dir, folder, attrs, e) != 0) {
        size_t l = strlen(e->msg);
        snprintf(e->msg + l, sizeof e->msg - l, " (folder \"%.200s\" on member %d)", folder, pl.member->seq);
        goto out;
    }
    rc = sys_jr_update(op_id, folders_fn, NULL, NULL, e);
out:
    view_close(&v);
    return rc;
}

static int ensure_drain_parent(drain_state *st, const pmem *dest, const char *path, perr *e)
{
    char parent[POOL_MAX_PATH + 1];
    pool_split(path, parent, sizeof parent);
    if (!parent[0]) return 0;
    pfacts f;
    int proven;
    if (probe_one(dest->dir, parent, &f, &proven, NULL, NULL, e) != 0) return -1;
    if (!proven) return perr_set(e, PK_UNAVAILABLE, "pool member unavailable: the destination could not be proven (member %d)", dest->seq);
    if (f.kind == K_FOLDER) return 0;
    if (f.kind == K_FILE) return perr_set(e, PK_CONFLICT, "path conflict: a parent of the path is a file on the destination (member %d)", dest->seq);
    return create_folder_attrs(dest->dir, parent, st_attrs(st, parent), e);
}

static int file_error(perr *e, const char *path, const perr *cause)
{
    perr_set(e, cause ? cause->kind : PK_INTERNAL, "\"%.300s\" could not be moved: %.400s", path, cause ? cause->msg : "");
    if (cause) {
        snprintf(e->code, sizeof e->code, "%s", cause->code);
        e->status = cause->status;
    }
    e->file_error = 1;
    return -1;
}

/* Ends a move that failed before the flip (Go's undoCopy, stricter). The copy on the destination
 * is removed only when the source is proven to still hold exactly the file that was copied (same
 * size and SHA-256 as the listing): otherwise that copy may be the last good one, so it is kept,
 * the transfer stays recorded (hidden, settled later by drain_settle_transfer) and the drain
 * stops. A destination copy that predates this move (have: an earlier run's or an equal file) is
 * never removed, and a removed copy keeps its bin item (no purge). */
static int undo_copy(drain_state *st, const pmem *dest, const char *path, const prow *meta, int have, perr *cause, perr *e)
{
    pfacts df, sf;
    int dproven, sproven;
    prow srow, drow;
    const prow *sgot, *dgot;
    perr pe = { 0 };
    if (probe_one(st->src, path, &sf, &sproven, &sgot, &srow, &pe) != 0 || !sproven ||
        probe_one(dest->dir, path, &df, &dproven, &dgot, &drow, &pe) != 0 || !dproven) {
        perr_clear(&pe);
        perr_move(e, cause);
        e->file_error = 0;
        return -1;
    }
    if (sf.kind != K_FILE || !same_file(sgot, meta)) {
        pool_log("WARNING", "drain %s: \"%s\" no longer has the copied size and SHA-256 on the drained member; the copy on member %d is kept and the transfer stays recorded",
                 st->op, path, dest->seq);
        perr_clear(cause);
        return perr_set(e, PK_UNAVAILABLE,
                        "pool member unavailable: \"%.300s\" changed on the drained member while it was copied; the copy on member %d is kept and settled later",
                        path, dest->seq);
    }
    if (!have && df.kind == K_FILE && remove_copy(dest->dir, path, NULL, 0, &pe) != 0) {
        perr_clear(&pe);
        perr_move(e, cause);
        e->file_error = 0;
        return -1;
    }
    (void)dgot;
    if (set_transfer(st->op, NULL, NULL, NULL, 0, 0, 0, NULL, e) != 0) return -1;
    if (perr_unavailable(cause)) {
        perr_move(e, cause);
        return -1;
    }
    return file_error(e, path, cause);
}

/* Moves one file off the member; the caller holds a->data_mu. */
static int drain_file(drain_state *st, const char *path, const pchild *listed, perr *e)
{
    pool_op op;
    pool_def p;
    pool_member src;
    pview v = { 0 };
    int rc = -1;
    if (drain_gate(st->op, &op, &p, &src, e) != 0) return -1;
    if (op.s[0].done) {
        op_free(&op);
        pool_def_free(&p);
        return perr_set(e, PK_DRAIN_OVER, "the drain is over");
    }
    char folder[POOL_MAX_PATH + 1], group[POOL_MAX_PATH + 1];
    pool_split(path, folder, sizeof folder);
    pool_first_segments(folder, (int)p.group_depth, group, sizeof group);
    if (view_open(&v, &p, NULL, 0, VIEW_LIST, STORES_INSIGHTS, 0, e) != 0) goto out;
    pmem *sm = view_member(&v, src.dir_id);
    pfacts sf;
    if (!sm || sm->proof == PF_ERROR) {
        perr_set(e, PK_MEMBER_FAILED, "pool member failed its proof: the member that is being drained could not be checked (member %d)", src.seq);
        goto out;
    }
    if (view_facts(&v, sm, path, 0, NULL, &sf, e) != 0) goto out;
    if (sm->proof != PF_PROVEN || !sm->online || !sm->writable) {
        perr_set(e, PK_UNAVAILABLE, "pool member unavailable: the disk that is being drained is not available (member %d)", src.seq);
        goto out;
    }
    if (sf.kind != K_FILE || !sf.file) {
        rc = 0; /* deleted or moved away since the listing */
        goto out;
    }
    prow meta = *sf.file;
    meta.path = NULL;
    if (!listed || listed->folder || listed->size != meta.size || strcmp(listed->sha, meta.sha) != 0 || listed->gen != meta.gen) {
        perr_set(e, PK_DRAIN_CHANGED, "the file changed");
        goto out;
    }
    char attrs[96];
    attrs_tuple(listed->attrs, attrs, sizeof attrs);
    /* where it goes: a member that already holds exactly this file (an earlier run's copy) */
    pmem *dest = NULL;
    int have = 0;
    for (size_t i = 0; i < v.n; i++) {
        pmem *o = &v.m[i];
        pfacts of;
        if (o == sm || o->proof == PF_ERROR) continue;
        if (view_facts(&v, o, path, 0, NULL, &of, e) != 0) goto out;
        if (of.kind != K_FILE) continue;
        if (!same_file(of.file, &meta) || !mem_usable(o, &of)) {
            perr cause;
            memset(&cause, 0, sizeof cause);
            perr_set(&cause, PK_CONFLICT, "the path is also a file on member %d, with other content or on a disk that is away", o->seq);
            rc = file_error(e, path, &cause);
            goto out;
        }
        dest = o;
        have = 1;
        break;
    }
    if (!have) {
        pplace pl;
        view_exclude(&v, src.dir_id);
        if (view_place(&v, path, meta.size, NULL, &pl, e) != 0) {
            if (e->kind == PK_NOSPACE || e->kind == PK_CONFLICT) {
                perr cause = *e;
                e->extra = NULL;
                file_error(e, path, &cause);
                perr_clear(&cause);
            }
            goto out;
        }
        dest = pl.member;
    }
    pool_op stored;
    /* a. the intent */
    if (set_transfer(st->op, path, dest->dir, PHASE_COPY, meta.size, meta.gen, 0, &stored, e) != 0) goto out;
    pool_hook("drain_intent", &stored, 0);
    op_free(&stored);
    /* b. copy and verify */
    if (!have) {
        perr ce = { 0 };
        if (ensure_drain_parent(st, dest, path, &ce) != 0 || copy_file(src.dir_id, dest->dir, path, &meta, attrs, &ce) != 0) {
            undo_copy(st, dest, path, &meta, have, &ce, e);
            perr_clear(&ce);
            goto out;
        }
    }
    pool_hook("drain_copied", &op, 0);
    perr ve = { 0 };
    int vrc = pool_fault("drain_verify") ? perr_set(&ve, PK_VERIFY, "injected by OKDISK_POOL_TEST_FAULT (testing only)")
                                         : verify_copy(dest->dir, path, &meta, &ve);
    if (vrc != 0) {
        perr cause;
        memset(&cause, 0, sizeof cause);
        perr_set(&cause, ve.kind, "the copy on member %d did not verify: %.500s", dest->seq, ve.msg);
        snprintf(cause.code, sizeof cause.code, "%s", ve.code);
        cause.status = ve.status;
        perr_clear(&ve);
        undo_copy(st, dest, path, &meta, have, &cause, e);
        goto out;
    }
    pool_hook("drain_verified", &op, 0);
    /* c. the flip */
    if (set_transfer(st->op, path, dest->dir, PHASE_DELETE, meta.size, meta.gen, 1, &stored, e) != 0) goto out;
    pool_hook("drain_flipped", &stored, 0);
    /* d. delete the source */
    if (remove_copy(src.dir_id, path, &stored, 1, e) != 0) {
        op_free(&stored);
        goto out;
    }
    st->moved++;
    pool_hook("drain_moved", &stored, 0);
    /* the transfer is over: the journal names no file any more */
    op_free(&stored);
    if (set_transfer(st->op, NULL, NULL, NULL, 0, 0, 0, &stored, e) != 0) goto out;
    if (st->ctl && st->ctl->progress) st->ctl->progress(st->ctl->ctx, &stored);
    op_free(&stored);
    rc = 0;
out:
    view_close(&v);
    op_free(&op);
    pool_def_free(&p);
    return rc;
}

static int stop_requested(const drain_state *st)
{
    return sys_drain_stopping(st->op) || (st->ctl && st->ctl->cancelled && st->ctl->cancelled(st->ctl->ctx));
}

static int drain_folder(drain_state *st, const char *folder, perr *e)
{
    pview v;
    if (stop_requested(st)) return perr_set(e, PK_STEP_WAITS, "the drain was asked to stop");
    if (view_dir(&v, st->src, VIEW_ROOT, STORES_NONE, 0, e) != 0) return -1;
    pmem *m = &v.m[0];
    if (m->proof == PF_ERROR) {
        perr_set(e, PK_MEMBER_FAILED, "pool member failed its proof: the member could not be listed: %s", m->err);
        view_close(&v);
        return -1;
    }
    pbrowse *b = view_browse(&v, m, folder, e);
    if (!b) {
        view_close(&v);
        return -1;
    }
    if (m->proof != PF_PROVEN || b->status == 2 || (b->status == 0 && !b->proven)) {
        view_close(&v);
        return perr_set(e, PK_UNAVAILABLE, "pool member unavailable: the disk that is being drained is not available");
    }
    if (b->status != 0) {
        view_close(&v);
        return 0; /* the folder is gone meanwhile */
    }
    char path[POOL_MAX_PATH + 2];
    int rc = 0;
    for (size_t i = 0; i < b->n && rc == 0; i++) {
        const pchild *c = &b->c[i];
        snprintf(path, sizeof path, "%s%s%s", folder, folder[0] ? "/" : "", c->name);
        if (c->folder) {
            if (c->explicit_) {
                char t[96];
                attrs_tuple(c->attrs, t, sizeof t);
                st_note_attrs(st, path, t);
            }
            continue;
        }
        if (stop_requested(st)) {
            rc = perr_set(e, PK_STEP_WAITS, "the drain was asked to stop");
            break;
        }
        perr fe = { 0 };
        lock();
        int frc = drain_file(st, path, c, &fe);
        unlock();
        if (frc == 0 || fe.kind == PK_DRAIN_CHANGED) {
            perr_clear(&fe);
            continue;
        }
        if (fe.file_error) {
            pool_log("WARNING", "drain %s: %s", st->op, fe.msg);
            if (!st->have_file_err) {
                st->file_err = fe;
                st->have_file_err = 1;
            } else {
                perr_clear(&fe);
            }
            continue;
        }
        perr_move(e, &fe);
        rc = -1;
    }
    for (size_t i = 0; i < b->n && rc == 0; i++) {
        if (!b->c[i].folder) continue;
        snprintf(path, sizeof path, "%s%s%s", folder, folder[0] ? "/" : "", b->c[i].name);
        rc = drain_folder(st, path, e);
    }
    view_close(&v);
    if (rc || !folder[0]) return rc;
    pool_op op;
    pool_def p;
    pool_member src;
    lock();
    rc = drain_gate(st->op, &op, &p, &src, e);
    if (rc == 0) {
        rc = carry_folder(&p, &src, folder, st_attrs(st, folder), st->op, e);
        op_free(&op);
        pool_def_free(&p);
    }
    unlock();
    return rc;
}

static int carry_all_folders(const pool_def *p, const pool_member *src, const char *op_id, perr *e)
{
    char **queue = NULL, **attrs = NULL;
    size_t qn = 0, qh = 0;
    int rc = 0;
    pview v;
    if (view_dir(&v, src->dir_id, VIEW_ROOT, STORES_NONE, 1, e) != 0) return -1;
    queue = malloc(sizeof *queue);
    attrs = malloc(sizeof *attrs);
    if (!queue || !attrs) {
        free(queue);
        free(attrs);
        view_close(&v);
        return perr_set(e, PK_INTERNAL, "out of memory");
    }
    queue[qn] = strdup("");
    attrs[qn++] = strdup("");
    while (qh < qn && rc == 0) {
        char *folder = queue[qh], *at = attrs[qh];
        qh++;
        pbrowse *b = view_browse(&v, &v.m[0], folder, e);
        if (!b) {
            rc = -1;
        } else if (b->status == 0) {
            for (size_t i = 0; i < b->n; i++) {
                if (!b->c[i].folder) continue;
                char **nq = realloc(queue, (qn + 1) * sizeof *nq), **na;
                if (!nq) break;
                queue = nq;
                if (!(na = realloc(attrs, (qn + 1) * sizeof *na))) break;
                attrs = na;
                char path[POOL_MAX_PATH + 2], t[96] = "";
                snprintf(path, sizeof path, "%s%s%s", folder, folder[0] ? "/" : "", b->c[i].name);
                if (b->c[i].explicit_) attrs_tuple(b->c[i].attrs, t, sizeof t);
                queue[qn] = strdup(path);
                attrs[qn] = strdup(t);
                qn++;
            }
        }
        if (rc == 0 && folder[0]) rc = carry_folder(p, src, folder, at, op_id, e);
    }
    for (size_t i = 0; i < qn; i++) {
        free(queue[i]);
        free(attrs[i]);
    }
    free(queue);
    free(attrs);
    view_close(&v);
    return rc;
}

static int emptied_fn(pool_op *o, void *arg, perr *e)
{
    pool_step *s = &o->s[0];
    (void)arg, (void)e;
    args_set(&s->args, "current", NULL);
    args_set(&s->args, "dest", NULL);
    args_set(&s->args, "phase", NULL);
    args_set(&s->args, "size", NULL);
    args_set(&s->args, "generation", NULL);
    s->done = 1;
    free(s->result);
    s->result = strdup(RES_APPLIED);
    free(s->error_code);
    free(s->error);
    s->error_code = s->error = NULL;
    s->updated = pool_now();
    return 0;
}

/* Under a->data_mu: if the member is empty, record it and remove the member. */
static int drain_finish(const char *op_id, perr *e)
{
    pool_op op;
    pool_def p;
    pool_member src;
    if (drain_gate(op_id, &op, &p, &src, e) != 0) return -1;
    int rc = -1;
    if (!op.s[0].done) {
        long long files, bytes;
        if (drain_settle_transfer(op_id, e) != 0) goto out;
        if (sys_jr_member_owes(p.id, src.dir_id)) {
            perr_set(e, PK_STEP_WAITS, "the step waits: an earlier operation is still pending on the disk that is being drained");
            goto out;
        }
        if (member_usage(src.dir_id, 1, &files, &bytes, NULL, e) != 0) goto out;
        if (files > 0) {
            perr_set(e, PK_DRAIN_MORE, "the member is not empty yet");
            goto out;
        }
        const char *discard = args_get(&op.args, "discard_bin");
        if (!(discard && !strcmp(discard, "1")) && bin_must_be_empty(src.dir_id, src.seq, e) != 0) goto out;
        if (carry_all_folders(&p, &src, op_id, e) != 0) goto out;
        pool_op stored;
        if (sys_jr_update(op_id, emptied_fn, NULL, &stored, e) != 0) goto out;
        pool_log("INFO", "drain %s: member %d of shared directory %s is empty", op_id, src.seq, p.id);
        pool_hook("drain_emptied", &stored, 0);
        op_free(&op);
        op = stored;
    }
    perr runerr = { 0 };
    if (engine_exec_step(&op, 1, &runerr) != 0) {
        perr_move(e, &runerr);
        goto out;
    }
    if (!op.s[1].done) {
        const char *code = op.s[1].error_code ? op.s[1].error_code : "";
        perr_kind k = !strcmp(code, SERR_UNAVAILABLE) ? PK_UNAVAILABLE : !strcmp(code, SERR_POOL_STATE) ? PK_STEP_WAITS : PK_INTERNAL;
        perr_set(e, k, "%s", op.s[1].error ? op.s[1].error : "the member could not be removed");
        goto out;
    }
    rc = 0;
out:
    op_free(&op);
    pool_def_free(&p);
    return rc;
}

/* ---------------- removal of the emptied member (drain_remove) ---------------- */

typedef struct {
    const char *pool, *dir;
} drop_arg;

static int drop_fn(pool_reg *r, void *arg, perr *e)
{
    drop_arg *d = arg;
    pool_def *q = reg_find(r, d->pool);
    (void)e;
    if (!q) return 0;
    for (size_t i = 0; i < q->nm; i++)
        if (!strcmp(q->m[i].dir_id, d->dir)) {
            memmove(&q->m[i], &q->m[i + 1], (q->nm - i - 1) * sizeof *q->m);
            q->nm--;
            break;
        }
    return 0;
}

static int match_dir(const pool_step *s, void *arg) { return !strcmp(s->dir_id, (const char *)arg); }

int pool_drop_member(const char *pool_id, const char *dir, const char *except, perr *e)
{
    pool_def p;
    if (sys_pool(pool_id, &p) == 0) {
        int member = pool_member_by_dir(&p, dir) != NULL;
        pool_def_free(&p);
        drop_arg d = { pool_id, dir };
        if (member && sys_reg_update(drop_fn, &d, e) != 0) {
            size_t l = strlen(e->msg);
            snprintf(e->msg + l, sizeof e->msg - l, " (the member could not be taken out of the registry)");
            return -1;
        }
    }
    pool_jr pend;
    if (sys_jr_pending(pool_id, &pend) != 0) return perr_set(e, PK_INTERNAL, "out of memory");
    int rc = 0;
    for (size_t i = 0; i < pend.n && rc == 0; i++) {
        if (!strcmp(pend.ops[i].id, except)) continue;
        rc = sys_jr_cancel(pend.ops[i].id, RES_MEMBER_GONE, match_dir, (void *)dir, NULL, e);
    }
    jr_free(&pend);
    if (rc == 0) bin_remove_dir(dir); /* the bin groups forget the member's items */
    return rc;
}

int drain_apply_remove(const pool_op *o, const pool_step *s, const char **result, perr *e)
{
    pool_def p;
    if (sys_pool(o->pool, &p) != 0) return perr_set(e, PK_MEMBER_MISSING, "the shared directory is not in the registry");
    int rc = -1;
    if (p.state != PS_LIVE) {
        perr_set(e, PK_STEP_WAITS, "the step waits: the shared directory is not live");
        goto out;
    }
    if (o->ns == 0 || strcmp(o->s[0].action, ACT_DRAIN_MOVE) != 0 || !o->s[0].done || !o->s[0].result ||
        strcmp(o->s[0].result, RES_APPLIED) != 0) {
        perr_set(e, PK_INTERNAL, "the member was not emptied by this entry");
        goto out;
    }
    const pool_member *pm = pool_member_by_dir(&p, s->dir_id);
    int seq = pm ? pm->seq : (int)args_int(&o->args, "seq");
    int binned = pm && pm->trash_id[0];
    pcatalog cat;
    if (catalog_load(&cat, e) != 0) goto out;
    if (!cat.usable) {
        catalog_free(&cat);
        perr_set(e, PK_STEP_WAITS, "the step waits: the catalog is not usable now");
        goto out;
    }
    const char *ct;
    int where = catalog_where(&cat, s->dir_id, &ct);
    char trash[POOL_ID_LEN + 1];
    pool_cpy(trash, sizeof trash, ct);
    catalog_free(&cat);
    if (where == WHERE_LIVE) {
        long long files, bytes;
        if (member_usage(s->dir_id, 1, &files, &bytes, NULL, e) != 0) goto out;
        if (files > 0) {
            perr_set(e, PK_INTERNAL, "the member holds %lld files again; it is not removed", files);
            goto out;
        }
        const char *discard = args_get(&o->args, "discard_bin");
        if (!(discard && !strcmp(discard, "1")) && !binned && bin_must_be_empty(s->dir_id, seq, e) != 0) goto out;
        pcli_res r;
        const char *args[] = { "dir-delete", s->dir_id, NULL };
        if (core_run(&r, args) != 0) {
            perr_cli(e, &r, "dir-delete");
            pcli_free(&r);
            goto out;
        }
        pool_cpy(trash, sizeof trash, pj_gets(r.doc, "trash_id", ""));
        pcli_free(&r);
        pool_hook("drain_binned", o, 1);
    }
    if (where == WHERE_LIVE || where == WHERE_BIN) {
        if (!pool_valid_id(trash)) {
            perr_set(e, PK_INTERNAL, "the bin item of the member directory is not known");
            goto out;
        }
        if (purge_item(trash, e) != 0) goto out;
    }
    pool_hook("drain_purged", o, 1);
    if (pool_drop_member(o->pool, s->dir_id, o->id, e) != 0) goto out;
    pool_log("INFO", "member %d of shared directory \"%s\" (%s) was drained and removed; its store stays registered", seq, p.name, p.id);
    *result = RES_APPLIED;
    rc = 0;
out:
    pool_def_free(&p);
    return rc;
}

/* ---------------- the runner ---------------- */

typedef struct note_arg {
    size_t i;
    const char *code, *msg;
} note_arg;

static int drain_note_fn(pool_op *o, void *arg, perr *e)
{
    note_arg *a = arg;
    if (a->i >= o->ns) return perr_set(e, PK_INTERNAL, "no such step");
    pool_step *s = &o->s[a->i];
    free(s->error_code);
    free(s->error);
    s->error_code = strdup(a->code);
    s->error = strdup(a->msg);
    s->updated = pool_now();
    return 0;
}

/* Records why a drain cannot go on (not for its own internal outcomes). */
static void drain_failed(const char *op_id, size_t step, const perr *err)
{
    pool_op op;
    if (err->kind == PK_DRAIN_OVER || err->kind == PK_DRAIN_CHANGED) return;
    lock(); /* the check and the write belong together: a cancel or a replay may close the step */
    if (sys_jr_get(op_id, &op) != 0) {
        unlock();
        return;
    }
    if (step < op.ns && !op.s[step].done) {
        const char *code = SERR_FAILED;
        if (err->kind == PK_STEP_WAITS) code = SERR_POOL_STATE;
        else if (perr_unavailable(err)) code = SERR_UNAVAILABLE;
        else if (err->kind == PK_NOSPACE || (err->kind == PK_CORE && !strcmp(err->code, "no_space"))) code = "no_space";
        else if (err->kind == PK_MEMBER_MISSING) code = SERR_MEMBER_MISSING;
        if (!strcmp(code, SERR_FAILED) || !strcmp(code, "no_space"))
            pool_log("WARNING", "drain %s cannot go on and is retried: %s", op_id, err->msg);
        const pool_step *s = &op.s[step];
        char clipped[POOL_MAX_STEP_ERROR + 1];
        snprintf(clipped, sizeof clipped, "%.500s", err->msg);
        if (!(s->error_code && !strcmp(s->error_code, code) && s->error && !strcmp(s->error, clipped))) {
            note_arg a = { step, code, clipped };
            perr we = { 0 };
            sys_jr_update(op_id, drain_note_fn, &a, NULL, &we);
            perr_clear(&we);
        }
    }
    op_free(&op);
    unlock();
}

int drain_run(const char *op_id, int (*cancelled)(void *), void *ctx, perr *e)
{
    drain_ctl ctl = { cancelled, ctx, NULL };
    int stalled = 0;
    for (;;) {
        pool_op op;
        if (sys_jr_get(op_id, &op) != 0) return 0;
        if (op_done(&op)) {
            op_free(&op);
            return 0;
        }
        if (!drain_is_op(&op)) {
            op_free(&op);
            return perr_set(e, PK_INTERNAL, "journal entry %s is not a drain", op_id);
        }
        int moving = !op.s[0].done;
        drain_state st;
        memset(&st, 0, sizeof st);
        pool_cpy(st.op, sizeof st.op, op_id);
        pool_cpy(st.pool, sizeof st.pool, op.pool);
        pool_cpy(st.src, sizeof st.src, op.s[0].dir_id);
        st.ctl = &ctl;
        op_free(&op);
        if (moving) {
            pool_op g;
            pool_def p;
            pool_member src;
            lock();
            int rc = drain_gate(op_id, &g, &p, &src, e);
            if (rc == 0) {
                rc = drain_settle_transfer(op_id, e);
                op_free(&g);
                pool_def_free(&p);
            }
            unlock();
            if (rc == 0) rc = drain_folder(&st, "", e);
            if (rc == 0 && st.have_file_err) {
                perr_move(e, &st.file_err);
                rc = -1;
            }
            int moved = st.moved;
            st_free(&st);
            if (rc != 0 && e->kind == PK_DRAIN_OVER) continue;
            if (rc != 0) {
                if (!sys_drain_stopping(op_id) && !(cancelled && cancelled(ctx))) drain_failed(op_id, 0, e);
                return -1;
            }
            if (moved > 0) stalled = 0;
        } else {
            st_free(&st);
        }
        if (sys_drain_stopping(op_id) || (cancelled && cancelled(ctx))) return perr_set(e, PK_STEP_WAITS, "the drain was asked to stop");
        lock();
        int rc = drain_finish(op_id, e);
        unlock();
        if (rc == 0 || e->kind == PK_DRAIN_OVER) continue;
        if (e->kind == PK_DRAIN_MORE) {
            if (++stalled >= 3) {
                perr_set(e, PK_INTERNAL, "the member still holds files that could not be moved");
                drain_failed(op_id, 0, e);
                return -1;
            }
            continue;
        }
        pool_op cur;
        size_t step = 0;
        if (sys_jr_get(op_id, &cur) == 0) {
            if (cur.ns > 0 && cur.s[0].done) step = 1;
            op_free(&cur);
        }
        drain_failed(op_id, step, e);
        return -1;
    }
}

/* ---------------- cancel and status ---------------- */

int drain_cancel(const char *pool_id, pool_op *out, perr *e)
{
    pool_op op;
    memset(out, 0, sizeof *out);
    if (!pending_drain(pool_id, &op))
        return disk_err(e, PK_POOL_STATE, "not_draining", "no disk of this shared directory is being drained");
    if (op.s[0].done) {
        op_free(&op);
        return disk_err(e, PK_POOL_STATE, "drain_finishing",
                        "every file is moved already and the empty member is being removed; there is nothing left to cancel");
    }
    int rc = drain_settle_transfer(op.id, e);
    if (rc == 0) rc = sys_jr_cancel(op.id, RES_CANCELLED, NULL, NULL, out, e);
    if (rc == 0) pool_log("INFO", "drain %s of shared directory %s was cancelled", op.id, pool_id);
    op_free(&op);
    return rc;
}

void drain_status_json(pj_buf *b, const pool_op *op)
{
    const pool_step *mv = &op->s[0], *rm = &op->s[1];
    long long ft = args_int(&op->args, "files_total"), bt = args_int(&op->args, "bytes_total");
    long long fd = args_int(&mv->args, "files_done"), bd = args_int(&mv->args, "bytes_done");
    long long fr = ft - fd < 0 ? 0 : ft - fd, br = bt - bd < 0 ? 0 : bt - bd;
    const char *state, *current = NULL;
    const pool_step *pending = mv;
    long long updated = mv->updated;
    int done = op_done(op);
    if (done && ((mv->result && (!strcmp(mv->result, RES_CANCELLED) || !strcmp(mv->result, RES_MEMBER_GONE))) ||
                 (rm->result && !strcmp(rm->result, RES_CANCELLED)))) {
        state = "cancelled";
    } else if (done) {
        state = "done";
        fr = br = 0;
    } else if (mv->done) {
        state = "removing";
        pending = rm;
        fr = br = 0;
    } else {
        state = "moving";
        current = args_get(&mv->args, "current");
    }
    const char *code = pending->error_code ? pending->error_code : "";
    if (!done && *code) state = (!strcmp(code, SERR_UNAVAILABLE) || !strcmp(code, SERR_POOL_STATE)) ? "waiting" : "stuck";
    if (!done && pending->updated > updated) updated = pending->updated;
    pb_c(b, '{');
    pb_kstr(b, "operation", op->id);
    pb_kint(b, "member", args_int(&op->args, "seq"));
    pb_kstr(b, "state", state);
    pb_kstr(b, "dir", mv->dir_id);
    pb_kint(b, "files_total", ft);
    pb_kint(b, "bytes_total", bt);
    pb_kint(b, "files_done", fd);
    pb_kint(b, "bytes_done", bd);
    pb_kint(b, "files_remaining", fr);
    pb_kint(b, "bytes_remaining", br);
    pb_kint(b, "folders_created", args_int(&mv->args, "folders_created"));
    pb_kint(b, "started", op->created);
    pb_kbool(b, "active", strcmp(state, "done") && strcmp(state, "cancelled") && sys_drain_running(op->id));
    pb_kbool(b, "can_cancel", !strcmp(state, "moving") || !strcmp(state, "waiting") || !strcmp(state, "stuck"));
    if (current && *current) pb_kstr(b, "current", current);
    if (!done && pending->error && *pending->error) {
        pb_kstr(b, "error", pending->error);
        pb_kstr(b, "error_code", code);
    }
    if (updated) pb_kint(b, "updated", updated);
    if (op->finished) pb_kint(b, "finished", op->finished);
    const char *store = args_get(&op->args, "store");
    if (store && *store) pb_kstr(b, "store", store);
    pb_c(b, '}');
}

/* ---------------- jobs ---------------- */

typedef struct job_arg {
    char op[POOL_ID_LEN + 1];
    ok_job *job;
    int released;
} job_arg;

static int job_cancelled(void *ctx)
{
    job_arg *a = ctx;
    return a->job && ok_job_cancelled(a->job);
}

/* One run of a drain. A drain that cannot go on now (a store away, a file that fits nowhere)
 * ends the job; the reconciler's timer submits it again (every OKDISK_POOL_RECONCILE_SECONDS),
 * so a waiting drain never holds a job worker. */
static int drain_job(ok_job *job, void *arg)
{
    job_arg *a = arg;
    perr e = { 0 };
    pool_op op;
    a->job = job;
    if (sys_jr_get(a->op, &op) == 0) {
        ok_job_progress(job, (unsigned)args_int(&op.s[0].args, "files_done"), (unsigned)args_int(&op.args, "files_total"),
                        "draining a disk of a shared directory");
        op_free(&op);
    }
    if (drain_run(a->op, job_cancelled, a, &e) != 0) pool_log("WARNING", "drain %s: %s (retried by the reconciler)", a->op, e.msg);
    perr_clear(&e);
    a->released = 1;
    sys_drain_release(a->op);
    return 0;
}

/* Also called instead of the job when a queued job is cancelled: the claim must not outlive it. */
static void job_destroy(void *arg)
{
    job_arg *a = arg;
    if (!a->released) sys_drain_release(a->op);
    free(a);
}

void drain_launch(const char *op_id)
{
    if (!S.a || !S.a->jobs) {
        pool_log("WARNING", "drain %s cannot run: the app has no job runner; it stays pending", op_id);
        return;
    }
    if (!sys_drain_claim(op_id)) return;
    job_arg *a = calloc(1, sizeof *a);
    if (!a) {
        sys_drain_release(op_id);
        return;
    }
    pool_cpy(a->op, sizeof a->op, op_id);
    long long id = ok_jobs_submit(S.a->jobs, "pool-drain", drain_job, a, job_destroy);
    if (id <= 0) {
        free(a);
        sys_drain_release(op_id);
        pool_log("WARNING", "drain %s could not be submitted as a job; it stays pending", op_id);
    }
}

void drain_launch_pending(void)
{
    pool_jr pend;
    if (sys_jr_pending(NULL, &pend) != 0) return;
    for (size_t i = 0; i < pend.n; i++)
        if (drain_is_op(&pend.ops[i])) drain_launch(pend.ops[i].id);
    jr_free(&pend);
}
