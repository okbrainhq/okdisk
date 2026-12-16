/* dav_direct.c - the OKPhotos direct API on the native engine (see dav_direct.h).
 *
 * Mirrors linux/dav/direct.go, direct_write.go and direct_batch.go for plain (non-shared)
 * directories: request parsing, the root and marker checks, reads (stat, file, hash, walk, batch)
 * and writes (init, mkdir, put, replace, rename, remove, rmdir). Writes additionally need the
 * write gate (du_writes_enabled). Every reply carries X-OKDisk-API: 1. Gaps: the list at the top of dav.c. */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "dav_direct.h"
#include "dav_engine.h"
#include "dav_json.h"
#include "dav_util.h"
#include <errno.h>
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
    char dir[33];                  /* pinned by check_root */
    uint64_t body_len;
} dreq;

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

/* Read the whole verified marker of this root (<= MARKER_LIMIT). NULL with *code set. */
static char *read_marker(dreq *r, size_t *n, const char **code) {
    char mrel[DU_MAX_PATH + 1];
    de_err e;
    de_item it;
    if (full(r, MARKER_PATH, mrel, sizeof mrel) || de_stat(r->a, r->dir, mrel, &it, &e)) {
        *code = "offline";
        return NULL;
    }
    if (!it.exists || it.folder) {
        *code = "missing";
        return NULL;
    }
    if (it.size > MARKER_LIMIT) {
        *code = "offline";
        return NULL;
    }
    int fd;
    uint64_t size;
    char sha[65], got[65];
    if (de_get(r->a, r->dir, mrel, MARKER_LIMIT, &fd, &size, sha, &e)) {
        *code = !strcmp(e.code, "not_found") ? "missing" : "offline";
        return NULL;
    }
    char *buf = malloc(size + 1);
    int ok = buf && (size == 0 || pread(fd, buf, size, 0) == (ssize_t)size) && !du_sha_fd(fd, size, got) &&
             !strcmp(got, sha);
    close(fd);
    if (!ok) {
        free(buf);
        *code = "offline";
        return NULL;
    }
    buf[size] = 0;
    *n = size;
    return buf;
}

