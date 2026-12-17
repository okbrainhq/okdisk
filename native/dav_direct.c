/* dav_direct.c - the OKPhotos direct API on the native engine (see dav_direct.h).
 *
 * Mirrors linux/dav/direct.go, direct_write.go and direct_batch.go: request parsing, the root and
 * marker checks, reads (stat, file, hash, walk, batch) and writes (init, mkdir, put, replace,
 * rename, remove, rmdir). A root in a shared directory is read through the pool module (holder per
 * item, merged listings; no member directory is ever named) and written as direct_write.go does
 * over pool_write.go: the pool module places a new file or folder, a change goes to the member
 * holding the path, rmdir runs through the pool journal (pool_share_write.c). `file` always sends the
 * whole file (200), as direct.go, which ignores Range. Writes additionally need the
 * write gate (du_writes_enabled) and pass the share's DAV lock checks under the equivalent verb
 * (dav_meta.h; a locked path is "readonly"); rename and remove keep locks and dead properties
 * coherent. stat and walk report the catalog's modification time (-1 without one). Every reply
 * carries X-OKDisk-API: 1. Gaps: the list at the top of dav.c and native/DAV.md. */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "dav_direct.h"
#include "net_service.h"
#include "dav_engine.h"
#include "dav_json.h"
#include "dav_meta.h"
#include "dav_util.h"
#include "pool_api.h"
#include <errno.h>
#include <limits.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <sys/random.h>
#include <unistd.h>

#define MARKER_PATH ".okphotos/root.json"
#define MARKER_LIMIT (64 * 1024)
#define BATCH_MAX_FILES 128
#define BATCH_MAX_PAYLOAD ((uint64_t)16 << 20)
#define BATCH_MAX_BODY (1 << 20)
#define WALK_MAX_BYTES ((size_t)64 << 20)

typedef struct {
    app *a;
    const ok_request *req;
    ok_response *res;
    const char *op;
    int write;               /* a mutation (batch is a POST with read semantics) */
    char top[DU_MAX_SEGMENT + 1];
    char prefix[DU_MAX_PATH + 1];  /* folder inside the directory ("" = the directory) */
    char path[DU_MAX_PATH + 1];    /* root-relative */
    char to[DU_MAX_PATH + 1];      /* root-relative (rename) */
    char library[64], role[16];
    char dir[33];                  /* pinned by check_root (a shared directory: its pool id) */
    int pool;                      /* the root is in a shared directory (pool_share.c, pool_share_write.c) */
    int known_top;                 /* set by authorize() on share listener */
    int known_pool;
    char known_id[33];
    pool_sw *w;                    /* a write inside a shared directory: poolBegin's handle */
    uint64_t body_len;
} dreq;

/* ---------------- where an item lives ----------------
 * A plain directory: r->dir itself. A shared directory (pool_api.h "share"): the member that holds
 * the item, found through the pool module (a file's holder, the lowest-seq member of a folder),
 * read under data_mu like every pool change, so a holder cannot move meanwhile (Go: the pool
 * journal sequence retry in direct.go). Member directories are never named in a reply. */

static int r_stat(dreq *r, const char *f, de_item *it, de_err *e) {
    if (!r->pool) return de_stat(r->a, r->dir, f, it, e);
    pool_share_item pi;
    int st = pool_share_locate(r->dir, f, &pi);
    memset(it, 0, sizeof *it);
    it->mtime = -1;
    if (st == 404) return 0; /* not there: exists = 0 */
    if (st || (!pi.folder && !pi.available)) {
        snprintf(e->code, sizeof e->code, "%s", st == 400 ? "invalid_path" : st == 409 ? "conflict" : "unavailable");
        snprintf(e->msg, sizeof e->msg, "shared directory item unavailable");
        return -1;
    }
    return de_stat(r->a, pi.member, f, it, e);
}

/* The directory (or member) to read the file at F from; -1 with e set. */
static int r_file_dir(dreq *r, const char *f, char dir[33], de_err *e) {
    if (!r->pool) {
        memcpy(dir, r->dir, 33);
        return 0;
    }
    pool_share_item pi;
    int st = pool_share_locate(r->dir, f, &pi);
    if (st || pi.folder || !pi.available) {
        snprintf(e->code, sizeof e->code, "%s",
                 st == 404 ? "not_found" : st == 400 ? "invalid_path" : st || pi.folder ? "conflict" : "unavailable");
        snprintf(e->msg, sizeof e->msg, "shared directory item unavailable");
        return -1;
    }
    memcpy(dir, pi.member, 33);
    return 0;
}

static int r_open_file(dreq *r, const char *f, de_open_res *out, de_err *e) {
    char dir[33];
    if (r_file_dir(r, f, dir, e)) return -1;
    return de_open_file(r->a, dir, f, 1, out, e);
}

/* The children of folder F: a shared directory's merged listing (lowest seq per name), each file
 * stat'ed on its holder for size and mtime. */
static int r_list(dreq *r, const char *f, de_entry **out, size_t *n, de_err *e) {
    if (!r->pool) return de_list(r->a, r->dir, f, out, n, e);
    pool_share_child *c = NULL;
    size_t nc = 0;
    int st = pool_share_list(r->dir, f, &c, &nc);
    *out = NULL;
    *n = 0;
    if (st) {
        snprintf(e->code, sizeof e->code, "%s", st == 404 ? "not_found" : st == 409 ? "conflict" : "unavailable");
        snprintf(e->msg, sizeof e->msg, "shared directory folder unavailable");
        return -1;
    }
    de_entry *v = calloc(nc ? nc : 1, sizeof *v);
    int rc = v ? 0 : -1;
    if (!v) snprintf(e->code, sizeof e->code, "io_error");
    for (size_t i = 0; !rc && i < nc; i++) {
        char p[DU_MAX_PATH + 1];
        de_item it;
        v[i].mtime = -1;
        if (!(v[i].name = strdup(c[i].name))) {
            snprintf(e->code, sizeof e->code, "io_error");
            rc = -1;
            break;
        }
        *n = i + 1;
        v[i].folder = c[i].folder;
        if (c[i].folder) continue;
        if (du_join(p, sizeof p, f, c[i].name)) {
            snprintf(e->code, sizeof e->code, "invalid_path");
            rc = -1;
        } else if (de_stat(r->a, c[i].member, p, &it, e)) {
            rc = -1;
        } else if (!it.exists || it.folder) {
            snprintf(e->code, sizeof e->code, "unavailable"); /* changed under the listing */
            rc = -1;
        } else {
            v[i].size = it.size;
            memcpy(v[i].sha, it.sha, 65);
            v[i].has_mtime = it.has_mtime;
            v[i].mtime = it.mtime;
            v[i].gen = it.gen;
        }
    }
    pool_share_list_free(c, nc);
    if (rc) {
        de_entries_free(v, *n);
        *n = 0;
        return -1;
    }
    *out = v;
    return 0;
}

/* ---------------- replies ---------------- */

static int code_status(const char *c) {
    static const struct { const char *c; int st; } m[] = {
        {"invalid", 400}, {"readonly", 403}, {"missing", 404}, {"exists", 409},
        {"offline", 503}, {"corrupt", 500}, {"io", 500}};
    for (size_t i = 0; i < sizeof m / sizeof m[0]; i++)
        if (!strcmp(m[i].c, c)) return m[i].st;
    return 500;
}

/* linux/dav directStatus: a WebDAV-side status as a direct code. */
static const char *status_code(int st) {
    switch (st) {
    case 400: case 411: case 413: case 415: case 417: case 421: case 505: return "invalid";
    case 403: case 405: case 423: return "readonly";
    case 404: return "missing";
    case 409: case 412: return "exists";
    case 503: return "offline";
    default: return "io";
    }
}

static int api_header(ok_response *res) { return ok_res_header(res, "X-OKDisk-API", "1") ? -1 : 0; }

static int fail(ok_response *res, const char *code) {
    char body[64];
    snprintf(body, sizeof body, "{\"error\":\"%s\"}\n", code);
    if (app_json(res, code_status(code), body)) return -1;
    return api_header(res);
}

static int send_json(ok_response *res, dbuf *b) {
    if (b->oom) return fail(res, "io");
    if (app_json(res, 200, b->p)) return -1;
    return api_header(res);
}

/* ---------------- request parsing (direct.go parseDirect) ---------------- */

