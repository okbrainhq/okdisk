/* pool_state.c - the module's state: errors, the registry and the journal in memory with their
 * files, the crash-test hook and the CLI wrapper.
 *
 * Locking. S.mu guards everything in S. It is held only for in-memory work and the atomic file
 * writes, never around a CLI call. Writes to shared directories are serialised by the app's write
 * mutex a->data_mu (the role of the per-pool mutex of linux/pool/lock.go); the registry and journal
 * themselves are only changed by holders of a->data_mu, so S.mu only keeps readers consistent. */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "pool_int.h"

#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <dirent.h>
#include <sys/stat.h>
#include <sys/statvfs.h>
#include <time.h>
#include <unistd.h>

pool_sys S = { .mu = PTHREAD_MUTEX_INITIALIZER };

/* ---------------- errors ---------------- */

void perr_clear(perr *e)
{
    if (!e) return;
    free(e->extra);
    memset(e, 0, sizeof *e);
}

void perr_move(perr *dst, perr *src)
{
    if (dst == src) return;
    free(dst->extra);
    *dst = *src;
    src->extra = NULL;
}

static const struct {
    perr_kind kind;
    int status;
    const char *code;
} kinds[] = {
    { PK_UNAVAILABLE, 503, "replica_unavailable" }, { PK_CONFLICT, 409, "conflict" },
    { PK_NOSPACE, 507, "no_space" },                { PK_EXISTS, 409, "exists" },
    { PK_MEMBER_FAILED, 500, "member_error" },      { PK_INVALID, 400, "invalid_argument" },
    { PK_IS_FOLDER, 409, "is_directory" },          { PK_NOT_EMPTY, 409, "not_empty" },
    { PK_NOT_DIRECTORY, 409, "not_directory" },     { PK_NOT_FOUND, 404, "not_found" },
    { PK_POOL_STATE, 409, "conflict" },             { PK_INSUFFICIENT, 503, "insufficient_stores" },
    { PK_INTERNAL, 500, "internal_error" },         { PK_STEP_WAITS, 409, "conflict" },
    { PK_MEMBER_MISSING, 500, "member_error" },     { PK_REGISTRY, 500, "pool_registry_unavailable" },
    { PK_JOURNAL, 500, "pool_journal_unavailable" }, { PK_VERIFY, 500, "verification_failed" },
    { PK_STOPPED, 500, "internal_error" },          { PK_DRAIN_OVER, 409, "conflict" },
    { PK_DRAIN_CHANGED, 409, "conflict" },          { PK_DRAIN_MORE, 409, "conflict" },
};

int perr_set(perr *e, perr_kind kind, const char *fmt, ...)
{
    if (!e) return -1;
    char *keep = e->extra;
    memset(e, 0, sizeof *e);
    e->extra = keep;
    e->kind = kind;
    e->status = 500;
    snprintf(e->code, sizeof e->code, "internal_error");
    for (size_t i = 0; i < sizeof kinds / sizeof kinds[0]; i++)
        if (kinds[i].kind == kind) {
            e->status = kinds[i].status;
            snprintf(e->code, sizeof e->code, "%s", kinds[i].code);
        }
    e->retry = e->status == 503;
    va_list ap;
    va_start(ap, fmt);
    vsnprintf(e->msg, sizeof e->msg, fmt, ap);
    va_end(ap);
    return -1;
}

int pool_http_status_for_code(const char *code)
{
    static const char *const unavailable[] = { "replica_unavailable", "replica_stale", "insufficient_stores", "locked",
                                               "in_doubt", "frozen", "read_only", "not_initialized", "timeout",
                                               "cli_unavailable", "busy", "staging_unenforceable", NULL };
    static const char *const conflict[] = { "exists", "not_empty", "is_directory", "not_directory", "conflict",
                                            "idempotency_conflict", "plan_invalid", "plan_stale", "candidate_invalid",
                                            "regression_refused", "unprovable", NULL };
    static const char *const bad[] = { "usage", "invalid_argument", "invalid_path", "unsafe_path", NULL };
    for (int i = 0; unavailable[i]; i++)
        if (!strcmp(code, unavailable[i])) return 503;
    if (!strcmp(code, "no_space") || !strcmp(code, "staging_limit")) return 507;
    if (!strcmp(code, "not_found")) return 404;
    for (int i = 0; conflict[i]; i++)
        if (!strcmp(code, conflict[i])) return 409;
    if (!strcmp(code, "precondition_failed") || !strcmp(code, "not_sync")) return 412;
    if (!strcmp(code, "too_large")) return 413;
    for (int i = 0; bad[i]; i++)
        if (!strcmp(code, bad[i])) return 400;
    return 500;
}

