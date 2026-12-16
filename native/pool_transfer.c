/* pool_transfer.c - verified move and copy between a shared directory and a plain directory, or
 * between two shared directories (pool.Transfer of linux/pool/promote.go as handleTransfer of
 * linux/server/pool_promote.go runs it; the route is files.c's, see pool_transfer.h).
 *
 * One file is one unit of three steps, in this order, each through the app's okdiskctl:
 *   1. copy: the core's verified `get` of the source into RUN/pool (only from a proven current
 *      store, re-hashed here and compared with the core's digest and the size and SHA-256 the
 *      listing gave), then the core's absent-only create (`create-with-attrs` carrying the
 *      modification time, or `put-if-absent`) or, for "overwrite", `put` on the member placement
 *      chooses (view_place: the holder of an existing file, else stem / group / spread, room and
 *      reserve, the one-path-one-member rule) or on the plain directory. The core's stored size
 *      and SHA-256 must be the source's.
 *   2. verify (move only): the destination is read back whole the same way and compared again.
 *   3. delete (move only): a fresh look that the source is still the copied file (same holder,
 *      content and generation, its store usable), then the core's `delete` into the bin.
 * Nothing is deleted before step 2 succeeded, so a daemon killed anywhere leaves the file at the
 * source, at the destination, or at both, never nowhere. There is no journal of its own, as in Go:
 * a retry finishes cleanly because a destination file with the same content counts as
 * transferred (verified, then the source is deleted). A folder merges into a folder, a file never
 * replaces a folder and the reverse, nothing at the destination is removed; a folder's files are
 * transferred one by one, parents first, with Go's skip/stop rules, the result lists what failed
 * and what was not tried. After a complete folder move the emptied source folder is removed:
 * in a pool by one journalled folder_delete (engine_delete_folder) after every member was looked
 * at alone (a member still holding a file below it keeps it), in a plain directory by one
 * `rmdir` per folder, children first.
 *
 * Pools take part only when live and with every member out of the bin; the write gate
 * (engine_write_gate: pending journal steps replayed, blocking steps refused, an interrupted
 * drain settled) runs for the destination pool and for the source pool of a move. Reads go
 * through the hide filters of the journal, so a path a pending operation hides is neither copied
 * nor counted. A source or destination on a store that is not available is refused (503
 * replica_unavailable) before anything is written; a folder needs every member holding part of
 * it. Member directory ids never leave this file: answers name the pool.
 *
 * Crash-test hooks (OKDISK_POOL_TEST_PAUSE / _HOLD, pool_state.c): promote_after_copy,
 * promote_after_verify, promote_after_delete (Go's TransferPoints). Test faults
 * (OKDISK_POOL_TEST_FAULT): promote_copy (the copy fails before its commit), promote_verify (the
 * read-back does not match), promote_delete (the source delete fails).
 * Not ported: the "503 cancelled" answer of a client that went away (a run always finishes). */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif

#if defined(NATIVE_HAVE_POOL) && defined(NATIVE_HAVE_FILES)

#include "pool_transfer.h"
#include "pool_int.h"

#include <ctype.h>
#include <errno.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

pthread_mutex_t ptx_order_mu = PTHREAD_MUTEX_INITIALIZER;

#define LIST_LIMIT 200   /* transferListLimit */
#define MAX_NODES 65536  /* pool.DefaultTransferNodes */
#define MAX_DEPTH 256    /* maxTransferDepth */
#define PATHB (POOL_MAX_PATH + 2)

#define RESTORING                                                                                                    \
    "pool member unavailable: a disk of this shared directory has not been restored from the bin yet; until then " \
    "the shared directory is read-only and incomplete"
#define PART_AWAY                                                                                                     \
    "pool member unavailable: part of the folder is on a store that is not available; a folder is transferred only " \
    "when every disk holding part of it is there"

typedef struct pside {
    int pool;
    pool_def p;
    char dir[POOL_ID_LEN + 1]; /* plain directory */
} pside;

typedef struct meta {
    long long size, gen, mtime_ns;
    int has_mtime;
    char sha[65];
} meta;

typedef struct fail {
    char *path, *to, code[64], msg[800];
} fail;

typedef struct ptx {
    app *a;
    pside src, dst;
    const char *src_id, *dst_id, *from, *to;
    int move, overwrite;
    /* TransferResult */
    int has_res, folder, dest_existed, source_removed;
    long long files, copied, bytes, already, deleted, folders_created;
    char *source_left;
    fail *failed;
    size_t nfailed, failed_count;
    char **remaining;
    size_t nremaining, remaining_count;
} ptx;

/* ---------------- errors ---------------- */

/* A PlaceError: msg is "<kind text>: <detail>", with " (member N)" for a member of a pool. */
__attribute__((format(printf, 4, 5))) static int perr_at(perr *e, perr_kind kind, const pmem *m, const char *fmt, ...)
{
    char d[700];
    va_list ap;
    va_start(ap, fmt);
    vsnprintf(d, sizeof d, fmt, ap);
    va_end(ap);
    perr_set(e, kind, "%s", d);
    if (m && m->seq) {
        size_t l = strlen(e->msg);
        snprintf(e->msg + l, sizeof e->msg - l, " (member %d)", m->seq);
        e->seq = m->seq;
        pool_cpy(e->dir, sizeof e->dir, m->dir);
    }
    return -1;
}

__attribute__((format(printf, 2, 3))) static int too_large(perr *e, const char *fmt, ...)
{
    char d[600];
    va_list ap;
    va_start(ap, fmt);
    vsnprintf(d, sizeof d, fmt, ap);
    va_end(ap);
    perr_set(e, PK_CORE, "too large: %s", d);
    e->status = 413;
    e->retry = 0;
    pool_cpy(e->code, sizeof e->code, "too_large");
    pool_cpy(e->clash, sizeof e->clash, "too_large"); /* a PlaceError of kind ErrTooLarge */
    return -1;
}

static int plain_err(perr *e, int status, const char *code, const char *msg)
{
    perr_set(e, PK_CORE, "%s", msg);
    e->status = status;
    e->retry = status == 503;
    pool_cpy(e->code, sizeof e->code, code);
    return -1;
}