static int form_decode(const char *s, size_t n, char *out, size_t cap) {
    size_t o = 0;
    for (size_t i = 0; i < n; i++) {
        int c = (unsigned char)s[i];
        if (c == '+') c = ' ';
        else if (c == '%') {
            char tmp[2];
            size_t k;
            if (i + 2 >= n || du_pct_decode(s + i, 3, tmp, sizeof tmp, &k)) return -1;
            c = (unsigned char)tmp[0];
            i += 2;
        }
        if (c == 0 || o + 1 >= cap) return -1;
        out[o++] = (char)c;
    }
    out[o] = 0;
    return du_utf8_valid(out, o) ? 0 : -1;
}

static int valid_library(const char *lib, const char *role) {
    return (!strcmp(role, "working") || !strcmp(role, "picked") || !strcmp(role, "backup") || !strcmp(role, "previews")) &&
           du_is_hex(lib, 32);
}

static int preview_path(const char *p) {
    const char *s1 = strchr(p, '/');
    if (!s1) return 0;
    const char *s2 = strchr(s1 + 1, '/');
    if (!s2 || strchr(s2 + 1, '/')) return 0;
    size_t a = (size_t)(s1 - p);
    if (!((a == 10 && !strncmp(p, "thumbnails", 10)) || (a == 8 && !strncmp(p, "previews", 8)))) return 0;
    const char *name = s2 + 1;
    if (strlen(name) != 68 || strcmp(name + 64, ".jpg")) return 0;
    char sha[65];
    memcpy(sha, name, 64);
    sha[64] = 0;
    return du_is_hex(sha, 64) && s2 - s1 - 1 == 2 && !strncmp(s1 + 1, sha, 2);
}

/* A write may never name an OKPhotos marker, in any folder, in any letter case. */
static int marker_named(const char *p) {
    char parent[DU_MAX_PATH + 1], gp[DU_MAX_PATH + 1];
    const char *name, *folder;
    du_split(p, parent, sizeof parent, &name);
    du_split(parent, gp, sizeof gp, &folder);
    return du_casefold_eq(folder, ".okphotos") && du_casefold_eq(name, "root.json");
}

/* dir-relative form of a root-relative path */
static int full(const dreq *r, const char *rel, char *out, size_t cap) {
    if (!*rel) return snprintf(out, cap, "%s", r->prefix) >= (int)cap ? -1 : 0;
    return du_join(out, cap, r->prefix, rel);
}

static int parse(dreq *r) {
    const char *q = ok_req_query(r->req);
    char root[DU_MAX_PATH + DU_MAX_SEGMENT + 2] = "", tmp[2048];
    int has_root = 0, has_path = 0, has_lib = 0, has_role = 0, has_to = 0;
    while (q && *q) {
        const char *e = strchr(q, '&');
        size_t n = e ? (size_t)(e - q) : strlen(q);
        if (n) {
            const char *eq = memchr(q, '=', n);
            size_t kn = eq ? (size_t)(eq - q) : n;
            char key[16];
            if (memchr(q, ';', n) || form_decode(q, kn, key, sizeof key)) return -1;
            if (form_decode(eq ? eq + 1 : q + n, eq ? n - kn - 1 : 0, tmp, sizeof tmp)) return -1;
            char *dst;
            size_t cap;
            int *seen;
            if (!strcmp(key, "root")) { dst = root; cap = sizeof root; seen = &has_root; }
            else if (!strcmp(key, "path")) { dst = r->path; cap = sizeof r->path; seen = &has_path; }
            else if (!strcmp(key, "library")) { dst = r->library; cap = sizeof r->library; seen = &has_lib; }
            else if (!strcmp(key, "role")) { dst = r->role; cap = sizeof r->role; seen = &has_role; }
            else if (!strcmp(key, "to") && !strcmp(r->op, "rename")) { dst = r->to; cap = sizeof r->to; seen = &has_to; }
            else return -1;
            if ((*seen)++ || strlen(tmp) >= cap) return -1;
            strcpy(dst, tmp);
        }
        q += n;
        if (*q) q++;
    }
    /* root = Share[/prefix] */
    char *slash = strchr(root, '/');
    if (slash) *slash = 0;
    if (!du_valid_segment(root, strlen(root)) || strlen(root) > DU_MAX_SEGMENT) return -1;
    strcpy(r->top, root);
    if (slash) {
        if (!du_valid_rel(slash + 1)) return -1;
        strcpy(r->prefix, slash + 1);
    }
    const char *op = r->op;
    int identified = has_lib || has_role;
    int inspection = (!strcmp(op, "stat") && !r->path[0]) || (!strcmp(op, "file") && !strcmp(r->path, MARKER_PATH));
    char cl[32];
    int clr = ok_req_header(r->req, "Content-Length", cl, sizeof cl);
    int explicit_len = clr == OK_PARAM_OK && *cl && strspn(cl, "0123456789") == strlen(cl);
    r->body_len = ok_req_body_size(r->req);
    if (!strcmp(op, "init")) {
        if (r->body_len > MARKER_LIMIT || identified || (r->path[0] && strcmp(r->path, MARKER_PATH))) return -1;
        strcpy(r->path, MARKER_PATH);
    } else if (identified || !inspection) {
        if (!valid_library(r->library, r->role)) return -1;
    }
    int write;
    if (!strcmp(op, "stat") || !strcmp(op, "file") || !strcmp(op, "walk") || !strcmp(op, "hash") || !strcmp(op, "batch"))
        write = 0;
    else if (!strcmp(op, "init") || !strcmp(op, "put") || !strcmp(op, "replace") || !strcmp(op, "mkdir") ||
             !strcmp(op, "remove") || !strcmp(op, "rmdir") || !strcmp(op, "rename"))
        write = 1;
    else return -1;
    r->write = write;
    int post = write || !strcmp(op, "batch");
    if (strcmp(ok_req_method(r->req), post ? "POST" : "GET")) return -1;
    if (du_has_header(r->req, "Transfer-Encoding")) return -1;
    int body_op = !strcmp(op, "init") || !strcmp(op, "put") || !strcmp(op, "replace") || !strcmp(op, "batch");
    if (body_op) {
        if (!explicit_len || strtoull(cl, NULL, 10) != r->body_len) return -1;
    } else if (r->body_len != 0 || (clr == OK_PARAM_OK && strcmp(cl, "0")) || clr == OK_PARAM_INVALID) {
        return -1;
    }
    if (!strcmp(op, "batch")) {
        char ct[256];
        if (ok_req_header(r->req, "Content-Type", ct, sizeof ct) != OK_PARAM_OK) return -1;
        size_t tl = strcspn(ct, ";");
        while (tl && (ct[tl - 1] == ' ' || ct[tl - 1] == '\t')) tl--;
        if (tl != 16 || strncasecmp(ct, "application/json", 16) || r->body_len == 0 || r->body_len > BATCH_MAX_BODY ||
            r->path[0])
            return -1;
    } else if (!r->path[0] && strcmp(op, "stat") && strcmp(op, "walk")) {
        return -1;
    }
    if (!strcmp(op, "replace") && (strcmp(r->role, "previews") || !preview_path(r->path))) return -1;
    if (!strcmp(op, "rename") && !r->to[0]) return -1;
    const char *ps[2] = {r->path, r->to};
    for (int i = 0; i < 2; i++) {
        if (!ps[i][0]) continue;
        if (!du_valid_rel(ps[i])) return -1;
        if (write && strcmp(op, "init") && marker_named(ps[i])) return -1;
    }
    char f[DU_MAX_PATH * 2 + 2];
    const char *check[3] = {r->path, r->to, MARKER_PATH};
    for (int i = 0; i < 3; i++)
        if (check[i][0] && (full(r, check[i], f, DU_MAX_PATH + 1) || strlen(f) > DU_MAX_PATH)) return -1;
    return 0;
}

/* ---------------- root and marker (checkRoot, validMarker) ---------------- */