int perr_cli(perr *e, const pcli_res *r, const char *what)
{
    if (!e) return -1;
    char *keep = e->extra;
    memset(e, 0, sizeof *e);
    e->extra = keep;
    e->kind = PK_CORE;
    snprintf(e->code, sizeof e->code, "%s", r->code[0] ? r->code : "internal");
    e->status = pool_http_status_for_code(e->code);
    e->retry = e->status == 503 && strcmp(e->code, "read_only") && strcmp(e->code, "not_initialized");
    if (what && *what) snprintf(e->msg, sizeof e->msg, "%s: %s", what, r->msg);
    else snprintf(e->msg, sizeof e->msg, "%s", r->msg);
    /* passthroughErrorFields of linux/server/cli.go */
    static const char *const pass[] = { "cause", "txid", "generation", "purged", NULL };
    for (int i = 0; r->doc && pass[i]; i++) {
        const pj_val *v = pj_get(r->doc, pass[i]);
        if (v && (v->t == PJ_STR || v->t == PJ_NUM)) {
            pj_buf b;
            pb_init(&b);
            pb_val(&b, v);
            char *s = pb_take(&b, NULL);
            if (s) perr_extra(e, pass[i], s);
            free(s);
        }
    }
    return -1;
}

void perr_extra(perr *e, const char *key, const char *json)
{
    pj_buf b;
    pb_init(&b);
    if (e->extra) pb_s(&b, e->extra);
    pb_c(&b, ',');
    pb_str(&b, key);
    pb_c(&b, ':');
    pb_s(&b, json);
    char *s = pb_take(&b, NULL);
    if (s) {
        free(e->extra);
        e->extra = s;
    }
}

int perr_is_core(const perr *e, const char *code) { return e && e->kind == PK_CORE && !strcmp(e->code, code); }

int perr_unavailable(const perr *e)
{
    if (!e) return 0;
    if (e->kind == PK_UNAVAILABLE) return 1;
    return e->kind == PK_CORE && pool_http_status_for_code(e->code) == 503;
}

/* ---------------- state ---------------- */

static long long mono_ms(void)
{
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (long long)ts.tv_sec * 1000 + ts.tv_nsec / 1000000;
}

static int mkdir_private(const char *path)
{
    struct stat st;
    if (mkdir(path, 0700) != 0 && errno != EEXIST) return -1;
    if (lstat(path, &st) != 0) return -1;
    if (!S_ISDIR(st.st_mode) || st.st_uid != geteuid()) {
        errno = ENOTDIR;
        return -1;
    }
    return 0;
}

/* POINT:N[:MARKER] of a test hook variable; 0 when usable (logged otherwise). */
static int parse_spec(const char *var, int want_marker, char *point, size_t pcap, long *n_out, char *marker, size_t mcap)
{
    const char *spec = getenv(var);
    if (!spec || !*spec) return -1;
    const char *c1 = strchr(spec, ':'), *c2 = c1 ? strchr(c1 + 1, ':') : NULL;
    if (!c1 || (size_t)(c1 - spec) >= pcap || c1 == spec || (want_marker && (!c2 || !c2[1])) || (!want_marker && c2)) {
        pool_log("WARNING", "ignoring malformed %s", var);
        return -1;
    }
    char *end;
    long n = strtol(c1 + 1, &end, 10);
    if (end != (want_marker ? c2 : c1 + strlen(c1)) || n < 1) {
        pool_log("WARNING", "ignoring malformed %s", var);
        return -1;
    }
    memcpy(point, spec, (size_t)(c1 - spec));
    point[c1 - spec] = '\0';
    *n_out = n;
    if (want_marker) pool_cpy(marker, mcap, c2 + 1);
    return 0;
}

