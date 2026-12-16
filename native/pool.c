/* pool.c - shared directories (pools) of the native OKDisk app: the HTTP routes and start-up.
 *
 * A port of linux/pool and the pool parts of linux/server (pools.go, pool_write.go,
 * pool_lifecycle.go, pool_ops.go, pool_disks.go) on the app's okdiskctl. Same state files in the
 * same format, <root>/service/pools.json and <root>/service/pool-ops.json (version 1; a file
 * written here decodes in linux/pool and re-encodes byte for byte), so the state moves between
 * the Go daemon and this module without conversion. A file that exists but cannot be used is
 * never overwritten: pools are then not served (500 pool_registry_unavailable /
 * pool_journal_unavailable) and members stay hidden. Placement (stem, folder group, spread by
 * the same SHA-256 rendezvous hash, spill, reserve), the one-path-one-member rule, hide filters,
 * write gate, journal replay (at start, every OKDISK_POOL_RECONCILE_SECONDS = 30 s, before each
 * request), lifecycle convergence and the drain follow the Go code. Every storage operation is
 * an okdiskctl call (60 s deadline, output bounded); member facts come from `list`/`browse`
 * instead of the in-process probe of linux/dav/core_bridge.c.
 *
 * Module files: pool.c (routes, start-up), pool_engine.c (steps, replay, folder and whole-pool
 * operations), pool_drain.c (drain), pool_forget.c (forget lost disk, lists of lost files),
 * pool_rebuild.c (a lost pools.json rebuilt from the catalog), pool_bin.c (pool-bin.json bin
 * groups and the bin of shared directories), pool_status.c (status/insights grouping),
 * pool_view.c (facts, placement, resolution), pool_state.c (state, locking, hook), pool_write.c
 * (in-place file changes, SETATTR), pool_reg.c / pool_journal.c (formats), pool_cli.c,
 * pool_json.c, pool_util.c, pool_testroutes.c (test builds only); entry points in pool_api.h.
 * See native/POOL.md.
 *
 * Routes (user API, its admin mirror /admin/files/v1/... with X-OKDisk-Admin: 1, admin API):
 *   GET  /v1/dirs                          plain directories (members hidden) and live pools
 *   POST /v1/dirs  {"mode":"shared",...}   create a pool (201); POST /api/dirs (200)
 *   PATCH|DELETE /v1/dirs/<pool>           rename / scheduled delete
 *   GET  /v1/dirs/<pool>/browse?path=P, /files, /capacity
 *   GET|PUT|DELETE /v1/dirs/<pool>/files/<path>  (Idempotency-Key, If-None-Match: *,
 *        X-OKDisk-Attrs, X-Content-SHA256, X-OkDisk-Group)
 *   PATCH /v1/dirs/<pool>/files/<path>      (X-OKDisk-Offset, X-OKDisk-Offset-If-Generation,
 *        X-OKDisk-Size; on the member holding the file: pool_write.c)
 *   POST /v1/dirs/<pool>/attrs              (SETATTR of a file or folder: pool_write.c)
 *   POST|PATCH|DELETE /v1/dirs/<pool>/folders, POST /rmdir, POST /move
 *   GET  /api/pools, /api/pools/ops, /api/pools/check, /api/pools/<id>, /api/pools/<id>/drain
 *   POST /api/pools/<id>/{rename,delete,restore,purge,members,drain,drain/cancel,forget}
 *   GET  /api/pools/lost-files, /api/pools/lost-files/<name>, /api/pools/<id>/lost-files
 * Other requests return 1 untouched; POST /v1/dirs and PATCH /v1/dirs/<plain> are only answered
 * here to refuse a name in the pool namespace (409 exists, 400 for ".okdisk-pool/").
 *
 * Limits (fail closed, never faked):
 *   - .../transfer between directories is files.c's route; with a shared directory at either
 *     end pool_transfer.c runs it. Single-pool WebDAV/direct writes go through pool_share_write.c
 *     (cross-top-level WebDAV MOVE/COPY with a shared directory on either side stays 405). admin.c
 *     calls pool_api.h's grouping and bin entry points. The CLI-based probe costs one `list` per
 *     member per decision.
 *   - while a lost pools.json cannot be rebuilt yet (catalog unreadable or not usable), pool
 *     creation is refused (503) and pool bin items count as unknown (okdiskd goes on with an
 *     empty registry).
 *   - every 503 carries Retry-After: 30.
 *   - uploads and downloads are staged in RUN/pool (RUN = the process's own mkdtemp directory
 *     a->run_tmp; created exclusively, never cleared) under the shared transfer budget and live
 *     app_transfer_limit(a); `capacity` uses files_capacity_args (falling back to live
 *     app_disk_reserve / app_max_temp_bytes / app_transfer_limit).
 *   - one write mutex (a->data_mu) for all pools; a hung okdiskctl holds it up to 60 s.
 * Integration: call pool_recover once before serving and pool_handle first for /v1/dirs,
 * /admin/files/v1/dirs, /api/dirs and /api/pools; GET /v1/dirs is answered here entirely.
 * ok_req_path is taken as the raw (percent-encoded) path without the query; drains run through
 * a->jobs (without it they stay pending); the reconciler is a detached thread. */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "pool_api.h"
#include "pool_int.h"
#ifdef NATIVE_HAVE_FILES
#include "pool_transfer.h"
#endif

#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>

#define MAX_JSON_BODY (64 * 1024) /* Go MaxJSONBody */
#define HDR_MAX 512

static void pool_sha_hex(const unsigned char d[32], char hex[65])
{
    static const char hx[] = "0123456789abcdef";
    for (int i = 0; i < 32; i++) {
        hex[i * 2] = hx[d[i] >> 4];
        hex[i * 2 + 1] = hx[d[i] & 15];
    }
    hex[64] = '\0';
}

/* ---------------- replies ---------------- */

static int reply_buf(ok_response *res, int status, pj_buf *b)
{
    char *s = pb_take(b, NULL);
    if (!s) return app_error(res, 500, "internal_error", "out of memory") == 0 ? 0 : -1;
    int rc = app_json(res, status, s);
    free(s);
    return rc == 0 ? 0 : -1;
}

/* Retry-After: 30 (linux/pool RetryAfterSeconds) on every 503 of the module, as the Go routes. */
static int retry_after(ok_response *res, int status)
{
    return status == 503 && ok_res_header(res, "Retry-After", "30") ? -1 : 0;
}

static int reply_err(ok_response *res, const perr *e)
{
    int status = e->status ? e->status : 500;
    const char *code = e->code[0] ? e->code : "internal_error";
    if (!e->extra) return app_error(res, status, code, e->msg[0] ? e->msg : code) == 0 && !retry_after(res, status) ? 0 : -1;
    pj_buf b;
    pb_init(&b);
    pb_c(&b, '{');
    pb_kstr(&b, "error", code);
    pb_kstr(&b, "message", e->msg[0] ? e->msg : code);
    pb_s(&b, e->extra);
    pb_c(&b, '}');
    return reply_buf(res, status, &b) == 0 && !retry_after(res, status) ? 0 : -1;
}

static int reply_code(ok_response *res, int status, const char *code, const char *msg)
{
    return app_error(res, status, code, msg) == 0 && !retry_after(res, status) ? 0 : -1;
}

static int reply_perr(ok_response *res, perr *e)
{
    int rc = reply_err(res, e);
    perr_clear(e);
    return rc;
}

/* ---------------- requests ---------------- */

/* 1 present once, 0 absent, -1 repeated / too long / invalid. */
static int header(const ok_request *req, const char *name, char *out, size_t cap)
{
    switch (ok_req_header(req, name, out, cap)) {
    case OK_PARAM_OK: return 1;
    case OK_PARAM_MISSING: out[0] = '\0'; return 0;
    default: out[0] = '\0'; return -1;
    }
}

static void trim(char *s)
{
    size_t n = strlen(s), i = 0;
    while (n && (s[n - 1] == ' ' || s[n - 1] == '\t')) s[--n] = '\0';
    while (s[i] == ' ' || s[i] == '\t') i++;
    if (i) memmove(s, s + i, n - i + 1);
}

/* Sec-Fetch-Site and, for admin routes, X-OKDisk-Admin: 1 (linux/server/admin.go). */
static int request_checks(const ok_request *req, ok_response *res, int admin, int *done)
{
    char v[HDR_MAX];
    *done = 0;
    int h = header(req, "Sec-Fetch-Site", v, sizeof v);
    if (h < 0 || (h == 1 && v[0] && strcmp(v, "none") && strcmp(v, "same-origin"))) {
        *done = 1;
        return reply_code(res, 403, "cross_site_request", "cross_site_request");
    }
    if (admin) {
        h = header(req, "X-OKDisk-Admin", v, sizeof v);
        if (h == 1) trim(v);
        if (h != 1 || strcmp(v, "1") != 0) {
            *done = 1;
            return reply_code(res, 403, "admin_header_required", "API requests must send the header 'X-OKDisk-Admin: 1'");
        }
    }
    return 0;
}

static int read_body(const ok_request *req, char **out, size_t *len, size_t max)
{
    int fd = ok_req_body_fd(req);
    size_t n = ok_req_body_size(req);
    *out = NULL;
    *len = 0;
    if (fd < 0 || n == 0) return 0;
    if (n > max) return 1;
    char *buf = malloc(n + 1);
    if (!buf) return -1;
    size_t got = 0;
    while (got < n) {
        ssize_t r = pread(fd, buf + got, n - got, (off_t)got);
        if (r < 0 && errno == EINTR) continue;
        if (r <= 0) {
            free(buf);
            return -1;
        }
        got += (size_t)r;
    }
    buf[n] = '\0';
    *out = buf;
    *len = n;
    return 0;
}

/* A JSON object body (ReadJSONBody). On failure the reply is set and *obj is NULL. */
static int json_body(const ok_request *req, ok_response *res, int allow_empty, pj_val **obj)
{
    char ct[HDR_MAX], *raw;
    size_t n;
    *obj = NULL;
    if (ok_req_body_size(req) == 0) {
        if (allow_empty) {
            *obj = pj_parse("{}", 2, NULL, 0);
            return 0;
        }
        return reply_code(res, 400, "invalid_json", "request body is required");
    }
    int rc = read_body(req, &raw, &n, MAX_JSON_BODY);
    if (rc == 1) return reply_code(res, 413, "too_large", "JSON body too large");
    if (rc != 0) return reply_code(res, 400, "invalid_json", "truncated request body");
    if (header(req, "Content-Type", ct, sizeof ct) != 1) ct[0] = '\0';
    char *semi = strchr(ct, ';');
    if (semi) *semi = '\0';
    trim(ct);
    for (char *c = ct; *c; c++)
        if (*c >= 'A' && *c <= 'Z') *c = (char)(*c - 'A' + 'a');
    if (strcmp(ct, "application/json") != 0) {
        free(raw);
        return reply_code(res, 415, "unsupported_media_type", "Content-Type must be application/json");
    }
    pj_val *v = pj_parse(raw, n, NULL, 0);
    free(raw);
    if (!v || v->t != PJ_OBJ) {
        pj_free(v);
        return reply_code(res, 400, "invalid_json", "request body must be a JSON object");
    }
    *obj = v;
    return 0;
}

/* cleanPath of linux/server/files.go: one leading/trailing '/' tolerated, segments checked, no
 * leading '-'. Returns NULL with why set. */
static const char *clean_path(const char *s, char *out, size_t cap, int allow_root, const char **why)
{
    *why = NULL;
    if (!s) {
        *why = "must be a string";
        return NULL;
    }
    size_t n = strlen(s);
    if (n && s[0] == '/') s++, n--;
    if (n && s[n - 1] == '/') n--;
    if (n >= cap || n > POOL_MAX_PATH) {
        *why = "invalid path";
        return NULL;
    }
    memcpy(out, s, n);
    out[n] = '\0';
    if (!n) {
        if (allow_root) return out;
        *why = "is required";
        return NULL;
    }
    if (!pj_utf8_valid(out, n) || !pool_valid_path(out) || out[0] == '-') {
        *why = "invalid path";
        return NULL;
    }
    return out;
}

static int body_path(ok_response *res, const pj_val *body, const char *key, char *out, size_t cap, int *done)
{
    const char *why;
    const pj_val *v = pj_get(body, key);
    *done = 0;
    if (!v || v->t != PJ_STR) {
        *done = 1;
        char msg[96];
        snprintf(msg, sizeof msg, "%s must be a string", key);
        return reply_code(res, 400, "invalid_argument", msg);
    }
    if (!clean_path(pj_str(v), out, cap, 0, &why)) {
        *done = 1;
        char msg[96];
        snprintf(msg, sizeof msg, "%s: %s", key, why);
        return reply_code(res, 400, "invalid_path", msg);
    }
    return 0;
}

static int hexval(char c)
{
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
}

/* Strict percent-decoding of a URL file path, segment by segment (linux/server/files.go): valid
 * escapes, valid UTF-8, and no decoded segment may contain '/' or '\\'. */
static int pct_decode(const char *s, char *out, size_t cap)
{
    size_t o = 0, seg = 0;
    for (size_t i = 0; s[i]; i++) {
        if (o + 1 >= cap) return -1;
        if (s[i] == '/') {
            out[o++] = '/';
            seg = o;
            continue;
        }
        char c = s[i];
        if (c == '%') {
            int h = hexval(s[i + 1]), l = h < 0 ? -1 : hexval(s[i + 2]);
            if (h < 0 || l < 0) return -1;
            c = (char)(h * 16 + l);
            i += 2;
            if (c == '/' || c == '\\' || c == '\0') return -1;
        }
        out[o++] = c;
    }
    out[o] = '\0';
    (void)seg;
    return pj_utf8_valid(out, o) ? 0 : -1;
}

/* ---------------- JSON views ---------------- */

static void op_view(pj_buf *b, const pool_op *op, const pool_def *p, int admin)
{
    pb_c(b, '{');
    pb_kstr(b, "id", op->id);
    pb_kstr(b, "kind", op->kind);
    pb_kstr(b, "state", op_status_name(pool_op_status(op)));
    pb_kint(b, "pending", (long long)op_pending(op));
    pb_key(b, "members");
    pb_c(b, '[');
    for (size_t i = 0; i < op->ns; i++) {
        const pool_step *s = &op->s[i];
        pb_sep(b);
        pb_c(b, '{');
        pb_kstr(b, "action", s->action);
        pb_kstr(b, "state", s->done ? "done" : "pending");
        const pool_member *m = p ? pool_member_by_dir(p, s->dir_id) : NULL;
        if (m) pb_kint(b, "seq", m->seq);
        if (s->trash_id[0]) pb_kstr(b, "trash_id", s->trash_id);
        if (!s->done && s->error_code && *s->error_code) pb_kstr(b, "waiting_for", s->error_code);
        if (admin) {
            pb_kstr(b, "dir", s->dir_id);
            pb_key(b, "args");
            if (!s->args.n) {
                pb_s(b, "null");
            } else {
                pb_c(b, '{');
                for (size_t k = 0; k < s->args.n; k++) pb_kstr(b, s->args.kv[k].k, s->args.kv[k].v);
                pb_c(b, '}');
            }
            pb_kint(b, "attempts", s->attempts);
            if (s->has_hide) pb_kstr(b, "hide", s->hide ? s->hide : "");
            if (s->result && *s->result) pb_kstr(b, "result", s->result);
            if (s->error && *s->error) pb_kstr(b, "error", s->error);
            if (s->updated) pb_kint(b, "updated", s->updated);
        }
        pb_c(b, '}');
    }
    pb_c(b, ']');
    if (admin) {
        pb_kstr(b, "pool", op->pool);
        pb_key(b, "args");
        if (!op->args.n) {
            pb_s(b, "null");
        } else {
            pb_c(b, '{');
            for (size_t k = 0; k < op->args.n; k++) pb_kstr(b, op->args.kv[k].k, op->args.kv[k].v);
            pb_c(b, '}');
        }
        pb_kint(b, "created", op->created);
        pb_kbool(b, "ordered", op->ordered);
        if (op->finished) pb_kint(b, "finished", op->finished);
        if (p) pb_kstr(b, "pool_name", p->name);
    }
    pb_c(b, '}');
}

static void op_view_str(perr *e, const pool_op *op, const pool_def *p)
{
    pj_buf b;
    pb_init(&b);
    op_view(&b, op, p, 0);
    char *s = pb_take(&b, NULL);
    if (s) perr_extra(e, "operation", s);
    free(s);
}

void pool_journal_view(pj_buf *b)
{
    pool_jr pend;
    int pending = 0, waiting = 0, stuck = 0;
    pthread_mutex_lock(&S.mu);
    int loaded = S.jr_loaded, corrupt = S.jr_corrupt;
    char err[600], path[POOL_PATHBUF];
    pool_cpy(err, sizeof err, S.jr_err);
    pool_cpy(path, sizeof path, S.jr_path);
    long long last = S.last_reconcile;
    int every = S.reconcile_seconds;
    pthread_mutex_unlock(&S.mu);
    pb_c(b, '{');
    pb_kstr(b, "path", path);
    pb_kbool(b, "loaded", loaded);
    pb_kint(b, "reconcile_interval_seconds", every);
    if (!loaded) {
        pb_kstr(b, "error", err);
        pb_kbool(b, "corrupt", corrupt);
        pb_c(b, '}');
        return;
    }
    if (sys_jr_pending(NULL, &pend) == 0) {
        for (size_t i = 0; i < pend.n; i++) {
            pending++;
            pool_opstatus st = pool_op_status(&pend.ops[i]);
            if (st == OPST_WAITING) waiting++;
            else if (st == OPST_STUCK) stuck++;
        }
        jr_free(&pend);
    }
    pb_kint(b, "pending", pending);
    pb_kint(b, "waiting", waiting);
    pb_kint(b, "stuck", stuck);
    if (last) pb_kint(b, "last_reconcile", last);
    pb_c(b, '}');
}

void pool_registry_view(pj_buf *b)
{
    pthread_mutex_lock(&S.mu);
    pb_c(b, '{');
    pb_kstr(b, "path", S.reg_path);
    pb_kbool(b, "loaded", S.reg_loaded);
    if (!S.reg_loaded) {
        pb_kstr(b, "error", S.reg_err);
        pb_kbool(b, "corrupt", S.reg_corrupt);
    }
    if (S.fenced) {
        pb_kbool(b, "writes_refused", 1);
        pb_kstr(b, "write_error", S.fence_err);
    }
    pthread_mutex_unlock(&S.mu);
    rebuild_view(b);
    pb_c(b, '}');
}

/* The lifecycle answer of linux/server/pool_lifecycle.go (lifecycleResult). BEFORE (optional):
 * the pool as it was, for the name and member seqs of a pool that is gone afterwards (purge).
 * TRASH_IDS: Delete's "trash_ids" (the members' bin items). */
