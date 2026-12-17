/* dav_engine.c - direct in-process libokdisk.a bridge (see dav_engine.h). */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE 1
#endif
#include "dav_engine.h"
#include "dav_util.h"
#include "okd.h"
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

#define MARKER_REL ".okphotos/root.json"
#define MARKER_MAX (64u * 1024u)
#define SMALL_MEMFD_LIMIT (64u * 1024u)

static void set_err(de_err *e, const char *code, const char *msg) {
    if (!e) return;
    snprintf(e->code, sizeof e->code, "%.47s", code && *code ? code : "internal");
    snprintf(e->msg, sizeof e->msg, "%.199s", msg ? msg : "");
}

static void copy_ctx_err(de_err *e, const okd_ctx *c) {
    set_err(e, c->err.code[0] ? c->err.code : "internal", c->err.msg);
}

static int open_ro(okd_ctx *c, app *a, de_err *e) {
    memset(c, 0, sizeof *c);
    c->lock_fd = -1;
    jw_init(&c->out);
    buf_init(&c->warnings);
    if (!du_state_ok(a)) {
        set_err(e, "unavailable", "state directory is not ROOT/state");
        return -1;
    }
    if (ctx_open(c, a->state, 0, 0, DB_READ_STRICT) != 0) {
        copy_ctx_err(e, c);
        ctx_close(c);
        jw_free(&c->out);
        buf_free(&c->warnings);
        return -1;
    }
    if (db_exec(c, "PRAGMA temp_store=MEMORY") != 0) {
        copy_ctx_err(e, c);
        ctx_close(c);
        jw_free(&c->out);
        buf_free(&c->warnings);
        return -1;
    }
    return 0;
}

static int open_rw(okd_ctx *c, app *a, de_err *e) {
    memset(c, 0, sizeof *c);
    c->lock_fd = -1;
    jw_init(&c->out);
    buf_init(&c->warnings);
    if (!du_state_ok(a)) {
        set_err(e, "unavailable", "state directory is not ROOT/state");
        return -1;
    }
    if (ctx_open(c, a->state, 0, 1, 0) != 0) {
        copy_ctx_err(e, c);
        ctx_close(c);
        jw_free(&c->out);
        buf_free(&c->warnings);
        return -1;
    }
    return 0;
}

static void close_ctx(okd_ctx *c) {
    ctx_close(c);
    jw_free(&c->out);
    buf_free(&c->warnings);
}

static int parse_packed_mtime_sec(const char *attrs, int64_t *sec_out) {
    *sec_out = -1;
    if (!attrs || !*attrs) return 0;
    long long vals[4];
    if (attrs_parse(attrs, vals, 0) != 0 || vals[2] < 0) return 0;
    *sec_out = (int64_t)(vals[2] / 1000000000LL);
    return 1;
}

static char *cat2(const char *a, const char *b) {
    size_t la = strlen(a), lb = strlen(b);
    char *p = malloc(la + lb + 1);
    if (!p) return NULL;
    memcpy(p, a, la);
    memcpy(p + la, b, lb + 1);
    return p;
}

static int find_live_dir_by_name(okd_ctx *c, const char *name, okd_dir *out, de_err *e) {
    if (!name || !du_valid_segment(name, strlen(name))) {
        set_err(e, "not_found", "no such directory");
        return -1;
    }
    sqlite3_stmt *st = db_prep(c, "SELECT dir_id FROM dirs WHERE name=? AND trash_id=''");
    if (!st) { copy_ctx_err(e, c); return -1; }
    sqlite3_bind_text(st, 1, name, -1, SQLITE_TRANSIENT);
    char id[OKD_ID_HEX + 1] = "";
    int found = 0, row;
    while ((row = db_row(c, st, "dirs")) == 1) {
        const unsigned char *v = sqlite3_column_text(st, 0);
        if (v && is_hex_id((const char *)v, OKD_ID_HEX)) {
            if (!found) memcpy(id, v, OKD_ID_HEX + 1);
            found++;
        }
    }
    sqlite3_finalize(st);
    if (row < 0) { copy_ctx_err(e, c); return -1; }
    if (found != 1) {
        set_err(e, "not_found", found ? "ambiguous directory name" : "no such directory");
        return -1;
    }
    int lr = dir_load(c, id, out);
    if (lr < 0) { copy_ctx_err(e, c); return -1; }
    if (lr != 1 || out->trash_id[0]) {
        set_err(e, "not_found", "no such directory");
        return -1;
    }
    return 0;
}

static int prove_dir_read(okd_ctx *c, okd_dir *d, de_err *e) {
    okd_proof pf;
    if (proof_dir(c, d, PROOF_READ, &pf) != 0) {
        copy_ctx_err(e, c);
        return -1;
    }
    if (!pf.index_verified || !pf.head_proven) {
        set_err(e, "replica_unavailable", "the directory cannot be proven current now");
        return -1;
    }
    return 0;
}

/* ---------------- directories ---------------- */

int de_dirs(app *a, de_dir **out, size_t *n, de_err *e) {
    *out = NULL;
    *n = 0;
    okd_ctx c;
    if (open_ro(&c, a, e)) return -1;
    sqlite3_stmt *st = db_prep(&c, "SELECT dir_id, name FROM dirs WHERE trash_id='' ORDER BY name");
    if (!st) {
        copy_ctx_err(e, &c);
        close_ctx(&c);
        return -1;
    }
    size_t cap = 16, k = 0;
    de_dir *v = calloc(cap, sizeof *v);
    if (!v) {
        sqlite3_finalize(st);
        close_ctx(&c);
        set_err(e, "internal", "out of memory");
        return -1;
    }
    int row;
    while ((row = db_row(&c, st, "dirs")) == 1) {
        const char *id = (const char *)sqlite3_column_text(st, 0);
        const char *name = (const char *)sqlite3_column_text(st, 1);
        if (!id || !name || !du_is_hex(id, 32) || !du_valid_segment(name, strlen(name))) continue;
        if (k == cap) {
            cap *= 2;
            de_dir *nv = realloc(v, cap * sizeof *v);
            if (!nv) {
                sqlite3_finalize(st);
                close_ctx(&c);
                free(v);
                set_err(e, "internal", "out of memory");
                return -1;
            }
            v = nv;
        }
        memset(&v[k], 0, sizeof v[k]);
        memcpy(v[k].id, id, 33);
        snprintf(v[k].name, sizeof v[k].name, "%s", name);
        k++;
    }
    sqlite3_finalize(st);
    if (row < 0) {
        copy_ctx_err(e, &c);
        close_ctx(&c);
        free(v);
        return -1;
    }
    close_ctx(&c);
    *out = v;
    *n = k;
    return 0;
}