static void parse_hook(void)
{
    if (parse_spec("OKDISK_POOL_TEST_PAUSE", 1, S.hook_point, sizeof S.hook_point, &S.hook_n, S.hook_marker, sizeof S.hook_marker) == 0)
        pool_log("WARNING", "OKDISK_POOL_TEST_PAUSE is set: the server will stop at %s number %ld (testing only)", S.hook_point, S.hook_n);
    if (parse_spec("OKDISK_POOL_TEST_HOLD", 1, S.hold_point, sizeof S.hold_point, &S.hold_n, S.hold_marker, sizeof S.hold_marker) == 0)
        pool_log("WARNING", "OKDISK_POOL_TEST_HOLD is set: the server will wait at %s number %ld until its marker is removed (testing only)",
                 S.hold_point, S.hold_n);
    if (parse_spec("OKDISK_POOL_TEST_FAULT", 0, S.fault_point, sizeof S.fault_point, &S.fault_n, NULL, 0) == 0)
        pool_log("WARNING", "OKDISK_POOL_TEST_FAULT is set: %s number %ld will fail (testing only)", S.fault_point, S.fault_n);
}

/* app.h: pools.json and pool-ops.json live in a->service (never ROOT/service by convention). */
const int pool_uses_app_service = 1;

int sys_init(app *a)
{
    pthread_mutex_lock(&S.mu);
    if (S.inited) {
        pthread_mutex_unlock(&S.mu);
        return 0;
    }
    S.a = a;
    int rc = -1;
    /* The service directory is the app's (app.h a->service): ROOT/service for a fixture,
     * okdiskd's --service-dir in existing mode; the caller holds its service.lock. */
    if (!a || !a->service || !a->state || !a->cli || a->service[0] != '/') {
        snprintf(S.reg_err, sizeof S.reg_err, "the app has no absolute service directory, state and CLI");
        goto out;
    }
    if (snprintf(S.service, sizeof S.service, "%s", a->service) >= (int)sizeof S.service ||
        snprintf(S.reg_path, sizeof S.reg_path, "%s/pools.json", S.service) >= (int)sizeof S.reg_path ||
        snprintf(S.jr_path, sizeof S.jr_path, "%s/pool-ops.json", S.service) >= (int)sizeof S.jr_path ||
        !a->run_tmp || snprintf(S.tmp, sizeof S.tmp, "%s/pool", a->run_tmp) >= (int)sizeof S.tmp) {
        snprintf(S.reg_err, sizeof S.reg_err, "the root path is too long");
        goto out;
    }
    if (mkdir_private(S.service) != 0) {
        snprintf(S.reg_err, sizeof S.reg_err, "cannot create the service directory: %s", strerror(errno));
        goto out;
    }
    /* Staging lives in this process's own mkdtemp directory (app.h run_tmp), in a subdirectory
     * created exclusively here: it is new and empty, so no staging name can ever meet (and no
     * cleanup can ever unlink) a file that predates this run. */
    if (mkdir(S.tmp, 0700) != 0) {
        snprintf(S.reg_err, sizeof S.reg_err, "cannot create the staging directory: %s", strerror(errno));
        goto out;
    }
    S.reconcile_seconds = 30;
    const char *rs = getenv("OKDISK_POOL_RECONCILE_SECONDS");
    if (rs && *rs) {
        char *end;
        long v = strtol(rs, &end, 10);
        if (!*end && v >= 1 && v <= 86400) S.reconcile_seconds = (int)v;
        else pool_log("WARNING", "ignoring OKDISK_POOL_RECONCILE_SECONDS=%s (whole seconds, at least 1)", rs);
    }
    parse_hook();
    S.inited = 1;
    rc = 0;
out:
    pthread_mutex_unlock(&S.mu);
    return rc;
}

int sys_load(void)
{
    char *data = NULL, why[500];
    size_t len;
    pthread_mutex_lock(&S.mu);
    reg_free(&S.reg);
    jr_free(&S.jr);
    S.reg_loaded = S.jr_loaded = S.reg_corrupt = S.jr_corrupt = S.reg_missing = 0;
    S.fenced = 0;
    S.fence_err[0] = '\0';
    if (!S.inited) goto out;
    if (pool_read_file(S.reg_path, 64u << 20, &data, &len) != 0) {
        if (errno == ENOENT) {
            S.reg_loaded = 1;
            S.reg_missing = 1;
        } else {
            snprintf(S.reg_err, sizeof S.reg_err, "pool registry %.400s cannot be read: %.150s", S.reg_path, strerror(errno));
            S.reg_corrupt = errno == EFBIG;
        }
    } else if (reg_decode(data, len, &S.reg, why, sizeof why) != 0) {
        snprintf(S.reg_err, sizeof S.reg_err, "pool registry %.300s is corrupt: %.250s", S.reg_path, why);
        S.reg_corrupt = 1;
    } else {
        S.reg_loaded = 1;
    }
    free(data);
    data = NULL;
    if (pool_read_file(S.jr_path, 64u << 20, &data, &len) != 0) {
        if (errno == ENOENT) {
            S.jr_loaded = 1;
        } else {
            snprintf(S.jr_err, sizeof S.jr_err, "pool journal %.400s cannot be read: %.150s", S.jr_path, strerror(errno));
            S.jr_corrupt = errno == EFBIG;
        }
    } else if (jr_decode(data, len, &S.jr, why, sizeof why) != 0) {
        snprintf(S.jr_err, sizeof S.jr_err, "pool journal %.300s is corrupt: %.250s", S.jr_path, why);
        S.jr_corrupt = 1;
    } else {
        S.jr_loaded = 1;
    }
    free(data);
    S.jr_seq++;
out:
    S.ready = S.inited && S.reg_loaded && S.jr_loaded;
    int rc = S.ready ? 0 : -1;
    pthread_mutex_unlock(&S.mu);
    return rc;
}