static int lifecycle_reply(ok_response *res, int status, const char *pool_id, const pool_jr *ops, int pending, int removed,
                           const char *old_name, const perr *deferred, const char *warnings_json, int admin,
                           const pool_def *before, int trash_ids)
{
    pool_def p;
    int have = !removed && sys_pool(pool_id, &p) == 0;
    pj_buf b;
    pb_init(&b);
    pb_c(&b, '{');
    pb_kbool(&b, "ok", 1);
    pb_kstr(&b, "id", pool_id);
    pb_kstr(&b, "mode", "shared");
    if (removed) {
        pb_kstr(&b, "state", "purged");
        pb_kbool(&b, "removed", 1);
        if (before) pb_kstr(&b, "name", before->name);
    } else if (have) {
        pb_kstr(&b, "name", p.name);
        pb_kstr(&b, "state", pool_state_name(p.state));
        pb_kint(&b, "members", (long long)p.nm);
        if (p.has_deleted_at) pb_kint(&b, "deleted_at", p.deleted_at);
    }
    pb_kint(&b, "pending_members", pending);
    pb_key(&b, "operations");
    pb_c(&b, '[');
    for (size_t i = 0; ops && i < ops->n; i++) {
        pb_sep(&b);
        op_view(&b, &ops->ops[i], have ? &p : before, admin);
    }
    pb_c(&b, ']');
    if (trash_ids) {
        pb_key(&b, "trash_ids");
        pb_c(&b, '[');
        for (size_t i = 0; have && i < p.nm; i++)
            if (p.m[i].trash_id[0]) {
                pb_sep(&b);
                pb_str(&b, p.m[i].trash_id);
            }
        pb_c(&b, ']');
    }
    if (old_name) pb_kstr(&b, "old_name", old_name);
    if (deferred && deferred->kind != PK_NONE) pb_kstr(&b, "deferred", deferred->msg);
    if (warnings_json) {
        pb_key(&b, "warnings");
        pb_s(&b, warnings_json);
    }
    pb_c(&b, '}');
    if (have) pool_def_free(&p);
    return reply_buf(res, status, &b);
}

/* ---------------- classification of a directory id ---------------- */

enum { C_PLAIN, C_POOL, C_NOT_SERVED, C_MEMBER };

/* Live plain directories already looked up by name (guarded by S.mu). */
static char plain_cache[256][POOL_ID_LEN + 1];
static size_t plain_next;

static int classify(const char *id, pool_def *pool, perr *e)
{
    memset(pool, 0, sizeof *pool);
    pthread_mutex_lock(&S.mu);
    int ready = S.ready, r = -1;
    if (ready) {
        pool_def *p = reg_find(&S.reg, id);
        if (p) {
            r = p->state == PS_LIVE ? C_POOL : C_NOT_SERVED;
            if (r == C_POOL && pool_def_clone(p, pool) != 0) r = -2;
        } else if (reg_by_member(&S.reg, id, NULL)) {
            r = C_MEMBER;
        }
    }
    for (size_t i = 0; r < 0 && i < sizeof plain_cache / sizeof plain_cache[0]; i++)
        if (!strcmp(plain_cache[i], id)) r = C_PLAIN;
    pthread_mutex_unlock(&S.mu);
    if (r == -2) return perr_set(e, PK_INTERNAL, "out of memory");
    if (r >= 0) return r;
    /* By name too: members the registry does not list (an interrupted creation, a lost or
     * corrupt registry) are never addressable. A live directory with an ordinary name is
     * remembered as plain (directory ids are never reused), so the plain routes pay this
     * `status` once per directory. */
    pcatalog c;
    if (catalog_load(&c, e) != 0) return -1;
    const char *lists[] = { "dirs", "trashed_dirs", "purged_dirs" };
    int cls = C_PLAIN, live_plain = 0;
    for (int k = 0; k < 3 && cls == C_PLAIN; k++) {
        const pj_val *a = pj_get(c.doc, lists[k]);
        for (size_t i = 0; a && a->t == PJ_ARR && i < a->n; i++) {
            if (strcmp(pj_gets(a->items[i], "id", ""), id) != 0) continue;
            if (pool_reserved_name(pj_gets(a->items[i], "name", ""))) cls = C_MEMBER;
            else if (k == 0) live_plain = 1;
        }
    }
    catalog_free(&c);
    if (cls == C_PLAIN && live_plain) {
        pthread_mutex_lock(&S.mu);
        pool_cpy(plain_cache[plain_next], sizeof plain_cache[0], id);
        plain_next = (plain_next + 1) % (sizeof plain_cache / sizeof plain_cache[0]);
        pthread_mutex_unlock(&S.mu);
    }
    return cls;
}

static int member_dir(const pool_reg *reg, const pj_val *d)
{
    if (pool_reserved_name(pj_gets(d, "name", ""))) return 1;
    return reg && reg_by_member(reg, pj_gets(d, "id", ""), NULL) != NULL;
}

/* "ok" or "degraded" (poolState of linux/server/pools.go). */
static const char *pool_health(const pool_def *p, const pcatalog *c)
{
    if (pool_binned_count(p) > 0) return "degraded";
    for (size_t i = 0; i < p->nm; i++) {
        const pj_val *d = catalog_dir(c, p->m[i].dir_id);
        if (!d || strcmp(pj_gets(d, "state", ""), "ok") != 0 || pj_geti(d, "stores_online", 0) < 1 || pj_getb(d, "latest_unknown"))
            return "degraded";
    }
    return "ok";
}

/* ---------------- GET /v1/dirs ---------------- */

typedef struct dir_row {
    char *name;
    char *json;
} dir_row;

static int cmp_row_name(const void *a, const void *b) { return strcmp(((const dir_row *)a)->name, ((const dir_row *)b)->name); }

static int list_dirs(ok_response *res)
{
    perr e = { 0 };
    pcatalog c;
    pool_reg reg;
    if (catalog_load(&c, &e) != 0) return reply_perr(res, &e);
    int have_reg = sys_reg_snapshot(&reg) == 0;
    char **plain = NULL;
    size_t nplain = 0;
    if (catalog_plain_names(&c, &plain, &nplain) != 0) {
        catalog_free(&c);
        if (have_reg) reg_free(&reg);
        return reply_code(res, 500, "internal_error", "out of memory");
    }
    const pj_val *dirs = pj_get(c.doc, "dirs");
    size_t cap = (dirs && dirs->t == PJ_ARR ? dirs->n : 0) + (have_reg ? reg.n : 0) + 1, n = 0;
    dir_row *rows = calloc(cap, sizeof *rows);
    static const char *const keys[] = { "id", "name", "replicas", "generation", "state", "latest_unknown", NULL };
    for (size_t i = 0; rows && dirs && dirs->t == PJ_ARR && i < dirs->n; i++) {
        const pj_val *d = dirs->items[i];
        if (member_dir(have_reg ? &reg : NULL, d)) continue;
        pj_buf b;
        pb_init(&b);
        pb_c(&b, '{');
        for (int k = 0; keys[k]; k++) {
            const pj_val *v = pj_get(d, keys[k]);
            if (!v) continue;
            pb_key(&b, keys[k]);
            pb_val(&b, v);
        }
        pb_c(&b, '}');
        rows[n].name = strdup(pj_gets(d, "name", ""));
        rows[n].json = pb_take(&b, NULL);
        n++;
    }
    for (size_t i = 0; rows && have_reg && i < reg.n; i++) {
        const pool_def *p = &reg.p[i];
        char served[POOL_MAX_NAME + 16];
        if (p->state != PS_LIVE || !reg_served_name(&reg, p, plain, nplain, served, sizeof served, NULL)) continue;
        const char *health = pool_health(p, &c);
        pj_buf b;
        pb_init(&b);
        pb_c(&b, '{');
        pb_kstr(&b, "id", p->id);
        pb_kstr(&b, "name", served);
        pb_kstr(&b, "mode", "shared");
        pb_kint(&b, "replicas", 1);
        pb_kint(&b, "members", (long long)p->nm);
        pb_kstr(&b, "state", health);
        pb_kbool(&b, "latest_unknown", strcmp(health, "ok") != 0);
        pb_c(&b, '}');
        rows[n].name = strdup(served);
        rows[n].json = pb_take(&b, NULL);
        n++;
    }
    int rc;
    if (!rows) {
        rc = reply_code(res, 500, "internal_error", "out of memory");
    } else {
        qsort(rows, n, sizeof *rows, cmp_row_name);
        pj_buf b;
        pb_init(&b);
        pb_s(&b, "{\"dirs\":[");
        for (size_t i = 0; i < n; i++) {
            if (!rows[i].json) continue;
            pb_sep(&b);
            pb_s(&b, rows[i].json);
        }
        pb_s(&b, "]}");
        rc = reply_buf(res, 200, &b);
    }
    for (size_t i = 0; rows && i < n; i++) {
        free(rows[i].name);
        free(rows[i].json);
    }
    free(rows);
    free_names(plain, nplain);
    catalog_free(&c);
    if (have_reg) reg_free(&reg);
    return rc;
}

/* ---------------- creation ---------------- */

typedef struct create_arg {
    pool_def *p;
} create_arg;

static int create_fn(pool_reg *r, void *arg, perr *e)
{
    create_arg *a = arg;
    pool_def *other = reg_live_by_name(r, a->p->name);
    if (other) return perr_set(e, PK_EXISTS, "name \"%s\" is already used by shared directory %s", a->p->name, other->id);
    pool_def copy;
    if (pool_def_clone(a->p, &copy) != 0 || reg_add(r, &copy) != 0) return perr_set(e, PK_INTERNAL, "out of memory");
    char why[300];
    if (reg_validate(r, why, sizeof why) != 0) return perr_set(e, PK_INVALID, "invalid pool registry: %s", why);
    return 0;
}

/* Removes member directories again (dir-delete, then trash-purge); the ones left are reported. */
static void rollback_members(char ids[][POOL_ID_LEN + 1], size_t n, pj_buf *left, size_t *nleft)
{
    *nleft = 0;
    for (size_t i = n; i-- > 0;) {
        pcli_res r;
        const char *a1[] = { "dir-delete", ids[i], NULL };
        if (core_run(&r, a1) != 0) {
            if (strcmp(r.code, "not_found") != 0) {
                pb_sep(left);
                pb_c(left, '{');
                pb_kstr(left, "dir", ids[i]);
                pb_kstr(left, "trash_id", "");
                char msg[700];
                snprintf(msg, sizeof msg, "dir-delete: %s", r.msg);
                pb_kstr(left, "error", msg);
                pb_c(left, '}');
                (*nleft)++;
            }
            pcli_free(&r);
            continue;
        }
        char trash[POOL_ID_LEN + 1];
        pool_cpy(trash, sizeof trash, pj_gets(r.doc, "trash_id", ""));
        pcli_free(&r);
        const char *a2[] = { "trash-purge", trash, NULL };
        if (core_run(&r, a2) != 0 && strcmp(r.code, "not_found") != 0) {
            pb_sep(left);
            pb_c(left, '{');
            pb_kstr(left, "dir", ids[i]);
            pb_kstr(left, "trash_id", trash);
            char msg[700];
            snprintf(msg, sizeof msg, "trash-purge: %s", r.msg);
            pb_kstr(left, "error", msg);
            pb_c(left, '}');
            (*nleft)++;
        }
        pcli_free(&r);
    }
}

static int create_pool(app *a, ok_response *res, const pj_val *body, int ok_status)
{
    const char *name = pj_str(pj_get(body, "name")), *np;
    const pj_val *stores = pj_get(body, "stores"), *rep = pj_get(body, "replicas");
    perr e = { 0 };
    long long r1;
    if (!name || !*name) return reply_code(res, 400, "invalid_argument", "name (string) is required");
    if (rep && rep->t != PJ_NULL && (!pj_int(rep, &r1) || r1 != 1))
        return reply_code(res, 400, "invalid_argument", "a shared directory keeps one copy: leave replicas out or set it to 1");
    if (name[0] == '-' || strlen(name) > 4096) return reply_code(res, 400, "invalid_argument", "name must not start with '-'");
    if ((np = pool_name_problem(name))) {
        char msg[200];
        snprintf(msg, sizeof msg, "invalid name: %s", np);
        return reply_code(res, 400, "invalid_argument", msg);
    }
    const char *req_ids[256];
    size_t nreq = 0;
    if (stores && stores->t != PJ_NULL) {
        if (stores->t != PJ_ARR || stores->n > 256) return reply_code(res, 400, "invalid_argument", "stores must be a list of store ids");
        for (size_t i = 0; i < stores->n; i++) {
            const char *s = pj_str(stores->items[i]);
            if (!s || !pool_valid_id(s))
                return reply_code(res, 400, "invalid_argument", "stores must be a list of 32-character lowercase hex store ids");
            req_ids[nreq++] = s;
        }
    }
    if (sys_writable(&e) != 0) return reply_perr(res, &e);
    /* A registry that was lost is rebuilt before anything is added to it; while that cannot be
     * decided (the catalog cannot be read or is not usable) nothing is created (fail closed). */
    pool_try_rebuild("create");
    if (rebuild_pending())
        return reply_code(res, 503, "unavailable",
                          "the registry of shared directories was missing and is rebuilt from the catalog first; the catalog cannot be "
                          "used for that now");
    pthread_mutex_lock(&a->data_mu);
    int rc;
    pcli_res ins = { 0 };
    pj_buf warn;
    pb_init(&warn);
    pb_c(&warn, '[');
    char chosen[256][POOL_ID_LEN + 1];
    size_t nch = 0;
    const char *ia[] = { "insights", NULL };
    if (core_do(&ins, &e, ia) != 0) {
        rc = reply_perr(res, &e);
        goto out;
    }
    const pj_val *all = pj_get(ins.doc, "stores");
    size_t nall = all && all->t == PJ_ARR ? all->n : 0;
    if (!nreq) {
        for (size_t i = 0; i < nall && nch < 256; i++)
            if (pj_getb(all->items[i], "online")) pool_cpy(chosen[nch++], sizeof chosen[0], pj_gets(all->items[i], "id", ""));
        if (nch < 2) {
            perr_set(&e, PK_INSUFFICIENT, "a shared directory needs at least 2 online stores, have %zu", nch);
            rc = reply_perr(res, &e);
            goto out;
        }
    } else {
        for (size_t i = 0; i < nreq; i++) {
            for (size_t k = 0; k < i; k++)
                if (!strcmp(req_ids[k], req_ids[i])) {
                    perr_set(&e, PK_INVALID, "invalid argument: store %s is listed twice", req_ids[i]);
                    rc = reply_perr(res, &e);
                    goto out;
                }
            const pj_val *st = NULL;
            for (size_t k = 0; k < nall; k++)
                if (!strcmp(pj_gets(all->items[k], "id", ""), req_ids[i])) st = all->items[k];
            if (!st) {
                perr_set(&e, PK_NOT_FOUND, "not found: store %s is not registered", req_ids[i]);
                rc = reply_perr(res, &e);
                goto out;
            }
            if (!pj_getb(st, "online")) {
                perr_set(&e, PK_UNAVAILABLE, "pool member unavailable: store %s is offline", req_ids[i]);
                rc = reply_perr(res, &e);
                goto out;
            }
            pool_cpy(chosen[nch++], sizeof chosen[0], req_ids[i]);
        }
        if (nch < 2) {
            perr_set(&e, PK_INVALID, "invalid argument: a shared directory needs at least 2 stores");
            rc = reply_perr(res, &e);
            goto out;
        }
    }
    /* stores that share a filesystem are pointed out */
    for (size_t i = 0; i < nch; i++) {
        long long dev_i = -1, dev_k;
        int shares = 0;
        for (size_t k = 0; k < nall; k++)
            if (!strcmp(pj_gets(all->items[k], "id", ""), chosen[i])) {
                dev_i = pj_geti(all->items[k], "fs_dev", -1);
                shares = pj_getb(all->items[k], "shares_filesystem");
            }
        const char *peer = NULL;
        for (size_t j = 0; j < nch && !peer && dev_i >= 0; j++) {
            if (j == i) continue;
            for (size_t k = 0; k < nall; k++)
                if (!strcmp(pj_gets(all->items[k], "id", ""), chosen[j]) && (dev_k = pj_geti(all->items[k], "fs_dev", -2)) == dev_i)
                    peer = chosen[j];
        }
        if (peer || (dev_i < 0 && shares)) {
            char msg[200];
            if (peer) snprintf(msg, sizeof msg, "stores %.32s and %.32s are on the same filesystem", chosen[i], peer);
            else snprintf(msg, sizeof msg, "store %.32s shares its filesystem with another store", chosen[i]);
            pb_sep(&warn);
            pb_c(&warn, '{');
            pb_kstr(&warn, "code", "stores_share_filesystem");
            pb_kstr(&warn, "message", msg);
            pb_c(&warn, '}');
        }
    }
    /* the shared namespace */
    const pj_val *idirs = pj_get(ins.doc, "dirs");
    for (size_t i = 0; idirs && idirs->t == PJ_ARR && i < idirs->n; i++) {
        const char *dn = pj_gets(idirs->items[i], "name", "");
        if (!pool_reserved_name(dn) && !strcmp(dn, name)) {
            perr_set(&e, PK_EXISTS, "name \"%s\" is already used by a directory", name);
            rc = reply_perr(res, &e);
            goto out;
        }
    }
    pool_reg reg;
    if (sys_reg_snapshot(&reg) != 0) {
        perr_set(&e, PK_REGISTRY, "the registry of shared directories is not loaded");
        rc = reply_perr(res, &e);
        goto out;
    }
    pool_def *clash = reg_live_by_name(&reg, name);
    if (clash) {
        perr_set(&e, PK_EXISTS, "name \"%s\" is already used by shared directory %s", name, clash->id);
        reg_free(&reg);
        rc = reply_perr(res, &e);
        goto out;
    }
    pool_def p;
    memset(&p, 0, sizeof p);
    for (int tries = 0;; tries++) {
        if (pool_new_id(p.id) != 0 || tries > 8) {
            reg_free(&reg);
            perr_set(&e, PK_INTERNAL, "pool id: no free id");
            rc = reply_perr(res, &e);
            goto out;
        }
        if (!reg_find(&reg, p.id) && !reg_by_member(&reg, p.id, NULL)) break;
    }
    reg_free(&reg);
    p.name = strdup(name);
    p.created = pool_now();
    p.state = PS_LIVE;
    p.reserve_bytes = POOL_DEFAULT_RESERVE;
    p.next_seq = 1;
    p.m = calloc(nch, sizeof *p.m);
    if (!p.name || !p.m) {
        pool_def_free(&p);
        perr_set(&e, PK_INTERNAL, "out of memory");
        rc = reply_perr(res, &e);
        goto out;
    }
    char created[256][POOL_ID_LEN + 1];
    size_t ncreated = 0;
    int fail_seq = 0;
    const char *fail_store = NULL;
    for (size_t i = 0; i < nch; i++) {
        char mname[300];
        int seq = (int)p.next_seq++;
        if (pool_member_dir_name(p.id, seq, p.name, mname, sizeof mname) != 0) {
            perr_set(&e, PK_INVALID, "invalid name: the member directory name would be invalid");
            fail_seq = seq;
            fail_store = chosen[i];
            break;
        }
        pcli_res r;
        const char *args[] = { "mkdir", mname, "1", chosen[i], NULL };
        if (core_run(&r, args) != 0) {
            perr_cli(&e, &r, "mkdir");
            pcli_free(&r);
            fail_seq = seq;
            fail_store = chosen[i];
            break;
        }
        const char *id = pj_gets(r.doc, "id", "");
        if (!pool_valid_id(id)) {
            pcli_free(&r);
            perr_set(&e, PK_INTERNAL, "core mkdir did not return id");
            fail_seq = seq;
            fail_store = chosen[i];
            break;
        }
        pool_cpy(created[ncreated++], sizeof created[0], id);
        p.m[p.nm].seq = seq;
        pool_cpy(p.m[p.nm].dir_id, sizeof p.m[p.nm].dir_id, id);
        p.nm++;
        pcli_free(&r);
    }
    if (e.kind == PK_NONE) {
        create_arg ca = { &p };
        sys_reg_update(create_fn, &ca, &e);
    }
    if (e.kind != PK_NONE && e.in_doubt) {
        /* pools.json names the new pool (memory follows it): its members are kept, never rolled
         * back, and further changes are refused until a restart (pool_state.c fence_locked). */
        pool_log("ERROR", "creating shared directory \"%s\" (%s): %s; its %zu members are kept", name, p.id, e.msg, ncreated);
        perr_extra(&e, "rolled_back", "false");
        perr_extra(&e, "in_doubt", "true");
        pool_def_free(&p);
        rc = reply_perr(res, &e);
        goto out;
    }
    if (e.kind != PK_NONE) {
        pj_buf left;
        size_t nleft;
        pb_init(&left);
        pb_c(&left, '[');
        rollback_members(created, ncreated, &left, &nleft);
        pb_c(&left, ']');
        char *ls = pb_take(&left, NULL);
        char msg[800];
        snprintf(msg, sizeof msg, "could not create the shared directory: %.700s", e.msg);
        if (fail_seq) {
            size_t l = strlen(msg);
            snprintf(msg + l, sizeof msg - l, " (member %d on store %.32s)", fail_seq, fail_store);
            char fm[120];
            snprintf(fm, sizeof fm, "{\"seq\":%d,\"store\":\"%.32s\"}", fail_seq, fail_store);
            perr_extra(&e, "failed_member", fm);
        }
        pool_cpy(e.msg, sizeof e.msg, msg);
        perr_extra(&e, "rolled_back", nleft ? "false" : "true");
        if (nleft && ls) perr_extra(&e, "leftover_members", ls);
        free(ls);
        if (nleft) pool_log("ERROR", "creating shared directory \"%s\" failed and %zu member directories could not be removed again", name, nleft);
        else pool_log("WARNING", "creating shared directory \"%s\" failed and was rolled back: %s", name, e.msg);
        pool_def_free(&p);
        rc = reply_perr(res, &e);
        goto out;
    }
    pool_log("INFO", "created shared directory \"%s\" (%s) with %zu members", p.name, p.id, p.nm);
    pb_sep(&warn);
    pb_s(&warn, "{\"code\":\"no_redundancy\",\"message\":\"a shared directory keeps a single copy of each file: losing a store loses the files on it\"}]");
    {
        pj_buf b;
        pb_init(&b);
        pb_c(&b, '{');
        pb_kbool(&b, "ok", 1);
        pb_kstr(&b, "id", p.id);
        pb_kstr(&b, "name", p.name);
        pb_kstr(&b, "mode", "shared");
        pb_kint(&b, "replicas", 1);
        pb_kint(&b, "members", (long long)p.nm);
        pb_kstr(&b, "state", "ok");
        pb_key(&b, "stores");
        pb_c(&b, '[');
        for (size_t i = 0; i < nch; i++) {
            pb_sep(&b);
            pb_str(&b, chosen[i]);
        }
        pb_c(&b, ']');
        pb_key(&b, "layout");
        pb_c(&b, '[');
        for (size_t i = 0; i < p.nm; i++) {
            pb_sep(&b);
            pb_fmt(&b, "{\"seq\":%d,\"store\":\"%s\"}", p.m[i].seq, chosen[i]);
        }
        pb_c(&b, ']');
        pb_key(&b, "settings");
        pb_fmt(&b, "{\"group_depth\":%lld,\"reserve_bytes\":%lld}", p.group_depth, p.reserve_bytes);
        char *w = pb_take(&warn, NULL);
        pb_key(&b, "warnings");
        pb_s(&b, w ? w : "[]");
        free(w);
        pb_c(&b, '}');
        pool_def_free(&p);
        pthread_mutex_unlock(&a->data_mu);
        pcli_free(&ins);
        return reply_buf(res, ok_status, &b);
    }
out:
    pb_free(&warn);
    pcli_free(&ins);
    pthread_mutex_unlock(&a->data_mu);
    return rc;
}