int de_find_dir(app *a, const char *name, char id[33], de_err *e) {
    okd_ctx c;
    if (open_ro(&c, a, e)) return -1;
    okd_dir d;
    int rc = find_live_dir_by_name(&c, name, &d, e);
    if (rc == 0) memcpy(id, d.id, 33);
    close_ctx(&c);
    return rc;
}

/* ---------------- listings & stats ---------------- */

void de_entries_free(de_entry *v, size_t n) {
    for (size_t i = 0; i < n; i++) free(v[i].name);
    free(v);
}

typedef struct {
    de_entry e;
    int explicit_folder;
} child_row;

static int cmp_child_row(const void *a, const void *b) {
    const child_row *x = a, *y = b;
    if (x->e.folder != y->e.folder) return y->e.folder - x->e.folder; /* folders first (tree.c) */
    int c = strcmp(x->e.name, y->e.name);
    return c ? c : y->explicit_folder - x->explicit_folder;
}

/* Immediate children of folder rel ("" = root) inside an already-proven live directory. */
static int list_in_ctx(okd_ctx *c, const char *dir_id, const char *rel, de_entry **out, size_t *nout, de_err *e) {
    *out = NULL;
    *nout = 0;
    const char *path = (rel && *rel) ? rel : NULL;
    char *lo = path ? cat2(path, "/") : NULL;
    char *hi = path ? cat2(path, "0") : NULL;
    if (path && (!lo || !hi)) {
        free(lo);
        free(hi);
        set_err(e, "internal", "out of memory");
        return -1;
    }
    size_t pl = lo ? strlen(lo) : 0;
    child_row *rows = NULL;
    size_t nr = 0, cap = 0;
    int rc = -1, row = 0;

    for (int pass = 0; pass < 2; pass++) {
        const char *sql = pass == 0
            ? (path ? "SELECT path, size, object, generation, attrs FROM entries WHERE dir_id=?1 AND deleted=0 AND path>=?2 AND path<?3"
                    : "SELECT path, size, object, generation, attrs FROM entries WHERE dir_id=?1 AND deleted=0")
            : (path ? "SELECT path, 0, '', generation, attrs FROM folders WHERE dir_id=?1 AND path>=?2 AND path<?3"
                    : "SELECT path, 0, '', generation, attrs FROM folders WHERE dir_id=?1");
        sqlite3_stmt *st = db_prep(c, sql);
        if (!st) { copy_ctx_err(e, c); goto out; }
        sqlite3_bind_text(st, 1, dir_id, -1, SQLITE_TRANSIENT);
        if (path) {
            sqlite3_bind_text(st, 2, lo, -1, SQLITE_TRANSIENT);
            sqlite3_bind_text(st, 3, hi, -1, SQLITE_TRANSIENT);
        }
        while ((row = db_row(c, st, pass ? "folders" : "entries")) == 1) {
            const char *p = (const char *)sqlite3_column_text(st, 0);
            if (!p || strlen(p) <= pl) continue;
            const char *rest = p + pl;
            const char *slash = strchr(rest, '/');
            size_t nl = slash ? (size_t)(slash - rest) : strlen(rest);
            if (!du_valid_segment(rest, nl)) {
                sqlite3_finalize(st);
                set_err(e, "internal", "unexpected engine listing");
                goto out;
            }
            if (nr == cap) {
                size_t ncap = cap ? cap * 2 : 64;
                child_row *nv = realloc(rows, ncap * sizeof *nv);
                if (!nv) {
                    sqlite3_finalize(st);
                    set_err(e, "internal", "out of memory");
                    goto out;
                }
                rows = nv;
                cap = ncap;
            }
            child_row *ch = &rows[nr];
            memset(ch, 0, sizeof *ch);
            ch->e.mtime = -1;
            ch->e.folder = pass == 1 || slash != NULL;
            ch->explicit_folder = pass == 1 && !slash;
            ch->e.name = strndup(rest, nl);
            if (!ch->e.name) {
                sqlite3_finalize(st);
                set_err(e, "internal", "out of memory");
                goto out;
            }
            if (!ch->e.folder) {
                long long sz = sqlite3_column_int64(st, 1);
                const char *sha = (const char *)sqlite3_column_text(st, 2);
                if (sz < 0 || !sha || !du_is_hex(sha, 64)) {
                    free(ch->e.name);
                    sqlite3_finalize(st);
                    set_err(e, "corrupt", "invalid index row");
                    goto out;
                }
                ch->e.size = (uint64_t)sz;
                memcpy(ch->e.sha, sha, 65);
            }
            if (!ch->e.folder || ch->explicit_folder) {
                ch->e.gen = sqlite3_column_int64(st, 3);
                const char *attrs = (const char *)sqlite3_column_text(st, 4);
                ch->e.has_mtime = parse_packed_mtime_sec(attrs, &ch->e.mtime);
            }
            nr++;
        }
        sqlite3_finalize(st);
        if (row < 0) { copy_ctx_err(e, c); goto out; }
    }

    if (nr) qsort(rows, nr, sizeof *rows, cmp_child_row);
    de_entry *v = calloc(nr ? nr : 1, sizeof *v);
    if (!v) {
        set_err(e, "internal", "out of memory");
        goto out;
    }
    size_t k = 0;
    for (size_t i = 0; i < nr; i++) {
        if (k && rows[i].e.folder && v[k - 1].folder && !strcmp(rows[i].e.name, v[k - 1].name)) {
            free(rows[i].e.name);
            rows[i].e.name = NULL;
            continue;
        }
        v[k++] = rows[i].e;
        rows[i].e.name = NULL;
    }
    *out = v;
    *nout = k;
    rc = 0;

out:
    for (size_t i = 0; i < nr; i++) free(rows[i].e.name);
    free(rows);
    free(lo);
    free(hi);
    return rc;
}