/* pool.skippable: the failure is about one path only. */
static int skippable(const perr *e)
{
    return e->kind == PK_EXISTS || e->kind == PK_IS_FOLDER || e->kind == PK_NOT_DIRECTORY || e->kind == PK_CONFLICT ||
           (e->kind == PK_CORE && !strcmp(e->clash, "too_large"));
}

/* One okdiskctl command; on failure e is the core's error. */
static int cli(pcli_res *r, perr *e, const char *const args[])
{
    if (core_run(r, args) == 0) return 0;
    perr_cli(e, r, "");
    return -1;
}

/* ---------------- sides ---------------- */

/* A view of what a side holds: the active members of a pool (with store facts for writes and
 * placement, hide filters applied), or the plain directory as the single holder (seq 0, raw). */
static int side_open(pside *s, pview *v, perr *e)
{
    if (s->pool) return view_open(v, &s->p, NULL, 0, VIEW_LIST, STORES_INSIGHTS, 0, e);
    const char *d[1] = { s->dir };
    if (view_open_dirs(v, d, 1, VIEW_LIST, STORES_NONE, 1, e) != 0) return -1;
    if (v->n == 1 && v->m[0].proof == PF_ERROR && !strcmp(v->m[0].err, "not_found")) {
        view_close(v);
        return perr_set(e, PK_NOT_FOUND, "not found: directory not found");
    }
    return 0;
}

/* locate: what the side holds at path ("" = its root). The view stays open (caller closes). */
static int side_locate(pside *s, const char *path, pview *v, plocated *loc, perr *e)
{
    if (side_open(s, v, e) != 0) return -1;
    if (view_locate(v, path, loc, e) != 0) {
        view_close(v);
        return -1;
    }
    return 0;
}

/* Facts.Usable for a pool member (proven, store online and writable, path not held by the
 * journal); Facts.CanServe (proven) for the plain directory. */
static int holder_usable(pside *s, pview *v, pmem *m, const char *path, perr *e, int *ok)
{
    *ok = 0;
    if (!s->pool) {
        *ok = m->proof == PF_PROVEN;
        return 0;
    }
    pfacts f;
    if (view_facts(v, m, path, 0, NULL, &f, e) != 0) return -1;
    *ok = mem_usable(m, &f);
    return 0;
}

/* fileAtAncestor: a member holding a file above path. */
static int file_at_ancestor(pview *v, const char *path, pmem **out, perr *e)
{
    *out = NULL;
    for (size_t i = 0; i < v->n; i++) {
        pfacts f;
        if (view_facts(v, &v->m[i], path, 0, NULL, &f, e) != 0) return -1;
        if (f.file_at_ancestor) {
            *out = &v->m[i];
            return 0;
        }
    }
    return 0;
}

/* 1 when member m's listing holds a file at or below folder ("" = anywhere). */
static int rows_below(const pmem *m, const char *folder)
{
    size_t fl = strlen(folder);
    for (size_t i = 0; i < m->nfiles; i++) {
        const char *p = m->files[i].path;
        if (!fl || !strcmp(p, folder) || (!strncmp(p, folder, fl) && p[fl] == '/')) return 1;
    }
    return 0;
}

/* plainReady: a plain directory's proof is certain and, for a write, the core's preflight passes. */
static int plain_ready(pside *s, int write, perr *e)
{
    if (s->pool) return 0;
    pview v;
    plocated loc;
    if (side_locate(s, "", &v, &loc, e) != 0) return -1;
    int unproven = v.m[0].proof != PF_PROVEN;
    view_close(&v);
    if (unproven)
        return perr_set(e, PK_UNAVAILABLE, "pool member unavailable: the directory cannot be proven now (a store is not available)");
    if (!write) return 0;
    pcli_res r;
    const char *args[] = { "preflight", s->dir, NULL };
    int rc = cli(&r, e, args);
    pcli_free(&r);
    return rc;
}

/* destParent: the parent folder of the destination exists. */
static int dest_parent(ptx *t, const char *to, perr *e)
{
    char parent[PATHB];
    pool_split(to, parent, sizeof parent);
    if (!parent[0]) return 0;
    pview v;
    plocated loc;
    pmem *anc;
    if (side_locate(&t->dst, parent, &v, &loc, e) != 0) return -1;
    int rc = 0;
    if (loc.kind == K_FOLDER) rc = 0;
    else if (loc.kind == K_FILE) rc = perr_at(e, PK_CONFLICT, loc.member, "path conflict: a parent of the destination is a file");
    else if (file_at_ancestor(&v, parent, &anc, e) != 0) rc = -1;
    else if (anc) rc = perr_at(e, PK_CONFLICT, anc, "path conflict: a parent of the destination is a file");
    else rc = perr_set(e, PK_NOT_FOUND, "not found: parent folder does not exist");
    view_close(&v);
    return rc;
}

/* ---------------- reading and writing files ---------------- */

static void lower_sha(char out[65], const char *s)
{
    out[0] = '\0';
    if (!s || strlen(s) != 64) return;
    for (int i = 0; i < 65; i++) out[i] = (char)tolower((unsigned char)s[i]);
}

static int same_content(const meta *a, const meta *b)
{
    return a->sha[0] && !strcmp(a->sha, b->sha) && a->size == b->size;
}

/* The core's verified read of a whole file into a new file of RUN/pool, re-hashed here. *core is
 * what the core reports (with the modification time), *got the bytes read. The caller unlinks
 * staged (also on failure). */