/* Plain-directory creation and rename share the namespace with pools (checkPlainDirName). */
static int plain_name_guard(ok_response *res, const char *name, int *done)
{
    *done = 0;
    if (!name) return 0;
    if (pool_reserved_name(name)) {
        *done = 1;
        return reply_code(res, 400, "invalid_argument", "directory names starting with \".okdisk-pool/\" are reserved for shared directories");
    }
    pool_reg reg;
    if (sys_reg_snapshot(&reg) == 0) {
        int clash = reg_live_by_name(&reg, name) != NULL;
        reg_free(&reg);
        if (clash) {
            *done = 1;
            return reply_code(res, 409, "exists", "a shared directory named that already exists");
        }
    }
    return 0;
}

/* POST /v1/dirs and /api/dirs. 1 = not a pool matter. */
static int route_create(app *a, const ok_request *req, ok_response *res, int ok_status, int user)
{
    pj_val *body;
    char *raw;
    size_t n;
    /* Peek at the body without consuming it (the fd is seekable and read with pread). */
    if (read_body(req, &raw, &n, MAX_JSON_BODY) != 0 || !raw) return 1;
    body = pj_parse(raw, n, NULL, 0);
    free(raw);
    if (!body || body->t != PJ_OBJ) {
        pj_free(body);
        return 1;
    }
    const pj_val *mode = pj_get(body, "mode");
    int shared = 0, rc = 1, done;
    if (!mode || mode->t == PJ_NULL) {
        if (pj_get(body, "stores")) rc = reply_code(res, 400, "invalid_argument", "stores can only be chosen with \"mode\": \"shared\"");
    } else if (pj_str(mode) && !strcmp(pj_str(mode), "shared")) {
        shared = 1;
    } else if (pj_str(mode) && !strcmp(pj_str(mode), "replicated")) {
        if (pj_get(body, "stores")) rc = reply_code(res, 400, "invalid_argument", "stores can only be chosen with \"mode\": \"shared\"");
    } else {
        rc = reply_code(res, 400, "invalid_argument", "mode must be \"replicated\" or \"shared\"");
    }
    if (rc == 1 && shared) {
        pj_free(body);
        if (user && (rc = app_require_writes(a, res)) != 0) return rc < 0 ? -1 : 0;
        if (json_body(req, res, 0, &body) != 0 || !body) return 0;
        rc = create_pool(a, res, body, ok_status);
    } else if (rc == 1) {
        int g = plain_name_guard(res, pj_str(pj_get(body, "name")), &done);
        rc = done ? g : 1;
    }
    pj_free(body);
    return rc;
}

/* ---------------- reads ---------------- */

static void unavailable_members_json(pj_buf *b, pview *v, pmem **list, size_t n)
{
    pb_key(b, "unavailable_members");
    pb_c(b, '[');
    for (size_t i = 0; i < n; i++) {
        pb_sep(b);
        pb_c(b, '{');
        if (list[i]->seq) pb_kint(b, "seq", list[i]->seq);
        if (list[i]->store[0]) pb_kstr(b, "store", list[i]->store);
        pb_c(b, '}');
    }
    pb_c(b, ']');
    (void)v;
}

typedef struct lentry {
    const pchild *c;
    const pchild *explicit_c;
    int available;
} lentry;

static int cmp_lentry(const void *x, const void *y)
{
    const lentry *a = x, *b = y;
    if (a->c->folder != b->c->folder) return a->c->folder ? -1 : 1;
    return strcmp(a->c->name, b->c->name);
}

static int route_browse(const ok_request *req, ok_response *res, pool_def *p)
{
    char raw[POOL_MAX_PATH * 3 + 8], folder[POOL_MAX_PATH + 2];
    size_t rn = 0;
    const char *why;
    perr e = { 0 };
    int pr = ok_req_param(req, "path", raw, sizeof raw, &rn);
    if (pr == OK_PARAM_MISSING) raw[0] = '\0';
    else if (pr != OK_PARAM_OK || strlen(raw) != rn) return reply_code(res, 400, "invalid_path", "invalid path");
    if (!clean_path(raw, folder, sizeof folder, 1, &why)) return reply_code(res, 400, "invalid_path", "path: invalid path");
    pview v;
    /* The member listings and the hide filters must belong to one state of the journal (a drain
     * flips a file from one member to another): the read is repeated while the journal changes
     * under it (StableHides). The merge below only reads the cached listings. */
    for (int tries = 1;; tries++) {
        unsigned long long seq0 = sys_jr_seq();
        if (view_open(&v, p, NULL, 0, VIEW_ROOT, STORES_STATUS, 0, &e) != 0) return reply_perr(res, &e);
        for (size_t i = 0; i < v.n; i++)
            if (v.m[i].proof != PF_ERROR && !view_browse(&v, &v.m[i], folder, &e)) {
                view_close(&v);
                return reply_perr(res, &e);
            }
        if (sys_jr_seq() == seq0 || tries >= 8) break;
        view_close(&v);
    }
    pmem *unav[64];
    size_t nunav = 0;
    lentry *ents = NULL;
    size_t n = 0, cap = 0;
    int self = folder[0] ? K_NONE : K_FOLDER, is_file = 0, rc;
    for (size_t i = 0; i < v.n; i++) {
        pmem *m = &v.m[i];
        if (m->proof == PF_ERROR) {
            perr_set(&e, PK_MEMBER_FAILED, "pool member failed its proof: %s%s%s (member %d)", m->err, m->errmsg[0] ? ": " : "",
                     m->errmsg, m->seq);
            rc = reply_perr(res, &e);
            goto out;
        }
        if (m->proof == PF_UNAVAIL && nunav < 64) unav[nunav++] = m;
    }
    for (size_t i = 0; i < v.n; i++) {
        pmem *m = &v.m[i];
        pbrowse *b = view_browse(&v, m, folder, &e);
        if (!b) {
            rc = reply_perr(res, &e);
            goto out;
        }
        if (b->status == 3 && self == K_NONE) is_file = 1;
        if (b->status != 0) continue;
        if (self == K_NONE && is_file) continue; /* the lowest seq decided: a file */
        self = K_FOLDER;
        int proven = m->proof == PF_PROVEN;
        for (size_t k = 0; k < b->n; k++) {
            size_t j;
            for (j = 0; j < n; j++)
                if (!strcmp(ents[j].c->name, b->c[k].name)) break;
            if (j < n) {
                if (!ents[j].c->folder || !b->c[k].folder) continue;
                ents[j].available |= proven;
                if (!ents[j].explicit_c && b->c[k].explicit_) ents[j].explicit_c = &b->c[k];
                continue;
            }
            if (n == cap) {
                cap = cap ? cap * 2 : 32;
                lentry *ne = realloc(ents, cap * sizeof *ne);
                if (!ne) {
                    rc = reply_code(res, 500, "internal_error", "out of memory");
                    goto out;
                }
                ents = ne;
            }
            ents[n].c = &b->c[k];
            ents[n].explicit_c = b->c[k].folder && b->c[k].explicit_ ? &b->c[k] : NULL;
            ents[n].available = proven;
            n++;
        }
    }
    if (self == K_NONE && is_file) {
        rc = reply_code(res, 400, "invalid_argument", "path is a file, not a folder");
        goto out;
    }
    if (self == K_NONE) {
        rc = reply_code(res, 404, "not_found", "folder not found");
        goto out;
    }
    if (n) qsort(ents, n, sizeof *ents, cmp_lentry);
    pj_buf b;
    pb_init(&b);
    pb_c(&b, '{');
    pb_kstr(&b, "dir", p->id);
    pb_kstr(&b, "path", folder);
    pb_kstr(&b, "mode", "shared");
    pb_kbool(&b, "degraded", nunav > 0);
    unavailable_members_json(&b, &v, unav, nunav);
    pb_key(&b, "entries");
    pb_c(&b, '[');
    for (size_t i = 0; i < n; i++) {
        const pchild *c = ents[i].c, *ex = ents[i].explicit_c;
        pb_sep(&b);
        pb_c(&b, '{');
        pb_kstr(&b, "name", c->name);
        char path[POOL_MAX_PATH * 2 + 2];
        snprintf(path, sizeof path, "%s%s%s", folder, folder[0] ? "/" : "", c->name);
        pb_kstr(&b, "path", path);
        pb_kstr(&b, "kind", c->folder ? "folder" : "file");
        pb_kbool(&b, "available", ents[i].available);
        if (!c->folder) {
            pb_kint(&b, "size", c->size);
            pb_kstr(&b, "sha256", c->sha);
            if (c->gen > 0) pb_kint(&b, "generation", c->gen);
            if (c->attrs) {
                pb_key(&b, "attrs");
                pb_s(&b, c->attrs);
            }
        } else if (ex) {
            if (ex->gen > 0) pb_kint(&b, "generation", ex->gen);
            if (ex->attrs) {
                pb_key(&b, "attrs");
                pb_s(&b, ex->attrs);
            }
        }
        pb_c(&b, '}');
    }
    pb_s(&b, "]}");
    rc = reply_buf(res, 200, &b);
out:
    free(ents);
    view_close(&v);
    return rc;
}

static int served_name(const pool_def *p, char *out, size_t cap)
{
    pcatalog c;
    perr e = { 0 };
    pool_reg reg;
    char **plain;
    size_t n;
    pool_cpy(out, cap, p->name);
    if (catalog_load(&c, &e) != 0) {
        perr_clear(&e);
        return 0;
    }
    if (catalog_plain_names(&c, &plain, &n) == 0) {
        if (sys_reg_snapshot(&reg) == 0) {
            pool_def *q = reg_find(&reg, p->id);
            if (q && !reg_served_name(&reg, q, plain, n, out, cap, NULL)) pool_cpy(out, cap, p->name);
            reg_free(&reg);
        }
        free_names(plain, n);
    }
    catalog_free(&c);
    return 0;
}

static int route_list_files(ok_response *res, pool_def *p)
{
    perr e = { 0 };
    pview v;
    char name[POOL_MAX_NAME + 16];
    served_name(p, name, sizeof name);
    if (view_open(&v, p, NULL, 0, VIEW_LIST, STORES_STATUS, 0, &e) != 0) return reply_perr(res, &e);
    pmem *unav[64];
    size_t nunav = 0, total = 0;
    for (size_t i = 0; i < v.n; i++) {
        pmem *m = &v.m[i];
        if (m->proof == PF_ERROR) {
            perr_set(&e, PK_MEMBER_FAILED, "member %d could not be listed: %s", m->seq, m->errmsg[0] ? m->errmsg : m->err);
            view_close(&v);
            return reply_perr(res, &e);
        }
        if (m->proof == PF_UNAVAIL && nunav < 64) unav[nunav++] = m;
        total += m->nfiles;
    }
    typedef struct {
        const prow *r;
        int available;
    } frow;
    frow *rows = calloc(total ? total : 1, sizeof *rows);
    size_t n = 0;
    if (!rows) {
        view_close(&v);
        return reply_code(res, 500, "internal_error", "out of memory");
    }
    /* merge the sorted lists; on a path held twice the lowest seq wins */
    size_t *pos = calloc(v.n ? v.n : 1, sizeof *pos);
    for (;;) {
        const prow *best = NULL;
        size_t bi = 0;
        for (size_t i = 0; pos && i < v.n; i++) {
            if (pos[i] >= v.m[i].nfiles) continue;
            const prow *r = &v.m[i].files[pos[i]];
            if (!best || strcmp(r->path, best->path) < 0) {
                best = r;
                bi = i;
            }
        }
        if (!best) break;
        rows[n].r = best;
        rows[n].available = v.m[bi].proof == PF_PROVEN;
        n++;
        for (size_t i = 0; i < v.n; i++)
            if (pos[i] < v.m[i].nfiles && !strcmp(v.m[i].files[pos[i]].path, best->path) && i != bi) pos[i]++;
        pos[bi]++;
    }
    free(pos);
    pj_buf b;
    pb_init(&b);
    pb_c(&b, '{');
    pb_kstr(&b, "id", p->id);
    pb_kstr(&b, "name", name);
    pb_kstr(&b, "mode", "shared");
    pb_kint(&b, "replicas", 1);
    pb_kbool(&b, "degraded", nunav > 0);
    unavailable_members_json(&b, &v, unav, nunav);
    pb_key(&b, "files");
    pb_c(&b, '[');
    for (size_t i = 0; i < n; i++) {
        pb_sep(&b);
        pb_c(&b, '{');
        pb_kbool(&b, "available", rows[i].available);
        pb_kint(&b, "generation", rows[i].r->gen);
        pb_kstr(&b, "path", rows[i].r->path);
        pb_kstr(&b, "sha256", rows[i].r->sha);
        pb_kint(&b, "size", rows[i].r->size);
        pb_c(&b, '}');
    }
    pb_s(&b, "]}");
    free(rows);
    view_close(&v);
    return reply_buf(res, 200, &b);
}

static int stage_file(char *out, size_t cap, int *fd)
{
    char id[POOL_ID_LEN + 1];
    if (pool_new_id(id) != 0 || snprintf(out, cap, "%s/x-%s", S.tmp, id) >= (int)cap) return -1;
    *fd = open(out, O_RDWR | O_CREAT | O_EXCL | O_CLOEXEC, 0600);
    return *fd < 0 ? -1 : 0;
}