static int valid_marker(const char *buf, size_t n, const char *library, const char *role) {
    if (n == 0 || n > MARKER_LIMIT || !du_utf8_valid(buf, n)) return 0;
    dj *doc = dj_parse(buf, n);
    if (!doc || doc->t != DJ_OBJ) {
        dj_free(doc);
        return 0;
    }
    static const char *const req_keys[] = {"format", "version", "library_id", "role"};
    const char *format = NULL, *lib = NULL, *r = NULL;
    long long version = 0;
    int ok = 1;
    for (const dj *m = doc->child; m && ok; m = m->next) {
        if (m->key_nul) { ok = 0; break; }
        for (const dj *o = doc->child; o != m; o = o->next)
            if (!strcmp(o->key, m->key)) ok = 0;
        int known = 0;
        for (int i = 0; i < 4; i++) {
            if (!strcmp(m->key, req_keys[i])) known = i + 1;
            else if (du_casefold_eq(m->key, req_keys[i])) ok = 0;
        }
        if (known == 1) format = dj_str(m);
        else if (known == 2) { if (m->t != DJ_NULL && dj_int(m, &version)) ok = 0; }
        else if (known == 3) lib = dj_str(m);
        else if (known == 4) r = dj_str(m);
        if ((known == 1 || known == 3 || known == 4) && m->t != DJ_STR && m->t != DJ_NULL) ok = 0;
    }
    ok = ok && format && !strcmp(format, "okphotos-root") && version == 1 && lib && r && valid_library(lib, r) &&
         (!*library || (!strcmp(lib, library) && !strcmp(r, role)));
    dj_free(doc);
    return ok;
}

static int marker_cb(const char *buf, size_t len, void *ctx) {
    const dreq *r = ctx;
    return valid_marker(buf, len, r->library, r->role);
}

/* Read the whole verified marker of this root (<= MARKER_LIMIT) directly into memory (no staging
 * file, no fsync, hardware SHA-NI). NULL with *code set. */
static char *read_marker(dreq *r, size_t *n, const char **code) {
    char mrel[DU_MAX_PATH + 1], dir[33];
    de_err e;
    if (full(r, MARKER_PATH, mrel, sizeof mrel) || r_file_dir(r, mrel, dir, &e)) {
        *code = !strcmp(e.code, "not_found") ? "missing" : "offline";
        return NULL;
    }
    char *buf = NULL;
    if (de_read_mem(r->a, dir, mrel, MARKER_LIMIT, &buf, n, NULL, &e)) {
        *code = !strcmp(e.code, "not_found") ? "missing" : "offline";
        return NULL;
    }
    return buf;
}

static const char *check_root(dreq *r) {
    de_err e;
    char dir[33];
    int pool = 0;
    if (de_find_dir(r->a, r->top, dir, &e)) {
        /* not a plain directory: a shared directory served under that name (dav.c dv_lookup) */
        if (strcmp(e.code, "not_found") || pool_share_find(r->top, dir) != 1) return "offline";
        pool = 1;
    }
    if (r->known_top && (strcmp(r->known_id, dir) || r->known_pool != pool)) return "offline";
    if (r->dir[0] && (strcmp(r->dir, dir) || r->pool != pool)) return "offline"; /* the share was replaced meanwhile */
    memcpy(r->dir, dir, sizeof dir);
    r->pool = pool;
    if (r->prefix[0]) {
        de_item it;
        if (r_stat(r, r->prefix, &it, &e) || !it.exists || !it.folder) return "offline";
    }
    if (r->library[0]) {
        size_t n;
        const char *code;
        char *m = read_marker(r, &n, &code);
        int ok = m && valid_marker(m, n, r->library, r->role);
        free(m);
        if (!ok) return "offline";
    }
    return NULL;
}

/* ---------------- reads ---------------- */

static const char *lookup(dreq *r, const char *rel, de_item *it) {
    char f[DU_MAX_PATH + 1];
    de_err e;
    if (full(r, rel, f, sizeof f)) return "invalid";
    if (r_stat(r, f, it, &e)) return de_direct_read_code(e.code);
    if (!it->exists) return "missing";
    return NULL;
}

/* Serve a memory buffer via ok_res_bytes (<= OK_MAX_BYTES), falling back to an unlinked non-fsync
 * staging fd when larger or when OkCore's heap reply budget is busy (ENOBUFS). Caller adds headers. */
static const char *send_buf_body(dreq *r, const void *data, size_t len, const char *mime, int reserve_budget) {
    if (len <= OK_MAX_BYTES) {
        if (ok_res_bytes(r->res, 200, mime, data, len) == 0) return NULL;
        if (errno != ENOBUFS) return "io";
    }
    char dir[PATH_MAX], bcode[48] = "";
    long long resv = -1;
    if (len > (size_t)LLONG_MAX || du_stage_dir(r->a, dir, sizeof dir)) return "io";
    if (reserve_budget) {
        resv = (long long)len;
        if (app_transfer_acquire(r->a, dir, resv, 0, NULL, bcode, sizeof bcode, NULL, 0))
            return de_direct_read_code(bcode[0] ? bcode : "no_space");
    }
    int fd = du_open_anon_tmp(r->a);
    if (fd < 0) {
        if (resv >= 0) app_transfer_release(r->a, resv, 0);
        return "io";
    }
    int bad = 0;
    for (size_t off = 0; off < len && !bad;) {
        ssize_t w = write(fd, (const char *)data + off, len - off);
        if (w < 0 && errno == EINTR) continue;
        if (w <= 0) bad = 1;
        else off += (size_t)w;
    }
    if (!bad) bad = ok_res_file(r->res, NULL, fd, mime) != 0;
    close(fd);
    if (resv >= 0) app_transfer_release(r->a, resv, 0);
    return bad ? "io" : NULL;
}

/* Open replica fds for `rel` on a pool root (after check_root). */
static const char *pool_open_file(dreq *r, const char *rel, de_open_res *of) {
    char f[DU_MAX_PATH + 1];
    de_err e;
    if (full(r, rel, f, sizeof f)) return "invalid";
    if (r_open_file(r, f, of, &e)) return de_direct_read_code(e.code);
    if (!of->exists) {
        de_open_res_close(of);
        return "missing";
    }
    if (of->folder) {
        de_open_res_close(of);
        return "invalid";
    }
    return NULL;
}

static const char *serve_opened_file(dreq *r, de_open_res *of) {
    const uint64_t max_file = (uint64_t)app_share_max_bytes(r->a);
    if (!strcmp(r->path, MARKER_PATH) && of->size > MARKER_LIMIT) {
        de_open_res_close(of);
        return "offline";
    }
    if (of->size > max_file) {
        de_open_res_close(of);
        return "io";
    }
    if (of->nfds == 0) {
        int sc = of->saw_corrupt;
        de_open_res_close(of);
        return sc ? "corrupt" : "offline";
    }
    if (of->size >= DAV_STREAM_MIN_SIZE) {
        dav_stream_hdr hdrs[2] = {
            {"X-Content-SHA256", of->sha},
            {"X-OKDisk-API", "1"},
        };
        unsigned stall_ms = r->a->cli_timeout_ms + 10000u;
        if (stall_ms < 10000u) stall_ms = 10000u;
        if (stall_ms > 70000u) stall_ms = 70000u;
        int ssrc = dav_stream_serve_full(r->res, r->a->state, of->catalog_id, of->sha, of->size,
                                         "application/octet-stream", hdrs, 2, stall_ms,
                                         of->fds, of->nfds);
        if (ssrc == 0) {
            of->nfds = 0;
            return NULL;
        }
        if (ssrc == -1) {
            of->nfds = 0;
            return "offline";
        }
        if (ssrc == -2) {
            of->nfds = 0;
            return "io";
        }
        /* ssrc == 1: fallback to in-RAM (<= OK_MAX_BYTES) or staged fd; of->fds intact */
    }
    if (of->size <= OK_MAX_BYTES) {
        char *buf = malloc(of->size ? (size_t)of->size : 1);
        if (buf) {
            int vrc = dav_read_verified_mem(r->a->state, of->catalog_id, of->sha, of->size, 0, of->size,
                                            of->fds, of->nfds, buf);
            of->nfds = 0;
            if (vrc != 0) {
                free(buf);
                return "corrupt";
            }
            const char *c = send_buf_body(r, buf, (size_t)of->size, "application/octet-stream", 1);
            free(buf);
            if (c) return c;
            if (ok_res_header(r->res, "X-Content-SHA256", of->sha) || api_header(r->res)) return "io";
            return NULL;
        }
    }
    int fd = -1;
    long long reserved = -1;
    de_err e;
    if (dav_stage_verified_fd(r->a, r->a->state, of->catalog_id, of->sha, of->size, 0, of->size, 0, 0,
                              of->fds, of->nfds, &fd, &reserved, e.code, e.msg)) {
        of->nfds = 0;
        return !strcmp(e.code, "corrupt") ? "corrupt" : !strcmp(e.code, "too_large") ? "io" : de_direct_read_code(e.code);
    }
    of->nfds = 0;
    int rc = ok_res_file(r->res, NULL, fd, "application/octet-stream");
    de_get_close(r->a, fd, reserved);
    if (rc || ok_res_header(r->res, "X-Content-SHA256", of->sha) || api_header(r->res)) return "io";
    return NULL;
}

