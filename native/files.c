/* files.c - OKDisk file routes on the OkCore host.
 *
 *   /v1/...              client routes of the user listener (with the user listener's browser
 *                        and Host guards, linux/server/userapi.go)
 *   /admin/files/v1/...  the admin mirror of the same routes (admin guards: the host)
 *
 * A port of linux/server/files.go and the file routes of admin.go (contract:
 * linux/server/API.md) onto the C core's in-process API, okd_execute() from okdisk.h: every core
 * command runs in this process against APP->state, never through a shell or the CLI. Uploads are
 * staged under RUN/files/uploads, hashed while staged and committed by the core atomically;
 * downloads are staged whole under RUN/files/downloads with the size cap enforced by the core
 * before it writes, re-hashed against the core's digest and handed to the host (which serves
 * Range). RUN is APP->run_tmp, this process's own mkdtemp directory: nothing in it predates the
 * run, and the module only ever unlinks files it created there. The module refuses to touch
 * anything unless APP->root carries the pilot fixture marker and APP->state is APP->root/state.
 *
 * Guards: /admin/files/... needs X-OKDisk-Admin: 1 (main.c, re-checked here; unlike Go, also for
 * file downloads). /v1/... gets the user listener's Host/Origin/Sec-Fetch-Site gate, and its
 * mutations need the fixture write opt-in (app_writes_enabled, as /dav): 403 writes_disabled
 * otherwise. Every mutating core command runs under APP->data_mu, the lock dav.c holds across its
 * check-then-act sequences, so a DAV conditional DELETE can never interleave with a write here.
 * /admin/bin is admin.c's (CLI, with the catalog confinement check).
 *
 * Shared directories are pool.c's (main.c calls pool_handle first; it answers GET /v1/dirs, pool
 * creation and every pool or member id, so a member never reaches this file). Standard headers:
 * Allow on 405, Retry-After: 30 on 503 (Go noRetryCodes excepted), ETag and Content-Disposition
 * on downloads after the X- lines while the host's 4-line budget lasts.
 * POST .../transfer moves or copies between two top-level directories (see "transfers" below);
 * when an end is a live shared directory the run is pool_transfer.c's (pool.c leaves the route
 * here). HEAD of a file is 405 (Go's routeMethods).
 * Not covered (see native/tests/files.sh for what is): create without the pool module answers
 * 501, the per-command CLI timeout, and the "before the body is read" order of the upload checks
 * (the host has received the body before a handler runs). */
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

#define MAX_JSON_BODY (64 * 1024)
#define MAX_PATH_BYTES 1024
#define MAX_SEGMENT 255
#define MAX_NAME 255
#define CHUNK (1024 * 1024)
#define I63 LLONG_MAX
#define MAX_ATTR_TIME 4294967296000000000LL /* 2^32 seconds in nanoseconds */
#define RESERVED_PREFIX ".okdisk-pool/"
#define FIXTURE_MARKER ".okdisk-insights-pilot"
#define STAGING_DIR "files"
#define EMPTY_SHA "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

/* ---------------- errors ---------------- */