static int route_download(const ok_request *req, ok_response *res, pool_def *p, const char *path)
{
    perr e = { 0 };
    const long long limit = app_transfer_limit(S.a);
    for (int attempt = 1;; attempt++) {
        unsigned long long seq = sys_jr_seq();
        pview v;
        plocated loc;
        if (view_open(&v, p, NULL, 0, VIEW_LIST, STORES_NONE, 0, &e) != 0) return reply_perr(res, &e);
        if (view_locate(&v, path, &loc, &e) != 0) {
            view_close(&v);
            return reply_perr(res, &e);
        }
        if (loc.kind != K_FILE) {
            view_close(&v);
            return reply_code(res, 404, "not_found", "file not found");
        }
        if (!loc.available) {
            view_close(&v);
            return reply_code(res, 503, "replica_unavailable", "the file is on a store that is not available now");
        }
        char dir[POOL_ID_LEN + 1], staged[POOL_PATHBUF + 64];
        long long fsize = loc.file ? loc.file->size : 0;
        pool_cpy(dir, sizeof dir, loc.member->dir);
        view_close(&v);
        if (fsize < 0 || fsize > limit)
            return reply_code(res, 507, "staging_limit", "output exceeds the staging limit");
        int budget_held = 0;
#ifdef NATIVE_HAVE_FILES
        {
            int bst = 0;
            char bcode[64], bmsg[400];
            if (files_transfer_acquire(S.a, fsize, &bst, bcode, sizeof bcode, bmsg, sizeof bmsg) != 0)
                return reply_code(res, bst, bcode, bmsg);
            budget_held = 1;
        }
#endif
        char id[POOL_ID_LEN + 1];
        if (!sys_staging_room(fsize)) {
#ifdef NATIVE_HAVE_FILES
            if (budget_held) files_transfer_release(S.a, fsize);
#endif
            return reply_code(res, 507, "staging_limit", "no staging room for the download");
        }
        if (pool_new_id(id) != 0) {
#ifdef NATIVE_HAVE_FILES
            if (budget_held) files_transfer_release(S.a, fsize);
#endif
            return reply_code(res, 500, "internal_error", "no staging name");
        }
        snprintf(staged, sizeof staged, "%s/get-%s", S.tmp, id);
        pcli_res r;
        const char *args[] = { "get", dir, path, staged, NULL };
        if (core_run(&r, args) != 0) {
            unlink(staged);
#ifdef NATIVE_HAVE_FILES
            if (budget_held) files_transfer_release(S.a, fsize);
#endif
            if (attempt < 4 && sys_jr_seq() != seq) {
                pcli_free(&r);
                continue; /* the file may just have been moved by a drain */
            }
            perr_cli(&e, &r, "");
            pcli_free(&r);
            if (perr_is_core(&e, "not_found")) {
                perr_clear(&e);
                return reply_code(res, 404, "not_found", "file not found");
            }
            return reply_perr(res, &e);
        }
        int proven = pj_getb(r.doc, "index_verified") && pj_getb(r.doc, "head_proven") && !pj_getb(r.doc, "latest_unknown");
        pcli_free(&r);
        if (!proven) {
            unlink(staged);
#ifdef NATIVE_HAVE_FILES
            if (budget_held) files_transfer_release(S.a, fsize);
#endif
            return reply_code(res, 503, "replica_unavailable", "the member holding the file could not be proven current");
        }
        int fd = open(staged, O_RDONLY | O_CLOEXEC);
        unlink(staged);
        struct stat st;
        if (fd < 0 || fstat(fd, &st) != 0 || !S_ISREG(st.st_mode)) {
            if (fd >= 0) close(fd);
#ifdef NATIVE_HAVE_FILES
            if (budget_held) files_transfer_release(S.a, fsize);
#endif
            return reply_code(res, 500, "internal_error", "the staged download could not be opened");
        }
        if ((long long)st.st_size > limit) {
            close(fd);
#ifdef NATIVE_HAVE_FILES
            if (budget_held) files_transfer_release(S.a, fsize);
#endif
            return reply_code(res, 507, "staging_limit", "output exceeds the staging limit");
        }
        int rc = ok_res_file(res, req, fd, "application/octet-stream");
        close(fd);
#ifdef NATIVE_HAVE_FILES
        if (budget_held) files_transfer_release(S.a, fsize);
#endif
        (void)budget_held;
        return rc == 0 ? 0 : -1;
    }
}

/* Go PoolManager.capacity: the object in *b (0), or -1 with *st / *code / *msg. */
static int capacity_build(pool_def *p, pj_buf *out, int *st, const char **code, const char **msg)
{
    perr e = { 0 };
    pview v;
    *st = 503;
    *code = "capacity_unavailable";
    if (view_open(&v, p, NULL, 0, VIEW_ROOT, STORES_INSIGHTS, 0, &e) != 0) {
        perr_clear(&e);
        *msg = "could not query the capacity of the shared directory";
        return -1;
    }
    long long tb = 0, fb = 0, ab = 0, tf = 0, ff = 0, af = 0, largest = 0, reserve = p->reserve_bytes < 0 ? 0 : p->reserve_bytes;
    int answered = 0, avail_members = 0;
#define SAT(a, b) ((b) > 0 && (a) > 0x7fffffffffffffffLL - (b) ? 0x7fffffffffffffffLL : (a) + (b))
    for (size_t i = 0; i < v.n; i++) {
        pmem *m = &v.m[i];
        pcli_res r;
        char up[PATH_MAX], rs[24], bs[24], ss[24];
        long long cap_res = 0, cap_rem = 0;
        app_transfer_capacity_budget(S.a, &cap_res, &cap_rem);
        snprintf(up, sizeof up, "%s", S.tmp);
        snprintf(rs, sizeof rs, "%lld", cap_res);
        snprintf(bs, sizeof bs, "%lld", cap_rem);
        snprintf(ss, sizeof ss, "%lld", app_guarded_write_limit(S.a));
#ifdef NATIVE_HAVE_FILES
        /* the same transfer budget as the user API's capacity (Go: svc.Budget, svc.UploadDir) */
        if (files_capacity_args(S.a, up, sizeof up, rs, bs, ss) != 0) {
            app_transfer_capacity_budget(S.a, &cap_res, &cap_rem);
            snprintf(up, sizeof up, "%s", S.tmp);
            snprintf(rs, sizeof rs, "%lld", cap_res);
            snprintf(bs, sizeof bs, "%lld", cap_rem);
            snprintf(ss, sizeof ss, "%lld", app_guarded_write_limit(S.a));
        }
#endif
        const char *args[] = { "capacity", m->dir, up, rs, bs, ss, NULL };
        if (core_run(&r, args) != 0) {
            int unsupported = !strcmp(r.code, "unknown_command") || !strcmp(r.code, "usage");
            pcli_free(&r);
            if (unsupported) {
                view_close(&v);
                *st = 501, *code = "not_supported", *msg = "the core has no capacity command";
                return -1;
            }
            continue;
        }
        long long mtb = pj_geti(r.doc, "total_bytes", 0), mfb = pj_geti(r.doc, "free_bytes", 0), mab = pj_geti(r.doc, "available_bytes", 0);
        long long mtf = pj_geti(r.doc, "total_files", 0), mff = pj_geti(r.doc, "free_files", 0), maf = pj_geti(r.doc, "available_files", 0);
        pcli_free(&r);
        if (mtb <= 0) continue;
        answered++;
        tb = SAT(tb, mtb);
        fb = SAT(fb, mfb);
        tf = SAT(tf, mtf);
        ff = SAT(ff, mff);
        if (!mem_usable(m, NULL) || m->nonew || mab <= 0 || maf <= 0) continue;
        avail_members++;
        af = SAT(af, maf);
        long long room = m->avail - reserve;
        if (room < 0) room = 0;
        ab = SAT(ab, room);
        long long one = room < mab ? room : mab;
        if (one > largest) largest = one;
    }
    view_close(&v);
    if (!answered) {
        *msg = "no store of the shared directory is available now";
        return -1;
    }
    pj_buf *bp = out;
#define b (*bp)
    pb_c(&b, '{');
    pb_kint(&b, "total_bytes", tb);
    pb_kint(&b, "free_bytes", fb);
    pb_kint(&b, "available_bytes", ab);
    pb_kint(&b, "total_files", tf);
    pb_kint(&b, "free_files", ff);
    pb_kint(&b, "available_files", af);
    pb_kstr(&b, "mode", "shared");
    pb_kint(&b, "largest_file_bytes", largest);
    pb_kint(&b, "members", (long long)p->nm);
    pb_kint(&b, "members_available", avail_members);
    pb_kint(&b, "reserve_bytes", p->reserve_bytes);
    pb_c(&b, '}');
#undef b
    return 0;
}

static int route_capacity(const ok_request *req, ok_response *res, pool_def *p)
{
    const char *q = ok_req_query(req), *code, *msg;
    int st;
    if (q && *q) return reply_code(res, 400, "invalid_argument", "capacity takes no query parameters");
    pj_buf b;
    pb_init(&b);
    if (capacity_build(p, &b, &st, &code, &msg) != 0) {
        free(pb_take(&b, NULL));
        return reply_code(res, st, code, msg);
    }
    return reply_buf(res, 200, &b);
}

/* ---------------- writes ---------------- */

/* Takes a->data_mu and the write gate; *p is refreshed. On failure a->data_mu is released. */
static int begin_write(app *a, pool_def *p, perr *e)
{
    pthread_mutex_lock(&a->data_mu);
    pool_def cur;
    memset(&cur, 0, sizeof cur);
    if (sys_pool(p->id, &cur) != 0 || cur.state != PS_LIVE) {
        pool_def_free(&cur);
        pthread_mutex_unlock(&a->data_mu);
        return perr_set(e, PK_NOT_FOUND, "directory not found");
    }
    pool_def_free(p);
    *p = cur;
    if (engine_write_gate(p, e) != 0) {
        pthread_mutex_unlock(&a->data_mu);
        return -1;
    }
    return 0;
}

/* The core's answer, with the member's id replaced by the pool's. */
static int reply_member_result(ok_response *res, int status, pj_val *doc, const char *member, const char *pool_id)
{
    for (size_t i = 0; doc && doc->t == PJ_OBJ && i < doc->n; i++) {
        if (strcmp(doc->keys[i], "id") || doc->items[i]->t != PJ_STR || strcmp(doc->items[i]->s, member)) continue;
        char *ns = strdup(pool_id);
        if (ns) {
            free(doc->items[i]->s);
            doc->items[i]->s = ns;
            doc->items[i]->slen = strlen(ns);
        }
    }
    pj_buf b;
    pb_init(&b);
    pb_val(&b, doc);
    return reply_buf(res, status, &b);
}

/* Creates the parent folder of path on member when the pool has it on other members only. */
static int ensure_parent_on(pview *v, pmem *member, const char *path, perr *e)
{
    char parent[POOL_MAX_PATH + 1];
    pool_split(path, parent, sizeof parent);
    if (!parent[0]) return 0;
    int in_pool = 0, on_member = 0;
    for (size_t i = 0; i < v->n; i++) {
        pfacts f;
        if (v->m[i].proof == PF_ERROR) return perr_set(e, PK_MEMBER_FAILED, "pool member failed its proof (member %d)", v->m[i].seq);
        if (view_facts(v, &v->m[i], parent, 0, NULL, &f, e) != 0) return -1;
        if (f.kind != K_FOLDER) continue;
        in_pool = 1;
        if (&v->m[i] == member) on_member = 1;
    }
    if (!in_pool || on_member) return 0;
    pcli_res r;
    const char *args[] = { "folder-create", member->dir, parent, NULL };
    if (core_run(&r, args) != 0 && strcmp(r.code, "exists") != 0) {
        perr_cli(e, &r, "folder-create");
        pcli_free(&r);
        return -1;
    }
    pcli_free(&r);
    return 0;
}

static int valid_attrs_tuple(const char *s)
{
    int parts = 0;
    const char *p = s;
    while (1) {
        if (*p == '-') p++;
        if (*p < '0' || *p > '9') return 0;
        while (*p >= '0' && *p <= '9') p++;
        parts++;
        if (*p == ':' && parts < 3) {
            p++;
            continue;
        }
        return *p == '\0' && parts == 3;
    }
}

static int route_upload(app *a, const ok_request *req, ok_response *res, pool_def *p, const char *path)
{
    char inm[HDR_MAX], key[HDR_MAX], attrs[HDR_MAX], digest[HDR_MAX], group_raw[HDR_MAX], group[POOL_MAX_PATH + 2];
    perr e = { 0 };
    int h_inm = header(req, "If-None-Match", inm, sizeof inm), h_key = header(req, "Idempotency-Key", key, sizeof key);
    int h_at = header(req, "X-OKDisk-Attrs", attrs, sizeof attrs), h_dg = header(req, "X-Content-SHA256", digest, sizeof digest);
    int h_gr = header(req, "X-OkDisk-Group", group_raw, sizeof group_raw);
    const char *why;
    if (h_inm < 0 || h_key < 0 || h_at < 0 || h_dg < 0 || h_gr < 0) return reply_code(res, 400, "invalid_argument", "a header is repeated or too long");
    if (h_inm == 1 && strcmp(inm, "*") != 0) return reply_code(res, 400, "invalid_argument", "If-None-Match must be *");
    if (h_key == 1 && (!key[0] || key[0] == '-' || strlen(key) > 200)) return reply_code(res, 400, "invalid_argument", "invalid Idempotency-Key");
    for (const char *c = key; h_key == 1 && *c; c++)
        if ((unsigned char)*c < 0x21 || (unsigned char)*c > 0x7e) return reply_code(res, 400, "invalid_argument", "invalid Idempotency-Key");
    if (h_at == 1 && !valid_attrs_tuple(attrs)) return reply_code(res, 400, "invalid_argument", "X-OKDisk-Attrs must be MODE:ATIME:MTIME");
    if (h_at == 1 && h_key == 1) return reply_code(res, 400, "invalid_argument", "X-OKDisk-Attrs cannot be combined with Idempotency-Key");
    if (h_dg == 1) {
        if (strlen(digest) != 64) return reply_code(res, 400, "invalid_argument", "X-Content-SHA256 must be 64 hex chars");
        for (char *c = digest; *c; c++) {
            if (*c >= 'A' && *c <= 'F') *c = (char)(*c - 'A' + 'a');
            if (!((*c >= '0' && *c <= '9') || (*c >= 'a' && *c <= 'f')))
                return reply_code(res, 400, "invalid_argument", "X-Content-SHA256 must be 64 hex chars");
        }
    }
    group[0] = '\0';
    if (h_gr == 1 && !clean_path(group_raw, group, sizeof group, 0, &why))
        return reply_code(res, 400, "invalid_argument", "X-OkDisk-Group must be a folder path");
    const char *cmd = h_at == 1 ? "create-with-attrs" : h_inm == 1 ? "put-if-absent" : "put";
    int exclusive = h_at == 1 || h_inm == 1;
    const long long limit = app_transfer_limit(a);
    size_t blen = ok_req_body_size(req);
    if ((unsigned long long)blen > (unsigned long long)limit) {
        char msg[96];
        snprintf(msg, sizeof msg, "upload limit is %lld bytes", limit);
        return reply_code(res, 413, "too_large", msg);
    }
    long long size = (long long)blen;
    int budget_held = 0;
#ifdef NATIVE_HAVE_FILES
    {
        int bst = 0;
        char bcode[64], bmsg[400];
        if (files_transfer_acquire(a, size, &bst, bcode, sizeof bcode, bmsg, sizeof bmsg) != 0)
            return reply_code(res, bst, bcode, bmsg);
        budget_held = 1;
    }
#endif
    /* stage the body (outside the write mutex) while hashing on the fly */
    char staged[POOL_PATHBUF], hex[65];
    int sfd;
    if (!sys_staging_room(size) || stage_file(staged, sizeof staged, &sfd) != 0) {
#ifdef NATIVE_HAVE_FILES
        if (budget_held) files_transfer_release(a, size);
#endif
        return reply_code(res, 507, "staging_limit", "the upload could not be staged");
    }
    int bfd = ok_req_body_fd(req);
    if (blen > 0 && bfd < 0) {
        close(sfd);
        unlink(staged);
#ifdef NATIVE_HAVE_FILES
        if (budget_held) files_transfer_release(a, size);
#endif
        return reply_code(res, 400, "incomplete_body", "connection closed before full body");
    }
    pool_sha_ctx sh;
    pool_sha_init(&sh);
    char buf[65536];
    for (size_t off = 0; off < blen;) {
        ssize_t r = pread(bfd, buf, sizeof buf < blen - off ? sizeof buf : blen - off, (off_t)off);
        if (r < 0 && errno == EINTR) continue;
        if (r <= 0) {
            close(sfd);
            unlink(staged);
#ifdef NATIVE_HAVE_FILES
            if (budget_held) files_transfer_release(a, size);
#endif
            return reply_code(res, 400, "incomplete_body", "connection closed before full body");
        }
        for (ssize_t w = 0; w < r;) {
            ssize_t k = write(sfd, buf + w, (size_t)(r - w));
            if (k < 0 && errno == EINTR) continue;
            if (k <= 0) {
                int nospace = errno == ENOSPC || errno == EDQUOT;
                close(sfd);
                unlink(staged);
#ifdef NATIVE_HAVE_FILES
                if (budget_held) files_transfer_release(a, size);
#endif
                return reply_code(res, nospace ? 507 : 500, nospace ? "no_space" : "io_error",
                                  nospace ? "could not stage request body: local storage is full"
                                          : "could not stage request body");
            }
            w += k;
        }
        pool_sha_update(&sh, buf, (size_t)r);
        off += (size_t)r;
    }
    if (fsync(sfd) != 0) {
        int nospace = errno == ENOSPC || errno == EDQUOT;
        close(sfd);
        unlink(staged);
#ifdef NATIVE_HAVE_FILES
        if (budget_held) files_transfer_release(a, size);
#endif
        return reply_code(res, nospace ? 507 : 500, nospace ? "no_space" : "io_error",
                          nospace ? "could not stage request body: local storage is full"
                                  : "could not stage request body");
    }
    close(sfd);
    unsigned char digest_bytes[32];
    pool_sha_final(&sh, digest_bytes);
    pool_sha_hex(digest_bytes, hex);
    if (h_dg == 1 && strcmp(digest, hex) != 0) {
        unlink(staged);
#ifdef NATIVE_HAVE_FILES
        if (budget_held) files_transfer_release(a, size);
#endif
        return reply_code(res, 400, "digest_mismatch", "body does not match X-Content-SHA256");
    }
    if (begin_write(a, p, &e) != 0) {
        unlink(staged);
#ifdef NATIVE_HAVE_FILES
        if (budget_held) files_transfer_release(a, size);
#endif
        return reply_perr(res, &e);
    }
    pview v;
    pplace pl;
    pcli_res r = { 0 };
    int rc;
    if (view_open(&v, p, NULL, 0, VIEW_LIST, STORES_INSIGHTS, 0, &e) != 0) {
        pthread_mutex_unlock(&a->data_mu);
        unlink(staged);
#ifdef NATIVE_HAVE_FILES
        if (budget_held) files_transfer_release(a, size);
#endif
        return reply_perr(res, &e);
    }
    if (view_place(&v, path, size, group[0] ? group : NULL, &pl, &e) != 0) {
        pmem *holder = e.dir[0] ? view_member(&v, e.dir) : NULL;
        if (e.kind == PK_NOSPACE && !strcmp(e.clash, "file_at_path") && (h_key == 1 || exclusive) && holder) {
            perr_clear(&e);
            memset(&pl, 0, sizeof pl);
            pl.member = holder;
            pl.existing = 1;
        } else {
            if (e.kind == PK_CONFLICT && exclusive && !strcmp(e.clash, "folder_at_path")) {
                perr_set(&e, PK_CONFLICT, "a folder exists at that path");
                e.status = 412;
                snprintf(e.code, sizeof e.code, "precondition_failed");
            } else if (e.kind == PK_CONFLICT && exclusive && !strcmp(e.clash, "file_at_ancestor")) {
                perr_set(&e, PK_NOT_DIRECTORY, "a parent of the path is a file");
            }
            goto fail_locked;
        }
    }
    if (!pl.existing && exclusive && ensure_parent_on(&v, pl.member, path, &e) != 0) goto fail_locked;
    char member[POOL_ID_LEN + 1];
    pool_cpy(member, sizeof member, pl.member->dir);
    view_close(&v);
    const char *args[] = { cmd, member, path, staged, h_at == 1 ? attrs : h_key == 1 ? key : NULL, NULL };
    rc = core_run(&r, args);
    pthread_mutex_unlock(&a->data_mu);
    unlink(staged);
#ifdef NATIVE_HAVE_FILES
    if (budget_held) files_transfer_release(a, size);
#endif
    (void)budget_held;
    if (rc != 0) {
        perr_cli(&e, &r, "");
        pcli_free(&r);
        return reply_perr(res, &e);
    }
    int replayed = pj_getb(r.doc, "replayed");
    if (strcmp(cmd, "put-if-absent") != 0 || !replayed) {
        if (strcmp(pj_gets(r.doc, "sha256", hex), hex) != 0 || pj_geti(r.doc, "size", size) != size) {
            pcli_free(&r);
            return reply_code(res, 500, "verification_failed", "core stored different content");
        }
    }
    rc = reply_member_result(res, replayed ? 200 : 201, r.doc, member, p->id);
    pcli_free(&r);
    return rc;
fail_locked:
    view_close(&v);
    pthread_mutex_unlock(&a->data_mu);
    unlink(staged);
#ifdef NATIVE_HAVE_FILES
    if (budget_held) files_transfer_release(a, size);
#endif
    (void)budget_held;
    return reply_perr(res, &e);
}