static int read_file(const char *dir, const char *path, char *staged, size_t cap, meta *core, meta *got, perr *e)
{
    char id[POOL_ID_LEN + 1];
    memset(core, 0, sizeof *core);
    memset(got, 0, sizeof *got);
    staged[0] = '\0';
    if (pool_new_id(id) != 0 || snprintf(staged, cap, "%s/xfer-%s", S.tmp, id) >= (int)cap) {
        staged[0] = '\0';
        return plain_err(e, 500, "io_error", "could not stage the copy");
    }
    pcli_res r;
    const char *args[] = { "get", dir, path, staged, NULL };
    if (cli(&r, e, args) != 0) {
        pcli_free(&r);
        return -1;
    }
    int proven = pj_getb(r.doc, "index_verified") && pj_getb(r.doc, "head_proven") && !pj_getb(r.doc, "latest_unknown");
    lower_sha(core->sha, pj_gets(r.doc, "sha256", NULL));
    core->size = pj_geti(r.doc, "size", -1);
    core->gen = pj_geti(r.doc, "generation", 0);
    const pj_val *mt = pj_get(pj_get(r.doc, "attrs"), "mtime");
    long long sec = pj_geti(mt, "seconds", -1), ns = pj_geti(mt, "nanoseconds", -1);
    if (mt && sec >= 0 && ns >= 0 && ns < 1000000000LL && sec < 4294967296LL) {
        core->has_mtime = 1;
        core->mtime_ns = sec * 1000000000LL + ns;
    }
    pcli_free(&r);
    if (!proven) return perr_set(e, PK_UNAVAILABLE, "pool member unavailable: the file could not be read from a store proven current");
    int fd = open(staged, O_RDONLY | O_NOFOLLOW | O_CLOEXEC);
    struct stat st;
    int bad = fd < 0 || fstat(fd, &st) != 0 || !S_ISREG(st.st_mode) || pool_sha256_fd(fd, got->sha, &got->size) != 0;
    if (fd >= 0) close(fd);
    if (bad) return perr_set(e, PK_VERIFY, "verification failed: the core produced no readable copy");
    if (!core->sha[0] || !same_content(got, core)) return perr_set(e, PK_VERIFY, "verification failed: the bytes read do not match the core's digest");
    return 0;
}

static void unstage(char *staged)
{
    if (staged[0]) unlink(staged);
    staged[0] = '\0';
}

/* TransferIO.CopyFile: src -> dst, refused unless the bytes read are want. */
static int copy_file(ptx *t, const char *sdir, const char *from, const char *ddir, const char *to, const meta *want, int create_only,
                     meta *got, perr *e)
{
    long long limit = files_transfer_limit(t->a);
    if (want->size < 0 || want->size > limit) return too_large(e, "the file is larger than the transfer limit of %lld bytes", limit);
    int st = 0;
    char code[64], msg[400];
    if (files_transfer_acquire(t->a, want->size, &st, code, sizeof code, msg, sizeof msg) != 0) return plain_err(e, st, code, msg);
    char staged[POOL_PATHBUF + 64] = "", attrs[64] = "";
    meta core, read;
    pcli_res r = { 0 };
    int rc = -1;
    if (!sys_staging_room(want->size)) {
        plain_err(e, 507, "staging_limit", "no staging room for the copy");
        goto out;
    }
    if (pool_fault("promote_copy")) {
        plain_err(e, 500, "io_error", "the copy failed (injected by OKDISK_POOL_TEST_FAULT, testing only)");
        goto out;
    }
    if (read_file(sdir, from, staged, sizeof staged, &core, &read, e) != 0) goto out;
    if (!same_content(&read, want) || !same_content(&core, want)) {
        perr_set(e, PK_CONFLICT, "path conflict: the source changed while it was read");
        goto out;
    }
    /* The modification time travels with the file: in the same commit for a new file, in a second
     * one, guarded by the generation of the first, when a file is replaced. */
    if (core.has_mtime) snprintf(attrs, sizeof attrs, "-1:-1:%lld", core.mtime_ns);
    const char *cmd = create_only ? (attrs[0] ? "create-with-attrs" : "put-if-absent") : "put";
    const char *args[] = { cmd, ddir, to, staged, create_only && attrs[0] ? attrs : NULL, NULL };
    if (cli(&r, e, args) != 0) goto out;
    memset(got, 0, sizeof *got);
    lower_sha(got->sha, pj_gets(r.doc, "sha256", NULL));
    got->size = pj_geti(r.doc, "size", -1);
    got->gen = pj_geti(r.doc, "generation", 0);
    if (!create_only && attrs[0] && got->gen > 0) {
        char gs[24];
        snprintf(gs, sizeof gs, "%lld", got->gen);
        pcli_res s;
        const char *sargs[] = { "setattrs", ddir, to, "file", attrs, gs, NULL };
        if (core_run(&s, sargs) != 0)
            pool_log("WARNING", "transfer: the modification time of a replaced file was not carried over: %s", s.msg);
        pcli_free(&s);
    }
    rc = 0;
out:
    pcli_free(&r);
    unstage(staged);
    files_transfer_release(t->a, want->size);
    return rc;
}

/* TransferIO.VerifyFile: the bytes the core reads back now. */
static int verify_file(ptx *t, const char *ddir, const char *to, long long size, meta *got, perr *e)
{
    int st = 0;
    char code[64], msg[400];
    if (files_transfer_acquire(t->a, size, &st, code, sizeof code, msg, sizeof msg) != 0) return plain_err(e, st, code, msg);
    char staged[POOL_PATHBUF + 64];
    meta core;
    int rc = read_file(ddir, to, staged, sizeof staged, &core, got, e);
    unstage(staged);
    files_transfer_release(t->a, size);
    if (rc == 0 && pool_fault("promote_verify")) memset(got->sha, '0', 64); /* testing only */
    return rc;
}

/* target: the core directory that takes a new or replaced file at the destination. */
static int target(ptx *t, pview *dv, const char *to, long long size, int existing, char ddir[POOL_ID_LEN + 1], int *create_only,
                  perr *e)
{
    if (!t->dst.pool) {
        pool_cpy(ddir, POOL_ID_LEN + 1, t->dst.dir);
        *create_only = !existing;
        return 0;
    }
    pplace pl;
    if (view_place(dv, to, size, NULL, &pl, e) != 0) return -1;
    pool_cpy(ddir, POOL_ID_LEN + 1, pl.member->dir);
    if (pl.existing) {
        *create_only = 0;
        return 0;
    }
    *create_only = 1;
    /* UploadParent: the parent must be a folder of the pool; on another member only, it is
     * created on the chosen one first (folders merge across members). */
    char parent[PATHB];
    pool_split(to, parent, sizeof parent);
    if (!parent[0]) return 0;
    int in_pool = 0, on_member = 0;
    for (size_t i = 0; i < dv->n; i++) {
        pfacts f;
        if (view_facts(dv, &dv->m[i], parent, 0, NULL, &f, e) != 0) return -1;
        if (f.kind != K_FOLDER) continue;
        in_pool = 1;
        if (&dv->m[i] == pl.member) on_member = 1;
    }
    if (!in_pool) return perr_set(e, PK_NOT_FOUND, "not found: parent folder does not exist");
    if (on_member) return 0;
    pcli_res r;
    const char *args[] = { "folder-create", ddir, parent, NULL };
    int rc = 0;
    if (core_run(&r, args) != 0 && strcmp(r.code, "exists") != 0) rc = perr_cli(e, &r, "");
    pcli_free(&r);
    return rc;
}