static const char *serve_opened_hash(dreq *r, de_open_res *of) {
    if (!strcmp(r->path, MARKER_PATH) && of->size > MARKER_LIMIT) {
        de_open_res_close(of);
        return "offline";
    }
    if (of->nfds == 0) {
        int sc = of->saw_corrupt;
        de_open_res_close(of);
        return sc ? "corrupt" : "offline";
    }
    int vrc = dav_verify_hash_only(r->a->state, of->catalog_id, of->sha, of->size, of->fds, of->nfds);
    of->nfds = 0;
    if (vrc != 0) return "corrupt";
    dbuf b;
    db_init(&b);
    db_printf(&b, "{\"sha256\":\"%s\",\"size\":%llu}\n", of->sha, (unsigned long long)of->size);
    int rc = send_json(r->res, &b);
    db_free(&b);
    return rc ? "io" : NULL;
}

static const char *op_stat_reply(dreq *r, const de_item *it) {
    dbuf b;
    db_init(&b);
    db_printf(&b, "{\"dir\":%s,\"mtime\":%lld,\"size\":%llu}\n", it->folder ? "true" : "false",
              (long long)(it->has_mtime ? it->mtime : -1), (unsigned long long)(it->folder ? 0 : it->size));
    int rc = send_json(r->res, &b);
    db_free(&b);
    return rc ? "io" : NULL;
}

static const char *op_stat(dreq *r) {
    de_item it = {.exists = 1, .folder = 1, .mtime = -1};
    if (r->path[0] || r->prefix[0]) {
        /* the root of a prefixed location is its folder (Go: checkRoot's lookup of a.root) */
        const char *c = lookup(r, r->path, &it);
        if (c) return c;
    }
    return op_stat_reply(r, &it);
}

static int walk_emit_cb(const char *rel_path, uint64_t size, int has_mtime, int64_t mtime, void *ctx) {
    dbuf *b = ctx;
    db_puts(b, "{\"path\":");
    db_json_str(b, rel_path);
    db_printf(b, ",\"size\":%llu,\"mtime\":%lld}\n", (unsigned long long)size,
              (long long)(has_mtime ? mtime : -1));
    return b->oom || b->len > WALK_MAX_BYTES ? -1 : 0;
}

static const char *send_walk_buf(dreq *r, dbuf *b) {
    db_puts(b, "{\"done\":true}\n");
    if (b->oom) return "io";
    const char *c = send_buf_body(r, b->p, b->len, "application/x-ndjson", 1);
    if (c) return c;
    return api_header(r->res) ? "io" : NULL;
}

static const char *op_walk(dreq *r) {
    de_item it = {.exists = 1, .folder = 1};
    if (r->path[0]) {
        const char *c = lookup(r, r->path, &it);
        if (c) return c;
        if (!it.folder) return "invalid";
    }
    size_t cap = 64, n = 0;
    char **stack = malloc(cap * sizeof *stack);
    dbuf b;
    db_init(&b);
    const char *code = NULL;
    if (!stack || !(stack[n++] = strdup(r->path))) code = "io";
    while (!code && n) {
        char *cur = stack[--n];
        char f[DU_MAX_PATH + 1];
        de_entry *v = NULL;
        size_t nv = 0;
        de_err e;
        if (full(r, cur, f, sizeof f)) code = "invalid";
        else if (r_list(r, f, &v, &nv, &e)) code = de_direct_read_code(e.code);
        for (size_t i = 0; !code && i < nv; i++) {
            char child[DU_MAX_PATH + 1];
            if (du_join(child, sizeof child, cur, v[i].name)) { code = "invalid"; break; }
            if (v[i].folder) {
                if (n == cap) {
                    char **ns = realloc(stack, 2 * cap * sizeof *stack);
                    if (!ns) { code = "io"; break; }
                    stack = ns;
                    cap *= 2;
                }
                if (!(stack[n++] = strdup(child))) { n--; code = "io"; }
                continue;
            }
            if (walk_emit_cb(child, v[i].size, v[i].has_mtime, v[i].mtime, &b)) code = "io";
        }
        de_entries_free(v, nv);
        free(cur);
    }
    while (n) free(stack[--n]);
    free(stack);
    if (!code) code = check_root(r);
    if (!code) code = send_walk_buf(r, &b);
    db_free(&b);
    return code;
}

/* ---- batch ---- */

typedef struct {
    char *path;      /* root-relative */
    const char *err; /* part error code, or NULL */
    int missing;     /* sent last, after the root was checked again */
    char *data;      /* verified in-memory bytes (bounded by BATCH_MAX_PAYLOAD = 16 MiB) */
    long long reserved;
    uint64_t size;
    char sha[65];
} bitem;

static int cmp_str(const void *x, const void *y) { return strcmp(*(char *const *)x, *(char *const *)y); }

/* Members of obj: exactly the given keys once each, none null. */
static int exact_keys(const dj *obj, const char *const *keys, int n) {
    if (obj->n != (size_t)n) return 0;
    for (const dj *m = obj->child; m; m = m->next) {
        int hit = 0;
        for (int i = 0; i < n; i++)
            if (!m->key_nul && !strcmp(m->key, keys[i])) hit = 1;
        if (!hit || m->t == DJ_NULL) return 0;
        for (const dj *o = obj->child; o != m; o = o->next)
            if (!strcmp(o->key, m->key)) return 0;
    }
    return 1;
}

static int valid_name(const char *s) { return du_valid_rel(s) && !strchr(s, '/'); }