/* Runs one command on the member that holds the file at path (delete). */
static int route_delete_file(app *a, ok_response *res, pool_def *p, const char *path)
{
    perr e = { 0 };
    if (begin_write(a, p, &e) != 0) return reply_perr(res, &e);
    pview v;
    plocated loc;
    pfacts f;
    int rc;
    if (view_open(&v, p, NULL, 0, VIEW_LIST, STORES_INSIGHTS, 0, &e) != 0 || view_locate(&v, path, &loc, &e) != 0) {
        if (v.m || v.pool.name) view_close(&v);
        pthread_mutex_unlock(&a->data_mu);
        return reply_perr(res, &e);
    }
    if (loc.kind != K_FILE) {
        view_close(&v);
        pthread_mutex_unlock(&a->data_mu);
        return reply_code(res, 404, "not_found", "file not found");
    }
    if (view_facts(&v, loc.member, path, 0, NULL, &f, &e) != 0 || !mem_usable(loc.member, &f)) {
        if (e.kind == PK_NONE)
            perr_set(&e, PK_UNAVAILABLE, "pool member unavailable: the file lives on a member that is not available for writing (member %d)",
                     loc.member->seq);
        view_close(&v);
        pthread_mutex_unlock(&a->data_mu);
        return reply_perr(res, &e);
    }
    char member[POOL_ID_LEN + 1];
    pool_cpy(member, sizeof member, loc.member->dir);
    view_close(&v);
    pcli_res r;
    const char *args[] = { "delete", member, path, NULL };
    rc = core_run(&r, args);
    pthread_mutex_unlock(&a->data_mu);
    if (rc != 0) {
        perr_cli(&e, &r, "");
        pcli_free(&r);
        return reply_perr(res, &e);
    }
    rc = reply_member_result(res, 200, r.doc, member, p->id);
    pcli_free(&r);
    return rc;
}

static int route_folder_create(app *a, const ok_request *req, ok_response *res, pool_def *p)
{
    pj_val *body;
    char path[POOL_MAX_PATH + 2];
    int done;
    perr e = { 0 };
    if (json_body(req, res, 0, &body) != 0 || !body) return 0;
    int rc = body_path(res, body, "path", path, sizeof path, &done);
    if (done) {
        pj_free(body);
        return rc;
    }
    const pj_val *at = pj_get(body, "attrs");
    char tuple[96] = "";
    if (at && at->t != PJ_NULL) {
        if (!pj_str(at) || !valid_attrs_tuple(pj_str(at))) {
            pj_free(body);
            return reply_code(res, 400, "invalid_argument", "attrs must be MODE:ATIME:MTIME");
        }
        pool_cpy(tuple, sizeof tuple, pj_str(at));
    }
    pj_free(body);
    if (begin_write(a, p, &e) != 0) return reply_perr(res, &e);
    pview v;
    pplace pl;
    if (view_open(&v, p, NULL, 0, VIEW_LIST, STORES_INSIGHTS, 0, &e) != 0) {
        pthread_mutex_unlock(&a->data_mu);
        return reply_perr(res, &e);
    }
    if (view_place_folder(&v, path, &pl, &e) != 0) {
        view_close(&v);
        pthread_mutex_unlock(&a->data_mu);
        return reply_perr(res, &e);
    }
    char member[POOL_ID_LEN + 1];
    pool_cpy(member, sizeof member, pl.member->dir);
    view_close(&v);
    pcli_res r;
    const char *args[] = { "folder-create", member, path, tuple[0] ? tuple : NULL, NULL };
    rc = core_run(&r, args);
    pthread_mutex_unlock(&a->data_mu);
    if (rc != 0) {
        perr_cli(&e, &r, "");
        pcli_free(&r);
        return reply_perr(res, &e);
    }
    rc = reply_member_result(res, 201, r.doc, member, p->id);
    pcli_free(&r);
    return rc;
}

/* The answer of a journalled operation (opResult). */
static int op_reply(ok_response *res, const pool_def *p, const pool_op *op, const char *path, const char *new_path, const char *kind)
{
    pj_buf b;
    pb_init(&b);
    pb_c(&b, '{');
    pb_kstr(&b, "id", p->id);
    pb_kstr(&b, "mode", "shared");
    pb_kstr(&b, "path", path);
    if (new_path) pb_kstr(&b, "new_path", new_path);
    if (kind) pb_kstr(&b, "kind", kind);
    pb_key(&b, "trash_ids");
    pb_c(&b, '[');
    for (size_t i = 0; i < op->ns; i++)
        if (op->s[i].done && op->s[i].trash_id[0]) {
            pb_sep(&b);
            pb_str(&b, op->s[i].trash_id);
        }
    pb_c(&b, ']');
    pb_kint(&b, "pending_members", (long long)op_pending(op));
    pb_key(&b, "operation");
    op_view(&b, op, p, 0);
    pb_c(&b, '}');
    return reply_buf(res, 200, &b);
}

static int op_fail(ok_response *res, const pool_def *p, pool_op *op, int wrote, perr *e)
{
    if (wrote && op->ns) {
        pool_op stored;
        if (sys_jr_get(op->id, &stored) == 0) {
            op_view_str(e, &stored, p);
            op_free(&stored);
        }
    }
    op_free(op);
    return reply_perr(res, e);
}

static int route_folder_remove(app *a, const ok_request *req, ok_response *res, pool_def *p, int only_empty)
{
    pj_val *body;
    char path[POOL_MAX_PATH + 2];
    int done, wrote;
    perr e = { 0 };
    pool_op op;
    if (json_body(req, res, 0, &body) != 0 || !body) return 0;
    int rc = body_path(res, body, "path", path, sizeof path, &done);
    pj_free(body);
    if (done) return rc;
    if (begin_write(a, p, &e) != 0) return reply_perr(res, &e);
    rc = only_empty ? engine_rmdir(p, path, &op, &wrote, &e) : engine_delete_folder(p, path, &op, &wrote, &e);
    pthread_mutex_unlock(&a->data_mu);
    if (rc != 0) return op_fail(res, p, &op, wrote, &e);
    rc = op_reply(res, p, &op, path, NULL, NULL);
    op_free(&op);
    return rc;
}

static int route_folder_rename(app *a, const ok_request *req, ok_response *res, pool_def *p)
{
    pj_val *body;
    char path[POOL_MAX_PATH + 2], np[POOL_MAX_PATH + 2];
    int done, wrote, existed;
    perr e = { 0 };
    pool_op op;
    if (json_body(req, res, 0, &body) != 0 || !body) return 0;
    int rc = body_path(res, body, "path", path, sizeof path, &done);
    if (!done) rc = body_path(res, body, "new_path", np, sizeof np, &done);
    pj_free(body);
    if (done) return rc;
    if (!strcmp(path, np)) return reply_code(res, 400, "invalid_argument", "path and new_path are the same");
    if (begin_write(a, p, &e) != 0) return reply_perr(res, &e);
    rc = engine_move_folder(p, path, np, DEST_FREE, 0, &op, &wrote, &existed, &e);
    pthread_mutex_unlock(&a->data_mu);
    if (rc != 0) return op_fail(res, p, &op, wrote, &e);
    rc = op_reply(res, p, &op, path, np, NULL);
    op_free(&op);
    return rc;
}

static int route_move(app *a, const ok_request *req, ok_response *res, pool_def *p)
{
    pj_val *body;
    char from[POOL_MAX_PATH + 2], to[POOL_MAX_PATH + 2];
    int done, wrote, existed;
    perr e = { 0 };
    if (json_body(req, res, 0, &body) != 0 || !body) return 0;
    int rc = body_path(res, body, "path", from, sizeof from, &done);
    if (!done) rc = body_path(res, body, "new_path", to, sizeof to, &done);
    pj_free(body);
    if (done) return rc;
    if (begin_write(a, p, &e) != 0) return reply_perr(res, &e);
    pview v;
    plocated src;
    pfacts sf;
    if (view_open(&v, p, NULL, 0, VIEW_LIST, STORES_INSIGHTS, 0, &e) != 0) {
        pthread_mutex_unlock(&a->data_mu);
        return reply_perr(res, &e);
    }
    if (view_locate(&v, from, &src, &e) != 0) goto fail;
    if (src.kind == K_NONE) {
        perr_set(&e, PK_NOT_FOUND, "move source does not exist");
        goto fail;
    }
    if (src.kind == K_FOLDER) {
        pool_op op;
        view_close(&v);
        rc = engine_move_folder(p, from, to, DEST_REPLACE_EMPTY, 1, &op, &wrote, &existed, &e);
        pthread_mutex_unlock(&a->data_mu);
        if (rc != 0) return op_fail(res, p, &op, wrote, &e);
        rc = op_reply(res, p, &op, from, to, "folder");
        op_free(&op);
        return rc;
    }
    if (view_facts(&v, src.member, from, 0, NULL, &sf, &e) != 0) goto fail;
    if (!mem_usable(src.member, &sf)) {
        perr_set(&e, PK_UNAVAILABLE, "pool member unavailable: the file lives on a member that is not available for writing (member %d)",
                 src.member->seq);
        goto fail;
    }
    /* the destination on every member, available or not */
    pmem *replace = NULL;
    for (size_t i = 0; i < v.n; i++) {
        pfacts f;
        if (view_facts(&v, &v.m[i], to, 0, NULL, &f, &e) != 0) goto fail;
        if (f.file_at_ancestor) {
            perr_set(&e, PK_CONFLICT, "path conflict: a parent of the destination is a file (member %d)", v.m[i].seq);
            goto fail;
        }
    }
    for (size_t i = 0; i < v.n; i++) {
        pfacts f;
        pmem *m = &v.m[i];
        if (view_facts(&v, m, to, 0, NULL, &f, &e) != 0) goto fail;
        if (f.kind == K_FOLDER) {
            perr_set(&e, PK_IS_FOLDER, "path is a folder: a file cannot replace a folder (member %d)", m->seq);
            goto fail;
        }
        if (f.kind != K_FILE || m == src.member) continue;
        if (!mem_usable(m, &f)) {
            perr_set(&e, PK_UNAVAILABLE, "pool member unavailable: the destination exists on a member that is not available for writing (member %d)",
                     m->seq);
            goto fail;
        }
        if (!replace) replace = m;
    }
    if (replace) {
        pool_op op;
        view_close(&v);
        rc = engine_move_file_over(p, from, to, &op, &wrote, &e);
        pthread_mutex_unlock(&a->data_mu);
        if (rc != 0) return op_fail(res, p, &op, wrote, &e);
        rc = op_reply(res, p, &op, from, to, "file");
        op_free(&op);
        return rc;
    }
    if (ensure_parent_on(&v, src.member, to, &e) != 0) goto fail;
    char member[POOL_ID_LEN + 1];
    pool_cpy(member, sizeof member, src.member->dir);
    view_close(&v);
    pcli_res r;
    const char *args[] = { "move", member, from, to, NULL };
    rc = core_run(&r, args);
    pthread_mutex_unlock(&a->data_mu);
    if (rc != 0) {
        perr_cli(&e, &r, "");
        pcli_free(&r);
        return reply_perr(res, &e);
    }
    rc = reply_member_result(res, 200, r.doc, member, p->id);
    pcli_free(&r);
    return rc;
fail:
    view_close(&v);
    pthread_mutex_unlock(&a->data_mu);
    return reply_perr(res, &e);
}

/* ---------------- whole-pool routes ---------------- */

static int do_rename(app *a, ok_response *res, const char *id, const char *name, int admin)
{
    perr e = { 0 }, deferred = { 0 };
    pool_jr ops;
    int pending;
    char old[POOL_MAX_NAME + 1];
    if (!name) return reply_code(res, 400, "invalid_argument", "name (string) is required");
    if (pool_reserved_name(name))
        return reply_code(res, 400, "invalid_argument", "directory names starting with \".okdisk-pool/\" are reserved for shared directories");
    pthread_mutex_lock(&a->data_mu);
    int rc = engine_rename_pool(id, name, old, sizeof old, &ops, &pending, &deferred, &e);
    pthread_mutex_unlock(&a->data_mu);
    if (rc != 0) {
        perr_clear(&deferred);
        return reply_perr(res, &e);
    }
    rc = lifecycle_reply(res, 200, id, &ops, pending, 0, old, &deferred, NULL, admin, NULL, 0);
    jr_free(&ops);
    perr_clear(&deferred);
    return rc;
}

static int do_delete(app *a, ok_response *res, const char *id, int admin)
{
    perr e = { 0 }, deferred = { 0 };
    pool_jr ops;
    int pending;
    pthread_mutex_lock(&a->data_mu);
    int rc = engine_delete_pool(id, &ops, &pending, &deferred, &e);
    pthread_mutex_unlock(&a->data_mu);
    if (rc != 0) return reply_perr(res, &e);
    rc = lifecycle_reply(res, 200, id, &ops, pending, 0, NULL, &deferred, NULL, admin, NULL, 1);
    jr_free(&ops);
    perr_clear(&deferred);
    return rc;
}

static int route_dir(app *a, const ok_request *req, ok_response *res, pool_def *p, const char *method)
{
    if (!strcmp(method, "DELETE")) {
        if (ok_req_body_size(req) > 0) return reply_code(res, 400, "unexpected_body", "DELETE takes no body");
        return do_delete(a, res, p->id, 0);
    }
    if (!strcmp(method, "PATCH")) {
        pj_val *body;
        if (json_body(req, res, 0, &body) != 0 || !body) return 0;
        const pj_val *nv = pj_get(body, "name");
        int rc = nv && nv->t == PJ_STR ? do_rename(a, res, p->id, pj_str(nv), 0)
                                       : reply_code(res, 400, "invalid_argument", "name (string) is required");
        pj_free(body);
        return rc;
    }
    return reply_code(res, 405, "method_not_allowed", "method not allowed");
}

/* ---------------- helpers for pool_write.c (pool_int.h) ---------------- */

int pw_reply_code(ok_response *res, int status, const char *code, const char *msg) { return reply_code(res, status, code, msg); }
int pw_reply_perr(ok_response *res, perr *e) { return reply_perr(res, e); }
int pw_header(const ok_request *req, const char *name, char *out, size_t cap) { return header(req, name, out, cap); }
int pw_json_body(const ok_request *req, ok_response *res, pj_val **obj) { return json_body(req, res, 0, obj); }
int pw_body_path(ok_response *res, const pj_val *body, const char *key, char *out, size_t cap, int *done)
{
    return body_path(res, body, key, out, cap, done);
}
int pw_begin_write(app *a, pool_def *p, perr *e) { return begin_write(a, p, e); }
int pw_reply_member_result(ok_response *res, int status, pj_val *doc, const char *member, const char *pool_id)
{
    return reply_member_result(res, status, doc, member, pool_id);
}
int pw_valid_attrs_tuple(const char *s) { return valid_attrs_tuple(s); }
int pw_stage_file(char *out, size_t cap, int *fd) { return stage_file(out, cap, fd); }

/* The served route of a pool id below /v1/dirs/<id>. */
static int route_pool(app *a, const ok_request *req, ok_response *res, pool_def *p, const char *method, const char *kind,
                      const char *fpath)
{
    engine_before_request(p->id);
    pool_def cur;
    if (sys_pool(p->id, &cur) == 0) {
        if (cur.state != PS_LIVE) {
            pool_def_free(&cur);
            return reply_code(res, 404, "not_found", "directory not found");
        }
        pool_def_free(p);
        *p = cur;
    }
    int get = !strcmp(method, "GET") || !strcmp(method, "HEAD");
    if (!kind) return route_dir(a, req, res, p, method);
    if (!strcmp(kind, "browse") && get) return route_browse(req, res, p);
    if (!strcmp(kind, "files") && !fpath && get) return route_list_files(res, p);
    if (!strcmp(kind, "capacity") && get) return route_capacity(req, res, p);
    if (!strcmp(kind, "files") && fpath) {
        if (get) return route_download(req, res, p, fpath);
        if (!strcmp(method, "PUT")) return route_upload(a, req, res, p, fpath);
        if (!strcmp(method, "DELETE")) {
            if (ok_req_body_size(req) > 0) return reply_code(res, 400, "unexpected_body", "DELETE takes no body");
            return route_delete_file(a, res, p, fpath);
        }
        if (!strcmp(method, "PATCH")) return pool_route_patch(a, req, res, p, fpath);
        return reply_code(res, 405, "method_not_allowed", "method not allowed");
    }
    if (!strcmp(kind, "folders")) {
        if (!strcmp(method, "POST")) return route_folder_create(a, req, res, p);
        if (!strcmp(method, "PATCH")) return route_folder_rename(a, req, res, p);
        if (!strcmp(method, "DELETE")) return route_folder_remove(a, req, res, p, 0);
        return reply_code(res, 405, "method_not_allowed", "method not allowed");
    }
    if (!strcmp(kind, "rmdir") && !strcmp(method, "POST")) return route_folder_remove(a, req, res, p, 1);
    if (!strcmp(kind, "move") && !strcmp(method, "POST")) return route_move(a, req, res, p);
    if (!strcmp(kind, "attrs")) {
        if (!strcmp(method, "POST")) return pool_route_attrs(a, req, res, p);
        return reply_code(res, 405, "method_not_allowed", "method not allowed");
    }
    if (!strcmp(kind, "transfer")) return 1; /* files.c serves the route, pool_transfer.c the run */
    if (!strcmp(kind, "browse") || !strcmp(kind, "files") || !strcmp(kind, "capacity") || !strcmp(kind, "rmdir") || !strcmp(kind, "move"))
        return reply_code(res, 405, "method_not_allowed", "method not allowed");
    return reply_code(res, 404, "not_found", "not_found");
}

