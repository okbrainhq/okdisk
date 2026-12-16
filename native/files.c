/* files.c - OKDisk file routes on the OkCore host.
 *
 *   /v1/...              client routes of the user listener (with the user listener's browser
 *                        and Host guards, linux/server/userapi.go)
 *   /admin/files/v1/...  the admin mirror of the same routes (admin guards: the host)
 *   /admin/bin...        the bin (admin guards: the host)
 *
 * A port of linux/server/files.go and the bin handlers of admin.go (contract:
 * linux/server/API.md) onto the C core's in-process API, okd_execute() from okdisk.h: every core
 * command runs in this process against APP->state, never through a shell or the CLI. Uploads are
 * staged under APP->root/files-staging/uploads, hashed while staged and committed by the core
 * atomically; downloads are staged whole under APP->root/files-staging/downloads with the size cap
 * enforced by the core before it writes, re-hashed against the core's digest and handed to the
 * host (which serves Range and HEAD). The module refuses to touch anything unless APP->root carries
 * the pilot fixture marker and APP->state is APP->root/state.
 *
 * Not covered (see native/tests/files.sh for what is): shared directories (no pool registry:
 * create answers 501, member directories are only hidden from listings), transfers between
 * directories (501), Retry-After / Allow / ETag / Content-Disposition headers (the host only takes
 * X- response headers), the per-command CLI timeout, and the "before the body is read" order of the
 * upload checks (the host has received the body before a handler runs). */
#if !defined(_GNU_SOURCE) && !defined(_POSIX_C_SOURCE)
#define _POSIX_C_SOURCE 200809L
#endif

#include "app.h"
#include "file_json.h"
#include "file_sha.h"
#include "okdisk.h"

#include <arpa/inet.h>
#include <ctype.h>
#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <sys/stat.h>
#include <sys/statvfs.h>
#include <unistd.h>

#ifndef FILES_MAX_UPLOAD
#define FILES_MAX_UPLOAD (1024LL * 1024 * 1024) /* max_upload_bytes default of okdiskd */
#endif
#ifndef FILES_MAX_TRANSFERS
#define FILES_MAX_TRANSFERS 8                   /* okdiskd --max-transfers */
#endif
#ifndef FILES_MAX_TEMP_BYTES
#define FILES_MAX_TEMP_BYTES (8LL << 30)        /* okdiskd --max-temp-bytes */
#endif
#ifndef FILES_DISK_RESERVE
#define FILES_DISK_RESERVE (256LL << 20)        /* okdiskd --disk-reserve */
#endif

#define MAX_JSON_BODY (64 * 1024)
#define MAX_PATH_BYTES 1024
#define MAX_SEGMENT 255
#define MAX_NAME 255
#define CHUNK (1024 * 1024)
#define I63 LLONG_MAX
#define MAX_ATTR_TIME 4294967296000000000LL /* 2^32 seconds in nanoseconds */
#define RESERVED_PREFIX ".okdisk-pool/"
#define FIXTURE_MARKER ".okdisk-insights-pilot"
#define STAGING_DIR "files-staging"
#define EMPTY_SHA "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

/* ---------------- errors ---------------- */

typedef struct {
    int status;
    char code[48];
    char msg[512];
    fj_buf extra; /* ,"key":value pairs copied from a core error */
} herr;

/* Copy s into dst[cap] as valid UTF-8 (invalid bytes become '?'), cut on a character boundary. */
static void copy_utf8(char *dst, size_t cap, const char *s) {
    size_t o = 0, n = strlen(s);
    for (size_t i = 0; i < n && o + 1 < cap;) {
        size_t l = 1;
        unsigned char c = (unsigned char)s[i];
        if (c >= 0x80) {
            l = 0;
            for (size_t k = 2; k <= 4 && !l; k++)
                if (i + k <= n && fj_utf8_valid(s + i, k)) l = k;
        }
        if (!l) { dst[o++] = '?'; i++; continue; }
        if (o + l + 1 > cap) break;
        memcpy(dst + o, s + i, l);
        o += l;
        i += l;
    }
    dst[o] = 0;
}

static int valid_code(const char *c) {
    size_t n = strlen(c);
    if (!n || n >= 48) return 0;
    for (size_t i = 0; i < n; i++)
        if (!((c[i] >= 'a' && c[i] <= 'z') || (c[i] >= '0' && c[i] <= '9') || c[i] == '_')) return 0;
    return 1;
}

__attribute__((format(printf, 4, 5)))
static int he_set(herr *e, int status, const char *code, const char *fmt, ...) {
    e->status = status;
    snprintf(e->code, sizeof e->code, "%s", valid_code(code) ? code : "internal_error");
    char tmp[512];
    va_list ap;
    va_start(ap, fmt);
    vsnprintf(tmp, sizeof tmp, fmt, ap);
    va_end(ap);
    copy_utf8(e->msg, sizeof e->msg, tmp);
    fb_free(&e->extra);
    return -1;
}

/* HTTPStatusForCode of linux/server/cli.go. */
static int status_for(const char *code) {
    static const char *const s503[] = {"replica_unavailable", "replica_stale", "insufficient_stores", "locked",
                                       "in_doubt", "frozen", "read_only", "not_initialized", "timeout",
                                       "cli_unavailable", "busy", "staging_unenforceable", NULL};
    static const char *const s409[] = {"exists", "not_empty", "is_directory", "not_directory", "conflict",
                                       "idempotency_conflict", "plan_invalid", "plan_stale", "candidate_invalid",
                                       "regression_refused", "unprovable", NULL};
    static const char *const s400[] = {"usage", "invalid_argument", "invalid_path", "unsafe_path", NULL};
    for (int i = 0; s503[i]; i++) if (!strcmp(code, s503[i])) return 503;
    if (!strcmp(code, "no_space") || !strcmp(code, "staging_limit")) return 507;
    if (!strcmp(code, "not_found")) return 404;
    for (int i = 0; s409[i]; i++) if (!strcmp(code, s409[i])) return 409;
    if (!strcmp(code, "precondition_failed") || !strcmp(code, "not_sync")) return 412;
    if (!strcmp(code, "too_large")) return 413;
    for (int i = 0; s400[i]; i++) if (!strcmp(code, s400[i])) return 400;
    return 500;
}

/* ---------------- request context ---------------- */

enum { AREA_USER = 1, AREA_ADMIN_FILES, AREA_BIN };

typedef struct {
    app *a;
    const ok_request *req;
    ok_response *res;
    const char *method;
    int area;
    herr e;
} fx;

static int is_method(const fx *x, const char *m) { return !strcmp(x->method, m); }

static int send_err(fx *x) {
    if (!x->e.extra.len)
        return app_error(x->res, x->e.status, x->e.code, x->e.msg) ? -1 : 0;
    fj_buf b = {0};
    fb_puts(&b, "{\"error\":");
    fb_str(&b, x->e.code, strlen(x->e.code));
    fb_puts(&b, ",\"message\":");
    fb_str(&b, x->e.msg, strlen(x->e.msg));
    fb_put(&b, x->e.extra.p, x->e.extra.len);
    fb_puts(&b, "}");
    const char *s = fb_cstr(&b);
    int rc = s && !app_json(x->res, x->e.status, s) ? 0 : -1;
    fb_free(&b);
    return rc;
}

static int send_buf(fx *x, int status, fj_buf *b) {
    const char *s = fb_cstr(b);
    int rc = s && !app_json(x->res, status, s) ? 0 : -1;
    fb_free(b);
    return rc;
}

/* ---------------- module state: staging area and transfer budget ---------------- */

static struct {
    int ready;
    char tmp[PATH_MAX - 128], up[PATH_MAX - 64], dl[PATH_MAX - 64];
    int active;
    long long reserved;
} G;