/* sourceStill: right before the delete, the source is still the file that was copied, on the
 * same holder, and that holder can take the commit. */
static int source_still(ptx *t, const char *from, const char *sdir, const meta *m, perr *e)
{
    pview v;
    plocated loc;
    if (side_locate(&t->src, from, &v, &loc, e) != 0) return -1;
    int rc = 0, ok = 0;
    meta now = { 0 };
    if (loc.kind == K_FILE && loc.file) {
        lower_sha(now.sha, loc.file->sha);
        now.size = loc.file->size;
        now.gen = loc.file->gen;
    }
    if (loc.kind != K_FILE || !loc.file || strcmp(loc.member->dir, sdir) != 0 || !same_content(&now, m) || now.gen != m->gen)
        rc = perr_set(e, PK_CONFLICT, "path conflict: the source changed while it was transferred; it was left as it is");
    else if (holder_usable(&t->src, &v, loc.member, from, e, &ok) != 0)
        rc = -1;
    else if (!ok)
        rc = perr_at(e, PK_UNAVAILABLE, loc.member, "pool member unavailable: the source is on a store that is not available for writing");
    view_close(&v);
    return rc;
}

/* transferFile: copy, verify, delete. *existed: something was at the destination. */
static int transfer_file(ptx *t, const char *from, const char *to, const char *sdir, const meta *m, int *existed, perr *e)
{
    *existed = 0;
    pview dv;
    plocated dl;
    pmem *anc;
    char ddir[POOL_ID_LEN + 1] = "";
    int already = 0, create_only = 0;
    if (side_locate(&t->dst, to, &dv, &dl, e) != 0) return -1;
    if (file_at_ancestor(&dv, to, &anc, e) != 0) goto fail;
    if (anc) {
        perr_at(e, PK_CONFLICT, anc, "path conflict: a parent of the destination is a file");
        goto fail;
    }
    if (dl.kind == K_FOLDER) {
        *existed = 1;
        perr_at(e, PK_IS_FOLDER, dl.member, "path is a folder: a folder exists at the destination; a file never replaces a folder");
        goto fail;
    }
    if (dl.kind == K_FILE) {
        *existed = 1;
        if (!dl.available) {
            perr_at(e, PK_UNAVAILABLE, dl.member, "pool member unavailable: the destination exists on a store that is not available");
            goto fail;
        }
        meta d = { 0 };
        if (dl.file) {
            lower_sha(d.sha, dl.file->sha);
            d.size = dl.file->size;
        }
        if (same_content(&d, m)) {
            already = 1;
            pool_cpy(ddir, sizeof ddir, dl.member->dir);
        } else if (!t->overwrite) {
            perr_at(e, PK_EXISTS, dl.member, "path exists: a file with other content exists at the destination");
            goto fail;
        }
    }
    /* 1. Copy, unless the destination already holds these bytes. */
    if (!already && target(t, &dv, to, m->size, *existed, ddir, &create_only, e) != 0) goto fail;
    view_close(&dv);
    if (already) {
        t->already++;
    } else {
        meta got;
        if (copy_file(t, sdir, from, ddir, to, m, create_only, &got, e) != 0) return -1;
        if (!same_content(&got, m))
            return perr_set(e, PK_VERIFY, "verification failed: the destination did not store the bytes of the source; the source was left as it is");
        t->copied++;
        t->bytes += m->size;
    }
    pool_hook("promote_after_copy", NULL, 0);
    if (!t->move) return 0;
    /* 2. Verify: read the destination back in full. */
    meta back;
    if (verify_file(t, ddir, to, m->size, &back, e) != 0) return -1;
    if (!same_content(&back, m))
        return perr_set(e, PK_VERIFY, "verification failed: the destination does not read back as the source; the source was left as it is");
    pool_hook("promote_after_verify", NULL, 0);
    /* 3. Delete the source, if it is still the file that was copied. */
    if (source_still(t, from, sdir, m, e) != 0) return -1;
    if (pool_fault("promote_delete")) return plain_err(e, 500, "io_error", "the delete failed (injected by OKDISK_POOL_TEST_FAULT, testing only)");
    pcli_res r;
    const char *args[] = { "delete", sdir, from, NULL };
    int rc = cli(&r, e, args);
    pcli_free(&r);
    if (rc != 0) return -1;
    t->deleted++;
    pool_hook("promote_after_delete", NULL, 0);
    return 0;
fail:
    view_close(&dv);
    return -1;
}

/* ---------------- the result ---------------- */

static void t_fail(ptx *t, const char *from, const char *to, const perr *e)
{
    t->failed_count++;
    if (t->nfailed == LIST_LIMIT) return;
    fail *n = realloc(t->failed, (t->nfailed + 1) * sizeof *n);
    if (!n) return;
    t->failed = n;
    fail *f = &n[t->nfailed];
    f->path = strdup(from);
    f->to = strdup(to);
    if (!f->path || !f->to) {
        free(f->path);
        free(f->to);
        return;
    }
    pool_cpy(f->code, sizeof f->code, e->code);
    pool_cpy(f->msg, sizeof f->msg, e->msg);
    t->nfailed++;
}

static void t_remaining(ptx *t, const char *from)
{
    if (t->remaining_count++ >= LIST_LIMIT) return;
    char **n = realloc(t->remaining, (t->nremaining + 1) * sizeof *n);
    if (!n) return;
    t->remaining = n;
    if ((n[t->nremaining] = strdup(from))) t->nremaining++;
}