/* /v1/dirs... (rest is after "/v1/dirs"). */
static int route_files_api(app *a, const ok_request *req, ok_response *res, const char *method, const char *rest, int admin)
{
    perr e = { 0 };
    if (!rest[0] || !strcmp(rest, "/")) {
        if (!strcmp(method, "GET")) return list_dirs(res);
        if (!strcmp(method, "POST")) return route_create(a, req, res, 201, !admin);
        return 1;
    }
    if (rest[0] != '/') return 1;
    rest++;
    /* The id segment is percent-decoded as files.c decodes it (Go routes on the decoded path):
     * an encoded member id (%61...) must not slip past the member check to files.c. */
    char id[POOL_ID_LEN + 1], seg[3 * POOL_ID_LEN + 1], dec_id[3 * POOL_ID_LEN + 1];
    const char *slash = strchr(rest, '/');
    size_t idl = slash ? (size_t)(slash - rest) : strlen(rest);
    if (idl < POOL_ID_LEN || idl >= sizeof seg) return 1;
    memcpy(seg, rest, idl);
    seg[idl] = '\0';
    if (pct_decode(seg, dec_id, sizeof dec_id) != 0 || strlen(dec_id) != POOL_ID_LEN) return 1;
    memcpy(id, dec_id, POOL_ID_LEN + 1);
    if (!pool_valid_id(id)) return 1;
    pool_def p;
    int cls = classify(id, &p, &e);
    if (cls < 0) return reply_perr(res, &e);
    if (cls == C_MEMBER || cls == C_NOT_SERVED) return reply_code(res, 404, "not_found", "directory not found");
    const char *kind = NULL, *fraw = NULL;
    char kindb[32], fpath[POOL_MAX_PATH + 2];
    if (slash) {
        const char *k = slash + 1, *s2 = strchr(k, '/');
        size_t kl = s2 ? (size_t)(s2 - k) : strlen(k);
        if (kl == 0 || kl >= sizeof kindb) {
            if (cls == C_POOL) pool_def_free(&p);
            return cls == C_POOL ? reply_code(res, 404, "not_found", "not_found") : 1;
        }
        memcpy(kindb, k, kl);
        kindb[kl] = '\0';
        kind = kindb;
        if (s2) fraw = s2 + 1;
    }
    if (cls == C_PLAIN) {
        /* the shared namespace: a plain directory may not take a pool's name */
        if (!kind && !strcmp(method, "PATCH")) {
            char *raw;
            size_t n;
            int done = 0, rc = 1;
            if (read_body(req, &raw, &n, MAX_JSON_BODY) == 0 && raw) {
                pj_val *b = pj_parse(raw, n, NULL, 0);
                if (b && b->t == PJ_OBJ) {
                    int g = plain_name_guard(res, pj_str(pj_get(b, "name")), &done);
                    if (done) rc = g;
                }
                pj_free(b);
                free(raw);
            }
            return rc;
        }
        return 1;
    }
    if (fraw) {
        const char *why;
        char dec[POOL_MAX_PATH * 3 + 2];
        if (!kind || strcmp(kind, "files") != 0) {
            pool_def_free(&p);
            return reply_code(res, 404, "not_found", "not_found");
        }
        if (pct_decode(fraw, dec, sizeof dec) != 0 || !clean_path(dec, fpath, sizeof fpath, 0, &why) || dec[0] == '/') {
            pool_def_free(&p);
            return reply_code(res, 400, "invalid_path", "invalid path");
        }
    }
    /* /v1 mutations of a pool need the fixture write opt-in, as files.c's (the admin mirror is
     * exempt there too). */
    if (!admin && strcmp(method, "GET") && strcmp(method, "HEAD")) {
        int w = app_require_writes(a, res);
        if (w != 0) {
            pool_def_free(&p);
            return w < 0 ? -1 : 0;
        }
    }
    int rc = route_pool(a, req, res, &p, method, kind, fraw ? fpath : NULL);
    pool_def_free(&p);
    return rc;
}

/* ---------------- admin: /api/pools ---------------- */

static void pool_summary(pj_buf *b, const pool_def *p, const pcatalog *c, int have_cat, const pool_reg *reg, char **plain,
                         size_t nplain)
{
    pool_jr pend;
    int pending = 0, waiting = 0, stuck = 0;
    if (sys_jr_pending(p->id, &pend) == 0) {
        for (size_t i = 0; i < pend.n; i++) {
            pending++;
            pool_opstatus st = pool_op_status(&pend.ops[i]);
            if (st == OPST_WAITING) waiting++;
            else if (st == OPST_STUCK) stuck++;
        }
        jr_free(&pend);
    }
    pb_kstr(b, "id", p->id);
    pb_kstr(b, "name", p->name);
    pb_kstr(b, "mode", "shared");
    pb_kint(b, "replicas", 1);
    pb_kstr(b, "state", pool_state_name(p->state));
    pb_kint(b, "created", p->created);
    if (p->has_deleted_at) pb_kint(b, "deleted_at", p->deleted_at);
    pb_key(b, "settings");
    pb_fmt(b, "{\"group_depth\":%lld,\"reserve_bytes\":%lld}", p->group_depth, p->reserve_bytes);
    pb_kint(b, "members", (long long)p->nm);
    if (have_cat) {
        int live = 0, bin = 0, missing = 0;
        for (size_t i = 0; i < p->nm; i++) {
            int w = catalog_where(c, p->m[i].dir_id, NULL);
            if (w == WHERE_LIVE) live++;
            else if (w == WHERE_BIN) bin++;
            else missing++;
        }
        pb_kint(b, "members_live", live);
        pb_kint(b, "members_in_bin", bin);
        pb_kint(b, "members_missing", missing);
        if (p->state == PS_LIVE) {
            pb_kstr(b, "health", pool_health(p, c));
            char served[POOL_MAX_NAME + 16];
            if (reg_served_name(reg, p, plain, nplain, served, sizeof served, NULL)) pb_kstr(b, "served_name", served);
            else pb_knull(b, "served_name");
        }
    }
    pb_kint(b, "pending_operations", pending);
    pb_kint(b, "waiting_operations", waiting);
    pb_kint(b, "stuck_operations", stuck);
    pb_key(b, "actions");
    switch (p->state) {
    case PS_LIVE: pb_s(b, "[\"rename\",\"delete\",\"add_member\"]"); break; /* Go poolActions (drain is per member) */
    case PS_DELETED: pb_s(b, "[\"restore\",\"purge\"]"); break;
    case PS_NEEDS_REVIEW: pb_s(b, "[\"restore\",\"delete\"]"); break;
    default: pb_s(b, "[]");
    }
}

static int cmp_pool_name(const void *x, const void *y)
{
    const pool_def *a = x, *b = y;
    int c = strcmp(a->name, b->name);
    return c ? c : strcmp(a->id, b->id);
}

static int admin_list(ok_response *res)
{
    pool_reg reg;
    pcatalog c = { 0 };
    perr e = { 0 };
    char **plain = NULL;
    size_t nplain = 0;
    /* A registry that was lost shows up here as soon as the catalog can be read (after a promote). */
    if (pool_try_rebuild("request")) engine_reconcile_all("request");
    pj_buf b;
    pb_init(&b);
    pb_c(&b, '{');
    pb_key(&b, "registry");
    pool_registry_view(&b);
    pb_key(&b, "journal");
    pool_journal_view(&b);
    if (sys_reg_snapshot(&reg) != 0) {
        pb_s(&b, ",\"pools\":[]}");
        return reply_buf(res, 200, &b);
    }
    int have_cat = catalog_load(&c, &e) == 0 && catalog_plain_names(&c, &plain, &nplain) == 0;
    if (!have_cat) {
        pb_kstr(&b, "core_error", e.msg);
        perr_clear(&e);
    }
    if (reg.n) qsort(reg.p, reg.n, sizeof *reg.p, cmp_pool_name);
    pb_key(&b, "pools");
    pb_c(&b, '[');
    for (size_t i = 0; i < reg.n; i++) {
        pb_sep(&b);
        pb_c(&b, '{');
        pool_summary(&b, &reg.p[i], &c, have_cat, &reg, plain, nplain);
        pb_c(&b, '}');
    }
    pb_s(&b, "]}");
    free_names(plain, nplain);
    catalog_free(&c);
    reg_free(&reg);
    return reply_buf(res, 200, &b);
}

static int latest_drain(const char *pool_id, pool_op *out)
{
    pool_jr all;
    int found = 0;
    if (sys_jr_all(&all) != 0) return 0;
    for (size_t i = all.n; i-- > 0 && !found;) {
        const pool_op *o = &all.ops[i];
        if (strcmp(o->pool, pool_id) || !drain_is_op(o)) continue;
        if (!op_done(o)) found = op_clone(o, out) == 0;
    }
    for (size_t i = all.n; i-- > 0 && !found;) {
        const pool_op *o = &all.ops[i];
        if (!strcmp(o->pool, pool_id) && drain_is_op(o)) found = op_clone(o, out) == 0;
    }
    jr_free(&all);
    return found;
}

/* The name of a directory anywhere in the catalog (Go catalogFromStatus: dirs, trashed_dirs,
 * purged_dirs), "" when absent. */
static const char *catalog_any_name(const pcatalog *c, const char *dir_id)
{
    static const char *const lists[] = { "dirs", "trashed_dirs", "purged_dirs" };
    for (size_t l = 0; l < sizeof lists / sizeof lists[0]; l++) {
        const pj_val *a = pj_get(c->doc, lists[l]);
        for (size_t i = 0; a && a->t == PJ_ARR && i < a->n; i++)
            if (!strcmp(pj_gets(a->items[i], "id", ""), dir_id)) return pj_gets(a->items[i], "name", "");
    }
    return "";
}

static int admin_detail(ok_response *res, const char *id)
{
    pool_def p;
    pool_reg reg;
    pcatalog c = { 0 };
    perr e = { 0 };
    char **plain = NULL;
    size_t nplain = 0;
    if (sys_pool(id, &p) != 0) return reply_code(res, 404, "not_found", "not_found");
    if (sys_reg_snapshot(&reg) != 0) memset(&reg, 0, sizeof reg);
    int have_cat = catalog_load(&c, &e) == 0 && catalog_plain_names(&c, &plain, &nplain) == 0;
    pj_buf b;
    pb_init(&b);
    pb_c(&b, '{');
    pool_summary(&b, &p, &c, have_cat, &reg, plain, nplain);
    if (!have_cat) pb_kstr(&b, "core_error", e.msg);
    pb_key(&b, "layout");
    pb_c(&b, '[');
    /* One drain or forget at a time, except that a lost disk can be forgotten while a drain is
     * pending (addDiskViews). */
    int disk_busy, disk_forgetting;
    forget_disk_state(p.id, &disk_busy, &disk_forgetting);
    size_t nactive = 0;
    for (size_t i = 0; i < p.nm; i++)
        if (!p.m[i].trash_id[0]) nactive++;
    pj_buf problems;
    pb_init(&problems);
    pb_c(&problems, '[');
    /* Usage per member and each store's state come from `insights` (Go poolDetail); without it
     * the layout still says where every member is. */
    pcli_res ins;
    const char *iargs[] = { "insights", NULL };
    int have_ins = core_run(&ins, iargs) == 0;
    const pj_val *idirs = have_ins ? pj_get(ins.doc, "dirs") : NULL, *istores = have_ins ? pj_get(ins.doc, "stores") : NULL;
    pool_jr pend;
    int have_pend = sys_jr_pending(p.id, &pend) == 0;
    for (size_t i = 0; i < p.nm; i++) {
        const pool_member *m = &p.m[i];
        const char *trash = "";
        int where = have_cat ? catalog_where(&c, m->dir_id, &trash) : WHERE_ABSENT;
        const pj_val *d = have_cat ? catalog_dir(&c, m->dir_id) : NULL;
        const char *wname = where == WHERE_LIVE ? "live" : where == WHERE_BIN ? "bin" : where == WHERE_PURGED ? "purged" : "absent";
        char msg[300];
        msg[0] = 0;
        pb_sep(&b);
        pb_c(&b, '{');
        pb_kint(&b, "seq", m->seq);
        pb_kstr(&b, "dir", m->dir_id);
        pb_kstr(&b, "where", wname);
        /* Go: row["pending_steps"] = owed[dir] is a typed nil without steps, so null */
        pb_key(&b, "pending_steps");
        int nsteps = 0;
        for (size_t k = 0; have_pend && k < pend.n; k++)
            for (size_t st = 0; st < pend.ops[k].ns; st++)
                if (!pend.ops[k].s[st].done && !strcmp(pend.ops[k].s[st].dir_id, m->dir_id)) {
                    pb_s(&b, nsteps++ ? "," : "[");
                    pb_str(&b, pend.ops[k].s[st].action);
                }
        pb_s(&b, nsteps ? "]" : "null");
        const char *dn = have_cat ? catalog_any_name(&c, m->dir_id) : "";
        if (*dn) pb_kstr(&b, "dir_name", dn);
        if (m->trash_id[0]) pb_kstr(&b, "trash_id", m->trash_id);
        const char *health = "ok";
        if (where == WHERE_LIVE) {
            pb_kstr(&b, "state", pj_gets(d, "state", ""));
            pb_kbool(&b, "writable", pj_getb(d, "writable"));
            pb_kbool(&b, "latest_unknown", pj_getb(d, "latest_unknown"));
            const pj_val *ds = pj_get(d, "stores");
            long long online = pj_geti(d, "stores_online", 0);
            if (ds && ds->t == PJ_ARR && ds->n > 0 && ds->items[0]->t == PJ_STR) {
                const char *sid = ds->items[0]->s;
                const pj_val *srow = NULL;
                for (size_t k = 0; istores && istores->t == PJ_ARR && k < istores->n && !srow; k++)
                    if (!strcmp(pj_gets(istores->items[k], "id", ""), sid)) srow = istores->items[k];
                pb_kstr(&b, "store", sid);
                if (srow) {
                    const pj_val *sp = pj_get(srow, "path");
                    pb_key(&b, "store_path");
                    if (sp && sp->t == PJ_STR) pb_str(&b, sp->s);
                    else pb_s(&b, "null");
                    pb_kbool(&b, "store_online", pj_getb(srow, "online"));
                    pb_kbool(&b, "store_writable", pj_getb(srow, "writable"));
                    if (pj_getb(srow, "online")) {
                        pb_kint(&b, "store_total_bytes", pj_geti(srow, "total_bytes", 0));
                        pb_kint(&b, "store_available_bytes", pj_geti(srow, "available_bytes", 0));
                    }
                } else {
                    pb_kbool(&b, "store_online", online >= 1);
                }
            }
            for (size_t k = 0; idirs && idirs->t == PJ_ARR && k < idirs->n; k++) {
                const pj_val *u = idirs->items[k];
                if (strcmp(pj_gets(u, "id", ""), m->dir_id)) continue;
                pb_kint(&b, "size_bytes", pj_geti(u, "size_bytes", 0));
                pb_kint(&b, "file_count", pj_geti(u, "file_count", 0));
                pb_kint(&b, "trash_bytes", pj_geti(u, "trash_bytes", 0));
                pb_kint(&b, "trash_file_count", pj_geti(u, "trash_file_count", 0));
                break;
            }
            /* CatalogDir.Healthy: state ok, a store online, latest generation known */
            if (online < 1) {
                health = "unavailable";
                if (p.state == PS_LIVE) snprintf(msg, sizeof msg, "member %d: its store is not available", m->seq);
            } else if (strcmp(pj_gets(d, "state", ""), "ok") || pj_getb(d, "latest_unknown")) {
                health = "degraded";
                snprintf(msg, sizeof msg, "member %d: the directory is in state \"%s\"", m->seq, pj_gets(d, "state", ""));
            }
            if (p.state == PS_DELETED) health = "pending_delete";
        } else if (where == WHERE_BIN) {
            health = "in_bin";
            if (p.state == PS_LIVE) {
                health = "pending_restore";
                snprintf(msg, sizeof msg, "member %d: still in the bin; the shared directory is read-only until it is restored", m->seq);
            }
        } else {
            health = "missing";
            if (p.state != PS_PURGING) snprintf(msg, sizeof msg, "member %d: the directory is not in the catalog (%s)", m->seq, wname);
        }
        pb_kstr(&b, "health", health);
        forget_row_views(&b, &c, have_cat, &p, m->dir_id, disk_busy, disk_forgetting, nactive);
        pb_c(&b, '}');
        if (msg[0]) {
            pb_sep(&problems);
            pb_str(&problems, msg);
        }
    }
    if (have_pend) jr_free(&pend);
    if (have_ins) pcli_free(&ins);
    if (p.state == PS_NEEDS_REVIEW) {
        pb_sep(&problems);
        pb_str(&problems, "rebuilt from the catalog with some members live and some in the bin: restore all of it or delete all of it");
    }
    pb_c(&b, ']');
    pb_c(&problems, ']');
    char *ps = pb_take(&problems, NULL);
    pb_key(&b, "problems");
    pb_s(&b, ps ? ps : "[]");
    free(ps);
    if (p.state == PS_LIVE) {
        /* Go: "capacity" of a live pool, null when it cannot be told */
        pj_buf cb;
        int cst;
        const char *ccode, *cmsg;
        pb_init(&cb);
        pb_key(&b, "capacity");
        char *cs = capacity_build(&p, &cb, &cst, &ccode, &cmsg) == 0 ? pb_take(&cb, NULL) : (free(pb_take(&cb, NULL)), NULL);
        pb_s(&b, cs ? cs : "null");
        free(cs);
    }
    pb_key(&b, "operations");
    pb_c(&b, '[');
    pool_jr all;
    if (sys_jr_all(&all) == 0) {
        int finished = 0;
        for (size_t i = all.n; i-- > 0;) {
            const pool_op *o = &all.ops[i];
            if (strcmp(o->pool, p.id) != 0) continue;
            if (op_done(o) && finished++ >= 20) continue;
            pb_sep(&b);
            op_view(&b, o, &p, 1);
        }
        jr_free(&all);
    }
    pb_c(&b, ']');
    pool_op dop;
    pb_key(&b, "drain");
    if (latest_drain(p.id, &dop)) {
        drain_status_json(&b, &dop);
        op_free(&dop);
    } else {
        pb_s(&b, "null");
    }
    {
        /* the lists of lost files of this pool (left out when they cannot be read, as Go) */
        pj_buf lb;
        pb_init(&lb);
        if (lost_list_json(&lb, p.id) == 0) {
            char *ls = pb_take(&lb, NULL);
            if (ls) {
                pb_key(&b, "lost_files");
                pb_s(&b, ls);
            }
            free(ls);
        } else {
            pb_free(&lb);
        }
    }
    pb_c(&b, '}');
    free_names(plain, nplain);
    catalog_free(&c);
    reg_free(&reg);
    pool_def_free(&p);
    perr_clear(&e);
    return reply_buf(res, 200, &b);
}