static const char *check_root(dreq *r) {
    de_err e;
    char dir[33];
    if (de_find_dir(r->a, r->top, dir, &e)) return "offline";
    if (r->dir[0] && strcmp(r->dir, dir)) return "offline"; /* the share was replaced meanwhile */
    memcpy(r->dir, dir, sizeof dir);
    if (r->prefix[0]) {
        de_item it;
        if (de_stat(r->a, dir, r->prefix, &it, &e) || !it.exists || !it.folder) return "offline";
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
    if (de_stat(r->a, r->dir, f, it, &e)) return de_direct_code(e.code);
    if (!it->exists) return "missing";
    return NULL;
}

/* Stage the verified file at a root-relative path. */
static const char *open_file(dreq *r, const char *rel, int *fd, uint64_t *size, char sha[65]) {
    de_item it;
    const char *c = lookup(r, rel, &it);
    if (c) return c;
    if (it.folder) return "invalid";
    if (!strcmp(rel, MARKER_PATH) && it.size > MARKER_LIMIT) return "offline";
    if (it.size > DU_MAX_FILE) return "io";
    char f[DU_MAX_PATH + 1];
    de_err e;
    full(r, rel, f, sizeof f);
    if (de_get(r->a, r->dir, f, DU_MAX_FILE, fd, size, sha, &e))
        return !strcmp(e.code, "corrupt") ? "corrupt" : !strcmp(e.code, "too_large") ? "io" : de_direct_code(e.code);
    return NULL;
}

static const char *op_stat(dreq *r) {
    de_item it = {.exists = 1, .folder = 1};
    if (r->path[0]) {
        const char *c = lookup(r, r->path, &it);
        if (c) return c;
    }
    dbuf b;
    db_init(&b);
    db_printf(&b, "{\"dir\":%s,\"mtime\":-1,\"size\":%llu}\n", it.folder ? "true" : "false",
              (unsigned long long)(it.folder ? 0 : it.size));
    int rc = send_json(r->res, &b);
    db_free(&b);
    return rc ? "io" : NULL;
}

static const char *op_file(dreq *r) {
    int fd;
    uint64_t size;
    char sha[65];
    const char *c = open_file(r, r->path, &fd, &size, sha);
    if (c) return c;
    int rc = ok_res_file(r->res, r->req, fd, "application/octet-stream");
    close(fd);
    if (rc || ok_res_header(r->res, "X-Content-SHA256", sha) || api_header(r->res)) return "io";
    return NULL;
}

static const char *op_hash(dreq *r) {
    int fd;
    uint64_t size;
    char sha[65], got[65];
    const char *c = open_file(r, r->path, &fd, &size, sha);
    if (c) return c;
    int bad = du_sha_fd(fd, size, got);
    close(fd);
    if (bad || strcmp(got, sha)) return "corrupt";
    dbuf b;
    db_init(&b);
    db_printf(&b, "{\"sha256\":\"%s\",\"size\":%llu}\n", got, (unsigned long long)size);
    int rc = send_json(r->res, &b);
    db_free(&b);
    return rc ? "io" : NULL;
}

/* Serve a buffer as a file body (bodies above ok_res_bytes' limit), with X-OKDisk-API. */
static const char *send_staged(dreq *r, const dbuf *b, const char *mime) {
    char path[4096];
    int fd = du_stage_file(r->a, path, sizeof path);
    if (fd < 0) return "io";
    unlink(path);
    int bad = 0;
    for (size_t off = 0; off < b->len && !bad;) {
        ssize_t w = write(fd, b->p + off, b->len - off);
        if (w < 0 && errno == EINTR) continue;
        if (w <= 0) bad = 1;
        else off += (size_t)w;
    }
    if (!bad) bad = ok_res_file(r->res, r->req, fd, mime) || api_header(r->res);
    close(fd);
    return bad ? "io" : NULL;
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
        else if (de_list(r->a, r->dir, f, &v, &nv, &e)) code = de_direct_code(e.code);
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
            db_puts(&b, "{\"path\":");
            db_json_str(&b, child);
            db_printf(&b, ",\"size\":%llu,\"mtime\":-1}\n", (unsigned long long)v[i].size);
            if (b.len > WALK_MAX_BYTES) code = "io";
        }
        de_entries_free(v, nv);
        free(cur);
    }
    while (n) free(stack[--n]);
    free(stack);
    if (!code) code = check_root(r);
    if (!code) {
        db_puts(&b, "{\"done\":true}\n");
        code = b.oom ? "io" : send_staged(r, &b, "application/x-ndjson");
    }
    db_free(&b);
    return code;
}

/* ---- batch ---- */