/* transferView, with its keys in Go's order (a map: sorted). */
static void t_view(const ptx *t, pj_buf *b)
{
    pb_c(b, '{');
    pb_kint(b, "already_present", t->already);
    pb_kint(b, "bytes_copied", t->bytes);
    pb_kbool(b, "complete", !t->failed_count && !t->remaining_count);
    pb_kint(b, "copied", t->copied);
    pb_kbool(b, "dest_existed", t->dest_existed);
    if (t->failed_count) {
        pb_key(b, "failed");
        pb_c(b, '[');
        for (size_t i = 0; i < t->nfailed; i++) {
            pb_sep(b);
            pb_c(b, '{');
            pb_kstr(b, "error", t->failed[i].code);
            pb_kstr(b, "message", t->failed[i].msg);
            pb_kstr(b, "new_path", t->failed[i].to);
            pb_kstr(b, "path", t->failed[i].path);
            pb_c(b, '}');
        }
        pb_c(b, ']');
        pb_kint(b, "failed_count", (long long)t->failed_count);
    }
    pb_kint(b, "files", t->files);
    pb_kint(b, "folders_created", t->folders_created);
    pb_kstr(b, "id", t->src_id);
    pb_kstr(b, "kind", t->folder ? "folder" : "file");
    pb_kstr(b, "new_path", t->to);
    pb_kstr(b, "operation", t->move ? "move" : "copy");
    pb_kstr(b, "path", t->from);
    if (t->remaining_count) {
        pb_key(b, "remaining");
        pb_c(b, '[');
        for (size_t i = 0; i < t->nremaining; i++) {
            pb_sep(b);
            pb_str(b, t->remaining[i]);
        }
        pb_c(b, ']');
        pb_kint(b, "remaining_count", (long long)t->remaining_count);
    }
    pb_kint(b, "source_deleted", t->deleted);
    if (t->folder && t->move) {
        if (t->source_left) pb_kstr(b, "source_left", t->source_left);
        pb_kbool(b, "source_removed", t->source_removed);
    }
    pb_kstr(b, "to_dir", t->dst_id);
    pb_c(b, '}');
}

/* ---------------- one file ---------------- */

static int run_file(ptx *t, pview *sv, plocated *src, perr *e)
{
    if (!src->available)
        return perr_at(e, PK_UNAVAILABLE, src->member, "pool member unavailable: the file is on a store that is not available now");
    if (t->move && t->src.pool) {
        int ok;
        if (holder_usable(&t->src, sv, src->member, t->from, e, &ok) != 0) return -1;
        if (!ok)
            return perr_at(e, PK_UNAVAILABLE, src->member, "pool member unavailable: the file is on a store that is not available for writing");
    }
    meta m = { 0 };
    char sdir[POOL_ID_LEN + 1];
    pool_cpy(sdir, sizeof sdir, src->member->dir);
    if (src->file) {
        lower_sha(m.sha, src->file->sha);
        m.size = src->file->size;
        m.gen = src->file->gen;
    }
    if (!m.sha[0]) return perr_at(e, PK_MEMBER_FAILED, src->member, "pool member failed its proof: a file without its index row");
    if (plain_ready(&t->src, t->move, e) != 0 || plain_ready(&t->dst, 1, e) != 0 || dest_parent(t, t->to, e) != 0) return -1;
    t->has_res = 1;
    t->folder = 0;
    t->files = 1;
    if (transfer_file(t, t->from, t->to, sdir, &m, &t->dest_existed, e) != 0) {
        t_fail(t, t->from, t->to, e);
        return -1;
    }
    return 0;
}

/* ---------------- folders ---------------- */

typedef struct node {
    char *rel;
    int folder, depth;
    char dir[POOL_ID_LEN + 1];
    meta m;
} node;

static void nodes_free(node *n, size_t c)
{
    for (size_t i = 0; i < c; i++) free(n[i].rel);
    free(n);
}

static void join(char *out, size_t cap, const char *a, const char *b)
{
    if (!*b) snprintf(out, cap, "%s", a);
    else if (!*a) snprintf(out, cap, "%s", b);
    else snprintf(out, cap, "%s/%s", a, b);
}

/* Go linux/pool/listing.go: folders first, then by name (same parent -> same order as rel). */
static int node_cmp(const void *a, const void *b)
{
    const node *na = a, *nb = b;
    if (na->folder != nb->folder) return na->folder ? -1 : 1;
    return strcmp(na->rel, nb->rel);
}

/* walk: the tree below t->from, parents before children, from the merged listings of every
 * member (hide filters applied). Anything on a member that cannot serve it now refuses the walk. */