static const char *op_batch(dreq *r, int try_plain) {
    char *body = malloc(r->body_len + 1);
    if (!body) return "io";
    int fd = ok_req_body_fd(r->req);
    size_t got = 0;
    while (fd >= 0 && got < r->body_len) {
        ssize_t k = pread(fd, body + got, r->body_len - got, (off_t)got);
        if (k < 0 && errno == EINTR) continue;
        if (k <= 0) break;
        got += (size_t)k;
    }
    if (got != r->body_len || !du_utf8_valid(body, got)) {
        free(body);
        return got != r->body_len ? "io" : "invalid";
    }
    dj *doc = dj_parse(body, got);
    free(body);
    if (!doc || doc->t != DJ_OBJ) {
        dj_free(doc);
        return "invalid";
    }
    static const char *const K_PATHS[] = {"paths"}, *const K_NAMES[] = {"directory", "names"},
                             *const K_RANGE[] = {"directory", "from", "to", "limit"};
    int ranged = 0;
    const dj *list = NULL;
    const char *dirp = NULL, *from = NULL, *to = NULL;
    long long limit = 0;
    if (exact_keys(doc, K_PATHS, 1)) list = dj_get(doc, "paths");
    else if (exact_keys(doc, K_NAMES, 2)) { list = dj_get(doc, "names"); dirp = dj_str(dj_get(doc, "directory")); if (!dirp) list = NULL; }
    else if (exact_keys(doc, K_RANGE, 4)) {
        ranged = 1;
        dirp = dj_str(dj_get(doc, "directory"));
        from = dj_str(dj_get(doc, "from"));
        to = dj_str(dj_get(doc, "to"));
        if (dj_int(dj_get(doc, "limit"), &limit)) limit = 0;
    }
    const char *code = NULL;
    bitem *items = NULL;
    size_t ni = 0;
    int more = 0;
    if (ranged) {
        if (!dirp || !from || !to || limit < 1 || limit > BATCH_MAX_FILES || (*dirp && !du_valid_rel(dirp)) ||
            (*from && !valid_name(from)) || !valid_name(to) || strcmp(to, from) < 0)
            code = "invalid";
    } else if (!list || list->t != DJ_ARR || list->n < 1 || list->n > BATCH_MAX_FILES || (dirp && *dirp && !du_valid_rel(dirp))) {
        code = "invalid";
    } else {
        for (const dj *x = list->child; x && !code; x = x->next) {
            const char *s = dj_str(x);
            if (!s || !(dirp ? valid_name(s) : du_valid_rel(s))) code = "invalid";
        }
    }
    char f[DU_MAX_PATH + 1];
    if (!code && dirp && *dirp && full(r, dirp, f, sizeof f)) code = "invalid";
    if (!code) {
        items = calloc(BATCH_MAX_FILES + 1, sizeof *items);
        if (!items) code = "io";
    }
    if (!code && !ranged) {
        for (const dj *x = list->child; x && !code; x = x->next) {
            char p[DU_MAX_PATH + 1];
            if ((dirp ? du_join(p, sizeof p, dirp, dj_str(x)) : snprintf(p, sizeof p, "%s", dj_str(x)) >= (int)sizeof p) ||
                full(r, p, f, sizeof f) || strlen(f) > DU_MAX_PATH || !(items[ni].path = strdup(p)))
                code = "invalid";
            else {
                items[ni++].reserved = -1;
            }
        }
    }

    /* Try single-open plain-directory batch path (1 SQLite open + in-RAM SHA-NI verification). */
    int used_plain = 0;
    char sdir[PATH_MAX];
    if (!code && du_stage_dir(r->a, sdir, sizeof sdir)) code = "io";
    if (!code && try_plain) {
        de_batch_item pitems[BATCH_MAX_FILES + 1];
        memset(pitems, 0, sizeof pitems);
        size_t pni = ranged ? 0 : ni;
        for (size_t i = 0; i < pni; i++) pitems[i].path = items[i].path;
        char catalog_id[33] = "", dir_id[33] = "";
        int store_fds[DAV_MAX_REPLICAS];
        int nstore_fds = 0, not_plain = 0, root_offline = 0;
        de_err pe;
        int rc = de_direct_batch_prepare(r->a, r->top, r->prefix, r->library[0] != 0, marker_cb, r,
                                         ranged, dirp ? dirp : "", from ? from : "", to ? to : "",
                                         ranged ? (size_t)limit : 0, pitems, &pni, &more,
                                         catalog_id, dir_id, store_fds, &nstore_fds,
                                         &not_plain, &root_offline, &pe);
        if (rc == 0 && r->known_top && !r->known_pool && strcmp(dir_id, r->known_id) != 0) {
            for (int i = 0; i < nstore_fds; i++)
                if (store_fds[i] >= 0) close(store_fds[i]);
            for (size_t i = 0; ranged && i < pni; i++) free(pitems[i].path);
            code = "offline";
            used_plain = 1;
        } else if (rc == 0) {
            used_plain = 1;
            memcpy(r->dir, dir_id, 33);
            if (ranged) {
                ni = pni;
                for (size_t i = 0; i < ni; i++) {
                    items[i].path = pitems[i].path;
                    items[i].reserved = -1;
                }
            }
            uint64_t left = BATCH_MAX_PAYLOAD;
            const uint64_t max_file = (uint64_t)app_share_max_bytes(r->a);
            for (size_t i = 0; i < ni; i++) {
                bitem *it = &items[i];
                if (pitems[i].err) {
                    it->err = pitems[i].err;
                    it->missing = pitems[i].missing;
                    continue;
                }
                if (!strcmp(it->path, MARKER_PATH) && pitems[i].size > MARKER_LIMIT) {
                    it->err = "offline";
                    continue;
                }
                if (pitems[i].size > left || pitems[i].size > max_file) {
                    it->err = "too_large";
                    continue;
                }
                left -= pitems[i].size;
                char bcode[48] = "";
                if (app_transfer_acquire(r->a, sdir, (long long)pitems[i].size, 0, NULL, bcode, sizeof bcode, NULL, 0)) {
                    it->err = de_direct_read_code(bcode[0] ? bcode : "no_space");
                    continue;
                }
                it->reserved = (long long)pitems[i].size;
                it->size = pitems[i].size;
                memcpy(it->sha, pitems[i].sha, 65);
                int rfds[DAV_MAX_REPLICAS], saw_corrupt = 0;
                int nrfds = de_open_replicas_from_stores(store_fds, nstore_fds, it->sha, it->size, rfds, &saw_corrupt);
                if (nrfds == 0) {
                    app_transfer_release(r->a, it->reserved, 0);
                    it->reserved = -1;
                    it->err = saw_corrupt ? "corrupt" : "offline";
                    continue;
                }
                it->data = malloc(it->size ? (size_t)it->size : 1);
                if (!it->data) {
                    for (int k = 0; k < nrfds; k++) close(rfds[k]);
                    app_transfer_release(r->a, it->reserved, 0);
                    it->reserved = -1;
                    it->err = "io";
                    continue;
                }
                int vrc = dav_read_verified_mem(r->a->state, catalog_id, it->sha, it->size, 0, it->size,
                                                rfds, nrfds, it->data);
                if (vrc != 0) {
                    free(it->data);
                    it->data = NULL;
                    app_transfer_release(r->a, it->reserved, 0);
                    it->reserved = -1;
                    it->err = "corrupt";
                }
            }
            for (int i = 0; i < nstore_fds; i++)
                if (store_fds[i] >= 0) close(store_fds[i]);
        } else if (!not_plain) {
            for (size_t i = 0; ranged && i < pni; i++) free(pitems[i].path);
            code = root_offline ? "offline" : de_direct_read_code(pe.code);
            used_plain = 1;
        } else {
            for (size_t i = 0; ranged && i < pni; i++) free(pitems[i].path);
        }
    }

    if (!code && !used_plain) {
        /* Pool (shared directory) batch path: replay journal unlocked, then hold a->data_mu across
         * check_root, merged listing and verified reads so markers and holders cannot shift mid-batch. */
        char pid[33];
        if (pool_share_find(r->top, pid) == 1) pool_share_before_request(pid);
        if (pthread_mutex_lock(&r->a->data_mu)) {
            code = "io";
        } else {
            code = check_root(r);
            if (!code && ranged) {
                de_entry *v = NULL;
                size_t nv = 0;
                de_err e;
                de_item dit;
                const char *c = *dirp ? lookup(r, dirp, &dit) : NULL;
                if (c) code = c;
                else if (*dirp && !dit.folder) code = "invalid";
                else if (full(r, dirp, f, sizeof f) || r_list(r, f, &v, &nv, &e)) code = de_direct_read_code(e.code);
                char **names = !code ? calloc(nv ? nv : 1, sizeof *names) : NULL;
                size_t nn = 0;
                if (!code && !names) code = "io";
                for (size_t i = 0; !code && i < nv; i++)
                    if (!v[i].folder && strcmp(v[i].name, from) >= 0 && strcmp(v[i].name, to) <= 0) names[nn++] = v[i].name;
                if (!code) {
                    qsort(names, nn, sizeof *names, cmp_str);
                    more = nn > (size_t)limit;
                    for (size_t i = 0; i < nn && i < (size_t)limit; i++) {
                        char p[DU_MAX_PATH + 1];
                        if (du_join(p, sizeof p, dirp, names[i]) || !(items[ni].path = strdup(p))) { code = "invalid"; break; }
                        items[ni++].reserved = -1;
                    }
                }
                free(names);
                de_entries_free(v, nv);
            }
            uint64_t left = BATCH_MAX_PAYLOAD;
            const uint64_t max_file = (uint64_t)app_share_max_bytes(r->a);
            for (size_t i = 0; !code && i < ni; i++) {
                bitem *it = &items[i];
                de_open_res of;
                const char *c = pool_open_file(r, it->path, &of);
                if (c) { it->err = c; it->missing = !strcmp(c, "missing"); continue; }
                if (!strcmp(it->path, MARKER_PATH) && of.size > MARKER_LIMIT) {
                    de_open_res_close(&of);
                    it->err = "offline";
                    continue;
                }
                if (of.size > left || of.size > max_file) {
                    de_open_res_close(&of);
                    it->err = "too_large";
                    continue;
                }
                left -= of.size;
                if (of.nfds == 0) {
                    int sc = of.saw_corrupt;
                    de_open_res_close(&of);
                    it->err = sc ? "corrupt" : "offline";
                    continue;
                }
                char bcode[48] = "";
                if (app_transfer_acquire(r->a, sdir, (long long)of.size, 0, NULL, bcode, sizeof bcode, NULL, 0)) {
                    de_open_res_close(&of);
                    it->err = de_direct_read_code(bcode[0] ? bcode : "no_space");
                    continue;
                }
                it->reserved = (long long)of.size;
                it->size = of.size;
                memcpy(it->sha, of.sha, 65);
                it->data = malloc(it->size ? (size_t)it->size : 1);
                if (!it->data) {
                    de_open_res_close(&of);
                    app_transfer_release(r->a, it->reserved, 0);
                    it->reserved = -1;
                    it->err = "io";
                    continue;
                }
                int vrc = dav_read_verified_mem(r->a->state, of.catalog_id, of.sha, of.size, 0, of.size,
                                                of.fds, of.nfds, it->data);
                of.nfds = 0;
                if (vrc != 0) {
                    free(it->data);
                    it->data = NULL;
                    app_transfer_release(r->a, it->reserved, 0);
                    it->reserved = -1;
                    it->err = "corrupt";
                }
            }
            /* missing parts last, after the root was verified once more */
            int any_missing = 0;
            for (size_t i = 0; i < ni; i++)
                if (items[i].missing) any_missing = 1;
            if (!code && any_missing && check_root(r)) {
                for (size_t i = 0; i < ni; i++)
                    if (items[i].missing) items[i].err = "offline";
            }
            pthread_mutex_unlock(&r->a->data_mu);
        }
    }
    dj_free(doc);

    long long out_reserved = -1;
    long long out_bytes = 80;
    if (!code) {
        for (size_t i = 0; i < ni; i++) {
            long long part = 256 + (long long)(3 * strlen(items[i].path));
            long long body_part = items[i].err ? 0 : (long long)items[i].size;
            if (body_part > LLONG_MAX - part || out_bytes > LLONG_MAX - (part + body_part)) {
                out_bytes = LLONG_MAX;
                break;
            }
            out_bytes += part + body_part;
        }
        char bcode[48] = "";
        if (app_transfer_acquire(r->a, sdir, out_bytes, 0, NULL, bcode, sizeof bcode, NULL, 0))
            code = de_direct_read_code(bcode[0] ? bcode : "no_space");
        else out_reserved = out_bytes;
    }

    unsigned char seed[16];
    char boundary[64];
    if (!code && getrandom(seed, sizeof seed, 0) != (ssize_t)sizeof seed) code = "io";
    if (!code) {
        int k = snprintf(boundary, sizeof boundary, "okdisk-");
        for (int i = 0; i < 16; i++) k += snprintf(boundary + k, sizeof boundary - (size_t)k, "%02x", seed[i]);
    }

    if (!code && out_bytes <= (long long)OK_MAX_BYTES) {
        /* Assemble multipart in memory and send via ok_res_bytes (zero temp files!). */
        dbuf mb;
        db_init(&mb);
        for (int pass = 0; !code && pass < 2; pass++)
            for (size_t i = 0; !code && i < ni; i++) {
                bitem *it = &items[i];
                if (it->missing != pass) continue;
                db_printf(&mb, "--%s\r\nX-OKDisk-Index: %zu\r\nX-OKDisk-Path: ", boundary, i);
                db_path_escape(&mb, it->path);
                db_puts(&mb, "\r\n");
                if (it->err) db_printf(&mb, "Content-Length: 0\r\nX-OKDisk-Error: %s\r\n\r\n\r\n", it->err);
                else {
                    db_printf(&mb, "Content-Type: application/octet-stream\r\nContent-Length: %llu\r\nX-Content-SHA256: %s\r\n\r\n",
                              (unsigned long long)it->size, it->sha);
                    if (it->size) db_put(&mb, it->data, (size_t)it->size);
                    db_puts(&mb, "\r\n");
                }
            }
        db_printf(&mb, "--%s--\r\n", boundary);
        if (mb.oom) code = "io";
        if (!code) {
            char mime[128], count[24];
            snprintf(mime, sizeof mime, "multipart/mixed; boundary=%s", boundary);
            snprintf(count, sizeof count, "%zu", ni);
            code = send_buf_body(r, mb.p, mb.len, mime, 0);
            if (!code && (api_header(r->res) || ok_res_header(r->res, "X-OKDisk-Count", count) ||
                          (ranged && ok_res_header(r->res, "X-OKDisk-More", more ? "true" : "false"))))
                code = "io";
        }
        db_free(&mb);
    } else if (!code) {
        int out = du_open_anon_tmp(r->a);
        if (out < 0) code = "io";
        for (int pass = 0; !code && pass < 2; pass++)
            for (size_t i = 0; !code && i < ni; i++) {
                bitem *it = &items[i];
                if (it->missing != pass) continue;
                dbuf h;
                db_init(&h);
                db_printf(&h, "--%s\r\nX-OKDisk-Index: %zu\r\nX-OKDisk-Path: ", boundary, i);
                db_path_escape(&h, it->path);
                db_puts(&h, "\r\n");
                if (it->err) db_printf(&h, "Content-Length: 0\r\nX-OKDisk-Error: %s\r\n\r\n\r\n", it->err);
                else db_printf(&h, "Content-Type: application/octet-stream\r\nContent-Length: %llu\r\nX-Content-SHA256: %s\r\n\r\n",
                               (unsigned long long)it->size, it->sha);
                int bad = h.oom;
                for (size_t off = 0; !bad && off < h.len;) {
                    ssize_t w = write(out, h.p + off, h.len - off);
                    if (w < 0 && errno == EINTR) continue;
                    if (w <= 0) bad = 1;
                    else off += (size_t)w;
                }
                db_free(&h);
                if (!bad && !it->err) {
                    for (uint64_t off = 0; !bad && off < it->size;) {
                        ssize_t w = write(out, it->data + off, (size_t)(it->size - off));
                        if (w < 0 && errno == EINTR) continue;
                        if (w <= 0) bad = 1;
                        else off += (uint64_t)w;
                    }
                    if (!bad && write(out, "\r\n", 2) != 2) bad = 1;
                }
                if (bad) code = "io";
            }
        if (!code) {
            char end[80];
            int k = snprintf(end, sizeof end, "--%s--\r\n", boundary);
            if (write(out, end, (size_t)k) != k) code = "io";
        }
        if (!code) {
            char mime[128], count[24];
            snprintf(mime, sizeof mime, "multipart/mixed; boundary=%s", boundary);
            snprintf(count, sizeof count, "%zu", ni);
            if (ok_res_file(r->res, NULL, out, mime) || api_header(r->res) || ok_res_header(r->res, "X-OKDisk-Count", count) ||
                (ranged && ok_res_header(r->res, "X-OKDisk-More", more ? "true" : "false")))
                code = "io";
        }
        if (out >= 0) close(out);
    }

    if (out_reserved >= 0) app_transfer_release(r->a, out_reserved, 0);
    for (size_t i = 0; items && i < ni; i++) {
        free(items[i].path);
        free(items[i].data);
        if (items[i].reserved >= 0) app_transfer_release(r->a, items[i].reserved, 0);
    }
    free(items);
    return code;
}