int sys_ok(perr *e)
{
    pthread_mutex_lock(&S.mu);
    int ready = S.ready;
    char why[700];
    perr_kind k = PK_REGISTRY;
    if (!S.inited) snprintf(why, sizeof why, "the shared-directory module is not initialised: %s", S.reg_err);
    else if (!S.reg_loaded) snprintf(why, sizeof why, "%s", S.reg_err);
    else if (!S.jr_loaded) snprintf(why, sizeof why, "%s", S.jr_err), k = PK_JOURNAL;
    else why[0] = '\0';
    pthread_mutex_unlock(&S.mu);
    if (ready) return 0;
    /* The reason may name the service directory: shown to the admin only by the caller. */
    return perr_set(e, k, "%s", why);
}

int sys_writable(perr *e)
{
    if (sys_ok(e) != 0) return -1;
    pthread_mutex_lock(&S.mu);
    int fenced = S.fenced;
    char why[sizeof S.fence_err];
    pool_cpy(why, sizeof why, S.fence_err);
    pthread_mutex_unlock(&S.mu);
    if (!fenced) return 0;
    return perr_set(e, PK_REGISTRY, "%s", why);
}

/* Called with S.mu held: the refusal of every change after an in-doubt write. */
static int fenced_locked(perr *e)
{
    if (!S.fenced) return 0;
    return perr_set(e, PK_REGISTRY, "%s", S.fence_err);
}

/* Called with S.mu held after pool_atomic_write replaced FILE but could not make the rename
 * durable (the directory fsync failed): the caller adopts the new state, so memory matches the
 * file, and every later change is refused until a restart loads the files again. */
static void fence_locked(const char *what)
{
    S.fenced = 1;
    snprintf(S.fence_err, sizeof S.fence_err,
             "the %s of shared directories was replaced but could not be made durable; changes to shared directories are refused until "
             "the daemon is restarted",
             what);
    pool_log("ERROR", "%s", S.fence_err);
}

int sys_pool(const char *id, pool_def *out)
{
    pthread_mutex_lock(&S.mu);
    pool_def *p = S.ready ? reg_find(&S.reg, id) : NULL;
    int rc = p ? pool_def_clone(p, out) : -1;
    pthread_mutex_unlock(&S.mu);
    return rc;
}

int sys_reg_snapshot(pool_reg *out)
{
    pthread_mutex_lock(&S.mu);
    int rc = S.ready ? reg_clone(&S.reg, out) : -1;
    if (!S.ready) memset(out, 0, sizeof *out);
    pthread_mutex_unlock(&S.mu);
    return rc;
}

/* Called with S.mu held. *replaced: the file now holds next although the call failed. */
static int save_reg(pool_reg *next, int *replaced, perr *e)
{
    char why[500];
    size_t len;
    *replaced = 0;
    char *data = reg_encode(next, &len, why, sizeof why);
    if (!data) return perr_set(e, PK_INVALID, "the registry change is invalid: %s", why);
    int rc = pool_atomic_write(S.reg_path, data, len, replaced);
    if (rc == 0 && pool_fault("reg_dirsync")) {
        rc = -1;
        *replaced = 1;
        errno = EIO;
    }
    if (rc != 0) {
        int er = errno;
        free(data);
        pool_log("ERROR", "writing %s failed: %s%s", S.reg_path, strerror(er), *replaced ? " (after the rename)" : "");
        perr_set(e, PK_REGISTRY, "the registry of shared directories could not be written");
        if (*replaced) {
            fence_locked("registry");
            perr_set(e, PK_REGISTRY, "%s", S.fence_err);
            e->in_doubt = 1;
        }
        return -1;
    }
    free(data);
    return 0;
}