static int walk(ptx *t, pview *v, node **out, size_t *count, perr *e)
{
    size_t n = 1, cap = 64;
    node *nodes = calloc(cap, sizeof *nodes);
    if (!nodes || !(nodes[0].rel = strdup(""))) {
        free(nodes);
        return perr_set(e, PK_INTERNAL, "out of memory");
    }
    nodes[0].folder = 1;
    for (size_t i = 0; i < n; i++) {
        if (!nodes[i].folder) continue;
        if (nodes[i].depth >= MAX_DEPTH) {
            nodes_free(nodes, n);
            return too_large(e, "the folder is nested too deeply");
        }
        char folder[PATHB * 2];
        join(folder, sizeof folder, t->from, nodes[i].rel);
        size_t first = n; /* this folder's children are nodes[first..n) */
        int seen_folder = 0;
        for (size_t k = 0; k < v->n; k++) {
            pmem *m = &v->m[k];
            if (m->proof == PF_ERROR) {
                nodes_free(nodes, n);
                return perr_at(e, PK_MEMBER_FAILED, m, "pool member failed its proof: %s%s%s", m->err[0] ? m->err : "error",
                               m->errmsg[0] ? ": " : "", m->errmsg);
            }
            pbrowse *b = view_browse(v, m, folder, e);
            if (!b) {
                nodes_free(nodes, n);
                return -1;
            }
            if (b->status == 2) { /* the member cannot be listed now */
                if (!m->listed || rows_below(m, folder)) {
                    nodes_free(nodes, n);
                    return perr_at(e, PK_UNAVAILABLE, m, PART_AWAY);
                }
                continue;
            }
            if (b->status == 3) { /* a file where the folder was */
                nodes_free(nodes, n);
                return perr_set(e, PK_CONFLICT, "path conflict: the source changed while it was read");
            }
            if (b->status != 0) continue;
            seen_folder = 1;
            for (size_t c = 0; c < b->n; c++) {
                const pchild *ch = &b->c[c];
                char rel[PATHB * 2];
                join(rel, sizeof rel, nodes[i].rel, ch->name);
                size_t j;
                for (j = first; j < n; j++)
                    if (!strcmp(nodes[j].rel, rel)) break;
                if (j < n) {
                    if (nodes[j].folder != ch->folder) {
                        nodes_free(nodes, n);
                        return perr_at(e, PK_MEMBER_FAILED, m,
                                       "pool member failed its proof: a path is a file on one disk and a folder on another; "
                                       "run Check shared directories");
                    }
                    if (!ch->folder || m->proof == PF_PROVEN) continue;
                    /* a folder that a member which cannot serve now also holds */
                    nodes_free(nodes, n);
                    return perr_at(e, PK_UNAVAILABLE, m, PART_AWAY);
                }
                if (m->proof != PF_PROVEN) {
                    nodes_free(nodes, n);
                    return perr_at(e, PK_UNAVAILABLE, m, PART_AWAY);
                }
                if (n >= MAX_NODES) {
                    nodes_free(nodes, n);
                    return too_large(e, "the folder holds more than %d entries; transfer it in parts", MAX_NODES);
                }
                if (n == cap) {
                    node *g = realloc(nodes, cap * 2 * sizeof *g);
                    if (!g) {
                        nodes_free(nodes, n);
                        return perr_set(e, PK_INTERNAL, "out of memory");
                    }
                    nodes = g;
                    cap *= 2;
                }
                node *nd = &nodes[n];
                memset(nd, 0, sizeof *nd);
                nd->folder = ch->folder;
                nd->depth = nodes[i].depth + 1;
                pool_cpy(nd->dir, sizeof nd->dir, m->dir);
                if (!ch->folder) {
                    lower_sha(nd->m.sha, ch->sha);
                    nd->m.size = ch->size;
                    nd->m.gen = ch->gen;
                    if (!nd->m.sha[0]) {
                        nodes_free(nodes, n);
                        return perr_at(e, PK_MEMBER_FAILED, m, "pool member failed its proof: a file without its index row");
                    }
                }
                if (!(nd->rel = strdup(rel))) {
                    nodes_free(nodes, n);
                    return perr_set(e, PK_INTERNAL, "out of memory");
                }
                n++;
            }
        }
        if (!seen_folder) {
            nodes_free(nodes, n);
            return perr_set(e, PK_CONFLICT, "path conflict: the source changed while it was read");
        }
        if (n > first + 1) qsort(nodes + first, n - first, sizeof *nodes, node_cmp);
    }
    *out = nodes;
    *count = n;
    return 0;
}

/* ensureFolder: a folder at path of the destination (one that is there is merged into). */
static int ensure_folder(ptx *t, const char *path, perr *e)
{
    pview v;
    plocated loc;
    pmem *anc;
    if (side_locate(&t->dst, path, &v, &loc, e) != 0) return -1;
    int rc = -1;
    char dir[POOL_ID_LEN + 1];
    if (loc.kind == K_FOLDER) {
        rc = 0;
        goto out;
    }
    if (loc.kind == K_FILE) {
        perr_at(e, PK_NOT_DIRECTORY, loc.member, "path is a file, not a folder: a file exists at the destination; a folder never replaces a file");
        goto out;
    }
    if (file_at_ancestor(&v, path, &anc, e) != 0) goto out;
    if (anc) {
        perr_at(e, PK_CONFLICT, anc, "path conflict: a parent of the destination is a file");
        goto out;
    }
    if (t->dst.pool) {
        pplace pl;
        if (view_place_folder(&v, path, &pl, e) != 0) goto out;
        pool_cpy(dir, sizeof dir, pl.member->dir);
    } else {
        pool_cpy(dir, sizeof dir, t->dst.dir);
    }
    view_close(&v);
    pcli_res r;
    const char *args[] = { "folder-create", dir, path, NULL };
    rc = cli(&r, e, args);
    pcli_free(&r);
    if (rc == 0) t->folders_created++;
    return rc;
out:
    view_close(&v);
    return rc;
}

/* removeSourceFolder. Not an error of the transfer when it cannot be done: every file is at the
 * destination and source_left says why the emptied folder is still at the source. */