/* ---------------- writes (direct_write.go) ---------------- */

enum { WANT_ABSENT, ALLOW_FOLDER, ALLOW_FILE };

/* The DAV path of a root-relative path ("/top[/prefix][/rel]", dav_util.h). */
static int dav_path(const dreq *r, const char *rel, char *out, size_t cap) {
    char f[DU_MAX_PATH + 1];
    if (full(r, rel, f, sizeof f)) return -1;
    int n = *f ? snprintf(out, cap, "/%s/%s", r->top, f) : snprintf(out, cap, "/%s", r->top);
    return n < 0 || (size_t)n >= cap ? -1 : 0;
}

/* checkWrite: the equivalent DAV verb through the share's lock checks (direct_write.go), never a
 * client-provided token: a path under someone's DAV lock is "readonly" (423). */
static const char *check_write(dreq *r, const char *method, const char *rel, const char *to_rel) {
    char p[DU_MAX_PATH + DU_MAX_SEGMENT + 4], t[DU_MAX_PATH + DU_MAX_SEGMENT + 4];
    if (dav_path(r, rel, p, sizeof p) || (to_rel && dav_path(r, to_rel, t, sizeof t))) return "invalid";
    int st = dm_check_locks(method, 0, 0, "", "", p, to_rel ? t : NULL, NULL, NULL);
    return st ? status_code(st) : NULL;
}