int sys_reg_update(reg_fn fn, void *arg, perr *e)
{
    pool_reg next;
    int replaced = 0;
    pthread_mutex_lock(&S.mu);
    if (!S.ready) {
        pthread_mutex_unlock(&S.mu);
        return perr_set(e, PK_REGISTRY, "the registry of shared directories is not loaded");
    }
    if (fenced_locked(e) != 0) {
        pthread_mutex_unlock(&S.mu);
        return -1;
    }
    if (reg_clone(&S.reg, &next) != 0) {
        pthread_mutex_unlock(&S.mu);
        return perr_set(e, PK_INTERNAL, "out of memory");
    }
    if (fn(&next, arg, e) != 0 || save_reg(&next, &replaced, e) != 0) {
        if (replaced) { /* the file holds next: so does memory */
            reg_free(&S.reg);
            S.reg = next;
        } else {
            reg_free(&next);
        }
        pthread_mutex_unlock(&S.mu);
        return -1;
    }
    reg_free(&S.reg);
    S.reg = next;
    pthread_mutex_unlock(&S.mu);
    return 0;
}

/* Called with S.mu held: prunes, writes, swaps in. When the file was replaced but the rename
 * could not be made durable, next is swapped in all the same (memory follows the file) and the
 * module is fenced (fence_locked). */
static int save_jr(pool_jr *next, perr *e)
{
    char why[500];
    size_t len;
    int replaced = 0;
    if (fenced_locked(e) != 0) return -1;
    jr_prune(next);
    char *data = jr_encode(next, &len, why, sizeof why);
    if (!data) return perr_set(e, PK_JOURNAL, "the journal change is invalid: %s", why);
    int rc = pool_atomic_write(S.jr_path, data, len, &replaced);
    if (rc == 0 && pool_fault("jr_dirsync")) {
        rc = -1;
        replaced = 1;
        errno = EIO;
    }
    free(data);
    if (rc != 0) {
        int er = errno;
        pool_log("ERROR", "writing %s failed: %s%s", S.jr_path, strerror(er), replaced ? " (after the rename)" : "");
        if (!replaced) return perr_set(e, PK_JOURNAL, "the journal of shared directories could not be written");
    }
    jr_free(&S.jr);
    S.jr = *next;
    memset(next, 0, sizeof *next);
    S.jr_seq++;
    if (rc != 0) {
        fence_locked("journal");
        perr_set(e, PK_JOURNAL, "%s", S.fence_err);
        e->in_doubt = 1;
        return -1;
    }
    return 0;
}

int sys_jr_add(const pool_op *op, perr *e)
{
    pool_jr next;
    pthread_mutex_lock(&S.mu);
    if (!S.ready) {
        pthread_mutex_unlock(&S.mu);
        return perr_set(e, PK_JOURNAL, "the journal of shared directories is not loaded");
    }
    if (jr_clone(&S.jr, &next) != 0) goto oom;
    pool_op *ops = realloc(next.ops, (next.n + 1) * sizeof *ops);
    if (!ops) {
        jr_free(&next);
        goto oom;
    }
    next.ops = ops;
    if (op_clone(op, &next.ops[next.n]) != 0) {
        jr_free(&next);
        goto oom;
    }
    next.n++;
    int rc = save_jr(&next, e);
    jr_free(&next);
    pthread_mutex_unlock(&S.mu);
    return rc;
oom:
    pthread_mutex_unlock(&S.mu);
    return perr_set(e, PK_INTERNAL, "out of memory");
}

static void forget_failure_locked(const char *id)
{
    for (size_t i = 0; i < S.nfailed; i++)
        if (!strcmp(S.failed[i].id, id)) {
            S.failed[i] = S.failed[--S.nfailed];
            return;
        }
}