static void remove_source(ptx *t, const node *nodes, size_t n)
{
    perr e = { 0 };
    if (t->src.pool) {
        /* Every member by itself, under the lock: a member still holding a live file below the
         * folder (one the merged listing would not show, or one written since) keeps it. */
        size_t idx[256];
        size_t na = pool_active(&t->src.p, idx, sizeof idx / sizeof idx[0]);
        for (size_t i = 0; i < na; i++) {
            const char *d[1] = { t->src.p.m[idx[i]].dir_id };
            pview v;
            if (view_open(&v, &t->src.p, d, 1, VIEW_LIST, STORES_NONE, 0, &e) != 0) goto left;
            pmem *m = &v.m[0];
            const char *left = NULL;
            if (m->proof == PF_ERROR) {
                perr_at(&e, PK_MEMBER_FAILED, m, "pool member failed its proof: %s", m->err[0] ? m->err : "error");
            } else if (!m->listed) {
                perr_at(&e, PK_UNAVAILABLE, m, "pool member unavailable: a member holding part of the folder is not available");
            } else {
                size_t fl = strlen(t->from);
                for (size_t k = 0; k < m->nfiles && !left; k++) {
                    const char *p = m->files[k].path;
                    if (!strcmp(p, t->from) || (!strncmp(p, t->from, fl) && p[fl] == '/')) left = p;
                }
                if (left)
                    perr_at(&e, PK_CONFLICT, m,
                            "path conflict: the source folder still holds a file that was not transferred; the folder was left");
            }
            int stop = m->proof == PF_ERROR || !m->listed || left;
            view_close(&v);
            if (stop) goto left;
        }
        pool_op op;
        int wrote = 0;
        int rc = engine_delete_folder(&t->src.p, t->from, &op, &wrote, &e);
        op_free(&op);
        if (rc != 0 && e.kind != PK_NOT_FOUND) goto left;
        perr_clear(&e);
        t->source_removed = 1;
        return;
    left:
        t->source_removed = 0;
        free(t->source_left);
        t->source_left = strdup(e.msg);
        perr_clear(&e);
        return;
    }
    t->source_removed = 1;
    for (size_t i = n; i-- > 0;) {
        if (!nodes[i].folder) continue;
        char path[PATHB * 2];
        join(path, sizeof path, t->from, nodes[i].rel);
        pcli_res r;
        const char *args[] = { "rmdir", t->src.dir, path, NULL };
        int rc = core_run(&r, args);
        if (rc == 0) {
            pcli_free(&r);
            continue;
        }
        char why[900];
        const char *pre = !strcmp(r.code, "not_found") ? "not found: " : pool_http_status_for_code(r.code) == 503 ? "pool member unavailable: " : "";
        snprintf(why, sizeof why, "%s%s", pre, r.msg);
        pcli_free(&r);
        pview v;
        plocated loc;
        int still = 1;
        if (side_locate(&t->src, path, &v, &loc, &e) == 0) {
            still = loc.kind != K_NONE;
            view_close(&v);
        }
        perr_clear(&e);
        if (still) {
            t->source_removed = 0;
            if (!t->source_left) {
                char m[1100];
                snprintf(m, sizeof m, "folder is not empty: the source folder was not removed (%s)", why);
                t->source_left = strdup(m);
            }
        }
    }
}

static int within(const char *path, const char *folder)
{
    size_t l = strlen(folder);
    return !strcmp(path, folder) || (!strncmp(path, folder, l) && path[l] == '/');
}

static int run_folder(ptx *t, pview *sv, plocated *src, perr *e)
{
    /* The source: every member holding part of the folder must be there. */
    if (t->src.pool) {
        /* A member a restore has not brought back yet is not served: a copy would be silently
         * incomplete (a move was refused by the write gate already). */
        if (pool_binned_count(&t->src.p) > 0) return perr_set(e, PK_UNAVAILABLE, RESTORING);
        for (size_t i = 0; i < src->nholders; i++) {
            pmem *m = src->holders[i];
            int ok = m->proof == PF_PROVEN;
            if (ok && t->move && holder_usable(&t->src, sv, m, t->from, e, &ok) != 0) return -1;
            if (!ok) return perr_at(e, PK_UNAVAILABLE, m, PART_AWAY);
            if (t->move && sys_jr_member_owes(t->src.p.id, m->dir))
                return perr_at(e, PK_UNAVAILABLE, m, "pool member unavailable: an earlier operation is still pending on a disk that holds part of the folder");
        }
        /* A member whose rows cannot be read cannot say whether it holds part of the folder. */
        for (size_t i = 0; i < sv->n; i++)
            if (sv->m[i].proof != PF_PROVEN && (!sv->m[i].listed || rows_below(&sv->m[i], t->from)))
                return perr_at(e, PK_UNAVAILABLE, &sv->m[i], PART_AWAY);
    }
    if (plain_ready(&t->src, t->move, e) != 0) return -1;
    node *nodes = NULL;
    size_t n = 0;
    if (walk(t, sv, &nodes, &n, e) != 0) return -1;
    int rc = -1;
    const char **blocked = NULL;
    size_t nb = 0;
    pview dv;
    plocated dl;
    pmem *anc;
    int dv_open = 0;
    /* The destination. */
    if (plain_ready(&t->dst, 1, e) != 0) goto out;
    if (side_locate(&t->dst, t->to, &dv, &dl, e) != 0) goto out;
    dv_open = 1;
    if (file_at_ancestor(&dv, t->to, &anc, e) != 0) goto out;
    if (anc) {
        perr_at(e, PK_CONFLICT, anc, "path conflict: a parent of the destination is a file");
        goto out;
    }
    if (dl.kind == K_FILE) {
        perr_at(e, PK_NOT_DIRECTORY, dl.member, "path is a file, not a folder: a file exists at the destination; a folder never replaces a file");
        goto out;
    }
    if (dl.kind == K_FOLDER) {
        t->dest_existed = 1;
        if (t->dst.pool)
            for (size_t i = 0; i < dl.nholders; i++) {
                int ok;
                if (holder_usable(&t->dst, &dv, dl.holders[i], t->to, e, &ok) != 0) goto out;
                if (!ok) {
                    perr_at(e, PK_UNAVAILABLE, dl.holders[i], "pool member unavailable: part of the destination folder is on a store that is not available");
                    goto out;
                }
            }
    }
    view_close(&dv);
    dv_open = 0;
    if (dl.kind != K_FOLDER && dest_parent(t, t->to, e) != 0) goto out;
    t->has_res = 1;
    t->folder = 1;
    for (size_t i = 0; i < n; i++) t->files += !nodes[i].folder;
    blocked = calloc(n, sizeof *blocked);
    if (!blocked) {
        perr_set(e, PK_INTERNAL, "out of memory");
        goto out;
    }
    /* Transfer, parents first. */
    int stop = 0;
    perr first = { 0 }, stop_err = { 0 };
    for (size_t i = 0; i < n; i++) {
        char from[PATHB * 2], to[PATHB * 2];
        join(from, sizeof from, t->from, nodes[i].rel);
        join(to, sizeof to, t->to, nodes[i].rel);
        if (stop) {
            if (!nodes[i].folder) t_remaining(t, from);
            continue;
        }
        int under = 0;
        for (size_t b = 0; b < nb && !under; b++) under = within(nodes[i].rel, blocked[b]);
        if (under) {
            if (!nodes[i].folder) {
                perr f = { 0 };
                perr_set(&f, PK_NOT_DIRECTORY, "path is a file, not a folder: its folder could not be created at the destination");
                int was_first = !t->failed_count;
                t_fail(t, from, to, &f);
                if (was_first) perr_move(&first, &f);
                perr_clear(&f);
            }
            continue;
        }
        perr_clear(e);
        int existed, err = nodes[i].folder ? ensure_folder(t, to, e) : transfer_file(t, from, to, nodes[i].dir, &nodes[i].m, &existed, e);
        if (!err) continue;
        if (!t->failed_count) {
            perr_clear(&first);
            first = *e;
            first.extra = e->extra ? strdup(e->extra) : NULL;
        }
        t_fail(t, from, to, e);
        if (!skippable(e) || i == 0) {
            stop = 1;
            perr_move(&stop_err, e);
        } else if (nodes[i].folder) {
            blocked[nb++] = nodes[i].rel;
        }
    }
    if (stop) {
        perr_move(e, &stop_err);
        perr_clear(&first);
        goto out;
    }
    if (t->failed_count) {
        perr_move(e, &first);
        goto out;
    }
    perr_clear(&first);
    if (t->move) remove_source(t, nodes, n);
    rc = 0;
out:
    if (dv_open) view_close(&dv);
    free(blocked);
    nodes_free(nodes, n);
    return rc;
}

