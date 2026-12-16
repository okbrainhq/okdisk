/* pool_forget.c - "forget lost disk" and the lists of lost files (linux/pool/forget.go, disks.go,
 * linux/server/pool_disks.go).
 *
 * A member whose store is lost for good cannot be deleted the ordinary way (`dir-delete` is a
 * commit and needs the store). The core's `dir-forget` drops such a directory from the catalog,
 * and with it the only list of the files that were on the disk. So the entry (kind
 * member_forget, ordered) runs, in this order:
 *
 *   1. lost_export       the list of the member's files is written to
 *                        <service-dir>/pool-lost/lost-<pool>-m<seq>-<op>.jsonl (temporary file,
 *                        fsync, rename, fsync of the directory; format okdisk-lost-files-v1);
 *   2. dir_forget        `dir-forget` of the member directory (only while the list is on disk);
 *                        the registry drops the member;
 *   3. store_unregister  `unregister` of the store, when nothing else is on it.
 *
 * A refusal of the core closes the entry (the list is removed again, nothing is forgotten). A
 * server that dies after any step resumes at the next one (journal replay). Every core call is
 * an okdiskctl run; the member's files are read with `browse`, which lists from the catalog's
 * index also while the store is away. The caller holds a->data_mu. */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "pool_int.h"

#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

#define LOST_FORMAT "okdisk-lost-files-v1"
#define LOST_DIR_NAME "pool-lost"

/* ---------------- errors ---------------- */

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

static void extra_str(perr *e, const char *key, const char *v)
{
    pj_buf b;
    pb_init(&b);
    pb_str(&b, v ? v : "");
    char *s = pb_take(&b, NULL);
    if (s) perr_extra(e, key, s);
    free(s);
}

/* clipError: at most POOL_MAX_STEP_ERROR bytes, never cutting a UTF-8 sequence. */
static void clip(char *s)
{
    size_t n = strlen(s);
    if (n <= POOL_MAX_STEP_ERROR) return;
    n = POOL_MAX_STEP_ERROR;
    while (n > 0 && ((unsigned char)s[n] & 0xC0) == 0x80) n--;
    s[n] = '\0';
}

/* ---------------- names and paths ---------------- */