int sys_jr_update(const char *id, op_fn fn, void *arg, pool_op *out, perr *e)
{
    pool_jr next;
    pthread_mutex_lock(&S.mu);
    if (!S.ready) {
        pthread_mutex_unlock(&S.mu);
        return perr_set(e, PK_JOURNAL, "the journal of shared directories is not loaded");
    }
    if (jr_clone(&S.jr, &next) != 0) {
        pthread_mutex_unlock(&S.mu);
        return perr_set(e, PK_INTERNAL, "out of memory");
    }
    pool_op *o = jr_find(&next, id);
    if (!o) {
        jr_free(&next);
        pthread_mutex_unlock(&S.mu);
        return perr_set(e, PK_NOT_FOUND, "journal entry %s not found", id);
    }
    if (fn(o, arg, e) != 0) {
        jr_free(&next);
        pthread_mutex_unlock(&S.mu);
        return -1;
    }
    if (op_done(o) && o->finished == 0) {
        o->finished = pool_now();
        forget_failure_locked(id);
    }
    char saved_id[POOL_ID_LEN + 1];
    pool_cpy(saved_id, sizeof saved_id, id);
    if (save_jr(&next, e) != 0) {
        jr_free(&next);
        pthread_mutex_unlock(&S.mu);
        return -1;
    }
    int rc = 0;
    if (out) {
        pool_op *stored = jr_find(&S.jr, saved_id);
        if (!stored || op_clone(stored, out) != 0) rc = perr_set(e, PK_INTERNAL, "the journal entry left the history");
    }
    pthread_mutex_unlock(&S.mu);
    return rc;
}

typedef struct {
    const char *result;
    step_match match;
    void *arg;
    int changed;
} cancel_ctx;

static int cancel_fn(pool_op *o, void *arg, perr *e)
{
    cancel_ctx *c = arg;
    long long now = pool_now();
    (void)e;
    for (size_t k = 0; k < o->ns; k++) {
        pool_step *s = &o->s[k];
        if (s->done || (c->match && !c->match(s, c->arg))) continue;
        s->done = 1;
        free(s->result);
        s->result = strdup(c->result);
        free(s->error_code);
        free(s->error);
        s->error_code = s->error = NULL;
        s->updated = now;
        c->changed = 1;
    }
    return 0;
}

int sys_jr_cancel(const char *id, const char *result, step_match match, void *arg, pool_op *out, perr *e)
{
    cancel_ctx c = { result && *result ? result : RES_CANCELLED, match, arg, 0 };
    /* Without a matching pending step nothing is written. */
    pool_op cur;
    if (sys_jr_get(id, &cur) != 0) return perr_set(e, PK_NOT_FOUND, "journal entry %s not found", id);
    int any = 0;
    for (size_t k = 0; k < cur.ns; k++)
        if (!cur.s[k].done && (!match || match(&cur.s[k], arg))) any = 1;
    if (!any) {
        if (out) *out = cur;
        else op_free(&cur);
        return 0;
    }
    op_free(&cur);
    return sys_jr_update(id, cancel_fn, &c, out, e);
}

int sys_jr_get(const char *id, pool_op *out)
{
    pthread_mutex_lock(&S.mu);
    pool_op *o = jr_find(&S.jr, id);
    int rc = o ? op_clone(o, out) : -1;
    pthread_mutex_unlock(&S.mu);
    return rc;
}

int sys_jr_pending(const char *pool_id, pool_jr *out)
{
    memset(out, 0, sizeof *out);
    pthread_mutex_lock(&S.mu);
    size_t n = 0;
    for (size_t i = 0; i < S.jr.n; i++)
        if ((!pool_id || !strcmp(S.jr.ops[i].pool, pool_id)) && !op_done(&S.jr.ops[i])) n++;
    out->ops = n ? calloc(n, sizeof *out->ops) : NULL;
    int rc = 0;
    for (size_t i = 0; out->ops && i < S.jr.n; i++) {
        if ((pool_id && strcmp(S.jr.ops[i].pool, pool_id)) || op_done(&S.jr.ops[i])) continue;
        if (op_clone(&S.jr.ops[i], &out->ops[out->n]) != 0) {
            rc = -1;
            break;
        }
        out->n++;
    }
    if (n && !out->ops) rc = -1;
    pthread_mutex_unlock(&S.mu);
    return rc;
}

int sys_jr_all(pool_jr *out)
{
    pthread_mutex_lock(&S.mu);
    int rc = jr_clone(&S.jr, out);
    pthread_mutex_unlock(&S.mu);
    return rc;
}