/* ---------------- run ---------------- */

static int load_side(pside *s, const char *id, int pool, perr *e)
{
    memset(s, 0, sizeof *s);
    s->pool = pool;
    if (!pool) {
        pool_cpy(s->dir, sizeof s->dir, id);
        return 0;
    }
    /* The pool as it is now, under the lock. */
    if (sys_pool(id, &s->p) != 0 || s->p.state != PS_LIVE) return perr_set(e, PK_NOT_FOUND, "not found: directory not found");
    return 0;
}

static int run(ptx *t, perr *e)
{
    if (load_side(&t->src, t->src_id, t->src.pool, e) != 0 || load_side(&t->dst, t->dst_id, t->dst.pool, e) != 0) return -1;
    if (!pool_valid_path(t->from)) return perr_set(e, PK_INVALID, "invalid argument: invalid path");
    if (!pool_valid_path(t->to)) return perr_set(e, PK_INVALID, "invalid argument: invalid path");
    if (t->move && t->src.pool && engine_write_gate(&t->src.p, e) != 0) return -1;
    if (t->dst.pool && engine_write_gate(&t->dst.p, e) != 0) return -1;
    pview sv;
    plocated src;
    if (side_locate(&t->src, t->from, &sv, &src, e) != 0) return -1;
    int rc;
    if (src.kind == K_FILE) rc = run_file(t, &sv, &src, e);
    else if (src.kind == K_FOLDER) rc = run_folder(t, &sv, &src, e);
    else rc = perr_set(e, PK_NOT_FOUND, "not found: the source does not exist");
    view_close(&sv);
    return rc;
}

/* Member directory ids never leave the module: each is replaced by its pool's id (same length). */
static void scrub(char *s, const pside *side)
{
    if (!s || !side->pool) return;
    for (size_t i = 0; i < side->p.nm; i++) {
        const char *id = side->p.m[i].dir_id;
        if (strlen(id) != POOL_ID_LEN) continue;
        for (char *p = strstr(s, id); p; p = strstr(p + POOL_ID_LEN, id)) memcpy(p, side->p.id, POOL_ID_LEN);
    }
}

static void scrub_all(char *s, const ptx *t)
{
    scrub(s, &t->src);
    scrub(s, &t->dst);
}

void ptx_out_free(ptx_out *o)
{
    free(o->body);
    free(o->extra);
    o->body = o->extra = NULL;
}

int pool_transfer_run(app *a, const char *src, int src_pool, const char *dst, int dst_pool, const char *from, const char *to,
                      int move, int overwrite, ptx_out *out)
{
    memset(out, 0, sizeof *out);
    ptx t = { .a = a, .src_id = src, .dst_id = dst, .from = from, .to = to, .move = move, .overwrite = overwrite };
    t.src.pool = src_pool;
    t.dst.pool = dst_pool;
    perr e = { 0 };
    int rc;
    if (!S.inited || sys_ok(&e) != 0) {
        if (e.kind == PK_NONE) perr_set(&e, PK_REGISTRY, "the shared-directory module is not initialised");
        rc = -1;
    } else {
        /* Pending journal steps whose store came back are replayed before a pool is used. */
        if (src_pool) engine_before_request(src);
        if (dst_pool) engine_before_request(dst);
        pthread_mutex_lock(&ptx_order_mu);
        pthread_mutex_lock(&a->data_mu);
        rc = run(&t, &e);
        pthread_mutex_unlock(&a->data_mu);
        pthread_mutex_unlock(&ptx_order_mu);
    }
    pj_buf b;
    pb_init(&b);
    if (rc == 0) {
        t_view(&t, &b);
        out->status = 200;
        out->body = pb_take(&b, NULL);
        scrub_all(out->body, &t);
    } else {
        out->status = e.status ? e.status : 500;
        pool_cpy(out->code, sizeof out->code, e.code[0] ? e.code : "internal_error");
        pool_cpy(out->msg, sizeof out->msg, e.msg[0] ? e.msg : out->code);
        if (e.extra) pb_s(&b, e.extra);
        if (t.has_res) {
            pb_s(&b, ",\"transfer\":");
            t_view(&t, &b);
        }
        out->extra = b.len ? pb_take(&b, NULL) : NULL;
        pb_free(&b);
        scrub_all(out->msg, &t);
        scrub_all(out->extra, &t);
    }
    for (size_t i = 0; i < t.nfailed; i++) {
        free(t.failed[i].path);
        free(t.failed[i].to);
    }
    free(t.failed);
    for (size_t i = 0; i < t.nremaining; i++) free(t.remaining[i]);
    free(t.remaining);
    free(t.source_left);
    perr_clear(&e);
    pool_def_free(&t.src.p);
    pool_def_free(&t.dst.p);
    return rc == 0 && !out->body ? -1 : 0;
}

#else
typedef int pool_transfer_unused; /* without the pool or files module there is nothing to run */
#endif