typedef struct {
    char *path;      /* root-relative */
    const char *err; /* part error code, or NULL */
    int missing;     /* sent last, after the root was checked again */
    int fd;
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

static const char *op_batch(dreq *r) {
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
    if (!code) code = check_root(r);
    char f[DU_MAX_PATH + 1];
    if (!code && dirp && *dirp && full(r, dirp, f, sizeof f)) code = "invalid";
    if (!code) {
        items = calloc(BATCH_MAX_FILES + 1, sizeof *items);
        if (!items) code = "io";
    }
    if (!code && ranged) {
        de_entry *v = NULL;
        size_t nv = 0;
        de_err e;
        de_item dit;
        const char *c = *dirp ? lookup(r, dirp, &dit) : NULL;
        if (c) code = c;
        else if (*dirp && !dit.folder) code = "invalid";
        else if (full(r, dirp, f, sizeof f) || de_list(r->a, r->dir, f, &v, &nv, &e)) code = de_direct_code(e.code);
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
                items[ni++].fd = -1;
            }
        }
        free(names);
        de_entries_free(v, nv);
    } else if (!code) {
        for (const dj *x = list->child; x && !code; x = x->next) {
            char p[DU_MAX_PATH + 1];
            if ((dirp ? du_join(p, sizeof p, dirp, dj_str(x)) : snprintf(p, sizeof p, "%s", dj_str(x)) >= (int)sizeof p) ||
                full(r, p, f, sizeof f) || strlen(f) > DU_MAX_PATH || !(items[ni].path = strdup(p)))
                code = "invalid";
            else items[ni++].fd = -1;
        }
    }
    dj_free(doc);
    /* Admission in index order; then read each admitted file. */
    uint64_t left = BATCH_MAX_PAYLOAD;
    for (size_t i = 0; !code && i < ni; i++) {
        bitem *it = &items[i];
        de_item st;
        const char *c = lookup(r, it->path, &st);
        if (c) { it->err = c; it->missing = !strcmp(c, "missing"); continue; }
        if (st.folder) { it->err = "invalid"; continue; }
        if (st.size > left || st.size > DU_MAX_FILE) { it->err = "too_large"; continue; }
        left -= st.size;
        c = open_file(r, it->path, &it->fd, &it->size, it->sha);
        if (c) { it->err = c; continue; }
        char sum[65];
        if (du_sha_fd(it->fd, it->size, sum) || strcmp(sum, it->sha)) {
            close(it->fd);
            it->fd = -1;
            it->err = "corrupt";
        }
    }
    /* missing parts last, after the root was verified once more */
    if (!code && check_root(r)) {
        for (size_t i = 0; i < ni; i++)
            if (items[i].missing) items[i].err = "offline";
    }
    char path[4096];
    int out = -1;
    if (!code && (out = du_stage_file(r->a, path, sizeof path)) < 0) code = "io";
    if (out >= 0) unlink(path);
    unsigned char seed[16];
    char boundary[64];
    if (!code && getrandom(seed, sizeof seed, 0) != (ssize_t)sizeof seed) code = "io";
    if (!code) {
        int k = snprintf(boundary, sizeof boundary, "okdisk-");
        for (int i = 0; i < 16; i++) k += snprintf(boundary + k, sizeof boundary - (size_t)k, "%02x", seed[i]);
    }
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
            int bad = h.oom || write(out, h.p, h.len) != (ssize_t)h.len;
            db_free(&h);
            if (!bad && !it->err) bad = du_copy_fd(it->fd, out, it->size) || write(out, "\r\n", 2) != 2;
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
        if (ok_res_file(r->res, r->req, out, mime) || api_header(r->res) || ok_res_header(r->res, "X-OKDisk-Count", count) ||
            (ranged && ok_res_header(r->res, "X-OKDisk-More", more ? "true" : "false")))
            code = "io";
    }
    if (out >= 0) close(out);
    for (size_t i = 0; items && i < ni; i++) {
        free(items[i].path);
        if (items[i].fd >= 0) close(items[i].fd);
    }
    free(items);
    return code;
}

/* ---------------- writes (direct_write.go) ---------------- */

enum { WANT_ABSENT, ALLOW_FOLDER, ALLOW_FILE };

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
    de_entry *v;
    size_t nv;
    de_err e;
    if (full(r, parent, f, sizeof f) || de_list(r->a, r->dir, f, &v, &nv, &e)) return de_direct_code(e.code);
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
        const char *c = destination(r, cur, ALLOW_FOLDER, &exists);
        if (c) return c;
        if (!exists) {
            char f[DU_MAX_PATH + 1];
            de_err er;
            if (full(r, cur, f, sizeof f)) return "invalid";
            const char *argv[] = {"folder-create", r->dir, f};
            if (de_cmd(r->a, &er, 3, argv)) return !strcmp(er.code, "exists") ? "exists" : de_direct_code(er.code);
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
    char staged[65];
    if (r->body_len && du_sha_fd(fd, r->body_len, staged)) return "io";
    if (!r->body_len) {
        du_sha s;
        du_sha_init(&s);
        du_sha_hex(&s, staged);
    }
    if (de_put_fd(r->a, r->dir, f, fd, r->body_len, overwrite && !strcmp(r->op, "replace") ? "put" : "put-if-absent", &e))
        return !strcmp(e.code, "precondition_failed") ? "exists" : de_direct_code(e.code);
    /* What landed must be what was sent (direct_write.go publish). */
    de_item it;
    if (de_stat(r->a, r->dir, f, &it, &e) || !it.exists || it.folder || it.size != r->body_len || strcmp(it.sha, staged))
        return "corrupt";
    return NULL;
}