typedef struct {
    int status;
    char code[48];
    char msg[512];
    fj_buf extra; /* ,"key":value pairs copied from a core error */
    const char *allow; /* 405: the route's methods, sent as Allow */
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

enum { AREA_USER = 1, AREA_ADMIN_FILES };

typedef struct {
    app *a;
    const ok_request *req;
    ok_response *res;
    const char *method;
    int area;
    herr e;
} fx;

static int is_method(const fx *x, const char *m) { return !strcmp(x->method, m); }

/* Standard headers of an error reply (Go WriteHTTPError's headers): Allow on a 405 with known
 * route methods, Retry-After: 30 on a 503 unless the code is one of Go's noRetryCodes. */
static int err_headers(fx *x) {
    if (x->e.status == 405 && x->e.allow && ok_res_header(x->res, "Allow", x->e.allow)) return -1;
    if (x->e.status == 503 && strcmp(x->e.code, "read_only") && strcmp(x->e.code, "not_initialized") &&
        strcmp(x->e.code, "staging_unenforceable") && ok_res_header(x->res, "Retry-After", "30"))
        return -1;
    return 0;
}

static int send_err(fx *x) {
    if (!x->e.extra.len)
        return app_error(x->res, x->e.status, x->e.code, x->e.msg) || err_headers(x) ? -1 : 0;
    fj_buf b = {0};
    fb_puts(&b, "{\"error\":");
    fb_str(&b, x->e.code, strlen(x->e.code));
    fb_puts(&b, ",\"message\":");
    fb_str(&b, x->e.msg, strlen(x->e.msg));
    fb_put(&b, x->e.extra.p, x->e.extra.len);
    fb_puts(&b, "}");
    const char *s = fb_cstr(&b);
    int rc = s && !app_json(x->res, x->e.status, s) && !err_headers(x) ? 0 : -1;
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

/* Remove what is inside dfd (files, and directories up to depth levels down). Never follows links.
 * Only used on a work directory this process just created with mkdtemp. */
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

/* Called with a->mu held. RUN/files and its two subdirectories are created here, once, inside
 * this process's own mkdtemp directory; nothing found there is ever cleared. */
static int staging_init_locked(app *a) {
    if (G.ready) return 0;
    const char *root = a->root, *state = a->state, *run = a->run_tmp;
    if (a->existing) {
        /* An existing okdiskd service directory (EXISTING.md): no pilot marker; main.c re-checks
         * the layout before every request and RUN is this process's mkdtemp below DIR/tmp. */
        if (!state || state[0] != '/' || !run || run[0] != '/' || strlen(run) > PATH_MAX - 192) return -1;
    } else {
        size_t rl = root ? strlen(root) : 0;
        if (!rl || root[0] != '/' || rl > PATH_MAX - 192 || !state || strncmp(state, root, rl) ||
            strcmp(state + rl, "/state") || !run || strncmp(run, root, rl) || run[rl] != '/' ||
            strlen(run) > PATH_MAX - 192)
            return -1;
        char marker[PATH_MAX];
        snprintf(marker, sizeof marker, "%s/%s", root, FIXTURE_MARKER);
        int mfd = open(marker, O_RDONLY | O_NOFOLLOW | O_CLOEXEC);
        if (mfd < 0) return -1;
        struct stat st;
        int bad = fstat(mfd, &st) != 0 || !S_ISREG(st.st_mode);
        close(mfd);
        if (bad) return -1;
    }
    snprintf(G.tmp, sizeof G.tmp, "%s/%s", run, STAGING_DIR);
    snprintf(G.up, sizeof G.up, "%s/uploads", G.tmp);
    snprintf(G.dl, sizeof G.dl, "%s/downloads", G.tmp);
    if (private_dir(G.tmp) || private_dir(G.up) || private_dir(G.dl)) return -1;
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
static int budget_check_locked(app *a, herr *e, long long n) {
    if (!G.ready && staging_init_locked(a))
        return he_set(e, 503, "not_initialized", "the file staging area is not usable");
    long long max_tr = app_max_transfers(a);
    long long max_tmp = app_max_temp_bytes(a);
    long long disk_res = app_disk_reserve(a);
    if (G.active >= max_tr) return he_set(e, 503, "busy", "too many concurrent transfers");
    if (n < 0 || n > max_tmp - G.reserved) return he_set(e, 503, "busy", "temporary space budget exhausted");
    long long fr = fs_free(G.tmp);
    if (fr >= 0 && (G.reserved > fr || n > fr - G.reserved || fr - G.reserved - n < disk_res))
        return he_set(e, 507, "insufficient_storage", "not enough local temp space");
    return 0;
}

static int budget(fx *x, long long n, int acquire) {
    pthread_mutex_lock(&x->a->mu);
    int rc = budget_check_locked(x->a, &x->e, n);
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

#ifdef NATIVE_HAVE_POOL
/* The same budget for pool_transfer.c and pool_write.c (pool_transfer.h). */
int files_transfer_acquire(app *a, long long n, int *status, char *code, size_t ccap, char *msg, size_t mcap) {
    fx x = {.a = a};
    int rc = budget(&x, n, 1);
    if (rc) {
        *status = x.e.status;
        snprintf(code, ccap, "%s", x.e.code);
        snprintf(msg, mcap, "%s", x.e.msg);
    }
    fb_free(&x.e.extra);
    return rc;
}

void files_transfer_release(app *a, long long n) {
    fx x = {.a = a};
    budget_release(&x, n);
}

long long files_transfer_limit(const app *a) { return app_transfer_limit(a); }
#endif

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

/* Core commands that change nothing; every other one runs under a->data_mu (app.h). */
static int read_only_cmd(const char *cmd) {
    static const char *const ro[] = {"status", "browse", "list", "get", "get-range", "capacity", "preflight",
                                     "trash-list", "trash-browse", NULL};
    for (int i = 0; ro[i]; i++)
        if (!strcmp(cmd, ro[i])) return 1;
    return 0;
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
    int lock = !read_only_cmd(cmd);
    if (lock && pthread_mutex_lock(&x->a->data_mu)) return he_set(&x->e, 500, "internal_error", "lock failed");
    o->json = okd_execute(x->a->state, argc, argv, &o->exit);
    if (lock) pthread_mutex_unlock(&x->a->data_mu);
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
    [RK_LIST] = "GET",             [RK_FILE] = "GET, PUT, PATCH, DELETE",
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
    fb_printf(&b, ",\"guarded_write_limit\":%lld,\"entries\":[", app_transfer_limit(x->a));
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

/* The `capacity` arguments of Go QueryCapacity (TransferBudget.CapacityBudget): upload dir, disk
 * reserve + reserved bytes, the remaining transfer budget, the write scratch. 0, or -1 before
 * the module is initialised. Shared with the pool module (pool.c), as Go shares svc.Budget. */
int files_capacity_args(app *a, char *up, size_t upcap, char rs[24], char bs[24], char ss[24]) {
    long long reserve, remaining = 0;
    long long max_tr = app_max_transfers(a);
    long long max_tmp = app_max_temp_bytes(a);
    long long disk_res = app_disk_reserve(a);
    long long lim = app_transfer_limit(a);
    pthread_mutex_lock(&a->mu);
    if (staging_init_locked(a) || snprintf(up, upcap, "%s", G.up) >= (int)upcap) {
        pthread_mutex_unlock(&a->mu);
        return -1;
    }
    reserve = G.reserved > I63 - disk_res ? I63 : disk_res + G.reserved;
    if (G.active < max_tr) {
        remaining = max_tmp - G.reserved;
        if (remaining < 0) remaining = 0;
    }
    pthread_mutex_unlock(&a->mu);
    snprintf(rs, 24, "%lld", reserve);
    snprintf(bs, 24, "%lld", remaining);
    snprintf(ss, 24, "%lld", lim);
    return 0;
}

static int capacity(fx *x, const char *dir) {
    if (*ok_req_query(x->req)) {
        he_set(&x->e, 400, "invalid_argument", "capacity takes no query parameters");
        return send_err(x);
    }
    char rs[24], bs[24], ss[24], up[sizeof G.up];
    if (files_capacity_args(x->a, up, sizeof up, rs, bs, ss)) {
        he_set(&x->e, 500, "capacity_unavailable", "could not query directory capacity");
        return send_err(x);
    }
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
    const long long limit = app_transfer_limit(x->a);
    if (size > limit)
        return he_set(&x->e, 413, "too_large", "PATCH size limit is %lld bytes", limit);
    if (budget(x, size, 1)) return -1;
    char ss[24], cs[24];
    snprintf(ss, sizeof ss, "%lld", size);
    snprintf(cs, sizeof cs, "%lld", limit);
    int rc = core_run(x, &o, "setattrs", dir, p, kind, attrs, gen, ss, cs, G.up, NULL);
    budget_release(x, size);
    if (rc) { core_free(&o); return -1; }
    return send_core(x, 200, &o) ? -2 : 1;
}

/* ---------------- uploads ---------------- */

typedef struct {
    long long length, reserve, number, generation, limit;
    const char *command;
    int has_number, has_gen;
    char key[512], digest[512], attrs[512];
} upload_plan;

/* Best-effort catalog lookup of a single file's size (used only when the configured transfer limit
 * exceeds the temp budget or free disk, so small downloads/PATCHes still succeed safely).
 * Returns 1 if file found (*out_size set), 0 if absent, -1 on error. */
static int lookup_file_size(app *a, const char *dir, const char *fpath, long long *out_size) {
    char parent[MAX_PATH_BYTES + 1];
    const char *slash = strrchr(fpath, '/');
    const char *name = slash ? slash + 1 : fpath;
    if (slash) {
        size_t plen = (size_t)(slash - fpath);
        if (plen >= sizeof parent) return -1;
        memcpy(parent, fpath, plen);
        parent[plen] = 0;
    } else {
        parent[0] = 0;
    }
    fx q = {.a = a};
    core_out o = {0};
    int rc = -1;
    if (core_run(&q, &o, "browse", dir, parent[0] ? parent : NULL, NULL)) {
        if (!strcmp(q.e.code, "not_found")) rc = 0;
        core_free(&o);
        fb_free(&q.e.extra);
        return rc;
    }
    rc = 0;
    const fj_node *ents = fj_get(o.root, "entries");
    for (const fj_node *en = ents && ents->t == FJ_ARR ? ents->kids : NULL; en; en = en->next) {
        const char *en_name = fj_str(en, "name"), *kind = fj_str(en, "kind");
        if (!en_name || !kind || strcmp(en_name, name)) continue;
        if (!strcmp(kind, "file")) {
            long long sz = 0;
            if (!fj_int(fj_get(en, "size"), &sz) && sz >= 0) {
                *out_size = sz;
                rc = 1;
            }
        }
        break;
    }
    core_free(&o);
    fb_free(&q.e.extra);
    return rc;
}

/* precheckUpload of files.go. */
static int precheck_upload(fx *x, const char *dir, const char *fpath, upload_plan *pl) {
    memset(pl, 0, sizeof *pl);
    herr *e = &x->e;
    char v[64];
    int has_cl = hdr(x, "Content-Length", v, sizeof v) == OK_PARAM_OK;
    long long n = 0;
    if (has_cl) {
        errno = 0;
        n = strtoll(v, NULL, 10);
        if (errno || n < 0) return he_set(e, 400, "invalid_argument", "invalid Content-Length");
    }
    const long long limit = app_transfer_limit(x->a);
    pl->limit = limit;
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
        pl->number = bounded_decimal(digits, limit < I63 ? limit + 1 : I63);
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
            if (has_cl && n > limit - pl->number)
                return he_set(e, 413, "too_large", "write end exceeds the %lld-byte limit", limit);
            if (has_cl && n > 0) scratch = limit;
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
    pl->reserve = n > I63 - scratch ? I63 : n + scratch;
    if (budget(x, pl->reserve, 0)) {
        /* If a large configured max_upload_bytes (e.g. > max_temp_bytes) made the conservative
         * write-at scratch estimate exceed the temp budget, tighten scratch to the actual result
         * size (max(existing size, offset + n)) and re-check. */
        if (pl->has_number && strcmp(pl->command, "resize") && n > 0) {
            long long cur_sz = 0;
            int found = lookup_file_size(x->a, dir, fpath, &cur_sz);
            if (found >= 0) {
                long long end = pl->number + n;
                long long need = found && cur_sz > end ? cur_sz : end;
                if (need > limit) need = limit;
                pl->reserve = n > I63 - need ? I63 : n + need;
                if (budget(x, pl->reserve, 0)) return -1;
            } else {
                return -1;
            }
        } else {
            return -1;
        }
    }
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
    if (precheck_upload(x, dir, fpath, &pl)) return send_err(x);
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
        snprintf(cap, sizeof cap, "%lld", pl.limit);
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

/* Will the host answer 416 (one well-formed "bytes=" range, no If-Range, nothing of the file in
 * it)? Then Go's 416 carries none of the download headers, and neither does this one. Only clear
 * cases count: a wrong guess must never drop the headers of a real download. */
static int range_unsatisfiable(fx *x, long long size) {
    char r[256], ir[8];
    if (hdr(x, "Range", r, sizeof r) != OK_PARAM_OK || hdr(x, "If-Range", ir, sizeof ir) != OK_PARAM_MISSING) return 0;
    if (strncmp(r, "bytes=", 6) || strchr(r, ',')) return 0;
    char *spec = r + 6, *dash = strchr(spec, '-');
    if (!dash) return 0;
    *dash = 0;
    const char *first = spec, *last = dash + 1;
    if ((*first && !all_digits(first)) || (*last && !all_digits(last)) || (!*first && !*last)) return 0;
    if (*first && *last && bounded_decimal(last, I63) < bounded_decimal(first, I63)) return 0; /* malformed */
    if (size <= 0) return 1;
    if (!*first) return bounded_decimal(last, size) == 0;
    return bounded_decimal(first, size) >= size;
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

/* Go: "attachment; filename*=UTF-8''" + url.PathEscape(base name) with '+' as %2B. A name whose
 * encoding does not fit the host's 128-byte header value is sent as plain "attachment". */
static void content_disposition(const char *fpath, char *out, size_t cap) {
    static const char pre[] = "attachment; filename*=UTF-8''", hex[] = "0123456789ABCDEF";
    const char *name = strrchr(fpath, '/');
    name = name ? name + 1 : fpath;
    size_t o = strlen(pre);
    if (cap < o + 1) { if (cap) out[0] = 0; return; }
    memcpy(out, pre, o);
    for (const unsigned char *p = (const unsigned char *)name; *p; p++) {
        int keep = isalnum(*p) || strchr("-_.~$&,:;=@", *p) != NULL;
        if (o + (keep ? 1 : 3) + 1 > cap) { snprintf(out, cap, "attachment"); return; }
        if (keep) out[o++] = (char)*p;
        else { out[o++] = '%'; out[o++] = hex[*p >> 4]; out[o++] = hex[*p & 15]; }
    }
    out[o] = 0;
}

static int download(fx *x, const char *dir, const char *fpath) {
    const long long limit = app_transfer_limit(x->a);
    long long cap = limit;
    if (budget(x, cap, 1)) {
        if (!strcmp(x->e.msg, "too many concurrent transfers")) return send_err(x);
        long long actual = 0;
        int found = lookup_file_size(x->a, dir, fpath, &actual);
        if (found == 1) {
            if (actual > limit) {
                he_set(&x->e, 507, "staging_limit", "output exceeds the staging limit");
                return send_err(x);
            }
            cap = actual;
            if (budget(x, cap, 1)) return send_err(x);
        } else if (found == 0) {
            he_set(&x->e, 404, "not_found", "not_found");
            return send_err(x);
        } else {
            return send_err(x);
        }
    }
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
    if (range_unsatisfiable(x, (long long)st.st_size)) goto out; /* the host's 416 */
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
    /* Go's ETag and Content-Disposition, while the host's line budget (OK_MAX_RES_HEADERS) lasts */
    {
        char tag[72], disp[128];
        snprintf(tag, sizeof tag, "\"%s\"", wantsha);
        (void)ok_res_header(x->res, "ETag", tag);
        content_disposition(fpath, disp, sizeof disp);
        (void)ok_res_header(x->res, "Content-Disposition", disp);
    }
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

/* ---------------- transfers between directories ----------------
 *
 * POST /v1/dirs/<dir>/transfer {"path","to_dir","new_path"?,"copy"?,"overwrite"?}: a port of
 * handleTransfer (linux/server/pool_promote.go) and pool.Transfer (linux/pool/promote.go) for two
 * plain directories. One file is one unit: copy (the core's verified `get` into this process's
 * staging, re-hashed, then the core's absent-only create or `put`), for a move a full read-back
 * of the destination, then a last look that the source is still the copied file and its delete
 * (into the bin). Nothing is deleted at the source before its copy read back right. A file with
 * the same content at the destination counts as transferred (a retry finishes cleanly), other
 * content is replaced only with "overwrite", a folder merges into a folder, nothing at the
 * destination is removed. Transfers run one at a time (Go: under the mutexes of both
 * directories; the order lock is pool_transfer.c's ptx_order_mu when the pool module is built).
 * A live shared directory at either end hands the whole run to pool_transfer_run (same body
 * rules, checked here first); a member directory or a shared directory that is not served is
 * 404. Not ported for two plain directories: the crash-test hooks (OKDISK_POOL_TEST_PAUSE
 * promote_*, pool_transfer.c has them) and the request-cancel answer (503 cancelled). */

#ifdef NATIVE_HAVE_POOL
#include "pool_reg.h"
#include "pool_transfer.h"
int sys_pool(const char *id, pool_def *out); /* pool_state.c */
#define T_mu ptx_order_mu
#else
static pthread_mutex_t T_mu = PTHREAD_MUTEX_INITIALIZER;
#endif

#define T_LIST_LIMIT 200   /* transferListLimit */
#define T_MAX_NODES 65536  /* pool.DefaultTransferNodes */
#define T_MAX_DEPTH 256    /* maxTransferDepth */

enum { TK_NONE, TK_FILE, TK_FOLDER };

typedef struct {
    long long size, gen, mtime_ns;
    int has_mtime;
    char sha[65];
} tmeta;

typedef struct {
    int kind, file_at_ancestor, unproven;
    tmeta f;
} tloc;

typedef struct {
    char *path, *to, code[48], msg[512];
} tfail;

typedef struct {
    fx *x;
    const char *src, *dst;
    char from[MAX_PATH_BYTES + 1], to[MAX_PATH_BYTES + 1];
    int move, overwrite;
    int skip;          /* the error in x->e is about its path only (pool.skippable) */
    /* TransferResult */
    int kind, dest_existed, source_removed, has_res;
    long long files, copied, bytes, already, deleted, folders_created;
    char *source_left;
    tfail *failed;
    size_t nfailed, failed_count;
    char **remaining;
    size_t nremaining, remaining_count;
    herr first; /* the first failure, the error of an incomplete folder transfer */
} tx;

/* PlaceError kinds (linux/pool/place.go): status, code, Kind.Error() and pool.skippable. */
enum { PE_UNAVAILABLE, PE_CONFLICT, PE_EXISTS, PE_INVALID, PE_IS_FOLDER, PE_NOT_EMPTY, PE_NOT_DIRECTORY, PE_VERIFY,
       PE_TOO_LARGE, PE_NOT_FOUND, PE_MEMBER_FAILED };
static const struct { int status; const char *code, *text; int skip; } PE[] = {
    [PE_UNAVAILABLE] = {503, "replica_unavailable", "pool member unavailable", 0},
    [PE_CONFLICT] = {409, "conflict", "path conflict", 1},
    [PE_EXISTS] = {409, "exists", "path exists", 1},
    [PE_INVALID] = {400, "invalid_argument", "invalid argument", 0},
    [PE_IS_FOLDER] = {409, "is_directory", "path is a folder", 1},
    [PE_NOT_EMPTY] = {409, "not_empty", "folder is not empty", 0},
    [PE_NOT_DIRECTORY] = {409, "not_directory", "path is a file, not a folder", 1},
    [PE_VERIFY] = {500, "verification_failed", "verification failed", 0},
    [PE_TOO_LARGE] = {413, "too_large", "too large", 1},
    [PE_NOT_FOUND] = {404, "not_found", "not found", 0},
    [PE_MEMBER_FAILED] = {500, "member_error", "pool member failed its proof", 0},
};

__attribute__((format(printf, 3, 4)))
static int t_err(tx *t, int kind, const char *fmt, ...) {
    char d[400];
    va_list ap;
    va_start(ap, fmt);
    vsnprintf(d, sizeof d, fmt, ap);
    va_end(ap);
    he_set(&t->x->e, PE[kind].status, PE[kind].code, "%s: %s", PE[kind].text, d);
    t->skip = PE[kind].skip;
    return -1;
}

/* A core command for a transfer: like core_run, and its error is never about one path only. */
#define T_CORE(t, o, ...) ((t)->skip = 0, core_run((t)->x, (o), __VA_ARGS__))

static void t_split(const char *path, char *parent, const char **name) {
    const char *s = strrchr(path, '/');
    if (!s) { parent[0] = 0; *name = path; return; }
    memcpy(parent, path, (size_t)(s - path));
    parent[s - path] = 0;
    *name = s + 1;
}

static void t_join(char *out, size_t cap, const char *a, const char *b) {
    if (!*b) snprintf(out, cap, "%s", a);
    else if (!*a) snprintf(out, cap, "%s", b);
    else snprintf(out, cap, "%s/%s", a, b);
}

static int t_meta(const fj_node *e, tmeta *m) {
    memset(m, 0, sizeof *m);
    const char *sha = fj_str(e, "sha256");
    if (!sha || strlen(sha) != 64 || fj_int(fj_get(e, "size"), &m->size) || m->size < 0) return -1;
    for (int i = 0; i < 65; i++) m->sha[i] = (char)tolower((unsigned char)sha[i]);
    if (fj_int(fj_get(e, "generation"), &m->gen)) m->gen = 0;
    const fj_node *mt = fj_get(fj_get(e, "attrs"), "mtime");
    long long s, ns;
    if (mt && !fj_int(fj_get(mt, "seconds"), &s) && !fj_int(fj_get(mt, "nanoseconds"), &ns) && s >= 0 && ns >= 0 &&
        ns < 1000000000LL && s < MAX_ATTR_TIME / 1000000000LL) {
        m->has_mtime = 1;
        m->mtime_ns = s * 1000000000LL + ns;
    }
    return 0;
}

static int same_content(const tmeta *a, const tmeta *b) {
    return a->sha[0] && !strcmp(a->sha, b->sha) && a->size == b->size;
}

/* Locate of a plain directory through the core's `browse` of the parent: what is at path ("" =
 * the root), and whether a parent of it is a file. A directory the core does not know is
 * pool's "not found: directory not found". */
static int t_locate(tx *t, const char *dir, const char *path, tloc *l) {
    memset(l, 0, sizeof *l);
    char parent[MAX_PATH_BYTES + 1], child[MAX_PATH_BYTES + 1];
    const char *name = NULL;
    core_out o;
    if (!*path) {
        if (T_CORE(t, &o, "browse", dir, NULL)) {
            int nf = !strcmp(t->x->e.code, "not_found");
            core_free(&o);
            return nf ? t_err(t, PE_NOT_FOUND, "directory not found") : -1;
        }
        l->kind = TK_FOLDER;
        l->unproven = fj_bool_true(o.root, "latest_unknown");
        core_free(&o);
        return 0;
    }
    t_split(path, parent, &name);
    snprintf(child, sizeof child, "%s", name);
    for (int top = 1;; top = 0) {
        int rc = T_CORE(t, &o, "browse", dir, parent[0] ? parent : NULL, NULL);
        if (!rc) {
            const fj_node *ents = fj_get(o.root, "entries");
            for (const fj_node *e = ents && ents->t == FJ_ARR ? ents->kids : NULL; e; e = e->next) {
                const char *n = fj_str(e, "name"), *k = fj_str(e, "kind");
                if (!n || !k || strcmp(n, child)) continue;
                if (!top) { /* an ancestor of path */
                    l->file_at_ancestor = !strcmp(k, "file");
                    break;
                }
                if (!strcmp(k, "folder")) l->kind = TK_FOLDER;
                else if (!strcmp(k, "file")) {
                    if (t_meta(e, &l->f)) {
                        core_free(&o);
                        return t_err(t, PE_MEMBER_FAILED, "a file without its index row");
                    }
                    l->kind = TK_FILE;
                }
                break;
            }
            core_free(&o);
            return 0;
        }
        core_free(&o);
        if (!strcmp(t->x->e.code, "invalid_argument") && parent[0]) { /* the parent is a file */
            l->file_at_ancestor = 1;
            return 0;
        }
        if (strcmp(t->x->e.code, "not_found")) return -1;
        if (!parent[0]) return t_err(t, PE_NOT_FOUND, "directory not found");
        /* the parent folder is missing: is a file above it? */
        char up[MAX_PATH_BYTES + 1];
        snprintf(up, sizeof up, "%s", parent);
        t_split(up, parent, &name);
        snprintf(child, sizeof child, "%s", name);
    }
}

/* plainReady: the directory's proof is certain, and (write) the core's preflight passes. */
static int t_ready(tx *t, const char *dir, const char *path, int write) {
    tloc l;
    if (t_locate(t, dir, "", &l)) return -1;
    (void)path;
    if (l.unproven) return t_err(t, PE_UNAVAILABLE, "the directory cannot be proven now (a store is not available)");
    if (!write) return 0;
    core_out o;
    int rc = T_CORE(t, &o, "preflight", dir, NULL);
    core_free(&o);
    return rc;
}

/* destParent: the parent folder of the destination exists. */
static int t_dest_parent(tx *t, const char *to) {
    char parent[MAX_PATH_BYTES + 1];
    const char *name;
    t_split(to, parent, &name);
    if (!parent[0]) return 0;
    tloc l;
    if (t_locate(t, t->dst, parent, &l)) return -1;
    if (l.kind == TK_FOLDER) return 0;
    if (l.kind == TK_FILE || l.file_at_ancestor) return t_err(t, PE_CONFLICT, "a parent of the destination is a file");
    return t_err(t, PE_NOT_FOUND, "parent folder does not exist");
}

/* SHA-256 and size of an open file. */
static int t_hash_fd(int fd, char out[65], long long *size) {
    char *buf = malloc(CHUNK);
    if (!buf) return -1;
    file_sha sh;
    file_sha_init(&sh);
    long long off = 0;
    for (;;) {
        ssize_t r = pread(fd, buf, CHUNK, (off_t)off);
        if (r < 0 && errno == EINTR) continue;
        if (r < 0) { free(buf); return -1; }
        if (!r) break;
        file_sha_update(&sh, buf, (size_t)r);
        off += r;
    }
    free(buf);
    file_sha_hex(&sh, out);
    *size = off;
    return 0;
}

/* The core's verified read of a whole file into work/out (work is a new mkdtemp directory of
 * ours), re-hashed here: *got is what was read. The caller removes work. */
static int t_read(tx *t, const char *dir, const char *path, char *work, size_t wcap, char *out, size_t ocap,
                  tmeta *got) {
    snprintf(work, wcap, "%s/xf-XXXXXX", G.dl);
    if (!mkdtemp(work)) {
        work[0] = 0;
        t->skip = 0;
        return he_set(&t->x->e, 500, "io_error", "could not stage the copy");
    }
    snprintf(out, ocap, "%s/out", work);
    core_out o;
    if (T_CORE(t, &o, "get", dir, path, out, NULL)) { core_free(&o); return -1; }
    tmeta core;
    int bad = t_meta(o.root, &core);
    core_free(&o);
    memset(got, 0, sizeof *got);
    int fd = open(out, O_RDONLY | O_NOFOLLOW | O_CLOEXEC);
    struct stat st;
    if (bad || fd < 0 || fstat(fd, &st) || !S_ISREG(st.st_mode) || t_hash_fd(fd, got->sha, &got->size)) {
        if (fd >= 0) close(fd);
        return he_set(&t->x->e, 500, "verification_failed", "core produced no readable output file");
    }
    close(fd);
    if (!same_content(got, &core)) return he_set(&t->x->e, 500, "verification_failed", "sha256 mismatch");
    return 0;
}

static void t_unstage(char *work, char *out) {
    if (!work[0]) return;
    unlink(out);
    remove_work(work);
    work[0] = 0;
}

/* apiTransferIO.CopyFile: src -> dst, refused unless the bytes read are want. */
static int t_copy(tx *t, const char *from, const char *to, const tmeta *want, int create_only, tmeta *got) {
    fx *x = t->x;
    const long long limit = app_transfer_limit(x->a);
    if (want->size > limit)
        return t_err(t, PE_TOO_LARGE, "the file is larger than the transfer limit of %lld bytes", limit);
    t->skip = 0;
    if (budget(x, want->size, 1)) return -1;
    char work[PATH_MAX], out[PATH_MAX + 8], attrs[64] = "";
    tmeta read;
    core_out o = {0};
    int rc = -1;
    if (t_read(t, t->src, from, work, sizeof work, out, sizeof out, &read)) goto done;
    if (!same_content(&read, want)) {
        t_err(t, PE_CONFLICT, "the source changed while it was read");
        goto done;
    }
    /* The modification time travels with the file: in the same commit for a new file, in a second
     * one, guarded by the generation of the first, when a file is replaced. */
    if (want->has_mtime) snprintf(attrs, sizeof attrs, "-1:-1:%lld", want->mtime_ns);
    if (create_only && attrs[0]) rc = T_CORE(t, &o, "create-with-attrs", t->dst, to, out, attrs, NULL);
    else if (create_only) rc = T_CORE(t, &o, "put-if-absent", t->dst, to, out, NULL);
    else rc = T_CORE(t, &o, "put", t->dst, to, out, NULL);
    if (rc) goto done;
    memset(got, 0, sizeof *got);
    const char *sha = fj_str(o.root, "sha256");
    if (sha && strlen(sha) == 64)
        for (int i = 0; i < 65; i++) got->sha[i] = (char)tolower((unsigned char)sha[i]);
    if (fj_int(fj_get(o.root, "size"), &got->size)) got->size = -1;
    if (fj_int(fj_get(o.root, "generation"), &got->gen)) got->gen = 0;
    core_free(&o);
    if (!create_only && attrs[0] && got->gen > 0) {
        char gs[24];
        snprintf(gs, sizeof gs, "%lld", got->gen);
        core_out s;
        herr keep = x->e;
        memset(&x->e.extra, 0, sizeof x->e.extra);
        if (T_CORE(t, &s, "setattrs", t->dst, to, "file", attrs, gs, NULL))
            fprintf(stderr, "okdisk-native: WARNING transfer: the modification time of a replaced file was not "
                            "carried over: %s\n", x->e.msg);
        core_free(&s);
        fb_free(&x->e.extra);
        x->e = keep;
    }
    rc = 0;
done:
    core_free(&o);
    t_unstage(work, out);
    budget_release(x, want->size);
    return rc;
}

/* apiTransferIO.VerifyFile: the bytes the core reads back now. */
static int t_verify(tx *t, const char *to, tmeta *got) {
    char work[PATH_MAX], out[PATH_MAX + 8];
    int rc = t_read(t, t->dst, to, work, sizeof work, out, sizeof out, got);
    t_unstage(work, out);
    return rc;
}

/* transferFile: copy, verify, delete. *existed says something was at the destination. */
static int t_file(tx *t, const char *from, const char *to, const tmeta *meta, int *existed) {
    *existed = 0;
    tloc d;
    if (t_locate(t, t->dst, to, &d)) return -1;
    if (d.file_at_ancestor) return t_err(t, PE_CONFLICT, "a parent of the destination is a file");
    int already = 0;
    if (d.kind == TK_FOLDER) {
        *existed = 1;
        return t_err(t, PE_IS_FOLDER, "a folder exists at the destination; a file never replaces a folder");
    }
    if (d.kind == TK_FILE) {
        *existed = 1;
        if (same_content(&d.f, meta)) already = 1;
        else if (!t->overwrite) return t_err(t, PE_EXISTS, "a file with other content exists at the destination");
    }
    if (already) {
        t->already++;
    } else {
        tmeta got;
        if (t_copy(t, from, to, meta, !*existed, &got)) return -1;
        if (!same_content(&got, meta))
            return t_err(t, PE_VERIFY, "the destination did not store the bytes of the source; the source was left as it is");
        t->copied++;
        t->bytes += meta->size;
    }
    if (!t->move) return 0;
    tmeta back;
    if (t_verify(t, to, &back)) return -1;
    if (!same_content(&back, meta))
        return t_err(t, PE_VERIFY, "the destination does not read back as the source; the source was left as it is");
    tloc s;
    if (t_locate(t, t->src, from, &s)) return -1;
    if (s.kind != TK_FILE || !same_content(&s.f, meta) || s.f.gen != meta->gen)
        return t_err(t, PE_CONFLICT, "the source changed while it was transferred; it was left as it is");
    core_out o;
    int rc = T_CORE(t, &o, "delete", t->src, from, NULL);
    core_free(&o);
    if (rc) return -1;
    t->deleted++;
    return 0;
}

static void t_fail(tx *t, const char *from, const char *to) {
    if (!t->failed_count++) {
        fb_free(&t->first.extra);
        t->first = t->x->e;
        memset(&t->first.extra, 0, sizeof t->first.extra);
        fb_put(&t->first.extra, t->x->e.extra.p, t->x->e.extra.len);
    }
    if (t->nfailed == T_LIST_LIMIT) return;
    tfail *n = realloc(t->failed, (t->nfailed + 1) * sizeof *n);
    if (!n) return;
    t->failed = n;
    tfail *f = &n[t->nfailed];
    f->path = strdup(from);
    f->to = strdup(to);
    if (!f->path || !f->to) { free(f->path); free(f->to); return; }
    snprintf(f->code, sizeof f->code, "%s", t->x->e.code);
    snprintf(f->msg, sizeof f->msg, "%s", t->x->e.msg);
    t->nfailed++;
}

static void t_remaining(tx *t, const char *from) {
    if (t->remaining_count++ >= T_LIST_LIMIT) return;
    char **n = realloc(t->remaining, (t->nremaining + 1) * sizeof *n);
    if (!n) return;
    t->remaining = n;
    if ((n[t->nremaining] = strdup(from))) t->nremaining++;
}

static int t_run_file(tx *t, const tloc *src) {
    if (t_ready(t, t->src, t->from, t->move) || t_ready(t, t->dst, t->to, 1) || t_dest_parent(t, t->to)) return -1;
    t->has_res = 1;
    t->kind = TK_FILE;
    t->files = 1;
    if (t_file(t, t->from, t->to, &src->f, &t->dest_existed)) {
        t_fail(t, t->from, t->to);
        return -1;
    }
    return 0;
}

typedef struct {
    char *rel;
    int folder, depth;
    tmeta meta;
} tnode;

static void t_nodes_free(tnode *n, size_t c) {
    for (size_t i = 0; i < c; i++) free(n[i].rel);
    free(n);
}

/* walk: the tree below t->from, parents before children. */
static int t_walk(tx *t, tnode **out, size_t *count) {
    size_t n = 1, cap = 64;
    tnode *nodes = calloc(cap, sizeof *nodes);
    if (!nodes || !(nodes[0].rel = strdup(""))) {
        free(nodes);
        return he_set(&t->x->e, 500, "internal_error", "out of memory");
    }
    nodes[0].folder = 1;
    for (size_t i = 0; i < n; i++) {
        if (!nodes[i].folder) continue;
        if (nodes[i].depth >= T_MAX_DEPTH) {
            t_nodes_free(nodes, n);
            return t_err(t, PE_TOO_LARGE, "the folder is nested too deeply");
        }
        char folder[MAX_PATH_BYTES + 1];
        t_join(folder, sizeof folder, t->from, nodes[i].rel);
        core_out o;
        if (T_CORE(t, &o, "browse", t->src, folder, NULL)) {
            core_free(&o);
            t_nodes_free(nodes, n);
            if (!strcmp(t->x->e.code, "not_found") || !strcmp(t->x->e.code, "invalid_argument"))
                return t_err(t, PE_CONFLICT, "the source changed while it was read");
            return -1;
        }
        const fj_node *ents = fj_get(o.root, "entries");
        for (const fj_node *e = ents && ents->t == FJ_ARR ? ents->kids : NULL; e; e = e->next) {
            const char *name = fj_str(e, "name"), *k = fj_str(e, "kind");
            if (!name || !k) continue;
            if (n >= T_MAX_NODES) {
                core_free(&o);
                t_nodes_free(nodes, n);
                return t_err(t, PE_TOO_LARGE, "the folder holds more than %d entries; transfer it in parts", T_MAX_NODES);
            }
            if (n == cap) {
                tnode *g = realloc(nodes, cap * 2 * sizeof *g);
                if (!g) { core_free(&o); t_nodes_free(nodes, n); return he_set(&t->x->e, 500, "internal_error", "out of memory"); }
                nodes = g;
                cap *= 2;
            }
            tnode *c = &nodes[n];
            memset(c, 0, sizeof *c);
            char rel[MAX_PATH_BYTES + 1];
            t_join(rel, sizeof rel, nodes[i].rel, name);
            c->folder = !strcmp(k, "folder");
            c->depth = nodes[i].depth + 1;
            if (!c->folder && t_meta(e, &c->meta)) {
                core_free(&o);
                t_nodes_free(nodes, n);
                return t_err(t, PE_MEMBER_FAILED, "a file without its index row");
            }
            if (!(c->rel = strdup(rel))) { core_free(&o); t_nodes_free(nodes, n); return he_set(&t->x->e, 500, "internal_error", "out of memory"); }
            n++;
        }
        core_free(&o);
    }
    *out = nodes;
    *count = n;
    return 0;
}

/* ensureFolder: a folder at path of the destination (one that is there is merged into). */
static int t_ensure_folder(tx *t, const char *path) {
    tloc l;
    if (t_locate(t, t->dst, path, &l)) return -1;
    if (l.kind == TK_FOLDER) return 0;
    if (l.kind == TK_FILE)
        return t_err(t, PE_NOT_DIRECTORY, "a file exists at the destination; a folder never replaces a file");
    if (l.file_at_ancestor) return t_err(t, PE_CONFLICT, "a parent of the destination is a file");
    core_out o;
    int rc = T_CORE(t, &o, "folder-create", t->dst, path, NULL);
    core_free(&o);
    if (rc) return -1;
    t->folders_created++;
    return 0;
}

static int within(const char *path, const char *folder) {
    size_t l = strlen(folder);
    return !strcmp(path, folder) || (!strncmp(path, folder, l) && path[l] == '/');
}

/* removeSourceFolder of a plain directory: one rmdir per folder, children first; a folder that
 * holds something new stays (source_left), which is not an error of the transfer. */
static void t_remove_source(tx *t, const tnode *nodes, size_t n) {
    t->source_removed = 1;
    for (size_t i = n; i-- > 0;) {
        if (!nodes[i].folder) continue;
        char path[MAX_PATH_BYTES + 1];
        t_join(path, sizeof path, t->from, nodes[i].rel);
        core_out o;
        int rc = T_CORE(t, &o, "rmdir", t->src, path, NULL);
        core_free(&o);
        if (!rc) continue;
        char why[700];
        const char *pre = !strcmp(t->x->e.code, "not_found") ? "not found: "
                          : status_for(t->x->e.code) == 503 ? "pool member unavailable: " : "";
        snprintf(why, sizeof why, "%s%s", pre, t->x->e.msg);
        tloc l;
        if (t_locate(t, t->src, path, &l) || l.kind != TK_NONE) {
            t->source_removed = 0;
            if (!t->source_left) {
                char m[900];
                snprintf(m, sizeof m, "%s: the source folder was not removed (%s)", PE[PE_NOT_EMPTY].text, why);
                t->source_left = strdup(m);
            }
        }
    }
}

static int t_run_folder(tx *t) {
    if (t_ready(t, t->src, t->from, t->move)) return -1;
    tnode *nodes = NULL;
    size_t n = 0;
    if (t_walk(t, &nodes, &n)) return -1;
    int rc = -1;
    char **blocked = NULL;
    size_t nb = 0;
    tloc d;
    if (t_ready(t, t->dst, t->to, 1) || t_locate(t, t->dst, t->to, &d)) goto out;
    if (d.file_at_ancestor) { t_err(t, PE_CONFLICT, "a parent of the destination is a file"); goto out; }
    if (d.kind == TK_FILE) {
        t_err(t, PE_NOT_DIRECTORY, "a file exists at the destination; a folder never replaces a file");
        goto out;
    }
    if (d.kind == TK_FOLDER) t->dest_existed = 1;
    else if (t_dest_parent(t, t->to)) goto out;
    t->has_res = 1;
    t->kind = TK_FOLDER;
    for (size_t i = 0; i < n; i++) t->files += !nodes[i].folder;
    blocked = calloc(n, sizeof *blocked);
    if (!blocked) { he_set(&t->x->e, 500, "internal_error", "out of memory"); goto out; }
    int stop = 0;
    herr stop_err = {0};
    for (size_t i = 0; i < n; i++) {
        char from[MAX_PATH_BYTES + 1], to[MAX_PATH_BYTES + 1];
        t_join(from, sizeof from, t->from, nodes[i].rel);
        t_join(to, sizeof to, t->to, nodes[i].rel);
        if (stop) {
            if (!nodes[i].folder) t_remaining(t, from);
            continue;
        }
        int under = 0;
        for (size_t b = 0; b < nb && !under; b++) under = within(nodes[i].rel, blocked[b]);
        if (under) {
            if (!nodes[i].folder) {
                t_err(t, PE_NOT_DIRECTORY, "its folder could not be created at the destination");
                t_fail(t, from, to);
            }
            continue;
        }
        int existed, err;
        err = nodes[i].folder ? t_ensure_folder(t, to) : t_file(t, from, to, &nodes[i].meta, &existed);
        if (!err) continue;
        t_fail(t, from, to);
        if (!t->skip || i == 0) {
            stop = 1;
            stop_err = t->x->e;
            memset(&t->x->e.extra, 0, sizeof t->x->e.extra);
        } else if (nodes[i].folder) {
            blocked[nb++] = nodes[i].rel;
        }
    }
    if (stop) {
        fb_free(&t->x->e.extra);
        t->x->e = stop_err;
        goto out;
    }
    if (t->failed_count) {
        fb_free(&t->x->e.extra);
        t->x->e = t->first;
        memset(&t->first.extra, 0, sizeof t->first.extra);
        goto out;
    }
    if (t->move) t_remove_source(t, nodes, n);
    rc = 0;
out:
    free(blocked);
    t_nodes_free(nodes, n);
    return rc;
}

/* transferView. */
static void t_view(tx *t, fj_buf *b) {
    fb_puts(b, "{\"id\":");
    fb_str(b, t->src, strlen(t->src));
    fb_puts(b, ",\"to_dir\":");
    fb_str(b, t->dst, strlen(t->dst));
    fb_puts(b, ",\"path\":");
    fb_str(b, t->from, strlen(t->from));
    fb_puts(b, ",\"new_path\":");
    fb_str(b, t->to, strlen(t->to));
    fb_printf(b, ",\"operation\":\"%s\",\"kind\":\"%s\",\"complete\":%s", t->move ? "move" : "copy",
              t->kind == TK_FOLDER ? "folder" : "file", !t->failed_count && !t->remaining_count ? "true" : "false");
    fb_printf(b, ",\"files\":%lld,\"copied\":%lld,\"bytes_copied\":%lld,\"already_present\":%lld,\"source_deleted\":%lld,"
                 "\"folders_created\":%lld,\"dest_existed\":%s",
              t->files, t->copied, t->bytes, t->already, t->deleted, t->folders_created,
              t->dest_existed ? "true" : "false");
    if (t->kind == TK_FOLDER && t->move) {
        fb_printf(b, ",\"source_removed\":%s", t->source_removed ? "true" : "false");
        if (t->source_left) {
            char m[1024];
            copy_utf8(m, sizeof m, t->source_left);
            fb_puts(b, ",\"source_left\":");
            fb_str(b, m, strlen(m));
        }
    }
    if (t->failed_count) {
        fb_puts(b, ",\"failed\":[");
        for (size_t i = 0; i < t->nfailed; i++) {
            fb_puts(b, i ? ",{\"path\":" : "{\"path\":");
            fb_str(b, t->failed[i].path, strlen(t->failed[i].path));
            fb_puts(b, ",\"new_path\":");
            fb_str(b, t->failed[i].to, strlen(t->failed[i].to));
            fb_puts(b, ",\"error\":");
            fb_str(b, t->failed[i].code, strlen(t->failed[i].code));
            fb_puts(b, ",\"message\":");
            fb_str(b, t->failed[i].msg, strlen(t->failed[i].msg));
            fb_puts(b, "}");
        }
        fb_printf(b, "],\"failed_count\":%zu", t->failed_count);
    }
    if (t->remaining_count) {
        fb_puts(b, ",\"remaining\":[");
        for (size_t i = 0; i < t->nremaining; i++) {
            if (i) fb_puts(b, ",");
            fb_str(b, t->remaining[i], strlen(t->remaining[i]));
        }
        fb_printf(b, "],\"remaining_count\":%zu", t->remaining_count);
    }
    fb_puts(b, "}");
}

/* transferEnd: a member directory (or a catalog directory with a member's reserved name) and a
 * shared directory that is not served are 404; a live shared directory is 1 (pool_transfer.c
 * runs the transfer); anything else is a plain directory the run checks itself (0). */
static int t_end(fx *x, const char *dir) {
#ifdef NATIVE_HAVE_POOL
    int m = pool_registered_member(dir);
    if (m < 0)
        return he_set(&x->e, 500, "pool_registry_unavailable", "the registry of shared directories is not available");
    if (m) return he_set(&x->e, 404, "not_found", "directory not found");
    pool_def p;
    memset(&p, 0, sizeof p);
    if (!sys_pool(dir, &p)) {
        int live = p.state == PS_LIVE;
        pool_def_free(&p);
        if (!live) return he_set(&x->e, 404, "not_found", "directory not found");
        return 1;
    }
#endif
    core_out o;
    if (!core_run(x, &o, "browse", dir, NULL)) {
        const char *name = fj_str(o.root, "name");
        int reserved = name && reserved_name(name);
        core_free(&o);
        if (reserved) return he_set(&x->e, 404, "not_found", "directory not found");
        return 0;
    }
    core_free(&o);
    fb_free(&x->e.extra); /* unknown or unreadable here: the run answers for it, as Go's */
    memset(&x->e, 0, sizeof x->e);
    return 0;
}

static int transfer(fx *x, const char *src, const fj_node *body) {
    static const char *const allowed[] = {"path", "to_dir", "new_path", "copy", "overwrite", NULL};
    for (const fj_node *k = body->kids; k; k = k->next) {
        int ok = 0;
        for (int i = 0; allowed[i]; i++) ok |= !strcmp(k->key, allowed[i]);
        if (!ok) return he_set(&x->e, 400, "invalid_argument", "unknown transfer field: %s", k->key);
    }
    tx t = {.x = x, .src = src};
    if (clean_path(&x->e, fj_get(body, "path"), "path", 0, t.from)) return -1;
    const char *to_dir = fj_str(body, "to_dir");
    if (!to_dir || !is_hex32(to_dir)) return he_set(&x->e, 400, "invalid_argument", "to_dir must be a directory id");
    t.dst = to_dir;
    snprintf(t.to, sizeof t.to, "%s", t.from);
    if (fj_get(body, "new_path") && clean_path(&x->e, fj_get(body, "new_path"), "new_path", 0, t.to)) return -1;
    static const char *const flags[] = {"copy", "overwrite"};
    int val[2] = {0, 0};
    for (int i = 0; i < 2; i++) {
        const fj_node *v = fj_get(body, flags[i]);
        if (!v) continue;
        if (v->t != FJ_BOOL) return he_set(&x->e, 400, "invalid_argument", "%s must be true or false", flags[i]);
        val[i] = v->b;
    }
    t.move = !val[0];
    t.overwrite = val[1];
    if (!strcmp(t.dst, src))
        return he_set(&x->e, 400, "invalid_argument",
                      "to_dir is the directory of the request; use move inside one directory");
    int src_pool = t_end(x, src), dst_pool = src_pool < 0 ? -1 : t_end(x, t.dst);
    if (src_pool < 0 || dst_pool < 0) return -1;
#ifdef NATIVE_HAVE_POOL
    if (src_pool || dst_pool) {
        ptx_out po;
        if (pool_transfer_run(x->a, src, src_pool, t.dst, dst_pool, t.from, t.to, t.move, t.overwrite, &po) != 0) {
            ptx_out_free(&po);
            return he_set(&x->e, 500, "internal_error", "out of memory");
        }
        if (po.status == 200) {
            fj_buf b = {0};
            fb_puts(&b, po.body);
            ptx_out_free(&po);
            return send_buf(x, 200, &b) ? -2 : 1;
        }
        he_set(&x->e, po.status, po.code, "%s", po.msg);
        if (po.extra) fb_puts(&x->e.extra, po.extra);
        ptx_out_free(&po);
        return -1;
    }
#endif

    pthread_mutex_lock(&T_mu);
    tloc s;
    int rc = t_locate(&t, src, t.from, &s);
    if (!rc && s.kind == TK_FILE) rc = t_run_file(&t, &s);
    else if (!rc && s.kind == TK_FOLDER) rc = t_run_folder(&t);
    else if (!rc) rc = t_err(&t, PE_NOT_FOUND, "the source does not exist");
    pthread_mutex_unlock(&T_mu);

    fj_buf b = {0};
    if (rc) {
        if (t.has_res) {
            fb_puts(&x->e.extra, ",\"transfer\":");
            t_view(&t, &x->e.extra);
        }
    } else {
        t_view(&t, &b);
    }
    for (size_t i = 0; i < t.nfailed; i++) { free(t.failed[i].path); free(t.failed[i].to); }
    free(t.failed);
    for (size_t i = 0; i < t.nremaining; i++) free(t.remaining[i]);
    free(t.remaining);
    free(t.source_left);
    fb_free(&t.first.extra);
    if (rc) { fb_free(&b); return -1; }
    return send_buf(x, 200, &b) ? -2 : 1;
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
        if (is_method(x, "GET")) return download(x, dir, rt->path);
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
    case RK_TRANSFER: rc = transfer(x, dir, body); break;
    default: rc = he_set(&x->e, 500, "internal_error", "unrouted request"); break;
    }
    fj_free(body);
    free(text);
    if (rc == 1) return 0;
    if (rc == -2) return -1;
    return send_err(x);
}

/* ---------------- entry point ---------------- */

/* admin.go isAdminFileDownload: a GET whose route is a file of the user API (resolveFileRoute
 * kind "file"); okdiskd lets it through without X-OKDisk-Admin (a browser download link). Every
 * other gate (Host, Origin, Sec-Fetch-Site, the store checks) still applies. */
int files_admin_download(const ok_request *req) {
    const char *p = ok_req_path(req), *m = ok_req_method(req);
    if (!p || !m || strcmp(m, "GET") || strncmp(p, "/admin/files/v1/", 16)) return 0;
    herr e = {0};
    route rt;
    int found = resolve(&e, p + strlen("/admin/files"), &rt);
    fb_free(&e.extra);
    return found == 1 && rt.kind == RK_FILE;
}

int files_handle(app *a, const ok_request *req, ok_response *res) {
    const char *p = ok_req_path(req);
    int area;
    if (!strncmp(p, "/v1/", 4)) area = AREA_USER;
    else if (!strcmp(p, "/admin/files") || !strncmp(p, "/admin/files/", 13)) area = AREA_ADMIN_FILES;
    else return 1;
    /* main.c already refused these without the admin header; a module never relies on that. */
    if (area == AREA_ADMIN_FILES && !files_admin_download(req) && app_require_admin(req, res)) return 0;
    fx x = {.a = a, .req = req, .res = res, .method = ok_req_method(req), .area = area};
    if (!x.method) x.method = "";
    int rc;
    if (is_method(&x, "OPTIONS")) { /* userapi.go: before any other check (main.c does it too) */
        he_set(&x.e, 405, "method_not_allowed", "OPTIONS is not allowed");
        rc = send_err(&x);
        goto done;
    }
    const char *rel = area == AREA_ADMIN_FILES ? p + strlen("/admin/files") : p;
    route rt;
    int found = 0;
    herr route_err = {0};
    if (!strncmp(rel, "/v1/", 4)) found = resolve(&route_err, rel, &rt);
    int body_allowed;
    if (is_method(&x, "DELETE")) body_allowed = found == 1 && rt.kind == RK_FOLDERS;
    else body_allowed = !is_method(&x, "GET") && !is_method(&x, "HEAD");
    if (framing(&x, body_allowed) || (area == AREA_USER && user_gate(&x))) {
        rc = send_err(&x);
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
        x.e.allow = ROUTE_METHODS[rt.kind];
        rc = send_err(&x);
        goto done;
    }
    if (area == AREA_USER && !is_method(&x, "GET") && !is_method(&x, "HEAD") && !app_writes_enabled(a)) {
        he_set(&x.e, 403, "writes_disabled",
               "writes through /v1 need the fixture write opt-in (ROOT/" APP_WRITABLE_MARKER ")");
        rc = send_err(&x);
        goto done;
    }
    rc = files_dispatch(&x, &rt);
done:
    fb_free(&route_err.extra);
    fb_free(&x.e.extra);
    return rc;
}