int sys_jr_has_pending(const char *pool_id)
{
    int r = 0;
    pthread_mutex_lock(&S.mu);
    for (size_t i = 0; i < S.jr.n && !r; i++)
        if (!strcmp(S.jr.ops[i].pool, pool_id) && !op_done(&S.jr.ops[i])) r = 1;
    pthread_mutex_unlock(&S.mu);
    return r;
}

int sys_jr_blocking(const char *pool_id)
{
    int r = 0;
    pthread_mutex_lock(&S.mu);
    for (size_t i = 0; i < S.jr.n && !r; i++)
        if (!strcmp(S.jr.ops[i].pool, pool_id) && op_blocking(&S.jr.ops[i])) r = 1;
    pthread_mutex_unlock(&S.mu);
    return r;
}

int sys_jr_member_owes(const char *pool_id, const char *dir_id)
{
    int r = 0;
    pthread_mutex_lock(&S.mu);
    for (size_t i = 0; i < S.jr.n && !r; i++) {
        const pool_op *o = &S.jr.ops[i];
        if (strcmp(o->pool, pool_id) != 0) continue;
        for (size_t k = 0; k < o->ns; k++)
            if (!o->s[k].done && !action_dir_level(o->s[k].action) && !strcmp(o->s[k].dir_id, dir_id)) r = 1;
    }
    pthread_mutex_unlock(&S.mu);
    return r;
}

int sys_hides(pool_hides *out, unsigned long long *seq)
{
    pthread_mutex_lock(&S.mu);
    int rc = jr_hides(&S.jr, out);
    if (seq) *seq = S.jr_seq;
    pthread_mutex_unlock(&S.mu);
    return rc;
}

unsigned long long sys_jr_seq(void)
{
    pthread_mutex_lock(&S.mu);
    unsigned long long s = S.jr_seq;
    pthread_mutex_unlock(&S.mu);
    return s;
}

void sys_note_failure(const char *op_id)
{
    pthread_mutex_lock(&S.mu);
    size_t i;
    for (i = 0; i < S.nfailed; i++)
        if (!strcmp(S.failed[i].id, op_id)) break;
    if (i == S.nfailed) {
        if (S.nfailed == sizeof S.failed / sizeof S.failed[0]) i = 0; /* overwrite the first */
        else S.nfailed++;
    }
    pool_cpy(S.failed[i].id, sizeof S.failed[i].id, op_id);
    S.failed[i].at_ms = mono_ms();
    pthread_mutex_unlock(&S.mu);
}

int sys_throttled(const char *op_id)
{
    int r = 0;
    pthread_mutex_lock(&S.mu);
    for (size_t i = 0; i < S.nfailed; i++)
        if (!strcmp(S.failed[i].id, op_id) && mono_ms() - S.failed[i].at_ms < 5000) r = 1;
    pthread_mutex_unlock(&S.mu);
    return r;
}

int sys_drain_claim(const char *op_id)
{
    int r = 1;
    pthread_mutex_lock(&S.mu);
    for (size_t i = 0; i < S.ndrains; i++)
        if (!strcmp(S.drains[i], op_id)) r = 0;
    if (r) {
        if (S.ndrains < sizeof S.drains / sizeof S.drains[0]) pool_cpy(S.drains[S.ndrains++], sizeof S.drains[0], op_id);
        else r = 0;
    }
    pthread_mutex_unlock(&S.mu);
    return r;
}

void sys_drain_release(const char *op_id)
{
    pthread_mutex_lock(&S.mu);
    for (size_t i = 0; i < S.ndrains; i++)
        if (!strcmp(S.drains[i], op_id)) {
            memcpy(S.drains[i], S.drains[S.ndrains - 1], sizeof S.drains[0]);
            S.ndrains--;
            break;
        }
    pthread_mutex_unlock(&S.mu);
}

int sys_drain_running(const char *op_id)
{
    int r = 0;
    pthread_mutex_lock(&S.mu);
    for (size_t i = 0; i < S.ndrains; i++)
        if (!strcmp(S.drains[i], op_id)) r = 1;
    pthread_mutex_unlock(&S.mu);
    return r;
}

void sys_drain_stop(const char *op_id, int on)
{
    pthread_mutex_lock(&S.mu);
    size_t i;
    for (i = 0; i < S.nstops; i++)
        if (!strcmp(S.stops[i], op_id)) break;
    if (on && i == S.nstops && S.nstops < sizeof S.stops / sizeof S.stops[0]) pool_cpy(S.stops[S.nstops++], sizeof S.stops[0], op_id);
    if (!on && i < S.nstops) {
        memcpy(S.stops[i], S.stops[S.nstops - 1], sizeof S.stops[0]);
        S.nstops--;
    }
    pthread_mutex_unlock(&S.mu);
}