int de_list(app *a, const char *dir, const char *rel, de_entry **out, size_t *n, de_err *e) {
    *out = NULL;
    *n = 0;
    okd_ctx c;
    if (open_ro(&c, a, e)) return -1;
    okd_dir d;
    if (lookup_live_dir(&c, dir, &d)) {
        copy_ctx_err(e, &c);
        close_ctx(&c);
        return -1;
    }
    if (rel && *rel && !valid_logical_path(rel)) {
        set_err(e, "invalid_path", "invalid folder path");
        close_ctx(&c);
        return -1;
    }
    if (prove_dir_read(&c, &d, e)) {
        close_ctx(&c);
        return -1;
    }
    if (rel && *rel) {
        int f = tree_is_file(&c, d.id, rel);
        if (f < 0) { copy_ctx_err(e, &c); close_ctx(&c); return -1; }
        if (f) { set_err(e, "invalid_argument", "path is a file, not a folder"); close_ctx(&c); return -1; }
        int ex = tree_folder_exists(&c, d.id, rel);
        if (ex < 0) { copy_ctx_err(e, &c); close_ctx(&c); return -1; }
        if (!ex) { set_err(e, "not_found", "folder not found"); close_ctx(&c); return -1; }
    }
    int rc = list_in_ctx(&c, d.id, rel, out, n, e);
    close_ctx(&c);
    return rc;
}