/* Remove what is inside dfd (files, and directories up to depth levels down). Never follows links. */
static void clear_dir(int dfd, int depth) {
    int dup_fd = dup(dfd);
    if (dup_fd < 0) return;
    DIR *d = fdopendir(dup_fd);
    if (!d) { close(dup_fd); return; }
    struct dirent *ent;
    while ((ent = readdir(d))) {
        if (!strcmp(ent->d_name, ".") || !strcmp(ent->d_name, "..")) continue;
        if (unlinkat(dfd, ent->d_name, 0) == 0 || depth <= 0) continue;
        int sub = openat(dfd, ent->d_name, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
        if (sub < 0) continue;
        clear_dir(sub, depth - 1);
        close(sub);
        unlinkat(dfd, ent->d_name, AT_REMOVEDIR);
    }
    closedir(d);
}

/* A private directory of ours: created 0700 when missing; a symlink, another owner or group/other
 * access is refused. */
static int private_dir(const char *path) {
    if (mkdir(path, 0700) != 0 && errno != EEXIST) return -1;
    struct stat st;
    if (lstat(path, &st) != 0 || !S_ISDIR(st.st_mode) || st.st_uid != geteuid() || (st.st_mode & 077)) return -1;
    return 0;
}

/* Called with a->mu held. */
static int staging_init_locked(app *a) {
    if (G.ready) return 0;
    const char *root = a->root, *state = a->state;
    size_t rl = root ? strlen(root) : 0;
    if (!rl || root[0] != '/' || rl > PATH_MAX - 192 || !state || strncmp(state, root, rl) ||
        strcmp(state + rl, "/state"))
        return -1;
    char marker[PATH_MAX];
    snprintf(marker, sizeof marker, "%s/%s", root, FIXTURE_MARKER);
    int mfd = open(marker, O_RDONLY | O_NOFOLLOW | O_CLOEXEC);
    if (mfd < 0) return -1;
    struct stat st;
    int bad = fstat(mfd, &st) != 0 || !S_ISREG(st.st_mode);
    close(mfd);
    if (bad) return -1;
    snprintf(G.tmp, sizeof G.tmp, "%s/%s", root, STAGING_DIR);
    snprintf(G.up, sizeof G.up, "%s/uploads", G.tmp);
    snprintf(G.dl, sizeof G.dl, "%s/downloads", G.tmp);
    if (private_dir(G.tmp) || private_dir(G.up) || private_dir(G.dl)) return -1;
    /* leftovers of an earlier process (okdiskd also empties its temp root at startup) */
    for (int i = 0; i < 2; i++) {
        int dfd = open(i ? G.dl : G.up, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
        if (dfd < 0) return -1;
        clear_dir(dfd, 1);
        close(dfd);
    }
    G.ready = 1;
    return 0;
}

static int staging_ready(fx *x) {
    pthread_mutex_lock(&x->a->mu);
    int rc = staging_init_locked(x->a);
    pthread_mutex_unlock(&x->a->mu);
    if (rc) return he_set(&x->e, 503, "not_initialized", "the file staging area is not usable");
    return 0;
}

static long long fs_free(const char *dir) {
    struct statvfs sv;
    if (statvfs(dir, &sv) != 0) return -1;
    unsigned long long bs = sv.f_frsize ? sv.f_frsize : sv.f_bsize;
    if (bs && sv.f_bavail > (unsigned long long)I63 / bs) return I63;
    return (long long)(sv.f_bavail * bs);
}

/* TransferBudget.checkLocked of files.go. */
static int budget_check_locked(herr *e, long long n) {
    if (G.active >= FILES_MAX_TRANSFERS) return he_set(e, 503, "busy", "too many concurrent transfers");
    if (n > FILES_MAX_TEMP_BYTES - G.reserved) return he_set(e, 503, "busy", "temporary space budget exhausted");
    long long fr = fs_free(G.tmp);
    if (fr >= 0 && fr - n - G.reserved < FILES_DISK_RESERVE)
        return he_set(e, 507, "insufficient_storage", "not enough local temp space");
    return 0;
}

static int budget(fx *x, long long n, int acquire) {
    pthread_mutex_lock(&x->a->mu);
    int rc = budget_check_locked(&x->e, n);
    if (!rc && acquire) {
        G.active++;
        G.reserved += n;
    }
    pthread_mutex_unlock(&x->a->mu);
    return rc;
}

static void budget_release(fx *x, long long n) {
    pthread_mutex_lock(&x->a->mu);
    G.active--;
    G.reserved -= n;
    pthread_mutex_unlock(&x->a->mu);
}

/* ---------------- core commands ---------------- */

typedef struct {
    char *json;
    fj_node *root;
    int exit;
} core_out;

static void core_free(core_out *o) {
    fj_free(o->root);
    free(o->json);
    memset(o, 0, sizeof *o);
}

/* Fill x->e from a core error object: status by code, message, and the fields okdiskd passes on. */
static int core_error(fx *x, const fj_node *obj, const char *code) {
    const char *m = fj_str(obj, "message");
    he_set(&x->e, status_for(valid_code(code) ? code : "cli_bad_output"), valid_code(code) ? code : "cli_bad_output",
           "%s", m && *m ? m : code);
    static const char *const pass[] = {"cause", "txid", "generation", "purged", NULL};
    for (int i = 0; pass[i]; i++) {
        const fj_node *v = fj_get(obj, pass[i]);
        if (!v || (v->t != FJ_STR && v->t != FJ_NUM)) continue;
        fb_printf(&x->e.extra, ",\"%s\":", pass[i]);
        fb_raw(&x->e.extra, v);
    }
    return -1;
}

/* Run one core command (NULL-terminated literal arguments). 0: o->root is the reply object;
 * -1: x->e is set (a core error keeps its code). */
static int core_run(fx *x, core_out *o, const char *cmd, ...) {
    char *argv[16];
    int argc = 0;
    argv[argc++] = (char *)cmd;
    va_list ap;
    va_start(ap, cmd);
    const char *s;
    while ((s = va_arg(ap, const char *)) && argc < 15) argv[argc++] = (char *)s;
    va_end(ap);
    argv[argc] = NULL;
    memset(o, 0, sizeof *o);
    o->exit = 1;
    o->json = okd_execute(x->a->state, argc, argv, &o->exit);
    if (!o->json) return he_set(&x->e, 500, "internal_error", "out of memory");
    o->root = fj_parse(o->json, strlen(o->json));
    if (!o->root || o->root->t != FJ_OBJ) {
        if (o->exit != 0) return he_set(&x->e, 500, "cli_failed", "core command %s failed (exit %d)", cmd, o->exit);
        return he_set(&x->e, 500, "cli_bad_output", "core did not return a JSON object");
    }
    const char *code = fj_str(o->root, "error");
    if (code && *code) return core_error(x, o->root, code);
    if (o->exit != 0) return he_set(&x->e, 500, "cli_failed", "core command %s failed (exit %d)", cmd, o->exit);
    return 0;
}

/* Send the core's reply object as it is. */
static int send_core(fx *x, int status, core_out *o) {
    int rc = app_json(x->res, status, o->json) ? -1 : 0;
    core_free(o);
    return rc;
}

/* ---------------- paths and query strings ---------------- */

static int hexval(char c) {
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
}

/* strictPercentDecode of files.go: %XX escapes, valid UTF-8. out needs n+1 bytes. */
static int pct_decode(const char *s, size_t n, char *out, size_t *outlen, int plus_space) {
    size_t o = 0;
    for (size_t i = 0; i < n; i++) {
        if (s[i] == '%') {
            if (i + 2 >= n) return -1;
            int hi = hexval(s[i + 1]), lo = hexval(s[i + 2]);
            if (hi < 0 || lo < 0) return -1;
            out[o++] = (char)(hi << 4 | lo);
            i += 2;
        } else {
            out[o++] = plus_space && s[i] == '+' ? ' ' : s[i];
        }
    }
    out[o] = 0;
    *outlen = o;
    return fj_utf8_valid(out, o) ? 0 : -1;
}

typedef struct {
    const char *p;
    size_t n;
} span;

/* checkSegments of files.go; out has MAX_PATH_BYTES + 1 bytes. */
static int check_segments(herr *e, const span *segs, size_t count, char *out) {
    size_t total = 0;
    for (size_t i = 0; i < count; i++) {
        const char *s = segs[i].p;
        size_t n = segs[i].n;
        if (!fj_utf8_valid(s, n)) return he_set(e, 400, "invalid_path", "path is not UTF-8");
        if (!n || (n == 1 && s[0] == '.') || (n == 2 && s[0] == '.' && s[1] == '.') || memchr(s, '/', n) ||
            memchr(s, '\\', n) || n > MAX_SEGMENT)
            return he_set(e, 400, "invalid_path", "invalid path segment");
        for (size_t k = 0; k < n; k++)
            if ((unsigned char)s[k] < 0x20 || s[k] == 0x7f)
                return he_set(e, 400, "invalid_path", "control characters in path");
        total += n + (i ? 1 : 0);
    }
    if (!count || !total || total > MAX_PATH_BYTES || segs[0].p[0] == '-')
        return he_set(e, 400, "invalid_path", "invalid path");
    size_t o = 0;
    for (size_t i = 0; i < count; i++) {
        if (i) out[o++] = '/';
        memcpy(out + o, segs[i].p, segs[i].n);
        o += segs[i].n;
    }
    out[o] = 0;
    return 0;
}

/* Split s[n] on '/' and check the segments. */
static int split_check(herr *e, const char *s, size_t n, char *out) {
    size_t count = 1;
    for (size_t i = 0; i < n; i++) count += s[i] == '/';
    span *segs = calloc(count, sizeof *segs);
    if (!segs) return he_set(e, 500, "internal_error", "out of memory");
    size_t k = 0, start = 0;
    for (size_t i = 0; i <= n; i++)
        if (i == n || s[i] == '/') {
            segs[k].p = s + start;
            segs[k].n = i - start;
            k++;
            start = i + 1;
        }
    int rc = check_segments(e, segs, count, out);
    free(segs);
    return rc;
}

/* cleanPath of files.go for a string s[n]. */
static int clean_path_str(herr *e, const char *s, size_t n, const char *what, int allow_root, char *out) {
    if (n && s[0] == '/') { s++; n--; }
    if (n && s[n - 1] == '/') n--;
    if (!n) {
        if (allow_root) { out[0] = 0; return 0; }
        return he_set(e, 400, "invalid_path", "%s is required", what);
    }
    if (split_check(e, s, n, out)) {
        char m[600];
        snprintf(m, sizeof m, "%s: %s", what, e->msg);
        copy_utf8(e->msg, sizeof e->msg, m);
        return -1;
    }
    return 0;
}

static int clean_path(herr *e, const fj_node *v, const char *what, int allow_root, char *out) {
    if (!v || v->t != FJ_STR) return he_set(e, 400, "invalid_argument", "%s must be a string", what);
    return clean_path_str(e, v->str, v->slen, what, allow_root, out);
}

/* parseBrowseQuery of files.go. out has MAX_PATH_BYTES + 1 bytes for a checked path, or (for a
 * bin item, where the core validates the path) up to outcap bytes. */
static int browse_query(herr *e, const char *q, int item_relative, char *out, size_t outcap) {
    out[0] = 0;
    if (!*q) return 0;
    size_t qn = strlen(q), pairs = 1;
    for (size_t i = 0; i < qn; i++) pairs += q[i] == '&';
    if (pairs > 8) return he_set(e, 400, "invalid_argument", "malformed query string");
    char *k = malloc(qn + 1), *v = malloc(qn + 1), *pathv = malloc(qn + 1);
    char unknown[8][128];
    int nunknown = 0, npath = 0, rc = 0;
    size_t pathlen = 0;
    if (!k || !v || !pathv) { rc = he_set(e, 500, "internal_error", "out of memory"); goto out; }
    for (const char *p = q;;) {
        const char *amp = strchr(p, '&');
        size_t len = amp ? (size_t)(amp - p) : strlen(p);
        const char *eq = memchr(p, '=', len);
        size_t kl, vl;
        if (!len || !eq || pct_decode(p, (size_t)(eq - p), k, &kl, 1) ||
            pct_decode(eq + 1, len - (size_t)(eq - p) - 1, v, &vl, 1)) {
            rc = he_set(e, 400, "invalid_argument", "malformed query string");
            goto out;
        }
        if (strcmp(k, "path") || kl != 4) {
            int seen = 0;
            for (int i = 0; i < nunknown; i++) seen |= !strcmp(unknown[i], k);
            if (!seen && nunknown < 8) copy_utf8(unknown[nunknown++], sizeof unknown[0], k);
        } else {
            npath++;
            memcpy(pathv, v, vl + 1);
            pathlen = vl;
        }
        if (!amp) break;
        p = amp + 1;
    }
    if (nunknown) {
        for (int i = 1; i < nunknown; i++)
            for (int j = i; j > 0 && strcmp(unknown[j - 1], unknown[j]) > 0; j--) {
                char t[128];
                memcpy(t, unknown[j], sizeof t);
                memcpy(unknown[j], unknown[j - 1], sizeof t);
                memcpy(unknown[j - 1], t, sizeof t);
            }
        char list[512] = "";
        for (int i = 0; i < nunknown; i++) {
            size_t l = strlen(list);
            snprintf(list + l, sizeof list - l, "%s%s", i ? " " : "", unknown[i]);
        }
        rc = he_set(e, 400, "invalid_argument", "unknown query parameters: [%s]", list);
        goto out;
    }
    if (npath > 1) { rc = he_set(e, 400, "invalid_argument", "path given more than once"); goto out; }
    if (!npath) goto out;
    if (item_relative) {
        if (memchr(pathv, 0, pathlen) || pathlen >= outcap) {
            rc = he_set(e, 400, "invalid_argument", "bad argument");
            goto out;
        }
        memcpy(out, pathv, pathlen + 1);
        goto out;
    }
    rc = clean_path_str(e, pathv, pathlen, "path", 1, out);
out:
    free(k);
    free(v);
    free(pathv);
    return rc;
}

static int is_hex32(const char *s) {
    if (strlen(s) != 32) return 0;
    for (int i = 0; i < 32; i++)
        if (!((s[i] >= '0' && s[i] <= '9') || (s[i] >= 'a' && s[i] <= 'f'))) return 0;
    return 1;
}

/* ---------------- routes ---------------- */

enum { RK_HEALTH, RK_DIRS, RK_DIR, RK_BROWSE, RK_CAPACITY, RK_FOLDERS, RK_LIST, RK_FILE, RK_MOVE, RK_TRANSFER,
       RK_RMDIR, RK_ATTRS };

static const char *const ROUTE_METHODS[] = {
    [RK_HEALTH] = "GET",           [RK_DIRS] = "GET, POST",
    [RK_DIR] = "PATCH, DELETE",    [RK_BROWSE] = "GET",
    [RK_CAPACITY] = "GET",         [RK_FOLDERS] = "POST, PATCH, DELETE",
    [RK_LIST] = "GET",             [RK_FILE] = "GET, HEAD, PUT, PATCH, DELETE",
    [RK_MOVE] = "POST",            [RK_TRANSFER] = "POST",
    [RK_RMDIR] = "POST",           [RK_ATTRS] = "POST",
};

typedef struct {
    int kind;
    char dir[33];
    char path[MAX_PATH_BYTES + 1];
} route;

/* resolveFileRoute of files.go. 1: found; 0: no such route; -1: e is set. */
static int resolve(herr *e, const char *rel, route *rt) {
    memset(rt, 0, sizeof *rt);
    if (!strcmp(rel, "/v1/health")) { rt->kind = RK_HEALTH; return 1; }
    if (!strcmp(rel, "/v1/dirs") || !strcmp(rel, "/v1/dirs/")) { rt->kind = RK_DIRS; return 1; }
    if (strncmp(rel, "/v1/dirs/", 9)) return 0;
    const char *rest = rel + 9, *slash = strchr(rest, '/');
    size_t dl = slash ? (size_t)(slash - rest) : strlen(rest), outl;
    char dec[64];
    if (dl >= sizeof dec || pct_decode(rest, dl, dec, &outl, 0) || outl != 32 || memchr(dec, 0, outl) ||
        !is_hex32(dec))
        return he_set(e, 400, "invalid_argument", "invalid dir id");
    memcpy(rt->dir, dec, 33);
    if (!slash) { rt->kind = RK_DIR; return 1; }
    const char *tail = slash + 1;
    static const struct { const char *name; int kind; } named[] = {
        {"browse", RK_BROWSE}, {"capacity", RK_CAPACITY}, {"folders", RK_FOLDERS}, {"move", RK_MOVE},
        {"rmdir", RK_RMDIR},   {"attrs", RK_ATTRS},       {"transfer", RK_TRANSFER},
        {"files", RK_LIST},    {"files/", RK_LIST}};
    for (size_t i = 0; i < sizeof named / sizeof named[0]; i++)
        if (!strcmp(tail, named[i].name)) { rt->kind = named[i].kind; return 1; }
    if (strncmp(tail, "files/", 6)) return 0;
    tail += 6;
    size_t tn = strlen(tail), count = 1;
    for (size_t i = 0; i < tn; i++) count += tail[i] == '/';
    char *buf = malloc(tn + 1);
    span *segs = calloc(count, sizeof *segs);
    int rc = 1;
    if (!buf || !segs) { rc = he_set(e, 500, "internal_error", "out of memory"); goto out; }
    size_t k = 0, start = 0, o = 0;
    for (size_t i = 0; i <= tn; i++)
        if (i == tn || tail[i] == '/') {
            size_t sl;
            if (pct_decode(tail + start, i - start, buf + o, &sl, 0)) {
                rc = he_set(e, 400, "invalid_path", "path is not UTF-8");
                goto out;
            }
            segs[k].p = buf + o;
            segs[k].n = sl;
            k++;
            o += sl + 1;
            start = i + 1;
        }
    if (check_segments(e, segs, count, rt->path)) { rc = -1; goto out; }
    rt->kind = RK_FILE;
out:
    free(buf);
    free(segs);
    return rc;
}

static int method_allowed(int kind, const char *m) {
    const char *list = ROUTE_METHODS[kind];
    size_t ml = strlen(m);
    for (const char *p = list; *p;) {
        const char *c = strchr(p, ',');
        size_t l = c ? (size_t)(c - p) : strlen(p);
        if (l == ml && !strncmp(p, m, ml)) return 1;
        if (!c) break;
        p = c + 2;
    }
    return 0;
}

/* ---------------- request checks ---------------- */

static int hdr(fx *x, const char *name, char *out, size_t cap) { return ok_req_header(x->req, name, out, cap); }

/* CheckFraming of httpbase.go. */
static int framing(fx *x, int body_allowed) {
    char v[64];
    if (hdr(x, "Transfer-Encoding", v, sizeof v) != OK_PARAM_MISSING)
        return he_set(&x->e, 411, "length_required", "Transfer-Encoding is not accepted; send Content-Length");
    int r = hdr(x, "Content-Length", v, sizeof v);
    if (r == OK_PARAM_OK) {
        size_t n = strlen(v);
        if (!n || n > 15 || strspn(v, "0123456789") != n)
            return he_set(&x->e, 400, "invalid_content_length", "invalid_content_length");
        if (strtoll(v, NULL, 10) > 0 && !body_allowed)
            return he_set(&x->e, 400, "unexpected_body", "%s must not carry a body here", x->method);
    } else if (r == OK_PARAM_INVALID) {
        return he_set(&x->e, 400, "invalid_content_length", "duplicate Content-Length");
    } else if (r != OK_PARAM_MISSING) {
        return he_set(&x->e, 400, "invalid_content_length", "invalid_content_length");
    } else if (ok_req_body_size(x->req) > 0 && !body_allowed) {
        return he_set(&x->e, 400, "unexpected_body", "%s must not carry a body here", x->method);
    }
    return 0;
}

static int is_loopback_name(const char *raw) {
    char n[300];
    size_t l = strlen(raw);
    if (l >= sizeof n) return 0;
    size_t s = 0;
    while (s < l && (raw[s] == '[' || raw[s] == ']' || isspace((unsigned char)raw[s]))) s++;
    while (l > s && (raw[l - 1] == '[' || raw[l - 1] == ']' || isspace((unsigned char)raw[l - 1]))) l--;
    for (size_t i = s; i < l; i++) n[i - s] = (char)tolower((unsigned char)raw[i]);
    n[l - s] = 0;
    if (!strcmp(n, "localhost")) return 1;
    unsigned char a4[4], a6[16];
    if (inet_pton(AF_INET, n, a4) == 1) return a4[0] == 127;
    if (inet_pton(AF_INET6, n, a6) == 1) {
        static const unsigned char lo[16] = {0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1};
        static const unsigned char mapped[12] = {0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff};
        return !memcmp(a6, lo, 16) || (!memcmp(a6, mapped, 12) && a6[12] == 127);
    }
    return 0;
}

/* UserAPIHandler.gate of userapi.go for a loopback listener without allowed_hosts. */
static int user_gate(fx *x) {
    char h[300];
    if (hdr(x, "Host", h, sizeof h) != OK_PARAM_OK) h[0] = 0;
    size_t l = strlen(h);
    while (l && isspace((unsigned char)h[l - 1])) h[--l] = 0;
    const char *hs = h;
    while (isspace((unsigned char)*hs)) hs++;
    if (!*hs) return he_set(&x->e, 400, "bad_host", "Host header required");
    char name[300];
    snprintf(name, sizeof name, "%s", hs);
    if (name[0] == '[') {
        char *rb = strchr(name, ']');
        if (rb) rb[1] = 0;
    } else {
        char *colon = strrchr(name, ':');
        if (colon) *colon = 0;
    }
    if (!is_loopback_name(name)) return he_set(&x->e, 421, "bad_host", "Host not allowed");
    char v[256];
    if (hdr(x, "Origin", v, sizeof v) != OK_PARAM_MISSING)
        return he_set(&x->e, 403, "origin_not_allowed", "browser origins are not accepted");
    int r = hdr(x, "Sec-Fetch-Site", v, sizeof v);
    if (r == OK_PARAM_INVALID || r == OK_PARAM_TOO_LONG ||
        (r == OK_PARAM_OK && v[0] && strcmp(v, "none") && strcmp(v, "same-origin")))
        return he_set(&x->e, 403, "cross_site_request", "cross-site browser requests are not accepted");
    return 0;
}

/* oneHeader of files.go: 0 with *has set, or -1. */
static int one_header(fx *x, const char *name, char *out, size_t cap, int *has) {
    int r = hdr(x, name, out, cap);
    *has = r == OK_PARAM_OK;
    if (r == OK_PARAM_OK || r == OK_PARAM_MISSING) return 0;
    out[0] = 0;
    if (r == OK_PARAM_TOO_LONG) return he_set(&x->e, 400, "invalid_argument", "%s is too long", name);
    return he_set(&x->e, 400, "invalid_argument", "%s given more than once", name);
}

/* Read the whole body (at most cap bytes) into a NUL-terminated heap buffer. */
static int read_body(fx *x, size_t n, char **out) {
    *out = NULL;
    int fd = ok_req_body_fd(x->req);
    if (n && fd < 0) return he_set(&x->e, 400, "invalid_json", "truncated request body");
    char *b = malloc(n + 1);
    if (!b) return he_set(&x->e, 500, "internal_error", "out of memory");
    size_t got = 0;
    while (got < n) {
        ssize_t r = pread(fd, b + got, n - got, (off_t)got);
        if (r < 0 && errno == EINTR) continue;
        if (r <= 0) { free(b); return he_set(&x->e, 400, "invalid_json", "truncated request body"); }
        got += (size_t)r;
    }
    b[n] = 0;
    *out = b;
    return 0;
}

/* ReadJSONBody of httpbase.go (allowEmpty false). */
static int json_body(fx *x, fj_node **out, char **text) {
    *out = NULL;
    *text = NULL;
    size_t n = ok_req_body_size(x->req);
    if (!n) return he_set(&x->e, 400, "invalid_json", "request body is required");
    if (n > MAX_JSON_BODY) return he_set(&x->e, 413, "too_large", "JSON body too large");
    char ct[256];
    if (hdr(x, "Content-Type", ct, sizeof ct) != OK_PARAM_OK) ct[0] = 0;
    char *semi = strchr(ct, ';');
    if (semi) *semi = 0;
    char *s = ct;
    while (isspace((unsigned char)*s)) s++;
    size_t l = strlen(s);
    while (l && isspace((unsigned char)s[l - 1])) s[--l] = 0;
    if (strcasecmp(s, "application/json"))
        return he_set(&x->e, 415, "unsupported_media_type", "Content-Type must be application/json");
    if (read_body(x, n, text)) return -1;
    *out = fj_parse(*text, n);
    if (!*out || (*out)->t != FJ_OBJ) {
        fj_free(*out);
        *out = NULL;
        free(*text);
        *text = NULL;
        return he_set(&x->e, 400, "invalid_json", "request body must be a JSON object");
    }
    return 0;
}

/* CheckArg of cli.go. */
static int check_arg(herr *e, const char *v, const char *what) {
    if (!*v) return he_set(e, 400, "invalid_argument", "%s is required", what);
    if (strlen(v) > 4096) return he_set(e, 400, "invalid_argument", "%s is too long", what);
    if (v[0] == '-') return he_set(e, 400, "invalid_argument", "%s must not start with '-'", what);
    for (const char *p = v; *p; p++)
        if ((unsigned char)*p < 0x20 || *p == 0x7f)
            return he_set(e, 400, "invalid_argument", "%s contains control characters", what);
    return 0;
}

static int reserved_name(const char *n) { return !strncmp(n, RESERVED_PREFIX, strlen(RESERVED_PREFIX)); }

static int reserved_error(herr *e) {
    return he_set(e, 400, "invalid_argument",
                  "directory names starting with \"%s\" are reserved for shared directories", RESERVED_PREFIX);
}

/* validateAttrsTuple of files.go. */
static int valid_attrs(herr *e, const char *v) {
    long long nums[3];
    const char *p = v;
    if (strlen(v) > 48) goto bad;
    for (int i = 0; i < 3; i++) {
        const char *end = strchr(p, ':');
        size_t l = end ? (size_t)(end - p) : strlen(p);
        if ((i < 2) != (end != NULL)) goto bad;
        size_t neg = l && p[0] == '-', digits = l - neg;
        if (digits < 1 || digits > 19 || strspn(p + neg, "0123456789") < digits) goto bad;
        char tmp[24];
        memcpy(tmp, p, l);
        tmp[l] = 0;
        errno = 0;
        nums[i] = strtoll(tmp, NULL, 10);
        if (errno) goto bad;
        p += l + 1;
    }
    char canon[80];
    snprintf(canon, sizeof canon, "%lld:%lld:%lld", nums[0], nums[1], nums[2]);
    if (strcmp(canon, v) || nums[0] < -1 || nums[0] > 0777 || nums[1] < -2 || nums[1] >= MAX_ATTR_TIME ||
        nums[2] < -2 || nums[2] >= MAX_ATTR_TIME || (nums[0] == -1 && nums[1] == -1 && nums[2] == -1))
        goto bad;
    return 0;
bad:
    return he_set(e, 400, "invalid_argument", "invalid attributes");
}

static int all_digits(const char *s) { return *s && strspn(s, "0123456789") == strlen(s); }

/* boundedDecimal of files.go. */
static long long bounded_decimal(const char *digits, long long limit) {
    while (*digits == '0') digits++;
    if (!*digits) return 0;
    if (strlen(digits) > 19) return limit;
    errno = 0;
    unsigned long long v = strtoull(digits, NULL, 10);
    if (errno || v > (unsigned long long)limit) return limit;
    return (long long)v;
}

/* ---------------- directory routes ---------------- */

static int is_binned(const fj_node *d) {
    if (fj_bool_true(d, "deleted") || fj_bool_true(d, "in_bin") || fj_bool_true(d, "trashed")) return 1;
    const char *st = fj_str(d, "state");
    return st && (!strcmp(st, "deleted") || !strcmp(st, "trashed"));
}

static void pick(fj_buf *b, const fj_node *obj, const char *const *keys, int *first) {
    for (int i = 0; keys[i]; i++) {
        const fj_node *v = fj_get(obj, keys[i]);
        if (!v) continue;
        fb_puts(b, *first ? "" : ",");
        *first = 0;
        fb_str(b, keys[i], strlen(keys[i]));
        fb_puts(b, ":");
        fb_raw(b, v);
    }
}

static int list_dirs(fx *x) {
    core_out o;
    if (core_run(x, &o, "status", NULL)) { core_free(&o); return send_err(x); }
    const fj_node *dirs = fj_get(o.root, "dirs");
    size_t cnt = dirs && dirs->t == FJ_ARR ? dirs->n : 0, n = 0;
    const fj_node **live = calloc(cnt + 1, sizeof *live);
    if (!live) { core_free(&o); return -1; }
    for (const fj_node *d = cnt ? dirs->kids : NULL; d; d = d->next) {
        const char *name = fj_str(d, "name");
        if (d->t != FJ_OBJ || is_binned(d) || (name && reserved_name(name))) continue;
        live[n++] = d;
    }
    for (size_t i = 1; i < n; i++) /* stable insertion sort by name, like sort.SliceStable */
        for (size_t j = i; j > 0; j--) {
            const char *a = fj_str(live[j - 1], "name"), *b = fj_str(live[j], "name");
            if (strcmp(a ? a : "", b ? b : "") <= 0) break;
            const fj_node *t = live[j];
            live[j] = live[j - 1];
            live[j - 1] = t;
        }
    static const char *const keys[] = {"id", "name", "replicas", "generation", "state", "latest_unknown", NULL};
    fj_buf b = {0};
    fb_puts(&b, "{\"dirs\":[");
    for (size_t i = 0; i < n; i++) {
        int first = 1;
        fb_puts(&b, i ? ",{" : "{");
        pick(&b, live[i], keys, &first);
        fb_puts(&b, "}");
    }
    fb_puts(&b, "]}");
    free(live);
    core_free(&o);
    return send_buf(x, 200, &b);
}

static int make_dir(fx *x, const fj_node *body) {
    const fj_node *mode = fj_get(body, "mode");
    int has_stores = fj_get(body, "stores") != NULL;
    if (!mode || mode->t == FJ_NULL) {
        if (has_stores)
            return he_set(&x->e, 400, "invalid_argument", "stores can only be chosen with \"mode\": \"shared\"");
    } else if (mode->t == FJ_STR && !strcmp(mode->str, "shared")) {
        const fj_node *rep = fj_get(body, "replicas");
        long long r;
        if (rep && rep->t != FJ_NULL && (fj_int(rep, &r) || r != 1))
            return he_set(&x->e, 400, "invalid_argument",
                          "a shared directory keeps one copy: leave replicas out or set it to 1");
        return he_set(&x->e, 501, "not_supported", "shared directories are not supported by this server");
    } else if (mode->t == FJ_STR && !strcmp(mode->str, "replicated")) {
        if (has_stores)
            return he_set(&x->e, 400, "invalid_argument", "stores can only be chosen with \"mode\": \"shared\"");
    } else {
        return he_set(&x->e, 400, "invalid_argument", "mode must be \"replicated\" or \"shared\"");
    }
    const char *name = fj_str(body, "name");
    long long replicas;
    if (!name || fj_int(fj_get(body, "replicas"), &replicas))
        return he_set(&x->e, 400, "invalid_argument", "name (string) and replicas (integer) required");
    if (replicas < 1 || replicas > 64) return he_set(&x->e, 400, "invalid_argument", "replicas out of range");
    if (check_arg(&x->e, name, "name")) return -1;
    if (reserved_name(name)) return reserved_error(&x->e);
    char rs[24];
    snprintf(rs, sizeof rs, "%lld", replicas);
    core_out o;
    if (core_run(x, &o, "mkdir", name, rs, NULL)) { core_free(&o); return -1; }
    return send_core(x, 201, &o) ? -2 : 1;
}

static int rename_dir(fx *x, const char *dir, const fj_node *body) {
    const char *name = fj_str(body, "name");
    if (!name || !*name) return he_set(&x->e, 400, "invalid_argument", "name (string) is required");
    if (reserved_name(name)) return reserved_error(&x->e);
    if (strchr(name, '/') || strlen(name) > MAX_NAME)
        return he_set(&x->e, 400, "invalid_argument", "name must be at most 255 bytes without '/'");
    if (check_arg(&x->e, name, "name")) return -1;
    core_out o;
    if (core_run(x, &o, "dir-rename", dir, name, NULL)) { core_free(&o); return -1; }
    return send_core(x, 200, &o) ? -2 : 1;
}

static int browse(fx *x, const char *dir) {
    char p[MAX_PATH_BYTES + 1];
    if (browse_query(&x->e, ok_req_query(x->req), 0, p, sizeof p)) return send_err(x);
    core_out o;
    if (core_run(x, &o, "browse", dir, *p ? p : NULL, NULL)) { core_free(&o); return send_err(x); }
    const fj_node *entries = fj_get(o.root, "entries");
    if (!entries || entries->t != FJ_ARR) {
        core_free(&o);
        he_set(&x->e, 500, "cli_bad_output", "core browse did not return entries");
        return send_err(x);
    }
    static const char *const top[] = {"generation", "latest_unknown", "degraded", "index_verified",
                                      "head_proven", "warnings", NULL};
    static const char *const ekeys[] = {"name", "path", "kind", "size", "sha256", "generation", "modified",
                                        "attrs", NULL};
    fj_buf b = {0};
    int first = 1;
    fb_puts(&b, "{");
    pick(&b, o.root, top, &first);
    fb_puts(&b, first ? "\"dir\":" : ",\"dir\":");
    fb_str(&b, dir, strlen(dir));
    fb_puts(&b, ",\"path\":");
    fb_str(&b, p, strlen(p));
    fb_printf(&b, ",\"guarded_write_limit\":%lld,\"entries\":[", (long long)FILES_MAX_UPLOAD);
    int n = 0;
    for (const fj_node *en = entries->kids; en; en = en->next) {
        const char *kind = fj_str(en, "kind");
        if (en->t != FJ_OBJ || !kind || (strcmp(kind, "file") && strcmp(kind, "folder"))) continue;
        int f2 = 1;
        fb_puts(&b, n++ ? ",{" : "{");
        pick(&b, en, ekeys, &f2);
        fb_puts(&b, "}");
    }
    fb_puts(&b, "]}");
    core_free(&o);
    return send_buf(x, 200, &b);
}

static int capacity(fx *x, const char *dir) {
    if (*ok_req_query(x->req)) {
        he_set(&x->e, 400, "invalid_argument", "capacity takes no query parameters");
        return send_err(x);
    }
    long long reserve, remaining = 0;
    pthread_mutex_lock(&x->a->mu);
    reserve = FILES_DISK_RESERVE + G.reserved;
    if (G.active < FILES_MAX_TRANSFERS) {
        remaining = FILES_MAX_TEMP_BYTES - G.reserved;
        if (remaining < 0) remaining = 0;
    }
    pthread_mutex_unlock(&x->a->mu);
    char rs[24], bs[24], ss[24];
    snprintf(rs, sizeof rs, "%lld", reserve);
    snprintf(bs, sizeof bs, "%lld", remaining);
    snprintf(ss, sizeof ss, "%lld", (long long)FILES_MAX_UPLOAD);
    core_out o;
    if (core_run(x, &o, "capacity", dir, G.up, rs, bs, ss, NULL)) {
        core_free(&o);
        if (!strcmp(x->e.code, "not_found")) he_set(&x->e, 404, "dir_not_found", "directory not found");
        else if (!strcmp(x->e.code, "unknown_command"))
            he_set(&x->e, 501, "not_supported", "capacity is not supported by this core");
        else he_set(&x->e, x->e.status, "capacity_unavailable", "could not query directory capacity");
        return send_err(x);
    }
    static const char *const keys[] = {"total_bytes", "free_bytes", "available_bytes",
                                       "total_files", "free_files", "available_files"};
    long long v[6];
    for (int i = 0; i < 6; i++)
        if (fj_int(fj_get(o.root, keys[i]), &v[i]) || v[i] < 0) {
            core_free(&o);
            he_set(&x->e, 500, "cli_bad_output", "invalid core capacity counters");
            return send_err(x);
        }
    core_free(&o);
    if (!(v[2] <= v[1] && v[1] <= v[0] && v[5] <= v[4] && v[4] <= v[3])) {
        he_set(&x->e, 500, "cli_bad_output", "invalid core capacity counters");
        return send_err(x);
    }
    fj_buf b = {0};
    fb_puts(&b, "{");
    for (int i = 0; i < 6; i++) fb_printf(&b, "%s\"%s\":%lld", i ? "," : "", keys[i], v[i]);
    fb_puts(&b, "}");
    return send_buf(x, 200, &b);
}

/* Body routes. Return 1 when the reply is sent, -1 when x->e holds the error, -2 on an internal
 * failure of a reply setter. */
static int folders(fx *x, const char *dir, const fj_node *body) {
    char p[MAX_PATH_BYTES + 1], np[MAX_PATH_BYTES + 1];
    core_out o;
    if (is_method(x, "PATCH")) {
        if (clean_path(&x->e, fj_get(body, "path"), "path", 0, p) ||
            clean_path(&x->e, fj_get(body, "new_path"), "new_path", 0, np))
            return -1;
        if (!strcmp(p, np)) return he_set(&x->e, 400, "invalid_argument", "path and new_path are the same");
        if (core_run(x, &o, "folder-rename", dir, p, np, NULL)) { core_free(&o); return -1; }
        return send_core(x, 200, &o) ? -2 : 1;
    }
    if (clean_path(&x->e, fj_get(body, "path"), "path", 0, p)) return -1;
    if (is_method(x, "POST")) {
        const fj_node *at = fj_get(body, "attrs");
        if (at && (at->t != FJ_STR || valid_attrs(&x->e, at->str)))
            return he_set(&x->e, 400, "invalid_argument", "invalid attributes");
        if (core_run(x, &o, "folder-create", dir, p, at ? at->str : NULL, NULL)) { core_free(&o); return -1; }
        return send_core(x, 201, &o) ? -2 : 1;
    }
    if (core_run(x, &o, "folder-delete", dir, p, NULL)) { core_free(&o); return -1; }
    return send_core(x, 200, &o) ? -2 : 1;
}

static int path_op(fx *x, const char *cmd, const char *dir, const fj_node *body, int two) {
    char p[MAX_PATH_BYTES + 1], np[MAX_PATH_BYTES + 1];
    if (clean_path(&x->e, fj_get(body, "path"), "path", 0, p)) return -1;
    if (two && clean_path(&x->e, fj_get(body, "new_path"), "new_path", 0, np)) return -1;
    core_out o;
    if (core_run(x, &o, cmd, dir, p, two ? np : NULL, NULL)) { core_free(&o); return -1; }
    return send_core(x, 200, &o) ? -2 : 1;
}

/* readAttrsRequest + runSetAttrs of files.go. */
static int set_attrs(fx *x, const char *dir, const fj_node *body) {
    static const char *const allowed[] = {"path", "kind", "attrs", "generation", "size", NULL};
    for (const fj_node *k = body->kids; k; k = k->next) {
        int ok = 0;
        for (int i = 0; allowed[i]; i++) ok |= !strcmp(k->key, allowed[i]);
        if (!ok) return he_set(&x->e, 400, "invalid_argument", "unknown SETATTR fields");
    }
    char p[MAX_PATH_BYTES + 1], gen[24] = "", attrs[64] = "";
    if (clean_path(&x->e, fj_get(body, "path"), "path", 0, p)) return -1;
    const char *kind = fj_str(body, "kind");
    if (!kind) kind = "";
    const fj_node *at = fj_get(body, "attrs");
    if (at) {
        if (at->t != FJ_STR || valid_attrs(&x->e, at->str))
            return he_set(&x->e, 400, "invalid_argument", "invalid attributes");
        snprintf(attrs, sizeof attrs, "%s", at->str);
    }
    const fj_node *sz = fj_get(body, "size");
    long long size = 0;
    if (sz && (fj_int(sz, &size) || size < 0 || strcmp(kind, "file")))
        return he_set(&x->e, 400, "invalid_argument", "invalid SETATTR request");
    const fj_node *g = fj_get(body, "generation");
    if (g) {
        long long gv;
        if (fj_int(g, &gv) || gv <= 0) return he_set(&x->e, 400, "invalid_argument", "invalid SETATTR request");
        snprintf(gen, sizeof gen, "%lld", gv);
    }
    if ((strcmp(kind, "file") && strcmp(kind, "folder")) || (!*attrs && !sz))
        return he_set(&x->e, 400, "invalid_argument", "invalid SETATTR request");
    core_out o;
    if (!sz) {
        if (core_run(x, &o, "setattrs", dir, p, kind, attrs, gen, NULL)) { core_free(&o); return -1; }
        return send_core(x, 200, &o) ? -2 : 1;
    }
    if (size > FILES_MAX_UPLOAD)
        return he_set(&x->e, 413, "too_large", "PATCH size limit is %lld bytes", (long long)FILES_MAX_UPLOAD);
    if (budget(x, size, 1)) return -1;
    char ss[24], cs[24];
    snprintf(ss, sizeof ss, "%lld", size);
    snprintf(cs, sizeof cs, "%lld", (long long)FILES_MAX_UPLOAD);
    int rc = core_run(x, &o, "setattrs", dir, p, kind, attrs, gen, ss, cs, G.up, NULL);
    budget_release(x, size);
    if (rc) { core_free(&o); return -1; }
    return send_core(x, 200, &o) ? -2 : 1;
}

/* ---------------- uploads ---------------- */

typedef struct {
    long long length, reserve, number, generation;
    const char *command;
    int has_number, has_gen;
    char key[512], digest[512], attrs[512];
} upload_plan;

/* precheckUpload of files.go. */
static int precheck_upload(fx *x, const char *dir, upload_plan *pl) {
    memset(pl, 0, sizeof *pl);
    herr *e = &x->e;
    char v[64];
    int has_cl = hdr(x, "Content-Length", v, sizeof v) == OK_PARAM_OK;
    long long n = has_cl ? strtoll(v, NULL, 10) : 0;
    const long long limit = FILES_MAX_UPLOAD;
    char cond[512], offset[512], sizeh[512], guarded[512];
    int has_key, has_digest, has_cond, has_offset, has_size, has_attrs, has_guarded;
    if (one_header(x, "Idempotency-Key", pl->key, sizeof pl->key, &has_key) ||
        one_header(x, "X-Content-SHA256", pl->digest, sizeof pl->digest, &has_digest) ||
        one_header(x, "If-None-Match", cond, sizeof cond, &has_cond) ||
        one_header(x, "X-OKDisk-Offset", offset, sizeof offset, &has_offset) ||
        one_header(x, "X-OKDisk-Size", sizeh, sizeof sizeh, &has_size) ||
        one_header(x, "X-OKDisk-Attrs", pl->attrs, sizeof pl->attrs, &has_attrs))
        return -1;
    if (has_attrs) {
        if (valid_attrs(e, pl->attrs)) return -1;
        if (!is_method(x, "PUT") || !has_cond || strcmp(cond, "*") || has_key)
            return he_set(e, 400, "invalid_argument", "attributes require a conditional create without verifier");
    } else {
        pl->attrs[0] = 0;
    }
    if (one_header(x, "X-OKDisk-Offset-If-Generation", guarded, sizeof guarded, &has_guarded)) return -1;
    if (has_guarded) {
        char *colon = strchr(guarded, ':');
        int match = colon && colon > guarded && strspn(guarded, "0123456789") == (size_t)(colon - guarded) &&
                    all_digits(colon + 1) && strlen(colon + 1) <= 19;
        if (!is_method(x, "PATCH") || has_offset || has_size || !match)
            return he_set(e, 400, "invalid_argument", "expected exclusive offset:generation PATCH header");
        *colon = 0;
        snprintf(offset, sizeof offset, "%s", guarded);
        has_offset = 1;
        errno = 0;
        long long g = strtoll(colon + 1, NULL, 10);
        if (errno || g <= 0 || g >= I63) return he_set(e, 400, "invalid_argument", "invalid PATCH generation");
        pl->generation = g;
        pl->has_gen = 1;
    }
    long long scratch = 0;
    if (is_method(x, "PUT")) {
        if (has_offset || has_size)
            return he_set(e, 400, "invalid_argument", "offset and size headers require PATCH");
        if (has_cond && strcmp(cond, "*"))
            return he_set(e, 400, "invalid_argument", "only If-None-Match: * is supported for PUT");
        pl->command = has_attrs ? "create-with-attrs" : has_cond ? "put-if-absent" : "put";
    } else {
        if (has_cond || has_key)
            return he_set(e, 400, "invalid_argument", "PATCH does not accept If-None-Match or Idempotency-Key");
        if (has_offset == has_size)
            return he_set(e, 400, "invalid_argument", "PATCH requires exactly one offset or size header");
        const char *digits = has_size ? sizeh : offset;
        if (!all_digits(digits))
            return he_set(e, 400, "invalid_argument", "offset and size must be decimal byte counts");
        pl->number = bounded_decimal(digits, limit + 1);
        pl->has_number = 1;
        if (pl->number > limit) return he_set(e, 413, "too_large", "PATCH size limit is %lld bytes", limit);
        if (has_size) {
            if (has_cl && n > 0) return he_set(e, 400, "unexpected_body", "size PATCH requires an empty body");
            pl->command = "resize";
            has_cl = 1;
            n = 0;
            scratch = pl->number;
        } else {
            pl->command = pl->has_gen ? "write-at-if-generation" : "write-at";
            if (has_cl && n > 0) scratch = limit;
            if (has_cl && n > limit - pl->number)
                return he_set(e, 413, "too_large", "write end exceeds the %lld-byte limit", limit);
        }
    }
    if (!has_cl) return he_set(e, 411, "length_required", "length_required");
    if (n > limit) return he_set(e, 413, "too_large", "upload limit is %lld bytes", limit);
    if (has_key) {
        size_t kl = strlen(pl->key);
        int ok = kl >= 1 && kl <= 128 && isalnum((unsigned char)pl->key[0]);
        for (size_t i = 1; ok && i < kl; i++)
            ok = isalnum((unsigned char)pl->key[i]) || strchr("._:-", pl->key[i]);
        if (!ok) return he_set(e, 400, "invalid_argument", "invalid Idempotency-Key");
    } else {
        pl->key[0] = 0;
    }
    if (has_digest) {
        for (char *c = pl->digest; *c; c++) *c = (char)tolower((unsigned char)*c);
        if (strlen(pl->digest) != 64 || strspn(pl->digest, "0123456789abcdef") != 64)
            return he_set(e, 400, "invalid_argument", "X-Content-SHA256 must be 64 hex chars");
    } else {
        pl->digest[0] = 0;
    }
    pl->length = n;
    pl->reserve = n + scratch;
    if (budget(x, pl->reserve, 0)) return -1;
    core_out o;
    if (core_run(x, &o, "preflight", dir, NULL)) {
        int skip = !strcmp(x->e.code, "unknown_command");
        core_free(&o);
        if (!skip) return -1;
    }
    core_free(&o);
    return 0;
}

static int write_all(int fd, const char *p, size_t n) {
    while (n) {
        ssize_t w = write(fd, p, n);
        if (w < 0 && errno == EINTR) continue;
        if (w <= 0) return -1;
        p += w;
        n -= (size_t)w;
    }
    return 0;
}

static int stage_error(herr *e, int er) {
    if (er == ENOSPC || er == EDQUOT)
        return he_set(e, 507, "no_space", "could not stage request body: local storage is full");
    return he_set(e, 500, "io_error", "could not stage request body");
}

/* Copy the request body into tmp (open, empty) while hashing it; fsync. */
static int stage_body(fx *x, int tfd, long long length, char got[65]) {
    int bfd = ok_req_body_fd(x->req);
    if ((long long)ok_req_body_size(x->req) != length || (length > 0 && bfd < 0))
        return he_set(&x->e, 400, "incomplete_body", "connection closed before full body");
    size_t bufsz = length < CHUNK ? (size_t)(length > 0 ? length : 1) : CHUNK;
    char *buf = malloc(bufsz);
    if (!buf) return he_set(&x->e, 500, "internal_error", "out of memory");
    file_sha sh;
    file_sha_init(&sh);
    long long off = 0;
    int rc = 0;
    while (off < length) {
        size_t want = length - off < (long long)bufsz ? (size_t)(length - off) : bufsz;
        ssize_t r = pread(bfd, buf, want, (off_t)off);
        if (r < 0 && errno == EINTR) continue;
        if (r <= 0) { rc = he_set(&x->e, 400, "incomplete_body", "connection closed before full body"); break; }
        if (write_all(tfd, buf, (size_t)r)) { rc = stage_error(&x->e, errno); break; }
        file_sha_update(&sh, buf, (size_t)r);
        off += r;
    }
    free(buf);
    if (!rc && fsync(tfd) != 0) rc = stage_error(&x->e, errno);
    if (!rc) file_sha_hex(&sh, got);
    return rc;
}

static int upload(fx *x, const char *dir, const char *fpath) {
    upload_plan pl;
    if (precheck_upload(x, dir, &pl)) return send_err(x);
    if (budget(x, pl.reserve, 1)) return send_err(x);
    char tmp[PATH_MAX] = "", got[65] = EMPTY_SHA;
    int rc = -1;
    core_out o = {0};
    if (strcmp(pl.command, "resize")) {
        snprintf(tmp, sizeof tmp, "%s/up-XXXXXX", G.up);
        int tfd = mkstemp(tmp);
        if (tfd < 0) {
            stage_error(&x->e, errno);
            tmp[0] = 0;
            goto out;
        }
        int srv = stage_body(x, tfd, pl.length, got);
        close(tfd);
        if (srv) goto out;
    }
    if (pl.digest[0] && strcmp(got, pl.digest)) {
        he_set(&x->e, 400, "digest_mismatch", "body does not match X-Content-SHA256");
        goto out;
    }
    if (pl.has_number) {
        char num[24], cap[24], gen[24];
        snprintf(num, sizeof num, "%lld", pl.number);
        snprintf(cap, sizeof cap, "%lld", (long long)FILES_MAX_UPLOAD);
        snprintf(gen, sizeof gen, "%lld", pl.generation);
        if (core_run(x, &o, pl.command, dir, fpath, num, cap, G.up, tmp[0] ? tmp : NULL,
                     pl.has_gen ? gen : NULL, NULL))
            goto out;
        rc = send_core(x, 200, &o) ? -2 : 0;
        goto out;
    }
    const char *extra1 = pl.attrs[0] ? pl.attrs : pl.key[0] ? pl.key : NULL;
    const char *extra2 = pl.attrs[0] && pl.key[0] ? pl.key : NULL;
    if (core_run(x, &o, pl.command, dir, fpath, tmp, extra1, extra2, NULL)) goto out;
    const fj_node *rep = fj_get(o.root, "replayed");
    int replayed = rep && rep->t == FJ_BOOL && rep->b;
    if (strcmp(pl.command, "put-if-absent") || !replayed) {
        const char *sha = fj_str(o.root, "sha256");
        long long sz;
        if (sha && strcasecmp(sha, got)) {
            he_set(&x->e, 500, "verification_failed", "core stored different content");
            goto out;
        }
        if (!fj_int(fj_get(o.root, "size"), &sz) && sz != pl.length) {
            he_set(&x->e, 500, "verification_failed", "core stored a different size");
            goto out;
        }
    }
    rc = send_core(x, replayed ? 200 : 201, &o) ? -2 : 0;
out:
    core_free(&o);
    if (tmp[0]) unlink(tmp);
    budget_release(x, pl.reserve);
    if (rc == 0) return 0;
    if (rc == -2) return -1;
    return send_err(x);
}

/* ---------------- downloads ---------------- */

/* Would okdiskd answer this request with a 206 (one satisfiable bytes range, If-Range absent or
 * the strong ETag of the file)? Only decides the X-OKDisk-Range-Verification header; the host
 * applies the range itself. */
static int wants_range(fx *x, long long size, const char *sha) {
    char r[256], ir[256];
    if (hdr(x, "Range", r, sizeof r) != OK_PARAM_OK) return 0;
    int irr = hdr(x, "If-Range", ir, sizeof ir);
    if (irr == OK_PARAM_OK) {
        char etag[70];
        snprintf(etag, sizeof etag, "\"%s\"", sha);
        if (strcmp(ir, etag)) return 0;
    } else if (irr != OK_PARAM_MISSING) {
        return 0;
    }
    char *eq = strchr(r, '=');
    if (!eq || (size_t)(eq - r) != 5 || strncasecmp(r, "bytes", 5) || strchr(eq, ',')) return 0;
    char *spec = eq + 1, *dash = strchr(spec, '-');
    if (!dash || size <= 0) return 0;
    *dash = 0;
    const char *first = spec, *last = dash + 1;
    if ((*first && !all_digits(first)) || (*last && !all_digits(last)) || (!*first && !*last)) return 0;
    if (!*first) return bounded_decimal(last, size) > 0;
    long long start = bounded_decimal(first, size), end = size - 1;
    if (*last && bounded_decimal(last, size) < end) end = bounded_decimal(last, size);
    return start <= end;
}

static void remove_work(const char *work) {
    if (!work[0]) return;
    if (rmdir(work) == 0) return;
    int dfd = open(work, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (dfd >= 0) {
        clear_dir(dfd, 0);
        close(dfd);
    }
    rmdir(work);
}

static int download(fx *x, const char *dir, const char *fpath) {
    const long long cap = FILES_MAX_UPLOAD;
    if (budget(x, cap, 1)) return send_err(x);
    char work[PATH_MAX], out[PATH_MAX + 8], caps[24];
    snprintf(work, sizeof work, "%s/dl-XXXXXX", G.dl);
    snprintf(caps, sizeof caps, "%lld", cap);
    core_out o = {0};
    int fd = -1, rc = -1;
    if (!mkdtemp(work)) {
        work[0] = 0;
        he_set(&x->e, 500, "io_error", "could not create download staging dir");
        goto out;
    }
    snprintf(out, sizeof out, "%s/out", work);
    /* The core checks the catalog size against the cap before it writes a byte. A range from 0 is
     * the whole object; an empty object has no range ("full"): then the plain verified get. */
    int full = 0;
    if (core_run(x, &o, "get-range", dir, fpath, out, "0", "", "", caps, NULL)) {
        if (strcmp(x->e.code, "unknown_command")) goto out;
        full = 1;
    } else {
        const char *rs = fj_str(o.root, "range_status");
        full = rs && !strcmp(rs, "full");
    }
    if (full) {
        core_free(&o);
        unlink(out);
        if (core_run(x, &o, "get", dir, fpath, out, NULL)) goto out;
    }
    const char *sha = fj_str(o.root, "sha256");
    long long want = -1;
    int has_size = !fj_int(fj_get(o.root, "size"), &want);
    fd = open(out, O_RDONLY | O_NOFOLLOW | O_CLOEXEC);
    struct stat st;
    if (fd < 0) { he_set(&x->e, 500, "verification_failed", "core produced no output file"); goto out; }
    if (fstat(fd, &st) || !S_ISREG(st.st_mode)) {
        he_set(&x->e, 500, "verification_failed", "output is not a regular file");
        goto out;
    }
    char wantsha[65];
    if (!sha || strlen(sha) != 64) { he_set(&x->e, 500, "verification_failed", "core did not report a sha256"); goto out; }
    for (int i = 0; i < 65; i++) wantsha[i] = (char)tolower((unsigned char)sha[i]);
    if (strspn(wantsha, "0123456789abcdef") != 64) {
        he_set(&x->e, 500, "verification_failed", "core did not report a sha256");
        goto out;
    }
    if (st.st_size > cap) { he_set(&x->e, 507, "staging_limit", "output exceeds the staging limit"); goto out; }
    if (has_size && st.st_size != want) { he_set(&x->e, 500, "verification_failed", "size mismatch"); goto out; }
    {
        char *buf = malloc(CHUNK);
        if (!buf) { he_set(&x->e, 500, "internal_error", "out of memory"); goto out; }
        file_sha sh;
        file_sha_init(&sh);
        long long off = 0;
        for (;;) {
            ssize_t r = pread(fd, buf, CHUNK, (off_t)off);
            if (r < 0 && errno == EINTR) continue;
            if (r < 0) { off = -1; break; }
            if (!r) break;
            file_sha_update(&sh, buf, (size_t)r);
            off += r;
        }
        free(buf);
        char gotsha[65];
        file_sha_hex(&sh, gotsha);
        if (off != st.st_size) { he_set(&x->e, 500, "verification_failed", "read staged file failed"); goto out; }
        if (strcmp(gotsha, wantsha)) { he_set(&x->e, 500, "verification_failed", "sha256 mismatch"); goto out; }
    }
    if (ok_res_file(x->res, x->req, fd, "application/octet-stream")) {
        rc = -2;
        goto out;
    }
    rc = 0;
    if (ok_res_header(x->res, "X-Content-SHA256", wantsha)) rc = -2;
    const fj_node *gen = fj_get(o.root, "generation");
    if (gen && gen->t == FJ_NUM && gen->rawlen < 32) {
        char gs[32];
        memcpy(gs, gen->raw, gen->rawlen);
        gs[gen->rawlen] = 0;
        if (ok_res_header(x->res, "X-OKDisk-Generation", gs)) rc = -2;
    }
    /* best effort past this point: the host keeps a few X- lines per reply */
    if (fj_bool_true(o.root, "degraded")) (void)ok_res_header(x->res, "X-OKDisk-Degraded", "1");
    if (fj_bool_true(o.root, "latest_unknown")) (void)ok_res_header(x->res, "X-OKDisk-Latest-Unknown", "1");
    if (wants_range(x, (long long)st.st_size, wantsha))
        (void)ok_res_header(x->res, "X-OKDisk-Range-Verification", "whole-sha256");
out:
    if (fd >= 0) close(fd);
    core_free(&o);
    if (work[0]) {
        unlink(out);
        remove_work(work);
    }
    budget_release(x, cap);
    if (rc == 0) return 0;
    if (rc == -2) return -1;
    return send_err(x);
}

/* ---------------- file and directory dispatch ---------------- */

static int files_dispatch(fx *x, const route *rt) {
    if (staging_ready(x)) return send_err(x);
    const char *dir = rt->dir;
    core_out o;
    switch (rt->kind) {
    case RK_HEALTH:
        return app_json(x->res, 200, "{\"ok\":true}") ? -1 : 0;
    case RK_DIRS:
        if (is_method(x, "GET")) return list_dirs(x);
        break;
    case RK_BROWSE:
        return browse(x, dir);
    case RK_CAPACITY:
        return capacity(x, dir);
    case RK_TRANSFER:
        he_set(&x->e, 501, "not_supported", "moving or copying between directories is not supported by this server");
        return send_err(x);
    case RK_LIST:
        if (core_run(x, &o, "list", dir, NULL)) { core_free(&o); return send_err(x); }
        return send_core(x, 200, &o);
    case RK_DIR:
        if (is_method(x, "DELETE")) {
            if (core_run(x, &o, "dir-delete", dir, NULL)) { core_free(&o); return send_err(x); }
            return send_core(x, 200, &o);
        }
        break;
    case RK_FILE:
        if (is_method(x, "PUT") || is_method(x, "PATCH")) return upload(x, dir, rt->path);
        if (is_method(x, "GET") || is_method(x, "HEAD")) return download(x, dir, rt->path);
        if (core_run(x, &o, "delete", dir, rt->path, NULL)) { core_free(&o); return send_err(x); }
        return send_core(x, 200, &o);
    }
    /* the routes with a JSON body */
    fj_node *body;
    char *text;
    if (json_body(x, &body, &text)) return send_err(x);
    int rc;
    switch (rt->kind) {
    case RK_DIRS: rc = make_dir(x, body); break;
    case RK_DIR: rc = rename_dir(x, dir, body); break;
    case RK_FOLDERS: rc = folders(x, dir, body); break;
    case RK_RMDIR: rc = path_op(x, "rmdir", dir, body, 0); break;
    case RK_MOVE: rc = path_op(x, "move", dir, body, 1); break;
    case RK_ATTRS: rc = set_attrs(x, dir, body); break;
    default: rc = he_set(&x->e, 500, "internal_error", "unrouted request"); break;
    }
    fj_free(body);
    free(text);
    if (rc == 1) return 0;
    if (rc == -2) return -1;
    return send_err(x);
}

/* ---------------- bin ---------------- */

static int bin_list(fx *x) {
    core_out o;
    if (core_run(x, &o, "trash-list", NULL)) { core_free(&o); return send_err(x); }
    const fj_node *items = fj_get(o.root, "items");
    if (!items || items->t != FJ_ARR) {
        core_free(&o);
        he_set(&x->e, 500, "cli_bad_output", "core trash-list did not return items");
        return send_err(x);
    }
    fj_buf b = {0};
    fb_puts(&b, "{\"items\":[");
    int n = 0;
    for (const fj_node *it = items->kids; it; it = it->next) {
        if (it->t != FJ_OBJ) continue;
        fb_puts(&b, n++ ? "," : "");
        const char *dn = fj_str(it, "dir_name");
        if (dn && reserved_name(dn) && it->rawlen >= 2) {
            /* a member directory no registry claims (okdiskd's zero-pool registry case) */
            fb_put(&b, it->raw, it->rawlen - 1);
            fb_puts(&b, it->n ? ",\"pool_member_unregistered\":true}" : "\"pool_member_unregistered\":true}");
        } else {
            fb_raw(&b, it);
        }
    }
    fb_puts(&b, "]}");
    core_free(&o);
    return send_buf(x, 200, &b);
}

static int bin_browse(fx *x, const char *id) {
    if (!is_hex32(id)) {
        he_set(&x->e, 400, "invalid_argument", "invalid bin item id");
        return send_err(x);
    }
    char p[2 * MAX_PATH_BYTES + 2];
    if (browse_query(&x->e, ok_req_query(x->req), 1, p, sizeof p)) return send_err(x);
    core_out o;
    if (core_run(x, &o, "trash-browse", id, *p ? p : NULL, NULL)) { core_free(&o); return send_err(x); }
    const fj_node *entries = fj_get(o.root, "entries");
    if (!entries || entries->t != FJ_ARR) {
        core_free(&o);
        he_set(&x->e, 500, "cli_bad_output", "core trash-browse did not return entries");
        return send_err(x);
    }
    return send_core(x, 200, &o);
}

static int bin_mutation(fx *x, const char *op) {
    fj_node *body;
    char *text;
    if (json_body(x, &body, &text)) return send_err(x);
    int rc = -1;
    char item[160] = "";
    if (strcmp(op, "restore") && !fj_bool_true(body, "confirm")) {
        he_set(&x->e, 400, "confirmation_required", "set confirm: true to permanently delete bin items");
        goto out;
    }
    if (!strcmp(op, "empty") && fj_get(body, "id")) {
        he_set(&x->e, 400, "invalid_argument", "use /admin/bin/purge to permanently delete a single item");
        goto out;
    }
    if (strcmp(op, "empty")) {
        const char *id = fj_str(body, "id");
        if (!id || !*id) { he_set(&x->e, 400, "invalid_argument", "id is required"); goto out; }
        size_t l = strlen(id);
        int ok = l <= 128 && isalnum((unsigned char)id[0]);
        for (size_t i = 1; ok && i < l; i++) ok = isalnum((unsigned char)id[i]) || strchr("._:-", id[i]);
        if (!ok) { he_set(&x->e, 400, "invalid_argument", "invalid bin item id"); goto out; }
        snprintf(item, sizeof item, "%s", id);
        const fj_node *name = fj_get(body, "name");
        if (!strcmp(op, "restore") && name && name->t != FJ_NULL && (name->t != FJ_STR || !name->slen)) {
            he_set(&x->e, 400, "invalid_argument", "name must be a non-empty string");
            goto out;
        }
    }
    char cmd[32];
    snprintf(cmd, sizeof cmd, "trash-%s", op);
    core_out o;
    if (core_run(x, &o, cmd, item[0] ? item : NULL, NULL)) { core_free(&o); goto out; }
    rc = send_core(x, 200, &o) ? -2 : 0;
out:
    fj_free(body);
    free(text);
    if (rc == 0) return 0;
    if (rc == -2) return -1;
    return send_err(x);
}

static int bin_dispatch(fx *x, const char *p) {
    const char *rest = p + strlen("/admin/bin");
    int list = !*rest || !strcmp(rest, "/");
    const char *op = NULL;
    if (!strcmp(rest, "/restore")) op = "restore";
    else if (!strcmp(rest, "/purge")) op = "purge";
    else if (!strcmp(rest, "/empty")) op = "empty";
    char id[128] = "";
    if (!list && !op) {
        const char *s = rest + 1, *slash = strchr(s, '/');
        if (!slash || strcmp(slash, "/browse") || slash == s || (size_t)(slash - s) >= sizeof id) {
            he_set(&x->e, 404, "not_found", "not_found");
            return send_err(x);
        }
        memcpy(id, s, (size_t)(slash - s));
        id[slash - s] = 0;
    }
    const char *want = op ? "POST" : "GET";
    if (!is_method(x, want)) {
        he_set(&x->e, 405, "method_not_allowed", "method_not_allowed");
        return send_err(x);
    }
    if (staging_ready(x)) return send_err(x);
    if (list) return bin_list(x);
    if (op) return bin_mutation(x, op);
    return bin_browse(x, id);
}

/* ---------------- entry point ---------------- */

int files_handle(app *a, const ok_request *req, ok_response *res) {
    const char *p = ok_req_path(req);
    int area;
    if (!strncmp(p, "/v1/", 4)) area = AREA_USER;
    else if (!strncmp(p, "/admin/files/", 13)) area = AREA_ADMIN_FILES;
    else if (!strcmp(p, "/admin/bin") || !strncmp(p, "/admin/bin/", 11)) area = AREA_BIN;
    else return 1;
    fx x = {.a = a, .req = req, .res = res, .method = ok_req_method(req), .area = area};
    if (!x.method) x.method = "";
    int rc;
    if (is_method(&x, "OPTIONS")) {
        he_set(&x.e, 405, "method_not_allowed", "OPTIONS is not allowed");
        rc = send_err(&x);
        goto done;
    }
    const char *rel = area == AREA_ADMIN_FILES ? p + strlen("/admin/files") : p;
    route rt;
    int found = 0;
    herr route_err = {0};
    if (area != AREA_BIN && !strncmp(rel, "/v1/", 4)) found = resolve(&route_err, rel, &rt);
    int body_allowed;
    if (is_method(&x, "DELETE")) body_allowed = found == 1 && rt.kind == RK_FOLDERS;
    else body_allowed = !is_method(&x, "GET") && !is_method(&x, "HEAD");
    if (framing(&x, body_allowed) || (area == AREA_USER && user_gate(&x))) {
        rc = send_err(&x);
        goto done;
    }
    if (area == AREA_BIN) {
        rc = bin_dispatch(&x, p);
        goto done;
    }
    if (found < 0) {
        x.e = route_err;
        memset(&route_err, 0, sizeof route_err);
        rc = send_err(&x);
        goto done;
    }
    if (!found) {
        he_set(&x.e, 404, "not_found", "not_found");
        rc = send_err(&x);
        goto done;
    }
    if (!method_allowed(rt.kind, x.method)) {
        he_set(&x.e, 405, "method_not_allowed", "%s is not allowed here", x.method);
        rc = send_err(&x);
        goto done;
    }
    rc = files_dispatch(&x, &rt);
done:
    fb_free(&route_err.extra);
    fb_free(&x.e.extra);
    return rc;
}