static int admin_ops(ok_response *res)
{
    pool_jr all;
    pool_reg reg;
    pj_buf b;
    pb_init(&b);
    pb_c(&b, '{');
    pb_key(&b, "journal");
    pool_journal_view(&b);
    pb_key(&b, "ops");
    pb_c(&b, '[');
    int have_reg = sys_reg_snapshot(&reg) == 0;
    if (sys_jr_all(&all) == 0) {
        for (size_t i = all.n; i-- > 0;) {
            pb_sep(&b);
            op_view(&b, &all.ops[i], have_reg ? reg_find(&reg, all.ops[i].pool) : NULL, 1);
        }
        jr_free(&all);
    }
    if (have_reg) reg_free(&reg);
    pb_s(&b, "]}");
    return reply_buf(res, 200, &b);
}

/* `pool check` (read-only), from `status`, the journal and one `list` of every member: the
 * findings this build can see (explicit empty folders are not compared). */
static void finding(pj_buf *b, const char *kind, const pool_def *p, const char *path, const char *detail, const char *extra)
{
    pb_sep(b);
    pb_c(b, '{');
    pb_kstr(b, "kind", kind);
    if (p) {
        pb_kstr(b, "pool", p->id);
        pb_kstr(b, "pool_name", p->name);
    }
    if (path) pb_kstr(b, "path", path);
    if (extra) pb_s(b, extra);
    pb_kstr(b, "detail", detail);
    pb_c(b, '}');
}

static int admin_check(ok_response *res)
{
    perr e = { 0 };
    pool_reg reg;
    pcatalog c;
    struct timespec t0, t1;
    clock_gettime(CLOCK_MONOTONIC, &t0);
    if (sys_ok(&e) != 0) return reply_perr(res, &e);
    if (sys_reg_snapshot(&reg) != 0) return reply_code(res, 500, "pool_registry_unavailable", "the registry is not loaded");
    if (catalog_load(&c, &e) != 0) {
        reg_free(&reg);
        return reply_perr(res, &e);
    }
    pj_buf f;
    pb_init(&f);
    pb_c(&f, '[');
    int nfind = 0;
    char **plain = NULL;
    size_t nplain = 0;
    catalog_plain_names(&c, &plain, &nplain);
    /* unregistered members */
    const char *lists[] = { "dirs", "trashed_dirs" };
    for (int k = 0; k < 2; k++) {
        const pj_val *a = pj_get(c.doc, lists[k]);
        for (size_t i = 0; a && a->t == PJ_ARR && i < a->n; i++) {
            const char *nm = pj_gets(a->items[i], "name", ""), *did = pj_gets(a->items[i], "id", "");
            if (!pool_reserved_name(nm) || reg_by_member(&reg, did, NULL)) continue;
            pj_buf x;
            pb_init(&x);
            pb_kstr(&x, "dir", did);
            pb_kstr(&x, "dir_name", nm);
            char *xs = pb_take(&x, NULL);
            finding(&f, "unregistered_member", NULL, NULL,
                    "a directory with the reserved name is in no shared directory of the registry", xs ? xs : "");
            free(xs);
            nfind++;
        }
    }
    int folders = 0;
    for (size_t i = 0; i < reg.n; i++) {
        const pool_def *p = &reg.p[i];
        if (p->state == PS_NEEDS_REVIEW) {
            finding(&f, "pool_needs_review", p, NULL, "restore all of it or delete all of it", NULL);
            nfind++;
        }
        char served[POOL_MAX_NAME + 16];
        int fb = 0;
        if (p->state == PS_LIVE && reg_served_name(&reg, p, plain, nplain, served, sizeof served, &fb) && fb) {
            finding(&f, "name_clash", p, NULL, "a plain directory has the name of the shared directory; it is served under its fallback name", NULL);
            nfind++;
        }
        for (size_t k = 0; k < p->nm; k++) {
            int w = catalog_where(&c, p->m[k].dir_id, NULL);
            char sx[64];
            snprintf(sx, sizeof sx, ",\"members\":[%d]", p->m[k].seq);
            if (p->state == PS_LIVE && w != WHERE_LIVE && !p->m[k].trash_id[0]) {
                finding(&f, "member_missing", p, NULL, w == WHERE_BIN ? "the member is in the bin" : "the member is not a live directory of the catalog", sx);
                nfind++;
            } else if (p->state == PS_LIVE && w == WHERE_LIVE) {
                const pj_val *d = catalog_dir(&c, p->m[k].dir_id);
                if (d && strcmp(pj_gets(d, "state", ""), "ok") != 0) {
                    finding(&f, "member_unhealthy", p, NULL, "the member is a live directory but not ok", sx);
                    nfind++;
                }
            }
        }
        if (p->state != PS_LIVE) continue;
        pview v;
        perr ve = { 0 };
        if (view_open(&v, p, NULL, 0, VIEW_LIST, STORES_NONE, 0, &ve) != 0) {
            finding(&f, "member_unreadable", p, NULL, ve.msg, NULL);
            nfind++;
            perr_clear(&ve);
            continue;
        }
        for (size_t k = 0; k < v.n; k++) {
            pmem *m = &v.m[k];
            if (m->proof != PF_ERROR) continue;
            char sx[64];
            snprintf(sx, sizeof sx, ",\"members\":[%d]", m->seq);
            finding(&f, "member_unreadable", p, NULL, m->err, sx);
            nfind++;
        }
        /* duplicates and file/folder clashes across members */
        for (size_t k = 0; k < v.n; k++) {
            pmem *m = &v.m[k];
            for (size_t r = 0; r < m->nfiles; r++) {
                const char *path = m->files[r].path;
                for (size_t j = k + 1; j < v.n; j++) {
                    pmem *o = &v.m[j];
                    pfacts of;
                    perr fe = { 0 };
                    if (o->proof == PF_ERROR || view_facts(&v, o, path, 0, NULL, &of, &fe) != 0) {
                        perr_clear(&fe);
                        continue;
                    }
                    char sx[96];
                    if (of.kind == K_FILE) {
                        snprintf(sx, sizeof sx, ",\"members\":[%d,%d]", m->seq, o->seq);
                        finding(&f, "duplicate_file", p, path, "one path is a live file on more than one member; reads use the lowest seq", sx);
                        nfind++;
                    } else if (of.kind == K_FOLDER) {
                        snprintf(sx, sizeof sx, ",\"files\":[%d],\"folders\":[%d]", m->seq, o->seq);
                        finding(&f, "file_folder_clash", p, path, "one path is a file on some members and a folder on others", sx);
                        nfind++;
                    }
                }
            }
            folders++;
        }
        view_close(&v);
    }
    pool_jr pend;
    int pending = 0, waiting = 0, stuck = 0;
    if (sys_jr_pending(NULL, &pend) == 0) {
        for (size_t i = 0; i < pend.n; i++) {
            pending++;
            pool_opstatus st = pool_op_status(&pend.ops[i]);
            if (st == OPST_WAITING) waiting++;
            if (st != OPST_STUCK) continue;
            stuck++;
            pool_def *p = reg_find(&reg, pend.ops[i].pool);
            char detail[700] = "a step failed";
            for (size_t k = 0; k < pend.ops[i].ns; k++)
                if (!pend.ops[i].s[k].done && pend.ops[i].s[k].error) {
                    snprintf(detail, sizeof detail, "step %zu (%s): %s", k + 1, pend.ops[i].s[k].action, pend.ops[i].s[k].error);
                    break;
                }
            char sx[64];
            snprintf(sx, sizeof sx, ",\"op\":\"%s\"", pend.ops[i].id);
            finding(&f, "stuck_operation", p, NULL, detail, sx);
            nfind++;
        }
        jr_free(&pend);
    }
    pb_c(&f, ']');
    clock_gettime(CLOCK_MONOTONIC, &t1);
    char *fs = pb_take(&f, NULL);
    pj_buf b;
    pb_init(&b);
    pb_c(&b, '{');
    pb_kbool(&b, "ok", nfind == 0);
    pb_kint(&b, "pools", (long long)reg.n);
    pb_kint(&b, "folders", folders);
    pb_kbool(&b, "truncated", 0);
    pb_key(&b, "findings");
    pb_s(&b, fs ? fs : "[]");
    pb_kint(&b, "pending_ops", pending);
    pb_kint(&b, "waiting_ops", waiting);
    pb_kint(&b, "stuck_ops", stuck);
    pb_kint(&b, "checked_at", pool_now());
    pb_fmt(&b, ",\"seconds\":%.3f", (double)(t1.tv_sec - t0.tv_sec) + (t1.tv_nsec - t0.tv_nsec) / 1e9);
    pb_c(&b, '}');
    free(fs);
    free_names(plain, nplain);
    catalog_free(&c);
    reg_free(&reg);
    return reply_buf(res, 200, &b);
}

typedef struct seq_arg {
    const char *id;
    int seq;
} seq_arg;

static int take_seq_fn(pool_reg *r, void *arg, perr *e)
{
    seq_arg *a = arg;
    pool_def *q = reg_find(r, a->id);
    if (!q || q->state != PS_LIVE) return perr_set(e, PK_NOT_FOUND, "not found: directory not found");
    if (q->next_seq < 1 || q->next_seq > POOL_MAX_SEQ) return perr_set(e, PK_INVALID, "the pool has no free member seq");
    a->seq = (int)q->next_seq++;
    return 0;
}

typedef struct add_arg {
    const char *id, *dir;
    int seq;
} add_arg;

static int add_member_fn(pool_reg *r, void *arg, perr *e)
{
    add_arg *a = arg;
    pool_def *q = reg_find(r, a->id);
    if (!q || q->state != PS_LIVE) return perr_set(e, PK_NOT_FOUND, "not found: directory not found");
    pool_member *nm = realloc(q->m, (q->nm + 1) * sizeof *nm);
    if (!nm) return perr_set(e, PK_INTERNAL, "out of memory");
    q->m = nm;
    memset(&q->m[q->nm], 0, sizeof q->m[0]);
    q->m[q->nm].seq = a->seq;
    pool_cpy(q->m[q->nm].dir_id, sizeof q->m[0].dir_id, a->dir);
    q->nm++;
    return 0;
}

static int admin_add_member(app *a, ok_response *res, const char *id, const pj_val *body)
{
    perr e = { 0 };
    const char *store = pj_str(pj_get(body, "store"));
    if (!store || !pool_valid_id(store)) return reply_code(res, 400, "invalid_argument", "invalid argument: invalid store id");
    pool_def p;
    if (sys_pool(id, &p) != 0) return reply_code(res, 404, "not_found", "not found: directory not found");
    if (p.state != PS_LIVE) {
        pool_def_free(&p);
        return reply_code(res, 404, "not_found", "not found: directory not found");
    }
    pthread_mutex_lock(&a->data_mu);
    int rc;
    pcli_res ins = { 0 };
    pcatalog c = { 0 };
    pj_buf warn;
    pb_init(&warn);
    pb_c(&warn, '[');
    if (engine_write_gate(&p, &e) != 0) goto fail;
    const char *ia[] = { "insights", NULL };
    if (core_do(&ins, &e, ia) != 0) goto fail;
    const pj_val *all = pj_get(ins.doc, "stores"), *st = NULL;
    for (size_t k = 0; all && all->t == PJ_ARR && k < all->n; k++)
        if (!strcmp(pj_gets(all->items[k], "id", ""), store)) st = all->items[k];
    if (!st) {
        perr_set(&e, PK_NOT_FOUND, "not found: store %s is not registered", store);
        goto fail;
    }
    if (!pj_getb(st, "online")) {
        perr_set(&e, PK_UNAVAILABLE, "pool member unavailable: store %s is offline", store);
        goto fail;
    }
    if (catalog_load(&c, &e) != 0) goto fail;
    long long dev = pj_geti(st, "fs_dev", -1);
    for (size_t i = 0; i < p.nm; i++) {
        const pj_val *d = catalog_dir(&c, p.m[i].dir_id), *ss = d ? pj_get(d, "stores") : NULL;
        for (size_t k = 0; ss && ss->t == PJ_ARR && k < ss->n; k++) {
            const char *sid = pj_str(ss->items[k]);
            if (!sid) continue;
            if (!strcmp(sid, store)) {
                perr_set(&e, PK_INVALID, "invalid argument: the shared directory already has a member on store %s", store);
                goto fail;
            }
            for (size_t j = 0; dev >= 0 && all && j < all->n; j++)
                if (!strcmp(pj_gets(all->items[j], "id", ""), sid) && pj_geti(all->items[j], "fs_dev", -2) == dev) {
                    char msg[160];
                    snprintf(msg, sizeof msg, "stores %s and %s are on the same filesystem", store, sid);
                    pb_sep(&warn);
                    pb_fmt(&warn, "{\"code\":\"stores_share_filesystem\",\"message\":\"%s\"}", msg);
                }
        }
    }
    seq_arg sa = { id, 0 };
    if (sys_reg_update(take_seq_fn, &sa, &e) != 0) goto fail;
    char mname[300];
    if (pool_member_dir_name(id, sa.seq, p.name, mname, sizeof mname) != 0) {
        perr_set(&e, PK_INVALID, "invalid name");
        goto fail;
    }
    pcli_res r;
    const char *args[] = { "mkdir", mname, "1", store, NULL };
    if (core_do(&r, &e, args) != 0) {
        pcli_free(&r);
        goto fail;
    }
    char dir[POOL_ID_LEN + 1];
    pool_cpy(dir, sizeof dir, pj_gets(r.doc, "id", ""));
    pcli_free(&r);
    add_arg aa = { id, dir, sa.seq };
    if (!pool_valid_id(dir) || sys_reg_update(add_member_fn, &aa, &e) != 0) {
        char ids[1][POOL_ID_LEN + 1];
        pj_buf left;
        size_t nleft;
        pool_cpy(ids[0], sizeof ids[0], dir);
        pb_init(&left);
        pb_c(&left, '[');
        if (pool_valid_id(dir) && !e.in_doubt) rollback_members(ids, 1, &left, &nleft);
        pb_free(&left);
        if (e.kind == PK_NONE) perr_set(&e, PK_INTERNAL, "core mkdir did not return id");
        goto fail;
    }
    pool_log("INFO", "shared directory \"%s\" (%s) got member %d on store %s", p.name, id, sa.seq, store);
    pthread_mutex_unlock(&a->data_mu);
    pcli_free(&ins);
    catalog_free(&c);
    pool_def_free(&p);
    pb_c(&warn, ']');
    char *ws = pb_take(&warn, NULL);
    pj_buf b;
    pb_init(&b);
    pb_c(&b, '{');
    pb_kbool(&b, "ok", 1);
    pb_kstr(&b, "id", id);
    pb_kstr(&b, "mode", "shared");
    pb_key(&b, "member");
    pb_fmt(&b, "{\"seq\":%d,\"store\":\"%s\",\"dir\":\"%s\"}", sa.seq, store, dir);
    if (sys_pool(id, &p) == 0) {
        pb_kint(&b, "members", (long long)p.nm);
        pb_kstr(&b, "name", p.name);
        pool_def_free(&p);
    }
    pb_key(&b, "warnings");
    pb_s(&b, ws ? ws : "[]");
    free(ws);
    pb_c(&b, '}');
    return reply_buf(res, 200, &b);
fail:
    pthread_mutex_unlock(&a->data_mu);
    pcli_free(&ins);
    catalog_free(&c);
    pool_def_free(&p);
    pb_free(&warn);
    rc = reply_perr(res, &e);
    return rc;
}

static int admin_drain(app *a, ok_response *res, const char *id, const pj_val *body)
{
    perr e = { 0 };
    long long seq;
    const pj_val *db = pj_get(body, "discard_bin");
    if (!pj_int(pj_get(body, "member"), &seq) || seq < 1 || seq > POOL_MAX_SEQ)
        return reply_code(res, 400, "invalid_argument", "member (the seq of the member, a positive integer) is required");
    if (db && db->t != PJ_NULL && db->t != PJ_BOOL) return reply_code(res, 400, "invalid_argument", "discard_bin must be true or false");
    int discard = pj_true(db);
    if (sys_ok(&e) != 0) return reply_perr(res, &e);
    pool_op op;
    pthread_mutex_lock(&a->data_mu);
    int rc = drain_start(id, (int)seq, discard, &op, &e);
    pthread_mutex_unlock(&a->data_mu);
    if (rc != 0) return reply_perr(res, &e);
    drain_launch(op.id);
    pj_buf b;
    pb_init(&b);
    pb_c(&b, '{');
    pb_kbool(&b, "ok", 1);
    pb_kstr(&b, "id", id);
    pb_kstr(&b, "mode", "shared");
    pb_key(&b, "drain");
    pool_op cur;
    if (sys_jr_get(op.id, &cur) == 0) {
        drain_status_json(&b, &cur);
        op_free(&cur);
    } else {
        drain_status_json(&b, &op);
    }
    pb_c(&b, '}');
    op_free(&op);
    return reply_buf(res, 202, &b);
}

static int admin_drain_status(ok_response *res, const char *id)
{
    pool_op op;
    pool_def p;
    int have = latest_drain(id, &op), known = sys_pool(id, &p) == 0;
    if (known) pool_def_free(&p);
    if (!known && !have) return reply_code(res, 404, "not_found", "shared directory not found");
    pj_buf b;
    pb_init(&b);
    pb_c(&b, '{');
    pb_kstr(&b, "id", id);
    pb_key(&b, "drain");
    if (have) {
        drain_status_json(&b, &op);
        op_free(&op);
    } else {
        pb_s(&b, "null");
    }
    pb_c(&b, '}');
    return reply_buf(res, 200, &b);
}