static const char *do_write(dreq *r) {
    const char *op = r->op, *c;
    if (!strcmp(op, "put") || !strcmp(op, "init") || !strcmp(op, "replace")) {
        if (r->body_len > DU_MAX_FILE) return "io";
        if (!strcmp(op, "init")) {
            char *m = malloc(r->body_len + 1);
            int fd = ok_req_body_fd(r->req);
            int ok = m && fd >= 0 && r->body_len > 0 && pread(fd, m, r->body_len, 0) == (ssize_t)r->body_len &&
                     valid_marker(m, r->body_len, "", "");
            free(m);
            if (!ok) return "invalid";
        }
    }
    if ((c = check_root(r))) return c;
    if (!strcmp(op, "mkdir")) return mkdirs(r, r->path);
    int exists;
    if (!strcmp(op, "init") || !strcmp(op, "put") || !strcmp(op, "replace")) {
        if (!strcmp(op, "init") && (c = mkdirs(r, ".okphotos"))) return c;
        if ((c = destination(r, r->path, !strcmp(op, "replace") ? ALLOW_FILE : WANT_ABSENT, &exists))) return c;
        return publish(r, exists);
    }
    de_item it;
    if ((c = lookup(r, r->path, &it))) return c;
    if (it.folder != !strcmp(op, "rmdir")) return "invalid";
    char f[DU_MAX_PATH + 1], t[DU_MAX_PATH + 1];
    de_err e;
    full(r, r->path, f, sizeof f);
    if (!strcmp(op, "rename")) {
        if ((c = destination(r, r->to, WANT_ABSENT, &exists))) return c;
        full(r, r->to, t, sizeof t);
        const char *argv[] = {"move", r->dir, f, t};
        if (de_cmd(r->a, &e, 4, argv)) return de_direct_code(e.code);
        return NULL;
    }
    const char *argv[] = {!strcmp(op, "rmdir") ? "rmdir" : "delete", r->dir, f};
    if (de_cmd(r->a, &e, 3, argv)) return de_direct_code(e.code);
    return NULL;
}

/* ---------------- entry ---------------- */

int dav_direct(app *a, const ok_request *req, ok_response *res, const char *op, int guard, int writable) {
    if (guard) return fail(res, status_code(guard));
    dreq *r = calloc(1, sizeof *r);
    if (!r) return -1;
    r->a = a;
    r->req = req;
    r->res = res;
    r->op = op;
    int rc;
    if (parse(r)) {
        rc = fail(res, "invalid");
    } else if (r->write && !writable) {
        rc = fail(res, "readonly");
    } else if (pthread_mutex_lock(&a->data_mu)) {
        rc = -1;
    } else {
        const char *code;
        if (r->write) code = do_write(r);
        else if (!(code = check_root(r))) {
            if (!strcmp(op, "stat")) code = op_stat(r);
            else if (!strcmp(op, "walk")) code = op_walk(r);
            else if (!strcmp(op, "batch")) code = op_batch(r);
            else if (!strcmp(op, "hash")) code = op_hash(r);
            else code = op_file(r);
        }
        /* A disappearing share or marker must never read as a missing photo. */
        if (code && !strcmp(code, "missing") && check_root(r)) code = "offline";
        rc = code ? fail(res, code) : (r->write ? (ok_res_empty(res, 204) ? -1 : api_header(res)) : 0);
        pthread_mutex_unlock(&a->data_mu);
    }
    free(r);
    return rc;
}