static void after_mutation(dreq *r, const char *method, const char *rel, const char *to_rel) {
    char p[DU_MAX_PATH + DU_MAX_SEGMENT + 4], t[DU_MAX_PATH + DU_MAX_SEGMENT + 4] = "";
    if (dav_path(r, rel, p, sizeof p) || (to_rel && dav_path(r, to_rel, t, sizeof t))) return;
    dm_after_mutation(method, p, t, 0);
}

/* destination(): parent must be a folder; case-folded siblings collide. *exists = exact match. */
static const char *destination(dreq *r, const char *rel, int allow, int *exists) {
    *exists = 0;
    char parent[DU_MAX_PATH + 1], f[DU_MAX_PATH + 1], src_parent[DU_MAX_PATH + 1];
    const char *name, *src_name = NULL;
    du_split(rel, parent, sizeof parent, &name);
    if (!strcmp(r->op, "rename")) du_split(r->path, src_parent, sizeof src_parent, &src_name);
    de_item pit;
    if (*parent) {
        const char *c = lookup(r, parent, &pit);
        if (c) return c;
        if (!pit.folder) return "invalid";
    }
    if (r->pool) {
        /* the visible union of the members, catalog names on unavailable members included */
        pool_share_child *c = NULL;
        size_t nc = 0;
        if (full(r, parent, f, sizeof f)) return "invalid";
        int st = pool_share_list(r->dir, f, &c, &nc);
        if (st) return st == 404 ? "missing" : st == 409 ? "invalid" : status_code(st);
        const char *code = NULL;
        for (size_t i = 0; i < nc && !code; i++) {
            if (!du_casefold_eq(name, c[i].name)) continue;
            if (src_name && strcmp(name, c[i].name) && !strcmp(parent, src_parent) && !strcmp(c[i].name, src_name)) continue;
            if (strcmp(name, c[i].name) || allow == WANT_ABSENT || c[i].folder != (allow == ALLOW_FOLDER)) code = "exists";
            else if (!c[i].available) code = "offline";
            else *exists = 1;
        }
        pool_share_list_free(c, nc);
        return code;
    }
    de_entry *v;
    size_t nv;
    de_err e;
    if (full(r, parent, f, sizeof f) || de_list(r->a, r->dir, f, &v, &nv, &e)) return de_direct_read_code(e.code);
    const char *code = NULL;
    for (size_t i = 0; i < nv && !code; i++) {
        if (!du_casefold_eq(name, v[i].name)) continue;
        /* a case-only rename may ignore the source itself */
        if (src_name && strcmp(name, v[i].name) && !strcmp(parent, src_parent) && !strcmp(v[i].name, src_name)) continue;
        if (strcmp(name, v[i].name) || allow == WANT_ABSENT || v[i].folder != (allow == ALLOW_FOLDER)) code = "exists";
        else *exists = 1;
    }
    de_entries_free(v, nv);
    return code;
}

static const char *mkdirs(dreq *r, const char *rel) {
    char cur[DU_MAX_PATH + 1] = "";
    const char *s = rel;
    while (*s) {
        const char *e = strchr(s, '/');
        size_t k = e ? (size_t)(e - s) : strlen(s);
        size_t cl = strlen(cur);
        if (cl + 1 + k > DU_MAX_PATH) return "invalid";
        if (cl) cur[cl++] = '/';
        memcpy(cur + cl, s, k);
        cur[cl + k] = 0;
        int exists;
        const char *c = check_write(r, "MKCOL", cur, NULL);
        if (c) return c;
        c = destination(r, cur, ALLOW_FOLDER, &exists);
        if (c) return c;
        if (!exists) {
            char f[DU_MAX_PATH + 1];
            de_err er;
            if (full(r, cur, f, sizeof f)) return "invalid";
            if (r->pool) {
                /* poolMkcolLocked: a new explicit folder on the member placement picks */
                char member[33];
                pool_sw_err pe;
                int st = pool_sw_new_folder(r->w, f, member, &pe);
                if (st) return pe.kind == PSW_EXISTS ? "exists" : status_code(st);
                if ((st = pool_sw_parent(r->w, f, NULL, 0, &pe))) return status_code(st);
                if (de_folder_create(r->a, member, f, -1, &er)) return de_direct_code(er.code);
            } else {
                const char *argv[] = {"folder-create", r->dir, f};
                if (de_cmd(r->a, &er, 3, argv)) return !strcmp(er.code, "exists") ? "exists" : de_direct_code(er.code);
            }
        }
        if (!e) break;
        s = e + 1;
    }
    return NULL;
}

static const char *publish(dreq *r, int overwrite) {
    char f[DU_MAX_PATH + 1];
    de_err e;
    if (full(r, r->path, f, sizeof f)) return "invalid";
    int fd = ok_req_body_fd(r->req);
    if (r->body_len && fd < 0) return "io";
    const char *dir = r->dir;
    char member[33];
    overwrite = overwrite && !strcmp(r->op, "replace");
    if (r->pool) {
        /* the member that holds the file takes the new version (no second copy elsewhere); a new
         * file is placed, its parent folder made on that member when it lives elsewhere only */
        pool_sw_place_t pl;
        pool_sw_err pe;
        int st = pool_sw_place(r->w, f, (long long)r->body_len, "", &pl, &pe);
        if (st) return status_code(st);
        overwrite = pl.existing;
        if (overwrite && strcmp(r->op, "replace")) return "exists";
        if (!overwrite && (st = pool_sw_parent(r->w, f, pl.member, pl.parent_on_member, &pe))) return status_code(st);
        memcpy(member, pl.member, sizeof member);
        dir = member;
    }
    de_put_result pr;
    if (de_put_mtime(r->a, dir, f, fd, r->body_len, !overwrite, -1, &pr, &e))
        return !strcmp(e.code, "precondition_failed") ? "exists" : de_direct_code(e.code);
    /* op_put_fd hashed the immutable body fd directly and verified every written replica against it. */
    if (!du_is_hex(pr.sha, 64) || pr.size != r->body_len) return "corrupt";
    return NULL;
}

static const char *do_write(dreq *r) {
    const char *op = r->op, *c;
    if (!strcmp(op, "put") || !strcmp(op, "init") || !strcmp(op, "replace")) {
        if (r->body_len > (uint64_t)app_share_max_bytes(r->a)) return "io";
        if (!strcmp(op, "init")) {
            if (r->body_len == 0 || r->body_len > MARKER_LIMIT) return "invalid";
            char *m = malloc(r->body_len + 1);
            int fd = ok_req_body_fd(r->req);
            int ok = m && fd >= 0 && r->body_len > 0 && pread(fd, m, r->body_len, 0) == (ssize_t)r->body_len &&
                     valid_marker(m, r->body_len, "", "");
            free(m);
            if (!ok) return "invalid";
        }
    }
    if ((c = check_root(r))) return c;
    if (r->pool) {
        /* poolBegin: still live and served under this name, write gate (404 = "offline") */
        pool_sw_err pe;
        int st = pool_sw_begin(r->dir, r->top, &r->w, &pe);
        if (st) return st == 404 ? "offline" : status_code(st);
    }
    if (!strcmp(op, "mkdir")) return mkdirs(r, r->path);
    int exists;
    if (!strcmp(op, "init") || !strcmp(op, "put") || !strcmp(op, "replace")) {
        if ((c = check_write(r, "PUT", r->path, NULL))) return c;
        if (!strcmp(op, "init") && (c = mkdirs(r, ".okphotos"))) return c;
        if ((c = destination(r, r->path, !strcmp(op, "replace") ? ALLOW_FILE : WANT_ABSENT, &exists))) return c;
        return publish(r, exists);
    }
    if ((c = !strcmp(op, "rename") ? check_write(r, "MOVE", r->path, r->to) : check_write(r, "DELETE", r->path, NULL)))
        return c;
    de_item it;
    if ((c = lookup(r, r->path, &it))) return c;
    if (it.folder != !strcmp(op, "rmdir")) return "invalid";
    char f[DU_MAX_PATH + 1], t[DU_MAX_PATH + 1];
    de_err e;
    full(r, r->path, f, sizeof f);
    const char *dir = r->dir;
    char member[33];
    pool_sw_err pe;
    int st;
    if (!strcmp(op, "rename")) {
        if ((c = destination(r, r->to, WANT_ABSENT, &exists))) return c;
        full(r, r->to, t, sizeof t);
        if (r->pool) {
            /* one `move` inside the member holding the file, never over anything */
            pool_sw_move plan;
            if ((st = pool_sw_plan_move(r->w, f, t, 0, &plan, &pe))) return status_code(st);
            if (plan.folder || plan.dest_exists || plan.replace) return "exists";
            if ((st = pool_sw_parent(r->w, t, plan.member, 0, &pe))) return status_code(st);
            memcpy(member, plan.member, sizeof member);
            dir = member;
        }
        const char *argv[] = {"move", dir, f, t};
        if (de_cmd(r->a, &e, 4, argv)) return de_direct_code(e.code);
        after_mutation(r, "MOVE", r->path, r->to);
        return NULL;
    }
    if (r->pool && !strcmp(op, "rmdir")) {
        /* RemoveEmptyFolder: on every member holding it, through the journal */
        if ((st = pool_sw_rmdir(r->w, f, &pe))) return status_code(st);
        after_mutation(r, "DELETE", r->path, NULL);
        return NULL;
    }
    if (r->pool) {
        if ((st = pool_sw_file(r->w, f, member, &pe))) return status_code(st);
        dir = member;
    }
    const char *argv[] = {!strcmp(op, "rmdir") ? "rmdir" : "delete", dir, f};
    if (de_cmd(r->a, &e, 3, argv)) return de_direct_code(e.code);
    after_mutation(r, "DELETE", r->path, NULL);
    return NULL;
}