static int stat_in_ctx(okd_ctx *c, const okd_dir *d, const char *rel, de_item *it, de_err *e) {
    memset(it, 0, sizeof *it);
    it->parent_ok = 1;
    it->mtime = -1;
    if (!rel || !*rel) {
        it->exists = 1;
        it->folder = 1;
        it->gen = d->head_gen;
        return 0;
    }
    if (!valid_logical_path(rel)) {
        set_err(e, "invalid_path", "invalid path");
        return -1;
    }
    sqlite3_stmt *q = db_prep(c, "SELECT object, size, generation, attrs, deleted FROM entries WHERE dir_id=? AND path=?");
    if (!q) { copy_ctx_err(e, c); return -1; }
    sqlite3_bind_text(q, 1, d->id, -1, SQLITE_TRANSIENT);
    sqlite3_bind_text(q, 2, rel, -1, SQLITE_TRANSIENT);
    int row = db_row(c, q, "entries");
    if (row < 0) {
        sqlite3_finalize(q);
        copy_ctx_err(e, c);
        return -1;
    }
    if (row == 1 && !sqlite3_column_int(q, 4)) {
        const char *obj = (const char *)sqlite3_column_text(q, 0);
        long long sz = sqlite3_column_int64(q, 1);
        long long gen = sqlite3_column_int64(q, 2);
        const char *attrs = (const char *)sqlite3_column_text(q, 3);
        if (!obj || !du_is_hex(obj, 64) || sz < 0) {
            sqlite3_finalize(q);
            set_err(e, "corrupt", "invalid catalog entry");
            return -1;
        }
        it->exists = 1;
        it->folder = 0;
        it->size = (uint64_t)sz;
        memcpy(it->sha, obj, 65);
        it->gen = gen;
        it->has_mtime = parse_packed_mtime_sec(attrs, &it->mtime);
        sqlite3_finalize(q);
        return 0;
    }
    sqlite3_finalize(q);

    int ex = tree_folder_exists(c, d->id, rel);
    if (ex < 0) { copy_ctx_err(e, c); return -1; }
    if (ex) {
        it->exists = 1;
        it->folder = 1;
        sqlite3_stmt *fq = db_prep(c, "SELECT generation, attrs FROM folders WHERE dir_id=? AND path=?");
        if (!fq) { copy_ctx_err(e, c); return -1; }
        sqlite3_bind_text(fq, 1, d->id, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(fq, 2, rel, -1, SQLITE_TRANSIENT);
        int frow = db_row(c, fq, "folders");
        if (frow < 0) {
            sqlite3_finalize(fq);
            copy_ctx_err(e, c);
            return -1;
        }
        if (frow == 1) {
            it->gen = sqlite3_column_int64(fq, 0);
            const char *attrs = (const char *)sqlite3_column_text(fq, 1);
            it->has_mtime = parse_packed_mtime_sec(attrs, &it->mtime);
        }
        sqlite3_finalize(fq);
        return 0;
    }

    /* Absent: check whether parent folder exists (needed by dav_transfer.c). */
    const char *slash = strrchr(rel, '/');
    if (slash) {
        char parent[DU_MAX_PATH + 1];
        size_t plen = (size_t)(slash - rel);
        if (plen >= sizeof parent) {
            it->parent_ok = 0;
            return 0;
        }
        memcpy(parent, rel, plen);
        parent[plen] = 0;
        int pf = tree_is_file(c, d->id, parent);
        if (pf < 0) { copy_ctx_err(e, c); return -1; }
        if (pf) {
            it->parent_ok = 0;
            return 0;
        }
        int pe = tree_folder_exists(c, d->id, parent);
        if (pe < 0) { copy_ctx_err(e, c); return -1; }
        it->parent_ok = pe ? 1 : 0;
    }
    return 0;
}

int de_stat(app *a, const char *dir, const char *rel, de_item *it, de_err *e) {
    memset(it, 0, sizeof *it);
    it->parent_ok = 1;
    it->mtime = -1;
    okd_ctx c;
    if (open_ro(&c, a, e)) return -1;
    okd_dir d;
    if (lookup_live_dir(&c, dir, &d)) {
        copy_ctx_err(e, &c);
        close_ctx(&c);
        return -1;
    }
    if (prove_dir_read(&c, &d, e)) {
        close_ctx(&c);
        return -1;
    }
    int rc = stat_in_ctx(&c, &d, rel, it, e);
    close_ctx(&c);
    return rc;
}

int de_lookup_dav(app *a, const char *top, const char *rel, int include_children, char dir_id[33],
                  de_item *self, de_entry **children, size_t *nchildren, de_err *e) {
    memset(self, 0, sizeof *self);
    self->parent_ok = 1;
    self->mtime = -1;
    if (dir_id) dir_id[0] = 0;
    if (children) *children = NULL;
    if (nchildren) *nchildren = 0;

    okd_ctx c;
    if (open_ro(&c, a, e)) return -1;
    okd_dir d;
    if (find_live_dir_by_name(&c, top, &d, e)) {
        close_ctx(&c);
        return -1;
    }
    if (dir_id) memcpy(dir_id, d.id, 33);
    if (prove_dir_read(&c, &d, e)) {
        close_ctx(&c);
        return -1;
    }
    int rc = stat_in_ctx(&c, &d, rel, self, e);
    if (rc == 0 && self->exists && self->folder && include_children && children && nchildren)
        rc = list_in_ctx(&c, d.id, rel, children, nchildren, e);
    close_ctx(&c);
    return rc;
}

/* ---------------- replica opening & verified reads ---------------- */

void de_open_res_close(de_open_res *r) {
    if (!r) return;
    for (int i = 0; i < r->nfds && i < DAV_MAX_REPLICAS; i++) {
        if (r->fds[i] >= 0) close(r->fds[i]);
        r->fds[i] = -1;
    }
    r->nfds = 0;
}

static void open_res_init(de_open_res *r) {
    memset(r, 0, sizeof *r);
    r->mtime = -1;
    for (int i = 0; i < DAV_MAX_REPLICAS; i++) r->fds[i] = -1;
}

static void open_replicas_in_ctx(okd_ctx *c, const okd_dir *d, const char *sha, uint64_t size,
                                 int fds_out[DAV_MAX_REPLICAS], int *nfds_out, int *saw_corrupt) {
    *nfds_out = 0;
    if (saw_corrupt) *saw_corrupt = 0;
    char obj_rel[128];
    object_rel(sha, obj_rel);
    for (int i = 0; i < d->nmembers && *nfds_out < DAV_MAX_REPLICAS; i++) {
        okd_store *s = ctx_store(c, d->members[i]);
        if (!s || !s->path || store_open(s, c->catalog_id, 1) != 0) continue;
        int ofd = openat(s->fd, obj_rel, O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC);
        if (ofd < 0) {
            if (errno == ELOOP && saw_corrupt) *saw_corrupt = 1;
            continue;
        }
        struct stat ost;
        if (fstat(ofd, &ost) != 0 || !S_ISREG(ost.st_mode) || (uint64_t)ost.st_size != size) {
            if (saw_corrupt) *saw_corrupt = 1;
            close(ofd);
            continue;
        }
        fds_out[(*nfds_out)++] = ofd;
    }
}

int de_open_replicas_from_stores(const int *store_fds, int nstore_fds, const char *sha, uint64_t size,
                                 int fds_out[DAV_MAX_REPLICAS], int *saw_corrupt) {
    int n = 0;
    if (saw_corrupt) *saw_corrupt = 0;
    char obj_rel[128];
    object_rel(sha, obj_rel);
    for (int i = 0; i < nstore_fds && n < DAV_MAX_REPLICAS; i++) {
        if (store_fds[i] < 0) continue;
        int ofd = openat(store_fds[i], obj_rel, O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC);
        if (ofd < 0) {
            if (errno == ELOOP && saw_corrupt) *saw_corrupt = 1;
            continue;
        }
        struct stat ost;
        if (fstat(ofd, &ost) != 0 || !S_ISREG(ost.st_mode) || (uint64_t)ost.st_size != size) {
            if (saw_corrupt) *saw_corrupt = 1;
            close(ofd);
            continue;
        }
        fds_out[n++] = ofd;
    }
    return n;
}

static int open_file_in_ctx(okd_ctx *c, okd_dir *d, const char *rel, int open_fds, de_open_res *out, de_err *e) {
    open_res_init(out);
    memcpy(out->catalog_id, c->catalog_id, 33);
    memcpy(out->dir_id, d->id, 33);
    de_item it;
    if (stat_in_ctx(c, d, rel, &it, e)) return -1;
    out->exists = it.exists;
    out->folder = it.folder;
    out->size = it.size;
    memcpy(out->sha, it.sha, 65);
    out->has_mtime = it.has_mtime;
    out->mtime = it.mtime;
    out->gen = it.gen;
    if (open_fds && out->exists && !out->folder) {
        open_replicas_in_ctx(c, d, out->sha, out->size, out->fds, &out->nfds, &out->saw_corrupt);
    }
    return 0;
}

int de_open_file(app *a, const char *dir_id, const char *rel, int open_fds, de_open_res *out, de_err *e) {
    open_res_init(out);
    okd_ctx c;
    if (open_ro(&c, a, e)) return -1;
    okd_dir d;
    if (lookup_live_dir(&c, dir_id, &d)) {
        copy_ctx_err(e, &c);
        close_ctx(&c);
        return -1;
    }
    if (prove_dir_read(&c, &d, e)) {
        close_ctx(&c);
        return -1;
    }
    int rc = open_file_in_ctx(&c, &d, rel, open_fds, out, e);
    close_ctx(&c);
    return rc;
}

int de_open_dav_file(app *a, const char *top, const char *rel, int open_fds, de_open_res *out, de_err *e) {
    open_res_init(out);
    okd_ctx c;
    if (open_ro(&c, a, e)) return -1;
    okd_dir d;
    if (find_live_dir_by_name(&c, top, &d, e)) {
        close_ctx(&c);
        return -1;
    }
    if (prove_dir_read(&c, &d, e)) {
        close_ctx(&c);
        return -1;
    }
    int rc = open_file_in_ctx(&c, &d, rel, open_fds, out, e);
    close_ctx(&c);
    return rc;
}

int de_read_mem(app *a, const char *dir_id, const char *rel, uint64_t max_bytes,
                char **buf_out, size_t *len_out, char sha_out[65], de_err *e) {
    *buf_out = NULL;
    *len_out = 0;
    if (sha_out) sha_out[0] = 0;

    de_open_res r;
    if (de_open_file(a, dir_id, rel, 1, &r, e)) return -1;
    if (!r.exists || r.folder) {
        de_open_res_close(&r);
        set_err(e, "not_found", "file not found");
        return -1;
    }
    if (r.size > max_bytes) {
        de_open_res_close(&r);
        set_err(e, "too_large", "file exceeds memory limit");
        return -1;
    }
    if (r.nfds == 0) {
        de_open_res_close(&r);
        set_err(e, r.saw_corrupt ? "corrupt" : "replica_unavailable", "no readable replica available");
        return -1;
    }
    char *buf = malloc((size_t)r.size + 1);
    if (!buf) {
        de_open_res_close(&r);
        set_err(e, "internal", "out of memory");
        return -1;
    }
    int rc = dav_read_verified_mem(a->state, r.catalog_id, r.sha, r.size, 0, r.size, r.fds, r.nfds, buf);
    r.nfds = 0;
    if (rc != 0) {
        free(buf);
        set_err(e, "corrupt", "all replicas failed verification");
        return -1;
    }
    buf[r.size] = 0;
    *buf_out = buf;
    *len_out = (size_t)r.size;
    if (sha_out) memcpy(sha_out, r.sha, 65);
    return 0;
}

void de_get_close(app *a, int fd, long long reserved) {
    if (fd >= 0) close(fd);
    if (reserved >= 0) app_transfer_release(a, reserved, 0);
}

int de_get(app *a, const char *dir, const char *rel, uint64_t expected_size, uint64_t max, int *fd, uint64_t *size,
           char sha[65], long long *reserved_out, de_err *e) {
    *fd = -1;
    *reserved_out = -1;
    if (expected_size > max || expected_size > (uint64_t)LLONG_MAX) {
        set_err(e, "too_large", "file is larger than this server stages");
        return -1;
    }
    de_open_res r;
    if (de_open_file(a, dir, rel, 1, &r, e)) return -1;
    if (!r.exists || r.folder) {
        de_open_res_close(&r);
        set_err(e, "not_found", "file not found");
        return -1;
    }
    if (r.size > max || r.size > (uint64_t)LLONG_MAX) {
        de_open_res_close(&r);
        set_err(e, "too_large", "file is larger than this server stages");
        return -1;
    }
    if (r.nfds == 0) {
        de_open_res_close(&r);
        set_err(e, r.saw_corrupt ? "corrupt" : "replica_unavailable", "no readable replica available");
        return -1;
    }
    int use_memfd = r.size <= SMALL_MEMFD_LIMIT;
    int rc = dav_stage_verified_fd(a, a->state, r.catalog_id, r.sha, r.size, 0, r.size, 0, use_memfd,
                                   r.fds, r.nfds, fd, reserved_out, e->code, e->msg);
    r.nfds = 0;
    if (rc != 0) return -1;
    *size = r.size;
    memcpy(sha, r.sha, 65);
    return 0;
}

/* ---------------- single-open OKPhotos direct API helpers ---------------- */

static int join_prefix(const char *prefix, const char *rel, char *out, size_t cap) {
    if (!rel || !*rel) return snprintf(out, cap, "%s", prefix ? prefix : "") >= (int)cap ? -1 : 0;
    if (!prefix || !*prefix) return snprintf(out, cap, "%s", rel) >= (int)cap ? -1 : 0;
    return du_join(out, cap, prefix, rel);
}

/* Verify plain top directory, proof_dir, optional prefix folder, and optional marker in RAM — all
 * inside ONE open_ro context. Returns 0 on success; on failure sets *not_plain or *root_offline. */
static int direct_root_in_ctx(okd_ctx *c, app *a, const char *top, const char *prefix,
                              int check_marker, de_marker_fn marker_ok, void *marker_ctx,
                              okd_dir *d_out, int *not_plain, int *root_offline, de_err *e) {
    *not_plain = 0;
    *root_offline = 0;
    if (find_live_dir_by_name(c, top, d_out, e)) {
        if (!strcmp(e->code, "not_found")) *not_plain = 1;
        else *root_offline = 1;
        return -1;
    }
    if (prove_dir_read(c, d_out, e)) {
        *root_offline = 1;
        return -1;
    }
    if (prefix && *prefix) {
        if (!valid_logical_path(prefix) || tree_folder_exists(c, d_out->id, prefix) != 1) {
            *root_offline = 1;
            set_err(e, "unavailable", "root prefix unavailable");
            return -1;
        }
    }
    if (check_marker) {
        char mrel[DU_MAX_PATH + 1];
        if (join_prefix(prefix, MARKER_REL, mrel, sizeof mrel)) {
            *root_offline = 1;
            set_err(e, "unavailable", "marker path too long");
            return -1;
        }
        de_open_res mr;
        if (open_file_in_ctx(c, d_out, mrel, 1, &mr, e) || !mr.exists || mr.folder || mr.size > MARKER_MAX ||
            mr.nfds == 0) {
            de_open_res_close(&mr);
            *root_offline = 1;
            set_err(e, "unavailable", "root marker unavailable");
            return -1;
        }
        char *buf = malloc((size_t)mr.size + 1);
        if (!buf) {
            de_open_res_close(&mr);
            *root_offline = 1;
            set_err(e, "internal", "out of memory");
            return -1;
        }
        int vrc = dav_read_verified_mem(a->state, mr.catalog_id, mr.sha, mr.size, 0, mr.size, mr.fds, mr.nfds, buf);
        mr.nfds = 0;
        if (vrc != 0) {
            free(buf);
            *root_offline = 1;
            set_err(e, "unavailable", "root marker corrupt");
            return -1;
        }
        buf[mr.size] = 0;
        int ok = marker_ok ? marker_ok(buf, (size_t)mr.size, marker_ctx) : 1;
        free(buf);
        if (!ok) {
            *root_offline = 1;
            set_err(e, "unavailable", "root marker mismatch");
            return -1;
        }
    }
    return 0;
}

int de_direct_stat(app *a, const char *top, const char *prefix, const char *rel,
                   int check_marker, de_marker_fn marker_ok, void *marker_ctx,
                   char dir_id[33], de_item *it, int *not_plain, int *root_offline, de_err *e) {
    memset(it, 0, sizeof *it);
    it->parent_ok = 1;
    it->mtime = -1;
    *not_plain = 0;
    *root_offline = 0;
    okd_ctx c;
    if (open_ro(&c, a, e)) { *root_offline = 1; return -1; }
    okd_dir d;
    if (direct_root_in_ctx(&c, a, top, prefix, check_marker, marker_ok, marker_ctx, &d, not_plain, root_offline, e)) {
        close_ctx(&c);
        return -1;
    }
    if (dir_id) memcpy(dir_id, d.id, 33);
    char f[DU_MAX_PATH + 1];
    if (join_prefix(prefix, rel, f, sizeof f)) {
        close_ctx(&c);
        set_err(e, "invalid_path", "path too long");
        return -1;
    }
    int rc = stat_in_ctx(&c, &d, f, it, e);
    close_ctx(&c);
    return rc;
}

int de_direct_open(app *a, const char *top, const char *prefix, const char *rel,
                   int check_marker, de_marker_fn marker_ok, void *marker_ctx,
                   int open_fds, de_open_res *out, int *not_plain, int *root_offline, de_err *e) {
    open_res_init(out);
    *not_plain = 0;
    *root_offline = 0;
    okd_ctx c;
    if (open_ro(&c, a, e)) { *root_offline = 1; return -1; }
    okd_dir d;
    if (direct_root_in_ctx(&c, a, top, prefix, check_marker, marker_ok, marker_ctx, &d, not_plain, root_offline, e)) {
        close_ctx(&c);
        return -1;
    }
    char f[DU_MAX_PATH + 1];
    if (join_prefix(prefix, rel, f, sizeof f)) {
        close_ctx(&c);
        set_err(e, "invalid_path", "path too long");
        return -1;
    }
    int rc = open_file_in_ctx(&c, &d, f, open_fds, out, e);
    close_ctx(&c);
    return rc;
}

int de_direct_walk(app *a, const char *top, const char *prefix, const char *rel,
                   int check_marker, de_marker_fn marker_ok, void *marker_ctx,
                   char dir_id[33], de_walk_fn cb, void *cb_ctx,
                   int *not_plain, int *root_offline, de_err *e) {
    *not_plain = 0;
    *root_offline = 0;
    okd_ctx c;
    if (open_ro(&c, a, e)) { *root_offline = 1; return -1; }
    okd_dir d;
    if (direct_root_in_ctx(&c, a, top, prefix, check_marker, marker_ok, marker_ctx, &d, not_plain, root_offline, e)) {
        close_ctx(&c);
        return -1;
    }
    if (dir_id) memcpy(dir_id, d.id, 33);

    char base[DU_MAX_PATH + 1];
    if (join_prefix(prefix, rel, base, sizeof base)) {
        close_ctx(&c);
        set_err(e, "invalid_path", "path too long");
        return -1;
    }
    if (rel && *rel) {
        de_item it;
        if (stat_in_ctx(&c, &d, base, &it, e)) { close_ctx(&c); return -1; }
        if (!it.exists) { close_ctx(&c); set_err(e, "not_found", "folder not found"); return -1; }
        if (!it.folder) { close_ctx(&c); set_err(e, "invalid_path", "walk target is a file"); return -1; }
    }

    char *lo = *base ? cat2(base, "/") : NULL;
    char *hi = *base ? cat2(base, "0") : NULL;
    if (*base && (!lo || !hi)) {
        free(lo);
        free(hi);
        close_ctx(&c);
        set_err(e, "internal", "out of memory");
        return -1;
    }
    size_t strip = (prefix && *prefix) ? strlen(prefix) + 1 : 0;
    const char *sql = *base
        ? "SELECT path, size, attrs FROM entries WHERE dir_id=?1 AND deleted=0 AND path>=?2 AND path<?3 ORDER BY path"
        : "SELECT path, size, attrs FROM entries WHERE dir_id=?1 AND deleted=0 ORDER BY path";
    sqlite3_stmt *st = db_prep(&c, sql);
    if (!st) {
        copy_ctx_err(e, &c);
        free(lo);
        free(hi);
        close_ctx(&c);
        return -1;
    }
    sqlite3_bind_text(st, 1, d.id, -1, SQLITE_TRANSIENT);
    if (*base) {
        sqlite3_bind_text(st, 2, lo, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(st, 3, hi, -1, SQLITE_TRANSIENT);
    }
    int row, rc = 0;
    while ((row = db_row(&c, st, "entries")) == 1) {
        const char *p = (const char *)sqlite3_column_text(st, 0);
        long long sz = sqlite3_column_int64(st, 1);
        const char *attrs = (const char *)sqlite3_column_text(st, 2);
        if (!p || strlen(p) <= strip || sz < 0) continue;
        int64_t mtime = -1;
        int has_mtime = parse_packed_mtime_sec(attrs, &mtime);
        if (cb(p + strip, (uint64_t)sz, has_mtime, mtime, cb_ctx) != 0) {
            set_err(e, "io_error", "walk output limit exceeded");
            rc = -1;
            break;
        }
    }
    sqlite3_finalize(st);
    if (rc == 0 && row < 0) {
        copy_ctx_err(e, &c);
        rc = -1;
    }
    free(lo);
    free(hi);
    close_ctx(&c);
    return rc;
}

static int cmp_str_ptr(const void *a, const void *b) {
    return strcmp(*(const char *const *)a, *(const char *const *)b);
}

int de_direct_batch_prepare(app *a, const char *top, const char *prefix,
                            int check_marker, de_marker_fn marker_ok, void *marker_ctx,
                            int ranged, const char *dirp, const char *from, const char *to, size_t limit,
                            de_batch_item *items, size_t *nitems, int *more_out,
                            char catalog_id[33], char dir_id[33],
                            int store_fds[DAV_MAX_REPLICAS], int *nstore_fds,
                            int *not_plain, int *root_offline, de_err *e) {
    *not_plain = 0;
    *root_offline = 0;
    *nstore_fds = 0;
    if (more_out) *more_out = 0;
    for (int i = 0; i < DAV_MAX_REPLICAS; i++) store_fds[i] = -1;

    okd_ctx c;
    if (open_ro(&c, a, e)) { *root_offline = 1; return -1; }
    okd_dir d;
    if (direct_root_in_ctx(&c, a, top, prefix, check_marker, marker_ok, marker_ctx, &d, not_plain, root_offline, e)) {
        close_ctx(&c);
        return -1;
    }
    if (catalog_id) memcpy(catalog_id, c.catalog_id, 33);
    if (dir_id) memcpy(dir_id, d.id, 33);

    if (ranged) {
        *nitems = 0;
        char fdir[DU_MAX_PATH + 1];
        if (join_prefix(prefix, dirp, fdir, sizeof fdir)) {
            close_ctx(&c);
            set_err(e, "invalid_path", "path too long");
            return -1;
        }
        if (dirp && *dirp) {
            de_item dit;
            if (stat_in_ctx(&c, &d, fdir, &dit, e)) { close_ctx(&c); return -1; }
            if (!dit.exists) { close_ctx(&c); set_err(e, "not_found", "folder not found"); return -1; }
            if (!dit.folder) { close_ctx(&c); set_err(e, "invalid_path", "directory is a file"); return -1; }
        }
        de_entry *ents = NULL;
        size_t ne = 0;
        if (list_in_ctx(&c, d.id, fdir, &ents, &ne, e)) { close_ctx(&c); return -1; }
        char **names = calloc(ne ? ne : 1, sizeof *names);
        if (!names) {
            de_entries_free(ents, ne);
            close_ctx(&c);
            set_err(e, "internal", "out of memory");
            return -1;
        }
        size_t nn = 0;
        for (size_t i = 0; i < ne; i++)
            if (!ents[i].folder && strcmp(ents[i].name, from) >= 0 && strcmp(ents[i].name, to) <= 0)
                names[nn++] = ents[i].name;
        if (nn) qsort(names, nn, sizeof *names, cmp_str_ptr);
        if (more_out) *more_out = nn > limit;
        for (size_t i = 0; i < nn && i < limit; i++) {
            char p[DU_MAX_PATH + 1];
            if (du_join(p, sizeof p, dirp, names[i]) || !(items[*nitems].path = strdup(p))) {
                free(names);
                de_entries_free(ents, ne);
                close_ctx(&c);
                set_err(e, "invalid_path", "path too long");
                return -1;
            }
            (*nitems)++;
        }
        free(names);
        de_entries_free(ents, ne);
    }

    /* Point-lookup metadata for every requested path in this single open_ro snapshot. */
    for (size_t i = 0; i < *nitems; i++) {
        char f[DU_MAX_PATH + 1];
        if (join_prefix(prefix, items[i].path, f, sizeof f)) {
            items[i].err = "invalid";
            continue;
        }
        de_item st;
        de_err ie;
        if (stat_in_ctx(&c, &d, f, &st, &ie)) {
            items[i].err = de_direct_read_code(ie.code);
            continue;
        }
        if (!st.exists) {
            items[i].err = "missing";
            items[i].missing = 1;
            continue;
        }
        items[i].exists = 1;
        items[i].folder = st.folder;
        if (st.folder) {
            items[i].err = "invalid";
            continue;
        }
        items[i].size = st.size;
        memcpy(items[i].sha, st.sha, 65);
    }

    /* Dup already-opened/verified store root dirfds so SQLite can close immediately while the
     * caller opens/verifies one file at a time (at most R+1 open fds total). */
    for (int i = 0; i < d.nmembers && *nstore_fds < DAV_MAX_REPLICAS; i++) {
        okd_store *s = ctx_store(&c, d.members[i]);
        if (!s || !s->path || store_open(s, c.catalog_id, 1) != 0) continue;
        int dfd = fcntl(s->fd, F_DUPFD_CLOEXEC, 0);
        if (dfd >= 0) store_fds[(*nstore_fds)++] = dfd;
    }

    close_ctx(&c);
    return 0;
}

/* ---------------- mutations (direct op_* calls, zero stage_copy / extra fsync) ---------------- */

static int u64_of(const dj *v, uint64_t *out) {
    long long x;
    if (dj_int(v, &x) || x < 0) return -1;
    *out = (uint64_t)x;
    return 0;
}

static dj *parse_ctx_out(const okd_ctx *c) {
    size_t len = c->out.b.len;
    char *s = malloc(len + 3);
    if (!s) return NULL;
    s[0] = '{';
    if (len) memcpy(s + 1, c->out.b.p, len);
    s[len + 1] = '}';
    s[len + 2] = 0;
    dj *doc = dj_parse(s, len + 2);
    free(s);
    return doc;
}

static void attrs_of(int64_t ns, char out[48]) { snprintf(out, 48, "-1:-1:%lld", (long long)ns); }

int de_put_mtime(app *a, const char *dir, const char *rel, int src_fd, uint64_t n, int create_only, int64_t mtime_ns,
                 de_put_result *out, de_err *e) {
    if (n > (uint64_t)LLONG_MAX) {
        set_err(e, "too_large", "file is larger than this server stages");
        return -1;
    }
    char sdir[PATH_MAX];
    if (du_stage_dir(a, sdir, sizeof sdir)) {
        set_err(e, "io_error", "cannot prepare a staging directory");
        return -1;
    }
    char bcode[48] = "", bmsg[200] = "";
    if (app_transfer_acquire(a, sdir, (long long)n, 0, NULL, bcode, sizeof bcode, bmsg, sizeof bmsg)) {
        set_err(e, bcode[0] ? bcode : "no_space", bmsg[0] ? bmsg : "not enough local temp space");
        return -1;
    }

    int use_fd = src_fd;
    int owned_empty = -1;
    if (n == 0) {
        owned_empty = du_open_memfd(a);
        if (owned_empty < 0) {
            app_transfer_release(a, (long long)n, 0);
            set_err(e, "io_error", "cannot create empty upload fd");
            return -1;
        }
        use_fd = owned_empty;
    } else {
        struct stat st;
        if (src_fd < 0 || fstat(src_fd, &st) != 0 || !S_ISREG(st.st_mode) || (uint64_t)st.st_size != n) {
            app_transfer_release(a, (long long)n, 0);
            set_err(e, "io_error", "upload body size mismatch");
            return -1;
        }
    }

    okd_ctx c;
    if (open_rw(&c, a, e)) {
        if (owned_empty >= 0) close(owned_empty);
        app_transfer_release(a, (long long)n, 0);
        return -1;
    }

    char attrs[48];
    const char *put_attrs = NULL;
    if (create_only && mtime_ns >= 0) {
        attrs_of(mtime_ns, attrs);
        put_attrs = attrs;
    }
    int rc = op_put_fd(&c, dir, rel, use_fd, NULL, create_only ? 1 : 0, put_attrs);
    if (owned_empty >= 0) close(owned_empty);
    app_transfer_release(a, (long long)n, 0);

    if (rc != 0) {
        copy_ctx_err(e, &c);
        close_ctx(&c);
        return -1;
    }

    de_put_result r;
    memset(&r, 0, sizeof r);
    r.size = UINT64_MAX;
    dj *doc = parse_ctx_out(&c);
    close_ctx(&c);
    if (!doc || doc->t != DJ_OBJ) {
        dj_free(doc);
        set_err(e, "internal", "invalid engine put output");
        return -1;
    }
    const char *sha = dj_str(dj_get(doc, "sha256"));
    if (sha && du_is_hex(sha, 64)) memcpy(r.sha, sha, 65);
    if (u64_of(dj_get(doc, "size"), &r.size)) r.size = UINT64_MAX;
    if (dj_int(dj_get(doc, "generation"), &r.gen)) r.gen = 0;
    dj_free(doc);

    if (!create_only && mtime_ns >= 0 && de_setattrs(a, dir, rel, 0, mtime_ns, r.gen, e)) return -1;
    if (out) *out = r;
    return 0;
}

int de_put_fd(app *a, const char *dir, const char *rel, int src_fd, uint64_t n, const char *cmd, de_err *e) {
    int create_only = cmd && !strcmp(cmd, "put-if-absent");
    return de_put_mtime(a, dir, rel, src_fd, n, create_only, -1, NULL, e);
}

int de_setattrs(app *a, const char *dir, const char *rel, int folder, int64_t mtime_ns, long long guard, de_err *e) {
    okd_ctx c;
    if (open_rw(&c, a, e)) return -1;
    char attrs[48], g[24] = "";
    attrs_of(mtime_ns, attrs);
    if (guard > 0) snprintf(g, sizeof g, "%lld", guard);
    int rc = op_setattrs(&c, dir, rel, folder ? "folder" : "file", attrs, g, NULL, NULL, NULL);
    if (rc != 0) copy_ctx_err(e, &c);
    close_ctx(&c);
    return rc ? -1 : 0;
}

int de_folder_create(app *a, const char *dir, const char *rel, int64_t mtime_ns, de_err *e) {
    okd_ctx c;
    if (open_rw(&c, a, e)) return -1;
    char attrs[48];
    const char *ap = NULL;
    if (mtime_ns >= 0) {
        attrs_of(mtime_ns, attrs);
        ap = attrs;
    }
    int rc = op_folder_create(&c, dir, rel, ap);
    if (rc != 0) copy_ctx_err(e, &c);
    close_ctx(&c);
    return rc ? -1 : 0;
}

int de_delete(app *a, const char *dir, const char *rel, int folder, char *trash_id, de_err *e) {
    okd_ctx c;
    if (open_rw(&c, a, e)) return -1;
    int rc = folder ? op_folder_delete(&c, dir, rel) : op_delete(&c, dir, rel);
    if (rc != 0) {
        copy_ctx_err(e, &c);
        close_ctx(&c);
        return -1;
    }
    if (trash_id) {
        dj *doc = parse_ctx_out(&c);
        const char *t = doc ? dj_str(dj_get(doc, "trash_id")) : NULL;
        snprintf(trash_id, 65, "%s", t && strlen(t) < 65 ? t : "");
        dj_free(doc);
    }
    close_ctx(&c);
    return 0;
}

int de_trash_restore(app *a, const char *id, const char *target, de_err *e) {
    okd_ctx c;
    if (open_rw(&c, a, e)) return -1;
    int rc = op_trash_restore(&c, id, target && *target ? target : NULL);
    if (rc != 0) copy_ctx_err(e, &c);
    close_ctx(&c);
    return rc ? -1 : 0;
}

int de_move(app *a, const char *dir, const char *src, const char *dst, de_err *e) {
    okd_ctx c;
    if (open_rw(&c, a, e)) return -1;
    int rc = op_move(&c, dir, src, dst);
    if (rc != 0) copy_ctx_err(e, &c);
    close_ctx(&c);
    return rc ? -1 : 0;
}

int de_rmdir(app *a, const char *dir, const char *rel, de_err *e) {
    okd_ctx c;
    if (open_rw(&c, a, e)) return -1;
    int rc = op_rmdir(&c, dir, rel);
    if (rc != 0) copy_ctx_err(e, &c);
    close_ctx(&c);
    return rc ? -1 : 0;
}

int de_cmd(app *a, de_err *e, int argc, const char *const *argv) {
    if (argc == 4 && !strcmp(argv[0], "move")) return de_move(a, argv[1], argv[2], argv[3], e);
    if (argc == 3 && !strcmp(argv[0], "rmdir")) return de_rmdir(a, argv[1], argv[2], e);
    if (argc == 3 && !strcmp(argv[0], "folder-create")) return de_folder_create(a, argv[1], argv[2], -1, e);
    if (argc == 3 && !strcmp(argv[0], "delete")) return de_delete(a, argv[1], argv[2], 0, NULL, e);
    if (argc == 3 && !strcmp(argv[0], "folder-delete")) return de_delete(a, argv[1], argv[2], 1, NULL, e);

    /* Fallback for any other command. */
    if (!du_state_ok(a)) {
        set_err(e, "unavailable", "state directory is not ROOT/state");
        return -1;
    }
    char *args[16];
    if (argc < 1 || argc > 16) {
        set_err(e, "internal", "bad engine call");
        return -1;
    }
    for (int i = 0; i < argc; i++) args[i] = (char *)argv[i];
    int code = 0;
    char *out = okd_execute(a->state, argc, args, &code);
    if (!out) {
        set_err(e, "internal", "engine out of memory");
        return -1;
    }
    dj *doc = dj_parse(out, strlen(out));
    free(out);
    if (!doc || doc->t != DJ_OBJ) {
        dj_free(doc);
        set_err(e, "internal", "engine reply is not a JSON object");
        return -1;
    }
    if (dj_true(dj_get(doc, "ok"))) {
        dj_free(doc);
        return 0;
    }
    const char *c = dj_str(dj_get(doc, "error")), *m = dj_str(dj_get(doc, "message"));
    set_err(e, c && *c ? c : "internal", m);
    dj_free(doc);
    return -1;
}

/* ---------------- HTTP / direct status mapping ---------------- */

static int is(const char *c, const char *const *v) {
    for (; *v; v++)
        if (!strcmp(c, *v)) return 1;
    return 0;
}

/* err_to_http_write of linux/dav/core_bridge.c (local codes: io_error 500, internal 500). */
int de_http_status(const char *c) {
    static const char *const s413[] = {"too_large", NULL}, *const s412[] = {"precondition_failed", "not_sync", NULL},
                             *const s404[] = {"not_found", "dir_not_found", NULL},
                             *const s409[] = {"not_directory", "is_directory", "conflict", "exists", "not_empty", NULL},
                             *const s400[] = {"invalid_path", "invalid_argument", "unsafe_path", "usage", NULL},
                             *const s403[] = {"refused", NULL},
                             *const s507[] = {"insufficient_storage", "no_space", "staging_limit", NULL},
                             *const s503[] = {"replica_unavailable", "replica_stale", "insufficient_stores", "locked",
                                              "in_doubt", "frozen", "read_only", "not_initialized", "unavailable",
                                              "busy", NULL};
    if (!c || !*c) return 500;
    if (is(c, s413)) return 413;
    if (is(c, s412)) return 412;
    if (is(c, s404)) return 404;
    if (is(c, s409)) return 409;
    if (is(c, s400)) return 400;
    if (is(c, s403)) return 403;
    if (is(c, s507)) return 507;
    if (is(c, s503)) return 503;
    return 500;
}

/* err_to_http_read: a browse of a file is "invalid_argument" there, so 404. */
int de_http_read(const char *c) {
    if (!c || !*c) return 500;
    if (!strcmp(c, "not_found") || !strcmp(c, "dir_not_found") || !strcmp(c, "invalid_argument")) return 404;
    if (!strcmp(c, "conflict")) return 409;
    if (!strcmp(c, "no_space") || !strcmp(c, "insufficient_storage")) return 507;
    if (!strcmp(c, "io_error") || !strcmp(c, "corrupt") || !strcmp(c, "internal")) return 500;
    if (!strcmp(c, "too_large")) return 413; /* local: larger than this server stages */
    if (!strcmp(c, "invalid_path") || !strcmp(c, "usage")) return 400;
    return 503;
}

static const char *direct_of(int st) {
    switch (st) {
    case 400: case 413: return "invalid";
    case 403: return "readonly";
    case 404: return "missing";
    case 409: case 412: return "exists";
    case 503: return "offline";
    }
    return "io";
}

const char *de_direct_read_code(const char *c) { return direct_of(de_http_read(c)); }

const char *de_direct_code(const char *c) {
    switch (de_http_status(c)) {
    case 400: case 413: return "invalid";
    case 403: return "readonly";
    case 404: return "missing";
    case 409: case 412: return "exists";
    case 503: return "offline";
    }
    return "io";
}