int lost_valid_name(const char *name)
{
    size_t n = name ? strlen(name) : 0;
    if (n > 160 || n <= 11 || strncmp(name, "lost-", 5) != 0 || strcmp(name + n - 6, ".jsonl") != 0) return 0;
    for (size_t i = 5; i < n - 6; i++) {
        char c = name[i];
        if (!((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-')) return 0;
    }
    return 1;
}

static int lost_dir(char *out, size_t cap) { return snprintf(out, cap, "%s/%s", S.service, LOST_DIR_NAME) < (int)cap ? 0 : -1; }

static int lost_path(const char *name, char *out, size_t cap)
{
    char dir[POOL_PATHBUF];
    if (!lost_valid_name(name) || lost_dir(dir, sizeof dir) != 0) return -1;
    return snprintf(out, cap, "%s/%s", dir, name) < (int)cap ? 0 : -1;
}

static int sync_dir(const char *dir)
{
    int fd = open(dir, O_RDONLY | O_DIRECTORY | O_CLOEXEC);
    if (fd < 0) return -1;
    int rc = fsync(fd);
    close(fd);
    return rc;
}

static void remove_lost_file(const char *name)
{
    char path[POOL_PATHBUF + 200], dir[POOL_PATHBUF];
    if (lost_path(name, path, sizeof path) != 0 || lost_dir(dir, sizeof dir) != 0) return;
    if (unlink(path) == 0) sync_dir(dir);
}

static int lost_exists(const char *name)
{
    char path[POOL_PATHBUF + 200];
    struct stat st;
    return lost_path(name, path, sizeof path) == 0 && lstat(path, &st) == 0;
}

/* ---------------- JSON lines (Go's json.Encoder with SetEscapeHTML(false)) ---------------- */

/* pb_str escapes <, > and & as <..; the lists are written without that escaping. */
static void put_str(pj_buf *b, const char *s)
{
    pj_buf t;
    pb_init(&t);
    pb_str(&t, s ? s : "");
    size_t n;
    char *q = pb_take(&t, &n);
    if (!q) {
        b->oom = 1;
        return;
    }
    for (size_t i = 0; i < n; i++) {
        if (q[i] == '\\' && i + 1 < n) {
            if (q[i + 1] == 'u' && i + 5 < n && !strncmp(q + i + 2, "00", 2)) {
                const char *h = q + i + 4;
                char c = !strncmp(h, "3c", 2) ? '<' : !strncmp(h, "3e", 2) ? '>' : !strncmp(h, "26", 2) ? '&' : 0;
                if (c) {
                    pb_c(b, c);
                    i += 5;
                    continue;
                }
            }
            pb_c(b, q[i]);
            pb_c(b, q[++i]);
            continue;
        }
        pb_c(b, q[i]);
    }
    free(q);
}

static void put_kstr(pj_buf *b, const char *k, const char *v)
{
    pb_key(b, k);
    put_str(b, v);
}

typedef struct lost_writer {
    char tmp[POOL_PATHBUF + 64], path[POOL_PATHBUF + 200], dir[POOL_PATHBUF];
    FILE *f;
    long long files, bytes;
    int failed;
} lost_writer;

static int lw_open(lost_writer *w, const char *name)
{
    memset(w, 0, sizeof *w);
    if (lost_dir(w->dir, sizeof w->dir) != 0 || lost_path(name, w->path, sizeof w->path) != 0) return errno = ENAMETOOLONG, -1;
    if (mkdir(w->dir, 0700) != 0 && errno != EEXIST) return -1;
    struct stat st;
    if (lstat(w->dir, &st) != 0 || !S_ISDIR(st.st_mode)) return errno = ENOTDIR, -1;
    snprintf(w->tmp, sizeof w->tmp, "%s/.tmp-lost-XXXXXX", w->dir);
    int fd = mkostemp(w->tmp, O_CLOEXEC);
    if (fd < 0) return -1;
    if (!(w->f = fdopen(fd, "w"))) {
        close(fd);
        unlink(w->tmp);
        return -1;
    }
    setvbuf(w->f, NULL, _IOFBF, 256 << 10);
    return 0;
}

static void lw_line(lost_writer *w, pj_buf *b)
{
    pb_c(b, '\n');
    size_t n;
    char *s = pb_take(b, &n);
    if (!s || fwrite(s, 1, n, w->f) != n) w->failed = 1;
    free(s);
}

static void lw_abort(lost_writer *w)
{
    if (w->f) fclose(w->f);
    w->f = NULL;
    unlink(w->tmp);
}

static int lw_commit(lost_writer *w)
{
    pj_buf b;
    pb_init(&b);
    pb_s(&b, "{\"type\":\"summary\",\"files\":");
    pb_int(&b, w->files);
    pb_s(&b, ",\"bytes\":");
    pb_int(&b, w->bytes);
    pb_s(&b, ",\"complete\":true}");
    lw_line(w, &b);
    if (w->failed || fflush(w->f) != 0 || fchmod(fileno(w->f), 0600) != 0 || fsync(fileno(w->f)) != 0) return -1;
    int rc = fclose(w->f);
    w->f = NULL;
    if (rc != 0 || rename(w->tmp, w->path) != 0) return -1;
    return sync_dir(w->dir);
}

/* ---------------- journal helpers ---------------- */

typedef struct set_args {
    const char *const *kv; /* NULL-terminated pairs; "" removes */
} set_args;

static int set_args_fn(pool_op *o, void *arg, perr *e)
{
    const set_args *a = arg;
    for (int i = 0; a->kv[i]; i += 2)
        if (args_set(&o->args, a->kv[i], a->kv[i + 1]) != 0) return perr_set(e, PK_INTERNAL, "out of memory");
    return 0;
}

/* setOpArgs */
static int set_op_args(const char *op_id, const char *const *kv, perr *e)
{
    set_args a = { kv };
    return sys_jr_update(op_id, set_args_fn, &a, NULL, e);
}

static int usable_catalog(pcatalog *c, perr *e)
{
    perr ce = { 0 };
    if (catalog_load(c, &ce) != 0) {
        perr_set(e, ce.kind, "the catalog could not be read: %s", ce.msg);
        e->status = ce.status;
        snprintf(e->code, sizeof e->code, "%s", ce.code);
        perr_clear(&ce);
        return -1;
    }
    if (!c->usable) {
        catalog_free(c);
        return perr_set(e, PK_STEP_WAITS, "the step waits: the catalog is not usable now");
    }
    return 0;
}

static const pj_val *catalog_store(const pcatalog *c, const char *id)
{
    const pj_val *a = pj_get(c->doc, "stores");
    for (size_t i = 0; id && *id && a && a->t == PJ_ARR && i < a->n; i++)
        if (!strcmp(pj_gets(a->items[i], "id", ""), id)) return a->items[i];
    return NULL;
}

/* CatalogStore.Missing: offline because its path or its marker is gone. */
static int store_missing(const pj_val *st)
{
    const char *r = pj_gets(st, "reason", "");
    return !pj_getb(st, "online") && (!strcmp(r, "path_missing") || !strcmp(r, "marker_missing"));
}

/* ---------------- lost_export ---------------- */

typedef struct fqueue {
    char **p;
    size_t n, cap, head;
} fqueue;

static int fq_push(fqueue *q, const char *p)
{
    if (q->n == q->cap) {
        size_t nc = q->cap ? q->cap * 2 : 16;
        char **np = realloc(q->p, nc * sizeof *np);
        if (!np) return -1;
        q->p = np;
        q->cap = nc;
    }
    if (!(q->p[q->n] = strdup(p))) return -1;
    q->n++;
    return 0;
}

static void fq_free(fqueue *q)
{
    for (size_t i = 0; i < q->n; i++) free(q->p[i]);
    free(q->p);
}

/* Writes the file rows of one folder of the member (and queues its subfolders). */
static int export_folder(lost_writer *w, const char *dir, const char *folder, const pool_hides *h, fqueue *q, perr *e)
{
    pcli_res r;
    const char *args[] = { "browse", dir, folder[0] ? folder : NULL, NULL };
    if (core_run(&r, args) != 0) {
        if (folder[0] && !strcmp(r.code, "not_found")) { /* the folder went away: nothing below it */
            pcli_free(&r);
            return 0;
        }
        perr_cli(e, &r, "");
        perr_set(e, PK_MEMBER_FAILED, "the member's file list could not be read: pool member failed its proof: the member could not be listed: %s%s%s",
                 r.code, r.msg[0] ? ": " : "", r.msg);
        pcli_free(&r);
        return -1;
    }
    const pj_val *ents = pj_get(r.doc, "entries");
    size_t n = ents && ents->t == PJ_ARR ? ents->n : 0;
    int rc = 0;
    for (size_t i = 0; i < n && rc == 0; i++) {
        const pj_val *en = ents->items[i];
        const char *name = pj_gets(en, "name", NULL), *kind = pj_gets(en, "kind", "");
        if (!name || !*name || strchr(name, '/')) continue;
        int dup = 0; /* uniqueChildren: every name once */
        for (size_t k = 0; k < i && !dup; k++) dup = !strcmp(pj_gets(ents->items[k], "name", ""), name);
        if (dup) continue;
        char path[POOL_MAX_PATH * 2 + 2];
        snprintf(path, sizeof path, "%s%s%s", folder, folder[0] ? "/" : "", name);
        if (!strcmp(kind, "folder")) {
            if (fq_push(q, path) != 0) rc = perr_set(e, PK_INTERNAL, "out of memory");
            continue;
        }
        long long size = pj_geti(en, "size", 0), gen = pj_geti(en, "generation", 0), mt;
        const char *sha = pj_gets(en, "sha256", "");
        const pj_val *mtime = pj_get(pj_get(en, "attrs"), "mtime");
        int has_mtime = mtime && pj_int(pj_get(mtime, "seconds"), &mt);
        pj_buf b;
        pb_init(&b);
        pb_s(&b, "{\"type\":\"file\"");
        put_kstr(&b, "path", path);
        pb_kint(&b, "size", size);
        if (*sha) put_kstr(&b, "sha256", sha);
        if (gen) pb_kint(&b, "generation", gen);
        if (has_mtime) pb_kint(&b, "mtime", mt);
        if (hides_covers(h, dir, path)) pb_kbool(&b, "pending_delete", 1);
        pb_c(&b, '}');
        lw_line(w, &b);
        w->files++;
        w->bytes = (size > 0 && w->bytes > 0x7fffffffffffffffLL - size) ? 0x7fffffffffffffffLL : w->bytes + size;
        if (w->failed) rc = perr_set(e, PK_INTERNAL, "the list of lost files could not be written: %s", strerror(errno));
    }
    pcli_free(&r);
    return rc;
}

static int apply_lost_export(const pool_op *o, const pool_step *s, const char **result, perr *e)
{
    const char *name = args_get(&s->args, "file");
    if (!lost_valid_name(name)) return perr_set(e, PK_INTERNAL, "there is no place to write the list of lost files to");
    pcatalog c;
    if (usable_catalog(&c, e) != 0) return -1;
    int live = catalog_where(&c, s->dir_id, NULL) == WHERE_LIVE;
    if (!live && lost_exists(name)) {
        catalog_free(&c);
        *result = RES_ALREADY; /* written before the directory left the catalog */
        return 0;
    }
    const char *store = args_get(&o->args, "store");
    const pj_val *st = catalog_store(&c, store);
    pool_def p;
    int have_pool = sys_pool(o->pool, &p) == 0;
    pj_buf b;
    pb_init(&b);
    pb_s(&b, "{\"type\":\"header\",\"format\":\"" LOST_FORMAT "\"");
    put_kstr(&b, "pool", o->pool);
    put_kstr(&b, "pool_name", have_pool ? p.name : "");
    pb_kint(&b, "member", args_int(&o->args, "seq"));
    put_kstr(&b, "dir", s->dir_id);
    if (store && *store) put_kstr(&b, "store", store);
    if (st && *pj_gets(st, "path", "")) put_kstr(&b, "store_path", pj_gets(st, "path", ""));
    pb_kint(&b, "created", pool_now());
    put_kstr(&b, "operation", o->id);
    pb_kbool(&b, "index_available", live);
    if (!live) put_kstr(&b, "note", "the catalog no longer holds this directory, so its file list could not be exported");
    pb_c(&b, '}');
    long long seq = args_int(&o->args, "seq");
    if (have_pool) pool_def_free(&p);
    catalog_free(&c);
    lost_writer w;
    if (lw_open(&w, name) != 0) {
        pb_free(&b);
        return perr_set(e, PK_INTERNAL, "the list of lost files could not be written: %s", strerror(errno));
    }
    lw_line(&w, &b);
    if (live) {
        /* Files a pending delete was about to remove are lost too; they are listed and marked. */
        pool_hides h;
        unsigned long long hs;
        if (sys_hides(&h, &hs) != 0) {
            lw_abort(&w);
            return perr_set(e, PK_INTERNAL, "out of memory");
        }
        fqueue q = { 0 };
        int rc = fq_push(&q, "") == 0 ? 0 : perr_set(e, PK_INTERNAL, "out of memory");
        while (rc == 0 && q.head < q.n) {
            const char *folder = q.p[q.head++];
            rc = export_folder(&w, s->dir_id, folder, &h, &q, e);
        }
        fq_free(&q);
        hides_free(&h);
        if (rc != 0) {
            lw_abort(&w);
            return -1;
        }
    }
    if (lw_commit(&w) != 0) {
        int err = errno;
        lw_abort(&w);
        return perr_set(e, PK_INTERNAL, "the list of lost files could not be written: %s", strerror(err));
    }
    char fs[24], bs[24];
    snprintf(fs, sizeof fs, "%lld", w.files);
    snprintf(bs, sizeof bs, "%lld", w.bytes);
    const char *kv[] = { "lost_files", fs, "lost_bytes", bs, NULL };
    if (set_op_args(o->id, kv, e) != 0) return -1;
    pool_log("INFO", "journal entry %s: wrote the list of %lld lost files (%lld bytes) of member %lld to %s", o->id, w.files, w.bytes,
             seq, w.path);
    *result = RES_APPLIED;
    return 0;
}

/* ---------------- dir_forget ---------------- */

static int apply_dir_forget(const pool_op *o, const pool_step *s, const char **result, perr *e)
{
    const char *name = args_get(&s->args, "file");
    if (!lost_exists(name))
        return perr_set(e, PK_INTERNAL, "the list of lost files %s is not there; the member is not forgotten without it", name ? name : "");
    *result = RES_APPLIED;
    pcli_res r;
    const char *args[] = { "dir-forget", s->dir_id, NULL };
    if (core_run(&r, args) != 0) {
        if (!strcmp(r.code, "refused")) {
            /* The directory is not lost: nothing was forgotten and nothing will be. */
            char why[700];
            snprintf(why, sizeof why, "the directory is not lost: %s", r.msg);
            clip(why);
            pcli_free(&r);
            remove_lost_file(name);
            const char *kv[] = { "refused", why, "file", "", "lost_files", "", "lost_bytes", "", NULL };
            if (set_op_args(o->id, kv, e) != 0) return -1;
            pool_log("WARNING", "journal entry %s: the core refused to forget member directory %s, nothing was forgotten: %s", o->id,
                     s->dir_id, why);
            *result = RES_CANCELLED;
            return 0;
        }
        if (strcmp(r.code, "not_found") != 0) {
            perr_cli(e, &r, "");
            pcli_free(&r);
            return -1;
        }
        perr cause = { 0 };
        perr_cli(&cause, &r, "");
        pcli_free(&r);
        pcatalog c;
        if (usable_catalog(&c, e) != 0) {
            perr_clear(&cause);
            return -1;
        }
        int w = catalog_where(&c, s->dir_id, NULL);
        catalog_free(&c);
        if (w == WHERE_LIVE || w == WHERE_BIN) {
            perr_move(e, &cause);
            return -1;
        }
        perr_clear(&cause);
        *result = RES_ALREADY; /* an earlier attempt forgot it */
    } else {
        pcli_free(&r);
    }
    pool_hook("forget_forgotten", o, 1);
    if (pool_drop_member(o->pool, s->dir_id, o->id, e) != 0) return -1;
    pool_log("INFO", "member %s of shared directory %s was forgotten; its files are listed in %s", args_get(&o->args, "seq"), o->pool,
             name);
    return 0;
}

/* ---------------- store_unregister ---------------- */

static int keep_store(const pool_op *o, const pool_step *s, const char *reason, const char **result, perr *e)
{
    char why[700];
    snprintf(why, sizeof why, "%s", reason);
    const char *kv[] = { "store_kept", why, NULL };
    if (set_op_args(o->id, kv, e) != 0) return -1;
    pool_log("INFO", "journal entry %s: store %s stays registered: %s", o->id, args_get(&s->args, "store") ? args_get(&s->args, "store") : "",
             why);
    *result = "skipped";
    return 0;
}

static int apply_store_unregister(const pool_op *o, const pool_step *s, const char **result, perr *e)
{
    for (size_t i = 0; i < o->ns; i++)
        if (!strcmp(o->s[i].action, ACT_DIR_FORGET) && o->s[i].result && !strcmp(o->s[i].result, RES_CANCELLED)) {
            *result = RES_CANCELLED; /* nothing was forgotten */
            return 0;
        }
    const char *store = args_get(&s->args, "store");
    if (!store || !*store) return keep_store(o, s, "the catalog did not say which store the member was on", result, e);
    pcatalog c;
    if (usable_catalog(&c, e) != 0) return -1;
    const pj_val *st = catalog_store(&c, store);
    if (!st) {
        catalog_free(&c);
        *result = RES_ALREADY;
        return 0;
    }
    long long live = 0, binned = 0;
    const pj_val *dirs = pj_get(c.doc, "dirs"), *bin = pj_get(c.doc, "trashed_dirs");
    for (size_t i = 0; dirs && dirs->t == PJ_ARR && i < dirs->n; i++) {
        const pj_val *ss = pj_get(dirs->items[i], "stores");
        for (size_t k = 0; ss && ss->t == PJ_ARR && k < ss->n; k++)
            if (pj_str(ss->items[k]) && !strcmp(pj_str(ss->items[k]), store)) live++;
    }
    binned = bin && bin->t == PJ_ARR ? (long long)bin->n : 0;
    int missing = store_missing(st);
    catalog_free(&c);
    char why[400];
    if (live > 0) {
        snprintf(why, sizeof why, "%lld other directories still live on it", live);
        return keep_store(o, s, why, result, e);
    }
    if (!missing) return keep_store(o, s, "the store can be reached again", result, e);
    if (binned > 0) {
        snprintf(why, sizeof why,
                 "%lld directories are in the bin, and removing a lost store permanently deletes those of them that are on it; "
                 "restore or purge them, then remove the store",
                 binned);
        return keep_store(o, s, why, result, e);
    }
    pcli_res r;
    const char *args[] = { "unregister", store, NULL };
    if (core_run(&r, args) == 0) {
        pcli_free(&r);
        pool_log("INFO", "journal entry %s: store %s was unregistered", o->id, store);
        *result = RES_APPLIED;
        return 0;
    }
    if (!strcmp(r.code, "not_found")) {
        pcli_free(&r);
        *result = RES_ALREADY;
        return 0;
    }
    if (!strcmp(r.code, "conflict")) {
        char in_use[700];
        snprintf(in_use, sizeof in_use, "the store still holds directories: %s", r.msg);
        clip(in_use);
        pcli_free(&r);
        return keep_store(o, s, in_use, result, e);
    }
    perr_cli(e, &r, "");
    pcli_free(&r);
    return -1;
}

int forget_apply(const pool_op *o, const pool_step *s, const char **result, perr *e)
{
    if (!strcmp(s->action, ACT_LOST_EXPORT)) return apply_lost_export(o, s, result, e);
    if (!strcmp(s->action, ACT_DIR_FORGET)) return apply_dir_forget(o, s, result, e);
    if (!strcmp(s->action, ACT_STORE_UNREGISTER)) return apply_store_unregister(o, s, result, e);
    return perr_set(e, PK_INTERNAL, "the action %s is not run by a replay", s->action);
}

/* ---------------- ForgetMember ---------------- */

void forget_result_free(forget_result *r)
{
    if (r->have_pool) pool_def_free(&r->pool);
    op_free(&r->op);
    free(r->store_kept);
    memset(r, 0, sizeof *r);
}

int forget_member(const char *pool_id, int seq, forget_result *out, perr *e)
{
    memset(out, 0, sizeof *out);
    if (sys_writable(e) != 0) return -1;
    pool_def p;
    if (sys_pool(pool_id, &p) != 0) return perr_set(e, PK_NOT_FOUND, "not found: directory not found");
    int rc = -1;
    pcatalog c = { 0 };
    const pool_member *mp = pool_member_by_seq(&p, seq);
    if (!mp) {
        disk_err(e, PK_NOT_FOUND, "not_found", "the shared directory has no member %d", seq);
        goto out;
    }
    pool_member m = *mp;
    char busy[POOL_ID_LEN + 1], busy_kind[32];
    if (pool_pending_disk_op(pool_id, busy, busy_kind) && strcmp(busy_kind, "member_drain") != 0) {
        disk_err(e, PK_POOL_STATE, "operation_in_progress",
                 "%s of a disk of this shared directory has not finished yet; one disk leaves at a time",
                 !strcmp(busy_kind, "member_forget") ? "a forget" : "a drain");
        extra_str(e, "operation", busy);
        extra_str(e, "kind", busy_kind);
        goto out;
    }
    perr ce = { 0 };
    if (catalog_load(&c, &ce) != 0) {
        perr_set(e, ce.kind, "the catalog could not be read: %s", ce.msg);
        e->status = ce.status;
        e->retry = ce.retry;
        snprintf(e->code, sizeof e->code, "%s", ce.code);
        perr_clear(&ce);
        goto out;
    }
    if (!c.usable) {
        perr_set(e, PK_UNAVAILABLE, "pool member unavailable: the catalog is not usable now (not initialised or not authoritative)");
        goto out;
    }
    char store[POOL_ID_LEN + 1] = "";
    switch (catalog_where(&c, m.dir_id, NULL)) {
    case WHERE_BIN:
        disk_err(e, PK_POOL_STATE, "member_in_bin",
                 "member %d is in the bin, and a member directory in the bin is not forgotten. If its shared directory is deleted, "
                 "delete it permanently: the core removes a binned directory on a missing store by itself",
                 seq);
        goto out;
    case WHERE_LIVE: {
        const pj_val *ss = pj_get(catalog_dir(&c, m.dir_id), "stores");
        if (!ss || ss->t != PJ_ARR || ss->n == 0) {
            perr_set(e, PK_MEMBER_FAILED, "pool member failed its proof: the catalog does not say which store the member is on (member %d)", seq);
            goto out;
        }
        for (size_t i = 0; i < ss->n; i++) {
            const char *sid = pj_str(ss->items[i]) ? pj_str(ss->items[i]) : "";
            const pj_val *st = catalog_store(&c, sid);
            if (!st) {
                perr_set(e, PK_MEMBER_FAILED, "pool member failed its proof: the member's store %s is not registered (member %d)", sid, seq);
                goto out;
            }
            if (pj_getb(st, "online")) {
                disk_err(e, PK_POOL_STATE, "store_reachable",
                         "member %d is not lost: its store %s is online. Drain the disk to take it out of the shared directory", seq, sid);
                extra_str(e, "store", sid);
                extra_str(e, "store_path", pj_gets(st, "path", ""));
                goto out;
            }
            if (!store_missing(st)) {
                disk_err(e, PK_POOL_STATE, "store_not_missing",
                         "the store %s of member %d is unavailable (%s) but not missing from disk; only a disk that is gone can be forgotten", sid,
                         seq, pj_gets(st, "reason", ""));
                extra_str(e, "store", sid);
                extra_str(e, "store_path", pj_gets(st, "path", ""));
                extra_str(e, "reason", pj_gets(st, "reason", ""));
                goto out;
            }
        }
        pool_cpy(store, sizeof store, pj_str(ss->items[0]));
        break;
    }
    default: break;
    }
    catalog_free(&c);

    pool_op op;
    char seqs[24], file[200];
    snprintf(seqs, sizeof seqs, "%d", m.seq);
    if (op_new(&op, "member_forget", pool_id, 1, NULL) != 0) {
        perr_set(e, PK_INTERNAL, "out of memory");
        goto out;
    }
    snprintf(file, sizeof file, "lost-%s-m%d-%s.jsonl", p.id, m.seq, op.id);
    const char *okv[] = { "seq", seqs, "file", file, "store", store[0] ? store : NULL, NULL };
    for (int i = 0; okv[i]; i += 2)
        if (okv[i + 1] && args_set(&op.args, okv[i], okv[i + 1]) != 0) goto oom;
    pool_step s1, s2, s3;
    const char *fkv[] = { "file", file, NULL };
    const char *skv[] = { "store", store[0] ? store : NULL, NULL };
    if (step_init(&s1, m.dir_id, ACT_LOST_EXPORT, NULL, fkv) != 0 || op_add_step(&op, &s1) != 0 ||
        step_init(&s2, m.dir_id, ACT_DIR_FORGET, NULL, fkv) != 0 || op_add_step(&op, &s2) != 0 ||
        step_init(&s3, m.dir_id, ACT_STORE_UNREGISTER, NULL, store[0] ? skv : NULL) != 0 || op_add_step(&op, &s3) != 0)
        goto oom;
    if (sys_jr_add(&op, e) != 0) {
        op_free(&op);
        char msg[sizeof e->msg];
        snprintf(msg, sizeof msg, "%s", e->msg);
        snprintf(e->msg, sizeof e->msg, "the operation was not started: %.700s%s", msg,
                 e->in_doubt ? " (it is recorded and runs after a restart)" : "");
        goto out;
    }
    pool_log("INFO", "forgetting member %d (%s) of shared directory \"%s\" (%s), journal entry %s", m.seq, m.dir_id, p.name, p.id, op.id);

    /* Run the steps in order, keeping the error of one that fails. */
    perr step_err = { 0 };
    engine_step_capture = &step_err;
    for (size_t i = 0; i < op.ns; i++) {
        if (op.s[i].done) continue;
        if (engine_exec_step(&op, i, e) != 0) {
            engine_step_capture = NULL;
            perr_clear(&step_err);
            op_free(&op);
            goto out; /* the journal could not be written: the entry is carried on by the replay */
        }
        if (!op.s[i].done) break;
    }
    engine_step_capture = NULL;
    const pool_step *forgot = &op.s[1];
    if (!forgot->done || (forgot->result && !strcmp(forgot->result, RES_CANCELLED))) {
        pool_op stored;
        if (sys_jr_cancel(op.id, "", NULL, NULL, &stored, e) != 0) {
            perr_clear(&step_err);
            op_free(&op);
            goto out;
        }
        remove_lost_file(file);
        const char *refused = args_get(&stored.args, "refused");
        if (refused && *refused) {
            disk_err(e, PK_POOL_STATE, "forget_refused", "the core refused to forget the member: %s", refused);
            perr_clear(&step_err);
        } else if (step_err.kind != PK_NONE) {
            perr_move(e, &step_err);
        } else {
            perr_set(e, PK_INTERNAL, "the member could not be forgotten");
        }
        op_free(&stored);
        op_free(&op);
        goto out;
    }
    perr_clear(&step_err);
    out->member = m;
    pool_cpy(out->file, sizeof out->file, file);
    pool_cpy(out->store_id, sizeof out->store_id, store);
    out->lost_files = args_int(&op.args, "lost_files");
    out->lost_bytes = args_int(&op.args, "lost_bytes");
    const pool_step *unreg = &op.s[2];
    if (!unreg->done) out->store_pending = 1;
    else if (unreg->result && (!strcmp(unreg->result, RES_APPLIED) || !strcmp(unreg->result, RES_ALREADY))) out->store_unregistered = store[0] != 0;
    const char *kept = args_get(&op.args, "store_kept");
    if (kept && *kept) out->store_kept = strdup(kept);
    out->have_pool = sys_pool(pool_id, &out->pool) == 0;
    if (out->have_pool && out->pool.state != PS_LIVE) {
        /* A deleted pool, or one being deleted permanently, may have waited for this member. */
        perr ve = { 0 };
        int pending = 0, removed = 0;
        if (engine_converge(pool_id, NULL, &pending, &removed, &ve) != 0)
            pool_log("WARNING", "shared directory %s could not be brought in line after the forget: %s", pool_id, ve.msg);
        perr_clear(&ve);
        pool_def_free(&out->pool);
        out->have_pool = sys_pool(pool_id, &out->pool) == 0;
        out->removed = !out->have_pool && removed;
    }
    if (sys_jr_get(op.id, &out->op) != 0) {
        out->op = op;
    } else {
        op_free(&op);
    }
    rc = 0;
    goto out;
oom:
    op_free(&op);
    perr_set(e, PK_INTERNAL, "out of memory");
out:
    catalog_free(&c);
    pool_def_free(&p);
    return rc;
}

/* ---------------- lists of lost files ---------------- */

void lost_info_free(lost_info *li)
{
    free(li->pool);
    free(li->pool_name);
    free(li->dir);
    free(li->store);
    free(li->store_path);
    free(li->operation);
    memset(li, 0, sizeof *li);
}

void lost_infos_free(lost_info *l, size_t n)
{
    for (size_t i = 0; i < n; i++) lost_info_free(&l[i]);
    free(l);
}

/* A string field of the header: absent/null is "", another type makes the line unreadable. */
static int hdr_str(const pj_val *h, const char *k, char **out)
{
    const char *s;
    if (pj_dec_str(pj_get(h, k), &s) != 0) return -1;
    return (*out = strdup(s)) ? 0 : -1;
}

static int read_info_fd(int fd, const char *name, lost_info *li)
{
    memset(li, 0, sizeof *li);
    pool_cpy(li->name, sizeof li->name, name);
    struct stat st;
    if (fstat(fd, &st) != 0 || !S_ISREG(st.st_mode)) return -1;
    li->size_bytes = st.st_size;
    size_t cap = 1 << 20, n = 0;
    char *buf = malloc(cap + 1);
    if (!buf) return -1;
    while (n < cap) { /* the first line */
        ssize_t r = pread(fd, buf + n, cap - n, (off_t)n);
        if (r < 0) {
            free(buf);
            return -1;
        }
        if (r == 0) break;
        char *nl = memchr(buf + n, '\n', (size_t)r);
        n += (size_t)r;
        if (nl) {
            n = (size_t)(nl - buf);
            break;
        }
    }
    pj_val *h = pj_parse(buf, n, NULL, 0);
    free(buf);
    long long member = 0, created = 0;
    int idx = 0;
    if (!h || h->t != PJ_OBJ || strcmp(pj_gets(h, "type", ""), "header") || strcmp(pj_gets(h, "format", ""), LOST_FORMAT) ||
        pj_dec_int(pj_get(h, "member"), &member) != 0 || pj_dec_int(pj_get(h, "created"), &created) != 0 ||
        pj_dec_bool(pj_get(h, "index_available"), &idx) != 0 || hdr_str(h, "pool", &li->pool) || hdr_str(h, "pool_name", &li->pool_name) ||
        hdr_str(h, "dir", &li->dir) || hdr_str(h, "store", &li->store) || hdr_str(h, "store_path", &li->store_path) ||
        hdr_str(h, "operation", &li->operation)) {
        pj_free(h);
        lost_info_free(li);
        return -1;
    }
    pj_free(h);
    pool_cpy(li->name, sizeof li->name, name);
    li->size_bytes = st.st_size;
    li->member = member;
    li->created = created;
    li->index_available = idx;
    /* The summary is the last line (within the last 4096 bytes). */
    off_t off = st.st_size > 4096 ? st.st_size - 4096 : 0;
    size_t tl = (size_t)(st.st_size - off);
    char tail[4097];
    ssize_t got = pread(fd, tail, tl, off);
    if (got > 0) {
        size_t m = (size_t)got;
        while (m > 0 && tail[m - 1] == '\n') m--;
        size_t start = m;
        while (start > 0 && tail[start - 1] != '\n') start--;
        pj_val *s = pj_parse(tail + start, m - start, NULL, 0);
        long long f = 0, b = 0;
        int comp = 0;
        if (s && s->t == PJ_OBJ && !strcmp(pj_gets(s, "type", ""), "summary") && pj_dec_int(pj_get(s, "files"), &f) == 0 &&
            pj_dec_int(pj_get(s, "bytes"), &b) == 0 && pj_dec_bool(pj_get(s, "complete"), &comp) == 0) {
            li->files = f;
            li->bytes = b;
            li->complete = comp;
        }
        pj_free(s);
    }
    return 0;
}

int lost_open(const char *name)
{
    char path[POOL_PATHBUF + 200];
    if (lost_path(name, path, sizeof path) != 0) return -1;
    int fd = open(path, O_RDONLY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0) return -1;
    struct stat st;
    if (fstat(fd, &st) != 0 || !S_ISREG(st.st_mode)) {
        close(fd);
        return -1;
    }
    return fd;
}

int lost_read_info(const char *name, lost_info *li)
{
    int fd = lost_open(name);
    if (fd < 0) return -1;
    int rc = read_info_fd(fd, name, li);
    close(fd);
    return rc;
}

static int cmp_info(const void *x, const void *y)
{
    const lost_info *a = x, *b = y;
    if (a->created != b->created) return a->created > b->created ? -1 : 1;
    return strcmp(a->name, b->name);
}

int lost_list(const char *pool_id, lost_info **out, size_t *nout)
{
    char dir[POOL_PATHBUF];
    *out = NULL;
    *nout = 0;
    if (lost_dir(dir, sizeof dir) != 0) return -1;
    DIR *d = opendir(dir);
    if (!d) return errno == ENOENT ? 0 : -1;
    lost_info *l = NULL;
    size_t n = 0, cap = 0;
    struct dirent *de;
    while ((de = readdir(d))) {
        if (!lost_valid_name(de->d_name)) continue;
        lost_info li;
        if (lost_read_info(de->d_name, &li) != 0) continue;
        if (pool_id && strcmp(li.pool, pool_id) != 0) {
            lost_info_free(&li);
            continue;
        }
        if (n == cap) {
            size_t nc = cap ? cap * 2 : 8;
            lost_info *nl = realloc(l, nc * sizeof *nl);
            if (!nl) {
                lost_info_free(&li);
                lost_infos_free(l, n);
                closedir(d);
                return -1;
            }
            l = nl;
            cap = nc;
        }
        l[n++] = li;
    }
    closedir(d);
    if (n) qsort(l, n, sizeof *l, cmp_info);
    *out = l;
    *nout = n;
    return 0;
}

/* lostFileView (keys in the order Go's map encoding sorts them). */
void lost_info_json(pj_buf *b, const lost_info *li)
{
    char dl[300];
    snprintf(dl, sizeof dl, "/api/pools/lost-files/%s", li->name);
    pb_c(b, '{');
    pb_kint(b, "bytes", li->bytes);
    pb_kbool(b, "complete", li->complete);
    pb_kint(b, "created", li->created);
    pb_kstr(b, "dir", li->dir ? li->dir : "");
    pb_kstr(b, "download", dl);
    pb_kint(b, "files", li->files);
    pb_kstr(b, "format", LOST_FORMAT);
    pb_kbool(b, "index_available", li->index_available);
    pb_kint(b, "member", li->member);
    pb_kstr(b, "name", li->name);
    pb_kstr(b, "operation", li->operation ? li->operation : "");
    pb_kstr(b, "pool", li->pool ? li->pool : "");
    pb_kstr(b, "pool_name", li->pool_name ? li->pool_name : "");
    pb_kint(b, "size_bytes", li->size_bytes);
    if (li->store && *li->store) pb_kstr(b, "store", li->store);
    if (li->store_path && *li->store_path) pb_kstr(b, "store_path", li->store_path);
    pb_c(b, '}');
}

/* {"files":[...]} of one pool (NULL: all). -1 when the directory could not be read. */
int lost_list_json(pj_buf *b, const char *pool_id)
{
    lost_info *l;
    size_t n;
    if (lost_list(pool_id, &l, &n) != 0) return -1;
    pb_c(b, '[');
    for (size_t i = 0; i < n; i++) {
        pb_sep(b);
        lost_info_json(b, &l[i]);
    }
    pb_c(b, ']');
    lost_infos_free(l, n);
    return 0;
}

/* ---------------- detail views (addDiskViews) ---------------- */

int forget_disk_state(const char *pool_id, int *busy, int *forgetting)
{
    char id[POOL_ID_LEN + 1], kind[32];
    *busy = *forgetting = 0;
    if (pool_pending_disk_op(pool_id, id, kind)) {
        *busy = 1;
        *forgetting = !strcmp(kind, "member_forget");
    }
    return 0;
}

int forget_member_draining(const char *pool_id, const char *dir_id)
{
    pool_jr pend;
    int on = 0;
    if (sys_jr_pending(pool_id, &pend) != 0) return 0;
    for (size_t i = 0; i < pend.n && !on; i++)
        for (size_t k = 0; k < pend.ops[i].ns; k++) {
            const pool_step *s = &pend.ops[i].s[k];
            if (!s->done && (!strcmp(s->action, ACT_DRAIN_MOVE) || !strcmp(s->action, ACT_DRAIN_REMOVE)) && !strcmp(s->dir_id, dir_id)) on = 1;
        }
    jr_free(&pend);
    return on;
}

void forget_row_views(pj_buf *b, const pcatalog *c, int have_cat, const pool_def *p, const char *dir_id, int busy, int forgetting,
                      size_t active)
{
    pb_kbool(b, "draining", forget_member_draining(p->id, dir_id));
    int where = have_cat ? catalog_where(c, dir_id, NULL) : -1;
    const pj_val *d = have_cat ? catalog_dir(c, dir_id) : NULL;
    const pj_val *ss = pj_get(d, "stores");
    int lost_store = 0;
    const char *reason = NULL;
    if (where == WHERE_LIVE && ss && ss->t == PJ_ARR && ss->n > 0) {
        lost_store = 1;
        for (size_t i = 0; i < ss->n; i++) {
            const pj_val *st = catalog_store(c, pj_str(ss->items[i]));
            if (st && !pj_getb(st, "online")) reason = pj_gets(st, "reason", "");
            if (!st || !store_missing(st)) lost_store = 0;
        }
    }
    if (reason) pb_kstr(b, "store_reason", reason);
    pb_key(b, "actions");
    pb_c(b, '[');
    if (forgetting || where < 0) {
    } else if (lost_store || where == WHERE_ABSENT || where == WHERE_PURGED) {
        pb_str(b, "forget");
    } else if (busy) {
    } else if (where == WHERE_LIVE && p->state == PS_LIVE && pj_geti(d, "stores_online", 0) >= 1 && active >= 2) {
        pb_str(b, "drain");
    }
    pb_c(b, ']');
}