static int admin_drain_cancel(app *a, ok_response *res, const char *id)
{
    perr e = { 0 };
    pool_op pend;
    pool_jr all;
    memset(&pend, 0, sizeof pend);
    char opid[POOL_ID_LEN + 1] = "";
    if (sys_jr_pending(id, &all) == 0) {
        for (size_t i = 0; i < all.n; i++)
            if (drain_is_op(&all.ops[i])) pool_cpy(opid, sizeof opid, all.ops[i].id);
        jr_free(&all);
    }
    if (opid[0]) sys_drain_stop(opid, 1);
    pool_op op;
    pthread_mutex_lock(&a->data_mu);
    int rc = drain_cancel(id, &op, &e);
    pthread_mutex_unlock(&a->data_mu);
    if (opid[0]) sys_drain_stop(opid, 0);
    if (rc != 0) {
        if (opid[0] && sys_jr_get(opid, &pend) == 0) {
            if (!op_done(&pend)) drain_launch(opid);
            op_free(&pend);
        }
        return reply_perr(res, &e);
    }
    pj_buf b;
    pb_init(&b);
    pb_c(&b, '{');
    pb_kbool(&b, "ok", 1);
    pb_kstr(&b, "id", id);
    pb_kstr(&b, "mode", "shared");
    pb_key(&b, "drain");
    drain_status_json(&b, &op);
    pb_c(&b, '}');
    op_free(&op);
    return reply_buf(res, 200, &b);
}

/* POST /api/pools/<id>/restore and the restore of a deleted shared directory's bin row: the
 * lifecycle answer, or 409 conflict with a suggested_name. Caller holds a->data_mu. */
int pool_admin_restore(ok_response *res, const char *id, const char *name)
{
    perr e = { 0 }, deferred = { 0 };
    pool_jr ops;
    int pending, rc;
    char old[POOL_MAX_NAME + 1];
    if (name && pool_reserved_name(name))
        return reply_code(res, 400, "invalid_argument", "directory names starting with \".okdisk-pool/\" are reserved for shared directories");
    if (engine_restore_pool(id, name, old, sizeof old, &ops, &pending, &deferred, &e) != 0) {
        if (e.kind == PK_EXISTS) {
            char fb[POOL_MAX_NAME + 16], q[POOL_MAX_NAME * 6 + 32];
            pool_def cur;
            if (sys_pool(id, &cur) == 0) {
                pool_fallback_name(name && *name ? name : cur.name, id, fb, sizeof fb);
                pj_buf qb;
                pb_init(&qb);
                pb_str(&qb, fb);
                char *qs = pb_take(&qb, NULL);
                if (qs) {
                    pool_cpy(q, sizeof q, qs);
                    perr_extra(&e, "suggested_name", q);
                }
                free(qs);
                pool_def_free(&cur);
            }
            e.status = 409;
            snprintf(e.code, sizeof e.code, "conflict");
        }
        rc = reply_perr(res, &e);
    } else {
        /* Go Restore: old_name only when the pool came back under another name */
        pool_def cur;
        const char *on = old;
        int got = sys_pool(id, &cur) == 0;
        if (got && !strcmp(cur.name, old)) on = NULL;
        rc = lifecycle_reply(res, 200, id, &ops, pending, 0, on, &deferred, NULL, 1, NULL, 0);
        if (got) pool_def_free(&cur);
        jr_free(&ops);
    }
    perr_clear(&deferred);
    return rc;
}

/* POST /api/pools/<id>/purge (confirmed) and the purge of a deleted shared directory's bin row.
 * Caller holds a->data_mu. */
int pool_admin_purge(ok_response *res, const char *id)
{
    perr e = { 0 }, deferred = { 0 };
    pool_jr ops;
    int pending, removed, rc;
    pool_def was;
    int have_was = sys_pool(id, &was) == 0; /* Go Purge: the pool as it was (name, member seqs) */
    int r2 = engine_purge_pool(id, &ops, &pending, &removed, &deferred, &e);
    rc = r2 != 0 ? reply_perr(res, &e)
                 : lifecycle_reply(res, 200, id, &ops, pending, removed, NULL, &deferred, NULL, 1, have_was ? &was : NULL, 0);
    if (have_was) pool_def_free(&was);
    if (r2 == 0) jr_free(&ops);
    perr_clear(&deferred);
    return rc;
}

/* ---------------- forget lost disk and the lists of lost files (pool_disks.go) ---------------- */

/* GET /api/pools/lost-files and /api/pools/<id>/lost-files: {"files":[...]}, newest first. */
static int admin_lost_list(ok_response *res, const char *pool_id)
{
    pj_buf b;
    pb_init(&b);
    pb_s(&b, "{\"files\":");
    if (lost_list_json(&b, pool_id) != 0) {
        pb_free(&b);
        pool_log("ERROR", "the lists of lost files could not be read: %s", strerror(errno));
        return reply_code(res, 500, "internal_error", "the lists of lost files could not be read");
    }
    pb_c(&b, '}');
    return reply_buf(res, 200, &b);
}

/* /api/pools/lost-files[/<name>] (rest is what follows "lost-files"). */
static int admin_lost_files(ok_response *res, const char *method, const char *rest)
{
    if (strcmp(method, "GET") != 0) return reply_code(res, 404, "not_found", "not_found");
    if (!rest[0]) return admin_lost_list(res, NULL);
    const char *name = rest + 1;
    if (!lost_valid_name(name)) return reply_code(res, 404, "not_found", "not_found");
    int fd = lost_open(name);
    if (fd < 0) return reply_code(res, 404, "not_found", "no such list of lost files");
    /* the whole list as it is on disk (no ranges, as Go's io.Copy) */
    int rc = ok_res_file(res, NULL, fd, "application/x-ndjson");
    close(fd);
    if (rc != 0) return -1;
    char cd[200];
    if (snprintf(cd, sizeof cd, "attachment; filename=\"%s\"", name) > 128) snprintf(cd, sizeof cd, "attachment");
    return ok_res_header(res, "Content-Disposition", cd) == 0 ? 0 : -1;
}

/* POST /api/pools/<id>/forget {"member": seq, "confirm": true} (ForgetMember). */
static int admin_forget(app *a, ok_response *res, const char *id, const pj_val *body)
{
    long long seq;
    if (!pj_int(pj_get(body, "member"), &seq) || seq < 1 || seq > POOL_MAX_SEQ)
        return reply_code(res, 400, "invalid_argument", "member (the seq of the member, a positive integer) is required");
    if (!pj_true(pj_get(body, "confirm")))
        return reply_code(res, 400, "confirmation_required",
                          "set confirm: true to forget a disk: the files on it are given up, and the list of them is all that is kept");
    perr e = { 0 };
    pool_def before;
    int have_before = sys_pool(id, &before) == 0;
    forget_result fr;
    pthread_mutex_lock(&a->data_mu);
    int rc = forget_member(id, (int)seq, &fr, &e);
    pthread_mutex_unlock(&a->data_mu);
    if (rc != 0) {
        if (have_before) pool_def_free(&before);
        return reply_perr(res, &e);
    }
    /* keys in the order Go's map encoding sorts them */
    pj_buf b;
    pb_init(&b);
    pb_c(&b, '{');
    pb_kstr(&b, "id", id);
    pb_key(&b, "lost_files");
    lost_info li;
    if (lost_read_info(fr.file, &li) == 0) {
        lost_info_json(&b, &li);
        lost_info_free(&li);
    } else {
        char dl[300];
        snprintf(dl, sizeof dl, "/api/pools/lost-files/%s", fr.file);
        pb_c(&b, '{');
        pb_kint(&b, "bytes", fr.lost_bytes);
        pb_kstr(&b, "download", dl);
        pb_kint(&b, "files", fr.lost_files);
        pb_kstr(&b, "name", fr.file);
        pb_c(&b, '}');
    }
    pb_key(&b, "member");
    pb_c(&b, '{');
    pb_kstr(&b, "dir", fr.member.dir_id);
    pb_kint(&b, "seq", fr.member.seq);
    pb_c(&b, '}');
    if (!fr.removed && fr.have_pool) pb_kint(&b, "members", (long long)fr.pool.nm);
    pb_kstr(&b, "mode", "shared");
    if (fr.removed) {
        if (have_before) pb_kstr(&b, "name", before.name);
    } else if (fr.have_pool) {
        pb_kstr(&b, "name", fr.pool.name);
    }
    pb_kbool(&b, "ok", 1);
    pb_key(&b, "operation");
    op_view(&b, &fr.op, have_before ? &before : NULL, 1);
    if (fr.removed) {
        pb_kbool(&b, "removed", 1);
        pb_kstr(&b, "state", "purged");
    } else if (fr.have_pool) {
        pb_kstr(&b, "state", pool_state_name(fr.pool.state));
    }
    pb_key(&b, "store");
    pb_c(&b, '{');
    if (fr.store_id[0]) pb_kstr(&b, "id", fr.store_id);
    if (fr.store_pending) {
        pb_kstr(&b, "message", "the store could not be removed from the catalog now; the daemon tries again");
        pb_kbool(&b, "pending", 1);
    } else if (fr.store_kept) {
        pb_kstr(&b, "kept", fr.store_kept);
    }
    pb_kbool(&b, "unregistered", fr.store_unregistered);
    pb_c(&b, '}');
    if (!fr.removed && fr.have_pool && fr.pool.state == PS_LIVE && fr.pool.nm < 2) {
        char msg[200];
        snprintf(msg, sizeof msg, "the shared directory has %zu member left; add a disk to spread it over several again", fr.pool.nm);
        pb_key(&b, "warnings");
        pb_s(&b, "[{\"code\":\"members_below_minimum\"");
        pb_kstr(&b, "message", msg);
        pb_s(&b, "}]");
    }
    pb_c(&b, '}');
    forget_result_free(&fr);
    if (have_before) pool_def_free(&before);
    return reply_buf(res, 200, &b);
}

static int route_admin_pools(app *a, const ok_request *req, ok_response *res, const char *method, const char *rest)
{
    perr e = { 0 };
    if (!rest[0]) {
        if (strcmp(method, "GET") != 0) return reply_code(res, 405, "method_not_allowed", "method not allowed");
        return admin_list(res);
    }
    if (rest[0] != '/') return 1;
    rest++;
    if (!strcmp(rest, "ops")) return strcmp(method, "GET") ? reply_code(res, 405, "method_not_allowed", "method not allowed") : admin_ops(res);
    if (!strcmp(rest, "check")) return strcmp(method, "GET") ? reply_code(res, 405, "method_not_allowed", "method not allowed") : admin_check(res);
    if (!strcmp(rest, "lost-files") || !strncmp(rest, "lost-files/", 11)) return admin_lost_files(res, method, rest + 10);
    char id[POOL_ID_LEN + 1];
    if (strlen(rest) < POOL_ID_LEN || (rest[POOL_ID_LEN] && rest[POOL_ID_LEN] != '/')) return reply_code(res, 404, "not_found", "not_found");
    memcpy(id, rest, POOL_ID_LEN);
    id[POOL_ID_LEN] = '\0';
    const char *action = rest[POOL_ID_LEN] ? rest + POOL_ID_LEN + 1 : "";
    if (!pool_valid_id(id)) return reply_code(res, 404, "not_found", "not_found");
    if (!strcmp(action, "lost-files") && !strcmp(method, "GET")) return admin_lost_list(res, id);
    if (sys_ok(&e) != 0) return reply_perr(res, &e);
    if (!strcmp(action, "forget") && !strcmp(method, "POST")) {
        pj_val *fb;
        if (json_body(req, res, 1, &fb) != 0 || !fb) return 0;
        int frc = admin_forget(a, res, id, fb);
        pj_free(fb);
        return frc;
    }
    pool_def p;
    if (sys_pool(id, &p) != 0) {
        if (!strcmp(action, "drain") && !strcmp(method, "GET")) return admin_drain_status(res, id);
        return reply_code(res, 404, "not_found", "not_found");
    }
    pool_def_free(&p);
    engine_before_request(id);
    if (!action[0]) return strcmp(method, "GET") ? reply_code(res, 405, "method_not_allowed", "method not allowed") : admin_detail(res, id);
    if (!strcmp(action, "drain") && !strcmp(method, "GET")) return admin_drain_status(res, id);
    if (strcmp(method, "POST") != 0) return reply_code(res, 405, "method_not_allowed", "method not allowed");
    pj_val *body;
    if (json_body(req, res, 1, &body) != 0 || !body) return 0;
    int rc;
    if (!strcmp(action, "rename")) {
        const pj_val *nv = pj_get(body, "name");
        rc = nv && nv->t == PJ_STR ? do_rename(a, res, id, pj_str(nv), 1) : reply_code(res, 400, "invalid_argument", "name (string) is required");
    } else if (!strcmp(action, "delete")) {
        rc = do_delete(a, res, id, 1);
    } else if (!strcmp(action, "restore")) {
        const pj_val *nv = pj_get(body, "name");
        if (nv && nv->t != PJ_NULL && nv->t != PJ_STR) {
            rc = reply_code(res, 400, "invalid_argument", "name must be a string");
        } else {
            pthread_mutex_lock(&a->data_mu);
            rc = pool_admin_restore(res, id, nv ? pj_str(nv) : NULL);
            pthread_mutex_unlock(&a->data_mu);
        }
    } else if (!strcmp(action, "purge")) {
        if (!pj_true(pj_get(body, "confirm"))) {
            rc = reply_code(res, 400, "confirmation_required", "set confirm: true to delete the shared directory permanently");
        } else {
            pthread_mutex_lock(&a->data_mu);
            rc = pool_admin_purge(res, id);
            pthread_mutex_unlock(&a->data_mu);
        }
    } else if (!strcmp(action, "members")) {
        rc = admin_add_member(a, res, id, body);
    } else if (!strcmp(action, "drain")) {
        rc = admin_drain(a, res, id, body);
    } else if (!strcmp(action, "drain/cancel")) {
        rc = admin_drain_cancel(a, res, id);
    } else {
        rc = reply_code(res, 404, "not_found", "not_found");
    }
    pj_free(body);
    return rc;
}

/* ---------------- entry points ---------------- */

int pool_handle(app *a, const ok_request *req, ok_response *res)
{
    const char *path = ok_req_path(req), *method = ok_req_method(req);
    int done = 0, admin = 0;
    const char *rest = NULL;
    if (!path || !method) return 1;
    if (!strncmp(path, "/api/pools", 10) && (path[10] == '\0' || path[10] == '/')) {
        if (request_checks(req, res, 1, &done) != 0 || done) return done ? 0 : -1;
        if (!S.inited && sys_init(a) != 0) return reply_code(res, 500, "pool_registry_unavailable", "the shared-directory module is not initialised");
#ifdef OKDISK_POOL_TEST_ROUTES
        if (!strncmp(path, "/api/pools/_test/", 17)) return pool_test_route(a, req, res, path + 17);
#endif
        return route_admin_pools(a, req, res, method, path + 10);
    }
    if (!strcmp(path, "/api/dirs") && !strcmp(method, "POST")) {
        char v[HDR_MAX];
        int h = header(req, "X-OKDisk-Admin", v, sizeof v);
        if (h == 1) trim(v);
        if (h != 1 || strcmp(v, "1") != 0) return 1; /* the app refuses it */
        if (!S.inited) sys_init(a);
        return route_create(a, req, res, 200, 0);
    }
    if (!strncmp(path, "/admin/files/v1/dirs", 20) && (path[20] == '\0' || path[20] == '/')) {
        admin = 1;
        rest = path + 20;
    } else if (!strncmp(path, "/v1/dirs", 8) && (path[8] == '\0' || path[8] == '/')) {
        rest = path + 8;
    } else {
        return 1;
    }
    if (!S.inited) sys_init(a);
    /* A cross-site request is refused here as on every route of linux/server; the admin mirror
     * without its header is left to the app (which refuses it). */
    if (request_checks(req, res, 0, &done) != 0 || done) return done ? 0 : -1;
    if (!admin) {
        /* the user listener's Host/Origin gate (files.c applies the same one to its routes) */
        int g = app_user_gate(req, res);
        if (g != 0) return g < 0 ? -1 : 0;
    }
#ifdef NATIVE_HAVE_FILES
    if (admin && !files_admin_download(req)) {
#else
    if (admin) {
#endif
        char v[HDR_MAX];
        int h = header(req, "X-OKDisk-Admin", v, sizeof v);
        if (h == 1) trim(v);
        if (h != 1 || strcmp(v, "1") != 0) return 1;
    }
    return route_files_api(a, req, res, method, rest, admin);
}

int pool_registered_member(const char *dir_id)
{
    pthread_mutex_lock(&S.mu);
    int r = !S.ready ? -1 : (dir_id && reg_by_member(&S.reg, dir_id, NULL)) ? 1 : 0;
    pthread_mutex_unlock(&S.mu);
    if (r == 0 && rebuild_pending()) r = -1; /* a lost registry not rebuilt yet: unknown */
    return r;
}

/* The reconciler's timer (linux/server/pool_ops.go: every 30 s, OKDISK_POOL_RECONCILE_SECONDS). */
static void *reconcile_loop(void *arg)
{
    (void)arg;
    for (;;) {
        struct timespec ts = { S.reconcile_seconds, 0 };
        while (nanosleep(&ts, &ts) != 0 && errno == EINTR) {
        }
        if (pool_try_rebuild("timer")) engine_reconcile_all("rebuild");
        engine_reconcile_all("timer");
        drain_launch_pending();
    }
    return NULL;
}

int pool_recover(app *a)
{
    if (sys_init(a) != 0) {
        pool_log("ERROR", "shared directories are not served: %s", S.reg_err);
        return -1;
    }
    if (sys_load() != 0) {
        if (!S.reg_loaded)
            pool_log("ERROR", "%s. The file was left untouched and will not be overwritten; shared directories are not served until it is repaired or removed by hand",
                     S.reg_err);
        if (!S.jr_loaded)
            pool_log("ERROR", "%s. The file was left untouched and will not be overwritten; shared directories are not served until it is repaired or removed by hand",
                     S.jr_err);
        return -1;
    }
    /* No pools.json: either no shared directory was ever made, or the file was lost. The catalog
     * tells (pool_rebuild.c); until it can, the registry is empty and nothing is created. */
    pthread_mutex_lock(&S.mu);
    int missing = S.reg_missing;
    pthread_mutex_unlock(&S.mu);
    rebuild_set_pending(missing);
    pool_try_rebuild("start");
    bin_load();
    bin_sync();
    pool_jr pend;
    if (sys_jr_pending(NULL, &pend) == 0) {
        if (pend.n) pool_log("INFO", "%zu operations of shared directories are pending in %s", pend.n, S.jr_path);
        jr_free(&pend);
    }
    /* Before anything is served: the file a drain left in transfer is settled, whole-pool
     * operations are brought to where the registry wants the members, pending steps replayed. */
    drain_settle_all();
    engine_reconcile_all("start");
    drain_launch_pending();
    static int timer_started;
    if (!timer_started) {
        pthread_t t;
        pthread_attr_t at;
        pthread_attr_init(&at);
        pthread_attr_setdetachstate(&at, PTHREAD_CREATE_DETACHED);
        if (pthread_create(&t, &at, reconcile_loop, NULL) == 0) timer_started = 1;
        else pool_log("WARNING", "the reconciler timer could not be started; pending steps replay at start and before requests only");
        pthread_attr_destroy(&at);
    }
    return 0;
}