/* ---------------- entry ---------------- */

/* Go Engine.BeforeRequest for a root in a shared directory: pending journal steps that can run
 * now are replayed first (takes a->data_mu itself; called without it). */
static void before_request(dreq *r) {
    if (r->known_top) {
        if (r->known_pool) pool_share_before_request(r->known_id);
        return;
    }
    char id[33];
    de_err e;
    if (!r->top[0] || !de_find_dir(r->a, r->top, id, &e) || strcmp(e.code, "not_found")) return;
    if (pool_share_find(r->top, id) == 1) pool_share_before_request(id);
}

/* The network share: the root's top-level name authorised for this request (0 or a status);
 * *writable becomes the level granted there. */
static int authorize(dreq *r, const net_req *nr, int *writable) {
    net_auth au;
    int st = net_share_authorize(nr, r->top[0] ? r->top : NULL, r->write, &au);
    *writable = au.access == NET_RW;
    if (st == 0 && au.has_top) {
        r->known_top = 1;
        r->known_pool = au.top.is_pool;
        memcpy(r->known_id, au.top.id, 33);
    }
    return st;
}

/* Execute a read-only direct API operation concurrently (without a->data_mu). Uses single-open
 * plain-directory paths first (1 SQLite open + 1 proof_dir + in-RAM SHA-NI marker verify), falling
 * back cleanly to the shared-directory (pool) path when top is not a plain live directory. */
static const char *do_read(dreq *r) {
    const char *op = r->op;
    int try_plain = !(r->known_top && r->known_pool);
    int check_marker = r->library[0] != 0;

    if (!strcmp(op, "batch")) return op_batch(r, try_plain);

    if (try_plain) {
        int not_plain = 0, root_offline = 0;
        de_err e;
        if (!strcmp(op, "stat")) {
            de_item it;
            if (de_direct_stat(r->a, r->top, r->prefix, r->path, check_marker, marker_cb, r,
                               r->dir, &it, &not_plain, &root_offline, &e) == 0) {
                if (r->known_top && !r->known_pool && strcmp(r->dir, r->known_id) != 0) return "offline";
                if (!it.exists) return "missing";
                return op_stat_reply(r, &it);
            }
            if (!not_plain) return root_offline ? "offline" : de_direct_read_code(e.code);
        } else if (!strcmp(op, "file") || !strcmp(op, "hash")) {
            de_open_res of;
            if (de_direct_open(r->a, r->top, r->prefix, r->path, check_marker, marker_cb, r,
                               1, &of, &not_plain, &root_offline, &e) == 0) {
                memcpy(r->dir, of.dir_id, 33);
                if (r->known_top && !r->known_pool && strcmp(of.dir_id, r->known_id) != 0) {
                    de_open_res_close(&of);
                    return "offline";
                }
                if (!of.exists) { de_open_res_close(&of); return "missing"; }
                if (of.folder) { de_open_res_close(&of); return "invalid"; }
                return !strcmp(op, "hash") ? serve_opened_hash(r, &of) : serve_opened_file(r, &of);
            }
            if (!not_plain) return root_offline ? "offline" : de_direct_read_code(e.code);
        } else if (!strcmp(op, "walk")) {
            dbuf b;
            db_init(&b);
            if (de_direct_walk(r->a, r->top, r->prefix, r->path, check_marker, marker_cb, r,
                               r->dir, walk_emit_cb, &b, &not_plain, &root_offline, &e) == 0) {
                if (r->known_top && !r->known_pool && strcmp(r->dir, r->known_id) != 0) {
                    db_free(&b);
                    return "offline";
                }
                const char *c = send_walk_buf(r, &b);
                db_free(&b);
                return c;
            }
            db_free(&b);
            if (!not_plain) return root_offline ? "offline" : de_direct_read_code(e.code);
        }
    }

    /* Shared directory (pool) read path: replay journal unlocked, then hold a->data_mu across
     * check_root and pool metadata/fd-open so marker and holder snapshots are atomic with pool
     * writes; release a->data_mu before reading/verifying/streaming file contents. */
    if (r->known_top && r->known_pool) {
        pool_share_before_request(r->known_id);
    } else {
        char pid[33];
        if (pool_share_find(r->top, pid) == 1) pool_share_before_request(pid);
    }
    if (pthread_mutex_lock(&r->a->data_mu)) return "io";
    const char *code = check_root(r);
    if (!code && (!strcmp(op, "file") || !strcmp(op, "hash"))) {
        de_open_res of;
        code = pool_open_file(r, r->path, &of);
        if (code && !strcmp(code, "missing") && check_root(r)) code = "offline";
        pthread_mutex_unlock(&r->a->data_mu);
        if (code) return code;
        return !strcmp(op, "hash") ? serve_opened_hash(r, &of) : serve_opened_file(r, &of);
    }
    if (!code) {
        if (!strcmp(op, "stat")) code = op_stat(r);
        else code = op_walk(r);
    }
    if (code && !strcmp(code, "missing") && check_root(r)) code = "offline";
    pthread_mutex_unlock(&r->a->data_mu);
    return code;
}

int dav_direct(app *a, const ok_request *req, ok_response *res, const char *op, int guard, int writable,
               const net_req *nr) {
    if (guard) return fail(res, status_code(guard));
    dreq *r = calloc(1, sizeof *r);
    if (!r) return -1;
    r->a = a;
    r->req = req;
    r->res = res;
    r->op = op;
    int rc, st = 0;
    if (parse(r)) {
        rc = fail(res, "invalid");
    } else if (nr && (r->write || net_req_acl_rules(nr) > 0) && (st = authorize(r, nr, &writable))) {
        rc = fail(res, status_code(st)); /* Go serveDirect: authorizeRequest(root, write) */
    } else if (r->write && !writable) {
        rc = fail(res, "readonly");
    } else if (!r->write) {
        const char *code = do_read(r);
        rc = code ? fail(res, code) : 0;
    } else if (before_request(r), pthread_mutex_lock(&a->data_mu)) {
        rc = -1;
    } else {
        const char *code;
        /* Go checkWriteUnderLock: the policy the request started with still lets it write */
        if (nr && (st = net_req_recheck(nr)) == 0)
            st = net_share_authorize(nr, r->top[0] ? r->top : NULL, 1, NULL);
        if (st) code = status_code(st);
        else code = do_write(r);
        /* A disappearing share or marker must never read as a missing photo. */
        if (code && !strcmp(code, "missing") && check_root(r)) code = "offline";
        rc = code ? fail(res, code) : (ok_res_empty(res, 204) ? -1 : api_header(res));
        pool_sw_end(r->w);
        pthread_mutex_unlock(&a->data_mu);
    }
    free(r);
    return rc;
}