int sys_drain_stopping(const char *op_id)
{
    int r = 0;
    pthread_mutex_lock(&S.mu);
    for (size_t i = 0; i < S.nstops; i++)
        if (!strcmp(S.stops[i], op_id)) r = 1;
    pthread_mutex_unlock(&S.mu);
    return r;
}

/* ---------------- crash-test hook ---------------- */

void pool_hook(const char *point, const pool_op *op, size_t step)
{
    if (S.hold_point[0] && !strcmp(point, S.hold_point)) {
        pthread_mutex_lock(&S.mu);
        long seen = ++S.hold_seen;
        pthread_mutex_unlock(&S.mu);
        if (seen == S.hold_n) {
            char line[200];
            int n = snprintf(line, sizeof line, "%s %s step %zu\n", point, op ? op->id : "-", step);
            int fd = open(S.hold_marker, O_WRONLY | O_CREAT | O_TRUNC | O_CLOEXEC | O_NOFOLLOW, 0600);
            if (fd >= 0) {
                if (write(fd, line, (size_t)n) < 0) {
                }
                close(fd);
            }
            pool_log("WARNING", "OKDISK_POOL_TEST_HOLD: holding at %s until %s is removed", point, S.hold_marker);
            struct stat st;
            for (int i = 0; i < 1200 && lstat(S.hold_marker, &st) == 0; i++) { /* at most 120 s */
                struct timespec ts = { 0, 100000000 };
                nanosleep(&ts, NULL);
            }
            pool_log("WARNING", "OKDISK_POOL_TEST_HOLD: going on after %s", point);
        }
    }
    if (!S.hook_point[0] || strcmp(point, S.hook_point) != 0) return;
    pthread_mutex_lock(&S.mu);
    long seen = ++S.hook_seen;
    pthread_mutex_unlock(&S.mu);
    if (seen != S.hook_n) return;
    char line[200];
    int n = snprintf(line, sizeof line, "%s %s step %zu\n", point, op ? op->id : "-", step);
    int fd = open(S.hook_marker, O_WRONLY | O_CREAT | O_TRUNC | O_CLOEXEC, 0600);
    if (fd >= 0) {
        if (write(fd, line, (size_t)n) < 0) {
        }
        close(fd);
    }
    pool_log("WARNING", "OKDISK_POOL_TEST_PAUSE: stopped at %s; waiting to be killed", point);
    for (;;) pause();
}

/* Called with or without S.mu: the counter has its own lock. */
int pool_fault(const char *point)
{
    static pthread_mutex_t fault_mu = PTHREAD_MUTEX_INITIALIZER;
    if (!S.fault_point[0] || strcmp(point, S.fault_point) != 0) return 0;
    pthread_mutex_lock(&fault_mu);
    long seen = ++S.fault_seen;
    pthread_mutex_unlock(&fault_mu);
    if (seen != S.fault_n) return 0;
    pool_log("WARNING", "OKDISK_POOL_TEST_FAULT: %s fails here (testing only)", point);
    return 1;
}

/* ---------------- staging ---------------- */

int sys_staging_room(long long size)
{
    struct statvfs sv;
    if (size < 0 || statvfs(S.tmp, &sv) != 0) return 0;
    unsigned long long bs = sv.f_frsize ? sv.f_frsize : sv.f_bsize;
    unsigned long long avail = bs && sv.f_bavail > ULLONG_MAX / bs ? ULLONG_MAX : (unsigned long long)sv.f_bavail * bs;
    unsigned long long res = (unsigned long long)app_disk_reserve(S.a);
    unsigned long long need = (unsigned long long)size;
    return need <= avail && avail - need >= res;
}


/* ---------------- the CLI ---------------- */

int core_run(pcli_res *r, const char *const args[])
{
    if (!S.a) {
        memset(r, 0, sizeof *r);
        snprintf(r->code, sizeof r->code, "cli_unavailable");
        snprintf(r->msg, sizeof r->msg, "the module is not initialised");
        return -1;
    }
    return pcli_run(S.a->cli, S.a->state, r, args);
}

int core_do(pcli_res *r, perr *e, const char *const args[])
{
    if (core_run(r, args) == 0) return 0;
    return perr_cli(e, r, args[0]);
}
